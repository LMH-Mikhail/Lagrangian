// agents_mcp.go 实现工作站节点摘要、Agent 采集数据源配置、AI Agent 会话（含消息与证据项）同步、
// 任务会话关联，以及独立 MCP 客户端 Token 凭据的持久化管理。
package storage

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

// AgentThreadFilter 定义 Agent 会话列表的过滤与分页参数。
type AgentThreadFilter struct {
	WorkstationID string
	Source        string
	Search        string
	Ignored       string // "" or "exclude" (default) | "only" | "all"
	UnlinkedOnly  bool
	Limit         int
}

// GetWorkstation 按 ID 查询单个工作站节点；未命中返回 ErrNotFound。
func (s *Store) GetWorkstation(ctx context.Context, id string) (domain.WorkstationNode, error) {
	var n domain.WorkstationNode
	var hbRaw, createdRaw string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, name, mode, os, arch, agent_version, last_heartbeat_at, created_at
		FROM workstation_nodes
		WHERE id = ?
	`, id).Scan(&n.ID, &n.Name, &n.Mode, &n.OS, &n.Arch, &n.AgentVersion, &hbRaw, &createdRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.WorkstationNode{}, ErrNotFound
	}
	if err != nil {
		return domain.WorkstationNode{}, err
	}
	n.LastHeartbeatAt = parseTime(hbRaw)
	n.CreatedAt = parseTime(createdRaw)
	return n, nil
}

// DeleteWorkstation 删除工作站节点（级联清理归属数据源）；未命中返回 ErrNotFound。
func (s *Store) DeleteWorkstation(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM workstation_nodes WHERE id = ?`, id)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// ListWorkstationSummaries 返回所有工作站摘要、在线状态判定及各 Agent 数据源的会话计数。
// 在线判定策略：local_direct 模式恒定在线；远端推送节点按心跳距今是否超过 onlineThreshold 区分 online/offline/pending。
func (s *Store) ListWorkstationSummaries(ctx context.Context, onlineThreshold time.Duration) ([]domain.WorkstationSummary, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			w.id, w.name, w.mode, w.os, w.arch, w.agent_version, w.last_heartbeat_at, w.created_at,
			(SELECT COUNT(1) FROM agent_threads at WHERE at.workstation_id = w.id AND at.ignored = 0) AS thread_count
		FROM workstation_nodes w
		ORDER BY CASE WHEN w.last_heartbeat_at = '' THEN 1 ELSE 0 END, w.last_heartbeat_at DESC, w.created_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	now := time.Now().UTC()
	out := make([]domain.WorkstationSummary, 0)
	for rows.Next() {
		var ws domain.WorkstationSummary
		var hbRaw, createdRaw string
		if err := rows.Scan(
			&ws.ID, &ws.Name, &ws.Mode, &ws.OS, &ws.Arch, &ws.AgentVersion,
			&hbRaw, &createdRaw, &ws.ThreadCount,
		); err != nil {
			return nil, err
		}
		ws.LastHeartbeatAt = parseTime(hbRaw)
		ws.CreatedAt = parseTime(createdRaw)
		if ws.LastHeartbeatAt.IsZero() {
			ws.Online = false
			ws.Status = "pending"
		} else if ws.Mode == "local_direct" || now.Sub(ws.LastHeartbeatAt) <= onlineThreshold {
			ws.Online = true
			ws.Status = "online"
		} else {
			ws.Online = false
			ws.Status = "offline"
		}
		ws.SourceCounts = map[string]int{}
		ws.Sources = []domain.WorkstationAgentSource{}
		out = append(out, ws)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Populate per-workstation source counts and authoritative sources
	countsByWS := map[string]map[string]int{}
	cRows, err := s.db.QueryContext(ctx, `
		SELECT workstation_id, source, COUNT(1)
		FROM agent_threads
		WHERE ignored = 0
		GROUP BY workstation_id, source
	`)
	if err == nil {
		defer cRows.Close()
		for cRows.Next() {
			var wsID, src string
			var cnt int
			if scanErr := cRows.Scan(&wsID, &src, &cnt); scanErr == nil {
				if countsByWS[wsID] == nil {
					countsByWS[wsID] = map[string]int{}
				}
				countsByWS[wsID][src] = cnt
			}
		}
	}

	for i := range out {
		wsID := out[i].ID
		if c := countsByWS[wsID]; c != nil {
			out[i].SourceCounts = c
		}
		if sources, err := s.ListWorkstationSources(ctx, wsID); err == nil {
			for j := range sources {
				sources[j].ThreadCount = out[i].SourceCounts[sources[j].Driver]
			}
			out[i].Sources = sources
		}
	}

	return out, nil
}

// --- Per-Workstation Agent Sources ---

// ListWorkstationSources 返回指定工作站下配置的全部 Agent 会话采集源。
func (s *Store) ListWorkstationSources(ctx context.Context, workstationID string) ([]domain.WorkstationAgentSource, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, workstation_id, driver, name, base_dir, enabled, redact_secrets, max_threads, created_at, updated_at
		FROM workstation_agent_sources
		WHERE workstation_id = ?
		ORDER BY created_at ASC, id ASC
	`, workstationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]domain.WorkstationAgentSource, 0)
	for rows.Next() {
		var src domain.WorkstationAgentSource
		var enabled, redact int
		var creRaw, updRaw string
		if err := rows.Scan(
			&src.ID, &src.WorkstationID, &src.Driver, &src.Name, &src.BaseDir,
			&enabled, &redact, &src.MaxThreads, &creRaw, &updRaw,
		); err != nil {
			return nil, err
		}
		src.Enabled = enabled != 0
		src.RedactSecrets = redact != 0
		src.CreatedAt = parseTime(creRaw)
		src.UpdatedAt = parseTime(updRaw)
		out = append(out, src)
	}
	return out, rows.Err()
}

// CreateWorkstationSource 为指定工作站新增 Agent 会话采集源，默认最大采集条数为 60。
func (s *Store) CreateWorkstationSource(ctx context.Context, src domain.WorkstationAgentSource) (domain.WorkstationAgentSource, error) {
	now := time.Now().UTC()
	if src.ID == "" {
		src.ID = uuid.NewString()
	}
	if src.MaxThreads <= 0 {
		src.MaxThreads = 60
	}
	if src.CreatedAt.IsZero() {
		src.CreatedAt = now
	}
	src.UpdatedAt = now
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO workstation_agent_sources (
			id, workstation_id, driver, name, base_dir, enabled, redact_secrets, max_threads, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		src.ID, src.WorkstationID, src.Driver, src.Name, src.BaseDir,
		boolToInt(src.Enabled), boolToInt(src.RedactSecrets), src.MaxThreads,
		src.CreatedAt.UTC().Format(time.RFC3339Nano),
		src.UpdatedAt.UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return domain.WorkstationAgentSource{}, err
	}
	return src, nil
}

// UpdateWorkstationSource 通过回调原地修改并持久化指定工作站的 Agent 采集源；未命中返回 ErrNotFound。
func (s *Store) UpdateWorkstationSource(ctx context.Context, workstationID, sourceID string, mutate func(*domain.WorkstationAgentSource) error) (domain.WorkstationAgentSource, error) {
	var src domain.WorkstationAgentSource
	var enabled, redact int
	var creRaw, updRaw string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, workstation_id, driver, name, base_dir, enabled, redact_secrets, max_threads, created_at, updated_at
		FROM workstation_agent_sources
		WHERE id = ? AND workstation_id = ?
	`, sourceID, workstationID).Scan(
		&src.ID, &src.WorkstationID, &src.Driver, &src.Name, &src.BaseDir,
		&enabled, &redact, &src.MaxThreads, &creRaw, &updRaw,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.WorkstationAgentSource{}, ErrNotFound
	}
	if err != nil {
		return domain.WorkstationAgentSource{}, err
	}
	src.Enabled = enabled != 0
	src.RedactSecrets = redact != 0
	src.CreatedAt = parseTime(creRaw)
	src.UpdatedAt = parseTime(updRaw)

	if err := mutate(&src); err != nil {
		return domain.WorkstationAgentSource{}, err
	}
	src.UpdatedAt = time.Now().UTC()
	if src.MaxThreads <= 0 {
		src.MaxThreads = 60
	}

	_, err = s.db.ExecContext(ctx, `
		UPDATE workstation_agent_sources
		SET driver = ?, name = ?, base_dir = ?, enabled = ?, redact_secrets = ?, max_threads = ?, updated_at = ?
		WHERE id = ? AND workstation_id = ?
	`,
		src.Driver, src.Name, src.BaseDir,
		boolToInt(src.Enabled), boolToInt(src.RedactSecrets), src.MaxThreads,
		src.UpdatedAt.UTC().Format(time.RFC3339Nano),
		sourceID, workstationID,
	)
	if err != nil {
		return domain.WorkstationAgentSource{}, err
	}
	return src, nil
}

