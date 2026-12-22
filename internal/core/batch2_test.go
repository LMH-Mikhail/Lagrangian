package core

import (
	"context"
	"testing"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

func TestDeterministicSubtasksPruneBranchCoveredByMergeRequestAndCountOpenMR(t *testing.T) {
	svc := setupAutoLinkTestService(t)
	store, _, err := svc.requireStore()
	if err != nil {
		t.Fatalf("requireStore: %v", err)
	}
	ctx := context.Background()
	now := time.Now().UTC()

	task, err := svc.CreateTask(ctx, CreateTaskInput{Title: "MR Subtask Test", Status: "in_progress"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if _, err := store.CreateRepoBinding(ctx, domain.RepoBinding{
		ID:         "rb-1",
		TaskID:     task.ID,
		RepoName:   "demo-service",
		RepoPath:   "group/demo-service",
		BranchName: "feat/demo-branch",
		CreatedAt:  now,
	}); err != nil {
		t.Fatalf("CreateRepoBinding: %v", err)
	}

	// Initially no MR -> branch subtask should be created.
	if _, err := svc.SyncTaskDeterministicSubtasks(ctx, task.ID); err != nil {
		t.Fatalf("SyncTaskDeterministicSubtasks #1: %v", err)
	}
	subs1, _ := store.ListTaskSubtasks(ctx, task.ID, false)
	if len(subs1) != 1 || subs1[0].DedupKey != "branch:demo-service:feat/demo-branch" {
		t.Fatalf("expected 1 branch subtask before MR, got %+v", subs1)
	}

	// Add an opened GitLab merge_request link on group/demo-service!42.
	conn, err := store.CreateConnection(ctx, domain.IntegrationConnection{
		ID:        "conn-gl",
		Kind:      "code_host",
		Driver:    "gitlab",
		Name:      "test-gl",
		BaseURL:   "http://gitlab.test",
		AuthType:  "pat",
		Enabled:   true,
		CreatedAt: now,
		UpdatedAt: now,
	})
	if err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}
	if _, err := store.UpsertRemoteLink(ctx, domain.RemoteLink{
		ID:            "rl-mr-1",
		TaskID:        task.ID,
		ConnectionID:  conn.ID,
		RemoteKind:    "merge_request",
		RemoteKey:     "group/demo-service!42",
		Title:         "feat: demo",
		RemoteState:   "opened",
		StateCategory: "in_progress",
		SyncedAt:      now,
		CreatedAt:     now,
	}); err != nil {
		t.Fatalf("UpsertRemoteLink: %v", err)
	}

	if _, err := svc.SyncTaskDeterministicSubtasks(ctx, task.ID); err != nil {
		t.Fatalf("SyncTaskDeterministicSubtasks #2: %v", err)
	}
	subs2, _ := store.ListTaskSubtasks(ctx, task.ID, false)
	if len(subs2) != 1 || subs2[0].DedupKey != "mr:group/demo-service!42" || subs2[0].Status != "in_progress" {
		t.Fatalf("expected branch subtask pruned and replaced by mr subtask, got %+v", subs2)
	}

	gotTask, err := store.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if gotTask.OpenMRCount != 1 {
		t.Fatalf("expected OpenMRCount=1 for opened merge_request, got %d", gotTask.OpenMRCount)
	}
}

func TestGlobalSearchAndBatchAgentThreadAction(t *testing.T) {
	svc := setupAutoLinkTestService(t)
	store, _, err := svc.requireStore()
	if err != nil {
		t.Fatalf("requireStore: %v", err)
	}
	ctx := context.Background()
	now := time.Now().UTC()

	task, err := svc.CreateTask(ctx, CreateTaskInput{Title: "Alpha Gateway Search Target", Status: "in_progress"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	conn, err := store.CreateConnection(ctx, domain.IntegrationConnection{
		ID:        "conn-1",
		Kind:      "issue_tracker",
		Driver:    "jira",
		Name:      "test-jira",
		BaseURL:   "http://jira.test",
		AuthType:  "pat",
		Enabled:   true,
		CreatedAt: now,
		UpdatedAt: now,
	})
	if err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}
	if _, err := store.UpsertRemoteLink(ctx, domain.RemoteLink{
		ID:            "rl-1",
		TaskID:        task.ID,
		ConnectionID:  conn.ID,
		RemoteKind:    "issue",
		RemoteKey:     "ALPHA-901",
		Title:         "Alpha timeout issue",
		RemoteState:   "Open",
		StateCategory: "in_progress",
		SyncedAt:      now,
		CreatedAt:     now,
	}); err != nil {
		t.Fatalf("UpsertRemoteLink: %v", err)
	}
	if err := store.UpsertWorkstation(ctx, domain.WorkstationNode{
		ID:              "ws:dev",
		Name:            "dev",
		Mode:            "remote_push",
		LastHeartbeatAt: now,
		CreatedAt:       now,
	}); err != nil {
		t.Fatalf("UpsertWorkstation: %v", err)
	}
	th1, _, _, err := store.UpsertAgentThreadWithEvidence(ctx, domain.AgentThread{
		WorkstationID: "ws:dev",
		Source:        "codex",
		ExternalID:    "t1",
		Title:         "Alpha debug session",
		StartedAt:     now,
		UpdatedAt:     now,
		SyncedAt:      now,
	}, nil, nil)
	if err != nil {
		t.Fatalf("UpsertAgentThread #1: %v", err)
	}
	th2, _, _, err := store.UpsertAgentThreadWithEvidence(ctx, domain.AgentThread{
		WorkstationID: "ws:dev",
		Source:        "codex",
		ExternalID:    "t2",
		Title:         "Noise thread",
		StartedAt:     now,
		UpdatedAt:     now,
		SyncedAt:      now,
	}, nil, nil)
	if err != nil {
		t.Fatalf("UpsertAgentThread #2: %v", err)
	}

	// GlobalSearch should hit task, remote_link, and agent_thread.
	sr, err := svc.GlobalSearch(ctx, "Alpha", 5)
	if err != nil {
		t.Fatalf("GlobalSearch: %v", err)
	}
	if len(sr.Tasks) != 1 || len(sr.RemoteLinks) != 1 || len(sr.AgentThreads) != 1 {
		t.Fatalf("unexpected GlobalSearch counts: tasks=%d rl=%d threads=%d", len(sr.Tasks), len(sr.RemoteLinks), len(sr.AgentThreads))
	}

	// Batch link th1 to task and batch ignore th2.
	linkRes, err := svc.BatchAgentThreadAction(ctx, BatchAgentThreadActionInput{
		Action:    "link",
		TaskID:    task.ID,
		ThreadIDs: []string{th1.ID},
	})
	if err != nil || linkRes.Processed != 1 {
		t.Fatalf("batch link failed: res=%+v err=%v", linkRes, err)
	}
	ignRes, err := svc.BatchAgentThreadAction(ctx, BatchAgentThreadActionInput{
		Action:    "ignore",
		ThreadIDs: []string{th2.ID},
	})
	if err != nil || ignRes.Processed != 1 {
		t.Fatalf("batch ignore failed: res=%+v err=%v", ignRes, err)
	}

	// UnlinkedOnly should now return 0 active unlinked threads.
	unlinked, err := store.ListAgentThreads(ctx, storage.AgentThreadFilter{UnlinkedOnly: true, Limit: 20})
	if err != nil || len(unlinked) != 0 {
		t.Fatalf("expected 0 unlinked threads, got len=%d err=%v", len(unlinked), err)
	}
}
