package core

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

type OrchestratorConnectionTargets struct {
	ConnectionID   string                                    `json:"connection_id"`
	ConnectionName string                                    `json:"connection_name"`
	Driver         string                                    `json:"driver"`
	Workspaces     []components.OrchestratorWorkspaceTargets `json:"workspaces"`
	Error          string                                    `json:"error,omitempty"`
}

type DispatchOrchestratorTaskRequest struct {
	TemplateID    string           `json:"template_id"`
	Inputs        map[string]any   `json:"inputs"`
	BatchItems    []map[string]any `json:"batch_items,omitempty"` // optional per-item overrides merged onto Inputs
	TitleOverride string           `json:"title_override,omitempty"`
	ConnectionID  string           `json:"connection_id,omitempty"`
	Workspace     string           `json:"workspace,omitempty"`
	AssigneeAgent string           `json:"assignee_agent,omitempty"`
	ParentIssue   string           `json:"parent_issue,omitempty"`
	Project       string           `json:"project,omitempty"`
	Priority      string           `json:"priority,omitempty"`
	Status        string           `json:"status,omitempty"`
	TaskID        string           `json:"task_id,omitempty"` // optional Lagrangian task to link immediately
}

type DispatchOrchestratorTaskResult struct {
	Rendered   domain.RenderedWorkflowSpec           `json:"rendered"`
	Dispatched components.OrchestratorDispatchResult `json:"dispatched"`
	ExternalID string                                `json:"external_run_id,omitempty"`
	TaskID     string                                `json:"task_id,omitempty"`
	BatchCount int                                   `json:"batch_count,omitempty"`
	Items      []DispatchOrchestratorTaskResult      `json:"items,omitempty"`
}

type CreateAutoRunFromTemplateRequest struct {
	TemplateID    string           `json:"template_id"`
	Inputs        map[string]any   `json:"inputs"`
	BatchItems    []map[string]any `json:"batch_items,omitempty"` // optional per-item overrides merged onto Inputs
	BatchMode     string           `json:"batch_mode,omitempty"`  // "parallel" (default for batch: parallel coding + env-lock serialization) | "serial"
	TitleOverride string           `json:"title_override,omitempty"`
	TaskID        string           `json:"task_id,omitempty"`
	RunnerID      string           `json:"runner_id,omitempty"`
	WorkstationID string           `json:"workstation_id,omitempty"`
	RepoPath       string           `json:"repo_path,omitempty"`
	BaseBranch     string           `json:"base_branch,omitempty"`
	ScheduleMode   string           `json:"schedule_mode,omitempty"`   // "immediate" | "window" | "scheduled" | "cron"
	ScheduleWindow string           `json:"schedule_window,omitempty"` // e.g. "23:00-07:00"
	ScheduledAt    string           `json:"scheduled_at,omitempty"`    // RFC3339
	CronExpr       string           `json:"cron_expr,omitempty"`       // 5-field Cron when schedule_mode == "cron"
	ScheduleName   string           `json:"schedule_name,omitempty"`   // optional override for recurring schedule name
	OverlapPolicy  string           `json:"overlap_policy,omitempty"`  // "skip_if_running" | "allow"
}

type CreateAutoRunFromTemplateItem struct {
	Index    int                         `json:"index"`
	Rendered domain.RenderedWorkflowSpec `json:"rendered"`
	Run      domain.AutoRunDetail        `json:"run"`
}

type CreateAutoRunFromTemplateResult struct {
	Rendered   domain.RenderedWorkflowSpec     `json:"rendered"`
	Run        domain.AutoRunDetail            `json:"run"`
	Schedule   *domain.AutoRunSchedule         `json:"schedule,omitempty"`
	Schedules  []domain.AutoRunSchedule        `json:"schedules,omitempty"`
	BatchID    string                          `json:"batch_id,omitempty"`
	BatchMode  string                          `json:"batch_mode,omitempty"`
	BatchCount int                             `json:"batch_count,omitempty"`
	Items      []CreateAutoRunFromTemplateItem `json:"items,omitempty"`
}

