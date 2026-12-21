package domain

import "time"

// --- Unified Multi-LLM Router ---

type LLMProfile struct {
	ID              string            `json:"id"`
	Name            string            `json:"name"`
	Driver          string            `json:"driver"` // "openai_compat" | "ollama" | "cli_command"
	BaseURL         string            `json:"base_url"`
	Model           string            `json:"model"`
	SecretRef       string            `json:"-"`
	HasSecret       bool              `json:"has_secret"`
	CommandTemplate string            `json:"command_template,omitempty"`
	TimeoutSec      int               `json:"timeout_sec"`
	Temperature     float64           `json:"temperature"`
	MaxTokens       int               `json:"max_tokens"`
	SupportsTools   bool              `json:"supports_tools"`
	Enabled         bool              `json:"enabled"`
	Options         map[string]string `json:"options,omitempty"`
	LastError       string            `json:"last_error,omitempty"`
	LastTestedAt    *time.Time        `json:"last_tested_at,omitempty"`
	CreatedAt       time.Time         `json:"created_at"`
	UpdatedAt       time.Time         `json:"updated_at"`
}

type LLMRoute struct {
	Scenario          string    `json:"scenario"` // "report" | "bot" | "digest" | "knowledge_qa"
	ProfileID         string    `json:"profile_id"`
	FallbackProfileID string    `json:"fallback_profile_id"`
	UpdatedAt         time.Time `json:"updated_at"`
}

type LLMTestResult struct {
	OK        bool   `json:"ok"`
	Model     string `json:"model"`
	LatencyMS int64  `json:"latency_ms"`
	Preview   string `json:"preview,omitempty"`
	Error     string `json:"error,omitempty"`
}

// --- Configurable Report Engine ---

// ReportPeriodRule defines custom statistical date-window resolution for
// period_type="custom" report configs (both cron-triggered and manual).
type ReportPeriodRule struct {
	Mode         string `json:"mode,omitempty"`          // "rolling_days" | "natural"
	Days         int    `json:"days,omitempty"`          // rolling_days: 1..365 (inclusive of end day)
	Preset       string `json:"preset,omitempty"`        // natural: "this_week" | "last_week" | "this_month" | "last_month" | "weekday_range"
	StartWeekday int    `json:"start_weekday,omitempty"` // weekday_range: 1=Mon..7=Sun
	EndWeekday   int    `json:"end_weekday,omitempty"`   // weekday_range: 0=trigger day, 1=Mon..7=Sun
}

type ReportConfig struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	PeriodType     string            `json:"period_type"` // "daily" | "weekly" | "custom"
	PeriodRule     *ReportPeriodRule `json:"period_rule,omitempty"`
	Sources        []string          `json:"sources"` // "tasks" | "commits" | "remote_links" | "agent_threads" | "knowledge"
	ExcludeTaskIDs []string          `json:"exclude_task_ids,omitempty"`
	ExcludeTags    []string          `json:"exclude_tags,omitempty"`
	Template       string            `json:"template"`
	LLMProfileID   string            `json:"llm_profile_id"`
	VerifyFacts    bool              `json:"verify_facts"`
	CronExpr       string            `json:"cron_expr"`
	BotRole        string            `json:"bot_role"`
	Enabled        bool              `json:"enabled"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
}

type ReportEvidenceSummary struct {
	TasksCount        int      `json:"tasks_count"`
	ProgressCount     int      `json:"progress_count"`
	CommitsCount      int      `json:"commits_count"`
	RemoteLinksCount  int      `json:"remote_links_count"`
	AgentThreadsCount int      `json:"agent_threads_count"`
	KnowledgeCount    int      `json:"knowledge_count"`
	KnownTaskTitles   []string `json:"known_task_titles,omitempty"`
	KnownCommitSHAs   []string `json:"known_commit_shas,omitempty"`
	KnownRemoteKeys   []string `json:"known_remote_keys,omitempty"`
}

type FactCheckResult struct {
	Enabled          bool     `json:"enabled"`
	Passed           bool     `json:"passed"`
	VerifiedItems    int      `json:"verified_items"`
	Warnings         []string `json:"warnings,omitempty"`
	ManuallyApproved bool     `json:"manually_approved,omitempty"`
	ApprovedAt       string   `json:"approved_at,omitempty"`
	DispatchBlocked  bool     `json:"dispatch_blocked,omitempty"`
	BlockedReason    string   `json:"blocked_reason,omitempty"`
}

type ReportSnapshot struct {
	ID           string                `json:"id"`
	ConfigID     string                `json:"config_id"`
	Title        string                `json:"title"`
	PeriodStart  string                `json:"period_start"` // YYYY-MM-DD
	PeriodEnd    string                `json:"period_end"`   // YYYY-MM-DD
	Sources      []string              `json:"sources"`
	Evidence     ReportEvidenceSummary `json:"evidence"`
	RenderedMD   string                `json:"rendered_md"`
	LLMProfileID string                `json:"llm_profile_id,omitempty"`
	LLMModel     string                `json:"llm_model,omitempty"`
	FactCheck    FactCheckResult       `json:"fact_check"`
	Status       string                `json:"status"` // "completed" | "fallback"
	CreatedAt    time.Time             `json:"created_at"`
}

type ReportGenerationStep struct {
	Key        string `json:"key"`
	Label      string `json:"label"`
	Status     string `json:"status"` // "pending" | "running" | "done" | "skipped" | "failed" | "canceled"
	Detail     string `json:"detail,omitempty"`
	StartedAt  string `json:"started_at,omitempty"`
	FinishedAt string `json:"finished_at,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
}

