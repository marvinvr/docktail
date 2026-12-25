package types

// ContainerService represents a parsed container with its Tailscale service configuration
type ContainerService struct {
	ContainerID        string
	ContainerName      string
	ServiceEnabled     bool
	ServiceName        string
	ServiceDescription string   // Human-readable Service description synced to the Tailscale Control Plane (admin panel "comment")
	DefaultDescription string   // Image-derived fallback, set only without a description label; never replaces a manual comment
	Port               string   // Tailscale service port (e.g., "443")
	TargetPort         string   // Container/host port to proxy to (e.g., "9080")
	ServiceProtocol    string   // Protocol Tailscale uses (e.g., "https", "http", "tcp")
	ServicePath        string   // HTTP(S) Serve path (for example "/" or "/api")
	Protocol           string   // Protocol the container speaks (e.g., "http", "https", "tcp")
	Tags               []string // Tailscale service tags (e.g., ["tag:container", "tag:web"])
	IPAddress          string
	// MonitorIP/MonitorPort are where the LOCAL health check should probe, set only
	// when it must diverge from IPAddress/TargetPort (the tailscale-serve
	// destination, which is resolved for tailscaled in the host netns and so can be
	// a host-relative 127.0.0.1 the agent can't reach from inside its own
	// container):
	//   - published-port mode: the container's own network IP and container port;
	//   - host-network mode:   the docker host gateway and the container port.
	// Empty for direct mode (IPAddress is already the container IP), when the agent
	// itself shares the host netns (127.0.0.1 works), or when nothing is resolvable.
	MonitorIP   string
	MonitorPort string
	// ProxyProtocol is the PROXY protocol version Tailscale should prepend on
	// TCP forwards (1 or 2). Zero means the header is not sent. Only valid
	// with service-protocol tcp or tls-terminated-tcp; HTTP/HTTPS
	// service-protocol must not set this, or Tailscale serve rejects the config.
	ProxyProtocol int
	// AcceptAppCaps are the app capabilities whose tailnet policy grants Tailscale
	// forwards to the backend in the Tailscale-App-Capabilities header, sorted and
	// without duplicates. Only valid with service-protocol http or https.
	AcceptAppCaps []string
	// HTTPRedirect asks for a plain-HTTP listener on port 80 of the same
	// service that redirects every request to this HTTPS endpoint. Only valid
	// with service-protocol https.
	HTTPRedirect bool
	// RedirectTo is set only on the port-80 endpoint the Tailscale reconciler
	// derives from an HTTPRedirect service, never by label parsing. It is the
	// Serve redirect target, e.g. "308:https://web.tail1234.ts.net${REQUEST_URI}".
	RedirectTo       string
	FunnelEnabled    bool   // Enable Tailscale Funnel (public internet access)
	FunnelIPAddress  string // Backend address for FunnelTargetPort; can differ from IPAddress with published ports
	FunnelPort       string // Container port for funnel (separate from service port)
	FunnelTargetPort string // Host port that maps to FunnelPort
	FunnelFunnelPort string // Public-facing port (443, 8443, or 10000 for HTTPS)
	FunnelProtocol   string // Funnel protocol (https, tcp, tls-terminated-tcp)
	FunnelPath       string // HTTP(S) Funnel path (for example "/" or "/webhook")
	// CloudLabels holds the container's docktail.cloud.* labels verbatim (nil
	// when it has none). Only the optional DockTail Cloud module reads them; the
	// Tailscale reconciler ignores them.
	CloudLabels map[string]string

	// ContainerPort is the container port the service's port label names, before
	// it is resolved to TargetPort. The cloud module matches Cloudflare routes to
	// a service by it.
	ContainerPort string
	// CloudflareRoutes and CloudflarePort are set only for the cloud module,
	// never for the reconciler. CloudflareRoutes are the Cloudflare routes to this
	// service's container port. CloudflarePort is that port on a Cloudflare-only
	// service: one with no Tailscale service on the port, so no ServiceName.
	CloudflareRoutes []CloudflareRoute
	CloudflarePort   string
}

