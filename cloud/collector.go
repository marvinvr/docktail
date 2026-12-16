package cloud

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types/events"
	"github.com/rs/zerolog"

	"github.com/marvinvr/docktail/cloud/proto"
	"github.com/marvinvr/docktail/docker"
	apptypes "github.com/marvinvr/docktail/types"
	"github.com/marvinvr/docktail/version"
)

// agentVersion is reported in Hello: the DockTail build version, which release
// builds set via -ldflags on version.Version.
var agentVersion = version.Version

// restartLoopThreshold is the container RestartCount above which a die is also
// treated as a restart-loop signal.
const restartLoopThreshold = 3

// unmonitoredSnapshotInterval throttles snapshots for a host the cloud reports
// as unmonitored (inactive workspace or past the plan cap). Such a host stops sending
// checks/events/logs entirely and emits only this occasional catalog-teaser
// snapshot plus its heartbeat, until the cloud promotes it again.
const unmonitoredSnapshotInterval = 5 * time.Minute

// Collector is DockTail's cloud reporting module. It implements
// reconciler.Observer: it receives the reconciler's computed services and the
// docker event stream, maps them to wire messages, and streams them over an
// outbound WSS connection it manages itself. It also runs local-vantage checks
// and a heartbeat while connected.
type Collector struct {
	cfg     Config
	docker  *docker.Client
	log     zerolog.Logger
	checker *checker
	tailnet tailnetSource // local daemon + Tailscale control-plane reader; nil ⇒ no tailnet signals
	// cloudflare is the Cloudflare Tunnel provider; nil ⇒ it is off. Set once,
	// before Run (see SetCloudflare).
	cloudflare cloudflareSource

	fingerprint   string
	hostname      string
	dockerVersion string
	specs         docker.HostSpec

	mu           sync.RWMutex
	conn         *wsConn             // current live connection, or nil when disconnected
	latest       []proto.Service     // last computed snapshot (sent on (re)connect)
	checks       []proto.CheckConfig // cloud-pushed check config
	logMode      string              // workspace default capture mode ("" ⇒ proto.LogModeOff)
	logOverrides map[string]string   // per-service capture mode override (service key -> proto.LogMode*)
	checkFails   map[string]int      // consecutive local-check failures per service key, for incident log capture
	labelWarned  map[string]string   // container id -> the docktail.cloud.* label problems last warned about
	cfgVer       int
	unmonitored  bool      // cloud reports this host inactive/past the plan cap; throttle output
	lastTeaser   time.Time // last throttled teaser snapshot sent while unmonitored
	selfDNSName  string    // this node's MagicDNS name — where its Funnel answers publicly

	// offline holds docker failure events and their log excerpts observed while no
	// connection could carry them, for replay on the next accepted one. It has its
	// own locks; never hold c.mu across a spool call.
	offline spool

	oomMu   sync.Mutex           // guards oomSeen
	oomSeen map[string]time.Time // container ID -> time of its last docker oom event, so the die that follows can be tied to it

	probeMu     sync.Mutex                 // serializes control-plane probes; guards probedAt + probeReport
	probedAt    time.Time                  // last Tailscale control-plane read, for the agent-side minimum interval
	probeReport proto.TailnetControlReport // last answer, re-served when the cloud asks again too soon

	statsMu      sync.Mutex           // guards prevCPU + prevCPUOther
	prevCPU      map[string]cpuSample // last CPU counters per service container, for % deltas
	prevCPUOther map[string]cpuSample // same, for non-docktail containers (kept separate so neither prunes the other)

	hostMx         *hostMetricsReader // whole-host /proc + /sys vitals reader
	hostMetricsCap bool               // host CPU/mem readable here → advertise + run metricsLoop
	hostTempCap    bool               // temperature sensors detected → advertise host_temp
	hostDiskCap    bool               // filesystems enumerable here → advertise host_disk
	loadNodeScoped bool               // /proc loadavg is the physical node's, not this CT's → don't report it
	memNodeScoped  bool               // /proc/meminfo is the physical node's, not this CT's → report the CT's from docker

	createdAt time.Time   // when the collector was built; the link has been "connecting" since
	link      linkTracker // connection state for the local health status (link.go)
}

// cpuSample is the previous CPU counter reading kept per container. Docker
// reports cumulative counters, so a percentage is the delta between two reads.
type cpuSample struct {
	total  uint64
	system uint64
}

// containerStats is the per-container live usage attached to each wire Service.
// cpuPercent is nil when unknown (not running, or the first sample with no prior
// reading); a non-nil 0 is a genuine idle reading. memUsage/memLimit are zero
// only when unsampled (a running container's working set is never 0).
type containerStats struct {
	cpuPercent *float64
	memUsage   int64
	memLimit   int64
}

// NewCollector builds a Collector, reading the host fingerprint (docker engine
// ID) and versions up front. Returns an error only if the engine ID can't be
// read — without it there is no stable host identity. ts reads the local
// tailscale daemon (node identity, MagicDNS name) and, when API credentials are
// configured, the Tailscale control plane behind the tailnet vantage; pass nil
// to run without any tailnet signals.
func NewCollector(ctx context.Context, cfg Config, dc *docker.Client, ts tailnetSource, logger zerolog.Logger) (*Collector, error) {
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("cloud config: %w", err)
	}
	fp, err := dc.EngineID(ctx)
	if err != nil {
		return nil, err
	}
	hmr := newHostMetricsReader()
	specs := dc.HostSpecs(ctx)
	c := &Collector{
		cfg:            cfg,
		docker:         dc,
		log:            logger,
		checker:        newChecker(),
		tailnet:        ts,
		fingerprint:    fp,
		hostname:       dc.Hostname(ctx),
		dockerVersion:  dc.ServerVersion(ctx),
		specs:          specs,
		logOverrides:   map[string]string{},
		checkFails:     map[string]int{},
		labelWarned:    map[string]string{},
		oomSeen:        map[string]time.Time{},
		prevCPU:        map[string]cpuSample{},
		prevCPUOther:   map[string]cpuSample{},
		hostMx:         hmr,
		hostMetricsCap: hmr.available(),
		hostTempCap:    hmr.tempAvailable(),
		hostDiskCap:    hmr.diskAvailable(),
		createdAt:      time.Now(),
	}
	// On a Proxmox LXC the agent's /proc is the physical node's, so loadavg is the
	// whole node's load — meaningless against the CT's (smaller) core count, where
	// it reads as a permanent >100% even on an idle container. Detect that by
	// comparing the node's logical CPUs (/proc/stat) against docker's NCPU (the
	// CT's cores); when the node has more, this host's loadavg isn't the CT's, so
	// suppress it (the cloud then shows "—" instead of a misleading ratio). The
	// CT's own load isn't readable from inside the nested container.
	if specs.CPUCores > 0 && physicalCPUCount() > specs.CPUCores {
		c.loadNodeScoped = true
	}
	// The same LXC gap applies to memory: /proc/meminfo is the node's, while
	// docker's MemTotal is the CT's limit (via LXCFS). Report the CT's memory from
	// docker instead (see ctScopedMemory) so total and used share one scope.
	if memNodeScoped(specs.MemTotalBytes) {
		c.memNodeScoped = true
		logger.Info().Msg("cloud: /proc/meminfo is the node's, not this container host's (LXC); reporting memory from docker")
	}
	return c, nil
}

