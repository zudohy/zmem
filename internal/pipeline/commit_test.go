package pipeline

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"memory-core/internal/domain"
	"memory-core/internal/store"
)

const (
	commitTestNamespace = "ns-commit"
	commitTestAgent     = "agent-commit"
	commitTestWriters   = 50
)

func TestDedupConflictSupersede(t *testing.T) {
	ctx := context.Background()
	s := openCommitTestStore(t)
	seedCommitTestNamespace(t, s, commitTestNamespace, commitTestAgent)

	entities := []struct {
		id   string
		name string
	}{
		{id: "ent-dedup", name: "Alex"},
		{id: "ent-alice", name: "Alice"},
		{id: "ent-bob", name: "Bob"},
		{id: "ent-cara", name: "Cara"},
		{id: "ent-dave", name: "Dave"},
		{id: "ent-erin", name: "Erin"},
		{id: "ent-frank", name: "Frank"},
		{id: "ent-gina", name: "Gina"},
	}
	for _, entity := range entities {
		if _, err := s.InsertEntity(ctx, domain.Entity{
			ID:          entity.id,
			NamespaceID: commitTestNamespace,
			Name:        entity.name,
			Type:        domain.EntityPerson,
		}); err != nil {
			t.Fatalf("insert entity %s: %v", entity.id, err)
		}
	}

	clock := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	committer := NewCommitter(s)
	committer.Now = func() time.Time { return clock }

	t.Run("exact hash and canonical claim dedup", func(t *testing.T) {
		claim := commitTestLikesClaim("ent-dedup", "Alex", "tea", domain.PolarityPositive)
		candidate := commitTestCandidate("Alex likes tea", domain.KindPreference, claim, nil, nil)
		source := commitTestSource(clock)

		first, err := committer.Commit(ctx, source, candidate)
		if err != nil {
			t.Fatalf("first commit: %v", err)
		}
		if first.Deduped {
			t.Fatal("first commit reported dedup")
		}
		if first.Atom.Version != 1 || first.Atom.RootID != first.Atom.ID {
			t.Fatalf("first atom root/version = %q/%d, want %q/1", first.Atom.RootID, first.Atom.Version, first.Atom.ID)
		}

		duplicate, err := committer.Commit(ctx, source, candidate)
		if err != nil {
			t.Fatalf("exact duplicate commit: %v", err)
		}
		if !duplicate.Deduped {
			t.Fatal("exact duplicate commit was not deduplicated")
		}
		if duplicate.Atom.ID != first.Atom.ID {
			t.Fatalf("exact duplicate atom id = %q, want %q", duplicate.Atom.ID, first.Atom.ID)
		}
		if duplicate.SupersededID != "" {
			t.Fatalf("exact duplicate superseded id = %q, want empty", duplicate.SupersededID)
		}

		canonicalClaim := commitTestLikesClaim("ent-dedup", "Alex", "tea", domain.PolarityPositive)
		canonicalCandidate := commitTestCandidate("Alex really likes tea", domain.KindPreference, canonicalClaim, nil, nil)
		canonical, err := committer.Commit(ctx, source, canonicalCandidate)
		if err != nil {
			t.Fatalf("canonical duplicate commit: %v", err)
		}
		if !canonical.Deduped {
			t.Fatal("canonical duplicate commit was not deduplicated")
		}
		if canonical.Atom.ID != first.Atom.ID {
			t.Fatalf("canonical duplicate atom id = %q, want %q", canonical.Atom.ID, first.Atom.ID)
		}

		active := commitTestFilterAtoms(commitTestListAtoms(t, s, false), "ent-dedup", "likes", true)
		if len(active) != 1 {
			t.Fatalf("active dedup atoms = %d, want 1", len(active))
		}
		events := commitTestEvents(t, s, first.Atom.ID)
		if len(events) != 1 || events[0].Type != domain.MemoryEventCreated {
			t.Fatalf("dedup events = %v, want exactly one created event", commitTestEventTypes(events))
		}
	})

	t.Run("single cardinality supersedes", func(t *testing.T) {
		firstValid := time.Date(2026, 5, 2, 8, 0, 0, 0, time.UTC)
		firstRecorded := firstValid.Add(time.Minute)
		first, err := committer.Commit(ctx, commitTestSource(firstRecorded), commitTestCandidate(
			"Bob lives in Berlin", domain.KindFact,
			commitTestLivesInClaim("ent-bob", "Bob", "Berlin"), &firstValid, nil))
		if err != nil {
			t.Fatalf("first single commit: %v", err)
		}
		if first.SupersededID != "" || first.Deduped {
			t.Fatalf("first single commit superseded=%q deduped=%v, want a fresh insert", first.SupersededID, first.Deduped)
		}
		if first.Atom.SingleSlot != "ent-bob|lives_in" {
			t.Fatalf("first single slot = %q, want ent-bob|lives_in", first.Atom.SingleSlot)
		}

		secondEvent := time.Date(2026, 5, 3, 9, 0, 0, 0, time.UTC)
		secondRecorded := secondEvent.Add(2 * time.Minute)
		secondSource := commitTestSource(secondRecorded)
		secondSource.OccurredAt = &secondEvent
		second, err := committer.Commit(ctx, secondSource, commitTestCandidate(
			"Bob lives in Paris", domain.KindFact,
			commitTestLivesInClaim("ent-bob", "Bob", "Paris"), nil, nil))
		if err != nil {
			t.Fatalf("second single commit: %v", err)
		}
		if second.Deduped {
			t.Fatal("second single commit was deduplicated")
		}
		if second.SupersededID != first.Atom.ID {
			t.Fatalf("second superseded id = %q, want %q", second.SupersededID, first.Atom.ID)
		}
		if second.Atom.Version != 2 {
			t.Fatalf("second version = %d, want 2", second.Atom.Version)
		}
		if second.Atom.RootID != first.Atom.ID {
			t.Fatalf("second root = %q, want %q", second.Atom.RootID, first.Atom.ID)
		}
		if second.Atom.SupersedesID != first.Atom.ID {
			t.Fatalf("second supersedes = %q, want %q", second.Atom.SupersedesID, first.Atom.ID)
		}
		if second.Atom.SingleSlot != "ent-bob|lives_in" {
			t.Fatalf("second single slot = %q, want ent-bob|lives_in", second.Atom.SingleSlot)
		}
		commitTestAssertTime(t, "second event time", second.Atom.EventTime, secondEvent)
		commitTestAssertTime(t, "second valid from", second.Atom.ValidFrom, secondEvent)

		old, err := s.GetAtom(ctx, first.Atom.ID)
		if err != nil {
			t.Fatalf("GetAtom old: %v", err)
		}
		if old.Status != domain.StatusSuperseded {
			t.Fatalf("old status = %q, want superseded", old.Status)
		}
		if old.SupersededBy != second.Atom.ID {
			t.Fatalf("old superseded_by = %q, want %q", old.SupersededBy, second.Atom.ID)
		}
		if old.SingleSlot != "" {
			t.Fatalf("old single_slot = %q, want empty", old.SingleSlot)
		}
		commitTestAssertTime(t, "old valid_to", old.ValidTo, second.Atom.EffectiveValidFrom())
		if old.Text != "Bob lives in Berlin" {
			t.Fatalf("old text = %q, want the original text", old.Text)
		}

		history := commitTestFilterAtoms(commitTestListAtoms(t, s, true), "ent-bob", "lives_in", false)
		if len(history) != 2 {
			t.Fatalf("single history rows = %d, want 2", len(history))
		}
		active := commitTestFilterAtoms(commitTestListAtoms(t, s, false), "ent-bob", "lives_in", true)
		if len(active) != 1 || active[0].ID != second.Atom.ID {
			t.Fatalf("active single atoms = %v, want only %s", commitTestAtomIDs(active), second.Atom.ID)
		}

		firstEvents := commitTestEvents(t, s, first.Atom.ID)
		if len(firstEvents) != 2 ||
			firstEvents[0].Type != domain.MemoryEventCreated ||
			firstEvents[1].Type != domain.MemoryEventSuperseded {
			t.Fatalf("first atom events = %v, want [created superseded]", commitTestEventTypes(firstEvents))
		}
		secondEvents := commitTestEvents(t, s, second.Atom.ID)
		if len(secondEvents) != 1 || secondEvents[0].Type != domain.MemoryEventCreated {
			t.Fatalf("second atom events = %v, want [created]", commitTestEventTypes(secondEvents))
		}
		if firstEvents[1].Seq >= secondEvents[0].Seq {
			t.Fatalf("superseded seq %d must precede created seq %d", firstEvents[1].Seq, secondEvents[0].Seq)
		}
	})

	t.Run("multi cardinality accumulates", func(t *testing.T) {
		tea, err := committer.Commit(ctx, commitTestSource(clock), commitTestCandidate(
			"Alice likes tea", domain.KindPreference,
			commitTestLikesClaim("ent-alice", "Alice", "tea", domain.PolarityPositive), nil, nil))
		if err != nil {
			t.Fatalf("commit tea: %v", err)
		}
		coffee, err := committer.Commit(ctx, commitTestSource(clock.Add(time.Minute)), commitTestCandidate(
			"Alice likes coffee", domain.KindPreference,
			commitTestLikesClaim("ent-alice", "Alice", "coffee", domain.PolarityPositive), nil, nil))
		if err != nil {
			t.Fatalf("commit coffee: %v", err)
		}
		if tea.SupersededID != "" || coffee.SupersededID != "" {
			t.Fatalf("multi commits superseded ids = %q/%q, want empty", tea.SupersededID, coffee.SupersededID)
		}
		history := commitTestFilterAtoms(commitTestListAtoms(t, s, true), "ent-alice", "likes", false)
		if len(history) != 2 {
			t.Fatalf("multi history rows = %d, want 2", len(history))
		}
		for _, atom := range history {
			if atom.Status != domain.StatusActive {
				t.Fatalf("multi atom %s status = %q, want active", atom.ID, atom.Status)
			}
		}
	})

	t.Run("multi contradictions link only when windows overlap", func(t *testing.T) {
		teaPositiveFrom := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		teaPositiveTo := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		teaPositive, err := committer.Commit(ctx, commitTestSource(clock), commitTestCandidate(
			"Cara likes tea", domain.KindPreference,
			commitTestLikesClaim("ent-cara", "Cara", "tea", domain.PolarityPositive), &teaPositiveFrom, &teaPositiveTo))
		if err != nil {
			t.Fatalf("commit positive tea: %v", err)
		}
		teaNegativeFrom := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
		teaNegativeTo := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		teaNegative, err := committer.Commit(ctx, commitTestSource(clock.Add(time.Minute)), commitTestCandidate(
			"Cara does not like tea", domain.KindPreference,
			commitTestLikesClaim("ent-cara", "Cara", "tea", domain.PolarityNegative), &teaNegativeFrom, &teaNegativeTo))
		if err != nil {
			t.Fatalf("commit negative tea: %v", err)
		}
		if len(teaNegative.Contradicts) != 1 || teaNegative.Contradicts[0] != teaPositive.Atom.ID {
			t.Fatalf("negative tea contradictions = %v, want [%s]", teaNegative.Contradicts, teaPositive.Atom.ID)
		}
		teaLink := commitTestContradictLinks(t, s, teaNegative.Atom.ID)
		if len(teaLink) != 1 ||
			teaLink[0].FromAtomID != teaNegative.Atom.ID ||
			teaLink[0].ToAtomID != teaPositive.Atom.ID {
			t.Fatalf("tea contradiction links = %+v, want one from %s to %s",
				teaLink, teaNegative.Atom.ID, teaPositive.Atom.ID)
		}

		coffeePositiveFrom := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
		coffeePositiveTo := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		coffeePositive, err := committer.Commit(ctx, commitTestSource(clock.Add(2*time.Minute)), commitTestCandidate(
			"Cara likes coffee", domain.KindPreference,
			commitTestLikesClaim("ent-cara", "Cara", "coffee", domain.PolarityPositive), &coffeePositiveFrom, &coffeePositiveTo))
		if err != nil {
			t.Fatalf("commit positive coffee: %v", err)
		}
		coffeeNegativeFrom := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
		coffeeNegativeTo := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
		coffeeNegative, err := committer.Commit(ctx, commitTestSource(clock.Add(3*time.Minute)), commitTestCandidate(
			"Cara does not like coffee", domain.KindPreference,
			commitTestLikesClaim("ent-cara", "Cara", "coffee", domain.PolarityNegative), &coffeeNegativeFrom, &coffeeNegativeTo))
		if err != nil {
			t.Fatalf("commit negative coffee: %v", err)
		}
		if len(coffeeNegative.Contradicts) != 0 {
			t.Fatalf("non-overlapping coffee contradictions = %v, want none", coffeeNegative.Contradicts)
		}
		if links := commitTestContradictLinks(t, s, coffeeNegative.Atom.ID); len(links) != 0 {
			t.Fatalf("non-overlapping coffee links = %+v, want none", links)
		}
		if links := commitTestContradictLinks(t, s, coffeePositive.Atom.ID); len(links) != 0 {
			t.Fatalf("non-overlapping positive coffee links = %+v, want none", links)
		}

		juicePositiveFrom := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
		juicePositive, err := committer.Commit(ctx, commitTestSource(clock.Add(4*time.Minute)), commitTestCandidate(
			"Cara likes juice", domain.KindPreference,
			commitTestLikesClaim("ent-cara", "Cara", "juice", domain.PolarityPositive), &juicePositiveFrom, nil))
		if err != nil {
			t.Fatalf("commit positive juice: %v", err)
		}
		juiceNegativeFrom := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		juiceNegative, err := committer.Commit(ctx, commitTestSource(clock.Add(5*time.Minute)), commitTestCandidate(
			"Cara does not like juice", domain.KindPreference,
			commitTestLikesClaim("ent-cara", "Cara", "juice", domain.PolarityNegative), &juiceNegativeFrom, nil))
		if err != nil {
			t.Fatalf("commit negative juice: %v", err)
		}
		if len(juiceNegative.Contradicts) != 1 || juiceNegative.Contradicts[0] != juicePositive.Atom.ID {
			t.Fatalf("open-ended juice contradictions = %v, want [%s]", juiceNegative.Contradicts, juicePositive.Atom.ID)
		}

		active := commitTestFilterAtoms(commitTestListAtoms(t, s, false), "ent-cara", "likes", true)
		if len(active) != 6 {
			t.Fatalf("active contradiction atoms = %d, want 6 (both sides of three pairs)", len(active))
		}
	})

	t.Run("two subjects share a single predicate", func(t *testing.T) {
		dave, err := committer.Commit(ctx, commitTestSource(clock), commitTestCandidate(
			"Dave lives in Rome", domain.KindFact,
			commitTestLivesInClaim("ent-dave", "Dave", "Rome"), nil, nil))
		if err != nil {
			t.Fatalf("commit Dave: %v", err)
		}
		erin, err := committer.Commit(ctx, commitTestSource(clock.Add(time.Minute)), commitTestCandidate(
			"Erin lives in Rome", domain.KindFact,
			commitTestLivesInClaim("ent-erin", "Erin", "Rome"), nil, nil))
		if err != nil {
			t.Fatalf("commit Erin: %v", err)
		}
		if dave.SupersededID != "" || erin.SupersededID != "" {
			t.Fatalf("two-subject superseded ids = %q/%q, want empty", dave.SupersededID, erin.SupersededID)
		}
		if dave.Atom.SingleSlot != "ent-dave|lives_in" || erin.Atom.SingleSlot != "ent-erin|lives_in" {
			t.Fatalf("two-subject slots = %q/%q, want ent-dave|lives_in and ent-erin|lives_in",
				dave.Atom.SingleSlot, erin.Atom.SingleSlot)
		}
		if active := commitTestFilterAtoms(commitTestListAtoms(t, s, false), "ent-dave", "lives_in", true); len(active) != 1 {
			t.Fatalf("Dave active atoms = %d, want 1", len(active))
		}
		if active := commitTestFilterAtoms(commitTestListAtoms(t, s, false), "ent-erin", "lives_in", true); len(active) != 1 {
			t.Fatalf("Erin active atoms = %d, want 1", len(active))
		}
	})

	t.Run("concurrent single predicate commits form one chain", func(t *testing.T) {
		validFrom := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		results, errs := commitTestRunConcurrent(t, commitTestWriters, func(i int) (store.AtomCommitResult, error) {
			city := fmt.Sprintf("City-%02d", i)
			return committer.Commit(ctx,
				commitTestSource(validFrom.Add(time.Duration(i)*time.Microsecond)),
				commitTestCandidate(
					"Frank lives in "+city, domain.KindFact,
					commitTestLivesInClaim("ent-frank", "Frank", city), &validFrom, nil))
		})
		for i, err := range errs {
			if err != nil {
				t.Fatalf("concurrent single commit %d: %v", i, err)
			}
		}

		inserts := 0
		seenIDs := make(map[string]struct{}, len(results))
		for i, result := range results {
			if result.Deduped {
				t.Fatalf("concurrent single commit %d was deduplicated", i)
			}
			if result.SupersededID == "" {
				inserts++
			}
			if result.Atom.Status != domain.StatusActive {
				t.Fatalf("concurrent single commit %d status = %q, want active", i, result.Atom.Status)
			}
			if _, exists := seenIDs[result.Atom.ID]; exists {
				t.Fatalf("concurrent single commit %d reused atom id %s", i, result.Atom.ID)
			}
			seenIDs[result.Atom.ID] = struct{}{}
		}
		if inserts != 1 {
			t.Fatalf("concurrent single inserts = %d, want exactly 1", inserts)
		}

		history := commitTestFilterAtoms(commitTestListAtoms(t, s, true), "ent-frank", "lives_in", false)
		if len(history) != commitTestWriters {
			t.Fatalf("concurrent single history rows = %d, want %d", len(history), commitTestWriters)
		}
		versions := make(map[int]domain.Atom, len(history))
		for _, atom := range history {
			if _, exists := versions[atom.Version]; exists {
				t.Fatalf("duplicate version %d in single chain", atom.Version)
			}
			versions[atom.Version] = atom
		}
		if len(versions) != commitTestWriters {
			t.Fatalf("distinct versions = %d, want %d", len(versions), commitTestWriters)
		}
		rootID := versions[1].RootID
		for version := 1; version <= commitTestWriters; version++ {
			atom, ok := versions[version]
			if !ok {
				t.Fatalf("missing version %d in single chain", version)
			}
			if atom.RootID != rootID {
				t.Fatalf("version %d root = %q, want %q", version, atom.RootID, rootID)
			}
			if version == 1 {
				if atom.SupersedesID != "" {
					t.Fatalf("version 1 supersedes = %q, want empty", atom.SupersedesID)
				}
			} else if atom.SupersedesID != versions[version-1].ID {
				t.Fatalf("version %d supersedes = %q, want %q", version, atom.SupersedesID, versions[version-1].ID)
			}
			if version < commitTestWriters {
				next := versions[version+1]
				if atom.Status != domain.StatusSuperseded {
					t.Fatalf("version %d status = %q, want superseded", version, atom.Status)
				}
				if atom.SupersededBy != next.ID {
					t.Fatalf("version %d superseded_by = %q, want %q", version, atom.SupersededBy, next.ID)
				}
				if atom.SingleSlot != "" {
					t.Fatalf("version %d single_slot = %q, want empty", version, atom.SingleSlot)
				}
				commitTestAssertTime(t, fmt.Sprintf("version %d valid_to", version), atom.ValidTo, next.EffectiveValidFrom())
				continue
			}
			if atom.Status != domain.StatusActive {
				t.Fatalf("version %d status = %q, want active", version, atom.Status)
			}
			if atom.SupersededBy != "" {
				t.Fatalf("active version superseded_by = %q, want empty", atom.SupersededBy)
			}
			if atom.SingleSlot != "ent-frank|lives_in" {
				t.Fatalf("active version single_slot = %q, want ent-frank|lives_in", atom.SingleSlot)
			}
			if atom.ValidTo != nil {
				t.Fatalf("active version valid_to = %v, want nil", atom.ValidTo)
			}
		}
		active := commitTestFilterAtoms(commitTestListAtoms(t, s, false), "ent-frank", "lives_in", true)
		if len(active) != 1 || active[0].ID != versions[commitTestWriters].ID {
			t.Fatalf("concurrent single active atoms = %v, want only %s",
				commitTestAtomIDs(active), versions[commitTestWriters].ID)
		}

		created, superseded := 0, 0
		for _, event := range commitTestListEvents(t, s) {
			if _, tracked := seenIDs[event.AtomID]; !tracked {
				continue
			}
			switch event.Type {
			case domain.MemoryEventCreated:
				created++
			case domain.MemoryEventSuperseded:
				superseded++
			}
		}
		if created != commitTestWriters || superseded != commitTestWriters-1 {
			t.Fatalf("concurrent single events created=%d superseded=%d, want %d/%d",
				created, superseded, commitTestWriters, commitTestWriters-1)
		}
	})

	t.Run("concurrent multi writes accumulate", func(t *testing.T) {
		validFrom := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
		results, errs := commitTestRunConcurrent(t, commitTestWriters, func(i int) (store.AtomCommitResult, error) {
			object := fmt.Sprintf("object-%02d", i)
			return committer.Commit(ctx,
				commitTestSource(validFrom.Add(time.Duration(i)*time.Microsecond)),
				commitTestCandidate(
					"Gina likes "+object, domain.KindPreference,
					commitTestLikesClaim("ent-gina", "Gina", object, domain.PolarityPositive), &validFrom, nil))
		})
		for i, err := range errs {
			if err != nil {
				t.Fatalf("concurrent multi commit %d: %v", i, err)
			}
		}

		seenIDs := make(map[string]struct{}, len(results))
		for i, result := range results {
			if result.Deduped || result.SupersededID != "" {
				t.Fatalf("concurrent multi commit %d deduped=%v superseded=%q, want a fresh insert",
					i, result.Deduped, result.SupersededID)
			}
			if len(result.Contradicts) != 0 {
				t.Fatalf("concurrent multi commit %d contradictions = %v, want none", i, result.Contradicts)
			}
			if result.Atom.Version != 1 || result.Atom.RootID != result.Atom.ID {
				t.Fatalf("concurrent multi commit %d root/version = %q/%d, want %q/1",
					i, result.Atom.RootID, result.Atom.Version, result.Atom.ID)
			}
			if _, exists := seenIDs[result.Atom.ID]; exists {
				t.Fatalf("concurrent multi commit %d reused atom id %s", i, result.Atom.ID)
			}
			seenIDs[result.Atom.ID] = struct{}{}
		}

		history := commitTestFilterAtoms(commitTestListAtoms(t, s, true), "ent-gina", "likes", false)
		if len(history) != commitTestWriters {
			t.Fatalf("concurrent multi rows = %d, want %d", len(history), commitTestWriters)
		}
		objects := make(map[string]struct{}, len(history))
		for _, atom := range history {
			if atom.Status != domain.StatusActive {
				t.Fatalf("concurrent multi atom %s status = %q, want active", atom.ID, atom.Status)
			}
			objects[atom.Claim.Object.Literal] = struct{}{}
		}
		if len(objects) != commitTestWriters {
			t.Fatalf("concurrent multi distinct objects = %d, want %d", len(objects), commitTestWriters)
		}
	})
}

func openCommitTestStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "memory.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	return s
}

func seedCommitTestNamespace(t *testing.T, s *store.Store, namespaceID, agentID string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().UnixMicro()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO namespaces (id, name, created_at) VALUES (?, ?, ?)`,
			namespaceID, namespaceID, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO agents (id, namespace_id, name, created_at) VALUES (?, ?, ?, ?)`,
			agentID, namespaceID, agentID, now)
		return err
	})
	if err != nil {
		t.Fatalf("seed commit namespace %s: %v", namespaceID, err)
	}
}

func commitTestSource(recordedAt time.Time) domain.SourceEvent {
	return domain.SourceEvent{
		ID:          fmt.Sprintf("src-%d", recordedAt.UnixNano()),
		NamespaceID: commitTestNamespace,
		AgentID:     commitTestAgent,
		Type:        domain.SourceMessage,
		Content:     "source content",
		Trust:       domain.TrustUser,
		RecordedAt:  recordedAt,
	}
}

func commitTestCandidate(text string, kind domain.Kind, claim domain.Claim, validFrom, validTo *time.Time) NormalizedCandidate {
	cardinality := domain.CardinalityMulti
	if claim.Predicate == "lives_in" {
		cardinality = domain.CardinalitySingle
	}
	return NormalizedCandidate{
		AtomCandidate: AtomCandidate{
			Text:       text,
			Kind:       kind,
			Claim:      claim,
			Evidence:   domain.Evidence{Span: text},
			Trust:      domain.TrustUser,
			Confidence: 0.9,
			Importance: 0.5,
		},
		Predicate:   claim.Predicate,
		Cardinality: cardinality,
		ValidFrom:   validFrom,
		ValidTo:     validTo,
	}
}

