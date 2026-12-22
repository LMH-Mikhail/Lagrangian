// Package codex 实现面向 OpenAI Codex 本地 rollout 日志与历史文件的 L2 components.AgentSource 适配器。
//
// 核心解析与过滤策略：
//   - 递归扫描 <baseDir>/sessions 下的 rollout JSONL 文件，按 session_id 合并跨分片（最多 4 段/240 条消息），
//     并在无 rollout 文件时回退解析 history.jsonl；
//   - 通过只读 state_*.sqlite（threads.source / thread_source）与 session_meta.source 双重识别并跳过 subagent / guardian_review 噪声线程；
//   - 过滤 Codex 注入的系统引导前缀（AGENTS.md、<environment_context>、<INSTRUCTIONS> 等）及 phase=commentary 过程性旁白，
//     同时对连续重复的 event_msg + response_item 去重，仅保留真实的用户诉求与最终响应。
package codex

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/components/agentsource"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	_ "modernc.org/sqlite"
)

type Source struct {
	id            string
	name          string
	baseDir       string
	redactSecrets bool
}

func init() {
	agentsource.RegisterDriver(agentsource.DriverSpec{
		Driver:      "codex",
		DisplayName: "Codex",
		Scan:        ScanThreads,
	})
}

func New(id, name, baseDir string, redactSecrets bool) *Source {
	if strings.TrimSpace(id) == "" {
		id = "agent_source:codex"
	}
	if strings.TrimSpace(name) == "" {
		name = "Codex 对话源"
	}
	dir := agentsource.ExpandPath(baseDir)
	if dir == "" {
		dir = agentsource.DefaultCodexDir()
	}
	return &Source{
		id:            id,
		name:          name,
		baseDir:       dir,
		redactSecrets: redactSecrets,
	}
}

func (s *Source) ID() string             { return s.id }
func (s *Source) Kind() components.Kind  { return components.KindAgentSource }
func (s *Source) Driver() string         { return "codex" }
func (s *Source) Name() string           { return s.name }
func (s *Source) BaseDir() string        { return s.baseDir }

func (s *Source) Health(_ context.Context) components.Status {
	now := time.Now().UTC()
	if s.baseDir == "" {
		return components.Status{
			ID:        s.id,
			Kind:      components.KindAgentSource,
			Driver:    "codex",
			Name:      s.name,
			Enabled:   true,
			State:     components.HealthDegraded,
			Detail:    "未配置 Codex 目录路径",
			CheckedAt: now,
		}
	}
	if _, err := os.Stat(s.baseDir); err != nil {
		return components.Status{
			ID:        s.id,
			Kind:      components.KindAgentSource,
			Driver:    "codex",
			Name:      s.name,
			Enabled:   true,
			State:     components.HealthDegraded,
			Detail:    fmt.Sprintf("目录不可访问: %s", s.baseDir),
			CheckedAt: now,
		}
	}
	return components.Status{
		ID:        s.id,
		Kind:      components.KindAgentSource,
		Driver:    "codex",
		Name:      s.name,
		Enabled:   true,
		State:     components.HealthReady,
		Detail:    s.baseDir,
		CheckedAt: now,
	}
}

func (s *Source) ListThreads(ctx context.Context) ([]components.AgentThreadMeta, error) {
	threads, err := ScanThreads(ctx, agentsource.ScanOptions{
		BaseDir:       s.baseDir,
		MaxThreads:    80,
		RedactSecrets: s.redactSecrets,
	})
	if err != nil {
		return nil, err
	}
	out := make([]components.AgentThreadMeta, 0, len(threads))
	for _, t := range threads {
		out = append(out, components.AgentThreadMeta{
			ID:        t.ExternalID,
			Source:    t.Source,
			Title:     t.Title,
			Workspace: t.Workspace,
			UpdatedAt: t.UpdatedAt,
		})
	}
	return out, nil
}

