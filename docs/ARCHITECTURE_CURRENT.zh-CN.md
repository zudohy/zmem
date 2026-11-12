# memory-core 当前架构

本文是当前代码的架构说明，替代 `ARCHITECTURE_DIAGRAM.md` 中已经过时的 atomizer / reextract 版本。

文档使用 Markdown + Mermaid 编写，GitHub、GitLab、VS Code 可以直接渲染。整体采用 C4 风格分层：

- Level 1：系统上下文
- Level 2：可部署容器
- Level 3：组件与运行流程
- 写入和读取分别使用时序图
- 数据模型使用 ER 图

文档画法参考：

- [GitHub Docs: creating diagrams](https://docs.github.com/en/get-started/writing-on-github/working-with-advanced-formatting/creating-diagrams)
- [pypi/warehouse architecture](https://github.com/pypi/warehouse/blob/main/docs/dev/architecture.md)
- [lthoangg/openagentd architecture](https://github.com/lthoangg/openagentd/blob/main/documents/docs/architecture.md)
- [podaac/hydrocron architecture](https://github.com/podaac/hydrocron/blob/develop/ARCHITECTURE.md)

> 英文版：[`ARCHITECTURE_CURRENT.md`](ARCHITECTURE_CURRENT.md)

---

## 1. 系统上下文

```mermaid
flowchart LR
    Dev["开发者 / 运维人员"]
    Agent["OpenCode 2.2.1\n主 Agent + 子 Agent"]
    Plugin["memory-core 插件\nV2 server.ts"]
    CLI["mem CLI"]
    MCPClient["MCP 客户端"]
    MCPServer["mem mcp --stdio"]
    UI["Memory Inspector\n127.0.0.1:7718"]
    Daemon["mem daemon\n127.0.0.1:7717\nHTTP 或 TLS"]
    LLM["OpenAI 兼容 LLM\nArk / 本地端点"]
    DB[("memory.db\nSQLite WAL + FTS5")]
    Archive[(".mem 归档")]

    Dev --> CLI
    Dev --> Agent
    Agent --> Plugin
    MCPClient --> MCPServer
    MCPServer -->|"HTTP + bearer token"| Daemon
    UI -->|"/api/*"| Daemon
    CLI -->|"daemon 正常时走 HTTP\n否则直接打开 store"| Daemon
    Plugin -->|"HTTP + bearer token"| Daemon
    Daemon --> DB
    Daemon --> LLM
    Daemon --> Archive
    CLI --> Archive

    classDef person fill:#08427b,color:#fff,stroke:#052e56;
    classDef external fill:#7d8998,color:#fff,stroke:#5b636e;
    classDef store fill:#3b48cc,color:#fff,stroke:#28329c;
    classDef service fill:#f58536,color:#fff,stroke:#b85f1d;
    class Dev,Agent person;
    class Plugin,CLI,MCPClient,MCPServer,UI,LLM external;
    class Daemon service;
    class DB,Archive store;
```

关键属性：

- 一个 Go 二进制同时提供 CLI、daemon 和 MCP 桥。
- 插件是独立的 Bun/TypeScript 包。
- 默认只绑定 loopback；非 loopback 必须启用 TLS。
- 没有 Postgres、Neo4j、Redis、向量数据库、Docker、telemetry 或云同步。

---

## 2. 容器视图

```mermaid
flowchart TB
    subgraph Host["OpenCode 2.2.1 宿主"]
        OC["主 Agent / 子 Agent"]
        Hooks["session hooks\nprompt / context / compaction\ntool.execute.after"]
        Tools["memory 工具\nadd / search / get / list\nupdate / delete"]
        OC --> Hooks
        OC --> Tools
    end

    subgraph Binary["mem 二进制"]
        CLI["CLI\ninit / add / search / get / list\nupdate / delete / export / import\ndoctor / prune / daemon / mcp / ui"]
        Serve["daemon server"]
        MCP["MCP stdio 桥"]
        Direct["直接 store 模式\n仅在 daemon 停止时使用"]
        CLI --> Serve
        CLI --> Direct
        MCP --> Serve
        Serve --> HTTP
        Direct --> SQLite
    end

    subgraph Daemon["daemon 进程"]
        HTTP["HTTP/TLS 监听"]
        Auth["鉴权 + actor spoof 拒绝"]
        Access["namespace / visibility / shares"]
        Handlers["REST handlers"]
        Writer["单写者队列"]
        Auto["自动提取 worker"]
        Core["核心引擎\npipeline / retrieval / lifecycle / export"]
        HTTP --> Auth --> Access --> Handlers
        Handlers --> Writer
        Handlers --> Core
        Auto --> Writer
        Writer --> Core
    end

    subgraph Store["MEM_HOME"]
        SQLite[("memory.db\nSQLite WAL + FTS5")]
        Runtime["runtime.json\naddr/url + 每 Agent token"]
        Lock["mem.lock"]
        Log["daemon.log"]
        Trace["plugin-probe.json\nplugin-trace.jsonl"]
        Archive[(".mem 归档")]
    end

    Plugin["memory-core 插件"]
    LLM["LLM Provider"]
    Inspector["Memory Inspector UI"]

    Hooks --> Plugin
    Tools --> Plugin
    Plugin -->|"HTTP + bearer"| HTTP
    CLI -->|"HTTP + bearer"| HTTP
    MCP -->|"HTTP + bearer"| HTTP
    Inspector -->|"/api 反向代理"| HTTP
    Core --> SQLite
    Auto --> LLM
    Serve --> Runtime
    Plugin --> Runtime
    Serve --> Lock
    Serve --> Log
    Plugin --> Trace
    Core --> Archive

    classDef external fill:#7d8998,color:#fff,stroke:#5b636e;
    classDef service fill:#f58536,color:#fff,stroke:#b85f1d;
    classDef store fill:#3b48cc,color:#fff,stroke:#28329c;
    classDef actor fill:#08427b,color:#fff,stroke:#052e56;
    class OC,Plugin,CLI,MCP,Inspector,LLM external;
    class Serve,Daemon,Core service;
    class SQLite,Runtime,Lock,Log,Trace,Archive store;
    class Hooks,Tools actor;
```

---

## 3. 组件视图

```mermaid
flowchart LR
    subgraph Plugin["plugin/src"]
        Server["server.ts\nV2 setup"]
        V2Hooks["v2-hooks.ts\nsession hooks"]
        LegacyHooks["hooks.ts\nV1 兼容"]
        HookCore["hook-core.ts\ncapture / context / tool errors"]
        HookUtil["hook-util.ts\nmarker / trace / query shaping"]
        Runtime["runtime.ts\nruntime.json + HTTP client"]
        Probe["probe.ts\n宿主能力探针"]
        Trace["trace.ts\n插件 trace"]
        ToolDefs["tools.ts\n6 个 memory 工具"]
    end

    subgraph Daemon["internal/daemon"]
        ServerGo["server.go\n路由 + 中间件"]
        AuthGo["auth.go\nbearer -> agent"]
        AccessGo["access.go\n租户 / 可见性 / shares"]
        PipelineH["pipeline_handlers.go\natoms / events / prune / reextract"]
        ContextH["context_handlers.go\ncontext + tool errors"]
        Handlers["handlers.go\natoms / events / search / doctor"]
        AutoExtract["auto_extract.go\n后台提取"]
        LLMExtract["llm_extract.go\natom / entity / edge 提交"]
        Writer["writer.go\n单写者队列"]
        ShareH["tenancy_handlers.go\nnamespaces / agents / shares"]
    end

    subgraph Core["internal 核心"]
        Admission["pipeline/admission.go\n脱敏 + 幂等"]
        Normalize["pipeline/normalize.go\nclaim 归一化"]
        Validate["pipeline/validate.go\n原子性 + 证据校验"]
        Commit["pipeline/commit.go\n版本 / 去重 / 冲突"]
        Candidate["pipeline/candidate.go\n候选模型"]
        FTS["retrieval/fts.go\nFTS5 BM25"]
        Entity["retrieval/entity.go\n实体 / 别名 lane"]
        Fusion["retrieval/fusion.go\nRRF"]
        Decay["retrieval/decay.go\n时间衰减"]
        ContextBuilder["retrieval/context.go\n预算 / 去重 / fence"]
        Lifecycle["lifecycle/lifecycle.go\n状态 / 历史"]
        Exporter["export/export.go\n.mem 归档"]
        Importer["export/import.go\n恢复 / 替换"]
        Jobs["jobs/worker.go\n持久化 job worker"]
        Segment["segment/segment.go\ngse 中文分词"]
        LLMClient["llm/extractor.go\nOpenAI 兼容 Chat"]
        OpenCodeConfig["llm/opencode.go\n自动读取 OpenCode Provider"]
    end

    subgraph Store["internal/store"]
        StoreAtoms["atoms.go\n版本 / single-slot"]
        StoreEvents["events.go\nmemory_events"]
        StoreSource["source_events.go"]
        StoreGraph["entities.go / edges.go"]
        StoreTenancy["tenancy.go\nagents / namespaces / shares"]
        StoreLinks["links.go\natom_links"]
        StoreFTS["fts.go\n索引 + 重建"]
        StoreMigrate["migrate.go\nschema 001"]
        StorePrune["prune.go / maintenance.go"]
    end

    Server --> V2Hooks
    Server --> ToolDefs
    Server --> Probe
    Server --> Trace
    V2Hooks --> HookCore
    LegacyHooks --> HookCore
    HookCore --> HookUtil
    HookCore --> Runtime

    ServerGo --> AuthGo --> AccessGo --> Handlers
    ServerGo --> PipelineH
    ServerGo --> ContextH
    ServerGo --> ShareH
    PipelineH --> Writer
    Handlers --> Writer
    AutoExtract --> LLMClient
    AutoExtract --> LLMExtract
    LLMExtract --> Core
    Writer --> Core
    ContextH --> FTS
    ContextH --> Entity
    FTS --> Fusion
    Entity --> Fusion
    Fusion --> Decay --> ContextBuilder
    Core --> Lifecycle
    Core --> Exporter
    Core --> Importer
    Core --> Jobs
    FTS --> Segment
    LLMClient --> OpenCodeConfig
    Core --> StoreAtoms
    Core --> StoreEvents
    Core --> StoreSource
    Core --> StoreGraph
    Core --> StoreTenancy
    Core --> StoreLinks
    Core --> StoreFTS
    Core --> StoreMigrate
    Core --> StorePrune

    classDef plugin fill:#a35cff,color:#fff,stroke:#7734b8;
    classDef daemon fill:#f58536,color:#fff,stroke:#b85f1d;
    classDef core fill:#5b7cfa,color:#fff,stroke:#3c55b5;
    classDef store fill:#3b48cc,color:#fff,stroke:#28329c;
    class Server,V2Hooks,LegacyHooks,HookCore,HookUtil,Runtime,Probe,Trace,ToolDefs plugin;
    class ServerGo,AuthGo,AccessGo,PipelineH,ContextH,Handlers,AutoExtract,LLMExtract,Writer,ShareH daemon;
    class Admission,Normalize,Validate,Commit,Candidate,FTS,Entity,Fusion,Decay,ContextBuilder,Lifecycle,Exporter,Importer,Jobs,Segment,LLMClient,OpenCodeConfig core;
    class StoreAtoms,StoreEvents,StoreSource,StoreGraph,StoreTenancy,StoreLinks,StoreFTS,StoreMigrate,StorePrune store;
```

---

## 4. 自动捕获与提取

```mermaid
sequenceDiagram
    autonumber
    participant OC as OpenCode 会话
    participant P as memory-core 插件
    participant D as mem daemon
    participant A as admission
    participant Q as 提取队列
    participant W as 提取 worker
    participant L as LLM Provider
    participant S as SQLite

    OC->>P: session.prompt
    P->>P: captureKey(sessionID, messageID, text)
    P->>D: POST /v1/events {content, extract:true}
    D->>A: Ingest(source_event)
    A->>A: 校验 + 脱敏
    A->>S: INSERT source_events
    D-->>P: 201 {source_event}
    D->>Q: 入队 extraction job
    Q-->>W: job
    W->>L: POST chat/completions
    L-->>W: entities + edges + atoms
    W->>D: submitWrite(commitLLM)
    D->>S: INSERT entities / edges / memory_atoms
    D->>S: append memory_events
    W-->>D: done
```

当前边界：

- 队列是进程内有界队列，不是持久化 `jobs` 表任务。
- 提取失败目前是静默返回，需要补 trace / 重试 / 状态。
- 没有配置 LLM 时只保存 source event，不生成 atom。
- 插件发送 `extract:true`；普通 `/v1/events` 调用保持只保存原始事件的行为。

---

## 5. 自动上下文注入

```mermaid
sequenceDiagram
    autonumber
    participant OC as OpenCode 会话
    participant P as memory-core 插件
    participant D as mem daemon
    participant N as query 归一化
    participant F as FTS5 lane
    participant E as entity lane
    participant R as RRF + decay
    participant C as ContextBuilder
    participant S as SQLite

    OC->>P: session.context {system, messages}
    P->>P: 查找 pending prompt / 最后一条用户消息
    P->>D: POST /v1/context {query, fallback_core:true}
    D->>N: 清理 + 中文/英文 term
    N->>F: 完整 query
    N->>E: 完整 query
    F-->>R: BM25 hits
    E-->>R: entity hits
    R->>R: 倒数排名融合 + 时间衰减
    alt 没有相关命中
        D->>S: 最近的有权限 atom
        S-->>D: core fallback atoms
    end
    D->>C: 预算 / 去重 / fence 组装
    C-->>D: ## Memory Context
    D-->>P: {text, used_tokens}
    P->>OC: 把文本追加到 system
```

注入规则：

- 使用 `## Memory Context` 标记。
- `trust=tool` / `trust=external` 的内容会放在 untrusted header 和 `> ` 引用块中。
- 每个 prompt key 只注入一次。
- 空 context 不注入。
- `fallback_core:true` 在检索为空时最多注入 8 条最近且有权限的 atom。
- `/v1/context` 当前不会更新 `access_count` / `last_accessed`，所以不能用这两个字段判断注入是否发生。

---

## 6. 手动工具与 CLI 流程

```mermaid
flowchart LR
    Tool["memory_add / memory_search\nmemory_get / memory_list\nmemory_update / memory_delete"]
    CLI["mem CLI"]
    MCP["mem mcp --stdio"]
    API["/v1/* REST API"]
    Writer["写队列"]
    Store[("SQLite")]

    Tool -->|"HTTP + bearer"| API
    CLI -->|"HTTP 或 direct"| API
    MCP -->|"HTTP"| API
    API -->|"写操作"| Writer --> Store
    API -->|"读操作"| Store
```

### REST 接口

| 区域 | 接口 |
|---|---|
| 健康 / 诊断 | `GET /health`，`GET /v1/doctor` |
| Source events | `POST /v1/events`，`GET /v1/events` |
| Atoms | `GET/POST /v1/atoms`，`GET/PATCH/DELETE /v1/atoms/{id}` |
| 检索 / 上下文 | `POST /v1/search`，`POST /v1/context` |
| 提取 | `POST /v1/reextract`（V2：`501 not_implemented`） |
| 保留策略 | `POST /v1/prune` |
| 工具错误 | `POST /v1/tool-errors` |
| 租户 | `GET/POST /v1/namespaces`，`GET/PATCH/DELETE /v1/namespaces/{id}` |
| Agent | `GET/POST /v1/agents`，`GET/PATCH/DELETE /v1/agents/{id}` |
| 分享 | `GET/POST /v1/shares`，`DELETE /v1/shares/{id}` |
| 归档 | `POST /v1/export`，`POST /v1/import` |

### CLI 命令

```text
init
add <text|-> [--visibility S] [--llm]
search <query> [--limit N]
get <id>
list [--include-inactive] [--limit N]
update <id> --status S
delete <id>
export <path>
import <path> [--force]
reextract --source <event-id> [--apply]
doctor
prune
daemon [--addr H:P] [--tls-cert F --tls-key F]
daemon start | stop | status
mcp --stdio
ui [--addr H:P]
```

---

## 7. 持久化模型

```mermaid
erDiagram
    namespaces ||--o{ agents : contains
    namespaces ||--o{ source_events : owns
    namespaces ||--o{ entities : owns
    namespaces ||--o{ edges : owns
    namespaces ||--o{ memory_atoms : owns
    namespaces ||--o{ jobs : owns
    agents ||--o{ source_events : writes
    agents ||--o{ memory_atoms : owns
    source_events ||--o{ memory_atoms : evidence
    entities ||--o{ edges : source
    entities ||--o{ edges : target
    entities ||--o{ memory_atoms : subject
    entities ||--o{ memory_atoms : object
    memory_atoms ||--o{ memory_events : produces
    memory_atoms ||--o{ atom_links : from
    memory_atoms ||--o{ atom_links : to
    memory_atoms ||--o{ atom_entities : mentions
    entities ||--o{ atom_entities : appears
    agents ||--o{ shares : grants
    memory_atoms ||--o{ shares : shared
    memory_atoms ||--o{ atom_embeddings : embeds

    namespaces {
        text id PK
        text name
        text metadata
    }
    agents {
        text id PK
        text namespace_id FK
        text name
        text token_hash
        int token_expires_at
        int disabled
    }
    source_events {
        text id PK
        text namespace_id FK
        text agent_id FK
        text type
        text content
        text content_hash
        text idempotency_key
        text trust
    }
    memory_atoms {
        text id PK
        text root_id
        int version
        text namespace_id FK
        text owner_agent FK
        text visibility
        text kind
        text text
        text subject_entity_id FK
        text predicate
        text object_entity_id FK
        text object_literal
        text qualifiers
        text source_event_id FK
        text evidence_span
        text trust
        real confidence
        real importance
        text status
        int valid_from
        int valid_to
        int recorded_at
        int expires_at
        int last_accessed
        int access_count
        text single_slot
    }
    entities {
        text id PK
        text namespace_id FK
        text name
        text canonical_name
        text type
        text aliases
        text metadata
    }
    edges {
        text id PK
        text namespace_id FK
        text from_entity_id FK
        text to_entity_id FK
        text predicate
        text fact
        real confidence
        int valid_from
        int valid_to
    }
    memory_events {
        int seq PK
        text atom_id FK
        text namespace_id FK
        text type
        text actor_agent FK
        text data
    }
    atom_links {
        text from_atom_id FK
        text to_atom_id FK
        text type
    }
    atom_entities {
        text atom_id FK
        text entity_id FK
        text role
    }
    shares {
        text id PK
        text namespace_id FK
        text atom_id FK
        text granted_by_agent FK
        text granted_to_agent FK
        text permission
    }
    jobs {
        text id PK
        text namespace_id FK
        text kind
        text status
        text payload
        int attempts
        int max_attempts
        int run_after
    }
```

`memory_fts` 是可重建的 FTS5 投影，索引 active atom 的文本。
`atom_embeddings` 是普通表，保存原始 float32 BLOB；当前 schema 没有 vector 扩展。

---

## 8. 功能清单

| 领域 | 已实现功能 | 说明 |
|---|---|---|
| 记忆模型 | atom、claim、evidence、trust、confidence、importance、polarity、qualifiers | 自研 |
| 版本 | root/version 链、supersede、single-slot predicate | 数据库唯一索引约束 |
| LLM 提取 | entity/edge/atom、source span 校验、实体归一化 | OpenAI 兼容；Graphiti 风格 prompt |
| 自动提取 | prompt 捕获、异步 worker、atom 提交 | 进程内队列；暂无重试 |
| 上下文注入 | session.context、查询回退、core fallback、预算、fence | 插件 + daemon |
| 检索 | FTS5 BM25、实体/别名 lane、RRF、时间衰减 | 中文使用 gse |
| 生命周期 | delete、expire、restore、history、prune | 软状态；保留事件 |
| 租户 | namespace、agent、token 派生身份、shares | 不接受 body/query 中的身份 |
| 安全 | 脱敏、spoof 拒绝、loopback/TLS、untrusted fence | 静态数据仍是明文 |
| 归档 | `.mem` 导出/导入 | SQLite 快照 + manifest |
| 状态 | doctor / integrity / counts | 无云端 |
| 客户端 | CLI、REST、MCP stdio、OpenCode 插件、UI | 单二进制 + 插件 |
| UI | 通过 `/api` 代理的 Memory Inspector | 只读 |

---

## 9. 实现来源

| 领域 | 来源 |
|---|---|
| Atom/claim/evidence 模型、版本、single-slot、证据 span | 自研 |
| SQLite schema、迁移、FTS 投影、写队列 | 自研 |
| admission、脱敏、幂等、commit/冲突处理 | 自研 |
| FTS + entity lane、RRF、decay、上下文组装 | 自研组合，使用标准 IR 算法 |
| 中文分词 | `go-ego/gse` |
| LLM entity/edge/atom schema 和 prompt | Graphiti 风格，Go 自研实现 |
| 异步捕获和提取 worker | 自研，参考 Graphiti/Cognee 思路 |
| 自动上下文注入 | 自研，参考 Supermemory 思路 |
| core memory 概念 | 参考 Letta，尚未实现为一等 core block |
| OpenCode hooks/tools | 基于 `@opencode-ai/plugin` 自研 |
| UI | 自研 Memory Inspector；ECharts/D3 是内置前端库 |

---

## 10. 已知边界

- `atom_links` 存在，但 LLM 路径还没有构建完整的语义 memory-to-memory 链接；目前主要在 commit 冲突时生成 `contradicts`。
- `/v1/context` 不更新 `access_count` / `last_accessed`，不能作为注入验证指标。
- 检索仍以 lexical/entity 为主，不是 embedding 语义检索。
- 自动提取失败没有重试、状态查询和可见日志。
- V2 的 `reextract` 明确返回 `501`。
- `docs/ARCHITECTURE_DIAGRAM.md` 和根目录 `AGENTS.md` 仍包含旧的 atomizer/reextract/50ms 描述；当前架构以本文为准。
- `plugin-probe.json` 的 `configKey: unknown` 只表示宿主没有暴露 resolved config key，不是注入或鉴权失败。
