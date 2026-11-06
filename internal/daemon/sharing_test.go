package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"memory-core/internal/domain"
	"memory-core/internal/store"
)

const (
	sharingTokenA  = "sharing-token-agent-a"
	sharingTokenB  = "sharing-token-agent-b"
	sharingTokenC  = "sharing-token-agent-c"
	sharingTokenD  = "sharing-token-agent-d"
	sharingTokenE  = "sharing-token-agent-e"
	sharingTokenE2 = "sharing-token-agent-e-rotated"
)

// TestSharingAttribution covers namespace/agent/share CRUD, per-agent token
// authentication, visibility and share authorization, denial auditing, spoof
// rejection, and local attribution resolution.
func TestSharingAttribution(t *testing.T) {
	now := time.Now().UTC()
	st := openRESTStore(t)
	seedSharingTenants(t, st, now)
	seedSharingAtoms(t, st, now)

	server, err := New(st, Config{Addr: DefaultAddr, OperatorAgent: "share-agent-a"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(func() { _ = server.Close() })
	client := &restClient{t: t, base: ts.URL, http: &http.Client{Timeout: 30 * time.Second}}

	t.Run("local attribution", func(t *testing.T) {
		session := ResolveLocalActor(WithSessionActor(context.Background(), "share-agent-b", "ns-share-a"))
		if session.AgentID != "share-agent-b" || session.NamespaceID != "ns-share-a" || session.Attribution != AttributionSession {
			t.Fatalf("session actor = %#v", session)
		}
		metadata := ResolveLocalActor(WithSessionMetadata(context.Background(), "share-agent-c", "ns-share-a"))
		if metadata.AgentID != "share-agent-c" || metadata.Attribution != AttributionSession {
			t.Fatalf("metadata actor = %#v", metadata)
		}
		plain := ResolveLocalActor(context.Background())
		if plain.AgentID != MainAgentID || plain.Attribution != AttributionLocal || plain.NamespaceID != "" {
			t.Fatalf("plain actor = %#v", plain)
		}
	})

	t.Run("visibility matrix", func(t *testing.T) {
		status, headers, body := client.do(http.MethodGet, "/v1/atoms/sharing-atom-private", requestOptions{token: sharingTokenB})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "forbidden")
		requireDenyAudit(t, st, "sharing-atom-private", "share-agent-b", "visibility")
		deniedAtom, err := st.GetAtom(context.Background(), "sharing-atom-private")
		if err != nil {
			t.Fatalf("reload denied atom: %v", err)
		}
		if deniedAtom.AccessCount != 0 || deniedAtom.Status != domain.StatusActive {
			t.Fatalf("denial mutated atom: access_count=%d status=%s", deniedAtom.AccessCount, deniedAtom.Status)
		}

		for _, id := range []string{"sharing-atom-namespace", "sharing-atom-global"} {
			status, _, body := client.do(http.MethodGet, "/v1/atoms/"+id, requestOptions{token: sharingTokenB})
			if status != http.StatusOK {
				t.Fatalf("B GET %s status = %d (body %s)", id, status, body)
			}
		}

		status, headers, body = client.do(http.MethodGet, "/v1/atoms/sharing-atom-private", requestOptions{token: sharingTokenC})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "forbidden")
		status, _, body = client.do(http.MethodGet, "/v1/atoms/sharing-atom-namespace", requestOptions{token: sharingTokenC})
		if status != http.StatusOK {
			t.Fatalf("C GET namespace atom status = %d (body %s)", status, body)
		}

		status, headers, body = client.do(http.MethodGet, "/v1/atoms/sharing-atom-namespace", requestOptions{token: sharingTokenD})
		requireAPIError(t, status, headers, body, http.StatusNotFound, "not_found")
		status, _, body = client.do(http.MethodGet, "/v1/atoms/sharing-atom-private", requestOptions{token: sharingTokenD})
		if status != http.StatusNotFound {
			t.Fatalf("D GET private cross-namespace status = %d (body %s)", status, body)
		}
		status, _, body = client.do(http.MethodGet, "/v1/atoms/sharing-atom-global", requestOptions{token: sharingTokenD})
		if status != http.StatusOK {
			t.Fatalf("D GET global atom status = %d (body %s)", status, body)
		}

		bIDs := listAtomIDs(t, client, sharingTokenB, "/v1/atoms?limit=50")
		if bIDs["sharing-atom-private"] || !bIDs["sharing-atom-namespace"] || !bIDs["sharing-atom-global"] {
			t.Fatalf("B atom list = %v", bIDs)
		}
		dIDs := listAtomIDs(t, client, sharingTokenD, "/v1/atoms?limit=50")
		if !dIDs["sharing-atom-global"] || dIDs["sharing-atom-namespace"] || dIDs["sharing-atom-private"] {
			t.Fatalf("D atom list = %v", dIDs)
		}
	})

	var bShareID string
	t.Run("read share grants read only", func(t *testing.T) {
		status, _, body := client.do(http.MethodPost, "/v1/shares", requestOptions{
			token: sharingTokenA,
			jsonBody: map[string]any{
				"atom_id":          "sharing-atom-private",
				"granted_to_agent": "share-agent-b",
				"permission":       "read",
			},
		})
		if status != http.StatusCreated {
			t.Fatalf("A create read share status = %d (body %s)", status, body)
		}
		share := decodeBody[sharingShareEnvelope](t, body)
		if share.Share.ID == "" || share.Share.Permission != "read" || share.Share.GrantedByAgent != "share-agent-a" {
			t.Fatalf("created share = %#v", share.Share)
		}
		bShareID = share.Share.ID

		status, _, body = client.do(http.MethodGet, "/v1/atoms/sharing-atom-private", requestOptions{token: sharingTokenB})
		if status != http.StatusOK {
			t.Fatalf("B GET shared private atom status = %d (body %s)", status, body)
		}
		status, headers, body := client.do(http.MethodGet, "/v1/atoms/sharing-atom-private", requestOptions{token: sharingTokenC})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "forbidden")

		bIDs := listAtomIDs(t, client, sharingTokenB, "/v1/atoms?limit=50")
		if !bIDs["sharing-atom-private"] {
			t.Fatalf("B list after share = %v", bIDs)
		}
		if limited := listAtomIDs(t, client, sharingTokenB, "/v1/atoms?limit=1"); len(limited) != 1 {
			t.Fatalf("B limited list = %v, want exactly one readable atom", limited)
		}
		bHits := searchIDs(t, client, sharingTokenB, "cobalt")
		if !bHits["sharing-atom-private"] || !bHits["sharing-atom-namespace"] || !bHits["sharing-atom-global"] {
			t.Fatalf("B search after share = %v", bHits)
		}
		status, _, body = client.do(http.MethodPost, "/v1/search", requestOptions{
			token:    sharingTokenB,
			jsonBody: map[string]any{"query": "cobalt", "limit": 1},
		})
		if status != http.StatusOK || len(decodeBody[searchEnvelope](t, body).Hits) != 1 {
			t.Fatalf("B limited search status = %d body = %s", status, body)
		}

		status, headers, body = client.do(http.MethodPost, "/v1/shares", requestOptions{
			token: sharingTokenA,
			jsonBody: map[string]any{
				"atom_id":          "sharing-atom-private",
				"granted_to_agent": "share-agent-b",
				"permission":       "read",
			},
		})
		requireAPIError(t, status, headers, body, http.StatusConflict, "share_conflict")

		status, headers, body = client.do(http.MethodPost, "/v1/shares", requestOptions{
			token: sharingTokenA,
			jsonBody: map[string]any{
				"atom_id":          "sharing-atom-private",
				"granted_to_agent": "share-agent-b",
				"permission":       "admin",
			},
		})
		requireAPIError(t, status, headers, body, http.StatusBadRequest, "invalid_permission")

		status, _, body = client.do(http.MethodGet, "/v1/shares?atom_id=sharing-atom-private", requestOptions{token: sharingTokenA})
		if status != http.StatusOK {
			t.Fatalf("A list shares status = %d (body %s)", status, body)
		}
		if got := decodeBody[sharingSharesEnvelope](t, body); len(got.Shares) != 1 || got.Shares[0].ID != bShareID {
			t.Fatalf("A share list = %#v", got.Shares)
		}
		status, _, body = client.do(http.MethodGet, "/v1/shares?atom_id=sharing-atom-private", requestOptions{token: sharingTokenB})
		if status != http.StatusOK {
			t.Fatalf("B list shares status = %d (body %s)", status, body)
		}
		if got := decodeBody[sharingSharesEnvelope](t, body); len(got.Shares) != 1 || got.Shares[0].ID != bShareID {
			t.Fatalf("B share list = %#v", got.Shares)
		}
		status, _, body = client.do(http.MethodGet, "/v1/shares?atom_id=sharing-atom-private", requestOptions{token: sharingTokenD})
		if status != http.StatusOK || len(decodeBody[sharingSharesEnvelope](t, body).Shares) != 0 {
			t.Fatalf("D share list leaked: status=%d body=%s", status, body)
		}
	})

	t.Run("write share grants write only", func(t *testing.T) {
		status, _, body := client.do(http.MethodPost, "/v1/shares", requestOptions{
			token: sharingTokenA,
			jsonBody: map[string]any{
				"atom_id":          "sharing-atom-write",
				"granted_to_agent": "share-agent-c",
				"permission":       "write",
			},
		})
		if status != http.StatusCreated {
			t.Fatalf("A create write share status = %d (body %s)", status, body)
		}

		status, _, body = client.do(http.MethodPatch, "/v1/atoms/sharing-atom-write", requestOptions{
			token:    sharingTokenC,
			jsonBody: map[string]any{"status": "deleted"},
		})
		if status != http.StatusOK {
			t.Fatalf("C PATCH write-shared atom status = %d (body %s)", status, body)
		}
		if got := decodeBody[atomEnvelope](t, body).Atom; got.Status != "deleted" {
			t.Fatalf("C PATCH returned %#v", got)
		}

		status, headers, body := client.do(http.MethodPatch, "/v1/atoms/sharing-atom-write", requestOptions{
			token:    sharingTokenB,
			jsonBody: map[string]any{"status": "active"},
		})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "forbidden")
		requireDenyAudit(t, st, "sharing-atom-write", "share-agent-b", "write_grant")

		cIDs := listAtomIDs(t, client, sharingTokenC, "/v1/atoms?limit=50")
		if cIDs["sharing-atom-private"] || !cIDs["sharing-atom-namespace"] || !cIDs["sharing-atom-global"] {
			t.Fatalf("C atom list = %v", cIDs)
		}
		cHits := searchIDs(t, client, sharingTokenC, "cobalt")
		if cHits["sharing-atom-private"] || !cHits["sharing-atom-namespace"] || !cHits["sharing-atom-global"] {
			t.Fatalf("C search hits = %v", cHits)
		}
	})

	t.Run("expired share grants nothing", func(t *testing.T) {
		expiredAt := now.Add(-time.Hour)
		status, _, body := client.do(http.MethodPost, "/v1/shares", requestOptions{
			token: sharingTokenA,
			jsonBody: map[string]any{
				"atom_id":          "sharing-atom-private",
				"granted_to_agent": "share-agent-c",
				"permission":       "read",
				"expires_at":       expiredAt.Format(time.RFC3339Nano),
			},
		})
		if status != http.StatusCreated {
			t.Fatalf("A create expired share status = %d (body %s)", status, body)
		}
		status, headers, body := client.do(http.MethodGet, "/v1/atoms/sharing-atom-private", requestOptions{token: sharingTokenC})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "forbidden")
	})

	t.Run("revoke removes read access", func(t *testing.T) {
		status, headers, body := client.do(http.MethodDelete, "/v1/shares/"+bShareID, requestOptions{token: sharingTokenB})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "forbidden")

		status, _, body = client.do(http.MethodDelete, "/v1/shares/"+bShareID, requestOptions{token: sharingTokenA})
		if status != http.StatusOK {
			t.Fatalf("A revoke share status = %d (body %s)", status, body)
		}
		status, headers, body = client.do(http.MethodGet, "/v1/atoms/sharing-atom-private", requestOptions{token: sharingTokenB})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "forbidden")
		bIDs := listAtomIDs(t, client, sharingTokenB, "/v1/atoms?limit=50")
		if bIDs["sharing-atom-private"] {
			t.Fatalf("B list after revoke = %v", bIDs)
		}
		bHits := searchIDs(t, client, sharingTokenB, "cobalt")
		if bHits["sharing-atom-private"] {
			t.Fatalf("B search after revoke = %v", bHits)
		}
	})

	t.Run("spoofed actor is denied and audited", func(t *testing.T) {
		status, headers, body := client.do(http.MethodPatch, "/v1/atoms/sharing-atom-namespace", requestOptions{
			token:    sharingTokenA,
			jsonBody: map[string]any{"status": "deleted", "actor": "share-agent-b"},
		})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "actor_mismatch")
		requireDenyAudit(t, st, "sharing-atom-namespace", "share-agent-a", "actor_spoof")

		status, headers, body = client.do(http.MethodPatch, "/v1/atoms/sharing-atom-namespace", requestOptions{
			token:    sharingTokenA,
			headers:  map[string]string{"X-Agent-ID": "share-agent-b"},
			jsonBody: map[string]any{"status": "deleted"},
		})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "actor_mismatch")

		status, headers, body = client.do(http.MethodGet, "/v1/atoms/sharing-atom-namespace?actor=share-agent-b", requestOptions{token: sharingTokenA})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "actor_mismatch")

		status, _, body = client.do(http.MethodGet, "/v1/atoms/sharing-atom-namespace", requestOptions{token: sharingTokenA})
		if status != http.StatusOK || decodeBody[atomEnvelope](t, body).Atom.Status != "active" {
			t.Fatalf("spoofed actor changed atom: status=%d body=%s", status, body)
		}
	})

	t.Run("agent CRUD", func(t *testing.T) {
		status, _, body := client.do(http.MethodPost, "/v1/agents", requestOptions{
			token: sharingTokenA,
			jsonBody: map[string]any{
				"id":    "share-agent-e",
				"name":  "agent-e",
				"token": sharingTokenE,
			},
		})
		if status != http.StatusCreated {
			t.Fatalf("create agent E status = %d (body %s)", status, body)
		}
		created := decodeBody[sharingAgentTokenEnvelope](t, body)
		if created.Token != sharingTokenE || created.Agent.ID != "share-agent-e" || created.Agent.NamespaceID != "ns-share-a" {
			t.Fatalf("created agent = %#v token=%q", created.Agent, created.Token)
		}
		if strings.Contains(string(body), "token_hash") {
			t.Fatalf("agent create response leaked token_hash: %s", body)
		}

		status, _, body = client.do(http.MethodGet, "/v1/atoms?limit=10", requestOptions{token: sharingTokenE})
		if status != http.StatusOK {
			t.Fatalf("agent E authenticate status = %d (body %s)", status, body)
		}

		status, _, body = client.do(http.MethodGet, "/v1/agents", requestOptions{token: sharingTokenA})
		if status != http.StatusOK {
			t.Fatalf("list agents status = %d (body %s)", status, body)
		}
		if strings.Contains(string(body), "token_hash") {
			t.Fatalf("agent list leaked token_hash: %s", body)
		}
		listed := decodeBody[sharingAgentsEnvelope](t, body)
		seenE, seenD := false, false
		for _, agent := range listed.Agents {
			if agent.ID == "share-agent-e" {
				seenE = true
			}
			if agent.ID == "share-agent-d" {
				seenD = true
			}
		}
		if !seenE || seenD {
			t.Fatalf("agent list = %#v", listed.Agents)
		}

		for _, request := range []struct {
			method string
			path   string
			body   any
		}{
			{http.MethodGet, "/v1/agents/share-agent-d", nil},
			{http.MethodPatch, "/v1/agents/share-agent-d", map[string]any{"name": "stolen"}},
			{http.MethodDelete, "/v1/agents/share-agent-d", nil},
		} {
			status, headers, body := client.do(request.method, request.path, requestOptions{token: sharingTokenA, jsonBody: request.body})
			requireAPIError(t, status, headers, body, http.StatusNotFound, "not_found")
		}

		status, headers, body := client.do(http.MethodPost, "/v1/agents", requestOptions{
			token:    sharingTokenA,
			jsonBody: map[string]any{"name": "cross-ns", "namespace_id": "ns-share-b"},
		})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "namespace_mismatch")

		status, headers, body = client.do(http.MethodPost, "/v1/agents", requestOptions{
			token:    sharingTokenA,
			jsonBody: map[string]any{"id": "share-agent-e-duplicate", "name": "agent-e", "token": "unique-other-token"},
		})
		requireAPIError(t, status, headers, body, http.StatusConflict, "agent_conflict")

		status, _, body = client.do(http.MethodPatch, "/v1/agents/share-agent-e", requestOptions{
			token:    sharingTokenA,
			jsonBody: map[string]any{"token": sharingTokenE2},
		})
		if status != http.StatusOK {
			t.Fatalf("rotate agent E token status = %d (body %s)", status, body)
		}
		if got := decodeBody[sharingAgentTokenEnvelope](t, body); got.Token != sharingTokenE2 {
			t.Fatalf("rotated token response = %#v", got)
		}
		status, headers, body = client.do(http.MethodGet, "/v1/atoms?limit=10", requestOptions{token: sharingTokenE})
		requireAPIError(t, status, headers, body, http.StatusUnauthorized, "unauthorized")
		status, _, body = client.do(http.MethodGet, "/v1/atoms?limit=10", requestOptions{token: sharingTokenE2})
		if status != http.StatusOK {
			t.Fatalf("rotated token authenticate status = %d (body %s)", status, body)
		}

		status, _, body = client.do(http.MethodPatch, "/v1/agents/share-agent-e", requestOptions{
			token:    sharingTokenA,
			jsonBody: map[string]any{"disabled": true},
		})
		if status != http.StatusOK {
			t.Fatalf("disable agent E status = %d (body %s)", status, body)
		}
		status, headers, body = client.do(http.MethodGet, "/v1/atoms?limit=10", requestOptions{token: sharingTokenE2})
		requireAPIError(t, status, headers, body, http.StatusUnauthorized, "unauthorized")

		status, _, body = client.do(http.MethodDelete, "/v1/agents/share-agent-e", requestOptions{token: sharingTokenA})
		if status != http.StatusOK {
			t.Fatalf("delete agent E status = %d (body %s)", status, body)
		}
	})

	t.Run("namespace CRUD", func(t *testing.T) {
		status, _, body := client.do(http.MethodPost, "/v1/namespaces", requestOptions{
			token:    sharingTokenA,
			jsonBody: map[string]any{"id": "ns-share-new", "name": "sharing new"},
		})
		if status != http.StatusCreated {
			t.Fatalf("create namespace status = %d (body %s)", status, body)
		}
		status, _, body = client.do(http.MethodGet, "/v1/namespaces", requestOptions{token: sharingTokenA})
		if status != http.StatusOK {
			t.Fatalf("list namespaces status = %d (body %s)", status, body)
		}
		foundNew := false
		for _, namespace := range decodeBody[sharingNamespacesEnvelope](t, body).Namespaces {
			if namespace.ID == "ns-share-new" {
				foundNew = true
			}
		}
		if !foundNew {
			t.Fatalf("namespace list is missing ns-share-new: %s", body)
		}
		status, _, body = client.do(http.MethodGet, "/v1/namespaces/ns-share-new", requestOptions{token: sharingTokenA})
		if status != http.StatusOK || decodeBody[sharingNamespaceEnvelope](t, body).Namespace.Name != "sharing new" {
			t.Fatalf("get namespace status = %d body = %s", status, body)
		}
		status, _, body = client.do(http.MethodPatch, "/v1/namespaces/ns-share-new", requestOptions{
			token:    sharingTokenA,
			jsonBody: map[string]any{"name": "sharing renamed"},
		})
		if status != http.StatusOK || decodeBody[sharingNamespaceEnvelope](t, body).Namespace.Name != "sharing renamed" {
			t.Fatalf("patch namespace status = %d body = %s", status, body)
		}
		status, _, body = client.do(http.MethodDelete, "/v1/namespaces/ns-share-new", requestOptions{token: sharingTokenA})
		if status != http.StatusOK {
			t.Fatalf("delete empty namespace status = %d (body %s)", status, body)
		}

		status, headers, body := client.do(http.MethodDelete, "/v1/namespaces/ns-share-a", requestOptions{token: sharingTokenA})
		requireAPIError(t, status, headers, body, http.StatusConflict, "namespace_not_empty")

		status, headers, body = client.do(http.MethodPost, "/v1/namespaces", requestOptions{
			token:    sharingTokenA,
			jsonBody: map[string]any{"id": "ns-share-a", "name": "duplicate"},
		})
		requireAPIError(t, status, headers, body, http.StatusConflict, "namespace_conflict")
	})
}

