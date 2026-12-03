package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lagrangian-dev/lagrangian/internal/components/codehost/gitlab"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/gitops"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

type RepoSourceInput struct {
	Name             string   `json:"name"`
	Mode             string   `json:"mode"` // "workstation" | "server_local" | "remote_host"
	WorkstationID    string   `json:"workstation_id"`
	ConnectionID     string   `json:"connection_id"`
	Roots            []string `json:"roots"`
	MaxDepth         int      `json:"max_depth"`
	ExcludeNames     []string `json:"exclude_names"`
	SearchFilter     string   `json:"search_filter"`
	SelectedProjects []string `json:"selected_projects"`
	Enabled          *bool    `json:"enabled"`
}

type SyncRepoSourceResult struct {
	Source       domain.RepoSource `json:"source"`
	SyncedCount  int               `json:"synced_count"`
	DirtyCount   int               `json:"dirty_count"`
	DeferredNote string            `json:"deferred_note,omitempty"`
}

func normalizeRepoSourceMode(raw string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(raw))
	switch m {
	case "workstation", "server_local", "remote_host":
		return m, nil
	default:
		return "", fmt.Errorf("%w: 不支持的仓库来源模式 %q（仅支持 workstation / server_local / remote_host）", ErrValidation, raw)
	}
}

func cleanStringList(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, s := range in {
		t := strings.TrimSpace(s)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

func (s *Service) ListRepoSources(ctx context.Context) ([]domain.RepoSource, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListRepoSources(ctx)
}

func (s *Service) CreateRepoSource(ctx context.Context, in RepoSourceInput) (domain.RepoSource, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.RepoSource{}, err
	}
	mode, err := normalizeRepoSourceMode(in.Mode)
	if err != nil {
		return domain.RepoSource{}, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return domain.RepoSource{}, fmt.Errorf("%w: 来源名称不能为空", ErrValidation)
	}
	roots := cleanStringList(in.Roots)
	selected := cleanStringList(in.SelectedProjects)
	excludes := cleanStringList(in.ExcludeNames)
	if len(excludes) == 0 {
		excludes = storage.DefaultWorkspaceExcludes()
	}
	maxDepth := in.MaxDepth
	if maxDepth <= 0 {
		maxDepth = 5
	}
	wsID := strings.TrimSpace(in.WorkstationID)
	connID := strings.TrimSpace(in.ConnectionID)

	switch mode {
	case "workstation":
		if wsID == "" {
			return domain.RepoSource{}, fmt.Errorf("%w: 工作节点模式必须指定目标工作节点", ErrValidation)
		}
		if len(roots) == 0 {
			return domain.RepoSource{}, fmt.Errorf("%w: 请至少填写一个工作区扫描根目录", ErrValidation)
		}
	case "server_local":
		if len(roots) == 0 {
			return domain.RepoSource{}, fmt.Errorf("%w: 请至少填写一个服务节点本机扫描目录", ErrValidation)
		}
		if wsID == "" {
			hostname, _ := os.Hostname()
			if strings.TrimSpace(hostname) == "" {
				hostname = "server"
			}
			wsID = "local:" + sanitizeNodeSlug(hostname)
		}
	case "remote_host":
		if connID == "" {
			return domain.RepoSource{}, fmt.Errorf("%w: 远端仓库模式必须选择一个 GitLab / GitHub 连接实例", ErrValidation)
		}
		conn, gerr := store.GetConnection(ctx, connID)
		if gerr != nil {
			return domain.RepoSource{}, gerr
		}
		if conn.Kind != "code_host" {
			return domain.RepoSource{}, fmt.Errorf("%w: 所选连接不是代码托管实例", ErrValidation)
		}
		wsID = "remote:" + conn.ID
	}

	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}

	created, err := store.CreateRepoSource(ctx, domain.RepoSource{
		ID:               "rsrc-" + uuid.NewString()[:8],
		Name:             name,
		Mode:             mode,
		WorkstationID:    wsID,
		ConnectionID:     connID,
		Roots:            roots,
		MaxDepth:         maxDepth,
		ExcludeNames:     excludes,
		SearchFilter:     strings.TrimSpace(in.SearchFilter),
		SelectedProjects: selected,
		Enabled:          enabled,
	})
	if err != nil {
		return domain.RepoSource{}, err
	}

	// Keep workstation_workspace_configs in sync for lagrangian-agent
	if mode == "workstation" {
		if _, getErr := store.GetWorkstation(ctx, wsID); errors.Is(getErr, storage.ErrNotFound) {
			now := time.Now().UTC()
			_ = store.UpsertWorkstation(ctx, domain.WorkstationNode{
				ID:        wsID,
				Name:      name,
				Mode:      "remote_push",
				CreatedAt: now,
			})
		}
		_, _ = store.SaveWorkstationWorkspaceConfig(ctx, domain.WorkstationWorkspaceConfig{
			WorkstationID: wsID,
			Roots:         roots,
			MaxDepth:      maxDepth,
			ExcludeNames:  excludes,
		})
	}
	return created, nil
}

