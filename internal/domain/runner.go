package domain

import "time"

// --- Phase 4.5: 7x24 Autonomous Task Runner & Customizable Workflow Engine ---

// WorkflowStep defines a single user-composable node in a custom workflow template.
// When WorkflowTemplate.Steps is non-empty, the runner executes these steps in
// exact user order instead of the fixed 8-stage preset pipeline.
type WorkflowStep struct {
	ID                   string   `json:"id" yaml:"id"`
	Name                 string   `json:"name" yaml:"name"`
	Kind                 string   `json:"kind" yaml:"kind"` // "agent_prompt" | "shell_cmd" | "llm_review" | "scope_guard" | "deliver"
	Prompt               string   `json:"prompt,omitempty" yaml:"prompt,omitempty"`
	Commands             []string `json:"commands,omitempty" yaml:"commands,omitempty"`
	OnFailure            string   `json:"on_failure,omitempty" yaml:"on_failure,omitempty"` // "abort" | "continue" | "retry_with_agent"
	MaxRetries           int      `json:"max_retries,omitempty" yaml:"max_retries,omitempty"`
	TimeoutSec           int      `json:"timeout_sec,omitempty" yaml:"timeout_sec,omitempty"`
	InactivityTimeoutSec int      `json:"inactivity_timeout_sec,omitempty" yaml:"inactivity_timeout_sec,omitempty"` // 0 = inherit contract/template/runner default
	SessionMode          string   `json:"session_mode,omitempty" yaml:"session_mode,omitempty"`                     // "" | "fresh" (default in per_step) | "reuse" (continue previous step's native CLI session)
	DeliveryPolicy       string   `json:"delivery_policy,omitempty" yaml:"delivery_policy,omitempty"`
	RequireEnvLock       bool     `json:"require_env_lock,omitempty" yaml:"require_env_lock,omitempty"`
	EnvLockKey           string   `json:"env_lock_key,omitempty" yaml:"env_lock_key,omitempty"`
	Enabled              bool     `json:"enabled" yaml:"enabled"`
}

// WorkflowEndNodeID is the built-in terminal target ID allowing any conditional,
// failure, or normal branch edge to terminate the workflow cleanly as succeeded.
const WorkflowEndNodeID = "__end__"

// WorkflowEdge defines a directed transition between two WorkflowStep nodes
// (or from a WorkflowStep to WorkflowEndNodeID), enabling parallel fan-out/join,
// conditional routing, early completion, and multi-step loops.
type WorkflowEdge struct {
	ID            string `json:"id" yaml:"id"`
	From          string `json:"from" yaml:"from"`
	To            string `json:"to" yaml:"to"`
	Kind          string `json:"kind,omitempty" yaml:"kind,omitempty"`                     // "always" | "on_success" | "on_failure" | "condition"
	Label         string `json:"label,omitempty" yaml:"label,omitempty"`                   // short label rendered on flow diagram
	Condition     string `json:"condition,omitempty" yaml:"condition,omitempty"`           // natural language condition for AI routing
	IsLoop        bool   `json:"is_loop,omitempty" yaml:"is_loop,omitempty"`               // true when edge loops back to an upstream/same step
	MaxIterations int    `json:"max_iterations,omitempty" yaml:"max_iterations,omitempty"` // max loop traversals (default 3 when IsLoop)
	OnLimit       string `json:"on_limit,omitempty" yaml:"on_limit,omitempty"`             // "ask_human" (default) | "fail"
}

// WorkflowInputField defines a strongly-typed input parameter declared by a
// workflow template contract.
type WorkflowInputField struct {
	Name        string   `json:"name" yaml:"name"`
	Label       string   `json:"label,omitempty" yaml:"label,omitempty"`
	Type        string   `json:"type,omitempty" yaml:"type,omitempty"` // "string" | "number" | "boolean" | "enum" | "string_list"
	Required    bool     `json:"required,omitempty" yaml:"required,omitempty"`
	Default     any      `json:"default,omitempty" yaml:"default,omitempty"`
	Options     []string `json:"options,omitempty" yaml:"options,omitempty"`
	Pattern     string   `json:"pattern,omitempty" yaml:"pattern,omitempty"`
	Placeholder string   `json:"placeholder,omitempty" yaml:"placeholder,omitempty"`
	Description string   `json:"description,omitempty" yaml:"description,omitempty"`
}

