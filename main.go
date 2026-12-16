package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/marvinvr/docktail/cloud"
	"github.com/marvinvr/docktail/docker"
	"github.com/marvinvr/docktail/health"
	"github.com/marvinvr/docktail/reconciler"
	"github.com/marvinvr/docktail/tailscale"
	"github.com/marvinvr/docktail/version"
)

// socketStartupWait bounds how long startup waits for a tailscaled that is not
// listening yet. DockTail carries on afterwards: the reconcile loop retries and
// the socket watchdog only arms once the socket has been reachable.
const socketStartupWait = 15 * time.Second

func main() {
	if len(os.Args) > 1 {
		os.Exit(runCommand(os.Args[1:]))
	}

	// Setup logging
	setupLogging()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	runAgent(ctx)
}

// runAgent shares one cancellation context across startup and the running agent.
func runAgent(ctx context.Context) {
	log.Info().Str("version", version.Version).Msg("Starting DockTail")

	// Get configuration from environment
	reconcileInterval := getEnvDuration("RECONCILE_INTERVAL", 60*time.Second)
	tailscaleSocket := getEnv("TAILSCALE_SOCKET", "/var/run/tailscale/tailscaled.sock")

	// Control Plane Configuration
	tailscaleAPIKey := getSecretEnv("TAILSCALE_API_KEY", "")
	tailscaleOAuthClientID := getSecretEnv("TAILSCALE_OAUTH_CLIENT_ID", "")
	tailscaleOAuthClientSecret := getSecretEnv("TAILSCALE_OAUTH_CLIENT_SECRET", "")
	tailscaleTailnet := getEnv("TAILSCALE_TAILNET", "-")
	defaultTagsStr := getEnv("DEFAULT_SERVICE_TAGS", "tag:container")
	ignoreServiceNamesStr := getEnv("IGNORE_SERVICE_NAMES", "")
	deleteUnusedServices := getEnvBool("DELETE_UNUSED_SERVICES", false)
	skipShutdownCleanup := getEnvBool("SKIP_SHUTDOWN_CLEANUP", false)
	exitOnSocketLoss := getEnvBool("EXIT_ON_SOCKET_LOSS", true)
	socketLossGracePeriod := getEnvDuration("SOCKET_LOSS_GRACE_PERIOD", 90*time.Second)
	updateCheck := getEnvBool("UPDATE_CHECK", true)
	// TAILSCALE_ENABLED=false runs DockTail for Cloudflare alone: no socket
	// wait, watchdog, socket health check, Tailscale reconcile or cleanup.
	tailscaleEnabled := getEnvBool("TAILSCALE_ENABLED", true)
	healthFile := health.Path()
	// A restarted container keeps /tmp: drop the previous run's status so it
	// cannot vouch for this one before the tracker writes a fresh file.
	_ = os.Remove(healthFile)

	// Parse default tags, dropping duplicates: the Control Plane stores tags
	// as a set, so a duplicated default would register as permanent drift and
	// trigger a re-PUT on every reconcile cycle.
	var defaultTags []string
	seenDefaultTags := make(map[string]struct{})
	for _, tag := range strings.Split(defaultTagsStr, ",") {
		trimmed := strings.TrimSpace(tag)
		if trimmed == "" {
			continue
		}
		if _, dup := seenDefaultTags[trimmed]; dup {
			continue
		}
		seenDefaultTags[trimmed] = struct{}{}
		defaultTags = append(defaultTags, trimmed)
	}

	// Parse ignored service names
	var ignoreServiceNames []string
	for _, name := range strings.Split(ignoreServiceNamesStr, ",") {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			ignoreServiceNames = append(ignoreServiceNames, trimmed)
		}
	}

	// Determine API sync method for logging
	apiSyncMethod := "disabled"
	if tailscaleOAuthClientID != "" && tailscaleOAuthClientSecret != "" {
		apiSyncMethod = "oauth"
	} else if tailscaleAPIKey != "" {
		apiSyncMethod = "api_key"
	}

	if tailscaleEnabled {
		logCredentialWarnings(tailscaleAPIKey, tailscaleOAuthClientID, tailscaleOAuthClientSecret)

		// The unused-service cleanup relies on the Control Plane API to inspect and
		// delete service definitions. Without credentials it can never run, so warn
		// loudly rather than silently ignoring the opt-in.
		if deleteUnusedServices && apiSyncMethod == "disabled" {
			log.Warn().
				Msg("DELETE_UNUSED_SERVICES is enabled but no Tailscale API credentials are configured; unused-service cleanup will be skipped")
		}
	}

	log.Info().
		Dur("reconcile_interval", reconcileInterval).
		Str("tailscale_socket", tailscaleSocket).
		Str("api_sync_method", apiSyncMethod).
		Str("tailnet", tailscaleTailnet).
		Strs("default_tags", defaultTags).
		Strs("ignore_service_names", ignoreServiceNames).
		Bool("delete_unused_services", deleteUnusedServices).
		Bool("skip_shutdown_cleanup", skipShutdownCleanup).
		Bool("exit_on_socket_loss", exitOnSocketLoss).
		Dur("socket_loss_grace_period", socketLossGracePeriod).
		Bool("update_check", updateCheck).
		Bool("tailscale_enabled", tailscaleEnabled).
		Str("health_file", healthFile).
		Msg("Configuration loaded")

	// Create Docker client
	dockerClient, err := docker.NewClient(defaultTags)
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to create Docker client")
	}
	defer func() { _ = dockerClient.Close() }()

	log.Info().Msg("Docker client initialized")

	// Optional: Cloudflare Tunnel. Off (nil, no Cloudflare code or API call)
	// unless CLOUDFLARE_API_TOKEN is set.
	cloudflareProvider, cloudflareOff := setupCloudflare(ctx, dockerClient, runtime.GOARCH)
	dockerClient.SetCloudflareEnabled(cloudflareProvider != nil)
	dockerClient.SetCloudflareOffReason(cloudflareOff)
	if !tailscaleEnabled && cloudflareProvider == nil {
		log.Warn().Str("cloudflare", cloudflareOff).Msg("TAILSCALE_ENABLED=false and the Cloudflare provider is off: DockTail publishes nothing")
	}

	// Create Tailscale client; nil when Tailscale is disabled.
	var tailscaleClient *tailscale.Client
	if tailscaleEnabled {
		tailscaleClient = tailscale.NewClient(tailscale.ClientConfig{
			SocketPath:           tailscaleSocket,
			Tailnet:              tailscaleTailnet,
			APIKey:               tailscaleAPIKey,
			OAuthClientID:        tailscaleOAuthClientID,
			OAuthClientSecret:    tailscaleOAuthClientSecret,
			IgnoreServiceNames:   ignoreServiceNames,
			DeleteUnusedServices: deleteUnusedServices,
		})
	}

	// Stop background workers before closing Docker, including an interrupted
	// startup that never reaches reconciliation or service cleanup.
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
	}()

	// Wire observers before starting Cloud: configuration can arrive while the
	// socket wait is still in progress, before the first reconcile.
	rec := reconciler.NewReconciler(dockerClient, tailscaleClient, reconcileInterval)
	rec.SetTailscaleEnabled(tailscaleEnabled)
	if cloudflareProvider != nil {
		rec.SetCloudflare(cloudflareProvider, dockerClient.GetCloudflareRoutes)
	}

	// Local health status: a small JSON file `docktail health` (the image's
	// HEALTHCHECK) reads back. Nothing listens on a port.
	healthTracker := health.NewTracker(healthFile, version.Version, reconcileInterval, log.Logger)
	if tailscaleEnabled {
		healthTracker.SetTailscaleProbe(tailscaleClient.ProbeSocket)
	}
	if cloudflareProvider != nil {
		healthTracker.SetCloudflareSource(cloudflareHealth(cloudflareProvider))
	}
	rec.SetResultHook(func(err error) {
		healthTracker.ReconcileDone(err, errors.Is(err, reconciler.ErrListContainers))
	})

	// Optional: DockTail Cloud reporting module. Completely inert unless
	// DOCKTAIL_CLOUD_KEY is set — DockTail runs exactly as before without it.
	if cloud.Enabled() {
		cloudCfg := cloud.LoadConfig()
		var collector *cloud.Collector
		var cerr error
		if tailscaleEnabled {
			collector, cerr = cloud.NewCollector(ctx, cloudCfg, dockerClient, tailscaleClient, log.Logger)
		} else {
			// An untyped nil: a nil *tailscale.Client would be a non-nil source.
			collector, cerr = cloud.NewCollector(ctx, cloudCfg, dockerClient, nil, log.Logger)
		}
		if cerr != nil {
			log.Error().Err(cerr).Msg("DockTail Cloud enabled but failed to initialize; continuing without it")
			failedAt, reason := time.Now(), cerr.Error()
			healthTracker.SetCloudSource(func() *health.Cloud {
				return &health.Cloud{State: health.CloudFailed, Since: failedAt, Reason: reason}
			})
		} else {
			healthTracker.SetCloudSource(func() *health.Cloud {
				s := collector.LinkStatus()
				return &health.Cloud{State: s.State, Since: s.Since, Reason: s.Reason}
			})
			if cloudflareProvider != nil {
				collector.SetCloudflare(cloudflareProvider)
			}
			rec.SetObserver(collector)
			workers.Go(func() { collector.Run(ctx) })
			log.Info().
				Str("endpoint", cloudCfg.URL).
				Str("fingerprint", collector.Fingerprint()).
				Msg("DockTail Cloud reporting enabled")
		}
	} else {
		// Logged once at startup only, never per reconcile.
		log.Info().Msg("DockTail Cloud not connected (optional): multi-host monitoring at https://docktail.org/cloud/")
	}

	// Publish startup health only after its Cloud source and Tailscale probe
	// are installed. Run removes the file on cancellation; wait for it on exit.
	workers.Go(func() { healthTracker.Run(ctx) })

	if tailscaleEnabled {
		// tailscaled may still be starting (a sidecar behind a plain depends_on, a
		// host that is booting). Cloud reports independently during this bounded
		// wait. No services have been advertised yet, so cancellation skips cleanup.
		waitErr := tailscaleClient.WaitForSocket(ctx, socketStartupWait, 250*time.Millisecond)
		if ctx.Err() != nil {
			log.Info().Msg("Received shutdown signal while waiting for the Tailscale socket, exiting")
			return
		}
		if waitErr != nil {
			log.Warn().Err(waitErr).
				Str("socket", tailscaleSocket).
				Dur("waited", socketStartupWait).
				Msg("Tailscale socket is still unreachable; starting anyway and retrying on every reconcile")
		}

		// Detect CLI/daemon version mismatch (common with host-mode Tailscale).
		tailscaleClient.DetectVersionMismatch(ctx)
		tailscaleClient.WarnIfSocketMissing()
		if ctx.Err() != nil {
			return
		}
		log.Info().Msg("Tailscale client initialized")

		// Watch for a tailscaled socket that stops being reachable and never comes
		// back. This is not a transient error to retry: when the host's tailscaled
		// restarts, systemd replaces /run/tailscale with a new directory, and a
		// container that bind-mounts it stays pinned to the old, deleted one. The
		// socket can then never reappear in this mount namespace, so DockTail would
		// otherwise sit there logging errors forever while every service it manages
		// goes stale (issue #72). Only a container restart re-resolves the mount.
		watchdog := tailscaleClient.NewSocketWatchdog(
			tailscale.SocketWatchdogConfig{
				Enabled:  exitOnSocketLoss,
				Grace:    socketLossGracePeriod,
				Interval: 5 * time.Second,
			},
			func(err error, downFor time.Duration) {
				// Exit without the usual shutdown cleanup: it would only issue more
				// CLI calls over the socket that just went away.
				log.Fatal().Err(err).
					Str("socket", tailscaleSocket).
					Dur("unreachable_for", downFor).
					Msg("Tailscale socket has been unreachable for longer than the grace period, exiting so the container restart policy can re-resolve the mount; if this repeats, ensure DockTail is started with a restart policy and see https://docktail.org/docs/#tailscale-socket-loss")
			},
		)
		workers.Go(func() { watchdog.Run(ctx) })
	}
	if updateCheck {
		workers.Go(func() { version.RunUpdateCheck(ctx, log.Logger) })
	}

	// Run reconciler
	log.Info().Msg("Starting reconciliation loop")
	if err := rec.Run(ctx); err != nil && err != context.Canceled {
		log.Fatal().Err(err).Msg("Reconciler failed")
	}

	log.Info().Msg("Initiating graceful shutdown")
	if cloudflareProvider != nil {
		// No Cloudflare call on shutdown: the connector keeps serving the last
		// routes while DockTail is down or updating.
		log.Info().Msg("Leaving Cloudflare routes and DNS records in place")
	}
	if !tailscaleEnabled {
		log.Info().Msg("DockTail stopped gracefully")
		return
	}

	// Graceful shutdown: optionally clean up all Tailscale services and funnels.
	// When SKIP_SHUTDOWN_CLEANUP is enabled we leave everything advertised so the
	// services stay reachable while DockTail is down. The serve/funnel config lives
	// in tailscaled, not in DockTail, so skipping cleanup keeps it in place.
	if skipShutdownCleanup {
		log.Info().Msg("SKIP_SHUTDOWN_CLEANUP is enabled, leaving Tailscale services and funnels advertised")
		log.Info().Msg("DockTail stopped gracefully")
		return
	}

	log.Info().Msg("Reconciler stopped, cleaning up Tailscale services")

	// Use a fresh context and leave headroom within Docker's default 10-second stop timeout.
	cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cleanupCancel()

	if err := tailscaleClient.CleanupAllServices(cleanupCtx); err != nil {
		log.Error().Err(err).Msg("Failed to clean up all services during shutdown")
	} else {
		log.Info().Msg("Successfully cleaned up all services")
	}

	log.Info().Msg("DockTail stopped gracefully")
}

