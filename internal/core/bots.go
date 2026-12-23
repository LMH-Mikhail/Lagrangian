// 文件职责：管理机器人实例（BotInstance）、主动推送与订阅路由（BotRoute）、可靠发件箱（Outbox）、入站交互路由及后台调度器。
// 关键不变量：机器人凭据经 secretStore 加密保存；发件箱通过 DedupeKey 防重与指数退避重试保证至少一次可靠投递；
// 报告类路由（event_kind="report"）采用订阅制不设独立 Cron，杜绝与 ReportConfig 双 Cron 重复触发。

package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/components/bot"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/platform/secrets"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

// BotInstanceInput 表示创建或更新机器人实例的配置入参；Secret 仅写入加密 secretStore，不落入配置表。
type BotInstanceInput struct {
	Name    string            `json:"name"`
	Driver  string            `json:"driver"` // "wecom_aibot" | "wecom_webhook" | "wecom_app" | "generic_webhook"
	Secret  string            `json:"secret"`
	Roles   []string          `json:"roles"`
	Options map[string]string `json:"options"`
	Enabled *bool             `json:"enabled"`
}

// BotRouteInput 表示创建或更新机器人主动推送/事件订阅路由的入参。
// 当 EventKind 为 "report" 时，CronExpr 会被强制清空，改为订阅工作报告模板的定时生成事件。
type BotRouteInput struct {
	BotID     string            `json:"bot_id"`
	Name      string            `json:"name"`
	Role      string            `json:"role"`
	EventKind string            `json:"event_kind"` // "inspection" | "report" | "task_alert" | "inbound_command"
	CronExpr  string            `json:"cron_expr"`
	Filter    map[string]string `json:"filter"`
	Enabled   *bool             `json:"enabled"`
}

// ListBotInstances 返回全部已配置的机器人实例（不含明文凭据）。
func (s *Service) ListBotInstances(ctx context.Context) ([]domain.BotInstance, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListBotInstances(ctx)
}

// CreateBotInstance 校验驱动类型并加密持久化凭据，创建后异步同步长连接 Hub 以拉起双向监听。
func (s *Service) CreateBotInstance(ctx context.Context, in BotInstanceInput) (domain.BotInstance, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.BotInstance{}, err
	}
	name := strings.TrimSpace(in.Name)
	driver := strings.ToLower(strings.TrimSpace(in.Driver))
	if name == "" {
		return domain.BotInstance{}, fmt.Errorf("%w: 机器人名称不能为空", ErrValidation)
	}
	if !bot.IsSupportedDriver(driver) {
		return domain.BotInstance{}, fmt.Errorf("%w: 不支持的机器人驱动 %q", ErrValidation, in.Driver)
	}
	id := "bot-" + uuid.NewString()[:8]
	secretRef := ""
	if sec := strings.TrimSpace(in.Secret); sec != "" {
		secretRef = "bot." + id + ".secret"
		if err := s.secretStore.Set(secretRef, sec); err != nil {
			return domain.BotInstance{}, fmt.Errorf("保存机器人凭据失败: %w", err)
		}
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	roles := normalizeRoles(in.Roles)
	if len(roles) == 0 {
		roles = []string{"report"}
	}
	status := "idle"
	if !enabled {
		status = "disabled"
	}
	created, err := store.CreateBotInstance(ctx, domain.BotInstance{
		ID:        id,
		Name:      name,
		Driver:    driver,
		SecretRef: secretRef,
		Roles:     roles,
		Options:   in.Options,
		Enabled:   enabled,
		Status:    status,
	})
	if err != nil {
		return domain.BotInstance{}, err
	}
	s.syncAIBotHubAsync()
	return created, nil
}

// UpdateBotInstance 局部更新机器人实例配置与凭据，并触发长连接 Hub 重新同步连接状态。
func (s *Service) UpdateBotInstance(ctx context.Context, id string, in BotInstanceInput) (domain.BotInstance, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.BotInstance{}, err
	}
	updated, err := store.UpdateBotInstance(ctx, strings.TrimSpace(id), func(b *domain.BotInstance) error {
		if n := strings.TrimSpace(in.Name); n != "" {
			b.Name = n
		}
		if d := strings.ToLower(strings.TrimSpace(in.Driver)); d != "" {
			if !bot.IsSupportedDriver(d) {
				return fmt.Errorf("%w: 不支持的机器人驱动 %q", ErrValidation, d)
			}
			b.Driver = d
		}
		if in.Roles != nil {
			b.Roles = normalizeRoles(in.Roles)
		}
		if in.Options != nil {
			b.Options = in.Options
		}
		if in.Enabled != nil {
			b.Enabled = *in.Enabled
			if !b.Enabled {
				b.Status = "disabled"
			} else if b.Status == "disabled" {
				b.Status = "idle"
			}
		}
		if sec := strings.TrimSpace(in.Secret); sec != "" {
			if b.SecretRef == "" {
				b.SecretRef = "bot." + b.ID + ".secret"
			}
			if err := s.secretStore.Set(b.SecretRef, sec); err != nil {
				return fmt.Errorf("更新机器人凭据失败: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return domain.BotInstance{}, err
	}
	s.syncAIBotHubAsync()
	return updated, nil
}

// DeleteBotInstance 删除机器人实例、回收其加密凭据，并断开对应的长连接会话。
func (s *Service) DeleteBotInstance(ctx context.Context, id string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	b, err := store.GetBotInstance(ctx, strings.TrimSpace(id))
	if err != nil {
		return err
	}
	if err := store.DeleteBotInstance(ctx, b.ID); err != nil {
		return err
	}
	if b.SecretRef != "" {
		_ = s.secretStore.Delete(b.SecretRef)
	}
	s.syncAIBotHubAsync()
	return nil
}

// TestBotInstance 构造一条测试消息经 Outbox 立即投递至指定机器人，验证凭据与通道连通性。
func (s *Service) TestBotInstance(ctx context.Context, id, target, message string) (domain.OutboxMessage, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.OutboxMessage{}, err
	}
	b, err := store.GetBotInstance(ctx, strings.TrimSpace(id))
	if err != nil {
		return domain.OutboxMessage{}, err
	}
	if strings.TrimSpace(message) == "" {
		message = fmt.Sprintf("**Lagrangian 机器人连通性测试**\n- 实例：%s (`%s`)\n- 职责：%s\n- 时间：%s",
			b.Name, b.Driver, strings.Join(b.Roles, ", "), time.Now().Format(time.RFC3339))
	}
	msg, err := s.EnqueueOutboxForBot(ctx, b.ID, "test", target, "连通性测试", message, "")
	if err != nil {
		return domain.OutboxMessage{}, err
	}
	_, _ = s.FlushOutbox(ctx)
	list, _ := store.ListOutboxMessages(ctx, "", 20)
	for _, item := range list {
		if item.ID == msg.ID {
			return item, nil
		}
	}
	return msg, nil
}

// --- Bot Routes ---

// ListBotRoutes 返回全部机器人推送与事件订阅路由配置。
func (s *Service) ListBotRoutes(ctx context.Context) ([]domain.BotRoute, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListBotRoutes(ctx)
}

// CreateBotRoute 创建机器人推送或订阅路由；report 类路由按订阅制强制忽略独立 CronExpr。
func (s *Service) CreateBotRoute(ctx context.Context, in BotRouteInput) (domain.BotRoute, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.BotRoute{}, err
	}
	name := strings.TrimSpace(in.Name)
	eventKind := strings.ToLower(strings.TrimSpace(in.EventKind))
	if name == "" {
		return domain.BotRoute{}, fmt.Errorf("%w: 路由名称不能为空", ErrValidation)
	}
	if !isValidBotEventKind(eventKind) {
		return domain.BotRoute{}, fmt.Errorf("%w: 不支持的路由事件类型 %q", ErrValidation, in.EventKind)
	}
	cronExpr := strings.TrimSpace(in.CronExpr)
	if eventKind == "report" {
		// Report routes are event-driven subscriptions triggered by ReportConfig's own schedule.
		cronExpr = ""
	}
	if cronExpr != "" {
		if err := ValidateCronExpr(cronExpr); err != nil {
			return domain.BotRoute{}, fmt.Errorf("%w: %v", ErrValidation, err)
		}
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	return store.CreateBotRoute(ctx, domain.BotRoute{
		ID:        "route-" + uuid.NewString()[:8],
		BotID:     strings.TrimSpace(in.BotID),
		Name:      name,
		Role:      strings.TrimSpace(in.Role),
		EventKind: eventKind,
		CronExpr:  cronExpr,
		Filter:    in.Filter,
		Enabled:   enabled,
	})
}

// UpdateBotRoute 更新指定机器人推送或订阅路由，并持续强制 report 类路由不携带独立 CronExpr。
func (s *Service) UpdateBotRoute(ctx context.Context, id string, in BotRouteInput) (domain.BotRoute, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.BotRoute{}, err
	}
	return store.UpdateBotRoute(ctx, strings.TrimSpace(id), func(r *domain.BotRoute) error {
		if n := strings.TrimSpace(in.Name); n != "" {
			r.Name = n
		}
		r.BotID = strings.TrimSpace(in.BotID)
		r.Role = strings.TrimSpace(in.Role)
		if ek := strings.ToLower(strings.TrimSpace(in.EventKind)); ek != "" {
			if !isValidBotEventKind(ek) {
				return fmt.Errorf("%w: 不支持的路由事件类型 %q", ErrValidation, ek)
			}
			r.EventKind = ek
		}
		cronExpr := strings.TrimSpace(in.CronExpr)
		if r.EventKind == "report" {
			cronExpr = ""
		}
		if cronExpr != "" {
			if err := ValidateCronExpr(cronExpr); err != nil {
				return fmt.Errorf("%w: %v", ErrValidation, err)
			}
		}
		r.CronExpr = cronExpr
		if in.Filter != nil {
			r.Filter = in.Filter
		}
		if in.Enabled != nil {
			r.Enabled = *in.Enabled
		}
		return nil
	})
}

// DeleteBotRoute 删除指定机器人推送/订阅路由。
func (s *Service) DeleteBotRoute(ctx context.Context, id string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteBotRoute(ctx, strings.TrimSpace(id))
}

// TriggerBotRoute 手动或由 Cron 触发单条路由，生成巡检/报告/阻塞告警内容并写入 Outbox 立即投递。
// Cron 触发且配置 silent_when_empty 且无待关注条目时静默跳过；成功入队后同步写入机器人会话记忆以承接后续追问。
func (s *Service) TriggerBotRoute(ctx context.Context, routeID string, dedupeSuffix string) ([]domain.OutboxMessage, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	r, err := store.GetBotRoute(ctx, strings.TrimSpace(routeID))
	if err != nil {
		return nil, err
	}

	var title, contentMD string
	isCronRun := strings.TrimSpace(dedupeSuffix) != ""
	silentWhenEmpty := filterFlagEnabled(r.Filter, "silent_when_empty", false)
	switch r.EventKind {
	case "inspection":
		var hasItems bool
		title, contentMD, hasItems = s.buildInspectionMarkdownDetailed(ctx, r.Filter)
		if isCronRun && silentWhenEmpty && !hasItems {
			_ = store.MarkBotRouteRan(ctx, r.ID, time.Now().UTC())
			return nil, nil
		}
	case "report":
		subIDs := botRouteSubscribedReportConfigIDs(r)
		var snap domain.ReportSnapshot
		var found bool
		if len(subIDs) > 0 {
			for _, cid := range subIDs {
				if snaps, serr := store.ListReportSnapshots(ctx, cid, 1); serr == nil && len(snaps) > 0 {
					snap = snaps[0]
					found = true
					break
				}
			}
			if !found {
				generated, gerr := s.GenerateReport(ctx, GenerateReportInput{
					ConfigID: subIDs[0],
					Trigger:  "bot",
				})
				if gerr != nil {
					return nil, gerr
				}
				snap = generated
			}
		} else {
			if snaps, serr := store.ListReportSnapshots(ctx, "", 1); serr == nil && len(snaps) > 0 {
				snap = snaps[0]
				found = true
			}
			if !found {
				generated, gerr := s.GenerateReport(ctx, GenerateReportInput{Trigger: "bot"})
				if gerr != nil {
					return nil, gerr
				}
				snap = generated
			}
		}
		if snap.FactCheck.Enabled && !snap.FactCheck.Passed && !snap.FactCheck.ManuallyApproved {
			title = "⚠️ [推送已阻断] " + snap.Title
			contentMD = buildReportBlockedAlertBody(snap)
		} else {
			title = snap.Title
			contentMD = snap.RenderedMD
		}
	case "task_alert":
		var hasBlocked bool
		title, contentMD, hasBlocked = s.buildBlockedTaskAlertMarkdownDetailed(ctx, r.Filter)
		if isCronRun && silentWhenEmpty && !hasBlocked {
			_ = store.MarkBotRouteRan(ctx, r.ID, time.Now().UTC())
			return nil, nil
		}
	default:
		title = r.Name
		contentMD = fmt.Sprintf("**%s**\n触发时间：%s", r.Name, time.Now().Format("2006-01-02 15:04"))
	}

	dedupeBase := ""
	if dedupeSuffix != "" {
		dedupeBase = "route:" + r.ID + ":" + dedupeSuffix
	}
	target := strings.TrimSpace(r.Filter["target"])

	var queued []domain.OutboxMessage
	if r.BotID != "" {
		dk := ""
		if dedupeBase != "" {
			dk = dedupeBase + ":" + r.BotID
		}
		m, err := s.EnqueueOutboxForBot(ctx, r.BotID, r.Role, target, title, contentMD, dk)
		if err != nil {
			return nil, err
		}
		queued = append(queued, m)
	} else {
		role := r.Role
		if role == "" {
			role = r.EventKind
		}
		msgs, err := s.EnqueueOutboxByRole(ctx, role, target, title, contentMD, dedupeBase)
		if err != nil {
			return nil, err
		}
		queued = msgs
	}
	_ = store.MarkBotRouteRan(ctx, r.ID, time.Now().UTC())
	_, _ = s.FlushOutbox(ctx)
	// Record proactive push into bot conversation memory so follow-up replies have context.
	for _, qm := range queued {
		if botInst, berr := store.GetBotInstance(ctx, qm.BotID); berr == nil {
			memSender := strings.TrimSpace(qm.Target)
			if memSender == "" {
				memSender = strings.TrimSpace(botInst.Options["owner_userid"])
			}
			if memSender != "" {
				prefix := "[主动推送·" + title + "]"
				_ = store.UpsertProactiveBotChatMessage(ctx, botInst.ID, memSender, prefix, prefix+"\n"+contentMD, botMemoryLimit(botInst)*2)
			}
		}
	}
	return queued, nil
}

// --- Outbox Delivery & Disconnect Recovery ---

// ListOutboxMessages 按状态筛选并列出机器人发件箱历史与待投递消息。
func (s *Service) ListOutboxMessages(ctx context.Context, status string, limit int) ([]domain.OutboxMessage, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListOutboxMessages(ctx, status, limit)
}

// RetryOutboxMessage 重置指定失败/死信发件箱消息的重试计数并立即触发一次 Outbox 刷新投递。
func (s *Service) RetryOutboxMessage(ctx context.Context, id string) (domain.OutboxFlushResult, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.OutboxFlushResult{}, err
	}
	if err := store.ResetOutboxForRetry(ctx, strings.TrimSpace(id)); err != nil {
		return domain.OutboxFlushResult{}, err
	}
	return s.FlushOutbox(ctx)
}

