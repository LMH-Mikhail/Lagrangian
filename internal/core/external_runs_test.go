package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

func TestExternalRunsSyncLinkDigestAndReport(t *testing.T) {
	svc := setupAutoLinkTestService(t)
	ctx := context.Background()

	taskA, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:    "Storage Engine Verification",
		Priority: "high",
	})
	if err != nil {
		t.Fatalf("CreateTask A: %v", err)
	}
	taskB, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:    "Frontend Navigation Cleanup",
		Priority: "medium",
	})
	if err != nil {
		t.Fatalf("CreateTask B: %v", err)
	}

	now := time.Now().UTC()
	today := now.In(time.Local).Format("2006-01-02")
	started := now.Add(-25 * time.Minute).Format(time.RFC3339)
	completed := now.Add(-5 * time.Minute).Format(time.RFC3339)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-1", "name": "Tester"})
		case "/api/workspaces":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": "ws-1", "name": "Platform", "slug": "platform", "issue_prefix": "PLAT"},
			})
		case "/api/agents":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": "ag-1", "name": "auto-verifier"},
			})
		case "/api/projects":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"projects": []map[string]any{{"id": "p-1", "name": "Storage Engine"}},
			})
		case "/api/issues":
			if r.URL.Query().Get("creator_id") == "u-1" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"issues": []map[string]any{
						{
							"id":         "i-1",
							"identifier": "PLAT-401",
							"title":      "Storage Engine Verification batch 1",
							"status":     "in_review",
							"project_id": "p-1",
							"creator_id": "u-1",
							"updated_at": completed,
						},
						{
							"id":         "i-2",
							"identifier": "PLAT-402",
							"title":      "Standalone nightly smoke probe",
							"status":     "done",
							"creator_id": "u-1",
							"updated_at": completed,
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"issues": []any{}})
		case "/api/issues/i-1/task-runs":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":           "r-1",
					"issue_id":     "i-1",
					"agent_id":     "ag-1",
					"status":       "completed",
					"started_at":   started,
					"completed_at": completed,
					"result":       map[string]any{"output": "12/12 checks passed cleanly."},
				},
			})
		case "/api/issues/i-2/task-runs":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":           "r-2",
					"issue_id":     "i-2",
					"agent_id":     "ag-1",
					"status":       "completed",
					"started_at":   started,
					"completed_at": completed,
					"result":       map[string]any{"output": "Smoke probe green."},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	conn, err := svc.CreateConnection(ctx, CreateConnectionInput{
		Kind:     "agent_orchestrator",
		Driver:   "multica",
		Name:     "Team Multica",
		BaseURL:  srv.URL,
		AuthType: "pat",
		Secret:   "dummy-pat",
		Options: map[string]string{
			"app_url":            "http://app.example.test:3000",
			"sync_created_by_me": "true",
			"sync_window_days":   "14",
		},
	})
	if err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}

	syncRes, err := svc.SyncExternalRuns(ctx, conn.ID)
	if err != nil {
		t.Fatalf("SyncExternalRuns: %v", err)
	}
	if syncRes.Fetched != 2 || syncRes.Upserted != 2 {
		t.Fatalf("unexpected sync result: %+v", syncRes)
	}

	runs, err := svc.ListExternalRuns(ctx, storage.ExternalRunFilter{Limit: 20})
	if err != nil || len(runs) != 2 {
		t.Fatalf("ListExternalRuns: len=%d err=%v", len(runs), err)
	}

	var run1, run2 string
	for _, r := range runs {
		switch r.ExternalKey {
		case "PLAT-401":
			run1 = r.ID
			if r.TaskID != taskA.ID || r.LinkSource != "auto" {
				t.Fatalf("expected PLAT-401 auto-linked to taskA, got task=%q source=%q", r.TaskID, r.LinkSource)
			}
		case "PLAT-402":
			run2 = r.ID
			if r.TaskID != "" {
				t.Fatalf("expected PLAT-402 unlinked, got task=%q", r.TaskID)
			}
		}
	}
	if run1 == "" || run2 == "" {
		t.Fatalf("missing expected runs: %+v", runs)
	}

	// Manually re-link PLAT-401 to taskB and verify subsequent sync preserves manual override.
	if _, err := svc.LinkExternalRunTask(ctx, run1, taskB.ID); err != nil {
		t.Fatalf("LinkExternalRunTask: %v", err)
	}
	secondRes, err := svc.SyncExternalRuns(ctx, conn.ID)
	if err != nil {
		t.Fatalf("second SyncExternalRuns: %v", err)
	}
	if secondRes.Fetched != 2 || secondRes.Upserted != 0 {
		t.Fatalf("expected unchanged second sync to skip DB writes (fetched=2, upserted=0), got %+v", secondRes)
	}
	runsAfter, _ := svc.ListExternalRuns(ctx, storage.ExternalRunFilter{Limit: 20})
	for _, r := range runsAfter {
		if r.ExternalKey == "PLAT-401" && (r.TaskID != taskB.ID || r.LinkSource != "manual") {
			t.Fatalf("expected manual link preserved after re-sync, got task=%q source=%q", r.TaskID, r.LinkSource)
		}
	}

	// Verify progress_digest recognizes linked external run without spamming task_progress.
	detailB, err := svc.GetTaskDetail(ctx, taskB.ID)
	if err != nil {
		t.Fatalf("GetTaskDetail: %v", err)
	}
	if len(detailB.Progress) != 0 {
		t.Fatalf("expected zero raw task_progress spam from external sync, got %d", len(detailB.Progress))
	}
	store, _, _ := svc.requireStore()
	bundle := svc.collectTaskActivity(ctx, store, detailB, today, false)
	if len(bundle.ExternalRuns) != 1 || bundle.ExternalRuns[0].ExternalKey != "PLAT-401" {
		t.Fatalf("expected PLAT-401 in taskB digest activity bundle, got %+v", bundle.ExternalRuns)
	}

	// Verify report generation includes both linked (PLAT-401) and unlinked (PLAT-402) external runs and passes fact-check.
	verifyFacts := true
	snap, err := svc.GenerateReport(ctx, GenerateReportInput{
		Title:       "Daily Verification Report",
		PeriodStart: today,
		PeriodEnd:   today,
		Sources:     []string{"tasks", "commits", "remote_links", "agent_threads"},
		VerifyFacts: &verifyFacts,
	})
	if err != nil {
		t.Fatalf("GenerateReport: %v", err)
	}
	if !strings.Contains(snap.RenderedMD, "PLAT-401") || !strings.Contains(snap.RenderedMD, "PLAT-402") {
		t.Fatalf("expected report to contain PLAT-401 and PLAT-402, got:\n%s", snap.RenderedMD)
	}
	if !snap.FactCheck.Passed {
		t.Fatalf("expected report fact check to pass for external run keys, warnings=%v", snap.FactCheck.Warnings)
	}
}

