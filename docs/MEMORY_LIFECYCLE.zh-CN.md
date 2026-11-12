# memory-core 记忆生命周期与遗忘曲线

本文描述当前代码的真实行为，不是理想化的“AI 会自动忘记”模型。

## 1. 先说结论

输入一段新提示词后，如果没有后续相关提示词：

```text
source_event：永久保留
atom：默认不会因为时间流逝自动删除或过期
```

当前 atom 没有默认 TTL。除非满足下面任一条件，否则它一直是 `active`，并且一直可检索：

1. LLM 在抽取时给出了 `valid_to`，且已经过期；
2. 有人手动设置了 `expires_at`，并执行了 `prune`；
3. 执行了 `prune --days N`；
4. 执行了 `prune --max-atoms N`，并且它被淘汰；
5. 被新版本 `supersede`；
6. 被手动 `delete` / `expire`。

所以当前不是 Ebbinghaus 式“时间到了自动遗忘”。

## 2. 生命周期状态图

```mermaid
stateDiagram-v2
    [*] --> SourceEvent: 用户输入 / 工具事件

    SourceEvent --> NoAtom: 没有 LLM 或没有可抽事实
    NoAtom --> [*]

    SourceEvent --> Active: LLM 抽取并 commit atom
    Active --> Active: 相关提示词 / 去重 / 追加新 atom

    Active --> Superseded: single-slot predicate 出现新值
    Active --> Deleted: 手动 delete / forget
    Active --> Expired: prune 到期 / TTL 到期 / 手动 expire
    Active --> NotRetrievable: valid_to 已过\n（状态可能仍是 active）

    Deleted --> Active: restore
    Expired --> Active: restore

    Superseded --> [*]: 终态，不能直接 restore

    NotRetrievable --> Expired: 后续 prune 或状态维护

    note right of Active
      没有默认 TTL
      相关提示词不会自动延长 TTL
      /v1/context 也不更新 access_count
    end note

    note right of Expired
      row 保留
      source_event 保留
      memory_events 保留
      prune --purge-after 只清除内容
    end note
```

## 3. 一次新提示词会发生什么

```mermaid
sequenceDiagram
    autonumber
    participant U as 用户
    participant P as OpenCode plugin
    participant D as daemon
    participant L as LLM
    participant S as SQLite

    U->>P: 新 prompt
    P->>D: POST /v1/events {extract:true}
    D->>S: INSERT source_events
    D-->>P: 201
    D->>L: 异步抽取
    alt 有可抽取事实
        L-->>D: atoms / entities / edges
        D->>S: CommitAtom
        S->>S: 精确去重 / claim 去重 / single-slot / 冲突链接
        S-->>D: active atom 或 dedup 结果
    else 没有可抽取事实
        L-->>D: 空结果
        D->>D: 只保留 source_event
    end
```

## 4. 后续没有相关提示词

```text
T0      新提示词 -> source_event +（可能）atom(active)
T0+30d  没有相关提示词
T0+90d  没有相关提示词
T0+180d 没有相关提示词
```

默认结果：

```text
atom.status = active
atom.expires_at = NULL
atom.valid_to = NULL
```

因此：

```text
会一直出现在 list/search 的候选集中
不会自动进入 expired
不会被自动删除
```

如果只看“有没有被注入”，它不会因为“很久没提”而消失。

## 5. 后续断断续续出现相关提示词

相关提示词本身不会重置一个旧 atom 的 TTL，也不一定会创建新 atom。具体分四种情况：

### 5.1 相同内容

```text
canonical claim/content 相同
  -> CommitAtom 去重
  -> 返回已有 active atom
  -> 不新建 atom
  -> 不刷新 TTL
  -> 不刷新 last_accessed
```

结果：还是原来那条 atom，生命周期没有延长。

### 5.2 single-slot predicate 出现新值

例如：

```text
lives_in = Berlin
  -> 后来出现 lives_in = Paris
```

结果：

