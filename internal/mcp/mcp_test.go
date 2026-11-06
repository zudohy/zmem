package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"memory-core/internal/mcp"
)

const testToken = "mcp-test-token-8f3c1d"

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type toolErrorBody struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	Status     int    `json:"status"`
	DaemonCode string `json:"daemonCode"`
}

type toolEnvelope struct {
	OK    bool            `json:"ok"`
	Data  json.RawMessage `json:"data"`
	Error *toolErrorBody  `json:"error"`
}

type recordedRequest struct {
	Method        string
	RequestURI    string
	Path          string
	EscapedPath   string
	Authorization string
	Body          []byte
}

type fakeDaemon struct {
	mu      sync.Mutex
	allowed map[string]bool
	calls   []recordedRequest
}

func newFakeDaemon(tokens ...string) *fakeDaemon {
	allowed := make(map[string]bool, len(tokens))
	for _, token := range tokens {
		allowed[token] = true
	}
	return &fakeDaemon{allowed: allowed}
}

func (f *fakeDaemon) handler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.calls = append(f.calls, recordedRequest{
		Method:        r.Method,
		RequestURI:    r.RequestURI,
		Path:          r.URL.Path,
		EscapedPath:   r.URL.EscapedPath(),
		Authorization: r.Header.Get("Authorization"),
		Body:          append([]byte(nil), body...),
	})
	f.mu.Unlock()

	if !f.allowed[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")] {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error": map[string]string{"code": "unauthorized", "message": "authentication required"},
		})
		return
	}

	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/atoms":
		var request map[string]any
		_ = json.Unmarshal(body, &request)
		text, _ := request["content"].(string)
		writeJSON(w, http.StatusCreated, map[string]any{
			"source_event_id": "evt-1",
			"created":         true,
			"atoms": []map[string]any{
				{"id": "atom-1", "text": text, "status": "active", "kind": "fact"},
			},
			"rejected": 0,
		})

	case r.Method == http.MethodPost && r.URL.Path == "/v1/search":
		writeJSON(w, http.StatusOK, map[string]any{
			"hits": []map[string]any{
				{"id": "atom-1", "text": "remember the cobalt lantern", "score": 0.91},
			},
		})

	case r.Method == http.MethodGet && r.URL.Path == "/v1/atoms":
		writeJSON(w, http.StatusOK, map[string]any{
			"atoms": []map[string]any{
				{"id": "atom-1", "text": "remember the cobalt lantern", "status": "active", "kind": "fact"},
				{"id": "atom-2", "text": "remember the amber compass", "status": "active", "kind": "fact"},
			},
		})

	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/atoms/"):
		id := strings.TrimPrefix(r.URL.Path, "/v1/atoms/")
		writeJSON(w, http.StatusOK, map[string]any{
			"atom": map[string]any{"id": id, "text": "stored " + id, "status": "active"},
		})

	case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/v1/atoms/"):
		id := strings.TrimPrefix(r.URL.Path, "/v1/atoms/")
		var request map[string]any
		_ = json.Unmarshal(body, &request)
		status, _ := request["status"].(string)
		writeJSON(w, http.StatusOK, map[string]any{
			"atom": map[string]any{"id": id, "text": "stored " + id, "status": status},
		})

	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/atoms/"):
		id := strings.TrimPrefix(r.URL.Path, "/v1/atoms/")
		writeJSON(w, http.StatusOK, map[string]any{
			"atom": map[string]any{"id": id, "text": "stored " + id, "status": "deleted"},
		})

	default:
		writeJSON(w, http.StatusNotFound, map[string]any{
			"error": map[string]string{"code": "not_found", "message": "endpoint not found"},
		})
	}
}

