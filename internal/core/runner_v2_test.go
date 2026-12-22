package core

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/runner"
)

func TestRunnerV2AutoFailoverOnQuotaExhausted(t *testing.T) {
	svc := setupAutoLinkTestService(t)
	ctx := context.Background()

	task, err := svc.CreateTask(ctx, CreateTaskInput{Title: "Failover Verification Task", Priority: "high"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	fallback, err := svc.CreateAgentRunner(ctx, AgentRunnerInput{
		Name:            "Fallback-Runner",
		Driver:          "generic_cli",
		ExecutionMode:   "local_runner",
		CommandTemplate: `sh -c "echo 'fallback completed cleanly'"`,
	})
	if err != nil {
		t.Fatalf("CreateAgentRunner fallback: %v", err)
	}

	primary, err := svc.CreateAgentRunner(ctx, AgentRunnerInput{
		Name:              "Primary-Runner",
		Driver:            "generic_cli",
		ExecutionMode:     "local_runner",
		CommandTemplate:   `sh -c "echo 'RESOURCE_EXHAUSTED (code 429): quota reached' >&2; exit 3"`,
		FallbackRunnerIDs: []string{fallback.ID},
	})
	if err != nil {
		t.Fatalf("CreateAgentRunner primary: %v", err)
	}

	det, err := svc.EnqueueAutoRun(ctx, EnqueueAutoRunInput{
		TaskID:        task.ID,
		TemplateID:    "design",
		RunnerID:      primary.ID,
		ExecutionMode: "local_runner",
		Goal:          "Verify automatic runner failover",
		Contract: domain.RunContract{
			WorkspaceMode: "readonly",
			Goal:          "Verify automatic runner failover",
			Steps: []domain.WorkflowStep{
				{ID: "s1", Name: "分析目标", Kind: "agent_prompt", Prompt: "输出分析结论", Enabled: true},
			},
			StepExecutionMode: "per_step",
		},
	})
	if err != nil {
		t.Fatalf("EnqueueAutoRun: %v", err)
	}

	finalDet, err := svc.ExecuteAutoRunNow(ctx, det.Run.ID)
	if err != nil {
		t.Fatalf("ExecuteAutoRunNow: %v", err)
	}
	if finalDet.Run.Status != "succeeded" {
		t.Fatalf("expected succeeded after failover, got status=%s err=%s", finalDet.Run.Status, finalDet.Run.ErrorMsg)
	}
	if finalDet.Run.ActiveRunnerID != fallback.ID {
		t.Fatalf("expected ActiveRunnerID=%s, got %s; stages=%+v events=%+v out=%q", fallback.ID, finalDet.Run.ActiveRunnerID, finalDet.Stages, finalDet.Events, finalDet.Run.OutputMD)
	}
	hasFailoverEv := false
	for _, ev := range finalDet.Events {
		if ev.Kind == "failover" && strings.Contains(ev.Title, "Fallback-Runner") {
			hasFailoverEv = true
		}
	}
	if !hasFailoverEv {
		t.Fatalf("expected failover event recorded, got %+v", finalDet.Events)
	}
}

func TestRunnerV2StartupRecoveryResumeDepsAndSchedules(t *testing.T) {
	svc := setupAutoLinkTestService(t)
	ctx := context.Background()
	store, _, _ := svc.requireStore()

	task, err := svc.CreateTask(ctx, CreateTaskInput{Title: "Scheduler & Recovery Task", Priority: "medium"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	ag, err := svc.CreateAgentRunner(ctx, AgentRunnerInput{
		Name:            "Echo-Runner",
		Driver:          "generic_cli",
		ExecutionMode:   "local_runner",
		CommandTemplate: `sh -c "echo 'ok'"`,
	})
	if err != nil {
		t.Fatalf("CreateAgentRunner: %v", err)
	}

	// 1. Startup orphan recovery
	orphanDet, err := svc.EnqueueAutoRun(ctx, EnqueueAutoRunInput{
		TaskID:        task.ID,
		TemplateID:    "design",
		RunnerID:      ag.ID,
		ExecutionMode: "local_runner",
		Goal:          "Orphaned run",
	})
	if err != nil {
		t.Fatalf("EnqueueAutoRun orphan: %v", err)
	}
	_, _ = store.UpdateAutoRun(ctx, orphanDet.Run.ID, func(r *domain.AutoRun) error {
		r.Status = "running"
		r.AttemptCount = 1
		r.MaxAttempts = 2
		return nil
	})
	if n := svc.RecoverInterruptedAutoRuns(ctx); n != 1 {
		t.Fatalf("expected 1 recovered run, got %d", n)
	}
	afterRec, _ := store.GetAutoRunDetail(ctx, orphanDet.Run.ID)
	if afterRec.Run.Status != "queued" || afterRec.Run.FailureCategory != runner.FailureInterrupted {
		t.Fatalf("expected re-queued interrupted run, got status=%s cat=%s", afterRec.Run.Status, afterRec.Run.FailureCategory)
	}

	// 2. Manual failure resume preserves worktree and queues guidance steer
	_, _ = store.UpdateAutoRun(ctx, orphanDet.Run.ID, func(r *domain.AutoRun) error {
		r.Status = "failed"
		r.WorktreePath = "/tmp/preserved-wt"
		r.FailureCategory = runner.FailureInactivityTimeout
		r.AttemptCount = 2
		r.MaxAttempts = 2
		return nil
	})
	resumed, err := svc.ResumeAutoRun(ctx, orphanDet.Run.ID, ResumeAutoRunInput{
		Guidance: "Skip slow integration test and verify unit tests only",
	})
	if err != nil {
		t.Fatalf("ResumeAutoRun: %v", err)
	}
	if (resumed.Run.Status != "queued" && resumed.Run.Status != "claimed" && resumed.Run.Status != "running") || resumed.Run.WorktreePath != "/tmp/preserved-wt" || resumed.Run.MaxAttempts != 3 {
		t.Fatalf("unexpected resumed state: %+v", resumed.Run)
	}

	// 3. Chained dependency eligibility & cascade cancel
	parent, err := svc.EnqueueAutoRun(ctx, EnqueueAutoRunInput{
		TaskID:        task.ID,
		TemplateID:    "design",
		RunnerID:      ag.ID,
		ExecutionMode: "local_runner",
		Goal:          "Parent step",
	})
	if err != nil {
		t.Fatalf("EnqueueAutoRun parent: %v", err)
	}
	child, err := svc.EnqueueAutoRun(ctx, EnqueueAutoRunInput{
		TaskID:         task.ID,
		TemplateID:     "design",
		RunnerID:       ag.ID,
		ExecutionMode:  "local_runner",
		Goal:           "Child step",
		DependsOnRunID: parent.Run.ID,
		TriggerOn:      "succeeded",
	})
	if err != nil {
		t.Fatalf("EnqueueAutoRun child: %v", err)
	}
	if isRunEligibleForExecution(ctx, store, child.Run, time.Now()) {
		t.Fatalf("child run must not be eligible while parent is still queued")
	}
	// Mark parent failed -> dependent child expecting succeeded must auto-cancel
	_, _ = svc.finalizeAutoRun(ctx, parent.Run.ID, runner.ExecuteOutcome{
		Status:   "failed",
		ErrorMsg: "simulated failure",
	})
	childAfter, _ := store.GetAutoRunDetail(ctx, child.Run.ID)
	if childAfter.Run.Status != "canceled" {
		t.Fatalf("expected child run auto-canceled when parent failed, got %s", childAfter.Run.Status)
	}

	// 4. Recurring Cron Schedule + overlap skip_if_running
	sc, err := svc.CreateAutoRunSchedule(ctx, AutoRunScheduleInput{
		Name:          "Nightly Audit",
		CronExpr:      "0 2 * * *",
		TaskID:        task.ID,
		TemplateID:    "design",
		RunnerID:      ag.ID,
		ExecutionMode: "local_runner",
		OverlapPolicy: "skip_if_running",
		Contract: domain.RunContract{
			Goal:          "Run nightly audit",
			WorkspaceMode: "readonly",
		},
	})
	if err != nil {
		t.Fatalf("CreateAutoRunSchedule: %v", err)
	}
	trigDet, err := svc.TriggerAutoRunSchedule(ctx, sc.ID, "cron")
	if err != nil {
		t.Fatalf("first TriggerAutoRunSchedule: %v", err)
	}
	if trigDet.Run.ScheduleID != sc.ID {
		t.Fatalf("expected ScheduleID=%s, got %s", sc.ID, trigDet.Run.ScheduleID)
	}
	// Second cron trigger while first run is still queued must be skipped by overlap guard
	if _, err := svc.TriggerAutoRunSchedule(ctx, sc.ID, "cron"); err == nil {
		t.Fatalf("expected second cron trigger skipped due to overlap_policy=skip_if_running")
	}
}
