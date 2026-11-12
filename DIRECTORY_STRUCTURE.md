# memory-core 目录结构

> 项目：`D:\memory-stack\memory-core`  
> 当前提交：`c8f87d1`  
> 说明：本文件只描述代码与文档目录，不包含 `dist/`、`node_modules/` 等生成物。

## 总览

```text
memory-core/
├── AGENTS.md                    # 分层 Agent 导航入口（根）
├── DIRECTORY_STRUCTURE.md       # 本文件
├── README.md                    # 项目说明、快速开始、构建/验证
├── go.mod / go.sum              # Go module: memory-core
├── deps.allow                   # 精确 Go module allowlist
├── Makefile                     # 仅包装 PowerShell 脚本
├── LICENSE                      # Apache-2.0
│
├── cmd/
│   └── mem/
│       └── main.go              # 唯一二进制入口；调用 internal/cli
│
├── internal/                    # 全部 Go 业务逻辑
│
├── plugin/                      # OpenCode Bun/TypeScript 插件
│
├── docs/                        # 运维、隐私、安全、架构图
│
├── scripts/                     # 构建、验证、发布、smoke
│
└── testdata/                    # 顶层仅 .gitkeep；真实 fixtures 在各 package 内
```

## 顶层文件

| 文件 | 作用 |
|---|---|
| `AGENTS.md` | 根目录 Agent 知识库：结构、代码地图、约定、反模式、命令 |
| `README.md` | 对外项目说明、快速开始、状态、layout、构建与验证命令 |
| `go.mod` | 模块 `memory-core`；Go 1.26.0；唯一直接依赖 `modernc.org/sqlite` |
| `go.sum` | Go 依赖校验和 |
| `deps.allow` | 精确依赖 allowlist；`TestDepsAllowlist` 和 `verify-security.ps1` 只读校验 |
| `Makefile` | `bootstrap/build/check/clean` 包装器；PowerShell 脚本才是事实来源 |
| `LICENSE` | Apache-2.0 |
| `DIRECTORY_STRUCTURE.md` | 当前目录结构说明 |

## `cmd/`

```text
cmd/
└── mem/
    └── main.go
```

- `main.go` 是唯一的 `package main`。
- 只负责：注入 `version/commit/date` 变量，调用 `cli.Run`，返回退出码。
- 真正的应用入口在 `internal/cli`，不是 `cmd/`。

## `internal/`

```text
internal/
├── bench/                       # 性能基准（测试专用，无生产代码）
│   ├── bench_test.go            # 10k atoms / 100k events / 200 queries
│   └── cold_test.go             # 20 次 daemon 冷启动
│
├── cli/                         # 命令面 + daemon 客户端
│   ├── cli.go                   # Run、全局参数、命令分发、退出码
│   ├── commands.go              # init/add/search/get/list/update/delete/export/import/reextract/doctor/prune
│   ├── home.go                  # --home/MEM_HOME、runtime.json、daemon start/stop/status、单实例锁
│   ├── http.go                  # daemon HTTP 客户端、bearer token、TLS 校验
│   ├── lock.go / lock_*.go      # 进程级 daemon 锁（Windows/Unix）
│   ├── detach.go / detach_*.go  # daemon 子进程分离（Windows/Unix）
│   ├── mcp.go                   # mem mcp --stdio
│   ├── views.go                 # JSON/人类可读输出结构
│   ├── cli_test.go
│   ├── lock_test.go
│   └── remote_test.go
│
├── config/                      # 注意：不是配置加载器
│   └── notice.go                # 仅 PlaintextAtRestWarning 常量
│
├── daemon/                      # HTTP/TLS API、认证、租户、写队列
│   ├── server.go                # Handler/serveHTTP/route/Run/Serve/Close
│   ├── config.go                # Config、RuntimeConfig、TLS、bind 校验、operator
│   ├── auth.go                  # token -> agent、expiry/disabled、operator、spoof
│   ├── access.go                # visibility/share 读授权、拒绝审计
│   ├── writer.go                # 单写者队列、限流、submitWrite
│   ├── handlers.go              # health/doctor/events/atoms/export/import
│   ├── pipeline_handlers.go     # atom create、prune、reextract
│   ├── context_handlers.go      # search/context/tool-errors
│   ├── tenancy_handlers.go      # namespaces/agents/shares
│   ├── attribution.go           # MainAgentID、本地 actor 解析
│   └── *_test.go                # REST、TLS、sharing、operator、visibility、writer、integration
│
├── store/                       # SQLite 源数据层
│   ├── store.go                 # Open/Close、DSN/pragmas
│   ├── write.go                 # WithWriteTx、BEGIN IMMEDIATE、writeMu、NextSeq
│   ├── migrate.go               # schema version、迁移、备份
│   ├── migrations/
│   │   └── 001_init.sql         # 全部表、索引、FTS5
│   ├── atoms.go                 # atom/version/status/single_slot
│   ├── commit.go                # dedup/conflict/supersede/commit
│   ├── events.go                # append-only memory_events/replay
│   ├── source_events.go         # source event 读写
│   ├── fts.go                   # FTS5 触发/重建
│   ├── entities.go / edges.go / links.go
│   ├── tenancy.go / agents.go / access.go
│   ├── jobs.go                  # durable jobs
│   ├── prune.go                 # retention/purge/vacuum 报告
│   ├── maintenance.go           # IntegrityCheck/VacuumInto/Vacuum
│   ├── backup.go                # WAL-safe 备份
│   ├── read.go                  # 无写锁 ReadRows
│   └── *_test.go
│
├── pipeline/                    # 写入链路
│   ├── admission.go             # 长度/噪声/脱敏/幂等/source event
│   ├── redact.go                # 密钥脱敏 pattern
│   ├── atomizer.go              # 规则 atomizer（含可选 Gazetteer）
│   ├── normalize.go             # claim/entity/date/number/pronoun 归一化
│   ├── validate.go              # 原子性、证据、语言校验
│   ├── commit.go                # BuildAtom/Commit、visibility
│   └── *_test.go                # admission/atomizer/normalize/validate/commit/e2e
│
├── retrieval/                   # 读取链路
│   ├── fts.go                   # FTS5 BM25 lane
│   ├── entity.go                # entity/graph lane
│   ├── fusion.go                # RRF / HybridSearcher
│   ├── decay.go                 # query-time decay
│   ├── context.go               # context assembly、budget、dedupe、untrusted fence
│   └── *_test.go
│
├── lifecycle/                   # 生命周期与重抽取
│   ├── lifecycle.go             # delete/expire/restore/history/diff/apply
│   ├── prune_test.go
│   └── reextract_test.go
│
├── export/                      # .mem 档案
│   ├── export.go                # VACUUM INTO + manifest + zip
│   ├── import.go                # 校验/备份/替换/重建 FTS
│   ├── errors.go
│   └── export_test.go
│
├── jobs/                        # 后台任务
│   ├── worker.go                # lease/claim/retry/backoff
│   └── jobs_test.go
│
├── mcp/                         # MCP stdio 桥
│   ├── mcp.go                   # JSON-RPC loop/handle/dispatch
│   ├── runtime.go               # 读取 runtime.json、HTTP 转发
│   ├── tools.go                 # tools/list、tools/call
│   ├── mcp_test.go              # external package mcp_test
│   └── runtime_url_test.go
│
├── domain/                      # 纯领域模型
│   ├── types.go                 # Atom/Claim/Entity/Edge/SourceEvent/Share/Job...
│   ├── enums.go                 # Kind/Status/Trust/Visibility/Cardinality...
│   ├── validate.go              # 领域不变式
│   ├── errors.go                # 领域 sentinel/ValidationError
│   └── validate_test.go
│
└── security/                    # 安全审计（测试专用）
    ├── doc.go                   # 仅 package 文档
    ├── deps_test.go             # deps.allow 精确匹配
    ├── archive_test.go          # .mem secret scan
    ├── injection_test.go        # prompt-injection fence
    ├── offline_test.go          # dead-proxy 离线流
    ├── doctor_test.go           # plaintext warning
    └── helpers_test.go
```

