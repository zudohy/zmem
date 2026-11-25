# PROJECT KNOWLEDGE BASE

**Generated:** 2026-11-09
**Commit:** 471cfe3
**Branch:** main

## OVERVIEW
`zmem` is a local-first memory service for coding agents: one Go binary `zmem` carries the CLI, loopback/TLS daemon, REST API, MCP stdio bridge, write pipeline, retrieval, and SQLite store. The companion Bun/TypeScript plugin in `plugin/` adds OpenCode tools and capture/injection hooks. There is no second service runtime and no Postgres, Neo4j, Redis, Docker, telemetry, or cloud sync.

**Project principles** (precise capture, complete memory, fast retrieval, strong portability) live in `README.md` §Project Principles; the v2 target architecture and its gap backlog live in `docs/ARCHITECTURE_V2.zh-CN.md` and `docs/issues-table.html`. When this file and the v2 design disagree, the v2 design wins and this file should be regenerated.

## STRUCTURE
```
zmem/
├── cmd/zmem/          # 27-line binary entrypoint only
├── internal/
│   ├── cli/          # command surface, daemon client, locks, home resolution
│   ├── daemon/       # HTTP/TLS API, auth, tenancy, writer queue, handlers
│   ├── store/        # SQLite schema, migrations, FTS5, persistence
│   ├── pipeline/     # admission, redaction, atomizer, normalize, validate, commit
│   ├── retrieval/    # FTS5 BM25, entity lane, RRF, decay, context assembly
│   ├── lifecycle/    # soft delete/expire/restore, history, re-extraction
│   ├── export/       # .mem archive export/import
│   ├── jobs/         # durable background job worker
│   ├── mcp/          # newline JSON-RPC stdio bridge
│   ├── domain/       # atoms, claims, entities, events, enums, validation
│   ├── config/       # one notice constant; NOT a config loader (naming trap)
│   ├── security/     # audit-only tests (doc.go + 6 test files)
│   └── bench/        # test-only perf package (no production files)
├── plugin/           # separate Bun/TS package; V1 index.ts, V2 server.ts
├── docs/             # operator, privacy, security, architecture diagrams
├── scripts/          # PowerShell build/test/release source of truth
├── deps.allow        # exact module allowlist enforced by tests
├── testdata/         # empty (.gitkeep); fixtures are package-local
└── Makefile          # wrappers only; not the real build system
```
`dist/`, `plugin/node_modules/`, `.omo/`, and `zmem.exe` are ignored build/local state.

## WHERE TO LOOK
| Task | Location | Notes |
|------|----------|-------|
| Binary entry / CLI dispatch | `cmd/zmem/main.go` -> `internal/cli/cli.go:Run` | `main` only warps version vars; real app root is `internal/cli` |
| Add or change a CLI command | `internal/cli/commands.go`, `views.go` | register in `cli.go` command map; docs are executable |
| REST routes / middleware | `internal/daemon/server.go` | `Handler` -> `serveHTTP` -> `route`; auth + spoof check first |
| Endpoint handlers | `internal/daemon/handlers.go`, `pipeline_handlers.go`, `context_handlers.go`, `tenancy_handlers.go` | write endpoints go through `submitWrite` |
| Auth / operator boundary | `internal/daemon/auth.go`, `access.go` | identity comes from bearer token only |
| Schema / migrations | `internal/store/migrate.go`, `internal/store/migrations/001_init.sql`…`008_backfill_event_fields.sql` | schema version is `store.SchemaVersion` = 8; token changes bump `ftsTokenVersion` in `store.go` so the FTS projection self-rebuilds |
| Write path | `internal/pipeline/admission.go` -> `atomizer.go` -> `normalize.go` -> `validate.go` -> `commit.go` | redaction happens before persistence |
| Read / context path | `internal/retrieval/fts.go`, `entity.go`, `fusion.go`, `decay.go`, `context.go` | FTS + entity -> RRF -> decay -> budget/fence |
| Lifecycle / prune / reextract | `internal/lifecycle/lifecycle.go`, `internal/store/prune.go` | soft status changes; events retained |
| Export / import | `internal/export/export.go`, `import.go` | `.mem` = SQLite snapshot + JSON manifest |
| MCP | `internal/mcp/mcp.go`, `runtime.go`, `tools.go` | forwards HTTP; never opens SQLite |
| OpenCode plugin | `plugin/src/server.ts` (V2), `index.ts` (V1), `v2-hooks.ts`, `hooks.ts`, `runtime.ts`, `tools.ts` | hooks must register before `tool.transform` |
| Build / test / release | `scripts/*.ps1`, `Makefile` | PowerShell is authoritative; no CI |
| Dependency policy | `deps.allow`, `internal/security/deps_test.go` | exact, read-only audit |

## CODE MAP
`gopls` is not installed in this environment, so reference counts were not measured. Locations are file/symbol based.

| Symbol | Type | Location | Refs | Role |
|--------|------|----------|------|------|
| `main` | func | `cmd/zmem/main.go` | n/a | binary entry |
| `cli.Run` | func | `internal/cli/cli.go` | n/a | parse globals + dispatch commands |
| `daemon.New` | func | `internal/daemon/config.go` | n/a | validate config, construct server |
| `Server.Handler` / `serveHTTP` / `route` | methods | `internal/daemon/server.go` | n/a | HTTP entry and routing |
| `Store.Open` | func | `internal/store/store.go` | n/a | open SQLite, apply migrations |
| `Store.WithWriteTx` | method | `internal/store/write.go` | n/a | sole writer path (`BEGIN IMMEDIATE`) |
| `Admission.Ingest` | method | `internal/pipeline/admission.go` | n/a | validate/redact/idempotent source event |
| `Atomizer.AtomizeSource` | method | `internal/pipeline/atomizer.go` | n/a | rule-based candidates |
| `Committer.BuildAtom` / `Commit` | method | `internal/pipeline/commit.go` | n/a | build/persist atom versions |
| `HybridSearcher.Search` | method | `internal/retrieval/fusion.go` | n/a | FTS + entity RRF |
| `ContextBuilder.Build` | method | `internal/retrieval/context.go` | n/a | budget, dedupe, untrusted fence |
| `Lifecycle.Diff` / `Apply` | method | `internal/lifecycle/lifecycle.go` | n/a | re-extract from source event |
| `zmemServerPlugin.setup` | method | `plugin/src/server.ts` | n/a | V2 entry: hooks, then tools |
| `registerMemoryHooksV2` | func | `plugin/src/v2-hooks.ts` | n/a | session/tool hook registration |