// DeleteOutboxMessage 删除指定的发件箱消息记录。
func (s *Service) DeleteOutboxMessage(ctx context.Context, id string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteOutboxMessage(ctx, strings.TrimSpace(id))
}

// EnqueueOutboxForBot 向指定机器人实例写入一条待投递发件箱消息；提供 DedupeKey 时由存储层保证幂等去重。
func (s *Service) EnqueueOutboxForBot(ctx context.Context, botID, role, target, title, contentMD, dedupeKey string) (domain.OutboxMessage, error) {
	return s.EnqueueOutboxCardForBot(ctx, botID, role, target, title, contentMD, nil, dedupeKey)
}

// EnqueueOutboxCardForBot 向指定机器人实例写入一条带可选交互式卡片载荷的发件箱消息。
func (s *Service) EnqueueOutboxCardForBot(ctx context.Context, botID, role, target, title, contentMD string, card *domain.BotInteractiveCard, dedupeKey string) (domain.OutboxMessage, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.OutboxMessage{}, err
	}
	b, err := store.GetBotInstance(ctx, strings.TrimSpace(botID))
	if err != nil {
		return domain.OutboxMessage{}, err
	}
	msg, _, err := store.EnqueueOutboxMessage(ctx, domain.OutboxMessage{
		BotID:       b.ID,
		BotName:     b.Name,
		Role:        strings.TrimSpace(role),
		Target:      strings.TrimSpace(target),
		Title:       strings.TrimSpace(title),
		ContentMD:   contentMD,
		CardJSON:    marshalInteractiveCard(card),
		DedupeKey:   strings.TrimSpace(dedupeKey),
		Status:      "pending",
		MaxAttempts: 5,
	})
	return msg, err
}

// EnqueueOutboxByRole 将消息按职责标签（role）精确扇出至已启用且具备该职责的机器人，
// 通过 "<dedupeBase>:<botID>" 组合去重键确保每台独立机器人各自幂等且不越权串发。
func (s *Service) EnqueueOutboxByRole(ctx context.Context, role, target, title, contentMD, dedupeBase string) ([]domain.OutboxMessage, error) {
	return s.EnqueueOutboxCardByRole(ctx, role, target, title, contentMD, nil, dedupeBase)
}

// EnqueueOutboxCardByRole 将带可选交互式按钮卡片的消息按职责标签扇出至匹配的已启用机器人。
func (s *Service) EnqueueOutboxCardByRole(ctx context.Context, role, target, title, contentMD string, card *domain.BotInteractiveCard, dedupeBase string) ([]domain.OutboxMessage, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	role = strings.ToLower(strings.TrimSpace(role))
	bots, err := store.ListBotInstances(ctx)
	if err != nil {
		return nil, err
	}
	cardJSON := marshalInteractiveCard(card)
	out := make([]domain.OutboxMessage, 0)
	for _, b := range bots {
		if !b.Enabled || !botHasRole(b, role) {
			continue
		}
		dk := ""
		if dedupeBase != "" {
			dk = dedupeBase + ":" + b.ID
		}
		m, inserted, err := store.EnqueueOutboxMessage(ctx, domain.OutboxMessage{
			BotID:       b.ID,
			BotName:     b.Name,
			Role:        role,
			Target:      strings.TrimSpace(target),
			Title:       strings.TrimSpace(title),
			ContentMD:   contentMD,
			CardJSON:    cardJSON,
			DedupeKey:   dk,
			Status:      "pending",
			MaxAttempts: 5,
		})
		if err == nil && inserted {
			out = append(out, m)
		}
	}
	return out, nil
}

// FlushOutbox 拉取所有到期可投递的 Outbox 消息并调用通道驱动发送：
// 瞬时网络或断连错误按指数退避（15s 起步、上限 5m）自动重试，超过 MaxAttempts 后转入 dead 死信态。
func (s *Service) FlushOutbox(ctx context.Context) (domain.OutboxFlushResult, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.OutboxFlushResult{}, err
	}
	due, err := store.ListDueOutboxMessages(ctx, time.Now().UTC(), 30)
	if err != nil {
		return domain.OutboxFlushResult{}, err
	}
	var res domain.OutboxFlushResult
	for _, m := range due {
		res.Processed++
		b, err := store.GetBotInstance(ctx, m.BotID)
		if err != nil {
			_ = store.MarkOutboxFailed(ctx, m.ID, m.MaxAttempts, m.MaxAttempts, "目标机器人实例不存在", time.Now().UTC())
			res.Dead++
			continue
		}
		if !b.Enabled {
			nextRetry := time.Now().UTC().Add(60 * time.Second)
			_ = store.MarkOutboxFailed(ctx, m.ID, m.Attempts, m.MaxAttempts, "机器人实例已停用，暂停发送", nextRetry)
			res.Failed++
			continue
		}
		ch, err := s.buildBotChannel(b)
		if err != nil {
			attempts := m.Attempts + 1
			_ = store.MarkOutboxFailed(ctx, m.ID, attempts, m.MaxAttempts, err.Error(), retryBackoff(attempts))
			_ = store.UpdateBotHeartbeat(ctx, b.ID, "degraded", err.Error())
			if attempts >= m.MaxAttempts {
				res.Dead++
			} else {
				res.Failed++
			}
			continue
		}
		payloadMD := ensureBotMessageHeader(m.Title, m.ContentMD)
		var sendErr error
		if strings.TrimSpace(m.CardJSON) != "" {
			if ic, ok := ch.(components.BotInteractiveChannel); ok {
				var card domain.BotInteractiveCard
				if uerr := json.Unmarshal([]byte(m.CardJSON), &card); uerr == nil && len(card.Buttons) > 0 {
					sendErr = ic.SendInteractiveCard(ctx, m.Target, card, payloadMD)
				} else {
					sendErr = ch.SendMarkdown(ctx, m.Target, payloadMD)
				}
			} else {
				sendErr = ch.SendMarkdown(ctx, m.Target, payloadMD)
			}
		} else {
			sendErr = ch.SendMarkdown(ctx, m.Target, payloadMD)
		}
		if sendErr != nil {
			attempts := m.Attempts + 1
			_ = store.MarkOutboxFailed(ctx, m.ID, attempts, m.MaxAttempts, sendErr.Error(), retryBackoff(attempts))
			_ = store.UpdateBotHeartbeat(ctx, b.ID, "degraded", sendErr.Error())
			if attempts >= m.MaxAttempts {
				res.Dead++
			} else {
				res.Failed++
			}
			continue
		}
		_ = store.MarkOutboxSent(ctx, m.ID, m.Attempts+1)
		_ = store.UpdateBotHeartbeat(ctx, b.ID, "online", "")
		res.Sent++
	}
	return res, nil
}

