package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/docker/docker/client"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/marvinvr/docktail/cloudflare"
)

func TestParseCloudflareLabels(t *testing.T) {
	base := func(extra map[string]string) map[string]string {
		labels := map[string]string{
			"docktail.cloudflare.enable":   "true",
			"docktail.cloudflare.hostname": "app.example.com",
			"docktail.cloudflare.port":     "80",
		}
		for k, v := range extra {
			if v == "<unset>" {
				delete(labels, k)
				continue
			}
			labels[k] = v
		}
		return labels
	}

	tests := []struct {
		name    string
		labels  map[string]string
		want    *cloudflareRouteDef // nil = no route
		problem string              // substring of the single problem, "" = none
	}{
		{name: "not enabled", labels: base(map[string]string{"docktail.cloudflare.enable": "<unset>"})},
		{name: "enable false", labels: base(map[string]string{"docktail.cloudflare.enable": "false"})},
		{
			name:   "minimal route defaults to http, all paths",
			labels: base(nil),
			want:   &cloudflareRouteDef{hostname: "app.example.com", port: "80", scheme: "http"},
		},
		{
			name:   "enable is case-insensitive",
			labels: base(map[string]string{"docktail.cloudflare.enable": "TRUE"}),
			want:   &cloudflareRouteDef{hostname: "app.example.com", port: "80", scheme: "http"},
		},
		{
			name:   "port 443 defaults to https",
			labels: base(map[string]string{"docktail.cloudflare.port": "443"}),
			want:   &cloudflareRouteDef{hostname: "app.example.com", port: "443", scheme: "https"},
		},
		{
			name:   "explicit http on port 443",
			labels: base(map[string]string{"docktail.cloudflare.port": "443", "docktail.cloudflare.protocol": "http"}),
			want:   &cloudflareRouteDef{hostname: "app.example.com", port: "443", scheme: "http"},
		},
		{
			name:   "https",
			labels: base(map[string]string{"docktail.cloudflare.protocol": "https"}),
			want:   &cloudflareRouteDef{hostname: "app.example.com", port: "80", scheme: "https"},
		},
		{
			name:   "https+insecure skips TLS verification",
			labels: base(map[string]string{"docktail.cloudflare.protocol": "HTTPS+insecure", "docktail.cloudflare.port": "8443"}),
			want:   &cloudflareRouteDef{hostname: "app.example.com", port: "8443", scheme: "https", noTLSVerify: true},
		},
		{
			name:    "tcp is not offered",
			labels:  base(map[string]string{"docktail.cloudflare.protocol": "tcp"}),
			problem: "not supported",
		},
		{
			name:   "hostname is lowercased and trimmed",
			labels: base(map[string]string{"docktail.cloudflare.hostname": " App.Example.COM "}),
			want:   &cloudflareRouteDef{hostname: "app.example.com", port: "80", scheme: "http"},
		},
		{name: "missing hostname", labels: base(map[string]string{"docktail.cloudflare.hostname": "<unset>"}), problem: "missing required label docktail.cloudflare.hostname"},
		{name: "empty hostname", labels: base(map[string]string{"docktail.cloudflare.hostname": ""}), problem: "missing required label docktail.cloudflare.hostname"},
		{name: "missing port, no fallback", labels: base(map[string]string{"docktail.cloudflare.port": "<unset>", "docktail.service.port": "80"}), problem: "no fallback"},
		{name: "hostname with scheme", labels: base(map[string]string{"docktail.cloudflare.hostname": "https://app.example.com"}), problem: "without a scheme"},
		{name: "wildcard hostname", labels: base(map[string]string{"docktail.cloudflare.hostname": "*.example.com"}), problem: "wildcard"},
		{name: "trailing dot", labels: base(map[string]string{"docktail.cloudflare.hostname": "app.example.com."}), problem: "dot"},
		{name: "hostname with port", labels: base(map[string]string{"docktail.cloudflare.hostname": "app.example.com:8080"}), problem: "without a port"},
		{name: "hostname with path", labels: base(map[string]string{"docktail.cloudflare.hostname": "app.example.com/api"}), problem: "without a port or path"},
		{name: "single label hostname", labels: base(map[string]string{"docktail.cloudflare.hostname": "localhost"}), problem: "fully qualified"},
		{name: "underscore in hostname", labels: base(map[string]string{"docktail.cloudflare.hostname": "my_app.example.com"}), problem: "valid DNS name"},
		{name: "label starting with a hyphen", labels: base(map[string]string{"docktail.cloudflare.hostname": "-app.example.com"}), problem: "valid DNS name"},
		{name: "empty DNS label", labels: base(map[string]string{"docktail.cloudflare.hostname": "app..example.com"}), problem: "valid DNS name"},
		{name: "DNS label over 63 characters", labels: base(map[string]string{"docktail.cloudflare.hostname": strings.Repeat("a", 64) + ".example.com"}), problem: "valid DNS name"},
		{name: "port 0", labels: base(map[string]string{"docktail.cloudflare.port": "0"}), problem: "out of range"},
		{name: "port 65536", labels: base(map[string]string{"docktail.cloudflare.port": "65536"}), problem: "out of range"},
		{name: "port with sign", labels: base(map[string]string{"docktail.cloudflare.port": "+80"}), problem: "not a port number"},
		{name: "port not a number", labels: base(map[string]string{"docktail.cloudflare.port": "http"}), problem: "not a port number"},
		{
			name:   "port 65535",
			labels: base(map[string]string{"docktail.cloudflare.port": "65535"}),
			want:   &cloudflareRouteDef{hostname: "app.example.com", port: "65535", scheme: "http"},
		},
		{
			name:   "path keeps its leading slash, trailing slash trimmed",
			labels: base(map[string]string{"docktail.cloudflare.path": "/api/"}),
			want:   &cloudflareRouteDef{hostname: "app.example.com", port: "80", scheme: "http", path: "/api"},
		},
		{
			name:   "path slash means all paths",
			labels: base(map[string]string{"docktail.cloudflare.path": "/"}),
			want:   &cloudflareRouteDef{hostname: "app.example.com", port: "80", scheme: "http"},
		},
		{
			name:   "empty path means all paths",
			labels: base(map[string]string{"docktail.cloudflare.path": ""}),
			want:   &cloudflareRouteDef{hostname: "app.example.com", port: "80", scheme: "http"},
		},
		{
			name:   "path with regex characters is kept literally",
			labels: base(map[string]string{"docktail.cloudflare.path": "/api.v1"}),
			want:   &cloudflareRouteDef{hostname: "app.example.com", port: "80", scheme: "http", path: "/api.v1"},
		},
		{name: "path without leading slash", labels: base(map[string]string{"docktail.cloudflare.path": "api"}), problem: "must start with /"},
		{name: "path with query", labels: base(map[string]string{"docktail.cloudflare.path": "/api?x=1"}), problem: "plain path"},
		{
			name:    "enable alone is no route and no problem (warned by the caller)",
			labels:  map[string]string{"docktail.cloudflare.enable": "true"},
			problem: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defs, problems := parseCloudflareRoutes(tt.labels)
			if tt.problem == "" && len(problems) != 0 {
				t.Fatalf("unexpected problems: %v", problems)
			}
			if tt.problem != "" {
				if len(problems) != 1 || !strings.Contains(problems[0].err.Error(), tt.problem) {
					t.Fatalf("problems = %v, want one containing %q", problems, tt.problem)
				}
				if len(defs) != 0 {
					t.Fatalf("a route with a problem was kept: %+v", defs)
				}
				return
			}
			if tt.want == nil {
				if len(defs) != 0 {
					t.Fatalf("defs = %+v, want none", defs)
				}
				return
			}
			if len(defs) != 1 {
				t.Fatalf("defs = %+v, want one", defs)
			}
			got := defs[0]
			got.label = ""
			if got != *tt.want {
				t.Fatalf("def = %+v, want %+v", got, *tt.want)
			}
		})
	}
}

