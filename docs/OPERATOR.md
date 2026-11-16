# Operator guide

This guide covers the `zmem` binary, the local daemon, backups, the OpenCode
plugin, MCP, and routine troubleshooting. It describes the current v1 behavior.
The binary is local by default: no cloud service, no telemetry, and no
encryption at rest. Loopback binds use plain HTTP; TLS for a non-loopback bind
is opt-in. Read [PRIVACY.md](PRIVACY.md) for the data handling consequences.

## 1. Install

`scripts/release.ps1` produces these files in `dist/`:

```text
zmem-windows-amd64.exe
zmem-windows-arm64.exe
zmem-linux-amd64
zmem-linux-arm64
zmem-darwin-amd64
zmem-darwin-arm64
zmem-opencode-plugin-0.0.0.tgz
checksums.txt
```

`checksums.txt` uses the `<sha256>  <filename>` layout consumed by
`sha256sum -c`, with lowercase hexadecimal digests. Verify before you run a
binary or install the plugin.

Windows:

```powershell
$expected = (Select-String -Path .\checksums.txt -Pattern 'zmem-windows-amd64.exe$').Line.Split()[0]
$actual = (Get-FileHash .\zmem-windows-amd64.exe -Algorithm SHA256).Hash.ToLowerInvariant()
if ($actual -ne $expected) { throw 'checksum mismatch' }
```

Linux and macOS:

```bash
sha256sum -c checksums.txt --ignore-missing
shasum -a 256 -c checksums.txt
install -m 0755 zmem-linux-amd64 ~/.local/bin/mem
```

Put the binary on `PATH` as `zmem` (or `zmem.exe` on Windows). The release binary
has no cgo, database, or service-manager dependency.

## 2. Memory home

Precedence for the CLI:

1. `--home <dir>`
2. `ZMEM_HOME` environment variable
3. `<user home>/.zmem`

The global flag can appear before or after the command:

```powershell
zmem --home D:\memory\core init
zmem init --home D:\memory\core
$env:ZMEM_HOME = 'D:\memory\core'
zmem init
```

The plugin reads `ZMEM_HOME` first and then `MEMORY_HOME`. If another tool in
your environment sets `MEMORY_HOME`, set both variables to the same path when
you use a custom home.

Home layout:

| Path | Purpose |
| --- | --- |
| `zmem.db` | SQLite store in WAL mode |
| `runtime.json` | daemon address, published client `url`, opt-in TLS file paths, pid, and per-agent plaintext tokens |
| `zmem.lock` | exclusive daemon lock |
| `daemon.pid` | running daemon pid |
| `daemon.log` | daemon stdout and stderr |

`zmem init` creates the directory with mode `0700` and the database and runtime
files with mode `0600` where the platform supports it. `runtime.json` contains
bearer tokens in plaintext. Protect the home with operating system permissions
and full disk encryption.

## 3. Initialize

```powershell
zmem init
zmem --home D:\memory\core init
zmem init --json
```

Initialization creates the default namespace, the `main` agent, the database,
and `runtime.json`. It refuses to overwrite an existing initialized home. To
start over, stop the daemon, move the home aside, and run `zmem init` on a new
directory.

## 4. Daemon lifecycle

```powershell
zmem daemon start
zmem daemon status
zmem daemon status --json
zmem daemon stop
```

`daemon start` spawns the detached foreground daemon, waits for a healthy
`/health`, and prints the actual listener address and pid. If a healthy daemon
is already running for the home, the command returns success and reports it.
The default address is `127.0.0.1:7717`. If that port is busy, the daemon binds
an ephemeral loopback port and writes the real address to `runtime.json`.

`daemon status` exits 0 whenever it can report status, including when the
daemon is down. `daemon stop` force-kills the recorded pid and removes
`daemon.pid`. Stopping a daemon that is already down exits non-zero with an
actionable message.

Run the daemon in the foreground for debugging:

```powershell
zmem daemon
```

The foreground path takes the exclusive `zmem.lock` before opening a listener.
A second process that loses the race waits for the winner's `runtime.json` and
exits as an attach instead of opening a second listener.

### Remote TLS (opt-in)

Loopback binds stay on plain HTTP and need no extra flags. A non-loopback
`--addr` is rejected unless you supply both a PEM certificate and its private
key:

```powershell
zmem daemon start --addr 192.168.1.10:7717 `
  --tls-cert C:\memory\certs\server.crt `
  --tls-key C:\memory\certs\server.key
```

`--tls-cert` and `--tls-key` must be supplied together; the server uses TLS 1.2
or newer. The paths and the published `https://` `url` are persisted in
`runtime.json`, so a later `zmem daemon start` (including the plugin's
auto-start) uses the same transport. To return to loopback HTTP, stop the
daemon, remove the `tls_cert`, `tls_key`, and `url` fields from `runtime.json`,
and start with `--addr 127.0.0.1:7717`.

A wildcard or unspecified bind (`0.0.0.0` or `::`) should publish a routable
name. Set `url` in `runtime.json` before the first TLS start when the listener
address is not a client-reachable host:

```json
{
  "version": 1,
  "addr": "0.0.0.0:7717",
  "url": "https://memory.example:7717",
  "tls_cert": "C:/memory/certs/server.crt",
  "tls_key": "C:/memory/certs/server.key",
  "agents": { "main": "<token>" }
}
```

The CLI reads `url` when present and otherwise uses `http://<addr>`; an
`addr`-only file keeps working. The plugin and the MCP bridge accept the same
absolute `url` (http or https) and fall back to `addr`. `zmem daemon status`
probes `/health` with the same scheme. TLS verification is never disabled:
install the issuing CA (or the self-signed certificate itself) in the
operating-system trust store, or use a CA-issued certificate. Install that
trust before `zmem daemon start`; the command itself waits for a verified health
response. Do not expose a plaintext listener to another host, and restrict the
port at the host firewall.

Every request still needs an agent bearer token. The token, not a client-supplied
actor value, selects the agent and namespace; `agents.token_expires_at` and the
disabled flag are enforced server-side on every request. Whole-store
export/import, agent creation and cross-agent management, and namespace
administration require the configured operator identity, which defaults to the
`main` agent token. A subagent token is namespace-scoped and can change only
itself.

Data commands are daemon-aware. If a healthy daemon is present they use HTTP or
HTTPS; otherwise they open `zmem.db` directly. The plugin and the MCP bridge
require a running daemon for tool calls.

## 5. Everyday commands

All commands accept `--json` for one JSON document on stdout. Errors are JSON on
stderr in that mode.

Add a memory:

```powershell
zmem add "Alice prefers dark mode"
"Alice prefers dark mode" | zmem add -
zmem add "Alice prefers dark mode" --json
zmem add "Alice keeps the deploy key private" --visibility private
zmem add "The release checklist is shared" --visibility global
```

Input is trimmed and must contain between 3 and 100000 runes with at least one
letter or digit. The write pipeline redacts known secret patterns before the
source event is stored. The human output is `<atom-id> <status> <text>`; JSON
output includes `source_event_id`, the stored event, created atoms, and a
rejected count.

`--visibility` accepts `private`, `namespace`, or `global` and defaults to
`namespace`. `private` atoms are readable only by the owner until a read share
is granted. Any other value is a usage error; it is never silently stored as
`namespace`.

Search:

```powershell
zmem search "dark mode"
zmem search "dark mode" --limit 5
zmem search "dark mode" --json
```

Search uses BM25 plus entity matching, reciprocal rank fusion, and query-time
decay. By default it returns active atoms whose validity window covers now and
whose TTL has not passed.

Read and list:

```powershell
zmem get <atom-id>
zmem list
zmem list --include-inactive --limit 50
```

Change status:

```powershell
zmem update <atom-id> --status expired
zmem update <atom-id> --status active
```

Allowed statuses are `deleted`, `expired`, and `active`. Setting the status an
atom already has is an error.

Delete and restore:

```powershell
zmem delete <atom-id>
zmem forget <atom-id>
zmem update <atom-id> --status active
```

`delete` and `forget` are the same command. They soft-delete the atom: the row,
its source event, and its audit events remain. Restore with
`update --status active`.

## 6. Export, import, backup, and restore

Only the configured operator identity may export or import the whole store; the
default operator is the `main` agent. A command run with a subagent token
receives `403 forbidden` and the store is left unchanged.

Export writes a `.mem` archive:

```powershell
zmem export .\snapshot.mem
zmem export .\snapshot.mem --json
```

A `.mem` archive is a zip containing `manifest.json` and `zmem.db`. The
manifest records the format version, schema version, per-table counts, and a
size and SHA-256 for every archived file. Export takes a WAL-safe snapshot with
`VACUUM INTO`, verifies it, and installs the archive with a rename. Export
refuses to overwrite an existing destination; there is no `--force` flag on
export, so choose a new filename or remove the old file yourself.

Import replaces a target database:

```powershell
zmem import .\snapshot.mem
zmem import .\snapshot.mem --force
```

Import validates the manifest, entry names, sizes, hashes, format version, and
schema version before it touches the target. A non-empty target is refused
unless `--force` is present. With `--force`, the existing database file set is
copied into a `zmem.db.bak-<timestamp>/` directory beside the target before
replacement, the imported database is opened (migrating older schemas), FTS is
rebuilt, and `PRAGMA integrity_check` runs.

To import into a fresh home you do not have to run `init` first. Create the
directory and import:

```powershell
New-Item -ItemType Directory -Path D:\memory\restored | Out-Null
zmem --home D:\memory\restored import .\snapshot.mem --force
```

Backup choices:

- Logical backup: `zmem export` while the daemon runs. The archive includes
  active, deleted, and expired rows plus source events and audit events.
- File-level backup: stop the daemon first, then copy the whole home or at
  least `zmem.db` with its `-wal` and `-shm` sidecars. A clean stop is
  important because copying a live database can produce an inconsistent set.
- Migration backup: store migrations write `zmem.db.bak-<version>` before a
  schema change. A corrupt database is copied to `zmem.db.bak-corrupt-<timestamp>/`
  before migration refuses to continue.

Restore:

```powershell
zmem daemon stop
zmem import .\snapshot.mem --force
zmem doctor
```

You can also replace `zmem.db` from a file-level backup while the daemon is
stopped, then start the daemon and run `zmem doctor`.

## 7. Reextract a source event

```powershell
zmem reextract --source <source-event-id>
zmem reextract --source <source-event-id> --apply
```

Without `--apply` this is a dry run: it prints added candidates, removed atom
ids, and unchanged atom ids. With `--apply` it commits the new extraction for
that one source event. Get the source event id from `add --json`
(`source_event_id`).

## 8. Doctor

```powershell
zmem doctor
zmem doctor --json
```

`doctor` runs `PRAGMA integrity_check` and reports schema version plus counts for
all atoms, active atoms, and memory events. It exits non-zero when integrity
fails. Human and JSON output also carry a plaintext-at-rest warning and
`encryption_at_rest: false`; v1 does not encrypt the database.

## 9. Prune and retention

```powershell
zmem prune
zmem prune --days 90 --max-atoms 5000 --purge-after 30
zmem prune --json
```

`prune` runs one retention pass over the current namespace: the CLI's default
namespace in direct mode, or the authenticated agent's namespace in daemon
mode. It always soft-expires active atoms whose `expires_at` has passed. The
optional flags add rules:

| Flag | Semantics |
| --- | --- |
| `--days N` | Soft-expire active atoms whose `recorded_at` is more than N days before now. The age basis is the atom's recorded time, not its event time. |
| `--max-atoms N` | After the expiry rules run, soft-expire the oldest active atoms until at most N remain. "Oldest" is `recorded_at` ascending, with the atom id as the tie-break. |
| `--purge-after N` | Scrub the content of atoms with `status = 'deleted'` whose soft-delete transition is more than N days old. |

Flag values must be positive integers. Omit a flag to disable that rule. All
three rules can be combined in one pass.

`--days` also sets the retention window for terminal jobs. When it is absent,
`done`, `failed`, and `canceled` jobs older than 30 days are deleted. Pending
and running jobs are never deleted. Each pass also removes embeddings that no
longer belong to an atom or model.

Expiry never deletes rows. `--days` and `--max-atoms` only change `status` to
`expired` and append one audit event per atom, exactly like `zmem update
--status expired`. Default lists and searches exclude expired atoms, and `list
--include-inactive` shows them.

`--purge-after` is the only flag that destroys content, and it applies only to
atoms that are already `deleted`:

