package retrieval

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"memory-core/internal/domain"
	"memory-core/internal/store"
)

func TestEntityLaneRRF(t *testing.T) {
	t.Run("one hop expansion and distances", func(t *testing.T) {
		s := newFTSStore(t)
		seedFTSScope(t, s, "ns-entity", "agent-entity")

		alice := insertTestEntity(t, s, domain.Entity{
			ID: "ent-alice", NamespaceID: "ns-entity", Name: "Alice",
			Type: domain.EntityPerson, Aliases: []string{"Al"},
		})
		acme := insertTestEntity(t, s, domain.Entity{
			ID: "ent-acme", NamespaceID: "ns-entity", Name: "Acme",
			Type: domain.EntityOrganization,
		})
		bob := insertTestEntity(t, s, domain.Entity{
			ID: "ent-bob", NamespaceID: "ns-entity", Name: "Bob",
			Type: domain.EntityPerson,
		})
		dave := insertTestEntity(t, s, domain.Entity{
			ID: "ent-dave", NamespaceID: "ns-entity", Name: "Dave",
			Type: domain.EntityPerson,
		})

		insertEntityTestAtom(t, s, entityTestAtom("ns-entity", "agent-entity", "atom-alice", "Alice owns the roadmap"), alice.ID)
		insertEntityTestAtom(t, s, entityTestAtom("ns-entity", "agent-entity", "atom-acme", "Acme signed the contract"), acme.ID)
		insertEntityTestAtom(t, s, entityTestAtom("ns-entity", "agent-entity", "atom-bob", "Bob reviewed the design"), bob.ID)
		insertEntityTestAtom(t, s, entityTestAtom("ns-entity", "agent-entity", "atom-dave", "Dave audits finance"), dave.ID)

		shared := insertFTSAtom(t, s, entityTestAtom("ns-entity", "agent-entity", "atom-shared", "Alice and Acme shared planning"))
		linkEntityAtom(t, s, shared.ID, alice.ID)
		linkEntityAtom(t, s, shared.ID, acme.ID)

		insertEntityEdge(t, s, "edge-alice-acme", "ns-entity", alice.ID, acme.ID)
		insertEntityEdge(t, s, "edge-alice-bob", "ns-entity", alice.ID, bob.ID)
		insertEntityEdge(t, s, "edge-acme-dave", "ns-entity", acme.ID, dave.ID)

		lane := NewEntityLane(s)
		lane.Now = func() time.Time { return ftsTestBase }

		hits, err := lane.Search(context.Background(), "  ALICE  ", Filter{NamespaceID: "ns-entity"})
		if err != nil {
			t.Fatalf("Search Alice: %v", err)
		}
		requireEntityHits(t, "Alice", hits,
			[]string{"atom-alice", "atom-shared", "atom-acme", "atom-bob"},
			[]int{0, 0, 1, 1})

		aliasHits, err := lane.Search(context.Background(), "Al", Filter{NamespaceID: "ns-entity"})
		if err != nil {
			t.Fatalf("Search alias Al: %v", err)
		}
		requireEntityHits(t, "alias Al", aliasHits,
			[]string{"atom-alice", "atom-shared", "atom-acme", "atom-bob"},
			[]int{0, 0, 1, 1})

		for _, hit := range hits {
			if hit.Atom.ID == "atom-dave" {
				t.Fatalf("two-hop atom atom-dave must not be returned for Alice")
			}
			if hit.Atom.OwnerAgent != "agent-entity" {
				t.Errorf("hit %s owner = %q, want agent-entity", hit.Atom.ID, hit.Atom.OwnerAgent)
			}
		}

		lane.DefaultLimit = 2
		limited, err := lane.Search(context.Background(), "Alice", Filter{NamespaceID: "ns-entity"})
		if err != nil {
			t.Fatalf("Search default limit: %v", err)
		}
		requireEntityHits(t, "default limit", limited,
			[]string{"atom-alice", "atom-shared"}, []int{0, 0})

		lane.DefaultLimit = 20
		lane.MaxLimit = 1
		capped, err := lane.Search(context.Background(), "Alice", Filter{NamespaceID: "ns-entity", Limit: 10})
		if err != nil {
			t.Fatalf("Search capped limit: %v", err)
		}
		requireEntityHits(t, "capped limit", capped,
			[]string{"atom-alice"}, []int{0})
	})

	t.Run("inactive atoms", func(t *testing.T) {
		s := newFTSStore(t)
		seedFTSScope(t, s, "ns-inactive", "agent-inactive")
		alice := insertTestEntity(t, s, domain.Entity{
			ID: "ent-inactive-alice", NamespaceID: "ns-inactive", Name: "Alice",
			Type: domain.EntityPerson,
		})

		visible := entityTestAtom("ns-inactive", "agent-inactive", "atom-inactive-visible", "Alice visible claim")
		insertEntityTestAtom(t, s, visible, alice.ID)

		statusExpired := entityTestAtom("ns-inactive", "agent-inactive", "atom-inactive-status", "Alice status expired claim")
		statusExpired.Status = domain.StatusExpired
		insertEntityTestAtom(t, s, statusExpired, alice.ID)

		expiresPast := entityTestAtom("ns-inactive", "agent-inactive", "atom-inactive-expired", "Alice expired claim")
		expiresPast.RecordedAt = ftsTestBase.Add(-48 * time.Hour)
		expiredAt := ftsTestBase.Add(-24 * time.Hour)
		expiresPast.ExpiresAt = &expiredAt
		insertEntityTestAtom(t, s, expiresPast, alice.ID)

		validToPast := entityTestAtom("ns-inactive", "agent-inactive", "atom-inactive-validto", "Alice out of window claim")
		validToPast.RecordedAt = ftsTestBase.Add(-72 * time.Hour)
		validFrom := ftsTestBase.Add(-48 * time.Hour)
		validTo := ftsTestBase.Add(-24 * time.Hour)
		validToPast.ValidFrom = &validFrom
		validToPast.ValidTo = &validTo
		insertEntityTestAtom(t, s, validToPast, alice.ID)

		lane := NewEntityLane(s)
		lane.Now = func() time.Time { return ftsTestBase }

		defaultHits, err := lane.Search(context.Background(), "Alice", Filter{NamespaceID: "ns-inactive"})
		if err != nil {
			t.Fatalf("Search default: %v", err)
		}
		requireEntityHits(t, "default validity", defaultHits,
			[]string{"atom-inactive-visible"}, []int{0})

		inactiveHits, err := lane.Search(context.Background(), "Alice", Filter{
			NamespaceID:     "ns-inactive",
			IncludeInactive: true,
		})
		if err != nil {
			t.Fatalf("Search include inactive: %v", err)
		}
		requireEntityHits(t, "include inactive", inactiveHits,
			[]string{"atom-inactive-expired", "atom-inactive-status", "atom-inactive-validto", "atom-inactive-visible"},
			[]int{0, 0, 0, 0})
	})

	t.Run("scope filters", func(t *testing.T) {
		s := newFTSStore(t)
		seedFTSScope(t, s, "ns-scope-a", "agent-scope-a")
		seedFTSScope(t, s, "ns-scope-b", "agent-scope-b")

		aliceA := insertTestEntity(t, s, domain.Entity{
			ID: "ent-scope-alice-a", NamespaceID: "ns-scope-a", Name: "Alice",
			Type: domain.EntityPerson,
		})
		aliceB := insertTestEntity(t, s, domain.Entity{
			ID: "ent-scope-alice-b", NamespaceID: "ns-scope-b", Name: "Alice",
			Type: domain.EntityPerson,
		})

		namespaceAtom := entityTestAtom("ns-scope-a", "agent-scope-a", "atom-scope-a-namespace", "Alice namespace claim")
		namespaceAtom.Visibility = domain.VisibilityNamespace
		insertEntityTestAtom(t, s, namespaceAtom, aliceA.ID)

		privateAtom := entityTestAtom("ns-scope-a", "agent-scope-a", "atom-scope-a-private", "Alice private claim")
		privateAtom.Visibility = domain.VisibilityPrivate
		insertEntityTestAtom(t, s, privateAtom, aliceA.ID)

		globalA := entityTestAtom("ns-scope-a", "agent-scope-b", "atom-scope-a-global", "Alice global claim")
		globalA.Visibility = domain.VisibilityGlobal
		insertEntityTestAtom(t, s, globalA, aliceA.ID)

		globalB := entityTestAtom("ns-scope-b", "agent-scope-b", "atom-scope-b-global", "Alice other namespace claim")
		globalB.Visibility = domain.VisibilityGlobal
		insertEntityTestAtom(t, s, globalB, aliceB.ID)

		lane := NewEntityLane(s)
		lane.Now = func() time.Time { return ftsTestBase }
		ctx := context.Background()

		inNamespace, err := lane.Search(ctx, "Alice", Filter{NamespaceID: "ns-scope-a"})
		if err != nil {
			t.Fatalf("Search namespace: %v", err)
		}
		requireEntityHits(t, "namespace filter", inNamespace,
			[]string{"atom-scope-a-global", "atom-scope-a-namespace", "atom-scope-a-private"},
			[]int{0, 0, 0})

		byOwner, err := lane.Search(ctx, "Alice", Filter{NamespaceID: "ns-scope-a", OwnerAgent: "agent-scope-a"})
		if err != nil {
			t.Fatalf("Search owner: %v", err)
		}
		requireEntityHits(t, "owner filter", byOwner,
			[]string{"atom-scope-a-namespace", "atom-scope-a-private"},
			[]int{0, 0})

		byVisibility, err := lane.Search(ctx, "Alice", Filter{
			NamespaceID: "ns-scope-a",
			Visibility:  domain.VisibilityGlobal,
		})
		if err != nil {
			t.Fatalf("Search visibility: %v", err)
		}
		requireEntityHits(t, "visibility filter", byVisibility,
			[]string{"atom-scope-a-global"}, []int{0})

		// No namespace: every matching Alice is resolved, then the owner scope
		// narrows the atoms across both namespaces.
		byOwnerAcrossNamespaces, err := lane.Search(ctx, "Alice", Filter{OwnerAgent: "agent-scope-b"})
		if err != nil {
			t.Fatalf("Search owner across namespaces: %v", err)
		}
		requireEntityHits(t, "owner across namespaces", byOwnerAcrossNamespaces,
			[]string{"atom-scope-a-global", "atom-scope-b-global"},
			[]int{0, 0})

		otherNamespace, err := lane.Search(ctx, "Alice", Filter{NamespaceID: "ns-scope-b"})
		if err != nil {
			t.Fatalf("Search other namespace: %v", err)
		}
		requireEntityHits(t, "other namespace", otherNamespace,
			[]string{"atom-scope-b-global"}, []int{0})
	})

	t.Run("no entity match and hybrid fallback", func(t *testing.T) {
		s := newFTSStore(t)
		seedFTSScope(t, s, "ns-fallback", "agent-fallback")
		textOnly := entityTestAtom("ns-fallback", "agent-fallback", "atom-text-only", "zephyrmarker unique token")
		insertFTSAtom(t, s, textOnly)

		lane := NewEntityLane(s)
		ctx := context.Background()

		hits, err := lane.Search(ctx, "zephyrmarker", Filter{NamespaceID: "ns-fallback"})
		if err != nil {
			t.Fatalf("Search missing entity in namespace: %v", err)
		}
		if hits == nil {
			t.Fatalf("no entity match returned a nil slice, want an empty slice")
		}
		if len(hits) != 0 {
			t.Fatalf("no entity match returned %d hits, want 0", len(hits))
		}

		globalHits, err := lane.Search(ctx, "zephyrmarker", Filter{})
		if err != nil {
			t.Fatalf("Search missing entity globally: %v", err)
		}
		if len(globalHits) != 0 {
			t.Fatalf("global no entity match returned %d hits, want 0", len(globalHits))
		}

		hybrid, err := NewHybridSearcher(s).Search(ctx, "zephyrmarker", Filter{NamespaceID: "ns-fallback"})
		if err != nil {
			t.Fatalf("HybridSearcher fallback: %v", err)
		}
		if len(hybrid) != 1 {
			t.Fatalf("hybrid fallback returned %d hits, want the single FTS hit", len(hybrid))
		}
		if hybrid[0].Atom.ID != "atom-text-only" {
			t.Errorf("hybrid fallback atom = %s, want atom-text-only", hybrid[0].Atom.ID)
		}
		if hybrid[0].Details.FTSRank != 1 || hybrid[0].Details.EntityRank != 0 {
			t.Errorf("hybrid fallback details = %+v, want FTS rank 1 and no entity rank", hybrid[0].Details)
		}
		requireFloat(t, "hybrid fallback score", hybrid[0].Score, 1/float64(RRFK+1))
		requireFloat(t, "hybrid fallback entity contribution", hybrid[0].Details.EntityContribution, 0)
	})

	t.Run("rrf fusion details and order", func(t *testing.T) {
		s := newFTSStore(t)
		seedFTSScope(t, s, "ns-rrf", "agent-rrf")
		alice := insertTestEntity(t, s, domain.Entity{
			ID: "ent-rrf-alice", NamespaceID: "ns-rrf", Name: "Alice",
			Type: domain.EntityPerson,
		})

		both := insertEntityTestAtom(t, s, entityTestAtom("ns-rrf", "agent-rrf", "atom-rrf-both", "Alice leads the atlas project"), alice.ID)
		entityOnly := insertEntityTestAtom(t, s, entityTestAtom("ns-rrf", "agent-rrf", "atom-rrf-entity", "quarterly revenue grew"), alice.ID)
		ftsOnly := insertFTSAtom(t, s, entityTestAtom("ns-rrf", "agent-rrf", "atom-rrf-fts", "Alice appears in the archive"))

		ctx := context.Background()
		filter := Filter{NamespaceID: "ns-rrf"}
		ftsHits, err := NewFTSLane(s).Search(ctx, "Alice", filter)
		if err != nil {
			t.Fatalf("FTS lane: %v", err)
		}
		entityHits, err := NewEntityLane(s).Search(ctx, "Alice", filter)
		if err != nil {
			t.Fatalf("entity lane: %v", err)
		}
		if len(ftsHits) != 2 || len(entityHits) != 2 {
			t.Fatalf("lane sizes = %d fts / %d entity, want 2 / 2", len(ftsHits), len(entityHits))
		}

		ftsRanks := make(map[string]int, len(ftsHits))
		for _, hit := range ftsHits {
			ftsRanks[hit.Atom.ID] = hit.Details.Rank
		}
		entityRanks := make(map[string]int, len(entityHits))
		for _, hit := range entityHits {
			entityRanks[hit.Atom.ID] = hit.Rank
		}

		fused := FuseRRF(ftsHits, entityHits)
		if len(fused) != 3 {
			t.Fatalf("FuseRRF returned %d hits, want 3", len(fused))
		}

		seen := make(map[string]int, len(fused))
		for _, hit := range fused {
			seen[hit.Atom.ID]++
			ftsRank, inFTS := ftsRanks[hit.Atom.ID]
			entityRank, inEntity := entityRanks[hit.Atom.ID]

			if hit.Details.FTSRank != ftsRank {
				t.Errorf("%s FTSRank = %d, want %d", hit.Atom.ID, hit.Details.FTSRank, ftsRank)
			}
			if hit.Details.EntityRank != entityRank {
				t.Errorf("%s EntityRank = %d, want %d", hit.Atom.ID, hit.Details.EntityRank, entityRank)
			}

			wantScore := 0.0
			wantFTSContribution := 0.0
			if inFTS {
				wantFTSContribution = 1 / float64(RRFK+ftsRank)
				wantScore += wantFTSContribution
			}
			wantEntityContribution := 0.0
			if inEntity {
				wantEntityContribution = 1 / float64(RRFK+entityRank)
				wantScore += wantEntityContribution
			}
			requireFloat(t, hit.Atom.ID+" FTS contribution", hit.Details.FTSContribution, wantFTSContribution)
			requireFloat(t, hit.Atom.ID+" entity contribution", hit.Details.EntityContribution, wantEntityContribution)
			requireFloat(t, hit.Atom.ID+" score", hit.Score, wantScore)
		}

		if seen[both.ID] != 1 {
			t.Errorf("atom %s appeared %d times, want exactly once", both.ID, seen[both.ID])
		}
		if seen[entityOnly.ID] != 1 || seen[ftsOnly.ID] != 1 {
			t.Errorf("single-lane atoms appeared %d/%d times, want 1 each", seen[entityOnly.ID], seen[ftsOnly.ID])
		}
		bothFTS := ftsRanks[both.ID]
		bothEntity := entityRanks[both.ID]
		if bothFTS == 0 || bothEntity == 0 {
			t.Fatalf("atom %s missing from a lane: fts rank %d, entity rank %d", both.ID, bothFTS, bothEntity)
		}
		for _, hit := range fused {
			if hit.Atom.ID != both.ID {
				continue
			}
			requireFloat(t, "both-lane details", hit.Details.FTSContribution+hit.Details.EntityContribution, hit.Score)
			want := 1/float64(RRFK+bothFTS) + 1/float64(RRFK+bothEntity)
			requireFloat(t, "both-lane score", hit.Score, want)
		}
		for i := 1; i < len(fused); i++ {
			if fused[i].Score > fused[i-1].Score {
				t.Errorf("fused scores not descending at %d: %v then %v", i, fused[i-1].Score, fused[i].Score)
			}
			if fused[i].Score == fused[i-1].Score && fused[i].Atom.ID < fused[i-1].Atom.ID {
				t.Errorf("equal-score tie not ordered by atom id at %d: %s then %s",
					i, fused[i-1].Atom.ID, fused[i].Atom.ID)
			}
		}

		hybrid, err := NewHybridSearcher(s).Search(ctx, "Alice", filter)
		if err != nil {
			t.Fatalf("HybridSearcher: %v", err)
		}
		if len(hybrid) != len(fused) {
			t.Fatalf("hybrid returned %d hits, want %d", len(hybrid), len(fused))
		}
		for i := range fused {
			if hybrid[i].Atom.ID != fused[i].Atom.ID {
				t.Errorf("hybrid hit %d = %s, want %s", i, hybrid[i].Atom.ID, fused[i].Atom.ID)
			}
			requireFloat(t, "hybrid score", hybrid[i].Score, fused[i].Score)
			if hybrid[i].Details != fused[i].Details {
				t.Errorf("hybrid hit %d details = %+v, want %+v", i, hybrid[i].Details, fused[i].Details)
			}
		}
	})

	t.Run("rrf crafted tie-break and shared atom", func(t *testing.T) {
		fts := []Hit{
			{Atom: domain.Atom{ID: "tie-b"}, Details: ScoreDetails{BM25: -1, Rank: 1}},
			{Atom: domain.Atom{ID: "tie-d"}, Details: ScoreDetails{BM25: -2, Rank: 2}},
		}
		entity := []EntityHit{
			{Atom: domain.Atom{ID: "tie-a"}, Rank: 1, Distance: 0},
		}

		fused := FuseRRF(fts, entity)
		wantIDs := []string{"tie-a", "tie-b", "tie-d"}
		if len(fused) != len(wantIDs) {
			t.Fatalf("FuseRRF returned %d hits, want %d", len(fused), len(wantIDs))
		}
		for i, wantID := range wantIDs {
			if fused[i].Atom.ID != wantID {
				t.Errorf("fused[%d] = %s, want %s", i, fused[i].Atom.ID, wantID)
			}
		}
		requireFloat(t, "tie-a score", fused[0].Score, 1/float64(RRFK+1))
		requireFloat(t, "tie-b score", fused[1].Score, 1/float64(RRFK+1))
		requireFloat(t, "tie-d score", fused[2].Score, 1/float64(RRFK+2))

		shared := FuseRRF(
			[]Hit{{Atom: domain.Atom{ID: "same"}, Details: ScoreDetails{BM25: -1, Rank: 2}}},
			[]EntityHit{{Atom: domain.Atom{ID: "same"}, Rank: 3, Distance: 1}},
		)
		if len(shared) != 1 {
			t.Fatalf("shared atom fused into %d hits, want 1", len(shared))
		}
		if shared[0].Details.FTSRank != 2 || shared[0].Details.EntityRank != 3 {
			t.Errorf("shared details = %+v, want FTS rank 2 and entity rank 3", shared[0].Details)
		}
		requireFloat(t, "shared FTS contribution", shared[0].Details.FTSContribution, 1/float64(RRFK+2))
		requireFloat(t, "shared entity contribution", shared[0].Details.EntityContribution, 1/float64(RRFK+3))
		requireFloat(t, "shared score", shared[0].Score, 1/float64(RRFK+2)+1/float64(RRFK+3))
	})

	t.Run("empty query", func(t *testing.T) {
		s := newFTSStore(t)
		ctx := context.Background()

		for _, query := range []string{"", "   ", "\t\n"} {
			if _, err := NewEntityLane(s).Search(ctx, query, Filter{}); !errors.Is(err, ErrEmptyQuery) {
				t.Errorf("EntityLane.Search(%q) error = %v, want ErrEmptyQuery", query, err)
			}
			if _, err := NewHybridSearcher(s).Search(ctx, query, Filter{}); !errors.Is(err, ErrEmptyQuery) {
				t.Errorf("HybridSearcher.Search(%q) error = %v, want ErrEmptyQuery", query, err)
			}
		}
	})
}

