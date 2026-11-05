// Package jobs runs durable background work recorded in the store's jobs
// table. One Worker loop claims a job with a lease, executes the handler
// registered for its kind, and records completion or a retryable failure. There
// is no external queue and no second process.
package jobs

import (
	"context"
	"fmt"
	"time"

	"memory-core/internal/domain"
	"memory-core/internal/store"
)

// Handler executes one claimed job. A returned error is recorded as the job's
// last_error and drives the retry/backoff policy.
type Handler func(context.Context, domain.Job) error

// Worker defaults.
const (
	defaultLease        = 30 * time.Second
	defaultPollInterval = time.Second
	baseBackoff         = time.Second
	maxBackoff          = time.Hour
)

// Worker claims and executes jobs sequentially. Store is required; the other
// fields carry sane defaults from NewWorker and may be replaced (notably Now
// and Backoff in tests).
type Worker struct {
	Store        *store.Store
	Lease        time.Duration
	Now          func() time.Time
	Backoff      func(attempt int) time.Duration
	PollInterval time.Duration

	handlers map[domain.JobKind]Handler
}

// NewWorker returns a Worker with a 30s lease, time.Now, DefaultBackoff, and a
// 1s poll interval.
func NewWorker(s *store.Store) *Worker {
	return &Worker{
		Store:        s,
		Lease:        defaultLease,
		Now:          time.Now,
		Backoff:      DefaultBackoff,
		PollInterval: defaultPollInterval,
		handlers:     make(map[domain.JobKind]Handler),
	}
}

// Register binds a handler to a job kind. Registering a nil handler removes the
// binding, which makes that kind a retryable missing-handler failure.
func (w *Worker) Register(kind domain.JobKind, h Handler) {
	if w == nil {
		return
	}
	if w.handlers == nil {
		w.handlers = make(map[domain.JobKind]Handler)
	}
	if h == nil {
		delete(w.handlers, kind)
		return
	}
	w.handlers[kind] = h
}

// RunOnce claims at most one job and executes it. It returns processed=false
// when nothing was claimable. A handler error (or a missing handler) is
// recorded through FailJob and returned as processed=true with err=nil; err
// reports only store failures. It never sleeps.
func (w *Worker) RunOnce(ctx context.Context) (bool, error) {
	if w == nil || w.Store == nil {
		return false, fmt.Errorf("jobs: worker has no store")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	job, ok, err := w.Store.ClaimJob(ctx, w.now(), w.lease())
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}

	handler := w.handlers[job.Kind]
	if handler == nil {
		return true, w.fail(ctx, job, fmt.Sprintf("no handler registered for job kind %q", job.Kind))
	}
	if err := handler(ctx, job); err != nil {
		return true, w.fail(ctx, job, err.Error())
	}
	if err := w.Store.CompleteJob(ctx, job, w.now()); err != nil {
		return true, err
	}
	return true, nil
}

// Run drives one sequential loop: claim and execute, then poll again
// immediately while work remains, or wait for PollInterval when the queue is
// empty. It returns nil when ctx is cancelled and never spawns goroutines.
func (w *Worker) Run(ctx context.Context) error {
	if w == nil || w.Store == nil {
		return fmt.Errorf("jobs: worker has no store")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	for {
		if ctx.Err() != nil {
			return nil
		}
		processed, err := w.RunOnce(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if processed {
			continue
		}

		timer := time.NewTimer(w.pollInterval())
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

// DefaultBackoff is exponential: 1s, 2s, 4s, ... capped at 1h. Attempt <= 1
// uses 1s.
func DefaultBackoff(attempt int) time.Duration {
	if attempt <= 1 {
		return baseBackoff
	}
	delay := baseBackoff
	for i := 1; i < attempt; i++ {
		if delay >= maxBackoff {
			return maxBackoff
		}
		delay *= 2
	}
	if delay > maxBackoff {
		return maxBackoff
	}
	return delay
}

// fail records a retryable failure at the current clock. The retry delay is
// measured from the failure time using the claimed attempt count.
func (w *Worker) fail(ctx context.Context, job domain.Job, reason string) error {
	now := w.now()
	retryAt := now.Add(w.backoff(job.Attempts))
	return w.Store.FailJob(ctx, job, reason, retryAt, now)
}

func (w *Worker) now() time.Time {
	if w.Now == nil {
		return time.Now()
	}
	return w.Now()
}

func (w *Worker) lease() time.Duration {
	if w.Lease <= 0 {
		return defaultLease
	}
	return w.Lease
}

func (w *Worker) backoff(attempt int) time.Duration {
	if w.Backoff == nil {
		return DefaultBackoff(attempt)
	}
	return w.Backoff(attempt)
}

func (w *Worker) pollInterval() time.Duration {
	if w.PollInterval <= 0 {
		return defaultPollInterval
	}
	return w.PollInterval
}
