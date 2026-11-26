package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"zmem/internal/domain"
)

// DefaultJobMaxAttempts is the retry budget applied to an enqueued job whose
// MaxAttempts is zero.
const DefaultJobMaxAttempts = 3

// Job store errors. Callers match these with errors.Is; domain validation
// errors from domain.Job.Validate are returned unchanged.
var (
	// ErrJobNotFound reports a missing job row.
	ErrJobNotFound = errors.New("store: job not found")
	// ErrJobLeaseLost reports a complete or fail attempt whose claim token no
	// longer owns the row: another worker reclaimed it, the lease expired, or
	// the job left the running state.
	ErrJobLeaseLost = errors.New("store: job lease lost")
	// ErrInvalidJobLease reports a non-positive claim lease.
	ErrInvalidJobLease = errors.New("store: job lease must be positive")
)

// JobFilter scopes ListJobs. A zero value lists every job.
type JobFilter struct {
	NamespaceID string
	Kind        domain.JobKind
	Status      domain.JobStatus
	Limit       int
}

// jobSelectColumns is the column order scanJob expects.
const jobSelectColumns = `
    id, namespace_id, kind, status, idempotency_key, payload, attempts,
    max_attempts, run_after, lease_until, last_error, created_at, updated_at`

// jobInsertSQL inserts every job column the domain carries. Optional columns
// bind NULL; payload is always a JSON object.
const jobInsertSQL = `
INSERT INTO jobs (
    id, namespace_id, kind, status, idempotency_key, payload, attempts,
    max_attempts, run_after, lease_until, last_error, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// EnqueueJob stores a new durable job and returns the stored value. Empty
// Status defaults to pending, MaxAttempts 0 defaults to DefaultJobMaxAttempts,
// and a nil RunAfter defaults to now. CreatedAt/UpdatedAt are always taken from
// now. A non-empty (namespace_id, idempotency_key) pair is unique: enqueueing
// the same key again returns the existing row and inserts nothing. Empty keys
// always insert, matching SQLite's NULL uniqueness semantics.
func (s *Store) EnqueueJob(ctx context.Context, job domain.Job, now time.Time) (domain.Job, error) {
	if s == nil || s.db == nil {
		return domain.Job{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	now = now.UTC()

	if job.Status == "" {
		job.Status = domain.JobPending
	}
	if job.MaxAttempts == 0 {
		job.MaxAttempts = DefaultJobMaxAttempts
	}
	if job.RunAfter == nil {
		runAfter := now
		job.RunAfter = &runAfter
	}
	job.CreatedAt = now
	job.UpdatedAt = now
	if job.Payload == nil {
		job.Payload = map[string]any{}
	}
	if err := job.Validate(); err != nil {
		return domain.Job{}, err
	}
	payload, err := json.Marshal(job.Payload)
	if err != nil {
		return domain.Job{}, fmt.Errorf("store: encode job %s payload: %w", job.ID, err)
	}

	stored := job
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if job.IdempotencyKey != "" {
			existing, err := getJobByKeyTx(ctx, tx, job.NamespaceID, job.IdempotencyKey)
			if err == nil {
				stored = existing
				return nil
			}
			if !errors.Is(err, ErrJobNotFound) {
				return err
			}
		}
		if err := insertJobTx(ctx, tx, job, string(payload)); err != nil {
			return err
		}
		stored = job
		return nil
	})
	if err != nil {
		return domain.Job{}, err
	}
	return stored, nil
}

// GetJob loads one job by id.
func (s *Store) GetJob(ctx context.Context, id string) (domain.Job, error) {
	if s == nil || s.db == nil {
		return domain.Job{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(id) == "" {
		return domain.Job{}, fmt.Errorf("%w: job.id", domain.ErrMissingID)
	}

	row := s.db.QueryRowContext(ctx, `SELECT`+jobSelectColumns+` FROM jobs WHERE id = ?`, id)
	job, err := scanJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Job{}, fmt.Errorf("%w: %s", ErrJobNotFound, id)
	}
	if err != nil {
		return domain.Job{}, fmt.Errorf("store: get job %s: %w", id, err)
	}
	return job, nil
}

// ListJobs returns jobs matching filter, ordered by created_at then id.
func (s *Store) ListJobs(ctx context.Context, filter JobFilter) ([]domain.Job, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	query := `SELECT` + jobSelectColumns + ` FROM jobs WHERE 1 = 1`
	args := make([]any, 0, 4)
	if filter.NamespaceID != "" {
		query += ` AND namespace_id = ?`
		args = append(args, filter.NamespaceID)
	}
	if filter.Kind != "" {
		query += ` AND kind = ?`
		args = append(args, string(filter.Kind))
	}
	if filter.Status != "" {
		query += ` AND status = ?`
		args = append(args, string(filter.Status))
	}
	query += ` ORDER BY created_at ASC, id ASC`
	if filter.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, filter.Limit)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list jobs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	jobs := make([]domain.Job, 0)
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list jobs: %w", err)
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list jobs: %w", err)
	}
	return jobs, nil
}

// ClaimJob leases the oldest claimable job inside one write transaction. A
// pending job is claimable once its run_after (or created_at when NULL) has
// passed; a running job is claimable once its lease_until has passed, which
// is how a killed worker's work is recovered. Kinds optionally restricts the
// claim to specific job kinds (empty means every kind), so a pool of extract
// workers never starves future consolidate workers. Claiming sets running,
// increments attempts, and sets lease_until = now + lease. An expired running
// job that already consumed max_attempts is marked failed with a last_error
// and the search continues to the next candidate. No candidate returns (zero,
// false, nil).
func (s *Store) ClaimJob(ctx context.Context, now time.Time, lease time.Duration, kinds ...domain.JobKind) (domain.Job, bool, error) {
	if s == nil || s.db == nil {
		return domain.Job{}, false, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if lease <= 0 {
		return domain.Job{}, false, fmt.Errorf("%w: %v", ErrInvalidJobLease, lease)
	}
	now = now.UTC()
	leaseUntil := now.Add(lease)

	var claimed domain.Job
	found := false
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		for {
			candidate, err := claimCandidateTx(ctx, tx, now, kinds)
			if err != nil {
				return err
			}
			if candidate == nil {
				return nil
			}
			if candidate.Status == domain.JobRunning && candidate.Attempts >= candidate.MaxAttempts {
				res, err := tx.ExecContext(ctx,
					`UPDATE jobs
					    SET status = 'failed', lease_until = NULL, last_error = ?, updated_at = ?
					  WHERE id = ? AND status = 'running' AND attempts = ?`,
					fmt.Sprintf("lease expired after %d attempts without completion", candidate.Attempts),
					now.UnixMicro(), candidate.ID, candidate.Attempts)
				if err != nil {
					return fmt.Errorf("store: fail expired job %s: %w", candidate.ID, err)
				}
				if _, err := res.RowsAffected(); err != nil {
					return fmt.Errorf("store: fail expired job %s: %w", candidate.ID, err)
				}
				continue
			}

			res, err := tx.ExecContext(ctx,
				`UPDATE jobs
				    SET status = 'running', attempts = attempts + 1, lease_until = ?, updated_at = ?
				  WHERE id = ? AND attempts = ?
				    AND (status = 'pending' OR (status = 'running' AND lease_until < ?))`,
				leaseUntil.UnixMicro(), now.UnixMicro(), candidate.ID, candidate.Attempts, now.UnixMicro())
			if err != nil {
				return fmt.Errorf("store: claim job %s: %w", candidate.ID, err)
			}
			affected, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("store: claim job %s: %w", candidate.ID, err)
			}
			if affected != 1 {
				return fmt.Errorf("store: claim job %s: candidate changed under the write lock", candidate.ID)
			}

			claimed = *candidate
			claimed.Status = domain.JobRunning
			claimed.Attempts = candidate.Attempts + 1
			claimed.LeaseUntil = &leaseUntil
			claimed.UpdatedAt = now
			found = true
			return nil
		}
	})
	if err != nil {
		return domain.Job{}, false, err
	}
	if !found {
		return domain.Job{}, false, nil
	}
	return claimed, true, nil
}

// CompleteJob marks a claimed job done. The caller's job.Attempts is the lease
// token: the update only succeeds while the row is still running with that
// attempt count and an unexpired lease. Otherwise ErrJobLeaseLost is returned;
// a missing row returns ErrJobNotFound.
func (s *Store) CompleteJob(ctx context.Context, job domain.Job, now time.Time) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(job.ID) == "" {
		return fmt.Errorf("%w: job.id", ErrJobNotFound)
	}
	now = now.UTC()

	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE jobs
			    SET status = 'done', lease_until = NULL, updated_at = ?
			  WHERE id = ? AND status = 'running' AND attempts = ?
			    AND lease_until IS NOT NULL AND lease_until >= ?`,
			now.UnixMicro(), job.ID, job.Attempts, now.UnixMicro())
		if err != nil {
			return fmt.Errorf("store: complete job %s: %w", job.ID, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("store: complete job %s: %w", job.ID, err)
		}
		if affected == 1 {
			return nil
		}

		var exists int
		err = tx.QueryRowContext(ctx, `SELECT 1 FROM jobs WHERE id = ?`, job.ID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrJobNotFound, job.ID)
		}
		if err != nil {
			return fmt.Errorf("store: complete job %s: %w", job.ID, err)
		}
		return fmt.Errorf("%w: job %s attempts %d", ErrJobLeaseLost, job.ID, job.Attempts)
	})
}

