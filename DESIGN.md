# Lagrangian 架构图与总体设计方案

> **项目定位**：面向个人开发者的通用工程工作台（Go + Vue 3 + TypeScript + Wails），与特定公司、项目、硬件设备和操作系统彻底解耦。支持源码构建与 Linux / macOS / Windows 多平台发行包分发，零个人数据预置，首次启动通过引导流程完成配置。

---

## 1. 设计目标与反黑盒原则

1. **架构先于代码，文档随阶段同步**：每个阶段交付时必须同步更新对应模块的数据流图与代码导读文档，确保任意功能都能从入口追踪到存储，不出现无法理解的黑盒。
2. **零硬编码与零个人数据**：仓库中不包含任何用户名、提交作者别名、公司域名、固定端口、固定工单中文状态、固定机器人名称或固定知识库路径；所有运行参数由统一配置文件与首次安装引导生成。
3. **内核稳定，能力组件化**：任务台账、事件总线、调度器、存储与鉴权属于稳定内核；GitLab/Jira、企微机器人、Agent 对话同步、知识库源、LLM、凭据库均以标准 Go Interface 接入，通过配置启停与实例化。
4. **设备无关与双模式同构**：不将工作节点绑定为特定笔记本，也不将常驻节点绑定为特定主机。同一套 Go 服务端、同步代理与桌面轻壳，支持在 **Linux / macOS / Windows** 任意组合下以“单机模式”或“常驻节点 + 多工作节点”模式运行。

---

## 2. 总体系统架构图

```mermaid
flowchart TB
    subgraph Clients["多端入口与工作节点层 (macOS / Windows / Linux / Browser / Agent)"]
        WebUI["Web 前端 (Vue 3 + TS + Vite)"]
        DesktopShell["跨平台桌面轻壳 (Wails: 本机模式 / 远端模式)"]
        SyncAgent["工作节点同步代理 (lagrangian-agent: 支持 1..N 台工作机)"]
        MCPClients["任意 MCP 客户端 (Codex / Antigravity / Claude / IDE)"]
        IMApps["即时通讯客户端 (企业微信多机器人等)"]
    end

    subgraph Gateway["接入与协议网关层"]
        HTTPAPI["REST & SSE API 网关 (Token 鉴权 / CORS / 静态托管)"]
        MCPGateway["通用 MCP 网关 (stdio 本机 + Streamable HTTP/SSE 跨主机)"]
        BotRouter["多机器人路由中枢 (按规则与职责分发任务)"]
        SetupWizard["终端分步初始化向导 (lagrangian-server init)"]
    end

    subgraph Core["Lagrangian 稳定内核 (internal/core)"]
        TaskEngine["任务台账引擎 (状态流转 / 进展与附件 / 提交归属 / Rebase 归并)"]
        KnowledgeEngine["知识库引擎 (多库注册 / 本地与远端同步 / 检索索引)"]
        ReportEngine["可配置报告引擎 (自定义数据源 / 模板渲染 / 证据校验)"]
        AutoRunner["自主执行编排器 (7×24 工作流状态机 / Worktree 隔离 / 门禁 / 独立审校)"]
        Scheduler["通用调度器 (Cron 巡检 / 全天候与窗口调度 / 定时小结 / 断线 Outbox 补发)"]
        EventBus["内部事件总线 (解耦状态变更、通知与归属触发)"]
        ConfigMgr["配置与组件注册中心 (YAML Schema 校验 / 动态启停)"]
    end

    subgraph Plugins["可插拔组件层 (Standard Go Interfaces)"]
        IssueAdapter["工单组件 (IssueTracker: Jira 等)"]
        CodeAdapter["代码托管组件 (CodeHost: GitLab / GitHub 等)"]
        BotAdapter["机器人通道组件 (BotChannel: 企微多实例等)"]
        AgentAdapter["对话源组件 (AgentSource: Codex / Antigravity 等)"]
        RunnerAdapter["编码执行器组件 (AgentRunner: Codex CLI / Claude Code / 通用 CLI)"]
        LLMAdapter["模型路由组件 (LLMProvider: OpenAI兼容 / Ollama / CLI)"]
        KBAdapter["知识源组件 (KnowledgeSource: LocalDir / RemoteGit)"]
    end

    subgraph Infra["基础设施与跨平台适配层 (internal/platform)"]
        DB["关系存储 (SQLite 默认 / Repository 接口可替换)"]
        BlobStore["附件与对象存储 (本地目录 / 校验哈希)"]
        SecretStore["跨平台凭据存储 (Linux 加密库与环境变量 / macOS Keychain / Windows CredMgr)"]
    end

    WebUI --> HTTPAPI
    DesktopShell --> HTTPAPI
    SyncAgent --> HTTPAPI
    MCPClients --> MCPGateway
    IMApps --> BotAdapter
    BotAdapter --> BotRouter

    HTTPAPI --> SetupWizard
    HTTPAPI --> TaskEngine
    HTTPAPI --> KnowledgeEngine
    HTTPAPI --> ReportEngine
    MCPGateway --> TaskEngine
    MCPGateway --> KnowledgeEngine
    BotRouter --> TaskEngine
    BotRouter --> ReportEngine
    BotRouter --> LLMAdapter

    TaskEngine --> EventBus
    Scheduler --> EventBus
    Scheduler --> IssueAdapter
    Scheduler --> CodeAdapter
    Scheduler --> BotRouter
    TaskEngine --> IssueAdapter
    TaskEngine --> CodeAdapter
    TaskEngine --> AgentAdapter
    KnowledgeEngine --> KBAdapter
    ReportEngine --> LLMAdapter
    ReportEngine --> AgentAdapter
    Scheduler --> AutoRunner
    AutoRunner --> TaskEngine
    AutoRunner --> KnowledgeEngine
    AutoRunner --> RunnerAdapter
    AutoRunner --> LLMAdapter
    AutoRunner --> CodeAdapter
    AutoRunner --> BotRouter

    Core --> ConfigMgr
    Core --> DB
    Core --> BlobStore
    Plugins --> SecretStore
```

