package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func sampleSweep(t *testing.T, count int) (request, []byte) {
	t.Helper()
	rows := make([]map[string]any, count)
	for i := range rows {
		hash := fmt.Sprintf("%064x", i+1)
		row := map[string]any{"id": "v1:" + hash, "ip": "8.8.8.8", "openvpn_config_sha256": hash,
			"probe_reason": "tcp", "config": descriptor{"pool/configs/" + hash + ".json", hash, 123}}
		if i%3 == 1 {
			row["vpn_probe"] = map[string]string{"last_success_at": "2026-12-01T00:00:00.000Z"}
		}
		if i%3 == 2 {
			row["vpn_probe"] = map[string]string{"status": "verified"}
		}
		rows[i] = row
	}
	now := time.Now()
	body, err := json.Marshal(map[string]any{"kind": "vpngate-pool", "schema_version": 1, "server_count": count,
		"source_fetched_at": stamp(now), "servers": rows})
	if err != nil {
		t.Fatal(err)
	}
	return request{Commit: strings.Repeat("c", 40), Slot: now.Unix() / 1800, Tick: now.Unix() / 60,
		Sweep: strings.Repeat("0", count), Task: descriptor{"pool/servers.json", fmt.Sprintf("%x", sha256.Sum256(body)), len(body)}}, body
}

func TestFullSweepPagesAndColdResume(t *testing.T) {
	job, body := sampleSweep(t, 5000)
	if !job.valid(time.Unix(job.Tick*60, 0)) {
		t.Fatal("rejected valid sweep")
	}
	s := service{maxNodes: 250}
	progress := []byte(job.Sweep)
	for page := 0; page < 20; page++ {
		if page == 10 {
			s.catalog = nil
		}
		var input []byte
		if s.catalog == nil {
			input = body
		}
		work, err := s.sweepTask(job, input)
		if err != nil || len(work.Targets) != 250 {
			t.Fatalf("page %d: %d rows, %v", page, len(work.Targets), err)
		}
		for _, node := range work.Targets {
			i := s.catalog.positions[node.ID]
			if progress[i] != '0' || (page == 0 && i%3 != 2) {
				t.Fatalf("duplicate or wrong priority: %d", i)
			}
			progress[i] = '1'
		}
		job.Sweep = string(progress)
	}
	work, err := s.sweepTask(job, nil)
	if err != nil || len(work.Targets) != 0 || strings.Count(job.Sweep, "1") != 5000 {
		t.Fatal("sweep did not finish")
	}
}

func TestSweepRequiresBoundedImmutableCatalog(t *testing.T) {
	job, body := sampleSweep(t, 4)
	now := time.Unix(job.Tick*60, 0)
	for _, change := range []func(*request){
		func(j *request) { j.Sweep = "0004" },
		func(j *request) { j.Sweep = strings.Repeat("0", 5001) },
		func(j *request) { j.Task.Size = maxCatalogBytes + 1 },
		func(j *request) { j.Task.Path = "pool/other.json" },
		func(j *request) { j.Tick -= 5 },
		func(j *request) { j.Tick++ },
		func(j *request) { j.Sweep = "" },
	} {
		bad := job
		change(&bad)
		if bad.valid(now) {
			t.Fatal("accepted malformed sweep")
		}
	}
	if _, err := readSweep(job, append(body, ' ')); err == nil {
		t.Fatal("ignored hash mismatch")
	}
	job.Sweep = "0"
	if _, err := readSweep(job, body); err == nil {
		t.Fatal("ignored position count mismatch")
	}
}

func TestSweepProgressOnlyAdvancesOnAcknowledgedAttempts(t *testing.T) {
	job, body := sampleSweep(t, 5)
	job.Sweep = "10230"
	s := service{maxNodes: 250}
	work, err := s.sweepTask(job, body)
	if err != nil || len(work.Targets) != 3 {
		t.Fatal(err)
	}
	indices := []int{}
	rows := []result{}
	for _, n := range work.Targets {
		indices = append(indices, s.catalog.positions[n.ID])
		rows = append(rows, result{ID: n.ID, Status: "failed", Stage: "openvpn", Attempted: true})
	}
	if !slices.Equal(indices, []int{1, 4, 2}) {
		t.Fatalf("untouched rows must come first: %v", indices)
	}
	rows[1].Status, rows[1].Stage, rows[1].Attempted = "unknown", "warp", false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var fragment struct {
			Sweep struct {
				Commit  string
				Indices []int
			} `json:"render_sweep"`
		}
		if json.NewDecoder(r.Body).Decode(&fragment) != nil || fragment.Sweep.Commit != job.Commit ||
			!slices.Equal(fragment.Sweep.Indices, indices) || r.Header.Get("X-Render-Complete") != "" {
			t.Error("invalid fragment metadata")
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()
	s.client, s.resultURL = server.Client(), server.URL
	if !s.send(t.Context(), time.Now(), job, rows, true) {
		t.Fatal("upload failed")
	}
	work, err = s.sweepTask(job, nil)
	if err != nil || len(work.Targets) != 1 || work.Targets[0].ID != rows[1].ID {
		t.Fatal("acknowledgement replay")
	}
	if s.reserve(job) == nil {
		t.Fatal("cannot start sweep")
	}
	s.busy = false
	s.current.finished = true
	if s.reserve(job) != nil {
		t.Fatal("same tick replayed")
	}
	job.Tick++
	if s.reserve(job) == nil {
		t.Fatal("next tick blocked")
	}
}
