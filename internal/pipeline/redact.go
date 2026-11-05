package pipeline

import (
	"regexp"
	"strconv"
	"sync"
)

// redactionTotalKey is the report entry holding the total number of
// replacements across every configured pattern. It is never a pattern name.
const redactionTotalKey = "total"

// redactionPattern is one compiled secret pattern plus its stable replacement
// marker. Patterns are compiled when the Redactor is built and only read by
// Redact, so the regexp engine's concurrency guarantees apply.
type redactionPattern struct {
	name        string
	re          *regexp.Regexp
	replacement string
}

// Redactor removes secrets from text and reports how many matches each pattern
// produced. The report deliberately contains only pattern names and decimal
// counts, never matched text: it is persisted as source_events.redaction_report.
//
// A Redactor is safe for concurrent Redact calls. AddPattern also takes the
// lock, so configuration may be extended while other goroutines redact.
type Redactor struct {
	mu       sync.RWMutex
	patterns []redactionPattern
}

// NewRedactor returns a Redactor configured with the built-in patterns:
// PEM private-key blocks, OpenAI sk- keys, AWS AKIA access key IDs, GitHub
// ghp_ tokens, Bearer tokens (case-insensitive), and api_key= / api-key: /
// apikey= assignments. Patterns are compiled once here.
func NewRedactor() *Redactor {
	r := &Redactor{
		patterns: []redactionPattern{
			{
				name: "private_key",
				re: regexp.MustCompile(
					`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`),
			},
			{
				name: "openai_key",
				re:   regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}`),
			},
			{
				name: "aws_access_key",
				re:   regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
			},
			{
				name: "github_token",
				re:   regexp.MustCompile(`\bghp_[A-Za-z0-9]{20,}\b`),
			},
			{
				name: "bearer_token",
				re:   regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]{8,}`),
			},
			{
				name: "api_key",
				re: regexp.MustCompile(
					`(?i)\b(?:api[_-]?key|apikey)\s*[:=]\s*["']?[A-Za-z0-9._~+/=-]{4,}["']?`),
			},
		},
	}
	for i := range r.patterns {
		r.patterns[i].replacement = defaultReplacement(r.patterns[i].name)
	}
	return r
}

// defaultReplacement returns the stable marker used when a caller supplies an
// empty replacement. The marker never embeds matched text.
func defaultReplacement(name string) string { return "[REDACTED:" + name + "]" }

// AddPattern registers a configurable pattern under name. A nil regexp or an
// empty name is ignored. An empty replacement becomes the stable
// "[REDACTED:<name>]" marker. Re-adding a name replaces that pattern in place;
// a new name is appended after the built-ins. Pattern order is deterministic.
func (r *Redactor) AddPattern(name string, re *regexp.Regexp, replacement string) {
	if r == nil || re == nil || name == "" {
		return
	}
	if replacement == "" {
		replacement = defaultReplacement(name)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.patterns {
		if r.patterns[i].name == name {
			r.patterns[i].re = re
			r.patterns[i].replacement = replacement
			return
		}
	}
	r.patterns = append(r.patterns, redactionPattern{name: name, re: re, replacement: replacement})
}

// Redact replaces every built-in and configured pattern occurrence in text with
// its stable marker. It returns the redacted text and a report keyed by pattern
// name whose values are decimal match counts. The report always carries a
// "total" entry; it never contains matched text. With no matches the report is
// {"total":"0"}.
func (r *Redactor) Redact(text string) (string, map[string]string) {
	report := make(map[string]string, 1)
	if r == nil {
		report[redactionTotalKey] = "0"
		return text, report
	}

	r.mu.RLock()
	patterns := make([]redactionPattern, len(r.patterns))
	copy(patterns, r.patterns)
	r.mu.RUnlock()

	redacted := text
	total := 0
	for _, pattern := range patterns {
		count := 0
		redacted = pattern.re.ReplaceAllStringFunc(redacted, func(string) string {
			count++
			return pattern.replacement
		})
		if count > 0 {
			report[pattern.name] = strconv.Itoa(count)
			total += count
		}
	}
	report[redactionTotalKey] = strconv.Itoa(total)
	return redacted, report
}

// mergeCounts adds the per-pattern counts from src into dst, ignoring each
// report's total entry so the merged total can be recomputed once.
func mergeCounts(dst, src map[string]string) {
	for name, raw := range src {
		if name == redactionTotalKey {
			continue
		}
		count, err := strconv.Atoi(raw)
		if err != nil || count == 0 {
			continue
		}
		previous, _ := strconv.Atoi(dst[name])
		dst[name] = strconv.Itoa(previous + count)
	}
}

// finalizeReport recomputes the total entry from the per-pattern entries.
func finalizeReport(report map[string]string) {
	total := 0
	for name, raw := range report {
		if name == redactionTotalKey {
			continue
		}
		count, err := strconv.Atoi(raw)
		if err != nil {
			continue
		}
		total += count
	}
	report[redactionTotalKey] = strconv.Itoa(total)
}
