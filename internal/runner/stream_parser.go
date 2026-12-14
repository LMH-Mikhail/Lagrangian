package runner

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

type ParsedStreamEvent struct {
	Kind      string
	Title     string
	Body      string
	SessionID string
	Meta      map[string]string
	IsFinal   bool // true when Body represents an assistant-facing message/result
}

// ParseStreamLine attempts to decode a single JSONL line emitted by Codex
// (`codex exec --json`), Claude Code (`--output-format stream-json`), or
// compatible CLIs. Returns (ev, true) for recognized JSON events and (_, false)
// for plain text or noise lines.
func ParseStreamLine(line string) (ParsedStreamEvent, bool) {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return ParsedStreamEvent{}, false
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(trimmed), &raw); err != nil {
		return ParsedStreamEvent{}, false
	}
	typ, _ := raw["type"].(string)
	if typ == "" {
		return ParsedStreamEvent{}, false
	}

	// 1. Codex JSONL schema (thread.started, turn.*, item.*, error)
	switch typ {
	case "thread.started":
		if tid := strField(raw, "thread_id"); tid != "" {
			return ParsedStreamEvent{
				Kind:      "session",
				Title:     "会话已建立",
				Body:      tid,
				SessionID: tid,
				Meta:      map[string]string{"session_id": tid},
			}, true
		}
		return ParsedStreamEvent{}, false

	case "item.completed", "item.started":
		item, _ := raw["item"].(map[string]any)
		if item == nil {
			return ParsedStreamEvent{}, false
		}
		itype := strField(item, "type")
		switch itype {
		case "command_execution":
			cmdStr := strField(item, "command")
			status := strField(item, "status")
			if typ == "item.started" {
				return ParsedStreamEvent{
					Kind:  "command",
					Title: clipRunes(cmdStr, 140),
					Body:  "正在执行命令…",
					Meta:  map[string]string{"status": "running", "command": clipRunes(cmdStr, 300)},
				}, true
			}
			out := strField(item, "aggregated_output")
			exitCode := ""
			if v, ok := item["exit_code"]; ok && v != nil {
				exitCode = fmt.Sprintf("%v", v)
			}
			meta := map[string]string{"status": status, "command": clipRunes(cmdStr, 300)}
			if exitCode != "" {
				meta["exit_code"] = exitCode
			}
			return ParsedStreamEvent{
				Kind:  "command",
				Title: clipRunes(cmdStr, 140),
				Body:  clipRunes(strings.TrimSpace(out), 1800),
				Meta:  meta,
			}, true

		case "file_change":
			if typ == "item.started" {
				return ParsedStreamEvent{}, false
			}
			var paths []string
			if changes, ok := item["changes"].([]any); ok {
				for _, ch := range changes {
					if m, ok := ch.(map[string]any); ok {
						p := strField(m, "path")
						k := strField(m, "kind")
						if p != "" {
							if k != "" {
								paths = append(paths, fmt.Sprintf("[%s] %s", k, p))
							} else {
								paths = append(paths, p)
							}
						}
					}
				}
			}
			body := strings.Join(paths, "\n")
			if body == "" {
				body = strField(item, "text")
			}
			return ParsedStreamEvent{
				Kind:  "file_change",
				Title: fmt.Sprintf("文件变更（%d 项）", maxInt(len(paths), 1)),
				Body:  clipRunes(body, 1200),
			}, true

		case "reasoning":
			if typ == "item.started" {
				return ParsedStreamEvent{}, false
			}
			txt := strings.TrimSpace(strField(item, "text"))
			if txt == "" {
				return ParsedStreamEvent{}, false
			}
			return ParsedStreamEvent{
				Kind:  "thinking",
				Title: "推理过程",
				Body:  clipRunes(txt, 1000),
			}, true

		case "agent_message":
			if typ == "item.started" {
				return ParsedStreamEvent{}, false
			}
			txt := strings.TrimSpace(strField(item, "text"))
			if txt == "" {
				return ParsedStreamEvent{}, false
			}
			return ParsedStreamEvent{
				Kind:    "message",
				Title:   "Agent 输出",
				Body:    txt,
				IsFinal: true,
			}, true

		case "mcp_tool_call", "tool_call":
			name := strField(item, "tool")
			if name == "" {
				name = strField(item, "name")
			}
			if typ == "item.started" && name != "" {
				return ParsedStreamEvent{
					Kind:  "command",
					Title: "工具调用: " + name,
					Body:  clipRunes(strField(item, "server"), 200),
				}, true
			}
			return ParsedStreamEvent{}, false
		}

	case "turn.failed", "error":
		msg := strField(raw, "message")
		if errObj, ok := raw["error"].(map[string]any); ok && msg == "" {
			msg = strField(errObj, "message")
		}
		if msg == "" {
			msg = trimmed
		}
		return ParsedStreamEvent{
			Kind:  "error",
			Title: "执行报错",
			Body:  clipRunes(msg, 1000),
		}, true

	// 2. Claude Code / Antigravity stream-json schema
	case "system":
		if sid := strField(raw, "session_id"); sid != "" {
			return ParsedStreamEvent{
				Kind:      "session",
				Title:     "会话已建立",
				Body:      sid,
				SessionID: sid,
				Meta:      map[string]string{"session_id": sid},
			}, true
		}

	case "assistant":
		sid := strField(raw, "session_id")
		msgObj, _ := raw["message"].(map[string]any)
		if msgObj != nil {
			if contents, ok := msgObj["content"].([]any); ok {
				var texts []string
				var toolNames []string
				for _, c := range contents {
					cm, ok := c.(map[string]any)
					if !ok {
						continue
					}
					ct := strField(cm, "type")
					switch ct {
					case "text":
						if t := strings.TrimSpace(strField(cm, "text")); t != "" {
							texts = append(texts, t)
						}
					case "tool_use":
						if n := strField(cm, "name"); n != "" {
							toolNames = append(toolNames, n)
						}
					}
				}
				if len(texts) > 0 {
					return ParsedStreamEvent{
						Kind:      "message",
						Title:     "Agent 输出",
						Body:      strings.Join(texts, "\n"),
						SessionID: sid,
						IsFinal:   true,
					}, true
				}
				if len(toolNames) > 0 {
					return ParsedStreamEvent{
						Kind:      "command",
						Title:     "工具调用: " + strings.Join(toolNames, ", "),
						SessionID: sid,
					}, true
				}
			}
		}

	case "result":
		sid := strField(raw, "session_id")
		resText := strings.TrimSpace(strField(raw, "result"))
		isErr, _ := raw["is_error"].(bool)
		if isErr {
			return ParsedStreamEvent{
				Kind:      "error",
				Title:     "执行失败",
				Body:      clipRunes(resText, 1200),
				SessionID: sid,
			}, true
		}
		if resText != "" {
			return ParsedStreamEvent{
				Kind:      "message",
				Title:     "执行结果",
				Body:      resText,
				SessionID: sid,
				IsFinal:   true,
			}, true
		}
		if sid != "" {
			return ParsedStreamEvent{
				Kind:      "session",
				Title:     "会话已记录",
				Body:      sid,
				SessionID: sid,
			}, true
		}
	}

	return ParsedStreamEvent{}, false
}

