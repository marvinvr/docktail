package cloudflare

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/marvinvr/docktail/cloudflare/cftest"
)

// foreignA is a tunnel whose owner serves a.example.com, with custom settings,
// and sends everything else to a dashboard.
const foreignA = `{"ingress":[{"hostname":"a.example.com","service":"http://10.0.0.9:80","originRequest":{"connectTimeout":7}},{"service":"http://10.0.0.1:3000"}],"warp-routing":{"enabled":true}}`

// dashboardOnly has a catch-all that leads to a real backend.
const dashboardOnly = `{"ingress":[{"service":"http://10.0.0.1:3000"}],"warp-routing":{"enabled":true}}`

// answers returns the service that answers a request, as cloudflared picks it.
func (e *env) answers(id, host, path string) string {
	e.t.Helper()
	tun, _ := e.fake.Tunnel(id)
	var cfg tunnelConfig
	if err := json.Unmarshal(tun.Config, &cfg); err != nil {
		e.t.Fatal(err)
	}
	for _, r := range cfg.Ingress {
		if r.Hostname != "" && r.Hostname != host {
			continue
		}
		if r.Path != "" && !regexp.MustCompile(r.Path).MatchString(path) {
			continue
		}
		return r.Service
	}
	return ""
}

func (e *env) seedOwned(host, tunnelID, comment string) cftest.Record {
	e.t.Helper()
	r, err := e.fake.SeedRecord(cftest.Record{Type: "CNAME", Name: host, Content: cnameTarget(tunnelID), Proxied: true, Comment: comment})
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

// The host's record still points at another tunnel: its comment says nothing
// about a rule in this one, whether a container wants the hostname or not.
func TestAdoptSwitchKeepsForeignRule(t *testing.T) {
	for name, routes := range map[string][]Route{
		"container present": {route("a", "a.example.com", "")},
		"container gone":    nil,
	} {
		t.Run(name, func(t *testing.T) {
			e, tun := adoptEnv(t, foreignA)
			rec := e.seedOwned("a.example.com", "tunnel-a", recordComment(e.key()))
			for i := 0; i < 2; i++ {
				err := e.reconcile(routes...)
				if (err != nil) != (len(routes) > 0) {
					t.Fatalf("Reconcile: %v", err)
				}
				e.wantForeignIntact(tun.ID, foreignA)
				wantEqual(t, e.recordsNamed("a.example.com")[0], rec, "record")
			}
			wantEqual(t, len(e.requests(http.MethodPut, "/configurations")), 0, "writes")
		})
	}
}

// Without a foreign rule the switch works.
func TestAdoptSwitchRepoints(t *testing.T) {
	e, tun := adoptEnv(t, dashboardOnly)
	e.seedOwned("a.example.com", "tunnel-a", recordComment(e.key()))
	e.mustReconcile(route("a", "a.example.com", ""))
	r := e.recordsNamed("a.example.com")[0]
	wantEqual(t, r.Content, cnameTarget(tun.ID), "target")
	wantEqual(t, r.Comment, recordComment(e.key()), "comment")
}

// A refused repoint leaves the record alone and blocks that route only.
func TestAdoptRefusedRepoint(t *testing.T) {
	e, tun := adoptEnv(t, dashboardOnly)
	rec := e.seedOwned("a.example.com", "tunnel-a", recordComment(e.key()))
	e.fake.Fail(cftest.Failure{Status: http.StatusBadRequest, Code: 1004, Count: 1, Method: http.MethodPatch, Path: "/dns_records"})
	if err := e.reconcile(route("a", "a.example.com", ""), route("b", "b.example.com", "")); err == nil {
		t.Fatal("the refusal was not reported")
	}
	e.wantOutcomes(map[string]string{"a a.example.com": RouteBlockedDNSRejected, "b b.example.com": ""})
	wantEqual(t, e.state(), StateDegraded, "state")
	wantEqual(t, e.recordsNamed("a.example.com")[0], rec, "record")
	e.wantForeignIntact(tun.ID, dashboardOnly, "a.example.com", "b.example.com")
}

// A foreign rule turns up in the new tunnel during the switch: the record keeps
// leading to the old one, where the hostname works.
func TestAdoptSwitchLateConflictKeepsRecord(t *testing.T) {
	e, tun := adoptEnv(t, dashboardOnly)
	rec := e.seedOwned("a.example.com", "tunnel-a", recordComment(e.key()))
	e.afterRequest(http.MethodGet, "/configurations", func() { _ = e.fake.SetConfig(tun.ID, foreignA) })
	for i := 0; i < 2; i++ {
		if err := e.reconcile(route("a", "a.example.com", "")); err == nil {
			t.Fatal("no conflict reported")
		}
		e.wantOutcomes(map[string]string{"a a.example.com": RouteBlockedDNSConflict})
		wantEqual(t, e.recordsNamed("a.example.com")[0], rec, "record")
		e.wantForeignIntact(tun.ID, foreignA)
	}
	wantEqual(t, len(e.requests(http.MethodPatch, "/dns_records"))+len(e.requests(http.MethodDelete, "/dns_records")), 0, "record writes")
}

// Cut off at any request, by an error and a restart: the record never leads to
// the catch-all, and the next reconcile finishes the job, whether the container
// is still there or not.
func TestAdoptInterruptedAnywhere(t *testing.T) {
	a := route("a", "a.example.com", "/x")
	for _, setup := range []string{"add", "remove"} {
		for _, back := range []bool{true, false} {
			for n := 0; ; n++ {
				e, tun := adoptEnv(t, dashboardOnly)
				var next []Route
				if setup == "add" {
					next = []Route{a}
				} else {
					e.mustReconcile(a)
					e.mustReconcile()
					e.pastGrace()
				}
				safe := func() {
					if len(e.recordsNamed("a.example.com")) > 0 && e.answers(tun.ID, "a.example.com", "/y") != catchAllService {
						t.Errorf("%s, request %d: the hostname leads to the catch-all", setup, n)
					}
				}
				count := 0
				e.fake.OnRequest = func(cftest.Request) {
					safe()
					if count++; count == n {
						e.fake.Fail(cftest.Failure{Status: http.StatusInternalServerError})
					}
				}
				if n == 0 {
					e.fake.Fail(cftest.Failure{Status: http.StatusInternalServerError})
				}
				err := e.reconcile(next...)
				if err == nil && setup == "remove" {
					err = e.reconcile() // the 404 goes in a second one
				}
				e.fake.OnRequest = func(cftest.Request) { safe() }
				e.fake.Fail(cftest.Failure{Mode: "up"})
				e.p = e.newProvider()
				if back {
					e.mustReconcile(a)
					wantEqual(t, e.answers(tun.ID, "a.example.com", "/x"), a.Service, "service")
					wantEqual(t, len(e.recordsNamed("a.example.com")), 1, "records")
				} else {
					e.mustReconcile()
					e.pastGrace()
					e.mustReconcile()
					e.mustReconcile()
					wantEqual(t, len(e.recordsNamed("a.example.com")), 0, "records")
					wantEqual(t, len(e.requests(http.MethodDelete, "/cfd_tunnel")), 0, "tunnel removals")
				}
				e.wantForeignIntact(tun.ID, dashboardOnly, map[bool][]string{true: {"a.example.com"}}[back]...)
				if err == nil {
					if n < 8 {
						t.Fatalf("%s: only %d requests", setup, n)
					}
					break // n is past the last request
				}
			}
		}
	}
}

// Only the mark makes a rule DockTail's, not what it says or where DNS leads.
func TestAdoptIdenticalForeignRule(t *testing.T) {
	for _, service := range []string{route("a", "a.example.com", "").Service, catchAllService} {
		foreign := `{"ingress":[{"hostname":"a.example.com","service":"` + service + `"},{"service":"http://10.0.0.1:3000"}]}`
		e, tun := adoptEnv(t, foreign)
		e.seedOwned("a.example.com", tun.ID, recordComment(e.key()))
		if err := e.reconcile(route("a", "a.example.com", "")); err == nil {
			t.Fatal("no conflict reported")
		}
		for i := 0; i < 3; i++ {
			e.mustReconcile()
			e.pastGrace()
		}
		wantEqual(t, len(e.recordsNamed("a.example.com")), 0, "records")
		wantEqual(t, len(e.requests(http.MethodPut, "/configurations")), 0, "writes")
		e.wantForeignIntact(tun.ID, foreign)
	}
}

// A rule added by hand next to DockTail's own for the hostname: the route keeps
// serving, the rule stays and is reported.
func TestAdoptForeignRuleBesideOwn(t *testing.T) {
	e, tun := adoptEnv(t, dashboardOnly)
	a := route("a", "a.example.com", "")
	e.mustReconcile(a)
	stored, _ := e.fake.Tunnel(tun.ID)
	const hand = `{"hostname":"a.example.com","service":"http://10.0.0.9:80"}`
	if err := e.fake.SetConfig(tun.ID, strings.Replace(string(stored.Config), `"ingress":[`, `"ingress":[`+hand+`,`, 1)); err != nil {
		t.Fatal(err)
	}
	if err := e.reconcile(a); err == nil {
		t.Fatal("the rule was not reported")
	}
	e.wantOutcomes(map[string]string{"a a.example.com": ""})
	wantEqual(t, e.state(), StateDegraded, "state")
	wantContains(t, e.p.Status().PublicError, "a rule made by hand")
	wantEqual(t, e.answers(tun.ID, "a.example.com", "/"), a.Service, "service")
	// The container goes: the hand-made rule is all that is left.
	for i := 0; i < 3; i++ {
		e.mustReconcile()
		e.pastGrace()
	}
	wantEqual(t, e.answers(tun.ID, "a.example.com", "/"), "http://10.0.0.9:80", "service")
}

// A 404 for the DELETE proves nothing: the fallback stays until the record is
// seen to be gone.
func TestAdoptDelete404KeepsFallback(t *testing.T) {
	e, tun := adoptEnv(t, dashboardOnly)
	e.mustReconcile(route("a", "a.example.com", ""))
	e.mustReconcile()
	e.fake.Fail(cftest.Failure{Status: http.StatusNotFound, Method: http.MethodDelete, Path: "/dns_records"})
	for i := 0; i < 4; i++ {
		e.pastGrace()
		e.mustReconcile()
		wantEqual(t, len(e.recordsNamed("a.example.com")), 1, "records")
		wantEqual(t, e.answers(tun.ID, "a.example.com", "/"), catchAllService, "service")
	}
	// Also when the record lost its comment, so that only its name finds it.
	rec := e.recordsNamed("a.example.com")[0]
	req, _ := http.NewRequest(http.MethodPatch, e.cfg.APIBaseURL+recordsPath(rec.ZoneID)+"/"+rec.ID, strings.NewReader(`{"comment":""}`))
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	e.mustReconcile()
	wantEqual(t, e.answers(tun.ID, "a.example.com", "/"), catchAllService, "service without the comment")
}

// As long as its record exists, a hostname never reaches the catch-all.
func TestAdoptFallbackDuringGrace(t *testing.T) {
	e, tun := adoptEnv(t, dashboardOnly)
	a, b := route("a", "a.example.com", ""), route("b", "b.example.com", "/b")
	e.mustReconcile(a, b)
	wantEqual(t, e.answers(tun.ID, "b.example.com", "/b/1"), b.Service, "path route")
	wantEqual(t, e.answers(tun.ID, "b.example.com", "/"), catchAllService, "unmatched path")

	e.mustReconcile()
	e.advance(recordGrace - time.Second)
	e.p = e.newProvider() // the ownership survives a restart
	e.mustReconcile()
	for _, h := range []string{"a.example.com", "b.example.com"} {
		wantEqual(t, len(e.recordsNamed(h)), 1, "records of "+h)
		wantEqual(t, e.answers(tun.ID, h, "/b"), catchAllService, h)
	}
	// The fallback goes last, once the records are seen to be gone.
	for _, h := range []string{"a.example.com", "b.example.com"} {
		e.fake.OnRequest = func(r cftest.Request) {
			if len(e.recordsNamed(h)) > 0 && e.answers(tun.ID, h, "/b") != catchAllService {
				t.Errorf("%s leads to the catch-all while its record exists", h)
			}
		}
	}
	e.pastGrace()
	e.mustReconcile()
	e.mustReconcile()
	wantEqual(t, len(e.fake.State().Records), 0, "records")
	wantEqual(t, len(e.wantForeignIntact(tun.ID, dashboardOnly)), 0, "own rules")
}

// Another edit between DockTail's read and its write is a visible warning.
func TestAdoptVersionConflictDegrades(t *testing.T) {
	e, tun := adoptEnv(t, dashboardOnly)
	e.mustReconcile()
	gets := 0
	e.fake.OnRequest = func(r cftest.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.Path, "/configurations") {
			if gets++; gets == 2 { // the read the write builds on
				_ = e.fake.SetConfig(tun.ID, foreignConfig)
			}
		}
	}
	a := route("a", "a.example.com", "")
	e.mustReconcile(a)
	e.mustReconcile(a)
	wantEqual(t, e.state(), StateDegraded, "state")
	wantContains(t, e.p.Status().Warning, "edit may be lost")
	e.advance(editWarning)
	e.mustReconcile(a)
	wantEqual(t, e.state(), StateOK, "state later")
}

