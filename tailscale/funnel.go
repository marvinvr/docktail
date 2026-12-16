package tailscale

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/rs/zerolog/log"

	apptypes "github.com/marvinvr/docktail/types"
)

// FunnelStatus is the node-level part of tailscaled's serve config (ipn.ServeConfig)
// as printed by 'tailscale funnel status --json'. TCP and Web also hold
// tailnet-only serve endpoints; only AllowFunnel makes a host:port public.
type FunnelStatus struct {
	TCP         map[string]TailscaleTCPConfig `json:"TCP"`
	Web         map[string]TailscaleWebConfig `json:"Web"`
	AllowFunnel map[string]bool               `json:"AllowFunnel"`
}

type CurrentFunnel struct {
	PublicPort  string
	Path        string
	Protocol    string
	Destination string
}

func extractPort(value string) string {
	idx := strings.LastIndex(value, ":")
	if idx == -1 || idx == len(value)-1 {
		return ""
	}
	return value[idx+1:]
}

func normalizeDesiredFunnelProtocol(protocol string) string {
	if protocol == "http" {
		return "https"
	}
	return protocol
}

func normalizeFunnelPath(path string) string {
	if path == "" {
		return "/"
	}
	return path
}

func isHTTPFunnelProtocol(protocol string) bool {
	return normalizeDesiredFunnelProtocol(protocol) == "https"
}

func funnelKey(publicPort, path, protocol string) string {
	if isHTTPFunnelProtocol(protocol) {
		return publicPort + "|" + normalizeFunnelPath(path)
	}
	return publicPort
}

func desiredFunnelKey(svc *apptypes.ContainerService) string {
	return funnelKey(svc.FunnelFunnelPort, svc.FunnelPath, svc.FunnelProtocol)
}

func desiredFunnelEndpoint(svc *apptypes.ContainerService) string {
	if isHTTPFunnelProtocol(svc.FunnelProtocol) {
		return svc.FunnelFunnelPort + normalizeFunnelPath(svc.FunnelPath)
	}
	return svc.FunnelFunnelPort
}

func desiredFunnelDestination(svc *apptypes.ContainerService) string {
	switch svc.FunnelProtocol {
	case "tcp", "tls-terminated-tcp":
		return fmt.Sprintf("tcp://%s:%s", svc.FunnelIPAddress, svc.FunnelTargetPort)
	default:
		return fmt.Sprintf("http://%s:%s", svc.FunnelIPAddress, svc.FunnelTargetPort)
	}
}

func currentFunnelMatchesDesired(current CurrentFunnel, svc *apptypes.ContainerService) bool {
	if current.PublicPort == "" {
		return false
	}

	if current.Protocol == "" && current.Destination == "" {
		return false
	}

	if current.Protocol != "" && current.Protocol != normalizeDesiredFunnelProtocol(svc.FunnelProtocol) {
		return false
	}

	if isHTTPFunnelProtocol(svc.FunnelProtocol) && normalizeFunnelPath(current.Path) != normalizeFunnelPath(svc.FunnelPath) {
		return false
	}

	if current.Destination != "" && !sameDestination(current.Destination, desiredFunnelDestination(svc)) {
		return false
	}

	return true
}

func isFunnelACLError(output string) bool {
	return strings.Contains(output, "list of allowed nodes in the tailnet policy file does not include") ||
		strings.Contains(output, "Funnel is enabled, but the list of allowed nodes")
}

// parseFunnelStatus returns the public endpoints of a status. Ports without
// AllowFunnel are tailnet-only and left out.
func parseFunnelStatus(status FunnelStatus) map[string]CurrentFunnel {
	funnels := make(map[string]CurrentFunnel)
	for hostPort, allowed := range status.AllowFunnel {
		port := extractPort(hostPort)
		if !allowed || port == "" {
			continue
		}

		tcpConfig, ok := status.TCP[port]
		if !ok {
			// Allowed, but nothing is served there.
			continue
		}

		if !tcpConfig.HTTP && !tcpConfig.HTTPS {
			protocol := serviceProtocol(tcpConfig)
			funnels[funnelKey(port, "", protocol)] = CurrentFunnel{
				PublicPort:  port,
				Protocol:    protocol,
				Destination: tcpConfig.TCPForward,
			}
			continue
		}

		for path, handler := range status.Web[hostPort].Handlers {
			if handler.Proxy == "" {
				continue
			}
			path = normalizeFunnelPath(path)
			funnels[funnelKey(port, path, "https")] = CurrentFunnel{
				PublicPort:  port,
				Path:        path,
				Protocol:    "https",
				Destination: handler.Proxy,
			}
		}
	}

	return funnels
}

