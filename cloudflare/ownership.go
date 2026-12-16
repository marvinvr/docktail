package cloudflare

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// Whose rule is it, in an adopted tunnel? An ingress rule carries no mark, so
// the hostname's DNS record does. Its comment says the record is DockTail's;
// that alone proves nothing about a rule, as the record may point at another
// tunnel, or may have been created just before someone else added the rule.
// So a hostname's rules are DockTail's only when its record points at this
// tunnel and
//   - carries the plain comment, set once the rules were read back, or
//   - carries a pending comment whose hash names exactly these rules: DockTail
//     wrote them and was interrupted before it could confirm them.
// Anything else is foreign and left alone.

// ruleOwners is the evidence for one adopted tunnel, by hostname.
type ruleOwners struct {
	established map[string]bool
	pending     map[string]string // hash of the rules DockTail set out to write
	// releasing: the record is deleted already, the fallback rule may be left.
	releasing map[string]bool
}

// hosts returns the hostnames whose rules in the list are DockTail's.
func (o ruleOwners) hosts(rules []rawRule) map[string]bool {
	byHost := map[string][]ingressRule{}
	for _, r := range rules {
		h := ruleHost(r.ingressRule)
		byHost[h] = append(byHost[h], r.ingressRule)
	}
	out := map[string]bool{}
	for h, rs := range byHost {
		hash := rulesHash(rs)
		if o.established[h] || o.pending[h] == hash || (o.releasing[h] && hash == fallbackHash) {
			out[h] = true
		}
	}
	return out
}

// rulesHash identifies one hostname's rules: their order, paths, services and
// origin settings.
func rulesHash(rules []ingressRule) string {
	type rule struct {
		Path, Service string
		Origin        map[string]any
	}
	list := make([]rule, 0, len(rules))
	for _, r := range rules {
		list = append(list, rule{r.Path, r.Service, normalizeOrigin(r.OriginRequest)})
	}
	b, _ := json.Marshal(list) // plain JSON values: cannot fail
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

var fallbackHash = rulesHash([]ingressRule{{Service: catchAllService}})

// adoptedRules builds DockTail's rules for an adopted tunnel, without a
// catch-all. The tunnel's catch-all or a wildcard rule may lead to a real
// backend, so every hostname, those of routes and those in hosts, ends in a
// rule of its own for all paths: a 404 when no route serves them.
func adoptedRules(routes []Route, hosts map[string]bool) []ingressRule {
	needs := map[string]bool{}
	for h := range hosts {
		needs[h] = true
	}
	for _, r := range routes {
		needs[r.Hostname] = true
	}
	for _, r := range routes {
		if r.Path == "" {
			delete(needs, r.Hostname)
		}
	}
	all := append([]Route(nil), routes...)
	for h := range needs {
		all = append(all, Route{Hostname: h, Service: catchAllService})
	}
	rules := desiredRules(all)
	return rules[:len(rules)-1]
}
