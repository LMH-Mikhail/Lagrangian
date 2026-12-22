// 本文件实现工作站节点（Workstation）与 Agent 对话源管理、远端 lagrangian-agent 推送摄取
// （对话/证据/工作区目录/Git 提交与 Rebase 归并）、本机直连扫描，以及独立 MCP 客户端 Token 鉴权。
// 关键不变量：工作站对话源与扫描目录以服务端为真源（仅首次连接或显式 OverrideSources 时播种）；
// 人工忽略、关联或解绑对话会锁定其归类状态防自动回弹；MCP 独立令牌写权限受客户端与全局开关双重门控。
package core

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/components/agentsource"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

// WorkstationOnlineThreshold 定义工作站节点心跳在线判定的超时阈值（15 分钟内有心跳视为在线）。
const WorkstationOnlineThreshold = 15 * time.Minute

// CreateWorkstationInput 定义注册本机直连（local_direct）或预注册远端推送（remote_push）工作站的入参。
type CreateWorkstationInput struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Mode string `json:"mode"` // "local_direct" | "remote_push"
}

// WorkstationSourceInput 定义工作站下单个 Agent 对话源的新增或局部更新参数。
type WorkstationSourceInput struct {
	Driver        string  `json:"driver"`
	Name          string  `json:"name"`
	BaseDir       *string `json:"base_dir"`
	Enabled       *bool   `json:"enabled"`
	RedactSecrets *bool   `json:"redact_secrets"`
	MaxThreads    *int    `json:"max_threads"`
}

// ListWorkstationSummaries 返回所有工作站节点及其在线态、已配置对话源与对话计数摘要。
func (s *Service) ListWorkstationSummaries(ctx context.Context) ([]domain.WorkstationSummary, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListWorkstationSummaries(ctx, WorkstationOnlineThreshold)
}

// CreateWorkstation 注册一个本机直连工作站，或在 lagrangian-agent 首次连入前预注册远端推送工作站节点。
func (s *Service) CreateWorkstation(ctx context.Context, in CreateWorkstationInput) (domain.WorkstationSummary, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.WorkstationSummary{}, err
	}

	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	if mode == "" {
		mode = "remote_push"
	}
	if mode != "local_direct" && mode != "remote_push" {
		return domain.WorkstationSummary{}, fmt.Errorf("%w: 不支持的节点模式 %q", ErrValidation, mode)
	}

	now := time.Now().UTC()
	var ws domain.WorkstationNode
	if mode == "local_direct" {
		hostname, _ := os.Hostname()
		if strings.TrimSpace(hostname) == "" {
			hostname = "local-host"
		}
		id := strings.TrimSpace(in.ID)
		if id == "" {
			id = "local:" + strings.ToLower(strings.TrimSpace(hostname))
		}
		name := strings.TrimSpace(in.Name)
		if name == "" {
			name = hostname + " (本机直连)"
		}
		ws = domain.WorkstationNode{
			ID:              id,
			Name:            name,
			Mode:            "local_direct",
			OS:              runtime.GOOS,
			Arch:            runtime.GOARCH,
			AgentVersion:    "local-direct",
			LastHeartbeatAt: now,
			CreatedAt:       now,
		}
	} else {
		name := strings.TrimSpace(in.Name)
		if name == "" {
			return domain.WorkstationSummary{}, fmt.Errorf("%w: 远端工作节点名称不能为空", ErrValidation)
		}
		id := strings.TrimSpace(in.ID)
		if id == "" {
			slug := sanitizeNodeSlug(name)
			if slug == "" {
				slug = uuid.NewString()[:8]
			}
			id = "ws:" + slug
		}
		ws = domain.WorkstationNode{
			ID:           id,
			Name:         name,
			Mode:         "remote_push",
			OS:           "",
			Arch:         "",
			AgentVersion: "",
			CreatedAt:    now,
		}
	}

	if err := store.UpsertWorkstation(ctx, ws); err != nil {
		return domain.WorkstationSummary{}, err
	}

	list, err := store.ListWorkstationSummaries(ctx, WorkstationOnlineThreshold)
	if err != nil {
		return domain.WorkstationSummary{}, err
	}
	for _, item := range list {
		if item.ID == ws.ID {
			return item, nil
		}
	}
	return domain.WorkstationSummary{
		WorkstationNode: ws,
		Status:          "pending",
		SourceCounts:    map[string]int{},
		Sources:         []domain.WorkstationAgentSource{},
	}, nil
}

// DeleteWorkstation 删除指定工作站节点及其关联配置。
func (s *Service) DeleteWorkstation(ctx context.Context, id string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteWorkstation(ctx, strings.TrimSpace(id))
}

// ListWorkstationSources 返回指定工作站已配置的 Agent 对话源列表。
func (s *Service) ListWorkstationSources(ctx context.Context, workstationID string) ([]domain.WorkstationAgentSource, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	wsID := strings.TrimSpace(workstationID)
	if _, err := store.GetWorkstation(ctx, wsID); err != nil {
		return nil, err
	}
	return store.ListWorkstationSources(ctx, wsID)
}