// ListOrchestratorDispatchTargets discovers dispatchable workspaces/agents/projects
// across enabled agent_orchestrator connections.
func (s *Service) ListOrchestratorDispatchTargets(ctx context.Context, connectionID string) ([]OrchestratorConnectionTargets, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	conns, err := store.ListConnections(ctx, "agent_orchestrator")
	if err != nil {
		return nil, err
	}
	filterID := strings.TrimSpace(connectionID)
	out := make([]OrchestratorConnectionTargets, 0)
	for _, conn := range conns {
		if !conn.Enabled {
			continue
		}
		if filterID != "" && conn.ID != filterID {
			continue
		}
		item := OrchestratorConnectionTargets{
			ConnectionID:   conn.ID,
			ConnectionName: conn.Name,
			Driver:         conn.Driver,
		}
		orch, berr := s.buildOrchestrator(conn)
		if berr != nil {
			item.Error = berr.Error()
			out = append(out, item)
			continue
		}
		disp, ok := orch.(components.OrchestratorDispatcher)
		if !ok {
			item.Error = fmt.Sprintf("驱动 %s 暂不支持直接建单", conn.Driver)
			out = append(out, item)
			continue
		}
		wsFilter := parseCSVOption(conn.Options, "workspaces")
		targets, terr := disp.ListDispatchTargets(ctx, wsFilter)
		if terr != nil {
			item.Error = terr.Error()
		} else {
			item.Workspaces = targets
		}
		out = append(out, item)
	}
	return out, nil
}

// DispatchWorkflowToOrchestrator validates and renders a verified workflow
// template, dispatches the task to the configured external orchestrator
// (e.g. Multica), and immediately records/links the external run in Lagrangian.
func (s *Service) DispatchWorkflowToOrchestrator(
	ctx context.Context,
	req DispatchOrchestratorTaskRequest,
) (DispatchOrchestratorTaskResult, []WorkflowValidationIssue, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return DispatchOrchestratorTaskResult{}, nil, err
	}

	// Build item specs (1 item for single mode, N merged items for batch mode)
	// and validate ALL items atomically before creating any external task.
	isBatch := len(req.BatchItems) > 0
	itemInputsList := []map[string]any{req.Inputs}
	if isBatch {
		itemInputsList = make([]map[string]any, 0, len(req.BatchItems))
		for _, itemOverride := range req.BatchItems {
			itemInputsList = append(itemInputsList, mergeTemplateInputs(req.Inputs, itemOverride))
		}
	}

	renderedList := make([]domain.RenderedWorkflowSpec, 0, len(itemInputsList))
	var allIssues []WorkflowValidationIssue
	for idx, itemInputs := range itemInputsList {
		titleOv := strings.TrimSpace(req.TitleOverride)
		if isBatch && titleOv != "" && len(itemInputsList) > 1 {
			titleOv = fmt.Sprintf("%s #%d", titleOv, idx+1)
		}
		rendered, issues, rerr := s.ValidateAndRenderWorkflowTemplate(ctx, RenderWorkflowTemplateRequest{
			TemplateID:    req.TemplateID,
			Target:        "orchestrator",
			Inputs:        itemInputs,
			TitleOverride: titleOv,
		})
		if rerr != nil {
			if isBatch {
				if len(issues) > 0 {
					for _, iss := range issues {
						allIssues = append(allIssues, WorkflowValidationIssue{
							Field:   fmt.Sprintf("item[%d].%s", idx+1, iss.Field),
							Code:    iss.Code,
							Message: fmt.Sprintf("第 %d 条：%s", idx+1, iss.Message),
						})
					}
				} else {
					allIssues = append(allIssues, WorkflowValidationIssue{
						Field:   fmt.Sprintf("item[%d]", idx+1),
						Code:    "validation_failed",
						Message: fmt.Sprintf("第 %d 条：%s", idx+1, rerr.Error()),
					})
				}
				continue
			}
			return DispatchOrchestratorTaskResult{}, issues, rerr
		}
		renderedList = append(renderedList, rendered)
	}
	if len(allIssues) > 0 {
		return DispatchOrchestratorTaskResult{}, allIssues, fmt.Errorf("%w: %s", ErrValidation, allIssues[0].Message)
	}

	conn, cerr := s.resolveOrchestratorConnection(ctx, store, req.ConnectionID)
	if cerr != nil {
		return DispatchOrchestratorTaskResult{}, nil, cerr
	}
	orch, berr := s.buildOrchestrator(conn)
	if berr != nil {
		return DispatchOrchestratorTaskResult{}, nil, berr
	}
	disp, ok := orch.(components.OrchestratorDispatcher)
	if !ok {
		return DispatchOrchestratorTaskResult{}, nil, fmt.Errorf("%w: 编排平台驱动 %s 不支持直接下发任务", ErrValidation, conn.Driver)
	}

	appURL := ""
	if conn.Options != nil {
		appURL = strings.TrimSpace(conn.Options["app_url"])
	}
	taskID := strings.TrimSpace(req.TaskID)

	results := make([]DispatchOrchestratorTaskResult, 0, len(renderedList))
	for _, rendered := range renderedList {
		ws := strings.TrimSpace(req.Workspace)
		agent := strings.TrimSpace(req.AssigneeAgent)
		project := strings.TrimSpace(req.Project)
		priority := strings.TrimSpace(req.Priority)
		status := strings.TrimSpace(req.Status)
		hints := rendered.OrchestratorHints
		if hints == nil {
			hints = rendered.MulticaHints
		}
		if hints != nil {
			if ws == "" {
				ws = hints.Workspace
			}
			if agent == "" {
				agent = hints.Agent
			}
			if project == "" {
				project = hints.Project
			}
			if priority == "" {
				priority = hints.Priority
			}
			if status == "" {
				status = hints.Status
			}
		}
		if ws == "" {
			if list := parseCSVOption(conn.Options, "workspaces"); len(list) > 0 {
				ws = list[0]
			}
		}

		dispatched, derr := disp.CreateDispatchTask(ctx, components.OrchestratorDispatchRequest{
			Workspace:     ws,
			Title:         rendered.Title,
			Description:   rendered.RenderedBody,
			AssigneeAgent: agent,
			ParentIssue:   strings.TrimSpace(req.ParentIssue),
			Project:       project,
			Priority:      priority,
			Status:        status,
			AppURL:        appURL,
		})
		if derr != nil {
			return DispatchOrchestratorTaskResult{}, nil, derr
		}

		extRunID := ""
		if dispatched.ExternalIssueID != "" {
			now := time.Now().UTC()
			saved, _, uerr := store.UpsertExternalRun(ctx, domain.ExternalRun{
				ConnectionID:    conn.ID,
				Provider:        nonEmpty(dispatched.Provider, conn.Driver),
				WorkspaceName:   dispatched.WorkspaceName,
				ExternalIssueID: dispatched.ExternalIssueID,
				ExternalKey:     dispatched.ExternalKey,
				ParentKey:       dispatched.ParentKey,
				ProjectName:     dispatched.ProjectName,
				AgentName:       dispatched.AgentName,
				Title:           dispatched.Title,
				IssueStatus:     dispatched.IssueStatus,
				RunStatus:       "queued",
				WebURL:          dispatched.WebURL,
				TaskID:          taskID,
				ResultSummary:   fmt.Sprintf("通过模板 %s 下发至 %s", rendered.TemplateID, conn.Name),
				SyncedAt:        now,
			})
			if uerr == nil {
				extRunID = saved.ID
			}
		}

		results = append(results, DispatchOrchestratorTaskResult{
			Rendered:   rendered,
			Dispatched: dispatched,
			ExternalID: extRunID,
			TaskID:     taskID,
		})
	}
	if taskID != "" {
		_, _ = s.SyncTaskDeterministicSubtasks(ctx, taskID)
	}

	out := results[0]
	if isBatch {
		out.BatchCount = len(results)
		out.Items = results
	}
	return out, nil, nil
}

