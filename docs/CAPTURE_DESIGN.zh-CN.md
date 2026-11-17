# 采集层重构设计 v2（Capture Design）

> 状态：提案（schema v2）· 范围：`plugin/` 采集钩子 + `internal/daemon` 写入接口 + `internal/store` 数据模型
> 关联：[`ARCHITECTURE_CURRENT.zh-CN.md`](ARCHITECTURE_CURRENT.zh-CN.md) · [`MEMORY_LIFECYCLE.zh-CN.md`](MEMORY_LIFECYCLE.zh-CN.md)
> v1 已合并评审结论；本版替换 v1。

## 0. 相对 v1 的变更（每条都对应一个已发现的问题）

| # | v1 的做法 | v2 的做法 | 为什么改 |
|---|---|---|---|
| 1 | 没有会话/轮次结束信号，`runs.status` 靠超时猜 | 引入 `closed_by`（`stop` / `compaction` / `next_prompt` / `timeout` / `failure`），retro 只在 run 关闭后生成 | Claude Code 有 `Stop`/`StopFailure`，OpenHands 有 `AgentFinishAction`；没有结束信号，`goal → steps → outcome` 的 outcome 永远为空 |
| 2 | trust 四档 `user/assistant/tool/external` | 沿用库里**真实枚举** `user/tool/external/derived`，并定义污点传播 `derived = min(输入)` | 库里 CHECK 没有 `assistant`；v1 的枚举是错的；且若 retro 继承"总结"身份，会把 tool 原料洗白 |
| 3 | artifact 7 天、run_steps 90 天 | artifact **30 天**（短于 step 的 90 天）+ `artifact_expired` 显式标记 | 90 天后 step 指向已删文件，比不存更差；artifact 只需覆盖即时排障 |
| 4 | 插件侧同步 HTTP 上报 | 插件侧内存队列 + 批量 flush + 溢出丢最旧（计数） | 并行工具调用时同步上报会拖慢宿主，这是可用性问题不是优化 |
| 5 | 工具事件也走 atomize（`tool_error` atom，逐条） | 成功事件**只落 `source_events` + `run_steps`**；失败事件先落事件，再按 `normalized_error` **聚合**成一条不索引的 note atom（`ZMEM_FAILURE_ATOMS=on`，默认 on） | 过程不是事实；逐条日志化 atom 会污染 FTS 与事实召回，聚合后才可复用 |
| 6 | episode 预算固定 `facts 50 / episode 30 / failures 20` | 动态：episode 仅在命中 run 时占用，上限 30%；其余按 token 预算让位 | 五家成熟项目没有固定配比，RRF 靠排名；硬切会挤掉事实 |
| 7 | 谓词归并到 ≤30 作为 M4 硬指标 | 降级为 P3 可选治理；先落 `normalized_predicate` 字段，不设数量门槛 | 检索靠 BM25/实体，谓词聚合是分析需求，投入产出最差 |
| 8 | `run_steps.seq` 单调递增 | 排序键 `(started_at, call_id)`，可选 `batch_id` | 并行工具调用会让 seq 乱序；Claude Code 用 `PostToolBatch` 解决同类问题 |

**v2.1 修正（§17 的六处，正文已同步）**：assistant 摘要不落 atom（改 `transcript_ref`）、retro 改会话级、失败摘要聚合且不索引、artifact 30 天、工具参数按类型抽取、`runs.vcs_ref`。

## 1. 为什么现在不够用

当前只采集两类数据：用户提示词（`chat.message` → `/v1/events` → atomize）与工具**失败**（`/v1/tool-errors` → 直接 commit atom）。

真实库（241 条 atom / 218 条 source_events）的量化缺口：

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

四个缺陷：

1. **过程缺失**。`kind=event` 仅 5 条，没有"一次任务"的载体。
2. **成功路径缺失**。`plugin/src/hooks.ts` 的 `tool.execute.after` 成功分支直接 `return`。
3. **provenance 断裂**。`handleToolError`（`internal/daemon/context_handlers.go`）直接构造 atom，绕过 `source_events`。
4. **谓词漂移**。同一语义有五个谓词写法，聚合与召回都被削弱。

结论：表结构早就留好了 `tool/file/api/import` 与 `tool/external/derived`，缺的是**写入方**与**过程模型**。

## 2. 目标与非目标

**目标**

- 回答三类问题：这次任务怎么做的、当时怎么失败的、后来怎么修好的。
- 每条 atom 都能回到一条原始事件（provenance 100%）。
- 采集成本有硬上限，且可配。
- 默认安全：工具/模型产出按不可信处理，且**污点可传播**。
- 失败可复用：错误模式能被单独召回。

**非目标**

- 不存 token 流、不存完整对话回放、不存二进制大文件。
- 不做跨机同步，不引入外部数据库（单文件 SQLite + 本地 artifact 文件）。
- 不把"过程"塞进 `memory_atoms`。

## 3. 业界对照（结论级）

详见 v1 §3 与 §3.1/§3.2（Claude Code hooks 分类学、OpenHands action/observation、OTel `gen_ai.*`、以及 `D:\memory-stack` 下五个克隆的实现）。三条被本方案采纳的共识：

1. **原文与派生分离，且开关显式**（graphiti `store_raw_episode_content`、mem0 `infer`）。
2. **写入是显式函数调用**（五家都是 `add()`；zmem 对应 `zmem_add` + hook 自动采集，两条信道分开）。
3. **截断要显式标记**（OpenHands 30k 中间截断并插入标记；OTel 把 arguments/result 标为 Opt-In）。

