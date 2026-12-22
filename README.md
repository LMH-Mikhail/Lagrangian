# <img src="Logo.svg" alt="Lagrangian Logo" width="36" height="36" align="absmiddle" /> Lagrangian

**Lagrangian** 是一个基于 **Go + Vue 3 + TypeScript** 的通用个人工程工作台，采用“稳定内核（L1）+ 可插拔组件（L2）+ 外部化配置（L3）+ 外部扩展（L4）”四层解耦架构，与特定公司、项目、硬件设备和操作系统完全解耦。

> 仓库中**不包含任何个人数据、账号别名或公司配置**。任何用户在克隆源码或安装发行包后，首次启动均通过终端分步向导 `lagrangian-server init` 完成初始化即可使用（不暴露无鉴权的网页初始化入口）。完整分阶段设计文档见根目录 [DESIGN.md](DESIGN.md)，分层开发约束见 [AGENTS.md](AGENTS.md) 与 [docs/architecture.md](docs/architecture.md)。

---

## 核心特性

1. **设备无关与纯 Go 零 CGO 单二进制**：
   - **常驻节点**：将 **Linux（`amd64`/`arm64` 单二进制、`systemd`、Docker、无头 AES-256-GCM 加密凭据库）**作为一等运行环境，同时完整支持 macOS（Keychain）与 Windows。
   - **工作节点**：通过 `lagrangian-agent` 支持任意 1 到多台 macOS / Windows / Linux 工作机接入。
   - **零 CGO 嵌入部署**：Go 后端（`cmd/` + `internal/`）与 Vue 3 + TypeScript 前端（`frontend/`）独立组织；基于 `modernc.org/sqlite`（30 份内嵌迁移 `001~030`），构建时通过 `go:embed` 打入单个零 CGO 二进制，支持一键交叉编译 Linux / macOS / Windows。
2. **星轨总览与任务台账协同**：
   - 提供基于拉格朗日星轨隐喻的 **星轨总览** 与高密度 **任务台账**（实时全景态、确定性子任务清单、进展记录/折叠、附件上传与 Markdown 弹窗预览、多分支绑定、提交追溯与 `git patch-id` Rebase 自动归并）。
   - 支持 **自动关联与语义归类双循环**：自动发现本人近期特性分支、未合并与近期已合并 MR（兼容合入删源分支场景并直接通过 MR 提交列表回填提交）、跨仓同名分支扩展、Agent 对话与外部执行记录归类，以及每日多时间点 AI 进展提炼。
3. **多源项目管理与内置代码浏览**：
   - 统一接入服务器本地、跨机工作节点与远端 GitLab / GitHub 仓库，支持远端分支分页、排序、模糊搜索及内置「代码浏览」（懒加载目录树、带行号源码阅读、Markdown/图片预览）。
4. **通用多知识库、外部 Wiki 与 MCP 网关**：
   - 支持本地可编辑目录 + 远端 Git（`GIT_ASKPASS`）只读镜像 + 外部 Wiki 空间同步（如 Confluence，CQL 在线检索 + 双格式 Markdown/Storage XHTML 乐观锁与宏保护回写）、SQLite FTS5 全文检索、知识图谱、Mermaid 全屏灯箱。
   - 同步 Codex / Antigravity 对话索引与结构化证据；提供通用跨主机 MCP 网关（Streamable HTTP/SSE + `lagrangian-mcp` stdio），覆盖 **30 个**读写工具（星轨、任务、子任务、进展、附件、知识库、外部 Wiki、知识库契约工作流模板渲染与下发）。
5. **自主执行引擎 V2、契约模板与外部编排双向闭环**：
   - 支持知识库只读契约模板单向同步、可视化工作流 DAG 编辑器（`per_step` / `single_session`）、Worktree 隔离、步骤级环境锁、CPU 活跃感知看门狗、主备执行器 Failover、断点重试、人机待决策挂起（`[[NEED_DECISION]]`）、运行中实时干预（Steer）、立即/预约/时间窗口/Cron 四模式契约下发与链式依赖。
   - 支持可插拔外部编排平台（`AgentOrchestrator`）执行记录回流与**机器人双向反馈闭环**（受阻/失败/待验收自动推送至 IM 机器人，在机器人中快捷或自然语言回复即可回写评论并按需唤醒续跑）。
