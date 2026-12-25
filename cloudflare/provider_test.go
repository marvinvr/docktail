package cloudflare

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/marvinvr/docktail/cloudflare/cftest"
)

func TestTokenFileWritten0444(t *testing.T) {
	e := newEnv(t)
	// A token file left from an earlier run is replaced, not written into:
	// it is read-only.
	if err := os.WriteFile(e.token, []byte("stale"), 0o444); err != nil { //nolint:gosec // the real file is world-readable too
		t.Fatal(err)
	}
	e.mustReconcile(route("web", "app.example.com", ""))
	tun := e.liveTunnel()
	wantEqual(t, e.readToken(), tun.Token, "token file content")
	info, err := os.Stat(e.token)
	if err != nil {
		t.Fatal(err)
	}
	wantEqual(t, info.Mode().Perm(), os.FileMode(0o444), "mode")
	wantEqual(t, len(e.requests(http.MethodGet, "/token")), 1, "token reads")

	// Atomic: written next to the target and renamed, nothing left behind.
	entries, err := os.ReadDir(filepath.Dir(e.token))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(e.token) {
		var names []string
		for _, en := range entries {
			names = append(names, en.Name())
		}
		t.Fatalf("directory holds %q", names)
	}
}

func TestWriteTokenFileFailsCleanly(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	if err := writeTokenFile(filepath.Join(dir, "token"), "x"); err == nil {
		t.Fatal("write into a missing directory succeeded")
	}
}

