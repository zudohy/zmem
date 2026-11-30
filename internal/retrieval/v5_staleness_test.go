package retrieval

import (
	"strings"
	"testing"
	"time"

	"zmem/internal/domain"
)

func v5Atom(id string, factClass domain.FactClass, text string) domain.Atom {
	now := time.Now().UTC()
	return domain.Atom{
		ID:          id,
		NamespaceID: "ns-v5",
		Visibility:  domain.VisibilityPrivate,
		Kind:        domain.KindFact,
		Text:        text,
		Claim: domain.Claim{
			Subject:   domain.EntityRef{Name: "v5-subject"},
			Predicate: "likes",
			Object:    domain.ClaimObject{Literal: text, LiteralType: domain.LiteralText},
			Polarity:  domain.PolarityPositive,
		},
		Evidence:   domain.Evidence{Span: text},
		Trust:      domain.TrustUser,
		Confidence: 0.5,
		Importance: 0.5,
		Status:     domain.StatusActive,
		RecordedAt: now,
		FactClass:  factClass,
	}
}

func TestStateStalenessScore(t *testing.T) {
	now := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	horizon := 336 * time.Hour

	evergreen := v5Atom("evergreen", domain.FactClassEvergreen, "durable knowledge")
	if got := StateStaleness(evergreen, now, horizon); got != 0 {
		t.Fatalf("evergreen staleness = %v, want 0", got)
	}

	verified := now.Add(-336 * time.Hour)
	state := v5Atom("state-verified", domain.FactClassState, "schema version is 9")
	state.VerifiedAt = &verified
	if got := StateStaleness(state, now, horizon); got < 0.99 || got > 1.01 {
		t.Fatalf("one-horizon staleness = %v, want 1", got)
	}

	anchor := now.Add(-672 * time.Hour)
	fallback := v5Atom("state-validfrom", domain.FactClassState, "port is 7717")
	fallback.ValidFrom = &anchor
	if got := StateStaleness(fallback, now, horizon); got < 1.99 || got > 2.01 {
		t.Fatalf("valid_from fallback staleness = %v, want 2", got)
	}

	fresh := now
	recent := v5Atom("state-fresh", domain.FactClassState, "fresh state")
	recent.VerifiedAt = &fresh
	if got := StateStaleness(recent, now, horizon); got != 0 {
		t.Fatalf("fresh staleness = %v, want 0", got)
	}
}

func TestBuildAtomsFiltersStaleStates(t *testing.T) {
	now := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	old := now.Add(-700 * 24 * time.Hour)
	fresh := now.Add(-24 * time.Hour)

	staleState := v5Atom("stale-state", domain.FactClassState, "the binary is named mem")
	staleState.VerifiedAt = &old
	freshState := v5Atom("fresh-state", domain.FactClassState, "the schema version is 10")
	freshState.VerifiedAt = &fresh
	freshState.Claim.Qualifiers = map[string]string{"corroborated_by": "watch:schema"}
	unverified := v5Atom("unverified-state", domain.FactClassState, "the listening port is 7717")
	unverified.VerifiedAt = nil
	evergreen := v5Atom("evergreen", domain.FactClassEvergreen, "memory-core is a Go project")
	evergreen.RecordedAt = now

	builder := &ContextBuilder{Now: now}
	block := builder.BuildAtoms([]domain.Atom{staleState, freshState, unverified, evergreen})

	if strings.Contains(block.Text, "the binary is named mem") {
		t.Fatalf("stale state leaked into injection:\n%s", block.Text)
	}
	if !strings.Contains(block.Text, "the schema version is 10") {
		t.Fatalf("fresh state missing from injection:\n%s", block.Text)
	}
	if !strings.Contains(block.Text, "· 已证实") {
		t.Fatalf("verified label missing:\n%s", block.Text)
	}
	if !strings.Contains(block.Text, "· 协同") {
		t.Fatalf("corroboration label missing:\n%s", block.Text)
	}

	overAgeUnverified := v5Atom("over-age-unverified", domain.FactClassState, "the binary name is mem")
	overAgeUnverified.ValidFrom = &old
	overAgeUnverified.RecordedAt = old
	overAgeUnverified.VerifiedAt = nil
	composed := &ContextBuilder{Now: now, StaleInjectLimit: 100}
	composedBlock := composed.BuildAtoms([]domain.Atom{overAgeUnverified})
	if !strings.Contains(composedBlock.Text, "· 超龄未证实") {
		t.Fatalf("combined over-age unverified label missing:\n%s", composedBlock.Text)
	}
	if !strings.Contains(block.Text, "· 未证实") {
		t.Fatalf("unverified label missing:\n%s", block.Text)
	}
	if !strings.Contains(block.Text, "memory-core is a Go project") {
		t.Fatalf("evergreen missing from injection:\n%s", block.Text)
	}
	dropped := map[string]bool{}
	for _, id := range block.DroppedAtomIDs {
		dropped[id] = true
	}
	if !dropped["stale-state"] {
		t.Fatalf("stale-state not in DroppedAtomIDs: %v", block.DroppedAtomIDs)
	}

	raised := &ContextBuilder{Now: now, StaleInjectLimit: 100}
	raisedBlock := raised.BuildAtoms([]domain.Atom{staleState})
	if !strings.Contains(raisedBlock.Text, "the binary is named mem") {
		t.Fatalf("raised limit should keep the stale state visible:\n%s", raisedBlock.Text)
	}
	if !strings.Contains(raisedBlock.Text, "· 超龄") {
		t.Fatalf("over-age label missing under raised limit:\n%s", raisedBlock.Text)
	}
}
