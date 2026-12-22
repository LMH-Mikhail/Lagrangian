// 本文件实现任务阶段进展的证据采集、日间零 LLM 规则草稿滚动刷新以及定时/手动/状态变更触发的
// AI 阶段进展提炼（Progress Digest）。
// 关键不变量：同一天通过 auto:YYYY-MM-DD 去重键与 EvidenceFingerprint 幂等合并；
// 规则草稿绝不覆盖已有 auto_digest 正文，仅追加待重提炼提示并保留旧指纹以触发下次 AI 重算。
package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

const pendingDigestMarker = "\n\n---\n> _后续已捕获新增工程活动，待下次 AI 提炼自动合并。_"

// DigestTaskProgressInput 定义任务阶段进展提炼的触发参数。
type DigestTaskProgressInput struct {
	Date   string `json:"date,omitempty"`   // YYYY-MM-DD（本地时区）；留空默认当天
	Force  bool   `json:"force,omitempty"`  // 为 true 时忽略活动指纹一致检查强制重新提炼
	Reason string `json:"reason,omitempty"` // 触发来源："manual" | "daily_cron" | "status_change"
}

// DigestTaskProgressResult 返回进展提炼结果、跳过原因、是否调用 AI 及降级错误信息。
type DigestTaskProgressResult struct {
	Progress    *domain.ProgressEntry `json:"progress,omitempty"`
	Skipped     bool                  `json:"skipped"`
	SkipReason  string                `json:"skip_reason,omitempty"`
	UsedAI      bool                  `json:"used_ai"`
	UsedProfile string                `json:"used_profile,omitempty"`
	FallbackErr string                `json:"fallback_error,omitempty"`
}

type taskActivityBundle struct {
	Date           string
	RecentFallback bool
	Commits        []domain.CommitLink
	RemoteLinks    []domain.RemoteLink
	Threads        []domain.AgentThread
	ThreadSnippets map[string]string
	MCPSteps       []domain.ProgressEntry
	ExternalRuns   []domain.ExternalRun
	Fingerprint    string
}

func (b taskActivityBundle) HasSignals() bool {
	return len(b.Commits) > 0 || len(b.RemoteLinks) > 0 || len(b.Threads) > 0 || len(b.MCPSteps) > 0 || len(b.ExternalRuns) > 0
}

func localDateOfRFC3339(raw string, fallback time.Time) string {
	raw = strings.TrimSpace(raw)
	if raw != "" {
		if len(raw) >= 10 && raw[4] == '-' && raw[7] == '-' && len(raw) == 10 {
			return raw
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
			if t, err := time.Parse(layout, raw); err == nil {
				return t.In(time.Local).Format("2006-01-02")
			}
		}
	}
	if !fallback.IsZero() {
		return fallback.In(time.Local).Format("2006-01-02")
	}
	return ""
}

func threadOverlapsRange(th domain.AgentThread, startDate, endDate string) bool {
	startD := localDateOfRFC3339("", th.StartedAt)
	updD := localDateOfRFC3339("", th.UpdatedAt)
	if startD != "" && updD != "" {
		return startD <= endDate && updD >= startDate
	}
	if updD != "" {
		return dateInRange(updD, startDate, endDate)
	}
	if startD != "" {
		return dateInRange(startD, startDate, endDate)
	}
	return false
}

func scoreAssistantMilestone(text string) int {
	rLen := len([]rune(text))
	if rLen < 40 {
		return 0
	}
	score := 0
	if rLen >= 120 {
		score += 2
	}
	if rLen >= 260 {
		score += 2
	}
	for _, marker := range []string{
		"###", "**", "完成", "已合入", "已关闭", "已修复", "修复", "通过", "阻塞", "根因",
		"排查", "验证", "排期", "批次", "用例", "回归", "结论", "MR", "PR", "commit", "!",
	} {
		if strings.Contains(text, marker) {
			score += 2
		}
	}
	return score
}

