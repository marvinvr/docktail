package cloud

import (
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/marvinvr/docktail/cloud/proto"
	"github.com/marvinvr/docktail/cloudflare"
	apptypes "github.com/marvinvr/docktail/types"
)

// cloudflareSource is the part of the Cloudflare provider the collector
// reports: the tunnel's state and what became of each route. Both answer from
// memory, so a snapshot costs no Cloudflare API call.
type cloudflareSource interface {
	Status() cloudflare.Status
	Outcomes() []cloudflare.RouteOutcome
}

// SetCloudflare attaches the Cloudflare Tunnel provider. Call it before Run and
// before the first reconcile; without it nothing about Cloudflare is reported.
func (c *Collector) SetCloudflare(src cloudflareSource) { c.cloudflare = src }

// routesUnknownGrace is how long after the start snapshots stay partial while
// the Cloudflare provider has not applied the routes yet.
const routesUnknownGrace = 10 * time.Minute

// snapshot wraps services with the state of the host's Cloudflare Tunnel.
//
// The cloud takes a route missing from a full snapshot as gone. Until the
// provider applied the routes once after a start, none has a known state and
// every one is missing, so the snapshot is sent as a partial one: otherwise an
// agent restart would drop the routes and their history in the cloud. That ends
// after routesUnknownGrace, as a provider that never succeeds (a revoked token)
// must not keep the cloud from learning about removed services.
func (c *Collector) snapshot(services []proto.Service, full bool) proto.Snapshot {
	tunnel := c.cloudflareTunnel()
	if tunnel != nil && c.cloudflare.Status().LastSuccessAt.IsZero() && time.Since(c.createdAt) < routesUnknownGrace {
		full = false
	}
	return proto.Snapshot{Services: services, Full: full, Cloudflare: tunnel}
}

func (c *Collector) cloudflareTunnel() *proto.CloudflareTunnel {
	if c.cloudflare == nil {
		return nil
	}
	s := c.cloudflare.Status()
	// PublicError, not LastError: the latter names hostnames and containers, also
	// those labelled docktail.cloud.ignore, and quotes API answers.
	//
	// The wire has no warning field: a degraded tunnel with every route served
	// and a last_error is one. It goes first, so a long list of blocked routes
	// cannot cut it off.
	lastError := s.PublicError
	if s.Warning != "" {
		lastError = "warning: " + s.Warning
		if s.PublicError != "" {
			lastError += "; " + s.PublicError
		}
	}
	return &proto.CloudflareTunnel{
		Name:        s.TunnelName,
		State:       s.State,
		Connections: s.Connections,
		Routes:      s.Routes,
		LastError:   wireCloudflareError(lastError),
	}
}

// maxCloudflareErrorBytes bounds the error text on the wire: one message per
// blocked route adds up on a host with many.
const maxCloudflareErrorBytes = 1024

// cloudflareIDRegex matches the IDs a Cloudflare API error can quote from the
// request path: tunnel IDs (UUIDs) and account, zone and record IDs (32 hex).
var cloudflareIDRegex = regexp.MustCompile(`(?i)\b(?:[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}|[0-9a-f]{32})\b`)

// wireCloudflareError removes Cloudflare IDs from an error message, which stay
// on the host, and bounds its length.
func wireCloudflareError(msg string) string {
	msg = cloudflareIDRegex.ReplaceAllString(msg, "<id>")
	if len(msg) > maxCloudflareErrorBytes {
		msg = strings.ToValidUTF8(msg[:maxCloudflareErrorBytes], "") + "…"
	}
	return msg
}

// cloudflareRouteKey identifies a route by container name, not ID, so a
// recreated container keeps its routes' state until the next reconcile.
type cloudflareRouteKey struct{ container, hostname, path string }

// cloudflareRouteStates indexes the provider's last outcomes: "" for a served
// route, else why it is blocked.
func (c *Collector) cloudflareRouteStates() map[cloudflareRouteKey]string {
	if c.cloudflare == nil {
		return nil
	}
	states := make(map[cloudflareRouteKey]string)
	for _, o := range c.cloudflare.Outcomes() {
		states[cloudflareRouteKey{o.ContainerName, o.Hostname, o.Path}] = o.Blocked
	}
	return states
}

// wireCloudflareRoutes maps a service's routes onto the wire, sorted and
// capped. A route the provider has no outcome for (not reconciled yet, or its
// container is stopped) is left out: an empty state would claim it is served.
func wireCloudflareRoutes(cs *apptypes.ContainerService, states map[cloudflareRouteKey]string) []proto.CloudflareRoute {
	var out []proto.CloudflareRoute
	seen := make(map[apptypes.CloudflareRoute]bool, len(cs.CloudflareRoutes))
	for _, r := range cs.CloudflareRoutes {
		state, known := states[cloudflareRouteKey{cs.ContainerName, r.Hostname, r.Path}]
		if !known || seen[r] {
			continue
		}
		seen[r] = true
		out = append(out, proto.CloudflareRoute{Hostname: r.Hostname, Path: r.Path, State: state})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Hostname != out[j].Hostname {
			return out[i].Hostname < out[j].Hostname
		}
		return out[i].Path < out[j].Path
	})
	if len(out) > proto.MaxCloudflareRoutesPerService {
		out = out[:proto.MaxCloudflareRoutesPerService]
	}
	return out
}

// cloudflareServiceKey is the key of a service published through Cloudflare
// alone. It uses the container name and the labelled port, so it survives the
// container being recreated.
func cloudflareServiceKey(containerName, port string) string {
	return containerName + ":cloudflare:" + port
}

// cloudflareKeysFromAttrs derives the service keys of a Cloudflare-only
// container from a docker event's attributes, which carry its labels, for an
// event that arrives before the container is in a snapshot.
func (c *Collector) cloudflareKeysFromAttrs(attrs map[string]string) []string {
	name := strings.TrimSpace(attrs["name"])
	if c.cloudflare == nil || name == "" {
		return nil
	}
	var keys []string
	for _, port := range c.docker.CloudflareOnlyPorts(attrs) {
		keys = append(keys, cloudflareServiceKey(name, port))
	}
	return keys
}
