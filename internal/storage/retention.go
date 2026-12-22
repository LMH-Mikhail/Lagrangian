// 文件职责：提供 SQLite 表行数统计、WAL 检查点回收及各过程/历史表的 Dry-Run 统计与保留周期裁剪查询。
// 关键不变量：所有清理操作均受保留天数 > 0 门控，绝不触碰核心业务资产表（tasks/task_progress/attachments/knowledge_*）；
// 未关联任务对话裁剪强制排除存在于 task_agent_threads 中的已绑定会话，报告快照裁剪至少为每个模板保留最新 1 条。
package storage

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

// RetentionTableMeta 描述可观测表及其展示分类（process / history / core）。
var retentionStatsTables = []struct {
	Table string
	Label string
	Group string
}{
	{Table: "outbox_messages", Label: "机器人发件箱", Group: "process"},
	{Table: "bot_pending_actions", Label: "机器人待确认操作", Group: "process"},
	{Table: "branch_action_jobs", Label: "Git 分支操作记录", Group: "process"},
	{Table: "auto_run_events", Label: "自动执行实时事件", Group: "process"},
	{Table: "auto_run_steers", Label: "自动执行插话记录", Group: "process"},
	{Table: "auto_runs", Label: "自动执行记录", Group: "history"},
	{Table: "auto_run_stages", Label: "自动执行步骤记录", Group: "history"},
	{Table: "external_runs", Label: "外部编排同步记录", Group: "history"},
	{Table: "report_snapshots", Label: "工作报告历史快照", Group: "history"},
	{Table: "agent_threads", Label: "AI 对话索引", Group: "history"},
	{Table: "agent_messages", Label: "AI 对话消息正文", Group: "history"},
	{Table: "tasks", Label: "任务台账（红线资产）", Group: "core"},
	{Table: "task_progress", Label: "工作进展（红线资产）", Group: "core"},
	{Table: "attachments", Label: "任务附件（红线资产）", Group: "core"},
	{Table: "knowledge_docs", Label: "知识库文档（红线资产）", Group: "core"},
}

// GetStorageTableStats 返回各核心表与过程/历史表的当前行数统计（只读查询）。
func (s *Store) GetStorageTableStats(ctx context.Context) ([]domain.StorageTableStat, error) {
	out := make([]domain.StorageTableStat, 0, len(retentionStatsTables))
	for _, spec := range retentionStatsTables {
		var count int64
		if err := s.reader().QueryRowContext(ctx, `SELECT COUNT(1) FROM `+spec.Table).Scan(&count); err != nil {
			continue
		}
		out = append(out, domain.StorageTableStat{
			Table: spec.Table,
			Label: spec.Label,
			Group: spec.Group,
			Rows:  count,
		})
	}
	return out, nil
}

// CheckpointWAL 执行 SQLite WAL 截断检查点，在批量删除历史行后回收 WAL 文件占用的磁盘空间。
func (s *Store) CheckpointWAL(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	return err
}

