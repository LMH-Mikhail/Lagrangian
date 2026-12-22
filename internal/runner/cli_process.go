// cli_process.go 负责底层 Agent CLI 子进程的解析、启动、流式输出采集与生命周期管控。
// 核心保障包括：
// 1. 自动补齐常见用户态工具目录到 PATH，解决非交互式守护进程找不到 CLI 的问题；
// 2. 独立 Process Group 托管子进程，确保取消、超时或人工 Steer 时整组强杀零孤儿进程；
// 3. CPU 活跃感知静默看门狗：避免长推理/长回复无输出时误杀仍在消耗 CPU 的活跃进程；
// 4. 原生会话续接（Session Resume）及异常时的安全降级回退。
package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

// resolveAgentCLIExec 为非交互式运行环境补全常见用户级工具目录（npm-global/go/homebrew 等），
// 并尝试将 binName 解析为可执行文件绝对路径，返回增强后的环境变量与解析路径。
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

// injectCodexSkipGitRepoCheckIfNeeded 在 workDir 本身并非 Git 仓库根目录时
// （例如多仓联合工作区父目录或无仓只读任务），自动在 `codex exec` 后注入
// `--skip-git-repo-check`，防止 Codex CLI 拒绝启动。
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

// ResolveAgentCLIExec 补全用户级 PATH 并检查目标 CLI 是否真实存在且具备可执行权限。
// 返回增强后的环境变量切片、解析后的路径以及是否可用的布尔值。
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

// ProbeAgentCLI 对指定 AgentRunner 执行一次轻量探测 Prompt，用于验证凭据与模型连通性。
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

// cliInvokeOptions 聚合单次 CLI 子进程调用所需的执行参数、会话状态与实时回调。
type cliInvokeOptions struct {
	Runner            domain.AgentRunner
	WorkDir           string
	Prompt            string
	RunID             string
	Stage             string
	InactivityTimeout time.Duration // 静默无输出看门狗阈值（<=0 表示不启用）
	SessionID         string        // 上次捕获的原生 CLI 会话 ID，非空时优先尝试续接
	SteerCh           <-chan domain.AutoRunSteer
	OnChunk           func(live string)
	OnSessionID       func(string)
	OnEvent           func(domain.AutoRunEvent)
	OnHeartbeat       func()
}

// cliInvokeResult 封装单次 CLI 执行结果，包含提纯输出、最新会话 ID 及是否被人工 Steer 中断。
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

	// 若存在历史原生 Session ID，优先改写为原生续接命令以保留上下文；
	// 当续接因会话失效/参数不兼容失败（且非配额或鉴权故障）时，自动降级为同工作区全新会话。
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
		// 仅在非配额耗尽/鉴权失效时回退全新会话，避免掩盖应触发 Runner 故障切换的错误。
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

// runCLIProcessOnce 启动单次 CLI 子进程并统一处理四类中断源：
// 进程自然退出、父 Context 取消/超时、人工 Steer 介入、以及 CPU 活跃感知静默看门狗。
// 任一异常中断均通过 terminateProcessGroup 对整个 Process Group 发起 SIGTERM→SIGKILL 清理。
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

			// CPU 活跃感知静默看门狗：
			// 在静默过半时先采样一次 Process Group 累计 CPU 基线；达到静默阈值时若 CPU 增量 >= 50ms，
			// 说明子进程仍在密集计算或接收非流式长响应，自动宽限至 2x 上限；否则判定真卡死并强杀进程组。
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

// isUnifiedDiffNoiseLine 识别统一 Diff（unified diff）内容行，避免在进程异常退出时
// extractCLIErrorSummary 将代码变更里的 "+ error: ..." 误判为真实执行报错。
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

// extractCLIErrorSummary 从合并输出中反向提取最具代表性的报错行，
// 优先匹配尾部 error/fatal 等高置信特征，跳过前置废弃警告和 Diff 噪声行。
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