// insertTestEntity stores one entity through the production API.
func insertTestEntity(t *testing.T, s *store.Store, entity domain.Entity) domain.Entity {
	t.Helper()
	stored, err := s.InsertEntity(context.Background(), entity)
	if err != nil {
		t.Fatalf("insert entity %s: %v", entity.ID, err)
	}
	return stored
}

// entityTestAtom returns an active namespace-visible atom with deterministic
// defaults; callers override scope and time fields.
func entityTestAtom(namespaceID, ownerAgent, id, text string) domain.Atom {
	atom := ftsAtom(namespaceID, id, text)
	atom.OwnerAgent = ownerAgent
	return atom
}

// insertEntityTestAtom inserts an atom and links it to entityID.
func insertEntityTestAtom(t *testing.T, s *store.Store, atom domain.Atom, entityID string) domain.Atom {
	t.Helper()
	stored := insertFTSAtom(t, s, atom)
	linkEntityAtom(t, s, stored.ID, entityID)
	return stored
}

// linkEntityAtom associates atomID with entityID as a subject.
func linkEntityAtom(t *testing.T, s *store.Store, atomID, entityID string) {
	t.Helper()
	if err := s.LinkAtomEntity(context.Background(), atomID, entityID, store.AtomEntityRoleSubject); err != nil {
		t.Fatalf("link atom %s to entity %s: %v", atomID, entityID, err)
	}
}

