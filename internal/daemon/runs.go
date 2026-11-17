package daemon

import (
	"context"
	"database/sql"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"zmem/internal/domain"
	"zmem/internal/store"
)

// runGoalLimit bounds the goal copied from the first message of a run.
const runGoalLimit = 160

// recordCaptureActivity links one stored source event to a run: a message opens
// (or rolls over) a run, a tool event attaches to the open one and becomes a
// step. It is best-effort: the event is already durable, so a failure here must
// not turn a successful capture into an HTTP error.
func (s *Server) recordCaptureActivity(ctx context.Context, agent authenticatedAgent, event domain.SourceEvent) {
	if ctx == nil {
		ctx = context.Background()
	}
	sessionID := strings.TrimSpace(event.SessionID)
	if sessionID == "" {
		sessionID = strings.TrimSpace(event.Metadata["session_id"])
	}
	if sessionID == "" {
		return
	}

	source := s.sessionSource(ctx, sessionID)

	if closedBy, ok := closeSignal(event); ok {
		s.closeRunWithRetro(ctx, agent, event, closedBy)
		return
	}

	open, hasOpen, err := s.store.FindOpenRun(ctx, sessionID, agent.NamespaceID)
	if err != nil {
		return
	}

	if event.Type == domain.SourceMessage {
		if hasOpen {
			// A newer prompt closes the previous run at a normal turn boundary, so
			// the run is done. Abandoned is reserved for idle timeouts.
			_, _ = s.store.CloseRun(ctx, open.ID, domain.RunDone, domain.ClosedByNextPrompt, event.RecordedAt, "")
		}
		created, createErr := s.store.CreateRun(ctx, domain.Run{
			ID:          newRunID(),
			SessionID:   sessionID,
			NamespaceID: agent.NamespaceID,
			OwnerAgent:  agent.ID,
			Goal:        runGoal(event.Content),
			Status:      domain.RunOpen,
			VCSRef:      sampleVCSRef(event.Metadata["project"]),
			StartedAt:   eventTime(event),
		})
		if createErr != nil {
			return
		}
		_ = s.store.AttachSourceEventRun(ctx, event.ID, created.ID)
		_ = s.setSessionSource(ctx, created.ID, source)
		return
	}

	// Non-message events join the open run, or start one so their steps are not
	// orphaned when a session begins mid-conversation.
	run := open
	if !hasOpen {
		run, err = s.store.CreateRun(ctx, domain.Run{
			ID:          newRunID(),
			SessionID:   sessionID,
			NamespaceID: agent.NamespaceID,
			OwnerAgent:  agent.ID,
			Goal:        "(session started mid-conversation)",
			Status:      domain.RunOpen,
			VCSRef:      sampleVCSRef(event.Metadata["project"]),
			StartedAt:   eventTime(event),
		})
		if err != nil {
			return
		}
	}
	_ = s.store.AttachSourceEventRun(ctx, event.ID, run.ID)
	_ = s.setSessionSource(ctx, run.ID, source)
	s.appendCaptureStep(ctx, run, event)
}

// sessionSource infers how a session began: an existing run for the session
// means this one resumed it.
func (s *Server) sessionSource(ctx context.Context, sessionID string) string {
	existing, err := s.store.ListRuns(ctx, store.RunFilter{SessionID: sessionID, Limit: 1})
	if err == nil && len(existing) > 0 {
		return "resume"
	}
	return "startup"
}

