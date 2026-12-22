// 文件职责：负责工作报告配置（ReportConfig）、历史快照（ReportSnapshot）、周期证据汇聚、AI 合成与事实核验阻断机制。
// 关键不变量：报告正文严格基于周期内真实工程证据生成，开启事实核验且发现未入证工单/提交引用时，
// 自动阻断定时订阅推送并转为核查提醒，须人工审阅修订或显式放行后方可正式投递；生成与机器人订阅推送正交解耦。

package core

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

// DefaultReportTemplate 为未配置自定义模板时的默认卡片式 Markdown 报告模板。
const DefaultReportTemplate = `### 📊 {{title}}

> **统计周期**：{{period}}
> **数据概览**：{{summary}}

**一、核心进展与任务台账**
{{tasks}}

**二、代码提交与交付**
{{commits}}

**三、外部工单与 MR 动态**
{{remote_links}}

**四、Agent 对话线索**
{{agent_threads}}

**五、知识库文档更新**
{{knowledge}}

**六、外部自动化执行记录**
{{external_runs}}
`

// ReportConfigInput 表示创建或更新工作报告模板配置的入参载荷。
// 定时生成计划（CronExpr）由 ReportConfig 唯一归口管理，推送渠道由机器人订阅规则解耦承接。
type ReportConfigInput struct {
	Name           string                   `json:"name"`
	PeriodType     string                   `json:"period_type"`
	PeriodRule     *domain.ReportPeriodRule `json:"period_rule,omitempty"`
	Sources        []string                 `json:"sources"`
	ExcludeTaskIDs []string                 `json:"exclude_task_ids"`
	ExcludeTags    []string                 `json:"exclude_tags"`
	Template       string                   `json:"template"`
	LLMProfileID   string                   `json:"llm_profile_id"`
	VerifyFacts    *bool                    `json:"verify_facts"`
	CronExpr       string                   `json:"cron_expr"`
	BotRole        string                   `json:"bot_role"`
	Enabled        *bool                    `json:"enabled"`
}

// GenerateReportInput 表示触发一次工作报告生成的参数集合。
// Trigger 为 "cron" 时会在核验通过后自动投递给订阅该模板的机器人路由；"manual" 默认仅存档不自动推送。
type GenerateReportInput struct {
	ConfigID        string   `json:"config_id"`
	Title           string   `json:"title"`
	Trigger         string   `json:"trigger,omitempty"` // "manual" | "cron" | "bot" | "api"
	PeriodStart     string   `json:"period_start"`      // YYYY-MM-DD
	PeriodEnd       string   `json:"period_end"`        // YYYY-MM-DD
	Sources         []string `json:"sources"`
	ExcludeTaskIDs  []string `json:"exclude_task_ids,omitempty"`
	ExcludeTags     []string `json:"exclude_tags,omitempty"`
	Template        string   `json:"template"`
	LLMProfileID    string   `json:"llm_profile_id"`
	VerifyFacts     *bool    `json:"verify_facts"`
	DispatchBotRole string   `json:"dispatch_bot_role"`
}

// ListReportConfigs 返回全部已保存的工作报告模板配置列表。
func (s *Service) ListReportConfigs(ctx context.Context) ([]domain.ReportConfig, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListReportConfigs(ctx)
}

// CreateReportConfig 校验名称、Cron 表达式与自定义周期规则，创建新的工作报告模板配置（默认启用事实核验）。
func (s *Service) CreateReportConfig(ctx context.Context, in ReportConfigInput) (domain.ReportConfig, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.ReportConfig{}, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return domain.ReportConfig{}, fmt.Errorf("%w: 报告配置名称不能为空", ErrValidation)
	}
	periodType := normalizePeriodType(in.PeriodType)
	sources := normalizeReportSources(in.Sources)
	tpl := strings.TrimSpace(in.Template)
	if tpl == "" {
		tpl = DefaultReportTemplate
	}
	verifyFacts := true
	if in.VerifyFacts != nil {
		verifyFacts = *in.VerifyFacts
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	cronExpr := strings.TrimSpace(in.CronExpr)
	if cronExpr != "" {
		if err := ValidateCronExpr(cronExpr); err != nil {
			return domain.ReportConfig{}, fmt.Errorf("%w: %v", ErrValidation, err)
		}
	}
	var periodRule *domain.ReportPeriodRule
	if periodType == "custom" {
		periodRule = normalizeReportPeriodRule(in.PeriodRule)
	}
	return store.CreateReportConfig(ctx, domain.ReportConfig{
		ID:             "rpt-" + uuid.NewString()[:8],
		Name:           name,
		PeriodType:     periodType,
		PeriodRule:     periodRule,
		Sources:        sources,
		ExcludeTaskIDs: cleanStrings(in.ExcludeTaskIDs),
		ExcludeTags:    cleanStrings(in.ExcludeTags),
		Template:       tpl,
		LLMProfileID:   strings.TrimSpace(in.LLMProfileID),
		VerifyFacts:    verifyFacts,
		CronExpr:       cronExpr,
		BotRole:        strings.TrimSpace(in.BotRole),
		Enabled:        enabled,
	})
}

// UpdateReportConfig 按局部更新语义修改指定报告模板配置，切换非 custom 周期时自动清理旧 PeriodRule。
func (s *Service) UpdateReportConfig(ctx context.Context, id string, in ReportConfigInput) (domain.ReportConfig, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.ReportConfig{}, err
	}
	return store.UpdateReportConfig(ctx, strings.TrimSpace(id), func(c *domain.ReportConfig) error {
		if n := strings.TrimSpace(in.Name); n != "" {
			c.Name = n
		}
		if strings.TrimSpace(in.PeriodType) != "" {
			c.PeriodType = normalizePeriodType(in.PeriodType)
		}
		if c.PeriodType != "custom" {
			c.PeriodRule = nil
		} else if in.PeriodRule != nil {
			c.PeriodRule = normalizeReportPeriodRule(in.PeriodRule)
		}
		if len(in.Sources) > 0 {
			c.Sources = normalizeReportSources(in.Sources)
		}
		if in.ExcludeTaskIDs != nil {
			c.ExcludeTaskIDs = cleanStrings(in.ExcludeTaskIDs)
		}
		if in.ExcludeTags != nil {
			c.ExcludeTags = cleanStrings(in.ExcludeTags)
		}
		if strings.TrimSpace(in.Template) != "" {
			c.Template = in.Template
		}
		c.LLMProfileID = strings.TrimSpace(in.LLMProfileID)
		if in.VerifyFacts != nil {
			c.VerifyFacts = *in.VerifyFacts
		}
		cronExpr := strings.TrimSpace(in.CronExpr)
		if cronExpr != "" {
			if err := ValidateCronExpr(cronExpr); err != nil {
				return fmt.Errorf("%w: %v", ErrValidation, err)
			}
		}
		c.CronExpr = cronExpr
		c.BotRole = strings.TrimSpace(in.BotRole)
		if in.Enabled != nil {
			c.Enabled = *in.Enabled
		}
		return nil
	})
}

// DeleteReportConfig 删除指定工作报告模板配置（已生成的历史快照仍保留）。
func (s *Service) DeleteReportConfig(ctx context.Context, id string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteReportConfig(ctx, strings.TrimSpace(id))
}

// ListReportSnapshots 查询历史工作报告快照列表，可按 configID 过滤。
func (s *Service) ListReportSnapshots(ctx context.Context, configID string, limit int) ([]domain.ReportSnapshot, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListReportSnapshots(ctx, configID, limit)
}

