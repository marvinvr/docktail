package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/marvinvr/docktail/cloudflare"
	"github.com/marvinvr/docktail/docker"
)

// recordingProvider is a fake cloudflare.Provider that records every call.
type recordingProvider struct {
	cfg cloudflare.Config

	mu      sync.Mutex
	calls   [][]cloudflare.Route
	called  chan struct{}
	stopped atomic.Bool // set by the test once shutdown began
	late    atomic.Int32
}

func newRecordingProvider(cfg cloudflare.Config) *recordingProvider {
	return &recordingProvider{cfg: cfg, called: make(chan struct{}, 16)}
}

func (p *recordingProvider) Reconcile(_ context.Context, routes []cloudflare.Route) error {
	if p.stopped.Load() {
		p.late.Add(1)
	}
	p.mu.Lock()
	p.calls = append(p.calls, routes)
	p.mu.Unlock()
	select {
	case p.called <- struct{}{}:
	default:
	}
	return nil
}

func (p *recordingProvider) Status() cloudflare.Status {
	key := p.cfg.Instance
	if key == "" {
		key = "testkey1"
	}
	return cloudflare.Status{State: cloudflare.StateOK, Key: key, TunnelName: "docktail-test-" + key, Connections: 1}
}

func (p *recordingProvider) Outcomes() []cloudflare.RouteOutcome { return nil }

func (p *recordingProvider) snapshot() [][]cloudflare.Route {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([][]cloudflare.Route(nil), p.calls...)
}

// fakeCloudflareProvider replaces the provider constructor for one test. It
// mirrors the contract's local validation: no instance and no engine ID is
// ErrNoInstance.
func fakeCloudflareProvider(t *testing.T) *atomic.Pointer[recordingProvider] {
	t.Helper()
	var last atomic.Pointer[recordingProvider]
	previous := newCloudflareProvider
	newCloudflareProvider = func(cfg cloudflare.Config) (cloudflare.Provider, error) {
		if cfg.Instance == "" && cfg.EngineID == "" {
			return nil, cloudflare.ErrNoInstance
		}
		p := newRecordingProvider(cfg)
		last.Store(p)
		return p, nil
	}
	t.Cleanup(func() { newCloudflareProvider = previous })
	return &last
}

// clearCloudflareEnv blanks every variable setupCloudflare reads, so the
// developer's shell cannot leak into a test.
func clearCloudflareEnv(t *testing.T) {
	t.Helper()
	clearSecretEnv(t, "CLOUDFLARE_API_TOKEN")
	for _, name := range []string{"CLOUDFLARE_ACCOUNT_ID", "CLOUDFLARE_INSTANCE", "CLOUDFLARE_TUNNEL", "CLOUDFLARE_TUNNEL_TOKEN_PATH", "CLOUDFLARE_API_URL", "TAILSCALE_ENABLED"} {
		t.Setenv(name, "")
	}
}

// setupDocker starts a fake Docker API answering `docker info` with info
// (raw JSON) and counts its requests.
func setupDocker(t *testing.T, info string) (*docker.Client, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/info") {
			_, _ = io.WriteString(w, info)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", srv.URL)
	t.Setenv("DOCKER_API_VERSION", "1.47")
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	dc, err := docker.NewClient(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dc.Close() })
	return dc, &requests
}

type setupLogs struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (l *setupLogs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *setupLogs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func captureSetupLogs(t *testing.T) *setupLogs {
	t.Helper()
	logs := &setupLogs{}
	previous := log.Logger
	log.Logger = zerolog.New(logs)
	t.Cleanup(func() { log.Logger = previous })
	return logs
}

func TestNoTokenNoAPICalls(t *testing.T) {
	clearCloudflareEnv(t)
	var apiRequests atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiRequests.Add(1)
		http.NotFound(w, r)
	}))
	t.Cleanup(api.Close)
	t.Setenv("CLOUDFLARE_API_URL", api.URL+"/client/v4")
	t.Setenv("CLOUDFLARE_INSTANCE", "nas")
	t.Setenv("CLOUDFLARE_ACCOUNT_ID", "acct")
	dc, dockerRequests := setupDocker(t, `{"ID":"engine","Name":"nas"}`)
	built := false
	previous := newCloudflareProvider
	newCloudflareProvider = func(cloudflare.Config) (cloudflare.Provider, error) {
		built = true
		return nil, nil
	}
	t.Cleanup(func() { newCloudflareProvider = previous })
	logs := captureSetupLogs(t)

	if p, off := setupCloudflare(context.Background(), dc, "amd64"); p != nil || off != "CLOUDFLARE_API_TOKEN is not set" {
		t.Fatalf("provider = %v (%q), want nil without CLOUDFLARE_API_TOKEN", p, off)
	}
	if built || apiRequests.Load() != 0 || dockerRequests.Load() != 0 {
		t.Fatalf("without a token: provider built %v, API requests %d, Docker requests %d", built, apiRequests.Load(), dockerRequests.Load())
	}
	if strings.Contains(strings.ToLower(logs.String()), "cloudflare") {
		t.Fatalf("Cloudflare logged without a token:\n%s", logs.String())
	}
}

