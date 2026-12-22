// Package components defines the pluggable extension contracts and runtime
// registry for Lagrangian. Concrete adapters (GitLab, Jira, WeCom, Codex,
// Antigravity, LLM providers, local/remote KnowledgeBases) register against
// these interfaces without coupling to core business logic.
package components

import (
	"context"
	"time"
)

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

// Component is the base lifecycle contract implemented by every plugin.
type Component interface {
	ID() string
	Kind() Kind
	Driver() string
	Name() string
	Health(ctx context.Context) Status
}

// CodeHost abstracts remote Git platforms (GitLab, GitHub, Gitea, etc.).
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

// MergeRequestCommitLister is an optional CodeHost extension for platforms
// that expose direct per-MR/PR commit listings by numeric identifier.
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

// IssueTracker abstracts external issue systems (Jira, Linear, GitHub Issues, etc.).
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

// BotChannel abstracts multi-instance IM bot connectors (WeCom, Feishu, Slack, etc.).
type BotChannel interface {
	Component
	Roles() []string
	SendMarkdown(ctx context.Context, target, markdown string) error
}

// AgentSource abstracts local or cross-machine coding agent thread readers (Codex, Antigravity, etc.).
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

// LLMProvider abstracts local (Ollama, CLI) and remote (OpenAI-compatible) LLM backends.
type LLMProvider interface {
	Component
	Generate(ctx context.Context, prompt string, opts GenerateOptions) (string, error)
}

// ToolCallingLLMProvider is an optional extension implemented by providers that
// support multi-turn chat messages and structured function/tool calling.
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

// KnowledgeSource abstracts local directories and remote Git knowledge repositories.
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

// AgentOrchestrator abstracts external autonomous agent execution platforms
// (e.g. Multica) whose issue/run records can be synced into Lagrangian.
type AgentOrchestrator interface {
	Component
	TestConnection(ctx context.Context) (string, error)
	SyncRuns(ctx context.Context, opts ExternalRunSyncOptions) ([]ExternalRunRecord, error)
}

// OrchestratorDispatcher is an optional capability implemented by
// AgentOrchestrator drivers that support dispatching standardized tasks back
// into the external orchestration platform.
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

// OrchestratorReplier is an optional AgentOrchestrator extension for platforms
// that support reading issue comments, posting user feedback, and resuming
// blocked/review issues from Lagrangian (e.g. via chat bots).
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

// WikiProvider abstracts external Wiki / documentation platforms (e.g. Confluence)
// for both space/subtree local mirroring and online search/read/create/update.
// Delete is intentionally excluded from the contract to prevent destructive writes.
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
