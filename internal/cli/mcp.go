package cli

import (
	"context"

	"memory-core/internal/mcp"
)

// cmdMCP runs the JSON-RPC bridge on stdio. It is deliberately a thin wrapper:
// every tool call is forwarded to the daemon over HTTP, so the MCP process
// never opens the SQLite store.
func cmdMCP(a *app, args []string) error {
	positionals, _, bools, err := parseCommandArgs(args, nil, map[string]bool{"stdio": true})
	if err != nil {
		return err
	}
	if len(positionals) != 0 {
		return usagef("mcp takes no positional arguments")
	}
	if !bools["stdio"] {
		return usagef("mcp requires --stdio")
	}
	if err := mcp.Run(context.Background(), a.stdin, a.stdout, mcp.Config{Home: a.home}); err != nil {
		return failf("mcp_failed", "mcp stdio bridge stopped")
	}
	return nil
}
