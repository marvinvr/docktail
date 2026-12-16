package cloudflare

import (
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/marvinvr/docktail/cloudflare/cftest"
)

func TestRecordGrace(t *testing.T) {
	e := newEnv(t)
	web, api := route("web", "app.example.com", ""), route("api", "api.example.com", "")
	e.mustReconcile(web, api)

	// Route gone: the rule at once, the record only after the grace period.
	e.mustReconcile(web)
	want := []string{"app.example.com", ""}
	if got := e.ruleHosts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("rules = %q, want %q", got, want)
	}
	wantEqual(t, len(e.recordsNamed("api.example.com")), 1, "record right after the route went")
	e.advance(recordGrace - time.Second)
	e.mustReconcile(web)
	wantEqual(t, len(e.recordsNamed("api.example.com")), 1, "record just before the grace period ends")

	// Back within the grace period (a container restart): same record, and
	// the clock starts again the next time it goes.
	before := e.recordsNamed("api.example.com")[0]
	e.mustReconcile(web, api)
	wantEqual(t, e.recordsNamed("api.example.com")[0].ID, before.ID, "record ID")
	e.mustReconcile(web)
	e.advance(recordGrace - time.Second)
	e.mustReconcile(web)
	wantEqual(t, len(e.recordsNamed("api.example.com")), 1, "record before a fresh grace period ends")
	e.advance(2 * time.Second)
	e.mustReconcile(web)
	wantEqual(t, len(e.recordsNamed("api.example.com")), 0, "record after the grace period")
	wantEqual(t, len(e.recordsNamed("app.example.com")), 1, "records of the remaining route")
}

func TestRecordGraceAfterRestart(t *testing.T) {
	e := newEnv(t)
	web, api := route("web", "app.example.com", ""), route("api", "api.example.com", "")
	e.mustReconcile(web, api)

	// DockTail starts before the apps (host boot): the first reconcile sees
	// no routes. Rules go, every record stays.
	e.p = e.newProvider()
	e.mustReconcile()
	wantEqual(t, len(e.ruleHosts()), 1, "rules with no routes")
	wantEqual(t, len(e.recordsNamed("app.example.com"))+len(e.recordsNamed("api.example.com")), 2, "records on boot")
	wantEqual(t, len(e.requests(http.MethodDelete, "/dns_records/")), 0, "DELETEs on boot")
	e.mustReconcile(web, api)

	// The grace clock is in memory: a restart in the middle starts it again.
	e.mustReconcile(web)
	e.advance(recordGrace - time.Minute)
	e.p = e.newProvider()
	e.mustReconcile(web)
	e.advance(2 * time.Minute)
	e.mustReconcile(web)
	wantEqual(t, len(e.recordsNamed("api.example.com")), 1, "record after a restart within the grace period")
	e.pastGrace()
	e.mustReconcile(web)
	wantEqual(t, len(e.recordsNamed("api.example.com")), 0, "record a full grace period after the restart")
}

func TestRefusedRepointKeepsRecord(t *testing.T) {
	e := newEnv(t)
	old, err := e.fake.SeedRecord(cftest.Record{Type: "CNAME", Name: "app.example.com", Content: "0000.cfargotunnel.com", Proxied: true, Comment: recordComment(e.key())})
	if err != nil {
		t.Fatal(err)
	}
	// Every repoint refused: the route is in error and has no rule, but the
	// hostname is still wanted, so DockTail's own record is never deleted.
	e.fake.Fail(cftest.Failure{Status: http.StatusBadRequest, Code: 1004, Method: http.MethodPatch, Path: "/dns_records/"})
	routes := []Route{route("web", "app.example.com", ""), route("other", "other.example.com", "")}
	err = e.reconcile(routes...)
	if err == nil {
		t.Fatal("refused repoint not reported")
	}
	wantContains(t, err.Error(), "app.example.com")
	want := []string{"other.example.com", ""}
	if got := e.ruleHosts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("rules = %q, want %q", got, want)
	}
	wantEqual(t, e.state(), StateDegraded, "state")
	e.pastGrace()
	_ = e.reconcile(routes...)
	e.pastGrace()
	_ = e.reconcile(routes...)
	recs := e.recordsNamed("app.example.com")
	if len(recs) != 1 || !reflect.DeepEqual(recs[0], old) {
		t.Fatalf("record changed: %+v", recs)
	}
	wantEqual(t, len(e.requests(http.MethodDelete, "/dns_records/")), 0, "DELETEs")

	// Once the API accepts it, the record is repointed and served.
	e.fake.Fail(cftest.Failure{Mode: "up"})
	e.mustReconcile(routes...)
	wantEqual(t, e.recordsNamed("app.example.com")[0].Content, e.liveTunnel().ID+".cfargotunnel.com", "target")
	wantEqual(t, len(e.ruleHosts()), 3, "rules")
}

