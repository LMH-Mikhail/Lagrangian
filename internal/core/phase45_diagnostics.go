package core

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/runner"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

const (
	CodexCmdWorkspaceOnly = `codex exec --sandbox workspace-write -C {worktree} "{prompt}"`
	CodexCmdWorkspaceNet  = `codex exec --sandbox workspace-write -c sandbox_workspace_write.network_access=true -C {worktree} "{prompt}"`
	CodexCmdFullAccess    = `codex exec --sandbox danger-full-access -C {worktree} "{prompt}"`
)

type RunnerCheckItem struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Status    string `json:"status"` // "ok" | "warn" | "error" | "info"
	Detail    string `json:"detail"`
	FixAction string `json:"fix_action,omitempty"`
	FixLabel  string `json:"fix_label,omitempty"`
}

type RunnerHealthCheckResult struct {
	RunnerID   string            `json:"runner_id"`
	RunnerName string            `json:"runner_name"`
	OK         bool              `json:"ok"`
	CheckedAt  time.Time         `json:"checked_at"`
	Checks     []RunnerCheckItem `json:"checks"`
}

type RunPreflightInput struct {
	RunnerID      string                 `json:"runner_id"`
	WorkspaceMode string                 `json:"workspace_mode"`
	Repos         []domain.RunRepoTarget `json:"repos"`
	RepoPath      string                 `json:"repo_path"`
	Goal          string                 `json:"goal"`
	Description   string                 `json:"description"`
	Steps         []domain.WorkflowStep  `json:"steps"`
}

type RunPreflightResult struct {
	Ready    bool              `json:"ready"`
	RunnerID string            `json:"runner_id,omitempty"`
	Items    []RunnerCheckItem `json:"items"`
}

func firstCommandToken(tpl string) string {
	t := strings.TrimSpace(tpl)
	if t == "" {
		return ""
	}
	fields := strings.Fields(t)
	if len(fields) == 0 {
		return ""
	}
	return strings.Trim(fields[0], `"'`)
}

func detectCodexSandboxProfile(tpl string) string {
	low := strings.ToLower(tpl)
	if strings.Contains(low, "danger-full-access") || strings.Contains(low, "dangerously-bypass-approvals-and-sandbox") {
		return "full_access"
	}
	if strings.Contains(low, "network_access=true") {
		return "workspace_net"
	}
	if strings.Contains(low, "--full-auto") {
		return "deprecated_full_auto"
	}
	if strings.Contains(low, "workspace-write") {
		return "workspace_only"
	}
	if strings.Contains(low, "read-only") {
		return "read_only"
	}
	return "custom"
}

func inspectLocalHeadlessPlaywright() (hasBrowser bool, hasMCPBin bool, configuredInCodex bool, browserName string) {
	// 1. Check installed Chrome / Chromium
	browserCandidates := []struct {
		name string
		path string
	}{
		{"Google Chrome", "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"},
		{"Chromium", "/Applications/Chromium.app/Contents/MacOS/Chromium"},
		{"google-chrome", "/usr/bin/google-chrome"},
		{"chromium", "/usr/bin/chromium"},
		{"chromium-browser", "/usr/bin/chromium-browser"},
	}
	for _, bc := range browserCandidates {
		if st, err := os.Stat(bc.path); err == nil && !st.IsDir() {
			hasBrowser = true
			browserName = bc.name
			break
		}
	}
	// 2. Check playwright-mcp binary
	if _, _, found := runner.ResolveAgentCLIExec("playwright-mcp"); found {
		hasMCPBin = true
	}
	// 3. Check ~/.codex/config.toml
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if raw, err := os.ReadFile(filepath.Join(home, ".codex", "config.toml")); err == nil {
			txt := string(raw)
			if strings.Contains(txt, "[mcp_servers.playwright]") && strings.Contains(txt, "--headless") {
				configuredInCodex = true
			}
		}
	}
	return hasBrowser, hasMCPBin, configuredInCodex, browserName
}

