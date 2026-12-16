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

// foreignConfig is a tunnel set up by hand: fields DockTail does not know at
// every level, a numeric setting, a rule order that matters and a catch-all
// that is not a 404.
const foreignConfig = `{
	"ingress": [
		{"id":"7","hostname":"Photos.example.com","path":"/api/.*<x>&","service":"http://10.0.0.2:2342","originRequest":{"connectTimeout":30,"noTLSVerify":false,"access":{"required":true,"audTag":["a"]}}},
		{"hostname":"photos.example.com","service":"http://10.0.0.2:2342","futureField":{"n":12345678901234567890}},
		{"hostname":"ssh.example.com","service":"ssh://10.0.0.3:22"},
		{"service":"http_status:418"}
	],
	"originRequest":{"keepAliveTimeout":90},
	"warp-routing":{"enabled":true}
}`

// markRe matches the mark of any host key.
var markRe = regexp.MustCompile(`\(docktail-[a-z0-9]+\)\?$`)

func adoptEnv(t *testing.T, config string) (*env, cftest.Tunnel) {
	t.Helper()
	old := adoptRetryDelay
	adoptRetryDelay = time.Millisecond
	t.Cleanup(func() { adoptRetryDelay = old })
	e := newEnv(t, func(c *Config) { c.Tunnel = "home" })
	tun := e.fake.SeedTunnel(testAccount, "home", false)
	if config != "" {
		if err := e.fake.SetConfig(tun.ID, config); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, r := range e.requests("", "/cfd_tunnel") {
			if r.Method != http.MethodGet && (r.Method != http.MethodPut || !strings.HasSuffix(r.Path, "/configurations")) {
				t.Errorf("adoption sent %s %s", r.Method, r.Path)
			}
		}
	})
	return e, tun
}

// config returns the stored configuration with its rules split into those for
// hosts and the rest. Rules are canonical JSON.
func (e *env) config(id string, hosts ...string) (top string, mine, foreign []string) {
	e.t.Helper()
	tun, _ := e.fake.Tunnel(id)
	return splitConfig(e.t, tun.Config, hosts...)
}

func splitConfig(t *testing.T, config []byte, hosts ...string) (top string, mine, foreign []string) {
	t.Helper()
	canon := func(raw json.RawMessage) string {
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			t.Fatal(err)
		}
		// The fake's GET echoes an empty originRequest, as the real API does.
		if m, ok := v.(map[string]any); ok {
			if o, ok := m["originRequest"].(map[string]any); ok && len(o) == 0 {
				delete(m, "originRequest")
			}
		}
		b, _ := json.Marshal(v)
		return string(b)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(config, &fields); err != nil {
		t.Fatal(err)
	}
	var rules []rawRule
	if err := json.Unmarshal(fields["ingress"], &rules); err != nil {
		t.Fatal(err)
	}
	for _, r := range rules {
		own := false
		for _, h := range hosts {
			own = own || r.Hostname == h
		}
		if own {
			mine = append(mine, strings.TrimSpace(r.Hostname+" "+markRe.ReplaceAllString(r.Path, "")))
		} else {
			foreign = append(foreign, canon(r.raw))
		}
	}
	delete(fields, "ingress")
	b, _ := json.Marshal(fields)
	return canon(b), mine, foreign
}

func (e *env) wantForeignIntact(id, original string, hosts ...string) []string {
	e.t.Helper()
	wantTop, _, want := splitConfig(e.t, []byte(original))
	top, mine, got := e.config(id, hosts...)
	wantEqual(e.t, top, wantTop, "top-level settings")
	wantEqual(e.t, strings.Join(got, "\n"), strings.Join(want, "\n"), "foreign rules")
	return mine
}

