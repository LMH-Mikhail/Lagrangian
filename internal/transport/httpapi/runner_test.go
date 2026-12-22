package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/agentclient"
	"github.com/lagrangian-dev/lagrangian/internal/core"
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

	// --- 8. Custom Composable Workflow Steps (Smoke-test pipeline with soft failure continue) ---
	smokeTplRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/templates", map[string]any{
		"id":             "smoke_check_test",
		"name":           "多步冒烟检查模板",
		"description":    "自由编排的只读冒烟验证流程",
		"workspace_mode": "readonly",
		"steps": []map[string]any{
			{
				"id":         "s1",
				"name":       "健康检查",
				"kind":       "shell_cmd",
				"commands":   []string{"echo health-ok"},
				"on_failure": "abort",
				"enabled":    true,
			},
			{
				"id":         "s2",
				"name":       "接口断言(允许失败继续)",
				"kind":       "shell_cmd",
				"commands":   []string{"echo api-mismatch >&2; exit 1"},
				"on_failure": "continue",
				"enabled":    true,
			},
			{
				"id":         "s3",
				"name":       "汇总冒烟结论",
				"kind":       "agent_prompt",
				"prompt":     "汇总前面健康检查与接口断言的结果",
				"on_failure": "abort",
				"enabled":    true,
			},
		},
	})
	if smokeTplRR.Code != http.StatusCreated {
		t.Fatalf("create custom step template failed: %d %s", smokeTplRR.Code, smokeTplRR.Body.String())
	}
	var smokeTpl domain.WorkflowTemplate
	_ = json.Unmarshal(smokeTplRR.Body.Bytes(), &smokeTpl)
	if len(smokeTpl.Steps) != 3 || smokeTpl.Steps[1].OnFailure != "continue" {
		t.Fatalf("unexpected custom steps persisted: %+v", smokeTpl.Steps)
	}

	smokeRunRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":     task.ID,
		"template_id": "smoke_check_test",
		"runner_id":   readonlyOkRunner.ID,
		"repo_path":   repoDir,
		"goal":        "执行冒烟验证并汇总异常",
	})
	if smokeRunRR.Code != http.StatusCreated {
		t.Fatalf("enqueue custom step run failed: %d %s", smokeRunRR.Code, smokeRunRR.Body.String())
	}
	var smokeRunDetail domain.AutoRunDetail
	_ = json.Unmarshal(smokeRunRR.Body.Bytes(), &smokeRunDetail)
	if len(smokeRunDetail.Stages) != 3 || smokeRunDetail.Stages[0].Stage != "1. 健康检查" {
		t.Fatalf("expected custom stage names on enqueue, got %+v", smokeRunDetail.Stages)
	}
	execSmokeRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+smokeRunDetail.Run.ID+"/start?sync=1", nil)
	if execSmokeRR.Code != http.StatusOK {
		t.Fatalf("execute custom step run failed: %d %s", execSmokeRR.Code, execSmokeRR.Body.String())
	}
	var execSmokeRes domain.AutoRunDetail
	_ = json.Unmarshal(execSmokeRR.Body.Bytes(), &execSmokeRes)
	if execSmokeRes.Run.Status != "needs_review" {
		t.Fatalf("expected needs_review after soft failure continue, got %q (%s)", execSmokeRes.Run.Status, execSmokeRes.Run.ErrorMsg)
	}
	if len(execSmokeRes.Stages) != 3 || execSmokeRes.Stages[0].Status != "passed" || execSmokeRes.Stages[1].Status != "failed" || execSmokeRes.Stages[2].Status != "passed" {
		t.Fatalf("expected stages [passed, failed, passed], got %+v", execSmokeRes.Stages)
	}

	// --- 9. Custom Steps with single_session execution mode ---
	singleTplRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/templates", map[string]any{
		"id":                  "custom_single_session",
		"name":                "连续会话自定义流程",
		"workspace_mode":      "readonly",
		"step_execution_mode": "single_session",
		"steps": []map[string]any{
			{"id": "a", "name": "准备信息", "kind": "agent_prompt", "prompt": "列出当前上下文", "enabled": true},
			{"id": "b", "name": "整理输出", "kind": "agent_prompt", "prompt": "形成最终摘要", "enabled": true},
		},
	})
	if singleTplRR.Code != http.StatusCreated {
		t.Fatalf("create single_session template failed: %d %s", singleTplRR.Code, singleTplRR.Body.String())
	}
	singleRunRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":     task.ID,
		"template_id": "custom_single_session",
		"runner_id":   readonlyOkRunner.ID,
		"repo_path":   repoDir,
		"goal":        "单次连续执行验证",
	})
	if singleRunRR.Code != http.StatusCreated {
		t.Fatalf("enqueue single_session run failed: %d %s", singleRunRR.Code, singleRunRR.Body.String())
	}
	var singleRun domain.AutoRunDetail
	_ = json.Unmarshal(singleRunRR.Body.Bytes(), &singleRun)
	singleStartRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+singleRun.Run.ID+"/start?sync=1", nil)
	if singleStartRR.Code != http.StatusOK {
		t.Fatalf("start single_session run failed: %d %s", singleStartRR.Code, singleStartRR.Body.String())
	}
	var singleRes domain.AutoRunDetail
	_ = json.Unmarshal(singleStartRR.Body.Bytes(), &singleRes)
	if singleRes.Run.Status != "succeeded" || len(singleRes.Stages) != 2 || singleRes.Stages[0].Status != "passed" || singleRes.Stages[1].Status != "passed" {
		t.Fatalf("expected single_session succeeded with 2 passed step stages, got status=%s stages=%+v", singleRes.Run.Status, singleRes.Stages)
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
	// Cross-midnight ask window 09:30-00:30 (quiet between 00:31 and 09:29)
	if !runner.IsWithinTimeWindow("09:30-00:30", at(23, 55)) {
		t.Fatalf("23:55 should be inside 09:30-00:30")
	}
	if !runner.IsWithinTimeWindow("09:30-00:30", at(0, 25)) {
		t.Fatalf("00:25 should be inside 09:30-00:30")
	}
	if runner.IsWithinTimeWindow("09:30-00:30", at(0, 31)) {
		t.Fatalf("00:31 should be outside 09:30-00:30 (quiet hours)")
	}
	if runner.IsWithinTimeWindow("09:30-00:30", at(9, 29)) {
		t.Fatalf("09:29 should be outside 09:30-00:30 (quiet hours)")
	}
	if !runner.IsWithinTimeWindow("09:30-00:30", at(9, 30)) {
		t.Fatalf("09:30 should be inside 09:30-00:30")
	}
}

