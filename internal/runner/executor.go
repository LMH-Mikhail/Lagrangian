// Package runner implements the shared 7x24 autonomous task execution pipeline
// used by both lagrangian-server (local_runner) and lagrangian-agent (remote_worker).
// It enforces isolated git worktrees, read-only zero-modification checks, path
// whitelists/blacklists, diff thresholds, TDD reproduction checks, verification
// command gates with bounded auto-fix rounds, and protected-branch redlines.
package runner

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

type StageUpdateFunc func(stage domain.AutoRunStage)
type WorkspaceReadyFunc func(workBranch, worktreePath string, repos []domain.RunRepoTarget)
type ReviewFunc func(ctx context.Context, contract domain.RunContract, diffSummary, diffBody, outputMD string) (passed bool, reviewMD string)
type DetectDecisionFunc func(ctx context.Context, stageName, output string) (*domain.PendingDecisionPrompt, bool)

type ExecuteOptions struct {
	Run               domain.AutoRun
	Template          domain.WorkflowTemplate
	Runner            domain.AgentRunner
	ExtraContext      string
	StagedFiles       []domain.RunStagedFile
	WorktreeBaseDir   string
	ResumeFromSeq     int
	ResumeTranscript  string
	ResolvedDecisions []domain.AutoRunDecision
	InactivityTimeout time.Duration
	CLISessionID      string
	SteerCh           <-chan domain.AutoRunSteer
	OnStage           StageUpdateFunc
	OnWorkspaceReady  WorkspaceReadyFunc
	OnReview          ReviewFunc
	OnDetectDecision  DetectDecisionFunc
	OnSessionID       func(sessionID string)
	OnEvent           func(ev domain.AutoRunEvent)
	OnHeartbeat       func()
	EnvLocks          *EnvLockCallbacks
}

type ExecuteOutcome struct {
	Status          string                        `json:"status"` // "succeeded" | "needs_review" | "waiting_input" | "failed" | "canceled" | "steered"
	CurrentStage    string                        `json:"current_stage"`
	WorkBranch      string                        `json:"work_branch"`
	WorktreePath    string                        `json:"worktree_path"`
	FixRoundsUsed   int                           `json:"fix_rounds_used"`
	CommitSHA       string                        `json:"commit_sha"`
	DiffSummary     string                        `json:"diff_summary"`
	DiffFiles       int                           `json:"diff_files"`
	DiffLines       int                           `json:"diff_lines"`
	OutputMD        string                        `json:"output_md"`
	ReviewMD        string                        `json:"review_md"`
	ReviewPassed    bool                          `json:"review_passed"`
	ErrorMsg        string                        `json:"error_msg"`
	FailureCategory string                        `json:"failure_category,omitempty"`
	CLISessionID    string                        `json:"cli_session_id,omitempty"`
	SteerRequested  *domain.AutoRunSteer          `json:"steer_requested,omitempty"`
	PendingDecision *domain.PendingDecisionPrompt `json:"pending_decision,omitempty"`
	RepoResults     []domain.RunRepoTarget        `json:"repo_results,omitempty"`
	Stages          []domain.AutoRunStage         `json:"stages"`
}

type runExecHooksKey struct{}
type stepInactivityKey struct{}

func withStepInactivityOverride(ctx context.Context, d time.Duration) context.Context {
	if d <= 0 {
		return ctx
	}
	return context.WithValue(ctx, stepInactivityKey{}, d)
}

func getStepInactivityOverride(ctx context.Context) time.Duration {
	if ctx == nil {
		return 0
	}
	d, _ := ctx.Value(stepInactivityKey{}).(time.Duration)
	return d
}

type runExecHooks struct {
	mu                sync.Mutex
	runID             string
	stage             string
	inactivityTimeout time.Duration
	sessionID         string
	sessionStage      string
	artifacts         *runArtifacts
	steerCh           <-chan domain.AutoRunSteer
	steerRequested    *domain.AutoRunSteer
	onSessionID       func(string)
	onEvent           func(domain.AutoRunEvent)
	onHeartbeat       func()
}

func withRunExecHooks(ctx context.Context, h *runExecHooks) context.Context {
	return context.WithValue(ctx, runExecHooksKey{}, h)
}

func getRunExecHooks(ctx context.Context) *runExecHooks {
	if ctx == nil {
		return nil
	}
	h, _ := ctx.Value(runExecHooksKey{}).(*runExecHooks)
	return h
}

func (h *runExecHooks) setStage(stage string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.stage = stage
	h.mu.Unlock()
}

func (h *runExecHooks) getStage() string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stage
}

func (h *runExecHooks) setSessionID(sid string) {
	if h == nil || strings.TrimSpace(sid) == "" {
		return
	}
	h.mu.Lock()
	changed := h.sessionID != sid
	h.sessionID = sid
	cb := h.onSessionID
	h.mu.Unlock()
	if changed && cb != nil {
		cb(sid)
	}
}

func (h *runExecHooks) getSessionID() string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessionID
}

// prepareStepSession isolates native CLI sessions across distinct steps in
// per_step/DAG mode unless the step explicitly sets session_mode="reuse".
// Same-step retries, steers, and breakpoint resumes preserve the step's session.
func (h *runExecHooks) prepareStepSession(stageTitle, sessionMode string) {
	if h == nil {
		return
	}
	reuse := strings.EqualFold(strings.TrimSpace(sessionMode), "reuse")
	var cb func(string)
	cleared := false
	h.mu.Lock()
	if !reuse && h.sessionStage != "" && h.sessionStage != stageTitle && h.sessionID != "" {
		h.sessionID = ""
		cb = h.onSessionID
		cleared = true
	}
	h.sessionStage = stageTitle
	h.mu.Unlock()
	if cleared && cb != nil {
		cb("")
	}
}

func (h *runExecHooks) artifactsStore() *runArtifacts {
	if h == nil {
		return nil
	}
	return h.artifacts
}

func (h *runExecHooks) setSteer(st domain.AutoRunSteer) {
	if h == nil {
		return
	}
	h.mu.Lock()
	cp := st
	h.steerRequested = &cp
	h.mu.Unlock()
}

func (h *runExecHooks) getSteer() *domain.AutoRunSteer {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.steerRequested
}

const decisionProtocolPrompt = `
[人工决策与挂起协议]
当前处于无人值守自动执行环境（单步受超时约束，且用户可能处于静默时段无法立即回复）。
严禁在终端阻塞等待输入，也不要只用普通对话提问而继续后续步骤或盲目猜测。
凡遇到需要人工确认、授权审批、方案取舍、外部环境确认或补充关键信息时，请先简要总结已完成的工作进展，随后在回复末尾严格按以下格式输出并立刻结束本次执行；系统将自动挂起任务（停止超时计时、保留当前工作区现场并释放并发槽位），等待用户通过机器人回复后自动唤醒续跑：
[[NEED_DECISION]]
问题：<简洁明确地描述需要用户决策的问题>
选项：
- <候选方案 A（可选）>
- <候选方案 B（可选）>
[[/NEED_DECISION]]`

// ParseDecisionRequest detects a real structured [[NEED_DECISION]]...[[/NEED_DECISION]]
// block inside an AI step's output, skipping echoed prompt-template placeholders
// (e.g. CLIs like `codex exec` that echo the input prompt to stderr/stdout).
func ParseDecisionRequest(output string) (*domain.PendingDecisionPrompt, bool) {
	const startTag = "[[NEED_DECISION]]"
	const endTag = "[[/NEED_DECISION]]"
	const placeholderHint = "<简洁明确地描述需要用户决策的问题>"

	var lastValid *domain.PendingDecisionPrompt
	cursor := 0
	for {
		rel := strings.Index(output[cursor:], startTag)
		if rel < 0 {
			break
		}
		blockStart := cursor + rel + len(startTag)
		rest := output[blockStart:]
		endIdx := strings.Index(rest, endTag)
		block := rest
		if endIdx >= 0 {
			block = rest[:endIdx]
			cursor = blockStart + endIdx + len(endTag)
		} else {
			cursor = len(output)
		}
		if strings.Contains(block, placeholderHint) {
			continue
		}
		var questionLines []string
		var options []string
		inOptions := false
		for _, rawLine := range strings.Split(block, "\n") {
			line := strings.TrimSpace(rawLine)
			if line == "" {
				continue
			}
			if strings.HasPrefix(line, "选项：") || strings.HasPrefix(line, "选项:") || strings.EqualFold(line, "options:") {
				inOptions = true
				tail := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(line, "选项："), "选项:"))
				if tail != "" && !strings.EqualFold(tail, "options:") {
					options = append(options, tail)
				}
				continue
			}
			if strings.HasPrefix(line, "问题：") || strings.HasPrefix(line, "问题:") || strings.HasPrefix(strings.ToLower(line), "question:") {
				inOptions = false
				q := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(line, "问题："), "问题:"))
				if strings.HasPrefix(strings.ToLower(q), "question:") {
					q = strings.TrimSpace(q[len("question:"):])
				}
				if q != "" {
					questionLines = append(questionLines, q)
				}
				continue
			}
			if inOptions || strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") {
				opt := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(line, "- "), "* "))
				if opt != "" {
					options = append(options, opt)
				}
				continue
			}
			questionLines = append(questionLines, line)
		}
		qText := strings.TrimSpace(strings.Join(questionLines, "\n"))
		if qText == "" {
			qText = strings.TrimSpace(block)
		}
		if qText != "" && !strings.Contains(qText, placeholderHint) {
			lastValid = &domain.PendingDecisionPrompt{
				Question: qText,
				Options:  options,
			}
		}
	}
	if lastValid == nil {
		return nil, false
	}
	return lastValid, true
}

// stripEchoedProtocol removes echoed [人工决策与挂起协议] prompt template sections
// before running semantic fallback detection on AI output.
func stripEchoedProtocol(output string) string {
	const placeholderHint = "<简洁明确地描述需要用户决策的问题>"
	idx := strings.LastIndex(output, placeholderHint)
	if idx >= 0 {
		rest := output[idx+len(placeholderHint):]
		if endIdx := strings.Index(rest, "[[/NEED_DECISION]]"); endIdx >= 0 {
			return strings.TrimSpace(rest[endIdx+len("[[/NEED_DECISION]]"):])
		}
	}
	return strings.TrimSpace(output)
}

// LooksLikePendingConfirmation performs a fast deterministic pre-check on the
// trailing section of an AI output to see whether it appears to pause and ask
// the human for confirmation, choice, or missing information (excluding polite
// closing offers after a completed task).
func LooksLikePendingConfirmation(output string) (string, bool) {
	cleaned := stripEchoedProtocol(output)
	if cleaned == "" {
		return "", false
	}
	runes := []rune(cleaned)
	tail := cleaned
	if len(runes) > 900 {
		tail = string(runes[len(runes)-900:])
	}
	lowerTail := strings.ToLower(tail)

	// Exclude common polite post-completion sign-offs unless a stronger blocker also appears
	politeClosings := []string{
		"如有问题请随时", "如有需要请随时", "如需进一步帮助", "如有其他问题",
		"如有任何问题", "随时告诉我", "if you have any questions", "feel free to ask",
		"let me know if you need anything else",
	}
	strippedPolite := lowerTail
	for _, p := range politeClosings {
		strippedPolite = strings.ReplaceAll(strippedPolite, p, "")
	}

	confirmCues := []string{
		"请确认", "请你确认", "需要你确认", "需要人工确认", "等待确认", "等待你的确认",
		"请告知", "请你告知", "请回复", "请你回复", "请提供", "请你提供", "能否提供",
		"请选择", "请你选择", "请指示", "是否继续", "是否允许", "确认后再", "答复后再",
		"请拍板", "需要你决定", "需要人工决策", "无法继续", "阻塞等待",
		"please confirm", "need your confirmation", "waiting for your", "before proceeding",
		"which option would you", "please specify", "please provide", "should i proceed",
	}
	for _, cue := range confirmCues {
		if strings.Contains(strippedPolite, cue) {
			return strings.TrimSpace(tail), true
		}
	}
	return "", false
}

// ExtractFallbackQuestion extracts a concise user-facing question from the tail
// of an AI response when no LLM classifier is available.
func ExtractFallbackQuestion(tail string) string {
	lines := strings.Split(strings.TrimSpace(tail), "\n")
	var picked []string
	for i := len(lines) - 1; i >= 0 && len(picked) < 4; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "```") {
			continue
		}
		picked = append([]string{line}, picked...)
	}
	q := strings.TrimSpace(strings.Join(picked, "\n"))
	if q == "" {
		q = "AI 执行过程中请求人工确认，请查看执行日志后回复处理意见。"
	}
	return truncateText(q, 500)
}

