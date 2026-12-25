package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

func TestResolveAutoRunFileAndArchiveOnCleanup(t *testing.T) {
	ctx := context.Background()
	svc := setupPhase1BotTestService(t)

	// Prepare a fake worktree directory with an artifact PNG and a Go source file
	wtDir := filepath.Join(t.TempDir(), "run-demo-workspace")
	artDir := filepath.Join(wtDir, "artifacts")
	codeDir := filepath.Join(wtDir, "pkg")
	if err := os.MkdirAll(artDir, 0o755); err != nil {
		t.Fatalf("mkdir artDir: %v", err)
	}
	if err := os.MkdirAll(codeDir, 0o755); err != nil {
		t.Fatalf("mkdir codeDir: %v", err)
	}
	pngPath := filepath.Join(artDir, "verify-50.png")
	pngBytes := []byte("\x89PNG\r\n\x1a\nFAKE_PNG_DATA")
	if err := os.WriteFile(pngPath, pngBytes, 0o644); err != nil {
		t.Fatalf("write png: %v", err)
	}
	goPath := filepath.Join(codeDir, "sample.go")
	if err := os.WriteFile(goPath, []byte("package pkg\n\nfunc Hello() {}\n"), 0o644); err != nil {
		t.Fatalf("write go: %v", err)
	}

	// Create task + dummy runner + AutoRun referencing wtDir
	task, err := svc.CreateTask(ctx, CreateTaskInput{Title: "截图查看验证任务"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if _, err := svc.CreateAgentRunner(ctx, AgentRunnerInput{
		Name: "TestRunner", Driver: "generic_cli", ExecutionMode: "local_runner", CommandTemplate: "echo ok",
	}); err != nil {
		t.Fatalf("CreateAgentRunner: %v", err)
	}
	scanRoot, _ := initTempGitRepo(t, "file-repo")
	repoPath := filepath.Join(scanRoot, "file-repo")
	detail, err := svc.EnqueueAutoRun(ctx, EnqueueAutoRunInput{
		TaskID:       task.ID,
		TemplateID:   "bugfix",
		RepoPath:     repoPath,
		BaseBranch:   "main",
		ScheduleMode: "window",
	})
	if err != nil {
		t.Fatalf("EnqueueAutoRun: %v", err)
	}

	// Point run.WorktreePath to wtDir and populate output_md with absolute links
	store, cfg, _ := svc.requireStore()
	if _, err := store.UpdateAutoRun(ctx, detail.Run.ID, func(r *domain.AutoRun) error {
		r.WorktreePath = wtDir
		r.Status = "succeeded"
		r.OutputMD = "- [50 条/页](" + pngPath + ")\n- [sample.go](" + goPath + ":3)\n"
		return nil
	}); err != nil {
		t.Fatalf("UpdateAutoRun: %v", err)
	}

	// 1. Resolve PNG inside worktree
	resPNG, err := svc.ResolveAutoRunFile(ctx, detail.Run.ID, pngPath)
	if err != nil {
		t.Fatalf("ResolveAutoRunFile png failed: %v", err)
	}
	if !resPNG.IsImage || resPNG.MimeType != "image/png" || resPNG.Filename != "verify-50.png" {
		t.Fatalf("unexpected png resolution: %+v", resPNG)
	}

	// 2. Resolve Go file with :3 line anchor
	resGo, err := svc.ResolveAutoRunFile(ctx, detail.Run.ID, goPath+":3")
	if err != nil {
		t.Fatalf("ResolveAutoRunFile go:3 failed: %v", err)
	}
	if resGo.IsImage || resGo.Line != 3 || !strings.HasSuffix(resGo.RelPath, "pkg/sample.go") {
		t.Fatalf("unexpected go resolution: %+v", resGo)
	}

	// 3. Reject path traversal & outside absolute path
	outsideFile := filepath.Join(t.TempDir(), "secret.txt")
	_ = os.WriteFile(outsideFile, []byte("secret"), 0o644)
	if _, err := svc.ResolveAutoRunFile(ctx, detail.Run.ID, outsideFile); err == nil {
		t.Fatalf("expected outside absolute path to be rejected")
	}
	if _, err := svc.ResolveAutoRunFile(ctx, detail.Run.ID, "../../etc/passwd"); err == nil {
		t.Fatalf("expected relative path traversal to be rejected")
	}

	// 4. Archive artifacts & remove worktree -> PNG still resolvable via original worktree path!
	updatedDet, _ := svc.GetAutoRunDetail(ctx, detail.Run.ID)
	svc.archiveRunArtifacts(cfg.Storage.DataDir, updatedDet.Run)
	if err := os.RemoveAll(wtDir); err != nil {
		t.Fatalf("remove wtDir: %v", err)
	}
	resArchived, err := svc.ResolveAutoRunFile(ctx, detail.Run.ID, pngPath)
	if err != nil {
		t.Fatalf("expected archived PNG to stay resolvable after worktree removal: %v", err)
	}
	gotBytes, err := os.ReadFile(resArchived.AbsPath)
	if err != nil || string(gotBytes) != string(pngBytes) {
		t.Fatalf("archived PNG content mismatch: err=%v got=%q", err, string(gotBytes))
	}

	// 5. file:// URLs pointing directly into run-artifacts/<run_id>/ (including nested subdirs) must resolve cleanly
	nestedDir := filepath.Join(cfg.Storage.DataDir, "run-artifacts", detail.Run.ID, "reports")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatalf("mkdir nestedDir: %v", err)
	}
	htmlPath := filepath.Join(nestedDir, "handbook.html")
	if err := os.WriteFile(htmlPath, []byte("<!doctype html><h1>Handbook</h1>"), 0o644); err != nil {
		t.Fatalf("write html: %v", err)
	}
	resHTML, err := svc.ResolveAutoRunFile(ctx, detail.Run.ID, "file://"+htmlPath)
	if err != nil {
		t.Fatalf("ResolveAutoRunFile file:// nested html failed: %v", err)
	}
	if resHTML.MimeType != "text/html; charset=utf-8" || resHTML.RelPath != "reports/handbook.html" {
		t.Fatalf("unexpected html resolution: %+v", resHTML)
	}
}

func TestDetectSyntheticArtifactScreenshots(t *testing.T) {
	wtDir := filepath.Join(t.TempDir(), "run-synth-workspace")
	artDir := filepath.Join(wtDir, "artifacts")
	if err := os.MkdirAll(artDir, 0o755); err != nil {
		t.Fatalf("mkdir artDir: %v", err)
	}
	// Legitimate real screenshot + unrelated report.html should NOT trigger
	_ = os.WriteFile(filepath.Join(artDir, "01_real_ui.png"), []byte("png"), 0o644)
	_ = os.WriteFile(filepath.Join(artDir, "report.html"), []byte("<html>report</html>"), 0o644)
	if got := detectSyntheticArtifactScreenshots(wtDir); len(got) != 0 {
		t.Fatalf("expected no suspects for unrelated report.html, got %v", got)
	}

	// Same-stem local HTML + PNG must be flagged as synthetic screenshot
	_ = os.WriteFile(filepath.Join(artDir, "verify_fake.html"), []byte("<html>fake</html>"), 0o644)
	_ = os.WriteFile(filepath.Join(artDir, "verify_fake.png"), []byte("png"), 0o644)
	got := detectSyntheticArtifactScreenshots(wtDir)
	if len(got) != 1 || !strings.Contains(got[0], "artifacts/verify_fake.png") || !strings.Contains(got[0], "artifacts/verify_fake.html") {
		t.Fatalf("expected synthetic pair flagged, got %v", got)
	}
}
