# memory-core 插件 V1/V2 兼容性与新机器安装指南

本文记录 OpenCode V1/V2 接入 memory-core 时实际遇到的问题、根因和解决方案，目标是换电脑或新装环境时可以直接复用，不再重复踩坑。

## 1. 总体目标

```text
一个 memory-core daemon
一个 memory.db
多个 OpenCode Host / Agent / 子 Agent 共用
```

正确拓扑：

```text
OpenCode 2.2.1 Host
  -> plugin/src/server.ts
  -> daemon 127.0.0.1:7717

OpenCode 1.19.5 Host
  -> plugin/v1/index.js
  -> 同一个 daemon 127.0.0.1:7717

        ↓

C:\Users\<user>\.memory-core\memory.db
```

不要让每个 Agent 启一个 daemon，也不要让每个子 Agent 加载一份插件。

---

## 2. 两个 Host 的配置 key 不同

V2 使用：

```json
"plugins": [
  "D:/memory-stack/memory-core/plugin"
]
```

V1 使用：

```json
"plugin": [
  "oh-my-openagent@latest",
  "D:/memory-stack/memory-core/plugin/v1"
]
```

注意：

```text
V2 config key: plugins
V1 config key: plugin
```

不要只改一个配置就认为两边都生效。

---

## 3. 问题一：V2 插件加载失败 `MemoryPluginError`

### 现象

```text
failed to load plugin
SyntaxError: Export named 'MemoryPluginError'
not found in module runtime.ts
```

### 根因

OpenCode 2.2.1 的插件热重载/模块解析在某个版本下对命名导出不稳定；同时 HMR 可能继续持有旧 module graph。

### 解决方案

把 `MemoryPluginError` 改成插件内部类：

```ts
class MemoryPluginError extends Error
```

`hook-core.ts` 和 `hook-util.ts` 不再从 `runtime.ts` 具名导入它，而是按名称判断：

```ts
error instanceof Error && error.name === "MemoryPluginError"
```

并且这类插件代码修改后必须做一次**完整 Host 进程重启**，不能只依赖热重载。

---

## 4. 问题二：V1 加载了 `server.ts`

### 现象

```text
Cannot find module
.../plugin/src/v2-hooks
imported from .../plugin/src/server.ts
```

### 根因

V1 Host 的模块加载器不会自动解析无扩展名的 TypeScript import：

```ts
import { registerMemoryHooksV2 } from "./v2-hooks";
```

V2 的 Bun Host 能解析，V1 的 Host 不能。

### 解决方案

不要直接把 V1 指向 TypeScript 包目录，而是构建单文件 V1 入口：

```powershell
cd D:\memory-stack\memory-core\plugin
bun run build:v1
```

生成：

```text
plugin/v1/index.js
```

它把 `server.ts`、`v2-hooks.ts` 等依赖全部打进一个文件。

V1 配置指向目录：

```json
"plugin": [
  "oh-my-openagent@latest",
  "D:/memory-stack/memory-core/plugin/v1"
]
```

注意：**V1 配置的路径必须是目录，不能是 `v1/index.js` 文件。**

错误：

```text
configured plugin path must be a directory
```

---

## 5. 问题三：V1 默认导出形态不一致

不同 V1/宿主进程实际出现过三种要求：

```text
{ id, server }
{ id, setup }
{ id, effect }
```

### 解决方案

使用统一入口 `src/v1-entry.ts`，同时导出：

```ts
{
  id: "memory-core",
  server: MemoryClientPlugin,
  setup: v2Setup,
  effect: v2Setup,
}
```

这样：

```text
需要 server() 的 Host -> V1 hooks + tools
需要 setup() 的 Host -> V2 server setup
需要 effect() 的 Host -> V2 server setup
```

构建：

```powershell
bun run build:v1
```

当前 `plugin/v1/index.js` 应同时满足：

```text
p.id === "memory-core"
typeof p.server === "function"
typeof p.setup === "function"
typeof p.effect === "function"
```

---

## 6. 问题四：V1 hook 注入了，但内容是错的

### 现象

```text
v1_transform_enter
v1_transform_fetch
v1_transform_injected text_length=517
```

模型仍然回答“没有 Memory Inspector 信息”。

### 根因