- It replaces `text` and `evidence_span` with `[purged]`, clears the claim,
  qualifiers, and object fields, and removes the atom's FTS row, shares, atom
  links, entity links, and embeddings.
- It keeps the atom row, its `status`, its `source_event_id`, every
  `source_events` row, and every `memory_events` row. Re-extraction from the
  retained source event still works after a purge.
- It is idempotent: a scrubbed atom is skipped by later passes.

`source_events` and `memory_events` are never pruned in v1.

After the write pass, `prune` checkpoints the WAL and runs `VACUUM`. The
reported `database <before> -> <after> bytes` values are the `zmem.db` file
plus its `-wal` sidecar, measured before the pass and after the vacuum. Human
output is `expired N atoms, purged N atoms, deleted N jobs and N embeddings`
followed by the byte line. `--json` returns the same fields plus the expired and
purged atom id lists, `vacuumed`, and `vacuum_error`.

v1 has no automatic background expiration loop wired into the daemon. Run
`zmem prune` on a schedule you control, for example Windows Task Scheduler or
cron. Retention is explicit: source events and audit events are retained until
you remove the database or import a curated archive.

Physical deletion is separate from soft deletion. `delete`, expiry, and
`--days`/`--max-atoms` only change status. Without `--purge-after`, content is
removed physically only when you remove the home or import an archive that does
not contain it. Exports of the current database include inactive and purged
rows, so treat every `.mem` file and backup as a full copy of the store.

## 10. End-to-end verified workflow

The block below runs verbatim in `scripts/verify-docs.ps1` with a temporary
working directory and a temporary `ZMEM_HOME`. It uses an explicit `--home` for
the operator home and a second directory for the import target.

```powershell verify
$opsHome = Join-Path $PWD 'operator-home'
zmem --home $opsHome init
zmem --home $opsHome daemon start
zmem --home $opsHome daemon status --json
$add = zmem --home $opsHome add "The on-call rotation is stored in the team wiki" --json | ConvertFrom-Json
$atom = $add.atoms[0].id
$source = $add.source_event_id
zmem --home $opsHome search "team wiki" --json
zmem --home $opsHome get $atom --json
zmem --home $opsHome list --json
zmem --home $opsHome update $atom --status expired --json
zmem --home $opsHome update $atom --status active --json
zmem --home $opsHome delete $atom --json
zmem --home $opsHome update $atom --status active --json
zmem --home $opsHome export .\operator-snapshot.mem
$importHome = Join-Path $PWD 'import-home'
New-Item -ItemType Directory -Path $importHome | Out-Null
zmem --home $importHome import .\operator-snapshot.mem --force
zmem --home $importHome get $atom --json
zmem --home $opsHome reextract --source $source
zmem --home $opsHome doctor
zmem --home $opsHome prune
$initialized = '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}' | zmem --home $opsHome mcp --stdio
if (($initialized | ConvertFrom-Json).result.serverInfo.name -ne 'zmem') { throw 'MCP initialize failed' }
zmem --home $opsHome daemon stop
```

## 11. OpenCode plugin

The plugin lives in `plugin/` and is also packed into the release tarball. It
targets the pinned `@opencode-ai/plugin` 1.19.5 API. OpenCode 2.2.1 was used for
the end-to-end smoke and is the observed host version.

Install from the repository or from the release tarball:

```powershell
Push-Location plugin
bun install
Pop-Location
```

Configure it with the official `plugins` key. The value is an absolute path to
the package root, the directory containing `package.json`. Use forward slashes
on Windows. Do not edit the user's global config from a script unless the
operator asked for it.

```json
{
  "$schema": "https://opencode.ai/config.json",
  "plugins": [
    "D:/memory-stack/zmem/plugin"
  ]
}
```

The package exports both the V2 server entry (`./server`) and the V1 default
entry (`.`); OpenCode 2.2.1 used the V2 server entry in the smoke. The plugin
adds six tools: `zmem_add`, `zmem_search`, `zmem_get`, `zmem_list`,
`zmem_update`, and `zmem_delete`. It also adds capture hooks that write
through the local daemon.

After the host starts, it writes a capability probe to
`<memory home>/plugin-probe.json`. With a custom home, set `ZMEM_HOME` (and
`MEMORY_HOME` if another tool sets it) to the same path the CLI uses. The probe
contains:

- `hostVersion`: observed host version, for example `2.2.1`
- `pluginApiVersion`: `1.19.5`
- `configKey`: `plugins` when the host config was visible
- `contextAgent` and `chatMessageAgent`: capability flags
- `checkedAt` and `home`

`MEMORY_PROBE_PATH` overrides the probe path. `OPENCODE_CONFIG` or
`OPENCODE_CONFIG_CONTENT` is read only to detect which config key was used. The
plugin never modifies the host config.

The plugin selects the token for the OpenCode agent id from `runtime.json`,
falling back to `main`. Start the daemon before you expect tool calls to work.

## 12. MCP over stdio

The MCP bridge speaks newline-delimited JSON-RPC 2.0 on stdio and forwards tool
calls to the daemon over loopback HTTP. `initialize` does not need the daemon;
tool calls do.

OpenCode local MCP configuration:

```json
{
  "$schema": "https://opencode.ai/config.json",
  "mcp": {
    "zmem": {
      "type": "local",
      "command": ["mem", "mcp", "--stdio"],
      "enabled": true,
      "environment": {
        "ZMEM_HOME": "D:/memory/core"
      }
    }
  }
}
```

Use an absolute path to `zmem` in `command` if it is not on the host `PATH`.
Manual initialize check:

```powershell
'{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}' | zmem mcp --stdio
```

The response is one JSON line with `serverInfo.name` set to `zmem`. The
bridge exposes the same six memory tools as the plugin.

## 13. Troubleshooting

Daemon down:

```powershell
zmem daemon status
zmem daemon start
Get-Content "$env:ZMEM_HOME\daemon.log" -Tail 50
```

CLI data commands still work through direct SQLite access when the daemon is
down. Plugin and MCP tool calls fail until it is healthy.

Port conflict:

The default port is `127.0.0.1:7717`. When it is busy, `daemon start` binds an
ephemeral loopback port and updates `runtime.json`. Check `zmem daemon status`
for the real address. If another memory daemon owns `7717` and answers
`/health`, point this home at a different loopback port before starting:

```powershell
$path = Join-Path $env:ZMEM_HOME 'runtime.json'
$runtime = Get-Content $path -Raw | ConvertFrom-Json
$runtime.addr = '127.0.0.1:7799'
$runtime.PSObject.Properties.Remove('url')
$runtime | ConvertTo-Json -Depth 5 | Set-Content $path
zmem daemon start
```

Lock contention:

`zmem.lock` is an OS-level exclusive lock, not a pid file. A leftover file from a
dead process is harmless because the OS released the lock. If a live daemon
holds it, `daemon start` attaches or reports `daemon_locked` after waiting for
`runtime.json` to become healthy. Check `daemon.log`, then stop the owner with
`zmem daemon stop` or by pid. Do not delete a lock file while its owner runs.

Corrupt database or schema too new:

A corrupt database is copied to `zmem.db.bak-corrupt-<timestamp>/` before the
open refuses to continue. Move the home aside and run `zmem init`, or import a
known-good `.mem` archive. A schema newer than the binary
(`memory store schema is newer than this binary`) means the binary is too old;
install a newer release. Do not edit `PRAGMA user_version` by hand.

Token rotation:

Tokens are plaintext in `runtime.json` and SHA-256 hashes in the database.
The operator identity (default `main`) may rotate any agent's token; a
subagent token may rotate only its own. Rotate the database token and the
configured token together:

1. Generate a new random token.
2. PATCH `/v1/agents/main` with the old token as the bearer credential and
   `{"token":"<new-token>"}` as the body.
3. Write the same token into `runtime.json` under `agents.main`.
4. Restart the daemon so the configured token map reloads.

Until step 4 the old token can still be accepted from the configured map, so
complete the restart. After the restart, only the new token works. Treat every
`.mem` export and every backup of the home as a copy of the token material.

Probe marker missing or stale:

Check that the configured path points at the plugin package root, that the key
is `plugins`, and that the host log shows the plugin loading. Confirm
`ZMEM_HOME` and `MEMORY_HOME` point at the same home the CLI uses. Remove
`plugin-probe.json` and restart the host. `OPENCODE_VERSION` can override the
reported host version, and `MEMORY_PROBE_PATH` changes the file location.

