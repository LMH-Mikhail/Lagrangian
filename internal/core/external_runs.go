// 本文件实现外部 Agent 编排平台（agent_orchestrator，如 Multica）执行记录的拉取同步、
// 保守两级自动关联任务、跨产品作用域冲突纠偏，以及待反馈状态推送与评论双向回传。
// 关键不变量：自动关联严格校检产品/版本作用域避免跨产品错配，纠偏永不覆写人工绑定（manual）；
// 首次同步发现的新记录受 2 小时新鲜度窗口限制，防止历史积压数据刷屏机器人。
package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

const externalRunFreshNotifyWindow = 2 * time.Hour

// externalRunFeedbackReason 判断外部执行记录是否处于需人工介入状态（blocked / failed / timeout / in_review），
// 并返回面向用户的中文状态标签。
func externalRunFeedbackReason(er domain.ExternalRun) (bool, string) {
	ist := strings.ToLower(strings.TrimSpace(er.IssueStatus))
	rst := strings.ToLower(strings.TrimSpace(er.RunStatus))
	if ist == "blocked" {
		return true, "受阻待处理"
	}
	if rst == "failed" || rst == "timeout" {
		return true, "执行失败"
	}
	if ist == "in_review" {
		return true, "待验收 / 待确认"
	}
	return false, ""
}

func externalRunFeedbackDigest(er domain.ExternalRun) string {
	raw := strings.TrimSpace(er.ResultSummary) + "|" + strings.TrimSpace(er.ErrorMessage)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:4])
}

func formatExternalRunFeedbackNotificationMD(er domain.ExternalRun, reason string) (string, string) {
	key := nonEmpty(er.ExternalKey, er.ExternalRunID)
	provider := nonEmpty(er.Provider, "外部编排")
	title := fmt.Sprintf("外部任务需反馈 · %s（%s）", key, reason)

	var lines []string
	lines = append(lines, fmt.Sprintf("### %s 任务需要你的反馈（%s）", provider, reason), "")
	if er.WebURL != "" {
		lines = append(lines, fmt.Sprintf("- **外部工单**：[`%s`](%s) %s", key, er.WebURL, strings.TrimSpace(er.Title)))
	} else {
		lines = append(lines, fmt.Sprintf("- **外部工单**：`%s` %s", key, strings.TrimSpace(er.Title)))
	}
	if er.TaskTitle != "" {
		lines = append(lines, fmt.Sprintf("- **关联任务**：%s", er.TaskTitle))
	}
	meta := fmt.Sprintf("工单状态 `%s` · 运行状态 `%s`", nonEmpty(er.IssueStatus, "unknown"), nonEmpty(er.RunStatus, "unknown"))
	if er.AgentName != "" {
		meta += fmt.Sprintf(" · Agent `%s`", er.AgentName)
	}
	lines = append(lines, "- **当前状态**："+meta)

	summary := strings.TrimSpace(er.ResultSummary)
	if summary == "" {
		summary = strings.TrimSpace(er.ErrorMessage)
	}
	if summary != "" {
		lines = append(lines, "", "**最新反馈 / 阻塞说明：**", truncateRunes(summary, 700))
	}
	lines = append(lines,
		"",
		fmt.Sprintf("回复 **`回复 %s：你的处理意见`** 即可直接回传至 %s 并唤醒续跑（若仅留言不触发续跑，请在内容中说明「仅留言」）。", key, provider),
	)
	return title, strings.Join(lines, "\n")
}

// isPredominantlyEnglish 判断反馈文本是否以英文为主（ASCII 字母数 >= 40 且中文字符占比低于 20%），
// 仅对以英文为主的外部 Agent 输出触发中文摘要精炼，已为中文的反馈零额外模型开销。
func isPredominantlyEnglish(s string) bool {
	var asciiLetters, cjk int
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			asciiLetters++
		case unicode.Is(unicode.Han, r):
			cjk++
		}
	}
	if asciiLetters < 40 {
		return false
	}
	total := asciiLetters + cjk
	return total > 0 && float64(cjk)/float64(total) < 0.2
}

