# internal/daemon

## OVERVIEW
Loopback-by-default HTTP/TLS daemon: routing, bearer-token identity, tenancy/visibility, operator boundaries, the single-writer queue, and REST handlers. See `../../AGENTS.md` for repo-wide gates and anti-patterns.

## WHERE TO LOOK
| Task | File | Notes |
|------|------|-------|
| HTTP entry / routes | `server.go` | `Handler` -> `serveHTTP` -> `route`; `/health` is the only unauthenticated endpoint |
| Server lifecycle / TLS | `server.go`, `config.go` | `Run`/`Serve`/`ListenAndServe`; CLI production uses its own listener path |
| Config / runtime.json / bind | `config.go` | `DefaultAddr=127.0.0.1:7717`; TLS cert/key; `BaseURL()`; `OperatorAgent` default `main` |
| Authentication | `auth.go` | SHA-256 token lookup, `agentUsable`, `isOperator`, `requireOperator`, `rejectSpoof` |
| Read/write access | `access.go` | owner, namespace, global, shares; deny audits |
| Single writer | `writer.go` | `WriterQueue`, `submitWrite`, rate limit, queue size 64 |
| Health/doctor/events/atoms/export/import | `handlers.go` | export/import are operator-only; import swaps the store |
| Atom create, prune, reextract | `pipeline_handlers.go` | full pipeline inside one writer submission; prune uses `Store.Prune` |
| Search/context/tool errors | `context_handlers.go` | context block + untrusted fence wiring |
| Namespaces/agents/shares | `tenancy_handlers.go` | operator vs self-service rules |
| Tests | `*_test.go` | REST, TLS remote, sharing, operator, visibility, writer, real-process integration |

## INVARIANTS
- Every endpoint except `GET /health` authenticates a bearer token; actor/namespace/visibility come from the resolved agent, never from body, query, or `X-Agent-ID`.
- `rejectSpoof` rejects any client-supplied actor that disagrees; denial paths must not expose token hashes or SQL.
- All mutations go through `submitWrite` and the writer queue. Do not call write store methods directly from handlers.
- Whole-store export/import, agent create/patch/delete of another agent, and broad namespace administration require the operator (default `main`). A subagent may rotate only its own token.
- Visibility is `private|namespace|global`; an unknown value is a 400, never a silent `namespace` downgrade. Shares grant access; namespace visibility never grants write.
- Non-loopback binds require TLS; loopback remains plain HTTP by default. Never disable certificate verification.
- Errors use the `{"error":{"code","message"}}` envelope and sanitized messages. Exit/HTTP status must come from the existing writer/atom error mappers.
- Import closes and reopens the store; keep the `s.mu` lock/writer barrier ordering intact.

## ANTI-PATTERNS
- Do not add a second auth path or trust a client-supplied agent/namespace.
- Do not bypass `requireOperator` for export/import or cross-agent administration.
- Do not write to SQLite from a handler outside `submitWrite`/`WithWriteTx`.
- Do not bind `0.0.0.0`/`::` without TLS; do not expose plaintext remotely.
- Do not log tokens, token hashes, SQL, or filesystem paths.
- Do not assume `Server.Run`/`Serve` are the production path; `internal/cli/home.go:runDaemonForeground` owns listener startup.
- Do not add sleeps to tests; use `httptest` or the `READY` child-process handshake.

## TESTS
- Fast API tests: `daemon.New(st, Config{Addr:"127.0.0.1:0"})` + `httptest.NewServer(server.Handler())`, helpers in `rest_test.go` (`openRESTStore`, `seedRESTTenants`, `restClient`, `requireAPIError`).
- TLS/token: `remote_test.go` generates a real self-signed cert and asserts handshake, 401/403, spoofing, cross-agent isolation.
- Security boundaries: `operator_test.go` and `visibility_test.go` are the negative/positive matrices.
- Process boundary: `integration_test.go` re-execs the test binary as `TestDaemonProcess` with `MEM_DAEMON_HELPER=1`, waits for `READY <addr>`, force-kills, and verifies recovery.
- Keep new tests package-internal and deterministic; no `t.Parallel`, `t.Skip`, or `time.Sleep`.

## COMMANDS
```powershell
go test ./internal/daemon -count=1
go test ./internal/daemon -run 'TestOperatorBoundary|TestRemoteContract|TestAtomVisibilityCreate' -count=1 -v
go test ./internal/daemon -run TestIntegration -count=1 -v
go test ./internal/daemon -run 'TestIntegration/restart recovery' -count=1 -v
```
