package tailscale

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"golang.org/x/oauth2/clientcredentials"

	apptypes "github.com/marvinvr/docktail/types"
)

// Client handles Tailscale CLI interactions and API calls
type Client struct {
	socketPath           string
	tailnet              string
	baseURL              string
	httpClient           *http.Client
	apiSyncEnabled       bool
	mu                   sync.RWMutex // guards serverVersion (read by tailscaleCmd, written by DetectVersionMismatch)
	serverVersion        string       // set when CLI/daemon version mismatch detected
	managedFunnels       map[string]struct{}
	ignoredServices      map[string]struct{}
	deleteUnusedServices bool
	onceMu               sync.Mutex          // guards logged
	logged               map[string]struct{} // warnings already logged, see firstTime
}

// setServerVersion / getServerVersion guard serverVersion so the DockTail Cloud
// collector can call read-only CLI commands (serve status, status) concurrently
// with the reconciler's DetectVersionMismatch without a data race.
func (c *Client) setServerVersion(v string) {
	c.mu.Lock()
	c.serverVersion = v
	c.mu.Unlock()
}

func (c *Client) getServerVersion() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.serverVersion
}

// ClientConfig holds configuration for creating a Tailscale client
type ClientConfig struct {
	SocketPath         string
	Tailnet            string
	APIKey             string
	OAuthClientID      string
	OAuthClientSecret  string
	IgnoreServiceNames []string
	// DeleteUnusedServices enables removal of tailnet Service definitions that
	// are no longer advertised by any host during reconciliation.
	DeleteUnusedServices bool
}

// NewClient creates a new Tailscale client
// Prefers OAuth credentials over API key if both are provided
func NewClient(cfg ClientConfig) *Client {
	client := &Client{
		socketPath:           cfg.SocketPath,
		tailnet:              cfg.Tailnet,
		baseURL:              "https://api.tailscale.com",
		managedFunnels:       make(map[string]struct{}),
		ignoredServices:      make(map[string]struct{}),
		deleteUnusedServices: cfg.DeleteUnusedServices,
	}

	for _, serviceName := range cfg.IgnoreServiceNames {
		normalized := normalizeServiceName(serviceName)
		if normalized != "" {
			client.ignoredServices[normalized] = struct{}{}
		}
	}

	// Prefer OAuth over API key
	if cfg.OAuthClientID != "" && cfg.OAuthClientSecret != "" {
		oauthConfig := &clientcredentials.Config{ //nolint:gosec // G101: TokenURL is a public endpoint; the credentials come from the environment
			ClientID:     cfg.OAuthClientID,
			ClientSecret: cfg.OAuthClientSecret,
			TokenURL:     "https://api.tailscale.com/api/v2/oauth/token",
		}
		// The oauth2 client handles token refresh automatically
		client.httpClient = oauthConfig.Client(context.Background())
		client.httpClient.Timeout = 10 * time.Second
		client.apiSyncEnabled = true
		log.Info().Msg("Tailscale API: using OAuth client credentials")
	} else if cfg.APIKey != "" {
		// Fall back to API key with custom transport
		client.httpClient = &http.Client{
			Timeout:   10 * time.Second,
			Transport: &apiKeyTransport{apiKey: cfg.APIKey},
		}
		client.apiSyncEnabled = true
		log.Info().Msg("Tailscale API: using API key")
	} else {
		// No API credentials - API sync disabled
		client.httpClient = &http.Client{
			Timeout: 10 * time.Second,
		}
		client.apiSyncEnabled = false
		log.Info().Msg("Tailscale API: no credentials configured, control plane sync disabled")
	}

	return client
}

// apiKeyTransport adds the API key as a Bearer token to requests
type apiKeyTransport struct {
	apiKey string
}

func (t *apiKeyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req.Header.Set("Authorization", "Bearer "+t.apiKey)
	return http.DefaultTransport.RoundTrip(req)
}

// ServiceEndpoint represents a single endpoint for comparison
type ServiceEndpoint struct {
	ServiceName   string   // e.g., "svc:web"
	Port          string   // e.g., "443"
	Protocol      string   // e.g., "http", "https", "tcp"
	Path          string   // HTTP(S) handler path, empty for TCP
	Destination   string   // e.g., "http://localhost:9080"
	ProxyProtocol int      // 0, 1, or 2 as reported by `tailscale serve status`
	AcceptAppCaps []string // app capabilities forwarded to the backend, HTTP(S) only
	Redirect      string   // HTTP redirect target, set instead of Destination on a redirect endpoint
}

// TailscaleStatus represents the structure of 'tailscale serve status --json'
type TailscaleStatus struct {
	Services map[string]TailscaleService `json:"Services"`
}

type TailscaleService struct {
	TCP map[string]TailscaleTCPConfig `json:"TCP"`
	Web map[string]TailscaleWebConfig `json:"Web"`
}

