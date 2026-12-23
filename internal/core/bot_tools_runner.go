// 文件职责：装配并执行机器人对话中的自主执行（AutoRunner）查询、提交、编辑、预检与运维 Tool Calling 工具。
// 关键不变量：入队/变更类写操作受 allowWrite 及 task_entry 角色双重门控；取消运行/批次与清理 Worktree 必须走 C# 二次确认；
// 自动接单规则相关子动作受隐藏特性开关 enable_auto_pickup 严格隔离，未开启时不暴露工具定义。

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

// buildBotRunnerTools 按机器人角色、写权限与隐藏开关 enableAutoPickup 动态装配自主执行相关工具定义。
func buildBotRunnerTools(b domain.BotInstance, allowWrite, enableAutoPickup bool) []components.ToolDefinition {
	diagActions := []string{"preflight", "check_runner", "fix_runner"}
	diagDesc := "自主执行诊断与运维：执行前预检（preflight）、Runner 健康检查（check_runner）、自动修复 Runner（fix_runner）。"
	if enableAutoPickup {
		diagActions = append(diagActions, "list_pickup_rules", "evaluate_pickup_rules")
		diagDesc = "自主执行诊断与运维：执行前预检（preflight）、Runner 健康检查（check_runner）、自动修复 Runner（fix_runner）、只读查询自动接单规则（list_pickup_rules）、手动评估自动接单规则（evaluate_pickup_rules）。"
	}
	tools := []components.ToolDefinition{
		{
			Name:        "list_workflow_templates",
			Description: "只读查询所有可用的自主执行工作流模板列表（ID、名称、说明、工作区模式、步骤概览）。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"include_disabled": map[string]any{"type": "boolean", "description": "是否包含已停用模板，默认 false"},
				},
			},
		},
		{
			Name:        "list_agent_runners",
			Description: "查询所有已配置的自主执行器（Agent Runner）列表、驱动类型、运行模式与在线/错误状态。",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
		},
		{
			Name:        "list_auto_runs",
			Description: "查询自主执行运行队列与历史记录（支持按任务、状态筛选，含批次信息、进度与分支摘要）。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{"type": "string", "description": "可选任务 ID 或标题关键词"},
					"status":  map[string]any{"type": "string", "description": "可选状态过滤：queued / claimed / running / waiting_input / succeeded / needs_review / failed / canceled"},
					"limit":   map[string]any{"type": "integer", "description": "返回条数上限，默认 15"},
				},
			},
		},
		{
			Name:        "get_auto_run_detail",
			Description: "查询单次自主执行的完整详情：当前状态、分步进度与每步摘要、最终执行结果、各仓库分支/Commit SHA/Diff 统计、Worktree 路径与挂起决策。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"run_id":       map[string]any{"type": "string", "description": "运行记录 ID（如 run-xxxxxxxx）或任务标题关键词"},
					"include_logs": map[string]any{"type": "boolean", "description": "是否附带截断后的阶段执行日志尾部，默认 false"},
				},
				"required": []string{"run_id"},
			},
		},
		{
			Name:        "preflight_and_runner_health",
			Description: diagDesc,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":         map[string]any{"type": "string", "enum": diagActions, "description": "诊断或运维动作"},
					"runner_id":      map[string]any{"type": "string", "description": "可选 Runner ID，留空自动选用第一个启用 Runner"},
					"probe_model":    map[string]any{"type": "boolean", "description": "check_runner 时是否探测模型连通性，默认 false"},
					"fix_action":     map[string]any{"type": "string", "description": "fix_runner 时的修复动作 ID（来自 check_runner 返回的 fix_action）"},
					"repo_path":      map[string]any{"type": "string", "description": "preflight 时的仓库路径或仓库名"},
					"workspace_mode": map[string]any{"type": "string", "description": "preflight 时的工作区模式：worktree / readonly"},
					"goal":           map[string]any{"type": "string", "description": "preflight 时的任务目标说明"},
				},
				"required": []string{"action"},
			},
		},
	}

	if allowWrite && botHasAnyRole(b, "task_entry", "all") {
		tools = append(tools,
			components.ToolDefinition{
				Name:        "enqueue_auto_run",
				Description: "提交单条或按多工单拆分的自主执行任务到执行队列。支持多仓库与各自基线分支、自定义需求目标、串行/并发批次模式及定时调度；未指定仓库时自动继承任务已绑定仓库。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"task_id":             map[string]any{"type": "string", "description": "关联任务 ID 或标题关键词（必填）"},
						"template_id":         map[string]any{"type": "string", "description": "工作流模板 ID（如 bugfix / feature / design / test_qa，默认 feature）"},
						"goal":                map[string]any{"type": "string", "description": "本次执行标题或目标简述（可选，批量模式下支持 {issue_key} / {issue_title}）"},
						"description":         map[string]any{"type": "string", "description": "详细需求说明或测试环境信息（可选）"},
						"acceptance_criteria": map[string]any{"type": "string", "description": "验收标准（可选）"},
						"issue_keys":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "挂载的外部工单 Key 列表（如 [\"PROJ-1\", \"PROJ-2\"]）；传多个且 split_by_issue=true 时自动拆分为多条独立运行"},
						"split_by_issue":      map[string]any{"type": "boolean", "description": "多工单时是否拆分为独立子任务批次，默认当 issue_keys 数量 > 1 时为 true"},
						"batch_mode":          map[string]any{"type": "string", "enum": []string{"serial", "parallel"}, "description": "批次执行模式：serial 串行（默认）或 parallel 并发"},
						"batch_title":         map[string]any{"type": "string", "description": "可选批次展示标题"},
						"repos":               map[string]any{"type": "array", "items": map[string]any{"type": "object"}, "description": "可选多仓库目标列表，每项支持 repo_name / repo_path / base_branch"},
						"repo_path":           map[string]any{"type": "string", "description": "可选单仓库名称或路径"},
						"base_branch":         map[string]any{"type": "string", "description": "可选基线分支"},
						"runner_id":           map[string]any{"type": "string", "description": "可选指定 Agent Runner ID"},
						"workstation_id":      map[string]any{"type": "string", "description": "可选指定工作站 ID"},
						"schedule_mode":       map[string]any{"type": "string", "enum": []string{"immediate", "window", "scheduled"}, "description": "调度策略：immediate（默认）/ window / scheduled"},
						"schedule_window":     map[string]any{"type": "string", "description": "window 模式下的时段，如 23:00-07:00"},
						"scheduled_at":        map[string]any{"type": "string", "description": "scheduled 模式下的 RFC3339 启动时间"},
						"delivery_policy":     map[string]any{"type": "string", "description": "可选交付策略覆盖"},
						"allowed_paths":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "可选允许改动路径白名单"},
						"forbidden_paths":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "可选禁止改动路径黑名单"},
						"verify_commands":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "可选验证命令列表"},
					},
					"required": []string{"task_id"},
				},
			},
			components.ToolDefinition{
				Name:        "update_auto_run",
				Description: "编辑处于排队中（queued）或已取消（canceled）的自主执行任务参数（模板、基线分支、需求目标/说明、调度时间等）。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"run_id":              map[string]any{"type": "string", "description": "运行记录 ID"},
						"template_id":         map[string]any{"type": "string", "description": "可选新模板 ID"},
						"runner_id":           map[string]any{"type": "string", "description": "可选新 Runner ID"},
						"base_branch":         map[string]any{"type": "string", "description": "可选新基线分支"},
						"goal":                map[string]any{"type": "string", "description": "可选新执行目标"},
						"description":         map[string]any{"type": "string", "description": "可选新需求说明"},
						"acceptance_criteria": map[string]any{"type": "string", "description": "可选新验收标准"},
						"schedule_mode":       map[string]any{"type": "string", "description": "可选调度策略：immediate / window / scheduled"},
						"schedule_window":     map[string]any{"type": "string", "description": "可选调度时段"},
						"scheduled_at":        map[string]any{"type": "string", "description": "可选 RFC3339 定时时间"},
					},
					"required": []string{"run_id"},
				},
			},
			components.ToolDefinition{
				Name:        "start_auto_run",
				Description: "立即触发执行一条当前处于排队/等待定时窗口的自主执行任务。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"run_id": map[string]any{"type": "string", "description": "运行记录 ID 或任务关键词"},
					},
					"required": []string{"run_id"},
				},
			},
			components.ToolDefinition{
				Name:        "cancel_auto_run",
				Description: "【高风险·需二次确认】发起取消单次自主执行（传 run_id）或整批自主执行（传 batch_id）的预览并生成确认编号 C#，用户确认后才会真正取消。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"run_id":   map[string]any{"type": "string", "description": "单次运行记录 ID 或任务关键词（与 batch_id 二选一）"},
						"batch_id": map[string]any{"type": "string", "description": "批次 ID（如 batch-xxxxxxxx，取消该批次内全部未完成运行）"},
					},
				},
			},
			components.ToolDefinition{
				Name:        "cleanup_run_worktree",
				Description: "【高风险·需二次确认】发起清理指定自主执行遗留 Worktree 本地工作区现场的预览并生成确认编号 C#，用户确认后才会真正清理。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"run_id": map[string]any{"type": "string", "description": "运行记录 ID 或任务关键词"},
					},
					"required": []string{"run_id"},
				},
			},
		)
	}

	return tools
}

