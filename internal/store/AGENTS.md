# internal/store

## OVERVIEW
The SQLite source of truth: connection pragmas, schema v1, FTS5, atom/version persistence, append-only events, tenancy, jobs, backup, and prune. This package depends only on `database/sql` + pure-Go `modernc.org/sqlite`; keep `CGO_ENABLED=0` viable. See `../../AGENTS.md` for repo-wide gates.

## WHERE TO LOOK
| Task | File | Notes |
|------|------|-------|
| Open / pragmas / close | `store.go` | `_txlock=immediate`, WAL, busy_timeout 5000, foreign_keys ON, synchronous NORMAL |
| Transactions / sequence | `write.go` | `WithWriteTx`, package-wide `writeMu`, `NextSeq` uses caller's tx |
| Migrations / schema version | `migrate.go`, `migrations/001_init.sql` | `SchemaVersion=1`; backup before migration; integrity check |
| Atoms / versions / filters | `atoms.go` | `InsertAtom`, `GetAtom`, `ListAtoms`, status transitions, `single_slot` derivation |
| Dedup / conflict / commit | `commit.go` | content hash, single slot, canonical claim, supersede, batch |
| Append-only event log | `events.go` | `memory_events` AUTOINCREMENT, replay, gap detection |
| FTS projection | `fts.go` | triggers/rebuild; derived, rebuildable |
| Entities / edges / links | `entities.go`, `edges.go`, `links.go` | graph projections |
| Agents/namespaces/shares | `tenancy.go`, `agents.go`, `access.go` | token hashes, permissions, audit |
| Jobs / leases | `jobs.go` | durable queue rows |
| Prune / vacuum / retention | `prune.go`, `maintenance.go` | soft expiry, tombstone purge, terminal jobs, orphan embeddings |
| Read helper | `read.go` | lock-free `ReadRows` for pure SELECTs |
| Snapshot / backup | `backup.go`, `maintenance.go` | `VACUUM INTO` for consistent snapshots |
| Tests | `*_test.go` | version chains, concurrency, FTS, migrations, events, entities |

## INVARIANTS
- All writes go through `Store.WithWriteTx`; it holds the process-wide write mutex and starts a `BEGIN IMMEDIATE` transaction. There is no second writer path.
- `NextSeq` must be called inside an existing write transaction; sequence order is assigned by the store, never by client clocks.
- `source_events` and `memory_events` are never pruned or deleted in v1. `memory_events` is append-only and replay detects gaps.
- Atom updates create versions/supersede; they do not destroy history. `ux_memory_atoms_active_content_hash` collapses exact active duplicates; `ux_memory_atoms_active_single_slot` enforces single-cardinality only when the subject has an entity ID (name-only subjects leave it NULL).
- Schema changes require a new migration and a `SchemaVersion` bump; never edit `PRAGMA user_version` manually.
- `--purge-after` scrubs deleted atom content but keeps the atom row, `source_event_id`, source events, and memory events. Keep this tombstone behavior.
- FTS and other projections are rebuildable; do not treat them as the source of truth.
- `VACUUM`/`VACUUM INTO` must run outside `WithWriteTx`; never copy a live DB/WAL as a backup.

## ANTI-PATTERNS
- Do not write with raw `db.Exec` outside `WithWriteTx` (except the documented vacuum/maintenance paths).
- Do not add `DELETE FROM source_events` or `DELETE FROM memory_events`; do not hard-delete atom rows.
- Do not alter the schema without a migration; do not reset `user_version` by hand.
- Do not add a new dependency without updating `deps.allow`; keep the driver pure Go.
- Do not use `time.Sleep` or busy loops in concurrency tests; assert `database is locked` is absent.
- Do not assume the FTS row is authoritative; rebuild it when in doubt.
- Do not store unredacted source text here; redaction is upstream in `internal/pipeline`.

## TESTS
- Fixtures: `newAtomTestStore`/`seedNamespace`/`baseAtom` (`atoms_test.go`), `newJobsTestStore` (`jobs_test.go`), raw `WithWriteTx` seeds when no CRUD API exists.
- Concurrency: `write_test.go` and `atoms_test.go` use `sync.WaitGroup`/atomics; assertions include unique sequences and no `database is locked`.
- Migrations: `migrate_test.go` verifies schema, FTS, backup, corrupt/too-new handling.
- FTS/events/entities: package-local helpers are reused across `_test.go` files; do not move them to non-test packages.

## COMMANDS
```powershell
go test ./internal/store -count=1
go test ./internal/store -run TestAtomVersionChain -count=1 -v
go test ./internal/store -run 'TestSingleSlotNameOnlySubjects|TestEventReplay' -count=1 -v
```