// extractThreadPeriodHighlights 从对话消息中提取落在 [startDate, endDate] 内的每日高价值助手结论
// （里程碑高分回复 + 当日末条回复），返回格式化摘要、活跃天数与窗口内是否有消息命中。
func extractThreadPeriodHighlights(
	ctx context.Context,
	store *storage.Store,
	th domain.AgentThread,
	startDate, endDate string,
	maxDays, maxRunesPerReply, maxTotalRunes int,
) (string, int, bool) {
	if !threadOverlapsRange(th, startDate, endDate) {
		return "", 0, false
	}
	td, err := store.GetAgentThreadDetail(ctx, th.ID)
	if err != nil || len(td.Messages) == 0 {
		// Fallback when thread only has summary metadata and no message rows.
		updD := localDateOfRFC3339("", th.UpdatedAt)
		startD := localDateOfRFC3339("", th.StartedAt)
		if !dateInRange(updD, startDate, endDate) && !dateInRange(startD, startDate, endDate) {
			return "", 0, false
		}
		sum := strings.ReplaceAll(strings.TrimSpace(th.Summary), "\n", " ")
		if sum == "" {
			return "", 0, true
		}
		return truncateRunes(sum, maxTotalRunes), 1, true
	}

	byDay := map[string][]string{}
	anyMsgInRange := false
	for _, m := range td.Messages {
		mDate := localDateOfRFC3339("", m.OccurredAt)
		if !dateInRange(mDate, startDate, endDate) {
			continue
		}
		anyMsgInRange = true
		if strings.ToLower(strings.TrimSpace(m.Role)) != "assistant" {
			continue
		}
		txt := strings.ReplaceAll(strings.TrimSpace(m.Content), "\n", " ")
		if len([]rune(txt)) < 24 {
			continue
		}
		byDay[mDate] = append(byDay[mDate], txt)
	}
	if !anyMsgInRange {
		return "", 0, false
	}
	if len(byDay) == 0 {
		sum := strings.ReplaceAll(strings.TrimSpace(th.Summary), "\n", " ")
		return truncateRunes(sum, maxTotalRunes), 1, true
	}

	days := make([]string, 0, len(byDay))
	for d := range byDay {
		days = append(days, d)
	}
	sort.Strings(days)
	activeDays := len(days)
	if maxDays > 0 && len(days) > maxDays {
		days = days[len(days)-maxDays:]
	}

	var parts []string
	for _, d := range days {
		msgs := byDay[d]
		lastIdx := len(msgs) - 1
		picked := make([]string, 0, 2)
		if len(msgs) >= 4 {
			bestIdx := -1
			bestScore := 0
			for i := 0; i < lastIdx; i++ {
				sc := scoreAssistantMilestone(msgs[i])
				if sc > bestScore {
					bestScore = sc
					bestIdx = i
				}
			}
			if bestIdx >= 0 && bestScore >= 6 {
				picked = append(picked, truncateRunes(msgs[bestIdx], maxRunesPerReply))
			}
		}
		picked = append(picked, truncateRunes(msgs[lastIdx], maxRunesPerReply))
		if len(picked) == 2 && picked[0] == picked[1] {
			picked = picked[:1]
		}
		for _, p := range picked {
			parts = append(parts, fmt.Sprintf("[%s] %s", d, p))
		}
	}

	joined := strings.Join(parts, " ｜ ")
	if maxTotalRunes > 0 {
		joined = truncateRunes(joined, maxTotalRunes)
	}
	return joined, activeDays, true
}

