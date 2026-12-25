// runner.go 定义 7x24 自主任务执行引擎与可组合工作流（WorkflowTemplate / Step / Edge / ContractSpec）、
// 执行器注册（AgentRunner）、运行实例（AutoRun / Stage / Decision / Event / Steer / Schedule）以及环境锁模型。
package domain

import "time"

// --- 7x24 自主任务执行器与可组合工作流引擎 ---

// WorkflowStep 定义自定义工作流中的单个可组合节点。
// 当 WorkflowTemplate.Steps 非空时，执行引擎按用户编排的步骤/图拓扑运行，替代经典固定阶段流水线。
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
	EnvLockMode          string   `json:"env_lock_mode,omitempty" yaml:"env_lock_mode,omitempty"` // "" | "exclusive" (default) | "shared"
	Enabled              bool     `json:"enabled" yaml:"enabled"`
}

// WorkflowEndNodeID 为内置结束伪节点 ID，允许任意条件边、失败边或常规边提前正常结束流程。
const WorkflowEndNodeID = "__end__"

// WorkflowEdge 定义两个步骤节点之间（或指向 WorkflowEndNodeID）的有向流转边，
// 支持并行扇出/汇合、条件分支路由、提前结束及带次数上限的受控循环回跳。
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

// WorkflowInputField 定义工作流模板契约中声明的强类型入参字段。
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

// WorkflowPreflightCheck 定义渲染在执行规范顶部的强制前置就绪检查项。
type WorkflowPreflightCheck struct {
	ID     string `json:"id,omitempty" yaml:"id,omitempty"`
	Title  string `json:"title" yaml:"title"`
	Check  string `json:"check" yaml:"check"`
	OnFail string `json:"on_fail,omitempty" yaml:"on_fail,omitempty"` // "abort" | "block_and_report"
}

// WorkflowGuardrails 定义模板级并发锁、重试/轮询上限、只读要求及禁止动作护栏。
type WorkflowGuardrails struct {
	ConcurrencyLock  string   `json:"concurrency_lock,omitempty" yaml:"concurrency_lock,omitempty"`
	MaxRetries       int      `json:"max_retries,omitempty" yaml:"max_retries,omitempty"`
	MaxPollRounds    int      `json:"max_poll_rounds,omitempty" yaml:"max_poll_rounds,omitempty"`
	ReadOnly         bool     `json:"readonly,omitempty" yaml:"readonly,omitempty"`
	ForbiddenActions []string `json:"forbidden_actions,omitempty" yaml:"forbidden_actions,omitempty"`
}

// WorkflowOutputContract 定义模板要求的输出结构、必选章节与回写规则。
type WorkflowOutputContract struct {
	SummaryFormat    string   `json:"summary_format,omitempty" yaml:"summary_format,omitempty"`
	RequiredSections []string `json:"required_sections,omitempty" yaml:"required_sections,omitempty"`
	WritebackRules   string   `json:"writeback_rules,omitempty" yaml:"writeback_rules,omitempty"`
}

// WorkflowOrchestratorDefaults 承载模板声明的中性外部编排器默认派发提示参数。
type WorkflowOrchestratorDefaults struct {
	Workspace     string `json:"workspace,omitempty" yaml:"workspace,omitempty"`
	Agent         string `json:"agent,omitempty" yaml:"agent,omitempty"`
	Project       string `json:"project,omitempty" yaml:"project,omitempty"`
	Priority      string `json:"priority,omitempty" yaml:"priority,omitempty"`
	Status        string `json:"status,omitempty" yaml:"status,omitempty"`
	TitleTemplate string `json:"title_template,omitempty" yaml:"title_template,omitempty"`
}

