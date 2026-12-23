// 文件职责：实现机器人的通用多轮对话引擎（动态 Tool Calling 装配、并发只读工具调度、流式进度心跳与可选外部 Runner 桥接）。
// 关键不变量：工具目录严格按当前已启用组件、机器人写策略（tool_policy）与隐藏开关（enable_auto_pickup）动态装配；
// 同一批次仅当全部工具均为只读无副作用时才并发执行，写操作严格串行保序。

package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/components/bot"
	"github.com/lagrangian-dev/lagrangian/internal/components/llm"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

// --- Real-Time Bot Stream Progress Tracker (Protocol-Neutral L1 Helper) ---

type botProgressStep struct {
	Label string
	Done  bool
}

// botProgressTracker 将多轮思考与工具调用状态渲染为渠道无关的流式进度文本，
// 并启动 8 秒心跳定时刷新已耗时，避免长耗时工具链执行期间用户端界面长时间无反馈。
type botProgressTracker struct {
	ctx         context.Context
	active      bool
	startedAt   time.Time
	mu          sync.Mutex
	phase       string
	steps       []botProgressStep
	stopCh      chan struct{}
	closed      bool
	totalRounds int
	totalTools  int
}

func newBotProgressTracker(ctx context.Context, initialPhase string) *botProgressTracker {
	t := &botProgressTracker{
		ctx:       ctx,
		active:    bot.HasStreamProgress(ctx),
		startedAt: time.Now(),
		phase:     initialPhase,
	}
	if !t.active {
		return t
	}
	t.stopCh = make(chan struct{})
	t.emitLocked()
	go func() {
		ticker := time.NewTicker(8 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-t.stopCh:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				t.mu.Lock()
				if !t.closed {
					t.emitLocked()
				}
				t.mu.Unlock()
			}
		}
	}()
	return t
}

func (t *botProgressTracker) Close() {
	if !t.active {
		return
	}
	t.mu.Lock()
	if !t.closed {
		t.closed = true
		close(t.stopCh)
	}
	t.mu.Unlock()
}

func (t *botProgressTracker) SetPhase(phase string) {
	t.mu.Lock()
	t.phase = phase
	if t.active && !t.closed {
		t.emitLocked()
	}
	t.mu.Unlock()
}

func (t *botProgressTracker) BeginRound(round int) {
	t.mu.Lock()
	t.totalRounds = round
	if round <= 1 {
		t.phase = "第 1 轮分析中，正在规划查询步骤…"
	} else {
		t.phase = fmt.Sprintf("第 %d 轮综合分析中（已收集 %d 项实时数据）…", round, t.totalTools)
	}
	if t.active && !t.closed {
		t.emitLocked()
	}
	t.mu.Unlock()
}

func (t *botProgressTracker) StartTool(label string) int {
	t.mu.Lock()
	t.steps = append(t.steps, botProgressStep{Label: label, Done: false})
	t.totalTools++
	idx := len(t.steps) - 1
	t.phase = ""
	if t.active && !t.closed {
		t.emitLocked()
	}
	t.mu.Unlock()
	return idx
}

func (t *botProgressTracker) FinishTool(idx int) {
	t.mu.Lock()
	if idx >= 0 && idx < len(t.steps) {
		t.steps[idx].Done = true
	}
	if t.active && !t.closed {
		t.emitLocked()
	}
	t.mu.Unlock()
}

func (t *botProgressTracker) SummaryFooter() string {
	t.mu.Lock()
	rounds := t.totalRounds
	tools := t.totalTools
	elapsed := time.Since(t.startedAt)
	t.mu.Unlock()
	if tools == 0 || elapsed < 2*time.Second {
		return ""
	}
	return fmt.Sprintf("\n\n---\n> 已完成 · 共 %d 轮分析、调用 %d 次工具，耗时 %s", maxInt(rounds, 1), tools, formatBotElapsed(elapsed))
}

func (t *botProgressTracker) emitLocked() {
	elapsed := formatBotElapsed(time.Since(t.startedAt))
	var b strings.Builder
	b.WriteString(fmt.Sprintf("**正在处理请求…**（已耗时 %s）\n", elapsed))

	const maxVisibleSteps = 8
	startIdx := 0
	if len(t.steps) > maxVisibleSteps {
		startIdx = len(t.steps) - maxVisibleSteps
		b.WriteString(fmt.Sprintf("- ✅ 前置 %d 项查询已完成\n", startIdx))
	}
	for i := startIdx; i < len(t.steps); i++ {
		st := t.steps[i]
		if st.Done {
			b.WriteString("- ✅ " + st.Label + "\n")
		} else {
			b.WriteString("- ⏳ " + st.Label + "\n")
		}
	}
	if strings.TrimSpace(t.phase) != "" {
		b.WriteString("- ⏳ " + t.phase)
	}
	bot.EmitStreamProgress(t.ctx, strings.TrimSpace(b.String()))
}

