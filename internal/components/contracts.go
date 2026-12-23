// Package components 定义 Lagrangian L1 平台内核与 L2 外部组件适配器之间的可插拔契约与运行时注册表。
//
// 架构边界：
//   - L1 内核仅依赖本包声明的通用接口（如 CodeHost、IssueTracker、BotChannel、LLMProvider、
//     AgentOrchestrator、WikiProvider 等），不耦合任何特定厂商 SDK 或个人工作流规则；
//   - L2 具体适配器（GitLab、GitHub、Jira、WeCom、Codex、Antigravity、Multica、Confluence 等）
//     实现这些契约并完成外部协议/数据结构向中性模型的转换；
//   - 高级能力通过可选扩展接口（如 MergeRequestCommitLister、ToolCallingLLMProvider、
//     OrchestratorDispatcher、OrchestratorReplier）按需探测，避免强迫所有驱动实现冗余方法。
package components

import (
	"context"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

// Kind 标识可插拔组件的功能域分类，用于运行时注册表归类、配置槽位映射与健康视图分组。
type Kind string

const (
	KindCodeHost      Kind = "code_host"
	KindIssueTracker  Kind = "issue_tracker"
	KindBotChannel    Kind = "bot_channel"
	KindAgentSource   Kind = "agent_source"
	KindLLMProvider   Kind = "llm_provider"
	KindKnowledgeBase Kind = "knowledge_base"
	KindMCPGateway    Kind = "mcp_gateway"
	KindAutoRunner        Kind = "auto_runner"
	KindWorkspaceRepo     Kind = "workspace_repo"
	KindAgentOrchestrator Kind = "agent_orchestrator"
	KindWikiProvider      Kind = "wiki_provider"
)

// HealthState 表示组件或配置槽位在健康快照中的生命周期状态：
//   - HealthReady：适配器已激活且最近一次探测/运行正常；
//   - HealthDegraded：已启用但配置缺失、凭据失效或上游连接异常；
//   - HealthDisabled：未配置或用户主动停用；
//   - HealthPlanned：配置已声明且启用，但尚无对应运行时实例覆盖（等待适配器挂载）。
type HealthState string

const (
	HealthReady    HealthState = "ready"
	HealthDegraded HealthState = "degraded"
	HealthDisabled HealthState = "disabled"
	HealthPlanned  HealthState = "planned"
)

type Status struct {
	ID        string      `json:"id"`
	Kind      Kind        `json:"kind"`
	Driver    string      `json:"driver"`
	Name      string      `json:"name"`
	Enabled   bool        `json:"enabled"`
	State     HealthState `json:"state"`
	Detail    string      `json:"detail"`
	CheckedAt time.Time   `json:"checked_at"`
}

// Component 是所有 L2 组件适配器必须实现的基础生命周期契约，
// 用于在 Registry 中统一编目并输出健康状态快照。
type Component interface {
	ID() string
	Kind() Kind
	Driver() string
	Name() string
	Health(ctx context.Context) Status
}

// CodeHost 抽象远端代码托管平台（GitLab、GitHub、Gitea 等）的只读查询与建分支能力。
// L1 仅消费标准化后的 Project / MergeRequest / RemoteCommit / Branch / Tree 模型，屏蔽各平台 API 差异。
type CodeHost interface {
	Component
	TestConnection(ctx context.Context) (string, error)
	GetCurrentUser(ctx context.Context) (CodeHostUser, error)
	ListProjects(ctx context.Context, search string, limit int) ([]CodeHostProject, error)
	ListMergeRequests(ctx context.Context, project string, state string) ([]MergeRequest, error)
	QueryMergeRequests(ctx context.Context, project, scope, state, search string, limit int) ([]MergeRequest, error)
	ListMergeRequestsByBranch(ctx context.Context, project, branchName string) ([]MergeRequest, error)
	GetMergeRequestByKeyOrURL(ctx context.Context, remoteKey, webURL string) (*MergeRequest, error)
	ListRemoteCommits(ctx context.Context, project, branch string, authors []string) ([]RemoteCommit, error)
	CompareBranchCommits(ctx context.Context, project, fromRef, toRef string) ([]RemoteCommit, error)
	QueryBranches(ctx context.Context, project string, opts BranchQueryOptions) ([]CodeHostBranch, error)
	CreateBranch(ctx context.Context, project, newBranch, baseRef string) (CodeHostBranch, error)
	ListTree(ctx context.Context, project, ref, dirPath string) ([]CodeHostTreeEntry, error)
	GetFileRaw(ctx context.Context, project, ref, filePath string, maxBytes int64) ([]byte, bool, error)
}

// MergeRequestCommitLister 是 CodeHost 的可选扩展契约，
// 供支持按 MR/PR 编号直接拉取精确提交列表的平台实现（如 GitLab），用于已删分支或准确归因场景。
type MergeRequestCommitLister interface {
	ListMergeRequestCommits(ctx context.Context, project string, iid int) ([]RemoteCommit, error)
}

type CodeHostProject struct {
	ID                int    `json:"id"`
	Name              string `json:"name"`
	PathWithNamespace string `json:"path_with_namespace"`
	DefaultBranch     string `json:"default_branch"`
	WebURL            string `json:"web_url"`
}

type BranchQueryOptions struct {
	Limit  int    // max branches to fetch (default 100, clamped 1..1000)
	Sort   string // "updated_desc" (default) | "name_asc"
	Search string // optional fuzzy search keyword
}

type CodeHostBranch struct {
	Name           string
	Default        bool
	CommitSHA      string
	CommitDate     string
	CommitSubject  string
	AuthorName     string
	AuthorEmail    string
	CommitterName  string
	CommitterEmail string
}

type CodeHostTreeEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Type string `json:"type"` // "dir" | "file"
	Size int64  `json:"size,omitempty"`
	Mode string `json:"mode,omitempty"`
}

