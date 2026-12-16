package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/rs/zerolog/log"

	"github.com/marvinvr/docktail/cloudflare"
	"github.com/marvinvr/docktail/docker"
	"github.com/marvinvr/docktail/health"
)

// newCloudflareProvider builds the provider; tests replace it with a fake.
var newCloudflareProvider = cloudflare.New

const (
	// hostIdentityTimeout bounds one `docker info` call.
	hostIdentityTimeout = 10 * time.Second
	// identityRetryMin and identityRetryMax bound the backoff between
	// `docker info` retries after the call failed.
	identityRetryMin = 5 * time.Second
	identityRetryMax = 5 * time.Minute
)

// cloudflareSetup resolves the host identity and builds the provider.
type cloudflareSetup struct {
	base     cloudflare.Config // everything but EngineID and Hostname
	identity func(ctx context.Context) (engineID, hostname string, err error)
}

// resolveOutcome is the result of one attempt to build the provider.
type resolveOutcome struct {
	provider cloudflare.Provider // set on success
	off      string              // set when the provider stays off for good
	err      error               // set when `docker info` failed and is retried
}

// setupCloudflare returns the Cloudflare Tunnel provider, or nil and the
// reason it is off. Without CLOUDFLARE_API_TOKEN it returns nil before any
// Docker or API call, so installs that do not use Cloudflare run no Cloudflare
// code. On 32-bit ARM (no cloudflared image), when the daemon reports no
// engine ID, or with an invalid configuration it logs why and returns nil;
// DockTail keeps running without the provider.
//
// A failed `docker info` call (the daemon or a socket proxy still starting)
// does not turn the provider off: the returned provider retries it with
// backoff on every reconcile until the host key is known.
func setupCloudflare(ctx context.Context, dc *docker.Client, goarch string) (cloudflare.Provider, string) {
	token := getSecretEnv("CLOUDFLARE_API_TOKEN", "")
	if token == "" {
		return nil, "CLOUDFLARE_API_TOKEN is not set"
	}
	if goarch == "arm" {
		log.Warn().
			Str("arch", goarch).
			Msg("CLOUDFLARE_API_TOKEN is set, but Cloudflare Tunnel needs amd64 or arm64 (the cloudflared image is not published for 32-bit ARM); the Cloudflare provider stays off")
		return nil, "Cloudflare Tunnel needs amd64 or arm64"
	}

	s := &cloudflareSetup{
		base: cloudflare.Config{
			APIToken:   token,
			AccountID:  strings.TrimSpace(getEnv("CLOUDFLARE_ACCOUNT_ID", "")),
			Instance:   strings.TrimSpace(getEnv("CLOUDFLARE_INSTANCE", "")),
			Tunnel:     strings.TrimSpace(getEnv("CLOUDFLARE_TUNNEL", "")),
			TokenPath:  strings.TrimSpace(getEnv("CLOUDFLARE_TUNNEL_TOKEN_PATH", "")),
			APIBaseURL: strings.TrimSpace(getEnv("CLOUDFLARE_API_URL", "")),
			Logger:     log.Logger.With().Str("component", "cloudflare").Logger(),
		},
		identity: dc.HostIdentity,
	}
	out := s.resolve(ctx)
	switch {
	case out.provider != nil:
		return out.provider, ""
	case out.off != "":
		return nil, out.off
	}
	return &deferredProvider{setup: s, lastErr: out.err, attempts: 1, nextTry: time.Now().Add(identityRetryMin), now: time.Now}, ""
}

