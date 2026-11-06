package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"memory-core/internal/domain"
)

func TestAtomVersionChain(t *testing.T) {
	ctx := context.Background()
	s := newAtomTestStore(t)
	const ns = "ns-chain"
	seedNamespace(t, s, ns, "agent-chain")
	seedEntity(t, s, ns, "ent-alice", "Alice")

	v1 := baseAtom("atom-chain-v1", ns)
	v1.OwnerAgent = "agent-chain"
	v1.Text = "Alice lives in Berlin"
	v1.Claim.Subject = domain.EntityRef{ID: "ent-alice", Name: "Alice"}
	v1.Claim.Predicate = "lives_in"
	v1.Claim.Object = domain.ClaimObject{Literal: "Berlin", LiteralType: domain.LiteralText}
	v1.Evidence.Span = v1.Text

	first, err := s.InsertAtom(ctx, v1)
	if err != nil {
		t.Fatalf("InsertAtom v1: %v", err)
	}
	if first.Version != 1 {
		t.Errorf("first version = %d, want 1", first.Version)
	}
	if first.RootID != first.ID {
		t.Errorf("first root_id = %q, want %q", first.RootID, first.ID)
	}
	if first.SingleSlot != "ent-alice|lives_in" {
		t.Errorf("first single_slot = %q, want ent-alice|lives_in", first.SingleSlot)
	}
	if len(first.ContentHash) != sha256.Size*2 {
		t.Errorf("first content_hash length = %d, want %d", len(first.ContentHash), sha256.Size*2)
	}
	if first.ValidFrom == nil {
		t.Fatal("first valid_from is nil, want Normalize to derive it")
	}

	v2 := baseAtom("atom-chain-v2", ns)
	v2.OwnerAgent = "agent-chain"
	v2.RecordedAt = first.RecordedAt.Add(time.Minute)
	v2.Text = "Alice lives in Paris"
	v2.Claim.Subject = domain.EntityRef{ID: "ent-alice", Name: "Alice"}
	v2.Claim.Predicate = "lives_in"
	v2.Claim.Object = domain.ClaimObject{Literal: "Paris", LiteralType: domain.LiteralText}
	v2.Evidence.Span = v2.Text

	second, err := s.SupersedeAtom(ctx, first.ID, v2, "agent-chain")
	if err != nil {
		t.Fatalf("SupersedeAtom v1 -> v2: %v", err)
	}
	if second.Version != 2 {
		t.Errorf("second version = %d, want 2", second.Version)
	}
	if second.RootID != first.ID {
		t.Errorf("second root_id = %q, want %q", second.RootID, first.ID)
	}
	if second.SupersedesID != first.ID {
		t.Errorf("second supersedes_id = %q, want %q", second.SupersedesID, first.ID)
	}
	if second.ID != v2.ID {
		t.Errorf("second id = %q, want %q", second.ID, v2.ID)
	}

	v3 := baseAtom("atom-chain-v3", ns)
	v3.OwnerAgent = "agent-chain"
	v3.RecordedAt = second.RecordedAt.Add(time.Minute)
	v3.Text = "Alice lives in Rome"
	v3.Claim.Subject = domain.EntityRef{ID: "ent-alice", Name: "Alice"}
	v3.Claim.Predicate = "lives_in"
	v3.Claim.Object = domain.ClaimObject{Literal: "Rome", LiteralType: domain.LiteralText}
	v3.Evidence.Span = v3.Text

	third, err := s.SupersedeAtom(ctx, second.ID, v3, "agent-chain")
	if err != nil {
		t.Fatalf("SupersedeAtom v2 -> v3: %v", err)
	}
	if third.Version != 3 {
		t.Errorf("third version = %d, want 3", third.Version)
	}
	if third.RootID != first.ID {
		t.Errorf("third root_id = %q, want %q", third.RootID, first.ID)
	}
	if third.SupersedesID != second.ID {
		t.Errorf("third supersedes_id = %q, want %q", third.SupersedesID, second.ID)
	}
	if third.Status != domain.StatusActive {
		t.Errorf("third status = %q, want active", third.Status)
	}

	oldFirst, err := s.GetAtom(ctx, first.ID)
	if err != nil {
		t.Fatalf("GetAtom v1: %v", err)
	}
	if oldFirst.Status != domain.StatusSuperseded {
		t.Errorf("v1 status = %q, want superseded", oldFirst.Status)
	}
	if oldFirst.SupersededBy != second.ID {
		t.Errorf("v1 superseded_by = %q, want %q", oldFirst.SupersededBy, second.ID)
	}
	if oldFirst.SingleSlot != "" {
		t.Errorf("superseded v1 single_slot = %q, want empty", oldFirst.SingleSlot)
	}
	if oldFirst.ValidTo == nil || second.ValidFrom == nil || oldFirst.ValidTo.UnixMicro() != second.ValidFrom.UnixMicro() {
		t.Errorf("v1 valid_to = %v, want v2 valid_from %v", oldFirst.ValidTo, second.ValidFrom)
	}
	if oldFirst.Text != "Alice lives in Berlin" {
		t.Errorf("v1 text = %q, want the original text (never rewritten)", oldFirst.Text)
	}

	oldSecond, err := s.GetAtom(ctx, second.ID)
	if err != nil {
		t.Fatalf("GetAtom v2: %v", err)
	}
	if oldSecond.Status != domain.StatusSuperseded {
		t.Errorf("v2 status = %q, want superseded", oldSecond.Status)
	}
	if oldSecond.SupersededBy != third.ID {
		t.Errorf("v2 superseded_by = %q, want %q", oldSecond.SupersededBy, third.ID)
	}
	if oldSecond.ValidTo == nil || third.ValidFrom == nil || oldSecond.ValidTo.UnixMicro() != third.ValidFrom.UnixMicro() {
		t.Errorf("v2 valid_to = %v, want v3 valid_from %v", oldSecond.ValidTo, third.ValidFrom)
	}

	active, err := s.ListAtoms(ctx, AtomFilter{NamespaceID: ns})
	if err != nil {
		t.Fatalf("ListAtoms active: %v", err)
	}
	requireAtomSet(t, "active list", active, third.ID)

	all, err := s.ListAtoms(ctx, AtomFilter{NamespaceID: ns, IncludeInactive: true})
	if err != nil {
		t.Fatalf("ListAtoms all: %v", err)
	}
	requireAtomSet(t, "all versions", all, first.ID, second.ID, third.ID)
	versions := map[string]int{}
	for _, atom := range all {
		versions[atom.ID] = atom.Version
	}
	for id, want := range map[string]int{first.ID: 1, second.ID: 2, third.ID: 3} {
		if versions[id] != want {
			t.Errorf("version of %s = %d, want %d", id, versions[id], want)
		}
	}

	var created, superseded int
	if err := s.db.QueryRow(`SELECT count(*) FROM memory_events WHERE namespace_id = ? AND type = 'created'`, ns).Scan(&created); err != nil {
		t.Fatalf("count created events: %v", err)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM memory_events WHERE namespace_id = ? AND type = 'superseded'`, ns).Scan(&superseded); err != nil {
		t.Fatalf("count superseded events: %v", err)
	}
	if created != 3 || superseded != 2 {
		t.Errorf("event counts created=%d superseded=%d, want 3 and 2", created, superseded)
	}

	var minSeq, maxSeq, distinct, rows int64
	if err := s.db.QueryRow(`
SELECT MIN(seq), MAX(seq), COUNT(DISTINCT seq), COUNT(*) FROM memory_events WHERE namespace_id = ?`, ns).
		Scan(&minSeq, &maxSeq, &distinct, &rows); err != nil {
		t.Fatalf("summarize events: %v", err)
	}
	if rows != 5 || distinct != 5 || minSeq != 1 || maxSeq != 5 {
		t.Errorf("event seq summary rows=%d distinct=%d range=[%d,%d], want 5/5/[1,5]", rows, distinct, minSeq, maxSeq)
	}

	wantEventTypes := map[string][]string{
		first.ID:  {"created", "superseded"},
		second.ID: {"created", "superseded"},
		third.ID:  {"created"},
	}
	for atomID, want := range wantEventTypes {
		eventRows, err := s.db.Query(`SELECT type FROM memory_events WHERE atom_id = ? ORDER BY seq`, atomID)
		if err != nil {
			t.Fatalf("query events for %s: %v", atomID, err)
		}
		var got []string
		for eventRows.Next() {
			var eventType string
			if err := eventRows.Scan(&eventType); err != nil {
				t.Fatalf("scan event for %s: %v", atomID, err)
			}
			got = append(got, eventType)
		}
		if err := eventRows.Err(); err != nil {
			t.Fatalf("iterate events for %s: %v", atomID, err)
		}
		if err := eventRows.Close(); err != nil {
			t.Fatalf("close events for %s: %v", atomID, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("events for %s = %v, want %v", atomID, got, want)
		}
	}
}

func TestAtomConcurrentInserts(t *testing.T) {
	ctx := context.Background()
	s := newAtomTestStore(t)
	const ns = "ns-concurrent"
	seedNamespace(t, s, ns, "agent-concurrent")

	const writers = 50
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		failures []error
		locked   []string
	)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			atom := baseAtom(fmt.Sprintf("atom-concurrent-%02d", i), ns)
			atom.OwnerAgent = "agent-concurrent"
			atom.RecordedAt = atom.RecordedAt.Add(time.Duration(i) * time.Microsecond)
			if _, err := s.InsertAtom(ctx, atom); err != nil {
				mu.Lock()
				failures = append(failures, fmt.Errorf("writer %d: %w", i, err))
				if strings.Contains(strings.ToLower(err.Error()), "database is locked") {
					locked = append(locked, err.Error())
				}
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()

	if len(locked) != 0 {
		t.Fatalf("%d writers hit \"database is locked\": %v", len(locked), locked)
	}
	if len(failures) != 0 {
		t.Fatalf("%d/%d inserts failed: %v", len(failures), writers, failures)
	}

	var atoms, events, versionOne, nonVersionOne int
	if err := s.db.QueryRow(`SELECT count(*) FROM memory_atoms WHERE namespace_id = ?`, ns).Scan(&atoms); err != nil {
		t.Fatalf("count atoms: %v", err)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM memory_events WHERE namespace_id = ? AND type = 'created'`, ns).Scan(&events); err != nil {
		t.Fatalf("count created events: %v", err)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM memory_atoms WHERE namespace_id = ? AND version = 1`, ns).Scan(&versionOne); err != nil {
		t.Fatalf("count version-1 atoms: %v", err)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM memory_atoms WHERE namespace_id = ? AND version <> 1`, ns).Scan(&nonVersionOne); err != nil {
		t.Fatalf("count non-version-1 atoms: %v", err)
	}
	if atoms != writers {
		t.Errorf("atom rows = %d, want %d", atoms, writers)
	}
	if events != writers {
		t.Errorf("created events = %d, want %d", events, writers)
	}
	if versionOne != writers || nonVersionOne != 0 {
		t.Errorf("version distribution = %d v1 / %d other, want %d/0", versionOne, nonVersionOne, writers)
	}
}