func TestPhase45HumanInTheLoopQuietWindowAndResume(t *testing.T) {
	srv, svc, token := setupAuthedPhase3Server(t)
	ctx := context.Background()

	// Create an enabled bot instance so Outbox messages can be enqueued and inspected
	botRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/bots", map[string]any{
		"name":    "决策通知机器人",
		"driver":  "wecom_webhook",
		"roles":   []string{"report", "task_entry"},
		"enabled": true,
		"options": map[string]string{"webhook_url": "http://127.0.0.1:9/noop"},
	})
	if botRR.Code != http.StatusCreated {
		t.Fatalf("create bot failed: %d %s", botRR.Code, botRR.Body.String())
	}
	var botInst domain.BotInstance
	_ = json.Unmarshal(botRR.Body.Bytes(), &botInst)

	// Build a dynamic ask_window that excludes time.Now() (2h ago .. 1h ago) so quiet-hours deferral is deterministic at any hour
	now := time.Now()
	wStart := now.Add(-3 * time.Hour).Format("15:04")
	wEnd := now.Add(-2 * time.Hour).Format("15:04")
	quietAskWindow := wStart + "-" + wEnd

	cfgUpd := doAuthedJSON(t, srv, token, http.MethodPut, "/api/v1/config/components/auto_runner", map[string]any{
		"runner": map[string]any{
			"enabled":         true,
			"max_concurrent":  1,
			"notify_bot_role": "report",
			"ask_window":      quietAskWindow,
			"ask_digest_time": "09:30",
		},
	})
	if cfgUpd.Code != http.StatusOK {
		t.Fatalf("update runner ask_window failed: %d %s", cfgUpd.Code, cfgUpd.Body.String())
	}

	// Create tasks
	t1RR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks", map[string]any{
		"title": "需要人工决策的任务A", "status": "in_progress", "priority": "high",
	})
	var task1 domain.Task
	_ = json.Unmarshal(t1RR.Body.Bytes(), &task1)

	t2RR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks", map[string]any{
		"title": "后续排队任务B", "status": "in_progress", "priority": "medium",
	})
	var task2 domain.Task
	_ = json.Unmarshal(t2RR.Body.Bytes(), &task2)

	// Runner script: if prompt does not yet contain "用户决策", emit [[NEED_DECISION]]; otherwise succeed and echo the decision!
	decisionScript := filepath.Join(t.TempDir(), "ask_then_finish.sh")
	scriptBody := `#!/bin/sh
if grep -q "人工已确认的决策" "$1" && grep -q "选择方案A" "$1"; then
  echo "已收到用户决策：选择方案A，继续完成后续处理。"
  exit 0
fi
cat <<'EOF'
分析完成，但存在接口兼容策略分歧：
[[NEED_DECISION]]
question: 是否需要保留旧版 v1 接口兼容层？
options:
- 选择方案A：保留 v1 兼容层并标记 deprecated
- 选择方案B：直接移除旧版 v1 接口
[[/NEED_DECISION]]
EOF
`
	if err := os.WriteFile(decisionScript, []byte(scriptBody), 0o755); err != nil {
		t.Fatalf("write script failed: %v", err)
	}

	askRunnerRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents", map[string]any{
		"name":             "Decision-Test-Runner",
		"driver":           "generic_cli",
		"execution_mode":   "local_runner",
		"command_template": decisionScript + " {prompt_file}",
	})
	if askRunnerRR.Code != http.StatusCreated {
		t.Fatalf("create ask runner failed: %d %s", askRunnerRR.Code, askRunnerRR.Body.String())
	}
	var askRunner domain.AgentRunner
	_ = json.Unmarshal(askRunnerRR.Body.Bytes(), &askRunner)

	// Plain OK runner for Task B
	okRunnerRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents", map[string]any{
		"name":             "Plain-OK-Runner",
		"driver":           "generic_cli",
		"execution_mode":   "local_runner",
		"command_template": `sh -c 'echo task-b-completed'`,
	})
	var okRunner domain.AgentRunner
	_ = json.Unmarshal(okRunnerRR.Body.Bytes(), &okRunner)

	// 2-step custom workflow template
	tplRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/templates", map[string]any{
		"id":                  "hil_two_step",
		"name":                "双步人工协同流程",
		"workspace_mode":      "readonly",
		"step_execution_mode": "per_step",
		"steps": []map[string]any{
			{"id": "s1", "name": "方案调研与确认", "kind": "agent_prompt", "prompt": "分析方案并在不确定时向用户提问", "enabled": true},
			{"id": "s2", "name": "收尾校验", "kind": "shell_cmd", "commands": []string{"echo step2-done"}, "enabled": true},
		},
	})
	if tplRR.Code != http.StatusCreated {
		t.Fatalf("create hil_two_step failed: %d %s", tplRR.Code, tplRR.Body.String())
	}

	// 1. Run Task A during quiet hours -> MUST pause as waiting_input + deferred decision + 0 outbox messages
	run1EnqRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":     task1.ID,
		"template_id": "hil_two_step",
		"runner_id":   askRunner.ID,
		"goal":        "评估接口兼容策略",
	})
	var run1Enq domain.AutoRunDetail
	_ = json.Unmarshal(run1EnqRR.Body.Bytes(), &run1Enq)

	run1StartRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+run1Enq.Run.ID+"/start?sync=1", nil)
	if run1StartRR.Code != http.StatusOK {
		t.Fatalf("start run1 failed: %d %s", run1StartRR.Code, run1StartRR.Body.String())
	}
	var run1Paused domain.AutoRunDetail
	_ = json.Unmarshal(run1StartRR.Body.Bytes(), &run1Paused)
	if run1Paused.Run.Status != "waiting_input" {
		t.Fatalf("expected run1 waiting_input, got %s (%s)", run1Paused.Run.Status, run1Paused.Run.ErrorMsg)
	}
	if len(run1Paused.Decisions) != 1 {
		t.Fatalf("expected 1 decision on run1, got %d", len(run1Paused.Decisions))
	}
	dec := run1Paused.Decisions[0]
	if dec.ShortCode != "D1" || dec.Status != "deferred" {
		t.Fatalf("expected deferred D1 during quiet hours, got code=%s status=%s", dec.ShortCode, dec.Status)
	}
	if !strings.Contains(dec.Question, "v1") || len(dec.Options) != 2 {
		t.Fatalf("unexpected parsed decision question/options: %+v", dec)
	}
	outboxBefore, _ := svc.ListOutboxMessages(ctx, "", 20)
	if len(outboxBefore) != 0 {
		t.Fatalf("expected 0 outbox messages during quiet hours, got %d", len(outboxBefore))
	}

	// 2. Verify concurrency slot (max_concurrent=1) is freed while run1 is waiting_input -> Task B executes immediately!
	run2EnqRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":     task2.ID,
		"template_id": "design",
		"runner_id":   okRunner.ID,
		"goal":        "执行后续排队任务B",
	})
	var run2Enq domain.AutoRunDetail
	_ = json.Unmarshal(run2EnqRR.Body.Bytes(), &run2Enq)
	run2StartRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+run2Enq.Run.ID+"/start?sync=1", nil)
	if run2StartRR.Code != http.StatusOK {
		t.Fatalf("expected run2 to execute while run1 is waiting_input, got %d %s", run2StartRR.Code, run2StartRR.Body.String())
	}
	var run2Res domain.AutoRunDetail
	_ = json.Unmarshal(run2StartRR.Body.Bytes(), &run2Res)
	if run2Res.Run.Status != "succeeded" {
		t.Fatalf("expected run2 succeeded, got %s", run2Res.Run.Status)
	}

	// 3. Configure real window 09:30-00:30 + digest 09:30 and test FlushDeferredDecisions at 08:00 vs 09:35
	_ = doAuthedJSON(t, srv, token, http.MethodPut, "/api/v1/config/components/auto_runner", map[string]any{
		"runner": map[string]any{
			"enabled":         true,
			"max_concurrent":  1,
			"notify_bot_role": "report",
			"ask_window":      "09:30-00:30",
			"ask_digest_time": "09:30",
		},
	})
	at0800 := time.Date(2026, 12, 2, 8, 0, 0, 0, time.Local)
	flushedEarly, err := svc.FlushDeferredDecisions(ctx, at0800, false)
	if err != nil || flushedEarly != 0 {
		t.Fatalf("expected 0 flushed at 08:00, got %d err=%v", flushedEarly, err)
	}
	at0935 := time.Date(2026, 12, 2, 9, 35, 0, 0, time.Local)
	flushedMorning, err := svc.FlushDeferredDecisions(ctx, at0935, false)
	if err != nil || flushedMorning != 1 {
		t.Fatalf("expected 1 flushed at 09:35, got %d err=%v", flushedMorning, err)
	}
	outboxAfter, _ := svc.ListOutboxMessages(ctx, "", 20)
	foundDigest := false
	for _, m := range outboxAfter {
		if strings.Contains(m.Title, "待决策问题汇总") && strings.Contains(m.ContentMD, "D1") && strings.Contains(m.ContentMD, "v1") {
			foundDigest = true
		}
	}
	if !foundDigest {
		t.Fatalf("expected consolidated morning digest outbox message, got %+v", outboxAfter)
	}

	// 4. Bot inbound /decisions lists D1, then /decide D1 选择方案A resumes run1 to succeeded!
	listRes, err := svc.HandleBotInbound(ctx, botInst.ID, "user-001", "/decisions")
	if err != nil || !strings.Contains(listRes.ReplyMD, "D1") {
		t.Fatalf("expected /decisions to list D1, got reply=%q err=%v", listRes.ReplyMD, err)
	}

	decideRes, err := svc.HandleBotInbound(ctx, botInst.ID, "user-001", "/decide D1 选择方案A")
	if err != nil || !strings.Contains(decideRes.ReplyMD, "D1") || !strings.Contains(decideRes.ReplyMD, "续跑") {
		t.Fatalf("expected /decide D1 reply confirming resume, got reply=%q err=%v", decideRes.ReplyMD, err)
	}

	// Poll briefly for background local_runner resume completion
	var finalRun1 domain.AutoRunDetail
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rr := doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/runner/runs/"+run1Enq.Run.ID, nil)
		_ = json.Unmarshal(rr.Body.Bytes(), &finalRun1)
		if finalRun1.Run.Status == "succeeded" || finalRun1.Run.Status == "failed" {
			break
		}
		time.Sleep(80 * time.Millisecond)
	}
	if finalRun1.Run.Status != "succeeded" {
		t.Fatalf("expected resumed run1 to succeed, got status=%s err=%s", finalRun1.Run.Status, finalRun1.Run.ErrorMsg)
	}
	if len(finalRun1.Stages) != 2 || finalRun1.Stages[0].Status != "passed" || finalRun1.Stages[1].Status != "passed" {
		t.Fatalf("expected both steps passed after resume, got %+v", finalRun1.Stages)
	}
	if !strings.Contains(finalRun1.Run.OutputMD, "选择方案A") {
		t.Fatalf("expected resumed output to reflect user decision, got %q", finalRun1.Run.OutputMD)
	}

	// 5. Immediate ask window (empty = all day) + HTTP cancel decision
	_ = doAuthedJSON(t, srv, token, http.MethodPut, "/api/v1/config/components/auto_runner", map[string]any{
		"runner": map[string]any{
			"enabled":         true,
			"max_concurrent":  1,
			"notify_bot_role": "report",
			"ask_window":      "",
			"ask_digest_time": "09:30",
		},
	})
	run3EnqRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":     task1.ID,
		"template_id": "hil_two_step",
		"runner_id":   askRunner.ID,
		"goal":        "即时提问验证",
	})
	var run3Enq domain.AutoRunDetail
	_ = json.Unmarshal(run3EnqRR.Body.Bytes(), &run3Enq)
	run3StartRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+run3Enq.Run.ID+"/start?sync=1", nil)
	var run3Paused domain.AutoRunDetail
	_ = json.Unmarshal(run3StartRR.Body.Bytes(), &run3Paused)
	if len(run3Paused.Decisions) != 1 || run3Paused.Decisions[0].Status != "notified" || run3Paused.Decisions[0].ShortCode != "D2" {
		t.Fatalf("expected immediate notified D2, got %+v", run3Paused.Decisions)
	}
	// Cancel via HTTP API
	cancelRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/decisions/D2/answer", map[string]any{
		"answer": "暂不需要执行",
		"cancel": true,
	})
	if cancelRR.Code != http.StatusOK {
		t.Fatalf("cancel decision via HTTP failed: %d %s", cancelRR.Code, cancelRR.Body.String())
	}
	var cancelResp struct {
		Decision domain.AutoRunDecision `json:"decision"`
		Run      domain.AutoRunDetail   `json:"run"`
	}
	_ = json.Unmarshal(cancelRR.Body.Bytes(), &cancelResp)
	if cancelResp.Decision.Status != "canceled" || cancelResp.Run.Run.Status != "canceled" {
		t.Fatalf("expected canceled decision & run, got dec=%s run=%s", cancelResp.Decision.Status, cancelResp.Run.Run.Status)
	}
}

func TestPhase45PerTaskAdHocFlowAndTemplateOverride(t *testing.T) {
	srv, _, token := setupAuthedPhase3Server(t)

	taskRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks", map[string]any{
		"title": "按次自定义流程验证任务", "status": "in_progress", "priority": "medium",
	})
	var task domain.Task
	_ = json.Unmarshal(taskRR.Body.Bytes(), &task)

	runnerRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents", map[string]any{
		"name":             "AdHoc-Test-Runner",
		"driver":           "generic_cli",
		"execution_mode":   "local_runner",
		"command_template": `sh -c 'echo adhoc-step-ok'`,
	})
	var ag domain.AgentRunner
	_ = json.Unmarshal(runnerRR.Body.Bytes(), &ag)

	// 1. Submit with NO public template (template_id="") and inline custom steps
	enqRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":     task.ID,
		"template_id": "",
		"runner_id":   ag.ID,
		"contract": map[string]any{
			"goal":                "不依赖公共模板直接执行自定义步骤",
			"workspace_mode":      "readonly",
			"step_execution_mode": "per_step",
			"steps": []map[string]any{
				{"id": "a1", "name": "检查状态", "kind": "shell_cmd", "commands": []string{"echo check-ok"}, "enabled": true},
				{"id": "a2", "name": "AI 归纳总结", "kind": "agent_prompt", "prompt": "归纳检查结果", "enabled": true},
			},
		},
	})
	if enqRR.Code != http.StatusCreated {
		t.Fatalf("enqueue ad-hoc run failed: %d %s", enqRR.Code, enqRR.Body.String())
	}
	var enq domain.AutoRunDetail
	_ = json.Unmarshal(enqRR.Body.Bytes(), &enq)
	if enq.Run.TemplateID != "custom" {
		t.Fatalf("expected template_id=custom for template-less inline flow, got %q", enq.Run.TemplateID)
	}
	if len(enq.Stages) != 2 || enq.Stages[0].Stage != "1. 检查状态" {
		t.Fatalf("expected 2 inline custom stages, got %+v", enq.Stages)
	}

	startRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+enq.Run.ID+"/start?sync=1", nil)
	if startRR.Code != http.StatusOK {
		t.Fatalf("execute ad-hoc run failed: %d %s", startRR.Code, startRR.Body.String())
	}
	var res domain.AutoRunDetail
	_ = json.Unmarshal(startRR.Body.Bytes(), &res)
	if res.Run.Status != "succeeded" || len(res.Stages) != 2 || res.Stages[0].Status != "passed" || res.Stages[1].Status != "passed" {
		t.Fatalf("expected ad-hoc run succeeded with 2 passed stages, got status=%s err=%s stages=%+v", res.Run.Status, res.Run.ErrorMsg, res.Stages)
	}

	// 2. Load public template "feature" but override with custom readonly steps for THIS run only
	overrideRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":     task.ID,
		"template_id": "feature",
		"runner_id":   ag.ID,
		"contract": map[string]any{
			"goal":                "基于 feature 模板临时覆写单步流程",
			"workspace_mode":      "readonly",
			"step_execution_mode": "single_session",
			"steps": []map[string]any{
				{"id": "o1", "name": "临时覆写步骤", "kind": "agent_prompt", "prompt": "执行临时分析", "enabled": true},
			},
		},
	})
	if overrideRR.Code != http.StatusCreated {
		t.Fatalf("enqueue overridden run failed: %d %s", overrideRR.Code, overrideRR.Body.String())
	}
	var ovEnq domain.AutoRunDetail
	_ = json.Unmarshal(overrideRR.Body.Bytes(), &ovEnq)
	ovStartRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+ovEnq.Run.ID+"/start?sync=1", nil)
	var ovRes domain.AutoRunDetail
	_ = json.Unmarshal(ovStartRR.Body.Bytes(), &ovRes)
	if ovRes.Run.Status != "succeeded" || len(ovRes.Stages) != 1 || ovRes.Stages[0].Status != "passed" {
		t.Fatalf("expected overridden run succeeded with 1 single_session stage, got status=%s stages=%+v", ovRes.Run.Status, ovRes.Stages)
	}

	// Verify public "feature" template remained untouched (still worktree mode, no steps)
	tplsRR := doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/runner/templates", nil)
	var tplList struct {
		Templates []domain.WorkflowTemplate `json:"templates"`
	}
	_ = json.Unmarshal(tplsRR.Body.Bytes(), &tplList)
	for _, tpl := range tplList.Templates {
		if tpl.ID == "feature" {
			if tpl.WorkspaceMode != "worktree" || len(tpl.Steps) != 0 {
				t.Fatalf("public feature template was mutated unexpectedly: %+v", tpl)
			}
		}
	}

	// 3. Cancel a queued run, edit it in-place via PATCH -> clears error_msg & stages, resets to queued, then executes cleanly
	cancelTargetRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":     task.ID,
		"template_id": "",
		"runner_id":   ag.ID,
		"contract": map[string]any{
			"goal":                "初始错误配置",
			"workspace_mode":      "readonly",
			"step_execution_mode": "single_session",
			"steps": []map[string]any{
				{"id": "c1", "name": "旧步骤", "kind": "agent_prompt", "prompt": "旧内容", "enabled": true},
			},
		},
	})
	var cancelTarget domain.AutoRunDetail
	_ = json.Unmarshal(cancelTargetRR.Body.Bytes(), &cancelTarget)
	_ = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+cancelTarget.Run.ID+"/cancel", nil)

	patchRR := doAuthedJSON(t, srv, token, http.MethodPatch, "/api/v1/runner/runs/"+cancelTarget.Run.ID, map[string]any{
		"task_id":     task.ID,
		"template_id": "",
		"runner_id":   ag.ID,
		"contract": map[string]any{
			"goal":                "编辑后的正确目标",
			"workspace_mode":      "readonly",
			"step_execution_mode": "per_step",
			"steps": []map[string]any{
				{"id": "n1", "name": "新步骤一", "kind": "shell_cmd", "commands": []string{"echo edited-ok"}, "enabled": true},
				{"id": "n2", "name": "新步骤二", "kind": "agent_prompt", "prompt": "总结结果", "enabled": true},
			},
		},
	})
	if patchRR.Code != http.StatusOK {
		t.Fatalf("PATCH canceled run failed: %d %s", patchRR.Code, patchRR.Body.String())
	}
	var patched domain.AutoRunDetail
	_ = json.Unmarshal(patchRR.Body.Bytes(), &patched)
	if patched.Run.Status != "queued" || patched.Run.ErrorMsg != "" || patched.Run.Contract.Goal != "编辑后的正确目标" {
		t.Fatalf("expected patched run reset to queued with cleared error, got status=%q err=%q goal=%q",
			patched.Run.Status, patched.Run.ErrorMsg, patched.Run.Contract.Goal)
	}
	if len(patched.Stages) != 2 || patched.Stages[0].Stage != "1. 新步骤一" || patched.Stages[1].Stage != "2. 新步骤二" {
		t.Fatalf("expected rebuilt stages after PATCH, got %+v", patched.Stages)
	}
	reStartRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+patched.Run.ID+"/start?sync=1", nil)
	var reStart domain.AutoRunDetail
	_ = json.Unmarshal(reStartRR.Body.Bytes(), &reStart)
	if reStart.Run.Status != "succeeded" || len(reStart.Stages) != 2 || reStart.Stages[0].Status != "passed" || reStart.Stages[1].Status != "passed" {
		t.Fatalf("expected edited run to execute cleanly to succeeded, got status=%s stages=%+v", reStart.Run.Status, reStart.Stages)
	}
}

