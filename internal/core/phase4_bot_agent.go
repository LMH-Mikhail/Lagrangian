package core

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/components/llm"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

// canBotWriteTools evaluates the per-bot tool write policy.
// Policies:
//   - "read_only": never expose write tools to natural-language Tool Calling
//   - "read_write": always expose write tools
//   - "role_based" (default): expose write tools when the bot carries "task_entry" or "all"
func canBotWriteTools(b domain.BotInstance) bool {
	policy := strings.ToLower(strings.TrimSpace(b.Options["tool_policy"]))
	switch policy {
	case "read_only":
		return false
	case "read_write":
		return true
	default:
		return botHasAnyRole(b, "task_entry", "all")
	}
}

func botMemoryLimit(b domain.BotInstance) int {
	if raw := strings.TrimSpace(b.Options["memory_turns"]); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 40 {
			return n * 2
		}
	}
	return 24 // default 12 user+assistant turns
}

// runBotConversation runs the generic, workflow-agnostic conversational engine
// for a bot instance:
//   - Mode "external_runner": delegates to a configured AgentRunner CLI (e.g., Codex / Claude Code / MCP client)
//   - Mode "builtin_tools" (default): dynamic OpenAI/Ollama Tool Calling over currently enabled components + multi-turn memory
func (s *Service) runBotConversation(ctx context.Context, b domain.BotInstance, sender, userText string) (string, string, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return "", "", err
	}
	historyLimit := botMemoryLimit(b)
	var history []domain.BotChatMessage
	if sender != "" {
		history, _ = store.ListBotChatMessages(ctx, b.ID, sender, historyLimit)
	}

	mode := strings.ToLower(strings.TrimSpace(b.Options["conversation_mode"]))
	if mode == "external_runner" {
		if reply, rerr := s.runBotExternalRunner(ctx, b, sender, history, userText); rerr == nil && strings.TrimSpace(reply) != "" {
			return reply, "external_runner", nil
		} else if rerr != nil {
			log.Printf("[bot_agent] bot=%s external_runner failed, falling back to builtin_tools: %v", b.ID, rerr)
		}
	}

	// Build dynamic tool catalog strictly from currently enabled components & bot policy.
	conns, _ := store.ListConnections(ctx, "")
	kbs, _ := store.ListKnowledgeBases(ctx)
	hasIssueTracker := false
	hasCodeHost := false
	for _, c := range conns {
		if !c.Enabled {
			continue
		}
		if c.Kind == "issue_tracker" {
			hasIssueTracker = true
		}
		if c.Kind == "code_host" {
			hasCodeHost = true
		}
	}
	hasKB := len(kbs) > 0
	allowWrite := canBotWriteTools(b)

	tools := buildDynamicBotTools(b, hasIssueTracker, hasCodeHost, hasKB, allowWrite)
	sysPrompt := buildBotSystemPrompt(b, hasIssueTracker, hasCodeHost, hasKB, allowWrite)

	messages := make([]components.ChatMessage, 0, len(history)+2)
	for _, h := range history {
		role := h.Role
		if role != "user" && role != "assistant" {
			continue
		}
		messages = append(messages, components.ChatMessage{
			Role:    role,
			Content: truncateRunes(h.Content, 2400),
		})
	}
	messages = append(messages, components.ChatMessage{
		Role:    "user",
		Content: userText,
	})

	opts := components.GenerateOptions{
		System:      sysPrompt,
		Temperature: 0.2,
		MaxTokens:   4096,
	}

	const maxToolRounds = 5
	usedTools := false
	for round := 0; round < maxToolRounds; round++ {
		resp, _, err := s.ChatWithToolsLLM(ctx, "bot", "", messages, tools, opts)
		if err != nil {
			// Fallback to single-shot GenerateWithLLM if the bound LLM does not support tools.
			if round == 0 {
				log.Printf("[bot_agent] bot=%s ChatWithTools failed (%v), falling back to GenerateWithLLM", b.ID, err)
				break
			}
			return "", "", err
		}
		if len(resp.ToolCalls) == 0 {
			if strings.TrimSpace(resp.Content) != "" {
				intent := "agent_chat"
				if usedTools {
					intent = "agent_tool_chat"
				}
				return strings.TrimSpace(resp.Content), intent, nil
			}
			break
		}
		usedTools = true
		messages = append(messages, components.ChatMessage{
			Role:      "assistant",
			Content:   resp.Content,
			ToolCalls: resp.ToolCalls,
		})
		for _, tc := range resp.ToolCalls {
			toolOut := s.executeBotTool(ctx, b, allowWrite, tc.Name, tc.Arguments)
			log.Printf("[bot_agent] bot=%s tool=%s out_bytes=%d", b.ID, tc.Name, len(toolOut))
			messages = append(messages, components.ChatMessage{
				Role:       "tool",
				ToolCallID: tc.ID,
				ToolName:   tc.Name,
				Content:    toolOut,
			})
		}
	}

	// Fallback path: plain GenerateWithLLM with recent conversation + knowledge hits.
	hits, _ := s.SearchKnowledge(ctx, userText, "", 5)
	var kbCtx strings.Builder
	for _, h := range hits {
		kbCtx.WriteString(fmt.Sprintf("- [%s/%s] %s: %s\n", h.KBName, h.RelPath, h.Title, h.Snippet))
	}
	var histCtx strings.Builder
	for _, h := range history {
		histCtx.WriteString(fmt.Sprintf("[%s]: %s\n", h.Role, truncateRunes(h.Content, 600)))
	}
	prompt := fmt.Sprintf("最近对话历史：\n%s\n当前用户消息（发送人 %s）：%s\n\n相关知识库检索片段：\n%s\n请用简洁、完整、客观的中文回复。",
		histCtx.String(), sender, userText, kbCtx.String())
	scenario := "bot"
	if len(hits) > 0 {
		scenario = "knowledge_qa"
	}
	if answer, _, err := s.GenerateWithLLM(ctx, scenario, "", prompt, opts); err == nil && strings.TrimSpace(answer) != "" {
		return strings.TrimSpace(answer), "knowledge_qa", nil
	}
	if len(hits) > 0 {
		return "**知识库检索结果**\n" + kbCtx.String(), "knowledge_qa", nil
	}
	return "未匹配到固定指令，且当前尚未配置可用 LLM 模型路由。支持指令：`我的任务`、`新建任务 标题`、`记进展 任务：内容`、`立即巡检`、`生成日报`、`清空上下文`。", "fallback", nil
}