// insertEntityEdge stores one typed relation used by the one-hop expansion.
func insertEntityEdge(t *testing.T, s *store.Store, id, namespaceID, fromEntityID, toEntityID string) {
	t.Helper()
	_, err := s.InsertEdge(context.Background(), domain.Edge{
		ID:           id,
		NamespaceID:  namespaceID,
		FromEntityID: fromEntityID,
		ToEntityID:   toEntityID,
		Predicate:    "related_to",
		Fact:         "test relation",
		Confidence:   0.9,
		RecordedAt:   ftsTestBase.Add(-time.Hour),
	})
	if err != nil {
		t.Fatalf("insert edge %s: %v", id, err)
	}
}

// requireEntityHits compares ordered ids, ranks, and distances.
func requireEntityHits(t *testing.T, label string, hits []EntityHit, wantIDs []string, wantDistances []int) {
	t.Helper()
	if len(hits) != len(wantIDs) {
		t.Fatalf("%s returned %d hits, want %d: %v", label, len(hits), len(wantIDs), entityHitIDs(hits))
	}
	for i, hit := range hits {
		if hit.Atom.ID != wantIDs[i] {
			t.Errorf("%s hit %d = %s, want %s", label, i, hit.Atom.ID, wantIDs[i])
		}
		if hit.Rank != i+1 {
			t.Errorf("%s hit %d rank = %d, want %d", label, i, hit.Rank, i+1)
		}
		if hit.Distance != wantDistances[i] {
			t.Errorf("%s hit %d distance = %d, want %d", label, i, hit.Distance, wantDistances[i])
		}
	}
}

// entityHitIDs returns hit ids in result order.
func entityHitIDs(hits []EntityHit) []string {
	ids := make([]string, 0, len(hits))
	for _, hit := range hits {
		ids = append(ids, hit.Atom.ID)
	}
	return ids
}

// requireFloat compares two floats within a tight tolerance.
func requireFloat(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-12 {
		t.Errorf("%s = %v, want %v", label, got, want)
	}
}
