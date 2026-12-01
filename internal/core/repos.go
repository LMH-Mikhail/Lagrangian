package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/gitops"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

type ScanLocalWorkspaceInput struct {
	WorkstationID string   `json:"workstation_id"`
	Roots         []string `json:"roots"`
	MaxDepth      int      `json:"max_depth"`
	ExcludeNames  []string `json:"exclude_names"`
}

type ScanLocalWorkspaceResult struct {
	WorkstationID string `json:"workstation_id"`
	ScannedCount  int    `json:"scanned_count"`
	DirtyCount    int    `json:"dirty_count"`
}

type PreviewBranchActionInput struct {
	WorkstationID string `json:"workstation_id"`
	RepoPath      string `json:"repo_path"`
	Operation     string `json:"operation"` // "fetch" | "switch_existing" | "create_branch" | "prepare_task"
	TargetBranch  string `json:"target_branch"`
	BaseRef       string `json:"base_ref"`
	PushRemote    bool   `json:"push_remote"`
	TaskID        string `json:"task_id"`
}

type ReportBranchActionInput struct {
	WorkstationID string                 `json:"workstation_id"`
	Status        string                 `json:"status"` // "succeeded" | "failed"
	Output        string                 `json:"output"`
	ErrorMsg      string                 `json:"error_msg"`
	UpdatedRepos  []domain.WorkspaceRepo `json:"updated_repos,omitempty"`
}

func (s *Service) ListWorkspaceRepos(ctx context.Context, f storage.WorkspaceRepoFilter) ([]domain.WorkspaceRepo, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	repos, err := store.ListWorkspaceRepos(ctx, f)
	if err != nil {
		return nil, err
	}
	settings, _ := store.ListProjectSettings(ctx)
	for i := range repos {
		canon := strings.ToLower(strings.TrimSpace(repos[i].Name))
		if ps, ok := settings[canon]; ok && strings.TrimSpace(ps.DefaultBranch) != "" {
			repos[i].DefaultBranch = ps.DefaultBranch
			repos[i].DefaultBranchSource = "manual"
		} else {
			repos[i].DefaultBranch = inferOrbitMainBranch(repos[i])
			repos[i].DefaultBranchSource = "auto"
		}
	}
	return repos, nil
}

func (s *Service) ListProjectSettings(ctx context.Context) ([]domain.ProjectSetting, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	m, err := store.ListProjectSettings(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]domain.ProjectSetting, 0, len(m))
	for _, ps := range m {
		out = append(out, ps)
	}
	return out, nil
}

// SetProjectDefaultBranch pins a manual main branch for a project (case-insensitive canonical name).
// Passing an empty defaultBranch clears the manual override and restores automatic inference.
func (s *Service) SetProjectDefaultBranch(ctx context.Context, projectName, defaultBranch string) (domain.ProjectSetting, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.ProjectSetting{}, err
	}
	name := strings.TrimSpace(projectName)
	if name == "" {
		return domain.ProjectSetting{}, fmt.Errorf("%w: project_name 不能为空", ErrValidation)
	}
	key := strings.ToLower(name)
	branch := strings.TrimSpace(defaultBranch)
	if branch == "" {
		if err := store.DeleteProjectSetting(ctx, key); err != nil {
			return domain.ProjectSetting{}, err
		}
		return domain.ProjectSetting{
			ProjectKey:    key,
			ProjectName:   name,
			DefaultBranch: "",
			UpdatedAt:     time.Now().UTC(),
		}, nil
	}
	return store.UpsertProjectSetting(ctx, domain.ProjectSetting{
		ProjectKey:    key,
		ProjectName:   name,
		DefaultBranch: branch,
	})
}

func (s *Service) GetWorkstationWorkspaceConfig(ctx context.Context, workstationID string) (domain.WorkstationWorkspaceConfig, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.WorkstationWorkspaceConfig{}, err
	}
	cfg, _, err := store.GetWorkstationWorkspaceConfig(ctx, workstationID)
	return cfg, err
}

func (s *Service) SaveWorkstationWorkspaceConfig(ctx context.Context, cfg domain.WorkstationWorkspaceConfig) (domain.WorkstationWorkspaceConfig, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.WorkstationWorkspaceConfig{}, err
	}
	if strings.TrimSpace(cfg.WorkstationID) == "" {
		return domain.WorkstationWorkspaceConfig{}, fmt.Errorf("%w: workstation_id 不能为空", ErrValidation)
	}
	return store.SaveWorkstationWorkspaceConfig(ctx, cfg)
}

