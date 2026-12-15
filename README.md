# <img src="Logo.svg" alt="Lagrangian Logo" width="36" height="36" align="absmiddle" /> Lagrangian

**Lagrangian** 是一个基于 **Go + Vue 3 + TypeScript** 的通用个人工程工作台，采用“稳定内核 + 可插拔组件 + 外部化 YAML 配置”架构，与特定公司、项目、硬件设备和操作系统解耦。

> 仓库中**不包含任何个人数据、账号别名或公司配置**。任何用户在克隆源码或安装发行包后，首次启动均通过终端分步向导 `lagrangian-server init` 完成初始化即可使用（不暴露无鉴权的网页初始化入口）。完整总体设计见根目录 [DESIGN.md](DESIGN.md)。

---

## 核心特性

1. **设备无关与全平台常驻支持**：
   - **常驻节点**：将 **Linux（`amd64`/`arm64` 单二进制、`systemd`、Docker、无头 AES-256-GCM 加密凭据库）**作为一等运行环境，同时完整支持 macOS（Keychain）与 Windows。
   - **工作节点**：通过 `lagrangian-agent` 支持任意 1 到多台 macOS / Windows / Linux 工作机接入。
2. **前后端分离与纯 Go 零 CGO 单二进制**：Go 后端（`cmd/` + `internal/`）与 Vue 3 + TypeScript 前端（`frontend/`）独立组织；基于 `modernc.org/sqlite`，发布构建时通过 `go:embed` 打入单个零 CGO 二进制，支持一键交叉编译 Linux / macOS / Windows。
3. **星轨总览与任务台账协同**：
   - 提供基于拉格朗日星轨隐喻的 **星轨总览** 与高密度 **任务台账**（进展记录/在线编辑/折叠、附件上传与 Markdown 弹窗预览、多分支绑定、提交追溯与 `git patch-id` Rebase 自动归并）。
   - 支持 **自动任务进展提炼**：每日多个定时 AI 提炼时间点（`daily_times`）、任务状态变更自动触发、自定义输出模板与同日证据指纹去重滚动更新；白天同步自动规则草稿（`auto_draft`）支持独立开关。
   - 对接 Jira / GitLab / GitHub，支持工单搁置/验收、一键同步远端工单状态（严格区分 `state_changed_at` 与轮询时间），以及按任务绑定分支自动发现关联 MR/PR。
4. **多源项目管理与内置代码浏览**：
   - 统一接入服务器本地、跨机工作节点与远端 GitLab / GitHub 仓库，支持远端分支分页、排序与模糊搜索。
   - 内置「代码浏览」视图：支持分支切换、懒加载目录树与过滤、带行号源码阅读、Markdown 渲染与图片预览。
5. **通用多知识库、文档阅读与 MCP 网关**：
   - 支持本地可编辑目录 + 远端 Git（`GIT_ASKPASS`）只读镜像 + 外部 Wiki 空间同步（如 Confluence，支持 Space / 父页面子树同步进 FTS5 + 全站 CQL 在线检索 + 双格式 Markdown/Storage XHTML 乐观锁与复杂宏保护回写）、默认 `README` 首页、SQLite FTS5 全文检索（命中列表折叠与自动定位）、知识图谱与右侧滚动联动目录大纲，以及 Markdown / Mermaid 全屏灯箱（滚轮缩放 + 左键拖拽平移）。
   - 支持同步 Codex / Antigravity 对话索引与结构化证据；提供通用跨主机 MCP 网关（Streamable HTTP/SSE + `lagrangian-mcp` stdio），覆盖 23 个读写工具（星轨快照、任务读写、进展记录与提炼、附件上传/删除、知识库检索/保存/删除、外部 Wiki 在线检索/读取/新建/更新/关联任务与对话关联）。
6. **自主执行引擎 V2、可视化编排与外部平台回流**：
   - 内置可视化工作流 DAG 编辑器（自定义步骤、条件分支与循环回退）、调度选择器、Worktree 隔离、按工单批量拆分（串行/并发与并发上限控制）、步骤级环境锁与分段单会话执行、执行前环境诊断与人机待决策挂起（`[[NEED_DECISION]]`）。
   - 具备生产级容错与长任务护栏：进程组（`Setpgid`）彻底清理、CPU 活跃感知的静默超时看门狗（有界宽限延展 + 任务/步骤级超时覆盖）、故障自动分类、主备执行器自动切换（Failover）、有界自动断点重试与服务重启孤儿任务恢复。
   - 支持 JSONL 结构化实时事件流、原生会话续接与逐节点会话隔离（`session_mode: fresh/reuse`）、仓库外运行产物暂存目录（`run-artifacts`）自动落盘与前序完整文件索引、运行中实时干预（Steer）、周期性 Cron 定时编排（防重叠）及任务链式依赖（`depends_on_run_id`）。
   - 支持可插拔外部编排平台（`orchestrator`，如 Multica）执行记录回流，与本地执行统一展示、自动关联任务并纳入工作报告证据；内置结果区页内截图灯箱、验收画廊与带行号源码跳转预览。
