package docker

import (
	"context"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/go-connections/nat"
	"github.com/rs/zerolog/log"

	"github.com/marvinvr/docktail/cloudflare"
	apptypes "github.com/marvinvr/docktail/types"
)

// cloudflareIndexedRegex matches the numbered route labels, e.g.
// "docktail.cloudflare.1.hostname". Each index is an independent route.
var cloudflareIndexedRegex = regexp.MustCompile(`^docktail\.cloudflare\.(\d+)\.(hostname|port|protocol|path|address)$`)

// portRegex accepts a plain decimal port (no sign, no spaces).
var portRegex = regexp.MustCompile(`^[0-9]{1,5}$`)

// dnsLabelRegex is one DNS label: letters, digits and inner hyphens.
var dnsLabelRegex = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Labels of the DockTail Cloud namespace that look like a Cloudflare label
// missing its "flare": they do nothing, so the user is told.
var cloudTypoLabels = []string{"docktail.cloud.hostname", "docktail.cloud.enable"}

// cloudflareRouteDef is one validated route definition from a container's
// labels, before the backend address is resolved.
type cloudflareRouteDef struct {
	label       string // label prefix the definition came from, for messages
	hostname    string
	port        string
	scheme      string // http or https
	noTLSVerify bool
	path        string // "" = all paths
	address     string // where a host-networked app listens; "" = not stated
}

// cloudflareLabelProblem is one route that could not be parsed.
type cloudflareLabelProblem struct {
	label string
	err   error
}

// cloudflareRouteFields are the raw route labels of one definition.
type cloudflareRouteFields struct {
	hostname, port, protocol, path, address string
	hasHostname, hasPort                    bool
	present                                 bool
}

func (f *cloudflareRouteFields) set(field, value string) {
	f.present = true
	switch field {
	case "hostname":
		f.hostname, f.hasHostname = value, true
	case "port":
		f.port, f.hasPort = value, true
	case "protocol":
		f.protocol = value
	case "path":
		f.path = value
	case "address":
		f.address = value
	}
}

// isCloudflareEnabled reports whether a container opts into the Cloudflare
// tunnel. The flag gates the unnumbered and the numbered form alike.
func isCloudflareEnabled(labels map[string]string) bool {
	return strings.EqualFold(strings.TrimSpace(labels[apptypes.LabelCloudflareEnable]), "true")
}

// parseCloudflareRoutes returns the valid route definitions of a container
// and one problem per definition that is not. A problem never affects the
// other definitions, nor anything Tailscale serves for the container.
func parseCloudflareRoutes(labels map[string]string) ([]cloudflareRouteDef, []cloudflareLabelProblem) {
	if !isCloudflareEnabled(labels) {
		return nil, nil
	}

	var unnumbered cloudflareRouteFields
	for _, field := range []string{"hostname", "port", "protocol", "path", "address"} {
		if value, ok := labels[apptypes.LabelCloudflarePrefix+field]; ok {
			unnumbered.set(field, value)
		}
	}

	var problems []cloudflareLabelProblem
	badIndex := make(map[string]bool)
	numbered := make(map[int]*cloudflareRouteFields)
	for key, value := range labels {
		m := cloudflareIndexedRegex.FindStringSubmatch(key)
		if m == nil {
			continue
		}
		// "01" would name the same route as "1", and which one wins would be
		// up to the map's order.
		idx, err := strconv.Atoi(m[1])
		if err != nil || strconv.Itoa(idx) != m[1] {
			badIndex[m[1]] = true
			continue
		}
		f := numbered[idx]
		if f == nil {
			f = &cloudflareRouteFields{}
			numbered[idx] = f
		}
		f.set(m[2], value)
	}
	indices := make([]int, 0, len(numbered))
	for idx := range numbered {
		indices = append(indices, idx)
	}
	sort.Ints(indices)

	bad := make([]string, 0, len(badIndex))
	for idx := range badIndex {
		bad = append(bad, idx)
	}
	sort.Strings(bad)
	for _, idx := range bad {
		problems = append(problems, cloudflareLabelProblem{
			label: apptypes.LabelCloudflarePrefix + idx,
			err:   fmt.Errorf("%q is not a valid route index; use a plain number without leading zeros", idx),
		})
	}

	var defs []cloudflareRouteDef
	add := func(prefix string, f cloudflareRouteFields) {
		if !f.present {
			return
		}
		def, err := validateCloudflareRoute(prefix, f)
		if err != nil {
			problems = append(problems, cloudflareLabelProblem{label: prefix, err: err})
			return
		}
		defs = append(defs, def)
	}
	add(strings.TrimSuffix(apptypes.LabelCloudflarePrefix, "."), unnumbered)
	for _, idx := range indices {
		add(apptypes.LabelCloudflarePrefix+strconv.Itoa(idx), *numbered[idx])
	}
	return defs, problems
}

