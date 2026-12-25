// 本文件实现机器人交互式按钮卡片（D# 人工决策与 C# 确认操作）的通俗化精炼、卡片构建与点击事件回调分发。
//
// 架构边界：
//   - L1 仅构造平台中性的 domain.BotInteractiveCard 与确定性按钮键（decide:<Code>:opt:<Idx> / decide:<Code>:cancel /
//     action:<Code>:confirm / action:<Code>:cancel），不耦合任何特定聊天平台字段；
//   - 按钮点击回调严格幂等：若用户已通过自由文本消息处理过该项，再次点击旧按钮仅原地刷新卡片为已处理态，绝不重复触发；
//   - 通俗化改写带独立超时保护，LLM 未配置或失败时自动降级为确定性短标题提取，绝不阻塞通知下发。
package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/components/bot"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

type refinedDecisionOption struct {
	Label       string `json:"label"`       // 按钮短标题（4~10 字）
	Summary     string `json:"summary"`     // 一句话白话说明做法与影响/风险
	Recommended bool   `json:"recommended"` // 是否为推荐方案
}

type refinedDecisionView struct {
	Problem string                  `json:"problem"` // 1~2 句白话说明卡点与决策目的
	Options []refinedDecisionOption `json:"options"`
}

// refineDecisionPromptWithLLM 将执行器产出的技术性决策提问改写为面向决策者的通俗中文与短按钮标题；
// 若未配置可用大模型或调用超时，自动回退至确定性规则提取，确保零阻塞。
func (s *Service) refineDecisionPromptWithLLM(ctx context.Context, run domain.AutoRun, prompt *domain.PendingDecisionPrompt) refinedDecisionView {
	fallback := buildFallbackDecisionView(prompt.Question, prompt.Options)
	if prompt == nil || strings.TrimSpace(prompt.Question) == "" {
		return fallback
	}

	var optLines []string
	for i, o := range prompt.Options {
		if trimmed := strings.TrimSpace(o); trimmed != "" {
			optLines = append(optLines, fmt.Sprintf("%d. %s", i+1, trimmed))
		}
	}
	userPrompt := fmt.Sprintf(
		"请把下面自动执行任务暂停时发给用户的提问，改写成「一眼就能看懂」的大白话，供手机端点击按钮做决定。\n"+
			"硬性要求：\n"+
			"1. 禁止堆砌底层路径、代码文件名、命令行参数或内部缩写（如 worktree/baseline/lint/SHA 等），必须翻译成直观人话。\n"+
			"2. problem 用 1~2 句简短中文说清：现在卡在什么事、为什么需要拍板（不超过 90 字）。\n"+
			"3. 保持原有选项数量与顺序不变（若原文没有选项则 options 为空数组 []）。\n"+
			"4. 每个选项拆为：\n"+
			"   - label：按钮短标题（4~10 个汉字，直接写动作，如「忽略旧报错继续」「换正确仓库重跑」，严禁只写「方案A」「方案1」）；\n"+
			"   - summary：1 句大白话说明选了它会做什么、会带来什么影响或风险（不超过 70 字）；\n"+
			"   - recommended：若有明显更稳妥的建议项标 true（最多 1 个）。\n"+
			"5. 只输出合法 JSON，不要附带任何解释或 Markdown 围栏：\n"+
			`{"problem":"...","options":[{"label":"...","summary":"...","recommended":true}]}`+"\n\n"+
			"任务：%s\n当前步骤：%s\n原始问题：%s\n原始选项：\n%s",
		runDisplayTitle(run),
		strings.TrimSpace(prompt.StageName),
		truncateRunes(prompt.Question, 600),
		strings.Join(optLines, "\n"),
	)

	llmCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	raw, _, err := s.GenerateWithLLM(llmCtx, "bot", "", userPrompt, components.GenerateOptions{
		System:      "你是擅长把复杂技术卡点翻译成清晰决策选项的产品经理。只输出严格 JSON。",
		Temperature: 0.1,
		MaxTokens:   768,
	})
	if err != nil || strings.TrimSpace(raw) == "" {
		return fallback
	}
	parsed, ok := parseRefinedDecisionJSON(raw, len(prompt.Options))
	if !ok {
		return fallback
	}
	return parsed
}

