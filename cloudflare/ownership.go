package cloudflare

import "strings"

// Whose rule is it, in an adopted tunnel? The rule says so itself: the path
// expression of every rule DockTail writes there ends in ruleMark. Mark and rule
// are one string in one write, so there is no moment, crash or failed request in
// which a rule's owner is unknown, and nothing has to be remembered. A rule
// without the mark is foreign: never changed, never removed.
//
// The records' comment says who owns a DNS record, and nothing about rules.

// ruleMark is an optional group no request path has to contain, so it changes
// nothing about what the expression matches, in any regular expression dialect.
func ruleMark(key string) string { return "(docktail-" + key + ")?" }

func isMarked(r ingressRule, mark string) bool {
	return r.Hostname != "" && strings.HasSuffix(r.Path, mark)
}

// ruleOwners returns the hostnames with a rule of DockTail's, and those with a
// foreign one. A hostname can be in both.
func ruleOwners(rules []rawRule, mark string) (marked, foreign map[string]bool) {
	marked, foreign = map[string]bool{}, map[string]bool{}
	for _, r := range rules {
		if h := ruleHost(r.ingressRule); isMarked(r.ingressRule, mark) {
			marked[h] = true
		} else if h != "" {
			foreign[h] = true
		}
	}
	return marked, foreign
}

// adoptedRules builds DockTail's marked rules for an adopted tunnel, without a
// catch-all. The tunnel's catch-all or a wildcard rule may lead to a real
// backend, so every hostname, those of routes and those in fallback, ends in a
// rule of its own for all paths: a 404 when no route serves them.
func adoptedRules(routes []Route, fallback map[string]bool, mark string) []ingressRule {
	needs := map[string]bool{}
	for h, want := range fallback {
		if want {
			needs[h] = true
		}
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
	rules = rules[:len(rules)-1]
	for i := range rules {
		rules[i].Path += mark
	}
	return rules
}