func (s *Service) runBotExternalRunner(ctx context.Context, b domain.BotInstance, sender string, history []domain.BotChatMessage, userText string) (string, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return "", err
	}
	runnerID := strings.TrimSpace(b.Options["runner_id"])
	if runnerID == "" {
		return "", fmt.Errorf("未绑定外部 Agent Runner (runner_id)")
	}
	runner, err := store.GetAgentRunner(ctx, runnerID)
	if err != nil {
		return "", fmt.Errorf("读取 Agent Runner 失败: %w", err)
	}
	if !runner.Enabled || strings.TrimSpace(runner.CommandTemplate) == "" {
		return "", fmt.Errorf("Agent Runner %q 未启用或缺少命令模板", runner.Name)
	}
	timeoutSec := runner.TimeoutSec
	if timeoutSec <= 0 || timeoutSec > 180 {
		timeoutSec = 120
	}
	cliProv, err := llm.NewProvider(domain.LLMProfile{
		ID:              runner.ID,
		Name:            runner.Name,
		Driver:          "cli_command",
		CommandTemplate: runner.CommandTemplate,
		TimeoutSec:      timeoutSec,
		Enabled:         true,
	}, "")
	if err != nil {
		return "", err
	}
	var bld strings.Builder
	if custom := strings.TrimSpace(b.Options["system_prompt"]); custom != "" {
		bld.WriteString("## 机器人角色配置\n" + custom + "\n\n")
	}
	if len(history) > 0 {
		bld.WriteString("## 最近会话上下文\n")
		for _, h := range history {
			bld.WriteString(fmt.Sprintf("- %s: %s\n", h.Role, truncateRunes(h.Content, 800)))
		}
		bld.WriteString("\n")
	}
	bld.WriteString(fmt.Sprintf("## 当前用户消息 (sender=%s)\n%s\n\n请直接输出适合企业微信 Markdown 展示的简洁中文回复。", sender, userText))
	return cliProv.Generate(ctx, bld.String(), components.GenerateOptions{})
}

