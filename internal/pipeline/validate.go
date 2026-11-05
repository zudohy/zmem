package pipeline

import (
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"memory-core/internal/domain"
)

// RejectionCode identifies one atomicity or evidence failure. Codes are stable
// identifiers: persisted quarantine records, logs, and tests rely on their exact
// values, so new classes must use a new constant.
type RejectionCode string

const (
	// RejectionTextEmpty reports empty or whitespace-only candidate text.
	RejectionTextEmpty RejectionCode = "text_empty"
	// RejectionTextTooShort reports text below Validator.MinRunes.
	RejectionTextTooShort RejectionCode = "text_too_short"
	// RejectionTextTooLong reports text above Validator.MaxRunes.
	RejectionTextTooLong RejectionCode = "text_too_long"
	// RejectionMultiClaim reports text that splits into more than one clause.
	RejectionMultiClaim RejectionCode = "multi_claim"
	// RejectionMissingSubject reports a claim with no subject ID or name.
	RejectionMissingSubject RejectionCode = "missing_subject"
	// RejectionMissingPredicate reports a claim with a blank predicate.
	RejectionMissingPredicate RejectionCode = "missing_predicate"
	// RejectionMissingObject reports a claim with neither a literal nor an entity.
	RejectionMissingObject RejectionCode = "missing_object"
	// RejectionAmbiguousObject reports a claim that carries both object forms.
	RejectionAmbiguousObject RejectionCode = "ambiguous_object"
	// RejectionEvidenceMissing reports an empty evidence span.
	RejectionEvidenceMissing RejectionCode = "evidence_missing"
	// RejectionEvidenceNotSubstring reports a span absent from the source content.
	RejectionEvidenceNotSubstring RejectionCode = "evidence_not_substring"
	// RejectionEvidenceOffsetsInvalid reports offsets outside the source content
	// or a source slice that does not equal the evidence span.
	RejectionEvidenceOffsetsInvalid RejectionCode = "evidence_offsets_invalid"
	// RejectionSourceEventMismatch reports an evidence source ID that names a
	// different source event.
	RejectionSourceEventMismatch RejectionCode = "source_event_mismatch"
	// RejectionLanguageMismatch reports text and evidence that disagree about
	// carrying Han characters or Latin letters.
	RejectionLanguageMismatch RejectionCode = "language_mismatch"
	// RejectionInvalidClaim reports a claim that fails domain.Claim.Validate for
	// a reason not already covered by the structural checks.
	RejectionInvalidClaim RejectionCode = "invalid_claim"
	// RejectionInvalidKind reports a kind outside the domain enum.
	RejectionInvalidKind RejectionCode = "invalid_kind"
	// RejectionInvalidTrust reports a trust level outside the domain enum.
	RejectionInvalidTrust RejectionCode = "invalid_trust"
	// RejectionConfidenceOutOfRange reports confidence outside [0,1].
	RejectionConfidenceOutOfRange RejectionCode = "confidence_out_of_range"
	// RejectionImportanceOutOfRange reports importance outside [0,1].
	RejectionImportanceOutOfRange RejectionCode = "importance_out_of_range"
	// RejectionUnresolvedPronoun reports a candidate quarantined by the
	// normalizer because a pronoun could not be resolved.
	RejectionUnresolvedPronoun RejectionCode = "unresolved_pronoun"
)

// Rejection is a first-class rejected-candidate event. It carries the original
// candidate so no input is silently dropped, plus a stable code, a content-free
// reason, the source event ID, and the time the rejection was recorded.
type Rejection struct {
	Candidate     NormalizedCandidate
	Code          RejectionCode
	Reason        string
	SourceEventID string
	RecordedAt    time.Time
}

// ValidationReport is the result of one validation pass. Every input candidate
// appears exactly once, either in Accepted or in Rejected, in input order.
type ValidationReport struct {
	Accepted []NormalizedCandidate
	Rejected []Rejection
}

// Validator enforces the eight atomicity rules on normalized candidates. The
// zero value is usable: MinRunes defaults to domain.MinTextLength, MaxRunes to
// domain.MaxTextLength, and Now to time.Now. Validation is read-only and never
// mutates its inputs.
type Validator struct {
	MinRunes int
	MaxRunes int
	Now      func() time.Time
}

// Validate checks every candidate against the source event and partitions the
// batch into accepted candidates and rejection events. Rules run in a fixed
// order, A1 through A8, and the first failure wins:
//
//	A1 text is non-blank and within the rune bounds
//	A2 the text is exactly one clause
//	A3 subject and predicate are present
//	A4 exactly one non-empty object form is present
//	A5 evidence is non-empty, a source substring, and names the same source
//	A6 evidence offsets are valid and slice back to the span
//	A7 evidence agrees with the text on Han characters and Latin letters
//	A8 the claim, enums, and scores are valid, and unresolved pronouns are
//	   quarantined
//
// Unknown-predicate and missing-subject-entity flags are warnings, not
// rejections, and are preserved on accepted candidates.
func (v *Validator) Validate(source domain.SourceEvent, candidates []NormalizedCandidate) ValidationReport {
	report := ValidationReport{
		Accepted: make([]NormalizedCandidate, 0, len(candidates)),
		Rejected: make([]Rejection, 0),
	}
	for _, candidate := range candidates {
		code, reason := v.validateCandidate(source, candidate)
		if code == "" {
			report.Accepted = append(report.Accepted, candidate)
			continue
		}
		report.Rejected = append(report.Rejected, Rejection{
			Candidate:     candidate,
			Code:          code,
			Reason:        reason,
			SourceEventID: source.ID,
			RecordedAt:    v.nowUTC(),
		})
	}
	return report
}