func validateCloudflareRoute(prefix string, f cloudflareRouteFields) (cloudflareRouteDef, error) {
	if !f.hasHostname || strings.TrimSpace(f.hostname) == "" {
		return cloudflareRouteDef{}, fmt.Errorf("missing required label %s.hostname", prefix)
	}
	if !f.hasPort || strings.TrimSpace(f.port) == "" {
		return cloudflareRouteDef{}, fmt.Errorf("missing required label %s.port (there is no fallback to %s)", prefix, apptypes.LabelTarget)
	}
	hostname, err := normalizeCloudflareHostname(f.hostname)
	if err != nil {
		return cloudflareRouteDef{}, fmt.Errorf("%s.hostname: %w", prefix, err)
	}
	port, err := parseCloudflarePort(f.port)
	if err != nil {
		return cloudflareRouteDef{}, fmt.Errorf("%s.port: %w", prefix, err)
	}
	scheme, noTLSVerify, err := parseCloudflareProtocol(f.protocol, port)
	if err != nil {
		return cloudflareRouteDef{}, fmt.Errorf("%s.protocol: %w", prefix, err)
	}
	path, err := normalizeCloudflarePath(f.path)
	if err != nil {
		return cloudflareRouteDef{}, fmt.Errorf("%s.path: %w", prefix, err)
	}
	address := strings.TrimSpace(f.address)
	if address != "" && net.ParseIP(address) == nil {
		return cloudflareRouteDef{}, fmt.Errorf("%s.address: %q is not an IP address", prefix, f.address)
	}
	return cloudflareRouteDef{
		label:       prefix,
		hostname:    hostname,
		port:        port,
		scheme:      scheme,
		noTLSVerify: noTLSVerify,
		path:        path,
		address:     address,
	}, nil
}

// normalizeCloudflareHostname lowercases a hostname label value and checks it
// is a plain, fully qualified DNS name.
func normalizeCloudflareHostname(raw string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case strings.Contains(h, "://"):
		return "", fmt.Errorf("%q must be a hostname without a scheme, e.g. app.example.com", raw)
	case strings.Contains(h, "*"):
		return "", fmt.Errorf("%q: wildcard hostnames are not supported", raw)
	case strings.HasSuffix(h, "."):
		return "", fmt.Errorf("%q must not end with a dot", raw)
	case strings.ContainsAny(h, "/:"):
		return "", fmt.Errorf("%q must be a hostname only, without a port or path", raw)
	case len(h) > 253:
		return "", fmt.Errorf("%q is longer than 253 characters", raw)
	}
	parts := strings.Split(h, ".")
	if len(parts) < 2 {
		return "", fmt.Errorf("%q is not a fully qualified hostname, e.g. app.example.com", raw)
	}
	for _, part := range parts {
		if !dnsLabelRegex.MatchString(part) {
			return "", fmt.Errorf("%q is not a valid DNS name", raw)
		}
	}
	return h, nil
}

func parseCloudflarePort(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if !portRegex.MatchString(p) {
		return "", fmt.Errorf("%q is not a port number", raw)
	}
	n, err := strconv.Atoi(p)
	if err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("%q is out of range (1 to 65535)", raw)
	}
	return strconv.Itoa(n), nil
}

