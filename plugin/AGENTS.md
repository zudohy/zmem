# plugin

## OVERVIEW
Separate Bun/TypeScript package loaded by OpenCode. It exposes six memory tools plus automatic capture/context/compaction/tool-error hooks. No Go code belongs here; no plugin code belongs in `cmd/` or `internal/`. See `../AGENTS.md` for repo-wide gates.

## WHERE TO LOOK
| Task | File | Notes |
|------|------|-------|
| Package exports | `package.json` | `"."` -> `src/index.ts` (V1), `"./server"` -> `src/server.ts` (V2) |
| V1 entry | `src/index.ts` | default async `Plugin`; `config`, `tool: tools`, `...createMemoryHooks()`; bundled `v1/index.js` is the host-facing V1 file |
| V2 entry | `src/server.ts` | host-level singleton `{id:"memory-core", setup}`; hooks first, then `tool.transform`; setup runs once per host |
| V1 hooks | `src/hooks.ts` | `chat.message`, `experimental.chat.messages.transform`, `experimental.session.compacting`, `tool.execute.after` |
| V2 hooks | `src/v2-hooks.ts` | `session.prompt/context/compaction`, `tool.execute.after` |
| Shared core | `src/hook-core.ts` | capture/context/tool-error, dedupe sets, 800 ms budget, one spawn attempt |
| Shared utilities | `src/hook-util.ts` | marker, keys, search shaping, trace, bounds |
| Runtime/client | `src/runtime.ts` | runtime.json per call, token selection, fetch, 5 s timeout, envelopes |
| Tools | `src/tools.ts` | six tool schemas |
| Probe | `src/probe.ts` | `plugin-probe.json`, API/host/config-key detection |
| Tests | `src/plugin.test.ts`, `src/hooks.test.ts` | fake daemon, env isolation, schema, V2 hooks |

## INVARIANTS
- OpenCode 2.2.1 loads `./server`; V1 hosts load `.`. Keep both paths functional and sharing the same tools/core.
- In V2 `setup`, register `registerMemoryHooksV2(context)` **before** `context.tool.transform`; on 2.2.1, hooks registered after transform are not invoked.
- V2 `server.ts` is a host-level singleton. `setup` must be idempotent; agents share one plugin instance and one daemon. Per-agent state belongs in `context.agent`, never in module globals.
- V2 must not be tool-only: the loaded entry must register the four hooks and the six tools.
- `runtime.json` is re-read on every call; `url` wins over `addr`; token selection is by `ToolContext.agent` id, then `main`, then first token.
- All hooks fail open: no unhandled throw, no blocking the turn; context budget is 800 ms; daemon-down injects nothing.
- Tool failures use explicit signals only (`metadata.error` or a strict output prefix); never scan source/file payloads for `error:`. A tool-error atom stores the 500-character summary, not the full raw output; the 8000-character daemon cap remains a final guard.
- Context uses `## Memory Context`, is injected once per prompt key, and never stores the block in conversation history. Tool/external content stays under the untrusted header and `> ` blockquote.
- Requests use bearer auth, JSON envelopes `{ok:true,data}` / `{ok:false,error:{code,message,status?,daemonCode?}}`, and 5 s timeout. Never disable TLS verification.
- Probe failure is diagnostic only (`console.error`); it must not block tool loading.

## ANTI-PATTERNS
- Do not ship a tools-only V2 plugin or move hook registration after `tool.transform`.
- Do not claim V1 hooks are loaded by a V2 host; verify the actual entrypoint.
- Do not add a second dependency or widen the pinned `@opencode-ai/plugin` 1.19.5 range.
- Do not mutate global OpenCode/user config or use the real `MEM_HOME` in tests.
- Do not run `bun test --concurrent`: tests mutate `process.env` and must stay serial.
- Do not inject unfenced untrusted text, duplicate the memory block, or write it into stored history.
- Do not add `InsecureSkipVerify` or any global TLS bypass.
- Do not let a hook throw into OpenCode; catch and return.

## TESTS
- `bun:test` only; fake daemon via `Bun.serve({hostname:"127.0.0.1", port:0, fetch})`.
- Snapshot/restore `MEM_HOME`, `MEMORY_HOME`, `MEMORY_PROBE_PATH`, `OPENCODE_VERSION`, `OPENCODE_CONFIG`; remove temp homes/servers in `afterEach`/`afterAll`.
- `plugin.test.ts` covers schemas, six tools, token routing, runtime URL precedence, errors, probe, V2 hooks, and idempotent host setup.
- `hooks.test.ts` covers idempotent capture, once-only injection, fence, compaction, tool errors, fail-open timing, FTS query shaping.
- Real-host acceptance is in `../scripts/opencode-hooks-smoke.ps1`; it uses temp XDG/config and checks the real config hash.

## COMMANDS
```powershell
bun test
bun test src/plugin.test.ts
bun test -t "tools against a fake daemon"
bun run typecheck
# from repo root, real host:
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/opencode-hooks-smoke.ps1
```
