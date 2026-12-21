package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

type CreateSubtaskInput struct {
	Title     string            `json:"title"`
	Category  string            `json:"category,omitempty"`
	Status    string            `json:"status,omitempty"`
	Detail    string            `json:"detail,omitempty"`
	SourceRef map[string]string `json:"source_ref,omitempty"`
	SortOrder int               `json:"sort_order,omitempty"`
}

type UpdateSubtaskInput struct {
	Title     *string           `json:"title,omitempty"`
	Category  *string           `json:"category,omitempty"`
	Status    *string           `json:"status,omitempty"`
	Detail    *string           `json:"detail,omitempty"`
	SourceRef map[string]string `json:"source_ref,omitempty"`
	SortOrder *int              `json:"sort_order,omitempty"`
}

type RefreshLiveStateOptions struct {
	Force  bool   `json:"force,omitempty"`
	Reason string `json:"reason,omitempty"`
}

type RefreshLiveStateResult struct {
	TaskID         string                   `json:"task_id"`
	Snapshot       *domain.TaskLiveSnapshot `json:"snapshot,omitempty"`
	SubtasksSynced int                      `json:"subtasks_synced"`
	StatusUpdated  bool                     `json:"status_updated"`
	NewStatus      string                   `json:"new_status,omitempty"`
	UsedAI         bool                     `json:"used_ai"`
	Skipped        bool                     `json:"skipped"`
	SkipReason     string                   `json:"skip_reason,omitempty"`
	FallbackErr    string                   `json:"fallback_error,omitempty"`
}

func normalizeSubtaskCategory(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "code_mr", "issue", "verification", "deployment", "investigation", "general":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "general"
	}
}

func normalizeSubtaskStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "todo", "in_progress", "blocked", "done", "canceled":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "todo"
	}
}

func (s *Service) ListTaskSubtasks(ctx context.Context, taskID string) ([]domain.TaskSubtask, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	if _, err := store.GetTask(ctx, strings.TrimSpace(taskID)); err != nil {
		return nil, err
	}
	return store.ListTaskSubtasks(ctx, strings.TrimSpace(taskID), false)
}

func (s *Service) CreateTaskSubtask(ctx context.Context, taskID string, in CreateSubtaskInput) (domain.TaskSubtask, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.TaskSubtask{}, err
	}
	tid := strings.TrimSpace(taskID)
	if _, err := store.GetTask(ctx, tid); err != nil {
		return domain.TaskSubtask{}, err
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return domain.TaskSubtask{}, fmt.Errorf("%w: 子任务标题不能为空", ErrValidation)
	}
	return store.CreateTaskSubtask(ctx, domain.TaskSubtask{
		ID:           uuid.NewString(),
		TaskID:       tid,
		Title:        title,
		Category:     normalizeSubtaskCategory(in.Category),
		Status:       normalizeSubtaskStatus(in.Status),
		Detail:       strings.TrimSpace(in.Detail),
		Source:       "manual",
		SourceRef:    in.SourceRef,
		ManualLocked: true,
		SortOrder:    in.SortOrder,
	})
}

func (s *Service) UpdateTaskSubtask(ctx context.Context, taskID, subtaskID string, in UpdateSubtaskInput) (domain.TaskSubtask, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.TaskSubtask{}, err
	}
	existing, err := store.GetTaskSubtask(ctx, strings.TrimSpace(taskID), strings.TrimSpace(subtaskID))
	if err != nil {
		return domain.TaskSubtask{}, err
	}
	if in.Title != nil {
		t := strings.TrimSpace(*in.Title)
		if t == "" {
			return domain.TaskSubtask{}, fmt.Errorf("%w: 子任务标题不能为空", ErrValidation)
		}
		existing.Title = t
	}
	if in.Category != nil {
		existing.Category = normalizeSubtaskCategory(*in.Category)
	}
	if in.Status != nil {
		existing.Status = normalizeSubtaskStatus(*in.Status)
	}
	if in.Detail != nil {
		existing.Detail = strings.TrimSpace(*in.Detail)
	}
	if in.SourceRef != nil {
		existing.SourceRef = in.SourceRef
	}
	if in.SortOrder != nil {
		existing.SortOrder = *in.SortOrder
	}
	// Any manual edit locks the subtask against automated overwrite.
	existing.ManualLocked = true
	return store.UpdateTaskSubtask(ctx, existing)
}

func (s *Service) DeleteTaskSubtask(ctx context.Context, taskID, subtaskID string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteTaskSubtask(ctx, strings.TrimSpace(taskID), strings.TrimSpace(subtaskID))
}

