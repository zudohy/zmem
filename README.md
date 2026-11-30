# zmem

Local-first memory system for coding agents. One Go binary, `zmem`, carries the
CLI, the daemon, the REST API, the MCP stdio bridge, the write pipeline, hybrid
retrieval, and the SQLite store. The companion OpenCode TypeScript plugin adds
memory tools and capture hooks. There is no second service runtime and no
Postgres, Neo4j, or Redis dependency.

## New Machine Setup

After cloning this repo and building the binary, check the
[Releases](https://github.com/zudohy/zmem/releases) page for the latest
`zmem-backup-*.mem` file and import it to restore memory data:

```powershell
zmem --home <home> import zmem-backup-<date>.mem
```

If no backup exists, start fresh with `zmem --home <home> init`.

V5.1 adds the fact lifecycle: atoms are classified as mutable `state` or
durable `evergreen` knowledge, staleness is a query-time score (like decay,
never written), and three verification entries (probe match, user confirm,
independent dual-source) refresh `verified_at` to keep state atoms fresh.

Full design: `docs/ARCHITECTURE_V5.zh-CN.md` (V5.1) and `../ARCHITECTURE.md`.

## Project Principles

Four principles drive every design decision and every change in this
repository. They state the commitment; the measured gap between the
commitment and the current code is tracked openly in
[`docs/issues-table.html`](docs/issues-table.html) (48 findings), with the
full analysis and comparison against mature memory systems in
[`docs/ANALYSIS.zh-CN.md`](docs/ANALYSIS.zh-CN.md).

1. **Precise capture and extraction** — memory is distilled, never scraped.
   Quality gates reject mojibake and error-pattern text before extraction;
   redaction must never corrupt code; extraction changes ship with
   regression evaluations; extraction volume is cost-controlled.
2. **Complete memory** — the event layer is complete or honestly lossy.
   Both sides of a conversation are captured; relation fields (`session_id`,
   `occurred_at`) are populated, not parked in metadata JSON; daemon
   outages never silently drop events; contradictions are resolved, not
   co-stored forever; the raw layer stays reachable (searchable and
   re-extractable), never "stored but unretrievable".
3. **Fast, convenient retrieval** — identifier-aware tokenization
   (camelCase/snake_case), multi-signal recall (lexical + entity +
   semantic) with reranking, provenance-carrying injection so the model can
   tell old facts from new, and rich filters (kind, time, trust).
4. **Strong portability** — one static binary with zero service
   dependencies; export/import never destroys data (merge-capable, not
   replace-only); version compatibility between binary and plugin is
   explicit; capture logic stays decoupled from any single host.

A change that advances one principle while quietly violating another is
not done. Trade-offs must be written down where future contributors will
find them.

## Architecture

![zmem 架构图](docs/zmem-architecture.svg)

The diagram is generated, not drawn by hand: `bun scripts/architecture-diagram-v5.mjs`
writes both the excalidraw source and the SVG that renders here.

## Lifecycle

![zmem 记忆生命周期](docs/zmem-lifecycle.svg)

One long prompt, end to end: a plugin hook captures the message, the daemon admits
and redacts it, the atomizer cuts it into claims, validation keeps only the ones
with evidence, and `commit` writes deduplicated atoms into SQLite where the FTS5
triggers index them. Retrieval then fuses BM25 and entity lanes, decays by time,
and injects a fenced block back into the conversation — which bumps
`access_count`. From there an atom can be superseded by a newer fact, expire on
its TTL, be soft-deleted, or stay forever: rows leave the disk only when `purge`
runs after the retention window, and `memory_events` plus a `.mem` archive are
what remain.

Decay is a query-time score, not a write. Regenerate the picture with
`bun scripts/lifecycle-diagram.mjs` — same deterministic, self-checked generator
as the architecture diagram.

### Decay curve

![zmem 遗忘曲线](docs/zmem-decay-curve.svg)

`internal/retrieval/decay.go` multiplies the fused score by
`0.3 + 1.2·e^(−days/30)`, clamped to `[0.3, 1.5]`: a just-recorded atom is
boosted by 50%, a stale one bottoms out at 0.3 and never reaches zero. The day
count runs from `last_accessed`, falling back to `recorded_at` once a read has
been counted, so every retrieval restarts the clock — that is what the dashed
green cycles show. Nothing is written: the multiplier exists only in the
response. Regenerate with `bun scripts/forgetting-curve.mjs`.

## Inspector

`zmem ui` serves a read-only inspector on `127.0.0.1:7718` by default. It proxies
the daemon API server-side, so the browser never receives a bearer token, and it
only reads: no write path is exposed.

The Overview page shows V5.1 health metrics: state atom count, stale atom
count, cross-trust contradiction pairs, and watch probe failures. The Memories
page adds fact-class badges (State/evergreen), staleness indicators, trust
badges, verification status, and quick filter tabs. The detail drawer shows
a staleness gauge with verified_at and corroboration. The Graph page renders
state atoms with an amber outline, stale atoms semi-transparent, and
contradiction edges as dashed red lines.

| Overview | Memories |
| --- | --- |
| ![inspector overview](docs/ui/01-overview.png) | ![inspector memories](docs/ui/02-memories.png) |

| Graph | Runs |
| --- | --- |
| ![inspector graph](docs/ui/03-graph.png) | ![inspector runs](docs/ui/04-runs.png) |

| Run body | Run steps |
| --- | --- |
| ![run result body](docs/ui/05-run-body.png) | ![run steps](docs/ui/05b-run-steps.png) |

The **Runs** tab is read-only process data: each row is one prompt's trajectory, and the right pane lists its tool steps. Step rows are clickable and load the captured result body: oversized tool output is stored truncated (head and tail kept) with the original byte count flagged next to the event id.

The screenshots come from a throwaway copy of a real store: account-related atoms
were removed before capture, and no credentials or account identifiers appear in
them. The copy was deleted afterwards. The last pair was captured on 2026-11-24
against the live local daemon while verifying result-body capture with synthetic
probe commands (`echo`, a multi-thousand-line output, a failing `go test`), and
contains no account identifiers either.

## Status

V4.3 (procedural engine, consolidation verifier, semantic dedup L4, skill
revision, trace API) and V5.1 (fact lifecycle, state classification, query-time
staleness, three verification entries, cross-trust gate, watch observation
channel, classify migration) are implemented. Schema is at v12.

v1 is local by default: loopback binds use plain HTTP. It does not encrypt the
database, does not sync to a cloud, and does not send telemetry. Whole-store
export/import and agent or namespace administration are restricted to the
configured operator identity (default `main`); subagent tokens are
namespace-scoped and can rotate only their own token. A remote bind
requires TLS and a per-agent bearer token; see
[docs/OPERATOR.md](docs/OPERATOR.md#remote-tls-opt-in) and
[docs/SECURITY.md](docs/SECURITY.md) before exposing the daemon. See
[docs/PRIVACY.md](docs/PRIVACY.md) before you store anything sensitive.

The test suite covers the packages in this repository. That is not a claim of
exhaustive coverage, and the documented commands are verified separately by
`scripts/verify-docs.ps1`.

Public write paths (`zmem add`, `POST /v1/atoms`, and the `zmem_add` tool)
accept an explicit visibility of `private`, `namespace` (the default), or
`global`. Unknown values are rejected instead of being silently stored as
`namespace`.

## Quick start

Install a release binary or build from source first, then put `zmem` on `PATH`.
The quick start below assumes a disposable shell and an optional `ZMEM_HOME`.
Every command in the tagged block runs verbatim in
`scripts/verify-docs.ps1` against a temporary memory home.

```powershell verify
zmem init
zmem daemon start
$status = zmem daemon status --json | ConvertFrom-Json
if (-not $status.running) { throw 'daemon is not running' }
$add = zmem add "Alice prefers dark mode" --json | ConvertFrom-Json
$atom = $add.atoms[0].id
zmem search "dark mode" --json
zmem get $atom --json
zmem list --json
zmem update $atom --status expired --json
zmem update $atom --status active --json
zmem delete $atom --json
zmem update $atom --status active --json
zmem daemon stop
```

The default home is `~/.zmem`. Set `ZMEM_HOME` or pass `--home <dir>` to
use another directory. Precedence is `--home`, then `ZMEM_HOME`, then the user
home default.

For installation, daemon management, export and import, the OpenCode plugin,
MCP configuration, and troubleshooting, read [docs/OPERATOR.md](docs/OPERATOR.md).
For the data handling, read [docs/PRIVACY.md](docs/PRIVACY.md). For the threat
model, exact dependency allowlist, and residual risks, read
[docs/SECURITY.md](docs/SECURITY.md). For what the capture layer records today,
why tool output is treated as untrusted, and the proposed schema v2, read
[docs/CAPTURE_DESIGN.zh-CN.md](docs/CAPTURE_DESIGN.zh-CN.md); the file-level
change list is in [docs/REFACTOR_PLAN.zh-CN.md](docs/REFACTOR_PLAN.zh-CN.md)
(both Chinese).

## Layout

```text
cmd/zmem/            single binary entrypoint
internal/cli/       command surface, daemon client, locks, home resolution
internal/config/    reserved for configuration loading
internal/daemon/    HTTP/TLS API (loopback by default), auth, tenancy, writer queue
internal/domain/    atoms, claims, entities, edges, enums, validation
internal/export/    .mem archive export and import
internal/jobs/      durable background job worker
internal/lifecycle/ reextraction and atom lifecycle helpers
internal/mcp/       newline JSON-RPC stdio bridge
internal/pipeline/  admission, redaction, atomization, normalization, commit
internal/retrieval/ BM25, entity, RRF, decay, context assembly
internal/store/     SQLite schema, migrations, FTS5, backups
plugin/             OpenCode TypeScript plugin
docs/               operator guide, privacy note, security audit, capture design, refactor plan
scripts/            bootstrap, release, docs verifier, security verifier, OpenCode smoke
testdata/           fixtures and test databases
```

## Build and verify

Requirements: Go 1.25 or newer (this tree was tested with Go 1.27.3) and Bun 1.4
or newer for the plugin (tested with Bun 1.4.4). No `make` or `gcc` is needed
because the binary is pure Go with `CGO_ENABLED=0`.

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/bootstrap.ps1
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/release.ps1
.\dist\zmem.exe --version
```

The release script cross-compiles six binaries, packs the plugin, and writes
`dist/checksums.txt`.

Run the Go gates and the documentation verifier from the repository root:

```powershell
$env:CGO_ENABLED = '0'
go build ./...
go vet ./...
go test ./... -count=1
gofmt -l .
git status --porcelain
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/verify-docs.ps1
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/verify-security.ps1
```

Run the plugin checks when you change the plugin:

```powershell
Push-Location plugin
bun test
bun run typecheck
Pop-Location
```

## License

Apache-2.0. See `LICENSE`.