// localizeExternalRunFeedbackWithLLM 在外部编排平台反馈正文以英文为主时，通过已配置的 bot 路由模型
// 将其提炼为简洁中文摘要（带 12s 超时保护，未配置模型或调用失败时自动回退原文，绝不阻塞通知下发）。
func (s *Service) localizeExternalRunFeedbackWithLLM(ctx context.Context, er domain.ExternalRun, reason, rawSummary string) string {
	trimmed := strings.TrimSpace(rawSummary)
	if trimmed == "" || !isPredominantlyEnglish(trimmed) {
		return trimmed
	}
	prompt := fmt.Sprintf(
		"请将下面来自外部自动化平台的英文反馈/运行日志，提炼并翻译为面向研发负责人的简洁中文反馈摘要。\n"+
			"硬性要求：\n"+
			"1. 全程使用简体中文，仅保留工单号、用例编号、版本号、分支名或关键接口路径等专有标识；\n"+
			"2. 只基于给定原文事实提炼，严禁编造未出现的结论或数字；\n"+
			"3. 重点写清：当前做到哪一步 / 实测通过或失败结果 / 阻塞点或需要人工确认的事项；\n"+
			"4. 控制在 260 字以内，直接输出正文，不要加多余寒暄或标题。\n\n"+
			"外部工单：%s %s\n当前状态：%s（工单：%s / 运行：%s）\n原始英文内容：\n%s",
		nonEmpty(er.ExternalKey, er.ExternalRunID),
		strings.TrimSpace(er.Title),
		reason,
		nonEmpty(er.IssueStatus, "unknown"),
		nonEmpty(er.RunStatus, "unknown"),
		truncateRunes(trimmed, 1800),
	)
	llmCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	out, _, err := s.GenerateWithLLM(llmCtx, "bot", "", prompt, components.GenerateOptions{
		System:      "你是精准、客观的工程摘要助手，负责将英文自动化执行反馈翻译提炼为简明中文。",
		Temperature: 0.1,
		MaxTokens:   512,
	})
	if err != nil || strings.TrimSpace(out) == "" {
		return trimmed
	}
	return strings.TrimSpace(out)
}

func (s *Service) buildOrchestrator(conn domain.IntegrationConnection) (components.AgentOrchestrator, error) {
	spec, ok := components.GetOrchestratorDriver(conn.Driver)
	if !ok {
		return nil, fmt.Errorf("不支持的外部编排平台驱动 %q", conn.Driver)
	}
	sec, _ := s.resolveSecret(conn.SecretRef)
	if strings.TrimSpace(sec) == "" {
		return nil, fmt.Errorf("连接 %s 缺少凭据", conn.Name)
	}
	return spec.NewClient(components.DriverConfig{
		ID:       conn.ID,
		Name:     conn.Name,
		BaseURL:  conn.BaseURL,
		AuthType: conn.AuthType,
		Username: conn.Username,
		Secret:   sec,
		Options:  conn.Options,
	}), nil
}

func parseCSVOption(opts map[string]string, key string) []string {
	if opts == nil {
		return nil
	}
	raw := strings.TrimSpace(opts[key])
	if raw == "" {
		return nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '，' || r == ';' || r == '\n'
	})
	var out []string
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func parseBoolOption(opts map[string]string, key string, fallback bool) bool {
	if opts == nil {
		return fallback
	}
	raw, ok := opts[key]
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func parseExternalRunSyncOptions(conn domain.IntegrationConnection) components.ExternalRunSyncOptions {
	windowDays := 14
	if conn.Options != nil {
		if v, err := strconv.Atoi(strings.TrimSpace(conn.Options["sync_window_days"])); err == nil && v > 0 && v <= 180 {
			windowDays = v
		}
	}
	appURL := ""
	if conn.Options != nil {
		appURL = strings.TrimSpace(conn.Options["app_url"])
	}
	return components.ExternalRunSyncOptions{
		AppURL:           appURL,
		Workspaces:       parseCSVOption(conn.Options, "workspaces"),
		SyncCreatedByMe:  parseBoolOption(conn.Options, "sync_created_by_me", true),
		SyncAssignedToMe: parseBoolOption(conn.Options, "sync_assigned_to_me", true),
		AgentFilter:      parseCSVOption(conn.Options, "agent_filter"),
		ProjectFilter:    parseCSVOption(conn.Options, "project_filter"),
		AutopilotFilter:  parseCSVOption(conn.Options, "autopilot_filter"),
		WindowDays:       windowDays,
		MaxIssuesPerWS:   120,
	}
}

// ListExternalRuns 按过滤条件查询已同步的外部编排执行记录。
func (s *Service) ListExternalRuns(ctx context.Context, filter storage.ExternalRunFilter) ([]domain.ExternalRun, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListExternalRuns(ctx, filter)
}

// LinkExternalRunTask 手动将外部执行记录绑定到指定任务（传空 taskID 表示解除绑定），
// 标记 LinkSource="manual" 以保护其不被后续自动纠偏改写。
func (s *Service) LinkExternalRunTask(ctx context.Context, runID, taskID string) (domain.ExternalRun, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.ExternalRun{}, err
	}
	runID = strings.TrimSpace(runID)
	taskID = strings.TrimSpace(taskID)
	if runID == "" {
		return domain.ExternalRun{}, fmt.Errorf("%w: 执行记录 ID 不能为空", ErrValidation)
	}
	if taskID != "" {
		if _, err := store.GetTask(ctx, taskID); err != nil {
			return domain.ExternalRun{}, err
		}
	}
	return store.LinkExternalRunTask(ctx, runID, taskID, "manual")
}

