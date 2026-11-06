package retrieval

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"memory-core/internal/domain"
	"memory-core/internal/store"
)

// ftsTestBase is the fixed evaluation instant for validity and expiry cases.
// Using a constant keeps the lane deterministic without wall-clock sleeps.
var ftsTestBase = time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)

func TestFTSLane(t *testing.T) {
	t.Run("validation errors", func(t *testing.T) {
		s := newFTSStore(t)
		lane := NewFTSLane(s)
		ctx := context.Background()

		for _, query := range []string{"", "   ", "\t\n"} {
			if _, err := lane.Search(ctx, query, Filter{}); !errors.Is(err, ErrEmptyQuery) {
				t.Fatalf("Search(%q) error = %v, want ErrEmptyQuery", query, err)
			}
		}
		if _, err := lane.Search(ctx, `"`, Filter{}); !errors.Is(err, ErrInvalidQuery) {
			t.Fatalf(`Search(%q) error = %v, want ErrInvalidQuery`, `"`, err)
		}
	})

	t.Run("exact name and error code lookup", func(t *testing.T) {
		s := newFTSStore(t)
		seedFTSScope(t, s, "ns-exact", "agent-exact")
		atom := ftsAtom("ns-exact", "atom-exact", "Alice reported error E1234 in the parser")
		atom.OwnerAgent = "agent-exact"
		insertFTSAtom(t, s, atom)

		lane := NewFTSLane(s)
		for _, query := range []string{"E1234", "Alice"} {
			hits, err := lane.Search(context.Background(), query, Filter{})
			if err != nil {
				t.Fatalf("Search(%q): %v", query, err)
			}
			if len(hits) != 1 {
				t.Fatalf("Search(%q) returned %d hits, want 1", query, len(hits))
			}
			if hits[0].Atom.ID != "atom-exact" {
				t.Errorf("Search(%q) atom = %s, want atom-exact", query, hits[0].Atom.ID)
			}
			if hits[0].Atom.Text != atom.Text {
				t.Errorf("Search(%q) text = %q, want %q", query, hits[0].Atom.Text, atom.Text)
			}
		}
	})

	t.Run("bm25 ordering and score details", func(t *testing.T) {
		s := newFTSStore(t)
		seedFTSScope(t, s, "ns-bm25", "agent-bm25")

		rare := ftsAtom("ns-bm25", "atom-bm25-rare", "bm25token appears once")
		rare.OwnerAgent = "agent-bm25"
		insertFTSAtom(t, s, rare)

		dense := ftsAtom("ns-bm25", "atom-bm25-dense", "bm25token bm25token bm25token fills this longer document")
		dense.OwnerAgent = "agent-bm25"
		insertFTSAtom(t, s, dense)

		hits, err := NewFTSLane(s).Search(context.Background(), "bm25token", Filter{})
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if len(hits) != 2 {
			t.Fatalf("Search returned %d hits, want 2", len(hits))
		}
		if hits[0].Atom.ID != "atom-bm25-dense" {
			t.Errorf("best hit = %s, want atom-bm25-dense (higher term frequency)", hits[0].Atom.ID)
		}
		for i, hit := range hits {
			if hit.Details.Rank != i+1 {
				t.Errorf("hit %d rank = %d, want %d", i, hit.Details.Rank, i+1)
			}
			if hit.Score != -hit.Details.BM25 {
				t.Errorf("hit %d score = %v, want -bm25 = %v", i, hit.Score, -hit.Details.BM25)
			}
			if i > 0 && hit.Details.BM25 < hits[i-1].Details.BM25 {
				t.Errorf("bm25 not ascending at %d: %v then %v", i, hits[i-1].Details.BM25, hit.Details.BM25)
			}
		}
	})

	t.Run("scope filters", func(t *testing.T) {
		s := newFTSStore(t)
		seedFTSScope(t, s, "ns-a", "agent-a")
		seedFTSScope(t, s, "ns-b", "agent-b")

		privateA := ftsAtom("ns-a", "atom-scope-a-private", "scope marker alpha")
		privateA.OwnerAgent = "agent-a"
		privateA.Visibility = domain.VisibilityPrivate
		insertFTSAtom(t, s, privateA)

		globalA := ftsAtom("ns-a", "atom-scope-a-global", "scope marker beta")
		globalA.OwnerAgent = "agent-a"
		globalA.Visibility = domain.VisibilityGlobal
		insertFTSAtom(t, s, globalA)

		privateB := ftsAtom("ns-b", "atom-scope-b-private", "scope marker gamma")
		privateB.OwnerAgent = "agent-b"
		privateB.Visibility = domain.VisibilityPrivate
		insertFTSAtom(t, s, privateB)

		lane := NewFTSLane(s)
		ctx := context.Background()

		all, err := lane.Search(ctx, "scope", Filter{})
		if err != nil {
			t.Fatalf("Search all namespaces: %v", err)
		}
		requireHitIDs(t, "no filter", all,
			"atom-scope-a-global", "atom-scope-a-private", "atom-scope-b-private")

		inNamespace, err := lane.Search(ctx, "scope", Filter{NamespaceID: "ns-a"})
		if err != nil {
			t.Fatalf("Search namespace: %v", err)
		}
		requireHitIDs(t, "namespace filter", inNamespace,
			"atom-scope-a-global", "atom-scope-a-private")

		byOwner, err := lane.Search(ctx, "scope", Filter{OwnerAgent: "agent-b"})
		if err != nil {
			t.Fatalf("Search owner: %v", err)
		}
		requireHitIDs(t, "owner filter", byOwner, "atom-scope-b-private")

		byVisibility, err := lane.Search(ctx, "scope", Filter{Visibility: domain.VisibilityGlobal})
		if err != nil {
			t.Fatalf("Search visibility: %v", err)
		}
		requireHitIDs(t, "visibility filter", byVisibility, "atom-scope-a-global")

		combined, err := lane.Search(ctx, "scope", Filter{
			NamespaceID: "ns-a",
			OwnerAgent:  "agent-a",
			Visibility:  domain.VisibilityGlobal,
		})
		if err != nil {
			t.Fatalf("Search combined scope: %v", err)
		}
		requireHitIDs(t, "combined scope filter", combined, "atom-scope-a-global")
	})

	t.Run("validity and expiry", func(t *testing.T) {
		s := newFTSStore(t)
		seedFTSScope(t, s, "ns-window", "agent-window")

		visible := ftsAtom("ns-window", "atom-window-visible", "windowmarker visible")
		visible.OwnerAgent = "agent-window"
		visible.RecordedAt = ftsTestBase.Add(-3 * time.Hour)
		validFrom := ftsTestBase.Add(-2 * time.Hour)
		visible.ValidFrom = &validFrom
		insertFTSAtom(t, s, visible)

		pastValidTo := ftsAtom("ns-window", "atom-window-past-valid-to", "windowmarker past valid to")
		pastValidTo.OwnerAgent = "agent-window"
		pastValidTo.RecordedAt = ftsTestBase.Add(-72 * time.Hour)
		from := ftsTestBase.Add(-48 * time.Hour)
		to := ftsTestBase.Add(-24 * time.Hour)
		pastValidTo.ValidFrom = &from
		pastValidTo.ValidTo = &to
		insertFTSAtom(t, s, pastValidTo)

		futureValidFrom := ftsAtom("ns-window", "atom-window-future-valid-from", "windowmarker future valid from")
		futureValidFrom.OwnerAgent = "agent-window"
		futureValidFrom.RecordedAt = ftsTestBase.Add(-time.Hour)
		future := ftsTestBase.Add(24 * time.Hour)
		futureValidFrom.ValidFrom = &future
		insertFTSAtom(t, s, futureValidFrom)

		pastExpires := ftsAtom("ns-window", "atom-window-past-expires", "windowmarker past expires")
		pastExpires.OwnerAgent = "agent-window"
		pastExpires.RecordedAt = ftsTestBase.Add(-48 * time.Hour)
		expiredAt := ftsTestBase.Add(-24 * time.Hour)
		pastExpires.ExpiresAt = &expiredAt
		insertFTSAtom(t, s, pastExpires)

		lane := NewFTSLane(s)
		lane.Now = func() time.Time { return ftsTestBase }
		ctx := context.Background()

		defaultHits, err := lane.Search(ctx, "windowmarker", Filter{})
		if err != nil {
			t.Fatalf("Search default: %v", err)
		}
		requireHitIDs(t, "default validity", defaultHits, "atom-window-visible")

		later := ftsTestBase.Add(48 * time.Hour)
		movedHits, err := lane.Search(ctx, "windowmarker", Filter{At: &later})
		if err != nil {
			t.Fatalf("Search at later instant: %v", err)
		}
		requireHitIDs(t, "filter.At later", movedHits,
			"atom-window-visible", "atom-window-future-valid-from")

		inactiveHits, err := lane.Search(ctx, "windowmarker", Filter{IncludeInactive: true})
		if err != nil {
			t.Fatalf("Search include inactive: %v", err)
		}
		requireHitIDs(t, "include inactive", inactiveHits,
			"atom-window-visible",
			"atom-window-past-valid-to",
			"atom-window-future-valid-from",
			"atom-window-past-expires")
	})

	t.Run("limit and defaults", func(t *testing.T) {
		s := newFTSStore(t)
		seedFTSScope(t, s, "ns-limit", "agent-limit")
		for i := 0; i < 5; i++ {
			atom := ftsAtom("ns-limit", fmt.Sprintf("atom-limit-%d", i), fmt.Sprintf("limitmarker document %d", i))
			atom.OwnerAgent = "agent-limit"
			insertFTSAtom(t, s, atom)
		}

		lane := NewFTSLane(s)
		lane.DefaultLimit = 3
		lane.MaxLimit = 4
		ctx := context.Background()

		defaultHits, err := lane.Search(ctx, "limitmarker", Filter{})
		if err != nil {
			t.Fatalf("Search default limit: %v", err)
		}
		if len(defaultHits) != 3 {
			t.Errorf("default limit returned %d hits, want 3", len(defaultHits))
		}

		nonPositive, err := lane.Search(ctx, "limitmarker", Filter{Limit: -1})
		if err != nil {
			t.Fatalf("Search non-positive limit: %v", err)
		}
		if len(nonPositive) != 3 {
			t.Errorf("limit -1 returned %d hits, want DefaultLimit 3", len(nonPositive))
		}

		capped, err := lane.Search(ctx, "limitmarker", Filter{Limit: 10})
		if err != nil {
			t.Fatalf("Search capped limit: %v", err)
		}
		if len(capped) != 4 {
			t.Errorf("limit 10 returned %d hits, want capped MaxLimit 4", len(capped))
		}

		twoHits, err := lane.Search(ctx, "limitmarker", Filter{Limit: 2})
		if err != nil {
			t.Fatalf("Search limit 2: %v", err)
		}
		if len(twoHits) != 2 {
			t.Errorf("limit 2 returned %d hits, want 2", len(twoHits))
		}
	})

	t.Run("stable id tie-break", func(t *testing.T) {
		s := newFTSStore(t)
		seedFTSScope(t, s, "ns-tie-a", "agent-tie-a")
		seedFTSScope(t, s, "ns-tie-b", "agent-tie-b")

		// Insertion order is deliberately the reverse of atom-id order.
		first := ftsAtom("ns-tie-a", "tiebreak-z", "tiebreak marker identical")
		first.OwnerAgent = "agent-tie-a"
		insertFTSAtom(t, s, first)

		second := ftsAtom("ns-tie-b", "tiebreak-a", "tiebreak marker identical")
		second.OwnerAgent = "agent-tie-b"
		insertFTSAtom(t, s, second)

		hits, err := NewFTSLane(s).Search(context.Background(), "tiebreak", Filter{})
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if len(hits) != 2 {
			t.Fatalf("Search returned %d hits, want 2", len(hits))
		}
		if hits[0].Details.BM25 != hits[1].Details.BM25 {
			t.Errorf("identical texts produced different bm25: %v vs %v", hits[0].Details.BM25, hits[1].Details.BM25)
		}
		if hits[0].Atom.ID != "tiebreak-a" || hits[1].Atom.ID != "tiebreak-z" {
			t.Errorf("tie order = [%s %s], want [tiebreak-a tiebreak-z]", hits[0].Atom.ID, hits[1].Atom.ID)
		}
	})
}

