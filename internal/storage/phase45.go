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

// --- Workflow Templates (6 customizable built-ins + custom user templates) ---

func (s *Store) EnsureBuiltinWorkflowTemplates(ctx context.Context) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, tpl := range domain.BuiltinWorkflowTemplates() {
		_, err := s.db.ExecContext(ctx, `
			INSERT OR IGNORE INTO workflow_templates (
				id, name, description, builtin, workspace_mode, stages_json, prompt_template,
				allowed_paths_json, forbidden_paths_json, max_diff_files, max_diff_lines,
				verify_commands_json, reproduce_command, max_fix_rounds, timeout_sec,
				delivery_policy, review_llm_profile_id, enabled, created_at, updated_at
			) VALUES (?, ?, ?, 1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			tpl.ID, tpl.Name, tpl.Description, tpl.WorkspaceMode,
			marshalJSON(tpl.Stages, "[]"), tpl.PromptTemplate,
			marshalJSON(tpl.AllowedPaths, "[]"), marshalJSON(tpl.ForbiddenPaths, "[]"),
			tpl.MaxDiffFiles, tpl.MaxDiffLines,
			marshalJSON(tpl.VerifyCommands, "[]"), tpl.ReproduceCommand,
			tpl.MaxFixRounds, tpl.TimeoutSec, tpl.DeliveryPolicy, tpl.ReviewLLMProfileID,
			boolToInt(tpl.Enabled), now, now,
		)
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ListWorkflowTemplates(ctx context.Context) ([]domain.WorkflowTemplate, error) {
	if err := s.EnsureBuiltinWorkflowTemplates(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, description, builtin, workspace_mode, stages_json, prompt_template,
		       allowed_paths_json, forbidden_paths_json, max_diff_files, max_diff_lines,
		       verify_commands_json, reproduce_command, max_fix_rounds, timeout_sec,
		       delivery_policy, review_llm_profile_id, enabled, created_at, updated_at
		FROM workflow_templates
		ORDER BY builtin DESC, created_at ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.WorkflowTemplate, 0)
	for rows.Next() {
		t, err := scanWorkflowTemplate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) GetWorkflowTemplate(ctx context.Context, id string) (domain.WorkflowTemplate, error) {
	_ = s.EnsureBuiltinWorkflowTemplates(ctx)
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, description, builtin, workspace_mode, stages_json, prompt_template,
		       allowed_paths_json, forbidden_paths_json, max_diff_files, max_diff_lines,
		       verify_commands_json, reproduce_command, max_fix_rounds, timeout_sec,
		       delivery_policy, review_llm_profile_id, enabled, created_at, updated_at
		FROM workflow_templates WHERE id = ?
	`, id)
	t, err := scanWorkflowTemplate(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.WorkflowTemplate{}, ErrNotFound
	}
	return t, err
}

func (s *Store) CreateWorkflowTemplate(ctx context.Context, t domain.WorkflowTemplate) (domain.WorkflowTemplate, error) {
	if t.ID == "" {
		t.ID = "wf-" + uuid.NewString()[:8]
	}
	now := time.Now().UTC()
	t.CreatedAt = now
	t.UpdatedAt = now
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO workflow_templates (
			id, name, description, builtin, workspace_mode, stages_json, prompt_template,
			allowed_paths_json, forbidden_paths_json, max_diff_files, max_diff_lines,
			verify_commands_json, reproduce_command, max_fix_rounds, timeout_sec,
			delivery_policy, review_llm_profile_id, enabled, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		t.ID, t.Name, t.Description, boolToInt(t.Builtin), t.WorkspaceMode,
		marshalJSON(t.Stages, "[]"), t.PromptTemplate,
		marshalJSON(t.AllowedPaths, "[]"), marshalJSON(t.ForbiddenPaths, "[]"),
		t.MaxDiffFiles, t.MaxDiffLines,
		marshalJSON(t.VerifyCommands, "[]"), t.ReproduceCommand,
		t.MaxFixRounds, t.TimeoutSec, t.DeliveryPolicy, t.ReviewLLMProfileID,
		boolToInt(t.Enabled), now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano),
	)
	if err != nil {
		return domain.WorkflowTemplate{}, err
	}
	return t, nil
}

