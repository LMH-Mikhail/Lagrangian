// 文件职责：自主执行引擎（AutoRunner）核心编排服务，涵盖工作流模板、执行器配置、单条/批量入队、
// 本机调度与执行循环（含 Steer、主备 Failover 与自动重试）、远端节点认领/上报、人工决策挂起与恢复，以及隐藏自动接单规则。
// 关键不变量：本机并发调度受 runnerDispatchMu 串行化保护，同时满足全局并发、单 Runner 并发与串行批次互斥；
// 自动接单能力受隐藏特性开关 enable_auto_pickup 严格门控，默认关闭。

package core

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/config"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/runner"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

// ErrFeatureDisabled 在调用受隐藏开关门控且当前未启用的能力（如 auto_pickup_rules）时返回。
var ErrFeatureDisabled = errors.New("feature disabled")

// --- 工作流模板管理（内置可定制模板 + 用户自定义模板） ---

// WorkflowTemplateInput 表示创建或更新自主执行工作流模板的入参载荷。
type WorkflowTemplateInput struct {
	ID                 string                `json:"id"`
	Name               string                `json:"name"`
	Description        string                `json:"description"`
	WorkspaceMode      string                `json:"workspace_mode"` // "readonly" | "worktree"
	Stages             []string              `json:"stages"`
	Steps              []domain.WorkflowStep `json:"steps"`
	Edges              []domain.WorkflowEdge `json:"edges"`
	StepExecutionMode  string                `json:"step_execution_mode"` // "per_step" | "single_session"
	PromptTemplate     string                `json:"prompt_template"`
	AllowedPaths       []string `json:"allowed_paths"`
	ForbiddenPaths     []string `json:"forbidden_paths"`
	MaxDiffFiles       *int     `json:"max_diff_files"`
	MaxDiffLines       *int     `json:"max_diff_lines"`
	VerifyCommands     []string `json:"verify_commands"`
	ReproduceCommand   string   `json:"reproduce_command"`
	MaxFixRounds       *int     `json:"max_fix_rounds"`
	TimeoutSec         *int     `json:"timeout_sec"`
	DeliveryPolicy     string   `json:"delivery_policy"`
	ReviewLLMProfileID string   `json:"review_llm_profile_id"`
	Enabled            *bool    `json:"enabled"`
}

// ListWorkflowTemplates 返回对用户可见的全部工作流模板列表（默认包含未验证模板、隐藏已标记隐藏项）。
func (s *Service) ListWorkflowTemplates(ctx context.Context) ([]domain.WorkflowTemplate, error) {
	return s.ListWorkflowTemplatesWithOptions(ctx, WorkflowTemplateListOptions{
		IncludeUnverified: true,
		IncludeHidden:     false,
	})
}

// CreateWorkflowTemplate 校验并规范化步骤、有向边及安全门禁参数，创建自定义工作流模板。
func (s *Service) CreateWorkflowTemplate(ctx context.Context, in WorkflowTemplateInput) (domain.WorkflowTemplate, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.WorkflowTemplate{}, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return domain.WorkflowTemplate{}, fmt.Errorf("%w: 工作流模板名称不能为空", ErrValidation)
	}
	wsMode := normalizeWorkspaceMode(in.WorkspaceMode)
	steps, stepErr := normalizeWorkflowSteps(in.Steps)
	if stepErr != nil {
		return domain.WorkflowTemplate{}, stepErr
	}
	edges := normalizeWorkflowEdges(steps, in.Edges)
	stages := normalizeStages(in.Stages)
	if len(stages) == 0 && len(steps) == 0 {
		stages = []string{"context_gather", "plan_contract", "execute", "scope_guard", "verify_gate", "independent_review", "deliver"}
	}
	policy := normalizeDeliveryPolicy(in.DeliveryPolicy)
	maxFiles := 25
	if in.MaxDiffFiles != nil && *in.MaxDiffFiles >= 0 {
		maxFiles = *in.MaxDiffFiles
	}
	maxLines := 1200
	if in.MaxDiffLines != nil && *in.MaxDiffLines >= 0 {
		maxLines = *in.MaxDiffLines
	}
	maxFix := 2
	if in.MaxFixRounds != nil && *in.MaxFixRounds >= 0 {
		maxFix = *in.MaxFixRounds
	}
	timeout := 1800
	if in.TimeoutSec != nil && *in.TimeoutSec > 0 {
		timeout = *in.TimeoutSec
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	return store.CreateWorkflowTemplate(ctx, domain.WorkflowTemplate{
		ID:                 strings.TrimSpace(in.ID),
		Name:               name,
		Description:        strings.TrimSpace(in.Description),
		Builtin:            false,
		WorkspaceMode:      wsMode,
		Stages:             stages,
		Steps:              steps,
		Edges:              edges,
		StepExecutionMode:  normalizeStepExecutionMode(in.StepExecutionMode),
		PromptTemplate:     strings.TrimSpace(in.PromptTemplate),
		AllowedPaths:       cleanStrings(in.AllowedPaths),
		ForbiddenPaths:     cleanStrings(in.ForbiddenPaths),
		MaxDiffFiles:       maxFiles,
		MaxDiffLines:       maxLines,
		VerifyCommands:     cleanStrings(in.VerifyCommands),
		ReproduceCommand:   strings.TrimSpace(in.ReproduceCommand),
		MaxFixRounds:       maxFix,
		TimeoutSec:         timeout,
		DeliveryPolicy:     policy,
		ReviewLLMProfileID: strings.TrimSpace(in.ReviewLLMProfileID),
		Enabled:            enabled,
	})
}

// UpdateWorkflowTemplate 局部更新工作流模板；知识库同步来源的只读模板禁止在此修改，以维护单一真源。
func (s *Service) UpdateWorkflowTemplate(ctx context.Context, id string, in WorkflowTemplateInput) (domain.WorkflowTemplate, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.WorkflowTemplate{}, err
	}
	return store.UpdateWorkflowTemplate(ctx, strings.TrimSpace(id), func(t *domain.WorkflowTemplate) error {
		if t.ReadOnly || t.SourceKind == "knowledge_base" {
			return fmt.Errorf("%w: 知识库同步模板为只读真源，请直接在知识库文档修改并重新同步", ErrValidation)
		}
		if n := strings.TrimSpace(in.Name); n != "" {
			t.Name = n
		}
		if in.Description != "" {
			t.Description = strings.TrimSpace(in.Description)
		}
		if strings.TrimSpace(in.WorkspaceMode) != "" {
			t.WorkspaceMode = normalizeWorkspaceMode(in.WorkspaceMode)
		}
		if in.Stages != nil {
			cleaned := normalizeStages(in.Stages)
			if len(cleaned) > 0 {
				t.Stages = cleaned
			}
		}
		if in.Steps != nil {
			cleanedSteps, sErr := normalizeWorkflowSteps(in.Steps)
			if sErr != nil {
				return sErr
			}
			t.Steps = cleanedSteps
		}
		if in.Edges != nil {
			t.Edges = normalizeWorkflowEdges(t.Steps, in.Edges)
		} else if in.Steps != nil && len(t.Edges) > 0 {
			t.Edges = normalizeWorkflowEdges(t.Steps, t.Edges)
		}
		if strings.TrimSpace(in.StepExecutionMode) != "" {
			t.StepExecutionMode = normalizeStepExecutionMode(in.StepExecutionMode)
		}
		if strings.TrimSpace(in.PromptTemplate) != "" {
			t.PromptTemplate = strings.TrimSpace(in.PromptTemplate)
		}
		if in.AllowedPaths != nil {
			t.AllowedPaths = cleanStrings(in.AllowedPaths)
		}
		if in.ForbiddenPaths != nil {
			t.ForbiddenPaths = cleanStrings(in.ForbiddenPaths)
		}
		if in.MaxDiffFiles != nil && *in.MaxDiffFiles >= 0 {
			t.MaxDiffFiles = *in.MaxDiffFiles
		}
		if in.MaxDiffLines != nil && *in.MaxDiffLines >= 0 {
			t.MaxDiffLines = *in.MaxDiffLines
		}
		if in.VerifyCommands != nil {
			t.VerifyCommands = cleanStrings(in.VerifyCommands)
		}
		if in.ReproduceCommand != "" {
			t.ReproduceCommand = strings.TrimSpace(in.ReproduceCommand)
		}
		if in.MaxFixRounds != nil && *in.MaxFixRounds >= 0 {
			t.MaxFixRounds = *in.MaxFixRounds
		}
		if in.TimeoutSec != nil && *in.TimeoutSec > 0 {
			t.TimeoutSec = *in.TimeoutSec
		}
		if strings.TrimSpace(in.DeliveryPolicy) != "" {
			t.DeliveryPolicy = normalizeDeliveryPolicy(in.DeliveryPolicy)
		}
		t.ReviewLLMProfileID = strings.TrimSpace(in.ReviewLLMProfileID)
		if in.Enabled != nil {
			t.Enabled = *in.Enabled
		}
		return nil
	})
}

// ResetBuiltinWorkflowTemplate 将已被用户修改的内置工作流模板恢复为平台出厂默认定义。
func (s *Service) ResetBuiltinWorkflowTemplate(ctx context.Context, id string) (domain.WorkflowTemplate, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.WorkflowTemplate{}, err
	}
	var def *domain.WorkflowTemplate
	for _, b := range domain.BuiltinWorkflowTemplates() {
		if b.ID == strings.TrimSpace(id) {
			copyB := b
			def = &copyB
			break
		}
	}
	if def == nil {
		return domain.WorkflowTemplate{}, fmt.Errorf("%w: %q 不是内置工作流模板", ErrValidation, id)
	}
	return store.UpdateWorkflowTemplate(ctx, def.ID, func(t *domain.WorkflowTemplate) error {
		t.Name = def.Name
		t.Description = def.Description
		t.WorkspaceMode = def.WorkspaceMode
		t.Stages = def.Stages
		t.Steps = def.Steps
		t.Edges = def.Edges
		t.StepExecutionMode = "per_step"
		t.PromptTemplate = def.PromptTemplate
		t.AllowedPaths = def.AllowedPaths
		t.ForbiddenPaths = def.ForbiddenPaths
		t.MaxDiffFiles = def.MaxDiffFiles
		t.MaxDiffLines = def.MaxDiffLines
		t.VerifyCommands = def.VerifyCommands
		t.ReproduceCommand = def.ReproduceCommand
		t.MaxFixRounds = def.MaxFixRounds
		t.TimeoutSec = def.TimeoutSec
		t.DeliveryPolicy = def.DeliveryPolicy
		t.ReviewLLMProfileID = def.ReviewLLMProfileID
		t.Enabled = def.Enabled
		return nil
	})
}

// DeleteWorkflowTemplate 删除指定的自定义工作流模板。
func (s *Service) DeleteWorkflowTemplate(ctx context.Context, id string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteWorkflowTemplate(ctx, strings.TrimSpace(id))
}

// --- Agent Runners ---

// AgentRunnerInput 表示创建或更新自主执行器（本机 CLI 或远端工作节点）的配置入参。
type AgentRunnerInput struct {
	Name            string `json:"name"`
	Driver          string `json:"driver"`         // "codex_cli" | "claude_code" | "generic_cli"
	ExecutionMode   string `json:"execution_mode"` // "local_runner" | "remote_worker"
	WorkstationID        string   `json:"workstation_id"`
	CommandTemplate      string   `json:"command_template"`
	TimeoutSec           *int     `json:"timeout_sec"`
	InactivityTimeoutSec *int     `json:"inactivity_timeout_sec"`
	MaxConcurrent        *int     `json:"max_concurrent"`
	FallbackRunnerIDs    []string `json:"fallback_runner_ids"`
	Enabled              *bool    `json:"enabled"`
}

// ListAgentRunners 返回全部已注册的自主执行器列表。
func (s *Service) ListAgentRunners(ctx context.Context) ([]domain.AgentRunner, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListAgentRunners(ctx)
}

// CreateAgentRunner 校验执行模式与超时/并发参数并创建执行器；remote_worker 模式必须绑定 workstation_id。
func (s *Service) CreateAgentRunner(ctx context.Context, in AgentRunnerInput) (domain.AgentRunner, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.AgentRunner{}, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return domain.AgentRunner{}, fmt.Errorf("%w: 执行器名称不能为空", ErrValidation)
	}
	driver := normalizeRunnerDriver(in.Driver)
	mode := normalizeExecutionMode(in.ExecutionMode)
	if mode == "remote_worker" && strings.TrimSpace(in.WorkstationID) == "" {
		return domain.AgentRunner{}, fmt.Errorf("%w: remote_worker 模式必须指定 workstation_id", ErrValidation)
	}
	timeout := 1800
	if in.TimeoutSec != nil && *in.TimeoutSec > 0 {
		timeout = *in.TimeoutSec
	}
	inactivity := 600
	if in.InactivityTimeoutSec != nil && *in.InactivityTimeoutSec > 0 {
		inactivity = *in.InactivityTimeoutSec
	}
	maxConc := 0
	if in.MaxConcurrent != nil && *in.MaxConcurrent >= 0 {
		maxConc = *in.MaxConcurrent
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	return store.CreateAgentRunner(ctx, domain.AgentRunner{
		Name:                 name,
		Driver:               driver,
		ExecutionMode:        mode,
		WorkstationID:        strings.TrimSpace(in.WorkstationID),
		CommandTemplate:      strings.TrimSpace(in.CommandTemplate),
		TimeoutSec:           timeout,
		InactivityTimeoutSec: inactivity,
		MaxConcurrent:        maxConc,
		FallbackRunnerIDs:    in.FallbackRunnerIDs,
		Enabled:              enabled,
	})
}

// UpdateAgentRunner 更新执行器配置（含备用 Failover 链与并发上限），成功后立即触发一次本机队列调度检查。
func (s *Service) UpdateAgentRunner(ctx context.Context, id string, in AgentRunnerInput) (domain.AgentRunner, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.AgentRunner{}, err
	}
	updated, err := store.UpdateAgentRunner(ctx, strings.TrimSpace(id), func(r *domain.AgentRunner) error {
		if n := strings.TrimSpace(in.Name); n != "" {
			r.Name = n
		}
		if strings.TrimSpace(in.Driver) != "" {
			r.Driver = normalizeRunnerDriver(in.Driver)
		}
		if strings.TrimSpace(in.ExecutionMode) != "" {
			r.ExecutionMode = normalizeExecutionMode(in.ExecutionMode)
		}
		if in.WorkstationID != "" || r.ExecutionMode == "local_runner" {
			r.WorkstationID = strings.TrimSpace(in.WorkstationID)
		}
		if strings.TrimSpace(in.CommandTemplate) != "" {
			r.CommandTemplate = strings.TrimSpace(in.CommandTemplate)
		}
		if in.TimeoutSec != nil && *in.TimeoutSec > 0 {
			r.TimeoutSec = *in.TimeoutSec
		}
		if in.InactivityTimeoutSec != nil && *in.InactivityTimeoutSec > 0 {
			r.InactivityTimeoutSec = *in.InactivityTimeoutSec
		}
		if in.MaxConcurrent != nil && *in.MaxConcurrent >= 0 {
			r.MaxConcurrent = *in.MaxConcurrent
		}
		if in.FallbackRunnerIDs != nil {
			r.FallbackRunnerIDs = in.FallbackRunnerIDs
		}
		if in.Enabled != nil {
			r.Enabled = *in.Enabled
		}
		return nil
	})
	if err == nil && s.schedulerCtx != nil {
		go s.dispatchLocalAutoRuns(s.schedulerCtx, time.Now())
	}
	return updated, err
}