// CheckAgentRunnerHealth diagnoses a registered AgentRunner's CLI availability,
// sandbox permissions, headless browser readiness, remote node heartbeat, and
// (when probeModel=true) live model/auth connectivity.
func (s *Service) CheckAgentRunnerHealth(ctx context.Context, runnerID string, probeModel bool) (RunnerHealthCheckResult, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return RunnerHealthCheckResult{}, err
	}
	ag, err := store.GetAgentRunner(ctx, strings.TrimSpace(runnerID))
	if err != nil {
		return RunnerHealthCheckResult{}, err
	}

	res := RunnerHealthCheckResult{
		RunnerID:   ag.ID,
		RunnerName: ag.Name,
		OK:         true,
		CheckedAt:  time.Now().UTC(),
		Checks:     make([]RunnerCheckItem, 0, 5),
	}

	addCheck := func(item RunnerCheckItem) {
		if item.Status == "error" {
			res.OK = false
		}
		res.Checks = append(res.Checks, item)
	}

	// Remote worker node check
	if ag.ExecutionMode == "remote_worker" {
		nodes, _ := store.ListWorkstationSummaries(ctx, WorkstationOnlineThreshold)
		found := false
		for _, n := range nodes {
			if n.ID == ag.WorkstationID {
				found = true
				if n.Online {
					addCheck(RunnerCheckItem{
						ID:     "remote_node",
						Label:  "远端工作节点在线状态",
						Status: "ok",
						Detail: fmt.Sprintf("节点 %s（%s/%s）在线，可正常认领任务", n.Name, n.OS, n.Arch),
					})
				} else {
					addCheck(RunnerCheckItem{
						ID:     "remote_node",
						Label:  "远端工作节点在线状态",
						Status: "error",
						Detail: fmt.Sprintf("节点 %s 当前离线，请确认该机器已启动 lagrangian-agent --worker", n.Name),
					})
				}
				break
			}
		}
		if !found {
			addCheck(RunnerCheckItem{
				ID:     "remote_node",
				Label:  "远端工作节点在线状态",
				Status: "error",
				Detail: fmt.Sprintf("未找到节点 %q 的心跳记录，请先在目标机器启动 lagrangian-agent --worker", ag.WorkstationID),
			})
		}
	} else {
		// 1. Local CLI binary check
		binTok := firstCommandToken(ag.CommandTemplate)
		if binTok == "" {
			switch ag.Driver {
			case "codex_cli":
				binTok = "codex"
			case "claude_code":
				binTok = "claude"
			}
		}
		if binTok == "" {
			addCheck(RunnerCheckItem{
				ID:     "cli_binary",
				Label:  "AI CLI 可执行文件",
				Status: "error",
				Detail: "未配置有效的启动命令模板",
			})
		} else {
			env, resolved, found := runner.ResolveAgentCLIExec(binTok)
			if !found {
				addCheck(RunnerCheckItem{
					ID:     "cli_binary",
					Label:  "AI CLI 可执行文件",
					Status: "error",
					Detail: fmt.Sprintf("在当前服务端主机未找到命令 %q（已检索 PATH、~/.local/bin、~/.npm-global/bin、/opt/homebrew/bin）", binTok),
				})
			} else {
				verStr := ""
				vCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				cmd := exec.CommandContext(vCtx, resolved, "--version")
				cmd.Env = env
				if out, verr := cmd.CombinedOutput(); verr == nil {
					verStr = strings.TrimSpace(strings.Split(strings.TrimSpace(string(out)), "\n")[0])
				}
				cancel()
				detail := fmt.Sprintf("已就绪：%s", resolved)
				if verStr != "" {
					detail += fmt.Sprintf("（%s）", verStr)
				}
				addCheck(RunnerCheckItem{
					ID:     "cli_binary",
					Label:  "AI CLI 可执行文件",
					Status: "ok",
					Detail: detail,
				})
			}
		}
	}

	// 2. Sandbox & network capability check (Codex CLI)
	isCodex := ag.Driver == "codex_cli" || strings.EqualFold(filepath.Base(firstCommandToken(ag.CommandTemplate)), "codex")
	if isCodex {
		prof := detectCodexSandboxProfile(ag.CommandTemplate)
		switch prof {
		case "full_access":
			addCheck(RunnerCheckItem{
				ID:     "sandbox_policy",
				Label:  "执行权限与网络策略",
				Status: "ok",
				Detail: "完全宿主机访问（danger-full-access）：支持内网访问、Git 推送、SSH、浏览器截图与外部环境操作",
			})
		case "workspace_net":
			addCheck(RunnerCheckItem{
				ID:        "sandbox_policy",
				Label:     "执行权限与网络策略",
				Status:    "ok",
				Detail:    "代码目录隔离 + 已开放出站网络：支持访问外部接口、工单系统、测试环境与拉取依赖",
				FixAction: "switch_full_access",
				FixLabel:  "升级为完全访问",
			})
		case "deprecated_full_auto", "workspace_only":
			addCheck(RunnerCheckItem{
				ID:        "sandbox_policy",
				Label:     "执行权限与网络策略",
				Status:    "warn",
				Detail:    "当前沙箱默认禁止出站网络（无法访问内网服务、工单系统、测试环境、SSH 或推送代码）；建议开启联网权限",
				FixAction: "enable_network",
				FixLabel:  "一键开启联网权限",
			})
		default:
			addCheck(RunnerCheckItem{
				ID:     "sandbox_policy",
				Label:  "执行权限与网络策略",
				Status: "info",
				Detail: "使用自定义启动命令模板",
			})
		}
	}

	// 3. Headless browser readiness (local Codex)
	if ag.ExecutionMode == "local_runner" && isCodex {
		hasBrowser, hasMCP, configured, bName := inspectLocalHeadlessPlaywright()
		if hasBrowser && hasMCP && configured {
			addCheck(RunnerCheckItem{
				ID:     "headless_browser",
				Label:  "无头浏览器自动化（页面复现与截图）",
				Status: "ok",
				Detail: fmt.Sprintf("已配置无头 Playwright MCP（复用本机 %s），可在后台稳定打开页面并截图", bName),
			})
		} else if !hasBrowser {
			addCheck(RunnerCheckItem{
				ID:     "headless_browser",
				Label:  "无头浏览器自动化（页面复现与截图）",
				Status: "warn",
				Detail: "未检测到本机 Chrome/Chromium；纯代码任务不受影响，若需页面复现与截图请先在服务端安装 Chrome",
			})
		} else {
			addCheck(RunnerCheckItem{
				ID:        "headless_browser",
				Label:     "无头浏览器自动化（页面复现与截图）",
				Status:    "warn",
				Detail:    fmt.Sprintf("已检测到 %s，但尚未为 Codex 配置无头 Playwright MCP；纯代码任务不受影响，需要页面复现/截图时可一键配置", bName),
				FixAction: "install_playwright_mcp",
				FixLabel:  "一键安装并配置无头浏览器",
			})
		}
	}

	// 4. Optional live model / auth probe (local_runner only)
	if probeModel && ag.ExecutionMode == "local_runner" {
		pCtx, cancel := context.WithTimeout(ctx, 40*time.Second)
		out, perr := runner.ProbeAgentCLI(pCtx, ag, os.TempDir(), "Reply with ONLY the word OK")
		cancel()
		if perr != nil {
			addCheck(RunnerCheckItem{
				ID:     "model_probe",
				Label:  "AI 模型与账号连通性实测",
				Status: "error",
				Detail: fmt.Sprintf("模型调用失败：%v（请检查该主机 CLI 的模型配置与登录态）", perr),
			})
		} else {
			addCheck(RunnerCheckItem{
				ID:     "model_probe",
				Label:  "AI 模型与账号连通性实测",
				Status: "ok",
				Detail: fmt.Sprintf("实测通过，模型响应正常（输出 %d 字符）", len([]rune(strings.TrimSpace(out)))),
			})
		}
	}

	return res, nil
}