func (s *Service) collectTaskActivity(ctx context.Context, store *storage.Store, detail domain.TaskDetail, date string, allowRecentFallback bool) taskActivityBundle {
	date = strings.TrimSpace(date)
	if date == "" {
		date = time.Now().Format("2006-01-02")
	}

	collectForWindow := func(winStart, winEnd string) taskActivityBundle {
		matchDate := func(d string) bool {
			return dateInRange(d, winStart, winEnd)
		}
		b := taskActivityBundle{
			Date:           date,
			ThreadSnippets: map[string]string{},
		}
		for _, c := range detail.Commits {
			if strings.TrimSpace(c.SupersededBy) != "" {
				continue
			}
			d := localDateOfRFC3339(c.CommittedAt, c.CreatedAt)
			if matchDate(d) {
				b.Commits = append(b.Commits, c)
			}
		}
		for _, rl := range detail.RemoteLinks {
			dCre := localDateOfRFC3339("", rl.CreatedAt)
			dChg := localDateOfRFC3339("", rl.StateChangedAt)
			if matchDate(dCre) || matchDate(dChg) {
				b.RemoteLinks = append(b.RemoteLinks, rl)
			}
		}
		for _, th := range detail.AgentThreads {
			if th.Ignored || !threadOverlapsRange(th, winStart, winEnd) {
				continue
			}
			snippet, _, ok := extractThreadPeriodHighlights(ctx, store, th, winStart, winEnd, 3, 360, 900)
			if !ok {
				continue
			}
			b.Threads = append(b.Threads, th)
			if snippet != "" {
				b.ThreadSnippets[th.ID] = snippet
			}
		}
		for _, p := range detail.Progress {
			if p.Source == "mcp" && matchDate(strings.TrimSpace(p.OccurredOn)) {
				b.MCPSteps = append(b.MCPSteps, p)
			}
		}
		if extRuns, err := store.ListExternalRuns(ctx, storage.ExternalRunFilter{TaskID: detail.Task.ID, Limit: 50}); err == nil {
			for _, er := range extRuns {
				dStart := localDateOfRFC3339(er.StartedAt, er.CreatedAt)
				dComp := localDateOfRFC3339(er.CompletedAt, time.Time{})
				if matchDate(dStart) || (dComp != "" && matchDate(dComp)) {
					b.ExternalRuns = append(b.ExternalRuns, er)
				}
			}
		}
		return b
	}

	// 当日无活动时，仅对手动触发或状态切换放开近 7 天回溯，定时日报严格只看当日以防旧活动反复生成每日进展。
	bundle := collectForWindow(date, date)
	if !bundle.HasSignals() && allowRecentFallback {
		refDate, err := time.ParseInLocation("2006-01-02", date, time.Local)
		if err != nil {
			refDate = time.Now()
		}
		minDate := refDate.AddDate(0, 0, -7).Format("2006-01-02")
		bundle = collectForWindow(minDate, date)
		if bundle.HasSignals() {
			bundle.RecentFallback = true
		}
	}

	bundle.Fingerprint = computeTaskActivityFingerprint(detail.Task.Status, bundle)
	return bundle
}

func computeTaskActivityFingerprint(taskStatus string, b taskActivityBundle) string {
	tokens := make([]string, 0, 1+len(b.Commits)+len(b.RemoteLinks)+len(b.Threads)+len(b.MCPSteps))
	tokens = append(tokens, "status:"+strings.TrimSpace(taskStatus))
	for _, c := range b.Commits {
		tokens = append(tokens, fmt.Sprintf("c:%s:%s", c.RepoName, c.SHA))
	}
	for _, rl := range b.RemoteLinks {
		tokens = append(tokens, fmt.Sprintf("r:%s:%s:%s:%s", rl.RemoteKind, rl.RemoteKey, rl.RemoteState, rl.StateCategory))
	}
	for _, th := range b.Threads {
		tokens = append(tokens, fmt.Sprintf("t:%s:%d", th.ID, th.UpdatedAt.Unix()))
	}
	for _, m := range b.MCPSteps {
		tokens = append(tokens, fmt.Sprintf("m:%s:%d", m.ID, m.UpdatedAt.Unix()))
	}
	for _, er := range b.ExternalRuns {
		tokens = append(tokens, fmt.Sprintf("e:%s:%s:%s:%s", er.Provider, er.ExternalRunID, er.RunStatus, er.CompletedAt))
	}
	sort.Strings(tokens)
	sum := sha256.Sum256([]byte(strings.Join(tokens, "\n")))
	return hex.EncodeToString(sum[:8])
}

