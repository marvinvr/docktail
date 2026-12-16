package proto

import (
	"encoding/json"
	"fmt"
)

// MessageType is the discriminator on an [Envelope].
type MessageType string

// Agent -> Cloud message types.
const (
	TypeHello          MessageType = "hello"           // first frame after connect
	TypeSnapshot       MessageType = "snapshot"        // full state after each reconcile
	TypeContainers     MessageType = "containers"      // non-docktail container inventory (metadata only)
	TypeEvent          MessageType = "event"           // a single docker failure signal
	TypeCheckResults   MessageType = "check_results"   // batched local-vantage probes
	TypeLogExcerpt     MessageType = "log_excerpt"     // opt-in last N lines on incident
	TypeHeartbeat      MessageType = "heartbeat"       // liveness, every HeartbeatInterval
	TypeHostMetrics    MessageType = "host_metrics"    // periodic whole-host resource vitals
	TypeTailnet        MessageType = "tailnet"         // local netmap view: peer device liveness
	TypeTailnetControl MessageType = "tailnet_control" // Tailscale control-plane service state, answered on request
)

// Cloud -> Agent message types.
const (
	TypeHelloAck     MessageType = "hello_ack"     // accept/reject + assigned host id
	TypeConfig       MessageType = "config"        // check config + log opt-in flags
	TypeTailnetProbe MessageType = "tailnet_probe" // ask the agent to refresh Tailscale control-plane service state
)

// Envelope wraps every frame on the wire. Payload is the JSON of the concrete
// message identified by Type.
type Envelope struct {
	Type    MessageType     `json:"type"`
	TS      int64           `json:"ts"` // unix milliseconds the frame was produced
	Payload json.RawMessage `json:"payload"`
}

// Encode marshals msg into an Envelope of the given type at time tsMillis.
func Encode(t MessageType, tsMillis int64, msg any) ([]byte, error) {
	p, err := json.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("proto: marshal payload %s: %w", t, err)
	}
	return json.Marshal(Envelope{Type: t, TS: tsMillis, Payload: p})
}

