// Package cftest is an in-memory fake of the slice of the Cloudflare API v4
// that DockTail's Cloudflare provider uses: zones, Cloudflare Tunnels (with
// remote configuration, tokens and connections) and DNS records.
//
// It is an http.Handler. API routes live under /client/v4; test hooks live
// under /_fake. Unit tests wrap it in httptest.NewServer, the Docker e2e
// serves it from test/fakecloudflare. It rejects what the real API rejects
// where DockTail relies on it (duplicate tunnel names, a CNAME next to
// another record at the same name, bad tokens) and keeps a request log.
//
// Standard library only, so it never pulls test dependencies into the
// binary that imports it.
package cftest

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// APIPrefix is the path the API routes are served under.
const APIPrefix = "/client/v4"

// Zone is a DNS zone visible to the token.
type Zone struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	AccountID string `json:"account_id"`
}

// Connection is one connector connection to a tunnel.
type Connection struct {
	ID                 string    `json:"id"`
	ClientID           string    `json:"client_id"`
	ColoName           string    `json:"colo_name"`
	OpenedAt           time.Time `json:"opened_at"`
	OriginIP           string    `json:"origin_ip"` // "" = 192.0.2.1
	IsPendingReconnect bool      `json:"is_pending_reconnect"`
}

// Tunnel is a Cloudflare Tunnel.
type Tunnel struct {
	ID            string          `json:"id"`
	AccountID     string          `json:"account_id"`
	Name          string          `json:"name"`
	ConfigSrc     string          `json:"config_src"`
	CreatedAt     time.Time       `json:"created_at"`
	DeletedAt     *time.Time      `json:"deleted_at"`
	Connections   []Connection    `json:"connections"`
	Secret        string          `json:"secret"`
	Config        json.RawMessage `json:"config"` // the "config" object last PUT; nil = never
	ConfigVersion int             `json:"config_version"`
	Token         string          `json:"token"`
}

// Record is a DNS record.
type Record struct {
	ID       string `json:"id"`
	ZoneID   string `json:"zone_id"`
	ZoneName string `json:"zone_name"`
	Type     string `json:"type"`
	Name     string `json:"name"`
	Content  string `json:"content"`
	Proxied  bool   `json:"proxied"`
	TTL      int    `json:"ttl"`
	Comment  string `json:"comment"`
}

// Request is one API request as the fake saw it.
type Request struct {
	Method string `json:"method"`
	Path   string `json:"path"` // without APIPrefix
	Query  string `json:"query"`
	Body   string `json:"body"`
	Status int    `json:"status"` // 0 = the connection was dropped
}

// State is a snapshot of everything the fake holds.
type State struct {
	Zones   []Zone   `json:"zones"`
	Tunnels []Tunnel `json:"tunnels"`
	Records []Record `json:"records"`
}

// Failure makes API requests fail.
//
//   - Mode "down": every API request has its connection dropped, until
//     cleared.
//   - Mode "hang": every API request blocks until the client gives up, until
//     cleared.
//   - Status > 0: the next Count matching requests (every one, when Count is
//     0) are answered with Status and an error envelope carrying Code (0 =
//     10000+Status).
//   - Mode "null": matching requests are answered with a success that has no
//     result, and do nothing.
//
// Method, Path (a substring of the path without APIPrefix) and Query (a
// substring of the raw query) narrow which requests match. A Failure with neither Mode nor Status, or Mode "up",
// clears every failure.
type Failure struct {
	Mode   string `json:"mode,omitempty"`
	Status int    `json:"status,omitempty"`
	Code   int    `json:"code,omitempty"`
	Count  int    `json:"count,omitempty"`
	Method string `json:"method,omitempty"`
	Path   string `json:"path,omitempty"`
	Query  string `json:"query,omitempty"`
}

// Server is the fake. The zero value is not usable; call New.
type Server struct {
	mu       sync.Mutex
	tokens   map[string]bool
	state    State
	initial  State
	hidden   map[string]bool // zones the token does not see, by name
	requests []Request
	failures []*Failure
	// OnRequest, when set, is called for every API request (after it was
	// answered). Set it before serving.
	OnRequest func(Request)
}

// New returns an empty fake. tokens are the accepted API tokens; with none,
// any non-empty bearer token is accepted.
func New(tokens ...string) *Server {
	s := &Server{tokens: map[string]bool{}}
	for _, t := range tokens {
		s.tokens[t] = true
	}
	return s
}

// ---- Go test hooks ----

// SeedZone adds a zone and returns it.
func (s *Server) SeedZone(name, accountID string) Zone {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seedZoneLocked(Zone{Name: name, AccountID: accountID})
}

func (s *Server) seedZoneLocked(z Zone) Zone {
	if z.ID == "" {
		z.ID = newHexID()
	}
	z.Name = strings.ToLower(strings.TrimSuffix(z.Name, "."))
	s.state.Zones = append(s.state.Zones, z)
	return z
}

