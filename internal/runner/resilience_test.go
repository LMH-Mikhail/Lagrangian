package runner

import (
	"context"
	"errors"
	"runtime"
	"strings"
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