一条被本方案**放弃**的做法：固定预算配比。RRF 用排名融合，预算只应做上限。

## 4. 四层采集模型

```
L0 原文层   source_events（复用 type 枚举：message/tool/file/api/import）
              │  atomize（仅 message）
L1 事实层   memory_atoms（补 provenance 硬校验）
              │  group by run
L2 过程层   runs + run_steps + artifacts（新增）
              │  summarize（仅 run 关闭后）
L3 汇总层   kind=retro 的 atom（trust=derived 或 tool，见 §7）
```

原则：**越靠下越贵、越靠下越可丢**；L0/L2 有 TTL，L1/L3 与现有 decay/purge 共用生命周期。

### 4.1 L0 事件类型（复用现有 `type` 列，不新增 `kind`）

| type | 触发点 | content 放什么 | metadata 字段 | 默认保留 |
|---|---|---|---|---|
| `message` | `chat.message` / `session.prompt` | 用户原文 | `prompt_id` `session_id` `message_id` `agent` `model` `variant` `kind`（`prompt` / `command`） | 30 天 |
| `tool` | `tool.execute.after`（成功与失败都发） | 一行摘要（`bash: pnpm test → exit 0`） | `tool` `call_id` `batch_id` `status` `exit_code` `duration_ms` `output_bytes` `title` `args`（按工具类型抽取，见下） `args_hash` `truncated` `artifact_id` `error_type` | 90 天（失败 30 天） |
| `file` | 工具报告写入时 | 路径 + 增删行数 | `path` `sha256` `added` `removed` `artifact_id` | 30 天 |
| `api` | CLI / SDK 显式写入 | 调用摘要 | `endpoint` `status` | 30 天 |
| `import` | `.mem` 导入 | 归档摘要 | `archive` `source_schema` | 永久 |

新增列只有四个：`session_id`、`run_id`、`parent_event_id`、`bytes`。**`occurred_at` 必须开始写入**（现在 218/218 为 NULL）；缺它就没有时间轴，decay 也只能用 `recorded_at` 兜底。

上限：`content` 8 KB、`metadata` 2 KB、`title` 512 字符；超限截断并置 `truncated=true`，全文进 artifact。

### 4.2 L1：provenance 与谓词

1. **provenance 硬校验**：`pipeline.Validate` 增加"`source_event_id` 必填"，写入路径不再接受无来源的 atom；`handleToolError` 改为先写 `source_events(type=tool)`，再由失败聚合生成 `kind=note` 的 atom（见 §9）。
2. **谓词**：自由谓词照旧可写，同时写 `normalized_predicate`；别名表 `predicate_terms` 仅供查询聚合，不设数量门槛、不阻塞上线。

### 4.3 L2：过程层

```sql
-- 提案：迁移 002
CREATE TABLE runs (
  id            TEXT PRIMARY KEY,
  session_id    TEXT NOT NULL,
  namespace_id  TEXT NOT NULL REFERENCES namespaces(id),
  owner_agent   TEXT NOT NULL REFERENCES agents(id),
  goal          TEXT NOT NULL,
  status        TEXT NOT NULL,             -- open | done | failed | abandoned
  closed_by     TEXT,                      -- stop | compaction | next_prompt | timeout | failure
  started_at    INTEGER NOT NULL,
  ended_at      INTEGER,
  transcript_ref TEXT,                     -- 宿主会话记录引用（不复制原文）
  vcs_ref       TEXT,                      -- git HEAD + branch，run 开始时采样
  summary_atom  TEXT REFERENCES memory_atoms(id)
);

CREATE TABLE run_steps (
  run_id        TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
  seq           INTEGER NOT NULL,          -- 仅用于稳定展示；排序键是下面两列
  started_at    INTEGER NOT NULL,
  call_id       TEXT,
  batch_id      TEXT,                      -- 并行工具同批
  kind          TEXT NOT NULL,             -- tool | decision | error | fix | permission | command
  tool          TEXT,
  status        TEXT NOT NULL,             -- ok | error | denied
  event_id      TEXT REFERENCES source_events(id),
  artifact_id   TEXT REFERENCES artifacts(id),
  artifact_expired INTEGER NOT NULL DEFAULT 0,
  summary       TEXT NOT NULL,             -- ≤ 200 字，唯一进检索的部分
  PRIMARY KEY (run_id, seq)
);

CREATE TABLE artifacts (
  id          TEXT PRIMARY KEY,
  run_id      TEXT REFERENCES runs(id) ON DELETE SET NULL,
  kind        TEXT NOT NULL,               -- stdout | stderr | diff | file
  path        TEXT NOT NULL,               -- ~/.zmem/artifacts/<id>.txt
  sha256      TEXT NOT NULL,
  bytes       INTEGER NOT NULL,
  expires_at  INTEGER NOT NULL,            -- 默认 30 天（短于 step 的 90 天，靠 artifact_expired 兜底）
  created_at  INTEGER NOT NULL
);
```

要点：`run_steps.summary` 是唯一进检索的部分；全文只在 artifact；artifact 过期后把 `artifact_expired=1`，不是删 step。

### 4.4 L3：汇总层（只在 run 关闭后）