## `plugin/`

```text
plugin/
├── package.json                 # private ESM；"." -> src/index.ts；"./server" -> src/server.ts
├── tsconfig.json                # ESNext、bundler、strict、noEmit、bun-types
├── bun.lock
├── README.md                    # 内容偏旧，实际以 src/ 为准
└── src/
    ├── index.ts                 # V1 默认 Plugin：config + tools + hooks
    ├── server.ts                # V2 {id:"memory-core", setup}：hooks 先于 tool.transform
    ├── hooks.ts                 # V1 hook 适配器
    ├── v2-hooks.ts              # V2 session.prompt/context/compaction + tool.execute.after
    ├── hook-core.ts             # 捕获/上下文/工具错误共享核心
    ├── hook-util.ts             # marker/key/trace/search shaping/bounds
    ├── runtime.ts               # runtime.json、agent token、HTTP client、tool envelope
    ├── tools.ts                 # memory_add/search/get/list/update/delete
    ├── probe.ts                 # plugin-probe.json、host/config 检测
    ├── plugin.test.ts
    └── hooks.test.ts
```

## `docs/`

```text
docs/
├── OPERATOR.md                  # 安装、daemon、CLI、export/import、插件/MCP、排障
├── PRIVACY.md                   # 明文存储、无云、无 telemetry、脱敏限制
├── SECURITY.md                  # 威胁模型、TLS/token、依赖 allowlist、残余风险
└── ARCHITECTURE_DIAGRAM.md      # 10 张 Mermaid 架构图（上下文、组件、写/读时序、ER、生命周期等）
```

## `scripts/`

```text
scripts/
├── bootstrap.ps1                # 检查 Go/Bun；只打印安装提示，不自动安装
├── release.ps1                  # 6 平台构建 + 插件 tgz + checksums
├── verify-docs.ps1              # 执行 README/docs 的 powershell verify 块
├── verify-security.ps1          # allowlist、离线、脱敏、secret scan、build/vet/gofmt
├── opencode-smoke.ps1           # 真实 OpenCode 工具端到端
└── opencode-hooks-smoke.ps1     # 真实 OpenCode V2 hooks 端到端
```

## 生成物 / 本地状态（不提交）

```text
dist/                            # release.ps1 生成；每次重建
plugin/node_modules/             # bun install 生成
.omo/evidence/                   # 任务证据（gitignored）
*.db / *.db-wal / *.db-shm       # 本地 SQLite
*.mem                            # 导出档案
mem.exe                          # 根目录本地构建
```

## 关键入口速查

| 目标 | 文件 |
|---|---|
| 二进制入口 | `cmd/mem/main.go` |
| CLI 分发 | `internal/cli/cli.go` |
| HTTP daemon | `internal/daemon/server.go` |
| 数据库打开/迁移 | `internal/store/store.go`、`migrate.go` |
| 写入链路 | `internal/pipeline/admission.go` → `commit.go` |
| 读取/上下文 | `internal/retrieval/fts.go` → `context.go` |
| 重抽取/prune | `internal/lifecycle/lifecycle.go`、`internal/store/prune.go` |
| OpenCode V2 | `plugin/src/server.ts` |
| OpenCode V1 | `plugin/src/index.ts` |
| 构建/验收 | `scripts/release.ps1`、`scripts/verify-docs.ps1`、`scripts/verify-security.ps1` |
