package pipeline

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"memory-core/internal/domain"
)

// TestNormalizePredicates covers the predicate registry policy, cardinality and
// single-slot derivation, predicate aliases, entity linking, pronoun resolution,
// date/number normalization, and the relocation split.
func TestNormalizePredicates(t *testing.T) {
	env := newTestEnv(t)
	policies, err := LoadPredicatePolicies(context.Background(), env.store)
	if err != nil {
		t.Fatalf("LoadPredicatePolicies: %v", err)
	}

	now := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	normalizer := &Normalizer{
		Policies: policies,
		Now:      func() time.Time { return now },
	}

	t.Run("registry_covers_single_and_multi", func(t *testing.T) {
		if len(policies) < 5 {
			t.Fatalf("loaded %d predicate policies, want at least the five seeded rows", len(policies))
		}
		singleSeen, multiSeen := false, false
		for name, policy := range policies {
			if policy.Unknown {
				t.Errorf("loaded policy %q has Unknown=true, want false", name)
			}
			switch policy.Cardinality {
			case domain.CardinalitySingle:
				singleSeen = true
			case domain.CardinalityMulti:
				multiSeen = true
			default:
				t.Errorf("loaded policy %q has invalid cardinality %q", name, policy.Cardinality)
			}
		}
		if !singleSeen || !multiSeen {
			t.Fatalf("registry cardinalities single=%v multi=%v, want both", singleSeen, multiSeen)
		}

		for _, name := range []string{"lives_in", "works_at"} {
			policy, ok := policies[name]
			if !ok {
				t.Errorf("policy %q is missing", name)
				continue
			}
			if policy.Cardinality != domain.CardinalitySingle {
				t.Errorf("policy %q cardinality = %q, want %q", name, policy.Cardinality, domain.CardinalitySingle)
			}
		}
		for _, name := range []string{"prefers", "likes", "uses"} {
			policy, ok := policies[name]
			if !ok {
				t.Errorf("policy %q is missing", name)
				continue
			}
			if policy.Cardinality != domain.CardinalityMulti {
				t.Errorf("policy %q cardinality = %q, want %q", name, policy.Cardinality, domain.CardinalityMulti)
			}
		}
	})

	t.Run("single_slot_and_unknown_predicate", func(t *testing.T) {
		alice := domain.EntityRef{ID: "ent-alice", Name: "Alice"}

		lives := normalizeTestOne(t, normalizer, normalizeTestCandidate(
			"Alice lives in Beijing", domain.KindFact, alice, "lives_in", "Beijing"))
		if lives.Cardinality != domain.CardinalitySingle {
			t.Errorf("lives_in cardinality = %q, want single", lives.Cardinality)
		}
		if lives.SingleSlot != "ent-alice|lives_in" {
			t.Errorf("lives_in single slot = %q, want %q", lives.SingleSlot, "ent-alice|lives_in")
		}

		works := normalizeTestOne(t, normalizer, normalizeTestCandidate(
			"Alice works at Acme", domain.KindFact, alice, "works_at", "Acme"))
		if works.Cardinality != domain.CardinalitySingle {
			t.Errorf("works_at cardinality = %q, want single", works.Cardinality)
		}
		if works.SingleSlot != "ent-alice|works_at" {
			t.Errorf("works_at single slot = %q, want %q", works.SingleSlot, "ent-alice|works_at")
		}

		likes := normalizeTestOne(t, normalizer, normalizeTestCandidate(
			"Alice likes tea", domain.KindPreference, alice, "likes", "tea"))
		if likes.Cardinality != domain.CardinalityMulti {
			t.Errorf("likes cardinality = %q, want multi", likes.Cardinality)
		}
		if likes.SingleSlot != "" {
			t.Errorf("multi predicate single slot = %q, want empty", likes.SingleSlot)
		}
		if hasNormalizedFlag(likes.Flags, flagUnknownPredicate) {
			t.Errorf("registered multi predicate got unknown_predicate flag: %v", likes.Flags)
		}

		unknown := normalizeTestOne(t, normalizer, normalizeTestCandidate(
			"Alice teleports home", domain.KindFact, alice, "teleports", "home"))
		if unknown.Predicate != "teleports" {
			t.Errorf("unknown predicate = %q, want %q", unknown.Predicate, "teleports")
		}
		if unknown.Cardinality != domain.CardinalityMulti {
			t.Errorf("unknown predicate cardinality = %q, want multi", unknown.Cardinality)
		}
		if unknown.SingleSlot != "" {
			t.Errorf("unknown predicate single slot = %q, want empty", unknown.SingleSlot)
		}
		if !hasNormalizedFlag(unknown.Flags, flagUnknownPredicate) {
			t.Errorf("unknown predicate flags = %v, want %q", unknown.Flags, flagUnknownPredicate)
		}

		missingSubject := normalizeTestOne(t, normalizer, normalizeTestCandidate(
			"Alice lives in Beijing", domain.KindFact, domain.EntityRef{Name: "Alice"}, "lives_in", "Beijing"))
		if missingSubject.Cardinality != domain.CardinalitySingle {
			t.Errorf("missing-subject lives_in cardinality = %q, want single", missingSubject.Cardinality)
		}
		if missingSubject.SingleSlot != "" {
			t.Errorf("missing-subject single slot = %q, want empty", missingSubject.SingleSlot)
		}
		if !hasNormalizedFlag(missingSubject.Flags, flagMissingSubjectEntity) {
			t.Errorf("missing-subject flags = %v, want %q", missingSubject.Flags, flagMissingSubjectEntity)
		}

		noRegistry := &Normalizer{Now: func() time.Time { return now }}
		unregistered := normalizeTestOne(t, noRegistry, normalizeTestCandidate(
			"Alice lives in Beijing", domain.KindFact, alice, "lives_in", "Beijing"))
		if unregistered.Cardinality != domain.CardinalityMulti {
			t.Errorf("lives_in without registry cardinality = %q, want multi", unregistered.Cardinality)
		}
		if unregistered.SingleSlot != "" {
			t.Errorf("lives_in without registry single slot = %q, want empty", unregistered.SingleSlot)
		}
		if !hasNormalizedFlag(unregistered.Flags, flagUnknownPredicate) {
			t.Errorf("lives_in without registry flags = %v, want %q", unregistered.Flags, flagUnknownPredicate)
		}
	})

	t.Run("predicate_aliases", func(t *testing.T) {
		alice := domain.EntityRef{ID: "ent-alice", Name: "Alice"}
		aliases := []struct {
			predicate string
			want      string
		}{
			{"enjoys", "prefers"},
			{"loves", "prefers"},
			{"hates", "prefers"},
			{"dislikes", "prefers"},
			{"prefer", "prefers"},
			{"like", "likes"},
			{"works at", "works_at"},
			{"lives in", "lives_in"},
			{"uses", "uses"},
		}
		for _, alias := range aliases {
			got := normalizeTestOne(t, normalizer, normalizeTestCandidate(
				"alias probe", domain.KindFact, alice, alias.predicate, "target"))
			if got.Predicate != alias.want {
				t.Errorf("predicate %q mapped to %q, want %q", alias.predicate, got.Predicate, alias.want)
			}
			if got.Claim.Predicate != alias.want {
				t.Errorf("predicate %q claim predicate = %q, want %q", alias.predicate, got.Claim.Predicate, alias.want)
			}
		}

		override := &Normalizer{
			Policies: policies,
			Aliases: map[string]string{
				"adores": "likes",
				"enjoys": "likes",
			},
			Now: func() time.Time { return now },
		}
		extended := normalizeTestOne(t, override, normalizeTestCandidate(
			"alias probe", domain.KindFact, alice, "adores", "target"))
		if extended.Predicate != "likes" {
			t.Errorf("caller-extended alias = %q, want %q", extended.Predicate, "likes")
		}
		overridden := normalizeTestOne(t, override, normalizeTestCandidate(
			"alias probe", domain.KindFact, alice, "enjoys", "target"))
		if overridden.Predicate != "likes" {
			t.Errorf("caller-overridden alias = %q, want %q", overridden.Predicate, "likes")
		}
	})

	t.Run("date_normalization", func(t *testing.T) {
		dates := []struct {
			name     string
			input    string
			want     string
			wantFlag bool
		}{
			{name: "today", input: "today", want: "2026-11-05"},
			{name: "tomorrow", input: "tomorrow", want: "2026-11-06"},
			{name: "yesterday", input: "yesterday", want: "2026-11-04"},
			{name: "next_week", input: "next week", want: "2026-11-12"},
			{name: "zh_today", input: "今天", want: "2026-11-05"},
			{name: "zh_tomorrow", input: "明天", want: "2026-11-06"},
			{name: "zh_day_after", input: "后天", want: "2026-11-07"},
			{name: "zh_yesterday", input: "昨天", want: "2026-11-04"},
			{name: "zh_next_week", input: "下周", want: "2026-11-12"},
			{name: "iso_unchanged", input: "2026-11-05", want: "2026-11-05"},
			{name: "chinese_absolute", input: "2026年11月7日", want: "2026-11-07"},
			{name: "unparseable", input: "someday", want: "someday", wantFlag: true},
		}

		for _, testCase := range dates {
			t.Run(testCase.name, func(t *testing.T) {
				candidate := normalizeTestCandidate(
					"release probe", domain.KindPreference, domain.EntityRef{Name: "user"}, "prefers", "release")
				candidate.Claim.Qualifiers = map[string]string{"date": testCase.input}

				got := normalizeTestOne(t, normalizer, candidate)
				if value := got.Claim.Qualifiers["date"]; value != testCase.want {
					t.Errorf("date %q normalized to %q, want %q", testCase.input, value, testCase.want)
				}
				if testCase.wantFlag {
					if !hasNormalizedFlag(got.Flags, flagUnparsedDate) {
						t.Errorf("date %q flags = %v, want %q", testCase.input, got.Flags, flagUnparsedDate)
					}
				} else if hasNormalizedFlag(got.Flags, flagUnparsedDate) {
					t.Errorf("date %q unexpectedly got %q: %v", testCase.input, flagUnparsedDate, got.Flags)
				}
				if candidate.Claim.Qualifiers["date"] != testCase.input {
					t.Errorf("normalization mutated the input qualifier map: %q", candidate.Claim.Qualifiers["date"])
				}
			})
		}
	})

	t.Run("number_normalization", func(t *testing.T) {
		numbers := []struct {
			name     string
			input    string
			want     string
			wantFlag bool
		}{
			{name: "integer", input: "42", want: "42"},
			{name: "decimal", input: "3.50", want: "3.5"},
			{name: "negative_decimal", input: "-01.50", want: "-1.5"},
			{name: "exponent", input: "1e3", want: "1000"},
			{name: "unparseable", input: "junk", want: "junk", wantFlag: true},
		}

		for _, testCase := range numbers {
			t.Run(testCase.name, func(t *testing.T) {
				candidate := normalizeTestCandidate(
					"quantity probe", domain.KindPreference, domain.EntityRef{Name: "user"}, "prefers", "apples")
				candidate.Claim.Qualifiers = map[string]string{"date": "tomorrow", "number": testCase.input}

				got := normalizeTestOne(t, normalizer, candidate)
				if value := got.Claim.Qualifiers["number"]; value != testCase.want {
					t.Errorf("number %q normalized to %q, want %q", testCase.input, value, testCase.want)
				}
				if value := got.Claim.Qualifiers["date"]; value != "2026-11-06" {
					t.Errorf("combined date normalized to %q, want %q", value, "2026-11-06")
				}
				if testCase.wantFlag {
					if !hasNormalizedFlag(got.Flags, flagUnparsedNumber) {
						t.Errorf("number %q flags = %v, want %q", testCase.input, got.Flags, flagUnparsedNumber)
					}
				} else if hasNormalizedFlag(got.Flags, flagUnparsedNumber) {
					t.Errorf("number %q unexpectedly got %q: %v", testCase.input, flagUnparsedNumber, got.Flags)
				}
			})
		}
	})

	t.Run("entity_alias_linking", func(t *testing.T) {
		gazetteer := NewGazetteer()
		gazetteer.Add(aliceEntity, "Al")
		gazetteer.Add(acmeEntity, "Acme Corp")
		resolver := &Normalizer{
			Resolver: gazetteer,
			Policies: policies,
			Now:      func() time.Time { return now },
		}

		candidate := normalizeTestCandidate(
			"Al works at Acme Corp", domain.KindFact, domain.EntityRef{Name: "Al"}, "works_at", "Acme Corp")
		got := normalizeTestOne(t, resolver, candidate)
		if got.Claim.Subject != aliceEntity {
			t.Errorf("resolved subject = %+v, want %+v", got.Claim.Subject, aliceEntity)
		}
		if !got.Claim.Object.IsEntity() || got.Claim.Object.Entity == nil {
			t.Fatalf("resolved object is not an entity: %+v", got.Claim.Object)
		}
		if *got.Claim.Object.Entity != acmeEntity {
			t.Errorf("resolved object = %+v, want %+v", *got.Claim.Object.Entity, acmeEntity)
		}
		if got.Claim.Object.IsLiteral() {
			t.Errorf("resolved object kept a literal: %q", got.Claim.Object.Literal)
		}
		if got.Cardinality != domain.CardinalitySingle || got.SingleSlot != "ent-alice|works_at" {
			t.Errorf("resolved works_at cardinality/slot = %q/%q, want single/%q",
				got.Cardinality, got.SingleSlot, "ent-alice|works_at")
		}

		unresolved := normalizeTestOne(t, resolver, normalizeTestCandidate(
			"Nobody prefers Mystery", domain.KindPreference, domain.EntityRef{Name: "Nobody"}, "prefers", "Mystery"))
		if unresolved.Claim.Subject.ID != "" || unresolved.Claim.Subject.Name != "Nobody" {
			t.Errorf("unresolved subject = %+v, want name-only Nobody", unresolved.Claim.Subject)
		}
		if unresolved.Claim.Object.IsEntity() || unresolved.Claim.Object.Literal != "Mystery" {
			t.Errorf("unresolved object = %+v, want literal Mystery", unresolved.Claim.Object)
		}

		numericGazetteer := NewGazetteer()
		numericGazetteer.Add(domain.EntityRef{ID: "ent-42", Name: "Forty Two", Type: domain.EntityConcept}, "42")
		numericGazetteer.Add(domain.EntityRef{ID: "ent-date", Name: "Release Day", Type: domain.EntityConcept}, "2026-11-05")
		numericResolver := &Normalizer{
			Resolver: numericGazetteer,
			Policies: policies,
			Now:      func() time.Time { return now },
		}
		numeric := normalizeTestOne(t, numericResolver, normalizeTestCandidate(
			"Nobody prefers 42", domain.KindPreference, domain.EntityRef{Name: "Nobody"}, "prefers", "42"))
		if numeric.Claim.Object.IsEntity() || numeric.Claim.Object.Literal != "42" {
			t.Errorf("numeric object = %+v, want literal 42", numeric.Claim.Object)
		}
		dated := normalizeTestOne(t, numericResolver, normalizeTestCandidate(
			"Nobody prefers 2026-11-05", domain.KindPreference, domain.EntityRef{Name: "Nobody"}, "prefers", "2026-11-05"))
		if dated.Claim.Object.IsEntity() || dated.Claim.Object.Literal != "2026-11-05" {
			t.Errorf("date object = %+v, want literal 2026-11-05", dated.Claim.Object)
		}
	})

	t.Run("pronoun_resolution", func(t *testing.T) {
		unresolved := normalizeTestOne(t, normalizer, normalizeTestCandidate(
			"He is an engineer", domain.KindFact, domain.EntityRef{Name: "He"}, "is", "an engineer"))
		if unresolved.Kind != domain.KindNote {
			t.Errorf("unresolved pronoun kind = %q, want %q", unresolved.Kind, domain.KindNote)
		}
		if unresolved.Predicate != "note" || unresolved.Claim.Predicate != "note" {
			t.Errorf("unresolved pronoun predicate = %q/%q, want note/note",
				unresolved.Predicate, unresolved.Claim.Predicate)
		}
		if unresolved.Claim.Subject.ID != "" || unresolved.Claim.Subject.Name != "user" {
			t.Errorf("unresolved pronoun subject = %+v, want name-only user", unresolved.Claim.Subject)
		}
		if !unresolved.Claim.Object.IsLiteral() || unresolved.Claim.Object.Literal != "He is an engineer" {
			t.Errorf("unresolved pronoun object = %+v, want the original clause", unresolved.Claim.Object)
		}
		if unresolved.Claim.Object.IsEntity() {
			t.Errorf("unresolved pronoun invented an entity: %+v", unresolved.Claim.Object.Entity)
		}
		if !hasNormalizedFlag(unresolved.Flags, flagUnresolvedPronoun) {
			t.Errorf("unresolved pronoun flags = %v, want %q", unresolved.Flags, flagUnresolvedPronoun)
		}
		if unresolved.Cardinality != domain.CardinalityMulti {
			t.Errorf("unresolved pronoun cardinality = %q, want multi", unresolved.Cardinality)
		}

		zhUnresolved := normalizeTestOne(t, normalizer, normalizeTestCandidate(
			"他喜欢咖啡", domain.KindPreference, domain.EntityRef{Name: "他"}, "likes", "咖啡"))
		if zhUnresolved.Kind != domain.KindNote || !hasNormalizedFlag(zhUnresolved.Flags, flagUnresolvedPronoun) {
			t.Errorf("Chinese unresolved pronoun = kind %q flags %v, want note with %q",
				zhUnresolved.Kind, zhUnresolved.Flags, flagUnresolvedPronoun)
		}
		if zhUnresolved.Claim.Subject.ID != "" {
			t.Errorf("Chinese unresolved pronoun subject id = %q, want empty", zhUnresolved.Claim.Subject.ID)
		}

		gazetteer := NewGazetteer()
		gazetteer.Add(aliceEntity, "She")
		resolver := &Normalizer{
			Resolver: gazetteer,
			Policies: policies,
			Now:      func() time.Time { return now },
		}
		resolved := normalizeTestOne(t, resolver, normalizeTestCandidate(
			"She prefers tea", domain.KindFact, domain.EntityRef{Name: "She"}, "prefers", "tea"))
		if resolved.Kind != domain.KindFact {
			t.Errorf("resolved pronoun kind = %q, want fact", resolved.Kind)
		}
		if resolved.Predicate != "prefers" {
			t.Errorf("resolved pronoun predicate = %q, want prefers", resolved.Predicate)
		}
		if resolved.Claim.Subject != aliceEntity {
			t.Errorf("resolved pronoun subject = %+v, want %+v", resolved.Claim.Subject, aliceEntity)
		}
		if hasNormalizedFlag(resolved.Flags, flagUnresolvedPronoun) {
			t.Errorf("resolved pronoun kept %q: %v", flagUnresolvedPronoun, resolved.Flags)
		}
	})

	t.Run("relocation_split", func(t *testing.T) {
		shanghai := domain.EntityRef{ID: "ent-shanghai-zh", Name: "上海", Type: domain.EntityPlace}
		gazetteer := NewGazetteer()
		gazetteer.Add(beijingZHEntity, "北京")
		gazetteer.Add(shanghai)
		resolver := &Normalizer{
			Resolver: gazetteer,
			Policies: policies,
			Now:      func() time.Time { return now },
		}

		atomized := NewAtomizer().Atomize("从北京搬到上海")
		if len(atomized) != 1 {
			t.Fatalf("atomizer returned %d candidates, want 1", len(atomized))
		}
		source := atomized[0]
		if source.Kind != domain.KindNote {
			t.Fatalf("atomizer kind = %q, want note before relocation normalization", source.Kind)
		}
		if source.Text != "从北京搬到上海" || source.Evidence.Span != "从北京搬到上海" {
			t.Fatalf("atomizer text/evidence = %q/%q", source.Text, source.Evidence.Span)
		}

		normalized := resolver.Normalize(source)
		if len(normalized) != 2 {
			t.Fatalf("relocation produced %d candidates, want 2", len(normalized))
		}
		for _, candidate := range normalized {
			assertNormalizedCandidate(t, source, candidate)
		}

		oldFact := normalized[0]
		newFact := normalized[1]

		if oldFact.Kind != domain.KindFact || newFact.Kind != domain.KindFact {
			t.Errorf("relocation kinds = %q/%q, want fact/fact", oldFact.Kind, newFact.Kind)
		}
		if oldFact.Predicate != "lives_in" || newFact.Predicate != "lives_in" {
			t.Errorf("relocation predicates = %q/%q, want lives_in/lives_in", oldFact.Predicate, newFact.Predicate)
		}
		if oldFact.Cardinality != domain.CardinalitySingle || newFact.Cardinality != domain.CardinalitySingle {
			t.Errorf("relocation cardinalities = %q/%q, want single/single", oldFact.Cardinality, newFact.Cardinality)
		}
		if oldFact.SingleSlot != "" || newFact.SingleSlot != "" {
			t.Errorf("relocation single slots = %q/%q, want empty without a subject entity id",
				oldFact.SingleSlot, newFact.SingleSlot)
		}
		if !hasNormalizedFlag(oldFact.Flags, flagMissingSubjectEntity) ||
			!hasNormalizedFlag(newFact.Flags, flagMissingSubjectEntity) {
			t.Errorf("relocation flags = %v/%v, want %q", oldFact.Flags, newFact.Flags, flagMissingSubjectEntity)
		}
		if oldFact.Claim.Subject.ID != "" || oldFact.Claim.Subject.Name != "user" {
			t.Errorf("relocation subject = %+v, want name-only user", oldFact.Claim.Subject)
		}
		if !oldFact.Claim.Object.IsEntity() || oldFact.Claim.Object.Entity == nil ||
			*oldFact.Claim.Object.Entity != beijingZHEntity {
			t.Errorf("relocation old object = %+v, want resolved Beijing", oldFact.Claim.Object)
		}
		if !newFact.Claim.Object.IsEntity() || newFact.Claim.Object.Entity == nil ||
			*newFact.Claim.Object.Entity != shanghai {
			t.Errorf("relocation new object = %+v, want resolved Shanghai", newFact.Claim.Object)
		}
		if oldFact.ValidFrom != nil {
			t.Errorf("old fact ValidFrom = %v, want nil", oldFact.ValidFrom)
		}
		if oldFact.ValidTo == nil || !oldFact.ValidTo.Equal(now) {
			t.Errorf("old fact ValidTo = %v, want %v", oldFact.ValidTo, now)
		}
		if newFact.ValidFrom == nil || !newFact.ValidFrom.Equal(now) {
			t.Errorf("new fact ValidFrom = %v, want %v", newFact.ValidFrom, now)
		}
		if newFact.ValidTo != nil {
			t.Errorf("new fact ValidTo = %v, want nil", newFact.ValidTo)
		}
		if oldFact.Text != source.Text || newFact.Text != source.Text {
			t.Errorf("relocation text = %q/%q, want %q", oldFact.Text, newFact.Text, source.Text)
		}
		if !reflect.DeepEqual(oldFact.Evidence, source.Evidence) ||
			!reflect.DeepEqual(newFact.Evidence, source.Evidence) {
			t.Errorf("relocation evidence = %+v/%+v, want %+v", oldFact.Evidence, newFact.Evidence, source.Evidence)
		}

		all := resolver.NormalizeAll([]AtomCandidate{source})
		if !reflect.DeepEqual(all, normalized) {
			t.Errorf("NormalizeAll relocation = %+v, want %+v", all, normalized)
		}

		literalResolver := &Normalizer{
			Policies: policies,
			Now:      func() time.Time { return now },
		}
		literal := literalResolver.Normalize(source)
		if len(literal) != 2 {
			t.Fatalf("literal relocation produced %d candidates, want 2", len(literal))
		}
		for index, wantLocation := range []string{"北京", "上海"} {
			if literal[index].Claim.Object.IsEntity() {
				t.Errorf("literal relocation %d invented an entity: %+v", index, literal[index].Claim.Object.Entity)
			}
			if literal[index].Claim.Object.Literal != wantLocation {
				t.Errorf("literal relocation %d object = %q, want %q",
					index, literal[index].Claim.Object.Literal, wantLocation)
			}
		}
	})

	t.Run("text_and_evidence_preserved", func(t *testing.T) {
		candidates := []AtomCandidate{
			normalizeTestCandidate("I prefer dark mode", domain.KindPreference,
				domain.EntityRef{Name: "user"}, "prefers", "dark mode"),
			normalizeTestCandidate("I need to buy 3 monitors tomorrow", domain.KindTask,
				domain.EntityRef{Name: "user"}, "task", "buy 3 monitors tomorrow"),
			normalizeTestCandidate("从北京搬到上海", domain.KindNote,
				domain.EntityRef{Name: "user"}, "note", "从北京搬到上海"),
		}
		candidates[1].Claim.Qualifiers = map[string]string{"date": "tomorrow", "number": "3"}

		sourceCopy := make([]AtomCandidate, len(candidates))
		for i := range candidates {
			sourceCopy[i] = copyCandidate(candidates[i])
		}

		normalized := normalizer.NormalizeAll(candidates)
		byText := make(map[string]AtomCandidate, len(sourceCopy))
		for _, source := range sourceCopy {
			byText[source.Text] = source
		}
		if len(normalized) != len(candidates)+1 {
			t.Fatalf("NormalizeAll produced %d candidates, want %d", len(normalized), len(candidates)+1)
		}
		for _, candidate := range normalized {
			source, ok := byText[candidate.Text]
			if !ok {
				t.Fatalf("normalized text %q has no matching source", candidate.Text)
			}
			assertNormalizedCandidate(t, source, candidate)
		}
	})
}