func detectDecisionFromOutput(ctx context.Context, opts ExecuteOptions, stageName, output string) (*domain.PendingDecisionPrompt, bool) {
	if dec, ok := ParseDecisionRequest(output); ok {
		return dec, true
	}
	tail, maybe := LooksLikePendingConfirmation(output)
	if !maybe {
		return nil, false
	}
	if opts.OnDetectDecision != nil {
		return opts.OnDetectDecision(ctx, stageName, tail)
	}
	// Strong deterministic fallback when no LLM classifier is injected (e.g. remote agent)
	lowerTail := strings.ToLower(tail)
	strongCues := []string{
		"需要人工确认", "需要人工决策", "等待你的确认", "等待确认",
		"确认后再继续", "答复后再继续", "是否继续？", "是否继续?",
		"please confirm before", "waiting for your confirmation", "should i proceed",
	}
	for _, cue := range strongCues {
		if strings.Contains(lowerTail, cue) {
			return &domain.PendingDecisionPrompt{
				Question: ExtractFallbackQuestion(tail),
			}, true
		}
	}
	return nil, false
}

func formatResolvedDecisions(decisions []domain.AutoRunDecision) string {
	if len(decisions) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n# 人工已确认的决策（请严格遵循以下用户决定继续执行）\n")
	for _, d := range decisions {
		if d.Status != "answered" || strings.TrimSpace(d.Answer) == "" {
			continue
		}
		b.WriteString(fmt.Sprintf("- [%s] 阶段「%s」\n  - 提问：%s\n  - 用户决策：%s\n",
			d.ShortCode, d.StageName, d.Question, d.Answer))
	}
	return b.String()
}

// CustomStepStageKeys returns deterministic, unique stage names for a custom
// composable step list so storage upserts and UI display align 1-to-1.
func CustomStepStageKeys(steps []domain.WorkflowStep) []string {
	out := make([]string, 0, len(steps))
	for i, st := range steps {
		name := strings.TrimSpace(st.Name)
		if name == "" {
			name = strings.TrimSpace(st.ID)
		}
		if name == "" {
			name = st.Kind
		}
		out = append(out, fmt.Sprintf("%d. %s", i+1, name))
	}
	return out
}

// CustomStepStageKeysForMode returns deterministic stage keys matching the
// selected custom-step execution mode ("per_step" or "single_session").
// Both modes expose each real enabled workflow step so users can track live
// progress and inspect per-step outcomes directly.
func CustomStepStageKeysForMode(steps []domain.WorkflowStep, mode string) []string {
	if !strings.EqualFold(strings.TrimSpace(mode), "single_session") {
		return CustomStepStageKeys(steps)
	}
	execSteps, postSteps := singleSessionStepPartitions(steps)
	if len(execSteps) == 0 && len(postSteps) == 0 {
		return []string{"1. 单次会话连续执行"}
	}
	keys := make([]string, 0, len(execSteps)+len(postSteps))
	seq := 1
	for _, st := range execSteps {
		keys = append(keys, formatCustomStageKey(seq, st))
		seq++
	}
	if len(execSteps) == 0 {
		keys = append(keys, "1. 单次会话连续执行")
		seq = 2
	}
	for _, st := range postSteps {
		keys = append(keys, formatCustomStageKey(seq, st))
		seq++
	}
	return keys
}

// Execute runs the full configured stage pipeline for a single AutoRun.
// On failure or timeout, isolated git worktrees and branches are intentionally
// preserved so the user can inspect and take over safely.
func Execute(ctx context.Context, opts ExecuteOptions) ExecuteOutcome {
	c := mergeContract(opts.Template, opts.Run.Contract)
	timeoutSec := c.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = opts.Runner.TimeoutSec
	}
	if timeoutSec <= 0 {
		timeoutSec = 1800
	}
	inactivity := opts.InactivityTimeout
	if inactivity <= 0 {
		if c.InactivityTimeoutSec > 0 {
			inactivity = time.Duration(c.InactivityTimeoutSec) * time.Second
		} else if opts.Runner.InactivityTimeoutSec > 0 {
			inactivity = time.Duration(opts.Runner.InactivityTimeoutSec) * time.Second
		} else {
			inactivity = 10 * time.Minute
		}
	}
	hooks := &runExecHooks{
		runID:             opts.Run.ID,
		inactivityTimeout: inactivity,
		sessionID:         strings.TrimSpace(opts.CLISessionID),
		sessionStage:      strings.TrimSpace(opts.Run.CurrentStage),
		artifacts:         newRunArtifacts(opts.Run.ID, opts.WorktreeBaseDir),
		steerCh:           opts.SteerCh,
		onSessionID:       opts.OnSessionID,
		onEvent:           opts.OnEvent,
		onHeartbeat:       opts.OnHeartbeat,
	}
	origOnStage := opts.OnStage
	opts.OnStage = func(st domain.AutoRunStage) {
		if st.Status == "running" {
			hooks.setStage(st.Stage)
		}
		if origOnStage != nil {
			origOnStage(st)
		}
	}
	ctx = withRunExecHooks(ctx, hooks)
	// Materialize staged attachments into an isolated temp directory outside the git worktree
	var stagedDir string
	if len(opts.StagedFiles) > 0 {
		dir, summary := materializeStagedFiles(opts.Run.ID, opts.StagedFiles)
		stagedDir = dir
		if summary != "" {
			if strings.TrimSpace(opts.ExtraContext) != "" {
				opts.ExtraContext = strings.TrimSpace(opts.ExtraContext) + "\n\n" + summary
			} else {
				opts.ExtraContext = summary
			}
		}
	}
	cleanupStaged := func(out ExecuteOutcome) ExecuteOutcome {
		if sid := hooks.getSessionID(); sid != "" {
			out.CLISessionID = sid
		}
		if st := hooks.getSteer(); st != nil {
			out.SteerRequested = st
			out.Status = "steered"
			out.ErrorMsg = ""
			out.FailureCategory = ""
		} else if out.Status == "failed" && out.FailureCategory == "" {
			out.FailureCategory = ClassifyExecutionError(out.ErrorMsg, out.OutputMD)
		}
		if stagedDir != "" && out.Status != "waiting_input" && out.Status != "steered" {
			_ = os.RemoveAll(stagedDir)
		}
		return out
	}

	if len(c.Steps) > 0 {
		if strings.TrimSpace(c.TargetEnv) != "" {
			clonedSteps := make([]domain.WorkflowStep, len(c.Steps))
			for i, st := range c.Steps {
				st.Prompt = ReplaceEnvPlaceholders(st.Prompt, c.TargetEnv)
				if len(st.Commands) > 0 {
					cmds := make([]string, len(st.Commands))
					for j, cmd := range st.Commands {
						cmds[j] = ReplaceEnvPlaceholders(cmd, c.TargetEnv)
					}
					st.Commands = cmds
				}
				clonedSteps[i] = st
			}
			c.Steps = clonedSteps
		}
		budget := newExecBudget(timeoutSec)
		return cleanupStaged(executeCustomSteps(ctx, budget, timeoutSec, c, opts))
	}

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	stages := c.Stages
	if len(stages) == 0 {
		stages = []string{"context_gather", "plan_contract", "execute", "scope_guard", "verify_gate", "independent_review", "deliver"}
	}

	outcome := ExecuteOutcome{
		Status:       "running",
		WorkBranch:   opts.Run.WorkBranch,
		WorktreePath: opts.Run.WorktreePath,
		Stages:       make([]domain.AutoRunStage, 0, len(stages)),
	}

	stageByName := map[string]int{}
	for i, name := range stages {
		outcome.Stages = append(outcome.Stages, domain.AutoRunStage{
			RunID:  opts.Run.ID,
			Seq:    i + 1,
			Stage:  name,
			Status: "pending",
		})
		stageByName[name] = i
	}

	emit := func(name, status, summary, logText string, start, fin *time.Time) {
		idx, ok := stageByName[name]
		if !ok {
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
		outcome.CurrentStage = name
		if opts.OnStage != nil {
			opts.OnStage(st)
		}
	}

	failRun := func(stageName, summary, logText string) ExecuteOutcome {
		now := time.Now().UTC()
		emit(stageName, "failed", summary, logText, nil, &now)
		outcome.Status = "failed"
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			outcome.ErrorMsg = fmt.Sprintf("执行超时（上限 %ds）：%s", timeoutSec, summary)
		} else if errors.Is(runCtx.Err(), context.Canceled) {
			outcome.Status = "canceled"
			outcome.ErrorMsg = "任务已手动取消"
		} else {
			outcome.ErrorMsg = summary
		}
		return outcome
	}

	ws := initWorkspaceSet(runCtx, opts, c)
	defer ws.cleanupTemp()
	workDir := ws.RootDir
	var contextDoc strings.Builder
	var lastAgentOut string
	var lastDiffBody string

	if resolvedBlock := formatResolvedDecisions(opts.ResolvedDecisions); resolvedBlock != "" {
		contextDoc.WriteString(resolvedBlock + "\n")
	}

	for stageIdx, stage := range stages {
		if opts.ResumeFromSeq > 0 && stageIdx < opts.ResumeFromSeq {
			outcome.Stages[stageIdx].Status = "passed"
			continue
		}
		if runCtx.Err() != nil {
			return failRun(stage, "执行上下文已取消或超时", "")
		}
		stStart := time.Now().UTC()
		emit(stage, "running", "执行中…", "", &stStart, nil)

		switch stage {
		case "context_gather":
			contextDoc.WriteString("# 任务执行契约\n")
			contextDoc.WriteString("- 场景模板: " + opts.Template.Name + " (" + opts.Template.ID + ")\n")
			contextDoc.WriteString("- 工作区模式: " + c.WorkspaceMode + "\n")
			contextDoc.WriteString("- 任务目标: " + c.Goal + "\n")
			contextDoc.WriteString("- 验收标准: " + c.AcceptanceCriteria + "\n")
			if len(c.ReferenceAnchors) > 0 {
				contextDoc.WriteString("- 参考锚点:\n")
				for _, a := range c.ReferenceAnchors {
					contextDoc.WriteString("  - " + a + "\n")
				}
			}
			if len(c.AllowedPaths) > 0 {
				contextDoc.WriteString("- 允许修改路径白名单: " + strings.Join(c.AllowedPaths, ", ") + "\n")
			}
			if len(c.ForbiddenPaths) > 0 {
				contextDoc.WriteString("- 禁止触碰路径: " + strings.Join(c.ForbiddenPaths, ", ") + "\n")
			}
			if opts.ExtraContext != "" {
				contextDoc.WriteString("\n" + opts.ExtraContext + "\n")
			}
			contextDoc.WriteString(ws.describeForPrompt(runCtx))
			now := time.Now().UTC()
			emit(stage, "passed", "上下文采集完成", contextDoc.String(), &stStart, &now)

		case "plan_contract":
			if strings.TrimSpace(c.Goal) == "" {
				return failRun(stage, "任务契约缺少明确目标 (goal)", "")
			}
			if c.WorkspaceMode == "worktree" {
				branch, wtPath, msg, werr := ws.prepareWorktrees(runCtx, opts, outcome.WorkBranch)
				if werr != nil {
					return failRun(stage, werr.Error(), werr.Error())
				}
				outcome.WorkBranch = branch
				outcome.WorktreePath = wtPath
				outcome.RepoResults = ws.toRepoTargets()
				workDir = ws.RootDir
				if opts.OnWorkspaceReady != nil {
					opts.OnWorkspaceReady(branch, wtPath, outcome.RepoResults)
				}
				if ws.IsMulti {
					contextDoc.WriteString(ws.describeForPrompt(runCtx))
				}
				now := time.Now().UTC()
				emit(stage, "passed", msg, "", &stStart, &now)
			} else {
				now := time.Now().UTC()
				emit(stage, "passed", "只读模式契约校验通过（不创建写分支）", "", &stStart, &now)
			}

		case "reproduce":
			if strings.TrimSpace(c.ReproduceCommand) == "" {
				now := time.Now().UTC()
				emit(stage, "skipped", "未配置复现验证命令，跳过 TDD 复现前置阶段", "", &stStart, &now)
				continue
			}
			reproPrompt := fmt.Sprintf("%s\n\n%s\n\n[阶段指令：reproduce]\n请仅编写能够稳定复现该缺陷的失败测试用例，先不要修复业务代码。",
				c.PromptTemplate, contextDoc.String())
			out, err := invokeAgentCLI(runCtx, opts.Runner, workDir, reproPrompt)
			if err != nil {
				return failRun(stage, "复现阶段调用编码 Agent 失败: "+err.Error(), out)
			}
			cmdOut, cmdErr := runShellCommand(runCtx, workDir, c.ReproduceCommand)
			if cmdErr == nil {
				return failRun(stage, "TDD 复现门禁未通过：复现命令在修复前即返回成功（exit 0），未能有效复现缺陷", cmdOut)
			}
			now := time.Now().UTC()
			emit(stage, "passed", "已确认复现用例稳定失败（非 0 退出），允许进入修复阶段", cmdOut, &stStart, &now)

		case "execute":
			execPrompt := fmt.Sprintf("%s\n\n%s\n\n[阶段指令：execute]\n请按契约完成本阶段任务并输出简明中文结果摘要。\n%s",
				c.PromptTemplate, contextDoc.String(), decisionProtocolPrompt)
			out, err := invokeAgentCLIStream(runCtx, opts.Runner, workDir, execPrompt, func(live string) {
				emit(stage, "running", fmt.Sprintf("Agent 执行中（实时日志 %d 字符）…", len([]rune(live))), truncateTail(live, 12000), &stStart, nil)
			})
			if err != nil {
				return failRun(stage, "调用编码 Agent 执行失败: "+err.Error(), out)
			}
			if dec, needsDec := detectDecisionFromOutput(runCtx, opts, stage, out); needsDec {
				dec.StageSeq = stageIdx
				dec.StageName = stage
				dec.Transcript = truncateText(strings.TrimSpace(out), 8000)
				now := time.Now().UTC()
				emit(stage, "waiting_input", "等待人工决策："+truncateLine(dec.Question, 60), out, &stStart, &now)
				outcome.Status = "waiting_input"
				outcome.OutputMD = strings.TrimSpace(out)
				outcome.PendingDecision = dec
				return outcome
			}
			lastAgentOut = strings.TrimSpace(out)
			outcome.OutputMD = lastAgentOut
			now := time.Now().UTC()
			emit(stage, "passed", fmt.Sprintf("Agent 执行完成（输出 %d 字符）", len([]rune(lastAgentOut))), lastAgentOut, &stStart, &now)

		case "scope_guard":
			ok, summary, diffFiles, diffLines, diffBody := ws.evaluateScopeGuard(runCtx, c)
			outcome.DiffFiles = diffFiles
			outcome.DiffLines = diffLines
			outcome.DiffSummary = summary
			outcome.RepoResults = ws.toRepoTargets()
			lastDiffBody = diffBody
			if !ok {
				return failRun(stage, "范围守卫拦截："+summary, diffBody)
			}
			now := time.Now().UTC()
			emit(stage, "passed", summary, diffBody, &stStart, &now)

		case "verify_gate":
			if len(c.VerifyCommands) == 0 {
				now := time.Now().UTC()
				emit(stage, "skipped", "未配置校验命令，跳过命令门禁", "", &stStart, &now)
				continue
			}
			var verifyLog strings.Builder
			passed := false
			maxRounds := c.MaxFixRounds
			if maxRounds < 0 {
				maxRounds = 0
			}
			for round := 0; round <= maxRounds; round++ {
				allOK := true
				var failedCmd, failedOut string
				for _, cmdStr := range c.VerifyCommands {
					out, err := runShellCommand(runCtx, workDir, cmdStr)
					verifyLog.WriteString(fmt.Sprintf("$ %s\n%s\n", cmdStr, truncateText(out, 3000)))
					if err != nil {
						allOK = false
						failedCmd = cmdStr
						failedOut = out
						break
					}
				}
				if allOK {
					passed = true
					break
				}
				if round >= maxRounds {
					return failRun(stage, fmt.Sprintf("验证门禁失败（已自动修复 %d 轮仍未通过）：%s", round, failedCmd), verifyLog.String())
				}
				outcome.FixRoundsUsed = round + 1
				fixPrompt := fmt.Sprintf("%s\n\n%s\n\n[自动修复轮次 %d/%d]\n校验命令 `%s` 执行失败，报错如下：\n```\n%s\n```\n请仅针对该报错在允许范围内修复，不要偏离原始目标。",
					c.PromptTemplate, contextDoc.String(), round+1, maxRounds, failedCmd, truncateText(failedOut, 4000))
				fixOut, fixErr := invokeAgentCLI(runCtx, opts.Runner, workDir, fixPrompt)
				verifyLog.WriteString(fmt.Sprintf("\n--- Auto-fix round %d ---\n%s\n", round+1, truncateText(fixOut, 2000)))
				if fixErr != nil {
					return failRun(stage, fmt.Sprintf("第 %d 轮自动修复调用 Agent 失败: %v", round+1, fixErr), verifyLog.String())
				}
				// Re-check scope guard after auto-fix to ensure fix didn't violate boundaries!
				scOK, scSum, df, dl, db := ws.evaluateScopeGuard(runCtx, c)
				outcome.DiffFiles, outcome.DiffLines, outcome.DiffSummary, lastDiffBody = df, dl, scSum, db
				outcome.RepoResults = ws.toRepoTargets()
				if !scOK {
					return failRun(stage, "自动修复触发范围守卫越界拦截："+scSum, verifyLog.String())
				}
			}
			if !passed {
				return failRun(stage, "验证门禁未通过", verifyLog.String())
			}
			now := time.Now().UTC()
			emit(stage, "passed", fmt.Sprintf("全部 %d 条校验命令通过（自动修复 %d 轮）", len(c.VerifyCommands), outcome.FixRoundsUsed), verifyLog.String(), &stStart, &now)

		case "independent_review":
			if opts.OnReview == nil {
				outcome.ReviewPassed = true
				now := time.Now().UTC()
				emit(stage, "skipped", "未注入独立审校器，跳过", "", &stStart, &now)
				continue
			}
			revOK, revMD := opts.OnReview(runCtx, c, outcome.DiffSummary, lastDiffBody, outcome.OutputMD)
			outcome.ReviewPassed = revOK
			outcome.ReviewMD = revMD
			now := time.Now().UTC()
			if revOK {
				emit(stage, "passed", "独立审校通过（未发现目标偏离）", revMD, &stStart, &now)
			} else {
				emit(stage, "failed", "独立审校标记需人工复核（疑似偏离或遗漏验收项）", revMD, &stStart, &now)
			}

		case "deliver":
			if c.WorkspaceMode == "readonly" {
				now := time.Now().UTC()
				outcome.Status = "succeeded"
				if !outcome.ReviewPassed && outcome.ReviewMD != "" {
					outcome.Status = "needs_review"
				}
				emit(stage, "passed", "只读产物已归档至任务进展（零代码改动）", "", &stStart, &now)
				continue
			}

			policy := strings.TrimSpace(opts.Run.DeliveryPolicy)
			if policy == "" {
				policy = opts.Template.DeliveryPolicy
			}
			primarySHA, deliverLog, derr := ws.deliverChanges(runCtx, opts.Template.ID, c.Goal, policy, outcome.ReviewPassed, outcome.ReviewMD)
			if derr != nil {
				return failRun(stage, derr.Error(), deliverLog)
			}
			syncBr, syncSHA, syncDiff := ws.syncRepoStates(runCtx)
			if syncBr != "" {
				outcome.WorkBranch = syncBr
			}
			if primarySHA != "" {
				outcome.CommitSHA = primarySHA
			} else if syncSHA != "" {
				outcome.CommitSHA = syncSHA
			}
			if strings.TrimSpace(outcome.DiffSummary) == "" && syncDiff != "" {
				outcome.DiffSummary = syncDiff
			}
			outcome.RepoResults = ws.toRepoTargets()

			now := time.Now().UTC()
			if outcome.ReviewMD != "" && !outcome.ReviewPassed {
				outcome.Status = "needs_review"
			} else {
				outcome.Status = "succeeded"
			}
			emit(stage, "passed", deliverLog, deliverLog, &stStart, &now)
		}
	}

	if outcome.Status == "running" {
		outcome.Status = "succeeded"
	}
	return cleanupStaged(outcome)
}

