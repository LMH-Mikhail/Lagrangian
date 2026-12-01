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
	"testing"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/agentclient"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/runner"
)

func initTestGoGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()

	write := func(rel, content string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	write("go.mod", "module example.com/sample\n\ngo 1.22\n")
	write("calc.go", "package sample\n\nfunc Add(a, b int) int { return a - b }\n")
	write("calc_test.go", "package sample\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif got := Add(2, 3); got != 5 {\n\t\tt.Fatalf(\"got %d, want 5\", got)\n\t}\n}\n")

	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Test Bot")
	runGit("config", "user.email", "test@example.com")
	runGit("add", ".")
	runGit("commit", "-m", "initial buggy commit")
	return dir
}

func TestPhase45_AutonomousTaskRunner_FullSuite(t *testing.T) {
	srv, svc, token := setupAuthedPhase3Server(t)

	// --- 1. Verify 5 universal built-in templates seeded, customizable, and resettable ---
	tplRR := doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/runner/templates", nil)
	if tplRR.Code != http.StatusOK {
		t.Fatalf("list templates failed: %d %s", tplRR.Code, tplRR.Body.String())
	}
	var tplList struct {
		Templates []domain.WorkflowTemplate `json:"templates"`
	}
	_ = json.Unmarshal(tplRR.Body.Bytes(), &tplList)
	if len(tplList.Templates) != 5 {
		t.Fatalf("expected 5 built-in templates, got %d", len(tplList.Templates))
	}
	seenIDs := map[string]bool{}
	for _, tpl := range tplList.Templates {
		seenIDs[tpl.ID] = true
	}
	for _, want := range []string{"design", "feature", "bugfix", "test_qa", "review_audit"} {
		if !seenIDs[want] {
			t.Fatalf("missing built-in template %q", want)
		}
	}

	// Customize built-in 'feature' template
	updRR := doAuthedJSON(t, srv, token, http.MethodPatch, "/api/v1/runner/templates/feature", map[string]any{
		"max_diff_files":  12,
		"delivery_policy": "auto_push_branch",
		"prompt_template": "CUSTOM_FEATURE_PROMPT",
	})
	if updRR.Code != http.StatusOK {
		t.Fatalf("customize built-in template failed: %d %s", updRR.Code, updRR.Body.String())
	}
	var customized domain.WorkflowTemplate
	_ = json.Unmarshal(updRR.Body.Bytes(), &customized)
	if customized.MaxDiffFiles != 12 || customized.DeliveryPolicy != "auto_push_branch" || customized.PromptTemplate != "CUSTOM_FEATURE_PROMPT" {
		t.Fatalf("built-in customization did not persist: %+v", customized)
	}

	// Built-in template cannot be deleted
	delBuiltinRR := doAuthedJSON(t, srv, token, http.MethodDelete, "/api/v1/runner/templates/feature", nil)
	if delBuiltinRR.Code != http.StatusConflict {
		t.Fatalf("expected 409 deleting built-in template, got %d", delBuiltinRR.Code)
	}

	// Reset built-in 'feature' back to default
	rstRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/templates/feature/reset", nil)
	if rstRR.Code != http.StatusOK {
		t.Fatalf("reset built-in template failed: %d %s", rstRR.Code, rstRR.Body.String())
	}
	var restored domain.WorkflowTemplate
	_ = json.Unmarshal(rstRR.Body.Bytes(), &restored)
	if restored.MaxDiffFiles != 25 || restored.DeliveryPolicy != "local_branch_only" {
		t.Fatalf("reset did not restore defaults: %+v", restored)
	}

	// Create and delete a custom template
	customRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/templates", map[string]any{
		"id":             "custom_doc",
		"name":           "文档整理",
		"workspace_mode": "readonly",
		"stages":         []string{"context_gather", "execute", "scope_guard", "deliver"},
	})
	if customRR.Code != http.StatusCreated {
		t.Fatalf("create custom template failed: %d %s", customRR.Code, customRR.Body.String())
	}
	delCustomRR := doAuthedJSON(t, srv, token, http.MethodDelete, "/api/v1/runner/templates/custom_doc", nil)
	if delCustomRR.Code != http.StatusOK {
		t.Fatalf("delete custom template failed: %d %s", delCustomRR.Code, delCustomRR.Body.String())
	}

	// Create a task bound to a real git repository
	repoDir := initTestGoGitRepo(t)
	taskRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks", map[string]any{
		"title":    "Phase 4.5 自主执行验证任务",
		"status":   "in_progress",
		"priority": "high",
		"tags":     []string{"auto-ready", "backend"},
	})
	if taskRR.Code != http.StatusCreated {
		t.Fatalf("create task failed: %d %s", taskRR.Code, taskRR.Body.String())
	}
	var task domain.Task
	_ = json.Unmarshal(taskRR.Body.Bytes(), &task)

	// --- 2. Readonly Design Workflow (Pass + Dirty-Modification Rejection) ---
	readonlyOkRunnerRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents", map[string]any{
		"name":             "Readonly-Designer",
		"driver":           "generic_cli",
		"execution_mode":   "local_runner",
		"command_template": `sh -c 'printf "# 设计方案\n\n目标：零代码修改只读产出。\n"'`,
	})
	if readonlyOkRunnerRR.Code != http.StatusCreated {
		t.Fatalf("create readonly runner failed: %d %s", readonlyOkRunnerRR.Code, readonlyOkRunnerRR.Body.String())
	}
	var readonlyOkRunner domain.AgentRunner
	_ = json.Unmarshal(readonlyOkRunnerRR.Body.Bytes(), &readonlyOkRunner)

	designEnqRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":       task.ID,
		"template_id":   "design",
		"runner_id":     readonlyOkRunner.ID,
		"repo_path":     repoDir,
		"schedule_mode": "immediate",
		"goal":          "输出模块技术设计方案",
	})
	if designEnqRR.Code != http.StatusCreated {
		t.Fatalf("enqueue design run failed: %d %s", designEnqRR.Code, designEnqRR.Body.String())
	}
	var designEnq domain.AutoRunDetail
	_ = json.Unmarshal(designEnqRR.Body.Bytes(), &designEnq)

	designStartRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+designEnq.Run.ID+"/start?sync=1", nil)
	if designStartRR.Code != http.StatusOK {
		t.Fatalf("start design run failed: %d %s", designStartRR.Code, designStartRR.Body.String())
	}
	var designRes domain.AutoRunDetail
	_ = json.Unmarshal(designStartRR.Body.Bytes(), &designRes)
	if designRes.Run.Status != "succeeded" {
		t.Fatalf("expected readonly design succeeded, got %s (err=%s)", designRes.Run.Status, designRes.Run.ErrorMsg)
	}
	if !strings.Contains(designRes.Run.OutputMD, "设计方案") {
		t.Fatalf("expected design output markdown, got %q", designRes.Run.OutputMD)
	}

	// Readonly violation: runner writes an unauthorized file -> must fail at scope_guard
	readonlyBadRunnerRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents", map[string]any{
		"name":             "Readonly-Violator",
		"driver":           "generic_cli",
		"execution_mode":   "local_runner",
		"command_template": `sh -c 'echo hack > {worktree}/unauthorized.txt'`,
	})
	var readonlyBadRunner domain.AgentRunner
	_ = json.Unmarshal(readonlyBadRunnerRR.Body.Bytes(), &readonlyBadRunner)

	badDesignEnqRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":     task.ID,
		"template_id": "design",
		"runner_id":   readonlyBadRunner.ID,
		"repo_path":   repoDir,
		"goal":        "验证只读模式拦截改动",
	})
	var badDesignEnq domain.AutoRunDetail
	_ = json.Unmarshal(badDesignEnqRR.Body.Bytes(), &badDesignEnq)
	badDesignStartRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+badDesignEnq.Run.ID+"/start?sync=1", nil)
	var badDesignRes domain.AutoRunDetail
	_ = json.Unmarshal(badDesignStartRR.Body.Bytes(), &badDesignRes)
	if badDesignRes.Run.Status != "failed" || !strings.Contains(badDesignRes.Run.ErrorMsg, "只读") {
		t.Fatalf("expected readonly violation failure, got status=%s err=%q", badDesignRes.Run.Status, badDesignRes.Run.ErrorMsg)
	}
	_ = os.Remove(filepath.Join(repoDir, "unauthorized.txt"))

	// --- 3. Bugfix TDD (Fail-First Reproduce -> Execute -> Auto-Fix Round 1 -> Verify Gate Pass -> Isolated Branch Commit) ---
	bugfixScript := filepath.Join(t.TempDir(), "bugfix_agent.sh")
	scriptBody := `#!/bin/sh
set -e
COUNTER_FILE="$1/.attempt_count"
COUNT=0
if [ -f "$COUNTER_FILE" ]; then
  COUNT=$(cat "$COUNTER_FILE")
fi
COUNT=$((COUNT + 1))
if [ "$COUNT" -lt 3 ]; then
  echo "$COUNT" > "$COUNTER_FILE"
  printf 'package sample\n\nfunc Add(a, b int) int { return a - b }\n' > "$1/calc.go"
  echo "Call $COUNT: bug still reproduces"
else
  rm -f "$COUNTER_FILE"
  printf 'package sample\n\nfunc Add(a, b int) int { return a + b }\n' > "$1/calc.go"
  echo "Call $COUNT (auto-fix round 1): fixed Add to return a + b"
fi
`
	if err := os.WriteFile(bugfixScript, []byte(scriptBody), 0o755); err != nil {
		t.Fatalf("write bugfix script: %v", err)
	}

	bugfixRunnerRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents", map[string]any{
		"name":             "Bugfix-TDD-Runner",
		"driver":           "generic_cli",
		"execution_mode":   "local_runner",
		"command_template": bugfixScript + " {worktree}",
	})
	var bugfixRunner domain.AgentRunner
	_ = json.Unmarshal(bugfixRunnerRR.Body.Bytes(), &bugfixRunner)

	bugEnqRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":             task.ID,
		"template_id":         "bugfix",
		"runner_id":           bugfixRunner.ID,
		"repo_path":           repoDir,
		"goal":                "修复 Add 减法缺陷",
		"acceptance_criteria": "go test ./... 通过且仅改动 calc.go",
		"reproduce_command":   "go test ./...",
		"verify_commands":     []string{"go test ./..."},
	})
	if bugEnqRR.Code != http.StatusCreated {
		t.Fatalf("enqueue bugfix failed: %d %s", bugEnqRR.Code, bugEnqRR.Body.String())
	}
	var bugEnq domain.AutoRunDetail
	_ = json.Unmarshal(bugEnqRR.Body.Bytes(), &bugEnq)

	bugStartRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+bugEnq.Run.ID+"/start?sync=1", nil)
	if bugStartRR.Code != http.StatusOK {
		t.Fatalf("start bugfix failed: %d %s", bugStartRR.Code, bugStartRR.Body.String())
	}
	var bugRes domain.AutoRunDetail
	_ = json.Unmarshal(bugStartRR.Body.Bytes(), &bugRes)
	if bugRes.Run.Status != "succeeded" {
		t.Fatalf("expected bugfix succeeded, got status=%s err=%s", bugRes.Run.Status, bugRes.Run.ErrorMsg)
	}
	if bugRes.Run.FixRoundsUsed != 1 {
		t.Fatalf("expected fix_rounds_used=1, got %d", bugRes.Run.FixRoundsUsed)
	}
	if bugRes.Run.CommitSHA == "" || !strings.HasPrefix(bugRes.Run.WorkBranch, "ai/") {
		t.Fatalf("expected commit on isolated ai/* branch, got sha=%q branch=%q", bugRes.Run.CommitSHA, bugRes.Run.WorkBranch)
	}
	// Verify main branch still has original buggy code (strict isolation)
	mainCalc, _ := os.ReadFile(filepath.Join(repoDir, "calc.go"))
	if !strings.Contains(string(mainCalc), "a - b") {
		t.Fatalf("main worktree was mutated unexpectedly: %s", string(mainCalc))
	}

	// Verify cleanup-worktree removes the isolated worktree directory
	if _, err := os.Stat(bugRes.Run.WorktreePath); err != nil {
		t.Fatalf("expected worktree to exist before cleanup: %v", err)
	}
	cleanRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+bugRes.Run.ID+"/cleanup-worktree", nil)
	if cleanRR.Code != http.StatusOK {
		t.Fatalf("cleanup worktree failed: %d %s", cleanRR.Code, cleanRR.Body.String())
	}
	if _, err := os.Stat(bugRes.Run.WorktreePath); !os.IsNotExist(err) {
		t.Fatalf("expected worktree removed after cleanup, stat err=%v", err)
	}

	// --- 4. test_qa Path Whitelist Enforcement & Failure Worktree Preservation ---
	violateWhitelistRunnerRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents", map[string]any{
		"name":             "Business-Code-Editor",
		"driver":           "generic_cli",
		"execution_mode":   "local_runner",
		"command_template": `sh -c 'printf "package sample\n\nfunc Add(a, b int) int { return a + b }\n" > {worktree}/calc.go'`,
	})
	var violateRunner domain.AgentRunner
	_ = json.Unmarshal(violateWhitelistRunnerRR.Body.Bytes(), &violateRunner)

	qaEnqRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":     task.ID,
		"template_id": "test_qa",
		"runner_id":   violateRunner.ID,
		"repo_path":   repoDir,
		"goal":        "补齐单元测试",
	})
	var qaEnq domain.AutoRunDetail
	_ = json.Unmarshal(qaEnqRR.Body.Bytes(), &qaEnq)

	qaStartRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+qaEnq.Run.ID+"/start?sync=1", nil)
	var qaRes domain.AutoRunDetail
	_ = json.Unmarshal(qaStartRR.Body.Bytes(), &qaRes)
	if qaRes.Run.Status != "failed" || !strings.Contains(qaRes.Run.ErrorMsg, "白名单") {
		t.Fatalf("expected test_qa path whitelist failure, got status=%s err=%q", qaRes.Run.Status, qaRes.Run.ErrorMsg)
	}
	// On failure, worktree MUST be preserved on disk for user takeover
	if _, err := os.Stat(qaRes.Run.WorktreePath); err != nil {
		t.Fatalf("expected failed run worktree preserved on disk: %v", err)
	}
	_ = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+qaRes.Run.ID+"/cleanup-worktree", nil)

	// --- 5. Dual Mode: Remote Worker (lagrangian-agent --worker) via ClaimAndExecuteOnce ---
	httpSrv := httptest.NewServer(srv)
	defer httpSrv.Close()

	remoteRunnerRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents", map[string]any{
		"name":             "Remote-Workstation-Codex",
		"driver":           "generic_cli",
		"execution_mode":   "remote_worker",
		"workstation_id":   "ws:devbox-alpha",
		"command_template": `sh -c 'printf "package sample\n\nfunc Add(a, b int) int { return a + b }\n" > {worktree}/calc.go'`,
	})
	if remoteRunnerRR.Code != http.StatusCreated {
		t.Fatalf("create remote runner failed: %d %s", remoteRunnerRR.Code, remoteRunnerRR.Body.String())
	}
	var remoteRunner domain.AgentRunner
	_ = json.Unmarshal(remoteRunnerRR.Body.Bytes(), &remoteRunner)

	remEnqRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":         task.ID,
		"template_id":     "feature",
		"runner_id":       remoteRunner.ID,
		"repo_path":       repoDir,
		"goal":            "远端工作节点开发 Add 函数",
		"verify_commands": []string{"go test ./..."},
	})
	if remEnqRR.Code != http.StatusCreated {
		t.Fatalf("enqueue remote run failed: %d %s", remEnqRR.Code, remEnqRR.Body.String())
	}
	var remEnq domain.AutoRunDetail
	_ = json.Unmarshal(remEnqRR.Body.Bytes(), &remEnq)
	if remEnq.Run.ExecutionMode != "remote_worker" || remEnq.Run.WorkstationID != "ws:devbox-alpha" {
		t.Fatalf("expected remote_worker mode, got %+v", remEnq.Run)
	}

	workerRes, err := agentclient.ClaimAndExecuteOnce(context.Background(), agentclient.WorkerConfig{
		ServerURL:       httpSrv.URL,
		Token:           token,
		WorkstationID:   "ws:devbox-alpha",
		WorktreeBaseDir: filepath.Join(t.TempDir(), "remote-wt"),
	}, httpSrv.Client())
	if err != nil {
		t.Fatalf("remote ClaimAndExecuteOnce failed: %v", err)
	}
	if !workerRes.Claimed || workerRes.RunID != remEnq.Run.ID || workerRes.Outcome.Status != "succeeded" {
		t.Fatalf("unexpected remote worker result: %+v", workerRes)
	}

	remGetRR := doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/runner/runs/"+remEnq.Run.ID, nil)
	var remAfter domain.AutoRunDetail
	_ = json.Unmarshal(remGetRR.Body.Bytes(), &remAfter)
	if remAfter.Run.Status != "succeeded" || remAfter.Run.CommitSHA == "" {
		t.Fatalf("expected remote run succeeded on server, got status=%s sha=%q", remAfter.Run.Status, remAfter.Run.CommitSHA)
	}
	_ = runner.RemoveWorktree(context.Background(), repoDir, workerRes.Outcome.WorktreePath)

	// --- 6. Component Settings API (auto_runner) & Registry Status ---
	cfgUpdRR := doAuthedJSON(t, srv, token, http.MethodPut, "/api/v1/config/components/auto_runner", map[string]any{
		"runner": map[string]any{
			"enabled":            true,
			"enable_auto_pickup": true, // must be ignored/preserved by server
			"max_concurrent":     3,
			"default_window":     "22:30-06:30",
			"notify_bot_role":    "inspection",
		},
	})
	if cfgUpdRR.Code != http.StatusOK {
		t.Fatalf("update auto_runner component config failed: %d %s", cfgUpdRR.Code, cfgUpdRR.Body.String())
	}
	if svc.Config().Components.Runner.MaxConcurrent != 3 || svc.Config().Components.Runner.DefaultWindow != "22:30-06:30" {
		t.Fatalf("runner config not updated: %+v", svc.Config().Components.Runner)
	}
	if svc.Config().Components.Runner.EnableAutoPickup {
		t.Fatalf("hidden enable_auto_pickup must NOT be toggled via component config API")
	}
	compRR := doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/components", nil)
	if compRR.Code != http.StatusOK || !strings.Contains(compRR.Body.String(), `"kind":"auto_runner"`) {
		t.Fatalf("expected auto_runner in /api/v1/components, got %d %s", compRR.Code, compRR.Body.String())
	}

	// --- 7. Hidden Internal Auto-Pickup Rules Feature Flag ---
	// Default disabled -> 403 feature_disabled
	hiddenListRR := doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/runner/pickup-rules", nil)
	if hiddenListRR.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when enable_auto_pickup=false, got %d %s", hiddenListRR.Code, hiddenListRR.Body.String())
	}

	// Enable hidden flag -> rule creation & idempotent evaluation works
	cfg := svc.Config()
	cfg.Components.Runner.EnableAutoPickup = true
	if _, err := svc.UpdateConfig(cfg); err != nil {
		t.Fatalf("enable auto pickup failed: %v", err)
	}
	ruleRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/pickup-rules", map[string]any{
		"name":          "自动拾取后端任务",
		"task_status":   "in_progress",
		"required_tags": []string{"auto-ready"},
		"template_id":   "design",
		"runner_id":     readonlyOkRunner.ID,
		"schedule_mode": "immediate",
	})
	if ruleRR.Code != http.StatusCreated {
		t.Fatalf("create pickup rule failed: %d %s", ruleRR.Code, ruleRR.Body.String())
	}
	eval1RR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/pickup-rules/evaluate", nil)
	if eval1RR.Code != http.StatusOK {
		t.Fatalf("evaluate pickup rules failed: %d %s", eval1RR.Code, eval1RR.Body.String())
	}
	var eval1 struct {
		Enqueued int `json:"enqueued"`
	}
	_ = json.Unmarshal(eval1RR.Body.Bytes(), &eval1)
	if eval1.Enqueued != 1 {
		t.Fatalf("expected 1 task auto-enqueued, got %d", eval1.Enqueued)
	}
	// Second evaluation must be idempotent (0 because task already has active queued run)
	eval2RR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/pickup-rules/evaluate", nil)
	var eval2 struct {
		Enqueued int `json:"enqueued"`
	}
	_ = json.Unmarshal(eval2RR.Body.Bytes(), &eval2)
	if eval2.Enqueued != 0 {
		t.Fatalf("expected 0 duplicate enqueues on second evaluation, got %d", eval2.Enqueued)
	}
}

