package main

import (
	"encoding/json"
	"errors"
	"log"
	"slices"
	"strings"
	"time"
)

const (
	sweepAge        = 8 * time.Hour
	sweepLimit      = 5000
	maxCatalogBytes = 16 << 20
)

// Sweeps can only reference the immutable pool catalog in the configured
// repository. The dispatch contains a progress string, never a list of IPs.
func (j request) valid(now time.Time) bool {
	if !commitPattern.MatchString(j.Commit) || !digestPattern.MatchString(j.Task.Hash) ||
		j.Task.Size <= 0 || j.Slot != now.Unix()/1800 {
		return false
	}
	if j.Sweep == "" {
		return j.Tick == 0 && j.Task.Path == "pool/render-task.json" && j.Task.Size <= 262144
	}
	minute := now.Unix() / 60
	return j.Task.Path == "pool/servers.json" && j.Task.Size <= maxCatalogBytes &&
		j.Tick/30 == j.Slot && j.Tick <= minute && minute-j.Tick < 5 &&
		len(j.Sweep) <= sweepLimit && strings.Trim(j.Sweep, "0123") == ""
}

type sweepEntry struct {
	node     target
	index    int
	priority int
}

type sweepCatalog struct {
	commit    string
	file      descriptor
	fetched   string
	entries   []sweepEntry
	positions map[string]int
	acked     map[string]bool
}

func readSweep(job request, body []byte) (*sweepCatalog, error) {
	var pool struct {
		Kind    string `json:"kind"`
		Version int    `json:"schema_version"`
		Fetched string `json:"source_fetched_at"`
		Count   int    `json:"server_count"`
		Servers []struct {
			ID       string     `json:"id"`
			IP       string     `json:"ip"`
			Protocol string     `json:"probe_reason"`
			Hash     string     `json:"openvpn_config_sha256"`
			Config   descriptor `json:"config"`
			Probe    struct {
				Status      string `json:"status"`
				LastSuccess string `json:"last_success_at"`
			} `json:"vpn_probe"`
		} `json:"servers"`
	}
	if !job.Task.matches(body) || json.Unmarshal(body, &pool) != nil ||
		pool.Kind != "vpngate-pool" || pool.Version != 1 || pool.Count != len(pool.Servers) ||
		pool.Count < 1 || pool.Count > sweepLimit || len(job.Sweep) != pool.Count {
		return nil, errors.New("invalid sweep catalog")
	}
	c := &sweepCatalog{commit: job.Commit, file: job.Task, fetched: pool.Fetched,
		positions: make(map[string]int), acked: make(map[string]bool)}
	for i, row := range pool.Servers {
		node := target{ID: row.ID, IP: row.IP, Protocol: row.Protocol, Hash: row.Hash, Config: row.Config}
		if _, duplicate := c.positions[node.ID]; duplicate || !node.valid() || !publicIPv4(node.IP) {
			return nil, errors.New("invalid sweep target")
		}
		c.positions[node.ID] = i
		priority := 2
		if row.Probe.Status == "verified" {
			priority = 0
		} else if row.Probe.LastSuccess != "" {
			priority = 1
		}
		c.entries = append(c.entries, sweepEntry{node, i, priority})
	}
	slices.SortStableFunc(c.entries, func(a, b sweepEntry) int { return a.priority - b.priority })
	return c, nil
}

// Positions always refer to the original catalog order. A failed upload
// cannot advance progress. Local acknowledgements bridge KV propagation.
func (c *sweepCatalog) plan(job request, limit int) (task, error) {
	if c.commit != job.Commit || c.file != job.Task || len(job.Sweep) != len(c.entries) {
		return task{}, errors.New("sweep reference changed")
	}
	work := task{Version: 1, Slot: job.Slot, Fetched: c.fetched}
	// 0 = untouched, 1 = attempted, 2 = transient interruption, 3 = unsupported.
	for _, state := range []byte{'0', '2'} {
		for _, entry := range c.entries {
			if job.Sweep[entry.index] != state || c.acked[entry.node.ID] {
				continue
			}
			work.Targets = append(work.Targets, entry.node)
			if len(work.Targets) == limit {
				return work, nil
			}
		}
	}
	return work, nil
}

func (s *service) sweepTask(job request, body []byte) (task, error) {
	if body != nil {
		catalog, err := readSweep(job, body)
		if err != nil {
			return task{}, err
		}
		s.catalog = catalog
	}
	work, err := s.catalog.plan(job, s.maxNodes)
	if err == nil {
		log.Printf("slot=%d sweep=%s tick=%d selected=%d attempted_before=%d total=%d",
			job.Slot, job.Commit, job.Tick, len(work.Targets), strings.Count(job.Sweep, "1"), len(job.Sweep))
	}
	return work, err
}