// Fingerprint is the docker engine ID used as the host identity.
func (c *Collector) Fingerprint() string { return c.fingerprint }

// ---- reconciler.Observer -------------------------------------------------

// OnReconcile receives the reconciler's freshly computed services, enriches them
// with runtime detail, stores them, and (if connected) sends a snapshot.
func (c *Collector) OnReconcile(ctx context.Context, services []*apptypes.ContainerService) {
	if c.cloudflare != nil {
		withRoutes, err := c.docker.WithCloudflareRoutes(ctx, services)
		if err != nil {
			// Without the routes this refresh would drop every Cloudflare-only
			// service from latest, so keep the last one; discovery runs again soon.
			c.log.Warn().Err(err).Msg("cloud: cannot read Cloudflare routes, skipping this snapshot")
			return
		}
		services = withRoutes
	}
	built := c.buildServices(ctx, services, false)

	c.mu.Lock()
	c.latest = built
	conn := c.conn
	unmonitored := c.unmonitored
	c.mu.Unlock()

	// Unmonitored: keep latest fresh for a future promotion but stay off the wire
	// here — the throttled discover loop owns the occasional teaser snapshot.
	if conn != nil && !unmonitored {
		// Partial: the reconciler only sees running services, so this refreshes
		// enrichment (FQDN/funnel) but must not drive removals — otherwise a
		// stopped container would be mistaken for a deleted one.
		c.send(conn, proto.TypeSnapshot, c.snapshot(built, false))
		c.log.Debug().Int("services", len(built)).Msg("cloud: snapshot sent")
	}
}

// OnEvent maps a docker event to wire events and sends them, capturing a log
// excerpt for opted-in services on down signals.
//
// It runs whether or not the agent is connected: with no connection the frames go
// to the offline spool and are replayed on the next one (see spool). A docker
// failure signal is not periodic state — nothing later re-derives it, so a
// container that dies and recovers inside a network blip would otherwise produce
// no incident and no alert at all.
func (c *Collector) OnEvent(ctx context.Context, msg events.Message) {
	evs := c.mapEvents(ctx, msg)
	if len(evs) == 0 {
		return
	}
	c.mu.RLock()
	conn := c.conn
	unmonitored := c.unmonitored
	c.mu.RUnlock()
	// Unmonitored: the cloud drops events and log excerpts whenever they arrive, so
	// neither send nor spool them (and skip the log capture work entirely).
	if unmonitored {
		return
	}
	// The event's attributes carry the container's labels, so a label opt-out
	// holds even before the container's first snapshot.
	noCapture := labelsForbidCapture(msg.Actor.Attributes)
	for _, ev := range evs {
		c.sendOrSpool(conn, proto.TypeEvent, ev)
		if noCapture {
			continue
		}
		// Capture the tail now, not at replay time: by the time the link is back the
		// container may have been recreated and its logs gone with it.
		c.maybeCaptureLogs(ctx, conn, ev)
	}
}

// ---- snapshot building ---------------------------------------------------

// buildServices maps reconciler ContainerService values to wire Services,
// enriching each with a single inspect + stats sample per distinct container.
//
// full marks a build from self-discovery, which lists every managed container
// (stopped ones included); only such a build may forget label warnings for
// containers it did not see.
func (c *Collector) buildServices(ctx context.Context, services []*apptypes.ContainerService, full bool) []proto.Service {
	type enriched struct {
		info  docker.CloudInfo
		stats containerStats
	}
	cache := make(map[string]enriched)
	// Read once per snapshot, not once per service: it is the same node for all
	// of them, and toService stays a pure mapping.
	funnelHost := c.funnelHostname()
	routeStates := c.cloudflareRouteStates()
	out := make([]proto.Service, 0, len(services))
	labelled := make(map[string]struct{})
	for _, cs := range services {
		if cs == nil {
			continue
		}
		labels := parseCloudLabels(cs.CloudLabels)
		if _, seen := labelled[cs.ContainerID]; !seen {
			labelled[cs.ContainerID] = struct{}{}
			c.warnLabelProblems(cs.ContainerID, cs.ContainerName, labels.problems)
		}
		if labels.ignored {
			// docktail.cloud.ignore=true: not a cloud service at all. The container
			// is reported as plain inventory (GetOtherContainers) instead.
			continue
		}
		e, ok := cache[cs.ContainerID]
		if !ok {
			if ci, err := c.docker.InspectCloud(ctx, cs.ContainerID); err == nil {
				e.info = ci
			}
			e.stats = c.sampleStats(ctx, cs.ContainerID, e.info.State)
			cache[cs.ContainerID] = e
		}
		svc := toService(cs, e.info, e.stats, funnelHost)
		svc.LabelIntent = intentForService(labels.intent, cs.Protocol)
		svc.CloudflareRoutes = wireCloudflareRoutes(cs, routeStates)
		out = append(out, svc)
	}
	present := make(map[string]struct{}, len(cache))
	for id := range cache {
		present[id] = struct{}{}
	}
	c.pruneStats(present)
	if full {
		c.pruneLabelWarnings(labelled)
	}
	return out
}

// warnLabelProblems logs a container's invalid or unknown docktail.cloud.*
// labels once, and again only when the set of problems changes, so a bad label
// does not repeat on every discovery tick.
func (c *Collector) warnLabelProblems(containerID, containerName string, problems []string) {
	signature := strings.Join(problems, "\n")
	c.mu.Lock()
	previous, known := c.labelWarned[containerID]
	if signature == "" {
		delete(c.labelWarned, containerID)
	} else {
		c.labelWarned[containerID] = signature
	}
	c.mu.Unlock()
	if signature == "" || (known && previous == signature) {
		return
	}
	for _, problem := range problems {
		c.log.Warn().Str("container", containerName).Msg("cloud: " + problem)
	}
}

// pruneLabelWarnings forgets label warnings for containers no longer in the
// latest build, so a recreated container warns again and the map stays bounded.
func (c *Collector) pruneLabelWarnings(present map[string]struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id := range c.labelWarned {
		if _, ok := present[id]; !ok {
			delete(c.labelWarned, id)
		}
	}
}