// SyncTaskDeterministicSubtasks reconciles deterministic, zero-LLM subtasks from
// bound MRs/PRs, real issues, active feature branches, and linked external runs.
func (s *Service) SyncTaskDeterministicSubtasks(ctx context.Context, taskID string) (int, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return 0, err
	}
	detail, err := s.GetTaskDetail(ctx, strings.TrimSpace(taskID))
	if err != nil {
		return 0, err
	}
	extRuns, _ := store.ListExternalRuns(ctx, storage.ExternalRunFilter{TaskID: detail.Task.ID, Limit: 30})

	synced := 0
	mrCoveredBranches := map[string]bool{}

	// 1. MRs / PRs -> deterministic code_mr subtasks
	for _, rl := range detail.RemoteLinks {
		kind := strings.ToLower(strings.TrimSpace(rl.RemoteKind))
		if kind == "merge_request" || kind == "mr" || kind == "pr" {
			key := strings.TrimSpace(rl.RemoteKey)
			if key == "" {
				continue
			}
			status := "in_progress"
			switch strings.ToLower(strings.TrimSpace(rl.RemoteState)) {
			case "merged":
				status = "done"
			case "closed":
				status = "canceled"
			}
			title := fmt.Sprintf("MR %s", key)
			if strings.TrimSpace(rl.Title) != "" {
				title = fmt.Sprintf("MR %s：%s", key, truncateRunes(strings.TrimSpace(rl.Title), 90))
			}
			detailText := fmt.Sprintf("状态: %s", strings.TrimSpace(rl.RemoteState))
			if strings.TrimSpace(rl.WebURL) != "" {
				detailText += " · " + strings.TrimSpace(rl.WebURL)
			}
			ref := map[string]string{
				"kind":  kind,
				"key":   key,
				"state": rl.RemoteState,
				"url":   rl.WebURL,
			}
			if _, skipped, uerr := store.UpsertAutoTaskSubtask(ctx, domain.TaskSubtask{
				TaskID:    detail.Task.ID,
				DedupKey:  "mr:" + strings.ToLower(key),
				Title:     title,
				Category:  "code_mr",
				Status:    status,
				Detail:    detailText,
				Source:    "auto_rule",
				SourceRef: ref,
				SortOrder: 10,
			}); uerr == nil && !skipped {
				synced++
			}
			// Track both full repo slug and basename to avoid duplicate branch subtask when MR exists
			if idx := strings.LastIndexAny(key, "!#"); idx > 0 {
				prefix := strings.ToLower(strings.TrimSpace(key[:idx]))
				if prefix != "" {
					mrCoveredBranches[prefix] = true
					if slash := strings.LastIndex(prefix, "/"); slash >= 0 && slash+1 < len(prefix) {
						mrCoveredBranches[prefix[slash+1:]] = true
					}
				}
			}
			continue
		}

		// 2. Real Issues -> deterministic issue subtasks
		if kind == "issue" && !isPlaceholderIssueKey(rl.RemoteKey) {
			key := strings.ToUpper(strings.TrimSpace(rl.RemoteKey))
			status := "todo"
			switch strings.ToLower(strings.TrimSpace(rl.StateCategory)) {
			case "done":
				status = "done"
			case "in_progress":
				status = "in_progress"
			}
			title := fmt.Sprintf("工单 %s", key)
			if strings.TrimSpace(rl.Title) != "" {
				title = fmt.Sprintf("工单 %s：%s", key, truncateRunes(strings.TrimSpace(rl.Title), 90))
			}
			detailText := fmt.Sprintf("状态: %s", strings.TrimSpace(rl.RemoteState))
			ref := map[string]string{
				"kind":  "issue",
				"key":   key,
				"state": rl.RemoteState,
				"url":   rl.WebURL,
			}
			if _, skipped, uerr := store.UpsertAutoTaskSubtask(ctx, domain.TaskSubtask{
				TaskID:    detail.Task.ID,
				DedupKey:  "issue:" + strings.ToLower(key),
				Title:     title,
				Category:  "issue",
				Status:    status,
				Detail:    detailText,
				Source:    "auto_rule",
				SourceRef: ref,
				SortOrder: 20,
			}); uerr == nil && !skipped {
				synced++
			}
		}
	}

	// 3. Bound non-public feature branches without any MR on the same repo
	activeBranchKeys := map[string]bool{}
	for _, rb := range detail.Repos {
		br := strings.TrimSpace(rb.BranchName)
		rn := strings.TrimSpace(rb.RepoName)
		if rn == "" || br == "" || isPublicOrBaseBranch(br, "", cfg.Git.BaseBranchPatterns...) {
			continue
		}
		if mrCoveredBranches[strings.ToLower(rn)] || mrCoveredBranches[strings.ToLower(strings.TrimSpace(rb.RepoPath))] {
			continue
		}
		dedupKey := "branch:" + strings.ToLower(rn) + ":" + br
		activeBranchKeys[dedupKey] = true
		if _, skipped, uerr := store.UpsertAutoTaskSubtask(ctx, domain.TaskSubtask{
			TaskID:   detail.Task.ID,
			DedupKey: dedupKey,
			Title:    fmt.Sprintf("分支 %s:%s（待提 MR / 合入）", rn, br),
			Category: "code_mr",
			Status:   "in_progress",
			Detail:   "已绑定特性分支，尚未关联已合并 MR",
			Source:   "auto_rule",
			SourceRef: map[string]string{
				"kind":   "branch",
				"repo":   rn,
				"branch": br,
			},
			SortOrder: 30,
		}); uerr == nil && !skipped {
			synced++
		}
	}
	if pruned, perr := store.PruneOrphanedAutoRuleSubtasksByPrefix(ctx, detail.Task.ID, "branch:", activeBranchKeys); perr == nil {
		synced += pruned
	}

	// 4. Recent External Runs -> deterministic verification subtasks
	cutoff := time.Now().AddDate(0, 0, -14)
	activeExtRunKeys := map[string]bool{}
	for _, er := range extRuns {
		if !er.CreatedAt.IsZero() && er.CreatedAt.Before(cutoff) && er.SyncedAt.Before(cutoff) {
			continue
		}
		key := strings.TrimSpace(er.ExternalKey)
		if key == "" {
			key = strings.TrimSpace(er.ExternalRunID)
		}
		if key == "" {
			continue
		}
		dedupKey := "extrun:" + strings.ToLower(er.Provider) + ":" + strings.ToLower(key)
		activeExtRunKeys[dedupKey] = true
		status := "in_progress"
		switch strings.ToLower(strings.TrimSpace(er.RunStatus)) {
		case "succeeded":
			status = "done"
		case "failed":
			status = "blocked"
		case "canceled":
			status = "canceled"
		}
		title := fmt.Sprintf("[%s] %s", er.ExternalKey, truncateRunes(strings.TrimSpace(er.Title), 80))
		if er.ExternalKey == "" {
			title = truncateRunes(strings.TrimSpace(er.Title), 90)
		}
		detailText := truncateRunes(strings.ReplaceAll(strings.TrimSpace(er.ResultSummary), "\n", " "), 160)
		if detailText == "" && strings.TrimSpace(er.ErrorMessage) != "" {
			detailText = "失败: " + truncateRunes(strings.ReplaceAll(strings.TrimSpace(er.ErrorMessage), "\n", " "), 140)
		}
		if _, skipped, uerr := store.UpsertAutoTaskSubtask(ctx, domain.TaskSubtask{
			TaskID:   detail.Task.ID,
			DedupKey: dedupKey,
			Title:    title,
			Category: "verification",
			Status:   status,
			Detail:   detailText,
			Source:   "auto_rule",
			SourceRef: map[string]string{
				"kind":     "external_run",
				"provider": er.Provider,
				"key":      key,
				"url":      er.WebURL,
			},
			SortOrder: 40,
		}); uerr == nil && !skipped {
			synced++
		}
	}
	if pruned, perr := store.PruneOrphanedAutoRuleSubtasksByPrefix(ctx, detail.Task.ID, "extrun:", activeExtRunKeys); perr == nil {
		synced += pruned
	}

	// Seed a baseline deterministic snapshot if task has never had a snapshot yet.
	if detail.Task.LiveSnapshot == nil {
		if latestSubs, lerr := store.ListTaskSubtasks(ctx, detail.Task.ID, false); lerr == nil && len(latestSubs) > 0 {
			snap := buildRuleLiveSnapshot(detail, latestSubs, "")
			nextAct := detail.Task.NextAction
			if nextAct == "" && len(snap.NextActions) > 0 {
				nextAct = snap.NextActions[0]
			}
			blocker := detail.Task.Blocker
			if blocker == "" && len(snap.Blockers) > 0 {
				blocker = strings.Join(snap.Blockers, "；")
			}
			_ = store.SaveTaskLiveSnapshot(ctx, detail.Task.ID, snap, nextAct, blocker, "", false)
		}
	}

	return synced, nil
}