func TestPhase45MountedIssueDetailAndStagedAttachments(t *testing.T) {
	srv, _, token := setupAuthedPhase3Server(t)

	// Mock generic Jira issue tracker serving issue detail + downloadable attachment
	var jiraBaseURL string
	jiraMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/api/2/myself":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "deva", "displayName": "DevA"})
		case "/rest/api/2/issue/PROJ-99":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"key": "PROJ-99",
				"fields": map[string]any{
					"summary":     "接口在空参数时返回 500",
					"description": "复现步骤：提交空字段后后端空指针 panic",
					"status":      map[string]any{"name": "待解决"},
					"priority":    map[string]any{"name": "High"},
					"assignee":    map[string]any{"displayName": "DevA"},
					"reporter":    map[string]any{"displayName": "QAB"},
					"comment": map[string]any{
						"comments": []map[string]any{
							{"author": map[string]any{"displayName": "QAB"}, "body": "已补充复现堆栈日志", "created": "2026-12-01T10:00:00+08:00"},
						},
					},
					"attachment": []map[string]any{
						{
							"id":       "att-1",
							"filename": "stacktrace.log",
							"mimeType": "text/plain",
							"size":     36,
							"content":  jiraBaseURL + "/secure/attachment/att-1/stacktrace.log",
						},
					},
				},
			})
		case "/secure/attachment/att-1/stacktrace.log":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("panic: nil pointer dereference at handler.go:42"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer jiraMock.Close()
	jiraBaseURL = jiraMock.URL

	connRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/integrations/connections", map[string]any{
		"name":      "Mock-Jira",
		"kind":      "issue_tracker",
		"driver":    "jira",
		"base_url":  jiraMock.URL,
		"auth_type": "pat",
		"secret":    "mock-token",
		"enabled":   true,
	})
	if connRR.Code != http.StatusCreated {
		t.Fatalf("create mock jira conn failed: %d %s", connRR.Code, connRR.Body.String())
	}

	// Verify GET /api/v1/integrations/issues/detail parses full browse URL
	detRR := doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/integrations/issues/detail?key="+jiraMock.URL+"/browse/PROJ-99", nil)
	if detRR.Code != http.StatusOK {
		t.Fatalf("get issue detail failed: %d %s", detRR.Code, detRR.Body.String())
	}
	if !strings.Contains(detRR.Body.String(), "空指针 panic") || !strings.Contains(detRR.Body.String(), "stacktrace.log") {
		t.Fatalf("unexpected issue detail body: %s", detRR.Body.String())
	}

	// Create task & runner that echoes the assembled prompt file so we can assert full context assembly + staged attachment
	taskRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks", map[string]any{
		"title": "上下文挂载验证任务", "status": "in_progress", "priority": "high",
	})
	var task domain.Task
	_ = json.Unmarshal(taskRR.Body.Bytes(), &task)

	promptCheckScript := filepath.Join(t.TempDir(), "check_ctx.sh")
	script := `#!/bin/sh
cat "$1"
`
	if err := os.WriteFile(promptCheckScript, []byte(script), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	rRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents", map[string]any{
		"name":             "Echo-Context-Runner",
		"driver":           "generic_cli",
		"execution_mode":   "local_runner",
		"command_template": promptCheckScript + " {prompt_file}",
	})
	var ag domain.AgentRunner
	_ = json.Unmarshal(rRR.Body.Bytes(), &ag)

	runRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":     task.ID,
		"template_id": "",
		"runner_id":   ag.ID,
		"contract": map[string]any{
			"goal":                "修复 PROJ-99 空指针异常",
			"description":         "补充背景：注意同时兼容旧版客户端空载荷请求。",
			"workspace_mode":      "readonly",
			"step_execution_mode": "per_step",
			"issue_refs": []map[string]any{
				{"key": "PROJ-99"},
			},
			"steps": []map[string]any{
				{"id": "s1", "name": "读取上下文并分析", "kind": "agent_prompt", "prompt": "确认已收到完整上下文", "enabled": true},
			},
		},
	})
	if runRR.Code != http.StatusCreated {
		t.Fatalf("enqueue run failed: %d %s", runRR.Code, runRR.Body.String())
	}
	var enq domain.AutoRunDetail
	_ = json.Unmarshal(runRR.Body.Bytes(), &enq)

	execRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+enq.Run.ID+"/start?sync=1", nil)
	if execRR.Code != http.StatusOK {
		t.Fatalf("execute run failed: %d %s", execRR.Code, execRR.Body.String())
	}
	var res domain.AutoRunDetail
	_ = json.Unmarshal(execRR.Body.Bytes(), &res)
	if res.Run.Status != "succeeded" {
		t.Fatalf("expected succeeded, got %s (%s)", res.Run.Status, res.Run.ErrorMsg)
	}
	for _, want := range []string{
		"兼容旧版客户端空载荷请求",
		"复现步骤：提交空字段后后端空指针 panic",
		"已补充复现堆栈日志",
		"stacktrace.log",
		"nil pointer dereference at handler.go:42",
	} {
		if !strings.Contains(res.Run.OutputMD, want) {
			t.Fatalf("expected assembled prompt to contain %q, got:\n%s", want, res.Run.OutputMD)
		}
	}
}

func TestPhase45MultiRepoCoordinatedWorkspace(t *testing.T) {
	srv, _, token := setupAuthedPhase3Server(t)

	initRepo := func(name, file, content string) string {
		dir := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", name, err)
		}
		run := func(args ...string) {
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
			}
		}
		run("init")
		run("config", "user.email", "test@lagrangian.dev")
		run("config", "user.name", "Lagrangian Test")
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", file, err)
		}
		run("add", ".")
		run("commit", "-m", "init "+name)
		return dir
	}

	backendRepo := initRepo("backend-svc", "api.txt", "v1\n")
	frontendRepo := initRepo("frontend-ui", "view.txt", "v1\n")

	taskRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks", map[string]any{
		"title": "跨前后端两仓联动修复", "status": "in_progress", "priority": "high",
	})
	var task domain.Task
	_ = json.Unmarshal(taskRR.Body.Bytes(), &task)

	// Mock agent edits BOTH repos inside the single joint {worktree} directory
	agentScript := filepath.Join(t.TempDir(), "multi_repo_agent.sh")
	scriptBody := `#!/bin/sh
set -e
if [ ! -d "./backend-svc" ] || [ ! -d "./frontend-ui" ]; then
  echo "missing expected repo subdirs in $(pwd)" >&2
  exit 1
fi
printf "v2-backend-fix\n" >> ./backend-svc/api.txt
printf "v2-frontend-fix\n" >> ./frontend-ui/view.txt
echo "cross-repo edit completed"
`
	if err := os.WriteFile(agentScript, []byte(scriptBody), 0o755); err != nil {
		t.Fatalf("write agent script: %v", err)
	}

	rRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents", map[string]any{
		"name":             "MultiRepo-Mock-Runner",
		"driver":           "generic_cli",
		"execution_mode":   "local_runner",
		"command_template": agentScript,
	})
	var ag domain.AgentRunner
	_ = json.Unmarshal(rRR.Body.Bytes(), &ag)

	enqRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":     task.ID,
		"template_id": "bugfix",
		"runner_id":   ag.ID,
		"contract": map[string]any{
			"goal":           "跨仓同步升级接口与界面",
			"workspace_mode": "worktree",
			"repos": []map[string]any{
				{"repo_name": "backend-svc", "repo_path": backendRepo},
				{"repo_name": "frontend-ui", "repo_path": frontendRepo},
			},
			"stages": []string{"context_gather", "plan_contract", "execute", "scope_guard", "deliver"},
		},
	})
	if enqRR.Code != http.StatusCreated {
		t.Fatalf("enqueue multi-repo run failed: %d %s", enqRR.Code, enqRR.Body.String())
	}
	var enq domain.AutoRunDetail
	_ = json.Unmarshal(enqRR.Body.Bytes(), &enq)

	execRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+enq.Run.ID+"/start?sync=1", nil)
	if execRR.Code != http.StatusOK {
		t.Fatalf("execute multi-repo run failed: %d %s", execRR.Code, execRR.Body.String())
	}
	var res domain.AutoRunDetail
	_ = json.Unmarshal(execRR.Body.Bytes(), &res)
	if res.Run.Status != "succeeded" {
		t.Fatalf("expected multi-repo run succeeded, got status=%s err=%s", res.Run.Status, res.Run.ErrorMsg)
	}
	if len(res.Run.Contract.Repos) != 2 {
		t.Fatalf("expected 2 repo results persisted, got %+v", res.Run.Contract.Repos)
	}
	for _, rt := range res.Run.Contract.Repos {
		if rt.CommitSHA == "" || rt.WorkBranch == "" || rt.WorktreePath == "" {
			t.Fatalf("expected commit/branch/worktree recorded for repo %s, got %+v", rt.RepoName, rt)
		}
	}

	// Verify neither original main repo was mutated
	for _, dir := range []string{backendRepo, frontendRepo} {
		out, err := exec.Command("git", "-C", dir, "status", "--porcelain").CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "" {
			t.Fatalf("expected original repo %s untouched, got err=%v status=%q", dir, err, string(out))
		}
	}

	// Verify task detail received 2 CommitLinks (one per repo)
	tdRR := doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/tasks/"+task.ID, nil)
	var td domain.TaskDetail
	_ = json.Unmarshal(tdRR.Body.Bytes(), &td)
	if len(td.Commits) != 2 {
		t.Fatalf("expected 2 commit links for 2 repos, got %d: %+v", len(td.Commits), td.Commits)
	}

	// Verify worktree cleanup removes both sub-worktrees and joint parent dir
	cleanRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+res.Run.ID+"/cleanup-worktree", nil)
	if cleanRR.Code != http.StatusOK {
		t.Fatalf("cleanup multi-repo worktree failed: %d %s", cleanRR.Code, cleanRR.Body.String())
	}
	if _, err := os.Stat(res.Run.WorktreePath); !os.IsNotExist(err) {
		t.Fatalf("expected joint worktree dir %s removed after cleanup", res.Run.WorktreePath)
	}
}