// ListExternalRunsNeedingFeedback 返回近 14 天处于受阻、失败、超时或待验收状态的外部执行记录，
// 按外部工单去重，仅保留每个外部工单的最新一次运行状态供集中处理。
func (s *Service) ListExternalRunsNeedingFeedback(ctx context.Context, limit int) ([]domain.ExternalRun, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 50 {
		limit = 15
	}
	runs, err := store.ListExternalRuns(ctx, storage.ExternalRunFilter{Limit: 120})
	if err != nil {
		return nil, err
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -14)
	seenIssue := map[string]bool{}
	out := make([]domain.ExternalRun, 0, limit)
	for _, er := range runs {
		issueDedup := strings.ToLower(nonEmpty(er.ExternalIssueID, nonEmpty(er.ExternalKey, er.ID)))
		if seenIssue[issueDedup] {
			continue
		}
		seenIssue[issueDedup] = true
		if needs, _ := externalRunFeedbackReason(er); !needs {
			continue
		}
		if evTime, ok := parseFlexibleTimestamp(nonEmpty(er.CompletedAt, er.StartedAt)); ok && evTime.Before(cutoff) {
			continue
		}
		out = append(out, er)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (s *Service) resolveExternalRunByRef(ctx context.Context, store *storage.Store, ref string) (domain.ExternalRun, error) {
	q := strings.TrimSpace(ref)
	if q == "" {
		return domain.ExternalRun{}, fmt.Errorf("%w: 外部任务编号或 ID 不能为空", ErrValidation)
	}
	if er, err := store.GetExternalRun(ctx, q); err == nil {
		return er, nil
	}
	runs, err := store.ListExternalRuns(ctx, storage.ExternalRunFilter{Limit: 200})
	if err != nil {
		return domain.ExternalRun{}, err
	}
	ql := strings.ToLower(q)
	for _, er := range runs {
		if strings.EqualFold(strings.TrimSpace(er.ExternalKey), q) ||
			strings.EqualFold(strings.TrimSpace(er.ExternalIssueID), q) ||
			strings.EqualFold(strings.TrimSpace(er.ExternalRunID), q) {
			return er, nil
		}
	}
	for _, er := range runs {
		if strings.Contains(strings.ToLower(er.Title), ql) {
			return er, nil
		}
	}
	return domain.ExternalRun{}, fmt.Errorf("%w: 未找到匹配的外部编排任务 %q", storage.ErrNotFound, q)
}

// ListExternalRunComments 通过外部编排驱动实时拉取指定执行记录对应工单的评论时间线；
// ref 支持内部 ID、ExternalKey、ExternalIssueID、ExternalRunID 或标题子串匹配。
func (s *Service) ListExternalRunComments(ctx context.Context, ref string) ([]components.OrchestratorIssueComment, domain.ExternalRun, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, domain.ExternalRun{}, err
	}
	run, err := s.resolveExternalRunByRef(ctx, store, ref)
	if err != nil {
		return nil, domain.ExternalRun{}, err
	}
	conn, err := store.GetConnection(ctx, run.ConnectionID)
	if err != nil {
		return nil, domain.ExternalRun{}, err
	}
	orch, err := s.buildOrchestrator(conn)
	if err != nil {
		return nil, domain.ExternalRun{}, err
	}
	replier, ok := orch.(components.OrchestratorReplier)
	if !ok {
		return nil, domain.ExternalRun{}, fmt.Errorf("%w: 外部编排驱动 %s 暂不支持读取评论", ErrValidation, conn.Driver)
	}
	comments, err := replier.ListIssueComments(ctx, run.WorkspaceName, nonEmpty(run.ExternalIssueID, run.ExternalKey))
	return comments, run, err
}

// ReplyExternalRun 将用户处理意见回传至外部编排平台对应工单，并在 resume=true 时触发解除阻塞与唤醒续跑；
// 若远端工单状态发生变化，会同步更新本地 ExternalRun 记录并刷新关联任务的确定性子任务。
func (s *Service) ReplyExternalRun(ctx context.Context, ref, message string, resume bool) (components.OrchestratorReplyResult, domain.ExternalRun, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return components.OrchestratorReplyResult{}, domain.ExternalRun{}, err
	}
	msg := strings.TrimSpace(message)
	if msg == "" {
		return components.OrchestratorReplyResult{}, domain.ExternalRun{}, fmt.Errorf("%w: 回复内容不能为空", ErrValidation)
	}
	run, err := s.resolveExternalRunByRef(ctx, store, ref)
	if err != nil {
		return components.OrchestratorReplyResult{}, domain.ExternalRun{}, err
	}
	conn, err := store.GetConnection(ctx, run.ConnectionID)
	if err != nil {
		return components.OrchestratorReplyResult{}, domain.ExternalRun{}, err
	}
	orch, err := s.buildOrchestrator(conn)
	if err != nil {
		return components.OrchestratorReplyResult{}, domain.ExternalRun{}, err
	}
	replier, ok := orch.(components.OrchestratorReplier)
	if !ok {
		return components.OrchestratorReplyResult{}, domain.ExternalRun{}, fmt.Errorf("%w: 外部编排驱动 %s 暂不支持回传回复", ErrValidation, conn.Driver)
	}
	appURL := ""
	if conn.Options != nil {
		appURL = strings.TrimSpace(conn.Options["app_url"])
	}
	replyRes, err := replier.ReplyIssue(ctx, components.OrchestratorReplyRequest{
		Workspace: run.WorkspaceName,
		IssueID:   nonEmpty(run.ExternalIssueID, run.ExternalKey),
		Content:   msg,
		Resume:    resume,
		AgentName: run.AgentName,
		AppURL:    appURL,
	})
	if err != nil {
		return components.OrchestratorReplyResult{}, run, err
	}
	if replyRes.StatusChanged && replyRes.IssueStatus != "" {
		run.IssueStatus = replyRes.IssueStatus
		run.SyncedAt = time.Now().UTC()
		if updated, _, uerr := store.UpsertExternalRun(ctx, run); uerr == nil {
			run = updated
		}
		if run.TaskID != "" {
			_, _ = s.SyncTaskDeterministicSubtasks(ctx, run.TaskID)
		}
	}
	return replyRes, run, nil
}

