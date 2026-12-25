package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components/bot"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

func TestBuildDecisionInteractiveCardAndWeComTemplate(t *testing.T) {
	run := domain.AutoRun{
		ID:        "run-card-1",
		TaskID:    "task-card-1",
		TaskTitle: "日志中心适配",
		Contract:  domain.RunContract{Goal: "日志中心代码审读"},
	}
	dec := domain.AutoRunDecision{
		ID:        "dec-card-1",
		ShortCode: "D41",
		StageName: "1. 工作区检查",
		Question:  "当前分到的代码目录不对，找不到要审核的分支，需要重新分配目录。",
		Options: []string{
			"换正确仓库重跑（推荐）：自动重新拉取目标仓库并从第 1 步开始审核，不修改原代码。",
			"手动指定本地目录：由你回复现有目录路径，继续只读审核。",
		},
	}

	card := buildDecisionInteractiveCard(run, dec)
	if card.TaskID != "decision_dec-card-1" {
		t.Fatalf("unexpected task_id: %q", card.TaskID)
	}
	if len(card.Buttons) != 3 {
		t.Fatalf("expected 2 option buttons + 1 cancel button, got %+v", card.Buttons)
	}
	if card.Buttons[0].Key != "decide:D41:opt:0" || card.Buttons[0].Style != "primary" || card.Buttons[0].Label != "换正确仓库重跑" {
		t.Fatalf("unexpected primary option button: %+v", card.Buttons[0])
	}
	if card.Buttons[1].Key != "decide:D41:opt:1" || card.Buttons[1].Style != "default" {
		t.Fatalf("unexpected second option button: %+v", card.Buttons[1])
	}
	if card.Buttons[2].Key != "decide:D41:cancel" || card.Buttons[2].Style != "danger" || card.Buttons[2].Label != "取消任务" {
		t.Fatalf("unexpected cancel button: %+v", card.Buttons[2])
	}
	if !strings.Contains(card.QuoteText, "直接发消息") {
		t.Fatalf("expected free-text guidance in quote_text: %q", card.QuoteText)
	}

	tpl := bot.BuildWeComTemplateCard(card)
	if tpl["card_type"] != "button_interaction" {
		t.Fatalf("expected button_interaction, got %v", tpl["card_type"])
	}
	btnList, ok := tpl["button_list"].([]map[string]any)
	if !ok || len(btnList) != 3 {
		t.Fatalf("unexpected button_list: %#v", tpl["button_list"])
	}

	// ParseWeComCardEvent supports both flat and nested template_card_event payloads
	rawFlat := `{"chatid":"chat-1","from":{"userid":"u1"},"event":{"eventtype":"template_card_event","event_key":"decide:D41:opt:0","task_id":"decision_dec-card-1"}}`
	ev, ok := bot.ParseWeComCardEvent("bot-1", []byte(rawFlat))
	if !ok || ev.EventKey != "decide:D41:opt:0" || ev.SenderUserID != "u1" {
		t.Fatalf("failed to parse flat template_card_event: ok=%v ev=%+v", ok, ev)
	}
	rawNested := `{"chatid":"chat-1","from":{"userid":"u2"},"event":{"eventtype":"template_card_event","template_card_event":{"event_key":"action:C3:confirm","task_id":"action_act-1"}}}`
	ev2, ok := bot.ParseWeComCardEvent("bot-1", []byte(rawNested))
	if !ok || ev2.EventKey != "action:C3:confirm" || ev2.TaskID != "action_act-1" {
		t.Fatalf("failed to parse nested template_card_event: ok=%v ev=%+v", ok, ev2)
	}
}

func TestParseRefinedDecisionJSONAndFallback(t *testing.T) {
	raw := "```json\n{\"problem\":\"历史代码存在很多旧格式报错，导致本次修复被质量门禁拦住。\",\"options\":[{\"label\":\"忽略旧报错继续\",\"summary\":\"只检查本次改动并继续提交和验收，不影响历史文件。\",\"recommended\":true},{\"label\":\"中止先修旧报错\",\"summary\":\"暂停当前单据，先单独清理历史格式问题。\",\"recommended\":false}]}\n```"
	view, ok := parseRefinedDecisionJSON(raw, 2)
	if !ok {
		t.Fatalf("expected valid refined JSON")
	}
	if view.Options[0].Label != "忽略旧报错继续" || !view.Options[0].Recommended {
		t.Fatalf("unexpected refined option 0: %+v", view.Options[0])
	}

	prompt := &domain.PendingDecisionPrompt{
		Question: "raw technical question",
		Options:  []string{"raw opt 1", "raw opt 2"},
	}
	applyRefinedDecisionToPrompt(prompt, view)
	if !strings.Contains(prompt.Question, "历史代码") || !strings.Contains(prompt.Options[0], "忽略旧报错继续（推荐）") {
		t.Fatalf("unexpected applied prompt: %+v", prompt)
	}

	// Fallback label extraction strips generic "方案A：" prefix
	fb := buildFallbackDecisionView("需要确认如何处理", []string{
		"方案A：接受基线存量报错，继续推送并换镜验收（推荐）",
		"方案B：中止当前流程",
	})
	if fb.Options[0].Label != "接受基线存量报错" || !fb.Options[0].Recommended {
		t.Fatalf("unexpected fallback option 0: %+v", fb.Options[0])
	}
}

