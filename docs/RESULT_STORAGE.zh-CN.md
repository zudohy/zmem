# 执行结果存储设计（Result Storage）

> 状态：定稿 v2（已合并 §12 结构自检与 §13 链路自检） · 范围：`plugin/src`（上报）· `internal/store`（schema）· `internal/daemon`（读写）· Inspector（展示）
> 前置：[`CAPTURE_DESIGN.zh-CN.md`](CAPTURE_DESIGN.zh-CN.md)（四层采集模型）· [`REFACTOR_PLAN.zh-CN.md`](REFACTOR_PLAN.zh-CN.md)（实施清单）

## 1. 现在的问题

`tool.execute.after` 能拿到 `output.output`（完整结果），但当前只做了两件事：

| 结果 | 现状 | 后果 |
|---|---|---|
| 成功 | 只存一行摘要（`tool(args): title`）和 `output_bytes`，正文丢弃 | 回答不了"这条命令上次输出是什么"，而这恰是复用价值最高的部分 |
| 失败 | 正文截 32 KB 存进 `source_events.content` | 只有失败可回看，成功不可；截断只留头部，报错尾部常被切掉 |
| 状态判定 | 依赖插件/宿主是否给出错误标记 | `exit code != 0` 但无标记时会被记成 `ok` |

用真实库对照：`source_events` 中 `type=tool` 的事件有正文（失败），`run_steps` 只有摘要，`memory_atoms` 里没有成功结果——三层之间没有"结果正文"的落点。

## 2. 成熟项目怎么存

| 项目 | 结果正文 | 截断 | 与"记忆"的关系 | 备注 |
|---|---|---|---|---|
| **OpenHands** | 存，`CmdOutputObservation` | 30,000 字符，**首尾各半 + 显式中断标记** | 不进记忆，属 observation 事件流 | `exit_code`/`working_dir`/`pid` 是一等元数据；`success` 由 exit_code 派生 |
| **Letta** | 存，recall 全量消息 | 不截断（交给上下文窗口） | 只有 agent 主动 `archival_memory_insert` 才成记忆 | — |
| **Graphiti** | 存，episode 原文 | 不截断 | 原文与图谱分离，`store_raw_episode_content` 可关 | episode 是 provenance 锚点 |
| **mem0 / LangMem** | 不直接存 | — | 只抽 facts / episodic 经验 | 没有 tool 事件概念 |
| **Claude Code** | 宿主写 `transcript_path` | 由宿主负责 | hook 只拿引用 | 记忆层不复制原文 |

三条共识，也正是我们该抄的：

1. **结果正文存"事件层"，不存"事实层"**（OpenHands / Graphiti / Claude Code）。
2. **截断要显式且保留尾部**（OpenHands 的首尾各半），否则堆栈与结论丢失。
3. **`exit_code` 是一等字段，状态由它派生**（OpenHands），而不是靠错误标记猜。

我们**不抄**的部分：Letta 的全量不截断（本地单机要控体积）、mem0 的"把结果抽成事实"（会把 `exit 0` 变成永久噪声）、文件级 artifact（上一轮评估已放弃）。

## 3. 目标与非目标

**目标**

- 成功与失败都能回看**有界的结果正文**，且能定位到具体 step。
- 结果正文**不进 FTS、不进 atom**，不稀释事实召回。
- `exit_code`、`cwd`、`status` 三者一致，状态不再靠猜。
- 体积可控：单条有上限，按结果类型分层 TTL。

**非目标**

- 不存无界输出、不存二进制、不存完整会话回放。
- 不把工具结果 atomize（成败都不）。
- 不新建独立的 artifact 文件机制（表保留，暂不用）。

## 4. 存储模型：三处落点，各司其职

```
tool.execute.after
   │  content = 一句话摘要              body = 结果正文（有界）
   ▼
source_events(type=tool, trust=tool)   ← 正文唯一落点（schema 006 新列）
   │  content（摘要）
   ▼
run_steps(summary, status, exit_code…) ← 过程层的可检索摘要与元数据
   │  失败时聚合
   ▼
memory_atoms(predicate=tool_error)     ← 只有失败进事实层（保持不变）

memory_fts                             ← 三处都不进（结果正文永不索引）
```

### 4.1 schema 变更（迁移 006，纯加法）

```sql
ALTER TABLE source_events ADD COLUMN body TEXT NOT NULL DEFAULT '';
ALTER TABLE source_events ADD COLUMN body_bytes INTEGER NOT NULL DEFAULT 0;
ALTER TABLE source_events ADD COLUMN body_truncated INTEGER NOT NULL DEFAULT 0;
ALTER TABLE source_events ADD COLUMN body_sha256 TEXT NOT NULL DEFAULT '';
ALTER TABLE source_events ADD COLUMN body_expired INTEGER NOT NULL DEFAULT 0;
```