func computeLiveStateFingerprint(detail domain.TaskDetail, subtasks []domain.TaskSubtask, extRuns []domain.ExternalRun) string {
	tokens := make([]string, 0, len(subtasks)+len(detail.Commits)+len(detail.RemoteLinks)+len(detail.AgentThreads)+len(extRuns)+2)
	tokens = append(tokens, "task:"+detail.Task.Status+"|"+detail.Task.Title)
	for _, st := range subtasks {
		tokens = append(tokens, fmt.Sprintf("st:%s:%s:%s:%v", st.DedupKey, st.Title, st.Status, st.ManualLocked))
	}
	for i, c := range detail.Commits {
		if i >= 25 {
			break
		}
		if strings.TrimSpace(c.SupersededBy) != "" {
			continue
		}
		tokens = append(tokens, fmt.Sprintf("c:%s:%s", c.RepoName, c.SHA))
	}
	for _, rl := range detail.RemoteLinks {
		tokens = append(tokens, fmt.Sprintf("rl:%s:%s:%s:%s", rl.RemoteKind, rl.RemoteKey, rl.RemoteState, rl.StateCategory))
	}
	for _, th := range detail.AgentThreads {
		if th.Ignored {
			continue
		}
		tokens = append(tokens, fmt.Sprintf("th:%s:%d:%d", th.ID, th.UpdatedAt.Unix(), th.MessageCount))
	}
	for _, er := range extRuns {
		tokens = append(tokens, fmt.Sprintf("er:%s:%s:%s", er.ExternalKey, er.RunStatus, er.CompletedAt))
	}
	sort.Strings(tokens)
	sum := sha256.Sum256([]byte(strings.Join(tokens, "\n")))
	return hex.EncodeToString(sum[:8])
}