// DeleteAgentRunner 删除指定的自主执行器配置。
func (s *Service) DeleteAgentRunner(ctx context.Context, id string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteAgentRunner(ctx, strings.TrimSpace(id))
}

// --- Explicit Run Enqueue, Local Execution, Remote Claim & Report ---

// EnqueueAutoRunInput 表示提交单条或批量自主执行任务的完整契约与调度配置。
type EnqueueAutoRunInput struct {
	TaskID             string             `json:"task_id"`
	TemplateID         string             `json:"template_id"`
	RunnerID           string             `json:"runner_id"`
	ExecutionMode      string             `json:"execution_mode"`
	WorkstationID      string             `json:"workstation_id"`
	RepoPath           string             `json:"repo_path"`
	BaseBranch         string             `json:"base_branch"`
	ScheduleMode       string             `json:"schedule_mode"`   // "immediate" | "window" | "scheduled"
	ScheduleWindow     string             `json:"schedule_window"` // e.g. "23:00-07:00"
	ScheduledAt        string             `json:"scheduled_at"`    // RFC3339
	DeliveryPolicy     string             `json:"delivery_policy"` // optional override
	Goal               string             `json:"goal"`
	AcceptanceCriteria string             `json:"acceptance_criteria"`
	ReferenceAnchors   []string           `json:"reference_anchors"`
	AllowedPaths       []string           `json:"allowed_paths"`
	ForbiddenPaths     []string           `json:"forbidden_paths"`
	VerifyCommands     []string           `json:"verify_commands"`
	ReproduceCommand   string             `json:"reproduce_command"`
	Contract           domain.RunContract `json:"contract"`
	MaxAttempts        int                `json:"max_attempts,omitempty"`
	DependsOnRunID     string             `json:"depends_on_run_id,omitempty"`
	TriggerOn          string             `json:"trigger_on,omitempty"` // "succeeded" | "completed"
	ScheduleID         string             `json:"schedule_id,omitempty"`
}

// EnqueueAutoRun 组装运行契约、校验环境锁与调度参数后创建排队中的 AutoRun，并反向同步工单关联至父任务。
func (s *Service) EnqueueAutoRun(ctx context.Context, in EnqueueAutoRunInput) (domain.AutoRunDetail, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	run, initialStages, err := s.prepareAutoRunSpec(ctx, store, cfg, in)
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	created, err := store.CreateAutoRun(ctx, run, initialStages)
	if err == nil {
		s.syncAutoRunBacklinksToTask(ctx, created.Run, false)
	}
	return created, err
}

func replaceIssuePlaceholders(raw string, ir domain.RunIssueRef) string {
	if raw == "" {
		return ""
	}
	repl := strings.NewReplacer(
		"{issue_key}", strings.TrimSpace(ir.Key),
		"{issue_title}", strings.TrimSpace(ir.Title),
		"{issue_url}", strings.TrimSpace(ir.WebURL),
	)
	return repl.Replace(raw)
}

// EnqueueAutoRunBatch 将挂载了多个外部工单的共享契约按工单去重拆分为 N 条独立 AutoRun（共享同一 batch_id），
// 并替换每条子任务目标、说明与步骤中的 {issue_key}/{issue_title}/{issue_url} 占位符，确保子任务间工作区与范围严格隔离。
func (s *Service) EnqueueAutoRunBatch(ctx context.Context, in EnqueueAutoRunInput) (string, []domain.AutoRunDetail, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return "", nil, err
	}
	seen := make(map[string]bool, len(in.Contract.IssueRefs))
	issues := make([]domain.RunIssueRef, 0, len(in.Contract.IssueRefs))
	for _, ir := range in.Contract.IssueRefs {
		k := strings.TrimSpace(ir.Key)
		if k == "" {
			continue
		}
		canon := strings.ToUpper(k)
		if seen[canon] {
			continue
		}
		seen[canon] = true
		ir.Key = k
		issues = append(issues, ir)
	}
	if len(issues) == 0 {
		return "", nil, fmt.Errorf("%w: 请至少挂载 1 个外部工单用于按工单批量拆分入队", ErrValidation)
	}

	batchID := "batch-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	type preparedItem struct {
		run    domain.AutoRun
		stages []string
	}
	prepared := make([]preparedItem, 0, len(issues))

	for _, ir := range issues {
		itemIn := in
		c := in.Contract
		c.BatchID = batchID
		c.BatchMode = normalizeBatchMode(in.Contract.BatchMode)
		c.IssueRefs = []domain.RunIssueRef{ir}
		if len(in.Contract.Repos) > 0 {
			c.Repos = append([]domain.RunRepoTarget(nil), in.Contract.Repos...)
		}
		if len(in.Contract.KnowledgeRefs) > 0 {
			c.KnowledgeRefs = append([]domain.RunKnowledgeRef(nil), in.Contract.KnowledgeRefs...)
		}
		if len(in.Contract.AttachmentIDs) > 0 {
			c.AttachmentIDs = append([]string(nil), in.Contract.AttachmentIDs...)
		}
		if len(in.Contract.Edges) > 0 {
			c.Edges = append([]domain.WorkflowEdge(nil), in.Contract.Edges...)
		}
		if len(in.Contract.Steps) > 0 {
			c.Steps = make([]domain.WorkflowStep, len(in.Contract.Steps))
			for j, st := range in.Contract.Steps {
				stCopy := st
				stCopy.Prompt = replaceIssuePlaceholders(st.Prompt, ir)
				if len(st.Commands) > 0 {
					stCopy.Commands = make([]string, len(st.Commands))
					for k, cmd := range st.Commands {
						stCopy.Commands[k] = replaceIssuePlaceholders(cmd, ir)
					}
				}
				c.Steps[j] = stCopy
			}
		}

		rawGoal := strings.TrimSpace(c.Goal)
		if rawGoal == "" {
			rawGoal = strings.TrimSpace(in.Goal)
		}
		if rawGoal != "" && !strings.Contains(rawGoal, "{issue_key}") && !strings.Contains(rawGoal, "{issue_title}") {
			c.BatchTitle = rawGoal
		} else if strings.TrimSpace(c.BatchTitle) == "" {
			c.BatchTitle = rawGoal
		}
		if strings.Contains(rawGoal, "{issue_key}") || strings.Contains(rawGoal, "{issue_title}") {
			c.Goal = replaceIssuePlaceholders(rawGoal, ir)
		} else if rawGoal == "" {
			c.Goal = strings.TrimSpace(ir.Key + " " + ir.Title)
		} else {
			c.Goal = fmt.Sprintf("[%s] %s", ir.Key, rawGoal)
		}
		itemIn.Goal = c.Goal
		c.Description = replaceIssuePlaceholders(c.Description, ir)
		c.AcceptanceCriteria = replaceIssuePlaceholders(c.AcceptanceCriteria, ir)
		itemIn.AcceptanceCriteria = replaceIssuePlaceholders(itemIn.AcceptanceCriteria, ir)
		c.PromptTemplate = replaceIssuePlaceholders(c.PromptTemplate, ir)
		itemIn.Contract = c

		run, initialStages, perr := s.prepareAutoRunSpec(ctx, store, cfg, itemIn)
		if perr != nil {
			return "", nil, perr
		}
		prepared = append(prepared, preparedItem{run: run, stages: initialStages})
	}

	created := make([]domain.AutoRunDetail, 0, len(prepared))
	for _, p := range prepared {
		det, cerr := store.CreateAutoRun(ctx, p.run, p.stages)
		if cerr != nil {
			return batchID, created, cerr
		}
		s.syncAutoRunBacklinksToTask(ctx, det.Run, false)
		created = append(created, det)
	}
	return batchID, created, nil
}

// CancelAutoRunBatch 仅取消指定批次中仍处于 queued 状态的待执行子任务，不打断已运行中或已结束的记录。
func (s *Service) CancelAutoRunBatch(ctx context.Context, batchID string) (int, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return 0, err
	}
	bid := strings.TrimSpace(batchID)
	if bid == "" {
		return 0, fmt.Errorf("%w: batch_id 不能为空", ErrValidation)
	}
	runs, err := store.ListAutoRuns(ctx, "", "queued", 200)
	if err != nil {
		return 0, err
	}
	canceled := 0
	for _, r := range runs {
		if strings.TrimSpace(r.Contract.BatchID) == bid {
			if _, cerr := s.CancelAutoRun(ctx, r.ID); cerr == nil {
				canceled++
			}
		}
	}
	return canceled, nil
}

// DeleteAutoRun 删除非运行态的 AutoRun 记录，释放残留环境锁并尽力清理临时本地 Worktree，
// 同时保留 Git 分支提交与任务台账中的历史进展记录。
func (s *Service) DeleteAutoRun(ctx context.Context, runID string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	id := strings.TrimSpace(runID)
	detail, err := store.GetAutoRunDetail(ctx, id)
	if err != nil {
		return err
	}
	if detail.Run.Status == "running" || detail.Run.Status == "claimed" {
		return fmt.Errorf("%w: 运行中的自动化任务不可直接删除，请先取消执行", ErrValidation)
	}
	_ = s.ReleaseEnvLocksByRun(ctx, detail.Run.ID)
	if detail.Run.ExecutionMode == "local_runner" && detail.Run.WorktreePath != "" && !detail.Run.WorktreeCleaned {
		if _, cerr := s.CleanupRunWorktree(ctx, detail.Run.ID); cerr != nil {
			log.Printf("[runner] delete %s: best-effort worktree cleanup failed (%v), continuing DB delete", detail.Run.ID, cerr)
		}
	}
	return store.DeleteAutoRun(ctx, detail.Run.ID)
}

// DeleteAutoRunBatch 在确认批次内不存在 claimed/running 子任务后，整批删除该 batchID 下的全部记录。
func (s *Service) DeleteAutoRunBatch(ctx context.Context, batchID string) (int, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return 0, err
	}
	bid := strings.TrimSpace(batchID)
	if bid == "" {
		return 0, fmt.Errorf("%w: batch_id 不能为空", ErrValidation)
	}
	runs, err := store.ListAutoRuns(ctx, "", "", 500)
	if err != nil {
		return 0, err
	}
	var targets []domain.AutoRun
	for _, r := range runs {
		if strings.TrimSpace(r.Contract.BatchID) == bid {
			if r.Status == "running" || r.Status == "claimed" {
				return 0, fmt.Errorf("%w: 该批次仍有运行中的子任务（%s），请先取消后再整批删除", ErrValidation, r.ID)
			}
			targets = append(targets, r)
		}
	}
	if len(targets) == 0 {
		return 0, storage.ErrNotFound
	}
	deleted := 0
	for _, r := range targets {
		if err := s.DeleteAutoRun(ctx, r.ID); err != nil {
			return deleted, err
		}
		deleted++
	}
	return deleted, nil
}

// UpdateAutoRun 原地编辑非运行态（非 claimed/running）的 AutoRun 参数并重置为 queued 状态，清空旧日志与报错。
func (s *Service) UpdateAutoRun(ctx context.Context, runID string, in EnqueueAutoRunInput) (domain.AutoRunDetail, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	detail, err := store.GetAutoRunDetail(ctx, strings.TrimSpace(runID))
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	if detail.Run.Status == "running" || detail.Run.Status == "claimed" {
		return domain.AutoRunDetail{}, fmt.Errorf("%w: 任务正在执行中，请先取消后再编辑", ErrValidation)
	}
	if strings.TrimSpace(in.TaskID) == "" {
		in.TaskID = detail.Run.TaskID
	}
	run, initialStages, err := s.prepareAutoRunSpec(ctx, store, cfg, in)
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	run.ID = detail.Run.ID
	return store.ReplaceAutoRunConfig(ctx, run, initialStages)
}

