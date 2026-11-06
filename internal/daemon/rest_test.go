package daemon

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"memory-core/internal/domain"
	"memory-core/internal/store"
)

const (
	testTokenA        = "token-agent-a-4f1c2b7d"
	testTokenB        = "token-agent-b-9a8e6c30"
	testTokenExpired  = "token-expired-5d4c3b2a"
	testTokenDisabled = "token-disabled-1a2b3c4d"
	testRuntimeTokenA = "runtime-token-a-not-authoritative"
	testRuntimeTokenB = "runtime-token-b-not-authoritative"
)

var restTestNow = time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)

// TestRESTContract exercises the loopback HTTP contract end to end against
// httptest: runtime tokens, per-agent authentication, namespace isolation,
// actor spoof rejection, lifecycle transitions, hybrid search, doctor, and
// export/import with store replacement.
func TestRESTContract(t *testing.T) {
	st := openRESTStore(t)
	seedRESTTenants(t, st)
	insertRESTAtom(t, st, "atom-a-1", "ns-a", "agent-a", "Alice keeps the cobalt lantern in the observatory.")
	insertRESTAtom(t, st, "atom-a-2", "ns-a", "agent-a", "Alice keeps the amber compass in the workshop.")
	insertRESTAtom(t, st, "atom-b-1", "ns-b", "agent-b", "Bob keeps the crimson telescope in the archive.")

	runtimePath := writeRESTRuntime(t)
	loaded, err := LoadRuntimeConfig(runtimePath)
	if err != nil {
		t.Fatalf("LoadRuntimeConfig: %v", err)
	}
	if loaded.Version != 1 {
		t.Fatalf("runtime version = %d, want 1", loaded.Version)
	}
	if loaded.Addr != DefaultAddr {
		t.Fatalf("runtime addr = %q, want %q", loaded.Addr, DefaultAddr)
	}
	if loaded.Agents["agent-a"] != testRuntimeTokenA || loaded.Agents["agent-b"] != testRuntimeTokenB {
		t.Fatalf("runtime agents = %#v, want both placeholder tokens", loaded.Agents)
	}

	// Config.Tokens overrides the runtime entry for agent-a. Agent-b has no
	// explicit token, so its bearer token must resolve through the database
	// hash path instead.
	server, err := New(st, Config{
		RuntimePath:   runtimePath,
		Tokens:        map[string]string{"agent-a": testTokenA},
		OperatorAgent: "agent-a",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if server.Addr() != DefaultAddr {
		t.Fatalf("server addr = %q, want %q", server.Addr(), DefaultAddr)
	}
	for _, addr := range []string{"0.0.0.0:7717", "192.168.1.10:7717", "example.com:7717", ":7717"} {
		if _, err := New(st, Config{Addr: addr}); err == nil {
			t.Fatalf("New accepted non-loopback address %q", addr)
		}
	}

	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(func() { _ = server.Close() })
	client := &restClient{t: t, base: ts.URL, http: &http.Client{Timeout: 30 * time.Second}}

	t.Run("health without token", func(t *testing.T) {
		status, headers, body := client.do(http.MethodGet, "/health", requestOptions{})
		if status != http.StatusOK {
			t.Fatalf("GET /health status = %d, want 200 (body %s)", status, body)
		}
		if got := headers.Get("Content-Type"); got != "application/json; charset=utf-8" {
			t.Fatalf("GET /health content type = %q", got)
		}
		health := decodeBody[struct {
			Status string `json:"status"`
		}](t, body)
		if health.Status != "ok" {
			t.Fatalf("GET /health status payload = %q, want ok", health.Status)
		}
	})

	t.Run("authentication required", func(t *testing.T) {
		unauthorized := []struct {
			name  string
			token string
		}{
			{"missing", ""},
			{"unknown", "not-a-real-token"},
			{"expired", testTokenExpired},
			{"disabled", testTokenDisabled},
			{"overridden runtime token", testRuntimeTokenA},
		}
		for _, tc := range unauthorized {
			t.Run(tc.name, func(t *testing.T) {
				status, headers, body := client.do(http.MethodGet, "/v1/atoms", requestOptions{token: tc.token})
				requireAPIError(t, status, headers, body, http.StatusUnauthorized, "unauthorized")
				if headers.Get("WWW-Authenticate") == "" {
					t.Fatal("401 response is missing WWW-Authenticate")
				}
			})
		}

		status, headers, body := client.do(http.MethodPost, "/v1/search", requestOptions{
			jsonBody: map[string]any{"query": "cobalt"},
		})
		requireAPIError(t, status, headers, body, http.StatusUnauthorized, "unauthorized")
	})

	t.Run("event creation is idempotent", func(t *testing.T) {
		payload := map[string]any{
			"content":         "Alice prefers dark mode for the observatory console.",
			"type":            "message",
			"idempotency_key": "event-a-1",
			"occurred_at":     "2026-11-05T11:00:00Z",
			"metadata":        map[string]string{"channel": "rest"},
		}
		status, _, body := client.do(http.MethodPost, "/v1/events", requestOptions{
			token: testTokenA, jsonBody: payload,
		})
		if status != http.StatusCreated {
			t.Fatalf("first POST /v1/events status = %d, want 201 (body %s)", status, body)
		}
		created := decodeBody[eventEnvelope](t, body)
		if created.Event.ID == "" {
			t.Fatal("created event id is empty")
		}
		if created.Event.AgentID != "agent-a" || created.Event.NamespaceID != "ns-a" {
			t.Fatalf("created event owner = (%q, %q), want (agent-a, ns-a)",
				created.Event.AgentID, created.Event.NamespaceID)
		}
		if created.Event.Content != payload["content"] {
			t.Fatalf("created event content = %q", created.Event.Content)
		}
		if created.Event.IdempotencyKey != "event-a-1" {
			t.Fatalf("created event idempotency key = %q", created.Event.IdempotencyKey)
		}
		createdEventID := created.Event.ID

		status, _, body = client.do(http.MethodPost, "/v1/events", requestOptions{
			token: testTokenA, jsonBody: payload,
		})
		if status != http.StatusOK {
			t.Fatalf("idempotent POST /v1/events status = %d, want 200 (body %s)", status, body)
		}
		replayed := decodeBody[eventEnvelope](t, body)
		if replayed.Event.ID != createdEventID {
			t.Fatalf("idempotent event id = %q, want %q", replayed.Event.ID, createdEventID)
		}
	})

	t.Run("event log is namespace scoped", func(t *testing.T) {
		status, _, body := client.do(http.MethodGet, "/v1/events?limit=10", requestOptions{token: testTokenA})
		if status != http.StatusOK {
			t.Fatalf("GET /v1/events status = %d, want 200 (body %s)", status, body)
		}
		eventsA := decodeBody[eventsEnvelope](t, body)
		if len(eventsA.Events) == 0 {
			t.Fatal("agent A memory event list is empty")
		}
		seqsA := make(map[int64]bool, len(eventsA.Events))
		foundAtom := false
		for _, event := range eventsA.Events {
			if event.NamespaceID != "ns-a" || event.ActorAgent != "agent-a" {
				t.Fatalf("agent A event list leaked owner (%q, %q)", event.NamespaceID, event.ActorAgent)
			}
			seqsA[event.Seq] = true
			if event.AtomID == "atom-a-1" && event.Type == "created" {
				foundAtom = true
			}
		}
		if !foundAtom {
			t.Fatalf("agent A event list is missing the atom-a-1 created event: %#v", eventsA.Events)
		}

		status, _, body = client.do(http.MethodGet, "/v1/events?atom_id=atom-a-1&limit=10", requestOptions{token: testTokenA})
		if status != http.StatusOK {
			t.Fatalf("filtered GET /v1/events status = %d, want 200 (body %s)", status, body)
		}
		for _, event := range decodeBody[eventsEnvelope](t, body).Events {
			if event.AtomID != "atom-a-1" {
				t.Fatalf("atom_id filter returned event for %q", event.AtomID)
			}
		}

		status, _, body = client.do(http.MethodGet, "/v1/events?limit=10", requestOptions{token: testTokenB})
		if status != http.StatusOK {
			t.Fatalf("agent B GET /v1/events status = %d, want 200 (body %s)", status, body)
		}
		eventsB := decodeBody[eventsEnvelope](t, body)
		for _, event := range eventsB.Events {
			if event.NamespaceID != "ns-b" || event.ActorAgent != "agent-b" {
				t.Fatalf("agent B event list leaked owner (%q, %q)", event.NamespaceID, event.ActorAgent)
			}
			if seqsA[event.Seq] {
				t.Fatalf("agent B event list leaked agent A sequence %d", event.Seq)
			}
		}
	})

	t.Run("actor spoof is rejected before writes", func(t *testing.T) {
		status, headers, body := client.do(http.MethodPost, "/v1/events", requestOptions{
			token: testTokenA,
			jsonBody: map[string]any{
				"content":         "Spoofed body actor write attempt.",
				"idempotency_key": "event-spoof-body",
				"actor":           "agent-b",
			},
		})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "actor_mismatch")

		// A later legitimate write with the same idempotency key must create a
		// brand new row; a 200 would prove the spoofed request persisted it.
		status, _, body = client.do(http.MethodPost, "/v1/events", requestOptions{
			token: testTokenA,
			jsonBody: map[string]any{
				"content":         "Legitimate body after spoof.",
				"idempotency_key": "event-spoof-body",
			},
		})
		if status != http.StatusCreated {
			t.Fatalf("legitimate write after body spoof status = %d, want 201 (body %s)", status, body)
		}

		status, headers, body = client.do(http.MethodPost, "/v1/events", requestOptions{
			token: testTokenA,
			jsonBody: map[string]any{
				"content":         "Spoofed header actor write attempt.",
				"idempotency_key": "event-spoof-header",
			},
			headers: map[string]string{"X-Agent-ID": "agent-b"},
		})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "actor_mismatch")

		status, _, body = client.do(http.MethodPost, "/v1/events", requestOptions{
			token: testTokenA,
			jsonBody: map[string]any{
				"content":         "Legitimate write after header spoof.",
				"idempotency_key": "event-spoof-header",
			},
		})
		if status != http.StatusCreated {
			t.Fatalf("legitimate write after header spoof status = %d, want 201 (body %s)", status, body)
		}

		status, headers, body = client.do(http.MethodGet, "/v1/events?actor=agent-b", requestOptions{token: testTokenA})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "actor_mismatch")
	})

	t.Run("atoms are namespace scoped", func(t *testing.T) {
		status, headers, body := client.do(http.MethodGet, "/v1/atoms?limit=20", requestOptions{token: testTokenA})
		if status != http.StatusOK {
			t.Fatalf("GET /v1/atoms status = %d, want 200 (body %s)", status, body)
		}
		atoms := decodeBody[atomsEnvelope](t, body)
		ids := atomIDs(atoms.Atoms)
		if !ids["atom-a-1"] || !ids["atom-a-2"] {
			t.Fatalf("agent A atom list = %v, want both namespace A atoms", ids)
		}
		if ids["atom-b-1"] {
			t.Fatalf("agent A atom list leaked atom-b-1: %v", ids)
		}

		status, _, body = client.do(http.MethodGet, "/v1/atoms/atom-a-1", requestOptions{token: testTokenA})
		if status != http.StatusOK {
			t.Fatalf("GET own atom status = %d, want 200 (body %s)", status, body)
		}
		if got := decodeBody[atomEnvelope](t, body).Atom; got.ID != "atom-a-1" || got.NamespaceID != "ns-a" {
			t.Fatalf("GET own atom = %#v", got)
		}

		status, headers, body = client.do(http.MethodGet, "/v1/atoms/atom-b-1", requestOptions{token: testTokenA})
		requireAPIError(t, status, headers, body, http.StatusNotFound, "not_found")
		if strings.Contains(string(body), "ns-b") {
			t.Fatalf("cross-namespace 404 leaked namespace: %s", body)
		}

		status, headers, body = client.do(http.MethodPatch, "/v1/atoms/atom-b-1", requestOptions{
			token: testTokenA, jsonBody: map[string]any{"status": "deleted"},
		})
		requireAPIError(t, status, headers, body, http.StatusNotFound, "not_found")

		status, headers, body = client.do(http.MethodDelete, "/v1/atoms/atom-b-1", requestOptions{token: testTokenA})
		requireAPIError(t, status, headers, body, http.StatusNotFound, "not_found")

		status, _, body = client.do(http.MethodGet, "/v1/atoms/atom-b-1", requestOptions{token: testTokenB})
		if status != http.StatusOK {
			t.Fatalf("agent B GET own atom status = %d, want 200 (body %s)", status, body)
		}
		if got := decodeBody[atomEnvelope](t, body).Atom; got.Status != "active" {
			t.Fatalf("cross-namespace mutation changed atom-b-1 status to %q", got.Status)
		}
	})

	t.Run("search is scoped and explainable", func(t *testing.T) {
		status, headers, body := client.do(http.MethodPost, "/v1/search", requestOptions{
			token: testTokenA, jsonBody: map[string]any{"query": "cobalt"},
		})
		if status != http.StatusOK {
			t.Fatalf("POST /v1/search status = %d, want 200 (body %s)", status, body)
		}
		result := decodeBody[searchEnvelope](t, body)
		if len(result.Hits) == 0 {
			t.Fatal("search returned no hits for the scoped atom")
		}
		var hit *searchItem
		for i := range result.Hits {
			if result.Hits[i].ID == "atom-a-1" {
				hit = &result.Hits[i]
				break
			}
		}
		if hit == nil {
			t.Fatalf("search hits do not contain atom-a-1: %#v", result.Hits)
		}
		if hit.Text == "" || hit.Score <= 0 {
			t.Fatalf("search hit missing text/score: %#v", hit)
		}
		if hit.Fusion.FTSRank < 1 || hit.Fusion.FTSContribution <= 0 {
			t.Fatalf("search hit missing fusion details: %#v", hit.Fusion)
		}
		if !hit.Decay.Neutral || hit.Decay.Multiplier != 1 {
			t.Fatalf("search hit decay = %#v, want neutral 1.0", hit.Decay)
		}

		status, _, body = client.do(http.MethodPost, "/v1/search", requestOptions{
			token: testTokenB, jsonBody: map[string]any{"query": "cobalt"},
		})
		if status != http.StatusOK {
			t.Fatalf("agent B search status = %d, want 200 (body %s)", status, body)
		}
		for _, other := range decodeBody[searchEnvelope](t, body).Hits {
			if other.ID == "atom-a-1" {
				t.Fatal("agent B search leaked atom-a-1")
			}
		}

		status, headers, body = client.do(http.MethodPost, "/v1/search", requestOptions{
			token: testTokenA, jsonBody: map[string]any{"query": "   "},
		})
		requireAPIError(t, status, headers, body, http.StatusBadRequest, "empty_query")
	})

	t.Run("lifecycle writes are scoped and validated", func(t *testing.T) {
		status, headers, body := client.do(http.MethodPatch, "/v1/atoms/atom-a-1", requestOptions{
			token: testTokenA, jsonBody: map[string]any{"status": "deleted"},
		})
		if status != http.StatusOK {
			t.Fatalf("PATCH own atom status = %d, want 200 (body %s)", status, body)
		}
		if got := decodeBody[atomEnvelope](t, body).Atom; got.Status != "deleted" || got.ID != "atom-a-1" {
			t.Fatalf("PATCH own atom returned %#v", got)
		}

		for name, payload := range map[string]map[string]any{
			"superseded": {"status": "superseded"},
			"unknown":    {"status": "bogus"},
			"missing":    {},
		} {
			t.Run("bad status "+name, func(t *testing.T) {
				status, headers, body := client.do(http.MethodPatch, "/v1/atoms/atom-a-1", requestOptions{
					token: testTokenA, jsonBody: payload,
				})
				requireAPIError(t, status, headers, body, http.StatusBadRequest, "invalid_status")
			})
		}

		status, headers, body = client.do(http.MethodPatch, "/v1/atoms/atom-a-1", requestOptions{
			token: testTokenA, jsonBody: map[string]any{"status": "active", "actor": "agent-b"},
		})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "actor_mismatch")

		status, headers, body = client.do(http.MethodDelete, "/v1/atoms/atom-a-2", requestOptions{
			token: testTokenA, headers: map[string]string{"X-Agent-ID": "agent-b"},
		})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "actor_mismatch")

		status, _, body = client.do(http.MethodGet, "/v1/atoms/atom-a-1", requestOptions{token: testTokenA})
		if status != http.StatusOK || decodeBody[atomEnvelope](t, body).Atom.Status != "deleted" {
			t.Fatalf("spoofed PATCH changed atom-a-1: status=%d body=%s", status, body)
		}

		status, _, body = client.do(http.MethodDelete, "/v1/atoms/atom-a-2", requestOptions{token: testTokenA})
		if status != http.StatusOK {
			t.Fatalf("DELETE own atom status = %d, want 200 (body %s)", status, body)
		}
		if got := decodeBody[atomEnvelope](t, body).Atom; got.Status != "deleted" || got.ID != "atom-a-2" {
			t.Fatalf("DELETE own atom returned %#v", got)
		}

		status, _, body = client.do(http.MethodGet, "/v1/atoms?include_inactive=true&limit=20", requestOptions{token: testTokenA})
		if status != http.StatusOK {
			t.Fatalf("GET inactive atoms status = %d, want 200 (body %s)", status, body)
		}
		inactive := decodeBody[atomsEnvelope](t, body)
		for _, id := range []string{"atom-a-1", "atom-a-2"} {
			found := false
			for _, atom := range inactive.Atoms {
				if atom.ID == id && atom.Status == "deleted" {
					found = true
				}
				if atom.ID == "atom-b-1" {
					t.Fatalf("inactive atom list leaked atom-b-1: %#v", inactive.Atoms)
				}
			}
			if !found {
				t.Fatalf("inactive atom list is missing deleted %q: %#v", id, inactive.Atoms)
			}
		}
	})

	t.Run("doctor reports integrity and counts", func(t *testing.T) {
		status, _, body := client.do(http.MethodGet, "/v1/doctor", requestOptions{token: testTokenA})
		if status != http.StatusOK {
			t.Fatalf("GET /v1/doctor status = %d, want 200 (body %s)", status, body)
		}
		doctor := decodeBody[doctorEnvelope](t, body)
		if doctor.Status != "ok" || doctor.Integrity != "ok" {
			t.Fatalf("doctor status/integrity = %q/%q, want ok/ok", doctor.Status, doctor.Integrity)
		}
		if doctor.SchemaVersion != store.SchemaVersion {
			t.Fatalf("doctor schema version = %d, want %d", doctor.SchemaVersion, store.SchemaVersion)
		}
		if doctor.Counts.Atoms < 3 || doctor.Counts.MemoryEvents < 1 {
			t.Fatalf("doctor counts = %#v, want atoms>=3 and events>=1", doctor.Counts)
		}
		if !strings.Contains(doctor.Warning, "plaintext") || doctor.EncryptionAtRest {
			t.Fatalf("doctor warning/encryption = %q/%t, want plaintext warning and false", doctor.Warning, doctor.EncryptionAtRest)
		}
	})

	var archive []byte
	t.Run("export streams a mem archive", func(t *testing.T) {
		status, headers, body := client.do(http.MethodPost, "/v1/export", requestOptions{token: testTokenA})
		if status != http.StatusOK {
			t.Fatalf("POST /v1/export status = %d, want 200 (body %s)", status, body)
		}
		if got := headers.Get("Content-Type"); !strings.Contains(got, "application/zip") {
			t.Fatalf("export content type = %q, want application/zip", got)
		}
		if got := headers.Get("Content-Disposition"); !strings.Contains(got, ".mem") {
			t.Fatalf("export content disposition = %q, want a .mem filename", got)
		}
		if len(body) == 0 || !bytes.HasPrefix(body, []byte("PK")) {
			t.Fatalf("export body is not a zip (len=%d)", len(body))
		}
		reader, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
		if err != nil {
			t.Fatalf("export zip: %v", err)
		}
		names := make(map[string]bool, len(reader.File))
		for _, file := range reader.File {
			names[file.Name] = true
		}
		if !names["manifest.json"] || !names["memory.db"] {
			t.Fatalf("export archive entries = %v, want manifest.json and memory.db", names)
		}
		archive = append([]byte(nil), body...)
	})

	t.Run("import forces replacement and reopens the store", func(t *testing.T) {
		status, _, body := client.do(http.MethodPost, "/v1/import?force=true", requestOptions{
			token: testTokenA, rawBody: archive, contentType: "application/zip",
		})
		if status != http.StatusOK {
			t.Fatalf("POST /v1/import status = %d, want 200 (body %s)", status, body)
		}
		imported := decodeBody[importEnvelope](t, body)
		if !imported.Imported || imported.SchemaVersion != store.SchemaVersion {
			t.Fatalf("import response = %#v", imported)
		}

		status, _, body = client.do(http.MethodGet, "/health", requestOptions{})
		if status != http.StatusOK {
			t.Fatalf("GET /health after import status = %d, want 200 (body %s)", status, body)
		}

		status, _, body = client.do(http.MethodGet, "/v1/atoms?include_inactive=true&limit=20", requestOptions{token: testTokenA})
		if status != http.StatusOK {
			t.Fatalf("GET /v1/atoms after import status = %d, want 200 (body %s)", status, body)
		}
		ids := atomIDs(decodeBody[atomsEnvelope](t, body).Atoms)
		if !ids["atom-a-1"] || !ids["atom-a-2"] {
			t.Fatalf("store after import is missing namespace A atoms: %v", ids)
		}
	})

	t.Run("invalid import fails cleanly and leaves the server alive", func(t *testing.T) {
		status, headers, body := client.do(http.MethodPost, "/v1/import?force=true", requestOptions{
			token: testTokenA, rawBody: []byte("this is not a .mem archive"), contentType: "application/zip",
		})
		requireAPIError(t, status, headers, body, http.StatusBadRequest, "invalid_archive")

		status, _, body = client.do(http.MethodGet, "/health", requestOptions{})
		if status != http.StatusOK {
			t.Fatalf("GET /health after failed import status = %d, want 200 (body %s)", status, body)
		}

		status, _, body = client.do(http.MethodGet, "/v1/atoms?include_inactive=true&limit=20", requestOptions{token: testTokenA})
		if status != http.StatusOK {
			t.Fatalf("GET /v1/atoms after failed import status = %d, want 200 (body %s)", status, body)
		}
	})
}

