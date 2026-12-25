package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

type memEnvLock struct {
	mu      sync.Mutex
	holders map[string]string
	waiters map[string][]chan struct{}
}

func newMemEnvLock() *memEnvLock {
	return &memEnvLock{
		holders: map[string]string{},
		waiters: map[string][]chan struct{}{},
	}
}

func (m *memEnvLock) callbacks() *EnvLockCallbacks {
	return &EnvLockCallbacks{
		Acquire: func(ctx context.Context, envKey, runID, stage, mode string, onWaiting func(holder domain.EnvLockRecord)) (string, time.Duration, error) {
			start := time.Now()
			for {
				m.mu.Lock()
				cur, held := m.holders[envKey]
				if !held || cur == runID {
					m.holders[envKey] = runID
					m.mu.Unlock()
					return envKey, time.Since(start), nil
				}
				ch := make(chan struct{}, 1)
				m.waiters[envKey] = append(m.waiters[envKey], ch)
				m.mu.Unlock()
				if onWaiting != nil {
					onWaiting(domain.EnvLockRecord{EnvKey: envKey, HolderRunID: cur})
				}
				select {
				case <-ctx.Done():
					return "", time.Since(start), ctx.Err()
				case <-ch:
				}
			}
		},
		Release: func(_ context.Context, envKey, runID string) {
			m.mu.Lock()
			if m.holders[envKey] == runID {
				delete(m.holders, envKey)
				if q := m.waiters[envKey]; len(q) > 0 {
					ch := q[0]
					m.waiters[envKey] = q[1:]
					select {
					case ch <- struct{}{}:
					default:
					}
				}
			}
			m.mu.Unlock()
		},
	}
}

func (m *memEnvLock) holder(envKey string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.holders[envKey]
}