// getCurrentFunnels retrieves the current funnel status
// Returns a map keyed by public port for TCP-style funnels and public port plus
// path for HTTP(S) funnels. A status that cannot be read or parsed is an error,
// never "no funnels".
func (c *Client) getCurrentFunnels(ctx context.Context) (map[string]CurrentFunnel, error) {
	var status FunnelStatus
	if err := c.readStatusJSON(ctx, "funnel", &status); err != nil {
		return nil, err
	}

	funnels := parseFunnelStatus(status)

	log.Debug().
		Int("funnel_count", len(funnels)).
		Msg("Retrieved current funnel status")

	return funnels, nil
}

// reconcileFunnels manages funnel configuration for all desired services
// Funnel is INDEPENDENT of serve and can be configured separately
func (c *Client) reconcileFunnels(ctx context.Context, desiredServices []*apptypes.ContainerService) error {
	log.Debug().
		Int("service_count", len(desiredServices)).
		Msg("Reconciling funnel configurations")

	// Build map of desired funnels and check for duplicate funnel targets.
	// HTTP(S) funnels can share a public port when their paths differ. TCP-style
	// funnels are still limited to one active funnel per public port.
	desiredFunnels := make(map[string]*apptypes.ContainerService)
	funnelPortUsage := make(map[string]string) // funnel-port -> container name
	var duplicatePortErrors []string

	for _, svc := range desiredServices {
		if svc.FunnelEnabled {
			key := desiredFunnelKey(svc)
			desiredFunnels[key] = svc

			// Check for duplicate funnel destination usage.
			if existingContainer, exists := funnelPortUsage[key]; exists {
				errMsg := fmt.Sprintf(
					"funnel target %s conflict: containers '%s' and '%s' cannot share the same public funnel endpoint",
					key, existingContainer, svc.ContainerName,
				)
				duplicatePortErrors = append(duplicatePortErrors, errMsg)
				log.Error().
					Str("funnel_port", svc.FunnelFunnelPort).
					Str("funnel_path", svc.FunnelPath).
					Str("container1", existingContainer).
					Str("container2", svc.ContainerName).
					Msg("Duplicate funnel target detected")
			} else {
				funnelPortUsage[key] = svc.ContainerName
			}
		}
	}

	// Pick up the funnels an earlier DockTail process left behind. On failure the
	// funnels of this process are still reconciled.
	if err := c.syncFunnelRecords(ctx, desiredFunnels); err != nil {
		log.Error().Err(err).Msg("Failed to sync funnel ownership records: funnels left over from before a restart may still be PUBLIC; retrying on the next reconciliation")
	}

	// Remove stale funnels first. They are derived from what DockTail set up, not
	// from the funnel status, so an unreadable status can never keep a funnel
	// public after its container is gone.
	var reconcileErrors []error
	staleFunnels := make([]string, 0)
	for key := range c.managedFunnels {
		if _, desired := desiredFunnels[key]; !desired {
			staleFunnels = append(staleFunnels, key)
		}
	}
	if err := c.removeFunnels(ctx, staleFunnels); err != nil {
		log.Error().
			Err(err).
			Strs("public_endpoints", staleFunnels).
			Msg("Failed to remove stale funnels: they may still be PUBLIC; retrying on the next reconciliation")
		reconcileErrors = append(reconcileErrors, err)
	}

	// If there are duplicate port errors, log them all and return error
	if len(duplicatePortErrors) > 0 {
		for _, errMsg := range duplicatePortErrors {
			log.Error().Msg(errMsg)
		}
		reconcileErrors = append(reconcileErrors, fmt.Errorf("funnel configuration error: %d containers have conflicting funnel endpoints", len(duplicatePortErrors)))
		return errors.Join(reconcileErrors...)
	}

	currentFunnels, err := c.getCurrentFunnels(ctx)
	if err != nil {
		log.Error().Err(err).Msg("Funnel status is unknown, applying all desired funnels")
		reconcileErrors = append(reconcileErrors, err)
	}

	// Find funnels to add or update.
	var applyErrors []error
	for key, svc := range desiredFunnels {
		current, exists := currentFunnels[key]

		if exists && currentFunnelMatchesDesired(current, svc) {
			log.Debug().
				Str("container", svc.ContainerName).
				Str("public_port", svc.FunnelFunnelPort).
				Str("funnel_path", svc.FunnelPath).
				Msg("Funnel already configured correctly")
			c.managedFunnels[key] = struct{}{}
			continue
		}

		log.Info().
			Str("container", svc.ContainerName).
			Str("public_port", svc.FunnelFunnelPort).
			Str("funnel_path", svc.FunnelPath).
			Msg("Enabling funnel")

		if err := c.addFunnel(ctx, svc); err != nil {
			log.Error().
				Err(err).
				Str("container", svc.ContainerName).
				Msg("Failed to enable funnel")
			applyErrors = append(applyErrors, fmt.Errorf("%s:%s: %w", svc.ContainerName, key, err))
			continue
		}
	}

	if len(applyErrors) > 0 {
		reconcileErrors = append(reconcileErrors, fmt.Errorf("failed to enable %d funnel(s): %w", len(applyErrors), errors.Join(applyErrors...)))
	}

	return errors.Join(reconcileErrors...)
}

