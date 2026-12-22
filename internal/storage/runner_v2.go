// runner_v2.go 实现 AutoRun V2 扩展表的持久化，涵盖结构化执行事件流、运行中实时纠偏指令（Steer）、
// 周期性 Cron 调度计划（AutoRunSchedule）以及级联删除与依赖任务唤醒查询。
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

// --- AutoRun Structured Events ---

// AppendAutoRunEvent 追加一条结构化执行事件；未指定 seq 时自动按该 run_id 当前最大序号递增。
func (s *Store) AppendAutoRunEvent(ctx context.Context, ev domain.AutoRunEvent) (domain.AutoRunEvent, error) {
	if strings.TrimSpace(ev.ID) == "" {
		ev.ID = "ev-" + uuid.NewString()[:10]
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}
	if ev.Seq <= 0 {
		var maxSeq int
		_ = s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM auto_run_events WHERE run_id = ?`, ev.RunID).Scan(&maxSeq)
		ev.Seq = maxSeq + 1
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO auto_run_events (id, run_id, stage, seq, kind, title, body, meta_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		ev.ID, ev.RunID, ev.Stage, ev.Seq, ev.Kind, ev.Title, ev.Body,
		marshalJSON(ev.Meta, "{}"), ev.CreatedAt.Format(time.RFC3339Nano),
	)
	if err != nil {
		return domain.AutoRunEvent{}, err
	}
	return ev, nil
}

// ListAutoRunEvents 按 seq 与时间升序返回指定 AutoRun 的结构化事件流。
func (s *Store) ListAutoRunEvents(ctx context.Context, runID string, limit int) ([]domain.AutoRunEvent, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, run_id, stage, seq, kind, title, body, meta_json, created_at
		FROM auto_run_events
		WHERE run_id = ?
		ORDER BY seq ASC, created_at ASC
		LIMIT ?
	`, runID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.AutoRunEvent, 0)
	for rows.Next() {
		var ev domain.AutoRunEvent
		var metaRaw, createdRaw string
		if err := rows.Scan(&ev.ID, &ev.RunID, &ev.Stage, &ev.Seq, &ev.Kind, &ev.Title, &ev.Body, &metaRaw, &createdRaw); err != nil {
			return nil, err
		}
		if strings.TrimSpace(metaRaw) != "" && metaRaw != "{}" {
			_ = json.Unmarshal([]byte(metaRaw), &ev.Meta)
		}
		ev.CreatedAt = parseTime(createdRaw)
		out = append(out, ev)
	}
	return out, rows.Err()
}

// --- AutoRun Live Steer Messages ---

// CreateAutoRunSteer 向运行中的 AutoRun 写入一条待消费的人工纠偏指令（初始状态 pending）。
func (s *Store) CreateAutoRunSteer(ctx context.Context, runID, message string) (domain.AutoRunSteer, error) {
	st := domain.AutoRunSteer{
		ID:        "steer-" + uuid.NewString()[:8],
		RunID:     strings.TrimSpace(runID),
		Message:   strings.TrimSpace(message),
		Status:    "pending",
		CreatedAt: time.Now().UTC(),
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO auto_run_steers (id, run_id, message, status, applied_at, created_at)
		VALUES (?, ?, ?, 'pending', '', ?)
	`, st.ID, st.RunID, st.Message, st.CreatedAt.Format(time.RFC3339Nano))
	if err != nil {
		return domain.AutoRunSteer{}, err
	}
	return st, nil
}

// MarkAutoRunSteerApplied 标记纠偏指令已被执行器吸收应用并记录时间。
func (s *Store) MarkAutoRunSteerApplied(ctx context.Context, steerID string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
		UPDATE auto_run_steers SET status = 'applied', applied_at = ? WHERE id = ?
	`, now, steerID)
	return err
}

