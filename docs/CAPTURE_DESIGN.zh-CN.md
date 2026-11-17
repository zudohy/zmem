# 采集层重构设计（Capture Design）

> 状态：提案（schema v2）· 范围：`plugin/` 采集钩子 + `internal/daemon` 写入接口 + `internal/store` 数据模型
> 关联：[`ARCHITECTURE_CURRENT.zh-CN.md`](ARCHITECTURE_CURRENT.zh-CN.md) · [`MEMORY_LIFECYCLE.zh-CN.md`](MEMORY_LIFECYCLE.zh-CN.md)

## 1. 为什么现在不够用

当前只采集两类数据：

| 来源 | 入口 | 落地 | trust |
|---|---|---|---|
| 用户提示词 | `chat.message` / `session.prompt` → `POST /v1/events` | `source_events` → atomizer → `memory_atoms` | `user` |
| 工具**失败** | `tool.execute.after` 失败分支 → `POST /v1/tool-errors` | 直接 commit 一条 atom（`predicate=tool_error`） | `tool` |

用真实库（241 条 atom / 218 条 source_events）量化这个缺口：

```
atoms     kind  fact 141 · note 33 · preference 29 · decision 21 · task 12 · event 5
atoms     trust user 212 · tool 29
provenance 有 source_event 212 / 241      ← 29 条 tool_error 全部没有 provenance
predicate 去重后 80+ 种，绝大多数只出现 1 次
status    active 241 / 241                ← 生命周期字段存在，但没有一处真正发生过

source_events  type  message 218 / 218    ← tool / file / import / api 一次都没用过
source_events  trust user 218 / 218       ← tool / external / derived 一次都没用过
source_events  content  avg 56 字 · max 1270 · 全表 12 KB
source_events  occurred_at 218 / 218 NULL ← 只有 recorded_at，发生时间全丢
source_events  metadata  只有 source/session_id/message_id/agent/project/extractor
```

由此得到四个具体缺陷：

1. **过程缺失**。只知道"用户说过什么"，不知道"实际做了什么、结果如何"。241 条 atom 里 `kind=event` 只有 5 条，没有任何"一次任务"的载体。
2. **成功路径缺失**。工具成功输出的分支在 `plugin/src/hooks.ts` 里直接 `return`，于是"这个错误上次是怎么修好的"永远检索不到；库里只有失败。
3. **provenance 断裂**。`handleToolError`（`internal/daemon/context_handlers.go`）直接构造 atom 落库，不经过 `source_events`，所以这 29 条记忆不可回溯、不可 reextract、不进事件账本。
4. **谓词漂移**。`偏好` / `偏好使用` / `偏好参考` / `偏好参考风格` / `偏好风格参考` 是同一件事的五个版本，聚合与召回都被削弱。

结论：不是"再加一种事件"就能解决，需要把**采集分成层**，并且把"引用而非复制"作为默认；而落地的第一现场是插件 hook——表结构早就留好了 `tool`/`file`/`api`/`import` 四个类型，缺的是没人往里写。

## 2. 目标与非目标

**目标**

- 能回答三类问题：上次这个任务怎么做的（过程）、当时怎么失败的（负反馈）、后来怎么修好的（正反馈）。
- 每条 atom 都能回到一条原始事件（provenance 完整率 100%）。
- 采集成本可控：库增长与"每会话事件数"之间有硬上限，且可配。
- 默认安全：工具与模型产出永远按不可信处理，落盘前脱敏。
- 失败可复用：同一错误模式在检索时能被单独召回。

**非目标**

- 不存 token 流、不存完整对话回放、不存二进制大文件。
- 不做跨机器同步、不引入外部数据库（保持单文件 SQLite + 本地文件）。
- 不把"过程"塞进 `memory_atoms`：atom 是事实，过程是另一等公民。

## 3. 业界怎么划这条线

