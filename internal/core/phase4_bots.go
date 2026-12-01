package core

import (
	"context"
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

type BotInstanceInput struct {
	Name    string            `json:"name"`
	Driver  string            `json:"driver"` // "wecom_aibot" | "wecom_webhook" | "wecom_app" | "generic_webhook"
	Secret  string            `json:"secret"`
	Roles   []string          `json:"roles"`
	Options map[string]string `json:"options"`
	Enabled *bool             `json:"enabled"`
}

type BotRouteInput struct {
	BotID     string            `json:"bot_id"`
	Name      string            `json:"name"`
	Role      string            `json:"role"`
	EventKind string            `json:"event_kind"` // "inspection" | "nightly_digest" | "report" | "task_alert" | "inbound_command"
	CronExpr  string            `json:"cron_expr"`
	Filter    map[string]string `json:"filter"`
	Enabled   *bool             `json:"enabled"`
}

func (s *Service) ListBotInstances(ctx context.Context) ([]domain.BotInstance, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListBotInstances(ctx)
}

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
	if driver != "wecom_aibot" && driver != "wecom_webhook" && driver != "wecom_app" && driver != "generic_webhook" {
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
			if d != "wecom_aibot" && d != "wecom_webhook" && d != "wecom_app" && d != "generic_webhook" {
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

func (s *Service) ListBotRoutes(ctx context.Context) ([]domain.BotRoute, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListBotRoutes(ctx)
}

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

func (s *Service) DeleteBotRoute(ctx context.Context, id string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteBotRoute(ctx, strings.TrimSpace(id))
}

// TriggerBotRoute executes a single routing rule (manually or via Cron),
// generates the appropriate payload (inspection / nightly_digest / report / task_alert),
// enqueues into the matching bots' outboxes, and immediately flushes due items.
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
	switch r.EventKind {
	case "inspection":
		title, contentMD = s.buildInspectionMarkdown(ctx, r.Filter)
	case "nightly_digest":
		title, contentMD = s.buildNightlyDigestMarkdown(ctx)
	case "report":
		snap, err := s.GenerateReport(ctx, GenerateReportInput{
			ConfigID: r.Filter["report_config_id"],
		})
		if err != nil {
			return nil, err
		}
		title = snap.Title
		contentMD = snap.RenderedMD
	case "task_alert":
		title, contentMD = s.buildBlockedTaskAlertMarkdown(ctx)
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
				_ = store.AppendBotChatMessage(ctx, botInst.ID, memSender, "assistant", "[主动推送·"+title+"]\n"+contentMD, botMemoryLimit(botInst)*2)
			}
		}
	}
	return queued, nil
}

// --- Outbox Delivery & Disconnect Recovery ---

func (s *Service) ListOutboxMessages(ctx context.Context, status string, limit int) ([]domain.OutboxMessage, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListOutboxMessages(ctx, status, limit)
}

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

func (s *Service) DeleteOutboxMessage(ctx context.Context, id string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteOutboxMessage(ctx, strings.TrimSpace(id))
}

func (s *Service) EnqueueOutboxForBot(ctx context.Context, botID, role, target, title, contentMD, dedupeKey string) (domain.OutboxMessage, error) {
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
		DedupeKey:   strings.TrimSpace(dedupeKey),
		Status:      "pending",
		MaxAttempts: 5,
	})
	return msg, err
}

