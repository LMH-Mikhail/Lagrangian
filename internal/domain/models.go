// Package domain 定义跨核心服务（core）、存储层（storage）、HTTP API 与可插拔组件共享的纯业务领域实体。
// 本文件承载工作站节点、核心任务（Task / Subtask / Progress / Attachment）、Git 提交绑定与 Rebase 对账、
// 以及四环星轨视图（Orbit）数据结构。
package domain

import "time"

// WorkstationNode 表示接入 Lagrangian 的任意开发机或宿主节点（macOS/Windows/Linux），
// 消除对单一设备的假设，统一支持本地直连（local_direct）与远端推送（remote_push）两种接入形态。
type WorkstationNode struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	Mode            string    `json:"mode"` // "local_direct" | "remote_push"
	OS              string    `json:"os"`   // "linux" | "darwin" | "windows"
	Arch            string    `json:"arch"` // "amd64" | "arm64"
	AgentVersion    string    `json:"agent_version"`
	LastHeartbeatAt time.Time `json:"last_heartbeat_at"`
	CreatedAt       time.Time `json:"created_at"`
}

// TaskAutoScope 配置单个任务的外部工单自动归类匹配规则与默认自主执行参数。
type TaskAutoScope struct {
	Enabled           bool            `json:"enabled"`
	IssuePrefixes     []string        `json:"issue_prefixes,omitempty"`
	TitleKeywords     []string        `json:"title_keywords,omitempty"`
	ActionMode        string          `json:"action_mode,omitempty"` // "link_only" | "confirm_bot" | "auto_enqueue"
	DefaultTemplateID string          `json:"default_template_id,omitempty"`
	DefaultRunnerID   string          `json:"default_runner_id,omitempty"`
	DefaultRepos      []RunRepoTarget `json:"default_repos,omitempty"`
	ExtraContext      string          `json:"extra_context,omitempty"`
}

// TaskLiveSnapshot 保存基于任务全量工程证据生成的防抖实时态势快照。
type TaskLiveSnapshot struct {
	Summary             string   `json:"summary"`
	CompletedItems      []string `json:"completed_items"`
	PendingItems        []string `json:"pending_items"`
	Blockers            []string `json:"blockers"`
	NextActions         []string `json:"next_actions"`
	UpdatedAt           string   `json:"updated_at"`
	UsedAI              bool     `json:"used_ai"`
	EvidenceFingerprint string   `json:"evidence_fingerprint,omitempty"`
}

// TaskSubtask 表示任务下属的可追踪子项，支持人工维护与规则/AI 自动派生（ManualLocked 为 true 时自动同步不覆盖）。
type TaskSubtask struct {
	ID           string            `json:"id"`
	TaskID       string            `json:"task_id"`
	DedupKey     string            `json:"dedup_key,omitempty"`
	Title        string            `json:"title"`
	Category     string            `json:"category"` // "code_mr" | "issue" | "verification" | "deployment" | "investigation" | "general"
	Status       string            `json:"status"`   // "todo" | "in_progress" | "blocked" | "done" | "canceled"
	Detail       string            `json:"detail,omitempty"`
	Source       string            `json:"source"` // "manual" | "auto_rule" | "auto_ai"
	SourceRef    map[string]string `json:"source_ref,omitempty"`
	ManualLocked bool              `json:"manual_locked"`
	Deleted      bool              `json:"deleted,omitempty"`
	SortOrder    int               `json:"sort_order"`
	CreatedAt    time.Time         `json:"created_at"`
	UpdatedAt    time.Time         `json:"updated_at"`
	CompletedAt  *time.Time        `json:"completed_at,omitempty"`
}