// SyncExternalRuns 拉取单个（connectionID 非空）或全部已启用 agent_orchestrator 连接的执行记录，
// 完成自动任务关联、状态变更反馈通知入队、确定性子任务刷新与历史跨作用域纠偏。
func (s *Service) SyncExternalRuns(ctx context.Context, connectionID string) (domain.ExternalRunSyncResult, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.ExternalRunSyncResult{}, err
	}

	var conns []domain.IntegrationConnection
	if cid := strings.TrimSpace(connectionID); cid != "" {
		c, err := store.GetConnection(ctx, cid)
		if err != nil {
			return domain.ExternalRunSyncResult{}, err
		}
		if c.Kind != "agent_orchestrator" {
			return domain.ExternalRunSyncResult{}, fmt.Errorf("%w: 连接 %s 不是外部编排平台", ErrValidation, c.Name)
		}
		conns = []domain.IntegrationConnection{c}
	} else {
		all, err := store.ListConnections(ctx, "agent_orchestrator")
		if err != nil {
			return domain.ExternalRunSyncResult{}, err
		}
		for _, c := range all {
			if c.Enabled {
				conns = append(conns, c)
			}
		}
	}

	res := domain.ExternalRunSyncResult{
		ConnectionID: strings.TrimSpace(connectionID),
		Connections:  len(conns),
		SyncedAt:     time.Now().UTC().Format(time.RFC3339),
	}
	if len(conns) == 0 {
		return res, nil
	}

	cfg := s.Config()
	openTasks, _ := store.ListTasks(ctx, storage.TaskFilter{IncludeArchived: false})
	activeTasks := make([]domain.Task, 0, len(openTasks))
	pausedTaskIDs := map[string]bool{}
	for _, t := range openTasks {
		if cfg.IsPausedStatus(t.Status) {
			pausedTaskIDs[t.ID] = true
			continue
		}
		activeTasks = append(activeTasks, t)
	}
	now := time.Now().UTC()

	for _, conn := range conns {
		orch, berr := s.buildOrchestrator(conn)
		if berr != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("%s: %v", conn.Name, berr))
			continue
		}
		opts := parseExternalRunSyncOptions(conn)
		records, serr := orch.SyncRuns(ctx, opts)
		conn.LastCheckedAt = now.Format(time.RFC3339)
		conn.UpdatedAt = now
		if serr != nil {
			conn.LastError = serr.Error()
			_, _ = store.UpdateConnection(ctx, conn)
			res.Errors = append(res.Errors, fmt.Sprintf("%s: %v", conn.Name, serr))
			continue
		}
		conn.LastError = ""
		_, _ = store.UpdateConnection(ctx, conn)

		res.Fetched += len(records)
		existingRuns, _ := store.ListExternalRuns(ctx, storage.ExternalRunFilter{ConnectionID: conn.ID, Limit: 300})
		prevByRunID := make(map[string]domain.ExternalRun, len(existingRuns))
		for _, prev := range existingRuns {
			if prev.ExternalRunID != "" {
				prevByRunID[prev.ExternalRunID] = prev
			}
		}

		dirtyTaskIDs := map[string]bool{}
		for _, rec := range records {
			prevRun, hadPrev := prevByRunID[rec.ExternalRunID]
			taskID, linkSource := resolveAutoLinkedTask(ctx, store, activeTasks, rec)
			saved, changed, uerr := store.UpsertExternalRun(ctx, domain.ExternalRun{
				ConnectionID:    conn.ID,
				Provider:        rec.Provider,
				WorkspaceName:   rec.WorkspaceName,
				ExternalIssueID: rec.ExternalIssueID,
				ExternalKey:     rec.ExternalKey,
				ExternalRunID:   rec.ExternalRunID,
				ParentKey:       rec.ParentKey,
				ProjectName:     rec.ProjectName,
				AgentName:       rec.AgentName,
				Title:           rec.Title,
				IssueStatus:     rec.IssueStatus,
				RunStatus:       rec.RunStatus,
				StartedAt:       rec.StartedAt,
				CompletedAt:     rec.CompletedAt,
				DurationSec:     rec.DurationSec,
				ResultSummary:   rec.ResultSummary,
				ErrorMessage:    rec.ErrorMessage,
				WebURL:          rec.WebURL,
				TaskID:          taskID,
				LinkSource:      linkSource,
				SyncedAt:        now,
			})
			if uerr != nil {
				res.Errors = append(res.Errors, fmt.Sprintf("upsert %s: %v", rec.ExternalRunID, uerr))
				continue
			}
			if changed {
				res.Upserted++
				if saved.TaskID != "" {
					if saved.LinkSource == "auto" {
						res.AutoLinked++
					}
					if !pausedTaskIDs[saved.TaskID] {
						dirtyTaskIDs[saved.TaskID] = true
					}
				}
				if (saved.TaskID == "" || !pausedTaskIDs[saved.TaskID]) {
				if needsFeedback, reason := externalRunFeedbackReason(saved); needsFeedback {
					shouldNotify := false
					if hadPrev {
						prevNeeds, _ := externalRunFeedbackReason(prevRun)
						if !prevNeeds ||
							!strings.EqualFold(prevRun.IssueStatus, saved.IssueStatus) ||
							!strings.EqualFold(prevRun.RunStatus, saved.RunStatus) ||
							(strings.TrimSpace(saved.ResultSummary) != "" && strings.TrimSpace(saved.ResultSummary) != strings.TrimSpace(prevRun.ResultSummary)) {
							shouldNotify = true
						}
					} else {
						// 首次同步发现的新记录仅在 2 小时新鲜度窗口内触发机器人提醒，避免历史积压工单一次性刷屏。
						evTime, hasEvTime := parseFlexibleTimestamp(nonEmpty(saved.CompletedAt, saved.StartedAt))
						if !hasEvTime || now.Sub(evTime) <= externalRunFreshNotifyWindow {
							shouldNotify = true
						}
					}
					if shouldNotify {
						if saved.TaskID != "" && saved.TaskTitle == "" {
							for _, tk := range activeTasks {
								if tk.ID == saved.TaskID {
									saved.TaskTitle = tk.Title
									break
								}
							}
						}
						dedupeKey := fmt.Sprintf("extrun_feedback:%s:%s:%s:%s",
							nonEmpty(saved.ExternalRunID, saved.ID),
							strings.ToLower(strings.TrimSpace(saved.IssueStatus)),
							strings.ToLower(strings.TrimSpace(saved.RunStatus)),
							externalRunFeedbackDigest(saved),
						)
						notifyRun := saved
						if rawSummary := nonEmpty(notifyRun.ResultSummary, notifyRun.ErrorMessage); rawSummary != "" {
							localized := s.localizeExternalRunFeedbackWithLLM(ctx, notifyRun, reason, rawSummary)
							if notifyRun.ResultSummary != "" {
								notifyRun.ResultSummary = localized
							} else {
								notifyRun.ErrorMessage = localized
							}
						}
						notifyTitle, notifyMD := formatExternalRunFeedbackNotificationMD(notifyRun, reason)
						s.enqueueRunnerBotMessage(ctx, cfg, notifyTitle, notifyMD, dedupeKey)
					}
				}
				}
			}
		}
		for tid := range dirtyTaskIDs {
			_, _ = s.SyncTaskDeterministicSubtasks(ctx, tid)
		}
	}

	reconciled := s.reconcileCrossScopeExternalRuns(ctx, store, activeTasks)
	if res.Upserted > 0 || len(res.Errors) > 0 || reconciled > 0 {
		log.Printf("[external_runs] conns=%d fetched=%d changed=%d unchanged=%d auto_linked=%d reconciled=%d errors=%d",
			res.Connections, res.Fetched, res.Upserted, res.Fetched-res.Upserted, res.AutoLinked, reconciled, len(res.Errors))
	}
	return res, nil
}

