// 本文件管理工作区仓库目录查询、项目级手动主分支覆盖、本机工作区扫描，以及
// 「先预览（180s 有效期）再确认执行」的 Safe Git 分支操作状态机（支持远端 API、服务端直执与工作站代理认领）。
// 关键不变量：本地仓库处于 Dirty 状态时拒绝切换或新建分支；预览过期后强制失效禁止执行。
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

// ScanLocalWorkspaceInput 定义服务端本机目录扫描参数；未传字段回退复用已保存的工作站扫描配置。
type ScanLocalWorkspaceInput struct {
	WorkstationID string   `json:"workstation_id"`
	Roots         []string `json:"roots"`
	MaxDepth      int      `json:"max_depth"`
	ExcludeNames  []string `json:"exclude_names"`
}

// ScanLocalWorkspaceResult 返回本机工作区扫描发现的仓库总数与存在未提交改动的仓库数。
type ScanLocalWorkspaceResult struct {
	WorkstationID string `json:"workstation_id"`
	ScannedCount  int    `json:"scanned_count"`
	DirtyCount    int    `json:"dirty_count"`
}

// PreviewBranchActionInput 定义 Safe Git 分支操作预览请求的入参。
type PreviewBranchActionInput struct {
	WorkstationID string `json:"workstation_id"`
	RepoPath      string `json:"repo_path"`
	Operation     string `json:"operation"` // "fetch" | "switch_existing" | "create_branch" | "prepare_task"
	TargetBranch  string `json:"target_branch"`
	BaseRef       string `json:"base_ref"`
	PushRemote    bool   `json:"push_remote"`
	TaskID        string `json:"task_id"`
}

// ReportBranchActionInput 定义远端 lagrangian-agent 执行完分支作业后回传的结果与最新仓库快照。
type ReportBranchActionInput struct {
	WorkstationID string                 `json:"workstation_id"`
	Status        string                 `json:"status"` // "succeeded" | "failed"
	Output        string                 `json:"output"`
	ErrorMsg      string                 `json:"error_msg"`
	UpdatedRepos  []domain.WorkspaceRepo `json:"updated_repos,omitempty"`
}

// ListWorkspaceRepos 查询工作区仓库列表，并按「project_settings 手动覆盖 > 自动推导」规则填充每个仓库的默认主分支及来源。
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

// ListProjectSettings 返回全部已配置的项目级主分支手动覆盖记录。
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

// SetProjectDefaultBranch 为指定项目（按小写规范名匹配）手动锁定默认主分支；
// 当 defaultBranch 传入空字符串时删除手动覆盖并恢复自动推导。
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

// GetWorkstationWorkspaceConfig 查询指定工作站的仓库扫描根目录与排除规则配置。
func (s *Service) GetWorkstationWorkspaceConfig(ctx context.Context, workstationID string) (domain.WorkstationWorkspaceConfig, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.WorkstationWorkspaceConfig{}, err
	}
	cfg, _, err := store.GetWorkstationWorkspaceConfig(ctx, workstationID)
	return cfg, err
}

// SaveWorkstationWorkspaceConfig 保存指定工作站的仓库扫描根目录、扫描深度与排除目录配置。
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

// ScanLocalWorkspaceRepos 在服务端宿主机直接扫描本地 Git 仓库目录：若本地工作站节点不存在则自动注册，
// 持久化扫描配置并用最新扫描结果全量替换该节点的 workspace_repos 目录。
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

// PreviewBranchAction 校验分支操作参数与本地工作区干净度，生成即将执行的精确 Git 命令或 API 动作预览，
// 并落库一条有效期 180 秒的 preview 状态作业供用户二次确认。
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
			// 本地工作区有未提交改动时在预览阶段即阻断切换/建分支，防止破坏未保存代码。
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

// canExecuteLocallyOnServer 判断分支作业是否可由当前服务端宿主机直接执行：
// 对 remote_push 类型工作站，仅当服务端与该工作站位于同一台物理机且目标仓库目录真实存在时才允许本机直执。
func canExecuteLocallyOnServer(ws *domain.WorkstationNode, job domain.BranchActionJob) bool {
	if ws != nil && ws.Mode == "remote_push" {
		// 即使注册为 remote_push，只要同机运行且路径可达也支持本机即时执行，避免必须等待代理轮询。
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

// ExecuteBranchAction 确认并执行预览态的 BranchActionJob（超时未确认则直接标为 expired 拒绝执行）：
// - remote:* 仓库直接调用 CodeHost API 执行；
// - 本机路径可达时由服务端同步执行并回写仓库元数据；
// - 其余远端工作站作业转为 queued，等待对应 lagrangian-agent 轮询认领。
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
			// 保留既有的相对路径 RelPath，防止单仓即时扫描结果覆盖目录分组信息。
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

// GetBranchActionJob 按 ID 查询单条分支操作作业的当前状态与执行日志。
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

// ListBranchActionJobs 查询指定工作站（传空查询全部）的分支操作历史作业列表。
func (s *Service) ListBranchActionJobs(ctx context.Context, workstationID string, limit int) ([]domain.BranchActionJob, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListBranchActionJobs(ctx, workstationID, limit)
}

// ClaimBranchActionJob 供远端 lagrangian-agent 原子认领下一条分配给该工作站的 queued 分支作业。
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

// ReportBranchActionJob 接收远端 lagrangian-agent 回传的分支作业终态、日志输出及更新后的仓库快照。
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