// DeleteWorkstationSource 删除工作站下的指定 Agent 采集源；未命中返回 ErrNotFound。
func (s *Store) DeleteWorkstationSource(ctx context.Context, workstationID, sourceID string) error {
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM workstation_agent_sources WHERE id = ? AND workstation_id = ?
	`, sourceID, workstationID)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// ReplaceWorkstationSources 在单事务内全量替换指定工作站的 Agent 采集源配置。
func (s *Store) ReplaceWorkstationSources(ctx context.Context, workstationID string, sources []domain.WorkstationAgentSource) ([]domain.WorkstationAgentSource, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM workstation_agent_sources WHERE workstation_id = ?`, workstationID); err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	out := make([]domain.WorkstationAgentSource, 0, len(sources))
	for _, src := range sources {
		if src.ID == "" {
			src.ID = uuid.NewString()
		}
		src.WorkstationID = workstationID
		if src.MaxThreads <= 0 {
			src.MaxThreads = 60
		}
		if src.CreatedAt.IsZero() {
			src.CreatedAt = now
		}
		src.UpdatedAt = now
		_, err := tx.ExecContext(ctx, `
			INSERT INTO workstation_agent_sources (
				id, workstation_id, driver, name, base_dir, enabled, redact_secrets, max_threads, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			src.ID, src.WorkstationID, src.Driver, src.Name, src.BaseDir,
			boolToInt(src.Enabled), boolToInt(src.RedactSecrets), src.MaxThreads,
			src.CreatedAt.UTC().Format(time.RFC3339Nano),
			src.UpdatedAt.UTC().Format(time.RFC3339Nano),
		)
		if err != nil {
			return nil, err
		}
		out = append(out, src)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

// UpsertAgentThreadWithEvidence 在单事务内按 (workstation_id, source, external_id) 幂等同步 Agent 会话，
// 并全量替换其消息列表与提取出的证据项。
//
// 幂等与防写放大契约：
//   - 若该会话此前已被用户标记忽略（ignored=1），直接跳过并返回 skippedIgnored=true，防止后续同步重复拉回；
//   - 若标题、摘要、更新时间及消息/证据条数均未变化，仅更新 synced_at 而跳过删除重建，显著降低单写连接锁占用。
func (s *Store) UpsertAgentThreadWithEvidence(
	ctx context.Context,
	thread domain.AgentThread,
	evidence []domain.EvidenceItem,
	messages []domain.AgentMessage,
) (domain.AgentThread, int, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.AgentThread{}, 0, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var (
		existingID        string
		existingIgnored   int
		existingTitle     string
		existingWorkspace string
		existingSummary   string
		existingMsgCount  int
		existingRedacted  int
		existingUpdatedAt string
		existingEvCount   int
		existingMsgRows   int
	)
	err = tx.QueryRowContext(ctx, `
		SELECT
			at.id, at.ignored, at.title, at.workspace, at.summary,
			at.message_count, at.redacted, at.updated_at,
			(SELECT COUNT(1) FROM evidence_items ev WHERE ev.thread_id = at.id),
			(SELECT COUNT(1) FROM agent_messages am WHERE am.thread_id = at.id)
		FROM agent_threads at
		WHERE at.workstation_id = ? AND at.source = ? AND at.external_id = ?
	`, thread.WorkstationID, thread.Source, thread.ExternalID).Scan(
		&existingID, &existingIgnored, &existingTitle, &existingWorkspace, &existingSummary,
		&existingMsgCount, &existingRedacted, &existingUpdatedAt, &existingEvCount, &existingMsgRows,
	)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return domain.AgentThread{}, 0, false, err
	}
	if existingID != "" && existingIgnored != 0 {
		return thread, 0, true, nil
	}
	if existingID != "" {
		thread.ID = existingID
	} else if thread.ID == "" {
		thread.ID = uuid.NewString()
	}

	now := time.Now().UTC()
	if thread.StartedAt.IsZero() {
		thread.StartedAt = now
	}
	if thread.UpdatedAt.IsZero() {
		thread.UpdatedAt = now
	}
	if thread.SyncedAt.IsZero() {
		thread.SyncedAt = now
	}

	updatedAtStr := thread.UpdatedAt.UTC().Format(time.RFC3339Nano)
	syncedAtStr := thread.SyncedAt.UTC().Format(time.RFC3339Nano)
	if existingID != "" &&
		existingTitle == thread.Title &&
		existingWorkspace == thread.Workspace &&
		existingSummary == thread.Summary &&
		existingMsgCount == thread.MessageCount &&
		existingRedacted == boolToInt(thread.Redacted) &&
		existingUpdatedAt == updatedAtStr &&
		existingEvCount == len(evidence) &&
		existingMsgRows == len(messages) {
		if _, err := tx.ExecContext(ctx, `UPDATE agent_threads SET synced_at = ? WHERE id = ?`, syncedAtStr, thread.ID); err != nil {
			return domain.AgentThread{}, 0, false, err
		}
		if err := tx.Commit(); err != nil {
			return domain.AgentThread{}, 0, false, err
		}
		thread.EvidenceCount = existingEvCount
		return thread, existingEvCount, false, nil
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO agent_threads (
			id, workstation_id, source, external_id, title, workspace, summary,
			message_count, redacted, ignored, started_at, updated_at, synced_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?)
		ON CONFLICT(workstation_id, source, external_id) DO UPDATE SET
			title = excluded.title,
			workspace = excluded.workspace,
			summary = excluded.summary,
			message_count = excluded.message_count,
			redacted = excluded.redacted,
			started_at = excluded.started_at,
			updated_at = excluded.updated_at,
			synced_at = excluded.synced_at
	`,
		thread.ID, thread.WorkstationID, thread.Source, thread.ExternalID,
		thread.Title, thread.Workspace, thread.Summary, thread.MessageCount,
		boolToInt(thread.Redacted),
		thread.StartedAt.UTC().Format(time.RFC3339Nano),
		thread.UpdatedAt.UTC().Format(time.RFC3339Nano),
		thread.SyncedAt.UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return domain.AgentThread{}, 0, false, err
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM evidence_items WHERE thread_id = ?`, thread.ID); err != nil {
		return domain.AgentThread{}, 0, false, err
	}

	insertedEvidence := 0
	for _, ev := range evidence {
		if ev.ID == "" {
			ev.ID = uuid.NewString()
		}
		if ev.OccurredAt.IsZero() {
			ev.OccurredAt = thread.UpdatedAt
		}
		if ev.CreatedAt.IsZero() {
			ev.CreatedAt = now
		}
		if strings.TrimSpace(ev.Kind) == "" {
			ev.Kind = "summary"
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO evidence_items (id, thread_id, kind, title, snippet, occurred_at, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)
		`,
			ev.ID, thread.ID, ev.Kind, ev.Title, ev.Snippet,
			ev.OccurredAt.UTC().Format(time.RFC3339Nano),
			ev.CreatedAt.UTC().Format(time.RFC3339Nano),
		)
		if err != nil {
			return domain.AgentThread{}, 0, false, err
		}
		insertedEvidence++
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM agent_messages WHERE thread_id = ?`, thread.ID); err != nil {
		return domain.AgentThread{}, 0, false, err
	}
	for i, m := range messages {
		if m.ID == "" {
			m.ID = uuid.NewString()
		}
		seq := m.Seq
		if seq <= 0 {
			seq = i + 1
		}
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role != "user" && role != "assistant" {
			role = "assistant"
		}
		occ := m.OccurredAt
		if occ.IsZero() {
			occ = thread.UpdatedAt
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO agent_messages (id, thread_id, seq, role, content, tool_summary, occurred_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)
		`,
			m.ID, thread.ID, seq, role, m.Content, m.ToolSummary,
			occ.UTC().Format(time.RFC3339Nano),
		); err != nil {
			return domain.AgentThread{}, 0, false, err
		}
	}

	if err := tx.Commit(); err != nil {
		return domain.AgentThread{}, 0, false, err
	}
	thread.EvidenceCount = insertedEvidence
	return thread, insertedEvidence, false, nil
}