// --- Inbound Interactive Bot Router ---

// HandleBotInbound 处理发往指定机器人的入站交互消息：
// 先执行角色隔离校验与确定性斜杠命令/两阶段确认快路径，其余自然语言消息统一进入动态 Tool Calling 对话引擎，
// 并在成功回复后自动将本轮问答持久化至多轮会话记忆。
func (s *Service) HandleBotInbound(ctx context.Context, botID, sender, rawText string) (domain.BotInboundResult, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.BotInboundResult{}, err
	}
	b, err := store.GetBotInstance(ctx, strings.TrimSpace(botID))
	if err != nil {
		return domain.BotInboundResult{}, err
	}
	text := strings.TrimSpace(rawText)
	sender = strings.TrimSpace(sender)
	res := domain.BotInboundResult{BotID: b.ID, BotName: b.Name}

	// Auto-capture default push recipient on first inbound DM for bidirectional channels.
	autoBoundOwner := false
	if botSupportsOwnerAutoBind(b) && sender != "" && strings.TrimSpace(b.Options["owner_userid"]) == "" {
		if updated, uerr := store.UpdateBotInstance(ctx, b.ID, func(cur *domain.BotInstance) error {
			if cur.Options == nil {
				cur.Options = map[string]string{}
			}
			if strings.TrimSpace(cur.Options["owner_userid"]) == "" {
				cur.Options["owner_userid"] = sender
			}
			return nil
		}); uerr == nil {
			b = updated
			autoBoundOwner = true
			log.Printf("[bot] bot=%s driver=%s auto-bound owner_userid=%s", b.ID, b.Driver, sender)
		}
	}

	if text == "" {
		res.Intent = "empty"
		res.ReplyMD = "请输入指令或自然语言问题（快捷控制命令：`/help`、`/id`、`/clear`、`/stop`、`/tasks`、`/decisions`、`/decide`、`/confirm`、`/cancel-action`、`/inspect`、`/report`）。"
		res.Handled = true
		return res, nil
	}

	// 0.0 Capability help
	if text == "/help" || text == "帮助" {
		res.Intent = "help"
		runnerHelp := "- **自主执行**：查模板/Runner/运行队列/分步与最终结果、单条或按工单批量入队（多仓/基线/串并发/定时）、编辑/启动/取消运行与批次、清理 Worktree、预检与 Runner 健康检查、待决策回复、管理工作流模板"
		if s.Config().Components.Runner.EnableAutoPickup {
			runnerHelp += "与自动接单规则"
		}
		res.ReplyMD = strings.Join([]string{
			"**Lagrangian 机器人对话操作能力（全模块已打通）**",
			"- **星轨总览**：查看全局态势快照（任务/阻塞/仓库/工作站/组件状态）",
			"- **任务台账**：查任务/详情、新建/更新/归档/删除任务、记进展/删进展、绑仓库分支、扫描并绑定提交/Rebase 核对、手动绑定或解绑工单与 MR、一键同步工单状态与分支 MR",
			runnerHelp,
			"- **项目与代码**：查工作站与仓库、同步仓库源/扫描本地仓、搜索远端分支、配置默认基线分支、刷新远端分支、预览并确认切换/创建本地分支、管理仓库源与工作站目录配置",
			"- **工单与 MR**：查工单列表与单条工单详情、管理本地跟进状态、查 MR/PR 与远端分支提交",
			"- **知识库**：全文检索、查库/目录/读全文/双向链接、同步知识库、新建/覆写文档、挂载或删除知识库",
			"- **工作报告与 AI 对话**：按配置或自定义周期生成报告、管理报告配置/历史快照/推送；查/同步/忽略恢复 AI 对话并关联任务",
			"- **系统运维（非凭据）**：查组件与配置、测试外部连接与模型、切换 LLM 路由、管理与触发机器人定时路由、刷新/重发发件箱（明文密钥与当前机器人启停受安全保护，需在白屏操作）",
			"- **快捷指令**：`/tasks`、`/new 标题`、`/progress 任务：进展`、`/run 任务 [模板]`、`/decisions`、`/decide D1 结论`、`/confirm [C1]`、`/cancel-action [C1]`、`/inspect`、`/report`、`/clear`、`/stop`",
			"高风险操作会先返回预览与编号 `C#`，回复 `/confirm C#` 或「确认」后执行。",
		}, "\n")
		res.Handled = true
		return res, nil
	}

	// 0. Clear multi-turn conversation context
	if text == "/clear" || text == "清空上下文" || text == "重置对话" || text == "新对话" {
		res.Intent = "clear_memory"
		if sender != "" {
			_ = store.ClearBotChatMessages(ctx, b.ID, sender)
		}
		res.ReplyMD = "已清空当前会话上下文，后续对话将从新上下文开始。"
		res.Handled = true
		return res, nil
	}

	// 0.1 Abort any in-flight request for this (bot, sender) immediately.
	if strings.EqualFold(text, "/stop") || strings.EqualFold(text, "/cancel") || text == "停止" || text == "终止" {
		res.Intent = "stop"
		if n := s.cancelBotInFlight(b.ID, sender); n > 0 {
			res.ReplyMD = fmt.Sprintf("已中止当前正在处理的 %d 条请求。", n)
		} else {
			res.ReplyMD = "当前没有正在执行中的请求。"
		}
		res.Handled = true
		return res, nil
	}

	parentCtx := ctx
	ctx, releaseInFlight := s.registerBotInFlight(parentCtx, b.ID, sender)
	defer releaseInFlight()

	// Persist inbound user + assistant turns into multi-turn memory on exit.
	defer func() {
		if sender != "" && res.Handled && res.Intent != "error" && res.Intent != "cancelled" && strings.TrimSpace(res.ReplyMD) != "" {
			maxKeep := botMemoryLimit(b) * 2
			_ = store.AppendBotChatMessage(parentCtx, b.ID, sender, "user", text, maxKeep)
			_ = store.AppendBotChatMessage(parentCtx, b.ID, sender, "assistant", res.ReplyMD, maxKeep)
		}
	}()

	// 0.5 Query / bind sender userid
	if text == "/id" || text == "我的id" || text == "我的ID" || strings.EqualFold(text, "userid") || text == "我的userid" || text == "绑定推送" {
		res.Intent = "whoami"
		if sender == "" {
			res.ReplyMD = "当前消息未携带发送人 `userid`。"
		} else {
			if botSupportsOwnerAutoBind(b) && strings.TrimSpace(b.Options["owner_userid"]) != sender {
				_, _ = store.UpdateBotInstance(ctx, b.ID, func(cur *domain.BotInstance) error {
					if cur.Options == nil {
						cur.Options = map[string]string{}
					}
					cur.Options["owner_userid"] = sender
					return nil
				})
			}
			res.ReplyMD = fmt.Sprintf("当前会话发送人 `userid` 为：`%s`\n已自动写入机器人「%s」的默认推送用户 (`owner_userid`)。", sender, b.Name)
		}
		res.Handled = true
		return res, nil
	}

	_ = autoBoundOwner

	// Deterministic slash-command fast paths; natural language flows directly into
	// dynamic Tool Calling (runBotConversation) below.

	// 1. Task list / status query
	if text == "/tasks" {
		res.Intent = "list_tasks"
		tasks, _ := store.ListTasks(ctx, storage.TaskFilter{IncludeArchived: false})
		if len(tasks) == 0 {
			res.ReplyMD = "当前台账暂无进行中的任务。"
		} else {
			var lines []string
			lines = append(lines, fmt.Sprintf("**当前未归档任务（共 %d 项）**", len(tasks)))
			for i, t := range tasks {
				if i >= 12 {
					lines = append(lines, fmt.Sprintf("…其余 %d 项请在 Web 台账查看", len(tasks)-12))
					break
				}
				extra := ""
				if t.Blocker != "" {
					extra = " · 阻塞：" + t.Blocker
				} else if t.NextAction != "" {
					extra = " · 下一步：" + t.NextAction
				}
				lines = append(lines, fmt.Sprintf("- [%s] **%s**（%s）%s", t.Status, t.Title, t.Priority, extra))
			}
			res.ReplyMD = strings.Join(lines, "\n")
		}
		res.Handled = true
		return res, nil
	}

	// 2. Create task (requires task_entry role)
	if strings.HasPrefix(text, "/new ") || text == "/new" {
		res.Intent = "create_task"
		if !botHasAnyRole(b, "task_entry", "all") {
			res.ReplyMD = fmt.Sprintf("当前机器人「%s」职责为 `%s`，未授予 `task_entry` 录入权限。", b.Name, strings.Join(b.Roles, ", "))
			res.Handled = true
			return res, nil
		}
		title := strings.TrimSpace(strings.TrimLeft(strings.TrimPrefix(text, "/new"), "：: "))
		if title == "" {
			res.ReplyMD = "请提供任务标题，例如：`/new 完成接口联调`"
			res.Handled = true
			return res, nil
		}
		t, err := s.CreateTask(ctx, CreateTaskInput{Title: title, Status: "in_progress", Priority: "medium"})
		if err != nil {
			return res, err
		}
		res.ReplyMD = fmt.Sprintf("已创建任务 **%s**（ID: `%s`，状态：`%s`）。", t.Title, t.ID, t.Status)
		res.Handled = true
		return res, nil
	}

	// 3. Log progress (requires task_entry role)
	if strings.HasPrefix(text, "/progress ") || text == "/progress" {
		res.Intent = "add_progress"
		if !botHasAnyRole(b, "task_entry", "all") {
			res.ReplyMD = fmt.Sprintf("当前机器人「%s」未授予 `task_entry` 权限，无法写入进展。", b.Name)
			res.Handled = true
			return res, nil
		}
		rest := strings.TrimSpace(strings.TrimLeft(strings.TrimPrefix(text, "/progress"), "：: "))
		taskHint, body := splitFirstColon(rest)
		if taskHint == "" || body == "" {
			res.ReplyMD = "格式示例：`/progress 任务关键词：已完成接口联调`"
			res.Handled = true
			return res, nil
		}
		tasks, _ := store.ListTasks(ctx, storage.TaskFilter{Search: taskHint, IncludeArchived: false})
		if len(tasks) == 0 {
			res.ReplyMD = fmt.Sprintf("未找到匹配「%s」的未归档任务。", taskHint)
			res.Handled = true
			return res, nil
		}
		target := tasks[0]
		if _, err := s.AddProgress(ctx, target.ID, AddProgressInput{
			Title:  "机器人记录",
			Body:   body,
			Source: "bot:" + b.Name,
		}); err != nil {
			return res, err
		}
		res.ReplyMD = fmt.Sprintf("已为任务 **%s** 追加进展：%s", target.Title, body)
		res.Handled = true
		return res, nil
	}

	// 4. Inspection trigger (requires inspection role)
	if text == "/inspect" {
		res.Intent = "inspection"
		if !botHasAnyRole(b, "inspection", "all") {
			res.ReplyMD = fmt.Sprintf("当前机器人「%s」未授予 `inspection` 巡检职责。", b.Name)
			res.Handled = true
			return res, nil
		}
		bot.EmitStreamProgress(ctx, "**正在执行实时巡检…**\n- ⏳ 拉取任务、外部工单与合并请求状态")
		_, md := s.buildInspectionMarkdown(ctx, s.resolveBotInspectionFilter(ctx, b))
		res.ReplyMD = md
		res.Handled = true
		return res, nil
	}

	// 5. On-demand Report / Digest
	if text == "/report" || text == "/weekly" {
		res.Intent = "report"
		if !botHasAnyRole(b, "report", "digest", "all") {
			res.ReplyMD = fmt.Sprintf("当前机器人「%s」未授予 `report` / `digest` 汇报职责。", b.Name)
			res.Handled = true
			return res, nil
		}
		periodType := "daily"
		if text == "/weekly" {
			periodType = "weekly"
		}
		var matchedCfgID string
		if cfgs, cerr := store.ListReportConfigs(ctx); cerr == nil && len(cfgs) > 0 {
			for _, c := range cfgs {
				if strings.EqualFold(strings.TrimSpace(c.PeriodType), periodType) {
					matchedCfgID = c.ID
					break
				}
			}
			if matchedCfgID == "" && periodType == "weekly" {
				for _, c := range cfgs {
					if strings.EqualFold(strings.TrimSpace(c.PeriodType), "custom") &&
						c.PeriodRule != nil && c.PeriodRule.Mode == "weekday_range" {
						matchedCfgID = c.ID
						break
					}
				}
			}
		}
		req := GenerateReportInput{ConfigID: matchedCfgID}
		if matchedCfgID == "" {
			start, end := resolveReportPeriod(periodType, "", "")
			req.PeriodStart = start
			req.PeriodEnd = end
		}
		bot.EmitStreamProgress(ctx, "**正在生成工作报告…**\n- ⏳ 汇聚周期事实证据并撰写报告")
		snap, err := s.GenerateReport(ctx, req)
		if err != nil {
			return res, err
		}
		res.ReplyMD = snap.RenderedMD
		res.Handled = true
		return res, nil
	}

	// 5.5 Enqueue autonomous task run (requires task_entry role)
	if strings.HasPrefix(text, "/run ") || text == "/run" {
		res.Intent = "enqueue_auto_run"
		if !botHasAnyRole(b, "task_entry", "all") {
			res.ReplyMD = fmt.Sprintf("当前机器人「%s」未授予 `task_entry` 权限，无法提交自主执行任务。", b.Name)
			res.Handled = true
			return res, nil
		}
		rest := strings.TrimSpace(strings.TrimLeft(strings.TrimPrefix(text, "/run"), "：: "))
		parts := strings.Fields(rest)
		if len(parts) == 0 {
			var tplIDs []string
			if tpls, terr := store.ListWorkflowTemplates(ctx); terr == nil {
				for _, tpl := range tpls {
					if tpl.Enabled {
						tplIDs = append(tplIDs, tpl.ID)
					}
				}
			}
			if len(tplIDs) == 0 {
				tplIDs = []string{"feature"}
			}
			res.ReplyMD = fmt.Sprintf("格式示例：`/run 任务关键词 [%s]`", strings.Join(tplIDs, "|"))
			res.Handled = true
			return res, nil
		}
		taskHint := parts[0]
		tplID := "feature"
		if len(parts) >= 2 {
			tplID = strings.ToLower(strings.TrimSpace(parts[1]))
		}
		tasks, _ := store.ListTasks(ctx, storage.TaskFilter{Search: taskHint, IncludeArchived: false})
		if len(tasks) == 0 {
			res.ReplyMD = fmt.Sprintf("未找到匹配「%s」的未归档任务。", taskHint)
			res.Handled = true
			return res, nil
		}
		target := tasks[0]
		run, err := s.EnqueueAutoRun(ctx, EnqueueAutoRunInput{
			TaskID:       target.ID,
			TemplateID:   tplID,
			ScheduleMode: "immediate",
		})
		if err != nil {
			res.ReplyMD = fmt.Sprintf("自主执行入队失败：%v", err)
			res.Handled = true
			return res, nil
		}
		res.ReplyMD = fmt.Sprintf("已将任务 **%s** 加入自主执行队列（RunID: `%s` · 模板：`%s` · 模式：`%s` · 调度：`%s`）。",
			target.Title, run.Run.ID, run.Run.TemplateID, run.Run.ExecutionMode, run.Run.ScheduleMode)
		res.Handled = true
		return res, nil
	}

	// 5.6 List / Answer / Cancel pending workflow decisions
	if text == "/decisions" {
		res.Intent = "list_decisions"
		decs, err := s.ListAutoRunDecisions(ctx, "open", "", 30)
		if err != nil {
			res.ReplyMD = fmt.Sprintf("查询待决策问题失败：%v", err)
			res.Handled = true
			return res, nil
		}
		if len(decs) == 0 {
			res.ReplyMD = "当前没有等待人工决策的工作流问题。"
			res.Handled = true
			return res, nil
		}
		var lines []string
		lines = append(lines, fmt.Sprintf("**当前待决策问题（共 %d 项）**", len(decs)))
		for _, d := range decs {
			stLabel := "已推送"
			if d.Status == "deferred" {
				stLabel = "静默留存中"
			}
			lines = append(lines, fmt.Sprintf("- **`%s`** [%s] **%s**（步骤：%s）\n  问题：%s", d.ShortCode, stLabel, d.TaskTitle, d.StageName, d.Question))
			if len(d.Options) > 0 {
				lines = append(lines, "  选项："+strings.Join(d.Options, " / "))
			}
		}
		lines = append(lines, "\n回复 `/decide D1 你的决定` 继续执行，或 `/cancel-decision D1` 取消对应运行；也可直接用自然语言一次回复多条。")
		res.ReplyMD = strings.Join(lines, "\n")
		res.Handled = true
		return res, nil
	}

	if strings.HasPrefix(text, "/decide") {
		res.Intent = "answer_decision"
		rest := strings.TrimSpace(strings.TrimPrefix(text, "/decide"))
		parts := strings.SplitN(rest, " ", 2)
		if len(parts) < 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
			res.ReplyMD = "格式示例：`/decide D1 采用方案A，兼容老接口`"
			res.Handled = true
			return res, nil
		}
		code := strings.TrimSpace(parts[0])
		answer := strings.TrimSpace(parts[1])
		by := "bot:" + b.Name
		if sender != "" {
			by = "bot:" + b.Name + ":" + sender
		}
		dec, detail, err := s.AnswerAutoRunDecision(ctx, code, answer, by, false)
		if err != nil {
			res.ReplyMD = fmt.Sprintf("提交决策失败：%v", err)
			res.Handled = true
			return res, nil
		}
		res.ReplyMD = fmt.Sprintf("已记录决策 **`%s`**（任务：**%s** · 步骤：%s）：\n- 决定：%s\n- 工作流（`%s`）已重新入队并自动从断点续跑。",
			dec.ShortCode, dec.TaskTitle, dec.StageName, dec.Answer, detail.Run.ID)
		res.Handled = true
		return res, nil
	}

	if strings.HasPrefix(text, "/cancel-decision") {
		res.Intent = "cancel_decision"
		rest := strings.TrimSpace(strings.TrimPrefix(text, "/cancel-decision"))
		parts := strings.SplitN(rest, " ", 2)
		code := strings.TrimSpace(parts[0])
		if code == "" {
			res.ReplyMD = "格式示例：`/cancel-decision D1 [取消原因]`"
			res.Handled = true
			return res, nil
		}
		reason := "用户通过机器人取消"
		if len(parts) > 1 && strings.TrimSpace(parts[1]) != "" {
			reason = strings.TrimSpace(parts[1])
		}
		by := "bot:" + b.Name
		if sender != "" {
			by = "bot:" + b.Name + ":" + sender
		}
		dec, _, err := s.AnswerAutoRunDecision(ctx, code, reason, by, true)
		if err != nil {
			res.ReplyMD = fmt.Sprintf("取消待决策任务失败：%v", err)
			res.Handled = true
			return res, nil
		}
		res.ReplyMD = fmt.Sprintf("已取消待决策问题 **`%s`** 及其对应工作流任务（**%s**）。", dec.ShortCode, dec.TaskTitle)
		res.Handled = true
		return res, nil
	}

	// 5.65 Fast-path direct reply to external orchestrator issues (e.g. "回复 TASK-123：..." or "/reply TASK-123 ...")
	if extRef, extMsg, extResume, ok := parseExternalRunQuickReply(text); ok {
		if !canBotWriteTools(b) && strings.EqualFold(strings.TrimSpace(b.Options["tool_policy"]), "read_only") {
			res.Intent = "reply_external_run"
			res.ReplyMD = "当前机器人处于只读模式，无法向外部编排平台回传回复。"
			res.Handled = true
			return res, nil
		}
		replyRes, run, err := s.ReplyExternalRun(ctx, extRef, extMsg, extResume)
		if err == nil {
			res.Intent = "reply_external_run"
			var extra []string
			if replyRes.MentionedAgent != "" {
				extra = append(extra, fmt.Sprintf("已 `@%s` 唤醒", replyRes.MentionedAgent))
			}
			if replyRes.StatusChanged {
				extra = append(extra, fmt.Sprintf("状态已切换为 `%s`", replyRes.IssueStatus))
			} else if !extResume {
				extra = append(extra, "仅留言（未触发续跑）")
			}
			statusNote := ""
			if len(extra) > 0 {
				statusNote = "\n- 执行动作：" + strings.Join(extra, "，")
			}
			linkLine := ""
			if u := nonEmpty(replyRes.WebURL, run.WebURL); u != "" {
				linkLine = fmt.Sprintf("\n- 链接：[%s](%s)", replyRes.ExternalKey, u)
			}
			res.ReplyMD = fmt.Sprintf("已将反馈回传至 **%s** 工单 **`%s`**（%s）：\n- 评论内容：%s%s%s",
				nonEmpty(replyRes.Provider, "外部编排"), replyRes.ExternalKey, run.Title, truncateRunes(extMsg, 300), statusNote, linkLine)
			res.Handled = true
			return res, nil
		}
		// Only intercept error if user explicitly used "/reply"; natural "回复 KEY..." falls through if KEY isn't a synced ExternalRun.
		if strings.HasPrefix(text, "/reply") {
			res.Intent = "reply_external_run"
			res.ReplyMD = fmt.Sprintf("回传外部任务反馈失败：%v", err)
			res.Handled = true
			return res, nil
		}
	}

	// 5.7 Two-phase confirmation fast-path for high-risk bot actions (/confirm, /cancel-action)
	if strings.HasPrefix(text, "/confirm") {
		res.Intent = "confirm_action"
		code := strings.TrimSpace(strings.TrimPrefix(text, "/confirm"))
		_, replyMD, err := s.ConfirmBotPendingAction(ctx, b, sender, code)
		if err != nil {
			res.ReplyMD = "确认执行失败：" + err.Error()
		} else {
			res.ReplyMD = replyMD
		}
		res.Handled = true
		return res, nil
	}

	if strings.HasPrefix(text, "/cancel-action") {
		res.Intent = "cancel_action"
		code := strings.TrimSpace(strings.TrimPrefix(text, "/cancel-action"))
		_, replyMD, err := s.CancelBotPendingAction(ctx, b, sender, code)
		if err != nil {
			res.ReplyMD = "取消操作失败：" + err.Error()
		} else {
			res.ReplyMD = replyMD
		}
		res.Handled = true
		return res, nil
	}

	if code, matched := parseChineseConfirmAction(text); matched {
		pending, _ := store.ListBotPendingActions(ctx, b.ID, normalizeBotSenderKey(sender), "pending", 5)
		if len(pending) > 0 || code != "" {
			res.Intent = "confirm_action"
			_, replyMD, err := s.ConfirmBotPendingAction(ctx, b, sender, code)
			if err != nil {
				res.ReplyMD = "确认执行失败：" + err.Error()
			} else {
				res.ReplyMD = replyMD
			}
			res.Handled = true
			return res, nil
		}
	}
	if code, matched := parseChineseCancelAction(text); matched {
		pending, _ := store.ListBotPendingActions(ctx, b.ID, normalizeBotSenderKey(sender), "pending", 5)
		if len(pending) > 0 || code != "" {
			res.Intent = "cancel_action"
			_, replyMD, err := s.CancelBotPendingAction(ctx, b, sender, code)
			if err != nil {
				res.ReplyMD = "取消操作失败：" + err.Error()
			} else {
				res.ReplyMD = replyMD
			}
			res.Handled = true
			return res, nil
		}
	}

	// 6. General conversational agent (multi-turn memory + dynamic generic Tool Calling / optional external Runner bridge)
	turnStart := time.Now().UTC().Add(-1 * time.Second)
	replyMD, intent, convErr := s.runBotConversation(ctx, b, sender, text)
	if convErr != nil {
		if ctx.Err() != nil && parentCtx.Err() == nil {
			res.Intent = "cancelled"
			res.ReplyMD = "已按指令中止本次请求。"
		} else {
			res.Intent = "error"
			res.ReplyMD = "对话处理失败：" + convErr.Error()
		}
		res.Handled = true
		return res, nil
	}
	res.Intent = intent
	res.ReplyMD = replyMD
	res.Handled = true
	// 若本轮对话中的工具调用刚刚挂起了 C# 高风险二次确认操作，附带可点击按钮卡片供一键确认或取消。
	if pendingActs, perr := store.ListBotPendingActions(ctx, b.ID, normalizeBotSenderKey(sender), "pending", 3); perr == nil && len(pendingActs) > 0 {
		latest := pendingActs[0]
		if !latest.CreatedAt.Before(turnStart) {
			card := buildGenericPendingActionCard(latest)
			res.Card = &card
		}
	}
	return res, nil
}

