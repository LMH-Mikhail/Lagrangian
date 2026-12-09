package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

// EnvLockCallbacks bridges L1 environment lock coordination into the runner engine.
type EnvLockCallbacks struct {
	Acquire func(ctx context.Context, envKey, runID, stage string, onWaiting func(holder domain.EnvLockRecord)) (acquiredKey string, waited time.Duration, err error)
	Release func(ctx context.Context, envKey, runID string)
}

// ResolveStepEnvLockKey returns the normalized environment lock key for a step,
// or "" if the step does not require an environment lock or no target key can be resolved.
func ResolveStepEnvLockKey(step domain.WorkflowStep, targetEnv string) string {
	if !step.RequireEnvLock {
		return ""
	}
	env := strings.TrimSpace(targetEnv)
	raw := strings.TrimSpace(step.EnvLockKey)
	if raw == "" {
		raw = env
	} else {
		raw = strings.ReplaceAll(raw, "{env}", env)
		raw = strings.ReplaceAll(raw, "{target_env}", env)
	}
	return strings.ToLower(strings.TrimSpace(raw))
}

// ReplaceEnvPlaceholders substitutes {env} and {target_env} placeholders in prompts/commands.
func ReplaceEnvPlaceholders(s, targetEnv string) string {
	env := strings.TrimSpace(targetEnv)
	if env == "" || s == "" {
		return s
	}
	out := strings.ReplaceAll(s, "{env}", env)
	out = strings.ReplaceAll(out, "{target_env}", env)
	return out
}

// execBudget tracks remaining active execution time across steps/segments so time
// spent waiting in an environment lock queue does NOT burn the execution timeout.
type execBudget struct {
	mu        sync.Mutex
	remaining time.Duration
	exhausted bool
}

func newExecBudget(timeoutSec int) *execBudget {
	if timeoutSec <= 0 {
		timeoutSec = 1800
	}
	return &execBudget{
		remaining: time.Duration(timeoutSec) * time.Second,
	}
}

// Start creates a child context bounded by min(remaining budget, stepTimeoutSec).
// Calling the returned stop func cancels the context and deducts elapsed active time.
func (b *execBudget) Start(parentCtx context.Context, stepTimeoutSec int) (context.Context, func()) {
	b.mu.Lock()
	rem := b.remaining
	if rem <= 0 {
		b.exhausted = true
		b.mu.Unlock()
		ctx, cancel := context.WithDeadline(parentCtx, time.Now().Add(-time.Second))
		return ctx, cancel
	}
	dur := rem
	cappedByBudget := true
	if stepTimeoutSec > 0 {
		sd := time.Duration(stepTimeoutSec) * time.Second
		if sd < dur {
			dur = sd
			cappedByBudget = false
		}
	}
	b.mu.Unlock()

	started := time.Now()
	execCtx, cancel := context.WithTimeout(parentCtx, dur)
	var once sync.Once
	stop := func() {
		once.Do(func() {
			timedOut := errors.Is(execCtx.Err(), context.DeadlineExceeded)
			cancel()
			elapsed := time.Since(started)
			b.mu.Lock()
			b.remaining -= elapsed
			if b.remaining <= 0 || (timedOut && cappedByBudget) {
				if b.remaining < 0 {
					b.remaining = 0
				}
				b.exhausted = true
			}
			b.mu.Unlock()
		})
	}
	return execCtx, stop
}

func (b *execBudget) Exhausted(ctxErr error) bool {
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.exhausted
}

// acquireStepEnvLock waits on parentCtx (outside execBudget) until the step's
// environment lock is acquired. The returned release function releases the lock
// unless keepForHuman is true (preserving the lock during waiting_input pauses).
func acquireStepEnvLock(
	parentCtx context.Context,
	opts ExecuteOptions,
	envKey, stageTitle string,
	onWaiting func(msg string),
) (release func(keepForHuman bool), err error) {
	noop := func(bool) {}
	if envKey == "" || opts.EnvLocks == nil || opts.EnvLocks.Acquire == nil {
		return noop, nil
	}
	acquiredKey, _, aerr := opts.EnvLocks.Acquire(parentCtx, envKey, opts.Run.ID, stageTitle, func(holder domain.EnvLockRecord) {
		if onWaiting == nil {
			return
		}
		holderDesc := holder.HolderRunID
		if holder.HolderTaskTitle != "" {
			holderDesc = fmt.Sprintf("%s（%s）", holder.HolderRunID, truncateLine(holder.HolderTaskTitle, 36))
		}
		if holderDesc == "" {
			holderDesc = "其他任务"
		}
		if holder.HolderStatus == "waiting_input" {
			onWaiting(fmt.Sprintf("等待环境锁：%s（当前由 %s 挂起持有）", envKey, holderDesc))
		} else {
			onWaiting(fmt.Sprintf("等待环境锁：%s（当前由 %s 持有）", envKey, holderDesc))
		}
	})
	if aerr != nil {
		return noop, aerr
	}
	var once sync.Once
	return func(keepForHuman bool) {
		if keepForHuman || acquiredKey == "" || opts.EnvLocks == nil || opts.EnvLocks.Release == nil {
			return
		}
		once.Do(func() {
			opts.EnvLocks.Release(context.Background(), acquiredKey, opts.Run.ID)
		})
	}, nil
}

type singleSessionSegment struct {
	EnvKey   string
	StartIdx int // 0-based index into execSteps / outcome.Stages
	Steps    []domain.WorkflowStep
}

func partitionSingleSessionSegments(execSteps []domain.WorkflowStep, targetEnv string) ([]singleSessionSegment, bool) {
	if len(execSteps) == 0 {
		return nil, false
	}
	hasAnyLock := false
	var segs []singleSessionSegment
	for i, st := range execSteps {
		key := ResolveStepEnvLockKey(st, targetEnv)
		if key != "" {
			hasAnyLock = true
		}
		if len(segs) > 0 && segs[len(segs)-1].EnvKey == key {
			segs[len(segs)-1].Steps = append(segs[len(segs)-1].Steps, st)
		} else {
			segs = append(segs, singleSessionSegment{
				EnvKey:   key,
				StartIdx: i,
				Steps:    []domain.WorkflowStep{st},
			})
		}
	}
	return segs, hasAnyLock
}
