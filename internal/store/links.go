package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"memory-core/internal/domain"
)

// Link store errors. Self-links and invalid link types reuse the domain
// sentinels domain.ErrSelfLink and domain.ErrInvalidLinkType.
var (
	// ErrInvalidAtomEntityRole reports a role outside subject/object/mention.
	ErrInvalidAtomEntityRole = errors.New("store: invalid atom-entity role")
)

// AtomEntityRole is how an atom's claim uses an entity.
type AtomEntityRole string

const (
	// AtomEntityRoleSubject marks the claim subject.
	AtomEntityRoleSubject AtomEntityRole = "subject"
	// AtomEntityRoleObject marks the claim object.
	AtomEntityRoleObject AtomEntityRole = "object"
	// AtomEntityRoleMention marks a background mention.
	AtomEntityRoleMention AtomEntityRole = "mention"
)

// Valid reports whether r is a supported atom-entity role.
func (r AtomEntityRole) Valid() bool {
	switch r {
	case AtomEntityRoleSubject, AtomEntityRoleObject, AtomEntityRoleMention:
		return true
	default:
		return false
	}
}

// String returns the wire representation of r.
func (r AtomEntityRole) String() string { return string(r) }

// AtomEntityLink is one atom-entity association row.
type AtomEntityLink struct {
	AtomID    string
	EntityID  string
	Role      AtomEntityRole
	CreatedAt time.Time
}

// LinkAtomEntity associates an atom with an entity in one of the three claim
// roles. Repeating the same association is a no-op. Missing rows and
// cross-namespace pairs return typed errors.
func (s *Store) LinkAtomEntity(ctx context.Context, atomID, entityID string, role AtomEntityRole) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(atomID) == "" || strings.TrimSpace(entityID) == "" {
		return fmt.Errorf("%w: atom_entity endpoints", domain.ErrMissingField)
	}
	if !role.Valid() {
		return fmt.Errorf("%w: %q", ErrInvalidAtomEntityRole, role)
	}

	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		atomNamespace, err := atomNamespaceTx(ctx, tx, atomID)
		if err != nil {
			return err
		}
		entityNamespace, err := entityNamespaceTx(ctx, tx, entityID)
		if err != nil {
			return err
		}
		if atomNamespace != entityNamespace {
			return fmt.Errorf("%w: atom %s namespace %s, entity %s namespace %s",
				ErrNamespaceMismatch, atomID, atomNamespace, entityID, entityNamespace)
		}
		_, err = tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO atom_entities (atom_id, entity_id, role, created_at)
			 VALUES (?, ?, ?, ?)`,
			atomID, entityID, string(role), time.Now().UTC().UnixMicro())
		if err != nil {
			return fmt.Errorf("store: link atom %s to entity %s as %s: %w", atomID, entityID, role, err)
		}
		return nil
	})
}

// ListAtomEntities returns an atom's entity associations ordered by role then
// entity id.
func (s *Store) ListAtomEntities(ctx context.Context, atomID string) ([]AtomEntityLink, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(atomID) == "" {
		return nil, fmt.Errorf("%w: atom_entity.atom_id", domain.ErrMissingField)
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT atom_id, entity_id, role, created_at
		   FROM atom_entities
		  WHERE atom_id = ?
		  ORDER BY role ASC, entity_id ASC`, atomID)
	if err != nil {
		return nil, fmt.Errorf("store: list atom %s entities: %w", atomID, err)
	}
	defer func() { _ = rows.Close() }()

	links := make([]AtomEntityLink, 0)
	for rows.Next() {
		link, err := scanAtomEntityLink(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list atom %s entities: %w", atomID, err)
		}
		links = append(links, link)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list atom %s entities: %w", atomID, err)
	}
	return links, nil
}