func (s *Service) prepareAutoRunSpec(ctx context.Context, store *storage.Store, cfg config.Config, in EnqueueAutoRunInput) (domain.AutoRun, []string, error) {
	taskDetail, err := s.GetTaskDetail(ctx, strings.TrimSpace(in.TaskID))
	if err != nil {
		return domain.AutoRun{}, nil, err
	}
	tplID := strings.TrimSpace(in.TemplateID)
	hasInlineFlow := len(in.Contract.Steps) > 0 || len(in.Contract.Stages) > 0
	var tpl domain.WorkflowTemplate
	if (tplID == "" || tplID == "custom") && hasInlineFlow {
		tplID = "custom"
		tpl = domain.WorkflowTemplate{
			ID:                "custom",
			Name:              "任务专属流程",
			WorkspaceMode:     "worktree",
			StepExecutionMode: "per_step",
			MaxDiffFiles:      25,
			MaxDiffLines:      1200,
			MaxFixRounds:      2,
			TimeoutSec:        1800,
			DeliveryPolicy:    "local_branch_only",
			Enabled:           true,
		}
	} else {
		if tplID == "" {
			tplID = "feature"
		}
		tpl, err = store.GetWorkflowTemplate(ctx, tplID)
		if err != nil {
			return domain.AutoRun{}, nil, err
		}
	}

	var agRunner domain.AgentRunner
	execMode := "local_runner"
	wsID := ""
	if rid := strings.TrimSpace(in.RunnerID); rid != "" {
		agRunner, err = store.GetAgentRunner(ctx, rid)
		if err != nil {
			return domain.AutoRun{}, nil, err
		}
		execMode = agRunner.ExecutionMode
		wsID = agRunner.WorkstationID
	} else {
		runners, _ := store.ListAgentRunners(ctx)
		for _, r := range runners {
			if r.Enabled {
				agRunner = r
				execMode = r.ExecutionMode
				wsID = r.WorkstationID
				break
			}
		}
	}

	if strings.TrimSpace(in.ExecutionMode) != "" {
		execMode = normalizeExecutionMode(in.ExecutionMode)
	}
	if strings.TrimSpace(in.WorkstationID) != "" {
		wsID = strings.TrimSpace(in.WorkstationID)
	}

	repoPath := strings.TrimSpace(in.RepoPath)
	baseBranch := strings.TrimSpace(in.BaseBranch)

	contract := in.Contract
	if len(contract.Repos) > 0 {
		seenRepo := map[string]bool{}
		cleanRepos := make([]domain.RunRepoTarget, 0, len(contract.Repos))
		for _, rt := range contract.Repos {
			rp := strings.TrimSpace(rt.RepoPath)
			if rp == "" || seenRepo[rp] {
				continue
			}
			seenRepo[rp] = true
			name := strings.TrimSpace(rt.RepoName)
			if name == "" {
				name = filepath.Base(strings.TrimRight(rp, "/"))
			}
			cleanRepos = append(cleanRepos, domain.RunRepoTarget{
				RepoName:   name,
				RepoPath:   rp,
				BaseBranch: strings.TrimSpace(rt.BaseBranch),
			})
		}
		contract.Repos = cleanRepos
	}
	if len(contract.Repos) > 0 {
		repoPath = contract.Repos[0].RepoPath
		baseBranch = contract.Repos[0].BaseBranch
	} else if repoPath == "" && len(taskDetail.Repos) > 0 {
		repoPath = taskDetail.Repos[0].RepoPath
		if baseBranch == "" {
			baseBranch = taskDetail.Repos[0].BranchName
		}
	}
	if strings.TrimSpace(contract.Goal) == "" && strings.TrimSpace(in.Goal) != "" {
		contract.Goal = strings.TrimSpace(in.Goal)
	}
	if strings.TrimSpace(contract.AcceptanceCriteria) == "" && strings.TrimSpace(in.AcceptanceCriteria) != "" {
		contract.AcceptanceCriteria = strings.TrimSpace(in.AcceptanceCriteria)
	}
	if len(contract.ReferenceAnchors) == 0 && len(in.ReferenceAnchors) > 0 {
		contract.ReferenceAnchors = cleanStrings(in.ReferenceAnchors)
	}
	if len(contract.AllowedPaths) == 0 && len(in.AllowedPaths) > 0 {
		contract.AllowedPaths = cleanStrings(in.AllowedPaths)
	}
	if len(contract.ForbiddenPaths) == 0 && len(in.ForbiddenPaths) > 0 {
		contract.ForbiddenPaths = cleanStrings(in.ForbiddenPaths)
	}
	if len(contract.VerifyCommands) == 0 && len(in.VerifyCommands) > 0 {
		contract.VerifyCommands = cleanStrings(in.VerifyCommands)
	}
	if strings.TrimSpace(contract.ReproduceCommand) == "" && strings.TrimSpace(in.ReproduceCommand) != "" {
		contract.ReproduceCommand = strings.TrimSpace(in.ReproduceCommand)
	}
	if strings.TrimSpace(contract.Goal) == "" {
		contract.Goal = taskDetail.Task.Title
	}
	if strings.TrimSpace(contract.AcceptanceCriteria) == "" {
		contract.AcceptanceCriteria = taskDetail.Task.Description
		if contract.AcceptanceCriteria == "" {
			contract.AcceptanceCriteria = taskDetail.Task.NextAction
		}
	}
	if contract.WorkspaceMode == "" {
		contract.WorkspaceMode = tpl.WorkspaceMode
	}
	if len(contract.Steps) > 0 {
		normSteps, serr := normalizeWorkflowSteps(contract.Steps)
		if serr != nil {
			return domain.AutoRun{}, nil, serr
		}
		contract.Steps = normSteps
	}
	if len(contract.Steps) == 0 && len(contract.Stages) == 0 {
		if len(tpl.Steps) > 0 {
			contract.Steps = tpl.Steps
			if len(contract.Edges) == 0 && len(tpl.Edges) > 0 {
				contract.Edges = tpl.Edges
			}
		} else {
			contract.Stages = tpl.Stages
		}
	}
	if len(contract.Steps) > 0 && len(contract.Edges) > 0 {
		contract.Edges = normalizeWorkflowEdges(contract.Steps, contract.Edges)
	} else if len(contract.Steps) == 0 {
		contract.Edges = nil
	}
	if strings.TrimSpace(contract.StepExecutionMode) == "" {
		contract.StepExecutionMode = normalizeStepExecutionMode(tpl.StepExecutionMode)
	} else {
		contract.StepExecutionMode = normalizeStepExecutionMode(contract.StepExecutionMode)
	}

	contract.TargetEnv = strings.TrimSpace(contract.TargetEnv)
	if len(contract.Steps) > 0 {
		for _, st := range contract.Steps {
			if st.Enabled && st.RequireEnvLock && runner.ResolveStepEnvLockKey(st, contract.TargetEnv) == "" {
				return domain.AutoRun{}, nil, fmt.Errorf("%w: 步骤「%s」开启了环境锁，请填写该步骤的环境锁标识或在任务中指定「目标环境」", ErrValidation, st.Name)
			}
		}
	}

	schedMode := normalizeScheduleMode(in.ScheduleMode)
	schedWindow := strings.TrimSpace(in.ScheduleWindow)
	if schedMode == "window" && schedWindow == "" {
		schedWindow = cfg.Components.Runner.DefaultWindow
	}
	var schedAt *time.Time
	if schedMode == "scheduled" && strings.TrimSpace(in.ScheduledAt) != "" {
		parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(in.ScheduledAt))
		if err != nil {
			return domain.AutoRun{}, nil, fmt.Errorf("%w: scheduled_at 需为 RFC3339 时间格式", ErrValidation)
		}
		schedAt = &parsed
	}

	deliveryPolicy := tpl.DeliveryPolicy
	if strings.TrimSpace(in.DeliveryPolicy) != "" {
		deliveryPolicy = normalizeDeliveryPolicy(in.DeliveryPolicy)
	}

	initialStages := contract.Stages
	if len(contract.Steps) > 0 {
		initialStages = runner.CustomStepStageKeysForMode(contract.Steps, contract.StepExecutionMode)
	}

	return domain.AutoRun{
		TaskID:         taskDetail.Task.ID,
		TemplateID:     tpl.ID,
		RunnerID:       agRunner.ID,
		ExecutionMode:  execMode,
		WorkstationID:  wsID,
		RepoPath:       repoPath,
		BaseBranch:     baseBranch,
		ScheduleMode:   schedMode,
		ScheduleWindow: schedWindow,
		ScheduledAt:    schedAt,
		DeliveryPolicy: deliveryPolicy,
		Contract:       contract,
		Status:         "queued",
		MaxAttempts:    in.MaxAttempts,
		DependsOnRunID: strings.TrimSpace(in.DependsOnRunID),
		TriggerOn:      strings.TrimSpace(in.TriggerOn),
		ScheduleID:     strings.TrimSpace(in.ScheduleID),
	}, initialStages, nil
}

func (s *Service) resolveRunTemplate(ctx context.Context, store *storage.Store, run domain.AutoRun) (domain.WorkflowTemplate, error) {
	tid := strings.TrimSpace(run.TemplateID)
	if tid != "" && tid != "custom" {
		if tpl, err := store.GetWorkflowTemplate(ctx, tid); err == nil {
			return tpl, nil
		}
	}
	wsMode := strings.TrimSpace(run.Contract.WorkspaceMode)
	if wsMode == "" {
		wsMode = "worktree"
	}
	policy := strings.TrimSpace(run.DeliveryPolicy)
	if policy == "" {
		policy = "local_branch_only"
	}
	maxFiles := run.Contract.MaxDiffFiles
	if maxFiles <= 0 {
		maxFiles = 25
	}
	maxLines := run.Contract.MaxDiffLines
	if maxLines <= 0 {
		maxLines = 1200
	}
	timeoutSec := run.Contract.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 1800
	}
	return domain.WorkflowTemplate{
		ID:                "custom",
		Name:              "任务专属流程",
		WorkspaceMode:     wsMode,
		Stages:            run.Contract.Stages,
		Steps:             run.Contract.Steps,
		Edges:             run.Contract.Edges,
		StepExecutionMode: normalizeStepExecutionMode(run.Contract.StepExecutionMode),
		PromptTemplate:    run.Contract.PromptTemplate,
		AllowedPaths:      run.Contract.AllowedPaths,
		ForbiddenPaths:    run.Contract.ForbiddenPaths,
		MaxDiffFiles:      maxFiles,
		MaxDiffLines:      maxLines,
		VerifyCommands:    run.Contract.VerifyCommands,
		ReproduceCommand:  run.Contract.ReproduceCommand,
		MaxFixRounds:      run.Contract.MaxFixRounds,
		TimeoutSec:        timeoutSec,
		DeliveryPolicy:    policy,
		Enabled:           true,
	}, nil
}

// ListAutoRuns 按任务与状态条件查询自主执行记录列表（按创建时间倒序）。
func (s *Service) ListAutoRuns(ctx context.Context, taskID, status string, limit int) ([]domain.AutoRun, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListAutoRuns(ctx, taskID, status, limit)
}

// GetAutoRunDetail 返回单次自主执行的完整聚合详情（运行主记录、分阶段记录与挂起决策）。
func (s *Service) GetAutoRunDetail(ctx context.Context, runID string) (domain.AutoRunDetail, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	return store.GetAutoRunDetail(ctx, strings.TrimSpace(runID))
}

// CancelAutoRun 触发在途本机运行上下文取消、将未终态记录标记为 canceled、释放其环境锁，
// 并异步唤醒本机调度器以释放并发槽给后续排队任务。
func (s *Service) CancelAutoRun(ctx context.Context, runID string) (domain.AutoRun, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.AutoRun{}, err
	}
	s.mu.Lock()
	cancelFn := s.runCancels[strings.TrimSpace(runID)]
	s.mu.Unlock()
	if cancelFn != nil {
		cancelFn()
	}
	now := time.Now().UTC()
	updated, err := store.UpdateAutoRun(ctx, strings.TrimSpace(runID), func(r *domain.AutoRun) error {
		if r.Status == "succeeded" || r.Status == "failed" || r.Status == "canceled" {
			return nil
		}
		r.Status = "canceled"
		r.ErrorMsg = "用户手动取消"
		r.FinishedAt = &now
		return nil
	})
	if err == nil {
		_ = s.ReleaseEnvLocksByRun(context.Background(), strings.TrimSpace(runID))
		if s.schedulerCtx != nil {
			go s.dispatchLocalAutoRuns(s.schedulerCtx, time.Now())
		}
	}
	return updated, err
}

// CleanupRunWorktree 在移除临时本地 Worktree 前先归档验收截图与产物目录，确保清理现场后产物仍可回看。
func (s *Service) CleanupRunWorktree(ctx context.Context, runID string) (domain.AutoRun, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return domain.AutoRun{}, err
	}
	detail, err := store.GetAutoRunDetail(ctx, strings.TrimSpace(runID))
	if err != nil {
		return domain.AutoRun{}, err
	}
	// Preserve screenshots/artifacts before deleting the temporary worktree directory.
	s.archiveRunArtifacts(cfg.Storage.DataDir, detail.Run)
	if detail.Run.ExecutionMode == "local_runner" && detail.Run.WorktreePath != "" {
		if len(detail.Run.Contract.Repos) > 1 {
			for _, rt := range detail.Run.Contract.Repos {
				if rt.RepoPath != "" && rt.WorktreePath != "" {
					if err := runner.RemoveWorktree(ctx, rt.RepoPath, rt.WorktreePath); err != nil {
						return domain.AutoRun{}, fmt.Errorf("清理仓库 %s worktree 失败: %w", rt.RepoName, err)
					}
				}
			}
			_ = os.RemoveAll(detail.Run.WorktreePath)
		} else {
			if err := runner.RemoveWorktree(ctx, detail.Run.RepoPath, detail.Run.WorktreePath); err != nil {
				return domain.AutoRun{}, fmt.Errorf("清理 worktree 失败: %w", err)
			}
		}
	}
	return store.UpdateAutoRun(ctx, detail.Run.ID, func(r *domain.AutoRun) error {
		r.WorktreeCleaned = true
		return nil
	})
}