// --- Background Scheduler (Outbox Retry + Cron + WeCom AI Bot WS Hub) ---

// StartBackgroundWorkers 启动全局后台常驻工作协程：
// 包含双向机器人长连接 Hub、CLI 模型预热、启动期孤立环境锁与中断运行自恢复，
// 以及 Outbox 重试（10s）、Cron 调度（30s）、自主执行轮询（5s）与自动关联巡检（5m）定时循环。
func (s *Service) StartBackgroundWorkers(ctx context.Context) {
	s.mu.Lock()
	if s.botHub == nil {
		s.botHub = bot.NewAIBotHub(
			func(hctx context.Context, botID, sender, text string) (string, error) {
				r, err := s.HandleBotInbound(hctx, botID, sender, text)
				return r.ReplyMD, err
			},
			func(rctx context.Context, botID, status, lastErr string) {
				if store, _, err := s.requireStore(); err == nil {
					_ = store.UpdateBotHeartbeat(rctx, botID, status, lastErr)
				}
			},
		)
		s.botHub.SetRichInboundHandler(func(hctx context.Context, botID, sender, text string) (string, *domain.BotInteractiveCard, error) {
			r, err := s.HandleBotInbound(hctx, botID, sender, text)
			return r.ReplyMD, r.Card, err
		})
		s.botHub.SetCardEventHandler(s.HandleBotCardEvent)
	}
	s.schedulerCtx = ctx
	s.mu.Unlock()

	s.syncAIBotHubAsync()
	go s.WarmCLIProfiles(ctx)
	if cleaned := s.CleanupStaleEnvLocks(ctx); cleaned > 0 {
		log.Printf("[runner/env-lock] cleaned %d stale environment lock(s) on startup", cleaned)
	}
	s.RecoverInterruptedAutoRuns(ctx)

	go func() {
		outboxTicker := time.NewTicker(10 * time.Second)
		cronTicker := time.NewTicker(30 * time.Second)
		runnerTicker := time.NewTicker(5 * time.Second)
		autoLinkTicker := time.NewTicker(5 * time.Minute)
		memEvictTicker := time.NewTicker(1 * time.Hour)
		defer outboxTicker.Stop()
		defer cronTicker.Stop()
		defer runnerTicker.Stop()
		defer autoLinkTicker.Stop()
		defer memEvictTicker.Stop()

		for {
			select {
			case <-ctx.Done():
				s.mu.RLock()
				hub := s.botHub
				s.mu.RUnlock()
				if hub != nil {
					hub.StopAll()
				}
				return
			case <-outboxTicker.C:
				if _, err := s.FlushOutbox(ctx); err != nil && !errors.Is(err, ErrNotSetup) {
					log.Printf("[outbox] flush error: %v", err)
				}
			case now := <-cronTicker.C:
				s.runCronTick(ctx, now)
			case now := <-runnerTicker.C:
				s.runAutoRunnerTick(ctx, now)
			case now := <-memEvictTicker.C:
				if evicted := s.EvictExpiredMemoryCaches(now); evicted.Total() > 0 {
					log.Printf("[memory/evict] settled=%d cron=%d llm_cooldown=%d codehost_user=%d",
						evicted.AutoLinkSettledRemoved, evicted.CronExecutedRemoved, evicted.LLMCooldownRemoved, evicted.CodeHostUserRemoved)
				}
			case <-autoLinkTicker.C:
				go func() {
					cycleCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
					defer cancel()
					if _, err := s.RunAutoLinkCycle(cycleCtx); err != nil && !errors.Is(err, ErrNotSetup) {
						log.Printf("[auto_link] periodic cycle error: %v", err)
					}
					if _, err := s.RunAutoTriageCycle(cycleCtx, false); err != nil && !errors.Is(err, ErrNotSetup) {
						log.Printf("[auto_triage] periodic cycle error: %v", err)
					}
				}()
			}
		}
	}()
	// Warmup auto-link cycle shortly after server start so recent changes sync without waiting a full 5m interval
	go func() {
		timer := time.NewTimer(15 * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			cycleCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
			defer cancel()
			if _, err := s.RunAutoLinkCycle(cycleCtx); err != nil && !errors.Is(err, ErrNotSetup) {
				log.Printf("[auto_link] warmup cycle error: %v", err)
			}
			if _, err := s.RunAutoTriageCycle(cycleCtx, false); err != nil && !errors.Is(err, ErrNotSetup) {
				log.Printf("[auto_triage] warmup cycle error: %v", err)
			}
		}
	}()
}

