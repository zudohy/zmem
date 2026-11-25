# zmem v2 目标架构设计（v2.1 · 终版）

**日期**：2026-11-24（v2.1 终版，经两轮理论自检收敛）
**输入**：`docs/issues-table.html` 48 条问题 · README 四条项目原则 · 理论基础（见 §8 自检记录：Zep arXiv:2501.13956 双时序模型、GraphRAG 社区摘要、mem0 arXiv:2504.19413 及源码级拆解、Letta/MemGPT 记忆自治与 sleep-time、LangMem 三类记忆与三操作决策、ACT-R base-level activation、RRF/MMR）
**定位**：本文是 v2 架构的**设计定稿**。改动先写在这里，开工以本文为准；每项变更在 §0 表内标注服务/牺牲的原则（README 元规则）。
**图**：[`diagrams/zmem-architecture-v2-20261124.excalidraw`](diagrams/zmem-architecture-v2-20261124.excalidraw)（与本版同步）；v1 标注图 [`zmem-architecture-v1-marked-20261124.excalidraw`](diagrams/zmem-architecture-v1-marked-20261124.excalidraw)。

---

## 0. 总览：v1 → v2 组件变化

| 组件 | 变化 | 解决 issue | 参照 | 原则映射 |
|---|---|---|---|---|
| 插件采集 | ＋assistant 捕获（trust=model）、role/turn 字段；fetch 抗重启；成本触发 | C2 N4 C4 N1 | Zep episode（双方+actor） | P2/P1 |
| 采集缓冲 | 新增 Capture Spooler（落盘缓冲、保序重放、成功清理、丢失计数） | N5 | mem0 异步入队 | P2 |
| 提取管线 | 质量门（只挡提取不挡入库）；三决策＋事实时间锚定；落 jobs 重试；失败 atom 首尾截断；提取评估 golden set | C3 C5 R3 C1 C7 N3 | LangMem 决策；Zep 时间提取 | P1 |
| 脱敏 | 代码围栏感知，误报统计进 doctor | N2 | 自研 | P1 |
| 检索 | 标识符分词；三路**并集** RRF＋可配 lane 权重＋可选重排；RecordAccess（带续期 cap）；provenance 注入；过滤器；租户候选池；**语义 lane 降为可选外部端点（默认关）** | N7 R1 R5 R2 R7 R6 N8 R4 | mem0 三路信号（并吸取其候选池教训）；Zep reranker | P3 |
| 整理层（新子系统） | Sleep-time Worker（阈值触发）；Core Blocks（双写隔离）；Profile；Procedural Seed（两步走） | 新能力 | Zep community；Letta sleep-time；LangMem | P1/P2 |
| 生命周期 | 默认 TTL＋定时 prune＋命中续期（cap）；僵尸 run 收割；reextract 落地 | L1 O5 C6 | ACT-R base-level（续期上限防永生） | P2 |
| 存储 | session/occurred_at 回填；event_fts 只读投影；embeddings 表保留待接；备份轮转；容量治理 | N4 C6 N13 L2 | — | P2/P4 |
| 移植 | import --merge（dry-run/冲突报告/审计/回滚）；版本握手；宿主抽象层；split-brain 裁决；CI | N9 N11 N10 N12 O8 | — | P4 |
| daemon 韧性 | LLM 配置降级启动；锁自清理；错误落日志；trace 轮转 | O1 O2 O3 O4 | — | 可用性底座 |

**v2 不变的东西**（同样是设计决策）：单 Go 二进制；SQLite 单写者；事件溯源与审计；token 身份/operator 边界；正文永不进 FTS/注入；deps.allow 与 `CGO_ENABLED=0`；无遥测。

---

## 1. 原则一：采集提取更精准（P1）

### 1.1 质量门（提取 worker 入口）— C3
**红线：质量门只丢弃"提取候选"，原始事件永远入库；被丢弃计数落 doctor 可见。** 三道：
1. 编码可解码率（GBK/UTF-8 探测，乱码比 >20% 丢弃提取）；
2. 错误模式黑名单（`ParserError`/`CommandNotFoundException`/PS 错误模板）；
3. 近重复折叠（同 session 内相似度 >0.9 的候选只提一条）。

### 1.2 提取三决策＋事实时间锚定 — C5 + R3（闭环）
提取 prompt 输出 `insert / update / delete`（LangMem 决策形态）：
- `update`：合并进现有 atom（version+1，旧版 supersede）；
- `delete`：矛盾判定时写 `valid_to`——**valid 边界一律取事实时间轴**（新事实的 valid_from，而非系统当前时间）；`recorded_at` 即系统时间轴（T′），两轴并存但不建独立 T′ 列（Zep 语义的低成本表达）；
- 低置信降级 `insert + contradicts`，保留人工对账口。
**事实时间锚定**：提取请求必须带会话当前日期，LLM 须解析相对时间（"上周""下次发布前"）；schema 的 `valid_from/to` 字段已有，本项是"要求填"而非"加字段"。历史事件导入时以原 recorded_at 近似。

