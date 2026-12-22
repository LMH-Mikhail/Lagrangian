// 本文件实现任务、进展记录、附件以及本地仓库/提交关联的核心领域用例，
// 包含任务详情聚合与基于 Git PatchID 的 Rebase 提交归并逻辑。
// 关键不变量：用户手动修改状态会写入 StatusLockedAt 防止自动流程覆盖；
// 用户编辑自动生成的进展会将其转为人工记录并清空自动去重键。
package core

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

// --- Tasks ---

// CreateTaskInput 定义创建任务时的请求字段；Status 留空时默认取配置中的首个任务状态。
type CreateTaskInput struct {
	Title           string                `json:"title"`
	Description     string                `json:"description"`
	Status          string                `json:"status"`
	Priority        string                `json:"priority"`
	NextAction      string                `json:"next_action"`
	Blocker         string                `json:"blocker"`
	ResumeCondition string                `json:"resume_condition"`
	Tags            []string              `json:"tags"`
	DueDate         string                `json:"due_date"`
	ProductLine     string                `json:"product_line,omitempty"`
	AutoScope       *domain.TaskAutoScope `json:"auto_scope,omitempty"`
}

// CreateTask 校验标题与状态合法性后创建新任务；若初始状态属于 done 分类则自动填充 CompletedAt。
func (s *Service) CreateTask(ctx context.Context, in CreateTaskInput) (domain.Task, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return domain.Task{}, err
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return domain.Task{}, fmt.Errorf("%w: 任务标题不能为空", ErrValidation)
	}
	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = cfg.Workflow.TaskStatuses[0].Key
	}
	if !cfg.HasStatus(status) {
		return domain.Task{}, fmt.Errorf("%w: 未知任务状态 %q", ErrValidation, status)
	}
	priority := normalizePriority(in.Priority)
	now := time.Now().UTC()
	var completedAt *time.Time
	if cfg.StatusCategory(status) == "done" {
		completedAt = &now
	}

	task := domain.Task{
		ID:              uuid.NewString(),
		Title:           title,
		Description:     strings.TrimSpace(in.Description),
		Status:          status,
		Priority:        priority,
		NextAction:      strings.TrimSpace(in.NextAction),
		Blocker:         strings.TrimSpace(in.Blocker),
		ResumeCondition: strings.TrimSpace(in.ResumeCondition),
		Tags:            cleanStrings(in.Tags),
		DueDate:         strings.TrimSpace(in.DueDate),
		ProductLine:     strings.TrimSpace(in.ProductLine),
		AutoScope:       normalizeTaskAutoScope(in.AutoScope),
		Archived:        false,
		CreatedAt:       now,
		UpdatedAt:       now,
		CompletedAt:     completedAt,
	}
	return store.CreateTask(ctx, task)
}

// UpdateTaskInput 定义任务局部更新（Patch）字段，nil 指针表示保持原值不变。
type UpdateTaskInput struct {
	Title           *string               `json:"title"`
	Description     *string               `json:"description"`
	Status          *string               `json:"status"`
	Priority        *string               `json:"priority"`
	NextAction      *string               `json:"next_action"`
	Blocker         *string               `json:"blocker"`
	ResumeCondition *string               `json:"resume_condition"`
	Tags            *[]string             `json:"tags"`
	DueDate         *string               `json:"due_date"`
	ProductLine     *string               `json:"product_line"`
	AutoScope       *domain.TaskAutoScope `json:"auto_scope,omitempty"`
	Archived        *bool                 `json:"archived"`
}