// ---------- fixture ----------

func openRESTStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "memory.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func seedRESTTenants(t *testing.T, st *store.Store) {
	t.Helper()
	ctx := context.Background()
	expiredAt := restTestNow.Add(-time.Hour)
	agents := []struct {
		id       string
		ns       string
		token    string
		expires  *time.Time
		disabled bool
	}{
		{"agent-a", "ns-a", testTokenA, nil, false},
		{"agent-b", "ns-b", testTokenB, nil, false},
		{"agent-expired", "ns-a", testTokenExpired, &expiredAt, false},
		{"agent-disabled", "ns-a", testTokenDisabled, nil, true},
	}

	err := st.WithWriteTx(ctx, func(tx *sql.Tx) error {
		now := restTestNow.UnixMicro()
		for _, ns := range []struct{ id, name string }{
			{"ns-a", "namespace a"},
			{"ns-b", "namespace b"},
		} {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO namespaces (id, name, created_at) VALUES (?, ?, ?)`,
				ns.id, ns.name, now); err != nil {
				return err
			}
		}
		for _, agent := range agents {
			var expires any
			if agent.expires != nil {
				expires = agent.expires.UnixMicro()
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO agents
				     (id, namespace_id, name, token_hash, token_expires_at, disabled, created_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?)`,
				agent.id, agent.ns, agent.id, tokenHash(agent.token), expires, boolInt(agent.disabled), now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed tenants: %v", err)
	}
}

func insertRESTAtom(t *testing.T, st *store.Store, id, namespaceID, ownerAgent, text string) {
	t.Helper()
	atom := domain.Atom{
		ID:          id,
		NamespaceID: namespaceID,
		OwnerAgent:  ownerAgent,
		Visibility:  domain.VisibilityPrivate,
		Kind:        domain.KindFact,
		Text:        text,
		Claim: domain.Claim{
			Subject:    domain.EntityRef{Name: "subject-" + id},
			Predicate:  "likes",
			Object:     domain.ClaimObject{Literal: text, LiteralType: domain.LiteralText},
			Qualifiers: map[string]string{},
			Polarity:   domain.PolarityPositive,
		},
		Evidence:   domain.Evidence{Span: text},
		Trust:      domain.TrustUser,
		Confidence: 0.5,
		Importance: 0.5,
		Status:     domain.StatusActive,
		RecordedAt: restTestNow,
	}
	if _, err := st.InsertAtom(context.Background(), atom); err != nil {
		t.Fatalf("insert atom %s: %v", id, err)
	}
}

func writeRESTRuntime(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "runtime.json")
	raw, err := json.Marshal(RuntimeConfig{
		Version: 1,
		Addr:    DefaultAddr,
		Agents: map[string]string{
			"agent-a": testRuntimeTokenA,
			"agent-b": testRuntimeTokenB,
		},
	})
	if err != nil {
		t.Fatalf("marshal runtime config: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write runtime config: %v", err)
	}
	return path
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

// ---------- HTTP client and assertions ----------

type restClient struct {
	t    *testing.T
	base string
	http *http.Client
}

type requestOptions struct {
	token       string
	jsonBody    any
	rawBody     []byte
	contentType string
	headers     map[string]string
}

func (c *restClient) do(method, path string, opts requestOptions) (int, http.Header, []byte) {
	c.t.Helper()

	var body io.Reader
	if opts.jsonBody != nil {
		encoded, err := json.Marshal(opts.jsonBody)
		if err != nil {
			c.t.Fatalf("marshal request body: %v", err)
		}
		body = bytes.NewReader(encoded)
	}
	if opts.rawBody != nil {
		body = bytes.NewReader(opts.rawBody)
	}

	request, err := http.NewRequest(method, c.base+path, body)
	if err != nil {
		c.t.Fatalf("new request %s %s: %v", method, path, err)
	}
	if opts.token != "" {
		request.Header.Set("Authorization", "Bearer "+opts.token)
	}
	if opts.jsonBody != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if opts.contentType != "" {
		request.Header.Set("Content-Type", opts.contentType)
	}
	for key, value := range opts.headers {
		request.Header.Set(key, value)
	}

	response, err := c.http.Do(request)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		c.t.Fatalf("read %s %s response: %v", method, path, err)
	}
	return response.StatusCode, response.Header.Clone(), data
}

