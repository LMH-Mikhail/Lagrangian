// step_progress.go 定义单次会话连续执行模式（single_session）下的步骤进度协议与 Markdown 回填解析器。
// 通过轻量协议行 [[STEP_START:k]] / [[STEP_DONE:k:status]] 在流式输出中实时点亮前端分步进度；
// 并在会话结束后剥离协议标记、从最终 Markdown 标题/列表段落中提取各步结果摘要与详文。
package runner

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

const stepProgressProtocolPrompt = `[步骤进度与结构化结果协议]
为了让监控面板实时展示当前执行步骤与每步结果，请在执行过程中遵守以下轻量格式：
- 进入第 k 步时，单独输出一行：[[STEP_START:k]]
- 完成第 k 步时，单独输出一行：[[STEP_DONE:k:passed]] <该步一句话结果摘要>（若跳过填 skipped，失败填 failed）
- 最终回复开头先用 1–2 句话给出【最终执行结论】，随后按 ` + "`## 步骤 k：<步骤名>`" + ` 逐项汇报每一步的关键事实、改动与验证结果。`

var (
	reStepStartMarker = regexp.MustCompile(`(?i)^\s*\[\[STEP_START:(\d+)\]\]\s*$`)
	reStepDoneMarker  = regexp.MustCompile(`(?i)^\s*\[\[STEP_DONE:(\d+)(?::([a-zA-Z_]+))?\]\]\s*(.*)$`)

	reMDHeadingStep = regexp.MustCompile(`^\s*#{1,4}\s*(?:步骤\s*)?(\d+)\s*[\.、:：\-—\s]+\s*(.+?)\s*$`)
	reMDPlainNumSec = regexp.MustCompile(`^\s*(\d+)\s*[\.、]\s+([^\n]{1,60})\s*$`)
	reMDBoldStep    = regexp.MustCompile(`^\s*\*\*(?:步骤\s*)?(\d+)\s*[\.、:：\-—\s]+(.+?)\*\*\s*$`)
	reMDBulletStep  = regexp.MustCompile(`^[-*•]\s*(?:\*\*)?步骤\s*(\d+)(?:\s*[-–—~到至]\s*(\d+))?(?:\*\*)?\s*[:：\-—]?\s*(.*)$`)
)

type stepMarkerResult struct {
	Status  string
	Summary string
}

type parsedStepProgress struct {
	Started       map[int]bool
	Done          map[int]stepMarkerResult
	CurrentActive int // 1-based step index currently active (0 if none)
}

func normalizeStepMarkerStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "failed", "fail", "error":
		return "failed"
	case "skipped", "skip":
		return "skipped"
	default:
		return "passed"
	}
}

// parseStepMarkers 扫描流式或完整 CLI 输出中的 [[STEP_START:k]] 与 [[STEP_DONE:k:status]] 标记，
// 推导各步骤完成状态及当前活跃步骤序号，供监控面板实时刷新。
func parseStepMarkers(raw string, totalSteps int) parsedStepProgress {
	res := parsedStepProgress{
		Started: map[int]bool{},
		Done:    map[int]stepMarkerResult{},
	}
	if totalSteps <= 0 || strings.TrimSpace(raw) == "" {
		return res
	}
	lastActive := 0
	for _, line := range strings.Split(raw, "\n") {
		if m := reStepStartMarker.FindStringSubmatch(line); len(m) == 2 {
			k, err := strconv.Atoi(m[1])
			if err == nil && k >= 1 && k <= totalSteps {
				res.Started[k] = true
				lastActive = k
			}
			continue
		}
		if m := reStepDoneMarker.FindStringSubmatch(line); len(m) >= 2 {
			k, err := strconv.Atoi(m[1])
			if err == nil && k >= 1 && k <= totalSteps {
				res.Started[k] = true
				st := "passed"
				if len(m) >= 3 && strings.TrimSpace(m[2]) != "" {
					st = normalizeStepMarkerStatus(m[2])
				}
				sum := ""
				if len(m) >= 4 {
					sum = strings.TrimSpace(m[3])
				}
				res.Done[k] = stepMarkerResult{Status: st, Summary: sum}
				if k < totalSteps && lastActive <= k {
					lastActive = k + 1
				} else if lastActive == 0 {
					lastActive = k
				}
			}
		}
	}
	res.CurrentActive = lastActive
	return res
}

