package cloudflare

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/marvinvr/docktail/cloudflare/cftest"
)

func TestDNSCreate(t *testing.T) {
	e := newEnv(t)
	e.mustReconcile(route("web", "App.Example.com", ""))
	tun := e.liveTunnel()
	recs := e.recordsNamed("app.example.com")
	if len(recs) != 1 {
		t.Fatalf("records = %+v", recs)
	}
	r := recs[0]
	wantEqual(t, r.Type, "CNAME", "type")
	wantEqual(t, r.Content, tun.ID+".cfargotunnel.com", "content")
	wantEqual(t, r.Proxied, true, "proxied")
	wantEqual(t, r.Comment, "managed by docktail ("+e.key()+")", "comment")
	wantEqual(t, r.ZoneID, e.zone.ID, "zone")
	wantEqual(t, e.state(), StateOK, "state")
}

func TestZoneLongestSuffix(t *testing.T) {
	e := newEnv(t)
	sub := e.fake.SeedZone("sub.example.com", testAccount)
	e.fake.SeedZone("ample.com", testAccount) // a suffix, but not on a label boundary
	e.mustReconcile(route("a", "app.sub.example.com", ""), route("b", "www.example.com", ""), route("c", "sub.example.com", ""))
	wantEqual(t, e.recordsNamed("app.sub.example.com")[0].ZoneID, sub.ID, "zone of app.sub.example.com")
	wantEqual(t, e.recordsNamed("sub.example.com")[0].ZoneID, sub.ID, "zone of the apex sub.example.com")
	wantEqual(t, e.recordsNamed("www.example.com")[0].ZoneID, e.zone.ID, "zone of www.example.com")

	zones := []zone{{ID: "1", Name: "example.com"}, {ID: "2", Name: "ample.com"}, {ID: "3", Name: "a.b.example.com"}}
	for host, want := range map[string]string{
		"x.example.com":     "1",
		"example.com":       "1",
		"x.a.b.example.com": "3",
		"b.example.com":     "1",
		"x.ample.com":       "2",
		"notexample.com":    "",
	} {
		z, ok := zoneFor(host, zones)
		if (want == "") == ok || (ok && z.ID != want) {
			t.Errorf("zoneFor(%s) = %q, %v; want %q", host, z.ID, ok, want)
		}
	}
}

func TestDNSRepoint(t *testing.T) {
	e := newEnv(t)
	old, err := e.fake.SeedRecord(cftest.Record{Type: "CNAME", Name: "app.example.com", Content: "0000.cfargotunnel.com", Comment: recordComment(e.key())})
	if err != nil {
		t.Fatal(err)
	}
	e.mustReconcile(route("web", "app.example.com", ""))
	recs := e.recordsNamed("app.example.com")
	if len(recs) != 1 {
		t.Fatalf("records = %+v", recs)
	}
	wantEqual(t, recs[0].ID, old.ID, "record ID")
	wantEqual(t, recs[0].Content, e.liveTunnel().ID+".cfargotunnel.com", "content")
	wantEqual(t, recs[0].Proxied, true, "proxied")
	wantEqual(t, len(e.requests(http.MethodPatch, "/dns_records/")), 1, "PATCHes")
	wantEqual(t, len(e.requests(http.MethodPost, "/dns_records")), 0, "creates")
}

func TestDNSDeleteWhenUnused(t *testing.T) {
	e := newEnv(t)
	root, api := route("web", "app.example.com", ""), route("api", "app.example.com", "/api")
	e.mustReconcile(root, api)
	wantEqual(t, len(e.recordsNamed("app.example.com")), 1, "records with two rules")

	e.mustReconcile(api)
	wantEqual(t, len(e.recordsNamed("app.example.com")), 1, "records while the path rule uses the hostname")
	wantEqual(t, len(e.requests(http.MethodDelete, "/dns_records/")), 0, "DELETEs")

	e.mustReconcile()
	wantEqual(t, len(e.ruleHosts()), 1, "rules after the last route went")
	wantEqual(t, len(e.recordsNamed("app.example.com")), 1, "records within the grace period")
	e.pastGrace()
	e.mustReconcile()
	wantEqual(t, len(e.recordsNamed("app.example.com")), 0, "records after the grace period")
	wantEqual(t, len(e.requests(http.MethodDelete, "/dns_records/")), 1, "DELETEs")
}

