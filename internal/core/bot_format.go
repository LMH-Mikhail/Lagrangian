package core

import (
	"fmt"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

func formatRunDuration(start *time.Time, end time.Time) string {
	if start == nil || start.IsZero() || end.IsZero() || end.Before(*start) {
		return ""
	}
	d := end.Sub(*start).Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		m := int(d / time.Minute)
		s := int((d % time.Minute) / time.Second)
		return fmt.Sprintf("%dm %02ds", m, s)
	}
	h := int(d / time.Hour)
	m := int((d % time.Hour) / time.Minute)
	return fmt.Sprintf("%dh %02dm", h, m)
}

func runExecutionModeLabel(run domain.AutoRun) string {
	if run.ExecutionMode == "remote_worker" {
		if ws := strings.TrimSpace(run.WorkstationID); ws != "" {
			return "远端节点 · " + ws
		}
		return "远端节点"
	}
	return "本机直跑"
}

func runTemplateDisplayName(run domain.AutoRun) string {
	if n := strings.TrimSpace(run.TemplateName); n != "" {
		return n
	}
	if id := strings.TrimSpace(run.TemplateID); id != "" {
		return id
	}
	return "任务专属流程"
}

// formatAutoRunNotificationMD builds a structured, WeCom-friendly Markdown card
// for autonomous run completion / review / circuit-break notifications.
func formatAutoRunNotificationMD(run domain.AutoRun, fin time.Time) (string, string) {
	icon := "✅"
	heading := "自动执行完成"
	statusCN := "已通过"
	switch run.Status {
	case "needs_review":
		icon = "⚠️"
		heading = "自动执行待复核"
		statusCN = "待人工复核"
	case "failed":
		icon = "❌"
		heading = "自动执行已熔断"
		statusCN = "已熔断"
	}

	title := runDisplayTitle(run)
	notifyTitle := fmt.Sprintf("%s %s · %s", icon, heading, title)

	var b strings.Builder
	b.WriteString(fmt.Sprintf("### %s %s · %s\n\n", icon, heading, title))

	// Overview quote block
	metaLine1 := fmt.Sprintf("> **状态**：%s", statusCN)
	if dur := formatRunDuration(run.StartedAt, fin); dur != "" {
		metaLine1 += fmt.Sprintf("　｜　**耗时**：%s", dur)
	}
	b.WriteString(metaLine1 + "\n")
	if tt := strings.TrimSpace(run.TaskTitle); tt != "" && tt != title {
		b.WriteString(fmt.Sprintf("> **关联任务**：%s\n", tt))
	}
	b.WriteString(fmt.Sprintf("> **执行信息**：%s · %s · `%s`\n",
		runTemplateDisplayName(run), runExecutionModeLabel(run), run.ID))

	// Error callout (for failed runs)
	if errMsg := strings.TrimSpace(run.ErrorMsg); errMsg != "" {
		b.WriteString("\n**异常原因**\n")
		b.WriteString(fmt.Sprintf("> %s\n", truncateRunes(errMsg, 320)))
	}

	// Code deliverables grouped by repo & branch
	var repoLines []string
	if len(run.Contract.Repos) > 0 {
		for _, rt := range run.Contract.Repos {
			if len(rt.BranchResults) > 0 {
				var sub []string
				for _, br := range rt.BranchResults {
					line := fmt.Sprintf("  - `%s`", br.Branch)
					if br.CommitSHA != "" {
						line += fmt.Sprintf(" · `%s`", shortSHA(br.CommitSHA))
					}
					if strings.TrimSpace(br.DiffSummary) != "" {
						line += fmt.Sprintf("（%s）", strings.TrimSpace(br.DiffSummary))
					}
					sub = append(sub, line)
				}
				repoLines = append(repoLines, fmt.Sprintf("- **%s**\n%s", rt.RepoName, strings.Join(sub, "\n")))
			} else if rt.WorkBranch != "" || rt.CommitSHA != "" || strings.TrimSpace(rt.DiffSummary) != "" {
				line := fmt.Sprintf("- **%s**", rt.RepoName)
				if rt.WorkBranch != "" {
					line += fmt.Sprintf(" · `%s`", rt.WorkBranch)
				}
				if rt.CommitSHA != "" {
					line += fmt.Sprintf(" · `%s`", shortSHA(rt.CommitSHA))
				}
				if strings.TrimSpace(rt.DiffSummary) != "" {
					line += fmt.Sprintf("（%s）", strings.TrimSpace(rt.DiffSummary))
				}
				repoLines = append(repoLines, line)
			}
		}
	} else if run.WorkBranch != "" || run.CommitSHA != "" {
		line := "- "
		if run.WorkBranch != "" {
			line += fmt.Sprintf("`%s`", run.WorkBranch)
		}
		if run.CommitSHA != "" {
			if run.WorkBranch != "" {
				line += " · "
			}
			line += fmt.Sprintf("`%s`", shortSHA(run.CommitSHA))
		}
		if strings.TrimSpace(run.DiffSummary) != "" {
			line += fmt.Sprintf("（%s）", strings.TrimSpace(run.DiffSummary))
		}
		repoLines = append(repoLines, line)
	}

	if len(repoLines) > 0 {
		b.WriteString("\n**代码产出**\n")
		b.WriteString(strings.Join(repoLines, "\n") + "\n")
	} else if run.Contract.WorkspaceMode != "readonly" && run.Status != "failed" {
		b.WriteString("\n**代码产出**\n- 本次执行未产生新的代码提交\n")
	}

	// Independent review conclusion (skip boilerplate "未配置独立审校模型..." noise)
	rev := strings.TrimSpace(run.ReviewMD)
	if rev != "" && !strings.HasPrefix(rev, "未配置独立审校模型") {
		b.WriteString("\n**独立审校结论**\n")
		b.WriteString(fmt.Sprintf("> %s\n", strings.ReplaceAll(truncateRunes(rev, 480), "\n", "\n> ")))
	}

	// Readonly output excerpt
	if outMD := strings.TrimSpace(run.OutputMD); outMD != "" && run.Contract.WorkspaceMode == "readonly" {
		b.WriteString("\n**产出摘要**\n")
		b.WriteString(truncateRunes(outMD, 900) + "\n")
	}

	b.WriteString("\n---\n")
	if run.Status == "failed" {
		b.WriteString("*前往 Lagrangian「自动执行」查看现场日志，可直接编辑任务重新入队。*")
	} else {
		b.WriteString("*前往 Lagrangian「自动执行」查看完整流水线与 Worktree 现场。*")
	}
	return notifyTitle, strings.TrimSpace(b.String())
}

