package retrieval

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"zmem/internal/domain"
	"zmem/internal/store"
)

// EntityHit is one atom surfaced by the entity lane. Distance is 0 when the
// atom is linked directly to a matched entity and 1 when it belongs to a
// one-hop neighbor entity.
type EntityHit struct {
	Atom     domain.Atom
	Rank     int
	Distance int
}

// EntityLane resolves a query to entities and returns atoms attached to those
// entities plus atoms attached to their direct neighbors. Store is required;
// Now and the limit bounds have defaults installed by NewEntityLane.
type EntityLane struct {
	Store        *store.Store
	Now          func() time.Time
	DefaultLimit int
	MaxLimit     int
}

// NewEntityLane returns a lane with Now=time.Now, DefaultLimit=20, and
// MaxLimit=100, matching NewFTSLane.
func NewEntityLane(s *store.Store) *EntityLane {
	return &EntityLane{
		Store:        s,
		Now:          time.Now,
		DefaultLimit: defaultLimit,
		MaxLimit:     defaultMax,
	}
}

// Search resolves query to entities, gathers the atoms of those entities and of
// their directly connected neighbors, and ranks the result. It never walks more
// than one hop: a matched entity's edges are read, but the edges of a neighbor
// are not.
//
// Direct atoms come before neighbor atoms; each group is ordered by atom id.
// Duplicate atoms keep their direct association (Distance 0). The same scope
// and active/valid/expiry rules as FTSLane apply, and a query that names no
// entity returns an empty slice with no error.
func (l *EntityLane) Search(ctx context.Context, query string, filter Filter) ([]EntityHit, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, ErrEmptyQuery
	}
	if l == nil || l.Store == nil {
		return nil, fmt.Errorf("retrieval: entity lane requires an open store")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = l.DefaultLimit
	}
	if limit <= 0 {
		limit = defaultLimit
	}
	maxLimit := l.MaxLimit
	if maxLimit <= 0 {
		maxLimit = defaultMax
	}
	if limit > maxLimit {
		limit = maxLimit
	}

	entities, err := l.resolveEntities(ctx, query, filter.NamespaceID)
	if err != nil {
		return nil, err
	}
	if len(entities) == 0 {
		return []EntityHit{}, nil
	}

	direct := make(map[string]struct{})
	for _, entity := range entities {
		links, err := l.Store.ListEntityAtoms(ctx, entity.ID)
		if err != nil {
			return nil, fmt.Errorf("retrieval: list atoms for entity %s: %w", entity.ID, err)
		}
		for _, link := range links {
			direct[link.AtomID] = struct{}{}
		}
	}

	neighbors := make(map[string]struct{})
	expanded := make(map[string]struct{})
	for _, entity := range entities {
		edges, err := l.Store.ListEntityEdges(ctx, entity.ID)
		if err != nil {
			return nil, fmt.Errorf("retrieval: list edges for entity %s: %w", entity.ID, err)
		}
		for _, incident := range edges {
			counterpartID := incident.Counterpart.ID
			if counterpartID == "" {
				continue
			}
			if _, seen := expanded[counterpartID]; seen {
				continue
			}
			expanded[counterpartID] = struct{}{}

			links, err := l.Store.ListEntityAtoms(ctx, counterpartID)
			if err != nil {
				return nil, fmt.Errorf("retrieval: list atoms for entity %s: %w", counterpartID, err)
			}
			for _, link := range links {
				neighbors[link.AtomID] = struct{}{}
			}
		}
	}

	type candidate struct {
		id       string
		distance int
	}
	ordered := make([]candidate, 0, len(direct)+len(neighbors))
	for _, id := range sortedAtomIDs(direct) {
		ordered = append(ordered, candidate{id: id, distance: 0})
	}
	for _, id := range sortedAtomIDs(neighbors) {
		if _, isDirect := direct[id]; isDirect {
			continue
		}
		ordered = append(ordered, candidate{id: id, distance: 1})
	}

	at := time.Now().UTC()
	if l.Now != nil {
		at = l.Now().UTC()
	}
	if filter.At != nil {
		at = filter.At.UTC()
	}

	hits := make([]EntityHit, 0, limit)
	for _, item := range ordered {
		atom, err := l.Store.GetAtom(ctx, item.id)
		if err != nil {
			return nil, fmt.Errorf("retrieval: load atom %s for entity hit: %w", item.id, err)
		}
		if !entityAtomVisible(atom, filter, at) {
			continue
		}
		if filter.GrantedAgent != "" {
			shared, err := l.Store.AtomSharedWith(ctx, atom.ID, filter.GrantedAgent, at)
			if err != nil {
				return nil, fmt.Errorf("retrieval: check grant for atom %s: %w", atom.ID, err)
			}
			if !shared {
				continue
			}
		}
		hits = append(hits, EntityHit{
			Atom:     atom,
			Rank:     len(hits) + 1,
			Distance: item.distance,
		})
		if len(hits) == limit {
			break
		}
	}
	return hits, nil
}