func buildRuleProgressSummary(task domain.Task, statusLabel string, b taskActivityBundle) (string, string) {
	scopeTag := "当日"
	if b.RecentFallback {
		scopeTag = "近 7 天"
	}
	title := fmt.Sprintf("%s 进展草稿（%s）", b.Date, statusLabel)

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("### %s活动概览（自动汇总草稿）\n", scopeTag))
	var counts []string
	if len(b.Commits) > 0 {
		repos := map[string]bool{}
		for _, c := range b.Commits {
			if c.RepoName != "" {
				repos[c.RepoName] = true
			}
		}
		counts = append(counts, fmt.Sprintf("代码提交 %d 次（涉及 %d 仓）", len(b.Commits), len(repos)))
	}
	if len(b.RemoteLinks) > 0 {
		counts = append(counts, fmt.Sprintf("MR/工单更新 %d 项", len(b.RemoteLinks)))
	}
	if len(b.Threads) > 0 {
		counts = append(counts, fmt.Sprintf("关联 AI 对话 %d 条", len(b.Threads)))
	}
	if len(b.MCPSteps) > 0 {
		counts = append(counts, fmt.Sprintf("Agent 主动上报步骤 %d 条", len(b.MCPSteps)))
	}
	if len(b.ExternalRuns) > 0 {
		counts = append(counts, fmt.Sprintf("外部自动执行 %d 次", len(b.ExternalRuns)))
	}
	sb.WriteString("- 本阶段捕获：" + strings.Join(counts, " · ") + "。\n")

	if len(b.MCPSteps) > 0 {
		sb.WriteString("\n### Agent 关键步骤\n")
		for i, m := range b.MCPSteps {
			if i >= 5 {
				break
			}
			sb.WriteString(fmt.Sprintf("- **%s**：%s\n", m.Title, truncateRunes(strings.ReplaceAll(m.Body, "\n", " "), 140)))
		}
	}

	if len(b.Commits) > 0 {
		sb.WriteString("\n### 关键提交要点\n")
		for i, c := range b.Commits {
			if i >= 6 {
				sb.WriteString(fmt.Sprintf("- …其余 %d 条提交见下方提交记录\n", len(b.Commits)-6))
				break
			}
			sb.WriteString(fmt.Sprintf("- `%s` `%s` %s\n", c.RepoName, shortSHA(c.SHA), truncateRunes(c.Title, 90)))
		}
	}

	if len(b.RemoteLinks) > 0 {
		sb.WriteString("\n### 工单与 MR 进展\n")
		for i, rl := range b.RemoteLinks {
			if i >= 6 {
				break
			}
			sb.WriteString(fmt.Sprintf("- [%s] `%s`（%s）%s\n", strings.ToUpper(rl.RemoteKind), rl.RemoteKey, rl.RemoteState, truncateRunes(rl.Title, 80)))
		}
	}

	if len(b.Threads) > 0 {
		sb.WriteString("\n### 关联 AI 对话\n")
		for i, th := range b.Threads {
			if i >= 4 {
				break
			}
			sb.WriteString(fmt.Sprintf("- [%s] %s\n", th.Source, truncateRunes(th.Title, 80)))
		}
	}

	if len(b.ExternalRuns) > 0 {
		sb.WriteString("\n### 外部自动执行记录\n")
		for i, er := range b.ExternalRuns {
			if i >= 6 {
				sb.WriteString(fmt.Sprintf("- …其余 %d 条外部执行见「自动执行」页\n", len(b.ExternalRuns)-6))
				break
			}
			dur := formatExternalRunDuration(er.DurationSec)
			meta := externalRunStatusLabel(er.RunStatus)
			if er.AgentName != "" {
				meta += " · " + er.AgentName
			}
			if dur != "" {
				meta += " · " + dur
			}
			keyPart := er.ExternalKey
			if keyPart == "" {
				keyPart = er.ExternalRunID
			}
			line := fmt.Sprintf("- [%s] `%s`（%s）%s", strings.ToUpper(er.Provider), keyPart, meta, truncateRunes(er.Title, 80))
			if er.ResultSummary != "" {
				line += " — " + truncateRunes(strings.ReplaceAll(er.ResultSummary, "\n", " "), 140)
			} else if er.ErrorMessage != "" {
				line += " — 失败原因：" + truncateRunes(strings.ReplaceAll(er.ErrorMessage, "\n", " "), 120)
			}
			sb.WriteString(line + "\n")
		}
	}

	sb.WriteString("\n> _当前为白天规则自动汇总草稿，待每日定时（或手动点击「AI 提炼进展」/任务切换状态）时由大模型提炼为阶段总结。_")
	return title, strings.TrimSpace(sb.String())
}