func executeCustomSteps(parentCtx context.Context, budget *execBudget, timeoutSec int, c domain.RunContract, opts ExecuteOptions) ExecuteOutcome {
	if strings.EqualFold(strings.TrimSpace(c.StepExecutionMode), "single_session") {
		return executeCustomSingleSession(parentCtx, budget, timeoutSec, c, opts)
	}
	if len(c.Edges) > 0 {
		return executeCustomGraph(parentCtx, budget, timeoutSec, c, opts)
	}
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

	emit := func(idx int, status, summary, logText string, start, fin *time.Time) {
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

	failRun := func(idx int, summary, logText string) ExecuteOutcome {
		now := time.Now().UTC()
		emit(idx, "failed", summary, logText, nil, &now)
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

	// Prepare or reuse isolated worktree(s) automatically when template runs in worktree mode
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

	var stepTranscript strings.Builder
	if strings.TrimSpace(opts.ResumeTranscript) != "" {
		stepTranscript.WriteString(strings.TrimSpace(opts.ResumeTranscript) + "\n\n")
	}
	var lastDiffBody string
	hadSoftFailure := false

	appendTranscript := func(stageTitle, status, body string) {
		stepTranscript.WriteString(fmt.Sprintf("## %s [%s]\n", stageTitle, status))
		if strings.TrimSpace(body) != "" {
			stepTranscript.WriteString(truncateText(strings.TrimSpace(body), 4000) + "\n\n")
		} else {
			stepTranscript.WriteString("(无输出)\n\n")
		}
	}

	for i, step := range c.Steps {
		if opts.ResumeFromSeq > 0 && i < opts.ResumeFromSeq {
			outcome.Stages[i].Status = "passed"
			continue
		}
		if parentCtx.Err() != nil || budget.Exhausted(nil) {
			return failRun(i, "执行上下文已取消或超时", stepTranscript.String())
		}
		stageTitle := stageKeys[i]
		if !step.Enabled {
			now := time.Now().UTC()
			emit(i, "skipped", "该步骤已关闭，跳过", "", &now, &now)
			continue
		}

		earlyOut := func() *ExecuteOutcome {
			stStart := time.Now().UTC()
			envKey := ResolveStepEnvLockKey(step, c.TargetEnv)
			emit(i, "running", "执行中…", "", &stStart, nil)

			releaseLock, lerr := acquireStepEnvLock(parentCtx, opts, envKey, stageTitle, func(waitMsg string) {
				emit(i, "running", waitMsg, "", &stStart, nil)
			})
			if lerr != nil {
				out := failRun(i, "等待环境锁中断: "+lerr.Error(), stepTranscript.String())
				return &out
			}
			keepLock := false
			defer func() { releaseLock(keepLock) }()

			if envKey != "" {
				emit(i, "running", fmt.Sprintf("已获取环境锁：%s，执行中…", envKey), "", &stStart, nil)
			}

			stepCtx, stopStep := budget.Start(parentCtx, step.TimeoutSec)
			defer stopStep()

			onFailure := strings.ToLower(strings.TrimSpace(step.OnFailure))
			if onFailure == "" {
				onFailure = "abort"
			}

			handleStepFailure := func(summary, logText string) (abort bool) {
				appendTranscript(stageTitle, "FAILED", summary+"\n"+logText)
				if onFailure == "continue" {
					hadSoftFailure = true
					now := time.Now().UTC()
					emit(i, "failed", summary+"（已记录并继续下一步）", logText, &stStart, &now)
					return false
				}
				return true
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
				if stepTranscript.Len() > 0 {
					promptBuf.WriteString("# 前序步骤执行结果（摘要，完整内容见上方暂存目录落盘文件）\n" + truncateText(stepTranscript.String(), 8000) + "\n")
				}
				promptBuf.WriteString(fmt.Sprintf("[当前步骤：%s]\n", stageTitle))
				if strings.TrimSpace(step.Prompt) != "" {
					promptBuf.WriteString(strings.TrimSpace(step.Prompt))
				} else {
					promptBuf.WriteString("请结合上下文和前序步骤输出完成本步骤，并输出清晰简明的中文结论。")
				}
				promptBuf.WriteString("\n" + decisionProtocolPrompt)
				out, err := invokeAgentCLIStream(stepCtx, opts.Runner, workDir, promptBuf.String(), func(live string) {
					emit(i, "running", fmt.Sprintf("AI 执行中（实时日志 %d 字符）…", len([]rune(live))), truncateTail(live, 12000), &stStart, nil)
				})
				if err != nil {
					if handleStepFailure("AI 执行失败: "+err.Error(), out) {
						res := failRun(i, "AI 执行失败: "+err.Error(), out)
						return &res
					}
					return nil
				}
				if dec, needsDec := detectDecisionFromOutput(stepCtx, opts, stageTitle, out); needsDec {
					keepLock = true
					dec.StageSeq = i
					dec.StageName = stageTitle
					dec.Transcript = stepTranscript.String()
					now := time.Now().UTC()
					emit(i, "waiting_input", "等待人工决策："+truncateLine(dec.Question, 60), out, &stStart, &now)
					outcome.Status = "waiting_input"
					outcome.OutputMD = strings.TrimSpace(out)
					outcome.PendingDecision = dec
					return &outcome
				}
				trimmedOut := strings.TrimSpace(out)
				outcome.OutputMD = trimmedOut
				// Optional attached verification commands on an agent_prompt step
				if len(step.Commands) > 0 {
					var cmdLog strings.Builder
					cmdLog.WriteString(trimmedOut + "\n\n--- 附加校验命令 ---\n")
					maxRetries := 0
					if onFailure == "retry_with_agent" {
						maxRetries = step.MaxRetries
						if maxRetries <= 0 {
							maxRetries = 1
						}
					}
					passed := false
					var failedCmd, failedOut string
					for round := 0; round <= maxRetries; round++ {
						allOK := true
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
						if allOK {
							passed = true
							break
						}
						if round >= maxRetries {
							break
						}
						outcome.FixRoundsUsed++
						retryPrompt := fmt.Sprintf("%s\n\n[步骤 %s 附加命令失败，第 %d/%d 轮重试]\n命令 `%s` 返回失败：\n```\n%s\n```\n请根据报错调整后继续完成该步骤。",
							promptBuf.String(), stageTitle, round+1, maxRetries, failedCmd, truncateText(failedOut, 3000))
						rOut, rErr := invokeAgentCLI(stepCtx, opts.Runner, workDir, retryPrompt)
						cmdLog.WriteString(fmt.Sprintf("\n--- AI 重试第 %d 轮 ---\n%s\n", round+1, truncateText(rOut, 2000)))
						if rErr != nil {
							failedOut = rErr.Error() + "\n" + rOut
							break
						}
						outcome.OutputMD = strings.TrimSpace(rOut)
					}
					if !passed {
						if handleStepFailure("附加校验命令失败: "+failedCmd, cmdLog.String()) {
							res := failRun(i, "附加校验命令失败: "+failedCmd, cmdLog.String())
							return &res
						}
						return nil
					}
					savedPath := hooks.artifactsStore().SaveStepOutput(i+1, stageTitle, "PASSED", cmdLog.String())
					trBody := cmdLog.String()
					if savedPath != "" {
						trBody = fmt.Sprintf("[完整输出已落盘: `%s`（%d 字符）]\n%s", savedPath, len([]rune(trBody)), trBody)
					}
					appendTranscript(stageTitle, "PASSED", trBody)
					now := time.Now().UTC()
					emit(i, "passed", fmt.Sprintf("AI 执行及 %d 条附加命令全部通过", len(step.Commands)), cmdLog.String(), &stStart, &now)
					return nil
				}
				savedPath := hooks.artifactsStore().SaveStepOutput(i+1, stageTitle, "PASSED", trimmedOut)
				trBody := trimmedOut
				if savedPath != "" {
					trBody = fmt.Sprintf("[完整输出已落盘: `%s`（%d 字符）]\n%s", savedPath, len([]rune(trimmedOut)), trimmedOut)
				}
				appendTranscript(stageTitle, "PASSED", trBody)
				now := time.Now().UTC()
				emit(i, "passed", fmt.Sprintf("AI 执行完成（输出 %d 字符）", len([]rune(trimmedOut))), trimmedOut, &stStart, &now)

			case "shell_cmd":
				cmds := step.Commands
				if len(cmds) == 0 && len(c.VerifyCommands) > 0 {
					cmds = c.VerifyCommands
				}
				if len(cmds) == 0 {
					now := time.Now().UTC()
					emit(i, "skipped", "未配置 Shell 命令，跳过", "", &stStart, &now)
					return nil
				}
				maxRounds := 0
				if onFailure == "retry_with_agent" {
					maxRounds = step.MaxRetries
					if maxRounds <= 0 {
						maxRounds = 1
					}
				}
				var cmdLog strings.Builder
				passed := false
				var lastFailedCmd, lastFailedOut string
				for round := 0; round <= maxRounds; round++ {
					allOK := true
					for _, cmdStr := range cmds {
						out, err := runShellCommand(stepCtx, workDir, cmdStr)
						cmdLog.WriteString(fmt.Sprintf("$ %s\n%s\n", cmdStr, truncateText(out, 3000)))
						if err != nil {
							allOK = false
							lastFailedCmd = cmdStr
							lastFailedOut = out
							break
						}
					}
					if allOK {
						passed = true
						break
					}
					if round >= maxRounds {
						break
					}
					outcome.FixRoundsUsed++
					fixPrompt := fmt.Sprintf("%s\n\n%s\n\n[步骤 %s 自动诊断与修复 %d/%d]\n命令 `%s` 执行失败，输出如下：\n```\n%s\n```\n请分析原因并尝试修复或给出排查结果。",
						c.PromptTemplate, contextDoc.String(), stageTitle, round+1, maxRounds, lastFailedCmd, truncateText(lastFailedOut, 4000))
					fixOut, fixErr := invokeAgentCLI(stepCtx, opts.Runner, workDir, fixPrompt)
					cmdLog.WriteString(fmt.Sprintf("\n--- AI 重试修复第 %d 轮 ---\n%s\n", round+1, truncateText(fixOut, 2000)))
					if fixErr != nil {
						lastFailedOut = fixErr.Error() + "\n" + fixOut
						break
					}
					if c.WorkspaceMode == "worktree" && len(ws.Repos) > 0 {
						scOK, scSum, df, dl, db := ws.evaluateScopeGuard(stepCtx, c)
						outcome.DiffFiles, outcome.DiffLines, outcome.DiffSummary, lastDiffBody = df, dl, scSum, db
						outcome.RepoResults = ws.toRepoTargets()
						if !scOK {
							res := failRun(i, "自动修复触发范围守卫越界拦截："+scSum, cmdLog.String())
							return &res
						}
					}
				}
				if !passed {
					failMsg := fmt.Sprintf("命令失败：%s", lastFailedCmd)
					if handleStepFailure(failMsg, cmdLog.String()) {
						res := failRun(i, failMsg, cmdLog.String())
						return &res
					}
					return nil
				}
				appendTranscript(stageTitle, "PASSED", cmdLog.String())
				now := time.Now().UTC()
				emit(i, "passed", fmt.Sprintf("全部 %d 条命令执行通过", len(cmds)), cmdLog.String(), &stStart, &now)

			case "llm_review":
				if opts.OnReview == nil {
					outcome.ReviewPassed = true
					now := time.Now().UTC()
					emit(i, "skipped", "未注入大模型审校器，跳过", "", &stStart, &now)
					return nil
				}
				reviewContract := c
				if strings.TrimSpace(step.Prompt) != "" {
					if strings.TrimSpace(reviewContract.AcceptanceCriteria) != "" {
						reviewContract.AcceptanceCriteria += "\n\n[审校/汇总要求]\n" + strings.TrimSpace(step.Prompt)
					} else {
						reviewContract.AcceptanceCriteria = strings.TrimSpace(step.Prompt)
					}
				}
				reviewInput := stepTranscript.String()
				if strings.TrimSpace(reviewInput) == "" {
					reviewInput = outcome.OutputMD
				}
				revOK, revMD := opts.OnReview(stepCtx, reviewContract, outcome.DiffSummary, lastDiffBody, reviewInput)
				outcome.ReviewPassed = revOK
				outcome.ReviewMD = revMD
				if strings.TrimSpace(outcome.OutputMD) == "" && strings.TrimSpace(revMD) != "" {
					outcome.OutputMD = revMD
				}
				appendTranscript(stageTitle, func() string {
					if revOK {
						return "PASSED"
					}
					return "NEEDS_REVIEW"
				}(), revMD)
				now := time.Now().UTC()
				if revOK {
					emit(i, "passed", "大模型汇总/审校通过", revMD, &stStart, &now)
				} else if onFailure == "abort" {
					res := failRun(i, "大模型审校未通过", revMD)
					return &res
				} else {
					hadSoftFailure = true
					emit(i, "failed", "大模型审校标记需人工复核", revMD, &stStart, &now)
				}

			case "scope_guard":
				ok, summary, diffFiles, diffLines, diffBody := ws.evaluateScopeGuard(stepCtx, c)
				outcome.DiffFiles = diffFiles
				outcome.DiffLines = diffLines
				outcome.DiffSummary = summary
				outcome.RepoResults = ws.toRepoTargets()
				lastDiffBody = diffBody
				if !ok {
					if handleStepFailure("范围守卫拦截："+summary, diffBody) {
						res := failRun(i, "范围守卫拦截："+summary, diffBody)
						return &res
					}
					return nil
				}
				appendTranscript(stageTitle, "PASSED", summary)
				now := time.Now().UTC()
				emit(i, "passed", summary, diffBody, &stStart, &now)

			case "deliver":
				if c.WorkspaceMode == "readonly" {
					now := time.Now().UTC()
					emit(i, "passed", "只读执行结论已归档（零代码改动）", "", &stStart, &now)
					return nil
				}
				policy := strings.TrimSpace(step.DeliveryPolicy)
				if policy == "" {
					policy = strings.TrimSpace(opts.Run.DeliveryPolicy)
				}
				if policy == "" {
					policy = opts.Template.DeliveryPolicy
				}
				primarySHA, deliverLog, derr := ws.deliverChanges(stepCtx, opts.Template.ID, c.Goal, policy, outcome.ReviewPassed, outcome.ReviewMD)
				if derr != nil {
					res := failRun(i, derr.Error(), deliverLog)
					return &res
				}
				outcome.CommitSHA = primarySHA
				outcome.RepoResults = ws.toRepoTargets()
				now := time.Now().UTC()
				emit(i, "passed", deliverLog, deliverLog, &stStart, &now)

			default:
				now := time.Now().UTC()
				emit(i, "skipped", fmt.Sprintf("未识别的步骤类型 %q，跳过", step.Kind), "", &stStart, &now)
			}
			return nil
		}()
		if earlyOut != nil {
			return *earlyOut
		}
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
	if strings.TrimSpace(outcome.OutputMD) == "" && stepTranscript.Len() > 0 {
		outcome.OutputMD = strings.TrimSpace(stepTranscript.String())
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

// executeCustomSingleSession compiles enabled custom workflow steps into a
// continuous AI session (or contiguous segments split at step-level environment
// lock boundaries so unlocked prefix/suffix steps run concurrently while locked
// steps acquire/release their environment lock strictly), then runs any
// explicit post-session gates (scope_guard / llm_review / deliver).
func executeCustomSingleSession(parentCtx context.Context, budget *execBudget, timeoutSec int, c domain.RunContract, opts ExecuteOptions) ExecuteOutcome {
	stageKeys := CustomStepStageKeysForMode(c.Steps, "single_session")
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

	emit := func(idx int, status, summary, logText string, start, fin *time.Time) {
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

	failRun := func(idx int, summary, logText string) ExecuteOutcome {
		now := time.Now().UTC()
		emit(idx, "failed", summary, logText, nil, &now)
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
	stopPrep()

	buildBaseContext := func(wsCtx context.Context) string {
		var base strings.Builder
		if strings.TrimSpace(c.PromptTemplate) != "" {
			base.WriteString(strings.TrimSpace(c.PromptTemplate) + "\n\n")
		}
		base.WriteString("# 工作流执行上下文\n")
		base.WriteString("- 模板: " + opts.Template.Name + " (" + opts.Template.ID + ")\n")
		base.WriteString("- 工作区模式: " + c.WorkspaceMode + "\n")
		if strings.TrimSpace(c.TargetEnv) != "" {
			base.WriteString("- 目标环境: " + strings.TrimSpace(c.TargetEnv) + "\n")
		}
		if strings.TrimSpace(c.Goal) != "" {
			base.WriteString("- 任务目标: " + c.Goal + "\n")
		}
		if strings.TrimSpace(c.AcceptanceCriteria) != "" {
			base.WriteString("- 验收标准: " + c.AcceptanceCriteria + "\n")
		}
		if opts.ExtraContext != "" {
			base.WriteString("\n" + opts.ExtraContext + "\n")
		}
		base.WriteString(ws.describeForPrompt(wsCtx))
		if artBlock := getRunExecHooks(parentCtx).artifactsStore().DescribeForPrompt(c.WorkspaceMode); artBlock != "" {
			base.WriteString(artBlock + "\n")
		}
		if resolvedBlock := formatResolvedDecisions(opts.ResolvedDecisions); resolvedBlock != "" {
			base.WriteString(resolvedBlock + "\n")
		}
		return base.String()
	}

	execSteps, postSteps := singleSessionStepPartitions(c.Steps)
	execCount := len(execSteps)
	if execCount == 0 {
		execCount = 1
	}

	segments, hasEnvLock := partitionSingleSessionSegments(execSteps, c.TargetEnv)
	if !hasEnvLock || opts.EnvLocks == nil {
		// Original unified single-session path (zero overhead when no env locks are used)
		segCtx, stopSeg := budget.Start(parentCtx, 0)
		defer stopSeg()

		var sop strings.Builder
		sop.WriteString(buildBaseContext(segCtx))
		if strings.TrimSpace(opts.ResumeTranscript) != "" {
			sop.WriteString("\n# 挂起前已执行的进展快照（请基于以下已完成工作继续推进，勿重复已完成操作）\n")
			sop.WriteString(truncateText(strings.TrimSpace(opts.ResumeTranscript), 8000) + "\n")
		}
		stepNum := len(execSteps)
		if len(c.Edges) > 0 {
			graphSOP, ps, n := buildGraphSOPSection(c.Steps, c.Edges)
			sop.WriteString(graphSOP)
			postSteps = ps
			stepNum = n
		} else {
			sop.WriteString("\n# 请在本次会话中严格按以下流程步骤依次连续执行，并在最终结果中逐项汇报每一步的执行结果\n")
			for idx, st := range execSteps {
				sop.WriteString(fmt.Sprintf("\n## 步骤 %d：%s\n", idx+1, st.Name))
				if strings.TrimSpace(st.Prompt) != "" {
					sop.WriteString(strings.TrimSpace(st.Prompt) + "\n")
				}
				if len(st.Commands) > 0 {
					sop.WriteString("需执行的命令：\n```bash\n" + strings.Join(st.Commands, "\n") + "\n```\n")
				}
				if st.OnFailure == "continue" {
					sop.WriteString("（本步若出现异常，记录事实后继续执行后续步骤，不要中途放弃。）\n")
				}
			}
		}
		if stepNum > 0 {
			sop.WriteString("\n" + stepProgressProtocolPrompt)
		}
		sop.WriteString("\n" + decisionProtocolPrompt)

		stStart := time.Now().UTC()
		activeIdx := 0
		stepStartTimes := make([]*time.Time, execCount)
		stepStartTimes[0] = &stStart
		emit(0, "running", "正在执行中…", "", &stStart, nil)

		out, err := invokeAgentCLIStream(segCtx, opts.Runner, workDir, sop.String(), func(live string) {
			nowTick := time.Now().UTC()
			prog := parseStepMarkers(live, execCount)
			liveTail := truncateTail(live, 12000)

			for k, doneRes := range prog.Done {
				idx := k - 1
				if idx < 0 || idx >= execCount {
					continue
				}
				stStartRef := stepStartTimes[idx]
				if stStartRef == nil {
					tCopy := nowTick
					stepStartTimes[idx] = &tCopy
					stStartRef = &tCopy
				}
				sum := doneRes.Summary
				if sum == "" {
					sum = "已完成"
				}
				if outcome.Stages[idx].Status != doneRes.Status || outcome.Stages[idx].Summary != sum {
					emit(idx, doneRes.Status, sum, "", stStartRef, &nowTick)
				}
			}

			if prog.CurrentActive >= 1 && prog.CurrentActive <= execCount {
				nextIdx := prog.CurrentActive - 1
				for prev := 0; prev < nextIdx; prev++ {
					if outcome.Stages[prev].Status == "running" || outcome.Stages[prev].Status == "pending" {
						pStart := stepStartTimes[prev]
						if pStart == nil {
							tCopy := nowTick
							stepStartTimes[prev] = &tCopy
							pStart = &tCopy
						}
						emit(prev, "passed", "已完成，已进入后续步骤", "", pStart, &nowTick)
					}
				}
				activeIdx = nextIdx
			}
			if stepStartTimes[activeIdx] == nil {
				tCopy := nowTick
				stepStartTimes[activeIdx] = &tCopy
			}
			if outcome.Stages[activeIdx].Status != "passed" && outcome.Stages[activeIdx].Status != "failed" && outcome.Stages[activeIdx].Status != "skipped" {
				emit(activeIdx, "running", fmt.Sprintf("执行中（实时日志 %d 字符）…", len([]rune(live))), liveTail, stepStartTimes[activeIdx], nil)
			}
		})
		stopSeg()
		if err != nil {
			return failRun(activeIdx, "单次会话执行失败: "+err.Error(), out)
		}
		if dec, needsDec := detectDecisionFromOutput(parentCtx, opts, stageKeys[activeIdx], out); needsDec {
			dec.StageSeq = activeIdx
			dec.StageName = stageKeys[activeIdx]
			dec.Transcript = truncateText(stripStepMarkers(strings.TrimSpace(out)), 8000)
			now := time.Now().UTC()
			emit(activeIdx, "waiting_input", "等待人工决策："+truncateLine(dec.Question, 60), stripStepMarkers(out), stepStartTimes[activeIdx], &now)
			outcome.Status = "waiting_input"
			outcome.OutputMD = stripStepMarkers(strings.TrimSpace(out))
			outcome.PendingDecision = dec
			return outcome
		}

		finalProg := parseStepMarkers(out, execCount)
		outcome.OutputMD = stripStepMarkers(strings.TrimSpace(out))
		extracted := extractStepSectionsFromMarkdown(outcome.OutputMD, execCount)
		now := time.Now().UTC()
		for i := 0; i < execCount; i++ {
			k := i + 1
			stStatus := "passed"
			stSummary := ""
			stLog := ""
			if doneRes, ok := finalProg.Done[k]; ok {
				stStatus = doneRes.Status
				stSummary = doneRes.Summary
			}
			if sec, ok := extracted[k]; ok {
				if stSummary == "" {
					stSummary = sec.Summary
				}
				if sec.Body != "" {
					stLog = sec.Body
				}
			}
			if stSummary == "" {
				if execCount == 1 {
					stSummary = firstSubstantiveSummaryLine(outcome.OutputMD, 120)
				}
				if stSummary == "" {
					stSummary = "已完成"
				}
			}
			if stLog == "" {
				if i == execCount-1 && outcome.OutputMD != "" {
					stLog = outcome.OutputMD
				} else {
					stLog = stSummary
				}
			}
			sStart := stepStartTimes[i]
			if sStart == nil {
				sStart = &stStart
			}
			emit(i, stStatus, stSummary, stLog, sStart, &now)
		}
	} else {
		// Segmented single-session path: split strictly at environment lock boundaries
		var segTranscript strings.Builder
		if strings.TrimSpace(opts.ResumeTranscript) != "" {
			segTranscript.WriteString(strings.TrimSpace(opts.ResumeTranscript) + "\n\n")
		}
		var allOutputs []string
		stepStartTimes := make([]*time.Time, execCount)

		for _, seg := range segments {
			segEndIdx := seg.StartIdx + len(seg.Steps)
			if opts.ResumeFromSeq > 0 && segEndIdx <= opts.ResumeFromSeq {
				for idx := seg.StartIdx; idx < segEndIdx; idx++ {
					outcome.Stages[idx].Status = "passed"
				}
				continue
			}

			segFirstIdx := seg.StartIdx
			segSteps := seg.Steps
			if opts.ResumeFromSeq > seg.StartIdx {
				for idx := seg.StartIdx; idx < opts.ResumeFromSeq && idx < segEndIdx; idx++ {
					outcome.Stages[idx].Status = "passed"
				}
				offset := opts.ResumeFromSeq - seg.StartIdx
				segFirstIdx = opts.ResumeFromSeq
				segSteps = seg.Steps[offset:]
			}
			if len(segSteps) == 0 {
				continue
			}

			earlyOut := func() *ExecuteOutcome {
				if parentCtx.Err() != nil || budget.Exhausted(nil) {
					res := failRun(segFirstIdx, "执行上下文已取消或超时", segTranscript.String())
					return &res
				}
				segStart := time.Now().UTC()
				stepStartTimes[segFirstIdx] = &segStart
				emit(segFirstIdx, "running", "正在执行中…", "", &segStart, nil)

				releaseLock, lerr := acquireStepEnvLock(parentCtx, opts, seg.EnvKey, stageKeys[segFirstIdx], func(waitMsg string) {
					emit(segFirstIdx, "running", waitMsg, "", &segStart, nil)
				})
				if lerr != nil {
					res := failRun(segFirstIdx, "等待环境锁中断: "+lerr.Error(), segTranscript.String())
					return &res
				}
				keepLock := false
				defer func() { releaseLock(keepLock) }()

				if seg.EnvKey != "" {
					emit(segFirstIdx, "running", fmt.Sprintf("已获取环境锁：%s，执行中…", seg.EnvKey), "", &segStart, nil)
				}

				segCtx, stopSeg := budget.Start(parentCtx, 0)
				defer stopSeg()

				var sop strings.Builder
				sop.WriteString(buildBaseContext(segCtx))
				if segTranscript.Len() > 0 {
					sop.WriteString("\n# 前序阶段已完成进展快照（请基于当前工作区与以下结论继续推进，勿重复已完成步骤）\n")
					sop.WriteString(truncateText(strings.TrimSpace(segTranscript.String()), 8000) + "\n")
				}
				if seg.EnvKey != "" {
					sop.WriteString(fmt.Sprintf("\n# 本分段已独占环境锁：%s\n请仅完成以下本分段步骤并尽快输出清晰结果，完成后平台会自动释放该环境锁供其他排队任务使用。\n", seg.EnvKey))
				}
				sop.WriteString("\n# 请在本次会话中严格按以下流程步骤依次连续执行，并在最终结果中逐项汇报每一步的执行结果\n")
				for j, st := range segSteps {
					stepNumber := segFirstIdx + j + 1
					sop.WriteString(fmt.Sprintf("\n## 步骤 %d：%s\n", stepNumber, st.Name))
					if strings.TrimSpace(st.Prompt) != "" {
						sop.WriteString(strings.TrimSpace(st.Prompt) + "\n")
					}
					if len(st.Commands) > 0 {
						sop.WriteString("需执行的命令：\n```bash\n" + strings.Join(st.Commands, "\n") + "\n```\n")
					}
					if st.OnFailure == "continue" {
						sop.WriteString("（本步若出现异常，记录事实后继续执行后续步骤，不要中途放弃。）\n")
					}
				}
				sop.WriteString("\n" + stepProgressProtocolPrompt)
				sop.WriteString("\n" + decisionProtocolPrompt)

				activeIdx := segFirstIdx
				out, err := invokeAgentCLIStream(segCtx, opts.Runner, workDir, sop.String(), func(live string) {
					nowTick := time.Now().UTC()
					prog := parseStepMarkers(live, execCount)
					liveTail := truncateTail(live, 12000)

					for k, doneRes := range prog.Done {
						idx := k - 1
						if idx < segFirstIdx || idx >= segEndIdx {
							continue
						}
						stStartRef := stepStartTimes[idx]
						if stStartRef == nil {
							tCopy := nowTick
							stepStartTimes[idx] = &tCopy
							stStartRef = &tCopy
						}
						sum := doneRes.Summary
						if sum == "" {
							sum = "已完成"
						}
						if outcome.Stages[idx].Status != doneRes.Status || outcome.Stages[idx].Summary != sum {
							emit(idx, doneRes.Status, sum, "", stStartRef, &nowTick)
						}
					}

					if prog.CurrentActive >= segFirstIdx+1 && prog.CurrentActive <= segEndIdx {
						nextIdx := prog.CurrentActive - 1
						for prev := segFirstIdx; prev < nextIdx; prev++ {
							if outcome.Stages[prev].Status == "running" || outcome.Stages[prev].Status == "pending" {
								pStart := stepStartTimes[prev]
								if pStart == nil {
									tCopy := nowTick
									stepStartTimes[prev] = &tCopy
									pStart = &tCopy
								}
								emit(prev, "passed", "已完成，已进入后续步骤", "", pStart, &nowTick)
							}
						}
						activeIdx = nextIdx
					}
					if stepStartTimes[activeIdx] == nil {
						tCopy := nowTick
						stepStartTimes[activeIdx] = &tCopy
					}
					if outcome.Stages[activeIdx].Status != "passed" && outcome.Stages[activeIdx].Status != "failed" && outcome.Stages[activeIdx].Status != "skipped" {
						emit(activeIdx, "running", fmt.Sprintf("执行中（实时日志 %d 字符）…", len([]rune(live))), liveTail, stepStartTimes[activeIdx], nil)
					}
				})
				if err != nil {
					res := failRun(activeIdx, "单次会话分段执行失败: "+err.Error(), out)
					return &res
				}
				if dec, needsDec := detectDecisionFromOutput(segCtx, opts, stageKeys[activeIdx], out); needsDec {
					keepLock = true
					cleanedOut := stripStepMarkers(strings.TrimSpace(out))
					dec.StageSeq = activeIdx
					dec.StageName = stageKeys[activeIdx]
					combinedSnap := strings.TrimSpace(segTranscript.String() + "\n" + cleanedOut)
					dec.Transcript = truncateText(combinedSnap, 8000)
					now := time.Now().UTC()
					emit(activeIdx, "waiting_input", "等待人工决策："+truncateLine(dec.Question, 60), cleanedOut, stepStartTimes[activeIdx], &now)
					outcome.Status = "waiting_input"
					outcome.OutputMD = cleanedOut
					outcome.PendingDecision = dec
					return &outcome
				}

				cleaned := stripStepMarkers(strings.TrimSpace(out))
				finalProg := parseStepMarkers(out, execCount)
				extracted := extractStepSectionsFromMarkdown(cleaned, execCount)
				now := time.Now().UTC()
				for idx := segFirstIdx; idx < segEndIdx; idx++ {
					k := idx + 1
					stStatus := "passed"
					stSummary := ""
					stLog := ""
					if doneRes, ok := finalProg.Done[k]; ok {
						stStatus = doneRes.Status
						stSummary = doneRes.Summary
					}
					if sec, ok := extracted[k]; ok {
						if stSummary == "" {
							stSummary = sec.Summary
						}
						if sec.Body != "" {
							stLog = sec.Body
						}
					}
					if stSummary == "" {
						if len(segSteps) == 1 {
							stSummary = firstSubstantiveSummaryLine(cleaned, 120)
						}
						if stSummary == "" {
							stSummary = "已完成"
						}
					}
					if stLog == "" {
						if idx == segEndIdx-1 && cleaned != "" {
							stLog = cleaned
						} else {
							stLog = stSummary
						}
					}
					sStart := stepStartTimes[idx]
					if sStart == nil {
						sStart = &segStart
					}
					emit(idx, stStatus, stSummary, stLog, sStart, &now)
				}
				if cleaned != "" {
					allOutputs = append(allOutputs, cleaned)
					segTranscript.WriteString(fmt.Sprintf("## 分段 [%s .. %s]\n%s\n\n", stageKeys[segFirstIdx], stageKeys[segEndIdx-1], truncateText(cleaned, 4000)))
				}
				return nil
			}()
			if earlyOut != nil {
				return *earlyOut
			}
		}
		outcome.OutputMD = strings.Join(allOutputs, "\n\n---\n\n")
	}

	var lastDiffBody string
	hadSoftFailure := false
	for idxOffset, st := range postSteps {
		stageIdx := execCount + idxOffset
		pStart := time.Now().UTC()
		emit(stageIdx, "running", "执行中…", "", &pStart, nil)
		postCtx, stopPost := budget.Start(parentCtx, st.TimeoutSec)
		switch strings.ToLower(strings.TrimSpace(st.Kind)) {
		case "scope_guard":
			ok, summary, df, dl, db := ws.evaluateScopeGuard(postCtx, c)
			stopPost()
			outcome.DiffFiles, outcome.DiffLines, outcome.DiffSummary, lastDiffBody = df, dl, summary, db
			outcome.RepoResults = ws.toRepoTargets()
			if !ok {
				if st.OnFailure == "continue" {
					hadSoftFailure = true
					fin := time.Now().UTC()
					emit(stageIdx, "failed", "范围守卫拦截（已记录）："+summary, db, &pStart, &fin)
					continue
				}
				return failRun(stageIdx, "范围守卫拦截："+summary, db)
			}
			fin := time.Now().UTC()
			emit(stageIdx, "passed", summary, db, &pStart, &fin)
		case "llm_review":
			if opts.OnReview == nil {
				stopPost()
				outcome.ReviewPassed = true
				fin := time.Now().UTC()
				emit(stageIdx, "skipped", "未注入大模型审校器，跳过", "", &pStart, &fin)
				continue
			}
			rc := c
			if strings.TrimSpace(st.Prompt) != "" {
				rc.AcceptanceCriteria = strings.TrimSpace(rc.AcceptanceCriteria + "\n\n" + st.Prompt)
			}
			revOK, revMD := opts.OnReview(postCtx, rc, outcome.DiffSummary, lastDiffBody, outcome.OutputMD)
			stopPost()
			outcome.ReviewPassed = revOK
			outcome.ReviewMD = revMD
			fin := time.Now().UTC()
			if revOK {
				emit(stageIdx, "passed", "独立大模型审校通过", revMD, &pStart, &fin)
			} else {
				hadSoftFailure = true
				emit(stageIdx, "failed", "独立大模型审校标记需人工复核", revMD, &pStart, &fin)
			}
		case "deliver":
			if c.WorkspaceMode == "readonly" {
				stopPost()
				fin := time.Now().UTC()
				emit(stageIdx, "passed", "只读执行结论已归档（零代码改动）", "", &pStart, &fin)
				continue
			}
			policy := strings.TrimSpace(st.DeliveryPolicy)
			if policy == "" {
				policy = strings.TrimSpace(opts.Run.DeliveryPolicy)
			}
			if policy == "" {
				policy = opts.Template.DeliveryPolicy
			}
			primarySHA, deliverLog, derr := ws.deliverChanges(postCtx, opts.Template.ID, c.Goal, policy, outcome.ReviewPassed, outcome.ReviewMD)
			stopPost()
			if derr != nil {
				return failRun(stageIdx, derr.Error(), deliverLog)
			}
			outcome.CommitSHA = primarySHA
			outcome.RepoResults = ws.toRepoTargets()
			fin := time.Now().UTC()
			emit(stageIdx, "passed", deliverLog, deliverLog, &pStart, &fin)
		default:
			stopPost()
		}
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
	if outcome.Status == "running" {
		if hadSoftFailure || (outcome.ReviewMD != "" && !outcome.ReviewPassed) {
			outcome.Status = "needs_review"
		} else {
			outcome.Status = "succeeded"
		}
	}
	return outcome
}

// RemoveWorktree safely removes an isolated git worktree directory and prunes metadata.
func RemoveWorktree(ctx context.Context, repoPath, worktreePath string) error {
	wt := strings.TrimSpace(worktreePath)
	if wt == "" {
		return nil
	}
	if strings.TrimSpace(repoPath) != "" {
		_, _ = runGit(ctx, repoPath, "worktree", "remove", "--force", wt)
		_, _ = runGit(ctx, repoPath, "worktree", "prune")
	}
	if _, err := os.Stat(wt); err == nil {
		return os.RemoveAll(wt)
	}
	return nil
}

// IsWithinTimeWindow checks whether now falls inside "HH:MM-HH:MM" (supports
// cross-midnight windows like "23:00-07:00"). Empty window always returns true.
func IsWithinTimeWindow(window string, now time.Time) bool {
	w := strings.TrimSpace(window)
	if w == "" {
		return true
	}
	parts := strings.Split(w, "-")
	if len(parts) != 2 {
		return true
	}
	startMin, ok1 := parseHHMM(parts[0])
	endMin, ok2 := parseHHMM(parts[1])
	if !ok1 || !ok2 {
		return true
	}
	cur := now.Hour()*60 + now.Minute()
	if startMin <= endMin {
		return cur >= startMin && cur <= endMin
	}
	// Cross-midnight window (e.g. 23:00-07:00)
	return cur >= startMin || cur <= endMin
}

func parseHHMM(s string) (int, bool) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 2 {
		return 0, false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}

func IsProtectedBranch(branch string) bool {
	b := strings.ToLower(strings.TrimSpace(branch))
	if b == "main" || b == "master" || b == "develop" || b == "prod" || b == "production" {
		return true
	}
	return strings.HasPrefix(b, "release/") || strings.HasPrefix(b, "hotfix/")
}

func evaluateScopeGuard(ctx context.Context, workDir string, c domain.RunContract, baselineStatus string) (ok bool, summary string, diffFiles, diffLines int, diffBody string) {
	if strings.TrimSpace(workDir) == "" {
		if c.WorkspaceMode == "readonly" {
			return true, "无绑定本地仓库（只读模式通过）", 0, 0, ""
		}
		return false, "缺少工作目录", 0, 0, ""
	}
	curStatus, err := runGit(ctx, workDir, "status", "--porcelain")
	if err != nil {
		return false, "读取 git status 失败: " + err.Error(), 0, 0, ""
	}
	if c.WorkspaceMode == "readonly" {
		if strings.TrimSpace(curStatus) != strings.TrimSpace(baselineStatus) {
			return false, "只读工作流严禁修改仓库文件，检测到未授权文件变更", len(parseChangedFiles(curStatus)), 0, curStatus
		}
		return true, "只读校验通过（仓库零文件改动）", 0, 0, ""
	}

	changedFiles := parseChangedFiles(curStatus)
	diffFiles = len(changedFiles)

	numstat, _ := runGit(ctx, workDir, "diff", "--numstat")
	for _, line := range strings.Split(numstat, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			if a, err := strconv.Atoi(fields[0]); err == nil {
				diffLines += a
			}
			if d, err := strconv.Atoi(fields[1]); err == nil {
				diffLines += d
			}
		}
	}
	// Include line count of untracked new files
	for _, line := range strings.Split(curStatus, "\n") {
		if strings.HasPrefix(line, "?? ") {
			rel := strings.TrimSpace(strings.TrimPrefix(line, "?? "))
			if raw, err := os.ReadFile(filepath.Join(workDir, rel)); err == nil {
				diffLines += bytes.Count(raw, []byte("\n")) + 1
			}
		}
	}

	diffBody, _ = runGit(ctx, workDir, "diff", "--stat")
	if fullDiff, err := runGit(ctx, workDir, "diff"); err == nil && fullDiff != "" {
		diffBody = diffBody + "\n\n" + truncateText(fullDiff, 8000)
	}

	// Check forbidden paths
	for _, f := range changedFiles {
		for _, pat := range c.ForbiddenPaths {
			if matchPathRule(f, pat) {
				return false, fmt.Sprintf("文件 %q 命中禁止路径规则 %q", f, pat), diffFiles, diffLines, diffBody
			}
		}
	}
	// Check allowed path whitelist when non-empty
	if len(c.AllowedPaths) > 0 {
		for _, f := range changedFiles {
			matched := false
			for _, pat := range c.AllowedPaths {
				if matchPathRule(f, pat) {
					matched = true
					break
				}
			}
			if !matched {
				return false, fmt.Sprintf("文件 %q 不在允许修改白名单 [%s] 内", f, strings.Join(c.AllowedPaths, ", ")), diffFiles, diffLines, diffBody
			}
		}
	}
	if c.MaxDiffFiles > 0 && diffFiles > c.MaxDiffFiles {
		return false, fmt.Sprintf("改动文件数 %d 超过上限 %d", diffFiles, c.MaxDiffFiles), diffFiles, diffLines, diffBody
	}
	if c.MaxDiffLines > 0 && diffLines > c.MaxDiffLines {
		return false, fmt.Sprintf("改动行数 %d 超过上限 %d", diffLines, c.MaxDiffLines), diffFiles, diffLines, diffBody
	}
	return true, fmt.Sprintf("范围守卫通过（改动 %d 文件 / %d 行）", diffFiles, diffLines), diffFiles, diffLines, diffBody
}

func matchPathRule(filePath, pattern string) bool {
	fp := filepath.ToSlash(strings.TrimSpace(filePath))
	pat := filepath.ToSlash(strings.TrimSpace(pattern))
	if pat == "" {
		return false
	}
	if strings.HasSuffix(pat, "/**") {
		prefix := strings.TrimSuffix(pat, "/**")
		return fp == prefix || strings.HasPrefix(fp, prefix+"/")
	}
	if ok, _ := path.Match(pat, fp); ok {
		return true
	}
	if ok, _ := path.Match(pat, path.Base(fp)); ok {
		return true
	}
	return strings.HasPrefix(fp, pat)
}

func parseChangedFiles(porcelain string) []string {
	var out []string
	seen := map[string]bool{}
	for _, line := range strings.Split(porcelain, "\n") {
		if len(line) < 4 {
			continue
		}
		rel := strings.TrimSpace(line[3:])
		if idx := strings.Index(rel, " -> "); idx >= 0 {
			rel = strings.TrimSpace(rel[idx+4:])
		}
		rel = strings.Trim(rel, `"`)
		if rel != "" && !seen[rel] {
			seen[rel] = true
			out = append(out, rel)
		}
	}
	return out
}

func resolveAgentCLIExec(binName string) ([]string, string) {
	extraDirs := []string{"/opt/homebrew/bin", "/usr/local/bin"}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		extraDirs = append([]string{
			filepath.Join(home, ".npm-global", "bin"),
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, "go", "bin"),
		}, extraDirs...)
	}
	curPath := os.Getenv("PATH")
	parts := strings.Split(curPath, string(os.PathListSeparator))
	seen := map[string]bool{}
	merged := make([]string, 0, len(parts)+len(extraDirs))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" && !seen[p] {
			seen[p] = true
			merged = append(merged, p)
		}
	}
	for _, d := range extraDirs {
		if d != "" && !seen[d] {
			seen[d] = true
			merged = append(merged, d)
		}
	}
	newPath := strings.Join(merged, string(os.PathListSeparator))
	env := make([]string, 0, len(os.Environ())+1)
	replacedPath := false
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "PATH=") {
			env = append(env, "PATH="+newPath)
			replacedPath = true
		} else {
			env = append(env, kv)
		}
	}
	if !replacedPath {
		env = append(env, "PATH="+newPath)
	}

	resolved := binName
	if !strings.Contains(binName, string(os.PathSeparator)) {
		if lp, err := exec.LookPath(binName); err == nil {
			resolved = lp
		} else {
			for _, d := range extraDirs {
				cand := filepath.Join(d, binName)
				if st, err := os.Stat(cand); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
					resolved = cand
					break
				}
			}
		}
	}
	return env, resolved
}