- `body`：截断后的正文（≤ 上限）；`body_bytes`：截断**前**的字节数；`body_truncated`：是否发生过截断；`body_sha256`：完整正文的哈希（用于"这条结果是否变过"的比对，不必存全文）。
- `content` 保持"摘要"语义不变，`run_steps.summary` 继续从 `content` 派生——**不改变现有读取路径**。

### 4.2 上限与截断

| 结果 | `body` 上限 | 截断策略 | TTL |
|---|---|---|---|
| 成功 | 8 KB | 首 50% + 尾 50% + `\n[... truncated N bytes ...]\n` | 7 天（正文）；摘要 90 天 |
| 失败 | 32 KB | 同上 | 30 天（正文）；摘要/atom 保持现状 |

首尾各半的理由：报错堆栈与测试结论通常在尾部，只留头部会把最有信息量的部分切掉（OpenHands 同策略）。

### 4.3 元数据契约（`source_events.metadata`）

| 键 | 类型 | 说明 |
|---|---|---|
| `tool` / `args` / `call_id` / `batch_id` | string | 已有 |
| `status` | `ok` / `error` / `denied` / `unknown` | 优先级：显式错误标记 → `error`；`exit_code` 非 0 → `error`；`exit_code=0` → `ok`；两者皆无 → **`unknown`**（不默认 `ok`） |
| `exit_code` | string(int) | 从宿主 `output.metadata` 提取，取不到则缺省 |
| `cwd` | string | 工具工作目录（有则记），用于"在哪跑的" |
| `duration_ms` / `output_bytes` | string(int) | 已有 |
| `body_truncated` | `0`/`1` | 与列同步，便于只看 metadata 的消费方 |
| `body_sha256` | string | 与列同步 |

`run_steps` 增加 `exit_code INTEGER NULL`、`cwd TEXT NOT NULL DEFAULT ''`（迁移 006 一并加），让 Runs 页不必回查事件就能显示退出码与目录。

## 5. 读写路径（单入口）

```
tool.execute.after
  → redact（插件）
  → content = 摘要（tool(args): title）
  → body = 首尾截断（成功 8 KB / 失败 32 KB）
  → status：宿主拒绝 → denied；metadata.error → error；exit_code≠0 → error；exit_code=0 → ok；否则 unknown
  → POST /v1/events（idempotency_key = session_id + ":" + call_id）
daemon handleEventCreate
  → admission 再脱敏 content 与 body（兜底）
  → 写 source_events（content + body 列）
  → recordCaptureActivity：建/找 run，追加 step（成功与失败都建）
  → 失败时旁路聚合 tool_error note atom（text = 错误正文前 600 字符）
```

- **兼容**：`/v1/tool-errors` 保留，内部转调事件路径，不再独立写一套。
- **幂等**：同一 `session:call_id` 重复上报返回已有事件（created=false），不重复建 step。
- **读取**：`GET /v1/events/{id}`（写入者或 operator 可读，其余 404）；`zmem event show <id> --body`；Runs 页点 step 展开正文。
- **检索边界**：body 永不建 FTS、永不注入 context；失败原因靠 failures lane，注入的是错误正文片段。

## 6. 保留、体积与清理

| 层 | TTL | 清理方式 |
|---|---|---|
| `body`（成功） | 7 天 | `PruneCapture`：`UPDATE source_events SET body='', body_expired=1 WHERE type='tool' AND recorded_at < now-7d AND body <> ''` |
| `body`（失败） | 30 天 | 同上，窗口 30 天；`body_expired=1` 与 `body_truncated` 分开 |
| 事件行 | 30/90 天 | 现有 TTL |
| `run_steps` | 90 天 | 不变 |
| atom（失败聚合） | 现有 purge | 不变 |

体积估算（按每会话 40 次工具、成功正文均值 2 KB、失败 8 KB）：

```
成功 38 × 2 KB = 76 KB/会话，7 天稳态 ≈ 1.1 MB（5 会话/天）
失败 2 × 8 KB = 16 KB/会话，30 天稳态 ≈ 2.4 MB
```

比"不存正文"多约 3.5 MB 稳态，主索引体积变化为 0。

## 7. 安全

- - `body` 与 `content` 走同一套脱敏（插件一次、daemon admission 一次），避免摘要干净、正文带密钥。这是**已知模式匹配的 best-effort**（Bearer/token/私钥/云 AK 等），不等于形式化保证；验收口径按此收窄。
- `GET /v1/events/{id}` 必须做 namespace 校验；跨 namespace 一律 404（与 runs 端点一致）。
- `.mem` 导出默认包含 `body`（容量小、审计需要），提供 `ZMEM_EXPORT_BODIES=off` 关闭。
- 二进制/图片不处理：`body` 只接受文本，超出上限按文本截断。

