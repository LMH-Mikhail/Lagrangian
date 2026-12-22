// runner_metrics.go 提供面向 Runner 模板可靠性与阶段耗时瓶颈分析的轻量只读指标查询。
// 查询统一走 SQLite WAL 只读连接池并裁剪大字段（如日志正文与完整契约），控制聚合内存开销。
package storage

import (
	"context"
	"strings"
	"time"
)

// RunnerRunMetricRow 表示单次 AutoRun 执行的轻量统计投影。
type RunnerRunMetricRow struct {
	ID              string
	TemplateID      string
	Status          string
	FailureCategory string
	ErrorMsg        string
	AttemptCount    int
	StartedAt       *time.Time
	FinishedAt      *time.Time
	CreatedAt       time.Time
}

// RunnerStageMetricRow 表示单次阶段执行的轻量统计投影（附带父级 template_id）。
type RunnerStageMetricRow struct {
	RunID      string
	TemplateID string
	Stage      string
	Status     string
	StartedAt  *time.Time
	FinishedAt *time.Time
}

// ListAutoRunMetricsRows 在 SQLite WAL 只读池上拉取轻量 Run 指标行，供核心层聚合成功率、重试率与失败分类。
func (s *Store) ListAutoRunMetricsRows(ctx context.Context, since *time.Time) ([]RunnerRunMetricRow, error) {
	query := `
		SELECT id, template_id, status, COALESCE(failure_category, ''), COALESCE(error_msg, ''),
		       COALESCE(attempt_count, 0), COALESCE(started_at, ''), COALESCE(finished_at, ''), created_at
		FROM auto_runs
	`
	var args []any
	if since != nil && !since.IsZero() {
		query += ` WHERE created_at >= ?`
		args = append(args, since.UTC().Format(time.RFC3339Nano))
	}
	query += ` ORDER BY created_at DESC`

	rows, err := s.reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []RunnerRunMetricRow
	for rows.Next() {
		var r RunnerRunMetricRow
		var startedRaw, finishedRaw, createdRaw string
		if err := rows.Scan(
			&r.ID, &r.TemplateID, &r.Status, &r.FailureCategory, &r.ErrorMsg,
			&r.AttemptCount, &startedRaw, &finishedRaw, &createdRaw,
		); err != nil {
			return nil, err
		}
		r.TemplateID = strings.TrimSpace(r.TemplateID)
		r.Status = strings.TrimSpace(r.Status)
		r.FailureCategory = strings.TrimSpace(r.FailureCategory)
		if strings.TrimSpace(startedRaw) != "" {
			if t := parseTime(startedRaw); !t.IsZero() {
				r.StartedAt = &t
			}
		}
		if strings.TrimSpace(finishedRaw) != "" {
			if t := parseTime(finishedRaw); !t.IsZero() {
				r.FinishedAt = &t
			}
		}
		r.CreatedAt = parseTime(createdRaw)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListAutoRunStageMetricsRows 在 SQLite WAL 只读池上拉取各阶段执行记录，用于识别耗时瓶颈与失败热点阶段。
func (s *Store) ListAutoRunStageMetricsRows(ctx context.Context, since *time.Time) ([]RunnerStageMetricRow, error) {
	query := `
		SELECT st.run_id, r.template_id, st.stage, st.status,
		       COALESCE(st.started_at, ''), COALESCE(st.finished_at, '')
		FROM auto_run_stages st
		JOIN auto_runs r ON r.id = st.run_id
	`
	var args []any
	if since != nil && !since.IsZero() {
		query += ` WHERE r.created_at >= ?`
		args = append(args, since.UTC().Format(time.RFC3339Nano))
	}

	rows, err := s.reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []RunnerStageMetricRow
	for rows.Next() {
		var row RunnerStageMetricRow
		var startedRaw, finishedRaw string
		if err := rows.Scan(
			&row.RunID, &row.TemplateID, &row.Stage, &row.Status,
			&startedRaw, &finishedRaw,
		); err != nil {
			return nil, err
		}
		row.TemplateID = strings.TrimSpace(row.TemplateID)
		row.Stage = strings.TrimSpace(row.Stage)
		row.Status = strings.TrimSpace(row.Status)
		if strings.TrimSpace(startedRaw) != "" {
			if t := parseTime(startedRaw); !t.IsZero() {
				row.StartedAt = &t
			}
		}
		if strings.TrimSpace(finishedRaw) != "" {
			if t := parseTime(finishedRaw); !t.IsZero() {
				row.FinishedAt = &t
			}
		}
		out = append(out, row)
	}
	return out, rows.Err()
}
