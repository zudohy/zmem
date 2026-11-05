package pipeline

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"memory-core/internal/domain"
	"memory-core/internal/store"
)

// Normalization flags. They are stable identifiers carried on
// NormalizedCandidate so later pipeline stages can route or quarantine a
// candidate without re-deriving why it was changed.
const (
	flagUnknownPredicate     = "unknown_predicate"
	flagMissingSubjectEntity = "missing_subject_entity"
	flagUnparsedDate         = "unparsed_date"
	flagUnparsedNumber       = "unparsed_number"
	flagUnresolvedPronoun    = "unresolved_pronoun"
)

const normalizedDateLayout = "2006-01-02"

// defaultPredicateAliases maps common extraction synonyms onto the canonical
// predicate names registered in the predicates table. Caller-supplied aliases
// are merged over this table, so callers can both extend and override it.
var defaultPredicateAliases = map[string]string{
	"enjoy":    "prefers",
	"enjoys":   "prefers",
	"love":     "prefers",
	"loves":    "prefers",
	"hate":     "prefers",
	"hates":    "prefers",
	"dislike":  "prefers",
	"dislikes": "prefers",
	"prefer":   "prefers",
	"like":     "likes",
	"works at": "works_at",
	"lives in": "lives_in",
	"uses":     "uses",
}

// relocatedNoteRE recognises a Chinese relocation note such as
// "从北京搬到上海" or "从北京搬到了上海".
var relocatedNoteRE = regexp.MustCompile(`^从(.+?)搬到了?(.+)$`)

var (
	chineseDateQualifierRE = regexp.MustCompile(`^(\d{4})年(\d{1,2})月(\d{1,2})日$`)
	isoDateObjectRE        = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	chineseDateObjectRE    = regexp.MustCompile(`^\d{4}年\d{1,2}月\d{1,2}日$`)
)

// englishPronouns is the exact-match set of English pronouns this normalizer
// will resolve through the entity resolver. It never infers an antecedent.
var englishPronouns = map[string]struct{}{
	"he": {}, "she": {}, "they": {}, "it": {},
	"him": {}, "her": {}, "them": {},
}

// chinesePronouns is the exact-match set of Chinese pronouns.
var chinesePronouns = map[string]struct{}{
	"他": {}, "她": {}, "它": {}, "他们": {}, "她们": {}, "它们": {}, "其": {},
}

// PredicatePolicy is the registered cardinality policy for one predicate.
// Unknown is false for rows loaded from the predicates table; a caller can set
// it true to force the missing-policy behaviour on a derived predicate.
type PredicatePolicy struct {
	Cardinality domain.Cardinality
	Unknown     bool
}

