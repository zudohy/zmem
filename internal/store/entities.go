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

// Entity store errors. Callers match these with errors.Is; domain validation
// errors from domain.Entity.Validate are returned unchanged so field-level
// matching keeps working.
var (
	// ErrEntityNotFound reports a missing entity row.
	ErrEntityNotFound = errors.New("store: entity not found")
	// ErrEntityConflict reports a duplicate canonical name in the same
	// namespace, enforced by the entities unique index.
	ErrEntityConflict = errors.New("store: entity canonical name already exists in namespace")
)

// entitySelectColumns is the column order scanEntity expects.
const entitySelectColumns = `
    id, namespace_id, name, canonical_name, type, aliases, metadata,
    created_at, updated_at`

// entityInsertSQL inserts one fully normalized entity row.
const entityInsertSQL = `
INSERT INTO entities (
    id, namespace_id, name, canonical_name, type, aliases, metadata,
    created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`

// InsertEntity stores one canonical graph node. The canonical name is derived
// from CanonicalName when supplied, otherwise from Name, then normalized by
// trimming, collapsing internal whitespace, and lowercasing. Aliases are
// trimmed, de-duplicated case-insensitively, and persisted as a JSON array;
// metadata is persisted as a JSON object. Timestamps are server Unix
// microseconds when the caller leaves them zero.
func (s *Store) InsertEntity(ctx context.Context, entity domain.Entity) (domain.Entity, error) {
	if s == nil || s.db == nil {
		return domain.Entity{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := entity.Validate(); err != nil {
		return domain.Entity{}, err
	}

	entity.Name = strings.TrimSpace(entity.Name)
	canonicalSource := entity.CanonicalName
	if canonicalSource == "" {
		canonicalSource = entity.Name
	}
	entity.CanonicalName = normalizeCanonicalName(canonicalSource)
	if entity.CanonicalName == "" {
		return domain.Entity{}, fmt.Errorf("%w: entity.canonical_name", domain.ErrMissingField)
	}
	entity.Aliases = normalizeAliases(entity.Aliases)

	now := time.Now().UTC()
	if entity.CreatedAt.IsZero() {
		entity.CreatedAt = now
	}
	if entity.UpdatedAt.IsZero() {
		entity.UpdatedAt = entity.CreatedAt
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, entityInsertSQL,
			entity.ID,
			entity.NamespaceID,
			entity.Name,
			entity.CanonicalName,
			string(entity.Type),
			aliasesJSON(entity.Aliases),
			metadataJSON(entity.Metadata),
			entity.CreatedAt.UnixMicro(),
			entity.UpdatedAt.UnixMicro(),
		)
		return classifyEntityWriteError(err)
	})
	if err != nil {
		return domain.Entity{}, err
	}
	return entity, nil
}

