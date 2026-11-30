# zmem V4 架构设计（v4.3 · 终版）：三层记忆与可信整合

**日期**：2026-11-26（v4.3 终版，五轮自检收敛；第 5 轮裁决：全量实施，不推迟）
**输入**：V3.3 全量实施 + 10 篇论文 + 四条原则 + 四轮自检全部技术修订
**定位**：补齐「下次遇到同类问题该怎么办」。六组件**全部实施**，分期仅为实施顺序而非推迟。

---

## 0. 六组件 → 设计映射

| # | 能力 | 来源 | 原则映射 | 实施轮次 |
|---|---|---|---|---|
| C1 | Procedural Engine（失败+成功→规则） | FluxMem; MemP; MemCryst; MFM | P1 + P2 | A |
| C2 | 验证门（三维 + 三态） | TRUSTMEM; MemCryst audit | P1 | A |
| C3 | Semantic Dedup L4 | Microsoft; Long-Term AAACL | P1 | B |
| C4 | 跨层链接 + trace | FluxMem; MFM | P2 | B |
| C5 | Skill Revision | MemCryst PEMS | P1 | C |
| C6 | Engram Promotion | Microsoft; ACT-R | P2 | A |

---

## 1. C1：Procedural Engine

### 1.1 失败→规则（Phase A 核心）

```
输入：活跃 failure notes（occurrence_count ≥1 的 scope=failures 条目）
MINE：复用已有 slot（同 tool + 相似错误文本聚合），零新增 LLM 成本
INDUCE：LLM 归纳「遇到 X 时避免 Y 应 Z」规则
  格式：kind=note, predicate=procedure,
  qualifiers={"type":"failure-avoid", "tool":"<tool>", ...}
VERIFY → §2
LINK → §4
SERVE → §1.3
```

### 1.2 成功链→规则（Phase A 同批）

```
MINE：同 run 内 ≥3 步连续 status=ok 且涉及 ≥2 种不同工具
  -- embedding lane 开启时：跨 run 按余弦相似度聚类
  -- 关闭时降级：仅 run 内连续成功链（无跨 run 聚类）
INDUCE：LLM 归纳「在 X 条件下做法 A→B→C 有效」规则
  qualifiers={"type":"success-pattern", "tools":"bash,edit", ...}
其余步骤同 §1.1
```

**防垃圾参数**：成功链要求「非平凡操作」——排除 run 内只用了 read/glob 的纯浏览链（通过工具类型白名单过滤：bash/edit/write/todowrite 中的 ≥2 种）。

### 1.3 Procedure 检索面

```
存储：procedure atoms 进主 FTS（验证过的可信产出）
检索：/v1/search?scope=procedures + zmem search --procedures
注入：Core Blocks 子类（importance=0.92，predicate=procedure）
     置顶注入，限 ≤5 条，带生成日期与源工具名
```

### 1.4 与现有系统关系

| 现有 | V4 新增 | 关系 |
|---|---|---|
| failure_fts（trust=tool） | procedure 进主 FTS（trust=user） | 失败不可信→影子；规则可信→主索引 |
| jobs kind=extract | kind=consolidate | V3.3 KindFilter 已就位 |
| F1 clamp ≤0.89 | procedure importance=0.92 走 Consolidation 豁免 | 与 F1 一致（只有 Consolidation 来源可 >0.89） |

---

## 2. C2：Consolidation Verifier

### 2.1 三维检查

| 维度 | 检查 | 失败场景 |
|---|---|---|
| COVERAGE | 源 episode 关键信息被规则覆盖？ | 「bash GBK 报错」→ 规则漏掉 GBK 根因 |
| PRESERVATION | 归纳不改源事实语义？ | 源「偶尔乱码」→ 规则「始终乱码」（过度概括） |
| FAITHFULNESS | 规则无源中不存在的内容？ | 源只提「用 .mjs」→ 规则加「Bun 1.4.4 以下有效」（幻觉） |

### 2.2 三态产出