7. **多 LLM 路由、周期精准报告引擎与机器人「对话即操作」**：
   - 支持统一多模型路由策略（OpenAI 兼容接口 / Ollama / CLI 模型工具），可配置周报/日报/专题报告自动生成与多聊天机器人编排（含 Outbox 投递）。
   - 报告引擎严格按统计周期过滤活动证据，自动抽取长跨度对话按日里程碑并聚合本地与外部自动执行成果，避免历史任务串入当期报告。
   - 机器人工具覆盖全部 9 大模块（任务、自主执行、项目与代码浏览、工单/MR、知识库、报告、AI 对话、星轨总览与非凭据系统配置），支持 8 轮工具调用、两阶段高风险操作确认（`C1`/`C2`）及防自锁/禁传明文密钥安全护栏。

---

## 仓库目录结构

```text
Lagrangian/
├── Logo.svg                        # 项目品牌 Logo 矢量源文件
├── README.md                       # 本说明文档
├── DESIGN.md                       # 完整架构图、ER 模型与分阶段总体设计方案
├── AGENTS.md                       # 面向协作 Agent 的仓库约定与开发护栏
├── Makefile                        # 构建、测试、开发联调、Linux/macOS/Windows 交叉编译
├── cmd/
│   ├── lagrangian-server/          # 核心服务端入口（API + /mcp 网关 + 内嵌 Vue 前端）
│   ├── lagrangian-agent/           # 跨平台工作节点同步代理（macOS/Linux/Windows 零 CGO）
│   └── lagrangian-mcp/             # 本地 stdio MCP 入口（支持本机直连与跨机远端桥接）
├── internal/
│   ├── config/                     # config.yaml 加载、校验、默认值与保存
│   ├── cli/                        # 终端初始化向导与命令行子命令
│   ├── domain/                     # 纯领域模型（任务、知识库、同步节点、LLM/机器人、自主执行与工作流）
│   ├── core/                       # 核心用例编排、代码浏览、报告、机器人对话动作与自主执行编排
│   ├── runner/                     # Worktree 隔离、工作流 DAG 执行器、CPU 活跃感知看门狗、会话隔离与产物暂存
│   ├── gitops/                     # Git 分支/提交/Diff 操作封装
│   ├── agentclient/                # 跨机工作节点同步与远端执行客户端
│   ├── storage/                    # 纯 Go SQLite 持久化、内嵌 SQL 迁移（001~027）与内容哈希落盘
│   ├── components/                 # 可插拔组件契约与实现（codehost/issuetracker/knowledge/wiki/agentsource/llm/bot/orchestrator）
│   ├── transport/httpapi/          # REST API、Bearer Token 鉴权中间件与 SPA 静态托管
│   ├── transport/mcp/              # 跨主机 MCP 协议网关（Streamable HTTP/SSE，23 个任务/进展/知识库/Wiki 工具）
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
| **Phase 2** | GitLab / Jira 可插拔组件（工单搁置/验收、远端分支与已删分支 MR 提交筛选、任务外链关联）、通用多知识库（本地目录可编辑 + 远端 Git `GIT_ASKPASS` 只读镜像 + SQLite FTS5 全文检索） | 已完成 | [phase-2-integrations-kb.md](docs/walkthroughs/phase-2-integrations-kb.md) |
| **Phase 3** | 跨平台工作节点代理 `lagrangian-agent`（macOS/Windows/Linux）、多源 Agent 对话同步（Codex / Antigravity 脱敏索引与结构化证据）、通用跨主机 MCP 网关（Streamable HTTP/SSE + `lagrangian-mcp` stdio） | 已完成 | [phase-3-agent-mcp.md](docs/walkthroughs/phase-3-agent-mcp.md) |
| **Phase 4** | 统一多 LLM 路由、可配置报告引擎、多企微机器人编排与 Outbox、全 9 大模块「对话即操作」与两阶段高风险操作确认 | 已完成 | [phase-4-llm-reports-bots.md](docs/walkthroughs/phase-4-llm-reports-bots.md) |
| **Phase 4.5** | 自主执行引擎 V2（Worktree 隔离、可视化 DAG 编排、步骤级环境锁、CPU 活跃感知静默看门狗、主备自动切换与断点重试、逐节点会话隔离、仓库外产物暂存、实时干预、Cron 定时与链式依赖、外部编排平台回流）、自动进展提炼与多源内置代码浏览 | 已完成 | [phase-4.5-autonomous-runner.md](docs/walkthroughs/phase-4.5-autonomous-runner.md) |
| **Phase 5** | Wails 跨平台桌面轻壳（本机/远端常驻节点切换）与多平台发行包 | 计划中 | — |
