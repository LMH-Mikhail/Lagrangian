package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

func TestClassifyExecutionError(t *testing.T) {
	cases := []struct {
		errMsg string
		out    string
		want   string
	}{
		{"exit status 3: RESOURCE_EXHAUSTED (code 429): Individual quota reached", "", FailureQuotaExhausted},
		{"exit status 1: ERROR: Your access token could not be refreshed", "", FailureAuthExpired},
		{"inactivity_timeout: 连续 600s 无输出", "", FailureInactivityTimeout},
		{"执行超时（上限 1500s）", "", FailureStepTimeout},
		{"connection reset by peer", "", FailureNetworkError},
		{"upstream API returned status 503 overloaded_error", "", FailureNetworkError},
		{"stream disconnected: socket hang up", "", FailureNetworkError},
		{"exit status 1: compile error in main.go", "", FailureExecutionError},
	}
	for _, tc := range cases {
		if got := ClassifyExecutionError(tc.errMsg, tc.out); got != tc.want {
			t.Errorf("ClassifyExecutionError(%q) = %q, want %q", tc.errMsg, got, tc.want)
		}
	}
	if !ShouldFailoverRunner(FailureQuotaExhausted) || !ShouldFailoverRunner(FailureAuthExpired) {
		t.Fatalf("quota and auth failures should trigger runner failover")
	}
	if !ShouldAutoRetry(FailureInactivityTimeout) || !ShouldAutoRetry(FailureNetworkError) {
		t.Fatalf("inactivity and network failures should trigger auto retry")
	}
	if got := RetryBackoffDuration(FailureNetworkError, 1); got != 5*time.Second {
		t.Fatalf("expected 5s network backoff for attempt 1, got %s", got)
	}
	if got := RetryBackoffDuration(FailureNetworkError, 2); got != 15*time.Second {
		t.Fatalf("expected 15s network backoff for attempt 2, got %s", got)
	}
	if got := RetryBackoffDuration(FailureNetworkError, 4); got != 30*time.Second {
		t.Fatalf("expected capped 30s network backoff, got %s", got)
	}
	if got := RetryBackoffDuration(FailureInactivityTimeout, 1); got != 3*time.Second {
		t.Fatalf("expected 3s inactivity backoff for attempt 1, got %s", got)
	}
}

func TestStreamCollectorParsesCodexJSONL(t *testing.T) {
	var capturedSID string
	var events []domain.AutoRunEvent
	col := NewStreamCollector("run-1", "step-1", func(sid string) {
		capturedSID = sid
	}, func(ev domain.AutoRunEvent) {
		events = append(events, ev)
	})

	lines := strings.Join([]string{
		`{"type":"thread.started","thread_id":"019c-session-abc"}`,
		`{"type":"item.started","item":{"type":"command_execution","command":"go test ./...","status":"in_progress"}}`,
		`{"type":"item.completed","item":{"type":"command_execution","command":"go test ./...","status":"completed","exit_code":0,"aggregated_output":"PASS"}}`,
		`{"type":"item.completed","item":{"type":"file_change","changes":[{"path":"main.go","kind":"update"}]}}`,
		`{"type":"item.completed","item":{"type":"agent_message","text":"All checks passed cleanly."}}`,
	}, "\n") + "\n"

	col.WriteChunk([]byte(lines))
	col.Flush()

	if capturedSID != "019c-session-abc" || col.SessionID() != "019c-session-abc" {
		t.Fatalf("expected session id 019c-session-abc, got %q", capturedSID)
	}
	if !col.SawJSON() {
		t.Fatalf("expected SawJSON=true")
	}
	if col.FinalText() != "All checks passed cleanly." {
		t.Fatalf("unexpected FinalText: %q", col.FinalText())
	}
	if len(events) != 5 {
		t.Fatalf("expected 5 parsed events, got %d", len(events))
	}
}

func TestBuildNativeResumeArgsCodex(t *testing.T) {
	r := domain.AgentRunner{Driver: "codex_cli"}
	baseArgs := []string{"exec", "--sandbox", "danger-full-access", "-c", "approval_policy=never", "-C", "/tmp/wt", "old prompt"}
	resumed, ok := BuildNativeResumeArgs(r, "codex-custom", baseArgs, "sid-123", "new prompt")
	if !ok {
		t.Fatalf("expected codex resume args to be constructed")
	}
	joined := strings.Join(resumed, " ")
	for _, want := range []string{"exec resume", "--json", "--skip-git-repo-check", "--dangerously-bypass-approvals-and-sandbox", "sid-123", "new prompt"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("resume args missing %q: %v", want, resumed)
		}
	}
	if strings.Contains(joined, "-C") || strings.Contains(joined, "old prompt") {
		t.Fatalf("resume args should drop -C and old prompt: %v", resumed)
	}
}