func setupLogging() {
	// Configure zerolog
	zerolog.TimeFieldFormat = zerolog.TimeFormatUnix
	out := os.Stdout
	_, noColor := os.LookupEnv("NO_COLOR") // adheres no-color.org
	isTTY := term.IsTerminal(int(out.Fd()))
	log.Logger = log.Output(zerolog.ConsoleWriter{
		Out:        out,
		TimeFormat: time.RFC3339,
		NoColor:    noColor || !isTTY || os.Getenv("TERM") == "dumb",
	})

	// Set log level from environment
	logLevel := getEnv("LOG_LEVEL", "info")
	switch logLevel {
	case "debug":
		zerolog.SetGlobalLevel(zerolog.DebugLevel)
	case "info":
		zerolog.SetGlobalLevel(zerolog.InfoLevel)
	case "warn":
		zerolog.SetGlobalLevel(zerolog.WarnLevel)
	case "error":
		zerolog.SetGlobalLevel(zerolog.ErrorLevel)
	default:
		zerolog.SetGlobalLevel(zerolog.InfoLevel)
	}

	log.Debug().Str("level", logLevel).Msg("Log level set")
}

func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

func getSecretEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}

	for _, fileKey := range []string{"FILE__" + key, key + "_FILE"} {
		value, ok := getEnvFileValue(fileKey)
		if ok {
			return value
		}
	}

	return defaultValue
}