// StreamCollector consumes streaming stdout bytes, parses JSONL events in real
// time, captures native CLI session IDs, and extracts clean assistant output.
type StreamCollector struct {
	mu           sync.Mutex
	runID        string
	stage        string
	lineBuf      strings.Builder
	sawJSON      bool
	sessionID    string
	finalTexts   []string
	liveLines    []string
	onSessionID  func(string)
	onEvent      func(domain.AutoRunEvent)
	lastEventAt  time.Time
	eventCounter int
}

func NewStreamCollector(runID, stage string, onSessionID func(string), onEvent func(domain.AutoRunEvent)) *StreamCollector {
	return &StreamCollector{
		runID:       runID,
		stage:       stage,
		onSessionID: onSessionID,
		onEvent:     onEvent,
	}
}

func (c *StreamCollector) WriteChunk(p []byte) {
	c.mu.Lock()
	c.lineBuf.Write(p)
	bufStr := c.lineBuf.String()
	lastNL := strings.LastIndexByte(bufStr, '\n')
	if lastNL < 0 {
		c.mu.Unlock()
		return
	}
	complete := bufStr[:lastNL]
	rest := bufStr[lastNL+1:]
	c.lineBuf.Reset()
	c.lineBuf.WriteString(rest)
	c.mu.Unlock()

	for _, line := range strings.Split(complete, "\n") {
		c.processLine(line)
	}
}

func (c *StreamCollector) Flush() {
	c.mu.Lock()
	rem := c.lineBuf.String()
	c.lineBuf.Reset()
	c.mu.Unlock()
	if strings.TrimSpace(rem) != "" {
		c.processLine(rem)
	}
}

func (c *StreamCollector) processLine(line string) {
	ev, ok := ParseStreamLine(line)
	if !ok {
		return
	}
	var notifySession string
	var emitEv *domain.AutoRunEvent

	c.mu.Lock()
	c.sawJSON = true
	if ev.SessionID != "" && c.sessionID == "" {
		c.sessionID = ev.SessionID
		notifySession = ev.SessionID
	}
	if ev.IsFinal && strings.TrimSpace(ev.Body) != "" {
		c.finalTexts = append(c.finalTexts, strings.TrimSpace(ev.Body))
	}
	switch ev.Kind {
	case "command":
		c.liveLines = append(c.liveLines, "$ "+ev.Title)
	case "file_change":
		c.liveLines = append(c.liveLines, "[file] "+ev.Title)
	case "message":
		c.liveLines = append(c.liveLines, ev.Body)
	case "error":
		c.liveLines = append(c.liveLines, "[error] "+ev.Body)
	}
	if len(c.liveLines) > 120 {
		c.liveLines = c.liveLines[len(c.liveLines)-120:]
	}
	if c.onEvent != nil && c.eventCounter < 300 {
		c.eventCounter++
		emitEv = &domain.AutoRunEvent{
			RunID:     c.runID,
			Stage:     c.stage,
			Kind:      ev.Kind,
			Title:     ev.Title,
			Body:      clipRunes(ev.Body, 2000),
			Meta:      ev.Meta,
			CreatedAt: time.Now().UTC(),
		}
	}
	c.lastEventAt = time.Now()
	c.mu.Unlock()

	if notifySession != "" && c.onSessionID != nil {
		c.onSessionID(notifySession)
	}
	if emitEv != nil && c.onEvent != nil {
		c.onEvent(*emitEv)
	}
}