// Task 是平台核心的一级聚合实体，串联进展日志、关联仓库分支、提交记录、外部工单与 Agent 对话。
type Task struct {
	ID                    string            `json:"id"`
	Title                 string            `json:"title"`
	Description           string            `json:"description"`
	Status                string            `json:"status"`
	Priority              string            `json:"priority"` // "low" | "medium" | "high" | "urgent"
	NextAction            string            `json:"next_action"`
	Blocker               string            `json:"blocker"`
	ResumeCondition       string            `json:"resume_condition"`
	Tags                  []string          `json:"tags"`
	DueDate               string            `json:"due_date"` // YYYY-MM-DD or empty
	ProductLine           string            `json:"product_line,omitempty"`
	AutoScope             *TaskAutoScope    `json:"auto_scope,omitempty"`
	LiveSnapshot          *TaskLiveSnapshot `json:"live_snapshot,omitempty"`
	LiveSnapshotUpdatedAt string            `json:"live_snapshot_updated_at,omitempty"`
	AutoManaged           bool              `json:"auto_managed,omitempty"`
	StatusLockedAt        string            `json:"status_locked_at,omitempty"`
	Archived              bool              `json:"archived"`
	CreatedAt             time.Time         `json:"created_at"`
	UpdatedAt             time.Time         `json:"updated_at"`
	CompletedAt           *time.Time        `json:"completed_at,omitempty"`

	// Aggregated counts populated on list queries
	ProgressCount   int `json:"progress_count,omitempty"`
	CommitCount     int `json:"commit_count,omitempty"`
	RepoCount       int `json:"repo_count,omitempty"`
	AttachmentCount int `json:"attachment_count,omitempty"`
	SubtaskTotal    int `json:"subtask_total,omitempty"`
	SubtaskDone     int `json:"subtask_done,omitempty"`
	SubtaskBlocked  int `json:"subtask_blocked,omitempty"`
	OpenMRCount     int `json:"open_mr_count,omitempty"`
}

// TaskDetail 聚合单个任务的完整详情视图（任务本体、子任务、进展、附件、仓库、提交、外部链接与对话线索）。
type TaskDetail struct {
	Task         Task            `json:"task"`
	Subtasks     []TaskSubtask   `json:"subtasks"`
	Progress     []ProgressEntry `json:"progress"`
	Attachments  []Attachment    `json:"attachments"`
	Repos        []RepoBinding   `json:"repos"`
	Commits      []CommitLink    `json:"commits"`
	RemoteLinks  []RemoteLink    `json:"remote_links"`
	AgentThreads []AgentThread   `json:"agent_threads"`
}

// ProgressEntry 记录任务在特定日期的进展条目，支持 DedupKey 幂等更新与 EvidenceFingerprint 变更防抖。
type ProgressEntry struct {
	ID                  string       `json:"id"`
	TaskID              string       `json:"task_id"`
	Title               string       `json:"title"`
	Body                string       `json:"body"`
	OccurredOn          string       `json:"occurred_on"`                    // YYYY-MM-DD
	Source              string       `json:"source"`                         // "manual" | "auto_sync" | "auto_digest" | "mcp" | "auto_runner" | "bot" | "system"
	DedupKey            string       `json:"dedup_key,omitempty"`            // e.g. "auto:2026-12-08" or "mcp:<step_key>"
	EvidenceFingerprint string       `json:"evidence_fingerprint,omitempty"` // hash of underlying signals covered by this entry
	CreatedAt           time.Time    `json:"created_at"`
	UpdatedAt           time.Time    `json:"updated_at"`
	Attachments         []Attachment `json:"attachments,omitempty"`
}

// Attachment 表示归属任务或某条进展的本地受管文件附件（StorageRelPath 不对外暴露）。
type Attachment struct {
	ID             string    `json:"id"`
	TaskID         string    `json:"task_id"`
	ProgressID     string    `json:"progress_id,omitempty"`
	Filename       string    `json:"filename"`
	MimeType       string    `json:"mime_type"`
	SizeBytes      int64     `json:"size_bytes"`
	SHA256         string    `json:"sha256"`
	StorageRelPath string    `json:"-"`
	DownloadURL    string    `json:"download_url"`
	CreatedAt      time.Time `json:"created_at"`
}

// RepoBinding 表示任务与指定工作站下某个 Git 仓库及开发分支的绑定关系。
type RepoBinding struct {
	ID            string    `json:"id"`
	TaskID        string    `json:"task_id"`
	WorkstationID string    `json:"workstation_id,omitempty"`
	RepoName      string    `json:"repo_name"`
	RepoPath      string    `json:"repo_path"`
	BranchName    string    `json:"branch_name"`
	RemoteURL     string    `json:"remote_url"`
	CreatedAt     time.Time `json:"created_at"`
}

