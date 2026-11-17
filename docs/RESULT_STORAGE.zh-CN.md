# 执行结果存储设计（Result Storage）

> 状态：提案 · 范围：`plugin/src`（上报）· `internal/store`（schema）· `internal/daemon`（读写）· Inspector（展示）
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

## 5. 读写路径

### 5.1 写入

```
plugin tool.execute.after
  → 组装 body（首尾截断、算 sha256、记录原始字节）
  → POST /v1/events { type:"tool", content: 摘要, body, metadata }
daemon handleEventCreate
  → admission 脱敏 content **和 body**（两遍）
  → 写 source_events（含 body 列）
  → recordCaptureActivity：step 摘要 + status/exit_code/cwd
  → 失败时：仍然走 /v1/tool-errors 的聚合路径（atom 文本取摘要，不取 body）
```

关键点：`body` 必须经过与 `content` 相同的脱敏管线；`metadata` 已有逐值脱敏，`body` 也走一遍。

### 5.2 读取

- **新增端点** `GET /v1/events/{id}`：返回事件（含 `body`、`body_truncated`、`body_bytes`），按 namespace 裁剪；未知 id → 404。
- **Runs 页**：点击某个 step → 用 `event_id` 拉详情 → 在右侧 `<pre>` 展开正文；`body_truncated=1` 时顶部显示"已截断，原始 N 字节"。
- **CLI**：`zmem event show <id> [--body]`（默认不打印正文，`--body` 才输出，避免污染 JSON 管道）。
- 检索：`body` **不建 FTS**；`search` 永远搜不到结果正文。这与现状一致，只是多了查看入口。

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

- `body` 与 `content` 同一套脱敏规则（插件侧一次、daemon admission 一次），避免"摘要干净、正文带密钥"的漏洞。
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

## 11. 开放问题（实施前需确认）

1. 成功正文默认 **8 KB** 是否够用？备选 16 KB（体积翻倍，稳态 +1 MB）。
2. 失败正文是否统一 32 KB，还是按工具类型（bash 32 KB、read 8 KB）区分？
3. `.mem` 导出是否默认带 `body`（当前设计：带，可关）？

## 12. 对照成熟项目的自检（6 处修正）

| # | 问题 | 为什么会错 | 修正 |
|---|---|---|---|
| 1 | `status` 仍会默认 `ok` | 宿主 `output.metadata` 没有保证的 `exitCode`，设计却宣称由它派生；缺字段回退 `ok` 等于把猜测包装成事实 | `run_steps.status` 增加 `unknown`；优先级：错误标记 → exit_code 非 0 → exit_code=0 → unknown；UI 对 unknown 显示中性灰 |
| 2 | TTL 清理复用 `body_truncated` | 清空正文是过期，不是被截断；同一标志会让消费方无法区分 | 新增 `body_expired`；与 `artifact_expired` 统一语义 |
| 3 | `GET /v1/events/{id}` 只做 namespace 校验 | `source_events` 没有 visibility，同 namespace 的 subagent 可读 operator 的 shell 输出 | 按 `agent_id` 裁剪：写入者本人或 operator 可读，其余 404 |
| 4 | 体积模型偏乐观 | 按均值 2 KB 估算，但 `read` 单条就可能 8 KB | 补最坏界（8 KB × 40 = 320 KB/会话，7 天稳态最坏约 11 MB）；增加 `ZMEM_BODY_SESSION_CAP`（默认 512 KB） |
| 5 | 未声明 WAL 写放大 | 正文与 FTS、atoms 同库，每会话 40 条 8 KB 会推高 WAL 轮转与 VACUUM 成本 | 先内联；`capture_stats` 记录 body 最大/均值，连续一周均值 > 4 KB 或撞上限比例 > 30% 时切换为「≤2 KB 内联、更大落 artifacts」 |
| 6 | 导出不含正文后 UI 展开为空 | `.mem` 默认不带 body，导入后 step 仍指向事件，展开是空串 | 导入时标记缺失，Runs 展开显示「正文未包含在归档中」 |

### 12.1 与成熟项目再对照

