package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// AtomSharedWith reports whether one atom is currently shared with one agent
// (V3.3 §1): a grants row must exist for the pair and must not have expired.
func (s *Store) AtomSharedWith(ctx context.Context, atomID, agentID string, at time.Time) (bool, error) {
	if s == nil || s.db == nil {
		return false, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	atomID = strings.TrimSpace(atomID)
	agentID = strings.TrimSpace(agentID)
	if atomID == "" || agentID == "" {
		return false, nil
	}
	var count int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM shares
		  WHERE atom_id = ?
		    AND granted_to_agent = ?
		    AND (expires_at IS NULL OR expires_at > ?)`,
		atomID, agentID, at.UTC().UnixMicro()).Scan(&count); err != nil {
		return false, fmt.Errorf("store: check share for atom %s: %w", atomID, err)
	}
	return count > 0, nil
}

// ListGrantedNamespaces returns the distinct namespaces holding at least one
// unexpired grant for one agent (V3.3 §1), ordered by namespace id. The
// agent's own namespace is not special-cased: the caller adds it as the
// unrestricted shard.
func (s *Store) ListGrantedNamespaces(ctx context.Context, agentID string, at time.Time) ([]string, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return []string{}, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT namespace_id FROM shares
		  WHERE granted_to_agent = ?
		    AND (expires_at IS NULL OR expires_at > ?)
		  ORDER BY namespace_id`,
		agentID, at.UTC().UnixMicro())
	if err != nil {
		return nil, fmt.Errorf("store: list granted namespaces: %w", err)
	}
	defer func() { _ = rows.Close() }()
	namespaces := make([]string, 0, 4)
	for rows.Next() {
		var namespaceID string
		if err := rows.Scan(&namespaceID); err != nil {
			return nil, fmt.Errorf("store: scan granted namespace: %w", err)
		}
		namespaces = append(namespaces, namespaceID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate granted namespaces: %w", err)
	}
	return namespaces, nil
}