// SeedTunnel adds a tunnel (remotely managed) and returns it.
func (s *Server) SeedTunnel(accountID, name string, deleted bool) Tunnel {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.newTunnelLocked(accountID, name, "cloudflare")
	if deleted {
		now := time.Now().UTC()
		t.DeletedAt = &now
	}
	return *t
}

// SeedRecord adds a DNS record without the API's validation. ZoneID may be
// empty when the name lies in a known zone.
func (s *Server) SeedRecord(r Record) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seedRecordLocked(r)
}

func (s *Server) seedRecordLocked(r Record) (Record, error) {
	r.Name = strings.ToLower(strings.TrimSuffix(r.Name, "."))
	var z *Zone
	for i := range s.state.Zones {
		zz := &s.state.Zones[i]
		if (r.ZoneID != "" && zz.ID == r.ZoneID) || (r.ZoneID == "" && r.ZoneName != "" && zz.Name == r.ZoneName) ||
			(r.ZoneID == "" && r.ZoneName == "" && inZone(r.Name, zz.Name)) {
			if z == nil || len(zz.Name) > len(z.Name) {
				z = zz
			}
		}
	}
	if z == nil {
		return Record{}, fmt.Errorf("cftest: no zone for record %s", r.Name)
	}
	r.ZoneID, r.ZoneName = z.ID, z.Name
	if r.ID == "" {
		r.ID = newHexID()
	}
	if r.Type == "" {
		r.Type = "CNAME"
	}
	if r.TTL == 0 {
		r.TTL = 1
	}
	s.state.Records = append(s.state.Records, r)
	return r, nil
}

// SetConnections replaces the tunnel's connections: two connections per
// client ID, the way one connector holds several. An empty tunnelID applies
// to every live tunnel.
func (s *Server) SetConnections(tunnelID string, clientIDs ...string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	found := false
	for i := range s.state.Tunnels {
		t := &s.state.Tunnels[i]
		if (tunnelID == "" && t.DeletedAt == nil) || t.ID == tunnelID {
			found = true
			t.Connections = nil
			for _, c := range clientIDs {
				for n := 0; n < 2; n++ {
					t.Connections = append(t.Connections, Connection{ID: newUUID(), ClientID: c, ColoName: "zrh", OpenedAt: time.Now().UTC()})
				}
			}
		}
	}
	if !found {
		return fmt.Errorf("cftest: no tunnel %q", tunnelID)
	}
	return nil
}

// SetConnectionList replaces the tunnel's connections with conns as given.
func (s *Server) SetConnectionList(tunnelID string, conns []Connection) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Tunnels {
		t := &s.state.Tunnels[i]
		if t.ID == tunnelID {
			t.Connections = nil
			for _, c := range conns {
				if c.ID == "" {
					c.ID = newUUID()
				}
				if c.OpenedAt.IsZero() {
					c.OpenedAt = time.Now().UTC()
				}
				t.Connections = append(t.Connections, c)
			}
			return nil
		}
	}
	return fmt.Errorf("cftest: no tunnel %q", tunnelID)
}

// DeleteTunnel marks a tunnel deleted, as the dashboard does. It is not an
// API request and does not appear in the request log.
func (s *Server) DeleteTunnel(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Tunnels {
		t := &s.state.Tunnels[i]
		if t.ID == id && t.DeletedAt == nil {
			now := time.Now().UTC()
			t.DeletedAt = &now
			t.Connections = nil
			return nil
		}
	}
	return fmt.Errorf("cftest: no live tunnel %q", id)
}

// RenameTunnel renames a tunnel behind DockTail's back.
func (s *Server) RenameTunnel(id, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Tunnels {
		if s.state.Tunnels[i].ID == id {
			s.state.Tunnels[i].Name = name
			return nil
		}
	}
	return fmt.Errorf("cftest: no tunnel %q", id)
}

// SetIngress replaces a tunnel's ingress list behind DockTail's back (a rule
// added in the dashboard). rules is a JSON array.
func (s *Server) SetIngress(id string, rules string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Tunnels {
		t := &s.state.Tunnels[i]
		if t.ID == id {
			t.Config = json.RawMessage(`{"ingress":` + rules + `}`)
			t.ConfigVersion++
			return nil
		}
	}
	return fmt.Errorf("cftest: no tunnel %q", id)
}

// SetConfig replaces a tunnel's whole configuration (a JSON object) behind
// DockTail's back.
func (s *Server) SetConfig(id, config string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Tunnels {
		t := &s.state.Tunnels[i]
		if t.ID == id {
			t.Config = json.RawMessage(config)
			t.ConfigVersion++
			return nil
		}
	}
	return fmt.Errorf("cftest: no tunnel %q", id)
}

// HideZone takes a zone out of the token's sight, or brings it back.
func (s *Server) HideZone(name string, hide bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hidden == nil {
		s.hidden = map[string]bool{}
	}
	s.hidden[name] = hide
}