// ScanLocalWorkspaceRepos scans directories directly on the server host, registers a local workstation
// node if absent, saves the scan roots, and updates the workspace_repos catalog.
func (s *Service) ScanLocalWorkspaceRepos(ctx context.Context, in ScanLocalWorkspaceInput) (ScanLocalWorkspaceResult, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return ScanLocalWorkspaceResult{}, err
	}
	wsID := strings.TrimSpace(in.WorkstationID)
	hostname, _ := os.Hostname()
	if strings.TrimSpace(hostname) == "" {
		hostname = "local"
	}
	if wsID == "" {
		wsID = "local:" + sanitizeNodeSlug(hostname)
	}

	// Ensure workstation record exists
	now := time.Now().UTC()
	if _, getErr := store.GetWorkstation(ctx, wsID); errors.Is(getErr, storage.ErrNotFound) {
		_ = store.UpsertWorkstation(ctx, domain.WorkstationNode{
			ID:              wsID,
			Name:            hostname + " (本机)",
			Mode:            "local_direct",
			OS:              runtime.GOOS,
			Arch:            runtime.GOARCH,
			AgentVersion:    "local-direct",
			LastHeartbeatAt: now,
			CreatedAt:       now,
		})
	}

	existingCfg, _, _ := store.GetWorkstationWorkspaceConfig(ctx, wsID)
	roots := in.Roots
	if len(roots) == 0 {
		roots = existingCfg.Roots
	}
	if len(roots) == 0 {
		return ScanLocalWorkspaceResult{}, fmt.Errorf("%w: 请先配置至少一个本机工作区扫描目录", ErrValidation)
	}
	maxDepth := in.MaxDepth
	if maxDepth <= 0 {
		maxDepth = existingCfg.MaxDepth
	}
	if maxDepth <= 0 {
		maxDepth = 5
	}
	excludes := in.ExcludeNames
	if len(excludes) == 0 {
		excludes = existingCfg.ExcludeNames
	}

	savedCfg, err := store.SaveWorkstationWorkspaceConfig(ctx, domain.WorkstationWorkspaceConfig{
		WorkstationID: wsID,
		Roots:         roots,
		MaxDepth:      maxDepth,
		ExcludeNames:  excludes,
	})
	if err != nil {
		return ScanLocalWorkspaceResult{}, err
	}

	repos := gitops.ScanWorkspace(ctx, wsID, savedCfg.Roots, savedCfg.MaxDepth, savedCfg.ExcludeNames)
	n, err := store.ReplaceWorkstationRepos(ctx, wsID, repos, true)
	if err != nil {
		return ScanLocalWorkspaceResult{}, err
	}
	dirty := 0
	for _, r := range repos {
		if r.Dirty {
			dirty++
		}
	}
	return ScanLocalWorkspaceResult{
		WorkstationID: wsID,
		ScannedCount:  n,
		DirtyCount:    dirty,
	}, nil
}

