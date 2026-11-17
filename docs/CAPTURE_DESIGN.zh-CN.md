# 采集层重构设计（Capture Design）

> 状态：提案（schema v2）· 范围：`plugin/` 采集钩子 + `internal/daemon` 写入接口 + `internal/store` 数据模型
> 关联：[`ARCHITECTURE_CURRENT.zh-CN.md`](ARCHITECTURE_CURRENT.zh-CN.md) · [`MEMORY_LIFECYCLE.zh-CN.md`](MEMORY_LIFECYCLE.zh-CN.md)

## 1. 为什么现在不够用

当前只采集两类数据：

| 来源 | 入口 | 落地 | trust |
|---|---|---|---|
| 用户提示词 | `chat.message` / `session.prompt` → `POST /v1/events` | `source_events` → atomizer → `memory_atoms` | `user` |
| 工具**失败** | `tool.execute.after` 失败分支 → `POST /v1/tool-errors` | 直接 commit 一条 atom（`predicate=tool_error`） | `tool` |

用真实库（240 条 atom）量化这个缺口：

```
kind      fact 140 · note 33 · preference 29 · decision 21 · task 12 · event 5
trust     user 211 · tool 29
有 source_event 证据   211 / 240        ← 29 条 tool_error 全部没有 provenance
predicate 去重后 80+ 种，绝大多数只出现 1 次
status    active 240 / 240             ← 生命周期字段存在，但没有一处真正发生过
```

由此得到四个具体缺陷：

1. **过程缺失**。只知道"用户说过什么"，不知道"实际做了什么、结果如何"。240 条 atom 里 `kind=event` 只有 5 条，没有任何"一次任务"的载体。
2. **成功路径缺失**。工具成功输出的分支在 `plugin/src/hooks.ts` 里直接 `return`，于是"这个错误上次是怎么修好的"永远检索不到；库里只有失败。
3. **provenance 断裂**。`handleToolError`（`internal/daemon/context_handlers.go`）直接构造 atom 落库，不经过 `source_events`，所以这 29 条记忆不可回溯、不可 reextract、不进事件账本。
4. **谓词漂移**。`偏好` / `偏好使用` / `偏好参考` / `偏好参考风格` / `偏好风格参考` 是同一件事的五个版本，聚合与召回都被削弱。

结论：不是"再加一种事件"就能解决，需要把**采集分成层**，并且把"引用而非复制"作为默认。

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

### 4.1 L0：事件类型扩展

`source_events` 新增列：`kind`、`session_id`、`run_id`、`parent_event_id`、`bytes`。

| kind | 触发点 | 内容 | 默认保留 |
|---|---|---|---|
| `message` | `chat.message` / `session.prompt`（现有） | 用户原文 | 30 天 |
| `assistant_turn` | 会话结束或 compaction | 助手回复的**摘要**，不存原文 | 30 天 |
| `tool_call` | `tool.execute.after`（新增成功分支） | 工具名、参数摘要、状态、耗时、退出码 | 90 天 |
| `tool_result` | 同上 | 结果摘要 + artifact 指针（不存 stdout 全文） | 7 天 |
| `file_change` | 工具报告写入时 | 路径、增删行数、`sha256`（diff 存 artifact） | 30 天 |
| `session_summary` | compaction / 会话结束 | 目标、结论、未决项 | 永久（走 atom） |

摘要上限：单事件 8 KB（`redact → truncate → 标记 truncated=true`），超过部分写 artifact 文件并在事件里留指针。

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

## 5. 采集契约（按现有 hook 落位）

| 位置 | 现状 | 改法 |
|---|---|---|
| `plugin/src/hooks.ts` `chat.message` | 采集原文 | 不变；补 `session_id` |
| `plugin/src/hooks.ts` `tool.execute.after` | **成功分支直接 return** | 成功分支也上报，`kind=tool_call` + 摘要；失败分支继续走 `/v1/tool-errors` |
| `plugin/src/v2-hooks.ts` `session.prompt` | 采集原文 | 不变 |
| `plugin/src/v2-hooks.ts` `tool.execute.after` | 只报失败 | 同上 |
| 新增 `session.compaction` 后置 | 只注入上下文 | 追加一次 `session_summary` 上报 |
| `plugin/src/hook-core.ts` `trySpawnDaemon` | 首次失败才拉起 | 不变（采集不应阻塞宿主） |

三条硬约束：

1. **失败开放**：任何采集调用超时/失败都不得影响宿主（现有 5 s 超时 + fail-open 已满足，扩展时保持）。
2. **去抖**：同一 `tool + 参数哈希` 在 10 s 内只记一次；同一 run 内重复错误只加 `count`。
3. **同步脱敏**：所有上报在插件侧先做一次 `redact`，daemon 侧 `admission` 再做一次（双保险，且 artifact 落盘前必须过第二遍——历史教训是密钥出现在 stderr 里）。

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

- **schema v2**：新增 4 张表 + `source_events` 5 列，全部 additive；旧库可直接 `migrate`。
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
