// 文件职责：实现自主执行步骤级共享环境互斥锁（EnvLock）的 FIFO 排队、可重入获取与异常释放机制。
// 关键不变量：锁归属状态持久化在 SQLite（支持跨重启检测与清理），等待队列维护在进程内按 FIFO 唤醒，
// 同一 runID 在断点续跑或决策恢复时允许重入已持有的环境锁。

package core

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

// envLockWaiterEntry 表示正在等待某个环境锁的单个运行排队节点。
// notify 使用容量为 1 的缓冲通道，保证锁释放时的非阻塞唤醒信号不会丢失。
type envLockWaiterEntry struct {
	runID     string
	mode      string // "shared" | "exclusive"
	stage     string
	waitingAt time.Time
	notify    chan struct{}
}

// envLockCoordinator 维护按 envKey 分组的进程内 FIFO 等待队列，防止多任务抢锁时出现饥饿。
type envLockCoordinator struct {
	mu      sync.Mutex
	waiters map[string][]*envLockWaiterEntry
}

func (s *Service) envLocks() *envLockCoordinator {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.envLockCoord == nil {
		s.envLockCoord = &envLockCoordinator{
			waiters: map[string][]*envLockWaiterEntry{},
		}
	}
	return s.envLockCoord
}

// signalHeadLocked 唤醒等待队列队首；若队首为共享读锁，则一并唤醒连续的读锁等待者，
// 遇到第一个独占写锁时停止，兼顾并发读吞吐与写锁防饥饿。
func (c *envLockCoordinator) signalHeadLocked(key string) {
	q := c.waiters[key]
	if len(q) == 0 {
		return
	}
	notifyOne := func(w *envLockWaiterEntry) {
		select {
		case w.notify <- struct{}{}:
		default:
		}
	}
	notifyOne(q[0])
	if q[0].mode == "shared" {
		for i := 1; i < len(q) && q[i].mode == "shared"; i++ {
			notifyOne(q[i])
		}
	}
}

// removeWaiterLocked 将指定等待节点移出队列；若移除的是队首，必须接力唤醒新的队首，
// 防止因队首取消/报错导致后续排队任务永久阻塞。
func (c *envLockCoordinator) removeWaiterLocked(key string, entry *envLockWaiterEntry) {
	q := c.waiters[key]
	if len(q) == 0 {
		return
	}
	wasHead := q[0] == entry
	next := q[:0]
	for _, w := range q {
		if w != entry {
			next = append(next, w)
		}
	}
	if len(next) == 0 {
		delete(c.waiters, key)
	} else {
		c.waiters[key] = next
		if wasHead {
			c.signalHeadLocked(key)
		}
	}
}