// ScanThreads 遍历 <baseDir>/sessions（若不存在则直接扫描 baseDir）下的 Codex rollout JSONL 文件，
// 按文件修改时间倒序扫描、合并同一会话的多个滚动分片，并输出可选脱敏后的会话元数据与结构化证据。
func ScanThreads(ctx context.Context, opts agentsource.ScanOptions) ([]domain.PushedAgentThread, error) {
	baseDir := agentsource.ExpandPath(opts.BaseDir)
	if baseDir == "" {
		baseDir = agentsource.DefaultCodexDir()
	}
	if baseDir == "" {
		return []domain.PushedAgentThread{}, nil
	}
	if _, err := os.Stat(baseDir); err != nil {
		return nil, fmt.Errorf("codex dir %s: %w", baseDir, err)
	}

	sessionsDir := filepath.Join(baseDir, "sessions")
	searchRoot := sessionsDir
	if _, err := os.Stat(sessionsDir); err != nil {
		searchRoot = baseDir
	}

	type fileEntry struct {
		path    string
		modTime time.Time
	}
	var candidates []fileEntry
	_ = filepath.WalkDir(searchRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		name := strings.ToLower(d.Name())
		if !strings.HasSuffix(name, ".jsonl") || name == "history.jsonl" {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return nil
		}
		candidates = append(candidates, fileEntry{path: path, modTime: info.ModTime().UTC()})
		return nil
	})

	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].modTime.After(candidates[j].modTime)
	})
	maxThreads := opts.EffectiveMaxThreads()
	metaIndex := loadCodexMetaIndex(baseDir)

	const (
		maxSegmentsPerThread = 4
		maxMessagesPerThread = 240
	)
	mergedByID := map[string]*domain.PushedAgentThread{}
	segCountByID := map[string]int{}
	orderIDs := make([]string, 0, min(len(candidates), maxThreads))

	for _, c := range candidates {
		if ctx.Err() != nil {
			break
		}
		hintID := extractRolloutThreadID(c.path)
		if hintID != "" {
			if metaIndex[hintID].isSubagent {
				continue
			}
			if existing, ok := mergedByID[hintID]; ok {
				if segCountByID[hintID] >= maxSegmentsPerThread || len(existing.Messages) >= maxMessagesPerThread {
					continue
				}
			} else if len(mergedByID) >= maxThreads {
				continue
			}
		}
		t, ok := parseRolloutFile(c.path, c.modTime, opts.RedactSecrets, metaIndex)
		if !ok {
			continue
		}
		if existing, exists := mergedByID[t.ExternalID]; exists {
			if segCountByID[t.ExternalID] >= maxSegmentsPerThread {
				continue
			}
			mergeOlderCodexSegment(existing, t, maxMessagesPerThread)
			segCountByID[t.ExternalID]++
			continue
		}
		if len(mergedByID) >= maxThreads {
			continue
		}
		if len(t.Messages) > maxMessagesPerThread {
			t.Messages = resequenceMessages(t.Messages[len(t.Messages)-maxMessagesPerThread:])
			t.MessageCount = len(t.Messages)
		}
		cp := t
		mergedByID[t.ExternalID] = &cp
		segCountByID[t.ExternalID] = 1
		orderIDs = append(orderIDs, t.ExternalID)
	}

	threads := make([]domain.PushedAgentThread, 0, len(orderIDs))
	for _, id := range orderIDs {
		if th := mergedByID[id]; th != nil {
			threads = append(threads, *th)
		}
	}

	// 回退策略：若 sessions 下未找到任何 rollout 文件，尝试从扁平的 history.jsonl 恢复历史会话。
	if len(threads) == 0 {
		historyPath := filepath.Join(baseDir, "history.jsonl")
		if _, err := os.Stat(historyPath); err == nil {
			threads = append(threads, parseHistoryFile(historyPath, maxThreads, opts.RedactSecrets, metaIndex)...)
		}
	}

	sort.Slice(threads, func(i, j int) bool {
		return threads[i].UpdatedAt.After(threads[j].UpdatedAt)
	})
	return threads, nil
}

