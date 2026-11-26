package store

import (
	"context"
	"fmt"
	"strings"

	"zmem/internal/domain"
	"zmem/internal/segment"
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

// SearchFailureNotes runs the failure-note vertical facet (V3.3 §4): a
// full-text match over the failure_fts shadow restricted to one namespace's
// active notes. It is the only search path failure notes ever reach — the
// main retrieval lanes never see them — and it never crosses namespaces.
// Grant filtering stays with the caller, exactly like the main search.
func (s *Store) SearchFailureNotes(ctx context.Context, namespaceID, query string, limit int) ([]domain.Atom, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	namespaceID = strings.TrimSpace(namespaceID)
	if namespaceID == "" {
		return nil, fmt.Errorf("%w: namespace is required", domain.ErrMissingNamespace)
	}
	tokenized := segment.TokenizeQuery(strings.TrimSpace(query))
	if tokenized == "" {
		return []domain.Atom{}, nil
	}
	if limit <= 0 || limit > 20 {
		limit = 10
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT failure_fts.note_id, bm25(failure_fts) AS score
		   FROM failure_fts
		   JOIN memory_atoms AS a ON a.id = failure_fts.note_id
		  WHERE failure_fts MATCH ?
		    AND a.namespace_id = ?
		    AND a.status = 'active'
		  ORDER BY bm25(failure_fts) ASC, failure_fts.note_id ASC
		  LIMIT ?`,
		tokenized, namespaceID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: search failure notes: %w", err)
	}
	ids := make([]string, 0, limit)
	for rows.Next() {
		var id string
		var score float64
		if err := rows.Scan(&id, &score); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("store: scan failure note id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("store: iterate failure notes: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: close failure note rows: %w", err)
	}

	atoms := make([]domain.Atom, 0, len(ids))
	for _, id := range ids {
		atom, err := s.GetAtom(ctx, id)
		if err != nil {
			return nil, err
		}
		atoms = append(atoms, atom)
	}
	return atoms, nil
}
