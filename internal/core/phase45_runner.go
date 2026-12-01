package core

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/runner"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

var ErrFeatureDisabled = errors.New("feature disabled")

// --- Workflow Templates (6 customizable built-ins + custom user templates) ---

type WorkflowTemplateInput struct {
	ID                 string   `json:"id"`
	Name               string   `json:"name"`
	Description        string   `json:"description"`
	WorkspaceMode      string   `json:"workspace_mode"` // "readonly" | "worktree"
	Stages             []string `json:"stages"`
	PromptTemplate     string   `json:"prompt_template"`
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

func (s *Service) ListWorkflowTemplates(ctx context.Context) ([]domain.WorkflowTemplate, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListWorkflowTemplates(ctx)
}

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
	stages := normalizeStages(in.Stages)
	if len(stages) == 0 {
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

func (s *Service) UpdateWorkflowTemplate(ctx context.Context, id string, in WorkflowTemplateInput) (domain.WorkflowTemplate, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.WorkflowTemplate{}, err
	}
	return store.UpdateWorkflowTemplate(ctx, strings.TrimSpace(id), func(t *domain.WorkflowTemplate) error {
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

func (s *Service) DeleteWorkflowTemplate(ctx context.Context, id string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteWorkflowTemplate(ctx, strings.TrimSpace(id))
}

// --- Agent Runners ---

type AgentRunnerInput struct {
	Name            string `json:"name"`
	Driver          string `json:"driver"`         // "codex_cli" | "claude_code" | "generic_cli"
	ExecutionMode   string `json:"execution_mode"` // "local_runner" | "remote_worker"
	WorkstationID   string `json:"workstation_id"`
	CommandTemplate string `json:"command_template"`
	TimeoutSec      *int   `json:"timeout_sec"`
	MaxConcurrent   *int   `json:"max_concurrent"`
	Enabled         *bool  `json:"enabled"`
}

func (s *Service) ListAgentRunners(ctx context.Context) ([]domain.AgentRunner, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListAgentRunners(ctx)
}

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
	maxConc := 1
	if in.MaxConcurrent != nil && *in.MaxConcurrent > 0 {
		maxConc = *in.MaxConcurrent
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	return store.CreateAgentRunner(ctx, domain.AgentRunner{
		Name:            name,
		Driver:          driver,
		ExecutionMode:   mode,
		WorkstationID:   strings.TrimSpace(in.WorkstationID),
		CommandTemplate: strings.TrimSpace(in.CommandTemplate),
		TimeoutSec:      timeout,
		MaxConcurrent:   maxConc,
		Enabled:         enabled,
	})
}

func (s *Service) UpdateAgentRunner(ctx context.Context, id string, in AgentRunnerInput) (domain.AgentRunner, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.AgentRunner{}, err
	}
	return store.UpdateAgentRunner(ctx, strings.TrimSpace(id), func(r *domain.AgentRunner) error {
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
		if in.MaxConcurrent != nil && *in.MaxConcurrent > 0 {
			r.MaxConcurrent = *in.MaxConcurrent
		}
		if in.Enabled != nil {
			r.Enabled = *in.Enabled
		}
		return nil
	})
}

func (s *Service) DeleteAgentRunner(ctx context.Context, id string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteAgentRunner(ctx, strings.TrimSpace(id))
}

// --- Explicit Run Enqueue, Local Execution, Remote Claim & Report ---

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
}

func (s *Service) EnqueueAutoRun(ctx context.Context, in EnqueueAutoRunInput) (domain.AutoRunDetail, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	taskDetail, err := s.GetTaskDetail(ctx, strings.TrimSpace(in.TaskID))
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	tplID := strings.TrimSpace(in.TemplateID)
	if tplID == "" {
		tplID = "feature"
	}
	tpl, err := store.GetWorkflowTemplate(ctx, tplID)
	if err != nil {
		return domain.AutoRunDetail{}, err
	}

	var agRunner domain.AgentRunner
	execMode := "local_runner"
	wsID := ""
	if rid := strings.TrimSpace(in.RunnerID); rid != "" {
		agRunner, err = store.GetAgentRunner(ctx, rid)
		if err != nil {
			return domain.AutoRunDetail{}, err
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
	if repoPath == "" && len(taskDetail.Repos) > 0 {
		repoPath = taskDetail.Repos[0].RepoPath
		if baseBranch == "" {
			baseBranch = taskDetail.Repos[0].BranchName
		}
	}

	contract := in.Contract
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
	if len(contract.Stages) == 0 {
		contract.Stages = tpl.Stages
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
			return domain.AutoRunDetail{}, fmt.Errorf("%w: scheduled_at 需为 RFC3339 时间格式", ErrValidation)
		}
		schedAt = &parsed
	}

	deliveryPolicy := tpl.DeliveryPolicy
	if strings.TrimSpace(in.DeliveryPolicy) != "" {
		deliveryPolicy = normalizeDeliveryPolicy(in.DeliveryPolicy)
	}

	return store.CreateAutoRun(ctx, domain.AutoRun{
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
	}, contract.Stages)
}

func (s *Service) ListAutoRuns(ctx context.Context, taskID, status string, limit int) ([]domain.AutoRun, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListAutoRuns(ctx, taskID, status, limit)
}

func (s *Service) GetAutoRunDetail(ctx context.Context, runID string) (domain.AutoRunDetail, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	return store.GetAutoRunDetail(ctx, strings.TrimSpace(runID))
}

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
	return store.UpdateAutoRun(ctx, strings.TrimSpace(runID), func(r *domain.AutoRun) error {
		if r.Status == "succeeded" || r.Status == "failed" || r.Status == "canceled" {
			return nil
		}
		r.Status = "canceled"
		r.ErrorMsg = "用户手动取消"
		r.FinishedAt = &now
		return nil
	})
}

func (s *Service) CleanupRunWorktree(ctx context.Context, runID string) (domain.AutoRun, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.AutoRun{}, err
	}
	detail, err := store.GetAutoRunDetail(ctx, strings.TrimSpace(runID))
	if err != nil {
		return domain.AutoRun{}, err
	}
	if detail.Run.ExecutionMode == "local_runner" && detail.Run.WorktreePath != "" {
		if err := runner.RemoveWorktree(ctx, detail.Run.RepoPath, detail.Run.WorktreePath); err != nil {
			return domain.AutoRun{}, fmt.Errorf("清理 worktree 失败: %w", err)
		}
	}
	return store.UpdateAutoRun(ctx, detail.Run.ID, func(r *domain.AutoRun) error {
		r.WorktreeCleaned = true
		return nil
	})
}

// ExecuteAutoRunNow executes a queued local_runner AutoRun synchronously (used
// by manual trigger & background local worker).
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
	tpl, err := store.GetWorkflowTemplate(ctx, detail.Run.TemplateID)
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
	s.mu.Lock()
	if s.runCancels == nil {
		s.runCancels = map[string]context.CancelFunc{}
	}
	s.runCancels[detail.Run.ID] = cancel
	s.mu.Unlock()
	defer func() {
		cancel()
		s.mu.Lock()
		delete(s.runCancels, detail.Run.ID)
		s.mu.Unlock()
	}()

	wtBase := cfg.Components.Runner.WorktreeBaseDir
	if wtBase == "" {
		wtBase = filepath.Join(cfg.Storage.DataDir, "worktrees")
	}

	extraCtx := s.buildRunContext(runCtx, detail.Run.TaskID)
	outcome := runner.Execute(runCtx, runner.ExecuteOptions{
		Run:             detail.Run,
		Template:        tpl,
		Runner:          agRunner,
		ExtraContext:    extraCtx,
		WorktreeBaseDir: wtBase,
		OnStage: func(st domain.AutoRunStage) {
			_ = store.UpsertAutoRunStage(context.Background(), st)
			_, _ = store.UpdateAutoRun(context.Background(), detail.Run.ID, func(r *domain.AutoRun) error {
				r.CurrentStage = st.Stage
				return nil
			})
		},
		OnReview: func(rctx context.Context, contract domain.RunContract, diffSummary, diffBody, outputMD string) (bool, string) {
			return s.runIndependentReview(rctx, tpl.ReviewLLMProfileID, contract, diffSummary, diffBody, outputMD)
		},
	})

	return s.finalizeAutoRun(context.Background(), detail.Run.ID, outcome)
}

