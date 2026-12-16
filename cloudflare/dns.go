package cloudflare

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

const commentPrefix = "managed by docktail ("

// commentKeyRe extracts the host key from a DockTail record comment, and the
// rules hash from a pending one.
var commentKeyRe = regexp.MustCompile(`(?i)^managed by docktail \(([^)]*)\)(?: pending ([0-9a-f]+))?$`)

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

// pendingComment marks a record that points at an adopted tunnel whose rules
// for the hostname are not confirmed yet. hash (rulesHash) names the rules
// DockTail is about to write, so after an interruption they can be told from
// rules someone else added. Cloudflare allows 100 characters; this is at most 79.
func pendingComment(key, hash string) string { return recordComment(key) + " pending " + hash }

// pendingHash returns the rules hash of a pending comment, or "".
func pendingHash(comment string) string {
	m := commentKeyRe.FindStringSubmatch(strings.TrimSpace(comment))
	if m == nil {
		return ""
	}
	return strings.ToLower(m[2])
}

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

// ownedRecords lists the zone's records carrying the host key's comment,
// pending ones included. The filter is re-applied here (case-insensitively, as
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

// collidingRecords lists the records at hostname that a proxied CNAME there
// would collide with.
func collidingRecords(ctx context.Context, c *client, zoneID, hostname string) ([]dnsRecord, error) {
	all, err := recordsByName(ctx, c, zoneID, hostname)
	if err != nil {
		return nil, err
	}
	var out []dnsRecord
	for _, r := range all {
		if collidesWithCNAME(r.Type) {
			out = append(out, r)
		}
	}
	return out, nil
}

// createCNAME returns the new record's ID.
func createCNAME(ctx context.Context, c *client, zoneID, hostname, target, comment string) (string, error) {
	rec := dnsRecord{Type: "CNAME", Name: hostname, Content: target, Proxied: true, TTL: 1, Comment: comment}
	var created dnsRecord
	_, err := c.do(ctx, http.MethodPost, recordsPath(zoneID), nil, rec, &created)
	if err == nil && created.ID == "" {
		err = fmt.Errorf("cloudflare API POST %s: the answer has no record ID", recordsPath(zoneID))
	}
	return created.ID, err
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

// isCurrent reports whether an owned record already is the proxied CNAME to
// target with the comment.
func isCurrent(r dnsRecord, target, comment string) bool {
	return pointsTo(r, target) && r.Proxied && strings.EqualFold(strings.TrimSpace(r.Comment), comment)
}