// AcquireEnvLock 按读写锁公平队列顺序为指定 envKey 获取步骤级环境锁：
//   - mode="shared"（共享读锁）：无独占写锁持有者且队首无独占写锁等待者时可多任务并发持有；
//   - mode="exclusive"（默认独占写锁）：与所有读锁及写锁严格互斥；
//   - 同一 runID 重复申请时允许重入并立即成功（适配断点续跑或同运行多步复用）；
//   - 等待过程响应 ctx 取消，并通过 2s 兜底轮询感知外部强制释放或陈旧锁清理。
func (s *Service) AcquireEnvLock(
	ctx context.Context,
	envKey, runID, stage, mode string,
	onWaiting func(holder domain.EnvLockRecord),
) (string, time.Duration, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return "", 0, err
	}
	key := storage.NormalizeEnvLockKey(envKey)
	reqMode := storage.NormalizeEnvLockMode(mode)
	runID = strings.TrimSpace(runID)
	stage = strings.TrimSpace(stage)
	if key == "" {
		return "", 0, nil
	}
	if runID == "" {
		return "", 0, fmt.Errorf("%w: run_id 不能为空", ErrValidation)
	}

	coord := s.envLocks()
	waitStart := time.Now()
	var waiter *envLockWaiterEntry
	lastNotifiedHolder := ""

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		coord.mu.Lock()
		q := coord.waiters[key]

		// Determine if this request is eligible to attempt acquisition without starving queued writers.
		canAttempt := len(q) == 0
		if !canAttempt {
			if waiter != nil {
				if q[0] == waiter {
					canAttempt = true
				} else if reqMode == "shared" {
					allLeadingShared := true
					for _, w := range q {
						if w == waiter {
							break
						}
						if w.mode != "shared" {
							allLeadingShared = false
							break
						}
					}
					canAttempt = allLeadingShared
				}
			} else if reqMode == "shared" {
				hasQueuedExclusive := false
				for _, w := range q {
					if w.mode != "shared" {
						hasQueuedExclusive = true
						break
					}
				}
				canAttempt = !hasQueuedExclusive
			}
		}
		if !canAttempt {
			// Still allow re-entrant acquisition if we already hold the lock in DB
			if cur, gerr := store.GetEnvLock(ctx, key); gerr == nil && envLockRecordHasHolder(cur, runID) {
				canAttempt = true
			}
		}

		var (
			acquired bool
			holder   domain.EnvLockRecord
			aerr     error
		)
		if canAttempt {
			acquired, holder, aerr = store.TryAcquireEnvLock(ctx, key, runID, stage, reqMode)
		} else {
			holder, _ = store.GetEnvLock(ctx, key)
		}
		if aerr != nil {
			if waiter != nil {
				coord.removeWaiterLocked(key, waiter)
			}
			coord.mu.Unlock()
			return "", time.Since(waitStart), aerr
		}
		if acquired {
			if waiter != nil {
				coord.removeWaiterLocked(key, waiter)
			}
			// If a shared lock succeeded and more leading shared waiters remain, wake them too.
			if reqMode == "shared" {
				coord.signalHeadLocked(key)
			}
			coord.mu.Unlock()
			return key, time.Since(waitStart), nil
		}

		// Not acquired: enqueue as FIFO waiter if not already queued
		if waiter == nil {
			waiter = &envLockWaiterEntry{
				runID:     runID,
				mode:      reqMode,
				stage:     stage,
				waitingAt: time.Now().UTC(),
				notify:    make(chan struct{}, 1),
			}
			coord.waiters[key] = append(coord.waiters[key], waiter)
		}
		coord.mu.Unlock()

		if onWaiting != nil {
			sig := holder.HolderRunID + "|" + holder.LockMode + fmt.Sprintf("|%d", len(holder.Holders))
			if lastNotifiedHolder == "" || sig != lastNotifiedHolder {
				lastNotifiedHolder = sig
				onWaiting(holder)
			}
		}

		select {
		case <-ctx.Done():
			coord.mu.Lock()
			coord.removeWaiterLocked(key, waiter)
			coord.mu.Unlock()
			return "", time.Since(waitStart), ctx.Err()
		case <-waiter.notify:
		case <-ticker.C:
		}
	}
}

// ReleaseEnvLock 释放指定 runID 持有的单个环境锁，并在实际释放后唤醒该锁的下一个 FIFO 队首等待者。
func (s *Service) ReleaseEnvLock(ctx context.Context, envKey, runID string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	key := storage.NormalizeEnvLockKey(envKey)
	if key == "" {
		return nil
	}
	released, err := store.ReleaseEnvLock(ctx, key, runID)
	if err != nil {
		return err
	}
	if released {
		coord := s.envLocks()
		coord.mu.Lock()
		coord.signalHeadLocked(key)
		coord.mu.Unlock()
	}
	return nil
}

// ReleaseEnvLocksByRun 在运行终结、取消或重启恢复时一次性释放该 runID 名下全部环境锁并唤醒队列。
func (s *Service) ReleaseEnvLocksByRun(ctx context.Context, runID string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	keys, err := store.ReleaseEnvLocksByRun(ctx, runID)
	if err != nil {
		return err
	}
	if len(keys) > 0 {
		coord := s.envLocks()
		coord.mu.Lock()
		for _, k := range keys {
			coord.signalHeadLocked(k)
		}
		coord.mu.Unlock()
	}
	return nil
}