// ExecuteAutoRunNow 同步执行一条 local_runner 自主任务的主循环（供手动触发与本机后台调度器调用）：
// 解析本地/镜像仓库 -> 装载断点与上下文附件 -> 运行 L2 执行器 -> 依次处理运行中 Steer（不消耗重试预算）、
// 额度/鉴权故障自动切换备用执行器（Failover）与网络/无响应瞬时故障退避重试 -> 最终调用 finalizeAutoRun 统一收尾。
func (s *Service) ExecuteAutoRunNow(ctx context.Context, runID string) (domain.AutoRunDetail, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	detail, err := store.GetAutoRunDetail(ctx, strings.TrimSpace(runID))
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	if detail.Run.ExecutionMode != "local_runner" {
		return domain.AutoRunDetail{}, fmt.Errorf("%w: 该任务属于远端工作节点 (%s)，需由对应 lagrangian-agent 认领执行", ErrValidation, detail.Run.WorkstationID)
	}
	tpl, err := s.resolveRunTemplate(ctx, store, detail.Run)
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	var agRunner domain.AgentRunner
	if detail.Run.RunnerID != "" {
		agRunner, _ = store.GetAgentRunner(ctx, detail.Run.RunnerID)
	}

	now := time.Now().UTC()
	_, _ = store.UpdateAutoRun(ctx, detail.Run.ID, func(r *domain.AutoRun) error {
		r.Status = "running"
		r.ClaimedBy = "local_runner"
		r.StartedAt = &now
		return nil
	})

	runCtx, cancel := context.WithCancel(ctx)
	steerCh := s.registerRunSteerChan(detail.Run.ID)
	s.mu.Lock()
	if s.runCancels == nil {
		s.runCancels = map[string]context.CancelFunc{}
	}
	s.runCancels[detail.Run.ID] = cancel
	s.mu.Unlock()
	defer func() {
		cancel()
		s.unregisterRunSteerChan(detail.Run.ID)
		s.mu.Lock()
		delete(s.runCancels, detail.Run.ID)
		s.mu.Unlock()
	}()

	wtBase := cfg.Components.Runner.WorktreeBaseDir
	if wtBase == "" {
		wtBase = filepath.Join(cfg.Storage.DataDir, "worktrees")
	}

	resolvedRun, resolveErr := s.resolveRunReposForLocalExecution(runCtx, store, cfg, detail.Run)
	if resolveErr != nil {
		return s.finalizeAutoRun(context.Background(), detail.Run.ID, runner.ExecuteOutcome{
			Status:          "failed",
			CurrentStage:    "prepare_workspace",
			ErrorMsg:        resolveErr.Error(),
			FailureCategory: runner.ClassifyExecutionError(resolveErr.Error(), ""),
		})
	}
	detail.Run = resolvedRun

	candidateRunners := s.buildRunnerCandidateChain(runCtx, store, agRunner)
	runnerIdx := 0
	maxAttempts := detail.Run.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 2
	}
	attemptCount := detail.Run.AttemptCount
	cliSessionID := strings.TrimSpace(detail.Run.CLISessionID)
	var outcome runner.ExecuteOutcome

	for {
		curRunner := candidateRunners[runnerIdx]
		attemptCount++
		_, _ = store.UpdateAutoRun(context.Background(), detail.Run.ID, func(r *domain.AutoRun) error {
			r.Status = "running"
			r.AttemptCount = attemptCount
			r.MaxAttempts = maxAttempts
			r.ActiveRunnerID = curRunner.ID
			nowHB := time.Now().UTC()
			r.LastHeartbeatAt = &nowHB
			return nil
		})

		extraCtx, stagedFiles := s.buildRunContextAndFiles(runCtx, detail.Run, false)
		resumeSeq, resumeTranscript, resolvedDecisions := s.loadRunResumeCheckpoint(runCtx, store, detail.Run.ID)

		outcome = runner.Execute(runCtx, runner.ExecuteOptions{
			Run:               detail.Run,
			Template:          tpl,
			Runner:            curRunner,
			ExtraContext:      extraCtx,
			StagedFiles:       stagedFiles,
			WorktreeBaseDir:   wtBase,
			ResumeFromSeq:     resumeSeq,
			ResumeTranscript:  resumeTranscript,
			ResolvedDecisions: resolvedDecisions,
			CLISessionID:      cliSessionID,
			SteerCh:           steerCh,
			OnStage: func(st domain.AutoRunStage) {
				_ = store.UpsertAutoRunStage(context.Background(), st)
				_, _ = store.UpdateAutoRun(context.Background(), detail.Run.ID, func(r *domain.AutoRun) error {
					r.CurrentStage = st.Stage
					nowHB := time.Now().UTC()
					r.LastHeartbeatAt = &nowHB
					return nil
				})
			},
			OnWorkspaceReady: func(workBranch, worktreePath string, repos []domain.RunRepoTarget) {
				if workBranch != "" {
					detail.Run.WorkBranch = workBranch
				}
				if worktreePath != "" {
					detail.Run.WorktreePath = worktreePath
				}
				if len(repos) > 0 {
					detail.Run.Contract.Repos = repos
				}
				_, _ = store.UpdateAutoRun(context.Background(), detail.Run.ID, func(r *domain.AutoRun) error {
					if workBranch != "" {
						r.WorkBranch = workBranch
					}
					if worktreePath != "" {
						r.WorktreePath = worktreePath
					}
					if len(repos) > 0 {
						r.Contract.Repos = repos
					}
					return nil
				})
			},
			OnSessionID: func(sid string) {
				cliSessionID = sid
				_, _ = store.UpdateAutoRun(context.Background(), detail.Run.ID, func(r *domain.AutoRun) error {
					r.CLISessionID = sid
					return nil
				})
			},
			OnEvent: func(ev domain.AutoRunEvent) {
				ev.RunID = detail.Run.ID
				_, _ = store.AppendAutoRunEvent(context.Background(), ev)
			},
			OnHeartbeat: func() {
				_, _ = store.UpdateAutoRun(context.Background(), detail.Run.ID, func(r *domain.AutoRun) error {
					nowHB := time.Now().UTC()
					r.LastHeartbeatAt = &nowHB
					return nil
				})
			},
			OnReview: func(rctx context.Context, contract domain.RunContract, diffSummary, diffBody, outputMD string) (bool, string) {
				return s.runIndependentReview(rctx, tpl.ReviewLLMProfileID, contract, diffSummary, diffBody, outputMD)
			},
			OnDetectDecision: func(rctx context.Context, stageName, tail string) (*domain.PendingDecisionPrompt, bool) {
				return s.detectPendingDecisionWithLLM(rctx, stageName, tail)
			},
			EnvLocks: &runner.EnvLockCallbacks{
				Acquire: s.AcquireEnvLock,
				Release: func(rctx context.Context, envKey, runID string) {
					_ = s.ReleaseEnvLock(rctx, envKey, runID)
				},
			},
		})

		if outcome.CLISessionID != "" {
			cliSessionID = outcome.CLISessionID
		}
		if outcome.WorkBranch != "" {
			detail.Run.WorkBranch = outcome.WorkBranch
		}
		if outcome.WorktreePath != "" {
			detail.Run.WorktreePath = outcome.WorktreePath
		}

		// 1. 运行中实时插话（Steer）：保留原 Worktree 与会话立即原地继续，且不消耗故障重试额度。
		if outcome.Status == "steered" || outcome.SteerRequested != nil {
			attemptCount-- // steering does not consume retry budget
			_, _ = store.AppendAutoRunEvent(context.Background(), domain.AutoRunEvent{
				RunID: detail.Run.ID,
				Stage: outcome.CurrentStage,
				Kind:  "steer",
				Title: "正在应用插话指令继续执行",
				Body:  "已中断当前回合，保留工作区与会话继续执行新指令。",
			})
			continue
		}

		// 2. 自动容错：额度/鉴权失败优先沿备用链 Failover（清空旧 CLISessionID）；瞬时网络/无响应故障按退避自动断点重试。
		if outcome.Status == "failed" && runCtx.Err() == nil {
			cat := outcome.FailureCategory
			if cat == "" {
				cat = runner.ClassifyExecutionError(outcome.ErrorMsg, outcome.OutputMD)
				outcome.FailureCategory = cat
			}
			if runner.ShouldFailoverRunner(cat) && runnerIdx+1 < len(candidateRunners) {
				nextRunner := candidateRunners[runnerIdx+1]
				runnerIdx++
				cliSessionID = "" // new runner needs fresh CLI session
				_, _ = store.UpdateAutoRun(context.Background(), detail.Run.ID, func(r *domain.AutoRun) error {
					r.ActiveRunnerID = nextRunner.ID
					r.CLISessionID = ""
					return nil
				})
				_, _ = store.AppendAutoRunEvent(context.Background(), domain.AutoRunEvent{
					RunID: detail.Run.ID,
					Stage: outcome.CurrentStage,
					Kind:  "failover",
					Title: fmt.Sprintf("自动切换备用执行器：%s → %s", curRunner.Name, nextRunner.Name),
					Body:  fmt.Sprintf("原因（%s）：%s；已保留工作区从断点继续。", runner.FailureCategoryLabel(cat), outcome.ErrorMsg),
				})
				continue
			}
			effectiveMax := maxAttempts
			if cat == runner.FailureNetworkError && detail.Run.MaxAttempts <= 2 && effectiveMax < 3 {
				effectiveMax = 3
				maxAttempts = 3
			}
			if runner.ShouldAutoRetry(cat) && attemptCount < effectiveMax {
				backoff := runner.RetryBackoffDuration(cat, attemptCount)
				_, _ = store.AppendAutoRunEvent(context.Background(), domain.AutoRunEvent{
					RunID: detail.Run.ID,
					Stage: outcome.CurrentStage,
					Kind:  "retry",
					Title: fmt.Sprintf("自动断点重试（第 %d/%d 次）", attemptCount+1, effectiveMax),
					Body:  fmt.Sprintf("原因（%s）：%s；等待 %s 后保留原工作区现场重试当前步骤。", runner.FailureCategoryLabel(cat), outcome.ErrorMsg, backoff.Round(time.Second)),
				})
				select {
				case <-runCtx.Done():
				case <-time.After(backoff):
				}
				if runCtx.Err() == nil {
					continue
				}
			}
		}
		break
	}

	return s.finalizeAutoRun(context.Background(), detail.Run.ID, outcome)
}

// ClaimNextRemoteRun 供远端 lagrangian-agent 按 FIFO 顺序原子认领分配给该工作站的下一条可执行任务；
// 认领前同时校验工作站并发上限、单 Runner 并发上限、父依赖与串行批次互斥约束。
func (s *Service) ClaimNextRemoteRun(ctx context.Context, workstationID, runnerID string) (*domain.ClaimedAutoRun, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	wsID := strings.TrimSpace(workstationID)
	if wsID == "" {
		return nil, fmt.Errorf("%w: workstation_id 不能为空", ErrValidation)
	}
	wsLimit := cfg.Components.Runner.MaxConcurrent
	if wsLimit < 2 {
		wsLimit = 2
	}
	heldLocks := heldEnvLockRunIDs(ctx, store)
	active, _ := store.CountActiveAutoRuns(ctx, "remote_worker", wsID)
	if active >= wsLimit && len(heldLocks) == 0 {
		return nil, nil
	}
	queued, err := store.ListAutoRuns(ctx, "", "queued", 50)
	if err != nil {
		return nil, err
	}
	candidates := prioritizeLockHoldingQueuedRuns(ctx, store, queued, heldLocks, "remote_worker")
	now := time.Now()
	for _, r := range candidates {
		holdsLock := heldLocks[r.ID]
		if !holdsLock && active >= wsLimit {
			break
		}
		if r.ExecutionMode != "remote_worker" || r.WorkstationID != wsID {
			continue
		}
		if runnerID != "" && r.RunnerID != "" && r.RunnerID != runnerID {
			continue
		}
		if !isRunEligibleForExecution(ctx, store, r, now) {
			continue
		}
		if r.RunnerID != "" {
			if agRunner, rerr := store.GetAgentRunner(ctx, r.RunnerID); rerr == nil {
				if !agRunner.Enabled {
					continue
				}
				if !holdsLock {
					rMax := effectiveRunnerMaxConcurrent(agRunner.MaxConcurrent, cfg.Components.Runner.MaxConcurrent)
					if rActive, cerr := store.CountActiveAutoRunsByRunner(ctx, r.RunnerID); cerr == nil && rActive >= rMax {
						continue
					}
				}
			}
		}
		started := time.Now().UTC()
		updated, err := store.UpdateAutoRun(ctx, r.ID, func(cur *domain.AutoRun) error {
			if cur.Status != "queued" {
				return ErrValidation
			}
			cur.Status = "claimed"
			cur.ClaimedBy = wsID
			cur.StartedAt = &started
			return nil
		})
		if err != nil {
			continue
		}
		tpl, _ := s.resolveRunTemplate(ctx, store, updated)
		var agRunner domain.AgentRunner
		if updated.RunnerID != "" {
			agRunner, _ = store.GetAgentRunner(ctx, updated.RunnerID)
		}
		resumeSeq, resumeTranscript, resolvedDecisions := s.loadRunResumeState(ctx, updated.ID)
		remoteCtx, remoteFiles := s.buildRunContextAndFiles(ctx, updated, true)
		return &domain.ClaimedAutoRun{
			Run:               updated,
			Template:          tpl,
			Runner:            agRunner,
			Context:           remoteCtx,
			StagedFiles:       remoteFiles,
			ResumeFromSeq:     resumeSeq,
			ResumeTranscript:  resumeTranscript,
			ResolvedDecisions: resolvedDecisions,
		}, nil
	}
	return nil, nil
}

// RemoteRunReportInput 表示远端工作节点上报自主执行阶段与终态结果的入参载荷。
type RemoteRunReportInput struct {
	WorkstationID string                `json:"workstation_id"`
	Outcome       runner.ExecuteOutcome `json:"outcome"`
}

// ReportRemoteRun 接收远端工作节点上报的执行结果，必要时在服务端兜底识别隐式待确认提问并执行独立 LLM 审校，
// 随后经 finalizeAutoRun 统一完成任务进展回写、提交关联、产物归档与机器人 Outbox 通知。
func (s *Service) ReportRemoteRun(ctx context.Context, runID string, in RemoteRunReportInput) (domain.AutoRunDetail, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	detail, err := store.GetAutoRunDetail(ctx, strings.TrimSpace(runID))
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	out := in.Outcome
	if out.Status == "failed" && strings.TrimSpace(out.FailureCategory) == "" {
		out.FailureCategory = runner.ClassifyExecutionError(out.ErrorMsg, out.OutputMD)
	}
	for _, st := range out.Stages {
		st.RunID = detail.Run.ID
		_ = store.UpsertAutoRunStage(ctx, st)
	}
	// Server-side semantic fallback: if remote agent exited without [[NEED_DECISION]]
	// and without producing a commit, check whether AI actually paused asking for user confirmation.
	if out.Status == "succeeded" && out.PendingDecision == nil && out.CommitSHA == "" && strings.TrimSpace(out.OutputMD) != "" {
		if tail, maybe := runner.LooksLikePendingConfirmation(out.OutputMD); maybe {
			if dec, ok := s.detectPendingDecisionWithLLM(ctx, out.CurrentStage, tail); ok && dec != nil {
				dec.StageName = out.CurrentStage
				if dec.StageName == "" {
					dec.StageName = "远端执行确认"
				}
				dec.Transcript = truncateRunes(strings.TrimSpace(out.OutputMD), 4000)
				out.Status = "waiting_input"
				out.PendingDecision = dec
			}
		}
	}
	// Run server-side independent LLM review if not already performed by worker
	if out.Status == "succeeded" && out.ReviewMD == "" {
		tpl, _ := s.resolveRunTemplate(ctx, store, detail.Run)
		revOK, revMD := s.runIndependentReview(ctx, tpl.ReviewLLMProfileID, detail.Run.Contract, out.DiffSummary, out.DiffSummary, out.OutputMD)
		out.ReviewPassed = revOK
		out.ReviewMD = revMD
		if revMD != "" && !revOK {
			out.Status = "needs_review"
		}
	}
	return s.finalizeAutoRun(ctx, detail.Run.ID, out)
}

