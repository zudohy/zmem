package daemon

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"zmem/internal/domain"
	"zmem/internal/llm"
	"zmem/internal/pipeline"
	"zmem/internal/store"
)

// atomSummaryView is the compact atom projection returned by the CLI-oriented
// pipeline endpoints. It intentionally carries no source text beyond the atom's
// own text and never exposes token material.
type atomSummaryView struct {
	ID         string `json:"id"`
	Text       string `json:"text"`
	Status     string `json:"status"`
	Kind       string `json:"kind"`
	Visibility string `json:"visibility"`
}

// atomCreateRequest is the POST /v1/atoms body. The actor, namespace, and agent
// identity always come from the authenticated token.
type atomCreateRequest struct {
	Content        string            `json:"content"`
	Type           string            `json:"type"`
	Visibility     string            `json:"visibility"`
	IdempotencyKey string            `json:"idempotency_key"`
	Metadata       map[string]string `json:"metadata"`
	Actor          string            `json:"actor"`
	UseLLM         bool              `json:"use_llm"`
}

// atomCreateResponse mirrors the CLI add document: the immutable source event,
// whether it was newly created, the committed atom summaries, and the number of
// validator rejections retained as events.
type atomCreateResponse struct {
	SourceEventID string            `json:"source_event_id"`
	Event         eventView         `json:"event"`
	Created       bool              `json:"created"`
	Atoms         []atomSummaryView `json:"atoms"`
	Rejected      int               `json:"rejected"`
}

// reextractRequest is the POST /v1/reextract body. Apply defaults to false so a
// missing flag is always a dry run. Failed replays every dead-lettered
// extraction job instead of diffing one event.
type reextractRequest struct {
	SourceEventID string `json:"source_event_id"`
	Apply         bool   `json:"apply"`
	Failed        bool   `json:"failed"`
	Actor         string `json:"actor"`
}

// pendingCandidateView previews a candidate a dry run would add. It has no ID
// because ids are assigned only when the candidate is committed.
type pendingCandidateView struct {
	Text string `json:"text"`
	Kind string `json:"kind"`
}

// reextractResponse reports the diff. Added/Removed/Unchanged are atom ids;
// Pending previews dry-run additions that do not exist yet.
type reextractResponse struct {
	SourceEventID string                 `json:"source_event_id"`
	Apply         bool                   `json:"apply"`
	Added         []string               `json:"added"`
	Removed       []string               `json:"removed"`
	Unchanged     []string               `json:"unchanged"`
	Pending       []pendingCandidateView `json:"pending"`
	FailedReset   int                    `json:"failed_reset,omitempty"`
}

// pruneRequest is the optional POST /v1/prune body. Missing or zero values
// disable that rule; terminal job cleanup still defaults to its documented age.
type pruneRequest struct {
	Days       int  `json:"days"`
	MaxAtoms   int  `json:"max_atoms"`
	PurgeAfter int  `json:"purge_after"`
	Stale      bool `json:"stale"`
}

// pruneResponse reports one retention pass. DBBytesBefore/After cover the
// database and WAL files; source_events and memory_events are never pruned.
type pruneResponse struct {
	Expired           int               `json:"expired"`
	Atoms             []string          `json:"atoms"`
	Purged            int               `json:"purged"`
	PurgedAtoms       []string          `json:"purged_atoms"`
	JobsDeleted       int64             `json:"jobs_deleted"`
	EmbeddingsDeleted int64             `json:"embeddings_deleted"`
	DBBytesBefore     int64             `json:"db_bytes_before"`
	DBBytesAfter      int64             `json:"db_bytes_after"`
	Vacuumed          bool              `json:"vacuumed"`
	VacuumError       string            `json:"vacuum_error,omitempty"`
	Capture           *capturePruneView `json:"capture,omitempty"`
}

// capturePruneView reports what the process-data prune removed.
type capturePruneView struct {
	Messages  int64 `json:"messages"`
	Tools     int64 `json:"tools"`
	Steps     int64 `json:"steps"`
	Runs      int64 `json:"runs"`
	Artifacts int64 `json:"artifacts"`
	Bodies    int64 `json:"bodies"`
}

