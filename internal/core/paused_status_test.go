package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

func TestPausedTaskSilencedInReportsAndOrbit(t *testing.T) {
	svc := setupPhase1BotTestService(t)
	store, _, err := svc.requireStore()
	if err != nil {
		t.Fatalf("requireStore: %v", err)
	}
	ctx := context.Background()
	today := time.Now().Format("2006-01-02")
	now := time.Now().UTC()

	activeTask, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:    "Active Feature Delivery",
		Status:   "in_progress",
		Priority: "high",
	})
	if err != nil {
		t.Fatalf("CreateTask active: %v", err)
	}
	pausedTask, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:    "Shelved Prototype Task",
		Status:   "paused",
		Priority: "medium",
		Blocker:  "waiting for upstream roadmap",
	})
	if err != nil {
		t.Fatalf("CreateTask paused: %v", err)
	}

	// Add in-period progress, commit, remote link, and external run to BOTH tasks.
	if _, err := store.CreateProgress(ctx, domain.ProgressEntry{
		ID:         "prog-active-1",
		TaskID:     activeTask.ID,
		OccurredOn: today,
		Title:      "Active progress milestone",
		Body:       "Completed core feature implementation",
		Source:     "manual",
	}); err != nil {
		t.Fatalf("CreateProgress active: %v", err)
	}
	if _, err := store.CreateProgress(ctx, domain.ProgressEntry{
		ID:         "prog-paused-1",
		TaskID:     pausedTask.ID,
		OccurredOn: today,
		Title:      "Paused progress should not appear",
		Body:       "Early prototype notes",
		Source:     "manual",
	}); err != nil {
		t.Fatalf("CreateProgress paused: %v", err)
	}
	if _, err := store.CreateCommitLink(ctx, domain.CommitLink{
		ID:          "commit-paused-1",
		TaskID:      pausedTask.ID,
		RepoName:    "demo-repo",
		BranchName:  "feat-shelved",
		SHA:         "deadbeef0001",
		Title:       "feat: shelved prototype commit",
		CommittedAt: now.Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("CreateCommitLink paused: %v", err)
	}
	if _, err := store.CreateConnection(ctx, domain.IntegrationConnection{
		ID:       "conn-test",
		Kind:     "code_host",
		Driver:   "gitlab",
		Name:     "test-gitlab",
		BaseURL:  "https://git.example.com",
		AuthType: "pat",
		Enabled:  false,
	}); err != nil {
		t.Fatalf("CreateConnection conn-test: %v", err)
	}
	if _, err := store.CreateConnection(ctx, domain.IntegrationConnection{
		ID:       "orch-test",
		Kind:     "orchestrator",
		Driver:   "multica",
		Name:     "test-orch",
		BaseURL:  "https://orch.example.com",
		AuthType: "pat",
		Enabled:  false,
	}); err != nil {
		t.Fatalf("CreateConnection orch-test: %v", err)
	}
	if _, err := store.UpsertRemoteLink(ctx, domain.RemoteLink{
		ID:             "rl-paused-1",
		TaskID:         pausedTask.ID,
		ConnectionID:   "conn-test",
		RemoteKind:     "merge_request",
		RemoteKey:      "acme/demo-repo!119",
		Title:          "Shelved MR !119",
		RemoteState:    "opened",
		StateCategory:  "in_progress",
		WebURL:         "https://git.example.com/acme/demo-repo/-/merge_requests/119",
		SyncedAt:       now,
		StateChangedAt: now,
	}); err != nil {
		t.Fatalf("UpsertRemoteLink paused: %v", err)
	}
	if _, _, err := store.UpsertExternalRun(ctx, domain.ExternalRun{
		ConnectionID:  "orch-test",
		Provider:      "multica",
		ExternalRunID: "ext-run-paused-1",
		ExternalKey:   "EXT-900",
		Title:         "Shelved external run",
		RunStatus:     "completed",
		StartedAt:     now.Format(time.RFC3339),
		TaskID:        pausedTask.ID,
		LinkSource:    "manual",
		SyncedAt:      now,
	}); err != nil {
		t.Fatalf("UpsertExternalRun paused: %v", err)
	}

	// 1. Work report must include activeTask and exclude pausedTask + all its evidence.
	verifyFalse := false
	snap, err := svc.GenerateReport(ctx, GenerateReportInput{
		Title:       "Daily Summary",
		Trigger:     "manual",
		PeriodStart: today,
		PeriodEnd:   today,
		Sources:     []string{"tasks", "commits", "remote_links", "agent_threads"},
		VerifyFacts: &verifyFalse,
	})
	if err != nil {
		t.Fatalf("GenerateReport: %v", err)
	}
	if !strings.Contains(snap.RenderedMD, "Active Feature Delivery") {
		t.Fatalf("expected active task in report, got:\n%s", snap.RenderedMD)
	}
	for _, forbidden := range []string{
		"Shelved Prototype Task",
		"Paused progress should not appear",
		"deadbeef",
		"acme/demo-repo!119",
		"EXT-900",
	} {
		if strings.Contains(snap.RenderedMD, forbidden) {
			t.Fatalf("paused task artifact %q leaked into report:\n%s", forbidden, snap.RenderedMD)
		}
	}
	if snap.Evidence.TasksCount != 1 {
		t.Fatalf("expected Evidence.TasksCount=1, got %d", snap.Evidence.TasksCount)
	}

	// 2. Orbit snapshot must exclude pausedTask from Ring 1 nodes and active/blocked counts.
	orbit, err := svc.OrbitSnapshot(ctx)
	if err != nil {
		t.Fatalf("OrbitSnapshot: %v", err)
	}
	foundActive := false
	for _, n := range orbit.Nodes {
		if n.Kind == "task" && n.ID == pausedTask.ID {
			t.Fatalf("expected paused task excluded from Orbit Ring 1 nodes")
		}
		if n.Kind == "task" && n.ID == activeTask.ID {
			foundActive = true
		}
	}
	if !foundActive {
		t.Fatalf("expected active task present in Orbit Ring 1 nodes")
	}
	if orbit.Stats.ActiveTasks != 1 || orbit.Stats.BlockedTasks != 0 {
		t.Fatalf("unexpected Orbit stats: active=%d blocked=%d", orbit.Stats.ActiveTasks, orbit.Stats.BlockedTasks)
	}
}

