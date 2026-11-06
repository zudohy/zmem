package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"memory-core/internal/domain"
)

const (
	visibilityTokenA = "task43-visibility-token-agent-a"
	visibilityTokenB = "task43-visibility-token-agent-b"
	visibilityTokenC = "task43-visibility-token-agent-c"

	visibilityNamespaceID = "ns-visibility"
	visibilityAgentAID    = "visibility-agent-a"
	visibilityAgentBID    = "visibility-agent-b"
)

type visibilityAtomSummary struct {
	ID         string `json:"id"`
	Visibility string `json:"visibility"`
}

type visibilityCreateEnvelope struct {
	SourceEventID string                  `json:"source_event_id"`
	Created       bool                    `json:"created"`
	Atoms         []visibilityAtomSummary `json:"atoms"`
	Rejected      int                     `json:"rejected"`
}

type visibilityAtomItem struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	Visibility string `json:"visibility"`
}

type visibilityAtomEnvelope struct {
	Atom visibilityAtomItem `json:"atom"`
}

type visibilityAtomsEnvelope struct {
	Atoms []visibilityAtomItem `json:"atoms"`
}

type visibilityShareEnvelope struct {
	Share struct {
		ID string `json:"id"`
	} `json:"share"`
}

type visibilityRevokeEnvelope struct {
	Revoked bool   `json:"revoked"`
	ID      string `json:"id"`
}

