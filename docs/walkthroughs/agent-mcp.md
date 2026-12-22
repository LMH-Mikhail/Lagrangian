# Phase 3 逐文件代码导读：多工作节点 Agent/Git 同步与通用跨主机 MCP 网关

Phase 3 在保持 Phase 1 核心台账与 Phase 2 集成/知识库稳定的基础上，落地两项核心扩展能力，并配套 CLI 令牌运维工具与跨主机凭据自动识别：

1. **多工作节点 Agent 对话与 Git 提交同步（`components.AgentSource` + `lagrangian-agent`）**：支持 `local_direct`（本机直连）与 `remote_push`（跨机上报）双模式；按工作节点独立维护对话源且以服务端配置为权威；完整保留干净的人机问答正文、重命名标题与紧凑工具标签（脱敏按源可选、默认保留原文），支持会话屏蔽墓碑与恢复；同时支持工作节点上报本地 Git 提交自动归属与 Rebase `patch-id` 归并。
2. **通用跨主机 MCP 网关（`internal/transport/mcp` + `lagrangian-mcp`）**：同时提供内置于 `lagrangian-server` 的 Streamable HTTP / SSE 端点（`/mcp`、`/api/v1/mcp`）与独立 `stdio` 二进制（本机直连或跨机桥接），支持按客户端签发独立 MCP API Token（仅存 SHA-256 哈希、隔离主管理接口、按客户端独立控制只读/读写权限、启停与轮换）。

---

## 1. 数据模型与增量迁移

- `internal/storage/migrations/003_agents_sync.sql`
  - `agent_threads`：按 `(workstation_id, source, external_id)` 唯一索引保存对话元数据（标题、工作区路径、摘要、消息数、脱敏标记、起止/同步时间），外键级联关联 `workstation_nodes`。
  - `evidence_items`：保存结构化证据线索（`summary` / `decision` / `command` / `file_change` / `artifact`），级联关联 `agent_threads`。
  - `task_agent_threads`：任务台账与 Agent 对话的多对多绑定表。
- `internal/storage/migrations/004_workstation_sources.sql`
  - 为 `workstation_nodes` 增加 `mode`（`local_direct` / `remote_push`）；新增 `workstation_agent_sources`，将每个 Codex / Antigravity 对话源归属至具体工作节点。
- `internal/storage/migrations/005_agent_messages_and_ignore.sql`
  - 新增 `agent_messages` 存储完整人机问答正文（`role`、`seq`、`content`、`tool_summary`、`occurred_at`）；为 `agent_threads` 新增 `ignored` 墓碑列，被屏蔽的会话在后续同步时自动跳过不回流。
- `internal/storage/migrations/006_mcp_clients.sql`
  - 新增 `mcp_clients` 表，按客户端保存独立 MCP API Token 的 SHA-256 哈希、前缀（`lgm_...`）、`allow_write`、`enabled` 与最近调用时间。
- `internal/domain/agents_mcp.go`、`internal/domain/models.go`、`internal/storage/agents_mcp.go`
  - 定义并实现工作节点摘要、节点对话源 CRUD、事务化 `UpsertAgentThreadWithEvidence`（含 `ignored` 跳过）、`IgnoreAgentThread` / `RestoreAgentThread`、任务-对话绑定以及 `MCPClient` 完整持久化方法。

## 2. Pluggable AgentSource 适配器与标题/正文清洗

- `internal/components/agentsource/redact.go`
  - 可选凭据脱敏函数 `Redact` / `SanitizeSnippet` 与跨平台默认目录推导 `DefaultCodexDir` / `DefaultAntigravityDir`（零硬编码路径）。
- `internal/components/agentsource/codex/source.go`
  - 实现 `components.AgentSource`：优先从 `session_index.jsonl`（最新 `thread_name`）→ `state_*.sqlite`（`threads.title`）→ 首个非 preamble 用户消息解析真实重命名标题；跳过 `# AGENTS.md instructions` / `<environment_context>` 前导与 `phase == "commentary"` 中间气泡；去重 `event_msg` / `response_item`，输出完整人机问答与紧凑工具摘要。
- `internal/components/agentsource/antigravity/source.go`
  - 实现 `components.AgentSource`：优先从 `annotations/<id>.pbtxt`（`title:"..."`）→ `conversation_summaries.db`（`title`、`workspace_uris`）→ 清洗后的 `USER_INPUT` 解析标题；剥离 `<USER_REQUEST>` / `<ADDITIONAL_METADATA>` 包装；严格按 `type == "USER_INPUT"` 与 `type == "PLANNER_RESPONSE"` 过滤，排除 `type == "GENERIC"` 的原始工具 stdout 日志。

## 3. 核心编排、工作节点代理与 CLI 令牌管理