// ListAutoRunSteers 按创建时间升序列出指定 AutoRun 的纠偏指令，可按 status（如 pending）过滤。
func (s *Store) ListAutoRunSteers(ctx context.Context, runID, status string, limit int) ([]domain.AutoRunSteer, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var conds []string
	var args []any
	conds = append(conds, "run_id = ?")
	args = append(args, runID)
	if st := strings.TrimSpace(status); st != "" {
		conds = append(conds, "status = ?")
		args = append(args, st)
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, run_id, message, status, applied_at, created_at
		FROM auto_run_steers
		WHERE `+strings.Join(conds, " AND ")+`
		ORDER BY created_at ASC
		LIMIT ?
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.AutoRunSteer, 0)
	for rows.Next() {
		var st domain.AutoRunSteer
		var appRaw, createdRaw string
		if err := rows.Scan(&st.ID, &st.RunID, &st.Message, &st.Status, &appRaw, &createdRaw); err != nil {
			return nil, err
		}
		if strings.TrimSpace(appRaw) != "" {
			t := parseTime(appRaw)
			if !t.IsZero() {
				st.AppliedAt = &t
			}
		}
		st.CreatedAt = parseTime(createdRaw)
		out = append(out, st)
	}
	return out, rows.Err()
}

// --- Recurring Cron Schedules (Autopilot) ---

// ListAutoRunSchedules 返回全部周期性 Autopilot 调度计划及关联的任务/Runner 名称。
func (s *Store) ListAutoRunSchedules(ctx context.Context) ([]domain.AutoRunSchedule, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT sc.id, sc.name, sc.cron_expr, sc.task_id, COALESCE(t.title, ''),
		       sc.template_id, sc.runner_id, COALESCE(ag.name, ''),
		       sc.execution_mode, sc.workstation_id, sc.delivery_policy, sc.contract_json,
		       sc.overlap_policy, sc.enabled, sc.last_run_id, sc.last_run_status,
		       sc.last_triggered_at, sc.created_at, sc.updated_at
		FROM auto_run_schedules sc
		LEFT JOIN tasks t ON t.id = sc.task_id
		LEFT JOIN agent_runners ag ON ag.id = sc.runner_id
		ORDER BY sc.created_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.AutoRunSchedule, 0)
	for rows.Next() {
		sc, err := scanAutoRunSchedule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}

// GetAutoRunSchedule 按 ID 查询单个周期调度计划；未命中返回 ErrNotFound。
func (s *Store) GetAutoRunSchedule(ctx context.Context, id string) (domain.AutoRunSchedule, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT sc.id, sc.name, sc.cron_expr, sc.task_id, COALESCE(t.title, ''),
		       sc.template_id, sc.runner_id, COALESCE(ag.name, ''),
		       sc.execution_mode, sc.workstation_id, sc.delivery_policy, sc.contract_json,
		       sc.overlap_policy, sc.enabled, sc.last_run_id, sc.last_run_status,
		       sc.last_triggered_at, sc.created_at, sc.updated_at
		FROM auto_run_schedules sc
		LEFT JOIN tasks t ON t.id = sc.task_id
		LEFT JOIN agent_runners ag ON ag.id = sc.runner_id
		WHERE sc.id = ?
	`, id)
	sc, err := scanAutoRunSchedule(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.AutoRunSchedule{}, ErrNotFound
	}
	return sc, err
}

// CreateAutoRunSchedule 创建周期性执行计划，补全默认执行模式、交付策略与重叠策略（skip_if_running）。
func (s *Store) CreateAutoRunSchedule(ctx context.Context, sc domain.AutoRunSchedule) (domain.AutoRunSchedule, error) {
	if strings.TrimSpace(sc.ID) == "" {
		sc.ID = "sched-" + uuid.NewString()[:8]
	}
	if strings.TrimSpace(sc.ExecutionMode) == "" {
		sc.ExecutionMode = "local_runner"
	}
	if strings.TrimSpace(sc.DeliveryPolicy) == "" {
		sc.DeliveryPolicy = "local_branch_only"
	}
	if strings.TrimSpace(sc.OverlapPolicy) == "" {
		sc.OverlapPolicy = "skip_if_running"
	}
	now := time.Now().UTC()
	sc.CreatedAt = now
	sc.UpdatedAt = now
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO auto_run_schedules (
			id, name, cron_expr, task_id, template_id, runner_id, execution_mode, workstation_id,
			delivery_policy, contract_json, overlap_policy, enabled,
			last_run_id, last_run_status, last_triggered_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', '', ?, ?)
	`,
		sc.ID, sc.Name, sc.CronExpr, sc.TaskID, sc.TemplateID, sc.RunnerID, sc.ExecutionMode, sc.WorkstationID,
		sc.DeliveryPolicy, marshalJSON(sc.Contract, "{}"), sc.OverlapPolicy, boolToInt(sc.Enabled),
		now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano),
	)
	if err != nil {
		return domain.AutoRunSchedule{}, err
	}
	return s.GetAutoRunSchedule(ctx, sc.ID)
}