- **OpenHands**：observation 的 content 就是结果本身，没有摘要层；我们用 content=摘要 + body=正文。好处是过程摘要稳定，代价是两处真相，因此要求 body 只写不改、content 由插件生成而非从 body 推导。
- **Letta**：不截断，靠上下文窗口；我们截断，但补首尾各半与显式字节数，损失可解释。
- **Graphiti**：原文与派生分离且可关；对应 `ZMEM_BODY_ON=on|off`，关闭时退回今天的摘要模式。
- **mem0 / LangMem**：结果不进事实层与我们一致；它们把成功经验抽成 episodic 记忆，我们由 retro 承担（只取 step 摘要，需引用 event_id 以便回溯）。

### 12.2 修正后的落地顺序

1. 迁移 006：body 五列 + `run_steps.exit_code/cwd` + status 增加 unknown
2. 插件：首尾截断、sha256、exit_code/cwd、四态派生、`ZMEM_BODY_ON`
3. daemon：写入路径 + `GET /v1/events/{id}`（按 agent 裁剪）
4. prune：清空 body 置 `body_expired`；会话级 `ZMEM_BODY_SESSION_CAP`
5. UI：Runs 展开 + unknown/过期/缺失三态提示

## 13. 处理链路自检（从 hook 到展示）

上一节校验的是存储结构；这一节只看“一个工具结果从产生到被看到”的流程，对照 OpenHands 的单一 observation 流与 Letta 的 message 流。

| # | 链路问题 | 后果 | 修正 |
|---|---|---|---|
| P1 | **成功与失败是两条入口**：成功走 `POST /v1/events`（会建 run/step），失败走 `POST /v1/tool-errors`（直接写事件 + atom，**不建 step**） | 失败的工具调用在 Runs 页缺失；同一类数据两套写入语义 | 合并为单入口：失败也先走 `/v1/events`（`type=tool`，带 error 标记），由同一 `recordCaptureActivity` 建 step，再旁路聚合成 atom。`/v1/tool-errors` 保留为兼容端点，内部转调事件路径 |
| P2 | **截断发生在脱敏之前**：插件先截断、daemon 后脱敏 | 被切断的密钥可能跨过截断边界，正则匹配不到；sha256 的含义也不明确 | 顺序固定为 **redact → truncate → sha256(脱敏后全文)**；daemon 再次脱敏作为兜底 |
| P3 | **status 只看 exit_code 与错误标记**，漏掉宿主拒绝与 `metadata.error` | 权限拒绝被记成 ok；某些工具用 error 字符串而非退出码 | 派生顺序扩为：宿主拒绝（permission denied）→ denied；`metadata.error` 非空 → error；exit_code≠0 → error；exit_code=0 → ok；否则 unknown |
| P4 | **失败 atom 的文本只有摘要**，failures lane 注入时拿不到错误细节 | “上次这个错误怎么修的”只能看到 `exit 1`，看不到原因；与 OpenHands 把 observation 正文喂回模型相反 | 失败 atom 的 `text` 取 **错误正文前 600 字符**（仍聚合、仍不索引），摘要放 `qualifiers.summary` |
| P5 | **工具事件没有幂等键** | 队列重试或补发会重复入库，body 重复占用空间 | 工具事件的 `idempotency_key` 用 `session_id + call_id`；同一 call 的重复上报返回已有事件（created=false） |
| P6 | **“复用”没有落点**：body 除 UI/CLI 之外没人读 | 设计声称“回答上次输出是什么”，但 agent 自动链路永远看不到，等于给人看的归档 | 明确边界：结果正文仅供**按需查看**（人/CLI/UI），不做自动注入；若未来要自动复用，走 failures lane（失败）与显式 `event get`，不引入结果索引 |

### 13.1 合并后的处理链路

```
tool.execute.after
  → redact（插件）
  → 组装 content=摘要 / body=首尾截断(redact 后)
  → 派生 status（denied / error / ok / unknown）
  → POST /v1/events（idempotency_key = session:call_id）
daemon handleEventCreate
  → admission 再脱敏 content 与 body
  → 写 source_events（含 body 列）
  → recordCaptureActivity：建/找 run，追加 step（status/exit_code/cwd）
  → 若为失败：聚合成 tool_error note atom（text=错误正文前 600 字符）
```

这条链路保证三件事：失败与成功都产生 step；脱敏永远先于截断；重复上报不会重复占用。