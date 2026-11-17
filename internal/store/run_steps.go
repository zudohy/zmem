package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"zmem/internal/domain"
)

// storedRunStepColumns is the column order scanRunStep expects.
const storedRunStepColumns = `
    run_id, seq, started_at, call_id, batch_id, kind, tool, status,
    COALESCE(event_id, ''), COALESCE(artifact_id, ''), artifact_expired,
    attempt, exit_code, cwd, prev_step_seq, summary`

// AppendRunStep inserts one step. A zero Seq is assigned as MAX(seq)+1 inside the
// same transaction. Ordering by callers is by (started_at, call_id), never Seq.
func (s *Store) AppendRunStep(ctx context.Context, step domain.RunStep) (domain.RunStep, error) {
	if s == nil || s.db == nil {
		return domain.RunStep{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := step.Validate(); err != nil {
		return domain.RunStep{}, err
	}

	var stored domain.RunStep
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		seq := step.Seq
		if seq <= 0 {
			if err := tx.QueryRowContext(ctx,
				`SELECT COALESCE(MAX(seq), 0) + 1 FROM run_steps WHERE run_id = ?`,
				step.RunID).Scan(&seq); err != nil {
				return fmt.Errorf("store: next run step seq: %w", err)
			}
		}
		_, execErr := tx.ExecContext(ctx, `
INSERT INTO run_steps (run_id, seq, started_at, call_id, batch_id, kind, tool, status,
                       event_id, artifact_id, artifact_expired, attempt, exit_code, cwd, prev_step_seq, summary)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			step.RunID, seq, step.StartedAt.UnixMicro(), step.CallID, step.BatchID,
			string(step.Kind), step.Tool, string(step.Status),
			nullString(step.EventID), nullString(step.ArtifactID), boolInt(step.ArtifactExpired),
			step.Attempt, nullInt(step.ExitCode), step.Cwd, nullInt64(step.PrevStepSeq), step.Summary)
		if execErr != nil {
			return fmt.Errorf("store: append run step %s/%d: %w", step.RunID, seq, execErr)
		}
		row := tx.QueryRowContext(ctx,
			`SELECT`+storedRunStepColumns+` FROM run_steps WHERE run_id = ? AND seq = ?`,
			step.RunID, seq)
		loaded, loadErr := scanRunStep(row)
		if loadErr != nil {
			return loadErr
		}
		stored = loaded
		return nil
	})
	if err != nil {
		return domain.RunStep{}, err
	}
	return stored, nil
}

// ListRunSteps returns a run's steps in execution order.
func (s *Store) ListRunSteps(ctx context.Context, runID string) ([]domain.RunStep, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(runID) == "" {
		return nil, fmt.Errorf("%w: run_step.run_id", domain.ErrMissingID)
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT`+storedRunStepColumns+` FROM run_steps WHERE run_id = ?
         ORDER BY started_at ASC, call_id ASC, seq ASC`, runID)
	if err != nil {
		return nil, fmt.Errorf("store: list run steps %s: %w", runID, err)
	}
	defer func() { _ = rows.Close() }()

	steps := make([]domain.RunStep, 0)
	for rows.Next() {
		step, scanErr := scanRunStep(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("store: list run steps %s: %w", runID, scanErr)
		}
		steps = append(steps, step)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list run steps %s: %w", runID, err)
	}
	return steps, nil
}

// scanRunStep maps one run_steps row into the domain value.
func scanRunStep(row rowScanner) (domain.RunStep, error) {
	var (
		step      domain.RunStep
		startedAt int64
		kind      string
		status    string
		expired   int64
		exitCode  sql.NullInt64
		prevStep  sql.NullInt64
	)
	if err := row.Scan(
		&step.RunID, &step.Seq, &startedAt, &step.CallID, &step.BatchID,
		&kind, &step.Tool, &status, &step.EventID, &step.ArtifactID,
		&expired, &step.Attempt, &exitCode, &step.Cwd, &prevStep, &step.Summary,
	); err != nil {
		return domain.RunStep{}, err
	}
	step.StartedAt = time.UnixMicro(startedAt).UTC()
	step.Kind = domain.StepKind(kind)
	step.Status = domain.StepStatus(status)
	step.ArtifactExpired = expired != 0
	if exitCode.Valid {
		value := int(exitCode.Int64)
		step.ExitCode = &value
	}
	if prevStep.Valid {
		value := prevStep.Int64
		step.PrevStepSeq = &value
	}
	return step, nil
}

// nullInt converts a nullable int pointer into a driver value.
func nullInt(value *int) any {
	if value == nil {
		return nil
	}
	return *value
}

// nullInt64 converts a nullable int64 pointer into a driver value.
func nullInt64(value *int64) any {
	if value == nil {
		return nil
	}
	return *value
}
