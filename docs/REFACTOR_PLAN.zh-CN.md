# 采集层重构清单（Refactor Plan）

> 依据：[`CAPTURE_DESIGN.zh-CN.md`](CAPTURE_DESIGN.zh-CN.md) v2 + §14 差距 + §15 防退化规则。
> 状态：待评审。**本清单只界定范围，不代表已开工。**

## 0. 重构范围总览

| 层 | 是否重构 | 说明 |
|---|---|---|
| `internal/store` | ✅ 大改 | 新表 4 张、`source_events` 4 列、分层 TTL、聚合写入 |
| `internal/domain` | ✅ 改 | 新增 Run/RunStep/Artifact；校验规则变严 |
| `internal/pipeline` | ✅ 改 | 事件与 atom 分道；provenance 硬校验；聚合提交 |
| `internal/daemon` | ✅ 改 | 新端点、`handleToolError` 重写、retro 触发、背压 |
| `internal/retrieval` | ✅ 改 | 双入口 + episode/failures lane（`decay.go` 不动） |
| `internal/cli` / `mcp` / `ui` | 🟡 增量 | 新命令与视图，旧命令保持兼容 |
| `internal/export` / `jobs` / `lifecycle` | ✅ 改 | 分层 TTL、artifact 排除、新任务 |
| `plugin/src` | ✅ 大改 | 6 个 hook 点、配对、异步队列 |
| 文档 / 脚本 / 图 | ✅ 改 | 能力声明、开关、验证脚本 |

## 1. 存储层（`internal/store`）

- [x] **新增** `migrations/002_capture.sql` —— `runs` / `run_steps` / `artifacts` / `capture_stats` 四表；`source_events` 加 `session_id` / `run_id` / `parent_event_id` / `bytes` 四列；索引 `(run_id, started_at)`、`(session_id, recorded_at)`、`(artifact expires_at)`
- [ ] **改** `store.go` —— 打开后校验新表存在；不新增 pragma
- [x] **改** `migrate.go` —— 版本推进接受 002；补"002 失败可回滚"的测试
- [x] **改** `source_events.go` —— 写入支持 `type=tool/file/api`；`occurred_at` 必填；按 `run_id` 查询；`bytes` 计算
- [x] **新增** `runs.go` —— 建 run、关闭（`closed_by`）、按会话/状态查询
- [x] **新增** `run_steps.go` —— 追加 step、按 `(started_at, call_id)` 排序、`attempt` 递增、`prev_step_id`
- [x] **新增** `artifacts.go` —— 元数据写入、按 id 直取、GC 扫描（`expires_at < now`）
- [x] **新增** `capture_stats.go` —— 按 hook 记 `received/accepted/rejected/dropped/avg_bytes`
- [ ] **改** `atoms.go` —— 增 `occurrence_count` / `last_seen_at` 的聚合入口（同错误合并）
- [ ] **改** `commit.go` —— 聚合提交 + retro 提交；保留现有 dedup/supersede 语义
- [ ] **改** `fts.go` —— 明确只索引 `memory_atoms`；`run_steps` 的独立 FTS 表**默认不建**（开关控制）
- [ ] **改** `prune.go` —— 分层 TTL：`message` 30d / `tool` 90d（失败 30d）/ `run_steps` 90d / `artifacts` 30d（配 `artifact_expired`）/ atom 永久
- [ ] **改** `write.go` —— 单写队列支持批量事务（事件批量落库，减少 WAL 轮转）
- [ ] **改** `backup.go` —— 备份排除 `~/.zmem/artifacts/`，只在 manifest 记录数量
- [ ] **改** `maintenance.go` —— VACUUM 后重算 `capture_stats`

## 2. 领域模型（`internal/domain`）

- [ ] **改** `types.go` —— `SourceEvent` 补四字段；新增 `Run` / `RunStep` / `Artifact` / `CaptureStat`
- [ ] **改** `enums.go` —— 复用现有 `EventType`/`Trust`；新增 `StepKind`（tool/decision/error/fix/permission/command）、`StepStatus`（ok/error/denied）、`ClosedBy`（stop/compaction/next_prompt/timeout/failure）、`TrustLevel` 偏序（external < tool < derived < user）
- [ ] **改** `validate.go` —— `source_event_id` 必填；`occurred_at` 必填；`external` 不得成为 atom；派生内容 trust 取 `min(输入)`