```
PASS   → LINK 阶段
FAIL   → 丢弃 + doctor 计数 + 日志（不重试归纳）
PENDING → 验证器出错（超时/断路器），重试验证一次；仍败 →
          status=inactive + qualifiers.verify_status=pending，
          不进 FTS 不注入；下次 Sleep-time 重验
```

### 2.3 独立性约束

归纳与验证是**两次独立 LLM 调用**（防自我验证 = 无验证）。验证 prompt 只含 procedure + 源 episode（防交叉污染）。

### 2.4 成本模型

每簇 = INDUCE(1 LLM) + VERIFY(1 LLM) = 2 调用。典型 2-3 簇/周期 = 4-6 调用 ≈ 8-12/天。单次 ≤5 条规则。

---

## 3. C3：Semantic Dedup Level 4

### 3.1 四级去重体系

| 级别 | 机制 | 时机 | 状态 |
|---|---|---|---|
| L1 | content_hash 精确 | 写入路径 | ✅ 已有 |
| L2 | canonical claim | 写入路径 | ✅ 已有 |
| L3 | near-dup 折叠（Jaccard ≥0.85） | 注入时 | ✅ 已有 |
| **L4** | **语义聚类合并** | **Sleep-time** | **V4 新增** |

### 3.2 L4 设计

```
排除：predicate=procedure 不参与（个体化产出，语义相似≠可合并）

实现：
  扫描活跃 atoms（同 namespace 同 kind，排除 procedure）
  聚类：embedding 余弦 >0.90（lane 开）或 Jaccard(entities)>0.50 且同 kind（关）
  对每簇：LLM 合并为一条摘要 atom（保留关键信息）
  旧版标 superseded，新摘要走 atom_links(type=merged_from)
  合并过验证门（专用 prompt：「合并后是否保留所有源的关键信息？」）

与 supersede 区别：supersede = 同 slot 更新；merge = 不同 slot 压缩
每次 ≤10 簇
```

---

## 4. C4：Cross-Layer Links

### 4.1 边集

```
V_episodic ←(E_evidence 已有)→ V_semantic ←(E_distill 新增)→ V_procedural
V_procedural ←(E_source 新增)→ V_episodic（直接溯源）
摘要 atom ←(E_merge 新增)→ 旧 atoms
```

### 4.2 边写入

| 边 | 时机 | 写入者 |
|---|---|---|
| E_evidence | 提取时 | 管线 |
| E_distill / E_source | 归纳后 LINK | Procedural Engine |
| E_merge | Dedup 合并时 | Semantic Dedup |

### 4.3 /v1/trace/{atom-id}

权限：canReadAtom + namespace 过滤（与 /v1/atoms/{id} 同级）。
返回：atom → 源 episode → 工具调用链（工具名+参数摘要，**不含原始正文**——正文可能过期/含敏感路径，走 /v1/events/{id} 单独查）。

### 4.4 Procedure 生命周期

| 状态 | 含义 | 进入时机 |
|---|---|---|
| active | 已验证可注入 | VERIFY PASS |
| inactive(pending) | 验证器出错暂缓 | VERIFY PENDING |
| superseded | 被新版替代 | Skill Revision |

矛盾 procedure 共存：都注入（≤5 条），provenance `[日期·tool]` 让模型判断。同工具同条件的矛盾由 Skill Revision 在重评时解决。

---

## 5. C5：Skill Revision

### 5.1 触发

procedure 的源 episode 簇新增 ≥3 条 episode 时评估。

### 5.2 评估与修正

```
评估（PEMS 简化版）：
  成功率：规则覆盖的 episode 的工具成功率 ≥阈值？
  简洁度：规则文本 ≤ token 上限？
  覆盖度：新 episode 与规则矛盾？

修正：
  矛盾 → 重新归纳（走 §2 验证门）
  冗余 → LLM 精简
  一致 → 不动

产出：新 procedure 走 atom_links(type=revised_from) 链旧版；旧版标 superseded
```

---