func (s *Service) UpdateRepoSource(ctx context.Context, id string, in RepoSourceInput) (domain.RepoSource, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.RepoSource{}, err
	}
	existing, err := store.GetRepoSource(ctx, id)
	if err != nil {
		return domain.RepoSource{}, err
	}
	mode := existing.Mode
	if strings.TrimSpace(in.Mode) != "" {
		mode, err = normalizeRepoSourceMode(in.Mode)
		if err != nil {
			return domain.RepoSource{}, err
		}
	}
	if n := strings.TrimSpace(in.Name); n != "" {
		existing.Name = n
	}
	existing.Mode = mode
	if in.WorkstationID != "" {
		existing.WorkstationID = strings.TrimSpace(in.WorkstationID)
	}
	if in.ConnectionID != "" {
		existing.ConnectionID = strings.TrimSpace(in.ConnectionID)
	}
	if in.Roots != nil {
		existing.Roots = cleanStringList(in.Roots)
	}
	if in.MaxDepth > 0 {
		existing.MaxDepth = in.MaxDepth
	}
	if in.ExcludeNames != nil && len(in.ExcludeNames) > 0 {
		existing.ExcludeNames = cleanStringList(in.ExcludeNames)
	}
	existing.SearchFilter = strings.TrimSpace(in.SearchFilter)
	if in.SelectedProjects != nil {
		existing.SelectedProjects = cleanStringList(in.SelectedProjects)
	}
	if in.Enabled != nil {
		existing.Enabled = *in.Enabled
	}
	if mode == "remote_host" && existing.ConnectionID != "" {
		existing.WorkstationID = "remote:" + existing.ConnectionID
	}

	updated, err := store.UpdateRepoSource(ctx, existing)
	if err != nil {
		return domain.RepoSource{}, err
	}
	if updated.Mode == "workstation" && updated.WorkstationID != "" {
		if _, getErr := store.GetWorkstation(ctx, updated.WorkstationID); errors.Is(getErr, storage.ErrNotFound) {
			now := time.Now().UTC()
			_ = store.UpsertWorkstation(ctx, domain.WorkstationNode{
				ID:        updated.WorkstationID,
				Name:      updated.Name,
				Mode:      "remote_push",
				CreatedAt: now,
			})
		}
		_, _ = store.SaveWorkstationWorkspaceConfig(ctx, domain.WorkstationWorkspaceConfig{
			WorkstationID: updated.WorkstationID,
			Roots:         updated.Roots,
			MaxDepth:      updated.MaxDepth,
			ExcludeNames:  updated.ExcludeNames,
		})
	}
	return updated, nil
}

func (s *Service) DeleteRepoSource(ctx context.Context, id string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteRepoSource(ctx, id)
}

