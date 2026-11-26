# zmem V3 架构优化设计（v3.3 · 最终版）

**日期**：2026-11-25（v3.3 最终版，经五轮理论自检收敛；第 4 轮补 2 处实质缺口 + 4 处注记，第 5 轮复检无新发现，见 §9）
**输入**：V2.1 后 10 项缺陷盘点 · 四条项目原则 · 理论基础（RRF/Cormack 2009、CLR/Taily 分片统计、ACT-R base-level、LTR 特征分层 Liu、Nygard《Release It!》、IR 垂直检索面、Ports & Adapters）
**定位**：针对缺陷修正架构形状，非功能补齐。V2.1 待续队列与本文正交；其中 **C6 并入 V3 F2、N10 并入 V3 §5、R4 由 V3 §1 上位覆盖**（原队列相应关闭）。

---

## 0. 缺陷 → 设计映射总表

| # | 缺陷 | 严重度 | V3 设计 | 依据 |
|---|---|---|---|---|
| A1 | BM25 IDF 全库统计：跨租户排序污染 + 排名侧信道 | 高 | §1 授权分片召回 | RRF rank-only（Cormack 2009）；CLR/Taily |
| A2 | importance/confidence 不参与排序 | 中高 | §2 四层信号分离 | LTR 分层；ACT-R |
| A3 | 提取单 goroutine 串行、无熔断 | 中 | §3 Worker Pool + 熔断 | Nygard |
| A4 | failure notes 不可搜索 | 中 | §4 垂直检索面 | IR faceted search |
| A5 | 宿主 hook 强耦合 | 中 | §5 host-adapter | Ports & Adapters |
| F1 | Core Blocks 写入权是约定 | 中 | §6 clamp 机制 | 纵深防御 |
| F2 | 提取死信无重放 | 中 | §6 死信 + ResetJob | dead-letter |
| F3 | 超长 prompt 硬拒收 | 低 | §6 截断对称 | — |
| F4 | merge 时钟敏感 | 低 | §6 导出序号 | lamport 式 |
| F5 | 事件永久保留的容量张力 | 低 | §6 保护式 scrub | 与 purge 同哲学 |

**原则映射（README 元规则）**：A1/A2 → P3 检索；A3（提取）→ P1 精准；A4 → P2 完善；A5 → P4 移植；F1 → P1（core 区机制保护）；F2 → P2（无静默丢失）；F3 → P2（捕获完整性）；F4 → P4（裁决公平）；F5 → P2 优先（证据链 vs 容量的显式裁决）。

---

## 1. A1：授权分片召回（shard-by-authorized-tenant）

**问题根因**：FTS5 的 BM25 idf 全表统计，跨 namespace 互相污染；且内容过滤在检索之后，候选池被无关 tenant 挤占。

**v3.2 修订（关键）**：v3.1 说「授权 namespace 列表（含 shares）」——但 shares 是 **atom 级**授权（grants 表），不是 namespace 级。若整片放行，他人 namespace 的 atom 全部泄漏；若整片不查，共享 atom 又永远失踪。终版分两层，不可合并：

```
search(query, agent):
  nsList = 查询范围 = 自己的 namespace ∪ 存在 grants-给自己-atom 的 namespace（缓存 60s）
  if nsList 为空: return 空（安全默认）
  for ns in nsList:
    ftsHits_ns   = FTS MATCH(query, filter{ns})     ← 局部 BM25，idf 正确
    entityHits_ns = Entity MATCH(query, filter{ns})
  每 lane 片内排名 → 跨片 RRF 融合（k=60）
  片内过滤：自己的 ns 片全放行；他人 ns 片（因 grants 才进范围）
          只放行 granted 给自己的 atom（SQL 层 EXISTS(grants) 条件）
```

- RRF 只吃 rank 不吃 score，天然免疫跨片分数不可比——一条性质关掉分数归一化问题。
- 侧信道彻底关闭：未授权片的语料既不参与查询也不参与任何统计；候选池按授权天然隔离（**R4 由此关闭，无需单独实现**）。
- 成本：授权 namespace 数 × 2 次小查询；个人库为个位数。查询归一化（tokenize）每查询一次、各片复用。
- **改造面**：`retrieval/fts.go`、`retrieval/entity.go`（分片循环 + filter 强制）、`store`（ListQueryNamespaces(agent)：自己 ns + 有 grants 的 ns，缓存 60s；他人片内 EXISTS(grants) 过滤下推 SQL）、`FusionDetails` 加 `Shard` 字段；daemon 搜索/注入路径传入授权集而非事后过滤。

## 2. A2：四层信号分离