func TestAdoptKeepsForeignRules(t *testing.T) {
	// The fake decodes through float64, so leave the huge number to mergeRules.
	config := strings.Replace(foreignConfig, "12345678901234567890", "1234", 1)
	e, tun := adoptEnv(t, config)
	a, b, c := route("a", "a.example.com", ""), route("b", "a.example.com", "/x"), route("c", "c.example.com", "/longer")
	e.mustReconcile(a, b, c)
	mine := e.wantForeignIntact(tun.ID, config, "a.example.com", "c.example.com")
	wantEqual(t, strings.Join(mine, ", "), "c.example.com ^/longer(/|$), a.example.com ^/x(/|$), a.example.com, c.example.com", "own rules")
	var rules []rawRule
	var fields map[string]json.RawMessage
	stored, _ := e.fake.Tunnel(tun.ID)
	_ = json.Unmarshal(stored.Config, &fields)
	_ = json.Unmarshal(fields["ingress"], &rules)
	wantEqual(t, rules[0].Hostname, "c.example.com", "first rule")
	wantEqual(t, rules[3].Service, catchAllService, "a path-only hostname ends in a 404")
	wantEqual(t, rules[4].Hostname, "Photos.example.com", "first foreign rule")
	wantEqual(t, stored.Name, "home", "tunnel name")
	wantEqual(t, e.recordsNamed("a.example.com")[0].Content, tun.ID+".cfargotunnel.com", "CNAME target")
	wantEqual(t, e.readToken(), tun.Token, "token")
	st := e.p.Status()
	wantEqual(t, st.State, StateOK, "state")
	wantEqual(t, st.Routes, 3, "routes: own ones only")
	wantEqual(t, st.TunnelName, "home", "status tunnel name")

	// Idle, and after a restart: no write.
	e.fake.ClearRequests()
	e.mustReconcile(a, b, c)
	e.p = e.newProvider()
	e.mustReconcile(a, b, c)
	if w := e.writes(); len(w) != 0 {
		t.Fatalf("idle writes: %+v", w)
	}

	// Removed one by one: a 404 stays while the record does, then the user's
	// configuration is left.
	e.mustReconcile(c)
	mine = e.wantForeignIntact(tun.ID, config, "a.example.com", "c.example.com")
	wantEqual(t, strings.Join(mine, ", "), "c.example.com ^/longer(/|$), a.example.com, c.example.com", "own rules")
	e.mustReconcile()
	wantEqual(t, len(e.wantForeignIntact(tun.ID, config, "a.example.com", "c.example.com")), 2, "404s during the grace period")
	wantEqual(t, e.p.Status().Routes, 0, "routes")
	e.pastGrace()
	e.mustReconcile() // deletes the records
	e.mustReconcile() // sees that they are gone
	wantEqual(t, len(e.wantForeignIntact(tun.ID, config, "a.example.com", "c.example.com")), 0, "own rules left")
	wantEqual(t, len(e.fake.State().Records), 0, "records left")
}

func TestMergeRulesKeepsRawJSON(t *testing.T) {
	const rule = `{"hostname":"x.example.com","service":"http://a/?b&c","future":12345678901234567890}`
	rules, err := mergeRules([]rawRule{{ingressRule: ingressRule{Hostname: "x.example.com"}, raw: json.RawMessage(rule)}}, ruleMark("k"), nil)
	if err != nil {
		t.Fatal(err)
	}
	wantEqual(t, len(rules), 2, "rules: the foreign one and a catch-all")
	wantEqual(t, string(rules[0].raw), rule, "raw rule")
	wantEqual(t, rules[1].Service, catchAllService, "catch-all")
}

func TestAdoptEmptyTunnel(t *testing.T) {
	e, tun := adoptEnv(t, "")
	e.mustReconcile()
	wantEqual(t, len(e.writes()), 0, "writes without a route")
	e.mustReconcile(route("a", "a.example.com", ""))
	_, mine, foreign := e.config(tun.ID, "a.example.com")
	wantEqual(t, len(mine), 1, "own rules")
	wantEqual(t, strings.Join(foreign, ""), `{"service":"http_status:404"}`, "catch-all")
}

func TestAdoptByID(t *testing.T) {
	e, tun := adoptEnv(t, foreignConfig)
	e.cfg.Tunnel = strings.ToUpper(tun.ID)
	e.p = e.newProvider()
	wantEqual(t, e.p.Status().TunnelName, "", "name before the lookup")
	e.mustReconcile(route("a", "a.example.com", ""))
	// A rename in the dashboard is followed, never undone.
	if err := e.fake.RenameTunnel(tun.ID, "renamed"); err != nil {
		t.Fatal(err)
	}
	e.mustReconcile(route("a", "a.example.com", ""))
	wantEqual(t, e.liveTunnel().Name, "renamed", "tunnel name")
	wantEqual(t, e.p.Status().TunnelName, "renamed", "status tunnel name")
}

func TestAdoptUnusableTunnel(t *testing.T) {
	e, tun := adoptEnv(t, foreignConfig)
	if err := e.fake.SetConfigSrc(tun.ID, "local"); err != nil {
		t.Fatal(err)
	}
	fails := func(want string) {
		t.Helper()
		err := e.reconcile(route("a", "a.example.com", ""))
		if err == nil {
			t.Fatal("Reconcile succeeded")
		}
		wantContains(t, err.Error(), want)
		wantContains(t, err.Error(), "remote management")
		wantEqual(t, e.state(), StateError, "state")
		wantEqual(t, len(e.writes()), 0, "writes")
	}
	fails("locally managed")
	// Migrated: the next reconcile picks it up.
	if err := e.fake.SetConfigSrc(tun.ID, "cloudflare"); err != nil {
		t.Fatal(err)
	}
	e.mustReconcile(route("a", "a.example.com", ""))

	e.fake.ClearRequests()
	e.cfg.Tunnel = "nope"
	e.p = e.newProvider()
	fails(`"nope"`)

	// Deleted while in use: an error, never a new tunnel.
	e.cfg.Tunnel = "home"
	e.p = e.newProvider()
	e.mustReconcile(route("a", "a.example.com", ""))
	if err := e.fake.DeleteTunnel(tun.ID); err != nil {
		t.Fatal(err)
	}
	fails(`"home"`)
	wantEqual(t, len(e.fake.LiveTunnels()), 0, "live tunnels")
}

