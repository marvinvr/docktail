package cftest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type apiResp struct {
	Success    bool                 `json:"success"`
	Errors     []struct{ Code int } `json:"errors"`
	Result     json.RawMessage      `json:"result"`
	ResultInfo struct {
		TotalPages int `json:"total_pages"`
		Count      int `json:"count"`
	} `json:"result_info"`
}

func call(t *testing.T, srv *httptest.Server, token, method, path, body string) (int, apiResp) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, srv.URL+APIPrefix+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out apiResp
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestFakeRejectsBadToken(t *testing.T) {
	f := New("good")
	f.SeedZone("example.com", "acct")
	srv := httptest.NewServer(f)
	defer srv.Close()
	if code, _ := call(t, srv, "bad", http.MethodGet, "/zones", ""); code != http.StatusUnauthorized {
		t.Fatalf("bad token: %d", code)
	}
	if code, r := call(t, srv, "good", http.MethodGet, "/zones", ""); code != http.StatusOK || !r.Success {
		t.Fatalf("good token: %d", code)
	}
}

func TestFakeTunnelNamesUnique(t *testing.T) {
	f := New()
	f.SeedZone("example.com", "acct")
	srv := httptest.NewServer(f)
	defer srv.Close()
	body := `{"name":"docktail-a-1","config_src":"cloudflare"}`
	if code, _ := call(t, srv, "x", http.MethodPost, "/accounts/acct/cfd_tunnel", body); code != http.StatusOK {
		t.Fatalf("create: %d", code)
	}
	if code, _ := call(t, srv, "x", http.MethodPost, "/accounts/acct/cfd_tunnel", body); code != http.StatusConflict {
		t.Fatalf("duplicate create: %d", code)
	}
	tun := f.LiveTunnels()[0]
	if err := f.DeleteTunnel(tun.ID); err != nil {
		t.Fatal(err)
	}
	// A deleted tunnel's name is free again, and the deleted one is only
	// listed without is_deleted=false.
	if code, _ := call(t, srv, "x", http.MethodPost, "/accounts/acct/cfd_tunnel", body); code != http.StatusOK {
		t.Fatalf("create after delete: %d", code)
	}
	_, all := call(t, srv, "x", http.MethodGet, "/accounts/acct/cfd_tunnel", "")
	_, live := call(t, srv, "x", http.MethodGet, "/accounts/acct/cfd_tunnel?is_deleted=false", "")
	if all.ResultInfo.Count != 2 || live.ResultInfo.Count != 1 {
		t.Fatalf("listed %d / %d", all.ResultInfo.Count, live.ResultInfo.Count)
	}
	if all.ResultInfo.TotalPages != 0 {
		t.Fatal("tunnel list sends total_pages; the real API does not")
	}
	if code, _ := call(t, srv, "x", http.MethodGet, "/accounts/acct/cfd_tunnel/"+tun.ID+"/token", ""); code != http.StatusNotFound {
		t.Fatalf("token of a deleted tunnel: %d", code)
	}
}

func TestFakeCNAMEExclusive(t *testing.T) {
	f := New()
	z := f.SeedZone("example.com", "acct")
	srv := httptest.NewServer(f)
	defer srv.Close()
	path := "/zones/" + z.ID + "/dns_records"
	if code, _ := call(t, srv, "x", http.MethodPost, path, `{"type":"A","name":"a.example.com","content":"192.0.2.1"}`); code != http.StatusOK {
		t.Fatalf("A: %d", code)
	}
	code, r := call(t, srv, "x", http.MethodPost, path, `{"type":"CNAME","name":"a.example.com","content":"x.cfargotunnel.com","proxied":true}`)
	if code != http.StatusBadRequest || len(r.Errors) == 0 || r.Errors[0].Code != 81053 {
		t.Fatalf("CNAME next to A: %d %+v", code, r.Errors)
	}
	if code, _ := call(t, srv, "x", http.MethodPost, path, `{"type":"CNAME","name":"b.other.com","content":"x"}`); code != http.StatusBadRequest {
		t.Fatalf("record outside the zone: %d", code)
	}
}

