// graph.go 实现自定义工作流的有向图（DAG + 受控循环）编排引擎。
// 核心机制与安全约束：
// 1. 波次（Wave）调度：基于忽略回边的正向可达性计算无死锁并行扇出与汇合节点；
// 2. 分支路由协议：解析 AI 输出中的 [[BRANCH:<id>]] 标记，条件不明时自动挂起交由人工裁决；
// 3. 循环次数上限与全局熔断：每条循环边按 MaxIterations（默认 3 轮）执行上限控制（支持 fail 熔断或人工审批追加轮次），
//    同时全局执行总步数受 maxTotalSteps = max(len(Steps)*10, 50) 硬上限保护，彻底杜绝死循环；
// 4. 图检查点持久化：将挂起节点、原因与循环计数编码为 HTML 注释嵌入 Transcript，支持人工决策后精确恢复图状态。
package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

const graphCheckpointPrefix = "<!-- LAGRANGIAN_GRAPH_CHECKPOINT:"
const graphCheckpointSuffix = " -->"

// graphCheckpoint 记录有向图执行挂起时的拓扑断点状态，序列化后随 Transcript 持久化，
// 使人工决策（步骤确认、循环达限审批或歧义分支裁决）完成后能精准恢复到原波次与循环计数。
type graphCheckpoint struct {
	StepID      string         `json:"step_id"`
	Reason      string         `json:"reason"` // "step_decision" | "loop_limit" | "branch_ambiguous"
	EdgeID      string         `json:"edge_id,omitempty"`
	NextTargets []string       `json:"next_targets,omitempty"`
	LoopCounts  map[string]int `json:"loop_counts,omitempty"`
}

func encodeGraphCheckpoint(cp graphCheckpoint) string {
	b, err := json.Marshal(cp)
	if err != nil {
		return ""
	}
	return graphCheckpointPrefix + string(b) + graphCheckpointSuffix
}

func parseGraphCheckpoint(transcript string) (graphCheckpoint, bool) {
	idx := strings.LastIndex(transcript, graphCheckpointPrefix)
	if idx < 0 {
		return graphCheckpoint{}, false
	}
	rest := transcript[idx+len(graphCheckpointPrefix):]
	end := strings.Index(rest, graphCheckpointSuffix)
	if end < 0 {
		return graphCheckpoint{}, false
	}
	var cp graphCheckpoint
	if err := json.Unmarshal([]byte(rest[:end]), &cp); err != nil || cp.StepID == "" {
		return graphCheckpoint{}, false
	}
	return cp, true
}

func stripGraphCheckpoints(transcript string) string {
	out := transcript
	for {
		idx := strings.Index(out, graphCheckpointPrefix)
		if idx < 0 {
			break
		}
		endRel := strings.Index(out[idx:], graphCheckpointSuffix)
		if endRel < 0 {
			break
		}
		out = out[:idx] + out[idx+endRel+len(graphCheckpointSuffix):]
	}
	return strings.TrimSpace(out)
}

// ParseBranchSelections 从 AI 输出中提取所有匹配的 [[BRANCH:<id>]] 出口选择，
// 支持按边 ID、目标节点 ID 或结束节点别名匹配，同时自动跳过被回显的模板占位符。
func ParseBranchSelections(output string, outgoing []domain.WorkflowEdge) []domain.WorkflowEdge {
	const startTag = "[[BRANCH:"
	const endTag = "]]"
	byEdgeID := map[string]domain.WorkflowEdge{}
	byTargetID := map[string]domain.WorkflowEdge{}
	for _, e := range outgoing {
		byEdgeID[strings.ToLower(strings.TrimSpace(e.ID))] = e
		toKey := strings.ToLower(strings.TrimSpace(e.To))
		if _, exists := byTargetID[toKey]; !exists {
			byTargetID[toKey] = e
		}
		if e.To == domain.WorkflowEndNodeID {
			for _, alias := range []string{"end", "done", "完成", "结束"} {
				if _, exists := byTargetID[alias]; !exists {
					byTargetID[alias] = e
				}
			}
		}
	}

	var matched []domain.WorkflowEdge
	seen := map[string]bool{}
	cursor := 0
	for {
		rel := strings.Index(output[cursor:], startTag)
		if rel < 0 {
			break
		}
		tokStart := cursor + rel + len(startTag)
		rest := output[tokStart:]
		endIdx := strings.Index(rest, endTag)
		if endIdx < 0 {
			break
		}
		rawVal := strings.TrimSpace(rest[:endIdx])
		cursor = tokStart + endIdx + len(endTag)
		if rawVal == "" || strings.Contains(rawVal, "出口编号") || strings.Contains(rawVal, "<") {
			continue
		}
		for _, part := range strings.Split(rawVal, ",") {
			key := strings.ToLower(strings.TrimSpace(part))
			if key == "" {
				continue
			}
			if e, ok := byEdgeID[key]; ok {
				if !seen[e.ID] {
					seen[e.ID] = true
					matched = append(matched, e)
				}
				continue
			}
			if e, ok := byTargetID[key]; ok {
				if !seen[e.ID] {
					seen[e.ID] = true
					matched = append(matched, e)
				}
			}
		}
	}
	return matched
}

func edgeDisplayCondition(e domain.WorkflowEdge) string {
	if strings.TrimSpace(e.Label) != "" {
		if strings.TrimSpace(e.Condition) != "" && e.Condition != e.Label {
			return fmt.Sprintf("%s（%s）", e.Label, e.Condition)
		}
		return e.Label
	}
	if strings.TrimSpace(e.Condition) != "" {
		return e.Condition
	}
	switch e.Kind {
	case "on_success":
		return "执行成功/通过时"
	case "on_failure":
		return "执行失败/未通过时"
	case "condition":
		return "满足分支条件时"
	default:
		return "直接流转"
	}
}

