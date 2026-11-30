package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"zmem/internal/config"
	"zmem/internal/domain"
	"zmem/internal/export"
	"zmem/internal/pipeline"
	"zmem/internal/retrieval"
	"zmem/internal/store"
)

const (
	maxJSONBodyBytes     = 1 << 20
	searchCandidateLimit = 1000
	defaultSearchLimit   = 20
)

// ---------- response views ----------

type entityRefView struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
	Type string `json:"type,omitempty"`
}

type claimObjectView struct {
	Entity      *entityRefView `json:"entity,omitempty"`
	Literal     string         `json:"literal,omitempty"`
	LiteralType string         `json:"literal_type,omitempty"`
}

type claimView struct {
	Subject    entityRefView     `json:"subject"`
	Predicate  string            `json:"predicate"`
	Object     claimObjectView   `json:"object"`
	Qualifiers map[string]string `json:"qualifiers"`
	Polarity   string            `json:"polarity"`
}

type evidenceView struct {
	SourceEventID string `json:"source_event_id,omitempty"`
	Span          string `json:"span"`
	Start         int    `json:"start"`
	End           int    `json:"end"`
}

type atomView struct {
	ID           string       `json:"id"`
	RootID       string       `json:"root_id"`
	Version      int          `json:"version"`
	NamespaceID  string       `json:"namespace_id"`
	OwnerAgent   string       `json:"owner_agent"`
	Visibility   string       `json:"visibility"`
	Kind         string       `json:"kind"`
	Text         string       `json:"text"`
	Claim        claimView    `json:"claim"`
	Evidence     evidenceView `json:"evidence"`
	Trust        string       `json:"trust"`
	Confidence   float64      `json:"confidence"`
	Importance   float64      `json:"importance"`
	Status       string       `json:"status"`
	EventTime    *time.Time   `json:"event_time"`
	ValidFrom    *time.Time   `json:"valid_from"`
	ValidTo      *time.Time   `json:"valid_to"`
	RecordedAt   time.Time    `json:"recorded_at"`
	ExpiresAt    *time.Time   `json:"expires_at"`
	SupersedesID string       `json:"supersedes_id,omitempty"`
	SupersededBy string       `json:"superseded_by,omitempty"`
	LastAccessed *time.Time   `json:"last_accessed"`
	AccessCount  int64        `json:"access_count"`
	ContentHash  string       `json:"content_hash"`
	SingleSlot   string       `json:"single_slot,omitempty"`
	FactClass    string       `json:"fact_class,omitempty"`
	VerifiedAt   *time.Time   `json:"verified_at,omitempty"`
}

type eventView struct {
	ID              string            `json:"id"`
	NamespaceID     string            `json:"namespace_id"`
	AgentID         string            `json:"agent_id"`
	Type            string            `json:"type"`
	Content         string            `json:"content"`
	ContentHash     string            `json:"content_hash"`
	IdempotencyKey  string            `json:"idempotency_key,omitempty"`
	Trust           string            `json:"trust"`
	OccurredAt      *time.Time        `json:"occurred_at"`
	RecordedAt      time.Time         `json:"recorded_at"`
	Metadata        map[string]string `json:"metadata"`
	RedactionReport map[string]string `json:"redaction_report"`
	SessionID       string            `json:"session_id,omitempty"`
	RunID           string            `json:"run_id,omitempty"`
	ParentEventID   string            `json:"parent_event_id,omitempty"`
	Bytes           int64             `json:"bytes"`
}

type memoryEventView struct {
	Seq         int64          `json:"seq"`
	AtomID      string         `json:"atom_id"`
	NamespaceID string         `json:"namespace_id"`
	Type        string         `json:"type"`
	ActorAgent  string         `json:"actor_agent"`
	Data        map[string]any `json:"data"`
	RecordedAt  time.Time      `json:"recorded_at"`
}

type fusionView struct {
	FTSRank            int     `json:"fts_rank"`
	EntityRank         int     `json:"entity_rank"`
	FTSContribution    float64 `json:"fts_contribution"`
	EntityContribution float64 `json:"entity_contribution"`
}