func TestParseCloudflareNumbered(t *testing.T) {
	labels := map[string]string{
		"docktail.cloudflare.enable":   "true",
		"docktail.cloudflare.hostname": "app.example.com",
		"docktail.cloudflare.port":     "80",
		// Non-contiguous indices, each independent.
		"docktail.cloudflare.1.hostname": "admin.example.com",
		"docktail.cloudflare.1.port":     "8080",
		"docktail.cloudflare.1.path":     "/admin",
		"docktail.cloudflare.5.hostname": "api.example.org",
		"docktail.cloudflare.5.port":     "443",
		// A bad index skips only itself.
		"docktail.cloudflare.3.hostname": "*.example.com",
		"docktail.cloudflare.3.port":     "80",
		// An index without a port is incomplete.
		"docktail.cloudflare.7.hostname": "seven.example.com",
		// Unknown fields are not a numbered route.
		"docktail.cloudflare.9.unknown": "x",
	}
	defs, problems := parseCloudflareRoutes(labels)

	want := []cloudflareRouteDef{
		{label: "docktail.cloudflare", hostname: "app.example.com", port: "80", scheme: "http"},
		{label: "docktail.cloudflare.1", hostname: "admin.example.com", port: "8080", scheme: "http", path: "/admin"},
		{label: "docktail.cloudflare.5", hostname: "api.example.org", port: "443", scheme: "https"},
	}
	if len(defs) != len(want) {
		t.Fatalf("defs = %+v, want %+v", defs, want)
	}
	for i := range want {
		if defs[i] != want[i] {
			t.Errorf("defs[%d] = %+v, want %+v", i, defs[i], want[i])
		}
	}
	if len(problems) != 2 {
		t.Fatalf("problems = %v, want 2", problems)
	}
	if problems[0].label != "docktail.cloudflare.3" || !strings.Contains(problems[0].err.Error(), "wildcard") {
		t.Errorf("problem[0] = %v", problems[0])
	}
	if problems[1].label != "docktail.cloudflare.7" || !strings.Contains(problems[1].err.Error(), "docktail.cloudflare.7.port") {
		t.Errorf("problem[1] = %v", problems[1])
	}

	// Numbered routes alone, no unnumbered one.
	defs, problems = parseCloudflareRoutes(map[string]string{
		"docktail.cloudflare.enable":     "true",
		"docktail.cloudflare.2.hostname": "two.example.com",
		"docktail.cloudflare.2.port":     "3000",
	})
	if len(problems) != 0 || len(defs) != 1 || defs[0].hostname != "two.example.com" {
		t.Fatalf("numbered only: defs %+v problems %v", defs, problems)
	}

	// enable gates the numbered form too.
	defs, problems = parseCloudflareRoutes(map[string]string{
		"docktail.cloudflare.1.hostname": "one.example.com",
		"docktail.cloudflare.1.port":     "80",
	})
	if len(defs) != 0 || len(problems) != 0 {
		t.Fatalf("numbered without enable: defs %+v problems %v", defs, problems)
	}
}