// An API failure that is no verdict on the record removes no route.
func TestUnknownRefusalKeepsRoutes(t *testing.T) {
	for _, method := range []string{http.MethodPatch, http.MethodPost} {
		for _, f := range []cftest.Failure{
			{Status: http.StatusForbidden}, {Status: http.StatusNotFound}, {Status: http.StatusRequestTimeout},
			{Status: http.StatusBadRequest}, {Status: http.StatusForbidden, Code: 81053},
		} {
			e := newEnv(t)
			routes, _ := liveSetup(t, e)
			before := strings.Join(e.ruleHosts(), ",")
			// The record needs a repair, or has to be created again.
			for _, r := range e.fake.State().Records {
				if r.Name != "app.example.com" {
					continue
				}
				body := `{"proxied":false}`
				m := http.MethodPatch
				if method == http.MethodPost {
					m = http.MethodDelete
				}
				req, _ := http.NewRequest(m, e.cfg.APIBaseURL+recordsPath(r.ZoneID)+"/"+r.ID, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+testToken)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
			}
			e.fake.ClearRequests()
			f.Method, f.Path = method, "/dns_records"
			e.fake.Fail(f)
			if err := e.reconcile(routes...); err == nil {
				t.Fatalf("%s %+v not reported", method, f)
			}
			wantEqual(t, e.state(), StateError, "state")
			wantEqual(t, strings.Join(e.ruleHosts(), ","), before, "rules")
			wantEqual(t, len(e.requests(http.MethodPut, "/configurations"))+len(e.requests(http.MethodDelete, "")), 0, "removals")
		}
	}
}

