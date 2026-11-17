package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"zmem/internal/domain"
)

var (
	// ErrRunNotFound reports a missing runs row.
	ErrRunNotFound = errors.New("store: run not found")
	// ErrRunConflict reports a run that is no longer open.
	ErrRunConflict = errors.New("store: run is already closed")
)

// storedRunColumns is the column order scanRun expects.
const storedRunColumns = `
    id, session_id, namespace_id, owner_agent, goal, status, COALESCE(closed_by, ''),
    transcript_ref, vcs_ref, started_at, ended_at, COALESCE(summary_atom, '')`

// RunFilter narrows ListRuns. Zero values mean "no constraint"; Limit 0 uses the
// package default.
type RunFilter struct {
	SessionID string
	Status    domain.RunStatus
	Limit     int
}

// CreateRun inserts one run and returns the stored row.
func (s *Store) CreateRun(ctx context.Context, run domain.Run) (domain.Run, error) {
	if s == nil || s.db == nil {
		return domain.Run{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := run.Validate(); err != nil {
		return domain.Run{}, err
	}

	var stored domain.Run
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx, `
INSERT INTO runs (id, session_id, namespace_id, owner_agent, goal, status, closed_by,
                  transcript_ref, vcs_ref, started_at, ended_at, summary_atom)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			run.ID, run.SessionID, run.NamespaceID, run.OwnerAgent, run.Goal, string(run.Status),
			nullString(string(run.ClosedBy)), run.TranscriptRef, run.VCSRef,
			run.StartedAt.UnixMicro(), nullTimeMicros(run.EndedAt), nullString(run.SummaryAtom))
		if execErr != nil {
			return fmt.Errorf("store: create run %s: %w", run.ID, execErr)
		}
		loaded, loadErr := getRunTx(ctx, tx, run.ID)
		if loadErr != nil {
			return loadErr
		}
		stored = loaded
		return nil
	})
	if err != nil {
		return domain.Run{}, err
	}
	return stored, nil
}

// GetRun loads one run by id.
func (s *Store) GetRun(ctx context.Context, id string) (domain.Run, error) {
	if s == nil || s.db == nil {
		return domain.Run{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(id) == "" {
		return domain.Run{}, fmt.Errorf("%w: run.id", domain.ErrMissingID)
	}
	row := s.db.QueryRowContext(ctx, `SELECT`+storedRunColumns+` FROM runs WHERE id = ?`, id)
	run, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Run{}, fmt.Errorf("%w: %s", ErrRunNotFound, id)
	}
	if err != nil {
		return domain.Run{}, fmt.Errorf("store: get run %s: %w", id, err)
	}
	return run, nil
}

// CloseRun finishes a run. The status and closure reason are validated; a
// timeout or prompt rollover leaves summaryAtom empty because no retro may be
// generated from a truncated trajectory.
func (s *Store) CloseRun(ctx context.Context, id string, status domain.RunStatus, closedBy domain.ClosedBy, endedAt time.Time, summaryAtom string) (domain.Run, error) {
	if s == nil || s.db == nil {
		return domain.Run{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(id) == "" {
		return domain.Run{}, fmt.Errorf("%w: run.id", domain.ErrMissingID)
	}
	if !status.Valid() {
		return domain.Run{}, fmt.Errorf("%w: run.status", domain.ErrInvalidRunStatus)
	}
	if !closedBy.Valid() {
		return domain.Run{}, fmt.Errorf("%w: run.closed_by", domain.ErrInvalidClosedBy)
	}
	if endedAt.IsZero() {
		return domain.Run{}, fmt.Errorf("%w: run.ended_at", domain.ErrMissingRecordedAt)
	}
	if summaryAtom != "" && !closedBy.GeneratesRetro() {
		return domain.Run{}, fmt.Errorf("%w: closed_by=%s may not carry a retro", domain.ErrInvalidClosedBy, closedBy)
	}

	var stored domain.Run
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, execErr := tx.ExecContext(ctx, `
UPDATE runs SET status = ?, closed_by = ?, ended_at = ?, summary_atom = ?
WHERE id = ? AND status = ?`,
			string(status), string(closedBy), endedAt.UnixMicro(), nullString(summaryAtom),
			id, string(domain.RunOpen))
		if execErr != nil {
			return fmt.Errorf("store: close run %s: %w", id, execErr)
		}
		affected, affErr := res.RowsAffected()
		if affErr != nil {
			return fmt.Errorf("store: close run %s: %w", id, affErr)
		}
		if affected == 0 {
			if _, loadErr := getRunTx(ctx, tx, id); loadErr != nil {
				return loadErr
			}
			return fmt.Errorf("%w: %s is already closed", ErrRunConflict, id)
		}
		loaded, loadErr := getRunTx(ctx, tx, id)
		if loadErr != nil {
			return loadErr
		}
		stored = loaded
		return nil
	})
	if err != nil {
		return domain.Run{}, err
	}
	return stored, nil
}

// ListRuns returns runs matching the filter, newest first.
func (s *Store) ListRuns(ctx context.Context, filter RunFilter) ([]domain.Run, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	limit := filter.Limit
	if limit <= 0 || limit > 1000 {
		limit = 100
	}

	query := `SELECT` + storedRunColumns + ` FROM runs WHERE 1 = 1`
	args := make([]any, 0, 3)
	if session := strings.TrimSpace(filter.SessionID); session != "" {
		query += ` AND session_id = ?`
		args = append(args, session)
	}
	if filter.Status != "" {
		query += ` AND status = ?`
		args = append(args, string(filter.Status))
	}
	query += ` ORDER BY started_at DESC, id ASC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list runs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	runs := make([]domain.Run, 0)
	for rows.Next() {
		run, scanErr := scanRun(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("store: list runs: %w", scanErr)
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list runs: %w", err)
	}
	return runs, nil
}

// FindOpenRun returns the newest open run for a session in a namespace.
func (s *Store) FindOpenRun(ctx context.Context, sessionID, namespaceID string) (domain.Run, bool, error) {
	if s == nil || s.db == nil {
		return domain.Run{}, false, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return domain.Run{}, false, nil
	}
	query := `SELECT` + storedRunColumns + ` FROM runs
         WHERE session_id = ? AND status = ?`
	args := []any{sessionID, string(domain.RunOpen)}
	if namespace := strings.TrimSpace(namespaceID); namespace != "" {
		query += ` AND namespace_id = ?`
		args = append(args, namespace)
	}
	query += ` ORDER BY started_at DESC LIMIT 1`

	run, err := scanRun(s.db.QueryRowContext(ctx, query, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Run{}, false, nil
	}
	if err != nil {
		return domain.Run{}, false, fmt.Errorf("store: find open run: %w", err)
	}
	return run, true, nil
}

// AttachSourceEventRun records which run an event belongs to.
func (s *Store) AttachSourceEventRun(ctx context.Context, eventID, runID string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(eventID) == "" {
		return fmt.Errorf("%w: source_event.id", domain.ErrMissingID)
	}
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE source_events SET run_id = ? WHERE id = ?`, strings.TrimSpace(runID), eventID); err != nil {
			return fmt.Errorf("store: attach source event %s to run %s: %w", eventID, runID, err)
		}
		return nil
	})
}

// getRunTx loads one run inside an open write transaction.
func getRunTx(ctx context.Context, tx *sql.Tx, id string) (domain.Run, error) {
	row := tx.QueryRowContext(ctx, `SELECT`+storedRunColumns+` FROM runs WHERE id = ?`, id)
	run, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Run{}, fmt.Errorf("%w: %s", ErrRunNotFound, id)
	}
	if err != nil {
		return domain.Run{}, fmt.Errorf("store: get run %s: %w", id, err)
	}
	return run, nil
}

// scanRun maps one runs row into the domain value.
func scanRun(row rowScanner) (domain.Run, error) {
	var (
		run         domain.Run
		status      string
		closedBy    string
		startedAt   int64
		endedAt     sql.NullInt64
		summaryAtom string
	)
	if err := row.Scan(
		&run.ID, &run.SessionID, &run.NamespaceID, &run.OwnerAgent, &run.Goal,
		&status, &closedBy, &run.TranscriptRef, &run.VCSRef,
		&startedAt, &endedAt, &summaryAtom,
	); err != nil {
		return domain.Run{}, err
	}
	run.Status = domain.RunStatus(status)
	run.ClosedBy = domain.ClosedBy(closedBy)
	run.StartedAt = time.UnixMicro(startedAt).UTC()
	if endedAt.Valid {
		converted := time.UnixMicro(endedAt.Int64).UTC()
		run.EndedAt = &converted
	}
	run.SummaryAtom = summaryAtom
	return run, nil
}

// nullTimeMicros converts a nullable time to its microsecond representation.
func nullTimeMicros(value *time.Time) any {
	if value == nil || value.IsZero() {
		return nil
	}
	return value.UnixMicro()
}