func TestInactivityWatchdogKillsHungProcessGroup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix pgid test")
	}
	r := domain.AgentRunner{
		Driver:          "generic_cli",
		CommandTemplate: `sh -c "sleep 30"`,
	}
	start := time.Now()
	_, err := invokeAgentCLIV2(context.Background(), cliInvokeOptions{
		Runner:            r,
		Prompt:            "noop",
		InactivityTimeout: 400 * time.Millisecond,
	})
	elapsed := time.Since(start)
	if !errors.Is(err, ErrInactivityTimeout) {
		t.Fatalf("expected ErrInactivityTimeout, got %v", err)
	}
	if elapsed > 6*time.Second {
		t.Fatalf("expected hung process killed promptly by watchdog, took %s", elapsed)
	}
}

func TestSteerInterruptsRunningProcessCleanly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix pgid test")
	}
	r := domain.AgentRunner{
		Driver:          "generic_cli",
		CommandTemplate: `sh -c "sleep 30"`,
	}
	steerCh := make(chan domain.AutoRunSteer, 1)
	go func() {
		time.Sleep(250 * time.Millisecond)
		steerCh <- domain.AutoRunSteer{ID: "steer-1", Message: "switch approach"}
	}()
	start := time.Now()
	res, err := invokeAgentCLIV2(context.Background(), cliInvokeOptions{
		Runner:            r,
		Prompt:            "noop",
		InactivityTimeout: 10 * time.Second,
		SteerCh:           steerCh,
	})
	if !errors.Is(err, ErrSteerRequested) || res.SteerRequested == nil || res.SteerRequested.ID != "steer-1" {
		t.Fatalf("expected ErrSteerRequested with steer-1, got res=%+v err=%v", res, err)
	}
	if time.Since(start) > 6*time.Second {
		t.Fatalf("steer interrupt took too long: %s", time.Since(start))
	}
}

func TestParsePSCPUTimeMillis(t *testing.T) {
	cases := []struct {
		raw  string
		want int64
	}{
		{"0:00.12", 120},
		{"2:19.87", 139870},
		{"01:02:03", 3723000},
		{"1-00:00:05", 86405000},
	}
	for _, tc := range cases {
		got, ok := parsePSCPUTimeMillis(tc.raw)
		if !ok || got != tc.want {
			t.Fatalf("parsePSCPUTimeMillis(%q) = (%d, %v), want (%d, true)", tc.raw, got, ok, tc.want)
		}
	}
	sample := "  100 0:01.50\n  200 0:00.20\n  100 0:00.25\n"
	sum, ok := parseProcessGroupCPUMillis(sample, 100)
	if !ok || sum != 1750 {
		t.Fatalf("parseProcessGroupCPUMillis = (%d, %v), want (1750, true)", sum, ok)
	}
}

