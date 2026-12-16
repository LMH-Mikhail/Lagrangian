package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lagrangian-dev/lagrangian/internal/core"
	"github.com/lagrangian-dev/lagrangian/internal/platform/paths"
	"github.com/lagrangian-dev/lagrangian/internal/platform/secrets"
)

func setupTestMCPGateway(t *testing.T) (*Gateway, *core.Service) {
	t.Helper()
	home := t.TempDir()
	layout, err := paths.Resolve(home)
	if err != nil {
		t.Fatalf("paths.Resolve: %v", err)
	}
	secStore, err := secrets.Open(layout.SecretsDir)
	if err != nil {
		t.Fatalf("secrets.Open: %v", err)
	}
	svc, err := core.NewService(layout, layout.ConfigFile, secStore)
	if err != nil {
		t.Fatalf("core.NewService: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	if _, err := svc.InitSetup(core.SetupInitInput{
		Mode:        "standalone",
		Port:        19000,
		AuthEnabled: false,
	}); err != nil {
		t.Fatalf("InitSetup: %v", err)
	}
	return NewGateway(svc), svc
}

func callMCPToolForTest(t *testing.T, gw *Gateway, allowWrite bool, name string, args map[string]any) (string, bool) {
	t.Helper()
	params, _ := json.Marshal(map[string]any{"name": name, "arguments": args})
	ctx := WithAllowWrite(context.Background(), allowWrite)
	resp, ok := gw.HandleRequest(ctx, JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage(`1`),
		Method:  "tools/call",
		Params:  params,
	})
	if !ok {
		t.Fatalf("expected response for %s", name)
	}
	if resp.Error != nil {
		t.Fatalf("unexpected RPC error for %s: %+v", name, resp.Error)
	}
	resMap, _ := resp.Result.(map[string]any)
	isErr, _ := resMap["isError"].(bool)
	contents, _ := resMap["content"].([]map[string]any)
	text := ""
	if len(contents) > 0 {
		text, _ = contents[0]["text"].(string)
	}
	return text, isErr
}