// sampleStats reads a one-shot docker stats sample for a running container and
// turns it into a current-value usage reading. Memory is taken as-is; CPU% is
// the delta of cumulative counters against this container's previous sample —
// zero on the first sample, after which it self-corrects. Best-effort: a
// non-running container or any error yields a zero reading, which the cloud
// stores as "unknown" (NULL).
func (c *Collector) sampleStats(ctx context.Context, containerID, state string) containerStats {
	return c.sampleStatsWith(ctx, containerID, state, c.prevCPU)
}

// sampleStatsWith is sampleStats against a caller-supplied previous-CPU map, so
// monitored services (c.prevCPU) and non-docktail containers (c.prevCPUOther)
// keep independent CPU-delta history and never prune each other's samples.
func (c *Collector) sampleStatsWith(ctx context.Context, containerID, state string, prevCPU map[string]cpuSample) containerStats {
	if containerID == "" || state != "running" {
		return containerStats{}
	}
	s, err := c.docker.ContainerStats(ctx, containerID)
	if err != nil {
		c.log.Debug().Err(err).Str("container", containerID).Msg("cloud: stats sample failed")
		return containerStats{}
	}
	out := containerStats{memUsage: s.MemUsageBytes, memLimit: s.MemLimitBytes}

	c.statsMu.Lock()
	prev, ok := prevCPU[containerID]
	prevCPU[containerID] = cpuSample{total: s.CPUTotalUsage, system: s.CPUSystemUsage}
	c.statsMu.Unlock()

	// A percentage needs two samples. Report it once we have a prior reading and
	// the host system-time advanced — *including* a genuine 0% for an idle
	// container (cpuDelta 0), which is a real value, not "unknown". The formula
	// is self-normalizing on the system-time delta, so a varying interval between
	// samples (reconcile vs. discovery loop) is fine. Skip only when the
	// container's own counter went backwards (a restart reset it); the next tick
	// re-syncs against the fresh prev.
	if ok && s.CPUSystemUsage > prev.system && s.CPUTotalUsage >= prev.total {
		cpuDelta := float64(s.CPUTotalUsage - prev.total)
		sysDelta := float64(s.CPUSystemUsage - prev.system)
		onlineCPUs := float64(s.OnlineCPUs)
		if onlineCPUs == 0 {
			onlineCPUs = 1
		}
		pct := math.Round((cpuDelta/sysDelta)*onlineCPUs*100*100) / 100 // 2 decimals
		out.cpuPercent = &pct
	}
	return out
}

// pruneStats drops previous-CPU samples for containers absent from the latest
// build, keeping the cache bounded to currently-managed containers.
func (c *Collector) pruneStats(present map[string]struct{}) {
	c.pruneStatsMap(present, c.prevCPU)
}

// pruneStatsMap drops previous-CPU samples for containers absent from present,
// from a caller-supplied map (c.prevCPU for services, c.prevCPUOther for
// non-docktail containers).
func (c *Collector) pruneStatsMap(present map[string]struct{}, prevCPU map[string]cpuSample) {
	c.statsMu.Lock()
	defer c.statsMu.Unlock()
	for id := range prevCPU {
		if _, ok := present[id]; !ok {
			delete(prevCPU, id)
		}
	}
}

// toService maps a reconciler ContainerService + docker enrichment onto the wire
// Service. FQDN is left empty: the tailnet vantage comes from the Tailscale
// control plane keyed by service name (see tailnet.go), so the cloud does not
// need the MagicDNS domain to classify it. funnelHost is this node's MagicDNS
// name, which IS needed for a funnelled service — it is where the exposure
// answers on the public internet, and the cloud's public vantage has no other
// way to know.
func toService(cs *apptypes.ContainerService, info docker.CloudInfo, stats containerStats, funnelHost string) proto.Service {
	svc := proto.Service{
		Key:            serviceKeyForContainerService(cs),
		ServiceName:    cs.ServiceName,
		ContainerID:    cs.ContainerID,
		ContainerName:  cs.ContainerName,
		Image:          info.Image,
		ImageTag:       info.ImageTag,
		ComposeProject: info.ComposeProject,
		ComposeService: info.ComposeService,
		IPAddress:      cs.IPAddress,
		Port:           cs.Port,
		TargetPort:     cs.TargetPort,
		CheckIP:        cs.MonitorIP,
		CheckPort:      cs.MonitorPort,
		ServiceProto:   cs.ServiceProtocol,
		Protocol:       cs.Protocol,
		Tags:           cs.Tags,
		Networks:       info.Networks,
		State:          info.State,
		DockerHealth:   info.Health,
		RestartCount:   info.RestartCount,
		CPUPercent:     stats.cpuPercent,
		MemUsageBytes:  stats.memUsage,
		MemLimitBytes:  stats.memLimit,
	}
	if cs.FunnelEnabled {
		svc.FunnelEnabled = true
		svc.FunnelPort = firstNonEmpty(cs.FunnelFunnelPort, cs.FunnelPort)
		svc.FunnelProtocol = cs.FunnelProtocol
		svc.FunnelPath = cs.FunnelPath
		// Funnel serves on the NODE's MagicDNS name, so this is the one piece of
		// the public URL the cloud cannot work out for itself. Empty when we have
		// no name to give (no tailnet yet); the cloud then probes nothing rather
		// than guessing a destination.
		svc.FunnelHostname = funnelHost
	}
	return svc
}

func serviceKeyForContainerService(cs *apptypes.ContainerService) string {
	serviceName := strings.TrimSpace(cs.ServiceName)
	if serviceName != "" {
		if port := strings.TrimSpace(cs.Port); port != "" {
			return serviceName + ":" + port
		}
		return serviceName
	}
	containerName := strings.TrimSpace(cs.ContainerName)
	if cs.CloudflarePort != "" {
		return cloudflareServiceKey(containerName, cs.CloudflarePort)
	}
	if cs.FunnelEnabled {
		if port := strings.TrimSpace(firstNonEmpty(cs.FunnelFunnelPort, cs.FunnelPort)); port != "" {
			return containerName + ":funnel:" + port
		}
	}
	return containerName
}

// ---- event mapping -------------------------------------------------------