// IgnoreAgentThread 在单事务内将会话标记为已忽略，并清理其消息、证据项及任务关联。
// 保留主表壳记录（ignored=1）以作为墓碑，防止后续同步再次导入该会话。
func (s *Store) IgnoreAgentThread(ctx context.Context, threadID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `UPDATE agent_threads SET ignored = 1, triage_state = 'ignored' WHERE id = ?`, threadID)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM agent_messages WHERE thread_id = ?`, threadID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM evidence_items WHERE thread_id = ?`, threadID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM task_agent_threads WHERE thread_id = ?`, threadID); err != nil {
		return err
	}
	return tx.Commit()
}

// RestoreAgentThread 取消会话的忽略标记，并依据是否仍有关联任务恢复 triage_state 为 linked 或 pending。
func (s *Store) RestoreAgentThread(ctx context.Context, threadID string) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE agent_threads
		SET ignored = 0,
		    triage_state = CASE
		      WHEN EXISTS (SELECT 1 FROM task_agent_threads tat WHERE tat.thread_id = agent_threads.id) THEN 'linked'
		      ELSE 'pending'
		    END
		WHERE id = ?
	`, threadID)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// ReconcileAgentThreadTriageStates 修复历史数据的 triage_state 与实际 ignored/任务关联状态的一致性。
