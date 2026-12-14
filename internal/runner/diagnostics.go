package runner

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
)

const (
	CodexCmdWorkspaceOnly = `codex exec --sandbox workspace-write -c approval_policy=never -C {worktree} "{prompt}"`
	CodexCmdWorkspaceNet  = `codex exec --sandbox workspace-write -c approval_policy=never -c sandbox_workspace_write.network_access=true -C {worktree} "{prompt}"`
	CodexCmdFullAccess    = `codex exec --sandbox danger-full-access -c approval_policy=never -C {worktree} "{prompt}"`
)

// DriverCheckItem represents a single diagnostic or preflight check produced by
// an L2 AgentRunner driver adapter.
type DriverCheckItem struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Status    string `json:"status"` // "ok" | "warn" | "error" | "info"
	Detail    string `json:"detail"`
	FixAction string `json:"fix_action,omitempty"`
	FixLabel  string `json:"fix_label,omitempty"`
}

// FirstCommandToken extracts the executable token from a runner command template.
func FirstCommandToken(tpl string) string {
	s := strings.TrimSpace(tpl)
	if s == "" {
		return ""
	}
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	return strings.Trim(fields[0], `"'`)
}

// DefaultCLIBinary returns the default binary name for known L2 CLI runner drivers.
func DefaultCLIBinary(driver string) string {
	switch strings.ToLower(strings.TrimSpace(driver)) {
	case "codex_cli":
		return "codex"
	case "claude_code":
		return "claude"
	default:
		return ""
	}
}