type decayView struct {
	Reference    *time.Time `json:"reference"`
	Days         float64    `json:"days"`
	HalfLifeDays float64    `json:"half_life_days"`
	Multiplier   float64    `json:"multiplier"`
	Neutral      bool       `json:"neutral"`
}

type searchHitView struct {
	ID        string     `json:"id"`
	Text      string     `json:"text"`
	Score     float64    `json:"score"`
	BaseScore float64    `json:"base_score"`
	Fusion    fusionView `json:"fusion"`
	Decay     decayView  `json:"decay"`
	// Trust rides on failure-facet hits (V3.3 §4 render contract) so the
	// client can fence tool output before it reaches the model.
	Trust string `json:"trust,omitempty"`
}

type importResponse struct {
	Imported      bool             `json:"imported"`
	SchemaVersion int              `json:"schema_version"`
	Counts        map[string]int64 `json:"counts"`
}

// ---------- request bodies ----------

type eventRequest struct {
	Content        string            `json:"content"`
	Type           string            `json:"type"`
	IdempotencyKey string            `json:"idempotency_key"`
	OccurredAt     *time.Time        `json:"occurred_at"`
	Metadata       map[string]string `json:"metadata"`
	Actor          string            `json:"actor"`
	Extract        bool              `json:"extract"`
	SessionID      string            `json:"session_id"`
	RunID          string            `json:"run_id"`
	ParentEventID  string            `json:"parent_event_id"`
	Trust          string            `json:"trust"`
	Body           string            `json:"body"`
}

type atomPatchRequest struct {
	Status string `json:"status"`
	Actor  string `json:"actor"`
}

type searchRequest struct {
	Query string `json:"query"`
	Limit int    `json:"limit"`
	Actor string `json:"actor"`
	// Scope routes the search. Empty runs the default memory search;
	// "failures" runs the failure-note vertical facet (V3.3 §4); "procedures"
	// runs the procedure vertical facet (V4.3 §1.3).
	Scope string `json:"scope"`
}

// ---------- handlers ----------

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleDoctor(w http.ResponseWriter, r *http.Request, _ authenticatedAgent) {
	ctx := r.Context()
	version, err := s.store.Version(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	if err := s.store.IntegrityCheck(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "integrity_check_failed", "database integrity check failed")
		return
	}
	all, err := s.store.ListAtoms(ctx, store.AtomFilter{IncludeInactive: true})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	active, err := s.store.ListAtoms(ctx, store.AtomFilter{})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	events, err := s.store.ListEvents(ctx, store.EventFilter{})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	now := s.now().UTC()
	stateCount, staleCount := int64(0), int64(0)
	for _, atom := range active {
		if !atom.FactClass.IsState() {
			continue
		}
		stateCount++
		if retrieval.StateStaleness(atom, now, s.stateSettings.horizon) > s.stateSettings.injectLim {
			staleCount++
		}
	}
	contradictionLinks, err := s.store.CountContradictionLinks(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Status           string           `json:"status"`
		Integrity        string           `json:"integrity"`
		SchemaVersion    int              `json:"schema_version"`
		Counts           map[string]int64 `json:"counts"`
		Warning          string           `json:"warning"`
		EncryptionAtRest bool             `json:"encryption_at_rest"`
	}{
		Status:           "ok",
		Integrity:        "ok",
		SchemaVersion:    version,
		Warning:          config.PlaintextAtRestWarning,
		EncryptionAtRest: false,
		Counts: map[string]int64{
			"atoms":                           int64(len(all)),
			"active_atoms":                    int64(len(active)),
			"memory_events":                   int64(len(events)),
			"state_atoms":                     stateCount,
			"stale_state_atoms":               staleCount,
			"cross_trust_contradiction_pairs": contradictionLinks,
			"watch_failures":                  s.watchFailures.Load(),
		},
	})
}

