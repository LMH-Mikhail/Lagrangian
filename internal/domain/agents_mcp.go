// agents_mcp.go 定义 Agent 对话采集（本地直扫与远端推送）、工作站同步载荷以及独立 MCP 客户端凭据领域模型。
// 安全边界：Agent 对话在入库前支持脱敏标记（Redacted）；MCPClient 仅持久化令牌的 SHA-256 哈希，明文 Token 仅在创建或轮换时返回一次。
package domain

import "time"

// AgentThread 表示从本地直扫（local_direct）或远端节点推送（remote_push）同步的
// 单个外部 Agent（Codex / Antigravity）对话索引与脱敏摘要。
type AgentThread struct {
	ID              string    `json:"id"`
	WorkstationID   string    `json:"workstation_id"`
	WorkstationName string    `json:"workstation_name,omitempty"`
	Source          string    `json:"source"` // "codex" | "antigravity"
	ExternalID      string    `json:"external_id"`
	Title           string    `json:"title"`
	Workspace       string    `json:"workspace"`
	Summary         string    `json:"summary"`
	MessageCount    int       `json:"message_count"`
	EvidenceCount   int       `json:"evidence_count,omitempty"`
	LinkedTaskCount int       `json:"linked_task_count,omitempty"`
	Redacted          bool      `json:"redacted"`
	Ignored           bool      `json:"ignored"`
	TriageState       string    `json:"triage_state,omitempty"`
	TriageFingerprint string    `json:"triage_fingerprint,omitempty"`
	TriageLocked      bool      `json:"triage_locked,omitempty"`
	StartedAt         time.Time `json:"started_at"`
	UpdatedAt         time.Time `json:"updated_at"`
	SyncedAt          time.Time `json:"synced_at"`
}

// AgentMessage 记录 Agent 对话中的单轮完整人机交互（用户输入或助手完整回复）及可选工具调用摘要。
type AgentMessage struct {
	ID          string    `json:"id"`
	ThreadID    string    `json:"thread_id"`
	Seq         int       `json:"seq"`
	Role        string    `json:"role"` // "user" | "assistant"
	Content     string    `json:"content"`
	ToolSummary string    `json:"tool_summary,omitempty"`
	OccurredAt  time.Time `json:"occurred_at"`
}

// EvidenceItem 表示从 Agent 对话中抽取的结构化工程线索（决策、命令、文件变更或产物）。
type EvidenceItem struct {
	ID         string    `json:"id"`
	ThreadID   string    `json:"thread_id"`
	Kind       string    `json:"kind"` // "summary" | "decision" | "command" | "file_change" | "artifact"
	Title      string    `json:"title"`
	Snippet    string    `json:"snippet"`
	OccurredAt time.Time `json:"occurred_at"`
	CreatedAt  time.Time `json:"created_at"`
}

// AgentThreadDetail 聚合单个 Agent 对话的元信息、完整消息流、结构化线索及关联任务列表。
type AgentThreadDetail struct {
	Thread        AgentThread    `json:"thread"`
	Messages      []AgentMessage `json:"messages"`
	Evidence      []EvidenceItem `json:"evidence"`
	LinkedTaskIDs []string       `json:"linked_task_ids"`
}