func TestTokenFileRewrittenOnlyWhenChanged(t *testing.T) {
	e := newEnv(t)
	routes := []Route{route("web", "app.example.com", "")}
	e.mustReconcile(routes...)
	want := e.readToken()
	first, _ := os.Stat(e.token)

	e.mustReconcile(routes...)
	second, _ := os.Stat(e.token)
	if !os.SameFile(first, second) {
		t.Fatal("unchanged token file was rewritten")
	}

	// Changed content: rewritten.
	if err := os.Chmod(e.token, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.token, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.mustReconcile(routes...)
	wantEqual(t, e.readToken(), want, "content after tampering")
	info, _ := os.Stat(e.token)
	wantEqual(t, info.Mode().Perm(), os.FileMode(0o444), "mode after tampering")

	// Vanished (tmpfs emptied): rewritten.
	if err := os.Remove(e.token); err != nil {
		t.Fatal(err)
	}
	e.mustReconcile(routes...)
	wantEqual(t, e.readToken(), want, "content after removal")

	// Read again only when the file had to be written, and now and then.
	wantEqual(t, len(e.requests(http.MethodGet, "/token")), 3, "token reads")
	e.mustReconcile(routes...)
	wantEqual(t, len(e.requests(http.MethodGet, "/token")), 3, "token reads while nothing changed")
}

func TestTokenWrittenAfterRoutes(t *testing.T) {
	e := newEnv(t)
	e.fake.Fail(cftest.Failure{Status: http.StatusInternalServerError, Method: http.MethodPut, Path: "/configurations"})
	if err := e.reconcile(route("web", "app.example.com", "")); err == nil {
		t.Fatal("Reconcile succeeded with a failing ingress write")
	}
	if _, err := e.readTokenErr(); err == nil {
		t.Fatal("token written before the routes")
	}
	wantEqual(t, e.state(), StateError, "state")

	e.fake.Fail(cftest.Failure{Mode: "up"})
	e.mustReconcile(route("web", "app.example.com", ""))
	wantEqual(t, e.readToken(), e.liveTunnel().Token, "token after the routes")
	wantEqual(t, e.state(), StateOK, "state")
}

// liveSetup publishes two routes and returns them with the token file's
// info, for the failure tests.
func liveSetup(t *testing.T, e *env) ([]Route, os.FileInfo) {
	t.Helper()
	routes := []Route{route("web", "app.example.com", ""), route("api", "api.example.com", "")}
	e.mustReconcile(routes...)
	info, err := os.Stat(e.token)
	if err != nil {
		t.Fatal(err)
	}
	return routes, info
}

func TestAPIUnreachableRetries(t *testing.T) {
	cases := []struct {
		name string
		fail cftest.Failure
	}{
		{"connection dropped", cftest.Failure{Mode: "down"}},
		{"5xx", cftest.Failure{Status: http.StatusServiceUnavailable}},
		{"rate limited", cftest.Failure{Status: http.StatusTooManyRequests}},
		{"hanging", cftest.Failure{Mode: "hang"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.p.deadline = 500 * time.Millisecond
			routes, before := liveSetup(t, e)
			rulesBefore := e.ruleHosts()
			e.fake.Fail(tc.fail)

			// Drop a route while the API is down: nothing may be removed.
			start := time.Now()
			err := e.reconcile(routes[0])
			if err == nil {
				t.Fatal("Reconcile succeeded with the API down")
			}
			if took := time.Since(start); took > 5*time.Second {
				t.Fatalf("Reconcile took %s with a %s deadline", took, e.p.deadline)
			}
			wantEqual(t, e.state(), StateError, "state")
			if e.p.Status().LastError == "" {
				t.Fatal("no last error")
			}
			after, statErr := os.Stat(e.token)
			if statErr != nil || !os.SameFile(before, after) {
				t.Fatalf("token file touched: %v", statErr)
			}

			e.fake.Fail(cftest.Failure{Mode: "up"})
			if got := e.ruleHosts(); !reflect.DeepEqual(got, rulesBefore) {
				t.Fatalf("rules changed while down: %q", got)
			}
			e.mustReconcile(routes[0])
			wantEqual(t, e.state(), StateOK, "state after recovery")
			wantEqual(t, e.p.Status().LastError, "", "last error after recovery")
			want := []string{"app.example.com", ""}
			if got := e.ruleHosts(); !reflect.DeepEqual(got, want) {
				t.Fatalf("rules after recovery = %q", got)
			}
		})
	}

	t.Run("connection refused", func(t *testing.T) {
		e := newEnv(t)
		_, _ = liveSetup(t, e)
		e.cfg.APIBaseURL = closedURL(t) + cftest.APIPrefix
		p := e.newProvider()
		if err := p.Reconcile(context.Background(), nil); err == nil {
			t.Fatal("Reconcile succeeded against a closed port")
		}
		wantEqual(t, p.Status().State, StateError, "state")
		wantEqual(t, len(e.ruleHosts()), 3, "rules")
	})
}

func TestTransientErrorKeepsRoutes(t *testing.T) {
	e := newEnv(t)
	routes, before := liveSetup(t, e)
	rulesBefore := e.ruleHosts()
	e.fake.ClearRequests()

	// The new route needs a lookup by name; that one lookup fails with a
	// 500 while another route is being dropped.
	e.fake.Fail(cftest.Failure{Status: http.StatusInternalServerError, Count: 1, Method: http.MethodGet, Path: "/dns_records", Query: "name.exact"})
	err := e.reconcile(routes[0], route("new", "new.example.com", ""))
	if err == nil {
		t.Fatal("Reconcile succeeded")
	}
	wantContains(t, err.Error(), "new.example.com")
	if n := len(e.requests(http.MethodPut, "/configurations")); n != 0 {
		t.Fatalf("%d config PUTs", n)
	}
	if n := len(e.requests(http.MethodDelete, "")); n != 0 {
		t.Fatalf("%d DELETEs", n)
	}
	if got := e.ruleHosts(); !reflect.DeepEqual(got, rulesBefore) {
		t.Fatalf("rules changed: %q", got)
	}
	wantEqual(t, len(e.recordsNamed("api.example.com")), 1, "records of the dropped route")
	wantEqual(t, e.state(), StateError, "state")
	after, _ := os.Stat(e.token)
	if !os.SameFile(before, after) {
		t.Fatal("token file touched")
	}

	// Next reconcile converges; the dropped route's record goes after the
	// grace period.
	e.mustReconcile(routes[0], route("new", "new.example.com", ""))
	want := []string{"app.example.com", "new.example.com", ""}
	if got := e.ruleHosts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("rules = %q, want %q", got, want)
	}
	e.pastGrace()
	e.mustReconcile(routes[0], route("new", "new.example.com", ""))
	wantEqual(t, len(e.recordsNamed("api.example.com")), 0, "records of the dropped route")
}