func formatBotElapsed(d time.Duration) string {
	sec := int(d.Round(time.Second).Seconds())
	if sec < 0 {
		sec = 0
	}
	if sec < 60 {
		return fmt.Sprintf("%ds", sec)
	}
	return fmt.Sprintf("%dm%02ds", sec/60, sec%60)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func isProactiveBotPushMessage(m domain.BotChatMessage) bool {
	return m.Role == "assistant" && strings.HasPrefix(strings.TrimSpace(m.Content), "[主动推送·")
}

// filterBotConversationHistory 隔离真实问答对话与周期性主动推送：
// 最多保留最新 1 条主动推送（截断至 900 字符）以便承接追问，防止高频定时巡检撑爆提示词或挤出真实多轮上下文。
func filterBotConversationHistory(history []domain.BotChatMessage, maxMessages int) []components.ChatMessage {
	if maxMessages <= 0 || maxMessages > 12 {
		maxMessages = 12
	}
	latestProactiveIdx := -1
	for i := len(history) - 1; i >= 0; i-- {
		if isProactiveBotPushMessage(history[i]) {
			latestProactiveIdx = i
			break
		}
	}
	dialogueIndices := make([]int, 0, len(history))
	for i, h := range history {
		if h.Role != "user" && h.Role != "assistant" {
			continue
		}
		if isProactiveBotPushMessage(h) {
			continue
		}
		dialogueIndices = append(dialogueIndices, i)
	}
	if len(dialogueIndices) > maxMessages {
		dialogueIndices = dialogueIndices[len(dialogueIndices)-maxMessages:]
	}
	keep := make(map[int]bool, len(dialogueIndices)+1)
	for _, idx := range dialogueIndices {
		keep[idx] = true
	}
	if latestProactiveIdx >= 0 {
		keep[latestProactiveIdx] = true
	}

	out := make([]components.ChatMessage, 0, len(keep))
	for i, h := range history {
		if !keep[i] {
			continue
		}
		capRunes := 1600
		if i == latestProactiveIdx {
			capRunes = 900
		}
		out = append(out, components.ChatMessage{
			Role:    h.Role,
			Content: truncateRunes(h.Content, capRunes),
		})
	}
	return out
}

func truncateHeadTailRunes(s string, headRunes, tailRunes int) string {
	r := []rune(strings.TrimSpace(s))
	if headRunes <= 0 && tailRunes <= 0 {
		return ""
	}
	if len(r) <= headRunes+tailRunes {
		return string(r)
	}
	if headRunes <= 0 {
		return "…" + string(r[len(r)-tailRunes:])
	}
	if tailRunes <= 0 {
		return string(r[:headRunes]) + "…"
	}
	omitted := len(r) - headRunes - tailRunes
	return fmt.Sprintf("%s\n\n...[中间省略 %d 字符]...\n\n%s", string(r[:headRunes]), omitted, string(r[len(r)-tailRunes:]))
}

func capBotToolOutput(out string, maxRunes int) string {
	if maxRunes <= 0 {
		return out
	}
	runes := []rune(out)
	if len(runes) <= maxRunes {
		return out
	}
	return fmt.Sprintf("%s\n...[工具返回已截断，原长 %d 字符]", string(runes[:maxRunes]), len(runes))
}

// shouldFallbackToPlainLLM 仅在路由未绑定模型或上游明确不支持原生 Tool Calling 时允许降级至纯文本问答；
// 瞬时 503/超时等故障不触发降级，避免对已异常的同一上游重复重试放大延迟。
func shouldFallbackToPlainLLM(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrValidation) {
		return true
	}
	low := strings.ToLower(err.Error())
	for _, needle := range []string{
		"不支持原生 tool calling",
		"尚未绑定可用模型",
		"均未启用",
		"does not support tools",
		"tools is not supported",
		"tool_choice",
		"function calling is not supported",
	} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}

// isBotToolBatchParallelSafe 检查模型单轮返回的多个 ToolCall 是否全部属于只读查询白名单；
// 只要包含任一写操作或状态变更工具即退回串行执行，防止并发写入产生状态竞态。
func isBotToolBatchParallelSafe(calls []components.ToolCall) bool {
	readOnlyTools := map[string]bool{
		"get_orbit_snapshot":     true,
		"list_tasks":             true,
		"get_task_detail":        true,
		"get_issue_detail":       true,
		"query_issues":           true,
		"list_issue_followups":   true,
		"query_merge_requests":   true,
		"query_codehost_branches": true,
		"query_remote_commits":   true,
		"list_repos":             true,
		"browse_repo_code":       true,
		"list_auto_runs":                      true,
		"get_auto_run_detail":                 true,
		"list_external_runs_needing_feedback": true,
		"search_knowledge":                    true,
	}
	for _, tc := range calls {
		if !readOnlyTools[tc.Name] {
			return false
		}
	}
	return true
}

func formatBotToolProgressLabel(toolName, rawArgs string) string {
	var args map[string]any
	_ = json.Unmarshal([]byte(rawArgs), &args)
	argStr := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := args[k]; ok {
				s := strings.TrimSpace(fmt.Sprintf("%v", v))
				if s != "" && s != "<nil>" {
					return truncateRunes(s, 36)
				}
			}
		}
		return ""
	}

	baseMap := map[string]string{
		"get_orbit_snapshot":                  "读取全局星轨态势",
		"list_tasks":                          "查询任务台账",
		"get_task_detail":                     "查看任务详情",
		"list_external_runs_needing_feedback": "查询待反馈的外部编排任务",
		"reply_external_run":                  "向外部编排任务回传反馈",
		"create_task":                         "新建任务",
		"update_task":                         "更新任务信息",
		"add_task_progress":                   "追加任务进展",
		"delete_task_progress":                "删除任务进展",
		"delete_task":                         "准备删除任务预览",
		"manage_task_bindings":                "管理任务关联绑定",
		"sync_task_remote_links":              "同步外部工单与 MR 状态",
		"get_issue_detail":                    "查询外部工单详情",
		"query_issues":                        "查询外部工单列表",
		"list_issue_followups":                "查询工单本地跟进状态",
		"update_issue_followup":               "更新工单跟进状态",
		"query_merge_requests":                "查询合并请求 MR/PR",
		"query_codehost_branches":             "查询远端代码分支",
		"query_remote_commits":                "查询远端提交记录",
		"list_repos":                          "查询代码仓库列表",
		"browse_repo_code":                    "浏览代码仓库源码",
		"manage_repo_branches":                "执行仓库分支操作",
		"manage_repo_and_workstation_sources": "管理仓库与工作站采集源",
		"list_auto_runs":                      "查询自主执行队列",
		"get_auto_run_detail":                 "查看自主执行详情与日志",
		"enqueue_auto_run":                    "提交自主执行任务",
		"manage_auto_runs":                    "管理自主执行运行",
		"reply_pending_decision":              "回复待决策问题",
		"preflight_and_runner_health":         "检查执行器健康与预检",
		"manage_workflow_templates":           "管理工作流模板",
		"manage_pickup_rules":                 "管理自动接单规则",
		"search_knowledge":                    "检索知识库",
		"manage_knowledge":                    "操作知识库文档",
		"run_inspection":                      "执行实时多源巡检",
		"generate_report":                     "生成工作报告",
		"manage_reports":                      "管理报告配置与快照",
		"manage_agent_threads":                "查询 AI 对话记录",
		"manage_system_overview":              "读取系统组件概览",
		"manage_integrations":                 "查询/测试外部连接",
		"manage_llm_routing":                  "查询 LLM 模型路由",
		"manage_bots_and_outbox":              "查询机器人与发件箱状态",
		"confirm_pending_action":              "确认执行待确认操作",
		"cancel_pending_action":               "取消待确认操作",
	}

	label := baseMap[toolName]
	if label == "" {
		label = "调用工具 " + toolName
	}

	hint := argStr("issue_key", "key", "project", "repo", "repo_name", "path", "file_path", "task_id", "run_id", "query", "search", "branch", "action")
	if hint != "" {
		return fmt.Sprintf("%s（`%s`）", label, hint)
	}
	return label
}