// handleAtomCreate runs the full admission, extraction, normalization,
// validation, and commit pipeline for the authenticated agent inside exactly
// one writer submission.
func (s *Server) handleAtomCreate(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	var req atomCreateRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if rejectSpoof(w, r, agent.ID, req.Actor) {
		return
	}

	visibility := domain.VisibilityNamespace
	if raw := strings.TrimSpace(req.Visibility); raw != "" {
		visibility = domain.Visibility(raw)
		if !visibility.Valid() {
			writeError(w, http.StatusBadRequest, "invalid_request",
				"visibility must be one of private, namespace, global")
			return
		}
	}

	if req.UseLLM && s.llm == nil {
		writeError(w, http.StatusBadRequest, "llm_not_configured", "LLM extraction is not configured")
		return
	}
	admission := &pipeline.Admission{Store: s.store}
	useLLM := s.llm != nil && (req.UseLLM || s.llm.Always()) && (s.llm.Always() || req.UseLLM)

	var (
		event    domain.SourceEvent
		created  bool
		results  []store.AtomCommitResult
		rejected int
	)
	err := s.submitWrite(r.Context(), agent.ID, func(ctx context.Context) error {
		var err error
		event, created, err = admission.Ingest(ctx, pipeline.SourceEventInput{
			NamespaceID:    agent.NamespaceID,
			AgentID:        agent.ID,
			Type:           domain.SourceType(strings.TrimSpace(req.Type)),
			Content:        req.Content,
			IdempotencyKey: req.IdempotencyKey,
			Metadata:       req.Metadata,
		})
		if err != nil {
			return err
		}
		if !useLLM {
			return nil
		}
		extraction, extractErr := s.llm.Extract(ctx, event.Content)
		if extractErr != nil {
			return extractErr
		}
		results, rejected, err = s.commitLLM(ctx, event, agent, visibility, extraction)
		return err
	})
	if err != nil {
		writeAdmissionError(w, err)
		return
	}

	summaries := make([]atomSummaryView, 0, len(results))
	for _, result := range results {
		summaries = append(summaries, atomSummaryView{
			ID:         result.Atom.ID,
			Text:       result.Atom.Text,
			Status:     string(result.Atom.Status),
			Kind:       string(result.Atom.Kind),
			Visibility: string(result.Atom.Visibility),
		})
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, atomCreateResponse{
		SourceEventID: event.ID,
		Event:         eventViewOf(event),
		Created:       created,
		Atoms:         summaries,
		Rejected:      rejected,
	})
}

// confirmRequest is the POST /v1/confirm body (V5.1 S4 user verification
// entry).
type confirmRequest struct {
	AtomID string `json:"atom_id"`
	Actor  string `json:"actor"`
}

// handleConfirm records a user verification for one atom: verified_at is
// refreshed through the same sanctioned write the probe channel uses. A
// missing atom reports 404; the actor is always the authenticated agent.
func (s *Server) handleConfirm(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	var req confirmRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if rejectSpoof(w, r, agent.ID, req.Actor) {
		return
	}
	atomID := strings.TrimSpace(req.AtomID)
	if atomID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "atom_id is required")
		return
	}
	verifiedAt := s.now().UTC()
	if err := s.store.RecordVerification(r.Context(), atomID, agent.ID, verifiedAt); err != nil {
		if errors.Is(err, store.ErrAtomNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "atom not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	atom, err := s.store.GetAtom(r.Context(), atomID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	writeJSON(w, http.StatusOK, struct {
		AtomID       string `json:"atom_id"`
		VerifiedAt   string `json:"verified_at"`
		Corroborated string `json:"corroborated_by,omitempty"`
	}{
		AtomID:       atomID,
		VerifiedAt:   verifiedAt.Format(time.RFC3339Nano),
		Corroborated: atom.Claim.Qualifiers["corroborated_by"],
	})
}

// reextractKey normalizes atom text for diff comparison: exact duplicates
// after whitespace collapse and case folding count as the same memory.
func reextractKey(text string) string {
	return strings.ToLower(strings.Join(strings.Fields(text), " "))
}