func buildBotSystemPrompt(b domain.BotInstance, hasIssueTracker, hasCodeHost, hasKB, allowWrite bool) string {
	var parts []string
	parts = append(parts,
		"你是 Lagrangian 工程工作台的通用助手，通过工具获取真实实时数据后再回答问题。",
		fmt.Sprintf("当前时间：%s。严禁编造不存在的任务、工单、MR/PR 或结论；遇到实时数据问题优先调用工具核实。", time.Now().Format("2006-01-02 15:04")),
	)
	var caps []string
	caps = append(caps, "任务台账查询（list_tasks / get_task_detail）")
	if hasIssueTracker {
		caps = append(caps, "外部工单查询（query_issues，默认仅查指派给当前用户且未完成的工单，可按参数切换全员/项目/状态）")
	}
	if hasCodeHost {
		caps = append(caps, "代码托管 MR/PR 查询（query_merge_requests）")
	}
	if hasKB {
		caps = append(caps, "知识库检索（search_knowledge）")
	}
	caps = append(caps, "实时巡检（run_inspection）与工作报告生成（generate_report）")
	if allowWrite {
		caps = append(caps, "写入操作（create_task / add_task_progress / set_issue_followup / enqueue_auto_run）")
	}
	parts = append(parts, "当前实例已挂载的平台能力："+strings.Join(caps, "；")+"。")
	parts = append(parts, "回答要求：简洁、准确、客观，输出适合企业微信阅读的 Markdown；若用户询问上一轮巡检或追问某条记录，请结合会话历史并调用工具查证。")
	if custom := strings.TrimSpace(b.Options["system_prompt"]); custom != "" {
		parts = append(parts, "\n用户自定义机器人规则与偏好：\n"+custom)
	}
	return strings.Join(parts, "\n")
}

