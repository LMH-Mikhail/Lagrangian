package knowledge

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestDeleteDocLocalAndGuards(t *testing.T) {
	dir := t.TempDir()
	kb := domain.KnowledgeBase{
		ID:         "kb-local",
		Name:       "Local KB",
		SourceType: "local_dir",
		Location:   dir,
	}

	if _, err := WriteDoc(kb, "notes/draft.md", "# Draft\nbody"); err != nil {
		t.Fatalf("WriteDoc: %v", err)
	}
	cleanRel, err := DeleteDoc(kb, "notes/draft.md")
	if err != nil {
		t.Fatalf("DeleteDoc: %v", err)
	}
	if cleanRel != "notes/draft.md" {
		t.Fatalf("unexpected cleanRel: %s", cleanRel)
	}
	if _, err := os.Stat(filepath.Join(dir, "notes", "draft.md")); !os.IsNotExist(err) {
		t.Fatalf("expected file removed, stat err=%v", err)
	}

	// Deleting again returns os.ErrNotExist
	if _, err := DeleteDoc(kb, "notes/draft.md"); !os.IsNotExist(err) {
		t.Fatalf("expected not exist error, got %v", err)
	}

	// Path traversal rejected
	if _, err := DeleteDoc(kb, "../outside.md"); err == nil {
		t.Fatalf("expected path traversal error")
	}

	// Non-doc extension rejected
	if err := os.WriteFile(filepath.Join(dir, "secret.bin"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write bin: %v", err)
	}
	if _, err := DeleteDoc(kb, "secret.bin"); err == nil {
		t.Fatalf("expected extension error")
	}

	// Read-only KB rejected
	roKB := kb
	roKB.ReadOnly = true
	if _, err := DeleteDoc(roKB, "notes/draft.md"); err == nil {
		t.Fatalf("expected readonly error")
	}
}

func TestDeleteAndPushRemoteGit(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	bareDir := filepath.Join(tmp, "remote.git")
	seedDir := filepath.Join(tmp, "seed")
	mirrorDir := filepath.Join(tmp, "mirror")

	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatalf("mkdir bare: %v", err)
	}
	if err := os.MkdirAll(seedDir, 0o755); err != nil {
		t.Fatalf("mkdir seed: %v", err)
	}

	runGitTest(t, bareDir, "init", "--bare", "-b", "main")
	runGitTest(t, seedDir, "init", "-b", "main")
	runGitTest(t, seedDir, "config", "user.name", "Tester")
	runGitTest(t, seedDir, "config", "user.email", "tester@example.com")
	if err := os.WriteFile(filepath.Join(seedDir, "README.md"), []byte("# Root\n"), 0o644); err != nil {
		t.Fatalf("write readme: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(seedDir, "Common"), 0o755); err != nil {
		t.Fatalf("mkdir common: %v", err)
	}
	if err := os.WriteFile(filepath.Join(seedDir, "Common", "draft.md"), []byte("# Draft\n"), 0o644); err != nil {
		t.Fatalf("write draft: %v", err)
	}
	runGitTest(t, seedDir, "add", ".")
	runGitTest(t, seedDir, "commit", "-m", "initial")
	runGitTest(t, seedDir, "remote", "add", "origin", bareDir)
	runGitTest(t, seedDir, "push", "-u", "origin", "main")

	kb := domain.KnowledgeBase{
		ID:         "kb-remote",
		Name:       "Remote KB",
		SourceType: "remote_git",
		Location:   bareDir,
		Branch:     "main",
		MirrorDir:  mirrorDir,
	}

	if _, err := SyncRemoteGit(ctx, kb, ""); err != nil {
		t.Fatalf("SyncRemoteGit: %v", err)
	}

	// Advance remote with an unrelated file before deleting Common/draft.md
	if err := os.WriteFile(filepath.Join(seedDir, "Common", "keep.md"), []byte("# Keep\n"), 0o644); err != nil {
		t.Fatalf("write keep: %v", err)
	}
	runGitTest(t, seedDir, "add", ".")
	runGitTest(t, seedDir, "commit", "-m", "add keep")
	runGitTest(t, seedDir, "push", "origin", "main")

	res, err := DeleteAndPushRemoteGit(ctx, kb, "Common/draft.md", "", "Lagrangian", "lagrangian@local")
	if err != nil {
		t.Fatalf("DeleteAndPushRemoteGit: %v", err)
	}
	if res.CommitSHA == "" || !res.PulledRemote {
		t.Fatalf("expected commit sha and pulledRemote=true, got %+v", res)
	}

	// Verify bare remote reflects deletion and preserves keep.md
	lsTree := runGitTest(t, bareDir, "ls-tree", "-r", "--name-only", "main")
	if strings.Contains(lsTree, "Common/draft.md") {
		t.Fatalf("expected Common/draft.md deleted on remote, got:\n%s", lsTree)
	}
	if !strings.Contains(lsTree, "Common/keep.md") {
		t.Fatalf("expected Common/keep.md preserved on remote, got:\n%s", lsTree)
	}
}
