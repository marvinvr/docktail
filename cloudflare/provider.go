package cloudflare

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

// reconcileDeadline bounds one Reconcile call, so a hung API cannot stall
// the caller's loop past its health budget.
const reconcileDeadline = 60 * time.Second

// connectorStreak is how many reconciles in a row must see more than one
// connector before that is reported.
const connectorStreak = 3

var instanceRe = regexp.MustCompile(`^[a-z0-9]{1,32}$`)

// HostKey returns instance when set, else the first 8 hex characters of
// SHA-256(engineID). instance must match ^[a-z0-9]{1,32}$ (no hyphen: the key
// is the part of the tunnel name after the last hyphen).
func HostKey(engineID, instance string) (string, error) {
	instance = strings.TrimSpace(instance)
	if instance != "" {
		if !instanceRe.MatchString(instance) {
			return "", fmt.Errorf("cloudflare: CLOUDFLARE_INSTANCE %q must be 1 to 32 lowercase letters or digits", instance)
		}
		return instance, nil
	}
	engineID = strings.TrimSpace(engineID)
	if engineID == "" {
		return "", ErrNoInstance
	}
	sum := sha256.Sum256([]byte(engineID))
	return hex.EncodeToString(sum[:])[:8], nil
}

// New validates the config locally and makes no API call. It returns
// ErrNoInstance when neither Instance nor EngineID is set.
func New(cfg Config) (Provider, error) {
	return newProvider(cfg)
}

func newProvider(cfg Config) (*provider, error) {
	if strings.TrimSpace(cfg.APIToken) == "" {
		return nil, errors.New("cloudflare: an API token is required")
	}
	key, err := HostKey(cfg.EngineID, cfg.Instance)
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.APIBaseURL), "/")
	if base == "" {
		base = DefaultAPIBaseURL
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("cloudflare: API base URL %q is not an http(s) URL", base)
	}
	tokenPath := strings.TrimSpace(cfg.TokenPath)
	if tokenPath == "" {
		tokenPath = DefaultTokenPath
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	name := tunnelName(cfg.Hostname, key)
	p := &provider{
		cfg:       cfg,
		key:       key,
		name:      name,
		comment:   recordComment(key),
		tokenPath: tokenPath,
		api:       &client{baseURL: base, token: strings.TrimSpace(cfg.APIToken), http: hc},
		log:       cfg.Logger.With().Str("provider", "cloudflare").Logger(),
		deadline:  reconcileDeadline,
		connState: connUnknown,
		status:    Status{State: StateStarting, Key: key, TunnelName: name},
	}
	return p, nil
}

const (
	connUnknown = iota
	connNone
	connSome
)

type provider struct {
	cfg       Config
	key       string
	name      string // desired tunnel name
	comment   string // DNS record comment
	tokenPath string
	api       *client
	log       zerolog.Logger
	deadline  time.Duration

	// recMu serialises Reconcile and guards everything below it up to mu.
	recMu          sync.Mutex
	account        string  // cached after the first successful resolution
	tun            *tunnel // cached; nil = look up (again)
	hadTunnel      bool    // a tunnel was in use earlier in this process
	token          string  // tunnel token of tun; "" = fetch
	ingressApplied bool    // the ingress of tun was applied in this process
	connState      int
	multiStreak    int
	multiLogged    bool
	lastFatal      string
	loggedRoutes   map[string]bool

	mu     sync.Mutex
	status Status
}

// Status returns a snapshot for the health file.
func (p *provider) Status() Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.status
}

// outcome collects what one reconcile did.
type outcome struct {
	fatal       error   // provider-wide: nothing (more) could be applied
	routeErrs   []error // routes skipped; the others were applied
	rules       int     // routes in the applied ingress list
	rulesKnown  bool
	connections int
	connKnown   bool
}