## 8. 与现有设计的关系（不改的东西）

| 不变 | 原因 |
|---|---|
| 结果不进 `memory_atoms`（成功） | 防止 `exit 0` 变成永久事实 |
| 结果不进 `memory_fts` | 防日志稀释 BM25 |
| 失败聚合 note atom + failures lane | 已有能力，继续用 |
| `run_steps.summary` 作为唯一过程检索字段 | 过程召回仍靠摘要 |
| retro 只在 `stop`/`compaction` 生成 | 与结果存储无关 |

## 9. 分阶段落地与验收

| 阶段 | 内容 | 验收（可测） |
|---|---|---|
| R1 schema | 迁移 006：`source_events` 4 列 + `run_steps.exit_code/cwd` | 旧库可迁移；`go test ./internal/store` 绿；旧行 `body=''` |
| R2 上报 | 插件组装 body（首尾截断、sha256、原始字节）、`exit_code`/`cwd` 提取、status 派生 | 单测覆盖：短输出不截断、长输出首尾保留、截断标记与字节数正确、exit_code=1 → status=error |
| R3 读取 | `GET /v1/events/{id}` + `zmem event show` | 未知 id 404；跨 namespace 404；`--body` 输出正文 |
| R4 UI | Runs 页 step 展开正文 + 截断提示 | 真实会话：点 step 能看到 `go build` 输出；截断时显示原始字节 |
| R5 清理 | `PruneCapture` 清空过期 body | 把时钟拨到 +8 天，成功 body 清空、失败保留；`body_truncated=1` |

每阶段保持：`body` 永不出现在 `memory_fts`、atom 列表与 `compile` 之外的地方。

## 10. 明确的取舍

1. **为什么放 `source_events.body` 而不是 metadata**：metadata 有 2 KB 设计上限且按 key-value 语义使用；正文是长文本，需要独立列与独立 TTL。
2. **为什么不再启用 `artifacts` 表**：文件机制要处理路径、权限、GC、导出一致性；而 8 KB 内联已覆盖 95% 的复看需求（OpenHands 也是内联 30k，不上文件）。
3. **为什么成功也只留 7 天正文**：复用高峰在"当天到一周内"；超过一周的需求由摘要 + vcs_ref + 失败 atom 覆盖，避免库随历史线性增长。
4. **为什么状态由 exit_code 派生**：`status` 是插件对"是否成功"的解释，`exit_code` 是事实。事实优先，解释可重建。

## 11. 决策（原开放问题已定）

| 问题 | 决定 | 理由 |
|---|---|---|
| 成功正文上限 | **8 KB**，可由 `ZMEM_BODY_SUCCESS_KB` 调整 | 实测均值约 2 KB；先用 `body_bytes` 观测一周再决定是否上调 |
| 失败正文上限 | **统一 32 KB**，不按工具区分 | 分档需要维护"工具→上限"映射且无数据依据；真正影响信息量的是首尾截断 |
| `.mem` 是否包含正文 | **默认不包含**（`ZMEM_EXPORT_BODIES=off`） | 归档用于记忆迁移；正文是 7/30 天的短周期数据，且可能残留敏感内容，不应跨机复制 |
| 正文是否自动注入 context | **永不注入** | 只供人/CLI/UI 按需查看；失败原因走 failures lane，避免 `exit 0` 变成事实噪声 |
| 状态未知时如何显示 | `unknown` + UI 中性灰 | 不把"没有退出码"包装成"成功" |


## 14. 最终变更清单（汇总 §12/§13/§11 与终审修订）

### 14.1 数据结构（迁移 006，一次完成）

| 编号 | 变更 | 说明 |
|---|---|---|
| S1 | `source_events` 增加 `body` / `body_bytes` / `body_truncated` / `body_sha256` / `body_expired` | 正文与摘要分列，各自独立 TTL 与语义 |
| S2 | `run_steps` 增加 `exit_code` / `cwd`，并重建表把 `status` 扩为 ok/error/denied/`unknown` | SQLite 不能改 CHECK；该表是叶子表，重建不涉及外键 |
| S3 | 历史数据不回填 `unknown` | 旧行按旧语义记录，强行改写会掩盖当时的判断 |
| S4 | 工具事件开始写 `idempotency_key = session_id + ':' + call_id` | 列已存在，无需新列 |

### 14.2 插件（plugin/src）

