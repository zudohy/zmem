package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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

	t.Run("tool event creates a run with one step", func(t *testing.T) {
		status, _, body := client.do(http.MethodGet, "/v1/runs?session_id=sess-capture", requestOptions{token: testTokenA})
		if status != http.StatusOK {
			t.Fatalf("GET /v1/runs status = %d, want 200 (body %s)", status, body)
		}
		var list struct {
			Runs []struct {
				ID     string `json:"id"`
				Goal   string `json:"goal"`
				Status string `json:"status"`
			} `json:"runs"`
		}
		if err := json.Unmarshal(body, &list); err != nil {
			t.Fatalf("decode runs: %v", err)
		}
		if len(list.Runs) != 1 {
			t.Fatalf("runs = %#v, want exactly one", list.Runs)
		}
		run := list.Runs[0]
		if run.Status != "open" {
			t.Fatalf("run status = %q, want open", run.Status)
		}

		status, _, body = client.do(http.MethodGet, "/v1/runs/"+run.ID, requestOptions{token: testTokenA})
		if status != http.StatusOK {
			t.Fatalf("GET /v1/runs/{id} status = %d, want 200 (body %s)", status, body)
		}
		var detail struct {
			Run struct {
				ID string `json:"id"`
			} `json:"run"`
			Steps []struct {
				Kind    string `json:"kind"`
				Tool    string `json:"tool"`
				Status  string `json:"status"`
				EventID string `json:"event_id"`
				Summary string `json:"summary"`
			} `json:"steps"`
		}
		if err := json.Unmarshal(body, &detail); err != nil {
			t.Fatalf("decode run detail: %v", err)
		}
		if detail.Run.ID != run.ID {
			t.Fatalf("detail run id = %q, want %q", detail.Run.ID, run.ID)
		}
		if len(detail.Steps) != 1 {
			t.Fatalf("steps = %#v, want one", detail.Steps)
		}
		step := detail.Steps[0]
		if step.Kind != "tool" || step.Tool != "bash" || step.Status != "ok" {
			t.Fatalf("step = %#v, want tool/bash/ok", step)
		}
		if step.EventID == "" || step.Summary == "" {
			t.Fatalf("step lacks provenance or summary: %#v", step)
		}
	})

	t.Run("session source and episodic retro are recorded", func(t *testing.T) {
		status, _, body := client.do(http.MethodPost, "/v1/events", requestOptions{
			token: testTokenA,
			jsonBody: map[string]any{
				"content":     "session compacted",
				"type":        "api",
				"session_id":  "sess-capture",
				"occurred_at": restTestNow.Add(time.Minute).Format(time.RFC3339Nano),
				"metadata":    map[string]string{"hook": "session.compaction"},
			},
		})
		if status != http.StatusCreated {
			t.Fatalf("POST compaction event status = %d (body %s)", status, body)
		}

		var source string
		if err := st.WithWriteTx(context.Background(), func(tx *sql.Tx) error {
			return tx.QueryRow(`SELECT session_source FROM runs WHERE session_id = 'sess-capture' ORDER BY started_at LIMIT 1`).Scan(&source)
		}); err != nil {
			t.Fatalf("read session_source: %v", err)
		}
		if source != "startup" {
			t.Fatalf("session_source = %q, want startup", source)
		}

		var qualifiers string
		if err := st.WithWriteTx(context.Background(), func(tx *sql.Tx) error {
			return tx.QueryRow(`SELECT qualifiers FROM memory_atoms WHERE predicate = 'retro' LIMIT 1`).Scan(&qualifiers)
		}); err != nil {
			t.Fatalf("read retro qualifiers: %v", err)
		}
		if !strings.Contains(qualifiers, "episodic") {
			t.Fatalf("retro qualifiers = %q, want memory_type episodic", qualifiers)
		}
	})

	t.Run("tool body is bounded, redacted and hashed", func(t *testing.T) {
		big := strings.Repeat("build line\n", 4000) + "Bearer sk-live-1234567890\n"
		status, _, resp := client.do(http.MethodPost, "/v1/events", requestOptions{
			token: testTokenA,
			jsonBody: map[string]any{
				"content":    "bash(big): exit 0",
				"type":       "tool",
				"session_id": "sess-body",
				"body":       big,
				"metadata":   map[string]string{"tool": "bash", "call_id": "body-1", "status": "ok", "exit_code": "0"},
			},
		})
		if status != http.StatusCreated {
			t.Fatalf("POST /v1/events status = %d (body %s)", status, resp)
		}

		var (
			body      string
			bodyBytes int64
			truncated int64
			expired   int64
			digest    string
		)
		if err := st.WithWriteTx(context.Background(), func(tx *sql.Tx) error {
			return tx.QueryRow(`SELECT body, body_bytes, body_truncated, body_expired, body_sha256
FROM source_events WHERE run_id IN (SELECT id FROM runs WHERE session_id = 'sess-body')`).
				Scan(&body, &bodyBytes, &truncated, &expired, &digest)
		}); err != nil {
			t.Fatalf("read stored body: %v", err)
		}

		if truncated != 1 {
			t.Fatalf("body_truncated = %d, want 1", truncated)
		}
		if bodyBytes <= 8*1024 {
			t.Fatalf("body_bytes = %d, want the original size above the cap", bodyBytes)
		}
		if !strings.Contains(body, "truncated") {
			t.Fatal("truncated body has no marker")
		}
		if strings.Contains(body, "sk-live-1234567890") {
			t.Fatal("stored body still carries the secret")
		}
		if len(digest) != 64 {
			t.Fatalf("body_sha256 length = %d, want 64", len(digest))
		}
		if expired != 0 {
			t.Fatalf("body_expired = %d, want 0 for a fresh event", expired)
		}
	})

	t.Run("event detail returns the body and hides other agents", func(t *testing.T) {
		status, _, resp := client.do(http.MethodPost, "/v1/events", requestOptions{
			token: testTokenA,
			jsonBody: map[string]any{
				"content":    "bash(short): exit 0",
				"type":       "tool",
				"session_id": "sess-detail",
				"body":       "hello\nworld",
				"metadata":   map[string]string{"tool": "bash", "call_id": "detail-1", "status": "ok", "exit_code": "0"},
			},
		})
		if status != http.StatusCreated {
			t.Fatalf("POST /v1/events status = %d (body %s)", status, resp)
		}
		var created struct {
			Event struct {
				ID string `json:"id"`
			} `json:"event"`
		}
		if err := json.Unmarshal(resp, &created); err != nil {
			t.Fatalf("decode created event: %v", err)
		}

		status, _, detail := client.do(http.MethodGet, "/v1/events/"+created.Event.ID, requestOptions{token: testTokenA})
		if status != http.StatusOK {
			t.Fatalf("GET event status = %d (body %s)", status, detail)
		}
		var doc struct {
			Event struct {
				Body          string `json:"body"`
				BodyBytes     int64  `json:"body_bytes"`
				BodyTruncated bool   `json:"body_truncated"`
				LegacyBody    bool   `json:"legacy_body"`
			} `json:"event"`
		}
		if err := json.Unmarshal(detail, &doc); err != nil {
			t.Fatalf("decode event detail: %v", err)
		}
		if doc.Event.Body != "hello\nworld" {
			t.Fatalf("body = %q, want the stored payload", doc.Event.Body)
		}
		if doc.Event.BodyTruncated || doc.Event.LegacyBody {
			t.Fatalf("short body flags = truncated %t legacy %t, want both false",
				doc.Event.BodyTruncated, doc.Event.LegacyBody)
		}

		if status, _, other := client.do(http.MethodGet, "/v1/events/"+created.Event.ID, requestOptions{token: testTokenB}); status != http.StatusNotFound {
			t.Fatalf("cross-agent GET status = %d, want 404 (body %s)", status, other)
		}
	})

	t.Run("duplicate tool event is idempotent", func(t *testing.T) {
		body := map[string]any{
			"content":     "bash(echo dup): exit 0",
			"type":        "tool",
			"session_id":  "sess-dup",
			"occurred_at": restTestNow.Format(time.RFC3339Nano),
			"metadata":    map[string]string{"tool": "bash", "call_id": "dup-1", "status": "ok", "exit_code": "0"},
		}
		for attempt := 0; attempt < 2; attempt++ {
			status, _, resp := client.do(http.MethodPost, "/v1/events", requestOptions{token: testTokenA, jsonBody: body})
			if status != http.StatusCreated && status != http.StatusOK {
				t.Fatalf("POST /v1/events attempt %d status = %d (body %s)", attempt, status, resp)
			}
		}

		var events, steps int
		if err := st.WithWriteTx(context.Background(), func(tx *sql.Tx) error {
			if err := tx.QueryRow(`SELECT count(*) FROM source_events WHERE run_id IN (SELECT id FROM runs WHERE session_id = 'sess-dup')`).Scan(&events); err != nil {
				return err
			}
			return tx.QueryRow(`SELECT count(*) FROM run_steps WHERE call_id = 'dup-1'`).Scan(&steps)
		}); err != nil {
			t.Fatalf("count duplicate rows: %v", err)
		}
		if events != 1 {
			t.Fatalf("source_events for the duplicated call = %d, want 1", events)
		}
		if steps != 1 {
			t.Fatalf("run_steps for the duplicated call = %d, want 1", steps)
		}
	})

	t.Run("tool error produces a step", func(t *testing.T) {
		var before int
		if err := st.WithWriteTx(context.Background(), func(tx *sql.Tx) error {
			return tx.QueryRow(`SELECT count(*) FROM run_steps WHERE call_id = 'err-call' `).Scan(&before)
		}); err != nil {
			t.Fatalf("count before: %v", err)
		}
		status, _, resp := client.do(http.MethodPost, "/v1/tool-errors", requestOptions{
			token: testTokenA,
			jsonBody: map[string]any{
				"content":    "bash: go test -> exit 1",
				"tool":       "bash",
				"error":      "exit status 1",
				"session_id": "sess-err",
				"call_id":    "err-call",
			},
		})
		if status != http.StatusCreated {
			t.Fatalf("POST /v1/tool-errors status = %d (body %s)", status, resp)
		}
		var after int
		if err := st.WithWriteTx(context.Background(), func(tx *sql.Tx) error {
			return tx.QueryRow(`SELECT count(*) FROM run_steps WHERE status = 'error'`).Scan(&after)
		}); err != nil {
			t.Fatalf("count after: %v", err)
		}
		if after <= 0 {
			t.Fatal("a tool error produced no error step")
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