| 项目 | 原文留存 | 谁决定"值得记" | tool 结果 | 关键开关 |
|---|---|---|---|---|
| **mem0** | 默认不留（`infer=True` 只存抽取结果） | LLM 抽取 | 无 tool 概念，只吃 `role/content` | `infer`、`includes`/`excludes`、`expiration_date` |
| **Letta** | 全留（recall memory 含 reasoning/tool calls） | agent 主动 `archival_memory_insert` | 留 | archival 不因溢出自动填充 |
| **Graphiti** | 默认留，可关 | episode 抽取 + 开发者的 episode 边界 | 格式化成 message 即可入 | `store_raw_episode_content=false` 抽完即删原文 |
| **cognee** | 全留（chunk + provenance 三件套） | 开发者在 `add` 时决定 | 无 tool 概念 | `cognify` / `memify` |
| **LangMem** | 不留 | hot path（agent 调工具）/ background（自动抽） | 无 | 两种模式并存 |

三条可借用的结论：

1. **Graphiti 的 `store_raw_episode_content` 是最贴近本方案的比喻**：结构派生（图谱）与原文（episode）可以分开留。zmem 已经有 `source_events`，缺的是策略位。
2. **LangMem 的 hot path / background 双信道**对应 zmem 已有的 `zmem_add` 与 prompt 自动采集——这条已经对了，需要补的是"过程"这一层。
3. **mem0 的 `includes/excludes`** 说明"抽取范围"应该是配置，而不是硬编码规则。

### 3.1 hook 分类学：三个成熟项目怎么定义"该挂哪些点"

**① Claude Code hooks —— 按节奏分三层，而不是平铺一张表**

| 节奏 | 事件 | 给的数据 |
|---|---|---|
| 每会话 | `SessionStart`（`source`: startup/resume/clear/compact/fork）· `SessionEnd` | `session_id` `cwd` `model` `agent_type` |
| 每轮 | `UserPromptSubmit` · `Stop`（含 `last_assistant_message`）· `StopFailure` | `prompt_id` `transcript_path` |
| 每次工具调用 | `PreToolUse` · `PostToolUse` · `PostToolUseFailure` · `PostToolBatch` | `tool_name` `tool_input` `tool_use_id` |
| 横切 | `PermissionRequest`/`PermissionDenied` · `PreCompact`/`PostCompact` · `SubagentStart`/`Stop` · `TaskCreated`/`Completed` | `permission_mode` `agent_id` `agent_type` |

三个可直接抄的点：

- 公共字段里 **`prompt_id`** 与 OTel 的 `prompt.id` 对齐，一个 prompt 串起它触发的所有事件——这就是 zmem 缺的 `run_id`。
- **成功与失败是两个事件**（`PostToolUse` / `PostToolUseFailure`），不是在一个 after 里判断，避免"成功路径被 return 掉"这类问题重演。
- **`transcript_path` 明确是异步滞后的引用**，官方注释说它可能还没包含当前轮——即"原文归档靠引用，不靠内联"。

**② OpenHands —— action / observation 成对，metadata 是一等公民**

- 事件流是成对出现的：`CmdRunAction` ↔ `CmdOutputObservation`、`FileEditAction` ↔ `FileEditObservation`、`BrowseURLAction` ↔ `BrowserOutputObservation`、`MCPAction` ↔ `MCPObservation`；另有 `AgentFinishAction`、`AgentRejectAction`、`AgentThinkAction`、`RecallAction`、`LoopRecoveryAction`、`UserRejectObservation`、`AgentCondensationObservation`（压缩）。
- `CmdOutputMetadata` 固定带 `exit_code`、`pid`、`username`、`hostname`、**`working_dir`**、`py_interpreter_path`——执行上下文不是可选项。
- `MAX_CMD_OUTPUT_SIZE = 30000`，从**中间**截断并插入显式标记；`hidden=True` 的命令**完全不进事件流**（敏感命令有专门的逃生门）。
- `success/error` 由 `exit_code` 派生，不靠异常判断。

**③ OpenTelemetry GenAI semconv —— 字段名别自造**

