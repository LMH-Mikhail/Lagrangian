package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

func TestProgressDigestDraftAIAndMCPIdempotency(t *testing.T) {
	ctx := context.Background()
	svc := setupAutoLinkTestService(t)
	store, _, err := svc.requireStore()
	if err != nil {
		t.Fatalf("requireStore: %v", err)
	}

	// Mock OpenAI-compatible LLM server for the "digest" route
	var llmCalls int32
	var failLLM atomic.Bool
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&llmCalls, 1)
		if failLLM.Load() {
			http.Error(w, `{"error":{"message":"upstream overloaded"}}`, http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{
					"message": map[string]any{
						"role":    "assistant",
						"content": "### 阶段进展\n已完成登录鉴权改造并通过单测。\n\n### 关键改动与设计决策\n采用无状态签名校验减少 DB 读写。\n\n### 当前状态与下一步\n进入联调测试阶段。\n\n### 溯源索引\n- `auth-svc` `aaaa1111`",
					},
				},
			},
		})
	}))
	defer llmSrv.Close()

	enabledTrue := true
	prof, err := svc.CreateLLMProfile(ctx, LLMProfileInput{
		Name:    "TestDigestLLM",
		Driver:  "openai_compat",
		BaseURL: llmSrv.URL + "/v1",
		Model:   "test-model",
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

	task, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:  "鉴权模块改造",
		Status: "in_progress",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	today := time.Now().Format("2006-01-02")
	nowRFC := time.Now().Format(time.RFC3339)

	// Bind 1 commit today
	if _, err := store.CreateCommitLink(ctx, domain.CommitLink{
		ID:          "c1",
		TaskID:      task.ID,
		RepoName:    "auth-svc",
		BranchName:  "feat/auth",
		SHA:         "aaaa111122223333",
		Title:       "feat: add stateless token signature verification",
		Author:      "dev",
		CommittedAt: nowRFC,
		Source:      "auto",
		CreatedAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateCommitLink: %v", err)
	}

	// 1. Daytime rule draft creates exactly 1 auto_sync entry and is idempotent
	svc.RefreshTaskAutoProgressDraft(ctx, task.ID)
	svc.RefreshTaskAutoProgressDraft(ctx, task.ID)
	entries, err := store.ListProgress(ctx, task.ID)
	if err != nil {
		t.Fatalf("ListProgress: %v", err)
	}
	if len(entries) != 1 || entries[0].Source != "auto_sync" || entries[0].DedupKey != "auto:"+today {
		t.Fatalf("expected 1 auto_sync entry with dedup_key auto:%s, got %+v", today, entries)
	}

	// 2. MCP step_key upsert stays independent and deduplicates same step_key
	p1, err := svc.AddProgress(ctx, task.ID, AddProgressInput{
		Title:      "步骤1：确认签名算法",
		Body:       "初版方案",
		OccurredOn: today,
		Source:     "mcp",
		DedupKey:   "mcp:auth-step-1",
	})
	if err != nil {
		t.Fatalf("AddProgress mcp 1: %v", err)
	}
	p2, err := svc.AddProgress(ctx, task.ID, AddProgressInput{
		Title:      "步骤1：确认签名算法（更新）",
		Body:       "改为 Ed25519",
		OccurredOn: today,
		Source:     "mcp",
		DedupKey:   "mcp:auth-step-1",
	})
	if err != nil {
		t.Fatalf("AddProgress mcp 2: %v", err)
	}
	if p1.ID != p2.ID {
		t.Fatalf("expected same ID on mcp step_key upsert, got %s vs %s", p1.ID, p2.ID)
	}

	// 3. AI semantic digest upgrades auto:today to auto_digest without touching MCP entry
	res, err := svc.DigestTaskProgress(ctx, task.ID, DigestTaskProgressInput{Date: today, Reason: "daily_cron"})
	if err != nil {
		t.Fatalf("DigestTaskProgress: %v", err)
	}
	if !res.UsedAI || res.Skipped || res.Progress == nil || res.Progress.Source != "auto_digest" {
		t.Fatalf("expected auto_digest result, got %+v", res)
	}
	if atomic.LoadInt32(&llmCalls) != 1 {
		t.Fatalf("expected 1 LLM call, got %d", atomic.LoadInt32(&llmCalls))
	}

	// Re-running without Force skips when fingerprint unchanged
	resSkip, err := svc.DigestTaskProgress(ctx, task.ID, DigestTaskProgressInput{Date: today, Reason: "daily_cron"})
	if err != nil || !resSkip.Skipped {
		t.Fatalf("expected skipped on unchanged fingerprint, got res=%+v err=%v", resSkip, err)
	}
	if atomic.LoadInt32(&llmCalls) != 1 {
		t.Fatalf("expected still 1 LLM call after skip, got %d", atomic.LoadInt32(&llmCalls))
	}

	// 4. Subsequent daytime commit must NOT overwrite AI digest with rule draft, only append pending notice
	if _, err := store.CreateCommitLink(ctx, domain.CommitLink{
		ID:          "c2",
		TaskID:      task.ID,
		RepoName:    "auth-svc",
		BranchName:  "feat/auth",
		SHA:         "bbbb222233334444",
		Title:       "test: add edge case tests",
		Author:      "dev",
		CommittedAt: nowRFC,
		Source:      "auto",
		CreatedAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateCommitLink c2: %v", err)
	}
	svc.RefreshTaskAutoProgressDraft(ctx, task.ID)
	afterDraft, err := store.GetProgressByDedupKey(ctx, task.ID, "auto:"+today)
	if err != nil {
		t.Fatalf("GetProgressByDedupKey: %v", err)
	}
	if afterDraft.Source != "auto_digest" || !strings.Contains(afterDraft.Body, "已完成登录鉴权改造") || !strings.Contains(afterDraft.Body, "后续已捕获新增工程活动") {
		t.Fatalf("expected AI body preserved with pending notice, got source=%s body=%q", afterDraft.Source, afterDraft.Body)
	}

	// 5. When LLM fails, DigestTaskProgress gracefully falls back to rule summary instead of returning error
	failLLM.Store(true)
	resFB, err := svc.DigestTaskProgress(ctx, task.ID, DigestTaskProgressInput{Date: today, Force: true, Reason: "manual"})
	if err != nil {
		t.Fatalf("expected graceful fallback, got err=%v", err)
	}
	if resFB.UsedAI || resFB.FallbackErr == "" || resFB.Progress == nil || resFB.Progress.Source != "auto_sync" {
		t.Fatalf("expected rule fallback result, got %+v", resFB)
	}

	// Verify final entry count: still exactly 2 entries (1 auto:today + 1 mcp:auth-step-1)
	finalEntries, err := store.ListProgress(ctx, task.ID)
	if err != nil {
		t.Fatalf("ListProgress final: %v", err)
	}
	if len(finalEntries) != 2 {
		t.Fatalf("expected exactly 2 progress entries (1 auto + 1 mcp), got %d: %+v", len(finalEntries), finalEntries)
	}
}

func TestUpdateProgressDetachesAutoAndDeletesAttachments(t *testing.T) {
	ctx := context.Background()
	svc := setupAutoLinkTestService(t)
	store, _, err := svc.requireStore()
	if err != nil {
		t.Fatalf("requireStore: %v", err)
	}

	task, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:  "进展编辑与附件管理测试",
		Status: "in_progress",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	today := time.Now().Format("2006-01-02")
	nowRFC := time.Now().Format(time.RFC3339)

	if _, err := store.CreateCommitLink(ctx, domain.CommitLink{
		ID:          "c-edit-1",
		TaskID:      task.ID,
		RepoName:    "demo-repo",
		BranchName:  "feat/edit",
		SHA:         "cccc111122223333",
		Title:       "feat: initial implementation",
		Author:      "dev",
		CommittedAt: nowRFC,
		Source:      "auto",
		CreatedAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateCommitLink: %v", err)
	}

	// Create auto_sync entry with auto:<today> dedup_key
	svc.RefreshTaskAutoProgressDraft(ctx, task.ID)
	autoEntry, err := store.GetProgressByDedupKey(ctx, task.ID, "auto:"+today)
	if err != nil {
		t.Fatalf("GetProgressByDedupKey: %v", err)
	}

	// Upload two attachments: one unique, one duplicated content to verify ref-count disk cleanup
	att1, err := svc.UploadAttachment(ctx, task.ID, autoEntry.ID, "notes.md", "text/markdown", strings.NewReader("# Notes\nhello"))
	if err != nil {
		t.Fatalf("UploadAttachment 1: %v", err)
	}
	_, att1Path, err := svc.GetAttachment(ctx, att1.ID)
	if err != nil {
		t.Fatalf("GetAttachment 1: %v", err)
	}
	att2, err := svc.UploadAttachment(ctx, task.ID, autoEntry.ID, "notes.md", "text/markdown", strings.NewReader("# Notes\nhello"))
	if err != nil {
		t.Fatalf("UploadAttachment 2: %v", err)
	}

	// Edit the auto_sync entry: should update fields and detach from auto_sync
	newTitle := "人工修订后的阶段进展"
	newBody := "已完成核心逻辑并补充验证结论。"
	newDate := "2026-12-08"
	updated, err := svc.UpdateProgress(ctx, task.ID, autoEntry.ID, UpdateProgressInput{
		Title:      &newTitle,
		Body:       &newBody,
		OccurredOn: &newDate,
	})
	if err != nil {
		t.Fatalf("UpdateProgress: %v", err)
	}
	if updated.Title != newTitle || updated.Body != newBody || updated.OccurredOn != newDate {
		t.Fatalf("unexpected updated fields: %+v", updated)
	}
	if updated.Source != "manual" || updated.DedupKey != "" || updated.EvidenceFingerprint != "" {
		t.Fatalf("expected manual source and cleared dedup/fingerprint, got %+v", updated)
	}

	// Subsequent auto draft refresh must NOT overwrite the manually edited entry
	svc.RefreshTaskAutoProgressDraft(ctx, task.ID)
	reloaded, err := store.GetProgress(ctx, task.ID, autoEntry.ID)
	if err != nil {
		t.Fatalf("GetProgress after refresh: %v", err)
	}
	if reloaded.Title != newTitle || reloaded.Body != newBody || reloaded.Source != "manual" {
		t.Fatalf("manual edit was overwritten: %+v", reloaded)
	}

	// Empty title derives from first line of body; both empty returns validation error
	empty := ""
	derived, err := svc.UpdateProgress(ctx, task.ID, autoEntry.ID, UpdateProgressInput{
		Title: &empty,
	})
	if err != nil {
		t.Fatalf("UpdateProgress empty title: %v", err)
	}
	if derived.Title != newBody {
		t.Fatalf("expected title derived from body %q, got %q", newBody, derived.Title)
	}
	if _, err := svc.UpdateProgress(ctx, task.ID, autoEntry.ID, UpdateProgressInput{
		Title: &empty,
		Body:  &empty,
	}); err == nil {
		t.Fatalf("expected validation error when both title and body empty")
	}

	// Delete first duplicate attachment: file should stay on disk while att2 still references it
	if err := svc.DeleteAttachment(ctx, task.ID, att1.ID); err != nil {
		t.Fatalf("DeleteAttachment 1: %v", err)
	}
	if _, err := os.Stat(att1Path); err != nil {
		t.Fatalf("expected shared attachment file to remain while still referenced: %v", err)
	}

	// Delete second attachment: file should now be removed from disk
	if err := svc.DeleteAttachment(ctx, task.ID, att2.ID); err != nil {
		t.Fatalf("DeleteAttachment 2: %v", err)
	}
	if _, err := os.Stat(att1Path); !os.IsNotExist(err) {
		t.Fatalf("expected attachment file to be unlinked when last reference deleted, err=%v", err)
	}
}

func TestProgressDigestIgnoresUnchangedRemoteLinkAndThreadSync(t *testing.T) {
	ctx := context.Background()
	svc := setupAutoLinkTestService(t)
	store, _, err := svc.requireStore()
	if err != nil {
		t.Fatalf("requireStore: %v", err)
	}

	conn, err := store.CreateConnection(ctx, domain.IntegrationConnection{
		ID:       "conn-sync-1",
		Kind:     "code_host",
		Driver:   "gitlab",
		Name:     "Test-GitLab",
		BaseURL:  "http://gitlab.local",
		AuthType: "pat",
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}

	task, err := svc.CreateTask(ctx, CreateTaskInput{Title: "已完成待验收任务", Status: "in_review"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	oldTime := time.Now().AddDate(0, 0, -10).UTC()
	now := time.Now().UTC()
	today := time.Now().Format("2006-01-02")

	// Insert an old merged MR and then poll-sync it today with identical state/title
	if _, err := store.UpsertRemoteLink(ctx, domain.RemoteLink{
		ID:           "rl-old-mr",
		TaskID:       task.ID,
		ConnectionID: conn.ID,
		RemoteKind:   "merge_request",
		RemoteKey:    "team/repo!10",
		Title:        "feat: historical MR",
		RemoteState:  "merged",
		CreatedAt:    oldTime,
		SyncedAt:     oldTime,
	}); err != nil {
		t.Fatalf("UpsertRemoteLink initial: %v", err)
	}
	polled, err := store.UpsertRemoteLink(ctx, domain.RemoteLink{
		ID:           "rl-old-mr",
		TaskID:       task.ID,
		ConnectionID: conn.ID,
		RemoteKind:   "merge_request",
		RemoteKey:    "team/repo!10",
		Title:        "feat: historical MR",
		RemoteState:  "merged",
		CreatedAt:    oldTime,
		SyncedAt:     now,
	})
	if err != nil {
		t.Fatalf("UpsertRemoteLink poll: %v", err)
	}
	if polled.StateChangedAt.Format("2006-01-02") != oldTime.Format("2006-01-02") {
		t.Fatalf("unchanged poll must preserve old StateChangedAt, got %v vs %v", polled.StateChangedAt, oldTime)
	}

	// Upsert with empty RemoteState (as auto_link does when re-linking issues from auto_runs)
	// must NOT wipe remote_state or bump StateChangedAt.
	emptyStateUpsert, err := store.UpsertRemoteLink(ctx, domain.RemoteLink{
		ID:           "rl-old-mr-dup",
		TaskID:       task.ID,
		ConnectionID: conn.ID,
		RemoteKind:   "merge_request",
		RemoteKey:    "team/repo!10",
		Title:        "feat: historical MR",
		RemoteState:  "",
		CreatedAt:    now,
		SyncedAt:     now,
	})
	if err != nil {
		t.Fatalf("UpsertRemoteLink empty state: %v", err)
	}
	if emptyStateUpsert.RemoteState != "merged" || emptyStateUpsert.StateChangedAt.Format("2006-01-02") != oldTime.Format("2006-01-02") {
		t.Fatalf("empty RemoteState upsert clobbered state or StateChangedAt: %+v", emptyStateUpsert)
	}

	// Daily cron digest must skip because no real activity happened today
	res, err := svc.DigestTaskProgress(ctx, task.ID, DigestTaskProgressInput{Date: today, Reason: "daily_cron"})
	if err != nil {
		t.Fatalf("DigestTaskProgress: %v", err)
	}
	if !res.Skipped {
		t.Fatalf("expected daily_cron digest to skip when only synced_at changed, got %+v", res)
	}

	// Real state transition today updates StateChangedAt and triggers digest
	changed, err := store.UpsertRemoteLink(ctx, domain.RemoteLink{
		ID:           "rl-old-mr",
		TaskID:       task.ID,
		ConnectionID: conn.ID,
		RemoteKind:   "merge_request",
		RemoteKey:    "team/repo!10",
		Title:        "feat: historical MR",
		RemoteState:  "closed",
		CreatedAt:    oldTime,
		SyncedAt:     now,
	})
	if err != nil {
		t.Fatalf("UpsertRemoteLink state change: %v", err)
	}
	if localDateOfRFC3339("", changed.StateChangedAt) != today {
		t.Fatalf("expected StateChangedAt updated to today %s on state change, got %v", today, changed.StateChangedAt)
	}
	res2, err := svc.DigestTaskProgress(ctx, task.ID, DigestTaskProgressInput{Date: today, Reason: "daily_cron"})
	if err != nil {
		t.Fatalf("DigestTaskProgress after real change: %v", err)
	}
	if res2.Skipped || res2.Progress == nil {
		t.Fatalf("expected digest to run after real remote_state change, got %+v", res2)
	}
}

func TestProgressDigestAutoDraftDisabledSkipsRuleDraft(t *testing.T) {
	ctx := context.Background()
	svc := setupAutoLinkTestService(t)
	store, _, err := svc.requireStore()
	if err != nil {
		t.Fatalf("requireStore: %v", err)
	}

	// Disable daytime rule-based auto_draft while keeping AI digest enabled
	pd := svc.Config().ProgressDigest
	pd.Enabled = true
	pd.AutoDraft = false
	if _, err := svc.UpdateSystemConfig(SystemConfigPatch{ProgressDigest: &pd}); err != nil {
		t.Fatalf("UpdateSystemConfig: %v", err)
	}

	task, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:  "关闭自动草稿仅保留AI提炼",
		Status: "in_progress",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	today := time.Now().Format("2006-01-02")
	nowRFC := time.Now().Format(time.RFC3339)

	if _, err := store.CreateCommitLink(ctx, domain.CommitLink{
		ID:          "c-nodraft-1",
		TaskID:      task.ID,
		RepoName:    "demo-repo",
		BranchName:  "feat/no-draft",
		SHA:         "dddd111122223333",
		Title:       "feat: decouple auto_draft from AI digest",
		Author:      "dev",
		CommittedAt: nowRFC,
		Source:      "auto",
		CreatedAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateCommitLink: %v", err)
	}

	// 1. RefreshTaskAutoProgressDraft must not write any auto_sync draft
	svc.RefreshTaskAutoProgressDraft(ctx, task.ID)
	entries, err := store.ListProgress(ctx, task.ID)
	if err != nil {
		t.Fatalf("ListProgress: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected 0 progress entries when auto_draft=false, got %+v", entries)
	}

	// 2. When no LLM is available, DigestTaskProgress must skip instead of writing an auto_sync fallback
	resNoLLM, err := svc.DigestTaskProgress(ctx, task.ID, DigestTaskProgressInput{Date: today, Reason: "daily_cron"})
	if err != nil {
		t.Fatalf("DigestTaskProgress without LLM: %v", err)
	}
	if !resNoLLM.Skipped || resNoLLM.UsedAI || resNoLLM.Progress != nil {
		t.Fatalf("expected skipped without fallback draft when auto_draft=false, got %+v", resNoLLM)
	}
	entries, err = store.ListProgress(ctx, task.ID)
	if err != nil {
		t.Fatalf("ListProgress after failed digest: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected still 0 progress entries after LLM failure with auto_draft=false, got %+v", entries)
	}

	// 3. When LLM is configured and succeeds, AI digest still writes auto_digest normally
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{
					"message": map[string]any{
						"role":    "assistant",
						"content": "### 阶段进展\n已完成独立开关拆分。",
					},
				},
			},
		})
	}))
	defer llmSrv.Close()

	enabledTrue := true
	prof, err := svc.CreateLLMProfile(ctx, LLMProfileInput{
		Name:    "TestDigestOnlyLLM",
		Driver:  "openai_compat",
		BaseURL: llmSrv.URL + "/v1",
		Model:   "test-model",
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

	resAI, err := svc.DigestTaskProgress(ctx, task.ID, DigestTaskProgressInput{Date: today, Reason: "daily_cron"})
	if err != nil {
		t.Fatalf("DigestTaskProgress with LLM: %v", err)
	}
	if resAI.Skipped || !resAI.UsedAI || resAI.Progress == nil || resAI.Progress.Source != "auto_digest" {
		t.Fatalf("expected auto_digest when LLM succeeds with auto_draft=false, got %+v", resAI)
	}

	// 4. Multiple daily_times slots: second slot on same day skips if unchanged, and updates the same auto:<today> entry in place when new activity arrives
	pd.DailyTimes = []string{"12:00", "18:30"}
	updatedCfg, err := svc.UpdateSystemConfig(SystemConfigPatch{ProgressDigest: &pd})
	if err != nil {
		t.Fatalf("UpdateSystemConfig daily_times: %v", err)
	}
	if !updatedCfg.ProgressDigest.MatchesTime("12:00") || !updatedCfg.ProgressDigest.MatchesTime("18:30") {
		t.Fatalf("expected both 12:00 and 18:30 matched, got %+v", updatedCfg.ProgressDigest)
	}
	resUnchanged, err := svc.DigestTaskProgress(ctx, task.ID, DigestTaskProgressInput{Date: today, Reason: "daily_cron"})
	if err != nil || !resUnchanged.Skipped {
		t.Fatalf("expected second slot with no new activity to skip, got res=%+v err=%v", resUnchanged, err)
	}
	if _, err := store.CreateCommitLink(ctx, domain.CommitLink{
		ID:          "c-nodraft-2",
		TaskID:      task.ID,
		RepoName:    "demo-repo",
		BranchName:  "feat/no-draft",
		SHA:         "eeee111122223333",
		Title:       "feat: support multiple daily digest schedules",
		Author:      "dev",
		CommittedAt: nowRFC,
		Source:      "auto",
		CreatedAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateCommitLink second: %v", err)
	}
	resUpdated, err := svc.DigestTaskProgress(ctx, task.ID, DigestTaskProgressInput{Date: today, Reason: "daily_cron"})
	if err != nil || resUpdated.Skipped || !resUpdated.UsedAI || resUpdated.Progress == nil {
		t.Fatalf("expected second slot with new activity to update in place, got res=%+v err=%v", resUpdated, err)
	}
	if resUpdated.Progress.ID != resAI.Progress.ID {
		t.Fatalf("expected in-place update of same progress ID %s, got %s", resAI.Progress.ID, resUpdated.Progress.ID)
	}
	entries, err = store.ListProgress(ctx, task.ID)
	if err != nil {
		t.Fatalf("ListProgress final: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected still exactly 1 progress entry after multi-slot update, got %d", len(entries))
	}
}