func (c *Collector) mapEvents(ctx context.Context, msg events.Message) []proto.Event {
	attrs := msg.Actor.Attributes
	if attrs == nil {
		attrs = map[string]string{}
	}
	bases := c.eventBases(msg, attrs)
	if len(bases) == 0 {
		return nil
	}
	action := string(msg.Action)

	switch {
	case msg.Action == events.ActionDie:
		oomKilled := c.takeRecentOOM(msg.Actor.ID, eventTime(msg))
		out := make([]proto.Event, 0, len(bases)*2)
		for _, base := range bases {
			ev := base
			ev.Kind = proto.EventDie
			if code, ok := atoiPtr(attrs["exitCode"]); ok {
				ev.ExitCode = code
			}
			ev.OOMKilled = oomKilled
			out = append(out, ev)
		}
		if rc := c.docker.RestartCount(ctx, msg.Actor.ID); rc > restartLoopThreshold {
			for _, base := range bases {
				loop := base
				loop.Kind = proto.EventRestartLoop
				loop.RestartCount = rc
				out = append(out, loop)
			}
		}
		return out
	case msg.Action == events.ActionOOM:
		// Docker emits oom for any process the kernel kills in the container's
		// cgroup — often a child while the container keeps running. Say which, so
		// the cloud does not report a live container as down. The inspect can race
		// the exit of a main process being killed and still read running; the die
		// that follows is then tied back to this oom (takeRecentOOM).
		c.noteOOM(msg.Actor.ID, eventTime(msg))
		out := eventsWithKind(bases, proto.EventOOM)
		if running, ok := c.docker.IsRunning(ctx, msg.Actor.ID); ok {
			for i := range out {
				out[i].ContainerRunning = &running
			}
		}
		return out
	case msg.Action == events.ActionStart:
		return eventsWithKind(bases, proto.EventStart)
	case msg.Action == events.ActionStop || msg.Action == events.ActionRestart:
		out := eventsWithKind(bases, proto.EventStop)
		if msg.Action == events.ActionRestart {
			for i := range out {
				out[i].Message = "restart"
			}
		}
		return out
	case strings.HasPrefix(action, "health_status"):
		out := eventsWithKind(bases, proto.EventHealthStatus)
		for i := range out {
			out[i].HealthStatus = healthStatusFromEvent(action, attrs)
		}
		return out
	}
	return nil
}

func eventsWithKind(bases []proto.Event, kind proto.EventKind) []proto.Event {
	out := make([]proto.Event, 0, len(bases))
	for _, base := range bases {
		ev := base
		ev.Kind = kind
		out = append(out, ev)
	}
	return out
}

func (c *Collector) eventBases(msg events.Message, attrs map[string]string) []proto.Event {
	keys := c.serviceKeysForEvent(msg, attrs)
	if len(keys) == 0 {
		return nil
	}
	out := make([]proto.Event, 0, len(keys))
	for _, key := range keys {
		out = append(out, proto.Event{
			ContainerID:   msg.Actor.ID,
			ContainerName: attrs["name"],
			ServiceKey:    key,
			OccurredAt:    eventMillis(msg),
		})
	}
	return out
}

func (c *Collector) serviceKeysForEvent(msg events.Message, attrs map[string]string) []string {
	// An ignored container is plain inventory to the cloud, so its events name
	// the container, never a service — not even one the same-named container
	// published before the label was added (compose recreates under the name).
	if docker.IsCloudIgnored(attrs) {
		if name := strings.TrimSpace(attrs["name"]); name != "" {
			return []string{name}
		}
		return nil
	}

	c.mu.RLock()
	latest := c.latest
	c.mu.RUnlock()

	var keys []string
	seen := map[string]struct{}{}
	for _, svc := range latest {
		if !sameContainer(msg.Actor.ID, attrs["name"], svc.ContainerID, svc.ContainerName) {
			continue
		}
		if strings.TrimSpace(svc.Key) == "" {
			continue
		}
		if _, ok := seen[svc.Key]; ok {
			continue
		}
		seen[svc.Key] = struct{}{}
		keys = append(keys, svc.Key)
	}
	if len(keys) > 0 {
		return keys
	}

	if keys := c.cloudflareKeysFromAttrs(attrs); len(keys) > 0 {
		return keys
	}
	if key := serviceKeyFromAttrs(attrs); key != "" {
		return []string{key}
	}
	return nil
}

func sameContainer(eventID, eventName, serviceID, serviceName string) bool {
	eventID = strings.TrimSpace(eventID)
	serviceID = strings.TrimSpace(serviceID)
	if eventID != "" && serviceID != "" && (strings.HasPrefix(eventID, serviceID) || strings.HasPrefix(serviceID, eventID)) {
		return true
	}
	eventName = strings.TrimPrefix(strings.TrimSpace(eventName), "/")
	serviceName = strings.TrimPrefix(strings.TrimSpace(serviceName), "/")
	return eventName != "" && serviceName != "" && eventName == serviceName
}

func serviceKeyFromAttrs(attrs map[string]string) string {
	if sn := strings.TrimSpace(attrs[apptypes.LabelService]); sn != "" {
		if port := servicePortFromAttrs(attrs); port != "" {
			return sn + ":" + port
		}
		return sn
	}
	return attrs["name"]
}

func servicePortFromAttrs(attrs map[string]string) string {
	if port := strings.TrimSpace(attrs[apptypes.LabelPort]); port != "" {
		return port
	}
	if strings.TrimSpace(attrs[apptypes.LabelTarget]) == "" {
		return ""
	}
	if strings.TrimSpace(attrs[apptypes.LabelServiceProtocol]) == "https" {
		return "443"
	}
	return "80"
}

func healthStatusFromEvent(action string, attrs map[string]string) string {
	if hs := strings.TrimSpace(attrs["health_status"]); hs != "" {
		return hs
	}
	if idx := strings.Index(action, ":"); idx >= 0 {
		return strings.TrimSpace(action[idx+1:])
	}
	return ""
}

// oomDieWindow is how soon after an oom event a die of the same container
// counts as the OOM kill. Docker reports the exit milliseconds after the oom; the
// slack only absorbs a slow daemon.
const oomDieWindow = 10 * time.Second

// noteOOM records an oom event for containerID and drops stale entries.
func (c *Collector) noteOOM(containerID string, at time.Time) {
	if containerID == "" {
		return
	}
	c.oomMu.Lock()
	defer c.oomMu.Unlock()
	for id, seen := range c.oomSeen {
		if at.Sub(seen) > oomDieWindow {
			delete(c.oomSeen, id)
		}
	}
	c.oomSeen[containerID] = at
}

// takeRecentOOM reports whether containerID had an oom event within
// oomDieWindow before at, consuming it.
func (c *Collector) takeRecentOOM(containerID string, at time.Time) bool {
	c.oomMu.Lock()
	defer c.oomMu.Unlock()
	seen, ok := c.oomSeen[containerID]
	if !ok {
		return false
	}
	delete(c.oomSeen, containerID)
	d := at.Sub(seen)
	return d >= 0 && d <= oomDieWindow
}

func eventTime(msg events.Message) time.Time {
	return time.UnixMilli(eventMillis(msg))
}

func eventMillis(msg events.Message) int64 {
	if msg.TimeNano > 0 {
		return msg.TimeNano / 1_000_000
	}
	return msg.Time * 1000
}

func atoiPtr(s string) (*int, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, false
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return nil, false
	}
	return &n, true
}

