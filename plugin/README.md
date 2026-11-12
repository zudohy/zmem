# memory-core OpenCode plugin

TypeScript/Bun plugin that connects OpenCode to the local `memory-core` daemon.

For installation, V1/V2 entry-point differences, known failures, and
troubleshooting, see:

- [`../docs/PLUGIN_COMPATIBILITY.zh-CN.md`](../docs/PLUGIN_COMPATIBILITY.zh-CN.md)
- [`AGENTS.md`](AGENTS.md)

Quick build and verification:

```powershell
bun run typecheck
bun test
bun run build:v1
```

The V2.2.1 host loads the package root (`src/server.ts`).  
The V1 host must load the generated directory package:

```json
"plugin": [
  "oh-my-openagent@latest",
  "D:/memory-stack/memory-core/plugin/v1"
]
```
