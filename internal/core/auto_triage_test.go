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
		if tk.Title == "日常排查与临时支持" {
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
