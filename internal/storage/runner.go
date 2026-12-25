// runner.go 实现工作流模板（内置/手动/知识库只读同步）、Agent Runner 执行器、
// AutoRun 执行记录与阶段状态、内部自动接单规则、人机协同决策及共享环境互斥锁的持久化。
package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

// --- Workflow Templates (6 customizable built-ins + custom user templates) ---

const workflowTemplateSelectCols = `
	id, name, description, builtin,
	source_kind, source_kb_id, source_rel_path, source_commit_sha, readonly,
	verification_status, verified_at, template_version, contract_spec_json,
	workspace_mode, stages_json, steps_json, edges_json, step_execution_mode, prompt_template,
	allowed_paths_json, forbidden_paths_json, max_diff_files, max_diff_lines,
	verify_commands_json, reproduce_command, max_fix_rounds, timeout_sec,
	delivery_policy, review_llm_profile_id, enabled, created_at, updated_at
`

func marshalContractSpec(spec *domain.WorkflowTemplateContractSpec) string {
	if spec == nil {
		return "{}"
	}
	return marshalJSON(spec, "{}")
}

// EnsureBuiltinWorkflowTemplates 使用 INSERT OR IGNORE 幂等初始化内置工作流模板，
// 既确保首次启动开箱可用，又不会覆盖用户后续对内置模板的个性化调整。
func (s *Store) EnsureBuiltinWorkflowTemplates(ctx context.Context) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, tpl := range domain.BuiltinWorkflowTemplates() {
		_, err := s.db.ExecContext(ctx, `
			INSERT OR IGNORE INTO workflow_templates (
				id, name, description, builtin,
				source_kind, source_kb_id, source_rel_path, source_commit_sha, readonly,
				verification_status, verified_at, template_version, contract_spec_json,
				workspace_mode, stages_json, steps_json, edges_json, step_execution_mode, prompt_template,
				allowed_paths_json, forbidden_paths_json, max_diff_files, max_diff_lines,
				verify_commands_json, reproduce_command, max_fix_rounds, timeout_sec,
				delivery_policy, review_llm_profile_id, enabled, created_at, updated_at
			) VALUES (?, ?, ?, 1, 'builtin', '', '', '', 0, 'verified', '', '', '{}', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			tpl.ID, tpl.Name, tpl.Description, tpl.WorkspaceMode,
			marshalJSON(tpl.Stages, "[]"), marshalJSON(tpl.Steps, "[]"), marshalJSON(tpl.Edges, "[]"), defaultStepExecMode(tpl.StepExecutionMode), tpl.PromptTemplate,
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

// ListWorkflowTemplates 返回全部工作流模板（排序优先级：知识库同步 > 手动创建 > 内置模板）。
func (s *Store) ListWorkflowTemplates(ctx context.Context) ([]domain.WorkflowTemplate, error) {
	if err := s.EnsureBuiltinWorkflowTemplates(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+workflowTemplateSelectCols+`
		FROM workflow_templates
		ORDER BY
			CASE source_kind WHEN 'knowledge_base' THEN 0 WHEN 'manual' THEN 1 ELSE 2 END,
			created_at ASC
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

// GetWorkflowTemplate 按 ID 查询单个工作流模板；未命中返回 ErrNotFound。
func (s *Store) GetWorkflowTemplate(ctx context.Context, id string) (domain.WorkflowTemplate, error) {
	_ = s.EnsureBuiltinWorkflowTemplates(ctx)
	row := s.db.QueryRowContext(ctx, `
		SELECT `+workflowTemplateSelectCols+`
		FROM workflow_templates WHERE id = ?
	`, id)
	t, err := scanWorkflowTemplate(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.WorkflowTemplate{}, ErrNotFound
	}
	return t, err
}

// CreateWorkflowTemplate 持久化新的工作流模板并补全默认来源与验证状态。
func (s *Store) CreateWorkflowTemplate(ctx context.Context, t domain.WorkflowTemplate) (domain.WorkflowTemplate, error) {
	if t.ID == "" {
		t.ID = "wf-" + uuid.NewString()[:8]
	}
	if strings.TrimSpace(t.SourceKind) == "" {
		if t.Builtin {
			t.SourceKind = "builtin"
		} else {
			t.SourceKind = "manual"
		}
	}
	if strings.TrimSpace(t.VerificationStatus) == "" {
		t.VerificationStatus = "verified"
	}
	now := time.Now().UTC()
	t.CreatedAt = now
	t.UpdatedAt = now
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO workflow_templates (
			id, name, description, builtin,
			source_kind, source_kb_id, source_rel_path, source_commit_sha, readonly,
			verification_status, verified_at, template_version, contract_spec_json,
			workspace_mode, stages_json, steps_json, edges_json, step_execution_mode, prompt_template,
			allowed_paths_json, forbidden_paths_json, max_diff_files, max_diff_lines,
			verify_commands_json, reproduce_command, max_fix_rounds, timeout_sec,
			delivery_policy, review_llm_profile_id, enabled, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		t.ID, t.Name, t.Description, boolToInt(t.Builtin),
		t.SourceKind, t.SourceKBID, t.SourceRelPath, t.SourceCommitSHA, boolToInt(t.ReadOnly),
		t.VerificationStatus, t.VerifiedAt, t.TemplateVersion, marshalContractSpec(t.ContractSpec),
		t.WorkspaceMode,
		marshalJSON(t.Stages, "[]"), marshalJSON(t.Steps, "[]"), marshalJSON(t.Edges, "[]"), defaultStepExecMode(t.StepExecutionMode), t.PromptTemplate,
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

// UpdateWorkflowTemplate 通过回调修改并持久化指定工作流模板；未命中返回 ErrNotFound。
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
		SET name = ?, description = ?,
		    source_kind = ?, source_kb_id = ?, source_rel_path = ?, source_commit_sha = ?, readonly = ?,
		    verification_status = ?, verified_at = ?, template_version = ?, contract_spec_json = ?,
		    workspace_mode = ?, stages_json = ?, steps_json = ?, edges_json = ?, step_execution_mode = ?, prompt_template = ?,
		    allowed_paths_json = ?, forbidden_paths_json = ?, max_diff_files = ?, max_diff_lines = ?,
		    verify_commands_json = ?, reproduce_command = ?, max_fix_rounds = ?, timeout_sec = ?,
		    delivery_policy = ?, review_llm_profile_id = ?, enabled = ?, updated_at = ?
		WHERE id = ?
	`,
		t.Name, t.Description,
		t.SourceKind, t.SourceKBID, t.SourceRelPath, t.SourceCommitSHA, boolToInt(t.ReadOnly),
		t.VerificationStatus, t.VerifiedAt, t.TemplateVersion, marshalContractSpec(t.ContractSpec),
		t.WorkspaceMode, marshalJSON(t.Stages, "[]"), marshalJSON(t.Steps, "[]"), marshalJSON(t.Edges, "[]"), defaultStepExecMode(t.StepExecutionMode), t.PromptTemplate,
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

// UpsertKBWorkflowTemplate 写入或更新从知识库 Markdown 同步而来的只读工作流模板。
// 若模板 ID 与非知识库来源（builtin / manual）发生碰撞，拒绝覆盖并返回 ErrConflict。
func (s *Store) UpsertKBWorkflowTemplate(ctx context.Context, t domain.WorkflowTemplate) (domain.WorkflowTemplate, bool, error) {
	t.Builtin = false
	t.SourceKind = "knowledge_base"
	t.ReadOnly = true
	if strings.TrimSpace(t.VerificationStatus) == "" {
		t.VerificationStatus = "draft"
	}
	existing, err := s.GetWorkflowTemplate(ctx, t.ID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			created, cerr := s.CreateWorkflowTemplate(ctx, t)
			return created, true, cerr
		}
		return domain.WorkflowTemplate{}, false, err
	}
	if existing.SourceKind != "knowledge_base" {
		return domain.WorkflowTemplate{}, false, fmt.Errorf("%w: template id %q collides with non-KB template", ErrConflict, t.ID)
	}
	updated, uerr := s.UpdateWorkflowTemplate(ctx, t.ID, func(cur *domain.WorkflowTemplate) error {
		cur.Name = t.Name
		cur.Description = t.Description
		cur.SourceKind = "knowledge_base"
		cur.SourceKBID = t.SourceKBID
		cur.SourceRelPath = t.SourceRelPath
		cur.SourceCommitSHA = t.SourceCommitSHA
		cur.ReadOnly = true
		cur.VerificationStatus = t.VerificationStatus
		cur.VerifiedAt = t.VerifiedAt
		cur.TemplateVersion = t.TemplateVersion
		cur.ContractSpec = t.ContractSpec
		cur.WorkspaceMode = t.WorkspaceMode
		cur.Stages = t.Stages
		cur.Steps = t.Steps
		cur.Edges = t.Edges
		cur.StepExecutionMode = t.StepExecutionMode
		cur.PromptTemplate = t.PromptTemplate
		cur.AllowedPaths = t.AllowedPaths
		cur.ForbiddenPaths = t.ForbiddenPaths
		cur.MaxDiffFiles = t.MaxDiffFiles
		cur.MaxDiffLines = t.MaxDiffLines
		cur.VerifyCommands = t.VerifyCommands
		cur.ReproduceCommand = t.ReproduceCommand
		cur.MaxFixRounds = t.MaxFixRounds
		cur.TimeoutSec = t.TimeoutSec
		cur.DeliveryPolicy = t.DeliveryPolicy
		cur.ReviewLLMProfileID = t.ReviewLLMProfileID
		cur.Enabled = t.Enabled
		return nil
	})
	return updated, false, uerr
}

// PruneKBWorkflowTemplates 清理源 Markdown 文件已被移除的知识库同步模板（仅删除 source_kind='knowledge_base'）。
func (s *Store) PruneKBWorkflowTemplates(ctx context.Context, kbID string, keepIDs map[string]bool) (int, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id FROM workflow_templates WHERE source_kind = 'knowledge_base'
	`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var toDelete []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			if !keepIDs[id] {
				toDelete = append(toDelete, id)
			}
		}
	}
	removed := 0
	for _, id := range toDelete {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM workflow_templates WHERE id = ? AND source_kind = 'knowledge_base'`, id); err == nil {
			removed++
		}
	}
	return removed, nil
}

// DeleteWorkflowTemplate 删除手动创建的工作流模板；内置模板或只读模板受保护，尝试删除返回 ErrConflict。
func (s *Store) DeleteWorkflowTemplate(ctx context.Context, id string) error {
	t, err := s.GetWorkflowTemplate(ctx, id)
	if err != nil {
		return err
	}
	if t.Builtin || t.ReadOnly {
		return ErrConflict
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM workflow_templates WHERE id = ?`, id)
	return err
}

func defaultStepExecMode(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), "single_session") {
		return "single_session"
	}
	return "per_step"
}