type TailscaleTCPConfig struct {
	HTTP         bool   `json:"HTTP"`
	HTTPS        bool   `json:"HTTPS"`
	TerminateTLS string `json:"TerminateTLS"`
	// TCPForward is the backend address ("host:port") for plain-TCP service
	// and TLS-terminated-TCP endpoints. HTTP/HTTPS endpoints leave this empty
	// and store their backend in the Web handler config instead.
	TCPForward string `json:"TCPForward"`
	// ProxyProtocol is the PROXY protocol version prepended on TCP forwards.
	// Omitted (0) when Tailscale is not sending a PROXY header.
	ProxyProtocol int `json:"ProxyProtocol"`
}

type TailscaleWebConfig struct {
	Handlers map[string]TailscaleHandler `json:"Handlers"`
}

type TailscaleHandler struct {
	Proxy         string   `json:"Proxy"`
	AcceptAppCaps []string `json:"AcceptAppCaps"`
	Redirect      string   `json:"Redirect"`
}

// ReconcileServices compares desired services with current services and makes necessary changes
func (c *Client) ReconcileServices(ctx context.Context, desiredServices []*apptypes.ContainerService) error {
	// Re-detect version mismatch each cycle in case tailscaled was updated
	c.DetectVersionMismatch(ctx)
	c.WarnIfSocketMissing()

	// Services asking for an HTTP-to-HTTPS redirect get a derived port-80
	// endpoint, reconciled like any other one from here on.
	desiredServices, magicDNSSuffix := c.withHTTPRedirects(ctx, desiredServices)

	serviceDesiredCount := 0
	for _, svc := range desiredServices {
		if svc.ServiceEnabled {
			serviceDesiredCount++
		}
	}

	log.Info().
		Int("desired_count", serviceDesiredCount).
		Msg("Starting service reconciliation using CLI commands")

	// Build map of desired services for easy lookup. Endpoints claimed by more
	// than one container are left out: nobody may win them, see
	// buildDesiredServiceMap.
	desiredMap, conflicts := buildDesiredServiceMap(desiredServices)
	for _, key := range sortedConflictKeys(conflicts) {
		log.Error().
			Str("key", key).
			Strs("containers", conflicts[key]).
			Msg("Service endpoint conflict: several containers declare the same service name and port; leaving the current state untouched until only one of them claims it")
	}

	conflictedNames := make(map[string]struct{})
	for _, svc := range desiredServices {
		if _, conflicted := conflicts[desiredServiceKey(svc)]; svc.ServiceEnabled && conflicted {
			conflictedNames[normalizeServiceName(svc.ServiceName)] = struct{}{}
		}
	}

	// Errors that must not keep the steps after them from running.
	var reconcileErrors []error

	// Get current services
	currentServices, err := c.GetCurrentServices(ctx)
	if err != nil {
		// Stale services cannot be told apart without the current state. Keep the
		// desired ones up, but fail the cycle instead of skipping removals silently.
		log.Error().Err(err).Msg("Failed to get current services: applying all desired services, but stale services are NOT removed this cycle and may stay reachable")
		reconcileErrors = append(reconcileErrors, fmt.Errorf("stale services not removed: %w", err))
		currentServices = make(map[string]ServiceEndpoint)
	}

	log.Info().
		Int("current_service_count", len(currentServices)).
		Msg("Retrieved current service state from Tailscale")

	// A drained service can retain its matching Serve configuration. Read prefs
	// once per cycle so that interrupted cleanup and other advertisement drift
	// are repaired without rewriting otherwise healthy endpoints.
	var advertisedServices map[string]struct{}
	if serviceDesiredCount > 0 {
		advertisedServices, err = c.getAdvertisedServices(ctx)
		if err != nil {
			log.Warn().Err(err).Msg("Advertisement state is unknown; skipping advertisement drift repair this cycle")
		}
	}

	// Track what we need to add and remove
	toAdd := make(map[string]*apptypes.ContainerService)
	toRemove := make(map[string]ServiceEndpoint)
	pathsToRemove := make(map[string]ServiceEndpoint)
	toAdvertise := make(map[string]struct{})

	// Find services to add (in desired but not in current, or changed)
	for key, desired := range desiredMap {
		if current, exists := currentServices[key]; !exists {
			// Service doesn't exist - add it
			toAdd[key] = desired
			log.Debug().
				Str("key", key).
				Str("service", desired.ServiceName).
				Msg("Service not found in current state, will add")
		} else {
			// Service exists - check if configuration changed
			if serviceConfigChanged(current, desired) {
				toAdd[key] = desired
				if (current.Protocol == "http" || current.Protocol == "https") &&
					normalizeServicePath(current.Path) != normalizeServicePath(desired.ServicePath) {
					pathsToRemove[key] = current
				}
				log.Info().
					Str("key", key).
					Str("service", desired.ServiceName).
					Str("current_dest", current.Destination).
					Str("expected_dest", buildDestination(desired)).
					Str("current_protocol", current.Protocol).
					Str("expected_protocol", desired.ServiceProtocol).
					Str("current_path", current.Path).
					Str("expected_path", desired.ServicePath).
					Int("current_proxy_protocol", current.ProxyProtocol).
					Int("expected_proxy_protocol", desired.ProxyProtocol).
					Strs("current_accept_app_caps", current.AcceptAppCaps).
					Strs("expected_accept_app_caps", desired.AcceptAppCaps).
					Msg("Service configuration changed, will update")
			} else {
				// Only restore known-missing advertisements for matching endpoints.
				// Advertising affects every port of a service, so freeze conflicted
				// names, including their non-conflicting sibling ports.
				name := current.ServiceName
				_, conflicted := conflictedNames[normalizeServiceName(name)]
				if advertisedServices != nil && !conflicted && !c.shouldIgnoreService(name) {
					if _, advertised := advertisedServices[name]; !advertised {
						toAdvertise[name] = struct{}{}
					}
				}
				log.Debug().
					Str("key", key).
					Str("service", desired.ServiceName).
					Str("protocol", current.Protocol).
					Str("destination", current.Destination).
					Msg("Service already exists with correct configuration, skipping")
			}
		}
	}

	// Find services to remove (in current but not in desired)
	var keepRedirects map[string]struct{}
	if magicDNSSuffix == "" {
		keepRedirects = httpRedirectServiceNames(desiredServices)
	}
	for key, current := range currentServices {
		if _, conflicted := conflictedNames[normalizeServiceName(current.ServiceName)]; conflicted {
			// Frozen: a newly started container must neither take over nor
			// tear down whatever is currently serving this endpoint. Removal
			// clears the whole service, so stale sibling ports wait as well.
			continue
		}
		if _, exists := desiredMap[key]; !exists {
			if _, wanted := keepRedirects[current.ServiceName]; wanted && current.Redirect != "" {
				// The redirect is still wanted, it just could not be derived
				// this cycle (see withHTTPRedirects); leave it serving.
				continue
			}
			if c.shouldIgnoreService(current.ServiceName) {
				log.Info().
					Str("service", current.ServiceName).
					Str("port", current.Port).
					Msg("Skipping removal for ignored service")
				continue
			}
			toRemove[key] = current
		}
	}

	// Config changes advertise through addService. Removals clear whole services.
	// Neither may be followed by a repair based on the old Serve snapshot.
	// A redirect is written through the LocalAPI and does not advertise, so
	// it must not cancel an advertisement repair for its HTTPS sibling.
	for _, svc := range toAdd {
		if svc.RedirectTo == "" {
			delete(toAdvertise, "svc:"+svc.ServiceName)
		}
	}
	for _, svc := range toRemove {
		delete(toAdvertise, svc.ServiceName)
	}

	log.Info().
		Int("to_add", len(toAdd)).
		Int("to_remove", len(toRemove)).
		Int("to_advertise", len(toAdvertise)).
		Msg("Calculated reconciliation actions")

	// Remove old services first
	for key, svc := range toRemove {
		log.Info().
			Str("service", svc.ServiceName).
			Str("port", svc.Port).
			Msg("Removing service")

		if svc.Redirect != "" {
			// A redirect is removed on its own, so turning the label off does
			// not interrupt the service's HTTPS endpoint. Only a service left
			// without any port is drained and cleared as a whole.
			empty, err := c.removeHTTPRedirect(ctx, svc)
			if err != nil {
				log.Error().Err(err).Str("service", svc.ServiceName).Msg("Failed to remove HTTP redirect")
				continue
			}
			if !empty {
				log.Info().Str("key", key).Str("service", svc.ServiceName).Msg("Successfully removed HTTP redirect")
				continue
			}
		}

		if err := c.removeService(ctx, svc.ServiceName); err != nil {
			log.Error().
				Err(err).
				Str("service", svc.ServiceName).
				Msg("Failed to remove service")
			// Continue with other services
		} else {
			log.Info().
				Str("key", key).
				Str("service", svc.ServiceName).
				Msg("Successfully removed service")
		}
	}

	// Sync Service definitions to the Control Plane (API) before advertising
	// anything new. Tailscale's documented order is: define the Service, then
	// configure and advertise a host for it. Advertising first leaves the node
	// listed in prefs.AdvertiseServices for a Service the control plane does not
	// know yet, and the host then stays at "0 hosts" until the node's Service
	// set changes again for an unrelated reason (issue #72). Failures are
	// non-blocking: local serving must not depend on the API being reachable.
	// Conflicted endpoints are frozen, so nothing may rewrite the tags or
	// description of the (per-name) definition they belong to either.
	if c.apiSyncEnabled {
		syncable := make([]*apptypes.ContainerService, 0, len(desiredMap))
		for _, svc := range desiredServices {
			if _, conflicted := conflictedNames[normalizeServiceName(svc.ServiceName)]; !conflicted {
				syncable = append(syncable, svc)
			}
		}
		if err := c.syncServiceDefinitions(ctx, syncable); err != nil {
			log.Error().Err(err).Msg("Failed to sync service definitions to Tailscale API")
		}
	}

	// Add new services
	successCount := 0
	failCount := 0

	for key, svc := range toAdd {
		if err := c.checkAppCapsSupport(ctx, svc); err != nil {
			failCount++
			log.Error().
				Err(err).
				Str("service", svc.ServiceName).
				Str("container", svc.ContainerName).
				Msg("Failed to add service")
			continue
		}
		if current, ok := pathsToRemove[key]; ok {
			if err := c.removeServicePath(ctx, current); err != nil {
				failCount++
				log.Error().
					Err(err).
					Str("service", current.ServiceName).
					Str("path", current.Path).
					Msg("Failed to remove old service path")
				continue
			}
		}
		log.Info().
			Str("container", svc.ContainerName).
			Str("service", svc.ServiceName).
			Str("service_port", svc.Port).
			Str("service_protocol", svc.ServiceProtocol).
			Str("backend_protocol", svc.Protocol).
			Str("backend_port", svc.TargetPort).
			Msg("Adding service")

		var err error
		if svc.RedirectTo != "" {
			err = c.setHTTPRedirect(ctx, svc, magicDNSSuffix)
		} else {
			err = c.addService(ctx, svc)
		}
		if err != nil {
			failCount++
			log.Error().
				Err(err).
				Str("service", svc.ServiceName).
				Str("container", svc.ContainerName).
				Msg("Failed to add service")
			// Continue with other services
		} else {
			successCount++
			log.Info().
				Str("key", key).
				Str("service", svc.ServiceName).
				Str("container", svc.ContainerName).
				Msg("Successfully added service")
		}
	}

	advertiseFailCount := 0
	advertisedCount := 0
	advertiseNames := make([]string, 0, len(toAdvertise))
	for name := range toAdvertise {
		advertiseNames = append(advertiseNames, name)
	}
	sort.Strings(advertiseNames)
	// Keep these writes serial: Tailscale's CLI edits the shared prefs list.
	for _, name := range advertiseNames {
		log.Info().Str("service", name).Msg("Restoring missing service advertisement")
		if err := c.advertiseService(ctx, name); err != nil {
			advertiseFailCount++
			log.Error().Err(err).Str("service", name).Msg("Failed to restore service advertisement")
		} else {
			advertisedCount++
		}
	}

	log.Info().
		Int("added", successCount).
		Int("failed", failCount).
		Int("removed", len(toRemove)).
		Int("advertised", advertisedCount).
		Int("advertise_failed", advertiseFailCount).
		Msg("Service reconciliation completed")

	if failCount > 0 {
		reconcileErrors = append(reconcileErrors, fmt.Errorf("failed to add %d services", failCount))
	}
	if advertiseFailCount > 0 {
		reconcileErrors = append(reconcileErrors, fmt.Errorf("failed to advertise %d services", advertiseFailCount))
	}

	// Reconcile funnel configuration (independent of serve)
	// Funnel and serve are separate features that can be used together or independently,
	// so a failing service must not keep a stale funnel public.
	if err := c.reconcileFunnels(ctx, desiredServices); err != nil {
		log.Error().Err(err).Msg("Failed to reconcile funnel configurations")
		reconcileErrors = append(reconcileErrors, fmt.Errorf("funnel reconciliation failed: %w", err))
	}
	if len(reconcileErrors) > 0 {
		return errors.Join(reconcileErrors...)
	}

	// Optionally delete tailnet Service definitions no host is registered for.
	// This stays after local serve reconciliation so the desired set, which was
	// synced above, is complete and protected. Failures are non-blocking.
	if c.apiSyncEnabled && c.deleteUnusedServices {
		if err := c.deleteUnusedServiceDefinitions(ctx, desiredServices); err != nil {
			log.Error().Err(err).Msg("Failed to delete unused service definitions")
		}
	}

	if len(conflicts) > 0 {
		return fmt.Errorf("service configuration error: %d service endpoint(s) are claimed by more than one container: %v", len(conflicts), sortedConflictKeys(conflicts))
	}

	return nil
}