// resolve reads the host identity once and builds the provider from it.
func (s *cloudflareSetup) resolve(ctx context.Context) resolveOutcome {
	instance := s.base.Instance
	infoCtx, cancel := context.WithTimeout(ctx, hostIdentityTimeout)
	engineID, hostname, err := s.identity(infoCtx)
	cancel()
	if err != nil {
		switch {
		case instance != "":
			// The key does not need the engine ID; the tunnel name just goes
			// without the host name.
			log.Warn().Err(err).Msg("Cannot read the Docker host name for the Cloudflare tunnel name; using CLOUDFLARE_INSTANCE alone")
		case cerrdefs.IsPermissionDenied(err):
			// A socket proxy without INFO=1: retrying would not help.
			log.Error().Err(err).
				Msg("The Cloudflare tunnel needs a stable host key, but `docker info` is refused (INFO=1 on a socket proxy); set CLOUDFLARE_INSTANCE. The Cloudflare provider stays off")
			return resolveOutcome{off: "`docker info` is refused and CLOUDFLARE_INSTANCE is not set"}
		default:
			log.Warn().Err(err).
				Msg("Cannot read the Docker engine ID for the Cloudflare host key yet; retrying on the next reconciles")
			return resolveOutcome{err: err}
		}
	}

	cfg := s.base
	cfg.EngineID, cfg.Hostname = engineID, hostname
	provider, err := newCloudflareProvider(cfg)
	if err != nil {
		if errors.Is(err, cloudflare.ErrNoInstance) {
			log.Error().Err(err).
				Msg("The Docker daemon reports no engine ID, so the Cloudflare tunnel has no stable host key: set CLOUDFLARE_INSTANCE. The Cloudflare provider stays off")
			return resolveOutcome{off: "the Docker daemon reports no engine ID and CLOUDFLARE_INSTANCE is not set"}
		}
		log.Error().Err(err).Msg("Invalid Cloudflare configuration; the Cloudflare provider stays off")
		return resolveOutcome{off: "invalid Cloudflare configuration: " + err.Error()}
	}

	key := provider.Status().Key
	if key == "" {
		key, _ = cloudflare.HostKey(engineID, instance)
	}
	tokenPath := cfg.TokenPath
	if tokenPath == "" {
		tokenPath = cloudflare.DefaultTokenPath
	}
	log.Info().
		Str("host_key", key).
		Str("docker_hostname", hostname).
		Bool("instance_override", instance != "").
		Str("account_id", cfg.AccountID).
		Str("adopted_tunnel", cfg.Tunnel).
		Str("token_path", tokenPath).
		Msg("Cloudflare Tunnel enabled; set CLOUDFLARE_INSTANCE to this host_key to keep the same tunnel after a Docker reinstall")
	return resolveOutcome{provider: provider}
}

// deferredProvider stands in for the provider while `docker info` keeps
// failing. Each Reconcile past the backoff retries it; once the identity is
// known it builds the real provider and hands every later call to it. Until
// then each Reconcile returns an error (health: "healthy, with errors"), and
// nothing is sent to Cloudflare.
type deferredProvider struct {
	setup *cloudflareSetup
	now   func() time.Time

	// Only the reconcile loop calls Reconcile; mu guards what Status reads.
	mu       sync.Mutex
	inner    cloudflare.Provider
	off      string
	lastErr  error
	attempts int
	nextTry  time.Time
}

func (d *deferredProvider) Reconcile(ctx context.Context, routes []cloudflare.Route) error {
	d.mu.Lock()
	inner, off, due := d.inner, d.off, !d.now().Before(d.nextTry)
	d.mu.Unlock()

	if inner == nil && off == "" && due {
		out := d.setup.resolve(ctx)
		d.mu.Lock()
		switch {
		case out.provider != nil:
			d.inner = out.provider
		case out.off != "":
			d.off = out.off
		default:
			d.lastErr = out.err
			d.attempts++
			d.nextTry = d.now().Add(identityBackoff(d.attempts))
		}
		inner, off = d.inner, d.off
		d.mu.Unlock()
	}

	switch {
	case inner != nil:
		return inner.Reconcile(ctx, routes)
	case off != "":
		return nil // logged once by resolve; Status carries the reason
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return fmt.Errorf("cloudflare: waiting for the Docker engine ID (docker info: %v); next retry in %s",
		d.lastErr, d.nextTry.Sub(d.now()).Round(time.Second))
}

func (d *deferredProvider) Status() cloudflare.Status {
	d.mu.Lock()
	inner, off, lastErr := d.inner, d.off, d.lastErr
	d.mu.Unlock()
	switch {
	case inner != nil:
		return inner.Status()
	case off != "":
		return cloudflare.Status{State: cloudflare.StateError, LastError: "provider off: " + off, PublicError: "provider off: " + off}
	}
	return cloudflare.Status{State: cloudflare.StateStarting, LastError: fmt.Sprintf("waiting for the Docker engine ID: %v", lastErr), PublicError: "waiting for the Docker engine ID"}
}

func (d *deferredProvider) Outcomes() []cloudflare.RouteOutcome {
	d.mu.Lock()
	inner := d.inner
	d.mu.Unlock()
	if inner == nil {
		return nil
	}
	return inner.Outcomes()
}

// identityBackoff doubles from identityRetryMin up to identityRetryMax.
func identityBackoff(attempts int) time.Duration {
	d := identityRetryMin
	for i := 1; i < attempts && d < identityRetryMax; i++ {
		d *= 2
	}
	return min(d, identityRetryMax)
}

// cloudflareHealth maps the provider's status to the health file section.
func cloudflareHealth(p cloudflare.Provider) func() *health.Cloudflare {
	return func() *health.Cloudflare {
		s := p.Status()
		return &health.Cloudflare{
			State:       s.State,
			Key:         s.Key,
			TunnelID:    s.TunnelID,
			TunnelName:  s.TunnelName,
			Connections: s.Connections,
			Routes:      s.Routes,
			LastError:   s.LastError,
			Warning:     s.Warning,
		}
	}
}