func TestFakePaginationAndFilters(t *testing.T) {
	f := New()
	z := f.SeedZone("example.com", "acct")
	for i := 0; i < 7; i++ {
		comment := ""
		if i%2 == 0 {
			comment = "managed by docktail (k)"
		}
		if _, err := f.SeedRecord(Record{Name: fmt.Sprintf("r%d.example.com", i), Content: "x", Comment: comment}); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(f)
	defer srv.Close()
	path := "/zones/" + z.ID + "/dns_records"
	_, p1 := call(t, srv, "x", http.MethodGet, path+"?per_page=3&page=1", "")
	_, p3 := call(t, srv, "x", http.MethodGet, path+"?per_page=3&page=3", "")
	if p1.ResultInfo.TotalPages != 3 || p1.ResultInfo.Count != 3 || p3.ResultInfo.Count != 1 {
		t.Fatalf("pages: %+v %+v", p1.ResultInfo, p3.ResultInfo)
	}
	_, byComment := call(t, srv, "x", http.MethodGet, path+"?comment.exact=MANAGED+by+docktail+%28k%29", "")
	if byComment.ResultInfo.Count != 4 {
		t.Fatalf("comment filter: %d", byComment.ResultInfo.Count)
	}
	_, byName := call(t, srv, "x", http.MethodGet, path+"?name.exact=r3.example.com", "")
	if byName.ResultInfo.Count != 1 {
		t.Fatalf("name filter: %d", byName.ResultInfo.Count)
	}
}

func TestFakeFailuresAndReset(t *testing.T) {
	f := New()
	f.SeedZone("example.com", "acct")
	f.MarkInitial()
	srv := httptest.NewServer(f)
	defer srv.Close()
	f.Fail(Failure{Status: 503, Count: 2, Path: "/zones"})
	for i := 0; i < 2; i++ {
		if code, _ := call(t, srv, "x", http.MethodGet, "/zones", ""); code != 503 {
			t.Fatalf("failure %d: %d", i, code)
		}
	}
	if code, _ := call(t, srv, "x", http.MethodGet, "/zones", ""); code != 200 {
		t.Fatalf("after the count: %d", code)
	}
	if n := len(f.Requests()); n != 3 {
		t.Fatalf("logged %d requests", n)
	}
	f.SeedZone("example.org", "acct")
	f.Reset()
	if n := len(f.State().Zones); n != 1 || len(f.Requests()) != 0 {
		t.Fatalf("after reset: %d zones, %d requests", n, len(f.Requests()))
	}
}

func TestFakeAdminRoutes(t *testing.T) {
	f := New()
	srv := httptest.NewServer(f)
	defer srv.Close()
	post := func(path, body string) int {
		resp, err := srv.Client().Post(srv.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if c := post("/_fake/seed", `{"zones":[{"name":"example.com","account_id":"a"}],"tunnels":[{"account_id":"a","name":"docktail-x-k"}],"records":[{"name":"f.example.com","type":"A","content":"192.0.2.1"}]}`); c != 200 {
		t.Fatalf("seed: %d", c)
	}
	st := f.State()
	if len(st.Zones) != 1 || len(st.Tunnels) != 1 || len(st.Records) != 1 {
		t.Fatalf("state = %+v", st)
	}
	if c := post("/_fake/connections", `{"client_ids":["c1","c2"]}`); c != 200 {
		t.Fatalf("connections: %d", c)
	}
	if n := len(f.LiveTunnels()[0].Connections); n != 4 {
		t.Fatalf("connections = %d", n)
	}
	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/_fake/tunnels/"+st.Tunnels[0].ID, nil)
	resp, err := srv.Client().Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("delete tunnel: %v %v", err, resp)
	}
	_ = resp.Body.Close()
	if len(f.LiveTunnels()) != 0 || len(f.Requests()) != 0 {
		t.Fatal("admin delete not applied, or logged as an API request")
	}
	if c := post("/_fake/fail", `{"mode":"down"}`); c != 200 {
		t.Fatalf("fail: %d", c)
	}
	if c := post("/_fake/fail", `{"mode":"up"}`); c != 200 {
		t.Fatalf("up: %d", c)
	}
}