// executeBotRunnerTool 分发执行自主执行队列、详情查询、健康诊断与生命周期管理工具。
func (s *Service) executeBotRunnerTool(
	ctx context.Context,
	store *storage.Store,
	b domain.BotInstance,
	sender string,
	allowWrite bool,
	name string,
	args botToolArgs,
) (string, bool) {
	switch name {
	case "list_workflow_templates":
		tpls, err := s.ListWorkflowTemplates(ctx)
		if err != nil {
			return toolErrJSON(err), true
		}
		incDisabled := args.bool("include_disabled", false)
		out := make([]map[string]any, 0, len(tpls))
		for _, t := range tpls {
			if !incDisabled && !t.Enabled {
				continue
			}
			out = append(out, map[string]any{
				"id":                  t.ID,
				"name":                t.Name,
				"description":         t.Description,
				"workspace_mode":      t.WorkspaceMode,
				"step_execution_mode": t.StepExecutionMode,
				"delivery_policy":     t.DeliveryPolicy,
				"step_count":          len(t.Steps),
				"enabled":             t.Enabled,
			})
		}
		return mustToolJSON(map[string]any{"count": len(out), "templates": out}), true

	case "list_agent_runners":
		runners, err := s.ListAgentRunners(ctx)
		if err != nil {
			return toolErrJSON(err), true
		}
		return mustToolJSON(map[string]any{"count": len(runners), "runners": runners}), true

	case "list_auto_runs":
		tid := ""
		if hint := args.str("task_id"); hint != "" {
			task, cands, err := s.resolveBotTask(ctx, store, hint, true)
			if err != nil {
				return toolErrJSON(err), true
			}
			if len(cands) > 0 {
				return taskCandidatesJSON(hint, cands), true
			}
			tid = task.ID
		}
		limit := args.int("limit", 15)
		if limit <= 0 || limit > 40 {
			limit = 15
		}
		runs, err := s.ListAutoRuns(ctx, tid, args.str("status"), limit)
		if err != nil {
			return toolErrJSON(err), true
		}
		out := make([]map[string]any, 0, len(runs))
		for _, r := range runs {
			out = append(out, map[string]any{
				"run_id":        r.ID,
				"task_id":       r.TaskID,
				"task_title":    r.TaskTitle,
				"template_id":   r.TemplateID,
				"template_name": r.TemplateName,
				"status":        r.Status,
				"current_stage": r.CurrentStage,
				"batch_id":      r.Contract.BatchID,
				"batch_title":   r.Contract.BatchTitle,
				"batch_mode":    r.Contract.BatchMode,
				"work_branch":   r.WorkBranch,
				"commit_sha":    shortSHA(r.CommitSHA),
				"diff_summary":  r.DiffSummary,
				"error_msg":     truncateRunes(r.ErrorMsg, 180),
				"created_at":    r.CreatedAt.Local().Format("2006-01-02 15:04"),
			})
		}
		return mustToolJSON(map[string]any{"count": len(out), "runs": out}), true

	case "get_auto_run_detail":
		run, cands, err := s.resolveBotAutoRun(ctx, store, args.str("run_id"))
		if err != nil {
			return toolErrJSON(err), true
		}
		if len(cands) > 0 {
			return runCandidatesJSON(args.str("run_id"), cands), true
		}
		detail, err := s.GetAutoRunDetail(ctx, run.ID)
		if err != nil {
			return toolErrJSON(err), true
		}
		includeLogs := args.bool("include_logs", false)
		stages := make([]map[string]any, 0, len(detail.Stages))
		for _, st := range detail.Stages {
			item := map[string]any{
				"seq":     st.Seq,
				"stage":   st.Stage,
				"status":  st.Status,
				"summary": truncateHeadTailRunes(st.Summary, 700, 500),
			}
			if includeLogs && st.OutputLog != "" {
				item["output_log_tail"] = tailRunes(st.OutputLog, 1600)
			}
			stages = append(stages, item)
		}
		repos := make([]map[string]any, 0, len(detail.Run.Contract.Repos))
		for _, rp := range detail.Run.Contract.Repos {
			repos = append(repos, map[string]any{
				"repo_name":      rp.RepoName,
				"base_branch":    rp.BaseBranch,
				"work_branch":    rp.WorkBranch,
				"work_branches":  rp.WorkBranches,
				"branch_results": rp.BranchResults,
				"commit_sha":     rp.CommitSHA,
				"diff_summary":   rp.DiffSummary,
			})
		}
		return mustToolJSON(map[string]any{
			"run_id":           detail.Run.ID,
			"task_id":          detail.Run.TaskID,
			"task_title":       detail.Run.TaskTitle,
			"template_id":      detail.Run.TemplateID,
			"template_name":    detail.Run.TemplateName,
			"runner_name":      detail.Run.RunnerName,
			"status":           detail.Run.Status,
			"current_stage":    detail.Run.CurrentStage,
			"batch_id":         detail.Run.Contract.BatchID,
			"batch_title":      detail.Run.Contract.BatchTitle,
			"batch_mode":       detail.Run.Contract.BatchMode,
			"work_branch":      detail.Run.WorkBranch,
			"commit_sha":       detail.Run.CommitSHA,
			"diff_summary":     detail.Run.DiffSummary,
			"worktree_path":    detail.Run.WorktreePath,
			"worktree_cleaned": detail.Run.WorktreeCleaned,
			"repos":            repos,
			"stages":           stages,
			"output_md":        truncateHeadTailRunes(detail.Run.OutputMD, 4500, 3500),
			"review_md":        truncateHeadTailRunes(detail.Run.ReviewMD, 1200, 800),
			"error_msg":        truncateRunes(detail.Run.ErrorMsg, 1000),
			"decisions":        detail.Decisions,
		}), true

	case "preflight_and_runner_health":
		action := strings.ToLower(args.str("action"))
		resolveRunner := func() (string, error) {
			if rid := args.str("runner_id"); rid != "" {
				return rid, nil
			}
			runners, err := s.ListAgentRunners(ctx)
			if err != nil {
				return "", err
			}
			for _, r := range runners {
				if r.Enabled {
					return r.ID, nil
				}
			}
			if len(runners) > 0 {
				return runners[0].ID, nil
			}
			return "", fmt.Errorf("当前未配置任何 Agent Runner")
		}
		switch action {
		case "check_runner":
			rid, err := resolveRunner()
			if err != nil {
				return toolErrJSON(err), true
			}
			res, err := s.CheckAgentRunnerHealth(ctx, rid, args.bool("probe_model", false))
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(res), true

		case "fix_runner":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			rid, err := resolveRunner()
			if err != nil {
				return toolErrJSON(err), true
			}
			fixAct := args.str("fix_action")
			if fixAct == "" {
				return toolErrJSON(fmt.Errorf("缺少 fix_action，请先调用 check_runner 获取可用修复项")), true
			}
			r, checkRes, err := s.FixAgentRunnerIssue(ctx, rid, fixAct)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "runner": r, "health_check": checkRes}), true

		case "preflight":
			repoPath := args.str("repo_path")
			if repoPath != "" && !strings.HasPrefix(repoPath, "/") {
				if wr, _, rerr := s.resolveBotWorkspaceRepo(ctx, "", repoPath); rerr == nil {
					repoPath = wr.RepoPath
				}
			}
			res, err := s.PreflightAutoRun(ctx, RunPreflightInput{
				RunnerID:      args.str("runner_id"),
				WorkspaceMode: args.str("workspace_mode"),
				RepoPath:      repoPath,
				Goal:          args.str("goal"),
			})
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(res), true

		case "list_pickup_rules":
			rules, err := s.ListAutoPickupRules(ctx)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"count": len(rules), "rules": rules}), true

		case "evaluate_pickup_rules":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			n, err := s.EvaluateAutoPickupRules(ctx, time.Now().UTC())
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "enqueued_count": n}), true

		default:
			return toolErrJSON(fmt.Errorf("不支持的 action %q", action)), true
		}

	case "enqueue_auto_run":
		// 提交自主执行需要同时满足写权限与 task_entry/all 职责，防止只读或巡检机器人触发代码改动任务。
		if !allowWrite || !botHasAnyRole(b, "task_entry", "all") {
			return toolErrJSON(fmt.Errorf("当前机器人未开启写入或 task_entry 权限，无法提交自主执行")), true
		}
		task, cands, err := s.resolveBotTask(ctx, store, args.str("task_id"), false)
		if err != nil {
			return toolErrJSON(err), true
		}
		if len(cands) > 0 {
			return taskCandidatesJSON(args.str("task_id"), cands), true
		}
		tpl := args.str("template_id")
		if tpl == "" {
			tpl = "feature"
		}
		schedMode := args.str("schedule_mode")
		if schedMode == "" {
			schedMode = "immediate"
		}
		wsID := args.str("workstation_id")
		repoPath := args.str("repo_path")
		if repoPath != "" && !strings.HasPrefix(repoPath, "/") {
			if wr, _, rerr := s.resolveBotWorkspaceRepo(ctx, wsID, repoPath); rerr == nil {
				repoPath = wr.RepoPath
				if wsID == "" {
					wsID = wr.WorkstationID
				}
			}
		}

		// Parse optional multi-repo targets
		var repoTargets []domain.RunRepoTarget
		if rawRepos, ok := args.raw["repos"].([]any); ok && len(rawRepos) > 0 {
			for _, entry := range rawRepos {
				m, ok := entry.(map[string]any)
				if !ok {
					continue
				}
				sub := botToolArgs{raw: m}
				rn := sub.str("repo_name")
				rp := sub.str("repo_path")
				bb := sub.str("base_branch")
				if rp == "" && rn != "" {
					if wr, _, rerr := s.resolveBotWorkspaceRepo(ctx, wsID, rn); rerr == nil {
						rn = wr.Name
						rp = wr.RepoPath
						if bb == "" {
							bb = wr.DefaultBranch
						}
					}
				}
				if rp != "" || rn != "" {
					repoTargets = append(repoTargets, domain.RunRepoTarget{
						RepoName:   rn,
						RepoPath:   rp,
						BaseBranch: bb,
					})
				}
			}
		}

		// Parse optional mounted issue keys (enriching title/web_url when possible)
		issueKeys := args.strSlice("issue_keys")
		issueRefs := make([]domain.RunIssueRef, 0, len(issueKeys))
		if len(issueKeys) > 0 {
			defaultConnID, _ := s.resolveDefaultConnectionID(ctx, store, "issue_tracker", "")
			for _, rawKey := range issueKeys {
				k := strings.ToUpper(strings.TrimSpace(rawKey))
				if k == "" {
					continue
				}
				ref := domain.RunIssueRef{ConnectionID: defaultConnID, Key: k}
				if det, derr := s.GetIssueDetail(ctx, defaultConnID, k); derr == nil {
					if det.Key != "" {
						ref.Key = det.Key
					}
					ref.Title = det.Title
					ref.WebURL = det.WebURL
				}
				issueRefs = append(issueRefs, ref)
			}
		}

		in := EnqueueAutoRunInput{
			TaskID:             task.ID,
			TemplateID:         tpl,
			RunnerID:           args.str("runner_id"),
			WorkstationID:      wsID,
			RepoPath:           repoPath,
			BaseBranch:         args.str("base_branch"),
			ScheduleMode:       schedMode,
			ScheduleWindow:     args.str("schedule_window"),
			ScheduledAt:        args.str("scheduled_at"),
			DeliveryPolicy:     args.str("delivery_policy"),
			Goal:               args.str("goal"),
			AcceptanceCriteria: args.str("acceptance_criteria"),
			AllowedPaths:       args.strSlice("allowed_paths"),
			ForbiddenPaths:     args.strSlice("forbidden_paths"),
			VerifyCommands:     args.strSlice("verify_commands"),
			ReproduceCommand:   args.str("reproduce_command"),
			Contract: domain.RunContract{
				BatchTitle:  args.str("batch_title"),
				BatchMode:   args.str("batch_mode"),
				Description: args.str("description"),
				Repos:       repoTargets,
				IssueRefs:   issueRefs,
			},
		}

		splitByIssue := args.bool("split_by_issue", len(issueRefs) > 1)
		if splitByIssue && len(issueRefs) > 1 {
			batchID, details, err := s.EnqueueAutoRunBatch(ctx, in)
			if err != nil {
				return toolErrJSON(err), true
			}
			runs := make([]map[string]any, 0, len(details))
			for _, d := range details {
				runs = append(runs, map[string]any{
					"run_id": d.Run.ID,
					"status": d.Run.Status,
					"goal":   d.Run.Contract.Goal,
				})
			}
			mode := details[0].Run.Contract.BatchMode
			return mustToolJSON(map[string]any{
				"ok":         true,
				"batch_id":   batchID,
				"batch_mode": mode,
				"count":      len(runs),
				"runs":       runs,
			}), true
		}

		detail, err := s.EnqueueAutoRun(ctx, in)
		if err != nil {
			return toolErrJSON(err), true
		}
		return mustToolJSON(map[string]any{
			"ok":            true,
			"run_id":        detail.Run.ID,
			"task_title":    task.Title,
			"template_id":   detail.Run.TemplateID,
			"status":        detail.Run.Status,
			"schedule_mode": detail.Run.ScheduleMode,
			"repo_count":    len(detail.Run.Contract.Repos),
		}), true

	case "update_auto_run":
		if !allowWrite {
			return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
		}
		run, cands, err := s.resolveBotAutoRun(ctx, store, args.str("run_id"))
		if err != nil {
			return toolErrJSON(err), true
		}
		if len(cands) > 0 {
			return runCandidatesJSON(args.str("run_id"), cands), true
		}
		in := EnqueueAutoRunInput{
			TaskID:             run.TaskID,
			TemplateID:         firstNonEmpty(args.str("template_id"), run.TemplateID),
			RunnerID:           firstNonEmpty(args.str("runner_id"), run.RunnerID),
			ExecutionMode:      run.ExecutionMode,
			WorkstationID:      run.WorkstationID,
			RepoPath:           run.RepoPath,
			BaseBranch:         firstNonEmpty(args.str("base_branch"), run.BaseBranch),
			ScheduleMode:       firstNonEmpty(args.str("schedule_mode"), run.ScheduleMode),
			ScheduleWindow:     firstNonEmpty(args.str("schedule_window"), run.ScheduleWindow),
			ScheduledAt:        args.str("scheduled_at"),
			DeliveryPolicy:     run.DeliveryPolicy,
			Goal:               firstNonEmpty(args.str("goal"), run.Contract.Goal),
			AcceptanceCriteria: firstNonEmpty(args.str("acceptance_criteria"), run.Contract.AcceptanceCriteria),
			Contract:           run.Contract,
		}
		if args.has("description") {
			in.Contract.Description = args.str("description")
		}
		updated, err := s.UpdateAutoRun(ctx, run.ID, in)
		if err != nil {
			return toolErrJSON(err), true
		}
		return mustToolJSON(map[string]any{
			"ok":            true,
			"run_id":        updated.Run.ID,
			"status":        updated.Run.Status,
			"template_id":   updated.Run.TemplateID,
			"base_branch":   updated.Run.BaseBranch,
			"schedule_mode": updated.Run.ScheduleMode,
		}), true

	case "start_auto_run":
		if !allowWrite {
			return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
		}
		run, cands, err := s.resolveBotAutoRun(ctx, store, args.str("run_id"))
		if err != nil {
			return toolErrJSON(err), true
		}
		if len(cands) > 0 {
			return runCandidatesJSON(args.str("run_id"), cands), true
		}
		detail, err := s.ExecuteAutoRunNow(ctx, run.ID)
		if err != nil {
			return toolErrJSON(err), true
		}
		return mustToolJSON(map[string]any{
			"ok":     true,
			"run_id": detail.Run.ID,
			"status": detail.Run.Status,
		}), true

	case "cancel_auto_run":
		if !allowWrite {
			return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
		}
		if batchID := args.str("batch_id"); batchID != "" {
			allRuns, err := store.ListAutoRuns(ctx, "", "", 200)
			if err != nil {
				return toolErrJSON(err), true
			}
			var runs []domain.AutoRun
			for _, r := range allRuns {
				if strings.TrimSpace(r.Contract.BatchID) == batchID {
					runs = append(runs, r)
				}
			}
			if len(runs) == 0 {
				return toolErrJSON(fmt.Errorf("未找到批次 %s 下的运行记录", batchID)), true
			}
			activeCount := 0
			batchTitle := runs[0].Contract.BatchTitle
			if batchTitle == "" {
				batchTitle = runs[0].TaskTitle
			}
			for _, r := range runs {
				if r.Status == "queued" {
					activeCount++
				}
			}
			previewMD := fmt.Sprintf("**高风险操作待确认：取消整批自主执行**\n- 批次：**%s**（BatchID: `%s`）\n- 影响范围：共 %d 条子运行，其中 %d 条排队中运行将被取消（运行中/已完成记录不受影响）",
				batchTitle, batchID, len(runs), activeCount)
			act, err := s.stageBotPendingAction(ctx, b, sender, "cancel_auto_run_batch", "取消批次「"+batchTitle+"」("+batchID+")", cancelAutoRunBatchActionPayload{
				BatchID:     batchID,
				BatchTitle:  batchTitle,
				ActiveCount: activeCount,
			}, previewMD)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(formatPendingActionPreview(act)), true
		}
		run, cands, err := s.resolveBotAutoRun(ctx, store, args.str("run_id"))
		if err != nil {
			return toolErrJSON(err), true
		}
		if len(cands) > 0 {
			return runCandidatesJSON(args.str("run_id"), cands), true
		}
		previewMD := fmt.Sprintf("**高风险操作待确认：取消自主执行**\n- RunID：`%s`\n- 任务：**%s**（模板：`%s`）\n- 当前状态：`%s`（当前阶段：%s）",
			run.ID, run.TaskTitle, run.TemplateID, run.Status, run.CurrentStage)
		act, err := s.stageBotPendingAction(ctx, b, sender, "cancel_auto_run", "取消运行 "+run.ID+"（"+run.TaskTitle+"）", cancelAutoRunActionPayload{
			RunID:     run.ID,
			TaskTitle: run.TaskTitle,
			Status:    run.Status,
		}, previewMD)
		if err != nil {
			return toolErrJSON(err), true
		}
		return mustToolJSON(formatPendingActionPreview(act)), true

	case "cleanup_run_worktree":
		if !allowWrite {
			return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
		}
		run, cands, err := s.resolveBotAutoRun(ctx, store, args.str("run_id"))
		if err != nil {
			return toolErrJSON(err), true
		}
		if len(cands) > 0 {
			return runCandidatesJSON(args.str("run_id"), cands), true
		}
		previewMD := fmt.Sprintf("**高风险操作待确认：清理 Worktree 工作区现场**\n- RunID：`%s`（任务：**%s** · 状态：`%s`）\n- 清理路径：`%s`\n- 隔离分支：`%s`（清理后本地 Worktree 目录将被删除）",
			run.ID, run.TaskTitle, run.Status, run.WorktreePath, run.WorkBranch)
		act, err := s.stageBotPendingAction(ctx, b, sender, "cleanup_run_worktree", "清理 Worktree "+run.ID, cleanupWorktreeActionPayload{
			RunID:        run.ID,
			TaskTitle:    run.TaskTitle,
			WorktreePath: run.WorktreePath,
		}, previewMD)
		if err != nil {
			return toolErrJSON(err), true
		}
		return mustToolJSON(formatPendingActionPreview(act)), true

	default:
		return "", false
	}
}

func tailRunes(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max {
		return string(r)
	}
	return "…" + string(r[len(r)-max:])
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return strings.TrimSpace(b)
}