| 层 | 信号 | 职责 | 依据 |
|---|---|---|---|
| 召回 | FTS 片 / entity 片 /（可选语义） | 只决定谁进候选集 | §1 |
| 增益 | importance，α 默认 0.2 | `score × (1+α·importance)` | LTR 特征拼接的保守版 |
| 时间 | decay | 乘子；core 豁免 | ACT-R base-level |
| 质量门 | confidence | **不进排序**：<0.6 降入 untrusted fence；<0.4 拒入库 | 原则一（不可信必须在渲染层可见） |

- **存量迁移（v3.1 新增）**：升级时低置信存量原子会突然戴 fence——这是正确行为，但要有数：`doctor` 报告 `<0.6` 原子数量；release note 注明注入格式变化。
- **core 与 TTL 的一致性（v3.2 新增）**：core 的语义是「置顶且不参与衰减」；但 preference/task 类被整理层提升为 core 时 `expires_at` 仍在，180 天后会从检索中消失——置顶了个寂寞。修正：consolidation 提升 importance ≥0.9 时**同时清 `ExpiresAt`**（core = 永久 + 置顶，语义统一）。
- **golden set 验收（v3.1 收紧）**：接受标准 = Top5 命中率不下降 **且** importance 倒置案例（高/低 importance 同题查询 3 组）必须有改善。两次变更（§1、§2）**分开复核**，归因清晰；倒置案例作为独立载体 `testdata/inversion_cases.json` + 对比脚本，不进 golden 主文件。
- **改造面**：`fusion.go`（增益）、`decay.go`（core 豁免）、`context.go`（confidence 门）、golden 对比表。
- **评分管线顺序（v3.3 写死）**：`FusedHit.score`（跨片 RRF）→ `×(1+α·importance)`（增益）→ `×decay`（时间）→ confidence 门（<0.6 转 fence，<0.4 拒）→ 渲染（provenance + fence）。顺序不可交换：增益在融合后（片内 rank 不被 importance 操纵）、decay 最后乘（新记忆的保护期不被增益放大）。

## 3. A3：提取 Worker Pool + 熔断器

- **Pool**：N=3（`MEMORY_EXTRACT_WORKERS`）个 claim goroutine。租约机制已保证互斥，多 worker 安全。
- **kind 路由（v3.1 新增）**：worker 只认领 `extract` kind——`store.ClaimJob` 增加 `KindFilter` 参数（空=全部，向后兼容）；未来整理层 worker 领 `consolidate`，互不抢粮。
- **熔断器**（`llm/breaker.go`，语义端点未来复用）：
  - closed：连续 5 次失败 → open；
  - open：60s 内 claim worker **跳过 extract job**（不 claim、不烧 attempts）；到期自动转 half-open，由 timer 触发一次探测（v3.2 具体化：一次最小 chat 调用 `max_tokens=1`，不用 /models——部分兼容端点不实现 /models），不占真实 job；
  - half-open：探测成功 → closed；失败 → open 重新计时。
  - 状态与计数进 `/v1/doctor`。
- **背压**：热缓冲 64 满即丢保留；dropped/rejected/breaker-open 三计数器全部 doctor 可见。

## 4. A4：failure 垂直检索面

独立影子索引 `failure_fts`（迁移 010）：

- **写入**：`UpsertFailureNote` 同事务维护；note 文本不变时更新 occurrence 无需动索引。
- **生命周期挂钩（v3.1 新增——v3.0 漏了，会腐化）**：note 被 expire/delete/supersede 时，所有状态变更路径（`updateAtomStatusTx`）同步摘除 `failure_fts` 行；`RebuildFTS` 一并重建影子表，防漂移。
- **查询**：`/v1/search?scope=failures`、`zmem search --failures`——显式意图才触达，默认搜索永不混入；context 注入的 failures lane 保持不变。**v3.2 补权限**：failure note 也是记忆，`SearchFailureNotes` 必须带 namespace 过滤（与主检索同一授权范围），失败内容不得跨租户可见。**v3.3 补渲染契约（安全面）**：scope=failures 的 hit 必须带 `"trust":"tool"` 字段；`zmem_search` 插件工具读到该字段时把文本渲染进 untrusted fence（引用块）——否则失败输出会以裸文本进 agent 上下文，绕过主检索的注入防护。

## 5. A5：host-adapter 抽象

```ts
// plugin/src/host-adapter.ts
interface HostAdapter {
  capabilities(): { assistantStream: boolean; compaction: boolean; permission: boolean }
  registerCapture(handlers: CaptureHandlers): void
  registerContext(fn: ContextHook): void
}
// V1Adapter / V2Adapter 收薄现有 hooks.ts / v2-hooks.ts
```

- **入口结构（v3.2 明确）**：宿主决定加载哪个入口（V1 `.` / V2 `./server`）的机制不变；两个入口文件各自只做一件事——构造对应 adapter 并委托 `host-adapter` 注册，不再有第二份 hook 逻辑。

