package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"zmem/internal/domain"
)

// storedCaptureStatColumns is the column order scanCaptureStat expects.
const storedCaptureStatColumns = `
    namespace_id, hook, day, received, accepted, rejected, dropped, avg_bytes`

// BumpCaptureStat adds one increment to the per-hook daily counters. avg_bytes is
// the last non-zero observation, not a running mean, so a burst of tiny events
// cannot hide one large payload.
func (s *Store) BumpCaptureStat(ctx context.Context, delta domain.CaptureStat) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(delta.NamespaceID) == "" {
		return fmt.Errorf("%w: capture_stat.namespace_id", domain.ErrMissingNamespace)
	}
	if strings.TrimSpace(delta.Hook) == "" {
		return fmt.Errorf("%w: capture_stat.hook", domain.ErrMissingField)
	}
	if len(delta.Day) != 10 {
		return fmt.Errorf("%w: capture_stat.day", domain.ErrInvalidValidity)
	}

	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx, `
INSERT INTO capture_stats (namespace_id, hook, day, received, accepted, rejected, dropped, avg_bytes)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(namespace_id, hook, day) DO UPDATE SET
    received  = received + excluded.received,
    accepted  = accepted + excluded.accepted,
    rejected  = rejected + excluded.rejected,
    dropped   = dropped + excluded.dropped,
    avg_bytes = CASE WHEN excluded.avg_bytes > 0 THEN excluded.avg_bytes ELSE avg_bytes END`,
			delta.NamespaceID, delta.Hook, delta.Day,
			delta.Received, delta.Accepted, delta.Rejected, delta.Dropped, delta.AvgBytes)
		if execErr != nil {
			return fmt.Errorf("store: bump capture stat %s/%s/%s: %w",
				delta.NamespaceID, delta.Hook, delta.Day, execErr)
		}
		return nil
	})
}

// ListCaptureStats returns every counter row for one namespace.
func (s *Store) ListCaptureStats(ctx context.Context, namespaceID string) ([]domain.CaptureStat, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(namespaceID) == "" {
		return nil, fmt.Errorf("%w: capture_stat.namespace_id", domain.ErrMissingNamespace)
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT`+storedCaptureStatColumns+` FROM capture_stats
         WHERE namespace_id = ? ORDER BY day DESC, hook ASC`, namespaceID)
	if err != nil {
		return nil, fmt.Errorf("store: list capture stats: %w", err)
	}
	defer func() { _ = rows.Close() }()

	stats := make([]domain.CaptureStat, 0)
	for rows.Next() {
		stat, scanErr := scanCaptureStat(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("store: list capture stats: %w", scanErr)
		}
		stats = append(stats, stat)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list capture stats: %w", err)
	}
	return stats, nil
}

// scanCaptureStat maps one capture_stats row into the domain value.
func scanCaptureStat(row rowScanner) (domain.CaptureStat, error) {
	var stat domain.CaptureStat
	if err := row.Scan(
		&stat.NamespaceID, &stat.Hook, &stat.Day, &stat.Received,
		&stat.Accepted, &stat.Rejected, &stat.Dropped, &stat.AvgBytes,
	); err != nil {
		return domain.CaptureStat{}, err
	}
	return stat, nil
}