`gen_ai.execute_tool` span 的必需/建议属性：`gen_ai.operation.name`、`gen_ai.tool.name`、`gen_ai.tool.call.id`、`gen_ai.tool.type`、`error.type`、`gen_ai.agent.name`、`gen_ai.conversation.id`；而 **`gen_ai.tool.call.arguments` 与 `.result` 明确标为 Opt-In**——标准本身就把"参数与结果默认不记"写成默认值。

**照抄到 zmem 的映射**

| zmem 落点 | 抄什么 | 具体字段 |
|---|---|---|
| `chat.message` / `session.prompt` | Claude Code 的每轮层 | `prompt_id`（新建）、`session_id`、`cwd`、`model` |
| `tool.execute.after` | Claude Code 成功/失败分离 + OpenHands metadata | `status`（由 `exit_code`/异常派生）、`exit_code`、`duration_ms`、`output_bytes`、`truncated`、`artifact_id` |
| `tool.execute.before` | OpenHands 成对事件 | 只在内存记 `callID → startedAt/args_hash` |
| `permission.ask` | Claude Code `PermissionDenied` | `permission_mode`、`decision` |
| compaction | Claude Code `PreCompact/PostCompact` | `compaction_reason`、`tokens_before` |
| 子代理（若宿主暴露） | `SubagentStart/Stop` | 嵌套 run：`parent_run_id` |
| metadata 键名 | OTel semconv | `tool.name`、`tool.call.id`、`operation.name`、`conversation.id`、`error.type` |

**明确不抄**：Claude Code 的 30+ 事件（zmem 是记忆库，不是 hook 总线，只挑 6 个点）；OpenHands 的全量事件流 + 沙箱回放（那是执行环境，不是记忆）；`transcript_path` 式的全量原文归档（zmem 已有 `source_events`，再加就是重复）。

### 3.2 本地仓库里读到的实现（可核验，文件行号为本地克隆）

`D:\memory-stack` 下五个项目的实际做法：

| 项目 | 采集入口（代码） | 必填/关键字段 | 原文策略 | 丢弃规则 |
|---|---|---|---|---|
| **mem0** | `mem0/memory/main.py` `add(..., infer: bool = True)`（L760，异步版 L2457） | `messages[{role, content}]` + `user_id/agent_id/run_id` + `metadata` | `infer=True` 只存抽取结果；`infer=False` 走 L882 分支逐条原文入库 | raw 模式丢 system 消息；多模态 400；`includes/excludes` 控制抽取范围 |
| **graphiti** | `graphiti_core/graphiti.py` `add_episode(name, episode_body, source_description, reference_time, source=EpisodeType.message, ...)` | 五件套：`name` / `episode_body` / `source_description` / `reference_time` / `source`；另有 `entity_types`、`excluded_entity_types` | `store_raw_episode_content: bool = True`（L218），为 False 时 L1034 把 `ep.content` 清空 | 事实变更用 invalidate 而非 delete；`excluded_entity_types` 排除不建模的类型 |
| **cognee** | `cognee/api/v1/add/add.py` `add(data: BinaryIO \| list[BinaryIO] \| str \| list[str] \| DataItem \| ...)`（L40） | `data` + dataset/所有权；文档级 metadata | 全留：chunk 化 + 关系库 provenance | 按内容哈希去重；只处理新增/变更文件 |
| **letta（letta-code）** | `hooks/memory_logger.py`：`fetch_all_memory_blocks()`（L114）拉 `/v1/agents/{id}/core-memory/blocks`，`create_unified_diff()` 生成补丁 | block 名 + 前后内容 + 时间戳，落 `.letta/memory_logs/<block>.json` 与 `.jsonl` | **只存变化（unified diff），不存快照历史** | 内容没变则不写 |
| **supermemory** | `apps/mcp`：`add-memory` / `get-document` / `get-profile` / `forget-memory` / `fetch-graph-data` | `containerTags`（namespace + 权限）、`isInference` | 引擎托管：`DEFAULT_API_URL = https://api.supermemory.ai`（`server.ts` L23），本地只有契约 | 由 API schema 决定，本地不可见 |

两点必须说明的前提：