// CreateWorkstationSource 为指定工作站新增一个 Agent 对话源配置，校验驱动合法性并填充默认扫描上限。
func (s *Service) CreateWorkstationSource(ctx context.Context, workstationID string, in WorkstationSourceInput) (domain.WorkstationAgentSource, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.WorkstationAgentSource{}, err
	}
	wsID := strings.TrimSpace(workstationID)
	if _, err := store.GetWorkstation(ctx, wsID); err != nil {
		return domain.WorkstationAgentSource{}, err
	}
	driver := strings.ToLower(strings.TrimSpace(in.Driver))
	spec, ok := agentsource.LookupDriver(driver)
	if !ok {
		return domain.WorkstationAgentSource{}, fmt.Errorf("%w: 不支持的对话源驱动 %q（仅支持 %s）", ErrValidation, in.Driver, strings.Join(agentsource.SupportedDrivers(), " / "))
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = spec.DisplayName
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	redact := false
	if in.RedactSecrets != nil {
		redact = *in.RedactSecrets
	}
	maxThreads := 60
	if in.MaxThreads != nil && *in.MaxThreads > 0 {
		maxThreads = *in.MaxThreads
	}

	baseDir := ""
	if in.BaseDir != nil {
		baseDir = strings.TrimSpace(*in.BaseDir)
	}

	return store.CreateWorkstationSource(ctx, domain.WorkstationAgentSource{
		WorkstationID: wsID,
		Driver:        driver,
		Name:          name,
		BaseDir:       baseDir,
		Enabled:       enabled,
		RedactSecrets: redact,
		MaxThreads:    maxThreads,
	})
}

// UpdateWorkstationSource 局部更新工作站对话源配置；BaseDir 采用三态语义（未传保留原值，传空串恢复系统默认目录）。
func (s *Service) UpdateWorkstationSource(ctx context.Context, workstationID, sourceID string, in WorkstationSourceInput) (domain.WorkstationAgentSource, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.WorkstationAgentSource{}, err
	}
	return store.UpdateWorkstationSource(ctx, strings.TrimSpace(workstationID), strings.TrimSpace(sourceID), func(src *domain.WorkstationAgentSource) error {
		if d := strings.ToLower(strings.TrimSpace(in.Driver)); d != "" {
			if _, ok := agentsource.LookupDriver(d); !ok {
				return fmt.Errorf("%w: 不支持的对话源驱动 %q", ErrValidation, d)
			}
			src.Driver = d
		}
		if n := strings.TrimSpace(in.Name); n != "" {
			src.Name = n
		}
		// BaseDir 三态处理：JSON 中省略时保留原值，显式传入空串时清回操作系统默认扫描路径。
		if in.BaseDir != nil {
			src.BaseDir = strings.TrimSpace(*in.BaseDir)
		}
		if in.Enabled != nil {
			src.Enabled = *in.Enabled
		}
		if in.RedactSecrets != nil {
			src.RedactSecrets = *in.RedactSecrets
		}
		if in.MaxThreads != nil && *in.MaxThreads > 0 {
			src.MaxThreads = *in.MaxThreads
		}
		return nil
	})
}

// DeleteWorkstationSource 删除工作站下的指定 Agent 对话源配置。
func (s *Service) DeleteWorkstationSource(ctx context.Context, workstationID, sourceID string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteWorkstationSource(ctx, strings.TrimSpace(workstationID), strings.TrimSpace(sourceID))
}

