package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"zmem/internal/domain"
)

// FailureSlotKey derives the stable slot for one recurring failure:
// namespace + tool + normalised error text. The same failure on a different
// tool, or with different text, gets its own row.
func FailureSlotKey(namespaceID, tool, errorText string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		strings.ToLower(strings.TrimSpace(tool)),
		strings.ToLower(strings.Join(strings.Fields(errorText), " ")),
	}, "|")))
	return "tool_error|" + hex.EncodeToString(sum[:16])
}

// FailureNoteResult reports the aggregated note produced for a failure.
type FailureNoteResult struct {
	AtomID          string
	OccurrenceCount int64
	Created         bool
}

// UpsertFailureNote aggregates one failure into a single active note atom. A
// matching slot bumps occurrence_count and last_seen_at instead of inserting a
// second row, and the note is deliberately kept out of the FTS projection so a
// recurring log line cannot dilute fact recall.
func (s *Store) UpsertFailureNote(ctx context.Context, atom domain.Atom, slotKey string) (FailureNoteResult, error) {
	if s == nil || s.db == nil {
		return FailureNoteResult{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	slotKey = strings.TrimSpace(slotKey)
	if slotKey == "" {
		return FailureNoteResult{}, fmt.Errorf("%w: failure slot", domain.ErrMissingField)
	}
	if atom.RecordedAt.IsZero() {
		atom.RecordedAt = time.Now().UTC()
	}
	nowMicros := atom.RecordedAt.UnixMicro()

	var existingID string
	var count int64
	err := s.db.QueryRowContext(ctx, `
SELECT id, occurrence_count FROM memory_atoms
WHERE namespace_id = ? AND single_slot = ? AND status = 'active'`,
		atom.NamespaceID, slotKey).Scan(&existingID, &count)
	if err == nil {
		bumped, bumpErr := s.bumpFailure(ctx, existingID, nowMicros)
		if bumpErr != nil {
			return FailureNoteResult{}, bumpErr
		}
		return FailureNoteResult{AtomID: existingID, OccurrenceCount: bumped, Created: false}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return FailureNoteResult{}, fmt.Errorf("store: find failure note: %w", err)
	}

	commit, commitErr := s.CommitAtom(ctx, atom)
	if commitErr != nil {
		return FailureNoteResult{}, commitErr
	}
	stored := commit.Atom.ID
	markErr := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, execErr := tx.ExecContext(ctx, `
UPDATE memory_atoms
SET single_slot = ?, occurrence_count = 1, last_seen_at = ?, noindex = 1, updated_at = ?
WHERE id = ?`,
			slotKey, nowMicros, nowMicros, stored); execErr != nil {
			return fmt.Errorf("store: mark failure note %s: %w", stored, execErr)
		}
		if _, execErr := tx.ExecContext(ctx,
			`DELETE FROM memory_fts WHERE memory_id = ?`, stored); execErr != nil {
			return fmt.Errorf("store: unindex failure note %s: %w", stored, execErr)
		}
		// The shadow index (V3.3 §4) is maintained in the same transaction so
		// a note and its searchable copy can never diverge.
		if _, execErr := tx.ExecContext(ctx,
			`INSERT INTO failure_fts (note_id, text_tokens) VALUES (?, ?)`,
			stored, tokenize(atom.Text)); execErr != nil {
			return fmt.Errorf("store: index failure note %s: %w", stored, execErr)
		}
		return nil
	})
	if markErr != nil {
		return FailureNoteResult{}, markErr
	}
	return FailureNoteResult{AtomID: stored, OccurrenceCount: 1, Created: true}, nil
}

// bumpFailure increments one existing failure note and returns the new count.
func (s *Store) bumpFailure(ctx context.Context, id string, nowMicros int64) (int64, error) {
	var count int64
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, execErr := tx.ExecContext(ctx, `
UPDATE memory_atoms
SET occurrence_count = occurrence_count + 1, last_seen_at = ?, updated_at = ?
WHERE id = ?`, nowMicros, nowMicros, id); execErr != nil {
			return fmt.Errorf("store: bump failure note %s: %w", id, execErr)
		}
		return tx.QueryRowContext(ctx,
			`SELECT occurrence_count FROM memory_atoms WHERE id = ?`, id).Scan(&count)
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

// OccurrenceOf reports how many times a failure note has recurred.
func (s *Store) OccurrenceOf(ctx context.Context, id string) (int64, error) {
	if s == nil || s.db == nil {
		return 0, fmt.Errorf("store: store is not open")
	}
	var count int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT occurrence_count FROM memory_atoms WHERE id = ?`, id).Scan(&count); err != nil {
		return 0, fmt.Errorf("store: occurrence of %s: %w", id, err)
	}
	return count, nil
}
