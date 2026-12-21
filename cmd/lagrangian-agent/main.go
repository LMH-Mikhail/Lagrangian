// Command lagrangian-agent is the lightweight, zero-CGO cross-platform
// workstation sync agent (macOS / Linux / Windows). On first registration it
// initializes the workstation's AgentSources from per-source CLI flags or YAML
// config (falling back to defaults); on subsequent syncs it pulls and follows
// the server's latest per-node config unless --override-sources is set.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/agentclient"
	"github.com/lagrangian-dev/lagrangian/internal/version"
	"gopkg.in/yaml.v3"
)

func main() {
	var (
		configFile      = flag.String("config", "", "可选：YAML 配置文件路径（支持 sources 数组分开配置多个对话源）")
		serverURL       = flag.String("server", os.Getenv("LAGRANGIAN_SERVER"), "Lagrangian 服务端地址，例如 http://127.0.0.1:19000")
		token           = flag.String("token", os.Getenv("LAGRANGIAN_TOKEN"), "Bearer Token（若服务端开启鉴权）")
		workstationID   = flag.String("id", "", "工作节点唯一标识（默认按主机名生成）")
		name            = flag.String("name", "", "工作节点显示名称（默认使用主机名）")
		sourcesFilter   = flag.String("sources", "", "可选：仅注册指定对话源（逗号分隔，如 codex 或 antigravity 或 codex,antigravity；留空默认两者都注册）")
		enableCodex     = flag.Bool("codex", true, "Codex 对话源开关（首次注册或 --override-sources 生效）")
		codexName       = flag.String("codex-name", "Codex", "Codex 对话源显示名称")
		codexDir        = flag.String("codex-dir", "", "Codex 本地目录（留空默认 ~/.codex）")
		codexRedact     = flag.Bool("codex-redact", false, "Codex 敏感凭据脱敏开关（默认关闭，保留原文）")
		codexMaxThreads = flag.Int("codex-max-threads", 0, "Codex 单次最大扫描条数（0 表示沿用 --max-threads）")
		enableAnti      = flag.Bool("antigravity", true, "Antigravity 对话源开关（首次注册或 --override-sources 生效）")
		antiName        = flag.String("antigravity-name", "Antigravity", "Antigravity 对话源显示名称")
		antiDir         = flag.String("antigravity-dir", "", "Antigravity 本地目录（留空默认 ~/.gemini/antigravity）")
		antiRedact      = flag.Bool("antigravity-redact", false, "Antigravity 敏感凭据脱敏开关（默认关闭，保留原文）")
		antiMaxThreads  = flag.Int("antigravity-max-threads", 0, "Antigravity 单次最大扫描条数（0 表示沿用 --max-threads）")
		overrideSources = flag.Bool("override-sources", false, "强制用本次命令行参数覆盖服务端已保存的该节点对话源配置")
		reposRaw        = flag.String("repos", "", "逗号分隔的本地 Git 仓库路径列表（用于跨机提交归并）")
		workspaceRoots  = flag.String("workspace-roots", "", "逗号分隔的本机工作区扫描根目录（自动发现所有 Git 仓库并上报状态与分支）")
		scanDepth       = flag.Int("scan-depth", 5, "工作区目录递归扫描最大深度（默认 5）")
		repoJobInterval = flag.String("repo-job-interval", "3s", "远端分支操作指令轮询间隔（守护模式生效）")
		maxThreads      = flag.Int("max-threads", 60, "默认每个对话源单次扫描的最大对话条数")
		intervalStr     = flag.String("interval", "", "可选：周期同步间隔（如 1m、2m）；未配置时默认执行一次推送后退出")
		once            = flag.Bool("once", false, "强制仅执行一次同步后退出（覆盖配置中的 interval）")
		enableWorker    = flag.Bool("worker", false, "启用远端自主执行工作节点模式（轮询认领服务端派发给本机的自主执行任务）")
		workerInterval  = flag.String("worker-interval", "15s", "远端自主执行任务轮询间隔（启用 --worker 时生效）")
		runnerID        = flag.String("runner-id", "", "可选：仅认领指定执行器 ID 的自主执行任务")
		worktreeDir     = flag.String("worktree-dir", "", "可选：远端执行隔离 git worktree 根目录（默认 ~/.lagrangian/worktrees）")
		showVersion     = flag.Bool("version", false, "打印版本信息并退出")
	)
	flag.Parse()

	if *showVersion {
		fmt.Println(version.String("lagrangian-agent"))
		return
	}

	visited := map[string]bool{}
	flag.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})

	codexRed := *codexRedact
	antiRed := *antiRedact
	cfg := agentclient.Config{
		EnableCodex:          *enableCodex,
		CodexName:            *codexName,
		CodexRedact:          &codexRed,
		CodexMaxThreads:      *codexMaxThreads,
		EnableAnti:           *enableAnti,
		AntigravityName:      *antiName,
		AntigravityRedact:    &antiRed,
		AntigravityMaxThread: *antiMaxThreads,
		OverrideSources:      *overrideSources,
		MaxThreads:           *maxThreads,
	}

	if strings.TrimSpace(*configFile) != "" {
		raw, err := os.ReadFile(*configFile)
		if err != nil {
			log.Fatalf("读取配置文件失败: %v", err)
		}
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			log.Fatalf("解析配置文件失败: %v", err)
		}
	}

	if visited["server"] || strings.TrimSpace(cfg.ServerURL) == "" {
		cfg.ServerURL = *serverURL
	}
	if visited["token"] || strings.TrimSpace(cfg.Token) == "" {
		cfg.Token = *token
	}
	if visited["id"] {
		cfg.WorkstationID = *workstationID
	}
	if visited["name"] {
		cfg.Name = *name
	}
	if visited["sources"] {
		var selected []string
		for _, p := range strings.Split(*sourcesFilter, ",") {
			d := strings.ToLower(strings.TrimSpace(p))
			if d == "" {
				continue
			}
			if d != "codex" && d != "antigravity" {
				log.Fatalf("无效的 --sources 值 %q（仅支持 codex、antigravity）", d)
			}
			selected = append(selected, d)
		}
		cfg.SelectedDrivers = selected
	}
	if visited["codex"] {
		cfg.EnableCodex = *enableCodex
	}
	if visited["codex-name"] {
		cfg.CodexName = *codexName
	}
	if visited["codex-dir"] {
		cfg.CodexDir = *codexDir
	}
	if visited["codex-redact"] {
		v := *codexRedact
		cfg.CodexRedact = &v
	}
	if visited["codex-max-threads"] {
		cfg.CodexMaxThreads = *codexMaxThreads
	}
	if visited["antigravity"] {
		cfg.EnableAnti = *enableAnti
	}
	if visited["antigravity-name"] {
		cfg.AntigravityName = *antiName
	}
	if visited["antigravity-dir"] {
		cfg.AntigravityDir = *antiDir
	}
	if visited["antigravity-redact"] {
		v := *antiRedact
		cfg.AntigravityRedact = &v
	}
	if visited["antigravity-max-threads"] {
		cfg.AntigravityMaxThread = *antiMaxThreads
	}
	if visited["max-threads"] {
		cfg.MaxThreads = *maxThreads
	}
	if *overrideSources {
		cfg.OverrideSources = true
	}
	if strings.TrimSpace(*reposRaw) != "" {
		for _, p := range strings.Split(*reposRaw, ",") {
			if t := strings.TrimSpace(p); t != "" {
				cfg.RepoPaths = append(cfg.RepoPaths, t)
			}
		}
	}
	if strings.TrimSpace(*workspaceRoots) != "" {
		for _, p := range strings.Split(*workspaceRoots, ",") {
			if t := strings.TrimSpace(p); t != "" {
				cfg.WorkspaceRoots = append(cfg.WorkspaceRoots, t)
			}
		}
	}
	if visited["scan-depth"] || cfg.ScanDepth <= 0 {
		cfg.ScanDepth = *scanDepth
	}
	repoJobTick, err := time.ParseDuration(strings.TrimSpace(*repoJobInterval))
	if err != nil || repoJobTick <= 0 {
		repoJobTick = 3 * time.Second
	}
	if rawInterval := strings.TrimSpace(*intervalStr); rawInterval != "" {
		d, err := time.ParseDuration(rawInterval)
		if err != nil || d <= 0 {
			log.Fatalf("无效的 --interval 参数 %q（示例：30s、2m、5m）", rawInterval)
		}
		cfg.Interval = d
	}
	cfg.Normalize()

	if cfg.ServerURL == "" {
		fmt.Fprintln(os.Stderr, "错误: 必须通过 --server 或 LAGRANGIAN_SERVER 指定 Lagrangian 服务端地址")
		flag.Usage()
		os.Exit(2)
	}

	var workerTick time.Duration
	if *enableWorker {
		d, err := time.ParseDuration(strings.TrimSpace(*workerInterval))
		if err != nil || d <= 0 {
			log.Fatalf("无效的 --worker-interval 参数 %q（示例：15s、30s）", *workerInterval)
		}
		workerTick = d
	}

	runOnceOnly := *once || (cfg.Interval <= 0 && !*enableWorker)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	runWorkerOnce := func() {
		res, err := agentclient.ClaimAndExecuteOnce(ctx, agentclient.WorkerConfig{
			ServerURL:       cfg.ServerURL,
			Token:           cfg.Token,
			WorkstationID:   cfg.WorkstationID,
			RunnerID:        strings.TrimSpace(*runnerID),
			WorktreeBaseDir: strings.TrimSpace(*worktreeDir),
		}, nil)
		if err != nil {
			log.Printf("[worker] 轮询/执行异常: %v", err)
			return
		}
		if res.Claimed {
			log.Printf("[worker] 执行完成 run=%s status=%s branch=%s commit=%s err=%s",
				res.RunID, res.Outcome.Status, res.Outcome.WorkBranch, res.Outcome.CommitSHA, res.Outcome.ErrorMsg)
		}
	}

	syncState := agentclient.NewSyncState()
	syncHTTPClient := &http.Client{Timeout: 30 * time.Second}

	run := func(isFirst bool) error {
		runCfg := cfg
		// Only allow override-sources on the very first sync tick after launch;
		// subsequent ticks always follow the server's latest config.
		if !isFirst {
			runCfg.OverrideSources = false
		}
		var state *agentclient.SyncState
		if !runOnceOnly {
			state = syncState
		}
		detail, warnings, err := agentclient.SyncOnceWithState(ctx, runCfg, syncHTTPClient, state)
		for _, w := range warnings {
			log.Printf("[warn] %s", w)
		}
		if err != nil {
			return err
		}
		res := detail.Result
		originLabel := map[string]string{
			"server":       "服务端最新配置",
			"cli_init":     "命令行首次注册",
			"cli_override": "命令行强制覆盖",
		}[detail.ConfigOrigin]
		if originLabel == "" {
			originLabel = detail.ConfigOrigin
		}
		log.Printf("[sync] node=%s (%s/%s) config=%s threads=%d skipped=%d evidence=%d repos=%d ws_repos=%d commits=%d reconciled=%d pending_branch_jobs=%d",
			res.Workstation.ID, res.Workstation.OS, res.Workstation.Arch,
			originLabel, res.ThreadsSynced, detail.ThreadsSkippedUnchanged, res.EvidenceSynced,
			res.ReposProcessed, res.WorkspaceReposSynced, res.CommitsSynced, res.CommitsReconciled, res.PendingBranchJobs)
		for _, st := range detail.SourceStats {
			if !st.Enabled {
				log.Printf("  - [%s] %s: 已停用 (dir=%s)", st.Driver, st.Name, st.EffectiveDir)
				continue
			}
			if st.Error != "" {
				log.Printf("  - [%s] %s: 扫描失败 (%s) dir=%s", st.Driver, st.Name, st.Error, st.EffectiveDir)
				continue
			}
			log.Printf("  - [%s] %s: 推送 %d 条对话 (dir=%s, redact=%v, max=%d)",
				st.Driver, st.Name, st.ThreadsScanned, st.EffectiveDir, st.RedactSecrets, st.MaxThreads)
		}
		return nil
	}

	runBranchJobOnce := func() {
		for i := 0; i < 5; i++ {
			res, err := agentclient.ClaimAndExecuteBranchJobOnce(ctx, cfg, nil)
			if err != nil {
				log.Printf("[branch-job] 轮询/执行异常: %v", err)
				return
			}
			if !res.Claimed {
				return
			}
			log.Printf("[branch-job] 执行完成 id=%s op=%s repo=%s status=%s err=%s",
				res.JobID, res.Operation, res.RepoName, res.Status, res.ErrorMsg)
		}
	}

	if err := run(true); err != nil {
		if runOnceOnly {
			log.Fatalf("同步失败: %v", err)
		}
		log.Printf("[error] 首次同步失败: %v", err)
	}
	runBranchJobOnce()
	if *enableWorker {
		runWorkerOnce()
	}
	if runOnceOnly {
		return
	}

	// Lightweight background poller for web-dispatched Git branch operations
	go func() {
		bt := time.NewTicker(repoJobTick)
		defer bt.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-bt.C:
				runBranchJobOnce()
			}
		}
	}()

	if *enableWorker {
		log.Printf("lagrangian-agent 远端执行器已启动（node=%s，轮询间隔 %s）", cfg.WorkstationID, workerTick)
		go func() {
			wt := time.NewTicker(workerTick)
			defer wt.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-wt.C:
					runWorkerOnce()
				}
			}
		}()
	}

	if cfg.Interval <= 0 {
		<-ctx.Done()
		log.Println("lagrangian-agent 已停止")
		return
	}

	log.Printf("lagrangian-agent 已启动，每 %s 向 %s 同步一次（遵循服务端最新配置）", cfg.Interval, cfg.ServerURL)
	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Println("lagrangian-agent 已停止")
			return
		case <-ticker.C:
			if err := run(false); err != nil {
				log.Printf("[error] 周期同步失败: %v", err)
			}
		}
	}
}