func latestTaskActivityTime(detail domain.TaskDetail, extRuns []domain.ExternalRun) time.Time {
	var latest time.Time
	consider := func(t time.Time) {
		if !t.IsZero() && t.After(latest) {
			latest = t
		}
	}
	for _, th := range detail.AgentThreads {
		if !th.Ignored {
			consider(th.UpdatedAt)
		}
	}
	for _, rl := range detail.RemoteLinks {
		consider(rl.StateChangedAt)
		consider(rl.CreatedAt)
	}
	for _, c := range detail.Commits {
		if t, err := time.Parse(time.RFC3339, c.CommittedAt); err == nil {
			consider(t)
		}
		consider(c.CreatedAt)
	}
	for _, er := range extRuns {
		consider(er.SyncedAt)
	}
	return latest
}

func buildRuleLiveSnapshot(detail domain.TaskDetail, subtasks []domain.TaskSubtask, fp string) domain.TaskLiveSnapshot {
	completed := make([]string, 0)
	pending := make([]string, 0)
	blockers := make([]string, 0)
	nextActions := make([]string, 0)

	for _, st := range subtasks {
		if st.Deleted || st.Status == "canceled" {
			continue
		}
		switch st.Status {
		case "done":
			completed = append(completed, st.Title)
		case "blocked":
			item := st.Title
			if st.Detail != "" {
				item += "（" + truncateRunes(st.Detail, 80) + "）"
			}
			blockers = append(blockers, item)
			pending = append(pending, st.Title)
		default:
			pending = append(pending, st.Title)
		}
	}
	for _, p := range pending {
		if len(nextActions) >= 3 {
			break
		}
		nextActions = append(nextActions, "推进收尾："+p)
	}

	summary := fmt.Sprintf("当前共追踪 %d 个子项，已完成 %d 项，待收尾 %d 项", len(completed)+len(pending), len(completed), len(pending))
	if len(blockers) > 0 {
		summary += fmt.Sprintf("，存在 %d 项阻塞。", len(blockers))
	} else {
		summary += "。"
	}
	return domain.TaskLiveSnapshot{
		Summary:             summary,
		CompletedItems:      limitStrings(completed, 8),
		PendingItems:        limitStrings(pending, 8),
		Blockers:            limitStrings(blockers, 5),
		NextActions:         limitStrings(nextActions, 4),
		UpdatedAt:           time.Now().UTC().Format(time.RFC3339),
		UsedAI:              false,
		EvidenceFingerprint: fp,
	}
}

func limitStrings(in []string, max int) []string {
	out := make([]string, 0, min(len(in), max))
	seen := map[string]bool{}
	for _, raw := range in {
		s := strings.TrimSpace(raw)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
		if max > 0 && len(out) >= max {
			break
		}
	}
	return out
}

type llmLiveStatePayload struct {
	Summary         string   `json:"summary"`
	CompletedItems  []string `json:"completed_items"`
	PendingItems    []string `json:"pending_items"`
	Blockers        []string `json:"blockers"`
	NextActions     []string `json:"next_actions"`
	SuggestedStatus string   `json:"suggested_status"`
	SubtaskUpserts  []struct {
		DedupKey string `json:"dedup_key"`
		Title    string `json:"title"`
		Category string `json:"category"`
		Status   string `json:"status"`
		Detail   string `json:"detail"`
	} `json:"subtask_upserts"`
}

