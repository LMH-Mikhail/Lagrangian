# Phase 4 逐文件代码导读：统一多 LLM 路由、可配置报告引擎与多企微机器人 + Outbox

Phase 4 在保持 Phase 1–3 核心内核、工作节点同步与 MCP 网关稳定的基础上，落地三大自动化与智能化能力：

1. **统一多 LLM 路由（`components.LLMProvider` + `internal/core/llm.go`）**：支持 `openai_compat`（OpenAI 兼容接口）、`ollama`（本地/远端 Ollama）与 `cli_command`（本地 CLI 命令模板）三类驱动；按场景（`report` / `bot` / `digest` / `knowledge_qa`）配置主备模型，支持热切换与主模型异常自动降级。
2. **可配置数据源与模板的报告引擎（`internal/core/reports.go`）**：按周期（日报/周报/自定义）自由组合五大证据数据源（任务进展、Git 提交、外部工单与 MR、Agent 对话线索、知识库文档更新），支持自定义 Markdown 模板、可选 LLM 合成与事实核验（核对工单号、提交哈希与任务标题是否真实存在于证据集中），无模型时自动退化为确定性模板直出。
3. **多机器人实例、职责路由与 Outbox 断线补发（`internal/components/bot` + `internal/core/bots.go`）**：原生纯 Go 支持 4 类通道驱动——`wecom_aibot`（企微智能机器人 WebSocket 长连接，无需公网 IP，双向私聊问答 + 主动推送）、`wecom_webhook`（企微群机器人 Webhook）、`wecom_app`（企微自建应用 API）与 `generic_webhook`（通用 Webhook）。多机器人按职责标签（`inspection` / `task_entry` / `digest` / `report` / `all`）严格隔离互不干扰；内置 5 段标准 Cron 调度器与持久化 Outbox 队列（`dedupe_key` 去重 + 指数退避断线补发）。

---

## 1. 数据模型与增量迁移

- `internal/storage/migrations/007_phase4_llm_reports_bots.sql`
  - `llm_profiles` / `llm_routes`：模型实例元数据（凭据仅存 `secret_ref`，明文写入 `secrets.Store`）与四场景主备路由表。
  - `report_configs` / `report_snapshots`：报告模板配置（周期、数据源组合、自定义 Markdown 模板、LLM 绑定、事实核验开关、Cron 与自动推送职责）与历史快照（含证据摘要 `evidence_json` 与事实核验结果 `fact_check_json`）。
  - `bot_instances` / `bot_routes` / `outbox_messages`：多机器人实例配置与心跳、职责/定时路由规则，以及带唯一 `dedupe_key` 索引与重试状态机（`pending` / `sent` / `failed` / `dead`）的 Outbox 断线补发表。
- `internal/domain/llm_reports_bots.go` & `internal/storage/llm_reports_bots.go`
  - 完整领域模型与纯 Go SQLite CRUD、幂等 `EnqueueOutboxMessage`、到期队列查询 `ListDueOutboxMessages` 与状态流转。

## 2. Pluggable 适配器层

- `internal/components/llm/providers.go`
  - `openai_compat`：调用 `/v1/chat/completions`（自动补全路径与 Bearer 鉴权）。
  - `ollama`：调用 `/api/chat`（默认 `http://127.0.0.1:11434`，支持无密钥本地推理）。
  - `cli_command`：支持引号安全的命令模板分词、`{{prompt}}` / `{{model}}` 占位符替换或 `stdin` 管道输入及超时控制。
- `internal/components/bot/channels.go`
  - `wecom_webhook`、`wecom_app`、`generic_webhook`：UTF-8 安全按 3800 字节自动分片投递 Markdown。
  - `wecom_aibot` + `AIBotHub`：基于纯 Go `gorilla/websocket` 维护多机器人并发长连接，完成 `aibot_subscribe` 认证、30 秒 `ping` 保活、入站 `aibot_msg_callback` → `aibot_respond_msg` 流式回复、出站 `aibot_send_msg` 主动推送与指数退避自动重连。

## 3. 核心编排与后台调度

- `internal/core/llm.go`
  - `GenerateWithLLM` 按「显式指定 → 场景主模型 → 场景备选模型」顺序热路由，失败自动记录 `last_error` 并切换至备选模型。
- `internal/core/reports.go`
  - `GenerateReport` 采集周期内真实数据证据、填充模板并调用 LLM 合成（通过 `stripOuterMarkdownFence` 自动剥离整篇正文外层的 ```` ```markdown ```` 围栏；显式指定或场景路由模型全部失败时标记快照 `status = "fallback"` 并无损回退确定性模板），执行 `verifyReportFacts` 事实核验后落盘快照并支持按职责推送至 Outbox。
- `internal/core/bots.go` & `cmd/lagrangian-server/main.go`
  - `StartBackgroundWorkers` 在服务端启动时拉起三大后台任务：Outbox 每 10 秒断线补发、每 30 秒 5 段标准 Cron 调度（按分钟槽位防重），以及 `AIBotHub` 动态长连接同步。
  - `buildInspectionMarkdown` 除汇总本地阻塞任务与跟进记录外，还主动限时轮询所有启用的远端 Jira（自动过滤本地 `paused` 搁置工单）与 GitLab / GitHub 开放 MR/PR。
  - `HandleBotInbound` 实现按机器人职责严格隔离的入站指令引擎（`/tasks`、`/new`、`/progress`、`/inspect`、`/report` 及基于动态 Tool Calling 的多轮对话代理）。
- `internal/core/agents_sync.go`（`liveComponentStatuses`）
  - 将 `LLM 模型路由`、`多机器人通道` 及各机器人实例实时健康状态接入星轨外轨（Ring 3）与组件状态接口。

## 4. HTTP API 与 Vue 3 前端界面

- `internal/transport/httpapi/llm_reports_bots.go` & `server.go`
  - 新增 `/api/v1/llm/*`、`/api/v1/reports/*`、`/api/v1/bots/*`（含 `/bots/{id}/inbound` 交互指令接口与 `/bots/outbox/*` 队列运维接口）。
- `frontend/src/views/ReportsView.vue` & `frontend/src/App.vue`
  - 顶栏新增「工作报告」页签，支持报告模板创建/就地编辑/删除、日期区间一键生成、Markdown 预览、事实核验标记与告警明细、复制与指定机器人/按职责推送。
- `frontend/src/components/LLMReportBotSettingsPanel.vue` & `frontend/src/views/SettingsView.vue`
  - 正式激活「LLM 模型路由」（多模型 Profile 增删改测、四场景主备热切换）与「多机器人通道」（多实例增删改测，含 `wecom_app` `touser` 配置、定时路由与手动触发、Outbox 队列查看与重发、交互指令模拟器）。

## 5. 自动化测试覆盖

- `internal/transport/httpapi/llm_reports_bots_test.go`（`TestPhase4_LLMRouter_ReportEngine_MultiBotOutbox`）
  - 验证三类 LLM 驱动（`openai_compat` / `ollama` / `cli_command`）、外层 ```` ```markdown ```` 围栏剥离、主模型故障自动降级与全故障 `status="fallback"` 标记、报告引擎多数据源采集与事实核验拦截编造工单号、双机器人职责隔离不串投、Outbox 断线失败暂存与恢复补发、入站指令职责权限拦截、远端 Jira（含本地搁置过滤）与 GitLab 开放 MR 实时巡检、`wecom_aibot` WebSocket 长连接双向收发，以及 5 段 Cron 表达式校验与匹配。