func TestConflictForeignRecord(t *testing.T) {
	e := newEnv(t)
	foreign, err := e.fake.SeedRecord(cftest.Record{Type: "A", Name: "taken.example.com", Content: "192.0.2.10"})
	if err != nil {
		t.Fatal(err)
	}
	err = e.reconcile(route("taker", "taken.example.com", ""), route("web", "app.example.com", ""))
	if err == nil {
		t.Fatal("conflict not reported")
	}
	wantContains(t, err.Error(), "taken.example.com")
	wantContains(t, err.Error(), "taker")
	if strings.Contains(err.Error(), "app.example.com") {
		t.Fatalf("the other route is reported: %v", err)
	}
	recs := e.recordsNamed("taken.example.com")
	if len(recs) != 1 || !reflect.DeepEqual(recs[0], foreign) {
		t.Fatalf("foreign record changed: %+v", recs)
	}
	want := []string{"app.example.com", ""}
	if got := e.ruleHosts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("rules = %q, want %q", got, want)
	}
	wantEqual(t, len(e.recordsNamed("app.example.com")), 1, "records for the other route")
	wantEqual(t, e.state(), StateDegraded, "state")
	wantContains(t, e.p.Status().LastError, "taken.example.com")

	// Logged once, not on every reconcile.
	_ = e.reconcile(route("taker", "taken.example.com", ""), route("web", "app.example.com", ""))
	wantEqual(t, strings.Count(e.logs.String(), "taken.example.com (taker) is not served"), 1, "conflict log lines")
}

func TestApexWithMailRecordsServed(t *testing.T) {
	e := newEnv(t)
	for _, r := range []cftest.Record{
		{Type: "MX", Name: "example.com", Content: "mail.example.com"},
		{Type: "TXT", Name: "example.com", Content: "v=spf1 -all"},
		{Type: "CAA", Name: "example.com", Content: "0 issue \"letsencrypt.org\""},
	} {
		if _, err := e.fake.SeedRecord(r); err != nil {
			t.Fatal(err)
		}
	}
	e.mustReconcile(route("web", "example.com", ""))
	var cnames int
	for _, r := range e.recordsNamed("example.com") {
		if r.Type == "CNAME" {
			cnames++
			wantEqual(t, r.Content, e.liveTunnel().ID+".cfargotunnel.com", "content")
			wantEqual(t, r.Proxied, true, "proxied")
		}
	}
	wantEqual(t, cnames, 1, "CNAMEs at the apex")
	wantEqual(t, len(e.recordsNamed("example.com")), 4, "records at the apex")
	wantEqual(t, e.state(), StateOK, "state")
}

func TestApexWithARecordConflicts(t *testing.T) {
	e := newEnv(t)
	for _, r := range []cftest.Record{
		{Type: "MX", Name: "example.com", Content: "mail.example.com"},
		{Type: "A", Name: "example.com", Content: "192.0.2.10"},
	} {
		if _, err := e.fake.SeedRecord(r); err != nil {
			t.Fatal(err)
		}
	}
	err := e.reconcile(route("web", "example.com", ""))
	if err == nil {
		t.Fatal("conflict not reported")
	}
	wantContains(t, err.Error(), "a A record DockTail does not manage exists")
	wantEqual(t, len(e.recordsNamed("example.com")), 2, "records at the apex")
}

func TestConflictOtherHostKey(t *testing.T) {
	e := newEnv(t)
	foreign, err := e.fake.SeedRecord(cftest.Record{Type: "CNAME", Name: "taken.example.com", Content: "1111.cfargotunnel.com", Proxied: true, Comment: "managed by docktail (otherkey)"})
	if err != nil {
		t.Fatal(err)
	}
	err = e.reconcile(route("taker", "taken.example.com", ""), route("web", "app.example.com", ""))
	if err == nil {
		t.Fatal("conflict not reported")
	}
	wantContains(t, err.Error(), "another DockTail host (key otherkey)")
	recs := e.recordsNamed("taken.example.com")
	if len(recs) != 1 || !reflect.DeepEqual(recs[0], foreign) {
		t.Fatalf("other host's record changed: %+v", recs)
	}
	want := []string{"app.example.com", ""}
	if got := e.ruleHosts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("rules = %q, want %q", got, want)
	}
	// The other host's record is never deleted either, even with no routes.
	e.mustReconcile()
	wantEqual(t, len(e.recordsNamed("taken.example.com")), 1, "other host's records after an empty reconcile")
}