func TestFTSReadDoesNotTakeWriteLock(t *testing.T) {
	s := newFTSStore(t)
	const ns = "ns-fts-read-lock"
	seedFTSScope(t, s, ns, "agent-fts-read-lock")
	atom := ftsAtom(ns, "atom-fts-read-lock", "concurrent marker stays searchable")
	atom.OwnerAgent = "agent-fts-read-lock"
	insertFTSAtom(t, s, atom)

	ctx := context.Background()
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()

	txDone := make(chan error, 1)
	go func() {
		txDone <- s.WithWriteTx(ctx, func(tx *sql.Tx) error {
			close(started)
			<-release
			return nil
		})
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("write transaction did not start")
	}

	type searchResult struct {
		hits []Hit
		err  error
	}
	results := make(chan searchResult, 1)
	go func() {
		hits, err := NewFTSLane(s).Search(ctx, "concurrent", Filter{NamespaceID: ns})
		results <- searchResult{hits: hits, err: err}
	}()

	select {
	case result := <-results:
		if result.err != nil {
			t.Fatalf("Search while a write transaction is held: %v", result.err)
		}
		if len(result.hits) != 1 {
			t.Fatalf("Search while a write transaction is held returned %d hits, want 1", len(result.hits))
		}
		if result.hits[0].Atom.ID != atom.ID {
			t.Errorf("Search hit = %s, want %s", result.hits[0].Atom.ID, atom.ID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Search blocked on the process-wide write lock while a write transaction was held")
	}

	unblock()
	if err := <-txDone; err != nil {
		t.Fatalf("write transaction: %v", err)
	}
}

// newFTSStore opens an isolated database for one subtest.
func newFTSStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "retrieval.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	return s
}

// seedFTSScope inserts one namespace and its agent through raw SQL, which the
// store intentionally does not expose as a production write API.
func seedFTSScope(t *testing.T, s *store.Store, namespaceID, agentID string) {
	t.Helper()
	ctx := context.Background()
	now := ftsTestBase
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO namespaces (id, name, created_at) VALUES (?, ?, ?)`,
			namespaceID, namespaceID, now.UnixMicro()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO agents (id, namespace_id, name, created_at) VALUES (?, ?, ?, ?)`,
			agentID, namespaceID, agentID, now.UnixMicro()); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed namespace %s: %v", namespaceID, err)
	}
}