func TestSingleSlotPolicy(t *testing.T) {
	ctx := context.Background()
	s := newAtomTestStore(t)
	const ns = "ns-slot"
	seedNamespace(t, s, ns, "agent-slot")
	seedEntity(t, s, ns, "ent-alice", "Alice")
	seedEntity(t, s, ns, "ent-bob", "Bob")

	livesIn := func(id, subjectID, subjectName, city string) domain.Atom {
		atom := baseAtom(id, ns)
		atom.OwnerAgent = "agent-slot"
		atom.Claim.Subject = domain.EntityRef{ID: subjectID, Name: subjectName}
		atom.Claim.Predicate = "lives_in"
		atom.Claim.Object = domain.ClaimObject{Literal: city, LiteralType: domain.LiteralText}
		atom.Text = subjectName + " lives in " + city
		atom.Evidence.Span = atom.Text
		return atom
	}

	aliceBerlin, err := s.InsertAtom(ctx, livesIn("atom-slot-alice-berlin", "ent-alice", "Alice", "Berlin"))
	if err != nil {
		t.Fatalf("insert Alice/Berlin: %v", err)
	}
	if aliceBerlin.SingleSlot != "ent-alice|lives_in" {
		t.Errorf("Alice slot = %q, want ent-alice|lives_in", aliceBerlin.SingleSlot)
	}

	bobParis, err := s.InsertAtom(ctx, livesIn("atom-slot-bob-paris", "ent-bob", "Bob", "Paris"))
	if err != nil {
		t.Fatalf("insert Bob/Paris (distinct subject must not collide): %v", err)
	}
	if bobParis.SingleSlot != "ent-bob|lives_in" {
		t.Errorf("Bob slot = %q, want ent-bob|lives_in", bobParis.SingleSlot)
	}

	_, err = s.InsertAtom(ctx, livesIn("atom-slot-alice-paris", "ent-alice", "Alice", "Paris"))
	if err == nil {
		t.Fatal("second active Alice/lives_in was accepted, want single-slot conflict")
	}
	if !errors.Is(err, ErrSingleSlotConflict) {
		t.Fatalf("second active Alice/lives_in error = %v, want ErrSingleSlotConflict", err)
	}

	duplicate := baseAtom("atom-slot-duplicate", ns)
	duplicate.OwnerAgent = "agent-slot"
	duplicate.Text = "Alice likes Berlin"
	duplicate.Claim.Subject = domain.EntityRef{ID: "ent-alice", Name: "Alice"}
	duplicate.Claim.Predicate = "likes"
	duplicate.Claim.Object = domain.ClaimObject{Literal: "Berlin", LiteralType: domain.LiteralText}
	duplicate.Evidence.Span = duplicate.Text
	duplicate.ContentHash = aliceBerlin.ContentHash
	_, err = s.InsertAtom(ctx, duplicate)
	if !errors.Is(err, ErrDuplicateAtom) {
		t.Fatalf("duplicate content hash error = %v, want ErrDuplicateAtom", err)
	}

	if err := s.UpdateAtomStatus(ctx, aliceBerlin.ID, domain.StatusDeleted, "agent-slot"); err != nil {
		t.Fatalf("delete Alice/Berlin: %v", err)
	}
	deleted, err := s.GetAtom(ctx, aliceBerlin.ID)
	if err != nil {
		t.Fatalf("GetAtom deleted Alice/Berlin: %v", err)
	}
	if deleted.Status != domain.StatusDeleted {
		t.Errorf("deleted status = %q, want deleted", deleted.Status)
	}
	if deleted.SingleSlot != "" {
		t.Errorf("deleted single_slot = %q, want empty", deleted.SingleSlot)
	}

	aliceParis, err := s.InsertAtom(ctx, livesIn("atom-slot-alice-paris-2", "ent-alice", "Alice", "Paris"))
	if err != nil {
		t.Fatalf("re-add Alice/Paris after delete: %v", err)
	}

	if err := s.UpdateAtomStatus(ctx, aliceParis.ID, domain.StatusExpired, "agent-slot"); err != nil {
		t.Fatalf("expire Alice/Paris: %v", err)
	}
	if _, err := s.InsertAtom(ctx, livesIn("atom-slot-alice-berlin-2", "ent-alice", "Alice", "Berlin")); err != nil {
		t.Fatalf("re-add Alice/Berlin after expire: %v", err)
	}

	if err := s.UpdateAtomStatus(ctx, bobParis.ID, domain.StatusActive, "agent-slot"); !errors.Is(err, ErrAtomStatusUnchanged) {
		t.Errorf("no-op restore error = %v, want ErrAtomStatusUnchanged", err)
	}
	if err := s.UpdateAtomStatus(ctx, bobParis.ID, domain.Status("bogus"), "agent-slot"); !errors.Is(err, domain.ErrInvalidStatus) {
		t.Errorf("unknown status error = %v, want domain.ErrInvalidStatus", err)
	}
}