// stripStepMarkers 从最终面向用户的 Markdown 结果中剔除独立的步骤进度协议行，保持阅读整洁。
func stripStepMarkers(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	lines := strings.Split(raw, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if reStepStartMarker.MatchString(line) || reStepDoneMarker.MatchString(line) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

type stepSectionExtract struct {
	Heading string
	Summary string
	Body    string
}

// extractStepSectionsFromMarkdown 从最终 AI Markdown 输出中按编号解析各步骤小节
// （兼容 "## 步骤 k：..."、"### k. ..."、空行后 "k. 标题"、"**步骤 k：...**" 及 "- 步骤 k：..."），
// 同时忽略代码围栏内的伪标题，用于在协议标记缺失时回填分步摘要与日志。
func extractStepSectionsFromMarkdown(md string, totalSteps int) map[int]stepSectionExtract {
	out := map[int]stepSectionExtract{}
	if totalSteps <= 0 || strings.TrimSpace(md) == "" {
		return out
	}
	lines := strings.Split(md, "\n")
	inFence := false
	curStart, curEnd := 0, 0
	curHeading := ""
	var curLines []string

	flush := func() {
		if curStart < 1 || curStart > totalSteps {
			return
		}
		end := curEnd
		if end < curStart {
			end = curStart
		}
		if end > totalSteps {
			end = totalSteps
		}
		body := strings.TrimSpace(strings.Join(curLines, "\n"))
		sum := firstSubstantiveSummaryLine(body, 140)
		if sum == "" {
			sum = curHeading
		}
		for k := curStart; k <= end; k++ {
			out[k] = stepSectionExtract{
				Heading: curHeading,
				Summary: sum,
				Body:    body,
			}
		}
	}

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
		}
		if !inFence {
			matchedStart, matchedEnd := 0, 0
			matchedTitle := ""
			var initialBody string
			if m := reMDHeadingStep.FindStringSubmatch(line); len(m) == 3 {
				if k, err := strconv.Atoi(m[1]); err == nil && k >= 1 && k <= totalSteps {
					matchedStart, matchedEnd = k, k
					matchedTitle = strings.TrimSpace(m[2])
				}
			} else if m := reMDBoldStep.FindStringSubmatch(line); len(m) == 3 {
				if k, err := strconv.Atoi(m[1]); err == nil && k >= 1 && k <= totalSteps {
					matchedStart, matchedEnd = k, k
					matchedTitle = strings.TrimSpace(m[2])
				}
			} else if m := reMDBulletStep.FindStringSubmatch(line); len(m) == 4 {
				if k1, err := strconv.Atoi(m[1]); err == nil && k1 >= 1 && k1 <= totalSteps {
					k2 := k1
					if m[2] != "" {
						if parsed, err2 := strconv.Atoi(m[2]); err2 == nil && parsed >= k1 {
							k2 = parsed
						}
					}
					matchedStart, matchedEnd = k1, k2
					rest := strings.TrimSpace(m[3])
					if rest != "" {
						initialBody = rest
					}
				}
			} else if m := reMDPlainNumSec.FindStringSubmatch(line); len(m) == 3 {
				// Require blank line before (or start of doc) so ordinary bulleted numbered lists don't false-match
				prevBlank := i == 0 || strings.TrimSpace(lines[i-1]) == ""
				if prevBlank {
					if k, err := strconv.Atoi(m[1]); err == nil && k >= 1 && k <= totalSteps {
						matchedStart, matchedEnd = k, k
						matchedTitle = strings.TrimSpace(m[2])
					}
				}
			}
			if matchedStart > 0 {
				flush()
				curStart, curEnd = matchedStart, matchedEnd
				curHeading = matchedTitle
				curLines = nil
				if initialBody != "" {
					curLines = append(curLines, initialBody)
				}
				continue
			}
		}
		if curStart > 0 {
			// Stop bullet-step section cleanly at blank line followed by non-indented trailing summary paragraph
			if trimmed == "" && len(curLines) > 0 && curHeading == "" {
				// peek next non-empty line
				nextNonEmpty := ""
				for j := i + 1; j < len(lines); j++ {
					if strings.TrimSpace(lines[j]) != "" {
						nextNonEmpty = lines[j]
						break
					}
				}
				if nextNonEmpty != "" && !strings.HasPrefix(nextNonEmpty, " ") && !strings.HasPrefix(nextNonEmpty, "\t") && !reMDBulletStep.MatchString(nextNonEmpty) {
					flush()
					curStart, curEnd = 0, 0
					curLines = nil
					continue
				}
			}
			curLines = append(curLines, line)
		}
	}
	flush()
	return out
}

func firstSubstantiveSummaryLine(body string, maxRunes int) string {
	for _, raw := range strings.Split(body, "\n") {
		s := strings.TrimSpace(raw)
		if s == "" || strings.HasPrefix(s, "```") || strings.HasPrefix(s, "---") {
			continue
		}
		s = strings.TrimLeft(s, "#>-*• ")
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		return truncateLine(s, maxRunes)
	}
	return ""
}

// singleSessionStepPartitions 将启用步骤划分为「单次会话内连续执行的业务步骤」
// 与「必须在会话外由平台独立执行的后置门禁（scope_guard / llm_review / deliver）」。
func singleSessionStepPartitions(steps []domain.WorkflowStep) (execSteps, postSteps []domain.WorkflowStep) {
	for _, st := range steps {
		if !st.Enabled {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(st.Kind))
		if k == "scope_guard" || k == "llm_review" || k == "deliver" {
			postSteps = append(postSteps, st)
			continue
		}
		execSteps = append(execSteps, st)
	}
	return execSteps, postSteps
}

func formatCustomStageKey(seq int, st domain.WorkflowStep) string {
	name := strings.TrimSpace(st.Name)
	if name == "" {
		name = strings.TrimSpace(st.ID)
	}
	if name == "" {
		name = strings.TrimSpace(st.Kind)
	}
	return fmt.Sprintf("%d. %s", seq, name)
}