// handleReextract re-runs extraction for one source event (diff by default,
// apply on request) or replays every failed extraction job when req.Failed is
// set. It is the correction and dead-letter channel for the capture layer.
func (s *Server) handleReextract(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	var req reextractRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if rejectSpoof(w, r, agent.ID, req.Actor) {
		return
	}

	if req.Failed {
		jobs, err := s.store.ListJobs(r.Context(), store.JobFilter{
			Kind:   domain.JobExtract,
			Status: domain.JobFailed,
			Limit:  1000,
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
			return
		}
		reset := 0
		for _, job := range jobs {
			if err := s.store.ResetJob(r.Context(), job.ID, s.now()); err == nil {
				reset++
			}
		}
		writeJSON(w, http.StatusOK, reextractResponse{Apply: true, FailedReset: reset})
		return
	}

	eventID := strings.TrimSpace(req.SourceEventID)
	if eventID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "source_event_id is required")
		return
	}
	if s.llm == nil {
		writeError(w, http.StatusNotImplemented, "not_implemented", "reextract requires a configured LLM extractor")
		return
	}
	event, err := s.store.GetSourceEvent(r.Context(), eventID)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "source event not found")
		return
	}
	if ok, reason := extractionQualityGate(event.Content); !ok {
		writeError(w, http.StatusBadRequest, "quality_gate", "source event rejected by quality gate: "+reason)
		return
	}

	extraction, err := s.llm.Decide(r.Context(), event.Content, s.now().Format("2006-01-02"), s.extractionCandidates(r.Context(), event))
	if err != nil {
		writeError(w, http.StatusBadGateway, "extract_failed", "extraction failed")
		return
	}

	existing, err := s.store.ListAtomsBySourceEvent(r.Context(), event.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	byText := make(map[string]domain.Atom, len(existing))
	for _, atom := range existing {
		byText[reextractKey(atom.Text)] = atom
	}

	response := reextractResponse{SourceEventID: event.ID, Apply: req.Apply}
	planned := make([]llm.Atom, 0, len(extraction.Atoms))
	for _, candidate := range extraction.Atoms {
		op := strings.ToLower(strings.TrimSpace(candidate.Operation))
		if op == "update" || op == "delete" {
			response.Removed = append(response.Removed, candidate.RefID)
			continue
		}
		if old, ok := byText[reextractKey(candidate.Text)]; ok {
			response.Unchanged = append(response.Unchanged, old.ID)
			continue
		}
		planned = append(planned, candidate)
		response.Pending = append(response.Pending, pendingCandidateView{Text: candidate.Text, Kind: candidate.Kind})
	}

	if req.Apply {
		commit := extraction
		commit.Atoms = planned
		var committed []store.AtomCommitResult
		commitErr := s.submitWrite(r.Context(), agent.ID, func(ctx context.Context) error {
			var err error
			committed, _, err = s.commitLLM(ctx, event, agent, domain.VisibilityNamespace, commit)
			return err
		})
		if commitErr != nil {
			writeWriterError(w, commitErr)
			return
		}
		response.Added = make([]string, 0, len(committed))
		for _, result := range committed {
			response.Added = append(response.Added, result.Atom.ID)
		}
	}
	writeJSON(w, http.StatusOK, response)
}

// agent's namespace. An empty body keeps the historical due-TTL behavior. It
// never deletes atoms, source events, or memory events.
func (s *Server) handlePrune(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	var req pruneRequest
	if !decodeOptionalJSON(w, r, &req) {
		return
	}
	if req.Days < 0 || req.MaxAtoms < 0 || req.PurgeAfter < 0 {
		writeError(w, http.StatusBadRequest, "invalid_request",
			"days, max_atoms, and purge_after must not be negative")
		return
	}

	var report store.PruneReport
	err := s.submitWrite(r.Context(), agent.ID, func(ctx context.Context) error {
		var pruneErr error
		report, pruneErr = s.store.Prune(ctx, store.PruneOptions{
			NamespaceID:    agent.NamespaceID,
			Days:           req.Days,
			MaxAtoms:       req.MaxAtoms,
			PurgeAfterDays: req.PurgeAfter,
			StaleState:     req.Stale,
			StaleRetention: s.stateSettings.retention,
			Actor:          agent.ID,
			Now:            s.currentTime(),
		})
		return pruneErr
	})
	if err != nil {
		if writeWriterError(w, err) {
			return
		}
		writeAtomMutationError(w, err)
		return
	}
	captureReport, captureErr := s.store.PruneCapture(r.Context(), store.CapturePrunePolicy{Now: s.currentTime()})
	expiredArtifacts := 0
	if captureErr == nil {
		ids, artifactErr := s.store.ExpireArtifacts(r.Context(), s.currentTime())
		if artifactErr == nil {
			expiredArtifacts = len(ids)
		}
	}
	response := pruneResponse{
		Expired:           report.Expired,
		Atoms:             report.ExpiredAtomIDs,
		Purged:            report.Purged,
		PurgedAtoms:       report.PurgedAtomIDs,
		JobsDeleted:       report.JobsDeleted,
		EmbeddingsDeleted: report.EmbeddingsDeleted,
		DBBytesBefore:     report.DBBytesBefore,
		DBBytesAfter:      report.DBBytesAfter,
		Vacuumed:          report.Vacuumed,
		VacuumError:       report.VacuumError,
		Capture: &capturePruneView{
			Messages:  captureReport.Messages,
			Tools:     captureReport.Tools,
			Steps:     captureReport.Steps,
			Runs:      captureReport.Runs,
			Artifacts: int64(expiredArtifacts),
			Bodies:    captureReport.Bodies,
		},
	}
	if response.Atoms == nil {
		response.Atoms = []string{}
	}
	if response.PurgedAtoms == nil {
		response.PurgedAtoms = []string{}
	}
	writeJSON(w, http.StatusOK, response)
}

// writeReextractSourceError maps a missing source event to 404 and everything
// else to the standard internal error.
func writeReextractSourceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrSourceEventNotFound):
		writeError(w, http.StatusNotFound, "not_found", "source event not found")
	default:
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
	}
}