Permissions:

The daemon needs read and write access to the home. On Unix, keep the home at
`0700` and the files at `0600`. On Windows, restrict the folder ACL to the
account that runs the daemon and the host.

## 14. Security and visibility model

- Loopback listeners may use plain HTTP. A non-loopback listener requires TLS
  (`--tls-cert` and `--tls-key` or the persisted `tls_cert`/`tls_key`), uses
  TLS 1.2 or newer, and is advertised to clients through `runtime.json`'s
  `url`. Verification uses the operating-system trust store and is never
  globally disabled. Any process that can read `runtime.json` can present a
  token; TLS protects the transport, not a stolen token.
- Every endpoint except `GET /health` requires a bearer token. The actor and
  namespace always come from the token. A body or header that names another
  actor is rejected, and atom-scoped spoof attempts are audited.
- Agent tokens are stored as SHA-256 hashes in the database and as plaintext in
  `runtime.json` for clients. File permissions are the protection. A token
  whose agent is disabled or whose `agents.token_expires_at` has passed is
  rejected with 401 before any handler runs.
- The configured operator identity (default `main`) is the only token allowed to
  export or import the whole store, create an agent, manage another agent, or
  create a namespace. A non-operator may rotate, update, or delete only itself
  and may get, patch, or delete only its own namespace; another namespace is
  reported as not found. This boundary is derived from the bearer token, not
  from a client-supplied role, and there is no OIDC or role table.
- Visibility is `private` (owner only), `namespace` (agents in the namespace, the
  default for every write), or `global` (every agent). The public write surfaces
  set it explicitly: `zmem add --visibility`, `POST /v1/atoms` (`visibility`), and
  the plugin's `zmem_add` tool. An unknown value is rejected with a usage error
  or `400 invalid_request`; it is never stored as `namespace`. Shares can grant
  read or write access to one atom for one agent and can expire. A private atom
  is owner-only until `POST /v1/shares` grants access; `DELETE /v1/shares/<id>`
  revokes it. Writes require ownership or a write share. Cross-namespace atoms
  the agent cannot read are reported as not found.
- Admission redacts private key blocks, OpenAI-style keys, AWS access key IDs,
  GitHub tokens, bearer tokens, and `api_key` assignments before storage. The
  redaction report stores pattern names and counts, never matched text.
  Redaction is not a guarantee; unknown formats and encoded secrets can pass
  through.
- Context assembly fences atoms with tool or external trust under a quoted
  untrusted header. Tool errors are redacted and length-bounded before they
  become atoms.
- v1 has no encryption at rest and no cloud sync. Use BitLocker, FileVault, or
  LUKS for the volume that holds the home.

## 15. Optional LLM extraction

The daemon can use an OpenAI-compatible chat endpoint for Graphiti-style
entity, edge, and atom extraction. If `MEMORY_LLM_BASE_URL`,
`MEMORY_LLM_API_KEY`, and `MEMORY_LLM_MODEL` are absent, it reads the active
OpenCode `opencode.json` model and provider options automatically. No separate
memory key is needed.

```powershell
$env:MEMORY_LLM_BASE_URL = 'https://your-endpoint.example/v1'
$env:MEMORY_LLM_API_KEY = '...'
$env:MEMORY_LLM_MODEL = 'your-model'
# Optional: auto-detected config defaults to true; set false to only use --llm.
$env:MEMORY_LLM_ALWAYS = 'false'
zmem daemon start
```

With auto-detected OpenCode config, `MEMORY_LLM_ALWAYS` defaults to `true`, so
normal plugin and CLI writes use the LLM. Set it to `false` to keep rule-based
writes unless `--llm` is passed.

Then request LLM extraction explicitly:

```powershell
zmem add "zmem uses SQLite for local storage" --llm
```

The response and CLI shape are the same as a normal add. Extracted atoms keep
their source evidence. Entity and relation rows are written to the graph
tables; invalid evidence is rejected before commit.

If `--llm` is used while LLM settings are absent, the daemon returns
`llm_not_configured`. `--llm` requires a healthy daemon; direct SQLite mode
does not call a model.

The default rule-based extractor remains the fallback when LLM settings are
absent. Chinese FTS segmentation uses the bundled gse dictionary and does not
depend on the LLM endpoint.