func TestSingleSlotNameOnlySubjects(t *testing.T) {
	ctx := context.Background()
	s := newAtomTestStore(t)
	const ns = "ns-slot-name-only"
	seedNamespace(t, s, ns, "agent-slot-name-only")
	seedEntity(t, s, ns, "ent-carol", "Carol")
	seedEntity(t, s, ns, "ent-dave", "Dave")

	livesIn := func(id, subjectID, subjectName, city string) domain.Atom {
		atom := baseAtom(id, ns)
		atom.OwnerAgent = "agent-slot-name-only"
		atom.Claim.Subject = domain.EntityRef{ID: subjectID, Name: subjectName}
		atom.Claim.Predicate = "lives_in"
		atom.Claim.Object = domain.ClaimObject{Literal: city, LiteralType: domain.LiteralText}
		atom.Text = subjectName + " lives in " + city
		atom.Evidence.Span = atom.Text
		return atom
	}

	alice, err := s.InsertAtom(ctx, livesIn("atom-name-only-alice", "", "Alice", "Oslo"))
	if err != nil {
		t.Fatalf("insert Alice/Oslo: %v", err)
	}
	bob, err := s.InsertAtom(ctx, livesIn("atom-name-only-bob", "", "Bob", "Rome"))
	if err != nil {
		t.Fatalf("insert Bob/Rome: %v", err)
	}

	for _, tc := range []struct {
		name string
		id   string
	}{
		{name: "Alice", id: alice.ID},
		{name: "Bob", id: bob.ID},
	} {
		got, err := s.GetAtom(ctx, tc.id)
		if err != nil {
			t.Fatalf("GetAtom %s: %v", tc.name, err)
		}
		if got.Status != domain.StatusActive {
			t.Errorf("%s status = %q, want active", tc.name, got.Status)
		}
		if got.SingleSlot != "" {
			t.Errorf("%s single_slot = %q, want empty for a name-only subject", tc.name, got.SingleSlot)
		}
		if got.SupersededBy != "" {
			t.Errorf("%s superseded_by = %q, want empty", tc.name, got.SupersededBy)
		}
		if got.SupersedesID != "" {
			t.Errorf("%s supersedes_id = %q, want empty", tc.name, got.SupersedesID)
		}
	}

	active, err := s.ListAtoms(ctx, AtomFilter{NamespaceID: ns})
	if err != nil {
		t.Fatalf("ListAtoms: %v", err)
	}
	requireAtomSet(t, "name-only active atoms", active, alice.ID, bob.ID)

	carol, err := s.InsertAtom(ctx, livesIn("atom-name-only-carol", "ent-carol", "Carol", "Paris"))
	if err != nil {
		t.Fatalf("insert Carol/Paris: %v", err)
	}
	if carol.SingleSlot != "ent-carol|lives_in" {
		t.Errorf("Carol slot = %q, want ent-carol|lives_in", carol.SingleSlot)
	}
	dave, err := s.InsertAtom(ctx, livesIn("atom-name-only-dave", "ent-dave", "Dave", "Rome"))
	if err != nil {
		t.Fatalf("insert Dave/Rome: %v", err)
	}
	if dave.SingleSlot != "ent-dave|lives_in" {
		t.Errorf("Dave slot = %q, want ent-dave|lives_in", dave.SingleSlot)
	}
	_, err = s.InsertAtom(ctx, livesIn("atom-name-only-carol-again", "ent-carol", "Carol", "Berlin"))
	if !errors.Is(err, ErrSingleSlotConflict) {
		t.Fatalf("second active Carol/lives_in error = %v, want ErrSingleSlotConflict", err)
	}
}

