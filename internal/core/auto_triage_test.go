package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

func setupMockDigestLLM(t *testing.T, svc *Service, handler func(prompt string) string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		prompt := ""
		for _, m := range req.Messages {
			if m.Role == "user" {
				prompt += m.Content + "\n"
			}
		}
		content := handler(prompt)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": content}},
			},
		})
	}))
	t.Cleanup(srv.Close)

	ctx := context.Background()
	enabledTrue := true
	prof, err := svc.CreateLLMProfile(ctx, LLMProfileInput{
		Name:    "MockDigestLLM",
		Driver:  "openai_compat",
		BaseURL: srv.URL + "/v1",
		Model:   "mock-model",
		Secret:  "test-key",
		Enabled: &enabledTrue,
	})
	if err != nil {
		t.Fatalf("CreateLLMProfile: %v", err)
	}
	if _, err := svc.UpdateLLMRoutes(ctx, []domain.LLMRoute{
		{Scenario: "digest", ProfileID: prof.ID},
	}); err != nil {
		t.Fatalf("UpdateLLMRoutes: %v", err)
	}
}

func TestDeterministicSubtasksAndManualLockProtection(t *testing.T) {
	svc := setupAutoLinkTestService(t)
	ctx := context.Background()
	store, _, _ := svc.requireStore()

	task, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:  "Alpha4.1.0日志模块适配",
		Status: "in_progress",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	now := time.Now().UTC()
	conn, err := store.CreateConnection(ctx, domain.IntegrationConnection{
		ID:        uuid.NewString(),
		Kind:      "code_host",
		Driver:    "gitlab",
		Name:      "MockGitLab",
		BaseURL:   "https://git.example.test",
		AuthType:  "pat",
		Enabled:   true,
		CreatedAt: now,
		UpdatedAt: now,
	})
	if err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}
	_, err = store.UpsertRemoteLink(ctx, domain.RemoteLink{
		ID:            uuid.NewString(),
		TaskID:        task.ID,
		ConnectionID:  conn.ID,
		RemoteKind:    "mr",
		RemoteKey:     "svc-api!101",
		Title:         "Refactor path discovery",
		RemoteState:   "opened",
		StateCategory: "in_progress",
		WebURL:        "https://git.example.test/org/svc-api/-/merge_requests/101",
		CreatedAt:     now,
	})
	if err != nil {
		t.Fatalf("UpsertRemoteLink mr: %v", err)
	}
	_, err = store.UpsertRemoteLink(ctx, domain.RemoteLink{
		ID:            uuid.NewString(),
		TaskID:        task.ID,
		ConnectionID:  conn.ID,
		RemoteKind:    "issue",
		RemoteKey:     "APP-205",
		Title:         "Fix timeout bug",
		RemoteState:   "Done",
		StateCategory: "done",
		CreatedAt:     now,
	})
	if err != nil {
		t.Fatalf("UpsertRemoteLink issue: %v", err)
	}

	synced, err := svc.SyncTaskDeterministicSubtasks(ctx, task.ID)
	if err != nil {
		t.Fatalf("SyncTaskDeterministicSubtasks: %v", err)
	}
	if synced < 2 {
		t.Fatalf("expected >= 2 deterministic subtasks synced, got %d", synced)
	}

	subs, err := svc.ListTaskSubtasks(ctx, task.ID)
	if err != nil || len(subs) != 2 {
		t.Fatalf("expected 2 subtasks, got %d (err=%v)", len(subs), err)
	}
	var mrSub, issueSub domain.TaskSubtask
	for _, st := range subs {
		switch st.DedupKey {
		case "mr:svc-api!101":
			mrSub = st
		case "issue:app-205":
			issueSub = st
		}
	}
	if mrSub.Status != "in_progress" || issueSub.Status != "done" {
		t.Fatalf("unexpected deterministic statuses: mr=%s issue=%s", mrSub.Status, issueSub.Status)
	}

	// Manually lock MR subtask to "blocked", then merge MR remotely -> auto sync must NOT overwrite locked subtask.
	blocked := "blocked"
	if _, err := svc.UpdateTaskSubtask(ctx, task.ID, mrSub.ID, UpdateSubtaskInput{Status: &blocked}); err != nil {
		t.Fatalf("UpdateTaskSubtask: %v", err)
	}
	_, _ = store.UpsertRemoteLink(ctx, domain.RemoteLink{
		ID:            uuid.NewString(),
		TaskID:        task.ID,
		ConnectionID:  conn.ID,
		RemoteKind:    "mr",
		RemoteKey:     "svc-api!101",
		Title:         "Refactor path discovery",
		RemoteState:   "merged",
		StateCategory: "done",
		CreatedAt:     now,
	})
	_, _ = svc.SyncTaskDeterministicSubtasks(ctx, task.ID)
	reloadedMR, err := store.GetTaskSubtask(ctx, task.ID, mrSub.ID)
	if err != nil || reloadedMR.Status != "blocked" || !reloadedMR.ManualLocked {
		t.Fatalf("expected manual lock preserved, got status=%s locked=%v err=%v", reloadedMR.Status, reloadedMR.ManualLocked, err)
	}

	// Soft-delete issue subtask -> auto sync must NOT recreate it.
	if err := svc.DeleteTaskSubtask(ctx, task.ID, issueSub.ID); err != nil {
		t.Fatalf("DeleteTaskSubtask: %v", err)
	}
	_, _ = svc.SyncTaskDeterministicSubtasks(ctx, task.ID)
	afterDel, _ := svc.ListTaskSubtasks(ctx, task.ID)
	if len(afterDel) != 1 {
		t.Fatalf("expected deleted auto subtask not recreated, got %d subtasks", len(afterDel))
	}
}

