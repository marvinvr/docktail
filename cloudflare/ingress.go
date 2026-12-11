package cloudflare

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"sort"
	"strings"
)

// catchAllService answers every request no rule matched.
const catchAllService = "http_status:404"

// ingressRule is one rule of a remotely managed tunnel's ingress list, in
// the API's shape. OriginRequest stays a map so fields DockTail does not set
// survive a read and are seen by the diff.
type ingressRule struct {
	Hostname      string         `json:"hostname,omitempty"`
	Path          string         `json:"path,omitempty"`
	Service       string         `json:"service"`
	OriginRequest map[string]any `json:"originRequest,omitempty"`
}

type tunnelConfig struct {
	Ingress []ingressRule `json:"ingress"`
}

type configurationResult struct {
	Config *tunnelConfig `json:"config"`
}

// pathRule turns a literal path prefix into the regular expression the
// connector matches (unanchored) against the request path: the prefix itself
// or anything below it, never a longer sibling.
func pathRule(prefix string) string {
	if prefix == "" {
		return ""
	}
	return "^" + regexp.QuoteMeta(prefix) + "(/|$)"
}

// desiredRules builds the ingress list for routes: path rules first, longest
// path first (ties by hostname, then path), then hostname-only rules by
// hostname, then the catch-all. routes must be free of duplicates.
func desiredRules(routes []Route) []ingressRule {
	sorted := append([]Route(nil), routes...)
	sort.SliceStable(sorted, func(i, j int) bool {
		a, b := sorted[i], sorted[j]
		if (a.Path != "") != (b.Path != "") {
			return a.Path != ""
		}
		if len(a.Path) != len(b.Path) {
			return len(a.Path) > len(b.Path)
		}
		if a.Hostname != b.Hostname {
			return a.Hostname < b.Hostname
		}
		return a.Path < b.Path
	})
	rules := make([]ingressRule, 0, len(sorted)+1)
	for _, r := range sorted {
		rule := ingressRule{Hostname: r.Hostname, Path: pathRule(r.Path), Service: r.Service}
		if r.NoTLSVerify {
			rule.OriginRequest = map[string]any{"noTLSVerify": true}
		}
		rules = append(rules, rule)
	}
	return append(rules, ingressRule{Service: catchAllService})
}

// ruleKey identifies a rule by what it matches.
func ruleKey(r ingressRule) string { return r.Hostname + "\x00" + r.Path }

// sameRules reports whether the current ingress list already is the desired
// one: same rules, same order, same services and the same origin settings.
// Empty originRequest objects (the API may return {} for "none") count as
// absent.
func sameRules(current, desired []ingressRule) bool {
	if len(current) != len(desired) {
		return false
	}
	for i := range current {
		c, d := current[i], desired[i]
		if c.Hostname != d.Hostname || c.Path != d.Path || c.Service != d.Service {
			return false
		}
		if !sameOrigin(c.OriginRequest, d.OriginRequest) {
			return false
		}
	}
	return true
}

func sameOrigin(a, b map[string]any) bool {
	na, nb := normalizeOrigin(a), normalizeOrigin(b)
	if len(na) != len(nb) {
		return false
	}
	for k, v := range na {
		w, ok := nb[k]
		if !ok {
			return false
		}
		x, _ := json.Marshal(v)
		y, _ := json.Marshal(w)
		if string(x) != string(y) {
			return false
		}
	}
	return true
}

// normalizeOrigin drops settings that equal their default (false, zero, "",
// null, empty object), which the API may echo back for fields never set.
func normalizeOrigin(m map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		switch x := v.(type) {
		case nil:
			continue
		case bool:
			if !x {
				continue
			}
		case float64:
			if x == 0 {
				continue
			}
		case string:
			if x == "" {
				continue
			}
		case map[string]any:
			if len(normalizeOrigin(x)) == 0 {
				continue
			}
		case []any:
			if len(x) == 0 {
				continue
			}
		}
		out[k] = v
	}
	return out
}

// removedRules returns the current rules (catch-alls excluded) that the
// desired list no longer has.
func removedRules(current, desired []ingressRule) []ingressRule {
	keep := map[string]bool{}
	for _, d := range desired {
		keep[ruleKey(d)] = true
	}
	var out []ingressRule
	for _, c := range current {
		if c.Hostname == "" && c.Path == "" {
			continue
		}
		if !keep[ruleKey(c)] {
			out = append(out, c)
		}
	}
	return out
}

// ruleHostnames returns the hostnames that have at least one rule.
func ruleHostnames(rules []ingressRule) map[string]bool {
	out := map[string]bool{}
	for _, r := range rules {
		if r.Hostname != "" {
			out[strings.ToLower(r.Hostname)] = true
		}
	}
	return out
}

func configPath(account, id string) string { return tunnelIDPath(account, id) + "/configurations" }

func getIngress(ctx context.Context, c *client, account, id string) ([]ingressRule, error) {
	var res configurationResult
	if _, err := c.do(ctx, http.MethodGet, configPath(account, id), nil, nil, &res); err != nil {
		return nil, err
	}
	if res.Config == nil {
		return nil, nil
	}
	return res.Config.Ingress, nil
}

func putIngress(ctx context.Context, c *client, account, id string, rules []ingressRule) error {
	body := map[string]any{"config": tunnelConfig{Ingress: rules}}
	_, err := c.do(ctx, http.MethodPut, configPath(account, id), nil, body, nil)
	return err
}