func TestExtractMatchTokensSplitsAlphaVersionPrefix(t *testing.T) {
	toks := extractMatchTokens("Alpha4.4.0日志中心适配")
	if !toks["alpha"] || !toks["日志"] || !toks["中心"] {
		t.Fatalf("expected split prefix and CJK tokens, got %+v", toks)
	}
}

func TestResolveAutoLinkedTaskRejectsCrossProductScope(t *testing.T) {
	svc := setupAutoLinkTestService(t)
	ctx := context.Background()
	store, _, _ := svc.requireStore()

	alphaTask, err := svc.CreateTask(ctx, CreateTaskInput{Title: "Alpha4.2.0健康体检缺陷修复", Status: "in_progress"})
	if err != nil {
		t.Fatalf("create alpha task: %v", err)
	}
	betaTask, err := svc.CreateTask(ctx, CreateTaskInput{Title: "Beta4.1.0健康巡检适配", Status: "in_progress"})
	if err != nil {
		t.Fatalf("create beta task: %v", err)
	}
	tasks := []domain.Task{alphaTask, betaTask}

	// Record explicitly belongs to Beta 4.1.0 and uses "健康体检" which overlaps Alpha's title more than Beta's.
	// Scope conflict guard must reject Alpha and match Beta instead.
	tid, src := resolveAutoLinkedTask(ctx, store, tasks, components.ExternalRunRecord{
		ExternalKey: "TASK-501",
		Title:       "Beta 4.1.0 健康体检冒烟 | 失败与阻塞用例复测",
		ProjectName: "platform",
	})
	if tid != betaTask.ID || src != "auto" {
		t.Fatalf("expected Beta task %s, got task=%q src=%q (alpha=%s)", betaTask.ID, tid, src, alphaTask.ID)
	}

	// Version mismatch under same product prefix should not cross-link.
	tid2, _ := resolveAutoLinkedTask(ctx, store, []domain.Task{alphaTask}, components.ExternalRunRecord{
		ExternalKey: "TASK-502",
		Title:       "Alpha 5.0.0 健康体检缺陷修复",
		ProjectName: "platform",
	})
	if tid2 != "" {
		t.Fatalf("expected version-mismatched run to remain unlinked, got %q", tid2)
	}
}


