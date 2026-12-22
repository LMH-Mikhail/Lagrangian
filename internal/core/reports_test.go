package core

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

func TestBuildReportSynthesisPromptRespectsCustomTemplate(t *testing.T) {
	sections := map[string]string{
		"tasks":         "- **[in_progress] Alpha 1.0**",
		"commits":       "- `abc12345` [repo-a/feat] fix: resolve timeout",
		"remote_links":  "- [issue] `PROJ-101` Timeout issue",
		"agent_threads": "（无）",
		"knowledge":     "（无）",
	}

	defaultBaseline := renderReportTemplate(DefaultReportTemplate, "研发周报", "2026-12-01", "2026-12-05", "任务 1 项", sections)
	defaultPrompt := buildReportSynthesisPrompt(false, DefaultReportTemplate, "研发周报", "2026-12-01", "2026-12-05", "任务 1 项", defaultBaseline, defaultBaseline)
	if !strings.Contains(defaultPrompt, "采用清晰卡片式排版") {
		t.Fatalf("expected default prompt to retain card layout instruction, got: %s", defaultPrompt)
	}

	customTpl := "### KR1 平台交付\n- 核心指标稳定\n\n一、本周完成工作\n<!-- 按模块分条 -->\n二、本周工作成果\n三、下周工作计划\n"
	customBaseline := renderReportTemplate(customTpl, "研发周报", "2026-12-01", "2026-12-05", "任务 1 项", sections)
	customPrompt := buildReportSynthesisPrompt(true, customTpl, "研发周报", "2026-12-01", "2026-12-05", "任务 1 项", customBaseline, defaultBaseline)

	if strings.Contains(customPrompt, "采用清晰卡片式排版") {
		t.Fatalf("custom template prompt must NOT enforce hardcoded card layout: %s", customPrompt)
	}
	if !strings.Contains(customPrompt, "### KR1 平台交付") || !strings.Contains(customPrompt, "一、本周完成工作") {
		t.Fatalf("custom template prompt must include the custom template structure: %s", customPrompt)
	}
	if !strings.Contains(customPrompt, "Alpha 1.0") || !strings.Contains(customPrompt, "abc12345") || !strings.Contains(customPrompt, "PROJ-101") {
		t.Fatalf("custom template prompt must include full evidence bundle even when template has no {{tasks}}/{{commits}} placeholders: %s", customPrompt)
	}
}

func TestResolveReportPeriodCustomRules(t *testing.T) {
	// Saturday 2026-12-05
	sat := time.Date(2026, 12, 5, 20, 30, 0, 0, time.UTC)

	tests := []struct {
		name      string
		period    string
		rule      *domain.ReportPeriodRule
		startIn   string
		endIn     string
		wantStart string
		wantEnd   string
	}{
		{
			name:      "rolling 14 days",
			period:    "custom",
			rule:      &domain.ReportPeriodRule{Mode: "rolling_days", Days: 14},
			wantStart: "2026-11-22",
			wantEnd:   "2026-12-05",
		},
		{
			name:      "rolling 30 days",
			period:    "custom",
			rule:      &domain.ReportPeriodRule{Mode: "rolling_days", Days: 30},
			wantStart: "2026-11-06",
			wantEnd:   "2026-12-05",
		},
		{
			name:      "natural this_week (Mon to trigger Sat)",
			period:    "custom",
			rule:      &domain.ReportPeriodRule{Mode: "natural", Preset: "this_week"},
			wantStart: "2026-11-30",
			wantEnd:   "2026-12-05",
		},
		{
			name:      "natural last_week (prev Mon to prev Sun)",
			period:    "custom",
			rule:      &domain.ReportPeriodRule{Mode: "natural", Preset: "last_week"},
			wantStart: "2026-11-23",
			wantEnd:   "2026-11-29",
		},
		{
			name:      "natural this_month",
			period:    "custom",
			rule:      &domain.ReportPeriodRule{Mode: "natural", Preset: "this_month"},
			wantStart: "2026-12-01",
			wantEnd:   "2026-12-05",
		},
		{
			name:      "natural last_month",
			period:    "custom",
			rule:      &domain.ReportPeriodRule{Mode: "natural", Preset: "last_month"},
			wantStart: "2026-11-01",
			wantEnd:   "2026-11-30",
		},
		{
			name:      "weekday_range Sun(7) to Sat(6) on Sat",
			period:    "custom",
			rule:      &domain.ReportPeriodRule{Mode: "natural", Preset: "weekday_range", StartWeekday: 7, EndWeekday: 6},
			wantStart: "2026-11-29",
			wantEnd:   "2026-12-05",
		},
		{
			name:      "weekday_range Mon(1) to Fri(5) on Sat",
			period:    "custom",
			rule:      &domain.ReportPeriodRule{Mode: "natural", Preset: "weekday_range", StartWeekday: 1, EndWeekday: 5},
			wantStart: "2026-11-30",
			wantEnd:   "2026-12-04",
		},
		{
			name:      "manual explicit override wins over custom rule",
			period:    "custom",
			rule:      &domain.ReportPeriodRule{Mode: "rolling_days", Days: 14},
			startIn:   "2026-10-01",
			endIn:     "2026-10-15",
			wantStart: "2026-10-01",
			wantEnd:   "2026-10-15",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotS, gotE := resolveReportPeriodAt(sat, tc.period, tc.rule, tc.startIn, tc.endIn)
			if gotS != tc.wantStart || gotE != tc.wantEnd {
				t.Fatalf("got (%s, %s), want (%s, %s)", gotS, gotE, tc.wantStart, tc.wantEnd)
			}
		})
	}
}