// reconcileCrossScopeExternalRuns 巡检并修复历史自动关联记录中的硬性产品/版本作用域冲突，
// 严格跳过用户手工绑定（LinkSource=="manual"）记录，并在解绑/改绑后同步受影响任务的子任务。
func (s *Service) reconcileCrossScopeExternalRuns(ctx context.Context, store *storage.Store, tasks []domain.Task) int {
	if len(tasks) == 0 {
		return 0
	}
	knownScopes := map[string]bool{}
	taskScopeByID := map[string][2]string{}
	for _, t := range tasks {
		sc, ver := extractScopePrefixAndVersion(t.Title, t.ProductLine)
		taskScopeByID[t.ID] = [2]string{sc, ver}
		if sc != "" {
			knownScopes[sc] = true
		}
	}
	if len(knownScopes) == 0 {
		return 0
	}
	runs, err := store.ListExternalRuns(ctx, storage.ExternalRunFilter{Limit: 300})
	if err != nil {
		return 0
	}
	fixed := 0
	affectedTasks := map[string]bool{}
	for _, er := range runs {
		if strings.TrimSpace(er.TaskID) == "" || er.LinkSource == "manual" {
			continue
		}
		tv, exists := taskScopeByID[er.TaskID]
		if !exists {
			continue
		}
		recScopes, recVersions := detectRecordScopes(er.Title+" "+er.ProjectName, knownScopes)
		if !externalRecordConflictsWithTask(recScopes, recVersions, tv[0], tv[1]) {
			continue
		}
		oldTaskID := er.TaskID
		newTaskID, newSource := resolveAutoLinkedTask(ctx, store, tasks, components.ExternalRunRecord{
			ExternalKey:   er.ExternalKey,
			ParentKey:     er.ParentKey,
			ProjectName:   er.ProjectName,
			Title:         er.Title,
			ResultSummary: er.ResultSummary,
		})
		if newTaskID == oldTaskID {
			newTaskID = ""
			newSource = ""
		}
		if _, lerr := store.LinkExternalRunTask(ctx, er.ID, newTaskID, newSource); lerr == nil {
			fixed++
			affectedTasks[oldTaskID] = true
			if newTaskID != "" {
				affectedTasks[newTaskID] = true
			}
		}
	}
	for tid := range affectedTasks {
		_, _ = s.SyncTaskDeterministicSubtasks(ctx, tid)
	}
	return fixed
}