func parseRefinedDecisionJSON(raw string, expectedOpts int) (refinedDecisionView, bool) {
	cleaned := strings.TrimSpace(raw)
	cleaned = strings.TrimPrefix(cleaned, "```json")
	cleaned = strings.TrimPrefix(cleaned, "```")
	cleaned = strings.TrimSuffix(cleaned, "```")
	cleaned = strings.TrimSpace(cleaned)
	if start := strings.Index(cleaned, "{"); start >= 0 {
		if end := strings.LastIndex(cleaned, "}"); end > start {
			cleaned = cleaned[start : end+1]
		}
	}
	var view refinedDecisionView
	if err := json.Unmarshal([]byte(cleaned), &view); err != nil {
		return refinedDecisionView{}, false
	}
	view.Problem = strings.TrimSpace(view.Problem)
	if view.Problem == "" {
		return refinedDecisionView{}, false
	}
	if expectedOpts > 0 && len(view.Options) != expectedOpts {
		return refinedDecisionView{}, false
	}
	hasRec := false
	for i := range view.Options {
		view.Options[i].Label = normalizeButtonLabel(view.Options[i].Label, i+1)
		view.Options[i].Summary = strings.TrimSpace(view.Options[i].Summary)
		if view.Options[i].Summary == "" {
			view.Options[i].Summary = view.Options[i].Label
		}
		if view.Options[i].Recommended {
			if hasRec {
				view.Options[i].Recommended = false
			} else {
				hasRec = true
			}
		}
	}
	return view, true
}

func buildFallbackDecisionView(question string, options []string) refinedDecisionView {
	view := refinedDecisionView{
		Problem: strings.TrimSpace(question),
	}
	for idx, raw := range options {
		opt := strings.TrimSpace(raw)
		if opt == "" {
			continue
		}
		label, summary := splitOptionLabelAndSummary(opt, idx+1)
		rec := strings.Contains(opt, "推荐")
		view.Options = append(view.Options, refinedDecisionOption{
			Label:       label,
			Summary:     summary,
			Recommended: rec,
		})
	}
	return view
}

func splitOptionLabelAndSummary(raw string, index int) (string, string) {
	cleaned := strings.TrimSpace(raw)
	// Strip common leading prefixes like "方案A：" / "方案1:" / "1." / "选项一："
	stripped := cleaned
	for _, sep := range []string{"：", ":"} {
		if pos := strings.Index(stripped, sep); pos > 0 && pos <= 18 {
			head := strings.TrimSpace(stripped[:pos])
			tail := strings.TrimSpace(stripped[pos+len(sep):])
			if tail != "" {
				if isGenericSchemePrefix(head) {
					stripped = tail
				} else {
					return normalizeButtonLabel(head, index), tail
				}
			}
			break
		}
	}
	// Take first clause before punctuation as short label
	labelCand := stripped
	for _, sep := range []string{"，", "。", "；", "（", "(", ",", ";"} {
		if pos := strings.Index(labelCand, sep); pos > 0 {
			labelCand = strings.TrimSpace(labelCand[:pos])
		}
	}
	return normalizeButtonLabel(labelCand, index), cleaned
}

func isGenericSchemePrefix(head string) bool {
	h := strings.ToLower(strings.TrimSpace(head))
	for _, p := range []string{"方案", "选项", "option", "choice"} {
		if strings.HasPrefix(h, p) && len([]rune(h)) <= 8 {
			return true
		}
	}
	return false
}