// WorkflowPreflightCheck defines a mandatory pre-execution readiness gate rendered
// at the top of the execution specification.
type WorkflowPreflightCheck struct {
	ID     string `json:"id,omitempty" yaml:"id,omitempty"`
	Title  string `json:"title" yaml:"title"`
	Check  string `json:"check" yaml:"check"`
	OnFail string `json:"on_fail,omitempty" yaml:"on_fail,omitempty"` // "abort" | "block_and_report"
}

// WorkflowGuardrails defines concurrency, retry/polling caps, and safety constraints.
type WorkflowGuardrails struct {
	ConcurrencyLock  string   `json:"concurrency_lock,omitempty" yaml:"concurrency_lock,omitempty"`
	MaxRetries       int      `json:"max_retries,omitempty" yaml:"max_retries,omitempty"`
	MaxPollRounds    int      `json:"max_poll_rounds,omitempty" yaml:"max_poll_rounds,omitempty"`
	ReadOnly         bool     `json:"readonly,omitempty" yaml:"readonly,omitempty"`
	ForbiddenActions []string `json:"forbidden_actions,omitempty" yaml:"forbidden_actions,omitempty"`
}

// WorkflowOutputContract defines required output structure and writeback rules.
type WorkflowOutputContract struct {
	SummaryFormat    string   `json:"summary_format,omitempty" yaml:"summary_format,omitempty"`
	RequiredSections []string `json:"required_sections,omitempty" yaml:"required_sections,omitempty"`
	WritebackRules   string   `json:"writeback_rules,omitempty" yaml:"writeback_rules,omitempty"`
}

// WorkflowOrchestratorDefaults carries optional neutral dispatch hints for
// external orchestrators declared inside a user's template file.
type WorkflowOrchestratorDefaults struct {
	Workspace     string `json:"workspace,omitempty" yaml:"workspace,omitempty"`
	Agent         string `json:"agent,omitempty" yaml:"agent,omitempty"`
	Project       string `json:"project,omitempty" yaml:"project,omitempty"`
	Priority      string `json:"priority,omitempty" yaml:"priority,omitempty"`
	Status        string `json:"status,omitempty" yaml:"status,omitempty"`
	TitleTemplate string `json:"title_template,omitempty" yaml:"title_template,omitempty"`
}

// WorkflowTemplateContractSpec stores the structured contract metadata parsed
// from a knowledge-base workflow template (or configured on a template).
type WorkflowTemplateContractSpec struct {
	Targets              []string                      `json:"targets,omitempty" yaml:"targets,omitempty"` // "agent_direct" | "orchestrator" | "lagrangian_runner" (legacy alias: "multica")
	TitleTemplate        string                        `json:"title_template,omitempty" yaml:"title_template,omitempty"`
	Inputs               []WorkflowInputField          `json:"inputs,omitempty" yaml:"inputs,omitempty"`
	PreflightChecks      []WorkflowPreflightCheck      `json:"preflight_checks,omitempty" yaml:"preflight_checks,omitempty"`
	Guardrails           WorkflowGuardrails            `json:"guardrails,omitempty" yaml:"guardrails,omitempty"`
	OutputContract       WorkflowOutputContract        `json:"output_contract,omitempty" yaml:"output_contract,omitempty"`
	OrchestratorDefaults *WorkflowOrchestratorDefaults `json:"orchestrator_defaults,omitempty" yaml:"orchestrator_defaults,omitempty"`
	// MulticaDefaults is retained as a backward-compatible alias for templates
	// authored with the legacy `multica_defaults` YAML key.
	MulticaDefaults *WorkflowOrchestratorDefaults `json:"multica_defaults,omitempty" yaml:"multica_defaults,omitempty"`
}