// IngestWorkstationSync 处理工作站心跳注册与全量/增量上报：
// 1. 维护服务端权威的对话源与工作区扫描配置（仅首次注册或 OverrideSources 时由上报参数播种，重启不覆盖服务端设置）；
// 2. 更新工作区仓库目录并返回待认领分支作业数；
// 3. 过滤噪声对话并按来源脱敏标记落库对话、证据与消息；
// 4. 对推送的本地 Git 提交先按 PatchID 执行 Rebase 替代归并，再按作者别名自动绑定新提交，有增量时异步触发自动归类。
func (s *Service) IngestWorkstationSync(ctx context.Context, payload domain.WorkstationSyncPayload) (domain.WorkstationSyncResult, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return domain.WorkstationSyncResult{}, err
	}

	now := time.Now().UTC()
	ws := payload.Workstation
	ws.ID = strings.TrimSpace(ws.ID)
	ws.Name = strings.TrimSpace(ws.Name)
	if ws.ID == "" {
		if ws.Name != "" {
			ws.ID = "ws:" + sanitizeNodeSlug(ws.Name)
		} else {
			return domain.WorkstationSyncResult{}, fmt.Errorf("%w: workstation.id 不能为空", ErrValidation)
		}
	}
	if ws.Name == "" {
		ws.Name = ws.ID
	}
	if strings.TrimSpace(ws.Mode) == "" {
		if ws.AgentVersion == "local-direct" || strings.HasPrefix(ws.ID, "local:") {
			ws.Mode = "local_direct"
		} else {
			ws.Mode = "remote_push"
		}
	}
	if strings.TrimSpace(ws.OS) == "" {
		ws.OS = "unknown"
	}
	if strings.TrimSpace(ws.Arch) == "" {
		ws.Arch = "unknown"
	}
	if strings.TrimSpace(ws.AgentVersion) == "" {
		ws.AgentVersion = "0.3.0"
	}
	ws.LastHeartbeatAt = now
	if ws.CreatedAt.IsZero() {
		ws.CreatedAt = now
	}

	if err := store.UpsertWorkstation(ctx, ws); err != nil {
		return domain.WorkstationSyncResult{}, err
	}

	// 服务端权威对账：仅当该工作站尚未保存任何对话源或调用方显式要求 OverrideSources 时才使用启动参数播种，
	// 防止远端 lagrangian-agent 重启时用旧 CLI 参数覆盖用户在服务端界面修改好的对话源配置。
	effectiveSources, err := store.ListWorkstationSources(ctx, ws.ID)
	if err != nil {
		return domain.WorkstationSyncResult{}, err
	}
	if len(effectiveSources) == 0 || payload.OverrideSources {
		seed := normalizeInitialSources(ws.ID, payload.InitialSources)
		if len(seed) == 0 && ws.Mode == "remote_push" {
			seed = defaultWorkstationSources(ws.ID)
		}
		if len(seed) > 0 {
			if saved, repErr := store.ReplaceWorkstationSources(ctx, ws.ID, seed); repErr == nil {
				effectiveSources = saved
			}
		}
	}

	// Server-authoritative workspace scan config reconciliation
	wsCfg, hasWsCfg, _ := store.GetWorkstationWorkspaceConfig(ctx, ws.ID)
	if (!hasWsCfg || len(wsCfg.Roots) == 0) && len(payload.InitialScanRoots) > 0 {
		depth := payload.InitialScanDepth
		if depth <= 0 {
			depth = 5
		}
		if saved, werr := store.SaveWorkstationWorkspaceConfig(ctx, domain.WorkstationWorkspaceConfig{
			WorkstationID: ws.ID,
			Roots:         payload.InitialScanRoots,
			MaxDepth:      depth,
			ExcludeNames:  storage.DefaultWorkspaceExcludes(),
		}); werr == nil {
			wsCfg = saved
		}
	}

	wsReposSynced := 0
	if payload.WorkspaceCatalogSet || len(payload.WorkspaceRepos) > 0 {
		if cnt, rerr := store.ReplaceWorkstationRepos(ctx, ws.ID, payload.WorkspaceRepos, payload.WorkspaceCatalogSet); rerr != nil {
			resWarnings := fmt.Sprintf("写入工作区仓库目录失败: %v", rerr)
			_ = resWarnings
		} else {
			wsReposSynced = cnt
		}
	}
	pendingBranchJobs, _ := store.CountPendingBranchJobs(ctx, ws.ID)

	res := domain.WorkstationSyncResult{
		Workstation:             ws,
		EffectiveSources:        effectiveSources,
		EffectiveWorkspaceRoots: wsCfg.Roots,
		EffectiveScanDepth:      wsCfg.MaxDepth,
		EffectiveExcludeNames:   wsCfg.ExcludeNames,
		WorkspaceReposSynced:    wsReposSynced,
		PendingBranchJobs:       pendingBranchJobs,
		SyncedAt:                now,
		Warnings:                []string{},
	}

	for _, pt := range payload.Threads {
		src := strings.ToLower(strings.TrimSpace(pt.Source))
		if _, ok := agentsource.LookupDriver(src); !ok {
			res.Warnings = append(res.Warnings, fmt.Sprintf("跳过不支持的 Agent 来源: %q", pt.Source))
			continue
		}
		extID := strings.TrimSpace(pt.ExternalID)
		if extID == "" {
			res.Warnings = append(res.Warnings, "跳过缺少 external_id 的对话记录")
			continue
		}
		if agentsource.IsNoiseThread(src, pt) {
			continue
		}

		// Respect per-source redact flag (do not force redaction when disabled).
		redact := pt.Redacted
		msgCount := pt.MessageCount
		if len(pt.Messages) > 0 {
			msgCount = len(pt.Messages)
		}
		thread := domain.AgentThread{
			WorkstationID: ws.ID,
			Source:        src,
			ExternalID:    extID,
			Title:         agentsource.SanitizeSnippet(pt.Title, 120, redact),
			Workspace:     agentsource.SanitizeSnippet(pt.Workspace, 240, redact),
			Summary:       agentsource.SanitizeSnippet(pt.Summary, 400, redact),
			MessageCount:  msgCount,
			Redacted:      redact,
			StartedAt:     pt.StartedAt,
			UpdatedAt:     pt.UpdatedAt,
			SyncedAt:      now,
		}
		if thread.Title == "" {
			thread.Title = src + ":" + extID
		}

		evItems := make([]domain.EvidenceItem, 0, len(pt.Evidence))
		for _, pev := range pt.Evidence {
			kind := normalizeEvidenceKind(pev.Kind)
			title := agentsource.SanitizeSnippet(pev.Title, 120, redact)
			snippet := agentsource.SanitizeSnippet(pev.Snippet, 320, redact)
			if title == "" && snippet == "" {
				continue
			}
			evItems = append(evItems, domain.EvidenceItem{
				ID:         uuid.NewString(),
				Kind:       kind,
				Title:      title,
				Snippet:    snippet,
				OccurredAt: pev.OccurredAt,
				CreatedAt:  now,
			})
		}

		msgItems := make([]domain.AgentMessage, 0, len(pt.Messages))
		for i, pm := range pt.Messages {
			content := strings.TrimSpace(pm.Content)
			if content == "" {
				continue
			}
			if redact {
				content = agentsource.Redact(content)
			}
			seq := pm.Seq
			if seq <= 0 {
				seq = i + 1
			}
			msgItems = append(msgItems, domain.AgentMessage{
				ID:          uuid.NewString(),
				Seq:         seq,
				Role:        pm.Role,
				Content:     content,
				ToolSummary: strings.TrimSpace(pm.ToolSummary),
				OccurredAt:  pm.OccurredAt,
			})
		}

		_, evCount, skippedIgnored, err := store.UpsertAgentThreadWithEvidence(ctx, thread, evItems, msgItems)
		if err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("同步对话 %s 失败: %v", extID, err))
			continue
		}
		if skippedIgnored {
			continue
		}
		res.ThreadsSynced++
		res.EvidenceSynced += evCount
	}

	// Process pushed Git snapshots: auto-ingest new commits matching author aliases
	// and reconcile rebased commits by patch-id for any task bound to repo+branch.
	if len(payload.Repos) > 0 {
		allRepos, _ := store.ListAllRepoBindings(ctx)
		aliasSet := make([]string, 0, len(cfg.Git.AuthorAliases))
		for _, a := range cfg.Git.AuthorAliases {
			if trimmed := strings.ToLower(strings.TrimSpace(a)); trimmed != "" {
				aliasSet = append(aliasSet, trimmed)
			}
		}
		for _, pr := range payload.Repos {
			repoName := strings.TrimSpace(pr.RepoName)
			branchName := strings.TrimSpace(pr.BranchName)
			if repoName == "" || branchName == "" {
				continue
			}
			res.ReposProcessed++
			if len(pr.Commits) == 0 {
				continue
			}
			for _, binding := range allRepos {
				if binding.RepoName != repoName || binding.BranchName != branchName {
					continue
				}
				if binding.WorkstationID != "" && ws.ID != "" && binding.WorkstationID != ws.ID {
					continue
				}
				existing, err := store.ListCommitLinks(ctx, binding.TaskID, false)
				if err != nil {
					continue
				}
				existingBySHA := map[string]bool{}
				byPatch := map[string]domain.CommitLink{}
				for _, c := range existing {
					existingBySHA[c.SHA] = true
					if c.PatchID != "" {
						byPatch[c.PatchID] = c
					}
				}
				for _, pc := range pr.Commits {
					if pc.SHA == "" || existingBySHA[pc.SHA] {
						continue
					}
					if _, err := store.GetCommitLinkByRepoSHA(ctx, repoName, pc.SHA); err == nil {
						existingBySHA[pc.SHA] = true
						continue
					}
					if cfg.Git.AutoReconcileRebase && pc.PatchID != "" {
						if oldLink, matched := byPatch[pc.PatchID]; matched && oldLink.SHA != pc.SHA {
							newLink := domain.CommitLink{
								ID:          uuid.NewString(),
								TaskID:      binding.TaskID,
								RepoName:    repoName,
								BranchName:  branchName,
								SHA:         pc.SHA,
								Title:       pc.Title,
								Author:      pc.Author,
								CommittedAt: pc.CommittedAt,
								PatchID:     pc.PatchID,
								Source:      "rebase",
								CreatedAt:   now,
							}
							if err := store.SupersedeCommit(ctx, oldLink.ID, newLink); err == nil {
								existingBySHA[pc.SHA] = true
								byPatch[pc.PatchID] = newLink
								res.CommitsReconciled++
							}
							continue
						}
					}
					if len(aliasSet) > 0 && !matchesAuthor(pc.Author, pc.AuthorEmail, aliasSet) {
						continue
					}
					newLink := domain.CommitLink{
						ID:          uuid.NewString(),
						TaskID:      binding.TaskID,
						RepoName:    repoName,
						BranchName:  branchName,
						SHA:         pc.SHA,
						Title:       pc.Title,
						Author:      pc.Author,
						CommittedAt: pc.CommittedAt,
						PatchID:     pc.PatchID,
						Source:      "agent_push",
						CreatedAt:   now,
					}
					if created, err := store.CreateCommitLink(ctx, newLink); err == nil {
						existingBySHA[pc.SHA] = true
						if created.PatchID != "" {
							byPatch[created.PatchID] = created
						}
						res.CommitsSynced++
					}
				}
			}
		}
	}

	if res.ThreadsSynced > 0 || res.CommitsSynced > 0 || res.CommitsReconciled > 0 {
		s.triggerAutoTriageAsync()
	}

	return res, nil
}

