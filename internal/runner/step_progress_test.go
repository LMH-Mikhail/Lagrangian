package runner

import (
	"strings"
	"testing"
)

func TestStepProgressMarkersAndMarkdownExtraction(t *testing.T) {
	raw := `[[STEP_START:1]]
reading issue details...
[[STEP_DONE:1:passed]] 已提取 PROJ-1489 复现条件与验收标准
[[STEP_START:2]]
reproducing...
[[STEP_DONE:2:passed]] 已定位问题仓库 backend-svc (match_path VARCHAR(256) 溢出)
[[STEP_START:3]]
creating branch...
[[STEP_DONE:3:skipped]] 无需修改 web-app

PROJ-1489 已完成修复、推送与验收。

## 步骤 1：读取工单
- 工单描述：日志分析接口 500

## 步骤 2：复现定位
- backend-svc 中 match_path 列长度超限

## 步骤 3：分支说明
- web-app 未创建分支
`

	prog := parseStepMarkers(raw, 3)
	if prog.Done[1].Status != "passed" || !strings.Contains(prog.Done[1].Summary, "PROJ-1489") {
		t.Fatalf("unexpected step 1 marker: %+v", prog.Done[1])
	}
	if prog.Done[2].Status != "passed" || !strings.Contains(prog.Done[2].Summary, "backend-svc") {
		t.Fatalf("unexpected step 2 marker: %+v", prog.Done[2])
	}
	if prog.Done[3].Status != "skipped" {
		t.Fatalf("expected step 3 skipped, got %+v", prog.Done[3])
	}

	cleaned := stripStepMarkers(raw)
	if strings.Contains(cleaned, "[[STEP_START:") || strings.Contains(cleaned, "[[STEP_DONE:") {
		t.Fatalf("expected markers stripped, got:\n%s", cleaned)
	}

	secs := extractStepSectionsFromMarkdown(cleaned, 3)
	if len(secs) != 3 {
		t.Fatalf("expected 3 extracted markdown sections, got %+v", secs)
	}
	if !strings.Contains(secs[2].Summary, "backend-svc") {
		t.Fatalf("expected step 2 summary from markdown body, got %+v", secs[2])
	}

	// Plain numbered format (like historical PROJ-1489 output)
	plainMD := `已完成修复。

1. 真实复现

- 最近一天 HTTP 500

2. 失败测试

- 新增列类型单测
`
	plainSecs := extractStepSectionsFromMarkdown(plainMD, 2)
	if len(plainSecs) != 2 || !strings.Contains(plainSecs[1].Summary, "HTTP 500") || !strings.Contains(plainSecs[2].Summary, "新增列类型单测") {
		t.Fatalf("expected plain numbered sections extracted, got %+v", plainSecs)
	}

	// Bullet "- 步骤 k：" format with range (like historical PROJ-1494 output)
	bulletMD := `PROJ-1494 已完成修复。

- 步骤 1–2：已复现并确认根因位于 svc-core。
- 步骤 3：创建分支 fix/PROJ-1494。
- 步骤 4：
  - 添加失败测试并修复排序。

验收截图：
- screenshot.png
`
	bSecs := extractStepSectionsFromMarkdown(bulletMD, 4)
	if len(bSecs) != 4 || !strings.Contains(bSecs[1].Summary, "svc-core") || !strings.Contains(bSecs[2].Summary, "svc-core") || !strings.Contains(bSecs[4].Summary, "失败测试") {
		t.Fatalf("expected bullet step sections extracted, got %+v", bSecs)
	}
}