func TestEnvLockPerStepConcurrencyAndWaitExcludedFromTimeout(t *testing.T) {
	lockMgr := newMemEnvLock()
	var step1InFlight, step1MaxInFlight int32
	var step2InFlight, step2MaxInFlight int32
	var step1Barrier sync.WaitGroup
	step1Barrier.Add(2)

	// Helper script: echoes step marker and sleeps briefly; coordinates overlap via touch files
	tmpDir := t.TempDir()
	markerFile := filepath.Join(tmpDir, "step1_ready")
	scriptPath := filepath.Join(tmpDir, "mock-cli.sh")
	script := `#!/bin/sh
prompt="$1"
case "$prompt" in
  *"STEP_ONE"*)
    echo "step1 ok"
    ;;
  *"STEP_TWO"*)
    sleep 1
    echo "step2 locked ok"
    ;;
  *)
    echo "step3 ok"
    ;;
esac
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	_ = markerFile

	// Use shell_cmd steps for deterministic timing + atomic tracking via OnStage
	var sawWaitMsg atomic.Bool
	runOne := func(runID string) ExecuteOutcome {
		var inStep1, inStep2 atomic.Bool
		return Execute(context.Background(), ExecuteOptions{
			Run: domain.AutoRun{
				ID: runID,
				Contract: domain.RunContract{
					WorkspaceMode:     "readonly",
					StepExecutionMode: "per_step",
					TargetEnv:         "staging-a",
					TimeoutSec:        2, // tight budget (2s): run 2 waits ~1.1s for lock + runs ~1.1s -> MUST NOT timeout!
					Steps: []domain.WorkflowStep{
						{ID: "s1", Name: "前置无锁步骤", Kind: "shell_cmd", Commands: []string{"sleep 0.3 && echo step1-{env}"}, Enabled: true},
						{ID: "s2", Name: "环境部署验收", Kind: "shell_cmd", Commands: []string{"sleep 1.1 && echo step2-{env}"}, RequireEnvLock: true, Enabled: true},
						{ID: "s3", Name: "后置收尾", Kind: "shell_cmd", Commands: []string{"echo step3"}, Enabled: true},
					},
				},
			},
			Template: domain.WorkflowTemplate{ID: "custom", Name: "test", WorkspaceMode: "readonly"},
			Runner:   domain.AgentRunner{Driver: "generic_cli", CommandTemplate: scriptPath + ` "{prompt}"`},
			EnvLocks: lockMgr.callbacks(),
			OnStage: func(st domain.AutoRunStage) {
				if strings.Contains(st.Summary, "staging-a") && strings.Contains(st.Summary, "等待环境") {
					sawWaitMsg.Store(true)
				}
				if st.Seq == 1 {
					if st.Status == "running" && inStep1.CompareAndSwap(false, true) {
						v := atomic.AddInt32(&step1InFlight, 1)
						for {
							cur := atomic.LoadInt32(&step1MaxInFlight)
							if v <= cur || atomic.CompareAndSwapInt32(&step1MaxInFlight, cur, v) {
								break
							}
						}
					} else if st.Status == "passed" && inStep1.CompareAndSwap(true, false) {
						atomic.AddInt32(&step1InFlight, -1)
					}
				}
				if st.Seq == 2 {
					if st.Status == "running" && strings.Contains(st.Summary, "已获取环境锁") && inStep2.CompareAndSwap(false, true) {
						v := atomic.AddInt32(&step2InFlight, 1)
						for {
							cur := atomic.LoadInt32(&step2MaxInFlight)
							if v <= cur || atomic.CompareAndSwapInt32(&step2MaxInFlight, cur, v) {
								break
							}
						}
					} else if st.Status == "passed" && inStep2.CompareAndSwap(true, false) {
						atomic.AddInt32(&step2InFlight, -1)
					}
				}
			},
		})
	}
	_ = step1Barrier

	var wg sync.WaitGroup
	var out1, out2 ExecuteOutcome
	wg.Add(2)
	go func() { defer wg.Done(); out1 = runOne("run-a") }()
	go func() { defer wg.Done(); out2 = runOne("run-b") }()
	wg.Wait()

	if out1.Status != "succeeded" || out2.Status != "succeeded" {
		t.Fatalf("expected both runs succeeded (wait time excluded from timeout), got out1=(%s,%s) out2=(%s,%s)",
			out1.Status, out1.ErrorMsg, out2.Status, out2.ErrorMsg)
	}
	if atomic.LoadInt32(&step1MaxInFlight) < 2 {
		t.Fatalf("expected unlocked step 1 to overlap concurrently (max>=2), got %d", step1MaxInFlight)
	}
	if atomic.LoadInt32(&step2MaxInFlight) != 1 {
		t.Fatalf("expected locked step 2 strictly mutually exclusive (max==1), got %d", step2MaxInFlight)
	}
	if !sawWaitMsg.Load() {
		t.Fatalf("expected second run to emit waiting-for-env-lock status message")
	}
	if h := lockMgr.holder("staging-a"); h != "" {
		t.Fatalf("expected env lock released after runs finished, still held by %q", h)
	}
}

func TestEnvLockSegmentedSingleSessionAndWaitingInputRetention(t *testing.T) {
	lockMgr := newMemEnvLock()
	tmpDir := t.TempDir()
	logFile := filepath.Join(tmpDir, "prompts.log")
	scriptPath := filepath.Join(tmpDir, "mock-agent.sh")
	script := `#!/bin/sh
prompt="$1"
printf "===CALL===\n%s\n" "$prompt" >> "` + logFile + `"
case "$prompt" in
  *"触发挂起"*)
    echo "[[STEP_START:3]]"
    echo "镜像已部署至测试机"
    echo "[[NEED_DECISION]]"
    echo "问题：请确认测试机页面显示是否符合预期？"
    echo "[[/NEED_DECISION]]"
    ;;
  *"独占环境锁"*)
    echo "[[STEP_START:3]]"
    echo "已在目标环境完成部署与验证"
    echo "[[STEP_DONE:3:passed]] 镜像验收通过"
    ;;
  *"步骤 4"*)
    echo "[[STEP_START:4]]"
    echo "已回写工单备注"
    echo "[[STEP_DONE:4:passed]] 备注已更新"
    ;;
  *)
    echo "[[STEP_START:1]]"
    echo "[[STEP_DONE:1:passed]] 读取工单完成"
    echo "[[STEP_START:2]]"
    echo "已完成代码修改与本地验证"
    echo "[[STEP_DONE:2:passed]] 代码修改完成"
    ;;