// UpdateTask 局部更新任务属性。状态实际变更时会记录 StatusLockedAt（阻止后台自动态势覆盖人工状态），
// 并在满足配置条件时异步触发阶段进展提炼。
func (s *Service) UpdateTask(ctx context.Context, id string, in UpdateTaskInput) (domain.Task, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return domain.Task{}, err
	}
	task, err := store.GetTask(ctx, id)
	if err != nil {
		return domain.Task{}, err
	}
	prevStatus := task.Status
	if in.Title != nil {
		t := strings.TrimSpace(*in.Title)
		if t == "" {
			return domain.Task{}, fmt.Errorf("%w: 任务标题不能为空", ErrValidation)
		}
		task.Title = t
	}
	if in.Description != nil {
		task.Description = strings.TrimSpace(*in.Description)
	}
	if in.Status != nil {
		st := strings.TrimSpace(*in.Status)
		if !cfg.HasStatus(st) {
			return domain.Task{}, fmt.Errorf("%w: 未知任务状态 %q", ErrValidation, st)
		}
		now := time.Now().UTC()
		// 记录人工切换状态时间点，在无更新的工程活动产生前禁止自动态势引擎改写状态。
		if st != task.Status {
			task.StatusLockedAt = now.Format(time.RFC3339Nano)
		}
		task.Status = st
		if cfg.StatusCategory(st) == "done" {
			if task.CompletedAt == nil {
				task.CompletedAt = &now
			}
		} else {
			task.CompletedAt = nil
		}
	}
	if in.Priority != nil {
		task.Priority = normalizePriority(*in.Priority)
	}
	if in.NextAction != nil {
		task.NextAction = strings.TrimSpace(*in.NextAction)
	}
	if in.Blocker != nil {
		task.Blocker = strings.TrimSpace(*in.Blocker)
	}
	if in.ResumeCondition != nil {
		task.ResumeCondition = strings.TrimSpace(*in.ResumeCondition)
	}
	if in.Tags != nil {
		task.Tags = cleanStrings(*in.Tags)
	}
	if in.DueDate != nil {
		task.DueDate = strings.TrimSpace(*in.DueDate)
	}
	if in.ProductLine != nil {
		task.ProductLine = strings.TrimSpace(*in.ProductLine)
	}
	if in.AutoScope != nil {
		task.AutoScope = normalizeTaskAutoScope(in.AutoScope)
	}
	if in.Archived != nil {
		task.Archived = *in.Archived
	}
	task.UpdatedAt = time.Now().UTC()
	updated, err := store.UpdateTask(ctx, task)
	if err != nil {
		return domain.Task{}, err
	}
	if in.Status != nil && updated.Status != prevStatus && !updated.Archived &&
		!cfg.IsPausedStatus(updated.Status) &&
		cfg.ProgressDigest.Enabled && cfg.ProgressDigest.OnStatusChange {
		s.triggerProgressDigestAsync(updated.ID, "status_change")
	}
	return updated, nil
}

// DeleteTask 按任务 ID 删除任务及其级联数据。
func (s *Service) DeleteTask(ctx context.Context, id string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteTask(ctx, id)
}

// ListTasks 按过滤条件查询任务列表。
func (s *Service) ListTasks(ctx context.Context, f storage.TaskFilter) ([]domain.Task, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListTasks(ctx, f)
}

// GetTaskDetail 聚合返回任务本体及关联子任务、进展（含按进展归组的附件）、仓库绑定、
// 有效提交、远端链接与 AI 对话线程。
func (s *Service) GetTaskDetail(ctx context.Context, id string) (domain.TaskDetail, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.TaskDetail{}, err
	}
	task, err := store.GetTask(ctx, id)
	if err != nil {
		return domain.TaskDetail{}, err
	}
	subtasks, err := store.ListTaskSubtasks(ctx, id, false)
	if err != nil {
		return domain.TaskDetail{}, err
	}
	progress, err := store.ListProgress(ctx, id)
	if err != nil {
		return domain.TaskDetail{}, err
	}
	attachments, err := store.ListAttachments(ctx, id)
	if err != nil {
		return domain.TaskDetail{}, err
	}
	byProgress := map[string][]domain.Attachment{}
	for _, a := range attachments {
		if a.ProgressID != "" {
			byProgress[a.ProgressID] = append(byProgress[a.ProgressID], a)
		}
	}
	for i := range progress {
		progress[i].Attachments = byProgress[progress[i].ID]
	}

	repos, err := store.ListRepoBindings(ctx, id)
	if err != nil {
		return domain.TaskDetail{}, err
	}
	commits, err := store.ListCommitLinks(ctx, id, false)
	if err != nil {
		return domain.TaskDetail{}, err
	}
	remoteLinks, err := store.ListRemoteLinks(ctx, id)
	if err != nil {
		return domain.TaskDetail{}, err
	}
	agentThreads, err := store.ListTaskAgentThreads(ctx, id)
	if err != nil {
		return domain.TaskDetail{}, err
	}

	return domain.TaskDetail{
		Task:         task,
		Subtasks:     subtasks,
		Progress:     progress,
		Attachments:  attachments,
		Repos:        repos,
		Commits:      commits,
		RemoteLinks:  remoteLinks,
		AgentThreads: agentThreads,
	}, nil
}