// Decode unmarshals dst from an Envelope's payload.
func (e Envelope) Decode(dst any) error {
	if err := json.Unmarshal(e.Payload, dst); err != nil {
		return fmt.Errorf("proto: unmarshal %s payload: %w", e.Type, err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Agent -> Cloud
// ---------------------------------------------------------------------------

// Hello is the first frame. Identity is the Docker engine ID fingerprint; the
// Tailscale node ID is a mutable attribute (can lag at boot) and the hostname
// is display-only.
type Hello struct {
	ProtocolVersion  int      `json:"protocol_version"`
	Fingerprint      string   `json:"fingerprint"`                 // docker engine ID — the host identity & billable unit
	TailscaleNodeID  string   `json:"tailscale_node_id,omitempty"` // mutable attribute, may be empty at boot
	Tailnet          string   `json:"tailnet,omitempty"`           // tailnet name (e.g. "tail1234.ts.net") — groups hosts that share a control plane; empty ⇒ unknown/no tailnet
	Hostname         string   `json:"hostname,omitempty"`          // display-only, may collide
	AgentVersion     string   `json:"agent_version,omitempty"`
	DockerVersion    string   `json:"docker_version,omitempty"`
	TailscaleVersion string   `json:"tailscale_version,omitempty"`
	Capabilities     []string `json:"capabilities,omitempty"` // e.g. ["http_checks","log_capture"]

	// Static host specs, read once from `docker info` at agent start (display-only).
	OS            string `json:"os,omitempty"`              // docker Info.OperatingSystem, e.g. "Ubuntu 22.04.3 LTS"
	KernelVersion string `json:"kernel_version,omitempty"`  // docker Info.KernelVersion
	Arch          string `json:"arch,omitempty"`            // docker Info.Architecture, e.g. "x86_64"/"aarch64"
	CPUCores      int    `json:"cpu_cores,omitempty"`       // docker Info.NCPU
	MemTotalBytes int64  `json:"mem_total_bytes,omitempty"` // docker Info.MemTotal
}

// Snapshot is the set of monitored services the agent sees. The agent is
// stateless; the cloud diffs snapshots against the catalog to detect
// added/removed/changed services.
//
// Full distinguishes an authoritative snapshot from a partial refresh. A full
// snapshot (the agent's self-discovery, which includes stopped containers) is
// the source of truth for presence: the cloud upserts the listed services and
// treats any catalogued service absent from it as removed. A partial snapshot
// (e.g. the post-reconcile refresh, which only sees running services) upserts
// for enrichment but never drives removals, so a stopped container is not
// mistaken for a deleted one.
type Snapshot struct {
	Services []Service `json:"services"`
	Full     bool      `json:"full"`

	// Cloudflare is the state of the host's Cloudflare Tunnel. Nil ⇒ the agent's
	// Cloudflare provider is off, or the agent predates the field (see
	// [CapCloudflareRoutes]).
	Cloudflare *CloudflareTunnel `json:"cloudflare,omitempty"`
}

// CloudflareTunnel is the agent's view of the one Cloudflare Tunnel it manages
// for the host. It explains a route that does not answer; the evidence is the
// cloud's own public probe. It carries no tunnel ID, token or backend address.
type CloudflareTunnel struct {
	Name        string `json:"name"`
	State       string `json:"state"`       // starting | ok | degraded | error
	Connections int    `json:"connections"` // connector connections Cloudflare reports; 0 ⇒ no connector
	Routes      int    `json:"routes"`      // routes in the tunnel's ingress list
	LastError   string `json:"last_error,omitempty"`
}

// Service is one docktail-labeled service as the agent sees it. Mirrors the
// reconciler's view plus runtime status.
type Service struct {
	// Identity (stable within a host).
	Key           string `json:"key"`          // stable key within host (service name + port, else container/funnel key)
	ServiceName   string `json:"service_name"` // tailscale service name (e.g. "svc:myapp")
	ContainerID   string `json:"container_id"`
	ContainerName string `json:"container_name"`
	Image         string `json:"image"`
	ImageTag      string `json:"image_tag,omitempty"`

	// Compose grouping.
	ComposeProject string `json:"compose_project,omitempty"`
	ComposeService string `json:"compose_service,omitempty"`

	// Network / exposure.
	FQDN       string `json:"fqdn,omitempty"` // tailnet FQDN (e.g. myapp.tailnet.ts.net)
	IPAddress  string `json:"ip_address,omitempty"`
	Port       string `json:"port,omitempty"`        // tailscale service port
	TargetPort string `json:"target_port,omitempty"` // container/host port behind it
	// CheckIP/CheckPort, when set, are where the agent's LOCAL health check probes,
	// overriding IPAddress/TargetPort for the probe only. Set when the serve target
	// is a host-relative 127.0.0.1 the agent can't reach from inside its own
	// container: published-port services → the container's own IP:port; host-network
	// services → the docker host gateway:containerPort. Empty ⇒ probe IPAddress/
	// TargetPort (direct mode, or the agent on the host netns). Not used by serve.
	CheckIP      string   `json:"check_ip,omitempty"`
	CheckPort    string   `json:"check_port,omitempty"`
	ServiceProto string   `json:"service_protocol,omitempty"` // protocol tailscale serves (https/http/tcp)
	Protocol     string   `json:"protocol,omitempty"`         // protocol the container speaks
	Tags         []string `json:"tags,omitempty"`
	Networks     []string `json:"networks,omitempty"`

	// Funnel (public internet exposure). FunnelPort is the PUBLIC port Tailscale
	// listens on (443/8443/10000), not the container port behind it.
	//
	// FunnelHostname is this node's public MagicDNS name — the host part of the
	// URL the funnel actually answers on, e.g. "box.tail1234.ts.net". It is the
	// agent telling the cloud where its own exposure lives; the cloud never
	// derives or guesses it, and probes nothing without it. Empty ⇒ the agent
	// could not read the name (no tailnet yet), or predates the field, and the
	// public vantage stays not_configured. See [CapFunnelHostname].
	FunnelEnabled  bool   `json:"funnel_enabled"`
	FunnelPort     string `json:"funnel_port,omitempty"`
	FunnelProtocol string `json:"funnel_protocol,omitempty"`
	FunnelPath     string `json:"funnel_path,omitempty"`
	FunnelHostname string `json:"funnel_hostname,omitempty"`

	// CloudflareRoutes are the public hostnames the host's Cloudflare Tunnel
	// publishes for this service's target port, at most
	// [MaxCloudflareRoutesPerService]. A container with no other service on that
	// port is reported as a Cloudflare-only service: key
	// "<container>:cloudflare:<port>" and an empty ServiceName.
	CloudflareRoutes []CloudflareRoute `json:"cloudflare_routes,omitempty"`

	// Runtime status from docker.
	State        string `json:"state"`                   // running/exited/restarting/paused/created
	DockerHealth string `json:"docker_health,omitempty"` // healthy/unhealthy/starting (if container has a healthcheck)
	RestartCount int    `json:"restart_count,omitempty"`

	// Live resource usage from `docker stats` (current value, sampled per
	// snapshot). CPUPercent is a pointer so a genuine 0% (an idle container) is
	// distinct from "not sampled" (nil — e.g. the container isn't running, or the
	// first sample, which has no prior reading to delta against). Memory is zero
	// only when unsampled, since a running container's working set is never 0.
	CPUPercent    *float64 `json:"cpu_percent,omitempty"`     // container CPU usage as % of all host cores
	MemUsageBytes int64    `json:"mem_usage_bytes,omitempty"` // working set (usage minus inactive file cache)
	MemLimitBytes int64    `json:"mem_limit_bytes,omitempty"` // effective limit (container limit, else host total)

	// LabelIntent is what the container's own docktail.cloud.* labels ask for
	// this service. The agent has ALREADY applied it on top of [Config] (label
	// wins for its own setting); the cloud receives it to know which settings
	// are label-controlled. Nil ⇒ no valid cloud label. See [LabelIntent].
	LabelIntent *LabelIntent `json:"label_intent,omitempty"`
}

// CloudflareRoute is one public hostname (and optional path prefix) of a
// service, as the agent's Cloudflare provider last reconciled it. A route whose
// outcome is not known yet is not reported.
type CloudflareRoute struct {
	Hostname string `json:"hostname"`        // lowercase FQDN, as the agent normalized it
	Path     string `json:"path,omitempty"`  // "" = all paths; else literal prefix
	State    string `json:"state,omitempty"` // "" = served; else a RouteBlocked* code
}

// LabelIntent is the DockTail Cloud intent a container declares in its own
// labels, where the rest of its configuration lives. Every field is optional
// and names one label; an empty field means the label is absent (or its value
// was invalid and dropped by the agent).
//
// The agent is the one that applies it: for the service it overrides the
// matching field of the cloud-pushed [Config] — label wins for its own setting,
// and a setting with no label keeps the cloud's value. The cloud never echoes
// label intent back in a Config; it only records it (validated with
// [SanitizeLabelIntent]) to show which settings are set by label, and to keep
// its own server-side gates no looser than the label.
//
//   - Logs (docktail.cloud.logs) is only ever [LogModeOff]: a label can switch
//     incident log capture off for the service, never on. Enabling capture stays
//     a workspace decision.
//   - CheckKind / CheckPath / CheckExpectStatus (docktail.cloud.check.kind,
//     .path, .expect-status) shape the local check exactly like the matching
//     [CheckConfig] fields, under the same bounds. A path or expected status
//     without a kind implies "http"; with kind "tcp" the agent drops them.
//
// docktail.cloud.ignore=true is not carried here: an ignored container is not a
// service at all, and is reported in [Containers] with LabelIgnored set.
type LabelIntent struct {
	Logs              string `json:"logs,omitempty"`                // LogModeOff only
	CheckKind         string `json:"check_kind,omitempty"`          // tcp/http
	CheckPath         string `json:"check_path,omitempty"`          // bounded relative HTTP path (see ValidateHTTPPath)
	CheckExpectStatus int    `json:"check_expect_status,omitempty"` // 100–599
}

// Containers is the inventory of NON-docktail containers the agent sees on the
// host — every running/stopped container that is not reported as a docktail
// [Service], including one labelled docktail.cloud.ignore=true. Unlike [Snapshot] (the monitored service catalog), these carry only
// descriptive, read-only metadata: there are no checks, vantages, or incidents
// for them, so the cloud never alerts on them. Like Snapshot, a Full message is
// authoritative for presence — the cloud upserts the listed containers and
// treats any catalogued container absent from a full message as gone from
// Docker. This frame is additive and metadata-only; it changes no existing
// message and ProtocolVersion stays 1.
type Containers struct {
	Containers []Container `json:"containers"`
	Full       bool        `json:"full"`
}

// Container is one non-docktail container as the agent sees it: limited,
// read-only metadata only — no exec/deploy surface. Identity is the docker
// ContainerID (stable within a host).
type Container struct {
	ContainerID string `json:"container_id"`       // docker container id (short) — identity within host
	IsAgent     bool   `json:"is_agent,omitempty"` // true for the container running this reporting agent
	// LabelIgnored marks a container labelled docktail.cloud.ignore=true. It is
	// never reported as a [Service] (even if it publishes one), and the cloud
	// never monitors it: it cannot be watched.
	LabelIgnored   bool     `json:"label_ignored,omitempty"`
	Name           string   `json:"name"`
	Image          string   `json:"image"`
	ImageTag       string   `json:"image_tag,omitempty"`
	State          string   `json:"state"`            // running/exited/restarting/paused/created
	Status         string   `json:"status,omitempty"` // human status line, e.g. "Up 3 hours (healthy)"
	Health         string   `json:"health,omitempty"` // healthy/unhealthy/starting (best-effort, may be empty)
	ComposeProject string   `json:"compose_project,omitempty"`
	ComposeService string   `json:"compose_service,omitempty"`
	Ports          []string `json:"ports,omitempty"`      // published/exposed port mappings, e.g. "0.0.0.0:8080->80/tcp"
	CreatedAt      int64    `json:"created_at,omitempty"` // unix seconds the container was created

	// Live resource usage from `docker stats` (running containers only),
	// mirroring [Service]. CPUPercent is a pointer so a genuine 0% (an idle
	// container) is distinct from "unknown" (nil — not running, or the first
	// sample with no prior reading to delta against).
	CPUPercent    *float64 `json:"cpu_percent,omitempty"`
	MemUsageBytes int64    `json:"mem_usage_bytes,omitempty"`
	MemLimitBytes int64    `json:"mem_limit_bytes,omitempty"`
}

// Event is a single docker-side failure signal. The kind is the product —
// "why", not just "down".
type Event struct {
	Kind          EventKind `json:"kind"`
	ServiceKey    string    `json:"service_key,omitempty"`
	ContainerID   string    `json:"container_id"`
	ContainerName string    `json:"container_name,omitempty"`
	ExitCode      *int      `json:"exit_code,omitempty"`     // for die
	RestartCount  int       `json:"restart_count,omitempty"` // for restart_loop
	HealthStatus  string    `json:"health_status,omitempty"` // for health_status
	Message       string    `json:"message,omitempty"`
	OccurredAt    int64     `json:"occurred_at"` // unix ms
	// ContainerRunning is set on oom: whether the container's main process was
	// still running when the agent inspected it. Docker emits `oom` for ANY
	// process the kernel kills in the container's cgroup, so true means a child
	// (a worker, a transcoder) died and the container itself kept serving. nil
	// when the inspect failed, or from an agent that predates the field.
	ContainerRunning *bool `json:"container_running,omitempty"`
	// OOMKilled is set on die: an oom event for this container immediately
	// preceded the exit, so the exit is the OOM kill. The oom event alone cannot
	// say so — it can arrive before Docker has processed the exit.
	OOMKilled bool `json:"oom_killed,omitempty"`
}

// EventKind enumerates the docker failure signals the agent forwards.
type EventKind string

const (
	EventDie          EventKind = "die"           // container exited (carries exit code)
	EventOOM          EventKind = "oom"           // out-of-memory kill
	EventHealthStatus EventKind = "health_status" // docker healthcheck transition
	EventRestartLoop  EventKind = "restart_loop"  // crash-looping
	EventStart        EventKind = "start"
	EventStop         EventKind = "stop"
)

// CheckResults is a batch of local-vantage probe results.
type CheckResults struct {
	Results []CheckResult `json:"results"`
}

// CheckResult is one probe outcome. Vantage is always "local" from the agent;
// the prober contributes "tailnet" and the public probe contributes "public"
// on the cloud side.
type CheckResult struct {
	ServiceKey string `json:"service_key"`
	Vantage    string `json:"vantage"` // VantageLocal from the agent
	Kind       string `json:"kind"`    // tcp/http
	OK         bool   `json:"ok"`
	LatencyMS  int64  `json:"latency_ms"`
	StatusCode int    `json:"status_code,omitempty"` // http
	Class      string `json:"class,omitempty"`       // failure classification (see Classification constants)
	Error      string `json:"error,omitempty"`
	CheckedAt  int64  `json:"checked_at"` // unix ms
}

// LogExcerpt carries the last N lines of a service's logs on incident. Capture
// is opt-in via LogConfig and capped at MaxLogLines / MaxLogBytes.
type LogExcerpt struct {
	ServiceKey  string   `json:"service_key"`
	ContainerID string   `json:"container_id"`
	Lines       []string `json:"lines"`
	ByteSize    int      `json:"byte_size"`
	CapturedAt  int64    `json:"captured_at"` // unix ms
}

// Heartbeat is emitted every HeartbeatInterval and doubles as liveness.
type Heartbeat struct {
	Uptime int64 `json:"uptime_seconds,omitempty"`
}

// HostMetrics is a periodic sample of whole-host resource utilization, read by
// the agent from the host's own /proc and /sys — the machine, NOT the sum of
// containers (the latter is per-Service CPUPercent/MemUsageBytes). In a normal
// Linux container the system-wide /proc files are the host's, so the agent reads
// true host utilization with no extra mounts; on Docker Desktop they reflect the
// LinuxKit VM, and on platforms without sensors temperature is simply absent.
//
// Every field is optional and best-effort: an agent that cannot read a sensor
// (old agent, no thermal zone, restricted /sys) omits it and the cloud stores it
// as NULL. Like the other agent->cloud frames it is descriptive metadata only —
// no exec surface — and ProtocolVersion stays 1.
type HostMetrics struct {
	// CPUPercent is utilization across all cores, 0..100 (NOT summed-per-core
	// like a container's CPUPercent). A pointer so a genuine 0% (an idle host) is
	// distinct from "not sampled" (nil — the first sample, with no prior
	// /proc/stat reading to delta against).
	CPUPercent *float64 `json:"cpu_percent,omitempty"`

	// Memory, derived from /proc/meminfo. Used is Total-Available (the kernel's
	// own estimate, which discounts reclaimable cache) so it reflects real
	// pressure, not raw "used". Bytes; zero only when unsampled.
	MemTotalBytes  int64 `json:"mem_total_bytes,omitempty"`
	MemUsedBytes   int64 `json:"mem_used_bytes,omitempty"`
	SwapTotalBytes int64 `json:"swap_total_bytes,omitempty"` // 0 ⇒ no swap configured
	SwapUsedBytes  int64 `json:"swap_used_bytes,omitempty"`

	// Load averages from /proc/loadavg (1/5/15 min). Pointers so a genuine 0.0
	// (idle) is distinct from "not sampled".
	Load1  *float64 `json:"load1,omitempty"`
	Load5  *float64 `json:"load5,omitempty"`
	Load15 *float64 `json:"load15,omitempty"`

	// Temperatures from /sys/class/thermal + /sys/class/hwmon, best-effort and
	// often absent (VMs, Docker Desktop). TempMaxC is the hottest reading across
	// all zones — the single number worth a glance; Temps carries the labeled
	// per-zone detail when available.
	TempMaxC *float64      `json:"temp_max_c,omitempty"`
	Temps    []TempReading `json:"temps,omitempty"`

	// Filesystems is per-mount disk usage from /proc/mounts + statfs(2) — the
	// most common self-hosted outage the other vitals cannot see. Best-effort
	// and Linux-only; an agent that cannot enumerate mounts omits it entirely.
	// Capped at MaxFilesystems entries, busiest first.
	Filesystems []Filesystem `json:"filesystems,omitempty"`
}

// TempReading is one labeled temperature sensor reading, in degrees Celsius.
type TempReading struct {
	Label   string  `json:"label"`
	Celsius float64 `json:"celsius"`
}

// Filesystem is one mounted filesystem's capacity, in bytes. Total is
// f_blocks×f_bsize, Used is (f_blocks−f_bfree)×f_bsize and Avail is
// f_bavail×f_bsize, so usage reads exactly like `df`: Used/(Used+Avail) —
// which, unlike Used/Total, is not skewed by the root reserve.
type Filesystem struct {
	Mount      string `json:"mount"`
	TotalBytes int64  `json:"total_bytes,omitempty"`
	UsedBytes  int64  `json:"used_bytes,omitempty"`
	AvailBytes int64  `json:"avail_bytes,omitempty"`
}

// TailnetReport carries the agent's view of its local tailscale netmap: the
// online/offline status of the tailnet devices (peers) it can see, read from
// `tailscale status` over the local daemon (no API key). It is the signal the
// cloud uses to split a silent host into agent_down (the device is still up on
// the tailnet, only the agent process died) vs host_down (the whole host is
// gone): a peer's report of a now-silent host's device is the only external
// liveness signal available. Additive and metadata-only — no exec surface — and
// ProtocolVersion stays 1. Emitted only when the host is on a tailnet; absent ⇒
// the tailnet vantage degrades to not_configured exactly as before.
type TailnetReport struct {
	Peers []TailnetPeer `json:"peers"`
}

// TailnetPeer is one tailnet device as seen in this host's netmap. NodeID is the
// tailscale StableNodeID, matched against hosts.tailscale_node_id on the cloud
// side. Online is the live reachability the coordination server reports;
// LastSeen (unix ms) is when the peer was last seen, set only when offline.
type TailnetPeer struct {
	NodeID   string `json:"node_id"`
	Hostname string `json:"hostname,omitempty"`
	Online   bool   `json:"online"`
	LastSeen int64  `json:"last_seen,omitempty"`
}

// TailnetControlReport is the agent's answer to a [TailnetProbe]: what the
// Tailscale *control plane* says about a set of services, read through the
// Tailscale API with the credentials the OSS agent already holds
// (TAILSCALE_OAUTH_CLIENT_ID/SECRET or TAILSCALE_API_KEY). It is the sole source
// of the cloud's `tailnet` vantage.
//
// Why this and not the host's own `tailscale serve` config: serve state only says
// "this host believes it is serving". It cannot see that the service is awaiting
// admin approval, that its definition was deleted, or that the control plane
// never registered the advertisement — all cases where the host looks healthy and
// nobody can reach the service. The control plane is the authority; the local
// serve config can lie.
//
// The credential never leaves the customer's host: the cloud asks a question and
// receives metadata. Because one host's credentials cover the whole tailnet, the
// cloud polls exactly ONE capable host per (workspace, tailnet) instead of having
// every agent hammer the Tailscale API — see [TailnetProbe].
//
// Available=false means the agent could not answer at all (no credentials, no
// tailnet, API refused). Reason carries a ControlUnavail* code so the UI can
// explain what to do instead of showing a false outage. Additive and
// metadata-only — no exec surface — and ProtocolVersion stays 1. An agent that
// does not advertise [CapTailnetControlAPI] is never probed, so an agent without
// credentials simply yields no tailnet vantage.
type TailnetControlReport struct {
	RequestID string                `json:"request_id,omitempty"` // echoes TailnetProbe.RequestID
	Tailnet   string                `json:"tailnet,omitempty"`    // tailnet this answer covers; scopes which hosts it may be applied to
	Available bool                  `json:"available"`
	Reason    string                `json:"reason,omitempty"` // ControlUnavail*, set only when Available is false
	CheckedAt int64                 `json:"checked_at"`       // unix ms the control plane was read
	Services  []TailnetControlState `json:"services,omitempty"`
}

// TailnetControlState is the control plane's view of ONE service. Exists=false
// means the control plane has no such service definition (HTTP 404) — the
// service is published locally but the tailnet does not know about it.
//
// Hosts is every device the control plane believes advertises this service. The
// cloud resolves per-service health by matching a host's tailscale_node_id
// against these entries: no match ⇒ this host is not advertising, whatever its
// local serve config claims.
type TailnetControlState struct {
	ServiceKey  string               `json:"service_key"`            // echoes the probed key, the cloud's service identity
	ServiceName string               `json:"service_name,omitempty"` // tailscale service name, e.g. "svc:myapp"
	Exists      bool                 `json:"exists"`
	Hosts       []TailnetControlHost `json:"hosts,omitempty"`
	Error       string               `json:"error,omitempty"` // per-service read failure; the cloud holds the previous state rather than inventing an outage
}

// TailnetControlHost is one device advertising a service, as the control plane
// reports it. State is the normalized [ControlState] the agent derived from the
// raw API fields; ApprovalLevel and Configured are the raw strings, carried for
// display and forward-compatibility with control-plane vocabulary the agent does
// not yet recognize.
type TailnetControlHost struct {
	NodeID        string `json:"node_id"` // tailscale StableNodeID, matched against hosts.tailscale_node_id
	State         string `json:"state"`   // ControlState*
	ApprovalLevel string `json:"approval_level,omitempty"`
	Configured    string `json:"configured,omitempty"`
}

// ---------------------------------------------------------------------------
// Cloud -> Agent
// ---------------------------------------------------------------------------

// HelloAck is the cloud's response to [Hello].
type HelloAck struct {
	Accepted      bool       `json:"accepted"`
	HostID        string     `json:"host_id,omitempty"` // server-assigned host UUID
	Reason        RejectCode `json:"reason,omitempty"`  // set when Accepted is false
	ConfigVersion int        `json:"config_version"`    // current config version for this workspace
	ServerTime    int64      `json:"server_time"`       // unix ms, for clock-skew awareness
}

// RejectCode explains a rejected [Hello].
type RejectCode string

const (
	RejectInvalidKey       RejectCode = "invalid_key"
	RejectBlocked          RejectCode = "blocked"            // host row is blocked (per-host revocation)
	RejectDuplicate        RejectCode = "duplicate_identity" // legacy identity-conflict rejection
	RejectEnrollmentClosed RejectCode = "enrollment_closed"  // key is not enrolled for this host and its enrollment window is closed
	RejectProtocolMismatch RejectCode = "protocol_mismatch"
	RejectOverCap          RejectCode = "over_cap" // workspace past host cap grace window
)

// Config pushes per-service check configuration and log-capture settings to the
// agent. There are deliberately no other knobs: no exec, no deploy, no shell.
type Config struct {
	Version int           `json:"version"`
	Checks  []CheckConfig `json:"checks"`
	Logs    LogConfig     `json:"logs"`

	// Unmonitored marks a host the cloud accepts but does not monitor (the
	// workspace is inactive or past its plan host cap). A monitored host omits the field
	// (absent ⇒ monitored, so an old cloud or old agent behaves as before). An
	// agent that sees Unmonitored should throttle to occasional catalog-teaser
	// snapshots plus heartbeats and stop emitting checks/events/log excerpts;
	// the cloud also drops those frames on its side. Checks is empty in an
	// unmonitored config.
	Unmonitored bool `json:"unmonitored,omitempty"`

	// Deprecated: superseded by Logs. Retained for wire compatibility with
	// older agents that only read log_opt_in; new agents prefer Logs when
	// Logs.Mode is set. The cloud no longer populates this field.
	LogOptIn []string `json:"log_opt_in,omitempty"`
}

// LogConfig controls incident log capture. Mode is the workspace default and
// Overrides set a per-service mode; the effective mode for a service is
// Overrides[serviceKey] when present, else Mode. The cloud sends LogModeIncident
// for a workspace that never set the mode; an empty Mode on the wire still means
// LogModeOff, so a malformed or truncated frame fails closed. Continuous capture
// is reserved and not yet emitted.
type LogConfig struct {
	Mode      string            `json:"mode"`                // LogMode*; "" ⇒ LogModeOff
	Overrides map[string]string `json:"overrides,omitempty"` // service_key -> LogMode*
}

// CheckConfig configures a single local-vantage check. The destination is never
// cloud-controlled: the agent derives it from the locally discovered service.
type CheckConfig struct {
	ServiceKey   string `json:"service_key"`
	Kind         string `json:"kind"`           // tcp/http
	Path         string `json:"path,omitempty"` // bounded relative HTTP path; default /
	ExpectStatus int    `json:"expect_status,omitempty"`
	IntervalMS   int64  `json:"interval_ms"`
}

// TailnetProbe asks the agent to read the Tailscale control plane for the listed
// services and answer with a [TailnetControlReport]. It is a REQUEST FOR
// METADATA, not a command: the agent decides whether it can answer, the cloud
// supplies no credentials and no destination beyond service names the agent
// already published, and there is nothing to execute. The metadata-only
// non-goals (no exec, no deploy, no shell) are unchanged.
//
// The cloud drives this instead of letting agents poll on their own so the
// Tailscale API load does not scale with host count: one capable host per
// (workspace, tailnet) is asked on an interval and on catalog changes, and its
// answer covers every service on that tailnet. Agents enforce
// [MinTailnetProbeIntervalMS] locally regardless of what the cloud asks, so a
// buggy or hostile control plane can never turn the customer's own credentials
// into an API-rate-limit incident.
//
// Sent only to agents that advertised [CapTailnetControlAPI] in their Hello. An
// older agent ignores the unknown frame type; the cloud never sends it one.
type TailnetProbe struct {
	RequestID string                `json:"request_id"`
	Services  []TailnetProbeService `json:"services"`
}

// TailnetProbeService names one service to look up. ServiceKey is echoed back so
// the cloud can map the answer to its own catalog without trusting the agent to
// re-derive identity; ServiceName is the tailscale service name to query.
type TailnetProbeService struct {
	ServiceKey  string `json:"service_key"`
	ServiceName string `json:"service_name"`
}

// Cloud-to-agent configuration limits. The frame cap is enforced before JSON
// decoding by the agent; the item and field caps are enforced again after
// decoding and by the control-plane write path.
const (
	MaxCloudFrameBytes      int64 = 256 << 10
	MaxCheckConfigs               = 512
	MaxLogOverrides               = 512
	MaxCheckServiceKeyBytes       = 256
	MaxCheckPathBytes             = 2048
	MinCheckIntervalMS      int64 = 5_000
	DefaultCheckIntervalMS  int64 = 30_000
	MaxCheckIntervalMS      int64 = 300_000

	// MaxTailnetProbeServices bounds one [TailnetProbe]; the cloud pages larger
	// catalogs across successive probes.
	MaxTailnetProbeServices = 512
	// MinTailnetProbeIntervalMS is the floor the AGENT enforces between two
	// control-plane reads, independent of how often the cloud asks. It protects
	// the customer's own Tailscale API quota from a buggy or hostile cloud.
	MinTailnetProbeIntervalMS int64 = 60_000
	// DefaultTailnetProbeIntervalMS is the cloud's polling cadence per
	// (workspace, tailnet). Only locally-up, container-backed service names are
	// included in each sweep, keeping the API load bounded at this cadence.
	DefaultTailnetProbeIntervalMS int64 = 120_000
)

// MaxCloudflareRoutesPerService caps [Service.CloudflareRoutes] (enforced by the
// agent, and again by the cloud on ingest).
const MaxCloudflareRoutesPerService = 16

// ---------------------------------------------------------------------------
// Shared vocabulary
// ---------------------------------------------------------------------------

// Vantages — the three points a service is observed from.
const (
	VantageLocal   = "local"   // agent -> container IP
	VantageTailnet = "tailnet" // Tailscale control plane: is the service advertised and approved?
	VantagePublic  = "public"  // cloud -> Funnel HTTPS probe: is the exposure reachable from the internet?
)

// Probe failure classifications. The classification is the product: "why", not
// "down".
const (
	ClassDNS        = "dns"
	ClassTimeout    = "timeout"
	ClassRefused    = "refused"
	ClassTLS        = "tls"
	ClassHTTP5xx    = "http_5xx"
	ClassHTTPStatus = "http_status" // HTTP answered, but not with the configured expect_status (and not a 5xx)
	ClassACLBlocked = "acl_blocked" // reserved for the deferred Control-API ACL audit; not produced by the tailnet vantage
	ClassContainer  = "container"   // local down -> container problem

	// Tailnet-vantage classes. All are derived from the Tailscale control plane
	// (see [TailnetControlReport]), never from the host's local serve config.
	ClassUnapproved     = "unapproved"      // advertised, but a human still has to approve it in the admin console
	ClassNotAdvertised  = "not_advertised"  // the control plane does not list this host as advertising the service
	ClassMisconfigured  = "misconfigured"   // the control plane has the host but its service config is invalid/incomplete
	ClassServiceMissing = "service_missing" // no such service definition in the tailnet at all

	// Public-vantage classes. The cloud produces these from its own HTTPS probe of
	// a Funnel exposure (see DockTail Cloud docs/vantages.md). They are
	// namespaced rather than reusing the transport classes above because the
	// classification is also the incident's, and a bare `timeout` could not say
	// WHICH layer timed out: the recovery rules ask "is this outage currently
	// explained by the public vantage?" and must never mistake a local probe
	// failure for a Funnel one.
	ClassPublicDNS     = "public_dns"      // the funnel hostname does not resolve to a public address
	ClassPublicTimeout = "public_timeout"  // no answer from the funnel within the probe budget
	ClassPublicRefused = "public_refused"  // the funnel ingress refused the connection
	ClassPublicTLS     = "public_tls"      // TLS handshake/certificate failure at the funnel
	ClassPublicHTTP5xx = "public_http_5xx" // reachable, but the exposure answered 5xx
	ClassPublicTunnel  = "public_tunnel"   // Cloudflare has no connector for the host's tunnel

	// Deprecated: ClassServe was emitted by the removed `tailscale serve` vantage.
	// Recognized so pre-existing incidents and stored rows still render; never
	// produced. See DockTail Cloud docs/vantages.md.
	ClassServe = "serve"
)

// Reasons the public vantage has nothing to say about a service — stored on the
// public service_status row so the UI can explain an empty cell instead of
// showing a phantom verdict. They are the public counterpart of the
// ControlUnavail* codes, and like those they name the fix rather than the fault.
const (
	// PublicUnavailNotFunneled is the common case: the service is not exposed to
	// the public internet at all, so there is nothing to probe.
	PublicUnavailNotFunneled = "not_funneled"
	// PublicUnavailAgentOutdated marks a funnelled service on a host whose agent
	// predates [CapFunnelHostname] — it never reports where its funnel answers,
	// so the cloud has no destination. Upgrade the agent.
	PublicUnavailAgentOutdated = "agent_outdated"
	// PublicUnavailNoHostname marks a current agent that reported no funnel
	// hostname: the node has no MagicDNS name yet (not logged in, MagicDNS off).
	PublicUnavailNoHostname = "no_hostname"
	// PublicUnavailUnsupportedProtocol marks a `tcp`/`tls-terminated-tcp` funnel.
	// Tailscale's public ingress accepts the TCP connection itself, so a connect
	// test would read healthy with the node gone — a check that cannot fail is
	// worse than no check. Only HTTP(S) funnels are probed.
	PublicUnavailUnsupportedProtocol = "unsupported_protocol"
	// PublicUnavailUnsupportedTarget marks a funnel the cloud refuses to probe
	// because the reported destination is not a public Tailscale funnel endpoint
	// (a non-`ts.net` hostname, or a funnel port Tailscale never serves).
	PublicUnavailUnsupportedTarget = "unsupported_target"
	// PublicUnavailDisabled marks a deployment that switched the vantage off
	// (PUBLIC_PROBE_INTERVAL_MS=0, e.g. no outbound egress). Written once at boot
	// so a verdict from before the switch cannot outlive the thing that produced
	// it; the next boot with probing enabled reverses it.
	PublicUnavailDisabled = "probe_disabled"
	// PublicUnavailAccessProtected marks a Cloudflare route behind Cloudflare
	// Access: the edge answers with a login redirect without asking the origin.
	PublicUnavailAccessProtected = "access_protected"
	// PublicUnavailEdgeChallenge marks a Cloudflare route whose edge answers the
	// probe with a challenge instead of passing it to the origin.
	PublicUnavailEdgeChallenge = "edge_challenge"
	// PublicUnavailEdgeCached marks a Cloudflare route answered from the edge
	// cache, which says nothing about the origin.
	PublicUnavailEdgeCached = "edge_cached"
	// PublicUnavailNotCloudflare marks a Cloudflare route whose hostname resolves
	// outside Cloudflare's edge ranges. The cloud does not dial it.
	PublicUnavailNotCloudflare = "not_cloudflare"
)

// Why the agent does not serve a Cloudflare route ([CloudflareRoute.State]). A
// blocked route is never probed: its hostname may belong to someone else.
const (
	RouteBlockedDNSConflict    = "dns_conflict"     // the hostname has a DNS record DockTail does not manage
	RouteBlockedDNSOtherHost   = "dns_other_host"   // the hostname's DNS record belongs to another DockTail host
	RouteBlockedDuplicateRoute = "duplicate_route"  // several containers claim the same hostname and path
	RouteBlockedZoneNotVisible = "zone_not_visible" // no zone the API token sees contains the hostname
	RouteBlockedDNSRejected    = "dns_rejected"     // Cloudflare refused the DNS record
)

// Tailnet control-plane service states, as normalized by the agent from the
// Tailscale API. They mirror the states Tailscale itself shows in the admin
// console. Unrecognized states from a newer control plane are passed
// through verbatim and treated as [ControlStateUnknown] by the cloud.
const (
	ControlStateConnected       = "connected"           // advertised and approved — reachable
	ControlStatePendingApproval = "pending_approval"    // advertised, awaiting admin approval — NOT reachable
	ControlStateNeedsConfig     = "needs_configuration" // host known, config invalid or missing
	ControlStatePreApproved     = "pre_approved"        // auto-approved but not yet advertising
	ControlStateDraining        = "draining"            // deliberately winding down; existing conns still served
	ControlStateNotAdvertised   = "not_advertised"      // control plane knows the service, not this host
	ControlStateNoService       = "no_service"          // no such service definition in the tailnet
	ControlStateUnknown         = "unknown"             // could not be determined
)

// The [Hello.Capabilities] entries for the tailnet vantage. They are deliberately
// TWO entries, because the cloud must tell three states apart and one flag
// cannot:
//
//   - neither                 ⇒ the agent predates the tailnet vantage
//     ([ControlUnavailAgentOutdated])
//   - CapTailnetControl alone ⇒ a current agent with no Tailscale API
//     credentials ([ControlUnavailNoCredentials])
//   - both                    ⇒ the agent can be probed
//
// Collapsing them would make "no credentials" — the common case, and the one
// with a two-line fix — indistinguishable from "your agent is too old", sending
// the operator after a problem they do not have.
const (
	// CapTailnetControl means the agent understands the [TailnetProbe] frame.
	// Advertised unconditionally by every agent that has this code, credentials
	// or not, so it is a pure version marker.
	CapTailnetControl = "tailnet_control"
	// CapTailnetControlAPI means the agent ALSO holds Tailscale API credentials
	// and can actually answer a probe. The cloud probes only agents advertising
	// it, so an agent is never asked a question it cannot answer.
	CapTailnetControlAPI = "tailnet_control_api"
)

// CapFunnelHostname means the agent reports [Service.FunnelHostname] — where its
// Funnel exposure actually answers on the public internet. It is a pure version
// marker, advertised whether or not any service is funnelled, and it exists for
// the same reason the tailnet capability is split in two: without it a funnelled
// service with no hostname would be indistinguishable from an agent too old to
// have the field, and the UI would tell an operator with a current agent to
// upgrade it. See [PublicUnavailAgentOutdated] / [PublicUnavailNoHostname].
const CapFunnelHostname = "funnel_hostname"

// CapCloudflareRoutes means the agent reports [Service.CloudflareRoutes] and
// [Snapshot.Cloudflare]. Like [CapFunnelHostname] it is a pure version marker,
// advertised whether or not the Cloudflare provider is on.
const CapCloudflareRoutes = "cloudflare_routes"

// CapHostDisk means the agent reports [HostMetrics.Filesystems]. Like
// [CapFunnelHostname] it is a pure version marker, advertised whenever the agent
// can enumerate mounts at all: without it "no filesystem is readable here" and
// "this agent is too old to look" would be indistinguishable, and the host page
// would tell an operator with a current agent to upgrade it.
const CapHostDisk = "host_disk"

// Reasons a [TailnetControlReport] carries Available=false. The cloud surfaces
// these verbatim so the UI can tell the operator what to fix rather than showing
// a phantom outage.
const (
	// ControlUnavailNoCredentials is the common case: a working agent with no
	// Tailscale API credentials. Sent by an agent that lost its credentials after
	// connecting, and synthesized by the cloud for a host advertising
	// [CapTailnetControl] without [CapTailnetControlAPI] — which is how it is
	// normally reached, since such a host is never probed.
	ControlUnavailNoCredentials = "no_credentials"
	ControlUnavailNoTailnet     = "no_tailnet"   // the host is not on a tailnet
	ControlUnavailUnauthorized  = "unauthorized" // 401 — credentials rejected
	ControlUnavailForbidden     = "forbidden"    // 403 — credentials lack the Services read scope
	ControlUnavailRateLimited   = "rate_limited" // 429 — backing off
	ControlUnavailAPIError      = "api_error"    // anything else (network, 5xx, unparseable)

	// ControlUnavailAgentOutdated is synthesized BY THE CLOUD for a host whose
	// agent predates the tailnet vantage (it advertises neither capability). It
	// never appears on the wire: an agent able to send it would by definition be
	// new enough not to need it.
	ControlUnavailAgentOutdated = "agent_outdated"
)

// Caps for log capture (also enforced agent-side).
const (
	MaxLogLines = 40
	MaxLogBytes = 8 * 1024
)

// MaxFilesystems caps the per-mount detail on a [HostMetrics] frame (also
// enforced agent-side, which sends the busiest mounts first). A host with more
// filesystems than this has a storage layout no vitals strip can render anyway.
const MaxFilesystems = 16

// Log capture modes — the workspace default ([LogConfig.Mode]) and per-service
// overrides ([LogConfig.Overrides]) both use these.
const (
	LogModeIncident   = "incident"   // capture the tail on a down-signal event (what the cloud sends for a workspace that never set this)
	LogModeOff        = "off"        // never capture; also the fail-closed value for an empty, invalid, or reserved mode (see [SafeLogMode])
	LogModeContinuous = "continuous" // reserved: rolling capture, not yet implemented
)