用户 prompt：

```text
不要调用任何工具。只根据当前上下文里的记忆回答：
Memory Inspector 默认监听地址和端口是什么？
只输出地址和端口。
```

旧 `searchQuery()` 取了第一句：

```text
不要调用任何工具
```

把指令当成了检索词，导致注入的是无关的 517 字符。

### 解决方案

`searchQuery()` 现在会：

```text
按 . ? ! 。 ！ ？ ； 换行 分段
去掉“不要/请/只/回答/输出/调用/根据”等指令段
去掉“回答：”之前的前缀
优先使用真实问题段
```

正确查询：

```text
Memory Inspector 默认监听地址和端口是什么
```

验证结果：

```text
ctx_len = 12584
has7718 = true
```

V1 的 `experimental.chat.messages.transform` 只在没有 marker 时注入，所以修改查询后必须新建 session，旧 session 已有 marker 不会重新注入。

---

## 7. 问题五：401 authentication required

### 现象

```text
memory_list -> 401
daemonCode: unauthorized
```

### 根因

`runtime.json` 有 Agent token：

```text
main
build
general
plan
```

但数据库 `agents` 表只有：

```text
main
```

插件按 `context.agent` 选择 token：

```text
build -> runtime.agents.build
  -> daemon 找到 token
  -> DB 查不到 build agent
  -> 401
```

### 解决方案

为 runtime 中存在的 Agent 补建 DB agent：

```powershell
# 通过 /v1/agents 创建 build/general/plan
# token 使用 runtime.json 中已有值
```

如果暂时不补建，也可以让插件在 token 不存在时 fallback 到 `main`。当前插件已经支持 fallback：

```text
requested agent token 不存在 -> main token
```

但要注意：

```text
fallback main 会写入 main 归因
不会保留 build/general/plan 的 Agent 归因
```

新机器正常 `mem init` 默认只有 main，因此不会天然出现 401。  
复制旧 `.memory-core`，尤其是只复制 `runtime.json` 而不同步 agents 表时，可能复现 401。

---

## 8. 问题六：V2 `server.ts` 被重复 setup

### 目标

`server.ts` 由 **OpenCode Host 的 Plugin Manager** 加载一次，不由 Agent 或子 Agent 加载。

### 实现

`src/server.ts` 使用 Host 级单例：

```ts
export function createMemoryCoreServerPlugin(): V2Plugin {
  let setupPromise: Promise<void> | undefined;
  return {
    id: "memory-core",
    setup(context) {
      if (setupPromise) return setupPromise;
      setupPromise = initialize(context);
      return setupPromise;
    },
  };
}

export const memoryCoreServerPlugin = createMemoryCoreServerPlugin();
```

效果：

```text
main Agent
build Agent
general Agent
plan Agent
  -> 同一个 plugin instance
  -> 同一套 hooks/tools
  -> 各自通过 context.agent 选择 token
  -> 同一个 daemon
```

`setup()` 只执行一次；重复调用复用同一个 promise，并记录：

```text
setup_reused
```

---

## 9. 问题七：`configKey: unknown`

`plugin-probe.json` 里的：

```json
"configKey": "unknown"
```

**不是注入失败原因。**

它只表示宿主没有把 resolved config key 暴露给插件。真正的 daemon 地址和 token 来自：

```text
~/.memory-core/runtime.json
```

不要因为 `configKey: unknown` 去改 token 或 daemon 地址。

---

## 10. 问题八：`integrity_check_failed` 但 SQLite 实际是 ok

### 现象

```text
doctor -> integrity_check_failed
```

但直接执行：

```sql
PRAGMA integrity_check;
```

返回：

```text
ok
```

### 当前处理

停止并重新启动 daemon 后恢复：

```powershell
mem daemon stop
mem daemon start
```

这说明是旧 daemon 连接的瞬时状态，不是磁盘数据库损坏。重启后：

```text
status: ok
integrity: ok
```

---

## 11. 新电脑安装清单

### 1. 安装 mem 二进制

```powershell
go build -o dist/mem-ui.exe ./cmd/mem
```

或使用 release 产物。

### 2. 初始化 memory home

```powershell
mem --home "$env:USERPROFILE\.memory-core" init
```

默认只创建 `main` agent。

