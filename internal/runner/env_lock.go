// env_lock.go 负责执行引擎的步骤级环境互斥锁桥接、占位符替换以及活跃执行时间预算管理。
// 关键设计边界：
// 1. 等待环境锁排队期间使用父 Context，不消耗 execBudget 的活跃执行超时预算；
// 2. 步骤因人工决策挂起（waiting_input）时通过 keepForHuman 保留环境锁，防止其他任务污染现场；
// 3. single_session 模式下按环境锁边界自动分段，确保无锁步骤自由并发、有锁段严格互斥。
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

// EnvLockCallbacks 将 L1 环境锁协调器（读写锁排队获取与释放）桥接至 runner 执行引擎。
type EnvLockCallbacks struct {
	Acquire func(ctx context.Context, envKey, runID, stage, mode string, onWaiting func(holder domain.EnvLockRecord)) (acquiredKey string, waited time.Duration, err error)
	Release func(ctx context.Context, envKey, runID string)
}

// ResolveStepEnvLockMode 规范化步骤的环境锁模式：shared（共享读锁）或 exclusive（默认独占写锁）。
func ResolveStepEnvLockMode(step domain.WorkflowStep) string {
	switch strings.ToLower(strings.TrimSpace(step.EnvLockMode)) {
	case "shared", "read":
		return "shared"
	default:
		return "exclusive"
	}
}

// ResolveStepEnvLockKey 计算单个步骤规范化后的小写环境锁键；
// 未开启 RequireEnvLock 或无法解析目标环境键时返回空串。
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

// ReplaceEnvPlaceholders 将 Prompt 或命令中的 {env}、{target_env} 占位符替换为实际目标环境名。
func ReplaceEnvPlaceholders(s, targetEnv string) string {
	env := strings.TrimSpace(targetEnv)
	if env == "" || s == "" {
		return s
	}
	out := strings.ReplaceAll(s, "{env}", env)
	out = strings.ReplaceAll(out, "{target_env}", env)
	return out
}

// execBudget 跨步骤/跨分段累计剩余活跃执行时长，使等待环境锁排队的时间不计入任务总超时预算。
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

// Start 创建受 min(剩余总预算, stepTimeoutSec) 约束的子 Context。
// 调用返回的 stop 函数会取消子 Context 并从剩余预算中扣除本次实际活跃耗时（幂等）。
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

// acquireStepEnvLock 在 parentCtx 上阻塞等待获取步骤所需的环境锁（不扣减活跃超时预算）。
// 返回的 release 函数默认释放锁；若传入 keepForHuman=true（如进入 waiting_input 人工挂起）：
//   - 仅 exclusive 独占写锁在人工挂起期间保留，以保护可能已被修改的测试环境现场；
//   - shared 共享读锁在挂起时一律释放，避免只读复现挂起阻塞后续换镜像写锁任务。
func acquireStepEnvLock(
	parentCtx context.Context,
	opts ExecuteOptions,
	envKey, lockMode, stageTitle string,
	onWaiting func(msg string),
) (release func(keepForHuman bool), err error) {
	noop := func(bool) {}
	if envKey == "" || opts.EnvLocks == nil || opts.EnvLocks.Acquire == nil {
		return noop, nil
	}
	mode := "exclusive"
	if strings.EqualFold(strings.TrimSpace(lockMode), "shared") || strings.EqualFold(strings.TrimSpace(lockMode), "read") {
		mode = "shared"
	}
	acquiredKey, _, aerr := opts.EnvLocks.Acquire(parentCtx, envKey, opts.Run.ID, stageTitle, mode, func(holder domain.EnvLockRecord) {
		if onWaiting == nil {
			return
		}
		modeLabel := "独占写锁"
		if mode == "shared" {
			modeLabel = "共享读锁"
		}
		holderDesc := holder.HolderRunID
		if len(holder.Holders) > 1 {
			holderDesc = fmt.Sprintf("%d 个并发读任务（如 %s）", len(holder.Holders), holder.HolderRunID)
		} else if holder.HolderTaskTitle != "" {
			holderDesc = fmt.Sprintf("%s（%s）", holder.HolderRunID, truncateLine(holder.HolderTaskTitle, 36))
		}
		if holderDesc == "" {
			holderDesc = "其他任务"
		}
		if holder.HolderStatus == "waiting_input" {
			onWaiting(fmt.Sprintf("等待环境%s：%s（当前由 %s 挂起持有）", modeLabel, envKey, holderDesc))
		} else {
			onWaiting(fmt.Sprintf("等待环境%s：%s（当前由 %s 持有）", modeLabel, envKey, holderDesc))
		}
	})
	if aerr != nil {
		return noop, aerr
	}
	var once sync.Once
	return func(keepForHuman bool) {
		if (keepForHuman && mode == "exclusive") || acquiredKey == "" || opts.EnvLocks == nil || opts.EnvLocks.Release == nil {
			return
		}
		once.Do(func() {
			opts.EnvLocks.Release(context.Background(), acquiredKey, opts.Run.ID)
		})
	}, nil
}

type singleSessionSegment struct {
	EnvKey      string
	EnvLockMode string
	StartIdx    int // 0-based index into execSteps / outcome.Stages
	Steps       []domain.WorkflowStep
}

// partitionSingleSessionSegments 按相邻步骤的环境锁键及锁模式（shared/exclusive）将执行步骤切分为若干连续分段，
// 避免在无需锁的前后置步骤期间占用环境，也确保共享读段与独占写段按需独立加解锁。
func partitionSingleSessionSegments(execSteps []domain.WorkflowStep, targetEnv string) ([]singleSessionSegment, bool) {
	if len(execSteps) == 0 {
		return nil, false
	}
	hasAnyLock := false
	var segs []singleSessionSegment
	for i, st := range execSteps {
		key := ResolveStepEnvLockKey(st, targetEnv)
		mode := ""
		if key != "" {
			hasAnyLock = true
			mode = ResolveStepEnvLockMode(st)
		}
		if len(segs) > 0 && segs[len(segs)-1].EnvKey == key && segs[len(segs)-1].EnvLockMode == mode {
			segs[len(segs)-1].Steps = append(segs[len(segs)-1].Steps, st)
		} else {
			segs = append(segs, singleSessionSegment{
				EnvKey:      key,
				EnvLockMode: mode,
				StartIdx:    i,
				Steps:       []domain.WorkflowStep{st},
			})
		}
	}
	return segs, hasAnyLock
}
