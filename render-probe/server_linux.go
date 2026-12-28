package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/net/proxy"
)

const (
	timeLayout  = "2006-01-02T15:04:05.000Z"
	batchLimit  = 250
	chunkLimit  = 50
	batchBudget = 13 * time.Minute
	// Keep the outer WARP health check independent of the in-tunnel deadline.
	warpHealthBudget = 5 * time.Second
	// 1,488 half-hours in a 31-day month. Leave room for control checks,
	// in-flight sessions, callbacks, idle traffic, and workspace usage.
	defaultEgressBytes = 2_350_000
	maxEgressBytes     = 2_850_000
	probeDrainBytes    = 150_000
)

func stamp(t time.Time) string { return t.UTC().Format(timeLayout) }

type request struct {
	Commit string     `json:"commit"`
	Slot   int64      `json:"slot"`
	Task   descriptor `json:"task"`
	Sweep  string     `json:"sweep,omitempty"`
	Tick   int64      `json:"tick,omitempty"`
}

type task struct {
	Version  int      `json:"schema_version"`
	Slot     int64    `json:"slot"`
	Fetched  string   `json:"source_fetched_at"`
	Targets  []target `json:"targets"`
	Controls []target `json:"controls"`
}

type result struct {
	ID        string `json:"id"`
	Hash      string `json:"config_sha256"`
	Protocol  string `json:"protocol"`
	Status    string `json:"status"`
	Stage     string `json:"stage"`
	Attempted bool   `json:"attempted"`
	Checked   string `json:"checked_at"`
	ConnectMS *int   `json:"connect_ms"`
	HTTPSMS   *int   `json:"https_ms"`
}

type service struct {
	ctx                      context.Context
	repo, resultURL          string
	warpConfig               string
	triggerToken, writeToken string
	concurrency, maxNodes    int
	egressBytes              uint64
	client                   *http.Client
	mu                       sync.Mutex
	busy                     bool
	current                  *slotRun
	catalog                  *sweepCatalog
}

