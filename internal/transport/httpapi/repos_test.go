package httpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lagrangian-dev/lagrangian/internal/agentclient"
	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/core"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

func runRepoGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Tester",
		"GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=Tester",
		"GIT_COMMITTER_EMAIL=tester@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
}

func initTestRepoWithBareRemote(t *testing.T, root, name string) (repoDir, bareDir string) {
	t.Helper()
	bareDir = filepath.Join(root, name+".bare.git")
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runRepoGit(t, bareDir, "init", "--bare", "-b", "main")

	repoDir = filepath.Join(root, "workspace", name)
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runRepoGit(t, repoDir, "init", "-b", "main")
	runRepoGit(t, repoDir, "remote", "add", "origin", bareDir)
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# "+name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runRepoGit(t, repoDir, "add", ".")
	runRepoGit(t, repoDir, "commit", "-m", "initial commit")
	runRepoGit(t, repoDir, "push", "-u", "origin", "main")

	// Also create a second remote branch origin/release-1.0
	runRepoGit(t, repoDir, "switch", "-c", "release-1.0")
	if err := os.WriteFile(filepath.Join(repoDir, "VERSION"), []byte("1.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runRepoGit(t, repoDir, "add", ".")
	runRepoGit(t, repoDir, "commit", "-m", "release 1.0")
	runRepoGit(t, repoDir, "push", "-u", "origin", "release-1.0")
	runRepoGit(t, repoDir, "switch", "main")
	runRepoGit(t, repoDir, "branch", "-D", "release-1.0")
	return repoDir, bareDir
}

func TestWorkspaceReposLocalScanAndBranchActions(t *testing.T) {
	srv, _, token := setupAuthedPhase3Server(t)

	tmp := t.TempDir()
	repoDir, _ := initTestRepoWithBareRemote(t, tmp, "demo-svc")
	wsRoot := filepath.Join(tmp, "workspace")

	// 1. Scan local workspace
	rr := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/repos/scan/local", map[string]any{
		"roots":     []string{wsRoot},
		"max_depth": 4,
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("scan local failed: %d %s", rr.Code, rr.Body.String())
	}
	var scanRes core.ScanLocalWorkspaceResult
	if err := json.Unmarshal(rr.Body.Bytes(), &scanRes); err != nil {
		t.Fatal(err)
	}
	if scanRes.ScannedCount != 1 || scanRes.DirtyCount != 0 {
		t.Fatalf("unexpected scan result: %+v", scanRes)
	}

	// 2. List workspace repos
	rr = doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/repos", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("list repos failed: %d %s", rr.Code, rr.Body.String())
	}
	var listRes struct {
		Repos []domain.WorkspaceRepo `json:"repos"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &listRes); err != nil {
		t.Fatal(err)
	}
	if len(listRes.Repos) != 1 || listRes.Repos[0].Name != "demo-svc" || listRes.Repos[0].Branch != "main" {
		t.Fatalf("unexpected repo list: %+v", listRes.Repos)
	}
	wsID := listRes.Repos[0].WorkstationID
	resolvedPath := listRes.Repos[0].RepoPath

	// 3. Preview & execute create_branch (push_remote=false by default)
	rr = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/repos/actions/preview", map[string]any{
		"workstation_id": wsID,
		"repo_path":      resolvedPath,
		"operation":      "create_branch",
		"base_ref":       "origin/main",
		"target_branch":  "feat/local-only",
		"push_remote":    false,
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("preview create_branch failed: %d %s", rr.Code, rr.Body.String())
	}
	var previewJob domain.BranchActionJob
	_ = json.Unmarshal(rr.Body.Bytes(), &previewJob)
	if len(previewJob.Commands) != 1 {
		t.Fatalf("expected 1 command when push_remote=false, got %v", previewJob.Commands)
	}

	rr = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/repos/actions/"+previewJob.ID+"/execute", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("execute create_branch failed: %d %s", rr.Code, rr.Body.String())
	}
	var execJob domain.BranchActionJob
	_ = json.Unmarshal(rr.Body.Bytes(), &execJob)
	if execJob.Status != "succeeded" {
		t.Fatalf("expected succeeded, got %+v", execJob)
	}

	// Verify catalog refreshed to feat/local-only
	rr = doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/repos?branch=feat/local-only", nil)
	_ = json.Unmarshal(rr.Body.Bytes(), &listRes)
	if len(listRes.Repos) != 1 || listRes.Repos[0].Branch != "feat/local-only" {
		t.Fatalf("expected repo updated to feat/local-only, got %+v", listRes.Repos)
	}

	// 4. Dirty worktree safety check: create uncommitted file -> switch must fail
	if err := os.WriteFile(filepath.Join(repoDir, "dirty.txt"), []byte("uncommitted"), 0o644); err != nil {
		t.Fatal(err)
	}
	rr = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/repos/actions/preview", map[string]any{
		"workstation_id": wsID,
		"repo_path":      resolvedPath,
		"operation":      "switch_existing",
		"target_branch":  "origin/release-1.0",
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("preview failed: %d %s", rr.Code, rr.Body.String())
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &previewJob)
	rr = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/repos/actions/"+previewJob.ID+"/execute", nil)
	_ = json.Unmarshal(rr.Body.Bytes(), &execJob)
	if execJob.Status != "failed" {
		t.Fatalf("expected dirty worktree switch to fail, got %+v", execJob)
	}
	_ = os.Remove(filepath.Join(repoDir, "dirty.txt"))

	// 5. Switch to remote tracking branch origin/release-1.0 now that tree is clean
	rr = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/repos/actions/preview", map[string]any{
		"workstation_id": wsID,
		"repo_path":      resolvedPath,
		"operation":      "switch_existing",
		"target_branch":  "origin/release-1.0",
	})
	_ = json.Unmarshal(rr.Body.Bytes(), &previewJob)
	rr = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/repos/actions/"+previewJob.ID+"/execute", nil)
	_ = json.Unmarshal(rr.Body.Bytes(), &execJob)
	if execJob.Status != "succeeded" {
		t.Fatalf("expected switch_existing succeeded, got %+v", execJob)
	}

	// 6. Bind repo to a task and run prepare_task to switch back to main
	taskRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks", map[string]any{"title": "Repo Prepare Test"})
	var createdTask domain.Task
	_ = json.Unmarshal(taskRR.Body.Bytes(), &createdTask)
	bindRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks/"+createdTask.ID+"/repos", map[string]any{
		"workstation_id": wsID,
		"repo_name":      "demo-svc",
		"repo_path":      resolvedPath,
		"branch_name":    "main",
	})
	if bindRR.Code != http.StatusCreated {
		t.Fatalf("bind repo failed: %d %s", bindRR.Code, bindRR.Body.String())
	}
	rr = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/repos/actions/preview", map[string]any{
		"operation": "prepare_task",
		"task_id":   createdTask.ID,
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("preview prepare_task failed: %d %s", rr.Code, rr.Body.String())
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &previewJob)
	rr = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/repos/actions/"+previewJob.ID+"/execute", nil)
	_ = json.Unmarshal(rr.Body.Bytes(), &execJob)
	if execJob.Status != "succeeded" {
		t.Fatalf("expected prepare_task succeeded, got %+v", execJob)
	}
}

func TestRemoteWorkstationAgentRepoSyncAndBranchJobClaim(t *testing.T) {
	srv, svc, token := setupAuthedPhase3Server(t)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	tmp := t.TempDir()
	_, _ = initTestRepoWithBareRemote(t, tmp, "remote-app")
	wsRoot := filepath.Join(tmp, "workspace")

	agentCfg := agentclient.Config{
		ServerURL:      ts.URL,
		Token:          token,
		WorkstationID:  "ws:remote-macbook",
		Name:           "Remote-MacBook",
		EnableCodex:    false,
		EnableAnti:     false,
		WorkspaceRoots: []string{wsRoot},
		ScanDepth:      4,
	}

	// 1. Agent pushes workspace repo catalog on sync
	detail, _, err := agentclient.SyncOnceWithDetail(context.Background(), agentCfg, ts.Client())
	if err != nil {
		t.Fatalf("SyncOnceWithDetail: %v", err)
	}
	if detail.Result.WorkspaceReposSynced != 1 {
		t.Fatalf("expected 1 workspace repo synced, got %+v", detail.Result)
	}

	repos, err := svc.ListWorkspaceRepos(context.Background(), storage.WorkspaceRepoFilter{WorkstationID: "ws:remote-macbook"})
	if err != nil || len(repos) != 1 {
		t.Fatalf("expected 1 remote repo in catalog, got %+v err=%v", repos, err)
	}

	// 2. Preview & execute fetch -> queued for remote workstation
	previewJob, err := svc.PreviewBranchAction(context.Background(), core.PreviewBranchActionInput{
		WorkstationID: "ws:remote-macbook",
		RepoPath:      repos[0].RepoPath,
		Operation:     "fetch",
	})
	if err != nil {
		t.Fatalf("PreviewBranchAction: %v", err)
	}
	queuedJob, err := svc.ExecuteBranchAction(context.Background(), previewJob.ID)
	if err != nil {
		t.Fatalf("ExecuteBranchAction: %v", err)
	}
	if queuedJob.Status != "queued" {
		t.Fatalf("expected remote job status=queued, got %s", queuedJob.Status)
	}

	// 3. Agent claims, executes fetch locally, and reports back
	runRes, err := agentclient.ClaimAndExecuteBranchJobOnce(context.Background(), agentCfg, ts.Client())
	if err != nil {
		t.Fatalf("ClaimAndExecuteBranchJobOnce: %v", err)
	}
	if !runRes.Claimed || runRes.Status != "succeeded" {
		t.Fatalf("expected claimed & succeeded, got %+v", runRes)
	}

	finalJob, err := svc.GetBranchActionJob(context.Background(), previewJob.ID)
	if err != nil || finalJob.Status != "succeeded" {
		t.Fatalf("expected final job succeeded, got %+v err=%v", finalJob, err)
	}
}

func TestRepoSourcesThreeModesAndRemoteBranchAPI(t *testing.T) {
	srv, _, token := setupAuthedPhase3Server(t)

	// 1. server_local mode: create source & sync directly on server host
	tmp := t.TempDir()
	_, _ = initTestRepoWithBareRemote(t, tmp, "srv-repo")
	wsRoot := filepath.Join(tmp, "workspace")

	rr := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/repos/sources", map[string]any{
		"name":      "Server Local Repos",
		"mode":      "server_local",
		"roots":     []string{wsRoot},
		"max_depth": 4,
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("create server_local source failed: %d %s", rr.Code, rr.Body.String())
	}
	var srvSource domain.RepoSource
	_ = json.Unmarshal(rr.Body.Bytes(), &srvSource)

	rr = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/repos/sources/"+srvSource.ID+"/sync", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("sync server_local source failed: %d %s", rr.Code, rr.Body.String())
	}
	var syncRes core.SyncRepoSourceResult
	_ = json.Unmarshal(rr.Body.Bytes(), &syncRes)
	if syncRes.SyncedCount != 1 {
		t.Fatalf("expected 1 server_local repo synced, got %+v", syncRes)
	}

	// 2. workstation mode: create source & verify workstation_workspace_configs updated
	rr = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/repos/sources", map[string]any{
		"name":           "MacBook Pro Workspace",
		"mode":           "workstation",
		"workstation_id": "ws:mbp-dev",
		"roots":          []string{"/Users/dev/code"},
		"max_depth":      5,
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("create workstation source failed: %d %s", rr.Code, rr.Body.String())
	}
	var wsSource domain.RepoSource
	_ = json.Unmarshal(rr.Body.Bytes(), &wsSource)

	rr = doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/workstations/ws:mbp-dev/workspace-config", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("get workstation workspace-config failed: %d %s", rr.Code, rr.Body.String())
	}
	var wsCfg domain.WorkstationWorkspaceConfig
	_ = json.Unmarshal(rr.Body.Bytes(), &wsCfg)
	if len(wsCfg.Roots) != 1 || wsCfg.Roots[0] != "/Users/dev/code" {
		t.Fatalf("expected workstation workspace-config mirrored, got %+v", wsCfg)
	}

	// 3. remote_host mode: mock GitLab API, create connection + remote_host source, sync & create remote branch
	var mu sync.Mutex
	branches := []map[string]any{
		{
			"name":    "main",
			"default": true,
			"commit": map[string]any{
				"id":             "abc1234567890",
				"committed_date": "2026-11-30T10:00:00Z",
				"title":          "init remote main",
			},
		},
	}
	mockGL := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v4/user" && r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(map[string]any{"username": "tester", "name": "Tester"})
			return
		}
		if r.URL.Path == "/api/v4/projects" && r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":                  101,
					"name":                "cloud-api",
					"path_with_namespace": "team/cloud-api",
					"default_branch":      "main",
					"web_url":             "https://gitlab.example/team/cloud-api",
				},
			})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/repository/branches") {
			mu.Lock()
			defer mu.Unlock()
			if r.Method == http.MethodGet {
				_ = json.NewEncoder(w).Encode(branches)
				return
			}
			if r.Method == http.MethodPost {
				var body struct {
					Branch string `json:"branch"`
					Ref    string `json:"ref"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				created := map[string]any{
					"name":    body.Branch,
					"default": false,
					"commit": map[string]any{
						"id":             "def9876543210",
						"committed_date": "2026-11-30T11:00:00Z",
						"title":          "branched from " + body.Ref,
					},
				}
				branches = append(branches, created)
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(created)
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer mockGL.Close()

	// Create GitLab integration connection
	connRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/integrations/connections", map[string]any{
		"name":      "Mock GitLab",
		"kind":      "code_host",
		"driver":    "gitlab",
		"base_url":  mockGL.URL,
		"auth_type": "pat",
		"secret":    "glpat-test-token",
		"enabled":   true,
	})
	if connRR.Code != http.StatusCreated {
		t.Fatalf("create gitlab integration failed: %d %s", connRR.Code, connRR.Body.String())
	}
	var glConn domain.IntegrationConnection
	_ = json.Unmarshal(connRR.Body.Bytes(), &glConn)

	// Create remote_host source
	rr = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/repos/sources", map[string]any{
		"name":          "Mock GitLab Catalog",
		"mode":          "remote_host",
		"connection_id": glConn.ID,
		"search_filter": "cloud",
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("create remote_host source failed: %d %s", rr.Code, rr.Body.String())
	}
	var remoteSource domain.RepoSource
	_ = json.Unmarshal(rr.Body.Bytes(), &remoteSource)

	// Sync remote_host source
	rr = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/repos/sources/"+remoteSource.ID+"/sync", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("sync remote_host source failed: %d %s", rr.Code, rr.Body.String())
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &syncRes)
	if syncRes.SyncedCount != 1 {
		t.Fatalf("expected 1 remote repo synced, got %+v", syncRes)
	}

	// Verify filtered listing by source_mode=remote_host
	rr = doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/repos?source_mode=remote_host", nil)
	var listRes struct {
		Repos []domain.WorkspaceRepo `json:"repos"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &listRes)
	if len(listRes.Repos) != 1 || listRes.Repos[0].RepoPath != "team/cloud-api" || listRes.Repos[0].SourceMode != "remote_host" {
		t.Fatalf("unexpected remote_host repos: %+v", listRes.Repos)
	}
	remoteRepo := listRes.Repos[0]

	// Preview & execute create_branch on remote_host repo via GitLab API
	rr = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/repos/actions/preview", map[string]any{
		"workstation_id": remoteRepo.WorkstationID,
		"repo_path":      remoteRepo.RepoPath,
		"operation":      "create_branch",
		"base_ref":       "main",
		"target_branch":  "feat/remote-api",
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("preview remote create_branch failed: %d %s", rr.Code, rr.Body.String())
	}
	var previewJob domain.BranchActionJob
	_ = json.Unmarshal(rr.Body.Bytes(), &previewJob)

	rr = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/repos/actions/"+previewJob.ID+"/execute", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("execute remote create_branch failed: %d %s", rr.Code, rr.Body.String())
	}
	var execJob domain.BranchActionJob
	_ = json.Unmarshal(rr.Body.Bytes(), &execJob)
	if execJob.Status != "succeeded" {
		t.Fatalf("expected remote create_branch succeeded, got %+v", execJob)
	}

	// Verify remote_branches updated with feat/remote-api
	rr = doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/repos?source_mode=remote_host", nil)
	_ = json.Unmarshal(rr.Body.Bytes(), &listRes)
	foundBranch := false
	for _, b := range listRes.Repos[0].RemoteBranches {
		if b == "feat/remote-api" {
			foundBranch = true
		}
	}
	if !foundBranch {
		t.Fatalf("expected feat/remote-api in remote_branches, got %v", listRes.Repos[0].RemoteBranches)
	}

	// 4. Verify component status reports workspace_repo as ready
	rr = doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/components", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("list components failed: %d %s", rr.Code, rr.Body.String())
	}
	var compRes struct {
		Components []components.Status `json:"components"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &compRes)
	foundReady := false
	for _, c := range compRes.Components {
		if c.Kind == components.KindWorkspaceRepo && c.State == components.HealthReady {
			foundReady = true
		}
	}
	if !foundReady {
		t.Fatalf("expected workspace_repo component ready, got %+v", compRes.Components)
	}
}