### 3. 启动唯一 daemon

```powershell
mem --home "$env:USERPROFILE\.memory-core" daemon start
```

验证：

```powershell
mem --home "$env:USERPROFILE\.memory-core" --json doctor
```

### 4. 配置 V2 Host

配置 `~/.config/opencode/opencode.json`：

```json
"plugins": [
  "D:/memory-stack/memory-core/plugin"
]
```

### 5. 配置 V1 Host

构建：

```powershell
cd D:\memory-stack\memory-core\plugin
bun run build:v1
```

配置 V1：

```json
"plugin": [
  "oh-my-openagent@latest",
  "D:/memory-stack/memory-core/plugin/v1"
]
```

### 6. 统一 memory home

V1 和 V2 都使用：

```text
C:\Users\<user>\.memory-core
```

如果设置环境变量：

```powershell
$env:MEMORY_HOME = "$env:USERPROFILE\.memory-core"
```

### 7. 配置 LLM

V2.2.1 的 provider/model/apiKey 需要在新机器上重新配置，不会从 Git 仓库带过去。

### 8. 完整重启 Host

插件代码、入口、hook 修改后必须完整退出 Host 进程，而不是只关闭窗口：

```powershell
Get-Process OpenCode,opencode-cli -ErrorAction SilentlyContinue |
  Stop-Process -Force
```

然后启动对应版本。

---

## 12. 验证命令

### 检查插件加载

```powershell
Get-Content "$env:USERPROFILE\.memory-core\plugin-probe.json" -Raw
Get-Content "$env:USERPROFILE\.memory-core\plugin-trace.jsonl" -Tail 30
```

V2 期望：

```text
setup_start
probe_written
session_hook_registered: prompt/context/compaction
hooks_registered
setup_complete
```

V1 期望：

```text
v1_server_start
v1_hooks_registered
v1_chat_message
v1_transform_enter marker:false
v1_transform_fetch
v1_transform_injected
```

### 检查 token

```powershell
# 对 main/build/general/plan 分别调用 GET /v1/atoms?limit=1
# 期望全部 HTTP 200
```

### 检查记忆

```text
memory_list
memory_search("Memory Inspector")
```

---

## 13. 常见错误对照表

| 错误 | 原因 | 处理 |
|---|---|---|
| `MemoryPluginError not found` | 旧 module graph / 命名导出 | 完整重启 Host；保持内部类模式 |
| `Cannot find module ./v2-hooks` | V1 加载 server.ts | 使用 `bun run build:v1` 的单文件入口 |
| `configured plugin path must be a directory` | V1 配置指向文件 | 改为指向 `plugin/v1` 目录 |
| `must export id/effect/setup` | V1 入口形态不匹配 | 使用统一 `v1-entry.ts` |
| `must default export object with server()` | Host 使用 server 形态 | 统一入口同时提供 `server/setup/effect` |
| `401 unauthorized` | runtime token 没有 DB agent | 补建 agent 或 fallback main |
| `context empty` | 查询被指令句污染 | 使用修正后的 `searchQuery()` |
| `marker:true` 但仍无记忆 | 旧 session 已注入旧 context | 新建 session |
| `integrity_check_failed` 但 SQLite ok | 旧 daemon 连接状态 | 重启 daemon |
| `configKey: unknown` | 宿主未暴露配置 key | 忽略，不是注入失败原因 |

---

## 14. 不要做的事

```text
不要给每个 Agent 启一个 daemon
不要把 runtime.json 明文 token 提交到 GitHub
不要把 V1 指向 server.ts
不要把 V1 配置指向单个 .js 文件
不要用旧 session 验证新的 context 注入
不要在插件代码修改后只靠热重载
不要因为 configKey unknown 改 daemon 地址
```

---

## 15. 当前实现来源

```text
plugin/src/index.ts      V1 hooks/tools 源入口
plugin/src/v1-entry.ts   V1/V2 兼容统一入口
plugin/src/server.ts     V2 Host 级单例入口
plugin/v1/index.js       构建产物，V1 Host 实际加载
plugin/v1/package.json   V1 目录包声明
```

构建命令：

```powershell
cd D:\memory-stack\memory-core\plugin
bun run build:v1
bun run typecheck
bun test
```