// FixAgentRunnerIssue executes an explicit user-confirmed one-click remediation
// for a runner configuration or local headless browser dependency.
func (s *Service) FixAgentRunnerIssue(ctx context.Context, runnerID, action string) (domain.AgentRunner, RunnerHealthCheckResult, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.AgentRunner{}, RunnerHealthCheckResult{}, err
	}
	ag, err := store.GetAgentRunner(ctx, strings.TrimSpace(runnerID))
	if err != nil {
		return domain.AgentRunner{}, RunnerHealthCheckResult{}, err
	}

	switch strings.TrimSpace(action) {
	case "enable_network":
		updated, uerr := store.UpdateAgentRunner(ctx, ag.ID, func(cur *domain.AgentRunner) error {
			cur.CommandTemplate = CodexCmdWorkspaceNet
			return nil
		})
		if uerr != nil {
			return domain.AgentRunner{}, RunnerHealthCheckResult{}, uerr
		}
		ag = updated
	case "switch_full_access":
		updated, uerr := store.UpdateAgentRunner(ctx, ag.ID, func(cur *domain.AgentRunner) error {
			cur.CommandTemplate = CodexCmdFullAccess
			return nil
		})
		if uerr != nil {
			return domain.AgentRunner{}, RunnerHealthCheckResult{}, uerr
		}
		ag = updated
	case "install_playwright_mcp":
		if ag.ExecutionMode != "local_runner" {
			return domain.AgentRunner{}, RunnerHealthCheckResult{}, fmt.Errorf("%w: 远端工作节点需在对应开发机上安装 Playwright MCP", ErrValidation)
		}
		if err := installAndRegisterHeadlessPlaywrightForCodex(ctx); err != nil {
			return domain.AgentRunner{}, RunnerHealthCheckResult{}, fmt.Errorf("自动配置无头 Playwright MCP 失败: %w", err)
		}
	default:
		return domain.AgentRunner{}, RunnerHealthCheckResult{}, fmt.Errorf("%w: 不支持的修复动作 %q", ErrValidation, action)
	}

	checkRes, cerr := s.CheckAgentRunnerHealth(ctx, ag.ID, false)
	if cerr != nil {
		return ag, RunnerHealthCheckResult{}, cerr
	}
	return ag, checkRes, nil
}