func (f *fakeDaemon) recorded() []recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedRequest(nil), f.calls...)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func TestTools(t *testing.T) {
	t.Run("json-rpc round trip for all six tools", func(t *testing.T) {
		daemon := newFakeDaemon(testToken)
		server := httptest.NewServer(http.HandlerFunc(daemon.handler))
		t.Cleanup(server.Close)

		home := t.TempDir()
		writeRuntime(t, home, strings.TrimPrefix(server.URL, "http://"), map[string]string{"main": testToken})

		input := strings.Join([]string{
			requestLine(t, 1, "initialize", map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]any{},
				"clientInfo":      map[string]any{"name": "test-client", "version": "1.0.0"},
			}),
			requestLine(t, nil, "notifications/initialized", nil),
			requestLine(t, 2, "initialize", map[string]any{"protocolVersion": "2025-03-26"}),
			requestLine(t, 3, "tools/list", nil),
			requestLine(t, 4, "tools/call", map[string]any{
				"name": "memory_add",
				"arguments": map[string]any{
					"content":         "remember the cobalt lantern",
					"type":            "message",
					"idempotency_key": "key-1",
					"metadata":        map[string]string{"source": "test"},
				},
			}),
			requestLine(t, 5, "tools/call", map[string]any{
				"name":      "memory_search",
				"arguments": map[string]any{"query": "cobalt", "limit": 5},
			}),
			requestLine(t, 6, "tools/call", map[string]any{
				"name":      "memory_get",
				"arguments": map[string]any{"id": "atom 1"},
			}),
			requestLine(t, 7, "tools/call", map[string]any{
				"name":      "memory_list",
				"arguments": map[string]any{"limit": 2, "include_inactive": true},
			}),
			requestLine(t, 8, "tools/call", map[string]any{
				"name":      "memory_update",
				"arguments": map[string]any{"id": "atom-1", "status": "deleted"},
			}),
			requestLine(t, 9, "tools/call", map[string]any{
				"name":      "memory_delete",
				"arguments": map[string]any{"id": "atom-1"},
			}),
		}, "")

		responses := runBridge(t, home, input)
		if len(responses) != 9 {
			t.Fatalf("response count = %d, want 9 (one per request with an id)", len(responses))
		}
		for index, want := range []string{"1", "2", "3", "4", "5", "6", "7", "8", "9"} {
			if got := string(responses[index].ID); got != want {
				t.Fatalf("response %d id = %s, want %s", index, got, want)
			}
		}

		first := decodeInitialize(t, responses[0])
		if first.ProtocolVersion != "2024-11-05" {
			t.Fatalf("initialize protocolVersion = %q, want echo 2024-11-05", first.ProtocolVersion)
		}
		if first.ServerInfo.Name == "" || first.ServerInfo.Version == "" {
			t.Fatalf("initialize serverInfo = %#v, want name and version", first.ServerInfo)
		}

		second := decodeInitialize(t, responses[1])
		if second.ProtocolVersion != "2025-03-26" {
			t.Fatalf("initialize protocolVersion = %q, want echo 2025-03-26", second.ProtocolVersion)
		}

		requireSixTools(t, responses[2])

		add := decodeToolResult(t, responses[3])
		if add.IsError || !add.Envelope.OK {
			t.Fatalf("memory_add result = %#v", add)
		}
		var added struct {
			Atoms []struct {
				ID   string `json:"id"`
				Text string `json:"text"`
			} `json:"atoms"`
		}
		decodeData(t, add.Envelope.Data, &added)
		if len(added.Atoms) != 1 || added.Atoms[0].ID != "atom-1" {
			t.Fatalf("memory_add data = %#v", added)
		}

		search := decodeToolResult(t, responses[4])
		if search.IsError || !search.Envelope.OK {
			t.Fatalf("memory_search result = %#v", search)
		}
		var hits struct {
			Hits []struct {
				ID string `json:"id"`
			} `json:"hits"`
		}
		decodeData(t, search.Envelope.Data, &hits)
		if len(hits.Hits) != 1 || hits.Hits[0].ID != "atom-1" {
			t.Fatalf("memory_search data = %#v", hits)
		}

		get := decodeToolResult(t, responses[5])
		if get.IsError || !get.Envelope.OK {
			t.Fatalf("memory_get result = %#v", get)
		}
		var fetched struct {
			Atom struct {
				ID string `json:"id"`
			} `json:"atom"`
		}
		decodeData(t, get.Envelope.Data, &fetched)
		if fetched.Atom.ID != "atom 1" {
			t.Fatalf("memory_get atom id = %q, want atom 1", fetched.Atom.ID)
		}

		list := decodeToolResult(t, responses[6])
		if list.IsError || !list.Envelope.OK {
			t.Fatalf("memory_list result = %#v", list)
		}
		var listed struct {
			Atoms []struct {
				ID string `json:"id"`
			} `json:"atoms"`
		}
		decodeData(t, list.Envelope.Data, &listed)
		if len(listed.Atoms) != 2 {
			t.Fatalf("memory_list atoms = %d, want 2", len(listed.Atoms))
		}

		update := decodeToolResult(t, responses[7])
		if update.IsError || !update.Envelope.OK {
			t.Fatalf("memory_update result = %#v", update)
		}
		var updated struct {
			Atom struct {
				Status string `json:"status"`
			} `json:"atom"`
		}
		decodeData(t, update.Envelope.Data, &updated)
		if updated.Atom.Status != "deleted" {
			t.Fatalf("memory_update status = %q, want deleted", updated.Atom.Status)
		}

		deleteResult := decodeToolResult(t, responses[8])
		if deleteResult.IsError || !deleteResult.Envelope.OK {
			t.Fatalf("memory_delete result = %#v", deleteResult)
		}
		var deleted struct {
			Atom struct {
				Status string `json:"status"`
			} `json:"atom"`
		}
		decodeData(t, deleteResult.Envelope.Data, &deleted)
		if deleted.Atom.Status != "deleted" {
			t.Fatalf("memory_delete status = %q, want deleted", deleted.Atom.Status)
		}

		calls := daemon.recorded()
		if len(calls) != 6 {
			t.Fatalf("daemon calls = %d, want 6", len(calls))
		}
		for index, call := range calls {
			if call.Authorization != "Bearer "+testToken {
				t.Fatalf("call %d Authorization = %q", index, call.Authorization)
			}
		}

		if calls[0].Method != http.MethodPost || calls[0].Path != "/v1/atoms" {
			t.Fatalf("add request = %s %s", calls[0].Method, calls[0].Path)
		}
		requireJSONBody(t, calls[0], map[string]any{
			"content":         "remember the cobalt lantern",
			"type":            "message",
			"idempotency_key": "key-1",
			"metadata":        map[string]any{"source": "test"},
		})

		if calls[1].Method != http.MethodPost || calls[1].Path != "/v1/search" {
			t.Fatalf("search request = %s %s", calls[1].Method, calls[1].Path)
		}
		requireJSONBody(t, calls[1], map[string]any{"query": "cobalt", "limit": float64(5)})

		if calls[2].Method != http.MethodGet || calls[2].EscapedPath != "/v1/atoms/atom%201" {
			t.Fatalf("get request = %s %s (escaped %q)", calls[2].Method, calls[2].Path, calls[2].EscapedPath)
		}

		if calls[3].Method != http.MethodGet || calls[3].RequestURI != "/v1/atoms?limit=2&include_inactive=true" {
			t.Fatalf("list request = %s %s", calls[3].Method, calls[3].RequestURI)
		}

		if calls[4].Method != http.MethodPatch || calls[4].Path != "/v1/atoms/atom-1" {
			t.Fatalf("update request = %s %s", calls[4].Method, calls[4].Path)
		}
		requireJSONBody(t, calls[4], map[string]any{"status": "deleted"})

		if calls[5].Method != http.MethodDelete || calls[5].Path != "/v1/atoms/atom-1" {
			t.Fatalf("delete request = %s %s", calls[5].Method, calls[5].Path)
		}
	})

	t.Run("runtime is resolved on every tool call", func(t *testing.T) {
		const firstToken = "rotating-token-a"
		const secondToken = "rotating-token-b"
		daemon := newFakeDaemon(firstToken, secondToken)
		server := httptest.NewServer(http.HandlerFunc(daemon.handler))
		t.Cleanup(server.Close)

		home := t.TempDir()
		addr := strings.TrimPrefix(server.URL, "http://")

		writeRuntime(t, home, addr, map[string]string{"main": firstToken})
		first := runBridge(t, home, requestLine(t, 1, "tools/call", map[string]any{
			"name":      "memory_get",
			"arguments": map[string]any{"id": "atom-1"},
		}))

		writeRuntime(t, home, addr, map[string]string{"main": secondToken})
		second := runBridge(t, home, requestLine(t, 2, "tools/call", map[string]any{
			"name":      "memory_get",
			"arguments": map[string]any{"id": "atom-2"},
		}))

		if len(first) != 1 || len(second) != 1 {
			t.Fatalf("response counts = (%d, %d), want (1, 1)", len(first), len(second))
		}
		if result := decodeToolResult(t, first[0]); result.IsError {
			t.Fatalf("first call failed: %#v", result)
		}
		if result := decodeToolResult(t, second[0]); result.IsError {
			t.Fatalf("second call failed: %#v", result)
		}
		calls := daemon.recorded()
		if len(calls) != 2 {
			t.Fatalf("daemon calls = %d, want 2", len(calls))
		}
		if calls[0].Authorization != "Bearer "+firstToken || calls[1].Authorization != "Bearer "+secondToken {
			t.Fatalf("authorization headers = %q, %q", calls[0].Authorization, calls[1].Authorization)
		}
	})

	t.Run("daemon down returns a tool error and the loop continues", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		addr := listener.Addr().String()
		if err := listener.Close(); err != nil {
			t.Fatalf("close listener: %v", err)
		}

		home := t.TempDir()
		writeRuntime(t, home, addr, map[string]string{"main": testToken})

		input := requestLine(t, 1, "tools/call", map[string]any{
			"name":      "memory_search",
			"arguments": map[string]any{"query": "anything"},
		}) + requestLine(t, 2, "tools/call", map[string]any{
			"name":      "memory_list",
			"arguments": map[string]any{},
		})

		responses := runBridge(t, home, input)
		if len(responses) != 2 {
			t.Fatalf("response count = %d, want 2", len(responses))
		}
		for index, response := range responses {
			result := decodeToolResult(t, response)
			if !result.IsError {
				t.Fatalf("response %d isError = false, want true", index)
			}
			if result.Envelope.OK {
				t.Fatalf("response %d envelope ok = true, want false", index)
			}
			if result.Envelope.Error == nil || result.Envelope.Error.Code != "daemon_unavailable" {
				t.Fatalf("response %d error = %#v, want daemon_unavailable", index, result.Envelope.Error)
			}
		}

		for _, name := range []string{"memory.db", "memory.db-wal", "memory.db-shm"} {
			if _, err := os.Stat(filepath.Join(home, name)); !os.IsNotExist(err) {
				t.Fatalf("%s exists after daemon-down calls; the MCP process must not open the store", name)
			}
		}
	})

	t.Run("missing or malformed runtime is runtime_unavailable", func(t *testing.T) {
		cases := []struct {
			name    string
			content string
			missing bool
		}{
			{name: "missing", missing: true},
			{name: "malformed", content: "{not json"},
			{name: "no address", content: `{"version":1,"agents":{"main":"token"}}`},
			{name: "no token", content: `{"version":1,"addr":"127.0.0.1:1","agents":{}}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				home := t.TempDir()
				if !tc.missing {
					if err := os.WriteFile(filepath.Join(home, "runtime.json"), []byte(tc.content), 0o600); err != nil {
						t.Fatalf("write runtime: %v", err)
					}
				}
				responses := runBridge(t, home, requestLine(t, 1, "tools/call", map[string]any{
					"name":      "memory_list",
					"arguments": map[string]any{"limit": 1},
				}))
				if len(responses) != 1 {
					t.Fatalf("response count = %d, want 1", len(responses))
				}
				result := decodeToolResult(t, responses[0])
				if !result.IsError || result.Envelope.Error == nil || result.Envelope.Error.Code != "runtime_unavailable" {
					t.Fatalf("result = %#v, want runtime_unavailable", result)
				}
			})
		}
	})

	t.Run("invalid JSON-RPC and notifications", func(t *testing.T) {
		home := t.TempDir()
		input := strings.Join([]string{
			`{not json`,
			`[]`,
			`{"jsonrpc":"2.0","id":3}`,
			`{"jsonrpc":"2.0","id":4,"method":"nope"}`,
			`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":"bad"}`,
			`{"jsonrpc":"2.0","id":6,"method":"tools/list","params":"bad"}`,
			`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
			`{"jsonrpc":"2.0","method":"some/notification"}`,
			`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"memory_add","arguments":{}}}`,
			`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"nope","arguments":{}}}`,
			`{"jsonrpc":"2.0","id":11,"method":"tools/list"}`,
		}, "\n") + "\n"

		responses := runBridge(t, home, input)
		if len(responses) != 9 {
			t.Fatalf("response count = %d, want 9 (notifications produce no output)", len(responses))
		}

		requireRPCError(t, responses[0], "null", -32700)
		requireRPCError(t, responses[1], "null", -32600)
		requireRPCError(t, responses[2], "3", -32600)
		requireRPCError(t, responses[3], "4", -32601)
		requireRPCError(t, responses[4], "5", -32602)
		requireRPCError(t, responses[5], "6", -32602)

		invalidArguments := decodeToolResult(t, responses[6])
		if !invalidArguments.IsError || invalidArguments.Envelope.Error == nil || invalidArguments.Envelope.Error.Code != "invalid_arguments" {
			t.Fatalf("invalid arguments result = %#v", invalidArguments)
		}

		requireRPCError(t, responses[7], "10", -32602)
		requireSixTools(t, responses[8])
	})
}

func runBridge(t *testing.T, home, input string) []rpcResponse {
	t.Helper()
	var output bytes.Buffer
	if err := mcp.Run(context.Background(), strings.NewReader(input), &output, mcp.Config{Home: home}); err != nil {
		t.Fatalf("mcp.Run: %v", err)
	}
	text := strings.TrimSpace(output.String())
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	responses := make([]rpcResponse, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var response rpcResponse
		if err := json.Unmarshal([]byte(line), &response); err != nil {
			t.Fatalf("decode response %q: %v", line, err)
		}
		responses = append(responses, response)
	}
	return responses
}

func requestLine(t *testing.T, id any, method string, params any) string {
	t.Helper()
	request := map[string]any{"jsonrpc": "2.0", "method": method}
	if id != nil {
		request["id"] = id
	}
	if params != nil {
		request["params"] = params
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	return string(encoded) + "\n"
}

func writeRuntime(t *testing.T, home, addr string, agents map[string]string) {
	t.Helper()
	document := map[string]any{
		"version": 1,
		"addr":    addr,
		"pid":     1,
		"agents":  agents,
	}
	encoded, err := json.Marshal(document)
	if err != nil {
		t.Fatalf("marshal runtime: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "runtime.json"), encoded, 0o600); err != nil {
		t.Fatalf("write runtime: %v", err)
	}
}

type initializeResult struct {
	ProtocolVersion string `json:"protocolVersion"`
	Capabilities    struct {
		Tools json.RawMessage `json:"tools"`
	} `json:"capabilities"`
	ServerInfo struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"serverInfo"`
}