func TestAutoTriageABCAndLiveSnapshotDebounce(t *testing.T) {
	svc := setupAutoLinkTestService(t)
	ctx := context.Background()
	store, _, _ := svc.requireStore()

	existingTask, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:       "Alpha4.1.0日志中心适配",
		ProductLine: "Alpha",
		Status:      "in_progress",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	// Seed 4 threads covering link_existing, create_deliverable (A), route_support_bucket (B), ignore_noise (C)
	now := time.Now().UTC()
	ws := domain.WorkstationNode{
		ID:              "local:test",
		Name:            "test-host",
		Mode:            "local_direct",
		OS:              "darwin",
		Arch:            "arm64",
		LastHeartbeatAt: now,
		CreatedAt:       now,
	}
	_ = store.UpsertWorkstation(ctx, ws)

	seedThread := func(extID, title, summary string) domain.AgentThread {
		th, _, _, err := store.UpsertAgentThreadWithEvidence(ctx, domain.AgentThread{
			WorkstationID: ws.ID,
			Source:        "codex",
			ExternalID:    extID,
			Title:         title,
			Workspace:     "/tmp/repo",
			Summary:       summary,
			MessageCount:  4,
			StartedAt:     now.Add(-time.Hour),
			UpdatedAt:     now,
			SyncedAt:      now,
		}, nil, []domain.AgentMessage{
			{ID: uuid.NewString(), Seq: 1, Role: "user", Content: title, OccurredAt: now.Add(-30 * time.Minute)},
			{ID: uuid.NewString(), Seq: 2, Role: "assistant", Content: summary, OccurredAt: now},
		})
		if err != nil {
			t.Fatalf("seedThread %s: %v", extID, err)
		}
		return th
	}

	thExisting := seedThread("ext-1", "Alpha4.1.0日志路径同步优化", "已完成路径持久化与冒烟回归，等待MR合入")
	thDeliver := seedThread("ext-2", "Gamma2.0知识库同步重构", "已提交新分支 feat/gamma-kb 并完成单测")
	thSupport := seedThread("ext-3", "客户现场采集工具超时排查", "已排除数据库慢查询，待采集代理日志")
	thNoise := seedThread("ext-4", "浏览器顶部工具栏隐藏恢复", "按快捷键恢复全屏工具栏")

	setupMockDigestLLM(t, svc, func(prompt string) string {
		if strings.Contains(prompt, "待归类的新增/活跃活动") {
			resp := llmTriageResponse{
				Decisions: []llmTriageDecision{
					{CandidateID: "thread:" + thExisting.ID, Action: "link_existing", TaskIDs: []string{existingTask.ID}, Reason: "属于Alpha4.1.0日志中心"},
					{CandidateID: "thread:" + thDeliver.ID, Action: "create_deliverable", NewTaskTitle: "Gamma2.0知识库同步重构", NewProductLine: "Gamma", Reason: "有明确代码交付"},
					{CandidateID: "thread:" + thSupport.ID, Action: "route_support_bucket", SubtaskTitle: "客户现场采集工具超时排查", SubtaskStatus: "in_progress", SubtaskDetail: "待采集代理日志", Reason: "纯排查支持"},
					{CandidateID: "thread:" + thNoise.ID, Action: "ignore_noise", Reason: "日常工具杂项"},
				},
			}
			b, _ := json.Marshal(resp)
			return string(b)
		}
		return `{
			"summary": "核心代码与冒烟已推进，待合入最终MR。",
			"completed_items": ["日志路径持久化重构完成"],
			"pending_items": ["待合入代码MR"],
			"blockers": [],
			"next_actions": ["跟进MR评审并合入主线"],
			"suggested_status": "in_review",
			"subtask_upserts": [
				{"dedup_key": "topic:smoke-verify", "title": "日志中心冒烟验证", "category": "verification", "status": "done", "detail": "22/22通过"}
			]
		}`
	})

	// Explicitly enable auto policy for this test to verify legacy direct-create mode remains functional.
	atAuto := svc.Config().AutoTriage
	atAuto.NewTaskPolicy = "auto"
	if _, err := svc.UpdateSystemConfig(SystemConfigPatch{AutoTriage: &atAuto}); err != nil {
		t.Fatalf("UpdateSystemConfig auto: %v", err)
	}

	cycleRes, err := svc.RunAutoTriageCycle(ctx, false)
	if err != nil {
		t.Fatalf("RunAutoTriageCycle: %v", err)
	}
	if cycleRes.ThreadsLinked < 2 || cycleRes.TasksCreated != 1 || cycleRes.SupportItemsRouted != 1 || cycleRes.NoiseIgnored != 1 {
		t.Fatalf("unexpected triage counts: %+v", cycleRes)
	}

	// Verify existing task got linked thread, AI subtask, live snapshot, and updated status/next_action
	detail, err := svc.GetTaskDetail(ctx, existingTask.ID)
	if err != nil {
		t.Fatalf("GetTaskDetail: %v", err)
	}
	if len(detail.AgentThreads) != 1 || detail.AgentThreads[0].ID != thExisting.ID {
		t.Fatalf("expected existing thread linked, got %+v", detail.AgentThreads)
	}
	if detail.Task.LiveSnapshot == nil || !detail.Task.LiveSnapshot.UsedAI || detail.Task.Status != "in_review" {
		t.Fatalf("expected AI live snapshot and status in_review, got snap=%+v status=%s", detail.Task.LiveSnapshot, detail.Task.Status)
	}
	if detail.Task.NextAction != "跟进MR评审并合入主线" {
		t.Fatalf("expected synced next_action, got %q", detail.Task.NextAction)
	}
	if len(detail.Subtasks) != 1 || detail.Subtasks[0].Status != "done" {
		t.Fatalf("expected 1 AI verification subtask done, got %+v", detail.Subtasks)
	}

	// Verify immediate second refresh without force is skipped (fingerprint / debounce)
	r2, err := svc.RefreshTaskLiveState(ctx, existingTask.ID, RefreshLiveStateOptions{Force: false})
	if err != nil || !r2.Skipped {
		t.Fatalf("expected second unforced refresh skipped, got %+v err=%v", r2, err)
	}

	// Verify support bucket task was auto-created with investigation subtask
	tasks, _ := svc.ListTasks(ctx, storage.TaskFilter{IncludeArchived: false})
	foundSupport := false
	foundGamma := false
	for _, tk := range tasks {
		if tk.Title == "Support & Triage" {
			foundSupport = true
			sd, _ := svc.GetTaskDetail(ctx, tk.ID)
			if len(sd.Subtasks) == 0 || sd.Subtasks[0].Category != "investigation" {
				t.Fatalf("expected investigation subtask in support bucket, got %+v", sd.Subtasks)
			}
		}
		if tk.Title == "Gamma2.0知识库同步重构" && tk.AutoManaged {
			foundGamma = true
		}
	}
	if !foundSupport || !foundGamma {
		t.Fatalf("expected both support bucket (%v) and deliverable task (%v) created", foundSupport, foundGamma)
	}
}