// SyncLocalWorkstation 在当前宿主机上直接扫描指定 local_direct 工作站已启用的对话源并入库；
// 若传入 filterDrivers（如 "codex"），则仅扫描匹配的驱动子集。
func (s *Service) SyncLocalWorkstation(ctx context.Context, workstationID string, filterDrivers ...string) (domain.WorkstationSyncResult, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.WorkstationSyncResult{}, err
	}
	ws, err := store.GetWorkstation(ctx, strings.TrimSpace(workstationID))
	if err != nil {
		return domain.WorkstationSyncResult{}, err
	}
	if ws.Mode != "local_direct" {
		return domain.WorkstationSyncResult{}, fmt.Errorf("%w: 节点 %q 为远端代理节点，由远端 lagrangian-agent 按服务端最新配置定时同步", ErrValidation, ws.Name)
	}

	sources, err := store.ListWorkstationSources(ctx, ws.ID)
	if err != nil {
		return domain.WorkstationSyncResult{}, err
	}
	driverAllow := map[string]bool{}
	for _, fd := range filterDrivers {
		if d := strings.ToLower(strings.TrimSpace(fd)); d != "" {
			driverAllow[d] = true
		}
	}
	var (
		allThreads []domain.PushedAgentThread
		warnings   []string
		scannedAny bool
	)
	for _, src := range sources {
		if !src.Enabled {
			continue
		}
		if len(driverAllow) > 0 && !driverAllow[strings.ToLower(strings.TrimSpace(src.Driver))] {
			continue
		}
		scannedAny = true
		opts := agentsource.ScanOptions{
			BaseDir:       src.BaseDir,
			MaxThreads:    src.MaxThreads,
			RedactSecrets: src.RedactSecrets,
		}
		threads, scanErr := agentsource.ScanByDriver(ctx, src.Driver, opts)
		if scanErr != nil {
			warnings = append(warnings, fmt.Sprintf("扫描 %s 失败: %v", src.Name, scanErr))
			continue
		}
		allThreads = append(allThreads, threads...)
	}
	if !scannedAny {
		if len(driverAllow) > 0 {
			return domain.WorkstationSyncResult{}, fmt.Errorf("%w: 当前本机节点未启用所选类型的对话源，请先在「AI 对话同步」中添加或启用", ErrValidation)
		}
		return domain.WorkstationSyncResult{}, fmt.Errorf("%w: 当前本机节点未启用任何对话源，请先添加或启用 Codex / Antigravity 对话源", ErrValidation)
	}

	ws.OS = runtime.GOOS
	ws.Arch = runtime.GOARCH
	ws.AgentVersion = "local-direct"
	res, err := s.IngestWorkstationSync(ctx, domain.WorkstationSyncPayload{
		Workstation: ws,
		Threads:     allThreads,
	})
	if err != nil {
		return domain.WorkstationSyncResult{}, err
	}
	res.Warnings = append(warnings, res.Warnings...)
	return res, nil
}

