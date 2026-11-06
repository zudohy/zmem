package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	runtimeFileName = "runtime.json"

	// requestTimeout bounds one daemon HTTP call. The stdio bridge must never
	// block a client longer than this.
	requestTimeout = 5 * time.Second
	// maxDaemonResponseBytes bounds a daemon response body before parsing.
	maxDaemonResponseBytes = 8 << 20
)

var httpClient = &http.Client{Timeout: requestTimeout}

// runtimeConfig is the subset of runtime.json the bridge needs.
type runtimeConfig struct {
	Addr   string            `json:"addr"`
	URL    string            `json:"url"`
	Agents map[string]string `json:"agents"`
}

type runtimeResolution struct {
	addr  string
	token string
}

// toolFailure is the safe error payload returned inside an MCP tool result.
type toolFailure struct {
	code       string
	message    string
	status     int
	daemonCode string
}

func (b *bridge) request(ctx context.Context, method, path string, body any) (json.RawMessage, *toolFailure) {
	resolved, failure := readRuntime(b.home)
	if failure != nil {
		return nil, failure
	}

	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, &toolFailure{code: "request_failed", message: "memory request could not be encoded"}
		}
		payload = bytes.NewReader(encoded)
	}

	request, err := http.NewRequestWithContext(ctx, method, daemonURL(resolved.addr)+path, payload)
	if err != nil {
		return nil, &toolFailure{code: "request_failed", message: "memory request could not be created"}
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Authorization", "Bearer "+resolved.token)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}

	response, err := httpClient.Do(request)
	if err != nil {
		return nil, &toolFailure{code: "daemon_unavailable", message: "memory daemon is unavailable"}
	}
	defer func() { _ = response.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(response.Body, maxDaemonResponseBytes))
	if err != nil {
		return nil, &toolFailure{code: "daemon_unavailable", message: "memory daemon is unavailable"}
	}

	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil, &toolFailure{
			code:       "http_error",
			message:    fmt.Sprintf("memory daemon returned HTTP %d", response.StatusCode),
			status:     response.StatusCode,
			daemonCode: daemonErrorCode(data),
		}
	}

	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, &toolFailure{code: "invalid_response", message: "memory daemon returned an empty response"}
	}
	if !json.Valid(trimmed) {
		return nil, &toolFailure{code: "invalid_response", message: "memory daemon returned an invalid response"}
	}
	return json.RawMessage(append([]byte(nil), trimmed...)), nil
}

// readRuntime reads runtime.json fresh for every call. A missing or malformed
// file is runtime_unavailable; no path or token material is put in the error.
func readRuntime(home string) (runtimeResolution, *toolFailure) {
	data, err := os.ReadFile(filepath.Join(home, runtimeFileName))
	if err != nil {
		return runtimeResolution{}, &toolFailure{
			code:    "runtime_unavailable",
			message: "memory runtime.json is unavailable",
		}
	}

	var cfg runtimeConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return runtimeResolution{}, &toolFailure{
			code:    "runtime_unavailable",
			message: "memory runtime.json is invalid",
		}
	}
	addr := strings.TrimSpace(cfg.URL)
	if !isAbsoluteHTTPURL(addr) {
		addr = strings.TrimSpace(cfg.Addr)
	}
	if addr == "" {
		return runtimeResolution{}, &toolFailure{
			code:    "runtime_unavailable",
			message: "memory runtime.json has no daemon address",
		}
	}
	token := pickToken(cfg.Agents)
	if token == "" {
		return runtimeResolution{}, &toolFailure{
			code:    "runtime_unavailable",
			message: "memory runtime.json has no agent token",
		}
	}
	return runtimeResolution{addr: addr, token: token}, nil
}

// pickToken prefers the main agent and otherwise returns the first non-empty
// token in deterministic key order.
func pickToken(agents map[string]string) string {
	if token := strings.TrimSpace(agents["main"]); token != "" {
		return token
	}
	keys := make([]string, 0, len(agents))
	for key, value := range agents {
		if strings.TrimSpace(value) != "" {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		return ""
	}
	return strings.TrimSpace(agents[keys[0]])
}

func daemonURL(addr string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(addr), "/")
	if isAbsoluteHTTPURL(trimmed) {
		return trimmed
	}
	return "http://" + trimmed
}

func isAbsoluteHTTPURL(value string) bool {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || parsed.Host == "" {
		return false
	}
	return parsed.Scheme == "http" || parsed.Scheme == "https"
}

// daemonErrorCode extracts only the daemon's stable error code. The daemon
// message and raw body are never forwarded.
func daemonErrorCode(data []byte) string {
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return ""
	}
	return safeCode(envelope.Error.Code)
}

// safeCode accepts only a short identifier-shaped code so an unexpected daemon
// response cannot smuggle arbitrary text into a tool result.
func safeCode(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 64 {
		return ""
	}
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '_', r == '-':
		default:
			return ""
		}
	}
	return value
}

func toolSuccessResult(data json.RawMessage) map[string]any {
	envelope := map[string]any{"ok": true, "data": data}
	return toolTextResult(envelope, false)
}

func toolErrorResult(failure *toolFailure) map[string]any {
	if failure == nil {
		failure = &toolFailure{code: "internal_error", message: "memory tool could not complete the request"}
	}
	body := map[string]any{
		"code":    failure.code,
		"message": failure.message,
	}
	if failure.status != 0 {
		body["status"] = failure.status
	}
	if failure.daemonCode != "" {
		body["daemonCode"] = failure.daemonCode
	}
	envelope := map[string]any{"ok": false, "error": body}
	return toolTextResult(envelope, true)
}

func toolTextResult(value any, isError bool) map[string]any {
	encoded, err := json.Marshal(value)
	if err != nil {
		encoded = []byte(`{"ok":false,"error":{"code":"internal_error","message":"memory tool could not complete the request"}}`)
		isError = true
	}
	return map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": string(encoded)},
		},
		"isError": isError,
	}
}
