// external_runs.go 定义外部 Agent 编排平台（L4 外部运行器/编排器）同步回来的执行记录模型，
// 使其与本地 AutoRun 并列呈现，并统一汇入每日进展摘要与周期性工作报告。
package domain

import "time"

// ExternalRun 表示从外部编排平台同步的单次 Agent 执行记录及与本地任务的关联状态。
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

// ExternalRunSyncResult 汇总单次或全量外部执行记录同步的拉取数、入库数、自动关联数与错误信息。
type ExternalRunSyncResult struct {
	ConnectionID string   `json:"connection_id,omitempty"`
	Connections  int      `json:"connections"`
	Fetched      int      `json:"fetched"`
	Upserted     int      `json:"upserted"`
	AutoLinked   int      `json:"auto_linked"`
	Errors       []string `json:"errors,omitempty"`
	SyncedAt     string   `json:"synced_at"`
}
