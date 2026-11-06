# Privacy note

This note describes what memory-core stores, where it goes, and what it does not
protect. It applies to `mem` v1 and the bundled OpenCode plugin.

## Plaintext at rest

The database, `runtime.json`, exports, and backups are plaintext. The SQLite
file is not encrypted. `runtime.json` contains per-agent bearer tokens in
plaintext. File permissions and operating system accounts are the only access
controls inside the machine.

Use full disk encryption for the volume that holds the memory home:

- Windows: BitLocker
- macOS: FileVault
- Linux: LUKS

Full disk encryption protects data when the machine is off or the disk is
removed. It does not protect against malware, another process running as the
same user, an administrator, or a live session that can read the home.

There is no encryption at rest in v1.

## Local only, offline

The daemon binds only a loopback address. The plugin and the MCP bridge talk to
that local daemon. The CLI talks to the daemon or opens the SQLite file
directly. There is no cloud backend, no account, no remote API, and no outbound
network call in the normal command path.

The binary does not need a network connection to initialize, add memories,
search, export, import, run doctor, or prune. Install and plugin dependency
resolution are separate steps and use whatever network access your package
manager has.

There is no cloud sync in v1.

## No telemetry

memory-core does not send telemetry, analytics, crash reports, usage counters,
or diagnostic data to the project or to a third party. There is no telemetry
endpoint to disable. The daemon log stays in the home directory and is written
only for local debugging.

## What is stored

The home directory can contain:

- source events: the admitted text after redaction, metadata, a content hash,
  and a redaction report with pattern names and counts
- atoms: extracted memories, claims, evidence spans, trust, confidence,
  importance, status, validity, and timestamps
- entities, edges, atom links, audit events, jobs, namespaces, agents, and
  shares
- `runtime.json` with plaintext agent tokens
- `daemon.log`, `daemon.pid`, and `mem.lock`
- `.mem` exports, migration backups, and import backups
- `plugin-probe.json` written by the OpenCode plugin

Treat the whole home as sensitive. It can contain preferences, decisions,
project details, source text, and any personal data you chose to record.

## Redaction limits

The write pipeline redacts known patterns before the source event is stored:

- PEM private key blocks
- OpenAI-style `sk-` keys
- AWS access key IDs
- GitHub `ghp_` tokens
- bearer tokens
- `api_key`, `api-key`, and `apikey` assignments

Metadata values and tool error text go through the same redactor. The
redaction report records only pattern names and counts, never the matched
text.

This is a safety net, not a guarantee. Unknown token formats, encoded or
split secrets, secrets in screenshots or binary attachments, passwords in
prose, and data that does not match a pattern can be stored. Do not record
secrets you would not keep in a plaintext file. If a secret does reach the
store, treat it as exposed, rotate it, and remove the data as described below.

## Retention, deletion, and exports

`delete`, `forget`, `update --status deleted`, and `update --status expired`
are soft operations. They change the atom's status and add audit events. The
row, its source event, and its history remain in the database.

`prune` soft-expires atoms whose `expires_at` has passed. It does not remove
rows. Source events and memory events are retained until the database is
removed or replaced.

Default lists and searches hide inactive atoms, but the data is still present
and readable with `list --include-inactive`, direct SQLite access, or an
export.

Exports are full database snapshots. A `.mem` archive can include active,
deleted, and expired atoms, source events, audit events, and agent token
hashes. Migration backups (`memory.db.bak-*`), corrupt backups
(`memory.db.bak-corrupt-*`), and import backups
(`memory.db.bak-<timestamp>`) are also full copies.

To remove data physically:

1. Stop the daemon.
2. Remove the home directory, or import an archive built from a database that
   does not contain the rows.
3. Remove every export and backup that holds the old data.
4. Rotate agent tokens if `runtime.json` or a backup was exposed.
5. Run `mem doctor` on the replacement and verify the result.

There is no per-atom secure erase and no guarantee that deleted pages are
overwritten inside the SQLite file.

## Tokens and access

Agent tokens are bearer credentials. The database stores SHA-256 hashes; the
local `runtime.json` stores the plaintext values so the CLI, plugin, and MCP
bridge can authenticate. Anyone who can read the home can read the tokens and
act as the agent until you rotate them.

The daemon accepts only loopback connections and rejects a request that names a
different actor than the token. Visibility is private, namespace, or global,
and shares can grant read or write access to one atom for one agent. New atoms
default to `namespace`; a client can request `private` (owner only until a share
is granted) or `global` through `mem add --visibility`, `POST /v1/atoms`, or the
plugin. Those rules limit accidental sharing between agents. They do not protect
against a local user or process that can read the database directly.

## Summary

- No encryption at rest. Use BitLocker, FileVault, or LUKS.
- No cloud sync.
- No telemetry.
- No outbound network in the normal local path.
- Redaction reduces known secrets but cannot guarantee removal.
- Soft delete and prune do not erase data. Exports and backups keep copies.
- Treat the home, every `.mem` file, and every backup as sensitive.