// CloudflareRoute is one public hostname and path a container's labels ask for.
type CloudflareRoute struct {
	Hostname string
	Path     string // "" = all paths
}

// TailscaleServiceConfig represents the JSON structure for Tailscale service configuration
type TailscaleServiceConfig struct {
	Version  string                       `json:"version"`
	Services map[string]ServiceDefinition `json:"services"`
}

// ServiceDefinition defines a single Tailscale service
type ServiceDefinition struct {
	Endpoints map[string]string `json:"endpoints"`
}

// Labels for container discovery
const (
	LabelEnable           = "docktail.service.enable"
	LabelService          = "docktail.service.name"
	LabelDescription      = "docktail.service.description"
	LabelPort             = "docktail.service.service-port"
	LabelServiceProtocol  = "docktail.service.service-protocol"
	LabelServicePath      = "docktail.service.path"
	LabelTarget           = "docktail.service.port"
	LabelTargetProtocol   = "docktail.service.protocol"
	LabelProxyProtocol    = "docktail.service.proxy-protocol"
	LabelAcceptAppCaps    = "docktail.service.accept-app-caps" // Comma-separated app capabilities forwarded to the backend
	LabelHTTPRedirect     = "docktail.service.http-redirect"   // "true": redirect http:// on port 80 to the HTTPS endpoint
	LabelTags             = "docktail.tags"
	LabelFunnelEnable     = "docktail.funnel.enable"
	LabelFunnelPort       = "docktail.funnel.port"        // Container port (like service.port)
	LabelFunnelFunnelPort = "docktail.funnel.funnel-port" // Public port (443, 8443, 10000)
	LabelFunnelProtocol   = "docktail.funnel.protocol"
	LabelFunnelPath       = "docktail.funnel.path"
	LabelDirect           = "docktail.service.direct"  // Direct container IP proxying (default: true, set to "false" to use published ports)
	LabelNetwork          = "docktail.service.network" // Docker network to use for container IP (default: bridge or first available)
)

// DockTail Cloud labels. They only matter with DOCKTAIL_CLOUD_KEY set, and
// never change what the reconciler serves on the tailnet.
const (
	LabelCloudPrefix            = "docktail.cloud."
	LabelCloudIgnore            = "docktail.cloud.ignore"              // "true": Cloud never monitors this container
	LabelCloudLogs              = "docktail.cloud.logs"                // "off": never capture incident log excerpts
	LabelCloudCheckKind         = "docktail.cloud.check.kind"          // local check kind: tcp or http
	LabelCloudCheckPath         = "docktail.cloud.check.path"          // HTTP check path (implies kind http)
	LabelCloudCheckExpectStatus = "docktail.cloud.check.expect-status" // HTTP status that counts as up (implies kind http)
)

// Cloudflare Tunnel labels. They only matter with CLOUDFLARE_API_TOKEN set, and
// never change what the reconciler serves on the tailnet. Besides the
// unnumbered form, each route label exists numbered:
// docktail.cloudflare.<N>.hostname, .port, .protocol and .path.
const (
	LabelCloudflarePrefix   = "docktail.cloudflare."
	LabelCloudflareEnable   = "docktail.cloudflare.enable"   // "true": publish through the host's tunnel (gates both forms)
	LabelCloudflareHostname = "docktail.cloudflare.hostname" // public hostname, e.g. app.example.com
	LabelCloudflarePort     = "docktail.cloudflare.port"     // backend container port
	LabelCloudflareProtocol = "docktail.cloudflare.protocol" // http, https or https+insecure
	LabelCloudflarePath     = "docktail.cloudflare.path"     // optional path prefix
	LabelCloudflareAddress  = "docktail.cloudflare.address"  // network_mode: host only, required there: the IP the app listens on
)