func (s *Server) handleEventCreate(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	var req eventRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if rejectSpoof(w, r, agent.ID, req.Actor) {
		return
	}

	if req.Type == string(domain.SourceTool) && strings.TrimSpace(req.IdempotencyKey) == "" {
		req.IdempotencyKey = toolEventKey(req)
	}

	admission := &pipeline.Admission{Store: s.store}
	var (
		stored  domain.SourceEvent
		created bool
	)
	err := s.submitWrite(r.Context(), agent.ID, func(ctx context.Context) error {
		var ingestErr error
		stored, created, ingestErr = admission.Ingest(ctx, pipeline.SourceEventInput{
			NamespaceID:    agent.NamespaceID,
			AgentID:        agent.ID,
			Type:           domain.SourceType(req.Type),
			Content:        req.Content,
			IdempotencyKey: req.IdempotencyKey,
			OccurredAt:     req.OccurredAt,
			Metadata:       req.Metadata,
			SessionID:      req.SessionID,
			RunID:          req.RunID,
			ParentEventID:  req.ParentEventID,
			Trust:          domain.Trust(req.Trust),
			Body:           req.Body,
		})
		return ingestErr
	})
	if err != nil {
		writeAdmissionError(w, err)
		return
	}

	if created {
		s.recordCaptureActivity(r.Context(), agent, stored)
	}
	// Cost gate (N1): extraction is one LLM call per event, so very short
	// prompts are not worth the spend; the raw event is stored regardless.
	if created && req.Extract && s.llm != nil && utf8.RuneCountInString(stored.Content) >= minExtractRunes {
		s.enqueueExtraction(stored, agent)
	}

	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, struct {
		Event eventView `json:"event"`
	}{Event: eventViewOf(stored)})
}

func (s *Server) handleEventList(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	afterSeq, err := queryInt(r, "after_seq")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_parameter", err.Error())
		return
	}
	limit, err := queryInt(r, "limit")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_parameter", err.Error())
		return
	}

	events, err := s.store.ListEvents(r.Context(), store.EventFilter{
		NamespaceID: agent.NamespaceID,
		AtomID:      strings.TrimSpace(r.URL.Query().Get("atom_id")),
		AfterSeq:    afterSeq,
		Limit:       int(limit),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}

	views := make([]memoryEventView, 0, len(events))
	for _, event := range events {
		views = append(views, memoryEventViewOf(event))
	}
	writeJSON(w, http.StatusOK, struct {
		Events []memoryEventView `json:"events"`
	}{Events: views})
}

func (s *Server) handleAtomList(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	includeInactive, err := queryBool(r, "include_inactive")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_parameter", err.Error())
		return
	}
	limit, err := queryInt(r, "limit")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_parameter", err.Error())
		return
	}

	atoms, err := s.store.ListAtoms(r.Context(), store.AtomFilter{
		IncludeInactive: includeInactive,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	grants, err := s.activeSharesFor(r.Context(), agent.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	readable := filterReadableAtoms(atoms, agent, grants)
	if limit > 0 && int64(len(readable)) > limit {
		readable = readable[:limit]
	}

	views := make([]atomView, 0, len(readable))
	for _, atom := range readable {
		views = append(views, atomViewOf(atom))
	}
	writeJSON(w, http.StatusOK, struct {
		Atoms []atomView `json:"atoms"`
	}{Atoms: views})
}

func (s *Server) handleAtomGet(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	id := atomIDFromRequest(r)
	if id == "" {
		writeError(w, http.StatusNotFound, "not_found", "atom not found")
		return
	}
	atom, decision, reason, err := s.authorizeAtom(r.Context(), agent, id, accessRead)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	switch decision {
	case atomNotFound:
		writeError(w, http.StatusNotFound, "not_found", "atom not found")
		return
	case atomForbidden:
		s.denyAtom(w, r, agent, atom, reason)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Atom atomView `json:"atom"`
	}{Atom: atomViewOf(atom)})
}

func (s *Server) handleAtomPatch(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	id := atomIDFromRequest(r)
	if id == "" {
		writeError(w, http.StatusNotFound, "not_found", "atom not found")
		return
	}

	var req atomPatchRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Actor != "" && req.Actor != agent.ID {
		if err := s.auditActorSpoof(r.Context(), agent, id, req.Actor); err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
			return
		}
		writeError(w, http.StatusForbidden, "actor_mismatch", "actor does not match the authenticated agent")
		return
	}
	if rejectSpoof(w, r, agent.ID, "") {
		return
	}

	status := domain.Status(strings.TrimSpace(req.Status))
	switch status {
	case domain.StatusDeleted, domain.StatusExpired, domain.StatusActive:
	default:
		writeError(w, http.StatusBadRequest, "invalid_status", "status must be one of deleted, expired, active")
		return
	}

	atom, decision, reason, err := s.authorizeAtom(r.Context(), agent, id, accessWrite)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	switch decision {
	case atomNotFound:
		writeError(w, http.StatusNotFound, "not_found", "atom not found")
		return
	case atomForbidden:
		s.denyAtom(w, r, agent, atom, reason)
		return
	}
	if err := s.submitWrite(r.Context(), agent.ID, func(ctx context.Context) error {
		return s.store.UpdateAtomStatus(ctx, atom.ID, status, agent.ID)
	}); err != nil {
		writeAtomMutationError(w, err)
		return
	}
	updated, err := s.store.GetAtom(r.Context(), atom.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Atom atomView `json:"atom"`
	}{Atom: atomViewOf(updated)})
}

