package cloud

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/events"
	"github.com/rs/zerolog"

	"github.com/marvinvr/docktail/cloud/proto"
	"github.com/marvinvr/docktail/cloudflare"
	"github.com/marvinvr/docktail/docker"
	apptypes "github.com/marvinvr/docktail/types"
)

type fakeCloudflare struct {
	status   cloudflare.Status
	outcomes []cloudflare.RouteOutcome
}

func (f *fakeCloudflare) Status() cloudflare.Status           { return f.status }
func (f *fakeCloudflare) Outcomes() []cloudflare.RouteOutcome { return f.outcomes }

// The provider package cannot import the wire contract, so its values are
// written twice.
func TestCloudflareCodesMatchWire(t *testing.T) {
	for got, want := range map[string]string{
		cloudflare.RouteBlockedDNSConflict:    proto.RouteBlockedDNSConflict,
		cloudflare.RouteBlockedDNSOtherHost:   proto.RouteBlockedDNSOtherHost,
		cloudflare.RouteBlockedDuplicateRoute: proto.RouteBlockedDuplicateRoute,
		cloudflare.RouteBlockedZoneNotVisible: proto.RouteBlockedZoneNotVisible,
		cloudflare.RouteBlockedDNSRejected:    proto.RouteBlockedDNSRejected,
		cloudflare.StateStarting:              "starting",
		cloudflare.StateOK:                    "ok",
		cloudflare.StateDegraded:              "degraded",
		cloudflare.StateError:                 "error",
	} {
		if got != want {
			t.Errorf("provider value %q, wire value %q", got, want)
		}
	}
}

func TestWireCloudflareRoutes(t *testing.T) {
	c := &Collector{cloudflare: &fakeCloudflare{outcomes: []cloudflare.RouteOutcome{
		{ContainerName: "web", Hostname: "b.example.com"},
		{ContainerName: "web", Hostname: "a.example.com", Path: "/x", Blocked: cloudflare.RouteBlockedDNSConflict},
		{ContainerName: "other", Hostname: "c.example.com"},
	}}}
	cs := &apptypes.ContainerService{ContainerName: "web", CloudflareRoutes: []apptypes.CloudflareRoute{
		{Hostname: "b.example.com"},
		{Hostname: "b.example.com"},
		{Hostname: "a.example.com", Path: "/x"},
		{Hostname: "c.example.com"},             // another container's outcome
		{Hostname: "a.example.com", Path: "/y"}, // not reconciled yet
	}}
	want := []proto.CloudflareRoute{
		{Hostname: "a.example.com", Path: "/x", State: proto.RouteBlockedDNSConflict},
		{Hostname: "b.example.com"},
	}
	if got := wireCloudflareRoutes(cs, c.cloudflareRouteStates()); !reflect.DeepEqual(got, want) {
		t.Errorf("routes = %+v, want %+v", got, want)
	}

	// Capped, and the same routes every time whatever the label order.
	many := &apptypes.ContainerService{ContainerName: "many"}
	src := &fakeCloudflare{}
	for i := 29; i >= 0; i-- {
		h := fmt.Sprintf("h%02d.example.com", i)
		many.CloudflareRoutes = append(many.CloudflareRoutes, apptypes.CloudflareRoute{Hostname: h})
		src.outcomes = append(src.outcomes, cloudflare.RouteOutcome{ContainerName: "many", Hostname: h})
	}
	got := wireCloudflareRoutes(many, (&Collector{cloudflare: src}).cloudflareRouteStates())
	if len(got) != proto.MaxCloudflareRoutesPerService || got[0].Hostname != "h00.example.com" || got[15].Hostname != "h15.example.com" {
		t.Errorf("capped routes = %+v", got)
	}
}

func TestSnapshotCloudflare(t *testing.T) {
	// Without the provider nothing about Cloudflare is on the wire.
	b, err := json.Marshal((&Collector{}).snapshot([]proto.Service{{Key: "web"}}, true))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "cloudflare") || !strings.Contains(string(b), `"full":true`) {
		t.Errorf("snapshot without the provider = %s", b)
	}

	src := &fakeCloudflare{status: cloudflare.Status{State: cloudflare.StateStarting, TunnelName: "docktail-nas-key"}}
	c := &Collector{cloudflare: src, createdAt: time.Now()}
	if s := c.snapshot(nil, true); s.Full || s.Cloudflare == nil || s.Cloudflare.State != "starting" {
		t.Errorf("a snapshot before the first reconcile = %+v", s)
	}
	// The API is down at the start: still no route known, but not forever.
	src.status.State = cloudflare.StateError
	if s := c.snapshot(nil, true); s.Full {
		t.Error("a full snapshot while no route was ever applied")
	}
	c.createdAt = time.Now().Add(-routesUnknownGrace)
	if s := c.snapshot(nil, true); !s.Full {
		t.Error("snapshots stay partial although the provider never succeeds")
	}
	c.createdAt = time.Now()

	const account, tunnel = "0123456789abcdef0123456789abcdef", "6ff42ae2-765d-4adf-8112-31c55c1551ef"
	src.status = cloudflare.Status{
		State: cloudflare.StateError, Key: "key", TunnelID: tunnel, TunnelName: "docktail-nas-key", Connections: 4, Routes: 2, LastSuccessAt: time.Now(),
		LastError:   "look up DNS record private.example.com: backend 10.0.0.5",
		PublicError: "read tunnel: cloudflare API GET /accounts/" + account + "/cfd_tunnel/" + tunnel + ": HTTP 500",
	}
	s := c.snapshot(nil, true)
	want := proto.CloudflareTunnel{
		Name: "docktail-nas-key", State: "error", Connections: 4, Routes: 2,
		LastError: "read tunnel: cloudflare API GET /accounts/<id>/cfd_tunnel/<id>: HTTP 500",
	}
	if !s.Full || *s.Cloudflare != want {
		t.Errorf("snapshot = %+v %+v", s, s.Cloudflare)
	}

	// A warning travels as a degraded state with a last_error.
	src.status = cloudflare.Status{State: cloudflare.StateDegraded, TunnelName: "home", Connections: 8, Routes: 2, LastSuccessAt: time.Now(), Warning: "two origins"}
	want = proto.CloudflareTunnel{Name: "home", State: "degraded", Connections: 8, Routes: 2, LastError: "warning: two origins"}
	if s := c.snapshot(nil, true); *s.Cloudflare != want {
		t.Errorf("snapshot with a warning = %+v", s.Cloudflare)
	}
	src.status.PublicError = strings.Repeat("x", 2*maxCloudflareErrorBytes)
	if s := c.snapshot(nil, true); !strings.HasPrefix(s.Cloudflare.LastError, "warning: two origins; x") {
		t.Errorf("long errors cut the warning off: %.60s", s.Cloudflare.LastError)
	}

	if got := wireCloudflareError(strings.Repeat("é", 2000)); len(got) > maxCloudflareErrorBytes+len("…") {
		t.Errorf("error is %d bytes", len(got))
	}
}