- **assistant 槽位预留**：capabilities().assistantStream=false 时核心代码零分支跳过；宿主一旦暴露（OpenCode 后续版本或换宿主），**零核心改动点亮 C2**。
- **能力探测落盘（v3.1 新增）**：复用现有 `plugin-probe.json` 机制，启动时探测一次、每 session 刷新一次——C2 是否点亮的诊断不靠猜。
- **验收修正（v3.1）**：「41 测试零修改」过严——结构迁移允许测试文件调整 import 路径；接受标准 = **测试数量不减少、全部通过、零行为变更**（hooks-smoke 脚本过）。

## 6. 功能级缺陷修复（F1–F5）

- **F1 写入 clamp（机制化）**：`CommitAtom` 增加来源参数（Extraction/Consolidation/Manual）；非 Consolidation 来源 importance **clamp ≤0.89**。0.9 成为提取不可穿越的墙；整理层（Phase C）走 Consolidation 豁免。
- **F2 死信 + reextract 双模式**：`zmem reextract --source <event-id>`（单事件 diff/apply）与 `zmem reextract --failed`（死信批量）。**v3.1 修正**：重放会撞幂等键（`extract:event_id` 仍被 failed 行占用）且 attempts 已计满——新增 `store.ResetJob(ctx, id)`：把 failed 行重置为 pending/attempts=0/last_error 清空，幂等键不变、防重不变。
- **F3 截断对称**：admission 超 maxRunes → 截断入库，metadata `content_truncated=1`、报告记 `truncated_runes`；提取输入用截断文本，span 偏移自洽。
- **F4 merge 序号**：导出 manifest 加 `exported_at` + `source_max_recorded_at`；裁决链固化：valid_from 新者胜 → version 高者胜 → source_max_recorded_at 大者胜 → 双保留+contradicts。
- **F5 保护式 scrub**：>180d 的 message 事件内容 scrub（行与 content_hash 保留，守 anti-pattern）。**v3.1 关键保护**：被活跃 atom 引用的 source_event **内容不 scrub**（证据链优先于容量）——逐事件检查 `EXISTS(SELECT 1 FROM memory_atoms WHERE source_event_id=? AND status='active')`；VACUUM 每月进 sweeper。

---

## 7. 分期

| Phase | 内容 | 关闭缺陷 | 验收 gate |
|---|---|---|---|
| **A1 分片召回** | §1（v3.2 两层授权版）→ golden 复核 | A1 | golden Top5 不降；shares 原子命中/他片隔离各 1 个测试；**提取候选对比（v3.3 补）**：抽样 20 个已提取事件，分片前后候选 top-5 重合率报告——`extractionCandidates` 也走检索，分片改变其召回，提取行为可能漂移，此门堵住该盲区 |
| **A2 四层信号** | §2 → golden 复核 + 倒置案例 | A2 | Top5 不降 + 倒置案例改善；confidence 门单测；core 清 TTL 单测 |
| **A3 功能项（已完成）** | F1 clamp / F2 ResetJob+reextract / F3 截断 | F1 F2 F3 | 已随本轮交付验收 |
| **B 管线弹性** | §3 pool+熔断+kind 路由；§4 failure facet | A3 A4 | 并发提取不互拖（假 LLM 延迟测试）；failure_fts 生命周期一致性 + namespace 权限测试 |
| **C 解耦与治理** | §5 adapter；F4 序号；F5 scrub | A5 F4 F5 | bun test 数量不减全过 + smoke；merge 双时钟场景测试 |

**明确不做**：LTR 模型训练（数据量不足）；per-tenant 物理分库（§1 已够）；语义 lane 默认开（维持 V2.1 §3.3 裁决）；cross-encoder 重排（引入后 §1 的 rank-only 归一化前提被破坏，届时需先设计分数归一化——记入 §8 风险）。

## 8. 风险登记

1. §1 分片数随授权 namespace 线性增长——极端多租户（>50）时需片内 LIMIT 与并发查询；个人定位下暂不预设。
2. §2 α=0.2 为起点；上线后以 golden 倒置案例校准，不追求离线最优。
3. §3 熔断阈值面向个人端点；平台级端点外置配置。
4. §4 failure_fts 与 memory_fts 双索引的写入放大 ≈2×，属可接受范围（失败 note 量小）。
5. F5 scrub 的 180d 阈值与 .mem 导出冷归档策略联动：scrub 后的事件导出价值下降，需在 OPERATOR.md 写明「先导出再 scrub」的推荐顺序。
6. （v3.3）scrub 后非活跃引用事件的 evidence_span 指向已清内容，**span 无法回放**——记忆层完整、原始层尽力，属可接受弱化，OPERATOR.md 一并说明。
7. （v3.3）F4 的 `source_max_recorded_at` 可被伪造归档操纵——威胁面已有边界（merge 是 operator 专属、归档来源自负），不新增控制，仅注记。