| 编号 | 变更 | 对应问题 |
|---|---|---|
| P1 | 失败也走 `POST /v1/events`（带 error 标记），不再单独打 `/v1/tool-errors` | §13 P1 双入口 |
| P2 | 同一 call 的重复上报带幂等键 | §13 P5 |
| P3 | 状态四态派生：denied → error(标记) → error(exit≠0) → ok(exit=0) → unknown | §12-1 / §13 P3 |
| P4 | 顺序固定为 redact → truncate → sha256(脱敏后全文) | §12-2 / §13 P2 |
| P5 | body 首尾各半截断：成功 8 KB、失败 32 KB，附字节数与截断标记；**摘要回退链：title → body 首个非空行（≤120 字）→ tool+status** | 摘要为空时退化的风险 |
| P6 | 从 `output.metadata` 提取 `exit_code` / `cwd`，缺失则留空、不猜 | §2 差距 |

### 14.3 daemon（internal/daemon 与 internal/store）

| 编号 | 变更 | 对应问题 |
|---|---|---|
| D1 | `handleEventCreate` 接受 `body`；admission 对 content 与 body 都脱敏 | §13 P2 |
| D2 | `handleToolError` 降级为兼容端点：内部转调事件路径 | §13 P1 |
| D3 | `recordCaptureActivity` 成功与失败都追加 step | §13 P1 |
| D4 | 失败 atom 的 `text` 取错误正文前 600 字符，摘要放 `qualifiers.summary` | §13 P4 |
| D5 | 新增 `GET /v1/events/{id}`：写入者或 operator 可读，其余 404；**`body` 为空时回退 `content`（旧格式）并在响应标 `legacy_body=1`** | §12-3 与历史数据兼容 |
| D6 | `PruneCapture` 清空过期 body 并置 `body_expired`；会话级 `ZMEM_BODY_SESSION_CAP`（默认 512 KB） | §12-2 / §12-4 |
| D7 | `capture_stats` 记录 body 字节最大值与均值 | §12-5 观测闸门 |

### 14.4 UI 与文档

| 编号 | 变更 |
|---|---|
| U1 | Runs 页点 step 展开正文；unknown 中性灰；`body_expired`、`legacy_body`、导入缺失分别提示 |
| DOC1 | §5 已合并为单入口（已完成） |
| DOC2 | §11 四项决策已定（已完成） |
| DOC3 | 脱敏口径收窄为 best-effort（已完成） |

### 14.5 明确不做

| 不做 | 原因 |
|---|---|
| 结果正文进 FTS | 会稀释事实召回（exit 0 反复出现） |
| 结果正文自动注入 context | 模型会开始复述命令输出 |
| 成功结果 atomize | 会把日志变事实，五家成熟项目均不这么做 |
| 文件级 artifact | 8 KB 内联覆盖多数需求，文件带来路径/权限/GC/导出一致性成本 |

### 14.6 验收口径（七条，可测）

1. 一次失败的工具调用在 Runs 页有 step，且 `status=error`；
2. 同一 `session:call_id` 重复上报两次，`source_events` 一条、`run_steps` 一条；
3. 长输出截断后首尾都保留，`body_truncated=1` 且 `body_bytes` 为原始字节；
4. 含**已知密钥模式**（Bearer、token、私钥头、云 AK）的输出，content 与 body 均不出现这些模式（best-effort，非形式化保证）；
5. `exit_code` 缺失且无错误标记时 `status=unknown`，UI 不显示成功；
6. 时钟拨到 +8 天，成功 body 清空且 `body_expired=1`，失败 body 保留；
7. 对 body 中任意词执行 `search` 无命中（证明未索引）。

### 14.7 已知取舍与触发条件

| 取舍 | 现状 | 触发条件与动作 |
|---|---|---|
| 摘要与正文双字段（两处真相） | 摘要由 title/body 首行派生，方向单一，body 只写不改 | 若出现摘要与正文不一致的工单：在写入时同步生成，禁止读时反推 |
| 正文与 atoms/FTS 同库 | 8 KB 走 SQLite 溢出页，主 B 树不变宽 | 一周内 body 均值 > 4 KB 或撞上限 > 30%：切换为「≤2 KB 内联、更大落 artifacts」 |
| 重复输出未去重 | 同一 `go build` 输出可能重复存 7 天 | 24 小时内 `body_sha256` 重复率 > 30%：实现 `body_ref` 或 `GET /v1/events/{id}?by_sha=1`，写入侧跳过重复正文 |

### 14.8 实施顺序

```
A（无 body）：合并入口 + 幂等 + 四态 + 迁移 006 的 run_steps 重建
B：body 五列 + redact→truncate→sha256 + 摘要回退链
C：失败 atom 取正文前 600 + 读取侧 legacy 回退
D：UI 展开 + 三态提示 + prune 清 body + 统计闸门
```
