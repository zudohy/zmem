package segment

import (
	"strings"
	"sync"
	"unicode"

	"github.com/go-ego/gse"
)

var (
	once      sync.Once
	segmenter gse.Segmenter
	initErr   error
)

func initSegmenter() {
	segmenter, initErr = gse.NewEmbed("zh_s")
}

// Warm initializes the embedded Chinese segmenter before the first request.
// The model load is expensive enough to exceed the plugin's context budget.
func Warm() {
	once.Do(initSegmenter)
}

func cut(text string) []string {
	once.Do(initSegmenter)
	if initErr != nil {
		return fallbackCut(text)
	}
	return segmenter.CutSearch(text, true)
}

func Tokenize(text string) string {
	parts := cut(text)
	tokens := make([]string, 0, len(parts))
	for _, part := range parts {
		for _, token := range splitToken(part) {
			if token != "" {
				tokens = append(tokens, token)
			}
		}
	}
	if len(tokens) == 0 {
		return ""
	}
	return strings.Join(tokens, " ")
}

func TokenizeQuery(query string) string {
	query = strings.TrimSpace(query)
	if query == "" {
		return query
	}
	// CJK queries keep their implicit AND semantics for precision. Latin
	// queries pass through untouched so FTS syntax (quotes, AND/OR) keeps
	// working — except camelCase queries, whose document side now splits into
	// whole + sub-words; matching ANY part is the intent, so the parts OR
	// together (AND would demand the whole word, which the doc rarely keeps).
	if HasCJK(query) {
		return Tokenize(query)
	}
	if hasCamelBoundaries(query) {
		tokens := strings.Fields(Tokenize(query))
		if len(tokens) > 1 {
			return "(" + strings.Join(tokens, " OR ") + ")"
		}
		return tokens[0]
	}
	return query
}

func hasCamelBoundaries(s string) bool {
	runes := []rune(s)
	for i := 1; i < len(runes); i++ {
		if unicode.IsLower(runes[i-1]) && unicode.IsUpper(runes[i]) {
			return true
		}
	}
	return false
}

func HasCJK(text string) bool {
	for _, r := range text {
		if isCJK(r) {
			return true
		}
	}
	return false
}

func splitToken(token string) []string {
	parts := strings.FieldsFunc(strings.ToLower(token), func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsNumber(r) || isCJK(r))
	})
	// Case folding erases camelCase boundaries before tokenizing, so a query
	// for one word of an identifier ("pruneflags") never reaches "TestPruneFlags".
	// Recover the sub-words from the original token; the whole word is already
	// present, so only genuinely multi-part runs add tokens.
	for _, run := range latinRuns(token) {
		if subs := splitCamelRun(run); len(subs) > 1 {
			for _, sub := range subs {
				parts = append(parts, strings.ToLower(sub))
			}
		}
	}
	return parts
}

// latinRuns extracts maximal latin letter/digit runs, dropping punctuation
// and CJK so case structure survives for splitCamelRun.
func latinRuns(token string) []string {
	runes := []rune(token)
	runs := make([]string, 0, 4)
	start := -1
	flush := func(end int) {
		if start >= 0 && end > start {
			runs = append(runs, string(runes[start:end]))
		}
		start = -1
	}
	for i, r := range runes {
		if (unicode.IsLetter(r) || unicode.IsNumber(r)) && !isCJK(r) {
			if start < 0 {
				start = i
			}
			continue
		}
		flush(i)
	}
	flush(len(runes))
	return runs
}

// splitCamelRun breaks one latin run at camelCase boundaries,
// e.g. "TestPruneFlags" -> ["Test", "Prune", "Flags"]. A run without a
// boundary comes back as a single element, which callers use to add nothing.
func splitCamelRun(run string) []string {
	runes := []rune(run)
	var parts []string
	start := 0
	flush := func(end int) {
		if end > start {
			parts = append(parts, string(runes[start:end]))
		}
	}
	for i := 1; i < len(runes); i++ {
		prev, cur := runes[i-1], runes[i]
		boundary := unicode.IsLower(prev) && unicode.IsUpper(cur)
		if !boundary && unicode.IsUpper(prev) && unicode.IsUpper(cur) && i+1 < len(runes) {
			boundary = unicode.IsLower(runes[i+1])
		}
		if boundary {
			flush(i)
			start = i
		}
	}
	flush(len(runes))
	return parts
}

func fallbackCut(text string) []string {
	tokens := make([]string, 0, len(text)/2+1)
	latin := make([]rune, 0, 16)
	cjk := make([]rune, 0, 8)

	flushLatin := func() {
		if len(latin) == 0 {
			return
		}
		tokens = append(tokens, strings.ToLower(string(latin)))
		latin = latin[:0]
	}
	flushCJK := func() {
		if len(cjk) == 1 {
			tokens = append(tokens, string(cjk))
		} else {
			for i := 0; i+1 < len(cjk); i++ {
				tokens = append(tokens, string(cjk[i:i+2]))
			}
		}
		cjk = cjk[:0]
	}

	for _, r := range text {
		switch {
		case isCJK(r):
			flushLatin()
			cjk = append(cjk, r)
		case unicode.IsLetter(r) || unicode.IsNumber(r):
			flushCJK()
			latin = append(latin, r)
		default:
			flushLatin()
			flushCJK()
		}
	}
	flushLatin()
	flushCJK()
	return tokens
}

func isCJK(r rune) bool {
	switch {
	case r >= 0x1100 && r <= 0x11FF:
		return true
	case r >= 0x3040 && r <= 0x30FF:
		return true
	case r >= 0x31F0 && r <= 0x31FF:
		return true
	case r >= 0x3400 && r <= 0x4DBF:
		return true
	case r >= 0x4E00 && r <= 0x9FFF:
		return true
	case r >= 0xAC00 && r <= 0xD7AF:
		return true
	case r >= 0xF900 && r <= 0xFAFF:
		return true
	case r >= 0xFF66 && r <= 0xFF9F:
		return true
	case r >= 0x20000 && r <= 0x2FA1F:
		return true
	default:
		return false
	}
}
