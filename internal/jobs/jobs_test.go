package jobs

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"memory-core/internal/domain"
	"memory-core/internal/store"
)

// TestJobLeaseRetry covers durable enqueue/claim/complete, exclusive claiming,
// lease recovery after a killed worker, retry/backoff exhaustion, and
// idempotent enqueue. Every timestamp is injected, so there is no wall-clock
// waiting.
func TestJobLeaseRetry(t *testing.T) {
	t.Run("enqueue claim complete", func(t *testing.T) {
		ctx := context.Background()
		s := newJobsTestStore(t)
		const ns = "ns-jobs-happy"
		seedJobsNamespace(t, s, ns)
		now := jobTestTime()

		enqueued, err := s.EnqueueJob(ctx, domain.Job{
			ID:          "job-happy",
			NamespaceID: ns,
			Kind:        domain.JobExtract,
			Payload:     map[string]any{"event_id": "src-1"},
		}, now)
		if err != nil {
			t.Fatalf("EnqueueJob: %v", err)
		}
		if enqueued.Status != domain.JobPending {
			t.Errorf("enqueued status = %q, want pending", enqueued.Status)
		}
		if enqueued.MaxAttempts != store.DefaultJobMaxAttempts {
			t.Errorf("enqueued max_attempts = %d, want %d", enqueued.MaxAttempts, store.DefaultJobMaxAttempts)
		}
		if enqueued.Attempts != 0 {
			t.Errorf("enqueued attempts = %d, want 0", enqueued.Attempts)
		}
		assertJobTime(t, "run_after", enqueued.RunAfter, now)
		assertJobTime(t, "created_at", &enqueued.CreatedAt, now)
		assertJobTime(t, "updated_at", &enqueued.UpdatedAt, now)
		if enqueued.Payload["event_id"] != "src-1" {
			t.Errorf("enqueued payload = %v, want event_id src-1", enqueued.Payload)
		}

		lease := 30 * time.Second
		claimed, ok, err := s.ClaimJob(ctx, now, lease)
		if err != nil {
			t.Fatalf("ClaimJob: %v", err)
		}
		if !ok {
			t.Fatal("ClaimJob returned ok=false, want the enqueued job")
		}
		if claimed.ID != enqueued.ID {
			t.Errorf("claimed id = %q, want %q", claimed.ID, enqueued.ID)
		}
		if claimed.Status != domain.JobRunning {
			t.Errorf("claimed status = %q, want running", claimed.Status)
		}
		if claimed.Attempts != 1 {
			t.Errorf("claimed attempts = %d, want 1", claimed.Attempts)
		}
		assertJobTime(t, "lease_until", claimed.LeaseUntil, now.Add(lease))

		completedAt := now.Add(time.Second)
		if err := s.CompleteJob(ctx, claimed, completedAt); err != nil {
			t.Fatalf("CompleteJob: %v", err)
		}
		done, err := s.GetJob(ctx, enqueued.ID)
		if err != nil {
			t.Fatalf("GetJob after complete: %v", err)
		}
		if done.Status != domain.JobDone {
			t.Errorf("final status = %q, want done", done.Status)
		}
		if done.Attempts != 1 {
			t.Errorf("final attempts = %d, want 1", done.Attempts)
		}
		if done.LeaseUntil != nil {
			t.Errorf("final lease_until = %v, want nil", done.LeaseUntil)
		}

		listed, err := s.ListJobs(ctx, store.JobFilter{
			NamespaceID: ns,
			Kind:        domain.JobExtract,
			Status:      domain.JobDone,
		})
		if err != nil {
			t.Fatalf("ListJobs: %v", err)
		}
		if len(listed) != 1 || listed[0].ID != enqueued.ID {
			t.Errorf("ListJobs done = %+v, want only %s", listed, enqueued.ID)
		}

		if _, err := s.GetJob(ctx, "missing-job"); !errors.Is(err, store.ErrJobNotFound) {
			t.Errorf("GetJob missing error = %v, want ErrJobNotFound", err)
		}
	})

	t.Run("two claimers one winner", func(t *testing.T) {
		ctx := context.Background()
		s := newJobsTestStore(t)
		const ns = "ns-jobs-race"
		seedJobsNamespace(t, s, ns)
		now := jobTestTime()

		if _, err := s.EnqueueJob(ctx, domain.Job{
			ID:          "job-race",
			NamespaceID: ns,
			Kind:        domain.JobDedupe,
		}, now); err != nil {
			t.Fatalf("EnqueueJob: %v", err)
		}

		type claimResult struct {
			job domain.Job
			ok  bool
			err error
		}
		start := make(chan struct{})
		var ready sync.WaitGroup
		ready.Add(2)
		results := make(chan claimResult, 2)
		for i := 0; i < 2; i++ {
			go func() {
				ready.Done()
				<-start
				job, ok, err := s.ClaimJob(ctx, now, 30*time.Second)
				results <- claimResult{job: job, ok: ok, err: err}
			}()
		}
		ready.Wait()
		close(start)

		winners, losers := 0, 0
		for i := 0; i < 2; i++ {
			result := <-results
			if result.err != nil {
				t.Fatalf("concurrent ClaimJob: %v", result.err)
			}
			if result.ok {
				winners++
				if result.job.ID != "job-race" || result.job.Attempts != 1 {
					t.Errorf("winner = id %q attempts %d, want job-race/1", result.job.ID, result.job.Attempts)
				}
			} else {
				losers++
			}
		}
		if winners != 1 || losers != 1 {
			t.Fatalf("claimers: winners=%d losers=%d, want exactly 1/1", winners, losers)
		}

		stored, err := s.GetJob(ctx, "job-race")
		if err != nil {
			t.Fatalf("GetJob race: %v", err)
		}
		if stored.Status != domain.JobRunning || stored.Attempts != 1 {
			t.Errorf("stored race job = %q/%d, want running/1", stored.Status, stored.Attempts)
		}
	})

	t.Run("killed worker reclaimed after lease", func(t *testing.T) {
		ctx := context.Background()
		s := newJobsTestStore(t)
		const ns = "ns-jobs-killed"
		seedJobsNamespace(t, s, ns)
		t0 := jobTestTime()
		lease := 30 * time.Second

		if _, err := s.EnqueueJob(ctx, domain.Job{
			ID:          "job-killed",
			NamespaceID: ns,
			Kind:        domain.JobConsolidate,
			MaxAttempts: 3,
		}, t0); err != nil {
			t.Fatalf("EnqueueJob: %v", err)
		}

		stale, ok, err := s.ClaimJob(ctx, t0, lease)
		if err != nil || !ok {
			t.Fatalf("first ClaimJob = ok %v err %v, want a claim", ok, err)
		}
		if stale.Attempts != 1 {
			t.Fatalf("stale attempts = %d, want 1", stale.Attempts)
		}
		// The worker is killed: no Complete and no Fail.

		reclaimAt := t0.Add(lease + time.Second)
		fresh, ok, err := s.ClaimJob(ctx, reclaimAt, lease)
		if err != nil {
			t.Fatalf("reclaim ClaimJob: %v", err)
		}
		if !ok {
			t.Fatal("reclaim ClaimJob ok=false, want the expired running job")
		}
		if fresh.ID != stale.ID {
			t.Errorf("reclaimed id = %q, want %q", fresh.ID, stale.ID)
		}
		if fresh.Attempts != 2 {
			t.Errorf("reclaimed attempts = %d, want 2", fresh.Attempts)
		}
		if fresh.Status != domain.JobRunning {
			t.Errorf("reclaimed status = %q, want running", fresh.Status)
		}
		assertJobTime(t, "reclaimed lease_until", fresh.LeaseUntil, reclaimAt.Add(lease))

		if err := s.CompleteJob(ctx, stale, reclaimAt); !errors.Is(err, store.ErrJobLeaseLost) {
			t.Errorf("stale CompleteJob error = %v, want ErrJobLeaseLost", err)
		}
		if err := s.FailJob(ctx, stale, "stale worker", reclaimAt, reclaimAt); !errors.Is(err, store.ErrJobLeaseLost) {
			t.Errorf("stale FailJob error = %v, want ErrJobLeaseLost", err)
		}
		if err := s.CompleteJob(ctx, fresh, reclaimAt.Add(time.Second)); err != nil {
			t.Fatalf("fresh CompleteJob: %v", err)
		}

		done, err := s.GetJob(ctx, fresh.ID)
		if err != nil {
			t.Fatalf("GetJob killed: %v", err)
		}
		if done.Status != domain.JobDone || done.Attempts != 2 {
			t.Errorf("final killed job = %q/%d, want done/2", done.Status, done.Attempts)
		}
	})

	t.Run("retry backoff and exhaustion", func(t *testing.T) {
		ctx := context.Background()
		s := newJobsTestStore(t)
		const ns = "ns-jobs-retry"
		seedJobsNamespace(t, s, ns)
		t0 := jobTestTime()
		retryDelay := 10 * time.Minute

		clock := t0
		w := NewWorker(s)
		w.Now = func() time.Time { return clock }
		w.Backoff = func(attempt int) time.Duration {
			return time.Duration(attempt) * retryDelay
		}
		handlerCalls := 0
		w.Register(domain.JobBackfill, func(context.Context, domain.Job) error {
			handlerCalls++
			return errors.New("handler boom")
		})

		if _, err := s.EnqueueJob(ctx, domain.Job{
			ID:          "job-retry",
			NamespaceID: ns,
			Kind:        domain.JobBackfill,
			MaxAttempts: 2,
		}, t0); err != nil {
			t.Fatalf("EnqueueJob: %v", err)
		}

		processed, err := w.RunOnce(ctx)
		if err != nil {
			t.Fatalf("first RunOnce: %v", err)
		}
		if !processed {
			t.Fatal("first RunOnce processed=false, want true")
		}
		if handlerCalls != 1 {
			t.Fatalf("handler calls = %d, want 1", handlerCalls)
		}

		firstFailure, err := s.GetJob(ctx, "job-retry")
		if err != nil {
			t.Fatalf("GetJob after first failure: %v", err)
		}
		if firstFailure.Status != domain.JobPending {
			t.Errorf("after first failure status = %q, want pending", firstFailure.Status)
		}
		if firstFailure.Attempts != 1 {
			t.Errorf("after first failure attempts = %d, want 1", firstFailure.Attempts)
		}
		if firstFailure.LastError != "handler boom" {
			t.Errorf("after first failure last_error = %q, want handler boom", firstFailure.LastError)
		}
		assertJobTime(t, "retry run_after", firstFailure.RunAfter, t0.Add(retryDelay))
		if firstFailure.LeaseUntil != nil {
			t.Errorf("after first failure lease_until = %v, want nil", firstFailure.LeaseUntil)
		}

		if _, ok, err := s.ClaimJob(ctx, t0, 30*time.Second); err != nil || ok {
			t.Errorf("ClaimJob before backoff = ok %v err %v, want not claimable", ok, err)
		}

		clock = t0.Add(retryDelay)
		processed, err = w.RunOnce(ctx)
		if err != nil {
			t.Fatalf("second RunOnce: %v", err)
		}
		if !processed {
			t.Fatal("second RunOnce processed=false, want true")
		}
		if handlerCalls != 2 {
			t.Fatalf("handler calls = %d, want 2", handlerCalls)
		}

		exhausted, err := s.GetJob(ctx, "job-retry")
		if err != nil {
			t.Fatalf("GetJob exhausted: %v", err)
		}
		if exhausted.Status != domain.JobFailed {
			t.Errorf("exhausted status = %q, want failed", exhausted.Status)
		}
		if exhausted.Attempts != 2 {
			t.Errorf("exhausted attempts = %d, want 2", exhausted.Attempts)
		}
		if exhausted.LastError != "handler boom" {
			t.Errorf("exhausted last_error = %q, want handler boom", exhausted.LastError)
		}
		if exhausted.LeaseUntil != nil {
			t.Errorf("exhausted lease_until = %v, want nil", exhausted.LeaseUntil)
		}
		if _, ok, err := s.ClaimJob(ctx, clock, 30*time.Second); err != nil || ok {
			t.Errorf("ClaimJob failed job = ok %v err %v, want not claimable", ok, err)
		}

		// A missing handler is a retryable failure, not a panic.
		if _, err := s.EnqueueJob(ctx, domain.Job{
			ID:          "job-missing-handler",
			NamespaceID: ns,
			Kind:        domain.JobExpire,
			MaxAttempts: 2,
		}, clock); err != nil {
			t.Fatalf("EnqueueJob missing handler: %v", err)
		}
		processed, err = w.RunOnce(ctx)
		if err != nil {
			t.Fatalf("RunOnce missing handler: %v", err)
		}
		if !processed {
			t.Fatal("missing handler RunOnce processed=false, want true")
		}
		missing, err := s.GetJob(ctx, "job-missing-handler")
		if err != nil {
			t.Fatalf("GetJob missing handler: %v", err)
		}
		if missing.Status != domain.JobPending {
			t.Errorf("missing handler status = %q, want pending (retryable)", missing.Status)
		}
		if missing.Attempts != 1 {
			t.Errorf("missing handler attempts = %d, want 1", missing.Attempts)
		}
		if !strings.Contains(missing.LastError, "no handler registered") {
			t.Errorf("missing handler last_error = %q, want the missing-handler reason", missing.LastError)
		}

		// Backoff shape and cap are pure functions.
		for _, tc := range []struct {
			attempt int
			want    time.Duration
		}{
			{-1, time.Second},
			{0, time.Second},
			{1, time.Second},
			{2, 2 * time.Second},
			{3, 4 * time.Second},
			{64, time.Hour},
		} {
			if got := DefaultBackoff(tc.attempt); got != tc.want {
				t.Errorf("DefaultBackoff(%d) = %v, want %v", tc.attempt, got, tc.want)
			}
		}
	})

	t.Run("idempotent enqueue", func(t *testing.T) {
		ctx := context.Background()
		s := newJobsTestStore(t)
		const ns = "ns-jobs-idem"
		seedJobsNamespace(t, s, ns)
		t0 := jobTestTime()

		first, err := s.EnqueueJob(ctx, domain.Job{
			ID:             "job-idem-1",
			NamespaceID:    ns,
			Kind:           domain.JobExtract,
			IdempotencyKey: "same-key",
			Payload:        map[string]any{"n": float64(1)},
		}, t0)
		if err != nil {
			t.Fatalf("first EnqueueJob: %v", err)
		}

		second, err := s.EnqueueJob(ctx, domain.Job{
			ID:             "job-idem-2",
			NamespaceID:    ns,
			Kind:           domain.JobDedupe,
			IdempotencyKey: "same-key",
			Payload:        map[string]any{"n": float64(2)},
		}, t0.Add(time.Minute))
		if err != nil {
			t.Fatalf("duplicate EnqueueJob: %v", err)
		}
		if second.ID != first.ID {
			t.Errorf("duplicate id = %q, want existing %q", second.ID, first.ID)
		}
		if second.Kind != first.Kind {
			t.Errorf("duplicate kind = %q, want existing %q", second.Kind, first.Kind)
		}
		if second.CreatedAt.UnixMicro() != first.CreatedAt.UnixMicro() {
			t.Errorf("duplicate created_at = %v, want existing %v", second.CreatedAt, first.CreatedAt)
		}

		listed, err := s.ListJobs(ctx, store.JobFilter{NamespaceID: ns})
		if err != nil {
			t.Fatalf("ListJobs after duplicate: %v", err)
		}
		if len(listed) != 1 {
			t.Fatalf("rows after duplicate = %d, want 1", len(listed))
		}

		for _, id := range []string{"job-nokey-1", "job-nokey-2"} {
			if _, err := s.EnqueueJob(ctx, domain.Job{
				ID:          id,
				NamespaceID: ns,
				Kind:        domain.JobExpire,
			}, t0); err != nil {
				t.Fatalf("EnqueueJob %s: %v", id, err)
			}
		}
		listed, err = s.ListJobs(ctx, store.JobFilter{NamespaceID: ns})
		if err != nil {
			t.Fatalf("ListJobs after empty keys: %v", err)
		}
		if len(listed) != 3 {
			t.Fatalf("rows with empty keys = %d, want 3 (empty keys always insert)", len(listed))
		}
	})
}

func newJobsTestStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "memory.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// seedJobsNamespace inserts the namespace directly through the exported write
// transaction; namespace CRUD is a later task.
func seedJobsNamespace(t *testing.T, s *store.Store, namespaceID string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMicro()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO namespaces (id, name, created_at) VALUES (?, ?, ?)`,
			namespaceID, namespaceID, now)
		return err
	})
	if err != nil {
		t.Fatalf("seed namespace %s: %v", namespaceID, err)
	}
}

func jobTestTime() time.Time {
	return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
}

func assertJobTime(t *testing.T, name string, got *time.Time, want time.Time) {
	t.Helper()
	if got == nil {
		t.Errorf("%s = nil, want %v", name, want)
		return
	}
	if got.UnixMicro() != want.UnixMicro() {
		t.Errorf("%s = %v (UnixMicro %d), want %v (UnixMicro %d)", name, got, got.UnixMicro(), want, want.UnixMicro())
	}
}
