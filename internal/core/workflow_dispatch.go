package core

import (
	"context"
	"fmt"
	"strings"
	"time"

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
	TemplateID    string         `json:"template_id"`
	Inputs        map[string]any `json:"inputs"`
	TitleOverride string         `json:"title_override,omitempty"`
	ConnectionID  string         `json:"connection_id,omitempty"`
	Workspace     string         `json:"workspace,omitempty"`
	AssigneeAgent string         `json:"assignee_agent,omitempty"`
	ParentIssue   string         `json:"parent_issue,omitempty"`
	Project       string         `json:"project,omitempty"`
	Priority      string         `json:"priority,omitempty"`
	Status        string         `json:"status,omitempty"`
	TaskID        string         `json:"task_id,omitempty"` // optional Lagrangian task to link immediately
}

type DispatchOrchestratorTaskResult struct {
	Rendered   domain.RenderedWorkflowSpec           `json:"rendered"`
	Dispatched components.OrchestratorDispatchResult `json:"dispatched"`
	ExternalID string                                `json:"external_run_id,omitempty"`
	TaskID     string                                `json:"task_id,omitempty"`
}

type CreateAutoRunFromTemplateRequest struct {
	TemplateID    string         `json:"template_id"`
	Inputs        map[string]any `json:"inputs"`
	TitleOverride string         `json:"title_override,omitempty"`
	TaskID        string         `json:"task_id,omitempty"`
	RunnerID      string         `json:"runner_id,omitempty"`
	WorkstationID string         `json:"workstation_id,omitempty"`
	RepoPath      string         `json:"repo_path,omitempty"`
	BaseBranch    string         `json:"base_branch,omitempty"`
	ScheduleMode  string         `json:"schedule_mode,omitempty"`
	ScheduledAt   string         `json:"scheduled_at,omitempty"`
}

type CreateAutoRunFromTemplateResult struct {
	Rendered domain.RenderedWorkflowSpec `json:"rendered"`
	Run      domain.AutoRunDetail        `json:"run"`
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

	rendered, issues, rerr := s.ValidateAndRenderWorkflowTemplate(ctx, RenderWorkflowTemplateRequest{
		TemplateID:    req.TemplateID,
		Target:        "multica",
		Inputs:        req.Inputs,
		TitleOverride: req.TitleOverride,
	})
	if rerr != nil {
		return DispatchOrchestratorTaskResult{}, issues, rerr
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

	ws := strings.TrimSpace(req.Workspace)
	agent := strings.TrimSpace(req.AssigneeAgent)
	project := strings.TrimSpace(req.Project)
	priority := strings.TrimSpace(req.Priority)
	status := strings.TrimSpace(req.Status)
	if rendered.MulticaHints != nil {
		if ws == "" {
			ws = rendered.MulticaHints.Workspace
		}
		if agent == "" {
			agent = rendered.MulticaHints.Agent
		}
		if project == "" {
			project = rendered.MulticaHints.Project
		}
		if priority == "" {
			priority = rendered.MulticaHints.Priority
		}
		if status == "" {
			status = rendered.MulticaHints.Status
		}
	}
	if ws == "" {
		if list := parseCSVOption(conn.Options, "workspaces"); len(list) > 0 {
			ws = list[0]
		}
	}
	appURL := ""
	if conn.Options != nil {
		appURL = strings.TrimSpace(conn.Options["app_url"])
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

	// Immediately record external run and link to Lagrangian task if provided.
	taskID := strings.TrimSpace(req.TaskID)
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
			if taskID != "" {
				_, _ = s.SyncTaskDeterministicSubtasks(ctx, taskID)
			}
		}
	}

	return DispatchOrchestratorTaskResult{
		Rendered:   rendered,
		Dispatched: dispatched,
		ExternalID: extRunID,
		TaskID:     taskID,
	}, nil, nil
}

// CreateAutoRunFromTemplate validates inputs against a verified workflow
// template and enqueues a Lagrangian AutoRun using the rendered contract.
func (s *Service) CreateAutoRunFromTemplate(
	ctx context.Context,
	req CreateAutoRunFromTemplateRequest,
) (CreateAutoRunFromTemplateResult, []WorkflowValidationIssue, error) {
	rendered, issues, err := s.ValidateAndRenderWorkflowTemplate(ctx, RenderWorkflowTemplateRequest{
		TemplateID:    req.TemplateID,
		Target:        "lagrangian_runner",
		Inputs:        req.Inputs,
		TitleOverride: req.TitleOverride,
	})
	if err != nil {
		return CreateAutoRunFromTemplateResult{}, issues, err
	}

	runIn := EnqueueAutoRunInput{
		TaskID:        strings.TrimSpace(req.TaskID),
		TemplateID:    rendered.TemplateID,
		RunnerID:      strings.TrimSpace(req.RunnerID),
		WorkstationID: strings.TrimSpace(req.WorkstationID),
		RepoPath:      strings.TrimSpace(req.RepoPath),
		BaseBranch:    strings.TrimSpace(req.BaseBranch),
		ScheduleMode:  strings.TrimSpace(req.ScheduleMode),
		ScheduledAt:   strings.TrimSpace(req.ScheduledAt),
		Goal:          rendered.Title,
		Contract: domain.RunContract{
			Goal:           rendered.Title,
			Description:    rendered.RenderedBody,
			PromptTemplate: rendered.RenderedBody,
			TargetEnv:      rendered.ConcurrencyLock,
		},
	}
	created, err := s.EnqueueAutoRun(ctx, runIn)
	if err != nil {
		return CreateAutoRunFromTemplateResult{}, nil, err
	}
	return CreateAutoRunFromTemplateResult{
		Rendered: rendered,
		Run:      created,
	}, nil, nil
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