// PruneOutboxMessages 统计或清理早于 cutoff 的已发送（sent）与死信（dead）发件箱记录；
// pending/failed 重试中消息始终保留。
func (s *Store) PruneOutboxMessages(ctx context.Context, cutoff time.Time, dryRun bool) (int64, error) {
	cut := cutoff.UTC().Format(time.RFC3339)
	const where = `status IN ('sent', 'dead') AND CASE WHEN sent_at <> '' THEN sent_at ELSE updated_at END < ?`
	if dryRun {
		return s.countWhere(ctx, "outbox_messages", where, cut)
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM outbox_messages WHERE `+where, cut)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// PruneBotPendingActions 统计或清理早于 cutoff 且已完成/取消/已过期的机器人高风险确认记录。
func (s *Store) PruneBotPendingActions(ctx context.Context, cutoff time.Time, dryRun bool) (int64, error) {
	cut := cutoff.UTC().Format(time.RFC3339)
	now := time.Now().UTC().Format(time.RFC3339)
	const where = `(status <> 'pending' OR expires_at < ?) AND created_at < ?`
	if dryRun {
		return s.countWhere(ctx, "bot_pending_actions", where, now, cut)
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM bot_pending_actions WHERE `+where, now, cut)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// PruneBranchActionJobs 统计或清理早于 cutoff 的非运行态或已过期分支操作记录。
func (s *Store) PruneBranchActionJobs(ctx context.Context, cutoff time.Time, dryRun bool) (int64, error) {
	cut := cutoff.UTC().Format(time.RFC3339)
	now := time.Now().UTC().Format(time.RFC3339)
	const where = `status NOT IN ('queued', 'running') AND (status <> 'preview' OR expires_at < ?) AND updated_at < ?`
	if dryRun {
		return s.countWhere(ctx, "branch_action_jobs", where, now, cut)
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM branch_action_jobs WHERE `+where, now, cut)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// PruneAutoRunEventsAndSteers 统计或清理所属运行已终态（或已删除）且早于 cutoff 的实时事件流与插话记录；
// 保留 auto_runs 主记录、结论 Markdown 与阶段摘要不受影响。
func (s *Store) PruneAutoRunEventsAndSteers(ctx context.Context, cutoff time.Time, dryRun bool) (int64, error) {
	cut := cutoff.UTC().Format(time.RFC3339)
	const eventWhere = `created_at < ? AND NOT EXISTS (SELECT 1 FROM auto_runs r WHERE r.id = auto_run_events.run_id AND r.status IN ('queued', 'claimed', 'running', 'waiting_input'))`
	const steerWhere = `created_at < ? AND NOT EXISTS (SELECT 1 FROM auto_runs r WHERE r.id = auto_run_steers.run_id AND r.status IN ('queued', 'claimed', 'running', 'waiting_input'))`
	if dryRun {
		c1, err := s.countWhere(ctx, "auto_run_events", eventWhere, cut)
		if err != nil {
			return 0, err
		}
		c2, err := s.countWhere(ctx, "auto_run_steers", steerWhere, cut)
		if err != nil {
			return 0, err
		}
		return c1 + c2, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	r1, err := tx.ExecContext(ctx, `DELETE FROM auto_run_events WHERE `+eventWhere, cut)
	if err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	r2, err := tx.ExecContext(ctx, `DELETE FROM auto_run_steers WHERE `+steerWhere, cut)
	if err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	n1, _ := r1.RowsAffected()
	n2, _ := r2.RowsAffected()
	return n1 + n2, nil
}

// ListStaleWorktreeAutoRuns 列出满足状态集且完成时间早于 cutoff、尚未清理本地 Worktree 的自主执行记录。
func (s *Store) ListStaleWorktreeAutoRuns(ctx context.Context, statuses []string, cutoff time.Time) ([]domain.AutoRun, error) {
	if len(statuses) == 0 {
		return nil, nil
	}
	cut := cutoff.UTC().Format(time.RFC3339)
	ph := make([]string, len(statuses))
	args := make([]any, 0, len(statuses)+1)
	for i, st := range statuses {
		ph[i] = "?"
		args = append(args, st)
	}
	args = append(args, cut)
	query := fmt.Sprintf(`
		SELECT id FROM auto_runs
		WHERE execution_mode = 'local_runner'
		  AND worktree_cleaned = 0
		  AND worktree_path <> ''
		  AND status IN (%s)
		  AND CASE WHEN finished_at <> '' THEN finished_at ELSE updated_at END < ?
		ORDER BY updated_at ASC
	`, strings.Join(ph, ","))
	rows, err := s.reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	_ = rows.Close()
	out := make([]domain.AutoRun, 0, len(ids))
	for _, id := range ids {
		det, derr := s.GetAutoRunDetail(ctx, id)
		if derr == nil {
			out = append(out, det.Run)
		}
	}
	return out, nil
}

// AutoRunRetentionMeta 提供产物目录清理所需的运行状态、Worktree 路径与终态时间戳快照。
type AutoRunRetentionMeta struct {
	ID              string
	Status          string
	WorktreePath    string
	WorktreeCleaned bool
	FinishedAt      time.Time
	UpdatedAt       time.Time
}

// ListAutoRunRetentionMeta 返回全部自主执行记录的轻量生命周期元数据（供磁盘产物/孤儿目录校验）。
func (s *Store) ListAutoRunRetentionMeta(ctx context.Context) ([]AutoRunRetentionMeta, error) {
	rows, err := s.reader().QueryContext(ctx, `
		SELECT id, status, worktree_path, worktree_cleaned, finished_at, updated_at
		FROM auto_runs
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AutoRunRetentionMeta
	for rows.Next() {
		var m AutoRunRetentionMeta
		var cleaned int
		var finRaw, updRaw string
		if err := rows.Scan(&m.ID, &m.Status, &m.WorktreePath, &cleaned, &finRaw, &updRaw); err != nil {
			return nil, err
		}
		m.WorktreeCleaned = cleaned != 0
		if finRaw != "" {
			if t, err := time.Parse(time.RFC3339, finRaw); err == nil {
				m.FinishedAt = t
			}
		}
		if updRaw != "" {
			if t, err := time.Parse(time.RFC3339, updRaw); err == nil {
				m.UpdatedAt = t
			}
		}
		out = append(out, m)
	}
	return out, nil
}

// ListExpiredTerminalAutoRuns 列出完成时间早于 cutoff 的终态自主执行主记录（供删除前先清理 Worktree 与产物）。
func (s *Store) ListExpiredTerminalAutoRuns(ctx context.Context, cutoff time.Time) ([]domain.AutoRun, error) {
	cut := cutoff.UTC().Format(time.RFC3339)
	rows, err := s.reader().QueryContext(ctx, `
		SELECT id FROM auto_runs
		WHERE status IN ('succeeded', 'failed', 'canceled', 'needs_review')
		  AND CASE WHEN finished_at <> '' THEN finished_at ELSE updated_at END < ?
		ORDER BY updated_at ASC
	`, cut)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	_ = rows.Close()
	out := make([]domain.AutoRun, 0, len(ids))
	for _, id := range ids {
		det, derr := s.GetAutoRunDetail(ctx, id)
		if derr == nil {
			out = append(out, det.Run)
		}
	}
	return out, nil
}

// DeleteAutoRunCascade 在单事务内彻底删除一条终态自主执行记录及其附属的阶段、事件、插话与决策表行。
func (s *Store) DeleteAutoRunCascade(ctx context.Context, runID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	for _, stmt := range []string{
		`DELETE FROM auto_run_events WHERE run_id = ?`,
		`DELETE FROM auto_run_steers WHERE run_id = ?`,
		`DELETE FROM auto_run_decisions WHERE run_id = ?`,
		`DELETE FROM auto_run_stages WHERE run_id = ?`,
		`DELETE FROM auto_runs WHERE id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, runID); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// PruneExternalRuns 统计或清理终态（succeeded/failed/canceled）且同步时间早于 cutoff 的外部编排记录。
func (s *Store) PruneExternalRuns(ctx context.Context, cutoff time.Time, dryRun bool) (int64, error) {
	cut := cutoff.UTC().Format(time.RFC3339)
	const where = `run_status IN ('succeeded', 'failed', 'canceled') AND CASE WHEN completed_at <> '' THEN completed_at ELSE updated_at END < ?`
	if dryRun {
		return s.countWhere(ctx, "external_runs", where, cut)
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM external_runs WHERE `+where, cut)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// PruneReportSnapshots 统计或清理早于 cutoff 的历史工作报告快照，同时为每个 config_id 强制保留最新 1 条快照。
func (s *Store) PruneReportSnapshots(ctx context.Context, cutoff time.Time, dryRun bool) (int64, error) {
	cut := cutoff.UTC().Format(time.RFC3339)
	const where = `created_at < ? AND id NOT IN (
		SELECT id FROM (
			SELECT id, ROW_NUMBER() OVER (PARTITION BY config_id ORDER BY created_at DESC) AS rn
			FROM report_snapshots
		) WHERE rn = 1
	)`
	if dryRun {
		return s.countWhere(ctx, "report_snapshots", where, cut)
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM report_snapshots WHERE `+where, cut)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// PruneUnlinkedAgentThreads 统计或清理未关联任何任务且最后更新时间早于 cutoff 的旧 AI 对话记录
// （含 ignored = 1 墓碑，级联删除其 agent_messages 与 evidence_items；已被任务绑定的对话永不删除）。
func (s *Store) PruneUnlinkedAgentThreads(ctx context.Context, cutoff time.Time, dryRun bool) (int64, error) {
	cut := cutoff.UTC().Format(time.RFC3339)
	const where = `updated_at < ? AND NOT EXISTS (SELECT 1 FROM task_agent_threads tat WHERE tat.thread_id = agent_threads.id)`
	if dryRun {
		return s.countWhere(ctx, "agent_threads", where, cut)
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM agent_threads WHERE `+where, cut)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Store) countWhere(ctx context.Context, table, where string, args ...any) (int64, error) {
	var count int64
	if err := s.reader().QueryRowContext(ctx, `SELECT COUNT(1) FROM `+table+` WHERE `+where, args...).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}
