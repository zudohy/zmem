package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestExtractParsesAndFilters(t *testing.T) {
	var received string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		received = body.Messages[len(body.Messages)-1].Content
		content := `{
  "entities": [
    {"name": "memory-core", "type": "project", "summary": "本地记忆系统"},
    {"name": "SQLite", "type": "tool"}
  ],
  "edges": [
    {"source": "memory-core", "target": "SQLite", "relation": "USES", "fact": "memory-core 使用 SQLite", "confidence": 0.9}
  ],
  "atoms": [
    {"text": "memory-core 使用 SQLite", "kind": "fact", "subject": "memory-core", "predicate": "uses", "object": "SQLite", "source_span": "memory-core 使用 SQLite", "confidence": 0.9, "importance": 0.8},
    {"text": "伪造事实", "kind": "fact", "subject": "memory-core", "predicate": "uses", "object": "Redis", "source_span": "不存在于原文"}
  ]
}`
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": content}}},
		})
	}))
	defer server.Close()

	extractor := &Extractor{
		config: Config{BaseURL: server.URL, APIKey: "test", Model: "test", Timeout: time.Second},
		client: server.Client(),
	}
	result, err := extractor.Extract(context.Background(), "memory-core 使用 SQLite 作为本地存储")
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if !strings.Contains(received, "memory-core 使用 SQLite") {
		t.Errorf("prompt missing source: %s", received)
	}
	if len(result.Entities) != 2 {
		t.Fatalf("entities = %d, want 2", len(result.Entities))
	}
	if len(result.Edges) != 1 {
		t.Fatalf("edges = %d, want 1", len(result.Edges))
	}
	if len(result.Atoms) != 1 {
		t.Fatalf("atoms = %d, want 1 after evidence filtering", len(result.Atoms))
	}
	if result.Atoms[0].Object != "SQLite" {
		t.Errorf("atom object = %q", result.Atoms[0].Object)
	}
}

func TestExtractHTTPError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"message":"unauthorized"}}`, http.StatusUnauthorized)
	}))
	defer server.Close()
	extractor := &Extractor{
		config: Config{BaseURL: server.URL, APIKey: "bad", Model: "test", Timeout: time.Second},
		client: server.Client(),
	}
	if _, err := extractor.Extract(context.Background(), "text"); err == nil {
		t.Fatal("Extract error = nil, want HTTP error")
	}
}

func TestStripCodeFence(t *testing.T) {
	if got := stripCodeFence("```json\n{\"atoms\":[]}\n```"); got != `{"atoms":[]}` {
		t.Errorf("stripCodeFence = %q", got)
	}
}