func (s *Store) ReconcileAgentThreadTriageStates(ctx context.Context) (int64, error) {
	var total int64
	if res, err := s.db.ExecContext(ctx, `UPDATE agent_threads SET triage_state = 'ignored' WHERE ignored = 1 AND triage_state != 'ignored'`); err != nil {
		return 0, err
	} else if n, _ := res.RowsAffected(); n > 0 {
		total += n
	}
	if res, err := s.db.ExecContext(ctx, `
		UPDATE agent_threads
		SET triage_state = 'linked'
		WHERE ignored = 0 AND triage_state = 'pending'
		  AND EXISTS (SELECT 1 FROM task_agent_threads tat WHERE tat.thread_id = agent_threads.id)
	`); err != nil {
		return total, err
	} else if n, _ := res.RowsAffected(); n > 0 {
		total += n
	}
	return total, nil
}

// ListAgentThreads 按工作站、来源、忽略态、未关联筛选及关键词分页查询 Agent 会话列表。
func (s *Store) ListAgentThreads(ctx context.Context, f AgentThreadFilter) ([]domain.AgentThread, error) {
	var where []string
	var args []any

	switch strings.ToLower(strings.TrimSpace(f.Ignored)) {
	case "only":
		where = append(where, "at.ignored = 1")
	case "all":
		// no filter
	default:
		where = append(where, "at.ignored = 0")
	}

	if ws := strings.TrimSpace(f.WorkstationID); ws != "" {
		where = append(where, "at.workstation_id = ?")
		args = append(args, ws)
	}
	if src := strings.TrimSpace(f.Source); src != "" {
		where = append(where, "at.source = ?")
		args = append(args, src)
	}
	if f.UnlinkedOnly {
		where = append(where, "NOT EXISTS (SELECT 1 FROM task_agent_threads tat WHERE tat.thread_id = at.id)")
	}
	if q := strings.TrimSpace(f.Search); q != "" {
		like := "%" + strings.ToLower(q) + "%"
		where = append(where, "(LOWER(at.title) LIKE ? OR LOWER(at.summary) LIKE ? OR LOWER(at.workspace) LIKE ? OR LOWER(at.external_id) LIKE ?)")
		args = append(args, like, like, like, like)
	}

	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 100
	}

	query := `
		SELECT
			at.id, at.workstation_id, COALESCE(w.name, at.workstation_id),
			at.source, at.external_id, at.title, at.workspace, at.summary,
			at.message_count, at.redacted, at.ignored, at.started_at, at.updated_at, at.synced_at,
			(SELECT COUNT(1) FROM evidence_items ev WHERE ev.thread_id = at.id) AS evidence_count,
			(SELECT COUNT(1) FROM task_agent_threads tat WHERE tat.thread_id = at.id) AS linked_task_count
		FROM agent_threads at
		LEFT JOIN workstation_nodes w ON w.id = at.workstation_id
	`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY at.updated_at DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]domain.AgentThread, 0)
	for rows.Next() {
		var t domain.AgentThread
		var redacted, ignored int
		var startedRaw, updatedRaw, syncedRaw string
		if err := rows.Scan(
			&t.ID, &t.WorkstationID, &t.WorkstationName,
			&t.Source, &t.ExternalID, &t.Title, &t.Workspace, &t.Summary,
			&t.MessageCount, &redacted, &ignored, &startedRaw, &updatedRaw, &syncedRaw,
			&t.EvidenceCount, &t.LinkedTaskCount,
		); err != nil {
			return nil, err
		}
		t.Redacted = redacted != 0
		t.Ignored = ignored != 0
		t.StartedAt = parseTime(startedRaw)
		t.UpdatedAt = parseTime(updatedRaw)
		t.SyncedAt = parseTime(syncedRaw)
		out = append(out, t)
	}
	return out, rows.Err()
}