func (s *Store) UpdateWorkflowTemplate(ctx context.Context, id string, fn func(*domain.WorkflowTemplate) error) (domain.WorkflowTemplate, error) {
	t, err := s.GetWorkflowTemplate(ctx, id)
	if err != nil {
		return domain.WorkflowTemplate{}, err
	}
	if err := fn(&t); err != nil {
		return domain.WorkflowTemplate{}, err
	}
	t.UpdatedAt = time.Now().UTC()
	_, err = s.db.ExecContext(ctx, `
		UPDATE workflow_templates
		SET name = ?, description = ?, workspace_mode = ?, stages_json = ?, prompt_template = ?,
		    allowed_paths_json = ?, forbidden_paths_json = ?, max_diff_files = ?, max_diff_lines = ?,
		    verify_commands_json = ?, reproduce_command = ?, max_fix_rounds = ?, timeout_sec = ?,
		    delivery_policy = ?, review_llm_profile_id = ?, enabled = ?, updated_at = ?
		WHERE id = ?
	`,
		t.Name, t.Description, t.WorkspaceMode, marshalJSON(t.Stages, "[]"), t.PromptTemplate,
		marshalJSON(t.AllowedPaths, "[]"), marshalJSON(t.ForbiddenPaths, "[]"),
		t.MaxDiffFiles, t.MaxDiffLines, marshalJSON(t.VerifyCommands, "[]"), t.ReproduceCommand,
		t.MaxFixRounds, t.TimeoutSec, t.DeliveryPolicy, t.ReviewLLMProfileID,
		boolToInt(t.Enabled), t.UpdatedAt.Format(time.RFC3339Nano), t.ID,
	)
	if err != nil {
		return domain.WorkflowTemplate{}, err
	}
	return t, nil
}

func (s *Store) DeleteWorkflowTemplate(ctx context.Context, id string) error {
	t, err := s.GetWorkflowTemplate(ctx, id)
	if err != nil {
		return err
	}
	if t.Builtin {
		return ErrConflict
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM workflow_templates WHERE id = ?`, id)
	return err
}

func scanWorkflowTemplate(row mcpRowScanner) (domain.WorkflowTemplate, error) {
	var t domain.WorkflowTemplate
	var builtin, enabled int
	var stagesRaw, allowRaw, forbidRaw, verifyRaw, createdRaw, updatedRaw string
	if err := row.Scan(
		&t.ID, &t.Name, &t.Description, &builtin, &t.WorkspaceMode, &stagesRaw, &t.PromptTemplate,
		&allowRaw, &forbidRaw, &t.MaxDiffFiles, &t.MaxDiffLines,
		&verifyRaw, &t.ReproduceCommand, &t.MaxFixRounds, &t.TimeoutSec,
		&t.DeliveryPolicy, &t.ReviewLLMProfileID, &enabled, &createdRaw, &updatedRaw,
	); err != nil {
		return domain.WorkflowTemplate{}, err
	}
	t.Builtin = builtin != 0
	t.Enabled = enabled != 0
	t.Stages = unmarshalStringSlice(stagesRaw)
	t.AllowedPaths = unmarshalStringSlice(allowRaw)
	t.ForbiddenPaths = unmarshalStringSlice(forbidRaw)
	t.VerifyCommands = unmarshalStringSlice(verifyRaw)
	t.CreatedAt = parseTime(createdRaw)
	t.UpdatedAt = parseTime(updatedRaw)
	return t, nil
}

// --- Agent Runners ---

func (s *Store) ListAgentRunners(ctx context.Context) ([]domain.AgentRunner, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, driver, execution_mode, workstation_id, command_template,
		       timeout_sec, max_concurrent, enabled, last_error, created_at, updated_at
		FROM agent_runners ORDER BY created_at ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.AgentRunner, 0)
	for rows.Next() {
		r, err := scanAgentRunner(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) GetAgentRunner(ctx context.Context, id string) (domain.AgentRunner, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, driver, execution_mode, workstation_id, command_template,
		       timeout_sec, max_concurrent, enabled, last_error, created_at, updated_at
		FROM agent_runners WHERE id = ?
	`, id)
	r, err := scanAgentRunner(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.AgentRunner{}, ErrNotFound
	}
	return r, err
}