// GetReportSnapshot 返回指定 ID 的历史工作报告快照完整内容（含证据汇总与事实核验结果）。
func (s *Service) GetReportSnapshot(ctx context.Context, id string) (domain.ReportSnapshot, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.ReportSnapshot{}, err
	}
	return store.GetReportSnapshot(ctx, strings.TrimSpace(id))
}

// DeleteReportSnapshot 删除指定的历史工作报告快照。
func (s *Service) DeleteReportSnapshot(ctx context.Context, id string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteReportSnapshot(ctx, strings.TrimSpace(id))
}

// UpdateReportSnapshotInput 表示人工编辑历史报告快照、手动确认放行事实核验及放行后立即推送的入参。
type UpdateReportSnapshotInput struct {
	Title                *string `json:"title,omitempty"`
	RenderedMD           *string `json:"rendered_md,omitempty"`
	ApproveFactCheck     *bool   `json:"approve_fact_check,omitempty"`
	DispatchAfterApprove bool    `json:"dispatch_after_approve,omitempty"`
	BotID                string  `json:"bot_id,omitempty"`
	Role                 string  `json:"role,omitempty"`
	Target               string  `json:"target,omitempty"`
}

// UpdateReportSnapshot 支持人工微调历史报告正文（自动重跑事实核验）、显式人工放行核验阻断，
// 以及在核验通过或放行后按订阅路由/指定角色立即投递至机器人 Outbox。
func (s *Service) UpdateReportSnapshot(
	ctx context.Context,
	id string,
	in UpdateReportSnapshotInput,
) (domain.ReportSnapshot, []domain.OutboxMessage, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.ReportSnapshot{}, nil, err
	}
	updated, err := store.UpdateReportSnapshot(ctx, strings.TrimSpace(id), func(sn *domain.ReportSnapshot) error {
		prevMD := sn.RenderedMD
		prevWarnings := append([]string(nil), sn.FactCheck.Warnings...)
		wasBlocked := sn.FactCheck.DispatchBlocked

		if in.Title != nil {
			if t := strings.TrimSpace(*in.Title); t != "" {
				sn.Title = t
			}
		}
		mdEdited := false
		if in.RenderedMD != nil {
			sn.RenderedMD = *in.RenderedMD
			mdEdited = true
		}

		if mdEdited && sn.FactCheck.Enabled && (in.ApproveFactCheck == nil || !*in.ApproveFactCheck) {
			// 仅保留修改前正文中已核实通过的语料（剔除曾触发告警的幻觉编号），
			// 确保用户修正告警项后重验能顺利通过，同时不会误伤原证据集已背书的合法引用。
			verifiedPrevCorpus := stripWarnedTokensFromCorpus(prevMD, prevWarnings)
			recheck := verifyReportFacts(sn.RenderedMD, sn.Evidence, verifiedPrevCorpus)
			if recheck.Passed {
				recheck.DispatchBlocked = false
				recheck.BlockedReason = ""
			} else if wasBlocked {
				recheck.DispatchBlocked = true
				recheck.BlockedReason = fmt.Sprintf("发现 %d 条待核实引用，已阻断自动推送；请审阅微调或人工确认后放行", len(recheck.Warnings))
			}
			sn.FactCheck = recheck
		}

		if in.ApproveFactCheck != nil && *in.ApproveFactCheck {
			sn.FactCheck.Enabled = true
			sn.FactCheck.Passed = true
			sn.FactCheck.ManuallyApproved = true
			sn.FactCheck.ApprovedAt = time.Now().UTC().Format(time.RFC3339)
			sn.FactCheck.DispatchBlocked = false
			sn.FactCheck.BlockedReason = ""
		}
		return nil
	})
	if err != nil {
		return domain.ReportSnapshot{}, nil, err
	}

	var dispatched []domain.OutboxMessage
	if in.DispatchAfterApprove {
		if updated.FactCheck.Enabled && !updated.FactCheck.Passed {
			return updated, nil, fmt.Errorf("%w: 当前报告仍有未核实引用，请先修正正文或确认放行后再推送", ErrValidation)
		}
		if strings.TrimSpace(in.BotID) == "" && strings.TrimSpace(in.Role) == "" {
			if subRoutes := s.findReportSubscriptionRoutes(ctx, updated.ConfigID); len(subRoutes) > 0 {
				dispatched, err = s.dispatchReportToRoutes(ctx, subRoutes, updated, false)
				if err != nil {
					return updated, nil, err
				}
				return updated, dispatched, nil
			}
		}
		role := strings.TrimSpace(in.Role)
		if role == "" && strings.TrimSpace(updated.ConfigID) != "" {
			if cfg, cerr := store.GetReportConfig(ctx, updated.ConfigID); cerr == nil {
				role = strings.TrimSpace(cfg.BotRole)
			}
		}
		if role == "" {
			role = "report"
		}
		dispatched, err = s.DispatchReportSnapshot(ctx, updated.ID, in.BotID, role, in.Target)
		if err != nil {
			return updated, nil, err
		}
	}
	return updated, dispatched, nil
}

func stripWarnedTokensFromCorpus(corpus string, warnings []string) string {
	if corpus == "" || len(warnings) == 0 {
		return corpus
	}
	out := corpus
	for _, w := range warnings {
		for _, k := range reIssueKey.FindAllString(w, -1) {
			out = strings.ReplaceAll(out, k, " ")
		}
		for _, m := range reEvidenceHex.FindAllStringSubmatch(strings.ToLower(w), -1) {
			if len(m) >= 2 {
				tok := m[1]
				out = regexp.MustCompile(`(?i)\b`+regexp.QuoteMeta(tok)+`[0-9a-f]*\b`).ReplaceAllString(out, " ")
			}
		}
	}
	return out
}

// GenerateReport 同步执行完整的报告生成流水线：解析统计周期 -> 采集多源工程证据 -> 可选 LLM 合成（失败回退模板直出）
// -> 事实核验（未通过时阻断自动推送）-> 落库快照并按触发来源执行订阅分发。
func (s *Service) GenerateReport(ctx context.Context, in GenerateReportInput) (domain.ReportSnapshot, error) {
	trig := strings.TrimSpace(in.Trigger)
	if trig == "" {
		trig = "api"
	}
	jobCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	job := s.registerReportJob(strings.TrimSpace(in.Title), in.ConfigID, trig, in.PeriodStart, in.PeriodEnd, cancel)
	return s.generateReportTracked(jobCtx, in, job.ID)
}

