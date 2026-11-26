package daemon

import (
	"context"
	"log"
	"sync/atomic"
	"time"

	"zmem/internal/domain"
	"zmem/internal/store"
)

const (
	runSweeperInterval = 10 * time.Minute
	// runIdleTimeout closes open runs whose session has been silent for a
	// full day. Abandoned is reserved for this path; done and failed come
	// from the host's own close signals.
	runIdleTimeout  = 24 * time.Hour
	runSweeperLimit = 200
	// pruneSweeperInterval is how often the daemon soft-expires atoms whose
	// TTL has passed, so default horizons enforce themselves without a
	// manual `zmem prune`.
	pruneSweeperInterval = 24 * time.Hour
	// eventScrubAge is the F5 horizon: message-event contents older than this
	// are scrubbed once nothing active references them. Rows stay forever.
	eventScrubAge = 180 * 24 * time.Hour
)

// startRunSweeper periodically reaps open runs whose session went idle past
// the timeout. It shares the extraction context and wait group so Close
// stops and joins it like every other background worker.
func (s *Server) startRunSweeper(ctx context.Context) {
	s.extractWG.Add(1)
	go func() {
		defer s.extractWG.Done()
		ticker := time.NewTicker(runSweeperInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.sweepIdleRuns(ctx)
			}
		}
	}()
}

// startPruneSweeper soft-expires TTL-passed atoms once shortly after startup
// and then daily, closing the loop that default TTLs opened. Events and audit
// rows are never touched; only atom status changes.
func (s *Server) startPruneSweeper(ctx context.Context) {
	s.extractWG.Add(1)
	go func() {
		defer s.extractWG.Done()
		timer := time.NewTimer(time.Minute)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				s.sweepExpiredAtoms(ctx)
				timer.Reset(pruneSweeperInterval)
			}
		}
	}()
}

func (s *Server) sweepExpiredAtoms(ctx context.Context) {
	namespaces, err := s.store.ListNamespaces(ctx)
	if err != nil {
		log.Printf("zmem: prune sweeper list namespaces: %v", err)
		return
	}
	var total int
	for _, namespace := range namespaces {
		report, err := s.store.Prune(ctx, store.PruneOptions{NamespaceID: namespace.ID, Actor: "system"})
		if err != nil {
			log.Printf("zmem: prune sweeper namespace %s: %v", namespace.ID, err)
			continue
		}
		total += report.Expired
	}
	if total > 0 {
		log.Printf("zmem: prune sweeper expired %d atom(s)", total)
	}
	scrubbed, err := s.store.ScrubEventContents(ctx, s.now().Add(-eventScrubAge))
	if err != nil {
		log.Printf("zmem: event scrub: %v", err)
		return
	}
	if scrubbed > 0 {
		log.Printf("zmem: event scrub blanked %d old message event(s)", scrubbed)
	}
}

func (s *Server) sweepIdleRuns(ctx context.Context) {
	cutoff := s.now().Add(-runIdleTimeout)
	open, err := s.store.ListRuns(ctx, store.RunFilter{Status: domain.RunOpen, Limit: runSweeperLimit})
	if err != nil {
		log.Printf("zmem: run sweeper list failed: %v", err)
		return
	}
	var reaped atomic.Int64
	for _, run := range open {
		if run.StartedAt.After(cutoff) {
			continue
		}
		if _, err := s.store.CloseRun(ctx, run.ID, domain.RunAbandoned, domain.ClosedByTimeout, s.now(), "idle past 24h"); err != nil {
			log.Printf("zmem: run sweeper could not close %s: %v", run.ID, err)
			continue
		}
		reaped.Add(1)
	}
	if n := reaped.Load(); n > 0 {
		log.Printf("zmem: run sweeper abandoned %d idle run(s)", n)
	}
}