// injectCodexSkipGitRepoCheckIfNeeded automatically adds --skip-git-repo-check
// after `codex exec` when workDir is not itself a git repository root (such as
// a multi-repo joint workspace parent dir or a readonly no-repo run).
func injectCodexSkipGitRepoCheckIfNeeded(r domain.AgentRunner, binName, workDir string, args []string) []string {
	isCodex := strings.EqualFold(r.Driver, "codex_cli") || strings.EqualFold(filepath.Base(binName), "codex")
	if !isCodex || len(args) == 0 || args[0] != "exec" {
		return args
	}
	for _, a := range args {
		if a == "--skip-git-repo-check" {
			return args
		}
	}
	if workDir != "" {
		if st, err := os.Stat(filepath.Join(workDir, ".git")); err == nil && st != nil {
			return args
		}
	}
	out := make([]string, 0, len(args)+1)
	out = append(out, args[0], "--skip-git-repo-check")
	out = append(out, args[1:]...)
	return out
}

// ResolveAgentCLIExec enriches PATH with common user-local tool dirs and resolves binName.
func ResolveAgentCLIExec(binName string) ([]string, string, bool) {
	env, resolved := resolveAgentCLIExec(binName)
	if strings.Contains(resolved, string(os.PathSeparator)) {
		if st, err := os.Stat(resolved); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return env, resolved, true
		}
		return env, resolved, false
	}
	if lp, err := exec.LookPath(resolved); err == nil {
		return env, lp, true
	}
	return env, resolved, false
}