```text
旧 atom:
  status = superseded
  valid_to = 新版本的 valid_from

新 atom:
  status = active
  version = old.version + 1
```

旧版本进入终态，不能直接 restore。

### 5.3 multi-cardinality predicate

例如：

```text
uses = SQLite
  -> 后来出现 uses = PostgreSQL
```

结果：

```text
两条 atom 都保持 active
```

如果结构化 claim 被认为冲突，会生成：

```text
atom_links.type = contradicts
```

但不会自动删除旧 atom。

### 5.4 相关但 claim 不同

会生成新的 atom。旧 atom 仍然 active，和新 atom 并存。

所以“断断续续相关提示”的真实效果通常是：

```text
旧记忆仍在
+ 可能新增记忆
+ 可能被 single-slot 新版本取代
+ 不会获得新的 TTL
+ 不会自动更新访问计数
```

## 6. prune 才会产生时间淘汰

`prune` 不是 daemon 自动定时任务，需要手动执行或由外部调度器执行：

```powershell
mem prune
mem prune --days 90
mem prune --max-atoms 5000
mem prune --purge-after 30
```

规则：

| 参数 | 行为 |
|---|---|
| 无参数 | 只 soft-expire `expires_at` 已过的 active atom |
| `--days N` | 额外 soft-expire `recorded_at` 超过 N 天的 active atom |
| `--max-atoms N` | 在过期规则后，按 `recorded_at` 最旧优先淘汰，直到最多剩 N 条 |
| `--purge-after N` | 对已删除超过 N 天的 atom 清除内容，但保留 atom 行、source_event、memory_events |

注意：

- `prune` 不会删除 `source_events`。
- `prune` 不会删除 `memory_events`。
- `prune --purge-after` 也只是内容清洗，不是物理删除整行。
- 如果没有配置外部定时任务，没人执行 `prune`，就不会有时间淘汰。

## 7. 遗忘曲线坐标轴

当前实现的真实曲线不是“时间越久越弱”：

- 默认 atom 是 **active 水平线**；
- 只有在 `expires_at` 或 `prune --days` 配置后，才会在某个时间点掉到 0；
- `decay` 只影响检索排序，不影响是否删除；
- 当前 `/v1/context` 不更新 `access_count`，所以默认数据上的 decay 基本是中性值。

![memory-core 遗忘曲线](memory-forgetting-curve.svg)

图中：

- **实线**：无相关提示、无 TTL、无 prune：一直可检索；
- **点线**：第 90 天设置 TTL 或执行 `prune --days 90`：第 90 天进入 expired；
- **虚线**：如果未来接入 `RecordAccess`，排序权重的衰减曲线（30 天半衰期）；它只是排序，不是删除；
- **竖线**：断断续续出现相关提示的时间点；当前不会重置 TTL，也不会自动刷新旧 atom 的衰减。

## 8. 相关代码位置

```text
internal/daemon/auto_extract.go       自动提取 worker
internal/daemon/llm_extract.go        LLM atom 生成
internal/store/commit.go               去重 / single-slot / supersede / contradicts
internal/store/prune.go                TTL、--days、--max-atoms、purge
internal/store/atoms.go               状态更新、版本链
internal/retrieval/decay.go           排序衰减，不是删除
internal/daemon/context_handlers.go   context 检索，不更新 access_count
internal/store/access.go              RecordAccess 存在，但 context/search 当前不调用
```

## 9. 未来如果要实现真正“遗忘”

建议优先做以下决策，而不是直接加一个固定 TTL：

1. **TTL 策略**：例如 preference 90 天、task 30 天、decision 永久；
2. **访问强化**：在 context/search 命中时调用 `RecordAccess`；
3. **衰减只影响排序还是也影响淘汰**：两者不要混在一起；
4. **定时任务**：把 prune 挂到 daemon 或外部 scheduler；
5. **核心记忆**：少量高价值 atom 永久保留，不参与普通衰减。