// runCronTick 每 30 秒评估一次到期任务，采用分钟级 slotKey（YYYY-MM-DDTHH:MM）拼接业务去重键
// 写入进程内 cronExecuted 集合，保证 30 秒轮询频率下同一分钟槽内绝不重复触发。
func (s *Service) runCronTick(ctx context.Context, now time.Time) {
	store, _, err := s.requireStore()
	if err != nil {
		return
	}
	slotKey := now.Format("2006-01-02T15:04")
	routes, err := store.ListBotRoutes(ctx)
	if err == nil {
		for _, r := range routes {
			// Report routes subscribe to ReportConfig's own cron schedule; never double-fire from BotRoute.CronExpr.
			if !r.Enabled || r.EventKind == "report" || strings.TrimSpace(r.CronExpr) == "" {
				continue
			}
			if r.LastRunAt != nil && r.LastRunAt.In(now.Location()).Format("2006-01-02T15:04") == slotKey {
				continue
			}
			if MatchCronExpr(r.CronExpr, now) {
				if _, err := s.TriggerBotRoute(ctx, r.ID, slotKey); err != nil {
					log.Printf("[cron] route %s failed: %v", r.Name, err)
				}
			}
		}
	}
	// Also evaluate standalone report configs with cron_expr
	if rptCfgs, err := store.ListReportConfigs(ctx); err == nil {
		for _, rc := range rptCfgs {
			if !rc.Enabled || strings.TrimSpace(rc.CronExpr) == "" {
				continue
			}
			if MatchCronExpr(rc.CronExpr, now) {
				dedupeKey := "cron-report:" + rc.ID + ":" + slotKey
				if !s.claimCronSlot(dedupeKey, now) {
					continue
				}
				if _, err := s.StartReportGenerationJob(ctx, GenerateReportInput{ConfigID: rc.ID, Trigger: "cron"}); err != nil {
					log.Printf("[cron] report config %s failed: %v", rc.Name, err)
				}
			}
		}
	}
	// Evaluate recurring Cron auto-run schedules (Autopilot)
	s.EvaluateAutoRunSchedules(ctx, now, slotKey)
	// Daily AI task progress digest at configured local HH:MM (supports multiple times per day)
	pdCfg := s.Config().ProgressDigest
	if pdCfg.Enabled && pdCfg.MatchesTime(now.Format("15:04")) {
		dedupeKey := "cron-progress-digest:" + slotKey
		if s.claimCronSlot(dedupeKey, now) {
			today := now.Format("2006-01-02")
			go func() {
				dctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
				defer cancel()
				s.RunDailyProgressDigest(dctx, today)
			}()
		}
	}
	// Scheduled retention cleanup (default 03:30 daily; skips if disabled or invalid cron)
	retCfg := s.Config().Retention
	if retCfg.Enabled && strings.TrimSpace(retCfg.CronExpr) != "" && MatchCronExpr(retCfg.CronExpr, now) {
		dedupeKey := "cron-retention-cleanup:" + slotKey
		if s.claimCronSlot(dedupeKey, now) {
			go func() {
				rctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
				defer cancel()
				if _, err := s.RunRetentionCleanup(rctx, "cron"); err != nil && !errors.Is(err, ErrNotSetup) {
					log.Printf("[cron/retention] cleanup error: %v", err)
				}
			}()
		}
	}
}