// UpdateAutoRunSchedule 通过回调修改调度计划配置或最近触发记录；未命中返回 ErrNotFound。
func (s *Store) UpdateAutoRunSchedule(ctx context.Context, id string, fn func(*domain.AutoRunSchedule) error) (domain.AutoRunSchedule, error) {
	sc, err := s.GetAutoRunSchedule(ctx, id)
	if err != nil {
		return domain.AutoRunSchedule{}, err
	}
	if err := fn(&sc); err != nil {
		return domain.AutoRunSchedule{}, err
	}
	sc.UpdatedAt = time.Now().UTC()
	trigRaw := ""
	if sc.LastTriggeredAt != nil && !sc.LastTriggeredAt.IsZero() {
		trigRaw = sc.LastTriggeredAt.UTC().Format(time.RFC3339Nano)
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE auto_run_schedules
		SET name = ?, cron_expr = ?, task_id = ?, template_id = ?, runner_id = ?,
		    execution_mode = ?, workstation_id = ?, delivery_policy = ?, contract_json = ?,
		    overlap_policy = ?, enabled = ?, last_run_id = ?, last_run_status = ?,
		    last_triggered_at = ?, updated_at = ?
		WHERE id = ?
	`,
		sc.Name, sc.CronExpr, sc.TaskID, sc.TemplateID, sc.RunnerID,
		sc.ExecutionMode, sc.WorkstationID, sc.DeliveryPolicy, marshalJSON(sc.Contract, "{}"),
		sc.OverlapPolicy, boolToInt(sc.Enabled), sc.LastRunID, sc.LastRunStatus,
		trigRaw, sc.UpdatedAt.Format(time.RFC3339Nano), sc.ID,
	)
	if err != nil {
		return domain.AutoRunSchedule{}, err
	}
	return s.GetAutoRunSchedule(ctx, sc.ID)
}

// DeleteAutoRunSchedule 删除指定周期调度计划；未命中返回 ErrNotFound。
func (s *Store) DeleteAutoRunSchedule(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM auto_run_schedules WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteAutoRun 在单事务内永久删除 AutoRun 及其全部子表记录（events/steers/decisions/stages），
// 并解除其他 Run 的 depends_on_run_id 引用与 Schedule 的 last_run_id 悬空指针；绝不修改任务进展记录。
func (s *Store) DeleteAutoRun(ctx context.Context, runID string) error {
	id := strings.TrimSpace(runID)
	if id == "" {
		return ErrNotFound
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, q := range []string{
		`DELETE FROM auto_run_events WHERE run_id = ?`,
		`DELETE FROM auto_run_steers WHERE run_id = ?`,
		`DELETE FROM auto_run_decisions WHERE run_id = ?`,
		`DELETE FROM auto_run_stages WHERE run_id = ?`,
		`UPDATE auto_runs SET depends_on_run_id = '' WHERE depends_on_run_id = ?`,
		`UPDATE auto_run_schedules SET last_run_id = '', last_run_status = '' WHERE last_run_id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, id); err != nil {
			return err
		}
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM auto_runs WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// HasActiveRunForSchedule 检查指定周期计划是否已有尚未结束的 Run，用于实现 skip_if_running 防重叠策略。
func (s *Store) HasActiveRunForSchedule(ctx context.Context, scheduleID string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(1) FROM auto_runs
		WHERE schedule_id = ? AND status IN ('queued', 'claimed', 'running', 'waiting_input')
	`, scheduleID).Scan(&n)
	return n > 0, err
}

// ListActiveLocalAutoRuns 列出本机执行模式（local_runner）中处于 claimed/running 的记录，供服务启动时做孤儿恢复检测。
func (s *Store) ListActiveLocalAutoRuns(ctx context.Context) ([]domain.AutoRun, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT ar.id, ar.task_id, COALESCE(t.title, ''), ar.template_id, COALESCE(wt.name, ar.template_id),
		       ar.runner_id, COALESCE(ag.name, ''), ar.execution_mode, ar.workstation_id,
		       ar.repo_path, ar.base_branch, ar.work_branch, ar.worktree_path, ar.worktree_cleaned,
		       ar.schedule_mode, ar.schedule_window, ar.scheduled_at, ar.delivery_policy, ar.contract_json,
		       ar.status, ar.current_stage, ar.fix_rounds_used, ar.commit_sha, ar.diff_summary, ar.diff_files, ar.diff_lines,
		       ar.output_md, ar.review_md, ar.review_passed, ar.mr_url, ar.error_msg,
		       ar.failure_category, ar.attempt_count, ar.max_attempts, ar.active_runner_id, ar.cli_session_id,
		       ar.last_heartbeat_at, ar.depends_on_run_id, ar.trigger_on, ar.schedule_id,
		       ar.claimed_by, ar.started_at, ar.finished_at, ar.created_at, ar.updated_at
		FROM auto_runs ar
		LEFT JOIN tasks t ON t.id = ar.task_id
		LEFT JOIN workflow_templates wt ON wt.id = ar.template_id
		LEFT JOIN agent_runners ag ON ag.id = ar.runner_id
		WHERE ar.execution_mode = 'local_runner' AND ar.status IN ('claimed', 'running')
		ORDER BY ar.created_at ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.AutoRun, 0)
	for rows.Next() {
		r, err := scanAutoRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListDependentQueuedAutoRuns 查询依赖指定父 Run 且处于 queued 状态的下游执行，供父 Run 终态后评估触发条件。
func (s *Store) ListDependentQueuedAutoRuns(ctx context.Context, parentRunID string) ([]domain.AutoRun, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT ar.id, ar.task_id, COALESCE(t.title, ''), ar.template_id, COALESCE(wt.name, ar.template_id),
		       ar.runner_id, COALESCE(ag.name, ''), ar.execution_mode, ar.workstation_id,
		       ar.repo_path, ar.base_branch, ar.work_branch, ar.worktree_path, ar.worktree_cleaned,
		       ar.schedule_mode, ar.schedule_window, ar.scheduled_at, ar.delivery_policy, ar.contract_json,
		       ar.status, ar.current_stage, ar.fix_rounds_used, ar.commit_sha, ar.diff_summary, ar.diff_files, ar.diff_lines,
		       ar.output_md, ar.review_md, ar.review_passed, ar.mr_url, ar.error_msg,
		       ar.failure_category, ar.attempt_count, ar.max_attempts, ar.active_runner_id, ar.cli_session_id,
		       ar.last_heartbeat_at, ar.depends_on_run_id, ar.trigger_on, ar.schedule_id,
		       ar.claimed_by, ar.started_at, ar.finished_at, ar.created_at, ar.updated_at
		FROM auto_runs ar
		LEFT JOIN tasks t ON t.id = ar.task_id
		LEFT JOIN workflow_templates wt ON wt.id = ar.template_id
		LEFT JOIN agent_runners ag ON ag.id = ar.runner_id
		WHERE ar.depends_on_run_id = ? AND ar.status = 'queued'
		ORDER BY ar.created_at ASC
	`, parentRunID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.AutoRun, 0)
	for rows.Next() {
		r, err := scanAutoRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func scanAutoRunSchedule(row mcpRowScanner) (domain.AutoRunSchedule, error) {
	var sc domain.AutoRunSchedule
	var contractRaw, trigRaw, createdRaw, updatedRaw string
	var enabled int
	if err := row.Scan(
		&sc.ID, &sc.Name, &sc.CronExpr, &sc.TaskID, &sc.TaskTitle,
		&sc.TemplateID, &sc.RunnerID, &sc.RunnerName,
		&sc.ExecutionMode, &sc.WorkstationID, &sc.DeliveryPolicy, &contractRaw,
		&sc.OverlapPolicy, &enabled, &sc.LastRunID, &sc.LastRunStatus,
		&trigRaw, &createdRaw, &updatedRaw,
	); err != nil {
		return domain.AutoRunSchedule{}, err
	}
	sc.Enabled = enabled != 0
	_ = json.Unmarshal([]byte(contractRaw), &sc.Contract)
	if strings.TrimSpace(trigRaw) != "" {
		t := parseTime(trigRaw)
		if !t.IsZero() {
			sc.LastTriggeredAt = &t
		}
	}
	sc.CreatedAt = parseTime(createdRaw)
	sc.UpdatedAt = parseTime(updatedRaw)
	return sc, nil
}