- **letta 服务端本地克隆不完整**（`D:\memory-stack\letta` 只有 12 个文件），recall/archival 的行为按官方文档描述，代码证据来自同一生态的 `letta-code`。
- **supermemory 核心闭源**，公开仓库是 app + MCP 层，采集策略只能从工具入参契约反推。

三条可以直接落到 zmem 的做法：

1. **变化要存 diff，不只存状态**（letta-code 的 `memory_logs/*.jsonl`）。zmem 的 `memory_events` 已记录 `superseded/updated/deleted`，但只有类型没有内容差；补 `old_text/new_text` 的 unified diff（截断）后，`reextract` 与审计才算完整。
2. **原文开关必须是显式配置**（graphiti 的 `store_raw_episode_content`）。zmem 落成 `ZMEM_KEEP_RAW=on|off`，默认 on + 30 天 TTL。
3. **采集 API 强制五件套**（graphiti 的 `add_episode` 签名）：`source`（哪个 hook）+ `reference_time`（发生时间）+ `source_description` + 主体 + 作用域。zmem 现在只有 `recorded_at` 与自由 `metadata`，这正是 `occurred_at` 全为 NULL 的根因。

## 4. 设计：四层采集模型

```
L0 原文层   source_events（已有，扩展 kind）
              │  atomize / summarize
L1 事实层   memory_atoms（已有，补 provenance 与谓词词表）
              │  group by run
L2 过程层   runs + run_steps（新增）—— 一次任务的结构化轨迹
              │  summarize
L3 汇总层   run_summary atom（新增 kind=retro）—— 可复用的经验
```

分层原则：**越靠下越贵、越靠下越可丢**。L0 有 TTL，L2 有 TTL，L1/L3 与现有 decay/purge 共用生命周期。

### 4.1 L0：事件类型（修正：复用现有 `type` 列，不必新增）

`source_events` 建表时已经写死了枚举 `type IN ('message','tool','file','import','api')` 与 `trust IN ('user','tool','external','derived')`，但真实库 218 条全部是 `type=message`、`trust=user`，其余四类一次都没用过。所以这里**不新增 `kind` 列**，只补四列：`session_id`、`run_id`、`parent_event_id`、`bytes`。

| type | 触发点 | content 放什么 | 进 metadata 的字段 | 默认保留 |
|---|---|---|---|---|
| `message` | `chat.message` / `session.prompt`（现有） | 用户原文 | `session_id` `message_id` `agent` `model` `variant` `source` | 30 天 |
| `tool` | `tool.execute.after`（成功与失败都发） | 一行摘要（如 `bash: pnpm test → exit 0`） | `tool` `call_id` `status` `duration_ms` `output_bytes` `title` `args_hash` `truncated` `artifact_id` | 90 天（失败 30 天） |
| `file` | 工具报告写入时 | 路径 + 增删行数 | `path` `sha256` `added` `removed` `artifact_id` | 30 天 |
| `api` | CLI / SDK 显式写入 | 调用摘要 | `endpoint` `status` | 30 天 |
| `import` | `.mem` 导入 | 归档摘要 | `archive` `source_schema` | 永久 |

`occurred_at` 必须开始写入（当前 218 条全为 NULL）。没有它，run 的时间轴和「失败到修复隔了多久」都做不出来。

**为什么用 metadata 而不是加列**：工具种类会持续增加（bash、edit、grep、自定义 MCP），逐个加列会让最热的表反复迁移；只把要建索引的字段（`session_id`、`run_id`）提升为列，其余进 JSON。

摘要上限：单事件 `content` 8 KB、metadata 2 KB、`title` 512 字符；超限截断并置 `truncated=true`，全文写 artifact 并在 metadata 留 `artifact_id`。

### 4.2 L1：事实层补两件事