func normalizeButtonLabel(raw string, index int) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, "`*「」【】[]()（）")
	s = strings.ReplaceAll(s, "（推荐）", "")
	s = strings.ReplaceAll(s, "(推荐)", "")
	s = strings.TrimSpace(s)
	if s == "" {
		return fmt.Sprintf("采用方案 %d", index)
	}
	runes := []rune(s)
	if len(runes) > 10 {
		return string(runes[:10])
	}
	return s
}

// applyRefinedDecisionToPrompt 将白话精炼结果回写到 PendingDecisionPrompt，使卡片、Markdown 回退与 Web 端保持一致。
func applyRefinedDecisionToPrompt(prompt *domain.PendingDecisionPrompt, view refinedDecisionView) {
	if prompt == nil {
		return
	}
	if strings.TrimSpace(view.Problem) != "" {
		prompt.Question = strings.TrimSpace(view.Problem)
	}
	if len(view.Options) > 0 {
		out := make([]string, 0, len(view.Options))
		for _, opt := range view.Options {
			tag := ""
			if opt.Recommended {
				tag = "（推荐）"
			}
			if strings.TrimSpace(opt.Summary) != "" && opt.Summary != opt.Label {
				out = append(out, fmt.Sprintf("%s%s：%s", opt.Label, tag, opt.Summary))
			} else {
				out = append(out, opt.Label+tag)
			}
		}
		prompt.Options = out
	}
}

// buildDecisionInteractiveCard 构造 D# 人工决策的按钮交互卡片（候选方案按钮 + 取消任务按钮 + 自由发消息引导）。
func buildDecisionInteractiveCard(run domain.AutoRun, dec domain.AutoRunDecision) domain.BotInteractiveCard {
	title := runDisplayTitle(run)
	view := buildFallbackDecisionView(dec.Question, dec.Options)

	var quoteLines []string
	buttons := make([]domain.BotCardButton, 0, min(len(view.Options), 5)+1)
	for idx, opt := range view.Options {
		if idx >= 5 {
			break
		}
		recTag := ""
		style := "default"
		if opt.Recommended || (idx == 0 && !anyRecommendedOption(view.Options)) {
			style = "primary"
		}
		if opt.Recommended {
			recTag = "（推荐）"
		}
		quoteLines = append(quoteLines, fmt.Sprintf("%d. %s%s：%s", idx+1, opt.Label, recTag, opt.Summary))
		buttons = append(buttons, domain.BotCardButton{
			Key:   fmt.Sprintf("decide:%s:opt:%d", dec.ShortCode, idx),
			Label: opt.Label,
			Style: style,
		})
	}
	buttons = append(buttons, domain.BotCardButton{
		Key:   fmt.Sprintf("decide:%s:cancel", dec.ShortCode),
		Label: "取消任务",
		Style: "danger",
	})

	if len(quoteLines) == 0 {
		quoteLines = append(quoteLines, "请直接回复文字提供所需信息；若不再继续，可点击下方「取消任务」。")
	} else {
		quoteLines = append(quoteLines, "若以上选项均不符合需求，直接发消息说明处理方式即可。")
	}

	fields := []domain.BotCardField{
		{Key: "步骤", Value: nonEmpty(dec.StageName, "等待确认")},
	}
	if tt := strings.TrimSpace(run.TaskTitle); tt != "" && tt != title {
		fields = append(fields, domain.BotCardField{Key: "任务", Value: tt})
	}

	return domain.BotInteractiveCard{
		TaskID:     "decision_" + dec.ID,
		Source:     "Lagrangian",
		Title:      fmt.Sprintf("待决策 · %s", dec.ShortCode),
		Desc:       title,
		SubTitle:   view.Problem,
		QuoteTitle: "选项说明（点按钮或直接发消息）",
		QuoteText:  strings.Join(quoteLines, "\n"),
		Fields:     fields,
		Buttons:    buttons,
		FooterHint: "若以上选项均不符合需求，直接发送消息说明要求即可。",
	}
}

func anyRecommendedOption(opts []refinedDecisionOption) bool {
	for _, o := range opts {
		if o.Recommended {
			return true
		}
	}
	return false
}