func TestTokenWrittenBeforeRemovals(t *testing.T) {
	e := newEnv(t)
	web, api := route("web", "app.example.com", ""), route("api", "api.example.com", "")
	e.mustReconcile(web, api)
	e.mustReconcile(web)
	e.pastGrace()

	// Host reboot: the tmpfs token file is gone, and the one record removal
	// due keeps failing. The routes are in place, so the token is written.
	if err := os.Remove(e.token); err != nil {
		t.Fatal(err)
	}
	e.fake.Fail(cftest.Failure{Status: http.StatusInternalServerError, Method: http.MethodDelete, Path: "/dns_records/"})
	if err := e.reconcile(web); err == nil {
		t.Fatal("failing DELETE not reported")
	}
	wantEqual(t, e.readToken(), e.liveTunnel().Token, "token file")
	wantEqual(t, len(e.recordsNamed("api.example.com")), 1, "record whose DELETE failed")
}

func TestOwnedListingScope(t *testing.T) {
	e := newEnv(t)
	net := e.fake.SeedZone("example.net", testAccount)
	org := e.fake.SeedZone("example.org", testAccount)
	routes := []Route{route("web", "app.example.com", "")}
	listedZones := func() []string {
		seen := map[string]bool{}
		for _, r := range e.fake.Requests() {
			if r.Method == http.MethodGet && strings.Contains(r.Query, "comment.startswith") {
				seen[strings.Split(r.Path, "/")[2]] = true
			}
		}
		var out []string
		for _, z := range []string{e.zone.ID, net.ID, org.ID} {
			if seen[z] {
				out = append(out, z)
			}
		}
		e.fake.ClearRequests()
		return out
	}

	// First reconcile: every zone.
	e.mustReconcile(routes...)
	if got := listedZones(); len(got) != 3 {
		t.Fatalf("first reconcile listed %d zones", len(got))
	}
	// Then only the zone with a desired hostname.
	e.mustReconcile(routes...)
	if got, want := listedZones(), []string{e.zone.ID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("listed %q, want %q", got, want)
	}
	// An owned record turns up in example.net (a crash orphan): the sweep
	// every sweepEvery finds it, and its zone is listed from then on.
	if _, err := e.fake.SeedRecord(cftest.Record{ZoneID: net.ID, Type: "CNAME", Name: "old.example.net", Content: "x.cfargotunnel.com", Proxied: true, Comment: recordComment(e.key())}); err != nil {
		t.Fatal(err)
	}
	e.advance(sweepEvery - time.Second)
	e.mustReconcile(routes...)
	if got := listedZones(); len(got) != 1 {
		t.Fatalf("listed %d zones before the sweep is due", len(got))
	}
	e.advance(time.Second)
	e.mustReconcile(routes...)
	if got := listedZones(); len(got) != 3 {
		t.Fatalf("sweep listed %d zones", len(got))
	}
	e.mustReconcile(routes...)
	if got, want := listedZones(), []string{e.zone.ID, net.ID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("listed %q, want %q", got, want)
	}
	// Once the orphan is gone, example.net is dropped again.
	e.pastGrace()
	e.mustReconcile(routes...)
	wantEqual(t, len(e.recordsNamed("old.example.net")), 0, "orphan records")
	e.mustReconcile(routes...) // finds example.net empty
	_ = listedZones()
	e.mustReconcile(routes...)
	if got, want := listedZones(), []string{e.zone.ID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("listed %q, want %q", got, want)
	}
}

func TestTunnelLookupPage2(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < 150; i++ {
		e.fake.SeedTunnel(testAccount, fmt.Sprintf("docktail-host%d-%08x", i, i), false)
	}
	ours := e.fake.SeedTunnel(testAccount, "docktail-nas-"+e.key(), false)
	e.mustReconcile(route("web", "app.example.com", ""))
	wantEqual(t, len(e.requests(http.MethodPost, "/cfd_tunnel")), 0, "tunnel creates")
	wantEqual(t, e.p.Status().TunnelID, ours.ID, "tunnel ID")
	page2 := false
	for _, r := range e.requests(http.MethodGet, "/cfd_tunnel") {
		if strings.HasSuffix(r.Path, "/cfd_tunnel") && strings.Contains(r.Query, "page=2") {
			page2 = true
		}
	}
	if !page2 {
		t.Fatal("page 2 of the tunnel list was never read")
	}
}
