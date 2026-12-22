package runner

import (
	"context"
	"fmt"
	"strings"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

const decisionProtocolPrompt = `
[人工决策与挂起协议]
当前处于无人值守自动执行环境（单步受超时约束，且用户可能处于静默时段无法立即回复）。
严禁在终端阻塞等待输入，也不要只用普通对话提问而继续后续步骤或盲目猜测。
凡遇到需要人工确认、授权审批、方案取舍、外部环境确认或补充关键信息时，请先简要总结已完成的工作进展，随后在回复末尾严格按以下格式输出并立刻结束本次执行；系统将自动挂起任务（停止超时计时、保留当前工作区现场并释放并发槽位），等待用户通过机器人回复后自动唤醒续跑：
[[NEED_DECISION]]
问题：<简洁明确地描述需要用户决策的问题>
选项：
- <候选方案 A（可选）>
- <候选方案 B（可选）>
[[/NEED_DECISION]]`

// ParseDecisionRequest detects a real structured [[NEED_DECISION]]...[[/NEED_DECISION]]
// block inside an AI step's output, skipping echoed prompt-template placeholders
// (e.g. CLIs like `codex exec` that echo the input prompt to stderr/stdout).
func ParseDecisionRequest(output string) (*domain.PendingDecisionPrompt, bool) {
	const startTag = "[[NEED_DECISION]]"
	const endTag = "[[/NEED_DECISION]]"
	const placeholderHint = "<简洁明确地描述需要用户决策的问题>"

	var lastValid *domain.PendingDecisionPrompt
	cursor := 0
	for {
		rel := strings.Index(output[cursor:], startTag)
		if rel < 0 {
			break
		}
		blockStart := cursor + rel + len(startTag)
		rest := output[blockStart:]
		endIdx := strings.Index(rest, endTag)
		block := rest
		if endIdx >= 0 {
			block = rest[:endIdx]
			cursor = blockStart + endIdx + len(endTag)
		} else {
			cursor = len(output)
		}
		if strings.Contains(block, placeholderHint) {
			continue
		}
		var questionLines []string
		var options []string
		inOptions := false
		for _, rawLine := range strings.Split(block, "\n") {
			line := strings.TrimSpace(rawLine)
			if line == "" {
				continue
			}
			if strings.HasPrefix(line, "选项：") || strings.HasPrefix(line, "选项:") || strings.EqualFold(line, "options:") {
				inOptions = true
				tail := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(line, "选项："), "选项:"))
				if tail != "" && !strings.EqualFold(tail, "options:") {
					options = append(options, tail)
				}
				continue
			}
			if strings.HasPrefix(line, "问题：") || strings.HasPrefix(line, "问题:") || strings.HasPrefix(strings.ToLower(line), "question:") {
				inOptions = false
				q := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(line, "问题："), "问题:"))
				if strings.HasPrefix(strings.ToLower(q), "question:") {
					q = strings.TrimSpace(q[len("question:"):])
				}
				if q != "" {
					questionLines = append(questionLines, q)
				}
				continue
			}
			if inOptions || strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") {
				opt := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(line, "- "), "* "))
				if opt != "" {
					options = append(options, opt)
				}
				continue
			}
			questionLines = append(questionLines, line)
		}
		qText := strings.TrimSpace(strings.Join(questionLines, "\n"))
		if qText == "" {
			qText = strings.TrimSpace(block)
		}
		if qText != "" && !strings.Contains(qText, placeholderHint) {
			lastValid = &domain.PendingDecisionPrompt{
				Question: qText,
				Options:  options,
			}
		}
	}
	if lastValid == nil {
		return nil, false
	}
	return lastValid, true
}

// stripEchoedProtocol removes echoed [人工决策与挂起协议] prompt template sections
// before running semantic fallback detection on AI output.
func stripEchoedProtocol(output string) string {
	const placeholderHint = "<简洁明确地描述需要用户决策的问题>"
	idx := strings.LastIndex(output, placeholderHint)
	if idx >= 0 {
		rest := output[idx+len(placeholderHint):]
		if endIdx := strings.Index(rest, "[[/NEED_DECISION]]"); endIdx >= 0 {
			return strings.TrimSpace(rest[endIdx+len("[[/NEED_DECISION]]"):])
		}
	}
	return strings.TrimSpace(output)
}

