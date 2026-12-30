package tailscale

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	apptypes "github.com/marvinvr/docktail/types"
)

// withFunnelRecords returns a serve config with ownership records added.
func withFunnelRecords(t *testing.T, config string, records ...string) string {
	t.Helper()
	var cfg map[string]any
	if err := json.Unmarshal([]byte(config), &cfg); err != nil {
		t.Fatal(err)
	}
	allow := childMap(cfg, "AllowFunnel")
	for _, record := range records {
		allow[record] = false
	}
	out, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func allowFunnelKeys(t *testing.T, dir string) []string {
	t.Helper()
	allow, _ := readServeFixture(t, dir)["AllowFunnel"].(map[string]any)
	keys := make([]string, 0, len(allow))
	for key := range allow {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// Record names are persisted in tailscaled, so changing them would orphan the
// funnels of every older release.
func TestFunnelRecordNameIsStable(t *testing.T) {
	record := funnelRecord("10000", "tcp", "tcp://172.17.0.5:5432")
	if record != funnelRecord("10000", "tcp", "172.17.0.5:5432") {
		t.Error("record must not depend on the scheme tailscaled strips from TCP backends")
	}
	if !isFunnelRecord(record) || strings.Count(record, ":") != 1 || extractPort(record) != "0" {
		t.Errorf("record %q must be a host with port 0", record)
	}
	for _, other := range []string{
		funnelRecord("8443", "tcp", "172.17.0.5:5432"),
		funnelRecord("10000", "tls-terminated-tcp", "172.17.0.5:5432"),
		funnelRecord("10000", "tcp", "172.17.0.6:5432"),
	} {
		if other == record {
			t.Errorf("different funnels share the record %q", record)
		}
	}
}

// The container is removed while DockTail is down: the new process has to take
// its funnel offline and leave a funnel created by hand alone.
func TestFunnelOfRemovedContainerIsGoneAfterRestart(t *testing.T) {
	const up = `{
  "TCP": {"443": {"HTTPS": true}, "8443": {"HTTPS": true}, "10000": {"TCPForward": "172.17.0.5:5432"}},
  "Web": {
    "box.tail1234.ts.net:443": {"Handlers": {"/": {"Proxy": "http://127.0.0.1:3000"}, "/api": {"Proxy": "http://172.17.0.3:80"}}},
    "box.tail1234.ts.net:8443": {"Handlers": {"/": {"Proxy": "http://127.0.0.1:4000"}}}
  },
  "AllowFunnel": {"box.tail1234.ts.net:443": true, "box.tail1234.ts.net:8443": true, "box.tail1234.ts.net:10000": true}
}`
	api := &apptypes.ContainerService{
		ContainerName: "api", FunnelEnabled: true, FunnelIPAddress: "172.17.0.3",
		FunnelTargetPort: "80", FunnelFunnelPort: "443", FunnelPath: "/api", FunnelProtocol: "https",
	}
	before, dir := fakeFunnelCLI(t, up)
	if err := before.reconcileFunnels(context.Background(), []*apptypes.ContainerService{tcpFunnelService(), api}); err != nil {
		t.Fatal(err)
	}

	after := NewClient(ClientConfig{SocketPath: before.socketPath})
	if err := after.reconcileFunnels(context.Background(), nil); err != nil {
		t.Fatal(err)
	}

	var want map[string]any
	if err := json.Unmarshal([]byte(up), &want); err != nil {
		t.Fatal(err)
	}
	delete(want["TCP"].(map[string]any), "10000")
	delete(want["AllowFunnel"].(map[string]any), "box.tail1234.ts.net:10000")
	delete(want["Web"].(map[string]any)["box.tail1234.ts.net:443"].(map[string]any)["Handlers"].(map[string]any), "/api")
	if got := readServeFixture(t, dir); !reflect.DeepEqual(got, want) {
		t.Errorf("serve config = %v\nwant %v", got, want)
	}
}

func TestRestartKeepsFunnelOfRunningContainer(t *testing.T) {
	before, dir := fakeFunnelCLI(t, tcpFunnelStatus)
	desired := []*apptypes.ContainerService{tcpFunnelService()}
	if err := before.reconcileFunnels(context.Background(), desired); err != nil {
		t.Fatal(err)
	}
	want := readServeFixture(t, dir)

	after := NewClient(ClientConfig{SocketPath: before.socketPath})
	if err := after.reconcileFunnels(context.Background(), desired); err != nil {
		t.Fatal(err)
	}
	if got := readServeFixture(t, dir); !reflect.DeepEqual(got, want) {
		t.Errorf("serve config = %v\nwant %v", got, want)
	}
	if got := countFunnelSetups(t, dir); got != 0 {
		t.Errorf("funnel was set up %d times, want 0", got)
	}
}

// Someone removed DockTail's funnel and put their own on the same port.
func TestRecordDoesNotClaimReplacedFunnel(t *testing.T) {
	stale := funnelRecord("10000", "tcp", "172.17.0.99:5432")
	c, dir := fakeFunnelCLI(t, withFunnelRecords(t, tcpFunnelStatus, stale))
	if err := c.reconcileFunnels(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if got, want := allowFunnelKeys(t, dir), []string{"box.tail1234.ts.net:10000"}; !slices.Equal(got, want) {
		t.Errorf("AllowFunnel = %v, want only the replaced funnel %v", got, want)
	}
	if _, ok := readServeFixture(t, dir)["TCP"].(map[string]any)["10000"]; !ok {
		t.Error("the funnel created by hand was removed")
	}
}

// DockTail may be killed at any moment, so the record has to exist before the
// funnel goes public, and the old one until the backend has really changed.
func TestFunnelIsRecordedBeforeSetup(t *testing.T) {
	old := funnelRecord("10000", "tcp", "172.17.0.5:5432")
	c, dir := fakeFunnelCLI(t, withFunnelRecords(t, tcpFunnelStatus, old))
	moved := tcpFunnelService()
	moved.FunnelIPAddress = "172.17.0.6"
	// Without next.json the fake funnel command fails.
	if err := c.reconcileFunnels(context.Background(), []*apptypes.ContainerService{moved}); err == nil {
		t.Fatal("expected the funnel setup to fail")
	}
	want := []string{"box.tail1234.ts.net:10000", old, funnelRecord("10000", "tcp", "172.17.0.6:5432")}
	slices.Sort(want)
	if got := allowFunnelKeys(t, dir); !slices.Equal(got, want) {
		t.Errorf("AllowFunnel = %v, want %v", got, want)
	}
}

func TestShutdownRemovesFunnelRecords(t *testing.T) {
	c, dir := fakeFunnelCLI(t, tcpFunnelStatus)
	if err := c.reconcileFunnels(context.Background(), []*apptypes.ContainerService{tcpFunnelService()}); err != nil {
		t.Fatal(err)
	}
	if err := c.CleanupAllServices(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := allowFunnelKeys(t, dir); len(got) != 0 {
		t.Errorf("AllowFunnel = %v, want it empty", got)
	}
}

func TestFunnelRecordsAreWrittenOnce(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "serve.json"), []byte(tcpFunnelStatus), 0o600); err != nil {
		t.Fatal(err)
	}
	api, sock := startFakeLocalAPI(t, dir)
	c := NewClient(ClientConfig{SocketPath: sock})
	desired := map[string]*apptypes.ContainerService{"10000": tcpFunnelService()}
	for range 3 {
		if err := c.syncFunnelRecords(context.Background(), desired); err != nil {
			t.Fatal(err)
		}
	}
	if api.posts != 1 {
		t.Errorf("serve config was written %d times, want 1", api.posts)
	}
}

// The records are synced on every reconcile, so a connection left open each
// time eventually exhausts tailscaled's file descriptors.
func TestFunnelRecordSyncClosesConnections(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "serve.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	api, sock := startFakeLocalAPI(t, dir)
	c := NewClient(ClientConfig{SocketPath: sock})
	for range 5 {
		if err := c.syncFunnelRecords(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
	}
	if api.opened.Load() == 0 {
		t.Fatal("no connection was opened")
	}
	// The server notices a closed connection asynchronously.
	deadline := time.Now().Add(5 * time.Second)
	for api.closed.Load() < api.opened.Load() {
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d connections to tailscaled were left open",
				api.opened.Load()-api.closed.Load(), api.opened.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
}