func (s *Service) taskStatusLabel(statusKey string) string {
	cfg := s.Config()
	for _, st := range cfg.Workflow.TaskStatuses {
		if st.Key == statusKey {
			return st.Label
		}
	}
	return statusKey
}

// RefreshTaskAutoProgressDraft 在新增提交/MR/工单/对话等信号到达时滚动刷新当日规则进展草稿（零 LLM 调用）。
// 若当日记录已由 AI 提炼（auto_digest），只追加待合并提示并保持旧指纹不变，避免覆盖精炼内容。
func (s *Service) RefreshTaskAutoProgressDraft(ctx context.Context, taskID string) {
	store, cfg, err := s.requireStore()
	if err != nil || !cfg.ProgressDigest.Enabled || !cfg.ProgressDigest.AutoDraft {
		return
	}
	detail, err := s.GetTaskDetail(ctx, taskID)
	if err != nil || detail.Task.Archived {
		return
	}
	today := time.Now().Format("2006-01-02")
	bundle := s.collectTaskActivity(ctx, store, detail, today, false)
	if !bundle.HasSignals() {
		return
	}

	dedupKey := "auto:" + today
	existing, gerr := store.GetProgressByDedupKey(ctx, taskID, dedupKey)
	if gerr == nil {
		if existing.EvidenceFingerprint == bundle.Fingerprint {
			return
		}
		// 绝不用规则草稿覆盖已由 AI 提炼完成的 auto_digest：仅追加提示语并保留原指纹，
		// 使后续定时/状态变更/手动触发的 AI 提炼能感知指纹差异并重新合并最新活动。
		if existing.Source == "auto_digest" {
			if !strings.Contains(existing.Body, strings.TrimSpace(pendingDigestMarker)) {
				now := time.Now().UTC()
				_, _ = store.UpsertProgressByDedupKey(ctx, domain.ProgressEntry{
					ID:                  existing.ID,
					TaskID:              taskID,
					Title:               existing.Title,
					Body:                strings.TrimSpace(existing.Body) + pendingDigestMarker,
					OccurredOn:          existing.OccurredOn,
					Source:              existing.Source,
					DedupKey:            dedupKey,
					EvidenceFingerprint: existing.EvidenceFingerprint,
					CreatedAt:           existing.CreatedAt,
					UpdatedAt:           now,
				})
			}
			return
		}
	}

	title, body := buildRuleProgressSummary(detail.Task, s.taskStatusLabel(detail.Task.Status), bundle)
	now := time.Now().UTC()
	_, _ = store.UpsertProgressByDedupKey(ctx, domain.ProgressEntry{
		ID:                  uuid.NewString(),
		TaskID:              taskID,
		Title:               title,
		Body:                body,
		OccurredOn:          today,
		Source:              "auto_sync",
		DedupKey:            dedupKey,
		EvidenceFingerprint: bundle.Fingerprint,
		CreatedAt:           now,
		UpdatedAt:           now,
	})
}

// DefaultProgressDigestTemplate 是未配置自定义模板时使用的默认阶段进展 Markdown 输出结构。
const DefaultProgressDigestTemplate = `### 阶段进展
（概括本阶段实际推进或完成了什么功能/修复）
### 关键改动与设计决策
（综合代码提交、AI 对话与 Agent 上报，提炼关键模块改动或设计取舍；若输入中无明确决策理由则仅概括关键实现，不要编造）
### 当前状态与下一步
（说明当前所处节点、阻塞点或下一步动作）
### 溯源索引
（用 1~3 行紧凑列出关键仓库/Commit 短 SHA、MR、工单编号或对话标题，方便回查）`

