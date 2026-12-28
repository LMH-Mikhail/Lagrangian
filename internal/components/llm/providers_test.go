package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

func TestOpenAICompatReasoningExhaustionRetriesWithHigherMaxTokens(t *testing.T) {
	var seenMaxTokens []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			MaxTokens int `json:"max_tokens"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		seenMaxTokens = append(seenMaxTokens, body.MaxTokens)
		w.Header().Set("Content-Type", "application/json")
		if len(seenMaxTokens) == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"finish_reason": "length",
					"message": map[string]any{
						"content":           "#",
						"reasoning_content": "very long chain of thought...",
					},
				}},
				"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": body.MaxTokens, "total_tokens": 100 + body.MaxTokens},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"finish_reason": "stop",
				"message": map[string]any{
					"content":           "# 晚间工作小结\n\n今日完成两项修复并通过验证。",
					"reasoning_content": "concise reasoning",
				},
			}},
		})
	}))
	defer srv.Close()

	p, err := NewProvider(domain.LLMProfile{
		Name:      "Test-Reasoning",
		Driver:    "openai_compat",
		BaseURL:   srv.URL,
		Model:     "glm-test",
		MaxTokens: 2048,
	}, "test-key")
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	out, err := p.Generate(context.Background(), "生成报告", components.GenerateOptions{MaxTokens: 2048})
	if err != nil {
		t.Fatalf("expected retry to succeed, got err: %v", err)
	}
	if len(seenMaxTokens) != 2 || seenMaxTokens[0] != 2048 || seenMaxTokens[1] != 8192 {
		t.Fatalf("expected attempts with max_tokens [2048, 8192], got %v", seenMaxTokens)
	}
	if out != "# 晚间工作小结\n\n今日完成两项修复并通过验证。" {
		t.Fatalf("unexpected output: %q", out)
	}
}

func TestOpenAICompatReasoningExhaustionReturnsErrorWhenRetryAlsoEmpty(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"finish_reason": "length",
				"message": map[string]any{
					"content":           "#",
					"reasoning_content": "still thinking...",
				},
			}},
		})
	}))
	defer srv.Close()

	p, err := NewProvider(domain.LLMProfile{
		Name:      "Test-Exhausted",
		Driver:    "openai_compat",
		BaseURL:   srv.URL,
		Model:     "glm-test",
		MaxTokens: 2048,
	}, "test-key")
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	out, err := p.Generate(context.Background(), "生成报告", components.GenerateOptions{})
	if err == nil {
		t.Fatalf("expected error when both attempts exhausted reasoning without content, got out=%q", out)
	}
	if calls != 2 {
		t.Fatalf("expected 2 attempts (initial + 1 retry), got %d", calls)
	}
}

func TestCLIProviderChatWithTools_ProtocolAndFallbacks(t *testing.T) {
	tools := []components.ToolDefinition{
		{
			Name:        "query_tasks",
			Description: "查询任务列表",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"status": map[string]any{"type": "string"},
				},
			},
		},
	}

	// 1. Verify cliProvider implements ToolCallingLLMProvider and parses fenced JSON tool calls via real shell command
	p, err := NewProvider(domain.LLMProfile{
		Name:            "CLI-Tool-Test",
		Driver:          "cli_command",
		CommandTemplate: "sh -c 'cat >/dev/null; printf \"\\`\\`\\`json\\n{\\\"tool_calls\\\":[{\\\"name\\\":\\\"query_tasks\\\",\\\"arguments\\\":{\\\"status\\\":\\\"in_progress\\\"}}]}\\n\\`\\`\\`\"'",
		TimeoutSec:      10,
	}, "")
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	tcProv, ok := p.(components.ToolCallingLLMProvider)
	if !ok {
		t.Fatalf("expected cliProvider to implement ToolCallingLLMProvider")
	}

	resp, err := tcProv.ChatWithTools(context.Background(), []components.ChatMessage{
		{Role: "system", Content: "你是工作台助手"},
		{Role: "user", Content: "查一下进行中的任务"},
	}, tools, components.GenerateOptions{})
	if err != nil {
		t.Fatalf("ChatWithTools failed: %v", err)
	}
	if resp.FinishReason != "tool_calls" || len(resp.ToolCalls) != 1 {
		t.Fatalf("expected 1 tool call, got %+v", resp)
	}
	if resp.ToolCalls[0].Name != "query_tasks" || resp.ToolCalls[0].Arguments != `{"status":"in_progress"}` {
		t.Fatalf("unexpected tool call: %+v", resp.ToolCalls[0])
	}

	// 2. Verify agy --output-format json envelope unwrapping (structured_output & response)
	agyEnvelope := `{"conversation_id":"c1","status":"SUCCESS","response":"{\"tool_calls\":[{\"name\":\"query_tasks\",\"arguments\":\"{\\\"status\\\":\\\"queued\\\"}\"}]}"}`
	parsedAgy := parseCLIToolChatResponse(agyEnvelope, tools)
	if len(parsedAgy.ToolCalls) != 1 || parsedAgy.ToolCalls[0].Name != "query_tasks" || parsedAgy.ToolCalls[0].Arguments != `{"status":"queued"}` {
		t.Fatalf("failed to unwrap agy json envelope: %+v", parsedAgy)
	}

	// 3. Verify final content JSON response after tool result
	finalResp := parseCLIToolChatResponse(`{"content":"当前共有 2 条进行中任务。"}`, tools)
	if finalResp.FinishReason != "stop" || len(finalResp.ToolCalls) != 0 || finalResp.Content != "当前共有 2 条进行中任务。" {
		t.Fatalf("unexpected final content parse: %+v", finalResp)
	}

	// 4. Verify unknown tool names are rejected and plain-text replies fall back cleanly
	hallucinated := parseCLIToolChatResponse(`{"tool_calls":[{"name":"delete_everything","arguments":{}}]}`, tools)
	if len(hallucinated.ToolCalls) != 0 {
		t.Fatalf("expected unknown tool name filtered out, got %+v", hallucinated.ToolCalls)
	}
	plain := parseCLIToolChatResponse("你好，目前没有待办任务。", tools)
	if plain.FinishReason != "stop" || plain.Content != "你好，目前没有待办任务。" {
		t.Fatalf("expected plain text fallback, got %+v", plain)
	}
}