## 3. 写入管线（`internal/pipeline`）

- [ ] **改** `admission.go` —— 事件准入（大小/幂等/会话预算）；`type=tool` **不进入** atomizer
- [ ] **改** `atomizer.go` —— 只处理 `message`；assistant 原文不入库（只经 `transcript_ref` 供 retro 读取）
- [ ] **改** `validate.go` —— provenance / external / trust 传播三条硬校验
- [ ] **改** `commit.go` —— 聚合（`occurrence_count`）与 retro 的提交路径
- [ ] **改** `redact.go` —— 规则集外置（内置正则 + 变体）；供插件与 daemon 共用同一份语义

## 4. 守护进程（`internal/daemon`）

- [ ] **改** `server.go` —— 新增 `GET /v1/runs`、`GET /v1/runs/{id}`、`GET /v1/artifacts/{id}`（按 id 直取）；`POST /v1/events` 接受 `type`
- [ ] **改** `handlers.go` —— 路由与 JSON 视图（run/step/artifact 摘要）
- [ ] **改** `context_handlers.go` —— `handleToolError` 重写：先写 `source_events(type=tool)`，再按 `normalized_error` 聚合成不索引的 note atom（`ZMEM_FAILURE_ATOMS`）
- [ ] **改** `pipeline_handlers.go` —— 事件写入、run 关闭、retro 触发入口
- [ ] **改** `auto_extract.go` / `llm_extract.go` —— 会话级 retro（`closed_by ∈ {stop, compaction}`）；`failed` 的 run 额外生成 run 级 retro
- [ ] **改** `writer.go` —— 批量 flush 与背压（会话预算耗尽的拒绝语义）
- [ ] **改** `config.go` —— 8 个开关的默认值与校验
- [ ] **改** `access.go` / `attribution.go` —— run 的归属与可见性（与 `shares` 的关系）
- [ ] **改** 单测：`integration_test.go` / `rest_test.go` / `writer_test.go` 补新端点与新语义

## 5. 检索（`internal/retrieval`）

- [ ] **改** `context.go` —— 双入口：默认只查 facts；`episodes=true` 时开过程 lane；动态预算（episode 上限 30%）
- [ ] **改** `fusion.go` —— 新增 episode lane 与 failures lane 的融合；未触发时不参与
- [ ] **改** `fts.go` —— 查询整形显式排除事件与 step；`search --episodes` 走独立查询
- [ ] **不改** `decay.go` —— 公式（`0.3 + 1.2·e^(−d/30)`）与边界保持现状

## 6. CLI / MCP / UI

- [ ] **改** `cli.go` —— usage 增加 `runs`、`search --episodes`、`artifacts gc`
- [ ] **改** `commands.go` —— `zmem runs list|show`、`zmem artifacts gc`、`search --episodes`
- [ ] **改** `views.go` —— run/step/artifact 的 JSON 视图
- [ ] **改** `http.go` —— 新端点客户端
- [ ] **改** `internal/mcp/tools.go`（可选）—— `zmem_recall_run`（按 run 取轨迹摘要）
- [ ] **改** `internal/ui/assets/app.js`（P2）—— 时间线视图，复用现有 overview 结构

## 7. 导出、任务、生命周期

- [ ] **改** `export/export.go` —— manifest 升 v2；导出 `runs`/`run_steps`；**不导出** artifacts（只记数量与 hash）
- [ ] **改** `export/import.go` —— 导入后把 `artifact_id` 置 `missing`，`artifact_expired=1`
- [ ] **改** `jobs/worker.go` —— 新任务：失败聚合、artifact GC、retro 重试（带 backoff）
- [ ] **改** `lifecycle/lifecycle.go` —— 编排分层 TTL（事件 → step → artifact 的顺序不能反）

