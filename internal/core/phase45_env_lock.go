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

type envLockWaiterEntry struct {
	runID     string
	stage     string
	waitingAt time.Time
	notify    chan struct{}
}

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

func (c *envLockCoordinator) signalHeadLocked(key string) {
	q := c.waiters[key]
	if len(q) == 0 {
		return
	}
	select {
	case q[0].notify <- struct{}{}:
	default:
	}
}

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

// AcquireEnvLock acquires an exclusive step-level lock for envKey in FIFO order.
// Re-entering with the same runID succeeds immediately (e.g. after waiting_input resume).
// Waiting respects ctx cancellation and returns total waited duration so callers can
// exclude wait time from step execution timeout budgets.
func (s *Service) AcquireEnvLock(
	ctx context.Context,
	envKey, runID, stage string,
	onWaiting func(holder domain.EnvLockRecord),
) (string, time.Duration, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return "", 0, err
	}
	key := storage.NormalizeEnvLockKey(envKey)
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

		// First check if this runID already holds the lock (re-entrant) or is allowed to try acquiring (queue empty or at head).
		canAttempt := len(q) == 0 || (waiter != nil && q[0] == waiter)
		if !canAttempt {
			// Still allow re-entrant acquisition if we already hold the lock in DB
			if cur, gerr := store.GetEnvLock(ctx, key); gerr == nil && cur.HolderRunID == runID {
				canAttempt = true
			}
		}

		var (
			acquired bool
			holder   domain.EnvLockRecord
			aerr     error
		)
		if canAttempt {
			acquired, holder, aerr = store.TryAcquireEnvLock(ctx, key, runID, stage)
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
			coord.mu.Unlock()
			return key, time.Since(waitStart), nil
		}

		// Not acquired: enqueue as FIFO waiter if not already queued
		if waiter == nil {
			waiter = &envLockWaiterEntry{
				runID:     runID,
				stage:     stage,
				waitingAt: time.Now().UTC(),
				notify:    make(chan struct{}, 1),
			}
			coord.waiters[key] = append(coord.waiters[key], waiter)
		}
		coord.mu.Unlock()

		if onWaiting != nil && (lastNotifiedHolder == "" || holder.HolderRunID != lastNotifiedHolder) {
			lastNotifiedHolder = holder.HolderRunID
			if lastNotifiedHolder == "" {
				lastNotifiedHolder = "__waiting__"
			}
			onWaiting(holder)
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
					Stage:     w.stage,
					WaitingAt: w.waitingAt,
				})
			}
			locks[i].Waiters = ws
		}
	}
	return locks, nil
}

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