// LoadPredicatePolicies reads every row from the predicates table and returns
// its name-to-policy map. Every loaded policy has Unknown=false. The read uses
// Store.WithWriteTx because the store does not yet expose a dedicated predicate
// read API; no schema or store method is added by this package.
func LoadPredicatePolicies(ctx context.Context, s *store.Store) (map[string]PredicatePolicy, error) {
	if s == nil {
		return nil, fmt.Errorf("pipeline: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	policies := make(map[string]PredicatePolicy)
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT name, cardinality, description FROM predicates ORDER BY name ASC`)
		if err != nil {
			return fmt.Errorf("query predicates: %w", err)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var name, cardinality, description string
			if err := rows.Scan(&name, &cardinality, &description); err != nil {
				return fmt.Errorf("scan predicate row: %w", err)
			}
			parsed := domain.Cardinality(cardinality)
			if !parsed.Valid() {
				return fmt.Errorf("predicate %q has invalid cardinality %q", name, cardinality)
			}
			policies[name] = PredicatePolicy{Cardinality: parsed, Unknown: false}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate predicates: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("pipeline: load predicate policies: %w", err)
	}
	return policies, nil
}

// NormalizedCandidate is one candidate after predicate mapping, entity linking,
// qualifier normalization, and cardinality policy application. AtomCandidate is
// embedded so every normalized candidate still carries the original text,
// evidence, kind, scores, and claim. Predicate is the final mapped predicate;
// Cardinality and SingleSlot come from the predicate registry. ValidFrom and
// ValidTo are only set when normalization derives a validity window.
type NormalizedCandidate struct {
	AtomCandidate
	Predicate   string
	Cardinality domain.Cardinality
	SingleSlot  string
	Flags       []string
	ValidFrom   *time.Time
	ValidTo     *time.Time
}

// Normalizer applies deterministic normalization to atomizer candidates.
// Resolver is optional; when nil, names stay grounded and no entity is invented.
// Policies is the predicate registry map from LoadPredicatePolicies. Aliases
// extends or overrides the default predicate synonym table. Now defaults to
// time.Now and is always used as UTC.
type Normalizer struct {
	Resolver EntityResolver
	Policies map[string]PredicatePolicy
	Aliases  map[string]string
	Now      func() time.Time
}

// Normalize normalizes one candidate. It returns two candidates when the input
// is a relocation note ("从A搬到B"), and exactly one otherwise. The relocation
// split and unresolved-pronoun note conversion keep the input Text and Evidence
// byte-for-byte.
func (n *Normalizer) Normalize(candidate AtomCandidate) []NormalizedCandidate {
	if n == nil {
		n = &Normalizer{}
	}
	now := n.nowUTC()

	if oldLocation, newLocation, ok := relocationMatch(candidate); ok {
		return n.splitRelocation(candidate, oldLocation, newLocation, now)
	}

	aliases := n.predicateAliases()
	return []NormalizedCandidate{n.normalizeOne(candidate, now, aliases)}
}

// NormalizeAll normalizes every candidate in order and concatenates the
// results, so a relocation note contributes two adjacent facts.
func (n *Normalizer) NormalizeAll(candidates []AtomCandidate) []NormalizedCandidate {
	normalized := make([]NormalizedCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		normalized = append(normalized, n.Normalize(candidate)...)
	}
	return normalized
}

// normalizeOne applies the single-candidate pipeline.
func (n *Normalizer) normalizeOne(candidate AtomCandidate, now time.Time, aliases map[string]string) NormalizedCandidate {
	base := copyCandidate(candidate)
	base.Claim.Predicate = mapPredicate(base.Claim.Predicate, aliases)

	if _, unresolved := n.resolvePronouns(&base.Claim); unresolved {
		return n.unresolvedPronounNote(base, now)
	}

	n.linkEntities(&base.Claim)
	flags := n.normalizeQualifiers(&base.Claim, now)
	return n.finish(base, flags, nil, nil)
}

// unresolvedPronounNote converts a candidate with an unresolved pronoun into a
// note. The whole original clause becomes the literal object; no antecedent is
// guessed and no entity is invented.
func (n *Normalizer) unresolvedPronounNote(candidate AtomCandidate, now time.Time) NormalizedCandidate {
	note := copyCandidate(candidate)
	note.Kind = domain.KindNote
	note.Claim = domain.Claim{
		Subject:    domain.EntityRef{Name: "user"},
		Predicate:  "note",
		Object:     literalObject(candidate.Text),
		Qualifiers: copyQualifiers(candidate.Claim.Qualifiers),
		Polarity:   domain.PolarityPositive,
	}

	flags := []string{flagUnresolvedPronoun}
	flags = append(flags, n.normalizeQualifiers(&note.Claim, now)...)
	return n.finish(note, flags, nil, nil)
}

// splitRelocation turns a relocation note into two time-scoped lives_in facts:
// the old location ends at Now and the new location starts at Now.
func (n *Normalizer) splitRelocation(candidate AtomCandidate, oldLocation, newLocation string, now time.Time) []NormalizedCandidate {
	subject := candidate.Claim.Subject
	if subject.IsZero() {
		subject = domain.EntityRef{Name: "user"}
	}
	if subject.ID == "" {
		if resolved, ok := n.resolve(subject.Name); ok {
			subject = resolved
		}
	}

	oldBase := copyCandidate(candidate)
	oldBase.Kind = domain.KindFact
	oldBase.Claim = domain.Claim{
		Subject:    subject,
		Predicate:  "lives_in",
		Object:     n.locationObject(oldLocation),
		Qualifiers: copyQualifiers(candidate.Claim.Qualifiers),
		Polarity:   domain.PolarityPositive,
	}

	newBase := copyCandidate(candidate)
	newBase.Kind = domain.KindFact
	newBase.Claim = domain.Claim{
		Subject:    subject,
		Predicate:  "lives_in",
		Object:     n.locationObject(newLocation),
		Qualifiers: copyQualifiers(candidate.Claim.Qualifiers),
		Polarity:   domain.PolarityPositive,
	}

	oldFlags := n.normalizeQualifiers(&oldBase.Claim, now)
	newFlags := n.normalizeQualifiers(&newBase.Claim, now)

	validTo := now
	validFrom := now
	return []NormalizedCandidate{
		n.finish(oldBase, oldFlags, nil, &validTo),
		n.finish(newBase, newFlags, &validFrom, nil),
	}
}

// finish applies predicate cardinality and single-slot policy and assembles the
// normalized candidate. A predicate missing from the registry, or marked
// Unknown, is always multi and gets the unknown_predicate flag; it is never
// silently promoted to single.
func (n *Normalizer) finish(candidate AtomCandidate, flags []string, validFrom, validTo *time.Time) NormalizedCandidate {
	predicate := candidate.Claim.Predicate
	policy, known := n.Policies[predicate]

	cardinality := domain.CardinalityMulti
	singleSlot := ""
	switch {
	case known && !policy.Unknown && policy.Cardinality == domain.CardinalitySingle:
		cardinality = domain.CardinalitySingle
	case known && !policy.Unknown && policy.Cardinality == domain.CardinalityMulti:
		cardinality = domain.CardinalityMulti
	default:
		flags = addFlag(flags, flagUnknownPredicate)
	}

	if cardinality == domain.CardinalitySingle {
		if strings.TrimSpace(candidate.Claim.Subject.ID) == "" {
			flags = addFlag(flags, flagMissingSubjectEntity)
		} else {
			singleSlot = candidate.Claim.Subject.ID + "|" + predicate
		}
	}

	return NormalizedCandidate{
		AtomCandidate: candidate,
		Predicate:     predicate,
		Cardinality:   cardinality,
		SingleSlot:    singleSlot,
		Flags:         flags,
		ValidFrom:     validFrom,
		ValidTo:       validTo,
	}
}

// predicateAliases merges the defaults with the caller table. Keys are trimmed,
// lowercased, and whitespace-collapsed, so "Works  At" still matches. Caller
// entries win over defaults.
func (n *Normalizer) predicateAliases() map[string]string {
	merged := make(map[string]string, len(defaultPredicateAliases)+len(n.Aliases))
	for key, value := range defaultPredicateAliases {
		merged[key] = value
	}
	for key, value := range n.Aliases {
		normalizedKey := predicateAliasKey(key)
		canonical := strings.TrimSpace(value)
		if normalizedKey == "" || canonical == "" {
			continue
		}
		merged[normalizedKey] = canonical
	}
	return merged
}

// mapPredicate returns the canonical predicate for predicate, or the trimmed
// input when no alias applies.
func mapPredicate(predicate string, aliases map[string]string) string {
	trimmed := strings.TrimSpace(predicate)
	if trimmed == "" {
		return ""
	}
	if mapped, ok := aliases[predicateAliasKey(trimmed)]; ok {
		return mapped
	}
	return trimmed
}

// predicateAliasKey normalizes one alias or predicate lookup key.
func predicateAliasKey(value string) string {
	return strings.Join(strings.Fields(strings.ToLower(value)), " ")
}

// resolvePronouns resolves exact-match pronoun subjects and text objects. It
// reports whether any pronoun was found and whether any pronoun stayed
// unresolved; the latter converts the whole candidate into a note.
func (n *Normalizer) resolvePronouns(claim *domain.Claim) (found, unresolved bool) {
	if claim == nil {
		return false, false
	}

	if claim.Subject.ID == "" && isPronoun(claim.Subject.Name) {
		found = true
		if resolved, ok := n.resolve(claim.Subject.Name); ok {
			claim.Subject = resolved
		} else {
			unresolved = true
		}
	}

	objectIsText := claim.Object.LiteralType == "" || claim.Object.LiteralType == domain.LiteralText
	if !claim.Object.IsEntity() && claim.Object.IsLiteral() && objectIsText && isPronoun(claim.Object.Literal) {
		found = true
		if resolved, ok := n.resolve(claim.Object.Literal); ok {
			claim.Object = domain.ClaimObject{Entity: &resolved}
		} else {
			unresolved = true
		}
	}
	return found, unresolved
}

// isPronoun reports whether value is exactly one of the supported English or
// Chinese pronouns, ignoring case for the English forms.
func isPronoun(value string) bool {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return false
	}
	if _, ok := chinesePronouns[trimmed]; ok {
		return true
	}
	_, ok := englishPronouns[strings.ToLower(trimmed)]
	return ok
}

// linkEntities upgrades a name-only subject and a literal text object to the
// resolver's entity ref. Numeric and date objects are never resolved, and a
// failed lookup leaves the grounded representation untouched.
func (n *Normalizer) linkEntities(claim *domain.Claim) {
	if n.Resolver == nil || claim == nil {
		return
	}

	if claim.Subject.ID == "" {
		if resolved, ok := n.resolve(claim.Subject.Name); ok {
			claim.Subject = resolved
		}
	}

	if claim.Object.IsLiteral() && !claim.Object.IsEntity() && resolvableObject(claim.Object) {
		if resolved, ok := n.resolve(claim.Object.Literal); ok {
			claim.Object = domain.ClaimObject{Entity: &resolved}
		}
	}
}

// resolvableObject reports whether a literal object may be looked up as an
// entity. Numeric and date literals keep their literal representation.
func resolvableObject(object domain.ClaimObject) bool {
	if !object.IsLiteral() {
		return false
	}
	switch object.LiteralType {
	case domain.LiteralNumber, domain.LiteralDate:
		return false
	}

	value := strings.TrimSpace(object.Literal)
	if value == "" || numericLiteralRE.MatchString(value) {
		return false
	}
	if isoDateObjectRE.MatchString(value) || chineseDateObjectRE.MatchString(value) || isRelativeDateWord(value) {
		return false
	}
	return true
}

// locationObject resolves a relocation endpoint when possible; otherwise it
// stays a literal location name.
func (n *Normalizer) locationObject(location string) domain.ClaimObject {
	if resolved, ok := n.resolve(location); ok {
		return domain.ClaimObject{Entity: &resolved}
	}
	return literalObject(location)
}

// resolve performs one non-blank resolver lookup and rejects a zero ref.
func (n *Normalizer) resolve(name string) (domain.EntityRef, bool) {
	if n == nil || n.Resolver == nil {
		return domain.EntityRef{}, false
	}
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return domain.EntityRef{}, false
	}
	resolved, ok := n.Resolver.Resolve(trimmed)
	if !ok || resolved.IsZero() {
		return domain.EntityRef{}, false
	}
	return resolved, true
}

// normalizeQualifiers canonicalizes the first date and number qualifier. It
// returns flags for values that could not be parsed; unparseable values are
// left byte-for-byte unchanged.
func (n *Normalizer) normalizeQualifiers(claim *domain.Claim, now time.Time) []string {
	if claim == nil || len(claim.Qualifiers) == 0 {
		return nil
	}

	var flags []string
	if value, ok := claim.Qualifiers["date"]; ok {
		if normalized, parsed := normalizeDateQualifier(value, now); parsed {
			claim.Qualifiers["date"] = normalized
		} else {
			flags = addFlag(flags, flagUnparsedDate)
		}
	}
	if value, ok := claim.Qualifiers["number"]; ok {
		if normalized, parsed := normalizeNumberQualifier(value); parsed {
			claim.Qualifiers["number"] = normalized
		} else {
			flags = addFlag(flags, flagUnparsedNumber)
		}
	}
	return flags
}

// normalizeDateQualifier parses the supported absolute and relative date forms
// against now in UTC and returns the canonical YYYY-MM-DD value.
func normalizeDateQualifier(value string, now time.Time) (string, bool) {
	now = now.UTC()
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return value, false
	}

	switch strings.ToLower(trimmed) {
	case "today":
		return now.Format(normalizedDateLayout), true
	case "tomorrow":
		return now.AddDate(0, 0, 1).Format(normalizedDateLayout), true
	case "yesterday":
		return now.AddDate(0, 0, -1).Format(normalizedDateLayout), true
	case "next week":
		return now.AddDate(0, 0, 7).Format(normalizedDateLayout), true
	}
	switch trimmed {
	case "今天":
		return now.Format(normalizedDateLayout), true
	case "明天":
		return now.AddDate(0, 0, 1).Format(normalizedDateLayout), true
	case "后天":
		return now.AddDate(0, 0, 2).Format(normalizedDateLayout), true
	case "昨天":
		return now.AddDate(0, 0, -1).Format(normalizedDateLayout), true
	case "下周":
		return now.AddDate(0, 0, 7).Format(normalizedDateLayout), true
	}

	if parsed, err := time.Parse(normalizedDateLayout, trimmed); err == nil {
		return parsed.Format(normalizedDateLayout), true
	}

	match := chineseDateQualifierRE.FindStringSubmatch(trimmed)
	if match == nil {
		return value, false
	}
	year, yearErr := strconv.Atoi(match[1])
	month, monthErr := strconv.Atoi(match[2])
	day, dayErr := strconv.Atoi(match[3])
	if yearErr != nil || monthErr != nil || dayErr != nil {
		return value, false
	}
	parsed := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	if parsed.Year() != year || int(parsed.Month()) != month || parsed.Day() != day {
		return value, false
	}
	return parsed.Format(normalizedDateLayout), true
}

// normalizeNumberQualifier rewrites a parseable number without a trailing
// decimal representation and rejects NaN and infinities.
func normalizeNumberQualifier(value string) (string, bool) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return value, false
	}
	parsed, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
		return value, false
	}
	return strconv.FormatFloat(parsed, 'f', -1, 64), true
}

// isRelativeDateWord reports whether value is one of the supported relative
// date expressions. Such a literal is never treated as an entity name.
func isRelativeDateWord(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "today", "tomorrow", "yesterday", "next week":
		return true
	}
	switch strings.TrimSpace(value) {
	case "今天", "明天", "后天", "昨天", "下周":
		return true
	}
	return false
}

// relocationMatch reports whether candidate is a note that must be split into
// old and new residence facts.
func relocationMatch(candidate AtomCandidate) (oldLocation, newLocation string, ok bool) {
	if candidate.Kind != domain.KindNote {
		return "", "", false
	}
	match := relocatedNoteRE.FindStringSubmatch(strings.TrimSpace(candidate.Text))
	if match == nil {
		return "", "", false
	}
	oldLocation = strings.TrimSpace(match[1])
	newLocation = strings.TrimSpace(match[2])
	if oldLocation == "" || newLocation == "" {
		return "", "", false
	}
	return oldLocation, newLocation, true
}

// copyCandidate copies a candidate and its qualifier map so normalization never
// mutates the caller's value.
func copyCandidate(candidate AtomCandidate) AtomCandidate {
	copied := candidate
	copied.Claim.Qualifiers = copyQualifiers(candidate.Claim.Qualifiers)
	return copied
}

// copyQualifiers copies a qualifier map, preserving nil.
func copyQualifiers(qualifiers map[string]string) map[string]string {
	if qualifiers == nil {
		return nil
	}
	copied := make(map[string]string, len(qualifiers))
	for key, value := range qualifiers {
		copied[key] = value
	}
	return copied
}

// addFlag appends flag when it is not already present, keeping the discovery
// order deterministic and free of duplicates.
func addFlag(flags []string, flag string) []string {
	for _, existing := range flags {
		if existing == flag {
			return flags
		}
	}
	return append(flags, flag)
}

// nowUTC resolves the configured clock and normalizes it to UTC.
func (n *Normalizer) nowUTC() time.Time {
	if n != nil && n.Now != nil {
		return n.Now().UTC()
	}
	return time.Now().UTC()
}
