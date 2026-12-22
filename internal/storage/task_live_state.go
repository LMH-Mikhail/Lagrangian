// task_live_state.go 实现任务实时态快照（TaskLiveSnapshot）、结构化子任务（TaskSubtask）
// 以及 Agent 会话自动分诊（Auto-Triage）状态锁的持久化操作。
package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

func encodeTaskLiveSnapshot(snap *domain.TaskLiveSnapshot) string {
	if snap == nil {
		return ""
	}
	norm := *snap
	if norm.CompletedItems == nil {
		norm.CompletedItems = []string{}
	}
	if norm.PendingItems == nil {
		norm.PendingItems = []string{}
	}
	if norm.Blockers == nil {
		norm.Blockers = []string{}
	}
	if norm.NextActions == nil {
		norm.NextActions = []string{}
	}
	b, err := json.Marshal(norm)
	if err != nil {
		return ""
	}
	return string(b)
}

func liveSnapshotFingerprint(snap *domain.TaskLiveSnapshot) string {
	if snap == nil {
		return ""
	}
	return strings.TrimSpace(snap.EvidenceFingerprint)
}

func decodeTaskLiveSnapshot(raw string) *domain.TaskLiveSnapshot {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" || trimmed == "null" {
		return nil
	}
	var snap domain.TaskLiveSnapshot
	if err := json.Unmarshal([]byte(trimmed), &snap); err != nil {
		return nil
	}
	if snap.CompletedItems == nil {
		snap.CompletedItems = []string{}
	}
	if snap.PendingItems == nil {
		snap.PendingItems = []string{}
	}
	if snap.Blockers == nil {
		snap.Blockers = []string{}
	}
	if snap.NextActions == nil {
		snap.NextActions = []string{}
	}
	return &snap
}