func TestLiveStateTimelinePreservesLatestTopicConclusions(t *testing.T) {
	svc := setupAutoLinkTestService(t)
	ctx := context.Background()
	store, _, _ := svc.requireStore()

	task, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:  "Alpha4.1.0告警中心适配",
		Status: "in_progress",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	baseTime := time.Now().UTC().Add(-4 * time.Hour)
	ws := domain.WorkstationNode{
		ID:              "ws-timeline",
		Name:            "ws-timeline",
		Mode:            "local_direct",
		OS:              "darwin",
		Arch:            "arm64",
		LastHeartbeatAt: baseTime,
		CreatedAt:       baseTime,
	}
	if err := store.UpsertWorkstation(ctx, ws); err != nil {
		t.Fatalf("UpsertWorkstation: %v", err)
	}

	messages := []domain.AgentMessage{
		{ID: uuid.NewString(), Seq: 1, Role: "assistant", Content: "告警中心第一轮排查：剩余 7 条用例未执行，存在 2 处告警误报待修复，4 条受前置条件限制。", OccurredAt: baseTime},
		{ID: uuid.NewString(), Seq: 2, Role: "assistant", Content: "无关模块日常日志巡检记录，仅检查节点连通性与磁盘空间余量，无告警相关变更。", OccurredAt: baseTime.Add(15 * time.Minute)},
		{ID: uuid.NewString(), Seq: 3, Role: "assistant", Content: "告警中心第二轮复测：已修复两项误报规则，3 条告警用例复测通过并回填测试平台成功。", OccurredAt: baseTime.Add(40 * time.Minute)},
		{ID: uuid.NewString(), Seq: 4, Role: "assistant", Content: "告警中心第三轮验收：全部 14 条告警中心冒烟用例已全部验收通过并回读确认，3 个仓库 MR 已提交审查通过。", OccurredAt: baseTime.Add(90 * time.Minute)},
		{ID: uuid.NewString(), Seq: 5, Role: "assistant", Content: "切回另一个独立模块的事务诊断用例 99999，当前镜像缺少兼容补丁导致事务验证阻塞。", OccurredAt: baseTime.Add(120 * time.Minute)},
	}
	th, _, _, err := store.UpsertAgentThreadWithEvidence(ctx, domain.AgentThread{
		WorkstationID: ws.ID,
		Source:        "codex",
		ExternalID:    "ext-multi-topic-thread",
		Title:         "多模块适配长对话",
		Workspace:     "/tmp/repo",
		Summary:       "告警中心与事务诊断多模块长对话",
		MessageCount:  len(messages),
		StartedAt:     baseTime,
		UpdatedAt:     baseTime.Add(120 * time.Minute),
		SyncedAt:      baseTime.Add(120 * time.Minute),
	}, nil, messages)
	if err != nil {
		t.Fatalf("UpsertAgentThreadWithEvidence: %v", err)
	}
	if err := store.LinkTaskAgentThread(ctx, task.ID, th.ID); err != nil {
		t.Fatalf("LinkTaskAgentThread: %v", err)
	}

	detail, err := svc.GetTaskDetail(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTaskDetail: %v", err)
	}
	prompt := buildLiveStatePrompt(ctx, store, detail, detail.Subtasks, nil, []string{"in_progress", "in_review", "done"})
	if !strings.Contains(prompt, "全部 14 条告警中心冒烟用例已全部验收通过") {
		t.Fatalf("expected live-state prompt to preserve late-stage topic closure turn, got:\n%s", prompt)
	}
	if !strings.Contains(prompt, "时间演化优先") {
		t.Fatalf("expected live-state prompt to include temporal override instruction")
	}
}


