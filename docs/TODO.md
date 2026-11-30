# zmem 待办事项（2026-11-30）

基于 ANALYSIS.zh-CN.md 16 项 + V5.1 实施后审计 + UI 优化清单，剩余 7 项待办。

## P0 — 语义检索（最大缺口）

| # | 项目 | 模块 | 文件 | 工作量 | 说明 |
|---|---|---|---|---|---|
| 1 | embedding 语义检索 | retrieval + store | `retrieval/fusion.go`（加 RRF 第三路）、新建 `retrieval/embedding.go`、`store/migrate.go`（atom_embeddings 已预留） | ~2 天 | ANALYSIS P0-1 唯一未完成项。需选型：本地（onnx/sbert）vs 远程 API。做完即达「与 mem0/Letta 同一水平线」 |

## Bug — 已知未修复

| # | 项目 | 模块 | 文件 | 工作量 | 说明 |
|---|---|---|---|---|---|
| 2 | run sweeper bug | daemon + store | `daemon/run_sweeper.go:151`（调用方）、`store/runs.go:116`（校验） | ~1h | `closed_by=timeout` 携带 retro 被校验拒绝，日志每 10 分钟刷一轮。修复：sweeper 超时关闭时不传 summaryAtom 或改校验规则 |
| 3 | 子 agent 模型幽灵配置 | llm | `llm/opencode.go:16,21,45` | ~30min | `volcengine-coding-plan/deepseek-v4-1-flash-261017` 不存在导致 OpenCode 后台代理不可用。修复 OpenCode config 或删除该 provider |

## P2 — 产品功能

| # | 项目 | 模块 | 文件 | 工作量 | 说明 |
|---|---|---|---|---|---|
| 4 | Inspector UI 双向编辑 | ui + daemon | `ui/assets/app.js`（编辑操作）、`daemon/ui.go`（写路径代理） | ~1 天 | operator 身份下恢复/过期/软删除/确认/标注。效果图见 `docs/ui-mock/pending-ui.html` |
| 5 | 导出增量 manifest | export | `export/export.go` + `import.go` | ~2h | .mem 归档加增量支持（只导出上次备份后的变更） |
| 6 | 多模态（图片理解） | pipeline + llm | `pipeline/admission.go`、`llm/extractor.go` | ~3 天 | 图片上传 → 提取 → 记忆。需多模态 LLM（GPT-4V / Claude Vision） |
| 7 | 提取/注入可观测 UI | ui + daemon | `ui/assets/app.js`（面板）、`daemon/handlers.go`（暴露 trace 统计） | ~半天 | 提取成功/失败/丢弃/注入命中率面板。效果图见 `docs/ui-mock/pending-ui.html` |

## UI 优化遗留（优先级低于上述 7 项）

- Memories 页时间分组（今天/本周/更早）
- Graph 侧栏信息面板（点击节点显示实体详情）
- Runs 页产出记忆区块（run → atoms 关联显示）
- Runs 页瀑布时间线（步骤按耗时渲染横条）
- 键盘导航（j/k/Esc）
- Inspector 截图全面更新（当前仅 Overview 是 V5.1 版）

## 新电脑部署速查

```powershell
# 1. 克隆代码
git clone https://github.com/zudohy/zmem D:\memory-stack\zmem

# 2. 构建二进制
cd D:\memory-stack\zmem; go build -o dist\zmem.exe ./cmd/zmem

# 3. 初始化
zmem --home C:\Users\<用户名>\.zmem init

# 4. 导入记忆备份（从 Releases 下载）
zmem --home C:\Users\<用户名>\.zmem import zmem-backup-20261130.mem

# 5. 启动
zmem --home C:\Users\<用户名>\.zmem daemon start
zmem --home C:\Users\<用户名>\.zmem ui

# 6. 配置 OpenCode 插件路径
# 在 opencode.json 中添加 "plugins": ["D:/memory-stack/zmem/plugin"]
```

备份上传：`zmem export backup.mem` → GitHub Releases → `gh release create backup-<date> backup.mem`
