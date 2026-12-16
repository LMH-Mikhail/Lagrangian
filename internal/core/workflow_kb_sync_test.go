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
			"env_url":      "http://10.0.0.1:8080",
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
	if rendered.ConcurrencyLock != "ui:http://10.0.0.1:8080" {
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
			"env_url":      "http://10.0.0.1:8080",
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