func (s *Server) handleAtomDelete(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	id := atomIDFromRequest(r)
	if id == "" {
		writeError(w, http.StatusNotFound, "not_found", "atom not found")
		return
	}
	atom, decision, reason, err := s.authorizeAtom(r.Context(), agent, id, accessWrite)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	switch decision {
	case atomNotFound:
		writeError(w, http.StatusNotFound, "not_found", "atom not found")
		return
	case atomForbidden:
		s.denyAtom(w, r, agent, atom, reason)
		return
	}
	if err := s.submitWrite(r.Context(), agent.ID, func(ctx context.Context) error {
		return s.store.UpdateAtomStatus(ctx, atom.ID, domain.StatusDeleted, agent.ID)
	}); err != nil {
		writeAtomMutationError(w, err)
		return
	}
	updated, err := s.store.GetAtom(r.Context(), atom.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Atom atomView `json:"atom"`
	}{Atom: atomViewOf(updated)})
}

// agentShards returns the shard specs one agent may search (V3.3 §1): the
// agent's own namespace as an unrestricted shard, plus every namespace holding
// an unexpired grant for the agent, where only granted rows are visible. A
// grant-listing failure degrades to the own-namespace shard rather than
// failing the request.
func (s *Server) agentShards(ctx context.Context, agent authenticatedAgent) []retrieval.ShardSpec {
	shards := []retrieval.ShardSpec{{NamespaceID: agent.NamespaceID}}
	granted, err := s.store.ListGrantedNamespaces(ctx, agent.ID, s.now())
	if err != nil {
		return shards
	}
	for _, namespaceID := range granted {
		if namespaceID == agent.NamespaceID {
			continue
		}
		shards = append(shards, retrieval.ShardSpec{NamespaceID: namespaceID, GrantedAgent: agent.ID})
	}
	return shards
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	var req searchRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if rejectSpoof(w, r, agent.ID, req.Actor) {
		return
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		writeError(w, http.StatusBadRequest, "empty_query", "query must not be empty")
		return
	}
	if req.Limit < 0 {
		writeError(w, http.StatusBadRequest, "invalid_limit", "limit must not be negative")
		return
	}
	if strings.EqualFold(strings.TrimSpace(req.Scope), "failures") {
		s.handleFailureSearch(w, r, agent, query, req.Limit)
		return
	}
	if strings.EqualFold(strings.TrimSpace(req.Scope), "procedures") {
		s.handleProcedureSearch(w, r, agent, query, req.Limit)
		return
	}

	searcher := retrieval.NewHybridSearcher(s.store)
	searcher.FTS.MaxLimit = searchCandidateLimit
	searcher.Entity.MaxLimit = searchCandidateLimit
	fused, err := searcher.SearchSharded(r.Context(), query, s.agentShards(r.Context(), agent), retrieval.Filter{
		Limit: searchCandidateLimit,
	})
	if err != nil {
		writeSearchError(w, err)
		return
	}
	grants, err := s.activeSharesFor(r.Context(), agent.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	filtered := make([]retrieval.FusedHit, 0, len(fused))
	for _, hit := range fused {
		if canReadAtom(hit.Atom, agent.ID, agent.NamespaceID, grants) {
			filtered = append(filtered, hit)
		}
	}
	filtered = retrieval.ApplyImportanceGain(filtered, retrieval.DefaultImportanceAlpha)

	limit := req.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	if len(filtered) > limit {
		filtered = filtered[:limit]
	}

	fusionByID := make(map[string]retrieval.FusionDetails, len(filtered))
	for _, hit := range filtered {
		fusionByID[hit.Atom.ID] = hit.Details
	}
	scored := retrieval.NewDecayScorer(0).Apply(filtered)

	hits := make([]searchHitView, 0, len(scored))
	for _, hit := range scored {
		hits = append(hits, searchHitView{
			ID:        hit.Atom.ID,
			Text:      hit.Atom.Text,
			Score:     hit.Score,
			BaseScore: hit.BaseScore,
			Fusion:    fusionViewOf(fusionByID[hit.Atom.ID]),
			Decay:     decayViewOf(hit.Decay),
		})
	}
	accessIDs := make([]string, 0, len(hits))
	for _, hit := range hits {
		accessIDs = append(accessIDs, hit.ID)
	}
	s.noteAccess(accessIDs, agent.ID)
	writeJSON(w, http.StatusOK, struct {
		Hits []searchHitView `json:"hits"`
	}{Hits: hits})
}

// handleFailureSearch is the failure-note vertical facet (V3.3 §4). Only the
// explicit scope=failures request reaches it, every hit carries its trust for
// the client's fence contract, and grant filtering matches the main search.
func (s *Server) handleFailureSearch(w http.ResponseWriter, r *http.Request, agent authenticatedAgent, query string, limit int) {
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	if limit > searchCandidateLimit {
		limit = searchCandidateLimit
	}
	notes, err := s.store.SearchFailureNotes(r.Context(), agent.NamespaceID, query, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	grants, err := s.activeSharesFor(r.Context(), agent.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	hits := make([]searchHitView, 0, len(notes))
	for _, note := range notes {
		if !canReadAtom(note, agent.ID, agent.NamespaceID, grants) {
			continue
		}
		hits = append(hits, searchHitView{
			ID:    note.ID,
			Text:  note.Text,
			Trust: string(note.Trust),
		})
	}
	writeJSON(w, http.StatusOK, struct {
		Hits []searchHitView `json:"hits"`
	}{Hits: hits})
}

// handleProcedureSearch is the procedure vertical facet (V4.3 §1.3). Only
// the explicit scope=procedures request reaches it; grant filtering matches
// the main search.
func (s *Server) handleProcedureSearch(w http.ResponseWriter, r *http.Request, agent authenticatedAgent, query string, limit int) {
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	if limit > searchCandidateLimit {
		limit = searchCandidateLimit
	}
	searcher := retrieval.NewHybridSearcher(s.store)
	fused, err := searcher.SearchSharded(r.Context(), query, s.agentShards(r.Context(), agent), retrieval.Filter{
		Limit: limit,
	})
	if err != nil {
		writeSearchError(w, err)
		return
	}
	grants, err := s.activeSharesFor(r.Context(), agent.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	hits := make([]searchHitView, 0)
	for _, hit := range fused {
		if hit.Atom.Claim.Predicate != "procedure" {
			continue
		}
		if !canReadAtom(hit.Atom, agent.ID, agent.NamespaceID, grants) {
			continue
		}
		hits = append(hits, searchHitView{
			ID:    hit.Atom.ID,
			Text:  hit.Atom.Text,
			Score: hit.Score,
			Trust: string(hit.Atom.Trust),
		})
	}
	writeJSON(w, http.StatusOK, struct {
		Hits []searchHitView `json:"hits"`
	}{Hits: hits})
}

func (s *Server) handleExport(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	if !s.requireOperator(w, agent) {
		return
	}
	dir, err := os.MkdirTemp("", "zmem-export-*")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "export_failed", "export could not be completed")
		return
	}
	defer func() { _ = os.RemoveAll(dir) }()

	dest := filepath.Join(dir, "memory.mem")
	if err := export.Export(r.Context(), s.store, dest, export.ExportOptions{}); err != nil {
		writeError(w, http.StatusInternalServerError, "export_failed", "export could not be completed")
		return
	}

	file, err := os.Open(dest)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "export_failed", "export could not be completed")
		return
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "export_failed", "export could not be completed")
		return
	}

	filename := "memory-" + time.Now().UTC().Format("20060102T150405Z") + ".mem"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, file)
}

