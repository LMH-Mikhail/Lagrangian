// external_runs.go 实现外部自动化执行平台（External Runner）同步记录的持久化与任务归属关联。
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

// ExternalRunFilter 定义外部执行记录的组合查询条件。
type ExternalRunFilter struct {
	ConnectionID string
	Provider     string
	TaskID       string
	Status       string
	Since        string // YYYY-MM-DD or RFC3339
	Until        string // YYYY-MM-DD or RFC3339
	Limit        int
}

// UpsertExternalRun 按 (connection_id, external_run_id) 幂等写入或更新外部执行记录，返回 (记录, 是否发生变更, 错误)。
//
// 关联保护与写优化契约：
//   - 已有人工绑定（link_source == "manual"）无条件保留，不被后续自动同步覆盖；
//   - 若全部业务字段与存量完全一致，直接跳过 SQLite UPDATE 并返回 changed=false，减少单写连接争用。
func (s *Store) UpsertExternalRun(ctx context.Context, run domain.ExternalRun) (domain.ExternalRun, bool, error) {
	now := time.Now().UTC()
	if strings.TrimSpace(run.ID) == "" {
		run.ID = "extrun-" + uuid.NewString()[:8]
	}
	if run.SyncedAt.IsZero() {
		run.SyncedAt = now
	}
	if run.CreatedAt.IsZero() {
		run.CreatedAt = now
	}
	run.UpdatedAt = now
	if strings.TrimSpace(run.RunStatus) == "" {
		run.RunStatus = "queued"
	}

	var (
		existingID, existingProvider, existingWorkspace, existingIssueID, existingKey string
		existingParentKey, existingProject, existingAgent, existingTitle              string
		existingIssueStatus, existingRunStatus, existingStarted, existingCompleted    string
		existingDuration                                                              int
		existingSummary, existingErrMsg, existingWebURL                               string
		existingTaskID, existingLinkSource, existingCreated, existingSynced           string
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT id, provider, workspace_name, external_issue_id, external_key,
		       parent_key, project_name, agent_name, title,
		       issue_status, run_status, started_at, completed_at,
		       duration_sec, result_summary, error_message, web_url,
		       task_id, link_source, created_at, synced_at
		FROM external_runs
		WHERE connection_id = ? AND external_run_id = ?
	`, run.ConnectionID, run.ExternalRunID).Scan(
		&existingID, &existingProvider, &existingWorkspace, &existingIssueID, &existingKey,
		&existingParentKey, &existingProject, &existingAgent, &existingTitle,
		&existingIssueStatus, &existingRunStatus, &existingStarted, &existingCompleted,
		&existingDuration, &existingSummary, &existingErrMsg, &existingWebURL,
		&existingTaskID, &existingLinkSource, &existingCreated, &existingSynced,
	)

	if err == nil {
		// Preserve manual task link unconditionally, and keep an existing auto link
		// if the incoming record has no task_id.
		if existingLinkSource == "manual" {
			run.TaskID = existingTaskID
			run.LinkSource = existingLinkSource
		} else if existingTaskID != "" && strings.TrimSpace(run.TaskID) == "" {
			run.TaskID = existingTaskID
			run.LinkSource = existingLinkSource
		}
		run.ID = existingID
		run.CreatedAt = parseTime(existingCreated)

		// Skip redundant SQLite UPDATE when all business fields are identical.
		if existingProvider == run.Provider &&
			existingWorkspace == run.WorkspaceName &&
			existingIssueID == run.ExternalIssueID &&
			existingKey == run.ExternalKey &&
			existingParentKey == run.ParentKey &&
			existingProject == run.ProjectName &&
			existingAgent == run.AgentName &&
			existingTitle == run.Title &&
			existingIssueStatus == run.IssueStatus &&
			existingRunStatus == run.RunStatus &&
			existingStarted == run.StartedAt &&
			existingCompleted == run.CompletedAt &&
			existingDuration == run.DurationSec &&
			existingSummary == run.ResultSummary &&
			existingErrMsg == run.ErrorMessage &&
			existingWebURL == run.WebURL &&
			existingTaskID == run.TaskID &&
			existingLinkSource == run.LinkSource {
			run.SyncedAt = parseTime(existingSynced)
			return run, false, nil
		}

		_, uerr := s.db.ExecContext(ctx, `
			UPDATE external_runs
			SET provider = ?, workspace_name = ?, external_issue_id = ?, external_key = ?,
			    parent_key = ?, project_name = ?, agent_name = ?, title = ?,
			    issue_status = ?, run_status = ?, started_at = ?, completed_at = ?,
			    duration_sec = ?, result_summary = ?, error_message = ?, web_url = ?,
			    task_id = ?, link_source = ?, synced_at = ?, updated_at = ?
			WHERE id = ?
		`,
			run.Provider, run.WorkspaceName, run.ExternalIssueID, run.ExternalKey,
			run.ParentKey, run.ProjectName, run.AgentName, run.Title,
			run.IssueStatus, run.RunStatus, run.StartedAt, run.CompletedAt,
			run.DurationSec, run.ResultSummary, run.ErrorMessage, run.WebURL,
			run.TaskID, run.LinkSource, run.SyncedAt.Format(time.RFC3339Nano), run.UpdatedAt.Format(time.RFC3339Nano),
			run.ID,
		)
		if uerr != nil {
			return domain.ExternalRun{}, false, uerr
		}
		return run, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return domain.ExternalRun{}, false, err
	}

	_, ierr := s.db.ExecContext(ctx, `
		INSERT INTO external_runs (
			id, connection_id, provider, workspace_name, external_issue_id, external_key,
			external_run_id, parent_key, project_name, agent_name, title,
			issue_status, run_status, started_at, completed_at, duration_sec,
			result_summary, error_message, web_url, task_id, link_source,
			synced_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		run.ID, run.ConnectionID, run.Provider, run.WorkspaceName, run.ExternalIssueID, run.ExternalKey,
		run.ExternalRunID, run.ParentKey, run.ProjectName, run.AgentName, run.Title,
		run.IssueStatus, run.RunStatus, run.StartedAt, run.CompletedAt, run.DurationSec,
		run.ResultSummary, run.ErrorMessage, run.WebURL, run.TaskID, run.LinkSource,
		run.SyncedAt.Format(time.RFC3339Nano), run.CreatedAt.Format(time.RFC3339Nano), run.UpdatedAt.Format(time.RFC3339Nano),
	)
	if ierr != nil {
		return domain.ExternalRun{}, false, ierr
	}
	return run, true, nil
}

// GetExternalRun 按 ID 查询单条外部执行记录及关联任务标题；未命中返回 ErrNotFound。
func (s *Store) GetExternalRun(ctx context.Context, id string) (domain.ExternalRun, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT er.id, er.connection_id, er.provider, er.workspace_name, er.external_issue_id, er.external_key,
		       er.external_run_id, er.parent_key, er.project_name, er.agent_name, er.title,
		       er.issue_status, er.run_status, er.started_at, er.completed_at, er.duration_sec,
		       er.result_summary, er.error_message, er.web_url, er.task_id, COALESCE(t.title, ''),
		       er.link_source, er.synced_at, er.created_at, er.updated_at
		FROM external_runs er
		LEFT JOIN tasks t ON t.id = er.task_id
		WHERE er.id = ?
	`, id)
	run, err := scanExternalRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ExternalRun{}, ErrNotFound
	}
	return run, err
}

// ListExternalRuns 按连接、驱动、任务、状态与时间范围筛选外部执行记录，按开始/同步时间倒序分页返回。
func (s *Store) ListExternalRuns(ctx context.Context, f ExternalRunFilter) ([]domain.ExternalRun, error) {
	var conds []string
	var args []any
	if v := strings.TrimSpace(f.ConnectionID); v != "" {
		conds = append(conds, "er.connection_id = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(f.Provider); v != "" {
		conds = append(conds, "er.provider = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(f.TaskID); v != "" {
		conds = append(conds, "er.task_id = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(f.Status); v != "" {
		conds = append(conds, "er.run_status = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(f.Since); v != "" {
		conds = append(conds, "COALESCE(NULLIF(er.started_at, ''), er.created_at) >= ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(f.Until); v != "" {
		conds = append(conds, "COALESCE(NULLIF(er.started_at, ''), er.created_at) <= ?")
		args = append(args, v)
	}

	q := `
		SELECT er.id, er.connection_id, er.provider, er.workspace_name, er.external_issue_id, er.external_key,
		       er.external_run_id, er.parent_key, er.project_name, er.agent_name, er.title,
		       er.issue_status, er.run_status, er.started_at, er.completed_at, er.duration_sec,
		       er.result_summary, er.error_message, er.web_url, er.task_id, COALESCE(t.title, ''),
		       er.link_source, er.synced_at, er.created_at, er.updated_at
		FROM external_runs er
		LEFT JOIN tasks t ON t.id = er.task_id
	`
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY COALESCE(NULLIF(er.started_at, ''), er.synced_at) DESC, er.created_at DESC"
	limit := f.Limit
	if limit <= 0 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}
	q += " LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]domain.ExternalRun, 0)
	for rows.Next() {
		item, err := scanExternalRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// LinkExternalRunTask 更新外部执行记录的归属任务及绑定来源（如 manual / auto）；未命中返回 ErrNotFound。
func (s *Store) LinkExternalRunTask(ctx context.Context, id, taskID, linkSource string) (domain.ExternalRun, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `
		UPDATE external_runs
		SET task_id = ?, link_source = ?, updated_at = ?
		WHERE id = ?
	`, strings.TrimSpace(taskID), strings.TrimSpace(linkSource), now, id)
	if err != nil {
		return domain.ExternalRun{}, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return domain.ExternalRun{}, ErrNotFound
	}
	return s.GetExternalRun(ctx, id)
}

// FindLinkedTaskByExternalKey 根据外部工单号反查已绑定的本地任务 ID。
// 查找优先级：先查 external_runs（人工绑定优先于自动绑定），未命中再回退查 remote_links。
func (s *Store) FindLinkedTaskByExternalKey(ctx context.Context, key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return ""
	}
	var taskID string
	err := s.db.QueryRowContext(ctx, `
		SELECT task_id FROM external_runs
		WHERE UPPER(external_key) = UPPER(?) AND task_id != ''
		ORDER BY CASE WHEN link_source = 'manual' THEN 0 ELSE 1 END, updated_at DESC
		LIMIT 1
	`, key).Scan(&taskID)
	if err == nil && strings.TrimSpace(taskID) != "" {
		return strings.TrimSpace(taskID)
	}
	err = s.db.QueryRowContext(ctx, `
		SELECT task_id FROM remote_links
		WHERE UPPER(remote_key) = UPPER(?) AND task_id != ''
		ORDER BY updated_at DESC
		LIMIT 1
	`, key).Scan(&taskID)
	if err == nil && strings.TrimSpace(taskID) != "" {
		return strings.TrimSpace(taskID)
	}
	return ""
}

// DeleteExternalRunsByConnection 清理指定集成连接下的全部外部执行记录。
func (s *Store) DeleteExternalRunsByConnection(ctx context.Context, connectionID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM external_runs WHERE connection_id = ?`, connectionID)
	return err
}

func scanExternalRun(sc interface{ Scan(dest ...any) error }) (domain.ExternalRun, error) {
	var r domain.ExternalRun
	var syncedAt, createdAt, updatedAt string
	err := sc.Scan(
		&r.ID, &r.ConnectionID, &r.Provider, &r.WorkspaceName, &r.ExternalIssueID, &r.ExternalKey,
		&r.ExternalRunID, &r.ParentKey, &r.ProjectName, &r.AgentName, &r.Title,
		&r.IssueStatus, &r.RunStatus, &r.StartedAt, &r.CompletedAt, &r.DurationSec,
		&r.ResultSummary, &r.ErrorMessage, &r.WebURL, &r.TaskID, &r.TaskTitle,
		&r.LinkSource, &syncedAt, &createdAt, &updatedAt,
	)
	if err != nil {
		return domain.ExternalRun{}, err
	}
	r.SyncedAt = parseTime(syncedAt)
	r.CreatedAt = parseTime(createdAt)
	r.UpdatedAt = parseTime(updatedAt)
	return r, nil
}