// buildDesiredServiceMap indexes the enabled desired services by their
// "svc:<name>:<port>" endpoint key. An endpoint can only be backed by one
// container on this node, so a key declared by several containers is a
// conflict. Conflicted keys are returned separately (key -> claiming container
// names) and are absent from the desired map: picking a winner would let
// whichever container happens to sort last silently take over another
// container's tailnet hostname. Containers sharing a service name on
// different ports are fine.
func buildDesiredServiceMap(desiredServices []*apptypes.ContainerService) (map[string]*apptypes.ContainerService, map[string][]string) {
	desiredMap := make(map[string]*apptypes.ContainerService)
	claimants := make(map[string][]string)
	for _, svc := range desiredServices {
		if !svc.ServiceEnabled {
			continue
		}
		key := desiredServiceKey(svc)
		desiredMap[key] = svc
		claimants[key] = append(claimants[key], svc.ContainerName)
	}

	conflicts := make(map[string][]string)
	for key, names := range claimants {
		if len(names) > 1 {
			conflicts[key] = names
			delete(desiredMap, key)
		}
	}
	return desiredMap, conflicts
}

// desiredServiceKey matches the endpoint keys GetCurrentServices reports.
func desiredServiceKey(svc *apptypes.ContainerService) string {
	return fmt.Sprintf("svc:%s:%s", svc.ServiceName, svc.Port)
}