// finalizeAutoRun 统一收口本机与远端运行的终态或人工决策挂起态：
//   - waiting_input：保留 Worktree 并释放并发槽，根据 ask_window 立即推送决策卡片或静默留存至次日汇总；
//   - 终态（succeeded/needs_review/failed/canceled）：释放环境锁、更新下游依赖、回写任务进展与提交、归档产物并通知机器人。
func (s *Service) finalizeAutoRun(ctx context.Context, runID string, out runner.ExecuteOutcome) (domain.AutoRunDetail, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return domain.AutoRunDetail{}, err
	}

	// Human-in-the-loop pause: preserve worktree & release concurrency slot
	if out.Status == "waiting_input" && out.PendingDecision != nil {
		updated, err := store.UpdateAutoRun(ctx, runID, func(r *domain.AutoRun) error {
			r.Status = "waiting_input"
			r.CurrentStage = out.CurrentStage
			if out.WorkBranch != "" {
				r.WorkBranch = out.WorkBranch
			}
			if out.WorktreePath != "" {
				r.WorktreePath = out.WorktreePath
			}
			if len(out.RepoResults) > 0 {
				r.Contract.Repos = out.RepoResults
			}
			r.FixRoundsUsed = out.FixRoundsUsed
			r.OutputMD = out.OutputMD
			r.ErrorMsg = ""
			r.FinishedAt = nil
			return nil
		})
		if err != nil {
			return domain.AutoRunDetail{}, err
		}

		nowLocal := time.Now()
		askWindow := strings.TrimSpace(cfg.Components.Runner.AskWindow)
		allowAskNow := askWindow == "" || runner.IsWithinTimeWindow(askWindow, nowLocal)
		decStatus := "deferred"
		var notifiedAt *time.Time
		if allowAskNow {
			decStatus = "notified"
			utcNow := time.Now().UTC()
			notifiedAt = &utcNow
		}

		// 将底层执行器吐出的技术性提问精炼为通俗易懂的中文问题与短按钮选项（LLM 不可用时自动降级为确定性提取）。
		refinedView := s.refineDecisionPromptWithLLM(ctx, updated, out.PendingDecision)
		applyRefinedDecisionToPrompt(out.PendingDecision, refinedView)

		dec, derr := store.CreateAutoRunDecision(ctx, domain.AutoRunDecision{
			RunID:           updated.ID,
			TaskID:          updated.TaskID,
			StageSeq:        out.PendingDecision.StageSeq,
			StageName:       out.PendingDecision.StageName,
			Question:        out.PendingDecision.Question,
			Options:         out.PendingDecision.Options,
			ContextSnapshot: out.PendingDecision.Transcript,
			Status:          decStatus,
			NotifiedAt:      notifiedAt,
		})
		if derr != nil {
			return domain.AutoRunDetail{}, derr
		}

		if allowAskNow {
			s.notifySingleDecision(ctx, cfg, updated, dec)
		} else {
			digestTime := strings.TrimSpace(cfg.Components.Runner.AskDigestTime)
			if digestTime == "" {
				digestTime = "09:30"
			}
			_, _ = s.AddProgress(ctx, updated.TaskID, AddProgressInput{
				Title: fmt.Sprintf("工作流挂起待决策 [%s]（静默留存）", dec.ShortCode),
				Body: fmt.Sprintf("- 步骤：%s\n- 问题：%s\n- 当前处于静默时段，问题已留存，将于次日 `%s` 统一通过机器人发起提问；执行队列已释放继续处理后续计划。",
					dec.StageName, dec.Question, digestTime),
				Source: "auto_runner",
			})
		}
		return store.GetAutoRunDetail(ctx, updated.ID)
	}

	fin := time.Now().UTC()
	_ = s.ReleaseEnvLocksByRun(context.Background(), runID)

	// Fallback backfill: if the agent pushed commits/branches directly (e.g. outside pre-created worktrees)
	// and outcome.CommitSHA or outcome.WorkBranch is still empty, extract concrete commit/branch artifacts from OutputMD.
	var existingRunWorktree string
	if existingDetail, gerr := store.GetAutoRunDetail(ctx, runID); gerr == nil {
		existingRunWorktree = existingDetail.Run.WorktreePath
		if (out.Status == "succeeded" || out.Status == "needs_review") && (strings.TrimSpace(out.CommitSHA) == "" || strings.TrimSpace(out.WorkBranch) == "") {
			s.backfillOutcomeGitRefsFromOutput(ctx, store, existingDetail.Run, &out)
		}
	}

	// Deterministic L1 evidence authenticity guard: flag runs that generated local same-stem HTML/SVG alongside
	// screenshot images so synthetic self-drawn screenshots cannot silently pass as real UI verification.
	checkWorktree := strings.TrimSpace(out.WorktreePath)
	if checkWorktree == "" {
		checkWorktree = strings.TrimSpace(existingRunWorktree)
	}
	if (out.Status == "succeeded" || out.Status == "needs_review") && checkWorktree != "" {
		if suspects := detectSyntheticArtifactScreenshots(checkWorktree); len(suspects) > 0 {
			warn := fmt.Sprintf("NEEDS_REVIEW：检测到疑似以本地自绘页面渲染的伪造验收截图：%s。请核实验收截图是否真实截取自目标运行页面。", strings.Join(suspects, "、"))
			out.ReviewPassed = false
			if out.Status == "succeeded" {
				out.Status = "needs_review"
			}
			if strings.TrimSpace(out.ReviewMD) == "" {
				out.ReviewMD = warn
			} else if !strings.Contains(out.ReviewMD, "疑似以本地自绘页面渲染的伪造验收截图") {
				out.ReviewMD = warn + "\n\n" + out.ReviewMD
			}
		}
	}

	updated, err := store.UpdateAutoRun(ctx, runID, func(r *domain.AutoRun) error {
		r.Status = out.Status
		r.CurrentStage = out.CurrentStage
		if out.WorkBranch != "" {
			r.WorkBranch = out.WorkBranch
		}
		if out.WorktreePath != "" {
			r.WorktreePath = out.WorktreePath
		}
		if len(out.RepoResults) > 0 {
			r.Contract.Repos = out.RepoResults
		}
		r.FixRoundsUsed = out.FixRoundsUsed
		r.CommitSHA = out.CommitSHA
		r.DiffSummary = out.DiffSummary
		r.DiffFiles = out.DiffFiles
		r.DiffLines = out.DiffLines
		r.OutputMD = out.OutputMD
		r.ReviewMD = out.ReviewMD
		r.ReviewPassed = out.ReviewPassed
		r.ErrorMsg = out.ErrorMsg
		r.FailureCategory = strings.TrimSpace(out.FailureCategory)
		if r.Status == "failed" && r.FailureCategory == "" && (r.ErrorMsg != "" || r.OutputMD != "") {
			r.FailureCategory = runner.ClassifyExecutionError(r.ErrorMsg, r.OutputMD)
		}
		if out.CLISessionID != "" {
			r.CLISessionID = out.CLISessionID
		}
		r.FinishedAt = &fin
		return nil
	})
	if err != nil {
		return domain.AutoRunDetail{}, err
	}

	s.handleDependentRunsOnFinish(ctx, store, updated)

	// Write execution summary back to task progress ledger
	var progBody strings.Builder
	progBody.WriteString(fmt.Sprintf("- 执行记录：`%s`（模板：`%s` · 模式：`%s` · 状态：**%s**）\n",
		updated.ID, updated.TemplateID, updated.ExecutionMode, updated.Status))
	if updated.WorkBranch != "" {
		progBody.WriteString(fmt.Sprintf("- 隔离分支：`%s`（Worktree：`%s`）\n", updated.WorkBranch, updated.WorktreePath))
	}
	if len(updated.Contract.Repos) > 1 {
		progBody.WriteString(fmt.Sprintf("- 多仓改动汇总（%d 仓）：%s\n", len(updated.Contract.Repos), updated.DiffSummary))
		for _, rt := range updated.Contract.Repos {
			if len(rt.BranchResults) > 1 {
				for _, br := range rt.BranchResults {
					if br.CommitSHA != "" {
						progBody.WriteString(fmt.Sprintf("  - `%s` @ `%s`：`%s`（%s）\n", rt.RepoName, br.Branch, shortSHA(br.CommitSHA), br.DiffSummary))
					} else {
						progBody.WriteString(fmt.Sprintf("  - `%s` @ `%s`\n", rt.RepoName, br.Branch))
					}
				}
			} else if rt.CommitSHA != "" {
				progBody.WriteString(fmt.Sprintf("  - `%s` @ `%s`：`%s`（%s）\n", rt.RepoName, rt.WorkBranch, shortSHA(rt.CommitSHA), rt.DiffSummary))
			} else if rt.DiffSummary != "" {
				progBody.WriteString(fmt.Sprintf("  - `%s`：%s\n", rt.RepoName, rt.DiffSummary))
			}
		}
	} else if updated.CommitSHA != "" {
		progBody.WriteString(fmt.Sprintf("- 提交哈希：`%s`（%s）\n", shortSHA(updated.CommitSHA), updated.DiffSummary))
	}
	if updated.ErrorMsg != "" {
		progBody.WriteString("- 熔断原因：" + updated.ErrorMsg + "\n")
	}
	if updated.ReviewMD != "" {
		progBody.WriteString("\n**独立审校结论**\n" + truncateRunes(updated.ReviewMD, 600) + "\n")
	}
	if updated.OutputMD != "" && updated.Contract.WorkspaceMode == "readonly" {
		progBody.WriteString("\n**产出内容**\n" + truncateRunes(updated.OutputMD, 1200) + "\n")
	}
	_, _ = s.AddProgress(ctx, updated.TaskID, AddProgressInput{
		Title:  fmt.Sprintf("自主执行完成 [%s] (%s)", updated.TemplateID, updated.Status),
		Body:   strings.TrimSpace(progBody.String()),
		Source: "auto_runner",
	})

	// Link newly created commit(s) to task if present (including multi-branch results per repo)
	linkedAny := false
	seenCommitLink := map[string]bool{}
	addCommitLink := func(repoName, branch, sha string) {
		sha = strings.TrimSpace(sha)
		if sha == "" {
			return
		}
		rn := strings.TrimSpace(repoName)
		br := strings.TrimSpace(branch)
		key := strings.ToLower(rn) + "|" + strings.ToLower(sha)
		if seenCommitLink[key] {
			return
		}
		seenCommitLink[key] = true
		linkedAny = true
		_, _ = store.CreateCommitLink(ctx, domain.CommitLink{
			ID:          uuid.NewString(),
			TaskID:      updated.TaskID,
			RepoName:    rn,
			BranchName:  br,
			SHA:         sha,
			Title:       fmt.Sprintf("ai(%s): %s", updated.TemplateID, truncateRunes(updated.Contract.Goal, 72)),
			Author:      "lagrangian-runner",
			CommittedAt: fin.Format(time.RFC3339),
			Source:      "auto_runner",
			CreatedAt:   fin,
		})
	}
	for _, rt := range updated.Contract.Repos {
		repoName := strings.TrimSpace(rt.RepoName)
		if repoName == "" && rt.RepoPath != "" {
			repoName = filepath.Base(strings.TrimRight(rt.RepoPath, "/"))
		}
		if len(rt.BranchResults) > 0 {
			for _, br := range rt.BranchResults {
				if strings.TrimSpace(br.CommitSHA) != "" {
					addCommitLink(repoName, br.Branch, br.CommitSHA)
				}
			}
		}
		if strings.TrimSpace(rt.CommitSHA) != "" {
			branch := strings.TrimSpace(rt.WorkBranch)
			if branch == "" {
				branch = updated.WorkBranch
			}
			addCommitLink(repoName, branch, rt.CommitSHA)
		}
	}
	if !linkedAny && updated.CommitSHA != "" {
		repoName := ""
		if updated.RepoPath != "" {
			repoName = filepath.Base(strings.TrimRight(updated.RepoPath, "/"))
		}
		addCommitLink(repoName, updated.WorkBranch, updated.CommitSHA)
	}

	// Loop 1 + 5: Auto-backlink real issues & newly created branches onto parent task,
	// and asynchronously discover self-authored MRs & exclusive remote commits.
	if updated.Status != "canceled" {
		_, boundBranches := s.syncAutoRunBacklinksToTask(ctx, updated, true)
		if (boundBranches > 0 || updated.CommitSHA != "") && strings.TrimSpace(updated.TaskID) != "" {
			tid := updated.TaskID
			go func() {
				syncCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				_, _ = s.AutoLinkTask(syncCtx, tid)
			}()
		}
	}

	// Archive verification screenshots/artifacts immediately upon completion
	s.archiveRunArtifacts(cfg.Storage.DataDir, updated)

	// Notify matching bot immediately on run completion (never gated by ask_window)
	if updated.Status != "canceled" {
		notifyTitle, notifyMD := formatAutoRunNotificationMD(updated, fin)
		dedupeKey := fmt.Sprintf("autorun:%s:%s", updated.ID, fin.Format("20060102150405.000"))
		s.enqueueRunnerBotMessage(ctx, cfg, notifyTitle, notifyMD, dedupeKey)
	}

	if s.schedulerCtx != nil {
		go s.dispatchLocalAutoRuns(s.schedulerCtx, time.Now())
	}

	return store.GetAutoRunDetail(ctx, updated.ID)
}

var (
	reOutputCommitURL = regexp.MustCompile(`https?://[^\s\)\]` + "`" + `]+?/([^\s/]+/[^\s/]+?)/(?:-/)?commit/([0-9a-fA-F]{7,40})\b`)
	reOutputBranchRef = regexp.MustCompile("(?i)(?:分支|branch|pushed\\s+to|origin/|HEAD\\s*->\\s*)[:：\\s`'\"]*((?:fix|feat|feature|hotfix|bugfix|refactor|chore|perf|docs)/[A-Za-z0-9._/-]{3,120})")
	reOutputCommitSHA = regexp.MustCompile("(?i)(?:commit(?:\\s+sha|\\s+hash)?|提交(?:\\s*sha|\\s*哈希)?)[:：\\s`'\"]*([0-9a-f]{7,40})\\b")
)

// backfillOutcomeGitRefsFromOutput 在执行器未能通过预建 Worktree 采集到 WorkBranch/CommitSHA 时，
// 从执行终稿 OutputMD 中提取明确上报的远端提交链接、特性分支名与 Commit SHA，回填至 outcome 与 RepoResults，
// 保障运行详情展示、任务台账提交关联以及自动分支绑定链路不断裂。
func (s *Service) backfillOutcomeGitRefsFromOutput(
	ctx context.Context,
	store *storage.Store,
	run domain.AutoRun,
	out *runner.ExecuteOutcome,
) {
	if out == nil || strings.TrimSpace(out.OutputMD) == "" {
		return
	}
	text := out.OutputMD
	basePatterns := s.Config().Git.BaseBranchPatterns

	// 1. Extract explicit feature branch candidates
	var detectedBranch string
	for _, m := range reOutputBranchRef.FindAllStringSubmatch(text, -1) {
		if len(m) < 2 {
			continue
		}
		cand := strings.TrimRight(strings.TrimSpace(m[1]), ".,;:)`'\"。，；：")
		if cand == "" || isPublicOrBaseBranch(cand, "", basePatterns...) {
			continue
		}
		detectedBranch = cand
		break
	}

	// 2. Extract explicit commit URL (gives both repo slug and SHA) or labeled commit SHA
	var detectedRepoSlug string
	var detectedSHA string
	if m := reOutputCommitURL.FindStringSubmatch(text); len(m) >= 3 {
		detectedRepoSlug = strings.TrimSpace(m[1])
		detectedSHA = strings.ToLower(strings.TrimSpace(m[2]))
	}
	if detectedSHA == "" {
		if m := reOutputCommitSHA.FindStringSubmatch(text); len(m) >= 2 {
			detectedSHA = strings.ToLower(strings.TrimSpace(m[1]))
		}
	}
	if detectedBranch == "" && detectedSHA == "" {
		return
	}
	if strings.TrimSpace(out.WorkBranch) == "" && detectedBranch != "" {
		out.WorkBranch = detectedBranch
	}
	if strings.TrimSpace(out.CommitSHA) == "" && detectedSHA != "" {
		out.CommitSHA = detectedSHA
	}

	// 3. Ensure RepoResults carries the repo + branch + commit so finalizeAutoRun & syncAutoRunBacklinksToTask bind them accurately.
	repos := out.RepoResults
	if len(repos) == 0 && len(run.Contract.Repos) > 0 {
		repos = append([]domain.RunRepoTarget(nil), run.Contract.Repos...)
	}
	matchedIdx := -1
	if detectedRepoSlug != "" {
		slugLow := strings.ToLower(detectedRepoSlug)
		baseLow := strings.ToLower(filepath.Base(detectedRepoSlug))
		for i, rt := range repos {
			if strings.EqualFold(rt.RepoName, baseLow) || strings.HasSuffix(strings.ToLower(rt.RepoPath), "/"+baseLow) || strings.EqualFold(rt.RepoPath, slugLow) {
				matchedIdx = i
				break
			}
		}
		if matchedIdx < 0 {
			repoName := filepath.Base(detectedRepoSlug)
			repoPath := detectedRepoSlug
			if store != nil {
				if wrs, err := store.ListWorkspaceRepos(ctx, storage.WorkspaceRepoFilter{}); err == nil {
					for _, w := range wrs {
						if strings.EqualFold(remoteRepoProjectSlug(w), detectedRepoSlug) || strings.EqualFold(w.Name, repoName) {
							if strings.TrimSpace(w.Name) != "" {
								repoName = w.Name
							}
							if slug := strings.TrimSpace(remoteRepoProjectSlug(w)); slug != "" {
								repoPath = slug
							}
							break
						}
					}
				}
			}
			repos = append(repos, domain.RunRepoTarget{
				RepoName: repoName,
				RepoPath: repoPath,
			})
			matchedIdx = len(repos) - 1
		}
	} else if len(repos) == 1 {
		matchedIdx = 0
	}
	if matchedIdx >= 0 {
		if strings.TrimSpace(repos[matchedIdx].WorkBranch) == "" && detectedBranch != "" {
			repos[matchedIdx].WorkBranch = detectedBranch
		}
		if strings.TrimSpace(repos[matchedIdx].CommitSHA) == "" && detectedSHA != "" {
			repos[matchedIdx].CommitSHA = detectedSHA
		}
		if detectedBranch != "" {
			hasBranch := false
			for _, b := range repos[matchedIdx].WorkBranches {
				if b == detectedBranch {
					hasBranch = true
					break
				}
			}
			if !hasBranch {
				repos[matchedIdx].WorkBranches = append(repos[matchedIdx].WorkBranches, detectedBranch)
			}
		}
		out.RepoResults = repos
	}
}

