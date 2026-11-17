package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"zmem/internal/store"
)

// eventDetailJSON mirrors the daemon's event detail view.
type eventDetailJSON struct {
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

type eventShowResponse struct {
	Event eventDetailJSON `json:"event"`
}

// cmdEvent implements `zmem event show <id> [--body]`.
func cmdEvent(a *app, args []string) error {
	if len(args) == 0 || args[0] != "show" {
		return usagef("event requires a subcommand: show <event-id> [--body]")
	}
	positionals, _, flags, err := parseCommandArgs(args[1:], nil, map[string]bool{"body": true})
	if err != nil {
		return err
	}
	if len(positionals) != 1 || strings.TrimSpace(positionals[0]) == "" {
		return usagef("event show requires an event id")
	}
	id := strings.TrimSpace(positionals[0])

	mode, err := a.openData()
	if err != nil {
		return err
	}
	defer mode.Close()

	if mode.http != nil {
		var response eventShowResponse
		if err := mode.http.doJSON("GET", "/v1/events/"+id, nil, &response); err != nil {
			return err
		}
		return a.respond(response, func(w io.Writer) { printEvent(w, response.Event, flags["body"]) })
	}

	event, err := mode.store.GetSourceEvent(context.Background(), id)
	if errors.Is(err, store.ErrSourceEventNotFound) {
		return failf("not_found", "event %s does not exist", id)
	}
	if err != nil {
		return failf("lookup_failed", "%v", err)
	}
	view := eventDetailJSON{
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
	if view.Body == "" && !view.BodyExpired && event.Type == "tool" {
		view.Body = event.Content
		view.LegacyBody = true
	}
	response := eventShowResponse{Event: view}
	return a.respond(response, func(w io.Writer) { printEvent(w, view, flags["body"]) })
}

func printEvent(w io.Writer, event eventDetailJSON, withBody bool) {
	fmt.Fprintf(w, "%s  %s  trust=%s\n", event.ID, event.Type, event.Trust)
	fmt.Fprintf(w, "summary: %s\n", event.Content)
	if !withBody {
		fmt.Fprintln(w, "(use --body to print the stored payload)")
		return
	}
	flags := make([]string, 0, 3)
	if event.BodyTruncated {
		flags = append(flags, fmt.Sprintf("truncated, original %d bytes", event.BodyBytes))
	}
	if event.LegacyBody {
		flags = append(flags, "legacy body (from content)")
	}
	if event.BodyExpired {
		flags = append(flags, "expired")
	}
	if len(flags) > 0 {
		fmt.Fprintf(w, "flags: %s\n", strings.Join(flags, "; "))
	}
	if event.Body == "" {
		fmt.Fprintln(w, "(no body stored)")
		return
	}
	fmt.Fprintln(w, "--- body ---")
	fmt.Fprintln(w, event.Body)
}
