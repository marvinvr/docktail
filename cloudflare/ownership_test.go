package cloudflare

import (
	"encoding/json"
	"net/http"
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
		if r.Path != "" && !strings.HasPrefix(path, strings.TrimSuffix(strings.TrimPrefix(r.Path, "^"), "(/|$)")) {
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

// Without a foreign rule the switch works, and ownership is confirmed.
func TestAdoptSwitchRepoints(t *testing.T) {
	e, tun := adoptEnv(t, dashboardOnly)
	e.seedOwned("a.example.com", "tunnel-a", recordComment(e.key()))
	e.mustReconcile(route("a", "a.example.com", ""))
	r := e.recordsNamed("a.example.com")[0]
	wantEqual(t, r.Content, cnameTarget(tun.ID), "target")
	wantEqual(t, r.Comment, recordComment(e.key()), "comment")
}

// A refused repoint leaves the record alone: no rule was written, so nothing may
// be confirmed.
func TestAdoptRefusedRepointNotConfirmed(t *testing.T) {
	e, tun := adoptEnv(t, dashboardOnly)
	rec := e.seedOwned("a.example.com", "tunnel-a", recordComment(e.key()))
	e.fake.Fail(cftest.Failure{Status: http.StatusBadRequest, Code: 1004, Count: 1, Method: http.MethodPatch, Path: "/dns_records"})
	if err := e.reconcile(route("a", "a.example.com", ""), route("b", "b.example.com", "")); err == nil {
		t.Fatal("the refusal was not reported")
	}
	e.wantOutcomes(map[string]string{"a a.example.com": RouteBlockedDNSRejected, "b b.example.com": ""})
	wantEqual(t, e.state(), StateDegraded, "state")
	wantEqual(t, e.recordsNamed("a.example.com")[0], rec, "record")
	wantEqual(t, len(e.wantForeignIntact(tun.ID, dashboardOnly, "b.example.com")), 1, "own rules")
}

// DockTail created its record, someone else added a rule for the hostname, and
// the reconcile was cut off before it could notice.
func TestAdoptInterruptedNeverClaimsForeignRule(t *testing.T) {
	for _, restart := range []bool{false, true} {
		e, tun := adoptEnv(t, dashboardOnly)
		a := route("a", "a.example.com", "")
		e.afterRequest(http.MethodPost, "/dns_records", func() {
			_ = e.fake.SetConfig(tun.ID, foreignA)
			e.fake.Fail(cftest.Failure{Status: http.StatusInternalServerError, Count: 1, Method: http.MethodGet, Path: "/configurations"})
		})
		if err := e.reconcile(a); err == nil {
			t.Fatal("the failed read was not reported")
		}
		wantEqual(t, len(e.recordsNamed("a.example.com")), 1, "records")
		if restart {
			e.p = e.newProvider()
		}
		// The rollback fails once, too.
		e.fake.Fail(cftest.Failure{Status: http.StatusInternalServerError, Count: 1, Method: http.MethodDelete, Path: "/dns_records"})
		for i := 0; i < 3; i++ {
			if err := e.reconcile(a); err == nil {
				t.Fatal("no conflict reported")
			}
			e.wantForeignIntact(tun.ID, foreignA)
		}
		e.wantOutcomes(map[string]string{"a a.example.com": RouteBlockedDNSConflict})
		wantEqual(t, len(e.recordsNamed("a.example.com")), 0, "records")
		wantEqual(t, len(e.requests(http.MethodPut, "/configurations")), 0, "writes")
	}
}

// DockTail wrote its rules and was cut off before it confirmed the record: the
// rules are recognised, also when the container changed or went meanwhile.
func TestAdoptInterruptedRecognisesOwnRule(t *testing.T) {
	moved := route("a", "a.example.com", "")
	moved.Service = "http://172.18.0.99:80"
	for name, next := range map[string][]Route{
		"same":    {route("a", "a.example.com", "/x")},
		"changed": {moved},
		"gone":    nil,
	} {
		t.Run(name, func(t *testing.T) {
			e, tun := adoptEnv(t, dashboardOnly)
			e.fake.Fail(cftest.Failure{Status: http.StatusForbidden, Method: http.MethodPatch, Path: "/dns_records"})
			if err := e.reconcile(route("a", "a.example.com", "/x")); err == nil {
				t.Fatal("the failed confirmation was not reported")
			}
			if c := e.recordsNamed("a.example.com")[0].Comment; pendingHash(c) == "" || len(c) > 100 {
				t.Fatalf("comment = %q", c)
			}
			e.fake.Fail(cftest.Failure{Mode: "up"})
			e.p = e.newProvider()
			e.mustReconcile(next...)
			wantEqual(t, e.recordsNamed("a.example.com")[0].Comment, recordComment(e.key()), "comment")
			want := catchAllService
			if len(next) > 0 {
				want = next[0].Service
			}
			wantEqual(t, e.answers(tun.ID, "a.example.com", "/x"), want, "service")
		})
	}
}

// A pending record no container wants goes at once: without a rule its hostname
// would lead to the catch-all.
func TestAdoptPendingRecordUnwanted(t *testing.T) {
	e, tun := adoptEnv(t, dashboardOnly)
	e.seedOwned("a.example.com", tun.ID, pendingComment(e.key(), "0123456789abcdef"))
	e.mustReconcile()
	wantEqual(t, len(e.recordsNamed("a.example.com")), 0, "records")
	wantEqual(t, len(e.requests(http.MethodPut, "/configurations")), 0, "writes")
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
	// The fallback goes last, right after the records.
	for _, h := range []string{"a.example.com", "b.example.com"} {
		e.fake.OnRequest = func(r cftest.Request) {
			if len(e.recordsNamed(h)) > 0 && e.answers(tun.ID, h, "/b") != catchAllService {
				t.Errorf("%s leads to the catch-all while its record exists", h)
			}
		}
	}
	e.pastGrace()
	e.mustReconcile()
	wantEqual(t, len(e.fake.State().Records), 0, "records")
	wantEqual(t, len(e.wantForeignIntact(tun.ID, dashboardOnly)), 0, "own rules")
}

// The record is gone but the write that removes its 404 failed: the next
// reconcile removes it, or replaces it when the container is back.
func TestAdoptFallbackRemovalRetried(t *testing.T) {
	for _, back := range []bool{false, true} {
		e, tun := adoptEnv(t, dashboardOnly)
		a := route("a", "a.example.com", "")
		e.mustReconcile(a)
		e.mustReconcile()
		e.pastGrace()
		e.fake.Fail(cftest.Failure{Status: http.StatusInternalServerError, Method: http.MethodPut, Path: "/configurations"})
		if err := e.reconcile(); err == nil {
			t.Fatal("the failed write was not reported")
		}
		wantEqual(t, len(e.recordsNamed("a.example.com")), 0, "records")
		e.fake.Fail(cftest.Failure{Mode: "up"})
		if back {
			e.mustReconcile(a)
			wantEqual(t, e.answers(tun.ID, "a.example.com", "/"), a.Service, "service")
		} else {
			e.mustReconcile()
			e.wantForeignIntact(tun.ID, dashboardOnly)
		}
	}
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

	// A new process cannot tell whose rule it is: untouched.
	e.p = e.newProvider()
	org.Service = old
	if err := e.reconcile(org); err == nil {
		t.Fatal("the lost zone was not reported")
	}
	e.wantOutcomes(map[string]string{"org app.example.org": RouteBlockedZoneNotVisible})
	wantEqual(t, e.answers(tun.ID, "app.example.org", "/"), "http://172.18.0.77:80", "service after a restart")

	// Visible again: DockTail's as before.
	e.fake.HideZone("example.org", false)
	e.mustReconcile(org)
	wantEqual(t, e.answers(tun.ID, "app.example.org", "/"), old, "service with the zone back")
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
	e.fake.Fail(cftest.Failure{Status: http.StatusForbidden, Method: http.MethodGet, Path: "/dns_records"})
	check("HTTP 403, code 10403", secret)
	e.fake.Fail(cftest.Failure{Mode: "up"})
	e.fake.Fail(cftest.Failure{Mode: "down"})
	check("could not be reached", secret)
}
