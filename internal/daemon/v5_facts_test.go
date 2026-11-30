package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"zmem/internal/domain"
	"zmem/internal/llm"
	"zmem/internal/pipeline"
	"zmem/internal/store"
)

// stubStateLLMEnv wires the daemon under test to a local LLM stub whose
// extraction returns one fact_class=state atom with an importance above the
// state cap and no valid_from, so the commit path's capping and anchoring are
// observable.
func stubStateLLMEnv(t *testing.T) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		content := ""
		for _, message := range request.Messages {
			if idx := strings.LastIndex(message.Content, "SOURCE:\n"); idx >= 0 {
				content = strings.TrimRight(message.Content[idx+len("SOURCE:\n"):], "\r\n")
			}
		}
		extraction := map[string]any{
			"entities": []any{},
			"edges":    []any{},
			"atoms": []any{map[string]any{
				"text":        content,
				"kind":        "fact",
				"subject":     "user",
				"predicate":   "records",
				"object":      content,
				"source_span": content,
				"confidence":  0.8,
				"importance":  0.95,
				"fact_class":  "state",
			}},
		}
		payload, _ := json.Marshal(extraction)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message": map[string]string{"role": "assistant", "content": string(payload)},
			}},
		})
	}))
	t.Cleanup(server.Close)
	t.Setenv("MEMORY_LLM_BASE_URL", server.URL)
	t.Setenv("MEMORY_LLM_API_KEY", "stub-key")
	t.Setenv("MEMORY_LLM_MODEL", "stub-model")
	t.Setenv("MEMORY_LLM_ALWAYS", "true")
	t.Setenv("MEMORY_LLM_TIMEOUT_SECONDS", "10")
}

func TestV5FactClassOf(t *testing.T) {
	if got := factClassOf("state"); got != domain.FactClassState {
		t.Fatalf("factClassOf(state) = %q", got)
	}
	if got := factClassOf("State"); got != domain.FactClassState {
		t.Fatalf("factClassOf(State) = %q, want case-insensitive state", got)
	}
	for _, raw := range []string{"evergreen", "", "bogus"} {
		if got := factClassOf(raw); got != domain.FactClassEvergreen {
			t.Fatalf("factClassOf(%q) = %q, want evergreen", raw, got)
		}
	}
}

func TestV5StateAtomCommitAndDoctor(t *testing.T) {
	stubStateLLMEnv(t)
	now := time.Now().UTC()
	ctx := context.Background()
	st := openRESTStore(t)

	const ns = "ns-v5-state"
	if _, err := st.CreateNamespace(ctx, domain.Namespace{ID: ns, Name: ns, CreatedAt: now}); err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	const token = "v5-state-token"
	if _, err := st.CreateAgent(ctx, domain.Agent{
		ID:          "v5-agent",
		NamespaceID: ns,
		Name:        "v5-agent",
		TokenHash:   tokenHash(token),
		CreatedAt:   now,
	}); err != nil {
		t.Fatalf("create agent: %v", err)
	}

	server, err := New(st, Config{Addr: DefaultAddr, OperatorAgent: "v5-agent"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(func() { _ = server.Close() })
	client := &restClient{t: t, base: ts.URL, http: &http.Client{Timeout: 30 * time.Second}}

	status, _, body := client.do(http.MethodPost, "/v1/atoms", requestOptions{token: token, jsonBody: map[string]any{
		"content": "the schema version is 10",
		"type":    "message",
	}})
	if status != http.StatusCreated {
		t.Fatalf("POST /v1/atoms status = %d (body %s)", status, body)
	}
	var created struct {
		Atoms []struct {
			ID string `json:"id"`
		} `json:"atoms"`
	}
	if err := json.Unmarshal(body, &created); err != nil || len(created.Atoms) != 1 {
		t.Fatalf("created atoms = %s", body)
	}
	atomID := created.Atoms[0].ID

	atom, err := st.GetAtom(ctx, atomID)
	if err != nil {
		t.Fatalf("get atom: %v", err)
	}
	if atom.FactClass != domain.FactClassState {
		t.Fatalf("fact_class = %q, want state", atom.FactClass)
	}
	if atom.Importance > 0.69 {
		t.Fatalf("state importance = %v, want capped at 0.69", atom.Importance)
	}
	if atom.ValidFrom == nil {
		t.Fatal("state atom has no valid_from anchor")
	}
	if atom.VerifiedAt == nil {
		t.Fatal("state atom has no verified_at anchor")
	}

	status, _, body = client.do(http.MethodGet, "/v1/doctor", requestOptions{token: token})
	if status != http.StatusOK {
		t.Fatalf("GET /v1/doctor status = %d", status)
	}
	var doctor struct {
		Counts map[string]int64 `json:"counts"`
	}
	if err := json.Unmarshal(body, &doctor); err != nil {
		t.Fatalf("decode doctor: %v", err)
	}
	if doctor.Counts["state_atoms"] < 1 {
		t.Fatalf("doctor state_atoms = %d (body %s)", doctor.Counts["state_atoms"], body)
	}

	status, _, body = client.do(http.MethodPost, "/v1/classify", requestOptions{token: token})
	if status != http.StatusOK {
		t.Fatalf("POST /v1/classify status = %d (body %s)", status, body)
	}
	var report ClassifyReport
	if err := json.Unmarshal(body, &report); err != nil {
		t.Fatalf("decode classify report: %v", err)
	}
	if report.Facts < 1 || report.States < 1 {
		t.Fatalf("classify report facts = %d states = %d (body %s)", report.Facts, report.States, body)
	}
}

// stubClassifyLLMEnv wires the daemon to a local LLM stub that answers
// classification requests with a fixed verdict per atom id, proving the LLM
// primary path overrides the regex fallback.
func stubClassifyLLMEnv(t *testing.T, verdicts map[string]string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		content := ""
		for _, message := range request.Messages {
			if idx := strings.LastIndex(message.Content, "：\n"); idx >= 0 {
				content = message.Content[idx+3:]
			}
		}
		var items []llm.FactItem
		if err := json.Unmarshal([]byte(content), &items); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		out := make([]llm.FactClassification, 0, len(items))
		for _, item := range items {
			class := verdicts[item.ID]
			if class == "" {
				class = "evergreen"
			}
			out = append(out, llm.FactClassification{ID: item.ID, FactClass: class})
		}
		payload, _ := json.Marshal(out)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message": map[string]string{"role": "assistant", "content": string(payload)},
			}},
		})
	}))
	t.Cleanup(server.Close)
	t.Setenv("MEMORY_LLM_BASE_URL", server.URL)
	t.Setenv("MEMORY_LLM_API_KEY", "stub-key")
	t.Setenv("MEMORY_LLM_MODEL", "stub-model")
	t.Setenv("MEMORY_LLM_TIMEOUT_SECONDS", "10")
}