// TestAtomVisibilityCreate proves the public write path honors the requested
// visibility: a private atom is invisible to same-namespace peers until a read
// share is granted, revocation takes it away again, the default stays
// namespace-visible, and an unknown value fails without creating an atom.
func TestAtomVisibilityCreate(t *testing.T) {
	now := time.Now().UTC()
	ctx := context.Background()
	st := openRESTStore(t)

	if _, err := st.CreateNamespace(ctx, domain.Namespace{
		ID:        visibilityNamespaceID,
		Name:      "visibility namespace",
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	for _, seeded := range []struct {
		id    string
		token string
	}{
		{visibilityAgentAID, visibilityTokenA},
		{visibilityAgentBID, visibilityTokenB},
		{"visibility-agent-c", visibilityTokenC},
	} {
		if _, err := st.CreateAgent(ctx, domain.Agent{
			ID:          seeded.id,
			NamespaceID: visibilityNamespaceID,
			Name:        seeded.id,
			TokenHash:   tokenHash(seeded.token),
			CreatedAt:   now,
		}); err != nil {
			t.Fatalf("create agent %s: %v", seeded.id, err)
		}
	}

	server, err := New(st, Config{Addr: DefaultAddr, OperatorAgent: visibilityAgentAID})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(func() { _ = server.Close() })
	client := &restClient{t: t, base: ts.URL, http: &http.Client{Timeout: 30 * time.Second}}

	createAtom := func(t *testing.T, token, content string, visibility any) (int, http.Header, []byte) {
		t.Helper()
		payload := map[string]any{"content": content, "type": "message"}
		if visibility != nil {
			payload["visibility"] = visibility
		}
		return client.do(http.MethodPost, "/v1/atoms", requestOptions{token: token, jsonBody: payload})
	}
	createdAtom := func(t *testing.T, body []byte) visibilityAtomSummary {
		t.Helper()
		created := decodeBody[visibilityCreateEnvelope](t, body)
		if !created.Created || created.SourceEventID == "" {
			t.Fatalf("create response = %#v, want a newly created source event", created)
		}
		if len(created.Atoms) == 0 {
			t.Fatalf("create response has no atoms: %s", body)
		}
		return created.Atoms[0]
	}
	getAtom := func(t *testing.T, token, atomID string) (int, http.Header, []byte) {
		t.Helper()
		return client.do(http.MethodGet, "/v1/atoms/"+atomID, requestOptions{token: token})
	}
	listAtomIDs := func(t *testing.T, token string) map[string]bool {
		t.Helper()
		status, _, body := client.do(http.MethodGet, "/v1/atoms?include_inactive=true&limit=100",
			requestOptions{token: token})
		if status != http.StatusOK {
			t.Fatalf("GET /v1/atoms status = %d (body %s)", status, body)
		}
		ids := make(map[string]bool)
		for _, atom := range decodeBody[visibilityAtomsEnvelope](t, body).Atoms {
			ids[atom.ID] = true
		}
		return ids
	}

	var privateAtomID string
	t.Run("private atom is owner only", func(t *testing.T) {
		status, _, body := createAtom(t, visibilityTokenA,
			"Alice keeps the cobalt lantern in the observatory.", "private")
		if status != http.StatusCreated {
			t.Fatalf("A private create status = %d, want 201 (body %s)", status, body)
		}
		created := createdAtom(t, body)
		if created.Visibility != string(domain.VisibilityPrivate) {
			t.Fatalf("created atom visibility = %q, want private", created.Visibility)
		}
		privateAtomID = created.ID

		status, _, body = getAtom(t, visibilityTokenA, privateAtomID)
		if status != http.StatusOK {
			t.Fatalf("A GET private atom status = %d (body %s)", status, body)
		}
		fetched := decodeBody[visibilityAtomEnvelope](t, body).Atom
		if fetched.Visibility != string(domain.VisibilityPrivate) || fetched.Status != string(domain.StatusActive) {
			t.Fatalf("A GET private atom = %#v", fetched)
		}

		for name, token := range map[string]string{
			"B": visibilityTokenB,
			"C": visibilityTokenC,
		} {
			status, headers, body := getAtom(t, token, privateAtomID)
			requireAPIError(t, status, headers, body, http.StatusForbidden, "forbidden")
			if name == "B" && listAtomIDs(t, token)[privateAtomID] {
				t.Fatalf("B list leaked the private atom")
			}
		}
	})

	var shareID string
	t.Run("read share grants B until revoked", func(t *testing.T) {
		status, _, body := client.do(http.MethodPost, "/v1/shares", requestOptions{
			token: visibilityTokenA,
			jsonBody: map[string]any{
				"atom_id":          privateAtomID,
				"granted_to_agent": visibilityAgentBID,
				"permission":       "read",
			},
		})
		if status != http.StatusCreated {
			t.Fatalf("A create read share status = %d, want 201 (body %s)", status, body)
		}
		share := decodeBody[visibilityShareEnvelope](t, body)
		if share.Share.ID == "" {
			t.Fatalf("created share id is empty: %s", body)
		}
		shareID = share.Share.ID

		status, _, body = getAtom(t, visibilityTokenB, privateAtomID)
		if status != http.StatusOK {
			t.Fatalf("B GET shared private atom status = %d (body %s)", status, body)
		}
		if got := decodeBody[visibilityAtomEnvelope](t, body).Atom.Visibility; got != string(domain.VisibilityPrivate) {
			t.Fatalf("B GET shared atom visibility = %q, want private", got)
		}
		if !listAtomIDs(t, visibilityTokenB)[privateAtomID] {
			t.Fatalf("B list is missing the shared private atom")
		}

		status, headers, body := getAtom(t, visibilityTokenC, privateAtomID)
		requireAPIError(t, status, headers, body, http.StatusForbidden, "forbidden")

		status, _, body = client.do(http.MethodDelete, "/v1/shares/"+shareID,
			requestOptions{token: visibilityTokenA})
		if status != http.StatusOK {
			t.Fatalf("A revoke share status = %d, want 200 (body %s)", status, body)
		}
		if revoked := decodeBody[visibilityRevokeEnvelope](t, body); !revoked.Revoked || revoked.ID != shareID {
			t.Fatalf("revoke response = %#v", revoked)
		}

		status, headers, body = getAtom(t, visibilityTokenB, privateAtomID)
		requireAPIError(t, status, headers, body, http.StatusForbidden, "forbidden")
		if listAtomIDs(t, visibilityTokenB)[privateAtomID] {
			t.Fatalf("B list kept the private atom after revoke")
		}
	})

	t.Run("default write stays namespace visible", func(t *testing.T) {
		status, _, body := createAtom(t, visibilityTokenA,
			"Alice prefers the amber compass for navigation.", nil)
		if status != http.StatusCreated {
			t.Fatalf("A default create status = %d, want 201 (body %s)", status, body)
		}
		created := createdAtom(t, body)
		if created.Visibility != string(domain.VisibilityNamespace) {
			t.Fatalf("created atom visibility = %q, want namespace", created.Visibility)
		}

		status, _, body = getAtom(t, visibilityTokenB, created.ID)
		if status != http.StatusOK {
			t.Fatalf("B GET default atom status = %d (body %s)", status, body)
		}
		if got := decodeBody[visibilityAtomEnvelope](t, body).Atom.Visibility; got != string(domain.VisibilityNamespace) {
			t.Fatalf("B GET default atom visibility = %q, want namespace", got)
		}
	})

	t.Run("unknown visibility is rejected without creating an atom", func(t *testing.T) {
		before := listAtomIDs(t, visibilityTokenA)

		status, headers, body := createAtom(t, visibilityTokenA,
			"Alice keeps an unclassified secret note.", "secret")
		requireAPIError(t, status, headers, body, http.StatusBadRequest, "invalid_request")

		after := listAtomIDs(t, visibilityTokenA)
		if len(after) != len(before) {
			t.Fatalf("atom count after invalid visibility = %d, want %d", len(after), len(before))
		}
		for id := range after {
			if !before[id] {
				t.Fatalf("invalid visibility created atom %s", id)
			}
		}
	})
}