func TestPausedTaskSilencedInInspectionWithRemoteLinks(t *testing.T) {
	svc := setupPhase1BotTestService(t)
	store, _, err := svc.requireStore()
	if err != nil {
		t.Fatalf("requireStore: %v", err)
	}
	ctx := context.Background()
	now := time.Now().UTC()

	// Mock GitLab + Jira server returning 1 active + 1 paused MR and 1 active + 1 paused issue.
	var mockSrv *httptest.Server
	mockSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/api/v4/merge_requests"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"iid":           119,
					"title":         "Shelved RootService MR",
					"state":         "opened",
					"source_branch": "feat-shelved",
					"target_branch": "main",
					"web_url":       mockSrv.URL + "/acme/demo-repo/-/merge_requests/119",
					"references":    map[string]any{"full": "acme/demo-repo!119"},
				},
				{
					"iid":           205,
					"title":         "Active Feature MR",
					"state":         "opened",
					"source_branch": "feat-active",
					"target_branch": "main",
					"web_url":       mockSrv.URL + "/acme/demo-repo/-/merge_requests/205",
					"references":    map[string]any{"full": "acme/demo-repo!205"},
				},
			})
		case strings.Contains(r.URL.Path, "/rest/api/2/search"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issues": []map[string]any{
					{
						"key": "DEMO-119",
						"fields": map[string]any{
							"summary": "Shelved Issue",
							"status": map[string]any{
								"name":           "In Progress",
								"statusCategory": map[string]any{"key": "indeterminate", "name": "In Progress"},
							},
						},
					},
					{
						"key": "DEMO-205",
						"fields": map[string]any{
							"summary": "Active Issue",
							"status": map[string]any{
								"name":           "In Progress",
								"statusCategory": map[string]any{"key": "indeterminate", "name": "In Progress"},
							},
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockSrv.Close()

	codeConn, err := store.CreateConnection(ctx, domain.IntegrationConnection{
		ID:       "conn-mock-gitlab",
		Kind:     "code_host",
		Driver:   "gitlab",
		Name:     "mock-gitlab",
		BaseURL:  mockSrv.URL,
		AuthType: "pat",
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("CreateConnection code_host: %v", err)
	}
	issueConn, err := store.CreateConnection(ctx, domain.IntegrationConnection{
		ID:       "conn-mock-jira",
		Kind:     "issue_tracker",
		Driver:   "jira",
		Name:     "mock-jira",
		BaseURL:  mockSrv.URL,
		AuthType: "pat",
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("CreateConnection issue_tracker: %v", err)
	}

	_, err = svc.CreateTask(ctx, CreateTaskInput{
		Title:  "Active Delivery Task",
		Status: "in_progress",
	})
	if err != nil {
		t.Fatalf("CreateTask active: %v", err)
	}
	pausedTask, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:   "Paused Shelved Task",
		Status:  "paused",
		Blocker: "paused blocker should not alert",
	})
	if err != nil {
		t.Fatalf("CreateTask paused: %v", err)
	}

	// Bind MR !119 and Issue DEMO-119 to the paused task.
	if _, err := store.UpsertRemoteLink(ctx, domain.RemoteLink{
		ID:           "rl-paused-mr-119",
		TaskID:       pausedTask.ID,
		ConnectionID: codeConn.ID,
		RemoteKind:   "merge_request",
		RemoteKey:    "acme/demo-repo!119",
		Title:        "Shelved RootService MR",
		RemoteState:  "opened",
		WebURL:       mockSrv.URL + "/acme/demo-repo/-/merge_requests/119",
		SyncedAt:     now,
	}); err != nil {
		t.Fatalf("UpsertRemoteLink MR: %v", err)
	}
	if _, err := store.UpsertRemoteLink(ctx, domain.RemoteLink{
		ID:           "rl-paused-iss-119",
		TaskID:       pausedTask.ID,
		ConnectionID: issueConn.ID,
		RemoteKind:   "issue",
		RemoteKey:    "DEMO-119",
		Title:        "Shelved Issue",
		RemoteState:  "In Progress",
		WebURL:       mockSrv.URL + "/browse/DEMO-119",
		SyncedAt:     now,
	}); err != nil {
		t.Fatalf("UpsertRemoteLink Issue: %v", err)
	}

	_, md, hasItems := svc.buildInspectionMarkdownDetailed(ctx, map[string]string{
		"include_tasks":  "true",
		"include_issues": "true",
		"include_mrs":    "true",
	})
	if !hasItems {
		t.Fatalf("expected hasItems=true for active MR & issue")
	}
	if !strings.Contains(md, "Active Feature MR") || !strings.Contains(md, "DEMO-205") {
		t.Fatalf("expected active MR and issue in inspection, got:\n%s", md)
	}
	for _, forbidden := range []string{
		"Paused Shelved Task",
		"paused blocker should not alert",
		"Shelved RootService MR",
		"DEMO-119",
	} {
		if strings.Contains(md, forbidden) {
			t.Fatalf("paused item %q leaked into inspection markdown:\n%s", forbidden, md)
		}
	}
	if !strings.Contains(md, "已静默搁置") {
		t.Fatalf("expected paused silence summary hint in inspection markdown, got:\n%s", md)
	}
}

func TestPausedTaskSkippedInDigestAndAutoLink(t *testing.T) {
	svc := setupPhase1BotTestService(t)
	store, _, err := svc.requireStore()
	if err != nil {
		t.Fatalf("requireStore: %v", err)
	}
	ctx := context.Background()

	activeTask, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:  "Active Background Task",
		Status: "in_progress",
	})
	if err != nil {
		t.Fatalf("CreateTask active: %v", err)
	}
	pausedTask, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:  "Paused Background Task",
		Status: "paused",
	})
	if err != nil {
		t.Fatalf("CreateTask paused: %v", err)
	}

	// Ensure RunDailyProgressDigest skips paused task without counting it as processed.
	processed, _, skipped := svc.RunDailyProgressDigest(ctx, time.Now().Format("2006-01-02"))
	if processed != 1 {
		t.Fatalf("expected processed=1 (only active task), got processed=%d skipped=%d", processed, skipped)
	}
	if skipped < 1 {
		t.Fatalf("expected skipped>=1 (paused task skipped), got %d", skipped)
	}

	// Ensure RunAutoLinkCycle only scans the active task.
	linkRes, err := svc.RunAutoLinkCycle(ctx)
	if err != nil {
		t.Fatalf("RunAutoLinkCycle: %v", err)
	}
	if linkRes.TasksScanned != 1 {
		t.Fatalf("expected TasksScanned=1 (excluding paused task %s), got %d", pausedTask.ID, linkRes.TasksScanned)
	}

	// Ensure switching back to active status immediately restores eligibility.
	activeStatus := "in_progress"
	if _, err := svc.UpdateTask(ctx, pausedTask.ID, UpdateTaskInput{Status: &activeStatus}); err != nil {
		t.Fatalf("UpdateTask resume: %v", err)
	}
	got, err := store.GetTask(ctx, pausedTask.ID)
	if err != nil || got.Status != "in_progress" {
		t.Fatalf("expected resumed task status in_progress, got %+v err=%v", got, err)
	}
	linkResAfter, err := svc.RunAutoLinkCycle(ctx)
	if err != nil {
		t.Fatalf("RunAutoLinkCycle after resume: %v", err)
	}
	if linkResAfter.TasksScanned != 2 {
		t.Fatalf("expected TasksScanned=2 after resuming %s (with %s), got %d", pausedTask.ID, activeTask.ID, linkResAfter.TasksScanned)
	}
}