- `internal/core/agents_sync.go` & `internal/core/service.go`
  - `CreateWorkstation`：新建 `local_direct` / `remote_push` 节点初始均包含 0 个对话源；`UpdateWorkstationSource` 使用 `BaseDir *string` 支持局部 `PATCH` 保留已有目录或显式传空重置。
  - `IngestWorkstationSync`：注册/续期工作节点心跳，执行服务端权威源配置优先级（仅首次注册或 `override_sources=true` 写入初始源），按源决定是否脱敏，落盘完整问答与证据；对上报的本地 Git 提交先按 `patch-id` 执行 Rebase 归并，再将符合 `git.author_aliases` 的新提交自动归属至匹配分支任务（`source = "agent_push"`）。
  - `AuthenticateMCPToken` 与 `List/Create/Update/Rotate/DeleteMCPClient`：实现独立 MCP 客户端令牌签发、哈希校验、按客户端读写范围收窄（受全局 `allow_write` 上限约束）与停用/轮换立即失效。
  - `VerifyToken` 支持 2 秒 TTL 缓存与不匹配即时重载，配合 CLI `token set` 热生效。
- `internal/agentclient/runner.go` & `cmd/lagrangian-agent/main.go`
  - 零 CGO 纯 Go 跨平台同步代理：默认执行一次推送后退出（传入 `--interval` 时进入周期循环）；同步前先拉取服务端最新节点源配置（除非指定 `--override-sources`）；支持 `--sources`、按源独立目录/名称/脱敏/上限参数、15 条分批推送、`--repos` 本地 Git 提交与 `patch-id` 采集以及分源终端日志。
- `internal/cli/token.go`、`cmd/lagrangian-server/main.go`、`internal/platform/secrets/keychain_darwin.go`
  - 新增 `lagrangian-server token show` 与 `lagrangian-server token set [--generate]`（强口令校验）；macOS `secrets.Open` 自动识别已有 `vault.json`，避免无头 SSH 重启时 Keychain/文件库错配。

## 4. 通用跨主机 MCP 网关

- `internal/transport/mcp/server.go`
  - 实现 JSON-RPC 2.0 MCP 协议（`initialize`、`notifications/initialized`、`ping`、`tools/list`、`tools/call`、`resources/list`、`resources/read`），支持通过请求上下文传入按客户端计算的 `allowWrite`。
  - **只读工具（7 个）**：`lagrangian_orbit_snapshot`、`lagrangian_list_tasks`、`lagrangian_get_task`、`lagrangian_list_knowledge_bases`、`lagrangian_search_knowledge`、`lagrangian_read_knowledge_doc`、`lagrangian_list_agent_threads`。
  - **写操作工具（5 个，需全局与客户端均开启 `allow_write`）**：`lagrangian_create_task`、`lagrangian_update_task`、`lagrangian_add_progress`、`lagrangian_save_knowledge_doc`、`lagrangian_link_agent_thread`。
  - 同时提供 `ServeHTTP`（Streamable HTTP + SSE，挂载 `/mcp` 与 `/api/v1/mcp`）、`ServeStdio`（本机直连）与 `ServeStdioProxy`（本地 stdio 桥接远端 `/mcp`）。
- `cmd/lagrangian-mcp/main.go`
  - 独立 `stdio` 入口：传入 `--server` 时走跨主机代理模式，未传时直连本机数据目录；日志全部写往 `stderr`。

## 5. HTTP API 与 Vue 3 前端界面

- `internal/transport/httpapi/agents_mcp.go` & `internal/transport/httpapi/server.go`
  - 提供工作节点、单节点源、对话列表/详情/屏蔽/恢复、任务-对话绑定、`/api/v1/mcp/tools`、`/api/v1/mcp/clients` CRUD/轮换以及使用 `mcpAuth` 鉴权的 `/mcp` 与 `/api/v1/mcp` 端点。
- `frontend/src/views/AgentsView.vue`
  - 「Agent 对话」页签：默认展示 Markdown 渲染的完整人机问答正文与工具标签，支持对话内关键词过滤、摘要与证据切换、任务绑定解绑、「移除并屏蔽会话」及「查看已屏蔽会话 / 恢复显示」。
- `frontend/src/views/TasksView.vue`
  - 任务详情新增「关联 Agent 对话」卡片与解绑操作。
- `frontend/src/views/SettingsView.vue` & `frontend/src/utils/autoDismiss.ts`
  - 「Agent 对话同步」改为以工作节点为主轴的主从视图（按节点增删改查源、仅在 `local_direct` 节点展示本机扫描按钮）。
  - 「通用 MCP 网关」提供启停/传输/`allow_write` 开关、「客户端独立 API Token」签发与全生命周期管理、工具白名单及兼容 HTTP 局域网环境的剪贴板一键复制（自动代入新签发客户端 Token）。
  - 全站成功/错误提示统一支持 3 秒自动消失。

## 6. 自动化测试覆盖

- `internal/transport/httpapi/agents_mcp_test.go`、`internal/agentclient/runner_test.go`、`internal/components/agentsource/source_test.go`、`internal/cli/token_test.go`
  - 覆盖本机与跨机 Agent 同步、重命名标题与噪声过滤、服务端权威配置优先级、屏蔽墓碑与恢复、跨机 Git 新提交自动归属与 Rebase `patch-id` 归并、对话源局部 `PATCH` 保留目录、MCP HTTP/SSE/`stdio` 只读/读写/停用守卫、独立客户端 Token 隔离/轮换/停用以及 CLI Token 管理校验。