func sortedConflictKeys(conflicts map[string][]string) []string {
	keys := make([]string, 0, len(conflicts))
	for key := range conflicts {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// serviceDef is the deduplicated, per-service-name view of the desired state
// that gets synced to the Control Plane.
type serviceDef struct {
	Tags               []string
	Ports              []string
	Description        string
	DefaultDescription string // image-derived fallback, see SyncServiceDefinition
	// RequiredPorts must be allowed by an existing definition too: the
	// derived HTTP redirect port, which DockTail adds when it is missing.
	RequiredPorts []string
}

// aggregateServiceDefinitions deduplicates the desired services by name,
// aggregating all ports per service and carrying the tags and description.
// A container can define several services (primary + indexed) and several
// containers can back the same service name, so ports are merged and the first
// non-empty description (and default description) wins.
func aggregateServiceDefinitions(services []*apptypes.ContainerService) map[string]*serviceDef {
	uniqueServices := make(map[string]*serviceDef)

	for _, svc := range services {
		if !svc.ServiceEnabled {
			continue
		}
		def, exists := uniqueServices[svc.ServiceName]
		if !exists {
			def = &serviceDef{Tags: svc.Tags, Description: svc.ServiceDescription, DefaultDescription: svc.DefaultDescription}
			uniqueServices[svc.ServiceName] = def
		} else {
			if def.Description == "" {
				def.Description = svc.ServiceDescription
			}
			if def.DefaultDescription == "" {
				def.DefaultDescription = svc.DefaultDescription
			}
		}
		// Add port if not already present
		found := false
		for _, p := range def.Ports {
			if p == svc.Port {
				found = true
				break
			}
		}
		if !found {
			def.Ports = append(def.Ports, svc.Port)
		}
		if svc.RedirectTo != "" && !slices.Contains(def.RequiredPorts, svc.Port) {
			def.RequiredPorts = append(def.RequiredPorts, svc.Port)
		}
	}

	return uniqueServices
}

// syncServiceDefinitions syncs all desired services to the Tailscale Control Plane
func (c *Client) syncServiceDefinitions(ctx context.Context, services []*apptypes.ContainerService) error {
	uniqueServices := aggregateServiceDefinitions(services)

	log.Info().
		Int("unique_services", len(uniqueServices)).
		Msg("Syncing service definitions to Control Plane")

	var failed []string
	for name, def := range uniqueServices {
		if err := c.syncServiceDefinition(ctx, name, def); err != nil {
			failed = append(failed, name)
			log.Error().
				Err(err).
				Str("service", name).
				Msg("Failed to sync individual service definition")
			// Continue with others
		}
	}

	if len(failed) > 0 {
		return fmt.Errorf("failed to sync %d service(s) to Control Plane: %v", len(failed), failed)
	}

	return nil
}

// SyncServiceDefinition ensures a service definition exists in the Tailscale API
// and matches the label-declared state. It creates the service (with an optional
// description) if it doesn't exist. For an already-existing service it
// reconciles tags and the description (the admin-panel "comment"): labels are
// the source of truth, so manual edits to either are overwritten on the next
// run (issue #63). An empty desired tag set or description means "nothing
// declared" and leaves the existing value alone. defaultDescription (derived
// from the image when no description label exists) is weaker: it is used on
// creation and fills an empty comment or one that names an older version of
// the same image, but never replaces a comment written in the admin panel.
// Ports and addrs are never
// touched on existing services: the definition is tailnet-global and other
// hosts may back the same service, so no single instance knows the full
// desired port set.
//
// The one exception to "ports are never touched" is additive: a port in
// RequiredPorts (the derived HTTP redirect port) that the existing definition
// does not allow is appended, since DockTail itself serves it on this host and
// it would be unreachable otherwise. No port is ever removed.
func (c *Client) SyncServiceDefinition(ctx context.Context, serviceName string, tags []string, ports []string, description, defaultDescription string) error {
	return c.syncServiceDefinition(ctx, serviceName, &serviceDef{Tags: tags, Ports: ports, Description: description, DefaultDescription: defaultDescription})
}

func (c *Client) syncServiceDefinition(ctx context.Context, serviceName string, def *serviceDef) error {
	tags, ports, description, defaultDescription := def.Tags, def.Ports, def.Description, def.DefaultDescription
	if !strings.HasPrefix(serviceName, "svc:") {
		serviceName = "svc:" + serviceName
	}

	// Check if service already exists
	existing, err := c.getService(ctx, serviceName)
	if err != nil {
		return fmt.Errorf("failed to get service details: %w", err)
	}

	if existing != nil {
		if description == "" && defaultDescription != "" && isReplaceableComment(existing.Comment, defaultDescription) {
			description = defaultDescription
		}
		tagsDrifted := len(tags) > 0 && !sameStringSet(existing.Tags, tags)
		descriptionDrifted := description != "" && existing.Comment != description
		var missingPorts []string
		for _, p := range def.RequiredPorts {
			if !definitionAllowsPort(existing.Ports, p) {
				missingPorts = append(missingPorts, "tcp:"+p)
			}
		}

		if !tagsDrifted && !descriptionDrifted && len(missingPorts) == 0 {
			log.Debug().
				Str("service", serviceName).
				Strs("existing_tags", existing.Tags).
				Strs("existing_ports", existing.Ports).
				Msg("Service definition already up to date in Control Plane")
			return nil
		}

		desiredTags := existing.Tags
		if tagsDrifted {
			desiredTags = tags
			log.Info().
				Str("service", serviceName).
				Strs("old_tags", existing.Tags).
				Strs("new_tags", tags).
				Msg("Updating service tags in Control Plane")
		}

		comment := existing.Comment
		if descriptionDrifted {
			comment = description
			log.Info().
				Str("service", serviceName).
				Str("description", description).
				Msg("Updating service description in Control Plane")
		}

		desiredPorts := existing.Ports
		if len(missingPorts) > 0 {
			desiredPorts = append(append([]string(nil), existing.Ports...), missingPorts...)
			log.Info().
				Str("service", serviceName).
				Strs("added_ports", missingPorts).
				Msg("Adding the HTTP redirect port to the Service definition")
		}

		payload := map[string]interface{}{
			"name":    serviceName,
			"addrs":   existing.Addrs,
			"tags":    desiredTags,
			"ports":   desiredPorts,
			"comment": comment,
		}
		return c.putService(ctx, serviceName, payload)
	}

	// Service doesn't exist, create it
	if description == "" {
		description = defaultDescription
	}
	log.Info().
		Str("service", serviceName).
		Strs("tags", tags).
		Str("description", description).
		Msg("Creating new service definition in Control Plane")

	// Tailscale API requires "ports" to be present.
	if len(ports) == 0 {
		ports = []string{"443"}
	}

	// Tailscale API requires "tcp:" prefix for ports
	portStrs := make([]string, len(ports))
	for i, p := range ports {
		portStrs[i] = fmt.Sprintf("tcp:%s", p)
	}

	payload := map[string]interface{}{
		"name":  serviceName,
		"tags":  tags,
		"ports": portStrs,
	}
	if description != "" {
		payload["comment"] = description
	}

	if err := c.putService(ctx, serviceName, payload); err != nil {
		return err
	}

	log.Info().
		Str("service", serviceName).
		Strs("tags", tags).
		Msg("Successfully created service definition in Control Plane")

	return nil
}

// sameStringSet reports whether a and b contain the same unique elements,
// ignoring order and duplicates. Duplicates must not count as difference: the
// Control Plane stores tags as a set, so treating a duplicated desired list
// as drift would trigger a re-PUT on every reconcile cycle.
func sameStringSet(a, b []string) bool {
	setA := make(map[string]struct{}, len(a))
	for _, s := range a {
		setA[s] = struct{}{}
	}
	distinctB := 0
	seenB := make(map[string]struct{}, len(b))
	for _, s := range b {
		if _, ok := setA[s]; !ok {
			return false
		}
		if _, dup := seenB[s]; !dup {
			seenB[s] = struct{}{}
			distinctB++
		}
	}
	return len(setA) == distinctB
}

// putService PUTs a service definition payload to the Control Plane API.
func (c *Client) putService(ctx context.Context, serviceName string, payload map[string]interface{}) error {
	apiURL := fmt.Sprintf("%s/api/v2/tailnet/%s/services/%s", c.baseURL, url.PathEscape(c.tailnet), url.PathEscape(serviceName))

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal request body: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "PUT", apiURL, bytes.NewBuffer(body))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")

	log.Debug().
		Str("method", "PUT").
		Str("url", apiURL).
		RawJSON("payload", body).
		Msg("Sending Control Plane request")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		log.Error().
			Int("status", resp.StatusCode).
			Str("body", string(respBody)).
			Msg("Control Plane request failed")
		return fmt.Errorf("API returned error status %d: %s", resp.StatusCode, string(respBody))
	}

	return nil
}

