package store

import (
	"context"
	"testing"
	"time"

	"zmem/internal/domain"
)

func TestV5FactColumnsRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := newAtomTestStore(t)
	const ns = "ns-v5-roundtrip"
	seedNamespace(t, s, ns, "agent-v5")
	seedEntity(t, s, ns, "ent-v5-subject", "v5-subject")

	verified := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Microsecond)
	atom := baseAtom("atom-v5-state", ns)
	atom.Claim.Subject = domain.EntityRef{ID: "ent-v5-subject", Name: "v5-subject"}
	atom.Claim.Predicate = "lives_in"
	atom.FactClass = domain.FactClassState
	atom.VerifiedAt = &verified
	if _, err := s.InsertAtom(ctx, atom); err != nil {
		t.Fatalf("insert state atom: %v", err)
	}

	loaded, err := s.GetAtom(ctx, "atom-v5-state")
	if err != nil {
		t.Fatalf("get state atom: %v", err)
	}
	if loaded.FactClass != domain.FactClassState {
		t.Fatalf("fact_class = %q, want state", loaded.FactClass)
	}
	if loaded.VerifiedAt == nil || !loaded.VerifiedAt.Equal(verified) {
		t.Fatalf("verified_at = %v, want %v", loaded.VerifiedAt, verified)
	}
}

func TestV5RecordVerification(t *testing.T) {
	ctx := context.Background()
	s := newAtomTestStore(t)
	const ns = "ns-v5-verify"
	seedNamespace(t, s, ns, "agent-v5")

	atom := baseAtom("atom-v5-verify", ns)
	atom.FactClass = domain.FactClassState
	if _, err := s.InsertAtom(ctx, atom); err != nil {
		t.Fatalf("insert atom: %v", err)
	}
	if loaded, _ := s.GetAtom(ctx, "atom-v5-verify"); loaded.VerifiedAt != nil {
		t.Fatalf("verified_at = %v, want nil before verification", loaded.VerifiedAt)
	}

	at := time.Now().UTC().Truncate(time.Microsecond)
	if err := s.RecordVerification(ctx, "atom-v5-verify", "agent-v5", at); err != nil {
		t.Fatalf("record verification: %v", err)
	}
	loaded, err := s.GetAtom(ctx, "atom-v5-verify")
	if err != nil {
		t.Fatalf("reload atom: %v", err)
	}
	if loaded.VerifiedAt == nil || !loaded.VerifiedAt.Equal(at) {
		t.Fatalf("verified_at = %v, want %v", loaded.VerifiedAt, at)
	}

	events, err := s.ListEvents(ctx, EventFilter{AtomID: "atom-v5-verify"})
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	found := false
	for _, event := range events {
		if event.Type == domain.MemoryEventVerified {
			found = true
		}
	}
	if !found {
		t.Fatalf("no verified event recorded, got %d events", len(events))
	}
}

func TestV5CrossTrustSlotGate(t *testing.T) {
	ctx := context.Background()
	s := newAtomTestStore(t)
	const ns = "ns-v5-gate"
	seedNamespace(t, s, ns, "agent-v5")
	seedEntity(t, s, ns, "ent-v5-gate", "gate-subject")

	stateAtom := func(id, literal string, trust domain.Trust) domain.Atom {
		atom := baseAtom(id, ns)
		atom.Claim.Subject = domain.EntityRef{ID: "ent-v5-gate", Name: "gate-subject"}
		atom.Claim.Predicate = "lives_in"
		atom.Claim.Object = domain.ClaimObject{Literal: literal, LiteralType: domain.LiteralText}
		atom.Evidence.Span = atom.Text
		atom.Trust = trust
		return atom
	}

	first, err := s.CommitAtom(ctx, stateAtom("atom-v5-user-claims", "Berlin", domain.TrustUser))
	if err != nil {
		t.Fatalf("commit user claim: %v", err)
	}

	tool, err := s.CommitAtom(ctx, stateAtom("atom-v5-tool-claims", "Paris", domain.TrustTool))
	if err != nil {
		t.Fatalf("commit tool claim: %v", err)
	}
	if tool.SupersededID != "" {
		t.Fatalf("cross-trust commit superseded %s, want coexistence", tool.SupersededID)
	}
	if len(tool.Contradicts) != 1 || tool.Contradicts[0] != first.Atom.ID {
		t.Fatalf("cross-trust contradicts = %v, want [%s]", tool.Contradicts, first.Atom.ID)
	}

	active, err := s.ListAtoms(ctx, AtomFilter{NamespaceID: ns})
	if err != nil {
		t.Fatalf("list atoms: %v", err)
	}
	if len(active) != 2 {
		t.Fatalf("active atoms = %d, want both tiers coexisting", len(active))
	}

	sameTier, err := s.CommitAtom(ctx, stateAtom("atom-v5-user-claims-2", "Lyon", domain.TrustUser))
	if err != nil {
		t.Fatalf("commit second user claim: %v", err)
	}
	if sameTier.SupersededID != first.Atom.ID {
		t.Fatalf("same-trust superseded = %q, want %s", sameTier.SupersededID, first.Atom.ID)
	}

	links, err := s.CountContradictionLinks(ctx)
	if err != nil {
		t.Fatalf("count contradiction links: %v", err)
	}
	if links != 1 {
		t.Fatalf("contradiction links = %d, want 1", links)
	}
}