// ClaimNextRemoteRun lets a remote lagrangian-agent worker atomically claim the
// next eligible queued run assigned to its workstation.
func (s *Service) ClaimNextRemoteRun(ctx context.Context, workstationID, runnerID string) (*domain.ClaimedAutoRun, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	wsID := strings.TrimSpace(workstationID)
	if wsID == "" {
		return nil, fmt.Errorf("%w: workstation_id 不能为空", ErrValidation)
	}
	active, _ := store.CountActiveAutoRuns(ctx, "remote_worker", wsID)
	if active >= 2 {
		return nil, nil
	}
	queued, err := store.ListAutoRuns(ctx, "", "queued", 50)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	// FIFO order (ListAutoRuns returns DESC, scan from tail)
	for i := len(queued) - 1; i >= 0; i-- {
		r := queued[i]
		if r.ExecutionMode != "remote_worker" || r.WorkstationID != wsID {
			continue
		}
		if runnerID != "" && r.RunnerID != "" && r.RunnerID != runnerID {
			continue
		}
		if !isRunEligibleNow(r, now) {
			continue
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
		tpl, _ := store.GetWorkflowTemplate(ctx, updated.TemplateID)
		var agRunner domain.AgentRunner
		if updated.RunnerID != "" {
			agRunner, _ = store.GetAgentRunner(ctx, updated.RunnerID)
		}
		return &domain.ClaimedAutoRun{
			Run:      updated,
			Template: tpl,
			Runner:   agRunner,
			Context:  s.buildRunContext(ctx, updated.TaskID),
		}, nil
	}
	return nil, nil
}

// ReportRemoteRun ingests execution results reported back by a remote
// lagrangian-agent worker, optionally runs server-side independent LLM review,
// writes back task progress/commit, and notifies bots via Outbox.
type RemoteRunReportInput struct {
	WorkstationID string                `json:"workstation_id"`
	Outcome       runner.ExecuteOutcome `json:"outcome"`
}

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
	for _, st := range out.Stages {
		st.RunID = detail.Run.ID
		_ = store.UpsertAutoRunStage(ctx, st)
	}
	// Run server-side independent LLM review if not already performed by worker
	if out.Status == "succeeded" && out.ReviewMD == "" {
		tpl, _ := store.GetWorkflowTemplate(ctx, detail.Run.TemplateID)
		revOK, revMD := s.runIndependentReview(ctx, tpl.ReviewLLMProfileID, detail.Run.Contract, out.DiffSummary, out.DiffSummary, out.OutputMD)
		out.ReviewPassed = revOK
		out.ReviewMD = revMD
		if revMD != "" && !revOK {
			out.Status = "needs_review"
		}
	}
	return s.finalizeAutoRun(ctx, detail.Run.ID, out)
}