// formatSingleDecisionMD builds a structured WeCom Markdown card for a single
// human-in-the-loop workflow decision request.
func formatSingleDecisionMD(run domain.AutoRun, dec domain.AutoRunDecision) (string, string) {
	title := runDisplayTitle(run)
	notifyTitle := fmt.Sprintf("🔔 待人工决策 [%s] · %s", dec.ShortCode, title)

	var b strings.Builder
	b.WriteString(fmt.Sprintf("### 🔔 待人工决策 `%s` · %s\n\n", dec.ShortCode, title))
	b.WriteString(fmt.Sprintf("> **当前步骤**：%s　｜　**状态**：已挂起等待确认\n", dec.StageName))
	if tt := strings.TrimSpace(run.TaskTitle); tt != "" && tt != title {
		b.WriteString(fmt.Sprintf("> **关联任务**：%s\n", tt))
	}

	b.WriteString("\n**需确认问题**\n")
	b.WriteString(fmt.Sprintf("> %s\n", strings.ReplaceAll(strings.TrimSpace(dec.Question), "\n", "\n> ")))

	if len(dec.Options) > 0 {
		b.WriteString("\n**参考选项**\n")
		for idx, opt := range dec.Options {
			b.WriteString(fmt.Sprintf("%d. %s\n", idx+1, strings.TrimSpace(opt)))
		}
	}

	b.WriteString("\n---\n")
	b.WriteString(fmt.Sprintf("*回复 `/decide %s 你的决定` 或直接发自然语言（如“%s 选方案1” / “%s 取消任务”）即可自动续跑。*",
		dec.ShortCode, dec.ShortCode, dec.ShortCode))
	return notifyTitle, strings.TrimSpace(b.String())
}

// formatDeferredDecisionDigestMD builds a consolidated WeCom Markdown card for
// decisions deferred during quiet hours.
func formatDeferredDecisionDigestMD(deferred []domain.AutoRunDecision) (string, string) {
	notifyTitle := fmt.Sprintf("🔔 待决策问题汇总（共 %d 项）", len(deferred))

	var b strings.Builder
	b.WriteString(fmt.Sprintf("### %s\n\n", notifyTitle))
	b.WriteString("> 静默时段内挂起保留了以下工作流断点，队列其余任务已按计划继续。\n")

	for i, d := range deferred {
		if i > 0 {
			b.WriteString("\n---\n")
		}
		b.WriteString(fmt.Sprintf("\n**[%s] %s**（%s）\n", d.ShortCode, d.TaskTitle, d.StageName))
		b.WriteString(fmt.Sprintf("> %s\n", strings.ReplaceAll(strings.TrimSpace(d.Question), "\n", "\n> ")))
		if len(d.Options) > 0 {
			for idx, opt := range d.Options {
				b.WriteString(fmt.Sprintf("%d. %s\n", idx+1, strings.TrimSpace(opt)))
			}
		}
	}

	b.WriteString("\n---\n")
	b.WriteString("*回复 `/decide D1 你的决定` 或一次用自然语言答复多条（如“D1 选方案1，D2 取消”），系统将自动唤醒续跑。*")
	return notifyTitle, strings.TrimSpace(b.String())
}

// ensureBotMessageHeader guarantees no outbound Markdown message is ever sent
// without a visible heading when a title is available.
func ensureBotMessageHeader(title, contentMD string) string {
	trimmed := strings.TrimSpace(contentMD)
	t := strings.TrimSpace(title)
	if t == "" {
		return trimmed
	}
	if trimmed == "" {
		return "### " + t
	}
	if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "**") {
		return trimmed
	}
	return fmt.Sprintf("### %s\n\n%s", t, trimmed)
}