// RotateToken gives a tunnel a new token, as rotating its secret does.
func (s *Server) RotateToken(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Tunnels {
		if s.state.Tunnels[i].ID == id {
			s.state.Tunnels[i].Token = base64.StdEncoding.EncodeToString(randBytes(32))
			return nil
		}
	}
	return fmt.Errorf("no tunnel %s", id)
}

// SetConfigSrc changes where a tunnel is managed: "local" or "cloudflare".
func (s *Server) SetConfigSrc(id, src string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Tunnels {
		if s.state.Tunnels[i].ID == id {
			s.state.Tunnels[i].ConfigSrc = src
			return nil
		}
	}
	return fmt.Errorf("cftest: no tunnel %q", id)
}

// Fail adds a failure; see Failure.
func (s *Server) Fail(f Failure) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f.Mode == "up" || (f.Mode == "" && f.Status == 0) {
		s.failures = nil
		return
	}
	s.failures = append(s.failures, &f)
}

// State returns a deep copy of everything the fake holds.
func (s *Server) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return copyState(s.state)
}

// Requests returns the request log.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

// ClearRequests empties the request log only.
func (s *Server) ClearRequests() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = nil
}

// MarkInitial records the current state as the one Reset returns to.
func (s *Server) MarkInitial() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initial = copyState(s.state)
}

// Reset returns to the state saved by MarkInitial (empty without one) and
// clears the request log and every failure.
func (s *Server) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = copyState(s.initial)
	s.requests = nil
	s.failures = nil
}

// Tunnel returns the tunnel with the given ID.
func (s *Server) Tunnel(id string) (Tunnel, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.state.Tunnels {
		if t.ID == id {
			return copyTunnel(t), true
		}
	}
	return Tunnel{}, false
}

// LiveTunnels returns every tunnel not deleted.
func (s *Server) LiveTunnels() []Tunnel {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Tunnel
	for _, t := range s.state.Tunnels {
		if t.DeletedAt == nil {
			out = append(out, copyTunnel(t))
		}
	}
	return out
}

// ---- HTTP ----

// ServeHTTP serves the API under APIPrefix and the test hooks under /_fake.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/_fake/") {
		s.serveAdmin(w, r)
		return
	}
	if r.URL.Path != APIPrefix && !strings.HasPrefix(r.URL.Path, APIPrefix+"/") {
		writeErr(w, http.StatusNotFound, 7003, "No route for the URI")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, APIPrefix)
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	req := Request{Method: r.Method, Path: path, Query: r.URL.RawQuery, Body: string(body)}

	s.mu.Lock()
	f := s.matchFailureLocked(r.Method, path, r.URL.RawQuery)
	s.mu.Unlock()

	if f != nil {
		switch f.Mode {
		case "down":
			s.log(req)
			dropConnection(w)
			return
		case "hang":
			s.log(req)
			<-r.Context().Done()
			return
		case "null":
			req.Status = http.StatusOK
			s.log(req)
			writeOK(w, nil, nil)
			return
		default:
			req.Status = f.Status
			s.log(req)
			code := f.Code
			if code == 0 {
				code = 10000 + f.Status
			}
			writeErr(w, f.Status, code, "injected failure")
			return
		}
	}

	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	if !s.authorized(r) {
		writeErr(rec, http.StatusUnauthorized, 10000, "Authentication error")
	} else {
		s.mu.Lock()
		s.route(rec, r, path, body)
		s.mu.Unlock()
	}
	req.Status = rec.status
	s.log(req)
}

func (s *Server) log(req Request) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	hook := s.OnRequest
	s.mu.Unlock()
	if hook != nil {
		hook(req)
	}
}

func (s *Server) matchFailureLocked(method, path, query string) *Failure {
	for i, f := range s.failures {
		if f.Method != "" && !strings.EqualFold(f.Method, method) {
			continue
		}
		if f.Path != "" && !strings.Contains(path, f.Path) {
			continue
		}
		if f.Query != "" && !strings.Contains(query, f.Query) {
			continue
		}
		cp := *f
		if f.Mode == "" && f.Count > 0 {
			f.Count--
			if f.Count == 0 {
				s.failures = append(s.failures[:i], s.failures[i+1:]...)
			}
		}
		return &cp
	}
	return nil
}

func dropConnection(w http.ResponseWriter) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		// HTTP/2 or a recorder: the closest thing is a broken response.
		panic(http.ErrAbortHandler)
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	_ = conn.Close()
}

func (s *Server) authorized(r *http.Request) bool {
	h := r.Header.Get("Authorization")
	tok, ok := strings.CutPrefix(h, "Bearer ")
	if !ok || tok == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.tokens) == 0 || s.tokens[tok]
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