func (s *Service) detectPendingDecisionWithLLM(ctx context.Context, stageName, tail string) (*domain.PendingDecisionPrompt, bool) {
	trimmedTail := strings.TrimSpace(tail)
	if trimmedTail == "" {
		return nil, false
	}
	prompt := fmt.Sprintf(
		"你是自动执行工作流的意图分类器。请判断下方 AI 执行输出末尾，是否因为「缺少信息、需要用户确认、审批或方案选择」而暂停了任务并等待人工回复。\n"+
			"判断标准：\n"+
			"1. 如果任务已实质完成，末尾只是礼貌性收尾（如“如有需要请告诉我”）或给出可选后续建议，必须只输出：`COMPLETED`\n"+
			"2. 如果 AI 确实停下来等待用户确认/决定/提供信息后才能继续，请严格输出以下结构：\n"+
			"[[NEED_DECISION]]\n问题：<用一句清晰中文概括需要用户确认的具体问题>\n选项：\n- <可选方案1（若原文有候选选项）>\n[[/NEED_DECISION]]\n\n"+
			"--- 步骤：%s ---\n%s",
		stageName, truncateRunes(trimmedTail, 1200))

	out, _, err := s.GenerateWithLLM(ctx, "bot", "", prompt, components.GenerateOptions{
		System:      "你是严谨的二分类器，严禁把已完成的礼貌收尾误判为 NEED_DECISION。",
		Temperature: 0,
		MaxTokens:   512,
	})
	if err == nil && strings.TrimSpace(out) != "" {
		if dec, ok := runner.ParseDecisionRequest(out); ok {
			return dec, true
		}
		if strings.Contains(strings.ToUpper(out), "COMPLETED") {
			return nil, false
		}
	}

	// Deterministic fallback when no LLM is configured
	lowerTail := strings.ToLower(trimmedTail)
	strongCues := []string{
		"需要人工确认", "需要人工决策", "等待你的确认", "等待确认",
		"确认后再继续", "答复后再继续", "是否继续？", "是否继续?",
		"please confirm before", "waiting for your confirmation", "should i proceed",
	}
	for _, cue := range strongCues {
		if strings.Contains(lowerTail, cue) {
			return &domain.PendingDecisionPrompt{
				Question: runner.ExtractFallbackQuestion(trimmedTail),
			}, true
		}
	}
	return nil, false
}

func (s *Service) runIndependentReview(ctx context.Context, explicitProfileID string, c domain.RunContract, diffSummary, diffBody, outputMD string) (bool, string) {
	material := diffBody
	if c.WorkspaceMode == "readonly" {
		material = outputMD
	}
	prompt := fmt.Sprintf(
		"你是独立的工程代码/方案审校专家。请严格对照原始任务契约检查实际产出，重点核查以下维度：\n"+
			"1. 是否存在目标偏离、遗漏验收项或越界修改无关模块；\n"+
			"2. 是否遵循最小改动原则：排查是否存在偏离仓库既有风格的过度抽象/自造协议、为单一小问题非必要新建独立文件，或单测体量明显超出业务改动复杂度；\n"+
			"3. 核查验收证据真实性：若契约要求真实页面/白屏验收截图，但产出说明使用自绘 HTML/SVG/文本拼图冒充真实页面截图，必须判为不通过；\n"+
			"若存在上述显著问题，第一行必须以 `NEEDS_REVIEW` 开头并逐条给出具体精简或修正建议；否则以 `PASS` 开头并给出简洁中文核验结论。\n\n"+
			"--- 原始任务契约 ---\n目标：%s\n验收标准：%s\n\n--- 实际产出摘要 ---\n%s\n\n--- 详细内容 ---\n%s",
		c.Goal, c.AcceptanceCriteria, diffSummary, truncateRunes(material, 5000))
	out, _, err := s.GenerateWithLLM(ctx, "bot", explicitProfileID, prompt, components.GenerateOptions{
		System:      "你是客观严谨的独立审校员，只基于提供的契约与改动事实评判。",
		Temperature: 0.1,
		MaxTokens:   1024,
	})
	if err != nil || strings.TrimSpace(out) == "" {
		return true, "未配置独立审校模型，已通过确定性范围守卫与命令门禁。"
	}
	trimmed := strings.TrimSpace(out)
	firstLine := strings.ToUpper(strings.Split(trimmed, "\n")[0])
	if strings.Contains(firstLine, "NEEDS_REVIEW") || strings.Contains(firstLine, "FAIL") || strings.Contains(firstLine, "REJECT") {
		return false, trimmed
	}
	return true, trimmed
}

func (s *Service) buildRunContextAndFiles(ctx context.Context, run domain.AutoRun, includeB64ForRemote bool) (string, []domain.RunStagedFile) {
	store, _, err := s.requireStore()
	if err != nil {
		return "", nil
	}
	var b strings.Builder
	var files []domain.RunStagedFile
	const maxStagedFiles = 12
	const maxFileBytes = 10 << 20

	// 0. Strict single-issue scope guard when this run is split from a multi-issue batch
	if strings.TrimSpace(run.Contract.BatchID) != "" && len(run.Contract.IssueRefs) == 1 {
		onlyKey := strings.TrimSpace(run.Contract.IssueRefs[0].Key)
		if onlyKey != "" {
			b.WriteString("## 单工单执行范围边界（强制约束）\n")
			b.WriteString(fmt.Sprintf("- 本次运行属于批量任务 `%s` 的独立子任务（RunID: `%s`），**仅负责处理单个工单 `%s`**。\n",
				strings.TrimSpace(run.Contract.BatchID), run.ID, onlyKey))
			b.WriteString("- 下方「详细需求与背景说明」或「验收标准」为整批共享文本；若其中提及了其他工单号或链接，**必须严格忽略，严禁顺带修复、修改或为其他工单创建分支**。\n")
			b.WriteString("- **严禁查看、修改、接管或终止本机其他 `run-*` 工作区目录及兄弟执行进程（禁止执行 `kill` / `pkill` 等干预其他任务的操作）**。\n\n")
		}
	}

	// 1. Explicit requirement details written on this run
	if desc := strings.TrimSpace(run.Contract.Description); desc != "" {
		b.WriteString("## 详细需求与背景说明\n")
		b.WriteString(desc + "\n\n")
	}

	// 2. Mounted external issues (generic IssueTracker contract: title, description, comments, attachments)
	if len(run.Contract.IssueRefs) > 0 {
		b.WriteString("## 挂载的外部工单详情\n")
		for _, ref := range run.Contract.IssueRefs {
			key := strings.TrimSpace(ref.Key)
			if key == "" {
				continue
			}
			fetchCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			det, derr := s.GetIssueDetail(fetchCtx, ref.ConnectionID, key)
			cancel()
			if derr != nil {
				b.WriteString(fmt.Sprintf("### %s（拉取详情失败：%v）\n\n", key, derr))
				continue
			}
			b.WriteString(fmt.Sprintf("### [%s] %s\n", det.Key, det.Title))
			b.WriteString(fmt.Sprintf("- 状态: %s | 优先级: %s | 指派人: %s | 报告人: %s\n",
				det.Status, det.Priority, det.Assignee, det.Reporter))
			if det.WebURL != "" {
				b.WriteString("- 链接: " + det.WebURL + "\n")
			}
			if det.Description != "" {
				b.WriteString("\n**工单正文描述**：\n" + truncateRunes(det.Description, 6000) + "\n")
			}
			if len(det.Comments) > 0 {
				b.WriteString("\n**工单评论记录**：\n")
				for _, cm := range det.Comments {
					b.WriteString(fmt.Sprintf("- [%s] %s: %s\n", cm.CreatedAt, cm.Author, truncateRunes(cm.Body, 800)))
				}
			}
			if len(det.Attachments) > 0 {
				b.WriteString("\n**工单附件**：\n")
				for _, att := range det.Attachments {
					b.WriteString(fmt.Sprintf("- %s (%s, %d bytes)\n", att.Filename, att.MimeType, att.SizeBytes))
					if len(files) >= maxStagedFiles || att.ContentURL == "" || att.SizeBytes > maxFileBytes {
						continue
					}
					dlCtx, dlCancel := context.WithTimeout(ctx, 20*time.Second)
					raw, mime, dlErr := s.DownloadIssueAttachment(dlCtx, det.ConnectionID, att.ContentURL, maxFileBytes)
					dlCancel()
					if dlErr != nil || len(raw) == 0 {
						continue
					}
					if mime == "" {
						mime = att.MimeType
					}
					files = append(files, domain.RunStagedFile{
						Filename: att.Filename,
						MimeType: mime,
						Source:   "issue:" + det.Key,
						DataB64:  base64.StdEncoding.EncodeToString(raw),
					})
				}
			}
			b.WriteString("\n")
		}
	}

	// 3. Mounted knowledge base documents
	if len(run.Contract.KnowledgeRefs) > 0 {
		b.WriteString("## 挂载的知识库参考文档\n")
		for _, kr := range run.Contract.KnowledgeRefs {
			if strings.TrimSpace(kr.KBID) == "" || strings.TrimSpace(kr.RelPath) == "" {
				continue
			}
			doc, kerr := s.ReadKnowledgeDoc(ctx, kr.KBID, kr.RelPath)
			if kerr != nil {
				continue
			}
			title := strings.TrimSpace(kr.Title)
			if title == "" {
				title = kr.RelPath
			}
			b.WriteString(fmt.Sprintf("### %s (`%s`)\n%s\n\n", title, kr.RelPath, truncateRunes(doc.Content, 6000)))
		}
	}

	// 4. Mounted uploaded attachments (screenshots / logs)
	for _, attID := range run.Contract.AttachmentIDs {
		if len(files) >= maxStagedFiles || strings.TrimSpace(attID) == "" {
			continue
		}
		att, absPath, aerr := store.GetAttachment(ctx, strings.TrimSpace(attID))
		if aerr != nil {
			continue
		}
		sf := domain.RunStagedFile{
			Filename:  att.Filename,
			MimeType:  att.MimeType,
			Source:    "upload",
			LocalPath: absPath,
		}
		if includeB64ForRemote {
			if raw, rerr := os.ReadFile(absPath); rerr == nil && int64(len(raw)) <= maxFileBytes {
				sf.DataB64 = base64.StdEncoding.EncodeToString(raw)
				sf.LocalPath = ""
			}
		}
		files = append(files, sf)
	}

	// 5. Associated task ledger background (including linked Wiki requirement docs)
	if detail, err := s.GetTaskDetail(ctx, run.TaskID); err == nil {
		b.WriteString("## 关联任务背景\n")
		b.WriteString(fmt.Sprintf("- 标题: %s\n- 状态: %s | 优先级: %s\n", detail.Task.Title, detail.Task.Status, detail.Task.Priority))
		if detail.Task.Description != "" {
			b.WriteString("- 描述: " + detail.Task.Description + "\n")
		}
		var wikiLinks []domain.RemoteLink
		for _, rl := range detail.RemoteLinks {
			if rl.RemoteKind == "wiki_page" {
				wikiLinks = append(wikiLinks, rl)
			}
		}
		if len(wikiLinks) > 0 {
			b.WriteString("\n## 任务关联 Wiki 需求文档（自动注入最新正文）\n")
			for _, wl := range wikiLinks {
				wCtx, wCancel := context.WithTimeout(ctx, 15*time.Second)
				page, perr := s.GetWikiPage(wCtx, wl.ConnectionID, extractWikiPageRef(wl.RemoteKey, wl.WebURL))
				wCancel()
				if perr != nil {
					b.WriteString(fmt.Sprintf("### [%s] %s（读取失败：%v）\n", wl.RemoteKey, wl.Title, perr))
					if wl.WebURL != "" {
						b.WriteString("- 链接: " + wl.WebURL + "\n")
					}
					b.WriteString("\n")
					continue
				}
				b.WriteString(fmt.Sprintf("### [%s] %s（v%d）\n", wl.RemoteKey, page.Title, page.Version))
				if page.WebURL != "" {
					b.WriteString("- 链接: " + page.WebURL + "\n")
				}
				if page.UpdatedAt != "" {
					b.WriteString("- 最近更新: " + page.UpdatedAt + "\n")
				}
				if strings.TrimSpace(page.Markdown) != "" {
					b.WriteString("\n" + truncateRunes(strings.TrimSpace(page.Markdown), 12000) + "\n\n")
				}
			}
		}
		if len(detail.Progress) > 0 {
			isBatchRun := strings.TrimSpace(run.Contract.BatchID) != ""
			onlyIssueKey := ""
			if len(run.Contract.IssueRefs) == 1 {
				onlyIssueKey = strings.ToUpper(strings.TrimSpace(run.Contract.IssueRefs[0].Key))
			}
			var progressLines []string
			for _, p := range detail.Progress {
				if isBatchRun && p.Source == "auto_runner" {
					// Avoid cross-contaminating sibling runs' decisions/results in the same batch
					combinedText := strings.ToUpper(p.Title + " " + p.Body)
					if !strings.Contains(p.Body, run.ID) && (onlyIssueKey == "" || !strings.Contains(combinedText, onlyIssueKey)) {
						continue
					}
				}
				progressLines = append(progressLines, fmt.Sprintf("  - [%s] %s: %s\n", p.OccurredOn, p.Title, truncateRunes(p.Body, 240)))
				if len(progressLines) >= 5 {
					break
				}
			}
			if len(progressLines) > 0 {
				b.WriteString("- 最近进展:\n")
				for _, pl := range progressLines {
					b.WriteString(pl)
				}
			}
		}
		if len(detail.AgentThreads) > 0 {
			b.WriteString("- 关联历史 Agent 对话:\n")
			for i, th := range detail.AgentThreads {
				if i >= 3 {
					break
				}
				b.WriteString(fmt.Sprintf("  - [%s] %s: %s\n", th.Source, th.Title, truncateRunes(th.Summary, 240)))
			}
		}
	}
	return b.String(), files
}

// --- Background Local Runner Poller & Hidden Auto-Pickup Evaluator ---

func (s *Service) runAutoRunnerTick(ctx context.Context, now time.Time) {
	_, cfg, err := s.requireStore()
	if err != nil || !cfg.Components.Runner.Enabled {
		return
	}
	// Flush quiet-hours deferred decisions once the daily digest time arrives
	_, _ = s.FlushDeferredDecisions(ctx, now, false)

	// Hidden internal auto-pickup (strictly off unless enable_auto_pickup=true)
	if cfg.Components.Runner.EnableAutoPickup {
		_, _ = s.EvaluateAutoPickupRules(ctx, now)
	}
	s.dispatchLocalAutoRuns(ctx, now)
}

