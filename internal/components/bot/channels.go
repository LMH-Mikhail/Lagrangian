// Package bot 实现面向多实例 IM 机器人的 L2 components.BotChannel 适配器与长连接会话管理，
// 支持企微智能机器人（wecom_aibot WebSocket 双向长连接）、企微群机器人 Webhook（wecom_webhook）、
// 企微企业应用 API（wecom_app）以及通用 HTTP Webhook（generic_webhook）。
//
// 协议约束与可靠性设计：
//   - 企微 Markdown 单条消息存在 4096 字节硬限制，本包统一使用 3800 字节 UTF-8 安全分片（预留分片序号头与边界余量）；
//   - wecom_aibot 采用常驻 WebSocket 长连接：30 秒应用层 ping 心跳保活、指数退避自动重连（2s..30s）、
//     按 req_id 匹配异步回执，并支持流式气泡原地刷新（1.2s 节流 + 19000 字节单帧安全截断）；
//   - 主动推送优先复用 AIBotHub 活跃长连接，若会话未就绪则报错留存 Outbox 重试，未纳管会话则降级为一次性短连接发送；
//   - 所有机器人密钥仅通过解密后的内存参数传入，不落盘、不写入结构化健康详情。
package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

const (
	// DefaultWeComAIBotWSURL 企微智能机器人官方 WebSocket 网关地址。
	DefaultWeComAIBotWSURL   = "wss://openws.work.weixin.qq.com"
	// maxWeComChunkBytes 企微普通 Markdown 消息单次发送的安全字节上限（留足余量低于 4096B 协议上限，兼容分片前缀）。
	maxWeComChunkBytes       = 3800
	// maxWeComStreamBytes 企微 AI Bot 流式响应单帧安全字节上限（低于官方 20480B 帧限制，避免截断后仍超限）。
	maxWeComStreamBytes      = 19000 // safely under WeCom AI Bot 20480-byte per-frame stream cap
	// minWeComStreamInterval 流式进度帧的最小刷新间隔，防止高频更新触发企微单会话限流。
	minWeComStreamInterval   = 1200 * time.Millisecond
)

// StreamProgressFunc 用于在入站机器人请求处理期间推送中间态 Markdown 进度（原地刷新流式消息气泡，
// 如企微 AI Bot WebSocket 的 stream 帧）。
type StreamProgressFunc func(contentMD string)

type streamProgressCtxKey struct{}

// WithStreamProgress 将协议中性的流式进度回调挂载到 ctx，使 L1 业务层无需感知具体 IM 通道实现。
func WithStreamProgress(ctx context.Context, fn StreamProgressFunc) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, streamProgressCtxKey{}, fn)
}

// HasStreamProgress reports whether ctx carries a live streaming progress channel.
func HasStreamProgress(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	fn, _ := ctx.Value(streamProgressCtxKey{}).(StreamProgressFunc)
	return fn != nil
}

// EmitStreamProgress delivers an intermediate Markdown progress update when the
// active channel supports streaming; no-op otherwise.
func EmitStreamProgress(ctx context.Context, contentMD string) {
	if ctx == nil || strings.TrimSpace(contentMD) == "" {
		return
	}
	if fn, ok := ctx.Value(streamProgressCtxKey{}).(StreamProgressFunc); ok && fn != nil {
		fn(contentMD)
	}
}

// truncateUTF8Bytes 按字节上限安全截断 UTF-8 字符串：回退跳过 10xxxxxx 续字节边界，
// 防止将多字节中文字符拦腰截断导致企微网关报非法 UTF-8 或渲染乱码。
func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return strings.TrimSpace(s[:cut]) + "\n…（内容过长已截断）"
}

// SenderHub 供 L1 Outbox 投递层将主动推送路由到后台常驻管理的 WebSocket 活跃会话（如 wecom_aibot），
// 避免频繁建连触发网关限制。
type SenderHub interface {
	SendViaSession(ctx context.Context, botID, target, markdown string) (bool, error)
	SendCardViaSession(ctx context.Context, botID, target string, card domain.BotInteractiveCard) (bool, error)
}

// SupportedDrivers returns the list of registered BotChannel driver identifiers.
func SupportedDrivers() []string {
	return []string{"wecom_aibot", "wecom_webhook", "wecom_app", "generic_webhook"}
}

// IsSupportedDriver reports whether driver is a registered BotChannel adapter.
func IsSupportedDriver(driver string) bool {
	d := strings.ToLower(strings.TrimSpace(driver))
	for _, s := range SupportedDrivers() {
		if s == d {
			return true
		}
	}
	return false
}

// NewChannel creates a concrete BotChannel adapter for instance + decrypted secret.
func NewChannel(inst domain.BotInstance, secret string, hub SenderHub) (components.BotChannel, error) {
	driver := strings.ToLower(strings.TrimSpace(inst.Driver))
	client := &http.Client{Timeout: 20 * time.Second}
	switch driver {
	case "wecom_webhook":
		return &wecomWebhookChannel{inst: inst, secret: strings.TrimSpace(secret), client: client}, nil
	case "wecom_app":
		return &wecomAppChannel{inst: inst, secret: strings.TrimSpace(secret), client: client}, nil
	case "wecom_aibot":
		return &wecomAIBotChannel{inst: inst, secret: strings.TrimSpace(secret), hub: hub}, nil
	case "generic_webhook":
		return &genericWebhookChannel{inst: inst, secret: strings.TrimSpace(secret), client: client}, nil
	default:
		return nil, fmt.Errorf("不支持的机器人驱动 %q（支持 wecom_aibot / wecom_webhook / wecom_app / generic_webhook）", inst.Driver)
	}
}

// SplitMarkdownChunks 将长 Markdown 文本按 UTF-8 字节上限安全切分：
// 优先按换行符边界聚合以保持段落/列表结构完整；对单个超长行再按 UTF-8 码点起始字节回退切割。
func SplitMarkdownChunks(text string, limit int) []string {
	if limit <= 0 {
		limit = maxWeComChunkBytes
	}
	if len(text) <= limit {
		return []string{text}
	}
	var chunks []string
	var cur strings.Builder
	for _, line := range strings.SplitAfter(text, "\n") {
		if cur.Len()+len(line) > limit && cur.Len() > 0 {
			chunks = append(chunks, cur.String())
			cur.Reset()
		}
		for len(line) > limit {
			cut := limit
			for cut > 0 && (line[cut]&0xC0) == 0x80 {
				cut--
			}
			if cut == 0 {
				cut = limit
			}
			chunks = append(chunks, line[:cut])
			line = line[cut:]
		}
		cur.WriteString(line)
	}
	if cur.Len() > 0 {
		chunks = append(chunks, cur.String())
	}
	return chunks
}