type RemoteCommit struct {
	SHA         string `json:"sha"`
	Title       string `json:"title"`
	Author      string `json:"author"`
	AuthorEmail string `json:"author_email,omitempty"`
	CommittedAt string `json:"committed_at"`
	WebURL      string `json:"web_url"`
}

type MergeRequest struct {
	ID             string `json:"id"`
	Title          string `json:"title"`
	State          string `json:"state"`
	SourceBranch   string `json:"source_branch"`
	TargetBranch   string `json:"target_branch"`
	WebURL         string `json:"web_url"`
	UpdatedAt      string `json:"updated_at,omitempty"`
	AuthorUsername string `json:"author_username,omitempty"`
	AuthorName     string `json:"author_name,omitempty"`
}

// CodeHostUser describes the authenticated user identity behind a GitLab/GitHub token.
type CodeHostUser struct {
	Username string `json:"username"`
	Name     string `json:"name"`
	Email    string `json:"email"`
}

// IssueTracker 抽象外部工单系统（Jira、Linear、GitHub Issues 等）。
// 契约保持语言与厂商中性：通过 StatusCategory（todo/in_progress/done）与 ExcludeDone 表达通用状态语义，
// 避免在 L1 中硬编码具体语言的工单状态名。
type IssueTracker interface {
	Component
	TestConnection(ctx context.Context) (string, error)
	ListStatuses(ctx context.Context) ([]string, error)
	SearchIssues(ctx context.Context, query IssueQuery) ([]IssueItem, error)
	GetIssueDetail(ctx context.Context, key string) (IssueDetail, error)
	DownloadAttachment(ctx context.Context, contentURL string, maxBytes int64) ([]byte, string, error)
}

type IssueQuery struct {
	ProjectKey  string   `json:"project_key"`
	Statuses    []string `json:"statuses"`
	Assignee    string   `json:"assignee"`
	Keyword     string   `json:"keyword"`
	ExcludeDone bool     `json:"exclude_done,omitempty"`
}

type IssueItem struct {
	Key            string `json:"key"`
	Title          string `json:"title"`
	Status         string `json:"status"`
	StatusCategory string `json:"status_category,omitempty"` // normalized: "todo" | "in_progress" | "done"
	Assignee       string `json:"assignee"`
	WebURL         string `json:"web_url"`
}