func (s *Service) generateReportTracked(ctx context.Context, in GenerateReportInput, jobID string) (domain.ReportSnapshot, error) {
	s.startReportJobStep(jobID, "prepare", 10, "加载模板与统计区间")
	store, _, err := s.requireStore()
	if err != nil {
		s.finishReportJobStep(jobID, "prepare", "failed", 10, err.Error())
		s.finalizeReportJob(jobID, "failed", "", "", err.Error())
		return domain.ReportSnapshot{}, err
	}

	var cfg domain.ReportConfig
	if cid := strings.TrimSpace(in.ConfigID); cid != "" {
		cfg, err = store.GetReportConfig(ctx, cid)
		if err != nil {
			s.finishReportJobStep(jobID, "prepare", "failed", 10, err.Error())
			s.finalizeReportJob(jobID, "failed", "", "", err.Error())
			return domain.ReportSnapshot{}, err
		}
	}

	periodType := cfg.PeriodType
	if periodType == "" {
		periodType = "daily"
	}
	startDate, endDate := resolveReportPeriodWithRule(periodType, cfg.PeriodRule, in.PeriodStart, in.PeriodEnd)

	sources := in.Sources
	if len(sources) == 0 {
		sources = cfg.Sources
	}
	sources = normalizeReportSources(sources)

	tpl := strings.TrimSpace(in.Template)
	if tpl == "" {
		tpl = strings.TrimSpace(cfg.Template)
	}
	isCustomTemplate := tpl != ""
	if tpl == "" {
		tpl = DefaultReportTemplate
	}

	title := strings.TrimSpace(in.Title)
	if title == "" {
		if cfg.Name != "" {
			title = fmt.Sprintf("%s（%s ~ %s）", cfg.Name, startDate, endDate)
		} else {
			title = fmt.Sprintf("工程工作报告（%s ~ %s）", startDate, endDate)
		}
	}

	s.mutateReportJob(jobID, func(e *reportJobEntry) {
		e.job.Title = title
		e.job.PeriodStart = startDate
		e.job.PeriodEnd = endDate
	})
	tplLabel := "标准模板"
	if isCustomTemplate {
		tplLabel = "自定义模板"
	}
	prepDetail := fmt.Sprintf("%s ~ %s · %s（数据源 %d 项）", startDate, endDate, tplLabel, len(sources))
	s.finishReportJobStep(jobID, "prepare", "done", 15, prepDetail)
	s.appendReportJobLog(jobID, "准备完成："+prepDetail)

	if isReportJobCanceled(ctx, nil) {
		s.finalizeReportJob(jobID, "canceled", "", "", "已手动取消")
		return domain.ReportSnapshot{}, context.Canceled
	}

	s.startReportJobStep(jobID, "collect", 20, "正在扫描任务、提交、工单与对话证据…")

	verifyFacts := cfg.VerifyFacts
	if in.VerifyFacts != nil {
		verifyFacts = *in.VerifyFacts
	}
	llmProfileID := strings.TrimSpace(in.LLMProfileID)
	if llmProfileID == "" {
		llmProfileID = cfg.LLMProfileID
	}

	srcSet := map[string]bool{}
	for _, sc := range sources {
		srcSet[sc] = true
	}

	// Collect structured evidence bundle from real Lagrangian data
	evidence := domain.ReportEvidenceSummary{}
	sections := map[string]string{
		"tasks":         "（本周期未启用或无任务进展记录）",
		"commits":       "（本周期未启用或无 Git 提交记录）",
		"remote_links":  "（本周期未启用或无工单/MR 关联记录）",
		"agent_threads": "（本周期未启用或无 Agent 对话线索）",
		"knowledge":     "（本周期未启用或无知识库更新）",
		"external_runs": "（本周期无外部自动执行记录）",
	}

	allTasks, _ := store.ListTasks(ctx, storage.TaskFilter{IncludeArchived: true})
	excludeTaskIDs := cfg.ExcludeTaskIDs
	if in.ExcludeTaskIDs != nil {
		excludeTaskIDs = in.ExcludeTaskIDs
	}
	excludeTags := cfg.ExcludeTags
	if in.ExcludeTags != nil {
		excludeTags = in.ExcludeTags
	}
	excludedTaskIDSet := map[string]bool{}
	for _, id := range excludeTaskIDs {
		if tid := strings.TrimSpace(id); tid != "" {
			excludedTaskIDSet[tid] = true
		}
	}
	excludedTagSet := map[string]bool{}
	for _, tg := range excludeTags {
		if norm := strings.ToLower(strings.TrimSpace(tg)); norm != "" {
			excludedTagSet[norm] = true
		}
	}
	appCfg := s.Config()
	isTaskExcluded := func(t domain.Task) bool {
		if appCfg.IsPausedStatus(t.Status) {
			return true
		}
		if excludedTaskIDSet[t.ID] {
			return true
		}
		for _, tg := range t.Tags {
			if excludedTagSet[strings.ToLower(strings.TrimSpace(tg))] {
				return true
			}
		}
		return false
	}
	effectiveExcludedTaskIDs := map[string]bool{}
	for _, t := range allTasks {
		if isTaskExcluded(t) {
			effectiveExcludedTaskIDs[t.ID] = true
		}
	}

	var taskLines, blockedIdleLines, commitLines, remoteLines, linkedThreadLines, extRunLines []string
	seenSHAs := map[string]bool{}
	seenRemoteKeys := map[string]bool{}
	seenKnownRemoteKeys := map[string]bool{}
	addKnownRemoteKey := func(k string) {
		k = strings.TrimSpace(k)
		if k == "" || seenKnownRemoteKeys[k] {
			return
		}
		seenKnownRemoteKeys[k] = true
		evidence.KnownRemoteKeys = append(evidence.KnownRemoteKeys, k)
	}
	seenLinkedThreadIDs := map[string]bool{}

	// Collect in-period external agent runs (e.g. Multica) upfront so linked runs
	// enrich their owning tasks and all personal runs enter the automation block.
	extRunsByTask := map[string][]domain.ExternalRun{}
	var inPeriodExtRuns []domain.ExternalRun
	if allExtRuns, err := store.ListExternalRuns(ctx, storage.ExternalRunFilter{Limit: 300}); err == nil {
		for _, er := range allExtRuns {
			if er.TaskID != "" && effectiveExcludedTaskIDs[er.TaskID] {
				continue
			}
			dStart := localDateOfRFC3339(er.StartedAt, er.CreatedAt)
			dComp := localDateOfRFC3339(er.CompletedAt, time.Time{})
			if !dateInRange(dStart, startDate, endDate) && (dComp == "" || !dateInRange(dComp, startDate, endDate)) {
				continue
			}
			inPeriodExtRuns = append(inPeriodExtRuns, er)
			if er.TaskID != "" {
				extRunsByTask[er.TaskID] = append(extRunsByTask[er.TaskID], er)
			}
			addKnownRemoteKey(er.ExternalKey)
			addKnownRemoteKey(er.ParentKey)
		}
	}

	for _, t := range allTasks {
		if effectiveExcludedTaskIDs[t.ID] {
			if detail, err := s.GetTaskDetail(ctx, t.ID); err == nil {
				for _, th := range detail.AgentThreads {
					seenLinkedThreadIDs[th.ID] = true
				}
			}
			continue
		}
		detail, err := s.GetTaskDetail(ctx, t.ID)
		if err != nil {
			continue
		}
		var inPeriodProg []domain.ProgressEntry
		for _, p := range detail.Progress {
			if dateInRange(p.OccurredOn, startDate, endDate) {
				inPeriodProg = append(inPeriodProg, p)
			}
		}
		sort.SliceStable(inPeriodProg, func(i, j int) bool {
			if inPeriodProg[i].OccurredOn != inPeriodProg[j].OccurredOn {
				return inPeriodProg[i].OccurredOn < inPeriodProg[j].OccurredOn
			}
			return inPeriodProg[i].CreatedAt.Before(inPeriodProg[j].CreatedAt)
		})
		var inPeriodCommits []domain.CommitLink
		for _, c := range detail.Commits {
			if strings.TrimSpace(c.SupersededBy) != "" {
				continue
			}
			cDate := localDateOfRFC3339(c.CommittedAt, c.CreatedAt)
			if dateInRange(cDate, startDate, endDate) {
				inPeriodCommits = append(inPeriodCommits, c)
			}
		}
		var inPeriodRemoteLinks []domain.RemoteLink
		inPeriodRLKeys := map[string]bool{}
		for _, rl := range detail.RemoteLinks {
			dCre := localDateOfRFC3339("", rl.CreatedAt)
			dChg := localDateOfRFC3339("", rl.StateChangedAt)
			if dateInRange(dCre, startDate, endDate) || dateInRange(dChg, startDate, endDate) {
				inPeriodRemoteLinks = append(inPeriodRemoteLinks, rl)
				inPeriodRLKeys[strings.ToUpper(rl.RemoteKey)] = true
			}
		}
		taskExtRuns := extRunsByTask[t.ID]
		taskActiveInPeriod := len(inPeriodProg) > 0 || len(inPeriodCommits) > 0 || len(inPeriodRemoteLinks) > 0 || len(taskExtRuns) > 0

		if srcSet["tasks"] {
			if taskActiveInPeriod {
				evidence.TasksCount++
				evidence.ProgressCount += len(inPeriodProg)
				evidence.KnownTaskTitles = append(evidence.KnownTaskTitles, t.Title)
				line := fmt.Sprintf("- **[%s] %s**（优先级：%s）", t.Status, t.Title, t.Priority)
				if snap := detail.Task.LiveSnapshot; snap != nil {
					var snapParts []string
					if sSum := strings.TrimSpace(snap.Summary); sSum != "" {
						snapParts = append(snapParts, "摘要："+truncateRunes(strings.ReplaceAll(sSum, "\n", " "), 260))
					}
					if len(snap.CompletedItems) > 0 {
						snapParts = append(snapParts, "已闭环："+strings.Join(snap.CompletedItems, "；"))
					}
					if len(snap.PendingItems) > 0 {
						snapParts = append(snapParts, "待收尾："+strings.Join(snap.PendingItems, "；"))
					}
					if len(snap.Blockers) > 0 {
						snapParts = append(snapParts, "当前阻塞："+strings.Join(snap.Blockers, "；"))
					}
					if len(snap.NextActions) > 0 {
						snapParts = append(snapParts, "下一步："+strings.Join(snap.NextActions, "；"))
					}
					if len(snapParts) > 0 {
						line += fmt.Sprintf("\n  - 【当前最新全景态（最高优先级事实基准，若与早期进展冲突以此为准）】%s", strings.Join(snapParts, " ｜ "))
					}
				}
				if t.Blocker != "" {
					line += fmt.Sprintf("\n  - 阻塞：%s", t.Blocker)
				}
				if t.NextAction != "" {
					line += fmt.Sprintf("\n  - 登记下一步（若与本周期最新进展冲突，以最新进展为准）：%s", t.NextAction)
				}
				for _, p := range inPeriodProg {
					body := strings.ReplaceAll(strings.TrimSpace(p.Body), "\n", " ")
					maxRunes := 450
					if p.Source == "mcp" || p.Source == "manual" {
						maxRunes = 700
					}
					if len([]rune(body)) > maxRunes {
						body = string([]rune(body)[:maxRunes]) + "…"
					}
					line += fmt.Sprintf("\n  - [%s][%s] %s：%s", p.OccurredOn, p.Source, p.Title, body)
				}
				for _, er := range taskExtRuns {
					d := localDateOfRFC3339(er.StartedAt, er.CreatedAt)
					dur := formatExternalRunDuration(er.DurationSec)
					meta := externalRunStatusLabel(er.RunStatus)
					if er.AgentName != "" {
						meta += " · " + er.AgentName
					}
					if dur != "" {
						meta += " · " + dur
					}
					summary := strings.ReplaceAll(strings.TrimSpace(er.ResultSummary), "\n", " ")
					if summary == "" && er.ErrorMessage != "" {
						summary = "失败：" + strings.ReplaceAll(strings.TrimSpace(er.ErrorMessage), "\n", " ")
					}
					summary = truncateRunes(summary, 360)
					line += fmt.Sprintf("\n  - [%s][%s] `%s` %s（%s）：%s", d, er.Provider, er.ExternalKey, er.Title, meta, summary)
				}
				taskLines = append(taskLines, line)
			} else if !t.Archived && (t.Status == "blocked" || strings.TrimSpace(t.Blocker) != "") {
				evidence.KnownTaskTitles = append(evidence.KnownTaskTitles, t.Title)
				blk := strings.TrimSpace(t.Blocker)
				if blk == "" {
					blk = "任务当前处于阻塞状态"
				}
				blockedIdleLines = append(blockedIdleLines, fmt.Sprintf("- **[%s] %s** — 阻塞：%s", t.Status, t.Title, blk))
			}
		}

		if srcSet["commits"] {
			for _, c := range inPeriodCommits {
				if seenSHAs[c.SHA] {
					continue
				}
				seenSHAs[c.SHA] = true
				evidence.CommitsCount++
				shortSHA := c.SHA
				if len(shortSHA) > 8 {
					shortSHA = shortSHA[:8]
				}
				evidence.KnownCommitSHAs = append(evidence.KnownCommitSHAs, shortSHA)
				commitLines = append(commitLines, fmt.Sprintf("- `%s` [%s/%s] %s（作者：%s · 关联任务：%s）",
					shortSHA, c.RepoName, c.BranchName, c.Title, c.Author, t.Title))
			}
		}

		if srcSet["remote_links"] {
			for _, rl := range inPeriodRemoteLinks {
				if seenRemoteKeys[rl.RemoteKey] {
					continue
				}
				seenRemoteKeys[rl.RemoteKey] = true
				evidence.RemoteLinksCount++
				addKnownRemoteKey(rl.RemoteKey)
				remoteLines = append(remoteLines, fmt.Sprintf("- [%s] `%s` %s（状态：%s · 关联任务：%s）",
					rl.RemoteKind, rl.RemoteKey, rl.Title, rl.RemoteState, t.Title))
			}
			// Include current live status of cross-period remote links explicitly
			// referenced by this task's in-period progress or commits, marked clearly
			// as historical context so LLM does not double-count them as new deliveries.
			if taskActiveInPeriod && (len(inPeriodProg) > 0 || len(inPeriodCommits) > 0) {
				refCorpus := buildTaskPeriodRefCorpus(inPeriodProg, inPeriodCommits)
				for _, rl := range detail.RemoteLinks {
					if inPeriodRLKeys[strings.ToUpper(rl.RemoteKey)] || seenRemoteKeys[rl.RemoteKey] {
						continue
					}
					if !remoteLinkReferencedInText(rl.RemoteKey, refCorpus) {
						continue
					}
					seenRemoteKeys[rl.RemoteKey] = true
					evidence.RemoteLinksCount++
					addKnownRemoteKey(rl.RemoteKey)
					remoteLines = append(remoteLines, fmt.Sprintf("- [%s] `%s` %s（跨周期引用，非本周期新建/合入 · 当前最新状态：%s · 关联任务：%s；仅作状态核对，勿作为本周期新成果重复列报）",
						rl.RemoteKind, rl.RemoteKey, rl.Title, rl.RemoteState, t.Title))
				}
			}
		}

		if srcSet["agent_threads"] && !t.Archived {
			for _, th := range detail.AgentThreads {
				if th.Ignored || seenLinkedThreadIDs[th.ID] {
					continue
				}
				snippet, activeDays, ok := extractThreadPeriodHighlights(ctx, store, th, startDate, endDate, 6, 300, 1600)
				if !ok {
					continue
				}
				seenLinkedThreadIDs[th.ID] = true
				evidence.AgentThreadsCount++
				linkedThreadLines = append(linkedThreadLines, fmt.Sprintf("- [%s · 关联任务：%s] **%s**（消息 %d · 区间活跃 %d 天）：%s",
					th.Source, t.Title, th.Title, th.MessageCount, activeDays, snippet))
			}
		}
	}

	if srcSet["agent_threads"] {
		if len(linkedThreadLines) > 0 {
			sections["agent_threads"] = strings.Join(linkedThreadLines, "\n")
		} else {
			threads, _ := store.ListAgentThreads(ctx, storage.AgentThreadFilter{Limit: 100})
			var lines []string
			for _, th := range threads {
				if th.Ignored || th.MessageCount < 4 || seenLinkedThreadIDs[th.ID] {
					continue
				}
				snippet, activeDays, ok := extractThreadPeriodHighlights(ctx, store, th, startDate, endDate, 4, 260, 900)
				if !ok {
					continue
				}
				evidence.AgentThreadsCount++
				lines = append(lines, fmt.Sprintf("- [%s/%s] **%s**（消息 %d · 区间活跃 %d 天）：%s",
					th.Source, th.WorkstationName, th.Title, th.MessageCount, activeDays, snippet))
			}
			if len(lines) > 0 {
				sections["agent_threads"] = strings.Join(lines, "\n")
			}
		}
	}

	if srcSet["knowledge"] {
		kbs, _ := store.ListKnowledgeBases(ctx)
		var lines []string
		for _, kb := range kbs {
			docs, _ := store.ListKnowledgeDocs(ctx, kb.ID)
			for _, doc := range docs {
				if !dateInRange(localDateOfRFC3339("", doc.UpdatedAt), startDate, endDate) {
					continue
				}
				evidence.KnowledgeCount++
				lines = append(lines, fmt.Sprintf("- [%s] `%s`（%s）", kb.Name, doc.RelPath, doc.Title))
			}
		}
		if len(lines) > 0 {
			sections["knowledge"] = strings.Join(lines, "\n")
		}
	}

	if len(taskLines) > 0 || len(blockedIdleLines) > 0 {
		var parts []string
		if len(taskLines) > 0 {
			parts = append(parts, strings.Join(taskLines, "\n"))
		}
		if len(blockedIdleLines) > 0 {
			parts = append(parts, "### 持续阻塞项（本周期无新增代码或进展，仅作「工作问题/阻塞」参考，严禁写入「本周完成工作」）\n"+strings.Join(blockedIdleLines, "\n"))
		}
		sections["tasks"] = strings.Join(parts, "\n\n")
	}
	if len(commitLines) > 0 {
		sections["commits"] = strings.Join(commitLines, "\n")
	}
	if len(remoteLines) > 0 {
		sections["remote_links"] = strings.Join(remoteLines, "\n")
	}
	if len(inPeriodExtRuns) > 0 {
		for _, er := range inPeriodExtRuns {
			d := localDateOfRFC3339(er.StartedAt, er.CreatedAt)
			dur := formatExternalRunDuration(er.DurationSec)
			meta := []string{externalRunStatusLabel(er.RunStatus)}
			if er.AgentName != "" {
				meta = append(meta, "Agent: "+er.AgentName)
			}
			if dur != "" {
				meta = append(meta, "耗时: "+dur)
			}
			if er.TaskTitle != "" {
				meta = append(meta, "关联任务: "+er.TaskTitle)
			} else {
				meta = append(meta, "未绑定任务")
			}
			keyLabel := er.ExternalKey
			if keyLabel == "" {
				keyLabel = er.ExternalRunID
			}
			summary := strings.ReplaceAll(strings.TrimSpace(er.ResultSummary), "\n", " ")
			if summary == "" && er.ErrorMessage != "" {
				summary = "失败：" + strings.ReplaceAll(strings.TrimSpace(er.ErrorMessage), "\n", " ")
			}
			summary = truncateRunes(summary, 360)
			line := fmt.Sprintf("- [%s][%s] `%s` **%s**（%s）", d, strings.ToUpper(er.Provider), keyLabel, er.Title, strings.Join(meta, " · "))
			if summary != "" {
				line += "：" + summary
			}
			extRunLines = append(extRunLines, line)
		}
		sections["external_runs"] = strings.Join(extRunLines, "\n")
	}

	// Deterministic baseline template render
	summaryText := fmt.Sprintf("任务 %d 项　｜　提交 %d 条　｜　外部工单/MR %d 项　｜　对话线索 %d 条",
		evidence.TasksCount, evidence.CommitsCount, evidence.RemoteLinksCount, evidence.AgentThreadsCount)
	if len(inPeriodExtRuns) > 0 {
		summaryText += fmt.Sprintf("　｜　外部自动执行 %d 次", len(inPeriodExtRuns))
	}
	if evidence.KnowledgeCount > 0 {
		summaryText += fmt.Sprintf("　｜　知识库 %d 篇", evidence.KnowledgeCount)
	}
	s.mutateReportJob(jobID, func(e *reportJobEntry) {
		evCopy := evidence
		e.job.Evidence = &evCopy
	})
	collectDetail := fmt.Sprintf("任务 %d · 进展 %d · 提交 %d · 工单/MR %d · 对话 %d",
		evidence.TasksCount, evidence.ProgressCount, evidence.CommitsCount, evidence.RemoteLinksCount, evidence.AgentThreadsCount)
	if evidence.KnowledgeCount > 0 {
		collectDetail += fmt.Sprintf(" · 知识库 %d", evidence.KnowledgeCount)
	}
	s.finishReportJobStep(jobID, "collect", "done", 40, collectDetail)
	s.appendReportJobLog(jobID, "证据采集完成："+collectDetail)

	if isReportJobCanceled(ctx, nil) {
		s.finalizeReportJob(jobID, "canceled", "", "", "已手动取消")
		return domain.ReportSnapshot{}, context.Canceled
	}

	baselineMD := renderReportTemplate(tpl, title, startDate, endDate, summaryText, sections)
	evidenceMD := baselineMD
	if isCustomTemplate {
		evidenceMD = renderReportTemplate(DefaultReportTemplate, title, startDate, endDate, summaryText, sections)
	}

	renderedMD := baselineMD
	usedProfileID := ""
	usedModel := ""
	status := "completed"

	// Optional LLM synthesis strictly grounded on collected evidence
	llmPrompt := buildReportSynthesisPrompt(isCustomTemplate, tpl, title, startDate, endDate, summaryText, baselineMD, evidenceMD)

	// Determine whether any LLM was explicitly requested or routed for "report"
	llmExpected := llmProfileID != ""
	if !llmExpected {
		if routes, rErr := store.ListLLMRoutes(ctx); rErr == nil {
			for _, r := range routes {
				if r.Scenario == "report" && (strings.TrimSpace(r.ProfileID) != "" || strings.TrimSpace(r.FallbackProfileID) != "") {
					llmExpected = true
					break
				}
			}
		}
	}

	if llmExpected {
		s.startReportJobStep(jobID, "synthesize", 50, "准备调用 AI 模型合成…")
	} else {
		s.startReportJobStep(jobID, "synthesize", 50, "未配置报告模型，跳过 AI 合成")
	}
	attemptIdx := 0
	out, usedProfile, llmErr := s.GenerateWithLLMObserved(ctx, "report", llmProfileID, llmPrompt, components.GenerateOptions{
		System:      "你是严谨的个人工程台账报告助手，必须完全基于提供的事实证据输出 Markdown 报告，严禁臆测。",
		Temperature: 0.2,
		MaxTokens:   4096,
	}, func(event, profileName, model, detail string) {
		switch event {
		case "trying":
			attemptIdx++
			label := fmt.Sprintf("%s (%s)", profileName, model)
			if attemptIdx == 1 {
				s.updateReportJobStepDetail(jobID, "synthesize", 58, "正在调用主模型 "+label+"…")
				s.appendReportJobLog(jobID, "开始调用模型："+label)
			} else {
				s.updateReportJobStepDetail(jobID, "synthesize", 70, "已切换备用模型 "+label+"…")
				s.appendReportJobLog(jobID, "主模型失败，自动切换备用模型："+label)
			}
		case "failed":
			shortErr := detail
			if len([]rune(shortErr)) > 120 {
				shortErr = string([]rune(shortErr)[:120]) + "…"
			}
			s.appendReportJobLog(jobID, fmt.Sprintf("模型 %s (%s) 失败：%s", profileName, model, shortErr))
		case "succeeded":
			s.appendReportJobLog(jobID, fmt.Sprintf("模型 %s (%s) 生成成功", profileName, model))
		}
	})

	if isReportJobCanceled(ctx, llmErr) {
		s.finishReportJobStep(jobID, "synthesize", "canceled", 70, "已手动取消")
		s.finalizeReportJob(jobID, "canceled", "", "", "已手动取消")
		return domain.ReportSnapshot{}, context.Canceled
	}

	cleanedOut := stripOuterMarkdownFence(out)
	substantiveOut := strings.TrimSpace(strings.Trim(cleanedOut, "#*-_`> \t\r\n"))
	if llmErr == nil && len([]rune(substantiveOut)) >= 12 {
		renderedMD = cleanedOut
		usedProfileID = usedProfile.ID
		usedModel = usedProfile.Model
		s.finishReportJobStep(jobID, "synthesize", "done", 85, fmt.Sprintf("已由 %s (%s) 完成合成", usedProfile.Name, usedProfile.Model))
	} else if llmExpected {
		// Explicit or scenario-routed LLM failed or returned truncated/empty body -> clean deterministic template fallback
		status = "fallback"
		reason := "AI 模型调用失败或超时"
		if llmErr != nil && strings.TrimSpace(llmErr.Error()) != "" {
			reason = strings.TrimSpace(llmErr.Error())
		}
		if isCustomTemplate && !strings.Contains(tpl, "{{tasks}}") && !strings.Contains(tpl, "{{commits}}") {
			renderedMD = fmt.Sprintf("> ⚠️ 本次报告 AI 合成未成功（%s），以下为原始模板与本周期事实证据草稿，可直接调整模型超时后重新生成。\n\n%s\n\n---\n\n%s",
				reason, baselineMD, evidenceMD)
		}
		shortReason := reason
		if len([]rune(shortReason)) > 100 {
			shortReason = string([]rune(shortReason)[:100]) + "…"
		}
		s.finishReportJobStep(jobID, "synthesize", "failed", 85, "AI 合成失败，回退模板直出："+shortReason)
		s.appendReportJobLog(jobID, "回退模板直出："+shortReason)
	} else {
		s.finishReportJobStep(jobID, "synthesize", "skipped", 85, "未配置报告模型，使用模板直出")
	}

	factCheck := domain.FactCheckResult{Enabled: verifyFacts, Passed: true}
	if verifyFacts {
		s.startReportJobStep(jobID, "verify", 90, "核对工单号、提交哈希与任务标题…")
		factCheck = verifyReportFacts(renderedMD, evidence, evidenceMD)
		if factCheck.Passed {
			s.finishReportJobStep(jobID, "verify", "done", 94, fmt.Sprintf("核验通过（已验证 %d 项）", factCheck.VerifiedItems))
		} else {
			s.finishReportJobStep(jobID, "verify", "done", 94, fmt.Sprintf("存在 %d 条待核查项（已验证 %d 项）", len(factCheck.Warnings), factCheck.VerifiedItems))
		}
	} else {
		s.finishReportJobStep(jobID, "verify", "skipped", 94, "未开启事实核验")
	}

	// 自动投递分流：仅在显式指定推送角色或 Cron 定时触发时进入自动投递；
	// 手动生成默认仅落盘快照供人工审阅微调，不自动推送。核验未通过时强制阻断正文投递并改为核查提醒。
	triggerKind := strings.ToLower(strings.TrimSpace(in.Trigger))
	explicitDispatchRole := strings.TrimSpace(in.DispatchBotRole)
	var subRoutes []domain.BotRoute
	var legacyRole string
	if explicitDispatchRole != "" {
		legacyRole = explicitDispatchRole
	} else if triggerKind == "cron" {
		subRoutes = s.findReportSubscriptionRoutes(ctx, cfg.ID)
		if len(subRoutes) == 0 {
			// Backward-compatible fallback for unmigrated configs still carrying BotRole.
			legacyRole = strings.TrimSpace(cfg.BotRole)
		}
	}
	willAutoDispatch := len(subRoutes) > 0 || legacyRole != ""
	if willAutoDispatch && verifyFacts && !factCheck.Passed {
		factCheck.DispatchBlocked = true
		factCheck.BlockedReason = fmt.Sprintf("发现 %d 条待核实引用，已阻断自动推送；请审阅微调或人工确认后放行", len(factCheck.Warnings))
	}

	s.startReportJobStep(jobID, "save", 96, "写入历史快照…")
	snap, err := store.CreateReportSnapshot(ctx, domain.ReportSnapshot{
		ID:           "snap-" + uuid.NewString()[:8],
		ConfigID:     cfg.ID,
		Title:        title,
		PeriodStart:  startDate,
		PeriodEnd:    endDate,
		Sources:      sources,
		Evidence:     evidence,
		RenderedMD:   renderedMD,
		LLMProfileID: usedProfileID,
		LLMModel:     usedModel,
		FactCheck:    factCheck,
		Status:       status,
	})
	if err != nil {
		s.finishReportJobStep(jobID, "save", "failed", 96, err.Error())
		s.finalizeReportJob(jobID, "failed", "", usedModel, err.Error())
		return domain.ReportSnapshot{}, err
	}

	saveDetail := "已保存快照 " + snap.ID
	if len(subRoutes) > 0 {
		queued, _ := s.dispatchReportToRoutes(ctx, subRoutes, snap, factCheck.DispatchBlocked)
		if factCheck.DispatchBlocked {
			saveDetail += fmt.Sprintf("（核验未通过，已阻断自动推送并向 %d 个订阅目标发送核查提醒）", len(queued))
		} else {
			saveDetail += fmt.Sprintf("（已按订阅规则推送至 %d 个机器人）", len(queued))
		}
	} else if legacyRole != "" {
		if factCheck.DispatchBlocked {
			_, _ = s.EnqueueOutboxByRole(ctx, legacyRole, "", "⚠️ [推送已阻断] "+snap.Title, buildReportBlockedAlertBody(snap), "report_blocked:"+snap.ID)
			_, _ = s.FlushOutbox(ctx)
			saveDetail += "（核验未通过，已阻断自动推送并发送核查提醒）"
		} else {
			_, _ = s.EnqueueOutboxByRole(ctx, legacyRole, "", snap.Title, snap.RenderedMD, "report:"+snap.ID)
			_, _ = s.FlushOutbox(ctx)
			saveDetail += "（已入队推送机器人：" + legacyRole + "）"
		}
	}
	s.finishReportJobStep(jobID, "save", "done", 100, saveDetail)
	s.appendReportJobLog(jobID, saveDetail)
	s.finalizeReportJob(jobID, status, snap.ID, usedModel, "")
	return snap, nil
}