// ForceReleaseEnvLock 供运维人工强制解除卡死的环境锁（不校验持有者 runID），并立即唤醒后续等待者。
func (s *Service) ForceReleaseEnvLock(ctx context.Context, envKey string) (bool, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return false, err
	}
	key := storage.NormalizeEnvLockKey(envKey)
	if key == "" {
		return false, fmt.Errorf("%w: env_key 不能为空", ErrValidation)
	}
	released, err := store.ReleaseEnvLock(ctx, key, "")
	if err != nil {
		return false, err
	}
	coord := s.envLocks()
	coord.mu.Lock()
	coord.signalHeadLocked(key)
	coord.mu.Unlock()
	return released, nil
}

// ListEnvLocks 查询当前全部持久化环境锁，并合并进程内 FIFO 等待队列快照供可观测性展示。
func (s *Service) ListEnvLocks(ctx context.Context) ([]domain.EnvLockRecord, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	locks, err := store.ListEnvLocks(ctx)
	if err != nil {
		return nil, err
	}
	coord := s.envLocks()
	coord.mu.Lock()
	defer coord.mu.Unlock()
	for i := range locks {
		if q := coord.waiters[locks[i].EnvKey]; len(q) > 0 {
			ws := make([]domain.EnvLockWaiter, 0, len(q))
			for _, w := range q {
				ws = append(ws, domain.EnvLockWaiter{
					RunID:     w.runID,
					Mode:      w.mode,
					Stage:     w.stage,
					WaitingAt: w.waitingAt,
				})
			}
			locks[i].Waiters = ws
		}
	}
	return locks, nil
}

// CleanupStaleEnvLocks 清理持有者已不在运行态的孤立环境锁（通常在服务启动时调用），
// 并广播唤醒所有活跃等待队列以解除潜在死等。
func (s *Service) CleanupStaleEnvLocks(ctx context.Context) int {
	store, _, err := s.requireStore()
	if err != nil {
		return 0
	}
	n, err := store.CleanupStaleEnvLocks(ctx)
	if err != nil || n == 0 {
		return 0
	}
	coord := s.envLocks()
	coord.mu.Lock()
	for k := range coord.waiters {
		coord.signalHeadLocked(k)
	}
	coord.mu.Unlock()
	return n
}

func envLockRecordHasHolder(rec domain.EnvLockRecord, runID string) bool {
	if strings.TrimSpace(rec.HolderRunID) == runID {
		return true
	}
	for _, h := range rec.Holders {
		if strings.TrimSpace(h.RunID) == runID {
			return true
		}
	}
	return false
}

// heldEnvLockRunIDs 返回当前持有任意持久化环境锁（含共享读锁与独占写锁）的 runID 集合，
// 用于调度器破除“持锁恢复任务拿不到并发槽”的死锁。
func heldEnvLockRunIDs(ctx context.Context, store *storage.Store) map[string]bool {
	if store == nil {
		return nil
	}
	locks, err := store.ListEnvLocks(ctx)
	if err != nil || len(locks) == 0 {
		return nil
	}
	out := make(map[string]bool, len(locks))
	for _, l := range locks {
		if id := strings.TrimSpace(l.HolderRunID); id != "" {
			out[id] = true
		}
		for _, h := range l.Holders {
			if id := strings.TrimSpace(h.RunID); id != "" {
				out[id] = true
			}
		}
	}
	return out
}

func runHoldsEnvLock(ctx context.Context, store *storage.Store, runID string) bool {
	id := strings.TrimSpace(runID)
	if id == "" {
		return false
	}
	return heldEnvLockRunIDs(ctx, store)[id]
}
