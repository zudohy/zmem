package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"memory-core/internal/domain"
)

func TestEntitiesEdgesLinks(t *testing.T) {
	ctx := context.Background()
	s := newAtomTestStore(t)

	const (
		nsA = "ns-entities-edges-a"
		nsB = "ns-entities-edges-b"
	)
	seedNamespace(t, s, nsA, "agent-ee-a")
	seedNamespace(t, s, nsB, "agent-ee-b")

	// --- entities -----------------------------------------------------------

	alice, err := s.InsertEntity(ctx, domain.Entity{
		ID:          "ent-ee-alice",
		NamespaceID: nsA,
		Name:        "  Alice  ",
		Type:        domain.EntityPerson,
		Aliases:     []string{"Al", "  Alice Smith  ", "al", ""},
		Metadata:    map[string]string{"role": "founder"},
	})
	if err != nil {
		t.Fatalf("InsertEntity alice: %v", err)
	}
	if alice.Name != "Alice" {
		t.Errorf("alice name = %q, want trimmed Alice", alice.Name)
	}
	if alice.CanonicalName != "alice" {
		t.Errorf("alice canonical_name = %q, want alice", alice.CanonicalName)
	}
	wantAliases := []string{"Al", "Alice Smith"}
	if len(alice.Aliases) != len(wantAliases) {
		t.Fatalf("alice aliases = %v, want %v", alice.Aliases, wantAliases)
	}
	for i := range wantAliases {
		if alice.Aliases[i] != wantAliases[i] {
			t.Errorf("alice alias[%d] = %q, want %q", i, alice.Aliases[i], wantAliases[i])
		}
	}
	if alice.CreatedAt.IsZero() || alice.UpdatedAt.IsZero() {
		t.Errorf("alice timestamps = %v/%v, want server timestamps", alice.CreatedAt, alice.UpdatedAt)
	}

	if _, err := s.InsertEntity(ctx, domain.Entity{
		ID:          "ent-ee-alice-dup",
		NamespaceID: nsA,
		Name:        "  ALICE ",
		Type:        domain.EntityPerson,
	}); !errors.Is(err, ErrEntityConflict) {
		t.Fatalf("duplicate canonical name error = %v, want ErrEntityConflict", err)
	}

	if _, err := s.InsertEntity(ctx, domain.Entity{
		ID:            "ent-ee-alice-dup-canonical",
		NamespaceID:   nsA,
		Name:          "Alice Clone",
		CanonicalName: "  ALICE  ",
		Type:          domain.EntityPerson,
	}); !errors.Is(err, ErrEntityConflict) {
		t.Fatalf("duplicate explicit canonical name error = %v, want ErrEntityConflict", err)
	}

	aliceB, err := s.InsertEntity(ctx, domain.Entity{
		ID:          "ent-ee-alice-b",
		NamespaceID: nsB,
		Name:        "Alice",
		Type:        domain.EntityPerson,
	})
	if err != nil {
		t.Fatalf("same canonical name in another namespace must succeed: %v", err)
	}
	if aliceB.CanonicalName != "alice" {
		t.Errorf("namespace-B alice canonical_name = %q, want alice", aliceB.CanonicalName)
	}

	bob, err := s.InsertEntity(ctx, domain.Entity{
		ID:          "ent-ee-bob",
		NamespaceID: nsA,
		Name:        "Bob",
		Type:        domain.EntityPerson,
	})
	if err != nil {
		t.Fatalf("InsertEntity bob: %v", err)
	}

	gotAlice, err := s.GetEntity(ctx, alice.ID)
	if err != nil {
		t.Fatalf("GetEntity alice: %v", err)
	}
	if gotAlice.CanonicalName != "alice" || gotAlice.Metadata["role"] != "founder" {
		t.Errorf("GetEntity alice = %+v, want canonical alice with metadata round-tripped", gotAlice)
	}

	byCanonical, err := s.FindEntityByCanonicalName(ctx, nsA, "  ALICE  ")
	if err != nil {
		t.Fatalf("FindEntityByCanonicalName: %v", err)
	}
	if byCanonical.ID != alice.ID {
		t.Errorf("canonical lookup returned %s, want %s", byCanonical.ID, alice.ID)
	}

	for _, query := range []string{"alice smith", "AL", "Alice"} {
		found, err := s.FindEntityByNameOrAlias(ctx, nsA, query)
		if err != nil {
			t.Fatalf("FindEntityByNameOrAlias(%q): %v", query, err)
		}
		if found.ID != alice.ID {
			t.Errorf("alias lookup %q returned %s, want %s", query, found.ID, alice.ID)
		}
	}
	if _, err := s.FindEntityByNameOrAlias(ctx, nsA, "nobody"); !errors.Is(err, ErrEntityNotFound) {
		t.Fatalf("unknown name or alias error = %v, want ErrEntityNotFound", err)
	}
	if _, err := s.FindEntityByCanonicalName(ctx, nsA, "nobody"); !errors.Is(err, ErrEntityNotFound) {
		t.Fatalf("unknown canonical name error = %v, want ErrEntityNotFound", err)
	}
	if _, err := s.GetEntity(ctx, "ent-ee-missing"); !errors.Is(err, ErrEntityNotFound) {
		t.Fatalf("missing entity error = %v, want ErrEntityNotFound", err)
	}

	entities, err := s.ListEntities(ctx, nsA)
	if err != nil {
		t.Fatalf("ListEntities: %v", err)
	}
	if len(entities) != 2 || entities[0].ID != alice.ID || entities[1].ID != bob.ID {
		t.Errorf("ListEntities = %v, want [alice bob] ordered by canonical name", entityIDs(entities))
	}

	// --- edges --------------------------------------------------------------

	recorded := time.Now().UTC()
	start := recorded.Add(-2 * time.Hour)

	edge1, err := s.InsertEdge(ctx, domain.Edge{
		ID:           "edge-ee-alice-bob",
		NamespaceID:  nsA,
		FromEntityID: alice.ID,
		ToEntityID:   bob.ID,
		Predicate:    "knows",
		Fact:         "Alice knows Bob",
		Confidence:   0.9,
		ValidFrom:    &start,
		RecordedAt:   recorded,
		Metadata:     map[string]string{"source": "test"},
	})
	if err != nil {
		t.Fatalf("InsertEdge: %v", err)
	}

	gotEdge, err := s.GetEdge(ctx, edge1.ID)
	if err != nil {
		t.Fatalf("GetEdge: %v", err)
	}
	if gotEdge.FromEntityID != alice.ID || gotEdge.ToEntityID != bob.ID || gotEdge.Predicate != "knows" {
		t.Errorf("GetEdge = %+v, want Alice knows Bob", gotEdge)
	}
	if gotEdge.ValidFrom == nil || gotEdge.ValidFrom.UnixMicro() != start.UnixMicro() {
		t.Errorf("edge valid_from = %v, want %v", gotEdge.ValidFrom, start)
	}
	if gotEdge.Metadata["source"] != "test" {
		t.Errorf("edge metadata = %v, want source=test", gotEdge.Metadata)
	}

	if _, err := s.InsertEdge(ctx, domain.Edge{
		ID:           "edge-ee-missing-endpoint",
		NamespaceID:  nsA,
		FromEntityID: alice.ID,
		ToEntityID:   "ent-ee-missing",
		Predicate:    "knows",
		RecordedAt:   recorded,
	}); !errors.Is(err, ErrEntityNotFound) {
		t.Fatalf("edge with missing endpoint error = %v, want ErrEntityNotFound", err)
	}

	if _, err := s.InsertEdge(ctx, domain.Edge{
		ID:           "edge-ee-cross-insert",
		NamespaceID:  nsA,
		FromEntityID: alice.ID,
		ToEntityID:   aliceB.ID,
		Predicate:    "knows",
		RecordedAt:   recorded,
	}); !errors.Is(err, ErrEdgeConflict) {
		t.Fatalf("cross-namespace edge error = %v, want ErrEdgeConflict", err)
	}

	incident, err := s.ListEntityEdges(ctx, alice.ID)
	if err != nil {
		t.Fatalf("ListEntityEdges(alice): %v", err)
	}
	if len(incident) != 1 {
		t.Fatalf("ListEntityEdges(alice) returned %d rows, want 1", len(incident))
	}
	if incident[0].Edge.ID != edge1.ID || incident[0].Counterpart.ID != bob.ID || incident[0].Direction != EdgeOutgoing {
		t.Errorf("alice incident edge = %+v, want edge1 with Bob as outgoing counterpart", incident[0])
	}

	incoming, err := s.ListEntityEdges(ctx, bob.ID)
	if err != nil {
		t.Fatalf("ListEntityEdges(bob): %v", err)
	}
	if len(incoming) != 1 || incoming[0].Direction != EdgeIncoming || incoming[0].Counterpart.ID != alice.ID {
		t.Errorf("bob incident edges = %+v, want one incoming edge from Alice", incoming)
	}

	start2 := recorded.Add(time.Hour)
	edge2 := domain.Edge{
		ID:           "edge-ee-alice-bob-v2",
		NamespaceID:  nsA,
		FromEntityID: alice.ID,
		ToEntityID:   bob.ID,
		Predicate:    "knows",
		Fact:         "Alice works with Bob",
		Confidence:   0.8,
		ValidFrom:    &start2,
		RecordedAt:   recorded.Add(time.Minute),
	}
	superseded, err := s.SupersedeEdge(ctx, edge1.ID, edge2)
	if err != nil {
		t.Fatalf("SupersedeEdge: %v", err)
	}
	if superseded.ID != edge2.ID {
		t.Errorf("SupersedeEdge returned %s, want %s", superseded.ID, edge2.ID)
	}

	retired, err := s.GetEdge(ctx, edge1.ID)
	if err != nil {
		t.Fatalf("GetEdge retired: %v", err)
	}
	if retired.ValidTo == nil || retired.ValidTo.UnixMicro() != start2.UnixMicro() {
		t.Errorf("retired valid_to = %v, want next effective valid_from %v", retired.ValidTo, start2)
	}
	if retired.SupersededBy != edge2.ID {
		t.Errorf("retired superseded_by = %q, want %q", retired.SupersededBy, edge2.ID)
	}
	if current, err := s.GetEdge(ctx, edge2.ID); err != nil {
		t.Fatalf("GetEdge edge2: %v", err)
	} else if current.ValidTo != nil || current.SupersededBy != "" {
		t.Errorf("edge2 = %+v, want an active row", current)
	}

	if _, err := s.SupersedeEdge(ctx, edge1.ID, domain.Edge{
		ID:           "edge-ee-alice-bob-v3",
		NamespaceID:  nsA,
		FromEntityID: alice.ID,
		ToEntityID:   bob.ID,
		Predicate:    "knows",
		RecordedAt:   recorded.Add(2 * time.Minute),
	}); !errors.Is(err, ErrEdgeNotActive) {
		t.Fatalf("superseding retired edge error = %v, want ErrEdgeNotActive", err)
	}

	activeEdge, err := s.InsertEdge(ctx, domain.Edge{
		ID:           "edge-ee-bob-alice",
		NamespaceID:  nsA,
		FromEntityID: bob.ID,
		ToEntityID:   alice.ID,
		Predicate:    "knows",
		RecordedAt:   recorded.Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatalf("InsertEdge activeEdge: %v", err)
	}
	if _, err := s.SupersedeEdge(ctx, activeEdge.ID, domain.Edge{
		ID:           "edge-ee-cross-next",
		NamespaceID:  nsB,
		FromEntityID: aliceB.ID,
		ToEntityID:   aliceB.ID,
		Predicate:    "knows",
		RecordedAt:   recorded.Add(3 * time.Minute),
	}); !errors.Is(err, ErrEdgeConflict) {
		t.Fatalf("cross-namespace supersede error = %v, want ErrEdgeConflict", err)
	}
	if stillActive, err := s.GetEdge(ctx, activeEdge.ID); err != nil {
		t.Fatalf("GetEdge activeEdge: %v", err)
	} else if stillActive.ValidTo != nil || stillActive.SupersededBy != "" {
		t.Errorf("activeEdge = %+v, want it untouched after rejected supersede", stillActive)
	}
	if _, err := s.SupersedeEdge(ctx, "edge-ee-missing", edge2); !errors.Is(err, ErrEdgeNotFound) {
		t.Fatalf("superseding missing edge error = %v, want ErrEdgeNotFound", err)
	}
	if _, err := s.GetEdge(ctx, "edge-ee-missing"); !errors.Is(err, ErrEdgeNotFound) {
		t.Fatalf("missing edge error = %v, want ErrEdgeNotFound", err)
	}

	// --- atom-entity links --------------------------------------------------

	atom1, err := s.InsertAtom(ctx, baseAtom("atom-ee-1", nsA))
	if err != nil {
		t.Fatalf("InsertAtom 1: %v", err)
	}
	atom2, err := s.InsertAtom(ctx, baseAtom("atom-ee-2", nsA))
	if err != nil {
		t.Fatalf("InsertAtom 2: %v", err)
	}
	atomB, err := s.InsertAtom(ctx, baseAtom("atom-ee-b", nsB))
	if err != nil {
		t.Fatalf("InsertAtom nsB: %v", err)
	}

	if err := s.LinkAtomEntity(ctx, atom1.ID, alice.ID, AtomEntityRoleSubject); err != nil {
		t.Fatalf("LinkAtomEntity subject: %v", err)
	}
	if err := s.LinkAtomEntity(ctx, atom1.ID, alice.ID, AtomEntityRoleSubject); err != nil {
		t.Fatalf("duplicate LinkAtomEntity must be idempotent: %v", err)
	}
	if err := s.LinkAtomEntity(ctx, atom1.ID, bob.ID, AtomEntityRoleMention); err != nil {
		t.Fatalf("LinkAtomEntity mention: %v", err)
	}
	if err := s.LinkAtomEntity(ctx, atom1.ID, bob.ID, AtomEntityRole("bogus")); !errors.Is(err, ErrInvalidAtomEntityRole) {
		t.Fatalf("invalid role error = %v, want ErrInvalidAtomEntityRole", err)
	}
	if err := s.LinkAtomEntity(ctx, "atom-ee-missing", alice.ID, AtomEntityRoleMention); !errors.Is(err, ErrAtomNotFound) {
		t.Fatalf("missing atom-entity atom error = %v, want ErrAtomNotFound", err)
	}
	if err := s.LinkAtomEntity(ctx, atom1.ID, "ent-ee-missing", AtomEntityRoleMention); !errors.Is(err, ErrEntityNotFound) {
		t.Fatalf("missing atom-entity entity error = %v, want ErrEntityNotFound", err)
	}
	if err := s.LinkAtomEntity(ctx, atomB.ID, alice.ID, AtomEntityRoleMention); !errors.Is(err, ErrNamespaceMismatch) {
		t.Fatalf("cross-namespace atom-entity error = %v, want ErrNamespaceMismatch", err)
	}

	atomEntities, err := s.ListAtomEntities(ctx, atom1.ID)
	if err != nil {
		t.Fatalf("ListAtomEntities: %v", err)
	}
	if len(atomEntities) != 2 {
		t.Fatalf("ListAtomEntities returned %d rows, want 2", len(atomEntities))
	}
	if atomEntities[0].EntityID != bob.ID || atomEntities[0].Role != AtomEntityRoleMention {
		t.Errorf("first atom-entity = %+v, want Bob/mention", atomEntities[0])
	}
	if atomEntities[1].EntityID != alice.ID || atomEntities[1].Role != AtomEntityRoleSubject {
		t.Errorf("second atom-entity = %+v, want Alice/subject", atomEntities[1])
	}

	entityAtoms, err := s.ListEntityAtoms(ctx, alice.ID)
	if err != nil {
		t.Fatalf("ListEntityAtoms: %v", err)
	}
	if len(entityAtoms) != 1 || entityAtoms[0].AtomID != atom1.ID || entityAtoms[0].Role != AtomEntityRoleSubject {
		t.Errorf("ListEntityAtoms(alice) = %+v, want atom1/subject", entityAtoms)
	}

	// --- atom links ---------------------------------------------------------

	if err := s.LinkAtoms(ctx, atom1.ID, atom2.ID, domain.LinkSupports); err != nil {
		t.Fatalf("LinkAtoms: %v", err)
	}
	if err := s.LinkAtoms(ctx, atom1.ID, atom2.ID, domain.LinkSupports); err != nil {
		t.Fatalf("duplicate LinkAtoms must be idempotent: %v", err)
	}
	if err := s.LinkAtoms(ctx, atom1.ID, atom1.ID, domain.LinkSupports); !errors.Is(err, domain.ErrSelfLink) {
		t.Fatalf("self link error = %v, want domain.ErrSelfLink", err)
	}
	if err := s.LinkAtoms(ctx, atom1.ID, atom2.ID, domain.LinkType("bogus")); !errors.Is(err, domain.ErrInvalidLinkType) {
		t.Fatalf("unknown link type error = %v, want domain.ErrInvalidLinkType", err)
	}
	if err := s.LinkAtoms(ctx, atom1.ID, "atom-ee-missing", domain.LinkSupports); !errors.Is(err, ErrAtomNotFound) {
		t.Fatalf("missing link atom error = %v, want ErrAtomNotFound", err)
	}
	if err := s.LinkAtoms(ctx, atom1.ID, atomB.ID, domain.LinkSupports); !errors.Is(err, ErrNamespaceMismatch) {
		t.Fatalf("cross-namespace atom link error = %v, want ErrNamespaceMismatch", err)
	}

	for _, atomID := range []string{atom1.ID, atom2.ID} {
		links, err := s.ListAtomLinks(ctx, atomID)
		if err != nil {
			t.Fatalf("ListAtomLinks(%s): %v", atomID, err)
		}
		if len(links) != 1 {
			t.Fatalf("ListAtomLinks(%s) returned %d rows, want 1", atomID, len(links))
		}
		link := links[0]
		if link.FromAtomID != atom1.ID || link.ToAtomID != atom2.ID || link.Type != domain.LinkSupports {
			t.Errorf("ListAtomLinks(%s) = %+v, want atom1 -> atom2 supports", atomID, link)
		}
		if link.CreatedAt.IsZero() {
			t.Errorf("ListAtomLinks(%s) created_at is zero", atomID)
		}
	}
}

func entityIDs(entities []domain.Entity) []string {
	ids := make([]string, 0, len(entities))
	for _, entity := range entities {
		ids = append(ids, entity.ID)
	}
	return ids
}
