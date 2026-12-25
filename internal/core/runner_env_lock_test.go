package core

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

func TestEnvLockCoordinatorFIFOForceReleaseAndValidation(t *testing.T) {
	ctx := context.Background()
	svc := setupAutoLinkTestService(t)
	store, _, err := svc.requireStore()
	if err != nil {
		t.Fatalf("requireStore: %v", err)
	}

	task, err := svc.CreateTask(ctx, CreateTaskInput{Title: "环境锁测试任务", Status: "in_progress"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	enabledTrue := true
	agRunner, err := svc.CreateAgentRunner(ctx, AgentRunnerInput{
		Name:            "MockRunner",
		Driver:          "generic_cli",
		ExecutionMode:   "local_runner",
		CommandTemplate: `echo "{prompt}"`,
		Enabled:         &enabledTrue,
	})
	if err != nil {
		t.Fatalf("CreateAgentRunner: %v", err)
	}

	// 1. Enqueue validation rejects require_env_lock without step key or target_env
	_, err = svc.EnqueueAutoRun(ctx, EnqueueAutoRunInput{
		TaskID:   task.ID,
		RunnerID: agRunner.ID,
		Goal:     "缺少目标环境校验",
		Contract: domain.RunContract{
			WorkspaceMode: "readonly",
			Steps: []domain.WorkflowStep{
				{ID: "s1", Name: "部署验收", Kind: "agent_prompt", RequireEnvLock: true, Enabled: true},
			},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "目标环境") {
		t.Fatalf("expected validation error for missing target_env, got err=%v", err)
	}

	// 2. Acquire + re-entrant acquire + FIFO waiter + ForceRelease wakes waiter
	key, _, err := svc.AcquireEnvLock(ctx, "staging-a", "run-1", "6. 镜像验收", "exclusive", nil)
	if err != nil || key != "staging-a" {
		t.Fatalf("AcquireEnvLock run-1: key=%q err=%v", key, err)
	}
	// Same run_id can re-enter immediately
	if _, _, err := svc.AcquireEnvLock(ctx, "staging-a", "run-1", "6. 镜像验收 (恢复)", "exclusive", nil); err != nil {
		t.Fatalf("expected re-entrant acquire for run-1 to succeed: %v", err)
	}

	// Start run-2 waiting in background
	waitingNotified := make(chan string, 1)
	run2Acquired := make(chan error, 1)
	go func() {
		_, _, aerr := svc.AcquireEnvLock(ctx, "staging-a", "run-2", "6. 镜像验收", "exclusive", func(holder domain.EnvLockRecord) {
			select {
			case waitingNotified <- holder.HolderRunID:
			default:
			}
		})
		run2Acquired <- aerr
	}()

	select {
	case h := <-waitingNotified:
		if h != "run-1" {
			t.Fatalf("expected holder run-1, got %q", h)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for run-2 onWaiting callback")
	}

	locks, err := svc.ListEnvLocks(ctx)
	if err != nil || len(locks) != 1 || len(locks[0].Waiters) != 1 || locks[0].Waiters[0].RunID != "run-2" {
		t.Fatalf("expected 1 active lock with 1 waiter run-2, got locks=%+v err=%v", locks, err)
	}

	// Force release should immediately wake run-2
	released, err := svc.ForceReleaseEnvLock(ctx, "staging-a")
	if err != nil || !released {
		t.Fatalf("ForceReleaseEnvLock: released=%v err=%v", released, err)
	}
	select {
	case aerr := <-run2Acquired:
		if aerr != nil {
			t.Fatalf("run-2 acquire after force release failed: %v", aerr)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for run-2 to acquire after force release")
	}

	// 3. Startup cleanup retains locks held by waiting_input runs and cleans stale locks
	// Create a waiting_input run holding "env-keep", while run-2 is non-existent (stale)
	keepRun, err := store.CreateAutoRun(ctx, domain.AutoRun{
		ID:            "run-waiting-keep",
		TaskID:        task.ID,
		TemplateID:    "custom",
		RunnerID:      agRunner.ID,
		ExecutionMode: "local_runner",
		Status:        "waiting_input",
		CreatedAt:     time.Now().UTC(),
		UpdatedAt:     time.Now().UTC(),
	}, nil)
	if err != nil {
		t.Fatalf("CreateAutoRun: %v", err)
	}
	if _, _, err := svc.AcquireEnvLock(ctx, "env-keep", keepRun.Run.ID, "6. 验收", "exclusive", nil); err != nil {
		t.Fatalf("AcquireEnvLock env-keep: %v", err)
	}
	cleaned := svc.CleanupStaleEnvLocks(ctx)
	if cleaned != 1 {
		t.Fatalf("expected 1 stale lock cleaned (run-2), got %d", cleaned)
	}
	remaining, err := svc.ListEnvLocks(ctx)
	if err != nil || len(remaining) != 1 || remaining[0].EnvKey != "env-keep" {
		t.Fatalf("expected only env-keep retained after cleanup, got %+v err=%v", remaining, err)
	}
}

func TestEnvLockDeadlockBreakWhenConcurrencySlotsFull(t *testing.T) {
	ctx := context.Background()
	svc := setupAutoLinkTestService(t)
	store, _, err := svc.requireStore()
	if err != nil {
		t.Fatalf("requireStore: %v", err)
	}

	// Enable runner with tight concurrency = 1 so a single running waiter fills all slots.
	svc.mu.Lock()
	svc.cfg.Components.Runner.Enabled = true
	svc.cfg.Components.Runner.MaxConcurrent = 1
	svc.mu.Unlock()

	task, err := svc.CreateTask(ctx, CreateTaskInput{Title: "环境锁死锁回归测试", Status: "in_progress"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	enabledTrue := true
	maxOne := 1
	agRunner, err := svc.CreateAgentRunner(ctx, AgentRunnerInput{
		Name:            "DeadlockTestRunner",
		Driver:          "generic_cli",
		ExecutionMode:   "local_runner",
		CommandTemplate: `echo "done"`,
		MaxConcurrent:   &maxOne,
		Enabled:         &enabledTrue,
	})
	if err != nil {
		t.Fatalf("CreateAgentRunner: %v", err)
	}

	now := time.Now().UTC()
	// 1. Run A paused in waiting_input while holding staging-deadlock lock.
	runA, err := store.CreateAutoRun(ctx, domain.AutoRun{
		ID:            "run-lock-holder",
		TaskID:        task.ID,
		TemplateID:    "custom",
		RunnerID:      agRunner.ID,
		ExecutionMode: "local_runner",
		Status:        "waiting_input",
		ScheduleMode:  "immediate",
		Contract: domain.RunContract{
			WorkspaceMode:     "readonly",
			StepExecutionMode: "per_step",
			TargetEnv:         "staging-deadlock",
			Steps: []domain.WorkflowStep{
				{ID: "s1", Name: "复现", Kind: "shell_cmd", Commands: []string{"echo resumed-ok"}, RequireEnvLock: true, Enabled: true},
			},
		},
		CreatedAt: now,
		UpdatedAt: now,
	}, nil)
	if err != nil {
		t.Fatalf("CreateAutoRun A: %v", err)
	}
	if _, _, err := svc.AcquireEnvLock(ctx, "staging-deadlock", runA.Run.ID, "复现", "exclusive", nil); err != nil {
		t.Fatalf("AcquireEnvLock A: %v", err)
	}
	dec, err := store.CreateAutoRunDecision(ctx, domain.AutoRunDecision{
		RunID:      runA.Run.ID,
		TaskID:     task.ID,
		StageSeq:   1,
		StageName:  "复现",
		Question:   "是否继续收口？",
		Options:    []string{"继续收口"},
		Status:     "notified",
		NotifiedAt: &now,
	})
	if err != nil {
		t.Fatalf("CreateAutoRunDecision: %v", err)
	}

	// 2. Run B occupies the ONLY concurrency slot (active == max_concurrent == 1) and blocks waiting on staging-deadlock.
	runB, err := store.CreateAutoRun(ctx, domain.AutoRun{
		ID:            "run-slot-blocker",
		TaskID:        task.ID,
		TemplateID:    "custom",
		RunnerID:      agRunner.ID,
		ExecutionMode: "local_runner",
		Status:        "running",
		ScheduleMode:  "immediate",
		Contract:      domain.RunContract{WorkspaceMode: "readonly", TargetEnv: "staging-deadlock"},
		CreatedAt:     now.Add(time.Second),
		UpdatedAt:     now.Add(time.Second),
	}, nil)
	if err != nil {
		t.Fatalf("CreateAutoRun B: %v", err)
	}
	runBGotLock := make(chan error, 1)
	go func() {
		_, _, aerr := svc.AcquireEnvLock(ctx, "staging-deadlock", runB.Run.ID, "复现", "exclusive", nil)
		runBGotLock <- aerr
	}()

	// 3. Also create a normal queued Run C (does NOT hold any lock) to confirm normal runs still respect max_concurrent.
	runC, err := store.CreateAutoRun(ctx, domain.AutoRun{
		ID:            "run-normal-queued",
		TaskID:        task.ID,
		TemplateID:    "custom",
		RunnerID:      agRunner.ID,
		ExecutionMode: "local_runner",
		Status:        "queued",
		ScheduleMode:  "immediate",
		Contract:      domain.RunContract{WorkspaceMode: "readonly"},
		CreatedAt:     now.Add(2 * time.Second),
		UpdatedAt:     now.Add(2 * time.Second),
	}, nil)
	if err != nil {
		t.Fatalf("CreateAutoRun C: %v", err)
	}

	// Answering decision for lock-holder A must immediately break the deadlock even though active == max_concurrent.
	if _, _, err := svc.AnswerAutoRunDecision(ctx, dec.ShortCode, "继续收口", "web", false); err != nil {
		t.Fatalf("AnswerAutoRunDecision: %v", err)
	}

	// Run A should complete and release staging-deadlock, waking Run B.
	select {
	case bErr := <-runBGotLock:
		if bErr != nil {
			t.Fatalf("expected run B to acquire staging-deadlock after run A resumed, got %v", bErr)
		}
	case <-time.After(8 * time.Second):
		detA, _ := store.GetAutoRunDetail(ctx, runA.Run.ID)
		t.Fatalf("deadlock not broken: run B timed out waiting for lock; runA status=%q err=%q", detA.Run.Status, detA.Run.ErrorMsg)
	}

	// Verify Run A reached terminal succeeded and normal queued Run C remained queued while Run B still held the slot.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		detA, _ := store.GetAutoRunDetail(ctx, runA.Run.ID)
		if detA.Run.Status == "succeeded" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	detA, _ := store.GetAutoRunDetail(ctx, runA.Run.ID)
	if detA.Run.Status != "succeeded" {
		t.Fatalf("expected run A succeeded after deadlock-break resume, got status=%q err=%q", detA.Run.Status, detA.Run.ErrorMsg)
	}
	detC, _ := store.GetAutoRunDetail(ctx, runC.Run.ID)
	if detC.Run.Status != "queued" {
		t.Fatalf("expected non-lock-holding run C to remain queued while slot is full, got status=%q", detC.Run.Status)
	}

	// 4. Also verify dispatchLocalAutoRuns breaks deadlock if a lock-holder is already in queued state.
	runD, err := store.CreateAutoRun(ctx, domain.AutoRun{
		ID:            "run-queued-lock-holder",
		TaskID:        task.ID,
		TemplateID:    "custom",
		RunnerID:      agRunner.ID,
		ExecutionMode: "local_runner",
		Status:        "queued",
		ScheduleMode:  "immediate",
		Contract: domain.RunContract{
			WorkspaceMode:     "readonly",
			StepExecutionMode: "per_step",
			TargetEnv:         "staging-deadlock-2",
			Steps: []domain.WorkflowStep{
				{ID: "s1", Name: "收口", Kind: "shell_cmd", Commands: []string{"echo tick-resumed"}, RequireEnvLock: true, Enabled: true},
			},
		},
		CreatedAt: now.Add(3 * time.Second),
		UpdatedAt: now.Add(3 * time.Second),
	}, nil)
	if err != nil {
		t.Fatalf("CreateAutoRun D: %v", err)
	}
	if _, _, err := svc.AcquireEnvLock(ctx, "staging-deadlock-2", runD.Run.ID, "收口", "exclusive", nil); err != nil {
		t.Fatalf("AcquireEnvLock D: %v", err)
	}
	svc.dispatchLocalAutoRuns(ctx, time.Now())

	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		detD, _ := store.GetAutoRunDetail(ctx, runD.Run.ID)
		if detD.Run.Status == "succeeded" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	detD, _ := store.GetAutoRunDetail(ctx, runD.Run.ID)
	if detD.Run.Status != "succeeded" {
		t.Fatalf("expected dispatchLocalAutoRuns to break deadlock for lock-holding run D, got status=%q err=%q", detD.Run.Status, detD.Run.ErrorMsg)
	}
}

func TestEnvLockSharedReadConcurrentAndExclusiveWriteMutualExclusion(t *testing.T) {
	ctx := context.Background()
	svc := setupAutoLinkTestService(t)

	// 1. Two shared readers acquire the same env key concurrently without blocking each other.
	if _, _, err := svc.AcquireEnvLock(ctx, "staging-rw", "reader-1", "2. 复现", "shared", nil); err != nil {
		t.Fatalf("reader-1 shared acquire failed: %v", err)
	}
	if _, _, err := svc.AcquireEnvLock(ctx, "staging-rw", "reader-2", "2. 复现", "shared", nil); err != nil {
		t.Fatalf("reader-2 shared acquire failed: %v", err)
	}
	locks, err := svc.ListEnvLocks(ctx)
	if err != nil || len(locks) != 1 || locks[0].LockMode != "shared" || len(locks[0].Holders) != 2 {
		t.Fatalf("expected 1 shared env lock with 2 concurrent holders, got %+v err=%v", locks, err)
	}

	// 2. Exclusive writer must wait until BOTH readers release.
	writerWaiting := make(chan struct{}, 1)
	writerDone := make(chan error, 1)
	go func() {
		_, _, werr := svc.AcquireEnvLock(ctx, "staging-rw", "writer-1", "7. 换镜像重测", "exclusive", func(_ domain.EnvLockRecord) {
			select {
			case writerWaiting <- struct{}{}:
			default:
			}
		})
		writerDone <- werr
	}()
	select {
	case <-writerWaiting:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for writer-1 to enter wait queue")
	}

	// 3. A late shared reader arriving behind the queued writer must wait (writer starvation prevention).
	lateReaderWaiting := make(chan struct{}, 1)
	lateReaderDone := make(chan error, 1)
	go func() {
		_, _, rerr := svc.AcquireEnvLock(ctx, "staging-rw", "reader-3", "2. 复现", "shared", func(_ domain.EnvLockRecord) {
			select {
			case lateReaderWaiting <- struct{}{}:
			default:
			}
		})
		lateReaderDone <- rerr
	}()
	select {
	case <-lateReaderWaiting:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected late reader-3 to queue behind waiting writer-1")
	}

	// Release reader-1 only -> writer-1 must STILL be waiting because reader-2 holds shared lock.
	if err := svc.ReleaseEnvLock(ctx, "staging-rw", "reader-1"); err != nil {
		t.Fatalf("release reader-1: %v", err)
	}
	select {
	case werr := <-writerDone:
		t.Fatalf("writer-1 should not acquire while reader-2 still holds shared lock (err=%v)", werr)
	case <-time.After(120 * time.Millisecond):
	}

	// Release reader-2 -> writer-1 immediately acquires exclusive lock; reader-3 stays blocked.
	if err := svc.ReleaseEnvLock(ctx, "staging-rw", "reader-2"); err != nil {
		t.Fatalf("release reader-2: %v", err)
	}
	select {
	case werr := <-writerDone:
		if werr != nil {
			t.Fatalf("writer-1 failed to acquire after readers released: %v", werr)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for writer-1 to acquire exclusive lock")
	}
	locks, err = svc.ListEnvLocks(ctx)
	if err != nil || len(locks) != 1 || locks[0].LockMode != "exclusive" || locks[0].HolderRunID != "writer-1" {
		t.Fatalf("expected exclusive lock held by writer-1, got %+v err=%v", locks, err)
	}
	select {
	case rerr := <-lateReaderDone:
		t.Fatalf("reader-3 should not acquire while writer-1 holds exclusive lock (err=%v)", rerr)
	case <-time.After(100 * time.Millisecond):
	}

	// Release writer-1 -> reader-3 immediately acquires shared lock.
	if err := svc.ReleaseEnvLock(ctx, "staging-rw", "writer-1"); err != nil {
		t.Fatalf("release writer-1: %v", err)
	}
	select {
	case rerr := <-lateReaderDone:
		if rerr != nil {
			t.Fatalf("reader-3 failed after writer-1 released: %v", rerr)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for reader-3 to acquire shared lock after writer release")
	}
	_ = svc.ReleaseEnvLock(ctx, "staging-rw", "reader-3")
}
