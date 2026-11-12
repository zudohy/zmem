package security

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"memory-core/internal/domain"
)

// TestOfflineLocalFlow sets dead proxies and proves the loopback admission,
// search, read, and context path still succeeds. The transport mirrors NO_PROXY:
// loopback is direct, and any non-loopback host would go to the dead proxy.
func TestOfflineLocalFlow(t *testing.T) {
	const deadProxy = "http://127.0.0.1:1"
	t.Setenv("HTTP_PROXY", deadProxy)
	t.Setenv("HTTPS_PROXY", deadProxy)
	t.Setenv("ALL_PROXY", deadProxy)
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")

	st, ts := newSecurityServer(t)

	var proxied atomic.Int32
	transport := &http.Transport{
		Proxy: func(request *http.Request) (*url.URL, error) {
			switch strings.ToLower(request.URL.Hostname()) {
			case "127.0.0.1", "localhost", "::1":
				return nil, nil
			}
			proxied.Add(1)
			return url.Parse(deadProxy)
		},
	}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Timeout: 10 * time.Second, Transport: transport}

	status, body := securityRequest(t, client, http.MethodPost, ts.URL+"/v1/atoms", securityToken, map[string]any{
		"content": "Alice prefers the cobalt lantern for offline work",
		"type":    "message",
	})
	if status != http.StatusCreated {
		t.Fatalf("POST /v1/atoms status = %d, want 201 (body %s)", status, body)
	}
	var created struct {
		SourceEventID string `json:"source_event_id"`
		Created       bool   `json:"created"`
		Atoms         []struct {
			ID   string `json:"id"`
			Text string `json:"text"`
		} `json:"atoms"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatalf("decode atom create: %v", err)
	}
	if !created.Created || created.SourceEventID == "" || len(created.Atoms) != 0 {
		t.Fatalf("atom create response = %s", body)
	}
	content := "Alice prefers the cobalt lantern for offline work"
	stored, err := st.InsertAtom(context.Background(), domain.Atom{
		ID:          "offline-atom",
		RootID:      "offline-atom",
		Version:     1,
		NamespaceID: securityNamespaceID,
		OwnerAgent:  securityAgentID,
		Visibility:  domain.VisibilityNamespace,
		Kind:        domain.KindPreference,
		Text:        content,
		Claim: domain.Claim{
			Subject:   domain.EntityRef{Name: "Alice"},
			Predicate: "prefers",
			Object:    domain.ClaimObject{Literal: "cobalt lantern", LiteralType: domain.LiteralText},
			Polarity:  domain.PolarityPositive,
		},
		Evidence:   domain.Evidence{SourceEventID: created.SourceEventID, Span: content},
		Trust:      domain.TrustUser,
		Confidence: 0.8,
		Importance: 0.5,
		Status:     domain.StatusActive,
		RecordedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("insert offline atom: %v", err)
	}
	atomID := stored.ID

	status, body = securityRequest(t, client, http.MethodPost, ts.URL+"/v1/search", securityToken, map[string]any{
		"query": "cobalt",
		"limit": 10,
	})
	if status != http.StatusOK {
		t.Fatalf("POST /v1/search status = %d, want 200 (body %s)", status, body)
	}
	var search struct {
		Hits []struct {
			ID string `json:"id"`
		} `json:"hits"`
	}
	if err := json.Unmarshal(body, &search); err != nil {
		t.Fatalf("decode search: %v", err)
	}
	found := false
	for _, hit := range search.Hits {
		if hit.ID == atomID {
			found = true
		}
	}
	if !found {
		t.Fatalf("search did not return atom %s: %s", atomID, body)
	}

	status, body = securityRequest(t, client, http.MethodGet, ts.URL+"/v1/atoms/"+atomID, securityToken, nil)
	if status != http.StatusOK {
		t.Fatalf("GET atom status = %d, want 200 (body %s)", status, body)
	}
	var read struct {
		Atom struct {
			ID   string `json:"id"`
			Text string `json:"text"`
		} `json:"atom"`
	}
	if err := json.Unmarshal(body, &read); err != nil {
		t.Fatalf("decode atom read: %v", err)
	}
	if read.Atom.ID != atomID || !strings.Contains(read.Atom.Text, "cobalt") {
		t.Fatalf("read atom = %s", body)
	}

	status, body = securityRequest(t, client, http.MethodPost, ts.URL+"/v1/context", securityToken, map[string]any{
		"query": "cobalt",
	})
	if status != http.StatusOK {
		t.Fatalf("POST /v1/context status = %d, want 200 (body %s)", status, body)
	}
	var contextBlock struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(body, &contextBlock); err != nil {
		t.Fatalf("decode context: %v", err)
	}
	if !strings.Contains(contextBlock.Text, "## Memory Context") || !strings.Contains(contextBlock.Text, "cobalt") {
		t.Fatalf("context block = %s", body)
	}
	if got := proxied.Load(); got != 0 {
		t.Fatalf("%d request(s) were routed to the dead proxy", got)
	}
}