func TestReportConfigPeriodRulePersistence(t *testing.T) {
	ctx := context.Background()
	svc := setupAutoLinkTestService(t)

	created, err := svc.CreateReportConfig(ctx, ReportConfigInput{
		Name:       "双周报测试",
		PeriodType: "custom",
		PeriodRule: &domain.ReportPeriodRule{Mode: "rolling_days", Days: 14},
	})
	if err != nil {
		t.Fatalf("CreateReportConfig: %v", err)
	}
	if created.PeriodRule == nil || created.PeriodRule.Mode != "rolling_days" || created.PeriodRule.Days != 14 {
		t.Fatalf("unexpected created PeriodRule: %+v", created.PeriodRule)
	}

	updated, err := svc.UpdateReportConfig(ctx, created.ID, ReportConfigInput{
		PeriodType: "custom",
		PeriodRule: &domain.ReportPeriodRule{Mode: "natural", Preset: "weekday_range", StartWeekday: 1, EndWeekday: 6},
	})
	if err != nil {
		t.Fatalf("UpdateReportConfig: %v", err)
	}
	if updated.PeriodRule == nil || updated.PeriodRule.Mode != "natural" || updated.PeriodRule.Preset != "weekday_range" || updated.PeriodRule.StartWeekday != 1 || updated.PeriodRule.EndWeekday != 6 {
		t.Fatalf("unexpected updated PeriodRule: %+v", updated.PeriodRule)
	}
}

