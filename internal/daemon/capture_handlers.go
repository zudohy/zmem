package daemon

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"zmem/internal/domain"
	"zmem/internal/store"
)

// runView is the JSON shape of one run.
type runView struct {
	ID            string     `json:"id"`
	SessionID     string     `json:"session_id"`
	NamespaceID   string     `json:"namespace_id"`
	OwnerAgent    string     `json:"owner_agent"`
	Goal          string     `json:"goal"`
	Status        string     `json:"status"`
	ClosedBy      string     `json:"closed_by,omitempty"`
	TranscriptRef string     `json:"transcript_ref,omitempty"`
	VCSRef        string     `json:"vcs_ref,omitempty"`
	StartedAt     time.Time  `json:"started_at"`
	EndedAt       *time.Time `json:"ended_at,omitempty"`
	SummaryAtom   string     `json:"summary_atom,omitempty"`
}

// runStepView is the JSON shape of one step inside a run.
type runStepView struct {
	Seq             int64     `json:"seq"`
	StartedAt       time.Time `json:"started_at"`
	CallID          string    `json:"call_id,omitempty"`
	BatchID         string    `json:"batch_id,omitempty"`
	Kind            string    `json:"kind"`
	Tool            string    `json:"tool,omitempty"`
	Status          string    `json:"status"`
	EventID         string    `json:"event_id,omitempty"`
	ArtifactID      string    `json:"artifact_id,omitempty"`
	ArtifactExpired bool      `json:"artifact_expired,omitempty"`
	Attempt         int       `json:"attempt"`
	PrevStepSeq     *int64    `json:"prev_step_seq,omitempty"`
	Summary         string    `json:"summary"`
}

// artifactView is the JSON shape of one artifact row. The file itself is never
// served over HTTP; this is metadata only.
type artifactView struct {
	ID        string    `json:"id"`
	RunID     string    `json:"run_id,omitempty"`
	Kind      string    `json:"kind"`
	Path      string    `json:"path"`
	SHA256    string    `json:"sha256"`
	Bytes     int64     `json:"bytes"`
	ExpiresAt time.Time `json:"expires_at"`
	CreatedAt time.Time `json:"created_at"`
}

func runViewOf(run domain.Run) runView {
	return runView{
		ID:            run.ID,
		SessionID:     run.SessionID,
		NamespaceID:   run.NamespaceID,
		OwnerAgent:    run.OwnerAgent,
		Goal:          run.Goal,
		Status:        string(run.Status),
		ClosedBy:      string(run.ClosedBy),
		TranscriptRef: run.TranscriptRef,
		VCSRef:        run.VCSRef,
		StartedAt:     run.StartedAt,
		EndedAt:       run.EndedAt,
		SummaryAtom:   run.SummaryAtom,
	}
}

func runStepViewOf(step domain.RunStep) runStepView {
	return runStepView{
		Seq:             step.Seq,
		StartedAt:       step.StartedAt,
		CallID:          step.CallID,
		BatchID:         step.BatchID,
		Kind:            string(step.Kind),
		Tool:            step.Tool,
		Status:          string(step.Status),
		EventID:         step.EventID,
		ArtifactID:      step.ArtifactID,
		ArtifactExpired: step.ArtifactExpired,
		Attempt:         step.Attempt,
		PrevStepSeq:     step.PrevStepSeq,
		Summary:         step.Summary,
	}
}

func artifactViewOf(artifact domain.Artifact) artifactView {
	return artifactView{
		ID:        artifact.ID,
		RunID:     artifact.RunID,
		Kind:      string(artifact.Kind),
		Path:      artifact.Path,
		SHA256:    artifact.SHA256,
		Bytes:     artifact.Bytes,
		ExpiresAt: artifact.ExpiresAt,
		CreatedAt: artifact.CreatedAt,
	}
}

// handleRunList returns runs in the caller's namespace, newest first.
func (s *Server) handleRunList(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	limit, err := queryInt(r, "limit")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_parameter", err.Error())
		return
	}
	filter := store.RunFilter{
		SessionID: strings.TrimSpace(r.URL.Query().Get("session_id")),
		Status:    domain.RunStatus(strings.TrimSpace(r.URL.Query().Get("status"))),
		Limit:     int(limit),
	}
	runs, err := s.store.ListRuns(r.Context(), filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}

	views := make([]runView, 0, len(runs))
	for _, run := range runs {
		if run.NamespaceID != agent.NamespaceID {
			continue
		}
		views = append(views, runViewOf(run))
	}
	writeJSON(w, http.StatusOK, struct {
		Runs []runView `json:"runs"`
	}{Runs: views})
}

// handleRunGet returns one run plus its steps in execution order.
func (s *Server) handleRunGet(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	id := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/v1/runs/"))
	if id == "" || strings.Contains(id, "/") {
		writeError(w, http.StatusNotFound, "not_found", "run not found")
		return
	}

	run, err := s.store.GetRun(r.Context(), id)
	if errors.Is(err, store.ErrRunNotFound) || (err == nil && run.NamespaceID != agent.NamespaceID) {
		writeError(w, http.StatusNotFound, "not_found", "run not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}

	steps, err := s.store.ListRunSteps(r.Context(), run.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	stepViews := make([]runStepView, 0, len(steps))
	for _, step := range steps {
		stepViews = append(stepViews, runStepViewOf(step))
	}

	writeJSON(w, http.StatusOK, struct {
		Run   runView       `json:"run"`
		Steps []runStepView `json:"steps"`
	}{Run: runViewOf(run), Steps: stepViews})
}

// handleArtifactGet returns artifact metadata. The file body is never served.
func (s *Server) handleArtifactGet(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	id := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/v1/artifacts/"))
	if id == "" || strings.Contains(id, "/") {
		writeError(w, http.StatusNotFound, "not_found", "artifact not found")
		return
	}
	artifact, err := s.store.GetArtifact(r.Context(), id)
	if errors.Is(err, store.ErrArtifactNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "artifact not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	if artifact.RunID != "" {
		run, runErr := s.store.GetRun(r.Context(), artifact.RunID)
		if runErr == nil && run.NamespaceID != agent.NamespaceID {
			writeError(w, http.StatusNotFound, "not_found", "artifact not found")
			return
		}
	}
	writeJSON(w, http.StatusOK, struct {
		Artifact artifactView `json:"artifact"`
	}{Artifact: artifactViewOf(artifact)})
}
