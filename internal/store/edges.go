package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"memory-core/internal/domain"
)

// Edge store errors. Callers match these with errors.Is.
var (
	// ErrEdgeNotFound reports a missing edge row.
	ErrEdgeNotFound = errors.New("store: edge not found")
	// ErrEdgeConflict reports an edge whose endpoints are missing or belong to
	// a different namespace than the edge itself.
	ErrEdgeConflict = errors.New("store: edge endpoint or namespace conflict")
	// ErrEdgeNotActive reports a supersede attempt against an edge that already
	// has valid_to or superseded_by set.
	ErrEdgeNotActive = errors.New("store: edge is not active")
)

// EdgeDirection says whether an entity is the source or target of an incident
// edge.
type EdgeDirection string

const (
	// EdgeOutgoing means the entity is the edge's from_entity_id.
	EdgeOutgoing EdgeDirection = "outgoing"
	// EdgeIncoming means the entity is the edge's to_entity_id.
	EdgeIncoming EdgeDirection = "incoming"
)

// IncidentEdge is one edge touching an entity plus the counterpart entity on
// the other end of that single hop.
type IncidentEdge struct {
	Edge        domain.Edge
	Counterpart domain.Entity
	Direction   EdgeDirection
}

// edgeSelectColumns is the column order scanEdge expects.
const edgeSelectColumns = `
    id, namespace_id, from_entity_id, to_entity_id, predicate, fact, confidence,
    valid_from, valid_to, recorded_at, superseded_by, metadata`

// edgeInsertSQL inserts one fully validated edge row.
const edgeInsertSQL = `
INSERT INTO edges (
    id, namespace_id, from_entity_id, to_entity_id, predicate, fact, confidence,
    valid_from, valid_to, recorded_at, superseded_by, metadata
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// InsertEdge stores one relation after validating it and proving both endpoints
// exist in the edge's namespace. Optional timestamps bind NULL; metadata binds
// as a JSON object.
func (s *Store) InsertEdge(ctx context.Context, edge domain.Edge) (domain.Edge, error) {
	if s == nil || s.db == nil {
		return domain.Edge{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := edge.Validate(); err != nil {
		return domain.Edge{}, err
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if err := validateEdgeEndpointsTx(ctx, tx, edge); err != nil {
			return err
		}
		return insertEdgeRow(ctx, tx, edge)
	})
	if err != nil {
		return domain.Edge{}, err
	}
	return edge, nil
}

// GetEdge loads one edge by id, including retired rows.
func (s *Store) GetEdge(ctx context.Context, id string) (domain.Edge, error) {
	if s == nil || s.db == nil {
		return domain.Edge{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(id) == "" {
		return domain.Edge{}, fmt.Errorf("%w: edge.id", domain.ErrMissingID)
	}

	row := s.db.QueryRowContext(ctx, `SELECT`+edgeSelectColumns+` FROM edges WHERE id = ?`, id)
	edge, err := scanEdge(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Edge{}, fmt.Errorf("%w: %s", ErrEdgeNotFound, id)
	}
	if err != nil {
		return domain.Edge{}, fmt.Errorf("store: get edge %s: %w", id, err)
	}
	return edge, nil
}

// ListEntityEdges returns every edge touching entityID together with the
// counterpart entity, resolved by one direct join. It never walks a second hop.
func (s *Store) ListEntityEdges(ctx context.Context, entityID string) ([]IncidentEdge, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(entityID) == "" {
		return nil, fmt.Errorf("%w: edge.entity_id", domain.ErrMissingID)
	}

	rows, err := s.db.QueryContext(ctx, `
SELECT
    e.id, e.namespace_id, e.from_entity_id, e.to_entity_id, e.predicate, e.fact,
    e.confidence, e.valid_from, e.valid_to, e.recorded_at, e.superseded_by,
    e.metadata,
    CASE WHEN e.from_entity_id = ? THEN 'outgoing' ELSE 'incoming' END,
    c.id, c.namespace_id, c.name, c.canonical_name, c.type, c.aliases, c.metadata,
    c.created_at, c.updated_at
FROM edges e
JOIN entities c
  ON c.id = CASE WHEN e.from_entity_id = ? THEN e.to_entity_id ELSE e.from_entity_id END