1. **provenance 必填**：`evidence.source_event_id` 改为写入路径的硬校验（`pipeline.Validate` 里加一条），`handleToolError` 改为"先写 source_event，再走 atomizer"，顺带修掉现存的 29 条无 provenance 数据。
2. **谓词词表**：新增 `predicates` 之外的受控表 `predicate_terms`（`term`, `aliases`, `status`），抽取后做一次归一化映射；自由谓词仍允许写入，但记 `normalized_predicate`，便于聚合。现有 80+ 漂移谓词用一次性 backfill 归并（如五种"偏好"→ `prefers`）。

### 4.3 L2：过程层（新增）

```sql
-- 提案：迁移 002
CREATE TABLE runs (
  id            TEXT PRIMARY KEY,          -- run_<uuid>
  session_id    TEXT NOT NULL,
  namespace_id  TEXT NOT NULL REFERENCES namespaces(id),
  owner_agent   TEXT NOT NULL REFERENCES agents(id),
  goal          TEXT NOT NULL,             -- 首条用户消息的一句摘要
  status        TEXT NOT NULL,             -- open | done | failed | abandoned
  started_at    INTEGER NOT NULL,
  ended_at      INTEGER,
  summary_atom  TEXT REFERENCES memory_atoms(id)
);

CREATE TABLE run_steps (
  run_id        TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
  seq           INTEGER NOT NULL,
  kind          TEXT NOT NULL,             -- tool | decision | error | fix
  tool          TEXT,
  status        TEXT NOT NULL,             -- ok | error
  event_id      TEXT REFERENCES source_events(id),
  artifact_id   TEXT REFERENCES artifacts(id),
  summary       TEXT NOT NULL,             -- ≤ 200 字，进检索
  recorded_at   INTEGER NOT NULL,
  PRIMARY KEY (run_id, seq)
);

CREATE TABLE artifacts (
  id          TEXT PRIMARY KEY,
  run_id      TEXT REFERENCES runs(id) ON DELETE SET NULL,
  kind        TEXT NOT NULL,               -- stdout | stderr | diff | file
  path        TEXT NOT NULL,               -- ~/.zmem/artifacts/<id>.txt
  sha256      TEXT NOT NULL,
  bytes       INTEGER NOT NULL,
  expires_at  INTEGER,                     -- 独立 TTL，默认 7 天
  created_at  INTEGER NOT NULL
);
```

要点：`run_steps.summary` 是**给人看和给检索用**的一行摘要；全文只可能在 artifact 里，且 artifact 有独立 TTL，可先于 run 消失（指针置空即可，不级联删 summary）。

### 4.4 L3：汇总层

会话结束（或 compaction）时生成一条 `kind=retro` 的 atom：目标、关键步骤、最终状态、一条可复用教训。它走正常写入管线（`trust=assistant`），并回填 `runs.summary_atom`。

生成方式两选一（见开放问题 2）：本地 `internal/llm` 抽取器，或复用宿主模型（若 hook 能拿到）。

## 5. Hook 契约（按 `@opencode-ai/plugin` 1.19.5 的真实签名）

宿主暴露的 hook 比现在用到的多。逐条对：