func buildProgressDigestPrompt(task domain.Task, statusLabel string, b taskActivityBundle, customTemplate string) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("任务名称：%s\n", task.Title))
	if task.ProductLine != "" {
		sb.WriteString(fmt.Sprintf("产品线：%s\n", task.ProductLine))
	}
	sb.WriteString(fmt.Sprintf("当前状态：%s（%s）\n", statusLabel, task.Status))
	if task.Description != "" {
		sb.WriteString(fmt.Sprintf("任务背景：%s\n", truncateRunes(task.Description, 300)))
	}
	if task.NextAction != "" {
		sb.WriteString(fmt.Sprintf("既有下一步：%s\n", task.NextAction))
	}
	if task.Blocker != "" {
		sb.WriteString(fmt.Sprintf("既有阻塞：%s\n", task.Blocker))
	}
	if b.RecentFallback {
		sb.WriteString(fmt.Sprintf("统计窗口：%s 及近 7 天最新活动\n\n", b.Date))
	} else {
		sb.WriteString(fmt.Sprintf("统计日期：%s\n\n", b.Date))
	}

	if len(b.MCPSteps) > 0 {
		sb.WriteString("## 编码 Agent 主动上报的步骤与决策\n")
		for _, m := range b.MCPSteps {
			sb.WriteString(fmt.Sprintf("- [%s] %s\n  %s\n", m.OccurredOn, m.Title, truncateRunes(m.Body, 450)))
		}
		sb.WriteString("\n")
	}

	if len(b.Commits) > 0 {
		sb.WriteString("## Git 提交记录\n")
		for i, c := range b.Commits {
			if i >= 20 {
				sb.WriteString(fmt.Sprintf("... 共 %d 条提交\n", len(b.Commits)))
				break
			}
			sb.WriteString(fmt.Sprintf("- repo=%s branch=%s sha=%s msg=%s\n", c.RepoName, c.BranchName, shortSHA(c.SHA), truncateRunes(c.Title, 140)))
		}
		sb.WriteString("\n")
	}

	if len(b.RemoteLinks) > 0 {
		sb.WriteString("## 关联 MR 与 Jira 工单\n")
		for i, rl := range b.RemoteLinks {
			if i >= 15 {
				break
			}
			sb.WriteString(fmt.Sprintf("- [%s] %s (%s / %s): %s\n", rl.RemoteKind, rl.RemoteKey, rl.RemoteState, rl.StateCategory, truncateRunes(rl.Title, 120)))
		}
		sb.WriteString("\n")
	}

	if len(b.Threads) > 0 {
		sb.WriteString("## 关联 AI 开发对话\n")
		for i, th := range b.Threads {
			if i >= 5 {
				break
			}
			sb.WriteString(fmt.Sprintf("- [%s] %s", th.Source, truncateRunes(th.Title, 100)))
			if sn := strings.TrimSpace(b.ThreadSnippets[th.ID]); sn != "" {
				sb.WriteString(" | 摘要: " + sn)
			}
			sb.WriteString("\n")
		}
		sb.WriteString("\n")
	}

	if len(b.ExternalRuns) > 0 {
		sb.WriteString("## 外部自动执行记录\n")
		for i, er := range b.ExternalRuns {
			if i >= 10 {
				sb.WriteString(fmt.Sprintf("... 共 %d 条外部执行记录\n", len(b.ExternalRuns)))
				break
			}
			dur := formatExternalRunDuration(er.DurationSec)
			sb.WriteString(fmt.Sprintf("- [%s] key=%s status=%s agent=%s duration=%s title=%s",
				er.Provider, er.ExternalKey, externalRunStatusLabel(er.RunStatus), er.AgentName, dur, truncateRunes(er.Title, 100)))
			if er.ResultSummary != "" {
				sb.WriteString(" | 结论: " + truncateRunes(strings.ReplaceAll(er.ResultSummary, "\n", " "), 320))
			}
			if er.ErrorMessage != "" {
				sb.WriteString(" | 错误: " + truncateRunes(strings.ReplaceAll(er.ErrorMessage, "\n", " "), 200))
			}
			sb.WriteString("\n")
		}
		sb.WriteString("\n")
	}

	tpl := strings.TrimSpace(customTemplate)
	if tpl == "" {
		tpl = DefaultProgressDigestTemplate
	}
	sb.WriteString("请严格基于上述事实，提炼一份精炼、可读、便于研发溯源的阶段进展记录（Markdown 格式，避免逐条照搬提交列表或工单/MR 明细），并按以下模板结构与语言风格输出：\n\n")
	sb.WriteString(tpl)
	return sb.String()
}

