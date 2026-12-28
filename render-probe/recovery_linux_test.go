package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// No host sockets or VPN processes. A fake process acknowledges cancellation
// by closing its exit channel, just like cmd.Wait in the live supervisor.
func fakeGuard(t *testing.T, check func(context.Context) bool) (*warpGuard, *int) {
	t.Helper()
	starts := 0
	var previous chan struct{}
	w := &warpGuard{
		start: func(ctx context.Context, events *warpEvents, attempt int) (<-chan struct{}, error) {
			if previous != nil {
				select {
				case <-previous:
				default:
					t.Fatal("old proxy still running")
				}
			}
			starts++
			exited := make(chan struct{})
			previous = exited
			go func() { <-ctx.Done(); close(exited) }()
			return exited, nil
		},
		check: check,
		pause: func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil },
	}
	t.Cleanup(w.stop)
	return w, &starts
}

func allow() bool { return true }

func TestWarpHealthUsesProbeAddressFamilyAndRotatesTunnelDNS(t *testing.T) {
	for i := 1; i <= warpStarts; i++ {
		args := warpArgs("fixture.json", i)
		if !slices.Contains(args, "--no-tunnel-ipv6") || !slices.Contains(args, "--always-reconnect") ||
			slices.Contains(args, "--local-dns") || slices.Contains(args, "--system-dns") || slices.Contains(args, "--insecure") {
			t.Fatalf("unsafe or inconsistent proxy arguments: %v", args)
		}
		want := []string{"--dns", "9.9.9.9", "--dns", "1.1.1.1"}
		if i%2 == 0 {
			want[1], want[3] = want[3], want[1]
		}
		if !slices.Equal(args[len(args)-4:], want) {
			t.Fatalf("unexpected DNS order: %v", args)
		}
	}
}

func TestWarpRestartsLiveUnhealthyProxy(t *testing.T) {
	checks := 0
	w, starts := fakeGuard(t, func(ctx context.Context) bool {
		checks++
		return checks == 3
	})
	var delays []time.Duration
	w.pause = func(_ context.Context, d time.Duration) bool {
		if d == time.Second && w.cancel != nil {
			return false
		}
		delays = append(delays, d)
		return true
	}
	if !w.reconnect(t.Context(), allow) || *starts != 3 ||
		!slices.Equal(delays, []time.Duration{time.Second, 2 * time.Second}) {
		t.Fatalf("starts=%d delays=%v", *starts, delays)
	}
	if w.reconnect(t.Context(), func() bool { return false }) || *starts != 3 {
		t.Fatal("egress limit must also stop restarts")
	}
}

