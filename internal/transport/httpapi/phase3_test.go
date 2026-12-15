package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lagrangian-dev/lagrangian/internal/agentclient"
	"github.com/lagrangian-dev/lagrangian/internal/config"
	"github.com/lagrangian-dev/lagrangian/internal/core"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/platform/paths"
	"github.com/lagrangian-dev/lagrangian/internal/platform/secrets"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
	"github.com/lagrangian-dev/lagrangian/internal/transport/httpapi"
	"github.com/lagrangian-dev/lagrangian/internal/transport/mcp"
)

func setupAuthedPhase3Server(t *testing.T) (*httpapi.Server, *core.Service, string) {
	t.Helper()
	home := t.TempDir()
	layout, err := paths.Resolve(home)
	if err != nil {
		t.Fatalf("resolve paths: %v", err)
	}
	sec, err := secrets.NewFileStore(layout.SecretsDir)
	if err != nil {
		t.Fatalf("open secrets: %v", err)
	}
	svc, err := core.NewService(layout, layout.ConfigFile, sec)
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })

	res, err := svc.InitSetup(core.SetupInitInput{
		Mode:        "server",
		Port:        19000,
		AuthEnabled: true,
		DataDir:     layout.DataDir,
	})
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	return httpapi.NewServer(svc), svc, res.GeneratedToken
}