func TestAPIUnreachableAtStartup(t *testing.T) {
	e := newEnv(t)
	e.cfg.APIBaseURL = closedURL(t) + cftest.APIPrefix
	p, err := New(e.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	wantEqual(t, p.Status().State, StateStarting, "state before the first reconcile")
	if err := p.Reconcile(context.Background(), []Route{route("web", "app.example.com", "")}); err == nil {
		t.Fatal("Reconcile succeeded against a closed port")
	}
	wantEqual(t, p.Status().State, StateError, "state")
	if _, err := e.readTokenErr(); err == nil {
		t.Fatal("token file written")
	}
}

func TestReconcileHonoursCallerContext(t *testing.T) {
	e := newEnv(t)
	e.fake.Fail(cftest.Failure{Mode: "hang"})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := e.p.Reconcile(ctx, nil); err == nil {
		t.Fatal("Reconcile succeeded against a hanging API")
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("Reconcile took %s", took)
	}
	e.fake.Fail(cftest.Failure{Mode: "up"})
}

func TestTunnelRecreated(t *testing.T) {
	e := newEnv(t)
	routes := []Route{route("web", "app.example.com", ""), route("api", "app.example.com", "/api")}
	e.mustReconcile(routes...)
	old := e.liveTunnel()
	recBefore := e.recordsNamed("app.example.com")[0]
	if err := e.fake.DeleteTunnel(old.ID); err != nil {
		t.Fatal(err)
	}

	e.mustReconcile(routes...)
	tun := e.liveTunnel()
	if tun.ID == old.ID {
		t.Fatal("tunnel not recreated")
	}
	wantEqual(t, tun.Name, old.Name, "name")
	rec := e.recordsNamed("app.example.com")[0]
	wantEqual(t, rec.ID, recBefore.ID, "record ID")
	wantEqual(t, rec.Content, tun.ID+".cfargotunnel.com", "CNAME target")
	wantEqual(t, e.readToken(), tun.Token, "token file")
	if tun.Token == old.Token {
		t.Fatal("token unchanged")
	}
	if len(e.ingress()) != 3 {
		t.Fatalf("new tunnel rules = %q", e.ruleHosts())
	}
	logs := e.logs.String()
	wantContains(t, logs, "docker restart")
	wantEqual(t, e.p.Status().TunnelID, tun.ID, "status tunnel ID")
	wantEqual(t, e.state(), StateOK, "state")
}

func TestTunnelRecreatedWhileDockTailWasDown(t *testing.T) {
	e := newEnv(t)
	e.mustReconcile(route("web", "app.example.com", ""))
	old := e.liveTunnel()
	if err := e.fake.DeleteTunnel(old.ID); err != nil {
		t.Fatal(err)
	}
	// A fresh process finds no tunnel but an old token file: the connector
	// needs the restart hint too.
	e.p = e.newProvider()
	e.mustReconcile(route("web", "app.example.com", ""))
	wantEqual(t, e.readToken(), e.liveTunnel().Token, "token file")
	wantEqual(t, strings.Count(e.logs.String(), "docker restart"), 1, "restart hints")
}

func TestTunnelNotFoundDropsCache(t *testing.T) {
	e := newEnv(t)
	e.mustReconcile(route("web", "app.example.com", ""))
	tun := e.liveTunnel()
	// One 404 on the cached tunnel: looked up again in the same reconcile,
	// found (it still exists), nothing recreated.
	e.fake.Fail(cftest.Failure{Status: http.StatusNotFound, Count: 1, Method: http.MethodGet, Path: "/cfd_tunnel/" + tun.ID})
	e.mustReconcile(route("web", "app.example.com", ""))
	wantEqual(t, e.liveTunnel().ID, tun.ID, "tunnel ID")
	wantEqual(t, len(e.requests(http.MethodPost, "/cfd_tunnel")), 1, "tunnel creates")

	// A 404 on the configuration read: an error now, a fresh lookup next time.
	e.fake.Fail(cftest.Failure{Status: http.StatusNotFound, Count: 1, Method: http.MethodGet, Path: "/configurations"})
	if err := e.reconcile(route("web", "app.example.com", "")); err == nil {
		t.Fatal("Reconcile succeeded with a 404 on the configuration")
	}
	if e.p.tun != nil {
		t.Fatal("tunnel cache kept after a 404")
	}
	lists := len(e.requests(http.MethodGet, "/cfd_tunnel"))
	e.mustReconcile(route("web", "app.example.com", ""))
	if len(e.requests(http.MethodGet, "/cfd_tunnel")) <= lists {
		t.Fatal("no fresh lookup after the 404")
	}
	wantEqual(t, e.liveTunnel().ID, tun.ID, "tunnel ID")
}

func TestDNSLookupRejectionAborts(t *testing.T) {
	e := newEnv(t)
	routes, _ := liveSetup(t, e)
	e.fake.ClearRequests()
	// A 400 on a lookup is not a verdict on one hostname: abort, remove nothing.
	e.fake.Fail(cftest.Failure{Status: http.StatusBadRequest, Count: 1, Method: http.MethodGet, Path: "/dns_records", Query: "name.exact"})
	if err := e.reconcile(routes[0], route("new", "new.example.com", "")); err == nil {
		t.Fatal("Reconcile succeeded")
	}
	wantEqual(t, e.state(), StateError, "state")
	wantEqual(t, len(e.requests(http.MethodPut, "/configurations")), 0, "config PUTs")

	// A rejected create drops only that hostname.
	e.fake.Fail(cftest.Failure{Status: http.StatusBadRequest, Code: 81053, Count: 1, Method: http.MethodPost, Path: "/dns_records"})
	err := e.reconcile(routes[0], route("new", "new.example.com", ""))
	if err == nil {
		t.Fatal("rejected create not reported")
	}
	wantContains(t, err.Error(), "new.example.com")
	e.wantOutcomes(map[string]string{"web app.example.com": "", "new new.example.com": RouteBlockedDNSRejected})
	wantEqual(t, e.p.Status().Routes, 1, "routes")
	wantEqual(t, e.state(), StateDegraded, "state")
}

func TestFirstStartNoRestartHint(t *testing.T) {
	e := newEnv(t)
	e.mustReconcile(route("web", "app.example.com", ""))
	if strings.Contains(e.logs.String(), "docker restart") {
		t.Fatal("restart hint on a first start")
	}
}

func TestConnectionChecks(t *testing.T) {
	e := newEnv(t)
	e.mustReconcile()
	e.mustReconcile()
	wantEqual(t, strings.Count(e.logs.String(), "No cloudflared is connected"), 1, "zero-connection warnings")
	wantEqual(t, e.p.Status().Connections, 0, "connections")

	tun := e.liveTunnel()
	if err := e.fake.SetConnections(tun.ID, "client-a"); err != nil {
		t.Fatal(err)
	}
	e.mustReconcile()
	wantEqual(t, e.p.Status().Connections, 2, "connections")

	// Gone again: warned again (a state change).
	if err := e.fake.SetConnections(tun.ID); err != nil {
		t.Fatal(err)
	}
	e.mustReconcile()
	wantEqual(t, strings.Count(e.logs.String(), "No cloudflared is connected"), 2, "zero-connection warnings")

	// Two connectors: reported once they overlap for connectorOverlap, once.
	if err := e.fake.SetConnections(tun.ID, "client-a", "client-b"); err != nil {
		t.Fatal(err)
	}
	const msg = "Several cloudflared connectors"
	for i := 0; i < 5; i++ { // an event burst: many reconciles, little time
		e.mustReconcile()
	}
	e.advance(connectorOverlap - time.Second)
	e.mustReconcile()
	wantEqual(t, strings.Count(e.logs.String(), msg), 0, "duplicate-connector errors before the overlap time")
	e.advance(time.Second)
	e.mustReconcile()
	wantEqual(t, strings.Count(e.logs.String(), msg), 1, "duplicate-connector errors after the overlap time")
	e.advance(time.Minute)
	e.mustReconcile()
	wantEqual(t, strings.Count(e.logs.String(), msg), 1, "duplicate-connector errors later")
	wantContains(t, e.logs.String(), "CLOUDFLARE_INSTANCE")
	wantEqual(t, e.p.Status().Connections, 4, "connections")

	// Clears, and the clock starts again.
	if err := e.fake.SetConnections(tun.ID, "client-a"); err != nil {
		t.Fatal(err)
	}
	e.mustReconcile()
	if err := e.fake.SetConnections(tun.ID, "client-a", "client-b"); err != nil {
		t.Fatal(err)
	}
	e.mustReconcile()
	e.advance(connectorOverlap - time.Second)
	e.mustReconcile()
	wantEqual(t, strings.Count(e.logs.String(), msg), 1, "duplicate-connector errors before a new overlap")
	e.advance(time.Second)
	e.mustReconcile()
	wantEqual(t, strings.Count(e.logs.String(), msg), 2, "duplicate-connector errors after a new overlap")

	// A connector pending a reconnect (a cloudflared restart) does not count.
	if err := e.fake.SetConnectionList(tun.ID, []cftest.Connection{
		{ClientID: "client-a"}, {ClientID: "client-a"},
		{ClientID: "client-old", IsPendingReconnect: true},
	}); err != nil {
		t.Fatal(err)
	}
	e.mustReconcile()
	e.advance(2 * connectorOverlap)
	e.mustReconcile()
	wantEqual(t, strings.Count(e.logs.String(), msg), 2, "duplicate-connector errors with a pending connector")
	wantEqual(t, e.p.Status().Connections, 2, "active connections")
}

func TestEmptyRoutes(t *testing.T) {
	e := newEnv(t)
	e.mustReconcile(route("web", "app.example.com", ""), route("api", "api.example.com", "/v1"))
	tun := e.liveTunnel()
	token := e.readToken()

	e.mustReconcile()
	want := []string{""}
	if got := e.ruleHosts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("rules = %q, want only the catch-all", got)
	}
	e.pastGrace()
	e.mustReconcile()
	for _, r := range e.fake.State().Records {
		if r.Comment == recordComment(e.key()) {
			t.Fatalf("owned record left: %+v", r)
		}
	}
	wantEqual(t, e.liveTunnel().ID, tun.ID, "tunnel")
	wantEqual(t, e.readToken(), token, "token file")
	wantEqual(t, e.p.Status().Routes, 0, "status routes")
	wantEqual(t, e.state(), StateOK, "state")
}