func buildLiveStatePrompt(
	ctx context.Context,
	store *storage.Store,
	detail domain.TaskDetail,
	subtasks []domain.TaskSubtask,
	extRuns []domain.ExternalRun,
	allowedStatuses []string,
) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("主任务：%s\n", detail.Task.Title))
	if detail.Task.ProductLine != "" {
		sb.WriteString(fmt.Sprintf("产品线/作用域：%s\n", detail.Task.ProductLine))
	}
	sb.WriteString(fmt.Sprintf("当前状态：%s\n", detail.Task.Status))
	if detail.Task.Description != "" {
		sb.WriteString(fmt.Sprintf("背景：%s\n", truncateRunes(detail.Task.Description, 240)))
	}
	sb.WriteString(fmt.Sprintf("可选任务状态键：%s\n\n", strings.Join(allowedStatuses, ", ")))

	if len(subtasks) > 0 {
		sb.WriteString("## 已有子任务（请复用已有 dedup_key，勿修改 locked=true 项）\n")
		for i, st := range subtasks {
			if i >= 30 {
				break
			}
			sb.WriteString(fmt.Sprintf("- key=%s | status=%s | cat=%s | source=%s | locked=%v | title=%s",
				st.DedupKey, st.Status, st.Category, st.Source, st.ManualLocked, st.Title))
			if st.Detail != "" {
				sb.WriteString(" | detail=" + truncateRunes(st.Detail, 120))
			}
			sb.WriteString("\n")
		}
		sb.WriteString("\n")
	}

	if len(detail.RemoteLinks) > 0 {
		sb.WriteString("## 关联 MR 与工单\n")
		for i, rl := range detail.RemoteLinks {
			if i >= 20 {
				break
			}
			sb.WriteString(fmt.Sprintf("- [%s] %s (%s/%s): %s\n", rl.RemoteKind, rl.RemoteKey, rl.RemoteState, rl.StateCategory, truncateRunes(rl.Title, 110)))
		}
		sb.WriteString("\n")
	}

	if len(detail.Commits) > 0 {
		sb.WriteString("## 近期 Git 提交\n")
		cnt := 0
		for _, c := range detail.Commits {
			if strings.TrimSpace(c.SupersededBy) != "" {
				continue
			}
			sb.WriteString(fmt.Sprintf("- [%s] %s@%s %s: %s\n", localDateOfRFC3339(c.CommittedAt, c.CreatedAt), c.RepoName, c.BranchName, shortSHA(c.SHA), truncateRunes(c.Title, 110)))
			cnt++
			if cnt >= 15 {
				break
			}
		}
		sb.WriteString("\n")
	}

	endDate := time.Now().Format("2006-01-02")
	startDate := time.Now().AddDate(0, 0, -7).Format("2006-01-02")
	if len(detail.AgentThreads) > 0 {
		taskTokens := extractTaskTopicTokens(detail.Task.Title, detail.Task.ProductLine)
		sb.WriteString("## 关联 AI 对话近期关键结论（按时间先后排列，后置结论覆盖早期中间态）\n")
		written := 0
		for _, th := range detail.AgentThreads {
			if th.Ignored || written >= 6 {
				continue
			}
			sn, ok := extractLiveStateThreadTimeline(ctx, store, th, taskTokens, startDate, endDate, 28, 280, 7200)
			if !ok && strings.TrimSpace(th.Summary) == "" {
				continue
			}
			if sn == "" {
				sn = truncateRunes(strings.ReplaceAll(th.Summary, "\n", " "), 420)
			}
			sb.WriteString(fmt.Sprintf("### [%s] %s\n%s\n", th.Source, truncateRunes(th.Title, 90), sn))
			written++
		}
		sb.WriteString("\n")
	}

	if len(extRuns) > 0 {
		sb.WriteString("## 外部自动执行记录\n")
		for i, er := range extRuns {
			if i >= 10 {
				break
			}
			sb.WriteString(fmt.Sprintf("- [%s] %s status=%s title=%s", er.Provider, er.ExternalKey, er.RunStatus, truncateRunes(er.Title, 90)))
			if er.ResultSummary != "" {
				sb.WriteString(" | 结论=" + truncateRunes(strings.ReplaceAll(er.ResultSummary, "\n", " "), 200))
			}
			if er.ErrorMessage != "" {
				sb.WriteString(" | 错误=" + truncateRunes(strings.ReplaceAll(er.ErrorMessage, "\n", " "), 120))
			}
			sb.WriteString("\n")
		}
		sb.WriteString("\n")
	}

	sb.WriteString(`请严格基于上述事实输出单个合法 JSON 对象（不要输出任何 Markdown 代码块围栏或额外说明），结构如下：
{
  "summary": "1-2句客观概括该任务当前整体完成情况",
  "completed_items": ["已闭环事项（精炼具体，最多6条）"],
  "pending_items": ["尚未收尾项，如未合入MR/待复测/待部署（最多6条）"],
  "blockers": ["明确阻塞点或环境风险（无则空数组，最多4条）"],
  "next_actions": ["按优先级排序的下一步动作（最多3条）"],
  "suggested_status": "根据事实推荐的状态键（如仍有未合入MR/待验证用 in_progress 或 in_review；有明确阻塞用 blocked；全部闭环用 done；不确定留空）",
  "subtask_upserts": [
    {
      "dedup_key": "topic:稳定短ASCII标识（不要覆盖已有 mr:/issue:/branch:/extrun: 前缀项）",
      "title": "具体可追踪子项标题",
      "category": "code_mr|issue|verification|deployment|investigation|general",
      "status": "todo|in_progress|blocked|done|canceled",
      "detail": "简洁事实依据"
    }
  ]
}
要求：
1. 绝不编造未出现的 MR、工单、提交或测试结果；
2. 时间演化优先：严格以时间靠后的最新结论覆盖早期的「待修/未执行/阻塞」状态；若某问题或待办在后续时间点已确认修复、复测通过、回填完成、推送 MR，或用户明确决策「暂不处理 / 保持现有范围」，必须将对应已有子任务（复用原 dedup_key，勿改 locked=true 项）更新为 done 或 canceled，严禁把已闭环或明确暂不处理的历史中间态继续留在 pending_items、blockers 或 next_actions 中；
3. 多主题对话聚焦：若关联对话中穿插了其他任务/模块的讨论，只提炼与当前主任务直接相关的结论；
4. 子任务只提炼清晰、可追踪的独立事项（最多 8 条新增/更新），不要重复创建已有 mr:/issue:/branch: 子项。`)
	return sb.String()
}