// GetAgentThreadDetail 聚合查询单个 Agent 会话的元数据、完整消息序列、证据项与关联任务 ID 列表。
func (s *Store) GetAgentThreadDetail(ctx context.Context, threadID string) (domain.AgentThreadDetail, error) {
	var t domain.AgentThread
	var redacted, ignored int
	var startedRaw, updatedRaw, syncedRaw string
	err := s.db.QueryRowContext(ctx, `
		SELECT
			at.id, at.workstation_id, COALESCE(w.name, at.workstation_id),
			at.source, at.external_id, at.title, at.workspace, at.summary,
			at.message_count, at.redacted, at.ignored, at.started_at, at.updated_at, at.synced_at
		FROM agent_threads at
		LEFT JOIN workstation_nodes w ON w.id = at.workstation_id
		WHERE at.id = ?
	`, threadID).Scan(
		&t.ID, &t.WorkstationID, &t.WorkstationName,
		&t.Source, &t.ExternalID, &t.Title, &t.Workspace, &t.Summary,
		&t.MessageCount, &redacted, &ignored, &startedRaw, &updatedRaw, &syncedRaw,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.AgentThreadDetail{}, ErrNotFound
	}
	if err != nil {
		return domain.AgentThreadDetail{}, err
	}
	t.Redacted = redacted != 0
	t.Ignored = ignored != 0
	t.StartedAt = parseTime(startedRaw)
	t.UpdatedAt = parseTime(updatedRaw)
	t.SyncedAt = parseTime(syncedRaw)

	msgRows, err := s.db.QueryContext(ctx, `
		SELECT id, thread_id, seq, role, content, tool_summary, occurred_at
		FROM agent_messages
		WHERE thread_id = ?
		ORDER BY seq ASC
	`, threadID)
	if err != nil {
		return domain.AgentThreadDetail{}, err
	}
	defer msgRows.Close()

	messages := make([]domain.AgentMessage, 0)
	for msgRows.Next() {
		var m domain.AgentMessage
		var occRaw string
		if err := msgRows.Scan(&m.ID, &m.ThreadID, &m.Seq, &m.Role, &m.Content, &m.ToolSummary, &occRaw); err != nil {
			return domain.AgentThreadDetail{}, err
		}
		m.OccurredAt = parseTime(occRaw)
		messages = append(messages, m)
	}
	if err := msgRows.Err(); err != nil {
		return domain.AgentThreadDetail{}, err
	}

	evRows, err := s.db.QueryContext(ctx, `
		SELECT id, thread_id, kind, title, snippet, occurred_at, created_at
		FROM evidence_items
		WHERE thread_id = ?
		ORDER BY occurred_at ASC, created_at ASC
	`, threadID)
	if err != nil {
		return domain.AgentThreadDetail{}, err
	}
	defer evRows.Close()

	evidence := make([]domain.EvidenceItem, 0)
	for evRows.Next() {
		var ev domain.EvidenceItem
		var occRaw, creRaw string
		if err := evRows.Scan(&ev.ID, &ev.ThreadID, &ev.Kind, &ev.Title, &ev.Snippet, &occRaw, &creRaw); err != nil {
			return domain.AgentThreadDetail{}, err
		}
		ev.OccurredAt = parseTime(occRaw)
		ev.CreatedAt = parseTime(creRaw)
		evidence = append(evidence, ev)
	}
	if err := evRows.Err(); err != nil {
		return domain.AgentThreadDetail{}, err
	}

	linkRows, err := s.db.QueryContext(ctx, `
		SELECT task_id FROM task_agent_threads WHERE thread_id = ? ORDER BY created_at DESC
	`, threadID)
	if err != nil {
		return domain.AgentThreadDetail{}, err
	}
	defer linkRows.Close()

	linkedTaskIDs := make([]string, 0)
	for linkRows.Next() {
		var tid string
		if err := linkRows.Scan(&tid); err != nil {
			return domain.AgentThreadDetail{}, err
		}
		linkedTaskIDs = append(linkedTaskIDs, tid)
	}
	if err := linkRows.Err(); err != nil {
		return domain.AgentThreadDetail{}, err
	}

	t.EvidenceCount = len(evidence)
	t.LinkedTaskCount = len(linkedTaskIDs)
	return domain.AgentThreadDetail{
		Thread:        t,
		Messages:      messages,
		Evidence:      evidence,
		LinkedTaskIDs: linkedTaskIDs,
	}, nil
}