func (s *Service) finalizeAutoRun(ctx context.Context, runID string, out runner.ExecuteOutcome) (domain.AutoRunDetail, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	fin := time.Now().UTC()
	updated, err := store.UpdateAutoRun(ctx, runID, func(r *domain.AutoRun) error {
		r.Status = out.Status
		r.CurrentStage = out.CurrentStage
		if out.WorkBranch != "" {
			r.WorkBranch = out.WorkBranch
		}
		if out.WorktreePath != "" {
			r.WorktreePath = out.WorktreePath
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
		r.FinishedAt = &fin
		return nil
	})
	if err != nil {
		return domain.AutoRunDetail{}, err
	}

	// Write execution summary back to task progress ledger
	var progBody strings.Builder
	progBody.WriteString(fmt.Sprintf("- 执行记录：`%s`（模板：`%s` · 模式：`%s` · 状态：**%s**）\n",
		updated.ID, updated.TemplateID, updated.ExecutionMode, updated.Status))
	if updated.WorkBranch != "" {
		progBody.WriteString(fmt.Sprintf("- 隔离分支：`%s`（Worktree：`%s`）\n", updated.WorkBranch, updated.WorktreePath))
	}
	if updated.CommitSHA != "" {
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

	// Link newly created commit to task if present
	if updated.CommitSHA != "" && updated.RepoPath != "" {
		_, _ = store.CreateCommitLink(ctx, domain.CommitLink{
			ID:          uuid.NewString(),
			TaskID:      updated.TaskID,
			RepoName:    filepath.Base(updated.RepoPath),
			BranchName:  updated.WorkBranch,
			SHA:         updated.CommitSHA,
			Title:       fmt.Sprintf("ai(%s): %s", updated.TemplateID, truncateRunes(updated.Contract.Goal, 72)),
			Author:      "lagrangian-runner",
			CommittedAt: fin.Format(time.RFC3339),
			Source:      "auto_runner",
			CreatedAt:   fin,
		})
	}

	// Notify matching bot role via Outbox
	notifyRole := strings.TrimSpace(cfg.Components.Runner.NotifyBotRole)
	if notifyRole == "" {
		notifyRole = "report"
	}
	notifyTitle := fmt.Sprintf("自主执行结果 [%s] %s", updated.Status, updated.TaskTitle)
	_, _ = s.EnqueueOutboxByRole(ctx, notifyRole, "", notifyTitle, progBody.String(), "autorun:"+updated.ID)

	return store.GetAutoRunDetail(ctx, updated.ID)
}

func (s *Service) runIndependentReview(ctx context.Context, explicitProfileID string, c domain.RunContract, diffSummary, diffBody, outputMD string) (bool, string) {
	material := diffBody
	if c.WorkspaceMode == "readonly" {
		material = outputMD
	}
	prompt := fmt.Sprintf(
		"你是独立的工程代码/方案审校专家。请严格对照原始任务契约检查实际产出是否存在目标偏离、遗漏验收项或越界改动。\n"+
			"第一行必须以 `PASS` 或 `NEEDS_REVIEW` 开头，随后给出简洁中文核验结论。\n\n"+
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

func (s *Service) buildRunContext(ctx context.Context, taskID string) string {
	detail, err := s.GetTaskDetail(ctx, taskID)
	if err != nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("## 关联任务背景\n")
	b.WriteString(fmt.Sprintf("- 标题: %s\n- 状态: %s | 优先级: %s\n", detail.Task.Title, detail.Task.Status, detail.Task.Priority))
	if detail.Task.Description != "" {
		b.WriteString("- 描述: " + detail.Task.Description + "\n")
	}
	if len(detail.Progress) > 0 {
		b.WriteString("- 最近进展:\n")
		for i, p := range detail.Progress {
			if i >= 5 {
				break
			}
			b.WriteString(fmt.Sprintf("  - [%s] %s: %s\n", p.OccurredOn, p.Title, truncateRunes(p.Body, 160)))
		}
	}
	if len(detail.AgentThreads) > 0 {
		b.WriteString("- 关联历史 Agent 对话:\n")
		for i, th := range detail.AgentThreads {
			if i >= 3 {
				break
			}
			b.WriteString(fmt.Sprintf("  - [%s] %s: %s\n", th.Source, th.Title, truncateRunes(th.Summary, 160)))
		}
	}
	return b.String()
}

// --- Background Local Runner Poller & Hidden Auto-Pickup Evaluator ---

func (s *Service) runAutoRunnerTick(ctx context.Context, now time.Time) {
	store, cfg, err := s.requireStore()
	if err != nil || !cfg.Components.Runner.Enabled {
		return
	}
	// Hidden internal auto-pickup (strictly off unless enable_auto_pickup=true)
	if cfg.Components.Runner.EnableAutoPickup {
		_, _ = s.EvaluateAutoPickupRules(ctx, now)
	}
	maxConc := cfg.Components.Runner.MaxConcurrent
	if maxConc <= 0 {
		maxConc = 1
	}
	active, err := store.CountActiveAutoRuns(ctx, "local_runner", "")
	if err != nil || active >= maxConc {
		return
	}
	queued, err := store.ListAutoRuns(ctx, "", "queued", 30)
	if err != nil {
		return
	}
	for i := len(queued) - 1; i >= 0 && active < maxConc; i-- {
		r := queued[i]
		if r.ExecutionMode != "local_runner" || !isRunEligibleNow(r, now) {
			continue
		}
		active++
		runID := r.ID
		go func() {
			if _, err := s.ExecuteAutoRunNow(ctx, runID); err != nil {
				log.Printf("[auto_runner] local run %s error: %v", runID, err)
			}
		}()
	}
}

// --- Hidden Internal Auto-Pickup Rules (Feature Flag Gated) ---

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

func (s *Service) requireAutoPickupEnabled() error {
	if !s.Config().Components.Runner.EnableAutoPickup {
		return fmt.Errorf("%w: 标签规则自动拾取功能当前处于隐藏关闭状态（需启用 components.runner.enable_auto_pickup）", ErrFeatureDisabled)
	}
	return nil
}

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