// ListEntityAtoms returns an entity's atom associations ordered by atom id then
// role.
func (s *Store) ListEntityAtoms(ctx context.Context, entityID string) ([]AtomEntityLink, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(entityID) == "" {
		return nil, fmt.Errorf("%w: atom_entity.entity_id", domain.ErrMissingField)
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT atom_id, entity_id, role, created_at
		   FROM atom_entities
		  WHERE entity_id = ?
		  ORDER BY atom_id ASC, role ASC`, entityID)
	if err != nil {
		return nil, fmt.Errorf("store: list entity %s atoms: %w", entityID, err)
	}
	defer func() { _ = rows.Close() }()

	links := make([]AtomEntityLink, 0)
	for rows.Next() {
		link, err := scanAtomEntityLink(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list entity %s atoms: %w", entityID, err)
		}
		links = append(links, link)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list entity %s atoms: %w", entityID, err)
	}
	return links, nil
}

// LinkAtoms creates one typed memory-to-memory link. Repeating the same
// from/to/type triple is a no-op. Self-links, unknown link types, missing atoms,
// and cross-namespace pairs return typed errors.
func (s *Store) LinkAtoms(ctx context.Context, fromAtomID, toAtomID string, linkType domain.LinkType) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	link := domain.AtomLink{FromAtomID: fromAtomID, ToAtomID: toAtomID, Type: linkType}
	if err := link.Validate(); err != nil {
		return err
	}

	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		fromNamespace, err := atomNamespaceTx(ctx, tx, fromAtomID)
		if err != nil {
			return err
		}
		toNamespace, err := atomNamespaceTx(ctx, tx, toAtomID)
		if err != nil {
			return err
		}
		if fromNamespace != toNamespace {
			return fmt.Errorf("%w: atom %s namespace %s, atom %s namespace %s",
				ErrNamespaceMismatch, fromAtomID, fromNamespace, toAtomID, toNamespace)
		}
		_, err = tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO atom_links (from_atom_id, to_atom_id, type, created_at)
			 VALUES (?, ?, ?, ?)`,
			fromAtomID, toAtomID, string(linkType), time.Now().UTC().UnixMicro())
		if err != nil {
			return fmt.Errorf("store: link atom %s to atom %s as %s: %w", fromAtomID, toAtomID, linkType, err)
		}
		return nil
	})
}

// ListAtomLinks returns every link where atomID is either endpoint, ordered by
// creation time and then by the composite primary key.
func (s *Store) ListAtomLinks(ctx context.Context, atomID string) ([]domain.AtomLink, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(atomID) == "" {
		return nil, fmt.Errorf("%w: atom_link.atom_id", domain.ErrMissingField)
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT from_atom_id, to_atom_id, type, created_at
		   FROM atom_links
		  WHERE from_atom_id = ? OR to_atom_id = ?
		  ORDER BY created_at ASC, from_atom_id ASC, to_atom_id ASC, type ASC`, atomID, atomID)
	if err != nil {
		return nil, fmt.Errorf("store: list atom %s links: %w", atomID, err)
	}
	defer func() { _ = rows.Close() }()

	links := make([]domain.AtomLink, 0)
	for rows.Next() {
		var (
			link      domain.AtomLink
			linkType  string
			createdAt int64
		)
		if err := rows.Scan(&link.FromAtomID, &link.ToAtomID, &linkType, &createdAt); err != nil {
			return nil, fmt.Errorf("store: list atom %s links: %w", atomID, err)
		}
		link.Type = domain.LinkType(linkType)
		link.CreatedAt = time.UnixMicro(createdAt).UTC()
		links = append(links, link)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list atom %s links: %w", atomID, err)
	}
	return links, nil
}

// atomNamespaceTx resolves an atom's namespace inside the caller's write
// transaction, returning ErrAtomNotFound when the row is absent.
func atomNamespaceTx(ctx context.Context, tx *sql.Tx, atomID string) (string, error) {
	var namespaceID string
	err := tx.QueryRowContext(ctx, `SELECT namespace_id FROM memory_atoms WHERE id = ?`, atomID).Scan(&namespaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: %s", ErrAtomNotFound, atomID)
	}
	if err != nil {
		return "", fmt.Errorf("store: read atom %s namespace: %w", atomID, err)
	}
	return namespaceID, nil
}

// scanAtomEntityLink maps one atom_entities row into the domain value.
func scanAtomEntityLink(row rowScanner) (AtomEntityLink, error) {
	var (
		link      AtomEntityLink
		role      string
		createdAt int64
	)
	if err := row.Scan(&link.AtomID, &link.EntityID, &role, &createdAt); err != nil {
		return AtomEntityLink{}, err
	}
	link.Role = AtomEntityRole(role)
	link.CreatedAt = time.UnixMicro(createdAt).UTC()
	return link, nil
}