func TestPhase45WorkflowGraphParallelBranchAndLoop(t *testing.T) {
	srv, _, token := setupAuthedPhase3Server(t)

	taskRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks", map[string]any{
		"title": "有向图工作流验证任务", "status": "in_progress", "priority": "high",
	})
	var task domain.Task
	_ = json.Unmarshal(taskRR.Body.Bytes(), &task)

	// Echo runner for single_session SOP verification
	echoScript := filepath.Join(t.TempDir(), "echo_prompt.sh")
	if err := os.WriteFile(echoScript, []byte("#!/bin/sh\ncat \"$1\"\n"), 0o755); err != nil {
		t.Fatalf("write echo script: %v", err)
	}
	rRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents", map[string]any{
		"name":             "Graph-Echo-Runner",
		"driver":           "generic_cli",
		"execution_mode":   "local_runner",
		"command_template": echoScript + " {prompt_file}",
	})
	var ag domain.AgentRunner
	_ = json.Unmarshal(rRR.Body.Bytes(), &ag)

	// 1. Parallel Fan-Out & Asymmetric Join (start -> branchA & branchB -> join)
	markerDir := t.TempDir()
	markerA := filepath.Join(markerDir, "a.done")
	markerB := filepath.Join(markerDir, "b.done")
	joinCount := filepath.Join(markerDir, "join.count")

	parRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":     task.ID,
		"template_id": "",
		"runner_id":   ag.ID,
		"contract": map[string]any{
			"goal":                "并行分叉与汇合测试",
			"workspace_mode":      "readonly",
			"step_execution_mode": "per_step",
			"steps": []map[string]any{
				{"id": "s1", "name": "初始化", "kind": "shell_cmd", "commands": []string{"echo init"}, "enabled": true},
				{"id": "s2a", "name": "分支A", "kind": "shell_cmd", "commands": []string{"sleep 0.05 && echo ok > " + markerA}, "enabled": true},
				{"id": "s2b", "name": "分支B", "kind": "shell_cmd", "commands": []string{"sleep 0.05 && echo ok > " + markerB}, "enabled": true},
				{"id": "s3", "name": "汇合校验", "kind": "shell_cmd", "commands": []string{
					fmt.Sprintf("test -f %s && test -f %s && echo x >> %s", markerA, markerB, joinCount),
				}, "enabled": true},
			},
			"edges": []map[string]any{
				{"id": "e1", "from": "s1", "to": "s2a", "kind": "always"},
				{"id": "e2", "from": "s1", "to": "s2b", "kind": "always"},
				{"id": "e3", "from": "s2a", "to": "s3", "kind": "always"},
				{"id": "e4", "from": "s2b", "to": "s3", "kind": "always"},
			},
		},
	})
	if parRR.Code != http.StatusCreated {
		t.Fatalf("enqueue parallel run failed: %d %s", parRR.Code, parRR.Body.String())
	}
	var parEnq domain.AutoRunDetail
	_ = json.Unmarshal(parRR.Body.Bytes(), &parEnq)

	parExecRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+parEnq.Run.ID+"/start?sync=1", nil)
	var parRes domain.AutoRunDetail
	_ = json.Unmarshal(parExecRR.Body.Bytes(), &parRes)
	if parRes.Run.Status != "succeeded" {
		t.Fatalf("parallel run failed: status=%s err=%s", parRes.Run.Status, parRes.Run.ErrorMsg)
	}
	jcBytes, err := os.ReadFile(joinCount)
	if err != nil || len(strings.Fields(string(jcBytes))) != 1 {
		t.Fatalf("expected join node to run exactly once after both branches, got err=%v content=%q", err, string(jcBytes))
	}

	// 2. Multi-step loop with conditional exit (fix -> verify; fail loops back to fix; pass goes to finish)
	counterFile := filepath.Join(t.TempDir(), "tries.txt")
	loopRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":     task.ID,
		"template_id": "",
		"runner_id":   ag.ID,
		"contract": map[string]any{
			"goal":                "跨两步循环直到验证通过",
			"workspace_mode":      "readonly",
			"step_execution_mode": "per_step",
			"steps": []map[string]any{
				{"id": "fix", "name": "修复问题", "kind": "shell_cmd", "commands": []string{"echo 1 >> " + counterFile}, "enabled": true},
				{"id": "verify", "name": "运行测试", "kind": "shell_cmd", "commands": []string{
					fmt.Sprintf("test $(wc -l < %s) -ge 2", counterFile),
				}, "enabled": true},
				{"id": "finish", "name": "测试通过收尾", "kind": "shell_cmd", "commands": []string{"echo all-passed"}, "enabled": true},
			},
			"edges": []map[string]any{
				{"id": "e-fv", "from": "fix", "to": "verify", "kind": "always"},
				{"id": "e-loop", "from": "verify", "to": "fix", "kind": "on_failure", "is_loop": true, "max_iterations": 3, "on_limit": "fail"},
				{"id": "e-pass", "from": "verify", "to": "finish", "kind": "on_success"},
			},
		},
	})
	var loopEnq domain.AutoRunDetail
	_ = json.Unmarshal(loopRR.Body.Bytes(), &loopEnq)
	loopExecRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+loopEnq.Run.ID+"/start?sync=1", nil)
	var loopRes domain.AutoRunDetail
	_ = json.Unmarshal(loopExecRR.Body.Bytes(), &loopRes)
	if loopRes.Run.Status != "succeeded" {
		t.Fatalf("expected loop run succeeded on round 2, got status=%s err=%s", loopRes.Run.Status, loopRes.Run.ErrorMsg)
	}
	cntBytes, _ := os.ReadFile(counterFile)
	if len(strings.Fields(string(cntBytes))) != 2 {
		t.Fatalf("expected fix step executed exactly 2 times via loop, got %q", string(cntBytes))
	}

	// 3. Loop limit exceeded -> pauses as waiting_input (ask_human) -> user answers exit -> resumes to finish
	limitRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":     task.ID,
		"template_id": "",
		"runner_id":   ag.ID,
		"contract": map[string]any{
			"goal":                "循环超限挂起人工决策",
			"workspace_mode":      "readonly",
			"step_execution_mode": "per_step",
			"steps": []map[string]any{
				{"id": "l1", "name": "尝试修复", "kind": "shell_cmd", "commands": []string{"echo attempt"}, "enabled": true},
				{"id": "l2", "name": "持续失败校验", "kind": "shell_cmd", "commands": []string{"exit 1"}, "enabled": true},
				{"id": "l3", "name": "收尾汇报", "kind": "shell_cmd", "commands": []string{"echo final-done"}, "enabled": true},
			},
			"edges": []map[string]any{
				{"id": "el1", "from": "l1", "to": "l2", "kind": "always"},
				{"id": "el-loop", "from": "l2", "to": "l1", "kind": "on_failure", "is_loop": true, "max_iterations": 1, "on_limit": "ask_human"},
				{"id": "el-ok", "from": "l2", "to": "l3", "kind": "on_success"},
			},
		},
	})
	var limitEnq domain.AutoRunDetail
	_ = json.Unmarshal(limitRR.Body.Bytes(), &limitEnq)
	limitExecRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+limitEnq.Run.ID+"/start?sync=1", nil)
	var limitRes domain.AutoRunDetail
	_ = json.Unmarshal(limitExecRR.Body.Bytes(), &limitRes)
	if limitRes.Run.Status != "waiting_input" || len(limitRes.Decisions) == 0 {
		t.Fatalf("expected waiting_input on loop limit, got status=%s decisions=%+v", limitRes.Run.Status, limitRes.Decisions)
	}
	if !strings.Contains(limitRes.Decisions[0].Question, "达到最大轮次上限") {
		t.Fatalf("unexpected loop limit decision question: %s", limitRes.Decisions[0].Question)
	}

	// Answer decision to exit loop and proceed to l3
	ansRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/decisions/"+limitRes.Decisions[0].ID+"/answer", map[string]any{
		"answer": "跳出循环，直接进入「收尾汇报」",
	})
	if ansRR.Code != http.StatusOK {
		t.Fatalf("answer loop limit decision failed: %d %s", ansRR.Code, ansRR.Body.String())
	}
	// Poll briefly for background local resume to finish
	var resumed domain.AutoRunDetail
	for i := 0; i < 30; i++ {
		getRR := doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/runner/runs/"+limitRes.Run.ID, nil)
		_ = json.Unmarshal(getRR.Body.Bytes(), &resumed)
		if resumed.Run.Status == "succeeded" || resumed.Run.Status == "failed" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if resumed.Run.Status != "succeeded" {
		t.Fatalf("expected resumed run to finish succeeded after exiting loop, got status=%s err=%s", resumed.Run.Status, resumed.Run.ErrorMsg)
	}

	// 4. single_session mode compiles full graph topology (parallel + loop) into structured SOP prompt
	ssRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":     task.ID,
		"template_id": "",
		"runner_id":   ag.ID,
		"contract": map[string]any{
			"goal":                "单次会话图编译测试",
			"workspace_mode":      "readonly",
			"step_execution_mode": "single_session",
			"steps": []map[string]any{
				{"id": "a", "name": "分析需求", "kind": "agent_prompt", "prompt": "分析需求", "enabled": true},
				{"id": "b1", "name": "修改后端", "kind": "agent_prompt", "prompt": "修改后端", "enabled": true},
				{"id": "b2", "name": "修改前端", "kind": "agent_prompt", "prompt": "修改前端", "enabled": true},
				{"id": "c", "name": "联调验证", "kind": "agent_prompt", "prompt": "联调验证", "enabled": true},
			},
			"edges": []map[string]any{
				{"id": "sa1", "from": "a", "to": "b1", "kind": "always"},
				{"id": "sa2", "from": "a", "to": "b2", "kind": "always"},
				{"id": "sb1", "from": "b1", "to": "c", "kind": "always"},
				{"id": "sb2", "from": "b2", "to": "c", "kind": "always"},
				{"id": "sloop", "from": "c", "to": "b1", "kind": "on_failure", "label": "联调未通过", "is_loop": true, "max_iterations": 3, "on_limit": "ask_human"},
			},
		},
	})
	var ssEnq domain.AutoRunDetail
	_ = json.Unmarshal(ssRR.Body.Bytes(), &ssEnq)
	ssExecRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+ssEnq.Run.ID+"/start?sync=1", nil)
	var ssRes domain.AutoRunDetail
	_ = json.Unmarshal(ssExecRR.Body.Bytes(), &ssRes)
	if ssRes.Run.Status != "succeeded" {
		t.Fatalf("single_session graph run failed: %s %s", ssRes.Run.Status, ssRes.Run.ErrorMsg)
	}
	for _, want := range []string{"并行分叉", "汇合节点", "循环回跳", "最多循环 3 轮", "联调未通过"} {
		if !strings.Contains(ssRes.Run.OutputMD, want) {
			t.Fatalf("expected single_session SOP to include %q, got:\n%s", want, ssRes.Run.OutputMD)
		}
	}
}

