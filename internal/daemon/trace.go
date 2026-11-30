package daemon

import (
	"log"
	"net/http"
	"strings"

	"zmem/internal/domain"
)

// handleTrace walks the cross-layer evidence chain for one atom (V4.3 §4.3).
// It starts from the atom, follows derived_from and evidence edges down to
// the source events and their tool calls, and returns the full chain as
// nested JSON. The atom must be readable by the requesting agent.
func (s *Server) handleTrace(w http.ResponseWriter, r *http.Request, agent authenticatedAgent, id string) {
	atom, err := s.store.GetAtom(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "atom not found")
		return
	}
	grants, err := s.activeSharesFor(r.Context(), agent.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request could not be completed")
		return
	}
	if !canReadAtom(atom, agent.ID, agent.NamespaceID, grants) {
		writeError(w, http.StatusForbidden, "forbidden", "atom not readable")
		return
	}

	trace := traceView{
		Atom: traceAtomView{
			ID:         atom.ID,
			Kind:       string(atom.Kind),
			Predicate:  atom.Claim.Predicate,
			Text:       atom.Text,
			Importance: atom.Importance,
			Status:     string(atom.Status),
			RecordedAt: atom.RecordedAt.UTC().Format("2006-01-02"),
		},
	}

	// Walk derived_from links to find source atoms/events.
	links, err := s.store.ListAtomLinks(r.Context(), id)
	if err != nil {
		log.Printf("zmem: trace links for %s: %v", id[:8], err)
	}
	for _, link := range links {
		if link.Type != domain.LinkDerivedFrom {
			continue
		}
		source, err := s.store.GetAtom(r.Context(), link.ToAtomID)
		if err != nil {
			continue
		}
		trace.DistilledFrom = append(trace.DistilledFrom, traceAtomView{
			ID:         source.ID,
			Kind:       string(source.Kind),
			Predicate:  source.Claim.Predicate,
			Text:       source.Text,
			Importance: source.Importance,
			Status:     string(source.Status),
			RecordedAt: source.RecordedAt.UTC().Format("2006-01-02"),
		})
	}

	// Walk evidence to the source event.
	if atom.Evidence.SourceEventID != "" {
		event, err := s.store.GetSourceEvent(r.Context(), atom.Evidence.SourceEventID)
		if err == nil {
			trace.SourceEvent = &traceEventView{
				ID:         event.ID,
				Type:       string(event.Type),
				Trust:      string(event.Trust),
				Content:    truncateRunes(event.Content, 200),
				RecordedAt: event.RecordedAt.UTC().Format("2006-01-02"),
			}
			if sid := strings.TrimSpace(event.SessionID); sid != "" {
				trace.SourceEvent.SessionID = sid
			}
		}
	}

	writeJSON(w, http.StatusOK, trace)
}

type traceView struct {
	Atom          traceAtomView   `json:"atom"`
	DistilledFrom []traceAtomView `json:"distilled_from,omitempty"`
	SourceEvent   *traceEventView `json:"source_event,omitempty"`
}

type traceAtomView struct {
	ID         string  `json:"id"`
	Kind       string  `json:"kind"`
	Predicate  string  `json:"predicate"`
	Text       string  `json:"text"`
	Importance float64 `json:"importance"`
	Status     string  `json:"status"`
	RecordedAt string  `json:"recorded_at"`
}

type traceEventView struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Trust      string `json:"trust"`
	Content    string `json:"content"`
	SessionID  string `json:"session_id,omitempty"`
	RecordedAt string `json:"recorded_at"`
}