func TestAtomFilters(t *testing.T) {
	ctx := context.Background()
	s := newAtomTestStore(t)
	const (
		nsA = "ns-filter-a"
		nsB = "ns-filter-b"
	)
	seedNamespace(t, s, nsA, "agent-a", "agent-b")
	seedNamespace(t, s, nsB, "agent-c")

	now := time.Now().UTC()
	twoHoursAgo := now.Add(-2 * time.Hour)
	oneHourAgo := now.Add(-time.Hour)
	oneHourAhead := now.Add(time.Hour)
	twoHoursAhead := now.Add(2 * time.Hour)

	makeAtom := func(id, ns, owner string, visibility domain.Visibility, recorded time.Time) domain.Atom {
		atom := baseAtom(id, ns)
		atom.OwnerAgent = owner
		atom.Visibility = visibility
		atom.RecordedAt = recorded
		return atom
	}

	a1 := makeAtom("atom-filter-a1", nsA, "agent-a", domain.VisibilityPrivate, twoHoursAgo)
	a1.ValidFrom = &twoHoursAgo
	a1.ValidTo = &oneHourAhead
	if _, err := s.InsertAtom(ctx, a1); err != nil {
		t.Fatalf("insert a1: %v", err)
	}

	a2 := makeAtom("atom-filter-a2", nsA, "agent-a", domain.VisibilityNamespace, twoHoursAgo)
	a2.ValidFrom = &twoHoursAgo
	a2.ValidTo = &oneHourAgo
	if _, err := s.InsertAtom(ctx, a2); err != nil {
		t.Fatalf("insert a2: %v", err)
	}

	a3 := makeAtom("atom-filter-a3", nsA, "agent-b", domain.VisibilityGlobal, twoHoursAgo)
	a3.ExpiresAt = &oneHourAgo
	if _, err := s.InsertAtom(ctx, a3); err != nil {
		t.Fatalf("insert a3: %v", err)
	}

	a4 := makeAtom("atom-filter-a4", nsA, "agent-b", domain.VisibilityPrivate, now)
	a4.Status = domain.StatusCandidate
	a4.ExpiresAt = &twoHoursAhead
	if _, err := s.InsertAtom(ctx, a4); err != nil {
		t.Fatalf("insert a4: %v", err)
	}

	a5 := makeAtom("atom-filter-a5", nsA, "agent-a", domain.VisibilityPrivate, now)
	if _, err := s.InsertAtom(ctx, a5); err != nil {
		t.Fatalf("insert a5: %v", err)
	}
	if err := s.UpdateAtomStatus(ctx, a5.ID, domain.StatusDeleted, "agent-a"); err != nil {
		t.Fatalf("delete a5: %v", err)
	}

	b1 := makeAtom("atom-filter-b1", nsB, "agent-c", domain.VisibilityPrivate, now)
	if _, err := s.InsertAtom(ctx, b1); err != nil {
		t.Fatalf("insert b1: %v", err)
	}

	list := func(label string, filter AtomFilter) []domain.Atom {
		t.Helper()
		atoms, err := s.ListAtoms(ctx, filter)
		if err != nil {
			t.Fatalf("ListAtoms %s: %v", label, err)
		}
		return atoms
	}

	requireAtomSet(t, "namespace default", list("namespace default", AtomFilter{NamespaceID: nsA}), a1.ID, a2.ID, a3.ID)
	requireAtomSet(t, "validity", list("validity", AtomFilter{NamespaceID: nsA, ValidAt: &now}), a1.ID)
	requireAtomSet(t, "owner", list("owner", AtomFilter{OwnerAgent: "agent-a"}), a1.ID, a2.ID)
	requireAtomSet(t, "owner inactive", list("owner inactive", AtomFilter{OwnerAgent: "agent-a", IncludeInactive: true}), a1.ID, a2.ID, a5.ID)
	requireAtomSet(t, "visibility namespace", list("visibility namespace", AtomFilter{NamespaceID: nsA, Visibility: domain.VisibilityNamespace}), a2.ID)
	requireAtomSet(t, "visibility global", list("visibility global", AtomFilter{Visibility: domain.VisibilityGlobal}), a3.ID)
	requireAtomSet(t, "deleted without inactive", list("deleted without inactive", AtomFilter{NamespaceID: nsA, Status: domain.StatusDeleted}))
	requireAtomSet(t, "deleted with inactive", list("deleted with inactive", AtomFilter{NamespaceID: nsA, Status: domain.StatusDeleted, IncludeInactive: true}), a5.ID)
	requireAtomSet(t, "all in namespace", list("all in namespace", AtomFilter{NamespaceID: nsA, IncludeInactive: true}), a1.ID, a2.ID, a3.ID, a4.ID, a5.ID)
	requireAtomSet(t, "other namespace", list("other namespace", AtomFilter{NamespaceID: nsB}), b1.ID)

	limited := list("limited", AtomFilter{NamespaceID: nsA, IncludeInactive: true, Limit: 2})
	if len(limited) != 2 {
		t.Errorf("limited list returned %d rows, want 2", len(limited))
	}
}