func decodeBody[T any](t *testing.T, body []byte) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(body, &value); err != nil {
		t.Fatalf("decode response %q: %v", string(body), err)
	}
	return value
}

func requireAPIError(t *testing.T, status int, headers http.Header, body []byte, wantStatus int, wantCode string) {
	t.Helper()
	if status != wantStatus {
		t.Fatalf("status = %d, want %d (body %s)", status, wantStatus, body)
	}
	if got := headers.Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Fatalf("error content type = %q, want application/json", got)
	}
	envelope := decodeBody[errorEnvelope](t, body)
	if envelope.Error.Code != wantCode {
		t.Fatalf("error code = %q, want %q (body %s)", envelope.Error.Code, wantCode, body)
	}
	if strings.TrimSpace(envelope.Error.Message) == "" {
		t.Fatal("error message is empty")
	}

	lowered := strings.ToLower(envelope.Error.Message)
	for _, banned := range []string{
		"select ", "insert ", "update ", "delete from", "pragma", "sqlite", "sql:",
		"memory_atoms", "memory_events", "token_hash",
		testTokenA, testTokenB, testTokenExpired, testTokenDisabled,
	} {
		if strings.Contains(lowered, strings.ToLower(banned)) {
			t.Fatalf("error message leaks %q: %q", banned, envelope.Error.Message)
		}
	}
}

