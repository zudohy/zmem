package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// CapturePrunePolicy holds the per-layer retention windows. Zero values fall
// back to the documented defaults.
type CapturePrunePolicy struct {
	MessageTTL time.Duration // default 30 days
	ToolTTL    time.Duration // default 90 days
	StepTTL    time.Duration // default 90 days
	RunTTL     time.Duration // default 90 days
	Now        time.Time
}

// CapturePruneResult counts the rows removed per layer.
type CapturePruneResult struct {
	Messages int64
	Tools    int64
	Steps    int64
	Runs     int64
	// Bodies counts tool-result payloads cleared by the body TTL.
	Bodies int64
}

// PruneCapture deletes process data past its retention window. Facts are never
// touched here: atom lifecycle belongs to prune/purge and decay. Deleting a run
// cascades its steps, so steps are deleted first to keep the counts meaningful.
func (s *Store) PruneCapture(ctx context.Context, policy CapturePrunePolicy) (CapturePruneResult, error) {
	if s == nil || s.db == nil {
		return CapturePruneResult{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	now := policy.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	messageTTL := policy.MessageTTL
	if messageTTL <= 0 {
		messageTTL = 30 * 24 * time.Hour
	}
	toolTTL := policy.ToolTTL
	if toolTTL <= 0 {
		toolTTL = 90 * 24 * time.Hour
	}
	stepTTL := policy.StepTTL
	if stepTTL <= 0 {
		stepTTL = 90 * 24 * time.Hour
	}
	runTTL := policy.RunTTL
	if runTTL <= 0 {
		runTTL = 90 * 24 * time.Hour
	}

	var result CapturePruneResult
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		messageCutoff := now.Add(-messageTTL).UnixMicro()
		toolCutoff := now.Add(-toolTTL).UnixMicro()
		stepCutoff := now.Add(-stepTTL).UnixMicro()
		runCutoff := now.Add(-runTTL).UnixMicro()

		res, err := tx.ExecContext(ctx,
			`DELETE FROM source_events WHERE type = 'message' AND recorded_at < ?`, messageCutoff)
		if err != nil {
			return fmt.Errorf("store: prune message events: %w", err)
		}
		result.Messages, _ = res.RowsAffected()

		res, err = tx.ExecContext(ctx,
			`DELETE FROM source_events WHERE type IN ('tool', 'file', 'api') AND recorded_at < ?`, toolCutoff)
		if err != nil {
			return fmt.Errorf("store: prune tool events: %w", err)
		}
		result.Tools, _ = res.RowsAffected()

		res, err = tx.ExecContext(ctx,
			`DELETE FROM run_steps WHERE started_at < ?`, stepCutoff)
		if err != nil {
			return fmt.Errorf("store: prune run steps: %w", err)
		}
		result.Steps, _ = res.RowsAffected()

		// Successful bodies live 7 days; failure bodies 30, so the stack trace can
		// still explain a regression found later.
		res, err = tx.ExecContext(ctx, `
UPDATE source_events SET body = '', body_expired = 1
WHERE body <> '' AND type = 'tool'
  AND COALESCE(json_extract(metadata, '$.status'), '') <> 'error'
  AND recorded_at < ?`, now.Add(-7*24*time.Hour).UnixMicro())
		if err != nil {
			return fmt.Errorf("store: expire success bodies: %w", err)
		}
		cleared, _ := res.RowsAffected()

		res, err = tx.ExecContext(ctx, `
UPDATE source_events SET body = '', body_expired = 1
WHERE body <> '' AND type = 'tool'
  AND COALESCE(json_extract(metadata, '$.status'), '') = 'error'
  AND recorded_at < ?`, now.Add(-30*24*time.Hour).UnixMicro())
		if err != nil {
			return fmt.Errorf("store: expire failure bodies: %w", err)
		}
		failureCleared, _ := res.RowsAffected()
		result.Bodies = cleared + failureCleared

		res, err = tx.ExecContext(ctx,
			`DELETE FROM runs WHERE status <> 'open' AND COALESCE(ended_at, started_at) < ?`, runCutoff)
		if err != nil {
			return fmt.Errorf("store: prune runs: %w", err)
		}
		result.Runs, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return CapturePruneResult{}, err
	}
	return result, nil
}