func TestAdoptForeignHostnameConflicts(t *testing.T) {
	e, tun := adoptEnv(t, foreignConfig)
	if _, err := e.fake.SeedRecord(cftest.Record{Type: "A", Name: "nas.example.com", Content: "192.0.2.9"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.fake.SeedRecord(cftest.Record{Type: "CNAME", Name: "ssh.example.com", Content: "x.example.com", Comment: "managed by docktail (other)"}); err != nil {
		t.Fatal(err)
	}
	before := e.fake.State().Records
	for i := 0; i < 2; i++ { // the second reconcile must not take them over either
		err := e.reconcile(route("p", "photos.example.com", ""), route("n", "nas.example.com", ""), route("s", "ssh.example.com", "/x"), route("ok", "ok.example.com", ""))
		if err == nil {
			t.Fatal("no conflict reported")
		}
		wantContains(t, err.Error(), "photos.example.com (p) is not served: the adopted tunnel has a rule")
	}
	e.wantOutcomes(map[string]string{
		"p photos.example.com": RouteBlockedDNSConflict,
		"n nas.example.com":    RouteBlockedDNSConflict,
		"s ssh.example.com /x": RouteBlockedDNSOtherHost,
		"ok ok.example.com":    "",
	})
	wantEqual(t, e.state(), StateDegraded, "state")
	_, mine, foreign := e.config(tun.ID, "ok.example.com")
	wantEqual(t, len(mine), 1, "own rules")
	wantEqual(t, len(foreign), 4, "foreign rules")
	wantEqual(t, len(e.fake.State().Records), len(before)+1, "records")
	for _, r := range before {
		wantEqual(t, e.recordsNamed(r.Name)[0], r, "foreign record")
	}
}

// afterRequest runs fn once, right after the fake handled the first matching
// request.
func (e *env) afterRequest(method, substr string, fn func()) {
	done := false
	e.fake.OnRequest = func(r cftest.Request) {
		if !done && r.Method == method && strings.Contains(r.Path, substr) {
			done = true
			fn()
		}
	}
}

func TestAdoptRetriesWhenChangedInBetween(t *testing.T) {
	const other = `{"ingress":[{"hostname":"new.example.com","service":"http://10.0.0.9:80"},{"service":"http_status:418"}],"warp-routing":{"enabled":true}}`
	e, tun := adoptEnv(t, foreignConfig)
	e.afterRequest(http.MethodPut, "/configurations", func() { _ = e.fake.SetConfig(tun.ID, other) })
	e.mustReconcile(route("a", "a.example.com", ""))
	mine := e.wantForeignIntact(tun.ID, other, "a.example.com")
	wantEqual(t, len(mine), 1, "own rules")
	wantEqual(t, len(e.requests(http.MethodPut, "/configurations")), 2, "writes")
	wantContains(t, e.logs.String(), "writing again")

	// Someone who overwrites every write: an error, after a few tries.
	e2, tun2 := adoptEnv(t, foreignConfig)
	e2.fake.OnRequest = func(r cftest.Request) {
		if r.Method == http.MethodPut {
			_ = e2.fake.SetConfig(tun2.ID, other)
		}
	}
	err := e2.reconcile(route("a", "a.example.com", ""))
	if err == nil {
		t.Fatal("Reconcile succeeded")
	}
	wantContains(t, err.Error(), "changed by someone else")
	wantEqual(t, len(e2.requests(http.MethodPut, "/configurations")), adoptWrites, "writes")
}

// A rule added for the hostname between the conflict check and the write wins,
// and no record is created.
func TestAdoptForeignRuleAppearsMeanwhile(t *testing.T) {
	const other = `{"ingress":[{"hostname":"a.example.com","service":"http://10.0.0.9:80"},{"service":"http_status:418"}],"warp-routing":{"enabled":true}}`
	e, tun := adoptEnv(t, foreignConfig)
	e.afterRequest(http.MethodGet, "/configurations", func() { _ = e.fake.SetConfig(tun.ID, other) })
	for i := 0; i < 2; i++ {
		if err := e.reconcile(route("a", "a.example.com", "")); err == nil {
			t.Fatal("no conflict reported")
		}
		e.wantOutcomes(map[string]string{"a a.example.com": RouteBlockedDNSConflict})
		e.wantForeignIntact(tun.ID, other)
		wantEqual(t, len(e.requests(http.MethodPost, "/dns_records")), 0, "records created")
	}
}

// A foreign rule that would answer first is moved behind DockTail's; one for
// another hostname is not worth a write.
func TestAdoptOrder(t *testing.T) {
	e, tun := adoptEnv(t, `{"ingress":[{"service":"http_status:418"}]}`)
	r := route("a", "a.example.com", "")
	e.mustReconcile(r)
	own := `{"hostname":"a.example.com","path":"` + ruleMark(e.key()) + `","service":"` + r.Service + `"}`
	for _, tc := range []struct {
		rule string
		puts int
	}{
		{`{"hostname":"other.example.com","service":"http://x"}`, 0},
		{`{"hostname":"*.example.org","service":"http://x"}`, 0},
		{`{"hostname":"*.example.com","service":"http://x"}`, 1},
		{`{"path":"/health","service":"http://x"}`, 1},
		{`{"hostname":"a.example.com","path":"/mine","service":"http://x"}`, 1},
	} {
		if err := e.fake.SetConfig(tun.ID, `{"ingress":[`+tc.rule+`,`+own+`,{"service":"http_status:418"}]}`); err != nil {
			t.Fatal(err)
		}
		e.fake.ClearRequests()
		_ = e.reconcile(r) // the last one is reported, too
		wantEqual(t, len(e.requests(http.MethodPut, "/configurations")), tc.puts, "writes with "+tc.rule)
	}
}

// Two DockTail hosts on one adopted tunnel keep each other's rules and settle.
func TestAdoptTwoHosts(t *testing.T) {
	e, tun := adoptEnv(t, foreignConfig)
	first := e.p
	e.cfg.EngineID = "second-engine"
	second := e.newProvider()
	for i := 0; i < 2; i++ {
		e.p = first
		e.mustReconcile(route("a", "a.example.com", ""), route("a2", "a2.example.com", "/p"))
		e.p = second
		e.mustReconcile(route("b", "b.example.com", "/q"))
	}
	_, mine, foreign := e.config(tun.ID, "a.example.com", "a2.example.com", "b.example.com")
	wantEqual(t, len(mine), 5, "own rules of both, two 404s included")
	wantEqual(t, len(foreign), 4, "foreign rules")
	wantEqual(t, len(e.requests(http.MethodPut, "/configurations")), 2, "writes: one per host")
}

func TestAdoptSwitchFromOwnTunnel(t *testing.T) {
	e, tun := adoptEnv(t, foreignConfig)
	e.cfg.Tunnel = ""
	own := newEnv(t)
	own.mustReconcile() // only to leave a token file of another tunnel behind
	e.cfg.TokenPath = own.token
	e.cfg.Tunnel = "home"
	e.p = e.newProvider()
	e.mustReconcile(route("a", "a.example.com", ""))
	wantEqual(t, own.readToken(), tun.Token, "token")
	wantEqual(t, strings.Count(e.logs.String(), "restart cloudflared once"), 1, "restart hints")
	e.mustReconcile(route("a", "a.example.com", ""))
	wantEqual(t, strings.Count(e.logs.String(), "restart cloudflared once"), 1, "restart hints later")
}

func TestAdoptOriginWarning(t *testing.T) {
	e, tun := adoptEnv(t, foreignConfig)
	connect := func(conns ...cftest.Connection) {
		t.Helper()
		if err := e.fake.SetConnectionList(tun.ID, conns); err != nil {
			t.Fatal(err)
		}
		e.mustReconcile()
		e.advance(connectorOverlap)
		e.mustReconcile()
	}
	here := cftest.Connection{ClientID: "c1", OriginIP: "198.51.100.1"}
	// Two connectors on this host, and one connector on two uplinks, are fine.
	connect(here, cftest.Connection{ClientID: "c2", OriginIP: "198.51.100.1"})
	wantEqual(t, e.state(), StateOK, "state with one origin")
	connect(here, cftest.Connection{ClientID: "c1", OriginIP: "198.51.100.2"})
	wantEqual(t, e.state(), StateOK, "state with one connector")

	connect(here, cftest.Connection{ClientID: "c2", OriginIP: "203.0.113.7"})
	st := e.p.Status()
	wantEqual(t, st.State, StateDegraded, "state with two origins")
	wantContains(t, st.Warning, "2 origin addresses")
	if strings.Contains(st.Warning, "203.0.113.7") {
		t.Fatalf("warning carries an address: %s", st.Warning)
	}
	wantContains(t, e.logs.String(), "203.0.113.7")
	if strings.Contains(e.logs.String(), "CLOUDFLARE_INSTANCE") {
		t.Fatal("the own-tunnel connector error was logged")
	}

	connect(here)
	wantEqual(t, e.state(), StateOK, "state after the other one left")
	wantEqual(t, e.p.Status().Warning, "", "warning")
}