type IssueComment struct {
	Author    string `json:"author"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at,omitempty"`
}

type IssueAttachment struct {
	ID         string `json:"id,omitempty"`
	Filename   string `json:"filename"`
	MimeType   string `json:"mime_type,omitempty"`
	SizeBytes  int64  `json:"size_bytes,omitempty"`
	ContentURL string `json:"content_url,omitempty"`
}

type IssueDetail struct {
	IssueItem
	ConnectionID string            `json:"connection_id,omitempty"`
	Priority     string            `json:"priority,omitempty"`
	Reporter     string            `json:"reporter,omitempty"`
	Description  string            `json:"description,omitempty"`
	Comments     []IssueComment    `json:"comments,omitempty"`
	Attachments  []IssueAttachment `json:"attachments,omitempty"`
}

// BotChannel 抽象多实例 IM 机器人投递通道（WeCom、Feishu、Slack、通用 Webhook 等），
// 由 L1 Outbox 与调度层统一驱动 Markdown 推送，屏蔽底层 HTTP/WebSocket 协议差异。
type BotChannel interface {
	Component
	Roles() []string
	SendMarkdown(ctx context.Context, target, markdown string) error
}

// BotInteractiveChannel 是 BotChannel 的可选扩展接口，供支持原生按钮卡片（如企微智能机器人 template_card）
// 的渠道渲染交互式按钮卡片；发送卡片失败或不支持时应自动回退至 fallbackMarkdown。
type BotInteractiveChannel interface {
	SendInteractiveCard(ctx context.Context, target string, card domain.BotInteractiveCard, fallbackMarkdown string) error
}

// AgentSource 抽象本机或跨工作节点编码 Agent 的对话会话读取器（如 Codex、Antigravity）。
type AgentSource interface {
	Component
	ListThreads(ctx context.Context) ([]AgentThreadMeta, error)
}

type AgentThreadMeta struct {
	ID            string    `json:"id"`
	WorkstationID string    `json:"workstation_id,omitempty"`
	Source        string    `json:"source"`
	Title         string    `json:"title"`
	Workspace     string    `json:"workspace"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// LLMProvider 抽象本地（Ollama、CLI 命令封装）与远端（OpenAI 兼容接口）大语言模型后端。
type LLMProvider interface {
	Component
	Generate(ctx context.Context, prompt string, opts GenerateOptions) (string, error)
}

// ToolCallingLLMProvider 是 LLMProvider 的可选扩展契约，
// 为支持多轮消息上下文与结构化 Tool Calling 的模型后端提供统一调用入口（供机器人动态工具编排使用）。
type ToolCallingLLMProvider interface {
	LLMProvider
	ChatWithTools(ctx context.Context, messages []ChatMessage, tools []ToolDefinition, opts GenerateOptions) (ChatResponse, error)
}

type ChatMessage struct {
	Role       string     `json:"role"` // "system" | "user" | "assistant" | "tool"
	Content    string     `json:"content,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	ToolName   string     `json:"name,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
}

type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // JSON object string
}

type ChatResponse struct {
	Content      string     `json:"content"`
	ToolCalls    []ToolCall `json:"tool_calls,omitempty"`
	FinishReason string     `json:"finish_reason,omitempty"`
}

type GenerateOptions struct {
	Model       string  `json:"model"`
	System      string  `json:"system"`
	Temperature float64 `json:"temperature"`
	MaxTokens   int     `json:"max_tokens"`
}

// KnowledgeSource 抽象本地目录与远端 Git 知识库的数据同步与全文检索能力。
type KnowledgeSource interface {
	Component
	Sync(ctx context.Context) error
	Search(ctx context.Context, query string) ([]KnowledgeHit, error)
}

type KnowledgeHit struct {
	BaseID  string `json:"base_id"`
	Path    string `json:"path"`
	Title   string `json:"title"`
	Snippet string `json:"snippet"`
}

// AgentOrchestrator 抽象外部自主 Agent 编排执行平台（如 Multica），
// 用于将外部工单与任务运行记录同步回 Lagrangian 统一观测。
type AgentOrchestrator interface {
	Component
	TestConnection(ctx context.Context) (string, error)
	SyncRuns(ctx context.Context, opts ExternalRunSyncOptions) ([]ExternalRunRecord, error)
}