func encodeSourceRef(m map[string]string) string {
	if len(m) == 0 {
		return "{}"
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func decodeSourceRef(raw string) map[string]string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" || trimmed == "null" {
		return map[string]string{}
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil || out == nil {
		return map[string]string{}
	}
	return out
}

func scanTaskSubtask(row rowScanner) (domain.TaskSubtask, error) {
	var st domain.TaskSubtask
	var refRaw, createdRaw, updatedRaw string
	var lockedInt, deletedInt int
	var completedRaw sql.NullString
	err := row.Scan(
		&st.ID, &st.TaskID, &st.DedupKey, &st.Title, &st.Category, &st.Status,
		&st.Detail, &st.Source, &refRaw, &lockedInt, &deletedInt, &st.SortOrder,
		&createdRaw, &updatedRaw, &completedRaw,
	)
	if err != nil {
		return domain.TaskSubtask{}, err
	}
	st.SourceRef = decodeSourceRef(refRaw)
	st.ManualLocked = lockedInt != 0
	st.Deleted = deletedInt != 0
	st.CreatedAt = parseTime(createdRaw)
	st.UpdatedAt = parseTime(updatedRaw)
	if completedRaw.Valid && completedRaw.String != "" {
		ct := parseTime(completedRaw.String)
		st.CompletedAt = &ct
	}
	return st, nil
}

// ListTaskSubtasks 通过 WAL 只读池返回任务的全部子任务，按阻塞 > 进行中 > 待办 > 已完成的优先级排序。
func (s *Store) ListTaskSubtasks(ctx context.Context, taskID string, includeDeleted bool) ([]domain.TaskSubtask, error) {
	query := `
		SELECT id, task_id, dedup_key, title, category, status, detail, source, source_ref,
		       manual_locked, deleted, sort_order, created_at, updated_at, completed_at
		FROM task_subtasks
		WHERE task_id = ?`
	if !includeDeleted {
		query += ` AND deleted = 0`
	}
	query += `
		ORDER BY
			CASE status
				WHEN 'blocked' THEN 0
				WHEN 'in_progress' THEN 1
				WHEN 'todo' THEN 2
				WHEN 'done' THEN 3
				ELSE 4
			END,
			sort_order ASC,
			updated_at DESC`
	rows, err := s.reader().QueryContext(ctx, query, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]domain.TaskSubtask, 0)
	for rows.Next() {
		st, err := scanTaskSubtask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// GetTaskSubtask 查询任务下的单条子任务；未命中返回 ErrNotFound。
func (s *Store) GetTaskSubtask(ctx context.Context, taskID, subtaskID string) (domain.TaskSubtask, error) {
	row := s.reader().QueryRowContext(ctx, `
		SELECT id, task_id, dedup_key, title, category, status, detail, source, source_ref,
		       manual_locked, deleted, sort_order, created_at, updated_at, completed_at
		FROM task_subtasks
		WHERE id = ? AND task_id = ?
	`, subtaskID, taskID)
	st, err := scanTaskSubtask(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TaskSubtask{}, ErrNotFound
	}
	return st, err
}

// CreateTaskSubtask 创建子任务并补全默认分类/状态/来源，状态为 done 时自动记录完成时间。
func (s *Store) CreateTaskSubtask(ctx context.Context, st domain.TaskSubtask) (domain.TaskSubtask, error) {
	now := time.Now().UTC()
	if strings.TrimSpace(st.ID) == "" {
		st.ID = uuid.NewString()
	}
	if st.CreatedAt.IsZero() {
		st.CreatedAt = now
	}
	if st.UpdatedAt.IsZero() {
		st.UpdatedAt = now
	}
	if st.Category == "" {
		st.Category = "general"
	}
	if st.Status == "" {
		st.Status = "todo"
	}
	if st.Source == "" {
		st.Source = "manual"
	}
	if st.Status == "done" && st.CompletedAt == nil {
		st.CompletedAt = &now
	}
	var comp any
	if st.CompletedAt != nil {
		comp = st.CompletedAt.UTC().Format(time.RFC3339Nano)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO task_subtasks (
			id, task_id, dedup_key, title, category, status, detail, source, source_ref,
			manual_locked, deleted, sort_order, created_at, updated_at, completed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		st.ID, st.TaskID, strings.TrimSpace(st.DedupKey), st.Title, st.Category, st.Status,
		st.Detail, st.Source, encodeSourceRef(st.SourceRef),
		boolToInt(st.ManualLocked), boolToInt(st.Deleted), st.SortOrder,
		st.CreatedAt.UTC().Format(time.RFC3339Nano),
		st.UpdatedAt.UTC().Format(time.RFC3339Nano),
		comp,
	)
	if err != nil {
		return domain.TaskSubtask{}, err
	}
	return st, nil
}

// UpdateTaskSubtask 更新子任务字段，并根据状态是否切换至 done 自动维护 completed_at；未命中返回 ErrNotFound。
func (s *Store) UpdateTaskSubtask(ctx context.Context, st domain.TaskSubtask) (domain.TaskSubtask, error) {
	now := time.Now().UTC()
	st.UpdatedAt = now
	if st.Status == "done" {
		if st.CompletedAt == nil {
			st.CompletedAt = &now
		}
	} else {
		st.CompletedAt = nil
	}
	var comp any
	if st.CompletedAt != nil {
		comp = st.CompletedAt.UTC().Format(time.RFC3339Nano)
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE task_subtasks
		SET title = ?, category = ?, status = ?, detail = ?, source_ref = ?,
		    manual_locked = ?, deleted = ?, sort_order = ?, updated_at = ?, completed_at = ?
		WHERE id = ? AND task_id = ?
	`,
		st.Title, st.Category, st.Status, st.Detail, encodeSourceRef(st.SourceRef),
		boolToInt(st.ManualLocked), boolToInt(st.Deleted), st.SortOrder,
		st.UpdatedAt.UTC().Format(time.RFC3339Nano), comp,
		st.ID, st.TaskID,
	)
	if err != nil {
		return domain.TaskSubtask{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return domain.TaskSubtask{}, ErrNotFound
	}
	return st, nil
}

// DeleteTaskSubtask 删除指定子任务。
// 边界契约：对自动生成或带 dedup_key 的子任务执行软删除并置 manual_locked=1，
// 防止后续自动分诊重新复活用户已移除的条目；纯手动子任务则直接硬删除。
func (s *Store) DeleteTaskSubtask(ctx context.Context, taskID, subtaskID string) error {
	existing, err := s.GetTaskSubtask(ctx, taskID, subtaskID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(existing.DedupKey) != "" || existing.Source != "manual" {
		_, err = s.db.ExecContext(ctx, `
			UPDATE task_subtasks
			SET deleted = 1, manual_locked = 1, updated_at = ?
			WHERE id = ? AND task_id = ?
		`, time.Now().UTC().Format(time.RFC3339Nano), subtaskID, taskID)
		return err
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM task_subtasks WHERE id = ? AND task_id = ?`, subtaskID, taskID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpsertAutoTaskSubtask 按 (task_id, dedup_key) 幂等写入或更新自动推导子任务。
//
// 冲突优先级契约：
//   - 若既有记录已被人工锁定（manual_locked）或软删除（deleted），原样保留并返回 locked=true；
//   - 确定性规则来源（auto_rule）优先级高于模型推导（auto_ai）：auto_ai 仅允许在 detail 为空时补充详情，不得降级覆盖标题或状态；
//   - 业务字段无变化时跳过 UPDATE，减少无意义写盘。
func (s *Store) UpsertAutoTaskSubtask(ctx context.Context, st domain.TaskSubtask) (domain.TaskSubtask, bool, error) {
	dedupKey := strings.TrimSpace(st.DedupKey)
	if dedupKey == "" {
		created, err := s.CreateTaskSubtask(ctx, st)
		return created, false, err
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT id, task_id, dedup_key, title, category, status, detail, source, source_ref,
		       manual_locked, deleted, sort_order, created_at, updated_at, completed_at
		FROM task_subtasks
		WHERE task_id = ? AND dedup_key = ?
	`, st.TaskID, dedupKey)
	existing, err := scanTaskSubtask(row)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return domain.TaskSubtask{}, false, err
	}
	if err == nil {
		if existing.ManualLocked || existing.Deleted {
			return existing, true, nil
		}
		// Never downgrade an auto_rule subtask with an auto_ai write on the same key.
		if existing.Source == "auto_rule" && st.Source == "auto_ai" {
			// Allow enriching detail only if empty; keep deterministic status & title.
			if strings.TrimSpace(existing.Detail) == "" && strings.TrimSpace(st.Detail) != "" {
				existing.Detail = st.Detail
				updated, uerr := s.UpdateTaskSubtask(ctx, existing)
				return updated, false, uerr
			}
			return existing, false, nil
		}
		changed := existing.Title != st.Title ||
			existing.Category != st.Category ||
			existing.Status != st.Status ||
			existing.Detail != st.Detail ||
			encodeSourceRef(existing.SourceRef) != encodeSourceRef(st.SourceRef)
		if !changed {
			return existing, false, nil
		}
		existing.Title = st.Title
		if st.Category != "" {
			existing.Category = st.Category
		}
		if st.Status != "" {
			existing.Status = st.Status
		}
		existing.Detail = st.Detail
		if len(st.SourceRef) > 0 {
			existing.SourceRef = st.SourceRef
		}
		updated, uerr := s.UpdateTaskSubtask(ctx, existing)
		return updated, false, uerr
	}

	st.DedupKey = dedupKey
	st.ManualLocked = false
	st.Deleted = false
	created, cerr := s.CreateTaskSubtask(ctx, st)
	return created, false, cerr
}

// PruneOrphanedAutoRuleSubtasksByPrefix 清理指定任务下匹配 dedup_key 前缀（如 "extrun:"）
// 且未锁定、不再存在于 keepKeys 集合中的孤儿 auto_rule 子任务。
func (s *Store) PruneOrphanedAutoRuleSubtasksByPrefix(ctx context.Context, taskID, prefix string, keepKeys map[string]bool) (int, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, dedup_key FROM task_subtasks
		WHERE task_id = ? AND source = 'auto_rule' AND manual_locked = 0 AND deleted = 0 AND dedup_key LIKE ?
	`, taskID, prefix+"%")
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var staleIDs []string
	for rows.Next() {
		var id, dk string
		if err := rows.Scan(&id, &dk); err == nil {
			if !keepKeys[dk] {
				staleIDs = append(staleIDs, id)
			}
		}
	}
	removed := 0
	for _, id := range staleIDs {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM task_subtasks WHERE id = ? AND task_id = ?`, id, taskID); err == nil {
			removed++
		}
	}
	return removed, nil
}

// SaveTaskLiveSnapshot 持久化任务实时态快照、证据指纹及推导出的下一步行动/阻塞项；
// 当 updateStatus 为 true 且 newStatus 非空时，同步流转任务状态并维护 completed_at。
func (s *Store) SaveTaskLiveSnapshot(
	ctx context.Context,
	taskID string,
	snap domain.TaskLiveSnapshot,
	nextAction, blocker, newStatus string,
	updateStatus bool,
) error {
	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339Nano)
	if strings.TrimSpace(snap.UpdatedAt) == "" {
		snap.UpdatedAt = now.Format(time.RFC3339)
	}
	snapJSON := encodeTaskLiveSnapshot(&snap)
	fp := strings.TrimSpace(snap.EvidenceFingerprint)

	if updateStatus && strings.TrimSpace(newStatus) != "" {
		var completedAt any
		if newStatus == "done" || newStatus == "canceled" {
			completedAt = nowStr
		}
		_, err := s.db.ExecContext(ctx, `
			UPDATE tasks
			SET live_snapshot_json = ?,
			    live_snapshot_fingerprint = ?,
			    live_snapshot_updated_at = ?,
			    next_action = ?,
			    blocker = ?,
			    status = ?,
			    completed_at = CASE WHEN ? IS NOT NULL THEN COALESCE(completed_at, ?) ELSE NULL END,
			    updated_at = ?
			WHERE id = ?
		`, snapJSON, fp, snap.UpdatedAt, nextAction, blocker, newStatus, completedAt, completedAt, nowStr, taskID)
		return err
	}

	_, err := s.db.ExecContext(ctx, `
		UPDATE tasks
		SET live_snapshot_json = ?,
		    live_snapshot_fingerprint = ?,
		    live_snapshot_updated_at = ?,
		    next_action = ?,
		    blocker = ?,
		    updated_at = ?
		WHERE id = ?
	`, snapJSON, fp, snap.UpdatedAt, nextAction, blocker, nowStr, taskID)
	return err
}

// GetTaskLiveSnapshotMeta 读取任务快照的证据指纹、最近更新时间及人工状态锁时间，用于幂等判定是否需要重算。
func (s *Store) GetTaskLiveSnapshotMeta(ctx context.Context, taskID string) (fingerprint, updatedAt, statusLockedAt string, err error) {
	err = s.db.QueryRowContext(ctx, `
		SELECT live_snapshot_fingerprint, live_snapshot_updated_at, status_locked_at
		FROM tasks WHERE id = ?
	`, taskID).Scan(&fingerprint, &updatedAt, &statusLockedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", ErrNotFound
	}
	return fingerprint, updatedAt, statusLockedAt, err
}

// UpdateAgentThreadTriage 更新 Agent 会话的分诊状态与指纹；lock 非 nil 时同步设置人工分诊锁。
func (s *Store) UpdateAgentThreadTriage(ctx context.Context, threadID, state, fingerprint string, lock *bool) error {
	state = strings.TrimSpace(state)
	if state == "" {
		state = "pending"
	}
	if lock != nil {
		_, err := s.db.ExecContext(ctx, `
			UPDATE agent_threads
			SET triage_state = ?, triage_fingerprint = ?, triage_locked = ?
			WHERE id = ?
		`, state, strings.TrimSpace(fingerprint), boolToInt(*lock), threadID)
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE agent_threads
		SET triage_state = ?, triage_fingerprint = ?
		WHERE id = ?
	`, state, strings.TrimSpace(fingerprint), threadID)
	return err
}

// SetAgentThreadTriageLocked 显式锁定或解锁 Agent 会话的自动分诊标记，可选同步更新分诊状态。
func (s *Store) SetAgentThreadTriageLocked(ctx context.Context, threadID string, locked bool, state string) error {
	if strings.TrimSpace(state) != "" {
		_, err := s.db.ExecContext(ctx, `
			UPDATE agent_threads SET triage_locked = ?, triage_state = ? WHERE id = ?
		`, boolToInt(locked), strings.TrimSpace(state), threadID)
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE agent_threads SET triage_locked = ? WHERE id = ?
	`, boolToInt(locked), threadID)
	return err
}

// ListThreadsForAutoTriage 查询近期未忽略且未锁定的 Agent 会话，供自动分诊任务比对指纹并按需触发归类。
func (s *Store) ListThreadsForAutoTriage(ctx context.Context, since time.Time, limit int) ([]domain.AgentThread, error) {
	if limit <= 0 {
		limit = 30
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			t.id, t.workstation_id, COALESCE(w.name, t.workstation_id), t.source, t.external_id,
			t.title, t.workspace, t.summary, t.message_count, t.redacted, t.ignored,
			t.triage_state, t.triage_fingerprint, t.triage_locked,
			t.started_at, t.updated_at, t.synced_at,
			(SELECT COUNT(1) FROM evidence_items e WHERE e.thread_id = t.id),
			(SELECT COUNT(1) FROM task_agent_threads l WHERE l.thread_id = t.id)
		FROM agent_threads t
		LEFT JOIN workstation_nodes w ON w.id = t.workstation_id
		WHERE t.ignored = 0
		  AND t.triage_locked = 0
		  AND t.updated_at >= ?
		ORDER BY t.updated_at DESC
		LIMIT ?
	`, since.UTC().Format(time.RFC3339Nano), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]domain.AgentThread, 0)
	for rows.Next() {
		var th domain.AgentThread
		var redactInt, ignoredInt, lockedInt int
		var startRaw, updRaw, syncRaw string
		if err := rows.Scan(
			&th.ID, &th.WorkstationID, &th.WorkstationName, &th.Source, &th.ExternalID,
			&th.Title, &th.Workspace, &th.Summary, &th.MessageCount, &redactInt, &ignoredInt,
			&th.TriageState, &th.TriageFingerprint, &lockedInt,
			&startRaw, &updRaw, &syncRaw,
			&th.EvidenceCount, &th.LinkedTaskCount,
		); err != nil {
			return nil, err
		}
		th.Redacted = redactInt != 0
		th.Ignored = ignoredInt != 0
		th.TriageLocked = lockedInt != 0
		th.StartedAt = parseTime(startRaw)
		th.UpdatedAt = parseTime(updRaw)
		th.SyncedAt = parseTime(syncRaw)
		out = append(out, th)
	}
	return out, rows.Err()
}