func TestCloudflareTokenFromFile(t *testing.T) {
	for _, variable := range []string{"CLOUDFLARE_API_TOKEN_FILE", "FILE__CLOUDFLARE_API_TOKEN"} {
		t.Run(variable, func(t *testing.T) {
			clearCloudflareEnv(t)
			last := fakeCloudflareProvider(t)
			dc, _ := setupDocker(t, `{"ID":"engine-1","Name":"nas"}`)
			captureSetupLogs(t)
			t.Setenv(variable, writeTestSecretFile(t, "cf-secret-token\n"))
			t.Setenv("CLOUDFLARE_ACCOUNT_ID", "acct-1")
			t.Setenv("CLOUDFLARE_TUNNEL", " my-tunnel ")
			t.Setenv("CLOUDFLARE_TUNNEL_TOKEN_PATH", "/tmp/token")
			t.Setenv("CLOUDFLARE_API_URL", "http://fake:8080/client/v4")

			if p, _ := setupCloudflare(context.Background(), dc, "arm64"); p == nil {
				t.Fatal("provider off with a file-backed token")
			}
			cfg := last.Load().cfg
			got := [...]string{cfg.APIToken, cfg.AccountID, cfg.Instance, cfg.Tunnel, cfg.EngineID, cfg.Hostname, cfg.TokenPath, cfg.APIBaseURL}
			want := [...]string{"cf-secret-token", "acct-1", "", "my-tunnel", "engine-1", "nas", "/tmp/token", "http://fake:8080/client/v4"}
			if got != want || cfg.HTTPClient != nil {
				t.Fatalf("config = %q, want %q", got, want)
			}
		})
	}
}

func TestArmV7DisablesCloudflare(t *testing.T) {
	clearCloudflareEnv(t)
	last := fakeCloudflareProvider(t)
	dc, dockerRequests := setupDocker(t, `{"ID":"engine-1","Name":"nas"}`)
	logs := captureSetupLogs(t)
	t.Setenv("CLOUDFLARE_API_TOKEN", "token")

	if p, _ := setupCloudflare(context.Background(), dc, "arm"); p != nil {
		t.Fatal("provider on for 32-bit ARM")
	}
	if last.Load() != nil || dockerRequests.Load() != 0 {
		t.Fatal("provider built or Docker queried on 32-bit ARM")
	}
	if !strings.Contains(logs.String(), `"level":"warn"`) || !strings.Contains(logs.String(), "amd64 or arm64") {
		t.Fatalf("no arm warning:\n%s", logs.String())
	}
}

