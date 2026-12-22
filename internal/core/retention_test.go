package core

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/config"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

func setupRetentionTestService(t *testing.T) (*Service, *storage.Store, string) {
	t.Helper()
	svc := setupPhase1BotTestService(t)
	st, cfg, err := svc.requireStore()
	if err != nil {
		t.Fatalf("requireStore: %v", err)
	}
	return svc, st, cfg.Storage.DataDir
}

func TestMemoryCacheEviction_TTLAndHardCap(t *testing.T) {
	svc, _, _ := setupRetentionTestService(t)
	base := time.Now().UTC()

	// 1. Insert 5010 entries into autoLinkSettledAt (5 expired + 5005 fresh) -> hard cap 5000 must evict expired + oldest 5
	for i := 0; i < 5; i++ {
		svc.markAutoLinkSettledAt(fmt.Sprintf("expired-%d", i), base.Add(-7*time.Hour))
	}
	for i := 0; i < 5005; i++ {
		svc.markAutoLinkSettledAt(fmt.Sprintf("fresh-%04d", i), base.Add(time.Duration(i)*time.Millisecond))
	}
	svc.autoLinkCacheMu.RLock()
	gotLen := len(svc.autoLinkSettledAt)
	_, hasOldestFresh := svc.autoLinkSettledAt["fresh-0000"]
	_, hasNewestFresh := svc.autoLinkSettledAt["fresh-5004"]
	svc.autoLinkCacheMu.RUnlock()

	if gotLen > autoLinkSettledMaxEntries {
		t.Fatalf("expected autoLinkSettledAt len <= %d, got %d", autoLinkSettledMaxEntries, gotLen)
	}
	if hasOldestFresh {
		t.Fatalf("expected oldest entry fresh-0000 to be evicted when exceeding cap")
	}
	if !hasNewestFresh {
		t.Fatalf("expected newest entry fresh-5004 to be retained")
	}

	// 2. Populate expired cronExecuted, llmCooldownUntil, codeHostUserCache
	svc.claimCronSlot("cron-old", base.Add(-3*time.Hour))
	svc.claimCronSlot("cron-fresh", base.Add(-10*time.Minute))
	svc.llmCooldownMu.Lock()
	svc.llmCooldownUntil = map[string]time.Time{
		"p-expired": base.Add(-1 * time.Minute),
		"p-active":  base.Add(5 * time.Minute),
	}
	svc.llmCooldownMu.Unlock()
	svc.autoLinkCacheMu.Lock()
	svc.codeHostUserCache = map[string]cachedCodeHostUser{
		"c-expired": {user: components.CodeHostUser{Username: "old"}, loadedAt: base.Add(-20 * time.Minute)},
		"c-fresh":   {user: components.CodeHostUser{Username: "new"}, loadedAt: base.Add(-1 * time.Minute)},
	}
	svc.autoLinkCacheMu.Unlock()

	ev := svc.EvictExpiredMemoryCaches(base)
	if ev.CronExecutedRemoved != 1 {
		t.Fatalf("expected 1 expired cron slot removed, got %+v", ev)
	}
	if ev.LLMCooldownRemoved != 1 {
		t.Fatalf("expected 1 expired llm cooldown removed, got %+v", ev)
	}
	if ev.CodeHostUserRemoved != 1 {
		t.Fatalf("expected 1 expired codehost user removed, got %+v", ev)
	}
	if !svc.claimCronSlot("cron-old", base) {
		t.Fatalf("expected evicted cron-old slot to be re-claimable")
	}
	if svc.claimCronSlot("cron-fresh", base) {
		t.Fatalf("expected fresh cron-fresh slot to remain claimed")
	}
}