func atomIDs(atoms []atomItem) map[string]bool {
	ids := make(map[string]bool, len(atoms))
	for _, atom := range atoms {
		ids[atom.ID] = true
	}
	return ids
}

// ---------- response shapes ----------

type errorEnvelope struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type eventItem struct {
	ID             string `json:"id"`
	NamespaceID    string `json:"namespace_id"`
	AgentID        string `json:"agent_id"`
	Type           string `json:"type"`
	Content        string `json:"content"`
	IdempotencyKey string `json:"idempotency_key"`
	Trust          string `json:"trust"`
	RecordedAt     string `json:"recorded_at"`
}

type eventEnvelope struct {
	Event eventItem `json:"event"`
}

type memoryEventItem struct {
	Seq         int64  `json:"seq"`
	AtomID      string `json:"atom_id"`
	NamespaceID string `json:"namespace_id"`
	Type        string `json:"type"`
	ActorAgent  string `json:"actor_agent"`
}

type eventsEnvelope struct {
	Events []memoryEventItem `json:"events"`
}

type atomItem struct {
	ID          string `json:"id"`
	NamespaceID string `json:"namespace_id"`
	OwnerAgent  string `json:"owner_agent"`
	Status      string `json:"status"`
	Text        string `json:"text"`
}

type atomEnvelope struct {
	Atom atomItem `json:"atom"`
}

