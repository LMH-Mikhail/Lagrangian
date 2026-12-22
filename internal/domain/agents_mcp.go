package domain

import "time"

// AgentThread stores the centrally synced index and redacted summary of a
// Codex or Antigravity conversation from either local_direct or remote_push.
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

// AgentMessage stores a single complete human-AI turn (full prompt or full
// assistant reply) with optional compact tool_summary.
type AgentMessage struct {
	ID          string    `json:"id"`
	ThreadID    string    `json:"thread_id"`
	Seq         int       `json:"seq"`
	Role        string    `json:"role"` // "user" | "assistant"
	Content     string    `json:"content"`
	ToolSummary string    `json:"tool_summary,omitempty"`
	OccurredAt  time.Time `json:"occurred_at"`
}

// EvidenceItem represents a structured clue extracted from an Agent conversation.
type EvidenceItem struct {
	ID         string    `json:"id"`
	ThreadID   string    `json:"thread_id"`
	Kind       string    `json:"kind"` // "summary" | "decision" | "command" | "file_change" | "artifact"
	Title      string    `json:"title"`
	Snippet    string    `json:"snippet"`
	OccurredAt time.Time `json:"occurred_at"`
	CreatedAt  time.Time `json:"created_at"`
}

type AgentThreadDetail struct {
	Thread        AgentThread    `json:"thread"`
	Messages      []AgentMessage `json:"messages"`
	Evidence      []EvidenceItem `json:"evidence"`
	LinkedTaskIDs []string       `json:"linked_task_ids"`
}

// WorkstationAgentSource represents a single AgentSource (Codex / Antigravity)
// owned by a specific WorkstationNode and authoritative on the server.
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

// WorkstationSummary enriches WorkstationNode with live online status,
// per-source thread breakdown, and the node's own authoritative sources.
type WorkstationSummary struct {
	WorkstationNode
	Online       bool                     `json:"online"`
	Status       string                   `json:"status"` // "online" | "offline" | "pending"
	ThreadCount  int                      `json:"thread_count"`
	SourceCounts map[string]int           `json:"source_counts"`
	Sources      []WorkstationAgentSource `json:"sources"`
}

type PushedEvidenceItem struct {
	Kind       string    `json:"kind"`
	Title      string    `json:"title"`
	Snippet    string    `json:"snippet"`
	OccurredAt time.Time `json:"occurred_at"`
}

type PushedAgentMessage struct {
	Seq         int       `json:"seq"`
	Role        string    `json:"role"` // "user" | "assistant"
	Content     string    `json:"content"`
	ToolSummary string    `json:"tool_summary,omitempty"`
	OccurredAt  time.Time `json:"occurred_at"`
}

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

type PushedGitRepo struct {
	RepoName   string            `json:"repo_name"`
	RepoPath   string            `json:"repo_path"`
	BranchName string            `json:"branch_name"`
	RemoteURL  string            `json:"remote_url"`
	Commits    []PushedGitCommit `json:"commits,omitempty"`
}

type PushedGitCommit struct {
	SHA         string `json:"sha"`
	Title       string `json:"title"`
	Author      string `json:"author"`
	AuthorEmail string `json:"author_email,omitempty"`
	CommittedAt string `json:"committed_at"`
	PatchID     string `json:"patch_id"`
}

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

// MCPClient represents an independent API token credential scoped exclusively
// to the MCP gateway (/mcp and /api/v1/mcp). Only the SHA-256 hash is persisted.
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

// MCPClientCreated is returned once when creating or rotating an MCP client token.
type MCPClientCreated struct {
	MCPClient
	Token string `json:"token"`
}
