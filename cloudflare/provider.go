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

// connectorOverlap is how long more than one connector must stay connected
// before that is reported: a cloudflared restart briefly shows the old and
// the new connector side by side.
const connectorOverlap = 3 * time.Minute

// sweepEvery is how often the owned records of every visible zone are
// listed (the crash-orphan sweep). In between, only zones that hold a
// desired hostname or held an owned record at the last listing are read,
// so an "all zones" token does not cost one call per zone per reconcile.
const sweepEvery = 10 * time.Minute

// recordGrace is how long a hostname must be absent from the routes before
// its owned CNAME is deleted. Its ingress rule goes at once; the record
// stays so a container restart, a recreation or DockTail starting before
// the apps never leaves a resolver caching NXDOMAIN. Kept in memory only:
// after a DockTail restart the clock starts again.
const recordGrace = 5 * time.Minute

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
	if cfg.Tunnel = strings.TrimSpace(cfg.Tunnel); cfg.Tunnel != "" {
		name = "" // known once the tunnel is found
	}
	p := &provider{
		cfg:         cfg,
		key:         key,
		name:        name,
		comment:     recordComment(key),
		tokenPath:   tokenPath,
		api:         &client{baseURL: base, token: strings.TrimSpace(cfg.APIToken), http: hc},
		log:         cfg.Logger.With().Str("provider", "cloudflare").Logger(),
		deadline:    reconcileDeadline,
		now:         time.Now,
		connState:   connUnknown,
		absentSince: map[string]time.Time{},
		ownedZones:  map[string]bool{},
		status:      Status{State: StateStarting, Key: key, TunnelName: name},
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
	name      string // desired tunnel name; "" with an adopted tunnel, whose name is not ours
	comment   string // DNS record comment
	tokenPath string
	api       *client
	log       zerolog.Logger
	deadline  time.Duration
	now       func() time.Time // the clock; tests replace it

	// recMu serialises Reconcile and guards everything below it up to mu.
	recMu       sync.Mutex
	account     string  // cached after the first successful resolution
	tun         *tunnel // cached; nil = look up (again)
	hadTunnel   bool    // a tunnel was in use earlier in this process
	token       string  // tunnel token of tun; "" = fetch
	tokenAt     time.Time
	restartTold bool // the restart hint for the next token was logged already
	connState   int
	multiSince  time.Time // first reconcile that saw several connectors; zero = not now
	multiLogged bool
	lastSweep   time.Time            // last listing of every visible zone
	ownedZones  map[string]bool      // zones that held an owned record at their last listing
	absentSince map[string]time.Time // hostname -> first reconcile its owned record had no route
	// Adopted tunnel only.
	rulesIn   string          // ID of the tunnel the next two are about
	ruleHosts map[string]bool // hostnames with rules of ours at the last confirmed write
	releasing map[string]bool // record deleted, fallback rule not confirmed gone
	editedAt  time.Time       // last edit that collided with a write

	lastFatal    string
	loggedRoutes map[string]bool

	mu       sync.Mutex
	status   Status
	outcomes []RouteOutcome // replaced as a whole, never modified
}

// Status returns a snapshot for the health file.
func (p *provider) Status() Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.status
}

// Outcomes returns the per-route result. See Provider.
func (p *provider) Outcomes() []RouteOutcome {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.outcomes
}

// blockedRoutes is a set of routes that share one reason not to be served, or,
// with kept set, one problem while they still are.
type blockedRoutes struct {
	code   string // RouteBlocked*
	kept   bool
	routes []Route
	err    error // the message for logs and Status.LastError
}