// SyncRepoSource triggers synchronization according to the source's mode:
//   - server_local: scans local host directories immediately
//   - workstation:  syncs config to workstation_workspace_configs (picked up by lagrangian-agent)
//   - remote_host:  queries GitLab/GitHub projects & branches via API and updates workspace_repos
func (s *Service) SyncRepoSource(ctx context.Context, id string) (SyncRepoSourceResult, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return SyncRepoSourceResult{}, err
	}
	src, err := store.GetRepoSource(ctx, id)
	if err != nil {
		return SyncRepoSourceResult{}, err
	}

	switch src.Mode {
	case "server_local":
		wsID := src.WorkstationID
		hostname, _ := os.Hostname()
		if strings.TrimSpace(hostname) == "" {
			hostname = "server"
		}
		if wsID == "" {
			wsID = "local:" + sanitizeNodeSlug(hostname)
		}
		now := time.Now().UTC()
		if _, gerr := store.GetWorkstation(ctx, wsID); errors.Is(gerr, storage.ErrNotFound) {
			_ = store.UpsertWorkstation(ctx, domain.WorkstationNode{
				ID:              wsID,
				Name:            hostname + " (服务节点)",
				Mode:            "local_direct",
				OS:              runtime.GOOS,
				Arch:            runtime.GOARCH,
				AgentVersion:    "local-direct",
				LastHeartbeatAt: now,
				CreatedAt:       now,
			})
		}
		scanned := gitops.ScanWorkspace(ctx, wsID, src.Roots, src.MaxDepth, src.ExcludeNames)
		dirty := 0
		for i := range scanned {
			scanned[i].SourceMode = "server_local"
			scanned[i].SourceID = src.ID
			if scanned[i].Dirty {
				dirty++
			}
		}
		n, rerr := store.ReplaceSourceRepos(ctx, src.ID, scanned)
		if rerr != nil {
			_ = store.MarkRepoSourceSynced(ctx, src.ID, rerr.Error())
			return SyncRepoSourceResult{}, rerr
		}
		_ = store.MarkRepoSourceSynced(ctx, src.ID, "")
		updated, _ := store.GetRepoSource(ctx, src.ID)
		return SyncRepoSourceResult{
			Source:      updated,
			SyncedCount: n,
			DirtyCount:  dirty,
		}, nil

	case "workstation":
		if _, werr := store.SaveWorkstationWorkspaceConfig(ctx, domain.WorkstationWorkspaceConfig{
			WorkstationID: src.WorkstationID,
			Roots:         src.Roots,
			MaxDepth:      src.MaxDepth,
			ExcludeNames:  src.ExcludeNames,
		}); werr != nil {
			return SyncRepoSourceResult{}, werr
		}
		_ = store.MarkRepoSourceSynced(ctx, src.ID, "")
		updated, _ := store.GetRepoSource(ctx, src.ID)
		return SyncRepoSourceResult{
			Source:       updated,
			SyncedCount:  updated.RepoCount,
			DeferredNote: "已下发至工作节点配置，该节点运行 lagrangian-agent 同步时将自动扫描并上报仓库状态。",
		}, nil

	case "remote_host":
		repos, syncErr := s.fetchRemoteHostSourceRepos(ctx, src)
		if syncErr != nil {
			_ = store.MarkRepoSourceSynced(ctx, src.ID, syncErr.Error())
			return SyncRepoSourceResult{}, syncErr
		}
		n, rerr := store.ReplaceSourceRepos(ctx, src.ID, repos)
		if rerr != nil {
			_ = store.MarkRepoSourceSynced(ctx, src.ID, rerr.Error())
			return SyncRepoSourceResult{}, rerr
		}
		_ = store.MarkRepoSourceSynced(ctx, src.ID, "")
		updated, _ := store.GetRepoSource(ctx, src.ID)
		return SyncRepoSourceResult{
			Source:      updated,
			SyncedCount: n,
		}, nil

	default:
		return SyncRepoSourceResult{}, fmt.Errorf("%w: 未知模式 %q", ErrValidation, src.Mode)
	}
}