func TestPhase45_ProtectedBranches_And_TimeWindows(t *testing.T) {
	for _, b := range []string{"main", "master", "develop", "prod", "release/1.2", "hotfix/urgent"} {
		if !runner.IsProtectedBranch(b) {
			t.Fatalf("expected %q to be protected", b)
		}
	}
	for _, b := range []string{"ai/run-123", "feat/runner", "fix/calc"} {
		if runner.IsProtectedBranch(b) {
			t.Fatalf("expected %q NOT to be protected", b)
		}
	}

	at := func(h, m int) time.Time {
		return time.Date(2026, 11, 30, h, m, 0, 0, time.Local)
	}
	// Overnight window 23:00-07:00
	if !runner.IsWithinTimeWindow("23:00-07:00", at(23, 30)) {
		t.Fatalf("23:30 should be inside 23:00-07:00")
	}
	if !runner.IsWithinTimeWindow("23:00-07:00", at(2, 15)) {
		t.Fatalf("02:15 should be inside 23:00-07:00")
	}
	if runner.IsWithinTimeWindow("23:00-07:00", at(14, 0)) {
		t.Fatalf("14:00 should be outside 23:00-07:00")
	}
	// Daytime window 09:00-18:00
	if !runner.IsWithinTimeWindow("09:00-18:00", at(10, 30)) {
		t.Fatalf("10:30 should be inside 09:00-18:00")
	}
	if runner.IsWithinTimeWindow("09:00-18:00", at(20, 0)) {
		t.Fatalf("20:00 should be outside 09:00-18:00")
	}
}
