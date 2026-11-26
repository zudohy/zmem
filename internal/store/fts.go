package store

import (
	"context"
	"database/sql"
	"fmt"

	"zmem/internal/segment"
)

func tokenize(text string) string {
	return segment.Tokenize(text)
}

// indexAtomFTS writes the FTS projection row for one active atom. It runs inside
// the caller's WithWriteTx transaction, so an atom row and its index entry
// commit or roll back together. Re-indexing the same id replaces its row.
func indexAtomFTS(ctx context.Context, tx *sql.Tx, id, text string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE memory_id = ?`, id); err != nil {
		return fmt.Errorf("store: clear fts row for atom %s: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_fts (memory_id, text_tokens) VALUES (?, ?)`,
		id, tokenize(text)); err != nil {
		return fmt.Errorf("store: index atom %s: %w", id, err)
	}
	return nil
}

// unindexAtomFTS removes an atom from the FTS projection inside the caller's
// write transaction. Removing a row that is not indexed is a no-op.
func unindexAtomFTS(ctx context.Context, tx *sql.Tx, id string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE memory_id = ?`, id); err != nil {
		return fmt.Errorf("store: unindex atom %s: %w", id, err)
	}
	return nil
}

// RebuildFTS clears both FTS projections and re-indexes every active atom in
// one write transaction: regular atoms into memory_fts, failure notes into
// the failure_fts shadow (V3.3 §4). It is idempotent and repairs an empty or
// corrupted projection; it never includes superseded, deleted, expired, or
// candidate atoms, and the noindex split keeps failure notes out of the main
// projection so a recurring log line cannot dilute fact recall.
func (s *Store) RebuildFTS(ctx context.Context) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts`); err != nil {
			return fmt.Errorf("store: clear fts index: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM failure_fts`); err != nil {
			return fmt.Errorf("store: clear failure index: %w", err)
		}
		rows, err := tx.QueryContext(ctx,
			`SELECT id, text, noindex FROM memory_atoms WHERE status = 'active' ORDER BY id`)
		if err != nil {
			return fmt.Errorf("store: list active atoms for fts rebuild: %w", err)
		}
		type activeAtom struct {
			id      string
			text    string
			noindex bool
		}
		active := make([]activeAtom, 0)
		for rows.Next() {
			var atom activeAtom
			if err := rows.Scan(&atom.id, &atom.text, &atom.noindex); err != nil {
				_ = rows.Close()
				return fmt.Errorf("store: scan active atom for fts rebuild: %w", err)
			}
			active = append(active, atom)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("store: iterate active atoms for fts rebuild: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("store: close active atom rows for fts rebuild: %w", err)
		}
		for _, atom := range active {
			if atom.noindex {
				if err := indexFailureFTS(ctx, tx, atom.id, atom.text); err != nil {
					return err
				}
				continue
			}
			if err := indexAtomFTS(ctx, tx, atom.id, atom.text); err != nil {
				return err
			}
		}
		return nil
	})
}

// indexFailureFTS writes the failure-note shadow row. It replaces any existing
// row for the note, so a rebuild or restore cannot duplicate entries.
func indexFailureFTS(ctx context.Context, tx *sql.Tx, id, text string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM failure_fts WHERE note_id = ?`, id); err != nil {
		return fmt.Errorf("store: clear failure row for %s: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO failure_fts (note_id, text_tokens) VALUES (?, ?)`,
		id, tokenize(text)); err != nil {
		return fmt.Errorf("store: index failure note %s: %w", id, err)
	}
	return nil
}
