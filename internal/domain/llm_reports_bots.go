// llm_reports_bots.go 定义多模型路由（LLMProfile / LLMRoute）、可配置工作报告引擎（ReportConfig / Snapshot / Job）
// 以及多渠道聊天机器人（BotInstance / BotRoute / Outbox / 二次确认动作）领域模型。
// 职责边界约束：
// 1. ReportConfig 拥有工作报告的唯一 Cron 计划、事实核验阻断与快照存档；
// 2. BotRoute 承载实时巡检/告警的独立 Cron，以及对 ReportConfig 定时完成事件的订阅投递（不设重复 Cron）；
// 3. 所有敏感凭据均通过 SecretRef（json:"-"）引用加密凭据库，绝不以明文返回前端。
package domain

import "time"

// --- 统一多 LLM 路由 ---

// LLMProfile 描述一个可复用的大模型接入配置（OpenAI 兼容接口、Ollama 或外部 CLI 桥接）。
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

// LLMRoute 将业务场景（report / bot / digest / knowledge_qa）绑定到主用及备用 LLMProfile。
type LLMRoute struct {
	Scenario          string    `json:"scenario"` // "report" | "bot" | "digest" | "knowledge_qa"
	ProfileID         string    `json:"profile_id"`
	FallbackProfileID string    `json:"fallback_profile_id"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// LLMTestResult 记录一次模型连通性探测的耗时、输出预览或错误信息。
type LLMTestResult struct {
	OK        bool   `json:"ok"`
	Model     string `json:"model"`
	LatencyMS int64  `json:"latency_ms"`
	Preview   string `json:"preview,omitempty"`
	Error     string `json:"error,omitempty"`
}

// --- 可配置工作报告引擎 ---

// ReportPeriodRule 为 period_type="custom" 的工作报告模板定义灵活的统计日期窗口解析规则
// （支持滚动天数与自然周/月/自定义星期区间，定时与手动触发共用同一口径）。
type ReportPeriodRule struct {
	Mode         string `json:"mode,omitempty"`          // "rolling_days" | "natural"
	Days         int    `json:"days,omitempty"`          // rolling_days: 1..365 (inclusive of end day)
	Preset       string `json:"preset,omitempty"`        // natural: "this_week" | "last_week" | "this_month" | "last_month" | "weekday_range"
	StartWeekday int    `json:"start_weekday,omitempty"` // weekday_range: 1=Mon..7=Sun
	EndWeekday   int    `json:"end_weekday,omitempty"`   // weekday_range: 0=trigger day, 1=Mon..7=Sun
}

// ReportConfig 定义单个工作报告模板的统计周期、数据源、排除项、Markdown 模板、事实核验开关与唯一定时计划。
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

// ReportEvidenceSummary 汇总本次报告采集到的真实工程事实计数与白名单锚点，供事实核验对照。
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

// FactCheckResult 记录报告自动事实核验结果；核验未通过时可阻断自动机器人投递，直至人工审批放行。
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

// ReportSnapshot 持久化单次生成的工作报告成品、所依据的事实摘要及核验状态。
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

// ReportGenerationStep 表示异步报告生成作业中的单个阶段进展（事实采集、LLM 撰稿、核验、存档）。
type ReportGenerationStep struct {
	Key        string `json:"key"`
	Label      string `json:"label"`
	Status     string `json:"status"` // "pending" | "running" | "done" | "skipped" | "failed" | "canceled"
	Detail     string `json:"detail,omitempty"`
	StartedAt  string `json:"started_at,omitempty"`
	FinishedAt string `json:"finished_at,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
}

// ReportGenerationJob 跟踪一次异步报告生成的实时进度、日志流与最终快照关联。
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

// --- 多机器人渠道、路由与可靠 Outbox ---

// BotInstance 描述一个已注册的聊天机器人渠道实例及其角色标签与运行选项（如系统提示词、工具权限、记忆轮数）。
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

