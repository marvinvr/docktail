package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/docker/go-connections/nat"
)

// portBindings builds bindings from host address and host port pairs.
func portBindings(pairs ...string) []nat.PortBinding {
	var out []nat.PortBinding
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, nat.PortBinding{HostIP: pairs[i], HostPort: pairs[i+1]})
	}
	return out
}

func publishedContainer(bound nat.PortMap) container.InspectResponse {
	settings := &container.NetworkSettings{}
	settings.Ports = bound
	return container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{
			Name: "/app",
			HostConfig: &container.HostConfig{
				// What was asked for does not count, only what is bound.
				PortBindings: nat.PortMap{"80/tcp": portBindings("", "1234")},
			},
		},
		Config:          &container.Config{},
		NetworkSettings: settings,
	}
}

// A port published on one address must never be looked for on 127.0.0.1, where
// an unrelated program may listen.
func TestResolveDestPortPublishedBinding(t *testing.T) {
	for name, tc := range map[string]struct {
		bindings []nat.PortBinding
		ip, port string // "" = refused
	}{
		"wildcard":               {portBindings("0.0.0.0", "8080"), "127.0.0.1", "8080"},
		"wildcard v4 and v6":     {portBindings("::", "8081", "0.0.0.0", "8080"), "127.0.0.1", "8080"},
		"no address":             {portBindings("", "8080"), "127.0.0.1", "8080"},
		"loopback":               {portBindings("127.0.0.1", "8080"), "127.0.0.1", "8080"},
		"other loopback":         {portBindings("127.0.0.2", "8080"), "127.0.0.2", "8080"},
		"LAN address":            {portBindings("192.168.1.20", "8080"), "192.168.1.20", "8080"},
		"LAN and loopback":       {portBindings("192.168.1.20", "8080", "127.0.0.1", "9090"), "127.0.0.1", "9090"},
		"LAN and v6":             {portBindings("fd00::5", "8081", "192.168.1.20", "8080"), "192.168.1.20", "8080"},
		"v6 wildcard only":       {portBindings("::", "8080"), "", ""},
		"v6 loopback only":       {portBindings("::1", "8080"), "", ""},
		"v6 address only":        {portBindings("fd00::5", "8080"), "", ""},
		"unreadable address":     {portBindings("nonsense", "8080"), "", ""},
		"no host port":           {portBindings("0.0.0.0", ""), "", ""},
		"host port zero":         {portBindings("0.0.0.0", "0"), "", ""},
		"exposed, not published": {nil, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			cctx := &containerCtx{containerName: "app", inspect: publishedContainer(nat.PortMap{"80/tcp": tc.bindings})}
			ip, port, err := (&Client{}).resolveDestPort(cctx, "80")
			if (err != nil) != (tc.ip == "") || ip != tc.ip || port != tc.port {
				t.Fatalf("got %q %q %v, want %q %q", ip, port, err, tc.ip, tc.port)
			}
		})
	}

	t.Run("no network settings", func(t *testing.T) {
		cctx := &containerCtx{containerName: "app"}
		if ip, port, err := (&Client{}).resolveDestPort(cctx, "80"); err == nil {
			t.Fatalf("got %q %q, want an error", ip, port)
		}
	})

	t.Run("host network ignores bindings", func(t *testing.T) {
		cctx := &containerCtx{containerName: "app", isHostNetwork: true,
			inspect: publishedContainer(nat.PortMap{"80/tcp": portBindings("192.168.1.20", "8080")})}
		ip, port, err := (&Client{}).resolveDestPort(cctx, "80")
		if err != nil || ip != "127.0.0.1" || port != "80" {
			t.Fatalf("got %q %q %v", ip, port, err)
		}
	})
}

// The service, its indexed services and the Funnel each use the binding of their
// own port, address included.
func TestParseContainerPublishedAddresses(t *testing.T) {
	const id = "0123456789abcdef"
	inspect := publishedContainer(nat.PortMap{
		"80/tcp": portBindings("0.0.0.0", "8080"),
		"81/tcp": portBindings("192.168.1.20", "8081"),
		"82/tcp": portBindings("192.168.1.21", "8082"),
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/containers/"+id+"/json") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(inspect)
	}))
	t.Cleanup(srv.Close)
	cli, err := client.NewClientWithOpts(client.WithHost(srv.URL), client.WithVersion("1.47"))
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{cli: cli}
	t.Cleanup(func() { _ = c.Close() })

	services, err := c.parseContainer(context.Background(), id, map[string]string{
		"docktail.service.enable":         "true",
		"docktail.service.name":           "app",
		"docktail.service.port":           "80",
		"docktail.service.direct":         "false",
		"docktail.service.1.name":         "admin",
		"docktail.service.1.port":         "81",
		"docktail.service.1.service-port": "80",
		"docktail.funnel.enable":          "true",
		"docktail.funnel.port":            "82",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(services) != 2 {
		t.Fatalf("got %d services, want 2", len(services))
	}
	app, admin := services[0], services[1]
	if app.IPAddress != "127.0.0.1" || app.TargetPort != "8080" {
		t.Errorf("service backend = %s:%s", app.IPAddress, app.TargetPort)
	}
	if admin.IPAddress != "192.168.1.20" || admin.TargetPort != "8081" {
		t.Errorf("indexed service backend = %s:%s", admin.IPAddress, admin.TargetPort)
	}
	if app.FunnelIPAddress != "192.168.1.21" || app.FunnelTargetPort != "8082" {
		t.Errorf("funnel backend = %s:%s", app.FunnelIPAddress, app.FunnelTargetPort)
	}
}