// ftsAtom returns a valid atom with deterministic defaults; callers override
// text, scope, and time fields.
func ftsAtom(namespaceID, id, text string) domain.Atom {
	return domain.Atom{
		ID:          id,
		NamespaceID: namespaceID,
		Visibility:  domain.VisibilityNamespace,
		Kind:        domain.KindFact,
		Text:        text,
		Claim: domain.Claim{
			Subject:   domain.EntityRef{Name: "Alice"},
			Predicate: "mentions",
			Object:    domain.ClaimObject{Literal: "value", LiteralType: domain.LiteralText},
			Polarity:  domain.PolarityPositive,
		},
		Evidence:   domain.Evidence{Span: text},
		Trust:      domain.TrustUser,
		Confidence: 0.9,
		Importance: 0.5,
		Status:     domain.StatusActive,
		RecordedAt: ftsTestBase.Add(-time.Hour),
	}
}

// insertFTSAtom stores an atom so InsertAtom maintains the FTS projection.
func insertFTSAtom(t *testing.T, s *store.Store, atom domain.Atom) domain.Atom {
	t.Helper()
	stored, err := s.InsertAtom(context.Background(), atom)
	if err != nil {
		t.Fatalf("insert atom %s: %v", atom.ID, err)
	}
	return stored
}

// requireHitIDs compares hit ids as a sorted set.
func requireHitIDs(t *testing.T, label string, hits []Hit, want ...string) {
	t.Helper()
	got := make([]string, 0, len(hits))
	for _, hit := range hits {
		got = append(got, hit.Atom.ID)
	}
	if !sameStringSet(got, want) {
		t.Errorf("%s ids = %v, want %v", label, got, want)
	}
}

// sameStringSet reports whether a and b hold the same ids, ignoring order.
func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	counts := make(map[string]int, len(a))
	for _, value := range a {
		counts[value]++
	}
	for _, value := range b {
		counts[value]--
		if counts[value] < 0 {
			return false
		}
	}
	return true
}