// validateCandidate applies A1 through A8 to one candidate. An empty code means
// the candidate passed; reasons never embed candidate or source content.
func (v *Validator) validateCandidate(source domain.SourceEvent, candidate NormalizedCandidate) (RejectionCode, string) {
	text := strings.TrimSpace(candidate.Text)
	if text == "" {
		return RejectionTextEmpty, "candidate text is blank"
	}

	minRunes, maxRunes := v.limits()
	textRunes := utf8.RuneCountInString(text)
	if textRunes < minRunes {
		return RejectionTextTooShort, fmt.Sprintf("candidate text has %d runes, minimum is %d", textRunes, minRunes)
	}
	if textRunes > maxRunes {
		return RejectionTextTooLong, fmt.Sprintf("candidate text has %d runes, maximum is %d", textRunes, maxRunes)
	}

	if len(splitClauses(text)) != 1 {
		return RejectionMultiClaim, "candidate text contains more than one clause"
	}

	if strings.TrimSpace(candidate.Claim.Subject.ID) == "" && strings.TrimSpace(candidate.Claim.Subject.Name) == "" {
		return RejectionMissingSubject, "candidate claim has no subject"
	}
	if strings.TrimSpace(candidate.Claim.Predicate) == "" {
		return RejectionMissingPredicate, "candidate claim has no predicate"
	}

	hasLiteral := strings.TrimSpace(candidate.Claim.Object.Literal) != ""
	hasEntity := candidate.Claim.Object.IsEntity()
	switch {
	case !hasLiteral && !hasEntity:
		return RejectionMissingObject, "candidate claim has no object"
	case hasLiteral && hasEntity:
		return RejectionAmbiguousObject, "candidate claim has both a literal and an entity object"
	}

	span := candidate.Evidence.Span
	if strings.TrimSpace(span) == "" {
		return RejectionEvidenceMissing, "candidate evidence span is empty"
	}
	if !strings.Contains(source.Content, span) {
		return RejectionEvidenceNotSubstring, "candidate evidence span is not a substring of the source content"
	}
	if evidenceSourceID := candidate.Evidence.SourceEventID; evidenceSourceID != "" && evidenceSourceID != source.ID {
		return RejectionSourceEventMismatch, "candidate evidence source event does not match the validated source event"
	}

	start, end := candidate.Evidence.Start, candidate.Evidence.End
	if start < 0 || end < start || end > len(source.Content) {
		return RejectionEvidenceOffsetsInvalid, "candidate evidence offsets are outside the source content"
	}
	if source.Content[start:end] != span {
		return RejectionEvidenceOffsetsInvalid, "candidate evidence offsets do not select the evidence span"
	}

	textHasHan := containsRuneTable(text, unicode.Han)
	evidenceHasHan := containsRuneTable(span, unicode.Han)
	if textHasHan && !evidenceHasHan {
		return RejectionLanguageMismatch, "candidate text contains Han characters but the evidence does not"
	}
	textHasLatin := containsRuneTable(text, unicode.Latin)
	evidenceHasLatin := containsRuneTable(span, unicode.Latin)
	if textHasLatin && !evidenceHasLatin {
		return RejectionLanguageMismatch, "candidate text contains Latin letters but the evidence does not"
	}

	for _, flag := range candidate.Flags {
		if flag == flagUnresolvedPronoun {
			return RejectionUnresolvedPronoun, "candidate has an unresolved pronoun"
		}
	}
	if err := candidate.Claim.Validate(); err != nil {
		return RejectionInvalidClaim, fmt.Sprintf("candidate claim is invalid: %v", err)
	}
	if !candidate.Kind.Valid() {
		return RejectionInvalidKind, "candidate kind is not a supported value"
	}
	if !candidate.Trust.Valid() {
		return RejectionInvalidTrust, "candidate trust is not a supported value"
	}
	if !validScore(candidate.Confidence) {
		return RejectionConfidenceOutOfRange, "candidate confidence must be between 0 and 1"
	}
	if !validScore(candidate.Importance) {
		return RejectionImportanceOutOfRange, "candidate importance must be between 0 and 1"
	}

	return "", ""
}

// limits resolves the configured rune bounds with their zero-value defaults.
func (v *Validator) limits() (int, int) {
	minRunes, maxRunes := domain.MinTextLength, domain.MaxTextLength
	if v != nil && v.MinRunes > 0 {
		minRunes = v.MinRunes
	}
	if v != nil && v.MaxRunes > 0 {
		maxRunes = v.MaxRunes
	}
	return minRunes, maxRunes
}

// nowUTC resolves the configured clock and normalizes it to UTC.
func (v *Validator) nowUTC() time.Time {
	if v != nil && v.Now != nil {
		return v.Now().UTC()
	}
	return time.Now().UTC()
}

// containsRuneTable reports whether s contains a rune in table.
func containsRuneTable(s string, table *unicode.RangeTable) bool {
	for _, r := range s {
		if unicode.Is(table, r) {
			return true
		}
	}
	return false
}

// validScore reports whether v is a finite number in [0,1].
func validScore(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= 1
}
