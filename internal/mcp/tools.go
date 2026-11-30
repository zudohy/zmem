package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// toolDefinitions returns the six MCP tools in a stable order. The schemas
// mirror the OpenCode plugin so both surfaces accept the same arguments.
func toolDefinitions() []map[string]any {
	return []map[string]any{
		{
			"name":        "zmem_add",
			"description": "Store a durable memory atom in the local memory daemon. Use for facts, preferences, decisions, and learnings worth recalling later.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"content": map[string]any{
						"type":        "string",
						"minLength":   1,
						"description": "Memory text to store",
					},
					"type": map[string]any{
						"type":        "string",
						"description": "Optional source type for the memory",
					},
					"idempotency_key": map[string]any{
						"type":        "string",
						"description": "Optional key that makes a retried write idempotent",
					},
					"metadata": map[string]any{
						"type":                 "object",
						"additionalProperties": map[string]any{"type": "string"},
						"description":          "Optional string metadata attached to the memory",
					},
				},
				"required": []string{"content"},
			},
		},
		{
			"name":        "zmem_search",
			"description": "Search stored memories by text and entity relevance. Returns ranked hits with ids, text, and scores.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"minLength":   1,
						"description": "Search query",
					},
					"limit": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"description": "Maximum number of hits to return",
					},
				},
				"required": []string{"query"},
			},
		},
		{
			"name":        "zmem_get",
			"description": "Fetch one memory atom by its exact id.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id": map[string]any{
						"type":        "string",
						"minLength":   1,
						"description": "Memory atom id",
					},
				},
				"required": []string{"id"},
			},
		},
		{
			"name":        "zmem_list",
			"description": "List memory atoms visible to the current agent, optionally including inactive atoms.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"limit": map[string]any{
						"type":        "integer",
						"minimum":     0,
						"description": "Maximum number of atoms to return",
					},
					"include_inactive": map[string]any{
						"type":        "boolean",
						"description": "Include deleted or expired atoms",
					},
				},
			},
		},
		{
			"name":        "zmem_update",
			"description": "Change a memory atom's lifecycle status. Use deleted to forget, expired to retire, or active to restore.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id": map[string]any{
						"type":        "string",
						"minLength":   1,
						"description": "Memory atom id",
					},
					"status": map[string]any{
						"type":        "string",
						"enum":        []string{"deleted", "expired", "active"},
						"description": "New lifecycle status",
					},
				},
				"required": []string{"id", "status"},
			},
		},
		{
			"name":        "zmem_delete",
			"description": "Soft-delete a memory atom by id.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id": map[string]any{
						"type":        "string",
						"minLength":   1,
						"description": "Memory atom id",
					},
				},
				"required": []string{"id"},
			},
		},
		{
			"name":        "zmem_confirm",
			"description": "Confirm that a memory atom is still accurate: refreshes its verification timestamp so mutable state stays fresh.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id": map[string]any{
						"type":        "string",
						"minLength":   1,
						"description": "Memory atom id to verify",
					},
				},
				"required": []string{"id"},
			},
		},
	}
}

// callTool validates the tool envelope and its arguments, then performs one
// daemon request. Transport and validation failures become MCP tool results
// with isError=true; malformed JSON-RPC params stay JSON-RPC errors.
func (b *bridge) callTool(ctx context.Context, raw json.RawMessage) (any, *rpcError) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, &rpcError{Code: -32602, Message: "invalid params"}
	}
	if trimmed[0] != '{' {
		return nil, &rpcError{Code: -32602, Message: "invalid params"}
	}

	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(trimmed, &params); err != nil {
		return nil, &rpcError{Code: -32602, Message: "invalid params"}
	}
	name := strings.TrimSpace(params.Name)
	if name == "" || !isToolName(name) {
		return nil, &rpcError{Code: -32602, Message: "invalid params"}
	}

	arguments, err := decodeArguments(params.Arguments)
	if err != nil {
		return toolErrorResult(&toolFailure{code: "invalid_arguments", message: err.Error()}), nil
	}

	data, failure := b.execute(ctx, name, arguments)
	if failure != nil {
		return toolErrorResult(failure), nil
	}
	return toolSuccessResult(data), nil
}

func isToolName(name string) bool {
	switch name {
	case "zmem_add", "zmem_search", "zmem_get", "zmem_list", "zmem_update", "zmem_delete", "zmem_confirm":
		return true
	default:
		return false
	}
}

func decodeArguments(raw json.RawMessage) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return map[string]json.RawMessage{}, nil
	}
	var arguments map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &arguments); err != nil || arguments == nil {
		return nil, fmt.Errorf("arguments must be an object")
	}
	return arguments, nil
}