// prioritizeLockHoldingQueuedRuns 按“持锁排队任务优先 + 其余任务 FIFO”重排候选列表，
// 并补齐不在最新分页窗口内的持锁 queued 任务，确保已持有环境锁的恢复任务永不因队列长度或并发槽满而死锁。
func prioritizeLockHoldingQueuedRuns(
	ctx context.Context,
	store *storage.Store,
	queuedDesc []domain.AutoRun,
	heldLocks map[string]bool,
	execMode string,
) []domain.AutoRun {
	seen := make(map[string]bool, len(queuedDesc)+len(heldLocks))
	lockHolders := make([]domain.AutoRun, 0, len(heldLocks))
	normal := make([]domain.AutoRun, 0, len(queuedDesc))

	// ListAutoRuns returns DESC; scan from tail to preserve FIFO order.
	for i := len(queuedDesc) - 1; i >= 0; i-- {
		r := queuedDesc[i]
		if r.ExecutionMode != execMode {
			continue
		}
		seen[r.ID] = true
		if heldLocks[r.ID] {
			lockHolders = append(lockHolders, r)
		} else {
			normal = append(normal, r)
		}
	}
	for runID := range heldLocks {
		if seen[runID] {
			continue
		}
		detail, err := store.GetAutoRunDetail(ctx, runID)
		if err != nil || detail.Run.Status != "queued" || detail.Run.ExecutionMode != execMode {
			continue
		}
		lockHolders = append(lockHolders, detail.Run)
	}
	return append(lockHolders, normal...)
}

// dispatchLocalAutoRuns 在 runnerDispatchMu 互斥锁下按 FIFO 扫描并拉起满足条件的 local_runner 排队任务，
// 严格执行全局 max_concurrent、单 Runner max_concurrent、前置依赖以及串行批次内单活约束；
// 对已持有环境锁的恢复任务开放破死锁恢复配额，避免“持锁者等并发槽、占槽者等环境锁”循环卡死。
func (s *Service) dispatchLocalAutoRuns(ctx context.Context, now time.Time) {
	store, cfg, err := s.requireStore()
	if err != nil || !cfg.Components.Runner.Enabled {
		return
	}
	s.runnerDispatchMu.Lock()
	defer s.runnerDispatchMu.Unlock()

	maxConc := cfg.Components.Runner.MaxConcurrent
	if maxConc <= 0 {
		maxConc = 1
	}
	heldLocks := heldEnvLockRunIDs(ctx, store)
	active, err := store.CountActiveAutoRuns(ctx, "local_runner", "")
	if err != nil || (active >= maxConc && len(heldLocks) == 0) {
		return
	}
	queued, err := store.ListAutoRuns(ctx, "", "queued", 30)
	if err != nil {
		return
	}
	candidates := prioritizeLockHoldingQueuedRuns(ctx, store, queued, heldLocks, "local_runner")
	runnerLimitCache := map[string]int{}
	runnerActiveCache := map[string]int{}
	claimedSerialBatches := map[string]bool{}

	for _, r := range candidates {
		holdsLock := heldLocks[r.ID]
		if !holdsLock && active >= maxConc {
			break
		}
		if !isRunEligibleForExecution(ctx, store, r, now) {
			continue
		}
		if isSerialBatchRun(r) && claimedSerialBatches[strings.TrimSpace(r.Contract.BatchID)] {
			continue
		}
		if r.RunnerID != "" {
			rLimit, ok := runnerLimitCache[r.RunnerID]
			if !ok {
				rLimit = maxConc
				if agRunner, rerr := store.GetAgentRunner(ctx, r.RunnerID); rerr == nil {
					if !agRunner.Enabled {
						rLimit = 0
					} else {
						rLimit = effectiveRunnerMaxConcurrent(agRunner.MaxConcurrent, maxConc)
					}
				}
				runnerLimitCache[r.RunnerID] = rLimit
			}
			if rLimit <= 0 {
				continue
			}
			rActive, ok := runnerActiveCache[r.RunnerID]
			if !ok {
				rActive, _ = store.CountActiveAutoRunsByRunner(ctx, r.RunnerID)
				runnerActiveCache[r.RunnerID] = rActive
			}
			if !holdsLock && rActive >= rLimit {
				continue
			}
		}
		started := time.Now().UTC()
		_, claimErr := store.UpdateAutoRun(ctx, r.ID, func(cur *domain.AutoRun) error {
			if cur.Status != "queued" {
				return ErrValidation
			}
			cur.Status = "claimed"
			cur.ClaimedBy = "local_runner"
			cur.StartedAt = &started
			return nil
		})
		if claimErr != nil {
			continue
		}
		if holdsLock && active >= maxConc {
			log.Printf("[auto_runner] deadlock-break: dispatching lock-holding queued run %s (active=%d, max=%d)", r.ID, active, maxConc)
		}
		active++
		if r.RunnerID != "" {
			runnerActiveCache[r.RunnerID]++
		}
		if isSerialBatchRun(r) {
			claimedSerialBatches[strings.TrimSpace(r.Contract.BatchID)] = true
		}
		runID := r.ID
		go func() {
			if _, err := s.ExecuteAutoRunNow(context.Background(), runID); err != nil {
				log.Printf("[auto_runner] local run %s error: %v", runID, err)
			}
		}()
	}
}

// tryDispatchResumedLocalRun 尝试立即拉起单条刚恢复的本机运行（如人工决策答复或断点续跑），
// 常规任务受全局/Runner 并发约束；若该任务当前持有持久化环境锁，则允许临时突破并发上限优先恢复以破除锁死锁。
func (s *Service) tryDispatchResumedLocalRun(ctx context.Context, now time.Time, runID string) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return
	}
	s.runnerDispatchMu.Lock()
	defer s.runnerDispatchMu.Unlock()

	detail, err := store.GetAutoRunDetail(ctx, runID)
	if err != nil || detail.Run.Status != "queued" || detail.Run.ExecutionMode != "local_runner" {
		return
	}
	r := detail.Run
	maxConc := cfg.Components.Runner.MaxConcurrent
	if maxConc <= 0 {
		maxConc = 1
	}
	holdsLock := runHoldsEnvLock(ctx, store, r.ID)
	active, err := store.CountActiveAutoRuns(ctx, "local_runner", "")
	if err != nil || (!holdsLock && active >= maxConc) {
		return
	}
	if r.RunnerID != "" {
		rLimit := maxConc
		if agRunner, rerr := store.GetAgentRunner(ctx, r.RunnerID); rerr == nil {
			if !agRunner.Enabled {
				return
			}
			rLimit = effectiveRunnerMaxConcurrent(agRunner.MaxConcurrent, maxConc)
		}
		if !holdsLock {
			if rActive, err := store.CountActiveAutoRunsByRunner(ctx, r.RunnerID); err != nil || rActive >= rLimit {
				return
			}
		}
	}
	if !isRunEligibleForExecution(ctx, store, r, now) {
		return
	}
	started := time.Now().UTC()
	if _, claimErr := store.UpdateAutoRun(ctx, r.ID, func(cur *domain.AutoRun) error {
		if cur.Status != "queued" {
			return ErrValidation
		}
		cur.Status = "claimed"
		cur.ClaimedBy = "local_runner"
		cur.StartedAt = &started
		return nil
	}); claimErr != nil {
		return
	}
	if holdsLock && active >= maxConc {
		log.Printf("[auto_runner] deadlock-break: resuming lock-holding run %s immediately (active=%d, max=%d)", r.ID, active, maxConc)
	}
	go func() {
		if _, runErr := s.ExecuteAutoRunNow(context.Background(), r.ID); runErr != nil {
			log.Printf("[auto_runner] resume run %s error: %v", r.ID, runErr)
		}
	}()
}

// --- 隐藏内部自动接单规则（受 enable_auto_pickup 开关严格门控，默认关闭且不在前端暴露） ---

// AutoPickupRuleInput 表示创建基于任务状态与标签自动入队规则的入参载荷。
type AutoPickupRuleInput struct {
	Name           string   `json:"name"`
	TaskStatus     string   `json:"task_status"`
	RequiredTags   []string `json:"required_tags"`
	TemplateID     string   `json:"template_id"`
	RunnerID       string   `json:"runner_id"`
	ScheduleMode   string   `json:"schedule_mode"`
	ScheduleWindow string   `json:"schedule_window"`
	DeliveryPolicy string   `json:"delivery_policy"`
	Enabled        *bool    `json:"enabled"`
}

// requireAutoPickupEnabled 强制门控隐藏能力：未在配置显式开启 components.runner.enable_auto_pickup 时返回 ErrFeatureDisabled。
func (s *Service) requireAutoPickupEnabled() error {
	if !s.Config().Components.Runner.EnableAutoPickup {
		return fmt.Errorf("%w: 标签规则自动拾取功能当前处于隐藏关闭状态（需启用 components.runner.enable_auto_pickup）", ErrFeatureDisabled)
	}
	return nil
}

// ListAutoPickupRules 返回全部自动接单规则（受 enable_auto_pickup 隐藏开关保护）。
func (s *Service) ListAutoPickupRules(ctx context.Context) ([]domain.AutoPickupRule, error) {
	if err := s.requireAutoPickupEnabled(); err != nil {
		return nil, err
	}
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListAutoPickupRules(ctx)
}

// CreateAutoPickupRule 创建自动接单规则（受 enable_auto_pickup 隐藏开关保护）。
func (s *Service) CreateAutoPickupRule(ctx context.Context, in AutoPickupRuleInput) (domain.AutoPickupRule, error) {
	if err := s.requireAutoPickupEnabled(); err != nil {
		return domain.AutoPickupRule{}, err
	}
	store, _, err := s.requireStore()
	if err != nil {
		return domain.AutoPickupRule{}, err
	}
	if strings.TrimSpace(in.Name) == "" || strings.TrimSpace(in.TemplateID) == "" {
		return domain.AutoPickupRule{}, fmt.Errorf("%w: 规则名称与模板 ID 不能为空", ErrValidation)
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	status := strings.TrimSpace(in.TaskStatus)
	if status == "" {
		status = "ready"
	}
	return store.CreateAutoPickupRule(ctx, domain.AutoPickupRule{
		Name:           strings.TrimSpace(in.Name),
		TaskStatus:     status,
		RequiredTags:   cleanStrings(in.RequiredTags),
		TemplateID:     strings.TrimSpace(in.TemplateID),
		RunnerID:       strings.TrimSpace(in.RunnerID),
		ScheduleMode:   normalizeScheduleMode(in.ScheduleMode),
		ScheduleWindow: strings.TrimSpace(in.ScheduleWindow),
		DeliveryPolicy: normalizeDeliveryPolicy(in.DeliveryPolicy),
		Enabled:        enabled,
	})
}

// DeleteAutoPickupRule 删除指定自动接单规则（受 enable_auto_pickup 隐藏开关保护）。
func (s *Service) DeleteAutoPickupRule(ctx context.Context, id string) error {
	if err := s.requireAutoPickupEnabled(); err != nil {
		return err
	}
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteAutoPickupRule(ctx, strings.TrimSpace(id))
}

// EvaluateAutoPickupRules 扫描匹配任务状态与全部必需标签的未归档任务并自动入队（同一任务已有活跃运行时跳过防重）。
func (s *Service) EvaluateAutoPickupRules(ctx context.Context, now time.Time) (int, error) {
	if err := s.requireAutoPickupEnabled(); err != nil {
		return 0, err
	}
	store, _, err := s.requireStore()
	if err != nil {
		return 0, err
	}
	rules, err := store.ListAutoPickupRules(ctx)
	if err != nil || len(rules) == 0 {
		return 0, err
	}
	tasks, err := store.ListTasks(ctx, storage.TaskFilter{IncludeArchived: false})
	if err != nil {
		return 0, err
	}
	enqueued := 0
	for _, rule := range rules {
		if !rule.Enabled {
			continue
		}
		if rule.ScheduleMode == "window" && !runner.IsWithinTimeWindow(rule.ScheduleWindow, now) {
			continue
		}
		for _, t := range tasks {
			if rule.TaskStatus != "" && t.Status != rule.TaskStatus {
				continue
			}
			if !hasAllTags(t.Tags, rule.RequiredTags) {
				continue
			}
			if busy, _ := store.HasActiveRunForTask(ctx, t.ID); busy {
				continue
			}
			if _, err := s.EnqueueAutoRun(ctx, EnqueueAutoRunInput{
				TaskID:         t.ID,
				TemplateID:     rule.TemplateID,
				RunnerID:       rule.RunnerID,
				ScheduleMode:   rule.ScheduleMode,
				ScheduleWindow: rule.ScheduleWindow,
				DeliveryPolicy: rule.DeliveryPolicy,
			}); err == nil {
				enqueued++
			}
		}
	}
	return enqueued, nil
}

// --- Helpers ---

// isRunEligibleForExecution 综合校验排队任务当前是否满足启动条件：
// 1) 父运行依赖已满足；2) 串行批次中无正在活跃或挂起等待决策的兄弟任务；
// 3) 若该运行刚收到人工决策答复，允许跳过定时窗口直接续跑，否则需满足 schedule_window / scheduled_at。
func isRunEligibleForExecution(ctx context.Context, store *storage.Store, r domain.AutoRun, now time.Time) bool {
	if !isParentDependencySatisfied(ctx, store, r) {
		return false
	}
	if store != nil && isSerialBatchRun(r) {
		if blocked, err := store.HasBlockingBatchSibling(ctx, r.Contract.BatchID, r.ID); err == nil && blocked {
			return false
		}
	}
	if store != nil {
		if answered, err := store.ListAutoRunDecisions(ctx, "answered", r.ID, 1); err == nil && len(answered) > 0 {
			return true
		}
	}
	return isRunEligibleNow(r, now)
}

func isSerialBatchRun(r domain.AutoRun) bool {
	if strings.TrimSpace(r.Contract.BatchID) == "" {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(r.Contract.BatchMode), "parallel")
}

// effectiveRunnerMaxConcurrent returns a runner's effective concurrency cap.
// runnerMax <= 0 inherits globalMax (at least 1).
func effectiveRunnerMaxConcurrent(runnerMax, globalMax int) int {
	if globalMax <= 0 {
		globalMax = 1
	}
	if runnerMax > 0 {
		return runnerMax
	}
	return globalMax
}

func normalizeBatchMode(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), "parallel") {
		return "parallel"
	}
	return "serial"
}

func isRunEligibleNow(r domain.AutoRun, now time.Time) bool {
	switch r.ScheduleMode {
	case "window":
		return runner.IsWithinTimeWindow(r.ScheduleWindow, now)
	case "scheduled":
		if r.ScheduledAt == nil || r.ScheduledAt.IsZero() {
			return true
		}
		return !now.Before(*r.ScheduledAt)
	default: // "immediate"
		return true
	}
}

func hasAllTags(have, required []string) bool {
	if len(required) == 0 {
		return true
	}
	set := map[string]bool{}
	for _, h := range have {
		set[strings.ToLower(strings.TrimSpace(h))] = true
	}
	for _, req := range required {
		if !set[strings.ToLower(strings.TrimSpace(req))] {
			return false
		}
	}
	return true
}

func normalizeWorkspaceMode(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), "readonly") {
		return "readonly"
	}
	return "worktree"
}

func normalizeDeliveryPolicy(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "auto_push_branch", "auto_create_draft_mr":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "local_branch_only"
	}
}

func normalizeScheduleMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "window", "scheduled":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "immediate"
	}
}

func normalizeRunnerDriver(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "codex_cli", "claude_code":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "generic_cli"
	}
}

func normalizeExecutionMode(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), "remote_worker") {
		return "remote_worker"
	}
	return "local_runner"
}

func normalizeStages(in []string) []string {
	valid := map[string]bool{
		"context_gather": true, "plan_contract": true, "reproduce": true, "execute": true,
		"scope_guard": true, "verify_gate": true, "independent_review": true, "deliver": true,
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		clean := strings.ToLower(strings.TrimSpace(s))
		if valid[clean] && !seen[clean] {
			seen[clean] = true
			out = append(out, clean)
		}
	}
	return out
}