---

## 3. 设备无关的双模式部署拓扑

无论采用**单机模式**还是**常驻节点 + 多工作节点模式**，均不限定具体硬件形态，使用同一套构建产物、仅通过配置切换：

| 节点角色 | 支持操作系统与运行形态 | 典型载体（不限定） |
|---|---|---|
| **常驻节点（Always-on Server Node）** | **Linux**（`amd64` / `arm64`，原生单二进制 + `systemd` / Docker）、**macOS**（`launchd`）、**Windows**（Windows Service） | Linux 云服务器 / VPS、内网 Linux 主机、NAS / Docker、macOS / Windows 常驻主机 |
| **工作节点（Workstation / Client Node）** | **macOS**、**Windows**、**Linux**（支持同时接入 1 到多台工作节点） | 个人笔记本、台式机、远程开发机 |

```mermaid
flowchart LR
    subgraph ModeA["模式 A: 单机一体化模式 (macOS / Windows / Linux)"]
        A_App["Lagrangian Desktop 或 浏览器"]
        A_Core["本机 Lagrangian Core (127.0.0.1)"]
        A_Local["本机 Git / Agent 对话 / 知识库 / SQLite"]
        A_App --> A_Core
        A_Core --> A_Local
    end

    subgraph ModeB["模式 B: 常驻节点 + 多工作节点协同模式"]
        subgraph Workstation["任意工作节点 1..N (macOS / Windows / Linux)"]
            B_Desk["Lagrangian Desktop 或 浏览器 (远端连接模式)"]
            B_Agent["lagrangian-agent (定时同步 Git & Agent 索引/证据)"]
            B_MCP["任意 AI Agent 客户端 (通过 HTTP MCP 连接)"]
        end
        subgraph Server["任意常驻节点 (Linux Server / Docker / macOS / Windows)"]
            B_Core["lagrangian-server (HTTPS / Bearer Token)"]
            B_Bots["多企微机器人实例 (独立配置与路由)"]
            B_Store["正式台账 SQLite + 附件 + 远端知识库镜像"]
            B_LLM["本地模型 (Ollama/CLI) 或 远端 LLM API"]
        end
        B_Desk -- "HTTPS + Token" --> B_Core
        B_Agent -- "HTTPS + Token 增量上报" --> B_Core
        B_MCP -- "Streamable HTTP MCP + Token" --> B_Core
        B_Core --> B_Bots
        B_Core --> B_Store
        B_Core --> B_LLM
    end
```

---

## 4. 十大功能域的组件化与可配置设计

所有组件通过 `ConfigMgr` 统一加载，每个组件均可按需开启/关闭，并支持同类型配置多个实例。

