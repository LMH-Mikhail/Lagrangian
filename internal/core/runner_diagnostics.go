// 文件职责：提供 AgentRunner 健康诊断、一键修复与自主执行提交前只读预检（Preflight）能力。
// 关键不变量：健康检查与预检严格只读，不产生仓库或进程副作用；驱动专属检查与修复全部下沉至 L2 runner 适配层。

package core

import (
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

// 透传 L2 runner 层的标准 Codex 命令模板常量，供上层配置与诊断统一引用。
const (
	CodexCmdWorkspaceOnly = runner.CodexCmdWorkspaceOnly
	CodexCmdWorkspaceNet  = runner.CodexCmdWorkspaceNet
	CodexCmdFullAccess    = runner.CodexCmdFullAccess
)

// RunnerCheckItem 为单条诊断或预检检查项（直接复用 L2 runner.DriverCheckItem 结构）。
type RunnerCheckItem = runner.DriverCheckItem

// RunnerHealthCheckResult 汇总单个 AgentRunner 的整体健康状态与分项检查明细。
type RunnerHealthCheckResult struct {
	RunnerID   string            `json:"runner_id"`
	RunnerName string            `json:"runner_name"`
	OK         bool              `json:"ok"`
	CheckedAt  time.Time         `json:"checked_at"`
	Checks     []RunnerCheckItem `json:"checks"`
}

// RunPreflightInput 为提交自主执行前预检所需的运行意图与目标仓库上下文。
type RunPreflightInput struct {
	RunnerID      string                 `json:"runner_id"`
	WorkspaceMode string                 `json:"workspace_mode"`
	Repos         []domain.RunRepoTarget `json:"repos"`
	RepoPath      string                 `json:"repo_path"`
	Goal          string                 `json:"goal"`
	Description   string                 `json:"description"`
	Steps         []domain.WorkflowStep  `json:"steps"`
}

// RunPreflightResult 汇总自主执行提交前的只读预检结论，仅当无 error 级检查项时 Ready 为 true。
type RunPreflightResult struct {
	Ready    bool              `json:"ready"`
	RunnerID string            `json:"runner_id,omitempty"`
	Items    []RunnerCheckItem `json:"items"`
}

// CheckAgentRunnerHealth 诊断指定 AgentRunner 的可执行环境、驱动专属依赖及远端工作节点心跳状态。
// 当 probeModel=true 且为 local_runner 模式时，额外执行一次真实 CLI 探活以验证模型与账号登录态。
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
		binTok := runner.FirstCommandToken(ag.CommandTemplate)
		if binTok == "" {
			binTok = runner.DefaultCLIBinary(ag.Driver)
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

	// 2. Driver-specific capability & headless browser readiness checks (delegated to L2 runner adapter)
	for _, chk := range runner.CheckDriverHealth(ag) {
		addCheck(chk)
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

// FixAgentRunnerIssue 执行用户显式触发的一键修复动作（由 L2 runner 驱动完成具体修复），
// 必要时更新命令模板并自动复测健康状态返回最新诊断结果。
func (s *Service) FixAgentRunnerIssue(ctx context.Context, runnerID, action string) (domain.AgentRunner, RunnerHealthCheckResult, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.AgentRunner{}, RunnerHealthCheckResult{}, err
	}
	ag, err := store.GetAgentRunner(ctx, strings.TrimSpace(runnerID))
	if err != nil {
		return domain.AgentRunner{}, RunnerHealthCheckResult{}, err
	}

	newCmd, handled, fixErr := runner.ApplyDriverFix(ctx, ag, action)
	if !handled {
		return domain.AgentRunner{}, RunnerHealthCheckResult{}, fmt.Errorf("%w: 不支持的修复动作 %q", ErrValidation, action)
	}
	if fixErr != nil {
		if ag.ExecutionMode != "local_runner" {
			return domain.AgentRunner{}, RunnerHealthCheckResult{}, fmt.Errorf("%w: %v", ErrValidation, fixErr)
		}
		return domain.AgentRunner{}, RunnerHealthCheckResult{}, fixErr
	}
	if newCmd != "" {
		updated, uerr := store.UpdateAgentRunner(ctx, ag.ID, func(cur *domain.AgentRunner) error {
			cur.CommandTemplate = newCmd
			return nil
		})
		if uerr != nil {
			return domain.AgentRunner{}, RunnerHealthCheckResult{}, uerr
		}
		ag = updated
	}

	checkRes, cerr := s.CheckAgentRunnerHealth(ctx, ag.ID, false)
	if cerr != nil {
		return ag, RunnerHealthCheckResult{}, cerr
	}
	return ag, checkRes, nil
}

// PreflightAutoRun 执行提交前的快速只读预检，依次核查执行器可用性、目标仓库可达性/镜像就绪度，
// 以及流程意图所需的无头浏览器与内置机器人通知提示。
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

	if ag.ID != "" {
		res.RunnerID = ag.ID
		hc, herr := s.CheckAgentRunnerHealth(ctx, ag.ID, false)
		if herr == nil {
			for _, c := range hc.Checks {
				if c.Status == "error" || c.Status == "warn" {
					// 此处跳过通用的无头浏览器告警，留待下文结合实际流程意图判断是否真的需要浏览器能力，减少误报。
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
	if needsBrowser && ag.ID != "" {
		for _, chk := range runner.PreflightDriverBrowser(ag) {
			add(chk)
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
