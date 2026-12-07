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
	"os/exec"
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
	lastSlot                 int64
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
		concurrency: concurrency, maxNodes: nodes, egressBytes: uint64(egressBytes), lastSlot: -1,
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
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&job) != nil || decoder.Decode(new(any)) != io.EOF ||
		!commitPattern.MatchString(job.Commit) || job.Task.Path != "pool/render-task.json" ||
		!digestPattern.MatchString(job.Task.Hash) || job.Task.Size <= 0 || job.Task.Size > 262144 ||
		job.Slot != time.Now().Unix()/1800 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if job.Slot <= s.lastSlot {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if s.busy {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	s.lastSlot, s.busy = job.Slot, true
	go func() {
		defer func() {
			s.mu.Lock()
			s.busy = false
			s.mu.Unlock()
		}()
		s.run(job)
	}()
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

func warpHealthy(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, httpsBudget)
	defer cancel()
	dialer, err := proxy.SOCKS5("tcp", socksAddress, nil, &net.Dialer{})
	if err != nil {
		return false
	}
	contextDialer, ok := dialer.(proxy.ContextDialer)
	return ok && httpsCheck(ctx, contextDialer.DialContext)
}

func waitForWarp(ctx context.Context) bool {
	for ctx.Err() == nil {
		if warpHealthy(ctx) {
			return true
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
	return false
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
				if results[i].Stage == "warp" && !waitForWarp(ctx) {
					break
				}
			}
		})
	}
	wg.Wait()
	return slices.DeleteFunc(results, func(row result) bool { return row.ID == "" })
}

func successfulControls(rows []result) map[string]bool {
	pass := make(map[string]bool)
	for _, row := range rows {
		if row.Status == "verified" {
			pass[row.Protocol] = true
		}
	}
	return pass
}

func logControls(slot int64, phase string, rows []result) {
	for _, row := range rows {
		log.Printf("slot=%d control_phase=%s protocol=%s status=%s stage=%s", slot, phase, row.Protocol, row.Status, row.Stage)
	}
}

func guardFailures(rows []result, before, after map[string]bool) []result {
	count, failures := map[string]int{}, map[string]int{}
	for _, row := range rows {
		if row.Status != "unknown" {
			count[row.Protocol]++
			if row.Status == "failed" {
				failures[row.Protocol]++
			}
		}
	}
	var confirmed []result
	for _, row := range rows {
		protocol := row.Protocol
		if row.Status == "failed" && before[protocol] && after[protocol] &&
			(count[protocol] < 10 || 5*failures[protocol] < 4*count[protocol]) {
			confirmed = append(confirmed, row)
		}
	}
	return confirmed
}