| 功能域 | 抽象组件接口 | 首批内置适配器 | 关键可配置项（消除硬编码） |
|---|---|---|---|
| **1. 核心任务台账 & Web** | 内核模块（非外挂） | 内置 | 自定义任务状态流（默认提供通用状态集，支持映射与自定义）、监听地址与端口、数据与附件目录 |
| **2. GitLab / Jira 集成** | `CodeHost` / `IssueTracker` | `gitlab`、`jira` | 多实例连接、认证方式（Token/Basic）、作者别名列表、可配置巡检状态白名单 |
| **3. 多企微机器人** | `BotChannel` + `BotRouter` | `wecom`（支持多实例） | 机器人名称、凭据引用、职责标签（巡检 / 任务录入 / 晚间汇报等）、定时 Cron 表达式、路由过滤规则 |
| **4. 多 Agent 对话同步** | `AgentSource` | `codex`、`antigravity` | 运行模式（`local_direct` 本机直读 / `remote_push` 工作节点代理上报）、跨平台数据目录（Windows / macOS / Linux）、多工作节点来源标识、隐私脱敏规则（仅传索引/摘要，原文留工作节点） |
| **5. 通用跨主机 MCP** | `MCPServer` | `stdio`、`http_sse` | 监听地址、启停开关、只读/读写工具白名单、客户端独立 API Token、支持任意兼容 MCP 的 Agent |
| **6. 可配置报告引擎** | `ReportSource` + `Template` | 任务进展、Git 提交、MR、工单、Agent 证据 | 报告周期、自由组合数据源、自定义 Markdown 模板、绑定的 LLM Profile、事实核验开关 |
| **7. 通用知识库管理** | `KnowledgeSource` | `local_dir`、`remote_git` | 自定义任意数量知识库（名称、本地路径或远端 Git URL + 分支 + 凭据引用、同步周期、只读/可编辑模式、可选校验脚本） |
| **8. 跨平台桌面端** | Wails 轻壳 | macOS `.app/.dmg`、Windows `.exe/.msi`（可选 Linux） | 多服务端连接 Profile（一键切换本机嵌入式 Core 或任意远端常驻节点）、开机自启、系统托盘行为 |
| **9. 统一多 LLM 路由** | `LLMProvider` | `openai_compat`、`ollama`、`cli_command` | 多模型 Profile（Base URL、Model、凭据引用、超时、工具调用能力）、按场景路由表（报告 / 机器人 / 晚间总结 / 知识问答） |
| **10. 自主执行编排（7×24）** | `AgentRunner` + `WorkflowEngine` | `codex_cli`、`claude_code`、`generic_cli` | 双模式执行（服务端本机直跑 / 远端 `lagrangian-agent` 认领）、全天候随时执行或自定义时间窗口/定时预约、6 套可个性化调整内置工作流模板 + 自定义扩展、路径白名单与 Diff 阈值、测试硬门禁与自动修复轮次、独立审校模型、可配置交付策略（默认仅本地分支提交，禁止自动合并） |

---

## 5. 前端设计构想：Lagrangian 轨道可视化 + 实用工程视图

1. **轨道总览视图（Lagrangian Orbit View）**：
   - 以核心工作台为引力中心，三层同心轨道与 `L1–L5` 拉格朗日参考点呈现协同运转状态：
     - **内轨（L1–L2）**：进行中任务、阻塞项与即将到期工单；
     - **中轨（L3）**：关联仓库分支、待合并 MR 与自动归属的新提交；
     - **外轨（L4–L5）**：接入的工作节点同步代理（Linux / macOS / Windows）、多机器人心跳、Agent 对话流与知识库同步状态。
   - 点击任意节点展开右侧透视面板并快速跳转。
2. **高效工程台账视图（Workbench Table / Detail View）**：
   - 高信息密度任务列表、分栏详情、进展与附件预览、分支与提交管理、配置与组件中心。
3. **独立前端工程（Vue 3 + TypeScript + Vite）**：
   - 严格类型定义与 Go DTO 对齐，开发期代理联调、发布期通过 `go:embed` 打入单个服务端二进制。

---

## 6. 核心数据模型（ER 关系与表规划）

采用纯 Go SQLite（`modernc.org/sqlite`，零 CGO）+ WAL 模式 + 版本化 SQL 迁移脚本：