func TestInactivityWatchdogExtendsGraceForActiveCPU(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix pgid test")
	}
	// Burn CPU silently for ~900ms then print DONE. With InactivityTimeout=600ms,
	// active CPU delta should grant grace up to 1200ms and allow clean completion.
	pyScript := filepath.Join(t.TempDir(), "burn.py")
	if err := os.WriteFile(pyScript, []byte("import time\nend = time.time() + 0.9\nwhile time.time() < end:\n    sum(range(1000))\nprint('DONE')\n"), 0o644); err != nil {
		t.Fatalf("write burn.py: %v", err)
	}
	r := domain.AgentRunner{
		Driver:          "generic_cli",
		CommandTemplate: "python3 " + pyScript,
	}
	var mu sync.Mutex
	var events []domain.AutoRunEvent
	res, err := invokeAgentCLIV2(context.Background(), cliInvokeOptions{
		Runner:            r,
		RunID:             "run-cpu-grace",
		Stage:             "1. step",
		Prompt:            "noop",
		InactivityTimeout: 600 * time.Millisecond,
		OnEvent: func(ev domain.AutoRunEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("expected active CPU process to finish within grace window, got err=%v out=%q", err, res.Output)
	}
	if !strings.Contains(res.Output, "DONE") {
		t.Fatalf("expected DONE output, got %q", res.Output)
	}
	mu.Lock()
	sawGrace := false
	for _, ev := range events {
		if strings.Contains(ev.Title, "静默宽限延展") {
			sawGrace = true
		}
	}
	mu.Unlock()
	if !sawGrace {
		t.Fatalf("expected grace extension event, got events=%+v", events)
	}
}

func TestPerStepSessionIsolationAndArtifactsPersistence(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell mock test")
	}
	tmp := t.TempDir()
	wtBase := filepath.Join(tmp, "worktrees")
	countFile := filepath.Join(tmp, "count.txt")
	logDir := filepath.Join(tmp, "invocations")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatalf("mkdir invocations: %v", err)
	}
	scriptPath := filepath.Join(tmp, "mock-codex")
	script := `#!/bin/sh
echo x >> "` + countFile + `"
STEP_NUM=$(wc -l < "` + countFile + `" | tr -d ' ')
printf '%s' "$*" > "` + logDir + `/inv-${STEP_NUM}.txt"
echo "{\"type\":\"thread.started\",\"thread_id\":\"sess-${STEP_NUM}\"}"
echo "{\"type\":\"item.completed\",\"item\":{\"id\":\"m-${STEP_NUM}\",\"type\":\"agent_message\",\"text\":\"Step ${STEP_NUM} full markdown output\"}}"
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock script: %v", err)
	}

	outcome := Execute(context.Background(), ExecuteOptions{
		Run: domain.AutoRun{
			ID: "run-isolate-test",
			Contract: domain.RunContract{
				Goal:              "Verify per-step session isolation and artifacts",
				WorkspaceMode:     "readonly",
				StepExecutionMode: "per_step",
				TimeoutSec:        60,
				Steps: []domain.WorkflowStep{
					{ID: "s1", Name: "阶段一", Kind: "agent_prompt", Prompt: "Step 1 prompt", Enabled: true},
					{ID: "s2", Name: "阶段二", Kind: "agent_prompt", Prompt: "Step 2 prompt", Enabled: true},
					{ID: "s3", Name: "阶段三", Kind: "agent_prompt", Prompt: "Step 3 prompt", SessionMode: "reuse", Enabled: true},
				},
			},
		},
		Template: domain.WorkflowTemplate{
			ID:            "custom",
			Name:          "Custom Readonly",
			WorkspaceMode: "readonly",
		},
		Runner: domain.AgentRunner{
			ID:              "r-mock",
			Name:            "MockCodex",
			Driver:          "codex_cli",
			CommandTemplate: scriptPath + ` exec -C {worktree} "{prompt}"`,
		},
		WorktreeBaseDir: wtBase,
	})
	if outcome.Status != "succeeded" {
		t.Fatalf("expected succeeded, got status=%s err=%s", outcome.Status, outcome.ErrorMsg)
	}

	readInv := func(n string) string {
		b, err := os.ReadFile(filepath.Join(logDir, "inv-"+n+".txt"))
		if err != nil {
			t.Fatalf("read inv-%s.txt: %v", n, err)
		}
		return string(b)
	}
	inv1, inv2, inv3 := readInv("1"), readInv("2"), readInv("3")
	// Step 1: fresh session (no resume) and -C must receive non-empty run-artifacts dir (never empty "")
	if strings.Contains(inv1, " resume ") {
		t.Fatalf("step 1 should not use resume: %s", inv1)
	}
	artDir := filepath.Join(tmp, "run-artifacts", "run-isolate-test")
	if !strings.Contains(inv1, "-C "+artDir) {
		t.Fatalf("no-repo step 1 must pass non-empty artifacts dir to -C, got: %s", inv1)
	}
	// Step 2: default fresh session in per_step mode (must NOT resume sess-1), and must see step-01.md in prompt
	if strings.Contains(inv2, " resume ") {
		t.Fatalf("step 2 (default fresh) must not resume step 1 session: %s", inv2)
	}
	if !strings.Contains(inv2, "step-01.md") {
		t.Fatalf("step 2 prompt must reference persisted step-01.md: %s", inv2)
	}
	// Step 3: explicit session_mode=reuse MUST resume sess-2 and see both step-01.md & step-02.md
	if !strings.Contains(inv3, "resume") || !strings.Contains(inv3, "sess-2") {
		t.Fatalf("step 3 (reuse) must resume sess-2: %s", inv3)
	}
	if !strings.Contains(inv3, "step-01.md") || !strings.Contains(inv3, "step-02.md") {
		t.Fatalf("step 3 prompt must reference persisted step-01.md and step-02.md: %s", inv3)
	}

	// Verify artifacts files were persisted cleanly outside any git repo
	for _, fn := range []string{"step-01.md", "step-02.md", "step-03.md", "INDEX.md"} {
		if _, err := os.Stat(filepath.Join(artDir, fn)); err != nil {
			t.Fatalf("expected artifact %s in %s: %v", fn, artDir, err)
		}
	}
}