func TestZoneLostKeepsRoutes(t *testing.T) {
	e := newEnv(t)
	e.fake.SeedZone("example.org", testAccount)
	web, org := route("web", "app.example.com", ""), route("org", "app.example.org", "")
	e.mustReconcile(web, org)
	e.fake.HideZone("example.org", true)
	e.p = e.newProvider()

	org.Service = "http://172.18.0.77:80" // recreated meanwhile
	late := route("late", "late.example.org", "")
	err := e.reconcile(web, org, late)
	if err == nil {
		t.Fatal("the lost zone was not reported")
	}
	wantContains(t, err.Error(), "no longer visible")
	e.wantOutcomes(map[string]string{"web app.example.com": "", "org app.example.org": "", "late late.example.org": RouteBlockedZoneNotVisible})
	wantEqual(t, e.state(), StateDegraded, "state")
	wantEqual(t, e.answers(e.liveTunnel().ID, "app.example.org", "/"), org.Service, "service")

	// The container goes: so does the rule.
	e.mustReconcile(web)
	wantEqual(t, strings.Join(e.ruleHosts(), ","), "app.example.com,", "rules")
}

func TestAdoptZoneLostKeepsRoutes(t *testing.T) {
	e, tun := adoptEnv(t, dashboardOnly)
	e.fake.SeedZone("example.org", testAccount)
	org := route("org", "app.example.org", "")
	e.mustReconcile(org)
	old := org.Service
	e.fake.HideZone("example.org", true)
	org.Service = "http://172.18.0.77:80"
	if err := e.reconcile(org); err == nil {
		t.Fatal("the lost zone was not reported")
	}
	wantEqual(t, e.answers(tun.ID, "app.example.org", "/"), org.Service, "service")

	// The same after a restart, and without the container a 404 stays: whether
	// the record is gone cannot be seen.
	e.p = e.newProvider()
	if err := e.reconcile(org); err == nil {
		t.Fatal("the lost zone was not reported")
	}
	e.wantOutcomes(map[string]string{"org app.example.org": ""})
	e.mustReconcile()
	wantEqual(t, e.answers(tun.ID, "app.example.org", "/"), catchAllService, "service without a container")
	org.Service = old

	// Visible again: DockTail's as before.
	e.fake.HideZone("example.org", false)
	e.mustReconcile(org)
	wantEqual(t, e.answers(tun.ID, "app.example.org", "/"), old, "service with the zone back")
}