// DispatchReportSnapshot 将已保存的报告快照手动投递至指定机器人或匹配职责的机器人 Outbox，并立即触发一次投递刷新。
func (s *Service) DispatchReportSnapshot(ctx context.Context, snapshotID, botID, role, target string) ([]domain.OutboxMessage, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	snap, err := store.GetReportSnapshot(ctx, strings.TrimSpace(snapshotID))
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(botID) != "" {
		msg, err := s.EnqueueOutboxForBot(ctx, botID, role, target, snap.Title, snap.RenderedMD, "")
		if err != nil {
			return nil, err
		}
		_, _ = s.FlushOutbox(ctx)
		return []domain.OutboxMessage{msg}, nil
	}
	if strings.TrimSpace(role) == "" {
		role = "report"
	}
	msgs, err := s.EnqueueOutboxByRole(ctx, role, target, snap.Title, snap.RenderedMD, "")
	if err != nil {
		return nil, err
	}
	_, _ = s.FlushOutbox(ctx)
	return msgs, nil
}

var (
	reIssueKey     = regexp.MustCompile(`\b[A-Z][A-Z0-9_]{1,10}-\d+\b`)
	reCommitSHA    = regexp.MustCompile("`([0-9a-f]{7,40})`")
	reEvidenceHex  = regexp.MustCompile(`\b([0-9a-f]{7,40})\b`)
)