// DigestTaskProgress 基于指定日期（手动/状态变更时支持回溯近 7 天）的真实工程活动，
// 通过 "digest" LLM 路由生成结构化阶段进展并按 auto:YYYY-MM-DD 幂等落库。
// 若 LLM 不可用且开启了 AutoDraft，则降级写入规则摘要；关闭 AutoDraft 时不写入草稿仅返回降级错误。
func (s *Service) DigestTaskProgress(ctx context.Context, taskID string, in DigestTaskProgressInput) (DigestTaskProgressResult, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return DigestTaskProgressResult{}, err
	}
	detail, err := s.GetTaskDetail(ctx, taskID)
	if err != nil {
		return DigestTaskProgressResult{}, err
	}

	date := strings.TrimSpace(in.Date)
	if date == "" {
		date = time.Now().Format("2006-01-02")
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		reason = "manual"
	}
	allowRecent := reason == "manual" || reason == "status_change"
	bundle := s.collectTaskActivity(ctx, store, detail, date, allowRecent)
	if !bundle.HasSignals() {
		return DigestTaskProgressResult{
			Skipped:    true,
			SkipReason: "该任务暂无可提炼的提交、MR/工单、AI 对话或 Agent 步骤活动",
		}, nil
	}

	dedupKey := "auto:" + date
	if !in.Force {
		if existing, gerr := store.GetProgressByDedupKey(ctx, taskID, dedupKey); gerr == nil {
			if existing.Source == "auto_digest" && existing.EvidenceFingerprint == bundle.Fingerprint {
				return DigestTaskProgressResult{
					Progress:   &existing,
					Skipped:    true,
					SkipReason: "该日进展已是最新 AI 提炼结果，无新增活动",
					UsedAI:     true,
				}, nil
			}
		}
	}

	statusLabel := s.taskStatusLabel(detail.Task.Status)
	prompt := buildProgressDigestPrompt(detail.Task, statusLabel, bundle, cfg.ProgressDigest.Template)

	llmCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	aiOut, profile, llmErr := s.GenerateWithLLM(llmCtx, "digest", "", prompt, components.GenerateOptions{
		System:      "你是严谨的研发工程进展提炼助手。只依据提供的真实提交、MR、工单、AI对话和Agent步骤归纳阶段进展，绝不编造未出现的事实或结论；严格遵循用户给定模板的结构与语言风格输出精炼客观的 Markdown。",
		MaxTokens:   900,
		Temperature: 0.25,
	})

	now := time.Now().UTC()
	cleanedAI := strings.TrimSpace(aiOut)
	if llmErr == nil && cleanedAI != "" {
		title := fmt.Sprintf("%s 阶段进展（%s）", date, statusLabel)
		saved, serr := store.UpsertProgressByDedupKey(ctx, domain.ProgressEntry{
			ID:                  uuid.NewString(),
			TaskID:              taskID,
			Title:               title,
			Body:                cleanedAI,
			OccurredOn:          date,
			Source:              "auto_digest",
			DedupKey:            dedupKey,
			EvidenceFingerprint: bundle.Fingerprint,
			CreatedAt:           now,
			UpdatedAt:           now,
		})
		if serr != nil {
			return DigestTaskProgressResult{}, serr
		}
		return DigestTaskProgressResult{
			Progress:    &saved,
			UsedAI:      true,
			UsedProfile: profile.Name,
		}, nil
	}

	// 仅在开启 AutoDraft 时降级写入规则摘要；否则跳过写库并向上透传失败原因，避免污染进展时间线。
	fbErr := ""
	if llmErr != nil {
		fbErr = llmErr.Error()
		log.Printf("[progress_digest] task=%s llm failed: %v", taskID, llmErr)
	}
	if !cfg.ProgressDigest.AutoDraft {
		return DigestTaskProgressResult{
			Skipped:     true,
			SkipReason:  "AI 提炼未成功，已按配置跳过自动规则草稿",
			UsedAI:      false,
			FallbackErr: fbErr,
		}, nil
	}
	title, body := buildRuleProgressSummary(detail.Task, statusLabel, bundle)
	if fbErr != "" {
		body += fmt.Sprintf("\n\n> _AI 提炼暂不可用（%s），已自动降级为规则摘要。_", truncateRunes(fbErr, 120))
	}
	saved, serr := store.UpsertProgressByDedupKey(ctx, domain.ProgressEntry{
		ID:                  uuid.NewString(),
		TaskID:              taskID,
		Title:               title,
		Body:                body,
		OccurredOn:          date,
		Source:              "auto_sync",
		DedupKey:            dedupKey,
		EvidenceFingerprint: bundle.Fingerprint,
		CreatedAt:           now,
		UpdatedAt:           now,
	})
	if serr != nil {
		return DigestTaskProgressResult{}, serr
	}
	return DigestTaskProgressResult{
		Progress:    &saved,
		UsedAI:      false,
		FallbackErr: fbErr,
	}, nil
}