var (
	reTunnels  = regexp.MustCompile(`^/accounts/([^/]+)/cfd_tunnel$`)
	reTunnel   = regexp.MustCompile(`^/accounts/([^/]+)/cfd_tunnel/([^/]+)$`)
	reToken    = regexp.MustCompile(`^/accounts/([^/]+)/cfd_tunnel/([^/]+)/token$`)
	reConfig   = regexp.MustCompile(`^/accounts/([^/]+)/cfd_tunnel/([^/]+)/configurations$`)
	reRecords  = regexp.MustCompile(`^/zones/([^/]+)/dns_records$`)
	reRecord   = regexp.MustCompile(`^/zones/([^/]+)/dns_records/([^/]+)$`)
	reAdminTun = regexp.MustCompile(`^/_fake/tunnels/([^/]+)$`)
)

// route dispatches one API request. s.mu is held.
func (s *Server) route(w http.ResponseWriter, r *http.Request, path string, body []byte) {
	q := r.URL.Query()
	switch {
	case path == "/zones" && r.Method == http.MethodGet:
		s.listZones(w, q)
	case reTunnels.MatchString(path):
		m := reTunnels.FindStringSubmatch(path)
		switch r.Method {
		case http.MethodGet:
			s.listTunnels(w, m[1], q)
		case http.MethodPost:
			s.createTunnel(w, m[1], body)
		default:
			writeErr(w, http.StatusMethodNotAllowed, 10405, "Method not allowed")
		}
	case reToken.MatchString(path) && r.Method == http.MethodGet:
		m := reToken.FindStringSubmatch(path)
		t := s.liveTunnel(w, m[1], m[2])
		if t != nil {
			writeOK(w, t.Token, nil)
		}
	case reConfig.MatchString(path):
		m := reConfig.FindStringSubmatch(path)
		switch r.Method {
		case http.MethodGet:
			s.getConfig(w, m[1], m[2])
		case http.MethodPut:
			s.putConfig(w, m[1], m[2], body)
		default:
			writeErr(w, http.StatusMethodNotAllowed, 10405, "Method not allowed")
		}
	case reTunnel.MatchString(path):
		m := reTunnel.FindStringSubmatch(path)
		switch r.Method {
		case http.MethodGet:
			t := s.findTunnel(m[1], m[2])
			if t == nil {
				writeErr(w, http.StatusNotFound, 1003, "Tunnel not found")
				return
			}
			writeOK(w, tunnelJSON(t), nil)
		case http.MethodPatch:
			s.patchTunnel(w, m[1], m[2], body)
		case http.MethodDelete:
			t := s.liveTunnel(w, m[1], m[2])
			if t != nil {
				now := time.Now().UTC()
				t.DeletedAt = &now
				t.Connections = nil
				writeOK(w, tunnelJSON(t), nil)
			}
		default:
			writeErr(w, http.StatusMethodNotAllowed, 10405, "Method not allowed")
		}
	case reRecords.MatchString(path):
		m := reRecords.FindStringSubmatch(path)
		z := s.zone(m[1])
		if z == nil {
			writeErr(w, http.StatusNotFound, 7003, "Could not route to /zones/"+m[1]+"/dns_records, perhaps your object identifier is invalid?")
			return
		}
		switch r.Method {
		case http.MethodGet:
			s.listRecords(w, z, q)
		case http.MethodPost:
			s.createRecord(w, z, body)
		default:
			writeErr(w, http.StatusMethodNotAllowed, 10405, "Method not allowed")
		}
	case reRecord.MatchString(path):
		m := reRecord.FindStringSubmatch(path)
		z := s.zone(m[1])
		idx := s.recordIndex(m[1], m[2])
		if z == nil || idx < 0 {
			writeErr(w, http.StatusNotFound, 81044, "Record does not exist.")
			return
		}
		switch r.Method {
		case http.MethodGet:
			writeOK(w, recordJSON(s.state.Records[idx]), nil)
		case http.MethodPatch:
			s.patchRecord(w, z, idx, body)
		case http.MethodDelete:
			id := s.state.Records[idx].ID
			s.state.Records = append(s.state.Records[:idx], s.state.Records[idx+1:]...)
			writeOK(w, map[string]string{"id": id}, nil)
		default:
			writeErr(w, http.StatusMethodNotAllowed, 10405, "Method not allowed")
		}
	default:
		writeErr(w, http.StatusNotFound, 7003, "No route for the URI")
	}
}

// ---- zones ----

func (s *Server) listZones(w http.ResponseWriter, q map[string][]string) {
	items := make([]any, 0, len(s.state.Zones))
	for _, z := range s.state.Zones {
		if s.hidden[z.Name] {
			continue
		}
		items = append(items, map[string]any{
			"id":      z.ID,
			"name":    z.Name,
			"status":  "active",
			"account": map[string]string{"id": z.AccountID, "name": "Account " + z.AccountID},
		})
	}
	writePage(w, items, q, 20, 50)
}

func (s *Server) zone(id string) *Zone {
	for i := range s.state.Zones {
		if s.state.Zones[i].ID == id {
			return &s.state.Zones[i]
		}
	}
	return nil
}