// LooksLikePendingConfirmation performs a fast deterministic pre-check on the
// trailing section of an AI output to see whether it appears to pause and ask
// the human for confirmation, choice, or missing information (excluding polite
// closing offers after a completed task).
func LooksLikePendingConfirmation(output string) (string, bool) {
	cleaned := stripEchoedProtocol(output)
	if cleaned == "" {
		return "", false
	}
	runes := []rune(cleaned)
	tail := cleaned
	if len(runes) > 900 {
		tail = string(runes[len(runes)-900:])
	}
	lowerTail := strings.ToLower(tail)

	// Exclude common polite post-completion sign-offs unless a stronger blocker also appears
	politeClosings := []string{
		"如有问题请随时", "如有需要请随时", "如需进一步帮助", "如有其他问题",
		"如有任何问题", "随时告诉我", "if you have any questions", "feel free to ask",
		"let me know if you need anything else",
	}
	strippedPolite := lowerTail
	for _, p := range politeClosings {
		strippedPolite = strings.ReplaceAll(strippedPolite, p, "")
	}

	confirmCues := []string{
		"请确认", "请你确认", "需要你确认", "需要人工确认", "等待确认", "等待你的确认",
		"请告知", "请你告知", "请回复", "请你回复", "请提供", "请你提供", "能否提供",
		"请选择", "请你选择", "请指示", "是否继续", "是否允许", "确认后再", "答复后再",
		"请拍板", "需要你决定", "需要人工决策", "无法继续", "阻塞等待",
		"please confirm", "need your confirmation", "waiting for your", "before proceeding",
		"which option would you", "please specify", "please provide", "should i proceed",
	}
	for _, cue := range confirmCues {
		if strings.Contains(strippedPolite, cue) {
			return strings.TrimSpace(tail), true
		}
	}
	return "", false
}

// ExtractFallbackQuestion extracts a concise user-facing question from the tail
// of an AI response when no LLM classifier is available.
func ExtractFallbackQuestion(tail string) string {
	lines := strings.Split(strings.TrimSpace(tail), "\n")
	var picked []string
	for i := len(lines) - 1; i >= 0 && len(picked) < 4; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "```") {
			continue
		}
		picked = append([]string{line}, picked...)
	}
	q := strings.TrimSpace(strings.Join(picked, "\n"))
	if q == "" {
		q = "AI 执行过程中请求人工确认，请查看执行日志后回复处理意见。"
	}
	return truncateText(q, 500)
}

func detectDecisionFromOutput(ctx context.Context, opts ExecuteOptions, stageName, output string) (*domain.PendingDecisionPrompt, bool) {
	if dec, ok := ParseDecisionRequest(output); ok {
		return dec, true
	}
	tail, maybe := LooksLikePendingConfirmation(output)
	if !maybe {
		return nil, false
	}
	if opts.OnDetectDecision != nil {
		return opts.OnDetectDecision(ctx, stageName, tail)
	}
	// Strong deterministic fallback when no LLM classifier is injected (e.g. remote agent)
	lowerTail := strings.ToLower(tail)
	strongCues := []string{
		"需要人工确认", "需要人工决策", "等待你的确认", "等待确认",
		"确认后再继续", "答复后再继续", "是否继续？", "是否继续?",
		"please confirm before", "waiting for your confirmation", "should i proceed",
	}
	for _, cue := range strongCues {
		if strings.Contains(lowerTail, cue) {
			return &domain.PendingDecisionPrompt{
				Question: ExtractFallbackQuestion(tail),
			}, true
		}
	}
	return nil, false
}

func formatResolvedDecisions(decisions []domain.AutoRunDecision) string {
	if len(decisions) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n# 人工已确认的决策（请严格遵循以下用户决定继续执行）\n")
	for _, d := range decisions {
		if d.Status != "answered" || strings.TrimSpace(d.Answer) == "" {
			continue
		}
		b.WriteString(fmt.Sprintf("- [%s] 阶段「%s」\n  - 提问：%s\n  - 用户决策：%s\n",
			d.ShortCode, d.StageName, d.Question, d.Answer))
	}
	return b.String()
}