// SyncLocalAgents 扫描本机直连 Agent 对话源：优先走新版按工作站存储的 local_direct 节点，
// 若尚未配置任何工作站对话源，则向后兼容降级读取旧版 config.yaml 中的 agent_sources 插槽。
func (s *Service) SyncLocalAgents(ctx context.Context, slotID string) (domain.WorkstationSyncResult, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return domain.WorkstationSyncResult{}, err
	}

	// Prefer per-workstation local_direct nodes when present.
	nodes, _ := store.ListWorkstations(ctx)
	for _, n := range nodes {
		if n.Mode == "local_direct" && (slotID == "" || slotID == n.ID) {
			sources, _ := store.ListWorkstationSources(ctx, n.ID)
			if len(sources) > 0 {
				return s.SyncLocalWorkstation(ctx, n.ID)
			}
		}
	}

	hostname, _ := os.Hostname()
	if strings.TrimSpace(hostname) == "" {
		hostname = "local-host"
	}
	localWS := domain.WorkstationNode{
		ID:           "local:" + strings.ToLower(strings.TrimSpace(hostname)),
		Name:         hostname + " (本机直连)",
		Mode:         "local_direct",
		OS:           runtime.GOOS,
		Arch:         runtime.GOARCH,
		AgentVersion: "local-direct",
	}

	var (
		allThreads []domain.PushedAgentThread
		initSrcs   []domain.WorkstationAgentSource
		warnings   []string
		scannedAny bool
	)

	for _, slot := range cfg.Components.AgentSources {
		if slotID != "" && slot.ID != slotID {
			continue
		}
		if !slot.Enabled {
			continue
		}
		mode := strings.ToLower(strings.TrimSpace(slot.Options["mode"]))
		if mode == "remote_push" {
			warnings = append(warnings, fmt.Sprintf("组件 %s 为远端推送模式 (remote_push)，由工作节点 lagrangian-agent 主动上报", slot.Name))
			continue
		}
		scannedAny = true
		maxThreads := 80
		if rawMax := strings.TrimSpace(slot.Options["max_threads"]); rawMax != "" {
			if parsed, pErr := strconv.Atoi(rawMax); pErr == nil && parsed > 0 {
				maxThreads = parsed
			}
		}
		redact := !strings.EqualFold(strings.TrimSpace(slot.Options["redact_secrets"]), "false")
		opts := agentsource.ScanOptions{
			BaseDir:       strings.TrimSpace(slot.Options["base_dir"]),
			MaxThreads:    maxThreads,
			RedactSecrets: redact,
		}

		driver := strings.ToLower(strings.TrimSpace(slot.Driver))
		initSrcs = append(initSrcs, domain.WorkstationAgentSource{
			WorkstationID: localWS.ID,
			Driver:        driver,
			Name:          slot.Name,
			BaseDir:       opts.BaseDir,
			Enabled:       true,
			RedactSecrets: redact,
			MaxThreads:    maxThreads,
		})
		threads, scanErr := agentsource.ScanByDriver(ctx, driver, opts)
		if scanErr != nil {
			warnings = append(warnings, fmt.Sprintf("扫描 %s 失败: %v", slot.Name, scanErr))
			continue
		}
		allThreads = append(allThreads, threads...)
	}

	if !scannedAny && len(warnings) == 0 {
		return domain.WorkstationSyncResult{}, fmt.Errorf("%w: 尚未配置本机直连工作节点或对话源，请先在「配置与组件 → Agent 对话同步」添加工作节点", ErrValidation)
	}

	res, err := s.IngestWorkstationSync(ctx, domain.WorkstationSyncPayload{
		Workstation:    localWS,
		InitialSources: initSrcs,
		Threads:        allThreads,
	})
	if err != nil {
		return domain.WorkstationSyncResult{}, err
	}
	res.Warnings = append(warnings, res.Warnings...)
	return res, nil
}

// ListAgentThreads 按过滤条件查询已同步的 AI 对话线程列表。
func (s *Service) ListAgentThreads(ctx context.Context, filter storage.AgentThreadFilter) ([]domain.AgentThread, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListAgentThreads(ctx, filter)
}

// GetAgentThreadDetail 查询单条 AI 对话线程的完整元信息、证据项与消息记录。
func (s *Service) GetAgentThreadDetail(ctx context.Context, threadID string) (domain.AgentThreadDetail, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.AgentThreadDetail{}, err
	}
	return store.GetAgentThreadDetail(ctx, strings.TrimSpace(threadID))
}