// EffectiveOrchestratorDefaults returns neutral OrchestratorDefaults with
// fallback to legacy MulticaDefaults.
func (s *WorkflowTemplateContractSpec) EffectiveOrchestratorDefaults() *WorkflowOrchestratorDefaults {
	if s == nil {
		return nil
	}
	if s.OrchestratorDefaults != nil {
		return s.OrchestratorDefaults
	}
	return s.MulticaDefaults
}

// RenderedWorkflowSpec is the validated, deterministic output of rendering a
// workflow template for any execution entry (Agent direct / External Orchestrator / Runner).
type RenderedWorkflowSpec struct {
	TemplateID         string                        `json:"template_id"`
	TemplateName       string                        `json:"template_name"`
	TemplateVersion    string                        `json:"template_version,omitempty"`
	SourceKind         string                        `json:"source_kind"`
	SourceKBID         string                        `json:"source_kb_id,omitempty"`
	SourceRelPath      string                        `json:"source_rel_path,omitempty"`
	SourceCommitSHA    string                        `json:"source_commit_sha,omitempty"`
	VerificationStatus string                        `json:"verification_status"`
	Target             string                        `json:"target"`
	Title              string                        `json:"title"`
	ResolvedInputs     map[string]any                `json:"resolved_inputs"`
	RenderedBody       string                        `json:"rendered_body"`
	RenderedSteps      []WorkflowStep                `json:"rendered_steps,omitempty"`
	RenderedEdges      []WorkflowEdge                `json:"rendered_edges,omitempty"`
	ConcurrencyLock    string                        `json:"concurrency_lock,omitempty"`
	OrchestratorHints  *WorkflowOrchestratorDefaults `json:"orchestrator_hints,omitempty"`
	MulticaHints       *WorkflowOrchestratorDefaults `json:"multica_hints,omitempty"`
}

type WorkflowTemplate struct {
	ID                 string                        `json:"id"`
	Name               string                        `json:"name"`
	Description        string                        `json:"description"`
	Builtin            bool                          `json:"builtin"`
	SourceKind         string                        `json:"source_kind,omitempty"` // "builtin" | "manual" | "knowledge_base"
	SourceKBID         string                        `json:"source_kb_id,omitempty"`
	SourceRelPath      string                        `json:"source_rel_path,omitempty"`
	SourceCommitSHA    string                        `json:"source_commit_sha,omitempty"`
	ReadOnly           bool                          `json:"readonly,omitempty"`
	VerificationStatus string                        `json:"verification_status,omitempty"` // "draft" | "verified" | "deprecated"
	VerifiedAt         string                        `json:"verified_at,omitempty"`
	TemplateVersion    string                        `json:"template_version,omitempty"`
	ContractSpec       *WorkflowTemplateContractSpec `json:"contract_spec,omitempty"`
	WorkspaceMode      string                        `json:"workspace_mode"` // "readonly" | "worktree"
	Stages             []string                      `json:"stages"`         // ordered preset pipeline stages
	Steps              []WorkflowStep                `json:"steps,omitempty"`
	Edges              []WorkflowEdge                `json:"edges,omitempty"`
	StepExecutionMode  string                        `json:"step_execution_mode,omitempty"` // "per_step" | "single_session"
	PromptTemplate     string                        `json:"prompt_template"`
	AllowedPaths       []string                      `json:"allowed_paths"`
	ForbiddenPaths     []string                      `json:"forbidden_paths"`
	MaxDiffFiles       int                           `json:"max_diff_files"`
	MaxDiffLines       int                           `json:"max_diff_lines"`
	VerifyCommands     []string                      `json:"verify_commands"`
	ReproduceCommand   string                        `json:"reproduce_command"`
	MaxFixRounds       int                           `json:"max_fix_rounds"`
	TimeoutSec         int                           `json:"timeout_sec"`
	DeliveryPolicy     string                        `json:"delivery_policy"` // "local_branch_only" | "auto_push_branch" | "auto_create_draft_mr"
	ReviewLLMProfileID string                        `json:"review_llm_profile_id"`
	Enabled            bool                          `json:"enabled"`
	CreatedAt          time.Time                     `json:"created_at"`
	UpdatedAt          time.Time                     `json:"updated_at"`
}