func TestHandleBotCardEvent_DecisionAndPendingActionIdempotent(t *testing.T) {
	svc := setupPhase1BotTestService(t)
	store, _, err := svc.requireStore()
	if err != nil {
		t.Fatalf("requireStore: %v", err)
	}
	ctx := context.Background()

	enabled := true
	botInst, err := svc.CreateBotInstance(ctx, BotInstanceInput{
		Name:    "CardBot",
		Driver:  "wecom_aibot",
		Roles:   []string{"report", "qa", "task_entry"},
		Enabled: &enabled,
		Options: map[string]string{
			"bot_id":       "ww-bot-1",
			"owner_userid": "user-1",
			"tool_policy":  "read_write",
			"ws_url":       "ws://127.0.0.1:1",
		},
		Secret: "sec-1",
	})
	if err != nil {
		t.Fatalf("CreateBotInstance: %v", err)
	}

	// 1. Test D# decision button click + idempotent re-click
	task, err := svc.CreateTask(ctx, CreateTaskInput{Title: "卡片决策验证任务", Status: "in_progress"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	now := time.Now().UTC()
	run, err := store.CreateAutoRun(ctx, domain.AutoRun{
		ID:         "run-btn-1",
		TaskID:     task.ID,
		TemplateID: "bugfix-minimal",
		Status:     "waiting_input",
		Contract:   domain.RunContract{Goal: "修复确认弹窗文案"},
		CreatedAt:  now,
		UpdatedAt:  now,
	}, nil)
	if err != nil {
		t.Fatalf("CreateAutoRun: %v", err)
	}
	dec, err := store.CreateAutoRunDecision(ctx, domain.AutoRunDecision{
		RunID:     run.Run.ID,
		TaskID:    task.ID,
		StageSeq:  5,
		StageName: "质量核验",
		Question:  "仓库历史格式报错较多，是否忽略旧报错继续？",
		Options: []string{
			"忽略旧报错继续（推荐）：仅提交本次改动并继续验收。",
			"中止先修旧报错：暂停当前修复。",
		},
		Status:     "notified",
		NotifiedAt: &now,
	})
	if err != nil {
		t.Fatalf("CreateAutoRunDecision: %v", err)
	}

	res1, err := svc.HandleBotCardEvent(ctx, bot.CardEvent{
		BotID:        botInst.ID,
		SenderUserID: "user-1",
		EventType:    "template_card_event",
		EventKey:     "decide:" + dec.ShortCode + ":opt:0",
		TaskID:       "decision:" + dec.ID,
	})
	if err != nil {
		t.Fatalf("HandleBotCardEvent decide opt 0: %v", err)
	}
	if res1.UpdatedCard == nil || len(res1.UpdatedCard.Buttons) != 0 || !strings.Contains(res1.UpdatedCard.Title, "已选择") {
		t.Fatalf("expected resolved buttonless updated card, got %+v", res1.UpdatedCard)
	}
	if !strings.Contains(res1.ReplyMD, dec.ShortCode) {
		t.Fatalf("expected receipt markdown with short code, got %q", res1.ReplyMD)
	}
	gotDec, err := store.GetAutoRunDecision(ctx, dec.ID)
	if err != nil || gotDec.Status != "answered" {
		t.Fatalf("expected decision answered, got status=%q err=%v", gotDec.Status, err)
	}

	// Re-clicking same or other button must be idempotent without error or duplicate receipt
	resRepeat, err := svc.HandleBotCardEvent(ctx, bot.CardEvent{
		BotID:        botInst.ID,
		SenderUserID: "user-1",
		EventType:    "template_card_event",
		EventKey:     "decide:" + dec.ShortCode + ":cancel",
		TaskID:       "decision:" + dec.ID,
	})
	if err != nil {
		t.Fatalf("expected idempotent re-click without error, got: %v", err)
	}
	if resRepeat.UpdatedCard == nil || !strings.Contains(resRepeat.UpdatedCard.SubTitle, "无需重复操作") {
		t.Fatalf("unexpected repeat card update: %+v", resRepeat.UpdatedCard)
	}

	// 2. Test C# auto-triage create-task confirm button click + idempotent re-click
	payloadBytes, _ := json.Marshal(autoTriageCreateTaskPayload{
		CandidateID: "branch:group/repo|fix/demo",
		SourceKind:  "branch",
		Title:       "按钮确认新建的任务",
		ProductLine: "DEMO",
		Reason:      "发现独立新分支",
	})
	act, err := store.CreateBotPendingAction(ctx, domain.BotPendingAction{
		BotID:         botInst.ID,
		SenderID:      proactiveBotSenderKey,
		ActionType:    "auto_triage_create_task",
		TargetSummary: "新建任务「按钮确认新建的任务」",
		PayloadJSON:   string(payloadBytes),
		PreviewMD:     "新建任务预览",
		Status:        "pending",
		ExpiresAt:     now.Add(24 * time.Hour),
		CreatedAt:     now,
	})
	if err != nil {
		t.Fatalf("CreateBotPendingAction: %v", err)
	}

	cRes, err := svc.HandleBotCardEvent(ctx, bot.CardEvent{
		BotID:        botInst.ID,
		SenderUserID: "user-1",
		EventType:    "template_card_event",
		EventKey:     "action:" + act.ShortCode + ":confirm",
		TaskID:       "action:" + act.ID,
	})
	if err != nil {
		t.Fatalf("HandleBotCardEvent confirm C#: %v", err)
	}
	if cRes.UpdatedCard == nil || len(cRes.UpdatedCard.Buttons) != 0 || !strings.Contains(cRes.ReplyMD, "按钮确认新建的任务") {
		t.Fatalf("unexpected confirm C# result: %+v", cRes)
	}

	// Repeat click on C# cancel must be idempotent
	cRepeat, err := svc.HandleBotCardEvent(ctx, bot.CardEvent{
		BotID:        botInst.ID,
		SenderUserID: "user-1",
		EventType:    "template_card_event",
		EventKey:     "action:" + act.ShortCode + ":cancel",
		TaskID:       "action:" + act.ID,
	})
	if err != nil {
		t.Fatalf("expected idempotent C# re-click, got: %v", err)
	}
	if cRepeat.UpdatedCard == nil || !strings.Contains(cRepeat.UpdatedCard.Title, "已确认") {
		t.Fatalf("unexpected C# repeat card: %+v", cRepeat.UpdatedCard)
	}

	// 3. Placeholder noop key from resolved card must be silently ignored
	noopRes, err := svc.HandleBotCardEvent(ctx, bot.CardEvent{
		BotID:        botInst.ID,
		SenderUserID: "user-1",
		EventType:    "template_card_event",
		EventKey:     "noop:resolved",
		TaskID:       "decision:" + dec.ID,
	})
	if err != nil || noopRes.UpdatedCard != nil || noopRes.ReplyMD != "" {
		t.Fatalf("expected silent noop result, got res=%+v err=%v", noopRes, err)
	}

	// 4. Web UI answer on a notified decision enqueues a bot receipt; deferred (unnotified) does not
	decWeb, err := store.CreateAutoRunDecision(ctx, domain.AutoRunDecision{
		RunID:      run.Run.ID,
		TaskID:     task.ID,
		StageSeq:   6,
		StageName:  "推送前审视",
		Question:   "是否保留当前改动？",
		Options:    []string{"保留并继续"},
		Status:     "notified",
		NotifiedAt: &now,
	})
	if err != nil {
		t.Fatalf("CreateAutoRunDecision web: %v", err)
	}
	if _, _, err := svc.AnswerAutoRunDecision(ctx, decWeb.ShortCode, "保留并继续", "web", false); err != nil {
		t.Fatalf("AnswerAutoRunDecision web: %v", err)
	}
	outbox, err := store.ListOutboxMessages(ctx, "", 50)
	if err != nil {
		t.Fatalf("ListOutboxMessages: %v", err)
	}
	foundReceipt := false
	for _, m := range outbox {
		if strings.HasPrefix(m.DedupeKey, "decision-receipt:"+decWeb.ID) && strings.Contains(m.ContentMD, decWeb.ShortCode) && strings.Contains(m.ContentMD, "Web 端") {
			foundReceipt = true
			break
		}
	}
	if !foundReceipt {
		t.Fatalf("expected bot outbox receipt for web-answered notified decision %s, got %+v", decWeb.ShortCode, outbox)
	}

	decDeferred, err := store.CreateAutoRunDecision(ctx, domain.AutoRunDecision{
		RunID:     run.Run.ID,
		TaskID:    task.ID,
		StageSeq:  7,
		StageName: "静默期确认",
		Question:  "静默期挂起问题",
		Status:    "deferred",
	})
	if err != nil {
		t.Fatalf("CreateAutoRunDecision deferred: %v", err)
	}
	if _, _, err := svc.AnswerAutoRunDecision(ctx, decDeferred.ShortCode, "忽略", "web", true); err != nil {
		t.Fatalf("AnswerAutoRunDecision deferred: %v", err)
	}
	outbox2, _ := store.ListOutboxMessages(ctx, "", 50)
	for _, m := range outbox2 {
		if strings.HasPrefix(m.DedupeKey, "decision-receipt:"+decDeferred.ID) {
			t.Fatalf("did not expect receipt for unnotified deferred decision: %+v", m)
		}
	}
}