// verifyReportFacts 交叉比对报告正文中的工单号与反引号提交哈希是否真实存在于本周期结构化证据及语料中；
// 只要发现任一未出现在证据集中的编号即标记 Passed=false，由上游阻断自动推送。
func verifyReportFacts(markdown string, ev domain.ReportEvidenceSummary, evidenceCorpus ...string) domain.FactCheckResult {
	res := domain.FactCheckResult{Enabled: true, Passed: true}
	knownKeys := map[string]bool{}
	for _, k := range ev.KnownRemoteKeys {
		knownKeys[k] = true
		knownKeys[strings.ToUpper(k)] = true
	}
	knownSHAs := map[string]bool{}
	addKnownSHA := func(sha string) {
		sha = strings.ToLower(strings.TrimSpace(sha))
		if len(sha) < 7 {
			return
		}
		knownSHAs[sha] = true
		if len(sha) > 8 {
			knownSHAs[sha[:8]] = true
		}
		if len(sha) > 7 {
			knownSHAs[sha[:7]] = true
		}
	}
	for _, sha := range ev.KnownCommitSHAs {
		addKnownSHA(sha)
	}
	// Also whitelist entity keys & commit SHAs genuinely present in the collected
	// evidence corpus (progress entries, live snapshots, agent threads, external runs)
	// so legitimate references are not falsely flagged while hallucinated IDs still fail.
	for _, corpus := range evidenceCorpus {
		if strings.TrimSpace(corpus) == "" {
			continue
		}
		for _, k := range reIssueKey.FindAllString(corpus, -1) {
			knownKeys[k] = true
			knownKeys[strings.ToUpper(k)] = true
		}
		for _, m := range reEvidenceHex.FindAllStringSubmatch(strings.ToLower(corpus), -1) {
			if len(m) >= 2 {
				addKnownSHA(m[1])
			}
		}
	}

	seenWarn := map[string]bool{}
	for _, k := range reIssueKey.FindAllString(markdown, -1) {
		if knownKeys[k] || knownKeys[strings.ToUpper(k)] {
			res.VerifiedItems++
		} else if !seenWarn["key:"+k] {
			seenWarn["key:"+k] = true
			res.Warnings = append(res.Warnings, fmt.Sprintf("报告中提及工单号 %s 未在本周期证据集中出现", k))
		}
	}
	for _, m := range reCommitSHA.FindAllStringSubmatch(markdown, -1) {
		sha := strings.ToLower(m[1])
		short := sha
		if len(short) > 8 {
			short = short[:8]
		}
		short7 := sha[:7]
		if knownSHAs[sha] || knownSHAs[short] || knownSHAs[short7] {
			res.VerifiedItems++
		} else if !seenWarn["sha:"+short] {
			seenWarn["sha:"+short] = true
			res.Warnings = append(res.Warnings, fmt.Sprintf("报告中提及提交 %s 未在本周期证据集中出现", short))
		}
	}
	for _, title := range ev.KnownTaskTitles {
		if title != "" && strings.Contains(markdown, title) {
			res.VerifiedItems++
		}
	}
	if len(res.Warnings) > 0 {
		res.Passed = false
	}
	return res
}