func TestV5SetFactClassification(t *testing.T) {
	ctx := context.Background()
	s := newAtomTestStore(t)
	const ns = "ns-v5-classify"
	seedNamespace(t, s, ns, "agent-v5")

	atom := baseAtom("atom-v5-classify", ns)
	if _, err := s.InsertAtom(ctx, atom); err != nil {
		t.Fatalf("insert atom: %v", err)
	}

	verified := time.Now().UTC()
	if err := s.SetFactClassification(ctx, "atom-v5-classify", domain.FactClassState, &verified, "agent-v5"); err != nil {
		t.Fatalf("set classification: %v", err)
	}
	loaded, err := s.GetAtom(ctx, "atom-v5-classify")
	if err != nil {
		t.Fatalf("reload atom: %v", err)
	}
	if loaded.FactClass != domain.FactClassState {
		t.Fatalf("fact_class = %q, want state", loaded.FactClass)
	}
	if loaded.VerifiedAt == nil {
		t.Fatal("verified_at was not backfilled")
	}
	if err := s.SetFactClassification(ctx, "atom-v5-classify", domain.FactClass("bogus"), nil, "agent-v5"); err == nil {
		t.Fatal("invalid fact_class accepted, want error")
	}
}

func TestV5PruneStaleStates(t *testing.T) {
	ctx := context.Background()
	s := newAtomTestStore(t)
	const ns = "ns-v5-prune"
	seedNamespace(t, s, ns, "agent-v5")

	now := time.Now().UTC()
	old := now.Add(-200 * 24 * time.Hour)
	newState := baseAtom("atom-v5-old-state", ns)
	newState.FactClass = domain.FactClassState
	newState.RecordedAt = old
	newState.ValidFrom = &old
	evergreen := baseAtom("atom-v5-old-evergreen", ns)
	evergreen.RecordedAt = old
	evergreen.ValidFrom = &old
	freshState := baseAtom("atom-v5-fresh-state", ns)
	freshState.FactClass = domain.FactClassState
	for _, atom := range []domain.Atom{newState, evergreen, freshState} {
		if _, err := s.InsertAtom(ctx, atom); err != nil {
			t.Fatalf("insert %s: %v", atom.ID, err)
		}
	}

	report, err := s.Prune(ctx, PruneOptions{
		NamespaceID:    ns,
		StaleState:     true,
		StaleRetention: 180 * 24 * time.Hour,
		Actor:          "agent-v5",
		Now:            now,
	})
	if err != nil {
		t.Fatalf("prune stale: %v", err)
	}
	if report.Expired != 1 {
		t.Fatalf("expired = %d, want only the old state atom", report.Expired)
	}
	if len(report.ExpiredAtomIDs) != 1 || report.ExpiredAtomIDs[0] != newState.ID {
		t.Fatalf("expired ids = %v, want [%s]", report.ExpiredAtomIDs, newState.ID)
	}

	active, err := s.ListAtoms(ctx, AtomFilter{NamespaceID: ns})
	if err != nil {
		t.Fatalf("list atoms: %v", err)
	}
	requireAtomSet(t, "after stale prune", active, evergreen.ID, freshState.ID)
}
