package docker

import (
	"context"
	"reflect"
	"sort"
	"testing"

	apptypes "github.com/marvinvr/docktail/types"
)

const (
	idWeb  = "aaaaaaaaaaaa0000000000000000000000000000000000000000000000000001"
	idCF   = "bbbbbbbbbbbb0000000000000000000000000000000000000000000000000002"
	idStop = "cccccccccccc0000000000000000000000000000000000000000000000000003"
	idIgn  = "dddddddddddd0000000000000000000000000000000000000000000000000004"
	idBad  = "eeeeeeeeeeee0000000000000000000000000000000000000000000000000005"
	idFun  = "ffffffffffff0000000000000000000000000000000000000000000000000006"
)

func cloudflareFixture() *fakeDocker {
	return &fakeDocker{containers: []fakeContainer{
		// A Tailscale service on port 80; routes to 80 join it, 9000 does not.
		{id: idWeb, name: "web", labels: map[string]string{
			"docktail.service.enable":        "true",
			"docktail.service.name":          "web",
			"docktail.service.port":          "80",
			"docktail.cloudflare.enable":     "true",
			"docktail.cloudflare.hostname":   "web.example.com",
			"docktail.cloudflare.port":       "80",
			"docktail.cloudflare.1.hostname": "web.example.com",
			"docktail.cloudflare.1.port":     "80",
			"docktail.cloudflare.1.path":     "/api",
			"docktail.cloudflare.2.hostname": "admin.example.com",
			"docktail.cloudflare.2.port":     "9000",
		}},
		{id: idCF, name: "stats", labels: map[string]string{
			"docktail.cloudflare.enable":     "true",
			"docktail.cloudflare.hostname":   "stats.example.com",
			"docktail.cloudflare.port":       "8443",
			"docktail.cloudflare.protocol":   "https+insecure",
			"docktail.cloud.check.path":      "/healthz",
			"docktail.cloudflare.1.hostname": "stats.example.org",
			"docktail.cloudflare.1.port":     "8443",
			"docktail.cloudflare.1.protocol": "https",
		}},
		// Stopped: Docker reports no address.
		{id: idStop, name: "stopped", state: "exited", inspect: `{"Id":"` + idStop + `","Name":"/stopped","HostConfig":{"NetworkMode":"bridge"},"NetworkSettings":{"Networks":{"bridge":{"IPAddress":""}}}}`, labels: map[string]string{
			"docktail.cloudflare.enable":   "true",
			"docktail.cloudflare.hostname": "stopped.example.com",
			"docktail.cloudflare.port":     "80",
		}},
		{id: idIgn, name: "ignored", labels: map[string]string{
			"docktail.cloud.ignore":        "true",
			"docktail.cloudflare.enable":   "true",
			"docktail.cloudflare.hostname": "ignored.example.com",
			"docktail.cloudflare.port":     "80",
		}},
		// No valid route: nothing is published, so plain inventory.
		{id: idBad, name: "broken", labels: map[string]string{
			"docktail.cloudflare.enable":   "true",
			"docktail.cloudflare.hostname": "*.example.com",
			"docktail.cloudflare.port":     "80",
		}},
		// A Funnel-only entry has no target port, so the route gets its own service.
		{id: idFun, name: "hook", labels: map[string]string{
			"docktail.funnel.enable":       "true",
			"docktail.funnel.port":         "80",
			"docktail.cloudflare.enable":   "true",
			"docktail.cloudflare.hostname": "hook.example.com",
			"docktail.cloudflare.port":     "80",
		}},
	}}
}

