package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

const cliStreamStandbyMaxAge = 20 * time.Minute

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	// Keep at most 32 KiB of recent stderr diagnostics.
	if b.buf.Len() > 32<<10 {
		b.buf.Reset()
	}
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(b.buf.String())
}

// isStreamJSONCLITemplate detects whether a cli_command template configures
// persistent bidirectional NDJSON stdio mode (--input-format stream-json +
// --output-format stream-json).
func isStreamJSONCLITemplate(tpl string) bool {
	fields := splitCommandArgs(strings.TrimSpace(tpl))
	if len(fields) == 0 {
		return false
	}
	hasInput := false
	hasOutput := false
	for i := 1; i < len(fields); i++ {
		tok := fields[i]
		if tok == "--input-format=stream-json" {
			hasInput = true
			continue
		}
		if tok == "--output-format=stream-json" {
			hasOutput = true
			continue
		}
		if tok == "--input-format" && i+1 < len(fields) && fields[i+1] == "stream-json" {
			hasInput = true
			i++
			continue
		}
		if tok == "--output-format" && i+1 < len(fields) && fields[i+1] == "stream-json" {
			hasOutput = true
			i++
			continue
		}
	}
	return hasInput && hasOutput
}

// resolveStreamJSONCommand expands {{model}} and strips any one-shot prompt
// flags (-p/--print/--prompt with {{prompt}}) so the binary runs as a
// persistent stdin/stdout NDJSON session.
func resolveStreamJSONCommand(tpl, model string) (bin string, args []string, sig string, err error) {
	fields := splitCommandArgs(strings.TrimSpace(tpl))
	if len(fields) == 0 {
		return "", nil, "", errors.New("command_template 无效")
	}
	bin = fields[0]
	out := make([]string, 0, len(fields)-1)
	for i := 1; i < len(fields); i++ {
		tok := strings.ReplaceAll(fields[i], "{{model}}", model)
		if (tok == "-p" || tok == "--print" || tok == "--prompt") && i+1 < len(fields) && strings.Contains(fields[i+1], "{{prompt}}") {
			i++
			continue
		}
		if strings.Contains(tok, "{{prompt}}") {
			continue
		}
		out = append(out, tok)
	}
	return bin, out, bin + "\x00" + strings.Join(out, "\x00"), nil
}

type streamWorker struct {
	profileID string
	poolKey   string
	bin       string
	args      []string
	startedAt time.Time

	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	stderr *lockedBuffer
	doneCh chan struct{}

	turnMu    sync.Mutex
	closeOnce sync.Once
	closed    bool
}

func spawnStreamWorker(profileID, poolKey, bin string, args []string) (*streamWorker, error) {
	cmd := exec.Command(bin, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("创建 CLI stdin 管道失败: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("创建 CLI stdout 管道失败: %w", err)
	}
	stderr := &lockedBuffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("启动常驻 CLI 失败 (%s): %w", bin, err)
	}
	w := &streamWorker{
		profileID: profileID,
		poolKey:   poolKey,
		bin:       bin,
		args:      args,
		startedAt: time.Now(),
		cmd:       cmd,
		stdin:     stdin,
		stdout:    bufio.NewReaderSize(stdoutPipe, 128<<10),
		stderr:    stderr,
		doneCh:    make(chan struct{}),
	}
	go func() {
		_ = cmd.Wait()
		close(w.doneCh)
	}()
	return w, nil
}

func (w *streamWorker) dead() bool {
	select {
	case <-w.doneCh:
		return true
	default:
		return false
	}
}

func (w *streamWorker) Close() {
	w.closeOnce.Do(func() {
		w.closed = true
		_ = w.stdin.Close()
		select {
		case <-w.doneCh:
			return
		case <-time.After(250 * time.Millisecond):
		}
		if w.cmd.Process != nil {
			_ = w.cmd.Process.Kill()
		}
		select {
		case <-w.doneCh:
		case <-time.After(1 * time.Second):
		}
	})
}

type streamJSONUserInput struct {
	Event   string `json:"event"`
	Message struct {
		Content string `json:"content"`
	} `json:"message"`
}

type streamJSONResultPayload struct {
	Status           string          `json:"status"`
	Response         string          `json:"response"`
	Error            string          `json:"error"`
	StructuredOutput json.RawMessage `json:"structured_output"`
}

type streamJSONEvent struct {
	Event            string                   `json:"event"`
	Type             string                   `json:"type"`
	Result           *streamJSONResultPayload `json:"result"`
	Status           string                   `json:"status"`
	Response         string                   `json:"response"`
	Error            string                   `json:"error"`
	StructuredOutput json.RawMessage          `json:"structured_output"`
}

type streamTurnResult struct {
	text string
	err  error
}

