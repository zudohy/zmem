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
	if query == "" || !HasCJK(query) {
		return query
	}
	return Tokenize(query)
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
	return strings.FieldsFunc(strings.ToLower(token), func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsNumber(r) || isCJK(r))
	})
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