// PreviewBranchAction validates parameters, computes exact preview Git commands,
// and stores a short-lived preview job (180s) for user confirmation.
func (s *Service) PreviewBranchAction(ctx context.Context, in PreviewBranchActionInput) (domain.BranchActionJob, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.BranchActionJob{}, err
	}
	op := strings.TrimSpace(in.Operation)
	wsID := strings.TrimSpace(in.WorkstationID)
	repoPath := strings.TrimSpace(in.RepoPath)
	repoName := ""
	var localBranches []string
	params := domain.BranchActionParams{
		TargetBranch: strings.TrimSpace(in.TargetBranch),
		BaseRef:      strings.TrimSpace(in.BaseRef),
		PushRemote:   in.PushRemote,
		TaskID:       strings.TrimSpace(in.TaskID),
	}

	var isRemoteHost bool
	var remoteRepo domain.WorkspaceRepo
	if op == "prepare_task" {
		if params.TaskID == "" {
			return domain.BranchActionJob{}, fmt.Errorf("%w: task_id 不能为空", ErrValidation)
		}
		detail, err := s.GetTaskDetail(ctx, params.TaskID)
		if err != nil {
			return domain.BranchActionJob{}, err
		}
		for _, rb := range detail.Repos {
			if strings.TrimSpace(rb.RepoPath) == "" || strings.TrimSpace(rb.BranchName) == "" {
				continue
			}
			if strings.HasPrefix(rb.WorkstationID, "remote:") {
				continue
			}
			if wsID == "" && strings.TrimSpace(rb.WorkstationID) != "" {
				wsID = strings.TrimSpace(rb.WorkstationID)
			}
			params.Items = append(params.Items, domain.PrepareRepoTarget{
				RepoPath:   strings.TrimSpace(rb.RepoPath),
				RepoName:   strings.TrimSpace(rb.RepoName),
				BranchName: strings.TrimSpace(rb.BranchName),
			})
		}
		if len(params.Items) == 0 {
			return domain.BranchActionJob{}, fmt.Errorf("%w: 该任务尚未绑定带本地路径的仓库分支", ErrValidation)
		}
		repoName = detail.Task.Title
	} else {
		if wsID == "" || repoPath == "" {
			return domain.BranchActionJob{}, fmt.Errorf("%w: workstation_id 与 repo_path 不能为空", ErrValidation)
		}
		if wr, gerr := store.GetWorkspaceRepoByPath(ctx, wsID, repoPath); gerr == nil {
			repoName = wr.Name
			localBranches = wr.LocalBranches
			if wr.SourceMode == "remote_host" || strings.HasPrefix(wsID, "remote:") {
				isRemoteHost = true
				remoteRepo = wr
			}
			if !isRemoteHost && (op == "switch_existing" || op == "create_branch") && wr.Dirty {
				return domain.BranchActionJob{}, fmt.Errorf("%w: 仓库 %s 当前存在未提交改动，请先清理或暂存后再切换/创建分支", ErrValidation, wr.Name)
			}
		} else {
			repoName = filepath.Base(repoPath)
			if strings.HasPrefix(wsID, "remote:") {
				isRemoteHost = true
			}
		}
	}

	if wsID == "" {
		hostname, _ := os.Hostname()
		if hostname == "" {
			hostname = "local"
		}
		wsID = "local:" + sanitizeNodeSlug(hostname)
	}

	var cmds []string
	var desc string
	var planErr error
	if isRemoteHost {
		switch op {
		case "fetch":
			cmds = []string{fmt.Sprintf("API: 刷新远端仓库 %s 的分支列表", repoPath)}
			desc = fmt.Sprintf("通过远端 API 刷新 %s 分支列表", repoName)
		case "create_branch":
			if err := gitops.ValidateRefName(params.TargetBranch); err != nil {
				planErr = err
			} else if err := gitops.ValidateRefName(params.BaseRef); err != nil {
				planErr = err
			} else {
				baseClean := strings.TrimPrefix(params.BaseRef, "origin/")
				params.BaseRef = baseClean
				_ = remoteRepo
				cmds = []string{fmt.Sprintf("API: 在远端仓库 %s 基于 %s 创建分支 %s", repoPath, baseClean, params.TargetBranch)}
				desc = fmt.Sprintf("通过远端 API 在 %s 基于 %s 创建分支 %s", repoName, baseClean, params.TargetBranch)
			}
		default:
			planErr = errors.New("远端仓库模式无本地工作区，仅支持刷新分支与直接在远端创建分支")
		}
	} else {
		cmds, desc, planErr = gitops.PlanBranchAction(op, repoPath, repoName, params, localBranches)
	}
	if planErr != nil {
		return domain.BranchActionJob{}, fmt.Errorf("%w: %v", ErrValidation, planErr)
	}

	now := time.Now().UTC()
	job := domain.BranchActionJob{
		ID:            "bjob-" + uuid.NewString()[:8],
		WorkstationID: wsID,
		RepoPath:      repoPath,
		RepoName:      repoName,
		Operation:     op,
		Params:        params,
		Commands:      cmds,
		Description:   desc,
		Status:        "preview",
		ExpiresAt:     now.Add(180 * time.Second),
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	return store.CreateBranchActionJob(ctx, job)
}

func canExecuteLocallyOnServer(ws *domain.WorkstationNode, job domain.BranchActionJob) bool {
	if ws != nil && ws.Mode == "remote_push" {
		// Still allow local execution ONLY if server is literally running on the exact same machine & path exists
		hostname, _ := os.Hostname()
		sameHost := hostname != "" && (strings.EqualFold(ws.Name, hostname) || strings.EqualFold(ws.ID, "ws:"+sanitizeNodeSlug(hostname)))
		if !sameHost {
			return false
		}
	}
	if job.Operation == "prepare_task" {
		for _, item := range job.Params.Items {
			if st, err := os.Stat(item.RepoPath); err != nil || !st.IsDir() {
				return false
			}
		}
		return len(job.Params.Items) > 0
	}
	st, err := os.Stat(job.RepoPath)
	return err == nil && st.IsDir()
}

