package runner

import "testing"

func TestExtractCLIErrorSummarySkipsUnifiedDiffLines(t *testing.T) {
	diffOutput := `diff --git a/Detail.tsx b/Detail.tsx
@@ -170,6 +170,9 @@
+  const {
+    data: allListData,
+    error: allListError,
+  } = useRequest(fetchAll)
codex interrupted cleanly`

	got := extractCLIErrorSummary(diffOutput, 240)
	if got != "codex interrupted cleanly" {
		t.Fatalf("expected non-diff trailing line, got %q", got)
	}

	realErrOutput := `diff --git a/a.go b/a.go
+ error: foo
ERROR: connection refused to upstream`
	if got := extractCLIErrorSummary(realErrOutput, 240); got != "ERROR: connection refused to upstream" {
		t.Fatalf("expected real ERROR line, got %q", got)
	}

	goTestFail := `=== RUN TestDemo
--- FAIL: TestDemo (0.01s)
    demo_test.go:12: error: assertion failed`
	if got := extractCLIErrorSummary(goTestFail, 240); got != "demo_test.go:12: error: assertion failed" {
		t.Fatalf("expected test assertion error line, got %q", got)
	}
}