// ProbeAgentCLI runs a lightweight one-shot prompt against an AgentRunner to
// verify live credentials & model connectivity.
func ProbeAgentCLI(ctx context.Context, r domain.AgentRunner, workDir, prompt string) (string, error) {
	return invokeAgentCLIStream(ctx, r, workDir, prompt, nil)
}

func truncateTail(s string, maxRunes int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= maxRunes {
		return string(r)
	}
	return "…（前文已折叠，显示最新日志）…\n" + string(r[len(r)-maxRunes:])
}

type cliInvokeOptions struct {
	Runner            domain.AgentRunner
	WorkDir           string
	Prompt            string
	RunID             string
	Stage             string
	InactivityTimeout time.Duration
	SessionID         string
	SteerCh           <-chan domain.AutoRunSteer
	OnChunk           func(live string)
	OnSessionID       func(string)
	OnEvent           func(domain.AutoRunEvent)
	OnHeartbeat       func()
}

type cliInvokeResult struct {
	Output         string
	SessionID      string
	SteerRequested *domain.AutoRunSteer
}

func invokeAgentCLI(ctx context.Context, runner domain.AgentRunner, workDir, prompt string) (string, error) {
	return invokeAgentCLIStream(ctx, runner, workDir, prompt, nil)
}

func invokeAgentCLIStream(ctx context.Context, runner domain.AgentRunner, workDir, prompt string, onChunk func(live string)) (string, error) {
	hooks := getRunExecHooks(ctx)
	invOpts := cliInvokeOptions{
		Runner:  runner,
		WorkDir: workDir,
		Prompt:  prompt,
		OnChunk: onChunk,
	}
	if hooks != nil {
		invOpts.RunID = hooks.runID
		invOpts.Stage = hooks.getStage()
		if strings.TrimSpace(invOpts.WorkDir) == "" {
			if artDir := hooks.artifactsStore().Dir(); artDir != "" {
				invOpts.WorkDir = artDir
			}
		}
		invOpts.InactivityTimeout = hooks.inactivityTimeout
		if stepOverride := getStepInactivityOverride(ctx); stepOverride > 0 {
			invOpts.InactivityTimeout = stepOverride
		}
		invOpts.SessionID = hooks.getSessionID()
		invOpts.SteerCh = hooks.steerCh
		invOpts.OnSessionID = hooks.setSessionID
		invOpts.OnEvent = hooks.onEvent
		invOpts.OnHeartbeat = hooks.onHeartbeat
	}
	res, err := invokeAgentCLIV2(ctx, invOpts)
	if res.SessionID != "" && hooks != nil {
		hooks.setSessionID(res.SessionID)
	}
	if res.SteerRequested != nil && hooks != nil {
		hooks.setSteer(*res.SteerRequested)
	}
	return res.Output, err
}