// maybeCaptureLogs captures + sends a log excerpt for docker down-signal events
// only when the service's effective capture mode enables it. conn may be nil (the
// excerpt is then spooled for replay).
// health_status is captured only on the unhealthy transition — the only one the
// cloud opens an incident for; healthy/starting transitions carry no incident.
func (c *Collector) maybeCaptureLogs(ctx context.Context, conn *wsConn, ev proto.Event) {
	switch ev.Kind {
	case proto.EventDie, proto.EventRestartLoop:
	case proto.EventOOM:
		// A process killed inside a container that kept running opens no incident
		// in the cloud, so there is nothing for an excerpt to attach to.
		if ev.ContainerRunning != nil && *ev.ContainerRunning {
			return
		}
	case proto.EventHealthStatus:
		if !strings.EqualFold(ev.HealthStatus, "unhealthy") {
			return
		}
	default:
		return
	}
	c.captureAndSend(ctx, conn, ev.ServiceKey, ev.ContainerID)
}

// incidentCaptureThreshold mirrors the cloud health engine's local-failure
// debounce (DefaultDebounce): the cloud opens a container incident on the Nth
// consecutive local failure, so the agent captures the log tail on that same
// edge. If the cloud's debounce differs, the excerpt arrives before the incident
// opens and the cloud back-links it (AttachOrphanLogExcerpts), so this need not
// match exactly — it only keeps the common case attaching directly.
const incidentCaptureThreshold = 2

// captureOnCheckFailures captures a log excerpt for any service whose local
// checks have just crossed the debounce threshold, mirroring the docker-event
// path for probe-driven incidents (a running container that fails its probe
// emits no docker event, so this is the only signal that would carry logs).
// Capture fires exactly once per failing episode — on the threshold edge — and
// the per-service streak resets on the next OK. Must be called after the
// check_results frame is sent so the excerpt arrives after the cloud has had a
// chance to open the incident.
func (c *Collector) captureOnCheckFailures(ctx context.Context, conn *wsConn, services []proto.Service, results []proto.CheckResult) {
	byKey := make(map[string]proto.Service, len(services))
	for _, s := range services {
		byKey[s.Key] = s
	}
	for _, r := range results {
		if r.ServiceKey == "" {
			continue
		}
		c.mu.Lock()
		if r.OK {
			delete(c.checkFails, r.ServiceKey)
			c.mu.Unlock()
			continue
		}
		n := c.checkFails[r.ServiceKey] + 1
		c.checkFails[r.ServiceKey] = n
		c.mu.Unlock()
		if n != incidentCaptureThreshold {
			continue // below the edge, or already captured this episode
		}
		if svc, ok := byKey[r.ServiceKey]; ok {
			c.captureAndSend(ctx, conn, r.ServiceKey, svc.ContainerID)
		}
	}
	c.pruneCheckFails(byKey)
}

// pruneCheckFails drops failure streaks for service keys no longer present in the
// current snapshot, keeping the tracker bounded to live services.
func (c *Collector) pruneCheckFails(present map[string]proto.Service) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.checkFails {
		if _, ok := present[k]; !ok {
			delete(c.checkFails, k)
		}
	}
}

// captureAndSend captures a capped log excerpt for a service and sends it, unless
// the service's effective capture mode is off or there is no container to read.
// Shared by the docker-event and local-check down paths. A nil conn spools the
// excerpt for replay. Best-effort: a capture error is logged at debug and dropped.
func (c *Collector) captureAndSend(ctx context.Context, conn *wsConn, serviceKey, containerID string) {
	if containerID == "" || c.logModeFor(serviceKey) == proto.LogModeOff {
		return
	}
	excerpt, err := c.captureLogs(ctx, serviceKey, containerID)
	if err != nil || excerpt == nil {
		return
	}
	c.sendOrSpool(conn, proto.TypeLogExcerpt, excerpt)
	c.log.Debug().Str("service", serviceKey).Int("lines", len(excerpt.Lines)).Msg("cloud: log excerpt sent")
}

// ---- connection lifecycle ------------------------------------------------

// Run is the reconnect loop. It blocks until ctx is cancelled. Each iteration
// dials, performs the hello handshake, and (on accept) serves until the
// connection drops, then backs off. A rejection decides the pace (see
// helloRejection); a terminal one parks the collector in stopped, which keeps
// repeating the reason until the container restarts.
func (c *Collector) Run(ctx context.Context) {
	bo := newBackoff()
	var rareSince time.Time // start of the current run of consecutive rejectRetryRare rejections
	var hinted string       // reason whose full hint was last logged, at hintedAt
	var hintedAt time.Time
	for ctx.Err() == nil {
		accepted, rej := c.session(ctx, bo)
		if ctx.Err() != nil {
			return
		}
		if accepted || (rej != nil && rej.action != rejectRetryRare) {
			rareSince = time.Time{}
		}
		if accepted {
			hinted = ""
		}
		var d time.Duration
		switch {
		case rej == nil:
			d = bo.next()
		case rej.action == rejectStop:
			c.stopped(ctx, *rej)
			return
		case rej.action == rejectRetryRare:
			if rareSince.IsZero() {
				rareSince = time.Now()
			} else if time.Since(rareSince) >= rareRetryWindow {
				c.stopped(ctx, rej.gaveUp())
				return
			}
			d = bo.around(rareRetryInterval)
		case rej.action == rejectRetrySlow:
			bo.slow()
			d = bo.next()
		default:
			d = bo.next()
		}
		switch {
		case rej == nil:
			c.log.Info().Dur("backoff", d).Msg("cloud: reconnecting after backoff")
		case rej.reason != hinted || time.Since(hintedAt) >= reminderInterval:
			// The full hint on the first rejection and every reminderInterval;
			// the 30–60 s retries in between log one short line.
			hinted, hintedAt = rej.reason, time.Now()
			c.log.Warn().Str("reason", rej.reason).Dur("retry_in", d.Round(time.Second)).Msg("cloud: connection rejected. " + rej.hint)
		default:
			c.log.Warn().Str("reason", rej.reason).Dur("retry_in", d.Round(time.Second)).Msg("cloud: connection rejected again")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(d):
		}
	}
}

