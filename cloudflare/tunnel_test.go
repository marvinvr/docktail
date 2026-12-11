package cloudflare

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/marvinvr/docktail/cloudflare/cftest"
)

func TestHostKey(t *testing.T) {
	sum := sha256.Sum256([]byte(testEngineID))
	want := hex.EncodeToString(sum[:])[:8]
	for i := 0; i < 3; i++ {
		got, err := HostKey(testEngineID, "")
		if err != nil || got != want {
			t.Fatalf("HostKey = %q, %v; want %q", got, err, want)
		}
	}
	if other, _ := HostKey("another-engine", ""); other == want {
		t.Fatalf("two engine IDs gave the same key %q", other)
	}
	if got, err := HostKey(testEngineID, "myhost1"); err != nil || got != "myhost1" {
		t.Fatalf("HostKey with instance = %q, %v", got, err)
	}
	for _, bad := range []string{"My-Host", "a-b", "UPPER", "with space", "dots.x", strings.Repeat("a", 33)} {
		if _, err := HostKey(testEngineID, bad); err == nil {
			t.Errorf("instance %q accepted", bad)
		}
	}
	if got, err := HostKey(testEngineID, strings.Repeat("a", 32)); err != nil || len(got) != 32 {
		t.Fatalf("32-character instance: %q, %v", got, err)
	}
	if _, err := HostKey("", ""); !errors.Is(err, ErrNoInstance) {
		t.Fatalf("no engine ID, no instance: %v, want ErrNoInstance", err)
	}
}

func TestEngineIDMissing(t *testing.T) {
	_, err := New(Config{APIToken: testToken})
	if !errors.Is(err, ErrNoInstance) {
		t.Fatalf("New without engine ID: %v, want ErrNoInstance", err)
	}
	p, err := New(Config{APIToken: testToken, Instance: "nas1"})
	if err != nil {
		t.Fatalf("New with instance: %v", err)
	}
	st := p.Status()
	wantEqual(t, st.Key, "nas1", "key")
	wantEqual(t, st.State, StateStarting, "state")
	if _, err := New(Config{EngineID: testEngineID}); err == nil {
		t.Fatal("New without API token succeeded")
	}
}

func TestInstanceOverride(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.Instance = "myhost" })
	e.mustReconcile(route("web", "app.example.com", ""))
	wantEqual(t, e.liveTunnel().Name, "docktail-nas-myhost", "tunnel name")
	recs := e.recordsNamed("app.example.com")
	if len(recs) != 1 {
		t.Fatalf("records = %+v", recs)
	}
	wantEqual(t, recs[0].Comment, "managed by docktail (myhost)", "comment")

	// Without a hostname the name is docktail-<key>.
	e2 := newEnv(t, func(c *Config) { c.Instance = "bare"; c.Hostname = "" })
	e2.mustReconcile()
	wantEqual(t, e2.liveTunnel().Name, "docktail-bare", "tunnel name without hostname")
}

func TestLookupSkipsDeletedTunnels(t *testing.T) {
	e := newEnv(t)
	old := e.fake.SeedTunnel(testAccount, "docktail-nas-"+e.key(), true)
	e.mustReconcile(route("web", "app.example.com", ""))

	lists := e.requests(http.MethodGet, "/cfd_tunnel")
	found := false
	for _, r := range lists {
		if strings.HasSuffix(r.Path, "/cfd_tunnel") {
			found = true
			wantContains(t, r.Query, "is_deleted=false")
		}
	}
	if !found {
		t.Fatal("no tunnel list request")
	}
	live := e.liveTunnel()
	if live.ID == old.ID {
		t.Fatal("the deleted tunnel was reused")
	}
	wantEqual(t, len(e.requests(http.MethodPost, "/cfd_tunnel")), 1, "tunnel creates")
}

func TestLookupNoMatchCreates(t *testing.T) {
	e := newEnv(t)
	// A tunnel of another host and an unrelated one are not matches.
	e.fake.SeedTunnel(testAccount, "docktail-other-deadbeef", false)
	e.fake.SeedTunnel(testAccount, "my-own-tunnel", false)
	e.mustReconcile()

	creates := e.requests(http.MethodPost, "/cfd_tunnel")
	wantEqual(t, len(creates), 1, "tunnel creates")
	wantContains(t, creates[0].Body, `"name":"docktail-nas-`+e.key()+`"`)
	st := e.p.Status()
	wantEqual(t, st.TunnelName, "docktail-nas-"+e.key(), "status tunnel name")
	if st.TunnelID == "" {
		t.Fatal("status has no tunnel ID")
	}
	wantContains(t, e.logs.String(), e.key())
	wantContains(t, e.logs.String(), "Created Cloudflare tunnel")

	// A second reconcile and a restarted provider both reuse it.
	e.mustReconcile()
	e.p = e.newProvider()
	e.mustReconcile()
	wantEqual(t, len(e.requests(http.MethodPost, "/cfd_tunnel")), 1, "tunnel creates after restart")
}

