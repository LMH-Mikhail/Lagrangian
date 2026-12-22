// 文件职责：装配并执行机器人对话中的工作站、代码仓库浏览、远端分支检索及分支操作 Tool Calling 工具。
// 关键不变量：纯远端 fetch 不改动本地工作区允许直接执行；涉及切分支/建分支等本地工作区变更的操作必须先生成预览并走 C# 两阶段确认。

package core

import (
	"context"
	"fmt"
	"strings"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

// buildBotRepoTools 按代码托管接入状态与写入权限动态装配仓库与分支相关工具定义。
func buildBotRepoTools(hasCodeHost, allowWrite bool) []components.ToolDefinition {
	tools := []components.ToolDefinition{
		{
			Name:        "list_workstations",
			Description: "查询所有已注册工作站节点（本机与远端 Mac/Linux 节点）的在线状态、主机名与最近同步时间。",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
		},
		{
			Name:        "list_repos",
			Description: "查询工作站本地代码仓库与远端镜像仓库列表，返回当前分支、默认基线分支、脏工作区状态、本地分支列表与远端项目路径。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workstation_id": map[string]any{"type": "string", "description": "可选工作站 ID 筛选"},
					"search":         map[string]any{"type": "string", "description": "可选仓库名、路径或远端项目关键词"},
					"dirty_only":     map[string]any{"type": "boolean", "description": "是否仅返回存在未提交改动的脏仓库，默认 false"},
				},
			},
		},
		{
			Name:        "list_repo_sources",
			Description: "只读查询所有已配置的代码仓库源列表（本机工作区源或远端托管源）。",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
		},
		{
			Name:        "list_branch_actions",
			Description: "查询最近的分支操作（fetch / 切分支 / 建分支）执行记录与状态。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"workstation_id": map[string]any{"type": "string", "description": "可选工作站 ID"},
					"limit":          map[string]any{"type": "integer", "description": "返回条数上限，默认 15"},
				},
			},
		},
		{
			Name:        "browse_repo_code",
			Description: "只读浏览代码仓库的目录结构（action=tree）或读取指定分支上的源码文件内容（action=read_file）。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":         map[string]any{"type": "string", "enum": []string{"tree", "read_file"}, "description": "tree 查目录 / read_file 读源码"},
					"repo":           map[string]any{"type": "string", "description": "仓库 ID、名称或路径"},
					"workstation_id": map[string]any{"type": "string", "description": "可选工作站 ID"},
					"ref":            map[string]any{"type": "string", "description": "可选分支名/Tag/SHA（留空默认当前或主分支）"},
					"path":           map[string]any{"type": "string", "description": "仓库内相对目录或文件路径（tree 留空表示根目录）"},
					"start_line":     map[string]any{"type": "integer", "description": "read_file 可选起始行号（1-based）"},
					"end_line":       map[string]any{"type": "integer", "description": "read_file 可选结束行号"},
				},
				"required": []string{"action", "repo"},
			},
		},
	}

	if hasCodeHost {
		tools = append(tools, components.ToolDefinition{
			Name:        "query_codehost_branches",
			Description: "在已接入的代码托管平台（GitLab / GitHub）模糊搜索指定仓库的远端分支列表。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"project":       map[string]any{"type": "string", "description": "远端仓库路径（如 group/repo）或仓库名"},
					"search":        map[string]any{"type": "string", "description": "可选分支名模糊关键词"},
					"limit":         map[string]any{"type": "integer", "description": "可选最大返回条数"},
					"connection_id": map[string]any{"type": "string", "description": "可选代码托管连接 ID，留空自动选用默认启用连接"},
				},
				"required": []string{"project"},
			},
		})
	}

	if !allowWrite {
		return tools
	}

	tools = append(tools,
		components.ToolDefinition{
			Name:        "sync_repos",
			Description: "同步仓库列表：刷新指定远端仓库源（action=sync_source）或扫描本机工作区目录（action=scan_local）。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":         map[string]any{"type": "string", "enum": []string{"sync_source", "scan_local"}, "description": "sync_source 同步远端源 / scan_local 扫描本机仓库"},
					"source_id":      map[string]any{"type": "string", "description": "sync_source 时的仓库源 ID（留空则同步全部已启用源）"},
					"workstation_id": map[string]any{"type": "string", "description": "scan_local 时的工作站 ID（留空默认本机）"},
					"roots":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "scan_local 时可选扫描根目录列表"},
				},
				"required": []string{"action"},
			},
		},
		components.ToolDefinition{
			Name:        "set_project_default_branch",
			Description: "设置或清除某个代码项目的默认基线分支（传空字符串 default_branch 则恢复自动推断）。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"project_name":   map[string]any{"type": "string", "description": "仓库/项目名称"},
					"default_branch": map[string]any{"type": "string", "description": "默认基线分支名（传空字符串清除手动配置）"},
				},
				"required": []string{"project_name"},
			},
		},
		components.ToolDefinition{
			Name:        "preview_branch_action",
			Description: "执行或预览仓库分支操作：operation=fetch 刷新远端分支将直接执行；operation=switch_existing / create_branch / prepare_task 属于【高风险·需二次确认】，会先返回预览与确认编号 C#，待用户确认后再真正切换/创建分支。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":           map[string]any{"type": "string", "description": "仓库名称、远端项目路径或本地路径"},
					"workstation_id": map[string]any{"type": "string", "description": "可选工作站 ID"},
					"operation":      map[string]any{"type": "string", "enum": []string{"fetch", "switch_existing", "create_branch", "prepare_task"}, "description": "分支操作类型"},
					"target_branch":  map[string]any{"type": "string", "description": "目标分支名（switch_existing / create_branch / prepare_task 必填）"},
					"base_ref":       map[string]any{"type": "string", "description": "create_branch 时的基线分支/引用（可选）"},
					"push_remote":    map[string]any{"type": "boolean", "description": "创建分支后是否推送远端，默认 false"},
					"task_id":        map[string]any{"type": "string", "description": "可选关联任务 ID（prepare_task 或同步绑定任务时传入）"},
				},
				"required": []string{"repo", "operation"},
			},
		},
	)

	return tools
}