// Reconcile makes Cloudflare match routes. See Provider.
func (p *provider) Reconcile(ctx context.Context, routes []Route) error {
	p.recMu.Lock()
	defer p.recMu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, p.deadline)
	defer cancel()

	var out outcome
	if err := p.reconcile(ctx, routes, &out); err != nil {
		if ctx.Err() != nil && errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("gave up after %s: %w", p.deadline, err)
		}
		out.fatal = err
	}
	p.finish(&out)

	var errs []error
	if out.fatal != nil {
		errs = append(errs, fmt.Errorf("cloudflare: %w", out.fatal))
	}
	for _, e := range out.routeErrs {
		errs = append(errs, fmt.Errorf("cloudflare: %w", e))
	}
	return errors.Join(errs...)
}

// finish logs what changed and stores the new status.
func (p *provider) finish(out *outcome) {
	fatal := ""
	if out.fatal != nil {
		fatal = out.fatal.Error()
	}
	if fatal != p.lastFatal {
		if fatal != "" {
			p.log.Error().Err(out.fatal).Msg("Cloudflare reconcile failed; routes already published keep serving, retrying on the next reconcile")
		} else {
			p.log.Info().Msg("Cloudflare reconcile recovered")
		}
		p.lastFatal = fatal
	}
	if out.fatal == nil {
		seen := map[string]bool{}
		for _, e := range out.routeErrs {
			msg := e.Error()
			seen[msg] = true
			if !p.loggedRoutes[msg] {
				p.log.Error().Msg(msg)
			}
		}
		p.loggedRoutes = seen
	}

	var msgs []string
	if out.fatal != nil {
		msgs = append(msgs, out.fatal.Error())
	}
	for _, e := range out.routeErrs {
		msgs = append(msgs, e.Error())
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	s := &p.status
	switch {
	case out.fatal != nil:
		s.State = StateError
	case len(out.routeErrs) > 0:
		s.State = StateDegraded
	default:
		s.State = StateOK
	}
	if out.fatal == nil {
		s.LastSuccessAt = time.Now()
	}
	s.LastError = strings.Join(msgs, "; ")
	if p.tun != nil {
		s.TunnelID = p.tun.ID
		s.TunnelName = p.tun.Name
	}
	if out.rulesKnown {
		s.Routes = out.rules
	}
	if out.connKnown {
		s.Connections = out.connections
	}
}

// dropTunnelOn forgets the cached tunnel when err says it is gone, so the
// next reconcile looks it up (and recreates it) again.
func (p *provider) dropTunnelOn(err error) {
	if isNotFound(err) {
		p.log.Warn().Msg("The Cloudflare tunnel is gone; looking it up again on the next reconcile")
		p.tun = nil
	}
}

func (p *provider) reconcile(ctx context.Context, routes []Route, out *outcome) error {
	// 1. Account and zones.
	zones, err := listZones(ctx, p.api)
	if err != nil {
		return fmt.Errorf("list zones: %w", err)
	}
	if len(zones) == 0 {
		return errors.New("the API token sees no zone; give it Zone Read on the zones DockTail may publish under")
	}
	account := p.cfg.AccountID
	if account == "" {
		account = p.account
	}
	account, zones, err = resolveAccount(zones, account)
	if err != nil {
		return err
	}
	p.account = account

	// 2. Tunnel.
	state, err := p.ensureTunnel(ctx, account)
	if err != nil {
		return err
	}

	// 3. Token.
	if p.token == "" {
		tok, err := getTunnelToken(ctx, p.api, account, p.tun.ID)
		if err != nil {
			p.dropTunnelOn(err)
			return fmt.Errorf("read tunnel token: %w", err)
		}
		p.token = tok
	}

	// 4. Desired set.
	byHost, routeErrs := p.desired(routes, zones)
	out.routeErrs = append(out.routeErrs, routeErrs...)

	// 5. DNS, adds first. Owned records of every visible zone are listed up
	// front; step 7 reuses the list.
	owned := map[string][]dnsRecord{}
	var allOwned []dnsRecord
	for _, z := range zones {
		recs, err := ownedRecords(ctx, p.api, z.ID, p.comment)
		if err != nil {
			return fmt.Errorf("list DNS records in zone %s: %w", z.Name, err)
		}
		for _, r := range recs {
			h := strings.ToLower(strings.TrimSuffix(r.Name, "."))
			owned[h] = append(owned[h], r)
			allOwned = append(allOwned, r)
		}
	}
	target := cnameTarget(p.tun.ID)
	hosts := make([]string, 0, len(byHost))
	for h := range byHost {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)
	var served []Route
	for _, h := range hosts {
		hr := byHost[h]
		ok, err := p.ensureRecord(ctx, h, hr, owned[h], target)
		var rej *rejectedWrite
		if errors.As(err, &rej) {
			out.routeErrs = append(out.routeErrs, fmt.Errorf("hostname %s (%s): Cloudflare rejected the DNS record: %w", h, containerList(hr.routes), rej.err))
			continue
		}
		if err != nil {
			return err
		}
		if !ok {
			out.routeErrs = append(out.routeErrs, hr.conflict)
			continue
		}
		served = append(served, hr.routes...)
	}

	// 6. Ingress.
	rules := desiredRules(served)
	current, err := getIngress(ctx, p.api, account, p.tun.ID)
	if err != nil {
		p.dropTunnelOn(err)
		return fmt.Errorf("read tunnel configuration: %w", err)
	}
	for _, r := range removedRules(current, rules) {
		if len(owned[strings.ToLower(r.Hostname)]) > 0 && isOurPath(r.Path) {
			p.log.Info().Str("hostname", r.Hostname).Str("path", r.Path).Msg("Removing Cloudflare route")
		} else {
			p.log.Warn().Str("hostname", r.Hostname).Str("path", r.Path).Str("service", r.Service).
				Msg("Removing an ingress rule DockTail does not manage; DockTail owns this tunnel's whole ingress list")
		}
	}
	if !sameRules(current, rules) {
		if err := putIngress(ctx, p.api, account, p.tun.ID, rules); err != nil {
			p.dropTunnelOn(err)
			return fmt.Errorf("write tunnel configuration: %w", err)
		}
		p.log.Info().Int("routes", len(rules)-1).Str("tunnel", p.tun.Name).Msg("Updated Cloudflare tunnel routes")
	}
	p.ingressApplied = true
	out.rules, out.rulesKnown = len(rules)-1, true

	// 7. DNS removals: every owned record whose hostname has no rule now.
	keep := ruleHostnames(rules)
	for _, r := range allOwned {
		h := strings.ToLower(strings.TrimSuffix(r.Name, "."))
		if keep[h] {
			continue
		}
		if err := deleteRecord(ctx, p.api, r.ZoneID, r.ID); err != nil && !isNotFound(err) {
			return fmt.Errorf("delete DNS record %s: %w", h, err)
		}
		p.log.Info().Str("hostname", h).Msg("Removed Cloudflare DNS record")
	}

	// 8. Token file, only once the routes are in place.
	if p.ingressApplied && !tokenFileCurrent(p.tokenPath, p.token) {
		if err := writeTokenFile(p.tokenPath, p.token); err != nil {
			return err
		}
		p.log.Info().Str("path", p.tokenPath).Msg("Wrote the Cloudflare tunnel token for cloudflared")
	}

	// 9. Connections.
	p.checkConnections(state)
	out.connections, out.connKnown = len(state.Connections), true
	return nil
}

// ensureTunnel finds, creates or renames the host's tunnel and returns its
// current state (with connections).
func (p *provider) ensureTunnel(ctx context.Context, account string) (tunnel, error) {
	var state tunnel
	if p.tun != nil {
		t, err := getTunnel(ctx, p.api, account, p.tun.ID)
		switch {
		case isNotFound(err), err == nil && t.DeletedAt != nil:
			p.log.Warn().Str("tunnel_id", p.tun.ID).Msg("The Cloudflare tunnel was deleted; creating it again")
			p.tun = nil
		case err != nil:
			return state, fmt.Errorf("read tunnel: %w", err)
		default:
			state = t
		}
	}
	if p.tun == nil {
		matches, err := findTunnels(ctx, p.api, account, p.key)
		if err != nil {
			return state, fmt.Errorf("list tunnels: %w", err)
		}
		switch len(matches) {
		case 0:
			t, err := createTunnel(ctx, p.api, account, p.name)
			if err != nil {
				return state, fmt.Errorf("create tunnel %s: %w", p.name, err)
			}
			p.log.Info().Str("key", p.key).Str("tunnel", t.Name).Str("tunnel_id", t.ID).Msg("Created Cloudflare tunnel")
			if p.hadTunnel || tokenFileExists(p.tokenPath) {
				p.log.Error().Str("tunnel", t.Name).Str("tunnel_id", t.ID).
					Msg("The Cloudflare tunnel was recreated: restart cloudflared once so it connects with the new token (docker restart <your cloudflared container>)")
			}
			state = t
		case 1:
			state = matches[0]
			p.log.Info().Str("key", p.key).Str("tunnel", state.Name).Str("tunnel_id", state.ID).Msg("Using Cloudflare tunnel")
		default:
			var names []string
			for _, t := range matches {
				names = append(names, fmt.Sprintf("%s (%s)", t.Name, t.ID))
			}
			return state, fmt.Errorf("several tunnels carry host key %s: %s; delete all but one in the Cloudflare dashboard, or set CLOUDFLARE_INSTANCE", p.key, strings.Join(names, ", "))
		}
		p.tun = &tunnel{ID: state.ID, Name: state.Name}
		p.hadTunnel = true
		p.token = ""
		p.ingressApplied = false
	}
	if state.Name != p.name {
		if err := renameTunnel(ctx, p.api, account, p.tun.ID, p.name); err != nil {
			p.dropTunnelOn(err)
			return state, fmt.Errorf("rename tunnel %s to %s: %w", state.Name, p.name, err)
		}
		p.log.Info().Str("from", state.Name).Str("to", p.name).Msg("Renamed Cloudflare tunnel")
		state.Name = p.name
		p.tun.Name = p.name
	}
	return state, nil
}

// tokenFileExists reports a non-empty token file left from an earlier run.
func tokenFileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

// hostRoutes is everything served under one hostname.
type hostRoutes struct {
	zone     zone
	routes   []Route
	conflict error // set by ensureRecord when the hostname is not ours
}

// desired drops duplicate hostname+path pairs and routes without a zone, and
// groups the rest by hostname.
func (p *provider) desired(routes []Route, zones []zone) (map[string]*hostRoutes, []error) {
	type rk struct{ host, path string }
	groups := map[rk][]Route{}
	var order []rk
	for _, r := range routes {
		r.Hostname = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(r.Hostname), "."))
		k := rk{r.Hostname, r.Path}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], r)
	}
	var errs []error
	byHost := map[string]*hostRoutes{}
	for _, k := range order {
		g := groups[k]
		if len(g) > 1 {
			path := k.path
			if path == "" {
				path = "/"
			}
			errs = append(errs, fmt.Errorf("hostname %s path %s is claimed by containers %s; neither is served", k.host, path, containerList(g)))
			continue
		}
		r := g[0]
		z, ok := zoneFor(r.Hostname, zones)
		if !ok {
			errs = append(errs, fmt.Errorf("hostname %s (%s): no zone visible to the API token contains it; give the token Zone Read and DNS Edit on its zone", r.Hostname, containerList(g)))
			continue
		}
		hr := byHost[r.Hostname]
		if hr == nil {
			hr = &hostRoutes{zone: z}
			byHost[r.Hostname] = hr
		}
		hr.routes = append(hr.routes, r)
	}
	return byHost, errs
}

