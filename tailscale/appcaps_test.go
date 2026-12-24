package tailscale

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	apptypes "github.com/marvinvr/docktail/types"
)

const appCapsServeFixture = `{"Services":{"svc:web":{
	"TCP":{"443":{"HTTPS":true}},
	"Web":{"web.tail1234.ts.net:443":{"Handlers":{"/":{"Proxy":"http://172.17.0.2:8080","AcceptAppCaps":["example.com/cap/b","example.com/cap/a"]}}}}
}}}`

func TestServiceConfigChangedAppCaps(t *testing.T) {
	tests := []struct {
		name             string
		current, desired []string
		want             bool
	}{
		{name: "both unset"},
		{name: "added", desired: []string{"example.com/cap/a"}, want: true},
		{name: "removed", current: []string{"example.com/cap/a"}, want: true},
		{name: "changed", current: []string{"example.com/cap/a"}, desired: []string{"example.com/cap/b"}, want: true},
		{name: "one more", current: []string{"example.com/cap/a"}, desired: []string{"example.com/cap/a", "example.com/cap/b"}, want: true},
		{name: "other order and duplicates", current: []string{"example.com/cap/b", "example.com/cap/a", "example.com/cap/b"}, desired: []string{"example.com/cap/a", "example.com/cap/b"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			desired := redirectHTTPSService()
			desired.AcceptAppCaps = tt.desired
			current := ServiceEndpoint{
				ServiceName: "svc:web", Port: desired.Port, Protocol: "https", Path: "/",
				Destination: buildDestination(desired), AcceptAppCaps: tt.current,
			}
			if got := serviceConfigChanged(current, desired); got != tt.want {
				t.Errorf("serviceConfigChanged() = %v, want %v", got, tt.want)
			}
		})
	}
}

// Adding and removing the port-80 redirect rewrites the whole Serve config
// through the LocalAPI; the app capabilities on port 443 must survive that.
func TestHTTPRedirectKeepsAppCaps(t *testing.T) {
	dir, callsPath := fakeRedirectCLI(t, "1.106.6-tabc")
	if err := os.WriteFile(filepath.Join(dir, "serve.json"), []byte(appCapsServeFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	api, sock := startFakeLocalAPI(t, dir)
	c := NewClient(ClientConfig{SocketPath: sock})

	for i, redirect := range []bool{true, false} {
		svc := redirectHTTPSService()
		svc.AcceptAppCaps = []string{"example.com/cap/a", "example.com/cap/b"}
		svc.HTTPRedirect = redirect
		if err := c.ReconcileServices(context.Background(), []*apptypes.ContainerService{svc}); err != nil {
			t.Fatalf("redirect %v: %v", redirect, err)
		}
		if api.posts != i+1 {
			t.Fatalf("redirect %v: %d config writes, want %d", redirect, api.posts, i+1)
		}
		current, err := c.GetCurrentServices(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if got, want := current["svc:web:443"].AcceptAppCaps, []string{"example.com/cap/b", "example.com/cap/a"}; !slices.Equal(got, want) {
			t.Errorf("redirect %v: AcceptAppCaps = %v, want %v", redirect, got, want)
		}
	}
	if got := mutatingCalls(advertisementCLICalls(t, callsPath)); len(got) != 0 {
		t.Errorf("matching capabilities were applied again: %v", got)
	}
}

func TestReconcileAppCapsTailscaledVersion(t *testing.T) {
	const flag = "--accept-app-caps=example.com/cap/a"
	reconcile := func(t *testing.T, version string) (calls []string, logs string, err error) {
		t.Helper()
		dir, callsPath := fakeRedirectCLI(t, version)
		_, sock := startFakeLocalAPI(t, dir)
		buf := captureLogs(t)
		labelled := redirectHTTPSService()
		labelled.HTTPRedirect = false
		labelled.AcceptAppCaps = []string{"example.com/cap/a"}
		plain := &apptypes.ContainerService{
			ContainerName: "plain", ServiceEnabled: true, ServiceName: "plain", Port: "80",
			ServiceProtocol: "http", Protocol: "http", IPAddress: "172.17.0.3", TargetPort: "80",
		}
		err = NewClient(ClientConfig{SocketPath: sock}).ReconcileServices(context.Background(), []*apptypes.ContainerService{labelled, plain})
		return mutatingCalls(advertisementCLICalls(t, callsPath)), buf.String(), err
	}

	t.Run("supported", func(t *testing.T) {
		calls, _, err := reconcile(t, "1.92.0-tabc")
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 2 || !strings.Contains(strings.Join(calls, "\n"), flag) {
			t.Errorf("calls = %v, want both services with %s on one", calls, flag)
		}
	})

	t.Run("too old", func(t *testing.T) {
		calls, logs, err := reconcile(t, "1.90.9-tabc")
		if err == nil {
			t.Error("reconcile reported success")
		}
		if len(calls) != 1 || !strings.HasPrefix(calls[0], "serve --service=svc:plain ") {
			t.Errorf("calls = %v, want only the service without the label", calls)
		}
		if !strings.Contains(logs, "docktail.service.accept-app-caps needs tailscaled 1.92 or newer, this host runs 1.90.9-tabc") {
			t.Errorf("missing version error in logs:\n%s", logs)
		}
	})
}