## 6. C6：Engram Promotion

```go
// RecordAccess 中
renewAmount := ttl * (1.0 / (1.0 + float64(renewalCount)))
if atom.Predicate != "procedure" {
    atom.Importance = min(0.89, atom.Importance + 0.01)
} else {
    atom.Importance = min(1.0, atom.Importance + 0.01)
}
```

**不变量**：非 procedure 封顶 0.89——F1（提取 ≤0.89）+ §6（使用权 ≤0.89）双保险，普通记忆不可穿越 Core 区。

向后兼容：已有 ttl_renewals 自然衔接新公式。`TestDecayCoreExemption` cap 断言需更新。

---

## 7. 实施分期（全部实施，顺序非推迟）

| 轮次 | 内容 | 验收 gate |
|---|---|---|
| **A（先行）** | §1 失败+成功链 + §2 三维三态 + §4.1 E_distill/E_source 边 + §6 Engram + scope=procedures | ≥3 条验证 procedure；验证拒例可查；Core Blocks 注入含 procedure |
| **B（跟后）** | §3 Dedup L4 + §4.3 trace API + §4.4 完整生命周期 | 合并 ≥1 簇；trace 返回证据链 |
| **C（收尾）** | §5 Skill Revision + PEMS 评估循环 | 修正 ≥1 次；superseded 链接可查 |

**实施中的注意事项**：
- Phase A 成功链聚类可能产出较少规则（当前数据量小）——这是**预期行为**，不是 bug；管线跑通后随时间自然增长
- Dedup L4 首次运行可能找到 0-2 簇——管线正确性通过测试验证，簇数量随库增长
- Skill Revision 首次运行可能无触发条件——评估循环的入口和出口必须可达（测试覆盖），即使自然数据不足

---

## 8. 风险登记

1. **归纳质量**——三维验证 + doctor 统计 + 人工审查。
2. **验证器超时**——PENDING 三态保留好规则，不丢弃。
3. **procedure 过度引导**——provenance [日期·tool] 让模型判断。
4. **成功链归纳废话**——工具类型白名单过滤非平凡链。
5. **Dedup L4 首次空转**——预期行为，管线正确性由测试保障。
6. **importance 封顶与 F1 一致性**——两条路径（提取/使用权）都无法穿越 0.89。

---

## 9. 自检记录（五轮收敛）

**第 5 轮（实施裁决：全量实施）**
用户裁决：架构已设计好的内容全量实施，不推迟。v4.2 的推迟决策被推翻——数据量小不是推迟的理由，而是**管线的测试条件**。Phase A/B/C 重新定义为实施顺序（先行/跟后/收尾），全部在本次交付。

技术层面保留第 4 轮的以下发现（这些是设计正确性，与推迟无关）：
- MINE 成功链参数具体化 + 工具白名单
- 质量门范围澄清（提取门 vs 整合门）
- Dedup 排除 procedure
- Dedup 验证 prompt 与 procedure 验证 prompt 区分
- trace API 权限检查
- procedure 生命周期三态
- importance 封顶 0.89（F1 双保险）
- 向后兼容路径
- 整合成本模型

**第 4 轮（过度设计审查，8 处）**
推迟决策在第 5 轮被用户推翻。技术修订保留（MINE 参数、prompt 区分、trace 权限、importance 封顶等），推迟条件删除。

**第 3 轮（管线交互面，12 处）**
关键技术修复全保留：PENDING 三态、Dedup 排除 procedure、importance 封顶 0.89。

**第 2 轮（自洽性，4 处）**
确认全保留：jobs 不重复、LLM 调用分离、clamp 不冲突、FTS 红线不违反。

**第 1 轮（论文对照，6 处）**
设计补齐全保留：三层图缺失边、验证门全套、PEMS 适配、engram 递减。

**收敛声明**：五轮自检后，v4.3 为最终版。全部六组件、全部技术修订、全部安全红线确认到位。分期仅为实施顺序（A→B→C），不推迟任何组件。