func TestPhase45CompletionImmediateNotifySemanticSuspendAndWindowWakeup(t *testing.T) {
	srv, svc, token := setupAuthedPhase3Server(t)

	// 1. Capture live bot deliveries via a mock webhook bot (role="inspection" only, NOT "report", to verify fallback)
	receivedCh := make(chan string, 10)
	botHook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		receivedCh <- string(raw)
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer botHook.Close()

	botRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/bots", map[string]any{
		"name":    "Notify-Fallback-Bot",
		"driver":  "wecom_webhook",
		"roles":   []string{"inspection"},
		"enabled": true,
		"secret":  botHook.URL,
	})
	if botRR.Code != http.StatusCreated {
		t.Fatalf("create bot failed: %d %s", botRR.Code, botRR.Body.String())
	}

	// Set ask_window to a future window excluding "now" (current time is in quiet hours)
	nowLocal := time.Now()
	quietStart := nowLocal.Add(2 * time.Hour).Format("15:04")
	quietEnd := nowLocal.Add(3 * time.Hour).Format("15:04")
	winStr := quietStart + "-" + quietEnd
	_ = doAuthedJSON(t, srv, token, http.MethodPatch, "/api/v1/runner/settings", map[string]any{
		"ask_window":      winStr,
		"ask_digest_time": "09:30",
	})

	taskRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks", map[string]any{
		"title": "通知与挂起续跑验证任务", "status": "in_progress", "priority": "high",
	})
	var task domain.Task
	_ = json.Unmarshal(taskRR.Body.Bytes(), &task)

	okRunnerRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents", map[string]any{
		"name":             "Fast-OK-Runner",
		"driver":           "generic_cli",
		"execution_mode":   "local_runner",
		"command_template": `sh -c 'echo done-ok'`,
	})
	var okAg domain.AgentRunner
	_ = json.Unmarshal(okRunnerRR.Body.Bytes(), &okAg)

	// Run 1: completes during quiet hours -> must push immediately via bot without waiting for ask_window
	enqRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":     task.ID,
		"template_id": "",
		"runner_id":   okAg.ID,
		"contract": map[string]any{
			"goal":                "静默期完成即发通知验证",
			"workspace_mode":      "readonly",
			"step_execution_mode": "per_step",
			"steps":               []map[string]any{{"id": "s1", "name": "执行", "kind": "agent_prompt", "prompt": "go", "enabled": true}},
		},
	})
	var enq domain.AutoRunDetail
	_ = json.Unmarshal(enqRR.Body.Bytes(), &enq)

	_ = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+enq.Run.ID+"/start?sync=1", nil)
	select {
	case msg := <-receivedCh:
		if !strings.Contains(msg, enq.Run.ID) {
			t.Fatalf("expected completion bot message to reference %s, got: %s", enq.Run.ID, msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("expected immediate completion bot push even during quiet hours")
	}

	// Edit & re-run the SAME run.ID -> must send a SECOND completion notification (not swallowed by dedupe)
	time.Sleep(10 * time.Millisecond)
	_ = doAuthedJSON(t, srv, token, http.MethodPatch, "/api/v1/runner/runs/"+enq.Run.ID, map[string]any{
		"task_id":     task.ID,
		"template_id": "",
		"runner_id":   okAg.ID,
		"contract": map[string]any{
			"goal":                "编辑重跑完成即发通知验证",
			"workspace_mode":      "readonly",
			"step_execution_mode": "per_step",
			"steps":               []map[string]any{{"id": "s1", "name": "重跑", "kind": "agent_prompt", "prompt": "go", "enabled": true}},
		},
	})
	_ = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+enq.Run.ID+"/start?sync=1", nil)
	select {
	case msg := <-receivedCh:
		if !strings.Contains(msg, enq.Run.ID) {
			t.Fatalf("expected second completion push for re-run %s, got: %s", enq.Run.ID, msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("expected second completion bot push after PATCH re-run (dedupe collision?)")
	}

	// 2. Semantic fallback suspension (no [[NEED_DECISION]] tags) + single_session ResumeTranscript injection
	semScript := filepath.Join(t.TempDir(), "semantic_ask.sh")
	semBody := `#!/bin/sh
if grep -q "已同意重置测试库" "$1"; then
  if ! grep -q "挂起前已执行的进展快照" "$1"; then
    echo "missing ResumeTranscript snapshot on single_session resume" >&2
    exit 1
  fi
  echo "已按人工确认完成测试库重置与修复"
  exit 0
fi
echo "已完成日志定位与补丁准备。当前需要人工确认是否允许重置测试环境数据库？确认后再继续后续步骤。"
`
	if err := os.WriteFile(semScript, []byte(semBody), 0o755); err != nil {
		t.Fatalf("write semantic script: %v", err)
	}
	semRunnerRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents", map[string]any{
		"name":             "Semantic-Ask-Runner",
		"driver":           "generic_cli",
		"execution_mode":   "local_runner",
		"command_template": semScript + " {prompt_file}",
	})
	var semAg domain.AgentRunner
	_ = json.Unmarshal(semRunnerRR.Body.Bytes(), &semAg)

	semEnqRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":     task.ID,
		"template_id": "",
		"runner_id":   semAg.ID,
		"contract": map[string]any{
			"goal":                "语义兜底挂起与单会话续跑验证",
			"workspace_mode":      "readonly",
			"step_execution_mode": "single_session",
			"steps":               []map[string]any{{"id": "x1", "name": "排查与修复", "kind": "agent_prompt", "prompt": "修复问题", "enabled": true}},
		},
	})
	var semEnq domain.AutoRunDetail
	_ = json.Unmarshal(semEnqRR.Body.Bytes(), &semEnq)

	semStartRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+semEnq.Run.ID+"/start?sync=1", nil)
	var semRes domain.AutoRunDetail
	_ = json.Unmarshal(semStartRR.Body.Bytes(), &semRes)
	if semRes.Run.Status != "waiting_input" || len(semRes.Decisions) != 1 {
		t.Fatalf("expected semantic fallback to suspend run as waiting_input, got status=%s decisions=%+v", semRes.Run.Status, semRes.Decisions)
	}

	// Answer decision -> should resume with ResumeTranscript & finish succeeded
	ansRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/decisions/"+semRes.Decisions[0].ID+"/answer", map[string]any{
		"answer": "已同意重置测试库，请继续",
	})
	if ansRR.Code != http.StatusOK {
		t.Fatalf("answer semantic decision failed: %d %s", ansRR.Code, ansRR.Body.String())
	}
	var semFinal domain.AutoRunDetail
	for i := 0; i < 30; i++ {
		g := doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/runner/runs/"+semRes.Run.ID, nil)
		_ = json.Unmarshal(g.Body.Bytes(), &semFinal)
		if semFinal.Run.Status == "succeeded" || semFinal.Run.Status == "failed" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if semFinal.Run.Status != "succeeded" {
		t.Fatalf("expected resumed single_session run succeeded, got status=%s err=%s", semFinal.Run.Status, semFinal.Run.ErrorMsg)
	}

	// 3. Remote worker run with time window excluding "now":
	//    blocked before human answer, IMMEDIATELY claimable after human answers waiting_input!
	remRunnerRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents", map[string]any{
		"name":             "Remote-Window-Runner",
		"driver":           "generic_cli",
		"execution_mode":   "remote_worker",
		"workstation_id":   "ws-remote-wake",
		"command_template": `sh -c 'echo ok'`,
	})
	var remAg domain.AgentRunner
	_ = json.Unmarshal(remRunnerRR.Body.Bytes(), &remAg)

	remEnqRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":         task.ID,
		"template_id":     "",
		"runner_id":       remAg.ID,
		"execution_mode":  "remote_worker",
		"workstation_id":  "ws-remote-wake",
		"schedule_mode":   "window",
		"schedule_window": winStr, // excludes "now"
		"contract": map[string]any{
			"goal":                "远端窗口任务回复即唤醒验证",
			"workspace_mode":      "readonly",
			"step_execution_mode": "single_session",
			"steps":               []map[string]any{{"id": "r1", "name": "远端步骤", "kind": "agent_prompt", "prompt": "go", "enabled": true}},
		},
	})
	var remEnq domain.AutoRunDetail
	_ = json.Unmarshal(remEnqRR.Body.Bytes(), &remEnq)

	// Before any human decision, ClaimNextRemoteRun must respect schedule_window (return nil)
	claimed0, err := svc.ClaimNextRemoteRun(context.Background(), "ws-remote-wake", remAg.ID)
	if err != nil || claimed0 != nil {
		t.Fatalf("expected out-of-window initial remote run NOT claimed, got claimed=%+v err=%v", claimed0, err)
	}

	// Simulate remote worker reporting output that triggers server-side semantic suspension
	repRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+remEnq.Run.ID+"/report", map[string]any{
		"workstation_id": "ws-remote-wake",
		"outcome": map[string]any{
			"status":        "succeeded",
			"current_stage": "1. 远端步骤",
			"output_md":     "已定位配置冲突，需要人工确认是否覆盖远端配置？确认后再继续执行。",
		},
	})
	var repRes domain.AutoRunDetail
	_ = json.Unmarshal(repRR.Body.Bytes(), &repRes)
	if repRes.Run.Status != "waiting_input" || len(repRes.Decisions) != 1 {
		t.Fatalf("expected server-side ReportRemoteRun semantic check to suspend run, got status=%s decisions=%+v", repRes.Run.Status, repRes.Decisions)
	}

	// User answers via bot/API -> status becomes queued -> ClaimNextRemoteRun MUST wake up immediately despite window!
	_ = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/decisions/"+repRes.Decisions[0].ID+"/answer", map[string]any{
		"answer": "允许覆盖，立即继续",
	})
	claimed1, err := svc.ClaimNextRemoteRun(context.Background(), "ws-remote-wake", remAg.ID)
	if err != nil || claimed1 == nil || claimed1.Run.ID != remEnq.Run.ID {
		t.Fatalf("expected answered remote run to wake up and be claimed immediately outside window, got claimed=%+v err=%v", claimed1, err)
	}
	if len(claimed1.ResolvedDecisions) == 0 || claimed1.ResumeTranscript == "" {
		t.Fatalf("expected resumed remote claim to include resolved decisions and transcript, got decs=%d transcript=%q",
			len(claimed1.ResolvedDecisions), claimed1.ResumeTranscript)
	}
}

func TestPhase45RemoteHostRepoAutoMirrorAndRemoteBranchWorktree(t *testing.T) {
	srv, _, token := setupAuthedPhase3Server(t)

	// Create a bare remote git repo with a non-default branch "release-main"
	seedDir := filepath.Join(t.TempDir(), "seed-web-app")
	bareDir := filepath.Join(t.TempDir(), "bare-web-app.git")
	runGit := func(dir string, args ...string) {
		cmd := exec.Command("git", args...)
		if dir != "" {
			cmd.Dir = dir
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	if err := os.MkdirAll(seedDir, 0o755); err != nil {
		t.Fatalf("mkdir seed: %v", err)
	}
	runGit(seedDir, "init")
	runGit(seedDir, "config", "user.email", "test@lagrangian.dev")
	runGit(seedDir, "config", "user.name", "Test")
	_ = os.WriteFile(filepath.Join(seedDir, "index.ts"), []byte("export const v = 1;\n"), 0o644)
	runGit(seedDir, "add", ".")
	runGit(seedDir, "commit", "-m", "init master")
	runGit(seedDir, "checkout", "-b", "release-main")
	_ = os.WriteFile(filepath.Join(seedDir, "app.ts"), []byte("export const v = 'release';\n"), 0o644)
	runGit(seedDir, "add", ".")
	runGit(seedDir, "commit", "-m", "init release-main")
	runGit("", "clone", "--bare", seedDir, bareDir)

	// Register a remote_host workspace_repo whose repo_path is a GitLab-style slug ("acme/web-app")
	// and remote_url points to the bare repo (file:// URL)
	syncRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/workstations/sync", map[string]any{
		"workstation": map[string]any{
			"id":   "remote:mock-gitlab",
			"name": "Mock-GitLab",
		},
		"workspace_catalog_set": true,
		"workspace_repos": []map[string]any{
			{
				"source_mode": "remote_host",
				"name":        "web-app",
				"repo_path":   "acme/web-app",
				"branch":      "master",
				"remote_url":  "file://" + bareDir,
			},
		},
	})
	if syncRR.Code != http.StatusOK {
		t.Fatalf("sync remote_host workspace repo failed: %d %s", syncRR.Code, syncRR.Body.String())
	}

	taskRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks", map[string]any{
		"title": "远端代码源自动镜像验证", "status": "in_progress", "priority": "high",
	})
	var task domain.Task
	_ = json.Unmarshal(taskRR.Body.Bytes(), &task)

	agentScript := filepath.Join(t.TempDir(), "edit_app.sh")
	if err := os.WriteFile(agentScript, []byte("#!/bin/sh\nset -e\ntest -f app.ts\necho 'export const fixed = true;' >> app.ts\n"), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	rRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents", map[string]any{
		"name":             "Mirror-Runner",
		"driver":           "generic_cli",
		"execution_mode":   "local_runner",
		"command_template": agentScript,
	})
	var ag domain.AgentRunner
	_ = json.Unmarshal(rRR.Body.Bytes(), &ag)

	// Submit AutoRun using the remote_host slug "acme/web-app" + remote branch "release-main"
	enqRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":     task.ID,
		"template_id": "bugfix",
		"runner_id":   ag.ID,
		"contract": map[string]any{
			"goal":           "自动克隆远端仓库并基于 release-main 修复",
			"workspace_mode": "worktree",
			"repos": []map[string]any{
				{"repo_name": "web-app", "repo_path": "acme/web-app", "base_branch": "release-main"},
			},
			"stages": []string{"context_gather", "plan_contract", "execute", "scope_guard", "deliver"},
		},
	})
	var enq domain.AutoRunDetail
	_ = json.Unmarshal(enqRR.Body.Bytes(), &enq)

	execRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+enq.Run.ID+"/start?sync=1", nil)
	var res domain.AutoRunDetail
	_ = json.Unmarshal(execRR.Body.Bytes(), &res)
	if res.Run.Status != "succeeded" {
		t.Fatalf("expected auto-mirrored remote_host run succeeded, got status=%s err=%s", res.Run.Status, res.Run.ErrorMsg)
	}
	if res.Run.CommitSHA == "" || !strings.Contains(res.Run.Contract.Repos[0].RepoPath, "repo-mirrors") {
		t.Fatalf("expected commit created from managed repo-mirrors, got sha=%q repo_path=%q", res.Run.CommitSHA, res.Run.Contract.Repos[0].RepoPath)
	}
}