// BotRoute 定义机器人的主动推送规则（inspection / task_alert 拥有独立 Cron）
// 或对工作报告事件的订阅规则（event_kind="report" 不设独立 Cron，仅随 ReportConfig 定时完成投递）。
type BotRoute struct {
	ID        string            `json:"id"`
	BotID     string            `json:"bot_id"` // optional: empty routes to all enabled bots with matching Role
	Name      string            `json:"name"`
	Role      string            `json:"role"`
	EventKind string            `json:"event_kind"` // "inspection" | "report" | "task_alert" | "inbound_command"
	CronExpr  string            `json:"cron_expr"`
	Filter    map[string]string `json:"filter,omitempty"`
	Enabled   bool              `json:"enabled"`
	LastRunAt *time.Time        `json:"last_run_at,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
	UpdatedAt time.Time         `json:"updated_at"`
}

// BotCardButton 定义交互式卡片上的单个可点击按钮（平台中性模型）。
type BotCardButton struct {
	Key   string `json:"key"`             // 回调唯一键，如 "decide:D38:opt:0" / "action:C3:confirm"
	Label string `json:"label"`           // 按钮短文案（建议 <= 10 字）
	Style string `json:"style,omitempty"` // "primary" | "default" | "danger"
}

// BotCardField 定义交互式卡片中的键值摘要行。
type BotCardField struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// BotInteractiveCard 定义平台中性的按钮交互式卡片，由支持该能力的渠道（如 wecom_aibot）渲染为原生按钮卡片，
// 其余渠道自动回退展示 OutboxMessage.ContentMD。
type BotInteractiveCard struct {
	TaskID     string          `json:"task_id"`               // 卡片唯一追踪 ID（用于点击后原地更新防重）
	Source     string          `json:"source,omitempty"`      // 来源标签（如 "Lagrangian"）
	Title      string          `json:"title"`                 // 卡片主标题
	Desc       string          `json:"desc,omitempty"`        // 主标题副说明
	SubTitle   string          `json:"sub_title,omitempty"`   // 核心问题的一句话白话说明
	QuoteTitle string          `json:"quote_title,omitempty"` // 引用区标题（如选项说明）
	QuoteText  string          `json:"quote_text,omitempty"`  // 引用区正文（逐项白话说明与影响）
	Fields     []BotCardField  `json:"fields,omitempty"`      // 键值摘要列表
	Buttons    []BotCardButton `json:"buttons,omitempty"`     // 可点击按钮列表（1..6）
	FooterHint string          `json:"footer_hint,omitempty"` // 底部自由回复引导提示
}

// OutboxMessage 表示持久化防丢的机器人出站消息，支持幂等去重键（DedupeKey）、可选交互式卡片载荷与指数退避重试直至死信。
type OutboxMessage struct {
	ID          string     `json:"id"`
	BotID       string     `json:"bot_id"`
	BotName     string     `json:"bot_name,omitempty"`
	Role        string     `json:"role"`
	Target      string     `json:"target"`
	Title       string     `json:"title"`
	ContentMD   string     `json:"content_md"`
	CardJSON    string     `json:"card_json,omitempty"`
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

// BotInboundResult 封装单次机器人入站消息的意图识别结果、Markdown 回复与可选附带交互式卡片。
type BotInboundResult struct {
	BotID   string              `json:"bot_id"`
	BotName string              `json:"bot_name"`
	Intent  string              `json:"intent"`
	ReplyMD string              `json:"reply_md"`
	Card    *BotInteractiveCard `json:"card,omitempty"`
	Handled bool                `json:"handled"`
}

// BotChatMessage 记录单个机器人与特定发送者的多轮会话历史消息。
type BotChatMessage struct {
	ID        string    `json:"id"`
	BotID     string    `json:"bot_id"`
	SenderID  string    `json:"sender_id"`
	Role      string    `json:"role"` // "user" | "assistant"
	Content   string    `json:"content"`
	CreatedAt time.Time `json:"created_at"`
}

// BotPendingAction 表示经由机器人触发的高风险/破坏性操作二次确认凭据（通过短码如 C1 确认或取消，超时自动失效）。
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

// OutboxFlushResult 汇总一轮 Outbox 投递冲洗的处理、成功、重试与死信计数。
type OutboxFlushResult struct {
	Processed int `json:"processed"`
	Sent      int `json:"sent"`
	Failed    int `json:"failed"`
	Dead      int `json:"dead"`
}