`runs.closed_by` 一旦写入：**会话级**触发一次 retro（覆盖整段会话），落成 `kind=retro` 的 atom 并回填该 run 的 `summary_atom`；`status=failed` 的 run 额外生成一条 run 级 retro（只记失败与修法）。普通 `done` run 不单独生成，避免"每个 prompt 一条 retro"把永久层撑满（见 §17）。

- 边界来源：宿主 `stop`/会话结束 → `closed_by=stop`；`session.compaction` → `compaction`；同一会话出现新 prompt 且上一个 run 仍 open → `next_prompt`；超过 `ZMEM_RUN_IDLE`（默认 30 分钟）→ `timeout`；写入路径抛错 → `failure`。
- **`timeout` 与 `next_prompt` 关闭的 run 不生成 retro**（避免用残缺轨迹编经验），只标状态。

## 5. Hook 契约（6 采 + 2 禁）

| # | hook | 采集什么 | 关键字段 | 禁止/丢弃 |
|---|---|---|---|---|
| 1 | 首次 `chat.message` | 会话元数据（不单独建事件） | `session_id` `cwd` `model` `agent_type` | 配置、env |
| 2 | `chat.message` / `session.prompt` | 用户原文 | `text` `prompt_id` `session_id` `cwd` `model` `variant` | 插件注入块、system 提示 |
| 3 | `tool.execute.before` | **只进内存**：`call_id → started_at / args_hash` | `call_id` `tool` | 参数原文（只存 hash） |
| 4 | `tool.execute.after`（成功） | `type=tool` 摘要事件 | 同 §4.1 `tool` 行 | stdout 全文 → artifact |
| 5 | `tool.execute.after`（失败） | 同上 + `status=error` | 加 `error_type` | 堆栈全文 → artifact |
| 6 | `permission.ask` | 决策事件（`kind=permission`） | `permission` `decision` `permission_mode` | 被请求的参数内容 |
| 7 | `command.execute.before` | `type=message` + `kind=command` | `command` `arguments`（截断） | 命令输出（由 4/5 覆盖） |
| 8 | compaction / 会话结束 | 关闭 run + **会话级** retro | `closed_by` `transcript_ref` | 全量回放 |
| ✗ | `experimental.chat.messages.transform` | **禁采** | — | 全量消息（每请求热路径） |
| ✗ | `shell.env` | 只允许取 `cwd` | `cwd` | `env` 全部值 |

### 5.1 写入链路（插件侧必须异步）

```
hook → 内存环形队列（容量 256，满则丢最旧并计数）→ 定时 flush（1 s 或 32 条）
     → POST /v1/events（5 s 超时）→ 失败放回队列（最多重试 2 次）→ 丢弃并计数
```

- 队列状态通过 `plugin-probe.json` 暴露 `dropped` / `pending`，便于排查"为什么少了事件"。
- 所有上报 fail-open：**采集失败绝不影响宿主**。

### 5.2 三条硬约束

1. **去抖**：同一 `tool + args_hash` 在 10 s 内只记一次（重复错误只加计数）。
2. **脱敏**：插件侧一次、daemon admission 一次、artifact 落盘前再一次。
3. **配对超时**：`call_id` 5 分钟未配对则丢弃，避免内存泄漏。

## 6. 边界与闭合

| 信号 | 来源 | 作用 |
|---|---|---|
| `prompt_id` 首现 | `chat.message` / `session.prompt` | 新建 run，`status=open` |
| `stop` | 宿主停止事件（若可用） | `closed_by=stop`，生成 retro |
| compaction | `session.compaction` | `closed_by=compaction`，生成 retro |
| 新 prompt 出现 | 同上 | 上一个 open run → `closed_by=next_prompt`（不生成 retro） |
| 空闲超时 | `ZMEM_RUN_IDLE` | `closed_by=timeout`（不生成 retro） |

**为什么不硬造"任务边界"**：五家成熟项目里，run/episode 的边界都是显式的（graphiti 的 `add_episode`、OpenHands 的 `AgentFinishAction`、Claude Code 的 `Stop`）。zmem 若自己猜"多轮=一个任务"，只会造出无法验证的边界；宁可先用 prompt 边界 + 关闭原因，把不确定性写在 `closed_by` 里。

## 7. Trust 与污点传播

库里真实枚举：`user` / `tool` / `external` / `derived`（无 `assistant`）。定义偏序：

```
external (0) < tool (1) < derived (2) < user (3)
```

规则：

1. **派生内容按输入取最小**：`retro.trust = min(所有输入 trust)`。用 tool 原料总结出来的 retro 只能是 `tool`，不能因为"模型生成"就升到 `derived`。
2. **注入围栏按档位**：`user` 不围栏；`derived` 标注"模型总结"后围栏；`tool`/`external` 围栏且不允许回写 `visibility=global`。
3. **`run_steps.summary` 恒按 `tool` 处理**（即便由模型生成），因为它描述的是工具行为。

这一条是 zmem 相对五家开源项目的独有能力（它们没有 trust 轴），也是最容易被自己绕过的部分，所以必须写成不可选规则。

## 8. 保留、体积与一致性

| 对象 | 默认 TTL | 过期动作 |
|---|---|---|
| L0 `message` | 30 天 | `prune` 软删 → `purge` 硬删 |
| L0 `tool`（成功） | 90 天 | 同上 |
| L0 `tool`（失败） | 30 天 | 同上 |
| artifact | **30 天（短于 step）** | 删文件，置 `run_steps.artifact_expired=1` |
| `run_steps` | 90 天 | 保留 run 行，删明细 |
| L1 / L3 atom | 永久 | 只有 `status` 变化 |