func TestAtomTrustRounding(t *testing.T) {
	ctx := context.Background()
	s := newAtomTestStore(t)
	const ns = "ns-trust"
	seedNamespace(t, s, ns, "agent-trust")
	seedEntity(t, s, ns, "ent-user", "User")
	seedEntity(t, s, ns, "ent-berlin", "Berlin")
	seedSourceEvent(t, s, ns, "agent-trust", "src-trust")

	recorded := time.Now().UTC()
	eventTime := recorded.Add(-time.Hour)
	validFrom := recorded.Add(-30 * time.Minute)
	validTo := recorded.Add(24 * time.Hour)
	expiresAt := recorded.Add(48 * time.Hour)
	lastAccessed := recorded.Add(-10 * time.Minute)

	atom := domain.Atom{
		ID:          "atom-trust",
		NamespaceID: ns,
		OwnerAgent:  "agent-trust",
		Visibility:  domain.VisibilityNamespace,
		Kind:        domain.KindDecision,
		Text:        "  User   decided   to move to Berlin  ",
		Claim: domain.Claim{
			Subject:   domain.EntityRef{ID: "ent-user", Name: "User", Type: domain.EntityPerson},
			Predicate: "lives_in",
			Object: domain.ClaimObject{
				Entity: &domain.EntityRef{ID: "ent-berlin", Name: "Berlin", Type: domain.EntityPlace},
			},
			Qualifiers: map[string]string{"since": "2024", "reason": "work"},
			Polarity:   domain.PolarityNegative,
		},
		Evidence: domain.Evidence{
			SourceEventID: "src-trust",
			Span:          "User decided to move to Berlin",
			Start:         3,
			End:           30,
		},
		Trust:        domain.TrustTool,
		Confidence:   0.87,
		Importance:   0.42,
		Status:       domain.StatusActive,
		EventTime:    &eventTime,
		ValidFrom:    &validFrom,
		ValidTo:      &validTo,
		RecordedAt:   recorded,
		ExpiresAt:    &expiresAt,
		LastAccessed: &lastAccessed,
		AccessCount:  7,
		ContentHash:  "custom-hash-123",
		SingleSlot:   "caller|cannot-override",
	}

	inserted, err := s.InsertAtom(ctx, atom)
	if err != nil {
		t.Fatalf("InsertAtom: %v", err)
	}
	if inserted.ContentHash != "custom-hash-123" {
		t.Errorf("supplied content_hash = %q, want it honored", inserted.ContentHash)
	}
	if inserted.SingleSlot != "ent-user|lives_in" {
		t.Errorf("derived single_slot = %q, want ent-user|lives_in", inserted.SingleSlot)
	}

	got, err := s.GetAtom(ctx, atom.ID)
	if err != nil {
		t.Fatalf("GetAtom: %v", err)
	}
	if got.RootID != atom.ID || got.Version != 1 {
		t.Errorf("root/version = %q/%d, want %q/1", got.RootID, got.Version, atom.ID)
	}
	if got.NamespaceID != ns || got.OwnerAgent != "agent-trust" {
		t.Errorf("namespace/owner = %q/%q, want %q/agent-trust", got.NamespaceID, got.OwnerAgent, ns)
	}
	if got.Visibility != domain.VisibilityNamespace || got.Kind != domain.KindDecision {
		t.Errorf("visibility/kind = %q/%q, want namespace/decision", got.Visibility, got.Kind)
	}
	if got.Text != atom.Text {
		t.Errorf("text = %q, want %q (original text is stored unchanged)", got.Text, atom.Text)
	}
	if got.Trust != domain.TrustTool {
		t.Errorf("trust = %q, want tool", got.Trust)
	}
	if got.Confidence != atom.Confidence || got.Importance != atom.Importance {
		t.Errorf("confidence/importance = %v/%v, want %v/%v", got.Confidence, got.Importance, atom.Confidence, atom.Importance)
	}
	if got.Status != domain.StatusActive {
		t.Errorf("status = %q, want active", got.Status)
	}
	if got.Claim.Subject.ID != "ent-user" || got.Claim.Subject.Name != "User" {
		t.Errorf("subject = %+v, want id ent-user name User", got.Claim.Subject)
	}
	if got.Claim.Predicate != "lives_in" {
		t.Errorf("predicate = %q, want lives_in", got.Claim.Predicate)
	}
	if got.Claim.Object.Entity == nil || got.Claim.Object.Entity.ID != "ent-berlin" {
		t.Errorf("object entity = %+v, want ent-berlin", got.Claim.Object.Entity)
	}
	if got.Claim.Object.Literal != "" || got.Claim.Object.LiteralType != "" {
		t.Errorf("object literal = %q/%q, want empty for an entity object", got.Claim.Object.Literal, got.Claim.Object.LiteralType)
	}
	if got.Claim.Polarity != domain.PolarityNegative {
		t.Errorf("polarity = %q, want negative", got.Claim.Polarity)
	}
	if !reflect.DeepEqual(got.Claim.Qualifiers, atom.Claim.Qualifiers) {
		t.Errorf("qualifiers = %v, want %v", got.Claim.Qualifiers, atom.Claim.Qualifiers)
	}
	if got.Evidence.SourceEventID != "src-trust" || got.Evidence.Span != atom.Evidence.Span ||
		got.Evidence.Start != 3 || got.Evidence.End != 30 {
		t.Errorf("evidence = %+v, want the full source/span/start/end round-trip", got.Evidence)
	}
	if got.AccessCount != 7 {
		t.Errorf("access_count = %d, want 7", got.AccessCount)
	}

	assertTimePtr(t, "event_time", got.EventTime, atom.EventTime)
	assertTimePtr(t, "valid_from", got.ValidFrom, atom.ValidFrom)
	assertTimePtr(t, "valid_to", got.ValidTo, atom.ValidTo)
	assertTimePtr(t, "expires_at", got.ExpiresAt, atom.ExpiresAt)
	assertTimePtr(t, "last_accessed", got.LastAccessed, atom.LastAccessed)
	if got.RecordedAt.UnixMicro() != atom.RecordedAt.UnixMicro() {
		t.Errorf("recorded_at = %v, want %v", got.RecordedAt, atom.RecordedAt)
	}

	second := baseAtom("atom-trust-second", ns)
	second.OwnerAgent = "agent-trust"
	second.Text = "  User   likes   tea  "
	second.Claim = domain.Claim{
		Subject:    domain.EntityRef{Name: "User"},
		Predicate:  "likes",
		Object:     domain.ClaimObject{Literal: "tea", LiteralType: domain.LiteralText},
		Qualifiers: map[string]string{},
		Polarity:   domain.PolarityPositive,
	}
	second.Evidence.Span = "User likes tea"
	secondInserted, err := s.InsertAtom(ctx, second)
	if err != nil {
		t.Fatalf("InsertAtom second: %v", err)
	}
	sum := sha256.Sum256([]byte("User likes tea"))
	if want := hex.EncodeToString(sum[:]); secondInserted.ContentHash != want {
		t.Errorf("computed content_hash = %q, want SHA-256 of normalized text %q", secondInserted.ContentHash, want)
	}
	if secondInserted.SingleSlot != "" {
		t.Errorf("multi predicate single_slot = %q, want empty", secondInserted.SingleSlot)
	}

	third := baseAtom("atom-trust-third", ns)
	third.OwnerAgent = "agent-trust"
	third.Text = "User prefers 42"
	third.Claim.Predicate = "prefers"
	third.Claim.Object = domain.ClaimObject{Literal: "42", LiteralType: domain.LiteralNumber}
	third.Evidence.Span = third.Text
	if _, err := s.InsertAtom(ctx, third); err != nil {
		t.Fatalf("InsertAtom third: %v", err)
	}
	thirdGot, err := s.GetAtom(ctx, third.ID)
	if err != nil {
		t.Fatalf("GetAtom third: %v", err)
	}
	if thirdGot.Claim.Object.Literal != "42" || thirdGot.Claim.Object.LiteralType != domain.LiteralNumber {
		t.Errorf("literal object = %q/%q, want 42/number", thirdGot.Claim.Object.Literal, thirdGot.Claim.Object.LiteralType)
	}
}

func newAtomTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "memory.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func seedNamespace(t *testing.T, s *Store, namespaceID string, agentIDs ...string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMicro()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO namespaces (id, name, created_at) VALUES (?, ?, ?)`,
			namespaceID, namespaceID, now); err != nil {
			return err
		}
		for _, agentID := range agentIDs {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO agents (id, namespace_id, name, created_at) VALUES (?, ?, ?, ?)`,
				agentID, namespaceID, agentID, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed namespace %s: %v", namespaceID, err)
	}
}

func seedEntity(t *testing.T, s *Store, namespaceID, entityID, name string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMicro()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO entities (id, namespace_id, name, canonical_name, type, created_at, updated_at)
			 VALUES (?, ?, ?, ?, 'person', ?, ?)`,
			entityID, namespaceID, name, strings.ToLower(name), now, now)
		return err
	})
	if err != nil {
		t.Fatalf("seed entity %s: %v", entityID, err)
	}
}

func seedSourceEvent(t *testing.T, s *Store, namespaceID, agentID, eventID string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMicro()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO source_events
			     (id, namespace_id, agent_id, type, content, content_hash, trust, recorded_at)
			 VALUES (?, ?, ?, 'message', 'User decided to move to Berlin', ?, 'user', ?)`,
			eventID, namespaceID, agentID, "source-"+eventID, now)
		return err
	})
	if err != nil {
		t.Fatalf("seed source event %s: %v", eventID, err)
	}
}

func baseAtom(id, namespaceID string) domain.Atom {
	now := time.Now().UTC()
	return domain.Atom{
		ID:          id,
		NamespaceID: namespaceID,
		Visibility:  domain.VisibilityPrivate,
		Kind:        domain.KindFact,
		Text:        "atom " + id,
		Claim: domain.Claim{
			Subject:   domain.EntityRef{Name: "subject-" + id},
			Predicate: "likes",
			Object:    domain.ClaimObject{Literal: "value-" + id, LiteralType: domain.LiteralText},
			Polarity:  domain.PolarityPositive,
		},
		Evidence:   domain.Evidence{Span: "atom " + id},
		Trust:      domain.TrustUser,
		Confidence: 0.5,
		Importance: 0.5,
		Status:     domain.StatusActive,
		RecordedAt: now,
	}
}

func requireAtomSet(t *testing.T, label string, atoms []domain.Atom, want ...string) {
	t.Helper()
	got := make([]string, 0, len(atoms))
	for _, atom := range atoms {
		got = append(got, atom.ID)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("%s returned ids %v, want %v", label, got, want)
	}
}

func assertTimePtr(t *testing.T, name string, got, want *time.Time) {
	t.Helper()
	switch {
	case want == nil && got == nil:
		return
	case want == nil:
		t.Errorf("%s = %v, want nil", name, got)
	case got == nil:
		t.Errorf("%s = nil, want %v", name, want)
	case got.UnixMicro() != want.UnixMicro():
		t.Errorf("%s = %v (UnixMicro %d), want %v (UnixMicro %d)", name, got, got.UnixMicro(), want, want.UnixMicro())
	}
}