// FailJob records a handler failure for a claimed job. Like CompleteJob, the
// caller's job.Attempts token and an unexpired lease are required, otherwise
// ErrJobLeaseLost is returned (ErrJobNotFound when the row is gone). The
// reason is always stored as last_error. After max_attempts the job becomes
// failed; before that it returns to pending with run_after = retryAt.
func (s *Store) FailJob(ctx context.Context, job domain.Job, reason string, retryAt time.Time, now time.Time) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(job.ID) == "" {
		return fmt.Errorf("%w: job.id", ErrJobNotFound)
	}
	now = now.UTC()
	if retryAt.IsZero() {
		retryAt = now
	} else {
		retryAt = retryAt.UTC()
	}

	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		current, err := getJobTx(ctx, tx, job.ID)
		if err != nil {
			return err
		}
		if current.Status != domain.JobRunning ||
			current.Attempts != job.Attempts ||
			current.LeaseUntil == nil ||
			current.LeaseUntil.UnixMicro() < now.UnixMicro() {
			return fmt.Errorf("%w: job %s attempts %d", ErrJobLeaseLost, job.ID, job.Attempts)
		}

		var (
			query string
			args  []any
		)
		if current.Attempts >= current.MaxAttempts {
			query = `UPDATE jobs
			            SET status = 'failed', lease_until = NULL, last_error = ?, updated_at = ?
			          WHERE id = ? AND status = 'running' AND attempts = ?`
			args = []any{reason, now.UnixMicro(), job.ID, job.Attempts}
		} else {
			query = `UPDATE jobs
			            SET status = 'pending', run_after = ?, lease_until = NULL, last_error = ?, updated_at = ?
			          WHERE id = ? AND status = 'running' AND attempts = ?`
			args = []any{retryAt.UnixMicro(), reason, now.UnixMicro(), job.ID, job.Attempts}
		}
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("store: fail job %s: %w", job.ID, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("store: fail job %s: %w", job.ID, err)
		}
		if affected != 1 {
			return fmt.Errorf("%w: job %s attempts %d", ErrJobLeaseLost, job.ID, job.Attempts)
		}
		return nil
	})
}