## 8. 插件（`plugin/src`）

- [ ] **改** `hooks.ts` —— 新增 `tool.execute.before` 配对；`tool.execute.after` **成功也上报**；`permission.ask`；`command.execute.before`；会话结束
- [ ] **改** `v2-hooks.ts` —— 同上（V2 session/tool hook 形态）
- [x] **改** `hook-core.ts` —— `call_id` 配对表（上限 256，淘汰最旧）与成功上报
- [ ] **改** `hook-core.ts` —— 内存环形队列、批量 flush、溢出计数
- [ ] **改** `runtime.ts` —— `SourceEvent` 新载荷（`type`/`occurred_at`/`metadata`）与批量提交
- [ ] **改** `probe.ts` —— 暴露 `pending` / `dropped` / `lastFlushAt`
- [ ] **不改** `tools.ts` —— 六个工具契约不变
- [x] **改** 测试 —— `hooks.test.ts` / `plugin.test.ts` 补：成功上报、配对耗时、权限、命令、队列溢出

## 9. 文档与脚本

- [ ] **改** `README.md` —— 能力声明（现在会采工具事件）；`## Lifecycle` 图同步
- [ ] **改** `docs/OPERATOR.md` —— 8 个开关、`runs` 命令、artifacts 目录与清理
- [ ] **改** `docs/PRIVACY.md` —— 工具参数/结果进入存储后的隐私影响
- [ ] **改** `docs/SECURITY.md` —— artifact 文件权限 `0600`、不进导出、三重脱敏
- [ ] **改** `docs/MEMORY_LIFECYCLE.zh-CN.md` —— 新增事件/step/artifact 三条生命周期
- [ ] **改** `AGENTS.md` —— 不变量补充（provenance 必填、事件不进 FTS）
- [ ] **改** `scripts/verify-docs.ps1` —— 文档里的新命令必须可跑
- [ ] **改** `scripts/verify-security.ps1` —— 假密钥扫描覆盖 artifact
- [ ] **改** `scripts/opencode-smoke.ps1` —— 断言 `type=tool` 事件落库
- [ ] **改** `scripts/lifecycle-diagram.mjs` + 图 —— 增加"事件/step/artifact"层

## 10. 明确不动（控制爆炸半径）

- `internal/retrieval/decay.go` 的公式与边界
- `internal/security` 的注入检测与离线校验逻辑
- 鉴权模型（token → agent → namespace）与租户隔离
- MCP 六个工具的对外契约
- 单二进制结构、SQLite pragma、无外部数据库依赖
- `.mem` 的既有格式（只在 v2 增量字段）

## 11. 依赖顺序（不可并行的地方）

```
① 002 迁移 + domain 类型
      ↓
② store 读写 + 单测（此时行为不变，可先合）
      ↓
③ daemon 端点（双写：旧 atom 路径保留）
      ↓
④ plugin 队列与上报（灰度开关，默认 tools）
      ↓
⑤ retrieval 双入口（此时才允许把 episode lane 打开）
      ↓
⑥ CLI / UI / export / jobs / lifecycle
      ↓
⑦ 文档 + 脚本 + 图
      ↓
⑧ 回填 29 条 provenance → 切默认 → 观察指标
```

可并行：②③ 之间按文件切分（store 与 daemon 不同人）；⑥ 的 CLI 与 UI；⑦ 的文档与脚本。

## 12. 风险与回滚

| 风险 | 处置 |
|---|---|
| 002 迁移影响最热表 `source_events` | 只加列不重建；迁移前禁 prune；提供 `--dry-run` |
| 上游 daemon 未升级、插件先升级 | `capabilities` 协商；旧 daemon 收到未知 `type` 返回 400，插件降级为只发 `message` |
| 采集放大导致宿主卡顿 | 异步队列 + 会话预算 + `ZMEM_CAPTURE=off` 一键关闭 |
| 检索被过程数据拖慢 | §15 三层隔离；失败 atom 不索引；`--episodes` 显式触发 |
| 回填脚本写坏数据 | 幂等（按 `content_hash`）、可重跑、独立事务 |

