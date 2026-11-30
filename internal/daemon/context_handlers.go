package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"zmem/internal/domain"
	"zmem/internal/pipeline"
	"zmem/internal/retrieval"
	"zmem/internal/segment"
	"zmem/internal/store"
)

// contextRequest is the POST /v1/context body. The authenticated token supplies
// the namespace and agent identity; no caller-controlled scope is accepted.
type contextRequest struct {
	Query        string `json:"query"`
	TokenBudget  int    `json:"token_budget"`
	Limit        int    `json:"limit"`
	FallbackCore bool   `json:"fallback_core"`
}

// contextResponse is the assembled prompt block. The text already carries the
// ContextBuilder marker and, when applicable, the untrusted fence.
type contextResponse struct {
	Text       string `json:"text"`
	UsedTokens int    `json:"used_tokens"`
}

// toolErrorRequest is the POST /v1/tool-errors body.
type toolErrorRequest struct {
	Content   string `json:"content"`
	Tool      string `json:"tool"`
	Error     string `json:"error"`
	SessionID string `json:"session_id"`
	CallID    string `json:"call_id"`
}

// toolErrorResponse returns the committed atom summary.
type toolErrorResponse struct {
	Atom            atomSummaryView `json:"atom"`
	EventID         string          `json:"event_id,omitempty"`
	OccurrenceCount int64           `json:"occurrence_count"`
}

// handleContext runs hybrid retrieval, applies decay, filters by read
// authorization, and assembles a prompt block with the default 1200-token
// budget unless the caller supplied one.
// contextBuilder returns a context assembler wired with the server's V5.1
// staleness settings so the injection filter and provenance labels follow
// ZMEM_STATE_HORIZON and ZMEM_STALE_INJECT.
func (s *Server) contextBuilder(tokenBudget int) *retrieval.ContextBuilder {
	builder := retrieval.NewContextBuilder(tokenBudget)
	builder.StateHorizon = s.stateSettings.horizon
	builder.StaleInjectLimit = s.stateSettings.injectLim
	return builder
}

func (s *Server) handleContext(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	var req contextRequest
	if !decodeJSON(w, r, &req) {
		return
	}

	query := strings.TrimSpace(req.Query)
	if query == "" {
		writeError(w, http.StatusBadRequest, "empty_query", "query must not be empty")
		return
	}
	if req.TokenBudget < 0 {
		writeError(w, http.StatusBadRequest, "invalid_token_budget", "token_budget must not be negative")
		return
	}
	if req.Limit < 0 {
		writeError(w, http.StatusBadRequest, "invalid_limit", "limit must not be negative")
		return
	}

	searcher := retrieval.NewHybridSearcher(s.store)
	searcher.FTS.MaxLimit = searchCandidateLimit
	searcher.Entity.MaxLimit = searchCandidateLimit
	fused, err := s.contextFusedHits(r.Context(), searcher, query, s.agentShards(r.Context(), agent))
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

	scored := retrieval.NewDecayScorer(0).Apply(filtered)
	if req.Limit > 0 && len(scored) > req.Limit {
		scored = scored[:req.Limit]
	}

	atoms := make([]domain.Atom, 0, len(scored))
	for _, hit := range scored {
		atoms = append(atoms, hit.Atom)
	}
	// Failures lane: tool-error notes are deliberately kept out of the FTS
	// projection, so they are added here as fenced context instead of through
	// keyword search.
	if failures, failureErr := s.store.ListFailureNotes(r.Context(), agent.NamespaceID, 2); failureErr == nil {
		seen := make(map[string]struct{}, len(atoms))
		for _, atom := range atoms {
			seen[atom.ID] = struct{}{}
		}
		for _, failure := range failures {
			if _, exists := seen[failure.ID]; exists {
				continue
			}
			if canReadAtom(failure, agent.ID, agent.NamespaceID, grants) {
				atoms = append(atoms, failure)
			}
		}
	}
	block := s.contextBuilder(req.TokenBudget).BuildAtoms(orderCoreFirst(atoms))
	if req.FallbackCore && block.UsedTokens == 0 {
		coreAtoms, coreErr := s.contextCoreAtoms(r.Context(), agent, grants)
		if coreErr != nil {
			writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
			return
		}
		// An empty retrieval must not turn "recent memories" into undirected
		// noise: keep only core atoms that share at least one query term.
		coreAtoms = filterAtomsMatchingQuery(coreAtoms, query)
		coreBlock := s.contextBuilder(req.TokenBudget).BuildAtoms(coreAtoms)
		if coreBlock.UsedTokens > 0 {
			block = coreBlock
		}
	}
	accessIDs := make([]string, 0, len(atoms))
	for _, atom := range atoms {
		accessIDs = append(accessIDs, atom.ID)
	}
	s.noteAccess(accessIDs, agent.ID)
	writeJSON(w, http.StatusOK, contextResponse{
		Text:       block.Text,
		UsedTokens: block.UsedTokens,
	})
}

