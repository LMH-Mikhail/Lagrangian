package domain

import "time"

// BoundTaskRef links a discovered workspace repository back to a Lagrangian task.
type BoundTaskRef struct {
	TaskID     string `json:"task_id"`
	TaskTitle  string `json:"task_title"`
	TaskStatus string `json:"task_status"`
	BranchName string `json:"branch_name"`
}

// RepoSource configures one repository discovery source for the workspace_repo component.
// Mode:
//   - "workstation":  remote workstation scanned via lagrangian-agent
//   - "server_local": directories directly on the lagrangian-server host
//   - "remote_host":  remote GitLab / GitHub projects via a configured CodeHost connection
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

// WorkspaceRepo represents a discovered Git repository from a workstation, server host, or remote code host.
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

// ProjectSetting persists project-level preferences (such as a manually pinned main branch).
type ProjectSetting struct {
	ProjectKey    string    `json:"project_key"`
	ProjectName   string    `json:"project_name"`
	DefaultBranch string    `json:"default_branch"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// WorkstationWorkspaceConfig defines which directories a workstation scans for Git repositories.
type WorkstationWorkspaceConfig struct {
	WorkstationID string    `json:"workstation_id"`
	Roots         []string  `json:"roots"`
	MaxDepth      int       `json:"max_depth"`
	ExcludeNames  []string  `json:"exclude_names"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// PrepareRepoTarget represents one repo+branch target inside a batch prepare_task branch action.
type PrepareRepoTarget struct {
	RepoPath   string `json:"repo_path"`
	RepoName   string `json:"repo_name"`
	BranchName string `json:"branch_name"`
}

// BranchActionParams holds structured parameters for a previewed/queued Git branch action.
type BranchActionParams struct {
	TargetBranch string              `json:"target_branch,omitempty"`
	BaseRef      string              `json:"base_ref,omitempty"`
	PushRemote   bool                `json:"push_remote,omitempty"`
	TaskID       string              `json:"task_id,omitempty"`
	Items        []PrepareRepoTarget `json:"items,omitempty"`
}

// BranchActionJob tracks a previewed, locally executed, or remotely dispatched Git branch action.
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