6. **多 LLM 路由、周期精准报告引擎与机器人「对话即操作」**：
   - 统一多模型路由（OpenAI 兼容 / Ollama / CLI 模型工具），报告模板统一管理统计周期、数据源、排除项、事实核验与定时计划，与机器人订阅推送正交解耦。
   - 机器人动态工具集按已启用组件与权限自动装配，覆盖 9 大模块，支持 8 轮工具调用、两阶段高风险确认（`C#`）及禁传明文密钥护栏。

---

## 项目架构图

### 1. 四层解耦总体架构（L1–L4）

```mermaid
flowchart TB
    subgraph Entry["接入与交互层"]
        WebUI["Web SPA (Vue 3 + TypeScript, go:embed)"]
        MCPClient["外部 AI Agent (MCP HTTP/SSE / lagrangian-mcp stdio)"]
        BotIM["IM 机器人通道 (长连接 / Webhook / 自建应用)"]
        RemoteAgent["跨机工作节点 (lagrangian-agent)"]
    end

    subgraph Transport["传输与鉴权层 (internal/transport)"]
        HTTPAPI["HTTP REST API (202 路由 + Bearer Token 鉴权)"]
        MCPGW["MCP 协议网关 (30 工具 + 读写门控)"]
    end

    subgraph L1["L1 平台内核 (零个人/厂商硬编码)"]
        CoreSvc["Core 用例编排 (internal/core)<br/>任务台账 / 星轨 / 进展提炼 / 报告 / 机器人代理 / 调度器"]
        AutoEngine["自动关联与语义归类<br/>AutoLink + AutoTriage + LiveState"]
        RunnerEngine["自主执行引擎 V2 (internal/runner)<br/>DAG 执行 / Worktree 隔离 / 环境锁 / 看门狗 / 产物暂存"]
        GitOps["Safe Git 操作封装 (internal/gitops)"]
    end

    subgraph L2["L2 可插拔组件适配层 (internal/components · 由 internal/app 注册装配)"]
        C_Code["CodeHost (GitLab / GitHub)"]
        C_Issue["IssueTracker (Jira)"]
        C_KB["KnowledgeSource (Local / Remote Git)"]
        C_Wiki["WikiProvider (Confluence)"]
        C_Agent["AgentSource (Codex / Antigravity)"]
        C_LLM["LLMProvider (OpenAI Compat / Ollama / CLI)"]
        C_Bot["BotChannel (IM 长连接 / Webhook)"]
        C_Orch["AgentOrchestrator (Multica 等)"]
    end

    subgraph Storage["持久化与跨平台基础层"]
        SQLite["SQLite (modernc.org/sqlite 零 CGO)<br/>30 份内嵌迁移 + FTS5 全文索引"]
        Secrets["跨平台凭据库 (internal/platform/secrets)<br/>macOS Keychain / Linux AES-256-GCM / Windows"]
        FS["隔离文件目录<br/>attachments / kb-mirrors / run-artifacts"]
    end

    subgraph L3L4["L3 运行时配置 & L4 外部扩展"]
        L3["L3 策略与配置<br/>config.yaml / SQLite 配置表 / 报告模板 / 推送规则"]
        L4["L4 外部真源与扩展<br/>知识库 Workflows 契约模板 / 外部 Runner / MCP 扩展"]
    end

    WebUI --> HTTPAPI
    RemoteAgent --> HTTPAPI
    MCPClient --> MCPGW
    BotIM <--> C_Bot

    HTTPAPI --> CoreSvc
    MCPGW --> CoreSvc
    C_Bot <--> CoreSvc

    CoreSvc <--> AutoEngine
    CoreSvc <--> RunnerEngine
    CoreSvc --> GitOps
    RunnerEngine --> GitOps

    CoreSvc --> C_Code & C_Issue & C_KB & C_Wiki & C_Agent & C_LLM & C_Orch
    AutoEngine --> C_Code & C_Issue & C_LLM & C_Orch

    CoreSvc --> SQLite & Secrets & FS
    L3 -.注入规则与参数.-> CoreSvc
    L4 -.单向同步契约/外部执行.-> CoreSvc
```