type atomsEnvelope struct {
	Atoms []atomItem `json:"atoms"`
}

type fusionItem struct {
	FTSRank            int     `json:"fts_rank"`
	EntityRank         int     `json:"entity_rank"`
	FTSContribution    float64 `json:"fts_contribution"`
	EntityContribution float64 `json:"entity_contribution"`
}

type decayItem struct {
	Days         float64 `json:"days"`
	HalfLifeDays float64 `json:"half_life_days"`
	Multiplier   float64 `json:"multiplier"`
	Neutral      bool    `json:"neutral"`
}

type searchItem struct {
	ID        string     `json:"id"`
	Text      string     `json:"text"`
	Score     float64    `json:"score"`
	BaseScore float64    `json:"base_score"`
	Fusion    fusionItem `json:"fusion"`
	Decay     decayItem  `json:"decay"`
}

type searchEnvelope struct {
	Hits []searchItem `json:"hits"`
}

type doctorEnvelope struct {
	Status           string `json:"status"`
	Integrity        string `json:"integrity"`
	SchemaVersion    int    `json:"schema_version"`
	Warning          string `json:"warning"`
	EncryptionAtRest bool   `json:"encryption_at_rest"`
	Counts           struct {
		Atoms        int64 `json:"atoms"`
		ActiveAtoms  int64 `json:"active_atoms"`
		MemoryEvents int64 `json:"memory_events"`
	} `json:"counts"`
}