func (s *Server) knownAccount(acct string) bool {
	for _, z := range s.state.Zones {
		if z.AccountID == acct {
			return true
		}
	}
	for _, t := range s.state.Tunnels {
		if t.AccountID == acct {
			return true
		}
	}
	return false
}

// ---- tunnels ----

func (s *Server) newTunnelLocked(acct, name, src string) *Tunnel {
	t := Tunnel{
		ID:        newUUID(),
		AccountID: acct,
		Name:      name,
		ConfigSrc: src,
		CreatedAt: time.Now().UTC(),
		Secret:    base64.StdEncoding.EncodeToString(randBytes(32)),
	}
	tok, _ := json.Marshal(map[string]string{"a": acct, "t": t.ID, "s": t.Secret})
	t.Token = base64.StdEncoding.EncodeToString(tok)
	s.state.Tunnels = append(s.state.Tunnels, t)
	return &s.state.Tunnels[len(s.state.Tunnels)-1]
}

func (s *Server) findTunnel(acct, id string) *Tunnel {
	for i := range s.state.Tunnels {
		t := &s.state.Tunnels[i]
		if t.ID == id && t.AccountID == acct {
			return t
		}
	}
	return nil
}

// liveTunnel returns the tunnel, or writes a 404 when it is unknown or
// deleted.
func (s *Server) liveTunnel(w http.ResponseWriter, acct, id string) *Tunnel {
	t := s.findTunnel(acct, id)
	if t == nil || t.DeletedAt != nil {
		writeErr(w, http.StatusNotFound, 1003, "Tunnel not found")
		return nil
	}
	return t
}

func tunnelJSON(t *Tunnel) map[string]any {
	conns := make([]map[string]any, 0, len(t.Connections))
	for _, c := range t.Connections {
		if c.OriginIP == "" {
			c.OriginIP = "192.0.2.1"
		}
		conns = append(conns, map[string]any{
			"id":                   c.ID,
			"client_id":            c.ClientID,
			"client_version":       "2026.12.0",
			"colo_name":            c.ColoName,
			"is_pending_reconnect": c.IsPendingReconnect,
			"opened_at":            c.OpenedAt,
			"origin_ip":            c.OriginIP,
			"uuid":                 c.ID,
		})
	}
	status := "inactive"
	if len(t.Connections) > 0 {
		status = "healthy"
	}
	return map[string]any{
		"id":                t.ID,
		"account_tag":       t.AccountID,
		"name":              t.Name,
		"created_at":        t.CreatedAt,
		"deleted_at":        t.DeletedAt,
		"connections":       conns,
		"conns_active_at":   nil,
		"remote_config":     t.ConfigSrc == "cloudflare",
		"config_src":        t.ConfigSrc,
		"status":            status,
		"tun_type":          "cfd_tunnel",
		"metadata":          map[string]any{},
		"conns_inactive_at": nil,
	}
}

func (s *Server) listTunnels(w http.ResponseWriter, acct string, q map[string][]string) {
	if !s.knownAccount(acct) {
		writeErr(w, http.StatusForbidden, 10000, "Authentication error")
		return
	}
	isDeleted := first(q, "is_deleted")
	name := first(q, "name")
	items := []any{}
	for i := range s.state.Tunnels {
		t := &s.state.Tunnels[i]
		if t.AccountID != acct {
			continue
		}
		if isDeleted == "false" && t.DeletedAt != nil {
			continue
		}
		if isDeleted == "true" && t.DeletedAt == nil {
			continue
		}
		if name != "" && t.Name != name {
			continue
		}
		items = append(items, tunnelJSON(t))
	}
	// The real tunnel list's result_info has no total_pages (tunnel_result_info
	// in Cloudflare's schema): clients must stop on a short page.
	writePageNoTotalPages(w, items, q, 20, 1000)
}

func (s *Server) nameTaken(acct, name, except string) bool {
	for _, t := range s.state.Tunnels {
		if t.AccountID == acct && t.DeletedAt == nil && t.Name == name && t.ID != except {
			return true
		}
	}
	return false
}

func (s *Server) createTunnel(w http.ResponseWriter, acct string, body []byte) {
	if !s.knownAccount(acct) {
		writeErr(w, http.StatusForbidden, 10000, "Authentication error")
		return
	}
	var in struct {
		Name      string `json:"name"`
		ConfigSrc string `json:"config_src"`
	}
	if err := json.Unmarshal(body, &in); err != nil || strings.TrimSpace(in.Name) == "" {
		writeErr(w, http.StatusBadRequest, 1001, "Invalid request: name is required")
		return
	}
	if s.nameTaken(acct, in.Name, "") {
		writeErr(w, http.StatusConflict, 1013, "You already have a tunnel with this name")
		return
	}
	src := in.ConfigSrc
	if src == "" {
		src = "local"
	}
	if src != "local" && src != "cloudflare" {
		writeErr(w, http.StatusBadRequest, 1001, "Invalid request: config_src")
		return
	}
	t := s.newTunnelLocked(acct, in.Name, src)
	res := tunnelJSON(t)
	res["token"] = t.Token
	writeOK(w, res, nil)
}

