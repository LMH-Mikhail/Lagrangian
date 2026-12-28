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

func TestRetentionHostToolchainAndTempCacheCleanup(t *testing.T) {
	ctx := context.Background()
	svc := setupPhase1BotTestService(t)
	st, _, err := svc.requireStore()
	if err != nil {
		t.Fatalf("requireStore: %v", err)
	}

	tmp := t.TempDir()
	goCacheDir := filepath.Join(tmp, "go-build")
	tempDir := filepath.Join(tmp, "T")
	cloneDir := filepath.Join(tmp, "X", "com.google.Chrome.code_sign_clone")
	for _, d := range []string{goCacheDir, tempDir, cloneDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Populate 2 KiB in mock go-build cache (with unitBytes = 1024, threshold 1 => 1 KiB)
	_ = os.WriteFile(filepath.Join(goCacheDir, "obj1.a"), make([]byte, 2048), 0o644)

	oldTime := time.Now().AddDate(0, 0, -5)
	oldGoTmp := filepath.Join(tempDir, "go-build12345")
	oldPW := filepath.Join(tempDir, "playwright_chromiumdev_profile-abc")
	oldUnrelated := filepath.Join(tempDir, "user-important-dir")
	freshGoTmp := filepath.Join(tempDir, "go-build-fresh")
	oldClone := filepath.Join(cloneDir, "code_sign_clone.old1")
	for _, d := range []string{oldGoTmp, oldPW, oldUnrelated, freshGoTmp, oldClone} {
		_ = os.MkdirAll(d, 0o755)
		_ = os.WriteFile(filepath.Join(d, "f.dat"), make([]byte, 512), 0o644)
	}
	for _, d := range []string{oldGoTmp, oldPW, oldUnrelated, oldClone} {
		_ = os.Chtimes(d, oldTime, oldTime)
	}

	origCacheFn := resolveHostToolchainCacheDirs
	origTempFn := resolveHostTempRuntimeTargets
	origUnit := hostToolchainCacheUnitBytes
	resolveHostToolchainCacheDirs = func() []hostCacheDirSpec {
		return []hostCacheDirSpec{{name: "go-build", path: goCacheDir}}
	}
	resolveHostTempRuntimeTargets = func() (string, string) {
		return tempDir, cloneDir
	}
	hostToolchainCacheUnitBytes = 1024
	defer func() {
		resolveHostToolchainCacheDirs = origCacheFn
		resolveHostTempRuntimeTargets = origTempFn
		hostToolchainCacheUnitBytes = origUnit
	}()

	rc := config.DefaultRetentionConfig()
	rc.ToolchainCacheMaxGB = 1
	rc.TempRuntimeCacheDays = 3
	if _, err := svc.UpdateSystemConfig(SystemConfigPatch{Retention: &rc}); err != nil {
		t.Fatalf("UpdateSystemConfig: %v", err)
	}

	// 1. Active running auto-run MUST cause both host cache cleanups to skip safely.
	task, err := svc.CreateTask(ctx, CreateTaskInput{Title: "活跃任务缓存保护测试", Status: "in_progress"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	now := time.Now().UTC()
	if _, err := st.CreateAutoRun(ctx, domain.AutoRun{
		ID: "run-active-guard", TaskID: task.ID, Status: "running", TemplateID: "bugfix", CreatedAt: now, UpdatedAt: now,
	}, nil); err != nil {
		t.Fatalf("CreateAutoRun: %v", err)
	}
	repBlocked, err := svc.RunRetentionCleanup(ctx, "manual")
	if err != nil {
		t.Fatalf("RunRetentionCleanup while active: %v", err)
	}
	if _, err := os.Stat(filepath.Join(goCacheDir, "obj1.a")); err != nil {
		t.Fatalf("go-build cache must not be deleted while auto_run is running")
	}
	if _, err := os.Stat(oldGoTmp); err != nil {
		t.Fatalf("temp dir must not be deleted while auto_run is running")
	}
	_ = repBlocked

	// Mark active run finished so cleanup proceeds.
	_, _ = st.UpdateAutoRun(ctx, "run-active-guard", func(r *domain.AutoRun) error {
		r.Status = "succeeded"
		return nil
	})

	// 2. Preview (dry-run) must count without deleting.
	prev, err := svc.PreviewRetentionCleanup(ctx)
	if err != nil {
		t.Fatalf("PreviewRetentionCleanup: %v", err)
	}
	pMap := map[string]domain.RetentionCleanupItem{}
	for _, it := range prev.Items {
		pMap[it.Key] = it
	}
	if pMap["host_toolchain_caches"].Count != 1 || pMap["host_toolchain_caches"].FreedBytes < 2048 {
		t.Fatalf("unexpected toolchain preview: %+v", pMap["host_toolchain_caches"])
	}
	if pMap["host_temp_runtime_caches"].Count != 3 {
		t.Fatalf("expected 3 expired temp entries in preview (oldGoTmp+oldPW+oldClone), got %+v", pMap["host_temp_runtime_caches"])
	}

	// 3. Real cleanup removes expired managed temp dirs & toolchain cache contents, preserving unrelated & fresh dirs.
	rep, err := svc.RunRetentionCleanup(ctx, "manual")
	if err != nil {
		t.Fatalf("RunRetentionCleanup: %v", err)
	}
	rMap := map[string]domain.RetentionCleanupItem{}
	for _, it := range rep.Items {
		rMap[it.Key] = it
	}
	if rMap["host_toolchain_caches"].Count != 1 || rMap["host_temp_runtime_caches"].Count != 3 {
		t.Fatalf("unexpected real cleanup counts: toolchain=%+v temp=%+v", rMap["host_toolchain_caches"], rMap["host_temp_runtime_caches"])
	}
	if _, err := os.Stat(goCacheDir); err != nil {
		t.Fatalf("goCacheDir parent must remain intact")
	}
	if entries, _ := os.ReadDir(goCacheDir); len(entries) != 0 {
		t.Fatalf("expected goCacheDir emptied, got %d entries", len(entries))
	}
	for _, gone := range []string{oldGoTmp, oldPW, oldClone} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected %s removed", gone)
		}
	}
	for _, kept := range []string{oldUnrelated, freshGoTmp} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected %s preserved: %v", kept, err)
		}
	}
}
