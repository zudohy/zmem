package daemon

import (
	"errors"
	"net/http"
	"strings"

	"zmem/internal/store"
)

// eventDetailView is the read shape for one source event, including the bounded
// tool-result body.
type eventDetailView struct {
	ID            string `json:"id"`
	Type          string `json:"type"`
	Trust         string `json:"trust"`
	Content       string `json:"content"`
	Body          string `json:"body,omitempty"`
	BodyBytes     int64  `json:"body_bytes"`
	BodyTruncated bool   `json:"body_truncated"`
	BodyExpired   bool   `json:"body_expired"`
	LegacyBody    bool   `json:"legacy_body,omitempty"`
	BodySHA256    string `json:"body_sha256,omitempty"`
	SessionID     string `json:"session_id,omitempty"`
	RunID         string `json:"run_id,omitempty"`
}

// handleEventGet returns one source event. Cross-agent reads answer 404 so a
// subagent token cannot inspect the operator's shell output.
func (s *Server) handleEventGet(w http.ResponseWriter, r *http.Request, agent authenticatedAgent) {
	id := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/v1/events/"))
	if id == "" || strings.Contains(id, "/") {
		writeError(w, http.StatusNotFound, "not_found", "event not found")
		return
	}

	event, err := s.store.GetSourceEvent(r.Context(), id)
	if errors.Is(err, store.ErrSourceEventNotFound) || (err == nil && event.NamespaceID != agent.NamespaceID) {
		writeError(w, http.StatusNotFound, "not_found", "event not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	if event.AgentID != "" && event.AgentID != agent.ID && !s.isOperator(agent) {
		writeError(w, http.StatusNotFound, "not_found", "event not found")
		return
	}

	view := eventDetailView{
		ID:            event.ID,
		Type:          string(event.Type),
		Trust:         string(event.Trust),
		Content:       event.Content,
		Body:          event.Body,
		BodyBytes:     event.BodyBytes,
		BodyTruncated: event.BodyTruncated,
		BodyExpired:   event.BodyExpired,
		BodySHA256:    event.BodySHA256,
		SessionID:     event.SessionID,
		RunID:         event.RunID,
	}
	// Events written before the body column keep their payload in content.
	if view.Body == "" && !view.BodyExpired && event.Type == "tool" {
		view.Body = event.Content
		view.LegacyBody = true
	}
	writeJSON(w, http.StatusOK, struct {
		Event eventDetailView `json:"event"`
	}{Event: view})
}