// ---------- fixtures ----------

func seedSharingTenants(t *testing.T, st *store.Store, now time.Time) {
	t.Helper()
	ctx := context.Background()
	for _, namespace := range []domain.Namespace{
		{ID: "ns-share-a", Name: "sharing namespace a", CreatedAt: now},
		{ID: "ns-share-b", Name: "sharing namespace b", CreatedAt: now},
	} {
		if _, err := st.CreateNamespace(ctx, namespace); err != nil {
			t.Fatalf("create namespace %s: %v", namespace.ID, err)
		}
	}
	agents := []struct {
		id, namespaceID, token string
	}{
		{"share-agent-a", "ns-share-a", sharingTokenA},
		{"share-agent-b", "ns-share-a", sharingTokenB},
		{"share-agent-c", "ns-share-a", sharingTokenC},
		{"share-agent-d", "ns-share-b", sharingTokenD},
	}
	for _, agent := range agents {
		if _, err := st.CreateAgent(ctx, domain.Agent{
			ID:          agent.id,
			NamespaceID: agent.namespaceID,
			Name:        agent.id,
			TokenHash:   tokenHash(agent.token),
			CreatedAt:   now,
		}); err != nil {
			t.Fatalf("create agent %s: %v", agent.id, err)
		}
	}
}