// TestV5ClassifyLLMPrimary proves the LLM classification is the primary path:
// the stub's verdicts override what the regex would produce.
func TestV5ClassifyLLMPrimary(t *testing.T) {
	ctx := context.Background()
	st := openRESTStore(t)
	const ns = "ns-v5-classify-llm"
	now := time.Now().UTC()
	if _, err := st.CreateNamespace(ctx, domain.Namespace{ID: ns, Name: ns, CreatedAt: now}); err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	if _, err := st.CreateAgent(ctx, domain.Agent{
		ID:          "agent-classify-llm",
		NamespaceID: ns,
		Name:        "agent-classify-llm",
		TokenHash:   tokenHash("classify-llm-token"),
		CreatedAt:   now,
	}); err != nil {
		t.Fatalf("create agent: %v", err)
	}

	// Atom whose text the regex would call "state" (contains "当前").
	stateByText := baseClassifyAtom(t, st, ns, "atom-classify-state", "当前端口是 7717")
	// Atom whose text the regex would call "evergreen" (no state keywords).
	evergreenByText := baseClassifyAtom(t, st, ns, "atom-classify-evergreen", "Alice keeps the cobalt lantern")

	// Stub verdicts intentionally INVERT the regex: state for evergreen-text,
	// evergreen for state-text.
	stubClassifyLLMEnv(t, map[string]string{
		stateByText.ID:     "evergreen",
		evergreenByText.ID: "state",
	})

	server, err := New(st, Config{Addr: DefaultAddr, OperatorAgent: "agent-classify-llm"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)
	client := &restClient{t: t, base: ts.URL, http: &http.Client{Timeout: 30 * time.Second}}

	status, _, body := client.do(http.MethodPost, "/v1/classify", requestOptions{token: "classify-llm-token"})
	if status != http.StatusOK {
		t.Fatalf("POST /v1/classify status = %d (body %s)", status, body)
	}
	var report ClassifyReport
	if err := json.Unmarshal(body, &report); err != nil {
		t.Fatalf("decode classify report: %v", err)
	}
	for _, item := range report.Items {
		want := "evergreen"
		if item.ID == evergreenByText.ID {
			want = "state"
		}
		if item.FactClass != want {
			t.Fatalf("classify %s = %q, want %q (LLM verdict should win over regex)", item.ID, item.FactClass, want)
		}
	}
}

func baseClassifyAtom(t *testing.T, st *store.Store, ns, id, text string) domain.Atom {
	t.Helper()
	ctx := context.Background()
	atom := domain.Atom{
		ID:          id,
		NamespaceID: ns,
		Visibility:  domain.VisibilityPrivate,
		Kind:        domain.KindFact,
		Text:        text,
		Claim: domain.Claim{
			Subject:   domain.EntityRef{Name: "classify-subject"},
			Predicate: "is",
			Object:    domain.ClaimObject{Literal: text, LiteralType: domain.LiteralText},
			Polarity:  domain.PolarityPositive,
		},
		Evidence:   domain.Evidence{Span: text},
		Trust:      domain.TrustUser,
		Confidence: 0.5,
		Importance: 0.5,
		Status:     domain.StatusActive,
		RecordedAt: time.Now().UTC(),
	}
	if _, err := st.InsertAtom(ctx, atom); err != nil {
		t.Fatalf("insert %s: %v", id, err)
	}
	return atom
}

// TestV5ConfirmEndpoint proves the user verification entry: POST /v1/confirm
// refreshes verified_at, records the verified audit event, and corroborates
// when the confirming agent differs from the atom's owner.
func TestV5ConfirmEndpoint(t *testing.T) {
	ctx := context.Background()
	stubStateLLMEnv(t)
	now := time.Now().UTC()
	st := openRESTStore(t)

	const ns = "ns-v5-confirm"
	if _, err := st.CreateNamespace(ctx, domain.Namespace{ID: ns, Name: ns, CreatedAt: now}); err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	const ownerToken = "v5-owner-token"
	const confirmerToken = "v5-confirmer-token"
	for _, agent := range []struct {
		id    string
		token string
	}{
		{"v5-owner", ownerToken},
		{"v5-confirmer", confirmerToken},
	} {
		if _, err := st.CreateAgent(ctx, domain.Agent{
			ID:          agent.id,
			NamespaceID: ns,
			Name:        agent.id,
			TokenHash:   tokenHash(agent.token),
			CreatedAt:   now,
		}); err != nil {
			t.Fatalf("create agent %s: %v", agent.id, err)
		}
	}

	server, err := New(st, Config{Addr: DefaultAddr, OperatorAgent: "v5-owner"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(func() { _ = server.Close() })
	client := &restClient{t: t, base: ts.URL, http: &http.Client{Timeout: 30 * time.Second}}

	status, _, body := client.do(http.MethodPost, "/v1/atoms", requestOptions{token: ownerToken, jsonBody: map[string]any{
		"content": "the schema version is 11",
		"type":    "message",
	}})
	if status != http.StatusCreated {
		t.Fatalf("POST /v1/atoms status = %d (body %s)", status, body)
	}
	var created struct {
		Atoms []struct {
			ID string `json:"id"`
		} `json:"atoms"`
	}
	if err := json.Unmarshal(body, &created); err != nil || len(created.Atoms) != 1 {
		t.Fatalf("created atoms = %s", body)
	}
	atomID := created.Atoms[0].ID

	status, _, body = client.do(http.MethodPost, "/v1/confirm", requestOptions{token: confirmerToken, jsonBody: map[string]any{
		"atom_id": atomID,
	}})
	if status != http.StatusOK {
		t.Fatalf("POST /v1/confirm status = %d (body %s)", status, body)
	}
	var confirmed struct {
		AtomID       string `json:"atom_id"`
		VerifiedAt   string `json:"verified_at"`
		Corroborated string `json:"corroborated_by"`
	}
	if err := json.Unmarshal(body, &confirmed); err != nil {
		t.Fatalf("decode confirm: %v", err)
	}
	if confirmed.AtomID != atomID || confirmed.VerifiedAt == "" {
		t.Fatalf("confirm response = %s", body)
	}
	if confirmed.Corroborated != "v5-confirmer" {
		t.Fatalf("corroborated_by = %q, want v5-confirmer", confirmed.Corroborated)
	}

	atom, err := st.GetAtom(ctx, atomID)
	if err != nil {
		t.Fatalf("reload atom: %v", err)
	}
	if atom.VerifiedAt == nil {
		t.Fatal("verified_at not refreshed by confirm")
	}

	status, _, body = client.do(http.MethodPost, "/v1/confirm", requestOptions{token: confirmerToken, jsonBody: map[string]any{
		"atom_id": "no-such-atom",
	}})
	if status != http.StatusNotFound {
		t.Fatalf("confirm missing atom status = %d, want 404 (body %s)", status, body)
	}
}

// TestV5IndependentCorroboration proves the dual-source verification entry:
// a re-assertion from a different session dedupes onto the existing state
// atom and refreshes verified_at with corroborated_by; a same-session
// restatement verifies nothing.
func TestV5IndependentCorroboration(t *testing.T) {
	ctx := context.Background()
	stubStateLLMEnv(t)
	now := time.Now().UTC()
	st := openRESTStore(t)

	const ns = "ns-v5-corr"
	if _, err := st.CreateNamespace(ctx, domain.Namespace{ID: ns, Name: ns, CreatedAt: now}); err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	if _, err := st.CreateAgent(ctx, domain.Agent{
		ID:          "v5-corr-agent",
		NamespaceID: ns,
		Name:        "v5-corr-agent",
		TokenHash:   tokenHash("v5-corr-token"),
		CreatedAt:   now,
	}); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	server, err := New(st, Config{Addr: DefaultAddr, OperatorAgent: "v5-corr-agent"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })

	agent := authenticatedAgent{ID: "v5-corr-agent", NamespaceID: ns}

	// First assertion: session A.
	firstEvent, _, err := pipeline_admissionIngest(ctx, st, ns, "v5-corr-agent", "session-a", "the schema version is 12")
	if err != nil {
		t.Fatalf("ingest first event: %v", err)
	}
	extraction := llm.Result{Atoms: []llm.Atom{{
		Text:       "the schema version is 12",
		Kind:       "fact",
		Subject:    "user",
		Predicate:  "records",
		Object:     "the schema version is 12",
		SourceSpan: "the schema version is 12",
		Confidence: 0.8,
		Importance: 0.5,
		FactClass:  "state",
	}}}
	committed, _, err := server.commitLLM(ctx, firstEvent, agent, domain.VisibilityNamespace, extraction)
	if err != nil {
		t.Fatalf("first commit: %v", err)
	}
	if len(committed) != 1 {
		t.Fatalf("first commit produced %d atoms, want 1", len(committed))
	}
	created := committed[0].Atom

	// Re-assertion from session B: dedup hit, cross-session, message type.
	secondEvent, _, err := pipeline_admissionIngest(ctx, st, ns, "v5-corr-agent", "session-b", "the schema version is 12")
	if err != nil {
		t.Fatalf("ingest second event: %v", err)
	}
	secondCommit, _, err := server.commitLLM(ctx, secondEvent, agent, domain.VisibilityNamespace, extraction)
	if err != nil {
		t.Fatalf("second commit: %v", err)
	}
	for i, result := range secondCommit {
		t.Logf("second commit result %d: id=%s deduped=%v superseded=%q", i, result.Atom.ID, result.Deduped, result.SupersededID)
	}
	corroborated, err := st.GetAtom(ctx, created.ID)
	if err != nil {
		t.Fatalf("reload corroborated atom: %v", err)
	}
	if corroborated.Claim.Qualifiers["corroborated_by"] != "session-b:v5-corr-agent" {
		t.Fatalf("corroborated_by = %q, want session-b:v5-corr-agent (cross-session re-assertion)", corroborated.Claim.Qualifiers["corroborated_by"])
	}
	if corroborated.VerifiedAt == nil || !corroborated.VerifiedAt.After(created.RecordedAt) {
		t.Fatalf("verified_at = %v, want refreshed after %v", corroborated.VerifiedAt, created.RecordedAt)
	}

	// Same-session restatement: no further verification write.
	thirdEvent, _, err := pipeline_admissionIngest(ctx, st, ns, "v5-corr-agent", "session-b", "the schema version is 12")
	if err != nil {
		t.Fatalf("ingest third event: %v", err)
	}
	_, _, err = server.commitLLM(ctx, thirdEvent, agent, domain.VisibilityNamespace, extraction)
	if err != nil {
		t.Fatalf("third commit: %v", err)
	}
	sameSession, err := st.GetAtom(ctx, created.ID)
	if err != nil {
		t.Fatalf("reload same-session atom: %v", err)
	}
	if !sameSession.VerifiedAt.Equal(*corroborated.VerifiedAt) {
		t.Fatalf("same-session restatement changed verified_at: %v vs %v", sameSession.VerifiedAt, corroborated.VerifiedAt)
	}
}

// pipeline_admissionIngest stores one message event carrying a session id.
func pipeline_admissionIngest(ctx context.Context, st *store.Store, namespace, agentID, sessionID, content string) (domain.SourceEvent, bool, error) {
	admission := &pipeline.Admission{Store: st}
	return admission.Ingest(ctx, pipeline.SourceEventInput{
		NamespaceID: namespace,
		AgentID:     agentID,
		Type:        domain.SourceMessage,
		Content:     content,
		SessionID:   sessionID,
	})
}
