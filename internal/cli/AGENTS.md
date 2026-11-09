# internal/cli

## OVERVIEW
The `mem` command surface: global-flag parsing, command dispatch, daemon-aware HTTP vs direct-SQLite selection, home/lock management, daemon self-start, and human/JSON output. See `../../AGENTS.md` for repo-wide gates.

## WHERE TO LOOK
| Task | File | Notes |
|------|------|-------|
| Globals / dispatch / exit codes | `cli.go` | `Run`, command map, `--home`/`--json`, usage=2/runtime=1 |
| Command implementations | `commands.go` | init/add/search/get/list/update/delete/export/import/reextract/doctor/prune |
| Home / data mode / daemon | `home.go` | `--home` > `MEM_HOME` > `~/.memory-core`; health probe; lock; self-exec; runtime URL |
| HTTP client | `http.go` | base URL, bearer token, JSON/stream, 15 s timeout, TLS verification |
| Locks / detachment | `lock*.go`, `detach*.go` | build-tagged windows/unix; exclusive daemon lock |
| MCP command | `mcp.go` | `mem mcp --stdio` -> `internal/mcp.Run` |
| Output views | `views.go` | atom/event JSON and human printers |
| Tests | `cli_test.go`, `lock_test.go`, `remote_test.go` | in-process CLI, daemon lock children, TLS health |

## INVARIANTS
- Exit codes: 0 success, 1 runtime/daemon error, 2 usage. Use `failf`/`usagef` and the existing `respond` wrapper.
- Home precedence is fixed: `--home`, then `MEM_HOME`, then `<user home>/.memory-core`. The daemon and plugin must be pointed at the same home.
- Data commands are daemon-aware: if `httpIfHealthy` succeeds, use HTTP with the `main` agent token; otherwise open SQLite directly. Never open the DB while a healthy daemon owns it.
- Daemon start is a self-exec of the same binary with `daemon`; `__serve` is a hidden alias but `daemon start` does not spawn it. Do not rely on the stale `__serve` comment.
- `--addr`, `--tls-cert`, and `--tls-key` are forwarded to the child; runtime.json publishes `addr`/`url` and tokens. `mem init` creates the default namespace and `main` agent.
- JSON/human output must stay in sync; errors are sanitized and never include tokens or DB paths.
- Docs are executable: user-visible command changes should update a ` ```powershell verify ` block and the `verify-docs` coverage list.

## ANTI-PATTERNS
- Do not write via direct SQLite when the daemon is healthy; do not touch a real `~/.memory-core` in tests.
- Do not edit a user's global OpenCode config or project config from CLI code.
- Do not add a command without docs coverage and a JSON view; do not change a command's exit-code class silently.
- Do not add a second daemon process model; use the existing self-exec/lock/runtime path.
- Do not use fixed sleeps to wait for daemon readiness; use `waitForExistingDaemon`/health polling.
- Do not bypass `parseCommandArgs` for flags or ignore `--json` consistency.

## TESTS
- `runCLI(args...)` invokes `Run` in-process; `decodeAs[T]` decodes documents; no subprocess for ordinary commands.
- `TestDaemonCLIHelper` is a child-only test (`MEM_CLI_DAEMON_HELPER=1`), re-executed by `startDaemonChild`; use it for lock/daemon lifecycle tests.
- `remote_test.go` uses `httptest` TLS with an explicit root pool for runtime URL/health tests.
- Tests use temp homes, `t.Setenv`, and `t.Cleanup`; never the real home.

## COMMANDS
```powershell
go test ./internal/cli -count=1
go test ./internal/cli -run TestDaemonLockLifecycle -count=1 -v
go test ./internal/cli -run 'TestTLSHealthProbe|TestRuntimeBaseURL' -count=1 -v
```