// CreateAutoRunFromTemplate validates inputs against a verified workflow
// template and enqueues one (or, when BatchItems is set, N isolated)
// Lagrangian AutoRun(s) using the rendered contract and env lock.
func (s *Service) CreateAutoRunFromTemplate(
	ctx context.Context,
	req CreateAutoRunFromTemplateRequest,
) (CreateAutoRunFromTemplateResult, []WorkflowValidationIssue, error) {
	if strings.TrimSpace(req.TaskID) == "" {
		issue := WorkflowValidationIssue{
			Field:   "task_id",
			Code:    "required",
			Message: "启动 Lagrangian 自动执行时必须选择关联的 Lagrangian 任务 (task_id)",
		}
		return CreateAutoRunFromTemplateResult{}, []WorkflowValidationIssue{issue}, fmt.Errorf("%w: %s", ErrValidation, issue.Message)
	}
	isBatch := len(req.BatchItems) > 0
	itemInputsList := []map[string]any{req.Inputs}
	if isBatch {
		itemInputsList = make([]map[string]any, 0, len(req.BatchItems))
		for _, itemOverride := range req.BatchItems {
			itemInputsList = append(itemInputsList, mergeTemplateInputs(req.Inputs, itemOverride))
		}
	}

	// Atomic pre-validation across all items before enqueuing any run.
	renderedList := make([]domain.RenderedWorkflowSpec, 0, len(itemInputsList))
	var allIssues []WorkflowValidationIssue
	for idx, itemInputs := range itemInputsList {
		titleOv := strings.TrimSpace(req.TitleOverride)
		if isBatch && titleOv != "" && len(itemInputsList) > 1 {
			titleOv = fmt.Sprintf("%s #%d", titleOv, idx+1)
		}
		rendered, issues, err := s.ValidateAndRenderWorkflowTemplate(ctx, RenderWorkflowTemplateRequest{
			TemplateID:    req.TemplateID,
			Target:        "lagrangian_runner",
			Inputs:        itemInputs,
			TitleOverride: titleOv,
		})
		if err != nil {
			if isBatch {
				if len(issues) > 0 {
					for _, iss := range issues {
						allIssues = append(allIssues, WorkflowValidationIssue{
							Field:   fmt.Sprintf("item[%d].%s", idx+1, iss.Field),
							Code:    iss.Code,
							Message: fmt.Sprintf("第 %d 条：%s", idx+1, iss.Message),
						})
					}
				} else {
					allIssues = append(allIssues, WorkflowValidationIssue{
						Field:   fmt.Sprintf("item[%d]", idx+1),
						Code:    "validation_failed",
						Message: fmt.Sprintf("第 %d 条：%s", idx+1, err.Error()),
					})
				}
				continue
			}
			return CreateAutoRunFromTemplateResult{}, issues, err
		}
		renderedList = append(renderedList, rendered)
	}
	if len(allIssues) > 0 {
		return CreateAutoRunFromTemplateResult{}, allIssues, fmt.Errorf("%w: %s", ErrValidation, allIssues[0].Message)
	}

	schedMode := strings.ToLower(strings.TrimSpace(req.ScheduleMode))
	if schedMode == "" && strings.TrimSpace(req.CronExpr) != "" {
		schedMode = "cron"
	}
	if schedMode == "scheduled" && strings.TrimSpace(req.ScheduledAt) == "" {
		issue := WorkflowValidationIssue{
			Field:   "scheduled_at",
			Code:    "required",
			Message: "指定时间执行时必须填写计划执行时间 (scheduled_at)",
		}
		return CreateAutoRunFromTemplateResult{}, []WorkflowValidationIssue{issue}, fmt.Errorf("%w: %s", ErrValidation, issue.Message)
	}
	if schedMode == "cron" {
		cronExpr := strings.TrimSpace(req.CronExpr)
		if cronExpr == "" || len(strings.Fields(cronExpr)) != 5 {
			issue := WorkflowValidationIssue{
				Field:   "cron_expr",
				Code:    "invalid",
				Message: "周期定时编排需填写标准 5 位 Cron 表达式（分 时 日 月 周），例如 0 2 * * *",
			}
			return CreateAutoRunFromTemplateResult{}, []WorkflowValidationIssue{issue}, fmt.Errorf("%w: %s", ErrValidation, issue.Message)
		}
		store, _, err := s.requireStore()
		if err != nil {
			return CreateAutoRunFromTemplateResult{}, nil, err
		}
		execMode := "local_runner"
		wsID := strings.TrimSpace(req.WorkstationID)
		if rid := strings.TrimSpace(req.RunnerID); rid != "" {
			if ag, aerr := store.GetAgentRunner(ctx, rid); aerr == nil {
				execMode = ag.ExecutionMode
				if wsID == "" {
					wsID = ag.WorkstationID
				}
			}
		}
		createdSchedules := make([]domain.AutoRunSchedule, 0, len(renderedList))
		for idx, rendered := range renderedList {
			contract := domain.RunContract{
				Goal:           rendered.Title,
				Description:    rendered.RenderedBody,
				PromptTemplate: rendered.RenderedBody,
				TargetEnv:      rendered.ConcurrencyLock,
			}
			if rp := strings.TrimSpace(req.RepoPath); rp != "" {
				contract.Repos = []domain.RunRepoTarget{{
					RepoPath:   rp,
					BaseBranch: strings.TrimSpace(req.BaseBranch),
				}}
			}
			if len(rendered.RenderedSteps) > 0 {
				contract.Steps = append([]domain.WorkflowStep(nil), rendered.RenderedSteps...)
				if len(rendered.RenderedEdges) > 0 {
					contract.Edges = append([]domain.WorkflowEdge(nil), rendered.RenderedEdges...)
				}
			}
			scName := strings.TrimSpace(req.ScheduleName)
			if scName == "" {
				scName = rendered.Title
			} else if isBatch && len(renderedList) > 1 {
				scName = fmt.Sprintf("%s #%d", scName, idx+1)
			}
			sc, serr := s.CreateAutoRunSchedule(ctx, AutoRunScheduleInput{
				Name:          scName,
				CronExpr:      cronExpr,
				TaskID:        strings.TrimSpace(req.TaskID),
				TemplateID:    rendered.TemplateID,
				RunnerID:      strings.TrimSpace(req.RunnerID),
				ExecutionMode: execMode,
				WorkstationID: wsID,
				Contract:      contract,
				OverlapPolicy: strings.TrimSpace(req.OverlapPolicy),
			})
			if serr != nil {
				return CreateAutoRunFromTemplateResult{}, nil, serr
			}
			createdSchedules = append(createdSchedules, sc)
		}
		first := createdSchedules[0]
		out := CreateAutoRunFromTemplateResult{
			Rendered:  renderedList[0],
			Schedule:  &first,
			Schedules: createdSchedules,
		}
		if isBatch {
			out.BatchCount = len(createdSchedules)
		}
		return out, nil, nil
	}

	batchID := ""
	batchMode := ""
	if isBatch {
		batchID = "batch-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
		batchMode = normalizeTemplateBatchMode(req.BatchMode)
	}

	items := make([]CreateAutoRunFromTemplateItem, 0, len(renderedList))
	for idx, rendered := range renderedList {
		contract := domain.RunContract{
			Goal:           rendered.Title,
			Description:    rendered.RenderedBody,
			PromptTemplate: rendered.RenderedBody,
			TargetEnv:      rendered.ConcurrencyLock,
			BatchID:        batchID,
			BatchMode:      batchMode,
		}
		if len(rendered.RenderedSteps) > 0 {
			contract.Steps = append([]domain.WorkflowStep(nil), rendered.RenderedSteps...)
			if len(rendered.RenderedEdges) > 0 {
				contract.Edges = append([]domain.WorkflowEdge(nil), rendered.RenderedEdges...)
			}
		}

		runIn := EnqueueAutoRunInput{
			TaskID:         strings.TrimSpace(req.TaskID),
			TemplateID:     rendered.TemplateID,
			RunnerID:       strings.TrimSpace(req.RunnerID),
			WorkstationID:  strings.TrimSpace(req.WorkstationID),
			RepoPath:       strings.TrimSpace(req.RepoPath),
			BaseBranch:     strings.TrimSpace(req.BaseBranch),
			ScheduleMode:   schedMode,
			ScheduleWindow: strings.TrimSpace(req.ScheduleWindow),
			ScheduledAt:    strings.TrimSpace(req.ScheduledAt),
			Goal:           rendered.Title,
			Contract:       contract,
		}
		created, err := s.EnqueueAutoRun(ctx, runIn)
		if err != nil {
			return CreateAutoRunFromTemplateResult{}, nil, err
		}
		items = append(items, CreateAutoRunFromTemplateItem{
			Index:    idx + 1,
			Rendered: rendered,
			Run:      created,
		})
	}

	out := CreateAutoRunFromTemplateResult{
		Rendered: items[0].Rendered,
		Run:      items[0].Run,
	}
	if isBatch {
		out.BatchID = batchID
		out.BatchMode = batchMode
		out.BatchCount = len(items)
		out.Items = items
	}
	return out, nil, nil
}