func TestLookupOneMatchReuses(t *testing.T) {
	e := newEnv(t)
	seeded := e.fake.SeedTunnel(testAccount, "docktail-nas-"+e.key(), false)
	e.mustReconcile(route("web", "app.example.com", ""))
	wantEqual(t, len(e.requests(http.MethodPost, "/cfd_tunnel")), 0, "tunnel creates")
	wantEqual(t, e.p.Status().TunnelID, seeded.ID, "tunnel ID")
	wantEqual(t, e.recordsNamed("app.example.com")[0].Content, seeded.ID+".cfargotunnel.com", "CNAME target")
}

func TestLookupSeveralMatchesStops(t *testing.T) {
	e := newEnv(t)
	a := e.fake.SeedTunnel(testAccount, "docktail-nas-"+e.key(), false)
	b := e.fake.SeedTunnel(testAccount, "docktail-oldname-"+e.key(), false)
	err := e.reconcile(route("web", "app.example.com", ""))
	if err == nil {
		t.Fatal("Reconcile succeeded with two matching tunnels")
	}
	for _, s := range []string{a.Name, b.Name, a.ID, b.ID, "CLOUDFLARE_INSTANCE"} {
		wantContains(t, err.Error(), s)
	}
	if w := e.writes(); len(w) != 0 {
		t.Fatalf("writes sent: %+v", w)
	}
	wantEqual(t, e.state(), StateError, "state")
	if _, statErr := e.readTokenErr(); statErr == nil {
		t.Fatal("token file written")
	}
}

func TestCreateUsesRemoteConfig(t *testing.T) {
	e := newEnv(t)
	e.mustReconcile()
	creates := e.requests(http.MethodPost, "/cfd_tunnel")
	if len(creates) != 1 {
		t.Fatalf("creates = %d", len(creates))
	}
	wantContains(t, creates[0].Body, `"config_src":"cloudflare"`)
	wantEqual(t, e.liveTunnel().ConfigSrc, "cloudflare", "config_src")
}

func TestRenameOnHostnameChange(t *testing.T) {
	e := newEnv(t)
	e.mustReconcile(route("web", "app.example.com", ""))
	before := e.liveTunnel()
	wantEqual(t, before.Name, "docktail-nas-"+e.key(), "name")

	e.cfg.Hostname = "NAS_2"
	e.p = e.newProvider()
	e.mustReconcile(route("web", "app.example.com", ""))
	after := e.liveTunnel()
	wantEqual(t, after.ID, before.ID, "tunnel ID")
	wantEqual(t, after.Name, "docktail-nas-2-"+e.key(), "name")
	wantEqual(t, len(e.requests(http.MethodPatch, "/cfd_tunnel/")), 1, "renames")
	wantEqual(t, len(e.requests(http.MethodPost, "/cfd_tunnel")), 1, "creates")

	// A name changed behind DockTail's back is restored, same tunnel.
	if err := e.fake.RenameTunnel(after.ID, "docktail-renamed-"+e.key()); err != nil {
		t.Fatal(err)
	}
	e.p = e.newProvider()
	e.mustReconcile(route("web", "app.example.com", ""))
	wantEqual(t, e.liveTunnel().Name, "docktail-nas-2-"+e.key(), "restored name")
	wantEqual(t, e.liveTunnel().ID, before.ID, "tunnel ID")
}

func TestMultiAccount(t *testing.T) {
	e := newEnv(t)
	other := e.fake.SeedZone("example.org", "acct2")
	err := e.reconcile(route("web", "app.example.com", ""))
	if err == nil {
		t.Fatal("Reconcile succeeded with zones of two accounts")
	}
	for _, s := range []string{"acct1", "acct2", "CLOUDFLARE_ACCOUNT_ID"} {
		wantContains(t, err.Error(), s)
	}
	if w := e.writes(); len(w) != 0 {
		t.Fatalf("writes sent: %+v", w)
	}
	wantEqual(t, e.state(), StateError, "state")

	e.cfg.AccountID = "acct2"
	e.p = e.newProvider()
	err = e.reconcile(route("web", "app.example.com", ""), route("org", "app.example.org", ""))
	if err == nil {
		t.Fatal("a hostname of the other account was served")
	}
	wantContains(t, err.Error(), "app.example.com")
	tun := e.liveTunnel()
	wantEqual(t, tun.AccountID, "acct2", "tunnel account")
	recs := e.recordsNamed("app.example.org")
	if len(recs) != 1 || recs[0].ZoneID != other.ID {
		t.Fatalf("records = %+v", recs)
	}
	if len(e.recordsNamed("app.example.com")) != 0 {
		t.Fatal("record created in the other account's zone")
	}
	wantEqual(t, e.state(), StateDegraded, "state")
}

func TestNoZones(t *testing.T) {
	fake := cftest.New(testToken)
	fakesMu.Lock()
	allFakes = append(allFakes, fake)
	fakesMu.Unlock()
	e := newEnv(t)
	// Point the provider at an empty fake.
	srv := newServer(t, fake)
	e.cfg.APIBaseURL = srv + cftest.APIPrefix
	e.p = e.newProvider()
	err := e.reconcile(route("web", "app.example.com", ""))
	if err == nil {
		t.Fatal("Reconcile succeeded without zones")
	}
	wantContains(t, err.Error(), "no zone")
	wantEqual(t, e.state(), StateError, "state")
	if len(fake.LiveTunnels()) != 0 {
		t.Fatal("tunnel created without zones")
	}
}
