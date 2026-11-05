package pipeline

import (
	"regexp"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"memory-core/internal/domain"
)

// EntityResolver resolves a surface name to a known graph entity. Resolve must
// be case-insensitive and alias-aware when the implementation supports aliases.
type EntityResolver interface {
	Resolve(name string) (domain.EntityRef, bool)
}

// Gazetteer is an in-memory, concurrency-safe entity name and alias table. Add
// and Resolve may run concurrently. Lookups are trimmed, case-insensitive, and
// alias-aware; the most recent Add for a key wins.
type Gazetteer struct {
	mu      sync.RWMutex
	entries map[string]domain.EntityRef
}

// NewGazetteer returns an empty Gazetteer ready for Add and Resolve.
func NewGazetteer() *Gazetteer {
	return &Gazetteer{entries: make(map[string]domain.EntityRef)}
}

// Add registers ref under its name and every supplied alias. A zero ref is
// ignored. Empty names and aliases are ignored. Keys are normalized by
// trimming and lowercasing, so lookups are case-insensitive.
func (g *Gazetteer) Add(ref domain.EntityRef, aliases ...string) {
	if g == nil || ref.IsZero() {
		return
	}

	keys := make([]string, 0, 1+len(aliases))
	if key, ok := gazetteerKey(ref.Name); ok {
		keys = append(keys, key)
	}
	for _, alias := range aliases {
		if key, ok := gazetteerKey(alias); ok {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if g.entries == nil {
		g.entries = make(map[string]domain.EntityRef)
	}
	for _, key := range keys {
		g.entries[key] = ref
	}
}

// Resolve returns the entity registered for name or one of its aliases. The
// lookup trims surrounding whitespace and ignores case.
func (g *Gazetteer) Resolve(name string) (domain.EntityRef, bool) {
	if g == nil {
		return domain.EntityRef{}, false
	}
	key, ok := gazetteerKey(name)
	if !ok {
		return domain.EntityRef{}, false
	}

	g.mu.RLock()
	ref, found := g.entries[key]
	g.mu.RUnlock()
	return ref, found
}

// gazetteerKey normalizes one lookup key and rejects blank names.
func gazetteerKey(name string) (string, bool) {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" {
		return "", false
	}
	return key, true
}

// AtomCandidate is one pre-persistence atom proposed by the rule atomizer. It
// carries the source clause as Text and Evidence.Span, a structured claim, and
// rule-based scores. It is not yet an Atom: identity, namespace, timestamps,
// and lifecycle fields are assigned by later pipeline stages.
type AtomCandidate struct {
	Text       string
	Kind       domain.Kind
	Claim      domain.Claim
	Evidence   domain.Evidence
	Trust      domain.Trust
	Confidence float64
	Importance float64
}

// Atomizer extracts atom candidates from raw source content with deterministic
// rules only; it never calls a model or the network. Gazetteer is optional; when
// set, relation candidates resolve both endpoints through it. A nil Atomizer or
// a nil Gazetteer is safe: relation patterns simply do not match.
type Atomizer struct {
	Gazetteer EntityResolver
}

// NewAtomizer returns an Atomizer without a gazetteer. Set Gazetteer before
// calling Atomize to enable resolved relation candidates.
func NewAtomizer() *Atomizer {
	return &Atomizer{}
}

// Atomize splits content into clauses and returns one candidate per non-empty
// clause, in input order. Per clause the first matching rule wins in the fixed
// order preference, decision, task, relation, fact, and note fallback.
//
// Every candidate carries the trimmed clause as Text and Evidence.Span, with
// Evidence.Start and Evidence.End as byte offsets into content.
func (a *Atomizer) Atomize(content string) []AtomCandidate {
	if a == nil {
		a = NewAtomizer()
	}

	clauses := splitClauses(content)
	candidates := make([]AtomCandidate, 0, len(clauses))
	for _, clause := range clauses {
		candidate := a.atomizeClause(clause.text)
		candidate.Text = clause.text
		candidate.Evidence.Span = clause.text
		candidate.Evidence.Start = clause.start
		candidate.Evidence.End = clause.end
		candidate.Trust = domain.TrustUser
		applyClauseQualifiers(&candidate.Claim, clause.text)
		candidates = append(candidates, candidate)
	}
	return candidates
}

// AtomizeSource atomizes ev.Content and copies ev.ID into every candidate's
// Evidence.SourceEventID.
func (a *Atomizer) AtomizeSource(ev domain.SourceEvent) []AtomCandidate {
	candidates := a.Atomize(ev.Content)
	for i := range candidates {
		candidates[i].Evidence.SourceEventID = ev.ID
	}
	return candidates
}

// Rule confidences and importances. They are deterministic priors by kind, not
// learned scores; every value stays within the domain's 0..1 range.
const (
	preferenceConfidence = 0.80
	preferenceImportance = 0.60
	decisionConfidence   = 0.85
	decisionImportance   = 0.70
	taskConfidence       = 0.85
	taskImportance       = 0.75
	relationConfidence   = 0.90
	relationImportance   = 0.70
	factConfidence       = 0.70
	factImportance       = 0.50
	noteConfidence       = 0.30
	noteImportance       = 0.20
)

// Rule patterns. Each pattern is anchored at the start of a clause so a rule
// can never claim a span it did not consume from the beginning.
var (
	preferenceEnglishRE  = regexp.MustCompile(`(?i)^i\s+(prefer|like|love|enjoy|hate|dislike)\s+(.+)$`)
	preferenceFavoriteRE = regexp.MustCompile(`(?i)^my\s+favou?rite\s+(.+?)\s+is\s+(.+)$`)
	preferenceChineseRE  = regexp.MustCompile(`^我\s*(更喜欢|喜欢|讨厌|不喜欢)\s*(.+)$`)

	decisionToRE           = regexp.MustCompile(`(?i)^(?:i|we)\s+decided\s+to\s+(.+)$`)
	decisionGoRE           = regexp.MustCompile(`(?i)^i(?:'ll|’ll| will)\s+go\s+with\s+(.+)$`)
	decisionLetRE          = regexp.MustCompile(`(?i)^let(?:'s|’s| us)\s+use\s+(.+)$`)
	decisionChineseRE      = regexp.MustCompile(`^我(?:们)?决定(?:采用)?\s*(.+)$`)
	decisionAdoptChineseRE = regexp.MustCompile(`^决定采用\s*(.+)$`)

	taskNeedRE        = regexp.MustCompile(`(?i)^i\s+need\s+to\s+(.+)$`)
	taskRemindRE      = regexp.MustCompile(`(?i)^remind\s+me\s+to\s+(.+)$`)
	taskTodoRE        = regexp.MustCompile(`(?i)^todo\s*[:：]\s*(.+)$`)
	taskChineseRE     = regexp.MustCompile(`^记得\s*(.+)$`)
	taskChineseTodoRE = regexp.MustCompile(`^待办\s*[:：]\s*(.+)$`)

	factEnglishRE = regexp.MustCompile(`(?i)^(.+?)\s+is\s+(.+)$`)
	factChineseRE = regexp.MustCompile(`^(.+?)是(.+)$`)

	isoDateRE         = regexp.MustCompile(`\d{4}-\d{2}-\d{2}`)
	chineseDateRE     = regexp.MustCompile(`\d{4}年\d{1,2}月\d{1,2}日`)
	englishRelativeRE = regexp.MustCompile(`(?i)\b(?:today|tomorrow|yesterday|next\s+week|next\s+month)\b`)
	chineseRelativeRE = regexp.MustCompile(`今天|明天|后天|昨天|下周`)
	numberRE          = regexp.MustCompile(`\b\d+(?:\.\d+)?\b`)
	numericLiteralRE  = regexp.MustCompile(`^-?\d+(?:\.\d+)?$`)
)

// relationPattern is one relation connector plus its claim predicate.
type relationPattern struct {
	re        *regexp.Regexp
	predicate string
}

// relationPatterns is tried in this fixed order. English connectors precede the
// Chinese forms; a matched connector only produces a candidate when the
// gazetteer resolves both endpoints.
var relationPatterns = []relationPattern{
	{re: regexp.MustCompile(`(?i)^(.+?)\s+works\s+at\s+(.+)$`), predicate: "works_at"},
	{re: regexp.MustCompile(`(?i)^(.+?)\s+lives\s+in\s+(.+)$`), predicate: "lives_in"},
	{re: regexp.MustCompile(`(?i)^(.+?)\s+knows\s+(.+)$`), predicate: "knows"},
	{re: regexp.MustCompile(`(?i)^(.+?)\s+uses\s+(.+)$`), predicate: "uses"},
	{re: regexp.MustCompile(`^(.+?)\s*在\s*(.+?)\s*工作$`), predicate: "works_at"},
	{re: regexp.MustCompile(`^(.+?)\s*住在\s*(.+)$`), predicate: "lives_in"},
}

// atomizeClause applies the fixed rule order and always returns one candidate.
// The note rule is the fallback, so the boolean result is never false.
func (a *Atomizer) atomizeClause(clause string) AtomCandidate {
	if candidate, ok := matchPreference(clause); ok {
		return candidate
	}
	if candidate, ok := matchDecision(clause); ok {
		return candidate
	}
	if candidate, ok := matchTask(clause); ok {
		return candidate
	}
	if candidate, ok := a.matchRelation(clause); ok {
		return candidate
	}
	if candidate, ok := matchFact(clause, a.Gazetteer); ok {
		return candidate
	}
	return noteCandidate(clause)
}

// matchPreference implements the preference rule family.
func matchPreference(clause string) (AtomCandidate, bool) {
	if match := preferenceEnglishRE.FindStringSubmatch(clause); match != nil {
		object := strings.TrimSpace(match[2])
		if object == "" {
			return AtomCandidate{}, false
		}
		predicate := "prefers"
		polarity := domain.PolarityPositive
		switch strings.ToLower(match[1]) {
		case "like":
			predicate = "likes"
		case "hate", "dislike":
			polarity = domain.PolarityNegative
		}
		return preferenceCandidate(object, predicate, polarity), true
	}

	if match := preferenceFavoriteRE.FindStringSubmatch(clause); match != nil {
		object := strings.TrimSpace(match[2])
		if object == "" {
			return AtomCandidate{}, false
		}
		return preferenceCandidate(object, "prefers", domain.PolarityPositive), true
	}

	if match := preferenceChineseRE.FindStringSubmatch(clause); match != nil {
		object := strings.TrimSpace(match[2])
		if object == "" {
			return AtomCandidate{}, false
		}
		predicate := "likes"
		polarity := domain.PolarityPositive
		switch match[1] {
		case "更喜欢":
			predicate = "prefers"
		case "讨厌", "不喜欢":
			predicate = "prefers"
			polarity = domain.PolarityNegative
		}
		return preferenceCandidate(object, predicate, polarity), true
	}

	return AtomCandidate{}, false
}

// preferenceCandidate builds a preference with subject "user".
func preferenceCandidate(object, predicate string, polarity domain.Polarity) AtomCandidate {
	return AtomCandidate{
		Kind: domain.KindPreference,
		Claim: domain.Claim{
			Subject:   domain.EntityRef{Name: "user"},
			Predicate: predicate,
			Object:    literalObject(object),
			Polarity:  polarity,
		},
		Confidence: preferenceConfidence,
		Importance: preferenceImportance,
	}
}

// matchDecision implements the decision rule family.
func matchDecision(clause string) (AtomCandidate, bool) {
	for _, re := range []*regexp.Regexp{
		decisionToRE,
		decisionGoRE,
		decisionLetRE,
		decisionChineseRE,
		decisionAdoptChineseRE,
	} {
		if match := re.FindStringSubmatch(clause); match != nil {
			object := strings.TrimSpace(match[1])
			if object == "" {
				return AtomCandidate{}, false
			}
			return decisionCandidate(object), true
		}
	}
	return AtomCandidate{}, false
}

// decisionCandidate builds a decision with subject "user".
func decisionCandidate(object string) AtomCandidate {
	return AtomCandidate{
		Kind: domain.KindDecision,
		Claim: domain.Claim{
			Subject:   domain.EntityRef{Name: "user"},
			Predicate: "decided",
			Object:    literalObject(object),
			Polarity:  domain.PolarityPositive,
		},
		Confidence: decisionConfidence,
		Importance: decisionImportance,
	}
}

// matchTask implements the task rule family.
func matchTask(clause string) (AtomCandidate, bool) {
	for _, re := range []*regexp.Regexp{
		taskNeedRE,
		taskRemindRE,
		taskTodoRE,
		taskChineseRE,
		taskChineseTodoRE,
	} {
		if match := re.FindStringSubmatch(clause); match != nil {
			object := strings.TrimSpace(match[1])
			if object == "" {
				return AtomCandidate{}, false
			}
			return taskCandidate(object), true
		}
	}
	return AtomCandidate{}, false
}

// taskCandidate builds a task with subject "user".
func taskCandidate(object string) AtomCandidate {
	return AtomCandidate{
		Kind: domain.KindTask,
		Claim: domain.Claim{
			Subject:   domain.EntityRef{Name: "user"},
			Predicate: "task",
			Object:    literalObject(object),
			Polarity:  domain.PolarityPositive,
		},
		Confidence: taskConfidence,
		Importance: taskImportance,
	}
}

// matchRelation implements the relation rule family. Both endpoints must resolve
// through the gazetteer; an unresolved endpoint never becomes an entity guess.
func (a *Atomizer) matchRelation(clause string) (AtomCandidate, bool) {
	if a == nil || a.Gazetteer == nil {
		return AtomCandidate{}, false
	}

	for _, pattern := range relationPatterns {
		match := pattern.re.FindStringSubmatch(clause)
		if match == nil {
			continue
		}
		subjectName := strings.TrimSpace(match[1])
		objectName := strings.TrimSpace(match[2])
		if subjectName == "" || objectName == "" {
			continue
		}
		subject, subjectOK := a.Gazetteer.Resolve(subjectName)
		if !subjectOK || subject.IsZero() {
			continue
		}
		object, objectOK := a.Gazetteer.Resolve(objectName)
		if !objectOK || object.IsZero() {
			continue
		}
		objectRef := object
		return AtomCandidate{
			Kind: domain.KindFact,
			Claim: domain.Claim{
				Subject:   subject,
				Predicate: pattern.predicate,
				Object: domain.ClaimObject{
					Entity: &objectRef,
				},
				Polarity: domain.PolarityPositive,
			},
			Confidence: relationConfidence,
			Importance: relationImportance,
		}, true
	}
	return AtomCandidate{}, false
}

// matchFact implements the fact rule family. The subject is grounded in the
// clause text and upgraded to an entity only when the gazetteer resolves it; the
// object stays a literal.
func matchFact(clause string, resolver EntityResolver) (AtomCandidate, bool) {
	for _, re := range []*regexp.Regexp{factEnglishRE, factChineseRE} {
		match := re.FindStringSubmatch(clause)
		if match == nil {
			continue
		}
		subjectName := strings.TrimSpace(match[1])
		object := strings.TrimSpace(match[2])
		if subjectName == "" || object == "" {
			continue
		}
		subject := domain.EntityRef{Name: subjectName}
		if resolver != nil {
			if resolved, ok := resolver.Resolve(subjectName); ok && !resolved.IsZero() {
				subject = resolved
			}
		}
		return AtomCandidate{
			Kind: domain.KindFact,
			Claim: domain.Claim{
				Subject:   subject,
				Predicate: "is",
				Object:    literalObject(object),
				Polarity:  domain.PolarityPositive,
			},
			Confidence: factConfidence,
			Importance: factImportance,
		}, true
	}
	return AtomCandidate{}, false
}

// noteCandidate is the no-pattern fallback. It never invents a factual claim:
// the whole clause is stored as the note's literal object.
func noteCandidate(clause string) AtomCandidate {
	return AtomCandidate{
		Kind: domain.KindNote,
		Claim: domain.Claim{
			Subject:   domain.EntityRef{Name: "user"},
			Predicate: "note",
			Object:    literalObject(clause),
			Polarity:  domain.PolarityPositive,
		},
		Confidence: noteConfidence,
		Importance: noteImportance,
	}
}

// literalObject builds a literal claim object and classifies numeric values.
func literalObject(value string) domain.ClaimObject {
	value = strings.TrimSpace(value)
	literalType := domain.LiteralText
	if numericLiteralRE.MatchString(value) {
		literalType = domain.LiteralNumber
	}
	return domain.ClaimObject{Literal: value, LiteralType: literalType}
}

// clauseSpan is one non-empty clause plus its byte offsets in the source text.
type clauseSpan struct {
	text  string
	start int
	end   int
}

// splitClauses splits content on terminal punctuation (.?!。！？), semicolons
// (;；), and newlines. A dot between two ASCII digits is treated as a decimal
// point, not a terminator. Returned spans are trimmed of surrounding whitespace
// and trailing punctuation and carry byte offsets into content.
func splitClauses(content string) []clauseSpan {
	clauses := make([]clauseSpan, 0, 4)
	start := 0
	for i := 0; i < len(content); {
		r, size := utf8.DecodeRuneInString(content[i:])
		if !isClauseSeparator(r) || (r == '.' && isDecimalPoint(content, i)) {
			i += size
			continue
		}
		clauses = appendClause(clauses, content, start, i)
		i += size
		start = i
	}
	return appendClause(clauses, content, start, len(content))
}

// appendClause trims one raw slice and appends it when non-empty.
func appendClause(clauses []clauseSpan, content string, start, end int) []clauseSpan {
	if start >= end {
		return clauses
	}

	raw := content[start:end]
	leading := 0
	for leading < len(raw) {
		r, size := utf8.DecodeRuneInString(raw[leading:])
		if !unicode.IsSpace(r) {
			break
		}
		leading += size
	}

	trimmed := strings.TrimRightFunc(raw[leading:], func(r rune) bool {
		return unicode.IsSpace(r) || isTerminalPunctuation(r)
	})
	if trimmed == "" {
		return clauses
	}

	clauseStart := start + leading
	return append(clauses, clauseSpan{
		text:  trimmed,
		start: clauseStart,
		end:   clauseStart + len(trimmed),
	})
}

// isClauseSeparator reports whether r ends a clause.
func isClauseSeparator(r rune) bool {
	switch r {
	case '.', '?', '!', '。', '！', '？', ';', '；', '\n', '\r':
		return true
	default:
		return false
	}
}

// isTerminalPunctuation reports whether r is trailing punctuation to trim.
func isTerminalPunctuation(r rune) bool {
	switch r {
	case '.', '?', '!', '。', '！', '？', ';', '；':
		return true
	default:
		return false
	}
}

// isDecimalPoint reports whether the dot at byte index i sits between digits.
func isDecimalPoint(content string, i int) bool {
	if i <= 0 || i+1 >= len(content) {
		return false
	}
	return isASCIIDigit(content[i-1]) && isASCIIDigit(content[i+1])
}

// isASCIIDigit reports whether b is an ASCII decimal digit.
func isASCIIDigit(b byte) bool { return b >= '0' && b <= '9' }

// applyClauseQualifiers records the first date and the first non-date number in
// the clause under the "date" and "number" qualifier keys.
func applyClauseQualifiers(claim *domain.Claim, clause string) {
	date, dateStart, dateEnd, hasDate := findDate(clause)
	number, hasNumber := findNumber(clause, dateStart, dateEnd, hasDate)
	if !hasDate && !hasNumber {
		return
	}
	if claim.Qualifiers == nil {
		claim.Qualifiers = make(map[string]string, 2)
	}
	if hasDate {
		claim.Qualifiers["date"] = date
	}
	if hasNumber {
		claim.Qualifiers["number"] = number
	}
}

// findDate returns the earliest date expression in clause. Absolute forms win
// ties because they are checked before relative forms at the same offset.
func findDate(clause string) (string, int, int, bool) {
	patterns := []*regexp.Regexp{isoDateRE, chineseDateRE, englishRelativeRE, chineseRelativeRE}
	bestStart, bestEnd := -1, -1
	best := ""
	for _, re := range patterns {
		loc := re.FindStringIndex(clause)
		if loc == nil {
			continue
		}
		if bestStart == -1 || loc[0] < bestStart {
			bestStart, bestEnd = loc[0], loc[1]
			best = clause[loc[0]:loc[1]]
		}
	}
	if bestStart == -1 {
		return "", 0, 0, false
	}
	return best, bestStart, bestEnd, true
}

// findNumber returns the first number that does not overlap the date span.
func findNumber(clause string, dateStart, dateEnd int, hasDate bool) (string, bool) {
	for _, loc := range numberRE.FindAllStringIndex(clause, -1) {
		if hasDate && loc[0] < dateEnd && dateStart < loc[1] {
			continue
		}
		return clause[loc[0]:loc[1]], true
	}
	return "", false
}