// --- Progress & Attachments ---

// AddProgressInput 定义新增任务进展记录的入参；提供 DedupKey 时走幂等 Upsert 语义。
type AddProgressInput struct {
	Title      string `json:"title"`
	Body       string `json:"body"`
	OccurredOn string `json:"occurred_on"`
	Source     string `json:"source"`
	DedupKey   string `json:"dedup_key,omitempty"`
}

// AddProgress 为指定任务写入进展条目。若标题为空则截取正文首行作为默认标题；
// 携带 DedupKey 时按 (task_id, dedup_key) 幂等更新，否则追加新记录。
func (s *Service) AddProgress(ctx context.Context, taskID string, in AddProgressInput) (domain.ProgressEntry, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.ProgressEntry{}, err
	}
	if _, err := store.GetTask(ctx, taskID); err != nil {
		return domain.ProgressEntry{}, err
	}
	body := strings.TrimSpace(in.Body)
	title := strings.TrimSpace(in.Title)
	if title == "" {
		if body == "" {
			return domain.ProgressEntry{}, fmt.Errorf("%w: 进展标题或正文不能同时为空", ErrValidation)
		}
		firstLine := strings.SplitN(body, "\n", 2)[0]
		title = truncateRunes(firstLine, 60)
	}
	occurredOn := strings.TrimSpace(in.OccurredOn)
	if occurredOn == "" {
		occurredOn = time.Now().Format("2006-01-02")
	}
	source := strings.TrimSpace(in.Source)
	if source == "" {
		source = "manual"
	}
	dedupKey := strings.TrimSpace(in.DedupKey)
	now := time.Now().UTC()
	entry := domain.ProgressEntry{
		ID:         uuid.NewString(),
		TaskID:     taskID,
		Title:      title,
		Body:       body,
		OccurredOn: occurredOn,
		Source:     source,
		DedupKey:   dedupKey,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if dedupKey != "" {
		return store.UpsertProgressByDedupKey(ctx, entry)
	}
	return store.CreateProgress(ctx, entry)
}

// UpdateProgressInput 定义局部更新任务进展的字段。
type UpdateProgressInput struct {
	Title      *string `json:"title,omitempty"`
	Body       *string `json:"body,omitempty"`
	OccurredOn *string `json:"occurred_on,omitempty"`
}

// UpdateProgress 更新单条进展记录。若原记录由自动草稿或 AI 提炼产生，
// 人工编辑后会将其转为 manual 并清除自动去重键与指纹，防止后续自动同步覆盖用户修改。
func (s *Service) UpdateProgress(ctx context.Context, taskID, progressID string, in UpdateProgressInput) (domain.ProgressEntry, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.ProgressEntry{}, err
	}
	existing, err := store.GetProgress(ctx, taskID, progressID)
	if err != nil {
		return domain.ProgressEntry{}, err
	}
	title := existing.Title
	if in.Title != nil {
		title = strings.TrimSpace(*in.Title)
	}
	body := existing.Body
	if in.Body != nil {
		body = strings.TrimSpace(*in.Body)
	}
	if title == "" {
		if body == "" {
			return domain.ProgressEntry{}, fmt.Errorf("%w: 进展标题或正文不能同时为空", ErrValidation)
		}
		firstLine := strings.SplitN(body, "\n", 2)[0]
		title = truncateRunes(firstLine, 60)
	}
	occurredOn := existing.OccurredOn
	if in.OccurredOn != nil {
		if v := strings.TrimSpace(*in.OccurredOn); v != "" {
			occurredOn = v
		}
	}
	existing.Title = title
	existing.Body = body
	existing.OccurredOn = occurredOn
	// 人工改写自动进展后脱离自动去重通道，避免后续后台同步按 auto:YYYY-MM-DD 覆盖人工内容。
	if existing.Source == "auto_sync" || existing.Source == "auto_digest" || strings.HasPrefix(existing.DedupKey, "auto:") {
		existing.Source = "manual"
		existing.DedupKey = ""
		existing.EvidenceFingerprint = ""
	}
	existing.UpdatedAt = time.Now().UTC()
	return store.UpdateProgress(ctx, existing)
}