一致性规则（新增）：artifact 允许先于 step 过期（30 < 90），但过期时必须置 `artifact_expired=1`；episode lane 组装时若该标记为 1，就不再提示"详见输出"。

体积预算（验收口径）：每会话 ≤ 200 事件、原文 ≤ 5 MB、artifact ≤ 20 MB；库增长每 100 次工具调用 ≤ 2 MB（不含文件）。

## 9. 检索变化

1. **episode lane**（新）：命中 `run_steps.summary` 或 `runs.goal` 时，按 `(started_at, call_id)` 顺序拼接该 run 的 step 摘要；只在命中时占用预算，**上限 30%**。
2. **failures lane**（新）：从 `run_steps(status=error)` 召回，命中后优先给 `kind=fix` 的后续 step。
3. **失败摘要除外，但也不进主 FTS**：成功的工具事件不是 atom，天然不进 `memory_fts`；失败聚合生成的 `kind=note` atom（`ZMEM_FAILURE_ATOMS=on`，默认 on）**标记为不索引**，只由 failures lane 按 `normalized_error` 召回。
4. **预算动态化**：`episode` 未命中时全部让给 facts；命中时 `facts` 降至 50%，剩余给失败的 fix。

## 10. 兼容与迁移

- **schema v2**：新增 3 表（`runs` / `run_steps` / `artifacts`）+ `source_events` 4 列，全部 additive；`type` 与 `trust` 枚举复用，不动核心约束；当前库 `schema version = 1`，可原地 `migrate`。
- **backfill**：为 29 条无 provenance 的 `tool_error` atom 补 `source_events`（`content` 取 `evidence_span`，标 `backfilled=true`，且**不参与** episode lane）。
- **能力协商**：`runtime.json` 增 `capabilities: ["events.v2"]`；旧 daemon 收到未知 `type` 或 `kind` 返回 400（便于发现版本错配），旧插件继续只发 `message` 也能工作。
- **开关**：`ZMEM_CAPTURE=tools|full|off`（默认 `tools`）、`ZMEM_KEEP_RAW=on|off`（默认 on）、`ZMEM_FAILURE_ATOMS=on|off`（默认 on，不进主 FTS）、`ZMEM_ARTIFACT_TTL=720h`（默认 30 天）、`ZMEM_RUN_IDLE=30m`。

## 11. 分阶段落地

| 阶段 | 内容 | 验收（可测） |
|---|---|---|
| **M1** 采集骨架 | `source_events` 4 列 + `runs/run_steps`（含 `vcs_ref` / `transcript_ref`）+ 插件 before/after 配对 + 成功上报 + 异步队列 + 迁移 002 | 跑一轮真实会话：`runs` ≥ 1、`run_steps` ≥ 5、`occurred_at` 非空率 100%、`vcs_ref` 非空、`dropped=0`（或可解释）、`go test ./...` 通过 |
| **M2** 安全与体积 | `artifacts` + TTL 一致性校验 + 双次脱敏 + `closed_by` 全路径 | 含假密钥的 stderr 不出现明文；artifact 过期后 `artifact_expired=1` 且检索不再提示；五种 `closed_by` 各有用例 |
| **M3** 汇总与检索 | 会话级 retro（+ 失败 run 的 run 级 retro）+ episode lane + failures lane + 动态预算 | 固定 fixture：一次 5 轮会话只产生 1 条 retro；给定一次失败+修复的 run，"上次这个错误怎么解决的"能在 context 中返回 fix step |
| **M4** 治理（可选） | `normalized_predicate` + 别名表；指标面板 | 谓词聚合可查即可，**不设数量门槛** |

每阶段必须满足：迁移可回滚、旧插件仍可写入、fail-open 不回归。

## 12. 风险与反模式

- **把过程当事实**：工具事件 atomize 后会污染事实召回——默认不 atomize（§0-5）。
- **信封式信任**：retro 由模型生成就标 `derived`，会把 tool 原料洗白——用 `min()` 传播（§7）。
- **悬空 artifact**：step 比 artifact 活得久，检索会指向空文件——TTL 对齐 + 显式标记（§8）。
- **热路径采集**：`messages.transform` 每请求都跑，落库会放大写——禁采。
- **同步上报**：并行工具时拖慢宿主——异步队列（§5.1）。
- **边界靠猜**：自造"多轮=任务"的边界无法验证——用 `closed_by` 显式化（§6）。

## 13. 决策记录（已定，可调）

| # | 问题 | 决定 | 理由 | 可调 |
|---|---|---|---|---|
| D1 | 失败摘要是否成 atom | **成**：`kind=note`，按 `normalized_error` 聚合，**不进主 FTS** | "上次这个错误怎么修的"是核心场景；不索引则不会稀释事实召回 | `ZMEM_FAILURE_ATOMS=off` |
| D2 | retro 由谁生成 | **本地 `internal/llm`**；抽取失败时宁可不生成，也不调用宿主模型 | 离线可测、不占宿主热路径；质量属于后续优化 | `ZMEM_RETRO=local\|off` |
| D3 | `RUN_IDLE` 的语义与默认值 | **距该会话最后一个事件 30 分钟**（不是 run 总时长）；超时 → `closed_by=timeout`，不生成 retro | 用"无活动"而非"总时长"，长任务不会被误判 | `ZMEM_RUN_IDLE` |