func TestExternalRunFeedbackNotifyAndBotReply(t *testing.T) {
	svc := setupAutoLinkTestService(t)
	ctx := context.Background()
	store, _, _ := svc.requireStore()

	now := time.Now().UTC()
	freshTS := now.Add(-10 * time.Minute).Format(time.RFC3339)
	oldTS := now.Add(-12 * time.Hour).Format(time.RFC3339)

	var (
		issueStatus  = "blocked"
		actionOrder  []string
		postedBody   string
		putStatus    string
		commentCount int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-1", "name": "Owner"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/workspaces":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": "ws-1", "name": "cloud", "slug": "cloud", "issue_prefix": "PLAT"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/agents":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": "ag-1", "name": "auto-test"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": "pr-1", "name": "Demo"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/issues":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":               "iss-fresh",
					"workspace_id":     "ws-1",
					"identifier":       "PLAT-501",
					"title":            "Fresh blocked smoke run",
					"status":           issueStatus,
					"project_id":       "pr-1",
					"assignee_type":    "agent",
					"assignee_id":      "ag-1",
					"updated_at":       freshTS,
					"last_activity_at": freshTS,
				},
				{
					"id":               "iss-old",
					"workspace_id":     "ws-1",
					"identifier":       "PLAT-400",
					"title":            "Historical blocked run",
					"status":           "blocked",
					"project_id":       "pr-1",
					"assignee_type":    "agent",
					"assignee_id":      "ag-1",
					"updated_at":       oldTS,
					"last_activity_at": oldTS,
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/issues/iss-fresh/task-runs":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":           "run-fresh-1",
					"issue_id":     "iss-fresh",
					"agent_id":     "ag-1",
					"status":       "completed",
					"started_at":   freshTS,
					"completed_at": freshTS,
					"result":       map[string]any{"summary": "需要确认是否覆盖测试环境配置"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/issues/iss-old/task-runs":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":           "run-old-1",
					"issue_id":     "iss-old",
					"agent_id":     "ag-1",
					"status":       "completed",
					"started_at":   oldTS,
					"completed_at": oldTS,
					"result":       map[string]any{"summary": "旧历史阻塞，不应刷屏"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/issues/iss-fresh":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            "iss-fresh",
				"workspace_id":  "ws-1",
				"identifier":    "PLAT-501",
				"title":         "Fresh blocked smoke run",
				"status":        issueStatus,
				"assignee_type": "agent",
				"assignee_id":   "ag-1",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/issues/iss-fresh/comments":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			postedBody, _ = body["content"].(string)
			commentCount++
			actionOrder = append(actionOrder, "post_comment")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "cm-900",
				"content": postedBody,
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/issues/iss-fresh":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			putStatus, _ = body["status"].(string)
			issueStatus = putStatus
			actionOrder = append(actionOrder, "put_status")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     "iss-fresh",
				"status": issueStatus,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Seed an enabled bot so enqueueRunnerBotMessage writes to outbox
	enabledTrue := true
	bot, err := svc.CreateBotInstance(ctx, BotInstanceInput{
		Name:    "TestFeedbackBot",
		Driver:  "generic_webhook",
		Roles:   []string{"report", "task_entry", "all"},
		Enabled: &enabledTrue,
		Options: map[string]string{},
	})
	if err != nil {
		t.Fatalf("CreateBotInstance: %v", err)
	}

	if err := svc.secretStore.Set("conn_mc_fb", "mc-tok"); err != nil {
		t.Fatal(err)
	}
	conn, err := store.CreateConnection(ctx, domain.IntegrationConnection{
		ID:        "conn-mc-fb",
		Kind:      "agent_orchestrator",
		Driver:    "multica",
		Name:      "MockMultica",
		BaseURL:   srv.URL,
		AuthType:  "pat",
		SecretRef: "conn_mc_fb",
		Enabled:   true,
	})
	if err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}

	// 1) SyncExternalRuns notifies ONLY the fresh blocked run (PLAT-501), NOT historical PLAT-400
	if _, err := svc.SyncExternalRuns(ctx, conn.ID); err != nil {
		t.Fatalf("SyncExternalRuns: %v", err)
	}
	outbox, err := store.ListOutboxMessages(ctx, "", 20)
	if err != nil {
		t.Fatalf("ListOutboxMessages: %v", err)
	}
	fbCount := 0
	for _, m := range outbox {
		if strings.Contains(m.Title, "PLAT-400") {
			t.Fatalf("historical blocked run PLAT-400 must not trigger bot notification: %+v", m)
		}
		if strings.Contains(m.Title, "PLAT-501") && strings.Contains(m.ContentMD, "回复 PLAT-501") {
			fbCount++
		}
	}
	if fbCount != 1 {
		t.Fatalf("expected exactly 1 feedback notification for PLAT-501, got %d (outbox=%+v)", fbCount, outbox)
	}

	// 2) Re-syncing unchanged must not duplicate outbox notification
	if _, err := svc.SyncExternalRuns(ctx, conn.ID); err != nil {
		t.Fatalf("second SyncExternalRuns: %v", err)
	}
	outbox2, _ := store.ListOutboxMessages(ctx, "", 20)
	if len(outbox2) != len(outbox) {
		t.Fatalf("expected deduplicated outbox count %d, got %d", len(outbox), len(outbox2))
	}

	// 3) Quick-reply via bot posts comment with [@auto-test](mention://agent/ag-1) BEFORE PUT status=todo
	cmdRes, err := svc.HandleBotInbound(ctx, bot.ID, "user-1", "回复 PLAT-501：使用标准命令重跑")
	if err != nil || !cmdRes.Handled || cmdRes.Intent != "reply_external_run" {
		t.Fatalf("expected quick reply handled, got res=%+v err=%v", cmdRes, err)
	}
	if !strings.Contains(postedBody, "[@auto-test](mention://agent/ag-1)") || !strings.Contains(postedBody, "使用标准命令重跑") {
		t.Fatalf("unexpected posted comment content: %q", postedBody)
	}
	if putStatus != "todo" {
		t.Fatalf("expected blocked issue status unblocked to todo, got %q", putStatus)
	}
	if len(actionOrder) != 2 || actionOrder[0] != "post_comment" || actionOrder[1] != "put_status" {
		t.Fatalf("expected comment posted BEFORE status update, got %v", actionOrder)
	}

	// 4) comment-only reply ("仅留言") must NOT mention agent or change status
	actionOrder = nil
	postedBody = ""
	putStatus = ""
	issueStatus = "blocked"
	cmdRes2, err := svc.HandleBotInbound(ctx, bot.ID, "user-1", "回复 PLAT-501：仅留言，先记一下原因")
	if err != nil || !cmdRes2.Handled {
		t.Fatalf("expected comment-only quick reply handled, got res=%+v err=%v", cmdRes2, err)
	}
	if strings.Contains(postedBody, "mention://agent/") || putStatus != "" {
		t.Fatalf("comment-only reply must not mention agent or alter status: body=%q putStatus=%q", postedBody, putStatus)
	}
	if commentCount != 2 {
		t.Fatalf("expected 2 total comments posted, got %d", commentCount)
	}
}

func TestIsPredominantlyEnglishAndLocalizeFeedback(t *testing.T) {
	if !isPredominantlyEnglish("I have initialized the test run and captured the read-only cluster baseline. Waiting for completion.") {
		t.Fatalf("expected English text detected")
	}
	if isPredominantlyEnglish("CLOUD-4113 复测完成，TC-005875 通过，等待人工验收确认。") {
		t.Fatalf("expected Chinese text with IDs NOT detected as predominantly English")
	}

	svc := setupPhase1BotTestService(t)
	ctx := context.Background()
	llmCalls := 0
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		llmCalls++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{
					"role":    "assistant",
					"content": "TC-005875 复测已完成，只读用户权限校验与日志包下载均正常，待人工验收。",
				},
			}},
		})
	}))
	defer llmSrv.Close()

	enabled := true
	prof, err := svc.CreateLLMProfile(ctx, LLMProfileInput{
		Name: "MockBotLLM", Driver: "openai_compat", BaseURL: llmSrv.URL + "/v1",
		Model: "mock-m", Secret: "sk-test", Enabled: &enabled,
	})
	if err != nil {
		t.Fatalf("CreateLLMProfile: %v", err)
	}
	if _, err := svc.UpdateLLMRoutes(ctx, []domain.LLMRoute{{Scenario: "bot", ProfileID: prof.ID}}); err != nil {
		t.Fatalf("UpdateLLMRoutes: %v", err)
	}

	er := domain.ExternalRun{
		ExternalKey: "CLOUD-4113",
		Title:       "TC-005875 专项复测",
		IssueStatus: "in_review",
		RunStatus:   "succeeded",
	}
	// Chinese input skips LLM completely
	zhIn := "TC-005875 专项复测已完成，全部检查项通过。"
	if got := svc.localizeExternalRunFeedbackWithLLM(ctx, er, "待验收", zhIn); got != zhIn || llmCalls != 0 {
		t.Fatalf("expected Chinese summary untouched without LLM call, got=%q calls=%d", got, llmCalls)
	}
	// English input is localized via bot LLM
	enIn := "I have initialized the test run and finished verifying TC-005875 read-only user permissions and log archive download."
	got := svc.localizeExternalRunFeedbackWithLLM(ctx, er, "待验收", enIn)
	if llmCalls != 1 || !strings.Contains(got, "TC-005875") || isPredominantlyEnglish(got) {
		t.Fatalf("expected localized Chinese summary, got=%q calls=%d", got, llmCalls)
	}
}
