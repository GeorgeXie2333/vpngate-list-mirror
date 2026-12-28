package main

import (
	"bytes"
	"context"
	"log"
	"os/exec"
	"sync/atomic"
	"time"
)

const (
	warpStarts      = 4
	warpStartBudget = 20 * time.Second
)

// Keep only fixed diagnostics. Raw proxy output may include addresses,
// configuration details or errors containing credentials.
type warpEvents struct {
	slot        int64
	disconnects atomic.Uint64
}

func (e *warpEvents) Write(p []byte) (int, error) {
	var event string
	switch {
	case bytes.Contains(p, []byte("Tunnel connection lost")):
		e.disconnects.Add(1)
		event = "disconnected"
	case bytes.Contains(p, []byte("Failed to connect tunnel")):
		event = "connect_error"
		if bytes.Contains(p, []byte("timeout")) || bytes.Contains(p, []byte("deadline exceeded")) {
			event = "connect_timeout"
		} else if bytes.Contains(p, []byte("connection refused")) {
			event = "connect_refused"
		}
	case bytes.Contains(p, []byte("Tunnel connection failed")):
		event = "connect_rejected"
	case bytes.Contains(p, []byte("Connected to MASQUE server")):
		event = "connected"
	case bytes.Contains(p, []byte("SOCKS proxy listening")):
		event = "listening"
	default:
		return len(p), nil
	}
	log.Printf("slot=%d warp_proxy=%s", e.slot, event)
	return len(p), nil
}

// The batch owner alone starts and reaps usque, always between chunks.
// A live SOCKS listener is not sufficient evidence of a working tunnel.
type warpGuard struct {
	events warpEvents
	start  func(context.Context, *warpEvents, int) (<-chan struct{}, error)
	check  func(context.Context) bool
	pause  func(context.Context, time.Duration) bool
	cancel context.CancelFunc
	exited <-chan struct{}
}

// OpenVPN always uses tcp4-client or udp4. usque's dual-stack resolver
// tries IPv6 first, potentially consuming the entire five-second health
// check on a path unrelated to the nodes. Keep DNS inside WARP, changing
// the first resolver on restart since one DNS timeout can take five seconds.
func warpArgs(config string, attempt int) []string {
	first, second := "9.9.9.9", "1.1.1.1"
	if attempt%2 == 0 {
		first, second = second, first
	}
	return []string{"--config", config, "socks", "--http2", "--bind", "127.0.0.1",
		"--always-reconnect", "--reconnect-delay", "2s", "--no-tunnel-ipv6",
		"--dns", first, "--dns", second}
}

func newWarpGuard(slot int64, config string) *warpGuard {
	return &warpGuard{
		events: warpEvents{slot: slot},
		check:  func(ctx context.Context) bool { return warpHealthy(ctx, slot) },
		pause:  waitContext,
		start: func(ctx context.Context, events *warpEvents, attempt int) (<-chan struct{}, error) {
			cmd := exec.CommandContext(ctx, "usque", warpArgs(config, attempt)...)
			cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin"}
			cmd.Stdout, cmd.Stderr = events, events
			if err := cmd.Start(); err != nil {
				return nil, err
			}
			exited := make(chan struct{})
			go func() {
				defer close(exited)
				err := cmd.Wait()
				if ctx.Err() == nil {
					log.Printf("slot=%d warp_proxy=exited error=%t", slot, err != nil)
				}
			}()
			return exited, nil
		},
	}
}

func waitContext(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func (w *warpGuard) stop() {
	if w.cancel != nil {
		w.cancel()
		<-w.exited
		w.exited, w.cancel = nil, nil
	}
}

func (w *warpGuard) healthy(ctx context.Context) bool {
	if ctx.Err() != nil || w.exited == nil {
		return false
	}
	select {
	case <-w.exited:
		return false
	default:
		return w.check(ctx) && ctx.Err() == nil
	}
}

func (w *warpGuard) waitReady(ctx context.Context) bool {
	ready, cancel := context.WithTimeout(ctx, warpStartBudget)
	defer cancel()
	for ready.Err() == nil {
		if w.healthy(ready) {
			return true
		}
		select {
		case <-w.exited:
			return false
		default:
		}
		if !w.pause(ready, time.Second) {
			break
		}
	}
	return false
}

func (w *warpGuard) reconnect(ctx context.Context, canStart func() bool) bool {
	w.stop()
	for attempt := 1; attempt <= warpStarts && ctx.Err() == nil; attempt++ {
		if attempt > 1 && !w.pause(ctx, time.Second<<(attempt-2)) {
			return false
		}
		if ctx.Err() != nil || !canStart() {
			return false
		}
		procCtx, cancel := context.WithCancel(ctx)
		exited, err := w.start(procCtx, &w.events, attempt)
		if err != nil {
			cancel()
			log.Printf("slot=%d warp_start=%d launch_failed", w.events.slot, attempt)
			continue
		}
		w.cancel, w.exited = cancel, exited
		if w.waitReady(ctx) {
			log.Printf("slot=%d warp_start=%d ready", w.events.slot, attempt)
			return true
		}
		w.stop()
		log.Printf("slot=%d warp_start=%d not_ready", w.events.slot, attempt)
	}
	return false
}