func (s *Service) syncAIBotHubAsync() {
	s.mu.RLock()
	hub := s.botHub
	ctx := s.schedulerCtx
	s.mu.RUnlock()
	if hub == nil || ctx == nil {
		return
	}
	store, _, err := s.requireStore()
	if err != nil {
		return
	}
	bots, err := store.ListBotInstances(context.Background())
	if err != nil {
		return
	}
	secMap := map[string]string{}
	for _, b := range bots {
		if b.SecretRef != "" && s.secretStore != nil {
			if v, err := s.secretStore.Get(b.SecretRef); err == nil {
				secMap[b.ID] = v
			}
		}
	}
	hub.Sync(ctx, bots, secMap)
}

func (s *Service) buildBotChannel(b domain.BotInstance) (components.BotChannel, error) {
	sec := ""
	if b.SecretRef != "" && s.secretStore != nil {
		v, err := s.secretStore.Get(b.SecretRef)
		if err != nil && err != secrets.ErrNotFound {
			return nil, fmt.Errorf("读取机器人凭据失败: %w", err)
		}
		sec = v
	}
	s.mu.RLock()
	hub := s.botHub
	s.mu.RUnlock()
	return bot.NewChannel(b, sec, hub)
}

func filterFlagEnabled(filter map[string]string, key string, def bool) bool {
	if filter == nil {
		return def
	}
	v := strings.ToLower(strings.TrimSpace(filter[key]))
	if v == "" {
		return def
	}
	return v != "false" && v != "0" && v != "no" && v != "off"
}

func (s *Service) buildInspectionMarkdown(ctx context.Context, filter map[string]string) (string, string) {
	title, md, _ := s.buildInspectionMarkdownDetailed(ctx, filter)
	return title, md
}