func normalizeStepExecutionMode(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), "single_session") {
		return "single_session"
	}
	return "per_step"
}

func normalizeWorkflowSteps(in []domain.WorkflowStep) ([]domain.WorkflowStep, error) {
	if len(in) == 0 {
		return nil, nil
	}
	validKinds := map[string]string{
		"agent_prompt": "AI 执行",
		"shell_cmd":    "Shell 命令",
		"llm_review":   "大模型审校",
		"scope_guard":  "范围守卫",
		"deliver":      "安全交付",
	}
	out := make([]domain.WorkflowStep, 0, len(in))
	for i, st := range in {
		kind := strings.ToLower(strings.TrimSpace(st.Kind))
		defLabel, ok := validKinds[kind]
		if !ok {
			return nil, fmt.Errorf("%w: 不支持的自定义步骤类型 %q", ErrValidation, st.Kind)
		}
		id := strings.TrimSpace(st.ID)
		if id == "" {
			id = fmt.Sprintf("step-%d", i+1)
		}
		name := strings.TrimSpace(st.Name)
		if name == "" {
			name = fmt.Sprintf("%s %d", defLabel, i+1)
		}
		onFail := strings.ToLower(strings.TrimSpace(st.OnFailure))
		switch onFail {
		case "continue", "retry_with_agent":
		default:
			onFail = "abort"
		}
		retries := st.MaxRetries
		if onFail == "retry_with_agent" {
			if retries <= 0 {
				retries = 1
			}
			if retries > 5 {
				retries = 5
			}
		} else {
			retries = 0
		}
		timeout := st.TimeoutSec
		if timeout < 0 {
			timeout = 0
		}
		policy := ""
		if strings.TrimSpace(st.DeliveryPolicy) != "" {
			policy = normalizeDeliveryPolicy(st.DeliveryPolicy)
		}
		envLockMode := ""
		if st.RequireEnvLock {
			envLockMode = storage.NormalizeEnvLockMode(st.EnvLockMode)
		}
		out = append(out, domain.WorkflowStep{
			ID:             id,
			Name:           name,
			Kind:           kind,
			Prompt:         strings.TrimSpace(st.Prompt),
			Commands:       cleanStrings(st.Commands),
			OnFailure:      onFail,
			MaxRetries:     retries,
			TimeoutSec:     timeout,
			DeliveryPolicy: policy,
			RequireEnvLock: st.RequireEnvLock,
			EnvLockKey:     strings.TrimSpace(st.EnvLockKey),
			EnvLockMode:    envLockMode,
			Enabled:        st.Enabled,
		})
	}
	return out, nil
}

func normalizeWorkflowEdges(steps []domain.WorkflowStep, in []domain.WorkflowEdge) []domain.WorkflowEdge {
	if len(steps) == 0 || len(in) == 0 {
		return nil
	}
	stepIdx := make(map[string]int, len(steps))
	for i, st := range steps {
		if st.ID != "" {
			stepIdx[st.ID] = i
		}
	}
	seen := map[string]bool{}
	out := make([]domain.WorkflowEdge, 0, len(in))
	for i, e := range in {
		from := strings.TrimSpace(e.From)
		to := strings.TrimSpace(e.To)
		fromIdx, okFrom := stepIdx[from]
		isEndTarget := to == domain.WorkflowEndNodeID
		toIdx, okTo := stepIdx[to]
		if !okFrom || (!okTo && !isEndTarget) {
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(e.Kind))
		switch kind {
		case "on_success", "on_failure", "condition":
		default:
			kind = "always"
		}
		cond := strings.TrimSpace(e.Condition)
		label := strings.TrimSpace(e.Label)
		dedupKey := from + "|" + to + "|" + kind + "|" + cond
		if seen[dedupKey] {
			continue
		}
		seen[dedupKey] = true
		id := strings.TrimSpace(e.ID)
		if id == "" {
			id = fmt.Sprintf("edge-%d", i+1)
		}
		isLoop := !isEndTarget && (e.IsLoop || toIdx <= fromIdx)
		maxIter := e.MaxIterations
		onLimit := strings.ToLower(strings.TrimSpace(e.OnLimit))
		if isLoop {
			if maxIter <= 0 {
				maxIter = 3
			}
			if maxIter > 50 {
				maxIter = 50
			}
			if onLimit != "fail" {
				onLimit = "ask_human"
			}
		} else {
			maxIter = 0
			onLimit = ""
		}
		out = append(out, domain.WorkflowEdge{
			ID:            id,
			From:          from,
			To:            to,
			Kind:          kind,
			Label:         label,
			Condition:     cond,
			IsLoop:        isLoop,
			MaxIterations: maxIter,
			OnLimit:       onLimit,
		})
	}
	return out
}

// --- Human-in-the-Loop Decision Management, Quiet-Window Digest & Resume ---

func (s *Service) loadRunResumeState(ctx context.Context, runID string) (int, string, []domain.AutoRunDecision) {
	store, _, err := s.requireStore()
	if err != nil {
		return 0, "", nil
	}
	answered, err := store.ListAutoRunDecisions(ctx, "answered", runID, 50)
	if err != nil || len(answered) == 0 {
		return 0, "", nil
	}
	last := answered[len(answered)-1]
	return last.StageSeq, last.ContextSnapshot, answered
}

// ListAutoRunDecisions 按状态（open/deferred/notified/answered 等）与 runID 查询工作流人工决策记录。
func (s *Service) ListAutoRunDecisions(ctx context.Context, statusFilter, runID string, limit int) ([]domain.AutoRunDecision, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListAutoRunDecisions(ctx, statusFilter, runID, limit)
}

// AnswerAutoRunDecision 提交用户对挂起工作流决策的答复或取消指令：
// 拒绝重复提交已处理的决策；确认答复后将挂起的 AutoRun 重新入队并在本机模式下尝试按并发门控立即断点续跑，
// 取消时直接终止运行并释放可能持有的环境锁。
func (s *Service) AnswerAutoRunDecision(ctx context.Context, codeOrID, answer, answeredBy string, cancelRun bool) (domain.AutoRunDecision, domain.AutoRunDetail, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return domain.AutoRunDecision{}, domain.AutoRunDetail{}, err
	}
	dec, err := store.GetAutoRunDecision(ctx, codeOrID)
	if err != nil {
		return domain.AutoRunDecision{}, domain.AutoRunDetail{}, err
	}
	wasNotified := dec.Status == "notified" || dec.NotifiedAt != nil
	if dec.Status != "deferred" && dec.Status != "notified" {
		return domain.AutoRunDecision{}, domain.AutoRunDetail{}, fmt.Errorf("%w: 决策 %s 当前状态为 %s，无法重复提交", ErrValidation, dec.ShortCode, dec.Status)
	}
	if !cancelRun && strings.TrimSpace(answer) == "" {
		return domain.AutoRunDecision{}, domain.AutoRunDetail{}, fmt.Errorf("%w: 决策答复内容不能为空", ErrValidation)
	}
	if strings.TrimSpace(answeredBy) == "" {
		answeredBy = "web"
	}

	now := time.Now().UTC()
	updatedDec, err := store.UpdateAutoRunDecision(ctx, dec.ID, func(d *domain.AutoRunDecision) error {
		if cancelRun {
			d.Status = "canceled"
			d.Answer = strings.TrimSpace(answer)
		} else {
			d.Status = "answered"
			d.Answer = strings.TrimSpace(answer)
		}
		d.AnsweredBy = answeredBy
		d.AnsweredAt = &now
		return nil
	})
	if err != nil {
		return domain.AutoRunDecision{}, domain.AutoRunDetail{}, err
	}

	if cancelRun {
		fin := time.Now().UTC()
		_, _ = store.UpdateAutoRun(ctx, dec.RunID, func(r *domain.AutoRun) error {
			r.Status = "canceled"
			r.ErrorMsg = "用户取消了待决策任务（" + dec.ShortCode + "）"
			r.FinishedAt = &fin
			return nil
		})
		_ = s.ReleaseEnvLocksByRun(context.Background(), dec.RunID)
		detail, _ := store.GetAutoRunDetail(ctx, dec.RunID)
		if wasNotified && !strings.HasPrefix(strings.ToLower(strings.TrimSpace(answeredBy)), "bot:") {
			s.notifyExternalDecisionReceipt(ctx, cfg, detail.Run, updatedDec, true)
		}
		return updatedDec, detail, nil
	}

	// Re-queue the paused AutoRun so it resumes from the checkpoint step
	resumedRun, err := store.UpdateAutoRun(ctx, dec.RunID, func(r *domain.AutoRun) error {
		r.Status = "queued"
		r.ErrorMsg = ""
		r.FinishedAt = nil
		return nil
	})
	if err != nil {
		return updatedDec, domain.AutoRunDetail{}, err
	}

	_, _ = s.AddProgress(ctx, dec.TaskID, AddProgressInput{
		Title:  fmt.Sprintf("已确认决策 [%s] 并恢复执行", dec.ShortCode),
		Body:   fmt.Sprintf("- 问题：%s\n- 决策：%s\n- 来源：%s", dec.Question, updatedDec.Answer, answeredBy),
		Source: "auto_runner",
	})

	// Trigger concurrency-checked local resume when execution_mode is local_runner
	if resumedRun.ExecutionMode == "local_runner" {
		s.tryDispatchResumedLocalRun(context.Background(), time.Now(), resumedRun.ID)
	}

	detail, _ := store.GetAutoRunDetail(ctx, dec.RunID)
	if wasNotified && !strings.HasPrefix(strings.ToLower(strings.TrimSpace(answeredBy)), "bot:") {
		s.notifyExternalDecisionReceipt(ctx, cfg, detail.Run, updatedDec, false)
	}
	return updatedDec, detail, nil
}

// notifyExternalDecisionReceipt 当已推送至机器人的待决策项在 Web 端完成处理时，向机器人补发简短回执，
// 弥补部分聊天渠道（如企微长连接）不支持非回调场景下主动修改历史卡片的协议限制。
func (s *Service) notifyExternalDecisionReceipt(ctx context.Context, cfg config.Config, run domain.AutoRun, dec domain.AutoRunDecision, canceled bool) {
	runTitle := runDisplayTitle(run)
	if runTitle == "" {
		runTitle = dec.TaskTitle
	}
	var title, body string
	if canceled {
		title = fmt.Sprintf("已取消决策 · %s", dec.ShortCode)
		body = fmt.Sprintf("决策 **`%s`**（%s）已在 Web 端取消，原卡片无需再点击。", dec.ShortCode, runTitle)
	} else {
		ans := truncateRunes(strings.TrimSpace(dec.Answer), 80)
		title = fmt.Sprintf("已处理决策 · %s", dec.ShortCode)
		body = fmt.Sprintf("决策 **`%s`**（%s）已在 Web 端完成处理（%s），工作流已续跑，原卡片无需再点击。", dec.ShortCode, runTitle, ans)
	}
	s.enqueueRunnerBotMessage(ctx, cfg, title, body, "decision-receipt:"+dec.ID)
}

// FlushDeferredDecisions 在退出静默时段且到达每日汇总时刻（ask_digest_time）后，
// 将夜间留存的全部 deferred 决策合并为一条汇总卡片推送给机器人并流转为 notified 态（force=true 可手动强制推送）。
func (s *Service) FlushDeferredDecisions(ctx context.Context, now time.Time, force bool) (int, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return 0, err
	}
	deferred, err := store.ListAutoRunDecisions(ctx, "deferred", "", 100)
	if err != nil || len(deferred) == 0 {
		return 0, err
	}

	if !force {
		askWindow := strings.TrimSpace(cfg.Components.Runner.AskWindow)
		if askWindow != "" && !runner.IsWithinTimeWindow(askWindow, now) {
			return 0, nil
		}
		digestTime := strings.TrimSpace(cfg.Components.Runner.AskDigestTime)
		if digestTime == "" {
			digestTime = "09:30"
		}
		if !isPastDailyClock(now, digestTime) {
			return 0, nil
		}
	}

	digestTitle, digestMD := formatDeferredDecisionDigestMD(deferred)
	s.enqueueRunnerBotMessage(ctx, cfg, digestTitle, digestMD, "decision-digest:"+now.Format("2006-01-02T15:04"))

	utcNow := time.Now().UTC()
	for _, d := range deferred {
		_, _ = store.UpdateAutoRunDecision(ctx, d.ID, func(cur *domain.AutoRunDecision) error {
			cur.Status = "notified"
			cur.NotifiedAt = &utcNow
			return nil
		})
	}
	return len(deferred), nil
}

func runDisplayTitle(run domain.AutoRun) string {
	if g := strings.TrimSpace(run.Contract.Goal); g != "" {
		return g
	}
	if t := strings.TrimSpace(run.TaskTitle); t != "" {
		return t
	}
	return run.ID
}

func (s *Service) notifySingleDecision(ctx context.Context, cfg config.Config, run domain.AutoRun, dec domain.AutoRunDecision) {
	notifyTitle, notifyMD := formatSingleDecisionMD(run, dec)
	card := buildDecisionInteractiveCard(run, dec)
	s.enqueueRunnerBotCardMessage(ctx, cfg, notifyTitle, notifyMD, &card, "decision:"+dec.ID)
}

func (s *Service) enqueueRunnerBotMessage(ctx context.Context, cfg config.Config, title, body, dedupeKey string) {
	s.enqueueRunnerBotCardMessage(ctx, cfg, title, body, nil, dedupeKey)
}

func (s *Service) enqueueRunnerBotCardMessage(ctx context.Context, cfg config.Config, title, body string, card *domain.BotInteractiveCard, dedupeKey string) {
	notifyRole := strings.TrimSpace(cfg.Components.Runner.NotifyBotRole)
	if notifyRole == "" {
		notifyRole = "report"
	}
	msgs, err := s.EnqueueOutboxCardByRole(ctx, notifyRole, "", title, body, card, dedupeKey)
	enqueued := err == nil && len(msgs) > 0
	if !enqueued {
		// Fallback to any enabled bot if no bot matches notifyRole
		store, _, serr := s.requireStore()
		if serr == nil {
			if bots, berr := store.ListBotInstances(ctx); berr == nil {
				for _, b := range bots {
					if !b.Enabled {
						continue
					}
					dk := ""
					if dedupeKey != "" {
						dk = dedupeKey + ":" + b.ID
					}
					if _, ferr := s.EnqueueOutboxCardForBot(ctx, b.ID, notifyRole, "", title, body, card, dk); ferr == nil {
						enqueued = true
					}
				}
			}
		}
	}
	if enqueued {
		// Trigger immediate outbox delivery without waiting for the 10s background ticker
		go func() {
			_, _ = s.FlushOutbox(context.Background())
		}()
	}
}

func isPastDailyClock(now time.Time, hhmm string) bool {
	parts := strings.Split(strings.TrimSpace(hhmm), ":")
	if len(parts) != 2 {
		return true
	}
	var h, m int
	if _, err := fmt.Sscanf(parts[0], "%d", &h); err != nil {
		return true
	}
	if _, err := fmt.Sscanf(parts[1], "%d", &m); err != nil {
		return true
	}
	if h < 0 || h > 23 || m < 0 || m > 59 {
		return true
	}
	return now.Hour()*60+now.Minute() >= h*60+m
}