func invokeAgentCLIV2(ctx context.Context, opts cliInvokeOptions) (cliInvokeResult, error) {
	runner := opts.Runner
	workDir := strings.TrimSpace(opts.WorkDir)
	if workDir == "" {
		workDir = os.TempDir()
	}
	prompt := opts.Prompt
	tpl := strings.TrimSpace(runner.CommandTemplate)
	if tpl == "" {
		switch runner.Driver {
		case "codex_cli":
			tpl = CodexCmdWorkspaceNet
		case "claude_code":
			tpl = "claude -p \"{prompt}\""
		default:
			return cliInvokeResult{}, errors.New("AgentRunner 缺少 command_template")
		}
	}
	fields := splitArgs(tpl)
	if len(fields) == 0 {
		return cliInvokeResult{}, errors.New("command_template 无效")
	}
	usedPrompt := false
	var promptFilePath string
	if strings.Contains(tpl, "{prompt_file}") {
		if f, ferr := os.CreateTemp("", "lagrangian-prompt-*.md"); ferr == nil {
			_, _ = f.WriteString(prompt)
			_ = f.Close()
			promptFilePath = f.Name()
			defer os.Remove(promptFilePath)
		}
	}
	args := make([]string, 0, len(fields)-1)
	for _, tok := range fields[1:] {
		rep := tok
		for _, ph := range []string{"{{workdir}}", "{{worktree}}", "{workdir}", "{worktree}", "{{repo}}", "{repo}"} {
			rep = strings.ReplaceAll(rep, ph, workDir)
		}
		if promptFilePath != "" {
			for _, ph := range []string{"{{prompt_file}}", "{prompt_file}"} {
				if strings.Contains(rep, ph) {
					rep = strings.ReplaceAll(rep, ph, promptFilePath)
					usedPrompt = true
				}
			}
		}
		for _, ph := range []string{"{{prompt}}", "{prompt}"} {
			if strings.Contains(rep, ph) {
				rep = strings.ReplaceAll(rep, ph, prompt)
				usedPrompt = true
			}
		}
		args = append(args, rep)
	}
	args = injectCodexSkipGitRepoCheckIfNeeded(runner, fields[0], workDir, args)

	// Prefer native CLI session resume when a session ID was previously captured
	// for this runner; fall back to fresh invocation if resume fails due to CLI/session mismatch.
	usingResume := false
	freshArgs := InjectJSONStreamFlag(runner, fields[0], args)
	execArgs := freshArgs
	if strings.TrimSpace(opts.SessionID) != "" {
		if resumedArgs, ok := BuildNativeResumeArgs(runner, fields[0], args, opts.SessionID, prompt); ok {
			execArgs = resumedArgs
			usedPrompt = true
			usingResume = true
		}
	}

	res, err := runCLIProcessOnce(ctx, fields[0], execArgs, workDir, prompt, usedPrompt, opts)
	if err != nil && usingResume && !errors.Is(err, ErrInactivityTimeout) && !errors.Is(err, ErrSteerRequested) && ctx.Err() == nil {
		cat := ClassifyExecutionError(err.Error(), res.Output)
		// Only fall back to fresh session when the resume command/session itself failed (not quota/auth).
		if !ShouldFailoverRunner(cat) {
			if opts.OnEvent != nil {
				opts.OnEvent(domain.AutoRunEvent{
					RunID:     opts.RunID,
					Stage:     opts.Stage,
					Kind:      "system",
					Title:     "原生会话续接回退",
					Body:      "原生会话续接失败，已自动降级为同工作区新会话执行：" + clipRunes(err.Error(), 200),
					CreatedAt: time.Now().UTC(),
				})
			}
			return runCLIProcessOnce(ctx, fields[0], freshArgs, workDir, prompt, usedPrompt, opts)
		}
	}
	return res, err
}

