package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/marvinvr/docktail/cloudflare"
	"github.com/marvinvr/docktail/docker"
	"github.com/marvinvr/docktail/health"
)

// newCloudflareProvider builds the provider; tests replace it with a fake.
var newCloudflareProvider = cloudflare.New

// hostIdentityTimeout bounds the one `docker info` call the setup makes.
const hostIdentityTimeout = 10 * time.Second

// setupCloudflare returns the Cloudflare Tunnel provider, or nil when it is
// off. Without CLOUDFLARE_API_TOKEN it returns nil before any Docker or API
// call, so installs that do not use Cloudflare run no Cloudflare code. On
// 32-bit ARM (no cloudflared image) and without a host identity it logs why
// and returns nil; DockTail keeps running without the provider.
func setupCloudflare(ctx context.Context, dc *docker.Client, goarch string) cloudflare.Provider {
	token := getSecretEnv("CLOUDFLARE_API_TOKEN", "")
	if token == "" {
		return nil
	}
	if goarch == "arm" {
		log.Warn().
			Str("arch", goarch).
			Msg("CLOUDFLARE_API_TOKEN is set, but Cloudflare Tunnel needs amd64 or arm64 (the cloudflared image is not published for 32-bit ARM); the Cloudflare provider stays off")
		return nil
	}

	instance := strings.TrimSpace(getEnv("CLOUDFLARE_INSTANCE", ""))
	infoCtx, cancel := context.WithTimeout(ctx, hostIdentityTimeout)
	engineID, hostname, err := dc.HostIdentity(infoCtx)
	cancel()
	if err != nil {
		log.Warn().Err(err).Msg("Cannot read the Docker engine ID and host name for the Cloudflare tunnel")
	}

	cfg := cloudflare.Config{
		APIToken:   token,
		AccountID:  strings.TrimSpace(getEnv("CLOUDFLARE_ACCOUNT_ID", "")),
		Instance:   instance,
		EngineID:   engineID,
		Hostname:   hostname,
		TokenPath:  strings.TrimSpace(getEnv("CLOUDFLARE_TUNNEL_TOKEN_PATH", "")),
		APIBaseURL: strings.TrimSpace(getEnv("CLOUDFLARE_API_URL", "")),
		Logger:     log.Logger.With().Str("component", "cloudflare").Logger(),
	}
	provider, err := newCloudflareProvider(cfg)
	if err != nil {
		if errors.Is(err, cloudflare.ErrNoInstance) {
			log.Error().Err(err).
				Msg("The Cloudflare tunnel needs a stable host key: allow `docker info` (INFO=1 on a socket proxy) or set CLOUDFLARE_INSTANCE; the Cloudflare provider stays off")
		} else {
			log.Error().Err(err).Msg("Invalid Cloudflare configuration; the Cloudflare provider stays off")
		}
		return nil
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
		Str("token_path", tokenPath).
		Msg("Cloudflare Tunnel enabled; set CLOUDFLARE_INSTANCE to this host_key to keep the same tunnel after a Docker reinstall")
	return provider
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
		}
	}
}