// extractTaskTopicTokens derives neutral ASCII words and CJK bigrams from a
// task's title and product line to prioritize relevant turns inside long
// multi-topic agent threads without hardcoding any domain vocabulary.
func extractTaskTopicTokens(title, productLine string) []string {
	raw := strings.ToLower(strings.TrimSpace(title + " " + productLine))
	if raw == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(tok string) {
		if tok == "" || seen[tok] {
			return
		}
		seen[tok] = true
		out = append(out, tok)
	}

	var asciiBuf strings.Builder
	var cjkRunes []rune
	flushASCII := func() {
		if asciiBuf.Len() >= 2 {
			add(asciiBuf.String())
		}
		asciiBuf.Reset()
	}
	flushCJK := func() {
		for i := 0; i+1 < len(cjkRunes); i++ {
			add(string(cjkRunes[i : i+2]))
		}
		cjkRunes = cjkRunes[:0]
	}
	for _, r := range raw {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_':
			flushCJK()
			asciiBuf.WriteRune(r)
		case r >= 0x4e00 && r <= 0x9fff:
			flushASCII()
			cjkRunes = append(cjkRunes, r)
		default:
			flushASCII()
			flushCJK()
		}
	}
	flushASCII()
	flushCJK()
	return out
}

// extractLiveStateThreadTimeline builds a chronological, timestamped timeline of
// recent assistant turns for live-state synthesis. Unlike daily progress digests
// (which pick at most 2 snippets/day), this preserves late-stage closure turns
// even inside long multi-topic threads where the very last turn switched topics.
func extractLiveStateThreadTimeline(
	ctx context.Context,
	store *storage.Store,
	th domain.AgentThread,
	taskTokens []string,
	startDate, endDate string,
	maxTurns, maxRunesPerTurn, maxTotalRunes int,
) (string, bool) {
	if !threadOverlapsRange(th, startDate, endDate) {
		return "", false
	}
	td, err := store.GetAgentThreadDetail(ctx, th.ID)
	if err != nil || len(td.Messages) == 0 {
		sum := strings.ReplaceAll(strings.TrimSpace(th.Summary), "\n", " ")
		if sum == "" {
			return "", false
		}
		return truncateRunes(sum, maxTotalRunes), true
	}

	type msgEntry struct {
		idx        int
		tsLabel    string
		text       string
		topicHits  int
	}
	var all []msgEntry
	for i, m := range td.Messages {
		mDate := localDateOfRFC3339("", m.OccurredAt)
		if !dateInRange(mDate, startDate, endDate) {
			continue
		}
		if strings.ToLower(strings.TrimSpace(m.Role)) != "assistant" {
			continue
		}
		txt := strings.ReplaceAll(strings.TrimSpace(m.Content), "\n", " ")
		if len([]rune(txt)) < 24 {
			continue
		}
		low := strings.ToLower(txt)
		hits := 0
		for _, tok := range taskTokens {
			if strings.Contains(low, tok) {
				hits++
			}
		}
		tsLabel := mDate
		if !m.OccurredAt.IsZero() {
			tsLabel = m.OccurredAt.Local().Format("01-02 15:04")
		}
		all = append(all, msgEntry{
			idx:       i,
			tsLabel:   tsLabel,
			text:      txt,
			topicHits: hits,
		})
	}
	if len(all) == 0 {
		sum := strings.ReplaceAll(strings.TrimSpace(th.Summary), "\n", " ")
		if sum == "" {
			return "", false
		}
		return truncateRunes(sum, maxTotalRunes), true
	}

	if maxTurns <= 0 {
		maxTurns = 28
	}
	pickedIdx := map[int]bool{}
	var picked []msgEntry
	addEntry := func(e msgEntry) {
		if pickedIdx[e.idx] || len(picked) >= maxTurns {
			return
		}
		pickedIdx[e.idx] = true
		picked = append(picked, e)
	}

	// If the 7-day assistant timeline already fits within maxTurns, keep every
	// turn contiguously (newest -> oldest) so follow-up push/confirm/decision
	// turns that omit repeating the module name are NEVER severed from context.
	if len(all) <= maxTurns {
		for i := len(all) - 1; i >= 0; i-- {
			addEntry(all[i])
		}
	} else {
		// Always keep a contiguous recent tail (last 14 turns) for unbroken
		// continuity of late-stage pushes, reviews, and decisions.
		tailCount := maxTurns / 2
		if tailCount < 10 {
			tailCount = 10
		}
		for i := len(all) - 1; i >= 0 && len(picked) < tailCount; i-- {
			addEntry(all[i])
		}
		// Fill remaining slots with earlier task-relevant turns AND their
		// immediate next (+1) follow-up turn (e.g. writeback / push / decision).
		if len(taskTokens) > 0 {
			for i := len(all) - 1; i >= 0 && len(picked) < maxTurns; i-- {
				if all[i].topicHits >= 2 || (len(taskTokens) <= 2 && all[i].topicHits >= 1) {
					if i+1 < len(all) && len(picked) < maxTurns {
						addEntry(all[i+1])
					}
					addEntry(all[i])
				}
			}
		}
		// Backfill any remaining capacity with most recent unselected turns.
		for i := len(all) - 1; i >= 0 && len(picked) < maxTurns; i-- {
			addEntry(all[i])
		}
	}

	// 3. Enforce total rune budget favoring the NEWEST selected turns first,
	//    then sort chronologically (oldest -> newest) for clear temporal reading.
	var budgeted []msgEntry
	usedRunes := 0
	for _, e := range picked {
		snippet := truncateRunes(e.text, maxRunesPerTurn)
		cost := len([]rune(snippet)) + 20
		if maxTotalRunes > 0 && len(budgeted) > 0 && usedRunes+cost > maxTotalRunes {
			break
		}
		e.text = snippet
		budgeted = append(budgeted, e)
		usedRunes += cost
	}
	sort.Slice(budgeted, func(i, j int) bool {
		return budgeted[i].idx < budgeted[j].idx
	})

	lines := make([]string, 0, len(budgeted))
	for _, e := range budgeted {
		lines = append(lines, fmt.Sprintf("- [%s] %s", e.tsLabel, e.text))
	}
	return strings.Join(lines, "\n"), true
}