func runCLIProcessOnce(
	ctx context.Context,
	binName string,
	args []string,
	workDir, prompt string,
	usedPrompt bool,
	opts cliInvokeOptions,
) (cliInvokeResult, error) {
	enrichedEnv, resolvedBin := resolveAgentCLIExec(binName)
	cmd := exec.Command(resolvedBin, args...)
	configureProcessGroup(cmd)
	cmd.Env = enrichedEnv
	if workDir != "" {
		cmd.Dir = workDir
	}
	if !usedPrompt {
		cmd.Stdin = strings.NewReader(prompt)
	}

	collector := NewStreamCollector(opts.RunID, opts.Stage, opts.OnSessionID, opts.OnEvent)

	var stdout, stderr, combinedBuf bytes.Buffer
	sharedMu := &sync.Mutex{}
	lastActivity := time.Now()
	lastEmit := time.Time{}
	var baselineCPU int64
	var hasBaselineCPU bool
	var graceExtended bool

	touchActivity := func() {
		sharedMu.Lock()
		lastActivity = time.Now()
		hasBaselineCPU = false
		graceExtended = false
		sharedMu.Unlock()
	}
	emitChunk := func() {
		touchActivity()
		if opts.OnChunk == nil {
			return
		}
		sharedMu.Lock()
		if time.Since(lastEmit) < 1500*time.Millisecond {
			sharedMu.Unlock()
			return
		}
		lastEmit = time.Now()
		var snap string
		if collector.SawJSON() {
			snap = collector.LiveText()
		}
		if snap == "" {
			snap = strings.TrimSpace(combinedBuf.String())
		}
		sharedMu.Unlock()
		if snap != "" {
			opts.OnChunk(snap)
		}
	}

	cmd.Stdout = &streamSink{
		mu:       sharedMu,
		target:   &stdout,
		combined: &combinedBuf,
		onBytes:  collector.WriteChunk,
		notify:   emitChunk,
	}
	cmd.Stderr = &streamSink{
		mu:       sharedMu,
		target:   &stderr,
		combined: &combinedBuf,
		notify:   emitChunk,
	}

	if err := cmd.Start(); err != nil {
		return cliInvokeResult{}, fmt.Errorf("启动执行器失败: %w", err)
	}

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- cmd.Wait()
	}()

	inactivity := opts.InactivityTimeout
	var watchTicker *time.Ticker
	var watchC <-chan time.Time
	if inactivity > 0 {
		tickInterval := inactivity / 4
		if tickInterval < 100*time.Millisecond {
			tickInterval = 100 * time.Millisecond
		}
		if tickInterval > 15*time.Second {
			tickInterval = 15 * time.Second
		}
		watchTicker = time.NewTicker(tickInterval)
		watchC = watchTicker.C
		defer watchTicker.Stop()
	}

	var hbTicker *time.Ticker
	var hbC <-chan time.Time
	if opts.OnHeartbeat != nil {
		hbTicker = time.NewTicker(15 * time.Second)
		hbC = hbTicker.C
		defer hbTicker.Stop()
	}

	var waitErr error
	var inactivityTriggered bool
	var inactivityElapsed time.Duration
	var steered *domain.AutoRunSteer

	for {
		select {
		case waitErr = <-doneCh:
			goto finished
		case <-ctx.Done():
			terminateProcessGroup(cmd, doneCh, 5*time.Second)
			waitErr = ctx.Err()
			goto finished
		case st := <-opts.SteerCh:
			cp := st
			steered = &cp
			terminateProcessGroup(cmd, doneCh, 5*time.Second)
			waitErr = ErrSteerRequested
			goto finished
		case <-hbC:
			opts.OnHeartbeat()
		case <-watchC:
			sharedMu.Lock()
			idle := time.Since(lastActivity)
			cpuSampled := hasBaselineCPU
			prevCPU := baselineCPU
			alreadyExtended := graceExtended
			sharedMu.Unlock()

			if inactivity > 0 && idle >= inactivity/2 && !cpuSampled && cmd.Process != nil {
				if c, ok := processGroupCPUMillis(cmd.Process.Pid); ok {
					sharedMu.Lock()
					baselineCPU = c
					hasBaselineCPU = true
					sharedMu.Unlock()
				}
			}

			if inactivity > 0 && idle >= inactivity {
				maxSilent := inactivity * 2
				extended := false
				if idle < maxSilent && cpuSampled && cmd.Process != nil {
					if curCPU, ok := processGroupCPUMillis(cmd.Process.Pid); ok {
						if delta := curCPU - prevCPU; delta >= 50 {
							sharedMu.Lock()
							baselineCPU = curCPU
							graceExtended = true
							sharedMu.Unlock()
							extended = true
							if opts.OnHeartbeat != nil {
								opts.OnHeartbeat()
							}
							if !alreadyExtended && opts.OnEvent != nil {
								opts.OnEvent(domain.AutoRunEvent{
									RunID:     opts.RunID,
									Stage:     opts.Stage,
									Kind:      "system",
									Title:     "静默宽限延展",
									Body:      fmt.Sprintf("子进程持续活跃运行（CPU 增量 +%dms），自动延展静默超时上限至 %s，避免误杀长回复生成。", delta, maxSilent.Round(time.Second)),
									CreatedAt: time.Now().UTC(),
								})
							}
						}
					}
				}
				if !extended {
					inactivityTriggered = true
					inactivityElapsed = idle
					terminateProcessGroup(cmd, doneCh, 5*time.Second)
					waitErr = ErrInactivityTimeout
					goto finished
				}
			}
		}
	}