func (s *Server) patchTunnel(w http.ResponseWriter, acct, id string, body []byte) {
	t := s.liveTunnel(w, acct, id)
	if t == nil {
		return
	}
	var in struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		writeErr(w, http.StatusBadRequest, 1001, "Invalid request")
		return
	}
	if in.Name != "" {
		if s.nameTaken(acct, in.Name, id) {
			writeErr(w, http.StatusConflict, 1013, "You already have a tunnel with this name")
			return
		}
		t.Name = in.Name
	}
	writeOK(w, tunnelJSON(t), nil)
}

func (s *Server) getConfig(w http.ResponseWriter, acct, id string) {
	t := s.liveTunnel(w, acct, id)
	if t == nil {
		return
	}
	var cfg any
	if t.Config != nil {
		var m map[string]any
		_ = json.Unmarshal(t.Config, &m)
		// Echo what the real API adds: an empty originRequest per rule and
		// the top-level settings.
		if rules, ok := m["ingress"].([]any); ok {
			for _, r := range rules {
				if rm, ok := r.(map[string]any); ok {
					if _, has := rm["originRequest"]; !has {
						rm["originRequest"] = map[string]any{}
					}
				}
			}
		}
		if _, ok := m["originRequest"]; !ok {
			m["originRequest"] = map[string]any{}
		}
		if _, ok := m["warp-routing"]; !ok {
			m["warp-routing"] = map[string]any{"enabled": false}
		}
		cfg = m
	}
	writeOK(w, map[string]any{
		"account_id": acct,
		"tunnel_id":  t.ID,
		"version":    t.ConfigVersion,
		"config":     cfg,
		"source":     t.ConfigSrc,
		"created_at": t.CreatedAt,
	}, nil)
}

func (s *Server) putConfig(w http.ResponseWriter, acct, id string, body []byte) {
	t := s.liveTunnel(w, acct, id)
	if t == nil {
		return
	}
	var in struct {
		Config *struct {
			Ingress []struct {
				Hostname      string          `json:"hostname,omitempty"`
				Path          string          `json:"path,omitempty"`
				Service       string          `json:"service"`
				OriginRequest json.RawMessage `json:"originRequest,omitempty"`
			} `json:"ingress"`
		} `json:"config"`
	}
	if err := json.Unmarshal(body, &in); err != nil || in.Config == nil {
		writeErr(w, http.StatusBadRequest, 1055, "Failed to unmarshal configuration")
		return
	}
	rules := in.Config.Ingress
	if len(rules) == 0 {
		writeErr(w, http.StatusBadRequest, 1056, "Bad configuration: at least one ingress rule is required")
		return
	}
	for i, r := range rules {
		if r.Service == "" {
			writeErr(w, http.StatusBadRequest, 1056, fmt.Sprintf("Bad configuration: rule %d has no service", i))
			return
		}
		last := i == len(rules)-1
		if last && (r.Hostname != "" || r.Path != "") {
			writeErr(w, http.StatusBadRequest, 1056, "Bad configuration: the last ingress rule must match all URLs (no hostname, no path)")
			return
		}
		if !last && r.Hostname == "" && r.Path == "" {
			writeErr(w, http.StatusBadRequest, 1056, fmt.Sprintf("Bad configuration: rule %d matches all URLs but is not the last rule", i))
			return
		}
		if r.Path != "" {
			if _, err := regexp.Compile(r.Path); err != nil {
				writeErr(w, http.StatusBadRequest, 1056, fmt.Sprintf("Bad configuration: rule %d path: %v", i, err))
				return
			}
		}
	}
	// Stored as sent: the real API keeps fields this fake does not know.
	var sent struct {
		Config json.RawMessage `json:"config"`
	}
	_ = json.Unmarshal(body, &sent)
	t.Config = sent.Config
	t.ConfigVersion++
	writeOK(w, map[string]any{"tunnel_id": t.ID, "version": t.ConfigVersion, "config": sent.Config, "source": "cloudflare"}, nil)
}

// ---- DNS ----

func inZone(name, zone string) bool {
	return name == zone || strings.HasSuffix(name, "."+zone)
}

func recordJSON(r Record) map[string]any {
	var comment any
	if r.Comment != "" {
		comment = r.Comment
	}
	return map[string]any{
		"id":        r.ID,
		"zone_id":   r.ZoneID,
		"zone_name": r.ZoneName,
		"name":      r.Name,
		"type":      r.Type,
		"content":   r.Content,
		"proxied":   r.Proxied,
		"proxiable": true,
		"ttl":       r.TTL,
		"comment":   comment,
		"tags":      []string{},
		"meta":      map[string]any{},
	}
}

func (s *Server) recordIndex(zoneID, id string) int {
	for i, r := range s.state.Records {
		if r.ZoneID == zoneID && r.ID == id {
			return i
		}
	}
	return -1
}