func commitTestLivesInClaim(subjectID, subjectName, city string) domain.Claim {
	return domain.Claim{
		Subject:   domain.EntityRef{ID: subjectID, Name: subjectName},
		Predicate: "lives_in",
		Object:    domain.ClaimObject{Literal: city, LiteralType: domain.LiteralText},
		Polarity:  domain.PolarityPositive,
	}
}

func commitTestLikesClaim(subjectID, subjectName, object string, polarity domain.Polarity) domain.Claim {
	return domain.Claim{
		Subject:   domain.EntityRef{ID: subjectID, Name: subjectName},
		Predicate: "likes",
		Object:    domain.ClaimObject{Literal: object, LiteralType: domain.LiteralText},
		Polarity:  polarity,
	}
}

func commitTestListAtoms(t *testing.T, s *store.Store, includeInactive bool) []domain.Atom {
	t.Helper()
	atoms, err := s.ListAtoms(context.Background(), store.AtomFilter{
		NamespaceID:     commitTestNamespace,
		IncludeInactive: includeInactive,
	})
	if err != nil {
		t.Fatalf("ListAtoms: %v", err)
	}
	return atoms
}

func commitTestFilterAtoms(atoms []domain.Atom, subjectID, predicate string, activeOnly bool) []domain.Atom {
	filtered := make([]domain.Atom, 0, len(atoms))
	for _, atom := range atoms {
		if atom.Claim.Subject.ID != subjectID || atom.Claim.Predicate != predicate {
			continue
		}
		if activeOnly && atom.Status != domain.StatusActive {
			continue
		}
		filtered = append(filtered, atom)
	}
	return filtered
}