// buildPendingActionInteractiveCard 构造 C# 确认类卡片（用于自动整理新建任务建议与高风险操作二次确认）。
func buildPendingActionInteractiveCard(
	act domain.BotPendingAction,
	title, desc, subTitle, quoteTitle, quoteText string,
	fields []domain.BotCardField,
	confirmLabel, cancelLabel string,
) domain.BotInteractiveCard {
	if strings.TrimSpace(confirmLabel) == "" {
		confirmLabel = "确认执行"
	}
	if strings.TrimSpace(cancelLabel) == "" {
		cancelLabel = "取消"
	}
	return domain.BotInteractiveCard{
		TaskID:     "action_" + act.ID,
		Source:     "Lagrangian",
		Title:      title,
		Desc:       desc,
		SubTitle:   subTitle,
		QuoteTitle: quoteTitle,
		QuoteText:  quoteText,
		Fields:     fields,
		Buttons: []domain.BotCardButton{
			{
				Key:   fmt.Sprintf("action:%s:confirm", act.ShortCode),
				Label: confirmLabel,
				Style: "primary",
			},
			{
				Key:   fmt.Sprintf("action:%s:cancel", act.ShortCode),
				Label: cancelLabel,
				Style: "default",
			},
		},
		FooterHint: "也可直接发消息说明修改要求。",
	}
}

func buildGenericPendingActionCard(act domain.BotPendingAction) domain.BotInteractiveCard {
	quoteText := strings.TrimSpace(act.PreviewMD)
	if quoteText == "" {
		quoteText = act.TargetSummary
	}
	quoteText += "\n也可直接发消息补充说明或修改要求。"
	return buildPendingActionInteractiveCard(
		act,
		fmt.Sprintf("操作确认 · %s", act.ShortCode),
		act.TargetSummary,
		"请确认是否执行以下操作：",
		"变更预览（点按钮或直接发消息）",
		quoteText,
		[]domain.BotCardField{
			{Key: "编号", Value: act.ShortCode},
		},
		"确认执行",
		"取消操作",
	)
}

func marshalInteractiveCard(card *domain.BotInteractiveCard) string {
	if card == nil || len(card.Buttons) == 0 {
		return ""
	}
	b, err := json.Marshal(card)
	if err != nil {
		return ""
	}
	return string(b)
}

// HandleBotCardEvent 处理来自企微 AI Bot 长连接的模板卡片按钮点击回调，
// 路由至对应的 D# 决策处理或 C# 待确认操作，并返回原地更新后的卡片状态与执行回执。
func (s *Service) HandleBotCardEvent(ctx context.Context, ev bot.CardEvent) (bot.CardEventResult, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return bot.CardEventResult{}, err
	}
	b, err := store.GetBotInstance(ctx, strings.TrimSpace(ev.BotID))
	if err != nil {
		return bot.CardEventResult{}, err
	}
	rawKey := strings.TrimSpace(ev.EventKey)
	if strings.HasPrefix(strings.ToLower(rawKey), "noop:") {
		return bot.CardEventResult{}, nil
	}
	parts := strings.Split(rawKey, ":")
	if len(parts) < 3 {
		return bot.CardEventResult{}, fmt.Errorf("无法识别的按钮回调键: %s", ev.EventKey)
	}
	kind := strings.ToLower(strings.TrimSpace(parts[0]))
	code := strings.ToUpper(strings.TrimSpace(parts[1]))
	action := strings.ToLower(strings.TrimSpace(parts[2]))

	switch kind {
	case "decide":
		return s.handleDecisionCardClick(ctx, store, b, ev, code, action, parts)
	case "action":
		return s.handlePendingActionCardClick(ctx, store, b, ev, code, action)
	default:
		return bot.CardEventResult{}, fmt.Errorf("不支持的卡片回调类型: %s", kind)
	}
}