func TestGenerateReportExcludesArchivedTaskRemoteLinksWithoutPeriodActivity(t *testing.T) {
	ctx := context.Background()
	svc := setupAutoLinkTestService(t)
	store, _, _ := svc.requireStore()

	conn, err := store.CreateConnection(ctx, domain.IntegrationConnection{
		ID:       "conn-test-1",
		Kind:     "issue_tracker",
		Driver:   "jira",
		Name:     "Test-Jira",
		BaseURL:  "http://jira.local",
		AuthType: "pat",
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}

	// Create an archived task with old remote link from last month
	oldTask, err := svc.CreateTask(ctx, CreateTaskInput{Title: "归档历史项目", Status: "done"})
	if err != nil {
		t.Fatalf("CreateTask old: %v", err)
	}
	archived := true
	if _, err := svc.UpdateTask(ctx, oldTask.ID, UpdateTaskInput{Archived: &archived}); err != nil {
		t.Fatalf("UpdateTask archive: %v", err)
	}
	oldTime := time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC)
	if _, err := store.UpsertRemoteLink(ctx, domain.RemoteLink{
		ID:           "rl-old-archived",
		TaskID:       oldTask.ID,
		ConnectionID: conn.ID,
		RemoteKind:   "issue",
		RemoteKey:    "OLD-99",
		Title:        "旧项目历史工单",
		RemoteState:  "待办",
		CreatedAt:    oldTime,
		SyncedAt:     oldTime,
	}); err != nil {
		t.Fatalf("UpsertRemoteLink old: %v", err)
	}

	// Create an active task with a commit inside this week
	curTask, err := svc.CreateTask(ctx, CreateTaskInput{Title: "当前进行中项目", Status: "in_progress"})
	if err != nil {
		t.Fatalf("CreateTask cur: %v", err)
	}
	if _, err := store.CreateCommitLink(ctx, domain.CommitLink{
		ID:          "cl-cur-1",
		TaskID:      curTask.ID,
		RepoName:    "repo-a",
		BranchName:  "feat/cur",
		SHA:         "1234567890abcdef",
		Title:       "feat: 本周新提交",
		Author:      "alice",
		CommittedAt: "2026-12-03T08:00:00Z",
		Source:      "gitlab_remote",
		CreatedAt:   time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("CreateCommitLink cur: %v", err)
	}
	if _, err := store.UpsertRemoteLink(ctx, domain.RemoteLink{
		ID:             "rl-cur-1",
		TaskID:         curTask.ID,
		ConnectionID:   conn.ID,
		RemoteKind:     "issue",
		RemoteKey:      "CUR-101",
		Title:          "本周活跃工单",
		RemoteState:    "解决中",
		CreatedAt:      oldTime,
		StateChangedAt: time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC),
		SyncedAt:       time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("UpsertRemoteLink cur: %v", err)
	}
	// Historical unchanged remote link on the same active task (only SyncedAt refreshed during period)
	if _, err := store.UpsertRemoteLink(ctx, domain.RemoteLink{
		ID:           "rl-cur-old-unchanged",
		TaskID:       curTask.ID,
		ConnectionID: conn.ID,
		RemoteKind:   "issue",
		RemoteKey:    "OLD-UNCHANGED-88",
		Title:        "上月已完成未变更历史工单",
		RemoteState:  "关闭",
		CreatedAt:    oldTime,
		SyncedAt:     time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("UpsertRemoteLink cur old unchanged: %v", err)
	}

	// Historical MR explicitly referenced in active task's in-period progress (!1952)
	if _, err := store.UpsertRemoteLink(ctx, domain.RemoteLink{
		ID:           "rl-cur-cross-ref",
		TaskID:       curTask.ID,
		ConnectionID: conn.ID,
		RemoteKind:   "merge_request",
		RemoteKey:    "team/web!1952",
		Title:        "fix: 跨期引用 MR",
		RemoteState:  "merged",
		CreatedAt:    oldTime,
		SyncedAt:     time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("UpsertRemoteLink cur cross-ref: %v", err)
	}
	if _, err := svc.AddProgress(ctx, curTask.ID, AddProgressInput{
		Title:      "更新 MR !1952 说明",
		Body:       "已完善 MR !1952 的修改说明并确认通过校验",
		OccurredOn: "2026-12-03",
		Source:     "mcp",
	}); err != nil {
		t.Fatalf("AddProgress cur: %v", err)
	}

	// Unarchived task touched during period (updated_at in range) but with ZERO progress/commits/remote changes
	idleTask, err := svc.CreateTask(ctx, CreateTaskInput{Title: "本周无进展仅触碰任务", Status: "in_review"})
	if err != nil {
		t.Fatalf("CreateTask idle: %v", err)
	}
	_, _ = store.UpsertRemoteLink(ctx, domain.RemoteLink{
		ID:           "rl-idle-old",
		TaskID:       idleTask.ID,
		ConnectionID: conn.ID,
		RemoteKind:   "merge_request",
		RemoteKey:    "repo/idle!12",
		Title:        "上月已合入 MR",
		RemoteState:  "merged",
		CreatedAt:    oldTime,
		SyncedAt:     time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC),
	})

	// Unarchived blocked task with ZERO activity this week -> must appear ONLY under 持续阻塞项, not inflate TasksCount
	if _, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:   "持续受阻项目",
		Status:  "blocked",
		Blocker: "外部测试环境停滞",
	}); err != nil {
		t.Fatalf("CreateTask blocked: %v", err)
	}

	snap, err := svc.GenerateReport(ctx, GenerateReportInput{
		PeriodStart: "2026-11-30",
		PeriodEnd:   "2026-12-05",
		Sources:     []string{"tasks", "commits", "remote_links"},
	})
	if err != nil {
		t.Fatalf("GenerateReport: %v", err)
	}
	if strings.Contains(snap.RenderedMD, "OLD-99") || strings.Contains(snap.RenderedMD, "归档历史项目") {
		t.Fatalf("archived inactive task remote link leaked into report: %s", snap.RenderedMD)
	}
	if strings.Contains(snap.RenderedMD, "OLD-UNCHANGED-88") {
		t.Fatalf("historical unchanged remote link on active task leaked into report: %s", snap.RenderedMD)
	}
	if strings.Contains(snap.RenderedMD, "本周无进展仅触碰任务") || strings.Contains(snap.RenderedMD, "repo/idle!12") {
		t.Fatalf("idle unarchived task without period activity leaked into report: %s", snap.RenderedMD)
	}
	if !strings.Contains(snap.RenderedMD, "CUR-101") {
		t.Fatalf("expected active period task remote link CUR-101 in report, got: %s", snap.RenderedMD)
	}
	if !strings.Contains(snap.RenderedMD, "team/web!1952") || !strings.Contains(snap.RenderedMD, "跨周期引用") {
		t.Fatalf("expected cross-period referenced MR team/web!1952 in report, got: %s", snap.RenderedMD)
	}
	if !strings.Contains(snap.RenderedMD, "持续阻塞项") || !strings.Contains(snap.RenderedMD, "外部测试环境停滞") {
		t.Fatalf("expected ongoing blocked task under 持续阻塞项, got: %s", snap.RenderedMD)
	}
	if snap.Evidence.TasksCount != 1 {
		t.Fatalf("expected only 1 active task counted in evidence, got %d", snap.Evidence.TasksCount)
	}
}