func botHealthStatus(inst domain.BotInstance) components.Status {
	state := components.HealthReady
	detail := fmt.Sprintf("%s · 职责: %s", inst.Driver, strings.Join(inst.Roles, ", "))
	if !inst.Enabled {
		state = components.HealthDisabled
		detail = "已停用"
	} else if inst.LastError != "" || inst.Status == "degraded" {
		state = components.HealthDegraded
		detail = inst.LastError
		if detail == "" {
			detail = "连接异常，待重试"
		}
	}
	return components.Status{
		ID: inst.ID, Kind: components.KindBotChannel, Driver: inst.Driver,
		Name: inst.Name, Enabled: inst.Enabled, State: state, Detail: detail, CheckedAt: time.Now().UTC(),
	}
}

// --- 1. WeCom Group Webhook Channel ---

type wecomWebhookChannel struct {
	inst   domain.BotInstance
	secret string // optional full webhook URL or key
	client *http.Client
}

func (c *wecomWebhookChannel) ID() string                                  { return c.inst.ID }
func (c *wecomWebhookChannel) Kind() components.Kind                       { return components.KindBotChannel }
func (c *wecomWebhookChannel) Driver() string                              { return "wecom_webhook" }
func (c *wecomWebhookChannel) Name() string                                { return c.inst.Name }
func (c *wecomWebhookChannel) Roles() []string                             { return c.inst.Roles }
func (c *wecomWebhookChannel) Health(_ context.Context) components.Status  { return botHealthStatus(c.inst) }

func (c *wecomWebhookChannel) webhookURL() (string, error) {
	u := strings.TrimSpace(c.inst.Options["webhook_url"])
	if u == "" {
		u = c.secret
	}
	if u == "" {
		return "", errors.New("wecom_webhook 缺少 webhook_url 或密钥")
	}
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		u = "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=" + url.QueryEscape(u)
	} else if c.secret != "" && !strings.Contains(u, "key=") {
		sep := "?"
		if strings.Contains(u, "?") {
			sep = "&"
		}
		u = u + sep + "key=" + url.QueryEscape(c.secret)
	}
	return u, nil
}

