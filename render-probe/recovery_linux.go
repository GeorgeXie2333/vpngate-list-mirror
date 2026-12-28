package main

import (
	"context"
	"log"
	"slices"
)

// A second cron can wake a missed slot or resume an incomplete run. Keep
// progress and the byte counter across both wake-ups of this exact task.
type slotRun struct {
	job               request
	runs, total       int
	txStart           uint64
	metered, finished bool
	done              map[string]bool
}

// Called with s.mu held. Only the active goroutine may access mutable
// progress until it clears busy. A new reference cannot replace a live job.
func (s *service) reserve(job request) *slotRun {
	if s.busy {
		return nil
	}
	if s.current == nil || job.Slot > s.current.job.Slot ||
		(job.Slot == s.current.job.Slot && job.Tick > s.current.job.Tick) {
		s.current = &slotRun{job: job, done: make(map[string]bool)}
	}
	run := s.current
	if run.job != job || run.finished || run.runs >= 2 {
		return nil
	}
	run.runs++
	s.busy = true
	return run
}

func (run *slotRun) pending(nodes []target) []target {
	return slices.DeleteFunc(nodes, func(n target) bool { return run.done[n.ID] })
}

// Check the path after each chunk, before reconnecting. A restored tunnel
// cannot validate failures recorded while the previous tunnel was down.
func (run *slotRun) execute(ctx context.Context, warp *warpGuard, nodes []target,
	canStart func() bool, probe func([]target) []result, upload func([]result, bool) bool) []result {
	var observed []result
	ready := false
	for pass := 0; pass < 2 && len(nodes) > 0; pass++ {
		if pass > 0 {
			log.Printf("slot=%d retry_targets=%d", run.job.Slot, len(nodes))
		}
		for chunk := range slices.Chunk(nodes, chunkLimit) {
			if ctx.Err() != nil || !canStart() {
				return observed
			}
			if !ready && !warp.reconnect(ctx, canStart) {
				log.Printf("slot=%d warp_unavailable pending=%d", run.job.Slot, run.total-len(run.done))
				return observed
			}
			before := warp.events.disconnects.Load()
			rows := probe(chunk)
			if len(rows) == 0 {
				return observed
			}
			ready = warp.healthy(ctx)
			stable := ready && warp.events.disconnects.Load() == before
			if !stable {
				log.Printf("slot=%d warp_interrupted rows=%d", run.job.Slot, len(rows))
			}
			checkFailures(rows, stable)
			var settled []string
			for i, row := range rows {
				if row.Status == "unknown" {
					rows[i].Attempted = false
					if row.Stage != "config" {
						continue
					}
				}
				settled = append(settled, row.ID)
			}
			last := len(run.done)+len(settled) == run.total
			if !upload(rows, last) {
				// The acknowledgement may have been lost. Only the next
				// publisher can distinguish that from an undelivered batch.
				run.finished = true
				return observed
			}
			for _, id := range settled {
				run.done[id] = true
			}
			observed = append(observed, rows...)
			if last {
				run.finished = true
				return observed
			}
		}
		// Successful and definitive negative observations never retry here.
		// Give transient failures one more turn after untouched targets.
		nodes = run.pending(nodes)
	}
	return observed
}