func renderReportTemplate(tpl, title, startDate, endDate, summaryText string, sections map[string]string) string {
	out := tpl
	out = strings.ReplaceAll(out, "{{title}}", title)
	out = strings.ReplaceAll(out, "{{period}}", startDate+" ~ "+endDate)
	out = strings.ReplaceAll(out, "{{date}}", endDate)
	out = strings.ReplaceAll(out, "{{summary}}", summaryText)
	out = strings.ReplaceAll(out, "{{tasks}}", sections["tasks"])
	out = strings.ReplaceAll(out, "{{commits}}", sections["commits"])
	out = strings.ReplaceAll(out, "{{remote_links}}", sections["remote_links"])
	out = strings.ReplaceAll(out, "{{agent_threads}}", sections["agent_threads"])
	out = strings.ReplaceAll(out, "{{knowledge}}", sections["knowledge"])
	out = strings.ReplaceAll(out, "{{external_runs}}", sections["external_runs"])
	return out
}

func buildReportSynthesisPrompt(isCustomTemplate bool, rawTpl, title, startDate, endDate, summaryText, baselineMD, evidenceMD string) string {
	if !isCustomTemplate {
		return fmt.Sprintf(
			"请基于以下已核实的工程证据草稿，整理生成精炼、客观、适合即时通讯或邮件阅读的 Markdown 工程报告。\n"+
				"严格约束：\n"+
				"1. 只能陈述下方事实证据中存在的任务、提交哈希、工单编号、Agent 线索和知识库文档，禁止编造任何未出现的数据或编号。\n"+
				"2. 采用清晰卡片式排版：顶部用 `### 📊 %s` 作标题，紧接 `>` 引用块给出统计周期与核心量化概览，随后按「**核心进展**」「**代码交付**」「**风险与下一步**」分节提炼重点，跳过无记录的空白小节。\n"+
				"3. 结论前置、条目精炼（单条不超过 2 行），不使用深层嵌套列表，不要使用原始 HTML 标签，不要在整篇报告外层包裹 ```markdown 代码块。\n\n"+
				"--- 事实证据草稿 ---\n%s", title, baselineMD)
	}
	tplSpec := rawTpl
	tplSpec = strings.ReplaceAll(tplSpec, "{{title}}", title)
	tplSpec = strings.ReplaceAll(tplSpec, "{{period}}", startDate+" ~ "+endDate)
	tplSpec = strings.ReplaceAll(tplSpec, "{{date}}", endDate)
	tplSpec = strings.ReplaceAll(tplSpec, "{{summary}}", summaryText)
	return fmt.Sprintf(
		"请严格按照下方【目标输出模板】的格式与规范，基于【本周期事实证据】生成最终工作报告。\n"+
			"严格约束：\n"+
			"1. 严格保留模板中的固定抬头、章节结构、标题格式、编号样式与行文语气，禁止改写为默认卡片式结构或增删固定抬头内容。\n"+
			"2. 所有动态内容必须完全来源于下方【本周期事实证据】，严禁编造任何未出现在证据中的项目、版本号、提交哈希、工单号、量化数字或现场验收结论；严格区分「本地测试通过」「已提交/已合并」与「已完成现场验证」。\n"+
			"3. 严格执行模板中标注的可选章节与裁剪规则（如无阻断时省略问题小节、无对应进展时省略专项并顺延编号）；输出最终正文时不要残留模板注释、编写说明或未替换占位符，也不要在整篇输出外层包裹 ```markdown 代码块。\n"+
			"4. 严格执行「新态覆写旧态」原则：同一事项在周期内出现多条按日进展时，必须以任务的「当前最新全景态」、较晚日期进展以及最新 MR/工单状态为准覆写早期中间态，严禁在同一份报告中同时写出前半周的“尚未提交/阻塞”与后半周的“已提交/已关闭”造成前后矛盾；标注为「历史关联」的跨周期旧 MR/工单仅作背景核对，严禁作为本周期新交付成果重复列报；「持续阻塞项」小节仅用于填写工作问题/阻塞，严禁将其描述为本周完成工作。\n\n"+
			"--- 目标输出模板 ---\n%s\n\n"+
			"--- 本周期事实证据（%s ~ %s） ---\n%s",
		tplSpec, startDate, endDate, evidenceMD)
}