func parseRolloutFile(path string, fallbackMod time.Time, redact bool, metaIndex map[string]codexThreadMeta) (domain.PushedAgentThread, bool) {
	f, err := os.Open(path)
	if err != nil {
		return domain.PushedAgentThread{}, false
	}
	defer f.Close()

	var (
		externalID    = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
		workspace     string
		firstUserMsg  string
		lastUserMsg   string
		lastAssistMsg string
		startedAt     time.Time
		updatedAt     time.Time
		pendingTools  []string
		messages      []domain.PushedAgentMessage
		evidence      []domain.PushedEvidenceItem
		isSubagent    bool
	)

	appendMsg := func(role, rawText string, occ time.Time) {
		text := strings.TrimSpace(rawText)
		if text == "" {
			return
		}
		if redact {
			text = agentsource.Redact(text)
		}
		// 去重：Codex 同一轮常连续写出内容一致的 event_msg 与 response_item，合并相邻重复项并补挂待归属工具摘要。
		if n := len(messages); n > 0 && messages[n-1].Role == role && messages[n-1].Content == text {
			if role == "assistant" && len(pendingTools) > 0 && messages[n-1].ToolSummary == "" {
				messages[n-1].ToolSummary = strings.Join(dedupTools(pendingTools), ", ")
				pendingTools = nil
			}
			return
		}
		toolSummary := ""
		if role == "assistant" && len(pendingTools) > 0 {
			toolSummary = strings.Join(dedupTools(pendingTools), ", ")
			pendingTools = nil
		}
		messages = append(messages, domain.PushedAgentMessage{
			Seq:         len(messages) + 1,
			Role:        role,
			Content:     text,
			ToolSummary: toolSummary,
			OccurredAt:  nonZeroTime(occ, fallbackMod),
		})
	}

	agentsource.ReadLinesBounded(f, 8*1024*1024, func(line string) {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			return
		}

		ts := parseAnyTime(rec["timestamp"])
		if !ts.IsZero() {
			if startedAt.IsZero() || ts.Before(startedAt) {
				startedAt = ts
			}
			if ts.After(updatedAt) {
				updatedAt = ts
			}
		}

		recType := strVal(rec["type"])
		payload, _ := rec["payload"].(map[string]any)

		switch recType {
		case "session_meta":
			if payload != nil {
				if isCodexSubagentPayloadSource(payload["source"]) {
					isSubagent = true
					return
				}
				if id := strVal(payload["id"]); id != "" {
					externalID = id
					if metaIndex[externalID].isSubagent {
						isSubagent = true
						return
					}
				}
				if cwd := strVal(payload["cwd"]); cwd != "" {
					workspace = cwd
				}
				if pts := parseAnyTime(payload["timestamp"]); !pts.IsZero() {
					if startedAt.IsZero() || pts.Before(startedAt) {
						startedAt = pts
					}
				}
			}
		case "event_msg":
			if payload != nil {
				ptype := strVal(payload["type"])
				msg := strVal(payload["message"])
				if msg == "" {
					msg = strVal(payload["text"])
				}
				if ptype == "user_message" && msg != "" {
					if !isCodexSystemPreamble(msg) {
						if firstUserMsg == "" {
							firstUserMsg = msg
						}
						lastUserMsg = msg
						appendMsg("user", msg, ts)
						if len(evidence) < 8 {
							evidence = append(evidence, domain.PushedEvidenceItem{
								Kind:       "summary",
								Title:      "用户诉求",
								Snippet:    agentsource.SanitizeSnippet(msg, 240, redact),
								OccurredAt: nonZeroTime(ts, fallbackMod),
							})
						}
					}
				} else if (ptype == "agent_message" || ptype == "assistant_message") && msg != "" {
					if strings.EqualFold(strVal(payload["phase"]), "commentary") {
						return
					}
					lastAssistMsg = msg
					appendMsg("assistant", msg, ts)
				} else if ptype == "task_complete" {
					if lam := strVal(payload["last_agent_message"]); lam != "" {
						lastAssistMsg = lam
						appendMsg("assistant", lam, ts)
					}
				}
			}
		case "response_item":
			if payload != nil {
				itemType := strVal(payload["type"])
				role := strVal(payload["role"])
				if itemType == "function_call" || itemType == "custom_tool_call" {
					toolName := strVal(payload["name"])
					argsText := strVal(payload["arguments"])
					if argsText == "" {
						argsText = strVal(payload["input"])
					}
					if toolName != "" {
						pendingTools = append(pendingTools, toolName)
					}
					if toolName != "" && len(evidence) < 8 {
						kind := "command"
						if strings.Contains(strings.ToLower(toolName), "patch") || strings.Contains(strings.ToLower(toolName), "write") || strings.Contains(strings.ToLower(toolName), "edit") {
							kind = "file_change"
						}
						evidence = append(evidence, domain.PushedEvidenceItem{
							Kind:       kind,
							Title:      "工具调用: " + toolName,
							Snippet:    agentsource.SanitizeSnippet(argsText, 220, redact),
							OccurredAt: nonZeroTime(ts, fallbackMod),
						})
					}
					return
				}
				text := extractContentText(payload["content"])
				if text == "" {
					text = strVal(payload["text"])
				}
				if role == "user" && text != "" {
					if isCodexSystemPreamble(text) {
						return
					}
					if firstUserMsg == "" {
						firstUserMsg = text
					}
					lastUserMsg = text
					appendMsg("user", text, ts)
				} else if role == "assistant" && text != "" {
					if strings.EqualFold(strVal(payload["phase"]), "commentary") {
						return
					}
					lastAssistMsg = text
					appendMsg("assistant", text, ts)
				}
			}
		default:
			// 兼容简化版通用 JSONL 格式（顶层直接含 role/content/cwd/session_id 字段）。
			if cwd := strVal(rec["cwd"]); cwd != "" && workspace == "" {
				workspace = cwd
			}
			if sid := strVal(rec["session_id"]); sid != "" {
				externalID = sid
			}
			role := strings.ToLower(strVal(rec["role"]))
			content := extractContentText(rec["content"])
			if content == "" {
				content = strVal(rec["message"])
			}
			if role == "user" && content != "" {
				if !isCodexSystemPreamble(content) {
					if firstUserMsg == "" {
						firstUserMsg = content
					}
					lastUserMsg = content
					appendMsg("user", content, ts)
				}
			} else if (role == "assistant" || role == "agent") && content != "" {
				lastAssistMsg = content
				appendMsg("assistant", content, ts)
			}
		}
	})

	if isSubagent || metaIndex[externalID].isSubagent {
		return domain.PushedAgentThread{}, false
	}
	if len(messages) == 0 && firstUserMsg == "" && lastAssistMsg == "" && workspace == "" {
		return domain.PushedAgentThread{}, false
	}
	if startedAt.IsZero() {
		startedAt = fallbackMod
	}
	if updatedAt.IsZero() {
		updatedAt = fallbackMod
	}

	titleRaw := strings.TrimSpace(metaIndex[externalID].title)
	if titleRaw == "" {
		titleRaw = agentsource.FirstLine(firstUserMsg)
	}
	if titleRaw == "" {
		titleRaw = "Codex 会话 " + externalID
	}
	title := agentsource.SanitizeSnippet(titleRaw, 100, redact)

	var summaryParts []string
	if firstUserMsg != "" {
		summaryParts = append(summaryParts, "诉求: "+agentsource.SanitizeSnippet(firstUserMsg, 180, redact))
	}
	if lastAssistMsg != "" {
		summaryParts = append(summaryParts, "结论: "+agentsource.SanitizeSnippet(lastAssistMsg, 180, redact))
	} else if lastUserMsg != "" && lastUserMsg != firstUserMsg {
		summaryParts = append(summaryParts, "最新跟进: "+agentsource.SanitizeSnippet(lastUserMsg, 180, redact))
	}
	summary := strings.Join(summaryParts, "\n")

	if lastAssistMsg != "" && len(evidence) < 8 {
		evidence = append(evidence, domain.PushedEvidenceItem{
			Kind:       "decision",
			Title:      "最新响应摘要",
			Snippet:    agentsource.SanitizeSnippet(lastAssistMsg, 260, redact),
			OccurredAt: updatedAt,
		})
	}
	if len(evidence) == 0 && summary != "" {
		evidence = append(evidence, domain.PushedEvidenceItem{
			Kind:       "summary",
			Title:      "会话摘要",
			Snippet:    summary,
			OccurredAt: updatedAt,
		})
	}

	return domain.PushedAgentThread{
		Source:       "codex",
		ExternalID:   externalID,
		Title:        title,
		Workspace:    agentsource.SanitizeSnippet(workspace, 240, redact),
		Summary:      summary,
		MessageCount: len(messages),
		Redacted:     redact,
		StartedAt:    startedAt,
		UpdatedAt:    updatedAt,
		Messages:     messages,
		Evidence:     evidence,
	}, true
}