// canBotWriteTools 根据机器人实例的 tool_policy 判定是否开放写工具：
//   - "read_only"：始终禁止自然语言 Tool Calling 暴露任何写工具；
//   - "read_write"：始终允许；
//   - "role_based"（默认）：仅当机器人携带 "task_entry" 或 "all" 职责时开放写工具。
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

// runBotConversation 执行工作流无关的通用机器人对话主循环：
//   - "external_runner" 模式：桥接至外部 AgentRunner CLI，失败时自动降级回内置工具链；
//   - "builtin_tools" 模式（默认）：按已启用组件动态构建工具集与系统提示词，最多执行 8 轮 Tool Calling 迭代。
func (s *Service) runBotConversation(ctx context.Context, b domain.BotInstance, sender, userText string) (string, string, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return "", "", err
	}
	historyLimit := botMemoryLimit(b)
	rawFetchLimit := maxInt(historyLimit*3, 60)
	var history []domain.BotChatMessage
	if sender != "" {
		history, _ = store.ListBotChatMessages(ctx, b.ID, sender, rawFetchLimit)
	}

	tracker := newBotProgressTracker(ctx, "正在理解问题并规划查询步骤…")
	defer tracker.Close()

	mode := strings.ToLower(strings.TrimSpace(b.Options["conversation_mode"]))
	if mode == "external_runner" {
		tracker.SetPhase("正在交由外部 Agent Runner 处理…")
		if reply, rerr := s.runBotExternalRunner(ctx, b, sender, history, userText); rerr == nil && strings.TrimSpace(reply) != "" {
			return reply, "external_runner", nil
		} else if rerr != nil {
			log.Printf("[bot_agent] bot=%s external_runner failed, falling back to builtin_tools: %v", b.ID, rerr)
			tracker.SetPhase("外部 Runner 不可用，已切换内置工具链继续处理…")
		}
	}

	// Build dynamic tool catalog strictly from currently enabled components & bot policy.
	conns, _ := store.ListConnections(ctx, "")
	kbs, _ := store.ListKnowledgeBases(ctx)
	hasIssueTracker := false
	hasCodeHost := false
	hasOrchestrator := false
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
		if c.Kind == "agent_orchestrator" {
			hasOrchestrator = true
		}
	}
	hasKB := len(kbs) > 0
	allowWrite := canBotWriteTools(b)
	allowDecisionReply := !strings.EqualFold(strings.TrimSpace(b.Options["tool_policy"]), "read_only")
	openDecisions, _ := store.ListAutoRunDecisions(ctx, "open", "", 20)
	pendingActions := listVisiblePendingActions(ctx, store, b.ID, sender, 10)
	var pendingExternalRuns []domain.ExternalRun
	if hasOrchestrator {
		pendingExternalRuns, _ = s.ListExternalRunsNeedingFeedback(ctx, 10)
	}

	enableAutoPickup := s.Config().Components.Runner.EnableAutoPickup
	tools := buildDynamicBotTools(b, hasIssueTracker, hasCodeHost, hasKB, hasOrchestrator, allowWrite, allowDecisionReply, enableAutoPickup)
	sysPrompt := buildBotSystemPrompt(b, hasIssueTracker, hasCodeHost, hasKB, hasOrchestrator, allowWrite, allowDecisionReply, enableAutoPickup, openDecisions, pendingActions, pendingExternalRuns)

	messages := filterBotConversationHistory(history, historyLimit)
	messages = append(messages, components.ChatMessage{
		Role:    "user",
		Content: userText,
	})

	opts := components.GenerateOptions{
		System:      sysPrompt,
		Temperature: 0.2,
		MaxTokens:   4096,
	}

	convCtx, closeCLISession := llm.WithCLISession(ctx)
	defer closeCLISession()

	const (
		maxToolRounds         = 8
		maxBotToolOutputRunes = 18000
	)
	usedTools := false
	for round := 0; round < maxToolRounds; round++ {
		tracker.BeginRound(round + 1)
		resp, _, err := s.ChatWithToolsLLM(convCtx, "bot", "", messages, tools, opts)
		if err != nil {
			// 仅当首轮发现未配置模型或模型明确不支持原生 Tool Calling 时降级为单次文本问答；
			// 瞬时超时/503/CLI 错误直接向上透出，避免对同一故障上游重复发起无效请求。
			if round == 0 && shouldFallbackToPlainLLM(err) {
				log.Printf("[bot_agent] bot=%s ChatWithTools unsupported (%v), falling back to GenerateWithLLM", b.ID, err)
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
				return strings.TrimSpace(resp.Content) + tracker.SummaryFooter(), intent, nil
			}
			break
		}
		usedTools = true
		messages = append(messages, components.ChatMessage{
			Role:      "assistant",
			Content:   resp.Content,
			ToolCalls: resp.ToolCalls,
		})
		results := make([]string, len(resp.ToolCalls))
		if len(resp.ToolCalls) > 1 && isBotToolBatchParallelSafe(resp.ToolCalls) {
			stepIndices := make([]int, len(resp.ToolCalls))
			for i, tc := range resp.ToolCalls {
				stepIndices[i] = tracker.StartTool(formatBotToolProgressLabel(tc.Name, tc.Arguments))
			}
			var wg sync.WaitGroup
			for i, tc := range resp.ToolCalls {
				wg.Add(1)
				go func(idx int, call components.ToolCall) {
					defer wg.Done()
					out := s.executeBotTool(ctx, b, sender, allowWrite, allowDecisionReply, call.Name, call.Arguments)
					tracker.FinishTool(stepIndices[idx])
					results[idx] = out
				}(i, tc)
			}
			wg.Wait()
		} else {
			for i, tc := range resp.ToolCalls {
				stepIdx := tracker.StartTool(formatBotToolProgressLabel(tc.Name, tc.Arguments))
				results[i] = s.executeBotTool(ctx, b, sender, allowWrite, allowDecisionReply, tc.Name, tc.Arguments)
				tracker.FinishTool(stepIdx)
			}
		}
		for i, tc := range resp.ToolCalls {
			toolOut := results[i]
			log.Printf("[bot_agent] bot=%s tool=%s out_bytes=%d", b.ID, tc.Name, len(toolOut))
			messages = append(messages, components.ChatMessage{
				Role:       "tool",
				ToolCallID: tc.ID,
				ToolName:   tc.Name,
				Content:    capBotToolOutput(toolOut, maxBotToolOutputRunes),
			})
		}
	}

	// Fallback path: plain GenerateWithLLM with recent conversation + knowledge hits.
	tracker.SetPhase("正在检索知识库并整理最终回复…")
	hits, _ := s.SearchKnowledge(ctx, userText, "", 5)
	var kbCtx strings.Builder
	for _, h := range hits {
		kbCtx.WriteString(fmt.Sprintf("- [%s/%s] %s: %s\n", h.KBName, h.RelPath, h.Title, h.Snippet))
	}
	var histCtx strings.Builder
	for _, h := range filterBotConversationHistory(history, historyLimit) {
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
	return "未匹配到固定指令，且当前尚未配置可用 LLM 模型路由。支持快捷指令：`/tasks`、`/new 标题`、`/progress 任务：内容`、`/inspect`、`/report`、`/clear`。", "fallback", nil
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
	filteredHist := filterBotConversationHistory(history, botMemoryLimit(b))
	if len(filteredHist) > 0 {
		bld.WriteString("## 最近会话上下文\n")
		for _, h := range filteredHist {
			bld.WriteString(fmt.Sprintf("- %s: %s\n", h.Role, truncateRunes(h.Content, 800)))
		}
		bld.WriteString("\n")
	}
	bld.WriteString(fmt.Sprintf("## 当前用户消息 (sender=%s)\n%s\n\n请直接输出结构清晰、简洁的 Markdown 回复。", sender, userText))
	return cliProv.Generate(ctx, bld.String(), components.GenerateOptions{})
}