// GetEntity loads one entity by id.
func (s *Store) GetEntity(ctx context.Context, id string) (domain.Entity, error) {
	if s == nil || s.db == nil {
		return domain.Entity{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(id) == "" {
		return domain.Entity{}, fmt.Errorf("%w: entity.id", domain.ErrMissingID)
	}

	row := s.db.QueryRowContext(ctx, `SELECT`+entitySelectColumns+` FROM entities WHERE id = ?`, id)
	entity, err := scanEntity(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Entity{}, fmt.Errorf("%w: %s", ErrEntityNotFound, id)
	}
	if err != nil {
		return domain.Entity{}, fmt.Errorf("store: get entity %s: %w", id, err)
	}
	return entity, nil
}

// ListEntities returns every entity in namespaceID ordered by canonical name
// and id. An empty namespaceID lists all entities.
func (s *Store) ListEntities(ctx context.Context, namespaceID string) ([]domain.Entity, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	query := `SELECT` + entitySelectColumns + ` FROM entities`
	args := make([]any, 0, 1)
	if namespaceID != "" {
		query += ` WHERE namespace_id = ?`
		args = append(args, namespaceID)
	}
	query += ` ORDER BY canonical_name ASC, id ASC`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list entities: %w", err)
	}
	defer func() { _ = rows.Close() }()

	entities := make([]domain.Entity, 0)
	for rows.Next() {
		entity, err := scanEntity(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list entities: %w", err)
		}
		entities = append(entities, entity)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list entities: %w", err)
	}
	return entities, nil
}

// FindEntityByCanonicalName resolves one entity by its normalized canonical
// name inside a namespace.
func (s *Store) FindEntityByCanonicalName(ctx context.Context, namespaceID, name string) (domain.Entity, error) {
	if s == nil || s.db == nil {
		return domain.Entity{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(namespaceID) == "" {
		return domain.Entity{}, fmt.Errorf("%w: entity.namespace_id", domain.ErrMissingNamespace)
	}
	canonical := normalizeCanonicalName(name)
	if canonical == "" {
		return domain.Entity{}, fmt.Errorf("%w: entity.canonical_name", domain.ErrMissingField)
	}

	row := s.db.QueryRowContext(ctx,
		`SELECT`+entitySelectColumns+` FROM entities WHERE namespace_id = ? AND canonical_name = ?`,
		namespaceID, canonical)
	entity, err := scanEntity(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Entity{}, fmt.Errorf("%w: canonical name %q in namespace %s", ErrEntityNotFound, canonical, namespaceID)
	}
	if err != nil {
		return domain.Entity{}, fmt.Errorf("store: find entity by canonical name %q: %w", canonical, err)
	}
	return entity, nil
}

// FindEntityByNameOrAlias resolves an entity when the query matches its
// canonical name, display name, or any stored alias case-insensitively.
func (s *Store) FindEntityByNameOrAlias(ctx context.Context, namespaceID, name string) (domain.Entity, error) {
	if s == nil || s.db == nil {
		return domain.Entity{}, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(namespaceID) == "" {
		return domain.Entity{}, fmt.Errorf("%w: entity.namespace_id", domain.ErrMissingNamespace)
	}
	query := strings.TrimSpace(name)
	if query == "" {
		return domain.Entity{}, fmt.Errorf("%w: entity.name", domain.ErrMissingField)
	}
	canonicalQuery := normalizeCanonicalName(query)

	rows, err := s.db.QueryContext(ctx,
		`SELECT`+entitySelectColumns+` FROM entities WHERE namespace_id = ? ORDER BY canonical_name ASC, id ASC`,
		namespaceID)
	if err != nil {
		return domain.Entity{}, fmt.Errorf("store: find entity by name or alias %q: %w", query, err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		entity, err := scanEntity(rows)
		if err != nil {
			return domain.Entity{}, fmt.Errorf("store: find entity by name or alias %q: %w", query, err)
		}
		if entityMatchesName(entity, query, canonicalQuery) {
			return entity, nil
		}
	}
	if err := rows.Err(); err != nil {
		return domain.Entity{}, fmt.Errorf("store: find entity by name or alias %q: %w", query, err)
	}
	return domain.Entity{}, fmt.Errorf("%w: name or alias %q in namespace %s", ErrEntityNotFound, query, namespaceID)
}

// entityNamespaceTx resolves an entity's namespace inside the caller's write
// transaction, returning ErrEntityNotFound when the row is absent.
func entityNamespaceTx(ctx context.Context, tx *sql.Tx, entityID string) (string, error) {
	var namespaceID string
	err := tx.QueryRowContext(ctx, `SELECT namespace_id FROM entities WHERE id = ?`, entityID).Scan(&namespaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: %s", ErrEntityNotFound, entityID)
	}
	if err != nil {
		return "", fmt.Errorf("store: read entity %s namespace: %w", entityID, err)
	}
	return namespaceID, nil
}

// scanEntity maps one entities row into the domain value.
func scanEntity(row rowScanner) (domain.Entity, error) {
	var (
		entity               domain.Entity
		typeName             string
		aliases, metadata    string
		createdAt, updatedAt int64
	)

	err := row.Scan(
		&entity.ID, &entity.NamespaceID, &entity.Name, &entity.CanonicalName,
		&typeName, &aliases, &metadata, &createdAt, &updatedAt,
	)
	if err != nil {
		return domain.Entity{}, err
	}
	entity.Type = domain.EntityType(typeName)
	if err := json.Unmarshal([]byte(aliases), &entity.Aliases); err != nil {
		return domain.Entity{}, fmt.Errorf("decode aliases for entity %s: %w", entity.ID, err)
	}
	if err := json.Unmarshal([]byte(metadata), &entity.Metadata); err != nil {
		return domain.Entity{}, fmt.Errorf("decode metadata for entity %s: %w", entity.ID, err)
	}
	entity.CreatedAt = time.UnixMicro(createdAt).UTC()
	entity.UpdatedAt = time.UnixMicro(updatedAt).UTC()
	return entity, nil
}

// normalizeCanonicalName trims, collapses internal whitespace, and lowercases a
// name so the unique index sees one deterministic spelling per namespace.
func normalizeCanonicalName(value string) string {
	return strings.ToLower(strings.Join(strings.Fields(value), " "))
}

// normalizeAliases trims each alias, drops empty values, and removes
// case-insensitive duplicates while preserving the first spelling and order.
func normalizeAliases(aliases []string) []string {
	if len(aliases) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(aliases))
	normalized := make([]string, 0, len(aliases))
	for _, alias := range aliases {
		trimmed := strings.TrimSpace(alias)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		normalized = append(normalized, trimmed)
	}
	if len(normalized) == 0 {
		return nil
	}
	return normalized
}

// entityMatchesName reports whether query names the entity by display name,
// canonical name, or alias, ignoring case.
func entityMatchesName(entity domain.Entity, query, canonicalQuery string) bool {
	if strings.EqualFold(entity.CanonicalName, canonicalQuery) || strings.EqualFold(entity.Name, query) {
		return true
	}
	for _, alias := range entity.Aliases {
		if strings.EqualFold(alias, query) || strings.EqualFold(normalizeCanonicalName(alias), canonicalQuery) {
			return true
		}
	}
	return false
}

// aliasesJSON encodes aliases as the schema's JSON array; nil becomes '[]'.
func aliasesJSON(aliases []string) string {
	if len(aliases) == 0 {
		return "[]"
	}
	encoded, err := json.Marshal(aliases)
	if err != nil {
		return "[]"
	}
	return string(encoded)
}

// metadataJSON encodes a string map; nil becomes the schema default '{}'.
func metadataJSON(metadata map[string]string) string {
	if len(metadata) == 0 {
		return "{}"
	}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return "{}"
	}
	return string(encoded)
}

// classifyEntityWriteError labels the canonical-name unique collision; every
// other error is returned untouched.
func classifyEntityWriteError(err error) error {
	if err == nil {
		return nil
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "unique constraint failed") &&
		strings.Contains(msg, "entities") &&
		strings.Contains(msg, "canonical_name") {
		return fmt.Errorf("%w: %v", ErrEntityConflict, err)
	}
	return err
}