func mergeTemplateInputs(shared, override map[string]any) map[string]any {
	out := make(map[string]any, len(shared)+len(override))
	for k, v := range shared {
		out[k] = v
	}
	for k, v := range override {
		if !isBlankInputValue(v) {
			out[k] = v
		}
	}
	return out
}

func normalizeTemplateBatchMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "serial":
		return "serial"
	default:
		return "parallel"
	}
}

func (s *Service) resolveOrchestratorConnection(ctx context.Context, store *storage.Store, connID string) (domain.IntegrationConnection, error) {
	conns, err := store.ListConnections(ctx, "agent_orchestrator")
	if err != nil {
		return domain.IntegrationConnection{}, err
	}
	want := strings.TrimSpace(connID)
	for _, c := range conns {
		if !c.Enabled {
			continue
		}
		if want == "" || c.ID == want || strings.EqualFold(c.Name, want) || strings.EqualFold(c.Driver, want) {
			return c, nil
		}
	}
	if want != "" {
		return domain.IntegrationConnection{}, fmt.Errorf("%w: 未找到已启用的外部编排连接 %q", storage.ErrNotFound, want)
	}
	return domain.IntegrationConnection{}, fmt.Errorf("%w: 尚未配置并启用任何外部编排平台连接（如 Multica）", ErrValidation)
}