func installAndRegisterHeadlessPlaywrightForCodex(ctx context.Context) error {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return fmt.Errorf("无法解析当前用户主目录")
	}
	npmGlobal := filepath.Join(home, ".npm-global")
	pwBin := filepath.Join(npmGlobal, "bin", "playwright-mcp")

	// Install @playwright/mcp if binary not already present
	if _, _, found := runner.ResolveAgentCLIExec("playwright-mcp"); !found {
		env, npmBin, npmFound := runner.ResolveAgentCLIExec("npm")
		if !npmFound {
			return fmt.Errorf("当前主机未安装 npm，无法自动安装 @playwright/mcp")
		}
		iCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
		defer cancel()
		cmd := exec.CommandContext(iCtx, npmBin, "install", "-g", "@playwright/mcp@latest", "--prefix", npmGlobal)
		cmd.Env = env
		var buf bytes.Buffer
		cmd.Stdout = &buf
		cmd.Stderr = &buf
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("npm install @playwright/mcp 失败: %v (%s)", err, truncateRunes(strings.TrimSpace(buf.String()), 240))
		}
	} else {
		_, resolved, _ := runner.ResolveAgentCLIExec("playwright-mcp")
		if resolved != "" {
			pwBin = resolved
		}
	}

	outDir := filepath.Join(os.TempDir(), "playwright-mcp-output")
	_ = os.MkdirAll(outDir, 0o755)

	codexDir := filepath.Join(home, ".codex")
	_ = os.MkdirAll(codexDir, 0o700)
	cfgPath := filepath.Join(codexDir, "config.toml")
	rawBytes, _ := os.ReadFile(cfgPath)
	text := string(rawBytes)
	if len(rawBytes) > 0 {
		bakPath := fmt.Sprintf("%s.bak.%s", cfgPath, time.Now().Format("20060102150405"))
		_ = os.WriteFile(bakPath, rawBytes, 0o600)
	}

	// Disable desktop-only browser@openai-bundled plugin if present
	text = strings.ReplaceAll(text, "[plugins.\"browser@openai-bundled\"]\nenabled = true", "[plugins.\"browser@openai-bundled\"]\nenabled = false")

	// Strip any prior [mcp_servers.playwright] section cleanly
	lines := strings.Split(text, "\n")
	cleaned := make([]string, 0, len(lines))
	skip := false
	for _, line := range lines {
		s := strings.TrimSpace(line)
		if strings.HasPrefix(s, "[") {
			if s == "[mcp_servers.playwright]" || strings.HasPrefix(s, "[mcp_servers.playwright.") {
				skip = true
				continue
			}
			skip = false
		}
		if !skip {
			cleaned = append(cleaned, line)
		}
	}

	pwBlock := fmt.Sprintf(`
[mcp_servers.playwright]
command = %q
args = [
  "--headless",
  "--browser", "chrome",
  "--ignore-https-errors",
  "--isolated",
  "--viewport-size", "1440x900",
  "--output-dir", %q,
  "--allow-unrestricted-file-access"
]
startup_timeout_sec = 30
tool_timeout_sec = 60

[mcp_servers.playwright.env]
PATH = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin"
`, pwBin, outDir)

	finalText := strings.TrimRight(strings.Join(cleaned, "\n"), "\n") + "\n" + pwBlock
	return os.WriteFile(cfgPath, []byte(finalText), 0o600)
}

