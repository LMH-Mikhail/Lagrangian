package agentsource_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lagrangian-dev/lagrangian/internal/components/agentsource"
	"github.com/lagrangian-dev/lagrangian/internal/components/agentsource/antigravity"
	"github.com/lagrangian-dev/lagrangian/internal/components/agentsource/codex"
	_ "modernc.org/sqlite"
)

func TestCodexRenamedTitleAndSkipsAgentsPreamble(t *testing.T) {
	base := t.TempDir()
	sessDir := filepath.Join(base, "sessions", "2026", "11", "28")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Session 1 has a renamed title in session_index.jsonl (later line wins)
	indexLines := strings.Join([]string{
		`{"id":"sess-renamed","thread_name":"旧标题","updated_at":"2026-11-28T01:00:00Z"}`,
		`{"id":"sess-renamed","thread_name":"修复支付回调重试","updated_at":"2026-11-28T02:00:00Z"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(base, "session_index.jsonl"), []byte(indexLines), 0o600); err != nil {
		t.Fatal(err)
	}

	rollout1 := strings.Join([]string{
		`{"timestamp":"2026-11-28T01:00:00Z","type":"session_meta","payload":{"id":"sess-renamed","cwd":"/work/pay"}}`,
		`{"timestamp":"2026-11-28T01:00:01Z","type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":"# AGENTS.md instructions for /work/pay\n<INSTRUCTIONS>rules</INSTRUCTIONS>"}]}}`,
		`{"timestamp":"2026-11-28T01:00:02Z","type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":"请排查支付回调超时"}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(sessDir, "rollout-1.jsonl"), []byte(rollout1), 0o600); err != nil {
		t.Fatal(err)
	}

	// Session 2 has NO rename in session_index.jsonl -> must skip # AGENTS.md instructions and use real user prompt
	rollout2 := strings.Join([]string{
		`{"timestamp":"2026-11-28T03:00:00Z","type":"session_meta","payload":{"id":"sess-fallback","cwd":"/work/api"}}`,
		`{"timestamp":"2026-11-28T03:00:01Z","type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":"# AGENTS.md instructions for /work/api"}]}}`,
		`{"timestamp":"2026-11-28T03:00:02Z","type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":"重构订单分页查询接口"}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(sessDir, "rollout-2.jsonl"), []byte(rollout2), 0o600); err != nil {
		t.Fatal(err)
	}

	threads, err := codex.ScanThreads(context.Background(), agentsource.ScanOptions{BaseDir: base, RedactSecrets: true})
	if err != nil {
		t.Fatalf("ScanThreads: %v", err)
	}
	byID := map[string]string{}
	for _, th := range threads {
		byID[th.ExternalID] = th.Title
	}
	if byID["sess-renamed"] != "修复支付回调重试" {
		t.Fatalf("expected renamed codex title, got %q", byID["sess-renamed"])
	}
	if byID["sess-fallback"] != "重构订单分页查询接口" {
		t.Fatalf("expected clean fallback codex title (not AGENTS.md), got %q", byID["sess-fallback"])
	}
}

func TestAntigravityRenamedTitleAndCleansUserRequestTags(t *testing.T) {
	base := t.TempDir()
	annDir := filepath.Join(base, "annotations")
	if err := os.MkdirAll(annDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(annDir, "conv-renamed.pbtxt"), []byte(`title:"项目优化"  last_user_view_time:{seconds:1795880359}`), 0o600); err != nil {
		t.Fatal(err)
	}

	writeConv := func(id, prompt string) {
		t.Helper()
		logDir := filepath.Join(base, "brain", id, ".system_generated", "logs")
		if err := os.MkdirAll(logDir, 0o755); err != nil {
			t.Fatal(err)
		}
		line := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-11-28T10:00:00Z","content":"<USER_REQUEST>\n` + prompt + `\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\ntime\n</ADDITIONAL_METADATA>"}` + "\n"
		if err := os.WriteFile(filepath.Join(logDir, "transcript.jsonl"), []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeConv("conv-renamed", "读取设计方案并优化")
	writeConv("conv-fallback", "分析数据库慢查询")

	threads, err := antigravity.ScanThreads(context.Background(), agentsource.ScanOptions{BaseDir: base, RedactSecrets: true})
	if err != nil {
		t.Fatalf("ScanThreads: %v", err)
	}
	byID := map[string]struct{ title, summary string }{}
	for _, th := range threads {
		byID[th.ExternalID] = struct{ title, summary string }{th.Title, th.Summary}
	}
	if byID["conv-renamed"].title != "项目优化" {
		t.Fatalf("expected annotation title, got %q", byID["conv-renamed"].title)
	}
	if byID["conv-fallback"].title != "分析数据库慢查询" {
		t.Fatalf("expected cleaned fallback title (not <USER_REQUEST>), got %q", byID["conv-fallback"].title)
	}
	if strings.Contains(byID["conv-fallback"].summary, "<USER_REQUEST>") || strings.Contains(byID["conv-fallback"].summary, "<ADDITIONAL_METADATA>") {
		t.Fatalf("expected XML wrapper tags stripped from summary, got %q", byID["conv-fallback"].summary)
	}
}

func TestParsersExcludeToolOutputsAndCommentary(t *testing.T) {
	// 1. Antigravity: GENERIC/MODEL tool output lines must NOT appear in messages
	agBase := t.TempDir()
	agLogDir := filepath.Join(agBase, "brain", "conv-clean", ".system_generated", "logs")
	if err := os.MkdirAll(agLogDir, 0o755); err != nil {
		t.Fatal(err)
	}
	agLines := strings.Join([]string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-11-28T10:00:00Z","content":"<USER_REQUEST>\n检查状态\n</USER_REQUEST>"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-11-28T10:00:01Z","tool_calls":[{"name":"run_command"}]}`,
		`{"step_index":2,"source":"MODEL","type":"GENERIC","created_at":"2026-11-28T10:00:02Z","content":"Command exited with code 0.\nCommand output:\ntotal 99999"}`,
		`{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-11-28T10:00:03Z","content":"服务运行正常。"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(agLogDir, "transcript.jsonl"), []byte(agLines), 0o600); err != nil {
		t.Fatal(err)
	}
	agThreads, err := antigravity.ScanThreads(context.Background(), agentsource.ScanOptions{BaseDir: agBase})
	if err != nil || len(agThreads) != 1 {
		t.Fatalf("expected 1 antigravity thread, got err=%v len=%d", err, len(agThreads))
	}
	if len(agThreads[0].Messages) != 2 {
		t.Fatalf("expected exactly 2 messages (1 user + 1 final assistant, excluding GENERIC tool output), got %d: %+v", len(agThreads[0].Messages), agThreads[0].Messages)
	}
	if agThreads[0].Messages[1].Content != "服务运行正常。" || agThreads[0].Messages[1].ToolSummary != "run_command" {
		t.Fatalf("unexpected assistant message: %+v", agThreads[0].Messages[1])
	}

	// 2. Codex: commentary phase assistant messages must be excluded, keeping only final_answer
	cxBase := t.TempDir()
	cxDir := filepath.Join(cxBase, "sessions", "2026", "11", "28")
	if err := os.MkdirAll(cxDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cxLines := strings.Join([]string{
		`{"timestamp":"2026-11-28T10:00:00Z","type":"session_meta","payload":{"id":"cx-clean","cwd":"/work"}}`,
		`{"timestamp":"2026-11-28T10:00:01Z","type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":"修复编译报错"}]}}`,
		`{"timestamp":"2026-11-28T10:00:02Z","type":"response_item","payload":{"role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"我先查看一下报错文件"}]}}`,
		`{"timestamp":"2026-11-28T10:00:03Z","type":"response_item","payload":{"type":"custom_tool_call","name":"apply_patch","input":"..."}}`,
		`{"timestamp":"2026-11-28T10:00:04Z","type":"response_item","payload":{"role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"已修复编译报错并通过测试。"}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(cxDir, "rollout-clean.jsonl"), []byte(cxLines), 0o600); err != nil {
		t.Fatal(err)
	}
	cxThreads, err := codex.ScanThreads(context.Background(), agentsource.ScanOptions{BaseDir: cxBase})
	if err != nil || len(cxThreads) != 1 {
		t.Fatalf("expected 1 codex thread, got err=%v len=%d", err, len(cxThreads))
	}
	if len(cxThreads[0].Messages) != 2 {
		t.Fatalf("expected exactly 2 messages (1 user + 1 final_answer, excluding commentary), got %d: %+v", len(cxThreads[0].Messages), cxThreads[0].Messages)
	}
	if cxThreads[0].Messages[1].Content != "已修复编译报错并通过测试。" || cxThreads[0].Messages[1].ToolSummary != "apply_patch" {
		t.Fatalf("unexpected codex final answer: %+v", cxThreads[0].Messages[1])
	}
}

func TestScannersSkipSubagentNoiseThreads(t *testing.T) {
	// 1. Antigravity: skip subagents from conversation_summaries.db and tool-only SYSTEM_MESSAGE transcripts
	agBase := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(agBase, "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		CREATE TABLE conversation_summaries (
			conversation_id TEXT PRIMARY KEY,
			title TEXT NOT NULL DEFAULT '',
			workspace_uris TEXT NOT NULL DEFAULT '',
			parent_conversation_id TEXT NOT NULL DEFAULT '',
			nesting_depth INTEGER NOT NULL DEFAULT 0
		);
		INSERT INTO conversation_summaries VALUES ('conv-root', '主会话', '["file:///work/app"]', '', 0);
		INSERT INTO conversation_summaries VALUES ('conv-sub-db', '', '["file:///work/app"]', 'conv-root', 1);
	`)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	writeAG := func(id string, lines []string) {
		t.Helper()
		logDir := filepath.Join(agBase, "brain", id, ".system_generated", "logs")
		if err := os.MkdirAll(logDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(logDir, "transcript.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeAG("conv-root", []string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-08T09:00:00Z","content":"<USER_REQUEST>\n实现日志中心优化\n</USER_REQUEST>"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-08T09:01:00Z","content":"已完成优化。"}`,
	})
	writeAG("conv-sub-db", []string{
		`{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","created_at":"2026-12-08T10:00:00Z","content":"<SYSTEM_MESSAGE>\n[Message] sender=conv-root content=review diff\n</SYSTEM_MESSAGE>"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-08T10:00:01Z","tool_calls":[{"name":"run_command"}],"content":"审查完成，已上报。"}`,
	})
	writeAG("conv-sub-nodb", []string{
		`{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","created_at":"2026-12-08T10:05:00Z","content":"<SYSTEM_MESSAGE>\n[Message] sender=conv-root content=check tests\n</SYSTEM_MESSAGE>"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-08T10:05:01Z","tool_calls":[{"name":"read_file"}]}`,
	})

	agThreads, err := antigravity.ScanThreads(context.Background(), agentsource.ScanOptions{BaseDir: agBase, MaxThreads: 1})
	if err != nil {
		t.Fatalf("antigravity ScanThreads: %v", err)
	}
	if len(agThreads) != 1 || agThreads[0].ExternalID != "conv-root" {
		t.Fatalf("expected only conv-root (skipping subagents without eating MaxThreads), got %+v", agThreads)
	}

	// 2. Codex: skip subagent rollouts by session_meta.source and state_*.sqlite thread_source
	cxBase := t.TempDir()
	cxDir := filepath.Join(cxBase, "sessions", "2026", "12", "08")
	if err := os.MkdirAll(cxDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cxDB, err := sql.Open("sqlite", filepath.Join(cxBase, "state_5.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = cxDB.Exec(`
		CREATE TABLE threads (
			id TEXT PRIMARY KEY,
			title TEXT NOT NULL DEFAULT '',
			source TEXT NOT NULL DEFAULT '',
			thread_source TEXT NOT NULL DEFAULT ''
		);
		INSERT INTO threads VALUES ('cx-root', '主任务', 'vscode', 'user');
		INSERT INTO threads VALUES ('cx-sub-db', '内部复核', '{"subagent":{"thread_spawn":{"parent_thread_id":"cx-root"}}}', 'subagent');
	`)
	if err != nil {
		t.Fatal(err)
	}
	_ = cxDB.Close()

	writeCX := func(name string, lines []string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(cxDir, name), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeCX("rollout-1.jsonl", []string{
		`{"timestamp":"2026-12-08T09:00:00Z","type":"session_meta","payload":{"id":"cx-root","cwd":"/work/app","source":"vscode"}}`,
		`{"timestamp":"2026-12-08T09:00:01Z","type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":"修复配置解析"}]}}`,
	})
	writeCX("rollout-2.jsonl", []string{
		`{"timestamp":"2026-12-08T10:00:00Z","type":"session_meta","payload":{"id":"cx-sub-meta","cwd":"/work/app","source":{"subagent":{"thread_spawn":{"parent_thread_id":"cx-root","depth":1}}}}}`,
		`{"timestamp":"2026-12-08T10:00:01Z","type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":"subagent task"}]}}`,
	})
	writeCX("rollout-3.jsonl", []string{
		`{"timestamp":"2026-12-08T10:05:00Z","type":"session_meta","payload":{"id":"cx-sub-db","cwd":"/work/app"}}`,
		`{"timestamp":"2026-12-08T10:05:01Z","type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":"db subagent task"}]}}`,
	})

	cxThreads, err := codex.ScanThreads(context.Background(), agentsource.ScanOptions{BaseDir: cxBase, MaxThreads: 1})
	if err != nil {
		t.Fatalf("codex ScanThreads: %v", err)
	}
	if len(cxThreads) != 1 || cxThreads[0].ExternalID != "cx-root" {
		t.Fatalf("expected only cx-root (skipping subagents), got %+v", cxThreads)
	}
}