type AgentRunner struct {
	ID                   string    `json:"id"`
	Name                 string    `json:"name"`
	Driver               string    `json:"driver"`         // "codex_cli" | "claude_code" | "generic_cli"
	ExecutionMode        string    `json:"execution_mode"` // "local_runner" | "remote_worker"
	WorkstationID        string    `json:"workstation_id"`
	CommandTemplate      string    `json:"command_template"`
	TimeoutSec           int       `json:"timeout_sec"`
	InactivityTimeoutSec int       `json:"inactivity_timeout_sec"`
	MaxConcurrent        int       `json:"max_concurrent"`
	FallbackRunnerIDs    []string  `json:"fallback_runner_ids,omitempty"`
	Enabled              bool      `json:"enabled"`
	LastError            string    `json:"last_error,omitempty"`
	CreatedAt            time.Time `json:"created_at"`
	UpdatedAt            time.Time `json:"updated_at"`
}

type RunBranchResult struct {
	Branch      string `json:"branch"`
	CommitSHA   string `json:"commit_sha,omitempty"`
	DiffSummary string `json:"diff_summary,omitempty"`
}

type RunRepoTarget struct {
	RepoName      string            `json:"repo_name,omitempty"`
	RepoPath      string            `json:"repo_path"`
	BaseBranch    string            `json:"base_branch,omitempty"`
	WorkBranch    string            `json:"work_branch,omitempty"`
	WorkBranches  []string          `json:"work_branches,omitempty"`
	BranchResults []RunBranchResult `json:"branch_results,omitempty"`
	WorktreePath  string            `json:"worktree_path,omitempty"`
	CommitSHA     string            `json:"commit_sha,omitempty"`
	DiffSummary   string            `json:"diff_summary,omitempty"`
}

type RunIssueRef struct {
	ConnectionID string `json:"connection_id,omitempty"`
	Key          string `json:"key"`
	Title        string `json:"title,omitempty"`
	WebURL       string `json:"web_url,omitempty"`
}

type RunKnowledgeRef struct {
	KBID    string `json:"kb_id"`
	RelPath string `json:"rel_path"`
	Title   string `json:"title,omitempty"`
}

type RunStagedFile struct {
	Filename  string `json:"filename"`
	MimeType  string `json:"mime_type,omitempty"`
	Source    string `json:"source,omitempty"`     // "upload" | "issue:<KEY>"
	DataB64   string `json:"data_b64,omitempty"`   // base64 payload for remote workers
	LocalPath string `json:"local_path,omitempty"` // local file path when running on server host
}

type RunContract struct {
	BatchID            string            `json:"batch_id,omitempty"`
	BatchTitle         string            `json:"batch_title,omitempty"`
	BatchMode          string            `json:"batch_mode,omitempty"` // "serial" | "parallel"
	TargetEnv          string            `json:"target_env,omitempty"` // optional target environment key for step-level env locks
	Goal               string            `json:"goal"`
	Description        string            `json:"description,omitempty"`
	AcceptanceCriteria string            `json:"acceptance_criteria"`
	ReferenceAnchors   []string          `json:"reference_anchors,omitempty"`
	Repos              []RunRepoTarget   `json:"repos,omitempty"`
	IssueRefs          []RunIssueRef     `json:"issue_refs,omitempty"`
	KnowledgeRefs      []RunKnowledgeRef `json:"knowledge_refs,omitempty"`
	AttachmentIDs      []string          `json:"attachment_ids,omitempty"`
	AllowedPaths       []string          `json:"allowed_paths,omitempty"`
	ForbiddenPaths     []string          `json:"forbidden_paths,omitempty"`
	VerifyCommands     []string          `json:"verify_commands,omitempty"`
	ReproduceCommand   string            `json:"reproduce_command,omitempty"`
	MaxDiffFiles       int               `json:"max_diff_files,omitempty"`
	MaxDiffLines       int               `json:"max_diff_lines,omitempty"`
	MaxFixRounds         int               `json:"max_fix_rounds,omitempty"`
	TimeoutSec           int               `json:"timeout_sec,omitempty"`
	InactivityTimeoutSec int               `json:"inactivity_timeout_sec,omitempty"`
	WorkspaceMode        string            `json:"workspace_mode,omitempty"`
	Stages             []string          `json:"stages,omitempty"`
	Steps              []WorkflowStep    `json:"steps,omitempty"`
	Edges              []WorkflowEdge    `json:"edges,omitempty"`
	StepExecutionMode  string            `json:"step_execution_mode,omitempty"`
	PromptTemplate     string            `json:"prompt_template,omitempty"`
}

