// decision.go 定义无人值守执行中的「人工决策与挂起协议」及输出检测逻辑。
// 当 Agent 需要授权、取舍或外部信息时，通过结构化 [[NEED_DECISION]] 标记或语义兜底识别触发挂起，
// 从而在不阻塞终端、不浪费超时预算的前提下暂停任务并保留工作区现场，待用户回复后自动唤醒续跑。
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
凡遇到需要人工确认、授权审批、方案取舍、外部环境确认或补充关键信息时，请先简要总结已完成的工作进展，随后在回复末尾严格按以下格式输出并立刻结束本次执行；系统将自动挂起任务（停止超时计时、保留当前工作区现场并释放并发槽位），等待用户通过机器人点击按钮或回复消息后自动唤醒续跑：
表达要求（面向决策者，禁止晦涩术语）：
- 问题：用 1~2 句通俗中文说清「遇到什么卡点、为什么需要拍板」，避免裸抛仓库路径、内部变量名或命令行参数。
- 选项：每个选项按「短标题（4~10字动作名）：一句话说清具体做法及影响/风险」格式书写（如有推荐项请标注「推荐」）。
[[NEED_DECISION]]
问题：<简洁明确地描述需要用户决策的问题>
选项：
- <短标题：一句话说清做什么及影响/风险（推荐）>
- <短标题：一句话说清做什么及影响/风险>
[[/NEED_DECISION]]`

// ParseDecisionRequest 从 AI 输出中提取最后一个有效的 [[NEED_DECISION]]...[[/NEED_DECISION]] 块。
// 会主动跳过被 CLI 原样回显的 Prompt 模板占位符（如 `codex exec` 回显输入提示词），防止误触发挂起。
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

// stripEchoedProtocol 在执行语义兜底检测前剔除被 CLI 回显的协议模板段落，避免误命中提示词本身。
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

// LooksLikePendingConfirmation 对 AI 输出末尾 900 字符做快速确定性预检，
// 判断其是否在未输出协议标签的情况下向用户索要确认、选项或缺失信息；
// 已主动剔除任务完成后的常规礼貌结束语，降低误挂起概率。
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

// ExtractFallbackQuestion 在未注入大模型分类器（如远端 Agent 节点）时，
// 从输出尾部抽取最多 4 行非空、非代码围栏正文作为面向用户的精简提问。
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

// detectDecisionFromOutput 按三层优先级判定当前输出是否需要挂起等待人工决策：
// 1) 结构化协议块；2) 注入的 LLM 语义分类器；3) 无分类器时的强关键词确定性兜底。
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
