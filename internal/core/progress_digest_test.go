package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