func (s *Server) handleImport(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	force := false
	if raw := strings.TrimSpace(r.URL.Query().Get("force")); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_parameter", "force must be true or false")
			return
		}
		force = parsed
	}
	merge := false
	if raw := strings.TrimSpace(r.URL.Query().Get("merge")); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_parameter", "merge must be true or false")
			return
		}
		merge = parsed
	}
	dryRun := false
	if raw := strings.TrimSpace(r.URL.Query().Get("dry_run")); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_parameter", "dry_run must be true or false")
			return
		}
		dryRun = parsed
	}

	tempFile, err := os.CreateTemp("", "zmem-import-*.mem")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "import_failed", "import could not be completed")
		return
	}
	tempPath := tempFile.Name()
	defer func() { _ = os.Remove(tempPath) }()

	written, copyErr := io.Copy(tempFile, io.LimitReader(r.Body, s.importMaxBytes+1))
	closeErr := tempFile.Close()
	if copyErr != nil || closeErr != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", "request body could not be read")
		return
	}
	if written > s.importMaxBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "import body exceeds the configured limit")
		return
	}

	// Merging is additive: it runs against the live store and never closes it.
	if merge {
		if !s.requireOperator(w, agent) {
			return
		}
		report, mergeErr := export.Merge(r.Context(), s.store, tempPath, export.MergeOptions{DryRun: dryRun, Actor: agent.ID})
		if mergeErr != nil {
			writeError(w, http.StatusBadRequest, "import_failed", mergeErr.Error())
			return
		}
		writeJSON(w, http.StatusOK, report)
		return
	}

	// Drain every write queued before this import (including writes whose
	// handlers still hold the server read lock), then take the write lock to
	// close and replace the store. The barrier goes through the same queue, so
	// it cannot overtake an earlier submission.
	if err := s.submitWrite(r.Context(), agent.ID, func(context.Context) error { return nil }); err != nil {
		writeWriterError(w, err)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.store == nil {
		writeError(w, http.StatusInternalServerError, "store_unavailable", "memory store is not available")
		return
	}
	path := s.store.Path()
	if err := s.store.Close(); err != nil {
		if reopened, reopenErr := reopenStore(path); reopenErr == nil {
			s.store = reopened
		}
		writeError(w, http.StatusInternalServerError, "import_failed", "import could not be completed")
		return
	}

	result, importErr := export.Import(r.Context(), tempPath, path, export.ImportOptions{Force: force})

	reopened, reopenErr := reopenStore(path)
	if reopenErr != nil {
		writeError(w, http.StatusInternalServerError, "store_unavailable", "memory store could not be reopened")
		return
	}
	s.store = reopened

	if importErr != nil {
		writeImportError(w, importErr)
		return
	}

	counts := result.Counts
	if counts == nil {
		counts = map[string]int64{}
	}
	writeJSON(w, http.StatusOK, importResponse{
		Imported:      true,
		SchemaVersion: result.SchemaVersion,
		Counts:        counts,
	})
}