func extractJSONObject(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start >= 0 && end > start {
		return s[start : end+1]
	}
	return s
}

// RefreshTaskLiveState reconciles deterministic subtasks and, when activity has
// changed past the configured debounce window (or Force=true), refreshes the
// task's top-level live snapshot, semantic subtasks, next_action, blocker, and status.
func (s *Service) RefreshTaskLiveState(ctx context.Context, taskID string, opts RefreshLiveStateOptions) (RefreshLiveStateResult, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return RefreshLiveStateResult{}, err
	}
	tid := strings.TrimSpace(taskID)
	syncedDet, err := s.SyncTaskDeterministicSubtasks(ctx, tid)
	if err != nil {
		return RefreshLiveStateResult{}, err
	}
	detail, err := s.GetTaskDetail(ctx, tid)
	if err != nil {
		return RefreshLiveStateResult{}, err
	}
	if detail.Task.Archived && !opts.Force {
		return RefreshLiveStateResult{TaskID: tid, SubtasksSynced: syncedDet, Skipped: true, SkipReason: "已归档任务跳过自动刷新"}, nil
	}

	extRuns, _ := store.ListExternalRuns(ctx, storage.ExternalRunFilter{TaskID: tid, Limit: 25})
	subtasks := detail.Subtasks
	fp := computeLiveStateFingerprint(detail, subtasks, extRuns)

	lastFP, lastUpdRaw, statusLockedRaw, _ := store.GetTaskLiveSnapshotMeta(ctx, tid)
	hasSignals := len(subtasks) > 0 || len(detail.Commits) > 0 || len(detail.RemoteLinks) > 0 || len(detail.AgentThreads) > 0 || len(extRuns) > 0
	if !hasSignals {
		return RefreshLiveStateResult{
			TaskID:         tid,
			SubtasksSynced: syncedDet,
			Skipped:        true,
			SkipReason:     "任务暂无可提炼的活动信号",
		}, nil
	}

	if !opts.Force {
		if lastFP == fp && detail.Task.LiveSnapshot != nil {
			return RefreshLiveStateResult{
				TaskID:         tid,
				Snapshot:       detail.Task.LiveSnapshot,
				SubtasksSynced: syncedDet,
				Skipped:        true,
				SkipReason:     "活动指纹未变化",
			}, nil
		}
		if lastUpd := parseRFC3339Any(lastUpdRaw); !lastUpd.IsZero() {
			debounce := time.Duration(cfg.AutoTriage.DebounceMinutes) * time.Minute
			if debounce <= 0 {
				debounce = 15 * time.Minute
			}
			if time.Since(lastUpd) < debounce {
				return RefreshLiveStateResult{
					TaskID:         tid,
					Snapshot:       detail.Task.LiveSnapshot,
					SubtasksSynced: syncedDet,
					Skipped:        true,
					SkipReason:     "处于防抖窗口内",
				}, nil
			}
		}
	}

	allowedStatuses := make([]string, 0, len(cfg.Workflow.TaskStatuses))
	for _, st := range cfg.Workflow.TaskStatuses {
		allowedStatuses = append(allowedStatuses, st.Key)
	}
	prompt := buildLiveStatePrompt(ctx, store, detail, subtasks, extRuns, allowedStatuses)

	route := cfg.AutoTriage.LLMRoute
	if strings.TrimSpace(route) == "" {
		route = "digest"
	}
	llmCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	aiRaw, _, llmErr := s.GenerateWithLLM(llmCtx, route, "", prompt, components.GenerateOptions{
		System:      "你是严谨的工程任务态势维护引擎。只依据真实信号输出合法 JSON，不编造事实，不覆盖用户锁定项。",
		MaxTokens:   1400,
		Temperature: 0.15,
	})

	var snap domain.TaskLiveSnapshot
	usedAI := false
	fbErr := ""
	suggestedStatus := ""
	aiSynced := 0

	if llmErr == nil && strings.TrimSpace(aiRaw) != "" {
		var parsed llmLiveStatePayload
		if jerr := json.Unmarshal([]byte(extractJSONObject(aiRaw)), &parsed); jerr == nil && strings.TrimSpace(parsed.Summary) != "" {
			usedAI = true
			for _, u := range parsed.SubtaskUpserts {
				title := strings.TrimSpace(u.Title)
				dk := strings.TrimSpace(u.DedupKey)
				if title == "" {
					continue
				}
				if dk == "" {
					dk = "topic:" + sanitizeSubtaskSlug(title)
				}
				// Never let AI overwrite deterministic keys
				lowDK := strings.ToLower(dk)
				if strings.HasPrefix(lowDK, "mr:") || strings.HasPrefix(lowDK, "issue:") || strings.HasPrefix(lowDK, "branch:") || strings.HasPrefix(lowDK, "extrun:") {
					continue
				}
				if _, skipped, uerr := store.UpsertAutoTaskSubtask(ctx, domain.TaskSubtask{
					TaskID:    tid,
					DedupKey:  dk,
					Title:     truncateRunes(title, 120),
					Category:  normalizeSubtaskCategory(u.Category),
					Status:    normalizeSubtaskStatus(u.Status),
					Detail:    truncateRunes(strings.TrimSpace(u.Detail), 240),
					Source:    "auto_ai",
					SortOrder: 50,
				}); uerr == nil && !skipped {
					aiSynced++
				}
			}
			snap = domain.TaskLiveSnapshot{
				Summary:             truncateRunes(strings.TrimSpace(parsed.Summary), 320),
				CompletedItems:      limitStrings(parsed.CompletedItems, 8),
				PendingItems:        limitStrings(parsed.PendingItems, 8),
				Blockers:            limitStrings(parsed.Blockers, 5),
				NextActions:         limitStrings(parsed.NextActions, 4),
				UpdatedAt:           time.Now().UTC().Format(time.RFC3339),
				UsedAI:              true,
				EvidenceFingerprint: fp,
			}
			suggestedStatus = strings.TrimSpace(parsed.SuggestedStatus)
		} else if jerr != nil {
			fbErr = "parse json: " + jerr.Error()
			log.Printf("[live_state] task=%s json parse failed: %v", tid, jerr)
		}
	} else if llmErr != nil {
		fbErr = llmErr.Error()
		if !errors.Is(llmErr, context.Canceled) {
			log.Printf("[live_state] task=%s llm failed: %v", tid, llmErr)
		}
	}

	// Re-fetch subtasks after AI upserts to keep fingerprint & status safety check accurate
	latestSubs, _ := store.ListTaskSubtasks(ctx, tid, false)
	if !usedAI {
		snap = buildRuleLiveSnapshot(detail, latestSubs, fp)
	} else {
		// Recompute fingerprint including new AI subtasks so next cycle does not immediately re-trigger
		snap.EvidenceFingerprint = computeLiveStateFingerprint(detail, latestSubs, extRuns)
	}

	nextAction := detail.Task.NextAction
	if len(snap.NextActions) > 0 {
		nextAction = snap.NextActions[0]
	}
	blocker := ""
	if len(snap.Blockers) > 0 {
		blocker = strings.Join(snap.Blockers, "；")
	}

	updateStatus := false
	newStatus := ""
	if cfg.AutoTriage.AutoUpdateTaskStatus && !detail.Task.Archived && suggestedStatus != "" &&
		suggestedStatus != detail.Task.Status && cfg.HasStatus(suggestedStatus) {
		lockedAt := parseRFC3339Any(statusLockedRaw)
		latestAct := latestTaskActivityTime(detail, extRuns)
		statusLocked := !lockedAt.IsZero() && (latestAct.IsZero() || !latestAct.After(lockedAt))
		if !statusLocked {
			// Guard against premature done when open MRs or unfinished subtasks remain.
			if cfg.StatusCategory(suggestedStatus) == "done" {
				hasPending := detail.Task.OpenMRCount > 0
				for _, st := range latestSubs {
					if !st.Deleted && st.Status != "done" && st.Status != "canceled" {
						hasPending = true
						break
					}
				}
				if hasPending {
					suggestedStatus = ""
				}
			}
			if suggestedStatus != "" && suggestedStatus != detail.Task.Status {
				updateStatus = true
				newStatus = suggestedStatus
			}
		}
	}

	if err := store.SaveTaskLiveSnapshot(ctx, tid, snap, nextAction, blocker, newStatus, updateStatus); err != nil {
		return RefreshLiveStateResult{}, err
	}

	return RefreshLiveStateResult{
		TaskID:         tid,
		Snapshot:       &snap,
		SubtasksSynced: syncedDet + aiSynced,
		StatusUpdated:  updateStatus,
		NewStatus:      newStatus,
		UsedAI:         usedAI,
		FallbackErr:    fbErr,
	}, nil
}

func parseRFC3339Any(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	return time.Time{}
}

func sanitizeSubtaskSlug(s string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(s))))
	return hex.EncodeToString(sum[:6])
}