---

## 功能设计图

### 2. 九大核心模块与端到端业务闭环

```mermaid
flowchart LR
    subgraph Inputs["多源工程信号输入"]
        InGit["本地 & 远端代码仓<br/>(分支 / 提交 / MR·PR)"]
        InIssue["外部工单系统<br/>(指派工单 / 状态)"]
        InChat["AI 编码对话<br/>(Codex / Antigravity)"]
        InKB["多源知识库 & Wiki<br/>(文档 / 契约模板)"]
        InExt["外部编排执行<br/>(Multica 等)"]
    end

    subgraph Hub["Lagrangian 核心工作台"]
        Orbit["星轨总览<br/>分层态势 / 风险雷达"]
        Tasks["任务台账<br/>实时全景态 / 确定性子任务<br/>进展与证据附件 / Rebase 归并"]
        Repos["项目与代码<br/>多源仓聚合 / 内置代码浏览<br/>两阶段分支操作"]
        Issues["工单跟踪<br/>本地跟进态 / 一键关联同步"]
        Knowledge["知识库中心<br/>FTS5 检索 / 图谱 / Wiki 回写"]
        Agents["AI 对话索引<br/>脱敏检索 / 自动归类"]
        Runner["自主执行中心<br/>DAG 编排 / 契约四模式调度<br/>指标看板 / 外部执行回流"]
    end

    subgraph Outputs["自动化产出与双向触达"]
        Reports["工作报告引擎<br/>周期证据聚合 / 事实核验<br/>历史快照存档"]
        Bot["IM 聊天机器人<br/>例行巡检 / 报告订阅推送<br/>8 轮 Tool Calling 对话操作<br/>外部任务双向反馈续跑"]
        MCPOut["MCP 网关<br/>供外部 AI 读写台账与知识库"]
    end

    InGit --> Repos --> Tasks
    InIssue --> Issues --> Tasks
    InChat --> Agents --> Tasks
    InKB --> Knowledge
    InKB -.同步 Verified 模板.-> Runner
    InExt --> Runner --> Tasks

    Tasks <--> Orbit
    Tasks --> Reports
    Knowledge --> Reports
    Runner --> Reports
    Reports -.定时触发且核验通过.-> Bot
    Runner <-->|待决策挂起 & 外部受阻反馈| Bot
    Tasks <--> Bot
    Tasks <--> MCPOut
    Knowledge <--> MCPOut
```

---

## 核心方法实现图

### 3A. 自主执行引擎 V2 核心执行流（`CreateAutoRunFromTemplate` → `dispatchLocalAutoRuns` → `runner.Execute`）

```mermaid
flowchart TD
    Req["契约/表单发起<br/>CreateAutoRunFromTemplate / EnqueueAutoRun"] --> Mode{"调度模式<br/>schedule_mode"}
    Mode -- "cron" --> SaveCron["CreateAutoRunSchedule<br/>写入 auto_run_schedules（不立即入队）"]
    SaveCron -.Cron 到点 TriggerAutoRunSchedule.-> Queue
    Mode -- "immediate / scheduled / window" --> Queue["写入 auto_runs (status=queued)"]

    Queue --> Tick["5s 调度循环 dispatchLocalAutoRuns<br/>检查 scheduled_at / time_window / depends_on / 并发上限"]
    Tick --> Claim["认领运行 & 解析主备执行器链<br/>buildRunnerCandidateChain"]
    Claim --> Prep["工作区准备 (internal/runner/workspace.go)<br/>readonly 只读 或 worktree 隔离分支 + run-artifacts 目录"]

    Prep --> ExecMode{"步骤执行模式"}
    ExecMode -- "fixed stages" --> Fixed["runner.Execute<br/>固定阶段管道"]
    ExecMode -- "per_step" --> DAG["executeCustomSteps<br/>DAG 拓扑遍历 + 步骤级环境锁 + session_mode 隔离"]
    ExecMode -- "single_session" --> Single["executeCustomSingleSession<br/>单会话分段续跑 + 断点转录注入"]

    Fixed & DAG & Single --> CLI["runCLIProcessOnce<br/>Setpgid 进程组 + JSONL 事件流 + CPU 活跃感知看门狗 + Steer 干预"]

    CLI --> DecCheck{"输出含 [[NEED_DECISION]]<br/>或语义待确认?"}
    DecCheck -- "是" --> WaitInput["挂起 waiting_input<br/>写 auto_run_decisions 并推送机器人"]
    WaitInput -.用户回复 AnswerAutoRunDecision.-> Queue

    DecCheck -- "否" --> Guard["门禁核验<br/>evaluateScopeGuard (路径/Diff 上限) + verify_commands"]
    Guard -- "失败且未达上限" --> LoopFix["边路由回退 / 自动修复轮次 / Failover 切换备用 Runner"]
    LoopFix --> CLI

    Guard -- "通过 / 终止" --> Finalize["finalizeAutoRun<br/>回写任务进展与分支提交 / 归档产物 / 释放环境锁 / 推送结果"]
```

