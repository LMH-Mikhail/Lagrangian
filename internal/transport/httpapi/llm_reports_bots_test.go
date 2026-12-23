package httpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lagrangian-dev/lagrangian/internal/core"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

func TestPhase4_LLMRouter_ReportEngine_MultiBotOutbox(t *testing.T) {
	srv, svc, token := setupAuthedPhase3Server(t)

	// --- 1. Mock OpenAI-compatible & Ollama LLM endpoints ---
	var openAIFail atomic.Bool
	openAISrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if openAIFail.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"upstream down"}}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer sk-test-openai-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"` + "```markdown\\n# OPENAI_SYNTH\\n\\n任务 Phase4验收任务 已完成推进\\n```" + `"}}]}`))
	}))
	defer openAISrv.Close()

	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"message":{"content":"OLLAMA_FALLBACK: 报告包含任务 Phase4验收任务（提及未核实工单 FAKE-999）"}}`))
	}))
	defer ollamaSrv.Close()

	// Create 3 LLM profiles: openai_compat, ollama, cli_command
	p1RR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/llm/profiles", map[string]any{
		"name":     "OpenAI-Primary",
		"driver":   "openai_compat",
		"base_url": openAISrv.URL + "/v1",
		"model":    "gpt-test",
		"secret":   "sk-test-openai-key",
	})
	if p1RR.Code != http.StatusCreated {
		t.Fatalf("create openai profile failed: %d %s", p1RR.Code, p1RR.Body.String())
	}
	var p1 domain.LLMProfile
	_ = json.Unmarshal(p1RR.Body.Bytes(), &p1)
	if !p1.HasSecret {
		t.Fatalf("expected HasSecret=true for openai profile")
	}

	p2RR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/llm/profiles", map[string]any{
		"name":     "Ollama-Fallback",
		"driver":   "ollama",
		"base_url": ollamaSrv.URL,
		"model":    "qwen-local",
	})
	if p2RR.Code != http.StatusCreated {
		t.Fatalf("create ollama profile failed: %d %s", p2RR.Code, p2RR.Body.String())
	}
	var p2 domain.LLMProfile
	_ = json.Unmarshal(p2RR.Body.Bytes(), &p2)

	p3RR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/llm/profiles", map[string]any{
		"name":             "CLI-Echo",
		"driver":           "cli_command",
		"model":            "local-sh",
		"command_template": "sh -c 'cat'",
	})
	if p3RR.Code != http.StatusCreated {
		t.Fatalf("create cli profile failed: %d %s", p3RR.Code, p3RR.Body.String())
	}
	var p3 domain.LLMProfile
	_ = json.Unmarshal(p3RR.Body.Bytes(), &p3)

	// Test all 3 LLM profiles
	for _, pid := range []string{p1.ID, p2.ID, p3.ID} {
		tRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/llm/profiles/"+pid+"/test", map[string]any{"prompt": "PING"})
		if tRR.Code != http.StatusOK {
			t.Fatalf("test llm %s failed: %d %s", pid, tRR.Code, tRR.Body.String())
		}
		var tr domain.LLMTestResult
		_ = json.Unmarshal(tRR.Body.Bytes(), &tr)
		if !tr.OK || tr.Preview == "" {
			t.Fatalf("expected OK test for %s, got %+v", pid, tr)
		}
	}

	// Bind scenario routes: report -> primary p1, fallback p2
	routeRR := doAuthedJSON(t, srv, token, http.MethodPut, "/api/v1/llm/routes", map[string]any{
		"routes": []map[string]any{
			{"scenario": "report", "profile_id": p1.ID, "fallback_profile_id": p2.ID},
			{"scenario": "bot", "profile_id": p3.ID},
		},
	})
	if routeRR.Code != http.StatusOK {
		t.Fatalf("update llm routes failed: %d %s", routeRR.Code, routeRR.Body.String())
	}

	// --- 2. Configurable Report Engine + Fact Verification + Hot-Switch Fallback ---
	taskRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks", map[string]any{
		"title":       "Phase4验收任务",
		"status":      "in_progress",
		"priority":    "high",
		"next_action": "完成多机器人联调",
	})
	var task domain.Task
	_ = json.Unmarshal(taskRR.Body.Bytes(), &task)
	_ = doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks/"+task.ID+"/progress", map[string]any{
		"title": "报告引擎联调",
		"body":  "已完成多数据源采集与事实校验",
	})

	rcRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/reports/configs", map[string]any{
		"name":         "每日工程日报",
		"period_type":  "daily",
		"sources":      []string{"tasks", "commits", "remote_links", "agent_threads"},
		"verify_facts": true,
		"cron_expr":    "0 20 * * 1-5",
		"bot_role":     "report",
	})
	if rcRR.Code != http.StatusCreated {
		t.Fatalf("create report config failed: %d %s", rcRR.Code, rcRR.Body.String())
	}
	var rptCfg domain.ReportConfig
	_ = json.Unmarshal(rcRR.Body.Bytes(), &rptCfg)

	// Primary LLM succeeds -> grounded fact check passes
	gen1RR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/reports/generate", map[string]any{
		"config_id": rptCfg.ID,
	})
	if gen1RR.Code != http.StatusCreated {
		t.Fatalf("generate report 1 failed: %d %s", gen1RR.Code, gen1RR.Body.String())
	}
	var snap1 domain.ReportSnapshot
	_ = json.Unmarshal(gen1RR.Body.Bytes(), &snap1)
	if !strings.Contains(snap1.RenderedMD, "OPENAI_SYNTH") || strings.HasPrefix(snap1.RenderedMD, "```") || !snap1.FactCheck.Passed || snap1.Evidence.TasksCount < 1 {
		t.Fatalf("unexpected snap1: %+v", snap1)
	}

	// Simulate primary LLM outage -> automatic fallback to Ollama -> fact checker catches ungrounded FAKE-999!
	openAIFail.Store(true)
	gen2RR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/reports/generate", map[string]any{
		"config_id": rptCfg.ID,
	})
	if gen2RR.Code != http.StatusCreated {
		t.Fatalf("generate report 2 failed: %d %s", gen2RR.Code, gen2RR.Body.String())
	}
	var snap2 domain.ReportSnapshot
	_ = json.Unmarshal(gen2RR.Body.Bytes(), &snap2)
	if !strings.Contains(snap2.RenderedMD, "OLLAMA_FALLBACK") || snap2.LLMProfileID != p2.ID {
		t.Fatalf("expected automatic fallback to ollama profile, got %+v", snap2)
	}
	if snap2.FactCheck.Passed || len(snap2.FactCheck.Warnings) == 0 {
		t.Fatalf("expected fact checker to flag fabricated FAKE-999, got %+v", snap2.FactCheck)
	}

	// --- 3. Multi-Bot Isolation + Outbox Disconnect Recovery + Inbound Role Enforcement ---
	var mu sync.Mutex
	var inspectCalls, reportCalls []string
	var reportWebhookDown atomic.Bool
	reportWebhookDown.Store(true)

	inspectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		inspectCalls = append(inspectCalls, body["msgtype"].(string))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer inspectSrv.Close()

	reportSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reportWebhookDown.Load() {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("offline"))
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		reportCalls = append(reportCalls, body["markdown"].(string))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer reportSrv.Close()

	bot1RR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/bots", map[string]any{
		"name":    "巡检机器人",
		"driver":  "wecom_webhook",
		"roles":   []string{"inspection"},
		"options": map[string]string{"webhook_url": inspectSrv.URL},
	})
	var bot1 domain.BotInstance
	_ = json.Unmarshal(bot1RR.Body.Bytes(), &bot1)

	bot2RR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/bots", map[string]any{
		"name":    "汇报录入机器人",
		"driver":  "generic_webhook",
		"roles":   []string{"report", "task_entry"},
		"options": map[string]string{"webhook_url": reportSrv.URL},
	})
	var bot2 domain.BotInstance
	_ = json.Unmarshal(bot2RR.Body.Bytes(), &bot2)

	// Dispatch report snapshot by role="report": ONLY bot2 should receive it (not bot1),
	// and since reportSrv is down, outbox should keep it as status="failed" for retry!
	dispRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/reports/snapshots/"+snap1.ID+"/dispatch", map[string]any{
		"role": "report",
	})
	if dispRR.Code != http.StatusOK {
		t.Fatalf("dispatch report failed: %d %s", dispRR.Code, dispRR.Body.String())
	}
	obRR1 := doAuthedJSON(t, srv, token, http.MethodGet, "/api/v1/bots/outbox?status=failed", nil)
	var ob1 struct {
		Messages []domain.OutboxMessage `json:"messages"`
	}
	_ = json.Unmarshal(obRR1.Body.Bytes(), &ob1)
	if len(ob1.Messages) != 1 || ob1.Messages[0].BotID != bot2.ID {
		t.Fatalf("expected 1 failed outbox message exclusively for bot2, got %+v", ob1.Messages)
	}

	// Bring reportSrv back online and retry outbox message -> delivered!
	reportWebhookDown.Store(false)
	retryRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/bots/outbox/"+ob1.Messages[0].ID+"/retry", nil)
	if retryRR.Code != http.StatusOK {
		t.Fatalf("retry outbox failed: %d %s", retryRR.Code, retryRR.Body.String())
	}
	var flushRes domain.OutboxFlushResult
	_ = json.Unmarshal(retryRR.Body.Bytes(), &flushRes)
	if flushRes.Sent != 1 {
		t.Fatalf("expected 1 sent after recovery, got %+v", flushRes)
	}
	mu.Lock()
	gotInspect, gotReport := len(inspectCalls), len(reportCalls)
	mu.Unlock()
	if gotInspect != 0 || gotReport != 1 {
		t.Fatalf("role isolation violated: inspect=%d report=%d", gotInspect, gotReport)
	}

	// Create inspection route and trigger it -> ONLY bot1 receives it!
	brRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/bots/routes", map[string]any{
		"name":       "每小时巡检",
		"role":       "inspection",
		"event_kind": "inspection",
		"cron_expr":  "0 * * * *",
	})
	var br domain.BotRoute
	_ = json.Unmarshal(brRR.Body.Bytes(), &br)
	trigRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/bots/routes/"+br.ID+"/trigger", nil)
	if trigRR.Code != http.StatusOK {
		t.Fatalf("trigger bot route failed: %d %s", trigRR.Code, trigRR.Body.String())
	}
	mu.Lock()
	gotInspect = len(inspectCalls)
	mu.Unlock()
	if gotInspect != 1 {
		t.Fatalf("expected inspect bot to receive 1 message, got %d", gotInspect)
	}

	// Inbound role isolation:
	// 1) Explicit slash command `/new` deterministically enforces role permissions even when LLM is configured.
	in1RR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/bots/"+bot1.ID+"/inbound", map[string]any{
		"sender": "user1", "text": "/new 不应成功",
	})
	var in1 domain.BotInboundResult
	_ = json.Unmarshal(in1RR.Body.Bytes(), &in1)
	if !strings.Contains(in1.ReplyMD, "未授予") {
		t.Fatalf("expected inspection-only bot to reject /new, got %+v", in1)
	}

	in2RR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/bots/"+bot2.ID+"/inbound", map[string]any{
		"sender": "user1", "text": "/new 机器人创建的任务",
	})
	var in2 domain.BotInboundResult
	_ = json.Unmarshal(in2RR.Body.Bytes(), &in2)
	if !strings.Contains(in2.ReplyMD, "已创建任务") {
		t.Fatalf("expected task_entry bot to create task via /new, got %+v", in2)
	}

	// 2) Natural language flows into dynamic Tool Calling (agent_chat) when an LLM is configured,
	// rather than being intercepted by legacy zero-LLM Chinese phrase shortcuts.
	inLLM := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/bots/"+bot1.ID+"/inbound", map[string]any{
		"sender": "user1", "text": "新建任务 走LLM路由",
	})
	var inLLMRes domain.BotInboundResult
	_ = json.Unmarshal(inLLM.Body.Bytes(), &inLLMRes)
	if inLLMRes.Intent != "agent_chat" {
		t.Fatalf("expected natural language with configured LLM to route to agent_chat, got %+v", inLLMRes)
	}

	// --- 4. WeCom AI Bot WebSocket Long-Connection End-to-End Test ---
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	wsReceivedReply := make(chan string, 1)
	wsReceivedPush := make(chan string, 1)
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			var frame struct {
				Cmd     string            `json:"cmd"`
				Headers map[string]string `json:"headers"`
				Body    map[string]any    `json:"body"`
			}
			if err := conn.ReadJSON(&frame); err != nil {
				return
			}
			switch frame.Cmd {
			case "aibot_subscribe":
				_ = conn.WriteJSON(map[string]any{"headers": frame.Headers, "errcode": 0, "errmsg": "ok"})
				// Simulate inbound user text message
				_ = conn.WriteJSON(map[string]any{
					"cmd":     "aibot_msg_callback",
					"headers": map[string]string{"req_id": "in-req-1"},
					"body": map[string]any{
						"msgid":    "m1",
						"chattype": "single",
						"from":     map[string]string{"userid": "owner-1"},
						"msgtype":  "text",
						"text":     map[string]string{"content": "/tasks"},
					},
				})
			case "aibot_respond_msg":
				if stream, ok := frame.Body["stream"].(map[string]any); ok {
					if content, ok := stream["content"].(string); ok {
						wsReceivedReply <- content
					}
				}
			case "aibot_send_msg":
				_ = conn.WriteJSON(map[string]any{"headers": frame.Headers, "errcode": 0, "errmsg": "ok"})
				if md, ok := frame.Body["markdown"].(map[string]any); ok {
					if content, ok := md["content"].(string); ok {
						wsReceivedPush <- content
					}
				}
			}
		}
	}))
	defer wsSrv.Close()

	bgCtx, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()
	svc.StartBackgroundWorkers(bgCtx)

	wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http")
	aiBotRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/bots", map[string]any{
		"name":    "企微智能长连机器人",
		"driver":  "wecom_aibot",
		"secret":  "aibot-secret-xyz",
		"roles":   []string{"all"},
		"options": map[string]string{"bot_id": "aibot-001", "owner_userid": "owner-1", "ws_url": wsURL},
	})
	var aiBot domain.BotInstance
	_ = json.Unmarshal(aiBotRR.Body.Bytes(), &aiBot)

	select {
	case reply := <-wsReceivedReply:
		if !strings.Contains(reply, "Phase4验收任务") {
			t.Fatalf("unexpected wecom_aibot inbound reply: %s", reply)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for wecom_aibot inbound stream reply")
	}

	// Proactive push via live wecom_aibot session
	testPushRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/bots/"+aiBot.ID+"/test", map[string]any{
		"message": "主动推送验证内容",
	})
	if testPushRR.Code != http.StatusOK {
		t.Fatalf("wecom_aibot test push failed: %d %s", testPushRR.Code, testPushRR.Body.String())
	}
	select {
	case pushed := <-wsReceivedPush:
		if !strings.Contains(pushed, "主动推送验证内容") {
			t.Fatalf("unexpected wecom_aibot push: %s", pushed)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for wecom_aibot proactive push")
	}

	// --- 5. Cron expression parser check ---
	if err := core.ValidateCronExpr("*/15 9-18 * * 1-5"); err != nil {
		t.Fatalf("expected valid cron expr: %v", err)
	}
	if err := core.ValidateCronExpr("invalid cron"); err == nil {
		t.Fatalf("expected invalid cron expr error")
	}
	mon1030 := time.Date(2026, 11, 30, 10, 30, 0, 0, time.Local) // Monday
	if !core.MatchCronExpr("*/15 9-18 * * 1-5", mon1030) {
		t.Fatalf("expected cron match for Monday 10:30")
	}
	multiCron := "30 3 * * *; 43 14 * * *"
	if err := core.ValidateCronExpr(multiCron); err != nil {
		t.Fatalf("expected valid multi cron expr: %v", err)
	}
	if err := core.ValidateCronExpr("30 3 * * *;"); err == nil {
		t.Fatalf("expected trailing semicolon multi cron expr error")
	}
	if !core.MatchCronExpr(multiCron, time.Date(2026, 11, 30, 3, 30, 0, 0, time.Local)) {
		t.Fatalf("expected multi cron match at 03:30")
	}
	if !core.MatchCronExpr(multiCron, time.Date(2026, 11, 30, 14, 43, 0, 0, time.Local)) {
		t.Fatalf("expected multi cron match at 14:43")
	}
	if core.MatchCronExpr(multiCron, time.Date(2026, 11, 30, 3, 43, 0, 0, time.Local)) {
		t.Fatalf("did not expect cross-minute match at 03:43")
	}

	// --- 6. Live remote Jira + GitLab inspection inside inspection route & routed fallback status ---
	var capturedInspectJQL string
	remoteMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/rest/api/2/myself"):
			_, _ = w.Write([]byte(`{"displayName":"alice","name":"alice"}`))
		case strings.Contains(r.URL.Path, "/api/v4/user"):
			_, _ = w.Write([]byte(`{"username":"alice","name":"Alice"}`))
		case strings.Contains(r.URL.Path, "/rest/api/2/search"):
			capturedInspectJQL = r.URL.Query().Get("jql")
			_, _ = w.Write([]byte(`{"issues":[
				{"key":"OPS-101","fields":{"summary":"生产巡检告警工单","status":{"name":"处理中"},"assignee":{"displayName":"alice"}}},
				{"key":"OPS-102","fields":{"summary":"已搁置旧工单","status":{"name":"处理中"},"assignee":{"displayName":"alice"}}}
			]}`))
		case strings.Contains(r.URL.Path, "/api/v4/merge_requests"):
			_, _ = w.Write([]byte(`[{"iid":42,"title":"feat: phase4 remote patrol mr","state":"opened","source_branch":"feat/p4-mr","target_branch":"main","web_url":"https://gitlab.example/mr/42"}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer remoteMock.Close()

	jiraConnRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/integrations/connections", map[string]any{
		"kind": "issue_tracker", "driver": "jira", "name": "MockJira",
		"base_url": remoteMock.URL, "auth_type": "pat", "secret": "jira-tok", "enabled": true,
	})
	if jiraConnRR.Code != http.StatusCreated {
		t.Fatalf("create mock jira conn failed: %d %s", jiraConnRR.Code, jiraConnRR.Body.String())
	}
	var jiraConn domain.IntegrationConnection
	_ = json.Unmarshal(jiraConnRR.Body.Bytes(), &jiraConn)
	// Pause OPS-102 locally so live inspection filters it out
	_ = doAuthedJSON(t, srv, token, http.MethodPut, "/api/v1/integrations/followups", map[string]any{
		"connection_id": jiraConn.ID, "issue_key": "OPS-102", "local_state": "paused", "reason": "暂不处理",
	})
	glConnRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/integrations/connections", map[string]any{
		"kind": "code_host", "driver": "gitlab", "name": "MockGitLab",
		"base_url": remoteMock.URL, "auth_type": "pat", "secret": "gl-tok", "enabled": true,
	})
	if glConnRR.Code != http.StatusCreated {
		t.Fatalf("create mock gitlab conn failed: %d %s", glConnRR.Code, glConnRR.Body.String())
	}

	inInspectRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/bots/"+bot1.ID+"/inbound", map[string]any{
		"sender": "user1", "text": "/inspect",
	})
	var inInspect domain.BotInboundResult
	_ = json.Unmarshal(inInspectRR.Body.Bytes(), &inInspect)
	if !strings.Contains(capturedInspectJQL, "assignee = currentUser()") || !strings.Contains(capturedInspectJQL, "statusCategory != Done") {
		t.Fatalf("expected neutral default inspection JQL (assignee = currentUser() AND statusCategory != Done), got %q", capturedInspectJQL)
	}
	if !strings.Contains(inInspect.ReplyMD, "OPS-101") || strings.Contains(inInspect.ReplyMD, "OPS-102") || !strings.Contains(inInspect.ReplyMD, "feat: phase4 remote patrol mr") {
		t.Fatalf("expected live Jira OPS-101 & GitLab MR in inspection while filtering paused OPS-102, got:\n%s", inInspect.ReplyMD)
	}

	// --- 6.5 Multi-turn Tool Calling conversation using prior inspection memory ---
	toolCallRound := 0
	sawHistoryInLLM := false
	toolLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
			Tools []any `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		for _, m := range req.Messages {
			if m.Role == "assistant" && strings.Contains(m.Content, "OPS-101") {
				sawHistoryInLLM = true
			}
		}
		toolCallRound++
		if toolCallRound == 1 {
			if len(req.Tools) == 0 {
				t.Errorf("expected dynamic tools to be sent to LLM")
			}
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"","tool_calls":[{"id":"tc_1","type":"function","function":{"name":"query_issues","arguments":"{\"assignee\":\"me\"}"}}]}}]}`))
			return
		}
		// Second round: verify tool result is included
		sawToolResult := false
		for _, m := range req.Messages {
			if m.Role == "tool" && strings.Contains(m.Content, "OPS-101") {
				sawToolResult = true
			}
		}
		if !sawToolResult {
			t.Errorf("expected query_issues tool result in round 2 messages")
		}
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"已核实：当前指派给你的未完成工单为 OPS-101。"}}]}`))
	}))
	defer toolLLM.Close()

	tcProfRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/llm/profiles", map[string]any{
		"name": "ToolLLM", "driver": "openai_compat", "base_url": toolLLM.URL + "/v1", "model": "tool-m", "enabled": true,
	})
	var tcProf domain.LLMProfile
	_ = json.Unmarshal(tcProfRR.Body.Bytes(), &tcProf)
	_ = doAuthedJSON(t, srv, token, http.MethodPut, "/api/v1/llm/routes", map[string]any{
		"routes": []map[string]any{
			{"scenario": "bot", "profile_id": tcProf.ID, "fallback_profile_id": ""},
		},
	})
	followRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/bots/"+bot1.ID+"/inbound", map[string]any{
		"sender": "user1", "text": "帮我核对一下刚才巡检里指派给我的工单",
	})
	var followRes domain.BotInboundResult
	_ = json.Unmarshal(followRR.Body.Bytes(), &followRes)
	if !sawHistoryInLLM {
		t.Fatalf("expected multi-turn history containing prior OPS-101 inspection to be sent to LLM")
	}
	if followRes.Intent != "agent_tool_chat" || !strings.Contains(followRes.ReplyMD, "OPS-101") {
		t.Fatalf("expected agent_tool_chat reply mentioning OPS-101, got %+v", followRes)
	}
	// Clear session memory
	clearRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/bots/"+bot1.ID+"/inbound", map[string]any{
		"sender": "user1", "text": "/clear",
	})
	var clearRes domain.BotInboundResult
	_ = json.Unmarshal(clearRR.Body.Bytes(), &clearRes)
	if clearRes.Intent != "clear_memory" {
		t.Fatalf("expected clear_memory intent, got %+v", clearRes)
	}

	// Route report scenario to broken primary ONLY (no working fallback) -> snapshot status must be "fallback"
	_ = doAuthedJSON(t, srv, token, http.MethodPut, "/api/v1/llm/routes", map[string]any{
		"routes": []map[string]any{
			{"scenario": "report", "profile_id": p1.ID, "fallback_profile_id": ""},
		},
	})
	fbRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/reports/generate", map[string]any{
		"config_id": rptCfg.ID,
	})
	var fbSnap domain.ReportSnapshot
	_ = json.Unmarshal(fbRR.Body.Bytes(), &fbSnap)
	if fbSnap.Status != "fallback" {
		t.Fatalf("expected snapshot status='fallback' when routed LLM fails, got %q", fbSnap.Status)
	}
}