func seedSharingAtoms(t *testing.T, st *store.Store, now time.Time) {
	t.Helper()
	atoms := []struct {
		id         string
		visibility domain.Visibility
		text       string
	}{
		{"sharing-atom-private", domain.VisibilityPrivate, "cobalt private vault entry"},
		{"sharing-atom-namespace", domain.VisibilityNamespace, "cobalt namespace workshop entry"},
		{"sharing-atom-global", domain.VisibilityGlobal, "cobalt global observatory entry"},
		{"sharing-atom-write", domain.VisibilityPrivate, "cobalt writable ledger entry"},
	}
	for _, item := range atoms {
		atom := domain.Atom{
			ID:          item.id,
			NamespaceID: "ns-share-a",
			OwnerAgent:  "share-agent-a",
			Visibility:  item.visibility,
			Kind:        domain.KindFact,
			Text:        item.text,
			Claim: domain.Claim{
				Subject:    domain.EntityRef{Name: "subject-" + item.id},
				Predicate:  "likes",
				Object:     domain.ClaimObject{Literal: item.text, LiteralType: domain.LiteralText},
				Qualifiers: map[string]string{},
				Polarity:   domain.PolarityPositive,
			},
			Evidence:   domain.Evidence{Span: item.text},
			Trust:      domain.TrustUser,
			Confidence: 0.5,
			Importance: 0.5,
			Status:     domain.StatusActive,
			RecordedAt: now,
		}
		if _, err := st.InsertAtom(context.Background(), atom); err != nil {
			t.Fatalf("insert atom %s: %v", item.id, err)
		}
	}
}