## 14. 与成熟项目的差距登记（v2 自评，未修完）

这一节不是计划外延，而是"v2 还不够完整"的清单。每条都标注 maturity 对照、v2 现状、缺口等级。

### 14.1 采集维度缺口（影响正确性）

| # | 缺口 | 成熟项目怎么做 | v2 现状 | 等级 |
|---|---|---|---|---|
| G1 | **工具参数完全不存** | OpenHands `CmdOutputObservation.command` 存完整命令；OTel `gen_ai.tool.call.arguments` 标 Opt-In（可选≠禁止） | 只存 `args_hash`，step 摘要写不出"跑了什么" | P0 |
| G2 | **assistant 内容无档** | mem0 从 assistant 消息里也抽事实（`prompts.py` L173 专有 assistant 版提示）；Letta recall 全量存 | 只有 retro，决策原话丢失 | P0 |
| G3 | **重试/因果链缺失** | OpenHands `LoopRecoveryAction` / `LoopDetectionObservation`；Claude Code `PermissionDenied.retry` | 只有 `call_id`/`batch_id`，没有 `attempt`、`prev_step` | P0 |
| G4 | **重复不聚合** | mem0 ADD-only + 时间共存；cognee `memify` 合并/衰减节点 | 只按 TTL prune，同一失败每周出现就是每周一条 | P0 |
| G5 | **子代理无嵌套 run** | Claude Code `SubagentStart/Stop` + `agent_id`/`agent_type` | 只有 `parent_event_id`，没有 `parent_run_id` | P1 |
| G6 | **会话来源未记录** | Claude Code `SessionStart.source` = startup/resume/clear/compact/fork | 只有 `session_id`，resume 与新建无法区分 | P1 |
| G7 | **文件读取未采** | OpenHands `FileReadAction` / `FileReadObservation` | 只有 `file_change`（写），"读了哪些文件"缺失 | P1 |
| G8 | **成本/token 未采** | OTel usage attributes；LangSmith run metrics | 只记 `model`，无法回答"哪个模型更省" | P2 |

### 14.2 治理维度缺口（影响可运营性）

| # | 缺口 | v2 现状 | 等级 |
|---|---|---|---|
| G9 | **artifact 与导出的一致性未定义** | §10 只说 artifact 不进 `.mem`，没说导入后 `artifact_id` 怎么置 `missing` | P0 |
| G10 | **缺采集指标** | 只有 probe 里的 `dropped`；缺 `received/accepted/rejected` 按 hook 分 | P1 |
| G11 | **缺开关矩阵** | 8 个开关（`ZMEM_CAPTURE`/`KEEP_RAW`/`FAILURE_ATOMS`/`RUN_IDLE`/`ARTIFACT_TTL`/`RAW_TTL`/`EMBEDDINGS`）的组合行为未定义 | P1 |
| G12 | **缺容量模型** | 有每会话预算，没有"一天 50 次会话、一年多少 GB"的估算与告警阈值 | P1 |
| G13 | **run 的可见性未定义** | `runs`/`run_steps` 只有 `namespace_id`；`shares` 与跨 agent 读取的关系没写 | P1 |
| G14 | **external 内容的硬边界** | §7 只限制不能写 `visibility=global`；未规定"external 永不进 facts" | P0 |

### 14.3 明确的非目标（有意识不抄）

| 不抄 | 代价（要写进 README） |
|---|---|
| 向量/embedding 检索 | 语义召回弱于 mem0/graphiti/cognee；`atom_embeddings` 表保留为未来开关 |
| 记忆类型分类目录（mem0 `categories`、cognee `DataPoint`） | 无法按类型路由采集，只能靠 `kind` 枚举 |
| 全量 transcript 回放（Claude Code `transcript_path`） | 不能"重放一次会话"，只能按事件重建摘要 |

### 14.4 v3 变更清单（落地顺序）

| 优先级 | 变更 | 改动位置 |
|---|---|---|
| P0-1 | 工具参数**按工具类型结构化抽取**（`bash → command`、`read/edit → path(+diff_stat)`，其余 512 字符兜底），`args_hash` 仅用于去重 | §4.1 `tool` 行、§5、§17 O5 |
| P0-2 | 不复制 assistant 原文：`runs.transcript_ref` 指向宿主记录，retro 生成时按需读取（替代"assistant 摘要 atom"） | §4.3、§16.1 |
| P0-3 | `run_steps` 增 `attempt`、`prev_step_id`，同 `args_hash` 连续失败只升 `attempt` | §4.3、§9 failures lane |
| P0-4 | 失败聚合：同 `namespace + tool + normalized_error` 归并为一条 atom，带 `occurrence_count` / `last_seen_at` | §4.2、§9 |
| P0-5 | 导出规则表：artifact 不导出，导入后 `artifact_expired=1` 且 `artifact_missing` | §10 |
| P0-6 | external 内容硬边界：只进 `source_events` + episode，**永不**进 `memory_atoms` | §7 |
| P1-1 | `runs` 增 `parent_run_id`、`session_source`（startup/resume/compact/fork） | §4.3、§6 |
| P1-2 | 采集指标表 `capture_stats`（按 hook 记 received/accepted/rejected/dropped/avg_bytes） | §10 |
| P1-3 | 开关矩阵文档化（默认值 × 组合行为） | 新增 §10.1 |
| P1-4 | 容量模型：`每会话事件数 × 平均大小 × 会话/天` 的估算表 + 告警阈值 | 新增 §8.1 |
| P2-1 | `usage` 元数据（若宿主提供 token 数） | §4.1 |
| P2-2 | 文件读取事件（`metadata.paths_read`，不新增 type） | §4.1 |