func (c *wecomWebhookChannel) SendMarkdown(ctx context.Context, _ string, markdown string) error {
	endpoint, err := c.webhookURL()
	if err != nil {
		return err
	}
	chunks := SplitMarkdownChunks(markdown, maxWeComChunkBytes)
	for i, chunk := range chunks {
		text := chunk
		if len(chunks) > 1 {
			text = fmt.Sprintf("**[%d/%d]**\n%s", i+1, len(chunks), chunk)
		}
		body, _ := json.Marshal(map[string]any{
			"msgtype":  "markdown",
			"markdown": map[string]string{"content": text},
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.client.Do(req)
		if err != nil {
			return fmt.Errorf("企微 Webhook 投递失败: %w", err)
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			return fmt.Errorf("企微 Webhook HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		var ack struct {
			ErrCode int    `json:"errcode"`
			ErrMsg  string `json:"errmsg"`
		}
		if err := json.Unmarshal(raw, &ack); err == nil && ack.ErrCode != 0 {
			return fmt.Errorf("企微 Webhook 拒绝 (%d): %s", ack.ErrCode, ack.ErrMsg)
		}
	}
	return nil
}

// --- 2. WeCom Enterprise App API Channel ---

type wecomAppChannel struct {
	inst   domain.BotInstance
	secret string
	client *http.Client
}

func (c *wecomAppChannel) ID() string                                 { return c.inst.ID }
func (c *wecomAppChannel) Kind() components.Kind                      { return components.KindBotChannel }
func (c *wecomAppChannel) Driver() string                             { return "wecom_app" }
func (c *wecomAppChannel) Name() string                               { return c.inst.Name }
func (c *wecomAppChannel) Roles() []string                            { return c.inst.Roles }
func (c *wecomAppChannel) Health(_ context.Context) components.Status { return botHealthStatus(c.inst) }

func (c *wecomAppChannel) SendMarkdown(ctx context.Context, target, markdown string) error {
	apiBase := strings.TrimRight(strings.TrimSpace(c.inst.Options["api_base"]), "/")
	if apiBase == "" {
		apiBase = "https://qyapi.weixin.qq.com"
	}
	corpID := strings.TrimSpace(c.inst.Options["corp_id"])
	agentID := strings.TrimSpace(c.inst.Options["agent_id"])
	toUser := strings.TrimSpace(target)
	if toUser == "" {
		toUser = strings.TrimSpace(c.inst.Options["touser"])
	}
	if corpID == "" || agentID == "" || c.secret == "" {
		return errors.New("wecom_app 缺少 corp_id、agent_id 或应用 secret")
	}
	if toUser == "" {
		return errors.New("wecom_app 缺少接收人 target / touser")
	}

	// Step 1: fetch access_token
	tokenURL := fmt.Sprintf("%s/cgi-bin/gettoken?corpid=%s&corpsecret=%s", apiBase, url.QueryEscape(corpID), url.QueryEscape(c.secret))
	reqTok, err := http.NewRequestWithContext(ctx, http.MethodGet, tokenURL, nil)
	if err != nil {
		return err
	}
	respTok, err := c.client.Do(reqTok)
	if err != nil {
		return fmt.Errorf("获取企微 access_token 失败: %w", err)
	}
	rawTok, _ := io.ReadAll(io.LimitReader(respTok.Body, 1<<20))
	respTok.Body.Close()
	if respTok.StatusCode >= 300 {
		return fmt.Errorf("获取企微 access_token HTTP %d: %s", respTok.StatusCode, strings.TrimSpace(string(rawTok)))
	}
	var tokRes struct {
		ErrCode     int    `json:"errcode"`
		ErrMsg      string `json:"errmsg"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(rawTok, &tokRes); err != nil || tokRes.ErrCode != 0 || tokRes.AccessToken == "" {
		return fmt.Errorf("企微 gettoken 异常 (%d): %s", tokRes.ErrCode, tokRes.ErrMsg)
	}

	// Step 2: send chunked markdown messages
	sendURL := fmt.Sprintf("%s/cgi-bin/message/send?access_token=%s", apiBase, url.QueryEscape(tokRes.AccessToken))
	for _, chunk := range SplitMarkdownChunks(markdown, maxWeComChunkBytes) {
		body, _ := json.Marshal(map[string]any{
			"touser":   toUser,
			"msgtype":  "markdown",
			"agentid":  agentID,
			"markdown": map[string]string{"content": chunk},
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, sendURL, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.client.Do(req)
		if err != nil {
			return fmt.Errorf("企微应用消息投递失败: %w", err)
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		var ack struct {
			ErrCode int    `json:"errcode"`
			ErrMsg  string `json:"errmsg"`
		}
		if err := json.Unmarshal(raw, &ack); err == nil && ack.ErrCode != 0 {
			return fmt.Errorf("企微应用消息拒绝 (%d): %s", ack.ErrCode, ack.ErrMsg)
		}
	}
	return nil
}

// --- 3. Generic HTTP Webhook Channel (Feishu / Slack / Custom Relays) ---

type genericWebhookChannel struct {
	inst   domain.BotInstance
	secret string
	client *http.Client
}

func (c *genericWebhookChannel) ID() string                                 { return c.inst.ID }
func (c *genericWebhookChannel) Kind() components.Kind                      { return components.KindBotChannel }
func (c *genericWebhookChannel) Driver() string                             { return "generic_webhook" }
func (c *genericWebhookChannel) Name() string                               { return c.inst.Name }
func (c *genericWebhookChannel) Roles() []string                            { return c.inst.Roles }
func (c *genericWebhookChannel) Health(_ context.Context) components.Status { return botHealthStatus(c.inst) }

func (c *genericWebhookChannel) SendMarkdown(ctx context.Context, target, markdown string) error {
	endpoint := strings.TrimSpace(c.inst.Options["webhook_url"])
	if endpoint == "" {
		return errors.New("generic_webhook 缺少 webhook_url")
	}
	payload, _ := json.Marshal(map[string]any{
		"bot_id":    c.inst.ID,
		"bot_name":  c.inst.Name,
		"roles":     c.inst.Roles,
		"target":    target,
		"markdown":  markdown,
		"timestamp": time.Now().UTC().Format(time.RFC3339),
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.secret != "" {
		req.Header.Set("Authorization", "Bearer "+c.secret)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("Webhook 投递失败: %w", err)
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("Webhook 返回 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

// --- 4. WeCom AI Bot WebSocket Long-Connection Channel & Session Manager ---

type wecomAIBotChannel struct {
	inst   domain.BotInstance
	secret string
	hub    SenderHub
}

func (c *wecomAIBotChannel) ID() string                                 { return c.inst.ID }
func (c *wecomAIBotChannel) Kind() components.Kind                      { return components.KindBotChannel }
func (c *wecomAIBotChannel) Driver() string                             { return "wecom_aibot" }
func (c *wecomAIBotChannel) Name() string                               { return c.inst.Name }
func (c *wecomAIBotChannel) Roles() []string                            { return c.inst.Roles }
func (c *wecomAIBotChannel) Health(_ context.Context) components.Status { return botHealthStatus(c.inst) }

func (c *wecomAIBotChannel) SendMarkdown(ctx context.Context, target, markdown string) error {
	chatID := strings.TrimSpace(target)
	if chatID == "" {
		chatID = strings.TrimSpace(c.inst.Options["owner_userid"])
	}
	if chatID == "" {
		return errors.New("wecom_aibot 缺少接收会话 chatid / owner_userid")
	}
	// 优先复用后台常驻 WebSocket 会话，避免与长连接并发抢占同一 bot_id 订阅通道。
	if c.hub != nil {
		if ok, err := c.hub.SendViaSession(ctx, c.inst.ID, chatID, markdown); ok {
			return err
		}
	}
	// 兜底路径：仅在未接入常驻 Hub（如测试发送或一次性工具调用）时建立短连接订阅并推送。
	botID := strings.TrimSpace(c.inst.Options["bot_id"])
	if botID == "" || c.secret == "" {
		return errors.New("wecom_aibot 缺少 bot_id 或 secret")
	}
	wsURL := strings.TrimSpace(c.inst.Options["ws_url"])
	if wsURL == "" {
		wsURL = DefaultWeComAIBotWSURL
	}
	return SendOneShotAIBotMarkdown(ctx, wsURL, botID, c.secret, chatID, markdown)
}

// errAIBotNotConnected 标识常驻会话尚未就绪（应留在 Outbox 等待重连补发，不降级成 Markdown）。
var errAIBotNotConnected = errors.New("企微 AI Bot 长连接尚未就绪，消息留在 Outbox 等待重连补发")

// SendInteractiveCard 通过企微 AI Bot 下发按钮交互模板卡片（button_interaction）；
// 若企微网关拒绝卡片结构（非断连故障），自动记录日志并无损降级为 fallbackMarkdown，确保消息必达。
func (c *wecomAIBotChannel) SendInteractiveCard(ctx context.Context, target string, card domain.BotInteractiveCard, fallbackMarkdown string) error {
	chatID := strings.TrimSpace(target)
	if chatID == "" {
		chatID = strings.TrimSpace(c.inst.Options["owner_userid"])
	}
	if chatID == "" {
		return errors.New("wecom_aibot 缺少接收会话 chatid / owner_userid")
	}
	if len(card.Buttons) == 0 {
		return c.SendMarkdown(ctx, chatID, fallbackMarkdown)
	}
	var cardErr error
	if c.hub != nil {
		if ok, err := c.hub.SendCardViaSession(ctx, c.inst.ID, chatID, card); ok {
			if err == nil {
				return nil
			}
			if errors.Is(err, errAIBotNotConnected) {
				return err
			}
			cardErr = err
		}
	}
	if cardErr == nil {
		botID := strings.TrimSpace(c.inst.Options["bot_id"])
		if botID == "" || c.secret == "" {
			return errors.New("wecom_aibot 缺少 bot_id 或 secret")
		}
		wsURL := strings.TrimSpace(c.inst.Options["ws_url"])
		if wsURL == "" {
			wsURL = DefaultWeComAIBotWSURL
		}
		cardErr = SendOneShotAIBotCard(ctx, wsURL, botID, c.secret, chatID, card)
		if cardErr == nil {
			return nil
		}
	}
	log.Printf("[wecom_aibot] bot=%s send template_card failed (%v), falling back to markdown", c.inst.ID, cardErr)
	if strings.TrimSpace(fallbackMarkdown) == "" {
		return cardErr
	}
	return c.SendMarkdown(ctx, chatID, fallbackMarkdown)
}

func truncateCardRunes(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max == 1 {
		return string(r[:1])
	}
	return string(r[:max-1]) + "…"
}

func wecomButtonStyle(style string) int {
	switch strings.ToLower(strings.TrimSpace(style)) {
	case "primary":
		return 1
	case "danger":
		return 3
	default:
		return 2
	}
}

func sanitizeWeComTaskID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		s = "card_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '@' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		if b.Len() >= 120 {
			break
		}
	}
	out := b.String()
	if out == "" {
		return "card_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	}
	return out
}

// ensureUniqueWeComTaskID 为每次外发卡片追加短随机后缀，防止重试或重复推送同一业务单据时触发企微 42014 (taskid has existed)。
func ensureUniqueWeComTaskID(raw string) string {
	base := sanitizeWeComTaskID(raw)
	suffix := "_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	maxBase := 120 - len(suffix)
	if len(base) > maxBase {
		base = base[:maxBase]
	}
	return base + suffix
}

func applyWeComResolvedButtonState(tpl map[string]any, title string) {
	rep := truncateCardRunes(strings.TrimSpace(title), 16)
	if rep == "" {
		rep = "已处理"
	}
	// 企微 button_interaction 严格要求 button_list 长度为 1~6（缺省会返回 40016 invalid button size）；
	// 保留 1 个合法占位按钮并同时设置顶层 replace_text，企微客户端方可将按钮区置灰替换为不可点击文案。
	tpl["button_list"] = []map[string]any{
		{
			"text":  truncateCardRunes(rep, 12),
			"style": 2,
			"key":   "noop:resolved",
		},
	}
	tpl["replace_text"] = rep
}

// BuildWeComTemplateCard 将平台中性的 BotInteractiveCard 转换为企微智能机器人 template_card JSON 结构：
// - task_id 严格清洗为企微允许的 [A-Za-z0-9_-@] 字符集（最长 120 字节）；
// - 带按钮时构建 button_interaction 卡片（最多 6 个按钮，严格遵守企微字段字数限制）；
// - 无按钮时（如点击后原地刷新已处理态）保持 button_interaction，携带合法占位 button_list 与 replace_text 将按钮区置灰禁用。
func BuildWeComTemplateCard(card domain.BotInteractiveCard) map[string]any {
	taskID := sanitizeWeComTaskID(card.TaskID)

	sourceDesc := strings.TrimSpace(card.Source)
	if sourceDesc == "" {
		sourceDesc = "Lagrangian"
	}

	mainTitle := map[string]any{
		"title": truncateCardRunes(card.Title, 26),
	}
	if desc := strings.TrimSpace(card.Desc); desc != "" {
		mainTitle["desc"] = truncateCardRunes(desc, 30)
	}

	tpl := map[string]any{
		"card_type":  "button_interaction",
		"task_id":    taskID,
		"source":     map[string]any{"desc": truncateCardRunes(sourceDesc, 13), "desc_color": 0},
		"main_title": mainTitle,
	}

	if sub := strings.TrimSpace(card.SubTitle); sub != "" {
		tpl["sub_title_text"] = truncateCardRunes(sub, 112)
	}

	if qt := strings.TrimSpace(card.QuoteText); qt != "" {
		qa := map[string]any{
			"type":       0,
			"quote_text": truncateCardRunes(qt, 500),
		}
		if qtitle := strings.TrimSpace(card.QuoteTitle); qtitle != "" {
			qa["title"] = truncateCardRunes(qtitle, 26)
		}
		tpl["quote_area"] = qa
	}

	if len(card.Fields) > 0 {
		hList := make([]map[string]any, 0, min(len(card.Fields), 6))
		for i, f := range card.Fields {
			if i >= 6 {
				break
			}
			k := truncateCardRunes(f.Key, 5)
			v := truncateCardRunes(f.Value, 26)
			if k == "" || v == "" {
				continue
			}
			hList = append(hList, map[string]any{
				"keyname": k,
				"value":   v,
			})
		}
		if len(hList) > 0 {
			tpl["horizontal_content_list"] = hList
		}
	}

	if len(card.Buttons) > 0 {
		btns := make([]map[string]any, 0, min(len(card.Buttons), 6))
		for i, b := range card.Buttons {
			if i >= 6 {
				break
			}
			key := truncateCardRunes(b.Key, 128)
			label := truncateCardRunes(b.Label, 12)
			if key == "" || label == "" {
				continue
			}
			btns = append(btns, map[string]any{
				"text":  label,
				"style": wecomButtonStyle(b.Style),
				"key":   key,
			})
		}
		if len(btns) > 0 {
			tpl["button_list"] = btns
		} else {
			applyWeComResolvedButtonState(tpl, card.Title)
		}
	} else {
		applyWeComResolvedButtonState(tpl, card.Title)
	}
	return tpl
}

// SendOneShotAIBotCard 通过一次性短连接鉴权并推送单张企微模板卡片（供未接入常驻 Hub 时兜底）。
func SendOneShotAIBotCard(ctx context.Context, wsURL, botID, secret, chatID string, card domain.BotInteractiveCard) error {
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	conn, _, err := dialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return fmt.Errorf("连接企微 AI Bot 网关失败: %w", err)
	}
	defer conn.Close()

	deadline := time.Now().Add(20 * time.Second)
	_ = conn.SetReadDeadline(deadline)
	_ = conn.SetWriteDeadline(deadline)
	subBody, _ := json.Marshal(map[string]string{"bot_id": botID, "secret": secret})
	if err := conn.WriteJSON(aibotFrame{
		Cmd:     "aibot_subscribe",
		Headers: map[string]string{"req_id": uuid.NewString()},
		Body:    subBody,
	}); err != nil {
		return fmt.Errorf("发送 aibot_subscribe 失败: %w", err)
	}
	var ack aibotFrame
	if err := conn.ReadJSON(&ack); err != nil {
		return fmt.Errorf("读取 aibot_subscribe 响应失败: %w", err)
	}
	if ack.ErrCode != 0 {
		return fmt.Errorf("企微 AI Bot 鉴权失败 (%d): %s", ack.ErrCode, ack.ErrMsg)
	}
	card.TaskID = ensureUniqueWeComTaskID(card.TaskID)
	msgBody, _ := json.Marshal(map[string]any{
		"chatid":        chatID,
		"chat_type":     1,
		"msgtype":       "template_card",
		"template_card": BuildWeComTemplateCard(card),
	})
	if err := conn.WriteJSON(aibotFrame{
		Cmd:     "aibot_send_msg",
		Headers: map[string]string{"req_id": uuid.NewString()},
		Body:    msgBody,
	}); err != nil {
		return fmt.Errorf("发送模板卡片失败: %w", err)
	}
	var sendAck aibotFrame
	if err := conn.ReadJSON(&sendAck); err != nil {
		return fmt.Errorf("读取模板卡片回执失败: %w", err)
	}
	if sendAck.ErrCode != 0 {
		return fmt.Errorf("企微模板卡片推送失败 (%d): %s", sendAck.ErrCode, sendAck.ErrMsg)
	}
	return nil
}

type aibotFrame struct {
	Cmd     string            `json:"cmd,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    json.RawMessage   `json:"body,omitempty"`
	ErrCode int               `json:"errcode,omitempty"`
	ErrMsg  string            `json:"errmsg,omitempty"`
}

// SendOneShotAIBotMarkdown dials wsURL, authenticates via aibot_subscribe, and
// transmits markdown chunks via aibot_send_msg.
func SendOneShotAIBotMarkdown(ctx context.Context, wsURL, botID, secret, chatID, markdown string) error {
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	conn, _, err := dialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return fmt.Errorf("连接企微 AI Bot 网关失败: %w", err)
	}
	defer conn.Close()

	deadline := time.Now().Add(20 * time.Second)
	_ = conn.SetReadDeadline(deadline)
	_ = conn.SetWriteDeadline(deadline)
	subReqID := uuid.NewString()
	subBody, _ := json.Marshal(map[string]string{"bot_id": botID, "secret": secret})
	if err := conn.WriteJSON(aibotFrame{
		Cmd:     "aibot_subscribe",
		Headers: map[string]string{"req_id": subReqID},
		Body:    subBody,
	}); err != nil {
		return fmt.Errorf("发送 aibot_subscribe 失败: %w", err)
	}
	var ack aibotFrame
	if err := conn.ReadJSON(&ack); err != nil {
		return fmt.Errorf("读取 aibot_subscribe 响应失败: %w", err)
	}
	if ack.ErrCode != 0 {
		return fmt.Errorf("企微 AI Bot 鉴权失败 (%d): %s", ack.ErrCode, ack.ErrMsg)
	}

	for _, chunk := range SplitMarkdownChunks(markdown, maxWeComChunkBytes) {
		msgBody, _ := json.Marshal(map[string]any{
			"chatid":    chatID,
			"chat_type": 1,
			"msgtype":   "markdown",
			"markdown":  map[string]string{"content": chunk},
		})
		if err := conn.WriteJSON(aibotFrame{
			Cmd:     "aibot_send_msg",
			Headers: map[string]string{"req_id": uuid.NewString()},
			Body:    msgBody,
		}); err != nil {
			return fmt.Errorf("发送 aibot_send_msg 失败: %w", err)
		}
		var sendAck aibotFrame
		if err := conn.ReadJSON(&sendAck); err != nil {
			return fmt.Errorf("读取 aibot_send_msg 回执失败: %w", err)
		}
		if sendAck.ErrCode != 0 {
			return fmt.Errorf("企微 AI Bot 推送失败 (%d): %s", sendAck.ErrCode, sendAck.ErrMsg)
		}
	}
	return nil
}

// InboundHandler processes an inbound text message received on a wecom_aibot
// WebSocket session and returns the Markdown reply.
type InboundHandler func(ctx context.Context, botID, senderUserID, text string) (string, error)

// RichInboundHandler processes an inbound text message and optionally returns an
// interactive button card (e.g. C# confirmation card staged by tool calls) to send alongside the reply.
type RichInboundHandler func(ctx context.Context, botID, senderUserID, text string) (string, *domain.BotInteractiveCard, error)

// CardEvent encapsulates a template_card button click callback pushed by wecom_aibot.
type CardEvent struct {
	BotID        string
	SenderUserID string
	ChatID       string
	EventType    string
	EventKey     string
	TaskID       string
	CardType     string
	ResponseCode string
}

// CardEventResult defines the in-place updated card and optional follow-up receipt message.
type CardEventResult struct {
	UpdatedCard *domain.BotInteractiveCard
	ReplyMD     string
}

// CardEventHandler handles interactive card button click callbacks.
type CardEventHandler func(ctx context.Context, ev CardEvent) (CardEventResult, error)

// StatusReporter persists live online/degraded state for a wecom_aibot instance.
type StatusReporter func(ctx context.Context, botID, status, lastErr string)

// AIBotHub 统一管理全部已启用 wecom_aibot 实例的常驻 WebSocket 长连接生命周期，
// 负责配置热同步、断线指数退避重连、30 秒心跳保活、入站消息/按钮事件回调分发以及主动推送的 req_id 回执关联。
type AIBotHub struct {
	mu          sync.RWMutex
	sessions    map[string]*aiBotSession
	handler     InboundHandler
	richHandler RichInboundHandler
	cardHandler CardEventHandler
	reporter    StatusReporter
}

func NewAIBotHub(handler InboundHandler, reporter StatusReporter) *AIBotHub {
	return &AIBotHub{
		sessions: map[string]*aiBotSession{},
		handler:  handler,
		reporter: reporter,
	}
}

// SetRichInboundHandler 注册支持附带交互式卡片的入站消息处理器（若已注册则优先于普通 InboundHandler）。
func (h *AIBotHub) SetRichInboundHandler(fn RichInboundHandler) {
	h.mu.Lock()
	h.richHandler = fn
	h.mu.Unlock()
}

// SetCardEventHandler 注册模板卡片按钮点击事件（aibot_event_callback / template_card_event）处理器。
func (h *AIBotHub) SetCardEventHandler(fn CardEventHandler) {
	h.mu.Lock()
	h.cardHandler = fn
	h.mu.Unlock()
}

type aiBotSession struct {
	botID   string
	wsURL   string
	appID   string
	secret  string
	cancel  context.CancelFunc
	writeMu sync.Mutex
	connMu  sync.RWMutex
	conn    *websocket.Conn
	acksMu  sync.Mutex
	acks    map[string]chan aibotFrame
}

// Sync 将运行中的 wecom_aibot 长连接集合与最新配置对齐：
// 若机器人被停用或 bot_id / secret / ws_url 任一变更，先取消旧会话再按新配置重建。
func (h *AIBotHub) Sync(parentCtx context.Context, bots []domain.BotInstance, secretsByBot map[string]string) {
	desired := map[string]domain.BotInstance{}
	for _, b := range bots {
		if b.Enabled && strings.EqualFold(b.Driver, "wecom_aibot") {
			desired[b.ID] = b
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	for id, sess := range h.sessions {
		b, ok := desired[id]
		wsURL := strings.TrimSpace(b.Options["ws_url"])
		if wsURL == "" {
			wsURL = DefaultWeComAIBotWSURL
		}
		if !ok || sess.appID != strings.TrimSpace(b.Options["bot_id"]) || sess.secret != secretsByBot[id] || sess.wsURL != wsURL {
			sess.cancel()
			delete(h.sessions, id)
		}
	}

	for id, b := range desired {
		if _, exists := h.sessions[id]; exists {
			continue
		}
		appID := strings.TrimSpace(b.Options["bot_id"])
		sec := strings.TrimSpace(secretsByBot[id])
		if appID == "" || sec == "" {
			continue
		}
		wsURL := strings.TrimSpace(b.Options["ws_url"])
		if wsURL == "" {
			wsURL = DefaultWeComAIBotWSURL
		}
		ctx, cancel := context.WithCancel(parentCtx)
		sess := &aiBotSession{
			botID:  id,
			wsURL:  wsURL,
			appID:  appID,
			secret: sec,
			cancel: cancel,
			acks:   map[string]chan aibotFrame{},
		}
		h.sessions[id] = sess
		go h.runSession(ctx, sess)
	}
}

func (h *AIBotHub) StopAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, sess := range h.sessions {
		sess.cancel()
		delete(h.sessions, id)
	}
}

// SendViaSession 通过指定机器人的活跃长连接发送分片 Markdown，并通过 req_id 通道同步等待网关回执。
// 返回值 handled=true 表示该 botID 已由 Hub 纳管：即使当前处于重连窗口（conn==nil），也直接返回错误
// 让消息滞留在 Outbox 等待重连补发，而非降级开新短连接踢掉正在恢复的长连接。
func (h *AIBotHub) SendViaSession(ctx context.Context, botID, target, markdown string) (bool, error) {
	if h == nil {
		return false, nil
	}
	h.mu.RLock()
	sess, ok := h.sessions[botID]
	h.mu.RUnlock()
	if !ok {
		return false, nil
	}
	sess.connMu.RLock()
	conn := sess.conn
	sess.connMu.RUnlock()
	if conn == nil {
		return true, errAIBotNotConnected
	}

	for _, chunk := range SplitMarkdownChunks(markdown, maxWeComChunkBytes) {
		reqID := uuid.NewString()
		ch := make(chan aibotFrame, 1)
		sess.acksMu.Lock()
		sess.acks[reqID] = ch
		sess.acksMu.Unlock()

		msgBody, _ := json.Marshal(map[string]any{
			"chatid":    target,
			"chat_type": 1,
			"msgtype":   "markdown",
			"markdown":  map[string]string{"content": chunk},
		})
		err := sess.writeFrame(aibotFrame{
			Cmd:     "aibot_send_msg",
			Headers: map[string]string{"req_id": reqID},
			Body:    msgBody,
		})
		if err != nil {
			sess.removeAck(reqID)
			return true, err
		}
		select {
		case ack := <-ch:
			if ack.ErrCode != 0 {
				return true, fmt.Errorf("企微 AI Bot 推送失败 (%d): %s", ack.ErrCode, ack.ErrMsg)
			}
		case <-time.After(12 * time.Second):
			sess.removeAck(reqID)
			return true, errors.New("企微 AI Bot 发送等待回执超时")
		case <-ctx.Done():
			sess.removeAck(reqID)
			return true, ctx.Err()
		}
	}
	return true, nil
}

// SendCardViaSession 通过指定机器人的活跃长连接推送交互式模板卡片，并同步等待网关回执。
func (h *AIBotHub) SendCardViaSession(ctx context.Context, botID, target string, card domain.BotInteractiveCard) (bool, error) {
	if h == nil {
		return false, nil
	}
	h.mu.RLock()
	sess, ok := h.sessions[botID]
	h.mu.RUnlock()
	if !ok {
		return false, nil
	}
	sess.connMu.RLock()
	conn := sess.conn
	sess.connMu.RUnlock()
	if conn == nil {
		return true, errAIBotNotConnected
	}

	reqID := uuid.NewString()
	ch := make(chan aibotFrame, 1)
	sess.acksMu.Lock()
	sess.acks[reqID] = ch
	sess.acksMu.Unlock()

	card.TaskID = ensureUniqueWeComTaskID(card.TaskID)
	msgBody, _ := json.Marshal(map[string]any{
		"chatid":        target,
		"chat_type":     1,
		"msgtype":       "template_card",
		"template_card": BuildWeComTemplateCard(card),
	})
	err := sess.writeFrame(aibotFrame{
		Cmd:     "aibot_send_msg",
		Headers: map[string]string{"req_id": reqID},
		Body:    msgBody,
	})
	if err != nil {
		sess.removeAck(reqID)
		return true, err
	}
	select {
	case ack := <-ch:
		if ack.ErrCode != 0 {
			return true, fmt.Errorf("企微模板卡片推送失败 (%d): %s", ack.ErrCode, ack.ErrMsg)
		}
	case <-time.After(12 * time.Second):
		sess.removeAck(reqID)
		return true, errors.New("企微模板卡片发送等待回执超时")
	case <-ctx.Done():
		sess.removeAck(reqID)
		return true, ctx.Err()
	}
	return true, nil
}

func (s *aiBotSession) writeFrame(f aibotFrame) error {
	s.connMu.RLock()
	conn := s.conn
	s.connMu.RUnlock()
	if conn == nil {
		return errors.New("websocket not connected")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return conn.WriteJSON(f)
}

func (s *aiBotSession) removeAck(reqID string) {
	s.acksMu.Lock()
	delete(s.acks, reqID)
	s.acksMu.Unlock()
}

func (h *AIBotHub) runSession(ctx context.Context, sess *aiBotSession) {
	backoff := 2 * time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		err := h.connectAndServe(ctx, sess)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Printf("[wecom_aibot] bot=%s session ended: %v (reconnect in %s)", sess.botID, err, backoff)
		}
		if h.reporter != nil && err != nil {
			h.reporter(context.Background(), sess.botID, "degraded", err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
			if backoff < 30*time.Second {
				backoff *= 2
			}
		}
	}
}

// connectAndServe 完成单次 WebSocket 建连、aibot_subscribe 鉴权、启动 30s ping 保活协程，
// 并持续读取下行帧：将 aibot_msg_callback 异步派发给业务处理器，将其余带 req_id 的回执投递给等待方。
func (h *AIBotHub) connectAndServe(ctx context.Context, sess *aiBotSession) error {
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	conn, _, err := dialer.DialContext(ctx, sess.wsURL, nil)
	if err != nil {
		return fmt.Errorf("连接企微 AI Bot 失败: %w", err)
	}
	defer func() {
		sess.connMu.Lock()
		sess.conn = nil
		sess.connMu.Unlock()
		_ = conn.Close()
	}()

	subBody, _ := json.Marshal(map[string]string{"bot_id": sess.appID, "secret": sess.secret})
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err := conn.WriteJSON(aibotFrame{
		Cmd:     "aibot_subscribe",
		Headers: map[string]string{"req_id": uuid.NewString()},
		Body:    subBody,
	}); err != nil {
		return err
	}
	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	var ack aibotFrame
	if err := conn.ReadJSON(&ack); err != nil {
		return err
	}
	if ack.ErrCode != 0 {
		log.Printf("[wecom_aibot] bot=%s subscribe failed errcode=%d errmsg=%s", sess.botID, ack.ErrCode, ack.ErrMsg)
		return fmt.Errorf("企微 AI Bot 订阅鉴权失败 (%d): %s", ack.ErrCode, ack.ErrMsg)
	}
	log.Printf("[wecom_aibot] bot=%s subscribed online (ws=%s, ack_cmd=%q, ack_errcode=%d, ack_errmsg=%q)", sess.botID, sess.wsURL, ack.Cmd, ack.ErrCode, ack.ErrMsg)
	_ = conn.SetReadDeadline(time.Time{})

	sess.connMu.Lock()
	sess.conn = conn
	sess.connMu.Unlock()
	if h.reporter != nil {
		h.reporter(context.Background(), sess.botID, "online", "")
	}

	pingDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				_ = conn.Close()
				return
			case <-pingDone:
				return
			case <-ticker.C:
				if err := sess.writeFrame(aibotFrame{Cmd: "ping", Headers: map[string]string{"req_id": uuid.NewString()}}); err != nil {
					log.Printf("[wecom_aibot] bot=%s ping error: %v", sess.botID, err)
				}
			}
		}
	}()
	defer close(pingDone)

	for {
		var frame aibotFrame
		if err := conn.ReadJSON(&frame); err != nil {
			log.Printf("[wecom_aibot] bot=%s read closed: %v", sess.botID, err)
			return err
		}
		reqID := frame.Headers["req_id"]
		if frame.Cmd == "aibot_msg_callback" {
			log.Printf("[wecom_aibot] bot=%s recv cmd=%s req_id=%s body=%s", sess.botID, frame.Cmd, reqID, string(frame.Body))
			go h.handleCallback(ctx, sess, frame)
			continue
		}
		if frame.Cmd == "aibot_event_callback" {
			log.Printf("[wecom_aibot] bot=%s recv cmd=%s req_id=%s body=%s", sess.botID, frame.Cmd, reqID, string(frame.Body))
			go h.handleEventCallback(ctx, sess, frame)
			continue
		}
		if frame.Cmd != "" && frame.Cmd != "pong" {
			log.Printf("[wecom_aibot] bot=%s recv cmd=%s req_id=%s errcode=%d errmsg=%s body=%s", sess.botID, frame.Cmd, reqID, frame.ErrCode, frame.ErrMsg, string(frame.Body))
		} else if frame.ErrCode != 0 {
			log.Printf("[wecom_aibot] bot=%s recv ack req_id=%s errcode=%d errmsg=%s", sess.botID, reqID, frame.ErrCode, frame.ErrMsg)
		}
		if reqID != "" {
			sess.acksMu.Lock()
			ch, ok := sess.acks[reqID]
			if ok {
				delete(sess.acks, reqID)
			}
			sess.acksMu.Unlock()
			if ok {
				ch <- frame
			}
		}
	}
}

func (h *AIBotHub) handleCallback(ctx context.Context, sess *aiBotSession, frame aibotFrame) {
	h.mu.RLock()
	richHandler := h.richHandler
	plainHandler := h.handler
	h.mu.RUnlock()
	if richHandler == nil && plainHandler == nil {
		return
	}
	var body struct {
		ChatID string `json:"chatid"`
		From   struct {
			UserID string `json:"userid"`
		} `json:"from"`
		MsgType string `json:"msgtype"`
		Text    struct {
			Content string `json:"content"`
		} `json:"text"`
		Mixed struct {
			MsgItem []struct {
				MsgType string `json:"msgtype"`
				Text    struct {
					Content string `json:"content"`
				} `json:"text"`
			} `json:"msg_item"`
		} `json:"mixed"`
	}
	if err := json.Unmarshal(frame.Body, &body); err != nil {
		log.Printf("[wecom_aibot] bot=%s unmarshal callback failed: %v", sess.botID, err)
		return
	}
	content := strings.TrimSpace(body.Text.Content)
	if content == "" && body.MsgType == "mixed" {
		var parts []string
		for _, it := range body.Mixed.MsgItem {
			if it.MsgType == "text" && strings.TrimSpace(it.Text.Content) != "" {
				parts = append(parts, strings.TrimSpace(it.Text.Content))
			}
		}
		content = strings.Join(parts, "\n")
	}
	if content == "" {
		log.Printf("[wecom_aibot] bot=%s ignored callback msgtype=%s from=%s (empty text)", sess.botID, body.MsgType, body.From.UserID)
		return
	}
	reqID := frame.Headers["req_id"]
	streamID := uuid.NewString()

	var (
		streamMu       sync.Mutex
		streamFinished bool
		streamSent     bool
		lastContent    string
		lastSentAt     time.Time
	)

	writeStreamFrame := func(contentMD string, finish bool) error {
		payload := truncateUTF8Bytes(strings.TrimSpace(contentMD), maxWeComStreamBytes)
		respBody, _ := json.Marshal(map[string]any{
			"msgtype": "stream",
			"stream": map[string]any{
				"id":      streamID,
				"finish":  finish,
				"content": payload,
			},
		})
		return sess.writeFrame(aibotFrame{
			Cmd:     "aibot_respond_msg",
			Headers: map[string]string{"req_id": reqID},
			Body:    respBody,
		})
	}

	emitProgress := func(progressMD string) {
		trimmed := strings.TrimSpace(progressMD)
		if trimmed == "" {
			return
		}
		streamMu.Lock()
		if streamFinished || trimmed == lastContent {
			streamMu.Unlock()
			return
		}
		// 首帧进度立即发出以尽快给用户反馈，后续中间帧按 minWeComStreamInterval 节流防限流。
		if streamSent && time.Since(lastSentAt) < minWeComStreamInterval {
			streamMu.Unlock()
			return
		}
		lastContent = trimmed
		lastSentAt = time.Now()
		streamSent = true
		streamMu.Unlock()

		if err := writeStreamFrame(trimmed, false); err != nil {
			log.Printf("[wecom_aibot] bot=%s send progress stream failed req_id=%s err=%v", sess.botID, reqID, err)
		} else {
			log.Printf("[wecom_aibot] bot=%s sent progress stream req_id=%s stream_id=%s len=%d", sess.botID, reqID, streamID, len(trimmed))
		}
	}

	cbCtx := WithStreamProgress(ctx, emitProgress)
	var (
		reply string
		card  *domain.BotInteractiveCard
		err   error
	)
	if richHandler != nil {
		reply, card, err = richHandler(cbCtx, sess.botID, body.From.UserID, content)
	} else {
		reply, err = plainHandler(cbCtx, sess.botID, body.From.UserID, content)
	}
	if err != nil {
		if errors.Is(err, context.Canceled) {
			reply = "服务正在重启或连接中断，本次处理未完成，请稍后重试。"
		} else {
			reply = "处理消息失败：" + err.Error()
		}
	}

	streamMu.Lock()
	streamFinished = true
	hadProgress := streamSent
	streamMu.Unlock()

	if strings.TrimSpace(reply) == "" {
		if !hadProgress && card == nil {
			return
		}
		reply = "处理已完成。"
	}
	if err := writeStreamFrame(reply, true); err != nil {
		log.Printf("[wecom_aibot] bot=%s send aibot_respond_msg failed req_id=%s err=%v", sess.botID, reqID, err)
	} else {
		log.Printf("[wecom_aibot] bot=%s sent aibot_respond_msg req_id=%s stream_id=%s from=%s len=%d", sess.botID, reqID, streamID, body.From.UserID, len(reply))
	}

	// 若本轮回复产生了待确认交互卡片（如 C# 高风险二次确认），紧随文本流发送可点击按钮卡片。
	if card != nil && len(card.Buttons) > 0 {
		chatTarget := strings.TrimSpace(body.ChatID)
		if chatTarget == "" {
			chatTarget = strings.TrimSpace(body.From.UserID)
		}
		if chatTarget != "" {
			cardCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, cerr := h.SendCardViaSession(cardCtx, sess.botID, chatTarget, *card); cerr != nil {
				log.Printf("[wecom_aibot] bot=%s send follow-up interactive card failed target=%s err=%v", sess.botID, chatTarget, cerr)
			}
		}
	}
}

// ParseWeComCardEvent 兼容解析企微 AI Bot 长连接 aibot_event_callback 报文中的模板卡片按钮点击事件。
func ParseWeComCardEvent(botID string, rawBody []byte) (CardEvent, bool) {
	var body struct {
		ChatID string `json:"chatid"`
		From   struct {
			UserID string `json:"userid"`
		} `json:"from"`
		Event struct {
			EventType         string `json:"eventtype"`
			EventKey          string `json:"event_key"`
			TaskID            string `json:"task_id"`
			CardType          string `json:"card_type"`
			ResponseCode      string `json:"response_code"`
			TemplateCardEvent *struct {
				EventKey     string `json:"event_key"`
				TaskID       string `json:"task_id"`
				CardType     string `json:"card_type"`
				ResponseCode string `json:"response_code"`
			} `json:"template_card_event"`
		} `json:"event"`
		TemplateCardEvent *struct {
			EventKey     string `json:"event_key"`
			TaskID       string `json:"task_id"`
			CardType     string `json:"card_type"`
			ResponseCode string `json:"response_code"`
		} `json:"template_card_event"`
	}
	if err := json.Unmarshal(rawBody, &body); err != nil {
		return CardEvent{}, false
	}
	evType := strings.ToLower(strings.TrimSpace(body.Event.EventType))
	if evType == "" && body.TemplateCardEvent != nil {
		evType = "template_card_event"
	}
	if evType != "template_card_event" {
		return CardEvent{}, false
	}
	evKey := strings.TrimSpace(body.Event.EventKey)
	taskID := strings.TrimSpace(body.Event.TaskID)
	cardType := strings.TrimSpace(body.Event.CardType)
	respCode := strings.TrimSpace(body.Event.ResponseCode)
	for _, nested := range []*struct {
		EventKey     string `json:"event_key"`
		TaskID       string `json:"task_id"`
		CardType     string `json:"card_type"`
		ResponseCode string `json:"response_code"`
	}{body.Event.TemplateCardEvent, body.TemplateCardEvent} {
		if nested == nil {
			continue
		}
		if evKey == "" {
			evKey = strings.TrimSpace(nested.EventKey)
		}
		if taskID == "" {
			taskID = strings.TrimSpace(nested.TaskID)
		}
		if cardType == "" {
			cardType = strings.TrimSpace(nested.CardType)
		}
		if respCode == "" {
			respCode = strings.TrimSpace(nested.ResponseCode)
		}
	}
	if evKey == "" {
		return CardEvent{}, false
	}
	return CardEvent{
		BotID:        botID,
		SenderUserID: strings.TrimSpace(body.From.UserID),
		ChatID:       strings.TrimSpace(body.ChatID),
		EventType:    evType,
		EventKey:     evKey,
		TaskID:       taskID,
		CardType:     cardType,
		ResponseCode: respCode,
	}, true
}

func (h *AIBotHub) handleEventCallback(ctx context.Context, sess *aiBotSession, frame aibotFrame) {
	h.mu.RLock()
	cardHandler := h.cardHandler
	h.mu.RUnlock()
	if cardHandler == nil {
		return
	}
	ev, ok := ParseWeComCardEvent(sess.botID, frame.Body)
	if !ok {
		return
	}
	reqID := frame.Headers["req_id"]
	evCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	res, err := cardHandler(evCtx, ev)
	if err != nil {
		log.Printf("[wecom_aibot] bot=%s card event handler error key=%s err=%v", sess.botID, ev.EventKey, err)
		if res.UpdatedCard == nil {
			res.UpdatedCard = &domain.BotInteractiveCard{
				TaskID:   ev.TaskID,
				Title:    "操作处理失败",
				SubTitle: truncateCardRunes(err.Error(), 112),
			}
		}
		if res.ReplyMD == "" {
			res.ReplyMD = "按钮操作处理失败：" + err.Error()
		}
	}

	// 优先通过 aibot_respond_update_msg 原地更新原卡片（将按钮区置灰替换防止重复点击），并等待网关 ACK。
	updatedOK := false
	if res.UpdatedCard != nil && reqID != "" {
		if res.UpdatedCard.TaskID == "" {
			res.UpdatedCard.TaskID = ev.TaskID
		}
		updBody, _ := json.Marshal(map[string]any{
			"response_type": "update_template_card",
			"template_card": BuildWeComTemplateCard(*res.UpdatedCard),
		})
		ackCh := make(chan aibotFrame, 1)
		sess.acksMu.Lock()
		sess.acks[reqID] = ackCh
		sess.acksMu.Unlock()
		if werr := sess.writeFrame(aibotFrame{
			Cmd:     "aibot_respond_update_msg",
			Headers: map[string]string{"req_id": reqID},
			Body:    updBody,
		}); werr != nil {
			sess.removeAck(reqID)
			log.Printf("[wecom_aibot] bot=%s send aibot_respond_update_msg failed req_id=%s err=%v", sess.botID, reqID, werr)
		} else {
			select {
			case ack := <-ackCh:
				if ack.ErrCode == 0 {
					updatedOK = true
					log.Printf("[wecom_aibot] bot=%s updated card ok req_id=%s key=%s", sess.botID, reqID, ev.EventKey)
				} else {
					log.Printf("[wecom_aibot] bot=%s aibot_respond_update_msg rejected req_id=%s key=%s errcode=%d errmsg=%s", sess.botID, reqID, ev.EventKey, ack.ErrCode, ack.ErrMsg)
				}
			case <-time.After(5 * time.Second):
				sess.removeAck(reqID)
				log.Printf("[wecom_aibot] bot=%s wait aibot_respond_update_msg ack timeout req_id=%s key=%s", sess.botID, reqID, ev.EventKey)
			case <-evCtx.Done():
				sess.removeAck(reqID)
				log.Printf("[wecom_aibot] bot=%s wait aibot_respond_update_msg canceled req_id=%s key=%s", sess.botID, reqID, ev.EventKey)
			}
		}
	}

	// 同步发送简短回执消息，确保即使卡片已被上滑也能在最新聊天流看到结果；若原地更新失败则作为主反馈。
	if strings.TrimSpace(res.ReplyMD) != "" {
		target := strings.TrimSpace(ev.ChatID)
		if target == "" {
			target = strings.TrimSpace(ev.SenderUserID)
		}
		if target != "" {
			sendCtx, sCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer sCancel()
			if _, serr := h.SendViaSession(sendCtx, sess.botID, target, res.ReplyMD); serr != nil && !updatedOK {
				log.Printf("[wecom_aibot] bot=%s send card receipt failed target=%s err=%v", sess.botID, target, serr)
			}
		}
	}
}