// session runs one connection lifetime. accepted reports that the cloud took the
// hello; rej is set when the cloud refused the connection (a 401/403 upgrade or a
// rejecting hello_ack). Both zero means an ordinary failure or disconnect.
func (c *Collector) session(ctx context.Context, bo *backoff) (accepted bool, rej *rejection) {
	dialCtx, dialCancel := context.WithTimeout(ctx, 20*time.Second)
	conn, err := dial(dialCtx, c.cfg.URL, c.cfg.Key, c.log)
	dialCancel()
	c.noteDial(err)
	if err != nil {
		var de *dialError
		if asDialError(err, &de) {
			if r := httpRejection(de.statusCode); r != nil {
				return false, r
			}
		}
		c.log.Warn().Err(err).Msg("cloud: dial failed")
		return false, nil
	}

	connCtx, connCancel := context.WithCancel(ctx)
	defer connCancel()

	ackCh := make(chan proto.HelloAck, 1)
	h := handlers{
		onHelloAck: func(ack proto.HelloAck) {
			c.noteHelloAck(ack)
			select {
			case ackCh <- ack:
			default:
			}
		},
		onConfig: func(cfg proto.Config) { c.applyConfig(cfg) },
		// Off the read loop: answering hits the Tailscale API, and a slow API
		// must not stall the frames (and pongs) behind it.
		onTailnetProbe: func(probe proto.TailnetProbe) {
			go c.handleTailnetProbe(connCtx, conn, probe)
		},
	}

	runDone := make(chan error, 1)
	go func() { runDone <- conn.run(connCtx, h) }()
	// awaitRun waits for the read loop to exit on the paths that abandon the
	// connection before it was accepted. Its error is dropped on purpose: the
	// caller already knows why the connection is going away (cancelled, failed
	// hello, rejected, timed out), and whatever run returns is only the fallout.
	awaitRun := func() { <-runDone } //nolint:errcheck // error is fallout of a teardown the caller chose

	if !c.sendHello(connCtx, conn) {
		connCancel()
		awaitRun()
		return false, nil
	}

	select {
	case <-connCtx.Done():
		awaitRun()
		return false, nil
	case err := <-runDone:
		if err != nil {
			c.log.Warn().Err(err).Msg("cloud: connection closed before hello_ack")
		}
		return false, nil
	case ack := <-ackCh:
		if !ack.Accepted {
			r := helloRejection(ack.Reason)
			connCancel()
			awaitRun()
			return false, &r
		}
		c.log.Info().Str("host_id", ack.HostID).Int("config_version", ack.ConfigVersion).Msg("cloud: connected and accepted")
	case <-time.After(15 * time.Second):
		c.log.Warn().Msg("cloud: timed out waiting for hello_ack")
		connCancel()
		awaitRun()
		return false, nil
	}

	// Accepted. Publish the connection, send an immediate snapshot from the last
	// reconcile, and start the heartbeat + check loops.
	bo.reset()
	c.setConn(conn)
	c.sendCurrentSnapshot(conn)
	// Discovery, replay and the discover ticker share one goroutine so their order
	// is guaranteed: the authoritative snapshot goes first because the cloud
	// resolves every later frame's service key against what this connection has
	// told it, and an excerpt with an unknown key is dropped outright rather than
	// stored unattached.
	go func() {
		c.scanAndSnapshot(connCtx, conn)
		c.replaySpool(connCtx, conn)
		c.discoverLoop(connCtx, conn)
	}()
	go c.heartbeatLoop(connCtx, conn)
	go c.replayLoop(connCtx, conn)
	go c.checkLoop(connCtx, conn)
	if c.hostMetricsCap {
		go c.metricsLoop(connCtx, conn)
	}
	if c.tailnet != nil {
		go c.selfDNSNameLoop(connCtx)
	}

	err = <-runDone
	c.clearConn(conn)
	if err != nil {
		c.log.Warn().Err(err).Msg("cloud: connection closed")
	}
	return true, nil
}

func (c *Collector) heartbeatLoop(ctx context.Context, conn *wsConn) {
	ticker := time.NewTicker(proto.HeartbeatInterval * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.send(conn, proto.TypeHeartbeat, proto.Heartbeat{Uptime: conn.uptime()})
		}
	}
}

// metricsLoop samples whole-host vitals from /proc and /sys on the heartbeat
// cadence and sends a host_metrics frame. Started only when the host_metrics
// capability is available; stays silent while unmonitored (the cloud drops the
// frame anyway).
func (c *Collector) metricsLoop(ctx context.Context, conn *wsConn) {
	ticker := time.NewTicker(proto.HeartbeatInterval * time.Second)
	defer ticker.Stop()
	c.sampleAndSendMetrics(ctx, conn)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.sampleAndSendMetrics(ctx, conn)
		}
	}
}

func (c *Collector) sampleAndSendMetrics(ctx context.Context, conn *wsConn) {
	// Always sample so the CPU-delta baseline stays fresh even while unmonitored;
	// only the send is gated (the cloud drops host_metrics for unmonitored hosts),
	// so the first sample after a promotion isn't averaged over the whole gap.
	m := c.hostMx.sample()
	// On a Proxmox LXC the sampled loadavg is the physical node's, not the CT's, so
	// drop it rather than report a node load against the container's core count.
	if c.loadNodeScoped {
		m.Load1, m.Load5, m.Load15 = nil, nil, nil
	}
	c.mu.RLock()
	unmonitored := c.unmonitored
	c.mu.RUnlock()
	if unmonitored {
		return
	}
	if c.memNodeScoped {
		used, err := c.docker.RunningContainersMemory(ctx)
		if err != nil {
			c.log.Debug().Err(err).Msg("cloud: CT memory sample failed")
		}
		ctScopedMemory(&m, c.specs.MemTotalBytes, used, err == nil)
	}
	c.send(conn, proto.TypeHostMetrics, m)
}

func (c *Collector) checkLoop(ctx context.Context, conn *wsConn) {
	ticker := time.NewTicker(c.cfg.CheckInterval)
	defer ticker.Stop()
	c.runChecks(ctx, conn)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.runChecks(ctx, conn)
		}
	}
}

func (c *Collector) runChecks(ctx context.Context, conn *wsConn) {
	c.mu.RLock()
	services := c.latest
	configs := c.checks
	unmonitored := c.unmonitored
	c.mu.RUnlock()
	// Unmonitored: the cloud drops check_results, so don't even run the local
	// probes.
	if unmonitored || len(services) == 0 {
		return
	}
	// Local vantage only. The tailnet vantage is not a probe the agent runs: it
	// is the Tailscale control plane's answer, reported on request as a
	// tailnet_control frame (see tailnet.go), so nothing here may claim it.
	results := c.checker.run(ctx, services, configs)
	if len(results) == 0 {
		return
	}
	c.send(conn, proto.TypeCheckResults, proto.CheckResults{Results: results})
	c.log.Debug().Int("results", len(results)).Msg("cloud: check results sent")
	// Capture logs for services that just crossed the down-debounce edge — the
	// probe-driven counterpart to maybeCaptureLogs. Sent after check_results so
	// the excerpt lands once the cloud has opened the incident.
	c.captureOnCheckFailures(ctx, conn, services, results)
}

func (c *Collector) sendCurrentSnapshot(conn *wsConn) {
	c.mu.RLock()
	services := c.latest
	c.mu.RUnlock()
	if services == nil {
		services = []proto.Service{}
	}
	// Partial: the cached snapshot may be stale/running-only. discoverLoop sends
	// an authoritative full snapshot immediately after connect, so this initial
	// push must not drive removals.
	c.send(conn, proto.TypeSnapshot, c.snapshot(services, false))
}