func createSyntheticCodexAndAntigravityDirs(t *testing.T) (codexDir, antiDir string) {
	t.Helper()
	codexDir = filepath.Join(t.TempDir(), "codex-home")
	sessionDir := filepath.Join(codexDir, "sessions", "2026", "11", "27")
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	codexRollout := strings.Join([]string{
		`{"timestamp":"2026-11-27T08:00:00Z","type":"session_meta","payload":{"id":"codex-sess-001","cwd":"/workspace/demo-service","timestamp":"2026-11-27T08:00:00Z"}}`,
		`{"timestamp":"2026-11-27T08:00:05Z","type":"event_msg","payload":{"type":"user_message","message":"修复认证超时问题，注意不要泄露 ghp_1234567890abcdef123456 和 Bearer supersecrettoken9988"}}`,
		`{"timestamp":"2026-11-27T08:01:00Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"git clone https://alice:topsecretpass@git.example.com/team/demo.git"}}`,
		`{"timestamp":"2026-11-27T08:02:00Z","type":"event_msg","payload":{"type":"agent_message","message":"已完成超时参数修复并通过单元测试。"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(sessionDir, "rollout-2026-11-27-001.jsonl"), []byte(codexRollout), 0o600); err != nil {
		t.Fatal(err)
	}

	antiDir = filepath.Join(t.TempDir(), "antigravity-home")
	convDir := filepath.Join(antiDir, "brain", "conv-ag-001")
	logDir := filepath.Join(convDir, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	transcript := strings.Join([]string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-11-27T09:00:00Z","content":"设计 MCP 网关权限模型，临时测试 token glpat-abcdef1234567890 和 api_key=sk-testsecret9999999999"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-11-27T09:05:00Z","content":"采用默认只读白名单，通过 allow_write 显式控制写工具暴露。","tool_calls":[{"name":"write_file","arguments":{"Path":"/workspace/lagrangian/internal/transport/mcp/server.go"}}]}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(logDir, "transcript.jsonl"), []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(convDir, "implementation_plan.md"), []byte("# MCP 网关设计计划\n\n支持 Streamable HTTP 与 stdio。\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return codexDir, antiDir
}

func doAuthedJSON(t *testing.T, handler http.Handler, token, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	return rr
}

func TestPhase3LocalAgentSyncAndPrivacyRedaction(t *testing.T) {
	srv, _, token := setupAuthedPhase3Server(t)
	codexDir, antiDir := createSyntheticCodexAndAntigravityDirs(t)

	// 1. Configure local_direct AgentSources for Codex and Antigravity
	rr := doAuthedJSON(t, srv, token, http.MethodPut, "/api/v1/config/components/agent_source", map[string]any{
		"slots": []config.ComponentSlot{
			{
				ID:      "agent-codex-local",
				Name:    "本机 Codex",
				Driver:  "codex",
				Enabled: true,
				Options: map[string]string{
					"mode":           "local_direct",
					"base_dir":       codexDir,
					"redact_secrets": "true",
				},
			},
			{
				ID:      "agent-ag-local",
				Name:    "本机 Antigravity",
				Driver:  "antigravity",
				Enabled: true,
				Options: map[string]string{
					"mode":           "local_direct",
					"base_dir":       antiDir,
					"redact_secrets": "true",
				},
			},
		},
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("update agent_source config failed: %d %s", rr.Code, rr.Body.String())
	}

	// 2. Trigger local direct scan
	rr = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/agents/sync/local", map[string]any{})
	if rr.Code != http.StatusOK {
		t.Fatalf("local agent sync failed: %d %s", rr.Code, rr.Body.String())
	}
	var syncRes domain.WorkstationSyncResult
	if err := json.Unmarshal(rr.Body.Bytes(), &syncRes); err != nil {
		t.Fatalf("decode sync result: %v", err)
	}
	if syncRes.ThreadsSynced != 2 {
		t.Fatalf("expected 2 threads synced, got %d (warnings=%v)", syncRes.ThreadsSynced, syncRes.Warnings)
	}
	if syncRes.EvidenceSynced < 4 {
		t.Fatalf("expected >= 4 evidence items synced, got %d", syncRes.EvidenceSynced)
	}

	// 3. List threads & verify strict privacy redaction (zero raw secrets)
	rr = doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/agents/threads", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("list threads failed: %d %s", rr.Code, rr.Body.String())
	}
	rawList := rr.Body.String()
	for _, forbidden := range []string{"ghp_1234567890abcdef123456", "supersecrettoken9988", "topsecretpass", "glpat-abcdef1234567890", "sk-testsecret9999999999"} {
		if strings.Contains(rawList, forbidden) {
			t.Fatalf("privacy violation: raw secret %q leaked in thread list", forbidden)
		}
	}

	var listResp struct {
		Items []domain.AgentThread `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode thread list: %v", err)
	}
	if len(listResp.Items) != 2 {
		t.Fatalf("expected 2 threads, got %d", len(listResp.Items))
	}

	// Inspect thread detail & verify evidence redaction too
	for _, item := range listResp.Items {
		drr := doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/agents/threads/"+item.ID, nil)
		if drr.Code != http.StatusOK {
			t.Fatalf("get thread detail failed: %d %s", drr.Code, drr.Body.String())
		}
		detailRaw := drr.Body.String()
		for _, forbidden := range []string{"ghp_1234567890abcdef123456", "supersecrettoken9988", "topsecretpass", "glpat-abcdef1234567890", "sk-testsecret9999999999"} {
			if strings.Contains(detailRaw, forbidden) {
				t.Fatalf("privacy violation: raw secret %q leaked in thread detail", forbidden)
			}
		}
		if !strings.Contains(detailRaw, "REDACTED") {
			t.Fatalf("expected REDACTED marker in thread detail: %s", detailRaw)
		}
	}
}

func TestPhase3RemoteAgentPushReconcileAndTaskBinding(t *testing.T) {
	srv, svc, token := setupAuthedPhase3Server(t)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	codexDir, antiDir := createSyntheticCodexAndAntigravityDirs(t)

	// Create a real temp git repo, bind initial commit to a task, then amend commit (simulating rebase)
	repoDir := filepath.Join(t.TempDir(), "edge-repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCmd := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Dev", "GIT_AUTHOR_EMAIL=dev@example.com",
			"GIT_COMMITTER_NAME=Dev", "GIT_COMMITTER_EMAIL=dev@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGitCmd("init", "-b", "feat/phase3")
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\nfunc main(){}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd("add", ".")
	runGitCmd("commit", "-m", "init repo")
	if err := os.WriteFile(filepath.Join(repoDir, "feature.txt"), []byte("hello phase 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd("add", ".")
	runGitCmd("commit", "-m", "feat: add phase 3 sync")
	oldSHA := runGitCmd("rev-parse", "HEAD")

	task, err := svc.CreateTask(context.Background(), core.CreateTaskInput{
		Title:    "跨机工作节点同步验证",
		Status:   "in_progress",
		Priority: "high",
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if _, err := svc.BindRepo(context.Background(), task.ID, core.BindRepoInput{
		RepoName:   "edge-repo",
		RepoPath:   repoDir,
		BranchName: "feat/phase3",
	}); err != nil {
		t.Fatalf("bind repo: %v", err)
	}
	cands, _, err := svc.CommitCandidates(context.Background(), task.ID, 10)
	if err != nil || len(cands) == 0 {
		t.Fatalf("list commit candidates failed: err=%v len=%d", err, len(cands))
	}
	var targetCand domain.CommitCandidate
	for _, c := range cands {
		if c.SHA == oldSHA {
			targetCand = c
			break
		}
	}
	if targetCand.SHA == "" {
		t.Fatalf("candidate %s not found in %+v", oldSHA, cands)
	}
	if _, _, err := svc.BindCommits(context.Background(), task.ID, []core.BindCommitInput{{
		RepoName:    targetCand.RepoName,
		BranchName:  targetCand.BranchName,
		SHA:         targetCand.SHA,
		Title:       targetCand.Title,
		Author:      targetCand.Author,
		CommittedAt: targetCand.CommittedAt,
		PatchID:     targetCand.PatchID,
		Source:      "manual",
	}}); err != nil {
		t.Fatalf("bind initial commit: %v", err)
	}

	// Amend commit message (same patch-id, new SHA -> simulates rebase!)
	runGitCmd("commit", "--amend", "-m", "feat: add phase 3 sync (rebased)")
	newSHA := runGitCmd("rev-parse", "HEAD")
	if newSHA == oldSHA {
		t.Fatalf("expected amended commit SHA to change")
	}

	// Execute remote lagrangian-agent push
	res, warnings, err := agentclient.SyncOnce(context.Background(), agentclient.Config{
		ServerURL:      ts.URL,
		Token:          token,
		WorkstationID:  "ws-remote-linux-01",
		Name:           "Linux-Dev-Box",
		CodexDir:       codexDir,
		AntigravityDir: antiDir,
		EnableCodex:    true,
		EnableAnti:     true,
		RepoPaths:      []string{repoDir},
	}, ts.Client())
	if err != nil {
		t.Fatalf("agentclient.SyncOnce failed: %v (warnings=%v)", err, warnings)
	}
	if res.Workstation.ID != "ws-remote-linux-01" || res.ThreadsSynced != 2 || res.ReposProcessed != 1 || res.CommitsReconciled != 1 {
		t.Fatalf("unexpected remote sync result: %+v", res)
	}

	// Verify workstations API & OrbitSnapshot reflect online workstation
	wsRR := doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/workstations", nil)
	if wsRR.Code != http.StatusOK || !strings.Contains(wsRR.Body.String(), "ws-remote-linux-01") {
		t.Fatalf("workstations list mismatch: %d %s", wsRR.Code, wsRR.Body.String())
	}
	orbRR := doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/system/orbit", nil)
	var orb domain.OrbitSnapshot
	if err := json.Unmarshal(orbRR.Body.Bytes(), &orb); err != nil {
		t.Fatalf("decode orbit: %v", err)
	}
	if orb.Stats.ConnectedWorkstations != 1 {
		t.Fatalf("expected 1 connected workstation in orbit, got %d", orb.Stats.ConnectedWorkstations)
	}

	// Bind synced agent thread to task and verify TaskDetail includes it
	threads, err := svc.ListAgentThreads(context.Background(), storage.AgentThreadFilter{WorkstationID: "ws-remote-linux-01"})
	if err != nil || len(threads) != 2 {
		t.Fatalf("expected 2 threads for remote workstation, got err=%v len=%d", err, len(threads))
	}

	linkRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks/"+task.ID+"/agent-threads", map[string]string{
		"thread_id": threads[0].ID,
	})
	if linkRR.Code != http.StatusCreated {
		t.Fatalf("link agent thread failed: %d %s", linkRR.Code, linkRR.Body.String())
	}

	detail, err := svc.GetTaskDetail(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("get task detail: %v", err)
	}
	if len(detail.AgentThreads) != 1 || detail.AgentThreads[0].ID != threads[0].ID {
		t.Fatalf("expected linked agent thread in task detail, got %+v", detail.AgentThreads)
	}
	// Verify rebased commit replaced oldSHA
	foundNew := false
	for _, c := range detail.Commits {
		if c.SHA == newSHA && c.Source == "rebase" {
			foundNew = true
		}
	}
	if !foundNew {
		t.Fatalf("expected reconciled commit %s in task commits: %+v", newSHA, detail.Commits)
	}

	// Unlink agent thread
	unRR := doAuthedJSON(t, srv, token, http.MethodDelete, "/api/v1/tasks/"+task.ID+"/agent-threads/"+threads[0].ID, nil)
	if unRR.Code != http.StatusOK {
		t.Fatalf("unlink agent thread failed: %d %s", unRR.Code, unRR.Body.String())
	}
}

func TestPhase3MCPGatewayHTTPAndStdio(t *testing.T) {
	srv, svc, token := setupAuthedPhase3Server(t)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Seed a task for read tests
	seedTask, err := svc.CreateTask(context.Background(), core.CreateTaskInput{
		Title:    "MCP 检索验证任务",
		Status:   "in_progress",
		Priority: "high",
	})
	if err != nil {
		t.Fatalf("seed task: %v", err)
	}

	// 1. Missing Bearer token -> 401
	unauthRR := doAuthedJSON(t, srv, "", http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
	})
	if unauthRR.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", unauthRR.Code)
	}

	// 2. MCP disabled -> 403
	disabledRR := doAuthedJSON(t, srv, token, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
	})
	if disabledRR.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when mcp disabled, got %d %s", disabledRR.Code, disabledRR.Body.String())
	}

	// 3. Enable MCP in read-only mode
	updRR := doAuthedJSON(t, srv, token, http.MethodPut, "/api/v1/config/components/mcp_gateway", map[string]any{
		"mcp": config.MCPConfig{
			Enabled:    true,
			Transport:  "http_sse",
			AllowWrite: false,
		},
	})
	if updRR.Code != http.StatusOK {
		t.Fatalf("enable mcp failed: %d %s", updRR.Code, updRR.Body.String())
	}

	// initialize
	initRR := doAuthedJSON(t, srv, token, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{},
	})
	if initRR.Code != http.StatusOK || !strings.Contains(initRR.Body.String(), "lagrangian-mcp") {
		t.Fatalf("mcp initialize failed: %d %s", initRR.Code, initRR.Body.String())
	}

	// tools/list in read-only mode should NOT contain write tools
	listRR := doAuthedJSON(t, srv, token, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/list",
	})
	if listRR.Code != http.StatusOK {
		t.Fatalf("mcp tools/list failed: %d %s", listRR.Code, listRR.Body.String())
	}
	if strings.Contains(listRR.Body.String(), "lagrangian_create_task") {
		t.Fatalf("write tool should not be exposed when allow_write=false")
	}
	if !strings.Contains(listRR.Body.String(), "lagrangian_list_tasks") {
		t.Fatalf("expected read tool lagrangian_list_tasks in catalog")
	}

	// tools/call read tool succeeds
	readCallRR := doAuthedJSON(t, srv, token, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "lagrangian_get_task",
			"arguments": map[string]any{"task_id": seedTask.ID},
		},
	})
	if readCallRR.Code != http.StatusOK || !strings.Contains(readCallRR.Body.String(), "MCP 检索验证任务") {
		t.Fatalf("mcp read tool call failed: %d %s", readCallRR.Code, readCallRR.Body.String())
	}

	// tools/call write tool rejected in read-only mode
	denyRR := doAuthedJSON(t, srv, token, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "lagrangian_create_task",
			"arguments": map[string]any{"title": "不应被创建"},
		},
	})
	if denyRR.Code != http.StatusOK || !strings.Contains(denyRR.Body.String(), "-32003") {
		t.Fatalf("expected JSON-RPC -32003 write denied, got %d %s", denyRR.Code, denyRR.Body.String())
	}

	// Streamable HTTP SSE framing check
	sseReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":5,"method":"ping"}`))
	sseReq.Header.Set("Content-Type", "application/json")
	sseReq.Header.Set("Accept", "text/event-stream")
	sseReq.Header.Set("Authorization", "Bearer "+token)
	sseRR := httptest.NewRecorder()
	srv.ServeHTTP(sseRR, sseReq)
	if sseRR.Code != http.StatusOK || !strings.HasPrefix(sseRR.Header().Get("Content-Type"), "text/event-stream") || !strings.Contains(sseRR.Body.String(), "event: message") {
		t.Fatalf("expected SSE formatted response, got %d ct=%s body=%s", sseRR.Code, sseRR.Header().Get("Content-Type"), sseRR.Body.String())
	}

	// 4. Enable allow_write=true -> write tools work
	updRR = doAuthedJSON(t, srv, token, http.MethodPut, "/api/v1/config/components/mcp_gateway", map[string]any{
		"mcp": config.MCPConfig{
			Enabled:    true,
			Transport:  "http_sse",
			AllowWrite: true,
		},
	})
	if updRR.Code != http.StatusOK {
		t.Fatalf("enable mcp allow_write failed: %d %s", updRR.Code, updRR.Body.String())
	}

	createCallRR := doAuthedJSON(t, srv, token, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      6,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "lagrangian_create_task",
			"arguments": map[string]any{"title": "由 MCP 创建的任务", "priority": "urgent"},
		},
	})
	if createCallRR.Code != http.StatusOK || !strings.Contains(createCallRR.Body.String(), "由 MCP 创建的任务") {
		t.Fatalf("mcp write tool create_task failed: %d %s", createCallRR.Code, createCallRR.Body.String())
	}

	// 5. Direct stdio round-trip
	gw := mcp.NewGateway(svc)
	stdioIn := strings.NewReader(
		`{"jsonrpc":"2.0","id":10,"method":"initialize"}` + "\n" +
			`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" +
			`{"jsonrpc":"2.0","id":11,"method":"resources/read","params":{"uri":"lagrangian://orbit"}}` + "\n",
	)
	var stdioOut bytes.Buffer
	if err := gw.ServeStdio(context.Background(), stdioIn, &stdioOut); err != nil {
		t.Fatalf("ServeStdio failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(stdioOut.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "lagrangian-mcp") || !strings.Contains(lines[1], "Lagrangian Core") {
		t.Fatalf("unexpected direct stdio output: %s", stdioOut.String())
	}

	// 6. Remote stdio proxy round-trip against live httptest.Server with Bearer Token
	proxyIn := strings.NewReader(
		`{"jsonrpc":"2.0","id":20,"method":"tools/list"}` + "\n" +
			`{"jsonrpc":"2.0","id":21,"method":"tools/call","params":{"name":"lagrangian_add_progress","arguments":{"task_id":"` + seedTask.ID + `","title":"MCP stdio 代理进展","body":"跨机调用成功"}}}` + "\n",
	)
	var proxyOut bytes.Buffer
	if err := mcp.ServeStdioProxy(context.Background(), ts.URL, token, proxyIn, &proxyOut); err != nil {
		t.Fatalf("ServeStdioProxy failed: %v", err)
	}
	pLines := strings.Split(strings.TrimSpace(proxyOut.String()), "\n")
	if len(pLines) != 2 || !strings.Contains(pLines[0], "lagrangian_create_task") || !strings.Contains(pLines[1], "MCP stdio 代理进展") {
		t.Fatalf("unexpected stdio proxy output: %s", proxyOut.String())
	}
}

func TestPhase3PerWorkstationSourcesAndServerAuthoritativeSync(t *testing.T) {
	srv, svc, token := setupAuthedPhase3Server(t)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	codexDir, antiDir := createSyntheticCodexAndAntigravityDirs(t)

	// 1. Pre-create a remote workstation via API (pending state, 0 sources)
	createRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/workstations", map[string]any{
		"id":   "ws-laptop-01",
		"name": "Dev-Laptop",
		"mode": "remote_push",
	})
	if createRR.Code != http.StatusCreated {
		t.Fatalf("create remote workstation failed: %d %s", createRR.Code, createRR.Body.String())
	}
	var createdWS domain.WorkstationSummary
	if err := json.Unmarshal(createRR.Body.Bytes(), &createdWS); err != nil {
		t.Fatalf("decode created ws: %v", err)
	}
	if createdWS.Status != "pending" || len(createdWS.Sources) != 0 {
		t.Fatalf("expected pending remote ws with 0 sources, got status=%s sources=%d", createdWS.Status, len(createdWS.Sources))
	}

	// 2. First lagrangian-agent sync registers initial sources from CLI flags (both codex + antigravity)
	res1, warnings1, err := agentclient.SyncOnce(context.Background(), agentclient.Config{
		ServerURL:      ts.URL,
		Token:          token,
		WorkstationID:  "ws-laptop-01",
		Name:           "Dev-Laptop",
		CodexDir:       codexDir,
		AntigravityDir: antiDir,
		EnableCodex:    true,
		EnableAnti:     true,
	}, ts.Client())
	if err != nil {
		t.Fatalf("first SyncOnce failed: %v (warnings=%v)", err, warnings1)
	}
	if len(res1.EffectiveSources) != 2 || res1.ThreadsSynced != 2 {
		t.Fatalf("expected 2 registered sources and 2 threads synced, got sources=%d threads=%d", len(res1.EffectiveSources), res1.ThreadsSynced)
	}

	// 3. Modify antigravity source on server UI/API: disable antigravity!
	var antiSourceID string
	for _, src := range res1.EffectiveSources {
		if src.Driver == "antigravity" {
			antiSourceID = src.ID
		}
	}
	if antiSourceID == "" {
		t.Fatalf("missing antigravity source ID in %+v", res1.EffectiveSources)
	}
	disabled := false
	patchRR := doAuthedJSON(t, srv, token, http.MethodPatch, "/api/v1/workstations/ws-laptop-01/sources/"+antiSourceID, map[string]any{
		"name":    "Antigravity (Paused)",
		"base_dir": antiDir,
		"enabled": disabled,
	})
	if patchRR.Code != http.StatusOK {
		t.Fatalf("patch workstation source failed: %d %s", patchRR.Code, patchRR.Body.String())
	}

	// 4. Subsequent lagrangian-agent sync (even restarted with EnableAnti=true!) MUST follow server latest config!
	res2, warnings2, err := agentclient.SyncOnce(context.Background(), agentclient.Config{
		ServerURL:      ts.URL,
		Token:          token,
		WorkstationID:  "ws-laptop-01",
		Name:           "Dev-Laptop",
		CodexDir:       codexDir,
		AntigravityDir: antiDir,
		EnableCodex:    true,
		EnableAnti:     true, // CLI says true, but server disabled it -> server wins!
	}, ts.Client())
	if err != nil {
		t.Fatalf("second SyncOnce failed: %v (warnings=%v)", err, warnings2)
	}
	if res2.ThreadsSynced != 1 {
		t.Fatalf("expected only 1 thread (codex only) following server config, got %d", res2.ThreadsSynced)
	}
	for _, src := range res2.EffectiveSources {
		if src.Driver == "antigravity" && src.Enabled {
			t.Fatalf("expected antigravity to remain disabled on server, got enabled=true")
		}
	}

	// 5. Explicit --override-sources forces CLI flags to replace server config
	res3, _, err := agentclient.SyncOnce(context.Background(), agentclient.Config{
		ServerURL:       ts.URL,
		Token:           token,
		WorkstationID:   "ws-laptop-01",
		Name:            "Dev-Laptop",
		CodexDir:        codexDir,
		AntigravityDir:  antiDir,
		EnableCodex:     true,
		EnableAnti:      true,
		OverrideSources: true,
	}, ts.Client())
	if err != nil {
		t.Fatalf("override SyncOnce failed: %v", err)
	}
	if res3.ThreadsSynced != 2 {
		t.Fatalf("expected 2 threads after explicit override, got %d", res3.ThreadsSynced)
	}

	// 6. Create a local_direct workstation, configure its codex base_dir, and scan directly
	localRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/workstations", map[string]any{
		"id":   "local:test-host",
		"name": "本机节点",
		"mode": "local_direct",
	})
	if localRR.Code != http.StatusCreated {
		t.Fatalf("create local workstation failed: %d %s", localRR.Code, localRR.Body.String())
	}
	var localWS domain.WorkstationSummary
	if err := json.Unmarshal(localRR.Body.Bytes(), &localWS); err != nil {
		t.Fatalf("decode local ws: %v", err)
	}
	if len(localWS.Sources) != 0 {
		t.Fatalf("expected 0 initial sources on newly created local workstation, got %d", len(localWS.Sources))
	}
	for _, item := range []map[string]any{
		{"driver": "codex", "name": "Codex", "base_dir": codexDir, "enabled": true},
		{"driver": "antigravity", "name": "Antigravity", "base_dir": antiDir, "enabled": true},
	} {
		crr := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/workstations/local:test-host/sources", item)
		if crr.Code != http.StatusCreated {
			t.Fatalf("create local source failed: %d %s", crr.Code, crr.Body.String())
		}
	}
	syncLocalRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/workstations/local:test-host/sync", nil)
	if syncLocalRR.Code != http.StatusOK {
		t.Fatalf("sync local workstation failed: %d %s", syncLocalRR.Code, syncLocalRR.Body.String())
	}
	summaries, err := svc.ListWorkstationSummaries(context.Background())
	if err != nil || len(summaries) != 2 {
		t.Fatalf("expected 2 workstation summaries, got err=%v len=%d", err, len(summaries))
	}
	for _, ws := range summaries {
		if ws.ID == "local:test-host" && (ws.SourceCounts["codex"] != 1 || ws.SourceCounts["antigravity"] != 1) {
			t.Fatalf("expected source counts codex=1, antigravity=1 for local ws, got %+v", ws.SourceCounts)
		}
	}
}

func TestPhase3FullMessagesNoRedactionAndIgnoreTombstone(t *testing.T) {
	srv, _, token := setupAuthedPhase3Server(t)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	codexDir, antiDir := createSyntheticCodexAndAntigravityDirs(t)

	// 1. Default sync has redact_secrets=false -> full human-AI messages stored untruncated & unredacted
	res, warnings, err := agentclient.SyncOnce(context.Background(), agentclient.Config{
		ServerURL:      ts.URL,
		Token:          token,
		WorkstationID:  "ws-full-01",
		Name:           "Full-Text-Box",
		CodexDir:       codexDir,
		AntigravityDir: antiDir,
		EnableCodex:    true,
		EnableAnti:     true,
	}, ts.Client())
	if err != nil {
		t.Fatalf("SyncOnce failed: %v (warnings=%v)", err, warnings)
	}
	if res.ThreadsSynced != 2 {
		t.Fatalf("expected 2 synced threads, got %d", res.ThreadsSynced)
	}

	// Verify GET /api/v1/agents/threads/{id} returns full messages without forced redaction
	listRR := doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/agents/threads?workstation_id=ws-full-01", nil)
	var listResp struct {
		Items []domain.AgentThread `json:"items"`
	}
	if err := json.Unmarshal(listRR.Body.Bytes(), &listResp); err != nil || len(listResp.Items) != 2 {
		t.Fatalf("expected 2 threads, got err=%v len=%d", err, len(listResp.Items))
	}
	var codexThreadID string
	for _, item := range listResp.Items {
		if item.Source == "codex" {
			codexThreadID = item.ID
		}
	}
	detailRR := doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/agents/threads/"+codexThreadID, nil)
	var detail domain.AgentThreadDetail
	if err := json.Unmarshal(detailRR.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode thread detail: %v", err)
	}
	if len(detail.Messages) != 2 {
		t.Fatalf("expected 2 full messages (user + assistant), got %d", len(detail.Messages))
	}
	if detail.Thread.Redacted || !strings.Contains(detail.Messages[0].Content, "ghp_1234567890abcdef123456") {
		t.Fatalf("expected unredacted full user message when redact_secrets=false, got redacted=%v msg=%q", detail.Thread.Redacted, detail.Messages[0].Content)
	}

	// 2. Ignore/remove codex thread -> disappears from active list
	ignRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/agents/threads/"+codexThreadID+"/ignore", nil)
	if ignRR.Code != http.StatusOK {
		t.Fatalf("ignore thread failed: %d %s", ignRR.Code, ignRR.Body.String())
	}

	// 3. Re-sync from lagrangian-agent -> ignored thread MUST NOT be re-imported!
	res2, _, err := agentclient.SyncOnce(context.Background(), agentclient.Config{
		ServerURL:      ts.URL,
		Token:          token,
		WorkstationID:  "ws-full-01",
		Name:           "Full-Text-Box",
		CodexDir:       codexDir,
		AntigravityDir: antiDir,
		EnableCodex:    true,
		EnableAnti:     true,
	}, ts.Client())
	if err != nil {
		t.Fatalf("re-sync failed: %v", err)
	}
	if res2.ThreadsSynced != 1 {
		t.Fatalf("expected only 1 active thread synced (ignored skipped), got %d", res2.ThreadsSynced)
	}

	listAfterRR := doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/agents/threads?workstation_id=ws-full-01", nil)
	var listAfter struct {
		Items []domain.AgentThread `json:"items"`
	}
	_ = json.Unmarshal(listAfterRR.Body.Bytes(), &listAfter)
	if len(listAfter.Items) != 1 || listAfter.Items[0].Source != "antigravity" {
		t.Fatalf("expected only antigravity thread after ignore, got %+v", listAfter.Items)
	}

	// 4. Ignored list shows it, and restoring + re-syncing brings full messages back
	ignListRR := doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/agents/threads?workstation_id=ws-full-01&ignored=only", nil)
	var ignList struct {
		Items []domain.AgentThread `json:"items"`
	}
	_ = json.Unmarshal(ignListRR.Body.Bytes(), &ignList)
	if len(ignList.Items) != 1 || ignList.Items[0].ID != codexThreadID {
		t.Fatalf("expected ignored codex thread in ignored=only list, got %+v", ignList.Items)
	}

	restRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/agents/threads/"+codexThreadID+"/restore", nil)
	if restRR.Code != http.StatusOK {
		t.Fatalf("restore thread failed: %d %s", restRR.Code, restRR.Body.String())
	}
	res3, _, err := agentclient.SyncOnce(context.Background(), agentclient.Config{
		ServerURL:      ts.URL,
		Token:          token,
		WorkstationID:  "ws-full-01",
		Name:           "Full-Text-Box",
		CodexDir:       codexDir,
		AntigravityDir: antiDir,
		EnableCodex:    true,
		EnableAnti:     true,
	}, ts.Client())
	if err != nil || res3.ThreadsSynced != 2 {
		t.Fatalf("expected 2 threads synced after restore, got err=%v synced=%d", err, res3.ThreadsSynced)
	}
}

func TestPhase3_GitCommitSync_MCPClientTokens_PatchBaseDir(t *testing.T) {
	srv, svc, token := setupAuthedPhase3Server(t)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// 1. Enable MCP with global allow_write=true & configure Git author aliases
	cfg := svc.Config()
	cfg.Components.MCP.Enabled = true
	cfg.Components.MCP.AllowWrite = true
	cfg.Git.AuthorAliases = []string{"alice-dev"}
	if _, err := svc.UpdateConfig(cfg); err != nil {
		t.Fatalf("update config: %v", err)
	}

	// 2. Verify PATCH workstation source omitting base_dir preserves existing base_dir
	wsRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/workstations", map[string]any{
		"id":   "ws-patch-test",
		"name": "PatchBox",
		"mode": "remote_push",
	})
	if wsRR.Code != http.StatusCreated {
		t.Fatalf("create workstation failed: %d %s", wsRR.Code, wsRR.Body.String())
	}
	srcRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/workstations/ws-patch-test/sources", map[string]any{
		"driver":   "codex",
		"name":     "CustomCodex",
		"base_dir": "/custom/codex/dir",
		"enabled":  true,
	})
	if srcRR.Code != http.StatusCreated {
		t.Fatalf("create source failed: %d %s", srcRR.Code, srcRR.Body.String())
	}
	var src domain.WorkstationAgentSource
	_ = json.Unmarshal(srcRR.Body.Bytes(), &src)

	patchRR := doAuthedJSON(t, srv, token, http.MethodPatch, "/api/v1/workstations/ws-patch-test/sources/"+src.ID, map[string]any{
		"enabled": false,
	})
	if patchRR.Code != http.StatusOK {
		t.Fatalf("patch source failed: %d %s", patchRR.Code, patchRR.Body.String())
	}
	var patched domain.WorkstationAgentSource
	_ = json.Unmarshal(patchRR.Body.Bytes(), &patched)
	if patched.BaseDir != "/custom/codex/dir" || patched.Enabled {
		t.Fatalf("expected base_dir preserved on partial PATCH, got base_dir=%q enabled=%v", patched.BaseDir, patched.Enabled)
	}
	clearRR := doAuthedJSON(t, srv, token, http.MethodPatch, "/api/v1/workstations/ws-patch-test/sources/"+src.ID, map[string]any{
		"base_dir": "",
	})
	var cleared domain.WorkstationAgentSource
	_ = json.Unmarshal(clearRR.Body.Bytes(), &cleared)
	if cleared.BaseDir != "" {
		t.Fatalf("expected explicit empty base_dir to clear, got %q", cleared.BaseDir)
	}

	// 3. Verify cross-host Git new commit ingestion + author alias filter + rebase reconcile
	taskRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks", map[string]any{
		"title":    "Cross-host Git Sync Task",
		"status":   "in_progress",
		"priority": "medium",
	})
	if taskRR.Code != http.StatusCreated {
		t.Fatalf("create task failed: %d %s", taskRR.Code, taskRR.Body.String())
	}
	var task domain.Task
	_ = json.Unmarshal(taskRR.Body.Bytes(), &task)

	repoDir := filepath.Join(t.TempDir(), "remote-demo-repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCmd := func(args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v %s", args, err, string(out))
		}
	}
	runGitCmd("init", "-b", "feat/sync-p3")
	runGitCmd("config", "user.name", "alice-dev")
	runGitCmd("config", "user.email", "alice@example.com")
	if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd("add", "a.txt")
	runGitCmd("commit", "-m", "feat: initial remote commit")
	// Add a second commit by another author that should be filtered out by author_aliases
	runGitCmd("config", "user.name", "other-dev")
	runGitCmd("config", "user.email", "other@example.com")
	if err := os.WriteFile(filepath.Join(repoDir, "b.txt"), []byte("other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd("add", "b.txt")
	runGitCmd("commit", "-m", "chore: other author commit")

	bindRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks/"+task.ID+"/repos", map[string]any{
		"workstation_id": "ws-patch-test",
		"repo_name":      "remote-demo-repo",
		"repo_path":      repoDir,
		"branch_name":    "feat/sync-p3",
	})
	if bindRR.Code != http.StatusCreated {
		t.Fatalf("bind repo failed: %d %s", bindRR.Code, bindRR.Body.String())
	}

	syncRes, _, err := agentclient.SyncOnce(context.Background(), agentclient.Config{
		ServerURL:     ts.URL,
		Token:         token,
		WorkstationID: "ws-patch-test",
		Name:          "PatchBox",
		RepoPaths:     []string{repoDir},
	}, ts.Client())
	if err != nil {
		t.Fatalf("agent git sync failed: %v", err)
	}
	if syncRes.ReposProcessed != 1 || syncRes.CommitsSynced != 1 {
		t.Fatalf("expected repos=1 commits_synced=1, got %+v", syncRes)
	}
	detailRR := doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/tasks/"+task.ID, nil)
	var detail domain.TaskDetail
	_ = json.Unmarshal(detailRR.Body.Bytes(), &detail)
	if len(detail.Commits) != 1 || detail.Commits[0].Source != "agent_push" || detail.Commits[0].Author != "alice-dev" {
		t.Fatalf("unexpected ingested commits: %+v", detail.Commits)
	}

	// 4. Verify per-client independent MCP API tokens (isolation, read-only vs read-write, disable, rotate, delete)
	clientRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/mcp/clients", map[string]any{
		"name":        "Codex-RO",
		"allow_write": false,
	})
	if clientRR.Code != http.StatusCreated {
		t.Fatalf("create mcp client failed: %d %s", clientRR.Code, clientRR.Body.String())
	}
	var createdClient domain.MCPClientCreated
	_ = json.Unmarshal(clientRR.Body.Bytes(), &createdClient)
	if !strings.HasPrefix(createdClient.Token, "lgm_") {
		t.Fatalf("expected lgm_ prefix token, got %q", createdClient.Token)
	}

	// Client token MUST NOT work on admin /api/v1/config
	adminAttempt := doAuthedJSON(t, srv, createdClient.Token, http.MethodGet, "/api/v1/config", nil)
	if adminAttempt.Code != http.StatusUnauthorized {
		t.Fatalf("expected MCP client token rejected on /api/v1/config with 401, got %d", adminAttempt.Code)
	}

	// Client token in read-only mode sees 11 tools & gets -32003 on write
	roListRR := doAuthedJSON(t, srv, createdClient.Token, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/list",
	})
	if roListRR.Code != http.StatusOK {
		t.Fatalf("mcp tools/list with client token failed: %d %s", roListRR.Code, roListRR.Body.String())
	}
	var roResp struct {
		Result struct {
			Tools []mcp.ToolSpec `json:"tools"`
		} `json:"result"`
	}
	_ = json.Unmarshal(roListRR.Body.Bytes(), &roResp)
	if len(roResp.Result.Tools) != 11 {
		t.Fatalf("expected 11 read-only tools for RO client token, got %d", len(roResp.Result.Tools))
	}
	for _, tool := range roResp.Result.Tools {
		if tool.Name == "lagrangian_list_agent_threads" && strings.Contains(tool.Description, "已脱敏") {
			t.Fatalf("stale redacted wording still present in tool description: %s", tool.Description)
		}
	}
	roWriteRR := doAuthedJSON(t, srv, createdClient.Token, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "lagrangian_create_task", "arguments": map[string]any{"title": "denied"}},
	})
	if !strings.Contains(roWriteRR.Body.String(), "-32003") {
		t.Fatalf("expected -32003 write denied for RO client token, got %s", roWriteRR.Body.String())
	}

	// Upgrade client token to allow_write=true -> now 23 tools & write succeeds
	upRR := doAuthedJSON(t, srv, token, http.MethodPatch, "/api/v1/mcp/clients/"+createdClient.ID, map[string]any{
		"allow_write": true,
	})
	if upRR.Code != http.StatusOK {
		t.Fatalf("upgrade mcp client failed: %d", upRR.Code)
	}
	rwListRR := doAuthedJSON(t, srv, createdClient.Token, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/list",
	})
	var rwResp struct {
		Result struct {
			Tools []mcp.ToolSpec `json:"tools"`
		} `json:"result"`
	}
	_ = json.Unmarshal(rwListRR.Body.Bytes(), &rwResp)
	if len(rwResp.Result.Tools) != 23 {
		t.Fatalf("expected 18 tools after granting write, got %d", len(rwResp.Result.Tools))
	}

	// Rotate token -> old token returns 401, new token returns 200
	rotRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/mcp/clients/"+createdClient.ID+"/rotate", nil)
	if rotRR.Code != http.StatusOK {
		t.Fatalf("rotate mcp client failed: %d", rotRR.Code)
	}
	var rotated domain.MCPClientCreated
	_ = json.Unmarshal(rotRR.Body.Bytes(), &rotated)
	oldTry := doAuthedJSON(t, srv, createdClient.Token, http.MethodPost, "/mcp", map[string]any{"jsonrpc": "2.0", "id": 4, "method": "ping"})
	newTry := doAuthedJSON(t, srv, rotated.Token, http.MethodPost, "/mcp", map[string]any{"jsonrpc": "2.0", "id": 5, "method": "ping"})
	if oldTry.Code != http.StatusUnauthorized || newTry.Code != http.StatusOK {
		t.Fatalf("rotate verification failed: old=%d new=%d", oldTry.Code, newTry.Code)
	}

	// Disable client -> 401
	disRR := doAuthedJSON(t, srv, token, http.MethodPatch, "/api/v1/mcp/clients/"+createdClient.ID, map[string]any{"enabled": false})
	if disRR.Code != http.StatusOK {
		t.Fatalf("disable client failed: %d", disRR.Code)
	}
	disTry := doAuthedJSON(t, srv, rotated.Token, http.MethodPost, "/mcp", map[string]any{"jsonrpc": "2.0", "id": 6, "method": "ping"})
	if disTry.Code != http.StatusUnauthorized {
		t.Fatalf("expected disabled client token 401, got %d", disTry.Code)
	}

	// Delete client
	delRR := doAuthedJSON(t, srv, token, http.MethodDelete, "/api/v1/mcp/clients/"+createdClient.ID, nil)
	if delRR.Code != http.StatusOK {
		t.Fatalf("delete client failed: %d", delRR.Code)
	}
}
