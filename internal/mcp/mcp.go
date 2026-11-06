// Package mcp implements a small JSON-RPC 2.0 stdio bridge for the local
// memory daemon. It never opens the SQLite store: every tool call is forwarded
// to the daemon over the loopback HTTP API using a freshly read runtime.json.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	defaultProtocolVersion = "2024-11-05"
	serverName             = "memory-core"
	serverVersion          = "0.1.0"

	// maxLineBytes bounds one JSON-RPC line. The default scanner limit is too
	// small for clients that send a large tool argument.
	maxLineBytes = 10 << 20
)

// Config configures one stdio bridge. Home is the memory home directory; an
// empty value falls back to MEMORY_HOME and then ~/.memory-core.
type Config struct {
	Home string
}

// Run reads newline-delimited JSON-RPC 2.0 requests from in and writes one
// JSON response line per request that carries an id. Notifications (no id)
// never produce output. It returns when in reaches EOF, ctx is cancelled, or
// the input cannot be read.
func Run(ctx context.Context, in io.Reader, out io.Writer, cfg Config) error {
	if in == nil {
		return errors.New("mcp: input reader is nil")
	}
	if out == nil {
		return errors.New("mcp: output writer is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	home, err := resolveHome(cfg.Home)
	if err != nil {
		return err
	}
	writer := bufio.NewWriter(out)
	bridge := &bridge{
		home:    home,
		writer:  writer,
		encoder: json.NewEncoder(writer),
	}
	bridge.encoder.SetEscapeHTML(false)
	defer func() { _ = bridge.writer.Flush() }()
	return bridge.loop(ctx, in)
}

// bridge owns the per-process home and output writer. It is used from a single
// goroutine, so no locking is needed.
type bridge struct {
	home    string
	writer  *bufio.Writer
	encoder *json.Encoder
}

// loop consumes lines from in until EOF or cancellation. Reading runs in a
// separate goroutine so a cancelled context can return without waiting for a
// client that never writes another line.
func (b *bridge) loop(ctx context.Context, in io.Reader) error {
	type line struct {
		data []byte
		err  error
	}

	lines := make(chan line)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(in)
		scanner.Buffer(make([]byte, 0, 64<<10), maxLineBytes)
		for scanner.Scan() {
			data := append([]byte(nil), scanner.Bytes()...)
			select {
			case lines <- line{data: data}:
			case <-ctx.Done():
				return
			}
		}
		if err := scanner.Err(); err != nil {
			select {
			case lines <- line{err: err}:
			case <-ctx.Done():
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case current, ok := <-lines:
			if !ok {
				return nil
			}
			if current.err != nil {
				return fmt.Errorf("mcp: read input: %w", current.err)
			}
			if len(bytes.TrimSpace(current.data)) == 0 {
				continue
			}
			b.handle(ctx, current.data)
		}
	}
}

// rpcRequest is the accepted JSON-RPC request shape. ID stays raw so a string,
// number, or null id is echoed exactly as the client sent it.
type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// handle validates and dispatches exactly one input line.
func (b *bridge) handle(ctx context.Context, data []byte) {
	trimmed := bytes.TrimSpace(data)
	if !json.Valid(trimmed) {
		b.writeError(nil, -32700, "parse error")
		return
	}
	if len(trimmed) == 0 || trimmed[0] != '{' {
		b.writeError(nil, -32600, "invalid request")
		return
	}

	var req rpcRequest
	if err := json.Unmarshal(trimmed, &req); err != nil {
		b.writeError(nil, -32600, "invalid request")
		return
	}
	notification := len(req.ID) == 0

	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		if notification {
			return
		}
		b.writeError(req.ID, -32600, "invalid request")
		return
	}

	result, rpcErr := b.dispatch(ctx, req)
	if notification {
		return
	}
	if rpcErr != nil {
		b.writeError(req.ID, rpcErr.Code, rpcErr.Message)
		return
	}
	b.writeResult(req.ID, result)
}

// dispatch routes a validated request. Method-specific parameter problems are
// returned as -32602; unknown methods as -32601.
func (b *bridge) dispatch(ctx context.Context, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		return initialize(req.Params)
	case "notifications/initialized":
		return struct{}{}, nil
	case "tools/list":
		if err := optionalObjectParams(req.Params, "tools/list"); err != nil {
			return nil, err
		}
		return map[string]any{"tools": toolDefinitions()}, nil
	case "tools/call":
		return b.callTool(ctx, req.Params)
	default:
		return nil, &rpcError{Code: -32601, Message: "method not found"}
	}
}

func initialize(raw json.RawMessage) (any, *rpcError) {
	version := defaultProtocolVersion
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if err := json.Unmarshal(trimmed, &params); err != nil {
			return nil, &rpcError{Code: -32602, Message: "invalid params"}
		}
		if requested := strings.TrimSpace(params.ProtocolVersion); requested != "" {
			version = requested
		}
	}
	return map[string]any{
		"protocolVersion": version,
		"capabilities": map[string]any{
			"tools": map[string]any{"listChanged": false},
		},
		"serverInfo": map[string]any{
			"name":    serverName,
			"version": serverVersion,
		},
	}, nil
}

func optionalObjectParams(raw json.RawMessage, method string) *rpcError {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] != '{' {
		return &rpcError{Code: -32602, Message: "invalid params for " + method}
	}
	var params map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &params); err != nil {
		return &rpcError{Code: -32602, Message: "invalid params for " + method}
	}
	return nil
}

func (b *bridge) writeResult(id json.RawMessage, result any) {
	b.write(rpcResponse{JSONRPC: "2.0", ID: id, Result: result})
}

func (b *bridge) writeError(id json.RawMessage, code int, message string) {
	b.write(rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: message}})
}

func (b *bridge) write(response rpcResponse) {
	if err := b.encoder.Encode(response); err != nil {
		return
	}
	_ = b.writer.Flush()
}

// resolveHome applies Config.Home, then MEMORY_HOME, then ~/.memory-core.
func resolveHome(configured string) (string, error) {
	if home := strings.TrimSpace(configured); home != "" {
		return home, nil
	}
	if home := strings.TrimSpace(os.Getenv("MEMORY_HOME")); home != "" {
		return home, nil
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", errors.New("mcp: could not determine the user home directory")
	}
	return filepath.Join(home, ".memory-core"), nil
}