func (s *Service) fetchRemoteHostSourceRepos(ctx context.Context, src domain.RepoSource) ([]domain.WorkspaceRepo, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	conn, err := store.GetConnection(ctx, src.ConnectionID)
	if err != nil {
		return nil, err
	}
	if !conn.Enabled {
		return nil, fmt.Errorf("%w: 代码托管连接 %s 已停用", ErrValidation, conn.Name)
	}

	branchLimit, branchSort := resolveCodeHostBranchPolicy(conn)

	type remoteProj struct {
		Name          string
		FullPath      string
		DefaultBranch string
		WebURL        string
	}
	var targets []remoteProj

	switch conn.Driver {
	case "gitlab":
		client, err := s.buildGitLabClient(ctx, conn)
		if err != nil {
			return nil, err
		}
		if len(src.SelectedProjects) > 0 {
			// Also pull metadata via ListProjects if possible; fallback to direct path
			byPath := map[string]remoteProj{}
			if projs, perr := client.ListProjects(ctx, src.SearchFilter, 100); perr == nil {
				for _, p := range projs {
					byPath[strings.ToLower(p.PathWithNamespace)] = remoteProj{
						Name:          p.Name,
						FullPath:      p.PathWithNamespace,
						DefaultBranch: p.DefaultBranch,
						WebURL:        p.WebURL,
					}
				}
			}
			for _, sp := range src.SelectedProjects {
				if hit, ok := byPath[strings.ToLower(sp)]; ok {
					targets = append(targets, hit)
				} else {
					targets = append(targets, remoteProj{
						Name:     filepath.Base(sp),
						FullPath: sp,
						WebURL:   strings.TrimRight(conn.BaseURL, "/") + "/" + strings.TrimLeft(sp, "/"),
					})
				}
			}
		} else {
			projs, err := client.ListProjects(ctx, src.SearchFilter, 30)
			if err != nil {
				return nil, err
			}
			for _, p := range projs {
				targets = append(targets, remoteProj{
					Name:          p.Name,
					FullPath:      p.PathWithNamespace,
					DefaultBranch: p.DefaultBranch,
					WebURL:        p.WebURL,
				})
			}
		}

		now := time.Now().UTC()
		results := make([]domain.WorkspaceRepo, len(targets))
		sem := make(chan struct{}, 6)
		var wg sync.WaitGroup
		for i, tp := range targets {
			wg.Add(1)
			go func(idx int, proj remoteProj) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				wr := domain.WorkspaceRepo{
					SourceMode:     "remote_host",
					SourceID:       src.ID,
					ConnectionID:   conn.ID,
					WebURL:         proj.WebURL,
					WorkstationID:  "remote:" + conn.ID,
					Name:           proj.Name,
					RelPath:        proj.FullPath,
					RepoPath:       proj.FullPath,
					Branch:         proj.DefaultBranch,
					RemoteURL:      proj.WebURL,
					LocalBranches:  []string{},
					RemoteBranches: []string{},
					SyncedAt:       now,
					UpdatedAt:      now,
				}
				branches, berr := client.QueryBranches(ctx, proj.FullPath, gitlab.BranchQueryOptions{
					Limit: branchLimit,
					Sort:  branchSort,
				})
				if berr != nil {
					wr.Error = berr.Error()
				} else {
					names := make([]string, 0, len(branches))
					for _, b := range branches {
						names = append(names, b.Name)
						if b.Default || (wr.Branch == "" && len(names) == 1) || b.Name == wr.Branch {
							wr.Branch = b.Name
							wr.LastCommitSHA = b.CommitSHA
							wr.LastCommitDate = b.CommitDate
							wr.LastCommitSubject = b.CommitSubject
						}
					}
					if branchSort == "name_asc" {
						sort.Strings(names)
					}
					wr.RemoteBranches = names
				}
				results[idx] = wr
			}(i, tp)
		}
		wg.Wait()
		return results, nil

	case "github":
		client := s.buildGitHubClient(conn)
		if len(src.SelectedProjects) > 0 {
			byPath := map[string]remoteProj{}
			if projs, perr := client.ListProjects(ctx, src.SearchFilter, 100); perr == nil {
				for _, p := range projs {
					byPath[strings.ToLower(p.PathWithNamespace)] = remoteProj{
						Name:          p.Name,
						FullPath:      p.PathWithNamespace,
						DefaultBranch: p.DefaultBranch,
						WebURL:        p.WebURL,
					}
				}
			}
			for _, sp := range src.SelectedProjects {
				if hit, ok := byPath[strings.ToLower(sp)]; ok {
					targets = append(targets, hit)
				} else {
					targets = append(targets, remoteProj{
						Name:     filepath.Base(sp),
						FullPath: sp,
						WebURL:   "https://github.com/" + strings.TrimLeft(sp, "/"),
					})
				}
			}
		} else {
			projs, err := client.ListProjects(ctx, src.SearchFilter, 30)
			if err != nil {
				return nil, err
			}
			for _, p := range projs {
				targets = append(targets, remoteProj{
					Name:          p.Name,
					FullPath:      p.PathWithNamespace,
					DefaultBranch: p.DefaultBranch,
					WebURL:        p.WebURL,
				})
			}
		}

		now := time.Now().UTC()
		results := make([]domain.WorkspaceRepo, len(targets))
		sem := make(chan struct{}, 6)
		var wg sync.WaitGroup
		for i, tp := range targets {
			wg.Add(1)
			go func(idx int, proj remoteProj) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				wr := domain.WorkspaceRepo{
					SourceMode:     "remote_host",
					SourceID:       src.ID,
					ConnectionID:   conn.ID,
					WebURL:         proj.WebURL,
					WorkstationID:  "remote:" + conn.ID,
					Name:           proj.Name,
					RelPath:        proj.FullPath,
					RepoPath:       proj.FullPath,
					Branch:         proj.DefaultBranch,
					RemoteURL:      proj.WebURL,
					LocalBranches:  []string{},
					RemoteBranches: []string{},
					SyncedAt:       now,
					UpdatedAt:      now,
				}
				branches, berr := client.QueryBranches(ctx, proj.FullPath, "", branchSort, branchLimit)
				if berr != nil {
					wr.Error = berr.Error()
				} else {
					names := make([]string, 0, len(branches))
					for _, b := range branches {
						names = append(names, b.Name)
						if b.Name == wr.Branch || (wr.Branch == "" && len(names) == 1) {
							wr.Branch = b.Name
							wr.LastCommitSHA = b.CommitSHA
						}
					}
					if branchSort == "name_asc" {
						sort.Strings(names)
					}
					wr.RemoteBranches = names
				}
				results[idx] = wr
			}(i, tp)
		}
		wg.Wait()
		return results, nil

	default:
		return nil, fmt.Errorf("%w: 暂不支持的代码托管驱动 %q", ErrValidation, conn.Driver)
	}
}