func TestFormatCompactCLITools_PreservesEnumsAndReducesSize(t *testing.T) {
	tools := []components.ToolDefinition{
		{
			Name:        "manage_agent_threads",
			Description: "管理 AI 对话历史：查询对话列表、查看详情、同步与关联任务。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":  map[string]any{"type": "string", "enum": []string{"list", "detail", "sync_local"}, "description": "操作类型说明"},
					"ignored": map[string]any{"type": "string", "enum": []string{"exclude", "only", "all"}, "description": "忽略状态"},
					"search":  map[string]any{"type": "string", "description": "关键词过滤"},
				},
				"required": []string{"action"},
			},
		},
	}
	compact := formatCompactCLITools(tools)
	rawJSON, _ := json.Marshal(tools)
	if len(compact) >= len(rawJSON) {
		t.Fatalf("expected compact tool catalog (%dB) to be smaller than raw JSON (%dB): %s", len(compact), len(rawJSON), compact)
	}
	if want := "manage_agent_threads(action*[list|detail|sync_local], ignored[exclude|only|all], search)"; !bytesContains(compact, want) {
		t.Fatalf("compact output missing expected signature %q, got:\n%s", want, compact)
	}
}

func TestCLIProviderStreamJSON_PersistentSessionDeltaAndCancel(t *testing.T) {
	t.Cleanup(CloseCLIStreamPools)

	// Verify template detection & flag cleanup
	if !isStreamJSONCLITemplate(`agy --input-format stream-json --output-format stream-json --model {{model}} --disable-slash-commands`) {
		t.Fatalf("expected stream-json template to be detected")
	}
	bin, args, _, err := resolveStreamJSONCommand(`agy -p "{{prompt}}" --input-format stream-json --output-format stream-json --model {{model}}`, "gemini-4-hydrogen-high")
	if err != nil || bin != "agy" {
		t.Fatalf("resolveStreamJSONCommand failed: bin=%q args=%v err=%v", bin, args, err)
	}
	for _, a := range args {
		if a == "-p" || a == "{{prompt}}" {
			t.Fatalf("expected -p {{prompt}} stripped in stream-json mode, got args=%v", args)
		}
	}

	// Build a real persistent NDJSON mock CLI script in t.TempDir()
	dir := t.TempDir()
	scriptPath := dir + "/mock_stream_cli.py"
	script := `#!/usr/bin/env python3
import json, os, sys, time

pid = os.getpid()
print(json.dumps({"event": "init", "conversation_id": f"conv-{pid}", "init": {"model": "mock"}}), flush=True)
turn = 0
for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    msg = json.loads(line)
    content = msg.get("message", {}).get("content", "")
    if "SLEEP_FOREVER" in content:
        time.sleep(30)
        continue
    turn += 1
    if turn == 1:
        resp = json.dumps({"tool_calls": [{"name": "query_tasks", "arguments": {"status": "in_progress"}}]})
    else:
        has_tool_res = "[TOOL_RESULT name=query_tasks" in content
        has_full_sys = "# 系统指令" in content
        resp = json.dumps({"content": f"pid={pid} turn={turn} delta_ok={has_tool_res and not has_full_sys}"})
    print(json.dumps({"event": "step_update", "step_update": {"state": "ACTIVE", "step_type": "agent_response", "text_delta": "..."}}), flush=True)
    print(json.dumps({"event": "result", "result": {"status": "SUCCESS", "conversation_id": f"conv-{pid}", "response": resp, "num_turns": turn}}), flush=True)
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock script: %v", err)
	}

	prof := domain.LLMProfile{
		ID:              "llm-stream-test",
		Name:            "Mock-Stream-CLI",
		Driver:          "cli_command",
		Model:           "mock-model",
		CommandTemplate: "python3 " + scriptPath + " --input-format stream-json --output-format stream-json --model {{model}}",
		TimeoutSec:      15,
		Enabled:         true,
	}

	// Pre-warm standby worker
	WarmCLIProfile(prof)
	time.Sleep(250 * time.Millisecond)

	prov, err := NewProvider(prof, "")
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	tcProv := prov.(components.ToolCallingLLMProvider)
	tools := []components.ToolDefinition{{Name: "query_tasks", Description: "查任务"}}

	sessCtx, closeSess := WithCLISession(context.Background())
	defer closeSess()

	// Round 1: full prompt on pre-warmed worker
	msgs := []components.ChatMessage{{Role: "user", Content: "查任务"}}
	r1, err := tcProv.ChatWithTools(sessCtx, msgs, tools, components.GenerateOptions{System: "系统规则"})
	if err != nil {
		t.Fatalf("round 1 failed: %v", err)
	}
	if len(r1.ToolCalls) != 1 || r1.ToolCalls[0].Name != "query_tasks" {
		t.Fatalf("unexpected round 1 resp: %+v", r1)
	}

	// Round 2: incremental delta on the exact same warm PID (turn=2, delta_ok=True)
	msgs = append(msgs,
		components.ChatMessage{Role: "assistant", ToolCalls: r1.ToolCalls},
		components.ChatMessage{Role: "tool", ToolCallID: r1.ToolCalls[0].ID, ToolName: "query_tasks", Content: `{"count":2}`},
	)
	r2, err := tcProv.ChatWithTools(sessCtx, msgs, tools, components.GenerateOptions{System: "系统规则"})
	if err != nil {
		t.Fatalf("round 2 failed: %v", err)
	}
	if !bytesContains(r2.Content, "turn=2") || !bytesContains(r2.Content, "delta_ok=True") {
		t.Fatalf("expected same worker turn=2 with delta_ok=True, got: %q", r2.Content)
	}
	closeSess()

	// Cancellation test (/stop kills blocked stream worker promptly)
	cancelCtx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, cerr := prov.Generate(cancelCtx, "SLEEP_FOREVER", components.GenerateOptions{})
	if cerr == nil {
		t.Fatalf("expected cancellation error for SLEEP_FOREVER")
	}
}

func TestCLIStreamWarmWorkerRetryOnStartupError(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 unavailable")
	}
	tmp := t.TempDir()
	counterFile := filepath.Join(tmp, "spawn_count.txt")
	scriptPath := filepath.Join(tmp, "flaky_warm_cli.py")
	// First spawned worker (pre-warmed) fails first turn with transient invalid model selection + stderr;
	// second spawned worker (fresh cold retry) succeeds cleanly.
	script := `import json, os, sys
counter_path = sys.argv[1]
count = 0
if os.path.exists(counter_path):
    with open(counter_path, "r") as f:
        count = int(f.read().strip() or "0")
count += 1
with open(counter_path, "w") as f:
    f.write(str(count))

for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    if count == 1:
        sys.stderr.write("transient startup catalog fetch timeout\n")
        sys.stderr.flush()
        print(json.dumps({
            "event": "result",
            "result": {
                "status": "ERROR",
                "error": 'invalid model selection (--model "mock-neon" --effort ""): model mock-neon is not recognized as a known model or custom model in settings'
            }
        }), flush=True)
        break
    print(json.dumps({"event": "result", "result": {"status": "SUCCESS", "response": f"COLD_OK_SPAWN_{count}"}}), flush=True)
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write flaky script: %v", err)
	}
	defer CloseCLIStreamPools()

	prof := domain.LLMProfile{
		ID:              "llm-flaky-warm-test",
		Name:            "Mock-Flaky-Warm",
		Driver:          "cli_command",
		Model:           "mock-neon",
		CommandTemplate: "python3 " + scriptPath + " " + counterFile + " --input-format stream-json --output-format stream-json --model {{model}}",
		TimeoutSec:      15,
		Enabled:         true,
	}

	WarmCLIProfile(prof)
	time.Sleep(250 * time.Millisecond)

	prov, err := NewProvider(prof, "")
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	out, err := prov.Generate(context.Background(), "hello", components.GenerateOptions{})
	if err != nil {
		t.Fatalf("expected transparent cold-start retry to succeed, got error: %v", err)
	}
	if !bytesContains(out, "COLD_OK_SPAWN_") {
		t.Fatalf("unexpected retry output: %q", out)
	}

	// Non-retryable auth/quota error must not be marked retryable.
	if isRetryableWarmWorkerError(errors.New("CLI 模型执行失败 (agy): Please sign in")) {
		t.Fatalf("auth error must not be retryable")
	}
	if isRetryableWarmWorkerError(errors.New("CLI 模型执行失败 (agy): User location is not supported for the API use")) {
		t.Fatalf("geo restriction error must not be retryable")
	}
}

func bytesContains(haystack, needle string) bool {
	return len(needle) == 0 || (len(haystack) >= len(needle) && func() bool {
		for i := 0; i <= len(haystack)-len(needle); i++ {
			if haystack[i:i+len(needle)] == needle {
				return true
			}
		}
		return false
	}())
}
