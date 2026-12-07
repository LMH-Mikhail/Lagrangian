package core

import (
	"context"
	"testing"

	"github.com/lagrangian-dev/lagrangian/internal/config"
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

func TestOrbitSnapshotDeduplicatesRepoMirrorSlugBindings(t *testing.T) {
	ctx := context.Background()
	svc := setupAutoLinkTestService(t)
	store, _, err := svc.requireStore()
	if err != nil {
		t.Fatalf("requireStore: %v", err)
	}

	if _, err := store.ReplaceWorkstationRepos(ctx, "remote:conn-1", []domain.WorkspaceRepo{{
		ID:         "wrepo-1",
		Name:       "svc-core",
		RelPath:    "platform/svc-core",
		RepoPath:   "platform/svc-core",
		Branch:     "master",
		RemoteURL:  "https://git.example.com/platform/svc-core",
		WebURL:     "https://git.example.com/platform/svc-core",
		SourceMode: "remote_host",
	}}, false); err != nil {
		t.Fatalf("ReplaceWorkstationRepos: %v", err)
	}

	t1, err := svc.CreateTask(ctx, CreateTaskInput{Title: "ALPHA核心修复", Status: "in_progress"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if _, err := svc.BindRepo(ctx, t1.ID, BindRepoInput{
		RepoName:   "svc-core",
		RepoPath:   "platform/svc-core",
		BranchName: "fix/issue-1",
		RemoteURL:  "https://git.example.com/platform/svc-core",
	}); err != nil {
		t.Fatalf("BindRepo canonical: %v", err)
	}
	if _, err := svc.BindRepo(ctx, t1.ID, BindRepoInput{
		RepoName:   "platform__svc-core",
		RepoPath:   "/var/lib/lagrangian/data/repo-mirrors/platform__svc-core",
		BranchName: "fix/issue-2",
	}); err != nil {
		t.Fatalf("BindRepo mirror slug: %v", err)
	}

	snap, err := svc.OrbitSnapshot(ctx)
	if err != nil {
		t.Fatalf("OrbitSnapshot: %v", err)
	}
	var projNodes []domain.OrbitNode
	for _, n := range snap.Nodes {
		if n.Ring == 3 {
			projNodes = append(projNodes, n)
		}
	}
	if len(projNodes) != 1 || projNodes[0].Label != "svc-core" {
		t.Fatalf("expected mirror slug binding to merge into single svc-core node, got %+v", projNodes)
	}
	if projNodes[0].Meta["joined_at"] == "" {
		t.Fatalf("expected joined_at populated on project node, got meta=%+v", projNodes[0].Meta)
	}
	for _, n := range snap.Nodes {
		if n.ID == t1.ID && n.Meta["joined_at"] == "" {
			t.Fatalf("expected joined_at populated on task node, got meta=%+v", n.Meta)
		}
	}

	// Verify UpdateSystemConfig persists and normalizes OrbitConfig cleanly
	updatedCfg, err := svc.UpdateSystemConfig(SystemConfigPatch{
		Orbit: &config.OrbitConfig{
			Sectors: map[string]config.OrbitSectorConfig{
				"components": {
					RingCount:      3,
					RingCapacities: []int{2, 5, 10},
					SortOrder:      "oldest_first",
					NodeRings:      map[string]int{"comp-a": 1, "comp-over": 9},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("UpdateSystemConfig orbit: %v", err)
	}
	compSec := updatedCfg.Orbit.Sectors["components"]
	if compSec.RingCount != 3 || len(compSec.RingCapacities) != 3 || compSec.RingCapacities[0] != 2 || compSec.SortOrder != "oldest_first" {
		t.Fatalf("unexpected normalized components orbit config: %+v", compSec)
	}
	if compSec.NodeRings["comp-a"] != 1 || compSec.NodeRings["comp-over"] != 3 {
		t.Fatalf("expected node_rings clamped to RingCount=3, got %+v", compSec.NodeRings)
	}
	if updatedCfg.Orbit.Sectors["tasks"].RingCount != 2 || updatedCfg.Orbit.Sectors["tasks"].SortOrder != "newest_first" {
		t.Fatalf("expected unspecified sectors to retain default orbit config, got %+v", updatedCfg.Orbit.Sectors["tasks"])
	}
}