const (
	contextQueryFallbackLimit = 4
	contextCoreCandidateLimit = 24
	contextCoreLimit          = 8
	// coreImportanceThreshold rides an atom to the top of the injected block
	// (design V2.1 §4 Core Blocks). Writing this high is reserved for the
	// consolidation layer and operator tools; extraction never scores here.
	// The value is shared with decay's core exemption (V3.3 §2).
	coreImportanceThreshold = retrieval.CoreImportanceThreshold
)

// orderCoreFirst stable-partitions atoms so core blocks (importance ≥0.9,
// including procedures at 0.92) ride first while the rest keep their rank.
// Procedures get an extra recency tie-break so the latest rule wins when
// multiple procedures compete for the ≤5 Core slots.
func orderCoreFirst(atoms []domain.Atom) []domain.Atom {
	core := make([]domain.Atom, 0, len(atoms))
	rest := make([]domain.Atom, 0, len(atoms))
	for _, atom := range atoms {
		if atom.Importance >= coreImportanceThreshold {
			core = append(core, atom)
			continue
		}
		rest = append(rest, atom)
	}
	sort.SliceStable(core, func(i, j int) bool {
		pi := core[i].Claim.Predicate == "procedure"
		pj := core[j].Claim.Predicate == "procedure"
		if pi != pj {
			return pi
		}
		if pi && pj {
			return core[i].RecordedAt.After(core[j].RecordedAt)
		}
		return false
	})
	return append(core, rest...)
}

var contextQueryStopTerms = map[string]struct{}{
	"a": {}, "an": {}, "and": {}, "are": {}, "as": {}, "at": {}, "be": {},
	"by": {}, "for": {}, "from": {}, "how": {}, "in": {}, "is": {}, "it": {},
	"of": {}, "on": {}, "or": {}, "that": {}, "the": {}, "this": {}, "to": {},
	"was": {}, "what": {}, "when": {}, "where": {}, "which": {}, "who": {},
	"why": {}, "with": {}, "would": {},
	"为什么": {}, "什么": {}, "怎么": {}, "如何": {}, "我们": {}, "你们": {},
	"他们": {}, "这个": {}, "那个": {}, "一个": {}, "一下": {}, "直接": {},
	"不会": {}, "没有": {}, "可以": {}, "需要": {}, "请问": {}, "里面": {},
	"过程": {}, "对话": {},
}

// filterAtomsMatchingQuery keeps only atoms that share at least one
// non-stopword term with the query, so an empty retrieval does not turn
// "recent core memories" into undirected noise.
func filterAtomsMatchingQuery(atoms []domain.Atom, query string) []domain.Atom {
	terms := queryTerms(query)
	if len(terms) == 0 {
		return atoms
	}
	kept := make([]domain.Atom, 0, len(atoms))
	for _, atom := range atoms {
		text := strings.ToLower(atom.Text)
		for term := range terms {
			if strings.Contains(text, term) {
				kept = append(kept, atom)
				break
			}
		}
	}
	return kept
}

// queryTerms splits a query into lowercase, punctuation-stripped terms minus
// stopwords. Substring containment is intentionally loose: the gate only has
// to stop unrelated core atoms, not rank them.
func queryTerms(query string) map[string]struct{} {
	terms := map[string]struct{}{}
	for _, field := range strings.Fields(strings.ToLower(query)) {
		term := strings.Trim(field, ".,;:!?()[]{}<>\"'`~*｜|、，。；：！？（）")
		if len(term) < 2 {
			continue
		}
		if _, stop := contextQueryStopTerms[term]; stop {
			continue
		}
		terms[term] = struct{}{}
	}
	return terms
}

