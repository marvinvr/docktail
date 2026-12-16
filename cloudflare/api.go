// Package cloudflare publishes containers through one Cloudflare Tunnel per
// host, or through an existing one it adopts (Config.Tunnel). It imports nothing
// from this module: the caller hands it finished routes and the host's identity.
package cloudflare

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/rs/zerolog"
)

const (
	DefaultAPIBaseURL = "https://api.cloudflare.com/client/v4"
	DefaultTokenPath  = "/run/docktail-cloudflare/token"
)

// ErrNoInstance: no host key can be derived (no CLOUDFLARE_INSTANCE and no
// Docker engine ID).
var ErrNoInstance = errors.New("cloudflare: the Docker engine ID is unreadable; set CLOUDFLARE_INSTANCE")

// Route is one public hostname (and optional path prefix) served by one
// container. The caller has validated the labels and resolved the backend.
type Route struct {
	ContainerID   string // short ID, logs only
	ContainerName string // logs and conflict messages
	Hostname      string // lowercase FQDN, no trailing dot, no wildcard
	Path          string // "" = all paths; else a literal prefix: leading "/", no trailing "/"
	Service       string // origin URL as cloudflared takes it: "http://172.18.0.5:80", "https://127.0.0.1:8443"
	NoTLSVerify   bool   // protocol https+insecure
	CloudIgnored  bool   // docktail.cloud.ignore: its problems stay out of Status.PublicError
}

// Config is everything the provider needs. Only APIToken is required, plus
// one of Instance and EngineID.
type Config struct {
	APIToken   string
	AccountID  string       // CLOUDFLARE_ACCOUNT_ID; "" = derive from the visible zones
	Instance   string       // CLOUDFLARE_INSTANCE; "" = derive the key from EngineID
	Tunnel     string       // CLOUDFLARE_TUNNEL: name or ID of an existing tunnel to adopt; "" = the host's own tunnel
	EngineID   string       // Docker engine ID; "" when unreadable
	Hostname   string       // Docker host name, for the tunnel name only; may be ""
	TokenPath  string       // "" = DefaultTokenPath
	APIBaseURL string       // "" = DefaultAPIBaseURL
	HTTPClient *http.Client // nil = a client with a 30s timeout
	Logger     zerolog.Logger
}

// Provider states, as reported by Status.
const (
	StateStarting = "starting" // no reconcile finished yet
	StateOK       = "ok"       // last reconcile applied every route
	StateDegraded = "degraded" // tunnel fine, at least one route in error (conflict, zone not visible), or a Warning
	StateError    = "error"    // tunnel, account or API problem: nothing could be applied
)

// Status is a snapshot for the health file. Safe to call concurrently with
// Reconcile.
type Status struct {
	State         string
	Key           string // host key
	TunnelID      string
	TunnelName    string
	Connections   int // connector connections Cloudflare reports; 0 = cloudflared not running
	Routes        int // routes currently in the ingress list
	LastError     string
	PublicError   string // LastError without hostnames, container names and API texts, for DockTail Cloud
	Warning       string // routes applied, but something needs a look: foreign connectors or a second writer on an adopted tunnel
	LastSuccessAt time.Time
}

// Why a route is not served, as RouteOutcome.Blocked. DockTail Cloud receives
// these values, so they never change.
const (
	RouteBlockedDNSConflict    = "dns_conflict"     // an A, AAAA or CNAME record DockTail does not manage
	RouteBlockedDNSOtherHost   = "dns_other_host"   // the DNS record carries another DockTail host's key
	RouteBlockedDuplicateRoute = "duplicate_route"  // the same hostname and path on several routes
	RouteBlockedZoneNotVisible = "zone_not_visible" // no zone the API token sees contains the hostname
	RouteBlockedDNSRejected    = "dns_rejected"     // the API refused the DNS record
)

// RouteOutcome is what the provider did with one route.
type RouteOutcome struct {
	ContainerName string
	Hostname      string
	Path          string
	Blocked       string // "" = served, else a RouteBlocked code
}

// Provider reconciles the host's tunnel against the desired routes.
type Provider interface {
	// Reconcile makes Cloudflare match routes: tunnel lookup/create (first
	// call, and again after the tunnel disappeared), ingress, token file,
	// CNAMEs, connection check. routes may be empty: every rule and every owned
	// CNAME is then removed, the tunnel and the token file stay.
	//
	// It detects conflicts itself (foreign DNS record, another host's key,
	// the same hostname+path twice in routes) and skips only the routes
	// involved. It returns nil when everything was applied, else the joined
	// errors. Only a conflict, a DNS record the API refuses for good or a zone
	// that was never visible drops a route; any other API failure aborts the
	// call, so a route that is serving keeps serving. All API work happens here,
	// never in New, so an unreachable API is retried on the next call. One call is bounded: it
	// stops at the first transport error and after 60 seconds at most.
	Reconcile(ctx context.Context, routes []Route) error
	Status() Status
	// Outcomes returns one entry per route of the last Reconcile that got as far
	// as applying the routes. A later failure keeps it: those routes are still
	// what the tunnel serves. Empty before the first one; a route missing from it
	// is neither known to be served nor known to be blocked. Safe to call
	// concurrently with Reconcile; the caller must not modify the result.
	Outcomes() []RouteOutcome
}

// New validates the config locally and makes no API call. It returns
// ErrNoInstance when neither Instance nor EngineID is set.
//
//	func New(cfg Config) (Provider, error)
//
// HostKey returns instance when set, else the first 8 hex characters of
// SHA-256(engineID). instance must match ^[a-z0-9]{1,32}$ (no hyphen: the key is the
// part of the tunnel name after the last hyphen).
//
//	func HostKey(engineID, instance string) (string, error)
