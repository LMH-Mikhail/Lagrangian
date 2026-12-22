package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lagrangian-dev/lagrangian/internal/components/orchestrator/multica"
	"github.com/lagrangian-dev/lagrangian/internal/config"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

func TestKBWorkflowTemplateSyncValidationAndRender(t *testing.T) {
	svc := setupAutoLinkTestService(t)
	ctx := context.Background()

	kbDir := t.TempDir()
	wfDir := filepath.Join(kbDir, "Workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}

	verifiedDoc := `---
id: env-smoke
name: 环境冒烟验证
description: 强制前置检查与固定回填契约
status: verified
verified_at: 2026-12-17
version: "1.0"
targets:
  - agent_direct
  - multica
  - lagrangian_runner
title_template: "{{module_scope}} 冒烟验证（计划 {{plan_id}}）"
inputs:
  - name: env_url
    label: 环境地址
    type: string
    required: true
    pattern: "^https?://.+"
  - name: plan_id
    label: 测试计划 ID
    type: string
    required: true
  - name: module_scope
    label: 冒烟模块
    type: string
    required: true
  - name: writeback_mode
    label: 回填策略
    type: enum
    default: pass_only
    options: [pass_only, readonly]
preflight_checks:
  - id: env_ok
    title: 环境登录可达
    check: 检查 {{env_url}} 登录与核心服务可用
    on_fail: block_and_report
guardrails:
  concurrency_lock: "ui:{{env_url}}"
  max_retries: 2
  max_poll_rounds: 3
  readonly: true
  forbidden_actions:
    - 禁止修改环境配置
output_contract:
  summary_format: "PASS <n> / FAIL <n> / BLOCKED <n>"
  required_sections:
    - 前置检查结论
    - 逐条实测明细
  writeback_rules: "遵循 {{writeback_mode}}"
multica_defaults:
  workspace: cloud
  agent: auto-test
---

1. 核对 {{env_url}} 上 {{module_scope}} 模块状态。
2. 对照计划 {{plan_id}} 逐条取证并按 {{writeback_mode}} 处理回填。
`
	draftDoc := `---
id: draft-sample
name: 草稿模板
status: draft
inputs:
  - name: target
    required: true
---
草稿步骤 {{target}}
`
	if err := os.WriteFile(filepath.Join(wfDir, "env-smoke.md"), []byte(verifiedDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wfDir, "draft-sample.md"), []byte(draftDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wfDir, "README.md"), []byte("# Workflows index"), 0o644); err != nil {
		t.Fatal(err)
	}

	kb, err := svc.CreateKnowledgeBase(ctx, CreateKnowledgeBaseInput{
		Name:       "TestKB",
		SourceType: "local_dir",
		Location:   kbDir,
	})
	if err != nil {
		t.Fatalf("CreateKnowledgeBase: %v", err)
	}

	wcfg := config.WorkflowTemplateSyncConfig{
		Enabled:               true,
		KnowledgeBaseID:       kb.ID,
		PathPrefix:            "Workflows/",
		RequireVerifiedStatus: true,
		HideBuiltinTemplates:  true,
	}
	if _, err := svc.UpdateSystemConfig(SystemConfigPatch{WorkflowTemplateSync: &wcfg}); err != nil {
		t.Fatalf("UpdateSystemConfig: %v", err)
	}

	syncRes, err := svc.SyncWorkflowTemplatesFromKB(ctx, false)
	if err != nil {
		t.Fatalf("SyncWorkflowTemplatesFromKB: %v", err)
	}
	if syncRes.Scanned != 2 || syncRes.Created != 2 || syncRes.VerifiedCount != 1 || syncRes.DraftCount != 1 {
		t.Fatalf("unexpected sync result: %+v", syncRes)
	}

	// Hidden builtins + verified-only filtering
	verifiedOnly, err := svc.ListWorkflowTemplatesWithOptions(ctx, WorkflowTemplateListOptions{
		IncludeUnverified: false,
		IncludeHidden:     false,
		Target:            "multica",
	})
	if err != nil {
		t.Fatalf("ListWorkflowTemplatesWithOptions: %v", err)
	}
	if len(verifiedOnly) != 1 || verifiedOnly[0].ID != "env-smoke" || !verifiedOnly[0].ReadOnly {
		t.Fatalf("expected only verified KB template env-smoke, got %+v", verifiedOnly)
	}

	// Readonly protection on KB templates
	if _, err := svc.UpdateWorkflowTemplate(ctx, "env-smoke", WorkflowTemplateInput{Name: "tampered"}); err == nil {
		t.Fatalf("expected UpdateWorkflowTemplate on readonly KB template to fail")
	}
	if err := svc.DeleteWorkflowTemplate(ctx, "env-smoke"); err == nil {
		t.Fatalf("expected DeleteWorkflowTemplate on readonly KB template to fail")
	}

	// Draft template blocked by verification gate
	_, issues, err := svc.ValidateAndRenderWorkflowTemplate(ctx, RenderWorkflowTemplateRequest{
		TemplateID: "draft-sample",
		Target:     "agent_direct",
		Inputs:     map[string]any{"target": "foo"},
	})
	if err == nil || len(issues) == 0 || issues[0].Code != "not_verified" {
		t.Fatalf("expected draft template to be rejected as not_verified, got err=%v issues=%+v", err, issues)
	}

	// Validation blocks missing required field and invalid regex/enum
	_, issues, err = svc.ValidateAndRenderWorkflowTemplate(ctx, RenderWorkflowTemplateRequest{
		TemplateID: "env-smoke",
		Target:     "multica",
		Inputs: map[string]any{
			"env_url":        "not-a-url",
			"writeback_mode": "invalid_enum",
		},
	})
	if err == nil || len(issues) < 3 {
		t.Fatalf("expected >=3 validation issues, got err=%v issues=%+v", err, issues)
	}

	// Valid input renders deterministic 5-section spec
	rendered, issues, err := svc.ValidateAndRenderWorkflowTemplate(ctx, RenderWorkflowTemplateRequest{
		TemplateID: "env-smoke",
		Target:     "multica",
		Inputs: map[string]any{
			"env_url":      "http://example.invalid:8080",
			"plan_id":      "PLAN-1",
			"module_scope": "告警中心",
		},
	})
	if err != nil || len(issues) != 0 {
		t.Fatalf("expected valid render, got err=%v issues=%+v", err, issues)
	}
	if rendered.Title != "告警中心 冒烟验证（计划 PLAN-1）" {
		t.Fatalf("unexpected rendered title: %q", rendered.Title)
	}
	if rendered.ConcurrencyLock != "ui:http://example.invalid:8080" {
		t.Fatalf("unexpected concurrency lock: %q", rendered.ConcurrencyLock)
	}
	for _, mustContain := range []string{
		"## 一、已校验输入参数",
		"## 二、强制前置就绪检查（Pre-flight Gate）",
		"## 三、执行护栏与并发约束",
		"## 四、标准执行流程",
		"## 五、固定输出与回填契约",
		"遵循 pass_only",
	} {
		if !strings.Contains(rendered.RenderedBody, mustContain) {
			t.Fatalf("rendered body missing %q:\n%s", mustContain, rendered.RenderedBody)
		}
	}

	// Prune deleted file on next sync
	if err := os.Remove(filepath.Join(wfDir, "draft-sample.md")); err != nil {
		t.Fatal(err)
	}
	syncRes2, err := svc.SyncWorkflowTemplatesFromKB(ctx, false)
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if syncRes2.Removed != 1 {
		t.Fatalf("expected 1 pruned template, got %+v", syncRes2)
	}

	// Test Multica dispatch integration with mock server
	var capturedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/workspaces":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": "ws-1", "name": "cloud", "slug": "cloud"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/agents":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": "ag-1", "name": "auto-test"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": "pr-1", "name": "DemoProj"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/issues":
			_ = json.NewDecoder(r.Body).Decode(&capturedBody)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         "iss-100",
				"identifier": "DEMO-100",
				"title":      capturedBody["title"],
				"status":     "todo",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Verify direct client dispatch
	mc := multica.New(multica.Config{
		ID:      "mc-1",
		Name:    "MockMultica",
		BaseURL: srv.URL,
		Secret:  "tok",
	})
	targets, err := mc.ListDispatchTargets(ctx, nil)
	if err != nil || len(targets) != 1 || len(targets[0].Agents) != 1 {
		t.Fatalf("ListDispatchTargets failed: err=%v targets=%+v", err, targets)
	}

	// Register connection & link to task, then dispatch via Service
	store, _, _ := svc.requireStore()
	if err := svc.secretStore.Set("conn_test_mc", "tok"); err != nil {
		t.Fatal(err)
	}
	_, err = store.CreateConnection(ctx, domain.IntegrationConnection{
		ID:        "conn-mc-1",
		Kind:      "agent_orchestrator",
		Driver:    "multica",
		Name:      "MockMultica",
		BaseURL:   srv.URL,
		AuthType:  "pat",
		SecretRef: "conn_test_mc",
		Enabled:   true,
	})
	if err != nil {
		t.Fatalf("CreateIntegrationConnection: %v", err)
	}
	task, err := svc.CreateTask(ctx, CreateTaskInput{Title: "Mock Parent Task", Status: "in_progress"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	dispRes, dispIssues, err := svc.DispatchWorkflowToOrchestrator(ctx, DispatchOrchestratorTaskRequest{
		TemplateID: "env-smoke",
		Inputs: map[string]any{
			"env_url":      "http://example.invalid:8080",
			"plan_id":      "PLAN-1",
			"module_scope": "告警中心",
		},
		TaskID: task.ID,
	})
	if err != nil || len(dispIssues) != 0 {
		t.Fatalf("DispatchWorkflowToOrchestrator failed: err=%v issues=%+v", err, dispIssues)
	}
	if dispRes.Dispatched.ExternalKey != "DEMO-100" || dispRes.ExternalID == "" {
		t.Fatalf("unexpected dispatch result: %+v", dispRes)
	}
	if capturedBody["assignee_id"] != "ag-1" || capturedBody["assignee_type"] != "agent" {
		t.Fatalf("expected multica_defaults agent resolved to ag-1, got %+v", capturedBody)
	}
	subs, err := svc.ListTaskSubtasks(ctx, task.ID)
	if err != nil || len(subs) == 0 {
		t.Fatalf("expected dispatched external run to sync deterministic subtask, err=%v subs=%+v", err, subs)
	}
}

func TestCreateAutoRunFromTemplateMixedBatchAndEnvLock(t *testing.T) {
	ctx := context.Background()
	svc := setupAutoLinkTestService(t)

	kbDir := t.TempDir()
	wfDir := filepath.Join(kbDir, "Workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tplDoc := `---
id: bugfix-batch-test
name: 缺陷修复测试模板
status: current
verification_status: verified
targets:
  - agent_direct
  - multica
  - lagrangian_runner
title_template: "缺陷修复｜{{issue_key}} {{defect_summary}}（基线 {{base_branch}}）"
inputs:
  - name: issue_key
    label: 工单编号
    type: string
    required: true
  - name: base_branch
    label: 基线分支
    type: string
    required: true
  - name: test_env_web
    label: 测试环境白屏地址
    type: string
    required: true
    pattern: "^https?://.+"
  - name: defect_summary
    label: 缺陷现象简述
    type: string
    required: false
guardrails:
  concurrency_lock: "env:{{test_env_web}}"
runner_defaults:
  workspace_mode: worktree
  max_diff_files: 60
  max_diff_lines: 5000
  timeout_sec: 7200
  delivery_policy: auto_push_branch
  steps:
    - id: step-reproduce
      name: 环境复现
      kind: agent_prompt
      prompt: "复现 {{issue_key}} 于 {{test_env_web}}"
      require_env_lock: true
      on_failure: abort
      enabled: true
    - id: step-fix
      name: 架构契合修复
      kind: agent_prompt
      prompt: "修复 {{issue_key}}（{{defect_summary}}）"
      on_failure: abort
      enabled: true
    - id: step-retest
      name: 换镜像重测
      kind: agent_prompt
      prompt: "验证 {{issue_key}}"
      require_env_lock: true
      on_failure: abort
      enabled: true
  edges:
    - id: e1
      from: step-reproduce
      to: step-fix
      kind: always
    - id: e2
      from: step-fix
      to: step-retest
      kind: always
    - id: e3
      from: step-retest
      to: step-fix
      kind: on_failure
      is_loop: true
      max_iterations: 3
      on_limit: ask_human
---

# 缺陷修复测试模板

执行修复 {{issue_key}}。
`
	if err := os.WriteFile(filepath.Join(wfDir, "bugfix-batch-test.md"), []byte(tplDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	kb, err := svc.CreateKnowledgeBase(ctx, CreateKnowledgeBaseInput{
		Name:       "BatchKB",
		SourceType: "local_dir",
		Location:   kbDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	wcfg := config.WorkflowTemplateSyncConfig{
		Enabled:               true,
		KnowledgeBaseID:       kb.ID,
		PathPrefix:            "Workflows/",
		RequireVerifiedStatus: true,
	}
	if _, err := svc.UpdateSystemConfig(SystemConfigPatch{WorkflowTemplateSync: &wcfg}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SyncWorkflowTemplatesFromKB(ctx, false); err != nil {
		t.Fatal(err)
	}

	// Verify YAML tags on WorkflowStep and WorkflowEdge parsed cleanly
	store, _, _ := svc.requireStore()
	savedTpl, err := store.GetWorkflowTemplate(ctx, "bugfix-batch-test")
	if err != nil {
		t.Fatal(err)
	}
	if len(savedTpl.Steps) != 3 || !savedTpl.Steps[0].RequireEnvLock || savedTpl.Steps[1].RequireEnvLock || !savedTpl.Steps[2].RequireEnvLock {
		t.Fatalf("expected require_env_lock preserved on steps 0 & 2, got %+v", savedTpl.Steps)
	}
	if savedTpl.Steps[0].OnFailure != "abort" {
		t.Fatalf("expected on_failure=abort, got %q", savedTpl.Steps[0].OnFailure)
	}
	if len(savedTpl.Edges) != 3 || !savedTpl.Edges[2].IsLoop || savedTpl.Edges[2].MaxIterations != 3 || savedTpl.Edges[2].OnLimit != "ask_human" {
		t.Fatalf("expected edge YAML fields preserved, got %+v", savedTpl.Edges)
	}

	task, err := svc.CreateTask(ctx, CreateTaskInput{Title: "PROJ 缺陷修复批次", Status: "in_progress"})
	if err != nil {
		t.Fatal(err)
	}

	// Atomic validation failure: item #2 missing issue_key must create 0 runs
	_, badIssues, err := svc.CreateAutoRunFromTemplate(ctx, CreateAutoRunFromTemplateRequest{
		TemplateID: "bugfix-batch-test",
		TaskID:     task.ID,
		Inputs: map[string]any{
			"base_branch":  "dev-4.2.0",
			"test_env_web": "http://example-host:21080",
		},
		BatchItems: []map[string]any{
			{"issue_key": "DEMO-101"},
			{"defect_summary": "缺少工单号"},
		},
	})
	if err == nil || len(badIssues) == 0 || !strings.Contains(badIssues[0].Message, "第 2 条") {
		t.Fatalf("expected atomic batch validation failure on item 2, got err=%v issues=%+v", err, badIssues)
	}
	runsAfterFail, err := store.ListAutoRuns(ctx, "", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(runsAfterFail) != 0 {
		t.Fatalf("expected 0 runs after failed batch validation, got %d", len(runsAfterFail))
	}

	// Mixed batch: 1 real Jira issue (no summary) + 2 no-issue items with distinct summaries
	res, issues, err := svc.CreateAutoRunFromTemplate(ctx, CreateAutoRunFromTemplateRequest{
		TemplateID: "bugfix-batch-test",
		TaskID:     task.ID,
		Inputs: map[string]any{
			"base_branch":  "dev-4.2.0",
			"test_env_web": "http://example-host:21080",
		},
		BatchItems: []map[string]any{
			{"issue_key": "DEMO-101"},
			{"issue_key": "PROJ-000", "defect_summary": "告警列表分页错乱"},
			{"issue_key": "PROJ-000", "defect_summary": "报告导出乱码"},
		},
	})
	if err != nil || len(issues) != 0 {
		t.Fatalf("expected mixed batch creation success, got err=%v issues=%+v", err, issues)
	}
	if res.BatchID == "" || res.BatchMode != "parallel" || res.BatchCount != 3 || len(res.Items) != 3 {
		t.Fatalf("unexpected batch metadata: id=%q mode=%q count=%d items=%d", res.BatchID, res.BatchMode, res.BatchCount, len(res.Items))
	}
	if res.Items[0].Rendered.Title != "缺陷修复｜DEMO-101（基线 dev-4.2.0）" {
		t.Fatalf("unexpected title for Jira item with omitted summary: %q", res.Items[0].Rendered.Title)
	}
	if res.Items[1].Rendered.Title != "缺陷修复｜PROJ-000 告警列表分页错乱（基线 dev-4.2.0）" {
		t.Fatalf("unexpected title for -000 item 1: %q", res.Items[1].Rendered.Title)
	}
	if res.Items[2].Rendered.Title != "缺陷修复｜PROJ-000 报告导出乱码（基线 dev-4.2.0）" {
		t.Fatalf("unexpected title for -000 item 2: %q", res.Items[2].Rendered.Title)
	}
	for i, it := range res.Items {
		c := it.Run.Run.Contract
		if c.BatchID != res.BatchID || c.BatchMode != "parallel" {
			t.Fatalf("item %d missing batch metadata: %+v", i, c)
		}
		if c.TargetEnv != "env:http://example-host:21080" {
			t.Fatalf("item %d unexpected TargetEnv: %q", i, c.TargetEnv)
		}
		if len(c.Steps) != 3 || !c.Steps[0].RequireEnvLock || !c.Steps[2].RequireEnvLock {
			t.Fatalf("item %d missing interpolated env-locked steps: %+v", i, c.Steps)
		}
		if strings.Contains(c.Steps[0].Prompt, "{{issue_key}}") {
			t.Fatalf("item %d step prompt not interpolated: %q", i, c.Steps[0].Prompt)
		}
		if len(c.Edges) != 3 || !c.Edges[2].IsLoop {
			t.Fatalf("item %d missing edges: %+v", i, c.Edges)
		}
	}
}


func TestCreateAutoRunFromTemplateScheduling(t *testing.T) {
	ctx := context.Background()
	svc := setupAutoLinkTestService(t)

	kbDir := t.TempDir()
	wfDir := filepath.Join(kbDir, "Workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tplDoc := `---
id: sched-contract-test
name: 定时契约测试模板
status: current
verification_status: verified
targets:
  - lagrangian_runner
title_template: "定时巡检｜{{scope}}"
inputs:
  - name: scope
    label: 检查范围
    type: string
    required: true
guardrails:
  concurrency_lock: "env:{{scope}}"
runner_defaults:
  workspace_mode: readonly
  steps:
    - id: s1
      name: 执行巡检
      kind: agent_prompt
      prompt: "检查 {{scope}}"
      on_failure: abort
      enabled: true
---
巡检范围：{{scope}}
`
	if err := os.WriteFile(filepath.Join(wfDir, "sched-contract-test.md"), []byte(tplDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	kb, err := svc.CreateKnowledgeBase(ctx, CreateKnowledgeBaseInput{
		Name:       "SchedKB",
		SourceType: "local_dir",
		Location:   kbDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	wcfg := config.WorkflowTemplateSyncConfig{
		Enabled:               true,
		KnowledgeBaseID:       kb.ID,
		PathPrefix:            "Workflows/",
		RequireVerifiedStatus: true,
	}
	if _, err := svc.UpdateSystemConfig(SystemConfigPatch{WorkflowTemplateSync: &wcfg}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SyncWorkflowTemplatesFromKB(ctx, false); err != nil {
		t.Fatal(err)
	}

	task, err := svc.CreateTask(ctx, CreateTaskInput{Title: "定时任务容器", Status: "in_progress"})
	if err != nil {
		t.Fatal(err)
	}

	// 1) schedule_mode = window preserves schedule_window
	winRes, issues, err := svc.CreateAutoRunFromTemplate(ctx, CreateAutoRunFromTemplateRequest{
		TemplateID:     "sched-contract-test",
		TaskID:         task.ID,
		Inputs:         map[string]any{"scope": "staging"},
		ScheduleMode:   "window",
		ScheduleWindow: "23:30-06:30",
	})
	if err != nil || len(issues) != 0 {
		t.Fatalf("window dispatch failed: err=%v issues=%+v", err, issues)
	}
	if winRes.Run.Run.ScheduleMode != "window" || winRes.Run.Run.ScheduleWindow != "23:30-06:30" {
		t.Fatalf("expected window schedule persisted, got mode=%q window=%q", winRes.Run.Run.ScheduleMode, winRes.Run.Run.ScheduleWindow)
	}

	// 2) schedule_mode = scheduled rejects missing scheduled_at, accepts RFC3339
	_, missIssues, err := svc.CreateAutoRunFromTemplate(ctx, CreateAutoRunFromTemplateRequest{
		TemplateID:   "sched-contract-test",
		TaskID:       task.ID,
		Inputs:       map[string]any{"scope": "staging"},
		ScheduleMode: "scheduled",
	})
	if err == nil || len(missIssues) == 0 || missIssues[0].Field != "scheduled_at" {
		t.Fatalf("expected scheduled_at validation issue, got err=%v issues=%+v", err, missIssues)
	}

	schedRes, issues, err := svc.CreateAutoRunFromTemplate(ctx, CreateAutoRunFromTemplateRequest{
		TemplateID:   "sched-contract-test",
		TaskID:       task.ID,
		Inputs:       map[string]any{"scope": "staging"},
		ScheduleMode: "scheduled",
		ScheduledAt:  "2026-12-31T23:00:00+08:00",
	})
	if err != nil || len(issues) != 0 {
		t.Fatalf("scheduled dispatch failed: err=%v issues=%+v", err, issues)
	}
	if schedRes.Run.Run.ScheduleMode != "scheduled" || schedRes.Run.Run.ScheduledAt == nil {
		t.Fatalf("expected scheduled run persisted, got mode=%q scheduled_at=%v", schedRes.Run.Run.ScheduleMode, schedRes.Run.Run.ScheduledAt)
	}

	// 3) schedule_mode = cron creates AutoRunSchedule with rendered contract and does NOT immediately enqueue a run
	store, _, _ := svc.requireStore()
	beforeRuns, err := store.ListAutoRuns(ctx, "", "", 50)
	if err != nil {
		t.Fatal(err)
	}

	cronRes, issues, err := svc.CreateAutoRunFromTemplate(ctx, CreateAutoRunFromTemplateRequest{
		TemplateID:    "sched-contract-test",
		TaskID:        task.ID,
		Inputs:        map[string]any{"scope": "prod-check"},
		RepoPath:      "/tmp/demo-repo",
		BaseBranch:    "main",
		ScheduleMode:  "cron",
		CronExpr:      "0 2 * * *",
		ScheduleName:  "每日凌晨契约巡检",
		OverlapPolicy: "skip_if_running",
	})
	if err != nil || len(issues) != 0 {
		t.Fatalf("cron dispatch failed: err=%v issues=%+v", err, issues)
	}
	if cronRes.Schedule == nil || len(cronRes.Schedules) != 1 {
		t.Fatalf("expected 1 created schedule, got %+v", cronRes)
	}
	sc := cronRes.Schedule
	if sc.Name != "每日凌晨契约巡检" || sc.CronExpr != "0 2 * * *" || sc.TemplateID != "sched-contract-test" {
		t.Fatalf("unexpected schedule metadata: %+v", sc)
	}
	if sc.Contract.TargetEnv != "env:prod-check" || len(sc.Contract.Steps) != 1 || sc.Contract.Steps[0].Prompt != "检查 prod-check" {
		t.Fatalf("expected rendered steps and target_env on schedule contract, got %+v", sc.Contract)
	}
	if len(sc.Contract.Repos) != 1 || sc.Contract.Repos[0].RepoPath != "/tmp/demo-repo" || sc.Contract.Repos[0].BaseBranch != "main" {
		t.Fatalf("expected repo target on schedule contract, got %+v", sc.Contract.Repos)
	}

	afterRuns, err := store.ListAutoRuns(ctx, "", "", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(afterRuns) != len(beforeRuns) {
		t.Fatalf("cron creation should not enqueue immediate run: before=%d after=%d", len(beforeRuns), len(afterRuns))
	}

	// Triggering the created schedule enqueues a real AutoRun carrying the rendered contract
	triggered, err := svc.TriggerAutoRunSchedule(ctx, sc.ID, "manual")
	if err != nil {
		t.Fatalf("TriggerAutoRunSchedule failed: %v", err)
	}
	if triggered.Run.Contract.TargetEnv != "env:prod-check" || len(triggered.Run.Contract.Steps) != 1 {
		t.Fatalf("triggered run missing contract steps/env: %+v", triggered.Run.Contract)
	}
}
