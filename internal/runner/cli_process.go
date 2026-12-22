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