### 3B. 自动关联与语义归类双循环实现流（`RunAutoLinkCycle` + `RunAutoTriageCycle`）

```mermaid
sequenceDiagram
    participant Sched as 后台定时循环 (bots.go)
    participant Link as AutoLink (auto_link.go)
    participant Triage as AutoTriage (auto_triage.go)
    participant Host as CodeHost / IssueTracker / Orchestrator
    participant LLM as LLM 路由 (digest)
    participant Store as SQLite Store

    Sched->>Link: RunAutoLinkCycle()
    Link->>Host: Loop 3: 按任务 AutoScope 拉取指派工单
    Link->>Store: Loop 1: 回填 AutoRun 产出的工单与分支
    Link->>Host: Loop 2/4: 跨仓同名特性分支 & 真实工单号分支发现
    Link->>Host: 同步远端工单/MR 状态 (syncTaskRemoteLinks)
    Link->>Host: Loop 5: 回填分支与已合并删分支 MR 提交 (syncTaskRemoteCommits)
    Link->>Host: Loop 6: SyncExternalRuns() 拉取外部编排执行
    Link->>Store: 更新任务关联 + 确定性子任务 (SyncTaskDeterministicSubtasks)

    Sched->>Triage: RunAutoTriageCycle()
    Triage->>Store: 收集未归类对话(7d) & 未关联外部执行(14d)
    Triage->>Host: collectOrphanCodeActivities()<br/>本人 opened + 近14天 merged MR & 近14天本人特性分支
    Triage->>Store: 命中真实工单号的分支/MR 直接确定性绑定
    Triage->>LLM: classifyCandidatesWithLLM()<br/>输出 link_existing / create_deliverable / route_support_bucket / ignore_noise
    Note over Triage: 已合并 MR 若源分支已删仅挂 merge_request<br/>且不归属活跃任务时忽略，不新建进行中任务
    Triage->>Store: 写入绑定与关联，并触发 autoLinkTask 补齐提交
    Triage->>Store: RefreshTaskLiveState() 刷新实时全景态(带指纹防抖)
```

### 3C. 机器人动态 Tool Calling 与外部编排双向反馈时序图

