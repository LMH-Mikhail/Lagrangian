// Package runner implements the shared 7x24 autonomous task execution pipeline
// used by both lagrangian-server (local_runner) and lagrangian-agent (remote_worker).
// It enforces isolated git worktrees, read-only zero-modification checks, path
// whitelists/blacklists, diff thresholds, TDD reproduction checks, verification
// command gates with bounded auto-fix rounds, and protected-branch redlines.
package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

type StageUpdateFunc func(stage domain.AutoRunStage)
type ReviewFunc func(ctx context.Context, contract domain.RunContract, diffSummary, diffBody, outputMD string) (passed bool, reviewMD string)

type ExecuteOptions struct {
	Run             domain.AutoRun
	Template        domain.WorkflowTemplate
	Runner          domain.AgentRunner
	ExtraContext    string
	WorktreeBaseDir string
	OnStage         StageUpdateFunc
	OnReview        ReviewFunc
}

type ExecuteOutcome struct {
	Status        string                `json:"status"` // "succeeded" | "needs_review" | "failed" | "canceled"
	CurrentStage  string                `json:"current_stage"`
	WorkBranch    string                `json:"work_branch"`
	WorktreePath  string                `json:"worktree_path"`
	FixRoundsUsed int                   `json:"fix_rounds_used"`
	CommitSHA     string                `json:"commit_sha"`
	DiffSummary   string                `json:"diff_summary"`
	DiffFiles     int                   `json:"diff_files"`
	DiffLines     int                   `json:"diff_lines"`
	OutputMD      string                `json:"output_md"`
	ReviewMD      string                `json:"review_md"`
	ReviewPassed  bool                  `json:"review_passed"`
	ErrorMsg      string                `json:"error_msg"`
	Stages        []domain.AutoRunStage `json:"stages"`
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

	repoPath := strings.TrimSpace(opts.Run.RepoPath)
	workDir := repoPath
	baselineStatus := ""
	var contextDoc strings.Builder
	var lastAgentOut string
	var lastDiffBody string

	for _, stage := range stages {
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
			if repoPath != "" {
				if stOut, err := runGit(runCtx, repoPath, "status", "--porcelain"); err == nil {
					baselineStatus = stOut
				}
				if headOut, err := runGit(runCtx, repoPath, "rev-parse", "--short", "HEAD"); err == nil {
					contextDoc.WriteString("- 基准提交: " + headOut + "\n")
				}
			}
			now := time.Now().UTC()
			emit(stage, "passed", "上下文采集完成", contextDoc.String(), &stStart, &now)

		case "plan_contract":
			if strings.TrimSpace(c.Goal) == "" {
				return failRun(stage, "任务契约缺少明确目标 (goal)", "")
			}
			if c.WorkspaceMode == "worktree" {
				if repoPath == "" {
					return failRun(stage, "worktree 模式必须提供有效的本地 Git 仓库路径 repo_path", "")
				}
				branch := strings.TrimSpace(outcome.WorkBranch)
				if branch == "" {
					branch = "ai/" + sanitizeBranchPart(opts.Run.ID)
				}
				if IsProtectedBranch(branch) {
					return failRun(stage, fmt.Sprintf("禁止在受保护分支 %q 上执行自主修改", branch), "")
				}
				baseBranch := strings.TrimSpace(opts.Run.BaseBranch)
				if baseBranch == "" {
					b, err := runGit(runCtx, repoPath, "rev-parse", "--abbrev-ref", "HEAD")
					if err != nil {
						return failRun(stage, "无法解析仓库当前分支", err.Error())
					}
					baseBranch = b
				}
				wtBase := strings.TrimSpace(opts.WorktreeBaseDir)
				if wtBase == "" {
					wtBase = filepath.Join(os.TempDir(), "lagrangian-worktrees")
				}
				if err := os.MkdirAll(wtBase, 0o755); err != nil {
					return failRun(stage, "创建 worktree 根目录失败", err.Error())
				}
				wtPath := filepath.Join(wtBase, sanitizeBranchPart(opts.Run.ID))
				_ = os.RemoveAll(wtPath)
				if _, err := runGit(runCtx, repoPath, "worktree", "add", "-b", branch, wtPath, baseBranch); err != nil {
					return failRun(stage, "创建隔离 git worktree 失败: "+err.Error(), err.Error())
				}
				outcome.WorkBranch = branch
				outcome.WorktreePath = wtPath
				workDir = wtPath
				now := time.Now().UTC()
				emit(stage, "passed", fmt.Sprintf("已创建隔离分支 %s (%s)", branch, wtPath), "", &stStart, &now)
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
			execPrompt := fmt.Sprintf("%s\n\n%s\n\n[阶段指令：execute]\n请按契约完成本阶段任务并输出简明中文结果摘要。",
				c.PromptTemplate, contextDoc.String())
			out, err := invokeAgentCLI(runCtx, opts.Runner, workDir, execPrompt)
			if err != nil {
				return failRun(stage, "调用编码 Agent 执行失败: "+err.Error(), out)
			}
			lastAgentOut = strings.TrimSpace(out)
			outcome.OutputMD = lastAgentOut
			now := time.Now().UTC()
			emit(stage, "passed", fmt.Sprintf("Agent 执行完成（输出 %d 字符）", len([]rune(lastAgentOut))), lastAgentOut, &stStart, &now)

		case "scope_guard":
			ok, summary, diffFiles, diffLines, diffBody := evaluateScopeGuard(runCtx, workDir, c, baselineStatus)
			outcome.DiffFiles = diffFiles
			outcome.DiffLines = diffLines
			outcome.DiffSummary = summary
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
				scOK, scSum, df, dl, db := evaluateScopeGuard(runCtx, workDir, c, baselineStatus)
				outcome.DiffFiles, outcome.DiffLines, outcome.DiffSummary, lastDiffBody = df, dl, scSum, db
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

			// Stage & commit inside isolated worktree branch (never touch protected branch)
			if IsProtectedBranch(outcome.WorkBranch) {
				return failRun(stage, "安全红线拦截：拒绝向受保护分支提交", "")
			}
			statusOut, _ := runGit(runCtx, workDir, "status", "--porcelain")
			var deliverLog strings.Builder
			if strings.TrimSpace(statusOut) != "" {
				if _, err := runGit(runCtx, workDir, "add", "-A"); err != nil {
					return failRun(stage, "git add 失败: "+err.Error(), "")
				}
				commitMsg := fmt.Sprintf("ai(%s): %s", opts.Template.ID, truncateLine(c.Goal, 72))
				if _, err := runGit(runCtx, workDir, "commit", "-m", commitMsg); err != nil {
					return failRun(stage, "git commit 失败: "+err.Error(), err.Error())
				}
				sha, _ := runGit(runCtx, workDir, "rev-parse", "HEAD")
				outcome.CommitSHA = strings.TrimSpace(sha)
				deliverLog.WriteString(fmt.Sprintf("已提交至隔离分支 %s (%s)\n", outcome.WorkBranch, outcome.CommitSHA))
			} else {
				deliverLog.WriteString("工作区无新增文件改动，跳过提交\n")
			}

			policy := strings.TrimSpace(opts.Run.DeliveryPolicy)
			if policy == "" {
				policy = opts.Template.DeliveryPolicy
			}
			// Only push isolated branch when explicitly enabled AND independent review passed
			if (policy == "auto_push_branch" || policy == "auto_create_draft_mr") && outcome.CommitSHA != "" && (outcome.ReviewPassed || outcome.ReviewMD == "") {
				if IsProtectedBranch(outcome.WorkBranch) {
					return failRun(stage, "安全红线拦截：禁止推送受保护分支", "")
				}
				pushOut, err := runGit(runCtx, workDir, "push", "-u", "origin", outcome.WorkBranch)
				if err != nil {
					return failRun(stage, "推送隔离分支失败: "+err.Error(), pushOut)
				}
				deliverLog.WriteString("已推送隔离分支 origin/" + outcome.WorkBranch + "\n")
			}

			now := time.Now().UTC()
			if outcome.ReviewMD != "" && !outcome.ReviewPassed {
				outcome.Status = "needs_review"
			} else {
				outcome.Status = "succeeded"
			}
			emit(stage, "passed", strings.TrimSpace(deliverLog.String()), deliverLog.String(), &stStart, &now)
		}
	}

	if outcome.Status == "running" {
		outcome.Status = "succeeded"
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

func invokeAgentCLI(ctx context.Context, runner domain.AgentRunner, workDir, prompt string) (string, error) {
	tpl := strings.TrimSpace(runner.CommandTemplate)
	if tpl == "" {
		switch runner.Driver {
		case "codex_cli":
			tpl = "codex exec --cd {{workdir}} {{prompt}}"
		case "claude_code":
			tpl = "claude -p {{prompt}}"
		default:
			return "", errors.New("AgentRunner 缺少 command_template")
		}
	}
	fields := splitArgs(tpl)
	if len(fields) == 0 {
		return "", errors.New("command_template 无效")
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
	cmd := exec.CommandContext(ctx, fields[0], args...)
	if workDir != "" {
		cmd.Dir = workDir
	}
	if !usedPrompt {
		cmd.Stdin = strings.NewReader(prompt)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	combined := strings.TrimSpace(stdout.String())
	if stderr.Len() > 0 {
		if combined != "" {
			combined += "\n"
		}
		combined += strings.TrimSpace(stderr.String())
	}
	if err != nil {
		return combined, fmt.Errorf("%v: %s", err, truncateLine(combined, 240))
	}
	return strings.TrimSpace(stdout.String()), nil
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