func TestPhase45DetachedWorktreeNoPreCreatedBranches(t *testing.T) {
	srv, _, token := setupAuthedPhase3Server(t)

	initRepo := func(name string) string {
		dir := filepath.Join(t.TempDir(), name)
		_ = os.MkdirAll(dir, 0o755)
		run := func(args ...string) {
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
			}
		}
		run("init")
		run("config", "user.email", "test@lagrangian.dev")
		run("config", "user.name", "Test")
		_ = os.WriteFile(filepath.Join(dir, "README.md"), []byte("init\n"), 0o644)
		run("add", ".")
		run("commit", "-m", "init")
		return dir
	}

	repoTouched := initRepo("repo-touched")
	repoUntouched := initRepo("repo-untouched")

	taskRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks", map[string]any{
		"title": "按需仅给问题仓库建分支测试", "status": "in_progress", "priority": "high",
	})
	var task domain.Task
	_ = json.Unmarshal(taskRR.Body.Bytes(), &task)

	// AI creates custom branch fix/PROJ-999 ONLY in repo-touched, never touches repo-untouched
	agentScript := filepath.Join(t.TempDir(), "selective_branch.sh")
	scriptBody := `#!/bin/sh
set -e
# Verify both worktrees start on detached HEAD (no pre-created ai/* branch)
[ "$(git -C ./repo-touched rev-parse --abbrev-ref HEAD)" = "HEAD" ]
[ "$(git -C ./repo-untouched rev-parse --abbrev-ref HEAD)" = "HEAD" ]
git -C ./repo-touched checkout -b fix/PROJ-999
echo "fixed" >> ./repo-touched/README.md
git -C ./repo-touched add .
git -C ./repo-touched commit -m "fix: 【PROJ-999】仅修复目标仓库"
`
	if err := os.WriteFile(agentScript, []byte(scriptBody), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}

	rRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents", map[string]any{
		"name":             "Selective-Branch-Runner",
		"driver":           "generic_cli",
		"execution_mode":   "local_runner",
		"command_template": agentScript,
	})
	var ag domain.AgentRunner
	_ = json.Unmarshal(rRR.Body.Bytes(), &ag)

	enqRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":     task.ID,
		"template_id": "",
		"runner_id":   ag.ID,
		"contract": map[string]any{
			"goal":                "仅在需要修改的仓库创建 fix/PROJ-999 分支",
			"workspace_mode":      "worktree",
			"step_execution_mode": "single_session",
			"repos": []map[string]any{
				{"repo_name": "repo-touched", "repo_path": repoTouched},
				{"repo_name": "repo-untouched", "repo_path": repoUntouched},
			},
			"steps": []map[string]any{
				{"id": "s1", "name": "按需建分支并修复", "kind": "agent_prompt", "prompt": "修复", "enabled": true},
			},
		},
	})
	var enq domain.AutoRunDetail
	_ = json.Unmarshal(enqRR.Body.Bytes(), &enq)

	execRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+enq.Run.ID+"/start?sync=1", nil)
	var res domain.AutoRunDetail
	_ = json.Unmarshal(execRR.Body.Bytes(), &res)
	if res.Run.Status != "succeeded" {
		t.Fatalf("expected succeeded, got status=%s err=%s", res.Run.Status, res.Run.ErrorMsg)
	}
	if res.Run.WorkBranch != "fix/PROJ-999" || res.Run.CommitSHA == "" || res.Run.DiffSummary == "" {
		t.Fatalf("expected detected branch fix/PROJ-999, commit & diff summary, got branch=%q sha=%q diff=%q",
			res.Run.WorkBranch, res.Run.CommitSHA, res.Run.DiffSummary)
	}
	for _, rt := range res.Run.Contract.Repos {
		if rt.RepoName == "repo-touched" && (rt.WorkBranch != "fix/PROJ-999" || rt.CommitSHA == "" || rt.DiffSummary == "") {
			t.Fatalf("expected repo-touched branch fix/PROJ-999, commit & diff, got %+v", rt)
		}
		if rt.RepoName == "repo-untouched" && (rt.WorkBranch != "" || rt.CommitSHA != "") {
			t.Fatalf("expected repo-untouched to have NO branch/commit, got %+v", rt)
		}
	}
	// Verify repo-untouched main repo has zero ai/* branches created
	brOut, _ := exec.Command("git", "-C", repoUntouched, "branch", "--list", "ai/*").CombinedOutput()
	if strings.TrimSpace(string(brOut)) != "" {
		t.Fatalf("expected zero ai/* branches in repo-untouched, got %q", string(brOut))
	}

	// Re-run reusing the same worktree with a no-op runner (simulating resume after commit already exists):
	// baseline must resolve against BaseBranch (not reused HEAD), so CommitSHA & DiffSummary are preserved.
	noopRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents", map[string]any{
		"name":             "Reuse-Worktree-Noop",
		"driver":           "generic_cli",
		"execution_mode":   "local_runner",
		"command_template": `sh -c 'echo verified-existing-commit'`,
	})
	var noopAg domain.AgentRunner
	_ = json.Unmarshal(noopRR.Body.Bytes(), &noopAg)

	baseBrBytes, _ := exec.Command("git", "-C", repoTouched, "rev-parse", "--abbrev-ref", "HEAD").CombinedOutput()
	baseBr := strings.TrimSpace(string(baseBrBytes))
	patchRR := doAuthedJSON(t, srv, token, http.MethodPatch, "/api/v1/runner/runs/"+res.Run.ID, map[string]any{
		"task_id":     task.ID,
		"template_id": "",
		"runner_id":   noopAg.ID,
		"contract": map[string]any{
			"goal":                "复用已有 worktree 后校验已提交分支",
			"workspace_mode":      "worktree",
			"step_execution_mode": "single_session",
			"repos": []map[string]any{
				{"repo_name": "repo-touched", "repo_path": repoTouched, "base_branch": baseBr},
				{"repo_name": "repo-untouched", "repo_path": repoUntouched, "base_branch": baseBr},
			},
			"steps": []map[string]any{
				{"id": "s1", "name": "验证推送", "kind": "agent_prompt", "prompt": "验证", "enabled": true},
			},
		},
	})
	if patchRR.Code != http.StatusOK {
		t.Fatalf("patch run for reuse test failed: %d %s", patchRR.Code, patchRR.Body.String())
	}
	reExecRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+res.Run.ID+"/start?sync=1", nil)
	var reRes domain.AutoRunDetail
	_ = json.Unmarshal(reExecRR.Body.Bytes(), &reRes)
	if reRes.Run.Status != "succeeded" {
		t.Fatalf("reused worktree run failed: status=%s err=%s", reRes.Run.Status, reRes.Run.ErrorMsg)
	}
	if reRes.Run.WorkBranch != "fix/PROJ-999" || reRes.Run.CommitSHA != res.Run.CommitSHA || reRes.Run.DiffSummary == "" {
		t.Fatalf("expected reused worktree to preserve commit %s & diff summary, got branch=%q sha=%q diff=%q",
			res.Run.CommitSHA, reRes.Run.WorkBranch, reRes.Run.CommitSHA, reRes.Run.DiffSummary)
	}
}

func TestPhase45RunnerDiagnosticsFixPreflightAndLiveLogs(t *testing.T) {
	srv, _, token := setupAuthedPhase3Server(t)

	// 1. Register a Codex runner with deprecated offline --full-auto template
	codexRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents", map[string]any{
		"name":             "Diag-Codex",
		"driver":           "codex_cli",
		"execution_mode":   "local_runner",
		"command_template": `codex exec --full-auto -C {worktree} "{prompt}"`,
	})
	if codexRR.Code != http.StatusCreated {
		t.Fatalf("create codex runner failed: %d %s", codexRR.Code, codexRR.Body.String())
	}
	var codexAg domain.AgentRunner
	_ = json.Unmarshal(codexRR.Body.Bytes(), &codexAg)

	// 2. Health check detects offline sandbox warning with fix_action=enable_network
	chkRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents/"+codexAg.ID+"/check", nil)
	if chkRR.Code != http.StatusOK {
		t.Fatalf("check runner failed: %d %s", chkRR.Code, chkRR.Body.String())
	}
	var chkRes core.RunnerHealthCheckResult
	_ = json.Unmarshal(chkRR.Body.Bytes(), &chkRes)
	foundSandboxWarn := false
	for _, it := range chkRes.Checks {
		if it.ID == "sandbox_policy" && it.Status == "warn" && it.FixAction == "enable_network" {
			foundSandboxWarn = true
		}
	}
	if !foundSandboxWarn {
		t.Fatalf("expected sandbox_policy warn with enable_network fix, got: %+v", chkRes.Checks)
	}

	// 3. One-click fix: enable_network -> switches template to CodexCmdWorkspaceNet
	fix1RR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents/"+codexAg.ID+"/fix", map[string]any{
		"action": "enable_network",
	})
	if fix1RR.Code != http.StatusOK {
		t.Fatalf("fix enable_network failed: %d %s", fix1RR.Code, fix1RR.Body.String())
	}
	var fix1 struct {
		Runner domain.AgentRunner           `json:"runner"`
		Check  core.RunnerHealthCheckResult `json:"check"`
	}
	_ = json.Unmarshal(fix1RR.Body.Bytes(), &fix1)
	if fix1.Runner.CommandTemplate != core.CodexCmdWorkspaceNet {
		t.Fatalf("expected workspace_net template, got %q", fix1.Runner.CommandTemplate)
	}

	// 4. One-click fix: switch_full_access -> switches template to CodexCmdFullAccess
	fix2RR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents/"+codexAg.ID+"/fix", map[string]any{
		"action": "switch_full_access",
	})
	if fix2RR.Code != http.StatusOK {
		t.Fatalf("fix switch_full_access failed: %d %s", fix2RR.Code, fix2RR.Body.String())
	}
	var fix2 struct {
		Runner domain.AgentRunner           `json:"runner"`
		Check  core.RunnerHealthCheckResult `json:"check"`
	}
	_ = json.Unmarshal(fix2RR.Body.Bytes(), &fix2)
	if fix2.Runner.CommandTemplate != core.CodexCmdFullAccess {
		t.Fatalf("expected full_access template, got %q", fix2.Runner.CommandTemplate)
	}

	// 5. Preflight: unreachable repo -> ready=false; valid repo + bot mention -> repos_ready + intent_bot_tip
	validRepo := filepath.Join(t.TempDir(), "preflight-repo")
	_ = os.MkdirAll(validRepo, 0o755)
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@lagrangian.dev"},
		{"config", "user.name", "Test"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = validRepo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, string(out))
		}
	}
	_ = os.WriteFile(filepath.Join(validRepo, "README.md"), []byte("hello\n"), 0o644)
	for _, args := range [][]string{{"add", "."}, {"commit", "-m", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = validRepo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, string(out))
		}
	}

	pfBadRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/preflight", map[string]any{
		"runner_id":      codexAg.ID,
		"workspace_mode": "worktree",
		"repos": []map[string]any{
			{"repo_name": "ghost-repo", "repo_path": filepath.Join(t.TempDir(), "does-not-exist")},
		},
	})
	if pfBadRR.Code != http.StatusOK {
		t.Fatalf("preflight bad failed: %d %s", pfBadRR.Code, pfBadRR.Body.String())
	}
	var pfBad core.RunPreflightResult
	_ = json.Unmarshal(pfBadRR.Body.Bytes(), &pfBad)
	if pfBad.Ready {
		t.Fatalf("expected preflight ready=false for missing repo, got %+v", pfBad)
	}

	// Create a generic_cli runner using /bin/sh so CLI check is guaranteed ok regardless of host PATH
	streamScript := filepath.Join(t.TempDir(), "stream_agent.sh")
	streamBody := "#!/bin/sh\necho LIVE_CHUNK_1\nsleep 2.2\necho LIVE_CHUNK_2\n"
	if err := os.WriteFile(streamScript, []byte(streamBody), 0o755); err != nil {
		t.Fatalf("write stream script: %v", err)
	}
	streamRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents", map[string]any{
		"name":             "Stream-Log-Runner",
		"driver":           "generic_cli",
		"execution_mode":   "local_runner",
		"command_template": streamScript,
	})
	var streamAg domain.AgentRunner
	_ = json.Unmarshal(streamRR.Body.Bytes(), &streamAg)

	pfGoodRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/preflight", map[string]any{
		"runner_id":      streamAg.ID,
		"workspace_mode": "worktree",
		"repos": []map[string]any{
			{"repo_name": "preflight-repo", "repo_path": validRepo},
		},
		"steps": []map[string]any{
			{"id": "s1", "name": "完成后发群机器人通知", "kind": "agent_prompt", "prompt": "执行完毕后通过群机器人通知我", "enabled": true},
		},
	})
	var pfGood core.RunPreflightResult
	_ = json.Unmarshal(pfGoodRR.Body.Bytes(), &pfGood)
	if !pfGood.Ready || pfGood.RunnerID != streamAg.ID {
		t.Fatalf("expected preflight ready=true runner_id=%s, got %+v", streamAg.ID, pfGood)
	}
	hasRepoOK, hasBotTip := false, false
	for _, it := range pfGood.Items {
		if it.ID == "repos_ready" && it.Status == "ok" {
			hasRepoOK = true
		}
		if it.ID == "intent_bot_tip" && it.Status == "info" {
			hasBotTip = true
		}
	}
	if !hasRepoOK || !hasBotTip {
		t.Fatalf("expected repos_ready + intent_bot_tip in preflight, got %+v", pfGood.Items)
	}

	// 6. Live streaming output_log + immediate worktree_path persistence while running
	taskRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks", map[string]any{
		"title": "实时日志流式落库验证", "status": "in_progress", "priority": "high",
	})
	var task domain.Task
	_ = json.Unmarshal(taskRR.Body.Bytes(), &task)

	enqRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":     task.ID,
		"template_id": "",
		"runner_id":   streamAg.ID,
		"contract": map[string]any{
			"goal":                "流式日志落库测试",
			"workspace_mode":      "worktree",
			"step_execution_mode": "single_session",
			"repos": []map[string]any{
				{"repo_name": "preflight-repo", "repo_path": validRepo},
			},
			"steps": []map[string]any{
				{"id": "s1", "name": "流式输出", "kind": "agent_prompt", "prompt": "go", "enabled": true},
			},
		},
	})
	var enq domain.AutoRunDetail
	_ = json.Unmarshal(enqRR.Body.Bytes(), &enq)

	startRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+enq.Run.ID+"/start", nil)
	if startRR.Code != http.StatusAccepted {
		t.Fatalf("async start failed: %d %s", startRR.Code, startRR.Body.String())
	}

	sawLiveLogWhileRunning := false
	sawWorktreeWhileRunning := false
	var finalDetail domain.AutoRunDetail
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		getRR := doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/runner/runs/"+enq.Run.ID, nil)
		_ = json.Unmarshal(getRR.Body.Bytes(), &finalDetail)
		if finalDetail.Run.Status == "running" {
			if finalDetail.Run.WorktreePath != "" {
				sawWorktreeWhileRunning = true
			}
			for _, st := range finalDetail.Stages {
				if st.Status == "running" && strings.Contains(st.OutputLog, "LIVE_CHUNK_1") {
					sawLiveLogWhileRunning = true
				}
			}
		}
		if finalDetail.Run.Status == "succeeded" || finalDetail.Run.Status == "failed" {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !sawWorktreeWhileRunning {
		t.Fatalf("expected worktree_path persisted immediately while status=running")
	}
	if !sawLiveLogWhileRunning {
		t.Fatalf("expected LIVE_CHUNK_1 streamed to stage output_log while status=running")
	}
	if finalDetail.Run.Status != "succeeded" || !strings.Contains(finalDetail.Run.OutputMD, "LIVE_CHUNK_2") {
		t.Fatalf("expected final succeeded with LIVE_CHUNK_2, got status=%s output=%q err=%q",
			finalDetail.Run.Status, finalDetail.Run.OutputMD, finalDetail.Run.ErrorMsg)
	}
}

