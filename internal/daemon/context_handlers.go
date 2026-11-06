package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"memory-core/internal/domain"
	"memory-core/internal/pipeline"
	"memory-core/internal/retrieval"
)

// contextRequest is the POST /v1/context body. The authenticated token supplies
// the namespace and agent identity; no caller-controlled scope is accepted.
type contextRequest struct {
	Query       string `json:"query"`
	TokenBudget int    `json:"token_budget"`
	Limit       int    `json:"limit"`
}

// contextResponse is the assembled prompt block. The text already carries the
// ContextBuilder marker and, when applicable, the untrusted fence.
type contextResponse struct {
	Text       string `json:"text"`
	UsedTokens int    `json:"used_tokens"`
}

// toolErrorRequest is the POST /v1/tool-errors body.
type toolErrorRequest struct {
	Content string `json:"content"`
	Tool    string `json:"tool"`
	Error   string `json:"error"`
}

// toolErrorResponse returns the committed atom summary.
type toolErrorResponse struct {
	Atom atomSummaryView `json:"atom"`
}

// handleContext runs hybrid retrieval, applies decay, filters by read
// authorization, and assembles a prompt block with the default 1200-token
// budget unless the caller supplied one.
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
	fused, err := searcher.Search(r.Context(), query, retrieval.Filter{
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

	scored := retrieval.NewDecayScorer(0).Apply(filtered)
	if req.Limit > 0 && len(scored) > req.Limit {
		scored = scored[:req.Limit]
	}

	atoms := make([]domain.Atom, 0, len(scored))
	for _, hit := range scored {
		atoms = append(atoms, hit.Atom)
	}
	block := retrieval.NewContextBuilder(req.TokenBudget).BuildAtoms(atoms)
	writeJSON(w, http.StatusOK, contextResponse{
		Text:       block.Text,
		UsedTokens: block.UsedTokens,
	})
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
	redacted = strings.TrimSpace(truncateRunes(redacted, domain.MaxTextLength))
	if redacted == "" {
		writeError(w, http.StatusBadRequest, "invalid_content", "content must not be empty")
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
		Text:        redacted,
		Claim: domain.Claim{
			Subject:    domain.EntityRef{Name: "user"},
			Predicate:  "tool_error",
			Object:     domain.ClaimObject{Literal: redacted, LiteralType: domain.LiteralText},
			Qualifiers: map[string]string{},
			Polarity:   domain.PolarityPositive,
		},
		Evidence:   domain.Evidence{Span: redacted},
		Trust:      domain.TrustTool,
		Confidence: 0.5,
		Importance: 0.5,
		Status:     domain.StatusActive,
		RecordedAt: s.currentTime(),
	}

	var stored domain.Atom
	err = s.submitWrite(r.Context(), agent.ID, func(ctx context.Context) error {
		result, commitErr := s.store.CommitAtom(ctx, atom)
		if commitErr != nil {
			return commitErr
		}
		stored = result.Atom
		return nil
	})
	if err != nil {
		if writeWriterError(w, err) {
			return
		}
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}

	writeJSON(w, http.StatusCreated, toolErrorResponse{
		Atom: atomSummaryView{
			ID:         stored.ID,
			Text:       stored.Text,
			Status:     string(stored.Status),
			Kind:       string(stored.Kind),
			Visibility: string(stored.Visibility),
		},
	})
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