func (s *Store) CreateAgentRunner(ctx context.Context, r domain.AgentRunner) (domain.AgentRunner, error) {
	if r.ID == "" {
		r.ID = "runner-" + uuid.NewString()[:8]
	}
	now := time.Now().UTC()
	r.CreatedAt = now
	r.UpdatedAt = now
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO agent_runners (
			id, name, driver, execution_mode, workstation_id, command_template,
			timeout_sec, max_concurrent, enabled, last_error, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		r.ID, r.Name, r.Driver, r.ExecutionMode, r.WorkstationID, r.CommandTemplate,
		r.TimeoutSec, r.MaxConcurrent, boolToInt(r.Enabled), r.LastError,
		now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano),
	)
	if err != nil {
		return domain.AgentRunner{}, err
	}
	return r, nil
}

func (s *Store) UpdateAgentRunner(ctx context.Context, id string, fn func(*domain.AgentRunner) error) (domain.AgentRunner, error) {
	r, err := s.GetAgentRunner(ctx, id)
	if err != nil {
		return domain.AgentRunner{}, err
	}
	if err := fn(&r); err != nil {
		return domain.AgentRunner{}, err
	}
	r.UpdatedAt = time.Now().UTC()
	_, err = s.db.ExecContext(ctx, `
		UPDATE agent_runners
		SET name = ?, driver = ?, execution_mode = ?, workstation_id = ?, command_template = ?,
		    timeout_sec = ?, max_concurrent = ?, enabled = ?, last_error = ?, updated_at = ?
		WHERE id = ?
	`,
		r.Name, r.Driver, r.ExecutionMode, r.WorkstationID, r.CommandTemplate,
		r.TimeoutSec, r.MaxConcurrent, boolToInt(r.Enabled), r.LastError,
		r.UpdatedAt.Format(time.RFC3339Nano), r.ID,
	)
	if err != nil {
		return domain.AgentRunner{}, err
	}
	return r, nil
}

