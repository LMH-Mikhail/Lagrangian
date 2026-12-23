// 文件职责：装配并执行机器人对话中的任务更新/删除、进展删除、仓库绑定、提交核对与外部工单/MR 关联工具。
// 关键不变量：写操作受 allowWrite 门控；不可逆删除操作（delete_task / delete_task_progress）必须生成预览并走 C# 两阶段确认，
// 关联实体命中多条时返回消歧候选，不静默操作首个结果。

package core

import (
	"context"
	"fmt"
	"strings"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

// buildBotTaskAndIssueTools 按外部工单/代码托管连接启用状态与写权限动态装配任务及工单工具定义。
func buildBotTaskAndIssueTools(hasIssueTracker, hasCodeHost, allowWrite bool) []components.ToolDefinition {
	tools := make([]components.ToolDefinition, 0, 10)

	if hasIssueTracker {
		tools = append(tools,
			components.ToolDefinition{
				Name:        "get_issue_detail",
				Description: "读取单条外部工单（如 Jira）的完整详情，包括描述正文、状态、指派人、最新评论与附件列表。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"issue_key_or_url": map[string]any{"type": "string", "description": "工单 Key（如 PROJ-123）或完整 URL"},
						"connection_id":    map[string]any{"type": "string", "description": "可选外部连接 ID，留空自动匹配"},
					},
					"required": []string{"issue_key_or_url"},
				},
			},
			components.ToolDefinition{
				Name:        "list_issue_followups",
				Description: "查询外部工单的本地跟进状态记录（可按跟进状态过滤，如 active / paused / pending_retest / verified）。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"local_state":   map[string]any{"type": "string", "description": "可选状态过滤：active / paused / pending_retest / verified"},
						"connection_id": map[string]any{"type": "string", "description": "可选连接 ID"},
					},
				},
			},
		)
	}

	if hasCodeHost {
		tools = append(tools, components.ToolDefinition{
			Name:        "query_remote_commits",
			Description: "查询代码托管平台（GitLab / GitHub）指定仓库与分支上的远端提交记录。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"project":       map[string]any{"type": "string", "description": "远端仓库路径（如 group/repo）"},
					"branch":        map[string]any{"type": "string", "description": "分支名"},
					"connection_id": map[string]any{"type": "string", "description": "可选代码托管连接 ID，留空默认第一个已启用连接"},
				},
				"required": []string{"project", "branch"},
			},
		})
	}

	if !allowWrite {
		return tools
	}

	tools = append(tools,
		components.ToolDefinition{
			Name:        "update_task",
			Description: "更新任务台账中的任务属性（标题、描述、状态、优先级、阻塞项、下一步行动、标签、截止日期、归档/取消归档）。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id":          map[string]any{"type": "string", "description": "任务 ID 或标题关键词"},
					"title":            map[string]any{"type": "string", "description": "新标题（可选）"},
					"description":      map[string]any{"type": "string", "description": "新描述（可选）"},
					"status":           map[string]any{"type": "string", "description": "新状态（如 in_progress / blocked / ready / done）"},
					"priority":         map[string]any{"type": "string", "description": "新优先级（low / medium / high / urgent）"},
					"next_action":      map[string]any{"type": "string", "description": "下一步行动（传空字符串可清空）"},
					"blocker":          map[string]any{"type": "string", "description": "阻塞说明（传空字符串可清除阻塞）"},
					"resume_condition": map[string]any{"type": "string", "description": "恢复条件（可选）"},
					"tags":             map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "标签列表（可选）"},
					"due_date":         map[string]any{"type": "string", "description": "截止日期（如 2026-12-31）"},
					"archived":         map[string]any{"type": "boolean", "description": "是否归档"},
				},
				"required": []string{"task_id"},
			},
		},
		components.ToolDefinition{
			Name:        "delete_task",
			Description: "【高风险·需二次确认】发起删除任务预览并生成确认编号 C#，用户确认后才会真正删除该任务。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{"type": "string", "description": "任务 ID 或标题关键词"},
				},
				"required": []string{"task_id"},
			},
		},
		components.ToolDefinition{
			Name:        "delete_task_progress",
			Description: "【高风险·需二次确认】发起删除某条工作进展记录的预览并生成确认编号 C#，用户确认后才会真正删除。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id":     map[string]any{"type": "string", "description": "任务 ID 或标题关键词"},
					"progress_id": map[string]any{"type": "string", "description": "工作进展记录 ID（可通过 get_task_detail 获取）"},
				},
				"required": []string{"task_id", "progress_id"},
			},
		},
		components.ToolDefinition{
			Name:        "manage_task_repo",
			Description: "为任务绑定或解绑代码仓库与分支（action=bind 或 unbind）。绑定时若未传本地路径，会自动按仓库名匹配工作区信息。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":         map[string]any{"type": "string", "enum": []string{"bind", "unbind"}, "description": "bind 绑定分支 / unbind 解绑分支"},
					"task_id":        map[string]any{"type": "string", "description": "任务 ID 或标题关键词"},
					"repo_name":      map[string]any{"type": "string", "description": "仓库名或远端项目路径（bind 时必填，unbind 可用于辅助匹配）"},
					"branch_name":    map[string]any{"type": "string", "description": "分支名（bind 时必填，unbind 可用于辅助匹配）"},
					"repo_path":      map[string]any{"type": "string", "description": "可选本地仓库路径"},
					"workstation_id": map[string]any{"type": "string", "description": "可选工作站 ID"},
					"remote_url":     map[string]any{"type": "string", "description": "可选远端仓库 URL"},
					"binding_id":     map[string]any{"type": "string", "description": "unbind 时可传绑定 ID（或传 repo_name + branch_name 自动定位）"},
				},
				"required": []string{"action", "task_id"},
			},
		},
		components.ToolDefinition{
			Name:        "task_commits",
			Description: "管理任务关联的 Git 提交记录：扫描候选提交（candidates）、绑定提交（bind）、解绑提交（unbind）、执行 Rebase 核对（reconcile）。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":       map[string]any{"type": "string", "enum": []string{"candidates", "bind", "unbind", "reconcile"}, "description": "操作类型"},
					"task_id":      map[string]any{"type": "string", "description": "任务 ID 或标题关键词"},
					"limit":        map[string]any{"type": "integer", "description": "candidates 返回条数上限，默认 20"},
					"repo_name":    map[string]any{"type": "string", "description": "bind 单条提交时的仓库名"},
					"branch_name":  map[string]any{"type": "string", "description": "bind 单条提交时的分支名"},
					"sha":          map[string]any{"type": "string", "description": "bind 单条提交时的 Commit SHA"},
					"title":        map[string]any{"type": "string", "description": "可选提交标题"},
					"author":       map[string]any{"type": "string", "description": "可选提交作者"},
					"commits":      map[string]any{"type": "array", "items": map[string]any{"type": "object"}, "description": "bind 批量提交列表（每项含 repo_name/branch_name/sha/title/author）"},
					"commit_id":    map[string]any{"type": "string", "description": "unbind 时的提交关联 ID（或传 sha 自动匹配）"},
				},
				"required": []string{"action", "task_id"},
			},
		},
		components.ToolDefinition{
			Name:        "manage_task_remote_link",
			Description: "管理任务关联的外部工单与 MR/PR：手动绑定（link）、解绑（unlink）、一键同步所有外部工单状态并自动发现分支关联 MR（sync）。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":        map[string]any{"type": "string", "enum": []string{"link", "unlink", "sync"}, "description": "link 绑定 / unlink 解绑 / sync 同步状态与发现分支 MR"},
					"task_id":       map[string]any{"type": "string", "description": "任务 ID 或标题关键词"},
					"remote_kind":   map[string]any{"type": "string", "enum": []string{"issue", "merge_request", "wiki_page"}, "description": "link 时必填：issue、merge_request 或 wiki_page"},
					"remote_key":    map[string]any{"type": "string", "description": "外部标识（如工单 PROJ-123 或 MR group/repo!42）；unlink 时也可按此匹配"},
					"title":         map[string]any{"type": "string", "description": "可选标题，留空时自动从外部系统拉取"},
					"remote_state":  map[string]any{"type": "string", "description": "可选远端状态，留空时自动拉取"},
					"web_url":       map[string]any{"type": "string", "description": "可选外部链接 URL"},
					"connection_id": map[string]any{"type": "string", "description": "可选外部连接 ID，留空自动选用默认启用连接"},
					"link_id":       map[string]any{"type": "string", "description": "unlink 时的关联记录 ID"},
					"discover_mrs":  map[string]any{"type": "boolean", "description": "sync 时是否同时按任务已绑分支自动发现 MR，默认 true"},
				},
				"required": []string{"action", "task_id"},
			},
		},
	)

	return tools
}