// OrchestratorDispatcher 是 AgentOrchestrator 的可选扩展契约，
// 供支持将标准化工作流任务反向派发到外部编排平台的驱动实现。
type OrchestratorDispatcher interface {
	AgentOrchestrator
	ListDispatchTargets(ctx context.Context, workspaceFilter []string) ([]OrchestratorWorkspaceTargets, error)
	CreateDispatchTask(ctx context.Context, req OrchestratorDispatchRequest) (OrchestratorDispatchResult, error)
}

type OrchestratorNamedOption struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Slug string `json:"slug,omitempty"`
}

type OrchestratorWorkspaceTargets struct {
	Workspace OrchestratorNamedOption   `json:"workspace"`
	Agents    []OrchestratorNamedOption `json:"agents"`
	Projects  []OrchestratorNamedOption `json:"projects"`
}

type OrchestratorDispatchRequest struct {
	Workspace     string `json:"workspace"`                // name, slug, or ID
	Title         string `json:"title"`                    // required
	Description   string `json:"description"`              // rendered standard workflow specification
	AssigneeAgent string `json:"assignee_agent,omitempty"` // agent name or UUID
	ParentIssue   string `json:"parent_issue,omitempty"`   // parent identifier (e.g. PROJ-123) or UUID
	Project       string `json:"project,omitempty"`        // project name or UUID
	Priority      string `json:"priority,omitempty"`
	Status        string `json:"status,omitempty"`
	AppURL        string `json:"app_url,omitempty"`
}

type OrchestratorDispatchResult struct {
	Provider        string `json:"provider"`
	WorkspaceID     string `json:"workspace_id"`
	WorkspaceName   string `json:"workspace_name"`
	ExternalIssueID string `json:"external_issue_id"`
	ExternalKey     string `json:"external_key"`
	Title           string `json:"title"`
	IssueStatus     string `json:"issue_status"`
	AgentName       string `json:"agent_name,omitempty"`
	ProjectName     string `json:"project_name,omitempty"`
	ParentKey       string `json:"parent_key,omitempty"`
	WebURL          string `json:"web_url,omitempty"`
}

// OrchestratorReplier 是 AgentOrchestrator 的可选扩展契约，
// 供支持读取工单评论、回写人工反馈并在需要时唤醒/解除阻塞（如通过聊天机器人）的平台实现。
type OrchestratorReplier interface {
	ListIssueComments(ctx context.Context, workspace, issueID string) ([]OrchestratorIssueComment, error)
	ReplyIssue(ctx context.Context, req OrchestratorReplyRequest) (OrchestratorReplyResult, error)
}

type OrchestratorIssueComment struct {
	ID         string `json:"id"`
	AuthorType string `json:"author_type"`
	AuthorID   string `json:"author_id,omitempty"`
	AuthorName string `json:"author_name,omitempty"`
	Content    string `json:"content"`
	CreatedAt  string `json:"created_at,omitempty"`
}

type OrchestratorReplyRequest struct {
	Workspace     string `json:"workspace,omitempty"`
	IssueID       string `json:"issue_id"`                 // UUID or external identifier (e.g. PROJ-123)
	Content       string `json:"content"`                  // user feedback message
	ParentComment string `json:"parent_comment,omitempty"` // optional parent comment ID
	Resume        bool   `json:"resume"`                   // true: @mention assigned agent and unblock status if blocked
	AgentName     string `json:"agent_name,omitempty"`     // optional fallback agent name
	AppURL        string `json:"app_url,omitempty"`
}

type OrchestratorReplyResult struct {
	Provider        string `json:"provider"`
	WorkspaceID     string `json:"workspace_id"`
	WorkspaceName   string `json:"workspace_name"`
	ExternalIssueID string `json:"external_issue_id"`
	ExternalKey     string `json:"external_key"`
	CommentID       string `json:"comment_id"`
	IssueStatus     string `json:"issue_status"`
	StatusChanged   bool   `json:"status_changed"`
	MentionedAgent  string `json:"mentioned_agent,omitempty"`
	WebURL          string `json:"web_url,omitempty"`
}