func (s *service) run(job request) {
	start := time.Now()
	txStart, txOK := sentBytes()
	if !txOK {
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
	ctx, cancel := context.WithTimeout(s.ctx, batchBudget)
	defer cancel()
	body, err := s.load(ctx, job.Commit, job.Task)
	var work task
	if err != nil || json.Unmarshal(body, &work) != nil || work.Version != 1 || work.Slot != job.Slot ||
		len(work.Targets) > batchLimit || len(work.Controls) > 4 {
		log.Printf("slot=%d invalid_task", job.Slot)
		return
	}
	fetched, err := time.Parse(timeLayout, work.Fetched)
	if err != nil || start.Sub(fetched) > time.Hour || fetched.Sub(start) > 5*time.Minute {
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
	if len(work.Targets) == 0 {
		log.Printf("slot=%d no_due_targets", job.Slot)
		return
	}
	if !canStart() {
		return
	}
	probeContext, stopProbes := context.WithCancel(ctx)
	var batchProcesses sync.WaitGroup
	batchProcesses.Go(func() { superviseWarp(probeContext, s.warpConfig) })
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
		batchProcesses.Wait()
		log.Printf("slot=%d warp_stopped", job.Slot)
	}()
	ready, stop := context.WithTimeout(probeContext, 45*time.Second)
	ok := waitForWarp(ready)
	stop()
	if !ok {
		stopProbes()
		log.Printf("slot=%d warp_unavailable", job.Slot)
		for chunk := range slices.Chunk(work.Targets, chunkLimit) {
			outcomes := make([]result, 0, len(chunk))
			for _, node := range chunk {
				outcomes = append(outcomes, result{ID: node.ID, Hash: node.Hash, Protocol: node.Protocol,
					Status: "unknown", Stage: "warp", Checked: stamp(time.Now())})
			}
			if !s.send(ctx, start, outcomes) {
				break
			}
		}
		return
	}

	controls := s.runSet(probeContext, job.Commit, work.Controls, nil)
	logControls(job.Slot, "before", controls)
	before := successfulControls(controls)
	var observed []result
	for chunk := range slices.Chunk(work.Targets, chunkLimit) {
		if !canStart() {
			break
		}
		// Reserve time to publish buffered progress and recheck the controls.
		workContext, finish := context.WithDeadline(probeContext, start.Add(batchBudget-35*time.Second))
		if !waitForWarp(workContext) {
			finish()
			break
		}
		rows := s.runSet(workContext, job.Commit, chunk, canStart)
		finish()
		observed = append(observed, rows...)
		progress := slices.Clone(rows)
		for i := range progress {
			if progress[i].Status == "failed" {
				progress[i].Status, progress[i].Stage = "unknown", "control"
			}
		}
		if len(progress) > 0 && !s.send(ctx, start, progress) {
			break
		}
	}
	var confirmed []result
	var after map[string]bool
	if len(observed) > 0 && probeContext.Err() == nil && warpHealthy(probeContext) {
		controls = s.runSet(probeContext, job.Commit, work.Controls, nil)
		logControls(job.Slot, "after", controls)
		after = successfulControls(controls)
		if probeContext.Err() == nil {
			confirmed = guardFailures(observed, before, after)
		}
	}
	stopProbes()
	for chunk := range slices.Chunk(confirmed, chunkLimit) {
		if !s.send(ctx, start, chunk) {
			break
		}
	}
	attempted, verified := map[string]int{}, map[string]int{}
	for _, row := range observed {
		if row.Attempted {
			attempted[row.Protocol]++
		}
		if row.Status == "verified" {
			verified[row.Protocol]++
		}
	}
	log.Printf("slot=%d planned=%d attempted=%d verified=%d eligible_failures=%d elapsed_ms=%d tcp_attempted=%d udp_attempted=%d tcp_verified=%d udp_verified=%d tcp_control=%t udp_control=%t",
		job.Slot, len(work.Targets), attempted["tcp"]+attempted["udp"], verified["tcp"]+verified["udp"],
		len(confirmed), time.Since(start).Milliseconds(), attempted["tcp"], attempted["udp"], verified["tcp"], verified["udp"],
		before["tcp"] && after["tcp"], before["udp"] && after["udp"])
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

func (s *service) send(ctx context.Context, start time.Time, rows []result) bool {
	end := time.Now()
	// Use the same immutable body on HTTP retry. UUIDv4 is shared with the KV reader.
	var bits [16]byte
	rand.Read(bits[:])
	bits[6], bits[8] = (bits[6]&15)|64, (bits[8]&63)|128
	id := fmt.Sprintf("%x-%x-%x-%x-%x", bits[:4], bits[4:6], bits[6:8], bits[8:10], bits[10:])
	body, err := json.Marshal(map[string]any{"schema_version": 3, "batch_id": id, "round": end.Unix() / 21600,
		"started_at": stamp(start), "finished_at": stamp(end), "results": rows})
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
		resp, err := s.client.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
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

func superviseWarp(ctx context.Context, config string) {
	for ctx.Err() == nil {
		cmd := exec.CommandContext(ctx, "usque", "--config", config, "socks", "--http2", "--bind", "127.0.0.1")
		cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin"}
		cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
		err := cmd.Run()
		if ctx.Err() != nil {
			return
		}
		log.Printf("warp_proxy_exited error=%t", err != nil)
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
		}
	}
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