type apiService struct {
	Name    string   `json:"name"`
	Addrs   []string `json:"addrs"`
	Tags    []string `json:"tags"`
	Ports   []string `json:"ports"`
	Comment string   `json:"comment"`
}

// getService fetches the existing service definition from the Tailscale API
// Returns nil if service does not exist (404)
func (c *Client) getService(ctx context.Context, serviceName string) (*apiService, error) {
	apiURL := fmt.Sprintf("%s/api/v2/tailnet/%s/services/%s", c.baseURL, url.PathEscape(c.tailnet), url.PathEscape(serviceName))

	req, err := http.NewRequestWithContext(ctx, "GET", apiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create GET request: %w", err)
	}

	log.Debug().
		Str("method", "GET").
		Str("url", apiURL).
		Msg("Fetching existing service definition")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("GET API returned error status %d: %s", resp.StatusCode, string(body))
	}

	var svc apiService
	if err := json.NewDecoder(resp.Body).Decode(&svc); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return &svc, nil
}

// listServices returns every Service definition configured in the tailnet.
func (c *Client) listServices(ctx context.Context) ([]apiService, error) {
	apiURL := fmt.Sprintf("%s/api/v2/tailnet/%s/services", c.baseURL, url.PathEscape(c.tailnet))

	req, err := http.NewRequestWithContext(ctx, "GET", apiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create GET request: %w", err)
	}

	log.Debug().
		Str("method", "GET").
		Str("url", apiURL).
		Msg("Listing service definitions")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("list services API returned error status %d: %s", resp.StatusCode, string(body))
	}

	var result struct {
		VIPServices []apiService `json:"vipServices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return result.VIPServices, nil
}

// serviceHost describes a device that is advertising a Service, as returned by
// the "list devices hosting a Service" API.
type serviceHost struct {
	NodeID        string `json:"nodeId"`
	ApprovalLevel string `json:"approvalLevel"`
	Configured    string `json:"configured"`
}

// listServiceHosts returns the devices currently advertising the given Service.
// An empty slice means no host is advertising it, i.e. the Service is unused.
// A non-2xx response is returned as an *APIStatusError so callers can tell
// "no such Service definition" (404) and credential/quota problems (401/403/429)
// apart from a transport failure.
func (c *Client) listServiceHosts(ctx context.Context, serviceName string) ([]serviceHost, error) {
	apiURL := fmt.Sprintf("%s/api/v2/tailnet/%s/services/%s/devices", c.baseURL, url.PathEscape(c.tailnet), url.PathEscape(serviceName))

	req, err := http.NewRequestWithContext(ctx, "GET", apiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create GET request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, &APIStatusError{Op: "list service hosts", StatusCode: resp.StatusCode, Body: string(body)}
	}

	var result struct {
		Hosts []serviceHost `json:"hosts"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return result.Hosts, nil
}