// addFunnel enables Tailscale Funnel for a service (public internet access)
// Funnel is INDEPENDENT of serve - uses the machine's hostname, not service names
// Exposes at: https://<machine-hostname>.<tailnet>.ts.net:<funnel-port>
func (c *Client) addFunnel(ctx context.Context, svc *apptypes.ContainerService) error {
	if !svc.FunnelEnabled {
		return nil
	}

	// Build destination using funnel's own target port
	funnelDestination := desiredFunnelDestination(svc)

	var cmd *exec.Cmd

	// Build funnel command based on protocol
	// Note: Funnel uses machine hostname, NOT service names
	switch svc.FunnelProtocol {
	case "https", "http":
		// HTTPS funnel: tailscale funnel --bg --https=<funnel-port> http://localhost:<host-port>
		portArg := fmt.Sprintf("--https=%s", svc.FunnelFunnelPort)
		pathArg := fmt.Sprintf("--set-path=%s", normalizeFunnelPath(svc.FunnelPath))
		cmd = c.tailscaleCmd(ctx, "funnel", "--bg", portArg, pathArg, funnelDestination)

	case "tcp":
		// TCP funnel: tailscale funnel --bg --tcp=<funnel-port> tcp://localhost:<host-port>
		portArg := fmt.Sprintf("--tcp=%s", svc.FunnelFunnelPort)
		tcpDest := fmt.Sprintf("tcp://%s:%s", svc.FunnelIPAddress, svc.FunnelTargetPort)
		cmd = c.tailscaleCmd(ctx, "funnel", "--bg", portArg, tcpDest)

	case "tls-terminated-tcp":
		// TLS-terminated TCP funnel
		portArg := fmt.Sprintf("--tls-terminated-tcp=%s", svc.FunnelFunnelPort)
		tcpDest := fmt.Sprintf("tcp://%s:%s", svc.FunnelIPAddress, svc.FunnelTargetPort)
		cmd = c.tailscaleCmd(ctx, "funnel", "--bg", portArg, tcpDest)

	default:
		return fmt.Errorf("unsupported funnel protocol: %s", svc.FunnelProtocol)
	}

	log.Debug().
		Str("command", cmd.String()).
		Str("container", svc.ContainerName).
		Str("funnel_protocol", svc.FunnelProtocol).
		Str("funnel_container_port", svc.FunnelPort).
		Str("funnel_host_port", svc.FunnelTargetPort).
		Str("funnel_public_port", svc.FunnelFunnelPort).
		Str("funnel_path", svc.FunnelPath).
		Str("destination", funnelDestination).
		Msg("Executing tailscale funnel command (uses machine hostname, not service name)")

	output, err := cmd.CombinedOutput()
	if err != nil {
		stderr := string(output)
		if isServeConfigDeniedError(stderr) {
			return errors.New(serveConfigDeniedMessage("enable funnel"))
		}
		if isFunnelACLError(stderr) {
			return fmt.Errorf(
				"failed to enable funnel: this node is not allowed by your Tailscale funnel policy.\n"+
					"Add the node to the allowed funnel nodes in your tailnet policy, then retry.\n"+
					"Output: %s",
				stderr,
			)
		}
		return fmt.Errorf("failed to enable funnel: %w\nOutput: %s", err, stderr)
	}

	// The command succeeded, so the endpoint may be public from here on. Own it
	// even if the verification below fails, or nothing would ever remove it.
	c.managedFunnels[desiredFunnelKey(svc)] = struct{}{}

	currentFunnels, verifyErr := c.getCurrentFunnels(ctx)
	if verifyErr != nil {
		return fmt.Errorf("funnel command succeeded but status verification failed: %w", verifyErr)
	}

	current, exists := currentFunnels[desiredFunnelKey(svc)]
	if !exists || !currentFunnelMatchesDesired(current, svc) {
		stderr := string(output)
		if isFunnelACLError(stderr) {
			return fmt.Errorf(
				"tailscale funnel command completed but the funnel was not created because this node is not allowed by your Tailscale funnel policy.\n"+
					"Add the node to the allowed funnel nodes in your tailnet policy, then retry.\n"+
					"Output: %s",
				stderr,
			)
		}
		return fmt.Errorf(
			"tailscale funnel command completed but the requested public endpoint %s is not active.\nOutput: %s",
			desiredFunnelEndpoint(svc), stderr,
		)
	}

	log.Info().
		Str("container", svc.ContainerName).
		Str("public_port", svc.FunnelFunnelPort).
		Str("funnel_path", svc.FunnelPath).
		Str("protocol", svc.FunnelProtocol).
		Msg("Funnel enabled - publicly accessible at https://<machine-hostname>.<tailnet>.ts.net:" + svc.FunnelFunnelPort)

	return nil
}