func buildBranchProtocolPrompt(outgoing []domain.WorkflowEdge, stepMap map[string]domain.WorkflowStep, stepNumMap map[string]int, loopCounts map[string]int) string {
	var b strings.Builder
	b.WriteString("\n[分支路由协议]\n")
	b.WriteString("本步骤完成后，请根据实际执行结果从以下候选出口中选择对应的后续路径，并在回复末尾单独一行严格输出 `[[BRANCH:出口编号]]`（如需同时触发多个出口可用英文逗号分隔）：\n")
	for _, e := range outgoing {
		cond := edgeDisplayCondition(e)
		if e.To == domain.WorkflowEndNodeID {
			b.WriteString(fmt.Sprintf("- `%s` -> 直接结束流程（正常完成）（条件：%s）\n", e.ID, cond))
			continue
		}
		targetStep := stepMap[e.To]
		targetNum := stepNumMap[e.To]
		extra := ""
		if e.IsLoop {
			maxIter := e.MaxIterations
			if maxIter <= 0 {
				maxIter = 3
			}
			used := loopCounts[e.ID]
			extra = fmt.Sprintf("；循环回跳，已用 %d/%d 轮", used, maxIter)
		}
		b.WriteString(fmt.Sprintf("- `%s` -> 步骤 %d「%s」（条件：%s%s）\n", e.ID, targetNum, targetStep.Name, cond, extra))
	}
	return b.String()
}

// buildGraphSOPSection 将步骤与有向边（条件分支、并行分叉、汇合点及多步循环）
// 编译为结构化 SOP 提示词，供 single_session 模式在单次会话中按图拓扑推进。
func buildGraphSOPSection(steps []domain.WorkflowStep, edges []domain.WorkflowEdge) (string, []domain.WorkflowStep, int) {
	stepMap := map[string]domain.WorkflowStep{}
	stepNumMap := map[string]int{}
	var execSteps []domain.WorkflowStep
	var postSteps []domain.WorkflowStep
	for _, st := range steps {
		if !st.Enabled {
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(st.Kind))
		if kind == "scope_guard" || kind == "llm_review" || kind == "deliver" {
			postSteps = append(postSteps, st)
			continue
		}
		execSteps = append(execSteps, st)
		stepMap[st.ID] = st
		stepNumMap[st.ID] = len(execSteps)
	}

	outByFrom := map[string][]domain.WorkflowEdge{}
	inFwdByTo := map[string][]domain.WorkflowEdge{}
	for _, e := range edges {
		if _, ok1 := stepMap[e.From]; !ok1 {
			continue
		}
		if e.To == domain.WorkflowEndNodeID {
			outByFrom[e.From] = append(outByFrom[e.From], e)
			continue
		}
		if _, ok2 := stepMap[e.To]; !ok2 {
			continue
		}
		outByFrom[e.From] = append(outByFrom[e.From], e)
		if !e.IsLoop {
			inFwdByTo[e.To] = append(inFwdByTo[e.To], e)
		}
	}

	var b strings.Builder
	b.WriteString("\n# 工作流拓扑与流转规则（请在本次会话中严格按以下流程图执行，并在最终结果中逐项汇报每步及每轮循环结果）\n")

	var entryNames []string
	for _, st := range execSteps {
		if len(inFwdByTo[st.ID]) == 0 {
			entryNames = append(entryNames, fmt.Sprintf("步骤 %d「%s」", stepNumMap[st.ID], st.Name))
		}
	}
	if len(entryNames) > 0 {
		b.WriteString("- 入口步骤：" + strings.Join(entryNames, "、") + "\n")
	}

	for _, st := range execSteps {
		num := stepNumMap[st.ID]
		b.WriteString(fmt.Sprintf("\n## 步骤 %d：%s\n", num, st.Name))
		if len(inFwdByTo[st.ID]) > 1 {
			var parents []string
			for _, ie := range inFwdByTo[st.ID] {
				parents = append(parents, fmt.Sprintf("步骤 %d「%s」", stepNumMap[ie.From], stepMap[ie.From].Name))
			}
			b.WriteString(fmt.Sprintf("（汇合节点：需等待上游已触发分支 [%s] 全部完成后再执行本步。）\n", strings.Join(parents, " + ")))
		}
		if strings.TrimSpace(st.Prompt) != "" {
			b.WriteString(strings.TrimSpace(st.Prompt) + "\n")
		}
		if len(st.Commands) > 0 {
			b.WriteString("需执行的命令：\n```bash\n" + strings.Join(st.Commands, "\n") + "\n```\n")
		}
		if st.OnFailure == "continue" {
			b.WriteString("（本步若出现异常，记录事实后继续执行后续步骤，不要中途放弃。）\n")
		}

		outs := outByFrom[st.ID]
		if len(outs) > 0 {
			allAlways := true
			for _, e := range outs {
				if e.Kind != "" && e.Kind != "always" {
					allAlways = false
					break
				}
			}
			if len(outs) > 1 && allAlways {
				b.WriteString("流转规则（并行分叉，需同时推进以下全部下游分支）：\n")
			} else {
				b.WriteString("流转规则：\n")
			}
			for _, e := range outs {
				cond := edgeDisplayCondition(e)
				if e.To == domain.WorkflowEndNodeID {
					b.WriteString(fmt.Sprintf("  - 若满足「%s」→ 直接结束流程（正常完成）\n", cond))
					continue
				}
				tNum := stepNumMap[e.To]
				tName := stepMap[e.To].Name
				if e.IsLoop {
					maxIter := e.MaxIterations
					if maxIter <= 0 {
						maxIter = 3
					}
					limitAction := "达到上限后请使用 [[NEED_DECISION]] 挂起向用户发起人工决策"
					if e.OnLimit == "fail" {
						limitAction = "达到上限后停止循环并如实汇报失败原因"
					}
					b.WriteString(fmt.Sprintf("  - [循环回跳] 若满足「%s」→ 跳回 步骤 %d「%s」重新执行（最多循环 %d 轮；%s）\n",
						cond, tNum, tName, maxIter, limitAction))
				} else {
					b.WriteString(fmt.Sprintf("  - 若满足「%s」→ 进入 步骤 %d「%s」\n", cond, tNum, tName))
				}
			}
		} else {
			b.WriteString("流转规则：本分支结束。\n")
		}
	}
	return b.String(), postSteps, len(execSteps)
}

