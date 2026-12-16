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
// and of its configuration it only touches the rules that carry its mark (see
// ownership.go). Everything else is carried over as raw JSON.

// adoptWrites is how often one reconcile writes the adopted tunnel's
// configuration before it gives up because someone else keeps changing it.
const adoptWrites = 3

// editWarning is how long an edit that collided with a write of DockTail's
// stays a warning in the status, so a person gets to see it.
const editWarning = time.Hour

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
		Version *int                       `json:"version"`
		Config  map[string]json.RawMessage `json:"config"`
	}
	if _, err := c.do(ctx, http.MethodGet, configPath(account, id), nil, nil, &res); err != nil {
		return rawConfig{}, err
	}
	// Only a tunnel that was never configured (version 0) has no config.
	if res.Version == nil || (res.Config == nil && *res.Version != 0) {
		return rawConfig{}, fmt.Errorf("cloudflare API GET %s: the answer has no configuration", configPath(account, id))
	}
	cfg := rawConfig{version: *res.Version, fields: res.Config}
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

// shadows reports whether a foreign rule placed before a rule of DockTail's for
// host could answer its requests.
func shadows(foreign ingressRule, host string) bool {
	h := ruleHost(foreign)
	return h == "" || h == "*" || h == host || (strings.HasPrefix(h, "*.") && strings.HasSuffix(host, h[1:]))
}

// settled reports whether the list already serves the own rules: exactly
// these, in this order, none behind a foreign rule that would answer first.
// Foreign rules for other hostnames may stand in between, so several DockTail
// hosts on one tunnel do not keep reordering each other's rules.
func settled(rules []rawRule, mark string, own []ingressRule) bool {
	var mine, foreign []ingressRule
	for _, r := range rules {
		if !isMarked(r.ingressRule, mark) {
			foreign = append(foreign, r.ingressRule)
			continue
		}
		for _, f := range foreign {
			if shadows(f, ruleHost(r.ingressRule)) {
				return false
			}
		}
		mine = append(mine, r.ingressRule)
	}
	return sameRules(mine, own)
}