```mermaid
sequenceDiagram
    participant Orch as 外部编排平台 (如 Multica)
    participant Sync as SyncExternalRuns (external_runs.go)
    participant Outbox as Bot Outbox (bots.go)
    participant User as 用户 (IM 聊天窗口)
    participant Bot as HandleBotInbound & BotAgent (bot_agent.go)

    Orch-->>Sync: 同步任务进入 blocked / failed / in_review
    Sync->>Outbox: 比对状态迁移 + 2h 新鲜度过滤 + dedupeKey 去重入队
    Outbox->>User: 推送结构化反馈卡片（附工单链接、摘要与快捷回复提示）

    alt 零延迟快捷回复（回复 KEY：内容 / /reply KEY 内容）
        User->>Bot: 回复 PROJ-101：按标准命令重跑
        Bot->>Orch: ReplyExternalRun() → POST /comments (含 @Agent 提及)
        opt resume=true 且原状态为 blocked
            Bot->>Orch: PUT /issues/{id} (status=todo 解除阻塞)
        end
        Bot-->>User: 返回回写确认、唤醒状态与工单链接
    else 自然语言交互（8 轮动态 Tool Calling）
        User->>Bot: 帮我看下阻塞的外部任务，把第一条按方案A回复继续跑
        Bot->>Bot: 按已启用组件动态装配工具 + 注入待反馈上下文
        Bot->>Bot: list_external_runs_needing_feedback / reply_external_run
        Bot->>Orch: 写入评论并唤醒续跑（高风险本地写操作走 C# 两阶段确认）
        Bot-->>User: 返回执行结果摘要
    end
```

---

## 仓库目录结构

```text
Lagrangian/
├── Logo.svg                        # 项目品牌 Logo 矢量源文件
├── README.md                       # 本说明文档（含架构图、功能设计图与核心方法实现图）
├── DESIGN.md                       # 完整分阶段总体设计方案与 ER 模型
├── AGENTS.md                       # 面向协作 Agent 的四层解耦红线与开发护栏
├── Makefile                        # 构建、测试、开发联调、Linux/macOS/Windows 交叉编译
├── cmd/
│   ├── lagrangian-server/          # 核心服务端入口（REST API + /mcp 网关 + 内嵌 Vue 前端）
│   ├── lagrangian-agent/           # 跨平台工作节点同步与远端执行代理（零 CGO）
│   └── lagrangian-mcp/             # 本地 stdio MCP 入口（支持本机直连与跨机远端桥接）
├── internal/
│   ├── config/                     # config.yaml 加载、校验、中性默认值与保存
│   ├── cli/                        # 终端初始化向导与命令行子命令
│   ├── domain/                     # 纯领域模型（任务、子任务、全景态、知识库、节点、LLM/机器人、自主执行与外部运行）
│   ├── core/                       # 核心用例编排（台账、星轨、自动关联/归类、代码浏览、报告、机器人代理、自主执行调度）
│   ├── runner/                     # Worktree 隔离、DAG 执行器、CPU 活跃感知看门狗、会话隔离与产物暂存
│   ├── gitops/                     # Git 分支/提交/Diff/Patch-ID 操作封装
│   ├── agentclient/                # 跨机工作节点同步与远端执行客户端
│   ├── storage/                    # 纯 Go SQLite 持久化、内嵌 SQL 迁移（001~030）与内容哈希落盘
│   ├── components/                 # 可插拔组件契约与驱动（codehost/issuetracker/knowledge/wiki/agentsource/llm/bot/orchestrator）
│   ├── transport/httpapi/          # REST API（206 路由）、Bearer Token 鉴权中间件与 SPA 静态托管
│   ├── transport/mcp/              # 跨主机 MCP 协议网关（Streamable HTTP/SSE，30 个读写工具）
│   └── platform/                   # 跨平台路径（XDG/macOS/Windows）与凭据库（Keychain / AES-256-GCM）
├── frontend/                       # 独立 Vue 3 + TypeScript + Vite 前端工程
├── configs/
│   └── config.example.yaml         # 全量注释的配置模板（零个人数据）
├── packaging/
│   └── linux/                      # systemd 服务模板与多阶段 Dockerfile
└── docs/
    ├── architecture.md             # 分层依赖与组件扩展开发指南
    └── walkthroughs/               # 分阶段逐文件代码导读（Phase 1 ~ 4.5）
```

---

## 快速开始

### 环境要求
- Go `1.26+`（见 [go.mod](go.mod)）
- Node.js `20+` 与 `pnpm`
- Git（用于本地分支提交扫描、Worktree 隔离与 `git patch-id` Rebase 归并）

### 方式一：单二进制构建与终端分步初始化

```bash
make build
./bin/lagrangian-server init
./bin/lagrangian-server
```