func getEnvFileValue(fileKey string) (string, bool) {
	path := strings.TrimSpace(os.Getenv(fileKey))
	if path == "" {
		return "", false
	}

	content, err := os.ReadFile(path) //nolint:gosec // G304: the operator names this file via FILE__<VAR> / <VAR>_FILE on purpose
	if err != nil {
		log.Fatal().
			Err(err).
			Str("file_env", fileKey).
			Str("path", path).
			Msg("Failed to read environment variable file")
		return "", true
	}

	return strings.TrimRight(string(content), "\r\n"), true
}

func getEnvDuration(key string, defaultValue time.Duration) time.Duration {
	if value := os.Getenv(key); value != "" {
		if duration, err := time.ParseDuration(value); err == nil {
			return duration
		}
		log.Warn().
			Str("key", key).
			Str("value", value).
			Dur("default", defaultValue).
			Msg("Failed to parse duration, using default")
	}
	return defaultValue
}

func getEnvBool(key string, defaultValue bool) bool {
	if value := os.Getenv(key); value != "" {
		if parsed, err := strconv.ParseBool(value); err == nil {
			return parsed
		}
		log.Warn().
			Str("key", key).
			Str("value", value).
			Bool("default", defaultValue).
			Msg("Failed to parse bool, using default")
	}
	return defaultValue
}