// removeFunnels takes the given DockTail-managed funnels offline and forgets
// them. They stay managed on error, so the next cycle retries.
//
// It edits the serve config directly because the CLI offers nothing suitable:
// "tailscale funnel reset" empties the whole config, Services and funnels
// DockTail does not own included, and "tailscale funnel --tcp=<port> off"
// leaves the port's AllowFunnel entry behind.
func (c *Client) removeFunnels(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}

	log.Info().Strs("public_endpoints", keys).Msg("Removing funnels")

	err := c.updateServeConfig(ctx, func(cfg map[string]any) bool {
		changed := false
		for _, key := range keys {
			if removeFunnelFromConfig(cfg, key) {
				changed = true
			}
			if removeFunnelRecords(cfg, key) {
				changed = true
			}
		}
		return changed
	})
	if err != nil {
		return fmt.Errorf("failed to remove %d funnel(s): %w", len(keys), err)
	}

	for _, key := range keys {
		delete(c.managedFunnels, key)
	}
	log.Info().Strs("public_endpoints", keys).Msg("Funnels removed")
	return nil
}

// removeFunnelFromConfig removes one funnel (see funnelKey) from a raw serve
// config and reports whether anything changed. A port that is not funneled, or
// that now serves the other kind of endpoint, was reconfigured by someone else
// and is left alone.
func removeFunnelFromConfig(cfg map[string]any, key string) bool {
	port, path, isWeb := strings.Cut(key, "|")
	allowFunnel, _ := cfg["AllowFunnel"].(map[string]any)
	tcp, _ := cfg["TCP"].(map[string]any)
	web, _ := cfg["Web"].(map[string]any)

	changed := false
	for hostPort := range allowFunnel {
		if isFunnelRecord(hostPort) || extractPort(hostPort) != port {
			continue
		}

		if handler, ok := tcp[port].(map[string]any); ok {
			servesWeb := handler["HTTPS"] == true || handler["HTTP"] == true
			if servesWeb != isWeb {
				continue
			}
		}

		if isWeb {
			site, _ := web[hostPort].(map[string]any)
			handlers, _ := site["Handlers"].(map[string]any)
			if _, ok := handlers[path]; ok {
				delete(handlers, path)
				changed = true
			}
			if len(handlers) > 0 {
				continue // other paths still use this port
			}
			delete(web, hostPort)
		}

		delete(tcp, port)
		delete(allowFunnel, hostPort)
		changed = true
	}
	return changed
}