// IgnoreAgentThread 将指定 AI 对话标记为忽略，并锁定归类状态为 ignored 以阻止自动归类再次召回。
func (s *Service) IgnoreAgentThread(ctx context.Context, threadID string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	tid := strings.TrimSpace(threadID)
	if err := store.IgnoreAgentThread(ctx, tid); err != nil {
		return err
	}
	_ = store.SetAgentThreadTriageLocked(ctx, tid, true, "ignored")
	return nil
}

// RestoreAgentThread 恢复已忽略的 AI 对话，并解锁归类状态使其重新进入待归类队列。
func (s *Service) RestoreAgentThread(ctx context.Context, threadID string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	tid := strings.TrimSpace(threadID)
	if err := store.RestoreAgentThread(ctx, tid); err != nil {
		return err
	}
	_ = store.SetAgentThreadTriageLocked(ctx, tid, false, "pending")
	return nil
}

// LinkTaskAgentThread 手动将 AI 对话关联至目标任务，锁定归类状态为 linked 并立即刷新该任务的当日规则进展草稿。
func (s *Service) LinkTaskAgentThread(ctx context.Context, taskID, threadID string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	if _, err := store.GetTask(ctx, taskID); err != nil {
		return err
	}
	if _, err := store.GetAgentThreadDetail(ctx, threadID); err != nil {
		return err
	}
	if err := store.LinkTaskAgentThread(ctx, taskID, threadID); err != nil {
		return err
	}
	_ = store.SetAgentThreadTriageLocked(ctx, threadID, true, "linked")
	s.RefreshTaskAutoProgressDraft(ctx, taskID)
	return nil
}

// UnlinkTaskAgentThread 解除任务与 AI 对话的关联，同时将对话锁定为 ignored，防止下一轮 AutoTriage 立即将其重新挂回。
func (s *Service) UnlinkTaskAgentThread(ctx context.Context, taskID, threadID string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	if err := store.UnlinkTaskAgentThread(ctx, taskID, threadID); err != nil {
		return err
	}
	_ = store.SetAgentThreadTriageLocked(ctx, threadID, true, "ignored")
	return nil
}