func externalRecordConflictsWithTask(recScopes map[string]bool, recScopeVersions map[string]string, taskScope, taskVer string) bool {
	if taskScope == "" || len(recScopes) == 0 {
		return false
	}
	if !recScopes[taskScope] {
		return true
	}
	if taskVer != "" {
		if rv := recScopeVersions[taskScope]; rv != "" && rv != taskVer {
			return true
		}
	}
	return false
}

// resolveAutoLinkedTask 执行保守两级任务自动匹配：
//  1. 优先继承同 ExternalKey 或 ParentKey 的既有任务关联（仍需通过产品/版本作用域兼容校验）；
//  2. 基于作用域命中、标题包含、AutoScope 关键词与分词重合度对活跃任务打分，仅在最高分 >= 4
//     且严格领先次高分时建立关联，宁缺毋滥以防止跨任务误绑定。
func resolveAutoLinkedTask(ctx context.Context, store *storage.Store, tasks []domain.Task, rec components.ExternalRunRecord) (string, string) {
	// 从活跃任务派生通用产品前缀与版本号，确保显式归属某产品/版本的记录绝不跨界挂入其他任务（含一级键继承）。
	knownScopes := map[string]bool{}
	taskScopes := make([]string, len(tasks))
	taskVersions := make([]string, len(tasks))
	taskScopeByID := make(map[string][2]string, len(tasks))
	for i, t := range tasks {
		sc, ver := extractScopePrefixAndVersion(t.Title, t.ProductLine)
		taskScopes[i] = sc
		taskVersions[i] = ver
		taskScopeByID[t.ID] = [2]string{sc, ver}
		if sc != "" {
			knownScopes[sc] = true
		}
	}
	recScopes, recScopeVersions := detectRecordScopes(rec.Title+" "+rec.ProjectName, knownScopes)

	isCompatibleTask := func(tid string) bool {
		if tid == "" {
			return false
		}
		tv, ok := taskScopeByID[tid]
		if !ok {
			return true
		}
		return !externalRecordConflictsWithTask(recScopes, recScopeVersions, tv[0], tv[1])
	}

	if tid := store.FindLinkedTaskByExternalKey(ctx, rec.ExternalKey); isCompatibleTask(tid) {
		return tid, "auto"
	}
	if rec.ParentKey != "" {
		if tid := store.FindLinkedTaskByExternalKey(ctx, rec.ParentKey); isCompatibleTask(tid) {
			return tid, "auto"
		}
	}

	corpus := strings.ToLower(strings.Join([]string{rec.Title, rec.ProjectName, rec.ResultSummary}, " "))
	recTokens := extractMatchTokens(rec.Title + " " + rec.ProjectName)
	if len(recTokens) == 0 && len(corpus) == 0 {
		return "", ""
	}

	bestTaskID := ""
	bestScore := 0
	secondScore := 0

	for i, t := range tasks {
		taskScope := taskScopes[i]
		taskVer := taskVersions[i]
		if externalRecordConflictsWithTask(recScopes, recScopeVersions, taskScope, taskVer) {
			continue
		}

		score := 0
		if taskScope != "" && recScopes[taskScope] {
			score += 3
		}
		titleLower := strings.ToLower(strings.TrimSpace(t.Title))
		if titleLower != "" && len([]rune(titleLower)) >= 4 && strings.Contains(corpus, titleLower) {
			score += 6
		}
		if t.AutoScope != nil {
			for _, kw := range t.AutoScope.TitleKeywords {
				kwLower := strings.ToLower(strings.TrimSpace(kw))
				if len([]rune(kwLower)) >= 3 && strings.Contains(corpus, kwLower) {
					score += 4
				}
			}
		}
		taskTokens := extractMatchTokens(t.Title)
		overlap := 0
		for tok := range taskTokens {
			if recTokens[tok] {
				overlap++
			}
		}
		if overlap >= 2 {
			score += overlap * 2
		}

		if score > bestScore {
			secondScore = bestScore
			bestScore = score
			bestTaskID = t.ID
		} else if score > secondScore {
			secondScore = score
		}
	}

	// 要求最高分达到强置信阈值且严格高于次高分，消除同分歧义。
	if bestScore >= 4 && bestScore > secondScore {
		return bestTaskID, "auto"
	}
	return "", ""
}