func (s *Store) DeleteAgentRunner(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM agent_runners WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func scanAgentRunner(row mcpRowScanner) (domain.AgentRunner, error) {
	var r domain.AgentRunner
	var enabled int
	var createdRaw, updatedRaw string
	if err := row.Scan(
		&r.ID, &r.Name, &r.Driver, &r.ExecutionMode, &r.WorkstationID, &r.CommandTemplate,
		&r.TimeoutSec, &r.MaxConcurrent, &enabled, &r.LastError, &createdRaw, &updatedRaw,
	); err != nil {
		return domain.AgentRunner{}, err
	}
	r.Enabled = enabled != 0
	r.CreatedAt = parseTime(createdRaw)
	r.UpdatedAt = parseTime(updatedRaw)
	return r, nil
}

// --- Auto Runs & Stages ---

func (s *Store) CreateAutoRun(ctx context.Context, run domain.AutoRun, stageNames []string) (domain.AutoRunDetail, error) {
	if run.ID == "" {
		run.ID = "run-" + uuid.NewString()[:8]
	}
	now := time.Now().UTC()
	run.CreatedAt = now
	run.UpdatedAt = now
	if run.Status == "" {
		run.Status = "queued"
	}
	schedRaw := ""
	if run.ScheduledAt != nil && !run.ScheduledAt.IsZero() {
		schedRaw = run.ScheduledAt.UTC().Format(time.RFC3339Nano)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `
		INSERT INTO auto_runs (
			id, task_id, template_id, runner_id, execution_mode, workstation_id,
			repo_path, base_branch, work_branch, worktree_path, worktree_cleaned,
			schedule_mode, schedule_window, scheduled_at, delivery_policy, contract_json,
			status, current_stage, fix_rounds_used, commit_sha, diff_summary, diff_files, diff_lines,
			output_md, review_md, review_passed, mr_url, error_msg, claimed_by,
			started_at, finished_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, '', 0, '', '', 0, 0, '', '', 0, '', '', '', '', '', ?, ?)
	`,
		run.ID, run.TaskID, run.TemplateID, run.RunnerID, run.ExecutionMode, run.WorkstationID,
		run.RepoPath, run.BaseBranch, run.WorkBranch, run.WorktreePath,
		run.ScheduleMode, run.ScheduleWindow, schedRaw, run.DeliveryPolicy, marshalJSON(run.Contract, "{}"),
		run.Status, now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano),
	)
	if err != nil {
		return domain.AutoRunDetail{}, err
	}

	stages := make([]domain.AutoRunStage, 0, len(stageNames))
	for i, name := range stageNames {
		st := domain.AutoRunStage{
			ID:     uuid.NewString(),
			RunID:  run.ID,
			Seq:    i + 1,
			Stage:  name,
			Status: "pending",
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO auto_run_stages (id, run_id, seq, stage, status, summary, output_log, started_at, finished_at)
			VALUES (?, ?, ?, ?, 'pending', '', '', '', '')
		`, st.ID, st.RunID, st.Seq, st.Stage); err != nil {
			return domain.AutoRunDetail{}, err
		}
		stages = append(stages, st)
	}
	if err := tx.Commit(); err != nil {
		return domain.AutoRunDetail{}, err
	}
	return s.GetAutoRunDetail(ctx, run.ID)
}

func (s *Store) ListAutoRuns(ctx context.Context, taskID, status string, limit int) ([]domain.AutoRun, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var where []string
	var args []any
	if tid := strings.TrimSpace(taskID); tid != "" {
		where = append(where, "ar.task_id = ?")
		args = append(args, tid)
	}
	if st := strings.TrimSpace(status); st != "" {
		where = append(where, "ar.status = ?")
		args = append(args, st)
	}
	q := `
		SELECT ar.id, ar.task_id, COALESCE(t.title, ''), ar.template_id, COALESCE(wt.name, ar.template_id),
		       ar.runner_id, COALESCE(ag.name, ''), ar.execution_mode, ar.workstation_id,
		       ar.repo_path, ar.base_branch, ar.work_branch, ar.worktree_path, ar.worktree_cleaned,
		       ar.schedule_mode, ar.schedule_window, ar.scheduled_at, ar.delivery_policy, ar.contract_json,
		       ar.status, ar.current_stage, ar.fix_rounds_used, ar.commit_sha, ar.diff_summary, ar.diff_files, ar.diff_lines,
		       ar.output_md, ar.review_md, ar.review_passed, ar.mr_url, ar.error_msg, ar.claimed_by,
		       ar.started_at, ar.finished_at, ar.created_at, ar.updated_at
		FROM auto_runs ar
		LEFT JOIN tasks t ON t.id = ar.task_id
		LEFT JOIN workflow_templates wt ON wt.id = ar.template_id
		LEFT JOIN agent_runners ag ON ag.id = ar.runner_id
	`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY ar.created_at DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, q, args...)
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

func (s *Store) GetAutoRunDetail(ctx context.Context, runID string) (domain.AutoRunDetail, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT ar.id, ar.task_id, COALESCE(t.title, ''), ar.template_id, COALESCE(wt.name, ar.template_id),
		       ar.runner_id, COALESCE(ag.name, ''), ar.execution_mode, ar.workstation_id,
		       ar.repo_path, ar.base_branch, ar.work_branch, ar.worktree_path, ar.worktree_cleaned,
		       ar.schedule_mode, ar.schedule_window, ar.scheduled_at, ar.delivery_policy, ar.contract_json,
		       ar.status, ar.current_stage, ar.fix_rounds_used, ar.commit_sha, ar.diff_summary, ar.diff_files, ar.diff_lines,
		       ar.output_md, ar.review_md, ar.review_passed, ar.mr_url, ar.error_msg, ar.claimed_by,
		       ar.started_at, ar.finished_at, ar.created_at, ar.updated_at
		FROM auto_runs ar
		LEFT JOIN tasks t ON t.id = ar.task_id
		LEFT JOIN workflow_templates wt ON wt.id = ar.template_id
		LEFT JOIN agent_runners ag ON ag.id = ar.runner_id
		WHERE ar.id = ?
	`, runID)
	r, err := scanAutoRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.AutoRunDetail{}, ErrNotFound
	}
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	sRows, err := s.db.QueryContext(ctx, `
		SELECT id, run_id, seq, stage, status, summary, output_log, started_at, finished_at
		FROM auto_run_stages WHERE run_id = ? ORDER BY seq ASC
	`, runID)
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	defer sRows.Close()
	stages := make([]domain.AutoRunStage, 0)
	for sRows.Next() {
		var st domain.AutoRunStage
		var stRaw, finRaw string
		if err := sRows.Scan(&st.ID, &st.RunID, &st.Seq, &st.Stage, &st.Status, &st.Summary, &st.OutputLog, &stRaw, &finRaw); err != nil {
			return domain.AutoRunDetail{}, err
		}
		if strings.TrimSpace(stRaw) != "" {
			t := parseTime(stRaw)
			if !t.IsZero() {
				st.StartedAt = &t
			}
		}
		if strings.TrimSpace(finRaw) != "" {
			t := parseTime(finRaw)
			if !t.IsZero() {
				st.FinishedAt = &t
			}
		}
		stages = append(stages, st)
	}
	return domain.AutoRunDetail{Run: r, Stages: stages}, sRows.Err()
}

