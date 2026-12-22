package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/components/bot"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/platform/paths"
	"github.com/lagrangian-dev/lagrangian/internal/platform/secrets"
)

func setupPhase1BotTestService(t *testing.T) *Service {
	t.Helper()
	home := t.TempDir()
	layout, err := paths.Resolve(home)
	if err != nil {
		t.Fatalf("paths.Resolve: %v", err)
	}
	sec, err := secrets.NewFileStore(layout.SecretsDir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	svc, err := NewService(layout, layout.ConfigFile, sec)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	if _, err := svc.InitSetup(SetupInitInput{
		Mode:        "standalone",
		AuthEnabled: false,
	}); err != nil {
		t.Fatalf("InitSetup: %v", err)
	}
	return svc
}

func runGitCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func initTempGitRepo(t *testing.T, name string) (string, string) {
	t.Helper()
	root := t.TempDir()
	repoDir := filepath.Join(root, name)
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runGitCmd(t, repoDir, "init", "-b", "main")
	runGitCmd(t, repoDir, "config", "user.name", "Bot Tester")
	runGitCmd(t, repoDir, "config", "user.email", "bot@example.com")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# demo\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGitCmd(t, repoDir, "add", ".")
	runGitCmd(t, repoDir, "commit", "-m", "initial commit")
	sha := runGitCmd(t, repoDir, "rev-parse", "HEAD")
	return root, sha
}

func decodeToolResult(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("invalid tool JSON: %v\nraw=%s", err, raw)
	}
	return m
}

