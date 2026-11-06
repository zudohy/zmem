// Command mem is the single binary for the local memory system.
//
// The daemon, REST API, and CLI all live behind this one executable. This entry
// point only injects the build version and hands the arguments to internal/cli.
package main

import (
	"os"

	"memory-core/internal/cli"
)

// version, commit, and date are build-time variables:
//
//	go build -ldflags "-X main.version=1.2.3 -X main.commit=abc1234 -X main.date=2026-01-01T00:00:00Z" ./cmd/mem
var (
	version = "0.0.0-dev"
	commit  = ""
	date    = ""
)

func main() {
	cli.Version = version
	cli.Commit = commit
	cli.Date = date
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr))
}