func TestWarpFailureBoundAndCancellation(t *testing.T) {
	w, _ := fakeGuard(t, func(context.Context) bool { t.Fatal("no listener"); return false })
	var launches int
	w.start = func(_ context.Context, _ *warpEvents, _ int) (<-chan struct{}, error) {
		launches++
		return nil, errors.New("cannot start")
	}
	if w.reconnect(t.Context(), allow) || launches != warpStarts {
		t.Fatalf("launches=%d", launches)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if w.reconnect(ctx, allow) || launches != warpStarts {
		t.Fatal("started proxy after cancellation")
	}
}

func TestRecoveryKeepsSuccessAndRechecksOnlyInterruptedNodes(t *testing.T) {
	for _, recoveredBeforeCheck := range []bool{false, true} {
		t.Run(fmt.Sprint(recoveredBeforeCheck), func(t *testing.T) {
			checks := 0
			warp, starts := fakeGuard(t, func(context.Context) bool {
				checks++
				return checks != 2 || recoveredBeforeCheck
			})
			s := service{}
			run := s.reserve(request{Slot: 42})
			nodes := []target{{ID: "ok"}, {ID: "lost"}, {ID: "fetch"}, {ID: "unsupported"}}
			run.total = len(nodes)
			calls := 0
			probe := func(group []target) []result {
				calls++
				if calls == 1 {
					if recoveredBeforeCheck {
						_, _ = warp.events.Write([]byte("Tunnel connection lost"))
					}
					return []result{
						{ID: "ok", Status: "verified", Stage: "connected", Attempted: true},
						{ID: "lost", Status: "failed", Stage: "openvpn", Attempted: true},
						{ID: "fetch", Status: "unknown", Stage: "config_fetch"},
						{ID: "unsupported", Status: "unknown", Stage: "config"},
					}
				}
				if calls != 2 || len(group) != 2 || group[0].ID != "lost" || group[1].ID != "fetch" {
					t.Fatalf("unexpected retries: %+v", group)
				}
				return []result{{ID: "lost", Status: "failed", Stage: "openvpn", Attempted: true},
					{ID: "fetch", Status: "verified", Stage: "connected", Attempted: true}}
			}
			var markers []bool
			rows := run.execute(t.Context(), warp, nodes, allow, probe, func(_ []result, done bool) bool {
				markers = append(markers, done)
				return true
			})
			if len(rows) != 6 || rows[0].Status != "verified" || rows[1].Attempted || rows[1].Stage != "warp" ||
				rows[4].Status != "failed" || !slices.Equal(markers, []bool{false, true}) || !run.finished {
				t.Fatalf("rows=%+v markers=%v", rows, markers)
			}
			if (*starts == 1) != recoveredBeforeCheck {
				t.Fatalf("starts=%d", *starts)
			}
		})
	}
}

func TestSlotRetryResumesAcknowledgedProgress(t *testing.T) {
	s := service{}
	job := request{Slot: 43, Commit: "a"}
	run := s.reserve(job)
	if s.reserve(job) != nil {
		t.Fatal("duplicate concurrent dispatch")
	}
	warp, _ := fakeGuard(t, func(context.Context) bool { return true })
	nodes := make([]target, chunkLimit+1)
	for i := range nodes {
		nodes[i].ID = fmt.Sprint(i)
	}
	run.total = len(nodes)
	canStart := true
	run.txStart, run.metered = 123, true
	run.execute(t.Context(), warp, nodes, func() bool { return canStart },
		func(group []target) []result {
			rows := make([]result, len(group))
			for i, n := range group {
				rows[i] = result{ID: n.ID, Status: "failed", Stage: "openvpn", Attempted: true}
			}
			return rows
		}, func(_ []result, done bool) bool { canStart = false; return !done })
	s.busy = false
	if s.reserve(request{Slot: 43, Commit: "b"}) != nil {
		t.Fatal("replaced slot reference")
	}
	retry := s.reserve(job)
	if retry != run || retry.txStart != 123 || !retry.metered || len(retry.done) != chunkLimit {
		t.Fatal("lost progress or byte budget")
	}
	left := retry.pending(nodes)
	if len(left) != 1 || left[0].ID != "50" {
		t.Fatalf("remaining=%+v", left)
	}
	s.busy = false
	if s.reserve(job) != nil {
		t.Fatal("unbounded replay")
	}
	next := s.reserve(request{Slot: 44})
	s.busy, next.finished = false, true
	if s.reserve(next.job) != nil || s.reserve(job) != nil {
		t.Fatal("completed or earlier job replayed")
	}
}

func TestFinalFragmentRetryIsImmutable(t *testing.T) {
	var bodies []string
	job := request{Slot: 42, Task: descriptor{Hash: strings.Repeat("a", 64)}}
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Render-Complete") != "42/"+job.Task.Hash {
			t.Error("missing final acknowledgement hint")
		}
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		if len(bodies) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer testServer.Close()
	s := service{client: testServer.Client(), resultURL: testServer.URL}
	if !s.send(t.Context(), time.Now(), job, []result{{ID: "one"}}, true) ||
		len(bodies) != 2 || bodies[0] != bodies[1] {
		t.Fatalf("upload attempts=%d", len(bodies))
	}
}