// deleteService removes a Service definition from the tailnet Control Plane.
// A 404 is treated as success since the goal (the Service no longer exists) is met.
func (c *Client) deleteService(ctx context.Context, serviceName string) error {
	apiURL := fmt.Sprintf("%s/api/v2/tailnet/%s/services/%s", c.baseURL, url.PathEscape(c.tailnet), url.PathEscape(serviceName))

	req, err := http.NewRequestWithContext(ctx, "DELETE", apiURL, nil)
	if err != nil {
		return fmt.Errorf("failed to create DELETE request: %w", err)
	}

	log.Debug().
		Str("method", "DELETE").
		Str("url", apiURL).
		Msg("Deleting service definition")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("DELETE request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("delete service API returned error status %d: %s", resp.StatusCode, string(body))
	}

	return nil
}

// deleteUnusedServiceDefinitions removes tailnet Service definitions that DockTail
// no longer advertises and that no other host is advertising either.
//
// It is deliberately conservative so it is safe to run from multiple DockTail
// instances against the same tailnet:
//   - Services DockTail currently wants (the desired set) are never touched. This
//     also protects a Service created earlier in this same reconcile cycle before
//     its advertising host has propagated to the Control Plane.
//   - Services listed in IGNORE_SERVICE_NAMES are never touched.
//   - A Service is deleted only when the Control Plane reports zero hosts for it.
//     Note that this endpoint is a configuration/approval registry rather than a
//     liveness signal: a host stays listed while it is merely configured to host
//     the Service, and keeps being listed for a while after it stops advertising
//     it. That makes the check conservative in the safe direction — it can delay
//     a deletion, never cause a premature one — but it is not a check for "some
//     host is currently advertising this".
//   - Any API error while listing services or hosts aborts deletion for that Service;
//     DockTail never deletes under uncertainty.
func (c *Client) deleteUnusedServiceDefinitions(ctx context.Context, desiredServices []*apptypes.ContainerService) error {
	desired := make(map[string]struct{})
	for _, svc := range desiredServices {
		if !svc.ServiceEnabled {
			continue
		}
		desired[normalizeServiceName(svc.ServiceName)] = struct{}{}
	}

	services, err := c.listServices(ctx)
	if err != nil {
		return fmt.Errorf("failed to list services: %w", err)
	}

	log.Info().
		Int("service_count", len(services)).
		Msg("Checking tailnet for unused service definitions")

	deleted := 0
	var lastErr error

	for _, svc := range services {
		name := svc.Name
		if !isManagedService(name) {
			continue
		}
		if _, ok := desired[normalizeServiceName(name)]; ok {
			// DockTail advertises this service; keep it.
			continue
		}
		if c.shouldIgnoreService(name) {
			log.Debug().
				Str("service", name).
				Msg("Skipping unused-service cleanup for ignored service")
			continue
		}

		hosts, err := c.listServiceHosts(ctx, name)
		if err != nil {
			log.Warn().
				Err(err).
				Str("service", name).
				Msg("Failed to check service hosts, skipping deletion")
			lastErr = err
			continue
		}
		if len(hosts) > 0 {
			log.Debug().
				Str("service", name).
				Int("host_count", len(hosts)).
				Msg("Service still has hosts registered, keeping")
			continue
		}

		log.Info().
			Str("service", name).
			Msg("Deleting unused service definition (no registered hosts)")

		if err := c.deleteService(ctx, name); err != nil {
			log.Error().
				Err(err).
				Str("service", name).
				Msg("Failed to delete unused service definition")
			lastErr = err
			continue
		}
		deleted++
	}

	if deleted > 0 {
		log.Info().
			Int("deleted", deleted).
			Msg("Deleted unused service definitions")
	}

	return lastErr
}