func isCodexRunner(ag domain.AgentRunner) bool {
	return ag.Driver == "codex_cli" || strings.EqualFold(filepath.Base(FirstCommandToken(ag.CommandTemplate)), "codex")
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
	if _, _, found := ResolveAgentCLIExec("playwright-mcp"); found {
		hasMCPBin = true
	}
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

// CheckDriverHealth runs driver-specific sandbox and headless browser checks
// for a registered AgentRunner.
func CheckDriverHealth(ag domain.AgentRunner) []DriverCheckItem {
	if !isCodexRunner(ag) {
		return nil
	}
	var out []DriverCheckItem
	prof := detectCodexSandboxProfile(ag.CommandTemplate)
	switch prof {
	case "full_access":
		out = append(out, DriverCheckItem{
			ID:     "sandbox_policy",
			Label:  "执行权限与网络策略",
			Status: "ok",
			Detail: "完全宿主机访问（danger-full-access）：支持内网访问、Git 推送、SSH、浏览器截图与外部环境操作",
		})
	case "workspace_net":
		out = append(out, DriverCheckItem{
			ID:        "sandbox_policy",
			Label:     "执行权限与网络策略",
			Status:    "ok",
			Detail:    "代码目录隔离 + 已开放出站网络：支持访问外部接口、工单系统、测试环境与拉取依赖",
			FixAction: "switch_full_access",
			FixLabel:  "升级为完全访问",
		})
	case "deprecated_full_auto", "workspace_only":
		out = append(out, DriverCheckItem{
			ID:        "sandbox_policy",
			Label:     "执行权限与网络策略",
			Status:    "warn",
			Detail:    "当前沙箱默认禁止出站网络（无法访问内网服务、工单系统、测试环境、SSH 或推送代码）；建议开启联网权限",
			FixAction: "enable_network",
			FixLabel:  "一键开启联网权限",
		})
	default:
		out = append(out, DriverCheckItem{
			ID:     "sandbox_policy",
			Label:  "执行权限与网络策略",
			Status: "info",
			Detail: "使用自定义启动命令模板",
		})
	}

	if ag.ExecutionMode == "local_runner" {
		hasBrowser, hasMCP, configured, bName := inspectLocalHeadlessPlaywright()
		if hasBrowser && hasMCP && configured {
			out = append(out, DriverCheckItem{
				ID:     "headless_browser",
				Label:  "无头浏览器自动化（页面复现与截图）",
				Status: "ok",
				Detail: fmt.Sprintf("已配置无头 Playwright MCP（复用本机 %s），可在后台稳定打开页面并截图", bName),
			})
		} else if !hasBrowser {
			out = append(out, DriverCheckItem{
				ID:     "headless_browser",
				Label:  "无头浏览器自动化（页面复现与截图）",
				Status: "warn",
				Detail: "未检测到本机 Chrome/Chromium；纯代码任务不受影响，若需页面复现与截图请先在服务端安装 Chrome",
			})
		} else {
			out = append(out, DriverCheckItem{
				ID:        "headless_browser",
				Label:     "无头浏览器自动化（页面复现与截图）",
				Status:    "warn",
				Detail:    fmt.Sprintf("已检测到 %s，但尚未为 Codex 配置无头 Playwright MCP；纯代码任务不受影响，需要页面复现/截图时可一键配置", bName),
				FixAction: "install_playwright_mcp",
				FixLabel:  "一键安装并配置无头浏览器",
			})
		}
	}
	return out
}

// PreflightDriverBrowser checks driver-specific headless browser prerequisites
// when a workflow run intent involves browser automation or screenshots.
func PreflightDriverBrowser(ag domain.AgentRunner) []DriverCheckItem {
	if ag.ExecutionMode != "local_runner" || !isCodexRunner(ag) {
		return nil
	}
	var out []DriverCheckItem
	hasBrowser, hasMCP, configured, bName := inspectLocalHeadlessPlaywright()
	if !hasBrowser {
		out = append(out, DriverCheckItem{
			ID:     "intent_browser",
			Label:  "流程涉及页面操作/截图，但未检测到浏览器",
			Status: "warn",
			Detail: "步骤中提到了页面复现或截图，但当前服务端未检测到 Chrome/Chromium",
		})
	} else if !hasMCP || !configured {
		out = append(out, DriverCheckItem{
			ID:        "intent_browser",
			Label:     "流程涉及页面操作/截图，需启用无头浏览器",
			Status:    "warn",
			Detail:    fmt.Sprintf("已检测到本机 %s，但 Codex 尚未接入无头 Playwright MCP", bName),
			FixAction: "install_playwright_mcp",
			FixLabel:  "一键安装并配置",
		})
	}
	if detectCodexSandboxProfile(ag.CommandTemplate) != "full_access" {
		out = append(out, DriverCheckItem{
			ID:        "intent_browser_sandbox",
			Label:     "页面操作建议授予完全访问权限",
			Status:    "warn",
			Detail:    "当前执行器受目录写沙箱限制，拉起本机无头 Chrome/MCP 时建议切换为「完全宿主机访问」",
			FixAction: "switch_full_access",
			FixLabel:  "一键切换为完全访问",
		})
	}
	return out
}

// ApplyDriverFix executes a driver-specific remediation action.
// If newCommandTemplate is non-empty, the caller should persist it on the runner.
func ApplyDriverFix(ctx context.Context, ag domain.AgentRunner, action string) (newCommandTemplate string, handled bool, err error) {
	switch strings.TrimSpace(action) {
	case "enable_network":
		return CodexCmdWorkspaceNet, true, nil
	case "switch_full_access":
		return CodexCmdFullAccess, true, nil
	case "install_playwright_mcp":
		if ag.ExecutionMode != "local_runner" {
			return "", true, fmt.Errorf("远端工作节点需在对应开发机上安装 Playwright MCP")
		}
		if err := installAndRegisterHeadlessPlaywrightForCodex(ctx); err != nil {
			return "", true, fmt.Errorf("自动配置无头 Playwright MCP 失败: %w", err)
		}
		return "", true, nil
	default:
		return "", false, nil
	}
}

func installAndRegisterHeadlessPlaywrightForCodex(ctx context.Context) error {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return fmt.Errorf("无法定位当前用户 HOME 目录")
	}
	npmGlobal := filepath.Join(home, ".npm-global")
	pwBin := filepath.Join(npmGlobal, "bin", "playwright-mcp")

	if _, _, found := ResolveAgentCLIExec("playwright-mcp"); !found {
		env, npmBin, npmFound := ResolveAgentCLIExec("npm")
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
			msg := strings.TrimSpace(buf.String())
			if len([]rune(msg)) > 240 {
				msg = string([]rune(msg)[:240]) + "..."
			}
			return fmt.Errorf("npm install @playwright/mcp 失败: %v (%s)", err, msg)
		}
	} else {
		_, resolved, _ := ResolveAgentCLIExec("playwright-mcp")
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

	text = strings.ReplaceAll(text, "[plugins.\"browser@openai-bundled\"]\nenabled = true", "[plugins.\"browser@openai-bundled\"]\nenabled = false")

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

	mergedPath := buildPortableToolPATH()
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
PATH = %q
`, pwBin, outDir, mergedPath)

	finalText := strings.TrimRight(strings.Join(cleaned, "\n"), "\n") + "\n" + pwBlock
	return os.WriteFile(cfgPath, []byte(finalText), 0o600)
}

func buildPortableToolPATH() string {
	home, _ := os.UserHomeDir()
	candidates := []string{}
	if cur := strings.TrimSpace(os.Getenv("PATH")); cur != "" {
		candidates = append(candidates, filepath.SplitList(cur)...)
	}
	if home != "" {
		candidates = append(candidates,
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".npm-global", "bin"),
		)
	}
	candidates = append(candidates, "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin")
	seen := map[string]bool{}
	out := make([]string, 0, len(candidates))
	for _, dir := range candidates {
		dir = strings.TrimSpace(dir)
		if dir == "" || seen[dir] {
			continue
		}
		seen[dir] = true
		out = append(out, dir)
	}
	return strings.Join(out, string(os.PathListSeparator))
}
