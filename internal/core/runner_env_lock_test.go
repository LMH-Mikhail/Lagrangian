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
	key, _, err := svc.AcquireEnvLock(ctx, "staging-a", "run-1", "6. 镜像验收", nil)
	if err != nil || key != "staging-a" {
		t.Fatalf("AcquireEnvLock run-1: key=%q err=%v", key, err)
	}
	// Same run_id can re-enter immediately
	if _, _, err := svc.AcquireEnvLock(ctx, "staging-a", "run-1", "6. 镜像验收 (恢复)", nil); err != nil {
		t.Fatalf("expected re-entrant acquire for run-1 to succeed: %v", err)
	}

	// Start run-2 waiting in background
	waitingNotified := make(chan string, 1)
	run2Acquired := make(chan error, 1)
	go func() {
		_, _, aerr := svc.AcquireEnvLock(ctx, "staging-a", "run-2", "6. 镜像验收", func(holder domain.EnvLockRecord) {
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
	if _, _, err := svc.AcquireEnvLock(ctx, "env-keep", keepRun.Run.ID, "6. 验收", nil); err != nil {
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