func TestRetentionCleanup_PreviewAndSafeDefaults(t *testing.T) {
	svc, st, dataDir := setupRetentionTestService(t)
	ctx := context.Background()

	// Seed a task (core asset - never pruned)
	task, err := svc.CreateTask(ctx, CreateTaskInput{Title: "Core Asset Task", Status: "in_progress"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	// Seed bot + sent outbox + pending outbox
	botInst, err := svc.CreateBotInstance(ctx, BotInstanceInput{Name: "TestBot", Driver: "generic_webhook", Roles: []string{"report"}})
	if err != nil {
		t.Fatalf("CreateBotInstance: %v", err)
	}
	oldTime := time.Now().UTC().AddDate(0, 0, -45)
	oldMsg, _, err := st.EnqueueOutboxMessage(ctx, domain.OutboxMessage{
		ID: "ob-old", BotID: botInst.ID, Role: "report", Title: "old", ContentMD: "old", Status: "sent",
	})
	if err != nil {
		t.Fatalf("EnqueueOutboxMessage old: %v", err)
	}
	if err := st.MarkOutboxSent(ctx, oldMsg.ID, 1); err != nil {
		t.Fatalf("MarkOutboxSent: %v", err)
	}
	if _, _, err := st.EnqueueOutboxMessage(ctx, domain.OutboxMessage{
		ID: "ob-pending", BotID: botInst.ID, Role: "report", Title: "pending", ContentMD: "pending", Status: "pending",
	}); err != nil {
		t.Fatalf("EnqueueOutboxMessage pending: %v", err)
	}

	// Seed succeeded + failed local runs with worktrees & artifacts
	wtSucc := filepath.Join(dataDir, "worktrees", "run-succ-old")
	wtFail := filepath.Join(dataDir, "worktrees", "run-fail-old")
	wtOrphan := filepath.Join(dataDir, "worktrees", "orphan-wt-old")
	artSucc := filepath.Join(dataDir, "run-artifacts", "run-succ-old")
	artActive := filepath.Join(dataDir, "run-artifacts", "run-active")
	for _, d := range []string{wtSucc, wtFail, wtOrphan, artSucc, artActive} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
		if err := os.WriteFile(filepath.Join(d, "evidence.png"), []byte("png-bytes-123456"), 0o644); err != nil {
			t.Fatalf("write file: %v", err)
		}
	}
	_ = os.Chtimes(wtOrphan, oldTime, oldTime)
	_ = os.Chtimes(artSucc, oldTime, oldTime)

	finishedOld := oldTime
	if _, err := st.CreateAutoRun(ctx, domain.AutoRun{
		ID: "run-succ-old", TaskID: task.ID, TemplateID: "feature", ExecutionMode: "local_runner",
		Status: "succeeded", WorktreePath: wtSucc, OutputMD: "![shot](evidence.png)", FinishedAt: &finishedOld,
	}, []string{"execute"}); err != nil {
		t.Fatalf("CreateAutoRun succ: %v", err)
	}
	if _, err := st.CreateAutoRun(ctx, domain.AutoRun{
		ID: "run-fail-old", TaskID: task.ID, TemplateID: "feature", ExecutionMode: "local_runner",
		Status: "failed", WorktreePath: wtFail, FinishedAt: &finishedOld,
	}, []string{"execute"}); err != nil {
		t.Fatalf("CreateAutoRun fail: %v", err)
	}
	if _, err := st.CreateAutoRun(ctx, domain.AutoRun{
		ID: "run-active", TaskID: task.ID, TemplateID: "feature", ExecutionMode: "local_runner",
		Status: "running", WorktreePath: "",
	}, []string{"execute"}); err != nil {
		t.Fatalf("CreateAutoRun active: %v", err)
	}
	for _, id := range []string{"run-succ-old", "run-fail-old"} {
		if _, err := st.UpdateAutoRun(ctx, id, func(r *domain.AutoRun) error {
			r.FinishedAt = &finishedOld
			return nil
		}); err != nil {
			t.Fatalf("UpdateAutoRun %s: %v", id, err)
		}
	}

	// Seed 2 agent threads (1 linked to task, 1 unlinked)
	if err := st.UpsertWorkstation(ctx, domain.WorkstationNode{ID: "ws-1", Name: "Local", OS: "darwin", Mode: "local_direct"}); err != nil {
		t.Fatalf("UpsertWorkstation: %v", err)
	}
	linkedTh, _, _, err := st.UpsertAgentThreadWithEvidence(ctx, domain.AgentThread{
		ID: "th-linked", WorkstationID: "ws-1", Source: "codex", ExternalID: "ext-1", Title: "Linked Old",
		StartedAt: oldTime, UpdatedAt: oldTime, SyncedAt: oldTime,
	}, nil, nil)
	if err != nil {
		t.Fatalf("UpsertAgentThread linked: %v", err)
	}
	if err := st.LinkTaskAgentThread(ctx, task.ID, linkedTh.ID); err != nil {
		t.Fatalf("LinkTaskAgentThread: %v", err)
	}
	if _, _, _, err := st.UpsertAgentThreadWithEvidence(ctx, domain.AgentThread{
		ID: "th-unlinked", WorkstationID: "ws-1", Source: "codex", ExternalID: "ext-2", Title: "Unlinked Old",
		StartedAt: oldTime, UpdatedAt: oldTime, SyncedAt: oldTime,
	}, nil, nil); err != nil {
		t.Fatalf("UpsertAgentThread unlinked: %v", err)
	}

	// 1. Dry-Run Preview with default safe config must NOT delete anything on disk
	preview, err := svc.PreviewRetentionCleanup(ctx)
	if err != nil {
		t.Fatalf("PreviewRetentionCleanup: %v", err)
	}
	if !preview.DryRun {
		t.Fatalf("expected DryRun=true")
	}
	if _, err := os.Stat(wtSucc); err != nil {
		t.Fatalf("preview must not delete wtSucc: %v", err)
	}
	if _, err := os.Stat(artSucc); err != nil {
		t.Fatalf("preview must not delete artSucc: %v", err)
	}

	itemByKey := map[string]domain.RetentionCleanupItem{}
	for _, it := range preview.Items {
		itemByKey[it.Key] = it
	}
	if itemByKey["succeeded_worktrees"].Count != 1 {
		t.Fatalf("expected 1 stale succeeded worktree in preview, got %+v", itemByKey["succeeded_worktrees"])
	}
	if itemByKey["failed_worktrees"].Enabled || itemByKey["failed_worktrees"].Count != 0 {
		t.Fatalf("expected failed_worktrees disabled by default, got %+v", itemByKey["failed_worktrees"])
	}
	if itemByKey["run_artifacts"].Count != 2 { // artSucc + wtOrphan
		t.Fatalf("expected 2 artifact/orphan dirs in preview, got %+v", itemByKey["run_artifacts"])
	}
	if itemByKey["unlinked_agent_threads"].Enabled {
		t.Fatalf("expected unlinked_agent_threads disabled by default")
	}

	// 2. Run actual cleanup with safe defaults
	rep, err := svc.RunRetentionCleanup(ctx, "manual")
	if err != nil {
		t.Fatalf("RunRetentionCleanup: %v", err)
	}
	if rep.DryRun {
		t.Fatalf("expected DryRun=false")
	}
	if _, err := os.Stat(wtSucc); !os.IsNotExist(err) {
		t.Fatalf("expected wtSucc to be cleaned")
	}
	if _, err := os.Stat(wtFail); err != nil {
		t.Fatalf("expected wtFail to be preserved by default: %v", err)
	}
	if _, err := os.Stat(wtOrphan); !os.IsNotExist(err) {
		t.Fatalf("expected orphan worktree to be removed")
	}
	if _, err := os.Stat(artActive); err != nil {
		t.Fatalf("expected active run artifacts to be preserved: %v", err)
	}
	// Pending outbox still intact
	obs, _ := st.ListOutboxMessages(ctx, "", 20)
	foundPending := false
	for _, o := range obs {
		if o.ID == "ob-pending" {
			foundPending = true
		}
	}
	if !foundPending {
		t.Fatalf("expected pending outbox message preserved")
	}

	// 3. Enable optional history retention (unlinked_agent_threads_days=30, failed_worktree_days=30)
	rc := config.DefaultRetentionConfig()
	rc.UnlinkedAgentThreadsDays = 30
	rc.FailedWorktreeDays = 30
	if _, err := svc.UpdateSystemConfig(SystemConfigPatch{Retention: &rc}); err != nil {
		t.Fatalf("UpdateSystemConfig retention: %v", err)
	}
	rep2, err := svc.RunRetentionCleanup(ctx, "manual")
	if err != nil {
		t.Fatalf("RunRetentionCleanup 2: %v", err)
	}
	item2 := map[string]domain.RetentionCleanupItem{}
	for _, it := range rep2.Items {
		item2[it.Key] = it
	}
	if item2["unlinked_agent_threads"].Count != 1 {
		t.Fatalf("expected 1 unlinked agent thread pruned, got %+v", item2["unlinked_agent_threads"])
	}
	if item2["failed_worktrees"].Count != 1 {
		t.Fatalf("expected 1 failed worktree pruned when enabled, got %+v", item2["failed_worktrees"])
	}
	// Linked thread MUST survive!
	if _, err := st.GetAgentThreadDetail(ctx, linkedTh.ID); err != nil {
		t.Fatalf("task-linked agent thread must never be pruned: %v", err)
	}
	if _, err := os.Stat(wtFail); !os.IsNotExist(err) {
		t.Fatalf("expected wtFail cleaned when failed_worktree_days=30")
	}

	// 4. StorageStats returns populated tables, dirs, and last_cleanup
	stats, err := svc.GetStorageStats(ctx)
	if err != nil {
		t.Fatalf("GetStorageStats: %v", err)
	}
	if len(stats.Tables) == 0 || len(stats.Directories) == 0 || stats.LastCleanup == nil {
		t.Fatalf("expected populated storage stats & last_cleanup, got %+v", stats)
	}
}
