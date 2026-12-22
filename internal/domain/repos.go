// repos.go 定义工作区代码仓库发现源（本地/远端工作站/远端代码托管）、仓库实时状态快照、
// 项目级主分支偏好以及 Safe Git 分支预览与派发作业（BranchActionJob）领域模型。
package domain

import "time"

// BoundTaskRef 记录已发现的工作区仓库反查到的关联任务及绑定分支。
type BoundTaskRef struct {
	TaskID     string `json:"task_id"`
	TaskTitle  string `json:"task_title"`
	TaskStatus string `json:"task_status"`
	BranchName string `json:"branch_name"`
}

// RepoSource 配置一个代码仓库发现来源：
//   - "workstation"：通过远端 lagrangian-agent 扫描开发机目录；
//   - "server_local"：直接扫描 lagrangian-server 宿主机本地目录；
//   - "remote_host"：通过已配置的 CodeHost 连接拉取远端 GitLab / GitHub 项目。
type RepoSource struct {
	ID               string     `json:"id"`
	Name             string     `json:"name"`
	Mode             string     `json:"mode"` // "workstation" | "server_local" | "remote_host"
	WorkstationID    string     `json:"workstation_id,omitempty"`
	WorkstationName  string     `json:"workstation_name,omitempty"`
	ConnectionID     string     `json:"connection_id,omitempty"`
	ConnectionName   string     `json:"connection_name,omitempty"`
	ConnectionDriver string     `json:"connection_driver,omitempty"`
	Roots            []string   `json:"roots"`
	MaxDepth         int        `json:"max_depth"`
	ExcludeNames     []string   `json:"exclude_names"`
	SearchFilter     string     `json:"search_filter"`
	SelectedProjects []string   `json:"selected_projects"`
	Enabled          bool       `json:"enabled"`
	RepoCount        int        `json:"repo_count,omitempty"`
	LastSyncedAt     *time.Time `json:"last_synced_at,omitempty"`
	LastError        string     `json:"last_error,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

// WorkspaceRepo 表示已发现的单个 Git 仓库快照（分支、工作区脏状态、领先/落后计数及最新提交）。
type WorkspaceRepo struct {
	ID                string         `json:"id"`
	SourceMode        string         `json:"source_mode"` // "workstation" | "server_local" | "remote_host"
	SourceID          string         `json:"source_id,omitempty"`
	ConnectionID      string         `json:"connection_id,omitempty"`
	WebURL            string         `json:"web_url,omitempty"`
	WorkstationID     string         `json:"workstation_id"`
	WorkstationName   string         `json:"workstation_name,omitempty"`
	Name              string         `json:"name"`
	RelPath             string         `json:"rel_path"`
	RepoPath            string         `json:"repo_path"`
	Branch              string         `json:"branch"`
	DefaultBranch       string         `json:"default_branch,omitempty"`
	DefaultBranchSource string         `json:"default_branch_source,omitempty"` // "manual" | "auto"
	Dirty               bool           `json:"dirty"`
	Staged            int            `json:"staged"`
	Modified          int            `json:"modified"`
	Untracked         int            `json:"untracked"`
	Ahead             int            `json:"ahead"`
	Behind            int            `json:"behind"`
	LastCommitSHA     string         `json:"last_commit_sha"`
	LastCommitDate    string         `json:"last_commit_date"`
	LastCommitSubject string         `json:"last_commit_subject"`
	RemoteURL         string         `json:"remote_url"`
	LocalBranches     []string       `json:"local_branches"`
	RemoteBranches    []string       `json:"remote_branches"`
	Error             string         `json:"error,omitempty"`
	BoundTasks        []BoundTaskRef `json:"bound_tasks,omitempty"`
	SyncedAt          time.Time      `json:"synced_at"`
	UpdatedAt         time.Time      `json:"updated_at"`
}

// ProjectSetting 持久化项目级偏好设置（如人工锁定的默认主分支，优先级高于自动探测）。
type ProjectSetting struct {
	ProjectKey    string    `json:"project_key"`
	ProjectName   string    `json:"project_name"`
	DefaultBranch string    `json:"default_branch"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// WorkstationWorkspaceConfig 定义特定工作站节点用于扫描 Git 仓库的根目录、递归深度与排除列表。
type WorkstationWorkspaceConfig struct {
	WorkstationID string    `json:"workstation_id"`
	Roots         []string  `json:"roots"`
	MaxDepth      int       `json:"max_depth"`
	ExcludeNames  []string  `json:"exclude_names"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// PrepareRepoTarget 表示批量 prepare_task 分支作业中的单个仓库与目标分支项。
type PrepareRepoTarget struct {
	RepoPath   string `json:"repo_path"`
	RepoName   string `json:"repo_name"`
	BranchName string `json:"branch_name"`
}

// BranchActionParams 保存一次 Safe Git 预览或排队的分支操作结构化参数。
type BranchActionParams struct {
	TargetBranch string              `json:"target_branch,omitempty"`
	BaseRef      string              `json:"base_ref,omitempty"`
	PushRemote   bool                `json:"push_remote,omitempty"`
	TaskID       string              `json:"task_id,omitempty"`
	Items        []PrepareRepoTarget `json:"items,omitempty"`
}

// BranchActionJob 追踪 Safe Git 分支操作的完整生命周期（先预览命令并设有效期，再确认本地执行或派发远端节点）。
type BranchActionJob struct {
	ID              string             `json:"id"`
	WorkstationID   string             `json:"workstation_id"`
	WorkstationName string             `json:"workstation_name,omitempty"`
	RepoPath        string             `json:"repo_path"`
	RepoName        string             `json:"repo_name"`
	Operation       string             `json:"operation"` // "fetch" | "switch_existing" | "create_branch" | "prepare_task"
	Params          BranchActionParams `json:"params"`
	Commands        []string           `json:"commands"`
	Description     string             `json:"description"`
	Status          string             `json:"status"` // "preview" | "queued" | "running" | "succeeded" | "failed" | "expired"
	Output          string             `json:"output,omitempty"`
	ErrorMsg        string             `json:"error_msg,omitempty"`
	ExpiresAt       time.Time          `json:"expires_at"`
	CreatedAt       time.Time          `json:"created_at"`
	UpdatedAt       time.Time          `json:"updated_at"`
	FinishedAt      *time.Time         `json:"finished_at,omitempty"`
}
