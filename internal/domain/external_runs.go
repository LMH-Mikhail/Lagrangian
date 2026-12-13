package domain

import "time"

// ExternalRun records an execution run synced from an external agent
// orchestration platform (e.g. Multica) so it is visible alongside local
// AutoRuns and flows into daily progress digests and periodic work reports.
type ExternalRun struct {
	ID              string    `json:"id"`
	ConnectionID    string    `json:"connection_id"`
	Provider        string    `json:"provider"` // e.g. "multica"
	WorkspaceName   string    `json:"workspace_name,omitempty"`
	ExternalIssueID string    `json:"external_issue_id,omitempty"`
	ExternalKey     string    `json:"external_key,omitempty"`
	ExternalRunID   string    `json:"external_run_id"`
	ParentKey       string    `json:"parent_key,omitempty"`
	ProjectName     string    `json:"project_name,omitempty"`
	AgentName       string    `json:"agent_name,omitempty"`
	Title           string    `json:"title"`
	IssueStatus     string    `json:"issue_status,omitempty"`
	RunStatus       string    `json:"run_status"` // "queued" | "running" | "succeeded" | "failed" | "canceled"
	StartedAt       string    `json:"started_at,omitempty"`
	CompletedAt     string    `json:"completed_at,omitempty"`
	DurationSec     int       `json:"duration_sec"`
	ResultSummary   string    `json:"result_summary,omitempty"`
	ErrorMessage    string    `json:"error_message,omitempty"`
	WebURL          string    `json:"web_url,omitempty"`
	TaskID          string    `json:"task_id,omitempty"`
	TaskTitle       string    `json:"task_title,omitempty"` // populated on read via LEFT JOIN tasks
	LinkSource      string    `json:"link_source,omitempty"` // "" | "auto" | "manual"
	SyncedAt        time.Time `json:"synced_at"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

type ExternalRunSyncResult struct {
	ConnectionID string   `json:"connection_id,omitempty"`
	Connections  int      `json:"connections"`
	Fetched      int      `json:"fetched"`
	Upserted     int      `json:"upserted"`
	AutoLinked   int      `json:"auto_linked"`
	Errors       []string `json:"errors,omitempty"`
	SyncedAt     string   `json:"synced_at"`
}