// The token loses a child zone but still sees the parent, which may hold
// records at the name that mean nothing.
func TestDelegatedZoneLostKeepsRoutes(t *testing.T) {
	for _, adopted := range []bool{false, true} {
		e := newEnv(t)
		if adopted {
			e, _ = adoptEnv(t, dashboardOnly)
		}
		e.fake.SeedZone("sub.example.com", testAccount)
		for _, r := range []cftest.Record{
			{ZoneID: e.zone.ID, Type: "NS", Name: "sub.example.com", Content: "ns1.example.net"},
			{ZoneID: e.zone.ID, Type: "A", Name: "app.sub.example.com", Content: "192.0.2.1"},
		} {
			if _, err := e.fake.SeedRecord(r); err != nil {
				t.Fatal(err)
			}
		}
		app := route("app", "app.sub.example.com", "")
		e.mustReconcile(app)
		e.fake.HideZone("sub.example.com", true)
		e.p = e.newProvider()
		if err := e.reconcile(app, route("late", "late.sub.example.com", "")); err == nil {
			t.Fatal("the lost zone was not reported")
		}
		e.wantOutcomes(map[string]string{"app app.sub.example.com": "", "late late.sub.example.com": RouteBlockedZoneNotVisible})
		wantEqual(t, e.answers(e.liveTunnel().ID, "app.sub.example.com", "/"), app.Service, "service")
		wantEqual(t, len(e.recordsNamed("late.sub.example.com")), 0, "records in the parent zone")
		if adopted {
			e.mustReconcile()
			wantEqual(t, e.answers(e.liveTunnel().ID, "app.sub.example.com", "/"), catchAllService, "service without a container")
		}
	}
}