// parseCloudflareProtocol returns the origin scheme and whether TLS
// verification is skipped. The default is https for port 443, else http.
func parseCloudflareProtocol(raw, port string) (string, bool, error) {
	switch p := strings.ToLower(strings.TrimSpace(raw)); p {
	case "":
		if port == "443" {
			return "https", false, nil
		}
		return "http", false, nil
	case "http", "https":
		return p, false, nil
	case "https+insecure":
		return "https", true, nil
	default:
		return "", false, fmt.Errorf("%q is not supported (use http, https or https+insecure)", raw)
	}
}

// normalizeCloudflarePath turns a path label into a literal prefix: leading
// "/", no trailing "/". "" and "/" both mean all paths and yield "".
func normalizeCloudflarePath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", nil
	}
	if !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%q must start with /", raw)
	}
	if strings.ContainsAny(p, "?# \t") {
		return "", fmt.Errorf("%q must be a plain path, without a query, fragment or spaces", raw)
	}
	return strings.TrimRight(p, "/"), nil
}

// SetCloudflareEnabled tells the client whether the Cloudflare provider runs.
// While it is off, GetEnabledContainers warns once per container that carries
// Cloudflare labels. Call it before the first reconcile.
func (c *Client) SetCloudflareEnabled(enabled bool) {
	c.cloudflareEnabled.Store(enabled)
}

// SetCloudflareOffReason sets why the provider is off, for that warning, e.g.
// "CLOUDFLARE_API_TOKEN is not set". Call it before the first reconcile.
func (c *Client) SetCloudflareOffReason(reason string) {
	c.cfMu.Lock()
	c.cfOffReason = reason
	c.cfMu.Unlock()
}

// GetCloudflareRoutes returns one route per complete Cloudflare definition on
// the running containers. A definition that fails validation, or whose
// backend cannot be resolved, is skipped with a warning (logged once per
// container and problem). Any Docker failure other than a container that
// vanished is returned as an error, so the caller never mistakes a partial
// listing for removed routes.
func (c *Client) GetCloudflareRoutes(ctx context.Context) ([]cloudflare.Route, error) {
	containers, err := c.cli.ContainerList(ctx, container.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list containers: %w", err)
	}

	present := make(map[string]struct{})
	var routes []cloudflare.Route
	for _, cont := range containers {
		if !isCloudflareEnabled(cont.Labels) {
			continue
		}
		present[cont.ID] = struct{}{}
		defs, problems := parseCloudflareRoutes(cont.Labels)

		inspect, err := c.cli.ContainerInspect(ctx, cont.ID)
		if err != nil {
			if cerrdefs.IsNotFound(err) {
				continue // removed since the listing; its routes go with it
			}
			return nil, fmt.Errorf("failed to inspect container %s: %w", shortContainerID(cont.ID), err)
		}
		cctx := newContainerCtx(cont.ID, cont.Labels, inspect)

		if len(defs) == 0 && len(problems) == 0 {
			problems = append(problems, cloudflareLabelProblem{
				label: apptypes.LabelCloudflareEnable,
				err: fmt.Errorf("%s=true but no route is defined; set %s and %s (or the numbered form %s1.hostname)",
					apptypes.LabelCloudflareEnable, apptypes.LabelCloudflareHostname, apptypes.LabelCloudflarePort, apptypes.LabelCloudflarePrefix),
			})
		}
		for _, def := range defs {
			ip, port, err := c.resolveCloudflareBackend(cctx, def.port, def.address)
			if err != nil {
				problems = append(problems, cloudflareLabelProblem{label: def.label, err: fmt.Errorf("backend for %s: %w", def.hostname, err)})
				continue
			}
			routes = append(routes, cloudflare.Route{
				ContainerID:   shortContainerID(cont.ID),
				ContainerName: cctx.containerName,
				Hostname:      def.hostname,
				Path:          def.path,
				Service:       def.scheme + "://" + net.JoinHostPort(ip, port),
				NoTLSVerify:   def.noTLSVerify,
				CloudIgnored:  IsCloudIgnored(cont.Labels),
			})
		}
		for _, p := range problems {
			c.warnCloudflareRouteOnce(cont.ID, cctx.containerName, p)
		}
	}
	c.pruneCloudflareRouteWarnings(present)
	return routes, nil
}