// buildBotSystemPrompt 动态拼装机器人系统提示词：
// 注入当前已启用能力边界、两阶段确认与防密钥泄露护栏，以及待决策/待确认/外部编排待反馈上下文，
// 最后追加用户在 L3 配置的个性化 system_prompt 偏好。
func buildBotSystemPrompt(b domain.BotInstance, hasIssueTracker, hasCodeHost, hasKB, hasOrchestrator, allowWrite, allowDecisionReply, enableAutoPickup bool, openDecisions []domain.AutoRunDecision, pendingActions []domain.BotPendingAction, pendingExternalRuns []domain.ExternalRun) string {
	var parts []string
	parts = append(parts,
		"你是 Lagrangian 工程工作台的通用助手，通过工具获取真实实时数据并执行操作后再回答用户。",
		fmt.Sprintf("当前时间：%s。严禁编造不存在的任务、工单、MR/PR、分支、运行状态或执行结果；遇到实时数据或操作需求优先调用工具处理。", time.Now().Format("2006-01-02 15:04")),
	)
	var caps []string
	caps = append(caps, "星轨总览（get_orbit_snapshot 查全局态势与各星区真实层级；写权限下可通过 manage_system_overview(action=update_orbit_layout) 修改星区层数、单层/各层容量上限、排序方向及节点固定/取消固定）")
	caps = append(caps, "任务台账（查询/详情；写权限下支持新建/更新/归档/删除、记进展/删进展、绑定解绑仓库分支、扫描绑定提交与 Rebase 核对、绑定解绑及一键同步外部工单与分支 MR）")
	runnerCap := "自主执行（查询模板/Runner/运行队列/分步结果与最终结果、预检与 Runner 健康检查；写权限下支持单条及按工单批量入队、编辑、启动、取消运行/批次、清理 Worktree、回复待决策问题、管理工作流模板"
	if enableAutoPickup {
		runnerCap += "与自动接单规则"
	}
	runnerCap += "）"
	caps = append(caps, runnerCap)
	caps = append(caps, "项目与代码（查询工作站/本地及远端仓库/仓库源/分支操作历史；写权限下支持同步仓库源、扫描本地仓、设置默认基线分支、刷新远端分支、两阶段切/建分支、管理仓库源与工作站扫描/采集源）")
	if hasIssueTracker {
		caps = append(caps, "外部工单（query_issues 默认仅查指派给当前用户且未完成的工单、get_issue_detail 查正文与评论、list_issue_followups / set_issue_followup 管理本地跟进状态）")
	}
	if hasCodeHost {
		caps = append(caps, "代码托管（query_merge_requests 查 MR/PR、query_codehost_branches 搜远端分支、query_remote_commits 查远端提交）")
	}
	if hasOrchestrator {
		orchCap := "外部编排平台（list_external_runs_needing_feedback 查受阻/失败/待验收外部任务与评论"
		if allowWrite || allowDecisionReply {
			orchCap += "、reply_external_run 直接将用户反馈回传评论并唤醒 Agent 续跑"
		}
		orchCap += "）"
		caps = append(caps, orchCap)
	}
	caps = append(caps, "知识库（search_knowledge 检索；manage_knowledge 查库/目录/读全文/双向链接/同步/新建文档/覆写与删库）")
	caps = append(caps, "工作报告与巡检（run_inspection 实时巡检、generate_report 按配置或自定义周期生成、manage_reports 管理配置/历史快照/推送）")
	caps = append(caps, "AI 对话（manage_agent_threads 查/同步/忽略恢复/关联解绑任务）")
	caps = append(caps, "系统配置（manage_system_overview / manage_integrations / manage_llm_routing / manage_bots_and_outbox 非密钥运维与路由管理）")
	parts = append(parts, "当前实例已挂载的平台能力："+strings.Join(caps, "；")+"。")
	parts = append(parts, "安全与消歧规则：1) 高风险写操作（删除任务/进展/知识库/报告配置与快照/连接/路由/模板/规则/源、覆写已有文档、取消运行/批次、清理 Worktree、本地切/建分支、停用组件/连接/模型）工具只生成预览与确认编号 C#，必须将预览内容清晰展示给用户，等待用户明确确认后再调用 confirm_pending_action 执行；2) 禁止通过对话接收或修改明文密钥/Token/API Key，且禁止停用或删除当前响应机器人自身；3) 当工具返回 needs_disambiguation=true 时，列出候选项请用户选择，不得自行猜选。")
	if len(openDecisions) > 0 && allowDecisionReply {
		var dlines []string
		dlines = append(dlines, "当前存在等待用户决策的挂起工作流（若用户自然语言答复了其中一项或多项决策，请逐条调用 answer_run_decision 提交，切勿只口头回复而不调用工具）：")
		for _, d := range openDecisions {
			line := fmt.Sprintf("- [%s] 任务「%s」步骤「%s」：%s", d.ShortCode, d.TaskTitle, d.StageName, truncateRunes(d.Question, 160))
			if len(d.Options) > 0 {
				line += "（选项：" + strings.Join(d.Options, " / ") + "）"
			}
			dlines = append(dlines, line)
		}
		parts = append(parts, strings.Join(dlines, "\n"))
	}
	if len(pendingExternalRuns) > 0 && (allowWrite || allowDecisionReply) {
		var elines []string
		elines = append(elines, "当前存在等待用户反馈或确认的外部编排任务（如用户回复了其中某项的处理意见，请直接调用 reply_external_run 将回复回传给对应工单；默认 resume=true 唤醒 Agent 并解除 blocked，仅当用户明确要求「仅留言/不重跑」时传 resume=false；切勿只口头回复而不调用工具）：")
		for _, er := range pendingExternalRuns {
			key := nonEmpty(er.ExternalKey, er.ExternalRunID)
			_, reason := externalRunFeedbackReason(er)
			summary := truncateRunes(strings.ReplaceAll(nonEmpty(er.ResultSummary, er.ErrorMessage), "\n", " "), 140)
			elines = append(elines, fmt.Sprintf("- [%s] (%s · %s) %s | 摘要：%s", key, nonEmpty(er.Provider, "orchestrator"), reason, truncateRunes(er.Title, 80), summary))
		}
		parts = append(parts, strings.Join(elines, "\n"))
	}
	if len(pendingActions) > 0 && allowWrite {
		var alines []string
		alines = append(alines, "当前会话存在等待用户二次确认的高风险操作（若用户明确回复确认或取消，请立即调用 confirm_pending_action 或 cancel_pending_action，切勿只口头确认）：")
		for _, a := range pendingActions {
			alines = append(alines, fmt.Sprintf("- [%s] %s（到期：%s）", a.ShortCode, a.TargetSummary, a.ExpiresAt.Local().Format("15:04")))
		}
		parts = append(parts, strings.Join(alines, "\n"))
	}
	parts = append(parts, "回答要求：简洁、准确、客观，输出结构清晰的 Markdown；1) 输出巡检或工具返回的工单/MR/仓库链接时，必须原样保留工具返回的 URL 与编号，严禁改写域名或截断拼写；2) 回答「星轨层级 / 轨道分层」问题时，必须严格依据 get_orbit_snapshot 返回的 orbit_layers（层数、每层容量、第 1..N 层与未上轨节点列表及是否手动固定），严禁按任务状态自行编造层级；3) 若同一轮已通过 run_inspection 与其他查询拿到数据，必须核对一致，不得前后自相矛盾。")
	if custom := strings.TrimSpace(b.Options["system_prompt"]); custom != "" {
		parts = append(parts, "\n用户自定义机器人规则与偏好：\n"+custom)
	}
	return strings.Join(parts, "\n")
}