// ResetJob returns one failed job to the pending queue with a clean attempt
// budget, preserving its idempotency key so a replay can never duplicate the
// work. A job that is not failed is left untouched.
func (s *Store) ResetJob(ctx context.Context, id string, now time.Time) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: job.id", ErrJobNotFound)
	}
	now = now.UTC()
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE jobs
			    SET status = 'pending', attempts = 0, lease_until = NULL,
			        last_error = '', run_after = ?, updated_at = ?
			  WHERE id = ? AND status = 'failed'`,
			now.UnixMicro(), now.UnixMicro(), id)
		if err != nil {
			return fmt.Errorf("store: reset job %s: %w", id, err)
		}
		if affected, _ := res.RowsAffected(); affected != 1 {
			return fmt.Errorf("store: job %s is not failed, leaving it alone", id)
		}
		return nil
	})
}

// transaction. The ordering is deterministic: earliest availability first,
// then creation time, then id. Kinds restricts the claim (empty = all kinds).
// A nil result means no candidate.
func claimCandidateTx(ctx context.Context, tx *sql.Tx, now time.Time, kinds []domain.JobKind) (*domain.Job, error) {
	query := `SELECT` + jobSelectColumns + `
	   FROM jobs
	  WHERE (status = 'pending' AND COALESCE(run_after, created_at) <= ?)
	     OR (status = 'running' AND lease_until IS NOT NULL AND lease_until < ?)`
	args := []any{now.UnixMicro(), now.UnixMicro()}
	if len(kinds) > 0 {
		query += ` AND kind IN (`
		for i, kind := range kinds {
			if i > 0 {
				query += `,`
			}
			query += `?`
			args = append(args, string(kind))
		}
		query += `)`
	}
	query += ` ORDER BY COALESCE(run_after, created_at) ASC, created_at ASC, id ASC LIMIT 1`
	row := tx.QueryRowContext(ctx, query, args...)
	job, err := scanJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: select claimable job: %w", err)
	}
	return &job, nil
}

// insertJobTx writes one fully defaulted, validated job inside an existing
// write transaction.
func insertJobTx(ctx context.Context, tx *sql.Tx, job domain.Job, payload string) error {
	_, err := tx.ExecContext(ctx, jobInsertSQL,
		job.ID,
		job.NamespaceID,
		string(job.Kind),
		string(job.Status),
		nullString(job.IdempotencyKey),
		payload,
		job.Attempts,
		job.MaxAttempts,
		timePtrMicros(job.RunAfter),
		timePtrMicros(job.LeaseUntil),
		job.LastError,
		job.CreatedAt.UnixMicro(),
		job.UpdatedAt.UnixMicro(),
	)
	if err != nil {
		return fmt.Errorf("store: insert job %s: %w", job.ID, err)
	}
	return nil
}

// getJobTx loads one job through the caller's transaction.
func getJobTx(ctx context.Context, tx *sql.Tx, id string) (domain.Job, error) {
	row := tx.QueryRowContext(ctx, `SELECT`+jobSelectColumns+` FROM jobs WHERE id = ?`, id)
	job, err := scanJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Job{}, fmt.Errorf("%w: %s", ErrJobNotFound, id)
	}
	if err != nil {
		return domain.Job{}, fmt.Errorf("store: get job %s: %w", id, err)
	}
	return job, nil
}

// getJobByKeyTx loads the job owning an idempotency key in one namespace.
func getJobByKeyTx(ctx context.Context, tx *sql.Tx, namespaceID, key string) (domain.Job, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT`+jobSelectColumns+` FROM jobs WHERE namespace_id = ? AND idempotency_key = ?`,
		namespaceID, key)
	job, err := scanJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Job{}, fmt.Errorf("%w: namespace=%s key=%s", ErrJobNotFound, namespaceID, key)
	}
	if err != nil {
		return domain.Job{}, fmt.Errorf("store: get job by key %q: %w", key, err)
	}
	return job, nil
}