// RunDailyProgressDigest 扫描全部未归档任务，对在指定日期产生新活动的任务批量执行 AI 阶段进展提炼，
// 返回已扫描数、成功使用 AI 提炼数与跳过数。
func (s *Service) RunDailyProgressDigest(ctx context.Context, date string) (processed, digested, skipped int) {
	store, cfg, err := s.requireStore()
	if err != nil || !cfg.ProgressDigest.Enabled {
		return 0, 0, 0
	}
	if strings.TrimSpace(date) == "" {
		date = time.Now().Format("2006-01-02")
	}
	tasks, err := store.ListTasks(ctx, storage.TaskFilter{IncludeArchived: false})
	if err != nil {
		log.Printf("[progress_digest] daily list tasks failed: %v", err)
		return 0, 0, 0
	}
	for _, t := range tasks {
		if ctx.Err() != nil {
			break
		}
		if cfg.IsPausedStatus(t.Status) {
			skipped++
			continue
		}
		processed++
		res, derr := s.DigestTaskProgress(ctx, t.ID, DigestTaskProgressInput{
			Date:   date,
			Reason: "daily_cron",
		})
		if derr != nil {
			if !errors.Is(derr, context.Canceled) {
				log.Printf("[progress_digest] daily task=%s (%s) error: %v", t.ID, t.Title, derr)
			}
			continue
		}
		if res.Skipped {
			skipped++
		} else if res.UsedAI {
			digested++
		}
	}
	if digested > 0 {
		log.Printf("[progress_digest] daily date=%s processed=%d digested=%d skipped=%d", date, processed, digested, skipped)
	}
	return processed, digested, skipped
}

func (s *Service) triggerProgressDigestAsync(taskID, reason string) {
	s.mu.RLock()
	baseCtx := s.schedulerCtx
	s.mu.RUnlock()
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	go func() {
		dctx, cancel := context.WithTimeout(baseCtx, 2*time.Minute)
		defer cancel()
		if _, err := s.DigestTaskProgress(dctx, taskID, DigestTaskProgressInput{Reason: reason}); err != nil {
			log.Printf("[progress_digest] async trigger task=%s reason=%s err=%v", taskID, reason, err)
		}
	}()
}
