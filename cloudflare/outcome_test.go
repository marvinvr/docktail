package cloudflare

import (
	"net/http"
	"testing"

	"github.com/marvinvr/docktail/cloudflare/cftest"
)

func TestOutcomesPerRoute(t *testing.T) {
	e := newEnv(t)
	if got := e.p.Outcomes(); len(got) != 0 {
		t.Fatalf("outcomes before the first reconcile: %+v", got)
	}
	for _, r := range []cftest.Record{
		{Type: "A", Name: "taken.example.com", Content: "192.0.2.10"},
		{Type: "CNAME", Name: "other.example.com", Content: "1111.cfargotunnel.com", Proxied: true, Comment: "managed by docktail (otherkey)"},
	} {
		if _, err := e.fake.SeedRecord(r); err != nil {
			t.Fatal(err)
		}
	}
	err := e.reconcile(
		route("web", "app.example.com", ""),
		route("web", "app.example.com", "/api"),
		route("taker", "taken.example.com", ""),
		route("taker", "taken.example.com", "/x"),
		route("mover", "other.example.com", ""),
		route("lost", "app.other.org", ""),
		route("first", "dup.example.com", ""),
		route("second", "dup.example.com", ""),
		route("third", "dup.example.com", "/unique"),
	)
	if err == nil {
		t.Fatal("blocked routes not reported")
	}
	e.wantOutcomes(map[string]string{
		"web app.example.com":           "",
		"web app.example.com /api":      "",
		"taker taken.example.com":       RouteBlockedDNSConflict,
		"taker taken.example.com /x":    RouteBlockedDNSConflict,
		"mover other.example.com":       RouteBlockedDNSOtherHost,
		"lost app.other.org":            RouteBlockedZoneNotVisible,
		"first dup.example.com":         RouteBlockedDuplicateRoute,
		"second dup.example.com":        RouteBlockedDuplicateRoute,
		"third dup.example.com /unique": "",
	})

	// Solved conflicts and removed routes leave no trace.
	e.mustReconcile(route("web", "app.example.com", ""), route("first", "dup.example.com", ""))
	e.wantOutcomes(map[string]string{"web app.example.com": "", "first dup.example.com": ""})
	e.mustReconcile()
	e.wantOutcomes(map[string]string{})
}

func TestOutcomeDNSRejected(t *testing.T) {
	e := newEnv(t)
	e.fake.Fail(cftest.Failure{Status: http.StatusBadRequest, Code: 81053, Method: http.MethodPost, Path: "/dns_records"})
	if err := e.reconcile(route("web", "app.example.com", "")); err == nil {
		t.Fatal("refused record not reported")
	}
	e.wantOutcomes(map[string]string{"web app.example.com": RouteBlockedDNSRejected})
}

func TestOutcomesAfterFailedReconcile(t *testing.T) {
	e := newEnv(t)
	e.mustReconcile(route("web", "app.example.com", ""))
	want := map[string]string{"web app.example.com": ""}

	// The API fails before the routes are applied: the old result stays, and
	// the new route has none.
	e.fake.Fail(cftest.Failure{Status: http.StatusInternalServerError, Method: http.MethodPut, Path: "/configurations"})
	if err := e.reconcile(route("web", "app.example.com", ""), route("new", "new.example.com", "")); err == nil {
		t.Fatal("failed write not reported")
	}
	wantEqual(t, e.state(), StateError, "state")
	e.wantOutcomes(want)

	// A failure after the routes were applied does not hide the new result.
	e.fake.Fail(cftest.Failure{Mode: "up"})
	e.mustReconcile(route("web", "app.example.com", ""), route("new", "new.example.com", ""))
	e.mustReconcile(route("new", "new.example.com", ""))
	e.pastGrace()
	e.fake.Fail(cftest.Failure{Status: http.StatusInternalServerError, Method: http.MethodDelete, Path: "/dns_records"})
	if err := e.reconcile(route("new", "new.example.com", ""), route("late", "late.example.com", "")); err == nil {
		t.Fatal("failed record removal not reported")
	}
	e.wantOutcomes(map[string]string{"new new.example.com": "", "late late.example.com": ""})
}