func normalizePeriodType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "weekly", "custom":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "daily"
	}
}

func normalizeReportSources(in []string) []string {
	valid := map[string]bool{
		"tasks": true, "commits": true, "remote_links": true, "agent_threads": true, "knowledge": true,
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		s := strings.ToLower(strings.TrimSpace(raw))
		if valid[s] && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return []string{"tasks", "commits", "remote_links", "agent_threads"}
	}
	return out
}

func normalizeReportPeriodRule(in *domain.ReportPeriodRule) *domain.ReportPeriodRule {
	if in == nil {
		return nil
	}
	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	switch mode {
	case "rolling_days":
		days := in.Days
		if days <= 0 {
			days = 7
		}
		if days > 365 {
			days = 365
		}
		return &domain.ReportPeriodRule{
			Mode: "rolling_days",
			Days: days,
		}
	case "natural":
		preset := strings.ToLower(strings.TrimSpace(in.Preset))
		switch preset {
		case "this_week", "last_week", "this_month", "last_month":
			return &domain.ReportPeriodRule{
				Mode:   "natural",
				Preset: preset,
			}
		case "weekday_range":
			startWD := in.StartWeekday
			if startWD < 1 || startWD > 7 {
				startWD = 1 // Monday
			}
			endWD := in.EndWeekday
			if endWD < 0 || endWD > 7 {
				endWD = 0 // Trigger day
			}
			return &domain.ReportPeriodRule{
				Mode:         "natural",
				Preset:       "weekday_range",
				StartWeekday: startWD,
				EndWeekday:   endWD,
			}
		default:
			return &domain.ReportPeriodRule{
				Mode:   "natural",
				Preset: "this_week",
			}
		}
	default:
		return nil
	}
}