// outcome collects what one reconcile did.
type outcome struct {
	fatal       error           // provider-wide: nothing (more) could be applied
	blocked     []blockedRoutes // routes skipped; the others were applied
	served      []Route         // routes in the applied ingress list
	rules       int             // routes in the applied ingress list
	rulesKnown  bool
	connections int
	connKnown   bool
	warning     string // see Status.Warning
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
	for _, b := range out.blocked {
		errs = append(errs, fmt.Errorf("cloudflare: %w", b.err))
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
		for _, b := range out.blocked {
			msg := b.err.Error()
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
	for _, b := range out.blocked {
		msgs = append(msgs, b.err.Error())
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	s := &p.status
	switch {
	case out.fatal != nil:
		s.State = StateError
	case len(out.blocked) > 0 || out.warning != "":
		s.State = StateDegraded
	default:
		s.State = StateOK
	}
	if out.fatal == nil {
		s.LastSuccessAt = p.now()
	}
	s.LastError = strings.Join(msgs, "; ")
	s.PublicError = out.publicError()
	if p.tun != nil {
		s.TunnelID = p.tun.ID
		s.TunnelName = p.tun.Name
	}
	if out.rulesKnown {
		s.Routes = out.rules
		p.outcomes = out.perRoute()
	}
	if out.connKnown {
		s.Connections = out.connections
		s.Warning = out.warning
	}
}

// perRoute lists every route of the reconcile with its result.
func (out *outcome) perRoute() []RouteOutcome {
	var all []RouteOutcome
	add := func(routes []Route, code string) {
		for _, r := range routes {
			all = append(all, RouteOutcome{ContainerName: r.ContainerName, Hostname: r.Hostname, Path: r.Path, Blocked: code})
		}
	}
	add(out.served, "")
	for _, b := range out.blocked {
		if !b.kept {
			add(b.routes, b.code)
		}
	}
	return all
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
		return publicErrorf("the API token sees no zone; give it Zone Read on the zones DockTail may publish under")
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
	adopted := p.cfg.Tunnel != ""
	findTunnel := p.ensureTunnel
	if adopted {
		findTunnel = p.adoptTunnel
	}
	state, err := findTunnel(ctx, account)
	if err != nil {
		return err
	}

	// 3. Token. Rotating the tunnel's secret changes it without changing the
	// tunnel, so it is read again now and then, and before the file is written.
	if now := p.now(); p.token == "" || now.Sub(p.tokenAt) >= sweepEvery || !tokenFileCurrent(p.tokenPath, p.token) {
		tok, err := getTunnelToken(ctx, p.api, account, p.tun.ID)
		if err != nil {
			p.dropTunnelOn(err)
			return fmt.Errorf("read tunnel token: %w", err)
		}
		p.token, p.tokenAt = tok, now
	}

	// 4. Current configuration and desired set.
	cfg, err := getRawConfig(ctx, p.api, account, p.tun.ID)
	if err != nil {
		p.dropTunnelOn(err)
		return fmt.Errorf("read tunnel configuration: %w", err)
	}
	// Routes installed earlier outlive the loss of their zone. In an adopted
	// tunnel only this process's memory tells whose rule it is; without it the
	// rule stays too, untouched like a foreign one.
	installed := map[string]bool{}
	if !adopted {
		for _, r := range cfg.rules {
			installed[ruleHost(r.ingressRule)] = true
		}
	} else if p.rulesIn == p.tun.ID {
		installed = p.ruleHosts
	}
	byHost, kept, blocked := p.desired(routes, zones, installed)
	out.blocked = append(out.blocked, blocked...)

	// 5. DNS, adds first. Owned records are listed up front (step 7 reuses
	// the list): in every visible zone on the first reconcile and every
	// sweepEvery, else only in zones that matter now.
	now := p.now()
	fullSweep := p.lastSweep.IsZero() || now.Sub(p.lastSweep) >= sweepEvery
	listZones := map[string]bool{}
	for _, hr := range byHost {
		listZones[hr.zone.ID] = true
	}
	for id := range p.ownedZones {
		listZones[id] = true
	}
	owned := map[string][]dnsRecord{}
	for _, z := range zones {
		if !fullSweep && !listZones[z.ID] {
			continue
		}
		recs, err := ownedRecords(ctx, p.api, z.ID, p.key)
		if err != nil {
			return fmt.Errorf("list DNS records in zone %s: %w", z.Name, err)
		}
		if len(recs) > 0 {
			p.ownedZones[z.ID] = true
		} else {
			delete(p.ownedZones, z.ID)
		}
		for _, r := range recs {
			h := strings.ToLower(strings.TrimSuffix(r.Name, "."))
			owned[h] = append(owned[h], r)
		}
	}
	if fullSweep {
		p.lastSweep = now
		// Forget grace clocks of records that are gone.
		for h := range p.absentSince {
			if len(owned[h]) == 0 {
				delete(p.absentSince, h)
			}
		}
	}
	target := cnameTarget(p.tun.ID)
	// In an adopted tunnel, find the hostnames with a foreign rule before any
	// record is touched.
	var own ruleOwners
	if adopted {
		own = p.ruleOwners(owned, zones, target)
		ours := own.hosts(cfg.rules)
		// Written by an earlier reconcile that did not get to confirm them.
		for h := range own.pending {
			if !ours[h] || own.established[h] {
				continue
			}
			for i, r := range owned[h] {
				if err := p.confirm(ctx, h, r, target); err != nil {
					return err
				}
				owned[h][i].Comment = p.comment
			}
			own.established[h] = true
			delete(own.pending, h)
		}
		foreign := foreignHosts(cfg.rules, ours)
		for h, hr := range byHost {
			hr.foreignRule = foreign[h]
			if !own.established[h] {
				hr.pendingHash = rulesHash(adoptedRules(hr.routes, nil))
			}
		}
	}
	hosts := make([]string, 0, len(byHost))
	for h := range byHost {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)
	served := kept
	for _, h := range hosts {
		hr := byHost[h]
		ok, err := p.ensureRecord(ctx, h, hr, owned[h], target)
		var rej *rejectedWrite
		if errors.As(err, &rej) {
			out.blocked = append(out.blocked, blockedRoutes{
				code:   RouteBlockedDNSRejected,
				routes: hr.routes,
				err:    fmt.Errorf("hostname %s (%s): Cloudflare rejected the DNS record: %w", h, containerList(hr.routes), rej.err),
			})
			continue
		}
		if err != nil {
			return err
		}
		if !ok {
			out.blocked = append(out.blocked, blockedRoutes{code: hr.conflictCode, routes: hr.routes, err: hr.conflict})
			continue
		}
		p.ownedZones[hr.zone.ID] = true
		served = append(served, hr.routes...)
		if hr.pending != nil {
			own.pending[h] = hr.pendingHash
		}
	}

	// 6. Ingress.
	if adopted {
		served, err = p.writeAdopted(ctx, account, cfg, own, byHost, served, out)
	} else {
		err = p.writeIngress(ctx, account, cfg, desiredRules(served), owned)
	}
	if err != nil {
		return err
	}
	out.rules, out.rulesKnown = len(served), true
	out.served = served

	// 7. Token file, as soon as the routes are in place (never before: on a
	// first start the connector must find the routes), and before the record
	// removals, so one that keeps failing cannot keep the connector down.
	if !tokenFileCurrent(p.tokenPath, p.token) {
		replaced := tokenFileDiffers(p.tokenPath, p.token)
		if err := writeTokenFile(p.tokenPath, p.token); err != nil {
			return err
		}
		if replaced && !p.restartTold {
			p.log.Error().Str("tunnel", p.tun.Name).
				Msg("The tunnel token changed: restart cloudflared once so it uses the new one (docker restart <your cloudflared container>)")
		}
		p.restartTold = false
		p.log.Info().Str("path", p.tokenPath).Msg("Wrote the Cloudflare tunnel token for cloudflared")
	}

	// 8. DNS. The rules are confirmed, so pending records become established.
	for _, h := range hosts {
		hr := byHost[h]
		if hr.pending == nil {
			continue
		}
		if err := p.confirm(ctx, h, *hr.pending, target); err != nil {
			return err
		}
		own.established[h] = true
		delete(own.pending, h)
	}
	// Removals: an owned record whose hostname is not served and has no route
	// asking for it, once it has been absent for recordGrace.
	keep := wantedHostnames(routes)
	names := make([]string, 0, len(owned))
	for h := range owned {
		names = append(names, h)
	}
	sort.Strings(names)
	released := false
	for _, h := range names {
		if keep[h] {
			delete(p.absentSince, h)
			continue
		}
		// A record that never got its rules needs no grace: it served nothing,
		// and would lead to the adopted tunnel's catch-all.
		if own.pending[h] == "" {
			since, ok := p.absentSince[h]
			if !ok {
				p.absentSince[h] = now
				p.log.Info().Str("hostname", h).Dur("grace", recordGrace).Msg("Cloudflare route removed; its DNS record goes after the grace period")
				continue
			}
			if now.Sub(since) < recordGrace {
				continue
			}
		}
		for _, r := range owned[h] {
			if err := deleteRecord(ctx, p.api, r.ZoneID, r.ID); err != nil && !isNotFound(err) {
				return fmt.Errorf("delete DNS record %s: %w", h, err)
			}
		}
		delete(p.absentSince, h)
		p.log.Info().Str("hostname", h).Msg("Removed Cloudflare DNS record")
		if own.established[h] {
			delete(own.established, h)
			p.releasing[h] = true
			released = true
		}
	}
	// In an adopted tunnel the 404 of a removed hostname goes last, so the
	// hostname never falls through to a foreign rule.
	if released {
		own.releasing = p.releasing
		if cfg, err = getRawConfig(ctx, p.api, account, p.tun.ID); err != nil {
			return fmt.Errorf("read tunnel configuration: %w", err)
		}
		if _, err := p.writeAdopted(ctx, account, cfg, own, byHost, served, out); err != nil {
			return err
		}
	}

	// 9. Connections.
	out.warning = p.checkConnections(state)
	if w := p.editedWarning(); w != "" {
		out.warning = strings.Trim(out.warning+"; "+w, "; ")
	}
	out.connections, out.connKnown = len(activeConnections(state.Connections)), true
	return nil
}

// writeIngress makes rules the whole ingress list of the host's own tunnel.
// cfg is its current configuration, owned are the records DockTail manages, by
// hostname.
func (p *provider) writeIngress(ctx context.Context, account string, cfg rawConfig, rules []ingressRule, owned map[string][]dnsRecord) error {
	var current []ingressRule
	for _, r := range cfg.rules {
		current = append(current, r.ingressRule)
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
				p.restartTold = true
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
			return state, publicErrorf("several tunnels carry host key %s: %s; delete all but one in the Cloudflare dashboard, or set CLOUDFLARE_INSTANCE", p.key, strings.Join(names, ", "))
		}
		p.tun = &tunnel{ID: state.ID, Name: state.Name}
		p.hadTunnel = true
		p.token = ""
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

// wantedHostnames returns every hostname some route asks for, served or not.
// Its owned record is never deleted: a conflict or a refused write drops the
// rule, not the record.
func wantedHostnames(routes []Route) map[string]bool {
	out := map[string]bool{}
	for _, r := range routes {
		out[strings.ToLower(strings.TrimSuffix(strings.TrimSpace(r.Hostname), "."))] = true
	}
	return out
}

// tokenFileExists reports a non-empty token file left from an earlier run.
func tokenFileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

// hostRoutes is everything served under one hostname.
type hostRoutes struct {
	zone   zone
	routes []Route
	// Set by ensureRecord when the hostname is not ours.
	conflict     error
	conflictCode string // RouteBlocked*

	// Adopted tunnel only.
	foreignRule bool       // the tunnel has a rule for it that is not ours
	pendingHash string     // rulesHash of the rules to write; "" = the record is established
	pending     *dnsRecord // the record ensureRecord left pending
}

// desired drops duplicate hostname+path pairs and routes without a zone, and
// groups the rest by hostname. Routes without a zone whose hostname is
// installed are returned as kept: the token lost sight of the zone, the
// container still wants the route.
func (p *provider) desired(routes []Route, zones []zone, installed map[string]bool) (byHost map[string]*hostRoutes, kept []Route, blocked []blockedRoutes) {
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
	byHost = map[string]*hostRoutes{}
	for _, k := range order {
		g := groups[k]
		if len(g) > 1 {
			path := k.path
			if path == "" {
				path = "/"
			}
			blocked = append(blocked, blockedRoutes{
				code:   RouteBlockedDuplicateRoute,
				routes: g,
				err:    fmt.Errorf("hostname %s path %s is claimed by containers %s; neither is served", k.host, path, containerList(g)),
			})
			continue
		}
		r := g[0]
		z, ok := zoneFor(r.Hostname, zones)
		if !ok && installed[r.Hostname] {
			kept = append(kept, r)
			blocked = append(blocked, blockedRoutes{
				code:   RouteBlockedZoneNotVisible,
				kept:   true,
				routes: g,
				err:    fmt.Errorf("hostname %s (%s): its zone is no longer visible to the API token; the route is kept, but DockTail cannot manage its DNS record. Give the token Zone Read and DNS Edit on the zone", r.Hostname, containerList(g)),
			})
			continue
		}
		if !ok {
			blocked = append(blocked, blockedRoutes{
				code:   RouteBlockedZoneNotVisible,
				routes: g,
				err:    fmt.Errorf("hostname %s (%s): no zone visible to the API token contains it; give the token Zone Read and DNS Edit on its zone", r.Hostname, containerList(g)),
			})
			continue
		}
		hr := byHost[r.Hostname]
		if hr == nil {
			hr = &hostRoutes{zone: z}
			byHost[r.Hostname] = hr
		}
		hr.routes = append(hr.routes, r)
	}
	return byHost, kept, blocked
}

// rejectedWrite is a DNS create or repoint the API refused for good (see
// isRejection; e.g. a record that appeared since the lookup). It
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
// (with hr.conflict set) when the hostname has an A, AAAA or CNAME record that
// is not ours (MX, TXT and the like coexist with a proxied CNAME), or when the
// adopted tunnel has a foreign rule for it, a *rejectedWrite when the API
// refused the write, and any other error for API failures.
func (p *provider) ensureRecord(ctx context.Context, host string, hr *hostRoutes, mine []dnsRecord, target string) (bool, error) {
	comment := p.comment
	if hr.pendingHash != "" {
		comment = pendingComment(p.key, hr.pendingHash)
	}
	if len(mine) > 0 && hr.foreignRule {
		// A record of ours that still points at another tunnel stays as it is.
		for _, r := range mine {
			if pendingHash(r.Comment) != "" && pointsTo(r, target) {
				if err := p.deletePending(ctx, host, &r); err != nil {
					return false, err
				}
			}
		}
		hr.conflictCode = RouteBlockedDNSConflict
		hr.conflict = foreignRuleErr(host, hr.routes)
		return false, nil
	}
	if len(mine) > 0 {
		// A CNAME cannot share its name with an A, AAAA or other CNAME, so
		// ours is the only one of those there.
		for _, r := range mine {
			if !isCurrent(r, target, comment) {
				if err := repointCNAME(ctx, p.api, r.ZoneID, r.ID, host, target, comment); err != nil {
					hr.pending = nil
					return false, writeErr("repoint", host, err)
				}
				p.log.Info().Str("hostname", host).Str("target", target).Msg("Repointed Cloudflare DNS record")
			}
			if hr.pendingHash != "" {
				hr.pending = &r
			}
		}
		return true, nil
	}
	existing, err := collidingRecords(ctx, p.api, hr.zone.ID, host)
	if err != nil {
		return false, wrapDNS("look up", host, err)
	}
	if len(existing) == 0 && hr.foreignRule {
		hr.conflictCode = RouteBlockedDNSConflict
		hr.conflict = foreignRuleErr(host, hr.routes)
		return false, nil
	}
	if len(existing) == 0 {
		id, err := createCNAME(ctx, p.api, hr.zone.ID, host, target, comment)
		if err != nil {
			return false, writeErr("create", host, err)
		}
		if hr.pendingHash != "" {
			hr.pending = &dnsRecord{ID: id, ZoneID: hr.zone.ID}
		}
		p.log.Info().Str("hostname", host).Str("target", target).Msg("Created Cloudflare DNS record")
		return true, nil
	}
	hr.conflictCode = RouteBlockedDNSConflict
	reason := fmt.Sprintf("a %s record DockTail does not manage exists", existing[0].Type)
	for _, r := range existing {
		if k := commentKey(r.Comment); k != "" && k != p.key {
			hr.conflictCode = RouteBlockedDNSOtherHost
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

// activeConnections drops connections Cloudflare marks as pending a
// reconnect: they belong to a connector that is going away.
func activeConnections(conns []connection) []connection {
	var out []connection
	for _, c := range conns {
		if !c.IsPendingReconnect {
			out = append(out, c)
		}
	}
	return out
}

// checkConnections logs a tunnel without connector (once per change) and
// several connectors sharing the tunnel for connectorOverlap (once until it
// clears). On an adopted tunnel several connectors are normal; it returns the
// warning of checkOrigins instead.
func (p *provider) checkConnections(state tunnel) string {
	state.Connections = activeConnections(state.Connections)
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
	if p.cfg.Tunnel != "" {
		return p.checkOrigins(state)
	}
	ids := clientIDs(state.Connections)
	if len(ids) <= 1 {
		if p.multiLogged {
			p.log.Info().Str("tunnel", state.Name).Msg("Only one cloudflared is connected to the Cloudflare tunnel again")
		}
		p.multiSince, p.multiLogged = time.Time{}, false
		return ""
	}
	now := p.now()
	if p.multiSince.IsZero() {
		p.multiSince = now
	}
	if now.Sub(p.multiSince) >= connectorOverlap && !p.multiLogged {
		p.log.Error().Str("tunnel", state.Name).Strs("connectors", ids).
			Msg("Several cloudflared connectors share this host's Cloudflare tunnel: another DockTail (a cloned VM, or a second instance on this host) uses the same host key. Set CLOUDFLARE_INSTANCE on one of them")
		p.multiLogged = true
	}
	return ""
}