func commitTestEvents(t *testing.T, s *store.Store, atomID string) []domain.MemoryEvent {
	t.Helper()
	events, err := s.ListEvents(context.Background(), store.EventFilter{AtomID: atomID})
	if err != nil {
		t.Fatalf("ListEvents for %s: %v", atomID, err)
	}
	return events
}

func commitTestListEvents(t *testing.T, s *store.Store) []domain.MemoryEvent {
	t.Helper()
	events, err := s.ListEvents(context.Background(), store.EventFilter{NamespaceID: commitTestNamespace})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	return events
}

func commitTestEventTypes(events []domain.MemoryEvent) []domain.MemoryEventType {
	types := make([]domain.MemoryEventType, 0, len(events))
	for _, event := range events {
		types = append(types, event.Type)
	}
	return types
}

func commitTestLinks(t *testing.T, s *store.Store, atomID string) []domain.AtomLink {
	t.Helper()
	links, err := s.ListAtomLinks(context.Background(), atomID)
	if err != nil {
		t.Fatalf("ListAtomLinks for %s: %v", atomID, err)
	}
	return links
}

func commitTestContradictLinks(t *testing.T, s *store.Store, atomID string) []domain.AtomLink {
	t.Helper()
	links := commitTestLinks(t, s, atomID)
	contradictions := make([]domain.AtomLink, 0)
	for _, link := range links {
		if link.Type == domain.LinkContradicts {
			contradictions = append(contradictions, link)
		}
	}
	return contradictions
}

func commitTestAssertTime(t *testing.T, label string, got *time.Time, want time.Time) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s = nil, want %v", label, want)
	}
	if got.UnixMicro() != want.UnixMicro() {
		t.Fatalf("%s = %v, want %v", label, got, want)
	}
}

func commitTestAtomIDs(atoms []domain.Atom) []string {
	ids := make([]string, 0, len(atoms))
	for _, atom := range atoms {
		ids = append(ids, atom.ID)
	}
	return ids
}

func commitTestRunConcurrent(t *testing.T, count int, commit func(i int) (store.AtomCommitResult, error)) ([]store.AtomCommitResult, []error) {
	t.Helper()
	results := make([]store.AtomCommitResult, count)
	errs := make([]error, count)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = commit(i)
		}(i)
	}
	close(start)
	wg.Wait()
	return results, errs
}