esac
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}

	steps := []domain.WorkflowStep{
		{ID: "s1", Name: "读工单", Kind: "agent_prompt", Prompt: "读取工单", Enabled: true},
		{ID: "s2", Name: "改代码", Kind: "agent_prompt", Prompt: "修复问题", Enabled: true},
		{ID: "s3", Name: "镜像部署验收", Kind: "agent_prompt", Prompt: "部署到 {env} 并验收", RequireEnvLock: true, Enabled: true},
		{ID: "s4", Name: "更新备注", Kind: "agent_prompt", Prompt: "更新工单备注", Enabled: true},
	}

	// 1. Normal segmented single_session run: 3 segments ([s1,s2], [s3 locked], [s4]), lock released at end
	out := Execute(context.Background(), ExecuteOptions{
		Run: domain.AutoRun{
			ID: "run-seg-1",
			Contract: domain.RunContract{
				WorkspaceMode:     "readonly",
				StepExecutionMode: "single_session",
				TargetEnv:         "env-66",
				TimeoutSec:        60,
				Steps:             steps,
			},
		},
		Template: domain.WorkflowTemplate{ID: "custom", Name: "bugfix", WorkspaceMode: "readonly"},
		Runner:   domain.AgentRunner{Driver: "generic_cli", CommandTemplate: scriptPath + ` "{prompt}"`},
		EnvLocks: lockMgr.callbacks(),
	})
	if out.Status != "succeeded" {
		t.Fatalf("expected segmented single_session succeeded, got %s (%s)", out.Status, out.ErrorMsg)
	}
	if h := lockMgr.holder("env-66"); h != "" {
		t.Fatalf("expected env-66 lock released after completion, still held by %q", h)
	}
	rawLog, _ := os.ReadFile(logFile)
	if strings.Count(string(rawLog), "===CALL===") != 3 {
		t.Fatalf("expected 3 segmented CLI invocations ([1..2], [3], [4]), got %d", strings.Count(string(rawLog), "===CALL==="))
	}
	if !strings.Contains(string(rawLog), "前序阶段已完成进展快照") || !strings.Contains(string(rawLog), "部署到 env-66 并验收") {
		t.Fatalf("expected prior segment summary and {env} substitution in locked segment prompt")
	}

	// 2. waiting_input inside locked segment MUST retain the env lock
	stepsPause := append([]domain.WorkflowStep(nil), steps...)
	stepsPause[2].Prompt = "部署到 {env} 后触发挂起"
	outPause := Execute(context.Background(), ExecuteOptions{
		Run: domain.AutoRun{
			ID: "run-seg-pause",
			Contract: domain.RunContract{
				WorkspaceMode:     "readonly",
				StepExecutionMode: "single_session",
				TargetEnv:         "env-66",
				TimeoutSec:        60,
				Steps:             stepsPause,
			},
		},
		Template: domain.WorkflowTemplate{ID: "custom", Name: "bugfix", WorkspaceMode: "readonly"},
		Runner:   domain.AgentRunner{Driver: "generic_cli", CommandTemplate: scriptPath + ` "{prompt}"`},
		EnvLocks: lockMgr.callbacks(),
	})
	if outPause.Status != "waiting_input" {
		t.Fatalf("expected waiting_input, got %s (%s)", outPause.Status, outPause.ErrorMsg)
	}
	if h := lockMgr.holder("env-66"); h != "run-seg-pause" {
		t.Fatalf("expected env-66 lock retained by run-seg-pause during waiting_input, got %q", h)
	}
}
