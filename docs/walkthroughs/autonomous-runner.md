# Phase 4.5 Walkthrough: 7×24 自主执行编排（Autonomous Task Runner）

## 1. 交付目标与范围

Phase 4.5 在 Lagrangian 既有任务台账、多机节点、多 LLM 路由与企微机器人闭环之上，新增全天候 7×24 自主执行编排能力，核心解决**无人工盯守场景下的工作质量保障与防目标偏离**问题。

主要能力：
1. **双模式执行引擎**：
   - `local_runner`：`lagrangian-server` 在本机直接创建隔离 `git worktree` 并调用已注册的 CLI Coding Agent。
   - `remote_worker`：各开发机运行 `lagrangian-agent --worker` 主动轮询认领服务端派发给该工作节点的任务，在开发机本地隔离 `git worktree` 中执行并回传阶段日志、Diff 统计与提交哈希。
2. **全天候 7×24 弹性调度**：
   - 支持 `immediate`（全天候立即执行）、`window`（自定义时间窗口，如 `23:00-07:00` 或任意空闲时段）、`scheduled`（指定 RFC3339 时刻）。
3. **统一可组合阶段式引擎 + 6 套可个性化定制的标准内置模板**：
   - `design`（需求设计，只读零改动强校验）
   - `feature`（需求开发，Worktree + 范围守卫 + 命令门禁 + 独立审校）
   - `bugfix`（缺陷修复，TDD 先失败复现 -> 最小改动 -> 门禁验证与有限自动修复）
   - `port_adapt`（跨产品复用/迁移，支持参考 commit/文档/对话锚点）
   - `test_qa`（测试补全/回归，严格路径白名单，零业务代码改动）
   - `review_audit`（代码审查/风险排查，只读零改动 + 文件行号结论）
   - 全部 6 套内置模板均持久化在 SQLite `workflow_templates` 中，支持用户在 Web 端按需个性化调整、新建自定义模板，以及一键恢复内置默认配置。
4. **交付红线与失败现场保留**：
   - 保守默认 `local_branch_only`（仅提交到本地隔离 `ai/<run-id>` 分支，不自动推送）；按任务/模板可选 `auto_push_branch` / `auto_create_draft_mr`。
   - 硬红线：禁止向受保护分支（`main`/`master`/`develop`/`prod`/`release/*`/`hotfix/*`）提交或推送，禁止自动 Merge。
   - 失败或超时时自动保留隔离 Worktree 与分支现场供人工接管，Web 端提供一键 `清理 Worktree` 操作。
5. **显式入队优先 + 隐藏规则自动拾取**：
   - 前端仅开放显式入队（Web 表单与企微机器人指令 `自主执行 <任务关键词> [模板]`）。
   - 后端完整实现并单测 `auto_pickup_rules` 标签规则自动拾取引擎，默认受 `components.runner.enable_auto_pickup: false` 开关保护（未开启时 API 返回 `403 feature_disabled`），不在前端对外开放。

## 2. 核心文件清单

| 层级 | 文件 | 职责 |
|---|---|---|
| 设计规范 | `DESIGN.md` | 第 9 节完整记录 Phase 4.5 架构、数据模型、门禁流水线与 API |
| 配置与迁移 | `internal/config/config.go`, `internal/storage/migrations/008_autonomous_runner.sql` | `RunnerConfig`（含 `enable_auto_pickup` 默认 `false`）与 5 张核心表 |
| 领域与存储 | `internal/domain/runner.go`, `internal/storage/runner.go`, `internal/storage/sqlite.go` | 6 套默认内置模板自动初始化与全量 CRUD |
| 共享执行引擎 | `internal/runner/executor.go`, `custom_steps.go`, `cli_process.go`, `scope_guard.go`, `decision.go` | 8 阶段流水线、隔离 `git worktree`、只读/白名单/Diff 守卫、TDD 复现、命令门禁有限自修复与受保护分支校验 |
| 核心编排 | `internal/core/runner_service.go`, `internal/core/bots.go`, `internal/core/service.go` | 显式入队、5 秒本地调度轮询、独立 LLM 审校、任务进展/提交回写、Outbox 推送、机器人 `/run` 指令、隐藏自动拾取 |
| HTTP API | `internal/transport/httpapi/runner.go`, `internal/transport/httpapi/server.go` | 模板/执行器/队列/认领回传/清理/隐藏拾取接口及 `403` 映射 |
| 远端工作节点 | `internal/agentclient/worker.go`, `cmd/lagrangian-agent/main.go` | `lagrangian-agent --worker` 轮询认领、复用共享引擎执行并回传结果 |
| 前端界面 | `frontend/src/views/RunnerView.vue`, `frontend/src/components/RunnerSettingsPanel.vue`, `frontend/src/views/SettingsView.vue`, `frontend/src/api/client.ts`, `frontend/src/types/models.ts`, `frontend/src/App.vue` | 顶部「自主执行」页签（执行队列与显式入队 / 6 套可定制模板）+「配置与组件 → 自主执行引擎」（全局参数与双模式执行器管理） |
| 自动化测试 | `internal/transport/httpapi/runner_test.go` | 端到端覆盖模板定制恢复、只读拦截、Bugfix TDD 自修复、白名单拦截、远端 Worker 认领、受保护分支、时间窗口与隐藏开关 |

## 3. 验证结果

- `go test -race ./internal/...`：全量后端单测与 Phase 4.5 端到端测试通过（含真实 Git 仓库与隔离 Worktree 实测）。
- `cd frontend && npx vue-tsc --noEmit`：Vue 3 TypeScript 零错误通过。
- `make build` 与多平台零 CGO 交叉编译（`linux/amd64`、`linux/arm64`、`windows/amd64`）：全部编译通过。
