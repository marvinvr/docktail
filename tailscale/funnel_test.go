package tailscale

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	apptypes "github.com/marvinvr/docktail/types"
)

// The fixtures follow what tailscaled 1.104 prints for ipn.ServeConfig: empty
// fields are omitted and Web/AllowFunnel are keyed by "host:port".
const (
	tcpFunnelStatus = `{
  "TCP": {"10000": {"TCPForward": "172.17.0.5:5432"}},
  "AllowFunnel": {"box.tail1234.ts.net:10000": true}
}`
	tlsTerminatedFunnelStatus = `{
  "TCP": {"8443": {"TCPForward": "172.17.0.5:5432", "TerminateTLS": "box.tail1234.ts.net"}},
  "AllowFunnel": {"box.tail1234.ts.net:8443": true}
}`
	// Two HTTPS funnels sharing 443, a TCP funnel, tailnet-only node endpoints,
	// a Service and a foreground session.
	mixedFunnelStatus = `{
  "TCP": {
    "443": {"HTTPS": true},
    "8080": {"HTTP": true},
    "2222": {"TCPForward": "127.0.0.1:22", "ProxyProtocol": 2},
    "10000": {"TCPForward": "172.17.0.5:5432"}
  },
  "Web": {
    "box.tail1234.ts.net:443": {"Handlers": {
      "/": {"Proxy": "http://172.17.0.2:80"},
      "/api": {"Proxy": "http://172.17.0.3:80"},
      "/files": {"Path": "/srv/files"}
    }},
    "box.tail1234.ts.net:8080": {"Handlers": {"/": {"Proxy": "http://127.0.0.1:9000"}}}
  },
  "Services": {
    "svc:web": {
      "TCP": {"443": {"HTTPS": true}},
      "Web": {"web.tail1234.ts.net:443": {"Handlers": {"/": {"Proxy": "http://172.17.0.2:80"}}}}
    }
  },
  "AllowFunnel": {
    "box.tail1234.ts.net:443": true,
    "box.tail1234.ts.net:10000": true
  },
  "Foreground": {"abc": {"TCP": {"8443": {"HTTPS": true}}, "AllowFunnel": {"box.tail1234.ts.net:8443": true}}}
}`
)