// WorkstationAgentSource 表示归属特定工作站节点、由服务端权威管理的单个 Agent 数据源配置。
type WorkstationAgentSource struct {
	ID            string    `json:"id"`
	WorkstationID string    `json:"workstation_id"`
	Driver        string    `json:"driver"` // "codex" | "antigravity"
	Name          string    `json:"name"`
	BaseDir       string    `json:"base_dir"`
	Enabled       bool      `json:"enabled"`
	RedactSecrets bool      `json:"redact_secrets"`
	MaxThreads    int       `json:"max_threads"`
	ThreadCount   int       `json:"thread_count,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// WorkstationSummary 在 WorkstationNode 基础上叠加在线状态、各数据源会话统计与生效配置列表。
type WorkstationSummary struct {
	WorkstationNode
	Online       bool                     `json:"online"`
	Status       string                   `json:"status"` // "online" | "offline" | "pending"
	ThreadCount  int                      `json:"thread_count"`
	SourceCounts map[string]int           `json:"source_counts"`
	Sources      []WorkstationAgentSource `json:"sources"`
}

// PushedEvidenceItem 为远端工作站上报的单条对话线索载荷。
type PushedEvidenceItem struct {
	Kind       string    `json:"kind"`
	Title      string    `json:"title"`
	Snippet    string    `json:"snippet"`
	OccurredAt time.Time `json:"occurred_at"`
}

// PushedAgentMessage 为远端工作站上报的单轮对话消息载荷。
type PushedAgentMessage struct {
	Seq         int       `json:"seq"`
	Role        string    `json:"role"` // "user" | "assistant"
	Content     string    `json:"content"`
	ToolSummary string    `json:"tool_summary,omitempty"`
	OccurredAt  time.Time `json:"occurred_at"`
}

// PushedAgentThread 为远端工作站上报的完整对话线程及下属消息、线索载荷。
type PushedAgentThread struct {
	Source       string               `json:"source"`
	ExternalID   string               `json:"external_id"`
	Title        string               `json:"title"`
	Workspace    string               `json:"workspace"`
	Summary      string               `json:"summary"`
	MessageCount int                  `json:"message_count"`
	Redacted     bool                 `json:"redacted"`
	StartedAt    time.Time            `json:"started_at"`
	UpdatedAt    time.Time            `json:"updated_at"`
	Messages     []PushedAgentMessage `json:"messages,omitempty"`
	Evidence     []PushedEvidenceItem `json:"evidence,omitempty"`
}

// PushedGitRepo 为远端工作站上报的 Git 仓库及近期提交载荷。
type PushedGitRepo struct {
	RepoName   string            `json:"repo_name"`
	RepoPath   string            `json:"repo_path"`
	BranchName string            `json:"branch_name"`
	RemoteURL  string            `json:"remote_url"`
	Commits    []PushedGitCommit `json:"commits,omitempty"`
}

// PushedGitCommit 为远端工作站上报的单条 Git 提交记录，携带 PatchID 供服务端 Rebase 对账。
type PushedGitCommit struct {
	SHA         string `json:"sha"`
	Title       string `json:"title"`
	Author      string `json:"author"`
	AuthorEmail string `json:"author_email,omitempty"`
	CommittedAt string `json:"committed_at"`
	PatchID     string `json:"patch_id"`
}

// WorkstationSyncPayload 是 lagrangian-agent 周期上报至服务端的统一同步请求体，
// 涵盖工作站心跳、初始采集源/扫描目录声明、Agent 对话、Git 提交与工作区仓库目录。
type WorkstationSyncPayload struct {
	Workstation         WorkstationNode          `json:"workstation"`
	InitialSources      []WorkstationAgentSource `json:"initial_sources,omitempty"`
	OverrideSources     bool                     `json:"override_sources,omitempty"`
	Threads             []PushedAgentThread      `json:"threads,omitempty"`
	Repos               []PushedGitRepo          `json:"repos,omitempty"`
	WorkspaceRepos      []WorkspaceRepo          `json:"workspace_repos,omitempty"`
	WorkspaceCatalogSet bool                     `json:"workspace_catalog_set,omitempty"`
	InitialScanRoots    []string                 `json:"initial_scan_roots,omitempty"`
	InitialScanDepth    int                      `json:"initial_scan_depth,omitempty"`
}

// WorkstationSyncResult 是服务端返回给工作站的同步响应，下发服务端权威生效的采集源、
// 扫描目录策略以及待执行的远端分支作业数（PendingBranchJobs）。
type WorkstationSyncResult struct {
	Workstation             WorkstationNode          `json:"workstation"`
	EffectiveSources        []WorkstationAgentSource `json:"effective_sources"`
	EffectiveWorkspaceRoots []string                 `json:"effective_workspace_roots,omitempty"`
	EffectiveScanDepth      int                      `json:"effective_scan_depth,omitempty"`
	EffectiveExcludeNames   []string                 `json:"effective_exclude_names,omitempty"`
	ThreadsSynced           int                      `json:"threads_synced"`
	EvidenceSynced          int                      `json:"evidence_synced"`
	ReposProcessed          int                      `json:"repos_processed"`
	WorkspaceReposSynced    int                      `json:"workspace_repos_synced"`
	CommitsSynced           int                      `json:"commits_synced"`
	CommitsReconciled       int                      `json:"commits_reconciled"`
	PendingBranchJobs       int                      `json:"pending_branch_jobs"`
	SyncedAt                time.Time                `json:"synced_at"`
	Warnings                []string                 `json:"warnings,omitempty"`
}

// MCPClient 表示专用于 MCP 网关（/mcp 与 /api/v1/mcp）的独立 API 令牌凭据。
// 安全红线：数据库仅持久化令牌的 SHA-256 哈希与前缀，绝不落盘明文 Token。
type MCPClient struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	TokenPrefix string     `json:"token_prefix"`
	AllowWrite  bool       `json:"allow_write"`
	Enabled     bool       `json:"enabled"`
	LastUsedAt  *time.Time `json:"last_used_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

// MCPClientCreated 仅在创建或轮换 MCP 令牌时一次性返回完整明文 Token，后续查询不再可见。
type MCPClientCreated struct {
	MCPClient
	Token string `json:"token"`
}