// dockerWith serves one running container to a docker.Client.
func dockerWith(t *testing.T, id, name, ip string, labels map[string]string) *docker.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": id, "Names": []string{"/" + name}, "Labels": labels, "State": "running"}})
		case strings.HasSuffix(r.URL.Path, "/containers/"+id+"/json"), strings.HasSuffix(r.URL.Path, "/containers/"+id[:12]+"/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": id, "Name": "/" + name, "Config": map[string]any{"Labels": labels, "Image": "nginx:1.27"},
				"State":           map[string]any{"Status": "exited"}, // no stats sample
				"HostConfig":      map[string]any{"NetworkMode": "bridge"},
				"NetworkSettings": map[string]any{"Networks": map[string]any{"bridge": map[string]any{"IPAddress": ip, "NetworkID": "n1"}}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("DOCKER_API_VERSION", "1.47")
	dc, err := docker.NewClient(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dc.Close() })
	dc.SetCloudflareEnabled(true)
	return dc
}

// A container published through Cloudflare alone is a service on both snapshot
// paths, is checked, and keeps its key when it is recreated.
func TestCloudflareOnlyService(t *testing.T) {
	backend := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(backend.Close)
	addr := strings.TrimPrefix(backend.URL, "http://")
	ip, port, _ := strings.Cut(addr, ":")
	labels := map[string]string{
		"docktail.cloudflare.enable":   "true",
		"docktail.cloudflare.hostname": "stats.example.com",
		"docktail.cloudflare.port":     port,
	}
	key := "stats:cloudflare:" + port
	src := &fakeCloudflare{
		status:   cloudflare.Status{State: cloudflare.StateOK},
		outcomes: []cloudflare.RouteOutcome{{ContainerName: "stats", Hostname: "stats.example.com"}},
	}

	for _, id := range []string{strings.Repeat("a", 64), strings.Repeat("b", 64)} {
		c := &Collector{
			docker: dockerWith(t, id, "stats", ip, labels), cloudflare: src, log: zerolog.Nop(), checker: newChecker(),
			labelWarned: map[string]string{}, prevCPU: map[string]cpuSample{}, oomSeen: map[string]time.Time{},
		}

		// An event before the first snapshot already names the service.
		attrs := map[string]string{"name": "stats"}
		for k, v := range labels {
			attrs[k] = v
		}
		ev := events.Message{Action: events.ActionStart, Actor: events.Actor{ID: id, Attributes: attrs}}
		if got := c.mapEvents(context.Background(), ev); len(got) != 1 || got[0].ServiceKey != key {
			t.Fatalf("event before the snapshot = %+v", got)
		}

		// The reconcile path: the reconciler itself lists no such container.
		c.OnReconcile(context.Background(), nil)
		fromReconcile := c.latest
		discovered, err := c.docker.GetCloudContainers(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for path, services := range map[string][]proto.Service{
			"reconcile": fromReconcile,
			"discovery": c.buildServices(context.Background(), discovered, true),
		} {
			if len(services) != 1 {
				t.Fatalf("%s: services = %+v", path, services)
			}
			s := services[0]
			if s.Key != key || s.ServiceName != "" || s.IPAddress != ip || s.TargetPort != port || s.Protocol != "http" || s.Port != "" {
				t.Errorf("%s: service = %+v", path, s)
			}
			if !reflect.DeepEqual(s.CloudflareRoutes, []proto.CloudflareRoute{{Hostname: "stats.example.com"}}) {
				t.Errorf("%s: routes = %+v", path, s.CloudflareRoutes)
			}
			if !proto.ValidServiceKey(s.Key) {
				t.Errorf("%s: invalid key %q", path, s.Key)
			}
		}

		results := c.checker.run(context.Background(), c.latest, nil)
		if len(results) != 1 || !results[0].OK || results[0].ServiceKey != key || results[0].Kind != "tcp" {
			t.Errorf("local check = %+v", results)
		}
	}
}