// contextFusedHits first tries the complete user query, then short token
// variants when the full query is too restrictive for FTS5's AND semantics.
// The variants are merged in deterministic order and deduplicated by atom id.
// Every search runs shard-scoped (V3.3 §1): BM25 statistics stay
// namespace-local and RRF makes the shards comparable.
func (s *Server) contextFusedHits(ctx context.Context, searcher *retrieval.HybridSearcher, query string, shards []retrieval.ShardSpec) ([]retrieval.FusedHit, error) {
	filter := retrieval.Filter{Limit: searchCandidateLimit}
	safeQuery := strings.Join(contextQueryTerms(query), " ")
	if safeQuery == "" {
		return nil, nil
	}
	primary, err := searcher.SearchSharded(ctx, safeQuery, shards, filter)
	if err != nil {
		if !errors.Is(err, retrieval.ErrInvalidQuery) {
			return nil, err
		}
		primary = nil
	}
	if len(primary) >= 3 {
		return primary, nil
	}

	merged := append([]retrieval.FusedHit(nil), primary...)
	seen := make(map[string]struct{}, len(merged))
	for _, hit := range merged {
		seen[hit.Atom.ID] = struct{}{}
	}
	for _, variant := range contextQueryVariants(query) {
		hits, searchErr := searcher.SearchSharded(ctx, variant, shards, filter)
		if searchErr != nil {
			if errors.Is(searchErr, retrieval.ErrInvalidQuery) || errors.Is(searchErr, retrieval.ErrEmptyQuery) {
				continue
			}
			return nil, searchErr
		}
		for _, hit := range hits {
			if _, exists := seen[hit.Atom.ID]; exists {
				continue
			}
			seen[hit.Atom.ID] = struct{}{}
			merged = append(merged, hit)
		}
	}
	return merged, nil
}

// contextQueryVariants reduces a natural-language question to a few high-signal
// terms. It deliberately excludes common question words so a long Chinese
// prompt does not become an impossible all-terms FTS query.
func contextQueryVariants(query string) []string {
	terms := contextQueryTerms(query)
	result := make([]string, 0, contextQueryFallbackLimit)
	seen := make(map[string]struct{}, len(terms))
	for _, term := range terms {
		term = strings.TrimSpace(term)
		if term == "" || utf8.RuneCountInString(term) < 2 {
			continue
		}
		key := strings.ToLower(term)
		if _, stop := contextQueryStopTerms[key]; stop {
			continue
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, term)
		if len(result) >= contextQueryFallbackLimit {
			break
		}
	}
	return result
}

func contextQueryTerms(query string) []string {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil
	}
	if segment.HasCJK(query) {
		return strings.Fields(segment.TokenizeQuery(query))
	}
	return strings.FieldsFunc(strings.ToLower(query), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && r != '_'
	})
}

// contextCoreAtoms returns a small, authorized, recent projection when a query
// has no relevant hits. It keeps automatic context useful for short prompts such
// as "继续" without admitting unrelated or inaccessible memories.
func (s *Server) contextCoreAtoms(ctx context.Context, agent authenticatedAgent, grants map[string]domain.Share) ([]domain.Atom, error) {
	now := s.currentTime()
	atoms, err := s.store.ListAtoms(ctx, store.AtomFilter{
		ValidAt: &now,
		Limit:   contextCoreCandidateLimit,
	})
	if err != nil {
		return nil, err
	}
	result := make([]domain.Atom, 0, contextCoreLimit)
	for _, atom := range atoms {
		if !canReadAtom(atom, agent.ID, agent.NamespaceID, grants) {
			continue
		}
		result = append(result, atom)
		if len(result) >= contextCoreLimit {
			break
		}
	}
	return result, nil
}