// discoverLoop lists enabled containers straight from Docker on a ticker and
// pushes a snapshot. This makes cloud reporting self-sufficient: it does not
// depend on the reconciler's OnReconcile callback, which only fires after a
// *successful* tailscale serve reconcile. A host with no tailnet (or a failing
// one) therefore still reports its services to the cloud. OnReconcile remains
// wired as an additional, event-driven refresh when the reconcile does succeed.
//
// Ticker only: the first scan is sent by session, ahead of the offline replay that
// depends on it.
func (c *Collector) discoverLoop(ctx context.Context, conn *wsConn) {
	ticker := time.NewTicker(c.cfg.CheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.scanAndSnapshot(ctx, conn)
		}
	}
}

// snapshotDue reports whether this discover tick should scan and send. A
// monitored host always sends; an unmonitored host sends only every
// unmonitoredSnapshotInterval (a low-rate catalog teaser), recording the send
// time so subsequent ticks back off.
func (c *Collector) snapshotDue() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.unmonitored {
		return true
	}
	if time.Since(c.lastTeaser) < unmonitoredSnapshotInterval {
		return false
	}
	c.lastTeaser = time.Now()
	return true
}

// scanAndSnapshot discovers enabled containers via Docker, caches the built
// services as the latest snapshot, and sends it.
func (c *Collector) scanAndSnapshot(ctx context.Context, conn *wsConn) {
	// Throttle the whole scan when unmonitored — skip the docker inspect/stats
	// work too, not just the send.
	if !c.snapshotDue() {
		return
	}
	containers, err := c.docker.GetCloudContainers(ctx)
	if err != nil {
		c.log.Warn().Err(err).Msg("cloud: container discovery failed")
		return
	}
	built := c.buildServices(ctx, containers, true)
	c.mu.Lock()
	c.latest = built
	c.mu.Unlock()
	// Full: self-discovery includes stopped containers, so it is authoritative
	// for presence — the cloud uses it to detect removed services.
	c.send(conn, proto.TypeSnapshot, c.snapshot(built, true))
	c.log.Debug().Int("services", len(built)).Msg("cloud: snapshot sent (self-discovered)")

	// Also report the host's non-docktail containers (metadata-only inventory).
	c.scanAndSendOtherContainers(ctx, conn)
}

// scanAndSendOtherContainers discovers the host's NON-docktail containers and
// sends them as a full, authoritative `containers` frame. It is metadata-only
// (no checks/events) and shares the discover loop's cadence. Skipped while
// unmonitored: the cloud drops these for an over-cap host and its detail page
// hides it, so there is nothing to show.
func (c *Collector) scanAndSendOtherContainers(ctx context.Context, conn *wsConn) {
	c.mu.RLock()
	unmonitored := c.unmonitored
	c.mu.RUnlock()
	if unmonitored {
		return
	}
	containers, err := c.docker.GetOtherContainers(ctx)
	if err != nil {
		c.log.Warn().Err(err).Msg("cloud: other-container discovery failed")
		return
	}
	built := c.buildContainers(ctx, containers)
	c.send(conn, proto.TypeContainers, proto.Containers{Containers: built, Full: true})
	c.log.Debug().Int("containers", len(built)).Msg("cloud: containers sent (non-docktail)")
}

// buildContainers maps docker OtherContainer values onto wire Containers,
// sampling a one-shot stats reading per running container against prevCPUOther
// (kept separate from services' prevCPU so the two never prune each other).
func (c *Collector) buildContainers(ctx context.Context, containers []docker.OtherContainer) []proto.Container {
	out := make([]proto.Container, 0, len(containers))
	present := make(map[string]struct{}, len(containers))
	for _, oc := range containers {
		st := c.sampleStatsWith(ctx, oc.ID, oc.State, c.prevCPUOther)
		present[oc.ID] = struct{}{}
		out = append(out, proto.Container{
			ContainerID:    oc.ID,
			IsAgent:        oc.IsAgent,
			LabelIgnored:   oc.LabelIgnored,
			Name:           oc.Name,
			Image:          oc.Image,
			ImageTag:       oc.ImageTag,
			State:          oc.State,
			Status:         oc.Status,
			Health:         oc.Health,
			ComposeProject: oc.ComposeProject,
			ComposeService: oc.ComposeService,
			Ports:          oc.Ports,
			CreatedAt:      oc.CreatedAt,
			CPUPercent:     st.cpuPercent,
			MemUsageBytes:  st.memUsage,
			MemLimitBytes:  st.memLimit,
		})
	}
	c.pruneStatsMap(present, c.prevCPUOther)
	return out
}

// ---- helpers -------------------------------------------------------------

func (c *Collector) sendHello(ctx context.Context, conn *wsConn) bool {
	caps := []string{"http_checks", "log_capture", "container_stats", "container_inventory"}
	if c.hostMetricsCap {
		caps = append(caps, "host_metrics")
	}
	if c.hostTempCap {
		caps = append(caps, "host_temp")
	}
	if c.hostDiskCap {
		caps = append(caps, proto.CapHostDisk)
	}
	// Two entries, not one. CapTailnetControl says "this agent understands the
	// tailnet_probe frame" and is unconditional — it is what lets the cloud tell a
	// current agent with no Tailscale credentials apart from an agent too old to
	// answer at all, so it can say "set TAILSCALE_OAUTH_CLIENT_ID" instead of
	// "upgrade your agent". CapTailnetControlAPI says "and it has credentials", and
	// is what the cloud actually gates probing on: it asks exactly one capable host
	// per tailnet, so claiming it without being able to answer would cost that
	// tailnet its vantage.
	caps = append(caps, proto.CapTailnetControl)
	if c.tailnet != nil && c.tailnet.APIEnabled() {
		caps = append(caps, proto.CapTailnetControlAPI)
	}
	// Unconditional version marker: "this agent reports where its funnels answer".
	// The cloud needs it to tell a node with no MagicDNS name yet from an agent
	// too old to have the field, so it says "your node isn't logged in" instead
	// of "upgrade your agent".
	caps = append(caps, proto.CapFunnelHostname)
	// Likewise unconditional: "this agent reports its Cloudflare routes and tunnel".
	caps = append(caps, proto.CapCloudflareRoutes)
	nodeID, tailnet := c.tailnetIdentity(ctx)
	hello := proto.Hello{
		ProtocolVersion: proto.ProtocolVersion,
		Fingerprint:     c.fingerprint,
		TailscaleNodeID: nodeID,
		Tailnet:         tailnet,
		Hostname:        c.hostname,
		AgentVersion:    agentVersion,
		DockerVersion:   c.dockerVersion,
		Capabilities:    caps,
		OS:              c.specs.OS,
		KernelVersion:   c.specs.KernelVersion,
		Arch:            c.specs.Arch,
		CPUCores:        c.specs.CPUCores,
		MemTotalBytes:   c.specs.MemTotalBytes,
	}
	env, err := proto.Encode(proto.TypeHello, nowMillis(), hello)
	if err != nil {
		c.log.Error().Err(err).Msg("cloud: encode hello failed")
		return false
	}
	return conn.sendFrame(env)
}