// PreflightAutoRun runs a fast, read-only pre-submission validation checking
// runner availability, repository reachability/mirroring, and browser/bot hints.
func (s *Service) PreflightAutoRun(ctx context.Context, in RunPreflightInput) (RunPreflightResult, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return RunPreflightResult{}, err
	}
	res := RunPreflightResult{
		Ready: true,
		Items: make([]RunnerCheckItem, 0, 6),
	}
	add := func(it RunnerCheckItem) {
		if it.Status == "error" {
			res.Ready = false
		}
		res.Items = append(res.Items, it)
	}

	// 1. Runner check
	var ag domain.AgentRunner
	if rid := strings.TrimSpace(in.RunnerID); rid != "" {
		r, rerr := store.GetAgentRunner(ctx, rid)
		if rerr != nil {
			add(RunnerCheckItem{ID: "runner", Label: "AI 执行器", Status: "error", Detail: "所选 AI 执行器不存在"})
		} else if !r.Enabled {
			add(RunnerCheckItem{ID: "runner", Label: "AI 执行器", Status: "error", Detail: fmt.Sprintf("执行器「%s」已停用，请先启用或更换", r.Name)})
		} else {
			ag = r
		}
	} else {
		runners, _ := store.ListAgentRunners(ctx)
		for _, r := range runners {
			if r.Enabled {
				ag = r
				break
			}
		}
		if ag.ID == "" {
			add(RunnerCheckItem{ID: "runner", Label: "AI 执行器", Status: "error", Detail: "尚未配置任何已启用的 AI 执行器"})
		}
	}

	isCodex := ag.ID != "" && (ag.Driver == "codex_cli" || strings.EqualFold(filepath.Base(firstCommandToken(ag.CommandTemplate)), "codex"))
	if ag.ID != "" {
		res.RunnerID = ag.ID
		hc, herr := s.CheckAgentRunnerHealth(ctx, ag.ID, false)
		if herr == nil {
			for _, c := range hc.Checks {
				if c.Status == "error" || c.Status == "warn" {
					// Skip browser warning here; we evaluate browser need against actual flow intent below
					if c.ID == "headless_browser" {
						continue
					}
					add(c)
				}
			}
		}
	}

	// 2. Repository reachability check (local_runner)
	targets := in.Repos
	if len(targets) == 0 && strings.TrimSpace(in.RepoPath) != "" {
		targets = []domain.RunRepoTarget{{
			RepoName: filepath.Base(strings.TrimRight(strings.TrimSpace(in.RepoPath), "/")),
			RepoPath: strings.TrimSpace(in.RepoPath),
		}}
	}
	if strings.ToLower(strings.TrimSpace(in.WorkspaceMode)) != "readonly" && ag.ExecutionMode == "local_runner" && len(targets) > 0 {
		wsRepos, _ := store.ListWorkspaceRepos(ctx, storage.WorkspaceRepoFilter{})
		mirrorReadyCnt := 0
		autoCloneCnt := 0
		localReadyCnt := 0
		for _, rt := range targets {
			rp := expandHomePath(rt.RepoPath)
			name := strings.TrimSpace(rt.RepoName)
			if name == "" && rp != "" {
				name = filepath.Base(strings.TrimRight(rp, "/"))
			}
			if isLocalGitRepo(rp) {
				localReadyCnt++
				continue
			}
			matchedLocal := false
			matchedRemote := false
			for _, wr := range wsRepos {
				if wr.SourceMode != "remote_host" && isLocalGitRepo(expandHomePath(wr.RepoPath)) && strings.EqualFold(wr.Name, name) {
					matchedLocal = true
					break
				}
			}
			if matchedLocal {
				localReadyCnt++
				continue
			}
			for _, wr := range wsRepos {
				if strings.TrimSpace(wr.RemoteURL) == "" {
					continue
				}
				if strings.EqualFold(strings.TrimRight(wr.RepoPath, "/"), strings.TrimRight(rp, "/")) || strings.EqualFold(wr.Name, name) {
					matchedRemote = true
					slug := wr.RepoPath
					if slug == "" {
						slug = wr.Name
					}
					mirrorDir := filepath.Join(cfg.Storage.DataDir, "repo-mirrors", sanitizeMirrorSlug(slug))
					if isLocalGitRepo(mirrorDir) {
						mirrorReadyCnt++
					} else {
						autoCloneCnt++
					}
					break
				}
			}
			if !matchedRemote && !looksLikeGitURL(rp) {
				add(RunnerCheckItem{
					ID:     "repo:" + name,
					Label:  fmt.Sprintf("仓库「%s」路径不可达", name),
					Status: "error",
					Detail: fmt.Sprintf("路径 %q 在服务端主机不存在，且未在「项目与代码」中匹配到可自动镜像的远端仓库", rt.RepoPath),
				})
			} else if !matchedRemote && looksLikeGitURL(rp) {
				autoCloneCnt++
			}
		}
		if localReadyCnt+mirrorReadyCnt+autoCloneCnt > 0 {
			var parts []string
			if localReadyCnt > 0 {
				parts = append(parts, fmt.Sprintf("%d 个本机仓库就绪", localReadyCnt))
			}
			if mirrorReadyCnt > 0 {
				parts = append(parts, fmt.Sprintf("%d 个远端镜像已缓存", mirrorReadyCnt))
			}
			if autoCloneCnt > 0 {
				parts = append(parts, fmt.Sprintf("%d 个远端仓库将在首次运行时自动镜像克隆", autoCloneCnt))
			}
			add(RunnerCheckItem{
				ID:     "repos_ready",
				Label:  "目标仓库检查",
				Status: "ok",
				Detail: strings.Join(parts, "；") + "（启动时按基线分离头指针检出，不预建多余分支）",
			})
		}
	}

	// 3. Flow intent checks (browser/screenshot need & built-in bot notification tip)
	var allText strings.Builder
	allText.WriteString(in.Goal + "\n" + in.Description + "\n")
	for _, st := range in.Steps {
		if st.Enabled {
			allText.WriteString(st.Name + "\n" + st.Prompt + "\n")
		}
	}
	lowerText := strings.ToLower(allText.String())

	needsBrowser := false
	for _, kw := range []string{"playwright", "chromium", "headless", "screenshot", "browser", "浏览器", "截图"} {
		if strings.Contains(lowerText, kw) {
			needsBrowser = true
			break
		}
	}
	if needsBrowser && ag.ExecutionMode == "local_runner" && isCodex {
		hasBrowser, hasMCP, configured, bName := inspectLocalHeadlessPlaywright()
		if !hasBrowser {
			add(RunnerCheckItem{
				ID:     "intent_browser",
				Label:  "流程涉及页面操作/截图，但未检测到浏览器",
				Status: "warn",
				Detail: "步骤中提到了页面复现或截图，但当前服务端未检测到 Chrome/Chromium",
			})
		} else if !hasMCP || !configured {
			add(RunnerCheckItem{
				ID:        "intent_browser",
				Label:     "流程涉及页面操作/截图，需启用无头浏览器",
				Status:    "warn",
				Detail:    fmt.Sprintf("已检测到本机 %s，但 Codex 尚未接入无头 Playwright MCP", bName),
				FixAction: "install_playwright_mcp",
				FixLabel:  "一键安装并配置",
			})
		}
		if detectCodexSandboxProfile(ag.CommandTemplate) != "full_access" {
			add(RunnerCheckItem{
				ID:        "intent_browser_sandbox",
				Label:     "页面操作建议授予完全访问权限",
				Status:    "warn",
				Detail:    "当前执行器受目录写沙箱限制，拉起本机无头 Chrome/MCP 时建议切换为「完全宿主机访问」",
				FixAction: "switch_full_access",
				FixLabel:  "一键切换为完全访问",
			})
		}
	}

	mentionsBot := strings.Contains(lowerText, "webhook") ||
		strings.Contains(lowerText, "bot notify") ||
		strings.Contains(lowerText, "bot notification") ||
		strings.Contains(lowerText, "机器人通知") ||
		strings.Contains(lowerText, "群机器人")
	if mentionsBot {
		add(RunnerCheckItem{
			ID:     "intent_bot_tip",
			Label:  "平台已内置机器人通知",
			Status: "info",
			Detail: "无需 AI 自行调用外部群机器人接口：任务完成或触发 [[NEED_DECISION]] 挂起时，Lagrangian 服务端会自动通过已配置的机器人渠道向你推送并接收回复续跑。",
		})
	}

	return res, nil
}