func (s *Service) handleDecisionCardClick(
	ctx context.Context,
	store *storage.Store,
	b domain.BotInstance,
	ev bot.CardEvent,
	code, action string,
	parts []string,
) (bot.CardEventResult, error) {
	dec, err := store.GetAutoRunDecision(ctx, code)
	if err != nil {
		return bot.CardEventResult{}, err
	}
	taskID := nonEmpty(ev.TaskID, "decision_"+dec.ID)

	// 幂等防护：用户若已通过文字消息或此前点击处理过该决策，仅原地刷新卡片为已处理态。
	if dec.Status != "deferred" && dec.Status != "notified" {
		statusDesc := "已处理"
		if dec.Status == "canceled" {
			statusDesc = "已取消"
		}
		summary := nonEmpty(dec.Answer, statusDesc)
		return bot.CardEventResult{
			UpdatedCard: &domain.BotInteractiveCard{
				TaskID:   taskID,
				Source:   "Lagrangian",
				Title:    fmt.Sprintf("%s · %s", statusDesc, dec.ShortCode),
				Desc:     dec.TaskTitle,
				SubTitle: "该决策此前已完成处理，无需重复操作。",
				Fields: []domain.BotCardField{
					{Key: "结果", Value: truncateRunes(summary, 24)},
				},
			},
		}, nil
	}

	by := "bot:" + b.Name
	if ev.SenderUserID != "" {
		by = "bot:" + b.Name + ":" + ev.SenderUserID
	}

	if action == "cancel" {
		updatedDec, _, err := s.AnswerAutoRunDecision(ctx, dec.ShortCode, "用户点击「取消任务」按钮", by, true)
		if err != nil {
			return bot.CardEventResult{}, err
		}
		replyMD := fmt.Sprintf("已取消待决策问题 **`%s`** 及其对应工作流任务（**%s**）。", updatedDec.ShortCode, updatedDec.TaskTitle)
		s.recordBotCardInteractionMemory(ctx, store, b, ev.SenderUserID, fmt.Sprintf("[点击按钮] %s 取消任务", updatedDec.ShortCode), replyMD)
		return bot.CardEventResult{
			UpdatedCard: &domain.BotInteractiveCard{
				TaskID:   taskID,
				Source:   "Lagrangian",
				Title:    fmt.Sprintf("已取消 · %s", updatedDec.ShortCode),
				Desc:     updatedDec.TaskTitle,
				SubTitle: "已取消对应自动执行任务。",
				Fields: []domain.BotCardField{
					{Key: "步骤", Value: updatedDec.StageName},
					{Key: "操作", Value: "取消任务"},
				},
			},
			ReplyMD: replyMD,
		}, nil
	}

	if action == "opt" && len(parts) >= 4 {
		idx, perr := strconv.Atoi(parts[3])
		if perr != nil || idx < 0 || idx >= len(dec.Options) {
			return bot.CardEventResult{}, fmt.Errorf("无效的选项索引: %s", parts[3])
		}
		chosen := strings.TrimSpace(dec.Options[idx])
		shortLabel, _ := splitOptionLabelAndSummary(chosen, idx+1)
		updatedDec, detail, err := s.AnswerAutoRunDecision(ctx, dec.ShortCode, chosen, by, false)
		if err != nil {
			return bot.CardEventResult{}, err
		}
		replyMD := fmt.Sprintf("已记录决策 **`%s`**（任务：**%s** · 步骤：%s）：\n- 已选方案：%s\n- 工作流（`%s`）已重新入队并自动从断点续跑。",
			updatedDec.ShortCode, updatedDec.TaskTitle, updatedDec.StageName, chosen, detail.Run.ID)
		s.recordBotCardInteractionMemory(ctx, store, b, ev.SenderUserID, fmt.Sprintf("[点击按钮] %s 选择：%s", updatedDec.ShortCode, shortLabel), replyMD)
		return bot.CardEventResult{
			UpdatedCard: &domain.BotInteractiveCard{
				TaskID:   taskID,
				Source:   "Lagrangian",
				Title:    fmt.Sprintf("已选择 · %s", updatedDec.ShortCode),
				Desc:     updatedDec.TaskTitle,
				SubTitle: fmt.Sprintf("已选「%s」，工作流已自动从断点续跑。", shortLabel),
				Fields: []domain.BotCardField{
					{Key: "步骤", Value: updatedDec.StageName},
					{Key: "已选", Value: shortLabel},
				},
			},
			ReplyMD: replyMD,
		}, nil
	}

	return bot.CardEventResult{}, fmt.Errorf("不支持的决策按钮动作: %s", action)
}