func TestStartAndCancelReportGenerationJob(t *testing.T) {
	ctx := context.Background()
	svc := setupAutoLinkTestService(t)

	// 1. Fast async job completes with all 5 stages and links to a persisted snapshot
	job, err := svc.StartReportGenerationJob(ctx, GenerateReportInput{
		Trigger:     "manual",
		PeriodStart: "2026-12-01",
		PeriodEnd:   "2026-12-05",
		Sources:     []string{"tasks"},
	})
	if err != nil {
		t.Fatalf("StartReportGenerationJob: %v", err)
	}
	if len(job.Steps) != 5 {
		t.Fatalf("expected 5 steps, got %d", len(job.Steps))
	}

	deadline := time.Now().Add(5 * time.Second)
	var finalJob domain.ReportGenerationJob
	for time.Now().Before(deadline) {
		cur, gerr := svc.GetReportJob(job.ID)
		if gerr != nil {
			t.Fatalf("GetReportJob: %v", gerr)
		}
		finalJob = cur
		if cur.Status != "running" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if finalJob.Status != "completed" || finalJob.SnapshotID == "" || finalJob.ProgressPct != 100 {
		t.Fatalf("expected completed job with snapshot, got %+v", finalJob)
	}

	// 2. Slow CLI LLM profile can be canceled mid-run without creating a bogus snapshot
	slowLLM, err := svc.CreateLLMProfile(ctx, LLMProfileInput{
		Name:            "Slow-CLI",
		Driver:          "cli_command",
		Model:           "slow-mock",
		CommandTemplate: "sh -c 'sleep 10'",
	})
	if err != nil {
		t.Fatalf("CreateLLMProfile slow: %v", err)
	}
	snapsBefore, _ := svc.ListReportSnapshots(ctx, "", 50)

	slowJob, err := svc.StartReportGenerationJob(ctx, GenerateReportInput{
		Trigger:      "cron",
		PeriodStart:  "2026-12-01",
		PeriodEnd:    "2026-12-05",
		Sources:      []string{"tasks"},
		LLMProfileID: slowLLM.ID,
	})
	if err != nil {
		t.Fatalf("StartReportGenerationJob slow: %v", err)
	}
	// Wait briefly for it to reach synthesize stage
	synthDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(synthDeadline) {
		cur, _ := svc.GetReportJob(slowJob.ID)
		if cur.CurrentStage == "synthesize" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	canceled, err := svc.CancelReportJob(slowJob.ID)
	if err != nil {
		t.Fatalf("CancelReportJob: %v", err)
	}
	if canceled.Status != "canceled" || canceled.Trigger != "cron" {
		t.Fatalf("expected canceled cron job, got %+v", canceled)
	}
	time.Sleep(150 * time.Millisecond)
	snapsAfter, _ := svc.ListReportSnapshots(ctx, "", 50)
	if len(snapsAfter) != len(snapsBefore) {
		t.Fatalf("canceled report job should not persist a snapshot: before=%d after=%d", len(snapsBefore), len(snapsAfter))
	}
}

func TestGenerateReportExtractsMultiDayHighlightsFromLongRunningThread(t *testing.T) {
	ctx := context.Background()
	svc := setupAutoLinkTestService(t)
	store, _, err := svc.requireStore()
	if err != nil {
		t.Fatalf("requireStore: %v", err)
	}

	task, err := svc.CreateTask(ctx, CreateTaskInput{Title: "长期主线任务", Status: "in_progress"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	// Long-running thread started Dec 1 and updated Dec 14 (outside report period 12-07..12-12),
	// with substantive assistant conclusions across Dec 10 and Dec 11 inside the report period.
	d10 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.Local)
	d11 := time.Date(2026, 12, 11, 16, 0, 0, 0, time.Local)
	d14 := time.Date(2026, 12, 14, 9, 0, 0, 0, time.Local)
	if err := store.UpsertWorkstation(ctx, domain.WorkstationNode{
		ID:        "ws-local",
		Name:      "Local",
		CreatedAt: d10,
	}); err != nil {
		t.Fatalf("UpsertWorkstation: %v", err)
	}
	th, _, _, err := store.UpsertAgentThreadWithEvidence(ctx, domain.AgentThread{
		ID:            "th-long-1",
		WorkstationID: "ws-local",
		Source:        "antigravity",
		ExternalID:    "ext-long-1",
		Title:         "长期研发主线会话",
		Summary:       "旧摘要仅包含最初开题说明",
		MessageCount:  6,
		StartedAt:     time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local),
		UpdatedAt:     d14,
		SyncedAt:      d14,
	}, nil, []domain.AgentMessage{
		{ID: "m1", ThreadID: "th-long-1", Seq: 1, Role: "assistant", Content: "2026-12-10 完成第1批夜间回归复测并完成环境资源全量清理，全部用例通过验证。", OccurredAt: d10},
		{ID: "m2", ThreadID: "th-long-1", Seq: 2, Role: "assistant", Content: "2026-12-11 新增 99 条双存储正式测试用例并修复 5 项联调代码缺陷，完成镜像滚动更新。", OccurredAt: d11},
		{ID: "m3", ThreadID: "th-long-1", Seq: 3, Role: "assistant", Content: "2026-12-14 下周一新需求评审启动，尚未进入本周期范围。", OccurredAt: d14},
	})
	if err != nil {
		t.Fatalf("UpsertAgentThreadWithEvidence: %v", err)
	}
	if err := svc.LinkTaskAgentThread(ctx, task.ID, th.ID); err != nil {
		t.Fatalf("LinkTaskAgentThread: %v", err)
	}

	// Unlinked noise thread inside period must be ignored when task-linked threads exist
	if _, _, _, err := store.UpsertAgentThreadWithEvidence(ctx, domain.AgentThread{
		ID:            "th-noise-1",
		WorkstationID: "ws-local",
		Source:        "codex",
		ExternalID:    "ext-noise-1",
		Title:         "个人杂项提问",
		Summary:       "与工程交付无关的个人问题",
		MessageCount:  2,
		StartedAt:     d11,
		UpdatedAt:     d11,
		SyncedAt:      d11,
	}, nil, []domain.AgentMessage{
		{ID: "mn1", ThreadID: "th-noise-1", Seq: 1, Role: "assistant", Content: "与项目完全无关的回答内容占位文本。", OccurredAt: d11},
	}); err != nil {
		t.Fatalf("UpsertAgentThreadWithEvidence noise: %v", err)
	}

	snap, err := svc.GenerateReport(ctx, GenerateReportInput{
		PeriodStart: "2026-12-07",
		PeriodEnd:   "2026-12-12",
		Sources:     []string{"tasks", "agent_threads"},
	})
	if err != nil {
		t.Fatalf("GenerateReport: %v", err)
	}
	if !strings.Contains(snap.RenderedMD, "完成第1批夜间回归复测") || !strings.Contains(snap.RenderedMD, "新增 99 条双存储正式测试用例") {
		t.Fatalf("expected multi-day highlights from 12-10 and 12-11 in report, got:\n%s", snap.RenderedMD)
	}
	if strings.Contains(snap.RenderedMD, "下周一新需求评审启动") {
		t.Fatalf("out-of-period 12-14 message leaked into 12-07..12-12 report:\n%s", snap.RenderedMD)
	}
	if strings.Contains(snap.RenderedMD, "个人杂项提问") {
		t.Fatalf("unlinked noise thread leaked into report:\n%s", snap.RenderedMD)
	}
}

func TestReportExcludeFilterLiveSnapshotAndFactCheckCorpus(t *testing.T) {
	ctx := context.Background()
	svc := setupAutoLinkTestService(t)
	store, _, err := svc.requireStore()
	if err != nil {
		t.Fatal(err)
	}

	// Task 1: kept product task with LiveSnapshot and progress containing non-Jira IDs & deploy SHA
	prodTask, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:  "产品适配任务",
		Status: "in_progress",
		Tags:   []string{"product"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveTaskLiveSnapshot(ctx, prodTask.ID, domain.TaskLiveSnapshot{
		Summary:        "已完成全部验证",
		CompletedItems: []string{"合入最终修复提交", "完成 TC-005875 与 E2E-3 验证"},
		PendingItems:   []string{},
		Blockers:       []string{},
		NextActions:    []string{"等待发布"},
		UpdatedAt:      "2026-12-18T10:00:00Z",
	}, "等待发布", "", "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddProgress(ctx, prodTask.ID, AddProgressInput{
		OccurredOn: "2026-12-16",
		Title:      "实测进展",
		Body:       "在测试环境部署镜像 `020de526d` 完成验证，TC-005875 与 E2E-3 均已核实。",
		Source:     "manual",
	}); err != nil {
		t.Fatal(err)
	}

	// Task 2: excluded by explicit task ID (internal tooling)
	toolTask, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:  "个人内部工具维护",
		Status: "in_progress",
		Tags:   []string{"tooling"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddProgress(ctx, toolTask.ID, AddProgressInput{
		OccurredOn: "2026-12-16",
		Title:      "修复内部工具",
		Body:       "修复内部看板样式与同步脚本。",
		Source:     "manual",
	}); err != nil {
		t.Fatal(err)
	}

	// Task 3: excluded by tag
	researchTask, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:  "私人技术调研",
		Status: "in_progress",
		Tags:   []string{"personal-research"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddProgress(ctx, researchTask.ID, AddProgressInput{
		OccurredOn: "2026-12-16",
		Title:      "调研笔记",
		Body:       "阅读开源论文。",
		Source:     "manual",
	}); err != nil {
		t.Fatal(err)
	}

	cfg, err := svc.CreateReportConfig(ctx, ReportConfigInput{
		Name:           "对外周报",
		PeriodType:     "weekly",
		Sources:        []string{"tasks", "commits", "remote_links"},
		ExcludeTaskIDs: []string{toolTask.ID},
		ExcludeTags:    []string{"personal-research"},
	})
	if err != nil {
		t.Fatalf("CreateReportConfig: %v", err)
	}
	if len(cfg.ExcludeTaskIDs) != 1 || cfg.ExcludeTaskIDs[0] != toolTask.ID || len(cfg.ExcludeTags) != 1 {
		t.Fatalf("expected exclude filters persisted, got %+v", cfg)
	}

	snap, err := svc.GenerateReport(ctx, GenerateReportInput{
		ConfigID:    cfg.ID,
		PeriodStart: "2026-12-14",
		PeriodEnd:   "2026-12-19",
	})
	if err != nil {
		t.Fatalf("GenerateReport: %v", err)
	}
	if !strings.Contains(snap.RenderedMD, "产品适配任务") || !strings.Contains(snap.RenderedMD, "当前最新全景态") {
		t.Fatalf("expected product task and live snapshot in report, got:\n%s", snap.RenderedMD)
	}
	if strings.Contains(snap.RenderedMD, "个人内部工具维护") || strings.Contains(snap.RenderedMD, "私人技术调研") {
		t.Fatalf("excluded tasks leaked into report:\n%s", snap.RenderedMD)
	}
	if !snap.FactCheck.Passed || len(snap.FactCheck.Warnings) != 0 {
		t.Fatalf("expected zero false-positive warnings for evidence-backed TC-005875/E2E-3/020de526d, got %+v", snap.FactCheck)
	}

	// Verify truly hallucinated IDs still fail fact check
	badCheck := verifyReportFacts("修复了 FAKE-9999 并合入 `deadbeef1`。", snap.Evidence, snap.RenderedMD)
	if badCheck.Passed || len(badCheck.Warnings) != 2 {
		t.Fatalf("expected 2 warnings for hallucinated IDs, got %+v", badCheck)
	}
}

func TestReportFactCheckBlocksAutoDispatchAndManualApproveLoop(t *testing.T) {
	ctx := context.Background()
	svc := setupAutoLinkTestService(t)
	store, _, err := svc.requireStore()
	if err != nil {
		t.Fatal(err)
	}

	// Register a mock report bot so outbox enqueueing is observable
	bot, err := store.CreateBotInstance(ctx, domain.BotInstance{
		Name:    "MockReportBot",
		Driver:  "wecom_webhook",
		Roles:   []string{"report"},
		Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = bot

	// Seed a real task and a custom template that introduces a fabricated issue ID
	task, err := svc.CreateTask(ctx, CreateTaskInput{Title: "核心功能交付", Status: "in_progress"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddProgress(ctx, task.ID, AddProgressInput{
		OccurredOn: "2026-12-18",
		Title:      "完成研发",
		Body:       "完成 REAL-101 修复并通过验证。",
		Source:     "manual",
	}); err != nil {
		t.Fatal(err)
	}

	verifyOn := true
	cfg, err := svc.CreateReportConfig(ctx, ReportConfigInput{
		Name:        "自动推送周报",
		PeriodType:  "weekly",
		Sources:     []string{"tasks"},
		Template:    "周报正文：完成了 REAL-101 与编造工单 HALLUC-999。\n{{tasks}}",
		VerifyFacts: &verifyOn,
		BotRole:     "report",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Auto-dispatch on cron must be BLOCKED when fact-check fails; only a block-alert goes to outbox
	snap, err := svc.GenerateReport(ctx, GenerateReportInput{
		ConfigID:    cfg.ID,
		Trigger:     "cron",
		PeriodStart: "2026-12-14",
		PeriodEnd:   "2026-12-19",
	})
	if err != nil {
		t.Fatalf("GenerateReport: %v", err)
	}
	if snap.FactCheck.Passed || !snap.FactCheck.DispatchBlocked || len(snap.FactCheck.Warnings) == 0 {
		t.Fatalf("expected failed fact check with dispatch_blocked=true, got %+v", snap.FactCheck)
	}
	outbox, err := store.ListOutboxMessages(ctx, "", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(outbox) != 1 || !strings.HasPrefix(outbox[0].DedupeKey, "report_blocked:") || strings.Contains(outbox[0].ContentMD, "周报正文：") {
		t.Fatalf("expected only blocked alert (not unverified report body) in outbox, got %+v", outbox)
	}

	// 2. Human edits the markdown to fix HALLUC-999 -> auto re-verification passes and clears block
	fixedMD := "周报正文：完成了 REAL-101 研发与验证。"
	editedSnap, _, err := svc.UpdateReportSnapshot(ctx, snap.ID, UpdateReportSnapshotInput{
		RenderedMD: &fixedMD,
	})
	if err != nil {
		t.Fatalf("UpdateReportSnapshot edit: %v", err)
	}
	if !editedSnap.FactCheck.Passed || editedSnap.FactCheck.DispatchBlocked || len(editedSnap.FactCheck.Warnings) != 0 {
		t.Fatalf("expected re-verification to pass after removing hallucinated ID, got %+v", editedSnap.FactCheck)
	}

	// 3. Generate a second blocked snapshot on cron and test manual approve + immediate dispatch
	snap2, err := svc.GenerateReport(ctx, GenerateReportInput{
		ConfigID:    cfg.ID,
		Trigger:     "cron",
		PeriodStart: "2026-12-14",
		PeriodEnd:   "2026-12-19",
	})
	if err != nil {
		t.Fatal(err)
	}
	approve := true
	approvedSnap, msgs, err := svc.UpdateReportSnapshot(ctx, snap2.ID, UpdateReportSnapshotInput{
		ApproveFactCheck:     &approve,
		DispatchAfterApprove: true,
	})
	if err != nil {
		t.Fatalf("UpdateReportSnapshot manual approve: %v", err)
	}
	if !approvedSnap.FactCheck.Passed || !approvedSnap.FactCheck.ManuallyApproved || approvedSnap.FactCheck.DispatchBlocked {
		t.Fatalf("expected manually_approved=true and dispatch_blocked=false, got %+v", approvedSnap.FactCheck)
	}
	if len(msgs) != 1 || !strings.Contains(msgs[0].ContentMD, "周报正文：") {
		t.Fatalf("expected approved report body dispatched to bot, got %+v", msgs)
	}
}

func TestReportSubscriptionCronOnlyAndManualArchiveOnly(t *testing.T) {
	ctx := context.Background()
	svc := setupAutoLinkTestService(t)
	store, _, err := svc.requireStore()
	if err != nil {
		t.Fatal(err)
	}

	bot, err := store.CreateBotInstance(ctx, domain.BotInstance{
		Name:    "订阅机器人",
		Driver:  "generic_webhook",
		Roles:   []string{"report"},
		Options: map[string]string{"webhook_url": "http://127.0.0.1:1/unreachable"},
		Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	task, err := svc.CreateTask(ctx, CreateTaskInput{Title: "模块 A", Status: "in_progress"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddProgress(ctx, task.ID, AddProgressInput{
		OccurredOn: "2026-12-18",
		Title:      "修复完成",
		Body:       "完成 REAL-202 验证。",
		Source:     "manual",
	}); err != nil {
		t.Fatal(err)
	}

	verifyOn := true
	cfg, err := svc.CreateReportConfig(ctx, ReportConfigInput{
		Name:        "晚间小结模板",
		PeriodType:  "daily",
		Sources:     []string{"tasks"},
		Template:    "小结：已完成 REAL-202。\n{{tasks}}",
		VerifyFacts: &verifyOn,
		CronExpr:    "30 23 * * 1-5",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Create report subscription route (even if caller passes cron_expr, it must be stripped).
	subRoute, err := svc.CreateBotRoute(ctx, BotRouteInput{
		Name:      "订阅晚间小结",
		BotID:     bot.ID,
		Role:      "report",
		EventKind: "report",
		CronExpr:  "0 23 * * *",
		Filter:    map[string]string{"report_config_ids": cfg.ID},
	})
	if err != nil {
		t.Fatalf("CreateBotRoute: %v", err)
	}
	if subRoute.CronExpr != "" {
		t.Fatalf("expected report subscription route cron_expr to be cleared, got %q", subRoute.CronExpr)
	}

	// 1. Manual generation must ONLY archive without dispatching to subscribed bot.
	if _, err := svc.GenerateReport(ctx, GenerateReportInput{
		ConfigID:    cfg.ID,
		Trigger:     "manual",
		PeriodStart: "2026-12-18",
		PeriodEnd:   "2026-12-18",
	}); err != nil {
		t.Fatalf("manual GenerateReport: %v", err)
	}
	outbox, _ := store.ListOutboxMessages(ctx, "", 20)
	if len(outbox) != 0 {
		t.Fatalf("expected manual report generation not to auto-dispatch, got %d outbox msgs", len(outbox))
	}

	// 2. Cron generation must auto-dispatch to subscribed bot when fact check passes.
	if _, err := svc.GenerateReport(ctx, GenerateReportInput{
		ConfigID:    cfg.ID,
		Trigger:     "cron",
		PeriodStart: "2026-12-18",
		PeriodEnd:   "2026-12-18",
	}); err != nil {
		t.Fatalf("cron GenerateReport: %v", err)
	}
	outbox, _ = store.ListOutboxMessages(ctx, "", 20)
	if len(outbox) != 1 || outbox[0].BotID != bot.ID || !strings.Contains(outbox[0].ContentMD, "REAL-202") {
		t.Fatalf("expected 1 subscribed outbox message for cron report, got %+v", outbox)
	}
}

func TestInspectionAndTaskAlertCustomTemplateAndSilentWhenEmpty(t *testing.T) {
	ctx := context.Background()
	svc := setupAutoLinkTestService(t)
	store, _, err := svc.requireStore()
	if err != nil {
		t.Fatal(err)
	}

	bot, err := store.CreateBotInstance(ctx, domain.BotInstance{
		Name:    "巡检机器人",
		Driver:  "generic_webhook",
		Roles:   []string{"inspection"},
		Options: map[string]string{"webhook_url": "http://127.0.0.1:1/unreachable"},
		Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Empty state: silent_when_empty=true should suppress cron-triggered alert.
	alertRoute, err := svc.CreateBotRoute(ctx, BotRouteInput{
		Name:      "阻塞告警",
		BotID:     bot.ID,
		Role:      "inspection",
		EventKind: "task_alert",
		CronExpr:  "0 * * * *",
		Filter: map[string]string{
			"silent_when_empty": "true",
			"template":          "【自定义告警】数量={{count}}\n{{blocked_tasks}}",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	queued, err := svc.TriggerBotRoute(ctx, alertRoute.ID, "2026-12-21T10:00")
	if err != nil {
		t.Fatalf("TriggerBotRoute silent empty: %v", err)
	}
	if len(queued) != 0 {
		t.Fatalf("expected silent_when_empty to suppress cron alert when no blocked tasks, got %+v", queued)
	}

	// Add a blocked task and verify custom templates for both task_alert and inspection.
	if _, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:           "镜像打包任务",
		Status:          "blocked",
		Blocker:         "等待基线合入",
		ResumeCondition: "MR 合并完成",
	}); err != nil {
		t.Fatal(err)
	}

	queued, err = svc.TriggerBotRoute(ctx, alertRoute.ID, "2026-12-21T11:00")
	if err != nil {
		t.Fatalf("TriggerBotRoute blocked custom template: %v", err)
	}
	if len(queued) != 1 || !strings.Contains(queued[0].ContentMD, "【自定义告警】数量=1") || !strings.Contains(queued[0].ContentMD, "镜像打包任务") {
		t.Fatalf("expected custom task_alert template output, got %+v", queued)
	}

	inspRoute, err := svc.CreateBotRoute(ctx, BotRouteInput{
		Name:      "自定义巡检",
		BotID:     bot.ID,
		Role:      "inspection",
		EventKind: "inspection",
		CronExpr:  "0 */2 * * *",
		Filter: map[string]string{
			"include_tasks":  "true",
			"include_issues": "false",
			"include_mrs":    "false",
			"template":       "【定制巡检】阻塞={{blocked_count}}\n{{blocked_tasks}}",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	inspMsgs, err := svc.TriggerBotRoute(ctx, inspRoute.ID, "2026-12-21T12:00")
	if err != nil {
		t.Fatalf("TriggerBotRoute inspection custom template: %v", err)
	}
	if len(inspMsgs) != 1 || !strings.Contains(inspMsgs[0].ContentMD, "【定制巡检】阻塞=1") || !strings.Contains(inspMsgs[0].ContentMD, "等待基线合入") {
		t.Fatalf("expected custom inspection template output, got %+v", inspMsgs)
	}
	_ = store
}