func scanWorkflowTemplate(row mcpRowScanner) (domain.WorkflowTemplate, error) {
	var t domain.WorkflowTemplate
	var builtin, readonly, enabled int
	var contractRaw, stagesRaw, stepsRaw, edgesRaw, allowRaw, forbidRaw, verifyRaw, createdRaw, updatedRaw string
	if err := row.Scan(
		&t.ID, &t.Name, &t.Description, &builtin,
		&t.SourceKind, &t.SourceKBID, &t.SourceRelPath, &t.SourceCommitSHA, &readonly,
		&t.VerificationStatus, &t.VerifiedAt, &t.TemplateVersion, &contractRaw,
		&t.WorkspaceMode, &stagesRaw, &stepsRaw, &edgesRaw, &t.StepExecutionMode, &t.PromptTemplate,
		&allowRaw, &forbidRaw, &t.MaxDiffFiles, &t.MaxDiffLines,
		&verifyRaw, &t.ReproduceCommand, &t.MaxFixRounds, &t.TimeoutSec,
		&t.DeliveryPolicy, &t.ReviewLLMProfileID, &enabled, &createdRaw, &updatedRaw,
	); err != nil {
		return domain.WorkflowTemplate{}, err
	}
	t.Builtin = builtin != 0
	t.ReadOnly = readonly != 0
	t.Enabled = enabled != 0
	if strings.TrimSpace(t.SourceKind) == "" {
		if t.Builtin {
			t.SourceKind = "builtin"
		} else {
			t.SourceKind = "manual"
		}
	}
	if strings.TrimSpace(t.VerificationStatus) == "" {
		t.VerificationStatus = "verified"
	}
	if trimmed := strings.TrimSpace(contractRaw); trimmed != "" && trimmed != "{}" && trimmed != "null" {
		var spec domain.WorkflowTemplateContractSpec
		if err := json.Unmarshal([]byte(trimmed), &spec); err == nil {
			t.ContractSpec = &spec
		}
	}
	t.StepExecutionMode = defaultStepExecMode(t.StepExecutionMode)
	t.Stages = unmarshalStringSlice(stagesRaw)
	if strings.TrimSpace(stepsRaw) != "" && strings.TrimSpace(stepsRaw) != "[]" {
		_ = json.Unmarshal([]byte(stepsRaw), &t.Steps)
	}
	if strings.TrimSpace(edgesRaw) != "" && strings.TrimSpace(edgesRaw) != "[]" {
		_ = json.Unmarshal([]byte(edgesRaw), &t.Edges)
	}
	t.AllowedPaths = unmarshalStringSlice(allowRaw)
	t.ForbiddenPaths = unmarshalStringSlice(forbidRaw)
	t.VerifyCommands = unmarshalStringSlice(verifyRaw)
	t.CreatedAt = parseTime(createdRaw)
	t.UpdatedAt = parseTime(updatedRaw)
	return t, nil
}

