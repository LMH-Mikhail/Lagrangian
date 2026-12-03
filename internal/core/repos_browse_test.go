package core

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

func TestRepoBrowse_LocalAndRemoteGitLabAndBotTool(t *testing.T) {
	ctx := context.Background()
	svc := setupPhase1BotTestService(t)

	// 1. Local git repo with 2 branches & nested file
	scanRoot, _ := initTempGitRepo(t, "browse-local")
	repoDir := filepath.Join(scanRoot, "browse-local")
	if err := os.MkdirAll(filepath.Join(repoDir, "pkg"), 0o755); err != nil {
		t.Fatalf("mkdir pkg: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "hello.go"), []byte("package pkg\n\nfunc Hello() string { return \"main\" }\n"), 0o644); err != nil {
		t.Fatalf("write hello.go: %v", err)
	}
	runGitCmd(t, repoDir, "add", ".")
	runGitCmd(t, repoDir, "commit", "-m", "add pkg/hello.go")
	runGitCmd(t, repoDir, "checkout", "-b", "feat/v2")
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "hello.go"), []byte("package pkg\n\nfunc Hello() string { return \"v2\" }\n"), 0o644); err != nil {
		t.Fatalf("write hello.go v2: %v", err)
	}
	runGitCmd(t, repoDir, "add", ".")
	runGitCmd(t, repoDir, "commit", "-m", "update to v2")
	runGitCmd(t, repoDir, "checkout", "main")

	if _, err := svc.ScanLocalWorkspaceRepos(ctx, ScanLocalWorkspaceInput{
		Roots:    []string{scanRoot},
		MaxDepth: 2,
	}); err != nil {
		t.Fatalf("ScanLocalWorkspaceRepos: %v", err)
	}
	repos, err := svc.ListWorkspaceRepos(ctx, storage.WorkspaceRepoFilter{Query: "browse-local"})
	if err != nil || len(repos) != 1 {
		t.Fatalf("expected 1 local repo, got %d err=%v", len(repos), err)
	}
	localID := repos[0].ID

	// Root tree on current branch (main)
	rootTree, err := svc.ListRepoTree(ctx, localID, "main", "")
	if err != nil || len(rootTree.Entries) < 2 {
		t.Fatalf("ListRepoTree main root failed: err=%v entries=%+v", err, rootTree.Entries)
	}
	if rootTree.Entries[0].Type != "dir" || rootTree.Entries[0].Name != "pkg" {
		t.Fatalf("expected dir pkg sorted first, got %+v", rootTree.Entries)
	}

	// Read main vs feat/v2 via git show
	fMain, err := svc.ReadRepoFile(ctx, localID, "main", "pkg/hello.go", 64*1024)
	if err != nil || !strings.Contains(fMain.Content, `"main"`) {
		t.Fatalf("ReadRepoFile main failed: err=%v content=%q", err, fMain.Content)
	}
	fV2, err := svc.ReadRepoFile(ctx, localID, "feat/v2", "pkg/hello.go", 64*1024)
	if err != nil || !strings.Contains(fV2.Content, `"v2"`) {
		t.Fatalf("ReadRepoFile feat/v2 failed: err=%v content=%q", err, fV2.Content)
	}

	// Reject traversal & .git access
	if _, err := svc.ReadRepoFile(ctx, localID, "main", "../secret.txt", 1024); err == nil {
		t.Fatalf("expected .. path traversal to be rejected")
	}
	if _, err := svc.ReadRepoFile(ctx, localID, "main", ".git/config", 1024); err == nil {
		t.Fatalf("expected .git access to be rejected")
	}

	// 2. Remote GitLab repo browsing via API
	glSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v4/user":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":1,"username":"dev"}`))
		case r.URL.Path == "/api/v4/projects":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":99,"name":"remote-svc","path_with_namespace":"acme/remote-svc","default_branch":"main","web_url":"https://gl.example/acme/remote-svc","http_url_to_repo":"https://gl.example/acme/remote-svc.git"}]`))
		case strings.Contains(r.URL.Path, "/repository/branches"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"name":"main","default":true,"commit":{"id":"11112222","title":"init","committed_date":"2026-12-01T00:00:00Z"}}]`))
		case strings.Contains(r.URL.Path, "/repository/tree"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"name":"cmd","path":"cmd","type":"tree"},{"name":"go.mod","path":"go.mod","type":"blob"}]`))
		case strings.Contains(r.URL.Path, "/repository/files/"):
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("module acme/remote-svc\n\ngo 1.24\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer glSrv.Close()

	conn, err := svc.CreateConnection(ctx, CreateConnectionInput{
		Name: "GLBrowse", Kind: "code_host", Driver: "gitlab", BaseURL: glSrv.URL, Secret: "tok",
	})
	if err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}
	src, err := svc.CreateRepoSource(ctx, RepoSourceInput{
		Name: "GLSource", Mode: "remote_host", ConnectionID: conn.ID,
	})
	if err != nil {
		t.Fatalf("CreateRepoSource: %v", err)
	}
	if _, err := svc.SyncRepoSource(ctx, src.ID); err != nil {
		t.Fatalf("SyncRepoSource: %v", err)
	}
	remoteRepos, err := svc.ListWorkspaceRepos(ctx, storage.WorkspaceRepoFilter{Query: "remote-svc"})
	if err != nil || len(remoteRepos) != 1 {
		t.Fatalf("expected 1 remote repo, got %d err=%v", len(remoteRepos), err)
	}
	remoteID := remoteRepos[0].ID

	remTree, err := svc.ListRepoTree(ctx, remoteID, "main", "")
	if err != nil || len(remTree.Entries) != 2 || remTree.Entries[0].Name != "cmd" {
		t.Fatalf("remote ListRepoTree failed: err=%v entries=%+v", err, remTree.Entries)
	}
	remFile, err := svc.ReadRepoFile(ctx, remoteID, "main", "go.mod", 64*1024)
	if err != nil || !strings.Contains(remFile.Content, "module acme/remote-svc") {
		t.Fatalf("remote ReadRepoFile failed: err=%v content=%q", err, remFile.Content)
	}

	// 3. Bot tool browse_repo_code (read_only compatible)
	botRO, _ := svc.CreateBotInstance(ctx, BotInstanceInput{
		Name: "ROBrowseBot", Driver: "generic_webhook", Roles: []string{"all"}, Options: map[string]string{"tool_policy": "read_only"},
	})
	botTreeOut := decodeToolResult(t, svc.executeBotTool(ctx, botRO, "u1", false, false, "browse_repo_code", `{"action":"tree","repo":"remote-svc","ref":"main"}`))
	if botTreeOut["repo_name"] != "remote-svc" {
		t.Fatalf("browse_repo_code tree failed: %+v", botTreeOut)
	}
	botFileOut := decodeToolResult(t, svc.executeBotTool(ctx, botRO, "u1", false, false, "browse_repo_code", `{"action":"read_file","repo":"browse-local","ref":"feat/v2","path":"pkg/hello.go","start_line":3,"end_line":3}`))
	if !strings.Contains(botFileOut["content"].(string), `"v2"`) {
		t.Fatalf("browse_repo_code read_file failed: %+v", botFileOut)
	}
}