func dedupTools(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func parseHistoryFile(path string, maxThreads int, redact bool, metaIndex map[string]codexThreadMeta) []domain.PushedAgentThread {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	grouped := map[string]*domain.PushedAgentThread{}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		sid := strVal(rec["session_id"])
		text := strVal(rec["text"])
		if sid == "" || text == "" {
			continue
		}
		ts := parseAnyTime(rec["ts"])
		if ts.IsZero() {
			ts = time.Now().UTC()
		}
		t, exists := grouped[sid]
		if !exists {
			if metaIndex[sid].isSubagent {
				continue
			}
			titleRaw := strings.TrimSpace(metaIndex[sid].title)
			if titleRaw == "" {
				titleRaw = agentsource.FirstLine(text)
			}
			t = &domain.PushedAgentThread{
				Source:     "codex",
				ExternalID: sid,
				Title:      agentsource.SanitizeSnippet(titleRaw, 100, redact),
				Summary:    agentsource.SanitizeSnippet(text, 240, redact),
				Redacted:   redact,
				StartedAt:  ts,
				UpdatedAt:  ts,
			}
			grouped[sid] = t
		}
		t.MessageCount++
		if ts.Before(t.StartedAt) {
			t.StartedAt = ts
		}
		if ts.After(t.UpdatedAt) {
			t.UpdatedAt = ts
		}
		if len(t.Evidence) < 5 {
			t.Evidence = append(t.Evidence, domain.PushedEvidenceItem{
				Kind:       "summary",
				Title:      "历史输入",
				Snippet:    agentsource.SanitizeSnippet(text, 220, redact),
				OccurredAt: ts,
			})
		}
	}

	out := make([]domain.PushedAgentThread, 0, len(grouped))
	for _, t := range grouped {
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	if len(out) > maxThreads {
		out = out[:maxThreads]
	}
	return out
}

func extractContentText(v any) string {
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val)
	case []any:
		var parts []string
		for _, item := range val {
			if m, ok := item.(map[string]any); ok {
				if txt := strVal(m["text"]); txt != "" {
					parts = append(parts, txt)
				}
			}
		}
		return strings.TrimSpace(strings.Join(parts, "\n"))
	default:
		return ""
	}
}

