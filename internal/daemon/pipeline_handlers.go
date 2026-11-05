package daemon

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"memory-core/internal/domain"
	"memory-core/internal/lifecycle"
	"memory-core/internal/pipeline"
	"memory-core/internal/store"
)

// atomSummaryView is the compact atom projection returned by the CLI-oriented
// pipeline endpoints. It intentionally carries no source text beyond the atom's
// own text and never exposes token material.
type atomSummaryView struct {
	ID     string `json:"id"`
	Text   string `json:"text"`
	Status string `json:"status"`
	Kind   string `json:"kind"`
}

// atomCreateRequest is the POST /v1/atoms body. The actor, namespace, and agent
// identity always come from the authenticated token.
type atomCreateRequest struct {
	Content        string            `json:"content"`
	Type           string            `json:"type"`
	IdempotencyKey string            `json:"idempotency_key"`
	Metadata       map[string]string `json:"metadata"`
	Actor          string            `json:"actor"`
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
// missing flag is always a dry run.
type reextractRequest struct {
	SourceEventID string `json:"source_event_id"`
	Apply         bool   `json:"apply"`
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
}

// pruneResponse reports the atoms soft-expired by one prune call.
type pruneResponse struct {
	Expired int      `json:"expired"`
	Atoms   []string `json:"atoms"`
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

	admission := &pipeline.Admission{Store: s.store}
	atomizer := pipeline.NewAtomizer()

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

		policies, err := pipeline.LoadPredicatePolicies(ctx, s.store)
		if err != nil {
			return err
		}
		normalizer := &pipeline.Normalizer{Policies: policies}
		validator := &pipeline.Validator{}
		report := validator.Validate(event, normalizer.NormalizeAll(atomizer.AtomizeSource(event)))
		rejected = len(report.Rejected)

		committer := pipeline.NewCommitter(s.store)
		atoms := make([]domain.Atom, 0, len(report.Accepted))
		for _, candidate := range report.Accepted {
			atom, buildErr := committer.BuildAtom(event, candidate)
			if buildErr != nil {
				return buildErr
			}
			atoms = append(atoms, atom)
		}
		results, err = s.store.CommitAtomBatch(ctx, atoms, nil, agent.ID)
		return err
	})
	if err != nil {
		writeAdmissionError(w, err)
		return
	}

	summaries := make([]atomSummaryView, 0, len(results))
	for _, result := range results {
		summaries = append(summaries, atomSummaryView{
			ID:     result.Atom.ID,
			Text:   result.Atom.Text,
			Status: string(result.Atom.Status),
			Kind:   string(result.Atom.Kind),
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

// handleReextract diffs or applies one source event's extraction. Apply runs
// inside one writer submission; a dry run is read-only.
func (s *Server) handleReextract(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	var req reextractRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if rejectSpoof(w, r, agent.ID, req.Actor) {
		return
	}
	sourceID := strings.TrimSpace(req.SourceEventID)
	if sourceID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "source_event_id is required")
		return
	}

	// A source event belongs to exactly one namespace. Agents may only
	// re-extract events inside their authenticated namespace.
	source, err := s.store.GetSourceEvent(r.Context(), sourceID)
	if err != nil {
		writeReextractSourceError(w, err)
		return
	}
	if source.NamespaceID != agent.NamespaceID {
		writeError(w, http.StatusNotFound, "not_found", "source event not found")
		return
	}

	response := reextractResponse{
		SourceEventID: sourceID,
		Apply:         req.Apply,
		Added:         make([]string, 0),
		Removed:       make([]string, 0),
		Unchanged:     make([]string, 0),
		Pending:       make([]pendingCandidateView, 0),
	}

	if req.Apply {
		var result lifecycle.ReextractResult
		err = s.submitWrite(r.Context(), agent.ID, func(ctx context.Context) error {
			lc, newErr := lifecycle.New(s.store)
			if newErr != nil {
				return newErr
			}
			var applyErr error
			result, applyErr = lc.Apply(ctx, sourceID, agent.ID)
			return applyErr
		})
		if err != nil {
			if writeWriterError(w, err) {
				return
			}
			writeError(w, http.StatusInternalServerError, "reextract_failed", "re-extraction could not be completed")
			return
		}
		response.Added = append(response.Added, result.AddedAtomIDs...)
		response.Removed = append(response.Removed, result.RemovedAtomIDs...)
		response.Unchanged = append(response.Unchanged, result.UnchangedAtomIDs...)
		writeJSON(w, http.StatusOK, response)
		return
	}

	lc, err := lifecycle.New(s.store)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "reextract_failed", "re-extraction could not be completed")
		return
	}
	diff, err := lc.Diff(r.Context(), sourceID)
	if err != nil {
		writeReextractSourceError(w, err)
		return
	}
	for _, atom := range diff.Removed {
		response.Removed = append(response.Removed, atom.ID)
	}
	for _, atom := range diff.Unchanged {
		response.Unchanged = append(response.Unchanged, atom.ID)
	}
	for _, candidate := range diff.Added {
		response.Pending = append(response.Pending, pendingCandidateView{
			Text: candidate.Text,
			Kind: string(candidate.Kind),
		})
	}
	writeJSON(w, http.StatusOK, response)
}

// handlePrune soft-expires active atoms whose ExpiresAt is due. It never deletes
// atoms, source events, memory events, or evidence rows.
func (s *Server) handlePrune(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	expired := make([]string, 0)
	err := s.submitWrite(r.Context(), agent.ID, func(ctx context.Context) error {
		atoms, listErr := s.store.ListAtoms(ctx, store.AtomFilter{NamespaceID: agent.NamespaceID})
		if listErr != nil {
			return listErr
		}
		now := s.currentTime()
		for _, atom := range atoms {
			if atom.ExpiresAt == nil || atom.ExpiresAt.After(now) {
				continue
			}
			if statusErr := s.store.UpdateAtomStatus(ctx, atom.ID, domain.StatusExpired, agent.ID); statusErr != nil {
				if errors.Is(statusErr, store.ErrAtomStatusUnchanged) {
					continue
				}
				return statusErr
			}
			expired = append(expired, atom.ID)
		}
		return nil
	})
	if err != nil {
		if writeWriterError(w, err) {
			return
		}
		writeAtomMutationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, pruneResponse{Expired: len(expired), Atoms: expired})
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