func TestSetupEngineIDMissing(t *testing.T) {
	t.Run("no engine ID, no instance: off", func(t *testing.T) {
		clearCloudflareEnv(t)
		last := fakeCloudflareProvider(t)
		dc, _ := setupDocker(t, `{"Name":"nas"}`) // a socket proxy without INFO=1 may answer like this
		logs := captureSetupLogs(t)
		t.Setenv("CLOUDFLARE_API_TOKEN", "token")
		if p, _ := setupCloudflare(context.Background(), dc, "amd64"); p != nil {
			t.Fatal("provider on without a host identity")
		}
		if last.Load() != nil {
			t.Fatal("constructor returned a provider")
		}
		if !strings.Contains(logs.String(), `"level":"error"`) || !strings.Contains(logs.String(), "CLOUDFLARE_INSTANCE") {
			t.Fatalf("no CLOUDFLARE_INSTANCE error:\n%s", logs.String())
		}
	})

	t.Run("real constructor: off without, on with an instance", func(t *testing.T) {
		clearCloudflareEnv(t)
		dc, _ := setupDocker(t, `{"Name":"nas"}`)
		logs := captureSetupLogs(t)
		t.Setenv("CLOUDFLARE_API_TOKEN", "token")
		t.Setenv("CLOUDFLARE_API_URL", "http://127.0.0.1:1/client/v4") // never called: New makes no API call
		if p, _ := setupCloudflare(context.Background(), dc, "amd64"); p != nil {
			t.Fatal("provider on without a host identity")
		}
		if !strings.Contains(logs.String(), "CLOUDFLARE_INSTANCE") {
			t.Fatalf("no CLOUDFLARE_INSTANCE error:\n%s", logs.String())
		}
		t.Setenv("CLOUDFLARE_INSTANCE", "nas01")
		p, _ := setupCloudflare(context.Background(), dc, "amd64")
		if p == nil {
			t.Fatal("provider off with CLOUDFLARE_INSTANCE set")
		}
		if s := p.Status(); s.Key != "nas01" || s.State != cloudflare.StateStarting {
			t.Fatalf("status = %+v", s)
		}
		t.Setenv("CLOUDFLARE_INSTANCE", "Bad-Key")
		if p, _ := setupCloudflare(context.Background(), dc, "amd64"); p != nil {
			t.Fatal("provider on with an invalid CLOUDFLARE_INSTANCE")
		}
	})

	t.Run("docker info refused, no instance: off", func(t *testing.T) {
		clearCloudflareEnv(t)
		last := fakeCloudflareProvider(t)
		dc, _ := infoSequenceDocker(t, http.StatusForbidden) // a socket proxy without INFO=1
		logs := captureSetupLogs(t)
		t.Setenv("CLOUDFLARE_API_TOKEN", "token")
		p, off := setupCloudflare(context.Background(), dc, "amd64")
		if p != nil || last.Load() != nil {
			t.Fatal("provider on although docker info is refused")
		}
		if !strings.Contains(off, "CLOUDFLARE_INSTANCE") || !strings.Contains(logs.String(), "INFO=1") {
			t.Fatalf("off reason %q, logs:\n%s", off, logs.String())
		}
	})

	t.Run("docker info fails, instance set: on without the host name", func(t *testing.T) {
		clearCloudflareEnv(t)
		last := fakeCloudflareProvider(t)
		dc, _ := infoSequenceDocker(t, http.StatusInternalServerError)
		captureSetupLogs(t)
		t.Setenv("CLOUDFLARE_API_TOKEN", "token")
		t.Setenv("CLOUDFLARE_INSTANCE", "nas01")
		if p, _ := setupCloudflare(context.Background(), dc, "amd64"); p == nil {
			t.Fatal("provider off although CLOUDFLARE_INSTANCE is set")
		}
		if cfg := last.Load().cfg; cfg.Instance != "nas01" || cfg.Hostname != "" {
			t.Fatalf("config = %+v", cfg)
		}
	})

	t.Run("no engine ID, instance set: on", func(t *testing.T) {
		clearCloudflareEnv(t)
		last := fakeCloudflareProvider(t)
		dc, _ := setupDocker(t, `{"Name":"nas"}`)
		logs := captureSetupLogs(t)
		t.Setenv("CLOUDFLARE_API_TOKEN", "token")
		t.Setenv("CLOUDFLARE_INSTANCE", "nas01")
		if p, _ := setupCloudflare(context.Background(), dc, "amd64"); p == nil {
			t.Fatal("provider off with CLOUDFLARE_INSTANCE set")
		}
		if cfg := last.Load().cfg; cfg.Instance != "nas01" || cfg.EngineID != "" {
			t.Fatalf("config = %+v", cfg)
		}
		if !strings.Contains(logs.String(), `"host_key":"nas01"`) {
			t.Fatalf("host key not logged at startup:\n%s", logs.String())
		}
	})
}

// infoSequenceDocker serves `docker info` with the given status codes in turn
// (200 answers with an engine ID), repeating the last one.
func infoSequenceDocker(t *testing.T, statuses ...int) (*docker.Client, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/info") {
			http.NotFound(w, r)
			return
		}
		n := int(calls.Add(1))
		status := statuses[min(n, len(statuses))-1]
		w.Header().Set("Content-Type", "application/json")
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"message":"info unavailable"}`)
			return
		}
		_, _ = io.WriteString(w, `{"ID":"engine-1","Name":"nas"}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", srv.URL)
	t.Setenv("DOCKER_API_VERSION", "1.47")
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	dc, err := docker.NewClient(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dc.Close() })
	return dc, &calls
}