// executeCustomGraph 在 per_step 模式下按波次执行有向工作流图，
// 支持真正并发的扇出与无死锁汇合、AI 条件分支路由、单边循环上限控制与全局步数熔断。
func executeCustomGraph(parentCtx context.Context, budget *execBudget, timeoutSec int, c domain.RunContract, opts ExecuteOptions) ExecuteOutcome {
	stageKeys := CustomStepStageKeys(c.Steps)
	outcome := ExecuteOutcome{
		Status:       "running",
		WorkBranch:   opts.Run.WorkBranch,
		WorktreePath: opts.Run.WorktreePath,
		Stages:       make([]domain.AutoRunStage, 0, len(stageKeys)),
	}
	for i, key := range stageKeys {
		outcome.Stages = append(outcome.Stages, domain.AutoRunStage{
			RunID:  opts.Run.ID,
			Seq:    i + 1,
			Stage:  key,
			Status: "pending",
		})
	}

	var stateMu sync.Mutex

	emitAt := func(idx int, status, summary, logText string, start, fin *time.Time) {
		stateMu.Lock()
		defer stateMu.Unlock()
		if idx < 0 || idx >= len(outcome.Stages) {
			return
		}
		st := outcome.Stages[idx]
		st.Status = status
		st.Summary = summary
		if logText != "" {
			st.OutputLog = truncateText(logText, 12000)
		}
		if start != nil {
			st.StartedAt = start
		}
		if fin != nil {
			st.FinishedAt = fin
		}
		outcome.Stages[idx] = st
		outcome.CurrentStage = st.Stage
		if opts.OnStage != nil {
			opts.OnStage(st)
		}
	}

	allocStageSlot := func(stepID string, stepIdx int, stepName string, round int) (int, string) {
		stateMu.Lock()
		defer stateMu.Unlock()
		if round <= 1 {
			return stepIdx, stageKeys[stepIdx]
		}
		title := fmt.Sprintf("%d. %s (第%d轮)", stepIdx+1, stepName, round)
		seq := len(outcome.Stages) + 1
		outcome.Stages = append(outcome.Stages, domain.AutoRunStage{
			RunID:  opts.Run.ID,
			Seq:    seq,
			Stage:  title,
			Status: "pending",
		})
		return len(outcome.Stages) - 1, title
	}

	failRun := func(stageIdx int, summary, logText string) ExecuteOutcome {
		now := time.Now().UTC()
		emitAt(stageIdx, "failed", summary, logText, nil, &now)
		stateMu.Lock()
		defer stateMu.Unlock()
		outcome.Status = "failed"
		if budget.Exhausted(parentCtx.Err()) {
			outcome.ErrorMsg = fmt.Sprintf("执行超时（上限 %ds）：%s", timeoutSec, summary)
		} else if errors.Is(parentCtx.Err(), context.Canceled) {
			outcome.Status = "canceled"
			outcome.ErrorMsg = "任务已手动取消"
		} else {
			outcome.ErrorMsg = summary
		}
		return outcome
	}

	prepCtx, stopPrep := budget.Start(parentCtx, 0)
	ws := initWorkspaceSet(prepCtx, opts, c)
	defer ws.cleanupTemp()
	workDir := ws.RootDir

	if c.WorkspaceMode == "worktree" && len(ws.Repos) > 0 {
		branch, wtPath, _, werr := ws.prepareWorktrees(prepCtx, opts, outcome.WorkBranch)
		if werr != nil {
			stopPrep()
			return failRun(0, werr.Error(), werr.Error())
		}
		outcome.WorkBranch = branch
		outcome.WorktreePath = wtPath
		outcome.RepoResults = ws.toRepoTargets()
		workDir = ws.RootDir
		if opts.OnWorkspaceReady != nil {
			opts.OnWorkspaceReady(branch, wtPath, outcome.RepoResults)
		}
	}
	wsDesc := ws.describeForPrompt(prepCtx)
	stopPrep()

	var contextDoc strings.Builder
	contextDoc.WriteString("# 自定义工作流执行上下文\n")
	contextDoc.WriteString("- 场景模板: " + opts.Template.Name + " (" + opts.Template.ID + ")\n")
	contextDoc.WriteString("- 工作区模式: " + c.WorkspaceMode + "\n")
	if strings.TrimSpace(c.TargetEnv) != "" {
		contextDoc.WriteString("- 目标环境: " + strings.TrimSpace(c.TargetEnv) + "\n")
	}
	if strings.TrimSpace(c.Goal) != "" {
		contextDoc.WriteString("- 任务目标: " + c.Goal + "\n")
	}
	if strings.TrimSpace(c.AcceptanceCriteria) != "" {
		contextDoc.WriteString("- 验收标准: " + c.AcceptanceCriteria + "\n")
	}
	if len(c.ReferenceAnchors) > 0 {
		contextDoc.WriteString("- 参考锚点:\n")
		for _, a := range c.ReferenceAnchors {
			contextDoc.WriteString("  - " + a + "\n")
		}
	}
	if opts.ExtraContext != "" {
		contextDoc.WriteString("\n" + opts.ExtraContext + "\n")
	}
	contextDoc.WriteString(wsDesc)
	if resolvedBlock := formatResolvedDecisions(opts.ResolvedDecisions); resolvedBlock != "" {
		contextDoc.WriteString(resolvedBlock + "\n")
	}

	// Build graph indices
	stepMap := make(map[string]domain.WorkflowStep, len(c.Steps))
	stepIdxMap := make(map[string]int, len(c.Steps))
	stepNumMap := make(map[string]int, len(c.Steps))
	for i, st := range c.Steps {
		stepMap[st.ID] = st
		stepIdxMap[st.ID] = i
		stepNumMap[st.ID] = i + 1
		if !st.Enabled {
			now := time.Now().UTC()
			emitAt(i, "skipped", "该步骤已关闭，跳过", "", &now, &now)
		}
	}

	outEdges := map[string][]domain.WorkflowEdge{}
	fwdAdj := map[string][]string{}
	inFwdCount := map[string]int{}
	edgeByID := map[string]domain.WorkflowEdge{}

	for _, e := range c.Edges {
		fromSt, ok1 := stepMap[e.From]
		if !ok1 || !fromSt.Enabled {
			continue
		}
		if e.To == domain.WorkflowEndNodeID {
			e.IsLoop = false
			outEdges[e.From] = append(outEdges[e.From], e)
			edgeByID[e.ID] = e
			continue
		}
		toSt, ok2 := stepMap[e.To]
		if !ok2 || !toSt.Enabled {
			continue
		}
		outEdges[e.From] = append(outEdges[e.From], e)
		edgeByID[e.ID] = e
		if !e.IsLoop {
			fwdAdj[e.From] = append(fwdAdj[e.From], e.To)
			inFwdCount[e.To]++
		}
	}

	// 预计算忽略回边（IsLoop=false）的正向可达性，用于在波次调度中延迟仍被其他待执行节点上游阻塞的汇合点，确保并行汇合无死锁。
	canReachForward := func(src, dst string) bool {
		if src == dst {
			return false
		}
		visited := map[string]bool{src: true}
		queue := []string{src}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, nxt := range fwdAdj[cur] {
				if nxt == dst {
					return true
				}
				if !visited[nxt] {
					visited[nxt] = true
					queue = append(queue, nxt)
				}
			}
		}
		return false
	}

	var stepTranscript strings.Builder
	cleanResume := stripGraphCheckpoints(opts.ResumeTranscript)
	if cleanResume != "" {
		stepTranscript.WriteString(cleanResume + "\n\n")
	}

	appendTranscript := func(stageTitle, status, body string) {
		stateMu.Lock()
		defer stateMu.Unlock()
		stepTranscript.WriteString(fmt.Sprintf("## %s [%s]\n", stageTitle, status))
		if strings.TrimSpace(body) != "" {
			stepTranscript.WriteString(truncateText(strings.TrimSpace(body), 4000) + "\n\n")
		} else {
			stepTranscript.WriteString("(无输出)\n\n")
		}
	}
	readTranscript := func() string {
		stateMu.Lock()
		defer stateMu.Unlock()
		return stepTranscript.String()
	}

	loopCounts := map[string]int{}
	loopLimitBonus := map[string]int{}
	execCount := map[string]int{}
	var lastDiffBody string
	hadSoftFailure := false

	// Determine initial pending frontier (supporting resume from graph checkpoint)
	var pending []string
	if cp, hasCP := parseGraphCheckpoint(opts.ResumeTranscript); hasCP && len(opts.ResolvedDecisions) > 0 {
		for k, v := range cp.LoopCounts {
			loopCounts[k] = v
		}
		lastAns := strings.TrimSpace(opts.ResolvedDecisions[len(opts.ResolvedDecisions)-1].Answer)
		lowerAns := strings.ToLower(lastAns)
		switch cp.Reason {
		case "loop_limit":
			exitKeywords := []string{"跳出", "继续下游", "下一步", "结束循环", "exit", "skip", "break"}
			wantExit := false
			for _, kw := range exitKeywords {
				if strings.Contains(lowerAns, kw) {
					wantExit = true
					break
				}
			}
			if wantExit {
				for _, nt := range cp.NextTargets {
					if nt != "" && nt != domain.WorkflowEndNodeID {
						pending = append(pending, nt)
					}
				}
			} else if le, ok := edgeByID[cp.EdgeID]; ok {
				baseMax := le.MaxIterations
				if baseMax <= 0 {
					baseMax = 3
				}
				loopCounts[le.ID]++
				if loopCounts[le.ID] > baseMax {
					loopLimitBonus[le.ID] = loopCounts[le.ID] - baseMax
				}
				pending = append(pending, le.To)
			} else {
				pending = append(pending, cp.StepID)
			}
		case "branch_ambiguous":
			outs := outEdges[cp.StepID]
			picked := ""
			// Match by 1-based option number, edge ID, target ID, or target name/label
			for idx, e := range outs {
				tName := stepMap[e.To].Name
				if e.To == domain.WorkflowEndNodeID {
					tName = "完成"
				}
				if lastAns == fmt.Sprintf("%d", idx+1) ||
					strings.Contains(lowerAns, strings.ToLower(e.ID)) ||
					strings.Contains(lowerAns, strings.ToLower(e.To)) ||
					(tName != "" && strings.Contains(lastAns, tName)) ||
					(e.Label != "" && strings.Contains(lastAns, e.Label)) {
					picked = e.To
					if e.IsLoop {
						loopCounts[e.ID]++
					}
					break
				}
			}
			if picked != "" {
				if picked != domain.WorkflowEndNodeID {
					pending = append(pending, picked)
				}
			} else if len(outs) > 0 && outs[0].To != domain.WorkflowEndNodeID {
				pending = append(pending, outs[0].To)
			}
		default: // "step_decision"
			pending = append(pending, cp.StepID)
		}
	} else {
		for _, st := range c.Steps {
			if st.Enabled && inFwdCount[st.ID] == 0 {
				pending = append(pending, st.ID)
			}
		}
		if len(pending) == 0 {
			for _, st := range c.Steps {
				if st.Enabled {
					pending = append(pending, st.ID)
					break
				}
			}
		}
	}

	// 全局总执行步数安全熔断上限：即便存在多条合法循环边交叉回跳，也绝不允许超过该阈值。
	maxTotalSteps := len(c.Steps) * 10
	if maxTotalSteps < 50 {
		maxTotalSteps = 50
	}
	totalExecs := 0

	type nodeExecResult struct {
		stepID        string
		stageIdx      int
		stageTitle    string
		passed        bool
		output        string
		aborted       bool
		abortSummary  string
		abortLog      string
		pendingDec    *domain.PendingDecisionPrompt
		selectedEdges []domain.WorkflowEdge
		ambiguous     bool
	}

	runSingleNode := func(stepID string) (res nodeExecResult) {
		step := stepMap[stepID]
		sIdx := stepIdxMap[stepID]
		stateMu.Lock()
		execCount[stepID]++
		round := execCount[stepID]
		stateMu.Unlock()

		stageIdx, stageTitle := allocStageSlot(stepID, sIdx, step.Name, round)
		stStart := time.Now().UTC()
		emitAt(stageIdx, "running", "执行中…", "", &stStart, nil)

		res = nodeExecResult{
			stepID:     stepID,
			stageIdx:   stageIdx,
			stageTitle: stageTitle,
		}

		envKey := ResolveStepEnvLockKey(step, c.TargetEnv)
		envMode := ResolveStepEnvLockMode(step)
		releaseLock, lerr := acquireStepEnvLock(parentCtx, opts, envKey, envMode, stageTitle, func(waitMsg string) {
			emitAt(stageIdx, "running", waitMsg, "", &stStart, nil)
		})
		if lerr != nil {
			res.aborted = true
			res.abortSummary = "等待环境锁中断: " + lerr.Error()
			res.abortLog = readTranscript()
			return res
		}
		defer func() { releaseLock(res.pendingDec != nil) }()

		if envKey != "" {
			emitAt(stageIdx, "running", fmt.Sprintf("已获取环境锁：%s，执行中…", envKey), "", &stStart, nil)
		}

		stepCtx, stopStep := budget.Start(parentCtx, step.TimeoutSec)
		defer stopStep()

		outs := outEdges[stepID]
		hasFailEdge := false
		hasCondEdge := false
		for _, e := range outs {
			if e.Kind == "on_failure" {
				hasFailEdge = true
			}
			if e.Kind != "" && e.Kind != "always" {
				hasCondEdge = true
			}
		}

		onFailure := strings.ToLower(strings.TrimSpace(step.OnFailure))
		if onFailure == "" {
			onFailure = "abort"
		}

		handleFail := func(summary, logText string) nodeExecResult {
			appendTranscript(stageTitle, "FAILED", summary+"\n"+logText)
			now := time.Now().UTC()
			if hasFailEdge {
				emitAt(stageIdx, "failed", summary+"（按失败分支流转）", logText, &stStart, &now)
				res.passed = false
				res.output = logText
				return res
			}
			if onFailure == "continue" {
				stateMu.Lock()
				hadSoftFailure = true
				stateMu.Unlock()
				emitAt(stageIdx, "failed", summary+"（已记录并继续下游）", logText, &stStart, &now)
				res.passed = false
				res.output = logText
				return res
			}
			res.passed = false
			res.aborted = true
			res.abortSummary = summary
			res.abortLog = logText
			return res
		}

		switch strings.ToLower(strings.TrimSpace(step.Kind)) {
		case "agent_prompt":
			hooks := getRunExecHooks(stepCtx)
			hooks.prepareStepSession(stageTitle, step.SessionMode)
			if step.InactivityTimeoutSec > 0 {
				stepCtx = withStepInactivityOverride(stepCtx, time.Duration(step.InactivityTimeoutSec)*time.Second)
			}
			var promptBuf strings.Builder
			if strings.TrimSpace(c.PromptTemplate) != "" {
				promptBuf.WriteString(strings.TrimSpace(c.PromptTemplate) + "\n\n")
			}
			promptBuf.WriteString(contextDoc.String() + "\n")
			if artBlock := hooks.artifactsStore().DescribeForPrompt(c.WorkspaceMode); artBlock != "" {
				promptBuf.WriteString(artBlock + "\n")
			}
			if tr := readTranscript(); tr != "" {
				promptBuf.WriteString("# 前序步骤执行结果（摘要，完整内容见上方暂存目录落盘文件）\n" + truncateText(tr, 8000) + "\n")
			}
			promptBuf.WriteString(fmt.Sprintf("[当前步骤：%s]\n", stageTitle))
			if strings.TrimSpace(step.Prompt) != "" {
				promptBuf.WriteString(strings.TrimSpace(step.Prompt))
			} else {
				promptBuf.WriteString("请结合上下文和前序步骤输出完成本步骤，并输出清晰简明的中文结论。")
			}
			if hasCondEdge {
				stateMu.Lock()
				lcSnap := make(map[string]int, len(loopCounts))
				for k, v := range loopCounts {
					lcSnap[k] = v
				}
				stateMu.Unlock()
				promptBuf.WriteString(buildBranchProtocolPrompt(outs, stepMap, stepNumMap, lcSnap))
			}
			promptBuf.WriteString("\n" + decisionProtocolPrompt)

			out, err := invokeAgentCLIStream(stepCtx, opts.Runner, workDir, promptBuf.String(), func(live string) {
				emitAt(stageIdx, "running", fmt.Sprintf("AI 执行中（实时日志 %d 字符）…", len([]rune(live))), truncateTail(live, 12000), &stStart, nil)
			})
			if err != nil {
				return handleFail("AI 执行失败: "+err.Error(), out)
			}
			if dec, needsDec := detectDecisionFromOutput(stepCtx, opts, stageTitle, out); needsDec {
				stateMu.Lock()
				lcSnap := make(map[string]int, len(loopCounts))
				for k, v := range loopCounts {
					lcSnap[k] = v
				}
				stateMu.Unlock()
				dec.StageSeq = sIdx
				dec.StageName = stageTitle
				dec.Transcript = readTranscript() + "\n" + encodeGraphCheckpoint(graphCheckpoint{
					StepID:     stepID,
					Reason:     "step_decision",
					LoopCounts: lcSnap,
				})
				now := time.Now().UTC()
				emitAt(stageIdx, "waiting_input", "等待人工决策："+truncateLine(dec.Question, 60), out, &stStart, &now)
				res.pendingDec = dec
				res.output = strings.TrimSpace(out)
				return res
			}

			trimmedOut := strings.TrimSpace(out)
			stateMu.Lock()
			outcome.OutputMD = trimmedOut
			stateMu.Unlock()

			// Optional attached shell verification commands
			if len(step.Commands) > 0 {
				var cmdLog strings.Builder
				cmdLog.WriteString(trimmedOut + "\n\n--- 附加校验命令 ---\n")
				allOK := true
				var failedCmd, failedOut string
				for _, cmdStr := range step.Commands {
					cOut, cErr := runShellCommand(stepCtx, workDir, cmdStr)
					cmdLog.WriteString(fmt.Sprintf("$ %s\n%s\n", cmdStr, truncateText(cOut, 3000)))
					if cErr != nil {
						allOK = false
						failedCmd = cmdStr
						failedOut = cOut
						break
					}
				}
				if !allOK {
					return handleFail(fmt.Sprintf("附加校验命令失败：%s", failedCmd), cmdLog.String()+"\n"+failedOut)
				}
				trimmedOut = cmdLog.String()
			}

			savedPath := hooks.artifactsStore().SaveStepOutput(sIdx+1, stageTitle, "PASSED", trimmedOut)
			trBody := trimmedOut
			if savedPath != "" {
				trBody = fmt.Sprintf("[完整输出已落盘: `%s`（%d 字符）]\n%s", savedPath, len([]rune(trimmedOut)), trimmedOut)
			}
			appendTranscript(stageTitle, "PASSED", trBody)
			now := time.Now().UTC()
			emitAt(stageIdx, "passed", fmt.Sprintf("AI 执行完成（输出 %d 字符）", len([]rune(trimmedOut))), trimmedOut, &stStart, &now)
			res.passed = true
			res.output = trimmedOut

			if hasCondEdge {
				picked := ParseBranchSelections(trimmedOut, outs)
				if len(picked) > 0 {
					res.selectedEdges = picked
				} else {
					// Fallback to explicit "always" edge if any; otherwise flag branch ambiguity
					for _, e := range outs {
						if e.Kind == "" || e.Kind == "always" {
							res.selectedEdges = append(res.selectedEdges, e)
						}
					}
					if len(res.selectedEdges) == 0 {
						res.ambiguous = true
					}
				}
			}
			return res

		case "shell_cmd":
			if len(step.Commands) == 0 {
				now := time.Now().UTC()
				emitAt(stageIdx, "skipped", "未配置命令，跳过", "", &stStart, &now)
				res.passed = true
				return res
			}
			var cmdLog strings.Builder
			allOK := true
			var failedCmd string
			for _, cmdStr := range step.Commands {
				cOut, cErr := runShellCommand(stepCtx, workDir, cmdStr)
				cmdLog.WriteString(fmt.Sprintf("$ %s\n%s\n", cmdStr, truncateText(cOut, 3000)))
				if cErr != nil {
					allOK = false
					failedCmd = cmdStr
					break
				}
			}
			if !allOK {
				return handleFail(fmt.Sprintf("命令失败：%s", failedCmd), cmdLog.String())
			}
			appendTranscript(stageTitle, "PASSED", cmdLog.String())
			now := time.Now().UTC()
			emitAt(stageIdx, "passed", fmt.Sprintf("全部 %d 条命令执行通过", len(step.Commands)), cmdLog.String(), &stStart, &now)
			res.passed = true
			res.output = cmdLog.String()
			return res

		case "scope_guard":
			ok, summary, df, dl, db := ws.evaluateScopeGuard(stepCtx, c)
			stateMu.Lock()
			outcome.DiffFiles, outcome.DiffLines, outcome.DiffSummary = df, dl, summary
			outcome.RepoResults = ws.toRepoTargets()
			lastDiffBody = db
			stateMu.Unlock()
			if !ok {
				return handleFail("范围守卫拦截："+summary, db)
			}
			appendTranscript(stageTitle, "PASSED", summary)
			now := time.Now().UTC()
			emitAt(stageIdx, "passed", summary, db, &stStart, &now)
			res.passed = true
			res.output = db
			return res

		case "llm_review":
			if opts.OnReview == nil {
				stateMu.Lock()
				outcome.ReviewPassed = true
				stateMu.Unlock()
				now := time.Now().UTC()
				emitAt(stageIdx, "skipped", "未注入大模型审校器，跳过", "", &stStart, &now)
				res.passed = true
				return res
			}
			reviewContract := c
			if strings.TrimSpace(step.Prompt) != "" {
				reviewContract.AcceptanceCriteria = strings.TrimSpace(reviewContract.AcceptanceCriteria + "\n\n" + step.Prompt)
			}
			stateMu.Lock()
			ds, lb, om := outcome.DiffSummary, lastDiffBody, outcome.OutputMD
			stateMu.Unlock()
			revInput := readTranscript()
			if strings.TrimSpace(revInput) == "" {
				revInput = om
			}
			revOK, revMD := opts.OnReview(stepCtx, reviewContract, ds, lb, revInput)
			stateMu.Lock()
			outcome.ReviewPassed = revOK
			outcome.ReviewMD = revMD
			if strings.TrimSpace(outcome.OutputMD) == "" && strings.TrimSpace(revMD) != "" {
				outcome.OutputMD = revMD
			}
			stateMu.Unlock()
			if !revOK {
				return handleFail("大模型审校未通过", revMD)
			}
			appendTranscript(stageTitle, "PASSED", revMD)
			now := time.Now().UTC()
			emitAt(stageIdx, "passed", "大模型汇总/审校通过", revMD, &stStart, &now)
			res.passed = true
			res.output = revMD
			return res

		case "deliver":
			if c.WorkspaceMode == "readonly" {
				now := time.Now().UTC()
				emitAt(stageIdx, "passed", "只读执行结论已归档（零代码改动）", "", &stStart, &now)
				res.passed = true
				return res
			}
			policy := strings.TrimSpace(step.DeliveryPolicy)
			if policy == "" {
				policy = strings.TrimSpace(opts.Run.DeliveryPolicy)
			}
			if policy == "" {
				policy = opts.Template.DeliveryPolicy
			}
			stateMu.Lock()
			rp, rm := outcome.ReviewPassed, outcome.ReviewMD
			stateMu.Unlock()
			primarySHA, deliverLog, derr := ws.deliverChanges(stepCtx, opts.Template.ID, c.Goal, policy, rp, rm)
			if derr != nil {
				return handleFail(derr.Error(), deliverLog)
			}
			stateMu.Lock()
			outcome.CommitSHA = primarySHA
			outcome.RepoResults = ws.toRepoTargets()
			stateMu.Unlock()
			now := time.Now().UTC()
			emitAt(stageIdx, "passed", deliverLog, deliverLog, &stStart, &now)
			res.passed = true
			res.output = deliverLog
			return res

		default:
			now := time.Now().UTC()
			emitAt(stageIdx, "skipped", fmt.Sprintf("未识别的步骤类型 %q，跳过", step.Kind), "", &stStart, &now)
			res.passed = true
			return res
		}
	}

	// Wave-based graph execution loop
	for len(pending) > 0 {
		if parentCtx.Err() != nil || budget.Exhausted(nil) {
			return failRun(0, "执行上下文已取消或超时", readTranscript())
		}

		// Deduplicate pending preserving order
		uniqPending := make([]string, 0, len(pending))
		seenP := map[string]bool{}
		for _, id := range pending {
			if id != "" && !seenP[id] {
				seenP[id] = true
				uniqPending = append(uniqPending, id)
			}
		}

		// 从去重后的 pending 集合中筛选本波次就绪节点：
		// 只要节点不被同集合中任何其他节点正向可达，即可立即并发执行；其余汇合节点延后至下一波次。
		var wave []string
		var deferred []string
		for _, id := range uniqPending {
			blockedBySibling := false
			for _, other := range uniqPending {
				if other != id && canReachForward(other, id) {
					blockedBySibling = true
					break
				}
			}
			if blockedBySibling {
				deferred = append(deferred, id)
			} else {
				wave = append(wave, id)
			}
		}
		if len(wave) == 0 {
			wave = uniqPending
			deferred = nil
		}

		totalExecs += len(wave)
		if totalExecs > maxTotalSteps {
			return failRun(0, fmt.Sprintf("工作流总执行步数超过安全上限（%d 步），已自动熔断防止死循环", maxTotalSteps), readTranscript())
		}

		results := make([]nodeExecResult, len(wave))
		if len(wave) == 1 {
			results[0] = runSingleNode(wave[0])
		} else {
			var wg sync.WaitGroup
			for idx, id := range wave {
				wg.Add(1)
				go func(pos int, sid string) {
					defer wg.Done()
					results[pos] = runSingleNode(sid)
				}(idx, id)
			}
			wg.Wait()
		}

		nextPending := append([]string{}, deferred...)
		for _, r := range results {
			if r.aborted {
				return failRun(r.stageIdx, r.abortSummary, r.abortLog)
			}
			if r.pendingDec != nil {
				outcome.Status = "waiting_input"
				if r.output != "" {
					outcome.OutputMD = r.output
				}
				outcome.PendingDecision = r.pendingDec
				return outcome
			}

			outs := outEdges[r.stepID]
			if len(outs) == 0 {
				continue
			}

			// Determine which outgoing edges fire
			var fired []domain.WorkflowEdge
			if r.ambiguous {
				var optLabels []string
				for _, e := range outs {
					if e.To == domain.WorkflowEndNodeID {
						optLabels = append(optLabels, fmt.Sprintf("直接结束流程（正常完成）（%s）", edgeDisplayCondition(e)))
					} else {
						optLabels = append(optLabels, fmt.Sprintf("进入步骤「%s」（%s）", stepMap[e.To].Name, edgeDisplayCondition(e)))
					}
				}
				cpStr := encodeGraphCheckpoint(graphCheckpoint{
					StepID:     r.stepID,
					Reason:     "branch_ambiguous",
					LoopCounts: loopCounts,
				})
				now := time.Now().UTC()
				emitAt(r.stageIdx, "waiting_input", "分支选择未明确，等待人工决定下游方向", r.output, nil, &now)
				outcome.Status = "waiting_input"
				outcome.PendingDecision = &domain.PendingDecisionPrompt{
					StageSeq:   stepIdxMap[r.stepID],
					StageName:  r.stageTitle,
					Question:   fmt.Sprintf("步骤「%s」存在多个条件分支，AI 未明确指定出口，请选择下一步执行方向：", stepMap[r.stepID].Name),
					Options:    optLabels,
					Transcript: readTranscript() + "\n" + cpStr,
				}
				return outcome
			} else if len(r.selectedEdges) > 0 {
				fired = r.selectedEdges
			} else {
				for _, e := range outs {
					switch e.Kind {
					case "", "always":
						if r.passed {
							fired = append(fired, e)
						}
					case "on_success":
						if r.passed {
							fired = append(fired, e)
						}
					case "on_failure":
						if !r.passed {
							fired = append(fired, e)
						}
					case "condition":
						if r.passed {
							fired = append(fired, e)
						}
					}
				}
			}

			for _, e := range fired {
				// 循环边上限守卫：默认上限 3 轮（允许人工审批按 loopLimitBonus 逐轮追加）；
				// 达限后按 OnLimit="fail" 直接熔断，或默认挂起为 waiting_input 交由人工选择继续/跳出。
				if e.IsLoop {
					maxIter := e.MaxIterations
					if maxIter <= 0 {
						maxIter = 3
					}
					maxIter += loopLimitBonus[e.ID]
					if loopCounts[e.ID] >= maxIter {
						if e.OnLimit == "fail" {
							return failRun(r.stageIdx, fmt.Sprintf("循环回跳「%s → %s」已达到最大轮次上限（%d 次），按配置自动熔断",
								stepMap[e.From].Name, stepMap[e.To].Name, maxIter), readTranscript())
						}
						// Default: pause as waiting_input for human decision
						var nonLoopTargets []string
						for _, alt := range outs {
							if !alt.IsLoop {
								nonLoopTargets = append(nonLoopTargets, alt.To)
							}
						}
						cpStr := encodeGraphCheckpoint(graphCheckpoint{
							StepID:      r.stepID,
							Reason:      "loop_limit",
							EdgeID:      e.ID,
							NextTargets: nonLoopTargets,
							LoopCounts:  loopCounts,
						})
						optsList := []string{"继续追加一轮循环"}
						if len(nonLoopTargets) > 0 && nonLoopTargets[0] != domain.WorkflowEndNodeID {
							optsList = append(optsList, fmt.Sprintf("跳出循环，直接进入「%s」", stepMap[nonLoopTargets[0]].Name))
						} else {
							optsList = append(optsList, "跳出循环并结束当前流程")
						}
						now := time.Now().UTC()
						emitAt(r.stageIdx, "waiting_input", fmt.Sprintf("循环已达上限（%d 次），等待人工决策", maxIter), r.output, nil, &now)
						outcome.Status = "waiting_input"
						outcome.PendingDecision = &domain.PendingDecisionPrompt{
							StageSeq:   stepIdxMap[r.stepID],
							StageName:  r.stageTitle,
							Question:   fmt.Sprintf("循环「%s → %s」已达到最大轮次上限（%d 次），请选择如何处理：", stepMap[e.From].Name, stepMap[e.To].Name, maxIter),
							Options:    optsList,
							Transcript: readTranscript() + "\n" + cpStr,
						}
						return outcome
					}
					loopCounts[e.ID]++
				}
				if e.To == domain.WorkflowEndNodeID {
					continue
				}
				nextPending = append(nextPending, e.To)
			}
		}

		pending = nextPending
	}

	if c.WorkspaceMode == "worktree" && len(ws.Repos) > 0 {
		syncCtx, stopSync := budget.Start(parentCtx, 0)
		syncBr, syncSHA, syncDiff := ws.syncRepoStates(syncCtx)
		stopSync()
		if syncBr != "" {
			outcome.WorkBranch = syncBr
		}
		if outcome.CommitSHA == "" && syncSHA != "" {
			outcome.CommitSHA = syncSHA
		}
		if strings.TrimSpace(outcome.DiffSummary) == "" && syncDiff != "" {
			outcome.DiffSummary = syncDiff
		}
		outcome.RepoResults = ws.toRepoTargets()
	}
	if strings.TrimSpace(outcome.OutputMD) == "" {
		if tr := readTranscript(); tr != "" {
			outcome.OutputMD = strings.TrimSpace(tr)
		}
	}
	if outcome.Status == "running" {
		if hadSoftFailure || (outcome.ReviewMD != "" && !outcome.ReviewPassed) {
			outcome.Status = "needs_review"
		} else {
			outcome.Status = "succeeded"
		}
	}
	return outcome
}