func TestProjectManualDefaultBranchOverrideAndClear(t *testing.T) {
	srv, _, token := setupAuthedPhase3Server(t)

	tmp := t.TempDir()
	_, _ = initTestRepoWithBareRemote(t, tmp, "my-product")
	wsRoot := filepath.Join(tmp, "workspace")

	// Create server_local source and sync
	rr := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/repos/sources", map[string]any{
		"name":      "Local Products",
		"mode":      "server_local",
		"roots":     []string{wsRoot},
		"max_depth": 4,
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("create source failed: %d %s", rr.Code, rr.Body.String())
	}
	var src domain.RepoSource
	_ = json.Unmarshal(rr.Body.Bytes(), &src)

	rr = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/repos/sources/"+src.ID+"/sync", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("sync source failed: %d %s", rr.Code, rr.Body.String())
	}

	// 1. Manually pin main branch to release-1.0
	rr = doAuthedJSON(t, srv, token, http.MethodPut, "/api/v1/repos/project-settings", map[string]any{
		"project_name":   "my-product",
		"default_branch": "release-1.0",
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("set project default branch failed: %d %s", rr.Code, rr.Body.String())
	}

	// 2. Re-sync source -> manual override MUST persist
	rr = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/repos/sources/"+src.ID+"/sync", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("resync source failed: %d %s", rr.Code, rr.Body.String())
	}

	// Verify /api/v1/repos reports manual default_branch=release-1.0
	rr = doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/repos", nil)
	var listRes struct {
		Repos []domain.WorkspaceRepo `json:"repos"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &listRes)
	if len(listRes.Repos) != 1 || listRes.Repos[0].DefaultBranch != "release-1.0" || listRes.Repos[0].DefaultBranchSource != "manual" {
		t.Fatalf("expected manual default_branch=release-1.0 after resync, got %+v", listRes.Repos)
	}

	// Verify /api/v1/system/orbit Ring-3 project node reflects release-1.0 + manual source
	rr = doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/system/orbit", nil)
	var orb domain.OrbitSnapshot
	_ = json.Unmarshal(rr.Body.Bytes(), &orb)
	foundProj := false
	for _, n := range orb.Nodes {
		if n.Ring == 3 && n.Kind == "project" && n.Label == "my-product" {
			foundProj = true
			if n.Meta["default_branch"] != "release-1.0" || n.Meta["default_branch_source"] != "manual" {
				t.Fatalf("expected orbit project node default_branch=release-1.0 (manual), got %+v", n.Meta)
			}
		}
	}
	if !foundProj {
		t.Fatalf("expected Ring-3 project node my-product in orbit snapshot")
	}

	// 3. Clear manual override (default_branch: "") -> falls back to auto (main)
	rr = doAuthedJSON(t, srv, token, http.MethodPut, "/api/v1/repos/project-settings", map[string]any{
		"project_name":   "my-product",
		"default_branch": "",
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("clear project default branch failed: %d %s", rr.Code, rr.Body.String())
	}
	rr = doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/repos", nil)
	_ = json.Unmarshal(rr.Body.Bytes(), &listRes)
	if len(listRes.Repos) != 1 || listRes.Repos[0].DefaultBranch != "main" || listRes.Repos[0].DefaultBranchSource != "auto" {
		t.Fatalf("expected auto default_branch=main after clear, got %+v", listRes.Repos)
	}
}