func logCredentialWarnings(tailscaleAPIKey, tailscaleOAuthClientID, tailscaleOAuthClientSecret string) {
	if tailscaleOAuthClientID == "" && tailscaleOAuthClientSecret == "" {
		if tailscaleAPIKey == "" {
			log.Warn().
				Strs("missing", []string{"TAILSCALE_OAUTH_CLIENT_ID", "TAILSCALE_OAUTH_CLIENT_SECRET"}).
				Msg("Tailscale OAuth credentials are not configured; DockTail will still run, but auto-service creation is disabled")
		}
		return
	}

	if tailscaleOAuthClientID == "" || tailscaleOAuthClientSecret == "" {
		missing := make([]string, 0, 2)
		if tailscaleOAuthClientID == "" {
			missing = append(missing, "TAILSCALE_OAUTH_CLIENT_ID")
		}
		if tailscaleOAuthClientSecret == "" {
			missing = append(missing, "TAILSCALE_OAUTH_CLIENT_SECRET")
		}

		event := log.Warn().
			Strs("missing", missing)
		if tailscaleAPIKey != "" {
			event = event.Str("fallback", "api_key")
		} else {
			event = event.Str("fallback", "manual_mode")
		}

		event.Msg("Incomplete Tailscale OAuth configuration; both OAuth environment variables must be set to enable OAuth-based auto-service creation")
	}
}

// runCommand handles the command-line invocations; DockTail itself takes no
// arguments. It returns the process exit code.
func runCommand(args []string) int {
	switch args[0] {
	case "--version", "-version", "-v", "version":
		fmt.Println("docktail " + version.Version)
		return 0
	case "health", "healthcheck":
		// Exit 0 when healthy and 1 otherwise, as Docker's HEALTHCHECK expects.
		ok, summary := health.Check(health.Path(), time.Now())
		fmt.Println(summary)
		if !ok {
			return 1
		}
		return 0
	case "--help", "-help", "-h", "help":
		printUsage(os.Stdout)
		return 0
	default:
		_, _ = fmt.Fprintf(os.Stderr, "docktail: unknown argument %q\n\n", args[0])
		printUsage(os.Stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, `Usage:
  docktail            run DockTail (configured through environment variables)
  docktail --version  print the version and exit
  docktail health     report whether the running DockTail is healthy (exit 0) or not (exit 1)

Documentation: https://docktail.org/docs/
`)
}