或在终端直接运行 `./bin/lagrangian-server`（检测到无 `config.yaml` 且处于交互终端时，会自动进入 4 步终端初始化向导：部署模式 → 监听端口 → 数据目录 → Bearer Token 鉴权；监听地址按模式自动决定为 `127.0.0.1` 或 `0.0.0.0`，高级场景可通过启动参数 `--host` 覆盖）。完成后在浏览器访问对应地址（默认 `http://127.0.0.1:19000`）。

指定独立运行目录（方便隔离或换机迁移）：

```bash
./bin/lagrangian-server init --home /path/to/lagrangian-home
./bin/lagrangian-server --home /path/to/lagrangian-home
```

### 方式二：Linux 常驻节点部署（单二进制 / systemd / Docker）

```bash
# 1. 交叉编译 Linux 二进制（无需 CGO）
make build-linux-amd64
# 或 ARM64 服务器：
make build-linux-arm64

# 2. 将 dist/lagrangian-server-linux-amd64 拷贝到 Linux 主机 /usr/local/bin/lagrangian-server
# 3. 参考 packaging/linux/lagrangian-server.service 配置 systemd 开机自启
```

或直接使用容器构建：

```bash
docker build -f packaging/linux/Dockerfile -t lagrangian-server:latest .
docker run -d --name lagrangian -p 19000:19000 -v lagrangian_data:/data lagrangian-server:latest
```

### 方式三：前后端分离开发联调

```bash
# 终端 1：启动 Go 后端
make dev-backend

# 终端 2：启动 Vite 前端热更新（自动代理 /api 到 127.0.0.1:19000）
make dev-frontend
```

### 测试与全平台交叉编译

```bash
make test
make build-linux-amd64
make build-linux-arm64
make build-darwin-amd64
make build-darwin-arm64
make build-windows
```

---

## 分阶段进度与代码导读

| 阶段 | 核心范围 | 状态 | 代码导读 |
|---|---|---|---|
| **Phase 1** | 工程骨架、Linux/macOS/Windows 路径与凭据抽象、Setup Wizard、组件注册表、核心任务台账（进展/附件/多分支/提交/Rebase 归并）、Vue 3 轨道总览与台账界面、Linux `systemd`/Dockerfile 模板 | 已完成 | [phase-1-core.md](docs/walkthroughs/phase-1-core.md) |
| **Phase 2** | GitLab / GitHub / Jira 可插拔组件（工单搁置/验收、远端分支与已删分支 MR 提交筛选、任务外链关联）、通用多知识库（本地目录 + 远端 Git `GIT_ASKPASS` 镜像 + Confluence Wiki + SQLite FTS5 全文检索） | 已完成 | [phase-2-integrations-kb.md](docs/walkthroughs/phase-2-integrations-kb.md) |
| **Phase 3** | 跨平台工作节点代理 `lagrangian-agent`（macOS/Windows/Linux）、多源 Agent 对话同步（Codex / Antigravity 脱敏索引与结构化证据）、通用跨主机 MCP 网关（Streamable HTTP/SSE + `lagrangian-mcp` stdio） | 已完成 | [phase-3-agent-mcp.md](docs/walkthroughs/phase-3-agent-mcp.md) |
| **Phase 4** | 统一多 LLM 路由、可配置报告引擎与事实核验、多 IM 机器人编排与 Outbox、全 9 大模块「对话即操作」与两阶段高风险操作确认 | 已完成 | [phase-4-llm-reports-bots.md](docs/walkthroughs/phase-4-llm-reports-bots.md) |
| **Phase 4.5** | 自主执行引擎 V2（Worktree 隔离、可视化 DAG 编排、步骤级环境锁、CPU 活跃感知静默看门狗、主备切换与断点重试、逐节点会话隔离、产物暂存、实时干预、契约四模式调度、外部编排回流与双向机器人反馈）、自动关联/语义归类与实时全景态 | 已完成 | [phase-4.5-autonomous-runner.md](docs/walkthroughs/phase-4.5-autonomous-runner.md) |
| **Phase 5** | Wails 跨平台桌面轻壳（本机/远端常驻节点切换）与多平台发行包 | 计划中 | — |
