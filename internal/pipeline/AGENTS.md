# internal/pipeline

## OVERVIEW
The write path: source-event admission, redaction, rule atomization, normalization, atomicity/evidence validation, and version-aware commit. See `../../AGENTS.md` for repo-wide gates.

## WHERE TO LOOK
| Stage | File | Notes |
|-------|------|-------|
| Admission / idempotency | `admission.go` | length/noise checks, redaction, content hash, unique `(namespace,idempotency_key)` |
| Secret redaction | `redact.go` | built-in patterns; PEM/OpenAI/AWS/GitHub/bearer/api_key; metadata values too |
| Atomization | `atomizer.go` | preference/decision/task/fact/relation/note; nil gazetteer is safe |
| Normalization | `normalize.go` | predicate policies, entities, dates/numbers, pronouns |
| Validation | `validate.go` | 8 rules; evidence substring/offsets/language; reject or quarantine with reason |
| Commit | `commit.go` | `Committer.BuildAtom`, `Commit`, visibility fallback, version/dedup/conflict |
| E2E | `e2e_test.go` | full pipeline, fixed clock, no goroutines/sleeps |
| Tests | `*_test.go` | admission, atomizer table, normalize, validate, commit/dedup |

## INVARIANTS
- Redaction runs before anything is persisted. Never store raw secrets in `source_events`, atoms, FTS, or metadata values.
- Admission is idempotent on `(namespace_id, idempotency_key)`; a replay returns the existing event and writes nothing.
- Rejected candidates are retained through the source event/report; never silently drop a candidate without an event.
- Evidence must be a substring of the source event with valid offsets; language, multi-claim, pronoun, kind, trust, and score checks follow the fixed validation order.
- `Committer.Visibility` is applied when valid; otherwise the atom is `namespace`. The daemon/CLI must reject unknown visibility before commit.
- Atom commits preserve the version chain, exact-content dedup, single-slot conflict, and supersede-history rules; all inside the store transaction.
- A source event remains available for re-extraction even when every candidate is rejected.

## ANTI-PATTERNS
- Do not persist before redaction or bypass `Admission`.
- Do not silently swallow invalid candidates; carry a `RejectionCode`/reason.
- Do not fabricate or truncate evidence to make validation pass.
- Do not invent entity resolution: a nil gazetteer means relation patterns do not match; fall back to a note.
- Do not write to `store` outside `WithWriteTx`; do not add a second commit path.
- Do not add a new dependency/model call; v1 is offline and rule-based.
- Do not change visibility semantics or claim a `namespace` default when the caller requested `private`/`global`.

## TESTS
- `newTestEnv`, `admission()` and raw DB helpers in `admission_test.go` are shared with redaction tests.
- `TestRuleAtomizerTable` is the canonical table-driven pattern: named cases + global invariants + per-case expectations.
- `TestValidateAtomicity` plants a token in the source and asserts it never appears in rejection reasons.
- `TestE2E` is deterministic: fixed `Now`, no sleeps, no parallel goroutines; failure atomicity is forced by closing the store.
- Tests are package-internal; keep helpers in `_test.go` and use `t.Helper`/`t.Cleanup`.

## COMMANDS
```powershell
go test ./internal/pipeline -count=1
go test ./internal/pipeline -run TestValidateAtomicity -count=1 -v
go test ./internal/pipeline -run 'TestRuleAtomizerTable/date_iso_fact' -count=1 -v
```