// CleanupAllServices removes all services and funnels managed by DockTail
// This is called on shutdown to ensure no orphaned services remain advertised
func (c *Client) CleanupAllServices(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	log.Info().Msg("Starting cleanup: removing all managed Tailscale services and funnels")

	var totalErrors []error
	funnelsCleaned := 0

	// Cleanup funnels first (independent of services). This goes by what DockTail
	// set up, so it works even when the funnel status cannot be read.
	managedFunnels := make([]string, 0, len(c.managedFunnels))
	for key := range c.managedFunnels {
		managedFunnels = append(managedFunnels, key)
	}
	if err := c.removeFunnels(ctx, managedFunnels); err != nil {
		log.Error().
			Err(err).
			Strs("public_endpoints", managedFunnels).
			Msg("Failed to clean up funnels: they may still be PUBLIC, check 'tailscale funnel status'")
		totalErrors = append(totalErrors, err)
	} else {
		funnelsCleaned = len(managedFunnels)
	}

	// Cleanup services
	if err := ctx.Err(); err != nil {
		return err
	}
	currentServices, err := c.GetCurrentServices(ctx)
	if err != nil {
		log.Error().Err(err).Msg("Failed to get current services for cleanup")
		return err
	}

	if len(currentServices) == 0 {
		log.Info().Msg("No services to clean up")
		if len(totalErrors) > 0 {
			return fmt.Errorf("cleanup completed with %d funnel errors", len(totalErrors))
		}
		return nil
	}

	log.Info().
		Int("service_count", len(currentServices)).
		Msg("Found services to clean up")

	// Remove each service name once (drain + clear), even with several ports.
	// Keep writes serial: each CLI call edits shared prefs and Serve config.
	successCount := 0
	failCount := 0
	cleanedNames := make(map[string]struct{})

	for _, svc := range currentServices {
		if err := ctx.Err(); err != nil {
			log.Warn().Err(err).Msg("Stopping cleanup: context expired")
			return err
		}
		if _, seen := cleanedNames[svc.ServiceName]; seen {
			continue
		}
		cleanedNames[svc.ServiceName] = struct{}{}
		if c.shouldIgnoreService(svc.ServiceName) {
			log.Info().
				Str("service", svc.ServiceName).
				Str("port", svc.Port).
				Msg("Skipping cleanup for ignored service")
			continue
		}

		log.Info().
			Str("service", svc.ServiceName).
			Str("port", svc.Port).
			Str("protocol", svc.Protocol).
			Msg("Cleaning up service")

		if err := c.removeService(ctx, svc.ServiceName); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			failCount++
			log.Error().
				Err(err).
				Str("service", svc.ServiceName).
				Msg("Failed to clean up service")
			totalErrors = append(totalErrors, err)
		} else {
			successCount++
		}
	}

	log.Info().
		Int("services_cleaned", successCount).
		Int("services_failed", failCount).
		Int("funnels_cleaned", funnelsCleaned).
		Int("total_errors", len(totalErrors)).
		Msg("Cleanup completed")

	if len(totalErrors) > 0 {
		return fmt.Errorf("cleanup completed with %d errors", len(totalErrors))
	}

	return nil
}

