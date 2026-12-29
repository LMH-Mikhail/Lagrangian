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

func TestHTMLDocScanReadWriteIndexAndGraph(t *testing.T) {
	dir := t.TempDir()
	kb := domain.KnowledgeBase{
		ID:         "kb-html",
		Name:       "HTML KB",
		SourceType: "local_dir",
		Location:   dir,
	}

	rawHTML := `<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8">
  <title>跨产品巡检项对比矩阵</title>
  <style>
    #app { color: #1d4ed8; }
    table { border-collapse: collapse; }
  </style>
</head>
<body>
  <h1>忽略H1因已有Title</h1>
  <table>
    <tr><th>检查项</th><th>ProductA</th><th>ProductB</th></tr>
    <tr><td>磁盘容量</td><td>支持</td><td>不支持</td></tr>
  </table>
  <script>
    const fakeWiki = [[index]];
    const fakeMd = "[link](index.md)";
    const trick = "<style>ignored</style>";
    console.log(fakeWiki, fakeMd, trick);
  </script>
</body>
</html>`

	written, err := WriteDoc(kb, "reports/compare.html", rawHTML)
	if err != nil {
		t.Fatalf("WriteDoc .html failed: %v", err)
	}
	if written.Doc.Title != "跨产品巡检项对比矩阵" {
		t.Fatalf("unexpected HTML title: %q", written.Doc.Title)
	}
	if strings.Contains(written.Body, "fakeWiki") || strings.Contains(written.Body, "#1d4ed8") || strings.Contains(written.Body, "border-collapse") {
		t.Fatalf("expected script/style stripped from indexed body, got:\n%s", written.Body)
	}
	if !strings.Contains(written.Body, "磁盘容量") || !strings.Contains(written.Body, "ProductA") || !strings.Contains(written.Body, "ProductB") {
		t.Fatalf("expected visible table text preserved in indexed body, got:\n%s", written.Body)
	}

	// Fallback to <h1> when <title> is absent, and never capture CSS "#app"
	noTitleHTML := `<style>#panel { color: #ff0; }</style><body><h1><span>KDM</span> 巡检项清单</h1><p>正文内容</p></body>`
	if _, err := WriteDoc(kb, "reports/fallback.htm", noTitleHTML); err != nil {
		t.Fatalf("WriteDoc .htm failed: %v", err)
	}

	// Markdown doc linking to HTML docs via both WikiLink (no ext) and relative link
	mdContent := "# 索引\n\n参考 [[compare]] 与 [KDM清单](./reports/fallback.htm)。\n"
	if _, err := WriteDoc(kb, "index.md", mdContent); err != nil {
		t.Fatalf("WriteDoc index.md failed: %v", err)
	}

	// ReadDoc must return unmodified raw HTML (including <script>/<style>)
	readBack, err := ReadDoc(kb, "reports/compare.html")
	if err != nil {
		t.Fatalf("ReadDoc .html failed: %v", err)
	}
	if readBack.Content != rawHTML {
		t.Fatalf("ReadDoc should return raw HTML verbatim")
	}

	// ScanDocs should index .md, .html, and .htm cleanly
	scanned, err := ScanDocs(kb.ID, dir)
	if err != nil {
		t.Fatalf("ScanDocs failed: %v", err)
	}
	if len(scanned) != 3 {
		t.Fatalf("expected 3 scanned docs, got %d", len(scanned))
	}
	titles := map[string]string{}
	for _, d := range scanned {
		titles[d.Doc.RelPath] = d.Doc.Title
	}
	if titles["reports/fallback.htm"] != "KDM 巡检项清单" {
		t.Fatalf("expected <h1> fallback title, got %q", titles["reports/fallback.htm"])
	}

	// BuildGraph: index.md -> reports/compare.html & reports/fallback.htm; HTML docs emit 0 outgoing edges
	graph := BuildGraph(kb, scanned)
	if len(graph.Nodes) != 3 {
		t.Fatalf("expected 3 graph nodes, got %d", len(graph.Nodes))
	}
	if len(graph.Edges) != 2 {
		t.Fatalf("expected exactly 2 edges (md -> html/htm, zero false edges from html), got %+v", graph.Edges)
	}
	for _, e := range graph.Edges {
		if e.Source != "index.md" {
			t.Fatalf("unexpected outgoing edge from non-md doc: %+v", e)
		}
	}
	for _, n := range graph.Nodes {
		if n.ID == "reports/compare.html" && (n.InLinks != 1 || n.OutLinks != 0) {
			t.Fatalf("unexpected compare.html degree: %+v", n)
		}
		if n.ID == "reports/fallback.htm" && (n.InLinks != 1 || n.OutLinks != 0) {
			t.Fatalf("unexpected fallback.htm degree: %+v", n)
		}
	}

	// DeleteDoc works for .html
	if _, err := DeleteDoc(kb, "reports/compare.html"); err != nil {
		t.Fatalf("DeleteDoc .html failed: %v", err)
	}
}