```mermaid
erDiagram
    TASKS ||--o{ TASK_PROGRESS : "has"
    TASKS ||--o{ ATTACHMENTS : "owns"
    TASK_PROGRESS ||--o{ ATTACHMENTS : "attaches"
    TASKS ||--o{ REPO_BINDINGS : "binds"
    TASKS ||--o{ COMMIT_LINKS : "tracks"
    TASKS ||--o{ REMOTE_LINKS : "links"
    TASKS ||--o{ TASK_AGENT_THREADS : "references"

    INTEGRATION_CONNECTIONS ||--o{ REMOTE_LINKS : "provides"
    INTEGRATION_CONNECTIONS ||--o{ ISSUE_FOLLOWUPS : "tracks"

    WORKSTATION_NODES ||--o{ REPO_BINDINGS : "hosts"
    WORKSTATION_NODES ||--o{ AGENT_THREADS : "syncs"
    AGENT_THREADS ||--o{ TASK_AGENT_THREADS : "bound_to"
    AGENT_THREADS ||--o{ EVIDENCE_ITEMS : "extracts"

    BOT_INSTANCES ||--o{ BOT_ROUTES : "routes"
    BOT_INSTANCES ||--o{ OUTBOX_MESSAGES : "delivers"

    KNOWLEDGE_BASES ||--o{ KNOWLEDGE_DOCS : "indexes"

    REPORT_CONFIGS ||--o{ REPORT_SNAPSHOTS : "generates"

    WORKFLOW_TEMPLATES ||--o{ AUTO_RUNS : "defines"
    TASKS ||--o{ AUTO_RUNS : "executes"
    WORKSTATION_NODES ||--o{ AUTO_RUNS : "runs_on"
    AUTO_RUNS ||--o{ AUTO_RUN_STAGES : "tracks"
```

- **Phase 1（`001_init.sql`）**：`workstation_nodes`、`tasks`、`task_progress`、`attachments`、`repo_bindings`、`commit_links`（含 `patch_id` 与 `superseded_by` Rebase 替代链）。
- **Phase 2（`002_integrations_kb.sql`）**：`integration_connections`、`remote_links`、`issue_followups`、`knowledge_bases`、`knowledge_docs`、`knowledge_fts`（FTS5）。
- **Phase 3（`003`–`006`）**：`agent_threads`、`task_agent_threads`、`evidence_items`、`workstation_agent_sources`、`agent_messages`、`mcp_clients`。
- **Phase 4（`007_phase4_llm_reports_bots.sql`）**：`llm_profiles`、`llm_routes`、`report_configs`、`report_snapshots`、`bot_instances`、`bot_routes`、`outbox_messages`。
- **Phase 4.5（`008_autonomous_runner.sql`）**：`workflow_templates`、`agent_runners`、`auto_runs`、`auto_run_stages`、`auto_pickup_rules`（默认隐藏开关控制）。

---

## 7. 仓库目录结构

```text
Lagrangian/
├── README.md                       # 快速启动、跨平台部署与配置手册
├── DESIGN.md                       # 本架构图与总体设计方案
├── Makefile                        # 构建、测试、前后端联调、Linux/macOS/Windows 交叉编译
├── go.mod
├── configs/
│   └── config.example.yaml         # 全量注释的配置模板（零个人数据）
├── cmd/
│   ├── lagrangian-server/          # 常驻/单机核心服务端（单二进制内嵌前端）
│   ├── lagrangian-agent/           # 跨平台工作节点同步代理（Phase 3）
│   ├── lagrangian-mcp/             # 本地 stdio MCP 桥接（Phase 3）
│   └── lagrangian-desktop/         # Wails 跨平台桌面轻壳（Phase 5）
├── internal/
│   ├── config/                     # YAML 配置加载、校验、默认值与保存
│   ├── domain/                     # 纯领域模型
│   ├── core/                       # 核心业务编排、Git 扫描与 Rebase 归并
│   ├── storage/                    # 纯 Go SQLite 持久化、内嵌 SQL 迁移、附件存储
│   ├── components/                 # 可插拔组件标准 Go Interface 契约与注册表
│   ├── transport/                  # HTTP API + SPA 托管（Phase 1）、MCP 网关（Phase 3）
│   └── platform/                   # 跨平台路径与凭据抽象（Linux / macOS / Windows）
├── frontend/                       # 独立 Vue 3 + TypeScript + Vite 前端工程
├── packaging/
│   ├── linux/                      # systemd service 单元模板与 Dockerfile
│   ├── macos/                      # launchd 与 .app/.dmg 打包（Phase 5）
│   └── windows/                    # Windows 服务与 .exe/.msi 打包（Phase 5）
└── docs/
    ├── architecture.md             # 分层依赖与组件扩展开发指南
    └── walkthroughs/               # 分阶段逐文件代码导读（Phase 1..5）
```