func TestCloudflareRetriesDockerInfo(t *testing.T) {
	clearCloudflareEnv(t)
	last := fakeCloudflareProvider(t)
	// Docker is not answering at startup (twice), then is.
	dc, calls := infoSequenceDocker(t, http.StatusServiceUnavailable, http.StatusServiceUnavailable, http.StatusOK)
	logs := captureSetupLogs(t)
	t.Setenv("CLOUDFLARE_API_TOKEN", "token")
	ctx := context.Background()

	p, off := setupCloudflare(ctx, dc, "amd64")
	if p == nil || off != "" {
		t.Fatalf("a failed docker info turned the provider off: %q\n%s", off, logs.String())
	}
	d, ok := p.(*deferredProvider)
	if !ok {
		t.Fatalf("provider = %T, want the deferred provider", p)
	}
	now := time.Now()
	d.now = func() time.Time { return now }
	if s := p.Status(); s.State != cloudflare.StateStarting || !strings.Contains(s.LastError, "engine ID") {
		t.Fatalf("status while waiting = %+v", s)
	}
	routes := []cloudflare.Route{{Hostname: "app.example.com", Service: "http://10.0.0.2:80"}}

	// Inside the backoff: no Docker call, an error that is not a list error.
	if err := p.Reconcile(ctx, routes); err == nil || !strings.HasPrefix(err.Error(), "cloudflare: waiting for the Docker engine ID") {
		t.Fatalf("Reconcile while waiting = %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("docker info calls = %d, want 1 (backoff not respected)", calls.Load())
	}

	// Past the backoff: retried, fails again, backoff doubles.
	now = now.Add(identityRetryMin)
	if err := p.Reconcile(ctx, routes); err == nil {
		t.Fatal("Reconcile succeeded while docker info fails")
	}
	if calls.Load() != 2 || last.Load() != nil {
		t.Fatalf("calls %d, provider built %v", calls.Load(), last.Load() != nil)
	}
	now = now.Add(identityRetryMin) // not yet: the second wait is twice as long
	_ = p.Reconcile(ctx, routes)
	if calls.Load() != 2 {
		t.Fatalf("docker info calls = %d, want 2 (backoff did not double)", calls.Load())
	}

	// Docker answers: the real provider is built and gets this and every
	// later call.
	now = now.Add(identityRetryMin)
	if err := p.Reconcile(ctx, routes); err != nil {
		t.Fatalf("Reconcile after docker info recovered = %v", err)
	}
	inner := last.Load()
	if inner == nil || inner.cfg.EngineID != "engine-1" || inner.cfg.Hostname != "nas" {
		t.Fatalf("provider not built from the identity: %+v", inner)
	}
	_ = p.Reconcile(ctx, routes)
	if got := inner.snapshot(); len(got) != 2 || got[0][0].Hostname != "app.example.com" {
		t.Fatalf("inner provider calls = %+v", got)
	}
	if calls.Load() != 3 {
		t.Fatalf("docker info calls = %d, want 3", calls.Load())
	}
	if s := p.Status(); s.State != cloudflare.StateOK || s.Key != "testkey1" {
		t.Fatalf("status after recovery = %+v", s)
	}
}

func TestCloudflareDeferredThenNoEngineID(t *testing.T) {
	clearCloudflareEnv(t)
	last := fakeCloudflareProvider(t)
	captureSetupLogs(t)
	results := []struct {
		id  string
		err error
	}{{err: errors.New("connection refused")}, {id: ""}}
	n := 0
	s := &cloudflareSetup{identity: func(context.Context) (string, string, error) {
		r := results[min(n, len(results)-1)]
		n++
		return r.id, "nas", r.err
	}}
	now := time.Now()
	d := &deferredProvider{setup: s, now: func() time.Time { return now }}
	if err := d.Reconcile(context.Background(), nil); err == nil {
		t.Fatal("no error while docker info fails")
	}
	now = now.Add(time.Hour)
	// The daemon answers without an engine ID: off for good, no more errors.
	if err := d.Reconcile(context.Background(), nil); err != nil {
		t.Fatalf("Reconcile once off = %v", err)
	}
	now = now.Add(time.Hour)
	_ = d.Reconcile(context.Background(), nil)
	if n != 2 || last.Load() != nil {
		t.Fatalf("identity calls %d, provider built %v", n, last.Load() != nil)
	}
	if st := d.Status(); st.State != cloudflare.StateError || !strings.Contains(st.LastError, "no engine ID") {
		t.Fatalf("status = %+v", st)
	}
}

func TestIdentityBackoff(t *testing.T) {
	for attempts, want := range map[int]time.Duration{1: 5 * time.Second, 2: 10 * time.Second, 3: 20 * time.Second, 7: 5 * time.Minute, 50: 5 * time.Minute} {
		if got := identityBackoff(attempts); got != want {
			t.Errorf("identityBackoff(%d) = %s, want %s", attempts, got, want)
		}
	}
}
