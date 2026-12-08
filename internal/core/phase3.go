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
	"github.com/lagrangian-dev/lagrangian/internal/components/agentsource/antigravity"
	"github.com/lagrangian-dev/lagrangian/internal/components/agentsource/codex"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

const WorkstationOnlineThreshold = 15 * time.Minute

type CreateWorkstationInput struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Mode string `json:"mode"` // "local_direct" | "remote_push"
}

type WorkstationSourceInput struct {
	Driver        string  `json:"driver"`
	Name          string  `json:"name"`
	BaseDir       *string `json:"base_dir"`
	Enabled       *bool   `json:"enabled"`
	RedactSecrets *bool   `json:"redact_secrets"`
	MaxThreads    *int    `json:"max_threads"`
}

func (s *Service) ListWorkstationSummaries(ctx context.Context) ([]domain.WorkstationSummary, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListWorkstationSummaries(ctx, WorkstationOnlineThreshold)
}

// CreateWorkstation registers a local_direct workstation or pre-registers a
// remote_push workstation node before lagrangian-agent connects.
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

func (s *Service) DeleteWorkstation(ctx context.Context, id string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteWorkstation(ctx, strings.TrimSpace(id))
}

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
	if driver != "codex" && driver != "antigravity" {
		return domain.WorkstationAgentSource{}, fmt.Errorf("%w: 不支持的对话源驱动 %q（仅支持 codex / antigravity）", ErrValidation, in.Driver)
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		if driver == "codex" {
			name = "Codex"
		} else {
			name = "Antigravity"
		}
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

func (s *Service) UpdateWorkstationSource(ctx context.Context, workstationID, sourceID string, in WorkstationSourceInput) (domain.WorkstationAgentSource, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.WorkstationAgentSource{}, err
	}
	return store.UpdateWorkstationSource(ctx, strings.TrimSpace(workstationID), strings.TrimSpace(sourceID), func(src *domain.WorkstationAgentSource) error {
		if d := strings.ToLower(strings.TrimSpace(in.Driver)); d != "" {
			if d != "codex" && d != "antigravity" {
				return fmt.Errorf("%w: 不支持的对话源驱动 %q", ErrValidation, d)
			}
			src.Driver = d
		}
		if n := strings.TrimSpace(in.Name); n != "" {
			src.Name = n
		}
		// Only update base_dir when explicitly present in JSON payload;
		// passing "" clears it back to OS default, omitting preserves existing value.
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

func (s *Service) DeleteWorkstationSource(ctx context.Context, workstationID, sourceID string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteWorkstationSource(ctx, strings.TrimSpace(workstationID), strings.TrimSpace(sourceID))
}

// IngestWorkstationSync registers or heartbeats a workstation node, enforces
// server-authoritative per-workstation sources (initializing from agent CLI
// flags/defaults only on first registration or explicit override_sources),
// persists redacted Agent threads/evidence, and reconciles pushed Git commits.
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

	// Server-authoritative source reconciliation:
	// - First connect (0 saved sources) OR explicit OverrideSources -> seed from InitialSources (or defaults).
	// - Subsequent syncs/restarts -> keep server's saved sources untouched!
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
		if src != "codex" && src != "antigravity" {
			res.Warnings = append(res.Warnings, fmt.Sprintf("跳过不支持的 Agent 来源: %q", pt.Source))
			continue
		}
		extID := strings.TrimSpace(pt.ExternalID)
		if extID == "" {
			res.Warnings = append(res.Warnings, "跳过缺少 external_id 的对话记录")
			continue
		}
		if isSubagentNoiseThread(src, pt) {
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

	return res, nil
}

// SyncLocalWorkstation scans the enabled workstation_agent_sources of a specific
// local_direct WorkstationNode on the current host. When filterDrivers is
// non-empty (e.g. "codex" or "antigravity"), only matching drivers are scanned.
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
		switch src.Driver {
		case "codex":
			threads, scanErr := codex.ScanThreads(ctx, opts)
			if scanErr != nil {
				warnings = append(warnings, fmt.Sprintf("扫描 %s 失败: %v", src.Name, scanErr))
				continue
			}
			allThreads = append(allThreads, threads...)
		case "antigravity":
			threads, scanErr := antigravity.ScanThreads(ctx, opts)
			if scanErr != nil {
				warnings = append(warnings, fmt.Sprintf("扫描 %s 失败: %v", src.Name, scanErr))
				continue
			}
			allThreads = append(allThreads, threads...)
		}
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

// SyncLocalAgents scans local_direct workstation nodes (new per-node model) or
// falls back to legacy config.yaml agent_sources for backward compatibility.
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
		switch driver {
		case "codex":
			threads, scanErr := codex.ScanThreads(ctx, opts)
			if scanErr != nil {
				warnings = append(warnings, fmt.Sprintf("扫描 %s 失败: %v", slot.Name, scanErr))
				continue
			}
			allThreads = append(allThreads, threads...)
		case "antigravity":
			threads, scanErr := antigravity.ScanThreads(ctx, opts)
			if scanErr != nil {
				warnings = append(warnings, fmt.Sprintf("扫描 %s 失败: %v", slot.Name, scanErr))
				continue
			}
			allThreads = append(allThreads, threads...)
		default:
			warnings = append(warnings, fmt.Sprintf("不支持的 AgentSource 驱动: %s", slot.Driver))
		}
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

func (s *Service) ListAgentThreads(ctx context.Context, filter storage.AgentThreadFilter) ([]domain.AgentThread, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListAgentThreads(ctx, filter)
}

func (s *Service) GetAgentThreadDetail(ctx context.Context, threadID string) (domain.AgentThreadDetail, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.AgentThreadDetail{}, err
	}
	return store.GetAgentThreadDetail(ctx, strings.TrimSpace(threadID))
}

func (s *Service) IgnoreAgentThread(ctx context.Context, threadID string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.IgnoreAgentThread(ctx, strings.TrimSpace(threadID))
}

func (s *Service) RestoreAgentThread(ctx context.Context, threadID string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.RestoreAgentThread(ctx, strings.TrimSpace(threadID))
}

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
	s.RefreshTaskAutoProgressDraft(ctx, taskID)
	return nil
}

func (s *Service) UnlinkTaskAgentThread(ctx context.Context, taskID, threadID string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.UnlinkTaskAgentThread(ctx, taskID, threadID)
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
	return []domain.WorkstationAgentSource{
		{
			WorkstationID: wsID,
			Driver:        "codex",
			Name:          "Codex",
			BaseDir:       "",
			Enabled:       true,
			RedactSecrets: false,
			MaxThreads:    60,
		},
		{
			WorkstationID: wsID,
			Driver:        "antigravity",
			Name:          "Antigravity",
			BaseDir:       "",
			Enabled:       true,
			RedactSecrets: false,
			MaxThreads:    60,
		},
	}
}

func normalizeInitialSources(wsID string, in []domain.WorkstationAgentSource) []domain.WorkstationAgentSource {
	out := make([]domain.WorkstationAgentSource, 0, len(in))
	for _, s := range in {
		driver := strings.ToLower(strings.TrimSpace(s.Driver))
		if driver != "codex" && driver != "antigravity" {
			continue
		}
		name := strings.TrimSpace(s.Name)
		if name == "" {
			if driver == "codex" {
				name = "Codex"
			} else {
				name = "Antigravity"
			}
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

type MCPClientInput struct {
	Name       string `json:"name"`
	AllowWrite *bool  `json:"allow_write"`
	Enabled    *bool  `json:"enabled"`
}

type MCPAuthResult struct {
	AllowWrite bool
	ClientID   string
	ClientName string
	IsMaster   bool
}

func (s *Service) ListMCPClients(ctx context.Context) ([]domain.MCPClient, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListMCPClients(ctx)
}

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

func (s *Service) DeleteMCPClient(ctx context.Context, id string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteMCPClient(ctx, strings.TrimSpace(id))
}

// AuthenticateMCPToken validates a Bearer token presented to /mcp.
// Independent MCP client tokens ("lgm_...") take precedence, enforcing per-client
// enablement and write scopes (bounded by global components.mcp.allow_write).
// Unknown or disabled client tokens are rejected even in standalone mode.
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

func isSubagentNoiseThread(src string, pt domain.PushedAgentThread) bool {
	if src != "antigravity" {
		return false
	}
	title := strings.TrimSpace(pt.Title)
	if title != "工具执行" && !strings.HasPrefix(title, "Antigravity 会话 ") {
		return false
	}
	if strings.Contains(pt.Summary, "诉求:") {
		return false
	}
	for _, m := range pt.Messages {
		if strings.EqualFold(strings.TrimSpace(m.Role), "user") && strings.TrimSpace(m.Content) != "" {
			return false
		}
	}
	return true
}