**结论**：v2 是"可实现且自洽"的骨架，但按 maturity 对照还差 6 个 P0 项；其中 G1/G2/G3/G4 不修，产物会退化成"有轨迹、无细节、易膨胀"的日志库，与五家成熟项目的差距不会被 TTL 或检索补回来。

## 15. 防退化：怎么做到"记全"却不拖慢检索"

核心判断：**采得多 ≠ 检索变慢**，前提是把"写入面"和"检索面"彻底隔开。日志库之所以慢，不是因为它写得多，而是因为**所有写入都进了同一张检索索引**。

### 15.1 三层隔离（硬规则，不可配置）

| 层 | 内容 | 是否进 `memory_fts` | 何时被查 |
|---|---|---|---|
| 事实层 | `memory_atoms`（含 retro） | ✅ 唯一进主索引的层 | 每次 `search` / `context` |
| 过程层 | `run_steps.summary`、`runs.goal` | ❌ 独立索引（可选建），默认不参与 BM25 | 仅当查询判定为"怎么做 / 上次怎么失败" |
| 原文层 | `source_events`、`artifacts` | ❌ 无索引 | 仅按 id 直取（审计 / reextract） |

对应的三条禁令：

1. **事件永不进主索引**。`source_events` 与 `run_steps` 不建 FTS5；失败聚合出的 note atom 虽然存在，也标记为不索引，只由 failures lane 召回。
2. **过程层查询必须显式触发**。`search` 默认只查事实；`zmem search --episodes` 或命中失败词（"为什么失败/上次怎么修"）时才开过程 lane。没有这个分流，"多采"就会变成"每次搜索都扫日志"。
3. **原文按 id 直取**。artifact 与事件只通过 `run_id` / `event_id` 主键访问，不参与任何全文检索。

### 15.2 容量与检索代价（量化，用来验证 TTL 不是拍脑袋）

单会话实测口径（一次中等任务）：

```
message 事件   ≈ 5    （用户 prompt）
tool 事件      ≈ 40   （平均每次 8 个工具调用 × 5 轮）
assistant 摘要 ≈ 10
run_steps      ≈ 40
新增 atom      ≈ 15   （只有 message 走 atomize）
```

按每天 5 个会话估算：

| 对象 | 每天 | 一年 | 平均大小 | 一年体积 |
|---|---|---|---|---|
| `source_events` | 275 | ~100k | 0.5 KB（截断 8 KB 上限） | ~50 MB |
| `run_steps` | 200 | ~73k（受 90 天 TTL 限制，稳态 ~18k） | 0.2 KB | ~4 MB（稳态） |
| `memory_atoms` | 75 | ~27k | 0.6 KB | ~16 MB |
| `artifacts` | ~40 个文件 | 稳态 ~1.2k 个（30 天） | 20 KB 均值 | ~24 MB |

检索侧的关键数字：**进主索引的只有 `memory_atoms`**，稳态 27k 行、16 MB，FTS5 + BM25 在这个量级是毫秒级。如果按"全记"方案把一年 100k 条事件也塞进 `memory_fts`：索引体积约 4 倍、候选集 4 倍，且大量 `exit 0 / ok` 的重复文本会让 BM25 的 IDF 失效——**这才是"检索变慢 + 结果变差"的真实机制**，与总数据量无关，与"是否进了同一张索引"有关。

### 15.3 克制采集的五条约束（对应 §14 的 P0）

| 约束 | 做法 | 若不做 |
|---|---|---|
| C1 聚合优于堆积 | 同一 `namespace + tool + normalized_error` 归并为一条，`occurrence_count++`（G4） | 同一错误一周 20 条，互稀释 |
| C2 有损优先 | 事件只存摘要（8 KB），全文进 artifact（30 天） | 原文膨胀 10 倍 |
| C3 过程不进事实 | 工具事件默认不 atomize（§0-5） | 日志污染事实召回 |
| C4 会话有预算 | 每会话 ≤ 200 事件、≤ 5 MB；超限丢最旧并计数 | 一个死循环脚本刷爆库 |
| C5 默认关、显式开 | `ZMEM_CAPTURE=tools`（非 full）、`FAILURE_ATOMS=on`（不索引）、`ARTIFACT_TTL=30d` | 默认即全量，等于没有开关 |

### 15.4 回答"会不会变成日志库"

**不会，只要三条纪律被写成不可配置的规则**：事件不进主索引、过程查询显式触发、重复必须聚合。

反过来，最容易滑向日志库的三个动作是：

1. 为了让"失败也能搜到"而把失败摘要也建进主 FTS，且不聚合 → 主索引被日志稀释；
2. 为了"轨迹完整"而把 `run_steps.summary` 也建进 FTS → 每次 search 都扫过程层；
3. 为了"方便"把 artifact 全文内联进事件 → 体积和时间戳一起爆。