// CommitLink 记录绑定至任务的 Git 提交，携带稳定的 PatchID 并在 Rebase 重写后通过 SupersededBy 指向新提交 SHA。
type CommitLink struct {
	ID           string    `json:"id"`
	TaskID       string    `json:"task_id"`
	RepoName     string    `json:"repo_name"`
	BranchName   string    `json:"branch_name"`
	SHA          string    `json:"sha"`
	Title        string    `json:"title"`
	Author       string    `json:"author"`
	CommittedAt  string    `json:"committed_at"`
	PatchID      string    `json:"patch_id"`
	Source       string    `json:"source"` // "manual" | "auto" | "rebase"
	SupersededBy string    `json:"superseded_by,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

// CommitCandidate 表示扫描工作区分支后待用户确认或自动绑定的候选提交。
type CommitCandidate struct {
	RepoName     string `json:"repo_name"`
	RepoPath     string `json:"repo_path"`
	BranchName   string `json:"branch_name"`
	SHA          string `json:"sha"`
	Title        string `json:"title"`
	Author       string `json:"author"`
	CommittedAt  string `json:"committed_at"`
	PatchID      string `json:"patch_id"`
	AlreadyBound bool   `json:"already_bound"`
	Superseded   bool   `json:"superseded"`
	BoundTaskID  string `json:"bound_task_id,omitempty"`
}

// ReconcileReplacement 记录一次 Rebase 之后通过 Patch-ID 匹配完成的旧 SHA → 新 SHA 无痛替换。
type ReconcileReplacement struct {
	RepoName   string `json:"repo_name"`
	BranchName string `json:"branch_name"`
	OldSHA     string `json:"old_sha"`
	NewSHA     string `json:"new_sha"`
	Title      string `json:"title"`
	PatchID    string `json:"patch_id"`
}

// ReconcileResult 汇总一轮 Rebase 提交对账的扫描分支数、替换清单与告警信息。
type ReconcileResult struct {
	ScannedBranches int                    `json:"scanned_branches"`
	Replaced        []ReconcileReplacement `json:"replaced"`
	Warnings        []string               `json:"warnings"`
}

// OrbitNode 表示星轨四环视图中的单个可交互节点：
// 第 1 环=任务，第 2 环=外部工单，第 3 环=代码项目，第 4 环=组件/节点。
type OrbitNode struct {
	ID       string            `json:"id"`
	Ring     int               `json:"ring"` // 1 = tasks, 2 = issues, 3 = projects, 4 = components
	Kind     string            `json:"kind"` // "task" | "issue" | "project" | "component"
	Label    string            `json:"label"`
	Subtitle string            `json:"subtitle"`
	Status   string            `json:"status"`
	Color    string            `json:"color"`
	Meta     map[string]string `json:"meta,omitempty"`
}

// OrbitEdge 表示星轨视图中任务、工单与项目之间的关联连线。
type OrbitEdge struct {
	FromID string `json:"from_id"`
	ToID   string `json:"to_id"`
	Kind   string `json:"kind"` // "task_issue" | "task_project"
	Branch string `json:"branch,omitempty"`
}

// OrbitSnapshot 封装星轨工作台渲染所需的完整节点、连线与汇总指标快照。
type OrbitSnapshot struct {
	CenterLabel string      `json:"center_label"`
	Mode        string      `json:"mode"`
	HostOS      string      `json:"host_os"`
	Nodes       []OrbitNode `json:"nodes"`
	Edges       []OrbitEdge `json:"edges,omitempty"`
	Stats       OrbitStats  `json:"stats"`
}

// OrbitStats 提供星轨中心展示的关键工作台聚合统计。
type OrbitStats struct {
	TotalTasks            int `json:"total_tasks"`
	ActiveTasks           int `json:"active_tasks"`
	BlockedTasks          int `json:"blocked_tasks"`
	BoundRepos            int `json:"bound_repos"`
	ActiveCommits         int `json:"active_commits"`
	ConnectedWorkstations int `json:"connected_workstations"`
	EnabledComponents     int `json:"enabled_components"`
	TotalComponents       int `json:"total_components"`
}
