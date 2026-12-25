package docker

import (
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/go-connections/nat"
)

// A port published on one address must never be looked for on 127.0.0.1, where
// an unrelated program may listen.
func TestResolveCloudflareBackendBinding(t *testing.T) {
	b := func(pairs ...string) []nat.PortBinding {
		var out []nat.PortBinding
		for i := 0; i < len(pairs); i += 2 {
			out = append(out, nat.PortBinding{HostIP: pairs[i], HostPort: pairs[i+1]})
		}
		return out
	}
	for name, tc := range map[string]struct {
		bindings []nat.PortBinding
		ip, port string // "" = refused
	}{
		"wildcard":             {b("0.0.0.0", "8080"), "127.0.0.1", "8080"},
		"wildcard v4 and v6":   {b("::", "8081", "0.0.0.0", "8080"), "127.0.0.1", "8080"},
		"no address":           {b("", "8080"), "127.0.0.1", "8080"},
		"loopback":             {b("127.0.0.1", "8080"), "127.0.0.1", "8080"},
		"other loopback":       {b("127.0.0.2", "8080"), "127.0.0.2", "8080"},
		"LAN address":          {b("192.168.1.20", "8080"), "192.168.1.20", "8080"},
		"LAN before loopback":  {b("192.168.1.20", "8080", "127.0.0.1", "9090"), "127.0.0.1", "9090"},
		"v6 wildcard only":     {b("::", "8080"), "::1", "8080"},
		"v6 address":           {b("fd00::5", "8080"), "fd00::5", "8080"},
		"unreadable address":   {b("nonsense", "8080"), "", ""},
		"no host port":         {b("0.0.0.0", ""), "", ""},
		"exposed, unpublished": {nil, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			bound := &container.NetworkSettings{}
			bound.Ports = nat.PortMap{"80/tcp": tc.bindings}
			cctx := &containerCtx{containerName: "app", inspect: container.InspectResponse{
				ContainerJSONBase: &container.ContainerJSONBase{HostConfig: &container.HostConfig{
					// What was asked for does not count, only what is bound.
					PortBindings: nat.PortMap{"80/tcp": b("", "1234")},
				}},
				NetworkSettings: bound,
			}}
			ip, port, err := (&Client{}).resolveCloudflareBackend(cctx, "80", "")
			if (err != nil) != (tc.ip == "") || ip != tc.ip || port != tc.port {
				t.Fatalf("got %q %q %v, want %q %q", ip, port, err, tc.ip, tc.port)
			}
		})
	}
}

// Docker does not know where a host-networked app listens: without the label
// nothing is guessed, and never 127.0.0.1.
func TestResolveCloudflareBackendHostNetwork(t *testing.T) {
	for address, want := range map[string]string{
		"":             "",
		"192.168.1.20": "192.168.1.20",
		"127.0.0.1":    "127.0.0.1",
		"0.0.0.0":      "127.0.0.1",
		"fd00::5":      "fd00::5",
		"localhost":    "",
	} {
		ip, port, err := (&Client{}).resolveCloudflareBackend(&containerCtx{isHostNetwork: true, isDirectMode: true}, "8080", address)
		if (err != nil) != (want == "") || ip != want || (want != "" && port != "8080") {
			t.Errorf("address %q: got %q %q %v, want %q", address, ip, port, err, want)
		}
	}
	if _, _, err := (&Client{}).resolveCloudflareBackend(&containerCtx{isDirectMode: true}, "8080", "192.168.1.20"); err == nil {
		t.Error("the address label was accepted without network_mode: host")
	}
	defs, problems := parseCloudflareRoutes(map[string]string{
		"docktail.cloudflare.enable":     "true",
		"docktail.cloudflare.1.hostname": "app.example.com",
		"docktail.cloudflare.1.port":     "8080",
		"docktail.cloudflare.1.address":  "192.168.1.20",
		"docktail.cloudflare.2.hostname": "bad.example.com",
		"docktail.cloudflare.2.port":     "8080",
		"docktail.cloudflare.2.address":  "nas.local",
	})
	if len(defs) != 1 || defs[0].address != "192.168.1.20" || len(problems) != 1 || problems[0].label != "docktail.cloudflare.2" {
		t.Errorf("defs = %+v, problems = %+v", defs, problems)
	}
}

func TestCloudflareIndexWithLeadingZero(t *testing.T) {
	labels := map[string]string{
		"docktail.cloudflare.enable":                    "true",
		"docktail.cloudflare.1.hostname":                "app.example.com",
		"docktail.cloudflare.1.port":                    "8080",
		"docktail.cloudflare.01.hostname":               "app.example.com",
		"docktail.cloudflare.01.port":                   "9000",
		"docktail.cloudflare.99999999999999999999.port": "1",
	}
	for i := 0; i < 50; i++ {
		defs, problems := parseCloudflareRoutes(labels)
		if len(defs) != 1 || defs[0].port != "8080" {
			t.Fatalf("defs = %+v", defs)
		}
		if len(problems) != 2 || problems[0].label != "docktail.cloudflare.01" {
			t.Fatalf("problems = %+v", problems)
		}
	}
}
