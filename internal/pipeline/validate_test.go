package pipeline

import (
	"strings"
	"testing"
	"time"

	"memory-core/internal/domain"
)

// TestValidateAtomicity covers the eight atomicity rules: a valid batch passes,
// every rejection class is exercised with one mutation per case, a mixed batch
// accounts for every input exactly once, and rejection reasons never leak source
// content.
func TestValidateAtomicity(t *testing.T) {
	const secretToken = "SRC_ONLY_TOKEN_7f4c2a"

	now := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	validator := &Validator{Now: func() time.Time { return now }}

	source := domain.SourceEvent{
		ID: "evt-atomic",
		Content: "Alice is a doctor. Remember the blue notebook. Carol is an engineer. " +
			"Dave is a teacher. " + secretToken,
	}

	t.Run("valid_batch", func(t *testing.T) {
		fact := validateFactCandidate(t, source, "Alice is a doctor")
		note := validateNoteCandidate(t, source, "Remember the blue notebook")

		report := validator.Validate(source, []NormalizedCandidate{fact, note})
		if len(report.Rejected) != 0 {
			t.Fatalf("valid batch rejected %d candidates, want 0: %+v", len(report.Rejected), report.Rejected)
		}
		if len(report.Accepted) != 2 {
			t.Fatalf("valid batch accepted %d candidates, want 2", len(report.Accepted))
		}
		if report.Accepted[0].Text != fact.Text || report.Accepted[0].Evidence != fact.Evidence {
			t.Errorf("accepted fact changed text/evidence: got %+v, want %+v", report.Accepted[0], fact)
		}
		if report.Accepted[1].Text != note.Text || report.Accepted[1].Evidence != note.Evidence {
			t.Errorf("accepted note changed text/evidence: got %+v, want %+v", report.Accepted[1], note)
		}

		// unknown_predicate and missing_subject_entity are warnings, not
		// rejection reasons; they must survive acceptance unchanged.
		if !validateFlagPresent(report.Accepted[0].Flags, flagUnknownPredicate) {
			t.Errorf("accepted fact lost %q flag: %v", flagUnknownPredicate, report.Accepted[0].Flags)
		}
		if !validateFlagPresent(report.Accepted[0].Flags, flagMissingSubjectEntity) {
			t.Errorf("accepted fact lost %q flag: %v", flagMissingSubjectEntity, report.Accepted[0].Flags)
		}
		if !validateFlagPresent(report.Accepted[1].Flags, flagUnknownPredicate) {
			t.Errorf("accepted note lost %q flag: %v", flagUnknownPredicate, report.Accepted[1].Flags)
		}
	})

	t.Run("invalid_cases", func(t *testing.T) {
		base := validateFactCandidate(t, source, "Alice is a doctor")

		cases := []struct {
			name   string
			mutate func(*NormalizedCandidate)
			code   RejectionCode
		}{
			{
				name:   "empty_text",
				mutate: func(c *NormalizedCandidate) { c.Text = "" },
				code:   RejectionTextEmpty,
			},
			{
				name:   "whitespace_text",
				mutate: func(c *NormalizedCandidate) { c.Text = " \t\n " },
				code:   RejectionTextEmpty,
			},
			{
				name: "too_long_text",
				mutate: func(c *NormalizedCandidate) {
					c.Text = strings.Repeat("a", domain.MaxTextLength+1)
				},
				code: RejectionTextTooLong,
			},
			{
				name:   "multi_claim",
				mutate: func(c *NormalizedCandidate) { c.Text = "Alice is a doctor. Bob is a teacher" },
				code:   RejectionMultiClaim,
			},
			{
				name:   "missing_subject",
				mutate: func(c *NormalizedCandidate) { c.Claim.Subject = domain.EntityRef{} },
				code:   RejectionMissingSubject,
			},
			{
				name:   "missing_predicate",
				mutate: func(c *NormalizedCandidate) { c.Claim.Predicate = "" },
				code:   RejectionMissingPredicate,
			},
			{
				name:   "missing_object",
				mutate: func(c *NormalizedCandidate) { c.Claim.Object = domain.ClaimObject{} },
				code:   RejectionMissingObject,
			},
			{
				name: "ambiguous_object",
				mutate: func(c *NormalizedCandidate) {
					entity := domain.EntityRef{ID: "ent-other", Name: "Other"}
					c.Claim.Object = domain.ClaimObject{Literal: "doctor", Entity: &entity}
				},
				code: RejectionAmbiguousObject,
			},
			{
				name:   "empty_evidence",
				mutate: func(c *NormalizedCandidate) { c.Evidence.Span = "" },
				code:   RejectionEvidenceMissing,
			},
			{
				name:   "evidence_not_substring",
				mutate: func(c *NormalizedCandidate) { c.Evidence.Span = "Alice is a lawyer" },
				code:   RejectionEvidenceNotSubstring,
			},
			{
				name: "bad_start_end",
				mutate: func(c *NormalizedCandidate) {
					c.Evidence.Start = 5
					c.Evidence.End = 2
				},
				code: RejectionEvidenceOffsetsInvalid,
			},
			{
				name: "offsets_out_of_range",
				mutate: func(c *NormalizedCandidate) {
					c.Evidence.End = len(source.Content) + 1
				},
				code: RejectionEvidenceOffsetsInvalid,
			},
			{
				name:   "source_event_mismatch",
				mutate: func(c *NormalizedCandidate) { c.Evidence.SourceEventID = "evt-other" },
				code:   RejectionSourceEventMismatch,
			},
			{
				name:   "language_mismatch",
				mutate: func(c *NormalizedCandidate) { c.Text = "北京是首都" },
				code:   RejectionLanguageMismatch,
			},
			{
				name:   "invalid_kind",
				mutate: func(c *NormalizedCandidate) { c.Kind = domain.Kind("bogus") },
				code:   RejectionInvalidKind,
			},
			{
				name:   "invalid_trust",
				mutate: func(c *NormalizedCandidate) { c.Trust = domain.Trust("bogus") },
				code:   RejectionInvalidTrust,
			},
			{
				name:   "confidence_out_of_range",
				mutate: func(c *NormalizedCandidate) { c.Confidence = 1.5 },
				code:   RejectionConfidenceOutOfRange,
			},
			{
				name:   "importance_out_of_range",
				mutate: func(c *NormalizedCandidate) { c.Importance = -0.5 },
				code:   RejectionImportanceOutOfRange,
			},
			{
				name:   "unresolved_pronoun",
				mutate: func(c *NormalizedCandidate) { c.Flags = append(c.Flags, flagUnresolvedPronoun) },
				code:   RejectionUnresolvedPronoun,
			},
			{
				// Empty predicate/object pairs are caught earlier by A3/A4; this
				// case drives A8's Claim.Validate through an invalid polarity,
				// the remaining schema check that the structural rules cannot see.
				name:   "invalid_claim",
				mutate: func(c *NormalizedCandidate) { c.Claim.Polarity = domain.Polarity("bogus") },
				code:   RejectionInvalidClaim,
			},
		}

		if len(cases) != 20 {
			t.Fatalf("invalid case table has %d entries, want 20", len(cases))
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				candidate := validateCloneCandidate(base)
				tc.mutate(&candidate)

				report := validator.Validate(source, []NormalizedCandidate{candidate})
				if len(report.Accepted) != 0 {
					t.Fatalf("accepted %d candidates, want 0", len(report.Accepted))
				}
				if len(report.Rejected) != 1 {
					t.Fatalf("rejected %d candidates, want 1", len(report.Rejected))
				}

				rejection := report.Rejected[0]
				if rejection.Code != tc.code {
					t.Errorf("rejection code = %q, want %q (reason: %s)", rejection.Code, tc.code, rejection.Reason)
				}
				if strings.TrimSpace(rejection.Reason) == "" {
					t.Error("rejection reason is empty")
				}
				if rejection.Candidate.Text != candidate.Text {
					t.Errorf("rejected candidate text = %q, want %q", rejection.Candidate.Text, candidate.Text)
				}
				if rejection.Candidate.Evidence != candidate.Evidence {
					t.Errorf("rejected candidate evidence = %+v, want %+v", rejection.Candidate.Evidence, candidate.Evidence)
				}
				if rejection.SourceEventID != source.ID {
					t.Errorf("rejection source event id = %q, want %q", rejection.SourceEventID, source.ID)
				}
				if !rejection.RecordedAt.Equal(now) {
					t.Errorf("rejection recorded at %s, want %s", rejection.RecordedAt, now)
				}
				if strings.Contains(rejection.Reason, secretToken) {
					t.Errorf("rejection reason leaked source content: %q", rejection.Reason)
				}
			})
		}
	})

	t.Run("mixed_batch_accounts_for_every_input", func(t *testing.T) {
		fact := validateFactCandidate(t, source, "Alice is a doctor")
		note := validateNoteCandidate(t, source, "Carol is an engineer")

		badEvidence := validateNoteCandidate(t, source, "Remember the blue notebook")
		badEvidence.Evidence.Span = ""

		badKind := validateFactCandidate(t, source, "Dave is a teacher")
		badKind.Kind = domain.Kind("bogus")

		inputs := []NormalizedCandidate{fact, badEvidence, note, badKind}
		report := validator.Validate(source, inputs)

		if got := len(report.Accepted) + len(report.Rejected); got != len(inputs) {
			t.Fatalf("accepted+rejected = %d, want %d", got, len(inputs))
		}
		if len(report.Accepted) != 2 {
			t.Fatalf("accepted %d candidates, want 2", len(report.Accepted))
		}
		if len(report.Rejected) != 2 {
			t.Fatalf("rejected %d candidates, want 2", len(report.Rejected))
		}

		counts := make(map[string]int, len(inputs))
		for _, candidate := range report.Accepted {
			counts[candidate.Text]++
		}
		for _, rejection := range report.Rejected {
			counts[rejection.Candidate.Text]++
			if strings.TrimSpace(rejection.Reason) == "" {
				t.Errorf("rejection for %q has an empty reason", rejection.Candidate.Text)
			}
			if rejection.Code == "" {
				t.Errorf("rejection for %q has an empty code", rejection.Candidate.Text)
			}
			if strings.Contains(rejection.Reason, secretToken) {
				t.Errorf("rejection reason leaked source content: %q", rejection.Reason)
			}
		}
		for _, input := range inputs {
			if counts[input.Text] != 1 {
				t.Errorf("candidate %q appears %d times across accepted+rejected, want 1", input.Text, counts[input.Text])
			}
		}

		if report.Rejected[0].Code != RejectionEvidenceMissing {
			t.Errorf("first rejection code = %q, want %q", report.Rejected[0].Code, RejectionEvidenceMissing)
		}
		if report.Rejected[0].Candidate.Text != badEvidence.Text ||
			report.Rejected[0].Candidate.Evidence != badEvidence.Evidence {
			t.Errorf("first rejection changed the candidate: got %+v, want %+v", report.Rejected[0].Candidate, badEvidence)
		}
		if report.Rejected[1].Code != RejectionInvalidKind {
			t.Errorf("second rejection code = %q, want %q", report.Rejected[1].Code, RejectionInvalidKind)
		}
		if report.Rejected[1].Candidate.Text != badKind.Text ||
			report.Rejected[1].Candidate.Evidence != badKind.Evidence {
			t.Errorf("second rejection changed the candidate: got %+v, want %+v", report.Rejected[1].Candidate, badKind)
		}

		if report.Accepted[0].Text != fact.Text || report.Accepted[1].Text != note.Text {
			t.Errorf("accepted order = [%q %q], want [%q %q]",
				report.Accepted[0].Text, report.Accepted[1].Text, fact.Text, note.Text)
		}
	})

	t.Run("reasons_do_not_leak_source", func(t *testing.T) {
		inputs := []NormalizedCandidate{
			validateFactCandidate(t, source, "Alice is a doctor"),
			validateFactCandidate(t, source, "Dave is a teacher"),
		}
		inputs[0].Evidence.Span = ""
		inputs[1].Kind = domain.Kind("bogus")

		report := validator.Validate(source, inputs)
		if len(report.Rejected) != len(inputs) {
			t.Fatalf("rejected %d candidates, want %d", len(report.Rejected), len(inputs))
		}
		for _, rejection := range report.Rejected {
			if strings.Contains(rejection.Reason, secretToken) {
				t.Errorf("rejection reason leaked the source token: %q", rejection.Reason)
			}
			if strings.Contains(rejection.Reason, source.Content) {
				t.Errorf("rejection reason leaked the source content: %q", rejection.Reason)
			}
		}
	})
}