func TestTokenRotation(t *testing.T) {
	e := newEnv(t)
	web := route("web", "app.example.com", "")
	e.mustReconcile(web)
	if err := e.fake.RotateToken(e.liveTunnel().ID); err != nil {
		t.Fatal(err)
	}
	e.advance(sweepEvery)
	e.mustReconcile(web)
	e.mustReconcile(web)
	wantEqual(t, e.readToken(), e.liveTunnel().Token, "token")
	wantEqual(t, strings.Count(e.logs.String(), "restart cloudflared once"), 1, "restart hints")
}

// A success without a result is not an empty list or configuration.
func TestMissingResultRejected(t *testing.T) {
	for _, path := range []string{"/zones", "/cfd_tunnel", "/configurations", "/token", "/dns_records"} {
		for _, restart := range []bool{false, true} {
			e, tun := adoptEnv(t, foreignConfig)
			a := route("a", "a.example.com", "")
			e.mustReconcile(a)
			if restart {
				e.p = e.newProvider()
			}
			e.advance(sweepEvery)
			before, _ := e.fake.Tunnel(tun.ID)
			e.fake.ClearRequests()
			e.fake.Fail(cftest.Failure{Mode: "null", Method: http.MethodGet, Path: path})
			if err := e.reconcile(a, route("b", "b.example.com", "")); err == nil {
				t.Fatalf("%s: a missing result was accepted", path)
			}
			after, _ := e.fake.Tunnel(tun.ID)
			wantEqual(t, string(after.Config), string(before.Config), path+": configuration")
		}
	}
	// On the host's own tunnel: no second tunnel.
	e := newEnv(t)
	e.mustReconcile()
	e.p = e.newProvider()
	e.fake.Fail(cftest.Failure{Mode: "null", Method: http.MethodGet, Path: "/cfd_tunnel"})
	if err := e.reconcile(); err == nil {
		t.Fatal("a missing tunnel list was accepted")
	}
	wantEqual(t, len(e.fake.LiveTunnels()), 1, "tunnels")
}

// What goes to DockTail Cloud names no hostname, no container and no API text.
func TestPublicError(t *testing.T) {
	e := newEnv(t)
	if _, err := e.fake.SeedRecord(cftest.Record{Type: "A", Name: "secret.example.com", Content: "192.0.2.1"}); err != nil {
		t.Fatal(err)
	}
	check := func(want string, routes ...Route) {
		t.Helper()
		if err := e.reconcile(routes...); err == nil {
			t.Fatal("no error")
		}
		got := e.p.Status().PublicError
		wantContains(t, got, want)
		for _, s := range []string{"secret", "hidden", "injected", "http://"} {
			if strings.Contains(got, s) {
				t.Errorf("public error %q contains %q", got, s)
			}
		}
	}
	secret := route("hidden", "secret.example.com", "")
	check("routes not served: 1 (dns_conflict)", secret)
	ignored := secret
	ignored.CloudIgnored = true
	if err := e.reconcile(ignored); err == nil {
		t.Fatal("no error")
	}
	wantEqual(t, e.p.Status().PublicError, "", "public error for a container Cloud ignores")
	e.fake.Fail(cftest.Failure{Status: http.StatusForbidden, Method: http.MethodGet, Path: "/dns_records"})
	check("HTTP 403, code 10403", secret)
	e.fake.Fail(cftest.Failure{Mode: "up"})
	e.fake.Fail(cftest.Failure{Mode: "down"})
	check("could not be reached", secret)
}
