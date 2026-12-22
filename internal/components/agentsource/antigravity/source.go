// Package antigravity 实现面向 Antigravity 本地对话日志与产物元数据的 L2 components.AgentSource 适配器。
//
// 核心兼容与过滤策略：
//   - 跨平台扫描 <baseDir>/brain/<conversation-id>（兼容直接指向 brain 目录的旧配置）；
//   - 结合只读 SQLite（conversation_summaries.db）与 annotations/*.pbtxt 还原用户重命名标题与工作区路径；
//   - 严格过滤内部子 Agent 会话（通过 parent_conversation_id / nesting_depth、SYSTEM_MESSAGE 特征及无 USER_INPUT 规则双重拦截），
//     防止内部工具调度线程污染用户的任务对话索引。
package antigravity

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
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
		Driver:      "antigravity",
		DisplayName: "Antigravity",
		Scan:        ScanThreads,
		IsNoise:     IsNoiseThread,
	})
}

// IsNoiseThread 识别旧版远端工作节点上报的 Antigravity 内部子 Agent 噪声会话（纵深防御）。
// 仅当标题退化为“工具执行”或默认“Antigravity 会话 …”前缀、摘要中无“诉求:”且消息列表不包含任何有效 user 消息时，
// 才判定为噪声会话并过滤。
func IsNoiseThread(pt domain.PushedAgentThread) bool {
	title := strings.TrimSpace(pt.Title)
	if title != "工具执行" && !strings.HasPrefix(title, "Antigravity 会话 ") {
		return false
	}
	if strings.Contains(pt.Summary, "诉求:") {
		return false
	}
	for _, m := range pt.Messages {
		if strings.EqualFold(strings.TrimSpace(m.Role), "user") && strings.TrimSpace(m.Content) != "" {
			return false
		}
	}
	return true
}

func New(id, name, baseDir string, redactSecrets bool) *Source {
	if strings.TrimSpace(id) == "" {
		id = "agent_source:antigravity"
	}
	if strings.TrimSpace(name) == "" {
		name = "Antigravity 对话源"
	}
	dir := agentsource.ExpandPath(baseDir)
	if dir == "" {
		dir = agentsource.DefaultAntigravityDir()
	}
	return &Source{
		id:            id,
		name:          name,
		baseDir:       dir,
		redactSecrets: redactSecrets,
	}
}

func (s *Source) ID() string            { return s.id }
func (s *Source) Kind() components.Kind { return components.KindAgentSource }
func (s *Source) Driver() string        { return "antigravity" }
func (s *Source) Name() string          { return s.name }
func (s *Source) BaseDir() string       { return s.baseDir }