## CONVENTIONS
- Module is bare `zmem`; Go directive is **1.26.0** even though README says 1.25+. Build with `CGO_ENABLED=0`; the only direct dependency is `modernc.org/sqlite`.
- PowerShell 5.1 scripts are the build/release/verification source of truth. `Makefile` only wraps `bootstrap`, `build` (release), `check` (build+vet, no tests), and `clean`. There is no CI config.
- Go tests are package-internal and standard-library-only. Use `t.Helper`, `t.TempDir`, `t.Cleanup`, table-driven `t.Run`; no `t.Parallel`, `t.Skip`, `time.Sleep`, or `-race` in documented gates. Perf gates are `Test*P95`, not Go benchmarks.
- Real SQLite files live under `t.TempDir()`; HTTP tests use `httptest.NewServer(server.Handler())`; process-boundary tests re-exec the test binary with `-test.run=...` and an env gate.
- Error style: package-prefixed sentinels (`store:`, `daemon:`, ...), `fmt.Errorf("<pkg>: <op>: %w", ...)`, `errors.Is/As`, and sanitized CLI JSON errors. Usage exits 2; runtime failures exit 1.
- Docs commands are executable only inside ` ```powershell verify ` blocks. `scripts/verify-docs.ps1` runs README + `docs/*.md` in a temp home and requires 16 named CLI commands.
- Plugin: exact `@opencode-ai/plugin` 1.19.5; V1 default export at `plugin/src/index.ts`, V2 `./server` at `server.ts`; hooks must be registered before `tool.transform`; every hook fails open; context budget is 120 ms; `runtime.json` is re-read per call.
- Dependency changes must update `go.mod`, `go.sum`, and `deps.allow` in the same reviewed change. `deps.allow` is LF-only, trailing newline, exact `go list -m all` graph; checkers never regenerate it.

## ANTI-PATTERNS (THIS PROJECT)
- Never write outside `Store.WithWriteTx`; never open `zmem.db` directly while a healthy daemon owns it.
- Never prune/delete `source_events` or `memory_events`; never hard-delete atom rows (purge is a content scrub that retains the row, source event, and audit events).
- Never derive actor/agent/namespace from client body/query/header values; only the bearer token is identity.
- Never allow a non-loopback bind without TLS; never disable certificate verification.
- Never silently store an unknown `visibility` value as `namespace`; reject it.
- Never add a dependency without updating `deps.allow`; no Postgres/Neo4j/Qdrant/Redis/Docker/Kafka/telemetry/cloud.
- Never inject `trust=tool`/`trust=external` text without the untrusted header and `> ` blockquote; never inject the same context block twice.
- Never leave the V2 plugin tool-only or register hooks after `tool.transform`.
- Never use fixed sleeps, skipped tests, or user real `ZMEM_HOME`/global OpenCode config in tests.
- Never claim encryption at rest, cloud sync, or exhaustive test coverage.

## UNIQUE STYLES
- One binary self-executes as daemon (`zmem daemon`) and MCP (`zmem mcp --stdio`); there is no separate daemon executable.
- `internal/config` is a naming trap: one 8-line constant, not configuration. Real config is `internal/daemon/config.go` + `internal/cli/home.go`.
- `internal/bench` and `internal/security` are test-only packages under `internal/`.
- The plugin is a polyglot subproject and is released separately as a Bun tarball.
- Architecture context partly lives outside the repo: `D:\memory-stack\ARCHITECTURE.md`; `docs/ARCHITECTURE_DIAGRAM.md` is local but currently untracked.

## COMMANDS
```powershell
$env:Path = "C:\Program Files\Go\bin;$env:Path"
$env:CGO_ENABLED = '0'
Set-Location D:\memory-stack\zmem

go build ./...
go vet ./...
go test ./... -count=1
gofmt -l .

Set-Location plugin
bun test
bun run typecheck
Set-Location ..

powershell -NoProfile -ExecutionPolicy Bypass -File scripts/verify-security.ps1
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/verify-docs.ps1
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/release.ps1
```
Target one package/test: `go test ./internal/store -run TestAtomVersionChain -count=1 -v`. Perf only: `go test ./internal/bench -run 'TestSearchP95|TestColdStartP95' -count=1 -v`.

## NOTES
- Go is often not on PATH in this shell; prepend `C:\Program Files\Go\bin` or use the scripts, which add it.
- `go test ./...` includes the 10k/100k benchmark and export round-trip (~35 s); package filters are faster for iteration.
- `verify-docs.ps1` requires `127.0.0.1:7717` to be free and executes doc lines as code.
- `deps.allow` CRLF checkout fails the security audit.
- `plugin/README.md` is stale ("placeholder"): trust `plugin/src`.
- `docs/ARCHITECTURE_DIAGRAM.md` is untracked; decide before release whether to commit it.
- `dist/` is wiped/rebuilt by `release.ps1`; root `zmem.exe` is ignored output.
