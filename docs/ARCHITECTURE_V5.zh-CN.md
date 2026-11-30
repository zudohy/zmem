# zmem V5 架构设计（v5.1 · 终版）：断言-现实同步

**日期**：2026-11-27（v5.1 五轮收敛 + 实施后审计修订）
**输入**：V4.3 全量实施 + 断言-事实脱节诊断（真实库 280 atoms：52% 单日灌注、变更期仅 14 条、0/280 有 TTL、schema v1 断言与 v9 现实共存 15 天）+ 理论基础（Zep 双时序、ACT-R base-level、TRUSTMEM 验证分级、MemCryst audit、LangMem 三操作、Nygard《Release It!》）+ README 四原则
**定位**：补齐「与现实对账」能力。核心哲学与衰减同构：**效度是查询期分数，不是写入**。写入面只有替代与验证两种。

## 0. 组件 → 设计映射

| # | 能力 | 机制 | 原则 | 轮次 |
|---|---|---|---|---|
| S1 | 事实双类 | 提取输出 fact_class（state/evergreen，空=evergreen）；state 封顶 importance 0.69 | P1 | A |
| S2 | 槽位替代 + 跨档闸 | 谓词单值性为门槛（不看分类）；同档 newest-wins；跨 trust 档共存 + contradiction 链接 | P2 | A |
| S3 | 观察通道 | 探针类型枚举（git-rev/file-hash/cli-version/http-health）+ 参数；借 V4.3 consolidate 的 sleep-time 调度与 jobs 队列；单探针硬超时；失败计数进 doctor | P2/P4 | B |
| S4 | 验证锚定 | 验证事件只写 verified_at（+corroborated_by 限定词）；陈旧度查询期派生零写入。**验证入口三个：探针同值、用户 confirm（`zmem confirm` / 插件 `zmem_confirm`）、独立双源命中** | P2/P3 | A/B/C |
| S5 | 信源呈现 | provenance 行 `[日期·信源·已证实/超龄/超龄未证实/未证实/协同]`；corroboration 独立性 = 跨 session 且非工具派生；同会话复述只记 access | P3 | A/C |
| S6 | 新鲜度审计 | doctor 报 state_atoms / stale_state_atoms / 跨档矛盾对 / watch_failures；prune --stale 留存线 180d | P2/P3 | A |

## 1. 效度模型

```
写入面（仅三种操作，其中迁移为一次性）：
  替代    同槽新断言(谓词单值、同信任档) → 旧者 superseded + valid_to=now
  验证    探针同值 / 用户 confirm / 独立双源 → verified_at=now + memory_events(verified)
          + corroborated_by 限定词（验证者 ≠ 属主时）
  迁移    zmem classify [--apply]：一次性 LLM 批分类（50 条/批，约 3–4 次调用；
          LLM 未配置或调用失败时正则回退）；存量 fact 原子 verified_at := valid_from‖recorded_at

查询面（零写入，与 decay.go 同哲学）：
  staleness = (now − (verified_at‖valid_from‖recorded_at)) / horizon   // state 类才有
  注入      staleness ≤ ZMEM_STALE_INJECT(默认 2) 才进默认注入面；
            呈现围栏 [日期·信源·标签]，标签按状态组合：已证实 / 超龄 / 未证实 / 超龄未证实 / +协同
  搜索      不设限（--include-expired 沿用）
  留存      prune --stale 软过期「unverified 且超 ZMEM_STATE_RETENTION(默认 4320h)」的 state（卫生，非效度）
```

**红线**：decay 公式 / RRF / 注入预算结构不动；episodes=false 注入红线不动；只有 memory_atoms 进主 FTS。

## 2. 观察通道（S3）

`watch.json`（operator 可写；位于 memory home）：`[{name, probe: git-rev|file-hash|cli-version|http-health, args, namespace, predicate, every}]`。

- 探针是**封闭枚举**：daemon 只执行这四种形状 + 操作员参数，篡改的 watch.json 无法把 daemon 变成任意执行器；http-health 仅接受 http(s)。
- 探针产出单值 → api 源事件（经 admission 脱敏管线，in-process 写入不走 HTTP 回环）→ state 原子（trust=tool、围栏注入、永不 visibility=global）。
- **双分支**：同槽同值 = 验证事件（RecordVerification，actor=watch:name）；同槽新值 = 替代（同档 SupersedeAtom / 跨档共存 + 显式 contradiction 链）。
- 调度借 V4.3 consolidate 骨架：sleep-time 空闲窗口执行、单探针 10s 硬超时、失败计数进 doctor。
- **非目标边界（显式）**：仅对 watchlist 内槽位承诺同步；watchlist 之外的现实不可见。