// resolveCloudflareBackend returns the address the connector, which runs in the
// host's network, reaches a container port at. It is resolveDestPort, with two
// differences. A port published on IPv6 alone is usable, because cloudflared can
// dial it (publishedBackend refuses it for tailscale serve). And Docker does not
// know where an app in the host's network listens, so there the address label has
// to say it: on 127.0.0.1 another program may listen on the same port number, and
// that one must not become public.
func (c *Client) resolveCloudflareBackend(cctx *containerCtx, port, address string) (string, string, error) {
	if cctx.isHostNetwork {
		if address == "" {
			return "", "", fmt.Errorf("the container uses network_mode: host, and Docker does not tell which address the app listens on: set the address label next to the port label (%s, or the numbered form) to that address, e.g. 127.0.0.1 or 192.168.1.20 (0.0.0.0 if it listens on all)", apptypes.LabelCloudflareAddress)
		}
		ip, rank := connectorAddress(address)
		if rank == 0 {
			return "", "", fmt.Errorf("%q is not an IP address", address)
		}
		return ip, port, nil
	}
	if address != "" {
		return "", "", fmt.Errorf("the address label (%s) is only for containers with network_mode: host; remove it", apptypes.LabelCloudflareAddress)
	}
	if cctx.isDirectMode {
		return c.resolveDestPort(cctx, port)
	}
	var bindings []nat.PortBinding
	if cctx.inspect.NetworkSettings != nil {
		// What Docker bound, not what HostConfig asked for.
		bindings = cctx.inspect.NetworkSettings.Ports[nat.Port(port+"/tcp")]
	}
	best, bestRank := nat.PortBinding{}, 0
	for _, b := range bindings {
		ip, rank := connectorAddress(b.HostIP)
		if b.HostPort == "" || b.HostPort == "0" || rank <= bestRank {
			continue
		}
		best, bestRank = nat.PortBinding{HostIP: ip, HostPort: b.HostPort}, rank
	}
	if bestRank == 0 {
		return "", "", fmt.Errorf("container port %s is not published on the host (docktail.service.direct=false): add 'ports: [\"%s:%s\"]', or remove the label to use the container IP", port, port, port)
	}
	return best.HostIP, best.HostPort, nil
}

// connectorAddress maps the address a port is bound to onto the one to connect
// to, with a preference: loopback by way of an IPv4 wildcard or a loopback
// binding, then any other IPv4 address, then IPv6 (which cloudflared can dial,
// unlike tailscale serve). 0 is an unusable address.
func connectorAddress(hostIP string) (string, int) {
	if hostIP == "" {
		return "127.0.0.1", 4
	}
	ip := net.ParseIP(hostIP)
	switch {
	case ip == nil:
		return "", 0
	case ip.To4() != nil && ip.IsUnspecified():
		return "127.0.0.1", 4
	case ip.To4() != nil && ip.IsLoopback():
		return ip.String(), 3
	case ip.To4() != nil:
		return ip.String(), 2
	case ip.IsUnspecified():
		return "::1", 1
	}
	return ip.String(), 1
}

// warnCloudflareRouteOnce logs a route problem the first time it is seen for a
// container, so a broken label does not repeat on every reconcile.
func (c *Client) warnCloudflareRouteOnce(containerID, containerName string, p cloudflareLabelProblem) {
	key := p.label + "\x00" + p.err.Error()
	c.cfMu.Lock()
	if c.cfRouteWarned == nil {
		c.cfRouteWarned = make(map[string]map[string]struct{})
	}
	seen := c.cfRouteWarned[containerID]
	if seen == nil {
		seen = make(map[string]struct{})
		c.cfRouteWarned[containerID] = seen
	}
	_, dup := seen[key]
	seen[key] = struct{}{}
	c.cfMu.Unlock()
	if dup {
		return
	}
	log.Warn().
		Err(p.err).
		Str("container_id", shortContainerID(containerID)).
		Str("container_name", containerName).
		Str("label", p.label).
		Msg("Invalid Cloudflare route, skipping it (the container's other routes and Tailscale services are unaffected)")
}