func TestStatusSnapshot(t *testing.T) {
	e := newEnv(t)
	st := e.p.Status()
	wantEqual(t, st.State, StateStarting, "initial state")
	wantEqual(t, st.TunnelName, "docktail-nas-"+e.key(), "initial tunnel name")

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 50; i++ {
			_ = e.p.Status()
		}
	}()
	e.mustReconcile(route("web", "app.example.com", ""))
	<-done
	st = e.p.Status()
	wantEqual(t, st.State, StateOK, "state")
	wantEqual(t, st.Routes, 1, "routes")
	if st.LastSuccessAt.IsZero() || st.TunnelID == "" {
		t.Fatalf("status = %+v", st)
	}
}

func TestNeverDeletesTunnel(t *testing.T) {
	// Every scenario that could tempt a delete: routes removed, the tunnel
	// deleted and recreated, several matches, the API failing.
	e := newEnv(t)
	e.mustReconcile(route("web", "app.example.com", ""))
	_ = e.fake.DeleteTunnel(e.liveTunnel().ID)
	e.mustReconcile(route("web", "app.example.com", ""))
	e.mustReconcile()
	e.fake.SeedTunnel(testAccount, "docktail-dup-"+e.key(), false)
	e.p = e.newProvider()
	_ = e.reconcile()
	for _, r := range e.fake.Requests() {
		if r.Method == http.MethodDelete && tunnelDeleteRe.MatchString(r.Path) {
			t.Fatalf("tunnel DELETE sent: %s", r.Path)
		}
	}
	// And across every fake of the suite so far (TestMain checks again
	// after the last test).
	if bad := tunnelDeletes(); len(bad) > 0 {
		t.Fatalf("tunnel DELETEs in the suite: %v", bad)
	}
}

// closedURL returns an http URL nothing listens on.
func closedURL(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return "http://" + addr
}