// CountAgentThreads 统计全局未忽略的 Agent 会话总数。
func (s *Store) CountAgentThreads(ctx context.Context) (int, error) {
	var cnt int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM agent_threads WHERE ignored = 0`).Scan(&cnt); err != nil {
		return 0, err
	}
	return cnt, nil
}

// LinkTaskAgentThread 幂等建立任务与 Agent 会话的关联，并将 pending 状态会话推进为 linked。
func (s *Store) LinkTaskAgentThread(ctx context.Context, taskID, threadID string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO task_agent_threads (id, task_id, thread_id, created_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(task_id, thread_id) DO NOTHING
	`, uuid.NewString(), taskID, threadID, now)
	if err != nil {
		return err
	}
	_, _ = s.db.ExecContext(ctx, `UPDATE agent_threads SET triage_state = 'linked' WHERE id = ? AND ignored = 0 AND triage_state = 'pending'`, threadID)
	return nil
}

// UnlinkTaskAgentThread 解除任务与指定 Agent 会话的关联；未命中返回 ErrNotFound。
func (s *Store) UnlinkTaskAgentThread(ctx context.Context, taskID, threadID string) error {
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM task_agent_threads WHERE task_id = ? AND thread_id = ?
	`, taskID, threadID)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// ListTaskAgentThreads 通过 WAL 只读池查询指定任务关联的全部 Agent 会话。
func (s *Store) ListTaskAgentThreads(ctx context.Context, taskID string) ([]domain.AgentThread, error) {
	rows, err := s.reader().QueryContext(ctx, `
		SELECT
			at.id, at.workstation_id, COALESCE(w.name, at.workstation_id),
			at.source, at.external_id, at.title, at.workspace, at.summary,
			at.message_count, at.redacted, at.started_at, at.updated_at, at.synced_at,
			(SELECT COUNT(1) FROM evidence_items ev WHERE ev.thread_id = at.id) AS evidence_count,
			(SELECT COUNT(1) FROM task_agent_threads tat2 WHERE tat2.thread_id = at.id) AS linked_task_count
		FROM task_agent_threads tat
		INNER JOIN agent_threads at ON at.id = tat.thread_id
		LEFT JOIN workstation_nodes w ON w.id = at.workstation_id
		WHERE tat.task_id = ?
		ORDER BY at.updated_at DESC
	`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]domain.AgentThread, 0)
	for rows.Next() {
		var t domain.AgentThread
		var redacted int
		var startedRaw, updatedRaw, syncedRaw string
		if err := rows.Scan(
			&t.ID, &t.WorkstationID, &t.WorkstationName,
			&t.Source, &t.ExternalID, &t.Title, &t.Workspace, &t.Summary,
			&t.MessageCount, &redacted, &startedRaw, &updatedRaw, &syncedRaw,
			&t.EvidenceCount, &t.LinkedTaskCount,
		); err != nil {
			return nil, err
		}
		t.Redacted = redacted != 0
		t.StartedAt = parseTime(startedRaw)
		t.UpdatedAt = parseTime(updatedRaw)
		t.SyncedAt = parseTime(syncedRaw)
		out = append(out, t)
	}
	return out, rows.Err()
}

// --- MCP Independent Client Tokens ---

// ListMCPClients 列出所有独立 MCP 客户端凭据元数据（仅含脱敏前缀，不含明文 Token 与哈希）。
func (s *Store) ListMCPClients(ctx context.Context) ([]domain.MCPClient, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, token_prefix, allow_write, enabled, last_used_at, created_at, updated_at
		FROM mcp_clients
		ORDER BY created_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]domain.MCPClient, 0)
	for rows.Next() {
		c, err := scanMCPClient(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// GetMCPClient 按 ID 查询单个 MCP 客户端配置；未命中返回 ErrNotFound。
func (s *Store) GetMCPClient(ctx context.Context, id string) (domain.MCPClient, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, token_prefix, allow_write, enabled, last_used_at, created_at, updated_at
		FROM mcp_clients
		WHERE id = ?
	`, id)
	c, err := scanMCPClient(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.MCPClient{}, ErrNotFound
	}
	return c, err
}