type importEnvelope struct {
	Imported      bool             `json:"imported"`
	SchemaVersion int              `json:"schema_version"`
	Counts        map[string]int64 `json:"counts"`
}

// TestPruneOptions covers POST /v1/prune in both its historical empty-body form
// and the optional retention body. It asserts that an empty body still expires
// due/TTL rows, that --max-atoms and --purge-after are honored, and that a
// purged deleted atom keeps its row while losing its sensitive content.
func TestPruneOptions(t *testing.T) {
	st := openRESTStore(t)
	seedRESTTenants(t, st)
	pruneNow := restTestNow.Add(90 * 24 * time.Hour)

	runtimePath := writeRESTRuntime(t)
	server, err := New(st, Config{
		RuntimePath: runtimePath,
		Tokens:      map[string]string{"agent-a": testTokenA},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	server.now = func() time.Time { return pruneNow }
	t.Cleanup(func() { _ = server.Close() })
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)
	client := &restClient{t: t, base: ts.URL, http: &http.Client{Timeout: 30 * time.Second}}

	for i := 0; i < 3; i++ {
		insertRESTAtom(t, st, "atom-prune-old-"+string(rune('a'+i)), "ns-a", "agent-a",
			"old retention atom "+string(rune('a'+i)))
	}
	const purgedID = "atom-prune-purged"
	insertRESTAtom(t, st, purgedID, "ns-a", "agent-a", "SENSITIVE-TOKEN retained in a deleted atom")
	if err := st.WithWriteTx(context.Background(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(context.Background(),
			`UPDATE memory_atoms SET expires_at = ? WHERE id LIKE 'atom-prune-old-%'`,
			pruneNow.Add(-time.Hour).UnixMicro()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(context.Background(),
			`UPDATE memory_atoms SET status = 'deleted', updated_at = ? WHERE id = ?`,
			pruneNow.Add(-40*24*time.Hour).UnixMicro(), purgedID); err != nil {
			return err
		}
		for _, job := range []struct{ id, status string }{
			{"prune-job-done", "done"},
			{"prune-job-pending", "pending"},
		} {
			if _, err := tx.ExecContext(context.Background(),
				`INSERT INTO jobs (id, namespace_id, kind, status, payload, attempts, max_attempts,
				                   last_error, created_at, updated_at)
				 VALUES (?, 'ns-a', 'expire', ?, '{}', 0, 3, '', ?, ?)`,
				job.id, job.status,
				pruneNow.Add(-40*24*time.Hour).UnixMicro(), pruneNow.Add(-40*24*time.Hour).UnixMicro()); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed prune rows: %v", err)
	}

	status, _, body := client.do(http.MethodPost, "/v1/prune", requestOptions{token: testTokenA})
	if status != http.StatusOK {
		t.Fatalf("empty-body prune status = %d, want 200 (body %s)", status, body)
	}
	empty := decodeBody[pruneResponse](t, body)
	if empty.Expired != 3 {
		t.Fatalf("empty-body prune expired = %d, want 3", empty.Expired)
	}
	if empty.Atoms == nil || empty.PurgedAtoms == nil {
		t.Fatal("prune response atom slices must be non-nil")
	}
	if empty.Purged != 0 || empty.JobsDeleted != 1 {
		t.Fatalf("empty-body prune purged=%d jobs=%d, want 0/1", empty.Purged, empty.JobsDeleted)
	}

	for i := 0; i < 3; i++ {
		id := "atom-prune-max-" + string(rune('a'+i))
		insertRESTAtom(t, st, id, "ns-a", "agent-a", "max-atoms retention atom "+string(rune('a'+i)))
		if err := st.WithWriteTx(context.Background(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(context.Background(),
				`UPDATE memory_atoms SET recorded_at = ? WHERE id = ?`,
				pruneNow.Add(-time.Duration(10-i)*24*time.Hour).UnixMicro(), id)
			return err
		}); err != nil {
			t.Fatalf("age max-atoms atom %s: %v", id, err)
		}
	}
	status, _, body = client.do(http.MethodPost, "/v1/prune", requestOptions{
		token: testTokenA, jsonBody: map[string]any{"max_atoms": 2},
	})
	if status != http.StatusOK {
		t.Fatalf("max-atoms prune status = %d, want 200 (body %s)", status, body)
	}
	capped := decodeBody[pruneResponse](t, body)
	if capped.Expired != 1 || len(capped.Atoms) != 1 || capped.Atoms[0] != "atom-prune-max-a" {
		t.Fatalf("max-atoms prune = expired %d atoms %v, want atom-prune-max-a", capped.Expired, capped.Atoms)
	}

	status, _, body = client.do(http.MethodPost, "/v1/prune", requestOptions{
		token: testTokenA, jsonBody: map[string]any{"purge_after": 30},
	})
	if status != http.StatusOK {
		t.Fatalf("purge prune status = %d, want 200 (body %s)", status, body)
	}
	purged := decodeBody[pruneResponse](t, body)
	if purged.Purged != 1 || len(purged.PurgedAtoms) != 1 || purged.PurgedAtoms[0] != purgedID {
		t.Fatalf("purge prune = purged %d atoms %v, want %s", purged.Purged, purged.PurgedAtoms, purgedID)
	}
	atom, err := st.GetAtom(context.Background(), purgedID)
	if err != nil {
		t.Fatalf("GetAtom after purge: %v", err)
	}
	if atom.Status != domain.StatusDeleted || strings.Contains(atom.Text, "SENSITIVE-TOKEN") {
		t.Fatalf("purged atom status=%s text=%q, want deleted with scrubbed text", atom.Status, atom.Text)
	}

	status, headers, body := client.do(http.MethodPost, "/v1/prune", requestOptions{
		token: testTokenA, rawBody: []byte(`{"days":-1}`), contentType: "application/json",
	})
	requireAPIError(t, status, headers, body, http.StatusBadRequest, "invalid_request")
}