// WorkflowTemplateContractSpec 存储从知识库模板文档解析（或直接配置）的结构化契约元数据。
type WorkflowTemplateContractSpec struct {
	Targets              []string                      `json:"targets,omitempty" yaml:"targets,omitempty"` // "agent_direct" | "orchestrator" | "lagrangian_runner" (legacy alias: "multica")
	TitleTemplate        string                        `json:"title_template,omitempty" yaml:"title_template,omitempty"`
	Inputs               []WorkflowInputField          `json:"inputs,omitempty" yaml:"inputs,omitempty"`
	PreflightChecks      []WorkflowPreflightCheck      `json:"preflight_checks,omitempty" yaml:"preflight_checks,omitempty"`
	Guardrails           WorkflowGuardrails            `json:"guardrails,omitempty" yaml:"guardrails,omitempty"`
	OutputContract       WorkflowOutputContract        `json:"output_contract,omitempty" yaml:"output_contract,omitempty"`
	OrchestratorDefaults *WorkflowOrchestratorDefaults `json:"orchestrator_defaults,omitempty" yaml:"orchestrator_defaults,omitempty"`
	// MulticaDefaults 保留为向后兼容别名，用于兼容旧版使用 `multica_defaults` YAML 键编写的模板。
	MulticaDefaults *WorkflowOrchestratorDefaults `json:"multica_defaults,omitempty" yaml:"multica_defaults,omitempty"`
}

// EffectiveOrchestratorDefaults 返回中性编排默认配置，未设置时兼容回退至旧版 MulticaDefaults。
func (s *WorkflowTemplateContractSpec) EffectiveOrchestratorDefaults() *WorkflowOrchestratorDefaults {
	if s == nil {
		return nil
	}
	if s.OrchestratorDefaults != nil {
		return s.OrchestratorDefaults
	}
	return s.MulticaDefaults
}

// RenderedWorkflowSpec 是经过入参校验与确定性渲染后的执行规范产物，可投递给 Agent 直跑、外部编排器或内置 Runner。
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

// WorkflowTemplate 定义可复用的工程工作流模板（支持内置、手工编排与知识库单向同步三种来源），
// 声明工作区模式、阶段/步骤图、安全边界、验证门禁与交付策略。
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

// AgentRunner 表示一个已注册的编码 Agent 执行器（本地 CLI 或远端工作站节点），支持并发上限与备用故障切换链。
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

// RunBranchResult 记录单仓多分支执行中某个独立分支的提交 SHA 与 Diff 摘要。
type RunBranchResult struct {
	Branch      string `json:"branch"`
	CommitSHA   string `json:"commit_sha,omitempty"`
	DiffSummary string `json:"diff_summary,omitempty"`
}

// RunRepoTarget 描述单次执行绑定的单个仓库目标及其隔离 Worktree、产出分支与变更摘要。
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

// RunIssueRef 表示执行契约引用的外部工单锚点。
type RunIssueRef struct {
	ConnectionID string `json:"connection_id,omitempty"`
	Key          string `json:"key"`
	Title        string `json:"title,omitempty"`
	WebURL       string `json:"web_url,omitempty"`
}

// RunKnowledgeRef 表示执行契约引用的知识库文档锚点。
type RunKnowledgeRef struct {
	KBID    string `json:"kb_id"`
	RelPath string `json:"rel_path"`
	Title   string `json:"title,omitempty"`
}

// RunStagedFile 表示随任务挂载的附件载荷（本地直传路径，远端节点采用 Base64 传输后落盘至隔离目录）。
type RunStagedFile struct {
	Filename  string `json:"filename"`
	MimeType  string `json:"mime_type,omitempty"`
	Source    string `json:"source,omitempty"`     // "upload" | "issue:<KEY>"
	DataB64   string `json:"data_b64,omitempty"`   // base64 payload for remote workers
	LocalPath string `json:"local_path,omitempty"` // local file path when running on server host
}

// RunContract 封装单次自主执行的完整目标、验收标准、多仓/工单/知识库上下文及对模板默认约束的实例化覆盖。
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

// AutoRun 表示一次自主任务执行实例的全生命周期状态、调度依赖、重试/会话状态与代码交付产出。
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

// AutoRunStage 记录一次 AutoRun 内单个阶段或自定义步骤的状态、耗时与截断日志。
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