// FindMCPClientByTokenHash 按 SHA256 Token 哈希检索 MCP 客户端，用于 MCP 传输层独立鉴权。
func (s *Store) FindMCPClientByTokenHash(ctx context.Context, tokenHash string) (domain.MCPClient, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, token_prefix, allow_write, enabled, last_used_at, created_at, updated_at
		FROM mcp_clients
		WHERE token_hash = ?
	`, tokenHash)
	c, err := scanMCPClient(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.MCPClient{}, ErrNotFound
	}
	return c, err
}

// CreateMCPClient 持久化新的 MCP 客户端记录，数据库中仅落盘 tokenHash 与脱敏展示前缀。
func (s *Store) CreateMCPClient(ctx context.Context, c domain.MCPClient, tokenHash string) (domain.MCPClient, error) {
	if c.ID == "" {
		c.ID = uuid.NewString()
	}
	now := time.Now().UTC()
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	}
	c.UpdatedAt = now
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO mcp_clients (id, name, token_hash, token_prefix, allow_write, enabled, last_used_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, '', ?, ?)
	`,
		c.ID, c.Name, tokenHash, c.TokenPrefix,
		boolToInt(c.AllowWrite), boolToInt(c.Enabled),
		c.CreatedAt.UTC().Format(time.RFC3339Nano),
		c.UpdatedAt.UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return domain.MCPClient{}, err
	}
	return c, nil
}