### 1.3 失败 atom 改首尾截断 — C7
复用 `pipeline.truncateHeadTail`（前 ~280＋后 ~280＋标记），保尾部根因；error 字段 512 同理。

### 1.4 脱敏代码围栏感知 — N2
围栏内仅密钥强模式（PEM/sk-/AKIA/ghp_），跳过占位赋值；误报率进 doctor。

### 1.5 提取评估 golden set — N3
`testdata/extraction_golden.json`（输入→期望操作＋atom），`DisallowUnknownFields`、两次运行一致；标注案例 ≥30，集合演进需 PR 说明理由。

### 1.6 提取成本控制 — N1
可配触发策略：`min_chars`（默认 30）、`cooldown`（同 session 相邻间隔）、`on_prompt | on_turn_end | manual`（默认 on_prompt）。

---

## 2. 原则二：记忆更完善（P2）

### 2.1 对话双方捕获＋结构化字段 — C2 + N4
- V2 补 assistant 钩子：`role=assistant, trust=model`，**默认不进提取、不进 reextract 输入**（自我回声防护）；
- 所有事件回填 `session_id` 与 `occurred_at`（hook 时间）；message 加 `turn_seq`，对话可重建。

### 2.2 Capture Spooler — N5
daemon 不可用时事件落盘（独立 spool 表），恢复后**按原顺序重放**；重放成功即清理（保留 7d 计数）；丢失计数进 doctor。内存队列降级为热缓冲，容量不变。

### 2.3 失效与遗忘闭环
- 矛盾失效见 §1.2（事实时间轴）；
- 默认 TTL：preference 180d / task 30d / decision 永久；daemon **定时 prune**；
- **命中续期**（ACT-R base-level）：RecordAccess 高频命中的 atom 自动续期，**续期上限 = 原始 TTL×3，decision 类不参与**——防止错误记忆被反复命中而永生。

### 2.4 原始层可取 — C6 + 可检索
- reextract 落地（diff/apply 两模式）；输入**排除 trust=model 与 body**；
- `event_fts` 只读投影（不进注入路径），原始事件全文可搜。

---

## 3. 原则三：检索更方便更快（P3）

### 3.1 分词：标识符感知 — N7
`store/tokenize` 在 gse 中文分词基础上加 camelCase/snake_case/kebab 拆分＋小写折叠；FTS 需重建（工具已有）。

### 3.2 召回：三路**并集** RRF — R1 + R5（自检修正）
- **候选取三路并集**（FTS / entity / semantic），绝不以单路预筛丢弃他路候选——mem0 源码级教训：其关键词命中但语义未中的记忆永不成候选。zmem 的 RRF 天然免疫，前提是候选生成不预筛丢路；
- lane 权重可配（默认 FTS 1.0 / entity 0.8 / semantic 1.0）；
- 可选本地重排（默认关；纯 Go 无成熟 cross-encoder，接入需过 deps.allow 评审）。

### 3.3 语义 lane 的定位（自检方向性修正）
`CGO_ENABLED=0`＋deps.allow 约束下，**纯 Go 本地 embedding 推理无成熟方案**（onnxruntime_go 需 CGo，sqlite-vec 是 C 扩展不受 modernc 支持）。v2 定为：
- embedding 来源 = **可配置外部端点（OpenAI 兼容 /embeddings），默认关**；配置后语义 lane 启用，端点故障静默降级两路＋doctor 计数；
- `atom_embeddings` 表保留待接（写入路径即插即用）；
- **无向量条件下的召回增强**（本 phase 交付物）：标识符分词（§3.1）＋实体别名扩展＋错误码/路径 token lane（fts.go 自述目标正是 identifier/error-code lane，补全它）；
- 牺牲说明：默认形态无语义召回（P3 部分牺牲），换取单二进制与依赖纪律（P4 全保）。**这是对四原则冲突的显式裁决，复核时不得偷偷加回本地推理方案。**

### 3.4 信号与注入治理 — R2 + R7 + R6
- RecordAccess 接线（带 §2.3 续期 cap）；
- 注入带 provenance：`[YYYY-MM-DD · source]`，超龄标 `[stale?]`；**同 single-slot predicate 多 active 版本只注入最新**；
- core fallback 加宽松相关度门槛，否则不注入。

### 3.5 查询面 — N8 + R4
CLI search 增加 `--kind --since --trust --source`；候选池按 namespace 配额，可见性过滤下推 SQL；UI 同步。

---

## 4. 新子系统：整理层（Consolidation）

调度：daemon 空闲窗口（默认 15min 无请求）触发；错过则下次启动补跑；全部写 `memory_events`（审计不断链）。