var (
	leadingScopeRe = regexp.MustCompile(`(?i)^\s*([a-z][a-z0-9_-]{1,15}?)(?:[\s_-]*v?(\d+\.\d+(?:\.\d+)?))?(?:\b|[^a-z0-9])`)
	inlineScopeRe  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])([a-z][a-z]{1,11})(?:[\s_-]*v?(\d+\.\d+(?:\.\d+)?))?(?:$|[^a-z])`)
)

// extractScopePrefixAndVersion 从任务显式 ProductLine 或标题首部提取中性的产品作用域前缀及可选语义版本号。
func extractScopePrefixAndVersion(title, productLine string) (string, string) {
	pl := strings.ToLower(strings.TrimSpace(productLine))
	if pl != "" {
		if m := leadingScopeRe.FindStringSubmatch(pl); len(m) >= 2 {
			cand := normalizeScopePrefix(m[1])
			if cand != "" {
				ver := ""
				if len(m) >= 3 {
					ver = strings.TrimSpace(m[2])
				}
				return cand, ver
			}
		}
	}
	trimmed := strings.TrimSpace(title)
	if trimmed == "" {
		return "", ""
	}
	if m := leadingScopeRe.FindStringSubmatch(trimmed); len(m) >= 2 {
		cand := normalizeScopePrefix(m[1])
		ver := ""
		if len(m) >= 3 {
			ver = strings.TrimSpace(m[2])
		}
		return cand, ver
	}
	return "", ""
}

func normalizeScopePrefix(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	// Strip trailing digits if any leaked into prefix
	end := len(s)
	for end > 0 && s[end-1] >= '0' && s[end-1] <= '9' {
		end--
	}
	s = strings.TrimRight(s[:end], "-_")
	if len(s) < 2 || isStopMatchToken(s) {
		return ""
	}
	return s
}

func detectRecordScopes(text string, knownScopes map[string]bool) (map[string]bool, map[string]string) {
	scopes := map[string]bool{}
	versions := map[string]string{}
	if len(knownScopes) == 0 || strings.TrimSpace(text) == "" {
		return scopes, versions
	}
	for _, m := range inlineScopeRe.FindAllStringSubmatch(text, -1) {
		if len(m) < 2 {
			continue
		}
		sc := strings.ToLower(strings.TrimSpace(m[1]))
		if !knownScopes[sc] {
			continue
		}
		scopes[sc] = true
		if len(m) >= 3 && strings.TrimSpace(m[2]) != "" && versions[sc] == "" {
			versions[sc] = strings.TrimSpace(m[2])
		}
	}
	return scopes, versions
}

func extractMatchTokens(s string) map[string]bool {
	out := map[string]bool{}
	var cur []rune
	flush := func() {
		if len(cur) == 0 {
			return
		}
		tok := strings.ToLower(string(cur))
		if len([]rune(tok)) >= 2 && !isStopMatchToken(tok) {
			out[tok] = true
		}
		// Split leading ASCII letter prefix from version digits (e.g. "App4.4.0" -> "app").
		prefixEnd := 0
		for prefixEnd < len(cur) && cur[prefixEnd] < 128 && unicode.IsLetter(cur[prefixEnd]) {
			prefixEnd++
		}
		if prefixEnd >= 2 && prefixEnd < len(cur) && unicode.IsDigit(cur[prefixEnd]) {
			prefix := strings.ToLower(string(cur[:prefixEnd]))
			if !isStopMatchToken(prefix) {
				out[prefix] = true
			}
		}
		cur = cur[:0]
	}
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '.' || r == '_' {
			if unicode.Is(unicode.Han, r) {
				flush()
				// Group contiguous CJK characters separately below
			}
			cur = append(cur, r)
		} else {
			flush()
		}
	}
	flush()

	// Also add contiguous 2-char CJK bigrams from significant words so Chinese task titles match reliably.
	var hanBuf []rune
	flushHan := func() {
		if len(hanBuf) >= 2 {
			full := string(hanBuf)
			if len(hanBuf) <= 6 && !isStopMatchToken(full) {
				out[full] = true
			}
			for i := 0; i+2 <= len(hanBuf); i++ {
				bg := string(hanBuf[i : i+2])
				if !isStopMatchToken(bg) {
					out[bg] = true
				}
			}
		}
		hanBuf = hanBuf[:0]
	}
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			hanBuf = append(hanBuf, r)
		} else {
			flushHan()
		}
	}
	flushHan()
	return out
}

func isStopMatchToken(tok string) bool {
	switch tok {
	case "修复", "优化", "测试", "回归", "补测", "任务", "问题", "功能", "适配", "自动", "执行", "批量", "全量", "阶段",
		"fix", "test", "bug", "run", "task", "auto", "batch", "ci", "cd":
		return true
	}
	return false
}

func formatExternalRunDuration(sec int) string {
	if sec <= 0 {
		return ""
	}
	if sec < 60 {
		return fmt.Sprintf("%ds", sec)
	}
	m := sec / 60
	s := sec % 60
	if m < 60 {
		if s == 0 {
			return fmt.Sprintf("%dm", m)
		}
		return fmt.Sprintf("%dm%ds", m, s)
	}
	h := m / 60
	rm := m % 60
	return fmt.Sprintf("%dh%dm", h, rm)
}

func externalRunStatusLabel(st string) string {
	switch strings.ToLower(strings.TrimSpace(st)) {
	case "succeeded":
		return "成功"
	case "failed":
		return "失败"
	case "running":
		return "执行中"
	case "canceled":
		return "已取消"
	default:
		return "排队中"
	}
}


var externalRunQuickReplyRe = regexp.MustCompile(`^(?:/reply|回复)\s+([A-Za-z][A-Za-z0-9_-]*-\d+|extrun-[a-zA-Z0-9]+)(?:\s*[:：]\s*|\s+)([\s\S]+)$`)

func parseExternalRunQuickReply(text string) (ref, msg string, resume, ok bool) {
	trimmed := strings.TrimSpace(text)
	m := externalRunQuickReplyRe.FindStringSubmatch(trimmed)
	if len(m) != 3 {
		return "", "", false, false
	}
	ref = strings.TrimSpace(m[1])
	msg = strings.TrimSpace(m[2])
	if ref == "" || msg == "" {
		return "", "", false, false
	}
	resume = true
	for _, marker := range []string{"仅留言", "不重跑", "不唤醒", "不触发续跑"} {
		if strings.Contains(msg, marker) {
			resume = false
			break
		}
	}
	return ref, msg, resume, true
}