// validateFactCandidate builds a valid fact with warning flags that must not be
// rejection reasons.
func validateFactCandidate(t *testing.T, source domain.SourceEvent, text string) NormalizedCandidate {
	t.Helper()
	return NormalizedCandidate{
		AtomCandidate: AtomCandidate{
			Text: text,
			Kind: domain.KindFact,
			Claim: domain.Claim{
				Subject:   domain.EntityRef{Name: "Alice"},
				Predicate: "is",
				Object:    domain.ClaimObject{Literal: "doctor", LiteralType: domain.LiteralText},
				Polarity:  domain.PolarityPositive,
			},
			Evidence:   validateEvidenceFor(t, source, text),
			Trust:      domain.TrustUser,
			Confidence: 0.8,
			Importance: 0.5,
		},
		Predicate:   "is",
		Cardinality: domain.CardinalityMulti,
		Flags:       []string{flagUnknownPredicate, flagMissingSubjectEntity},
	}
}

// validateNoteCandidate builds a valid note candidate.
func validateNoteCandidate(t *testing.T, source domain.SourceEvent, text string) NormalizedCandidate {
	t.Helper()
	return NormalizedCandidate{
		AtomCandidate: AtomCandidate{
			Text: text,
			Kind: domain.KindNote,
			Claim: domain.Claim{
				Subject:   domain.EntityRef{Name: "user"},
				Predicate: "note",
				Object:    domain.ClaimObject{Literal: text, LiteralType: domain.LiteralText},
				Polarity:  domain.PolarityPositive,
			},
			Evidence:   validateEvidenceFor(t, source, text),
			Trust:      domain.TrustUser,
			Confidence: 0.3,
			Importance: 0.2,
		},
		Predicate:   "note",
		Cardinality: domain.CardinalityMulti,
		Flags:       []string{flagUnknownPredicate},
	}
}

// validateEvidenceFor grounds a candidate in the exact source substring.
func validateEvidenceFor(t *testing.T, source domain.SourceEvent, text string) domain.Evidence {
	t.Helper()
	start := strings.Index(source.Content, text)
	if start < 0 {
		t.Fatalf("test fixture %q is not present in the source content", text)
	}
	return domain.Evidence{
		SourceEventID: source.ID,
		Span:          text,
		Start:         start,
		End:           start + len(text),
	}
}

// validateCloneCandidate copies the parts a test mutation may touch so table
// rows never share flags or qualifier maps.
func validateCloneCandidate(candidate NormalizedCandidate) NormalizedCandidate {
	candidate.AtomCandidate = copyCandidate(candidate.AtomCandidate)
	candidate.Flags = append([]string(nil), candidate.Flags...)
	return candidate
}

// validateFlagPresent reports whether flags contains want.
func validateFlagPresent(flags []string, want string) bool {
	for _, flag := range flags {
		if flag == want {
			return true
		}
	}
	return false
}