| 组件 | 职责 | 关键约束 |
|---|---|---|
| **Sleep-time Worker** | 近重复合并、过期矛盾清理、实体聚簇摘要（**仅在实体社区规模 >阈值如 50 时触发 LLM 摘要**——GraphRAG 式摘要在个人千级库上成本不成比例，阈值以下只做确定性整理） | LLM 操作仅占小头；先确定性后生成式 |
| **Core Blocks** | importance 阈值之上的 atom 置顶注入、不参与衰减 | **双写隔离：提取层不可写 core，仅整理层/人工可写**（防单次提取污染核心记忆）；写入必审计 |
| **Profile** | 身份/偏好/环境三类 single-slot 的受管护视图 | 写走提取决策，读走固定查询 |
| **Procedural Seed** | 成功做法沉淀为 `predicate=procedure` 规则 atom | **两步走**：Phase 4 前只记录不注入；注入阶段独立 fence `# Verified Procedures`，限 ≤5 条，带生成日期与来源 run；**仅 operator/整理层可生成**——程序性记忆是最高危注入面 |

---

## 5. 原则四：移植性更强（P4）

### 5.1 import merge — N9（P0）
`--merge` 模式：按内容哈希对齐；裁决：新 valid_from 胜 → 高 version 胜 → 双保留＋contradicts。**dry-run 先行**（输出冲突报告 JSON：裁决数/双保留数/丢弃数）；正式合并写 `memory_events(type=merge)`，operator 可据报告回滚（导入前自动备份）。默认仍 replace。

### 5.2 版本握手 — N11
`/health` 返回 `schema_version + protocol_version`；插件声明 `min_daemon_version`，不兼容给明确错误；二进制嵌入 commit（release 脚本写入）。

### 5.3 宿主抽象 — N10
插件抽 `host-adapter`：V1/V2 各为薄适配器；新宿主只写适配器。

### 5.4 其余
备份保留 N 份进 prune（N13）；split-brain 兜底条件改为「端口不可连接」并入文档（N12）；最小 CI：私有仓 build＋test（O8）。

---

## 6. 分期落地

| 阶段 | 内容 | 对应 |
|---|---|---|
| **Phase 1 韧性** | O1 O2 O3 O4 O5 · C4 · N13 · N12 | 底座，全小修先行 |
| **Phase 2 接线** | R2 R3 C1 C5 C7 N4 N5 · N9（P0）· §1.2 事实时间 | 纯接线为主，每步配回归测试 |
| **Phase 3 检索层** | N7 分词 · 三路并集 RRF＋权重 · R7 provenance · R6 · N8 · R4 · 语义端点接入（可选） | §3.3 无向量增强先行 |
| **Phase 4 整理层** | Sleep-time（确定性部分）→ Core Blocks → Profile → Procedural Seed（先记录后注入）· L1 TTL | 素材已就位 |
| **持续** | N2 N3 N10 N11 O7 O8 C2 C6 N6 · 同步根 AGENTS.md（D1） | 穿插 |

**明确不做**（写入 anti-pattern 清单）：平台化/云同步；UI 双向编辑；多模态；纯 Go 本地 embedding 推理（约束冲突，见 §3.3 裁决）。

---

## 7. 验收口径

每个 Phase 完成时：① 全量测试绿（Go＋plugin）；② 相关 issue 移至 `docs/issues-table.html`「已修复」区；③ 新能力进 verify-docs 可执行块；④ **原则冲突复核**：§0 表新增/修改行必须填写原则映射与牺牲说明；⑤ 根 AGENTS.md 与 README 同步。

---

## 8. 自检记录（两轮收敛）

**第 1 轮（对照理论基础，发现 2 错 6 缺）**
- ❌→✅ 错 1：候选池"FTS 预筛→向量重排"复刻 mem0 反模式（关键词独有的记忆永不成候选）→ 改三路**并集**（§3.2）。
- ❌→✅ 错 2：本地 ONNX embedding"纯 Go 推理"在 `CGO_ENABLED=0`＋deps.allow 下不成立 → 语义 lane 降为可选外部端点，默认关；无向量增强成为 Phase 3 主体（§3.3）。
- 缺 1→补：事实时间轴未定锚（Zep temporal extraction）→ §1.2 valid 边界取事实时间、prompt 带日期锚。
- 缺 2→补：命中续期无上限 → ACT-R 视角下错误记忆会永生 → §2.3 续期 cap。
- 缺 3→补：聚簇摘要在个人库成本不成比例（GraphRAG 教训）→ §4 阈值触发。
- 缺 4→补：Core Blocks 写入路径未隔离 → §4 双写隔离。
- 缺 5→补：Procedure 注入是最高危注入面 → §4 两步走＋独立 fence＋生成权限。
- 缺 6→补：merge 无审计/回滚 → §5.1 dry-run＋冲突报告＋memory_events。

**第 2 轮（对修订版再扫，7 处补强后无新发现，收敛）**
1. 质量门误杀风险 → 明确"只挡提取不挡入库＋计数可见"（§1.1 红线）；
2. reextract 输入范围 → 排除 trust=model 与 body（§2.4）；
3. spool 保序与清理策略（§2.2）；
4. embedding 端点故障降级路径（§3.3）；
5. RRF lane 权重可配（§3.2）；
6. 整理层空闲判据与补跑（§4 调度）；
7. §0 表新增"原则映射"列，落实 README 元规则。

**结论**：本版（v2.1）两轮自检后无遗留的理论冲突；后续若引入新理论参照（如新论文/新系统能力），按 §7 第④条复核原则映射后再并入。