func decodeInitialize(t *testing.T, response rpcResponse) initializeResult {
	t.Helper()
	if response.Error != nil {
		t.Fatalf("initialize error = %#v", response.Error)
	}
	var result initializeResult
	if err := json.Unmarshal(response.Result, &result); err != nil {
		t.Fatalf("decode initialize result: %v", err)
	}
	if len(result.Capabilities.Tools) == 0 {
		t.Fatal("initialize result has no capabilities.tools")
	}
	return result
}

func requireSixTools(t *testing.T, response rpcResponse) {
	t.Helper()
	if response.Error != nil {
		t.Fatalf("tools/list error = %#v", response.Error)
	}
	var result struct {
		Tools []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			InputSchema struct {
				Type       string                     `json:"type"`
				Properties map[string]json.RawMessage `json:"properties"`
				Required   []string                   `json:"required"`
			} `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(response.Result, &result); err != nil {
		t.Fatalf("decode tools/list result: %v", err)
	}
	if len(result.Tools) != 6 {
		t.Fatalf("tools/list count = %d, want exactly 6", len(result.Tools))
	}

	want := []struct {
		name     string
		required []string
	}{
		{"memory_add", []string{"content"}},
		{"memory_search", []string{"query"}},
		{"memory_get", []string{"id"}},
		{"memory_list", nil},
		{"memory_update", []string{"id", "status"}},
		{"memory_delete", []string{"id"}},
	}
	for index, expected := range want {
		tool := result.Tools[index]
		if tool.Name != expected.name {
			t.Fatalf("tool %d name = %q, want %q", index, tool.Name, expected.name)
		}
		if strings.TrimSpace(tool.Description) == "" {
			t.Fatalf("%s has no description", tool.Name)
		}
		if tool.InputSchema.Type != "object" {
			t.Fatalf("%s inputSchema.type = %q, want object", tool.Name, tool.InputSchema.Type)
		}
		if len(tool.InputSchema.Required) != len(expected.required) {
			t.Fatalf("%s required = %#v, want %#v", tool.Name, tool.InputSchema.Required, expected.required)
		}
		for _, field := range expected.required {
			if _, ok := tool.InputSchema.Properties[field]; !ok {
				t.Fatalf("%s required field %q is missing from properties", tool.Name, field)
			}
		}
	}
}

type decodedToolResult struct {
	IsError  bool
	Envelope toolEnvelope
}

func decodeToolResult(t *testing.T, response rpcResponse) decodedToolResult {
	t.Helper()
	if response.Error != nil {
		t.Fatalf("tool response has JSON-RPC error = %#v", response.Error)
	}
	var result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(response.Result, &result); err != nil {
		t.Fatalf("decode tool result: %v", err)
	}
	if len(result.Content) != 1 || result.Content[0].Type != "text" {
		t.Fatalf("tool content = %#v, want one text item", result.Content)
	}
	var envelope toolEnvelope
	if err := json.Unmarshal([]byte(result.Content[0].Text), &envelope); err != nil {
		t.Fatalf("decode tool envelope %q: %v", result.Content[0].Text, err)
	}
	return decodedToolResult{IsError: result.IsError, Envelope: envelope}
}

func decodeData(t *testing.T, raw json.RawMessage, target any) {
	t.Helper()
	if len(raw) == 0 {
		t.Fatal("tool envelope has no data")
	}
	if err := json.Unmarshal(raw, target); err != nil {
		t.Fatalf("decode tool data: %v", err)
	}
}

func requireJSONBody(t *testing.T, call recordedRequest, want map[string]any) {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal(call.Body, &got); err != nil {
		t.Fatalf("decode request body %q: %v", call.Body, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("request body = %#v, want %#v", got, want)
	}
}

func requireRPCError(t *testing.T, response rpcResponse, id string, code int) {
	t.Helper()
	if got := string(response.ID); got != id {
		t.Fatalf("error response id = %s, want %s", got, id)
	}
	if response.Error == nil {
		t.Fatalf("response has no error: %#v", response)
	}
	if response.Error.Code != code {
		t.Fatalf("error code = %d, want %d (message %q)", response.Error.Code, code, response.Error.Message)
	}
	if strings.TrimSpace(response.Error.Message) == "" {
		t.Fatal("error message is empty")
	}
}