## 9. 自检记录（五轮收敛）

**第 5 轮（对 v3.3 全部修订复检，无新发现，宣告收敛）**
- 第 4 轮新增项互相之间及其与既有章节之间无冲突：提取候选对比门（A1）不依赖四层信号（A2）；failure fence 渲染契约落在插件工具层，与 §5 adapter 的「零行为变更」验收不矛盾（契约是新增字段，旧插件忽略之）。
- 三轮遗留确认：R1 的 6 项、R2 的 3 项、R3 的 8 项在 v3.3 文本中全部在位。
- **收敛判据达成**：连续两轮（第 4、5 轮）新增发现数 ≤ 注记级，且无方向性漏洞 → 本版为最终版。后续仅在实施中遇到新证据时按 §7 gate 局部修订，不再整体升版。

**第 4 轮（三个新角度：验收盲区/安全渲染面/管线顺序，2 处实质 + 4 处注记）**
1. 【实质】A1 验收盲区：`extractionCandidates` 走检索——分片改变候选召回 → 三决策输入漂移，而 golden gate 只测检索 → A1 验收补「提取候选对比」（20 事件 top-5 重合率报告）。
2. 【实质】§4 渲染契约缺口：scope=failures 的 JSON 结果经 zmem_search 工具裸进 agent 上下文，绕开主检索的 untrusted fence → hit 带 `trust:"tool"` 字段、插件工具负责 fence 渲染。
3. 【注记】§2 评分管线顺序写死：RRF → 增益 → decay → confidence 门 → 渲染；顺序理由（增益在融合后防 rank 操纵、decay 最后防保护期被放大）入文档。
4. 【注记】§8 风险 +2：scrub 后 span 不可回放（可接受弱化）、F4 序号可被伪造归档操纵（operator 边界已覆盖）。
5. 【注记】§0 补原则映射表（README 元规则合规）。
6. 【确认无问题】多 worker 乱序提交：排序基于 RecordedAt（事件发生时间）而非提交时间，并发不引入排序抖动。

**第 3 轮（专攻交互面，1 处方向性漏洞 + 7 处加固）**
1. 【漏洞】§1 × shares 粒度冲突：shares 是 atom 级授权，v3.1「按授权 namespace 分片」会让共享 atom 所在片整片放行（泄漏）或不查（失踪）→ v3.2 分两层：查询范围按 namespace、片内过滤按 atom 级 grants，下推 SQL。
2. 【加固】§2 core × TTL：preference 类提升 core 后仍会因 TTL 从检索消失 → consolidation 提升时清 ExpiresAt，「置顶+永久」语义统一。
3. 【加固】§3 探测具体化：部分兼容端点无 /models → 探测用最小 chat 调用（max_tokens=1）。
4. 【加固】§4 failure 面权限：补 namespace 过滤，失败记忆不得跨租户可见。
5. 【加固】§5 入口结构：明确两入口只构造 adapter 并委托，杜绝第二份 hook 逻辑。
6. 【加固】§7 Phase A 拆分：A1（§1）/A2（§2）分开复核，归因清晰；F 项标记已完成。
7. 【加固】倒置案例载体：独立 testdata/inversion_cases.json + 对比脚本，不进 golden 主文件。
8. 【确认无冲突】breaker × spool：重放入队成功、claim 期遇 open 则延后，无竞争。

**第 1 轮（发现 6 处，全修）**
1. §1 半条侧信道：v3.0 只分片 FTS lane，entity lane 仍全库 → 终版统一「授权 namespace 集合」进所有 lane 的查询而非事后过滤。
2. §3 kind 互抢：pool worker 会领走未来 consolidate job → ClaimJob 加 KindFilter。
3. §3 半开探测语义不清：open 期不烧 attempts，探测用独立 health 调用 → 状态机写死。
4. §4 影子索引腐化：note 状态变更路径未挂钩摘除 → 补维护规则 + 重建工具。
5. F2 重放撞幂等键且 attempts 计满 → 新增 ResetJob。
6. F5 断证据链：scrub 未考虑活跃 atom 的引用 → 被引用事件内容例外保留（原则二优先于容量）。

**第 2 轮（对修订版复检，3 处加固，无新漏洞）**
1. §5 验收过严（41 测试零修改不可达）→ 改为数量不减 + 全过 + 零行为变更。
2. §2 存量 confidence 突变的可观测性 → doctor 计数 + release note。
3. F5 与导出策略联动 → OPERATOR.md 写明顺序。

**结论**：本版无遗留的理论冲突或机制漏洞；与 V2.1 待续队列的交接（C6/N10 并入、R4 关闭）已注明。后续若引入新理论参照，按 §7 验收 gate 逐 Phase 复核。
