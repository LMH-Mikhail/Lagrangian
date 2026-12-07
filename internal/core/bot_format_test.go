package core

import (
	"strings"
	"testing"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

func TestBotMarkdownFormatters(t *testing.T) {
	start := time.Date(2026, 12, 2, 3, 29, 25, 0, time.UTC)
	end := time.Date(2026, 12, 2, 4, 19, 10, 0, time.UTC)

	// 1. Auto-run succeeded with multi-branch repo deliverables
	runOK := domain.AutoRun{
		ID:            "run-af6de3c6",
		TaskTitle:     "Alpha 5.7 日志中心缺陷修复",
		TemplateID:    "bugfix",
		TemplateName:  "缺陷修复",
		ExecutionMode: "local_runner",
		Status:        "succeeded",
		StartedAt:     &start,
		Contract: domain.RunContract{
			Goal: "[PROJ-1474] PROJ-1474、1475缺陷修复",
			Repos: []domain.RunRepoTarget{
				{
					RepoName: "web-app",
					BranchResults: []domain.RunBranchResult{
						{Branch: "fix/PROJ-1474", CommitSHA: "65a2ffdf3d52", DiffSummary: "2 files changed, 225 insertions(+), 2 deletions(-)"},
						{Branch: "fix/PROJ-1475", CommitSHA: "90a486ccb102", DiffSummary: "2 files changed, 284 insertions(+), 3 deletions(-)"},
					},
				},
			},
		},
	}
	title, md := formatAutoRunNotificationMD(runOK, end)
	if !strings.Contains(title, "✅ 自动执行完成") || !strings.HasPrefix(md, "### ✅ 自动执行完成") {
		t.Fatalf("expected structured header in auto-run MD, title=%q md=\n%s", title, md)
	}
	for _, want := range []string{"已通过", "49m 45s", "本机直跑", "fix/PROJ-1474", "65a2ffdf", "fix/PROJ-1475", "90a486cc"} {
		if !strings.Contains(md, want) {
			t.Fatalf("expected %q in auto-run MD, got:\n%s", want, md)
		}
	}
	if strings.Contains(md, "local_runner") || strings.Contains(md, "succeeded") {
		t.Fatalf("expected localized Chinese labels instead of raw enums, got:\n%s", md)
	}

	// 2. Auto-run failed with error callout
	runFail := runOK
	runFail.Status = "failed"
	runFail.ErrorMsg = "单次会话执行失败: signal: terminated"
	_, failMD := formatAutoRunNotificationMD(runFail, end)
	if !strings.HasPrefix(failMD, "### ❌ 自动执行已熔断") || !strings.Contains(failMD, "**异常原因**\n> 单次会话执行失败") {
		t.Fatalf("expected failed callout block, got:\n%s", failMD)
	}

	// 3. Single decision card
	dec := domain.AutoRunDecision{
		ShortCode: "D12",
		StageName: "1. 单次会话连续执行",
		Question:  "是否按两张独立分支方案继续？",
		Options:   []string{"确认继续", "调整方案"},
	}
	_, decMD := formatSingleDecisionMD(runOK, dec)
	for _, want := range []string{"### 🔔 待人工决策 `D12`", "**需确认问题**\n> 是否按两张独立分支方案继续？", "1. 确认继续", "/decide D12"} {
		if !strings.Contains(decMD, want) {
			t.Fatalf("expected %q in decision MD, got:\n%s", want, decMD)
		}
	}

	// 4. Deferred decision digest
	_, digMD := formatDeferredDecisionDigestMD([]domain.AutoRunDecision{
		{ShortCode: "D1", TaskTitle: "任务A", StageName: "步骤1", Question: "问题A", Options: []string{"选项1"}},
		{ShortCode: "D2", TaskTitle: "任务B", StageName: "步骤2", Question: "问题B"},
	})
	if !strings.HasPrefix(digMD, "### 🔔 待决策问题汇总（共 2 项）") || !strings.Contains(digMD, "**[D1] 任务A**") || !strings.Contains(digMD, "**[D2] 任务B**") {
		t.Fatalf("unexpected deferred digest MD:\n%s", digMD)
	}

	// 5. Headless header guard
	if got := ensureBotMessageHeader("巡检通知", "- 条目1"); !strings.HasPrefix(got, "### 巡检通知\n\n- 条目1") {
		t.Fatalf("expected header prepended, got %q", got)
	}
	if got := ensureBotMessageHeader("标题", "### 已有标题\n内容"); got != "### 已有标题\n内容" {
		t.Fatalf("expected existing heading preserved, got %q", got)
	}
}