func (s *Server) listRecords(w http.ResponseWriter, z *Zone, q map[string][]string) {
	name := first(q, "name.exact")
	if name == "" {
		name = first(q, "name")
	}
	comment := first(q, "comment.exact")
	if comment == "" {
		comment = first(q, "comment")
	}
	prefix := strings.ToLower(first(q, "comment.startswith"))
	typ := first(q, "type")
	items := []any{}
	for _, r := range s.state.Records {
		if r.ZoneID != z.ID {
			continue
		}
		if name != "" && !strings.EqualFold(r.Name, strings.TrimSuffix(name, ".")) {
			continue
		}
		if comment != "" && !strings.EqualFold(r.Comment, comment) {
			continue
		}
		if !strings.HasPrefix(strings.ToLower(r.Comment), prefix) {
			continue
		}
		if typ != "" && !strings.EqualFold(r.Type, typ) {
			continue
		}
		items = append(items, recordJSON(r))
	}
	writePage(w, items, q, 100, 5000000)
}

type recordInput struct {
	Type    *string `json:"type"`
	Name    *string `json:"name"`
	Content *string `json:"content"`
	Proxied *bool   `json:"proxied"`
	TTL     *int    `json:"ttl"`
	Comment *string `json:"comment"`
}

// validateRecordLocked checks r (about to be stored, replacing the record at
// index skip, or -1) against the zone and the records already there.
func (s *Server) validateRecordLocked(z *Zone, r Record, skip int) (int, int, string) {
	if r.Type == "" || r.Name == "" || r.Content == "" {
		return http.StatusBadRequest, 9000, "DNS record type, name and content are required"
	}
	if !inZone(r.Name, z.Name) {
		return http.StatusBadRequest, 9005, "Content for " + r.Type + " record is invalid: name is outside the zone"
	}
	if len(r.Comment) > 100 {
		return http.StatusBadRequest, 9100, "DNS record comment is too long"
	}
	if r.Proxied && r.Type != "A" && r.Type != "AAAA" && r.Type != "CNAME" {
		return http.StatusBadRequest, 9004, "This record type cannot be proxied."
	}
	for i, o := range s.state.Records {
		if i == skip || o.ZoneID != z.ID || !strings.EqualFold(o.Name, r.Name) {
			continue
		}
		if collides(r, o) || collides(o, r) {
			return http.StatusBadRequest, 81053, "An A, AAAA, or CNAME record with that host already exists."
		}
	}
	return 0, 0, ""
}

// collides reports whether CNAME record c cannot share its name with o, the
// way Cloudflare decides it: a CNAME never sits next to an A, AAAA or another
// CNAME, and a DNS-only CNAME next to nothing at all, but a proxied
// (flattened) CNAME coexists with MX, TXT, CAA, SRV and the like.
func collides(c, o Record) bool {
	if c.Type != "CNAME" {
		return false
	}
	switch o.Type {
	case "A", "AAAA", "CNAME":
		return true
	}
	return !c.Proxied
}

func (s *Server) createRecord(w http.ResponseWriter, z *Zone, body []byte) {
	var in recordInput
	if err := json.Unmarshal(body, &in); err != nil {
		writeErr(w, http.StatusBadRequest, 9207, "Request body is invalid.")
		return
	}
	r := Record{ID: newHexID(), ZoneID: z.ID, ZoneName: z.Name, TTL: 1}
	applyInput(&r, in)
	if status, code, msg := s.validateRecordLocked(z, r, -1); status != 0 {
		writeErr(w, status, code, msg)
		return
	}
	s.state.Records = append(s.state.Records, r)
	writeOK(w, recordJSON(r), nil)
}

func (s *Server) patchRecord(w http.ResponseWriter, z *Zone, idx int, body []byte) {
	var in recordInput
	if err := json.Unmarshal(body, &in); err != nil {
		writeErr(w, http.StatusBadRequest, 9207, "Request body is invalid.")
		return
	}
	r := s.state.Records[idx]
	applyInput(&r, in)
	if status, code, msg := s.validateRecordLocked(z, r, idx); status != 0 {
		writeErr(w, status, code, msg)
		return
	}
	s.state.Records[idx] = r
	writeOK(w, recordJSON(r), nil)
}

func applyInput(r *Record, in recordInput) {
	if in.Type != nil {
		r.Type = strings.ToUpper(*in.Type)
	}
	if in.Name != nil {
		r.Name = strings.ToLower(strings.TrimSuffix(*in.Name, "."))
	}
	if in.Content != nil {
		r.Content = *in.Content
	}
	if in.Proxied != nil {
		r.Proxied = *in.Proxied
	}
	if in.TTL != nil {
		r.TTL = *in.TTL
	}
	if in.Comment != nil {
		r.Comment = *in.Comment
	}
}

// ---- admin ----