func newService(ctx context.Context) (*service, error) {
	repo := os.Getenv("REPOSITORY")
	if repo == "" {
		repo = "GeorgeXie2333/vpngate-list-mirror"
	}
	origin, err := url.Parse(os.Getenv("WORKER_RESULTS_ORIGIN"))
	if err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil ||
		origin.RawQuery != "" || origin.Fragment != "" || (origin.Path != "" && origin.Path != "/") ||
		(origin.Port() != "" && origin.Port() != "443") ||
		!regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`).MatchString(repo) {
		return nil, errors.New("invalid repository or results origin")
	}
	trigger, write := os.Getenv("RENDER_TRIGGER_TOKEN"), os.Getenv("RENDER_WRITE_TOKEN")
	if len(trigger) < 32 || len(write) < 32 || trigger == write {
		return nil, errors.New("configure separate trigger and write tokens")
	}
	origin.Path = "/v1/render/results"
	nodes, err := positiveSetting("MAX_TARGETS_PER_RUN", 10, batchLimit)
	if err != nil {
		return nil, err
	}
	concurrency, err := positiveSetting("PROBE_CONCURRENCY", 8, 8)
	if err != nil {
		return nil, err
	}
	egressBytes, err := positiveSetting("PROBE_EGRESS_BYTES_PER_BATCH", defaultEgressBytes, maxEgressBytes)
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &service{
		ctx: ctx, repo: repo, resultURL: origin.String(), triggerToken: trigger, writeToken: write,
		concurrency: concurrency, maxNodes: nodes, egressBytes: uint64(egressBytes),
		client: &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}, nil
}

func positiveSetting(name string, fallback, maximum int) (int, error) {
	value := os.Getenv(name)
	if value == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 || n > maximum {
		return 0, fmt.Errorf("invalid %s", name)
	}
	return n, nil
}

func (s *service) start(w http.ResponseWriter, r *http.Request) {
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.triggerToken)) != 1 {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var job request
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024+sweepLimit))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&job) != nil || decoder.Decode(new(any)) != io.EOF ||
		!job.valid(time.Now()) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy && s.current.job.Slot != job.Slot {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if run := s.reserve(job); run != nil {
		log.Printf("slot=%d dispatch=started pass=%d", job.Slot, run.runs)
		go func() {
			defer func() {
				s.mu.Lock()
				s.busy = false
				s.mu.Unlock()
			}()
			s.run(run)
		}()
	} else {
		log.Printf("slot=%d dispatch=duplicate", job.Slot)
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *service) load(ctx context.Context, commit string, file descriptor) ([]byte, error) {
	address := "https://raw.githubusercontent.com/" + s.repo + "/" + commit + "/" + file.Path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(file.Size)+1))
	if err != nil || resp.StatusCode != http.StatusOK || !file.matches(body) {
		return nil, errors.New("snapshot file failed verification")
	}
	return body, nil
}

func (s *service) probe(ctx context.Context, commit string, node target) (row result) {
	row = result{ID: node.ID, Hash: node.Hash, Protocol: node.Protocol, Status: "unknown"}
	defer func() { row.Checked = stamp(time.Now()) }()
	body, err := s.load(ctx, commit, node.Config)
	if err != nil {
		row.Stage = "config_fetch"
		return row
	}
	decoded, err := decodeProfile(node, body)
	if err != nil {
		row.Stage = "config_fetch"
		return row
	}
	remotes, profile, err := supportedProfile(node, decoded)
	if err != nil {
		row.Stage = "config"
		return row
	}
	// Keep the per-node budget bounded even when a profile contains eight remotes.
	sessionContext, cancel := context.WithTimeout(ctx, openVPNBudget+httpsBudget+250*time.Millisecond)
	defer cancel()
	for _, remote := range remotes {
		outcome := runSession(sessionContext, node.Protocol, remote, profile, nil)
		row.Attempted = row.Attempted || outcome.attempted
		row.Status, row.Stage, row.ConnectMS, row.HTTPSMS = outcome.status, outcome.stage, outcome.connectMS, outcome.httpsMS
		if row.Status != "failed" {
			break
		}
	}
	return row
}

func warpHealthy(ctx context.Context, slot int64) bool {
	dialer, err := proxy.SOCKS5("tcp", socksAddress, nil, &net.Dialer{})
	if err != nil {
		return false
	}
	contextDialer, ok := dialer.(proxy.ContextDialer)
	if !ok {
		return false
	}
	return checkWarpPath(ctx, slot, func(ctx context.Context, address string) string {
		var connected atomic.Bool
		// Bind even detached net/http dials to this one-shot SOCKS check.
		transport := &http.Transport{DisableKeepAlives: true, DisableCompression: true,
			DialContext: func(_ context.Context, network, addr string) (net.Conn, error) {
				conn, err := contextDialer.DialContext(ctx, network, addr)
				if err == nil {
					connected.Store(true)
				}
				return conn, err
			}}
		defer transport.CloseIdleConnections()
		result := check204(ctx, address, transport)
		if !connected.Load() {
			return "socks_" + result
		}
		return result
	})
}

// This fallback checks only the outer WARP path. The inner VPN verifier
// keeps its single original HTTPS target and the same strict TLS policy.
const backupWarpCheckURL = "https://www.google.com/generate_204"

func checkWarpPath(ctx context.Context, slot int64, check func(context.Context, string) string) bool {
	ctx, cancel := context.WithTimeout(ctx, warpHealthBudget)
	defer cancel()
	if ctx.Err() != nil {
		return false
	}
	start := time.Now()
	first, stop := context.WithTimeout(ctx, warpHealthBudget/2)
	primary := check(first, checkURL)
	stop()
	if primary == "ok" {
		return ctx.Err() == nil
	}
	if ctx.Err() != nil {
		return false
	}
	backup := check(ctx, backupWarpCheckURL)
	if primary != "socks_transport" || backup != "socks_transport" || time.Since(start) >= time.Second {
		log.Printf("slot=%d warp_primary=%s warp_backup=%s elapsed_ms=%d", slot, primary, backup, time.Since(start).Milliseconds())
	}
	return backup == "ok" && ctx.Err() == nil
}

func (s *service) runSet(ctx context.Context, commit string, nodes []target, canStart func() bool) []result {
	results := make([]result, len(nodes))
	jobs := make(chan int, len(nodes))
	for i := range nodes {
		jobs <- i
	}
	close(jobs)
	var wg sync.WaitGroup
	for range min(s.concurrency, len(nodes)) {
		wg.Go(func() {
			for i := range jobs {
				if ctx.Err() != nil || (canStart != nil && !canStart()) {
					break
				}
				results[i] = s.probe(ctx, commit, nodes[i])
			}
		})
	}
	wg.Wait()
	return slices.DeleteFunc(results, func(row result) bool { return row.ID == "" })
}

// The WARP check is independent of the nodes being tested. A failed check
// makes negative observations inconclusive, even if OpenVPN timed out.
func checkFailures(rows []result, warpOK bool) int {
	count := 0
	for i := range rows {
		if rows[i].Status != "failed" {
			continue
		}
		if !warpOK {
			rows[i].Status, rows[i].Stage, rows[i].Attempted = "unknown", "warp", false
			continue
		}
		count++
	}
	return count
}

func (s *service) run(run *slotRun) {
	job := run.job
	start := time.Now()
	// A late wake-up must leave room for the next publication and slot.
	deadline := start.Add(batchBudget)
	if cutoff := time.Unix((job.Slot+1)*1800, 0).Add(-90 * time.Second); job.Sweep == "" && cutoff.Before(deadline) {
		deadline = cutoff
	}
	if deadline.Sub(start) <= 35*time.Second {
		log.Printf("slot=%d dispatch=too_late", job.Slot)
		return
	}
	if !run.metered {
		run.txStart, run.metered = sentBytes()
	}
	txStart := run.txStart
	if !run.metered {
		log.Printf("slot=%d egress_counter_unavailable", job.Slot)
		return
	}
	var egressStopped atomic.Bool
	canStart := func() bool {
		if egressStopped.Load() {
			return false
		}
		current, ok := sentBytes()
		if !ok || current < txStart || current-txStart >= s.egressBytes {
			egressStopped.Store(true)
			return false
		}
		return true
	}
	defer func() {
		s.client.CloseIdleConnections()
		if txEnd, ok := sentBytes(); ok && txEnd >= txStart {
			log.Printf("slot=%d container_tx_bytes=%d egress_budget_reached=%t", job.Slot, txEnd-txStart, egressStopped.Load())
		}
	}()
	ctx, cancel := context.WithDeadline(s.ctx, deadline)
	defer cancel()
	var body []byte
	var err error
	if job.Sweep == "" || s.catalog == nil || s.catalog.commit != job.Commit || s.catalog.file != job.Task {
		body, err = s.load(ctx, job.Commit, job.Task)
		if err != nil && waitContext(ctx, 2*time.Second) {
			body, err = s.load(ctx, job.Commit, job.Task)
		}
	}
	var work task
	maxAge := time.Hour
	if err == nil && job.Sweep != "" {
		maxAge = sweepAge
		work, err = s.sweepTask(job, body)
	} else if err == nil {
		s.catalog = nil
		err = json.Unmarshal(body, &work)
	}
	if err != nil || work.Version != 1 || work.Slot != job.Slot ||
		len(work.Targets) > batchLimit || len(work.Controls) > 4 {
		log.Printf("slot=%d invalid_task", job.Slot)
		return
	}
	fetched, err := time.Parse(timeLayout, work.Fetched)
	if err != nil || start.Sub(fetched) > maxAge || fetched.Sub(start) > 5*time.Minute {
		log.Printf("slot=%d stale_task", job.Slot)
		return
	}
	for _, group := range [][]target{work.Targets, work.Controls} {
		ids := make(map[string]bool)
		for _, node := range group {
			if !node.valid() || ids[node.ID] {
				log.Printf("slot=%d invalid_target", job.Slot)
				return
			}
			ids[node.ID] = true
		}
	}
	work.Targets = work.Targets[:min(s.maxNodes, len(work.Targets))]
	run.total = len(work.Targets)
	work.Targets = run.pending(work.Targets)
	if len(work.Targets) == 0 {
		run.finished = true
		log.Printf("slot=%d no_due_targets", job.Slot)
		return
	}
	if !canStart() {
		return
	}
	probeContext, stopProbes := context.WithCancel(ctx)
	var batchProcesses sync.WaitGroup
	warp := newWarpGuard(job.Slot, s.warpConfig)
	batchProcesses.Go(func() {
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-probeContext.Done():
				return
			case <-tick.C:
				current, ok := sentBytes()
				if !ok || current < txStart || current-txStart >= s.egressBytes+probeDrainBytes {
					egressStopped.Store(true)
					log.Printf("slot=%d cancel_inflight_probes reason=egress_budget", job.Slot)
					stopProbes()
					return
				}
			}
		}
	})
	defer func() {
		stopProbes()
		warp.stop()
		batchProcesses.Wait()
		log.Printf("slot=%d warp_stopped", job.Slot)
	}()
	// End probing early to leave time for the last immutable upload.
	workContext, finish := context.WithDeadline(probeContext, deadline.Add(-35*time.Second))
	defer finish()
	observed := run.execute(workContext, warp, work.Targets, canStart,
		func(chunk []target) []result { return s.runSet(workContext, job.Commit, chunk, canStart) },
		func(rows []result, complete bool) bool { return s.send(ctx, start, job, rows, complete) })
	stopProbes()
	failures := 0
	attempted, verified := map[string]int{}, map[string]int{}
	for _, row := range observed {
		if row.Attempted {
			attempted[row.Protocol]++
		}
		if row.Status == "failed" {
			failures++
		}
		if row.Status == "verified" {
			verified[row.Protocol]++
		}
	}
	log.Printf("slot=%d planned=%d attempted=%d verified=%d eligible_failures=%d elapsed_ms=%d tcp_attempted=%d udp_attempted=%d tcp_verified=%d udp_verified=%d pending=%d",
		job.Slot, len(work.Targets), attempted["tcp"]+attempted["udp"], verified["tcp"]+verified["udp"],
		failures, time.Since(start).Milliseconds(), attempted["tcp"], attempted["udp"], verified["tcp"], verified["udp"], run.total-len(run.done))
}

// Container interface statistics include WARP traffic and HTTPS control traffic.
// Render's workspace billing is the authoritative monthly total.
func sentBytes() (uint64, bool) {
	paths, err := filepath.Glob("/sys/class/net/*/statistics/tx_bytes")
	if err != nil {
		return 0, false
	}
	var total uint64
	var measured bool
	for _, path := range paths {
		if filepath.Base(filepath.Dir(filepath.Dir(path))) == "lo" {
			continue
		}
		body, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		value, err := strconv.ParseUint(strings.TrimSpace(string(body)), 10, 64)
		if err == nil {
			total += value
			measured = true
		}
	}
	return total, measured
}

func (s *service) send(ctx context.Context, start time.Time, job request, rows []result, complete bool) bool {
	end := time.Now()
	// Use the same immutable body on HTTP retry. UUIDv4 is shared with the KV reader.
	var bits [16]byte
	rand.Read(bits[:])
	bits[6], bits[8] = (bits[6]&15)|64, (bits[8]&63)|128
	id := fmt.Sprintf("%x-%x-%x-%x-%x", bits[:4], bits[4:6], bits[6:8], bits[8:10], bits[10:])
	payload := map[string]any{"schema_version": 3, "batch_id": id, "round": end.Unix() / 21600,
		"started_at": stamp(start), "finished_at": stamp(end), "results": rows}
	if job.Sweep != "" {
		indices := make([]int, len(rows))
		for i, row := range rows {
			position, ok := s.catalog.positions[row.ID]
			if !ok {
				return false
			}
			indices[i] = position
		}
		payload["render_sweep"] = map[string]any{"commit": job.Commit, "indices": indices}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return false
	}
	for attempt := 0; attempt < 2 && ctx.Err() == nil; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.resultURL, bytes.NewReader(body))
		if err != nil {
			return false
		}
		req.Header.Set("Authorization", "Bearer "+s.writeToken)
		req.Header.Set("Content-Type", "application/json")
		if complete && job.Sweep == "" {
			req.Header.Set("X-Render-Complete", fmt.Sprintf("%d/%s", job.Slot, job.Task.Hash))
		}
		resp, err := s.client.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
				if job.Sweep != "" {
					for _, row := range rows {
						if row.Attempted || row.Stage == "config" {
							s.catalog.acked[row.ID] = true
						}
					}
				}
				return true
			}
			if resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
				break
			}
		}
	}
	log.Printf("result_upload_failed rows=%d", len(rows))
	return false
}

func main() {
	if filepath.Base(os.Args[0]) == "vpn-tun-probe" {
		if err := runTunnel(); err != nil {
			os.Exit(1)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	service, err := newService(ctx)
	if err != nil {
		log.Fatal(err)
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "10000"
	}
	warpConfig := os.Getenv("USQUE_CONFIG_PATH")
	if warpConfig == "" {
		warpConfig = "/etc/secrets/usque.json"
	}
	if _, err := os.Stat(warpConfig); err != nil {
		log.Fatal("missing readable usque configuration")
	}
	service.warpConfig = warpConfig
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/run", service.start)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) })
	server := &http.Server{Addr: ":" + port, Handler: mux, ReadTimeout: 10 * time.Second,
		WriteTimeout: 10 * time.Second, MaxHeaderBytes: 8192}
	server.SetKeepAlivesEnabled(false)
	go func() {
		<-ctx.Done()
		timeout, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(timeout)
	}()
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}