finished:
	collector.Flush()
	rawStdout := strings.TrimSpace(stdout.String())
	finalOut := rawStdout
	if collector.SawJSON() {
		if ft := collector.FinalText(); ft != "" {
			finalOut = ft
		} else if lt := collector.LiveText(); lt != "" {
			finalOut = lt
		}
	}
	combined := finalOut
	if stderr.Len() > 0 {
		if combined != "" {
			combined += "\n"
		}
		combined += strings.TrimSpace(stderr.String())
	}

	res := cliInvokeResult{
		Output:         finalOut,
		SessionID:      collector.SessionID(),
		SteerRequested: steered,
	}
	if steered != nil {
		return res, ErrSteerRequested
	}
	if inactivityTriggered {
		shown := inactivityElapsed.Round(time.Second)
		if shown < inactivity.Round(time.Second) {
			shown = inactivity.Round(time.Second)
		}
		return cliInvokeResult{
			Output:    combined,
			SessionID: collector.SessionID(),
		}, fmt.Errorf("%w: 连续 %s 无任何输出，已自动终止进程组", ErrInactivityTimeout, shown)
	}
	if waitErr != nil {
		return cliInvokeResult{
			Output:    combined,
			SessionID: collector.SessionID(),
		}, fmt.Errorf("%v: %s", waitErr, extractCLIErrorSummary(combined, 240))
	}
	return res, nil
}

type streamSink struct {
	mu       *sync.Mutex
	target   *bytes.Buffer
	combined *bytes.Buffer
	onBytes  func([]byte)
	notify   func()
}

func (s *streamSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	_, _ = s.target.Write(p)
	_, _ = s.combined.Write(p)
	s.mu.Unlock()
	if s.onBytes != nil {
		s.onBytes(p)
	}
	if s.notify != nil {
		s.notify()
	}
	return len(p), nil
}

// isUnifiedDiffNoiseLine identifies unified-diff content lines so
// extractCLIErrorSummary does not misreport code lines (e.g. "+ error: ...")
// as execution errors when a process exits due to a signal or failure.
func isUnifiedDiffNoiseLine(rawLine string) bool {
	if strings.HasPrefix(rawLine, "diff --git ") || strings.HasPrefix(rawLine, "@@ ") {
		return true
	}
	if strings.HasPrefix(rawLine, "--- ") && strings.Contains(rawLine, "FAIL:") {
		return false
	}
	if strings.HasPrefix(rawLine, "+") && !strings.HasPrefix(rawLine, "+++") {
		return true
	}
	if strings.HasPrefix(rawLine, "-") && !strings.HasPrefix(rawLine, "---") {
		return true
	}
	return false
}

// extractCLIErrorSummary pulls the most relevant error line from CLI output
// (preferring trailing ERROR/fatal lines over leading deprecation warnings).
func extractCLIErrorSummary(combined string, maxRunes int) string {
	lines := strings.Split(strings.TrimSpace(combined), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		raw := lines[i]
		line := strings.TrimSpace(raw)
		if line == "" || isUnifiedDiffNoiseLine(raw) {
			continue
		}
		lower := strings.ToLower(line)
		if strings.Contains(lower, "error:") ||
			strings.HasPrefix(lower, "fatal:") ||
			strings.Contains(lower, "unexpected status") ||
			strings.Contains(lower, "not found") ||
			strings.Contains(lower, "permission denied") ||
			strings.Contains(lower, "command not found") {
			return truncateLine(line, maxRunes)
		}
	}
	for i := len(lines) - 1; i >= 0; i-- {
		raw := lines[i]
		line := strings.TrimSpace(raw)
		if line != "" && !isUnifiedDiffNoiseLine(raw) && !strings.HasPrefix(strings.ToLower(line), "warning:") {
			return truncateLine(line, maxRunes)
		}
	}
	return truncateLine(combined, maxRunes)
}

func runShellCommand(ctx context.Context, workDir, command string) (string, error) {
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	if workDir != "" {
		cmd.Dir = workDir
	}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return strings.TrimSpace(buf.String()), err
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return strings.TrimSpace(stdout.String()), errors.New(msg)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func mergeContract(tpl domain.WorkflowTemplate, c domain.RunContract) domain.RunContract {
	if c.WorkspaceMode == "" {
		c.WorkspaceMode = tpl.WorkspaceMode
	}
	if len(c.Stages) == 0 {
		c.Stages = append([]string{}, tpl.Stages...)
	}
	if len(c.Steps) == 0 && len(c.Stages) == 0 && len(tpl.Steps) > 0 {
		c.Steps = append([]domain.WorkflowStep{}, tpl.Steps...)
		if len(c.Edges) == 0 && len(tpl.Edges) > 0 {
			c.Edges = append([]domain.WorkflowEdge{}, tpl.Edges...)
		}
	}
	if strings.TrimSpace(c.StepExecutionMode) == "" {
		c.StepExecutionMode = tpl.StepExecutionMode
	}
	if strings.TrimSpace(c.PromptTemplate) == "" {
		c.PromptTemplate = tpl.PromptTemplate
	}
	if len(c.AllowedPaths) == 0 {
		c.AllowedPaths = append([]string{}, tpl.AllowedPaths...)
	}
	if len(c.ForbiddenPaths) == 0 {
		c.ForbiddenPaths = append([]string{}, tpl.ForbiddenPaths...)
	}
	if len(c.VerifyCommands) == 0 {
		c.VerifyCommands = append([]string{}, tpl.VerifyCommands...)
	}
	if strings.TrimSpace(c.ReproduceCommand) == "" {
		c.ReproduceCommand = tpl.ReproduceCommand
	}
	if c.MaxDiffFiles == 0 {
		c.MaxDiffFiles = tpl.MaxDiffFiles
	}
	if c.MaxDiffLines == 0 {
		c.MaxDiffLines = tpl.MaxDiffLines
	}
	if c.MaxFixRounds == 0 {
		c.MaxFixRounds = tpl.MaxFixRounds
	}
	if c.TimeoutSec <= 0 {
		c.TimeoutSec = tpl.TimeoutSec
	}
	return c
}

func sanitizeBranchPart(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "task"
	}
	return b.String()
}

func splitArgs(raw string) []string {
	var out []string
	var cur strings.Builder
	var quote rune
	inTok := false
	for _, r := range raw {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote = r
			inTok = true
		case r == ' ' || r == '\t' || r == '\n':
			if inTok {
				out = append(out, cur.String())
				cur.Reset()
				inTok = false
			}
		default:
			cur.WriteRune(r)
			inTok = true
		}
	}
	if inTok {
		out = append(out, cur.String())
	}
	return out
}

func truncateText(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "\n…(truncated)"
}

func truncateLine(s string, max int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

func materializeStagedFiles(runID string, files []domain.RunStagedFile) (string, string) {
	if len(files) == 0 {
		return "", ""
	}
	dir := filepath.Join(os.TempDir(), "lagrangian-ctx-"+sanitizeBranchPart(runID))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", ""
	}
	var b strings.Builder
	b.WriteString("## 挂载的附件与工单文件（已落盘至隔离上下文目录，不会污染代码仓库）\n")
	written := 0
	for i, f := range files {
		baseName := filepath.Base(strings.TrimSpace(f.Filename))
		if baseName == "" || baseName == "." || baseName == "/" {
			baseName = fmt.Sprintf("attachment-%d.bin", i+1)
		}
		dst := filepath.Join(dir, fmt.Sprintf("%02d_%s", i+1, baseName))
		var raw []byte
		var err error
		if f.DataB64 != "" {
			raw, err = base64.StdEncoding.DecodeString(f.DataB64)
		} else if f.LocalPath != "" {
			raw, err = os.ReadFile(f.LocalPath)
		}
		if err != nil || len(raw) == 0 {
			continue
		}
		if err := os.WriteFile(dst, raw, 0o644); err != nil {
			continue
		}
		written++
		srcLabel := f.Source
		if srcLabel == "" {
			srcLabel = "upload"
		}
		b.WriteString(fmt.Sprintf("- `%s`（来源：%s，类型：%s，大小：%d 字节）\n", dst, srcLabel, f.MimeType, len(raw)))
		if len(raw) <= 8192 && isPreviewableTextFile(baseName, f.MimeType, raw) {
			b.WriteString("```text\n" + truncateText(strings.TrimSpace(string(raw)), 3000) + "\n```\n")
		}
	}
	if written == 0 {
		_ = os.RemoveAll(dir)
		return "", ""
	}
	b.WriteString("提示：若包含截图或日志附件，请直接读取上述绝对路径文件获取完整信息。\n")
	return dir, b.String()
}

func isPreviewableTextFile(filename, mimeType string, raw []byte) bool {
	if !utf8.Valid(raw) {
		return false
	}
	mt := strings.ToLower(strings.TrimSpace(mimeType))
	if strings.HasPrefix(mt, "text/") || strings.Contains(mt, "json") || strings.Contains(mt, "yaml") || strings.Contains(mt, "xml") {
		return true
	}
	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".txt", ".log", ".md", ".json", ".yaml", ".yml", ".xml", ".csv", ".sql", ".go", ".ts", ".js", ".py", ".sh", ".conf", ".ini":
		return true
	}
	return false
}