func (s *Source) Health(_ context.Context) components.Status {
	now := time.Now().UTC()
	if s.baseDir == "" {
		return components.Status{
			ID:        s.id,
			Kind:      components.KindAgentSource,
			Driver:    "antigravity",
			Name:      s.name,
			Enabled:   true,
			State:     components.HealthDegraded,
			Detail:    "未配置 Antigravity 目录路径",
			CheckedAt: now,
		}
	}
	if _, err := os.Stat(s.baseDir); err != nil {
		return components.Status{
			ID:        s.id,
			Kind:      components.KindAgentSource,
			Driver:    "antigravity",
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
		Driver:    "antigravity",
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

// ScanThreads 扫描 <baseDir>/brain/<conversation-id>（或直接以 baseDir 为会话父目录）下的对话目录，
// 按最新修改时间倒序解析并提取可选脱敏后的消息流与结构化证据摘要（用户指令、工具调用、Markdown 产物索引）。
func ScanThreads(ctx context.Context, opts agentsource.ScanOptions) ([]domain.PushedAgentThread, error) {
	baseDir := agentsource.ExpandPath(opts.BaseDir)
	if baseDir == "" {
		baseDir = agentsource.DefaultAntigravityDir()
	}
	if baseDir == "" {
		return []domain.PushedAgentThread{}, nil
	}
	if _, err := os.Stat(baseDir); err != nil {
		return nil, fmt.Errorf("antigravity dir %s: %w", baseDir, err)
	}

	brainDir := filepath.Join(baseDir, "brain")
	if info, err := os.Stat(brainDir); err != nil || !info.IsDir() {
		brainDir = baseDir
	}

	entries, err := os.ReadDir(brainDir)
	if err != nil {
		return nil, fmt.Errorf("read antigravity brain dir: %w", err)
	}

	type convDir struct {
		id      string
		path    string
		modTime time.Time
	}
	var dirs []convDir
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		full := filepath.Join(brainDir, e.Name())
		mod := newestTime(full)
		dirs = append(dirs, convDir{id: e.Name(), path: full, modTime: mod})
	}

	sort.Slice(dirs, func(i, j int) bool {
		return dirs[i].modTime.After(dirs[j].modTime)
	})
	maxThreads := opts.EffectiveMaxThreads()
	metaIndex := loadAntigravityMetaIndex(baseDir)

	threads := make([]domain.PushedAgentThread, 0, min(len(dirs), maxThreads))
	for _, d := range dirs {
		if ctx.Err() != nil {
			break
		}
		meta := metaIndex[d.id]
		if meta.isSubagent {
			continue
		}
		t, ok := parseConversationDir(d.id, d.path, d.modTime, opts.RedactSecrets, meta)
		if ok {
			threads = append(threads, t)
			if len(threads) >= maxThreads {
				break
			}
		}
	}
	sort.Slice(threads, func(i, j int) bool {
		return threads[i].UpdatedAt.After(threads[j].UpdatedAt)
	})
	return threads, nil
}

func newestTime(convPath string) time.Time {
	transcriptPath := filepath.Join(convPath, ".system_generated", "logs", "transcript.jsonl")
	if info, err := os.Stat(transcriptPath); err == nil {
		return info.ModTime().UTC()
	}
	if info, err := os.Stat(convPath); err == nil {
		return info.ModTime().UTC()
	}
	return time.Now().UTC()
}

func parseConversationDir(convID, convPath string, fallbackMod time.Time, redact bool, meta conversationMeta) (domain.PushedAgentThread, bool) {
	if meta.isSubagent {
		return domain.PushedAgentThread{}, false
	}
	transcriptPath := filepath.Join(convPath, ".system_generated", "logs", "transcript.jsonl")
	var (
		firstUserMsg         string
		lastAssistMsg        string
		workspace            = strings.TrimSpace(meta.workspace)
		startedAt            time.Time
		updatedAt            time.Time
		pendingTools         []string
		messages             []domain.PushedAgentMessage
		evidence             []domain.PushedEvidenceItem
		hasSubagentSystemMsg bool
	)

	if f, err := os.Open(transcriptPath); err == nil {
		defer f.Close()
		agentsource.ReadLinesBounded(f, 8*1024*1024, func(line string) {
			var step map[string]any
			if err := json.Unmarshal([]byte(line), &step); err != nil {
				return
			}
			ts := parseTimeValue(step["created_at"])
			if !ts.IsZero() {
				if startedAt.IsZero() || ts.Before(startedAt) {
					startedAt = ts
				}
				if ts.After(updatedAt) {
					updatedAt = ts
				}
			}

			stepType := strings.ToUpper(strVal(step["type"]))
			content := strVal(step["content"])
			if content == "" {
				content = strVal(step["response"])
			}
			if ws := strVal(step["workspace"]); ws != "" && workspace == "" {
				workspace = ws
			}

			if stepType == "SYSTEM_MESSAGE" && (strings.Contains(content, "sender=") || strings.Contains(content, "<SYSTEM_MESSAGE>")) {
				hasSubagentSystemMsg = true
			} else if stepType == "USER_INPUT" {
				cleaned := cleanAntigravityUserInput(content)
				if cleaned != "" {
					if firstUserMsg == "" {
						firstUserMsg = cleaned
					}
					msgText := cleaned
					if redact {
						msgText = agentsource.Redact(msgText)
					}
					messages = append(messages, domain.PushedAgentMessage{
						Seq:        len(messages) + 1,
						Role:       "user",
						Content:    msgText,
						OccurredAt: nonZeroTime(ts, fallbackMod),
					})
					if len(evidence) < 6 {
						evidence = append(evidence, domain.PushedEvidenceItem{
							Kind:       "summary",
							Title:      "用户指令",
							Snippet:    agentsource.SanitizeSnippet(cleaned, 240, redact),
							OccurredAt: nonZeroTime(ts, fallbackMod),
						})
					}
				}
			} else if stepType == "PLANNER_RESPONSE" {
				var stepToolNames []string
				if tcs, ok := step["tool_calls"].([]any); ok && len(tcs) > 0 {
					for _, rawTC := range tcs {
						if m, ok := rawTC.(map[string]any); ok {
							if n := strVal(m["name"]); n != "" {
								stepToolNames = append(stepToolNames, n)
								pendingTools = append(pendingTools, n)
							}
							if args, ok := m["arguments"].(map[string]any); ok && workspace == "" {
								if p := strVal(args["Path"]); p != "" {
									workspace = filepath.Dir(p)
								}
							}
						}
					}
					if len(stepToolNames) > 0 && len(evidence) < 7 {
						evidence = append(evidence, domain.PushedEvidenceItem{
							Kind:       "command",
							Title:      "工具执行",
							Snippet:    agentsource.SanitizeSnippet(strings.Join(stepToolNames, ", "), 180, redact),
							OccurredAt: nonZeroTime(ts, fallbackMod),
						})
					}
				}
				if content != "" {
					lastAssistMsg = content
					msgText := content
					if redact {
						msgText = agentsource.Redact(msgText)
					}
					toolSummary := ""
					if len(pendingTools) > 0 {
						toolSummary = strings.Join(dedupStrings(pendingTools), ", ")
						pendingTools = nil
					}
					messages = append(messages, domain.PushedAgentMessage{
						Seq:         len(messages) + 1,
						Role:        "assistant",
						Content:     msgText,
						ToolSummary: toolSummary,
						OccurredAt:  nonZeroTime(ts, fallbackMod),
					})
				}
			}
		})
	}

	// 仅扫描顶层 Markdown 产物作为结构化证据索引（提取首行标题，不整文件转储原文）。
	if entries, err := os.ReadDir(convPath); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
				continue
			}
			artPath := filepath.Join(convPath, e.Name())
			raw, readErr := os.ReadFile(artPath)
			if readErr != nil {
				continue
			}
			info, _ := e.Info()
			mod := fallbackMod
			if info != nil {
				mod = info.ModTime().UTC()
				if mod.After(updatedAt) {
					updatedAt = mod
				}
			}
			heading := extractMarkdownHeading(string(raw))
			if heading == "" {
				heading = e.Name()
			}
			if len(evidence) < 8 {
				evidence = append(evidence, domain.PushedEvidenceItem{
					Kind:       "artifact",
					Title:      "产物: " + e.Name(),
					Snippet:    agentsource.SanitizeSnippet(heading, 200, redact),
					OccurredAt: mod,
				})
			}
		}
	}

	if len(messages) == 0 && len(evidence) == 0 {
		return domain.PushedAgentThread{}, false
	}
	// 噪声过滤：跳过无显式用户提问的内部子 Agent 会话（含 SYSTEM_MESSAGE 转发标记或无明确标题的工具线程）。
	if firstUserMsg == "" && (hasSubagentSystemMsg || strings.TrimSpace(meta.title) == "") {
		return domain.PushedAgentThread{}, false
	}
	if startedAt.IsZero() {
		startedAt = fallbackMod
	}
	if updatedAt.IsZero() {
		updatedAt = fallbackMod
	}

	titleRaw := strings.TrimSpace(meta.title)
	if titleRaw == "" {
		titleRaw = agentsource.FirstLine(firstUserMsg)
	}
	if titleRaw == "" && len(evidence) > 0 {
		titleRaw = evidence[0].Title
	}
	if titleRaw == "" {
		titleRaw = "Antigravity 会话 " + convID
	}
	title := agentsource.SanitizeSnippet(titleRaw, 100, redact)

	var summaryParts []string
	if firstUserMsg != "" {
		summaryParts = append(summaryParts, "诉求: "+agentsource.SanitizeSnippet(firstUserMsg, 180, redact))
	}
	if lastAssistMsg != "" {
		summaryParts = append(summaryParts, "结论: "+agentsource.SanitizeSnippet(lastAssistMsg, 180, redact))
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

	return domain.PushedAgentThread{
		Source:       "antigravity",
		ExternalID:   convID,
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

func dedupStrings(in []string) []string {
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

func extractMarkdownHeading(md string) string {
	for _, line := range strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, "#") {
			return strings.TrimSpace(strings.TrimLeft(t, "#"))
		}
		return t
	}
	return ""
}

func strVal(v any) string {
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func parseTimeValue(v any) time.Time {
	s := strVal(v)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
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

type conversationMeta struct {
	title      string
	workspace  string
	isSubagent bool
}

var (
	rePbtxtTitle   = regexp.MustCompile(`title\s*:\s*"((?:\\.|[^"\\])*)"`)
	reUserReqBlock = regexp.MustCompile(`(?s)<USER_REQUEST>\s*(.*?)\s*</USER_REQUEST>`)
	reAddMetaBlock = regexp.MustCompile(`(?s)<ADDITIONAL_METADATA>.*?</ADDITIONAL_METADATA>`)
	reUserSetBlock = regexp.MustCompile(`(?s)<USER_SETTINGS>.*?</USER_SETTINGS>`)
)

// loadAntigravityMetaIndex 汇总会话重命名标题、工作区路径与子 Agent 标记（两级合并）：
//  1. 以只读方式查询 conversation_summaries.db（mode=ro + query_only + busy_timeout）作为基线，
//     避免与正在写入的本地 Antigravity 客户端发生 SQLite 锁竞争；同时兼容不含 parent_conversation_id 列的旧库表结构；
//  2. 读取 annotations/<conversation-id>.pbtxt 中的 title 字段覆盖基线，确保反映用户最新重命名结果。
func loadAntigravityMetaIndex(baseDir string) map[string]conversationMeta {
	index := map[string]conversationMeta{}

	dbPath := filepath.Join(baseDir, "conversation_summaries.db")
	if _, err := os.Stat(dbPath); err == nil {
		dsn := "file:" + filepath.ToSlash(dbPath) + "?mode=ro&_pragma=query_only(ON)&_pragma=busy_timeout(2000)"
		if db, err := sql.Open("sqlite", dsn); err == nil {
			rows, qErr := db.Query(`SELECT conversation_id, title, workspace_uris, parent_conversation_id, nesting_depth FROM conversation_summaries`)
			if qErr == nil {
				for rows.Next() {
					var (
						id, title, wsURIs, parentID string
						nestingDepth                int
					)
					if err := rows.Scan(&id, &title, &wsURIs, &parentID, &nestingDepth); err == nil {
						id = strings.TrimSpace(id)
						if id == "" {
							continue
						}
						index[id] = conversationMeta{
							title:      strings.TrimSpace(title),
							workspace:  firstWorkspaceFromURIs(wsURIs),
							isSubagent: strings.TrimSpace(parentID) != "" || nestingDepth > 0,
						}
					}
				}
				_ = rows.Close()
			} else if rows, qErr = db.Query(`SELECT conversation_id, title, workspace_uris FROM conversation_summaries`); qErr == nil {
				for rows.Next() {
					var id, title, wsURIs string
					if err := rows.Scan(&id, &title, &wsURIs); err == nil {
						id = strings.TrimSpace(id)
						if id == "" {
							continue
						}
						index[id] = conversationMeta{
							title:     strings.TrimSpace(title),
							workspace: firstWorkspaceFromURIs(wsURIs),
						}
					}
				}
				_ = rows.Close()
			}
			_ = db.Close()
		}
	}

	annDir := filepath.Join(baseDir, "annotations")
	if entries, err := os.ReadDir(annDir); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".pbtxt") {
				continue
			}
			id := strings.TrimSuffix(e.Name(), ".pbtxt")
			raw, readErr := os.ReadFile(filepath.Join(annDir, e.Name()))
			if readErr != nil {
				continue
			}
			if title := parsePbtxtTitle(string(raw)); title != "" {
				m := index[id]
				m.title = title
				index[id] = m
			}
		}
	}

	return index
}

