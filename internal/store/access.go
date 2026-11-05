package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"memory-core/internal/domain"
)

// RecordAccess records one retrieval access for every atom in atomIDs in a
// single write transaction. Each atom gets its access_count incremented,
// last_accessed set to at in UTC microseconds, updated_at advanced, and an
// accessed memory event with actor as the audit subject. A missing atom fails
// the whole call with ErrAtomNotFound and rolls back every earlier update.
//
// RecordAccess never writes a decay multiplier, score, text, claim, or status;
// only access statistics and the audit event change.
func (s *Store) RecordAccess(ctx context.Context, atomIDs []string, actor string, at time.Time) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if len(atomIDs) == 0 {
		return nil
	}

	accessedAt := at.UTC()
	micros := accessedAt.UnixMicro()

	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		for _, atomID := range atomIDs {
			current, err := getAtomTx(ctx, tx, atomID)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE memory_atoms
				    SET access_count = access_count + 1, last_accessed = ?, updated_at = ?
				  WHERE id = ?`,
				micros, micros, atomID); err != nil {
				return fmt.Errorf("store: record access for atom %s: %w", atomID, err)
			}
			if err := appendMemoryEvent(ctx, tx, atomID, current.NamespaceID, domain.MemoryEventAccessed, actor, nil, accessedAt); err != nil {
				return err
			}
		}
		return nil
	})
}
