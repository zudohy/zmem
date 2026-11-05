// Command mem is the single binary for the local memory system.
//
// The daemon, MCP server, REST API, and CLI all live behind this one
// executable. Subcommand handlers are registered in the commands map below
// by later milestones; this bootstrap only ships --version and usage.
package main

import (
	"fmt"
	"os"
	"runtime"
)

// version is a build-time variable:
//
//	go build -ldflags "-X main.version=1.2.3" ./cmd/mem
var version = "0.0.0-dev"

const usage = `mem - local-first memory system

Usage:
  mem --version          Print the build version and exit
  mem <command> [flags]  Run a subcommand

Subcommands (registered by later milestones):
  daemon                 Run the local HTTP/MCP daemon
  mcp                    Serve the MCP stdio transport
  add                    Add a memory atom
  search                 Search memory
  get, forget, export    Read, retire, and export atoms
`

// commandFunc is the shape every subcommand handler will have.
type commandFunc func(args []string) int

// commands is populated by later milestones (daemon, mcp, add, search, ...).
// Keeping the dispatch table here gives each subcommand one obvious seam.
var commands = map[string]commandFunc{}

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 1 {
		switch args[0] {
		case "--version", "-version", "version":
			fmt.Printf("mem %s (%s/%s)\n", version, runtime.GOOS, runtime.GOARCH)
			return 0
		}
	}

	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}

	if cmd, ok := commands[args[0]]; ok {
		return cmd(args[1:])
	}

	fmt.Fprintf(os.Stderr, "mem: unknown command %q\n\n", args[0])
	fmt.Fprint(os.Stderr, usage)
	return 2
}