func (s *Service) executeRemoteHostBranchAction(ctx context.Context, wr domain.WorkspaceRepo, job domain.BranchActionJob) (string, domain.WorkspaceRepo, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return "", wr, err
	}
	connID := strings.TrimSpace(wr.ConnectionID)
	if connID == "" && strings.HasPrefix(wr.WorkstationID, "remote:") {
		connID = strings.TrimPrefix(wr.WorkstationID, "remote:")
	}
	conn, err := store.GetConnection(ctx, connID)
	if err != nil {
		return "", wr, err
	}

	branchLimit, branchSort := resolveCodeHostBranchPolicy(conn)
	now := time.Now().UTC()
	switch conn.Driver {
	case "gitlab":
		client, err := s.buildGitLabClient(ctx, conn)
		if err != nil {
			return "", wr, err
		}
		var outMsg string
		if job.Operation == "create_branch" {
			created, err := client.CreateBranch(ctx, wr.RepoPath, job.Params.TargetBranch, job.Params.BaseRef)
			if err != nil {
				return "", wr, err
			}
			outMsg = fmt.Sprintf("GitLab 远端分支已创建：%s (SHA %s)", created.Name, truncateRunes(created.CommitSHA, 8))
		}
		branches, berr := client.QueryBranches(ctx, wr.RepoPath, gitlab.BranchQueryOptions{
			Limit: branchLimit,
			Sort:  branchSort,
		})
		if berr != nil {
			return outMsg, wr, berr
		}
		names := make([]string, 0, len(branches))
		for _, b := range branches {
			names = append(names, b.Name)
			if b.Default || b.Name == wr.Branch {
				wr.LastCommitSHA = b.CommitSHA
				wr.LastCommitDate = b.CommitDate
				wr.LastCommitSubject = b.CommitSubject
			}
		}
		if branchSort == "name_asc" {
			sort.Strings(names)
		}
		wr.RemoteBranches = names
		wr.SyncedAt = now
		wr.UpdatedAt = now
		if outMsg == "" {
			sortDesc := "按更新时间倒序"
			if branchSort == "name_asc" {
				sortDesc = "按字母升序"
			}
			outMsg = fmt.Sprintf("已通过 GitLab API 刷新 %s，共 %d 条远端分支（%s，上限 %d）。", wr.RepoPath, len(names), sortDesc, branchLimit)
		}
		return outMsg, wr, nil

	case "github":
		client := s.buildGitHubClient(conn)
		var outMsg string
		if job.Operation == "create_branch" {
			created, err := client.CreateBranch(ctx, wr.RepoPath, job.Params.TargetBranch, job.Params.BaseRef)
			if err != nil {
				return "", wr, err
			}
			outMsg = fmt.Sprintf("GitHub 远端分支已创建：%s (SHA %s)", created.Name, truncateRunes(created.CommitSHA, 8))
		}
		branches, berr := client.QueryBranches(ctx, wr.RepoPath, "", branchSort, branchLimit)
		if berr != nil {
			return outMsg, wr, berr
		}
		names := make([]string, 0, len(branches))
		for _, b := range branches {
			names = append(names, b.Name)
			if b.Name == wr.Branch {
				wr.LastCommitSHA = b.CommitSHA
			}
		}
		if branchSort == "name_asc" {
			sort.Strings(names)
		}
		wr.RemoteBranches = names
		wr.SyncedAt = now
		wr.UpdatedAt = now
		if outMsg == "" {
			outMsg = fmt.Sprintf("已通过 GitHub API 刷新 %s，共 %d 条远端分支（上限 %d）。", wr.RepoPath, len(names), branchLimit)
		}
		return outMsg, wr, nil

	default:
		return "", wr, fmt.Errorf("不支持的远端驱动: %s", conn.Driver)
	}
}

func resolveCodeHostBranchPolicy(conn domain.IntegrationConnection) (limit int, sortMode string) {
	limit = 100
	if raw := strings.TrimSpace(conn.Options["branch_limit"]); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	if limit < 10 {
		limit = 10
	}
	if limit > 1000 {
		limit = 1000
	}
	sortMode = strings.ToLower(strings.TrimSpace(conn.Options["branch_sort"]))
	if sortMode != "name_asc" {
		sortMode = "updated_desc"
	}
	return limit, sortMode
}
