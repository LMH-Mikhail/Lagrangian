// 本文件管理多模式代码仓库来源（workstation / server_local / remote_host）的 CRUD、
// 仓库目录同步以及远端 CodeHost 分支刷新/创建动作。
// 关键不变量：workstation 模式增改会自动同步 workstation_workspace_configs 供远端 lagrangian-agent 消费；
// 远端仓库同步绝不将任意近期活跃特性分支误判为仓库默认主分支。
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
	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/gitops"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

// RepoSourceInput 定义创建或更新代码仓库来源的配置参数。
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

// SyncRepoSourceResult 封装单次仓库来源同步后的来源元数据、同步仓库数、脏仓库数及异步下发提示。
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

// ListRepoSources 返回所有已配置的代码仓库来源列表。
func (s *Service) ListRepoSources(ctx context.Context) ([]domain.RepoSource, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListRepoSources(ctx)
}

// CreateRepoSource 按模式校验必填项并创建代码仓库来源；
// workstation 模式会同步预注册缺失工作站并写入 workstation_workspace_configs，确保代理拉取即生效。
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
			return domain.RepoSource{}, fmt.Errorf("%w: 远端仓库模式必须选择一个代码托管连接实例", ErrValidation)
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

	// 同步写入 workstation_workspace_configs，使远端 lagrangian-agent 在下次心跳即可拉取最新扫描目录。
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

// UpdateRepoSource 局部更新仓库来源配置，并在 workstation 模式下同步刷新对应工作站的扫描目录配置。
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

// DeleteRepoSource 删除指定的仓库来源配置及其关联来源仓库记录。
func (s *Service) DeleteRepoSource(ctx context.Context, id string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteRepoSource(ctx, id)
}

// SyncRepoSource 按仓库来源模式触发同步：
//   - server_local：立即扫描服务端宿主机目录并替换该来源的仓库快照；
//   - workstation：下发扫描配置至 workstation_workspace_configs，由目标工作站 lagrangian-agent 异步上报；
//   - remote_host：通过 CodeHost API 并发拉取项目与分支清单并刷新 workspace_repos。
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

	client, err := s.openCodeHost(ctx, conn)
	if err != nil {
		return nil, err
	}
	spec, _ := components.GetCodeHostDriver(conn.Driver)

	type remoteProj struct {
		Name          string
		FullPath      string
		DefaultBranch string
		WebURL        string
	}
	fallbackWebURL := func(slug string) string {
		if spec.ProjectWebURL != nil {
			if u := strings.TrimSpace(spec.ProjectWebURL(conn.BaseURL, slug)); u != "" {
				return u
			}
		}
		return strings.TrimRight(conn.BaseURL, "/") + "/" + strings.TrimLeft(slug, "/")
	}

	var targets []remoteProj
	if len(src.SelectedProjects) > 0 {
		// Also pull metadata via ListProjects if possible; fallback to direct path
		byPath := map[string]remoteProj{}
		if projs, perr := client.ListProjects(ctx, src.SearchFilter, 500); perr == nil {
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
				continue
			}
			// 若前 500 条全局项目列表中未包含用户显式勾选的项目，按末级仓名二次定向检索以补齐默认分支与 WebURL。
			matched := false
			if base := strings.TrimSpace(filepath.Base(sp)); base != "" {
				if subProjs, serr := client.ListProjects(ctx, base, 50); serr == nil {
					for _, p := range subProjs {
						if strings.EqualFold(p.PathWithNamespace, sp) {
							targets = append(targets, remoteProj{
								Name:          p.Name,
								FullPath:      p.PathWithNamespace,
								DefaultBranch: p.DefaultBranch,
								WebURL:        p.WebURL,
							})
							matched = true
							break
						}
					}
				}
			}
			if !matched {
				targets = append(targets, remoteProj{
					Name:     filepath.Base(sp),
					FullPath: sp,
					WebURL:   fallbackWebURL(sp),
				})
			}
		}
	} else {
		projs, err := client.ListProjects(ctx, src.SearchFilter, 500)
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
			branches, berr := client.QueryBranches(ctx, proj.FullPath, components.BranchQueryOptions{
				Limit: branchLimit,
				Sort:  branchSort,
			})
			if berr != nil {
				wr.Error = berr.Error()
			} else {
				names := make([]string, 0, len(branches))
				applyBranchCommit := func(b components.CodeHostBranch) {
					wr.LastCommitSHA = b.CommitSHA
					if b.CommitDate != "" {
						wr.LastCommitDate = b.CommitDate
					}
					if b.CommitSubject != "" {
						wr.LastCommitSubject = b.CommitSubject
					}
				}
				for _, b := range branches {
					names = append(names, b.Name)
					if b.Default {
						wr.Branch = b.Name
						applyBranchCommit(b)
					} else if wr.Branch != "" && b.Name == wr.Branch {
						applyBranchCommit(b)
					}
				}
				// 绝不将任意最近活跃的特性分支当作默认主分支；仅当上游未标记默认分支时才尝试回退匹配 main/master。
				if wr.Branch == "" {
					for _, want := range []string{"main", "master"} {
						for _, b := range branches {
							if b.Name == want {
								wr.Branch = b.Name
								applyBranchCommit(b)
								break
							}
						}
						if wr.Branch != "" {
							break
						}
					}
				}
				// 当分支列表按更新时间排序导致低频变动的默认主分支未落入前 N 条时，定向补查默认分支最新提交。
				if wr.Branch != "" && wr.LastCommitSHA == "" {
					if exactList, qerr := client.QueryBranches(ctx, proj.FullPath, components.BranchQueryOptions{
						Search: wr.Branch,
						Limit:  20,
					}); qerr == nil {
						for _, b := range exactList {
							if b.Name == wr.Branch {
								applyBranchCommit(b)
								break
							}
						}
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
	client, err := s.openCodeHost(ctx, conn)
	if err != nil {
		return "", wr, err
	}
	var outMsg string
	if job.Operation == "create_branch" {
		created, err := client.CreateBranch(ctx, wr.RepoPath, job.Params.TargetBranch, job.Params.BaseRef)
		if err != nil {
			return "", wr, err
		}
		outMsg = fmt.Sprintf("远端分支已创建：%s (SHA %s)", created.Name, truncateRunes(created.CommitSHA, 8))
	}
	branches, berr := client.QueryBranches(ctx, wr.RepoPath, components.BranchQueryOptions{
		Limit: branchLimit,
		Sort:  branchSort,
	})
	if berr != nil {
		return outMsg, wr, berr
	}
	names := make([]string, 0, len(branches))
	for _, b := range branches {
		names = append(names, b.Name)
		if b.Default {
			wr.Branch = b.Name
		}
		if b.Default || (wr.Branch != "" && b.Name == wr.Branch) {
			wr.LastCommitSHA = b.CommitSHA
			if b.CommitDate != "" {
				wr.LastCommitDate = b.CommitDate
			}
			if b.CommitSubject != "" {
				wr.LastCommitSubject = b.CommitSubject
			}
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
		outMsg = fmt.Sprintf("已通过 %s API 刷新 %s，共 %d 条远端分支（%s，上限 %d）。", conn.Driver, wr.RepoPath, len(names), sortDesc, branchLimit)
	}
	return outMsg, wr, nil
}

// resolveCodeHostBranchPolicy 解析连接选项中的分支拉取上限（钳制到 [10, 1000]，默认 100）与排序方式。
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