// execute builds the daemon request for one tool. Validation errors are safe
// messages that never include the caller's argument values.
func (b *bridge) execute(ctx context.Context, name string, arguments map[string]json.RawMessage) (json.RawMessage, *toolFailure) {
	switch name {
	case "zmem_add":
		content, err := requiredString(arguments, "content", "content")
		if err != nil {
			return nil, invalidArguments(err)
		}
		body := map[string]any{"content": content}
		if value, present, err := optionalString(arguments, "type", "type"); err != nil {
			return nil, invalidArguments(err)
		} else if present {
			body["type"] = value
		}
		if value, present, err := optionalString(arguments, "idempotency_key", "idempotency_key"); err != nil {
			return nil, invalidArguments(err)
		} else if present {
			body["idempotency_key"] = value
		}
		if value, present, err := optionalStringMap(arguments, "metadata", "metadata"); err != nil {
			return nil, invalidArguments(err)
		} else if present {
			body["metadata"] = value
		}
		return b.request(ctx, "POST", "/v1/atoms", body)

	case "zmem_search":
		query, err := requiredString(arguments, "query", "query")
		if err != nil {
			return nil, invalidArguments(err)
		}
		body := map[string]any{"query": query}
		limit, err := optionalInt(arguments, "limit", "limit", 1)
		if err != nil {
			return nil, invalidArguments(err)
		}
		if limit != nil {
			body["limit"] = *limit
		}
		return b.request(ctx, "POST", "/v1/search", body)

	case "zmem_get":
		id, err := requiredString(arguments, "id", "id")
		if err != nil {
			return nil, invalidArguments(err)
		}
		return b.request(ctx, "GET", atomPath(id), nil)

	case "zmem_list":
		limit, err := optionalInt(arguments, "limit", "limit", 0)
		if err != nil {
			return nil, invalidArguments(err)
		}
		includeInactive, err := optionalBool(arguments, "include_inactive", "include_inactive")
		if err != nil {
			return nil, invalidArguments(err)
		}
		path := "/v1/atoms"
		query := make([]string, 0, 2)
		if limit != nil {
			query = append(query, "limit="+strconv.Itoa(*limit))
		}
		if includeInactive != nil {
			query = append(query, "include_inactive="+strconv.FormatBool(*includeInactive))
		}
		if len(query) > 0 {
			path += "?" + strings.Join(query, "&")
		}
		return b.request(ctx, "GET", path, nil)

	case "zmem_update":
		id, err := requiredString(arguments, "id", "id")
		if err != nil {
			return nil, invalidArguments(err)
		}
		status, err := requiredString(arguments, "status", "status")
		if err != nil {
			return nil, invalidArguments(err)
		}
		switch status {
		case "deleted", "expired", "active":
		default:
			return nil, &toolFailure{code: "invalid_arguments", message: "status must be deleted, expired, or active"}
		}
		return b.request(ctx, "PATCH", atomPath(id), map[string]any{"status": status})

	case "zmem_delete":
		id, err := requiredString(arguments, "id", "id")
		if err != nil {
			return nil, invalidArguments(err)
		}
		return b.request(ctx, "DELETE", atomPath(id), nil)

	case "zmem_confirm":
		id, err := requiredString(arguments, "id", "id")
		if err != nil {
			return nil, invalidArguments(err)
		}
		return b.request(ctx, "POST", "/v1/confirm", map[string]any{"atom_id": id})
	}
	return nil, &toolFailure{code: "invalid_arguments", message: "unknown tool"}
}

func atomPath(id string) string {
	return "/v1/atoms/" + url.PathEscape(id)
}

func invalidArguments(err error) *toolFailure {
	return &toolFailure{code: "invalid_arguments", message: err.Error()}
}

func requiredString(arguments map[string]json.RawMessage, key, label string) (string, error) {
	raw, ok := arguments[key]
	if !ok {
		return "", fmt.Errorf("%s is required", label)
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", fmt.Errorf("%s must be a string", label)
	}
	if strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("%s must not be empty", label)
	}
	return value, nil
}

func optionalString(arguments map[string]json.RawMessage, key, label string) (string, bool, error) {
	raw, ok := arguments[key]
	if !ok || isJSONNull(raw) {
		return "", false, nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false, fmt.Errorf("%s must be a string", label)
	}
	return value, true, nil
}

func optionalStringMap(arguments map[string]json.RawMessage, key, label string) (map[string]string, bool, error) {
	raw, ok := arguments[key]
	if !ok || isJSONNull(raw) {
		return nil, false, nil
	}
	var value map[string]string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, false, fmt.Errorf("%s must be an object with string values", label)
	}
	return value, true, nil
}

func optionalInt(arguments map[string]json.RawMessage, key, label string, minimum int) (*int, error) {
	raw, ok := arguments[key]
	if !ok || isJSONNull(raw) {
		return nil, nil
	}
	var value int
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, fmt.Errorf("%s must be an integer", label)
	}
	if value < minimum {
		return nil, fmt.Errorf("%s must be at least %d", label, minimum)
	}
	return &value, nil
}

func optionalBool(arguments map[string]json.RawMessage, key, label string) (*bool, error) {
	raw, ok := arguments[key]
	if !ok || isJSONNull(raw) {
		return nil, nil
	}
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, fmt.Errorf("%s must be true or false", label)
	}
	return &value, nil
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}