func (s *Service) buildInspectionMarkdownDetailed(ctx context.Context, filter map[string]string) (string, string, bool) {
	store, appCfg, err := s.requireStore()
	if err != nil {
		return "巡检失败", "系统未初始化", false
	}
	includeTasks := filterFlagEnabled(filter, "include_tasks", true)
	includeIssues := filterFlagEnabled(filter, "include_issues", true)
	includeMRs := filterFlagEnabled(filter, "include_mrs", true)

	projectFilter := ""
	issueAssignee := "me"
	issueExcludeDone := true
	var issueStatuses []string
	mrScopes := []string{"assigned_to_me", "created_by_me"}
	if filter != nil {
		projectFilter = strings.TrimSpace(filter["project"])
		if rawAssignee := strings.TrimSpace(filter["issue_assignee"]); rawAssignee != "" {
			issueAssignee = rawAssignee
		}
		issueExcludeDone = filterFlagEnabled(filter, "issue_exclude_done", true)
		for _, st := range strings.Split(filter["issue_statuses"], ",") {
			if clean := strings.TrimSpace(st); clean != "" {
				issueStatuses = append(issueStatuses, clean)
			}
		}
		if rawMRScope := strings.TrimSpace(filter["mr_scope"]); rawMRScope != "" {
			mrScopes = nil
			for _, sc := range strings.Split(rawMRScope, ",") {
				if clean := strings.TrimSpace(sc); clean != "" {
					mrScopes = append(mrScopes, clean)
				}
			}
		}
	}
	queryAssignee := issueAssignee
	if strings.EqualFold(queryAssignee, "all") || queryAssignee == "*" {
		queryAssignee = ""
	}

	allOpenTasks, _ := store.ListTasks(ctx, storage.TaskFilter{IncludeArchived: false})
	pausedTaskIDs := map[string]bool{}
	var tasks []domain.Task
	var blocked []string
	var activeCount int
	pausedTasksCount := 0
	for _, t := range allOpenTasks {
		if appCfg.IsPausedStatus(t.Status) {
			pausedTaskIDs[t.ID] = true
			pausedTasksCount++
			continue
		}
		if includeTasks {
			tasks = append(tasks, t)
			cat := appCfg.StatusCategory(t.Status)
			if cat == "blocked" || (cat == "" && t.Status == "blocked") {
				reason := strings.TrimSpace(t.Blocker)
				if reason == "" {
					reason = "待补充阻塞说明"
				}
				blocked = append(blocked, fmt.Sprintf("- **%s**：%s", t.Title, reason))
			} else {
				activeCount++
			}
		}
	}

	// 收集搁置任务已绑定的远端工单与 MR/PR，在巡检拉取远端状态时同步静默。
	pausedRemoteIssueKeys := map[string]bool{}
	pausedRemoteMRKeys := map[string]bool{}
	pausedRemoteMRURLs := map[string]bool{}
	if len(pausedTaskIDs) > 0 && (includeIssues || includeMRs) {
		if allLinks, lerr := store.ListAllRemoteLinks(ctx); lerr == nil {
			for _, l := range allLinks {
				if !pausedTaskIDs[l.TaskID] {
					continue
				}
				switch l.RemoteKind {
				case "issue":
					if k := strings.ToUpper(strings.TrimSpace(l.RemoteKey)); k != "" {
						pausedRemoteIssueKeys[k] = true
					}
				case "merge_request", "mr", "pr":
					if k := strings.ToLower(strings.TrimSpace(l.RemoteKey)); k != "" {
						pausedRemoteMRKeys[k] = true
					}
					if u := strings.TrimRight(strings.ToLower(strings.TrimSpace(l.WebURL)), "/"); u != "" {
						pausedRemoteMRURLs[u] = true
					}
				}
			}
		}
	}

	followups, _ := store.ListIssueFollowups(ctx, "", "")
	paused := 0
	for _, f := range followups {
		if f.LocalState == "paused" || f.LocalState == "ignored" {
			paused++
		}
	}

	// Actively poll enabled remote issue_tracker & code_host connections using neutral/configured filters.
	conns, _ := store.ListConnections(ctx, "")
	var remoteIssueLines []string
	var remoteMRLines []string
	var remoteErrLines []string
	activeRemoteIssues := 0
	pausedRemoteIssues := 0
	openRemoteMRs := 0
	pausedRemoteMRs := 0

	for _, conn := range conns {
		if !conn.Enabled {
			continue
		}
		pollCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
		switch conn.Kind {
		case "issue_tracker":
			if includeIssues {
				issues, qErr := s.SearchIssues(pollCtx, conn.ID, components.IssueQuery{
					ProjectKey:  projectFilter,
					Statuses:    issueStatuses,
					Assignee:    queryAssignee,
					ExcludeDone: issueExcludeDone && len(issueStatuses) == 0,
				})
				if qErr != nil {
					remoteErrLines = append(remoteErrLines, fmt.Sprintf("- **%s**：拉取失败（%s）", conn.Name, truncateRunes(qErr.Error(), 120)))
				} else {
					for _, iss := range issues {
						if iss.LocalState == "paused" || iss.LocalState == "ignored" ||
							pausedRemoteIssueKeys[strings.ToUpper(strings.TrimSpace(iss.Key))] {
							pausedRemoteIssues++
							continue
						}
						activeRemoteIssues++
						keyPart := fmt.Sprintf("`%s`", iss.Key)
						if u := strings.TrimSpace(iss.WebURL); u != "" {
							keyPart = fmt.Sprintf("[%s](%s)", iss.Key, u)
						}
						statusTag := ""
						if st := strings.TrimSpace(iss.Status); st != "" {
							statusTag = fmt.Sprintf(" `%s`", st)
						}
						remoteIssueLines = append(remoteIssueLines, fmt.Sprintf("- %s %s%s", keyPart, truncateRunes(strings.TrimSpace(iss.Title), 60), statusTag))
					}
				}
			}
		case "code_host":
			if includeMRs {
				seenMR := map[string]bool{}
				var connMRs []components.MergeRequest
				var firstErr error
				for _, scope := range mrScopes {
					mrs, qErr := s.CodeHostMergeRequests(pollCtx, conn.ID, "", scope, "opened", "")
					if qErr != nil {
						if firstErr == nil {
							firstErr = qErr
						}
						continue
					}
					for _, mr := range mrs {
						if !seenMR[mr.ID] {
							seenMR[mr.ID] = true
							connMRs = append(connMRs, mr)
						}
					}
				}
				if len(connMRs) == 0 && firstErr != nil {
					remoteErrLines = append(remoteErrLines, fmt.Sprintf("- **%s**：拉取 MR/PR 失败（%s）", conn.Name, truncateRunes(firstErr.Error(), 120)))
				} else {
					for _, mr := range connMRs {
						mrKeyNorm := strings.ToLower(strings.TrimSpace(mr.ID))
						mrURLNorm := strings.TrimRight(strings.ToLower(strings.TrimSpace(mr.WebURL)), "/")
						if (mrKeyNorm != "" && pausedRemoteMRKeys[mrKeyNorm]) || (mrURLNorm != "" && pausedRemoteMRURLs[mrURLNorm]) {
							pausedRemoteMRs++
							continue
						}
						openRemoteMRs++
						idPart := fmt.Sprintf("`%s`", mr.ID)
						if u := strings.TrimSpace(mr.WebURL); u != "" {
							idPart = fmt.Sprintf("[%s](%s)", mr.ID, u)
						}
						branchSuffix := ""
						if br := strings.TrimSpace(mr.SourceBranch); br != "" {
							branchSuffix = fmt.Sprintf("（`%s`）", br)
						}
						remoteMRLines = append(remoteMRLines, fmt.Sprintf("- %s %s%s", idPart, truncateRunes(strings.TrimSpace(mr.Title), 56), branchSuffix))
					}
				}
			}
		}
		cancel()
	}

	var scopeTags []string
	if queryAssignee == "me" || strings.EqualFold(queryAssignee, "currentUser()") {
		scopeTags = append(scopeTags, "指派仅当前账号")
	} else if queryAssignee == "" {
		scopeTags = append(scopeTags, "指派不限")
	} else {
		scopeTags = append(scopeTags, "指派 "+queryAssignee)
	}
	if len(issueStatuses) > 0 {
		scopeTags = append(scopeTags, "状态 "+strings.Join(issueStatuses, "/"))
	} else if issueExcludeDone {
		scopeTags = append(scopeTags, "仅未完成")
	}
	if projectFilter != "" {
		scopeTags = append(scopeTags, "项目 "+projectFilter)
	}

	hasItems := len(blocked) > 0 || activeRemoteIssues > 0 || openRemoteMRs > 0 || len(remoteErrLines) > 0
	nowLabel := time.Now().Format("2006-01-02 15:04")
	var kpiParts []string
	if includeTasks {
		if len(blocked) > 0 {
			kpiParts = append(kpiParts, fmt.Sprintf("**任务**：%d 项（阻塞 **%d**）", len(tasks), len(blocked)))
		} else {
			kpiParts = append(kpiParts, fmt.Sprintf("**任务**：%d 项正常推进", activeCount))
		}
	}
	if includeIssues {
		kpiParts = append(kpiParts, fmt.Sprintf("**工单**：%d 项待跟进", activeRemoteIssues))
	}
	if includeMRs {
		kpiParts = append(kpiParts, fmt.Sprintf("**MR/PR**：%d 项待合并", openRemoteMRs))
	}
	filterHint := strings.Join(scopeTags, " · ")
	var pausedHints []string
	if pausedTasksCount > 0 {
		pausedHints = append(pausedHints, fmt.Sprintf("任务 %d", pausedTasksCount))
	}
	if n := max(pausedRemoteIssues, paused); n > 0 {
		pausedHints = append(pausedHints, fmt.Sprintf("工单 %d", n))
	}
	if pausedRemoteMRs > 0 {
		pausedHints = append(pausedHints, fmt.Sprintf("MR/PR %d", pausedRemoteMRs))
	}
	if len(pausedHints) > 0 {
		filterHint += fmt.Sprintf("（已静默搁置：%s）", strings.Join(pausedHints, " / "))
	}

	if customTpl := strings.TrimSpace(filter["template"]); customTpl != "" {
		joinOrNone := func(lines []string) string {
			if len(lines) == 0 {
				return "无"
			}
			return strings.Join(lines, "\n")
		}
		replacer := strings.NewReplacer(
			"{{time}}", nowLabel,
			"{{kpi}}", strings.Join(kpiParts, "　｜　"),
			"{{filter}}", filterHint,
			"{{tasks_count}}", fmt.Sprintf("%d", len(tasks)),
			"{{blocked_count}}", fmt.Sprintf("%d", len(blocked)),
			"{{issues_count}}", fmt.Sprintf("%d", activeRemoteIssues),
			"{{mrs_count}}", fmt.Sprintf("%d", openRemoteMRs),
			"{{blocked_tasks}}", joinOrNone(blocked),
			"{{issues}}", joinOrNone(remoteIssueLines),
			"{{mrs}}", joinOrNone(remoteMRLines),
			"{{errors}}", joinOrNone(remoteErrLines),
		)
		return "例行巡检", strings.TrimSpace(replacer.Replace(customTpl)), hasItems
	}

	var b strings.Builder
	b.WriteString(fmt.Sprintf("### 🧭 例行巡检 · %s\n\n", nowLabel))
	if len(kpiParts) > 0 {
		b.WriteString("> " + strings.Join(kpiParts, "　｜　") + "\n")
	}
	if includeIssues || len(pausedHints) > 0 {
		b.WriteString("> **筛选**：" + filterHint + "\n")
	}

	if len(blocked) > 0 {
		b.WriteString(fmt.Sprintf("\n**🚨 阻塞任务（%d）**\n%s\n", len(blocked), strings.Join(blocked, "\n")))
	}
	if len(remoteIssueLines) > 0 {
		b.WriteString(fmt.Sprintf("\n**📋 待跟进工单（共 %d 项）**\n%s\n", activeRemoteIssues, strings.Join(remoteIssueLines, "\n")))
	}
	if len(remoteMRLines) > 0 {
		b.WriteString(fmt.Sprintf("\n**🔀 待合并 MR / PR（共 %d 项）**\n%s\n", openRemoteMRs, strings.Join(remoteMRLines, "\n")))
	}
	if len(remoteErrLines) > 0 {
		b.WriteString("\n**⚠️ 远端巡检异常**\n" + strings.Join(remoteErrLines, "\n") + "\n")
	}
	return "例行巡检", strings.TrimSpace(b.String()), hasItems
}

func (s *Service) buildBlockedTaskAlertMarkdown(ctx context.Context) (string, string) {
	title, md, _ := s.buildBlockedTaskAlertMarkdownDetailed(ctx, nil)
	return title, md
}

func (s *Service) buildBlockedTaskAlertMarkdownDetailed(ctx context.Context, filter map[string]string) (string, string, bool) {
	store, appCfg, err := s.requireStore()
	if err != nil {
		return "阻塞告警", "系统未初始化", false
	}
	allOpen, _ := store.ListTasks(ctx, storage.TaskFilter{IncludeArchived: false})
	var tasks []domain.Task
	var itemLines []string
	for _, t := range allOpen {
		if appCfg.IsPausedStatus(t.Status) {
			continue
		}
		cat := appCfg.StatusCategory(t.Status)
		if cat != "blocked" && !(cat == "" && t.Status == "blocked") {
			continue
		}
		tasks = append(tasks, t)
		reason := strings.TrimSpace(t.Blocker)
		if reason == "" {
			reason = "待补充阻塞说明"
		}
		itemLines = append(itemLines, fmt.Sprintf("- **%s**：%s（恢复条件：%s）", t.Title, reason, t.ResumeCondition))
	}
	hasBlocked := len(tasks) > 0
	if customTpl := strings.TrimSpace(filter["template"]); customTpl != "" {
		blockedText := "当前无阻塞中任务。"
		if len(itemLines) > 0 {
			blockedText = strings.Join(itemLines, "\n")
		}
		replacer := strings.NewReplacer(
			"{{time}}", time.Now().Format("2006-01-02 15:04"),
			"{{count}}", fmt.Sprintf("%d", len(tasks)),
			"{{blocked_tasks}}", blockedText,
		)
		return "阻塞任务告警", strings.TrimSpace(replacer.Replace(customTpl)), hasBlocked
	}
	if !hasBlocked {
		return "阻塞告警", "当前无阻塞中任务。", false
	}
	lines := append([]string{fmt.Sprintf("**阻塞任务告警（%d 项）**", len(tasks))}, itemLines...)
	return "阻塞任务告警", strings.Join(lines, "\n"), true
}