func parsePbtxtTitle(raw string) string {
	match := rePbtxtTitle.FindStringSubmatch(raw)
	if len(match) < 2 {
		return ""
	}
	// 使用 strconv.Unquote 还原 protobuf text 格式中的转义序列（如 \"、\\、\n、\uXXXX 与八进制 UTF-8 字节）。
	if unquoted, err := strconv.Unquote(`"` + match[1] + `"`); err == nil {
		return strings.TrimSpace(unquoted)
	}
	return strings.TrimSpace(match[1])
}

func firstWorkspaceFromURIs(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var uris []string
	if err := json.Unmarshal([]byte(raw), &uris); err != nil || len(uris) == 0 {
		return ""
	}
	u := strings.TrimSpace(uris[0])
	u = strings.TrimPrefix(u, "file://")
	return u
}

// cleanAntigravityUserInput 剥离 Antigravity 注入的系统包裹标签（<ADDITIONAL_METADATA>、<USER_SETTINGS>），
// 优先提取 <USER_REQUEST> 区块内的真实用户诉求文本，避免系统上下文噪声污染标题与摘要。
func cleanAntigravityUserInput(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if m := reUserReqBlock.FindStringSubmatch(s); len(m) >= 2 && strings.TrimSpace(m[1]) != "" {
		return strings.TrimSpace(m[1])
	}
	s = reAddMetaBlock.ReplaceAllString(s, "")
	s = reUserSetBlock.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "<USER_REQUEST>", "")
	s = strings.ReplaceAll(s, "</USER_REQUEST>", "")
	return strings.TrimSpace(s)
}