// ---------- helpers ----------

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(dst); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body is too large")
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid_json", "request body is not valid JSON")
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must contain exactly one JSON value")
		return false
	}
	return true
}

// decodeOptionalJSON is decodeJSON for endpoints whose body may be omitted. An
// absent or whitespace-only body leaves dst at its zero value and succeeds.
func decodeOptionalJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return true
		}
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body is too large")
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid_json", "request body is not valid JSON")
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must contain exactly one JSON value")
		return false
	}
	return true
}

func queryInt(r *http.Request, name string) (int64, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return 0, nil
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer", name)
	}
	if value < 0 {
		return 0, fmt.Errorf("%s must not be negative", name)
	}
	return value, nil
}

func queryBool(r *http.Request, name string) (bool, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return false, nil
	}
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s must be true or false", name)
	}
	return value, nil
}

func atomIDFromRequest(r *http.Request) string {
	const prefix = "/v1/atoms/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		return ""
	}
	id := strings.TrimPrefix(r.URL.Path, prefix)
	if id == "" || strings.Contains(id, "/") {
		return ""
	}
	return id
}

func writeAtomMutationError(w http.ResponseWriter, err error) {
	if writeWriterError(w, err) {
		return
	}
	switch {
	case errors.Is(err, store.ErrAtomNotFound):
		writeError(w, http.StatusNotFound, "not_found", "atom not found")
	case errors.Is(err, store.ErrAtomStatusUnchanged):
		writeError(w, http.StatusConflict, "status_unchanged", "atom already has the requested status")
	case errors.Is(err, store.ErrInvalidStatusTransition), errors.Is(err, domain.ErrInvalidStatus):
		writeError(w, http.StatusBadRequest, "invalid_status", "status transition is not allowed")
	default:
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
	}
}