// setSessionSource records the inferred source on one run.
func (s *Server) setSessionSource(ctx context.Context, runID, source string) error {
	return s.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE runs SET session_source = ? WHERE id = ?`, source, runID); err != nil {
			return fmt.Errorf("store: set session source on %s: %w", runID, err)
		}
		return nil
	})
}

// appendCaptureStep turns a stored tool or file event into a run step. The step
// carries the summary, status, attempt and duration the plugin measured; the
// full output stays in the artifact, never in the step.
func (s *Server) appendCaptureStep(ctx context.Context, run domain.Run, event domain.SourceEvent) {
	kind := domain.StepKindTool
	if event.Type == domain.SourceFile {
		kind = domain.StepKindCommand
	}
	status, exitCode := deriveStepStatus(event.Metadata)
	attempt := 1
	if parsed, err := strconv.Atoi(strings.TrimSpace(event.Metadata["attempt"])); err == nil && parsed > 1 {
		attempt = parsed
	}

	startedAt := eventTime(event)
	if durationMs, err := strconv.ParseInt(strings.TrimSpace(event.Metadata["duration_ms"]), 10, 64); err == nil && durationMs > 0 {
		startedAt = eventTime(event).Add(-time.Duration(durationMs) * time.Millisecond)
	}

	_, _ = s.store.AppendRunStep(ctx, domain.RunStep{
		RunID:     run.ID,
		StartedAt: startedAt,
		CallID:    event.Metadata["call_id"],
		BatchID:   event.Metadata["batch_id"],
		Kind:      kind,
		Tool:      event.Metadata["tool"],
		Status:    status,
		ExitCode:  exitCode,
		Cwd:       strings.TrimSpace(event.Metadata["cwd"]),
		EventID:   event.ID,
		Attempt:   attempt,
		Summary:   runSummary(event),
	})
}

// eventTime prefers the instant the event happened over the instant it reached
// the daemon, so steps keep their real order even when a batch arrives together.
func eventTime(event domain.SourceEvent) time.Time {
	if event.OccurredAt != nil && !event.OccurredAt.IsZero() {
		return event.OccurredAt.UTC()
	}
	return event.RecordedAt.UTC()
}

// toolEventKey derives the idempotency key for one tool call so a queue retry
// cannot store the same call twice.
func toolEventKey(req eventRequest) string {
	callID := strings.TrimSpace(req.Metadata["call_id"])
	if callID == "" {
		return ""
	}
	session := strings.TrimSpace(req.SessionID)
	if session == "" {
		session = strings.TrimSpace(req.Metadata["session_id"])
	}
	if session == "" {
		return ""
	}
	return session + ":" + callID
}

// deriveStepStatus turns host metadata into a step status without guessing:
// an explicit denied/error wins, then a non-zero exit code, then a zero exit
// code, and anything else is unknown.
func deriveStepStatus(metadata map[string]string) (domain.StepStatus, *int) {
	label := strings.TrimSpace(metadata["status"])
	switch label {
	case "denied":
		return domain.StepStatusDenied, nil
	case "error":
		return domain.StepStatusError, nil
	}
	if strings.TrimSpace(metadata["error"]) != "" {
		return domain.StepStatusError, nil
	}
	if raw := strings.TrimSpace(metadata["exit_code"]); raw != "" {
		if code, err := strconv.Atoi(raw); err == nil {
			if code != 0 {
				return domain.StepStatusError, &code
			}
			return domain.StepStatusOK, &code
		}
	}
	if label == "ok" {
		return domain.StepStatusOK, nil
	}
	return domain.StepStatusUnknown, nil
}

// runSummary builds the one-line step summary retrieval reads.
func runSummary(event domain.SourceEvent) string {
	summary := strings.TrimSpace(event.Content)
	if summary == "" {
		summary = "(empty)"
	}
	const limit = 400
	if utf8.RuneCountInString(summary) > limit {
		runes := []rune(summary)
		summary = string(runes[:limit]) + "…"
	}
	return summary
}

// runGoal truncates the opening message into a run goal.
func runGoal(content string) string {
	goal := strings.Join(strings.Fields(strings.TrimSpace(content)), " ")
	if goal == "" {
		return "(empty prompt)"
	}
	runes := []rune(goal)
	if len(runes) > runGoalLimit {
		return string(runes[:runGoalLimit]) + "…"
	}
	return goal
}

// sampleVCSRef returns "branch@sha" for a repository path, or "" when the path
// is empty or not a git worktree. It never blocks capture for long.
func sampleVCSRef(project string) string {
	root := strings.TrimSpace(project)
	if root == "" {
		return ""
	}
	commit, err := exec.Command("git", "-C", root, "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return ""
	}
	sha := strings.TrimSpace(string(commit))
	if sha == "" {
		return ""
	}
	if branch, branchErr := exec.Command("git", "-C", root, "rev-parse", "--abbrev-ref", "HEAD").Output(); branchErr == nil {
		name := strings.TrimSpace(string(branch))
		if name != "" && name != "HEAD" {
			return name + "@" + sha
		}
	}
	return sha
}

// newRunID returns "run_" plus 128 random bits as lowercase hex.
func newRunID() string {
	value, err := randomHex(16)
	if err != nil {
		return "run_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return "run_" + value
}
