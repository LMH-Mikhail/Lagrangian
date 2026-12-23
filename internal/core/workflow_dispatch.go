// 本文件实现基于已核验工作流模板的统一任务下发与批量编排入口，负责：
// 1. 探测外部编排平台可下发的工作区/Agent/项目目标；
// 2. 向外部编排平台单条或批量建单并立即入库 ExternalRun；
// 3. 向 Lagrangian AutoRunner 创建单次、时间窗、定时、周期 Cron 或批量执行任务。
// 关键不变量：批量模式执行「全量原子预校验」，任一条目校验不通过即整体拒绝，绝不产生半成品下发。
package core

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

// OrchestratorConnectionTargets 汇总单个外部编排连接下可下发的工作区、Agent 与项目清单。
type OrchestratorConnectionTargets struct {
	ConnectionID   string                                    `json:"connection_id"`
	ConnectionName string                                    `json:"connection_name"`
	Driver         string                                    `json:"driver"`
	Workspaces     []components.OrchestratorWorkspaceTargets `json:"workspaces"`
	Error          string                                    `json:"error,omitempty"`
}

// DispatchOrchestratorTaskRequest 定义基于工作流模板向外部编排平台下发单条或批量任务的入参。
type DispatchOrchestratorTaskRequest struct {
	TemplateID    string           `json:"template_id"`
	Inputs        map[string]any   `json:"inputs"`
	BatchItems    []map[string]any `json:"batch_items,omitempty"` // 可选：批量模式下逐条覆写合并至公共 Inputs
	TitleOverride string           `json:"title_override,omitempty"`
	ConnectionID  string           `json:"connection_id,omitempty"`
	Workspace     string           `json:"workspace,omitempty"`
	AssigneeAgent string           `json:"assignee_agent,omitempty"`
	ParentIssue   string           `json:"parent_issue,omitempty"`
	Project       string           `json:"project,omitempty"`
	Priority      string           `json:"priority,omitempty"`
	Status        string           `json:"status,omitempty"`
	TaskID        string           `json:"task_id,omitempty"` // 可选：立即关联的 Lagrangian 主任务 ID
}

// DispatchOrchestratorTaskResult 返回外部编排下发后的渲染规范、远端建单结果与入库记录（批量模式附带 Items）。
type DispatchOrchestratorTaskResult struct {
	Rendered   domain.RenderedWorkflowSpec           `json:"rendered"`
	Dispatched components.OrchestratorDispatchResult `json:"dispatched"`
	ExternalID string                                `json:"external_run_id,omitempty"`
	TaskID     string                                `json:"task_id,omitempty"`
	BatchCount int                                   `json:"batch_count,omitempty"`
	Items      []DispatchOrchestratorTaskResult      `json:"items,omitempty"`
}

// CreateAutoRunFromTemplateRequest 定义基于工作流模板创建 Lagrangian 自动执行任务或周期 Cron 调度的入参。
type CreateAutoRunFromTemplateRequest struct {
	TemplateID    string           `json:"template_id"`
	Inputs        map[string]any   `json:"inputs"`
	BatchItems    []map[string]any `json:"batch_items,omitempty"` // 可选：批量模式下逐条覆写合并至公共 Inputs
	BatchMode     string           `json:"batch_mode,omitempty"`  // "parallel"（默认：编码并行 + 环境互斥锁串行）| "serial"
	TitleOverride string           `json:"title_override,omitempty"`
	TaskID        string           `json:"task_id,omitempty"`
	RunnerID      string           `json:"runner_id,omitempty"`
	WorkstationID string           `json:"workstation_id,omitempty"`
	RepoPath       string           `json:"repo_path,omitempty"`
	BaseBranch     string           `json:"base_branch,omitempty"`
	ScheduleMode   string           `json:"schedule_mode,omitempty"`   // "immediate" | "window" | "scheduled" | "cron"
	ScheduleWindow string           `json:"schedule_window,omitempty"` // 例如 "23:00-07:00"
	ScheduledAt    string           `json:"scheduled_at,omitempty"`    // RFC3339 计划执行时间
	CronExpr       string           `json:"cron_expr,omitempty"`       // schedule_mode=="cron" 时的标准 5 位 Cron 表达式
	ScheduleName   string           `json:"schedule_name,omitempty"`   // 可选：覆盖周期调度名称
	OverlapPolicy  string           `json:"overlap_policy,omitempty"`  // "skip_if_running" | "allow"
}

// CreateAutoRunFromTemplateItem 表示批量创建 AutoRun 结果中的单条渲染规范与入队详情。
type CreateAutoRunFromTemplateItem struct {
	Index    int                         `json:"index"`
	Rendered domain.RenderedWorkflowSpec `json:"rendered"`
	Run      domain.AutoRunDetail        `json:"run"`
}