func writeAdmissionError(w http.ResponseWriter, err error) {
	if writeWriterError(w, err) {
		return
	}
	switch {
	case errors.Is(err, pipeline.ErrBlankContent),
		errors.Is(err, pipeline.ErrTooShort),
		errors.Is(err, pipeline.ErrTooLong),
		errors.Is(err, pipeline.ErrNoiseContent):
		writeError(w, http.StatusBadRequest, "invalid_content", "content failed admission")
	case errors.Is(err, pipeline.ErrInvalidSourceType):
		writeError(w, http.StatusBadRequest, "invalid_type", "type is not a supported source type")
	case errors.Is(err, pipeline.ErrInvalidNamespace):
		writeError(w, http.StatusBadRequest, "invalid_namespace", "namespace is not available")
	default:
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
	}
}

func writeSearchError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, retrieval.ErrEmptyQuery):
		writeError(w, http.StatusBadRequest, "empty_query", "query must not be empty")
	case errors.Is(err, retrieval.ErrInvalidQuery):
		writeError(w, http.StatusBadRequest, "invalid_query", "query is not valid search syntax")
	default:
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
	}
}

func writeImportError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, export.ErrInvalidArchive),
		errors.Is(err, export.ErrManifestMissing),
		errors.Is(err, export.ErrUnsafePath),
		errors.Is(err, export.ErrChecksumMismatch):
		writeError(w, http.StatusBadRequest, "invalid_archive", "the import archive is not a valid memory export")
	case errors.Is(err, export.ErrSchemaMismatch):
		writeError(w, http.StatusConflict, "schema_mismatch", "the import archive schema is not supported")
	case errors.Is(err, export.ErrTargetNotEmpty):
		writeError(w, http.StatusConflict, "target_not_empty", "import requires force=true")
	default:
		writeError(w, http.StatusInternalServerError, "import_failed", "import could not be completed")
	}
}