func (w *streamWorker) Turn(ctx context.Context, prompt string, timeout time.Duration) (string, error) {
	w.turnMu.Lock()
	defer w.turnMu.Unlock()

	if w.dead() {
		return "", fmt.Errorf("常驻 CLI 进程已退出 (%s): %s", w.bin, w.stderr.String())
	}

	var runCtx context.Context
	var cancel context.CancelFunc
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
	} else {
		runCtx, cancel = context.WithCancel(ctx)
	}
	defer cancel()

	var req streamJSONUserInput
	req.Event = "user"
	req.Message.Content = prompt
	encoded, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	encoded = append(encoded, '\n')
	if _, err := w.stdin.Write(encoded); err != nil {
		w.Close()
		return "", fmt.Errorf("写入常驻 CLI 失败 (%s): %w", w.bin, err)
	}

	resCh := make(chan streamTurnResult, 1)
	go func() {
		for {
			line, rerr := w.stdout.ReadBytes('\n')
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 && trimmed[0] == '{' {
				var ev streamJSONEvent
				if jerr := json.Unmarshal(trimmed, &ev); jerr == nil {
					kind := strings.ToLower(strings.TrimSpace(firstNonEmptyString(ev.Event, ev.Type)))
					if kind == "result" {
						res := ev.Result
						if res == nil {
							res = &streamJSONResultPayload{
								Status:           ev.Status,
								Response:         ev.Response,
								Error:            ev.Error,
								StructuredOutput: ev.StructuredOutput,
							}
						}
						st := strings.ToUpper(strings.TrimSpace(res.Status))
						errMsg := strings.TrimSpace(res.Error)
						if st == "ERROR" || st == "FAILED" || st == "FAILURE" || st == "CANCELLED" || (errMsg != "" && strings.TrimSpace(res.Response) == "") {
							if errMsg == "" {
								errMsg = "CLI 返回失败状态: " + st
							}
							resCh <- streamTurnResult{err: fmt.Errorf("CLI 模型执行失败 (%s): %s", w.bin, errMsg)}
							return
						}
						out := strings.TrimSpace(res.Response)
						if out == "" && len(res.StructuredOutput) > 0 && string(bytes.TrimSpace(res.StructuredOutput)) != "null" {
							out = string(bytes.TrimSpace(res.StructuredOutput))
						}
						if out == "" {
							resCh <- streamTurnResult{err: errors.New("CLI 模型返回空输出")}
							return
						}
						resCh <- streamTurnResult{text: out}
						return
					}
				}
			}
			if rerr != nil {
				msg := w.stderr.String()
				if msg == "" {
					msg = rerr.Error()
				}
				resCh <- streamTurnResult{err: fmt.Errorf("CLI 流式输出异常终止 (%s): %s", w.bin, msg)}
				return
			}
		}
	}()

	select {
	case res := <-resCh:
		if res.err != nil {
			w.Close()
		}
		return res.text, res.err
	case <-runCtx.Done():
		w.Close()
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		detail := w.stderr.String()
		if detail != "" {
			return "", fmt.Errorf("CLI 模型响应超时 (%s): %s", w.bin, detail)
		}
		return "", fmt.Errorf("CLI 模型响应超时 (%s, %s)", w.bin, timeout)
	}
}

type cliStreamPool struct {
	mu      sync.Mutex
	standby map[string]*streamWorker // poolKey -> standby worker
	warming map[string]bool
	closed  bool
}

var defaultCLIStreamPool = &cliStreamPool{
	standby: make(map[string]*streamWorker),
	warming: make(map[string]bool),
}

func (p *cliStreamPool) poolKey(profileID, cmdSig string) string {
	return strings.TrimSpace(profileID) + "\x00" + cmdSig
}

func (p *cliStreamPool) Checkout(profileID, bin string, args []string, cmdSig string) (*streamWorker, bool, error) {
	key := p.poolKey(profileID, cmdSig)
	p.mu.Lock()
	var w *streamWorker
	if cand, ok := p.standby[key]; ok {
		delete(p.standby, key)
		if !cand.dead() && time.Since(cand.startedAt) < cliStreamStandbyMaxAge {
			w = cand
		} else {
			go cand.Close()
		}
	}
	isClosed := p.closed
	p.mu.Unlock()

	if w != nil {
		if !isClosed {
			go p.ensureStandby(profileID, bin, args, cmdSig)
		}
		return w, true, nil
	}

	fresh, err := spawnStreamWorker(profileID, key, bin, args)
	if err != nil {
		return nil, false, err
	}
	if !isClosed {
		go p.ensureStandby(profileID, bin, args, cmdSig)
	}
	return fresh, false, nil
}