func TestParseFunnelStatus(t *testing.T) {
	tests := []struct {
		name   string
		status string
		want   map[string]CurrentFunnel
	}{
		{"tcp", tcpFunnelStatus, map[string]CurrentFunnel{
			"10000": {PublicPort: "10000", Protocol: "tcp", Destination: "172.17.0.5:5432"},
		}},
		{"tls-terminated tcp", tlsTerminatedFunnelStatus, map[string]CurrentFunnel{
			"8443": {PublicPort: "8443", Protocol: "tls-terminated-tcp", Destination: "172.17.0.5:5432"},
		}},
		{"mixed", mixedFunnelStatus, map[string]CurrentFunnel{
			"443|/":    {PublicPort: "443", Path: "/", Protocol: "https", Destination: "http://172.17.0.2:80"},
			"443|/api": {PublicPort: "443", Path: "/api", Protocol: "https", Destination: "http://172.17.0.3:80"},
			"10000":    {PublicPort: "10000", Protocol: "tcp", Destination: "172.17.0.5:5432"},
		}},
		{"funnel turned off", `{"TCP":{"10000":{"TCPForward":"127.0.0.1:1"}},"AllowFunnel":{"box.tail1234.ts.net:10000":false}}`, map[string]CurrentFunnel{}},
		{"allowed but not serving", `{"AllowFunnel":{"box.tail1234.ts.net:10000":true}}`, map[string]CurrentFunnel{}},
		{"empty", `{}`, map[string]CurrentFunnel{}},
		{"null", `null`, map[string]CurrentFunnel{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var status FunnelStatus
			if err := json.Unmarshal([]byte(tt.status), &status); err != nil {
				t.Fatal(err)
			}
			if got := parseFunnelStatus(status); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parseFunnelStatus() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// fakeFunnelCLI installs a fake tailscale CLI that shares its serve config with
// the fake LocalAPI. A funnel command puts $FAKE_TS_DIR/next.json live.
func fakeFunnelCLI(t *testing.T, serveConfig string) (c *Client, dir string) {
	t.Helper()
	dir = t.TempDir()
	writeFunnelFixture(t, dir, "serve.json", serveConfig)
	writeFunnelFixture(t, dir, "calls", "")
	const script = `#!/bin/sh
printf '%s\n' "$*" >> "$FAKE_TS_DIR/calls"
case "$*" in
  version) printf '1.104.4\n' ;;
  'funnel status --json'|'serve status --json')
    echo 'Warning: client version "1.104.4" != tailscaled server version "1.102.0" {x}' >&2
    if [ -f "$FAKE_TS_DIR/garbage" ]; then cat "$FAKE_TS_DIR/garbage"; else cat "$FAKE_TS_DIR/serve.json"; fi
    ;;
  'status --json') printf '{"Version":"1.104.4"}\n' ;;
  'debug prefs') printf '{"AdvertiseServices":["svc:web"]}\n' ;;
  'funnel --bg '*) cp "$FAKE_TS_DIR/next.json" "$FAKE_TS_DIR/serve.json" ;;
  'serve --service=svc:broken '*) echo 'boom' >&2; exit 1 ;;
  'serve drain '*|'serve clear '*) ;;
  *) echo "Unexpected fake tailscale command: $*" >&2; exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "tailscale"), []byte(script), 0o700); err != nil { //nolint:gosec // G306: the fake CLI in t.TempDir must be owner-executable.
		t.Fatal(err)
	}
	t.Setenv("FAKE_TS_DIR", dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	_, sock := startFakeLocalAPI(t, dir)
	return NewClient(ClientConfig{SocketPath: sock}), dir
}

func writeFunnelFixture(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func tcpFunnelService() *apptypes.ContainerService {
	return &apptypes.ContainerService{
		ContainerName: "db", FunnelEnabled: true, FunnelIPAddress: "172.17.0.5",
		FunnelTargetPort: "5432", FunnelFunnelPort: "10000", FunnelProtocol: "tcp",
	}
}

func managedKeys(c *Client) []string {
	return slices.Sorted(maps.Keys(c.managedFunnels))
}

func countFunnelSetups(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	for _, call := range advertisementCLICalls(t, filepath.Join(dir, "calls")) {
		if strings.HasPrefix(call, "funnel --bg ") {
			n++
		}
	}
	return n
}

func TestTCPFunnelLifecycle(t *testing.T) {
	for _, protocol := range []string{"tcp", "tls-terminated-tcp"} {
		t.Run(protocol, func(t *testing.T) {
			c, dir := fakeFunnelCLI(t, `{}`)
			svc := tcpFunnelService()
			svc.FunnelProtocol = protocol
			next := tcpFunnelStatus
			if protocol == "tls-terminated-tcp" {
				svc.FunnelFunnelPort = "8443"
				next = tlsTerminatedFunnelStatus
			}
			writeFunnelFixture(t, dir, "next.json", next)

			// Several cycles set the funnel up once and then leave it alone.
			for range 3 {
				if err := c.reconcileFunnels(context.Background(), []*apptypes.ContainerService{svc}); err != nil {
					t.Fatalf("reconcile: %v", err)
				}
			}
			if got := countFunnelSetups(t, dir); got != 1 {
				t.Errorf("funnel was set up %d times, want 1", got)
			}

			// The container stops.
			if err := c.reconcileFunnels(context.Background(), nil); err != nil {
				t.Fatalf("reconcile after stop: %v", err)
			}
			cfg := readServeFixture(t, dir)
			if tcp, _ := cfg["TCP"].(map[string]any); len(tcp) != 0 {
				t.Errorf("TCP handler left behind: %v", tcp)
			}
			if allow, _ := cfg["AllowFunnel"].(map[string]any); len(allow) != 0 {
				t.Errorf("port is still public: %v", allow)
			}
			if got := managedKeys(c); len(got) != 0 {
				t.Errorf("managed funnels = %v, want none", got)
			}
		})
	}
}

func TestStaleFunnelRemovalLeavesOthersAlone(t *testing.T) {
	c, dir := fakeFunnelCLI(t, mixedFunnelStatus)
	want := readServeFixture(t, dir)
	delete(want["TCP"].(map[string]any), "10000")
	delete(want["AllowFunnel"].(map[string]any), "box.tail1234.ts.net:10000")
	delete(want["Web"].(map[string]any)["box.tail1234.ts.net:443"].(map[string]any)["Handlers"].(map[string]any), "/api")

	// 443|/ is someone else's funnel; it must not block the cleanup either.
	c.managedFunnels = map[string]struct{}{"10000": {}, "443|/api": {}}
	if err := c.reconcileFunnels(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if got := readServeFixture(t, dir); !reflect.DeepEqual(got, want) {
		t.Errorf("serve config = %v\nwant %v", got, want)
	}
}

func TestRemoveFunnelFromConfig(t *testing.T) {
	tests := []struct {
		name, config, key, want string
	}{
		{
			"last https path closes the port",
			`{"TCP":{"443":{"HTTPS":true}},"Web":{"b:443":{"Handlers":{"/":{"Proxy":"http://x"}}}},"AllowFunnel":{"b:443":true}}`,
			"443|/", `{"TCP":{},"Web":{},"AllowFunnel":{}}`,
		},
		{"tailnet-only port", `{"TCP":{"10000":{"TCPForward":"x:1"}}}`, "10000", `{"TCP":{"10000":{"TCPForward":"x:1"}}}`},
		{
			"port taken over by a web funnel",
			`{"TCP":{"443":{"HTTPS":true}},"Web":{"b:443":{"Handlers":{"/":{"Proxy":"http://x"}}}},"AllowFunnel":{"b:443":true}}`,
			"443", `{"TCP":{"443":{"HTTPS":true}},"Web":{"b:443":{"Handlers":{"/":{"Proxy":"http://x"}}}},"AllowFunnel":{"b:443":true}}`,
		},
		{"leftover permission", `{"AllowFunnel":{"b:10000":true}}`, "10000", `{"AllowFunnel":{}}`},
		{"already gone", `{}`, "10000", `{}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cfg, want map[string]any
			if err := json.Unmarshal([]byte(tt.config), &cfg); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(tt.want), &want); err != nil {
				t.Fatal(err)
			}
			changed := removeFunnelFromConfig(cfg, tt.key)
			if !reflect.DeepEqual(cfg, want) {
				t.Errorf("config = %v, want %v", cfg, want)
			}
			if wantChanged := tt.config != tt.want; changed != wantChanged {
				t.Errorf("changed = %v, want %v", changed, wantChanged)
			}
		})
	}
}