// ---------- assertions ----------

func requireDenyAudit(t *testing.T, st *store.Store, atomID, actor, reason string) {
	t.Helper()
	events, err := st.ListEvents(context.Background(), store.EventFilter{
		AtomID: atomID,
		Type:   domain.MemoryEventAccessed,
	})
	if err != nil {
		t.Fatalf("list audit events for %s: %v", atomID, err)
	}
	for _, event := range events {
		if event.ActorAgent != actor {
			continue
		}
		decision, _ := event.Data["decision"].(string)
		gotReason, _ := event.Data["reason"].(string)
		if decision == "deny" && gotReason == reason {
			return
		}
	}
	t.Fatalf("missing deny audit for atom=%s actor=%s reason=%s in %#v", atomID, actor, reason, events)
}

func listAtomIDs(t *testing.T, client *restClient, token, path string) map[string]bool {
	t.Helper()
	status, _, body := client.do(http.MethodGet, path, requestOptions{token: token})
	if status != http.StatusOK {
		t.Fatalf("GET %s status = %d (body %s)", path, status, body)
	}
	return atomIDs(decodeBody[atomsEnvelope](t, body).Atoms)
}

func searchIDs(t *testing.T, client *restClient, token, query string) map[string]bool {
	t.Helper()
	status, _, body := client.do(http.MethodPost, "/v1/search", requestOptions{
		token:    token,
		jsonBody: map[string]any{"query": query, "limit": 50},
	})
	if status != http.StatusOK {
		t.Fatalf("POST /v1/search status = %d (body %s)", status, body)
	}
	hits := decodeBody[searchEnvelope](t, body).Hits
	ids := make(map[string]bool, len(hits))
	for _, hit := range hits {
		ids[hit.ID] = true
	}
	return ids
}

