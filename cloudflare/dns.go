package cloudflare

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

const commentPrefix = "managed by docktail ("

// commentKeyRe extracts the host key from a DockTail record comment.
var commentKeyRe = regexp.MustCompile(`(?i)^managed by docktail \(([^)]*)\)$`)

type dnsRecord struct {
	ID      string `json:"id,omitempty"`
	ZoneID  string `json:"zone_id,omitempty"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	Proxied bool   `json:"proxied"`
	TTL     int    `json:"ttl,omitempty"`
	Comment string `json:"comment,omitempty"`
}

// recordComment is the comment every record DockTail creates carries.
func recordComment(key string) string { return commentPrefix + key + ")" }

// commentKey returns the host key a DockTail comment names, or "" when the
// comment is not DockTail's.
func commentKey(comment string) string {
	m := commentKeyRe.FindStringSubmatch(strings.TrimSpace(comment))
	if m == nil {
		return ""
	}
	return m[1]
}

func cnameTarget(tunnelID string) string { return tunnelID + ".cfargotunnel.com" }

// zoneFor picks the zone with the longest name that hostname equals or ends
// in on a label boundary.
func zoneFor(hostname string, zones []zone) (zone, bool) {
	var best zone
	found := false
	h := strings.ToLower(hostname)
	for _, z := range zones {
		n := strings.ToLower(strings.TrimSuffix(z.Name, "."))
		if n == "" {
			continue
		}
		if h == n || strings.HasSuffix(h, "."+n) {
			if !found || len(n) > len(best.Name) {
				best, found = z, true
			}
		}
	}
	return best, found
}

func recordsPath(zoneID string) string {
	return "/zones/" + url.PathEscape(zoneID) + "/dns_records"
}

// ownedRecords lists the zone's records carrying the host key's comment. The filter is re-applied here (case-insensitively, as
// the API matches comments).
func ownedRecords(ctx context.Context, c *client, zoneID, key string) ([]dnsRecord, error) {
	all, err := list[dnsRecord](ctx, c, recordsPath(zoneID), url.Values{"comment.startswith": {recordComment(key)}}, 100)
	if err != nil {
		return nil, err
	}
	var out []dnsRecord
	for _, r := range all {
		if strings.EqualFold(commentKey(r.Comment), key) {
			if r.ZoneID == "" {
				r.ZoneID = zoneID
			}
			out = append(out, r)
		}
	}
	return out, nil
}

// recordsByName lists every record of any type at hostname.
func recordsByName(ctx context.Context, c *client, zoneID, hostname string) ([]dnsRecord, error) {
	all, err := list[dnsRecord](ctx, c, recordsPath(zoneID), url.Values{"name.exact": {hostname}}, 100)
	if err != nil {
		return nil, err
	}
	var out []dnsRecord
	for _, r := range all {
		if strings.EqualFold(strings.TrimSuffix(r.Name, "."), hostname) {
			if r.ZoneID == "" {
				r.ZoneID = zoneID
			}
			out = append(out, r)
		}
	}
	return out, nil
}

// collidesWithCNAME reports whether a record of type typ cannot share its
// name with DockTail's proxied CNAME. Cloudflare only rejects A, AAAA and
// CNAME there; MX, TXT, CAA, SRV and the like coexist with a proxied
// (flattened) CNAME, which is what apex domains with mail records rely on.
func collidesWithCNAME(typ string) bool {
	switch strings.ToUpper(typ) {
	case "A", "AAAA", "CNAME":
		return true
	}
	return false
}

// lookup lists every record at hostname in its zone. delegated reports that
// the zone hands the name to another one through NS records: the token sees the
// parent but not the child zone, and what the parent holds at the name means
// nothing.
func lookup(ctx context.Context, c *client, z zone, hostname string) (recs []dnsRecord, delegated bool, err error) {
	apex := strings.ToLower(strings.TrimSuffix(z.Name, "."))
	for name := hostname; name != apex; {
		at, err := recordsByName(ctx, c, z.ID, name)
		if err != nil {
			return nil, false, err
		}
		for _, r := range at {
			if strings.EqualFold(r.Type, "NS") {
				return nil, true, nil
			}
		}
		if name == hostname {
			recs = at
		}
		_, parent, ok := strings.Cut(name, ".")
		if !ok {
			break
		}
		name = parent
	}
	if hostname == apex {
		recs, err = recordsByName(ctx, c, z.ID, hostname)
	}
	return recs, false, err
}

func createCNAME(ctx context.Context, c *client, zoneID, hostname, target, comment string) error {
	rec := dnsRecord{Type: "CNAME", Name: hostname, Content: target, Proxied: true, TTL: 1, Comment: comment}
	_, err := c.do(ctx, http.MethodPost, recordsPath(zoneID), nil, rec, nil)
	return err
}

func repointCNAME(ctx context.Context, c *client, zoneID, id, hostname, target, comment string) error {
	rec := dnsRecord{Type: "CNAME", Name: hostname, Content: target, Proxied: true, TTL: 1, Comment: comment}
	_, err := c.do(ctx, http.MethodPatch, recordsPath(zoneID)+"/"+url.PathEscape(id), nil, rec, nil)
	return err
}

func deleteRecord(ctx context.Context, c *client, zoneID, id string) error {
	_, err := c.do(ctx, http.MethodDelete, recordsPath(zoneID)+"/"+url.PathEscape(id), nil, nil, nil)
	return err
}

// pointsTo reports whether a record is a CNAME to target, proxied or not.
func pointsTo(r dnsRecord, target string) bool {
	return strings.EqualFold(r.Type, "CNAME") && strings.EqualFold(strings.TrimSuffix(r.Content, "."), target)
}

// mayLeadTo reports whether a record can lead to target, directly or through
// other names (*.example.com to example.com to the tunnel is common): every
// CNAME, except one to another tunnel.
func mayLeadTo(r dnsRecord, target string) bool {
	if !strings.EqualFold(r.Type, "CNAME") {
		return false
	}
	other := strings.HasSuffix(strings.ToLower(strings.TrimSuffix(r.Content, ".")), cnameTarget(""))
	return pointsTo(r, target) || !other
}

// wildcardNames lists the wildcards that can cover hostname in its zone, which
// at Cloudflare reach any depth.
func wildcardNames(hostname string, z zone) []string {
	apex := strings.ToLower(strings.TrimSuffix(z.Name, "."))
	var out []string
	for name := hostname; name != apex; {
		_, parent, ok := strings.Cut(name, ".")
		if !ok {
			break
		}
		out = append(out, "*."+parent)
		name = parent
	}
	return out
}

// isCurrent reports whether an owned record already is the proxied CNAME to
// target with the comment.
func isCurrent(r dnsRecord, target, comment string) bool {
	return pointsTo(r, target) && r.Proxied && strings.EqualFold(strings.TrimSpace(r.Comment), comment)
}
