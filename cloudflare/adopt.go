package cloudflare

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Adoption: with Config.Tunnel set, DockTail serves its routes through a
// tunnel the user created. It never creates, renames or deletes that tunnel,
// and of its configuration it only touches DockTail's own rules: those whose
// hostname has a DNS record with this host's comment. Everything else is
// carried over as raw JSON.

// adoptWrites is how often one reconcile writes the adopted tunnel's
// configuration before it gives up because someone else keeps changing it.
const adoptWrites = 3

// adoptRetryDelay is the pause before a write is repeated. Tests shorten it.
var adoptRetryDelay = time.Second

// rawRule is an ingress rule with the JSON it was read from, so a rule
// DockTail does not own is written back with every field it had.
type rawRule struct {
	ingressRule
	raw json.RawMessage
}

func (r *rawRule) UnmarshalJSON(b []byte) error {
	r.raw = append(json.RawMessage(nil), b...)
	return json.Unmarshal(b, &r.ingressRule)
}

func (r rawRule) MarshalJSON() ([]byte, error) { return r.raw, nil }

// rawConfig is a tunnel's whole configuration. fields holds every top-level
// setting (warp-routing, originRequest, ...) besides the ingress list.
type rawConfig struct {
	version int
	fields  map[string]json.RawMessage
	rules   []rawRule
}

func getRawConfig(ctx context.Context, c *client, account, id string) (rawConfig, error) {
	var res struct {
		Version int                        `json:"version"`
		Config  map[string]json.RawMessage `json:"config"`
	}
	if _, err := c.do(ctx, http.MethodGet, configPath(account, id), nil, nil, &res); err != nil {
		return rawConfig{}, err
	}
	cfg := rawConfig{version: res.Version, fields: res.Config}
	if in := res.Config["ingress"]; len(in) > 0 {
		if err := json.Unmarshal(in, &cfg.rules); err != nil {
			return rawConfig{}, fmt.Errorf("decode the tunnel's ingress rules: %w", err)
		}
	}
	return cfg, nil
}

// putRawConfig writes cfg with its ingress list replaced by rules and returns
// the version Cloudflare gave it (0 when the answer has none).
func putRawConfig(ctx context.Context, c *client, account, id string, cfg rawConfig, rules []rawRule) (int, error) {
	config := map[string]any{}
	for k, v := range cfg.fields {
		config[k] = v
	}
	config["ingress"] = rules
	var res struct {
		Version int `json:"version"`
	}
	_, err := c.do(ctx, http.MethodPut, configPath(account, id), nil, map[string]any{"config": config}, &res)
	return res.Version, err
}

// ruleHost is the rule's hostname as DockTail compares it.
func ruleHost(r ingressRule) string {
	return strings.ToLower(strings.TrimSuffix(r.Hostname, "."))
}

// matchesAll reports a rule for every hostname and path.
func matchesAll(r ingressRule) bool {
	return (r.Hostname == "" || r.Hostname == "*") && r.Path == ""
}

// shadows reports whether a foreign rule placed before a rule for host could
// answer its requests. Own hostnames never equal a foreign rule's, so only
// rules for all hostnames and wildcards can.
func shadows(foreign ingressRule, host string) bool {
	h := ruleHost(foreign)
	return h == "" || h == "*" || (strings.HasPrefix(h, "*.") && strings.HasSuffix(host, h[1:]))
}

// foreignHosts returns the hostnames with a rule DockTail does not own.
func foreignHosts(rules []rawRule, ours map[string]bool) map[string]bool {
	out := map[string]bool{}
	for _, r := range rules {
		if h := ruleHost(r.ingressRule); h != "" && !ours[h] {
			out[h] = true
		}
	}
	return out
}

// settled reports whether the list already serves the own rules: exactly
// these, in this order, none behind a foreign rule that would answer first.
// Foreign rules for other hostnames may stand in between, so several DockTail
// hosts on one tunnel do not keep reordering each other's rules.
func settled(rules []rawRule, ours map[string]bool, own []ingressRule) bool {
	var mine, foreign []ingressRule
	for _, r := range rules {
		h := ruleHost(r.ingressRule)
		if !ours[h] {
			foreign = append(foreign, r.ingressRule)
			continue
		}
		for _, f := range foreign {
			if shadows(f, h) {
				return false
			}
		}
		mine = append(mine, r.ingressRule)
	}
	return sameRules(mine, own)
}