func TestConflictDuplicateRoute(t *testing.T) {
	e := newEnv(t)
	err := e.reconcile(route("first", "dup.example.com", "/x"), route("second", "dup.example.com", "/x"), route("web", "app.example.com", ""), route("third", "dup.example.com", ""))
	if err == nil {
		t.Fatal("duplicate not reported")
	}
	wantContains(t, err.Error(), "first")
	wantContains(t, err.Error(), "second")
	for _, h := range e.ruleHosts() {
		if strings.HasPrefix(h, "dup.example.com ^") {
			t.Fatalf("a duplicate route is served: %q", e.ruleHosts())
		}
	}
	// The hostname's other, unique route is still served.
	want := []string{"app.example.com", "dup.example.com", ""}
	if got := e.ruleHosts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("rules = %q, want %q", got, want)
	}
	wantEqual(t, e.state(), StateDegraded, "state")
}

func TestHostnameWithoutZone(t *testing.T) {
	e := newEnv(t)
	err := e.reconcile(route("lost", "app.other.org", ""), route("web", "app.example.com", ""))
	if err == nil {
		t.Fatal("missing zone not reported")
	}
	wantContains(t, err.Error(), "app.other.org")
	wantContains(t, err.Error(), "lost")
	want := []string{"app.example.com", ""}
	if got := e.ruleHosts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("rules = %q, want %q", got, want)
	}
	wantEqual(t, e.state(), StateDegraded, "state")
	if _, err := e.readTokenErr(); err != nil {
		t.Fatalf("token file not written on a degraded reconcile: %v", err)
	}
}

// A hostname never leads to a tunnel without its rule.
func TestAddOrderRuleThenDNS(t *testing.T) {
	e := newEnv(t)
	e.mustReconcile()
	e.fake.ClearRequests()
	e.mustReconcile(route("web", "app.example.com", ""))
	create, put := e.requestIndex(http.MethodPost, "/dns_records"), e.requestIndex(http.MethodPut, "/configurations")
	if create < 0 || put < 0 || put > create {
		t.Fatalf("CNAME create at %d, config PUT at %d", create, put)
	}
}

func TestRemoveOrderRuleThenDNS(t *testing.T) {
	e := newEnv(t)
	e.mustReconcile(route("web", "app.example.com", ""))
	e.fake.ClearRequests()
	e.mustReconcile()
	e.pastGrace()
	e.mustReconcile()
	put, del := e.requestIndex(http.MethodPut, "/configurations"), e.requestIndex(http.MethodDelete, "/dns_records/")
	if put < 0 || del < 0 || put > del {
		t.Fatalf("config PUT at %d, CNAME DELETE at %d", put, del)
	}
}

func TestOrphanRecordRemoved(t *testing.T) {
	e := newEnv(t)
	e.mustReconcile(route("web", "app.example.com", ""))
	tun := e.liveTunnel()
	// A crash between the rule removal and the CNAME removal leaves an owned
	// record without a rule, here in a second zone no route uses.
	other := e.fake.SeedZone("example.net", testAccount)
	if _, err := e.fake.SeedRecord(cftest.Record{ZoneID: other.ID, Type: "CNAME", Name: "gone.example.net", Content: tun.ID + ".cfargotunnel.com", Proxied: true, Comment: recordComment(e.key())}); err != nil {
		t.Fatal(err)
	}
	// Not a zone in use: found by the periodic sweep, then deleted after
	// the grace period like any other unwanted record.
	e.mustReconcile(route("web", "app.example.com", ""))
	wantEqual(t, len(e.recordsNamed("gone.example.net")), 1, "orphaned records before the sweep")
	e.advance(sweepEvery)
	e.mustReconcile(route("web", "app.example.com", ""))
	wantEqual(t, len(e.recordsNamed("gone.example.net")), 1, "orphaned records within the grace period")
	e.pastGrace()
	e.mustReconcile(route("web", "app.example.com", ""))
	wantEqual(t, len(e.recordsNamed("gone.example.net")), 0, "orphaned records")
	wantEqual(t, len(e.recordsNamed("app.example.com")), 1, "live records")
}

func TestCommentKey(t *testing.T) {
	for comment, want := range map[string]string{
		"managed by docktail (abc12345)": "abc12345",
		"Managed by DockTail (e2e1)":     "e2e1",
		"managed by docktail":            "",
		"something else":                 "",
		"":                               "",
	} {
		wantEqual(t, commentKey(comment), want, "commentKey("+comment+")")
	}
}