## 13. 实施进度

### 已完成（迁移 + 领域模型 + 存储读写，纯加法）

- [x] `002_capture.sql`：4 张表（`runs` / `run_steps` / `artifacts` / `capture_stats`）+ `source_events` 4 列 + 索引
- [x] `SchemaVersion` 升到 2，迁移列表追加 002；备份文件名随版本走（测试同步）
- [x] `internal/domain/capture.go`：`RunStatus` / `ClosedBy`（含 `GeneratesRetro`）/ `StepKind` / `StepStatus` / `ArtifactKind` / `Trust.Rank` / `MinTrust`，以及三个 Validate
- [x] `domain.SourceEvent` 增加 `SessionID` / `RunID` / `ParentEventID` / `Bytes`，读写列与扫描同步
- [x] `store/runs.go`：Create / Get / Close（拒绝在 timeout 关闭时携带 retro）/ List
- [x] `store/run_steps.go`：Append（seq 自动分配）/ List（按 `started_at, call_id`）
- [x] `store/artifacts.go`：Insert / Get / Expire（先删行后删文件，并标记 `artifact_expired`）
- [x] `store/capture_stats.go`：按 hook/天的 upsert
- [x] `store/capture_test.go`：schema、run 生命周期、排序、artifact 过期、统计 upsert、事件新字段往返

验证：`go build ./...`、`go vet ./...` 通过；`internal/store` 全绿；全量 `go test ./...` 仅剩 `TestPruneFlags`（既有环境性失败：本机 7717 有真实 daemon）。

### 下一步（M1 剩余）

- [ ] `daemon`：`/v1/events` 接受 `type=tool`；新增 `GET /v1/runs`、`/v1/runs/{id}`、`/v1/artifacts/{id}`
- [ ] `context_handlers.go`：`handleToolError` 改为事件优先
- [ ] `plugin`：`tool.execute.before` 配对 + 成功上报 + 队列分级

### 已完成（过程闭环，真实会话验证）

- [x] run 生命周期：消息事件自动开 run；同一会话下一条消息把上一个 open run 以 `next_prompt` 关闭；`vcs_ref` 从 metadata.project 采样 `branch@sha`
- [x] 事件归属：`source_events.run_id` 回填；工具事件自动生成 `run_steps`（kind/tool/status/attempt/duration/event_id/summary）
- [x] `internal/daemon/runs.go`：`recordCaptureActivity` / `appendCaptureStep` / `eventTime`（优先 occurred_at）
- [x] `store.FindOpenRun`、`store.AttachSourceEventRun`

冒烟输出（临时 home、端口 7793、两条消息 + 三次工具）：

```text
run run_f3cf... status=open      closed_by=          vcs=main@af7aeae goal='now check the runs endpoint'
run run_e8e6... status=abandoned closed_by=next_prompt vcs=main@af7aeae goal='refactor the capture layer so tool results are recorded'
run run_e8e6... steps=3
  [1] tool bash ok    attempt=1 event=fd90... :: bash: go build ./... -> exit 0
  [2] tool bash error attempt=1 event=8552... :: bash: go test ./... -> exit 1: TestPruneFlags unauthorized
  [3] tool bash ok    attempt=1 event=0959... :: bash: go test ./internal/store -> exit 0
```

### 尚未实现（按设计顺序）

- [ ] 失败摘要聚合（`occurrence_count` / `last_seen_at`，不索引）
- [ ] retro 生成（会话级；失败 run 额外一条）
- [ ] 分层 TTL：`source_events` / `run_steps` / `artifacts` 的清理与 artifact GC job
- [ ] 导出规则：artifact 不导出、导入后标记缺失
- [ ] CLI：`zmem runs list|show`、`search --episodes`
- [ ] 检索双入口：episode lane / failures lane（当前过程表不参与 FTS，隔离已成立，缺的是主动召回）
- [ ] 插件队列：批量 flush 与 dropped 指标
- [ ] `permission.ask`、`command.execute.before`、`session_source`、`parent_run_id`
