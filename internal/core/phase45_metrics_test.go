package core

import (
	"context"
	"testing"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/runner"
)

func TestGetRunnerMetricsAggregatesTemplatesFallbackCategoriesAndStages(t *testing.T) {
	svc := setupAutoLinkTestService(t)
	store, _, err := svc.requireStore()
	if err != nil {
		t.Fatalf("requireStore: %v", err)
	}
	ctx := context.Background()

	task, err := svc.CreateTask(ctx, CreateTaskInput{Title: "Metrics Test Task"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	now := time.Now().UTC()
	s1 := now.Add(-10 * time.Minute)
	f1 := now.Add(-8 * time.Minute) // 120s
	s2 := now.Add(-6 * time.Minute)
	f2 := now.Add(-3 * time.Minute) // 180s

	// Run 1: bugfix succeeded (120s)
	r1, err := store.CreateAutoRun(ctx, domain.AutoRun{
		TaskID:     task.ID,
		TemplateID: "bugfix",
		Status:     "succeeded",
	}, []string{"execute"})
	if err != nil {
		t.Fatalf("CreateAutoRun r1: %v", err)
	}
	_ = store.UpsertAutoRunStage(ctx, domain.AutoRunStage{
		RunID: r1.Run.ID, Seq: 1, Stage: "execute", Status: "passed", StartedAt: &s1, FinishedAt: &f1,
	})
	_, _ = store.UpdateAutoRun(ctx, r1.Run.ID, func(r *domain.AutoRun) error {
		r.Status = "succeeded"
		r.AttemptCount = 1
		r.StartedAt = &s1
		r.FinishedAt = &f1
		return nil
	})

	// Run 2: bugfix failed with empty failure_category (should fallback-classify from error_msg -> quota_exhausted)
	r2, err := store.CreateAutoRun(ctx, domain.AutoRun{
		TaskID:     task.ID,
		TemplateID: "bugfix",
		Status:     "failed",
	}, []string{"execute"})
	if err != nil {
		t.Fatalf("CreateAutoRun r2: %v", err)
	}
	_ = store.UpsertAutoRunStage(ctx, domain.AutoRunStage{
		RunID: r2.Run.ID, Seq: 1, Stage: "execute", Status: "failed", StartedAt: &s2, FinishedAt: &f2,
	})
	_, _ = store.UpdateAutoRun(ctx, r2.Run.ID, func(r *domain.AutoRun) error {
		r.Status = "failed"
		r.AttemptCount = 2
		r.ErrorMsg = "exit status 3: RESOURCE_EXHAUSTED (code 429): Individual quota reached"
		r.FailureCategory = "" // simulate legacy row
		r.StartedAt = &s2
		r.FinishedAt = &f2
		return nil
	})

	// Run 3: smoke-test canceled (should not penalize success rate denominator)
	r3, err := store.CreateAutoRun(ctx, domain.AutoRun{
		TaskID:     task.ID,
		TemplateID: "smoke-test",
		Status:     "canceled",
	}, nil)
	if err != nil {
		t.Fatalf("CreateAutoRun r3: %v", err)
	}
	_, _ = store.UpdateAutoRun(ctx, r3.Run.ID, func(r *domain.AutoRun) error {
		r.Status = "canceled"
		return nil
	})

	m, err := svc.GetRunnerMetrics(ctx, 30)
	if err != nil {
		t.Fatalf("GetRunnerMetrics: %v", err)
	}
	if m.TotalRuns != 3 || m.CompletedRuns != 2 || m.Succeeded != 1 || m.Failed != 1 || m.Canceled != 1 {
		t.Fatalf("unexpected overall counts: %+v", m)
	}
	if m.SuccessRate != 50.0 {
		t.Fatalf("expected 50.0%% success rate, got %.1f", m.SuccessRate)
	}
	if m.AvgDurationSec != 150 {
		t.Fatalf("expected avg duration 150s, got %d", m.AvgDurationSec)
	}
	if m.RetriedRuns != 1 {
		t.Fatalf("expected retried_runs=1, got %d", m.RetriedRuns)
	}
	if len(m.FailureBreakdown) != 1 || m.FailureBreakdown[0].Category != runner.FailureQuotaExhausted {
		t.Fatalf("expected fallback quota_exhausted failure bucket, got %+v", m.FailureBreakdown)
	}
	if len(m.Templates) != 2 || m.Templates[0].TemplateID != "bugfix" || m.Templates[0].TopFailureCategory != runner.FailureQuotaExhausted {
		t.Fatalf("unexpected template metrics: %+v", m.Templates)
	}
	if len(m.HotspotStages) == 0 || m.HotspotStages[0].Stage != "execute" || m.HotspotStages[0].Failed != 1 {
		t.Fatalf("unexpected hotspot stages: %+v", m.HotspotStages)
	}
}