// mergeRules puts the own rules before every foreign one, which stay as they
// are and in their order, and adds the 404 catch-all only when there is none.
func mergeRules(rules []rawRule, ours map[string]bool, own []ingressRule) ([]rawRule, error) {
	out := make([]rawRule, 0, len(rules)+len(own)+1)
	add := func(r ingressRule) error {
		b, err := json.Marshal(r)
		out = append(out, rawRule{ingressRule: r, raw: b})
		return err
	}
	for _, r := range own {
		if err := add(r); err != nil {
			return nil, err
		}
	}
	for _, r := range rules {
		if !ours[ruleHost(r.ingressRule)] {
			out = append(out, r)
		}
	}
	if len(out) == 0 || !matchesAll(out[len(out)-1].ingressRule) {
		if err := add(ingressRule{Service: catchAllService}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// adoptTunnel finds the tunnel CLOUDFLARE_TUNNEL names and returns its
// current state. It only ever reads.
func (p *provider) adoptTunnel(ctx context.Context, account string) (tunnel, error) {
	if p.tun != nil {
		t, err := getTunnel(ctx, p.api, account, p.tun.ID)
		switch {
		case isNotFound(err), err == nil && t.DeletedAt != nil:
			p.log.Warn().Str("tunnel_id", p.tun.ID).Msg("The adopted Cloudflare tunnel was deleted; looking CLOUDFLARE_TUNNEL up again")
			p.tun = nil
		case err != nil:
			return tunnel{}, fmt.Errorf("read tunnel: %w", err)
		default:
			p.tun.Name = t.Name
			return t, p.checkRemote(t)
		}
	}
	all, err := liveTunnels(ctx, p.api, account)
	if err != nil {
		return tunnel{}, fmt.Errorf("list tunnels: %w", err)
	}
	var found *tunnel
	for i := range all {
		if strings.EqualFold(all[i].ID, p.cfg.Tunnel) {
			found = &all[i]
			break
		}
		if all[i].Name == p.cfg.Tunnel {
			found = &all[i]
		}
	}
	if found == nil {
		return tunnel{}, fmt.Errorf("CLOUDFLARE_TUNNEL: the account has no tunnel with the name or ID %q; DockTail does not create it. Copy the name or ID of a remotely managed tunnel from Zero Trust > Networks > Tunnels (a locally managed one must first be migrated to remote management there)", p.cfg.Tunnel)
	}
	if err := p.checkRemote(*found); err != nil {
		return tunnel{}, err
	}
	p.tun = &tunnel{ID: found.ID, Name: found.Name}
	p.token = ""
	p.log.Info().Str("key", p.key).Str("tunnel", found.Name).Str("tunnel_id", found.ID).
		Msg("Adopted the existing Cloudflare tunnel; DockTail only changes its own rules in it")
	return *found, nil
}

func (p *provider) checkRemote(t tunnel) error {
	if !t.locallyManaged() {
		return nil
	}
	return fmt.Errorf("CLOUDFLARE_TUNNEL: tunnel %s is locally managed (its routes are in a config.yml), so routes set through the API are ignored; migrate it to remote management in the Cloudflare dashboard (Zero Trust > Networks > Tunnels, open the tunnel and start the migration)", t.Name)
}

// foreignRuleErr is the conflict of a hostname the tunnel already has a rule
// for.
func foreignRuleErr(host string, routes []Route) error {
	return fmt.Errorf("hostname %s (%s) is not served: the adopted tunnel has a rule for it that DockTail does not manage; DockTail leaves it untouched. Remove that rule in the Cloudflare dashboard to let DockTail serve the hostname", host, containerList(routes))
}

// writeAdopted makes the adopted tunnel serve byHost's hostnames and returns
// the routes it serves. cfg is the configuration the conflicts were checked
// against; ours are the hostnames whose record was DockTail's at that time.
// Every write starts from a fresh read and is read back.
func (p *provider) writeAdopted(ctx context.Context, account string, cfg rawConfig, ours map[string]bool, byHost map[string]*hostRoutes, served []Route, out *outcome) ([]Route, error) {
	desired := func() []ingressRule {
		rules := desiredRules(served)
		return rules[:len(rules)-1] // without the catch-all
	}
	own := desired()
	if settled(cfg.rules, ours, own) {
		return served, nil
	}
	for _, r := range removedRules(ownRules(cfg.rules, ours), own) {
		p.log.Info().Str("hostname", r.Hostname).Str("path", r.Path).Msg("Removing Cloudflare route")
	}
	writes, paused := 0, false
	for {
		cfg, err := getRawConfig(ctx, p.api, account, p.tun.ID)
		if err != nil {
			p.dropTunnelOn(err)
			return nil, fmt.Errorf("read tunnel configuration: %w", err)
		}
		// A rule added for one of our hostnames since the conflict check.
		foreign := foreignHosts(cfg.rules, ours)
		var left []Route
		lost := map[string]bool{}
		for _, r := range served {
			if foreign[r.Hostname] {
				lost[r.Hostname] = true
			} else {
				left = append(left, r)
			}
		}
		if len(lost) > 0 {
			served = left
			own = desired()
			for h := range lost {
				hr := byHost[h]
				// Our record would turn the rule into ours next time.
				if hr.created != "" {
					if err := deleteRecord(ctx, p.api, hr.zone.ID, hr.created); err != nil && !isNotFound(err) {
						return nil, wrapDNS("delete", h, err)
					}
				}
				out.blocked = append(out.blocked, blockedRoutes{code: RouteBlockedDNSConflict, routes: hr.routes, err: foreignRuleErr(h, hr.routes)})
			}
		}
		if settled(cfg.rules, ours, own) {
			if writes > 0 {
				p.log.Info().Int("routes", len(own)).Str("tunnel", p.tun.Name).Msg("Updated DockTail's routes in the adopted Cloudflare tunnel")
			}
			return served, nil
		}
		if writes == adoptWrites {
			return nil, fmt.Errorf("the configuration of tunnel %s was changed by someone else during each of %d writes; trying again on the next reconcile", p.tun.Name, adoptWrites)
		}
		if writes > 0 && !paused {
			p.log.Warn().Str("tunnel", p.tun.Name).Msg("The adopted Cloudflare tunnel's configuration changed while DockTail wrote it; writing again")
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(adoptRetryDelay):
			}
			paused = true
			continue // the next write must build on the newest list
		}
		paused = false
		rules, err := mergeRules(cfg.rules, ours, own)
		if err != nil {
			return nil, err
		}
		version, err := putRawConfig(ctx, p.api, account, p.tun.ID, cfg, rules)
		if err != nil {
			p.dropTunnelOn(err)
			return nil, fmt.Errorf("write tunnel configuration: %w", err)
		}
		writes++
		if cfg.version > 0 && version > cfg.version+1 {
			// The API has no conditional write, so this can only be reported.
			p.log.Error().Str("tunnel", p.tun.Name).Int("read_version", cfg.version).Int("written_version", version).
				Msg("The adopted Cloudflare tunnel was edited in the moment DockTail wrote it, and that edit may be lost; check the tunnel's routes in the dashboard")
		}
		for _, r := range served {
			ours[r.Hostname] = true
		}
	}
}

func ownRules(rules []rawRule, ours map[string]bool) []ingressRule {
	var out []ingressRule
	for _, r := range rules {
		if ours[ruleHost(r.ingressRule)] {
			out = append(out, r.ingressRule)
		}
	}
	return out
}

// checkOrigins returns a warning when connectors at several origin addresses
// have shared the adopted tunnel for connectorOverlap. Cloudflare spreads
// requests over all of them, and one on another machine usually cannot reach
// this host's containers. DockTail cannot tell which connector is its own, so
// several behind one address (cloudflared twice on this host) pass silently.
// The addresses are logged here only; the warning also goes to DockTail Cloud.
func (p *provider) checkOrigins(t tunnel) string {
	seen := map[string]bool{}
	var ips []string
	for _, c := range t.Connections {
		if c.OriginIP != "" && !seen[c.OriginIP] {
			seen[c.OriginIP] = true
			ips = append(ips, c.OriginIP)
		}
	}
	sort.Strings(ips)
	if len(ips) < 2 || len(clientIDs(t.Connections)) < 2 {
		if p.multiLogged {
			p.log.Info().Str("tunnel", t.Name).Msg("The adopted Cloudflare tunnel's connectors share one origin address again")
		}
		p.multiSince, p.multiLogged = time.Time{}, false
		return ""
	}
	now := p.now()
	if p.multiSince.IsZero() {
		p.multiSince = now
	}
	if now.Sub(p.multiSince) < connectorOverlap {
		return ""
	}
	msg := fmt.Sprintf("the adopted tunnel has connectors at %d origin addresses; Cloudflare sends requests to any of them, and those on other machines may not reach this host's containers", len(ips))
	if !p.multiLogged {
		p.log.Warn().Str("tunnel", t.Name).Strs("origin_ips", ips).Msg(msg)
		p.multiLogged = true
	}
	return msg
}