// executeBotRepoTool 分发执行工作站、代码仓库与分支操作工具，严格复用工作区消歧与二次确认机制。
func (s *Service) executeBotRepoTool(
	ctx context.Context,
	store *storage.Store,
	b domain.BotInstance,
	sender string,
	allowWrite bool,
	name string,
	args botToolArgs,
) (string, bool) {
	switch name {
	case "list_workstations":
		ws, err := s.ListWorkstations(ctx)
		if err != nil {
			return toolErrJSON(err), true
		}
		return mustToolJSON(map[string]any{"count": len(ws), "workstations": ws}), true

	case "list_repos":
		repos, err := s.ListWorkspaceRepos(ctx, storage.WorkspaceRepoFilter{
			WorkstationID: args.str("workstation_id"),
			Query:         args.str("search"),
			DirtyOnly:     args.bool("dirty_only", false),
		})
		if err != nil {
			return toolErrJSON(err), true
		}
		if len(repos) > 30 {
			repos = repos[:30]
		}
		out := make([]map[string]any, 0, len(repos))
		for _, r := range repos {
			localBranches := r.LocalBranches
			if len(localBranches) > 10 {
				localBranches = localBranches[:10]
			}
			out = append(out, map[string]any{
				"workstation_id":        r.WorkstationID,
				"source_mode":           r.SourceMode,
				"name":                  r.Name,
				"repo_path":             r.RepoPath,
				"rel_path":              r.RelPath,
				"branch":                r.Branch,
				"default_branch":        r.DefaultBranch,
				"default_branch_source": r.DefaultBranchSource,
				"dirty":                 r.Dirty,
				"changed_files":         r.Staged + r.Modified + r.Untracked,
				"local_branches":        localBranches,
			})
		}
		return mustToolJSON(map[string]any{"count": len(out), "repos": out}), true

	case "list_repo_sources":
		srcs, err := s.ListRepoSources(ctx)
		if err != nil {
			return toolErrJSON(err), true
		}
		return mustToolJSON(map[string]any{"count": len(srcs), "sources": srcs}), true

	case "list_branch_actions":
		limit := args.int("limit", 15)
		if limit <= 0 || limit > 40 {
			limit = 15
		}
		jobs, err := s.ListBranchActionJobs(ctx, args.str("workstation_id"), limit)
		if err != nil {
			return toolErrJSON(err), true
		}
		return mustToolJSON(map[string]any{"count": len(jobs), "actions": jobs}), true

	case "browse_repo_code":
		repoHint := args.str("repo")
		wsID := args.str("workstation_id")
		var repoID string
		repos, _ := s.ListWorkspaceRepos(ctx, storage.WorkspaceRepoFilter{WorkstationID: wsID})
		for _, r := range repos {
			if r.ID == repoHint {
				repoID = r.ID
				break
			}
		}
		if repoID == "" {
			wr, cands, err := s.resolveBotWorkspaceRepo(ctx, wsID, repoHint)
			if err != nil {
				return toolErrJSON(err), true
			}
			if len(cands) > 0 {
				return repoCandidatesJSON(repoHint, cands), true
			}
			repoID = wr.ID
		}
		action := strings.ToLower(args.str("action"))
		switch action {
		case "tree":
			res, err := s.ListRepoTree(ctx, repoID, args.str("ref"), args.str("path"))
			if err != nil {
				return toolErrJSON(err), true
			}
			if len(res.Entries) > 60 {
				res.Entries = res.Entries[:60]
			}
			return mustToolJSON(res), true
		case "read_file":
			res, err := s.ReadRepoFile(ctx, repoID, args.str("ref"), args.str("path"), 128*1024)
			if err != nil {
				return toolErrJSON(err), true
			}
			if res.IsImage || res.IsBinary {
				return mustToolJSON(map[string]any{
					"repo_name": res.RepoName,
					"ref":       res.Ref,
					"path":      res.Path,
					"mime_type": res.MimeType,
					"is_image":  res.IsImage,
					"is_binary": res.IsBinary,
					"size":      res.SizeBytes,
					"note":      "二进制或图片文件不支持纯文本展示",
				}), true
			}
			content := res.Content
			startLine := args.int("start_line", 0)
			endLine := args.int("end_line", 0)
			if startLine > 0 || endLine > 0 {
				lines := strings.Split(content, "\n")
				if startLine <= 0 {
					startLine = 1
				}
				if endLine <= 0 || endLine > len(lines) {
					endLine = len(lines)
				}
				if startLine <= len(lines) && startLine <= endLine {
					content = strings.Join(lines[startLine-1:endLine], "\n")
				}
			}
			return mustToolJSON(map[string]any{
				"repo_name":   res.RepoName,
				"ref":         res.Ref,
				"path":        res.Path,
				"total_lines": res.TotalLines,
				"truncated":   res.Truncated || len([]rune(content)) > 3500,
				"content":     truncateRunes(content, 3500),
			}), true
		default:
			return toolErrJSON(fmt.Errorf("不支持的 browse_repo_code action %q", action)), true
		}

	case "query_codehost_branches":
		project := args.str("project")
		if project == "" {
			return toolErrJSON(fmt.Errorf("project 不能为空")), true
		}
		// 若用户输入短仓库名而非完整 group/repo 路径，自动从已同步工作区仓库补全 RelPath 以适配代码托管 API。
		if !strings.Contains(project, "/") {
			if wr, _, rerr := s.resolveBotWorkspaceRepo(ctx, "", project); rerr == nil && strings.Contains(wr.RelPath, "/") {
				project = wr.RelPath
			}
		}
		connID, err := s.resolveDefaultConnectionID(ctx, store, "code_host", args.str("connection_id"))
		if err != nil {
			return toolErrJSON(err), true
		}
		branches, err := s.CodeHostBranches(ctx, connID, project, args.str("search"), args.int("limit", 0))
		if err != nil {
			return toolErrJSON(err), true
		}
		total := len(branches)
		if len(branches) > 50 {
			branches = branches[:50]
		}
		return mustToolJSON(map[string]any{
			"project":  project,
			"total":    total,
			"returned": len(branches),
			"branches": branches,
		}), true

	case "sync_repos":
		if !allowWrite {
			return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
		}
		action := strings.ToLower(args.str("action"))
		switch action {
		case "sync_source":
			sid := args.str("source_id")
			if sid != "" {
				res, err := s.SyncRepoSource(ctx, sid)
				if err != nil {
					return toolErrJSON(err), true
				}
				return mustToolJSON(map[string]any{"ok": true, "result": res}), true
			}
			srcs, err := s.ListRepoSources(ctx)
			if err != nil {
				return toolErrJSON(err), true
			}
			results := make([]any, 0, len(srcs))
			errs := make([]string, 0)
			for _, src := range srcs {
				if !src.Enabled {
					continue
				}
				r, serr := s.SyncRepoSource(ctx, src.ID)
				if serr != nil {
					errs = append(errs, fmt.Sprintf("%s: %v", src.Name, serr))
					continue
				}
				results = append(results, r)
			}
			return mustToolJSON(map[string]any{"ok": len(errs) == 0, "synced": results, "errors": errs}), true

		case "scan_local":
			res, err := s.ScanLocalWorkspaceRepos(ctx, ScanLocalWorkspaceInput{
				WorkstationID: args.str("workstation_id"),
				Roots:         args.strSlice("roots"),
			})
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "result": res}), true

		default:
			return toolErrJSON(fmt.Errorf("不支持的 action %q，仅支持 sync_source / scan_local", action)), true
		}

	case "set_project_default_branch":
		if !allowWrite {
			return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
		}
		ps, err := s.SetProjectDefaultBranch(ctx, args.str("project_name"), args.str("default_branch"))
		if err != nil {
			return toolErrJSON(err), true
		}
		return mustToolJSON(map[string]any{"ok": true, "project_setting": ps}), true

	case "preview_branch_action":
		if !allowWrite {
			return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
		}
		repoHint := args.str("repo")
		wsID := args.str("workstation_id")
		wr, cands, err := s.resolveBotWorkspaceRepo(ctx, wsID, repoHint)
		if err != nil {
			return toolErrJSON(err), true
		}
		if len(cands) > 0 {
			return repoCandidatesJSON(repoHint, cands), true
		}
		op := strings.ToLower(args.str("operation"))
		taskID := args.str("task_id")
		if taskID != "" {
			if t, tcands, terr := s.resolveBotTask(ctx, store, taskID, true); terr == nil && len(tcands) == 0 {
				taskID = t.ID
			}
		}
		job, err := s.PreviewBranchAction(ctx, PreviewBranchActionInput{
			WorkstationID: wr.WorkstationID,
			RepoPath:      wr.RepoPath,
			Operation:     op,
			TargetBranch:  args.str("target_branch"),
			BaseRef:       args.str("base_ref"),
			PushRemote:    args.bool("push_remote", false),
			TaskID:        taskID,
		})
		if err != nil {
			return toolErrJSON(err), true
		}

		// fetch 仅刷新远端引用不修改本地工作区文件，可直接执行；其余切/建分支操作强制走 C# 二次确认。
		if op == "fetch" {
			execJob, execErr := s.ExecuteBranchAction(ctx, job.ID)
			if execErr != nil {
				return toolErrJSON(execErr), true
			}
			return mustToolJSON(map[string]any{
				"ok":         execJob.Status != "failed",
				"job_id":     execJob.ID,
				"repo_name":  wr.Name,
				"operation":  op,
				"status":     execJob.Status,
				"output":     truncateRunes(execJob.Output, 500),
				"error_msg":  execJob.ErrorMsg,
			}), true
		}

		dirtyText := "干净"
		changedCount := wr.Staged + wr.Modified + wr.Untracked
		if wr.Dirty {
			dirtyText = fmt.Sprintf("存在 %d 个未提交改动文件", changedCount)
		}
		cmdSummary := strings.Join(job.Commands, " && ")
		previewMD := fmt.Sprintf("**高风险操作待确认：仓库分支变更（`%s`）**\n- 仓库：**%s**（工作站：`%s`）\n- 路径：`%s`\n- 当前分支：`%s`（工作区：%s）\n- 目标分支：`%s`（基线：%s）\n- 计划命令：`%s`\n- 说明：%s",
			op, wr.Name, wr.WorkstationID, wr.RepoPath, wr.Branch, dirtyText, job.Params.TargetBranch, firstNonEmpty(job.Params.BaseRef, wr.DefaultBranch), cmdSummary, job.Description)
		act, err := s.stageBotPendingAction(ctx, b, sender, "branch_action", fmt.Sprintf("%s %s -> %s", op, wr.Name, job.Params.TargetBranch), branchActionConfirmPayload{
			JobID:         job.ID,
			WorkstationID: wr.WorkstationID,
			RepoName:      wr.Name,
			RepoPath:      wr.RepoPath,
			Operation:     op,
			TargetBranch:  job.Params.TargetBranch,
			BaseRef:       job.Params.BaseRef,
		}, previewMD)
		if err != nil {
			return toolErrJSON(err), true
		}
		return mustToolJSON(formatPendingActionPreview(act)), true

	default:
		return "", false
	}
}