func TestBotPhase1_TasksRunnerReposIssuesAndDisambiguation(t *testing.T) {
	ctx := context.Background()
	svc := setupPhase1BotTestService(t)

	// Mock Jira server
	jiraSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/rest/api/2/myself"):
			_, _ = w.Write([]byte(`{"name":"tester","displayName":"Tester"}`))
		case strings.HasSuffix(r.URL.Path, "/rest/api/2/issue/PROJ-101"):
			_, _ = w.Write([]byte(`{"key":"PROJ-101","fields":{"summary":"修复日志分页重复","status":{"name":"已解决"},"priority":{"name":"High"},"assignee":{"displayName":"Tester"},"reporter":{"displayName":"QA"},"description":"详细复现步骤","comment":{"comments":[{"author":{"displayName":"QA"},"body":"已复测通过","created":"2026-12-01T10:00:00Z"}]},"attachment":[{"id":"att-1","filename":"screen.png","mimeType":"image/png","size":1024}]}}`))
		case strings.HasSuffix(r.URL.Path, "/rest/api/2/issue/PROJ-102"):
			_, _ = w.Write([]byte(`{"key":"PROJ-102","fields":{"summary":"修复导出超时","status":{"name":"处理中"},"assignee":{"displayName":"Tester"}}}`))
		default:
			_, _ = w.Write([]byte(`{"issues":[]}`))
		}
	}))
	defer jiraSrv.Close()

	// Mock GitLab server
	gitlabSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v4/user":
			_, _ = w.Write([]byte(`{"id":1,"username":"tester","name":"Tester"}`))
		case strings.Contains(r.URL.Path, "/repository/branches"):
			_, _ = w.Write([]byte(`[{"name":"main"},{"name":"fix/PROJ-101-pagination"}]`))
		case strings.Contains(r.URL.Path, "/repository/commits"):
			_, _ = w.Write([]byte(`[{"id":"abcdef1234567890","title":"fix: pagination","author_name":"Tester","committed_date":"2026-12-02T10:00:00Z"}]`))
		case strings.Contains(r.URL.Path, "/merge_requests"):
			_, _ = w.Write([]byte(`[{"iid":42,"title":"fix: PROJ-101 pagination","state":"opened","source_branch":"fix/PROJ-101-pagination","target_branch":"main","web_url":"https://gitlab.example/acme/app/-/merge_requests/42"}]`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer gitlabSrv.Close()

	_, err := svc.CreateConnection(ctx, CreateConnectionInput{
		Name:    "JiraMock",
		Kind:    "issue_tracker",
		Driver:  "jira",
		BaseURL: jiraSrv.URL,
		Secret:  "tok-jira",
		Options: map[string]string{"username": "tester"},
	})
	if err != nil {
		t.Fatalf("CreateConnection jira: %v", err)
	}
	_, err = svc.CreateConnection(ctx, CreateConnectionInput{
		Name:    "GitLabMock",
		Kind:    "code_host",
		Driver:  "gitlab",
		BaseURL: gitlabSrv.URL,
		Secret:  "tok-gl",
	})
	if err != nil {
		t.Fatalf("CreateConnection gitlab: %v", err)
	}

	// Local git repo & scan
	scanRoot, headSHA := initTempGitRepo(t, "demo-app")
	repoPath := filepath.Join(scanRoot, "demo-app")
	if _, err := svc.ScanLocalWorkspaceRepos(ctx, ScanLocalWorkspaceInput{
		Roots:    []string{scanRoot},
		MaxDepth: 2,
	}); err != nil {
		t.Fatalf("ScanLocalWorkspaceRepos: %v", err)
	}

	// Create full-privilege bot
	botInst, err := svc.CreateBotInstance(ctx, BotInstanceInput{
		Name:    "OpsBot",
		Driver:  "generic_webhook",
		Roles:   []string{"all"},
		Options: map[string]string{"tool_policy": "read_write"},
	})
	if err != nil {
		t.Fatalf("CreateBotInstance: %v", err)
	}

	// 1. /help capability overview
	helpRes, err := svc.HandleBotInbound(ctx, botInst.ID, "u1", "/help")
	if err != nil || !helpRes.Handled || !strings.Contains(helpRes.ReplyMD, "任务台账") || !strings.Contains(helpRes.ReplyMD, "/confirm") {
		t.Fatalf("unexpected /help reply: err=%v res=%+v", err, helpRes)
	}

	// 2. Task ledger tools: create -> update by keyword -> bind repo -> bind commit -> link issue & sync MR
	createOut := decodeToolResult(t, svc.executeBotTool(ctx, botInst, "u1", true, true, "create_task", `{"title":"日志中心核心修复"}`))
	if createOut["ok"] != true {
		t.Fatalf("create_task failed: %+v", createOut)
	}

	updOut := decodeToolResult(t, svc.executeBotTool(ctx, botInst, "u1", true, true, "update_task", `{"task_id":"日志中心核心修复","priority":"high","blocker":"等待测试环境","next_action":"验证分页"}`))
	if updOut["ok"] != true || updOut["priority"] != "high" || updOut["blocker"] != "等待测试环境" {
		t.Fatalf("update_task failed: %+v", updOut)
	}

	bindRepoOut := decodeToolResult(t, svc.executeBotTool(ctx, botInst, "u1", true, true, "manage_task_repo", `{"action":"bind","task_id":"日志中心核心修复","repo_name":"demo-app","branch_name":"fix/PROJ-101-pagination","remote_url":"https://gitlab.example/acme/app.git"}`))
	if bindRepoOut["ok"] != true {
		t.Fatalf("manage_task_repo bind failed: %+v", bindRepoOut)
	}

	bindCommitOut := decodeToolResult(t, svc.executeBotTool(ctx, botInst, "u1", true, true, "task_commits", `{"action":"bind","task_id":"日志中心核心修复","repo_name":"demo-app","branch_name":"fix/PROJ-101-pagination","sha":"`+headSHA+`","title":"initial commit"}`))
	if bindCommitOut["ok"] != true {
		t.Fatalf("task_commits bind failed: %+v", bindCommitOut)
	}

	linkOut := decodeToolResult(t, svc.executeBotTool(ctx, botInst, "u1", true, true, "manage_task_remote_link", `{"action":"link","task_id":"日志中心核心修复","remote_kind":"issue","remote_key":"PROJ-101"}`))
	if linkOut["ok"] != true {
		t.Fatalf("manage_task_remote_link link failed: %+v", linkOut)
	}
	rl := linkOut["remote_link"].(map[string]any)
	if rl["title"] != "修复日志分页重复" || rl["remote_state"] != "已解决" {
		t.Fatalf("expected auto-enriched issue link, got: %+v", rl)
	}

	syncOut := decodeToolResult(t, svc.executeBotTool(ctx, botInst, "u1", true, true, "manage_task_remote_link", `{"action":"sync","task_id":"日志中心核心修复","discover_mrs":true}`))
	if syncOut["ok"] != true || int(syncOut["mrs_discovered"].(float64)) < 1 {
		t.Fatalf("expected branch MR discovery via sync, got: %+v", syncOut)
	}

	// 3. Disambiguation when multiple tasks match
	_ = svc.executeBotTool(ctx, botInst, "u1", true, true, "create_task", `{"title":"日志中心告警优化"}`)
	ambOut := decodeToolResult(t, svc.executeBotTool(ctx, botInst, "u1", true, true, "update_task", `{"task_id":"日志中心","priority":"low"}`))
	if ambOut["needs_disambiguation"] != true {
		t.Fatalf("expected needs_disambiguation=true for ambiguous keyword, got: %+v", ambOut)
	}

	// 4. Issue detail, branches, remote commits, repo settings
	issOut := decodeToolResult(t, svc.executeBotTool(ctx, botInst, "u1", true, true, "get_issue_detail", `{"issue_key_or_url":"PROJ-101"}`))
	if issOut["title"] != "修复日志分页重复" || issOut["description"] != "详细复现步骤" {
		t.Fatalf("get_issue_detail failed: %+v", issOut)
	}
	brOut := decodeToolResult(t, svc.executeBotTool(ctx, botInst, "u1", true, true, "query_codehost_branches", `{"project":"acme/app","search":"PROJ-101"}`))
	if int(brOut["returned"].(float64)) < 1 {
		t.Fatalf("query_codehost_branches failed: %+v", brOut)
	}
	rcOut := decodeToolResult(t, svc.executeBotTool(ctx, botInst, "u1", true, true, "query_remote_commits", `{"project":"acme/app","branch":"main"}`))
	if int(rcOut["count"].(float64)) != 1 {
		t.Fatalf("query_remote_commits failed: %+v", rcOut)
	}
	pinOut := decodeToolResult(t, svc.executeBotTool(ctx, botInst, "u1", true, true, "set_project_default_branch", `{"project_name":"demo-app","default_branch":"main"}`))
	if pinOut["ok"] != true {
		t.Fatalf("set_project_default_branch failed: %+v", pinOut)
	}
	reposOut := decodeToolResult(t, svc.executeBotTool(ctx, botInst, "u1", true, true, "list_repos", `{"search":"demo-app"}`))
	if int(reposOut["count"].(float64)) != 1 {
		t.Fatalf("list_repos failed: %+v", reposOut)
	}

	// 5. Autonomous runner tools: templates, runners, single + batch enqueue, list, detail, update
	tplOut := decodeToolResult(t, svc.executeBotTool(ctx, botInst, "u1", true, true, "list_workflow_templates", `{}`))
	if int(tplOut["count"].(float64)) == 0 {
		t.Fatalf("expected built-in workflow templates, got: %+v", tplOut)
	}

	// Create a dummy local runner so enqueue_auto_run succeeds cleanly
	if _, err := svc.CreateAgentRunner(ctx, AgentRunnerInput{
		Name:            "TestRunner",
		Driver:          "generic_cli",
		ExecutionMode:   "local_runner",
		CommandTemplate: "echo ok",
	}); err != nil {
		t.Fatalf("CreateAgentRunner: %v", err)
	}

	batchOut := decodeToolResult(t, svc.executeBotTool(ctx, botInst, "u1", true, true, "enqueue_auto_run", `{
		"task_id":"日志中心核心修复",
		"template_id":"bugfix",
		"issue_keys":["PROJ-101","PROJ-102"],
		"batch_mode":"serial",
		"batch_title":"批量缺陷修复",
		"repos":[{"repo_name":"demo-app","repo_path":"`+repoPath+`","base_branch":"main"}],
		"schedule_mode":"window",
		"schedule_window":"23:00-07:00"
	}`))
	if batchOut["ok"] != true || int(batchOut["count"].(float64)) != 2 || batchOut["batch_mode"] != "serial" {
		t.Fatalf("batch enqueue_auto_run failed: %+v", batchOut)
	}
	runsArr := batchOut["runs"].([]any)
	firstRunID := runsArr[0].(map[string]any)["run_id"].(string)

	detOut := decodeToolResult(t, svc.executeBotTool(ctx, botInst, "u1", true, true, "get_auto_run_detail", `{"run_id":"`+firstRunID+`"}`))
	if detOut["run_id"] != firstRunID || detOut["batch_mode"] != "serial" {
		t.Fatalf("get_auto_run_detail failed: %+v", detOut)
	}

	updRunOut := decodeToolResult(t, svc.executeBotTool(ctx, botInst, "u1", true, true, "update_auto_run", `{"run_id":"`+firstRunID+`","goal":"更新后的修复目标"}`))
	if updRunOut["ok"] != true {
		t.Fatalf("update_auto_run failed: %+v", updRunOut)
	}
}

func TestBotPhase1_TwoPhaseHighRiskConfirmationAndReadOnlyIsolation(t *testing.T) {
	ctx := context.Background()
	svc := setupPhase1BotTestService(t)

	scanRoot, _ := initTempGitRepo(t, "branch-repo")
	repoPath := filepath.Join(scanRoot, "branch-repo")
	if _, err := svc.ScanLocalWorkspaceRepos(ctx, ScanLocalWorkspaceInput{
		Roots:    []string{scanRoot},
		MaxDepth: 2,
	}); err != nil {
		t.Fatalf("ScanLocalWorkspaceRepos: %v", err)
	}

	if _, err := svc.CreateAgentRunner(ctx, AgentRunnerInput{
		Name:            "TestRunner",
		Driver:          "generic_cli",
		ExecutionMode:   "local_runner",
		CommandTemplate: "echo ok",
	}); err != nil {
		t.Fatalf("CreateAgentRunner: %v", err)
	}

	botRW, err := svc.CreateBotInstance(ctx, BotInstanceInput{
		Name:    "RWBot",
		Driver:  "generic_webhook",
		Roles:   []string{"all"},
		Options: map[string]string{"tool_policy": "read_write"},
	})
	if err != nil {
		t.Fatalf("CreateBotInstance RW: %v", err)
	}
	botRO, err := svc.CreateBotInstance(ctx, BotInstanceInput{
		Name:    "ROBot",
		Driver:  "generic_webhook",
		Roles:   []string{"all"},
		Options: map[string]string{"tool_policy": "read_only"},
	})
	if err != nil {
		t.Fatalf("CreateBotInstance RO: %v", err)
	}

	// Verify read_only tool catalog hides all write tools and hidden auto_pickup tools
	roTools := buildDynamicBotTools(botRO, true, true, true, true, canBotWriteTools(botRO), false, false)
	for _, td := range roTools {
		switch td.Name {
		case "create_task", "update_task", "delete_task", "enqueue_auto_run", "cancel_auto_run", "preview_branch_action", "confirm_pending_action", "manage_pickup_rules", "reply_external_run":
			t.Fatalf("read_only bot must not expose write/hidden tool %q", td.Name)
		}
		if td.Name == "preflight_and_runner_health" {
			props := td.Parameters["properties"].(map[string]any)
			actEnum := props["action"].(map[string]any)["enum"].([]string)
			for _, a := range actEnum {
				if a == "list_pickup_rules" || a == "evaluate_pickup_rules" {
					t.Fatalf("preflight_and_runner_health must not expose hidden action %q when enableAutoPickup=false", a)
				}
			}
		}
	}
	// Even with allowWrite=true, manage_pickup_rules stays hidden when enableAutoPickup=false
	rwToolsHidden := buildDynamicBotTools(botRW, true, true, true, true, true, true, false)
	for _, td := range rwToolsHidden {
		if td.Name == "manage_pickup_rules" {
			t.Fatalf("rw bot must not expose manage_pickup_rules when enableAutoPickup=false")
		}
	}

	// Create task + progress + queued auto run
	task, err := svc.CreateTask(ctx, CreateTaskInput{Title: "高风险确认测试任务"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	prog, err := svc.AddProgress(ctx, task.ID, AddProgressInput{Title: "进展A", Body: "测试进展"})
	if err != nil {
		t.Fatalf("AddProgress: %v", err)
	}
	runDetail, err := svc.EnqueueAutoRun(ctx, EnqueueAutoRunInput{
		TaskID:       task.ID,
		TemplateID:   "bugfix",
		RepoPath:     repoPath,
		BaseBranch:   "main",
		ScheduleMode: "window",
	})
	if err != nil {
		t.Fatalf("EnqueueAutoRun: %v", err)
	}

	// A. delete_task_progress -> stage -> /cancel-action -> progress preserved
	delProgOut := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u2", true, true, "delete_task_progress", `{"task_id":"`+task.ID+`","progress_id":"`+prog.ID+`"}`))
	if delProgOut["requires_confirmation"] != true {
		t.Fatalf("delete_task_progress must require confirmation: %+v", delProgOut)
	}
	cProg := delProgOut["confirm_code"].(string)
	cancelRes, err := svc.HandleBotInbound(ctx, botRW.ID, "u2", "/cancel-action "+cProg)
	if err != nil || !strings.Contains(cancelRes.ReplyMD, "已取消待确认操作") {
		t.Fatalf("cancel pending action failed: err=%v res=%+v", err, cancelRes)
	}
	tdAfterCancel, _ := svc.GetTaskDetail(ctx, task.ID)
	if len(tdAfterCancel.Progress) != 1 {
		t.Fatalf("expected progress preserved after cancel, got %d", len(tdAfterCancel.Progress))
	}

	// B. cancel_auto_run -> stage -> /confirm -> run canceled
	cancelRunOut := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u2", true, true, "cancel_auto_run", `{"run_id":"`+runDetail.Run.ID+`"}`))
	if cancelRunOut["requires_confirmation"] != true {
		t.Fatalf("cancel_auto_run must require confirmation: %+v", cancelRunOut)
	}
	cRun := cancelRunOut["confirm_code"].(string)
	// Before confirm, run is still queued
	beforeRun, _ := svc.GetAutoRunDetail(ctx, runDetail.Run.ID)
	if beforeRun.Run.Status != "queued" {
		t.Fatalf("run must stay queued before confirm, got %s", beforeRun.Run.Status)
	}
	confirmRunRes, err := svc.HandleBotInbound(ctx, botRW.ID, "u2", "/confirm "+cRun)
	if err != nil || !strings.Contains(confirmRunRes.ReplyMD, "已取消") {
		t.Fatalf("confirm cancel_auto_run failed: err=%v res=%+v", err, confirmRunRes)
	}
	afterRun, _ := svc.GetAutoRunDetail(ctx, runDetail.Run.ID)
	if afterRun.Run.Status != "canceled" {
		t.Fatalf("expected run canceled after confirm, got %s", afterRun.Run.Status)
	}

	// C. preview_branch_action (create_branch) -> stage -> Chinese "确认" -> branch created & checked out
	brActOut := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u2", true, true, "preview_branch_action", `{"repo":"branch-repo","operation":"create_branch","target_branch":"feat/bot-chat-branch","base_ref":"main"}`))
	if brActOut["requires_confirmation"] != true {
		t.Fatalf("create_branch must require confirmation: %+v", brActOut)
	}
	if cur := runGitCmd(t, repoPath, "branch", "--show-current"); cur != "main" {
		t.Fatalf("branch must still be main before confirm, got %q", cur)
	}
	confirmBrRes, err := svc.HandleBotInbound(ctx, botRW.ID, "u2", "确认")
	if err != nil || !strings.Contains(confirmBrRes.ReplyMD, "feat/bot-chat-branch") {
		t.Fatalf("Chinese confirm for create_branch failed: err=%v res=%+v", err, confirmBrRes)
	}
	if cur := runGitCmd(t, repoPath, "branch", "--show-current"); cur != "feat/bot-chat-branch" {
		t.Fatalf("expected git branch switched to feat/bot-chat-branch, got %q", cur)
	}

	// D. delete_task -> stage -> read_only bot cannot confirm -> RW bot confirms -> task deleted -> double confirm rejected
	delTaskOut := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u2", true, true, "delete_task", `{"task_id":"`+task.ID+`"}`))
	if delTaskOut["requires_confirmation"] != true {
		t.Fatalf("delete_task must require confirmation: %+v", delTaskOut)
	}
	cDel := delTaskOut["confirm_code"].(string)
	if _, err := svc.GetTaskDetail(ctx, task.ID); err != nil {
		t.Fatalf("task must still exist before confirm: %v", err)
	}
	if _, _, roErr := svc.ConfirmBotPendingAction(ctx, botRO, "u2", cDel); roErr == nil {
		t.Fatalf("read_only bot must not be allowed to confirm pending action")
	}
	delConfirmRes, err := svc.HandleBotInbound(ctx, botRW.ID, "u2", "/confirm "+cDel)
	if err != nil || !strings.Contains(delConfirmRes.ReplyMD, "已删除") {
		t.Fatalf("confirm delete_task failed: err=%v res=%+v", err, delConfirmRes)
	}
	if _, err := svc.GetTaskDetail(ctx, task.ID); err == nil {
		t.Fatalf("expected task deleted after confirmation")
	}
	if _, _, dupErr := svc.ConfirmBotPendingAction(ctx, botRW, "u2", cDel); dupErr == nil {
		t.Fatalf("expected duplicate confirm to fail")
	}

	// E. Expiration check
	t2, _ := svc.CreateTask(ctx, CreateTaskInput{Title: "过期测试任务"})
	store, _, _ := svc.requireStore()
	expAct, err := store.CreateBotPendingAction(ctx, domain.BotPendingAction{
		BotID:         botRW.ID,
		SenderID:      "u2",
		ActionType:    "delete_task",
		TargetSummary: "删除过期测试任务",
		PayloadJSON:   `{"task_id":"` + t2.ID + `","task_title":"过期测试任务"}`,
		Status:        "pending",
		ExpiresAt:     time.Now().UTC().Add(-1 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateBotPendingAction expired: %v", err)
	}
	if _, _, expErr := svc.ConfirmBotPendingAction(ctx, botRW, "u2", expAct.ShortCode); expErr == nil {
		t.Fatalf("expected expired pending action to fail confirmation")
	}
	if _, err := svc.GetTaskDetail(ctx, t2.ID); err != nil {
		t.Fatalf("expired delete_task must not delete task: %v", err)
	}
}

func TestBotPhase2_KnowledgeReportsAgentsOrbitAndSystem(t *testing.T) {
	ctx := context.Background()
	svc := setupPhase1BotTestService(t)

	// Mock Jira & LLM & Webhook servers
	jiraSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"tester","displayName":"Tester"}`))
	}))
	defer jiraSrv.Close()

	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"message":{"content":"PONG_OK"}}`))
	}))
	defer ollamaSrv.Close()

	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer webhookSrv.Close()

	botRW, err := svc.CreateBotInstance(ctx, BotInstanceInput{
		Name:    "Phase2Bot",
		Driver:  "generic_webhook",
		Secret:  webhookSrv.URL,
		Roles:   []string{"all", "report", "inspection"},
		Options: map[string]string{"tool_policy": "read_write"},
	})
	if err != nil {
		t.Fatalf("CreateBotInstance: %v", err)
	}

	task, err := svc.CreateTask(ctx, CreateTaskInput{Title: "第二阶段联调任务"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	// 1. Orbit Snapshot
	orbitOut := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "get_orbit_snapshot", `{}`))
	stats := orbitOut["stats"].(map[string]any)
	if int(stats["total_tasks"].(float64)) < 1 {
		t.Fatalf("expected >= 1 total task in orbit snapshot, got %+v", orbitOut)
	}

	// 2. Knowledge base: create local dir KB, create 2 docs with wikilink, read doc, check links
	kbDir := t.TempDir()
	mkKB := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_knowledge", `{
		"action":"create_base","name":"研发手册","source_type":"local_dir","location":"`+kbDir+`"
	}`))
	if mkKB["ok"] != true {
		t.Fatalf("create_base failed: %+v", mkKB)
	}
	save1 := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_knowledge", `{
		"action":"save_doc","kb_id":"研发手册","rel_path":"guide.md","content":"# 指南\n\n参考 [[deploy]]"
	}`))
	if save1["ok"] != true {
		t.Fatalf("save_doc guide.md failed: %+v", save1)
	}
	save2 := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_knowledge", `{
		"action":"save_doc","kb_id":"研发手册","rel_path":"deploy.md","content":"# 部署流程\n\n步骤一"
	}`))
	if save2["ok"] != true {
		t.Fatalf("save_doc deploy.md failed: %+v", save2)
	}
	readOut := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_knowledge", `{
		"action":"read_doc","kb_id":"研发手册","rel_path":"deploy.md"
	}`))
	if !strings.Contains(readOut["content"].(string), "部署流程") {
		t.Fatalf("read_doc unexpected content: %+v", readOut)
	}
	linksOut := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_knowledge", `{
		"action":"doc_links","kb_id":"研发手册","rel_path":"deploy.md"
	}`))
	if bl, ok := linksOut["backlinks"].([]any); !ok || len(bl) == 0 {
		t.Fatalf("expected backlinks from guide.md -> deploy.md, got: %+v", linksOut)
	}

	// 3. Reports: create_config -> generate_report -> list/get/dispatch snapshot
	cfgOut := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_reports", `{
		"action":"create_config","name":"研发日报配置","period_type":"daily","sources":["tasks"],"bot_role":"report"
	}`))
	if cfgOut["ok"] != true {
		t.Fatalf("create_config failed: %+v", cfgOut)
	}
	genOut := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "generate_report", `{
		"config_id":"研发日报配置","period_start":"2026-12-01","period_end":"2026-12-03","title":"阶段测试日报"
	}`))
	snapID, _ := genOut["snapshot_id"].(string)
	if snapID == "" || genOut["title"] != "阶段测试日报" {
		t.Fatalf("generate_report failed: %+v", genOut)
	}
	getSnap := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_reports", `{
		"action":"get_snapshot","snapshot_id":"`+snapID+`"
	}`))
	if getSnap["id"] != snapID {
		t.Fatalf("get_snapshot failed: %+v", getSnap)
	}
	dispOut := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_reports", `{
		"action":"dispatch_snapshot","snapshot_id":"`+snapID+`","bot_id":"`+botRW.ID+`"
	}`))
	if dispOut["ok"] != true || int(dispOut["queued_count"].(float64)) < 1 {
		t.Fatalf("dispatch_snapshot failed: %+v", dispOut)
	}

	// 4. AI Agent Threads: ingest -> list -> detail -> ignore/restore -> link/unlink task
	if _, err := svc.IngestWorkstationSync(ctx, domain.WorkstationSyncPayload{
		Workstation: domain.WorkstationNode{
			ID:   "ws-bot-test",
			Name: "DevMac",
			Mode: "agent",
		},
		Threads: []domain.PushedAgentThread{
			{
				Source:       "codex",
				ExternalID:   "ext-thread-1",
				Title:        "排查日志分页重复",
				Workspace:    "/tmp/demo",
				Summary:      "定位到 ORDER BY 缺少 id DESC",
				MessageCount: 2,
				StartedAt:    time.Now().UTC(),
				UpdatedAt:    time.Now().UTC(),
				Messages: []domain.PushedAgentMessage{
					{Seq: 1, Role: "user", Content: "请排查分页重复", OccurredAt: time.Now().UTC()},
					{Seq: 2, Role: "assistant", Content: "已定位排序字段问题", OccurredAt: time.Now().UTC()},
				},
			},
		},
	}); err != nil {
		t.Fatalf("IngestWorkstationSync: %v", err)
	}
	thList := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_agent_threads", `{"action":"list","search":"分页"}`))
	if int(thList["count"].(float64)) != 1 {
		t.Fatalf("expected 1 thread, got %+v", thList)
	}
	thID := thList["threads"].([]any)[0].(map[string]any)["id"].(string)
	thDet := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_agent_threads", `{"action":"detail","thread_id":"`+thID+`"}`))
	if int(thDet["message_count"].(float64)) != 2 {
		t.Fatalf("unexpected thread detail: %+v", thDet)
	}
	_ = decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_agent_threads", `{"action":"ignore","thread_id":"`+thID+`"}`))
	_ = decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_agent_threads", `{"action":"restore","thread_id":"`+thID+`"}`))
	linkTh := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_agent_threads", `{"action":"link_task","thread_id":"`+thID+`","task_id":"`+task.ID+`"}`))
	if linkTh["ok"] != true || linkTh["linked"] != true {
		t.Fatalf("link_task failed: %+v", linkTh)
	}
	unlinkTh := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_agent_threads", `{"action":"unlink_task","thread_id":"`+thID+`","task_id":"`+task.ID+`"}`))
	if unlinkTh["ok"] != true || unlinkTh["linked"] != false {
		t.Fatalf("unlink_task failed: %+v", unlinkTh)
	}

	// 5. System overview, integrations, LLM routing, bots/outbox, workflow templates, repo sources
	sysGit := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_system_overview", `{"action":"update_git_config","author_aliases":["alice","bob"],"auto_reconcile_rebase":true}`))
	if sysGit["ok"] != true {
		t.Fatalf("update_git_config failed: %+v", sysGit)
	}
	sysRun := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_system_overview", `{"action":"update_runner_config","ask_window":"09:30-23:30","ask_digest_time":"09:30"}`))
	if sysRun["ok"] != true {
		t.Fatalf("update_runner_config failed: %+v", sysRun)
	}

	conn, err := svc.CreateConnection(ctx, CreateConnectionInput{
		Name: "JiraP2", Kind: "issue_tracker", Driver: "jira", BaseURL: jiraSrv.URL, Secret: "tok", Options: map[string]string{"username": "tester"},
	})
	if err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}
	testConn := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_integrations", `{"action":"test","connection_id":"JiraP2"}`))
	if testConn["connection_id"] != conn.ID {
		t.Fatalf("manage_integrations test failed: %+v", testConn)
	}
	optConn := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_integrations", `{"action":"update_options","connection_id":"JiraP2","options":{"branch_limit":"300"}}`))
	if optConn["ok"] != true {
		t.Fatalf("manage_integrations update_options failed: %+v", optConn)
	}

	p1, err := svc.CreateLLMProfile(ctx, LLMProfileInput{Name: "LocalOllama", Driver: "ollama", BaseURL: ollamaSrv.URL, Model: "qwen"})
	if err != nil {
		t.Fatalf("CreateLLMProfile: %v", err)
	}
	testLLM := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_llm_routing", `{"action":"test_profile","profile_id":"LocalOllama","prompt":"hi"}`))
	if testLLM["profile_id"] != p1.ID {
		t.Fatalf("manage_llm_routing test_profile failed: %+v", testLLM)
	}
	updRoute := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_llm_routing", `{"action":"update_routes","scenario":"report","primary_profile_id":"LocalOllama"}`))
	if updRoute["ok"] != true {
		t.Fatalf("manage_llm_routing update_routes failed: %+v", updRoute)
	}

	mkBotRoute := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_bots_and_outbox", `{
		"action":"create_route","bot_id":"`+botRW.ID+`","name":"晨间巡检","role":"inspection","event_kind":"inspection","cron_expr":"0 9 * * 1-5"
	}`))
	if mkBotRoute["ok"] != true {
		t.Fatalf("create_route failed: %+v", mkBotRoute)
	}
	trigRoute := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_bots_and_outbox", `{"action":"trigger_route","route_id":"晨间巡检"}`))
	if trigRoute["ok"] != true {
		t.Fatalf("trigger_route failed: %+v", trigRoute)
	}

	mkTpl := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_workflow_templates", `{
		"action":"create","name":"自定义代码审查","workspace_mode":"readonly","prompt_template":"review diff"
	}`))
	if mkTpl["ok"] != true {
		t.Fatalf("manage_workflow_templates create failed: %+v", mkTpl)
	}

	mkSrc := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u1", true, true, "manage_repo_and_workstation_sources", `{
		"action":"create_repo_source","name":"本机目录源","mode":"server_local","roots":["`+kbDir+`"]
	}`))
	if mkSrc["ok"] != true {
		t.Fatalf("create_repo_source failed: %+v", mkSrc)
	}
}

func TestBotPhase2_HighRiskConfirmAndSecurityGuards(t *testing.T) {
	ctx := context.Background()
	svc := setupPhase1BotTestService(t)

	botRW, _ := svc.CreateBotInstance(ctx, BotInstanceInput{
		Name: "RWBot2", Driver: "generic_webhook", Roles: []string{"all"}, Options: map[string]string{"tool_policy": "read_write"},
	})
	botRO, _ := svc.CreateBotInstance(ctx, BotInstanceInput{
		Name: "ROBot2", Driver: "generic_webhook", Roles: []string{"all"}, Options: map[string]string{"tool_policy": "read_only"},
	})

	// 1. Overwrite existing knowledge doc requires C# confirmation
	kbDir := t.TempDir()
	kb, err := svc.CreateKnowledgeBase(ctx, CreateKnowledgeBaseInput{Name: "安全测试库", SourceType: "local_dir", Location: kbDir})
	if err != nil {
		t.Fatalf("CreateKnowledgeBase: %v", err)
	}
	if _, err := svc.SaveKnowledgeDoc(ctx, kb.ID, "doc.md", "原始正文"); err != nil {
		t.Fatalf("SaveKnowledgeDoc: %v", err)
	}
	owOut := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u3", true, true, "manage_knowledge", `{
		"action":"save_doc","kb_id":"安全测试库","rel_path":"doc.md","content":"更新后的正文"
	}`))
	if owOut["requires_confirmation"] != true {
		t.Fatalf("overwriting existing doc must require confirmation: %+v", owOut)
	}
	beforeDoc, _ := svc.ReadKnowledgeDoc(ctx, kb.ID, "doc.md")
	if beforeDoc.Content != "原始正文" {
		t.Fatalf("doc must not change before confirmation, got %q", beforeDoc.Content)
	}
	cOW := owOut["confirm_code"].(string)
	if _, err := svc.HandleBotInbound(ctx, botRW.ID, "u3", "/confirm "+cOW); err != nil {
		t.Fatalf("confirm overwrite failed: %v", err)
	}
	afterDoc, _ := svc.ReadKnowledgeDoc(ctx, kb.ID, "doc.md")
	if afterDoc.Content != "更新后的正文" {
		t.Fatalf("expected updated doc content after confirmation, got %q", afterDoc.Content)
	}

	// 2. Delete KB requires C# confirmation
	delKB := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u3", true, true, "manage_knowledge", `{"action":"delete_base","kb_id":"安全测试库"}`))
	if delKB["requires_confirmation"] != true {
		t.Fatalf("delete_base must require confirmation: %+v", delKB)
	}
	if _, err := svc.HandleBotInbound(ctx, botRW.ID, "u3", "/confirm "+delKB["confirm_code"].(string)); err != nil {
		t.Fatalf("confirm delete_base failed: %v", err)
	}
	bases, _ := svc.ListKnowledgeBases(ctx)
	if len(bases) != 0 {
		t.Fatalf("expected KB deleted, got %d bases", len(bases))
	}

	// 3. Delete custom workflow template requires C# confirmation
	tpl, err := svc.CreateWorkflowTemplate(ctx, WorkflowTemplateInput{Name: "待删模板", WorkspaceMode: "readonly"})
	if err != nil {
		t.Fatalf("CreateWorkflowTemplate: %v", err)
	}
	delTpl := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u3", true, true, "manage_workflow_templates", `{"action":"delete","template_id":"`+tpl.ID+`"}`))
	if delTpl["requires_confirmation"] != true {
		t.Fatalf("delete template must require confirmation: %+v", delTpl)
	}
	if _, err := svc.HandleBotInbound(ctx, botRW.ID, "u3", "/confirm "+delTpl["confirm_code"].(string)); err != nil {
		t.Fatalf("confirm delete template failed: %v", err)
	}

	// 4. Security guard: reject plaintext secrets
	secErr1 := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u3", true, true, "manage_integrations", `{"action":"update_options","connection_id":"x","secret":"plain-secret"}`))
	if secErr1["error"] == nil || !strings.Contains(secErr1["error"].(string), "明文密钥") {
		t.Fatalf("expected plaintext secret rejection on manage_integrations: %+v", secErr1)
	}
	secErr2 := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u3", true, true, "manage_llm_routing", `{"action":"list_profiles","api_key":"sk-123"}`))
	if secErr2["error"] == nil || !strings.Contains(secErr2["error"].(string), "明文 API Key") {
		t.Fatalf("expected plaintext api_key rejection on manage_llm_routing: %+v", secErr2)
	}

	// 5. Anti-self-lock: disallow disabling/deleting bot or sole enabled LLM profile
	lockBot := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u3", true, true, "manage_bots_and_outbox", `{"action":"disable_bot","bot_id":"`+botRW.ID+`"}`))
	if lockBot["error"] == nil || !strings.Contains(lockBot["error"].(string), "防自锁") {
		t.Fatalf("expected anti-self-lock on disable_bot: %+v", lockBot)
	}
	soleLLM, _ := svc.CreateLLMProfile(ctx, LLMProfileInput{Name: "SoleLLM", Driver: "ollama", Model: "qwen"})
	lockLLM := decodeToolResult(t, svc.executeBotTool(ctx, botRW, "u3", true, true, "manage_llm_routing", `{"action":"toggle_profile","profile_id":"`+soleLLM.ID+`","enabled":false}`))
	if lockLLM["error"] == nil || !strings.Contains(lockLLM["error"].(string), "防自锁") {
		t.Fatalf("expected anti-self-lock on sole enabled LLM profile: %+v", lockLLM)
	}

	// 6. Read-only bot blocked from Phase 2 write tools
	roDeny := decodeToolResult(t, svc.executeBotTool(ctx, botRO, "u3", false, false, "manage_system_overview", `{"action":"update_git_config","author_aliases":["hacker"]}`))
	if roDeny["error"] == nil || !strings.Contains(roDeny["error"].(string), "未开启写入权限") {
		t.Fatalf("expected read_only write rejection: %+v", roDeny)
	}
}

func TestBotStreamProgress_WeComAIBotInPlaceFrames(t *testing.T) {
	if got := formatBotToolProgressLabel("get_issue_detail", `{"issue_key":"PROJ-42"}`); !strings.Contains(got, "查询外部工单详情") || !strings.Contains(got, "PROJ-42") {
		t.Fatalf("unexpected tool progress label: %q", got)
	}

	svc := setupPhase1BotTestService(t)
	ctx := context.Background()

	// Mock OpenAI-compatible LLM that calls list_tasks on round 1 and answers on round 2
	var llmMu sync.Mutex
	llmRound := 0
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		llmMu.Lock()
		llmRound++
		round := llmRound
		llmMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if round == 1 {
			// Pause slightly so the initial progress frame + tool progress frame both pass the throttle window
			time.Sleep(100 * time.Millisecond)
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"","tool_calls":[{"id":"tc_1","type":"function","function":{"name":"list_tasks","arguments":"{}"}}]}}]}`))
			return
		}
		time.Sleep(1300 * time.Millisecond)
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"已核查：当前任务列表已确认。"}}]}`))
	}))
	defer llmSrv.Close()

	prof, err := svc.CreateLLMProfile(ctx, LLMProfileInput{
		Name:    "StreamTestLLM",
		Driver:  "openai_compat",
		BaseURL: llmSrv.URL + "/v1",
		Model:   "test-model",
	})
	if err != nil {
		t.Fatalf("CreateLLMProfile: %v", err)
	}
	if _, err := svc.UpdateLLMRoutes(ctx, []domain.LLMRoute{{Scenario: "bot", ProfileID: prof.ID}}); err != nil {
		t.Fatalf("UpdateLLMRoutes: %v", err)
	}

	type streamFrame struct {
		ReqID    string
		StreamID string
		Finish   bool
		Content  string
	}
	framesCh := make(chan streamFrame, 16)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			var f struct {
				Cmd     string            `json:"cmd"`
				Headers map[string]string `json:"headers"`
				Body    map[string]any    `json:"body"`
			}
			if err := conn.ReadJSON(&f); err != nil {
				return
			}
			switch f.Cmd {
			case "aibot_subscribe":
				_ = conn.WriteJSON(map[string]any{"headers": f.Headers, "errcode": 0, "errmsg": "ok"})
				_ = conn.WriteJSON(map[string]any{
					"cmd":     "aibot_msg_callback",
					"headers": map[string]string{"req_id": "req-stream-1"},
					"body": map[string]any{
						"msgid":    "msg-1",
						"chattype": "single",
						"from":     map[string]string{"userid": "tester-1"},
						"msgtype":  "text",
						"text":     map[string]string{"content": "帮我看看当前任务进度"},
					},
				})
			case "aibot_respond_msg":
				if sm, ok := f.Body["stream"].(map[string]any); ok {
					id, _ := sm["id"].(string)
					fin, _ := sm["finish"].(bool)
					content, _ := sm["content"].(string)
					framesCh <- streamFrame{
						ReqID:    f.Headers["req_id"],
						StreamID: id,
						Finish:   fin,
						Content:  content,
					}
				}
			}
		}
	}))
	defer wsSrv.Close()

	botInst, err := svc.CreateBotInstance(ctx, BotInstanceInput{
		Name:   "StreamProgressBot",
		Driver: "wecom_aibot",
		Secret: "sec-123",
		Roles:  []string{"all"},
		Options: map[string]string{
			"bot_id":       "aibot-stream-test",
			"owner_userid": "tester-1",
			"ws_url":       "ws" + strings.TrimPrefix(wsSrv.URL, "http"),
		},
	})
	if err != nil {
		t.Fatalf("CreateBotInstance: %v", err)
	}

	hubCtx, hubCancel := context.WithCancel(context.Background())
	defer hubCancel()
	hub := bot.NewAIBotHub(
		func(hctx context.Context, botID, sender, text string) (string, error) {
			r, herr := svc.HandleBotInbound(hctx, botID, sender, text)
			return r.ReplyMD, herr
		},
		nil,
	)
	hub.Sync(hubCtx, []domain.BotInstance{botInst}, map[string]string{botInst.ID: "sec-123"})

	var gotFrames []streamFrame
	deadline := time.After(8 * time.Second)
	for {
		select {
		case sf := <-framesCh:
			gotFrames = append(gotFrames, sf)
			if sf.Finish {
				goto Verify
			}
		case <-deadline:
			t.Fatalf("timed out waiting for final finish=true frame, got %d frames: %+v", len(gotFrames), gotFrames)
		}
	}

Verify:
	if len(gotFrames) < 2 {
		t.Fatalf("expected at least 1 intermediate progress frame (finish=false) + 1 final frame (finish=true), got %d: %+v", len(gotFrames), gotFrames)
	}
	wantStreamID := gotFrames[0].StreamID
	if wantStreamID == "" {
		t.Fatalf("expected non-empty stream.id")
	}
	for i, f := range gotFrames {
		if f.ReqID != "req-stream-1" {
			t.Fatalf("frame %d req_id=%q, want req-stream-1", i, f.ReqID)
		}
		if f.StreamID != wantStreamID {
			t.Fatalf("frame %d stream.id=%q, want %q (must reuse same stream.id for in-place update)", i, f.StreamID, wantStreamID)
		}
		if i < len(gotFrames)-1 && f.Finish {
			t.Fatalf("frame %d prematurely finished", i)
		}
	}
	if !strings.Contains(gotFrames[0].Content, "正在处理请求") {
		t.Fatalf("expected initial progress frame to contain 正在处理请求, got %q", gotFrames[0].Content)
	}
	final := gotFrames[len(gotFrames)-1]
	if !final.Finish || !strings.Contains(final.Content, "已核查：当前任务列表已确认") {
		t.Fatalf("unexpected final frame: %+v", final)
	}
}

func TestBotHistoryIsolationAndProactiveUpsert(t *testing.T) {
	ctx := context.Background()
	svc := setupPhase1BotTestService(t)
	store, _, err := svc.requireStore()
	if err != nil {
		t.Fatalf("requireStore: %v", err)
	}

	// Simulate real conversation followed by repeated proactive pushes of the same kind.
	_ = store.AppendBotChatMessage(ctx, "bot-1", "u1", "user", "查看任务状态", 24)
	_ = store.AppendBotChatMessage(ctx, "bot-1", "u1", "assistant", "当前有 2 条进行中任务。", 24)
	for i := 1; i <= 15; i++ {
		body := fmt.Sprintf("[主动推送·例行巡检]\n第 %d 次巡检结果：%s", i, strings.Repeat("巡检条目内容", 400))
		if err := store.UpsertProactiveBotChatMessage(ctx, "bot-1", "u1", "[主动推送·例行巡检]", body, 24); err != nil {
			t.Fatalf("UpsertProactiveBotChatMessage: %v", err)
		}
	}

	raw, err := store.ListBotChatMessages(ctx, "bot-1", "u1", 60)
	if err != nil {
		t.Fatalf("ListBotChatMessages: %v", err)
	}
	if len(raw) != 3 {
		t.Fatalf("expected 3 messages (user + assistant + 1 deduplicated proactive push), got %d", len(raw))
	}
	if !strings.Contains(raw[2].Content, "第 15 次巡检结果") {
		t.Fatalf("expected latest proactive push kept, got %q", raw[2].Content[:80])
	}

	// Also verify read-side filter protects against legacy DBs with 24 stacked proactive pushes.
	var legacy []domain.BotChatMessage
	legacy = append(legacy, domain.BotChatMessage{Role: "user", Content: "真实提问1"})
	legacy = append(legacy, domain.BotChatMessage{Role: "assistant", Content: "真实回答1"})
	for i := 1; i <= 24; i++ {
		legacy = append(legacy, domain.BotChatMessage{
			Role:    "assistant",
			Content: fmt.Sprintf("[主动推送·例行巡检]\n旧巡检 #%d %s", i, strings.Repeat("长文本", 600)),
		})
	}
	filtered := filterBotConversationHistory(legacy, 24)
	if len(filtered) != 3 {
		t.Fatalf("expected 3 filtered messages (2 dialogue + 1 latest proactive), got %d", len(filtered))
	}
	if filtered[0].Content != "真实提问1" || filtered[1].Content != "真实回答1" {
		t.Fatalf("real dialogue turns were not preserved: %+v", filtered[:2])
	}
	if !strings.Contains(filtered[2].Content, "旧巡检 #24") || len([]rune(filtered[2].Content)) > 910 {
		t.Fatalf("proactive push not truncated or not latest: len=%d", len([]rune(filtered[2].Content)))
	}

	// Verify tool output capping.
	capped := capBotToolOutput(strings.Repeat("甲", 8000), 6000)
	if !strings.Contains(capped, "工具返回已截断，原长 8000 字符") {
		t.Fatalf("expected truncation notice, got tail=%q", capped[len(capped)-60:])
	}
}

func TestLLMRouteCircuitBreakerFastFailover(t *testing.T) {
	ctx := context.Background()
	svc := setupPhase1BotTestService(t)

	var primaryHits, fallbackHits int
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits++
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"code":"model_not_found","message":"No available channel"}}`))
	}))
	defer primarySrv.Close()

	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackHits++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": "备选模型快速响应"},
			}},
		})
	}))
	defer fallbackSrv.Close()

	p1, err := svc.CreateLLMProfile(ctx, LLMProfileInput{
		Name:    "Primary-Down",
		Driver:  "openai_compat",
		BaseURL: primarySrv.URL + "/v1",
		Model:   "primary-m",
		Secret:  "k1",
	})
	if err != nil {
		t.Fatalf("CreateLLMProfile primary: %v", err)
	}
	p2, err := svc.CreateLLMProfile(ctx, LLMProfileInput{
		Name:    "Fallback-Healthy",
		Driver:  "openai_compat",
		BaseURL: fallbackSrv.URL + "/v1",
		Model:   "fallback-m",
		Secret:  "k2",
	})
	if err != nil {
		t.Fatalf("CreateLLMProfile fallback: %v", err)
	}
	if _, err := svc.UpdateLLMRoutes(ctx, []domain.LLMRoute{
		{Scenario: "bot", ProfileID: p1.ID, FallbackProfileID: p2.ID},
	}); err != nil {
		t.Fatalf("UpdateLLMRoutes: %v", err)
	}

	msgs := []components.ChatMessage{{Role: "user", Content: "hi"}}
	resp1, used1, err := svc.ChatWithToolsLLM(ctx, "bot", "", msgs, nil, components.GenerateOptions{})
	if err != nil || used1.ID != p2.ID || resp1.Content != "备选模型快速响应" {
		t.Fatalf("call 1 expected fallback success, got resp=%+v used=%s err=%v", resp1, used1.ID, err)
	}
	resp2, used2, err := svc.ChatWithToolsLLM(ctx, "bot", "", msgs, nil, components.GenerateOptions{})
	if err != nil || used2.ID != p2.ID || resp2.Content != "备选模型快速响应" {
		t.Fatalf("call 2 expected fallback success, got resp=%+v used=%s err=%v", resp2, used2.ID, err)
	}
	if primaryHits != 1 || fallbackHits != 2 {
		t.Fatalf("expected primary to be hit only once before cooldown and skipped on call 2; got primaryHits=%d fallbackHits=%d", primaryHits, fallbackHits)
	}
}