// EnqueueOutboxByRole fans out a message exclusively to enabled bots carrying
// the matching role tag, ensuring independent bots never cross-deliver.
func (s *Service) EnqueueOutboxByRole(ctx context.Context, role, target, title, contentMD, dedupeBase string) ([]domain.OutboxMessage, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	role = strings.ToLower(strings.TrimSpace(role))
	bots, err := store.ListBotInstances(ctx)
	if err != nil {
		return nil, err
	}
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

// FlushOutbox delivers all due pending/failed outbox messages with exponential
// backoff retry on transient disconnect/network errors.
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
		if sendErr := ch.SendMarkdown(ctx, m.Target, m.ContentMD); sendErr != nil {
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

// HandleBotInbound processes an interactive message directed to a specific bot,
// enforcing role isolation so each bot only performs capabilities within its roles.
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
		res.ReplyMD = "请输入指令或自然语言问题（快捷控制命令：`/id`、`/clear`、`/tasks`、`/inspect`、`/report`）。"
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

	// Persist inbound user + assistant turns into multi-turn memory on exit.
	defer func() {
		if sender != "" && res.Handled && strings.TrimSpace(res.ReplyMD) != "" {
			maxKeep := botMemoryLimit(b) * 2
			_ = store.AppendBotChatMessage(ctx, b.ID, sender, "user", text, maxKeep)
			_ = store.AppendBotChatMessage(ctx, b.ID, sender, "assistant", res.ReplyMD, maxKeep)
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

	// When a bot has a custom system_prompt or delegates to an external_runner,
	// only explicit slash commands bypass the conversational agent so custom L3/L4
	// workflow policies are never hijacked by L1 Chinese shortcuts.
	useChineseShortcuts := strings.TrimSpace(b.Options["system_prompt"]) == "" &&
		!strings.EqualFold(strings.TrimSpace(b.Options["conversation_mode"]), "external_runner")

	// 1. Task list / status query
	if text == "/tasks" || (useChineseShortcuts && (strings.HasPrefix(text, "我的任务") || strings.HasPrefix(text, "查任务") || text == "任务列表")) {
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
	if useChineseShortcuts || strings.HasPrefix(text, "/new ") {
		prefixes := []string{"/new"}
		if useChineseShortcuts {
			prefixes = append(prefixes, "新建任务", "创建任务", "新增任务")
		}
		for _, prefix := range prefixes {
			if strings.HasPrefix(text, prefix) {
				res.Intent = "create_task"
				if !botHasAnyRole(b, "task_entry", "all") {
					res.ReplyMD = fmt.Sprintf("当前机器人「%s」职责为 `%s`，未授予 `task_entry` 录入权限。", b.Name, strings.Join(b.Roles, ", "))
					res.Handled = true
					return res, nil
				}
				title := strings.TrimSpace(strings.TrimLeft(strings.TrimPrefix(text, prefix), "：: "))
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
		}
	}

	// 3. Log progress (requires task_entry role)
	if useChineseShortcuts || strings.HasPrefix(text, "/progress ") {
		prefixes := []string{"/progress"}
		if useChineseShortcuts {
			prefixes = append(prefixes, "记进展", "记录进展", "更新进展")
		}
		for _, prefix := range prefixes {
			if strings.HasPrefix(text, prefix) {
				res.Intent = "add_progress"
				if !botHasAnyRole(b, "task_entry", "all") {
					res.ReplyMD = fmt.Sprintf("当前机器人「%s」未授予 `task_entry` 权限，无法写入进展。", b.Name)
					res.Handled = true
					return res, nil
				}
				rest := strings.TrimSpace(strings.TrimLeft(strings.TrimPrefix(text, prefix), "：: "))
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
		}
	}

	// 4. Inspection trigger (requires inspection role)
	if text == "/inspect" || (useChineseShortcuts && (text == "立即巡检" || text == "工单巡检" || text == "巡检")) {
		res.Intent = "inspection"
		if !botHasAnyRole(b, "inspection", "all") {
			res.ReplyMD = fmt.Sprintf("当前机器人「%s」未授予 `inspection` 巡检职责。", b.Name)
			res.Handled = true
			return res, nil
		}
		_, md := s.buildInspectionMarkdown(ctx, s.resolveBotInspectionFilter(ctx, b))
		res.ReplyMD = md
		res.Handled = true
		return res, nil
	}

	// 5. On-demand Report / Digest
	if text == "/report" || text == "/weekly" || (useChineseShortcuts && (strings.Contains(text, "生成日报") || strings.Contains(text, "生成周报") || strings.Contains(text, "晚间小结"))) {
		res.Intent = "report"
		if !botHasAnyRole(b, "report", "digest", "all") {
			res.ReplyMD = fmt.Sprintf("当前机器人「%s」未授予 `report` / `digest` 汇报职责。", b.Name)
			res.Handled = true
			return res, nil
		}
		periodType := "daily"
		if text == "/weekly" || strings.Contains(text, "周报") {
			periodType = "weekly"
		}
		start, end := resolveReportPeriod(periodType, "", "")
		snap, err := s.GenerateReport(ctx, GenerateReportInput{
			PeriodStart: start,
			PeriodEnd:   end,
		})
		if err != nil {
			return res, err
		}
		res.ReplyMD = snap.RenderedMD
		res.Handled = true
		return res, nil
	}

	// 5.5 Enqueue autonomous task run (requires task_entry role)
	if useChineseShortcuts || strings.HasPrefix(text, "/run") {
		prefixes := []string{"/run"}
		if useChineseShortcuts {
			prefixes = append(prefixes, "自主执行", "加入执行队列", "派发任务")
		}
		for _, prefix := range prefixes {
			if strings.HasPrefix(text, prefix) {
				res.Intent = "enqueue_auto_run"
				if !botHasAnyRole(b, "task_entry", "all") {
					res.ReplyMD = fmt.Sprintf("当前机器人「%s」未授予 `task_entry` 权限，无法提交自主执行任务。", b.Name)
					res.Handled = true
					return res, nil
				}
				rest := strings.TrimSpace(strings.TrimLeft(strings.TrimPrefix(text, prefix), "：: "))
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
		}
	}

	// 6. General conversational agent (multi-turn memory + dynamic generic Tool Calling / optional external Runner bridge)
	replyMD, intent, convErr := s.runBotConversation(ctx, b, sender, text)
	if convErr != nil {
		res.Intent = "error"
		res.ReplyMD = "对话处理失败：" + convErr.Error()
		res.Handled = true
		return res, nil
	}
	res.Intent = intent
	res.ReplyMD = replyMD
	res.Handled = true
	return res, nil
}

// --- Background Scheduler (Outbox Retry + Cron + WeCom AI Bot WS Hub) ---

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
	}
	s.schedulerCtx = ctx
	s.mu.Unlock()

	s.syncAIBotHubAsync()

	go func() {
		outboxTicker := time.NewTicker(10 * time.Second)
		cronTicker := time.NewTicker(30 * time.Second)
		runnerTicker := time.NewTicker(5 * time.Second)
		defer outboxTicker.Stop()
		defer cronTicker.Stop()
		defer runnerTicker.Stop()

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
			}
		}
	}()
}

func (s *Service) runCronTick(ctx context.Context, now time.Time) {
	store, _, err := s.requireStore()
	if err != nil {
		return
	}
	slotKey := now.Format("2006-01-02T15:04")
	routes, err := store.ListBotRoutes(ctx)
	if err == nil {
		for _, r := range routes {
			if !r.Enabled || strings.TrimSpace(r.CronExpr) == "" {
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
				s.mu.Lock()
				if s.cronExecuted == nil {
					s.cronExecuted = map[string]bool{}
				}
				already := s.cronExecuted[dedupeKey]
				s.cronExecuted[dedupeKey] = true
				s.mu.Unlock()
				if already {
					continue
				}
				if _, err := s.GenerateReport(ctx, GenerateReportInput{ConfigID: rc.ID}); err != nil {
					log.Printf("[cron] report config %s failed: %v", rc.Name, err)
				}
			}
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
	store, _, err := s.requireStore()
	if err != nil {
		return "巡检失败", "系统未初始化"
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

	var tasks []domain.Task
	var blocked []string
	var activeCount int
	if includeTasks {
		tasks, _ = store.ListTasks(ctx, storage.TaskFilter{IncludeArchived: false})
		for _, t := range tasks {
			if t.Status == "blocked" || t.Blocker != "" {
				blocked = append(blocked, fmt.Sprintf("- **%s**：%s", t.Title, t.Blocker))
			} else {
				activeCount++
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
					remoteErrLines = append(remoteErrLines, fmt.Sprintf("- [%s/%s] 拉取失败：%s", conn.Driver, conn.Name, qErr.Error()))
				} else {
					for _, iss := range issues {
						if iss.LocalState == "paused" || iss.LocalState == "ignored" {
							pausedRemoteIssues++
							continue
						}
						activeRemoteIssues++
						if len(remoteIssueLines) < 10 {
							assigneeSuffix := ""
							if strings.TrimSpace(iss.Assignee) != "" {
								assigneeSuffix = " · 指派：" + strings.TrimSpace(iss.Assignee)
							}
							remoteIssueLines = append(remoteIssueLines, fmt.Sprintf("- [%s] `%s` %s（状态：%s%s）", conn.Name, iss.Key, iss.Title, iss.Status, assigneeSuffix))
						}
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
					remoteErrLines = append(remoteErrLines, fmt.Sprintf("- [%s/%s] 拉取 MR 失败：%s", conn.Driver, conn.Name, firstErr.Error()))
				} else {
					for _, mr := range connMRs {
						openRemoteMRs++
						if len(remoteMRLines) < 10 {
							remoteMRLines = append(remoteMRLines, fmt.Sprintf("- [%s] `%s` %s（%s）", conn.Name, mr.ID, mr.Title, mr.SourceBranch))
						}
					}
				}
			}
		}
		cancel()
	}

	var scopeTags []string
	if queryAssignee == "me" || strings.EqualFold(queryAssignee, "currentUser()") {
		scopeTags = append(scopeTags, "指派：仅当前账号")
	} else if queryAssignee == "" {
		scopeTags = append(scopeTags, "指派：不限")
	} else {
		scopeTags = append(scopeTags, "指派："+queryAssignee)
	}
	if len(issueStatuses) > 0 {
		scopeTags = append(scopeTags, "状态："+strings.Join(issueStatuses, "/"))
	} else if issueExcludeDone {
		scopeTags = append(scopeTags, "状态：仅未完成")
	}
	if projectFilter != "" {
		scopeTags = append(scopeTags, "项目："+projectFilter)
	}

	var b strings.Builder
	b.WriteString(fmt.Sprintf("**Lagrangian 例行巡检（%s）**\n", time.Now().Format("2006-01-02 15:04")))
	if includeTasks {
		b.WriteString(fmt.Sprintf("- 未归档任务：%d（正常推进 %d · 阻塞 %d）\n", len(tasks), activeCount, len(blocked)))
	}
	if includeIssues {
		b.WriteString(fmt.Sprintf("- 外部工单巡检（%s）：待跟进 %d 项（已过滤本地搁置/忽略 %d 项，台账共标记 %d 项）\n",
			strings.Join(scopeTags, " · "), activeRemoteIssues, pausedRemoteIssues, paused))
	}
	if includeMRs && openRemoteMRs > 0 {
		b.WriteString(fmt.Sprintf("- 远端待合并 MR/PR：%d 项\n", openRemoteMRs))
	}
	if len(blocked) > 0 {
		b.WriteString("\n**阻塞任务提醒**\n" + strings.Join(blocked, "\n") + "\n")
	}
	if len(remoteIssueLines) > 0 {
		b.WriteString("\n**远端待跟进工单**\n" + strings.Join(remoteIssueLines, "\n") + "\n")
	}
	if len(remoteMRLines) > 0 {
		b.WriteString("\n**远端待合并 MR / PR**\n" + strings.Join(remoteMRLines, "\n") + "\n")
	}
	if len(remoteErrLines) > 0 {
		b.WriteString("\n**远端巡检异常**\n" + strings.Join(remoteErrLines, "\n") + "\n")
	}
	return "例行巡检", strings.TrimSpace(b.String())
}

func (s *Service) buildNightlyDigestMarkdown(ctx context.Context) (string, string) {
	today := time.Now().Format("2006-01-02")
	snap, err := s.GenerateReport(ctx, GenerateReportInput{
		Title:       fmt.Sprintf("晚间工作小结（%s）", today),
		PeriodStart: today,
		PeriodEnd:   today,
		Sources:     []string{"tasks", "commits", "agent_threads"},
	})
	if err != nil {
		return "晚间工作小结", "生成晚间小结失败：" + err.Error()
	}
	return snap.Title, snap.RenderedMD
}

func (s *Service) buildBlockedTaskAlertMarkdown(ctx context.Context) (string, string) {
	store, _, _ := s.requireStore()
	tasks, _ := store.ListTasks(ctx, storage.TaskFilter{Status: "blocked", IncludeArchived: false})
	if len(tasks) == 0 {
		return "阻塞告警", "当前无阻塞中任务。"
	}
	var lines []string
	lines = append(lines, fmt.Sprintf("**阻塞任务告警（%d 项）**", len(tasks)))
	for _, t := range tasks {
		lines = append(lines, fmt.Sprintf("- **%s**：%s（恢复条件：%s）", t.Title, t.Blocker, t.ResumeCondition))
	}
	return "阻塞任务告警", strings.Join(lines, "\n")
}

// --- 5-Field Standard Cron Validation & Matching (min hour dom mon dow) ---

func ValidateCronExpr(expr string) error {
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

func MatchCronExpr(expr string, t time.Time) bool {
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
	case "inspection", "nightly_digest", "report", "task_alert", "inbound_command":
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