func buildDynamicBotTools(b domain.BotInstance, hasIssueTracker, hasCodeHost, hasKB, allowWrite bool) []components.ToolDefinition {
	tools := []components.ToolDefinition{
		{
			Name:        "list_tasks",
			Description: "查询 Lagrangian 任务台账列表（支持按状态、关键词筛选）。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"status":           map[string]any{"type": "string", "description": "可选状态过滤，如 in_progress / blocked / ready / done"},
					"search":           map[string]any{"type": "string", "description": "可选标题或内容关键词"},
					"include_archived": map[string]any{"type": "boolean", "description": "是否包含已归档任务，默认 false"},
				},
			},
		},
		{
			Name:        "get_task_detail",
			Description: "读取指定任务的详细信息，包括描述、阻塞项、最近工作进展与关联分支/工单。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{"type": "string", "description": "任务 ID（可先通过 list_tasks 获取）"},
				},
				"required": []string{"task_id"},
			},
		},
		{
			Name:        "run_inspection",
			Description: "执行一次实时综合巡检（汇总阻塞任务、外部工单、待合并 MR/PR），支持按需覆盖筛选范围。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"issue_assignee":     map[string]any{"type": "string", "description": "工单指派人筛选：me（默认，仅当前用户）/ all（不限指派人）/ 具体账号"},
					"issue_exclude_done": map[string]any{"type": "boolean", "description": "是否排除已完成分类工单，默认 true"},
					"project":            map[string]any{"type": "string", "description": "可选项目 Key"},
					"issue_statuses":     map[string]any{"type": "string", "description": "可选逗号分隔的状态列表"},
					"mr_scope":           map[string]any{"type": "string", "description": "可选 MR 范围，如 assigned_to_me,created_by_me / all"},
				},
			},
		},
		{
			Name:        "generate_report",
			Description: "生成工作日报或周报汇总。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"period": map[string]any{"type": "string", "enum": []string{"daily", "weekly"}, "description": "daily 或 weekly"},
				},
			},
		},
	}

	if hasIssueTracker {
		tools = append(tools, components.ToolDefinition{
			Name:        "query_issues",
			Description: "实时查询已接入的外部工单系统（如 Jira），返回工单 Key、标题、状态、指派人及本地跟进状态。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"assignee":     map[string]any{"type": "string", "description": "指派人：me（默认当前账号）/ all（全部）/ 具体用户名"},
					"exclude_done": map[string]any{"type": "boolean", "description": "是否排除已完成状态，默认 true"},
					"project":      map[string]any{"type": "string", "description": "可选项目 Key"},
					"statuses":     map[string]any{"type": "string", "description": "可选逗号分隔的状态名称"},
					"keyword":      map[string]any{"type": "string", "description": "可选工单 Key 或标题关键词"},
				},
			},
		})
	}

	if hasCodeHost {
		tools = append(tools, components.ToolDefinition{
			Name:        "query_merge_requests",
			Description: "实时查询已接入代码托管平台（GitLab / GitHub）的 MR / PR 列表。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"scope":   map[string]any{"type": "string", "description": "assigned_to_me / created_by_me / all（默认 assigned_to_me）"},
					"state":   map[string]any{"type": "string", "description": "opened / merged / closed / all（默认 opened）"},
					"project": map[string]any{"type": "string", "description": "可选仓库路径"},
					"keyword": map[string]any{"type": "string", "description": "可选标题关键词"},
				},
			},
		})
	}

	if hasKB {
		tools = append(tools, components.ToolDefinition{
			Name:        "search_knowledge",
			Description: "在已挂载的知识库中全文检索相关文档片段。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{"type": "string", "description": "检索关键词"},
					"limit": map[string]any{"type": "integer", "description": "返回条数，默认 5"},
				},
				"required": []string{"query"},
			},
		})
	}

	if allowWrite {
		tools = append(tools,
			components.ToolDefinition{
				Name:        "create_task",
				Description: "在任务台账中创建一条新任务。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"title":       map[string]any{"type": "string", "description": "任务标题"},
						"description": map[string]any{"type": "string", "description": "可选任务描述"},
						"status":      map[string]any{"type": "string", "description": "可选状态，默认 in_progress"},
						"priority":    map[string]any{"type": "string", "description": "可选优先级：low / medium / high / urgent"},
					},
					"required": []string{"title"},
				},
			},
			components.ToolDefinition{
				Name:        "add_task_progress",
				Description: "为指定任务追加一条工作进展记录。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"task_id": map[string]any{"type": "string", "description": "任务 ID（或留空配合 task_keyword 匹配）"},
						"task_keyword": map[string]any{"type": "string", "description": "当未知 task_id 时按标题关键词匹配"},
						"title":   map[string]any{"type": "string", "description": "可选进展标题"},
						"body":    map[string]any{"type": "string", "description": "进展正文"},
					},
					"required": []string{"body"},
				},
			},
		)
		if hasIssueTracker {
			tools = append(tools, components.ToolDefinition{
				Name:        "set_issue_followup",
				Description: "更新外部工单的本地跟进状态（active 跟进中 / paused 搁置不再提醒 / pending_retest 待复测 / verified 已验证）。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"issue_key":     map[string]any{"type": "string", "description": "工单 Key，如 PROJ-123"},
						"local_state":   map[string]any{"type": "string", "enum": []string{"active", "paused", "pending_retest", "verified"}, "description": "本地跟进状态"},
						"reason":        map[string]any{"type": "string", "description": "可选原因说明"},
						"connection_id": map[string]any{"type": "string", "description": "可选连接 ID，留空默认第一个已启用的工单连接"},
					},
					"required": []string{"issue_key", "local_state"},
				},
			})
		}
		if botHasAnyRole(b, "task_entry", "all") {
			tools = append(tools, components.ToolDefinition{
				Name:        "enqueue_auto_run",
				Description: "将任务加入自主执行队列。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"task_id":     map[string]any{"type": "string", "description": "任务 ID"},
						"template_id": map[string]any{"type": "string", "description": "工作流模板 ID（如 feature / bugfix / design / test_qa）"},
					},
					"required": []string{"task_id"},
				},
			})
		}
	}

	return tools
}