func TestMCPKnowledgeNameResolutionDocsAndProgressStepKey(t *testing.T) {
	gw, svc := setupTestMCPGateway(t)
	ctx := context.Background()

	// Create a local knowledge base with Rule/ and 00-索引/
	kbDir := filepath.Join(t.TempDir(), "DevKnowledge")
	if err := os.MkdirAll(filepath.Join(kbDir, "Rule"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(kbDir, "Rule", "规范.md"), []byte("# 开发规范\n内容"), 0o644); err != nil {
		t.Fatalf("write rule: %v", err)
	}
	if err := os.WriteFile(filepath.Join(kbDir, "README.md"), []byte("# DevKnowledge\n总入口"), 0o644); err != nil {
		t.Fatalf("write readme: %v", err)
	}
	if _, err := svc.CreateKnowledgeBase(ctx, core.CreateKnowledgeBaseInput{
		Name:       "开发知识库",
		SourceType: "local_dir",
		Location:   kbDir,
	}); err != nil {
		t.Fatalf("CreateKnowledgeBase: %v", err)
	}

	// 1. ToolCatalog includes all 30 tools when allowWrite=true (including Wiki, Subtask/LiveState & WorkflowTemplate tools)
	tools := gw.ToolCatalog(true)
	if len(tools) != 30 {
		t.Fatalf("expected 30 MCP tools when allowWrite=true, got %d", len(tools))
	}
	roTools := gw.ToolCatalog(false)
	var sawWikiSearch, sawWikiCreate bool
	for _, tl := range roTools {
		if tl.Name == "lagrangian_wiki_search" {
			sawWikiSearch = true
		}
		if tl.Name == "lagrangian_wiki_create_page" {
			sawWikiCreate = true
		}
	}
	if !sawWikiSearch || sawWikiCreate {
		t.Fatalf("expected read-only catalog to include wiki_search and exclude wiki_create_page")
	}

	// 2. List docs using Chinese KB name + prefix filter
	text, isErr := callMCPToolForTest(t, gw, false, "lagrangian_list_knowledge_docs", map[string]any{
		"base_id": "开发知识库",
		"prefix":  "Rule/",
	})
	if isErr || !strings.Contains(text, "Rule/规范.md") || strings.Contains(text, "README.md") {
		t.Fatalf("unexpected list docs output: isErr=%v text=%s", isErr, text)
	}

	// 3. Save doc using repo directory name ("DevKnowledge") and read back
	text, isErr = callMCPToolForTest(t, gw, true, "lagrangian_save_knowledge_doc", map[string]any{
		"base_id": "DevKnowledge",
		"path":    "ProductA/2026-12-08-测试功能.md",
		"content": "# 测试功能\n完成联调",
	})
	if isErr || !strings.Contains(text, "ProductA/2026-12-08-测试功能.md") {
		t.Fatalf("save doc failed: isErr=%v text=%s", isErr, text)
	}

	// 4. Sync KB by name
	text, isErr = callMCPToolForTest(t, gw, false, "lagrangian_sync_knowledge_base", map[string]any{
		"base_id": "开发知识库",
	})
	if isErr || !strings.Contains(text, "开发知识库") {
		t.Fatalf("sync kb failed: isErr=%v text=%s", isErr, text)
	}

	// 5. MCP lagrangian_add_progress with step_key is idempotent and appends decision/next_step
	task, err := svc.CreateTask(ctx, core.CreateTaskInput{Title: "MCP 进展测试", Status: "in_progress"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	_, isErr = callMCPToolForTest(t, gw, true, "lagrangian_add_progress", map[string]any{
		"task_id":   task.ID,
		"title":     "完成接口联调",
		"body":      "已完成核心逻辑",
		"decision":  "采用幂等键去重",
		"next_step": "回归单测",
		"step_key":  "api-v1",
	})
	if isErr {
		t.Fatalf("first add_progress failed")
	}
	_, isErr = callMCPToolForTest(t, gw, true, "lagrangian_add_progress", map[string]any{
		"task_id":  task.ID,
		"title":    "完成接口联调（已通过测试）",
		"body":     "全部单测通过",
		"step_key": "api-v1",
	})
	if isErr {
		t.Fatalf("second add_progress failed")
	}
	detail, err := svc.GetTaskDetail(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTaskDetail: %v", err)
	}
	if len(detail.Progress) != 1 || detail.Progress[0].Source != "mcp" || detail.Progress[0].Title != "完成接口联调（已通过测试）" {
		t.Fatalf("expected 1 idempotent mcp progress entry, got %+v", detail.Progress)
	}

	// 6. MCP lagrangian_upload_task_attachment supports UTF-8 content bound to progress_id and base64 binary
	progressID := detail.Progress[0].ID
	text, isErr = callMCPToolForTest(t, gw, true, "lagrangian_upload_task_attachment", map[string]any{
		"task_id":     task.ID,
		"progress_id": progressID,
		"filename":    "target_architecture.md",
		"content":     "# 目标架构\n核心分层设计",
	})
	if isErr || !strings.Contains(text, "target_architecture.md") {
		t.Fatalf("upload text attachment failed: isErr=%v text=%s", isErr, text)
	}
	var mdAtt struct {
		ID         string `json:"id"`
		ProgressID string `json:"progress_id"`
		MimeType   string `json:"mime_type"`
	}
	if err := json.Unmarshal([]byte(text), &mdAtt); err != nil {
		t.Fatalf("unmarshal mdAtt: %v", err)
	}
	if mdAtt.ID == "" || mdAtt.ProgressID != progressID || !strings.Contains(mdAtt.MimeType, "text/markdown") {
		t.Fatalf("unexpected md attachment metadata: %+v", mdAtt)
	}

	binPayload := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
	text, isErr = callMCPToolForTest(t, gw, true, "lagrangian_upload_task_attachment", map[string]any{
		"task_id":        task.ID,
		"filename":       "preview.png",
		"content_base64": base64.StdEncoding.EncodeToString(binPayload),
	})
	if isErr || !strings.Contains(text, "preview.png") {
		t.Fatalf("upload base64 attachment failed: isErr=%v text=%s", isErr, text)
	}
	var pngAtt struct {
		ID       string `json:"id"`
		MimeType string `json:"mime_type"`
	}
	if err := json.Unmarshal([]byte(text), &pngAtt); err != nil {
		t.Fatalf("unmarshal pngAtt: %v", err)
	}
	_, pngPath, err := svc.GetAttachment(ctx, pngAtt.ID)
	if err != nil {
		t.Fatalf("GetAttachment: %v", err)
	}
	gotBytes, err := os.ReadFile(pngPath)
	if err != nil || string(gotBytes) != string(binPayload) {
		t.Fatalf("uploaded binary mismatch: err=%v len=%d", err, len(gotBytes))
	}

	// Delete one attachment via MCP
	text, isErr = callMCPToolForTest(t, gw, true, "lagrangian_delete_task_attachment", map[string]any{
		"task_id":       task.ID,
		"attachment_id": pngAtt.ID,
	})
	if isErr || !strings.Contains(text, `"deleted": true`) {
		t.Fatalf("delete attachment failed: isErr=%v text=%s", isErr, text)
	}
	detail, err = svc.GetTaskDetail(ctx, task.ID)
	if err != nil || len(detail.Attachments) != 1 || detail.Attachments[0].ID != mdAtt.ID {
		t.Fatalf("expected 1 remaining attachment, err=%v got=%+v", err, detail.Attachments)
	}

	// 7. MCP lagrangian_delete_knowledge_doc deletes file from disk and removes from doc list & FTS5 search
	text, isErr = callMCPToolForTest(t, gw, true, "lagrangian_delete_knowledge_doc", map[string]any{
		"base_id": "DevKnowledge",
		"path":    "ProductA/2026-12-08-测试功能.md",
	})
	if isErr || !strings.Contains(text, `"deleted": true`) {
		t.Fatalf("delete knowledge doc failed: isErr=%v text=%s", isErr, text)
	}
	if _, err := os.Stat(filepath.Join(kbDir, "ProductA", "2026-12-08-测试功能.md")); !os.IsNotExist(err) {
		t.Fatalf("expected knowledge doc file deleted on disk, stat err=%v", err)
	}
	text, isErr = callMCPToolForTest(t, gw, false, "lagrangian_list_knowledge_docs", map[string]any{
		"base_id": "DevKnowledge",
	})
	if isErr || strings.Contains(text, "ProductA/2026-12-08-测试功能.md") {
		t.Fatalf("expected deleted doc absent from list, text=%s", text)
	}
}
