package runner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

func TestSyncRepoStatesMultiBranchAndDetachedHEADFallback(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "demo-repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit := func(dir string, args ...string) string {
		t.Helper()
		out, err := runGit(ctx, dir, args...)
		if err != nil {
			t.Fatalf("git %v in %s failed: %v (%s)", args, dir, err, out)
		}
		return out
	}

	mustGit(repoDir, "init", "-b", "main")
	mustGit(repoDir, "config", "user.email", "test@example.com")
	mustGit(repoDir, "config", "user.name", "Tester")
	if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(repoDir, "add", "a.txt")
	mustGit(repoDir, "commit", "-m", "initial")

	// Pre-existing unrelated branch in mirror should NOT be attributed to this run
	mustGit(repoDir, "branch", "fix/unrelated-old")

	// Another concurrent worktree checking out its own branch should NOT be attributed to this run
	otherWT := filepath.Join(tmp, "other-wt")
	mustGit(repoDir, "worktree", "add", "-b", "fix/other-run-branch", otherWT, "main")

	opts := ExecuteOptions{
		Run: domain.AutoRun{
			ID:         "run-multibranch",
			RepoPath:   repoDir,
			BaseBranch: "main",
		},
		WorktreeBaseDir: filepath.Join(tmp, "worktrees"),
	}
	contract := domain.RunContract{
		WorkspaceMode: "worktree",
		Repos: []domain.RunRepoTarget{
			{RepoName: "demo-repo", RepoPath: repoDir, BaseBranch: "main"},
		},
	}

	ws := initWorkspaceSet(ctx, opts, contract)
	_, wtPath, _, err := ws.prepareWorktrees(ctx, opts, "")
	if err != nil {
		t.Fatalf("prepareWorktrees failed: %v", err)
	}

	// Simulate AI creating branch #1 with a commit
	mustGit(wtPath, "checkout", "-b", "fix/issue-1")
	_ = os.WriteFile(filepath.Join(wtPath, "f1.txt"), []byte("one\n"), 0o644)
	mustGit(wtPath, "add", "f1.txt")
	mustGit(wtPath, "commit", "-m", "fix issue 1")
	sha1 := mustGit(wtPath, "rev-parse", "HEAD")

	// Simulate AI creating branch #2 from baseline with a commit
	mustGit(wtPath, "checkout", "--detach", ws.Repos[0].BaselineHEAD)
	mustGit(wtPath, "checkout", "-b", "fix/issue-2")
	_ = os.WriteFile(filepath.Join(wtPath, "f2.txt"), []byte("two\n"), 0o644)
	mustGit(wtPath, "add", "f2.txt")
	mustGit(wtPath, "commit", "-m", "fix issue 2")

	// Simulate AI ending on detached HEAD (e.g. integration test cherry-pick on top of branch #1)
	mustGit(wtPath, "checkout", "--detach", sha1)
	_ = os.WriteFile(filepath.Join(wtPath, "f3.txt"), []byte("combined\n"), 0o644)
	mustGit(wtPath, "add", "f3.txt")
	mustGit(wtPath, "commit", "-m", "temp integration build")

	primaryBr, primarySHA, diffSummary := ws.syncRepoStates(ctx)
	if primaryBr == "" || primarySHA == "" || diffSummary == "" {
		t.Fatalf("expected non-empty branch, sha, diff; got br=%q sha=%q diff=%q", primaryBr, primarySHA, diffSummary)
	}
	gotBranches := ws.Repos[0].WorkBranches
	has1, has2 := false, false
	for _, b := range gotBranches {
		if b == "fix/issue-1" {
			has1 = true
		}
		if b == "fix/issue-2" {
			has2 = true
		}
		if b == "fix/unrelated-old" || b == "fix/other-run-branch" || b == "main" {
			t.Fatalf("unexpected unrelated/protected branch attributed to run: %q (all=%v)", b, gotBranches)
		}
	}
	if !has1 || !has2 || len(gotBranches) != 2 {
		t.Fatalf("expected both [fix/issue-1, fix/issue-2] detected under detached HEAD, got %v", gotBranches)
	}
	if len(ws.Repos[0].BranchResults) != 2 {
		t.Fatalf("expected 2 per-branch results, got %+v", ws.Repos[0].BranchResults)
	}
	for _, brRes := range ws.Repos[0].BranchResults {
		if brRes.CommitSHA == "" || brRes.DiffSummary == "" {
			t.Fatalf("expected per-branch SHA and DiffSummary for %q, got %+v", brRes.Branch, brRes)
		}
	}

	// Verify reused worktree fallback even when BaselineBranches already includes fix/issue-1 (post-pause resume)
	optsReused := opts
	optsReused.Run.WorktreePath = wtPath
	ws2 := initWorkspaceSet(ctx, optsReused, contract)
	if _, _, _, err := ws2.prepareWorktrees(ctx, optsReused, ""); err != nil {
		t.Fatalf("reused prepareWorktrees failed: %v", err)
	}
	br2, _, _ := ws2.syncRepoStates(ctx)
	if br2 != "fix/issue-1" {
		t.Fatalf("expected detached HEAD fallback on reused worktree to detect fix/issue-1, got %q (all=%v)", br2, ws2.Repos[0].WorkBranches)
	}
}
