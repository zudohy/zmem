package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"zmem/internal/domain"
)

// InvalidateAtom closes one active atom's validity window without deleting
// history: status stays active, valid_to is set, and retrieval SQL (which
// already evaluates validity) stops returning it. An audit event records the
// reason.
func (s *Store) InvalidateAtom(ctx context.Context, id, namespaceID string, validTo time.Time, reason string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: atom.id", domain.ErrMissingID)
	}
	now := time.Now().UTC()
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		atom, err := getAtomTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if namespaceID != "" && atom.NamespaceID != namespaceID {
			return fmt.Errorf("%w: atom=%s", ErrNamespaceMismatch, atom.NamespaceID)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE memory_atoms SET valid_to = ?, updated_at = ? WHERE id = ?`,
			validTo.UTC().UnixMicro(), now.UnixMicro(), id); err != nil {
			return fmt.Errorf("store: invalidate atom %s: %w", id, err)
		}
		return appendMemoryEvent(ctx, tx, id, atom.NamespaceID, domain.MemoryEventUpdated, "system",
			map[string]any{"reason": "contradicted", "detail": reason, "valid_to": validTo.UTC().Format(time.RFC3339)}, now)
	})
}