// executeBotTaskAndIssueTool 分发执行任务属性维护、提交关联、外部工单详情与远端链接同步工具。
func (s *Service) executeBotTaskAndIssueTool(
	ctx context.Context,
	store *storage.Store,
	b domain.BotInstance,
	sender string,
	allowWrite bool,
	name string,
	args botToolArgs,
) (string, bool) {
	switch name {
	case "get_issue_detail":
		keyOrURL := args.str("issue_key_or_url")
		if keyOrURL == "" {
			return toolErrJSON(fmt.Errorf("缺少 issue_key_or_url")), true
		}
		detail, err := s.GetIssueDetail(ctx, args.str("connection_id"), keyOrURL)
		if err != nil {
			return toolErrJSON(err), true
		}
		comments := make([]map[string]any, 0, min(len(detail.Comments), 12))
		startIdx := 0
		if len(detail.Comments) > 12 {
			startIdx = len(detail.Comments) - 12
		}
		for i := len(detail.Comments) - 1; i >= startIdx; i-- {
			c := detail.Comments[i]
			comments = append(comments, map[string]any{
				"author":     c.Author,
				"created_at": c.CreatedAt,
				"body":       truncateHeadTailRunes(c.Body, 800, 400),
			})
		}
		atts := make([]map[string]any, 0, len(detail.Attachments))
		for i, a := range detail.Attachments {
			if i >= 10 {
				break
			}
			atts = append(atts, map[string]any{
				"filename":   a.Filename,
				"mime_type":  a.MimeType,
				"size_bytes": a.SizeBytes,
			})
		}
		return mustToolJSON(map[string]any{
			"key":         detail.Key,
			"title":       detail.Title,
			"status":      detail.Status,
			"priority":    detail.Priority,
			"assignee":    detail.Assignee,
			"reporter":    detail.Reporter,
			"web_url":     detail.WebURL,
			"description": truncateRunes(detail.Description, 2000),
			"comments":    comments,
			"attachments": atts,
		}), true

	case "list_issue_followups":
		list, err := s.ListIssueFollowups(ctx, args.str("connection_id"), args.str("local_state"))
		if err != nil {
			return toolErrJSON(err), true
		}
		if len(list) > 50 {
			list = list[:50]
		}
		return mustToolJSON(map[string]any{"count": len(list), "followups": list}), true

	case "query_remote_commits":
		project := args.str("project")
		branch := args.str("branch")
		if project == "" || branch == "" {
			return toolErrJSON(fmt.Errorf("project 与 branch 不能为空")), true
		}
		connID, err := s.resolveDefaultConnectionID(ctx, store, "code_host", args.str("connection_id"))
		if err != nil {
			return toolErrJSON(err), true
		}
		commits, err := s.CodeHostRemoteCommits(ctx, connID, project, branch)
		if err != nil {
			return toolErrJSON(err), true
		}
		if len(commits) > 25 {
			commits = commits[:25]
		}
		return mustToolJSON(map[string]any{"count": len(commits), "commits": commits}), true

	case "update_task":
		if !allowWrite {
			return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
		}
		task, cands, err := s.resolveBotTask(ctx, store, args.str("task_id"), true)
		if err != nil {
			return toolErrJSON(err), true
		}
		if len(cands) > 0 {
			return taskCandidatesJSON(args.str("task_id"), cands), true
		}
		in := UpdateTaskInput{
			Title:           args.optStrPtr("title"),
			Description:     args.optStrPtr("description"),
			Status:          args.optStrPtr("status"),
			Priority:        args.optStrPtr("priority"),
			NextAction:      args.optStrPtr("next_action"),
			Blocker:         args.optStrPtr("blocker"),
			ResumeCondition: args.optStrPtr("resume_condition"),
			DueDate:         args.optStrPtr("due_date"),
			Archived:        args.optBoolPtr("archived"),
		}
		if args.has("tags") {
			tags := args.strSlice("tags")
			in.Tags = &tags
		}
		updated, err := s.UpdateTask(ctx, task.ID, in)
		if err != nil {
			return toolErrJSON(err), true
		}
		return mustToolJSON(map[string]any{
			"ok":          true,
			"task_id":     updated.ID,
			"title":       updated.Title,
			"status":      updated.Status,
			"priority":    updated.Priority,
			"blocker":     updated.Blocker,
			"next_action": updated.NextAction,
			"archived":    updated.Archived,
		}), true

	case "delete_task":
		if !allowWrite {
			return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
		}
		task, cands, err := s.resolveBotTask(ctx, store, args.str("task_id"), true)
		if err != nil {
			return toolErrJSON(err), true
		}
		if len(cands) > 0 {
			return taskCandidatesJSON(args.str("task_id"), cands), true
		}
		detail, _ := s.GetTaskDetail(ctx, task.ID)
		previewMD := fmt.Sprintf("**高风险操作待确认：删除任务**\n- 任务：**%s**（ID: `%s` · 状态：`%s`）\n- 影响范围：将同时移除 %d 条进展、%d 个分支绑定、%d 条提交关联、%d 条工单/MR 关联（不可撤销）",
			task.Title, task.ID, task.Status, len(detail.Progress), len(detail.Repos), len(detail.Commits), len(detail.RemoteLinks))
		act, err := s.stageBotPendingAction(ctx, b, sender, "delete_task", "删除任务「"+task.Title+"」", deleteTaskActionPayload{
			TaskID:    task.ID,
			TaskTitle: task.Title,
		}, previewMD)
		if err != nil {
			return toolErrJSON(err), true
		}
		return mustToolJSON(formatPendingActionPreview(act)), true

	case "delete_task_progress":
		if !allowWrite {
			return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
		}
		task, cands, err := s.resolveBotTask(ctx, store, args.str("task_id"), true)
		if err != nil {
			return toolErrJSON(err), true
		}
		if len(cands) > 0 {
			return taskCandidatesJSON(args.str("task_id"), cands), true
		}
		pid := args.str("progress_id")
		if pid == "" {
			return toolErrJSON(fmt.Errorf("缺少 progress_id，请先调用 get_task_detail 查看进展 ID")), true
		}
		detail, err := s.GetTaskDetail(ctx, task.ID)
		if err != nil {
			return toolErrJSON(err), true
		}
		var target *domain.ProgressEntry
		for i := range detail.Progress {
			if detail.Progress[i].ID == pid {
				target = &detail.Progress[i]
				break
			}
		}
		if target == nil {
			return toolErrJSON(fmt.Errorf("任务「%s」下未找到进展记录 %s", task.Title, pid)), true
		}
		previewMD := fmt.Sprintf("**高风险操作待确认：删除工作进展**\n- 任务：**%s**\n- 进展：`%s`（%s · %s）\n- 内容摘要：%s",
			task.Title, target.ID, target.OccurredOn, target.Title, truncateRunes(target.Body, 180))
		act, err := s.stageBotPendingAction(ctx, b, sender, "delete_progress", "删除进展「"+target.Title+"」", deleteProgressActionPayload{
			TaskID:        task.ID,
			TaskTitle:     task.Title,
			ProgressID:    target.ID,
			ProgressTitle: target.Title,
		}, previewMD)
		if err != nil {
			return toolErrJSON(err), true
		}
		return mustToolJSON(formatPendingActionPreview(act)), true

	case "manage_task_repo":
		if !allowWrite {
			return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
		}
		task, cands, err := s.resolveBotTask(ctx, store, args.str("task_id"), true)
		if err != nil {
			return toolErrJSON(err), true
		}
		if len(cands) > 0 {
			return taskCandidatesJSON(args.str("task_id"), cands), true
		}
		action := strings.ToLower(args.str("action"))
		switch action {
		case "bind":
			repoName := args.str("repo_name")
			repoPath := args.str("repo_path")
			wsID := args.str("workstation_id")
			remoteURL := args.str("remote_url")
			branch := args.str("branch_name")
			if repoName == "" && repoPath != "" {
				repoName = repoPath
			}
			if repoName == "" || branch == "" {
				return toolErrJSON(fmt.Errorf("绑定仓库需要 repo_name 与 branch_name")), true
			}
			if repoPath == "" {
				if wr, _, rerr := s.resolveBotWorkspaceRepo(ctx, wsID, repoName); rerr == nil {
					if wr.Name != "" {
						repoName = wr.Name
					}
					repoPath = wr.RepoPath
					if wsID == "" {
						wsID = wr.WorkstationID
					}
					if remoteURL == "" {
						remoteURL = wr.RemoteURL
					}
				}
			}
			binding, err := s.BindRepo(ctx, task.ID, BindRepoInput{
				WorkstationID: wsID,
				RepoName:      repoName,
				RepoPath:      repoPath,
				BranchName:    branch,
				RemoteURL:     remoteURL,
			})
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "task_id": task.ID, "binding": binding}), true

		case "unbind":
			bindingID := args.str("binding_id")
			if bindingID == "" {
				detail, err := s.GetTaskDetail(ctx, task.ID)
				if err != nil {
					return toolErrJSON(err), true
				}
				rName := strings.ToLower(args.str("repo_name"))
				bName := strings.ToLower(args.str("branch_name"))
				var hits []domain.RepoBinding
				for _, rb := range detail.Repos {
					if rName != "" && !strings.Contains(strings.ToLower(rb.RepoName), rName) {
						continue
					}
					if bName != "" && !strings.EqualFold(rb.BranchName, bName) {
						continue
					}
					hits = append(hits, rb)
				}
				if len(hits) == 0 {
					return toolErrJSON(fmt.Errorf("未找到匹配的仓库分支绑定记录")), true
				}
				if len(hits) > 1 {
					return mustToolJSON(map[string]any{
						"needs_disambiguation": true,
						"message":              "匹配到多条分支绑定，请传入具体 binding_id",
						"candidates":           hits,
					}), true
				}
				bindingID = hits[0].ID
			}
			if err := s.UnbindRepo(ctx, task.ID, bindingID); err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "task_id": task.ID, "unbound_binding_id": bindingID}), true

		default:
			return toolErrJSON(fmt.Errorf("不支持的 action %q，仅支持 bind / unbind", action)), true
		}

	case "task_commits":
		task, cands, err := s.resolveBotTask(ctx, store, args.str("task_id"), true)
		if err != nil {
			return toolErrJSON(err), true
		}
		if len(cands) > 0 {
			return taskCandidatesJSON(args.str("task_id"), cands), true
		}
		action := strings.ToLower(args.str("action"))
		// task_commits 中仅 candidates 属于只读扫描，其余 bind/unbind/reconcile 均需写权限校验。
		if action != "candidates" && !allowWrite {
			return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
		}
		switch action {
		case "candidates":
			limit := args.int("limit", 20)
			if limit <= 0 || limit > 50 {
				limit = 20
			}
			items, warns, err := s.CommitCandidates(ctx, task.ID, limit)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"count": len(items), "candidates": items, "warnings": warns}), true

		case "bind":
			var items []BindCommitInput
			if rawArr, ok := args.raw["commits"].([]any); ok && len(rawArr) > 0 {
				for _, entry := range rawArr {
					if m, ok := entry.(map[string]any); ok {
						sub := botToolArgs{raw: m}
						items = append(items, BindCommitInput{
							RepoName:    sub.str("repo_name"),
							BranchName:  sub.str("branch_name"),
							SHA:         sub.str("sha"),
							Title:       sub.str("title"),
							Author:      sub.str("author"),
							CommittedAt: sub.str("committed_at"),
							Source:      "bot:" + b.Name,
						})
					}
				}
			} else if sha := args.str("sha"); sha != "" {
				items = append(items, BindCommitInput{
					RepoName:   args.str("repo_name"),
					BranchName: args.str("branch_name"),
					SHA:        sha,
					Title:      args.str("title"),
					Author:     args.str("author"),
					Source:     "bot:" + b.Name,
				})
			}
			if len(items) == 0 {
				return toolErrJSON(fmt.Errorf("请提供 commits 列表或 repo_name + sha")), true
			}
			bound, skipped, err := s.BindCommits(ctx, task.ID, items)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "bound": bound, "skipped": skipped}), true

		case "unbind":
			cid := args.str("commit_id")
			if cid == "" {
				sha := strings.ToLower(args.str("sha"))
				detail, err := s.GetTaskDetail(ctx, task.ID)
				if err != nil {
					return toolErrJSON(err), true
				}
				for _, c := range detail.Commits {
					if sha != "" && strings.HasPrefix(strings.ToLower(c.SHA), sha) {
						cid = c.ID
						break
					}
				}
			}
			if cid == "" {
				return toolErrJSON(fmt.Errorf("缺少 commit_id 或匹配的 sha")), true
			}
			if err := s.UnbindCommit(ctx, task.ID, cid); err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "unbound_commit_id": cid}), true

		case "reconcile":
			res, err := s.ReconcileTaskRebases(ctx, task.ID)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "reconcile": res}), true

		default:
			return toolErrJSON(fmt.Errorf("不支持的 action %q", action)), true
		}

	case "manage_task_remote_link":
		if !allowWrite {
			return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
		}
		task, cands, err := s.resolveBotTask(ctx, store, args.str("task_id"), true)
		if err != nil {
			return toolErrJSON(err), true
		}
		if len(cands) > 0 {
			return taskCandidatesJSON(args.str("task_id"), cands), true
		}
		action := strings.ToLower(args.str("action"))
		switch action {
		case "sync":
			res, err := s.SyncTaskRemoteLinks(ctx, task.ID, args.bool("discover_mrs", true))
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{
				"ok":             true,
				"task_id":        task.ID,
				"issues_updated": res.IssuesUpdated,
				"mrs_updated":    res.MRsUpdated,
				"mrs_discovered": res.MRsDiscovered,
				"warnings":       res.Warnings,
				"remote_links":   res.RemoteLinks,
			}), true

		case "link":
			kind := strings.ToLower(args.str("remote_kind"))
			key := args.str("remote_key")
			if kind != "issue" && kind != "merge_request" && kind != "wiki_page" {
				return toolErrJSON(fmt.Errorf("remote_kind 仅支持 issue、merge_request 或 wiki_page")), true
			}
			if key == "" {
				return toolErrJSON(fmt.Errorf("remote_key 不能为空")), true
			}
			connKind := "issue_tracker"
			if kind == "merge_request" {
				connKind = "code_host"
			} else if kind == "wiki_page" {
				connKind = "wiki_provider"
			}
			connID, err := s.resolveDefaultConnectionID(ctx, store, connKind, args.str("connection_id"))
			if err != nil {
				return toolErrJSON(err), true
			}
			title := args.str("title")
			state := args.str("remote_state")
			webURL := args.str("web_url")
			if kind == "issue" && (title == "" || state == "" || webURL == "") {
				if det, derr := s.GetIssueDetail(ctx, connID, key); derr == nil {
					if det.Key != "" {
						key = det.Key
					}
					if title == "" {
						title = det.Title
					}
					if state == "" {
						state = det.Status
					}
					if webURL == "" {
						webURL = det.WebURL
					}
				}
			} else if kind == "merge_request" && (title == "" || state == "" || webURL == "") {
				if conn, cerr := store.GetConnection(ctx, connID); cerr == nil {
					if mr, merr := s.fetchSingleCodeHostMR(ctx, conn, key, webURL); merr == nil && mr != nil {
						if title == "" {
							title = mr.Title
						}
						if state == "" {
							state = mr.State
						}
						if webURL == "" {
							webURL = mr.WebURL
						}
					}
				}
			}
			link, err := s.LinkRemote(ctx, task.ID, CreateRemoteLinkInput{
				ConnectionID: connID,
				RemoteKind:   kind,
				RemoteKey:    key,
				Title:        title,
				RemoteState:  state,
				WebURL:       webURL,
			})
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "task_id": task.ID, "remote_link": link}), true

		case "unlink":
			linkID := args.str("link_id")
			if linkID == "" {
				rKey := strings.ToLower(args.str("remote_key"))
				detail, err := s.GetTaskDetail(ctx, task.ID)
				if err != nil {
					return toolErrJSON(err), true
				}
				for _, l := range detail.RemoteLinks {
					if rKey != "" && (strings.EqualFold(l.RemoteKey, rKey) || strings.Contains(strings.ToLower(l.RemoteKey), rKey)) {
						linkID = l.ID
						break
					}
				}
			}
			if linkID == "" {
				return toolErrJSON(fmt.Errorf("缺少 link_id 或匹配的 remote_key")), true
			}
			if err := s.UnlinkRemote(ctx, task.ID, linkID); err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "task_id": task.ID, "unlinked_id": linkID}), true

		default:
			return toolErrJSON(fmt.Errorf("不支持的 action %q，仅支持 link / unlink / sync", action)), true
		}

	default:
		return "", false
	}
}
