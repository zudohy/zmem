package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"zmem/internal/domain"
)

func TestContextFallsBackWhenOversizedHitsAreDropped(t *testing.T) {
	st := openRESTStore(t)
	seedRESTTenants(t, st)
	insertContextTestAtom(t, st, "fallback-huge", "huge-unique-token "+strings.Repeat("x ", 1500),
		restTestNow.Add(-time.Hour))
	insertContextTestAtom(t, st, "fallback-match", "huge-unique-token narrowed result",
		restTestNow.Add(-30*time.Minute))
	for i := 0; i < 25; i++ {
		insertContextTestAtom(t, st, "fallback-small-"+string(rune('a'+i)),
			"fallback atom "+string(rune('a'+i)), restTestNow.Add(time.Duration(i)*time.Minute))
	}

	server, err := New(st, Config{
		RuntimePath: writeRESTRuntime(t),
		Tokens:      map[string]string{"agent-a": testTokenA},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(func() { _ = server.Close() })
	client := &restClient{t: t, base: ts.URL, http: &http.Client{Timeout: 30 * time.Second}}

	status, _, body := client.do(http.MethodPost, "/v1/context", requestOptions{
		token: testTokenA,
		jsonBody: map[string]any{
			"query":         "huge-unique-token",
			"fallback_core": true,
		},
	})
	if status != http.StatusOK {
		t.Fatalf("POST /v1/context status = %d, want 200 (body %s)", status, body)
	}
	assembled := decodeBody[contextEnvelope](t, body)
	if !strings.Contains(assembled.Text, "huge-unique-token narrowed result") {
		t.Fatalf("fallback context did not include the overlapping atom: %q", assembled.Text)
	}
	if strings.Contains(assembled.Text, "fallback atom ") {
		t.Fatalf("fallback context injected query-unrelated atoms: %q", assembled.Text)
	}
}

func insertContextTestAtom(t *testing.T, st interface {
	InsertAtom(context.Context, domain.Atom) (domain.Atom, error)
}, id, text string, recordedAt time.Time) {
	t.Helper()
	_, err := st.InsertAtom(context.Background(), domain.Atom{
		ID:          id,
		RootID:      id,
		Version:     1,
		NamespaceID: "ns-a",
		OwnerAgent:  "agent-a",
		Visibility:  domain.VisibilityNamespace,
		Kind:        domain.KindFact,
		Text:        text,
		Claim: domain.Claim{
			Subject:    domain.EntityRef{Name: "subject-" + id},
			Predicate:  "contains",
			Object:     domain.ClaimObject{Literal: text, LiteralType: domain.LiteralText},
			Qualifiers: map[string]string{},
			Polarity:   domain.PolarityPositive,
		},
		Evidence:   domain.Evidence{Span: text},
		Trust:      domain.TrustUser,
		Confidence: 0.5,
		Importance: 0.5,
		Status:     domain.StatusActive,
		RecordedAt: recordedAt,
	})
	if err != nil {
		t.Fatalf("insert atom %s: %v", id, err)
	}
}