// isReplaceableComment reports whether an image-derived default description
// may overwrite an existing admin-panel comment: only when the comment is
// empty or is the same image at another version (e.g. "nginx:1.27" when the
// default is now "nginx:1.31"), so an image upgrade refreshes the default it
// set earlier while any hand-written comment is kept.
func isReplaceableComment(comment, defaultDescription string) bool {
	return comment == "" || imageName(comment) == imageName(defaultDescription)
}

// imageName strips the tag (":version") from an image reference or OCI
// "title:version", leaving a registry port ("host:5000/app") intact.
func imageName(ref string) string {
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		return ref[:i]
	}
	return ref
}

// definitionAllowsPort reports whether a Service definition's port list
// ("tcp:443", "tcp:8000-8100", "tcp:*") allows TCP port port.
func definitionAllowsPort(ports []string, port string) bool {
	n, err := strconv.Atoi(port)
	if err != nil {
		return slices.Contains(ports, "tcp:"+port)
	}
	for _, entry := range ports {
		spec, ok := strings.CutPrefix(entry, "tcp:")
		if !ok {
			continue
		}
		if spec == "*" {
			return true
		}
		lo, hi, isRange := strings.Cut(spec, "-")
		if !isRange {
			hi = lo
		}
		a, errA := strconv.Atoi(lo)
		b, errB := strconv.Atoi(hi)
		if errA == nil && errB == nil && a <= n && n <= b {
			return true
		}
	}
	return false
}