func TestAutoTriageMergedMRDeletedBranchAndOrphanFeatureBranch(t *testing.T) {
	svc := setupAutoLinkTestService(t)
	ctx := context.Background()
	store, _, _ := svc.requireStore()

	now := time.Now().UTC()
	recentTS := now.Add(-2 * time.Hour).Format(time.RFC3339)
	oldTS := now.AddDate(0, 0, -40).Format(time.RFC3339)

	// Mock GitLab server returning:
	// - current user: alice
	// - 1 recent merged MR whose source branch was deleted on merge (not in RemoteBranches)
	// - 1 old merged MR (>14d, must be skipped)
	// - MR commits for !42
	// - branches: main, feat/new-unmerged-work (alice, recent), feat/other-user (bob, recent), feat/ancient (alice, 40d old)
	glSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v4/user":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"username": "alice",
				"name":     "Alice Dev",
				"email":    "alice@example.com",
			})
		case r.URL.Path == "/api/v4/merge_requests":
			st := r.URL.Query().Get("state")
			if st == "opened" {
				_ = json.NewEncoder(w).Encode([]any{})
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"iid":           42,
					"title":         "fix: align widget state after merge",
					"state":         "merged",
					"source_branch": "fix/deleted-after-merge",
					"target_branch": "main",
					"web_url":       "https://git.example.com/acme/demo-app/-/merge_requests/42",
					"updated_at":    recentTS,
					"author":        map[string]any{"username": "alice", "name": "Alice Dev"},
					"references":    map[string]any{"full": "acme/demo-app!42"},
				},
				{
					"iid":           11,
					"title":         "chore: ancient merged mr",
					"state":         "merged",
					"source_branch": "chore/ancient-mr",
					"target_branch": "main",
					"web_url":       "https://git.example.com/acme/demo-app/-/merge_requests/11",
					"updated_at":    oldTS,
					"author":        map[string]any{"username": "alice", "name": "Alice Dev"},
					"references":    map[string]any{"full": "acme/demo-app!11"},
				},
			})
		case strings.HasSuffix(r.URL.Path, "/merge_requests/42/commits"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":           "abc1234567890",
					"title":        "fix: align widget state after merge",
					"author_name":  "Alice Dev",
					"author_email": "alice@example.com",
					"committed_date": recentTS,
					"web_url":      "https://git.example.com/acme/demo-app/-/commit/abc1234567890",
				},
			})
		case strings.HasSuffix(r.URL.Path, "/repository/branches"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"name":    "main",
					"default": true,
					"commit": map[string]any{
						"id":             "0000001",
						"title":          "init",
						"committed_date": recentTS,
						"author_name":    "Alice Dev",
						"author_email":   "alice@example.com",
					},
				},
				{
					"name":    "feat/new-unmerged-work",
					"default": false,
					"commit": map[string]any{
						"id":             "def9876543210",
						"title":          "feat: add widget export preview",
						"committed_date": recentTS,
						"author_name":    "Alice Dev",
						"author_email":   "alice@example.com",
					},
				},
				{
					"name":    "feat/other-user",
					"default": false,
					"commit": map[string]any{
						"id":             "1111111",
						"title":          "feat: someone else work",
						"committed_date": recentTS,
						"author_name":    "Bob Other",
						"author_email":   "bob@example.com",
					},
				},
				{
					"name":    "feat/ancient-branch",
					"default": false,
					"commit": map[string]any{
						"id":             "2222222",
						"title":          "feat: too old",
						"committed_date": oldTS,
						"author_name":    "Alice Dev",
						"author_email":   "alice@example.com",
					},
				},
			})
		case strings.HasSuffix(r.URL.Path, "/repository/compare"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"commits": []map[string]any{
					{
						"id":             "def9876543210",
						"title":          "feat: add widget export preview",
						"author_name":    "Alice Dev",
						"author_email":   "alice@example.com",
						"committed_date": recentTS,
					},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode([]any{})
		}
	}))
	defer glSrv.Close()

	if err := svc.secretStore.Set("conn_test_gl_triage", "gl-tok"); err != nil {
		t.Fatal(err)
	}
	conn, err := store.CreateConnection(ctx, domain.IntegrationConnection{
		ID:        "conn-gl-triage",
		Kind:      "code_host",
		Driver:    "gitlab",
		Name:      "MockGitLab",
		BaseURL:   glSrv.URL,
		AuthType:  "pat",
		Username:  "alice",
		SecretRef: "conn_test_gl_triage",
		Enabled:   true,
	})
	if err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}

	// Register remote_host WorkspaceRepo where fix/deleted-after-merge is NOT in RemoteBranches (deleted on merge)
	if err := store.UpsertWorkspaceRepo(ctx, domain.WorkspaceRepo{
		ID:             "wrepo-demo-app",
		SourceMode:     "remote_host",
		ConnectionID:   conn.ID,
		WorkstationID:  "remote:" + conn.ID,
		Name:           "demo-app",
		RepoPath:       "acme/demo-app",
		RelPath:        "acme/demo-app",
		Branch:         "main",
		RemoteURL:      "https://git.example.com/acme/demo-app",
		RemoteBranches: []string{"main", "feat/new-unmerged-work"},
		SyncedAt:       now,
		UpdatedAt:      now,
	}); err != nil {
		t.Fatalf("UpsertWorkspaceRepo: %v", err)
	}

	task, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:  "Widget 模块优化",
		Status: "in_progress",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	// Separate task with zero RepoBindings to verify merged-MR commit backfill even when len(bindings) == 0
	mergedOnlyTask, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:  "历史合并专项",
		Status: "in_progress",
	})
	if err != nil {
		t.Fatalf("CreateTask mergedOnlyTask: %v", err)
	}

	// Also seed a local-path binding on the first task to verify storage.ListWorkspaceRepos bound_tasks enrichment fix
	if _, err := store.CreateRepoBinding(ctx, domain.RepoBinding{
		ID:         uuid.NewString(),
		TaskID:     task.ID,
		RepoName:   "demo-app",
		RepoPath:   "/tmp/local/acme/demo-app",
		BranchName: "feat/local-bound-branch",
		CreatedAt:  now,
	}); err != nil {
		t.Fatalf("CreateRepoBinding: %v", err)
	}

	wrs, err := store.ListWorkspaceRepos(ctx, storage.WorkspaceRepoFilter{})
	if err != nil || len(wrs) != 1 || len(wrs[0].BoundTasks) != 1 || wrs[0].BoundTasks[0].BranchName != "feat/local-bound-branch" {
		t.Fatalf("expected local-path binding matched onto remote_host repo by name, got %+v err=%v", wrs, err)
	}

	var capturedPrompt string
	setupMockDigestLLM(t, svc, func(prompt string) string {
		if strings.Contains(prompt, "待归类的新增/活跃活动") {
			capturedPrompt = prompt
			resp := llmTriageResponse{
				Decisions: []llmTriageDecision{
					{CandidateID: "mr:acme/demo-app!42", Action: "link_existing", TaskIDs: []string{mergedOnlyTask.ID}, Reason: "Widget 修复已合并 MR"},
					{CandidateID: "branch:acme/demo-app|feat/new-unmerged-work", Action: "link_existing", TaskIDs: []string{task.ID}, Reason: "Widget 新特性分支"},
				},
			}
			b, _ := json.Marshal(resp)
			return string(b)
		}
		return `{"summary":"Widget 进展正常","completed_items":[],"pending_items":[],"blockers":[],"next_actions":[],"suggested_status":"in_progress","subtask_upserts":[]}`
	})

	res, err := svc.RunAutoTriageCycle(ctx, false)
	if err != nil {
		t.Fatalf("RunAutoTriageCycle: %v", err)
	}
	if res.OrphanMRsEvaluated != 1 || res.MRsLinked != 1 {
		t.Fatalf("expected 1 recent merged MR evaluated and linked (ancient skipped), got %+v", res)
	}
	if res.OrphanBranchesEvaluated != 1 || res.BranchesLinked != 1 {
		t.Fatalf("expected 1 self-authored recent branch evaluated and linked (other-user/ancient skipped), got %+v", res)
	}
	if strings.Contains(capturedPrompt, "feat/other-user") || strings.Contains(capturedPrompt, "feat/ancient-branch") || strings.Contains(capturedPrompt, "acme/demo-app!11") {
		t.Fatalf("filtered-out candidates leaked into LLM prompt:\n%s", capturedPrompt)
	}

	detail, err := svc.GetTaskDetail(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTaskDetail: %v", err)
	}
	mergedDetail, err := svc.GetTaskDetail(ctx, mergedOnlyTask.ID)
	if err != nil {
		t.Fatalf("GetTaskDetail mergedOnlyTask: %v", err)
	}

	// Verify merged MR linked with canonical remote_kind="merge_request", ZERO RepoBindings (deleted source branch), AND commits still backfilled!
	foundMR := false
	for _, rl := range mergedDetail.RemoteLinks {
		if rl.RemoteKey == "acme/demo-app!42" && rl.RemoteKind == "merge_request" && rl.RemoteState == "merged" {
			foundMR = true
		}
	}
	if !foundMR {
		t.Fatalf("expected canonical merge_request RemoteLink acme/demo-app!42, got %+v", mergedDetail.RemoteLinks)
	}
	if len(mergedDetail.Repos) != 0 {
		t.Fatalf("deleted source branch of merged MR must NOT create a RepoBinding, got %+v", mergedDetail.Repos)
	}
	foundMRCommit := false
	for _, cm := range mergedDetail.Commits {
		if cm.SHA == "abc1234567890" {
			foundMRCommit = true
		}
	}
	if !foundMRCommit {
		t.Fatalf("expected commit abc1234567890 backfilled directly from merged MR !42 even with 0 RepoBindings, got %+v", mergedDetail.Commits)
	}

	foundUnmergedBranch := false
	for _, rb := range detail.Repos {
		if rb.BranchName == "feat/new-unmerged-work" {
			foundUnmergedBranch = true
		}
	}
	if !foundUnmergedBranch {
		t.Fatalf("expected orphan self-authored branch feat/new-unmerged-work bound, got %+v", detail.Repos)
	}
	foundBranchCommit := false
	for _, cm := range detail.Commits {
		if cm.SHA == "def9876543210" {
			foundBranchCommit = true
		}
	}
	if !foundBranchCommit {
		t.Fatalf("expected commit def9876543210 backfilled from unbound feature branch, got %+v", detail.Commits)
	}
}

