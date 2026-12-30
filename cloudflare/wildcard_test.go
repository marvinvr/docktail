package cloudflare

import (
	"net/http"
	"strings"
	"testing"

	"github.com/marvinvr/docktail/cloudflare/cftest"
)

// seedWildcard adds a user's wildcard CNAME.
func (e *env) seedWildcard(name, content string) {
	e.t.Helper()
	if _, err := e.fake.SeedRecord(cftest.Record{Type: "CNAME", Name: name, Content: content, Proxied: true}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) deleteRecord(name string) {
	e.t.Helper()
	r := e.recordsNamed(name)[0]
	req, _ := http.NewRequest(http.MethodDelete, e.cfg.APIBaseURL+recordsPath(r.ZoneID)+"/"+r.ID, nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	_ = resp.Body.Close()
}

// With a wildcard that leads to the adopted tunnel, the app answers only while
// the hostname has a record of its own, and after it a 404 stays.
func TestAdoptWildcard(t *testing.T) {
	const host = "a.b.example.com"
	for _, w := range []struct{ name, content string }{
		{"*.b.example.com", ""},
		{"*.example.com", ""},
		{"*.example.com", "example.com"}, // on to the tunnel from there
	} {
		t.Run(w.name+" "+w.content, func(t *testing.T) {
			e, tun := adoptEnv(t, dashboardOnly)
			if w.content == "" {
				w.content = cnameTarget(tun.ID)
			}
			e.seedWildcard(w.name, w.content)
			a := route("a", host, "")
			e.fake.OnRequest = func(cftest.Request) {
				if len(e.recordsNamed(host)) == 0 && e.answers(tun.ID, host, "/") == a.Service {
					t.Error("the app is reachable without its own record")
				}
			}
			e.mustReconcile(a)
			e.wantOutcomes(map[string]string{"a " + host: ""})
			wantEqual(t, e.answers(tun.ID, host, "/"), a.Service, "service after one reconcile")
			wantEqual(t, len(e.recordsNamed(host)), 1, "records")
			e.fake.ClearRequests()
			e.mustReconcile(a)
			wantEqual(t, len(e.writes()), 0, "idle writes")

			e.mustReconcile()
			e.pastGrace()
			e.mustReconcile()
			wantEqual(t, len(e.recordsNamed(host)), 0, "records after the grace period")
			e.fake.ClearRequests()
			for i := 0; i < 3; i++ {
				e.pastGrace()
				e.p = e.newProvider()
				e.mustReconcile()
				wantEqual(t, e.answers(tun.ID, host, "/"), catchAllService, "service while the wildcard exists")
			}
			wantEqual(t, len(e.writes()), 0, "idle writes with the 404")

			// Back again. Its record deleted by hand comes back in one reconcile.
			e.mustReconcile(a)
			e.fake.OnRequest = nil
			e.deleteRecord(host)
			e.mustReconcile(a)
			wantEqual(t, len(e.recordsNamed(host)), 1, "records after one was deleted")
			wantEqual(t, e.answers(tun.ID, host, "/"), a.Service, "service after the record was deleted")

			// Gone together with the wildcard.
			e.mustReconcile()
			e.pastGrace()
			e.mustReconcile()
			e.deleteRecord(w.name)
			e.mustReconcile()
			wantEqual(t, len(e.wantForeignIntact(tun.ID, dashboardOnly)), 0, "own rules without the wildcard")
		})
	}
}

// The record cannot be created: the hostname stays a 404, others are served.
func TestAdoptWildcardRecordRefused(t *testing.T) {
	for _, f := range []cftest.Failure{{Status: http.StatusBadRequest, Code: 1004}, {Status: http.StatusInternalServerError}} {
		e, tun := adoptEnv(t, dashboardOnly)
		e.seedWildcard("*.example.com", cnameTarget(tun.ID))
		a, b := route("a", "a.example.com", ""), route("b", "b.example.com", "")
		f.Count, f.Method, f.Path = 1, http.MethodPost, "/dns_records"
		e.fake.Fail(f)
		if err := e.reconcile(a, b); err == nil {
			t.Fatal("the refusal was not reported")
		}
		wantEqual(t, e.answers(tun.ID, "a.example.com", "/"), catchAllService, "service without a record")
		if f.Code != 0 {
			e.wantOutcomes(map[string]string{"a a.example.com": RouteBlockedDNSRejected, "b b.example.com": ""})
			wantEqual(t, e.answers(tun.ID, "b.example.com", "/"), b.Service, "other route")
		}
		e.mustReconcile(a, b)
		wantEqual(t, e.answers(tun.ID, "a.example.com", "/"), a.Service, "service with the record")
	}
}

// A foreign rule for the hostname is a conflict as without a wildcard, and one
// added once the container is gone takes the hostname over from the 404.
func TestAdoptWildcardForeignRule(t *testing.T) {
	e, tun := adoptEnv(t, foreignA)
	e.seedWildcard("*.example.com", cnameTarget(tun.ID))
	if err := e.reconcile(route("a", "a.example.com", "")); err == nil {
		t.Fatal("no conflict reported")
	}
	wantEqual(t, len(e.writes()), 0, "writes")

	e, tun = adoptEnv(t, dashboardOnly)
	e.seedWildcard("*.example.com", cnameTarget(tun.ID))
	e.mustReconcile(route("a", "a.example.com", ""))
	e.mustReconcile()
	e.pastGrace()
	e.mustReconcile()
	stored, _ := e.fake.Tunnel(tun.ID)
	const hand = `{"hostname":"a.example.com","service":"http://10.0.0.9:80"}`
	if err := e.fake.SetConfig(tun.ID, strings.Replace(string(stored.Config), `"ingress":[`, `"ingress":[`+hand+`,`, 1)); err != nil {
		t.Fatal(err)
	}
	e.mustReconcile()
	wantEqual(t, e.answers(tun.ID, "a.example.com", "/"), "http://10.0.0.9:80", "service")
}

// A wildcard to another tunnel, or an address, leads nowhere near this one.
func TestAdoptWildcardElsewhere(t *testing.T) {
	e, tun := adoptEnv(t, dashboardOnly)
	e.seedWildcard("*.example.com", cnameTarget("other"))
	e.mustReconcile(route("a", "a.example.com", ""))
	wantEqual(t, len(e.requests(http.MethodPut, "/configurations")), 1, "writes")
	e.mustReconcile()
	e.pastGrace()
	e.mustReconcile()
	e.mustReconcile()
	wantEqual(t, len(e.wantForeignIntact(tun.ID, dashboardOnly)), 0, "own rules")
}