---

## 8. 分阶段迭代路线图

| 阶段 | 交付范围 | 核心验收标准 |
|---|---|---|
| **Phase 1** | 工程骨架、Linux/macOS/Windows 路径与凭据抽象、Setup Wizard、组件注册中心、核心任务台账（进展/附件/多分支/提交/Rebase 归并）、Vue 3 轨道总览与台账界面、Linux `systemd`/Dockerfile 模板与代码导读 | 空白目录一键启动，零个人数据；Linux `amd64`/`arm64`、macOS、Windows 交叉编译全通过；Go `-race` 测试与前端类型检查通过 |
| **Phase 2** | GitLab / Jira 可插拔组件（工单搁置/验收、远端提交筛选）、通用多知识库（本地目录 + 远端 Git 同步 + FTS5 全文检索） | 不改代码仅通过配置接入任意实例与多知识库，凭据不落明文 |
| **Phase 3** | 跨平台工作节点代理 `lagrangian-agent`（macOS / Windows / Linux 多节点同步 Git 与 Codex/Antigravity 对话）、通用跨主机 MCP 网关（`stdio` + `Streamable HTTP/SSE`） | 单机直读与跨机多工作节点上报均通过实测；外部 Agent 跨主机通过 MCP 读写台账与知识库 |
| **Phase 4** | 统一多 LLM 路由（OpenAI 兼容 / Ollama / CLI）、可配置数据源与模板的报告引擎、多企微机器人实例与职责路由 + Outbox 断线补发 | 多机器人按配置互不干扰；Linux 无头常驻节点稳定运行；模型与报告数据源可热切换 |
| **Phase 4.5** | 7×24 自主执行编排（Autonomous Task Runner）：双模式执行（服务端本机 + 远端 `lagrangian-agent` 认领）、全天候随时运行 / 自定义时间窗口 / 预约执行、可配置阶段工作流引擎 + 6 套可个性化调整的标准模板、四道防漂移与质量门禁、隔离 `git worktree` 现场保留、可配置交付策略与结果企微汇总（含默认关闭的标签自动拾取后端能力） | 6 类场景按阶段管道与范围/测试门禁稳定运行；只读场景零代码改动，开发/修复/适配场景越界与失败自动熔断保留现场；双模式全天候/窗口调度与结果汇总全链路实测通过 |
| **Phase 5** | Wails 跨平台桌面轻壳（本机模式 / 远端常驻节点模式自由切换）与 Linux / macOS / Windows 全平台发行包体系 | 无 Go/Node 环境的全新主机可直接安装运行，单机与远端模式全部可用 |

---

## 9. Phase 4.5 详细规划：7×24 自主执行编排（Autonomous Task Runner）

### 9.1 设计目标
解决 AI 无人值守自主执行中**“如何保障产出质量”**与**“如何防止 AI 偏离原始工作目标”**两大核心问题，将 Lagrangian 从“7×24 信息流工作台”升级为“可控、可审计的 7×24 全天候自主执行编排器”——支持白天随时派发并行执行，也支持夜间等自定义时间窗口或定时预约运行，完全由用户按任务/全局策略自主选择。

### 9.2 双模式执行拓扑
- **模式 A（服务端本机直跑 `local_runner`）**：`lagrangian-server` 在本机直接基于绑定仓库路径（或克隆镜像）创建隔离 `git worktree` 与独立分支（如 `ai/<run-slug>`），调用本机注册的 CLI Coding Agent 执行。
- **模式 B（远端工作节点认领 `remote_worker`）**：服务端维护待执行任务队列；在线工作节点的 `lagrangian-agent` 轮询认领归属本节点的任务（`POST /api/v1/runner/claim`），在工作机本地仓库创建隔离 `git worktree` 并调用本地编码 Agent 执行，实时上报阶段日志、diff 摘要、校验结果与提交元数据，由服务端统一写回台账并触发企微汇报。