// rejectedWrite is a DNS create or repoint the API refused for good (a 4xx
// other than 401 and 429, e.g. a record that appeared since the lookup). It
// concerns that hostname alone, so only its routes are dropped. Every other
// failure, lookups included, aborts the reconcile.
type rejectedWrite struct{ err error }

func (r *rejectedWrite) Error() string { return r.err.Error() }

func writeErr(op, host string, err error) error {
	err = wrapDNS(op, host, err)
	if isRejection(err) {
		return &rejectedWrite{err: err}
	}
	return err
}

// ensureRecord makes the hostname's CNAME point at target. It returns false
// (with hr.conflict set) when the hostname has a record that is not ours, a
// *rejectedWrite when the API refused the write, and any other error for
// API failures.
func (p *provider) ensureRecord(ctx context.Context, host string, hr *hostRoutes, mine []dnsRecord, target string) (bool, error) {
	if len(mine) > 0 {
		// A CNAME cannot share its name with another record, so ours is the
		// only one there.
		for _, r := range mine {
			if isCurrent(r, target) {
				continue
			}
			if err := repointCNAME(ctx, p.api, r.ZoneID, r.ID, host, target, p.comment); err != nil {
				return false, writeErr("repoint", host, err)
			}
			p.log.Info().Str("hostname", host).Str("target", target).Msg("Repointed Cloudflare DNS record")
		}
		return true, nil
	}
	existing, err := recordsByName(ctx, p.api, hr.zone.ID, host)
	if err != nil {
		return false, wrapDNS("look up", host, err)
	}
	if len(existing) == 0 {
		if err := createCNAME(ctx, p.api, hr.zone.ID, host, target, p.comment); err != nil {
			return false, writeErr("create", host, err)
		}
		p.log.Info().Str("hostname", host).Str("target", target).Msg("Created Cloudflare DNS record")
		return true, nil
	}
	reason := fmt.Sprintf("a %s record DockTail does not manage exists", existing[0].Type)
	for _, r := range existing {
		if k := commentKey(r.Comment); k != "" && k != p.key {
			reason = fmt.Sprintf("its DNS record belongs to another DockTail host (key %s)", k)
			break
		}
	}
	hr.conflict = fmt.Errorf("hostname %s (%s) is not served: %s; DockTail leaves it untouched", host, containerList(hr.routes), reason)
	return false, nil
}