func (s *Service) handlePendingActionCardClick(
	ctx context.Context,
	store *storage.Store,
	b domain.BotInstance,
	ev bot.CardEvent,
	code, action string,
) (bot.CardEventResult, error) {
	act, _, err := s.resolveSingleOrCodedPendingAction(ctx, store, b.ID, ev.SenderUserID, code)
	if err != nil {
		return bot.CardEventResult{}, err
	}
	taskID := nonEmpty(ev.TaskID, "action_"+act.ID)

	if act.Status != "pending" {
		statusDesc := "已处理"
		switch act.Status {
		case "confirmed":
			statusDesc = "已确认"
		case "canceled":
			statusDesc = "已取消"
		case "expired":
			statusDesc = "已过期"
		}
		return bot.CardEventResult{
			UpdatedCard: &domain.BotInteractiveCard{
				TaskID:   taskID,
				Source:   "Lagrangian",
				Title:    fmt.Sprintf("%s · %s", statusDesc, act.ShortCode),
				Desc:     act.TargetSummary,
				SubTitle: "该确认项此前已完成处理，无需重复点击。",
			},
		}, nil
	}

	switch action {
	case "confirm":
		confirmedAct, replyMD, err := s.ConfirmBotPendingAction(ctx, b, ev.SenderUserID, act.ShortCode)
		if err != nil {
			return bot.CardEventResult{}, err
		}
		s.recordBotCardInteractionMemory(ctx, store, b, ev.SenderUserID, fmt.Sprintf("[点击按钮] 确认 %s", confirmedAct.ShortCode), replyMD)
		return bot.CardEventResult{
			UpdatedCard: &domain.BotInteractiveCard{
				TaskID:   taskID,
				Source:   "Lagrangian",
				Title:    fmt.Sprintf("已确认 · %s", confirmedAct.ShortCode),
				Desc:     confirmedAct.TargetSummary,
				SubTitle: "操作已执行完成。",
			},
			ReplyMD: replyMD,
		}, nil

	case "cancel":
		canceledAct, replyMD, err := s.CancelBotPendingAction(ctx, b, ev.SenderUserID, act.ShortCode)
		if err != nil {
			return bot.CardEventResult{}, err
		}
		s.recordBotCardInteractionMemory(ctx, store, b, ev.SenderUserID, fmt.Sprintf("[点击按钮] 取消 %s", canceledAct.ShortCode), replyMD)
		return bot.CardEventResult{
			UpdatedCard: &domain.BotInteractiveCard{
				TaskID:   taskID,
				Source:   "Lagrangian",
				Title:    fmt.Sprintf("已取消 · %s", canceledAct.ShortCode),
				Desc:     canceledAct.TargetSummary,
				SubTitle: "已取消该待确认操作。",
			},
			ReplyMD: replyMD,
		}, nil

	default:
		return bot.CardEventResult{}, fmt.Errorf("不支持的确认按钮动作: %s", action)
	}
}

func (s *Service) recordBotCardInteractionMemory(ctx context.Context, store *storage.Store, b domain.BotInstance, sender, userAction, botReply string) {
	senderKey := strings.TrimSpace(sender)
	if senderKey == "" {
		senderKey = strings.TrimSpace(b.Options["owner_userid"])
	}
	if senderKey == "" {
		return
	}
	_ = store.UpsertProactiveBotChatMessage(ctx, b.ID, senderKey, userAction, botReply, botMemoryLimit(b)*2)
}