func strVal(v any) string {
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func parseAnyTime(v any) time.Time {
	switch val := v.(type) {
	case string:
		s := strings.TrimSpace(val)
		if s == "" {
			return time.Time{}
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
			if t, err := time.Parse(layout, s); err == nil {
				return t.UTC()
			}
		}
	case float64:
		if val > 1e12 {
			return time.UnixMilli(int64(val)).UTC()
		}
		if val > 1e9 {
			return time.Unix(int64(val), 0).UTC()
		}
	}
	return time.Time{}
}

func nonZeroTime(t, fallback time.Time) time.Time {
	if !t.IsZero() {
		return t
	}
	if !fallback.IsZero() {
		return fallback
	}
	return time.Now().UTC()
}

type codexThreadMeta struct {
	title      string
	isSubagent bool
}

func isCodexSubagentPayloadSource(v any) bool {
	switch val := v.(type) {
	case map[string]any:
		if _, ok := val["subagent"]; ok {
			return true
		}
	case string:
		low := strings.ToLower(strings.TrimSpace(val))
		if low == "subagent" || low == "guardian_review" || strings.Contains(low, `"subagent"`) {
			return true
		}
	}
	return false
}

func isCodexSubagentColumns(source, threadSource string) bool {
	ts := strings.ToLower(strings.TrimSpace(threadSource))
	if ts == "subagent" || ts == "guardian_review" {
		return true
	}
	src := strings.ToLower(strings.TrimSpace(source))
	return strings.HasPrefix(src, `{"subagent"`) || src == "subagent" || src == "guardian_review"
}

// loadCodexMetaIndex 构建 session_id -> 元数据（标题与子 Agent 标记）的索引映射：
//  1. 选取字典序最新的 state_*.sqlite，以只读模式（mode=ro + query_only）读取 threads 表作为基线，
//     兼容旧版不含 source/thread_source 列的表结构；
//  2. 按追加顺序读取 session_index.jsonl（后写入行覆盖前值），确保用户的最新重命名标题优先。
func loadCodexMetaIndex(baseDir string) map[string]codexThreadMeta {
	meta := map[string]codexThreadMeta{}

	// Baseline: newest state_*.sqlite threads table (read-only)
	if matches, err := filepath.Glob(filepath.Join(baseDir, "state_*.sqlite")); err == nil && len(matches) > 0 {
		sort.Strings(matches)
		dbPath := matches[len(matches)-1]
		dsn := "file:" + filepath.ToSlash(dbPath) + "?mode=ro&_pragma=query_only(ON)&_pragma=busy_timeout(2000)"
		if db, err := sql.Open("sqlite", dsn); err == nil {
			rows, qErr := db.Query(`SELECT id, title, COALESCE(source, ''), COALESCE(thread_source, '') FROM threads`)
			if qErr == nil {
				for rows.Next() {
					var id, title, source, threadSource string
					if err := rows.Scan(&id, &title, &source, &threadSource); err == nil {
						id = strings.TrimSpace(id)
						if id == "" {
							continue
						}
						m := meta[id]
						if isCodexSubagentColumns(source, threadSource) {
							m.isSubagent = true
						}
						line := agentsource.FirstLine(title)
						if line != "" && !isCodexSystemPreamble(line) {
							m.title = line
						}
						meta[id] = m
					}
				}
				_ = rows.Close()
			} else if rows, qErr = db.Query(`SELECT id, title FROM threads WHERE title != ''`); qErr == nil {
				for rows.Next() {
					var id, title string
					if err := rows.Scan(&id, &title); err == nil {
						id = strings.TrimSpace(id)
						line := agentsource.FirstLine(title)
						if id != "" && line != "" && !isCodexSystemPreamble(line) {
							m := meta[id]
							m.title = line
							meta[id] = m
						}
					}
				}
				_ = rows.Close()
			}
			_ = db.Close()
		}
	}

	// Authoritative user renames: append-only session_index.jsonl (later lines win)
	indexPath := filepath.Join(baseDir, "session_index.jsonl")
	if f, err := os.Open(indexPath); err == nil {
		defer f.Close()
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			var entry struct {
				ID         string `json:"id"`
				ThreadName string `json:"thread_name"`
			}
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				continue
			}
			id := strings.TrimSpace(entry.ID)
			name := strings.TrimSpace(entry.ThreadName)
			if id != "" && name != "" {
				m := meta[id]
				m.title = name
				meta[id] = m
			}
		}
	}
	return meta
}

