package reconciler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/docker/docker/api/types/events"
	"github.com/rs/zerolog/log"

	"github.com/marvinvr/docktail/cloudflare"
	"github.com/marvinvr/docktail/docker"
	"github.com/marvinvr/docktail/tailscale"
	apptypes "github.com/marvinvr/docktail/types"
)

const (
	// eventDebounce is how long the loop waits after a container event for
	// more to arrive before it reconciles, so `docker compose up` of a stack
	// (a stop, die and start per container) costs one reconcile, not dozens.
	eventDebounce = 2 * time.Second
	// eventMaxDelay caps the wait under a steady stream of events.
	eventMaxDelay = 10 * time.Second
)

// ErrListContainers marks a reconcile that failed before it could read the
// containers from Docker — Docker is unreachable, as opposed to a failure while
// applying one service.
var ErrListContainers = errors.New("failed to get enabled containers")

// Observer receives reconciler outputs for an optional side-channel consumer —
// the cloud module (see ../cloud). The reconciler calls these inline, so an
// implementation must return quickly (hand off to its own goroutines/queues).
// The reconciler itself never imports the cloud package; this keeps the AGPL
// agent free of any dependency on the cloud's wiring.
type Observer interface {
	// OnReconcile is called after each successful reconcile with the freshly
	// computed services (the same value the reconciler just applied).
	OnReconcile(ctx context.Context, services []*apptypes.ContainerService)
	// OnEvent is called for every docker container event the reconciler observes
	// (the widened set: start/stop/die/restart/oom/health_status).
	OnEvent(ctx context.Context, event events.Message)
}

// Reconciler manages the reconciliation loop
type Reconciler struct {
	dockerClient *docker.Client
	interval     time.Duration
	observer     Observer        // optional; nil unless the cloud module is enabled
	onResult     func(err error) // optional; told the outcome of every reconcile

	// debounce and maxDelay coalesce event-triggered reconciles; tests
	// shorten them.
	debounce, maxDelay time.Duration

	// listContainers and reconcileTailscale are the Docker listing and the
	// Tailscale step. They default to the real clients; tests replace them.
	listContainers     func(ctx context.Context) ([]*apptypes.ContainerService, error)
	reconcileTailscale func(ctx context.Context, services []*apptypes.ContainerService) error
	tailscaleEnabled   bool

	// cloudflare is nil unless CLOUDFLARE_API_TOKEN is set; cloudflareRoutes
	// lists the desired routes from Docker.
	cloudflare       cloudflare.Provider
	cloudflareRoutes func(ctx context.Context) ([]cloudflare.Route, error)
}

// SetCloudflare attaches the Cloudflare provider and the function that lists
// its desired routes. Safe to call once before Run.
func (r *Reconciler) SetCloudflare(p cloudflare.Provider, routes func(context.Context) ([]cloudflare.Route, error)) {
	r.cloudflare = p
	r.cloudflareRoutes = routes
}

// SetTailscaleEnabled turns the Tailscale step on or off (on by default).
// Safe to call once before Run.
func (r *Reconciler) SetTailscaleEnabled(enabled bool) {
	r.tailscaleEnabled = enabled
}

// SetResultHook installs a function told the outcome of every reconcile cycle
// (nil on success) — the local health status. Safe to call once before Run.
func (r *Reconciler) SetResultHook(fn func(err error)) {
	r.onResult = fn
}

// SetObserver attaches an optional observer (the cloud collector). Pass nil to
// detach. Safe to call once before Run.
func (r *Reconciler) SetObserver(o Observer) {
	r.observer = o
}

// triggersReconcile reports whether a docker event action should drive a
// tailscale reconcile. The cloud module observes the wider event set, but only
// these actions change desired service state — health_status/oom must not cause
// reconcile storms.
func triggersReconcile(a events.Action) bool {
	switch a {
	case events.ActionStart, events.ActionStop, events.ActionDie, events.ActionRestart:
		return true
	default:
		return false
	}
}

// NewReconciler creates a new reconciler. Tailscale is enabled; Cloudflare
// is off until SetCloudflare.
func NewReconciler(dockerClient *docker.Client, tailscaleClient *tailscale.Client, interval time.Duration) *Reconciler {
	r := &Reconciler{
		dockerClient:     dockerClient,
		interval:         interval,
		tailscaleEnabled: true,
		debounce:         eventDebounce,
		maxDelay:         eventMaxDelay,
	}
	if dockerClient != nil {
		r.listContainers = dockerClient.GetEnabledContainers
	}
	if tailscaleClient != nil {
		r.reconcileTailscale = tailscaleClient.ReconcileServices
	}
	return r
}