// buildDynamicBotTools 按当前启用的外部连接、知识库、写策略及隐藏开关动态聚合全部模块的工具 Schema。
func buildDynamicBotTools(b domain.BotInstance, hasIssueTracker, hasCodeHost, hasKB, hasOrchestrator, allowWrite, allowDecisionReply, enableAutoPickup bool) []components.ToolDefinition {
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
			Description: "按预设报告配置、快捷周期（daily/weekly/monthly）或自定义起止日期生成工作报告快照，并可选择立即推送到指定职责的机器人。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"period":            map[string]any{"type": "string", "enum": []string{"daily", "weekly", "monthly"}, "description": "快捷周期：daily（默认）/ weekly / monthly"},
					"config_id":         map[string]any{"type": "string", "description": "可选工作报告配置 ID 或名称"},
					"title":             map[string]any{"type": "string", "description": "可选自定义报告标题"},
					"period_start":      map[string]any{"type": "string", "description": "可选自定义开始日期 YYYY-MM-DD"},
					"period_end":        map[string]any{"type": "string", "description": "可选自定义结束日期 YYYY-MM-DD"},
					"dispatch_bot_role": map[string]any{"type": "string", "description": "可选生成后同步推送的机器人职责角色（如 report）"},
				},
			},
		},
		{
			Name:        "list_pending_decisions",
			Description: "查询当前处于挂起状态、等待用户决策的工作流问题列表（包含编号 D1/D2、任务标题、步骤名称、问题和备选项）。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"status": map[string]any{"type": "string", "description": "可选状态：open（默认，含 deferred 与 notified）/ deferred / notified / answered"},
				},
			},
		},
	}

	if allowDecisionReply {
		tools = append(tools, components.ToolDefinition{
			Name:        "answer_run_decision",
			Description: "提交用户对某个挂起工作流待决策问题的答复并自动唤醒工作流续跑，或取消该挂起任务。用户一次回复多条决策时应分别调用。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"code":   map[string]any{"type": "string", "description": "决策短编号（如 D1、D2）或完整决策 ID"},
					"answer": map[string]any{"type": "string", "description": "用户的决策结论或取消原因"},
					"cancel": map[string]any{"type": "boolean", "description": "为 true 时取消该挂起工作流，默认 false（提交决策并恢复续跑）"},
				},
				"required": []string{"code", "answer"},
			},
		})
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
			Description: "实时查询已接入代码托管平台（GitLab / GitHub）的 MR / PR 列表（默认合并查 assigned_to_me 与 created_by_me，关键字同时匹配标题与源/目标分支名）。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"scope":   map[string]any{"type": "string", "description": "assigned_to_me / created_by_me / all，也支持逗号分隔（留空默认同时查 assigned_to_me,created_by_me）"},
					"state":   map[string]any{"type": "string", "description": "opened / merged / closed / all（默认 opened）"},
					"project": map[string]any{"type": "string", "description": "可选仓库路径"},
					"keyword": map[string]any{"type": "string", "description": "可选标题或分支关键词（支持本地兜底匹配分支名与标题）"},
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
		tools = append(tools,
			components.ToolDefinition{
				Name:        "list_pending_actions",
				Description: "查询当前会话尚未确认的高风险待确认操作列表（编号 C1/C2 等）。",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
			components.ToolDefinition{
				Name:        "confirm_pending_action",
				Description: "在用户明确同意后，按确认编号（如 C1）执行已挂起的高风险操作。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"code": map[string]any{"type": "string", "description": "待确认编号（如 C1），若当前仅有 1 条待确认项可留空"},
					},
				},
			},
			components.ToolDefinition{
				Name:        "cancel_pending_action",
				Description: "取消并作废已挂起的高风险待确认操作。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"code": map[string]any{"type": "string", "description": "待确认编号（如 C1），若当前仅有 1 条待确认项可留空"},
					},
				},
			},
		)
	}

	if hasOrchestrator {
		tools = append(tools, components.ToolDefinition{
			Name:        "list_external_runs_needing_feedback",
			Description: "查询外部编排平台（如 Multica）当前处于受阻（blocked）、失败（failed/timeout）或待验收（in_review）的任务列表；若传入 issue_ref 则直接拉取该工单的最新实时评论线程（按最新在前排序，保留完整结论与失败明细）。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"issue_ref": map[string]any{"type": "string", "description": "可选，外部工单号（如 TASK-123）或记录 ID，填写后按最新在前返回该工单评论"},
					"limit":     map[string]any{"type": "integer", "description": "返回条数上限，默认 10，最多 30"},
				},
			},
		})
		if allowWrite || allowDecisionReply {
			tools = append(tools, components.ToolDefinition{
				Name:        "reply_external_run",
				Description: "将用户反馈回传至外部编排平台（如 Multica）对应工单：写入评论，默认 @负责Agent 唤醒续跑并在原状态为 blocked 时解除阻塞切回 todo。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"issue_ref": map[string]any{"type": "string", "description": "外部工单号（如 TASK-123）或外部执行记录 ID"},
						"message":   map[string]any{"type": "string", "description": "要回传给外部编排任务的反馈正文"},
						"resume":    map[string]any{"type": "boolean", "description": "是否唤醒负责 Agent 并解除 blocked 状态，默认 true；仅当用户明确要求「仅留言不重跑」时传 false"},
					},
					"required": []string{"issue_ref", "message"},
				},
			})
		}
	}

	tools = append(tools, buildBotTaskAndIssueTools(hasIssueTracker, hasCodeHost, allowWrite)...)
	tools = append(tools, buildBotRunnerTools(b, allowWrite, enableAutoPickup)...)
	tools = append(tools, buildBotRepoTools(hasCodeHost, allowWrite)...)
	tools = append(tools, buildBotKnowledgeReportsOrbitAgentTools(allowWrite)...)
	tools = append(tools, buildBotSystemConfigTools(allowWrite, enableAutoPickup)...)

	return tools
}