type AutoRun struct {
	ID              string      `json:"id"`
	TaskID          string      `json:"task_id"`
	TaskTitle       string      `json:"task_title,omitempty"`
	TemplateID      string      `json:"template_id"`
	TemplateName    string      `json:"template_name,omitempty"`
	RunnerID        string      `json:"runner_id"`
	RunnerName      string      `json:"runner_name,omitempty"`
	ExecutionMode   string      `json:"execution_mode"` // "local_runner" | "remote_worker"
	WorkstationID   string      `json:"workstation_id"`
	RepoPath        string      `json:"repo_path"`
	BaseBranch      string      `json:"base_branch"`
	WorkBranch      string      `json:"work_branch"`
	WorktreePath    string      `json:"worktree_path"`
	WorktreeCleaned bool        `json:"worktree_cleaned"`
	ScheduleMode    string      `json:"schedule_mode"` // "immediate" | "window" | "scheduled"
	ScheduleWindow  string      `json:"schedule_window"`
	ScheduledAt     *time.Time  `json:"scheduled_at,omitempty"`
	DeliveryPolicy  string      `json:"delivery_policy"`
	Contract        RunContract `json:"contract"`
	Status          string      `json:"status"` // "queued" | "claimed" | "running" | "succeeded" | "needs_review" | "failed" | "canceled"
	CurrentStage    string      `json:"current_stage"`
	FixRoundsUsed   int         `json:"fix_rounds_used"`
	CommitSHA       string      `json:"commit_sha,omitempty"`
	DiffSummary     string      `json:"diff_summary,omitempty"`
	DiffFiles       int         `json:"diff_files"`
	DiffLines       int         `json:"diff_lines"`
	OutputMD        string      `json:"output_md,omitempty"`
	ReviewMD        string      `json:"review_md,omitempty"`
	ReviewPassed    bool        `json:"review_passed"`
	MRURL           string      `json:"mr_url,omitempty"`
	ErrorMsg        string      `json:"error_msg,omitempty"`
	FailureCategory string      `json:"failure_category,omitempty"` // "quota_exhausted" | "auth_expired" | "inactivity_timeout" | "network_error" | "step_timeout" | "interrupted" | "execution_error"
	AttemptCount    int         `json:"attempt_count"`
	MaxAttempts     int         `json:"max_attempts"`
	ActiveRunnerID  string      `json:"active_runner_id,omitempty"`
	CLISessionID    string      `json:"cli_session_id,omitempty"`
	LastHeartbeatAt *time.Time  `json:"last_heartbeat_at,omitempty"`
	DependsOnRunID  string      `json:"depends_on_run_id,omitempty"`
	TriggerOn       string      `json:"trigger_on,omitempty"` // "succeeded" | "completed"
	ScheduleID      string      `json:"schedule_id,omitempty"`
	ClaimedBy       string      `json:"claimed_by,omitempty"`
	StartedAt       *time.Time  `json:"started_at,omitempty"`
	FinishedAt      *time.Time  `json:"finished_at,omitempty"`
	CreatedAt       time.Time   `json:"created_at"`
	UpdatedAt       time.Time   `json:"updated_at"`
}

