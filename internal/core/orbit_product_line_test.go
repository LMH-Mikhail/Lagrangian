package core

import (
	"context"
	"testing"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

func TestInferTaskProductLine(t *testing.T) {
	cases := []struct {
		name       string
		task       domain.Task
		issues     []string
		wantPL     string
		wantSource string
	}{
		{
			name:       "manual override wins",
			task:       domain.Task{Title: "ALPHA5.0 模块重构", ProductLine: "CustomLine"},
			wantPL:     "CustomLine",
			wantSource: "manual",
		},
		{
			name: "auto_scope prefix takes precedence over title",
			task: domain.Task{
				Title:     "通用缺陷修复",
				AutoScope: &domain.TaskAutoScope{IssuePrefixes: []string{"BETA"}},
			},
			wantPL:     "BETA",
			wantSource: "auto",
		},
		{
			name:       "title product code before version",
			task:       domain.Task{Title: "GAMMA4.2.0硬件中心适配"},
			wantPL:     "GAMMA",
			wantSource: "auto",
		},
		{
			name:       "bracketed product prefix",
			task:       domain.Task{Title: "[OMEGA] API schema migration"},
			wantPL:     "OMEGA",
			wantSource: "auto",
		},
		{
			name:       "colon product prefix",
			task:       domain.Task{Title: "SIGMA: fix cache invalidation"},
			wantPL:     "SIGMA",
			wantSource: "auto",
		},
		{
			name:       "plain english sentence not misclassified",
			task:       domain.Task{Title: "Fix login timeout"},
			wantPL:     "未分组",
			wantSource: "auto",
		},
		{
			name:       "pure latin project name",
			task:       domain.Task{Title: "Lagrangian"},
			wantPL:     "Lagrangian",
			wantSource: "auto",
		},
		{
			name:       "fallback to real issue key prefix",
			task:       domain.Task{Title: "纯中文任务标题"},
			issues:     []string{"PROJ-000", "DELTA-42"},
			wantPL:     "DELTA",
			wantSource: "auto",
		},
		{
			name:       "fallback ungrouped",
			task:       domain.Task{Title: "纯中文杂项任务"},
			wantPL:     "未分组",
			wantSource: "auto",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pl, src := inferTaskProductLine(tc.task, tc.issues)
			if pl != tc.wantPL || src != tc.wantSource {
				t.Fatalf("got (%q, %q), want (%q, %q)", pl, src, tc.wantPL, tc.wantSource)
			}
		})
	}
}

func TestOrbitSnapshotPropagatesProductLineAndManualOverride(t *testing.T) {
	ctx := context.Background()
	svc := setupAutoLinkTestService(t)

	t1, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:  "ALPHA1.0核心研发",
		Status: "in_progress",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if _, err := svc.BindRepo(ctx, t1.ID, BindRepoInput{
		RepoName:   "svc-core",
		RepoPath:   "platform/svc-core",
		BranchName: "feat/alpha",
	}); err != nil {
		t.Fatalf("BindRepo: %v", err)
	}

	snap, err := svc.OrbitSnapshot(ctx)
	if err != nil {
		t.Fatalf("OrbitSnapshot: %v", err)
	}
	var foundTask, foundProj bool
	for _, n := range snap.Nodes {
		if n.ID == t1.ID {
			foundTask = true
			if n.Meta["product_line"] != "ALPHA" || n.Meta["product_line_source"] != "auto" {
				t.Fatalf("unexpected task product_line meta: %+v", n.Meta)
			}
		}
		if n.Ring == 3 && n.Label == "svc-core" {
			foundProj = true
			if n.Meta["product_lines"] != "ALPHA" || n.Meta["repo_group"] != "platform" {
				t.Fatalf("unexpected project product_lines/repo_group meta: %+v", n.Meta)
			}
		}
	}
	if !foundTask || !foundProj {
		t.Fatalf("expected both task and project nodes in snapshot (task=%v proj=%v)", foundTask, foundProj)
	}

	// Manual override via UpdateTask
	override := "CorePlatform"
	updated, err := svc.UpdateTask(ctx, t1.ID, UpdateTaskInput{ProductLine: &override})
	if err != nil {
		t.Fatalf("UpdateTask override: %v", err)
	}
	if updated.ProductLine != "CorePlatform" {
		t.Fatalf("expected persisted ProductLine=CorePlatform, got %q", updated.ProductLine)
	}
	snap2, err := svc.OrbitSnapshot(ctx)
	if err != nil {
		t.Fatalf("OrbitSnapshot 2: %v", err)
	}
	for _, n := range snap2.Nodes {
		if n.ID == t1.ID {
			if n.Meta["product_line"] != "CorePlatform" || n.Meta["product_line_source"] != "manual" {
				t.Fatalf("expected manual product_line override in orbit snapshot, got %+v", n.Meta)
			}
		}
	}
}
