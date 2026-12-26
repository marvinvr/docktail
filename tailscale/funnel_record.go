package tailscale

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/rs/zerolog/log"

	apptypes "github.com/marvinvr/docktail/types"
)

// A funnel in tailscaled's serve config does not say who created it. So that a
// restarted DockTail can tell its own funnels from ones made by hand, it stores
// a record next to each funnel it sets up: an extra AllowFunnel entry whose
// value is false.
//
// tailscaled and its CLI ignore false entries, so a record exposes nothing. It
// is kept in the same place as the funnel and therefore lives as long as the
// funnel does, also when the DockTail container is recreated, and
// "tailscale funnel reset" clears both.
//
// The name covers port, path, protocol and backend. If the endpoint was changed
// by hand since, the record no longer matches and the funnel is not DockTail's.
const funnelRecordPrefix = "docktail-funnel-"

func isFunnelRecord(hostPort string) bool {
	return strings.HasPrefix(hostPort, funnelRecordPrefix)
}

// funnelRecordKeyPrefix is the part of a record name shared by all backends of
// one public endpoint (see funnelKey).
func funnelRecordKeyPrefix(key string) string {
	return funnelRecordPrefix + shortHash(key) + "-"
}

// funnelRecord names the record of a funnel. It has the "host:port" form of
// every AllowFunnel key; port 0 can never be a real endpoint.
func funnelRecord(key, protocol, destination string) string {
	// tailscaled stores TCP backends without the scheme they were set up with.
	destination = strings.TrimPrefix(destination, "tcp://")
	return funnelRecordKeyPrefix(key) + shortHash(protocol+"|"+destination) + ":0"
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:12])
}

// syncFunnelRecords marks every funnel that has a record as managed, so the
// ones without a container are removed like any other stale funnel. It also
// records all desired funnels. That happens before they are set up: a crash in
// between leaves a record without a funnel, never a public funnel without a
// record.
func (c *Client) syncFunnelRecords(ctx context.Context, desired map[string]*apptypes.ContainerService) error {
	wanted := make(map[string]struct{}, len(desired))
	for key, svc := range desired {
		wanted[funnelRecord(key, normalizeDesiredFunnelProtocol(svc.FunnelProtocol), desiredFunnelDestination(svc))] = struct{}{}
	}

	var owned []string
	var parseErr error
	err := c.updateServeConfig(ctx, func(cfg map[string]any) bool {
		var live map[string]CurrentFunnel
		live, parseErr = funnelsInConfig(cfg)
		if parseErr != nil {
			return false
		}
		var changed bool
		owned, changed = updateFunnelRecords(cfg, live, wanted)
		return changed
	})

	// Ownership was read from the config, so it holds even if the write failed.
	for _, key := range owned {
		if _, known := c.managedFunnels[key]; !known {
			log.Info().Str("public_endpoint", key).Msg("Recognized a funnel set up by an earlier DockTail run")
			c.managedFunnels[key] = struct{}{}
		}
	}
	if err != nil {
		return err
	}
	return parseErr
}

// funnelsInConfig returns the public endpoints of a raw serve config.
func funnelsInConfig(cfg map[string]any) (map[string]CurrentFunnel, error) {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("encode serve config: %w", err)
	}
	var status FunnelStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		return nil, fmt.Errorf("parse funnels in serve config: %w", err)
	}
	return parseFunnelStatus(status), nil
}

// updateFunnelRecords returns the keys of all live funnels that have a record.
// It adds the wanted records and drops those that match neither a live nor a
// wanted funnel. The record of a live funnel stays even if the funnel is about
// to get a new backend, until that change has happened.
func updateFunnelRecords(cfg map[string]any, live map[string]CurrentFunnel, wanted map[string]struct{}) (owned []string, changed bool) {
	allowFunnel, _ := cfg["AllowFunnel"].(map[string]any)

	liveRecords := make(map[string]struct{}, len(live))
	for key, funnel := range live {
		record := funnelRecord(key, funnel.Protocol, funnel.Destination)
		liveRecords[record] = struct{}{}
		if _, ok := allowFunnel[record]; ok {
			owned = append(owned, key)
		}
	}

	for hostPort := range allowFunnel {
		if !isFunnelRecord(hostPort) {
			continue
		}
		_, isLive := liveRecords[hostPort]
		_, isWanted := wanted[hostPort]
		if !isLive && !isWanted {
			delete(allowFunnel, hostPort)
			changed = true
		}
	}

	for record := range wanted {
		if _, ok := allowFunnel[record]; !ok {
			allowFunnel = childMap(cfg, "AllowFunnel")
			allowFunnel[record] = false
			changed = true
		}
	}
	return owned, changed
}

// removeFunnelRecords drops all records of one public endpoint.
func removeFunnelRecords(cfg map[string]any, key string) bool {
	allowFunnel, _ := cfg["AllowFunnel"].(map[string]any)
	prefix := funnelRecordKeyPrefix(key)
	changed := false
	for hostPort := range allowFunnel {
		if strings.HasPrefix(hostPort, prefix) {
			delete(allowFunnel, hostPort)
			changed = true
		}
	}
	return changed
}