// mergeRules puts the own rules before every foreign one, which stay as they
// are and in their order, and adds the 404 catch-all only when there is none.
func mergeRules(rules []rawRule, mark string, own []ingressRule) ([]rawRule, error) {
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
		if !isMarked(r.ingressRule, mark) {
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
		return tunnel{}, publicErrorf("CLOUDFLARE_TUNNEL: the account has no tunnel with the name or ID %q; DockTail does not create it. Copy the name or ID of a remotely managed tunnel from Zero Trust > Networks > Tunnels (a locally managed one must first be migrated to remote management there)", p.cfg.Tunnel)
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
	return publicErrorf("CLOUDFLARE_TUNNEL: tunnel %s is locally managed (its routes are in a config.yml), so routes set through the API are ignored; migrate it to remote management in the Cloudflare dashboard (Zero Trust > Networks > Tunnels, open the tunnel and start the migration)", t.Name)
}

// foreignRuleErr is the conflict of a hostname the tunnel already has a rule
// for.
func foreignRuleErr(host string, routes []Route) error {
	return fmt.Errorf("hostname %s (%s) is not served: the adopted tunnel has a rule for it that DockTail does not manage; DockTail leaves it untouched. Remove that rule in the Cloudflare dashboard to let DockTail serve the hostname", host, containerList(routes))
}

// writeAdopted makes the adopted tunnel serve the served routes and returns
// those it does serve: a hostname that has a foreign rule and none of DockTail's
// is a conflict. Every other hostname with a marked rule, and those in records
// (whose record leads here), gets a 404, unless gone proves that it has no
// record. A hostname in held gets a 404 instead of its routes, which are returned
// all the same. cfg is the configuration read last; every write starts from a fresh
// read and is read back.
func (p *provider) writeAdopted(ctx context.Context, account string, cfg rawConfig, served []Route, held, records, gone map[string]bool, out *outcome) ([]Route, error) {
	read := func() (err error) {
		if cfg, err = getRawConfig(ctx, p.api, account, p.tun.ID); err != nil {
			p.dropTunnelOn(err)
			return fmt.Errorf("read tunnel configuration: %w", err)
		}
		return nil
	}
	mark := ruleMark(p.key)
	writes, written, fresh := 0, 0, false
	for {
		marked, foreign := ruleOwners(cfg.rules, mark)
		var routes []Route
		conflicts, shared := map[string][]Route{}, map[string][]Route{}
		for _, r := range served {
			if foreign[r.Hostname] && !marked[r.Hostname] {
				conflicts[r.Hostname] = append(conflicts[r.Hostname], r)
				continue
			}
			if foreign[r.Hostname] {
				shared[r.Hostname] = append(shared[r.Hostname], r)
			}
			routes = append(routes, r)
		}
		fallback := map[string]bool{}
		for h := range marked {
			fallback[h] = !gone[h]
		}
		for h := range records {
			fallback[h] = marked[h] || !foreign[h]
		}
		var open []Route
		for _, r := range routes {
			if held[r.Hostname] {
				fallback[r.Hostname] = true
			} else {
				open = append(open, r)
			}
		}
		rules := adoptedRules(open, fallback, mark)

		if settled(cfg.rules, mark, rules) {
			if writes > 0 {
				p.log.Info().Int("routes", len(routes)).Str("tunnel", p.tun.Name).Msg("Updated DockTail's routes in the adopted Cloudflare tunnel")
			}
			for _, h := range sortedKeys(conflicts) {
				out.blocked = append(out.blocked, blockedRoutes{code: RouteBlockedDNSConflict, routes: conflicts[h], err: foreignRuleErr(h, conflicts[h])})
			}
			for _, h := range sortedKeys(shared) {
				out.blocked = append(out.blocked, blockedRoutes{
					code: RouteBlockedDNSConflict, kept: true, routes: shared[h],
					err: fmt.Errorf("hostname %s (%s): the adopted tunnel also has a rule for it that DockTail does not manage; DockTail's come first, so it has no effect or only part of it. Remove that rule, or stop the container", h, containerList(shared[h])),
				})
			}
			return routes, nil
		}
		if written > 0 && cfg.version > written {
			p.editedAt = p.now()
		}
		if writes == adoptWrites {
			return nil, publicErrorf("the configuration of tunnel %s was changed by someone else during each of %d writes; trying again on the next reconcile", p.tun.Name, adoptWrites)
		}
		if !fresh { // a write must build on the newest list
			if writes > 0 {
				p.log.Warn().Str("tunnel", p.tun.Name).Msg("The adopted Cloudflare tunnel's configuration changed while DockTail wrote it; writing again")
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(adoptRetryDelay):
				}
			}
			if err := read(); err != nil {
				return nil, err
			}
			fresh = true
			continue
		}

		if writes == 0 {
			p.logRemoved(cfg.rules, rules, mark)
		}
		merged, err := mergeRules(cfg.rules, mark, rules)
		if err != nil {
			return nil, err
		}
		written, err = putRawConfig(ctx, p.api, account, p.tun.ID, cfg, merged)
		if err != nil {
			p.dropTunnelOn(err)
			return nil, fmt.Errorf("write tunnel configuration: %w", err)
		}
		writes++
		if cfg.version > 0 && written > cfg.version+1 {
			// The API has no conditional write, so this can only be reported.
			p.editedAt = p.now()
			p.log.Error().Str("tunnel", p.tun.Name).Int("read_version", cfg.version).Int("written_version", written).
				Msg("The adopted Cloudflare tunnel was edited in the moment DockTail wrote it, and that edit may be lost; check the tunnel's routes in the dashboard")
		}
		if err := read(); err != nil {
			return nil, err
		}
		fresh = false
	}
}

// logRemoved logs the routes of DockTail's that a write takes out.
func (p *provider) logRemoved(current []rawRule, next []ingressRule, mark string) {
	var mine, routes []ingressRule
	for _, r := range current {
		if isMarked(r.ingressRule, mark) && r.Service != catchAllService {
			mine = append(mine, r.ingressRule)
		}
	}
	for _, r := range next {
		if r.Service != catchAllService {
			routes = append(routes, r)
		}
	}
	for _, r := range removedRules(mine, routes) {
		p.log.Info().Str("hostname", r.Hostname).Str("path", strings.TrimSuffix(r.Path, mark)).Msg("Removing Cloudflare route")
	}
}

func sortedKeys[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// editedWarning returns the warning about an edit that collided with a write.
func (p *provider) editedWarning() string {
	if p.editedAt.IsZero() || p.now().Sub(p.editedAt) >= editWarning {
		return ""
	}
	return "the adopted tunnel was edited by someone else while DockTail wrote it, and that edit may be lost; check its routes, and let only one program or person change them at a time"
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