// handleToolError redacts tool output and commits one trust=tool note atom
// through the single-writer queue. The atom is namespace-visible and owned by
// the authenticated agent, so the ContextBuilder fences it as untrusted.
func (s *Server) handleToolError(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	var req toolErrorRequest
	if !decodeJSON(w, r, &req) {
		return
	}

	content := strings.TrimSpace(req.Content)
	if content == "" {
		writeError(w, http.StatusBadRequest, "invalid_content", "content must not be empty")
		return
	}

	redacted, _ := pipeline.NewRedactor().Redact(content)
	// The event keeps a bounded full body so a failure can be re-read later; the
	// atom keeps only the text cap its own validation enforces. Both keep head
	// and tail: failure diagnostics live at the end of traces.
	redacted = strings.TrimSpace(truncateRunesHeadTail(redacted, maxToolErrorBodyRunes))
	if redacted == "" {
		writeError(w, http.StatusBadRequest, "invalid_content", "content must not be empty")
		return
	}
	// The atom only needs the failure pattern, not the whole payload; the full
	// bounded body stays on the source event.
	atomText := truncateRunesHeadTail(redacted, maxToolErrorAtomRunes)

	now := s.currentTime()

	// Write the source event first so every tool-derived atom has provenance and
	// the failure also reaches the process lane.
	admission := &pipeline.Admission{Store: s.store}
	toolEvent, _, eventErr := admission.Ingest(r.Context(), pipeline.SourceEventInput{
		NamespaceID: agent.NamespaceID,
		AgentID:     agent.ID,
		Type:        domain.SourceTool,
		Trust:       domain.TrustTool,
		Content:     redacted,
		OccurredAt:  &now,
		SessionID:   strings.TrimSpace(req.SessionID),
		Metadata: map[string]string{
			"tool":       strings.TrimSpace(req.Tool),
			"error":      truncateRunes(strings.TrimSpace(req.Error), 512),
			"hook":       "tool.execute.after",
			"status":     "error",
			"session_id": strings.TrimSpace(req.SessionID),
			"call_id":    strings.TrimSpace(req.CallID),
		},
	})
	if eventErr != nil {
		writeAdmissionError(w, eventErr)
		return
	}

	id, err := newToolErrorAtomID()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	atom := domain.Atom{
		ID:          id,
		RootID:      id,
		Version:     1,
		NamespaceID: agent.NamespaceID,
		OwnerAgent:  agent.ID,
		Visibility:  domain.VisibilityNamespace,
		Kind:        domain.KindNote,
		Text:        atomText,
		Claim: domain.Claim{
			Subject:    domain.EntityRef{Name: "user"},
			Predicate:  "tool_error",
			Object:     domain.ClaimObject{Literal: atomText, LiteralType: domain.LiteralText},
			Qualifiers: map[string]string{},
			Polarity:   domain.PolarityPositive,
		},
		Evidence:   domain.Evidence{Span: atomText, SourceEventID: toolEvent.ID},
		Trust:      domain.TrustTool,
		Confidence: 0.5,
		Importance: 0.5,
		Status:     domain.StatusActive,
		RecordedAt: now,
	}

	var stored domain.Atom
	var failureCount int64
	err = s.submitWrite(r.Context(), agent.ID, func(ctx context.Context) error {
		slot := store.FailureSlotKey(agent.NamespaceID, req.Tool, firstNonEmpty(req.Error, redacted))
		result, commitErr := s.store.UpsertFailureNote(ctx, atom, slot)
		if commitErr != nil {
			return commitErr
		}
		stored = domain.Atom{ID: result.AtomID, Text: atom.Text, Kind: atom.Kind, Visibility: atom.Visibility, Status: atom.Status}
		failureCount = result.OccurrenceCount
		return nil
	})
	if err != nil {
		if writeWriterError(w, err) {
			return
		}
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}

	s.recordCaptureActivity(r.Context(), agent, toolEvent)

	writeJSON(w, http.StatusCreated, toolErrorResponse{
		EventID:         toolEvent.ID,
		OccurrenceCount: failureCount,
		Atom: atomSummaryView{
			ID:         stored.ID,
			Text:       stored.Text,
			Status:     string(stored.Status),
			Kind:       string(stored.Kind),
			Visibility: string(stored.Visibility),
		},
	})
}

const maxToolErrorBodyRunes = 32_000

// maxToolErrorAtomRunes bounds the aggregated note text.
const maxToolErrorAtomRunes = 600

// firstNonEmpty returns the first non-blank value.
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// newToolErrorAtomID returns 128 random bits as lowercase hex.
func newToolErrorAtomID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("daemon: generate tool error atom id: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

// truncateRunes keeps at most limit runes so the atom stays inside the domain
// text bound even after redaction markers expand the content.
func truncateRunes(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	return string([]rune(value)[:limit])
}

// truncateRunesHeadTail keeps the head and the tail of an over-long value.
// Stack traces and test failures put the root cause at the end, so a head-only
// cut would keep the banner and lose the diagnosis.
func truncateRunesHeadTail(value string, limit int) string {
	runes := []rune(value)
	if limit <= 0 || len(runes) <= limit {
		return value
	}
	marker := fmt.Sprintf("\n[... truncated %d runes ...]\n", len(runes)-limit)
	markerRunes := []rune(marker)
	keep := limit - len(markerRunes)
	if keep < 1 {
		keep = 1
	}
	head := keep / 2
	tail := keep - head
	return string(runes[:head]) + marker + string(runes[len(runes)-tail:])
}