// liveComponentStatuses merges Phase 2 live DB components with Phase 3 live
// AgentSource, Workstation, and MCP Gateway runtime states.
func (s *Service) liveComponentStatuses(ctx context.Context) []components.Status {
	base := s.livePhase2Statuses(ctx)
	store, cfg, err := s.requireStore()
	if err != nil {
		return base
	}

	now := time.Now().UTC()
	wsList, _ := store.ListWorkstationSummaries(ctx, WorkstationOnlineThreshold)
	threadCount, _ := store.CountAgentThreads(ctx)
	llmProfiles, _ := store.ListLLMProfiles(ctx)
	botInstances, _ := store.ListBotInstances(ctx)
	outboxPending, _ := store.ListOutboxMessages(ctx, "pending", 100)
	outboxFailed, _ := store.ListOutboxMessages(ctx, "failed", 100)
	agentRunners, _ := store.ListAgentRunners(ctx)
	queuedRuns, _ := store.ListAutoRuns(ctx, "", "queued", 50)
	runningRuns, _ := store.ListAutoRuns(ctx, "", "running", 50)
	repoSources, _ := store.ListRepoSources(ctx)
	allWorkspaceRepos, _ := store.ListWorkspaceRepos(ctx, storage.WorkspaceRepoFilter{})

	onlineWS := 0
	for _, ws := range wsList {
		if ws.Online {
			onlineWS++
		}
	}

	out := make([]components.Status, 0, len(base)+len(llmProfiles)+len(botInstances))
	for _, st := range base {
		switch st.Kind {
		case components.KindMCPGateway:
			if cfg.Components.MCP.Enabled {
				perm := "只读模式"
				if cfg.Components.MCP.AllowWrite {
					perm = "读写模式"
				}
				st.Enabled = true
				st.State = components.HealthReady
				st.Driver = cfg.Components.MCP.Transport
				st.Detail = fmt.Sprintf("已激活 (%s · %s · /mcp)", cfg.Components.MCP.Transport, perm)
				st.CheckedAt = now
			} else {
				st.Enabled = false
				st.State = components.HealthDisabled
				st.Detail = "未启用 MCP 网关（可在设置中开启 Streamable HTTP 或 stdio）"
				st.CheckedAt = now
			}
		case components.KindAutoRunner:
			enabledRunners := 0
			for _, ar := range agentRunners {
				if ar.Enabled {
					enabledRunners++
				}
			}
			st.Enabled = cfg.Components.Runner.Enabled
			st.Driver = "dual_mode"
			st.CheckedAt = now
			if !cfg.Components.Runner.Enabled {
				st.State = components.HealthDisabled
				st.Detail = fmt.Sprintf("调度已停用（已注册 %d 个执行器 · 排队 %d）", len(agentRunners), len(queuedRuns))
			} else if enabledRunners == 0 {
				st.State = components.HealthPlanned
				st.Detail = fmt.Sprintf("调度已启用（并发上限 %d），尚未注册 CLI 执行器", cfg.Components.Runner.MaxConcurrent)
			} else {
				st.State = components.HealthReady
				st.Detail = fmt.Sprintf("%d 个执行器就绪 · 运行中 %d / 排队 %d（并发上限 %d）", enabledRunners, len(runningRuns), len(queuedRuns), cfg.Components.Runner.MaxConcurrent)
			}
		case components.KindWorkspaceRepo:
			st.CheckedAt = now
			if len(allWorkspaceRepos) > 0 || len(repoSources) > 0 {
				dirtyCnt := 0
				for _, r := range allWorkspaceRepos {
					if r.Dirty {
						dirtyCnt++
					}
				}
				st.Enabled = true
				st.State = components.HealthReady
				st.Detail = fmt.Sprintf("%d 个来源 · %d 个仓库（%d 有改动）", len(repoSources), len(allWorkspaceRepos), dirtyCnt)
			} else {
				st.Enabled = true
				st.State = components.HealthPlanned
				st.Detail = "尚未配置仓库来源（支持工作节点 / 服务节点 / 远端仓库）"
			}
		case components.KindAgentSource:
			if strings.HasSuffix(st.ID, ":unconfigured") {
				if len(wsList) > 0 || threadCount > 0 {
					st.Enabled = true
					st.State = components.HealthReady
					st.Driver = "workstation"
					st.Detail = fmt.Sprintf("%d 个工作节点（在线 %d）· %d 条对话索引", len(wsList), onlineWS, threadCount)
					st.CheckedAt = now
				}
			} else if st.Enabled {
				st.State = components.HealthReady
				st.Detail = fmt.Sprintf("%d 个工作节点（在线 %d）· %d 条对话索引", len(wsList), onlineWS, threadCount)
				st.CheckedAt = now
			}
		case components.KindLLMProvider:
			if len(llmProfiles) > 0 && strings.HasSuffix(st.ID, ":unconfigured") {
				enabledCount := 0
				hasErr := false
				for _, p := range llmProfiles {
					if p.Enabled {
						enabledCount++
					}
					if p.Enabled && p.LastError != "" {
						hasErr = true
					}
				}
				st.Enabled = enabledCount > 0
				st.Driver = "router"
				if enabledCount == 0 {
					st.State = components.HealthDisabled
					st.Detail = fmt.Sprintf("已配置 %d 个模型，当前全部停用", len(llmProfiles))
				} else if hasErr {
					st.State = components.HealthDegraded
					st.Detail = fmt.Sprintf("%d/%d 个模型已启用（部分实例异常）", enabledCount, len(llmProfiles))
				} else {
					st.State = components.HealthReady
					st.Detail = fmt.Sprintf("%d/%d 个模型就绪，支持场景热切换", enabledCount, len(llmProfiles))
				}
				st.CheckedAt = now
			}
		case components.KindBotChannel:
			if len(botInstances) > 0 && strings.HasSuffix(st.ID, ":unconfigured") {
				// Replace placeholder with live summary + individual bot heartbeat nodes
				enabledCount := 0
				degraded := 0
				for _, b := range botInstances {
					if b.Enabled {
						enabledCount++
					}
					if b.Enabled && (b.Status == "degraded" || b.LastError != "") {
						degraded++
					}
				}
				st.Enabled = enabledCount > 0
				st.Driver = "multi_bot"
				if enabledCount == 0 {
					st.State = components.HealthDisabled
					st.Detail = fmt.Sprintf("已配置 %d 个机器人，当前全部停用", len(botInstances))
				} else if degraded > 0 {
					st.State = components.HealthDegraded
					st.Detail = fmt.Sprintf("%d 个机器人启用（%d 异常）· Outbox 待补发 %d", enabledCount, degraded, len(outboxPending)+len(outboxFailed))
				} else {
					st.State = components.HealthReady
					st.Detail = fmt.Sprintf("%d 个机器人就绪 · Outbox 待发 %d", enabledCount, len(outboxPending)+len(outboxFailed))
				}
				st.CheckedAt = now
			}
		}
		out = append(out, st)
	}
	for _, b := range botInstances {
		state := components.HealthReady
		detail := fmt.Sprintf("%s · 职责: %s", b.Driver, strings.Join(b.Roles, ", "))
		if !b.Enabled {
			state = components.HealthDisabled
			detail = "已停用"
		} else if b.Status == "degraded" || b.LastError != "" {
			state = components.HealthDegraded
			if b.LastError != "" {
				detail = b.LastError
			}
		}
		out = append(out, components.Status{
			ID:        "bot:" + b.ID,
			Kind:      components.KindBotChannel,
			Driver:    b.Driver,
			Name:      b.Name,
			Enabled:   b.Enabled,
			State:     state,
			Detail:    detail,
			CheckedAt: now,
		})
	}
	return out
}

func defaultWorkstationSources(wsID string) []domain.WorkstationAgentSource {
	return agentsource.DefaultWorkstationSources(wsID)
}

func normalizeInitialSources(wsID string, in []domain.WorkstationAgentSource) []domain.WorkstationAgentSource {
	out := make([]domain.WorkstationAgentSource, 0, len(in))
	for _, s := range in {
		driver := strings.ToLower(strings.TrimSpace(s.Driver))
		spec, ok := agentsource.LookupDriver(driver)
		if !ok {
			continue
		}
		name := strings.TrimSpace(s.Name)
		if name == "" {
			name = spec.DisplayName
		}
		maxThreads := s.MaxThreads
		if maxThreads <= 0 {
			maxThreads = 60
		}
		out = append(out, domain.WorkstationAgentSource{
			WorkstationID: wsID,
			Driver:        driver,
			Name:          name,
			BaseDir:       strings.TrimSpace(s.BaseDir),
			Enabled:       s.Enabled,
			RedactSecrets: s.RedactSecrets,
			MaxThreads:    maxThreads,
		})
	}
	return out
}

func sanitizeNodeSlug(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else if r == ' ' {
			b.WriteRune('-')
		}
	}
	return strings.Trim(b.String(), "-._")
}

func normalizeEvidenceKind(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "summary", "decision", "command", "file_change", "artifact":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "summary"
	}
}

// --- Per-Client Independent MCP API Tokens ---