// normalizeTestOne normalizes exactly one candidate and checks the shared
// invariants for it.
func normalizeTestOne(t *testing.T, normalizer *Normalizer, candidate AtomCandidate) NormalizedCandidate {
	t.Helper()
	normalized := normalizer.Normalize(candidate)
	if len(normalized) != 1 {
		t.Fatalf("Normalize returned %d candidates, want 1", len(normalized))
	}
	assertNormalizedCandidate(t, candidate, normalized[0])
	return normalized[0]
}

// normalizeTestCandidate builds a valid pre-normalization candidate.
func normalizeTestCandidate(text string, kind domain.Kind, subject domain.EntityRef, predicate, object string) AtomCandidate {
	return AtomCandidate{
		Text: text,
		Kind: kind,
		Claim: domain.Claim{
			Subject:   subject,
			Predicate: predicate,
			Object:    literalObject(object),
			Polarity:  domain.PolarityPositive,
		},
		Evidence:   domain.Evidence{Span: text, Start: 0, End: len(text)},
		Trust:      domain.TrustUser,
		Confidence: 0.70,
		Importance: 0.50,
	}
}

// assertNormalizedCandidate checks the invariants every normalized candidate
// must keep or derive.
func assertNormalizedCandidate(t *testing.T, source AtomCandidate, candidate NormalizedCandidate) {
	t.Helper()

	if candidate.Text != source.Text {
		t.Errorf("normalized text = %q, want source %q", candidate.Text, source.Text)
	}
	if !reflect.DeepEqual(candidate.Evidence, source.Evidence) {
		t.Errorf("normalized evidence = %+v, want source %+v", candidate.Evidence, source.Evidence)
	}
	if candidate.Predicate != candidate.Claim.Predicate {
		t.Errorf("normalized predicate = %q, claim predicate = %q", candidate.Predicate, candidate.Claim.Predicate)
	}
	if !candidate.Cardinality.Valid() {
		t.Errorf("normalized cardinality %q is invalid", candidate.Cardinality)
	}
	if !candidate.Kind.Valid() {
		t.Errorf("normalized kind %q is invalid", candidate.Kind)
	}
	if candidate.Claim.Object.IsLiteral() && candidate.Claim.Object.IsEntity() {
		t.Errorf("normalized object has both literal and entity: %+v", candidate.Claim.Object)
	}
	if err := candidate.Claim.Validate(); err != nil {
		t.Errorf("normalized claim validation failed: %v", err)
	}
	if candidate.Confidence < 0 || candidate.Confidence > 1 {
		t.Errorf("normalized confidence %v is outside 0..1", candidate.Confidence)
	}
	if candidate.Importance < 0 || candidate.Importance > 1 {
		t.Errorf("normalized importance %v is outside 0..1", candidate.Importance)
	}

	seen := make(map[string]struct{}, len(candidate.Flags))
	for _, flag := range candidate.Flags {
		if strings.TrimSpace(flag) == "" {
			continue
		}
		if _, duplicate := seen[flag]; duplicate {
			t.Errorf("normalized flags contain duplicate %q: %v", flag, candidate.Flags)
		}
		seen[flag] = struct{}{}
	}

	switch candidate.Cardinality {
	case domain.CardinalitySingle:
		if strings.TrimSpace(candidate.Claim.Subject.ID) == "" {
			if candidate.SingleSlot != "" {
				t.Errorf("single predicate without subject id has slot %q, want empty", candidate.SingleSlot)
			}
			if !hasNormalizedFlag(candidate.Flags, flagMissingSubjectEntity) {
				t.Errorf("single predicate without subject id flags = %v, want %q",
					candidate.Flags, flagMissingSubjectEntity)
			}
		} else {
			want := candidate.Claim.Subject.ID + "|" + candidate.Predicate
			if candidate.SingleSlot != want {
				t.Errorf("single slot = %q, want %q", candidate.SingleSlot, want)
			}
		}
	default:
		if candidate.SingleSlot != "" {
			t.Errorf("multi predicate has slot %q, want empty", candidate.SingleSlot)
		}
	}
}

// hasNormalizedFlag reports whether flags contains want.
func hasNormalizedFlag(flags []string, want string) bool {
	for _, flag := range flags {
		if flag == want {
			return true
		}
	}
	return false
}
