package daemon

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"memory-core/internal/store"
)

const (
	operatorMainToken    = "operator-main-token-4f1c2b7d"
	operatorSubToken     = "operator-sub-token-9a8e6c30"
	operatorSubTokenNext = "operator-sub-token-rotated-1d2e3f40"
	operatorSub2Token    = "operator-sub2-token-5d4c3b2a"
	operatorOtherToken   = "operator-other-token-8e7f6a5b"
	operatorCreatedToken = "operator-created-token-2b3c4d5e"
)

// TestOperatorBoundary proves the whole-store and tenancy administration
// boundary: only the configured operator may export/import the store, create
// or manage another agent, create namespaces, or touch another namespace.
func TestOperatorBoundary(t *testing.T) {
	st := openRESTStore(t)
	seedOperatorBoundaryStore(t, st)
	insertRESTAtom(t, st, "operator-private-atom", "ns-ops", "main", "cobalt operator private vault")
	insertRESTAtom(t, st, "operator-peer-atom", "ns-ops", "sub2", "cobalt peer private vault")

	server, err := New(st, Config{Addr: DefaultAddr})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if server.operatorAgent != MainAgentID {
		t.Fatalf("default operator = %q, want %q", server.operatorAgent, MainAgentID)
	}
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(func() { _ = server.Close() })
	client := &restClient{t: t, base: ts.URL, http: &http.Client{Timeout: 30 * time.Second}}

	subToken := operatorSubToken

	t.Run("subagent cannot export or import the whole store", func(t *testing.T) {
		status, headers, body := client.do(http.MethodPost, "/v1/export", requestOptions{token: subToken})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "forbidden")
		if bytes.HasPrefix(body, []byte("PK")) {
			t.Fatal("denied export returned an archive body")
		}

		status, headers, body = client.do(http.MethodPost, "/v1/import?force=true", requestOptions{
			token: subToken, rawBody: []byte("not a .mem archive"), contentType: "application/zip",
		})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "forbidden")

		status, headers, body = client.do(http.MethodPost, "/v1/export", requestOptions{token: operatorMainToken})
		if status != http.StatusOK {
			t.Fatalf("operator export status = %d, want 200 (body %s)", status, body)
		}
		archive := append([]byte(nil), body...)

		insertRESTAtom(t, st, "operator-post-export", "ns-ops", "main", "cobalt written after export")

		status, headers, body = client.do(http.MethodPost, "/v1/import?force=true", requestOptions{
			token: subToken, rawBody: archive, contentType: "application/zip",
		})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "forbidden")
		ids := listAtomIDs(t, client, operatorMainToken, "/v1/atoms?include_inactive=true&limit=50")
		if !ids["operator-post-export"] || !ids["operator-private-atom"] {
			t.Fatalf("denied subagent import replaced the store: %v", ids)
		}

		status, _, body = client.do(http.MethodPost, "/v1/import?force=true", requestOptions{
			token: operatorMainToken, rawBody: archive, contentType: "application/zip",
		})
		if status != http.StatusOK {
			t.Fatalf("operator import status = %d, want 200 (body %s)", status, body)
		}
		if imported := decodeBody[importEnvelope](t, body); !imported.Imported {
			t.Fatalf("operator import response = %#v", imported)
		}
		ids = listAtomIDs(t, client, operatorMainToken, "/v1/atoms?include_inactive=true&limit=50")
		if ids["operator-post-export"] {
			t.Fatalf("operator import did not replace the store: %v", ids)
		}
		if !ids["operator-private-atom"] {
			t.Fatalf("operator import lost the exported private atom: %v", ids)
		}
	})

	t.Run("subagent cannot manage another agent", func(t *testing.T) {
		denied := []struct {
			name   string
			method string
			path   string
			body   any
		}{
			{"rotate operator token", http.MethodPatch, "/v1/agents/main", map[string]any{"token": "stolen-operator-token"}},
			{"disable operator", http.MethodPatch, "/v1/agents/main", map[string]any{"disabled": true}},
			{"delete operator", http.MethodDelete, "/v1/agents/main", nil},
			{"rotate peer token", http.MethodPatch, "/v1/agents/sub2", map[string]any{"token": "stolen-peer-token"}},
			{"disable peer", http.MethodPatch, "/v1/agents/sub2", map[string]any{"disabled": true}},
			{"delete peer", http.MethodDelete, "/v1/agents/sub2", nil},
		}
		for _, tc := range denied {
			t.Run(tc.name, func(t *testing.T) {
				status, headers, body := client.do(tc.method, tc.path, requestOptions{token: subToken, jsonBody: tc.body})
				requireAPIError(t, status, headers, body, http.StatusForbidden, "forbidden")
			})
		}

		status, headers, body := client.do(http.MethodGet, "/v1/atoms/operator-private-atom", requestOptions{token: operatorMainToken})
		if status != http.StatusOK {
			t.Fatalf("operator token stopped working after denied rotation: status=%d body=%s", status, body)
		}
		status, headers, body = client.do(http.MethodGet, "/v1/atoms/operator-private-atom", requestOptions{token: subToken})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "forbidden")

		status, headers, body = client.do(http.MethodGet, "/v1/atoms?limit=10", requestOptions{token: operatorSub2Token})
		if status != http.StatusOK {
			t.Fatalf("peer token stopped working after denied management: status=%d body=%s", status, body)
		}
	})

	t.Run("agent rotates its own token", func(t *testing.T) {
		status, _, body := client.do(http.MethodPatch, "/v1/agents/sub", requestOptions{
			token: subToken, jsonBody: map[string]any{"token": operatorSubTokenNext},
		})
		if status != http.StatusOK {
			t.Fatalf("self token rotation status = %d, want 200 (body %s)", status, body)
		}
		if got := decodeBody[sharingAgentTokenEnvelope](t, body); got.Token != operatorSubTokenNext {
			t.Fatalf("self rotation response token = %q, want the issued token", got.Token)
		}

		status, headers, body := client.do(http.MethodGet, "/v1/atoms?limit=10", requestOptions{token: operatorSubToken})
		requireAPIError(t, status, headers, body, http.StatusUnauthorized, "unauthorized")
		status, _, body = client.do(http.MethodGet, "/v1/atoms?limit=10", requestOptions{token: operatorSubTokenNext})
		if status != http.StatusOK {
			t.Fatalf("rotated self token authenticate status = %d, want 200 (body %s)", status, body)
		}
		subToken = operatorSubTokenNext
	})

	t.Run("operator manages agents", func(t *testing.T) {
		status, headers, body := client.do(http.MethodPost, "/v1/agents", requestOptions{
			token: subToken, jsonBody: map[string]any{"id": "sub3", "name": "sub3", "token": operatorCreatedToken},
		})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "forbidden")

		status, _, body = client.do(http.MethodPost, "/v1/agents", requestOptions{
			token: operatorMainToken, jsonBody: map[string]any{"id": "sub3", "name": "sub3", "token": operatorCreatedToken},
		})
		if status != http.StatusCreated {
			t.Fatalf("operator create agent status = %d, want 201 (body %s)", status, body)
		}
		created := decodeBody[sharingAgentTokenEnvelope](t, body)
		if created.Agent.ID != "sub3" || created.Token != operatorCreatedToken {
			t.Fatalf("operator create response = %#v", created)
		}

		status, _, body = client.do(http.MethodPatch, "/v1/agents/sub3", requestOptions{
			token: operatorMainToken, jsonBody: map[string]any{"disabled": true},
		})
		if status != http.StatusOK {
			t.Fatalf("operator disable agent status = %d, want 200 (body %s)", status, body)
		}
		status, headers, body = client.do(http.MethodGet, "/v1/atoms?limit=10", requestOptions{token: operatorCreatedToken})
		requireAPIError(t, status, headers, body, http.StatusUnauthorized, "unauthorized")

		status, _, body = client.do(http.MethodDelete, "/v1/agents/sub3", requestOptions{token: operatorMainToken})
		if status != http.StatusOK {
			t.Fatalf("operator delete agent status = %d, want 200 (body %s)", status, body)
		}
		status, headers, body = client.do(http.MethodGet, "/v1/atoms?limit=10", requestOptions{token: operatorCreatedToken})
		requireAPIError(t, status, headers, body, http.StatusUnauthorized, "unauthorized")
	})

	t.Run("namespaces are operator scoped", func(t *testing.T) {
		status, _, body := client.do(http.MethodGet, "/v1/namespaces", requestOptions{token: subToken})
		if status != http.StatusOK {
			t.Fatalf("subagent list namespaces status = %d, want 200 (body %s)", status, body)
		}
		subNamespaces := decodeBody[sharingNamespacesEnvelope](t, body).Namespaces
		if len(subNamespaces) != 1 || subNamespaces[0].ID != "ns-ops" {
			t.Fatalf("subagent namespace list = %#v, want only ns-ops", subNamespaces)
		}

		status, _, body = client.do(http.MethodGet, "/v1/namespaces", requestOptions{token: operatorMainToken})
		if status != http.StatusOK {
			t.Fatalf("operator list namespaces status = %d, want 200 (body %s)", status, body)
		}
		seen := make(map[string]bool)
		for _, namespace := range decodeBody[sharingNamespacesEnvelope](t, body).Namespaces {
			seen[namespace.ID] = true
		}
		if !seen["ns-ops"] || !seen["ns-other"] {
			t.Fatalf("operator namespace list = %v, want both namespaces", seen)
		}

		for _, request := range []struct {
			name   string
			method string
			path   string
			body   any
		}{
			{"get another namespace", http.MethodGet, "/v1/namespaces/ns-other", nil},
			{"patch another namespace", http.MethodPatch, "/v1/namespaces/ns-other", map[string]any{"name": "stolen"}},
			{"delete another namespace", http.MethodDelete, "/v1/namespaces/ns-other", nil},
		} {
			t.Run(request.name, func(t *testing.T) {
				status, headers, body := client.do(request.method, request.path, requestOptions{token: subToken, jsonBody: request.body})
				requireAPIError(t, status, headers, body, http.StatusNotFound, "not_found")
			})
		}

		status, _, body = client.do(http.MethodGet, "/v1/namespaces/ns-other", requestOptions{token: operatorMainToken})
		if status != http.StatusOK {
			t.Fatalf("operator get another namespace status = %d, want 200 (body %s)", status, body)
		}
		if got := decodeBody[sharingNamespaceEnvelope](t, body).Namespace; got.Name != "operator other" {
			t.Fatalf("another namespace changed after denied writes: %#v", got)
		}

		status, _, body = client.do(http.MethodGet, "/v1/namespaces/ns-ops", requestOptions{token: subToken})
		if status != http.StatusOK {
			t.Fatalf("subagent get own namespace status = %d, want 200 (body %s)", status, body)
		}
		status, _, body = client.do(http.MethodPatch, "/v1/namespaces/ns-ops", requestOptions{
			token: subToken, jsonBody: map[string]any{"name": "ops renamed"},
		})
		if status != http.StatusOK {
			t.Fatalf("subagent patch own namespace status = %d, want 200 (body %s)", status, body)
		}
		if got := decodeBody[sharingNamespaceEnvelope](t, body).Namespace; got.Name != "ops renamed" {
			t.Fatalf("subagent patch own namespace response = %#v", got)
		}
		status, headers, body := client.do(http.MethodDelete, "/v1/namespaces/ns-ops", requestOptions{token: subToken})
		requireAPIError(t, status, headers, body, http.StatusConflict, "namespace_not_empty")

		status, headers, body = client.do(http.MethodPost, "/v1/namespaces", requestOptions{
			token: subToken, jsonBody: map[string]any{"id": "ns-sub-created", "name": "sub created"},
		})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "forbidden")

		status, _, body = client.do(http.MethodPost, "/v1/namespaces", requestOptions{
			token: operatorMainToken, jsonBody: map[string]any{"id": "ns-operator-created", "name": "operator created"},
		})
		if status != http.StatusCreated {
			t.Fatalf("operator create namespace status = %d, want 201 (body %s)", status, body)
		}
		status, _, body = client.do(http.MethodPatch, "/v1/namespaces/ns-operator-created", requestOptions{
			token: operatorMainToken, jsonBody: map[string]any{"name": "operator renamed"},
		})
		if status != http.StatusOK {
			t.Fatalf("operator patch namespace status = %d, want 200 (body %s)", status, body)
		}
		status, _, body = client.do(http.MethodDelete, "/v1/namespaces/ns-operator-created", requestOptions{token: operatorMainToken})
		if status != http.StatusOK {
			t.Fatalf("operator delete namespace status = %d, want 200 (body %s)", status, body)
		}
	})
}

func seedOperatorBoundaryStore(t *testing.T, st *store.Store) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	err := st.WithWriteTx(ctx, func(tx *sql.Tx) error {
		createdAt := now.UnixMicro()
		for _, namespace := range []struct{ id, name string }{
			{"ns-ops", "operator ops"},
			{"ns-other", "operator other"},
		} {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO namespaces (id, name, created_at) VALUES (?, ?, ?)`,
				namespace.id, namespace.name, createdAt); err != nil {
				return err
			}
		}
		for _, agent := range []struct{ id, namespaceID, token string }{
			{"main", "ns-ops", operatorMainToken},
			{"sub", "ns-ops", operatorSubToken},
			{"sub2", "ns-ops", operatorSub2Token},
			{"other", "ns-other", operatorOtherToken},
		} {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO agents
				     (id, namespace_id, name, token_hash, token_expires_at, disabled, created_at)
				 VALUES (?, ?, ?, ?, NULL, 0, ?)`,
				agent.id, agent.namespaceID, agent.id, tokenHash(agent.token), createdAt); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed operator boundary store: %v", err)
	}
}