// AutoRunDecision 记录执行挂起等待人工拍板的单次决策请求、通知状态与最终人工答复（短码如 D1）。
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

// PendingDecisionPrompt 是执行引擎在需要人工决策时返回给调度层的挂起现场描述。
type PendingDecisionPrompt struct {
	StageSeq   int      `json:"stage_seq"`
	StageName  string   `json:"stage_name"`
	Question   string   `json:"question"`
	Options    []string `json:"options,omitempty"`
	Transcript string   `json:"transcript,omitempty"`
}

// AutoRunEvent 记录执行过程中采集的细粒度实时事件（会话建立、命令执行、文件变更、Steer、故障切换等）。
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

// AutoRunSteer 表示用户在任务运行期间追加的实时纠偏/引导指令（Steer），引擎会安全中断当前轮次并携带新指令续跑。
type AutoRunSteer struct {
	ID        string     `json:"id"`
	RunID     string     `json:"run_id"`
	Message   string     `json:"message"`
	Status    string     `json:"status"` // "pending" | "applied" | "canceled"
	AppliedAt *time.Time `json:"applied_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
}

// AutoRunSchedule 定义周期性 Cron 定时触发自主执行的调度配置与重入策略（skip_if_running / allow）。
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

// AutoRunDetail 聚合单次自主执行的完整详情（运行本体、各阶段进展、决策记录、事件流与 Steer 指令）。
type AutoRunDetail struct {
	Run       AutoRun           `json:"run"`
	Stages    []AutoRunStage    `json:"stages"`
	Decisions []AutoRunDecision `json:"decisions,omitempty"`
	Events    []AutoRunEvent    `json:"events,omitempty"`
	Steers    []AutoRunSteer    `json:"steers,omitempty"`
}

// ClaimedAutoRun 打包远端 lagrangian-agent 领单后独立执行所需的全量上下文、附件与断点恢复数据。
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

// AutoPickupRule 是基于任务标签自动入队的隐藏后端规则模型
// （受 components.runner.enable_auto_pickup 门控，默认关闭且不在前端暴露）。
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

// BuiltinWorkflowTemplates 返回 5 个语言与技术栈无关的通用内置工程模板，
// 首次启动时写入 SQLite，用户可自由编辑定制并支持随时恢复默认。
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

// EnvLockWaiter 记录正在排队等待特定共享环境锁的运行任务及其申请模式（shared 读锁 / exclusive 写锁）。
type EnvLockWaiter struct {
	RunID     string    `json:"run_id"`
	Mode      string    `json:"mode,omitempty"` // "shared" | "exclusive"
	Stage     string    `json:"stage,omitempty"`
	WaitingAt time.Time `json:"waiting_at"`
}

// EnvLockHolder 记录单个持有某环境锁的运行实例信息（共享读锁下可有多个并发持有者）。
type EnvLockHolder struct {
	RunID      string    `json:"run_id"`
	LockMode   string    `json:"lock_mode,omitempty"` // "shared" | "exclusive"
	Stage      string    `json:"stage,omitempty"`
	Status     string    `json:"status,omitempty"`
	TaskTitle  string    `json:"task_title,omitempty"`
	AcquiredAt time.Time `json:"acquired_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// EnvLockRecord 描述单个共享环境键（如测试环境）的当前持锁聚合状态与排队等待列表。
type EnvLockRecord struct {
	EnvKey          string          `json:"env_key"`
	LockMode        string          `json:"lock_mode,omitempty"` // "shared" | "exclusive"
	HolderRunID     string          `json:"holder_run_id"`
	HolderStage     string          `json:"holder_stage,omitempty"`
	HolderStatus    string          `json:"holder_status,omitempty"`
	HolderTaskTitle string          `json:"holder_task_title,omitempty"`
	Holders         []EnvLockHolder `json:"holders,omitempty"`
	AcquiredAt      time.Time       `json:"acquired_at"`
	UpdatedAt       time.Time       `json:"updated_at"`
	Waiters         []EnvLockWaiter `json:"waiters,omitempty"`
}