func (c *StreamCollector) SessionID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionID
}

func (c *StreamCollector) SawJSON() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sawJSON
}

func (c *StreamCollector) FinalText() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.TrimSpace(strings.Join(c.finalTexts, "\n\n"))
}

func (c *StreamCollector) LiveText() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.TrimSpace(strings.Join(c.liveLines, "\n"))
}

// InjectJSONStreamFlag enables structured JSONL streaming for Codex CLI runs
// automatically so existing templates gain live event streams and session IDs
// without manual template edits.
func InjectJSONStreamFlag(runner domain.AgentRunner, binName string, args []string) []string {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(binName)))
	isCodex := runner.Driver == "codex_cli" || strings.HasPrefix(base, "codex")
	if !isCodex || len(args) == 0 || args[0] != "exec" {
		return args
	}
	for _, a := range args {
		if a == "--json" || a == "--experimental-json" || a == "-o" || a == "--output-last-message" {
			return args
		}
	}
	insertAt := 1
	if len(args) > 1 && args[1] == "resume" {
		insertAt = 2
	}
	out := make([]string, 0, len(args)+1)
	out = append(out, args[:insertAt]...)
	out = append(out, "--json")
	out = append(out, args[insertAt:]...)
	return out
}

// BuildNativeResumeArgs rewrites a CLI invocation to resume a previously
// captured native session ID (Codex `exec resume <id>` or Claude `--resume <id>`).
func BuildNativeResumeArgs(runner domain.AgentRunner, binName string, baseArgs []string, sessionID, prompt string) ([]string, bool) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return nil, false
	}
	base := strings.ToLower(filepath.Base(strings.TrimSpace(binName)))

	// Codex CLI (`codex` or custom `codex-*` wrapper commands)
	if (runner.Driver == "codex_cli" || strings.HasPrefix(base, "codex")) && len(baseArgs) > 0 && baseArgs[0] == "exec" {
		out := []string{"exec", "resume", "--json", "--skip-git-repo-check"}
		hasDangerBypass := false
		for i := 1; i < len(baseArgs); i++ {
			a := baseArgs[i]
			switch {
			case a == "resume" || a == "--json" || a == "--skip-git-repo-check":
				continue
			case a == "-C" || a == "--cd":
				i++ // skip workdir value; cmd.Dir sets cwd
				continue
			case strings.HasPrefix(a, "-C=") || strings.HasPrefix(a, "--cd="):
				continue
			case a == "--sandbox" || a == "-s":
				if i+1 < len(baseArgs) {
					val := baseArgs[i+1]
					i++
					if val == "danger-full-access" {
						hasDangerBypass = true
					}
				}
				continue
			case strings.HasPrefix(a, "--sandbox="):
				if strings.HasSuffix(a, "danger-full-access") {
					hasDangerBypass = true
				}
				continue
			case a == "-c" || a == "--config" || a == "-m" || a == "--model":
				out = append(out, a)
				if i+1 < len(baseArgs) {
					out = append(out, baseArgs[i+1])
					i++
				}
				continue
			case strings.HasPrefix(a, "-c=") || strings.HasPrefix(a, "--config=") || strings.HasPrefix(a, "-m=") || strings.HasPrefix(a, "--model="):
				out = append(out, a)
				continue
			case a == "--dangerously-bypass-approvals-and-sandbox":
				hasDangerBypass = true
				continue
			case a == "--full-auto":
				out = append(out, a)
				continue
			default:
				// Skip original positional prompt argument
				if !strings.HasPrefix(a, "-") {
					continue
				}
			}
		}
		if hasDangerBypass {
			out = append(out, "--dangerously-bypass-approvals-and-sandbox")
		}
		out = append(out, sid, prompt)
		return out, true
	}

	// Claude Code CLI
	if runner.Driver == "claude_code" || base == "claude" {
		for _, a := range baseArgs {
			if a == "--resume" || a == "-r" {
				return baseArgs, true
			}
		}
		out := make([]string, 0, len(baseArgs)+2)
		out = append(out, "--resume", sid)
		out = append(out, baseArgs...)
		return out, true
	}

	return nil, false
}

func strField(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func clipRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