WHERE e.from_entity_id = ? OR e.to_entity_id = ?
ORDER BY e.recorded_at ASC, e.id ASC`,
		entityID, entityID, entityID, entityID)
	if err != nil {
		return nil, fmt.Errorf("store: list entity %s edges: %w", entityID, err)
	}
	defer func() { _ = rows.Close() }()

	incident := make([]IncidentEdge, 0)
	for rows.Next() {
		item, err := scanIncidentEdge(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list entity %s edges: %w", entityID, err)
		}
		incident = append(incident, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list entity %s edges: %w", entityID, err)
	}
	return incident, nil
}

// SupersedeEdge retires oldID and inserts next in one write transaction. The
// old row must be active (valid_to and superseded_by both NULL) and share next's
// namespace. Its valid_to becomes next's effective valid_from (next.ValidFrom,
// falling back to next.RecordedAt) and its superseded_by becomes next.ID.
func (s *Store) SupersedeEdge(ctx context.Context, oldID string, next domain.Edge) (domain.Edge, error) {
	if s == nil || s.db == nil {
		return domain.Edge{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(oldID) == "" {
		return domain.Edge{}, fmt.Errorf("%w: edge.id", domain.ErrMissingID)
	}

	var stored domain.Edge
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		old, err := getEdgeTx(ctx, tx, oldID)
		if err != nil {
			return err
		}
		if old.ValidTo != nil || old.SupersededBy != "" {
			return fmt.Errorf("%w: %s", ErrEdgeNotActive, oldID)
		}
		if next.NamespaceID != old.NamespaceID {
			return fmt.Errorf("%w: old namespace %s, next namespace %s", ErrEdgeConflict, old.NamespaceID, next.NamespaceID)
		}
		if next.ID == old.ID {
			return fmt.Errorf("%w: superseding edge must use a new id (got %s)", ErrEdgeConflict, next.ID)
		}
		if err := next.Validate(); err != nil {
			return err
		}
		if err := validateEdgeEndpointsTx(ctx, tx, next); err != nil {
			return err
		}

		// Insert next first: edges.superseded_by is a foreign key to edges(id).
		if err := insertEdgeRow(ctx, tx, next); err != nil {
			return err
		}

		effectiveFrom := next.RecordedAt
		if next.ValidFrom != nil {
			effectiveFrom = *next.ValidFrom
		}
		res, err := tx.ExecContext(ctx,
			`UPDATE edges
			    SET valid_to = ?, superseded_by = ?
			  WHERE id = ? AND valid_to IS NULL AND superseded_by IS NULL`,
			effectiveFrom.UnixMicro(), next.ID, old.ID)
		if err != nil {
			return fmt.Errorf("store: supersede edge %s: %w", oldID, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("store: supersede edge %s: %w", oldID, err)
		}
		if affected != 1 {
			return fmt.Errorf("%w: %s", ErrEdgeNotActive, oldID)
		}

		stored = next
		return nil
	})
	if err != nil {
		return domain.Edge{}, err
	}
	return stored, nil
}

// validateEdgeEndpointsTx requires both endpoint entities to exist and to live
// in the edge's namespace. Missing endpoints wrap ErrEntityNotFound; namespace
// mismatches wrap ErrEdgeConflict.
func validateEdgeEndpointsTx(ctx context.Context, tx *sql.Tx, edge domain.Edge) error {
	for _, entityID := range []string{edge.FromEntityID, edge.ToEntityID} {
		namespaceID, err := entityNamespaceTx(ctx, tx, entityID)
		if err != nil {
			return err
		}
		if namespaceID != edge.NamespaceID {
			return fmt.Errorf("%w: entity %s belongs to namespace %s, edge namespace %s",
				ErrEdgeConflict, entityID, namespaceID, edge.NamespaceID)
		}
	}
	return nil
}

// getEdgeTx loads one edge through the caller's transaction.
func getEdgeTx(ctx context.Context, tx *sql.Tx, id string) (domain.Edge, error) {
	row := tx.QueryRowContext(ctx, `SELECT`+edgeSelectColumns+` FROM edges WHERE id = ?`, id)
	edge, err := scanEdge(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Edge{}, fmt.Errorf("%w: %s", ErrEdgeNotFound, id)
	}
	if err != nil {
		return domain.Edge{}, fmt.Errorf("store: get edge %s: %w", id, err)
	}
	return edge, nil
}

// insertEdgeRow writes one fully validated edge inside an existing write
// transaction.
func insertEdgeRow(ctx context.Context, tx *sql.Tx, edge domain.Edge) error {
	_, err := tx.ExecContext(ctx, edgeInsertSQL,
		edge.ID,
		edge.NamespaceID,
		edge.FromEntityID,
		edge.ToEntityID,
		edge.Predicate,
		edge.Fact,
		edge.Confidence,
		timePtrMicros(edge.ValidFrom),
		timePtrMicros(edge.ValidTo),
		edge.RecordedAt.UnixMicro(),
		nullString(edge.SupersededBy),
		metadataJSON(edge.Metadata),
	)
	return err
}

// scanEdge maps one edges row into the domain value.
func scanEdge(row rowScanner) (domain.Edge, error) {
	var (
		edge                   domain.Edge
		validFrom, validTo     sql.NullInt64
		recordedAt             int64
		supersededBy, metadata sql.NullString
	)
	err := row.Scan(
		&edge.ID, &edge.NamespaceID, &edge.FromEntityID, &edge.ToEntityID,
		&edge.Predicate, &edge.Fact, &edge.Confidence,
		&validFrom, &validTo, &recordedAt, &supersededBy, &metadata,
	)
	if err != nil {
		return domain.Edge{}, err
	}
	edge.ValidFrom = nullableTime(validFrom)
	edge.ValidTo = nullableTime(validTo)
	edge.RecordedAt = time.UnixMicro(recordedAt).UTC()
	edge.SupersededBy = supersededBy.String
	if err := json.Unmarshal([]byte(metadata.String), &edge.Metadata); err != nil {
		return domain.Edge{}, fmt.Errorf("decode metadata for edge %s: %w", edge.ID, err)
	}
	return edge, nil
}

// scanIncidentEdge maps one joined edge plus counterpart-entity row.
func scanIncidentEdge(row rowScanner) (IncidentEdge, error) {
	var (
		item                    IncidentEdge
		edge                    = &item.Edge
		counterpart             = &item.Counterpart
		validFrom, validTo      sql.NullInt64
		recordedAt              int64
		supersededBy, metadata  sql.NullString
		direction               string
		entityType              string
		aliases, entityMetadata string
		createdAt, updatedAt    int64
	)
	err := row.Scan(
		&edge.ID, &edge.NamespaceID, &edge.FromEntityID, &edge.ToEntityID,
		&edge.Predicate, &edge.Fact, &edge.Confidence,
		&validFrom, &validTo, &recordedAt, &supersededBy, &metadata,
		&direction,
		&counterpart.ID, &counterpart.NamespaceID, &counterpart.Name,
		&counterpart.CanonicalName, &entityType, &aliases, &entityMetadata,
		&createdAt, &updatedAt,
	)
	if err != nil {
		return IncidentEdge{}, err
	}
	edge.ValidFrom = nullableTime(validFrom)
	edge.ValidTo = nullableTime(validTo)
	edge.RecordedAt = time.UnixMicro(recordedAt).UTC()
	edge.SupersededBy = supersededBy.String
	if err := json.Unmarshal([]byte(metadata.String), &edge.Metadata); err != nil {
		return IncidentEdge{}, fmt.Errorf("decode metadata for edge %s: %w", edge.ID, err)
	}
	item.Direction = EdgeDirection(direction)
	counterpart.Type = domain.EntityType(entityType)
	if err := json.Unmarshal([]byte(aliases), &counterpart.Aliases); err != nil {
		return IncidentEdge{}, fmt.Errorf("decode aliases for entity %s: %w", counterpart.ID, err)
	}
	if err := json.Unmarshal([]byte(entityMetadata), &counterpart.Metadata); err != nil {
		return IncidentEdge{}, fmt.Errorf("decode metadata for entity %s: %w", counterpart.ID, err)
	}
	counterpart.CreatedAt = time.UnixMicro(createdAt).UTC()
	counterpart.UpdatedAt = time.UnixMicro(updatedAt).UTC()
	return item, nil
}