func TestPhase45WorkflowEdgeDirectToEndNode(t *testing.T) {
	srv, _, token := setupAuthedPhase3Server(t)

	taskRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks", map[string]any{
		"title": "条件与失败分支直达完成节点验证", "status": "in_progress", "priority": "high",
	})
	var task domain.Task
	_ = json.Unmarshal(taskRR.Body.Bytes(), &task)

	echoScript := filepath.Join(t.TempDir(), "echo_end.sh")
	if err := os.WriteFile(echoScript, []byte("#!/bin/sh\ncat \"$1\"\n"), 0o755); err != nil {
		t.Fatalf("write echo script: %v", err)
	}
	rRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents", map[string]any{
		"name":             "EndNode-Echo-Runner",
		"driver":           "generic_cli",
		"execution_mode":   "local_runner",
		"command_template": echoScript + " {prompt_file}",
	})
	var ag domain.AgentRunner
	_ = json.Unmarshal(rRR.Body.Bytes(), &ag)

	// 1. per_step: shell_cmd fails -> on_failure edge points to __end__ -> downstream step skipped & run succeeds
	unreachableMarker := filepath.Join(t.TempDir(), "should_not_exist")
	enqRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":     task.ID,
		"template_id": "",
		"runner_id":   ag.ID,
		"contract": map[string]any{
			"goal":                "失败分支直达完成正常结束测试",
			"workspace_mode":      "readonly",
			"step_execution_mode": "per_step",
			"steps": []map[string]any{
				{"id": "check", "name": "检查是否还有未修复工单", "kind": "shell_cmd", "commands": []string{"exit 1"}, "enabled": true},
				{"id": "work", "name": "继续修复工单", "kind": "shell_cmd", "commands": []string{"touch " + unreachableMarker}, "enabled": true},
			},
			"edges": []map[string]any{
				{"id": "e-ok", "from": "check", "to": "work", "kind": "on_success", "label": "存在未修复工单"},
				{"id": "e-end", "from": "check", "to": domain.WorkflowEndNodeID, "kind": "on_failure", "label": "无未修复工单"},
			},
		},
	})
	if enqRR.Code != http.StatusCreated {
		t.Fatalf("enqueue end-node run failed: %d %s", enqRR.Code, enqRR.Body.String())
	}
	var enq domain.AutoRunDetail
	_ = json.Unmarshal(enqRR.Body.Bytes(), &enq)
	if len(enq.Run.Contract.Edges) != 2 || enq.Run.Contract.Edges[1].To != domain.WorkflowEndNodeID || enq.Run.Contract.Edges[1].IsLoop {
		t.Fatalf("expected normalized __end__ edge (non-loop), got %+v", enq.Run.Contract.Edges)
	}

	execRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+enq.Run.ID+"/start?sync=1", nil)
	var res domain.AutoRunDetail
	_ = json.Unmarshal(execRR.Body.Bytes(), &res)
	if res.Run.Status != "succeeded" {
		t.Fatalf("expected run to end as succeeded via __end__, got status=%s err=%s", res.Run.Status, res.Run.ErrorMsg)
	}
	if _, err := os.Stat(unreachableMarker); !os.IsNotExist(err) {
		t.Fatalf("expected downstream step 'work' not to execute after branching to __end__")
	}

	// 2. single_session: compiles __end__ edge into explicit SOP rule
	ssRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":     task.ID,
		"template_id": "",
		"runner_id":   ag.ID,
		"contract": map[string]any{
			"goal":                "单次会话直达完成SOP编译测试",
			"workspace_mode":      "readonly",
			"step_execution_mode": "single_session",
			"steps": []map[string]any{
				{"id": "s1", "name": "工单列表循环", "kind": "agent_prompt", "prompt": "判断工单列表", "enabled": true},
				{"id": "s2", "name": "复现问题", "kind": "agent_prompt", "prompt": "复现", "enabled": true},
			},
			"edges": []map[string]any{
				{"id": "e1", "from": "s1", "to": "s2", "kind": "on_success", "label": "仍有未修复工单"},
				{"id": "e2", "from": "s1", "to": domain.WorkflowEndNodeID, "kind": "on_failure", "label": "全部已修复"},
			},
		},
	})
	var ssEnq domain.AutoRunDetail
	_ = json.Unmarshal(ssRR.Body.Bytes(), &ssEnq)
	ssExecRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+ssEnq.Run.ID+"/start?sync=1", nil)
	var ssRes domain.AutoRunDetail
	_ = json.Unmarshal(ssExecRR.Body.Bytes(), &ssRes)
	if ssRes.Run.Status != "succeeded" {
		t.Fatalf("single_session end-node run failed: status=%s err=%s", ssRes.Run.Status, ssRes.Run.ErrorMsg)
	}
	if !strings.Contains(ssRes.Run.OutputMD, "直接结束流程（正常完成）") || !strings.Contains(ssRes.Run.OutputMD, "全部已修复") {
		t.Fatalf("expected SOP to describe direct completion edge, got:\n%s", ssRes.Run.OutputMD)
	}
}

func TestPhase45BatchEnqueuePerIssueAndCancelQueued(t *testing.T) {
	srv, _, token := setupAuthedPhase3Server(t)

	taskRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks", map[string]any{
		"title": "批量按工单拆分入队测试", "status": "in_progress", "priority": "high",
	})
	var task domain.Task
	_ = json.Unmarshal(taskRR.Body.Bytes(), &task)

	rRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents", map[string]any{
		"name":             "Batch-Echo-Runner",
		"driver":           "generic_cli",
		"execution_mode":   "local_runner",
		"command_template": `sh -c 'echo ok'`,
	})
	var ag domain.AgentRunner
	_ = json.Unmarshal(rRR.Body.Bytes(), &ag)

	batchRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/batch", map[string]any{
		"task_id":     task.ID,
		"template_id": "",
		"runner_id":   ag.ID,
		"contract": map[string]any{
			"goal":                "修复 {issue_key}: {issue_title}",
			"description":         "请处理 {issue_key} ({issue_url})",
			"workspace_mode":      "readonly",
			"step_execution_mode": "single_session",
			"issue_refs": []map[string]any{
				{"key": "PROJ-101", "title": "列选择失效", "web_url": "http://tracker.local/PROJ-101"},
				{"key": "PROJ-102", "title": "集群过滤异常", "web_url": "http://tracker.local/PROJ-102"},
				{"key": "PROJ-101", "title": "重复工单应去重", "web_url": "http://tracker.local/PROJ-101"},
				{"key": "PROJ-103", "title": "导出报错", "web_url": "http://tracker.local/PROJ-103"},
			},
			"steps": []map[string]any{
				{"id": "s1", "name": "单工单修复", "kind": "agent_prompt", "prompt": "仅修复 {issue_key} 并基于基线新建分支 fix/{issue_key}", "enabled": true},
			},
		},
	})
	if batchRR.Code != http.StatusCreated {
		t.Fatalf("batch enqueue failed: %d %s", batchRR.Code, batchRR.Body.String())
	}
	var batchRes struct {
		BatchID string                 `json:"batch_id"`
		Runs    []domain.AutoRunDetail `json:"runs"`
	}
	_ = json.Unmarshal(batchRR.Body.Bytes(), &batchRes)
	if !strings.HasPrefix(batchRes.BatchID, "batch-") || len(batchRes.Runs) != 3 {
		t.Fatalf("expected batch_id and 3 deduped runs, got batch=%q len=%d", batchRes.BatchID, len(batchRes.Runs))
	}

	wantKeys := []string{"PROJ-101", "PROJ-102", "PROJ-103"}
	for i, det := range batchRes.Runs {
		if det.Run.Contract.BatchID != batchRes.BatchID {
			t.Fatalf("run %d missing batch_id: %+v", i, det.Run.Contract.BatchID)
		}
		if len(det.Run.Contract.IssueRefs) != 1 || det.Run.Contract.IssueRefs[0].Key != wantKeys[i] {
			t.Fatalf("run %d expected single issue %s, got %+v", i, wantKeys[i], det.Run.Contract.IssueRefs)
		}
		if !strings.Contains(det.Run.Contract.Goal, wantKeys[i]) {
			t.Fatalf("run %d expected rendered goal with %s, got %q", i, wantKeys[i], det.Run.Contract.Goal)
		}
		if !strings.Contains(det.Run.Contract.Steps[0].Prompt, "fix/"+wantKeys[i]) {
			t.Fatalf("run %d expected rendered step prompt, got %q", i, det.Run.Contract.Steps[0].Prompt)
		}
	}

	// Execute first run to completion so only 2 remain queued in this batch
	exec1 := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+batchRes.Runs[0].Run.ID+"/start?sync=1", nil)
	if exec1.Code != http.StatusOK {
		t.Fatalf("start first batch run failed: %d %s", exec1.Code, exec1.Body.String())
	}

	// Cancel remaining queued runs in this batch
	cancelRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/batches/"+batchRes.BatchID+"/cancel", nil)
	if cancelRR.Code != http.StatusOK {
		t.Fatalf("cancel batch failed: %d %s", cancelRR.Code, cancelRR.Body.String())
	}
	var cancelRes struct {
		BatchID  string `json:"batch_id"`
		Canceled int    `json:"canceled"`
	}
	_ = json.Unmarshal(cancelRR.Body.Bytes(), &cancelRes)
	if cancelRes.Canceled != 2 {
		t.Fatalf("expected 2 queued batch runs canceled, got %d", cancelRes.Canceled)
	}

	// Verify run 0 stayed succeeded while runs 1 and 2 became canceled
	for i, wantSt := range []string{"succeeded", "canceled", "canceled"} {
		gRR := doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/runner/runs/"+batchRes.Runs[i].Run.ID, nil)
		var g domain.AutoRunDetail
		_ = json.Unmarshal(gRR.Body.Bytes(), &g)
		if g.Run.Status != wantSt {
			t.Fatalf("batch run %d expected status=%s, got %s", i, wantSt, g.Run.Status)
		}
	}
}