这三条都不在"要不要采"的层面，而在"采了往哪儿放"的层面——所以本设计的防线不是克制采集，而是**分层 + 索引隔离 + 显式触发**。

## 16. 四个"不采"的复核，以及对现有自动链路的兼容性

### 16.1 这四类在成熟项目里到底采不采

| 不采项 | 成熟项目实际做法 | 结论 |
|---|---|---|
| **assistant 原文** | Letta recall 全量存；mem0 `infer=False` 逐条存、`infer=True` 也从 assistant 消息抽（`prompts.py` 有专门 assistant 版）；Graphiti `EpisodeType.message` 按 `speaker: message` 入；LangMem 把 assistant 回复一起喂给抽取器 | **被采**：多数项目保留（原文或抽取素材） |
| **全量消息（每请求）** | Claude Code 由**宿主**写 `transcript_path`，hook 只拿路径；Letta / OpenHands 由框架持久化整条会话 | **被采，但主体是宿主/框架，不是记忆插件** |
| **`shell.env` 环境变量值** | 没有任何项目存 env 值；OpenHands 的 `CmdOutputMetadata` 只存 `username` / `hostname` / `working_dir` / `py_interpreter_path` | **没人采**，我们的做法与业界一致且更严 |
| **token 流 / 二进制 / 完整回放** | token 只存用量（OTel `gen_ai.usage.*`、LangSmith metrics），不存流；cognee 对 PDF/图片是**抽文本**而非存二进制；Claude Code / Letta / OpenHands 的回放能力来自宿主事件流 | **流不采、回放由宿主承担** |

关键区别：成熟项目里"assistant 原文 + 全量消息 + 回放"三件事是**宿主/harness 的职责**，记忆层通常只存引用或摘要。zmem 现在既是记忆层又贴着宿主，所以正确的做法不是"我们全存"，而是**存引用**：

- `runs` 增加 `transcript_ref`（宿主会话存储的路径或 id，如 OpenCode 的会话记录），retro 生成时按需读取；
- assistant 原文**不进** `source_events`，只保留摘要（§14.4 G2），需要原文时用 `transcript_ref` 回溯；
- 好处：体积不变、隐私面不扩大、仍能回答"当时模型怎么说的"。

### 16.2 对现有自动采集的影响

| 现有能力 | 位置 | 重构后 | 风险与对策 |
|---|---|---|---|
| 提示词自动采集 | `chat.message` / `session.prompt` → `POST /v1/events` | **保留**，同一端点，补 `prompt_id`/`occurred_at` | 与工具事件共用插件队列 → 给提示词**高优先队列**，工具事件溢出时先丢工具 |
| 失败自动上报 | `tool.execute.after` 失败 → `/v1/tool-errors` | 改为先写 `source_events(type=tool)`；`/v1/tool-errors` 保留为兼容端点 | 旧插件仍打老端点，daemon 内部转成事件 |
| 守护进程自动拉起 | `hook-core.ts` `trySpawnDaemon` | **不变** | 采集失败仍 fail-open |
| 上下文自动注入 | `transform` / `session.context` | **路径不变**，但 `context` 接口将支持 `episodes` | **注入必须硬编码 `episodes=false`**，否则每次注入都带过程摘要、吃掉 token 预算 |

### 16.3 对现有自动检索的影响

| 现有行为 | 重构后 | 说明 |
|---|---|---|
| `search` / `context` 默认排序 | **不变** | `decay.go` 公式与边界不动；facts lane 的 BM25/实体/RRF 不动 |
| 注入的一次性与去重标记 | **不变** | 判定基于消息里的 marker，与采集结构无关 |
| 检索面 | 新增**可选**过程 lane | 只有 `--episodes` 或意图命中才开启；默认关闭 |
| 旧数据的 `occurred_at` | 仍为 NULL | 查询用 `COALESCE(occurred_at, recorded_at)`；decay 仍以 `last_accessed` 为主 |

### 16.4 三条回归保护（写进验收）

1. **注入不带过程**：`context` 注入路径断言 `episodes=false`，加一条测试防止被改回 true。
2. **提示词不被工具事件挤掉**：队列分级 + 溢出只丢工具事件；`dropped` 指标按类型分开计数。
3. **旧插件可用**：缺少 `occurred_at` / 新 `type` 时，daemon 按 `recorded_at` 兜底并 200；`capabilities` 只用于决定是否下发新能力，不作为硬门槛。

## 17. 结论：采集面基本对，atom 化策略要改

**判定**：采/不采的**清单**接近最优（9 类该采、4 类该弃，全部有业界对照）；真正的问题在**"采完之后谁变成常驻 atom"**——这是唯一会让主索引持续膨胀的环节。

### 17.1 必须修正的六处