// DeleteProgress 删除指定任务下的单条进展记录。
func (s *Service) DeleteProgress(ctx context.Context, taskID, progressID string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteProgress(ctx, taskID, progressID)
}

// UploadAttachment 保存任务或进展附件到本地附件目录并写入元数据索引。
func (s *Service) UploadAttachment(ctx context.Context, taskID, progressID, filename, mimeType string, content io.Reader) (domain.Attachment, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.Attachment{}, err
	}
	if _, err := store.GetTask(ctx, taskID); err != nil {
		return domain.Attachment{}, err
	}
	if strings.TrimSpace(mimeType) == "" {
		mimeType = "application/octet-stream"
	}
	return store.SaveAttachment(ctx, domain.Attachment{
		ID:         uuid.NewString(),
		TaskID:     taskID,
		ProgressID: strings.TrimSpace(progressID),
		Filename:   filename,
		MimeType:   mimeType,
		CreatedAt:  time.Now().UTC(),
	}, content)
}

// GetAttachment 返回附件元数据及其在本地附件存储中的绝对文件路径。
func (s *Service) GetAttachment(ctx context.Context, attachmentID string) (domain.Attachment, string, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.Attachment{}, "", err
	}
	return store.GetAttachment(ctx, attachmentID)
}

// DeleteAttachment 删除指定任务下的附件记录与对应磁盘文件。
func (s *Service) DeleteAttachment(ctx context.Context, taskID, attachmentID string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteAttachment(ctx, taskID, attachmentID)
}

// --- Repo Bindings & Commits ---

// BindRepoInput 定义为任务绑定仓库分支的参数。
type BindRepoInput struct {
	WorkstationID string `json:"workstation_id"`
	RepoName      string `json:"repo_name"`
	RepoPath      string `json:"repo_path"`
	BranchName    string `json:"branch_name"`
	RemoteURL     string `json:"remote_url"`
}

// BindRepo 为任务绑定一个仓库与分支组合；RepoName 留空时从 RepoPath 末级目录推导。
func (s *Service) BindRepo(ctx context.Context, taskID string, in BindRepoInput) (domain.RepoBinding, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.RepoBinding{}, err
	}
	if _, err := store.GetTask(ctx, taskID); err != nil {
		return domain.RepoBinding{}, err
	}
	repoPath := strings.TrimSpace(in.RepoPath)
	repoName := strings.TrimSpace(in.RepoName)
	if repoName == "" && repoPath != "" {
		repoName = filepath.Base(repoPath)
	}
	branch := strings.TrimSpace(in.BranchName)
	if repoName == "" || branch == "" {
		return domain.RepoBinding{}, fmt.Errorf("%w: 仓库名称与分支名不能为空", ErrValidation)
	}
	return store.CreateRepoBinding(ctx, domain.RepoBinding{
		ID:            uuid.NewString(),
		TaskID:        taskID,
		WorkstationID: strings.TrimSpace(in.WorkstationID),
		RepoName:      repoName,
		RepoPath:      repoPath,
		BranchName:    branch,
		RemoteURL:     strings.TrimSpace(in.RemoteURL),
		CreatedAt:     time.Now().UTC(),
	})
}

// UnbindRepo 解除任务与指定仓库绑定记录的关联。
func (s *Service) UnbindRepo(ctx context.Context, taskID, bindingID string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteRepoBinding(ctx, taskID, bindingID)
}