### 9.3 统一可配置阶段工作流引擎 & 5 套通用可调整标准模板
所有场景统一运行在同一套可配置阶段管道（Stage Pipeline）上：`context_gather`（采集任务/知识库/参考锚点上下文）→ `plan_contract`（生成执行计划并对照契约自检）→ `reproduce`（可选：先写失败复现用例）→ `execute`（调用编码 Agent 执行）→ `scope_guard`（确定性路径白名单/黑名单、Diff 行数/文件数上限与只读零改动校验）→ `verify_gate`（运行编译/单测/lint 硬门禁，失败带完整报错日志回传 Agent 自动修复，受最大修复轮次约束）→ `independent_review`（独立审校模型/角色对照原始任务契约逐条核验 Diff 是否偏题或漏项）→ `deliver`（按配置提交/推送/建 Draft MR 并写回进展与企微通知）。

系统开箱预置 **5 套通用标准工作流模板**，**全部持久化至 `workflow_templates` 表，支持用户直接个性化调整**（自定义启停阶段、Prompt 模板、允许/禁止路径规则、Diff 阈值、校验命令、最大修复轮次、超时与交付策略），同时支持**一键恢复内置默认**与**复制/新建自定义模板**（如 `docs_sync`、`refactor` 等个人/团队专属流程）：

| 模板 Key | 场景名称 | 工作区模式 | 默认核心门禁与防漂移策略 | 默认交付物 |
|---|---|---|---|---|
| `design` | 需求设计 | **只读（严禁改业务代码）** | `scope_guard` 强制校验 0 代码改动；独立审校核对需求覆盖度与边界清晰度 | 结构化设计方案 Markdown（存入任务附件/进展，待人工审批） |
| `feature` | 需求开发 | 隔离 `git worktree` 新分支 | 路径白名单 + 最大 Diff 阈值 + 编译/单测硬门禁 + 独立契约审校 | 本地隔离分支提交（可选 Push / Draft MR）+ 验证报告 |
| `bugfix` | 缺陷修复 | 隔离 `git worktree` 新分支 | **强制 TDD 阶段**：先生成稳定复现缺陷的失败用例并确认失败 → 最小化修复 → 复现用例与全量回归通过 | 最小化修复提交 + 复现回归用例 + 根因说明 |
| `test_qa` | 测试补齐与质量加固 | 隔离 `git worktree` 新分支 | **强路径白名单（仅允许修改测试文件，禁止触碰业务代码）** + 竞态/覆盖率门禁；发现真实业务缺陷仅输出复现用例与报告 | 测试补齐提交 + 覆盖率/发现缺陷清单 |
| `review_audit` | 代码审查与风险审计 | **只读（严禁改代码）** | 针对目标分支/提交范围检查架构规范、并发竞态、错误处理与敏感信息风险 | 带精确文件路径与行号的审查清单 |

### 9.4 触发入队、全天候调度策略、安全红线与失败现场处理
1. **入队、运行策略与特性开关**：
   - **对外交互仅开放显式入队**：用户在任务详情页（或企微 `task_entry` 机器人指令）填写任务契约（目标与验收标准、模板、参考锚点、允许路径、验证命令、目标执行节点）后显式加入执行队列；
   - **运行策略完全由用户选择**：支持按全局或单任务选择 **立即执行（`immediate`，7×24 全天候随时排队即跑）**、**指定时间窗口执行（`window`，如用户自定义的夜间时段 `23:00-07:00` 或午休/闲时时段）**、或 **预约时间执行（`scheduled`，指定具体触发时刻）**，不强制限定于夜间；
   - **标签规则自动拾取（内部预留）**：后端完整实现并单测 `auto_pickup_rules`（按状态、标签与可选时间窗口自动拾取入队），但由默认关闭的内部特性开关（`components.runner.enable_auto_pickup: false`）控制，暂不在前端暴露入口。
2. **代码交付红线（按任务/模板可配置，默认保守）**：
   - 默认策略为 `local_branch_only`（仅在隔离分支完成本地提交，不自动 Push）；
   - 允许在模板或单次任务中显式开启 `auto_push_branch` / `auto_create_draft_mr`（仅在所有门禁与审校通过后执行）；
   - **绝对红线**：任何配置下禁止直接推送受保护分支（`main` / `master` / `release/*`）或自动合并 MR/PR。
3. **熔断与失败现场保留**：
   - 单次执行受超时上限、单节点并发上限与最大自动修复轮次（默认 2 轮）保护；
   - 超时、越界或门禁连续失败时立即熔断止损，**保留隔离分支与 `git worktree` 现场**（不污染主工作区），将完整阶段日志、失败原因与 Diff 摘要写回任务进展并通过 Outbox 实时或按定时汇总推送企微通知，前端提供一键「清理 worktree」操作。