| hook | 签名里能拿到什么 | 现在 | 应该采集 | 上限 / 去重 |
|---|---|---|---|---|
| `chat.message` | `input.sessionID` `agent` `model{providerID,modelID}` `messageID` `variant`；`output.message` `parts` | 原文 + `session_id`/`agent` | 原文 + **模型身份**（`providerID/modelID`）+ `variant` | 8 KB；按 `session_id+message_id` 幂等 |
| `session.prompt`（V2） | prompt 文本、会话信息 | 原文 | 同 `chat.message` | 同上 |
| `tool.execute.before` | `tool` `sessionID` `callID`；`output.args` | **没用** | 只记内存：`callID → {tool, startedAt, args_hash}`，用于算耗时与去重 | 不落库 |
| `tool.execute.after` | `tool` `sessionID` `callID` `args`；`output.{title, output, metadata}` | **成功分支直接 return**，只有失败上报 | **成功也发**：`type=tool`，`content` 用 `title` 或一行摘要，`status=ok`，带 `duration_ms`（before/after 配对）、`output_bytes`、`args_hash`；失败仍走 `/v1/tool-errors` 并补 `source_events` | 8 KB 摘要；`tool+args_hash` 10 s 内一次 |
| `permission.ask` | `Permission`（类型）+ `output.status` | **没用** | `metadata.permission` + `decision=allow/deny`，挂到当前 run 的 step 上——**被拒绝的操作也是信息** | 仅状态，不落参数 |
| `command.execute.before` | `command` `sessionID` `arguments` | **没用** | `type=message` + `metadata.kind=command`，区分「斜杠命令」与自然语言 | 8 KB |
| `chat.params` | `model` `provider` `message`；`output.maxOutputTokens` | **没用** | 每个会话只记一次：模型、provider、输出上限（用于「哪个模型解决了什么」） | 1 条/会话 |
| `experimental.compaction.autocontinue` / `session.compaction` | 会话边界 | 只注入上下文 | 触发一次 retro 汇总（L3），并关闭当前 run | 1 条/会话 |
| `experimental.chat.messages.transform` | 全量消息列表 | 只注入 | **只在内存里读**，不采集：每请求都跑，落库会放大写 | 禁采 |
| `shell.env` | `cwd` `sessionID` `callID`；`output.env` | **没用** | 只取 `cwd` 作为 project 线索；`env` 可能含密钥，**禁采** | 禁采 env 值 |

一次工具调用的落库形态（示例）：

```json
{
  "type": "tool",
  "content": "bash: pnpm test → exit 0 (18 passed)",
  "occurred_at": "2026-11-16T10:22:53Z",
  "metadata": {
    "tool": "bash",
    "call_id": "call_01H...",
    "status": "ok",
    "duration_ms": 4213,
    "output_bytes": 9421,
    "args_hash": "9f2c...",
    "title": "pnpm test",
    "truncated": true,
    "artifact_id": "art_7d1e..."
  }
}
```

三条硬约束（不变）：

1. **失败开放**：任何采集调用超时/失败都不得影响宿主（现有 5 s 超时 + fail-open 已满足，扩展时保持）。
2. **去抖 + 配对**：`tool.execute.before` 只在内存建表（`callID → startedAt`），`after` 消费后立即删除；未配对的条目 5 分钟后清理；同一 `tool + args_hash` 10 s 内只记一次。
3. **同步脱敏**：插件侧先 `redact`，daemon 侧 `admission` 再一遍，artifact 落盘前第三遍——历史教训是密钥出现在 stderr 里。

## 6. 保留、消亡与体积

| 层 | 默认 TTL | 超越 TTL 后 | 关联现有机制 |
|---|---|---|---|
| L0 原文 | 30 天 | `prune` 软删 → `purge` 硬删 | `jobs` + `lifecycle` |
| L0 工具结果 | 7 天 | 同上 | 同上 |
| 2 artifact | 7 天 | 删文件、`run_steps.artifact_id` 置空 | 独立清理任务 |
| L2 run | 90 天 | 保留 `runs`、删 `run_steps` 明细 | 新增 |
| L1/L3 atom | 永久 | 只有 `status` 变化 | 现有 decay + purge |

体积预算（写进验收）：每会话 ≤ 200 事件、原文 ≤ 5 MB、artifact ≤ 20 MB；库增长每 100 次工具调用 ≤ 2 MB（不含 artifact 文件）。

## 7. 安全与信任

trust 轴扩为四档，注入时按档位决定围栏：

| trust | 来源 | 注入策略 |
|---|---|---|
| `user` | 用户消息 | 正常 |
| `assistant` | 汇总/retro | 围栏 + 标注"模型总结" |
| `tool` | 工具输出/错误 | 围栏（现状保持） |
| `external` | 网页/文件内容（未来） | 围栏 + 不可写回 |

补充两条：

- `run_steps.summary` 永远按 `tool` 档围栏，即使它由模型生成。
- artifact 文件权限 `0600`，不进 `.mem` 导出（导出只带元数据，指针在导入后失效并标记 `missing`）。

## 8. 检索与上下文预算