// fakeContainer is one container served by fakeDocker.
type fakeContainer struct {
	id      string
	name    string
	labels  map[string]string
	inspect string // raw inspect JSON; "" = built from the fields
	status  int    // inspect status code; 0 = 200
	state   string // "" = running
}

// fakeDocker serves the slice of the Docker API the label code uses.
type fakeDocker struct {
	mu         sync.Mutex
	containers []fakeContainer
	listFails  bool
}

func (f *fakeDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	path := strings.TrimPrefix(r.URL.Path, "/v1.47")
	if path == "/containers/json" {
		if f.listFails {
			http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
			return
		}
		var out []map[string]any
		for _, c := range f.containers {
			state := c.state
			if state == "" {
				state = "running"
			} else if state != "running" && r.URL.Query().Get("all") != "1" {
				continue // as Docker does without all=1
			}
			out = append(out, map[string]any{"Id": c.id, "Names": []string{"/" + c.name}, "Labels": c.labels, "State": state})
		}
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	for _, c := range f.containers {
		if path != "/containers/"+c.id+"/json" {
			continue
		}
		if c.status != 0 {
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, `{"message":"inspect failed"}`)
			return
		}
		if c.inspect != "" {
			_, _ = io.WriteString(w, c.inspect)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id":         c.id,
			"Name":       "/" + c.name,
			"Config":     map[string]any{"Labels": c.labels},
			"HostConfig": map[string]any{"NetworkMode": "bridge"},
			"NetworkSettings": map[string]any{
				"Networks": map[string]any{"bridge": map[string]any{"IPAddress": "127.0.0.1", "NetworkID": "n1"}},
			},
		})
		return
	}
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, `{"message":"No such container"}`)
}