func TestUnreadableStatusStillRemovesStaleFunnels(t *testing.T) {
	c, dir := fakeFunnelCLI(t, tcpFunnelStatus)
	writeFunnelFixture(t, dir, "garbage", `{"TCP":{"10000":["new shape"]}}`)
	c.managedFunnels = map[string]struct{}{"10000": {}}

	err := c.reconcileFunnels(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "parse") {
		t.Errorf("error = %v, want the parse error reported", err)
	}
	if allow, _ := readServeFixture(t, dir)["AllowFunnel"].(map[string]any); len(allow) != 0 {
		t.Errorf("port is still public: %v", allow)
	}
}

// A funnel that came up but could not be verified may be public, so it has to
// be removed with its container like any other.
func TestUnverifiedFunnelStaysManaged(t *testing.T) {
	c, dir := fakeFunnelCLI(t, `{}`)
	writeFunnelFixture(t, dir, "next.json", tcpFunnelStatus)
	writeFunnelFixture(t, dir, "garbage", `not json`)
	if err := c.reconcileFunnels(context.Background(), []*apptypes.ContainerService{tcpFunnelService()}); err == nil {
		t.Error("expected an error for an unreadable status")
	}
	if got := managedKeys(c); !slices.Equal(got, []string{"10000"}) {
		t.Errorf("managed funnels = %v, want [10000]", got)
	}
}

func TestFailedFunnelRemovalIsRetried(t *testing.T) {
	c, _ := fakeFunnelCLI(t, tcpFunnelStatus)
	c.managedFunnels = map[string]struct{}{"10000": {}}
	sock := c.socketPath
	c.socketPath = filepath.Join(t.TempDir(), "gone.sock")
	if err := c.reconcileFunnels(context.Background(), nil); err == nil {
		t.Error("a failed removal must be reported")
	}
	if got := managedKeys(c); !slices.Equal(got, []string{"10000"}) {
		t.Fatalf("managed funnels = %v, want [10000]", got)
	}
	c.socketPath = sock
	if err := c.reconcileFunnels(context.Background(), nil); err != nil {
		t.Errorf("retry: %v", err)
	}
	if got := managedKeys(c); len(got) != 0 {
		t.Errorf("managed funnels = %v, want none", got)
	}
}

func TestFailingServiceDoesNotKeepFunnelPublic(t *testing.T) {
	c, dir := fakeFunnelCLI(t, tcpFunnelStatus)
	c.managedFunnels = map[string]struct{}{"10000": {}}
	err := c.ReconcileServices(context.Background(), []*apptypes.ContainerService{{
		ContainerName: "broken", ServiceEnabled: true, ServiceName: "broken", Port: "80",
		ServiceProtocol: "http", Protocol: "http", IPAddress: "172.17.0.9", TargetPort: "80",
	}})
	if err == nil || !strings.Contains(err.Error(), "failed to add 1 services") {
		t.Errorf("error = %v, want the failed service reported", err)
	}
	if allow, _ := readServeFixture(t, dir)["AllowFunnel"].(map[string]any); len(allow) != 0 {
		t.Errorf("port is still public: %v", allow)
	}
}

func TestCleanupRemovesOnlyManagedFunnels(t *testing.T) {
	c, dir := fakeFunnelCLI(t, mixedFunnelStatus)
	c.managedFunnels = map[string]struct{}{"10000": {}}
	if err := c.CleanupAllServices(context.Background()); err != nil {
		t.Fatal(err)
	}
	allow := readServeFixture(t, dir)["AllowFunnel"].(map[string]any)
	if len(allow) != 1 || allow["box.tail1234.ts.net:443"] != true {
		t.Errorf("AllowFunnel = %v, want only the unmanaged 443", allow)
	}
}

func TestUnreadableServeStatusIsAnError(t *testing.T) {
	c, dir := fakeFunnelCLI(t, `{}`)
	writeFunnelFixture(t, dir, "garbage", `{"Services":["new shape"]}`)
	if _, err := c.GetCurrentServices(context.Background()); err == nil {
		t.Error("GetCurrentServices must not report an unreadable status as no services")
	}
	if err := c.ReconcileServices(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "stale services not removed") {
		t.Errorf("reconcile error = %v, want the skipped removals reported", err)
	}
}
