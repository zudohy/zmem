package store

import (
	"context"
	"fmt"
	"strings"

	"zmem/internal/domain"
)

// ListFailureNotes returns the newest active tool-error notes in a namespace.
// They are kept out of the FTS projection, so the failures lane is the only way
// they reach context assembly.
func (s *Store) ListFailureNotes(ctx context.Context, namespaceID string, limit int) ([]domain.Atom, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(namespaceID) == "" {
		return nil, fmt.Errorf("%w: namespace is required", domain.ErrMissingNamespace)
	}
	if limit <= 0 || limit > 20 {
		limit = 2
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT`+atomSelectColumns+` FROM memory_atoms
         WHERE namespace_id = ? AND status = 'active' AND predicate = 'tool_error'
         ORDER BY COALESCE(last_seen_at, recorded_at) DESC, id ASC LIMIT ?`, namespaceID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list failure notes: %w", err)
	}
	defer func() { _ = rows.Close() }()

	atoms := make([]domain.Atom, 0, limit)
	for rows.Next() {
		atom, scanErr := scanAtom(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("store: list failure notes: %w", scanErr)
		}
		atoms = append(atoms, atom)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list failure notes: %w", err)
	}
	return atoms, nil
}