type ReportGenerationJob struct {
	ID           string                 `json:"id"`
	ConfigID     string                 `json:"config_id,omitempty"`
	Title        string                 `json:"title"`
	Trigger      string                 `json:"trigger"` // "manual" | "cron" | "bot" | "api"
	PeriodStart  string                 `json:"period_start,omitempty"`
	PeriodEnd    string                 `json:"period_end,omitempty"`
	Status       string                 `json:"status"` // "running" | "completed" | "fallback" | "failed" | "canceled"
	CurrentStage string                 `json:"current_stage"`
	ProgressPct  int                    `json:"progress_pct"`
	Steps        []ReportGenerationStep `json:"steps"`
	Logs         []string               `json:"logs,omitempty"`
	Evidence     *ReportEvidenceSummary `json:"evidence,omitempty"`
	LLMModel     string                 `json:"llm_model,omitempty"`
	SnapshotID   string                 `json:"snapshot_id,omitempty"`
	Error        string                 `json:"error,omitempty"`
	StartedAt    time.Time              `json:"started_at"`
	UpdatedAt    time.Time              `json:"updated_at"`
	FinishedAt   *time.Time             `json:"finished_at,omitempty"`
}

// --- Multi-Bot Channel, Router & Outbox ---

type BotInstance struct {
	ID              string            `json:"id"`
	Name            string            `json:"name"`
	Driver          string            `json:"driver"` // "wecom_aibot" | "wecom_webhook" | "wecom_app" | "generic_webhook"
	SecretRef       string            `json:"-"`
	HasSecret       bool              `json:"has_secret"`
	Roles           []string          `json:"roles"` // e.g. "inspection", "task_entry", "digest", "report"
	Options         map[string]string `json:"options,omitempty"`
	Enabled         bool              `json:"enabled"`
	Status          string            `json:"status"` // "online" | "idle" | "degraded" | "disabled"
	LastHeartbeatAt *time.Time        `json:"last_heartbeat_at,omitempty"`
	LastError       string            `json:"last_error,omitempty"`
	CreatedAt       time.Time         `json:"created_at"`
	UpdatedAt       time.Time         `json:"updated_at"`
}

type BotRoute struct {
	ID        string            `json:"id"`
	BotID     string            `json:"bot_id"` // optional: empty routes to all enabled bots with matching Role
	Name      string            `json:"name"`
	Role      string            `json:"role"`
	EventKind string            `json:"event_kind"` // "inspection" | "nightly_digest" | "report" | "task_alert" | "inbound_command"
	CronExpr  string            `json:"cron_expr"`
	Filter    map[string]string `json:"filter,omitempty"`
	Enabled   bool              `json:"enabled"`
	LastRunAt *time.Time        `json:"last_run_at,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
	UpdatedAt time.Time         `json:"updated_at"`
}

type OutboxMessage struct {
	ID          string     `json:"id"`
	BotID       string     `json:"bot_id"`
	BotName     string     `json:"bot_name,omitempty"`
	Role        string     `json:"role"`
	Target      string     `json:"target"`
	Title       string     `json:"title"`
	ContentMD   string     `json:"content_md"`
	DedupeKey   string     `json:"dedupe_key,omitempty"`
	Status      string     `json:"status"` // "pending" | "sent" | "failed" | "dead"
	Attempts    int        `json:"attempts"`
	MaxAttempts int        `json:"max_attempts"`
	NextRetryAt *time.Time `json:"next_retry_at,omitempty"`
	LastError   string     `json:"last_error,omitempty"`
	SentAt      *time.Time `json:"sent_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

type BotInboundResult struct {
	BotID   string `json:"bot_id"`
	BotName string `json:"bot_name"`
	Intent  string `json:"intent"`
	ReplyMD string `json:"reply_md"`
	Handled bool   `json:"handled"`
}

type BotChatMessage struct {
	ID        string    `json:"id"`
	BotID     string    `json:"bot_id"`
	SenderID  string    `json:"sender_id"`
	Role      string    `json:"role"` // "user" | "assistant"
	Content   string    `json:"content"`
	CreatedAt time.Time `json:"created_at"`
}

type BotPendingAction struct {
	ID            string     `json:"id"`
	ShortCode     string     `json:"short_code"` // e.g. "C1", "C2"
	BotID         string     `json:"bot_id"`
	SenderID      string     `json:"sender_id"`
	ActionType    string     `json:"action_type"` // "delete_task" | "delete_progress" | "cancel_auto_run" | "cancel_auto_run_batch" | "cleanup_run_worktree" | "branch_action"
	TargetSummary string     `json:"target_summary"`
	PayloadJSON   string     `json:"payload_json"`
	PreviewMD     string     `json:"preview_md"`
	Status        string     `json:"status"` // "pending" | "confirmed" | "canceled" | "expired"
	ResultMD      string     `json:"result_md,omitempty"`
	ExpiresAt     time.Time  `json:"expires_at"`
	CreatedAt     time.Time  `json:"created_at"`
	ResolvedAt    *time.Time `json:"resolved_at,omitempty"`
}

type OutboxFlushResult struct {
	Processed int `json:"processed"`
	Sent      int `json:"sent"`
	Failed    int `json:"failed"`
	Dead      int `json:"dead"`
}
