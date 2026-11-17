package daemon

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"zmem/internal/domain"
)

// retroTextLimit bounds the deterministic retro summary.
const retroTextLimit = 1200

// closeSignal reports whether an event ends the current run and why.
func closeSignal(event domain.SourceEvent) (domain.ClosedBy, bool) {
	hook := strings.TrimSpace(event.Metadata["hook"])
	kind := strings.TrimSpace(event.Metadata["kind"])
	switch {
	case hook == "session.compaction" || kind == "session_end" && event.Metadata["reason"] == "compaction":
		return domain.ClosedByCompaction, true
	case hook == "stop" || kind == "session_end":
		return domain.ClosedByStop, true
	default:
		return "", false
	}
}

// closeRunWithRetro closes the open run for this session and, when the closure
// reason allows it, writes one retro atom summarising goal, outcome and steps.
// The retro trust is the weakest trust among its inputs, so a retro derived from
// tool output stays tool-trusted.
func (s *Server) closeRunWithRetro(ctx context.Context, agent authenticatedAgent, event domain.SourceEvent, closedBy domain.ClosedBy) {
	sessionID := strings.TrimSpace(event.SessionID)
	if sessionID == "" {
		return
	}
	run, hasOpen, err := s.store.FindOpenRun(ctx, sessionID, agent.NamespaceID)
	if err != nil || !hasOpen {
		return
	}

	steps, listErr := s.store.ListRunSteps(ctx, run.ID)
	if listErr != nil {
		return
	}

	summaryAtomID := ""
	if closedBy.GeneratesRetro() {
		if atom, ok := buildRetroAtom(run, steps, closedBy, eventTime(event)); ok {
			if committed, commitErr := s.store.CommitAtom(ctx, atom); commitErr == nil {
				summaryAtomID = committed.Atom.ID
			}
		}
	}

	status := domain.RunAbandoned
	switch closedBy {
	case domain.ClosedByFailure:
		status = domain.RunFailed
	case domain.ClosedByStop, domain.ClosedByCompaction:
		status = domain.RunDone
	}
	_, _ = s.store.CloseRun(ctx, run.ID, status, closedBy, eventTime(event), summaryAtomID)
}

// buildRetroAtom turns a closed run into one deterministic note atom. No model
// call is involved, so the retro is offline-testable and never fabricates.
func buildRetroAtom(run domain.Run, steps []domain.RunStep, closedBy domain.ClosedBy, endedAt time.Time) (domain.Atom, bool) {
	if len(steps) == 0 && strings.TrimSpace(run.Goal) == "" {
		return domain.Atom{}, false
	}

	var builder strings.Builder
	builder.WriteString("任务: ")
	builder.WriteString(runGoal(run.Goal))
	builder.WriteString("\n结果: ")
	builder.WriteString(string(closedBy))
	builder.WriteString("\n关键步骤:")
	limit := len(steps)
	if limit > 5 {
		limit = 5
	}
	trust := domain.TrustDerived
	for index := 0; index < limit; index++ {
		step := steps[index]
		builder.WriteString("\n")
		builder.WriteString(itoa(int64(index + 1)))
		builder.WriteString(") [")
		builder.WriteString(string(step.Status))
		builder.WriteString("] ")
		builder.WriteString(runSummaryOfStep(step))
		trust = domain.MinTrust(trust, domain.TrustTool)
	}
	text := builder.String()
	if utf8.RuneCountInString(text) > retroTextLimit {
		text = string([]rune(text)[:retroTextLimit]) + "…"
	}

	id := "retro_" + randomHexOrFallback()
	return domain.Atom{
		ID:          id,
		RootID:      id,
		Version:     1,
		NamespaceID: run.NamespaceID,
		OwnerAgent:  run.OwnerAgent,
		Visibility:  domain.VisibilityNamespace,
		Kind:        domain.KindNote,
		Text:        text,
		Claim: domain.Claim{
			Subject:    domain.EntityRef{Name: "run"},
			Predicate:  "retro",
			Object:     domain.ClaimObject{Literal: run.Goal, LiteralType: domain.LiteralText},
			Qualifiers: map[string]string{"run_id": run.ID, "closed_by": string(closedBy), "memory_type": "episodic"},
			Polarity:   domain.PolarityPositive,
		},
		Evidence:   domain.Evidence{Span: run.ID},
		Trust:      trust,
		Confidence: 0.6,
		Importance: 0.6,
		Status:     domain.StatusActive,
		RecordedAt: endedAt,
	}, true
}

// runSummaryOfStep keeps one retro line short.
func runSummaryOfStep(step domain.RunStep) string {
	summary := strings.TrimSpace(step.Summary)
	if summary == "" {
		summary = "(no summary)"
	}
	if utf8.RuneCountInString(summary) > 160 {
		summary = string([]rune(summary)[:160]) + "…"
	}
	return summary
}

// itoa avoids pulling strconv in for one call in a hot path.
func itoa(value int64) string {
	if value == 0 {
		return "0"
	}
	var digits [20]byte
	position := len(digits)
	for value > 0 {
		position--
		digits[position] = byte('0' + value%10)
		value /= 10
	}
	return string(digits[position:])
}

// randomHexOrFallback returns 16 random hex bytes, or a timestamp fallback.
func randomHexOrFallback() string {
	value, err := randomHex(16)
	if err != nil {
		return itoa(time.Now().UnixNano())
	}
	return value
}