// --- Agent Runners ---

// ListAgentRunners 返回全部 Agent Runner 执行器配置。
func (s *Store) ListAgentRunners(ctx context.Context) ([]domain.AgentRunner, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, driver, execution_mode, workstation_id, command_template,
		       timeout_sec, inactivity_timeout_sec, max_concurrent, fallback_runner_ids_json,
		       enabled, last_error, created_at, updated_at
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

// GetAgentRunner 按 ID 查询单个 Agent Runner 配置；未命中返回 ErrNotFound。
func (s *Store) GetAgentRunner(ctx context.Context, id string) (domain.AgentRunner, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, driver, execution_mode, workstation_id, command_template,
		       timeout_sec, inactivity_timeout_sec, max_concurrent, fallback_runner_ids_json,
		       enabled, last_error, created_at, updated_at
		FROM agent_runners WHERE id = ?
	`, id)
	r, err := scanAgentRunner(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.AgentRunner{}, ErrNotFound
	}
	return r, err
}

// CreateAgentRunner 创建新的 Agent Runner 配置，默认无输出超时（inactivity_timeout_sec）为 600 秒。
func (s *Store) CreateAgentRunner(ctx context.Context, r domain.AgentRunner) (domain.AgentRunner, error) {
	if r.ID == "" {
		r.ID = "runner-" + uuid.NewString()[:8]
	}
	if r.InactivityTimeoutSec <= 0 {
		r.InactivityTimeoutSec = 600
	}
	now := time.Now().UTC()
	r.CreatedAt = now
	r.UpdatedAt = now
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO agent_runners (
			id, name, driver, execution_mode, workstation_id, command_template,
			timeout_sec, inactivity_timeout_sec, max_concurrent, fallback_runner_ids_json,
			enabled, last_error, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		r.ID, r.Name, r.Driver, r.ExecutionMode, r.WorkstationID, r.CommandTemplate,
		r.TimeoutSec, r.InactivityTimeoutSec, r.MaxConcurrent, marshalJSON(r.FallbackRunnerIDs, "[]"),
		boolToInt(r.Enabled), r.LastError,
		now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano),
	)
	if err != nil {
		return domain.AgentRunner{}, err
	}
	return r, nil
}

// UpdateAgentRunner 通过回调修改并持久化指定 Agent Runner 配置；未命中返回 ErrNotFound。
func (s *Store) UpdateAgentRunner(ctx context.Context, id string, fn func(*domain.AgentRunner) error) (domain.AgentRunner, error) {
	r, err := s.GetAgentRunner(ctx, id)
	if err != nil {
		return domain.AgentRunner{}, err
	}
	if err := fn(&r); err != nil {
		return domain.AgentRunner{}, err
	}
	if r.InactivityTimeoutSec <= 0 {
		r.InactivityTimeoutSec = 600
	}
	r.UpdatedAt = time.Now().UTC()
	_, err = s.db.ExecContext(ctx, `
		UPDATE agent_runners
		SET name = ?, driver = ?, execution_mode = ?, workstation_id = ?, command_template = ?,
		    timeout_sec = ?, inactivity_timeout_sec = ?, max_concurrent = ?, fallback_runner_ids_json = ?,
		    enabled = ?, last_error = ?, updated_at = ?
		WHERE id = ?
	`,
		r.Name, r.Driver, r.ExecutionMode, r.WorkstationID, r.CommandTemplate,
		r.TimeoutSec, r.InactivityTimeoutSec, r.MaxConcurrent, marshalJSON(r.FallbackRunnerIDs, "[]"),
		boolToInt(r.Enabled), r.LastError,
		r.UpdatedAt.Format(time.RFC3339Nano), r.ID,
	)
	if err != nil {
		return domain.AgentRunner{}, err
	}
	return r, nil
}

// DeleteAgentRunner 删除指定 Agent Runner 配置；未命中返回 ErrNotFound。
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
	var fallbacksRaw, createdRaw, updatedRaw string
	if err := row.Scan(
		&r.ID, &r.Name, &r.Driver, &r.ExecutionMode, &r.WorkstationID, &r.CommandTemplate,
		&r.TimeoutSec, &r.InactivityTimeoutSec, &r.MaxConcurrent, &fallbacksRaw,
		&enabled, &r.LastError, &createdRaw, &updatedRaw,
	); err != nil {
		return domain.AgentRunner{}, err
	}
	r.FallbackRunnerIDs = unmarshalStringSlice(fallbacksRaw)
	r.Enabled = enabled != 0
	r.CreatedAt = parseTime(createdRaw)
	r.UpdatedAt = parseTime(updatedRaw)
	return r, nil
}

// --- Auto Runs & Stages ---

// CreateAutoRun 在单事务内创建 AutoRun 主记录及其初始 pending 阶段列表，返回完整详情视图。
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

	if run.MaxAttempts <= 0 {
		run.MaxAttempts = 2
	}
	if strings.TrimSpace(run.TriggerOn) == "" {
		run.TriggerOn = "succeeded"
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO auto_runs (
			id, task_id, template_id, runner_id, execution_mode, workstation_id,
			repo_path, base_branch, work_branch, worktree_path, worktree_cleaned,
			schedule_mode, schedule_window, scheduled_at, delivery_policy, contract_json,
			status, current_stage, fix_rounds_used, commit_sha, diff_summary, diff_files, diff_lines,
			output_md, review_md, review_passed, mr_url, error_msg,
			failure_category, attempt_count, max_attempts, active_runner_id, cli_session_id,
			last_heartbeat_at, depends_on_run_id, trigger_on, schedule_id,
			claimed_by, started_at, finished_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, '', 0, '', '', 0, 0, '', '', 0, '', '', '', 0, ?, ?, '', '', ?, ?, ?, '', '', '', ?, ?)
	`,
		run.ID, run.TaskID, run.TemplateID, run.RunnerID, run.ExecutionMode, run.WorkstationID,
		run.RepoPath, run.BaseBranch, run.WorkBranch, run.WorktreePath,
		run.ScheduleMode, run.ScheduleWindow, schedRaw, run.DeliveryPolicy, marshalJSON(run.Contract, "{}"),
		run.Status, run.MaxAttempts, run.RunnerID, run.DependsOnRunID, run.TriggerOn, run.ScheduleID,
		now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano),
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

// ListAutoRuns 按任务与状态筛选 AutoRun 列表，关联返回任务、模板与 Runner 展示名称。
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
		       ar.output_md, ar.review_md, ar.review_passed, ar.mr_url, ar.error_msg,
		       ar.failure_category, ar.attempt_count, ar.max_attempts, ar.active_runner_id, ar.cli_session_id,
		       ar.last_heartbeat_at, ar.depends_on_run_id, ar.trigger_on, ar.schedule_id,
		       ar.claimed_by, ar.started_at, ar.finished_at, ar.created_at, ar.updated_at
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

// GetAutoRunDetail 聚合查询单个 AutoRun 的主记录、阶段日志、决策记录、事件流与纠偏指令；未命中返回 ErrNotFound。
func (s *Store) GetAutoRunDetail(ctx context.Context, runID string) (domain.AutoRunDetail, error) {
	row := s.db.QueryRowContext(ctx, `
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
	decisions, _ := s.ListAutoRunDecisions(ctx, "", runID, 50)
	events, _ := s.ListAutoRunEvents(ctx, runID, 200)
	steers, _ := s.ListAutoRunSteers(ctx, runID, "", 50)
	return domain.AutoRunDetail{Run: r, Stages: stages, Decisions: decisions, Events: events, Steers: steers}, sRows.Err()
}

// UpdateAutoRun 通过回调原地更新 AutoRun 运行态字段（状态、阶段、产物、心跳与错误分类等）。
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
	var startRaw, finRaw, hbRaw string
	if r.StartedAt != nil && !r.StartedAt.IsZero() {
		startRaw = r.StartedAt.UTC().Format(time.RFC3339Nano)
	}
	if r.FinishedAt != nil && !r.FinishedAt.IsZero() {
		finRaw = r.FinishedAt.UTC().Format(time.RFC3339Nano)
	}
	if r.LastHeartbeatAt != nil && !r.LastHeartbeatAt.IsZero() {
		hbRaw = r.LastHeartbeatAt.UTC().Format(time.RFC3339Nano)
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE auto_runs
		SET runner_id = ?, work_branch = ?, worktree_path = ?, worktree_cleaned = ?, status = ?, current_stage = ?,
		    fix_rounds_used = ?, commit_sha = ?, diff_summary = ?, diff_files = ?, diff_lines = ?,
		    output_md = ?, review_md = ?, review_passed = ?, mr_url = ?, error_msg = ?,
		    failure_category = ?, attempt_count = ?, max_attempts = ?, active_runner_id = ?, cli_session_id = ?,
		    last_heartbeat_at = ?, depends_on_run_id = ?, trigger_on = ?, schedule_id = ?,
		    claimed_by = ?, started_at = ?, finished_at = ?, contract_json = ?, updated_at = ?
		WHERE id = ?
	`,
		r.RunnerID, r.WorkBranch, r.WorktreePath, boolToInt(r.WorktreeCleaned), r.Status, r.CurrentStage,
		r.FixRoundsUsed, r.CommitSHA, r.DiffSummary, r.DiffFiles, r.DiffLines,
		r.OutputMD, r.ReviewMD, boolToInt(r.ReviewPassed), r.MRURL, r.ErrorMsg,
		r.FailureCategory, r.AttemptCount, r.MaxAttempts, r.ActiveRunnerID, r.CLISessionID,
		hbRaw, r.DependsOnRunID, r.TriggerOn, r.ScheduleID,
		r.ClaimedBy, startRaw, finRaw, marshalJSON(r.Contract, "{}"), r.UpdatedAt.Format(time.RFC3339Nano), r.ID,
	)
	if err != nil {
		return domain.AutoRun{}, err
	}
	return r, nil
}

// ReplaceAutoRunConfig 在单事务内重置 AutoRun 参数并重新入队：清空旧执行产物、重建阶段列表，
// 同时自动取消关联的未回答人工决策。
func (s *Store) ReplaceAutoRunConfig(ctx context.Context, run domain.AutoRun, stageNames []string) (domain.AutoRunDetail, error) {
	now := time.Now().UTC()
	run.UpdatedAt = now
	run.Status = "queued"
	schedRaw := ""
	if run.ScheduledAt != nil && !run.ScheduledAt.IsZero() {
		schedRaw = run.ScheduledAt.UTC().Format(time.RFC3339Nano)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		UPDATE auto_runs
		SET task_id = ?, template_id = ?, runner_id = ?, execution_mode = ?, workstation_id = ?,
		    repo_path = ?, base_branch = ?, work_branch = '', worktree_path = '', worktree_cleaned = 0,
		    schedule_mode = ?, schedule_window = ?, scheduled_at = ?, delivery_policy = ?, contract_json = ?,
		    status = 'queued', current_stage = '', fix_rounds_used = 0,
		    commit_sha = '', diff_summary = '', diff_files = 0, diff_lines = 0,
		    output_md = '', review_md = '', review_passed = 0, mr_url = '',
		    error_msg = '', claimed_by = '', started_at = '', finished_at = '', updated_at = ?
		WHERE id = ?
	`,
		run.TaskID, run.TemplateID, run.RunnerID, run.ExecutionMode, run.WorkstationID,
		run.RepoPath, run.BaseBranch,
		run.ScheduleMode, run.ScheduleWindow, schedRaw, run.DeliveryPolicy, marshalJSON(run.Contract, "{}"),
		now.Format(time.RFC3339Nano), run.ID,
	)
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return domain.AutoRunDetail{}, ErrNotFound
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM auto_run_stages WHERE run_id = ?`, run.ID); err != nil {
		return domain.AutoRunDetail{}, err
	}
	for i, name := range stageNames {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO auto_run_stages (id, run_id, seq, stage, status, summary, output_log, started_at, finished_at)
			VALUES (?, ?, ?, ?, 'pending', '', '', '', '')
		`, uuid.NewString(), run.ID, i+1, name); err != nil {
			return domain.AutoRunDetail{}, err
		}
	}
	// Cancel any open pending decisions tied to the old paused run
	_, _ = tx.ExecContext(ctx, `
		UPDATE auto_run_decisions
		SET status = 'canceled', answer = '任务已重新编辑并入队', answered_by = 'system',
		    answered_at = ?, updated_at = ?
		WHERE run_id = ? AND status IN ('deferred', 'notified')
	`, now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), run.ID)

	if err := tx.Commit(); err != nil {
		return domain.AutoRunDetail{}, err
	}
	return s.GetAutoRunDetail(ctx, run.ID)
}

// UpsertAutoRunStage 按 (run_id, stage) 幂等更新或插入执行阶段日志，保留首次写入的 started_at。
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

// CountActiveAutoRuns 统计指定执行模式（及可选工作站）下处于 claimed/running 的并发任务数。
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

// CountActiveAutoRunsByRunner 统计指定 Runner 当前并发占用数，用于执行器级并发限流。
func (s *Store) CountActiveAutoRunsByRunner(ctx context.Context, runnerID string) (int, error) {
	rid := strings.TrimSpace(runnerID)
	if rid == "" {
		return 0, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(1) FROM auto_runs
		WHERE runner_id = ? AND status IN ('claimed', 'running')
	`, rid).Scan(&n)
	return n, err
}

// HasBlockingBatchSibling 检查同一 serial batch_id 下是否已有其他活跃或挂起等待人工输入的 Run，
// 用于串行化同批次执行，防止并发操作相互覆盖共享环境。
func (s *Store) HasBlockingBatchSibling(ctx context.Context, batchID, excludeRunID string) (bool, error) {
	bid := strings.TrimSpace(batchID)
	if bid == "" {
		return false, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT contract_json FROM auto_runs
		WHERE id != ? AND status IN ('claimed', 'running', 'waiting_input')
	`, strings.TrimSpace(excludeRunID))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var contractRaw string
		if err := rows.Scan(&contractRaw); err != nil {
			continue
		}
		var c domain.RunContract
		if err := json.Unmarshal([]byte(contractRaw), &c); err == nil {
			if strings.TrimSpace(c.BatchID) == bid {
				return true, nil
			}
		}
	}
	return false, rows.Err()
}

// HasActiveRunForTask 判断指定任务是否已存在排队或运行中的 AutoRun，防止重复触发。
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
	var schedRaw, contractRaw, hbRaw, startRaw, finRaw, createdRaw, updatedRaw string
	if err := row.Scan(
		&r.ID, &r.TaskID, &r.TaskTitle, &r.TemplateID, &r.TemplateName,
		&r.RunnerID, &r.RunnerName, &r.ExecutionMode, &r.WorkstationID,
		&r.RepoPath, &r.BaseBranch, &r.WorkBranch, &r.WorktreePath, &cleaned,
		&r.ScheduleMode, &r.ScheduleWindow, &schedRaw, &r.DeliveryPolicy, &contractRaw,
		&r.Status, &r.CurrentStage, &r.FixRoundsUsed, &r.CommitSHA, &r.DiffSummary, &r.DiffFiles, &r.DiffLines,
		&r.OutputMD, &r.ReviewMD, &revPassed, &r.MRURL, &r.ErrorMsg,
		&r.FailureCategory, &r.AttemptCount, &r.MaxAttempts, &r.ActiveRunnerID, &r.CLISessionID,
		&hbRaw, &r.DependsOnRunID, &r.TriggerOn, &r.ScheduleID,
		&r.ClaimedBy, &startRaw, &finRaw, &createdRaw, &updatedRaw,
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
	if strings.TrimSpace(hbRaw) != "" {
		t := parseTime(hbRaw)
		if !t.IsZero() {
			r.LastHeartbeatAt = &t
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

// ListAutoPickupRules 返回隐藏内部能力 auto_pickup_rules 的全部规则（默认门控关闭，前端不可见）。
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

// CreateAutoPickupRule 持久化一条内部自动接单规则。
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

// DeleteAutoPickupRule 删除指定的内部自动接单规则；未命中返回 ErrNotFound。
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

// --- Human-in-the-Loop AutoRun Decisions ---

func (s *Store) nextDecisionShortCode(ctx context.Context) string {
	rows, err := s.db.QueryContext(ctx, `SELECT short_code FROM auto_run_decisions`)
	if err != nil {
		return "D1"
	}
	defer rows.Close()
	maxNum := 0
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err == nil {
			c := strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(code)), "D")
			if n, convErr := strconv.Atoi(c); convErr == nil && n > maxNum {
				maxNum = n
			}
		}
	}
	return fmt.Sprintf("D%d", maxNum+1)
}

// CreateAutoRunDecision 创建一条人机协同挂起决策，自动分配递增短码（如 D1、D2）便于机器人快捷回复。
func (s *Store) CreateAutoRunDecision(ctx context.Context, d domain.AutoRunDecision) (domain.AutoRunDecision, error) {
	if d.ID == "" {
		d.ID = "dec-" + uuid.NewString()[:8]
	}
	if strings.TrimSpace(d.ShortCode) == "" {
		d.ShortCode = s.nextDecisionShortCode(ctx)
	}
	if strings.TrimSpace(d.Status) == "" {
		d.Status = "notified"
	}
	now := time.Now().UTC()
	d.CreatedAt = now
	d.UpdatedAt = now
	var notifiedRaw, answeredRaw string
	if d.NotifiedAt != nil && !d.NotifiedAt.IsZero() {
		notifiedRaw = d.NotifiedAt.UTC().Format(time.RFC3339Nano)
	}
	if d.AnsweredAt != nil && !d.AnsweredAt.IsZero() {
		answeredRaw = d.AnsweredAt.UTC().Format(time.RFC3339Nano)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO auto_run_decisions (
			id, short_code, run_id, task_id, stage_seq, stage_name, question, options_json,
			context_snapshot, status, answer, answered_by, notified_at, answered_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		d.ID, d.ShortCode, d.RunID, d.TaskID, d.StageSeq, d.StageName, d.Question,
		marshalJSON(d.Options, "[]"), d.ContextSnapshot, d.Status, d.Answer, d.AnsweredBy,
		notifiedRaw, answeredRaw, now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano),
	)
	if err != nil {
		return domain.AutoRunDecision{}, err
	}
	return s.GetAutoRunDecision(ctx, d.ID)
}

// GetAutoRunDecision 支持按完整 ID、短码（D12 / #D12 / 12）兼容查找决策记录；未命中返回 ErrNotFound。
func (s *Store) GetAutoRunDecision(ctx context.Context, codeOrID string) (domain.AutoRunDecision, error) {
	key := strings.TrimSpace(codeOrID)
	normCode := strings.ToUpper(strings.TrimPrefix(key, "#"))
	if normCode != "" && !strings.HasPrefix(normCode, "D") {
		if _, err := strconv.Atoi(normCode); err == nil {
			normCode = "D" + normCode
		}
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT d.id, d.short_code, d.run_id, d.task_id,
		       COALESCE(NULLIF(TRIM(json_extract(ar.contract_json, '$.goal')), ''), t.title, ''),
		       d.stage_seq, d.stage_name, d.question, d.options_json, d.context_snapshot,
		       d.status, d.answer, d.answered_by, d.notified_at, d.answered_at, d.created_at, d.updated_at
		FROM auto_run_decisions d
		LEFT JOIN auto_runs ar ON ar.id = d.run_id
		LEFT JOIN tasks t ON t.id = d.task_id
		WHERE d.id = ? OR UPPER(d.short_code) = ?
		LIMIT 1
	`, key, normCode)
	d, err := scanAutoRunDecision(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.AutoRunDecision{}, ErrNotFound
	}
	return d, err
}

// ListAutoRunDecisions 按状态（open/pending 映射为 deferred+notified）与 runID 列出决策记录。
func (s *Store) ListAutoRunDecisions(ctx context.Context, statusFilter, runID string, limit int) ([]domain.AutoRunDecision, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var where []string
	var args []any
	switch strings.ToLower(strings.TrimSpace(statusFilter)) {
	case "open", "pending":
		where = append(where, "d.status IN ('deferred', 'notified')")
	case "":
	default:
		where = append(where, "d.status = ?")
		args = append(args, strings.ToLower(strings.TrimSpace(statusFilter)))
	}
	if rid := strings.TrimSpace(runID); rid != "" {
		where = append(where, "d.run_id = ?")
		args = append(args, rid)
	}
	q := `
		SELECT d.id, d.short_code, d.run_id, d.task_id,
		       COALESCE(NULLIF(TRIM(json_extract(ar.contract_json, '$.goal')), ''), t.title, ''),
		       d.stage_seq, d.stage_name, d.question, d.options_json, d.context_snapshot,
		       d.status, d.answer, d.answered_by, d.notified_at, d.answered_at, d.created_at, d.updated_at
		FROM auto_run_decisions d
		LEFT JOIN auto_runs ar ON ar.id = d.run_id
		LEFT JOIN tasks t ON t.id = d.task_id
	`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY d.created_at ASC LIMIT ?"
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.AutoRunDecision, 0)
	for rows.Next() {
		d, err := scanAutoRunDecision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// UpdateAutoRunDecision 通过回调更新决策状态、答复内容及通知/答复时间。
func (s *Store) UpdateAutoRunDecision(ctx context.Context, id string, fn func(*domain.AutoRunDecision) error) (domain.AutoRunDecision, error) {
	d, err := s.GetAutoRunDecision(ctx, id)
	if err != nil {
		return domain.AutoRunDecision{}, err
	}
	if err := fn(&d); err != nil {
		return domain.AutoRunDecision{}, err
	}
	d.UpdatedAt = time.Now().UTC()
	var notifiedRaw, answeredRaw string
	if d.NotifiedAt != nil && !d.NotifiedAt.IsZero() {
		notifiedRaw = d.NotifiedAt.UTC().Format(time.RFC3339Nano)
	}
	if d.AnsweredAt != nil && !d.AnsweredAt.IsZero() {
		answeredRaw = d.AnsweredAt.UTC().Format(time.RFC3339Nano)
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE auto_run_decisions
		SET status = ?, answer = ?, answered_by = ?, notified_at = ?, answered_at = ?, updated_at = ?
		WHERE id = ?
	`, d.Status, d.Answer, d.AnsweredBy, notifiedRaw, answeredRaw, d.UpdatedAt.Format(time.RFC3339Nano), d.ID)
	if err != nil {
		return domain.AutoRunDecision{}, err
	}
	return d, nil
}

func scanAutoRunDecision(row mcpRowScanner) (domain.AutoRunDecision, error) {
	var d domain.AutoRunDecision
	var optsRaw, notifiedRaw, answeredRaw, createdRaw, updatedRaw string
	if err := row.Scan(
		&d.ID, &d.ShortCode, &d.RunID, &d.TaskID, &d.TaskTitle,
		&d.StageSeq, &d.StageName, &d.Question, &optsRaw, &d.ContextSnapshot,
		&d.Status, &d.Answer, &d.AnsweredBy, &notifiedRaw, &answeredRaw, &createdRaw, &updatedRaw,
	); err != nil {
		return domain.AutoRunDecision{}, err
	}
	d.Options = unmarshalStringSlice(optsRaw)
	if strings.TrimSpace(notifiedRaw) != "" {
		t := parseTime(notifiedRaw)
		if !t.IsZero() {
			d.NotifiedAt = &t
		}
	}
	if strings.TrimSpace(answeredRaw) != "" {
		t := parseTime(answeredRaw)
		if !t.IsZero() {
			d.AnsweredAt = &t
		}
	}
	d.CreatedAt = parseTime(createdRaw)
	d.UpdatedAt = parseTime(updatedRaw)
	return d, nil
}

// --- Runner Environment Locks ---

// NormalizeEnvLockKey 将共享环境锁标识规范化为去空白小写形式。
func NormalizeEnvLockKey(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

// NormalizeEnvLockMode 将环境锁模式规范化为 "shared"（共享读锁）或 "exclusive"（默认独占写锁）。
func NormalizeEnvLockMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "shared", "read":
		return "shared"
	default:
		return "exclusive"
	}
}

// TryAcquireEnvLock 在单事务内以读写锁语义原子尝试获取环境锁：
//   - shared（读锁）：只要不存在其他 runID 持有的 exclusive 写锁即可并发获取；同 runID 重入保持其既有最高模式；
//   - exclusive（写锁）：仅在无其他 runID 持锁（读锁或写锁）时可获取；同 runID 单独持读锁时允许平滑升级为写锁。
func (s *Store) TryAcquireEnvLock(ctx context.Context, envKey, runID, stage, mode string) (bool, domain.EnvLockRecord, error) {
	key := NormalizeEnvLockKey(envKey)
	runID = strings.TrimSpace(runID)
	stage = strings.TrimSpace(stage)
	reqMode := NormalizeEnvLockMode(mode)
	if key == "" || runID == "" {
		return false, domain.EnvLockRecord{}, fmt.Errorf("env_key and run_id are required")
	}
	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339Nano)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, domain.EnvLockRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		SELECT holder_run_id, lock_mode
		FROM runner_env_locks
		WHERE env_key = ?
	`, key)
	if err != nil {
		return false, domain.EnvLockRecord{}, err
	}
	var (
		selfMode       string
		otherHolders   int
		otherExclusive bool
	)
	for rows.Next() {
		var hID, hMode string
		if serr := rows.Scan(&hID, &hMode); serr != nil {
			_ = rows.Close()
			return false, domain.EnvLockRecord{}, serr
		}
		hMode = NormalizeEnvLockMode(hMode)
		if hID == runID {
			selfMode = hMode
		} else {
			otherHolders++
			if hMode == "exclusive" {
				otherExclusive = true
			}
		}
	}
	if rerr := rows.Err(); rerr != nil {
		_ = rows.Close()
		return false, domain.EnvLockRecord{}, rerr
	}
	_ = rows.Close()

	conflict := (reqMode == "exclusive" && otherHolders > 0) || (reqMode == "shared" && otherExclusive)
	if conflict {
		_ = tx.Rollback()
		cur, gerr := s.GetEnvLock(ctx, key)
		if gerr != nil {
			if errors.Is(gerr, ErrNotFound) {
				return false, domain.EnvLockRecord{}, nil
			}
			return false, domain.EnvLockRecord{}, gerr
		}
		return false, cur, nil
	}

	targetMode := reqMode
	if selfMode == "exclusive" && reqMode == "shared" {
		// Re-entering a lock already held exclusively by the same run preserves exclusive mode.
		targetMode = "exclusive"
	}

	if selfMode != "" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE runner_env_locks
			SET lock_mode = ?, holder_stage = ?, updated_at = ?
			WHERE env_key = ? AND holder_run_id = ?
		`, targetMode, stage, nowStr, key, runID); err != nil {
			return false, domain.EnvLockRecord{}, err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO runner_env_locks (env_key, holder_run_id, lock_mode, holder_stage, acquired_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?)
		`, key, runID, targetMode, stage, nowStr, nowStr); err != nil {
			return false, domain.EnvLockRecord{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return false, domain.EnvLockRecord{}, err
	}

	rec, gerr := s.GetEnvLock(ctx, key)
	if gerr != nil {
		return true, domain.EnvLockRecord{
			EnvKey:      key,
			LockMode:    targetMode,
			HolderRunID: runID,
			HolderStage: stage,
			Holders: []domain.EnvLockHolder{{
				RunID:      runID,
				LockMode:   targetMode,
				Stage:      stage,
				AcquiredAt: now,
				UpdatedAt:  now,
			}},
			AcquiredAt: now,
			UpdatedAt:  now,
		}, nil
	}
	return true, rec, nil
}

// GetEnvLock 查询指定环境锁的当前持锁聚合信息（共享读锁可能包含多名并发持有者）；未加锁返回 ErrNotFound。
func (s *Store) GetEnvLock(ctx context.Context, envKey string) (domain.EnvLockRecord, error) {
	key := NormalizeEnvLockKey(envKey)
	if key == "" {
		return domain.EnvLockRecord{}, ErrNotFound
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT l.env_key, l.holder_run_id, l.lock_mode, l.holder_stage, l.acquired_at, l.updated_at,
		       COALESCE(r.status, ''), COALESCE(t.title, ''), COALESCE(r.contract_json, '{}')
		FROM runner_env_locks l
		LEFT JOIN auto_runs r ON r.id = l.holder_run_id
		LEFT JOIN tasks t ON t.id = r.task_id
		WHERE l.env_key = ?
		ORDER BY l.acquired_at ASC
	`, key)
	if err != nil {
		return domain.EnvLockRecord{}, err
	}
	defer rows.Close()
	recs, err := scanAggregatedEnvLockRecords(rows)
	if err != nil {
		return domain.EnvLockRecord{}, err
	}
	if len(recs) == 0 {
		return domain.EnvLockRecord{}, ErrNotFound
	}
	return recs[0], nil
}

// ListEnvLocks 按加锁时间升序列出所有活跃环境锁（按 env_key 聚合多名共享读锁持有者）。
func (s *Store) ListEnvLocks(ctx context.Context) ([]domain.EnvLockRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT l.env_key, l.holder_run_id, l.lock_mode, l.holder_stage, l.acquired_at, l.updated_at,
		       COALESCE(r.status, ''), COALESCE(t.title, ''), COALESCE(r.contract_json, '{}')
		FROM runner_env_locks l
		LEFT JOIN auto_runs r ON r.id = l.holder_run_id
		LEFT JOIN tasks t ON t.id = r.task_id
		ORDER BY l.acquired_at ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAggregatedEnvLockRecords(rows)
}

// ReleaseEnvLock 释放指定环境锁；runID 非空时仅释放该 runID 的持锁记录，runID 为空时强制释放该 envKey 下全部持锁记录。
func (s *Store) ReleaseEnvLock(ctx context.Context, envKey, runID string) (bool, error) {
	key := NormalizeEnvLockKey(envKey)
	if key == "" {
		return false, nil
	}
	var (
		res sql.Result
		err error
	)
	if strings.TrimSpace(runID) == "" {
		res, err = s.db.ExecContext(ctx, `DELETE FROM runner_env_locks WHERE env_key = ?`, key)
	} else {
		res, err = s.db.ExecContext(ctx, `DELETE FROM runner_env_locks WHERE env_key = ? AND holder_run_id = ?`, key, strings.TrimSpace(runID))
	}
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ReleaseEnvLocksByRun 释放指定 Run 持有的全部环境锁，并返回被释放的 env_key 列表。
func (s *Store) ReleaseEnvLocksByRun(ctx context.Context, runID string) ([]string, error) {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT env_key FROM runner_env_locks WHERE holder_run_id = ?`, runID)
	if err != nil {
		return nil, err
	}
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err == nil && k != "" {
			keys = append(keys, k)
		}
	}
	_ = rows.Close()
	if len(keys) == 0 {
		return nil, nil
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM runner_env_locks WHERE holder_run_id = ?`, runID); err != nil {
		return nil, err
	}
	return keys, nil
}

// CleanupStaleEnvLocks 清理非 waiting_input 状态 Run 残留的陈旧环境锁（以及 waiting_input 残留的共享读锁）。
func (s *Store) CleanupStaleEnvLocks(ctx context.Context) (int, error) {
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM runner_env_locks
		WHERE lock_mode != 'exclusive'
		   OR holder_run_id NOT IN (
			SELECT id FROM auto_runs WHERE status = 'waiting_input'
		)
	`)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func scanAggregatedEnvLockRecords(rows *sql.Rows) ([]domain.EnvLockRecord, error) {
	byKey := map[string]int{}
	out := make([]domain.EnvLockRecord, 0)
	for rows.Next() {
		var (
			envKey, holderRunID, lockMode, holderStage, acquiredRaw, updatedRaw string
			holderStatus, holderTaskTitle, contractRaw                          string
		)
		if err := rows.Scan(
			&envKey, &holderRunID, &lockMode, &holderStage, &acquiredRaw, &updatedRaw,
			&holderStatus, &holderTaskTitle, &contractRaw,
		); err != nil {
			return nil, err
		}
		mode := NormalizeEnvLockMode(lockMode)
		acquiredAt := parseTime(acquiredRaw)
		updatedAt := parseTime(updatedRaw)
		if holderTaskTitle == "" && strings.TrimSpace(contractRaw) != "" {
			var c domain.RunContract
			if json.Unmarshal([]byte(contractRaw), &c) == nil {
				holderTaskTitle = strings.TrimSpace(c.Goal)
			}
		}
		holder := domain.EnvLockHolder{
			RunID:      holderRunID,
			LockMode:   mode,
			Stage:      holderStage,
			Status:     holderStatus,
			TaskTitle:  holderTaskTitle,
			AcquiredAt: acquiredAt,
			UpdatedAt:  updatedAt,
		}
		if idx, exists := byKey[envKey]; exists {
			out[idx].Holders = append(out[idx].Holders, holder)
			if mode == "exclusive" {
				out[idx].LockMode = "exclusive"
			}
			if updatedAt.After(out[idx].UpdatedAt) {
				out[idx].UpdatedAt = updatedAt
			}
		} else {
			byKey[envKey] = len(out)
			out = append(out, domain.EnvLockRecord{
				EnvKey:          envKey,
				LockMode:        mode,
				HolderRunID:     holderRunID,
				HolderStage:     holderStage,
				HolderStatus:    holderStatus,
				HolderTaskTitle: holderTaskTitle,
				Holders:         []domain.EnvLockHolder{holder},
				AcquiredAt:      acquiredAt,
				UpdatedAt:       updatedAt,
			})
		}
	}
	return out, rows.Err()
}