func (s *Server) serveAdmin(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/_fake/state" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, s.State())
	case r.URL.Path == "/_fake/requests" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, s.Requests())
	case r.URL.Path == "/_fake/requests" && r.Method == http.MethodDelete:
		s.ClearRequests()
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case r.URL.Path == "/_fake/reset" && r.Method == http.MethodPost:
		var in struct {
			RequestsOnly bool `json:"requests_only"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.RequestsOnly {
			s.ClearRequests()
		} else {
			s.Reset()
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case r.URL.Path == "/_fake/fail" && r.Method == http.MethodPost:
		var f Failure
		if err := json.NewDecoder(r.Body).Decode(&f); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		s.Fail(f)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case r.URL.Path == "/_fake/seed" && r.Method == http.MethodPost:
		s.adminSeed(w, r)
	case r.URL.Path == "/_fake/connections" && r.Method == http.MethodPost:
		var in struct {
			TunnelID  string   `json:"tunnel_id"`
			ClientIDs []string `json:"client_ids"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if err := s.SetConnections(in.TunnelID, in.ClientIDs...); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case reAdminTun.MatchString(r.URL.Path) && r.Method == http.MethodDelete:
		id := reAdminTun.FindStringSubmatch(r.URL.Path)[1]
		if err := s.DeleteTunnel(id); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such test hook"})
	}
}

// SeedRequest is the body of POST /_fake/seed.
type SeedRequest struct {
	Zones []struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		AccountID string `json:"account_id"`
	} `json:"zones"`
	Tunnels []struct {
		AccountID string `json:"account_id"`
		Name      string `json:"name"`
		Deleted   bool   `json:"deleted"`
	} `json:"tunnels"`
	Records []Record `json:"records"`
}

func (s *Server) adminSeed(w http.ResponseWriter, r *http.Request) {
	var in SeedRequest
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var out State
	for _, z := range in.Zones {
		s.mu.Lock()
		out.Zones = append(out.Zones, s.seedZoneLocked(Zone{ID: z.ID, Name: z.Name, AccountID: z.AccountID}))
		s.mu.Unlock()
	}
	for _, t := range in.Tunnels {
		out.Tunnels = append(out.Tunnels, s.SeedTunnel(t.AccountID, t.Name, t.Deleted))
	}
	for _, rec := range in.Records {
		got, err := s.SeedRecord(rec)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		out.Records = append(out.Records, got)
	}
	writeJSON(w, http.StatusOK, out)
}

// ---- helpers ----

func first(q map[string][]string, k string) string {
	if v := q[k]; len(v) > 0 {
		return v[0]
	}
	return ""
}

func writePage(w http.ResponseWriter, items []any, q map[string][]string, def, maxPer int) {
	writePaged(w, items, q, def, maxPer, true)
}

func writePageNoTotalPages(w http.ResponseWriter, items []any, q map[string][]string, def, maxPer int) {
	writePaged(w, items, q, def, maxPer, false)
}

func writePaged(w http.ResponseWriter, items []any, q map[string][]string, def, maxPer int, totalPages bool) {
	page, _ := strconv.Atoi(first(q, "page"))
	if page < 1 {
		page = 1
	}
	per, _ := strconv.Atoi(first(q, "per_page"))
	if per < 1 {
		per = def
	}
	if per > maxPer {
		per = maxPer
	}
	total := len(items)
	pages := (total + per - 1) / per
	start := (page - 1) * per
	if start > total {
		start = total
	}
	end := start + per
	if end > total {
		end = total
	}
	chunk := items[start:end]
	info := map[string]int{
		"page":        page,
		"per_page":    per,
		"count":       len(chunk),
		"total_count": total,
	}
	if totalPages {
		info["total_pages"] = pages
	}
	writeOK(w, chunk, info)
}

func writeOK(w http.ResponseWriter, result any, info any) {
	env := map[string]any{"success": true, "errors": []any{}, "messages": []any{}, "result": result}
	if info != nil {
		env["result_info"] = info
	}
	writeJSON(w, http.StatusOK, env)
}

func writeErr(w http.ResponseWriter, status, code int, msg string) {
	writeJSON(w, status, map[string]any{
		"success":  false,
		"errors":   []map[string]any{{"code": code, "message": msg}},
		"messages": []any{},
		"result":   nil,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func newHexID() string { return hex.EncodeToString(randBytes(16)) }

func newUUID() string {
	b := randBytes(16)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func copyTunnel(t Tunnel) Tunnel {
	t.Connections = append([]Connection(nil), t.Connections...)
	if t.Config != nil {
		t.Config = append(json.RawMessage(nil), t.Config...)
	}
	if t.DeletedAt != nil {
		d := *t.DeletedAt
		t.DeletedAt = &d
	}
	return t
}

func copyState(st State) State {
	out := State{
		Zones:   append([]Zone(nil), st.Zones...),
		Records: append([]Record(nil), st.Records...),
	}
	for _, t := range st.Tunnels {
		out.Tunnels = append(out.Tunnels, copyTunnel(t))
	}
	sort.SliceStable(out.Records, func(i, j int) bool { return out.Records[i].Name < out.Records[j].Name })
	return out
}