// CreateAutoRunFromTemplateResult 返回模板建单结果：单次/批量执行填充 Run/Items，周期 Cron 填充 Schedule/Schedules。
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

// ListOrchestratorDispatchTargets 查询已启用外部编排连接下可下发的工作区、Agent 与项目列表；
// 单个连接探测失败仅写入对应条目的 Error 字段，不中断其他连接的返回。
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

// DispatchWorkflowToOrchestrator 校验并渲染已核验工作流模板（支持 BatchItems 批量全量原子预校验），
// 向外部编排平台创建任务并立即在本地落库 ExternalRun 与刷新关联任务子任务。
// 路由参数遵循「请求显式指定 > 模板 OrchestratorHints > 连接默认首个工作区」优先级。
func (s *Service) DispatchWorkflowToOrchestrator(
	ctx context.Context,
	req DispatchOrchestratorTaskRequest,
) (DispatchOrchestratorTaskResult, []WorkflowValidationIssue, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return DispatchOrchestratorTaskResult{}, nil, err
	}

	// 构建单条或批量展开后的入参列表，并在发起任何外部建单 API 调用前完成全量原子预校验，
	// 防止批量中后段参数出错导致前半批已在外部平台孤立建单。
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

// CreateAutoRunFromTemplate 基于已核验工作流模板校验并渲染执行契约（含 ConcurrencyLock 与多步骤 DAG）：
//   - schedule_mode=="cron" 时创建持久化 AutoRunSchedule 周期调度；
//   - 其余模式按单次或批量（共享 batch_id 与 batch_mode）入队 AutoRun。
// 批量模式下先全量原子预校验所有条目，任一失败即整体中止不入队。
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

	// 全量原子预校验：全部条目均通过模板契约校验后才进入实际建单/建调度阶段。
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
		if cronExpr == "" || ValidateCronExpr(cronExpr) != nil {
			issue := WorkflowValidationIssue{
				Field:   "cron_expr",
				Code:    "invalid",
				Message: "周期定时编排需填写合法的 5 位 Cron 表达式（支持分号分隔多条），例如 0 2 * * *",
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
			itemInputs := itemInputsList[idx]
			resolvedRepos, resolvedIssues := s.resolveTemplateItemTargets(ctx, store, itemInputs, req.RepoPath, req.BaseBranch)
			contract := domain.RunContract{
				Goal:           rendered.Title,
				Description:    rendered.RenderedBody,
				PromptTemplate: rendered.RenderedBody,
				TargetEnv:      rendered.ConcurrencyLock,
				Repos:          resolvedRepos,
				IssueRefs:      resolvedIssues,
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

	store, _, _ := s.requireStore()
	items := make([]CreateAutoRunFromTemplateItem, 0, len(renderedList))
	for idx, rendered := range renderedList {
		itemInputs := itemInputsList[idx]
		resolvedRepos, resolvedIssues := s.resolveTemplateItemTargets(ctx, store, itemInputs, req.RepoPath, req.BaseBranch)
		contract := domain.RunContract{
			Goal:           rendered.Title,
			Description:    rendered.RenderedBody,
			PromptTemplate: rendered.RenderedBody,
			TargetEnv:      rendered.ConcurrencyLock,
			BatchID:        batchID,
			BatchMode:      batchMode,
			Repos:          resolvedRepos,
			IssueRefs:      resolvedIssues,
		}
		if len(rendered.RenderedSteps) > 0 {
			contract.Steps = append([]domain.WorkflowStep(nil), rendered.RenderedSteps...)
			if len(rendered.RenderedEdges) > 0 {
				contract.Edges = append([]domain.WorkflowEdge(nil), rendered.RenderedEdges...)
			}
		}

		repoPath := strings.TrimSpace(req.RepoPath)
		baseBranch := strings.TrimSpace(req.BaseBranch)
		if len(resolvedRepos) > 0 {
			repoPath = resolvedRepos[0].RepoPath
			baseBranch = resolvedRepos[0].BaseBranch
		}

		runIn := EnqueueAutoRunInput{
			TaskID:         strings.TrimSpace(req.TaskID),
			TemplateID:     rendered.TemplateID,
			RunnerID:       strings.TrimSpace(req.RunnerID),
			WorkstationID:  strings.TrimSpace(req.WorkstationID),
			RepoPath:       repoPath,
			BaseBranch:     baseBranch,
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

func templateInputString(inputs map[string]any, keys ...string) string {
	if len(inputs) == 0 {
		return ""
	}
	for _, k := range keys {
		raw, ok := inputs[k]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case string:
			if s := strings.TrimSpace(v); s != "" {
				return s
			}
		case []string:
			var parts []string
			for _, item := range v {
				if s := strings.TrimSpace(item); s != "" {
					parts = append(parts, s)
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, ",")
			}
		case []any:
			var parts []string
			for _, item := range v {
				if s := strings.TrimSpace(fmt.Sprintf("%v", item)); s != "" {
					parts = append(parts, s)
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, ",")
			}
		}
	}
	return ""
}

func splitTemplateCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '，' || r == ';' || r == '\n'
	})
	var out []string
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func normalizeTemplateGitRef(ref string) string {
	s := strings.TrimSpace(ref)
	s = strings.TrimPrefix(s, "refs/remotes/origin/")
	s = strings.TrimPrefix(s, "refs/heads/")
	s = strings.TrimPrefix(s, "origin/")
	return strings.TrimSpace(s)
}

func parseRepoBranchMap(raw string) (perRepo map[string]string, defaultBranch string) {
	perRepo = map[string]string{}
	tokens := splitTemplateCSV(raw)
	if len(tokens) == 0 {
		return perRepo, ""
	}
	if len(tokens) == 1 && !strings.Contains(tokens[0], ":") {
		return perRepo, normalizeTemplateGitRef(tokens[0])
	}
	for _, tok := range tokens {
		if idx := strings.Index(tok, ":"); idx > 0 && !looksLikeGitURL(tok) {
			repoKey := strings.ToLower(strings.TrimSpace(tok[:idx]))
			br := normalizeTemplateGitRef(tok[idx+1:])
			if repoKey != "" && br != "" {
				perRepo[repoKey] = br
				if base := strings.ToLower(filepath.Base(strings.TrimRight(repoKey, "/"))); base != "" {
					perRepo[base] = br
				}
			}
		} else if defaultBranch == "" {
			defaultBranch = normalizeTemplateGitRef(tok)
		}
	}
	return perRepo, defaultBranch
}

// resolveTemplateItemTargets 从单条模板契约输入中提取目标仓库、逐仓基线/待审分支及真实工单引用，
// 确保批量并行多仓任务（如多项目代码审核或多工单缺陷修复）按各自声明的仓库独立隔离工作区，
// 避免空仓库回退到父任务首仓引发跨仓分配错误，也避免 Contract.Repos 为空导致无法回填提交与分支。
func (s *Service) resolveTemplateItemTargets(
	ctx context.Context,
	store *storage.Store,
	inputs map[string]any,
	fallbackRepoPath string,
	fallbackBaseBranch string,
) ([]domain.RunRepoTarget, []domain.RunIssueRef) {
	// 1. Extract real issue refs from issue_key / issue_keys (skipping placeholder *-000 keys)
	var issueRefs []domain.RunIssueRef
	seenIssue := map[string]bool{}
	for _, rawTok := range splitTemplateCSV(templateInputString(inputs, "issue_key", "issue_keys")) {
		key := strings.ToUpper(strings.TrimSpace(rawTok))
		if key == "" || seenIssue[key] || isPlaceholderIssueKey(key) {
			continue
		}
		seenIssue[key] = true
		issueRefs = append(issueRefs, domain.RunIssueRef{Key: key})
	}

	// 2. Parse explicit branch hints from per-item inputs
	// Priority for checkout branch: explicit target_ref / existing_branch / branch > per-repo base_branch map > single base_branch / base_ref > req.BaseBranch.
	perRepoBranches, mapDefaultBranch := parseRepoBranchMap(templateInputString(inputs, "base_branch", "base_branches"))
	explicitCheckoutBranch := normalizeTemplateGitRef(templateInputString(inputs, "target_ref", "existing_branch", "branch"))
	fallbackBranch := explicitCheckoutBranch
	if fallbackBranch == "" {
		fallbackBranch = mapDefaultBranch
	}
	if fallbackBranch == "" {
		fallbackBranch = normalizeTemplateGitRef(templateInputString(inputs, "base_ref"))
	}
	if fallbackBranch == "" {
		fallbackBranch = normalizeTemplateGitRef(fallbackBaseBranch)
	}

	// 3. Parse explicit repo tokens from per-item inputs
	rawRepoStr := templateInputString(inputs, "repo_path", "repo_name", "target_repo", "target_repos", "repo", "repos")
	type rawRepoSpec struct {
		token  string
		branch string
	}
	var specs []rawRepoSpec
	for _, tok := range splitTemplateCSV(rawRepoStr) {
		spec := rawRepoSpec{token: tok}
		if idx := strings.Index(tok, ":"); idx > 0 && !looksLikeGitURL(tok) {
			spec.token = strings.TrimSpace(tok[:idx])
			spec.branch = normalizeTemplateGitRef(tok[idx+1:])
		}
		if spec.token != "" {
			specs = append(specs, spec)
		}
	}
	// If base_branch itself carries repo:branch pairs while target_repos is empty, use those repos too.
	if len(specs) == 0 && len(perRepoBranches) > 0 {
		for _, tok := range splitTemplateCSV(templateInputString(inputs, "base_branch", "base_branches")) {
			if idx := strings.Index(tok, ":"); idx > 0 && !looksLikeGitURL(tok) {
				rTok := strings.TrimSpace(tok[:idx])
				br := normalizeTemplateGitRef(tok[idx+1:])
				if rTok != "" {
					specs = append(specs, rawRepoSpec{token: rTok, branch: br})
				}
			}
		}
	}
	if len(specs) == 0 {
		if rp := strings.TrimSpace(fallbackRepoPath); rp != "" {
			specs = append(specs, rawRepoSpec{token: rp, branch: fallbackBranch})
		}
	}
	if len(specs) == 0 {
		return nil, issueRefs
	}

	var wsRepos []domain.WorkspaceRepo
	if store != nil {
		wsRepos, _ = store.ListWorkspaceRepos(ctx, storage.WorkspaceRepoFilter{})
	}
	matchWorkspaceRepo := func(token string) (domain.WorkspaceRepo, bool) {
		low := strings.ToLower(strings.TrimRight(strings.TrimSpace(token), "/"))
		base := strings.ToLower(filepath.Base(low))
		var best domain.WorkspaceRepo
		bestScore := 0
		for _, wr := range wsRepos {
			wrPath := strings.ToLower(strings.TrimRight(strings.TrimSpace(wr.RepoPath), "/"))
			wrSlug := strings.ToLower(strings.TrimRight(strings.TrimSpace(remoteRepoProjectSlug(wr)), "/"))
			wrName := strings.ToLower(strings.TrimSpace(wr.Name))
			wrURL := strings.ToLower(strings.TrimRight(strings.TrimSuffix(strings.TrimSpace(wr.RemoteURL), ".git"), "/"))
			score := 0
			switch {
			case wrPath != "" && wrPath == low:
				score = 100
			case wrSlug != "" && wrSlug == low:
				score = 95
			case wrURL != "" && wrURL == strings.TrimSuffix(low, ".git"):
				score = 90
			case wrName != "" && wrName == low:
				score = 80
			case wrSlug != "" && strings.HasSuffix(wrSlug, "/"+low):
				score = 75
			case wrPath != "" && strings.HasSuffix(wrPath, "/"+low):
				score = 70
			case base != "" && base != low && wrName == base:
				score = 60
			}
			if score == 0 {
				continue
			}
			// Prefer server-accessible local git repo or remote_host (mirrorable by local_runner)
			if wr.SourceMode != "remote_host" && isLocalGitRepo(expandHomePath(wr.RepoPath)) {
				score += 10
			} else if wr.SourceMode == "remote_host" && strings.TrimSpace(wr.RemoteURL) != "" {
				score += 5
			}
			if score > bestScore {
				bestScore = score
				best = wr
			}
		}
		return best, bestScore > 0
	}

	var repos []domain.RunRepoTarget
	seen := map[string]bool{}
	for _, spec := range specs {
		br := spec.branch
		if br == "" && explicitCheckoutBranch != "" {
			br = explicitCheckoutBranch
		}
		tokLow := strings.ToLower(strings.TrimRight(spec.token, "/"))
		tokBase := strings.ToLower(filepath.Base(tokLow))
		if br == "" {
			if mapped, ok := perRepoBranches[tokLow]; ok {
				br = mapped
			} else if mapped, ok := perRepoBranches[tokBase]; ok {
				br = mapped
			}
		}
		if br == "" {
			br = fallbackBranch
		}

		repoName := filepath.Base(strings.TrimRight(spec.token, "/"))
		repoPath := spec.token
		if wr, ok := matchWorkspaceRepo(spec.token); ok {
			if strings.TrimSpace(wr.Name) != "" {
				repoName = strings.TrimSpace(wr.Name)
			}
			if wr.SourceMode == "remote_host" {
				if slug := strings.TrimSpace(remoteRepoProjectSlug(wr)); slug != "" {
					repoPath = slug
				} else if strings.TrimSpace(wr.RepoPath) != "" {
					repoPath = strings.TrimSpace(wr.RepoPath)
				}
			} else if strings.TrimSpace(wr.RepoPath) != "" {
				repoPath = strings.TrimSpace(wr.RepoPath)
			}
		}
		dedupeKey := strings.ToLower(strings.TrimRight(repoPath, "/"))
		if dedupeKey == "" || seen[dedupeKey] {
			continue
		}
		seen[dedupeKey] = true
		repos = append(repos, domain.RunRepoTarget{
			RepoName:   repoName,
			RepoPath:   repoPath,
			BaseBranch: br,
		})
	}
	return repos, issueRefs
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