func newFakeDockerClient(t *testing.T, f *fakeDocker) *Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	cli, err := client.NewClientWithOpts(client.WithHost(srv.URL), client.WithVersion("1.47"))
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{cli: cli, defaultTags: []string{"tag:container"}}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// captureLogs swaps the global logger for one that records every line.
type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logCapture) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logCapture) count(substr string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.buf.String(), substr)
}

func captureLogs(t *testing.T) *logCapture {
	t.Helper()
	logs := &logCapture{}
	previous := log.Logger
	log.Logger = zerolog.New(logs)
	t.Cleanup(func() { log.Logger = previous })
	return logs
}

const (
	idA = "aaaaaaaaaaaa0000000000000000000000000000000000000000000000000000"
	idB = "bbbbbbbbbbbb0000000000000000000000000000000000000000000000000000"
	idC = "cccccccccccc0000000000000000000000000000000000000000000000000000"
)

func TestCloudNamespaceTypoWarning(t *testing.T) {
	f := &fakeDocker{containers: []fakeContainer{
		{id: idA, name: "typo-host", labels: map[string]string{"docktail.cloud.hostname": "app.example.com", "docktail.cloud.enable": "true"}},
		{id: idB, name: "typo-enable", labels: map[string]string{"docktail.cloud.enable": "true"}},
		{id: idC, name: "fine", labels: map[string]string{"docktail.cloud.logs": "off"}},
	}}
	c := newFakeDockerClient(t, f)
	logs := captureLogs(t)
	ctx := context.Background()

	// Regardless of the provider state, once per container ID.
	for _, enabled := range []bool{false, true} {
		c.SetCloudflareEnabled(enabled)
		for range 3 {
			if _, err := c.GetEnabledContainers(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := logs.count("did you mean docktail.cloudflare."); got != 2 {
		t.Fatalf("typo warnings = %d, want 2 (one per container):\n%s", got, logs.buf.String())
	}
	if logs.count("did you mean docktail.cloudflare.hostname") != 1 || logs.count("did you mean docktail.cloudflare.enable") != 1 {
		t.Fatalf("typo warnings name the wrong label:\n%s", logs.buf.String())
	}

	// A recreated container (new ID) is warned again.
	f.mu.Lock()
	f.containers[1].id = "dddddddddddd0000000000000000000000000000000000000000000000000000"
	f.mu.Unlock()
	if _, err := c.GetEnabledContainers(ctx); err != nil {
		t.Fatal(err)
	}
	if got := logs.count("did you mean docktail.cloudflare."); got != 3 {
		t.Fatalf("typo warnings after recreation = %d, want 3", got)
	}
}

func TestCloudflareLabelsWithoutToken(t *testing.T) {
	cf := map[string]string{
		"docktail.cloudflare.enable":   "true",
		"docktail.cloudflare.hostname": "app.example.com",
		"docktail.cloudflare.port":     "80",
	}
	f := &fakeDocker{containers: []fakeContainer{
		{id: idA, name: "one", labels: cf},
		{id: idB, name: "two", labels: cf},
		{id: idC, name: "plain", labels: map[string]string{"docktail.cloudflare.hostname": "x.example.com"}}, // not enabled
	}}
	c := newFakeDockerClient(t, f)
	logs := captureLogs(t)
	ctx := context.Background()
	const msg = "provider is off (CLOUDFLARE_API_TOKEN is not set)"

	c.SetCloudflareEnabled(false)
	c.SetCloudflareOffReason("CLOUDFLARE_API_TOKEN is not set")
	for range 3 {
		if _, err := c.GetEnabledContainers(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := logs.count(msg); got != 2 {
		t.Fatalf("warnings = %d, want 2 (one per labelled container):\n%s", got, logs.buf.String())
	}

	// Off for another reason: the warning names that reason, not the token.
	cArm := newFakeDockerClient(t, f)
	cArm.SetCloudflareOffReason("Cloudflare Tunnel needs amd64 or arm64")
	if _, err := cArm.GetEnabledContainers(ctx); err != nil {
		t.Fatal(err)
	}
	if got := logs.count("provider is off (Cloudflare Tunnel needs amd64 or arm64)"); got != 2 || logs.count(msg) != 2 {
		t.Fatalf("off-reason warnings = %d:\n%s", got, logs.buf.String())
	}

	// With the provider on, nothing is said about the token.
	c2 := newFakeDockerClient(t, f)
	c2.SetCloudflareEnabled(true)
	if _, err := c2.GetEnabledContainers(ctx); err != nil {
		t.Fatal(err)
	}
	if got := logs.count(msg); got != 2 {
		t.Fatalf("provider on still warned: %d", got)
	}
}

func TestCloudflareLabelErrorKeepsTailscaleService(t *testing.T) {
	f := &fakeDocker{containers: []fakeContainer{{
		id:   idA,
		name: "both",
		labels: map[string]string{
			"docktail.service.enable":      "true",
			"docktail.service.name":        "web",
			"docktail.service.port":        "80",
			"docktail.cloudflare.enable":   "true",
			"docktail.cloudflare.hostname": "https://bad.example.com",
			"docktail.cloudflare.port":     "nope",
		},
	}}}
	c := newFakeDockerClient(t, f)
	c.SetCloudflareEnabled(true)
	logs := captureLogs(t)
	ctx := context.Background()

	services, err := c.GetEnabledContainers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(services) != 1 || services[0].ServiceName != "web" || services[0].IPAddress != "127.0.0.1" {
		t.Fatalf("Tailscale service lost to a Cloudflare label error: %+v", services)
	}

	routes, err := c.GetCloudflareRoutes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 0 {
		t.Fatalf("routes = %+v, want none", routes)
	}
	if logs.count("Invalid Cloudflare route") != 1 {
		t.Fatalf("missing route warning:\n%s", logs.buf.String())
	}
	// The same problem is not repeated on the next reconcile.
	if _, err := c.GetCloudflareRoutes(ctx); err != nil {
		t.Fatal(err)
	}
	if logs.count("Invalid Cloudflare route") != 1 {
		t.Fatalf("route warning repeated:\n%s", logs.buf.String())
	}
}

func TestGetCloudflareRoutes(t *testing.T) {
	published := `{"Id":"` + idB + `","Name":"/published","Config":{},
		"HostConfig":{"NetworkMode":"bridge","PortBindings":{"8443/tcp":[{"HostIp":"","HostPort":"18443"}]}},
		"NetworkSettings":{"Ports":{"8443/tcp":[{"HostIp":"0.0.0.0","HostPort":"18443"}]},"Networks":{"bridge":{"IPAddress":"172.17.0.9"}}}}`
	hostNet := `{"Id":"` + idC + `","Name":"/hostnet","Config":{},"HostConfig":{"NetworkMode":"host"},"NetworkSettings":{"Networks":{}}}`
	f := &fakeDocker{containers: []fakeContainer{
		{id: idA, name: "web", labels: map[string]string{
			"docktail.cloudflare.enable":     "true",
			"docktail.cloudflare.hostname":   "App.example.com",
			"docktail.cloudflare.port":       "80",
			"docktail.cloudflare.1.hostname": "api.example.com",
			"docktail.cloudflare.1.port":     "9000",
			"docktail.cloudflare.1.path":     "/v1/",
		}},
		{id: idB, name: "published", inspect: published, labels: map[string]string{
			"docktail.service.direct":      "false",
			"docktail.cloudflare.enable":   "true",
			"docktail.cloudflare.hostname": "secure.example.com",
			"docktail.cloudflare.port":     "8443",
			"docktail.cloudflare.protocol": "https+insecure",
		}},
		{id: idC, name: "hostnet", inspect: hostNet, labels: map[string]string{
			"docktail.cloudflare.enable":   "true",
			"docktail.cloudflare.hostname": "host.example.com",
			"docktail.cloud.ignore":        "true",
			"docktail.cloudflare.port":     "443",
			"docktail.cloudflare.address":  "192.168.1.20",
		}},
		{id: "eeeeeeeeeeee0000000000000000000000000000000000000000000000000000", name: "tailscale-only", labels: map[string]string{
			"docktail.service.enable": "true", "docktail.service.name": "x", "docktail.service.port": "80",
		}},
	}}
	c := newFakeDockerClient(t, f)
	c.SetCloudflareEnabled(true)
	captureLogs(t)
	ctx := context.Background()

	routes, err := c.GetCloudflareRoutes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []cloudflare.Route{
		{ContainerID: idA[:12], ContainerName: "web", Hostname: "app.example.com", Service: "http://127.0.0.1:80"},
		{ContainerID: idA[:12], ContainerName: "web", Hostname: "api.example.com", Path: "/v1", Service: "http://127.0.0.1:9000"},
		{ContainerID: idB[:12], ContainerName: "published", Hostname: "secure.example.com", Service: "https://127.0.0.1:18443", NoTLSVerify: true},
		{ContainerID: idC[:12], ContainerName: "hostnet", Hostname: "host.example.com", Service: "https://192.168.1.20:443", CloudIgnored: true},
	}
	if len(routes) != len(want) {
		t.Fatalf("routes = %+v, want %+v", routes, want)
	}
	for i := range want {
		if routes[i] != want[i] {
			t.Errorf("routes[%d] = %+v, want %+v", i, routes[i], want[i])
		}
	}

	// A container that vanished between list and inspect is skipped.
	f.mu.Lock()
	f.containers[0].status = http.StatusNotFound
	f.mu.Unlock()
	routes, err = c.GetCloudflareRoutes(ctx)
	if err != nil || len(routes) != 2 {
		t.Fatalf("vanished container: routes %+v err %v, want 2 routes", routes, err)
	}

	// Any other inspect failure fails the whole listing: a partial list would
	// read as removed routes.
	f.mu.Lock()
	f.containers[0].status = http.StatusInternalServerError
	f.mu.Unlock()
	if routes, err := c.GetCloudflareRoutes(ctx); err == nil {
		t.Fatalf("inspect failure returned routes %+v and no error", routes)
	}

	f.mu.Lock()
	f.listFails = true
	f.mu.Unlock()
	if _, err := c.GetCloudflareRoutes(ctx); err == nil {
		t.Fatal("list failure returned no error")
	}
}

func TestHostIdentity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ID":"engine-1","Name":"nas"}`)
	}))
	t.Cleanup(srv.Close)
	cli, err := client.NewClientWithOpts(client.WithHost(srv.URL), client.WithVersion("1.47"))
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{cli: cli}
	id, name, err := c.HostIdentity(context.Background())
	if err != nil || id != "engine-1" || name != "nas" {
		t.Fatalf("HostIdentity = %q %q %v", id, name, err)
	}
}
