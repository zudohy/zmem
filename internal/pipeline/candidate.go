package pipeline

import (
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"memory-core/internal/domain"
)

type EntityResolver interface {
	Resolve(name string) (domain.EntityRef, bool)
}

type Gazetteer struct {
	mu      sync.RWMutex
	entries map[string]domain.EntityRef
}

func NewGazetteer() *Gazetteer {
	return &Gazetteer{entries: make(map[string]domain.EntityRef)}
}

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

func gazetteerKey(name string) (string, bool) {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" {
		return "", false
	}
	return key, true
}

type AtomCandidate struct {
	Text       string
	Kind       domain.Kind
	Claim      domain.Claim
	Evidence   domain.Evidence
	Trust      domain.Trust
	Confidence float64
	Importance float64
}

func isNumericLiteral(value string) bool {
	_, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	return err == nil
}

func literalObject(value string) domain.ClaimObject {
	value = strings.TrimSpace(value)
	literalType := domain.LiteralText
	if _, err := strconv.ParseFloat(value, 64); err == nil {
		literalType = domain.LiteralNumber
	}
	return domain.ClaimObject{Literal: value, LiteralType: literalType}
}

type clauseSpan struct {
	text  string
	start int
	end   int
}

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
	return append(clauses, clauseSpan{text: trimmed, start: clauseStart, end: clauseStart + len(trimmed)})
}

func isClauseSeparator(r rune) bool {
	switch r {
	case '.', '?', '!', '\u3002', '\uFF01', '\uFF1F', ';', '\uFF1B', '\n', '\r':
		return true
	default:
		return false
	}
}

func isTerminalPunctuation(r rune) bool {
	switch r {
	case '.', '?', '!', '\u3002', '\uFF01', '\uFF1F', ';', '\uFF1B':
		return true
	default:
		return false
	}
}

func isDecimalPoint(content string, i int) bool {
	if i <= 0 || i+1 >= len(content) {
		return false
	}
	return isASCIIDigit(content[i-1]) && isASCIIDigit(content[i+1])
}

func isASCIIDigit(b byte) bool { return b >= '0' && b <= '9' }