func TestBotUpstream503DoesNotDoubleRetryFallback(t *testing.T) {
	ctx := context.Background()
	svc := setupPhase1BotTestService(t)

	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"No capacity available"}}`))
	}))
	defer srv.Close()

	p, err := svc.CreateLLMProfile(ctx, LLMProfileInput{
		Name:    "Upstream-503",
		Driver:  "openai_compat",
		BaseURL: srv.URL + "/v1",
		Model:   "test-m",
		Secret:  "k1",
	})
	if err != nil {
		t.Fatalf("CreateLLMProfile: %v", err)
	}
	if _, err := svc.UpdateLLMRoutes(ctx, []domain.LLMRoute{
		{Scenario: "bot", ProfileID: p.ID},
	}); err != nil {
		t.Fatalf("UpdateLLMRoutes: %v", err)
	}
	botInst, err := svc.CreateBotInstance(ctx, BotInstanceInput{
		Name:   "TestBot503",
		Driver: "wecom_aibot",
		Roles:  []string{"all"},
	})
	if err != nil {
		t.Fatalf("CreateBotInstance: %v", err)
	}

	res, err := svc.HandleBotInbound(ctx, botInst.ID, "u1", "测试响应速度")
	if err != nil {
		t.Fatalf("HandleBotInbound: %v", err)
	}
	if hits != 1 {
		t.Fatalf("expected upstream 503 to be called exactly once (no double fallback retry), got hits=%d", hits)
	}
	if res.Intent != "error" || !strings.Contains(res.ReplyMD, "503") {
		t.Fatalf("expected immediate error reply with 503, got %+v", res)
	}
}

func TestBotStopCancelsInFlightRequest(t *testing.T) {
	ctx := context.Background()
	svc := setupPhase1BotTestService(t)

	started := make(chan struct{}, 1)
	releaseSrv := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-releaseSrv:
		}
	}))
	defer func() {
		close(releaseSrv)
		srv.Close()
	}()

	p, err := svc.CreateLLMProfile(ctx, LLMProfileInput{
		Name:    "Slow-Model",
		Driver:  "openai_compat",
		BaseURL: srv.URL + "/v1",
		Model:   "slow-m",
		Secret:  "k1",
	})
	if err != nil {
		t.Fatalf("CreateLLMProfile: %v", err)
	}
	if _, err := svc.UpdateLLMRoutes(ctx, []domain.LLMRoute{
		{Scenario: "bot", ProfileID: p.ID},
	}); err != nil {
		t.Fatalf("UpdateLLMRoutes: %v", err)
	}
	botInst, err := svc.CreateBotInstance(ctx, BotInstanceInput{
		Name:   "StopBot",
		Driver: "wecom_aibot",
		Roles:  []string{"all"},
	})
	if err != nil {
		t.Fatalf("CreateBotInstance: %v", err)
	}

	inFlightDone := make(chan domain.BotInboundResult, 1)
	go func() {
		r, _ := svc.HandleBotInbound(ctx, botInst.ID, "u1", "查一下全部进度")
		inFlightDone <- r
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for in-flight LLM request to start")
	}

	stopRes, err := svc.HandleBotInbound(ctx, botInst.ID, "u1", "停止")
	if err != nil {
		t.Fatalf("HandleBotInbound stop: %v", err)
	}
	if stopRes.Intent != "stop" || !strings.Contains(stopRes.ReplyMD, "已中止") {
		t.Fatalf("unexpected stop reply: %+v", stopRes)
	}

	select {
	case aborted := <-inFlightDone:
		if aborted.Intent != "cancelled" || !strings.Contains(aborted.ReplyMD, "已按指令中止") {
			t.Fatalf("expected cancelled result for aborted request, got %+v", aborted)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for in-flight request to abort after /stop")
	}
}