// resolveEntities maps the trimmed query to every matching entity. A namespace
// restricts resolution to that namespace and uses the store's name-or-alias
// lookup; without one every entity is considered and matched in Go.
func (l *EntityLane) resolveEntities(ctx context.Context, query, namespaceID string) ([]domain.Entity, error) {
	if namespaceID != "" {
		entity, err := l.Store.FindEntityByNameOrAlias(ctx, namespaceID, query)
		if err != nil {
			if errors.Is(err, store.ErrEntityNotFound) {
				return nil, nil
			}
			return nil, fmt.Errorf("retrieval: resolve entity %q: %w", query, err)
		}
		return []domain.Entity{entity}, nil
	}

	entities, err := l.Store.ListEntities(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("retrieval: list entities: %w", err)
	}
	canonicalQuery := normalizeEntityName(query)
	matches := make([]domain.Entity, 0)
	for _, entity := range entities {
		if entityMatchesQuery(entity, query, canonicalQuery) {
			matches = append(matches, entity)
		}
	}
	return matches, nil
}

// entityMatchesQuery reports whether query names the entity by canonical name,
// display name, or alias, ignoring case.
func entityMatchesQuery(entity domain.Entity, query, canonicalQuery string) bool {
	if entity.CanonicalName == canonicalQuery || strings.EqualFold(entity.Name, query) {
		return true
	}
	for _, alias := range entity.Aliases {
		if strings.EqualFold(alias, query) || normalizeEntityName(alias) == canonicalQuery {
			return true
		}
	}
	return false
}

// normalizeEntityName trims, collapses internal whitespace, and lowercases a
// name for case-insensitive comparison with a canonical name.
func normalizeEntityName(value string) string {
	return strings.ToLower(strings.Join(strings.Fields(value), " "))
}

// entityAtomVisible applies the same scope, status, validity, and expiry rules
// as the FTS lane. IncludeInactive skips only the status and time checks.
func entityAtomVisible(atom domain.Atom, filter Filter, at time.Time) bool {
	if filter.NamespaceID != "" && atom.NamespaceID != filter.NamespaceID {
		return false
	}
	if filter.OwnerAgent != "" && atom.OwnerAgent != filter.OwnerAgent {
		return false
	}
	if filter.Visibility != "" && atom.Visibility != filter.Visibility {
		return false
	}
	if filter.IncludeInactive {
		return true
	}
	if atom.Status != domain.StatusActive {
		return false
	}
	if atom.ValidFrom != nil && atom.ValidFrom.After(at) {
		return false
	}
	if atom.ValidTo != nil && !atom.ValidTo.After(at) {
		return false
	}
	if atom.ExpiresAt != nil && !atom.ExpiresAt.After(at) {
		return false
	}
	return true
}

// sortedAtomIDs returns the set's ids in ascending order, keeping map iteration
// out of the result ordering.
func sortedAtomIDs(ids map[string]struct{}) []string {
	ordered := make([]string, 0, len(ids))
	for id := range ids {
		ordered = append(ordered, id)
	}
	sort.Strings(ordered)
	return ordered
}