// CommitCandidates 扫描任务已绑定且当前宿主机可直接访问的本地仓库分支，
// 返回候选提交列表、不可访问仓库的告警提示以及是否已绑定/已替代标记。
func (s *Service) CommitCandidates(ctx context.Context, taskID string, limit int) ([]domain.CommitCandidate, []string, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return nil, nil, err
	}
	repos, err := store.ListRepoBindings(ctx, taskID)
	if err != nil {
		return nil, nil, err
	}
	candidates := make([]domain.CommitCandidate, 0)
	warnings := make([]string, 0)
	seen := map[string]bool{}

	for _, r := range repos {
		if r.RepoPath == "" {
			warnings = append(warnings, fmt.Sprintf("%s/%s 未配置本地仓库路径，请使用「拉取远端提交」获取 GitLab/GitHub 提交", r.RepoName, r.BranchName))
			continue
		}
		if _, statErr := os.Stat(r.RepoPath); statErr != nil {
			warnings = append(warnings, fmt.Sprintf("当前节点无法访问路径 %s（若位于远端工作节点，将在 Phase 3 由 lagrangian-agent 同步）", r.RepoPath))
			continue
		}
		commits, err := InspectBranchCommits(ctx, r.RepoPath, r.BranchName, cfg.Git.AuthorAliases, limit)
		if err != nil {
			warnings = append(warnings, err.Error())
			continue
		}
		for _, c := range commits {
			key := r.RepoName + ":" + c.SHA
			if seen[key] {
				continue
			}
			seen[key] = true
			cand := domain.CommitCandidate{
				RepoName:    r.RepoName,
				RepoPath:    r.RepoPath,
				BranchName:  r.BranchName,
				SHA:         c.SHA,
				Title:       c.Title,
				Author:      c.Author,
				CommittedAt: c.CommittedAt,
				PatchID:     c.PatchID,
			}
			if existing, err := store.GetCommitLinkByRepoSHA(ctx, r.RepoName, c.SHA); err == nil {
				cand.AlreadyBound = true
				cand.BoundTaskID = existing.TaskID
				cand.Superseded = existing.SupersededBy != ""
			}
			candidates = append(candidates, cand)
		}
	}
	return candidates, warnings, nil
}

// BindCommitInput 定义单条待绑定提交的元数据。
type BindCommitInput struct {
	RepoName    string `json:"repo_name"`
	BranchName  string `json:"branch_name"`
	SHA         string `json:"sha"`
	Title       string `json:"title"`
	Author      string `json:"author"`
	CommittedAt string `json:"committed_at"`
	PatchID     string `json:"patch_id"`
	Source      string `json:"source"`
}

// BindCommits 批量将提交关联到指定任务，自动跳过缺少关键字段、已绑定或已被 Rebase 替代的提交，
// 分别返回成功绑定列表与跳过说明。
func (s *Service) BindCommits(ctx context.Context, taskID string, items []BindCommitInput) ([]domain.CommitLink, []string, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, nil, err
	}
	if _, err := store.GetTask(ctx, taskID); err != nil {
		return nil, nil, err
	}
	bound := make([]domain.CommitLink, 0, len(items))
	skipped := make([]string, 0)
	now := time.Now().UTC()

	for _, item := range items {
		repo := strings.TrimSpace(item.RepoName)
		sha := strings.TrimSpace(item.SHA)
		if repo == "" || sha == "" {
			skipped = append(skipped, "缺少仓库名或 SHA")
			continue
		}
		if existing, err := store.GetCommitLinkByRepoSHA(ctx, repo, sha); err == nil {
			if existing.SupersededBy != "" {
				skipped = append(skipped, fmt.Sprintf("%s 已被 rebase 替代为 %s，跳过绑定", shortSHA(sha), shortSHA(existing.SupersededBy)))
			} else {
				skipped = append(skipped, fmt.Sprintf("%s 已绑定，跳过重复关联", shortSHA(sha)))
			}
			continue
		}
		src := strings.TrimSpace(item.Source)
		if src == "" {
			src = "manual"
		}
		link, err := store.CreateCommitLink(ctx, domain.CommitLink{
			ID:          uuid.NewString(),
			TaskID:      taskID,
			RepoName:    repo,
			BranchName:  strings.TrimSpace(item.BranchName),
			SHA:         sha,
			Title:       strings.TrimSpace(item.Title),
			Author:      strings.TrimSpace(item.Author),
			CommittedAt: strings.TrimSpace(item.CommittedAt),
			PatchID:     strings.TrimSpace(item.PatchID),
			Source:      src,
			CreatedAt:   now,
		})
		if err != nil {
			skipped = append(skipped, fmt.Sprintf("%s 绑定失败: %v", shortSHA(sha), err))
			continue
		}
		bound = append(bound, link)
	}
	return bound, skipped, nil
}