func (c *Collector) send(conn *wsConn, t proto.MessageType, msg any) {
	env, err := proto.Encode(t, nowMillis(), msg)
	if err != nil {
		c.log.Warn().Err(err).Str("type", string(t)).Msg("cloud: encode failed")
		return
	}
	conn.sendFrame(env)
}

// replaySendWait is how long one replayed frame waits for room in a connection's
// send queue before the rest of the batch is put back in the spool. Long enough to
// ride out a momentarily backed-up write pump, short enough that a wedged
// connection is abandoned well inside the cloud's ~95s offline deadline.
const replaySendWait = 5 * time.Second

// sendOrSpool encodes a frame and sends it, spooling it for replay when there is no
// connection or the send queue is full. Reserved for the frames whose loss is a
// missed incident — docker failure events and the log excerpts captured on their
// down edge. Periodic state keeps using send: the next tick replaces it, so
// replaying it later would be noise.
func (c *Collector) sendOrSpool(conn *wsConn, t proto.MessageType, msg any) {
	env, err := proto.Encode(t, nowMillis(), msg)
	if err != nil {
		c.log.Warn().Err(err).Str("type", string(t)).Msg("cloud: encode failed")
		return
	}
	if conn != nil && conn.sendFrame(env) {
		return
	}
	c.offline.add(env)
	c.log.Debug().Str("type", string(t)).Msg("cloud: frame buffered for replay")
}

// replaySpool flushes the spooled failure signals onto conn, oldest first and in
// the order they were observed, so a die that preceded a start still reads that way
// cloud-side. Each frame keeps the envelope timestamp and `occurred_at` it was
// encoded with, so the cloud records the failure at the time it happened; it clamps
// agent timestamps to 24h in the past, which is what bounds the spool's useful age.
// Frames the connection will not take go back in the spool for the next attempt.
func (c *Collector) replaySpool(ctx context.Context, conn *wsConn) {
	if conn == nil || c.offline.len() == 0 {
		return
	}
	c.offline.replayMu.Lock()
	defer c.offline.replayMu.Unlock()

	c.mu.RLock()
	unmonitored := c.unmonitored
	c.mu.RUnlock()
	if unmonitored {
		// The cloud drops events and excerpts for an unmonitored host, so there is
		// nothing to deliver and no reason to pin the memory until a promotion that
		// may never come.
		if n := c.offline.discard(); n > 0 {
			c.log.Debug().Int("frames", n).Msg("cloud: buffered failure signals discarded (unmonitored)")
		}
		return
	}

	envs, dropped := c.offline.drain(time.Now())
	sent := 0
	for i, env := range envs {
		if ctx.Err() != nil || !conn.sendFrameWait(env, replaySendWait) {
			c.offline.unshift(envs[i:], time.Now())
			break
		}
		sent++
	}
	if sent > 0 || dropped > 0 {
		c.log.Info().
			Int("frames", sent).
			Int("deferred", len(envs)-sent).
			Int("dropped", dropped).
			Msg("cloud: replayed buffered failure signals")
	}
}

// replayLoop retries the spool on a ticker, for frames spooled because this
// connection's send queue was momentarily full rather than because the agent was
// disconnected — that backlog must not wait for the next reconnect to get out. It
// is its own loop rather than a call on the heartbeat tick because a replay can
// block waiting for queue room, and a stalled heartbeat would have the cloud
// declare the host offline.
func (c *Collector) replayLoop(ctx context.Context, conn *wsConn) {
	ticker := time.NewTicker(proto.HeartbeatInterval * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.replaySpool(ctx, conn)
		}
	}
}

func (c *Collector) setConn(conn *wsConn) {
	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()
	c.setLink(LinkConnected, "")
}

func (c *Collector) clearConn(conn *wsConn) {
	c.mu.Lock()
	cleared := c.conn == conn
	if cleared {
		c.conn = nil
	}
	c.mu.Unlock()
	if cleared {
		c.setLink(LinkDisconnected, "connection closed")
	}
}

func (c *Collector) applyConfig(cfg proto.Config) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cfg.Version < c.cfgVer {
		return
	}
	c.cfgVer = cfg.Version
	checks, rejectedChecks := proto.SanitizeCheckConfigs(cfg.Checks)
	c.checks = checks

	// On the monitored→unmonitored transition, zero the teaser timer so the next
	// discover tick emits one snapshot immediately (populating the catalog teaser)
	// before settling into the throttled cadence.
	if cfg.Unmonitored && !c.unmonitored {
		c.lastTeaser = time.Time{}
	}
	c.unmonitored = cfg.Unmonitored

	mode := cfg.Logs.Mode
	overrides, rejectedOverrides := proto.SanitizeLogOverrides(cfg.Logs.Overrides)
	legacyLogOptIn := cfg.LogOptIn //nolint:staticcheck // Required for compatibility with older control planes.
	if mode == "" && len(overrides) == 0 && len(legacyLogOptIn) > 0 {
		// Legacy config from an older cloud: only the listed service keys
		// captured (on incident). Map that onto the mode model so behaviour is
		// unchanged against an older control plane.
		mode = proto.LogModeOff
		overrides = make(map[string]string, len(legacyLogOptIn))
		for _, k := range legacyLogOptIn {
			overrides[k] = proto.LogModeIncident
		}
		var legacyRejected int
		overrides, legacyRejected = proto.SanitizeLogOverrides(overrides)
		rejectedOverrides += legacyRejected
	}
	mode = proto.SafeLogMode(mode)
	c.logMode = mode
	c.logOverrides = overrides

	c.log.Info().
		Int("version", cfg.Version).
		Int("checks", len(checks)).
		Int("rejected_checks", rejectedChecks).
		Str("log_mode", mode).
		Int("log_overrides", len(overrides)).
		Int("rejected_log_overrides", rejectedOverrides).
		Bool("unmonitored", cfg.Unmonitored).
		Msg("cloud: applied config")
}

// logModeFor returns the effective capture mode for a service key: off when its
// container is labelled docktail.cloud.logs=off, else its cloud override when
// set, else the workspace default, else the built-in default (off).
func (c *Collector) logModeFor(serviceKey string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	// docktail.cloud.logs=off on the service's container wins over any cloud
	// setting for it.
	for _, svc := range c.latest {
		if svc.Key == serviceKey && svc.LabelIntent != nil && svc.LabelIntent.Logs == proto.LogModeOff {
			return proto.LogModeOff
		}
	}
	if m := c.logOverrides[serviceKey]; m != "" {
		return m
	}
	if c.logMode == "" {
		return proto.LogModeOff
	}
	return c.logMode
}

func asDialError(err error, target **dialError) bool {
	for err != nil {
		if de, ok := err.(*dialError); ok {
			*target = de
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