func (p *cliStreamPool) ensureStandby(profileID, bin string, args []string, cmdSig string) {
	key := p.poolKey(profileID, cmdSig)
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	if existing, ok := p.standby[key]; ok && !existing.dead() && time.Since(existing.startedAt) < cliStreamStandbyMaxAge {
		p.mu.Unlock()
		return
	}
	if p.warming[key] {
		p.mu.Unlock()
		return
	}
	// Close any stale standby for the same profileID under an old command signature.
	prefix := strings.TrimSpace(profileID) + "\x00"
	for k, old := range p.standby {
		if strings.HasPrefix(k, prefix) && k != key {
			delete(p.standby, k)
			go old.Close()
		}
	}
	p.warming[key] = true
	p.mu.Unlock()

	w, err := spawnStreamWorker(profileID, key, bin, args)

	p.mu.Lock()
	delete(p.warming, key)
	if err != nil {
		p.mu.Unlock()
		log.Printf("[llm/cli_stream] pre-warm failed profile=%s bin=%s: %v", profileID, bin, err)
		return
	}
	if p.closed {
		p.mu.Unlock()
		w.Close()
		return
	}
	if prev, ok := p.standby[key]; ok && prev != nil {
		go prev.Close()
	}
	p.standby[key] = w
	p.mu.Unlock()
	log.Printf("[llm/cli_stream] pre-warmed standby worker profile=%s bin=%s pid=%d", profileID, bin, w.cmd.Process.Pid)
}

func (p *cliStreamPool) InvalidateProfile(profileID string) {
	prefix := strings.TrimSpace(profileID) + "\x00"
	if prefix == "\x00" {
		return
	}
	p.mu.Lock()
	var toClose []*streamWorker
	for k, w := range p.standby {
		if strings.HasPrefix(k, prefix) {
			delete(p.standby, k)
			toClose = append(toClose, w)
		}
	}
	p.mu.Unlock()
	for _, w := range toClose {
		w.Close()
	}
}

func (p *cliStreamPool) CloseAll() {
	p.mu.Lock()
	var toClose []*streamWorker
	for k, w := range p.standby {
		delete(p.standby, k)
		toClose = append(toClose, w)
	}
	p.mu.Unlock()
	for _, w := range toClose {
		w.Close()
	}
}

// WarmCLIProfile asynchronously starts a standby stream-json worker if the
// profile is an enabled cli_command configured with stream-json I/O.
func WarmCLIProfile(profile domain.LLMProfile) {
	if !profile.Enabled || !strings.EqualFold(strings.TrimSpace(profile.Driver), "cli_command") {
		return
	}
	if !isStreamJSONCLITemplate(profile.CommandTemplate) {
		return
	}
	bin, args, sig, err := resolveStreamJSONCommand(profile.CommandTemplate, strings.TrimSpace(profile.Model))
	if err != nil {
		return
	}
	go defaultCLIStreamPool.ensureStandby(profile.ID, bin, args, sig)
}

// InvalidateCLIStreamProfile terminates any standby worker cached for profileID.
func InvalidateCLIStreamProfile(profileID string) {
	defaultCLIStreamPool.InvalidateProfile(profileID)
}

// CloseCLIStreamPools shuts down all standby persistent CLI workers.
func CloseCLIStreamPools() {
	defaultCLIStreamPool.CloseAll()
}

// --- Multi-Round Conversation Session Binding (Zero Cold-Start Across Tool Rounds) ---

type cliSessionCtxKey struct{}

type cliSessionState struct {
	mu       sync.Mutex
	worker   *streamWorker
	poolKey  string
	sentMsgs int
}

// WithCLISession attaches a conversation-scoped persistent CLI worker slot to
// ctx so multi-round Tool Calling reuses the same live stream-json process and
// sends only incremental tool results on rounds 2+. Call the returned cleanup
// function when the conversation finishes to close the session worker.
func WithCLISession(parent context.Context) (context.Context, func()) {
	st := &cliSessionState{}
	ctx := context.WithValue(parent, cliSessionCtxKey{}, st)
	cleanup := func() {
		st.mu.Lock()
		w := st.worker
		st.worker = nil
		st.poolKey = ""
		st.sentMsgs = 0
		st.mu.Unlock()
		if w != nil {
			w.Close()
		}
	}
	return ctx, cleanup
}

func getCLISession(ctx context.Context) *cliSessionState {
	if ctx == nil {
		return nil
	}
	st, _ := ctx.Value(cliSessionCtxKey{}).(*cliSessionState)
	return st
}

// buildCLIToolDeltaPrompt formats only the new messages added since the
// previous round (assistant tool_calls + tool results) for incremental turns
// inside an already-warm persistent CLI session.
func buildCLIToolDeltaPrompt(delta []components.ChatMessage) string {
	var b strings.Builder
	b.WriteString("# 本轮工具执行结果\n")
	for _, m := range delta {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		switch role {
		case "tool":
			name := strings.TrimSpace(m.ToolName)
			if name == "" {
				name = "unknown_tool"
			}
			b.WriteString(fmt.Sprintf("[TOOL_RESULT name=%s call_id=%s]\n", name, strings.TrimSpace(m.ToolCallID)))
			b.WriteString(strings.TrimSpace(m.Content))
			b.WriteString("\n\n")
		case "user":
			b.WriteString("[USER]\n")
			b.WriteString(strings.TrimSpace(m.Content))
			b.WriteString("\n\n")
		}
	}
	b.WriteString("请根据以上最新工具结果输出下一步的单个 JSON 对象（如需继续调工具输出 {\"tool_calls\":[...]}；若信息已足够输出 {\"content\":\"...\"}）：")
	return b.String()
}
