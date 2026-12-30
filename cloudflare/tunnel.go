package cloudflare

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const tunnelNamePrefix = "docktail-"

type zone struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Account struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"account"`
}

type tunnel struct {
	ID          string       `json:"id"`
	Name        string       `json:"name"`
	DeletedAt   *time.Time   `json:"deleted_at"`
	Connections []connection `json:"connections"`
	// Where the routes are managed: "cloudflare" (API, dashboard) or "local"
	// (a config.yml). RemoteConfig is the older form of the same.
	ConfigSrc    string `json:"config_src"`
	RemoteConfig *bool  `json:"remote_config"`
}

// locallyManaged reports a tunnel that ignores routes set through the API.
func (t tunnel) locallyManaged() bool {
	if t.ConfigSrc != "" {
		return t.ConfigSrc == "local"
	}
	return t.RemoteConfig != nil && !*t.RemoteConfig
}

type connection struct {
	ID                 string `json:"id"`
	ClientID           string `json:"client_id"`
	ColoName           string `json:"colo_name"`
	OriginIP           string `json:"origin_ip"` // public address of the connector
	IsPendingReconnect bool   `json:"is_pending_reconnect"`
}

// tunnelName is the name DockTail gives the host's tunnel. The hostname part
// is only for people reading the dashboard; the key after the last hyphen is
// what identifies the tunnel.
func tunnelName(hostname, key string) string {
	h := sanitizeHostname(hostname)
	if h == "" {
		return tunnelNamePrefix + key
	}
	return tunnelNamePrefix + h + "-" + key
}

// sanitizeHostname lowercases the host name and keeps it to characters that
// read well in a tunnel name.
func sanitizeHostname(hostname string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(hostname)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '-':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	h := strings.Trim(b.String(), "-.")
	if len(h) > 63 {
		h = strings.Trim(h[:63], "-.")
	}
	return h
}

// matchesKey reports whether a tunnel name belongs to the host key: it
// starts with "docktail-" and the part after the last hyphen is the key.
func matchesKey(name, key string) bool {
	if !strings.HasPrefix(name, tunnelNamePrefix) {
		return false
	}
	i := strings.LastIndex(name, "-")
	return name[i+1:] == key
}

func listZones(ctx context.Context, c *client) ([]zone, error) {
	return list[zone](ctx, c, "/zones", nil, 50)
}

// resolveAccount picks the account and its zones from the zone list.
// configured is CLOUDFLARE_ACCOUNT_ID ("" = derive).
func resolveAccount(zones []zone, configured string) (string, []zone, error) {
	if configured != "" {
		var own []zone
		for _, z := range zones {
			if z.Account.ID == configured {
				own = append(own, z)
			}
		}
		if len(own) == 0 {
			return "", nil, publicErrorf("the API token sees no zone of account %s (CLOUDFLARE_ACCOUNT_ID); give it Zone Read on the zones DockTail may publish under", configured)
		}
		return configured, own, nil
	}
	accounts := map[string]bool{}
	for _, z := range zones {
		accounts[z.Account.ID] = true
	}
	switch len(accounts) {
	case 0:
		return "", nil, publicErrorf("the API token sees no zone; give it Zone Read on the zones DockTail may publish under")
	case 1:
		for id := range accounts {
			return id, zones, nil
		}
	}
	ids := make([]string, 0, len(accounts))
	for id := range accounts {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return "", nil, publicErrorf("the API token sees zones of several accounts (%s); set CLOUDFLARE_ACCOUNT_ID to the one DockTail should use", strings.Join(ids, ", "))
}

func tunnelPath(account string) string {
	return "/accounts/" + url.PathEscape(account) + "/cfd_tunnel"
}

func tunnelIDPath(account, id string) string {
	return tunnelPath(account) + "/" + url.PathEscape(id)
}

// findTunnels lists the account's live tunnels that carry the host key.
func findTunnels(ctx context.Context, c *client, account, key string) ([]tunnel, error) {
	all, err := liveTunnels(ctx, c, account)
	if err != nil {
		return nil, err
	}
	var out []tunnel
	for _, t := range all {
		if matchesKey(t.Name, key) {
			out = append(out, t)
		}
	}
	return out, nil
}

// liveTunnels lists the account's tunnels that are not deleted.
func liveTunnels(ctx context.Context, c *client, account string) ([]tunnel, error) {
	all, err := list[tunnel](ctx, c, tunnelPath(account), url.Values{"is_deleted": {"false"}}, 100)
	if err != nil {
		return nil, err
	}
	var out []tunnel
	for _, t := range all {
		// The filter is also applied here, in case the API ignores it.
		if t.DeletedAt == nil {
			out = append(out, t)
		}
	}
	return out, nil
}

func createTunnel(ctx context.Context, c *client, account, name string) (tunnel, error) {
	var t tunnel
	body := map[string]string{"name": name, "config_src": "cloudflare"}
	_, err := c.do(ctx, http.MethodPost, tunnelPath(account), nil, body, &t)
	if err == nil && t.ID == "" {
		err = fmt.Errorf("cloudflare API POST %s: the answer has no tunnel ID", tunnelPath(account))
	}
	return t, err
}

func renameTunnel(ctx context.Context, c *client, account, id, name string) error {
	_, err := c.do(ctx, http.MethodPatch, tunnelIDPath(account, id), nil, map[string]string{"name": name}, nil)
	return err
}

func getTunnel(ctx context.Context, c *client, account, id string) (tunnel, error) {
	var t tunnel
	_, err := c.do(ctx, http.MethodGet, tunnelIDPath(account, id), nil, nil, &t)
	if err == nil && t.ID == "" {
		err = fmt.Errorf("cloudflare API GET %s: the answer has no tunnel ID", tunnelIDPath(account, id))
	}
	return t, err
}

func getTunnelToken(ctx context.Context, c *client, account, id string) (string, error) {
	var tok string
	if _, err := c.do(ctx, http.MethodGet, tunnelIDPath(account, id)+"/token", nil, nil, &tok); err != nil {
		return "", err
	}
	if tok == "" {
		return "", fmt.Errorf("cloudflare API GET %s/token: empty token", tunnelIDPath(account, id))
	}
	return tok, nil
}

// clientIDs returns the distinct connector IDs among the connections.
func clientIDs(conns []connection) []string {
	seen := map[string]bool{}
	var out []string
	for _, c := range conns {
		if c.ClientID == "" || seen[c.ClientID] {
			continue
		}
		seen[c.ClientID] = true
		out = append(out, c.ClientID)
	}
	sort.Strings(out)
	return out
}
