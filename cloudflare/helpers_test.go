package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/marvinvr/docktail/cloudflare/cftest"
)

const (
	testToken    = "test-api-token"
	testAccount  = "acct1"
	testEngineID = "WXYZ:ABCD:engine"
)

// Every fake created by the suite, so TestMain can assert on all their
// request logs at once.
var (
	fakesMu  sync.Mutex
	allFakes []*cftest.Server
)

var tunnelDeleteRe = regexp.MustCompile(`/cfd_tunnel/[^/]+$`)

func TestMain(m *testing.M) {
	code := m.Run()
	if code == 0 {
		if bad := tunnelDeletes(); len(bad) > 0 {
			fmt.Fprintf(os.Stderr, "FAIL: the provider sent tunnel DELETE requests: %v\n", bad)
			code = 1
		}
	}
	os.Exit(code)
}

// tunnelDeletes returns every DELETE of a tunnel any fake of the suite saw.
func tunnelDeletes() []string {
	fakesMu.Lock()
	defer fakesMu.Unlock()
	var out []string
	for _, f := range allFakes {
		for _, r := range f.Requests() {
			if r.Method == http.MethodDelete && tunnelDeleteRe.MatchString(r.Path) {
				out = append(out, r.Path)
			}
		}
	}
	return out
}

// syncBuffer is a log sink safe for concurrent use.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type env struct {
	t     *testing.T
	fake  *cftest.Server
	srv   *httptest.Server
	cfg   Config
	p     *provider
	zone  cftest.Zone
	logs  *syncBuffer
	token string // token file path
	clock time.Time
}

// newFake returns a fake with the zone example.com in testAccount,
// registered for the suite-wide checks.
func newFake(t *testing.T) (*cftest.Server, cftest.Zone, *httptest.Server) {
	t.Helper()
	fake := cftest.New(testToken)
	zone := fake.SeedZone("example.com", testAccount)
	fakesMu.Lock()
	allFakes = append(allFakes, fake)
	fakesMu.Unlock()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	return fake, zone, srv
}

func newEnv(t *testing.T, opts ...func(*Config)) *env {
	t.Helper()
	fake, zone, srv := newFake(t)
	e := &env{t: t, fake: fake, srv: srv, zone: zone, logs: &syncBuffer{}, clock: time.Now()}
	e.token = filepath.Join(t.TempDir(), "token")
	e.cfg = Config{
		APIToken:   testToken,
		EngineID:   testEngineID,
		Hostname:   "nas",
		TokenPath:  e.token,
		APIBaseURL: srv.URL + cftest.APIPrefix,
		Logger:     zerolog.New(e.logs),
	}
	for _, o := range opts {
		o(&e.cfg)
	}
	e.p = e.newProvider()
	return e
}

// newProvider builds another provider on the same config (a DockTail
// restart).
func (e *env) newProvider() *provider {
	e.t.Helper()
	p, err := newProvider(e.cfg)
	if err != nil {
		e.t.Fatalf("newProvider: %v", err)
	}
	p.now = func() time.Time { return e.clock }
	return p
}

// advance moves the providers' clock forward.
func (e *env) advance(d time.Duration) { e.clock = e.clock.Add(d) }

// pastGrace moves the clock past the DNS record grace period.
func (e *env) pastGrace() { e.advance(recordGrace + time.Second) }

func (e *env) reconcile(routes ...Route) error {
	return e.p.Reconcile(context.Background(), routes)
}

func (e *env) mustReconcile(routes ...Route) {
	e.t.Helper()
	if err := e.reconcile(routes...); err != nil {
		e.t.Fatalf("Reconcile: %v", err)
	}
}

func (e *env) key() string { return e.p.key }

func route(container, host, path string) Route {
	return Route{ContainerID: container + "-id", ContainerName: container, Hostname: host, Path: path, Service: "http://172.18.0.5:80"}
}

// liveTunnel returns the only live tunnel.
func (e *env) liveTunnel() cftest.Tunnel {
	e.t.Helper()
	live := e.fake.LiveTunnels()
	if len(live) != 1 {
		e.t.Fatalf("live tunnels = %d, want 1: %+v", len(live), live)
	}
	return live[0]
}

// ingress returns the live tunnel's stored ingress list.
func (e *env) ingress() []ingressRule {
	e.t.Helper()
	t := e.liveTunnel()
	if t.Config == nil {
		return nil
	}
	var cfg tunnelConfig
	if err := json.Unmarshal(t.Config, &cfg); err != nil {
		e.t.Fatalf("decode config: %v", err)
	}
	return cfg.Ingress
}

// ruleHosts renders the ingress list as "hostname path" lines.
func (e *env) ruleHosts() []string {
	var out []string
	for _, r := range e.ingress() {
		out = append(out, strings.TrimSpace(r.Hostname+" "+r.Path))
	}
	return out
}

func (e *env) recordsNamed(name string) []cftest.Record {
	var out []cftest.Record
	for _, r := range e.fake.State().Records {
		if r.Name == name {
			out = append(out, r)
		}
	}
	return out
}

// requests returns the logged requests with the method whose path contains
// substr.
func (e *env) requests(method, substr string) []cftest.Request {
	var out []cftest.Request
	for _, r := range e.fake.Requests() {
		if (method == "" || r.Method == method) && strings.Contains(r.Path, substr) {
			out = append(out, r)
		}
	}
	return out
}

// writes counts every non-GET request.
func (e *env) writes() []cftest.Request {
	var out []cftest.Request
	for _, r := range e.fake.Requests() {
		if r.Method != http.MethodGet {
			out = append(out, r)
		}
	}
	return out
}

// requestIndex returns the position of the first logged request matching
// method and substr, or -1.
func (e *env) requestIndex(method, substr string) int {
	for i, r := range e.fake.Requests() {
		if r.Method == method && strings.Contains(r.Path, substr) {
			return i
		}
	}
	return -1
}

func (e *env) readToken() string {
	e.t.Helper()
	b, err := os.ReadFile(e.token)
	if err != nil {
		e.t.Fatalf("read token file: %v", err)
	}
	return string(b)
}

func (e *env) state() string { return e.p.Status().State }

// outcomes renders the provider's per-route result as
// "container hostname path" -> code ("" = served).
func (e *env) outcomes() map[string]string {
	out := map[string]string{}
	for _, o := range e.p.Outcomes() {
		out[strings.TrimSpace(o.ContainerName+" "+o.Hostname+" "+o.Path)] = o.Blocked
	}
	return out
}

func (e *env) wantOutcomes(want map[string]string) {
	e.t.Helper()
	if got := e.outcomes(); !reflect.DeepEqual(got, want) {
		e.t.Fatalf("outcomes = %v, want %v", got, want)
	}
}

func wantContains(t *testing.T, s, sub string) {
	t.Helper()
	if !strings.Contains(s, sub) {
		t.Fatalf("%q does not contain %q", s, sub)
	}
}

func wantEqual[T comparable](t *testing.T, got, want T, what string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

func (e *env) readTokenErr() (string, error) {
	b, err := os.ReadFile(e.token)
	return string(b), err
}

// newServer serves fake and returns its URL.
func newServer(t *testing.T, fake *cftest.Server) string {
	t.Helper()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	return srv.URL
}
