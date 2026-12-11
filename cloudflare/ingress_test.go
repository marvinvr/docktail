package cloudflare

import (
	"net/http"
	"reflect"
	"regexp"
	"testing"
)

func TestIngressOrdering(t *testing.T) {
	routes := []Route{
		route("z", "zeta.example.com", ""),
		route("a", "alpha.example.com", ""),
		route("s", "beta.example.com", "/s"),
		route("l", "beta.example.com", "/longer/path"),
		route("m", "alpha.example.com", "/medium"),
		route("n", "gamma.example.com", "/medium"),
		route("t", "alpha.example.com", "/aaaaaa"), // same length as /medium, same host: by path
	}
	got := desiredRules(routes)
	var keys []string
	for _, r := range got {
		keys = append(keys, r.Hostname+" "+r.Path+" "+r.Service)
	}
	want := []string{
		"beta.example.com " + pathRule("/longer/path") + " http://172.18.0.5:80",
		"alpha.example.com " + pathRule("/aaaaaa") + " http://172.18.0.5:80",
		"alpha.example.com " + pathRule("/medium") + " http://172.18.0.5:80",
		"gamma.example.com " + pathRule("/medium") + " http://172.18.0.5:80",
		"beta.example.com " + pathRule("/s") + " http://172.18.0.5:80",
		"alpha.example.com  http://172.18.0.5:80",
		"zeta.example.com  http://172.18.0.5:80",
		"  http_status:404",
	}
	if !reflect.DeepEqual(keys, want) {
		t.Fatalf("order:\n got %q\nwant %q", keys, want)
	}

	// The same order reaches the API, with the catch-all last.
	e := newEnv(t)
	e.mustReconcile(routes...)
	rules := e.ingress()
	if len(rules) != len(want) {
		t.Fatalf("stored rules = %d, want %d", len(rules), len(want))
	}
	for i, r := range rules {
		if r.Hostname != got[i].Hostname || r.Path != got[i].Path {
			t.Fatalf("stored rule %d = %+v, want %+v", i, r, got[i])
		}
	}
	last := rules[len(rules)-1]
	if last.Hostname != "" || last.Path != "" || last.Service != "http_status:404" {
		t.Fatalf("catch-all = %+v", last)
	}
	wantEqual(t, e.p.Status().Routes, len(routes), "status routes")
}

func TestPathRegexEscaped(t *testing.T) {
	expr := pathRule("/api.v1")
	wantEqual(t, expr, `^/api\.v1(/|$)`, "path rule")
	re := regexp.MustCompile(expr)
	for _, p := range []string{"/api.v1", "/api.v1/", "/api.v1/x"} {
		if !re.MatchString(p) {
			t.Errorf("%s does not match %s", expr, p)
		}
	}
	for _, p := range []string{"/apixv1", "/api.v10", "/x/api.v1", "/api", "/"} {
		if re.MatchString(p) {
			t.Errorf("%s matches %s", expr, p)
		}
	}
	// Every metacharacter is literal.
	odd := "/a+b(c)[d]*?{1}|$^"
	if !regexp.MustCompile(pathRule(odd)).MatchString(odd + "/x") {
		t.Errorf("escaped %q does not match itself", odd)
	}
	wantEqual(t, pathRule(""), "", "empty path")
}

func TestIngressNoTLSVerify(t *testing.T) {
	e := newEnv(t)
	r := route("secure", "secure.example.com", "")
	r.Service = "https://172.18.0.9:8443"
	r.NoTLSVerify = true
	e.mustReconcile(r, route("plain", "plain.example.com", ""))
	for _, rule := range e.ingress() {
		switch rule.Hostname {
		case "secure.example.com":
			wantEqual(t, rule.Service, "https://172.18.0.9:8443", "service")
			if rule.OriginRequest["noTLSVerify"] != true {
				t.Fatalf("originRequest = %v", rule.OriginRequest)
			}
		case "plain.example.com":
			if len(rule.OriginRequest) != 0 {
				t.Fatalf("plain rule has originRequest %v", rule.OriginRequest)
			}
		}
	}
}

func TestIngressNoWriteWhenEqual(t *testing.T) {
	e := newEnv(t)
	insecure := route("secure", "secure.example.com", "")
	insecure.NoTLSVerify = true
	routes := []Route{insecure, route("web", "app.example.com", ""), route("api", "app.example.com", "/api")}
	e.mustReconcile(routes...)
	wantEqual(t, len(e.requests(http.MethodPut, "/configurations")), 1, "PUTs after first reconcile")
	// The fake echoes an empty originRequest on every rule and extra
	// top-level settings, as the real API does; that is not a difference.
	e.mustReconcile(routes...)
	e.mustReconcile(routes[2], routes[0], routes[1]) // order of input does not matter
	wantEqual(t, len(e.requests(http.MethodPut, "/configurations")), 1, "PUTs after unchanged reconciles")

	changed := routes[1]
	changed.Service = "http://172.18.0.6:80"
	e.mustReconcile(routes[0], changed, routes[2])
	wantEqual(t, len(e.requests(http.MethodPut, "/configurations")), 2, "PUTs after a service change")
}

func TestIngressRemovesForeignRule(t *testing.T) {
	e := newEnv(t)
	e.mustReconcile(route("web", "app.example.com", ""))
	tun := e.liveTunnel()
	err := e.fake.SetIngress(tun.ID, `[
		{"hostname":"manual.example.com","service":"http://10.0.0.1:80"},
		{"hostname":"app.example.com","service":"http://172.18.0.5:80"},
		{"service":"http_status:404"}]`)
	if err != nil {
		t.Fatal(err)
	}
	e.mustReconcile(route("web", "app.example.com", ""))
	want := []string{"app.example.com", ""}
	if got := e.ruleHosts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("rules = %q, want %q", got, want)
	}
	logs := e.logs.String()
	wantContains(t, logs, "manual.example.com")
	wantContains(t, logs, "does not manage")
	wantContains(t, logs, `"level":"warn"`)
}

func TestSameRulesIgnoresDefaults(t *testing.T) {
	desired := desiredRules([]Route{route("a", "a.example.com", "")})
	current := []ingressRule{
		{Hostname: "a.example.com", Service: "http://172.18.0.5:80", OriginRequest: map[string]any{"noTLSVerify": false, "connectTimeout": float64(0), "access": map[string]any{}}},
		{Service: "http_status:404", OriginRequest: map[string]any{}},
	}
	if !sameRules(current, desired) {
		t.Fatal("defaults counted as a difference")
	}
	current[0].OriginRequest["httpHostHeader"] = "x"
	if sameRules(current, desired) {
		t.Fatal("a hand-set origin setting was not seen")
	}
}