// isCodexSystemPreamble 识别 Codex 自动注入为 user 角色消息的系统引导/环境上下文块，
// 防止这些模板化噪声被误提取为会话标题、用户诉求或对话消息。
func isCodexSystemPreamble(text string) bool {
	trimmed := strings.TrimSpace(text)
	for _, prefix := range []string{
		"# AGENTS.md instructions",
		"<environment_context>",
		"<permissions instructions>",
		"<INSTRUCTIONS>",
		"<collaboration_mode>",
		"<skill>",
		"<turn_aborted>",
		"<subagent_notification>",
	} {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}

var rolloutThreadIDRe = regexp.MustCompile(`^rollout-\d{4}-\d{2}-\d{2}t\d{2}-\d{2}-\d{2}-([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})(?:_|\.jsonl)`)

func extractRolloutThreadID(path string) string {
	base := strings.ToLower(filepath.Base(path))
	m := rolloutThreadIDRe.FindStringSubmatch(base)
	if len(m) == 2 {
		return m[1]
	}
	return ""
}

// mergeOlderCodexSegment 将同一 session_id 较早分片的消息按时间正序前置拼接到最新分片前，
// 并在超过 maxMessages 上限时截留尾部最新消息，同时补齐缺失的工作区/标题/摘要与证据条目。
func mergeOlderCodexSegment(dst *domain.PushedAgentThread, older domain.PushedAgentThread, maxMessages int) {
	if !older.StartedAt.IsZero() && (dst.StartedAt.IsZero() || older.StartedAt.Before(dst.StartedAt)) {
		dst.StartedAt = older.StartedAt
	}
	if !older.UpdatedAt.IsZero() && older.UpdatedAt.After(dst.UpdatedAt) {
		dst.UpdatedAt = older.UpdatedAt
	}
	if strings.TrimSpace(dst.Workspace) == "" && strings.TrimSpace(older.Workspace) != "" {
		dst.Workspace = older.Workspace
	}
	if strings.TrimSpace(dst.Title) == "" || strings.HasPrefix(dst.Title, "Codex 会话 ") {
		if strings.TrimSpace(older.Title) != "" {
			dst.Title = older.Title
		}
	}
	if strings.TrimSpace(dst.Summary) == "" && strings.TrimSpace(older.Summary) != "" {
		dst.Summary = older.Summary
	}
	if len(older.Messages) > 0 {
		combined := make([]domain.PushedAgentMessage, 0, len(older.Messages)+len(dst.Messages))
		combined = append(combined, older.Messages...)
		combined = append(combined, dst.Messages...)
		if maxMessages > 0 && len(combined) > maxMessages {
			combined = combined[len(combined)-maxMessages:]
		}
		dst.Messages = resequenceMessages(combined)
		dst.MessageCount = len(dst.Messages)
	}
	if len(dst.Evidence) < 8 && len(older.Evidence) > 0 {
		need := 8 - len(dst.Evidence)
		if len(older.Evidence) < need {
			need = len(older.Evidence)
		}
		dst.Evidence = append(dst.Evidence, older.Evidence[:need]...)
	}
}

func resequenceMessages(in []domain.PushedAgentMessage) []domain.PushedAgentMessage {
	out := make([]domain.PushedAgentMessage, len(in))
	for i, m := range in {
		m.Seq = i + 1
		out[i] = m
	}
	return out
}