// ---------- response shapes ----------

type sharingNamespaceItem struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	CreatedAt string            `json:"created_at"`
	Metadata  map[string]string `json:"metadata"`
}

type sharingNamespaceEnvelope struct {
	Namespace sharingNamespaceItem `json:"namespace"`
}

type sharingNamespacesEnvelope struct {
	Namespaces []sharingNamespaceItem `json:"namespaces"`
}

type sharingAgentItem struct {
	ID             string `json:"id"`
	NamespaceID    string `json:"namespace_id"`
	Name           string `json:"name"`
	TokenExpiresAt string `json:"token_expires_at"`
	Disabled       bool   `json:"disabled"`
	CreatedAt      string `json:"created_at"`
}

type sharingAgentTokenEnvelope struct {
	Agent sharingAgentItem `json:"agent"`
	Token string           `json:"token"`
}

type sharingAgentsEnvelope struct {
	Agents []sharingAgentItem `json:"agents"`
}

type sharingShareItem struct {
	ID             string `json:"id"`
	NamespaceID    string `json:"namespace_id"`
	AtomID         string `json:"atom_id"`
	GrantedByAgent string `json:"granted_by_agent"`
	GrantedToAgent string `json:"granted_to_agent"`
	Permission     string `json:"permission"`
	CreatedAt      string `json:"created_at"`
	ExpiresAt      string `json:"expires_at"`
}

type sharingShareEnvelope struct {
	Share sharingShareItem `json:"share"`
}

type sharingSharesEnvelope struct {
	Shares []sharingShareItem `json:"shares"`
}
