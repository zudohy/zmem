# memory-core

Local-first memory system for coding agents. One Go binary, `mem`, carries the
daemon, the MCP server, the REST API, and the CLI; the only companion artifact is
the OpenCode TypeScript plugin that talks to it. No second service runtime, no
Postgres/Neo4j/Redis, no `make` or `gcc` build gate.

Full design: `D:\memory-stack\ARCHITECTURE.md` (also reachable from this repo as
`../ARCHITECTURE.md`). Section 6 describes the read pipeline the binary will
serve.

## Status

Bootstrap only. `mem --version` works and the subcommand dispatch table exists;
domain, storage, pipeline, retrieval, daemon, and plugin code land in later
milestones.

## Layout

```text
cmd/mem/            single binary entrypoint (--version, subcommand dispatch)
internal/domain/    atoms, claims, entities, edges, enums, invariants
internal/store/     SQLite schema, migrations, FTS5, backups
internal/pipeline/  write pipeline (capture, extract, dedup, conflict)
internal/retrieval/ read pipeline (BM25, graph, vector, RRF, decay)
internal/daemon/    local HTTP/MCP daemon and auth
internal/jobs/      background jobs (embedding, decay, consolidation)
internal/config/    configuration loading
plugin/             OpenCode TypeScript plugin (separate from the Go binary)
testdata/           fixtures and test databases
scripts/            PowerShell bootstrap and release scripts
```

## Prerequisites

- Go 1.25 or newer (`go version`)
- Bun 1.4 or newer (`bun --version`) for the plugin, when it lands

Check both without installing anything:

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/bootstrap.ps1
```

If a tool is missing the script prints the exact `winget install` command and
exits 1.

## Build

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/release.ps1
.\dist\mem.exe --version
```

The release script builds the host target today with `CGO_ENABLED=0` and is
structured to add the remaining OS/arch pairs.

## Verify

```powershell
go build ./...
go vet ./...
go mod tidy
git status --porcelain
```

## License

Apache-2.0. See `LICENSE`.