| # | 当前写法 | 问题（量化） | 改为 |
|---|---|---|---|
| O1 | assistant 摘要落成永久 atom | 10 条/会话 × 5 会话 = **50 条/天 ≈ 1.8 万/年**，比"用户事实"（75/天）还多，主索引被摘要淹没 | **不落 atom**：assistant 只在生成 retro 时按需读取（`transcript_ref`），摘要本身不入库 |
| O2 | retro 按 run（每个 prompt 一个）生成，TTL 永久 | 5 个/会话 × 5 = **25 条/天 ≈ 9 千/年**，且都是永久 | **会话级 retro**（1 条/会话 = 5/天）；只有 `status=failed` 的 run 才额外生成 run 级 retro |
| O3 | `ZMEM_TOOL_ATOMS=off` 与"失败聚合（`occurrence_count`）"自相矛盾 | 关掉 atom 就没有可聚合的载体，同一错误永远散落在 `run_steps` 里 | **失败摘要单独成 atom**（`kind=note`、**不进主 FTS**、按 `normalized_error` 聚合），由 failures lane 检索 |
| O4 | artifact TTL 90 天（与 step 对齐） | 90 天 × 3.6k 文件 ≈ 72 MB，而实际复用在 7 天内完成 | artifact **30 天** + `artifact_expired` 标记；step 仍 90 天 |
| O5 | 工具参数统一截断 512 字符 | 长命令/长路径会被截掉关键部分（OpenHands 是按工具类型取字段） | **按工具类型结构化抽取**：`bash → command`、`read/edit → path (+diff_stat)`、其余 → 512 字符摘要兜底 |
| O6 | 无版本上下文 | "这次改动基于哪个提交"无法回答；coding agent 场景刚需 | `runs` 增 `vcs_ref`（`git rev-parse HEAD` + branch），run 开始时采样一次 |

### 17.2 一处删减

- **删掉 P2 的 `file_read` 字段**：读文件的路径已经在对应 `tool` 事件的参数摘要里，再开一个字段是重复（OpenHands 有 `FileReadAction` 是因为它自己就是执行器；zmem 只是观察者）。

### 17.3 修正后的容量（同一口径重算）

| 方案 | atom/天 | atom/年 | 主索引构成 |
|---|---|---|---|
| 修正前 | 15 + 50 + 25 = **90** | ~33k | 事实 50% · assistant 摘要 33% · retro 17% |
| 修正后 | 15 + 0 + 5 = **20** | ~7.3k | 事实 75% · retro 25% |

主索引体积从约 20 MB/年 降到约 5 MB/年，且"用户事实"占绝对多数——这才是"检索速度不被日志拖累"的实质，而不是靠 TTL 清理。

### 17.4 仍然维持不变的判断

- **不采**：assistant 原文（用 `transcript_ref`）、全量消息（宿主职责）、env 值（没人采）、token 流/二进制/回放（宿主职责）。
- **不采**的四类与成熟项目一致，不需要再讨论。
- `decay.go`、RFM/BM25 融合、注入的 `episodes=false` 红线，均不受本轮修正影响。

## 18. 就绪检查表

### 18.1 已冻结（编码阶段不再改）

| 项 | 值 |
|---|---|
| schema v2 | 3 张新表（`runs` / `run_steps` / `artifacts`）+ `source_events` 4 列，全部 additive |
| 事件类型 | 复用现有 `type`：`message` / `tool` / `file` / `api` / `import` |
| trust | `user` / `tool` / `external` / `derived`，派生内容取 `min(输入)` |
| retro 粒度 | 会话级 1 条；仅 `status=failed` 的 run 额外一条 |
| artifact TTL | 30 天（step 保留 90 天，靠 `artifact_expired` 兜底） |
| 索引边界 | 只有 `memory_atoms` 进 `memory_fts`；失败 note atom 标记不索引 |
| 注入红线 | `context` 注入恒为 `episodes=false` |
| 过程查询 | 默认关闭，`--episodes` 或意图命中才开，episode 上限 30% 预算 |
| provenance | `source_event_id` 必填，`occurred_at` 必填 |

### 18.2 可调项（默认值即可开工）

| 开关 | 默认 | 说明 |
|---|---|---|
| `ZMEM_CAPTURE` | `tools` | `full` 才额外采原文全文对应的场景 |
| `ZMEM_KEEP_RAW` | `on` | 关掉则抽取后清空 `source_events.content` |
| `ZMEM_FAILURE_ATOMS` | `on` | 失败摘要聚合成 note atom（不索引） |
| `ZMEM_ARTIFACT_TTL` | `720h` | 30 天 |
| `ZMEM_RAW_TTL` | `720h` | 30 天 |
| `ZMEM_RUN_IDLE` | `30m` | 距最后一个事件 |
| `ZMEM_RETRO` | `local` | 本地抽取器 |
| `ZMEM_EMBEDDINGS` | `off` | 非目标，表保留 |

### 18.3 开工顺序（M1）

1. 迁移 `002_capture.sql` + `internal/domain` 类型（纯加法，行为不变，可先合）
2. `internal/store` 读写 + 单测（此时外部行为仍为 v1）
3. `internal/daemon`：`/v1/events` 接受 `type`、新增 `/v1/runs`、`handleToolError` 改为事件优先
4. `plugin`：`tool.execute.before` 配对 + 成功上报 + 队列分级
5. 跑一轮真实会话，按 §11 的 M1 验收项核对

### 18.4 已知未决但不阻塞

- backfill 脚本的幂等实现细节（按 `content_hash` 去重，独立事务）
- UI 时间线视图（P2）
- 向量检索（明确非目标，表保留）

### 18.5 一致性自检（本轮已跑）

- 全文无 `ZMEM_TOOL_ATOMS` 的现行用法（仅 §17 记录旧问题）
- artifact TTL 全文统一为 30 天；step 仍 90 天
- retro 全文统一为"会话级 + 失败 run 级"
- `transcript_ref` / `vcs_ref` 在 DDL、Hook 契约、验收项三处一致
