package core

import (
	"strings"
	"testing"
)

func TestBuildReportSynthesisPromptRespectsCustomTemplate(t *testing.T) {
	sections := map[string]string{
		"tasks":         "- **[in_progress] Alpha 1.0**",
		"commits":       "- `abc12345` [repo-a/feat] fix: resolve timeout",
		"remote_links":  "- [issue] `PROJ-101` Timeout issue",
		"agent_threads": "（无）",
		"knowledge":     "（无）",
	}

	defaultBaseline := renderReportTemplate(DefaultReportTemplate, "研发周报", "2026-12-01", "2026-12-05", "任务 1 项", sections)
	defaultPrompt := buildReportSynthesisPrompt(false, DefaultReportTemplate, "研发周报", "2026-12-01", "2026-12-05", "任务 1 项", defaultBaseline, defaultBaseline)
	if !strings.Contains(defaultPrompt, "采用清晰卡片式排版") {
		t.Fatalf("expected default prompt to retain card layout instruction, got: %s", defaultPrompt)
	}

	customTpl := "### KR1 平台交付\n- 核心指标稳定\n\n一、本周完成工作\n<!-- 按模块分条 -->\n二、本周工作成果\n三、下周工作计划\n"
	customBaseline := renderReportTemplate(customTpl, "研发周报", "2026-12-01", "2026-12-05", "任务 1 项", sections)
	customPrompt := buildReportSynthesisPrompt(true, customTpl, "研发周报", "2026-12-01", "2026-12-05", "任务 1 项", customBaseline, defaultBaseline)

	if strings.Contains(customPrompt, "采用清晰卡片式排版") {
		t.Fatalf("custom template prompt must NOT enforce hardcoded card layout: %s", customPrompt)
	}
	if !strings.Contains(customPrompt, "### KR1 平台交付") || !strings.Contains(customPrompt, "一、本周完成工作") {
		t.Fatalf("custom template prompt must include the custom template structure: %s", customPrompt)
	}
	if !strings.Contains(customPrompt, "Alpha 1.0") || !strings.Contains(customPrompt, "abc12345") || !strings.Contains(customPrompt, "PROJ-101") {
		t.Fatalf("custom template prompt must include full evidence bundle even when template has no {{tasks}}/{{commits}} placeholders: %s", customPrompt)
	}
}