type ExternalRunSyncOptions struct {
	AppURL           string
	Workspaces       []string
	SyncCreatedByMe  bool
	SyncAssignedToMe bool
	AgentFilter      []string
	ProjectFilter    []string
	AutopilotFilter  []string
	WindowDays       int
	MaxIssuesPerWS   int
}

type ExternalRunRecord struct {
	Provider        string
	WorkspaceName   string
	ExternalIssueID string
	ExternalKey     string
	ExternalRunID   string
	ParentKey       string
	ProjectName     string
	AgentName       string
	Title           string
	IssueStatus     string
	RunStatus       string // "queued" | "running" | "succeeded" | "failed" | "canceled"
	StartedAt       string
	CompletedAt     string
	DurationSec     int
	ResultSummary   string
	ErrorMessage    string
	WebURL          string
}

// WikiProvider 抽象外部 Wiki/文档平台（如 Confluence），支持空间/子树本地镜像同步与在线检索读写。
// 契约有意不包含 Delete 能力，从接口边界上避免误操作导致团队 Wiki 发生破坏性删除。
type WikiProvider interface {
	Component
	TestConnection(ctx context.Context) (string, error)
	ListSpaces(ctx context.Context, limit int) ([]WikiSpace, error)
	SearchPages(ctx context.Context, query, spaceKey string, limit int) ([]WikiPageSummary, error)
	ListSpacePages(ctx context.Context, spaceKey, rootPageID string, limit int) ([]WikiPage, error)
	GetPage(ctx context.Context, pageIDOrURL string) (WikiPage, error)
	CreatePage(ctx context.Context, in WikiCreatePageInput) (WikiPage, error)
	UpdatePage(ctx context.Context, in WikiUpdatePageInput) (WikiPage, error)
}

type WikiSpace struct {
	ID          string `json:"id"`
	Key         string `json:"key"`
	Name        string `json:"name"`
	Type        string `json:"type,omitempty"`
	HomepageID  string `json:"homepage_id,omitempty"`
	WebURL      string `json:"web_url,omitempty"`
}

type WikiPageSummary struct {
	PageID    string `json:"page_id"`
	SpaceKey  string `json:"space_key"`
	SpaceName string `json:"space_name,omitempty"`
	Title     string `json:"title"`
	Excerpt   string `json:"excerpt,omitempty"`
	Version   int    `json:"version,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
	WebURL    string `json:"web_url,omitempty"`
}

type WikiPage struct {
	PageID           string   `json:"page_id"`
	SpaceKey         string   `json:"space_key"`
	SpaceName        string   `json:"space_name,omitempty"`
	ParentID         string   `json:"parent_id,omitempty"`
	AncestorTitles   []string `json:"ancestor_titles,omitempty"`
	Title            string   `json:"title"`
	Version          int      `json:"version"`
	UpdatedAt        string   `json:"updated_at,omitempty"`
	UpdatedBy        string   `json:"updated_by,omitempty"`
	WebURL           string   `json:"web_url,omitempty"`
	Markdown         string   `json:"markdown"`
	RawStorage       string   `json:"raw_storage,omitempty"`
	HasComplexMacros bool     `json:"has_complex_macros"`
	ComplexMacros    []string `json:"complex_macros,omitempty"`
}

type WikiCreatePageInput struct {
	SpaceKey      string `json:"space_key"`
	ParentPageID  string `json:"parent_page_id,omitempty"`
	Title         string `json:"title"`
	Content       string `json:"content"`
	ContentFormat string `json:"content_format,omitempty"` // "markdown" (default) | "storage"
}

type WikiUpdatePageInput struct {
	PageID               string `json:"page_id"`
	Title                string `json:"title"`
	Content              string `json:"content"`
	ContentFormat        string `json:"content_format,omitempty"` // "markdown" (default) | "storage"
	ExpectedVersion      int    `json:"expected_version"`
	VersionMessage       string `json:"version_message,omitempty"`
	ForceOverwriteMacros bool   `json:"force_overwrite_macros,omitempty"`
}