type AutoRunStage struct {
	ID         string     `json:"id"`
	RunID      string     `json:"run_id"`
	Seq        int        `json:"seq"`
	Stage      string     `json:"stage"`
	Status     string     `json:"status"` // "pending" | "running" | "passed" | "failed" | "skipped"
	Summary    string     `json:"summary"`
	OutputLog  string     `json:"output_log,omitempty"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

type AutoRunDecision struct {
	ID              string     `json:"id"`
	ShortCode       string     `json:"short_code"` // e.g. "D1", "D2"
	RunID           string     `json:"run_id"`
	TaskID          string     `json:"task_id"`
	TaskTitle       string     `json:"task_title,omitempty"`
	StageSeq        int        `json:"stage_seq"` // 0-based step/stage index to resume from
	StageName       string     `json:"stage_name"`
	Question        string     `json:"question"`
	Options         []string   `json:"options,omitempty"`
	ContextSnapshot string     `json:"context_snapshot,omitempty"`
	Status          string     `json:"status"` // "deferred" | "notified" | "answered" | "canceled"
	Answer          string     `json:"answer,omitempty"`
	AnsweredBy      string     `json:"answered_by,omitempty"`
	NotifiedAt      *time.Time `json:"notified_at,omitempty"`
	AnsweredAt      *time.Time `json:"answered_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

type PendingDecisionPrompt struct {
	StageSeq   int      `json:"stage_seq"`
	StageName  string   `json:"stage_name"`
	Question   string   `json:"question"`
	Options    []string `json:"options,omitempty"`
	Transcript string   `json:"transcript,omitempty"`
}

type AutoRunEvent struct {
	ID        string            `json:"id"`
	RunID     string            `json:"run_id"`
	Stage     string            `json:"stage,omitempty"`
	Seq       int               `json:"seq"`
	Kind      string            `json:"kind"` // "session" | "thinking" | "command" | "file_change" | "message" | "steer" | "failover" | "retry" | "error" | "system"
	Title     string            `json:"title,omitempty"`
	Body      string            `json:"body,omitempty"`
	Meta      map[string]string `json:"meta,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
}

type AutoRunSteer struct {
	ID        string     `json:"id"`
	RunID     string     `json:"run_id"`
	Message   string     `json:"message"`
	Status    string     `json:"status"` // "pending" | "applied" | "canceled"
	AppliedAt *time.Time `json:"applied_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
}

type AutoRunSchedule struct {
	ID              string      `json:"id"`
	Name            string      `json:"name"`
	CronExpr        string      `json:"cron_expr"`
	TaskID          string      `json:"task_id,omitempty"`
	TaskTitle       string      `json:"task_title,omitempty"`
	TemplateID      string      `json:"template_id,omitempty"`
	RunnerID        string      `json:"runner_id,omitempty"`
	RunnerName      string      `json:"runner_name,omitempty"`
	ExecutionMode   string      `json:"execution_mode"`
	WorkstationID   string      `json:"workstation_id,omitempty"`
	DeliveryPolicy  string      `json:"delivery_policy"`
	Contract        RunContract `json:"contract"`
	OverlapPolicy   string      `json:"overlap_policy"` // "skip_if_running" | "allow"
	Enabled         bool        `json:"enabled"`
	LastRunID       string      `json:"last_run_id,omitempty"`
	LastRunStatus   string      `json:"last_run_status,omitempty"`
	LastTriggeredAt *time.Time  `json:"last_triggered_at,omitempty"`
	CreatedAt       time.Time   `json:"created_at"`
	UpdatedAt       time.Time   `json:"updated_at"`
}

type AutoRunDetail struct {
	Run       AutoRun           `json:"run"`
	Stages    []AutoRunStage    `json:"stages"`
	Decisions []AutoRunDecision `json:"decisions,omitempty"`
	Events    []AutoRunEvent    `json:"events,omitempty"`
	Steers    []AutoRunSteer    `json:"steers,omitempty"`
}

// ClaimedAutoRun bundles everything a remote lagrangian-agent worker needs to
// execute a claimed run autonomously.
type ClaimedAutoRun struct {
	Run               AutoRun           `json:"run"`
	Template          WorkflowTemplate  `json:"template"`
	Runner            AgentRunner       `json:"runner"`
	Context           string            `json:"context"`
	StagedFiles       []RunStagedFile   `json:"staged_files,omitempty"`
	ResumeFromSeq     int               `json:"resume_from_seq,omitempty"`
	ResumeTranscript  string            `json:"resume_transcript,omitempty"`
	ResolvedDecisions []AutoRunDecision `json:"resolved_decisions,omitempty"`
}

// AutoPickupRule is the internal backend rule model for tag-based automatic
// queueing (gated behind components.runner.enable_auto_pickup, hidden by default).
type AutoPickupRule struct {
	ID             string    `json:"id"`
	Name           string    `json:"name"`
	TaskStatus     string    `json:"task_status"`
	RequiredTags   []string  `json:"required_tags"`
	TemplateID     string    `json:"template_id"`
	RunnerID       string    `json:"runner_id"`
	ScheduleMode   string    `json:"schedule_mode"`
	ScheduleWindow string    `json:"schedule_window"`
	DeliveryPolicy string    `json:"delivery_policy"`
	Enabled        bool      `json:"enabled"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// BuiltinWorkflowTemplates returns the 5 universal engineering templates that
// are seeded into SQLite and remain fully customizable by the user (and restorable).
func BuiltinWorkflowTemplates() []WorkflowTemplate {
	return []WorkflowTemplate{
		{
			ID:             "design",
			Name:           "需求设计（只读产方案）",
			Description:    "只读分析代码库与知识库，产出结构化设计方案（边界、改动清单、风险与待确认项），严禁修改任何代码文件。",
			Builtin:        true,
			WorkspaceMode:  "readonly",
			Stages:         []string{"context_gather", "plan_contract", "execute", "scope_guard", "independent_review", "deliver"},
			PromptTemplate: "你是资深架构师。仅执行只读分析，严禁修改任何源码文件。请基于目标与验收标准，结合代码库现状输出完整的 Markdown 设计方案，包含：1) 复用已有实现与调用链；2) 具体改动文件与数据结构；3) 边界条件与风险；4) 测试验收计划。",
			AllowedPaths:   []string{},
			ForbiddenPaths: []string{},
			MaxDiffFiles:   0,
			MaxDiffLines:   0,
			VerifyCommands: []string{},
			MaxFixRounds:   0,
			TimeoutSec:     1200,
			DeliveryPolicy: "local_branch_only",
			Enabled:        true,
		},
		{
			ID:             "feature",
			Name:           "需求开发（实现 + 单测 + 审校）",
			Description:    "在隔离 git worktree 分支中完成功能实现与配套单测，强制执行路径范围守卫、编译/测试硬门禁与独立契约审校。",
			Builtin:        true,
			WorkspaceMode:  "worktree",
			Stages:         []string{"context_gather", "plan_contract", "execute", "scope_guard", "verify_gate", "independent_review", "deliver"},
			PromptTemplate: "你是资深研发工程师。请严格围绕任务契约和验收标准，在当前隔离分支实现需求并补充对应单元测试。禁止修改与目标无关的模块或重构既有流程。",
			AllowedPaths:   []string{},
			ForbiddenPaths: []string{".git/**", "*.env", "*.key", "*.pem"},
			MaxDiffFiles:   25,
			MaxDiffLines:   1500,
			VerifyCommands: []string{},
			MaxFixRounds:   2,
			TimeoutSec:     1800,
			DeliveryPolicy: "local_branch_only",
			Enabled:        true,
		},
		{
			ID:             "bugfix",
			Name:           "缺陷修复（TDD 复现 + 最小修复）",
			Description:    "强制先编写稳定复现缺陷的失败用例并验证失败，再实施最小化业务修复，最终跑通复现用例与全量回归测试。",
			Builtin:        true,
			WorkspaceMode:  "worktree",
			Stages:         []string{"context_gather", "plan_contract", "reproduce", "execute", "scope_guard", "verify_gate", "independent_review", "deliver"},
			PromptTemplate: "你是故障排查与缺陷修复专家。先在复现阶段编写可稳定复现问题的失败测试；修复阶段仅做最小必要改动使复现测试与回归测试全部通过，禁止顺手重构无关代码。",
			AllowedPaths:   []string{},
			ForbiddenPaths: []string{".git/**", "*.env"},
			MaxDiffFiles:   12,
			MaxDiffLines:   600,
			VerifyCommands: []string{},
			MaxFixRounds:   2,
			TimeoutSec:     1800,
			DeliveryPolicy: "local_branch_only",
			Enabled:        true,
		},
		{
			ID:             "test_qa",
			Name:           "测试补齐与质量加固",
			Description:    "强路径白名单限定仅修改测试文件，禁止改动业务源码；补充单测/边界用例并运行竞态与回归测试，暴露的真实业务缺陷仅输出报告。",
			Builtin:        true,
			WorkspaceMode:  "worktree",
			Stages:         []string{"context_gather", "plan_contract", "execute", "scope_guard", "verify_gate", "independent_review", "deliver"},
			PromptTemplate: "你是 QA 与测试工程师。仅允许新增或修改测试文件，严禁修改业务代码。请针对目标模块补充单元测试、异常边界与回归覆盖；若发现真实业务缺陷，记录清晰复现步骤而非私自改业务代码。",
			AllowedPaths:   []string{"*_test.go", "tests/**", "test/**", "*_test.py", "test_*.py", "*.spec.ts", "*.test.ts"},
			ForbiddenPaths: []string{".git/**"},
			MaxDiffFiles:   20,
			MaxDiffLines:   1500,
			VerifyCommands: []string{},
			MaxFixRounds:   2,
			TimeoutSec:     1500,
			DeliveryPolicy: "local_branch_only",
			Enabled:        true,
		},
		{
			ID:             "review_audit",
			Name:           "只读代码审查与风险审计",
			Description:    "完全只读扫描目标分支或提交范围，检查架构违规、并发竞态、错误处理、敏感信息泄露与兼容风险，输出带精确文件行号的审查清单。",
			Builtin:        true,
			WorkspaceMode:  "readonly",
			Stages:         []string{"context_gather", "execute", "scope_guard", "deliver"},
			PromptTemplate: "你是资深代码审查专家。仅执行只读审查，严禁改动任何文件。请按严重级别（高/中/低）输出审查清单，每条必须附具体文件路径、行号、事实依据与修改建议。",
			AllowedPaths:   []string{},
			ForbiddenPaths: []string{},
			MaxDiffFiles:   0,
			MaxDiffLines:   0,
			VerifyCommands: []string{},
			MaxFixRounds:   0,
			TimeoutSec:     900,
			DeliveryPolicy: "local_branch_only",
			Enabled:        true,
		},
	}
}

type EnvLockWaiter struct {
	RunID     string    `json:"run_id"`
	Stage     string    `json:"stage,omitempty"`
	WaitingAt time.Time `json:"waiting_at"`
}

type EnvLockRecord struct {
	EnvKey          string          `json:"env_key"`
	HolderRunID     string          `json:"holder_run_id"`
	HolderStage     string          `json:"holder_stage,omitempty"`
	HolderStatus    string          `json:"holder_status,omitempty"`
	HolderTaskTitle string          `json:"holder_task_title,omitempty"`
	AcquiredAt      time.Time       `json:"acquired_at"`
	UpdatedAt       time.Time       `json:"updated_at"`
	Waiters         []EnvLockWaiter `json:"waiters,omitempty"`
}