func (s *Service) executeBotTool(ctx context.Context, b domain.BotInstance, sender string, allowWrite, allowDecisionReply bool, name, rawArgs string) string {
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
		task, cands, err := s.resolveBotTask(ctx, store, tid, true)
		if err != nil {
			return toolErrJSON(err)
		}
		if len(cands) > 0 {
			return taskCandidatesJSON(tid, cands)
		}
		detail, err := s.GetTaskDetail(ctx, task.ID)
		if err != nil {
			return toolErrJSON(err)
		}
		prog := make([]map[string]any, 0, 8)
		for i, p := range detail.Progress {
			if i >= 8 {
				break
			}
			prog = append(prog, map[string]any{
				"id":    p.ID,
				"date":  p.OccurredOn,
				"title": p.Title,
				"body":  truncateHeadTailRunes(p.Body, 800, 400),
			})
		}
		commits := make([]map[string]any, 0, 10)
		for i, c := range detail.Commits {
			if i >= 10 {
				break
			}
			commits = append(commits, map[string]any{
				"id":     c.ID,
				"repo":   c.RepoName,
				"branch": c.BranchName,
				"sha":    shortSHA(c.SHA),
				"title":  c.Title,
			})
		}
		return mustToolJSON(map[string]any{
			"task":            detail.Task,
			"recent_progress": prog,
			"repo_bindings":   detail.Repos,
			"commits":         commits,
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
		rawScope := strings.TrimSpace(strArg("scope"))
		var scopes []string
		if rawScope == "" || strings.EqualFold(rawScope, "mine") || strings.EqualFold(rawScope, "default") {
			scopes = []string{"assigned_to_me", "created_by_me"}
		} else {
			for _, sc := range strings.Split(rawScope, ",") {
				if clean := strings.TrimSpace(sc); clean != "" {
					scopes = append(scopes, clean)
				}
			}
			if len(scopes) == 0 {
				scopes = []string{"assigned_to_me", "created_by_me"}
			}
		}
		state := strArg("state")
		if state == "" {
			state = "opened"
		}
		project := strings.TrimSpace(strArg("project"))
		keyword := strings.TrimSpace(strArg("keyword"))
		needle := strings.ToLower(keyword)

		matchesKeyword := func(mr components.MergeRequest) bool {
			if needle == "" {
				return true
			}
			return strings.Contains(strings.ToLower(mr.Title), needle) ||
				strings.Contains(strings.ToLower(mr.SourceBranch), needle) ||
				strings.Contains(strings.ToLower(mr.TargetBranch), needle) ||
				strings.Contains(strings.ToLower(mr.ID), needle) ||
				strings.Contains(strings.ToLower(mr.WebURL), needle)
		}

		var all []map[string]any
		var errs []string
		seen := map[string]bool{}
		appendMR := func(connName, connID string, mr components.MergeRequest) {
			if len(all) >= 30 || !matchesKeyword(mr) {
				return
			}
			dedup := connID + ":" + strings.ToLower(strings.TrimSpace(mr.ID))
			if seen[dedup] {
				return
			}
			seen[dedup] = true
			all = append(all, map[string]any{
				"connection_name": connName,
				"id":              mr.ID,
				"title":           mr.Title,
				"state":           mr.State,
				"source_branch":   mr.SourceBranch,
				"target_branch":   mr.TargetBranch,
				"web_url":         mr.WebURL,
			})
		}

		for _, conn := range conns {
			if !conn.Enabled {
				continue
			}
			for _, sc := range scopes {
				pollCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
				mrs, err := s.CodeHostMergeRequests(pollCtx, conn.ID, project, sc, state, keyword)
				cancel()
				if err != nil {
					errs = append(errs, fmt.Sprintf("%s(%s): %v", conn.Name, sc, err))
					continue
				}
				for _, mr := range mrs {
					appendMR(conn.Name, conn.ID, mr)
				}
				// GitLab 服务端 search 参数不匹配分支名且可能漏检中文括注关键词；
				// 当服务端搜索无结果时，拉取同 scope 无关键词列表并在本地对标题与源/目标分支做兜底匹配。
				if keyword != "" && len(mrs) == 0 {
					fbCtx, fbCancel := context.WithTimeout(ctx, 12*time.Second)
					fbMRs, fbErr := s.CodeHostMergeRequests(fbCtx, conn.ID, project, sc, state, "")
					fbCancel()
					if fbErr == nil {
						for _, mr := range fbMRs {
							appendMR(conn.Name, conn.ID, mr)
						}
					}
				}
			}
		}
		return mustToolJSON(map[string]any{
			"count":          len(all),
			"scopes":         scopes,
			"state":          state,
			"keyword":        keyword,
			"merge_requests": all,
			"errors":         errs,
		})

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
		if period != "weekly" && period != "monthly" {
			period = "daily"
		}
		start := strArg("period_start")
		end := strArg("period_end")
		if start == "" || end == "" {
			start, end = resolveReportPeriod(period, start, end)
		}
		configID := strArg("config_id")
		if configID != "" {
			if cfgs, cerr := s.ListReportConfigs(ctx); cerr == nil {
				for _, c := range cfgs {
					if c.ID == configID || strings.EqualFold(c.Name, configID) {
						configID = c.ID
						break
					}
				}
			}
		}
		dispatchRole := ""
		if allowWrite {
			dispatchRole = strArg("dispatch_bot_role")
		}
		snap, err := s.GenerateReport(ctx, GenerateReportInput{
			ConfigID:        configID,
			Title:           strArg("title"),
			PeriodStart:     start,
			PeriodEnd:       end,
			DispatchBotRole: dispatchRole,
		})
		if err != nil {
			return toolErrJSON(err)
		}
		return mustToolJSON(map[string]any{
			"snapshot_id":  snap.ID,
			"title":        snap.Title,
			"period_start": snap.PeriodStart,
			"period_end":   snap.PeriodEnd,
			"markdown":     snap.RenderedMD,
		})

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

	case "list_pending_decisions":
		st := strArg("status")
		if st == "" {
			st = "open"
		}
		decs, err := s.ListAutoRunDecisions(ctx, st, "", 30)
		if err != nil {
			return toolErrJSON(err)
		}
		return mustToolJSON(map[string]any{"count": len(decs), "decisions": decs})

	case "answer_run_decision":
		if !allowDecisionReply {
			return toolErrJSON(fmt.Errorf("当前机器人设置为只读模式，无法提交决策"))
		}
		code := strArg("code")
		answer := strArg("answer")
		cancel := boolArg("cancel", false)
		if code == "" {
			return toolErrJSON(fmt.Errorf("缺少决策编号 code（如 D1）"))
		}
		by := "bot:" + b.Name
		if sender != "" {
			by = "bot:" + b.Name + ":" + sender
		}
		dec, detail, err := s.AnswerAutoRunDecision(ctx, code, answer, by, cancel)
		if err != nil {
			return toolErrJSON(err)
		}
		return mustToolJSON(map[string]any{
			"ok":          true,
			"short_code":  dec.ShortCode,
			"status":      dec.Status,
			"answer":      dec.Answer,
			"task_title":  dec.TaskTitle,
			"run_id":      detail.Run.ID,
			"run_status":  detail.Run.Status,
		})

	case "list_external_runs_needing_feedback":
		issueRef := strArg("issue_ref")
		if issueRef != "" {
			comments, run, err := s.ListExternalRunComments(ctx, issueRef)
			if err != nil {
				return toolErrJSON(err)
			}
			totalComments := len(comments)
			commentLimit := 10
			if v, ok := args["limit"].(float64); ok && int(v) > 0 && int(v) <= 30 {
				commentLimit = int(v)
			}
			// Return comments newest-first with generous head+tail budget for the latest entries
			// so long historical initial reports never crowd out recent resume commands or re-run verdicts.
			startIdx := 0
			if len(comments) > commentLimit {
				startIdx = len(comments) - commentLimit
			}
			ordered := make([]map[string]any, 0, len(comments)-startIdx)
			for i := len(comments) - 1; i >= startIdx; i-- {
				c := comments[i]
				rankFromNewest := len(comments) - 1 - i
				content := c.Content
				if rankFromNewest < 2 {
					content = truncateHeadTailRunes(content, 3600, 2400)
				} else {
					content = truncateHeadTailRunes(content, 700, 500)
				}
				ordered = append(ordered, map[string]any{
					"id":          c.ID,
					"author_name": c.AuthorName,
					"author_type": c.AuthorType,
					"created_at":  c.CreatedAt,
					"content":     content,
				})
			}
			return mustToolJSON(map[string]any{
				"external_run": map[string]any{
					"id":             run.ID,
					"provider":       run.Provider,
					"external_key":   run.ExternalKey,
					"title":          run.Title,
					"issue_status":   run.IssueStatus,
					"run_status":     run.RunStatus,
					"agent_name":     run.AgentName,
					"task_id":        run.TaskID,
					"task_title":     run.TaskTitle,
					"web_url":        run.WebURL,
					"synced_at":      run.SyncedAt,
					"result_summary": truncateHeadTailRunes(run.ResultSummary, 800, 400),
					"error_message":  truncateRunes(run.ErrorMessage, 600),
				},
				"total_comments":    totalComments,
				"returned_comments": len(ordered),
				"newest_first":      true,
				"comments":          ordered,
			})
		}
		limit := 10
		if v, ok := args["limit"].(float64); ok && int(v) > 0 && int(v) <= 30 {
			limit = int(v)
		}
		runs, err := s.ListExternalRunsNeedingFeedback(ctx, limit)
		if err != nil {
			return toolErrJSON(err)
		}
		items := make([]map[string]any, 0, len(runs))
		for _, r := range runs {
			_, reason := externalRunFeedbackReason(r)
			items = append(items, map[string]any{
				"id":             r.ID,
				"provider":       r.Provider,
				"external_key":   r.ExternalKey,
				"title":          r.Title,
				"issue_status":   r.IssueStatus,
				"run_status":     r.RunStatus,
				"feedback_label": reason,
				"agent_name":     r.AgentName,
				"task_title":     r.TaskTitle,
				"summary":        truncateHeadTailRunes(nonEmpty(r.ResultSummary, r.ErrorMessage), 600, 400),
				"web_url":        r.WebURL,
			})
		}
		return mustToolJSON(map[string]any{"count": len(items), "external_runs": items})

	case "reply_external_run":
		if !allowWrite && !allowDecisionReply {
			return toolErrJSON(fmt.Errorf("当前机器人未开启回复权限（tool_policy=read_only）"))
		}
		issueRef := strArg("issue_ref")
		message := strArg("message")
		resume := true
		if v, ok := args["resume"].(bool); ok {
			resume = v
		}
		replyRes, run, err := s.ReplyExternalRun(ctx, issueRef, message, resume)
		if err != nil {
			return toolErrJSON(err)
		}
		return mustToolJSON(map[string]any{
			"ok":              true,
			"provider":        replyRes.Provider,
			"external_key":    replyRes.ExternalKey,
			"title":           run.Title,
			"comment_id":      replyRes.CommentID,
			"issue_status":    replyRes.IssueStatus,
			"status_changed":  replyRes.StatusChanged,
			"mentioned_agent": replyRes.MentionedAgent,
			"resume":          resume,
			"web_url":         nonEmpty(replyRes.WebURL, run.WebURL),
		})

	case "list_pending_actions":
		acts := listVisiblePendingActions(ctx, store, b.ID, sender, 20)
		return mustToolJSON(map[string]any{"count": len(acts), "pending_actions": acts})

	case "confirm_pending_action":
		if !allowWrite {
			return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限"))
		}
		act, replyMD, err := s.ConfirmBotPendingAction(ctx, b, sender, strArg("code"))
		if err != nil {
			return toolErrJSON(err)
		}
		return mustToolJSON(map[string]any{"ok": true, "code": act.ShortCode, "status": act.Status, "result_md": replyMD})

	case "cancel_pending_action":
		if !allowWrite {
			return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限"))
		}
		act, replyMD, err := s.CancelBotPendingAction(ctx, b, sender, strArg("code"))
		if err != nil {
			return toolErrJSON(err)
		}
		return mustToolJSON(map[string]any{"ok": true, "code": act.ShortCode, "status": act.Status, "result_md": replyMD})

	default:
		parsedArgs := botToolArgs{raw: args}
		if out, handled := s.executeBotTaskAndIssueTool(ctx, store, b, sender, allowWrite, name, parsedArgs); handled {
			return out
		}
		if out, handled := s.executeBotRunnerTool(ctx, store, b, sender, allowWrite, name, parsedArgs); handled {
			return out
		}
		if out, handled := s.executeBotRepoTool(ctx, store, b, sender, allowWrite, name, parsedArgs); handled {
			return out
		}
		if out, handled := s.executeBotKnowledgeReportsOrbitAgentTool(ctx, store, b, sender, allowWrite, name, parsedArgs); handled {
			return out
		}
		if out, handled := s.executeBotSystemConfigTool(ctx, store, b, sender, allowWrite, name, parsedArgs); handled {
			return out
		}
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

func listVisiblePendingActions(ctx context.Context, store *storage.Store, botID, sender string, limit int) []domain.BotPendingAction {
	senderKey := normalizeBotSenderKey(sender)
	acts, _ := store.ListBotPendingActions(ctx, botID, senderKey, "pending", limit)
	if senderKey != proactiveBotSenderKey {
		if shared, err := store.ListBotPendingActions(ctx, botID, proactiveBotSenderKey, "pending", limit); err == nil && len(shared) > 0 {
			seen := make(map[string]bool, len(acts))
			for _, a := range acts {
				seen[a.ID] = true
			}
			for _, a := range shared {
				if !seen[a.ID] {
					acts = append(acts, a)
				}
			}
		}
	}
	return acts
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
