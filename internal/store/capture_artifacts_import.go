package store

import (
	"context"
	"database/sql"
	"fmt"
)

// MarkArtifactsMissing clears artifact references after an archive import. The
// .mem archive carries no artifact files, so the rows would point at paths that
// do not exist on this machine. Steps are flagged first, then the rows are
// removed, so the episode lane stops promising "see the output".
func (s *Store) MarkArtifactsMissing(ctx context.Context) (int64, error) {
	if s == nil || s.db == nil {
		return 0, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var removed int64
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
UPDATE run_steps SET artifact_expired = 1
WHERE artifact_id IS NOT NULL AND artifact_id <> ''`); err != nil {
			return fmt.Errorf("store: flag imported artifacts: %w", err)
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM artifacts`)
		if err != nil {
			return fmt.Errorf("store: drop imported artifacts: %w", err)
		}
		removed, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return 0, err
	}
	return removed, nil
}