func (s *Store) UpdateAutoRun(ctx context.Context, runID string, fn func(*domain.AutoRun) error) (domain.AutoRun, error) {
	detail, err := s.GetAutoRunDetail(ctx, runID)
	if err != nil {
		return domain.AutoRun{}, err
	}
	r := detail.Run
	if err := fn(&r); err != nil {
		return domain.AutoRun{}, err
	}
	r.UpdatedAt = time.Now().UTC()
	var startRaw, finRaw string
	if r.StartedAt != nil && !r.StartedAt.IsZero() {
		startRaw = r.StartedAt.UTC().Format(time.RFC3339Nano)
	}
	if r.FinishedAt != nil && !r.FinishedAt.IsZero() {
		finRaw = r.FinishedAt.UTC().Format(time.RFC3339Nano)
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE auto_runs
		SET work_branch = ?, worktree_path = ?, worktree_cleaned = ?, status = ?, current_stage = ?,
		    fix_rounds_used = ?, commit_sha = ?, diff_summary = ?, diff_files = ?, diff_lines = ?,
		    output_md = ?, review_md = ?, review_passed = ?, mr_url = ?, error_msg = ?,
		    claimed_by = ?, started_at = ?, finished_at = ?, updated_at = ?
		WHERE id = ?
	`,
		r.WorkBranch, r.WorktreePath, boolToInt(r.WorktreeCleaned), r.Status, r.CurrentStage,
		r.FixRoundsUsed, r.CommitSHA, r.DiffSummary, r.DiffFiles, r.DiffLines,
		r.OutputMD, r.ReviewMD, boolToInt(r.ReviewPassed), r.MRURL, r.ErrorMsg,
		r.ClaimedBy, startRaw, finRaw, r.UpdatedAt.Format(time.RFC3339Nano), r.ID,
	)
	if err != nil {
		return domain.AutoRun{}, err
	}
	return r, nil
}

func (s *Store) UpsertAutoRunStage(ctx context.Context, st domain.AutoRunStage) error {
	var stRaw, finRaw string
	if st.StartedAt != nil && !st.StartedAt.IsZero() {
		stRaw = st.StartedAt.UTC().Format(time.RFC3339Nano)
	}
	if st.FinishedAt != nil && !st.FinishedAt.IsZero() {
		finRaw = st.FinishedAt.UTC().Format(time.RFC3339Nano)
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE auto_run_stages
		SET status = ?, summary = ?, output_log = ?, started_at = COALESCE(NULLIF(?, ''), started_at), finished_at = ?
		WHERE run_id = ? AND stage = ?
	`, st.Status, st.Summary, st.OutputLog, stRaw, finRaw, st.RunID, st.Stage)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	if st.ID == "" {
		st.ID = uuid.NewString()
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO auto_run_stages (id, run_id, seq, stage, status, summary, output_log, started_at, finished_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, st.ID, st.RunID, st.Seq, st.Stage, st.Status, st.Summary, st.OutputLog, stRaw, finRaw)
	return err
}

func (s *Store) CountActiveAutoRuns(ctx context.Context, executionMode, workstationID string) (int, error) {
	var n int
	var err error
	if workstationID != "" {
		err = s.db.QueryRowContext(ctx, `
			SELECT COUNT(1) FROM auto_runs
			WHERE execution_mode = ? AND workstation_id = ? AND status IN ('claimed', 'running')
		`, executionMode, workstationID).Scan(&n)
	} else {
		err = s.db.QueryRowContext(ctx, `
			SELECT COUNT(1) FROM auto_runs
			WHERE execution_mode = ? AND status IN ('claimed', 'running')
		`, executionMode).Scan(&n)
	}
	return n, err
}

func (s *Store) HasActiveRunForTask(ctx context.Context, taskID string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(1) FROM auto_runs WHERE task_id = ? AND status IN ('queued', 'claimed', 'running')
	`, taskID).Scan(&n)
	return n > 0, err
}

func scanAutoRun(row mcpRowScanner) (domain.AutoRun, error) {
	var r domain.AutoRun
	var cleaned, revPassed int
	var schedRaw, contractRaw, startRaw, finRaw, createdRaw, updatedRaw string
	if err := row.Scan(
		&r.ID, &r.TaskID, &r.TaskTitle, &r.TemplateID, &r.TemplateName,
		&r.RunnerID, &r.RunnerName, &r.ExecutionMode, &r.WorkstationID,
		&r.RepoPath, &r.BaseBranch, &r.WorkBranch, &r.WorktreePath, &cleaned,
		&r.ScheduleMode, &r.ScheduleWindow, &schedRaw, &r.DeliveryPolicy, &contractRaw,
		&r.Status, &r.CurrentStage, &r.FixRoundsUsed, &r.CommitSHA, &r.DiffSummary, &r.DiffFiles, &r.DiffLines,
		&r.OutputMD, &r.ReviewMD, &revPassed, &r.MRURL, &r.ErrorMsg, &r.ClaimedBy,
		&startRaw, &finRaw, &createdRaw, &updatedRaw,
	); err != nil {
		return domain.AutoRun{}, err
	}
	r.WorktreeCleaned = cleaned != 0
	r.ReviewPassed = revPassed != 0
	_ = json.Unmarshal([]byte(contractRaw), &r.Contract)
	if strings.TrimSpace(schedRaw) != "" {
		t := parseTime(schedRaw)
		if !t.IsZero() {
			r.ScheduledAt = &t
		}
	}
	if strings.TrimSpace(startRaw) != "" {
		t := parseTime(startRaw)
		if !t.IsZero() {
			r.StartedAt = &t
		}
	}
	if strings.TrimSpace(finRaw) != "" {
		t := parseTime(finRaw)
		if !t.IsZero() {
			r.FinishedAt = &t
		}
	}
	r.CreatedAt = parseTime(createdRaw)
	r.UpdatedAt = parseTime(updatedRaw)
	return r, nil
}

// --- Hidden Internal Auto-Pickup Rules ---

func (s *Store) ListAutoPickupRules(ctx context.Context) ([]domain.AutoPickupRule, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, task_status, required_tags_json, template_id, runner_id,
		       schedule_mode, schedule_window, delivery_policy, enabled, created_at, updated_at
		FROM auto_pickup_rules ORDER BY created_at ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.AutoPickupRule, 0)
	for rows.Next() {
		var r domain.AutoPickupRule
		var tagsRaw, createdRaw, updatedRaw string
		var enabled int
		if err := rows.Scan(
			&r.ID, &r.Name, &r.TaskStatus, &tagsRaw, &r.TemplateID, &r.RunnerID,
			&r.ScheduleMode, &r.ScheduleWindow, &r.DeliveryPolicy, &enabled, &createdRaw, &updatedRaw,
		); err != nil {
			return nil, err
		}
		r.RequiredTags = unmarshalStringSlice(tagsRaw)
		r.Enabled = enabled != 0
		r.CreatedAt = parseTime(createdRaw)
		r.UpdatedAt = parseTime(updatedRaw)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) CreateAutoPickupRule(ctx context.Context, r domain.AutoPickupRule) (domain.AutoPickupRule, error) {
	if r.ID == "" {
		r.ID = "pickup-" + uuid.NewString()[:8]
	}
	now := time.Now().UTC()
	r.CreatedAt = now
	r.UpdatedAt = now
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO auto_pickup_rules (
			id, name, task_status, required_tags_json, template_id, runner_id,
			schedule_mode, schedule_window, delivery_policy, enabled, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		r.ID, r.Name, r.TaskStatus, marshalJSON(r.RequiredTags, "[]"), r.TemplateID, r.RunnerID,
		r.ScheduleMode, r.ScheduleWindow, r.DeliveryPolicy, boolToInt(r.Enabled),
		now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano),
	)
	if err != nil {
		return domain.AutoPickupRule{}, err
	}
	return r, nil
}

func (s *Store) DeleteAutoPickupRule(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM auto_pickup_rules WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