// UnbindCommit 解除任务与指定提交关联记录的绑定。
func (s *Service) UnbindCommit(ctx context.Context, taskID, commitID string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteCommitLink(ctx, taskID, commitID)
}

// ReconcileTaskRebases 对比任务已绑定的有效提交与本地分支最新提交历史，
// 仅在缺失提交与新提交按 Git PatchID 构成严格 1 对 1 唯一映射时自动执行替代归并，
// 避免误合并标题相同但改动不同的独立提交。
func (s *Service) ReconcileTaskRebases(ctx context.Context, taskID string) (domain.ReconcileResult, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return domain.ReconcileResult{}, err
	}
	repos, err := store.ListRepoBindings(ctx, taskID)
	if err != nil {
		return domain.ReconcileResult{}, err
	}
	activeLinks, err := store.ListCommitLinks(ctx, taskID, false)
	if err != nil {
		return domain.ReconcileResult{}, err
	}

	res := domain.ReconcileResult{
		Replaced: []domain.ReconcileReplacement{},
		Warnings: []string{},
	}

	for _, repo := range repos {
		if repo.RepoPath == "" {
			continue
		}
		if _, statErr := os.Stat(repo.RepoPath); statErr != nil {
			continue
		}
		branchCommits, err := InspectBranchCommits(ctx, repo.RepoPath, repo.BranchName, cfg.Git.AuthorAliases, 200)
		if err != nil {
			res.Warnings = append(res.Warnings, err.Error())
			continue
		}
		res.ScannedBranches++

		liveBySHA := map[string]GitCommit{}
		liveByPatch := map[string][]GitCommit{}
		for _, c := range branchCommits {
			liveBySHA[c.SHA] = c
			if c.PatchID != "" {
				liveByPatch[c.PatchID] = append(liveByPatch[c.PatchID], c)
			}
		}

		missingByPatch := map[string][]domain.CommitLink{}
		for _, link := range activeLinks {
			if link.RepoName != repo.RepoName || link.PatchID == "" {
				continue
			}
			if _, stillPresent := liveBySHA[link.SHA]; stillPresent {
				continue
			}
			missingByPatch[link.PatchID] = append(missingByPatch[link.PatchID], link)
		}

		for patchID, missing := range missingByPatch {
			// 多条缺失提交共享同一 PatchID 时存在歧义，拒绝猜测以防错误替代。
			if len(missing) != 1 {
				continue
			}
			oldLink := missing[0]
			var newMatches []GitCommit
			for _, cand := range liveByPatch[patchID] {
				if cand.SHA == oldLink.SHA {
					continue
				}
				if _, err := store.GetCommitLinkByRepoSHA(ctx, repo.RepoName, cand.SHA); err == nil {
					continue
				}
				newMatches = append(newMatches, cand)
			}
			// 仅当目标分支上存在唯一一条未绑定的同 PatchID 新提交时才执行归并。
			if len(newMatches) != 1 {
				continue
			}
			replacement := newMatches[0]
			newLink := domain.CommitLink{
				ID:          uuid.NewString(),
				TaskID:      taskID,
				RepoName:    repo.RepoName,
				BranchName:  repo.BranchName,
				SHA:         replacement.SHA,
				Title:       replacement.Title,
				Author:      replacement.Author,
				CommittedAt: replacement.CommittedAt,
				PatchID:     replacement.PatchID,
				Source:      "rebase",
				CreatedAt:   time.Now().UTC(),
			}
			if err := store.SupersedeCommit(ctx, oldLink.ID, newLink); err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("归并 %s 失败: %v", shortSHA(oldLink.SHA), err))
				continue
			}
			res.Replaced = append(res.Replaced, domain.ReconcileReplacement{
				RepoName:   repo.RepoName,
				BranchName: repo.BranchName,
				OldSHA:     oldLink.SHA,
				NewSHA:     replacement.SHA,
				Title:      replacement.Title,
				PatchID:    patchID,
			})
		}
	}

	return res, nil
}
