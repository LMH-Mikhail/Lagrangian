// Package runner 实现 lagrangian-server（local_runner）与 lagrangian-agent（remote_worker）
// 共用的 7x24 自主任务执行引擎。
// 核心安全与可靠性红线：
// 1. 隔离 Git Worktree：所有写操作均在分离头指针隔离工作区中执行，绝不污染用户主工作目录；
// 2. 只读零改动校验：readonly 模式前后比对 git status，发现未授权文件修改立即拦截；
// 3. 范围守卫（Scope Guard）：强制校验路径白黑名单及最大变更文件数/行数阈值；
// 4. 受保护分支红线：禁止在 main/master/develop/prod/release/*/hotfix/* 上自动提交或推送；
// 5. 有界自动修复与 TDD 复现门禁：验证失败按 MaxFixRounds 限次修复，并在每轮修复后复查范围守卫。
package runner

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

// StageUpdateFunc 在阶段状态、摘要或实时日志变化时触发，用于持久化与前端实时推送。
type StageUpdateFunc func(stage domain.AutoRunStage)

// WorkspaceReadyFunc 在隔离 Worktree 准备就绪后回调，便于调度层提前落库分支与目录路径。
type WorkspaceReadyFunc func(workBranch, worktreePath string, repos []domain.RunRepoTarget)

// ReviewFunc 注入独立大模型审校能力，基于契约、Diff 与输出判断是否偏离目标或遗漏验收项。
type ReviewFunc func(ctx context.Context, contract domain.RunContract, diffSummary, diffBody, outputMD string) (passed bool, reviewMD string)

// DetectDecisionFunc 注入可选的语义分类器，用于识别未严格遵循 [[NEED_DECISION]] 标签的人工确认请求。
type DetectDecisionFunc func(ctx context.Context, stageName, output string) (*domain.PendingDecisionPrompt, bool)

// ExecuteOptions 封装单次 AutoRun 执行所需的全部输入契约、断点恢复上下文与运行时回调钩子。
type ExecuteOptions struct {
	Run               domain.AutoRun
	Template          domain.WorkflowTemplate
	Runner            domain.AgentRunner
	ExtraContext      string
	StagedFiles       []domain.RunStagedFile // 待落盘至仓库外隔离目录的工单附件或上传文件
	WorktreeBaseDir   string                 // 隔离 Worktree 根存储目录（为空时回退系统临时目录）
	ResumeFromSeq     int                    // 断点恢复跳过的已完成阶段数（0 表示全新执行）
	ResumeTranscript  string                 // 挂起前累积的执行纪要（DAG 模式下含检查点标记）
	ResolvedDecisions []domain.AutoRunDecision
	InactivityTimeout time.Duration              // 静默看门狗超时覆盖值（<=0 时依次回退契约/Runner/默认 10 分钟）
	CLISessionID      string                     // 历史原生 CLI 会话 ID，用于同步续接
	SteerCh           <-chan domain.AutoRunSteer // 人工实时 Steer 介入通道
	OnStage           StageUpdateFunc
	OnWorkspaceReady  WorkspaceReadyFunc
	OnReview          ReviewFunc
	OnDetectDecision  DetectDecisionFunc
	OnSessionID       func(sessionID string)
	OnEvent           func(ev domain.AutoRunEvent)
	OnHeartbeat       func()
	EnvLocks          *EnvLockCallbacks
}

// ExecuteOutcome 汇总单次 AutoRun 执行结束或挂起后的最终状态、代码交付物、审校结果与分阶段明细。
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

// prepareStepSession 在 per_step / DAG 模式下跨步骤隔离原生 CLI 会话，
// 防止上一步的冗长上下文污染后续步骤；仅当步骤显式配置 session_mode="reuse" 时才沿用会话。
// 同一步骤内的重试、Steer 与挂起恢复仍保留该步原有会话 ID。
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

// Execute 运行单次 AutoRun 的完整配置流水线（支持自定义步骤/DAG 与经典固定阶段两种引擎）。
// 安全与现场保护契约：失败、超时、取消或人工挂起时有意保留隔离 Git Worktree 与分支现场，
// 便于开发者安全排查与接管；但临时落盘附件会在终态退出时自动清理（waiting_input/steered 除外）。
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
			ok, summary, diffBody := applyScopeGuardResult(runCtx, &ws, c, &outcome)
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
				// 每轮自动修复后必须复查范围守卫，防止 Agent 为绕过报错修改禁区路径或突破 Diff 上限。
				scOK, scSum, db := applyScopeGuardResult(runCtx, &ws, c, &outcome)
				lastDiffBody = db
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

			deliverLog, derr := deliverWorktreeOutcome(runCtx, &ws, opts, c, "", &outcome)
			if derr != nil {
				return failRun(stage, derr.Error(), deliverLog)
			}
			syncWorktreeOutcome(runCtx, &ws, &outcome)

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

// materializeStagedFiles 将任务携带的附件/图片/日志落盘到仓库外的独立临时目录，
// 并生成注入 Prompt 的清单摘要（小体积 UTF-8 文本文件附带内容预览），避免污染 Git 工作区。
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