## 3. 实施分期与验收

| 轮 | 内容 | 验收 gate |
|---|---|---|
| A（纯接线） | S1 + S2 + S4 渲染 + S6 指标 + confirm 入口 | 同槽新旧断言注入面只留新（含误分 evergreen 旧值仍被替代）；超龄条目带围栏；golden set 回归绿；fact_class 空 = evergreen 行为零差异 |
| B（供燃料） | S3 探针 + 验证/替代双分支 | 真实变更一个 cadence 内 reassert；同值连跑 7 天仅刷新 verified_at、零新原子 |
| C（收口） | S5 双源协同累积 + 跨档闸收口 + doctor 面板 | 检索命中 100 次不产生任何验证写入；跨档矛盾共存呈现且可数 |

**硬前置 gate**：V4.3 合入 + `go test ./...` 全绿。

## 4. 配置与 schema

- 配置（默认即开工）：`ZMEM_STATE_HORIZON=336h`、`ZMEM_STALE_INJECT=2`（倍数）、`ZMEM_STATE_RETENTION=4320h`、`ZMEM_WATCH=off`
- schema：`memory_atoms` + `fact_class` + `verified_at`（可空，additive）；`memory_events` 枚举 + `verified`；**零新表**
- 回退：fact_class 空 → evergreen 行为零差异；ZMEM_WATCH=off → 观察通道整体旁路；verified_at 空 → 按 valid_from‖recorded_at 起算

## 5. 实现注记（实施与设计的已裁决 reconciliation）

1. **迁移 011 守卫**：SQLite 无法 ALTER CHECK，重建 memory_events 实测 +2.5ms 会击穿 30ms 冷启动基准（IS-2）。裁决：001 对新库直接携带含 verified 的 CHECK；011 以 `sqlite_master` DDL 判定跳过——存量库走重建（行序保全，测试覆盖），新库零成本。两契约（设计+基准）同时成立。
2. **verified 事件 actor**：`actor_agent` 列有 agents 外键，验证者（如 watch:name）非 agent，故 actor 存事件 `data.source`；corroborated_by 限定词承载协同语义。
3. **跨档共存不占 single_slot**：partial unique index 禁止双活跃占槽，矛盾链接承载冲突。
4. **watcher 并发模型**：探针不进 writer 队列（与 auto_extract 同先例——池并行提交不饿死用户写），经 store 自身事务串行。
5. **陈旧度单一函数**：`retrieval.StateStaleness` 为唯一实现，注入、doctor（daemon+CLI）共用。

## 6. 风险登记

1. LLM/正则分类误判 → 槽位替代不依赖分类（门槛是谓词单值性），误判只影响陈旧度呈现与留存线
2. 探针故障 → 硬超时 + doctor 计数 + 日志；无探针时渲染退化为「未证实」标签，不阻塞
3. 跨档矛盾共存 → 有意设计（安全闸），doctor 可数、下一条同档断言或探针收口
4. 陈旧度规则多消费端 → 收敛 `StateStaleness` 单函数
5. 与 V4.3 procedure 状态机撞名 → 共用 status 枚举 + fact_class/qualifiers 区分，不建第二套

## 7. 非目标（显式）

向量/embedding 检索（表保留）；watchlist 之外的现实同步；跨机同步；云依赖；全量 transcript 回放。

## 8. 自检与审计记录

**五轮收敛**（详记录见对话归档）：第 1 轮修语义与安全漏洞（13 处）；第 2 轮理论对照（时间常数、无文献支持硬过期）；第 3 轮自洽性；第 4 轮过度设计审查——**废除写入式 TTL 三态，改为查询期派生陈旧度**（写入面从 5 种降到 2 种）；第 5 轮实施裁决，无新发现，收敛。

**实施后审计**（2026-11-27）：规格逐条对照查出 G1（confirm 入口未实现）、G2（classify LLM 主路径缺）、G3（协同独立性判据缺）与升级路径测试空洞（已当场补测试闭合）。本文档即审计后修订版，三项缺口在本轮实施补齐。