func TestAutoTriageNotifyConfirmFlow(t *testing.T) {
	ctx := context.Background()
	svc := setupPhase1BotTestService(t)
	store, _, err := svc.requireStore()
	if err != nil {
		t.Fatalf("requireStore: %v", err)
	}

	// Register an enabled writable bot to receive proactive new-task confirmations
	enabledTrue := true
	botInst, err := svc.CreateBotInstance(ctx, BotInstanceInput{
		Name:    "TriageConfirmBot",
		Driver:  "generic_webhook",
		Roles:   []string{"task_entry"},
		Enabled: &enabledTrue,
		Options: map[string]string{
			"webhook_url": "http://127.0.0.1:1/noop",
			"tool_policy": "allow_write",
		},
	})
	if err != nil {
		t.Fatalf("CreateBotInstance: %v", err)
	}

	now := time.Now().UTC()
	ws := domain.WorkstationNode{
		ID:              "ws-notify-1",
		Name:            "NotifyMac",
		Mode:            "local_direct",
		OS:              "darwin",
		Arch:            "arm64",
		LastHeartbeatAt: now,
		CreatedAt:       now,
	}
	if err := store.UpsertWorkstation(ctx, ws); err != nil {
		t.Fatalf("UpsertWorkstation: %v", err)
	}
	seedThread := func(extID, title, summary string) domain.AgentThread {
		th, _, _, err := store.UpsertAgentThreadWithEvidence(ctx, domain.AgentThread{
			WorkstationID: ws.ID,
			Source:        "codex",
			ExternalID:    extID,
			Title:         title,
			Workspace:     "/tmp/repo",
			Summary:       summary,
			MessageCount:  2,
			StartedAt:     now.Add(-time.Hour),
			UpdatedAt:     now,
			SyncedAt:      now,
		}, nil, []domain.AgentMessage{
			{ID: uuid.NewString(), Seq: 1, Role: "user", Content: title, OccurredAt: now.Add(-30 * time.Minute)},
			{ID: uuid.NewString(), Seq: 2, Role: "assistant", Content: summary, OccurredAt: now},
		})
		if err != nil {
			t.Fatalf("seedThread %s: %v", extID, err)
		}
		return th
	}

	thApprove := seedThread("notify-ext-1", "Beta3.0存储引擎重构", "已完成核心接口设计与初步分支提交")
	thReject := seedThread("notify-ext-2", "临时脚本调研测试", "写了几个测试脚本验证参数")

	setupMockDigestLLM(t, svc, func(prompt string) string {
		if strings.Contains(prompt, "待归类的新增/活跃活动") {
			resp := llmTriageResponse{
				Decisions: []llmTriageDecision{
					{CandidateID: "thread:" + thApprove.ID, Action: "create_deliverable", NewTaskTitle: "Beta3.0存储引擎重构", NewProductLine: "Beta", Reason: "存在独立代码重构交付"},
					{CandidateID: "thread:" + thReject.ID, Action: "create_deliverable", NewTaskTitle: "临时脚本调研测试", Reason: "可能为独立脚本开发"},
				},
			}
			b, _ := json.Marshal(resp)
			return string(b)
		}
		return `{"summary":"ok","completed_items":[],"pending_items":[],"blockers":[],"next_actions":[]}`
	})

	// 1. Default policy (notify_confirm) must NOT auto-create tasks; it stages 2 pending actions & outbox messages.
	res1, err := svc.RunAutoTriageCycle(ctx, false)
	if err != nil {
		t.Fatalf("RunAutoTriageCycle #1: %v", err)
	}
	if res1.TasksCreated != 0 || res1.TaskSuggestionsSent != 2 {
		t.Fatalf("expected TasksCreated=0 TaskSuggestionsSent=2, got %+v", res1)
	}
	allTasks, _ := store.ListTasks(ctx, storage.TaskFilter{IncludeArchived: false})
	if len(allTasks) != 0 {
		t.Fatalf("expected zero auto-created tasks under notify_confirm, got %d", len(allTasks))
	}

	// Visible pending actions must include proactive items for any chatting user.
	visible := listVisiblePendingActions(ctx, store, botInst.ID, "owner-user-1", 10)
	if len(visible) != 2 {
		t.Fatalf("expected 2 visible proactive pending actions, got %d", len(visible))
	}
	outbox, _ := store.ListOutboxMessages(ctx, "", 20)
	if len(outbox) < 2 {
		t.Fatalf("expected >=2 bot outbox notifications, got %d", len(outbox))
	}

	// 2. Re-running triage must NOT re-notify or duplicate pending actions.
	res2, err := svc.RunAutoTriageCycle(ctx, true)
	if err != nil {
		t.Fatalf("RunAutoTriageCycle #2: %v", err)
	}
	if res2.TasksCreated != 0 || res2.TaskSuggestionsSent != 0 {
		t.Fatalf("expected deduplicated second cycle (0 created, 0 sent), got %+v", res2)
	}

	// Identify codes for approve vs reject
	var approveCode, rejectCode string
	for _, pa := range visible {
		if strings.Contains(pa.TargetSummary, "Beta3.0存储引擎重构") {
			approveCode = pa.ShortCode
		} else if strings.Contains(pa.TargetSummary, "临时脚本调研测试") {
			rejectCode = pa.ShortCode
		}
	}
	if approveCode == "" || rejectCode == "" {
		t.Fatalf("failed to find confirm codes in %+v", visible)
	}

	// 3. Confirm approveCode -> creates task and attaches thread!
	confirmedAct, confirmMD, err := svc.ConfirmBotPendingAction(ctx, botInst, "owner-user-1", approveCode)
	if err != nil {
		t.Fatalf("ConfirmBotPendingAction: %v", err)
	}
	if confirmedAct.Status != "confirmed" || !strings.Contains(confirmMD, "Beta3.0存储引擎重构") {
		t.Fatalf("unexpected confirm outcome: act=%+v md=%s", confirmedAct, confirmMD)
	}
	tasksAfter, _ := store.ListTasks(ctx, storage.TaskFilter{IncludeArchived: false})
	if len(tasksAfter) != 1 || tasksAfter[0].Title != "Beta3.0存储引擎重构" {
		t.Fatalf("expected exactly 1 created task after confirm, got %+v", tasksAfter)
	}
	det, err := svc.GetTaskDetail(ctx, tasksAfter[0].ID)
	if err != nil || len(det.AgentThreads) != 1 || det.AgentThreads[0].ID != thApprove.ID {
		t.Fatalf("expected thread %s attached to created task, got %+v err=%v", thApprove.ID, det.AgentThreads, err)
	}

	// 4. Cancel rejectCode -> marks canceled AND marks thread ignored so it never re-notifies!
	canceledAct, cancelMD, err := svc.CancelBotPendingAction(ctx, botInst, "owner-user-1", rejectCode)
	if err != nil {
		t.Fatalf("CancelBotPendingAction: %v", err)
	}
	if canceledAct.Status != "canceled" || !strings.Contains(cancelMD, "忽略") {
		t.Fatalf("unexpected cancel outcome: act=%+v md=%s", canceledAct, cancelMD)
	}
	// Verify rejected thread is locked out of future ListThreadsForAutoTriage queries.
	remainingThreads, err := store.ListThreadsForAutoTriage(ctx, now.AddDate(0, 0, -7), 20)
	if err != nil {
		t.Fatalf("ListThreadsForAutoTriage: %v", err)
	}
	for _, rt := range remainingThreads {
		if rt.ID == thReject.ID {
			t.Fatalf("expected rejected thread %s locked/excluded from future auto-triage, got %+v", thReject.ID, rt)
		}
	}
}
