package bot

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

type stubSenderHub struct {
	cardErr error
	mdErr   error
	cardOK  bool
	mdOK    bool
	lastMD  string
}

func (s *stubSenderHub) SendViaSession(_ context.Context, _, _, markdown string) (bool, error) {
	s.lastMD = markdown
	if s.mdErr != nil {
		return true, s.mdErr
	}
	return s.mdOK, nil
}

func (s *stubSenderHub) SendCardViaSession(_ context.Context, _, _ string, _ domain.BotInteractiveCard) (bool, error) {
	if s.cardErr != nil {
		return true, s.cardErr
	}
	return s.cardOK, nil
}

func TestBuildWeComTemplateCard_TaskIDSanitizationAndResolvedReplaceText(t *testing.T) {
	active := BuildWeComTemplateCard(domain.BotInteractiveCard{
		TaskID: "decision:abc/123",
		Title:  "待决策 · D9",
		Buttons: []domain.BotCardButton{
			{Key: "decide:D9:opt:0", Label: "继续执行", Style: "primary"},
			{Key: "decide:D9:cancel", Label: "取消任务", Style: "danger"},
		},
	})
	if got := active["task_id"]; got != "decision_abc_123" {
		t.Fatalf("expected sanitized task_id, got %v", got)
	}
	if active["card_type"] != "button_interaction" {
		t.Fatalf("expected button_interaction, got %v", active["card_type"])
	}
	btns, ok := active["button_list"].([]map[string]any)
	if !ok || len(btns) != 2 {
		t.Fatalf("unexpected button_list: %#v", active["button_list"])
	}
	if _, hasType := btns[0]["type"]; hasType {
		t.Fatalf("button_list item should not include type=0 field: %#v", btns[0])
	}

	resolved := BuildWeComTemplateCard(domain.BotInteractiveCard{
		TaskID:   "decision_abc_123",
		Title:    "已选择 · D9",
		SubTitle: "工作流已从断点续跑。",
	})
	if resolved["card_type"] != "button_interaction" {
		t.Fatalf("resolved card should remain button_interaction with replace_text, got %v", resolved["card_type"])
	}
	if rep, _ := resolved["replace_text"].(string); !strings.Contains(rep, "已选择") {
		t.Fatalf("expected replace_text on resolved card, got %#v", resolved)
	}
	resBtns, ok := resolved["button_list"].([]map[string]any)
	if !ok || len(resBtns) != 1 || resBtns[0]["key"] != "noop:resolved" {
		t.Fatalf("resolved card must include 1 placeholder button alongside replace_text to satisfy WeCom 40016 check, got %#v", resolved["button_list"])
	}

	u1 := ensureUniqueWeComTaskID("decision_abc_123")
	u2 := ensureUniqueWeComTaskID("decision_abc_123")
	if u1 == u2 || !strings.HasPrefix(u1, "decision_abc_123_") || len(u1) > 120 {
		t.Fatalf("expected distinct sanitized task_ids <= 120 bytes, got u1=%q u2=%q", u1, u2)
	}
}

func TestWeComAIBotChannel_SendInteractiveCardFallback(t *testing.T) {
	hub := &stubSenderHub{
		cardErr: errors.New("企微 AI Bot 推送模板卡片失败 (40001): invalid card"),
		mdOK:    true,
	}
	ch := &wecomAIBotChannel{
		inst: domain.BotInstance{
			ID:     "bot-1",
			Driver: "wecom_aibot",
			Options: map[string]string{
				"bot_id":       "ww-1",
				"owner_userid": "user-1",
			},
		},
		secret: "sec",
		hub:    hub,
	}
	card := domain.BotInteractiveCard{
		TaskID:  "decision_1",
		Title:   "待决策 · D1",
		Buttons: []domain.BotCardButton{{Key: "decide:D1:opt:0", Label: "继续", Style: "primary"}},
	}
	if err := ch.SendInteractiveCard(context.Background(), "user-1", card, "### 回退正文"); err != nil {
		t.Fatalf("expected markdown fallback to succeed, got %v", err)
	}
	if hub.lastMD != "### 回退正文" {
		t.Fatalf("expected fallback markdown delivered, got %q", hub.lastMD)
	}
}
