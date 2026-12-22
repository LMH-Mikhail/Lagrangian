package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

// applyScopeGuardResult evaluates path/diff scope guards and populates outcome diff fields.
func applyScopeGuardResult(ctx context.Context, ws *workspaceSet, c domain.RunContract, outcome *ExecuteOutcome) (bool, string, string) {
	ok, summary, diffFiles, diffLines, diffBody := ws.evaluateScopeGuard(ctx, c)
	outcome.DiffFiles = diffFiles
	outcome.DiffLines = diffLines
	outcome.DiffSummary = summary
	outcome.RepoResults = ws.toRepoTargets()
	return ok, summary, diffBody
}

// deliverWorktreeOutcome resolves the effective delivery policy, commits/pushes changes,
// and updates outcome commit/repo fields.
func deliverWorktreeOutcome(ctx context.Context, ws *workspaceSet, opts ExecuteOptions, c domain.RunContract, stepPolicy string, outcome *ExecuteOutcome) (string, error) {
	policy := strings.TrimSpace(stepPolicy)
	if policy == "" {
		policy = strings.TrimSpace(opts.Run.DeliveryPolicy)
	}
	if policy == "" {
		policy = opts.Template.DeliveryPolicy
	}
	primarySHA, deliverLog, err := ws.deliverChanges(ctx, opts.Template.ID, c.Goal, policy, outcome.ReviewPassed, outcome.ReviewMD)
	if err != nil {
		return deliverLog, err
	}
	if primarySHA != "" {
		outcome.CommitSHA = primarySHA
	}
	outcome.RepoResults = ws.toRepoTargets()
	return deliverLog, nil
}

// syncWorktreeOutcome refreshes final branch, commit SHA, and diff summary from worktrees.
func syncWorktreeOutcome(ctx context.Context, ws *workspaceSet, outcome *ExecuteOutcome) {
	syncBr, syncSHA, syncDiff := ws.syncRepoStates(ctx)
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
						scOK, scSum, db := applyScopeGuardResult(stepCtx, &ws, c, &outcome)
						lastDiffBody = db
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
				ok, summary, diffBody := applyScopeGuardResult(stepCtx, &ws, c, &outcome)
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
				deliverLog, derr := deliverWorktreeOutcome(stepCtx, &ws, opts, c, step.DeliveryPolicy, &outcome)
				if derr != nil {
					res := failRun(i, derr.Error(), deliverLog)
					return &res
				}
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
		syncWorktreeOutcome(syncCtx, &ws, &outcome)
		stopSync()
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
			ok, summary, db := applyScopeGuardResult(postCtx, &ws, c, &outcome)
			stopPost()
			lastDiffBody = db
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
			deliverLog, derr := deliverWorktreeOutcome(postCtx, &ws, opts, c, st.DeliveryPolicy, &outcome)
			stopPost()
			if derr != nil {
				return failRun(stageIdx, derr.Error(), deliverLog)
			}
			fin := time.Now().UTC()
			emit(stageIdx, "passed", deliverLog, deliverLog, &pStart, &fin)
		default:
			stopPost()
		}
	}

	if c.WorkspaceMode == "worktree" && len(ws.Repos) > 0 {
		syncCtx, stopSync := budget.Start(parentCtx, 0)
		syncWorktreeOutcome(syncCtx, &ws, &outcome)
		stopSync()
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