func (c *Client) pruneCloudflareRouteWarnings(present map[string]struct{}) {
	c.cfMu.Lock()
	defer c.cfMu.Unlock()
	for id := range c.cfRouteWarned {
		if _, ok := present[id]; !ok {
			delete(c.cfRouteWarned, id)
		}
	}
}

// checkCloudflareLabels runs the per-container Cloudflare notices over one
// container listing and forgets containers that are gone: the docktail.cloud.*
// typo hint, and, while the provider is off, that Cloudflare labels have no
// effect. Each is logged once per container ID. GetEnabledContainers calls it
// from its own listing, so the notices cost no extra Docker call.
func (c *Client) checkCloudflareLabels(containers []container.Summary) {
	enabled := c.cloudflareEnabled.Load()
	c.cfMu.Lock()
	offReason := c.cfOffReason
	c.cfMu.Unlock()
	if offReason == "" {
		offReason = "see the startup log"
	}
	present := make(map[string]struct{}, len(containers))
	for _, cont := range containers {
		present[cont.ID] = struct{}{}
		name := containerSummaryName(cont)
		for _, typo := range cloudTypoLabels {
			if _, ok := cont.Labels[typo]; ok && c.noticeOnce(cont.ID, "typo") {
				log.Warn().
					Str("container_id", shortContainerID(cont.ID)).
					Str("container_name", name).
					Str("label", typo).
					Msgf("Label %s does nothing: did you mean %s%s? (docktail.cloud.* configures DockTail Cloud, docktail.cloudflare.* the Cloudflare Tunnel)",
						typo, apptypes.LabelCloudflarePrefix, strings.TrimPrefix(typo, apptypes.LabelCloudPrefix))
				break
			}
		}
		if !enabled && isCloudflareEnabled(cont.Labels) && c.noticeOnce(cont.ID, "no-token") {
			log.Warn().
				Str("container_id", shortContainerID(cont.ID)).
				Str("container_name", name).
				Str("reason", offReason).
				Msgf("Container has docktail.cloudflare.* labels but the Cloudflare provider is off (%s), so it is not published through Cloudflare", offReason)
		}
	}
	c.cfMu.Lock()
	for id := range c.cfNoticed {
		if _, ok := present[id]; !ok {
			delete(c.cfNoticed, id)
		}
	}
	c.cfMu.Unlock()
}

// noticeOnce reports whether the notice kind has not been logged for the
// container yet, and marks it logged.
func (c *Client) noticeOnce(containerID, kind string) bool {
	c.cfMu.Lock()
	defer c.cfMu.Unlock()
	if c.cfNoticed == nil {
		c.cfNoticed = make(map[string]map[string]struct{})
	}
	kinds := c.cfNoticed[containerID]
	if kinds == nil {
		kinds = make(map[string]struct{})
		c.cfNoticed[containerID] = kinds
	}
	if _, ok := kinds[kind]; ok {
		return false
	}
	kinds[kind] = struct{}{}
	return true
}

func containerSummaryName(cont container.Summary) string {
	if len(cont.Names) == 0 {
		return shortContainerID(cont.ID)
	}
	return strings.TrimPrefix(cont.Names[0], "/")
}

// HostIdentity reads the Docker engine ID and host name with one `docker info`
// call. engineID is "" when the daemon does not report one (a socket proxy
// without INFO=1); err is set only when the call itself failed.
func (c *Client) HostIdentity(ctx context.Context) (engineID, hostname string, err error) {
	info, err := c.cli.Info(ctx)
	if err != nil {
		return "", "", fmt.Errorf("docker info: %w", err)
	}
	return info.ID, info.Name, nil
}