// Run starts the reconciliation loop
func (r *Reconciler) Run(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Initial reconciliation
	if err := r.Reconcile(ctx); err != nil {
		log.Error().Err(err).Msg("Initial reconciliation failed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Start event watcher
	eventsChan, errChan := r.dockerClient.WatchEvents(ctx)

	// Start periodic reconciliation ticker
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	// Event-triggered reconciles are coalesced: the first event arms a timer,
	// every further event pushes it back by the debounce, up to maxDelay after
	// the first. pending is nil while nothing is waiting.
	var pending *time.Timer
	var pendingC <-chan time.Time
	var firstEvent time.Time
	defer func() {
		if pending != nil {
			pending.Stop()
		}
	}()
	clearPending := func() {
		if pending != nil {
			pending.Stop()
		}
		pending, pendingC = nil, nil
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()

		case err := <-errChan:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				log.Error().Err(err).Msg("Docker event stream error")
				// A shutdown must interrupt backoff and never reopen the stream.
				timer := time.NewTimer(5 * time.Second)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				eventsChan, errChan = r.dockerClient.WatchEvents(ctx)
			}

		case event := <-eventsChan:
			log.Debug().
				Str("action", string(event.Action)).
				Str("container", event.Actor.ID[:12]).
				Msg("Docker event received")

			// Forward every observed event to the cloud module (if attached).
			if r.observer != nil {
				r.observer.OnEvent(ctx, event)
			}

			// Trigger reconciliation only on events that change desired state.
			if triggersReconcile(event.Action) {
				now := time.Now()
				if pending == nil {
					firstEvent = now
				} else {
					pending.Stop()
				}
				wait := r.debounce
				if latest := firstEvent.Add(r.maxDelay); now.Add(wait).After(latest) {
					wait = max(latest.Sub(now), 0)
				}
				pending = time.NewTimer(wait)
				pendingC = pending.C
			}

		case <-pendingC:
			clearPending()
			if err := r.Reconcile(ctx); err != nil {
				log.Error().Err(err).Msg("Event-triggered reconciliation failed")
			}

		case <-ticker.C:
			// A periodic reconcile also covers any events waiting for theirs.
			clearPending()
			log.Debug().Msg("Running periodic reconciliation")
			if err := r.Reconcile(ctx); err != nil {
				log.Error().Err(err).Msg("Periodic reconciliation failed")
			}
		}
	}
}

// Reconcile performs a single reconciliation cycle and reports its outcome to
// the result hook, if one is set.
func (r *Reconciler) Reconcile(ctx context.Context) error {
	err := r.reconcile(ctx)
	if r.onResult != nil {
		r.onResult(err)
	}
	return err
}

// reconcile lists the containers, then runs the Tailscale step (when enabled)
// and the Cloudflare step (when set) independently: one provider's failure
// never keeps the other from running, and their errors are joined. Only a
// failure to read the containers from Docker is ErrListContainers.
func (r *Reconciler) reconcile(ctx context.Context) error {
	log.Info().Msg("Starting reconciliation")

	// Get all enabled containers from Docker
	containers, err := r.listContainers(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrListContainers, err)
	}

	log.Info().
		Int("count", len(containers)).
		Msg("Found enabled containers")

	for _, container := range containers {
		event := log.Debug().
			Str("container", container.ContainerName).
			Bool("service_enabled", container.ServiceEnabled).
			Bool("funnel_enabled", container.FunnelEnabled).
			Str("ip", container.IPAddress)

		if container.ServiceEnabled {
			event = event.
				Str("service", container.ServiceName).
				Str("port", container.Port).
				Str("target", container.TargetPort).
				Str("protocol", container.Protocol)
		}

		if container.FunnelEnabled {
			event = event.
				Str("funnel_public_port", container.FunnelFunnelPort).
				Str("funnel_target_port", container.FunnelTargetPort).
				Str("funnel_protocol", container.FunnelProtocol)
		}

		event.Msg("Container configuration")
	}

	var errs []error
	tailscaleOK := true
	if r.tailscaleEnabled {
		// Reconcile services using CLI commands
		// This will compare current state with desired state and make incremental changes
		// When containers stop, their services are gracefully drained (existing connections complete)
		// then cleared (configuration removed) for security
		if err := r.reconcileTailscale(ctx, containers); err != nil {
			tailscaleOK = false
			errs = append(errs, fmt.Errorf("failed to reconcile services: %w", err))
		}
	}

	if r.cloudflare != nil {
		if err := r.reconcileCloudflare(ctx); err != nil {
			errs = append(errs, err)
		}
	}

	// Hand the freshly computed services to the cloud module (if attached). The
	// cloud also runs its own periodic Docker discovery so stopped containers can
	// stay visible without becoming Tailscale serve targets.
	if tailscaleOK && r.observer != nil {
		r.observer.OnReconcile(ctx, containers)
	}

	if err := joinErrors(errs); err != nil {
		return err
	}
	log.Info().Msg("Reconciliation completed successfully")
	return nil
}

// reconcileCloudflare lists the desired routes and hands them to the
// provider. A failed listing skips the provider for this cycle: it must never
// look like an empty route list, which would remove every route.
func (r *Reconciler) reconcileCloudflare(ctx context.Context) error {
	routes, err := r.cloudflareRoutes(ctx)
	if err != nil {
		return fmt.Errorf("%w: cloudflare routes: %w", ErrListContainers, err)
	}
	log.Debug().Int("routes", len(routes)).Msg("Reconciling Cloudflare routes")
	// The provider prefixes its own errors with "cloudflare:".
	return r.cloudflare.Reconcile(ctx, routes)
}

// joinedErrors is errors.Join on one line: the error ends up in log lines and
// in the health file's one-line summary.
type joinedErrors []error

func (e joinedErrors) Error() string {
	parts := make([]string, len(e))
	for i, err := range e {
		parts[i] = err.Error()
	}
	return strings.Join(parts, "; ")
}

func (e joinedErrors) Unwrap() []error { return e }

func joinErrors(errs []error) error {
	switch len(errs) {
	case 0:
		return nil
	case 1:
		return errs[0]
	default:
		return joinedErrors(errs)
	}
}