func (s *Service) executeBotTool(ctx context.Context, b domain.BotInstance, allowWrite bool, name, rawArgs string) string {
	store, _, err := s.requireStore()
	if err != nil {
		return toolErrJSON(err)
	}
	args := map[string]any{}
	if strings.TrimSpace(rawArgs) != "" {
		_ = json.Unmarshal([]byte(rawArgs), &args)
	}
	strArg := func(k string) string {
		if v, ok := args[k]; ok && v != nil {
			return strings.TrimSpace(fmt.Sprint(v))
		}
		return ""
	}
	boolArg := func(k string, def bool) bool {
		v, ok := args[k]
		if !ok || v == nil {
			return def
		}
		switch tv := v.(type) {
		case bool:
			return tv
		case string:
			return !strings.EqualFold(strings.TrimSpace(tv), "false") && strings.TrimSpace(tv) != "0"
		default:
			return def
		}
	}

	switch name {
	case "list_tasks":
		tasks, err := store.ListTasks(ctx, storage.TaskFilter{
			Status:          strArg("status"),
			Search:          strArg("search"),
			IncludeArchived: boolArg("include_archived", false),
		})
		if err != nil {
			return toolErrJSON(err)
		}
		if len(tasks) > 25 {
			tasks = tasks[:25]
		}
		items := make([]map[string]any, 0, len(tasks))
		for _, t := range tasks {
			items = append(items, map[string]any{
				"id":          t.ID,
				"title":       t.Title,
				"status":      t.Status,
				"priority":    t.Priority,
				"blocker":     t.Blocker,
				"next_action": t.NextAction,
				"updated_at":  t.UpdatedAt.Format("2006-01-02 15:04"),
			})
		}
		return mustToolJSON(map[string]any{"count": len(items), "tasks": items})

	case "get_task_detail":
		tid := strArg("task_id")
		if tid == "" {
			return toolErrJSON(fmt.Errorf("缺少 task_id"))
		}
		detail, err := s.GetTaskDetail(ctx, tid)
		if err != nil {
			return toolErrJSON(err)
		}
		prog := make([]map[string]any, 0, 5)
		for i, p := range detail.Progress {
			if i >= 5 {
				break
			}
			prog = append(prog, map[string]any{
				"date":  p.OccurredOn,
				"title": p.Title,
				"body":  truncateRunes(p.Body, 300),
			})
		}
		return mustToolJSON(map[string]any{
			"task":            detail.Task,
			"recent_progress": prog,
			"repo_bindings":   detail.Repos,
			"remote_links":    detail.RemoteLinks,
		})

	case "search_knowledge":
		q := strArg("query")
		limit := 5
		if v, ok := args["limit"].(float64); ok && int(v) > 0 && int(v) <= 15 {
			limit = int(v)
		}
		hits, err := s.SearchKnowledge(ctx, q, "", limit)
		if err != nil {
			return toolErrJSON(err)
		}
		return mustToolJSON(map[string]any{"count": len(hits), "hits": hits})

	case "query_issues":
		conns, _ := store.ListConnections(ctx, "issue_tracker")
		assignee := strArg("assignee")
		if assignee == "" {
			assignee = "me"
		}
		if strings.EqualFold(assignee, "all") || assignee == "*" {
			assignee = ""
		}
		var statuses []string
		for _, st := range strings.Split(strArg("statuses"), ",") {
			if clean := strings.TrimSpace(st); clean != "" {
				statuses = append(statuses, clean)
			}
		}
		q := components.IssueQuery{
			ProjectKey:  strArg("project"),
			Statuses:    statuses,
			Assignee:    assignee,
			Keyword:     strArg("keyword"),
			ExcludeDone: boolArg("exclude_done", true),
		}
		var all []map[string]any
		var errs []string
		for _, conn := range conns {
			if !conn.Enabled {
				continue
			}
			pollCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
			issues, err := s.SearchIssues(pollCtx, conn.ID, q)
			cancel()
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", conn.Name, err))
				continue
			}
			for _, iss := range issues {
				if len(all) >= 25 {
					break
				}
				all = append(all, map[string]any{
					"connection_id":   conn.ID,
					"connection_name": conn.Name,
					"key":             iss.Key,
					"title":           iss.Title,
					"status":          iss.Status,
					"assignee":        iss.Assignee,
					"local_state":     iss.LocalState,
					"reason":          iss.Reason,
					"web_url":         iss.WebURL,
				})
			}
		}
		return mustToolJSON(map[string]any{"count": len(all), "issues": all, "errors": errs})

	case "query_merge_requests":
		conns, _ := store.ListConnections(ctx, "code_host")
		scope := strArg("scope")
		if scope == "" {
			scope = "assigned_to_me"
		}
		state := strArg("state")
		if state == "" {
			state = "opened"
		}
		var all []map[string]any
		var errs []string
		for _, conn := range conns {
			if !conn.Enabled {
				continue
			}
			pollCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
			mrs, err := s.CodeHostMergeRequests(pollCtx, conn.ID, strArg("project"), scope, state, strArg("keyword"))
			cancel()
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", conn.Name, err))
				continue
			}
			for _, mr := range mrs {
				if len(all) >= 25 {
					break
				}
				all = append(all, map[string]any{
					"connection_name": conn.Name,
					"id":              mr.ID,
					"title":           mr.Title,
					"state":           mr.State,
					"source_branch":   mr.SourceBranch,
					"target_branch":   mr.TargetBranch,
					"web_url":         mr.WebURL,
				})
			}
		}
		return mustToolJSON(map[string]any{"count": len(all), "merge_requests": all, "errors": errs})

	case "run_inspection":
		filter := s.resolveBotInspectionFilter(ctx, b)
		if v := strArg("issue_assignee"); v != "" {
			filter["issue_assignee"] = v
		}
		if _, ok := args["issue_exclude_done"]; ok {
			if boolArg("issue_exclude_done", true) {
				filter["issue_exclude_done"] = "true"
			} else {
				filter["issue_exclude_done"] = "false"
			}
		}
		if v := strArg("project"); v != "" {
			filter["project"] = v
		}
		if v := strArg("issue_statuses"); v != "" {
			filter["issue_statuses"] = v
		}
		if v := strArg("mr_scope"); v != "" {
			filter["mr_scope"] = v
		}
		_, md := s.buildInspectionMarkdown(ctx, filter)
		return mustToolJSON(map[string]any{"markdown": md, "filter": filter})

	case "generate_report":
		period := strArg("period")
		if period != "weekly" {
			period = "daily"
		}
		start, end := resolveReportPeriod(period, "", "")
		snap, err := s.GenerateReport(ctx, GenerateReportInput{PeriodStart: start, PeriodEnd: end})
		if err != nil {
			return toolErrJSON(err)
		}
		return mustToolJSON(map[string]any{"title": snap.Title, "markdown": snap.RenderedMD})

	case "create_task":
		if !allowWrite {
			return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限"))
		}
		title := strArg("title")
		if title == "" {
			return toolErrJSON(fmt.Errorf("任务标题不能为空"))
		}
		status := strArg("status")
		if status == "" {
			status = "in_progress"
		}
		priority := strArg("priority")
		if priority == "" {
			priority = "medium"
		}
		t, err := s.CreateTask(ctx, CreateTaskInput{
			Title:       title,
			Description: strArg("description"),
			Status:      status,
			Priority:    priority,
		})
		if err != nil {
			return toolErrJSON(err)
		}
		return mustToolJSON(map[string]any{"ok": true, "task_id": t.ID, "title": t.Title, "status": t.Status})

	case "add_task_progress":
		if !allowWrite {
			return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限"))
		}
		tid := strArg("task_id")
		if tid == "" {
			kw := strArg("task_keyword")
			if kw == "" {
				return toolErrJSON(fmt.Errorf("请提供 task_id 或 task_keyword"))
			}
			tasks, _ := store.ListTasks(ctx, storage.TaskFilter{Search: kw, IncludeArchived: false})
			if len(tasks) == 0 {
				return toolErrJSON(fmt.Errorf("未找到匹配 %q 的未归档任务", kw))
			}
			tid = tasks[0].ID
		}
		title := strArg("title")
		if title == "" {
			title = "机器人记录"
		}
		p, err := s.AddProgress(ctx, tid, AddProgressInput{
			Title:  title,
			Body:   strArg("body"),
			Source: "bot:" + b.Name,
		})
		if err != nil {
			return toolErrJSON(err)
		}
		return mustToolJSON(map[string]any{"ok": true, "task_id": tid, "progress_id": p.ID})

	case "set_issue_followup":
		if !allowWrite {
			return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限"))
		}
		issueKey := strings.ToUpper(strArg("issue_key"))
		localState := strings.ToLower(strArg("local_state"))
		if issueKey == "" || localState == "" {
			return toolErrJSON(fmt.Errorf("issue_key 与 local_state 不能为空"))
		}
		connID := strArg("connection_id")
		if connID == "" {
			conns, _ := store.ListConnections(ctx, "issue_tracker")
			for _, c := range conns {
				if c.Enabled {
					connID = c.ID
					break
				}
			}
		}
		if connID == "" {
			return toolErrJSON(fmt.Errorf("未找到已启用的外部工单连接"))
		}
		f, err := s.SetIssueFollowup(ctx, SetFollowupInput{
			ConnectionID: connID,
			IssueKey:     issueKey,
			LocalState:   localState,
			Reason:       strArg("reason"),
		})
		if err != nil {
			return toolErrJSON(err)
		}
		return mustToolJSON(map[string]any{"ok": true, "followup": f})

	case "enqueue_auto_run":
		if !allowWrite {
			return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限"))
		}
		tid := strArg("task_id")
		tpl := strArg("template_id")
		if tpl == "" {
			tpl = "feature"
		}
		detail, err := s.EnqueueAutoRun(ctx, EnqueueAutoRunInput{
			TaskID:       tid,
			TemplateID:   tpl,
			ScheduleMode: "immediate",
		})
		if err != nil {
			return toolErrJSON(err)
		}
		return mustToolJSON(map[string]any{"ok": true, "run_id": detail.Run.ID, "status": detail.Run.Status})

	default:
		return toolErrJSON(fmt.Errorf("未知工具 %q", name))
	}
}

func (s *Service) resolveBotInspectionFilter(ctx context.Context, b domain.BotInstance) map[string]string {
	out := map[string]string{}
	store, _, err := s.requireStore()
	if err != nil {
		return out
	}
	routes, err := store.ListBotRoutes(ctx)
	if err != nil {
		return out
	}
	// Prefer a route explicitly bound to this bot, otherwise first enabled inspection route matching its role.
	var fallback domain.BotRoute
	var matched *domain.BotRoute
	for i := range routes {
		r := routes[i]
		if !r.Enabled || r.EventKind != "inspection" {
			continue
		}
		if r.BotID == b.ID {
			matched = &r
			break
		}
		if r.BotID == "" && (r.Role == "" || botHasRole(b, r.Role)) && fallback.ID == "" {
			fallback = r
		}
	}
	if matched == nil && fallback.ID != "" {
		matched = &fallback
	}
	if matched != nil && matched.Filter != nil {
		for k, v := range matched.Filter {
			out[k] = v
		}
	}
	return out
}

func mustToolJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return `{"error":"marshal failed"}`
	}
	return string(b)
}

func toolErrJSON(err error) string {
	return mustToolJSON(map[string]any{"error": err.Error()})
}