func resolveReportPeriod(periodType, startIn, endIn string) (string, string) {
	return resolveReportPeriodAt(time.Now(), periodType, nil, startIn, endIn)
}

func resolveReportPeriodWithRule(periodType string, rule *domain.ReportPeriodRule, startIn, endIn string) (string, string) {
	return resolveReportPeriodAt(time.Now(), periodType, rule, startIn, endIn)
}

func resolveReportPeriodAt(now time.Time, periodType string, rule *domain.ReportPeriodRule, startIn, endIn string) (string, string) {
	endStr := strings.TrimSpace(endIn)
	endTime := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	if endStr != "" {
		if parsed, err := time.ParseInLocation("2006-01-02", endStr, now.Location()); err == nil {
			endTime = parsed
		}
	} else {
		endStr = endTime.Format("2006-01-02")
	}

	startStr := strings.TrimSpace(startIn)
	if startStr != "" {
		return startStr, endStr
	}

	switch periodType {
	case "weekly":
		return endTime.AddDate(0, 0, -6).Format("2006-01-02"), endStr
	case "custom":
		if r := normalizeReportPeriodRule(rule); r != nil {
			switch r.Mode {
			case "rolling_days":
				return endTime.AddDate(0, 0, -(r.Days - 1)).Format("2006-01-02"), endStr
			case "natural":
				isoWeekday := func(t time.Time) int {
					wd := int(t.Weekday())
					if wd == 0 {
						return 7
					}
					return wd
				}
				monOffset := isoWeekday(endTime) - 1
				thisMonday := endTime.AddDate(0, 0, -monOffset)
				switch r.Preset {
				case "this_week":
					return thisMonday.Format("2006-01-02"), endStr
				case "last_week":
					lastMon := thisMonday.AddDate(0, 0, -7)
					lastSun := thisMonday.AddDate(0, 0, -1)
					return lastMon.Format("2006-01-02"), lastSun.Format("2006-01-02")
				case "this_month":
					firstDay := time.Date(endTime.Year(), endTime.Month(), 1, 0, 0, 0, 0, endTime.Location())
					return firstDay.Format("2006-01-02"), endStr
				case "last_month":
					firstOfThis := time.Date(endTime.Year(), endTime.Month(), 1, 0, 0, 0, 0, endTime.Location())
					lastDayPrev := firstOfThis.AddDate(0, 0, -1)
					firstDayPrev := time.Date(lastDayPrev.Year(), lastDayPrev.Month(), 1, 0, 0, 0, 0, endTime.Location())
					return firstDayPrev.Format("2006-01-02"), lastDayPrev.Format("2006-01-02")
				case "weekday_range":
					targetEnd := endTime
					if r.EndWeekday >= 1 && r.EndWeekday <= 7 {
						diff := (isoWeekday(endTime) - r.EndWeekday + 7) % 7
						targetEnd = endTime.AddDate(0, 0, -diff)
					}
					diffStart := (isoWeekday(targetEnd) - r.StartWeekday + 7) % 7
					targetStart := targetEnd.AddDate(0, 0, -diffStart)
					return targetStart.Format("2006-01-02"), targetEnd.Format("2006-01-02")
				}
			}
		}
		return endStr, endStr
	default:
		return endStr, endStr
	}
}

func dateInRange(d, start, end string) bool {
	if len(d) < 10 {
		return false
	}
	d = d[:10]
	return d >= start && d <= end
}

// stripOuterMarkdownFence 仅剥离部分模型包裹在整篇报告最外层的单一 markdown 代码围栏，
// 避免破坏正文内部合法的嵌套代码块。
func stripOuterMarkdownFence(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "```") {
		return trimmed
	}
	lines := strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n")
	if len(lines) < 2 {
		return trimmed
	}
	first := strings.ToLower(strings.TrimSpace(lines[0]))
	last := strings.TrimSpace(lines[len(lines)-1])
	if last != "```" {
		return trimmed
	}
	if first == "```markdown" || first == "```md" {
		return strings.TrimSpace(strings.Join(lines[1:len(lines)-1], "\n"))
	}
	if first == "```" {
		// Only unwrap a bare ``` fence when there are no nested fences inside.
		for _, mid := range lines[1 : len(lines)-1] {
			if strings.HasPrefix(strings.TrimSpace(mid), "```") {
				return trimmed
			}
		}
		return strings.TrimSpace(strings.Join(lines[1:len(lines)-1], "\n"))
	}
	return trimmed
}

func buildTaskPeriodRefCorpus(progs []domain.ProgressEntry, commits []domain.CommitLink) string {
	var b strings.Builder
	for _, p := range progs {
		b.WriteString(p.Title)
		b.WriteByte('\n')
		b.WriteString(p.Body)
		b.WriteByte('\n')
	}
	for _, c := range commits {
		b.WriteString(c.Title)
		b.WriteByte('\n')
		b.WriteString(c.BranchName)
		b.WriteByte('\n')
	}
	return strings.ToUpper(b.String())
}

func remoteLinkReferencedInText(remoteKey, upperCorpus string) bool {
	key := strings.ToUpper(strings.TrimSpace(remoteKey))
	if key == "" || upperCorpus == "" {
		return false
	}
	if strings.Contains(upperCorpus, key) {
		return true
	}
	// Match MR/PR short reference (!1952 or #42) with boundary check so !19 doesn't match !1952.
	for _, sep := range []string{"!", "#"} {
		if idx := strings.LastIndex(key, sep); idx >= 0 && idx+1 < len(key) {
			shortRef := key[idx:] // e.g. "!1952"
			searchFrom := 0
			for {
				pos := strings.Index(upperCorpus[searchFrom:], shortRef)
				if pos < 0 {
					break
				}
				end := searchFrom + pos + len(shortRef)
				if end >= len(upperCorpus) || upperCorpus[end] < '0' || upperCorpus[end] > '9' {
					return true
				}
				searchFrom = searchFrom + pos + len(shortRef)
			}
		}
	}
	return false
}
