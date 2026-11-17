package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestCaptureEndpoints covers the M1 additions: a source event carries its
// capture fields, tool failures gain provenance, and the run and artifact read
// endpoints answer with the documented shapes.
func TestCaptureEndpoints(t *testing.T) {
	st := openRESTStore(t)
	seedRESTTenants(t, st)
	runtimePath := writeRESTRuntime(t)

	server, err := New(st, Config{
		RuntimePath:   runtimePath,
		Tokens:        map[string]string{"agent-a": testTokenA},
		OperatorAgent: "agent-a",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(func() { _ = server.Close() })

	client := &restClient{t: t, base: ts.URL, http: &http.Client{Timeout: 30 * time.Second}}
	occurred := restTestNow

	t.Run("tool event keeps capture fields", func(t *testing.T) {
		status, _, body := client.do(http.MethodPost, "/v1/events", requestOptions{
			token: testTokenA,
			jsonBody: map[string]any{
				"content":     "bash: pnpm test -> exit 0",
				"type":        "tool",
				"session_id":  "sess-capture",
				"occurred_at": occurred.Format(time.RFC3339Nano),
				"trust":       "tool",
				"metadata":    map[string]string{"tool": "bash", "status": "ok"},
				"extract":     false,
			},
		})
		if status != http.StatusCreated {
			t.Fatalf("POST /v1/events status = %d, want 201 (body %s)", status, body)
		}

		var doc struct {
			Event struct {
				Type       string            `json:"type"`
				Trust      string            `json:"trust"`
				SessionID  string            `json:"session_id"`
				RunID      string            `json:"run_id"`
				Bytes      int64             `json:"bytes"`
				OccurredAt *time.Time        `json:"occurred_at"`
				Metadata   map[string]string `json:"metadata"`
			} `json:"event"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatalf("decode event: %v", err)
		}
		if doc.Event.Type != "tool" {
			t.Fatalf("event type = %q, want tool", doc.Event.Type)
		}
		if doc.Event.Trust != "tool" {
			t.Fatalf("event trust = %q, want tool", doc.Event.Trust)
		}
		if doc.Event.SessionID != "sess-capture" {
			t.Fatalf("event session_id = %q", doc.Event.SessionID)
		}
		if doc.Event.Bytes <= 0 {
			t.Fatalf("event bytes = %d, want > 0", doc.Event.Bytes)
		}
		if doc.Event.OccurredAt == nil || !doc.Event.OccurredAt.Equal(occurred) {
			t.Fatalf("event occurred_at = %v, want %v", doc.Event.OccurredAt, occurred)
		}
		if doc.Event.Metadata["tool"] != "bash" {
			t.Fatalf("event metadata = %#v", doc.Event.Metadata)
		}
	})

	t.Run("tool error gains provenance", func(t *testing.T) {
		status, _, body := client.do(http.MethodPost, "/v1/tool-errors", requestOptions{
			token: testTokenA,
			jsonBody: map[string]any{
				"content": "bash: pnpm test -> exit 1",
				"tool":    "bash",
				"error":   "exit status 1",
			},
		})
		if status != http.StatusCreated {
			t.Fatalf("POST /v1/tool-errors status = %d, want 201 (body %s)", status, body)
		}
		var doc struct {
			EventID string `json:"event_id"`
			Atom    struct {
				ID string `json:"id"`
			} `json:"atom"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatalf("decode tool error: %v", err)
		}
		if doc.EventID == "" {
			t.Fatal("tool error response carries no event_id")
		}
		if doc.Atom.ID == "" {
			t.Fatal("tool error response carries no atom id")
		}
	})

	t.Run("run list is empty and scoped", func(t *testing.T) {
		status, _, body := client.do(http.MethodGet, "/v1/runs?session_id=sess-capture", requestOptions{token: testTokenA})
		if status != http.StatusOK {
			t.Fatalf("GET /v1/runs status = %d, want 200 (body %s)", status, body)
		}
		var doc struct {
			Runs []struct {
				ID string `json:"id"`
			} `json:"runs"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatalf("decode runs: %v", err)
		}
		if len(doc.Runs) != 0 {
			t.Fatalf("runs = %#v, want none before any run is created", doc.Runs)
		}
	})

	t.Run("unknown run and artifact are 404", func(t *testing.T) {
		if status, _, body := client.do(http.MethodGet, "/v1/runs/run_missing", requestOptions{token: testTokenA}); status != http.StatusNotFound {
			t.Fatalf("GET /v1/runs/run_missing status = %d, want 404 (body %s)", status, body)
		}
		if status, _, body := client.do(http.MethodGet, "/v1/runs/run_missing/steps", requestOptions{token: testTokenA}); status != http.StatusNotFound {
			t.Fatalf("GET nested run path status = %d, want 404 (body %s)", status, body)
		}
		if status, _, body := client.do(http.MethodGet, "/v1/artifacts/art_missing", requestOptions{token: testTokenA}); status != http.StatusNotFound {
			t.Fatalf("GET /v1/artifacts/art_missing status = %d, want 404 (body %s)", status, body)
		}
	})
}