func botRouteSubscribedReportConfigIDs(r domain.BotRoute) []string {
	if r.Filter == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	addList := func(raw string) {
		for _, part := range strings.Split(raw, ",") {
			if id := strings.TrimSpace(part); id != "" && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	addList(r.Filter["report_config_ids"])
	addList(r.Filter["report_config_id"])
	return out
}

func botRouteMatchesReportConfig(r domain.BotRoute, configID string) bool {
	if !r.Enabled || r.EventKind != "report" {
		return false
	}
	ids := botRouteSubscribedReportConfigIDs(r)
	if len(ids) == 0 {
		return true
	}
	configID = strings.TrimSpace(configID)
	if configID == "" {
		return false
	}
	for _, id := range ids {
		if id == configID {
			return true
		}
	}
	return false
}

func (s *Service) findReportSubscriptionRoutes(ctx context.Context, configID string) []domain.BotRoute {
	store, _, err := s.requireStore()
	if err != nil {
		return nil
	}
	routes, err := store.ListBotRoutes(ctx)
	if err != nil {
		return nil
	}
	var matched []domain.BotRoute
	for _, r := range routes {
		if botRouteMatchesReportConfig(r, configID) {
			matched = append(matched, r)
		}
	}
	return matched
}

func buildReportBlockedAlertBody(snap domain.ReportSnapshot) string {
	var alertBody strings.Builder
	alertBody.WriteString(fmt.Sprintf("⚠️ 定时/自动报告「%s」因事实核验未通过（%d 条待核实引用），**已自动阻断正式推送**，请前往工作报告页微调正文或人工确认放行：\n\n", snap.Title, len(snap.FactCheck.Warnings)))
	for _, w := range snap.FactCheck.Warnings {
		alertBody.WriteString("- " + w + "\n")
	}
	alertBody.WriteString(fmt.Sprintf("\n快照 ID：`%s`", snap.ID))
	return alertBody.String()
}

func (s *Service) dispatchReportToRoutes(ctx context.Context, routes []domain.BotRoute, snap domain.ReportSnapshot, blocked bool) ([]domain.OutboxMessage, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	title := snap.Title
	body := snap.RenderedMD
	dedupePrefix := "report:" + snap.ID
	if blocked {
		title = "⚠️ [推送已阻断] " + snap.Title
		body = buildReportBlockedAlertBody(snap)
		dedupePrefix = "report_blocked:" + snap.ID
	}
	sentBots := map[string]bool{}
	var queued []domain.OutboxMessage
	for _, r := range routes {
		target := strings.TrimSpace(r.Filter["target"])
		role := strings.TrimSpace(r.Role)
		if role == "" {
			role = "report"
		}
		if r.BotID != "" {
			if sentBots[r.BotID] {
				continue
			}
			sentBots[r.BotID] = true
			if m, err := s.EnqueueOutboxForBot(ctx, r.BotID, role, target, title, body, dedupePrefix+":"+r.BotID); err == nil {
				queued = append(queued, m)
			}
		} else {
			if msgs, err := s.EnqueueOutboxByRole(ctx, role, target, title, body, dedupePrefix); err == nil {
				for _, m := range msgs {
					if !sentBots[m.BotID] {
						sentBots[m.BotID] = true
						queued = append(queued, m)
					}
				}
			}
		}
		_ = store.MarkBotRouteRan(ctx, r.ID, time.Now().UTC())
	}
	if len(queued) > 0 {
		_, _ = s.FlushOutbox(ctx)
		for _, qm := range queued {
			if botInst, berr := store.GetBotInstance(ctx, qm.BotID); berr == nil {
				memSender := strings.TrimSpace(qm.Target)
				if memSender == "" {
					memSender = strings.TrimSpace(botInst.Options["owner_userid"])
				}
				if memSender != "" {
					prefix := "[主动推送·" + title + "]"
					_ = store.UpsertProactiveBotChatMessage(ctx, botInst.ID, memSender, prefix, prefix+"\n"+body, botMemoryLimit(botInst)*2)
				}
			}
		}
	}
	return queued, nil
}

// --- 5-Field Standard Cron Validation & Matching (min hour dom mon dow; supports ';' separated multi-expressions) ---

func validateSingleCronExpr(expr string) error {
	fields := strings.Fields(strings.TrimSpace(expr))
	if len(fields) != 5 {
		return fmt.Errorf("Cron 表达式必须包含 5 段（分 时 日 月 周），当前为 %q", expr)
	}
	bounds := [][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}
	for i, f := range fields {
		if !validateCronField(f, bounds[i][0], bounds[i][1]) {
			return fmt.Errorf("Cron 表达式第 %d 段 %q 无效", i+1, f)
		}
	}
	return nil
}

func matchSingleCronExpr(expr string, t time.Time) bool {
	fields := strings.Fields(strings.TrimSpace(expr))
	if len(fields) != 5 {
		return false
	}
	vals := []int{t.Minute(), t.Hour(), t.Day(), int(t.Month()), int(t.Weekday())}
	bounds := [][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}
	for i, f := range fields {
		if !matchCronField(f, vals[i], bounds[i][0], bounds[i][1], i == 4) {
			return false
		}
	}
	return true
}

// ValidateCronExpr 校验标准 5 段 Cron 表达式（支持使用分号 `;` 分隔多条 5 段表达式）的语法与各字段数值边界。
func ValidateCronExpr(expr string) error {
	raw := strings.TrimSpace(expr)
	if raw == "" {
		return fmt.Errorf("Cron 表达式不能为空")
	}
	parts := strings.Split(raw, ";")
	for _, p := range parts {
		sub := strings.TrimSpace(p)
		if sub == "" {
			return fmt.Errorf("Cron 表达式包含空分段，请移除多余分号: %q", expr)
		}
		if err := validateSingleCronExpr(sub); err != nil {
			return err
		}
	}
	return nil
}

// MatchCronExpr 判断给定时间 t 是否命中标准 5 段 Cron 表达式（支持分号 `;` 分隔多条表达式，任一命中即返回 true；支持逗号列表、区间、步进及周日 0/7 等价）。
func MatchCronExpr(expr string, t time.Time) bool {
	raw := strings.TrimSpace(expr)
	if raw == "" {
		return false
	}
	for _, p := range strings.Split(raw, ";") {
		sub := strings.TrimSpace(p)
		if sub == "" {
			continue
		}
		if matchSingleCronExpr(sub, t) {
			return true
		}
	}
	return false
}

func validateCronField(field string, minVal, maxVal int) bool {
	for _, part := range strings.Split(field, ",") {
		if part == "" {
			return false
		}
		stepSplit := strings.Split(part, "/")
		if len(stepSplit) > 2 {
			return false
		}
		if len(stepSplit) == 2 {
			step, err := strconv.Atoi(stepSplit[1])
			if err != nil || step <= 0 {
				return false
			}
		}
		base := stepSplit[0]
		if base == "*" {
			continue
		}
		rangeSplit := strings.Split(base, "-")
		if len(rangeSplit) > 2 {
			return false
		}
		lo, err := strconv.Atoi(rangeSplit[0])
		if err != nil || lo < minVal || lo > maxVal {
			return false
		}
		if len(rangeSplit) == 2 {
			hi, err := strconv.Atoi(rangeSplit[1])
			if err != nil || hi < lo || hi > maxVal {
				return false
			}
		}
	}
	return true
}

func matchCronField(field string, val, minVal, maxVal int, isDOW bool) bool {
	for _, part := range strings.Split(field, ",") {
		step := 1
		base := part
		if idx := strings.Index(part, "/"); idx >= 0 {
			if s, err := strconv.Atoi(part[idx+1:]); err == nil && s > 0 {
				step = s
			} else {
				return false
			}
			base = part[:idx]
		}
		lo, hi := minVal, maxVal
		if base != "*" {
			if idx := strings.Index(base, "-"); idx >= 0 {
				a, err1 := strconv.Atoi(base[:idx])
				b, err2 := strconv.Atoi(base[idx+1:])
				if err1 != nil || err2 != nil {
					return false
				}
				lo, hi = a, b
			} else {
				a, err := strconv.Atoi(base)
				if err != nil {
					return false
				}
				lo, hi = a, a
			}
		}
		check := val
		if isDOW && check == 0 && (lo == 7 || hi == 7) {
			check = 7
		}
		if check >= lo && check <= hi && (check-lo)%step == 0 {
			return true
		}
	}
	return false
}

func retryBackoff(attempts int) time.Time {
	delay := 15 * time.Second
	for i := 1; i < attempts && delay < 5*time.Minute; i++ {
		delay *= 2
	}
	if delay > 5*time.Minute {
		delay = 5 * time.Minute
	}
	return time.Now().UTC().Add(delay)
}

func normalizeRoles(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, r := range in {
		clean := strings.ToLower(strings.TrimSpace(r))
		if clean != "" && !seen[clean] {
			seen[clean] = true
			out = append(out, clean)
		}
	}
	return out
}

func botInFlightKey(botID, sender string) string {
	return strings.TrimSpace(botID) + "|" + normalizeBotSenderKey(sender)
}

// registerBotInFlight / cancelBotInFlight 按 (botID, sender) 维度登记在途请求取消句柄，
// 使发送人发送 /stop 时可立即中止同一会话下的卡顿推理或工具调用，不影响其他会话。
func (s *Service) registerBotInFlight(parent context.Context, botID, sender string) (context.Context, func()) {
	reqCtx, cancel := context.WithCancel(parent)
	key := botInFlightKey(botID, sender)
	token := uuid.NewString()

	s.botInFlightMu.Lock()
	if s.botInFlight == nil {
		s.botInFlight = make(map[string]map[string]context.CancelFunc)
	}
	if s.botInFlight[key] == nil {
		s.botInFlight[key] = make(map[string]context.CancelFunc)
	}
	s.botInFlight[key][token] = cancel
	s.botInFlightMu.Unlock()

	release := func() {
		s.botInFlightMu.Lock()
		if m := s.botInFlight[key]; m != nil {
			delete(m, token)
			if len(m) == 0 {
				delete(s.botInFlight, key)
			}
		}
		s.botInFlightMu.Unlock()
		cancel()
	}
	return reqCtx, release
}

func (s *Service) cancelBotInFlight(botID, sender string) int {
	key := botInFlightKey(botID, sender)
	s.botInFlightMu.Lock()
	m := s.botInFlight[key]
	delete(s.botInFlight, key)
	s.botInFlightMu.Unlock()
	for _, fn := range m {
		if fn != nil {
			fn()
		}
	}
	return len(m)
}

func botSupportsOwnerAutoBind(b domain.BotInstance) bool {
	switch strings.ToLower(strings.TrimSpace(b.Driver)) {
	case "wecom_aibot":
		return true
	default:
		return false
	}
}

func botHasRole(b domain.BotInstance, role string) bool {
	for _, r := range b.Roles {
		if strings.EqualFold(r, role) || strings.EqualFold(r, "all") {
			return true
		}
	}
	return false
}

func botHasAnyRole(b domain.BotInstance, roles ...string) bool {
	for _, want := range roles {
		if botHasRole(b, want) {
			return true
		}
	}
	return false
}

func isValidBotEventKind(k string) bool {
	switch k {
	case "inspection", "report", "task_alert", "inbound_command":
		return true
	default:
		return false
	}
}

func splitFirstColon(raw string) (string, string) {
	for _, sep := range []string{"：", ":"} {
		if idx := strings.Index(raw, sep); idx >= 0 {
			return strings.TrimSpace(raw[:idx]), strings.TrimSpace(raw[idx+len(sep):])
		}
	}
	fields := strings.Fields(raw)
	if len(fields) >= 2 {
		return fields[0], strings.TrimSpace(strings.TrimPrefix(raw, fields[0]))
	}
	return raw, ""
}
