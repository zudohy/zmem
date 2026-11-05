// Command mem is the single binary for the local memory system.
//
// The daemon, REST API, and CLI all live behind this one executable. This entry
// point only injects the build version and hands the arguments to internal/cli.
package main

import (
	"os"

	"memory-core/internal/cli"
)

// version is a build-time variable:
//
//	go build -ldflags "-X main.version=1.2.3" ./cmd/mem
var version = "0.0.0-dev"

func main() {
	cli.Version = version
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr))
}
