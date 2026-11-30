package retrieval

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"zmem/internal/domain"
	"zmem/internal/store"
)

// decayTestNow is the fixed evaluation instant for every decay case. Using a
// constant keeps the scorer deterministic without wall-clock dependence.
var decayTestNow = time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)

// decayTestAtom builds a minimal atom for pure scoring cases. Only ID,
// RecordedAt, and the optional access fields matter to the scorer.
func decayTestAtom(id string) domain.Atom {
	return domain.Atom{
		ID:         id,
		Text:       "decay " + id,
		RecordedAt: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
	}
}

// decayTestPtr returns a pointer to a copy of at.
func decayTestPtr(at time.Time) *time.Time {
	return &at
}

func TestDecayExplain(t *testing.T) {
	const halfLife = 30 * 24 * time.Hour

	newScorer := func(halfLife time.Duration) *DecayScorer {
		scorer := NewDecayScorer(halfLife)
		scorer.Now = func() time.Time { return decayTestNow }
		return scorer
	}

	t.Run("factor bounds and monotonicity", func(t *testing.T) {
		scorer := newScorer(halfLife)
		references := []time.Time{
			decayTestNow,
			decayTestNow.Add(-halfLife),
			decayTestNow.Add(-5 * halfLife),
		}
		wantMultipliers := []float64{
			1.5,
			0.3 + 1.2*math.Exp(-1),
			0.3 + 1.2*math.Exp(-5),
		}
		wantDays := []float64{0, 30, 150}

		multipliers := make([]float64, 0, len(references))
		for i, reference := range references {
			atom := decayTestAtom(fmt.Sprintf("atom-decay-factor-%d", i))
			atom.LastAccessed = decayTestPtr(reference)

			details := scorer.Score(atom)
			if details.Neutral {
				t.Fatalf("reference %v reported neutral, want decayed", reference)
			}
			if details.Multiplier < 0.3 || details.Multiplier > 1.5 {
				t.Errorf("multiplier at %v = %v, want in [0.3, 1.5]", reference, details.Multiplier)
			}
			requireFloat(t, fmt.Sprintf("multiplier at reference %d", i), details.Multiplier, wantMultipliers[i])
			requireFloat(t, fmt.Sprintf("days at reference %d", i), details.Days, wantDays[i])
			if details.HalfLifeDays != 30 {
				t.Errorf("HalfLifeDays = %v, want 30", details.HalfLifeDays)
			}
			if details.Reference.UnixMicro() != reference.UnixMicro() {
				t.Errorf("Reference = %v, want %v", details.Reference, reference)
			}
			multipliers = append(multipliers, details.Multiplier)
		}

		if multipliers[0] != 1.5 {
			t.Errorf("now multiplier = %v, want exactly 1.5", multipliers[0])
		}
		if math.Abs(multipliers[1]-0.7416) > 0.001 {
			t.Errorf("one-half-life multiplier = %v, want approx 0.7416", multipliers[1])
		}
		if multipliers[2] <= 0.3 || multipliers[2] > 0.31 {
			t.Errorf("five-half-life multiplier = %v, want near 0.3 but above the clamp", multipliers[2])
		}
		for i := 1; i < len(multipliers); i++ {
			if multipliers[i] >= multipliers[i-1] {
				t.Errorf("multipliers not strictly decreasing at %d: %v then %v", i, multipliers[i-1], multipliers[i])
			}
		}
	})

	t.Run("configurable half-life changes the multiplier", func(t *testing.T) {
		atom := decayTestAtom("atom-decay-half-life")
		atom.LastAccessed = decayTestPtr(decayTestNow.Add(-7 * 24 * time.Hour))

		short := newScorer(7 * 24 * time.Hour).Score(atom)
		long := newScorer(365 * 24 * time.Hour).Score(atom)

		if short.HalfLifeDays != 7 || long.HalfLifeDays != 365 {
			t.Errorf("half-life days = %v and %v, want 7 and 365", short.HalfLifeDays, long.HalfLifeDays)
		}
		if short.Multiplier >= long.Multiplier {
			t.Errorf("shorter half-life multiplier = %v, longer = %v; want shorter to decay faster", short.Multiplier, long.Multiplier)
		}
		requireFloat(t, "seven-day half-life multiplier", short.Multiplier, 0.3+1.2*math.Exp(-1))
		if def := NewDecayScorer(0); def.HalfLife != 30*24*time.Hour {
			t.Errorf("non-positive half-life fallback = %v, want 30 days", def.HalfLife)
		}
	})

	t.Run("recorded-at fallback when access count is positive", func(t *testing.T) {
		scorer := newScorer(halfLife)
		recordedAt := decayTestNow.Add(-halfLife)
		atom := decayTestAtom("atom-decay-recorded")
		atom.RecordedAt = recordedAt
		atom.AccessCount = 3

		details := scorer.Score(atom)
		if details.Neutral {
			t.Fatal("positive access count reported neutral, want decayed")
		}
		if details.Reference.UnixMicro() != recordedAt.UnixMicro() {
			t.Errorf("Reference = %v, want RecordedAt %v", details.Reference, recordedAt)
		}
		if math.Abs(details.Multiplier-0.7416) > 0.001 {
			t.Errorf("multiplier = %v, want approx 0.7416", details.Multiplier)
		}
	})

	t.Run("missing access stats are exactly neutral", func(t *testing.T) {
		scorer := newScorer(halfLife)
		atom := decayTestAtom("atom-decay-neutral")
		atom.RecordedAt = decayTestNow.Add(-1000 * time.Hour)

		details := scorer.Score(atom)
		if details.Multiplier != 1.0 {
			t.Errorf("neutral multiplier = %v, want exactly 1.0", details.Multiplier)
		}
		if !details.Neutral {
			t.Error("Neutral = false, want true")
		}
		if details.Days != 0 || !details.Reference.IsZero() {
			t.Errorf("neutral details Days=%v Reference=%v, want zero values", details.Days, details.Reference)
		}
	})

	t.Run("future access clamps days to zero", func(t *testing.T) {
		scorer := newScorer(halfLife)
		future := decayTestNow.Add(48 * time.Hour)
		atom := decayTestAtom("atom-decay-future")
		atom.LastAccessed = decayTestPtr(future)

		details := scorer.Score(atom)
		if details.Days != 0 {
			t.Errorf("Days = %v, want 0 for a future reference", details.Days)
		}
		if details.Multiplier != 1.5 {
			t.Errorf("Multiplier = %v, want exactly 1.5", details.Multiplier)
		}
		if details.Neutral {
			t.Error("future access reported neutral, want decayed")
		}
	})

	t.Run("ranking explanation and stable ordering", func(t *testing.T) {
		scorer := newScorer(halfLife)
		recent := decayTestAtom("atom-decay-recent")
		recent.LastAccessed = decayTestPtr(decayTestNow.Add(-time.Hour))
		old := decayTestAtom("atom-decay-old")
		old.LastAccessed = decayTestPtr(decayTestNow.Add(-10 * halfLife))

		hits := []FusedHit{
			{Atom: old, Score: 0.8, Details: FusionDetails{FTSRank: 1}},
			{Atom: recent, Score: 0.8, Details: FusionDetails{FTSRank: 2}},
		}
		inputCopy := append([]FusedHit(nil), hits...)

		scored := scorer.Apply(hits)
		if len(scored) != 2 {
			t.Fatalf("Apply returned %d hits, want 2", len(scored))
		}
		if scored[0].Atom.ID != recent.ID {
			t.Errorf("top hit = %s, want recent %s", scored[0].Atom.ID, recent.ID)
		}
		for i, hit := range scored {
			requireFloat(t, fmt.Sprintf("scored hit %d score", i), hit.Score, hit.BaseScore*hit.Decay.Multiplier)
			if hit.Decay.Multiplier <= 0 || hit.Decay.Multiplier > 1.5 {
				t.Errorf("hit %d multiplier = %v, want 0 < m <= 1.5", i, hit.Decay.Multiplier)
			}
			if hit.Decay.Reference.IsZero() {
				t.Errorf("hit %d has no decay reference", i)
			}
		}
		if scored[0].Decay.Days <= 0 || scored[0].Decay.Days >= 1 {
			t.Errorf("recent Days = %v, want (0,1)", scored[0].Decay.Days)
		}
		requireFloat(t, "old hit days", scored[1].Decay.Days, 300)
		if !reflect.DeepEqual(hits, inputCopy) {
			t.Error("Apply mutated its input hits")
		}

		// Equal final scores fall back to ascending atom id, not input order.
		tieHits := []FusedHit{
			{Atom: decayTestAtom("atom-decay-tie-b"), Score: 1.0},
			{Atom: decayTestAtom("atom-decay-tie-a"), Score: 1.0},
		}
		tied := scorer.Apply(tieHits)
		if len(tied) != 2 {
			t.Fatalf("tie Apply returned %d hits, want 2", len(tied))
		}
		if tied[0].Atom.ID != "atom-decay-tie-a" || tied[1].Atom.ID != "atom-decay-tie-b" {
			t.Errorf("tie order = [%s %s], want ascending atom id", tied[0].Atom.ID, tied[1].Atom.ID)
		}

		ftsHits := []Hit{
			{Atom: old, Score: 1.0, Details: ScoreDetails{BM25: -1, Rank: 1}},
			{Atom: recent, Score: 1.0, Details: ScoreDetails{BM25: -1, Rank: 2}},
		}
		ftsCopy := append([]Hit(nil), ftsHits...)
		ftsScored := scorer.ApplyFTS(ftsHits)
		if len(ftsScored) != 2 || ftsScored[0].Atom.ID != recent.ID {
			t.Errorf("ApplyFTS top hit = %v, want recent", ftsScored)
		}
		for i, hit := range ftsScored {
			requireFloat(t, fmt.Sprintf("fts scored hit %d score", i), hit.Score, hit.BaseScore*hit.Decay.Multiplier)
		}
		if !reflect.DeepEqual(ftsHits, ftsCopy) {
			t.Error("ApplyFTS mutated its input hits")
		}

		if empty := scorer.Apply(nil); empty == nil || len(empty) != 0 {
			t.Errorf("Apply(nil) = %#v, want empty non-nil slice", empty)
		}
		if empty := scorer.ApplyFTS(nil); empty == nil || len(empty) != 0 {
			t.Errorf("ApplyFTS(nil) = %#v, want empty non-nil slice", empty)
		}
	})

	t.Run("record access updates stats events and decay reference", func(t *testing.T) {
		ctx := context.Background()
		s := newFTSStore(t)
		const namespaceID = "ns-decay-access"
		const actor = "agent-decay-access"
		seedFTSScope(t, s, namespaceID, actor)

		atom := ftsAtom(namespaceID, "atom-decay-access", "decay access statistics")
		atom.OwnerAgent = actor
		stored, err := s.InsertAtom(ctx, atom)
		if err != nil {
			t.Fatalf("InsertAtom: %v", err)
		}
		before, err := s.GetAtom(ctx, stored.ID)
		if err != nil {
			t.Fatalf("GetAtom before access: %v", err)
		}

		first := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
		if err := s.RecordAccess(ctx, []string{stored.ID}, actor, first); err != nil {
			t.Fatalf("RecordAccess first: %v", err)
		}
		afterFirst, err := s.GetAtom(ctx, stored.ID)
		if err != nil {
			t.Fatalf("GetAtom after first access: %v", err)
		}
		if afterFirst.LastAccessed == nil || afterFirst.LastAccessed.UnixMicro() != first.UnixMicro() {
			t.Errorf("LastAccessed = %v, want %v", afterFirst.LastAccessed, first)
		}
		if afterFirst.AccessCount != 1 {
			t.Errorf("AccessCount = %d, want 1", afterFirst.AccessCount)
		}
		events := decayAccessedEvents(t, s, stored.ID)
		if len(events) != 1 {
			t.Fatalf("accessed events after first call = %d, want 1", len(events))
		}
		if events[0].ActorAgent != actor {
			t.Errorf("accessed event actor = %q, want %q", events[0].ActorAgent, actor)
		}
		if events[0].Type != domain.MemoryEventAccessed {
			t.Errorf("event type = %q, want %q", events[0].Type, domain.MemoryEventAccessed)
		}
		for _, key := range []string{"text", "body", "secret", "span"} {
			if _, found := events[0].Data[key]; found {
				t.Errorf("accessed event data contains body key %q: %v", key, events[0].Data)
			}
		}
		if body := fmt.Sprint(events[0].Data); strings.Contains(body, stored.Text) {
			t.Errorf("accessed event data leaked atom text: %v", events[0].Data)
		}

		second := first.Add(10 * 24 * time.Hour)
		if err := s.RecordAccess(ctx, []string{stored.ID}, actor, second); err != nil {
			t.Fatalf("RecordAccess second: %v", err)
		}
		afterSecond, err := s.GetAtom(ctx, stored.ID)
		if err != nil {
			t.Fatalf("GetAtom after second access: %v", err)
		}
		if afterSecond.LastAccessed == nil || afterSecond.LastAccessed.UnixMicro() != second.UnixMicro() {
			t.Errorf("LastAccessed = %v, want %v", afterSecond.LastAccessed, second)
		}
		if afterSecond.AccessCount != 2 {
			t.Errorf("AccessCount = %d, want 2", afterSecond.AccessCount)
		}
		if got := len(decayAccessedEvents(t, s, stored.ID)); got != 2 {
			t.Errorf("accessed events after second call = %d, want 2", got)
		}

		scorer := NewDecayScorer(halfLife)
		scorer.Now = func() time.Time { return second }
		details := scorer.Score(afterSecond)
		if details.Days != 0 || details.Multiplier != 1.5 {
			t.Errorf("post-access decay Days=%v Multiplier=%v, want 0 and 1.5", details.Days, details.Multiplier)
		}
		if details.Reference.UnixMicro() != second.UnixMicro() {
			t.Errorf("post-access Reference = %v, want new LastAccessed %v", details.Reference, second)
		}

		// One missing id must roll back the whole list, leaving the valid atom
		// untouched.
		rollbackAt := second.Add(24 * time.Hour)
		if err := s.RecordAccess(ctx, []string{stored.ID, "atom-decay-missing"}, actor, rollbackAt); !errors.Is(err, store.ErrAtomNotFound) {
			t.Fatalf("RecordAccess with missing atom error = %v, want ErrAtomNotFound", err)
		}
		afterRollback, err := s.GetAtom(ctx, stored.ID)
		if err != nil {
			t.Fatalf("GetAtom after rollback: %v", err)
		}
		if afterRollback.AccessCount != 2 || afterRollback.LastAccessed == nil || afterRollback.LastAccessed.UnixMicro() != second.UnixMicro() {
			t.Errorf("rollback left partial write: count=%d last_accessed=%v", afterRollback.AccessCount, afterRollback.LastAccessed)
		}

		// No decay/score field exists in the persisted atom model.
		atomType := reflect.TypeOf(domain.Atom{})
		for i := 0; i < atomType.NumField(); i++ {
			name := strings.ToLower(atomType.Field(i).Name)
			if strings.Contains(name, "decay") || strings.Contains(name, "score") || strings.Contains(name, "multiplier") {
				t.Errorf("domain.Atom gained persisted field %q", atomType.Field(i).Name)
			}
		}

		// V4.3 C6: RecordAccess may also update importance (gain +0.01 capped
		// at 0.89), expires_at (diminishing renewal), and qualifiers
		// (ttl_renewals counter). Everything else must stay identical.
		want := before
		want.LastAccessed = afterRollback.LastAccessed
		want.AccessCount = afterRollback.AccessCount
		want.Importance = afterRollback.Importance
		want.ExpiresAt = afterRollback.ExpiresAt
		want.Claim.Qualifiers = afterRollback.Claim.Qualifiers
		if !reflect.DeepEqual(want, afterRollback) {
			t.Errorf("RecordAccess changed fields beyond the access-stat + V4.3 C6 set:\nbefore=%#v\nafter=%#v", want, afterRollback)
		}
	})
}

// decayAccessedEvents lists accessed events for one atom in sequence order.
func decayAccessedEvents(t *testing.T, s *store.Store, atomID string) []domain.MemoryEvent {
	t.Helper()
	events, err := s.ListEvents(context.Background(), store.EventFilter{
		AtomID: atomID,
		Type:   domain.MemoryEventAccessed,
	})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	return events
}