func TestPhase45BatchSerialIsolationAndRunnerMaxConcurrent(t *testing.T) {
	srv, _, token := setupAuthedPhase3Server(t)

	taskRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks", map[string]any{
		"title": "批量串行与执行器并发限流测试", "status": "in_progress", "priority": "high",
	})
	var task domain.Task
	_ = json.Unmarshal(taskRR.Body.Bytes(), &task)

	// Add a sibling auto_runner progress note belonging to ISSUE-B to verify cross-run progress isolation
	_ = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks/"+task.ID+"/progress", map[string]any{
		"title":  "已确认决策 [D99] 并恢复执行",
		"body":   "其他运行 run-other-999 的决策内容",
		"source": "auto_runner",
	})

	// 1. Remote worker runner with max_concurrent = 1
	rRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents", map[string]any{
		"name":             "Remote-Serial-Runner",
		"driver":           "generic_cli",
		"execution_mode":   "remote_worker",
		"workstation_id":   "ws-batch-1",
		"max_concurrent":   1,
		"command_template": `sh -c 'cat'`,
	})
	var ag domain.AgentRunner
	_ = json.Unmarshal(rRR.Body.Bytes(), &ag)

	// 2. Enqueue a serial batch (default batch_mode) with 2 issues
	batchRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/batch", map[string]any{
		"task_id":        task.ID,
		"template_id":    "",
		"runner_id":      ag.ID,
		"execution_mode": "remote_worker",
		"workstation_id": "ws-batch-1",
		"contract": map[string]any{
			"goal":                "修复 {issue_key}",
			"description":         "共享说明包含 ISSUE-1 和 ISSUE-2",
			"acceptance_criteria": "两个问题都修复",
			"workspace_mode":      "readonly",
			"step_execution_mode": "single_session",
			"issue_refs": []map[string]any{
				{"key": "ISSUE-1", "title": "问题一"},
				{"key": "ISSUE-2", "title": "问题二"},
			},
			"steps": []map[string]any{
				{"id": "s1", "name": "修复", "kind": "agent_prompt", "prompt": "修复 {issue_key}", "enabled": true},
			},
		},
	})
	if batchRR.Code != http.StatusCreated {
		t.Fatalf("serial batch enqueue failed: %d %s", batchRR.Code, batchRR.Body.String())
	}
	var batchRes struct {
		BatchID string                 `json:"batch_id"`
		Runs    []domain.AutoRunDetail `json:"runs"`
	}
	_ = json.Unmarshal(batchRR.Body.Bytes(), &batchRes)
	if len(batchRes.Runs) != 2 || batchRes.Runs[0].Run.Contract.BatchMode != "serial" {
		t.Fatalf("expected 2 serial batch runs, got len=%d mode=%q", len(batchRes.Runs), batchRes.Runs[0].Run.Contract.BatchMode)
	}

	// Claim #1 -> succeeds, and prompt context must contain single-issue guard & exclude unrelated auto_runner progress
	claim1RR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/claim", map[string]any{
		"workstation_id": "ws-batch-1",
		"runner_id":      ag.ID,
	})
	var claim1 struct {
		Claimed *domain.ClaimedAutoRun `json:"claimed"`
	}
	_ = json.Unmarshal(claim1RR.Body.Bytes(), &claim1)
	if claim1.Claimed == nil || claim1.Claimed.Run.ID != batchRes.Runs[0].Run.ID {
		t.Fatalf("expected first batch run claimed, got %+v", claim1.Claimed)
	}
	if !strings.Contains(claim1.Claimed.Context, "单工单执行范围边界（强制约束）") || !strings.Contains(claim1.Claimed.Context, "ISSUE-1") {
		t.Fatalf("expected single-issue scope guard in context, got:\n%s", claim1.Claimed.Context)
	}
	if strings.Contains(claim1.Claimed.Context, "run-other-999") {
		t.Fatalf("expected sibling auto_runner progress filtered out, got:\n%s", claim1.Claimed.Context)
	}

	// While run #1 is claimed, claim #2 MUST return nil (blocked by both serial batch and runner max_concurrent=1)
	claimBlockedRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/claim", map[string]any{
		"workstation_id": "ws-batch-1",
		"runner_id":      ag.ID,
	})
	var claimBlocked struct {
		Claimed *domain.ClaimedAutoRun `json:"claimed"`
	}
	_ = json.Unmarshal(claimBlockedRR.Body.Bytes(), &claimBlocked)
	if claimBlocked.Claimed != nil {
		t.Fatalf("expected second serial batch run blocked while first is active, got %s", claimBlocked.Claimed.Run.ID)
	}

	// Pause run #1 as waiting_input -> serial batch MUST STILL block run #2 until run #1 finishes!
	_ = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+batchRes.Runs[0].Run.ID+"/report", map[string]any{
		"workstation_id": "ws-batch-1",
		"outcome": map[string]any{
			"status":        "waiting_input",
			"current_stage": "1. 单次会话连续执行",
			"pending_decision": map[string]any{
				"stage_name": "1. 单次会话连续执行",
				"question":   "是否继续？",
				"options":    []string{"继续"},
			},
		},
	})
	claimWaitingRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/claim", map[string]any{
		"workstation_id": "ws-batch-1",
		"runner_id":      ag.ID,
	})
	var claimWaiting struct {
		Claimed *domain.ClaimedAutoRun `json:"claimed"`
	}
	_ = json.Unmarshal(claimWaitingRR.Body.Bytes(), &claimWaiting)
	if claimWaiting.Claimed != nil {
		t.Fatalf("expected second serial batch run blocked while first is waiting_input, got %s", claimWaiting.Claimed.Run.ID)
	}

	// Mark run #1 failed -> serial batch MUST now allow run #2 to be claimed immediately!
	_ = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/"+batchRes.Runs[0].Run.ID+"/report", map[string]any{
		"workstation_id": "ws-batch-1",
		"outcome": map[string]any{
			"status":        "failed",
			"current_stage": "1. 单次会话连续执行",
			"error_msg":     "simulated failure",
		},
	})
	claim2RR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/claim", map[string]any{
		"workstation_id": "ws-batch-1",
		"runner_id":      ag.ID,
	})
	var claim2 struct {
		Claimed *domain.ClaimedAutoRun `json:"claimed"`
	}
	_ = json.Unmarshal(claim2RR.Body.Bytes(), &claim2)
	if claim2.Claimed == nil || claim2.Claimed.Run.ID != batchRes.Runs[1].Run.ID {
		t.Fatalf("expected second serial batch run claimable after first failed, got %+v", claim2.Claimed)
	}

	// 3. Explicit parallel batch with runner max_concurrent=1 STILL respects runner max_concurrent=1
	parBatchRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs/batch", map[string]any{
		"task_id":        task.ID,
		"template_id":    "",
		"runner_id":      ag.ID,
		"execution_mode": "remote_worker",
		"workstation_id": "ws-batch-1",
		"contract": map[string]any{
			"batch_mode":     "parallel",
			"goal":           "并行任务 {issue_key}",
			"workspace_mode": "readonly",
			"issue_refs": []map[string]any{
				{"key": "PAR-1", "title": "P1"},
				{"key": "PAR-2", "title": "P2"},
			},
		},
	})
	if parBatchRR.Code != http.StatusCreated {
		t.Fatalf("parallel batch enqueue failed: %d %s", parBatchRR.Code, parBatchRR.Body.String())
	}
	var parRes struct {
		Runs []domain.AutoRunDetail `json:"runs"`
	}
	_ = json.Unmarshal(parBatchRR.Body.Bytes(), &parRes)
	if len(parRes.Runs) != 2 || parRes.Runs[0].Run.Contract.BatchMode != "parallel" {
		t.Fatalf("expected parallel batch_mode preserved, got %+v", parRes.Runs)
	}
	// Because run #2 on ag (max_concurrent=1) is still claimed, PAR-1 cannot be claimed on ag yet
	claimParBlockedRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/claim", map[string]any{
		"workstation_id": "ws-batch-1",
		"runner_id":      ag.ID,
	})
	var claimParBlocked struct {
		Claimed *domain.ClaimedAutoRun `json:"claimed"`
	}
	_ = json.Unmarshal(claimParBlockedRR.Body.Bytes(), &claimParBlocked)
	if claimParBlocked.Claimed != nil {
		t.Fatalf("expected runner max_concurrent=1 to block parallel batch claim while runner busy, got %s", claimParBlocked.Claimed.Run.ID)
	}

	// 4. Raising global max_concurrent=3 and setting runner max_concurrent=0 (follow global) unblocks parallel batch claim
	cfgUpd := doAuthedJSON(t, srv, token, http.MethodPut, "/api/v1/config/components/auto_runner", map[string]any{
		"runner": map[string]any{
			"enabled":        true,
			"max_concurrent": 3,
		},
	})
	if cfgUpd.Code != http.StatusOK {
		t.Fatalf("update global max_concurrent failed: %d %s", cfgUpd.Code, cfgUpd.Body.String())
	}
	runnerUpd := doAuthedJSON(t, srv, token, http.MethodPatch, "/api/v1/runner/agents/"+ag.ID, map[string]any{
		"max_concurrent": 0,
	})
	if runnerUpd.Code != http.StatusOK {
		t.Fatalf("update runner max_concurrent=0 failed: %d %s", runnerUpd.Code, runnerUpd.Body.String())
	}
	claimParAllowedRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/claim", map[string]any{
		"workstation_id": "ws-batch-1",
		"runner_id":      ag.ID,
	})
	var claimParAllowed struct {
		Claimed *domain.ClaimedAutoRun `json:"claimed"`
	}
	_ = json.Unmarshal(claimParAllowedRR.Body.Bytes(), &claimParAllowed)
	if claimParAllowed.Claimed == nil || claimParAllowed.Claimed.Run.ID != parRes.Runs[0].Run.ID {
		t.Fatalf("expected runner max_concurrent=0 (inherit global 3) to allow parallel batch claim, got %+v", claimParAllowed.Claimed)
	}
}

func TestAutoRunFileHTMLInlineSandboxHeaders(t *testing.T) {
	srv, svc, token := setupAuthedPhase3Server(t)
	taskRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks", map[string]any{
		"title": "运行产物 HTML 预览校验", "status": "in_progress",
	})
	var task domain.Task
	_ = json.Unmarshal(taskRR.Body.Bytes(), &task)

	rRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/agents", map[string]any{
		"name":             "HTML-Artifact-Runner",
		"driver":           "generic_cli",
		"execution_mode":   "local_runner",
		"command_template": "echo ok",
	})
	var ag domain.AgentRunner
	_ = json.Unmarshal(rRR.Body.Bytes(), &ag)

	repoDir := initTestGoGitRepo(t)
	runRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/runner/runs", map[string]any{
		"task_id":       task.ID,
		"template_id":   "bugfix",
		"runner_id":     ag.ID,
		"repo_path":     repoDir,
		"base_branch":   "main",
		"schedule_mode": "window",
	})
	if runRR.Code != http.StatusCreated {
		t.Fatalf("enqueue run failed: %d %s", runRR.Code, runRR.Body.String())
	}
	var detail domain.AutoRunDetail
	_ = json.Unmarshal(runRR.Body.Bytes(), &detail)

	archiveDir := filepath.Join(svc.Config().Storage.DataDir, "run-artifacts", detail.Run.ID)
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		t.Fatalf("mkdir archiveDir: %v", err)
	}
	htmlPath := filepath.Join(archiveDir, "manual.html")
	if err := os.WriteFile(htmlPath, []byte("<!doctype html><html><body><h1>Handbook</h1></body></html>"), 0o644); err != nil {
		t.Fatalf("write html: %v", err)
	}

	// 1. Default inline view with file:// path -> inline + sandboxed CSP allowing scripts/popups
	req := httptest.NewRequest(http.MethodGet, "/api/v1/runner/runs/"+detail.Run.ID+"/file?path="+url.QueryEscape("file://"+htmlPath), nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for file:// html artifact, got %d %s", rr.Code, rr.Body.String())
	}
	if !strings.HasPrefix(rr.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("expected text/html content-type, got %q", rr.Header().Get("Content-Type"))
	}
	if !strings.HasPrefix(rr.Header().Get("Content-Disposition"), "inline;") {
		t.Fatalf("expected inline disposition for html preview, got %q", rr.Header().Get("Content-Disposition"))
	}
	if got := rr.Header().Get("Content-Security-Policy"); got != "sandbox allow-scripts allow-popups" {
		t.Fatalf("expected sandbox allow-scripts allow-popups CSP, got %q", got)
	}

	// 2. Explicit download=1 -> attachment
	reqDL := httptest.NewRequest(http.MethodGet, "/api/v1/runner/runs/"+detail.Run.ID+"/file?download=1&path="+url.QueryEscape(htmlPath), nil)
	reqDL.Header.Set("Authorization", "Bearer "+token)
	rrDL := httptest.NewRecorder()
	srv.ServeHTTP(rrDL, reqDL)
	if rrDL.Code != http.StatusOK || !strings.HasPrefix(rrDL.Header().Get("Content-Disposition"), "attachment;") {
		t.Fatalf("expected attachment disposition for download=1, got code=%d disp=%q", rrDL.Code, rrDL.Header().Get("Content-Disposition"))
	}
}