// UpdateMCPClient 修改 MCP 客户端名称、写权限开关（allow_write）或启用状态；未命中返回 ErrNotFound。
func (s *Store) UpdateMCPClient(ctx context.Context, id string, fn func(*domain.MCPClient) error) (domain.MCPClient, error) {
	c, err := s.GetMCPClient(ctx, id)
	if err != nil {
		return domain.MCPClient{}, err
	}
	if err := fn(&c); err != nil {
		return domain.MCPClient{}, err
	}
	c.UpdatedAt = time.Now().UTC()
	_, err = s.db.ExecContext(ctx, `
		UPDATE mcp_clients
		SET name = ?, allow_write = ?, enabled = ?, updated_at = ?
		WHERE id = ?
	`, c.Name, boolToInt(c.AllowWrite), boolToInt(c.Enabled), c.UpdatedAt.UTC().Format(time.RFC3339Nano), c.ID)
	if err != nil {
		return domain.MCPClient{}, err
	}
	return c, nil
}

// RotateMCPClientToken 轮换指定 MCP 客户端的 Token 哈希与前缀，旧 Token 立即失效。
func (s *Store) RotateMCPClientToken(ctx context.Context, id, tokenHash, tokenPrefix string) (domain.MCPClient, error) {
	c, err := s.GetMCPClient(ctx, id)
	if err != nil {
		return domain.MCPClient{}, err
	}
	c.TokenPrefix = tokenPrefix
	c.UpdatedAt = time.Now().UTC()
	_, err = s.db.ExecContext(ctx, `
		UPDATE mcp_clients
		SET token_hash = ?, token_prefix = ?, updated_at = ?
		WHERE id = ?
	`, tokenHash, tokenPrefix, c.UpdatedAt.UTC().Format(time.RFC3339Nano), c.ID)
	if err != nil {
		return domain.MCPClient{}, err
	}
	return c, nil
}

// TouchMCPClientLastUsed 记录 MCP 客户端最近一次鉴权活跃时间。
func (s *Store) TouchMCPClientLastUsed(ctx context.Context, id string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE mcp_clients SET last_used_at = ? WHERE id = ?
	`, at.UTC().Format(time.RFC3339Nano), id)
	return err
}

// DeleteMCPClient 永久删除指定 MCP 客户端凭据；未命中返回 ErrNotFound。
func (s *Store) DeleteMCPClient(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM mcp_clients WHERE id = ?`, id)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

type mcpRowScanner interface {
	Scan(dest ...any) error
}

func scanMCPClient(row mcpRowScanner) (domain.MCPClient, error) {
	var c domain.MCPClient
	var allowWrite, enabled int
	var lastUsedRaw, createdRaw, updatedRaw string
	if err := row.Scan(
		&c.ID, &c.Name, &c.TokenPrefix, &allowWrite, &enabled,
		&lastUsedRaw, &createdRaw, &updatedRaw,
	); err != nil {
		return domain.MCPClient{}, err
	}
	c.AllowWrite = allowWrite != 0
	c.Enabled = enabled != 0
	if strings.TrimSpace(lastUsedRaw) != "" {
		t := parseTime(lastUsedRaw)
		if !t.IsZero() {
			c.LastUsedAt = &t
		}
	}
	c.CreatedAt = parseTime(createdRaw)
	c.UpdatedAt = parseTime(updatedRaw)
	return c, nil
}