func wrapDNS(op, host string, err error) error {
	return fmt.Errorf("%s DNS record %s: %w", op, host, err)
}

// isOurPath reports whether an ingress path is empty or has the shape
// DockTail writes.
func isOurPath(path string) bool {
	return path == "" || (strings.HasPrefix(path, "^") && strings.HasSuffix(path, "(/|$)"))
}

func containerList(routes []Route) string {
	var names []string
	for _, r := range routes {
		n := r.ContainerName
		if n == "" {
			n = r.ContainerID
		}
		names = append(names, n)
	}
	return strings.Join(names, ", ")
}

// checkConnections logs a tunnel without connector (once per change) and
// several connectors sharing the tunnel for connectorStreak reconciles in a
// row (once until it clears).
func (p *provider) checkConnections(state tunnel) {
	st := connSome
	if len(state.Connections) == 0 {
		st = connNone
	}
	if st != p.connState {
		if st == connNone {
			p.log.Warn().Str("tunnel", state.Name).Msg("No cloudflared is connected to the Cloudflare tunnel; is the cloudflared container running?")
		} else if p.connState == connNone {
			p.log.Info().Str("tunnel", state.Name).Int("connections", len(state.Connections)).Msg("cloudflared is connected to the Cloudflare tunnel")
		}
		p.connState = st
	}
	ids := clientIDs(state.Connections)
	if len(ids) <= 1 {
		if p.multiLogged {
			p.log.Info().Str("tunnel", state.Name).Msg("Only one cloudflared is connected to the Cloudflare tunnel again")
		}
		p.multiStreak, p.multiLogged = 0, false
		return
	}
	p.multiStreak++
	if p.multiStreak >= connectorStreak && !p.multiLogged {
		p.log.Error().Str("tunnel", state.Name).Strs("connectors", ids).
			Msg("Several cloudflared connectors share this host's Cloudflare tunnel: another DockTail (a cloned VM, or a second instance on this host) uses the same host key. Set CLOUDFLARE_INSTANCE on one of them")
		p.multiLogged = true
	}
}