func atomViewOf(atom domain.Atom) atomView {
	qualifiers := atom.Claim.Qualifiers
	if qualifiers == nil {
		qualifiers = map[string]string{}
	}
	view := atomView{
		ID:          atom.ID,
		RootID:      atom.RootID,
		Version:     atom.Version,
		NamespaceID: atom.NamespaceID,
		OwnerAgent:  atom.OwnerAgent,
		Visibility:  string(atom.Visibility),
		Kind:        string(atom.Kind),
		Text:        atom.Text,
		Claim: claimView{
			Subject: entityRefView{
				ID:   atom.Claim.Subject.ID,
				Name: atom.Claim.Subject.Name,
				Type: string(atom.Claim.Subject.Type),
			},
			Predicate:  atom.Claim.Predicate,
			Qualifiers: qualifiers,
			Polarity:   string(atom.Claim.Polarity),
		},
		Evidence: evidenceView{
			SourceEventID: atom.Evidence.SourceEventID,
			Span:          atom.Evidence.Span,
			Start:         atom.Evidence.Start,
			End:           atom.Evidence.End,
		},
		Trust:        string(atom.Trust),
		Confidence:   atom.Confidence,
		Importance:   atom.Importance,
		Status:       string(atom.Status),
		EventTime:    atom.EventTime,
		ValidFrom:    atom.ValidFrom,
		ValidTo:      atom.ValidTo,
		RecordedAt:   atom.RecordedAt,
		ExpiresAt:    atom.ExpiresAt,
		SupersedesID: atom.SupersedesID,
		SupersededBy: atom.SupersededBy,
		LastAccessed: atom.LastAccessed,
		AccessCount:  atom.AccessCount,
		ContentHash:  atom.ContentHash,
		SingleSlot:   atom.SingleSlot,
		FactClass:    string(atom.FactClass),
		VerifiedAt:   atom.VerifiedAt,
	}
	if atom.Claim.Object.Entity != nil {
		view.Claim.Object.Entity = &entityRefView{
			ID:   atom.Claim.Object.Entity.ID,
			Name: atom.Claim.Object.Entity.Name,
			Type: string(atom.Claim.Object.Entity.Type),
		}
	}
	view.Claim.Object.Literal = atom.Claim.Object.Literal
	view.Claim.Object.LiteralType = string(atom.Claim.Object.LiteralType)
	return view
}

func eventViewOf(event domain.SourceEvent) eventView {
	metadata := event.Metadata
	if metadata == nil {
		metadata = map[string]string{}
	}
	report := event.RedactionReport
	if report == nil {
		report = map[string]string{}
	}
	return eventView{
		ID:              event.ID,
		NamespaceID:     event.NamespaceID,
		AgentID:         event.AgentID,
		Type:            string(event.Type),
		Content:         event.Content,
		ContentHash:     event.ContentHash,
		IdempotencyKey:  event.IdempotencyKey,
		Trust:           string(event.Trust),
		SessionID:       event.SessionID,
		RunID:           event.RunID,
		ParentEventID:   event.ParentEventID,
		Bytes:           event.Bytes,
		OccurredAt:      event.OccurredAt,
		RecordedAt:      event.RecordedAt,
		Metadata:        metadata,
		RedactionReport: report,
	}
}

func memoryEventViewOf(event domain.MemoryEvent) memoryEventView {
	data := event.Data
	if data == nil {
		data = map[string]any{}
	}
	return memoryEventView{
		Seq:         event.Seq,
		AtomID:      event.AtomID,
		NamespaceID: event.NamespaceID,
		Type:        string(event.Type),
		ActorAgent:  event.ActorAgent,
		Data:        data,
		RecordedAt:  event.RecordedAt,
	}
}

func fusionViewOf(details retrieval.FusionDetails) fusionView {
	return fusionView{
		FTSRank:            details.FTSRank,
		EntityRank:         details.EntityRank,
		FTSContribution:    details.FTSContribution,
		EntityContribution: details.EntityContribution,
	}
}

func decayViewOf(details retrieval.DecayDetails) decayView {
	view := decayView{
		Days:         details.Days,
		HalfLifeDays: details.HalfLifeDays,
		Multiplier:   details.Multiplier,
		Neutral:      details.Neutral,
	}
	if !details.Reference.IsZero() {
		reference := details.Reference.UTC()
		view.Reference = &reference
	}
	return view
}
