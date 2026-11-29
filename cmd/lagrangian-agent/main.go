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
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/agentclient"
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
		maxThreads      = flag.Int("max-threads", 60, "默认每个对话源单次扫描的最大对话条数")
		intervalStr     = flag.String("interval", "", "可选：周期同步间隔（如 1m、2m）；未配置时默认执行一次推送后退出")
		once            = flag.Bool("once", false, "强制仅执行一次同步后退出（覆盖配置中的 interval）")
	)
	flag.Parse()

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

	runOnceOnly := *once || cfg.Interval <= 0

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	run := func(isFirst bool) error {
		runCfg := cfg
		// Only allow override-sources on the very first sync tick after launch;
		// subsequent ticks always follow the server's latest config.
		if !isFirst {
			runCfg.OverrideSources = false
		}
		detail, warnings, err := agentclient.SyncOnceWithDetail(ctx, runCfg, nil)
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
		log.Printf("[sync] node=%s (%s/%s) config=%s threads=%d evidence=%d repos=%d commits=%d reconciled=%d",
			res.Workstation.ID, res.Workstation.OS, res.Workstation.Arch,
			originLabel, res.ThreadsSynced, res.EvidenceSynced,
			res.ReposProcessed, res.CommitsSynced, res.CommitsReconciled)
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

	if err := run(true); err != nil {
		if runOnceOnly {
			log.Fatalf("同步失败: %v", err)
		}
		log.Printf("[error] 首次同步失败: %v", err)
	}
	if runOnceOnly {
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