// ExecuteBranchAction confirms a previewed BranchActionJob. If the target repository exists
// on this host, it executes immediately; otherwise it transitions to "queued" for the target
// workstation's lagrangian-agent to claim and execute.
func (s *Service) ExecuteBranchAction(ctx context.Context, jobID string) (domain.BranchActionJob, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.BranchActionJob{}, err
	}
	job, err := store.GetBranchActionJob(ctx, jobID)
	if err != nil {
		return domain.BranchActionJob{}, err
	}
	if job.Status != "preview" {
		return domain.BranchActionJob{}, fmt.Errorf("%w: 该分支操作已确认或已失效（当前状态：%s）", ErrValidation, job.Status)
	}
	if time.Now().UTC().After(job.ExpiresAt) {
		_, _ = store.UpdateBranchActionJob(ctx, job.ID, "expired", "", "确认预览已过期，请重新预览", true)
		return domain.BranchActionJob{}, fmt.Errorf("%w: 预览确认已过期，请重新预览", ErrValidation)
	}

	// Direct API execution for remote_host repositories (GitLab / GitHub)
	if strings.HasPrefix(job.WorkstationID, "remote:") {
		wr, gerr := store.GetWorkspaceRepoByPath(ctx, job.WorkstationID, job.RepoPath)
		if gerr != nil {
			return store.UpdateBranchActionJob(ctx, job.ID, "failed", "", "未找到目标远端仓库记录", true)
		}
		_, _ = store.UpdateBranchActionJob(ctx, job.ID, "running", "", "", false)
		out, updatedRepo, execErr := s.executeRemoteHostBranchAction(ctx, wr, job)
		if execErr != nil {
			return store.UpdateBranchActionJob(ctx, job.ID, "failed", out, execErr.Error(), true)
		}
		_ = store.UpsertWorkspaceRepo(ctx, updatedRepo)
		return store.UpdateBranchActionJob(ctx, job.ID, "succeeded", out, "", true)
	}

	var wsPtr *domain.WorkstationNode
	if ws, gerr := store.GetWorkstation(ctx, job.WorkstationID); gerr == nil {
		wsPtr = &ws
	}

	if canExecuteLocallyOnServer(wsPtr, job) {
		_, _ = store.UpdateBranchActionJob(ctx, job.ID, "running", "", "", false)
		out, updatedRepos, execErr := gitops.ExecuteBranchJob(ctx, job)
		for _, ur := range updatedRepos {
			ur.WorkstationID = job.WorkstationID
			if prev, gerr := store.GetWorkspaceRepoByPath(ctx, job.WorkstationID, ur.RepoPath); gerr == nil && prev.RelPath != "" {
				ur.RelPath = prev.RelPath
			}
			_ = store.UpsertWorkspaceRepo(ctx, ur)
		}
		if execErr != nil {
			return store.UpdateBranchActionJob(ctx, job.ID, "failed", out, execErr.Error(), true)
		}
		return store.UpdateBranchActionJob(ctx, job.ID, "succeeded", out, "", true)
	}

	// Queue for remote workstation lagrangian-agent to pick up
	return store.UpdateBranchActionJob(ctx, job.ID, "queued", "", "", false)
}

func (s *Service) GetBranchActionJob(ctx context.Context, id string) (domain.BranchActionJob, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.BranchActionJob{}, err
	}
	job, err := store.GetBranchActionJob(ctx, id)
	if err != nil {
		return domain.BranchActionJob{}, err
	}
	return job, nil
}

func (s *Service) ListBranchActionJobs(ctx context.Context, workstationID string, limit int) ([]domain.BranchActionJob, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListBranchActionJobs(ctx, workstationID, limit)
}

func (s *Service) ClaimBranchActionJob(ctx context.Context, workstationID string) (*domain.BranchActionJob, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(workstationID) == "" {
		return nil, fmt.Errorf("%w: workstation_id 不能为空", ErrValidation)
	}
	return store.ClaimNextBranchActionJob(ctx, workstationID)
}

func (s *Service) ReportBranchActionJob(ctx context.Context, jobID string, in ReportBranchActionInput) (domain.BranchActionJob, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.BranchActionJob{}, err
	}
	job, err := store.GetBranchActionJob(ctx, jobID)
	if err != nil {
		return domain.BranchActionJob{}, err
	}
	status := strings.TrimSpace(in.Status)
	if status != "succeeded" && status != "failed" {
		if strings.TrimSpace(in.ErrorMsg) != "" {
			status = "failed"
		} else {
			status = "succeeded"
		}
	}
	for _, ur := range in.UpdatedRepos {
		ur.WorkstationID = job.WorkstationID
		if prev, gerr := store.GetWorkspaceRepoByPath(ctx, job.WorkstationID, ur.RepoPath); gerr == nil && prev.RelPath != "" {
			ur.RelPath = prev.RelPath
		}
		_ = store.UpsertWorkspaceRepo(ctx, ur)
	}
	return store.UpdateBranchActionJob(ctx, job.ID, status, in.Output, in.ErrorMsg, true)
}
