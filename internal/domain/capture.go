package domain

import (
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

// Capture-layer validation errors.
var (
	// ErrInvalidRunStatus reports a run status outside the enum.
	ErrInvalidRunStatus = errors.New("invalid run status")
	// ErrInvalidClosedBy reports an unknown closed_by reason.
	ErrInvalidClosedBy = errors.New("invalid closed_by reason")
	// ErrInvalidStepKind reports an unknown run step kind.
	ErrInvalidStepKind = errors.New("invalid step kind")
	// ErrInvalidStepStatus reports an unknown run step status.
	ErrInvalidStepStatus = errors.New("invalid step status")
	// ErrInvalidArtifactKind reports an unknown artifact kind.
	ErrInvalidArtifactKind = errors.New("invalid artifact kind")
)

// MaxStepSummaryLength bounds one run step summary. The summary is the only
// part of a step that retrieval reads, so it must stay one or two sentences.
const MaxStepSummaryLength = 1000

// RunStatus is the lifecycle state of a run: one trajectory per prompt.
type RunStatus string

const (
	// RunOpen accepts steps.
	RunOpen RunStatus = "open"
	// RunDone finished with a complete trajectory.
	RunDone RunStatus = "done"
	// RunFailed ended with an unrecovered error.
	RunFailed RunStatus = "failed"
	// RunAbandoned was closed without a verdict.
	RunAbandoned RunStatus = "abandoned"
)

// Valid reports whether s is a supported run status.
func (s RunStatus) Valid() bool {
	switch s {
	case RunOpen, RunDone, RunFailed, RunAbandoned:
		return true
	default:
		return false
	}
}

// String returns the wire representation of s.
func (s RunStatus) String() string { return string(s) }

// ClosedBy records why a run stopped accepting steps. The value is explicit so
// callers never have to guess whether a trajectory is complete.
type ClosedBy string

const (
	// ClosedByStop is an explicit end-of-turn signal from the host.
	ClosedByStop ClosedBy = "stop"
	// ClosedByCompaction is a session compaction boundary.
	ClosedByCompaction ClosedBy = "compaction"
	// ClosedByNextPrompt means a newer prompt arrived while this run was open.
	ClosedByNextPrompt ClosedBy = "next_prompt"
	// ClosedByTimeout means the session went idle past the configured window.
	ClosedByTimeout ClosedBy = "timeout"
	// ClosedByFailure means the write path failed.
	ClosedByFailure ClosedBy = "failure"
)

// Valid reports whether c is a supported closure reason.
func (c ClosedBy) Valid() bool {
	switch c {
	case ClosedByStop, ClosedByCompaction, ClosedByNextPrompt, ClosedByTimeout, ClosedByFailure:
		return true
	default:
		return false
	}
}

// GeneratesRetro reports whether a run closed this way has a complete enough
// trajectory to summarise. Timeouts and prompt rollovers are truncated by
// definition, so they never produce an experience record.
func (c ClosedBy) GeneratesRetro() bool {
	return c == ClosedByStop || c == ClosedByCompaction
}

// String returns the wire representation of c.
func (c ClosedBy) String() string { return string(c) }

// StepKind classifies one step inside a run.
type StepKind string

const (
	// StepKindTool is a tool invocation and its result.
	StepKindTool StepKind = "tool"
	// StepKindDecision is a decision the agent recorded.
	StepKindDecision StepKind = "decision"
	// StepKindError is a failure that is not yet paired with a fix.
	StepKindError StepKind = "error"
	// StepKindFix is the step that resolved a previous error.
	StepKindFix StepKind = "fix"
	// StepKindPermission is an allow or deny decision.
	StepKindPermission StepKind = "permission"
	// StepKindCommand is a user-typed command.
	StepKindCommand StepKind = "command"
)

// Valid reports whether k is a supported step kind.
func (k StepKind) Valid() bool {
	switch k {
	case StepKindTool, StepKindDecision, StepKindError, StepKindFix, StepKindPermission, StepKindCommand:
		return true
	default:
		return false
	}
}

// String returns the wire representation of k.
func (k StepKind) String() string { return string(k) }

// StepStatus is the outcome of one step.
type StepStatus string

const (
	// StepStatusOK succeeded.
	StepStatusOK StepStatus = "ok"
	// StepStatusError failed.
	StepStatusError StepStatus = "error"
	// StepStatusDenied was refused before execution.
	StepStatusDenied StepStatus = "denied"
	// StepStatusUnknown means the host gave neither an exit code nor an error
	// marker, so success cannot honestly be claimed.
	StepStatusUnknown StepStatus = "unknown"
)

// Valid reports whether s is a supported step status.
func (s StepStatus) Valid() bool {
	switch s {
	case StepStatusOK, StepStatusError, StepStatusDenied, StepStatusUnknown:
		return true
	default:
		return false
	}
}

// String returns the wire representation of s.
func (s StepStatus) String() string { return string(s) }

// ArtifactKind classifies a full-text file kept outside SQLite.
type ArtifactKind string

const (
	// ArtifactStdout is captured standard output.
	ArtifactStdout ArtifactKind = "stdout"
	// ArtifactStderr is captured standard error.
	ArtifactStderr ArtifactKind = "stderr"
	// ArtifactDiff is a patch or diff.
	ArtifactDiff ArtifactKind = "diff"
	// ArtifactFile is a copied file.
	ArtifactFile ArtifactKind = "file"
)

// Valid reports whether k is a supported artifact kind.
func (k ArtifactKind) Valid() bool {
	switch k {
	case ArtifactStdout, ArtifactStderr, ArtifactDiff, ArtifactFile:
		return true
	default:
		return false
	}
}

// String returns the wire representation of k.
func (k ArtifactKind) String() string { return string(k) }

// Rank orders trust levels from least to most trustworthy. Derived content is
// ranked below user content because a summary can launder tool output into
// something that looks authoritative.
func (t Trust) Rank() int {
	switch t {
	case TrustExternal:
		return 0
	case TrustTool:
		return 1
	case TrustDerived:
		return 2
	case TrustUser:
		return 3
	default:
		return 0
	}
}

// MinTrust returns the weaker of two trust levels, so taint propagates: content
// summarised from tool output stays tool-trusted.
func MinTrust(a, b Trust) Trust {
	if a.Rank() <= b.Rank() {
		return a
	}
	return b
}

// Run is one trajectory: the steps a single prompt produced.
type Run struct {
	ID            string
	SessionID     string
	NamespaceID   string
	OwnerAgent    string
	Goal          string
	Status        RunStatus
	ClosedBy      ClosedBy
	TranscriptRef string
	VCSRef        string
	StartedAt     time.Time
	EndedAt       *time.Time
	SummaryAtom   string
}

// Validate checks a run before it is persisted.
func (r Run) Validate() error {
	if strings.TrimSpace(r.ID) == "" {
		return invalid("run.id", ErrMissingID)
	}
	if strings.TrimSpace(r.SessionID) == "" {
		return invalid("run.session_id", ErrMissingField)
	}
	if strings.TrimSpace(r.NamespaceID) == "" {
		return invalid("run.namespace_id", ErrMissingNamespace)
	}
	if strings.TrimSpace(r.OwnerAgent) == "" {
		return invalid("run.owner_agent", ErrMissingField)
	}
	if !r.Status.Valid() {
		return invalid("run.status", ErrInvalidRunStatus)
	}
	if r.ClosedBy != "" && !r.ClosedBy.Valid() {
		return invalid("run.closed_by", ErrInvalidClosedBy)
	}
	if r.StartedAt.IsZero() {
		return invalid("run.started_at", ErrMissingRecordedAt)
	}
	if r.EndedAt != nil && r.EndedAt.Before(r.StartedAt) {
		return invalid("run.ended_at", ErrInvalidValidity)
	}
	return nil
}

// RunStep is one step inside a run. Ordering is (StartedAt, CallID); Seq is only
// a stable display index because parallel tool calls arrive out of order.
type RunStep struct {
	RunID           string
	Seq             int64
	StartedAt       time.Time
	CallID          string
	BatchID         string
	Kind            StepKind
	Tool            string
	Status          StepStatus
	EventID         string
	ArtifactID      string
	ArtifactExpired bool
	Attempt         int
	ExitCode        *int
	Cwd             string
	PrevStepSeq     *int64
	Summary         string
}

// Validate checks a step before it is persisted.
func (st RunStep) Validate() error {
	if strings.TrimSpace(st.RunID) == "" {
		return invalid("run_step.run_id", ErrMissingID)
	}
	if !st.Kind.Valid() {
		return invalid("run_step.kind", ErrInvalidStepKind)
	}
	if !st.Status.Valid() {
		return invalid("run_step.status", ErrInvalidStepStatus)
	}
	if st.StartedAt.IsZero() {
		return invalid("run_step.started_at", ErrMissingRecordedAt)
	}
	if st.Attempt < 1 {
		return invalid("run_step.attempt", ErrInvalidAttempts)
	}
	summary := strings.TrimSpace(st.Summary)
	if summary == "" {
		return invalid("run_step.summary", ErrTextTooShort)
	}
	if utf8.RuneCountInString(summary) > MaxStepSummaryLength {
		return invalid("run_step.summary", ErrTextTooLong)
	}
	return nil
}

// Artifact is the metadata row for a full-text file kept outside SQLite. The
// file itself is deleted by the caller when ExpireArtifacts returns its id.
type Artifact struct {
	ID        string
	RunID     string
	Kind      ArtifactKind
	Path      string
	SHA256    string
	Bytes     int64
	ExpiresAt time.Time
	CreatedAt time.Time
}

// Validate checks an artifact row before it is persisted.
func (a Artifact) Validate() error {
	if strings.TrimSpace(a.ID) == "" {
		return invalid("artifact.id", ErrMissingID)
	}
	if !a.Kind.Valid() {
		return invalid("artifact.kind", ErrInvalidArtifactKind)
	}
	if strings.TrimSpace(a.Path) == "" {
		return invalid("artifact.path", ErrMissingField)
	}
	if len(a.SHA256) != 64 {
		return invalid("artifact.sha256", ErrMissingField)
	}
	if a.Bytes < 0 {
		return invalid("artifact.bytes", ErrInvalidScore)
	}
	if a.CreatedAt.IsZero() {
		return invalid("artifact.created_at", ErrMissingRecordedAt)
	}
	if a.ExpiresAt.IsZero() {
		return invalid("artifact.expires_at", ErrMissingRecordedAt)
	}
	if a.ExpiresAt.Before(a.CreatedAt) {
		return invalid("artifact.expires_at", ErrInvalidValidity)
	}
	return nil
}

// CaptureStat is per-hook, per-day ingestion telemetry. It is never read by
// retrieval; it exists so an operator can tell "not captured" from "captured and
// rejected".
type CaptureStat struct {
	NamespaceID string
	Hook        string
	Day         string
	Received    int64
	Accepted    int64
	Rejected    int64
	Dropped     int64
	AvgBytes    int64
}