新增一条 **episode lane**：查询命中某个 `run_steps.summary` 或其 `goal` 时，把整条 run 的 step 摘要按序拼成一段注入，而不是只召回单条事实。融合方式仍是 RRF，预算分配建议：

```
facts 50%  ·  episode 30%  ·  failures 20%
```

`failures` lane 单独建：从 `tool_error` atom 与 `run_steps(status=error)` 联合召回，命中时优先给出"上次的修法"（`kind=fix` 的 step）。

## 9. 兼容与迁移

- **schema v2**：新增 3 张表（`runs` / `run_steps` / `artifacts`）+ `source_events` 4 列（`session_id` / `run_id` / `parent_event_id` / `bytes`），全部 additive；`type` 枚举直接复用，不动核心约束；旧库可直接 `migrate`。
- **backfill**：一次性脚本为 29 条无 provenance 的 `tool_error` atom 补建 `source_events`（内容取 `evidence.span`，标记 `backfilled=true`）。
- **能力协商**：`runtime.json` 增加 `capabilities: ["events.v2"]`，插件据此决定是否上报成功分支；旧 daemon 收到未知 `kind` 时应 400 而不是静默丢弃（便于发现版本错配）。
- **开关**：`ZMEM_CAPTURE=tools|full|off`，默认 `tools`；`ZMEM_ARTIFACT_TTL`、`ZMEM_RAW_TTL` 可覆盖默认值。

## 10. 分阶段落地与验收

| 阶段 | 内容 | 验收（可测） |
|---|---|---|
| **M1** 基础 | `source_events.kind` + `runs`/`run_steps` + 插件成功分支上报 + provenance 硬校验 + 迁移 002 | 新库跑一轮真实会话后：`runs` ≥ 1、`run_steps` ≥ 5、provenance 完整率 100%、`go test ./...` 通过 |
| **M2** 体积与安全 | `artifacts` 表 + 落盘 + TTL + 双次脱敏 + 8 KB 截断 | 注入一段含假密钥的 stderr：artifact 内不出现明文；超限事件标记 `truncated`；清理任务跑完后文件数归零 |
| **M3** 汇总与检索 | retro atom + episode lane + 预算分配 | "上次这个错误怎么解决的"能在 context 中返回 fix 步骤（固定 fixture 断言） |
| **M4** 治理 | 谓词词表 + backfill + 指标 | 80+ 谓词归并后 ≤ 30；检索 p95 延迟增幅 ≤ 15%；库增长满足第 6 节预算 |

每阶段都必须包含：迁移可回滚、旧插件仍可写入（服务端向后兼容）、失败开放不回归。

## 11. 风险与反模式

- **噪声淹没**：全量记成功输出是最大的坑。对策：只存摘要 + 原文落 artifact + TTL；检索侧只给 episode lane 一个固定预算。
- **注入面扩大**：工具输出天然不可信。对策：`tool` 档强制围栏 + 摘要生成前先脱敏 + 不允许 tool 输出直接写 `visibility=global`。
- **成本失控**：每次工具调用都做一次 LLM 抽取不可接受。对策：抽取只在 `run` 结束时做一次，工具步骤只用规则摘要。
- **隐私**：artifact 可能含源码/密钥。对策：默认不入 `.mem` 导出、权限 `0600`、TTL 最短。
- **迁移风险**：v1→v2 动 `source_events`（最热的表）。对策：只加列、不重建；迁移期间禁用 prune。

## 12. 待决策

1. 成功的 stdout **默认**保留 7 天，还是 0 天（只留摘要）？我倾向前者，但只在 `ZMEM_CAPTURE=full` 时。
2. retro 由谁生成：本地 `internal/llm`（离线可跑，成本可控）还是复用宿主模型（质量更好，但插件需要新的宿主能力）？
3. `run` 的边界怎么定：一次用户消息 = 一个 run，还是一次"任务"（跨多轮）？前者简单，后者更贴近"过程"，但需要显式结束信号。
4. 跨 namespace 的 run 是否允许（例如 build agent 引用 plan agent 的轨迹）？默认禁止，需要时用现有 `shares` 机制。