// MCPClientInput 定义创建或更新独立 MCP 客户端凭据的入参。
type MCPClientInput struct {
	Name       string `json:"name"`
	AllowWrite *bool  `json:"allow_write"`
	Enabled    *bool  `json:"enabled"`
}

// MCPAuthResult 表示 /mcp 端点鉴权结果，包含最终生效的写权限边界与调用方身份标识。
type MCPAuthResult struct {
	AllowWrite bool
	ClientID   string
	ClientName string
	IsMaster   bool
}

// ListMCPClients 返回所有已签发的独立 MCP 客户端记录（不含明文 Token）。
func (s *Service) ListMCPClients(ctx context.Context) ([]domain.MCPClient, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListMCPClients(ctx)
}

// CreateMCPClient 签发一个新的独立 MCP 客户端令牌（仅库中存 SHA-256 哈希，明文 Token 仅在本次返回一次）。
func (s *Service) CreateMCPClient(ctx context.Context, in MCPClientInput) (domain.MCPClientCreated, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.MCPClientCreated{}, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return domain.MCPClientCreated{}, fmt.Errorf("%w: MCP 客户端名称不能为空", ErrValidation)
	}
	rawToken, tokenHash, prefix, err := generateMCPClientToken()
	if err != nil {
		return domain.MCPClientCreated{}, err
	}
	allowWrite := false
	if in.AllowWrite != nil {
		allowWrite = *in.AllowWrite
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	created, err := store.CreateMCPClient(ctx, domain.MCPClient{
		Name:        name,
		TokenPrefix: prefix,
		AllowWrite:  allowWrite,
		Enabled:     enabled,
	}, tokenHash)
	if err != nil {
		return domain.MCPClientCreated{}, err
	}
	return domain.MCPClientCreated{MCPClient: created, Token: rawToken}, nil
}

// UpdateMCPClient 局部更新 MCP 客户端名称、写权限或启停状态。
func (s *Service) UpdateMCPClient(ctx context.Context, id string, in MCPClientInput) (domain.MCPClient, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.MCPClient{}, err
	}
	return store.UpdateMCPClient(ctx, strings.TrimSpace(id), func(c *domain.MCPClient) error {
		if n := strings.TrimSpace(in.Name); n != "" {
			c.Name = n
		}
		if in.AllowWrite != nil {
			c.AllowWrite = *in.AllowWrite
		}
		if in.Enabled != nil {
			c.Enabled = *in.Enabled
		}
		return nil
	})
}

// RotateMCPClientToken 为指定 MCP 客户端轮换生成新令牌，旧令牌立即失效。
func (s *Service) RotateMCPClientToken(ctx context.Context, id string) (domain.MCPClientCreated, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.MCPClientCreated{}, err
	}
	rawToken, tokenHash, prefix, err := generateMCPClientToken()
	if err != nil {
		return domain.MCPClientCreated{}, err
	}
	updated, err := store.RotateMCPClientToken(ctx, strings.TrimSpace(id), tokenHash, prefix)
	if err != nil {
		return domain.MCPClientCreated{}, err
	}
	return domain.MCPClientCreated{MCPClient: updated, Token: rawToken}, nil
}

// DeleteMCPClient 删除指定独立 MCP 客户端及其令牌哈希记录。
func (s *Service) DeleteMCPClient(ctx context.Context, id string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteMCPClient(ctx, strings.TrimSpace(id))
}

// AuthenticateMCPToken 校验访问 /mcp 端点的 Bearer Token：
// 1. 优先按 SHA-256 哈希匹配独立 MCP 客户端令牌（"lgm_..."），生效写权限取客户端权限与全局开关交集；
// 2. 任何无效或已停用的 "lgm_" 令牌即便在免鉴权 standalone 模式下也必须直接拒绝，防止降级绕过客户端权限隔离；
// 3. 其余令牌回退校验主 API Token。
func (s *Service) AuthenticateMCPToken(ctx context.Context, rawToken string) (MCPAuthResult, bool) {
	cfg := s.Config()
	token := strings.TrimSpace(rawToken)
	if token != "" {
		if store, _, err := s.requireStore(); err == nil {
			hash := sha256Hex(token)
			if client, err := store.FindMCPClientByTokenHash(ctx, hash); err == nil {
				if !client.Enabled {
					return MCPAuthResult{}, false
				}
				_ = store.TouchMCPClientLastUsed(ctx, client.ID, time.Now().UTC())
				return MCPAuthResult{
					AllowWrite: cfg.Components.MCP.AllowWrite && client.AllowWrite,
					ClientID:   client.ID,
					ClientName: client.Name,
					IsMaster:   false,
				}, true
			}
		}
		// 显式携带 lgm_ 前缀的独立客户端令牌若未命中库记录，必须立即拒绝，禁止回退到 standalone 匿名放行。
		if strings.HasPrefix(token, "lgm_") {
			return MCPAuthResult{}, false
		}
	}
	if s.VerifyToken(token) {
		return MCPAuthResult{
			AllowWrite: cfg.Components.MCP.AllowWrite,
			IsMaster:   true,
		}, true
	}
	return MCPAuthResult{}, false
}

func generateMCPClientToken() (rawToken, tokenHash, prefix string, err error) {
	buf := make([]byte, 24)
	if _, err = rand.Read(buf); err != nil {
		return "", "", "", err
	}
	rawToken = "lgm_" + hex.EncodeToString(buf)
	tokenHash = sha256Hex(rawToken)
	prefix = rawToken[:12] + "..."
	return rawToken, tokenHash, prefix, nil
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
