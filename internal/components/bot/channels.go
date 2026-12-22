// Package bot implements pluggable BotChannel adapters for multi-instance WeCom
// bots (WeCom AI Bot WebSocket long-connection, WeCom group webhook, WeCom
// enterprise app API) and generic HTTP webhooks.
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
	DefaultWeComAIBotWSURL   = "wss://openws.work.weixin.qq.com"
	maxWeComChunkBytes       = 3800
	maxWeComStreamBytes      = 19000 // safely under WeCom AI Bot 20480-byte per-frame stream cap
	minWeComStreamInterval   = 1200 * time.Millisecond
)

// StreamProgressFunc publishes an intermediate in-place Markdown progress update
// for an active inbound bot request (used by channels that support native streaming
// bubble updates such as WeCom AI Bot WebSocket).
type StreamProgressFunc func(contentMD string)

type streamProgressCtxKey struct{}

// WithStreamProgress attaches a protocol-neutral progress emitter to ctx.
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

// SenderHub allows outbox delivery to route proactive messages through live
// WebSocket sessions (e.g. wecom_aibot) managed by the background scheduler.
type SenderHub interface {
	SendViaSession(ctx context.Context, botID, target, markdown string) (bool, error)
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

// SplitMarkdownChunks splits a Markdown payload into UTF-8 safe byte chunks.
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
	// Prefer active persistent WebSocket session managed by the scheduler.
	if c.hub != nil {
		if ok, err := c.hub.SendViaSession(ctx, c.inst.ID, chatID, markdown); ok {
			return err
		}
	}
	// Fallback: open a short-lived WebSocket connection, subscribe, and send.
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

// StatusReporter persists live online/degraded state for a wecom_aibot instance.
type StatusReporter func(ctx context.Context, botID, status, lastErr string)

// AIBotHub manages concurrent persistent WebSocket sessions for all enabled
// wecom_aibot instances with automatic reconnect and heartbeat.
type AIBotHub struct {
	mu       sync.RWMutex
	sessions map[string]*aiBotSession
	handler  InboundHandler
	reporter StatusReporter
}

func NewAIBotHub(handler InboundHandler, reporter StatusReporter) *AIBotHub {
	return &AIBotHub{
		sessions: map[string]*aiBotSession{},
		handler:  handler,
		reporter: reporter,
	}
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

// Sync reconciles active wecom_aibot WebSocket sessions against desired bots.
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

func (h *AIBotHub) SendViaSession(ctx context.Context, botID, target, markdown string) (bool, error) {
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
		return true, errors.New("企微 AI Bot 长连接尚未就绪，消息留在 Outbox 等待重连补发")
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
	if h.handler == nil {
		return
	}
	var body struct {
		From struct {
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
		// Always allow the first progress frame immediately; throttle subsequent
		// frames to stay safely under WeCom's per-conversation rate limit.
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
	reply, err := h.handler(cbCtx, sess.botID, body.From.UserID, content)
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
		if !hadProgress {
			return
		}
		reply = "处理已完成。"
	}
	if err := writeStreamFrame(reply, true); err != nil {
		log.Printf("[wecom_aibot] bot=%s send aibot_respond_msg failed req_id=%s err=%v", sess.botID, reqID, err)
	} else {
		log.Printf("[wecom_aibot] bot=%s sent aibot_respond_msg req_id=%s stream_id=%s from=%s len=%d", sess.botID, reqID, streamID, body.From.UserID, len(reply))
	}
}