// indexServices maps services by "container:port", with a "cf:" prefix on the
// Cloudflare-only ones.
func indexServices(t *testing.T, services []*apptypes.ContainerService) map[string]*apptypes.ContainerService {
	t.Helper()
	out := map[string]*apptypes.ContainerService{}
	for _, s := range services {
		key := s.ContainerName + ":" + s.ContainerPort
		if s.CloudflarePort != "" {
			key = "cf:" + s.ContainerName + ":" + s.CloudflarePort
		}
		if out[key] != nil {
			t.Fatalf("two services for %s", key)
		}
		out[key] = s
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func inventoryNames(t *testing.T, c *Client) []string {
	t.Helper()
	others, err := c.GetOtherContainers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, o := range others {
		names = append(names, o.Name)
	}
	sort.Strings(names)
	return names
}

func TestCloudContainersCloudflare(t *testing.T) {
	captureLogs(t)
	c := newFakeDockerClient(t, cloudflareFixture())
	c.SetCloudflareEnabled(true)
	services, err := c.GetCloudContainers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := indexServices(t, services)
	want := []string{"cf:hook:80", "cf:stats:8443", "cf:stopped:80", "cf:web:9000", "hook:", "web:80"}
	if keys := sortedKeys(got); !reflect.DeepEqual(keys, want) {
		t.Fatalf("services = %q, want %q", keys, want)
	}

	if r := got["web:80"].CloudflareRoutes; !reflect.DeepEqual(r, []apptypes.CloudflareRoute{{Hostname: "web.example.com"}, {Hostname: "web.example.com", Path: "/api"}}) {
		t.Errorf("routes on the Tailscale service = %+v", r)
	}
	if r := got["cf:web:9000"].CloudflareRoutes; !reflect.DeepEqual(r, []apptypes.CloudflareRoute{{Hostname: "admin.example.com"}}) {
		t.Errorf("routes on the second port = %+v", r)
	}
	if len(got["hook:"].CloudflareRoutes) != 0 {
		t.Errorf("routes attached to the Funnel-only entry: %+v", got["hook:"])
	}

	stats := got["cf:stats:8443"]
	if stats.ServiceName != "" || stats.ServiceEnabled || stats.Port != "" {
		t.Errorf("a Cloudflare-only service looks like a Tailscale one: %+v", stats)
	}
	if stats.ContainerID != idCF[:12] || stats.IPAddress != "127.0.0.1" || stats.TargetPort != "8443" || stats.Protocol != "https+insecure" {
		t.Errorf("Cloudflare-only backend = %+v", stats)
	}
	if stats.CloudLabels["docktail.cloud.check.path"] != "/healthz" {
		t.Errorf("cloud labels = %v", stats.CloudLabels)
	}

	// A stopped container stays a service, without an address to check.
	if s := got["cf:stopped:80"]; s.IPAddress != "" || s.MonitorIP != "" || s.TargetPort != "80" {
		t.Errorf("stopped service = %+v", s)
	}

	// The inventory holds exactly the rest.
	if names := inventoryNames(t, c); !reflect.DeepEqual(names, []string{"broken", "ignored"}) {
		t.Errorf("inventory = %q", names)
	}
}

func TestCloudContainersCloudflareOff(t *testing.T) {
	captureLogs(t)
	c := newFakeDockerClient(t, cloudflareFixture())
	services, err := c.GetCloudContainers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := indexServices(t, services)
	if keys := sortedKeys(got); !reflect.DeepEqual(keys, []string{"hook:", "web:80"}) {
		t.Fatalf("services with the provider off = %q", keys)
	}
	if len(got["web:80"].CloudflareRoutes) != 0 {
		t.Error("routes reported with the provider off")
	}
	if names := inventoryNames(t, c); !reflect.DeepEqual(names, []string{"broken", "ignored", "stats", "stopped"}) {
		t.Errorf("inventory = %q", names)
	}
}

func TestWithCloudflareRoutesKeepsInput(t *testing.T) {
	captureLogs(t)
	f := cloudflareFixture()
	c := newFakeDockerClient(t, f)
	c.SetCloudflareEnabled(true)
	enabled, err := c.GetEnabledContainers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range enabled {
		if s.CloudflarePort != "" || len(s.CloudflareRoutes) != 0 {
			t.Fatalf("the reconciler's list carries Cloudflare routes: %+v", s)
		}
	}
	before := len(enabled)
	services, err := c.WithCloudflareRoutes(context.Background(), enabled)
	if err != nil {
		t.Fatal(err)
	}
	if got := indexServices(t, services); got["cf:stats:8443"] == nil || len(got["web:80"].CloudflareRoutes) != 2 {
		t.Fatalf("services = %q", sortedKeys(got))
	}
	for _, s := range enabled {
		if len(s.CloudflareRoutes) != 0 {
			t.Fatalf("the reconciler's service was modified: %+v", s)
		}
	}
	if len(enabled) != before {
		t.Fatal("the reconciler's list was modified")
	}

	f.mu.Lock()
	f.listFails = true
	f.mu.Unlock()
	if _, err := c.WithCloudflareRoutes(context.Background(), enabled); err == nil {
		t.Fatal("a failed listing was not reported")
	}
}

// The labelled port names the service, not the published one, which Docker may
// pick anew for every container.
func TestCloudflareOnlyPublishedPort(t *testing.T) {
	captureLogs(t)
	labels := map[string]string{
		"docktail.service.direct":      "false",
		"docktail.cloudflare.enable":   "true",
		"docktail.cloudflare.hostname": "pub.example.com",
		"docktail.cloudflare.port":     "80",
	}
	for id, hostPort := range map[string]string{idWeb: "32768", idCF: "32999"} {
		f := &fakeDocker{containers: []fakeContainer{{id: id, name: "pub", labels: labels,
			inspect: `{"Id":"` + id + `","Name":"/pub","HostConfig":{"NetworkMode":"bridge","PortBindings":{"80/tcp":[{"HostPort":""}]}},"NetworkSettings":{"Ports":{"80/tcp":[{"HostIp":"0.0.0.0","HostPort":"` + hostPort + `"}]},"Networks":{"bridge":{"IPAddress":"172.17.0.9","NetworkID":"n1"}}}}`}}}
		c := newFakeDockerClient(t, f)
		c.SetCloudflareEnabled(true)
		services, err := c.GetCloudContainers(context.Background())
		if err != nil || len(services) != 1 {
			t.Fatalf("services %+v, err %v", services, err)
		}
		if s := services[0]; s.CloudflarePort != "80" || s.TargetPort != hostPort || s.IPAddress != "127.0.0.1" {
			t.Errorf("service = %+v", s)
		}
	}
}

func TestCloudflareOnlyPorts(t *testing.T) {
	c := &Client{}
	labels := cloudflareFixture().containers
	if got := c.CloudflareOnlyPorts(labels[1].labels); got != nil {
		t.Errorf("ports with the provider off = %q", got)
	}
	c.SetCloudflareEnabled(true)
	for i, want := range [][]string{nil, {"8443"}, {"80"}, nil, nil, nil} {
		if got := c.CloudflareOnlyPorts(labels[i].labels); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: ports = %q, want %q", labels[i].name, got, want)
		}
	}
}
