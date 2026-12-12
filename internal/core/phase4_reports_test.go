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