// scanJob maps one jobs row into the domain value. Optional timestamps decode
// to nil pointers; the payload must be a JSON object.
func scanJob(row rowScanner) (domain.Job, error) {
	var (
		job                  domain.Job
		kind, status         string
		idempotencyKey       sql.NullString
		payload              string
		runAfter, leaseUntil sql.NullInt64
		createdAt, updatedAt int64
	)

	err := row.Scan(
		&job.ID,
		&job.NamespaceID,
		&kind,
		&status,
		&idempotencyKey,
		&payload,
		&job.Attempts,
		&job.MaxAttempts,
		&runAfter,
		&leaseUntil,
		&job.LastError,
		&createdAt,
		&updatedAt,
	)
	if err != nil {
		return domain.Job{}, err
	}

	job.Kind = domain.JobKind(kind)
	job.Status = domain.JobStatus(status)
	job.IdempotencyKey = idempotencyKey.String
	if payload != "" {
		if err := json.Unmarshal([]byte(payload), &job.Payload); err != nil {
			return domain.Job{}, fmt.Errorf("store: decode job %s payload: %w", job.ID, err)
		}
	}
	job.RunAfter = nullableTime(runAfter)
	job.LeaseUntil = nullableTime(leaseUntil)
	job.CreatedAt = time.UnixMicro(createdAt).UTC()
	job.UpdatedAt = time.UnixMicro(updatedAt).UTC()
	return job, nil
}
