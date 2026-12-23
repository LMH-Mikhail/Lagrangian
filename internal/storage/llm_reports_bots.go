// llm_reports_bots.go 实现 LLM 模型配置与场景路由、工作报告模板与历史快照、
// 聊天机器人实例/主动推送路由、多轮对话记忆、高风险动作确认及 Outbox 可靠投递队列的持久化。
package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

// --- LLM Profiles & Scenario Routes ---

// ListLLMProfiles 按创建时间升序返回全部 LLM 模型配置。
func (s *Store) ListLLMProfiles(ctx context.Context) ([]domain.LLMProfile, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, driver, base_url, model, secret_ref, command_template,
		       timeout_sec, temperature, max_tokens, supports_tools, enabled,
		       options_json, last_error, last_tested_at, created_at, updated_at
		FROM llm_profiles
		ORDER BY created_at ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]domain.LLMProfile, 0)
	for rows.Next() {
		p, err := scanLLMProfile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetLLMProfile 按 ID 查询单个 LLM 配置；未命中返回 ErrNotFound。
func (s *Store) GetLLMProfile(ctx context.Context, id string) (domain.LLMProfile, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, driver, base_url, model, secret_ref, command_template,
		       timeout_sec, temperature, max_tokens, supports_tools, enabled,
		       options_json, last_error, last_tested_at, created_at, updated_at
		FROM llm_profiles WHERE id = ?
	`, id)
	p, err := scanLLMProfile(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.LLMProfile{}, ErrNotFound
	}
	return p, err
}

// CreateLLMProfile 创建新的 LLM 配置记录（凭据仅存 secret_ref）。
func (s *Store) CreateLLMProfile(ctx context.Context, p domain.LLMProfile) (domain.LLMProfile, error) {
	if p.ID == "" {
		p.ID = uuid.NewString()
	}
	now := time.Now().UTC()
	p.CreatedAt = now
	p.UpdatedAt = now
	optsRaw := marshalJSON(p.Options, "{}")
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO llm_profiles (
			id, name, driver, base_url, model, secret_ref, command_template,
			timeout_sec, temperature, max_tokens, supports_tools, enabled,
			options_json, last_error, last_tested_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?)
	`,
		p.ID, p.Name, p.Driver, p.BaseURL, p.Model, p.SecretRef, p.CommandTemplate,
		p.TimeoutSec, p.Temperature, p.MaxTokens, boolToInt(p.SupportsTools), boolToInt(p.Enabled),
		optsRaw, p.LastError,
		p.CreatedAt.UTC().Format(time.RFC3339Nano),
		p.UpdatedAt.UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return domain.LLMProfile{}, err
	}
	p.HasSecret = p.SecretRef != ""
	return p, nil
}

// UpdateLLMProfile 通过回调原地修改并持久化指定 LLM 配置；未命中返回 ErrNotFound。
func (s *Store) UpdateLLMProfile(ctx context.Context, id string, fn func(*domain.LLMProfile) error) (domain.LLMProfile, error) {
	p, err := s.GetLLMProfile(ctx, id)
	if err != nil {
		return domain.LLMProfile{}, err
	}
	if err := fn(&p); err != nil {
		return domain.LLMProfile{}, err
	}
	p.UpdatedAt = time.Now().UTC()
	testedRaw := ""
	if p.LastTestedAt != nil && !p.LastTestedAt.IsZero() {
		testedRaw = p.LastTestedAt.UTC().Format(time.RFC3339Nano)
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE llm_profiles
		SET name = ?, driver = ?, base_url = ?, model = ?, secret_ref = ?, command_template = ?,
		    timeout_sec = ?, temperature = ?, max_tokens = ?, supports_tools = ?, enabled = ?,
		    options_json = ?, last_error = ?, last_tested_at = ?, updated_at = ?
		WHERE id = ?
	`,
		p.Name, p.Driver, p.BaseURL, p.Model, p.SecretRef, p.CommandTemplate,
		p.TimeoutSec, p.Temperature, p.MaxTokens, boolToInt(p.SupportsTools), boolToInt(p.Enabled),
		marshalJSON(p.Options, "{}"), p.LastError, testedRaw,
		p.UpdatedAt.UTC().Format(time.RFC3339Nano), p.ID,
	)
	if err != nil {
		return domain.LLMProfile{}, err
	}
	p.HasSecret = p.SecretRef != ""
	return p, nil
}

// DeleteLLMProfile 删除 LLM 配置并自动清空 llm_routes 中指向该配置的主/备路由引用。
func (s *Store) DeleteLLMProfile(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM llm_profiles WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	_, _ = s.db.ExecContext(ctx, `UPDATE llm_routes SET profile_id = '' WHERE profile_id = ?`, id)
	_, _ = s.db.ExecContext(ctx, `UPDATE llm_routes SET fallback_profile_id = '' WHERE fallback_profile_id = ?`, id)
	return nil
}

// ListLLMRoutes 返回全部业务场景到 LLM 配置的路由映射。
func (s *Store) ListLLMRoutes(ctx context.Context) ([]domain.LLMRoute, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT scenario, profile_id, fallback_profile_id, updated_at
		FROM llm_routes ORDER BY scenario ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.LLMRoute, 0)
	for rows.Next() {
		var r domain.LLMRoute
		var updRaw string
		if err := rows.Scan(&r.Scenario, &r.ProfileID, &r.FallbackProfileID, &updRaw); err != nil {
			return nil, err
		}
		r.UpdatedAt = parseTime(updRaw)
		out = append(out, r)
	}
	return out, rows.Err()
}

// UpsertLLMRoutes 在单事务内批量更新各业务场景的主/备 LLM 路由配置。
func (s *Store) UpsertLLMRoutes(ctx context.Context, routes []domain.LLMRoute) ([]domain.LLMRoute, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, r := range routes {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO llm_routes (scenario, profile_id, fallback_profile_id, updated_at)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(scenario) DO UPDATE SET
				profile_id = excluded.profile_id,
				fallback_profile_id = excluded.fallback_profile_id,
				updated_at = excluded.updated_at
		`, r.Scenario, r.ProfileID, r.FallbackProfileID, now); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.ListLLMRoutes(ctx)
}

func scanLLMProfile(row mcpRowScanner) (domain.LLMProfile, error) {
	var p domain.LLMProfile
	var supportsTools, enabled int
	var optsRaw, testedRaw, createdRaw, updatedRaw string
	if err := row.Scan(
		&p.ID, &p.Name, &p.Driver, &p.BaseURL, &p.Model, &p.SecretRef, &p.CommandTemplate,
		&p.TimeoutSec, &p.Temperature, &p.MaxTokens, &supportsTools, &enabled,
		&optsRaw, &p.LastError, &testedRaw, &createdRaw, &updatedRaw,
	); err != nil {
		return domain.LLMProfile{}, err
	}
	p.SupportsTools = supportsTools != 0
	p.Enabled = enabled != 0
	p.HasSecret = p.SecretRef != ""
	p.Options = unmarshalStringMap(optsRaw)
	if strings.TrimSpace(testedRaw) != "" {
		t := parseTime(testedRaw)
		if !t.IsZero() {
			p.LastTestedAt = &t
		}
	}
	p.CreatedAt = parseTime(createdRaw)
	p.UpdatedAt = parseTime(updatedRaw)
	return p, nil
}

// --- Report Configs & Snapshots ---

// ListReportConfigs 返回全部工作报告模板配置。
func (s *Store) ListReportConfigs(ctx context.Context) ([]domain.ReportConfig, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, period_type, period_rule_json, sources_json, exclude_task_ids_json, exclude_tags_json,
		       template, llm_profile_id, verify_facts, cron_expr, bot_role, enabled, created_at, updated_at
		FROM report_configs ORDER BY created_at ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.ReportConfig, 0)
	for rows.Next() {
		c, err := scanReportConfig(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// GetReportConfig 按 ID 查询单个工作报告模板；未命中返回 ErrNotFound。
func (s *Store) GetReportConfig(ctx context.Context, id string) (domain.ReportConfig, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, period_type, period_rule_json, sources_json, exclude_task_ids_json, exclude_tags_json,
		       template, llm_profile_id, verify_facts, cron_expr, bot_role, enabled, created_at, updated_at
		FROM report_configs WHERE id = ?
	`, id)
	c, err := scanReportConfig(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ReportConfig{}, ErrNotFound
	}
	return c, err
}

// CreateReportConfig 持久化新建工作报告模板（含统计周期规则、数据源、排除项与定时 Cron）。
func (s *Store) CreateReportConfig(ctx context.Context, c domain.ReportConfig) (domain.ReportConfig, error) {
	if c.ID == "" {
		c.ID = uuid.NewString()
	}
	now := time.Now().UTC()
	c.CreatedAt = now
	c.UpdatedAt = now
	periodRuleJSON := ""
	if c.PeriodRule != nil {
		periodRuleJSON = marshalJSON(c.PeriodRule, "")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO report_configs (
			id, name, period_type, period_rule_json, sources_json, exclude_task_ids_json, exclude_tags_json,
			template, llm_profile_id, verify_facts, cron_expr, bot_role, enabled, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		c.ID, c.Name, c.PeriodType, periodRuleJSON, marshalJSON(c.Sources, "[]"),
		marshalJSON(c.ExcludeTaskIDs, "[]"), marshalJSON(c.ExcludeTags, "[]"),
		c.Template, c.LLMProfileID, boolToInt(c.VerifyFacts), c.CronExpr, c.BotRole, boolToInt(c.Enabled),
		c.CreatedAt.UTC().Format(time.RFC3339Nano),
		c.UpdatedAt.UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return domain.ReportConfig{}, err
	}
	return c, nil
}

// UpdateReportConfig 通过回调更新工作报告模板；未命中返回 ErrNotFound。
func (s *Store) UpdateReportConfig(ctx context.Context, id string, fn func(*domain.ReportConfig) error) (domain.ReportConfig, error) {
	c, err := s.GetReportConfig(ctx, id)
	if err != nil {
		return domain.ReportConfig{}, err
	}
	if err := fn(&c); err != nil {
		return domain.ReportConfig{}, err
	}
	c.UpdatedAt = time.Now().UTC()
	periodRuleJSON := ""
	if c.PeriodRule != nil {
		periodRuleJSON = marshalJSON(c.PeriodRule, "")
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE report_configs
		SET name = ?, period_type = ?, period_rule_json = ?, sources_json = ?, exclude_task_ids_json = ?, exclude_tags_json = ?,
		    template = ?, llm_profile_id = ?, verify_facts = ?, cron_expr = ?, bot_role = ?, enabled = ?, updated_at = ?
		WHERE id = ?
	`,
		c.Name, c.PeriodType, periodRuleJSON, marshalJSON(c.Sources, "[]"),
		marshalJSON(c.ExcludeTaskIDs, "[]"), marshalJSON(c.ExcludeTags, "[]"),
		c.Template, c.LLMProfileID, boolToInt(c.VerifyFacts), c.CronExpr, c.BotRole, boolToInt(c.Enabled),
		c.UpdatedAt.UTC().Format(time.RFC3339Nano), c.ID,
	)
	if err != nil {
		return domain.ReportConfig{}, err
	}
	return c, nil
}

// DeleteReportConfig 删除指定工作报告模板；未命中返回 ErrNotFound。
func (s *Store) DeleteReportConfig(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM report_configs WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// CreateReportSnapshot 归档一份已生成的工作报告快照（含原始证据与事实核验结果）。
func (s *Store) CreateReportSnapshot(ctx context.Context, snap domain.ReportSnapshot) (domain.ReportSnapshot, error) {
	if snap.ID == "" {
		snap.ID = uuid.NewString()
	}
	if snap.CreatedAt.IsZero() {
		snap.CreatedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO report_snapshots (
			id, config_id, title, period_start, period_end, sources_json,
			evidence_json, rendered_md, llm_profile_id, llm_model, fact_check_json, status, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		snap.ID, snap.ConfigID, snap.Title, snap.PeriodStart, snap.PeriodEnd,
		marshalJSON(snap.Sources, "[]"), marshalJSON(snap.Evidence, "{}"),
		snap.RenderedMD, snap.LLMProfileID, snap.LLMModel, marshalJSON(snap.FactCheck, "{}"),
		snap.Status, snap.CreatedAt.UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return domain.ReportSnapshot{}, err
	}
	return snap, nil
}

// ListReportSnapshots 按创建时间倒序查询报告历史快照，可按 configID 过滤。
func (s *Store) ListReportSnapshots(ctx context.Context, configID string, limit int) ([]domain.ReportSnapshot, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	var rows *sql.Rows
	var err error
	if strings.TrimSpace(configID) != "" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, config_id, title, period_start, period_end, sources_json,
			       evidence_json, rendered_md, llm_profile_id, llm_model, fact_check_json, status, created_at
			FROM report_snapshots WHERE config_id = ?
			ORDER BY created_at DESC LIMIT ?
		`, strings.TrimSpace(configID), limit)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, config_id, title, period_start, period_end, sources_json,
			       evidence_json, rendered_md, llm_profile_id, llm_model, fact_check_json, status, created_at
			FROM report_snapshots ORDER BY created_at DESC LIMIT ?
		`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.ReportSnapshot, 0)
	for rows.Next() {
		sn, err := scanReportSnapshot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sn)
	}
	return out, rows.Err()
}

// GetReportSnapshot 按 ID 查询单份报告快照；未命中返回 ErrNotFound。
func (s *Store) GetReportSnapshot(ctx context.Context, id string) (domain.ReportSnapshot, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, config_id, title, period_start, period_end, sources_json,
		       evidence_json, rendered_md, llm_profile_id, llm_model, fact_check_json, status, created_at
		FROM report_snapshots WHERE id = ?
	`, id)
	sn, err := scanReportSnapshot(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ReportSnapshot{}, ErrNotFound
	}
	return sn, err
}

// UpdateReportSnapshot 通过回调更新报告快照正文、标题、事实核验结果或发布状态。
func (s *Store) UpdateReportSnapshot(ctx context.Context, id string, fn func(*domain.ReportSnapshot) error) (domain.ReportSnapshot, error) {
	sn, err := s.GetReportSnapshot(ctx, id)
	if err != nil {
		return domain.ReportSnapshot{}, err
	}
	if err := fn(&sn); err != nil {
		return domain.ReportSnapshot{}, err
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE report_snapshots
		SET title = ?, rendered_md = ?, fact_check_json = ?, status = ?
		WHERE id = ?
	`,
		sn.Title, sn.RenderedMD, marshalJSON(sn.FactCheck, "{}"), sn.Status, sn.ID,
	)
	if err != nil {
		return domain.ReportSnapshot{}, err
	}
	return sn, nil
}

// DeleteReportSnapshot 删除指定历史报告快照；未命中返回 ErrNotFound。
func (s *Store) DeleteReportSnapshot(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM report_snapshots WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func scanReportConfig(row mcpRowScanner) (domain.ReportConfig, error) {
	var c domain.ReportConfig
	var periodRuleRaw, sourcesRaw, excludeTaskIDsRaw, excludeTagsRaw, createdRaw, updatedRaw string
	var verifyFacts, enabled int
	if err := row.Scan(
		&c.ID, &c.Name, &c.PeriodType, &periodRuleRaw, &sourcesRaw, &excludeTaskIDsRaw, &excludeTagsRaw,
		&c.Template, &c.LLMProfileID, &verifyFacts, &c.CronExpr, &c.BotRole, &enabled, &createdRaw, &updatedRaw,
	); err != nil {
		return domain.ReportConfig{}, err
	}
	if strings.TrimSpace(periodRuleRaw) != "" {
		var rule domain.ReportPeriodRule
		if err := json.Unmarshal([]byte(periodRuleRaw), &rule); err == nil && strings.TrimSpace(rule.Mode) != "" {
			c.PeriodRule = &rule
		}
	}
	c.Sources = unmarshalStringSlice(sourcesRaw)
	c.ExcludeTaskIDs = unmarshalStringSlice(excludeTaskIDsRaw)
	c.ExcludeTags = unmarshalStringSlice(excludeTagsRaw)
	c.VerifyFacts = verifyFacts != 0
	c.Enabled = enabled != 0
	c.CreatedAt = parseTime(createdRaw)
	c.UpdatedAt = parseTime(updatedRaw)
	return c, nil
}

func scanReportSnapshot(row mcpRowScanner) (domain.ReportSnapshot, error) {
	var sn domain.ReportSnapshot
	var sourcesRaw, evidenceRaw, factRaw, createdRaw string
	if err := row.Scan(
		&sn.ID, &sn.ConfigID, &sn.Title, &sn.PeriodStart, &sn.PeriodEnd,
		&sourcesRaw, &evidenceRaw, &sn.RenderedMD, &sn.LLMProfileID, &sn.LLMModel,
		&factRaw, &sn.Status, &createdRaw,
	); err != nil {
		return domain.ReportSnapshot{}, err
	}
	sn.Sources = unmarshalStringSlice(sourcesRaw)
	_ = json.Unmarshal([]byte(evidenceRaw), &sn.Evidence)
	_ = json.Unmarshal([]byte(factRaw), &sn.FactCheck)
	sn.CreatedAt = parseTime(createdRaw)
	return sn, nil
}

// --- Bot Instances, Routes & Outbox Queue ---

// ListBotInstances 返回全部聊天机器人实例配置与运行态摘要。
func (s *Store) ListBotInstances(ctx context.Context) ([]domain.BotInstance, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, driver, secret_ref, roles_json, options_json, enabled,
		       status, last_heartbeat_at, last_error, created_at, updated_at
		FROM bot_instances ORDER BY created_at ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.BotInstance, 0)
	for rows.Next() {
		b, err := scanBotInstance(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// GetBotInstance 按 ID 查询单个机器人实例；未命中返回 ErrNotFound。
func (s *Store) GetBotInstance(ctx context.Context, id string) (domain.BotInstance, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, driver, secret_ref, roles_json, options_json, enabled,
		       status, last_heartbeat_at, last_error, created_at, updated_at
		FROM bot_instances WHERE id = ?
	`, id)
	b, err := scanBotInstance(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.BotInstance{}, ErrNotFound
	}
	return b, err
}

// CreateBotInstance 创建机器人实例并依据启用状态设置初始运行态（idle / disabled）。
func (s *Store) CreateBotInstance(ctx context.Context, b domain.BotInstance) (domain.BotInstance, error) {
	if b.ID == "" {
		b.ID = uuid.NewString()
	}
	now := time.Now().UTC()
	b.CreatedAt = now
	b.UpdatedAt = now
	if b.Status == "" {
		if b.Enabled {
			b.Status = "idle"
		} else {
			b.Status = "disabled"
		}
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO bot_instances (
			id, name, driver, secret_ref, roles_json, options_json, enabled,
			status, last_heartbeat_at, last_error, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?)
	`,
		b.ID, b.Name, b.Driver, b.SecretRef, marshalJSON(b.Roles, "[]"),
		marshalJSON(b.Options, "{}"), boolToInt(b.Enabled), b.Status, b.LastError,
		b.CreatedAt.UTC().Format(time.RFC3339Nano),
		b.UpdatedAt.UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return domain.BotInstance{}, err
	}
	b.HasSecret = b.SecretRef != ""
	return b, nil
}

// UpdateBotInstance 通过回调修改机器人配置、角色与扩展选项；未命中返回 ErrNotFound。
func (s *Store) UpdateBotInstance(ctx context.Context, id string, fn func(*domain.BotInstance) error) (domain.BotInstance, error) {
	b, err := s.GetBotInstance(ctx, id)
	if err != nil {
		return domain.BotInstance{}, err
	}
	if err := fn(&b); err != nil {
		return domain.BotInstance{}, err
	}
	b.UpdatedAt = time.Now().UTC()
	hbRaw := ""
	if b.LastHeartbeatAt != nil && !b.LastHeartbeatAt.IsZero() {
		hbRaw = b.LastHeartbeatAt.UTC().Format(time.RFC3339Nano)
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE bot_instances
		SET name = ?, driver = ?, secret_ref = ?, roles_json = ?, options_json = ?,
		    enabled = ?, status = ?, last_heartbeat_at = ?, last_error = ?, updated_at = ?
		WHERE id = ?
	`,
		b.Name, b.Driver, b.SecretRef, marshalJSON(b.Roles, "[]"), marshalJSON(b.Options, "{}"),
		boolToInt(b.Enabled), b.Status, hbRaw, b.LastError,
		b.UpdatedAt.UTC().Format(time.RFC3339Nano), b.ID,
	)
	if err != nil {
		return domain.BotInstance{}, err
	}
	b.HasSecret = b.SecretRef != ""
	return b, nil
}

// UpdateBotHeartbeat 刷新机器人在线状态、心跳时间与最近通道错误。
func (s *Store) UpdateBotHeartbeat(ctx context.Context, id, status, lastErr string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
		UPDATE bot_instances
		SET status = ?, last_heartbeat_at = ?, last_error = ?, updated_at = ?
		WHERE id = ?
	`, status, now, lastErr, now, id)
	return err
}

// DeleteBotInstance 删除机器人实例，并级联清理其推送路由、多轮会话记忆与待确认动作。
func (s *Store) DeleteBotInstance(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM bot_instances WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	_, _ = s.db.ExecContext(ctx, `DELETE FROM bot_routes WHERE bot_id = ?`, id)
	_, _ = s.db.ExecContext(ctx, `DELETE FROM bot_chat_messages WHERE bot_id = ?`, id)
	_, _ = s.db.ExecContext(ctx, `DELETE FROM bot_pending_actions WHERE bot_id = ?`, id)
	return nil
}

// --- Bot Multi-Turn Chat Memory ---

// AppendBotChatMessage 向 (bot_id, sender_id) 会话窗口追加一条消息，并按 maxKeep 滚动裁剪旧消息。
func (s *Store) AppendBotChatMessage(ctx context.Context, botID, senderID, role, content string, maxKeep int) error {
	botID = strings.TrimSpace(botID)
	senderID = strings.TrimSpace(senderID)
	role = strings.TrimSpace(role)
	content = strings.TrimSpace(content)
	if botID == "" || senderID == "" || role == "" || content == "" {
		return nil
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO bot_chat_messages (id, bot_id, sender_id, role, content, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, "bmsg-"+uuid.NewString()[:8], botID, senderID, role, content, now); err != nil {
		return err
	}
	if maxKeep <= 0 {
		maxKeep = 40
	}
	_, _ = s.db.ExecContext(ctx, `
		DELETE FROM bot_chat_messages
		WHERE bot_id = ? AND sender_id = ?
		  AND id NOT IN (
			SELECT id FROM bot_chat_messages
			WHERE bot_id = ? AND sender_id = ?
			ORDER BY created_at DESC
			LIMIT ?
		  )
	`, botID, senderID, botID, senderID, maxKeep)
	return nil
}

// UpsertProactiveBotChatMessage 将主动推送消息写入对话记忆，并按前缀替换同类别历史推送快照，
// 防止高频巡检或定时报告占满上下文窗口、挤出真实用户多轮对话。
func (s *Store) UpsertProactiveBotChatMessage(ctx context.Context, botID, senderID, prefix, content string, maxKeep int) error {
	botID = strings.TrimSpace(botID)
	senderID = strings.TrimSpace(senderID)
	prefix = strings.TrimSpace(prefix)
	content = strings.TrimSpace(content)
	if botID == "" || senderID == "" || content == "" {
		return nil
	}
	if prefix != "" {
		_, _ = s.db.ExecContext(ctx, `
			DELETE FROM bot_chat_messages
			WHERE bot_id = ? AND sender_id = ? AND role = 'assistant'
			  AND substr(content, 1, ?) = ?
		`, botID, senderID, len([]rune(prefix)), prefix)
	}
	return s.AppendBotChatMessage(ctx, botID, senderID, "assistant", content, maxKeep)
}

// ListBotChatMessages 拉取指定会话最近 limit 条消息，并按时间正序返回以直接拼装 LLM 上下文。
func (s *Store) ListBotChatMessages(ctx context.Context, botID, senderID string, limit int) ([]domain.BotChatMessage, error) {
	if limit <= 0 {
		limit = 16
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, bot_id, sender_id, role, content, created_at
		FROM (
			SELECT id, bot_id, sender_id, role, content, created_at
			FROM bot_chat_messages
			WHERE bot_id = ? AND sender_id = ?
			ORDER BY created_at DESC
			LIMIT ?
		)
		ORDER BY created_at ASC
	`, strings.TrimSpace(botID), strings.TrimSpace(senderID), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.BotChatMessage, 0)
	for rows.Next() {
		var m domain.BotChatMessage
		var createdRaw string
		if err := rows.Scan(&m.ID, &m.BotID, &m.SenderID, &m.Role, &m.Content, &createdRaw); err != nil {
			return nil, err
		}
		m.CreatedAt = parseTime(createdRaw)
		out = append(out, m)
	}
	return out, rows.Err()
}

// ClearBotChatMessages 清空指定机器人与发送者的全部多轮记忆。
func (s *Store) ClearBotChatMessages(ctx context.Context, botID, senderID string) error {
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM bot_chat_messages WHERE bot_id = ? AND sender_id = ?
	`, strings.TrimSpace(botID), strings.TrimSpace(senderID))
	return err
}

// --- Bot Pending High-Risk Action Confirmations ---

// CreateBotPendingAction 创建一条待用户二次确认的高风险动作（默认 15 分钟过期，并分配短码如 C1）。
func (s *Store) CreateBotPendingAction(ctx context.Context, a domain.BotPendingAction) (domain.BotPendingAction, error) {
	now := time.Now().UTC()
	if strings.TrimSpace(a.ID) == "" {
		a.ID = "bact-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	}
	a.BotID = strings.TrimSpace(a.BotID)
	a.SenderID = strings.TrimSpace(a.SenderID)
	a.ActionType = strings.TrimSpace(a.ActionType)
	if a.Status == "" {
		a.Status = "pending"
	}
	if a.PayloadJSON == "" {
		a.PayloadJSON = "{}"
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = now
	}
	if a.ExpiresAt.IsZero() {
		a.ExpiresAt = now.Add(15 * time.Minute)
	}
	if strings.TrimSpace(a.ShortCode) == "" {
		var count int
		_ = s.db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM bot_pending_actions WHERE bot_id = ? AND sender_id = ?
		`, a.BotID, a.SenderID).Scan(&count)
		a.ShortCode = fmt.Sprintf("C%d", count+1)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO bot_pending_actions (
			id, short_code, bot_id, sender_id, action_type, target_summary,
			payload_json, preview_md, status, result_md, expires_at, created_at, resolved_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '')
	`, a.ID, a.ShortCode, a.BotID, a.SenderID, a.ActionType, a.TargetSummary,
		a.PayloadJSON, a.PreviewMD, a.Status, a.ResultMD,
		a.ExpiresAt.UTC().Format(time.RFC3339Nano), a.CreatedAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return domain.BotPendingAction{}, err
	}
	return a, nil
}

// ExpireBotPendingActions 将指定会话中已超时的 pending 动作批量置为 expired。
func (s *Store) ExpireBotPendingActions(ctx context.Context, botID, senderID string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE bot_pending_actions
		SET status = 'expired', resolved_at = ?
		WHERE bot_id = ? AND sender_id = ? AND status = 'pending' AND expires_at <= ?
	`, now.UTC().Format(time.RFC3339Nano), strings.TrimSpace(botID), strings.TrimSpace(senderID), now.UTC().Format(time.RFC3339Nano))
	return err
}

// ListBotPendingActions 查询会话下的待确认/历史高风险动作；查询待确认项前先自动触发过期收敛。
func (s *Store) ListBotPendingActions(ctx context.Context, botID, senderID, status string, limit int) ([]domain.BotPendingAction, error) {
	botID = strings.TrimSpace(botID)
	senderID = strings.TrimSpace(senderID)
	status = strings.TrimSpace(status)
	if status == "" || status == "pending" {
		_ = s.ExpireBotPendingActions(ctx, botID, senderID, time.Now().UTC())
	}
	if limit <= 0 {
		limit = 20
	}
	query := `
		SELECT id, short_code, bot_id, sender_id, action_type, target_summary,
		       payload_json, preview_md, status, result_md, expires_at, created_at, resolved_at
		FROM bot_pending_actions
		WHERE bot_id = ? AND sender_id = ?`
	args := []any{botID, senderID}
	if status != "" && status != "all" {
		query += ` AND status = ?`
		args = append(args, status)
	}
	query += ` ORDER BY created_at DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.BotPendingAction, 0)
	for rows.Next() {
		a, err := scanBotPendingAction(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// GetBotPendingActionByCodeOrID 按短码（忽略大小写）或完整 ID 查找待确认动作，查询前自动收敛超时项。
func (s *Store) GetBotPendingActionByCodeOrID(ctx context.Context, botID, senderID, codeOrID string) (domain.BotPendingAction, error) {
	botID = strings.TrimSpace(botID)
	senderID = strings.TrimSpace(senderID)
	needle := strings.TrimSpace(codeOrID)
	_ = s.ExpireBotPendingActions(ctx, botID, senderID, time.Now().UTC())

	row := s.db.QueryRowContext(ctx, `
		SELECT id, short_code, bot_id, sender_id, action_type, target_summary,
		       payload_json, preview_md, status, result_md, expires_at, created_at, resolved_at
		FROM bot_pending_actions
		WHERE bot_id = ? AND sender_id = ? AND (UPPER(short_code) = UPPER(?) OR id = ?)
		ORDER BY created_at DESC LIMIT 1
	`, botID, senderID, needle, needle)
	a, err := scanBotPendingAction(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.BotPendingAction{}, ErrNotFound
	}
	return a, err
}

// ResolveBotPendingAction 原子将处于 pending 状态的动作流转为终态（如 confirmed / canceled / failed）；
// 若已被处理或不存在则返回 ErrNotFound，防止重复确认执行。
func (s *Store) ResolveBotPendingAction(ctx context.Context, id, status, resultMD string) (domain.BotPendingAction, error) {
	now := time.Now().UTC()
	res, err := s.db.ExecContext(ctx, `
		UPDATE bot_pending_actions
		SET status = ?, result_md = ?, resolved_at = ?
		WHERE id = ? AND status = 'pending'
	`, strings.TrimSpace(status), resultMD, now.Format(time.RFC3339Nano), strings.TrimSpace(id))
	if err != nil {
		return domain.BotPendingAction{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return domain.BotPendingAction{}, ErrNotFound
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT id, short_code, bot_id, sender_id, action_type, target_summary,
		       payload_json, preview_md, status, result_md, expires_at, created_at, resolved_at
		FROM bot_pending_actions WHERE id = ?
	`, strings.TrimSpace(id))
	return scanBotPendingAction(row)
}

func scanBotPendingAction(row mcpRowScanner) (domain.BotPendingAction, error) {
	var a domain.BotPendingAction
	var expiresRaw, createdRaw, resolvedRaw string
	if err := row.Scan(
		&a.ID, &a.ShortCode, &a.BotID, &a.SenderID, &a.ActionType, &a.TargetSummary,
		&a.PayloadJSON, &a.PreviewMD, &a.Status, &a.ResultMD, &expiresRaw, &createdRaw, &resolvedRaw,
	); err != nil {
		return domain.BotPendingAction{}, err
	}
	a.ExpiresAt = parseTime(expiresRaw)
	a.CreatedAt = parseTime(createdRaw)
	if strings.TrimSpace(resolvedRaw) != "" {
		t := parseTime(resolvedRaw)
		if !t.IsZero() {
			a.ResolvedAt = &t
		}
	}
	return a, nil
}

// ListBotRoutes 返回全部机器人主动推送与报告订阅路由规则。
func (s *Store) ListBotRoutes(ctx context.Context) ([]domain.BotRoute, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, bot_id, name, role, event_kind, cron_expr, filter_json, enabled, last_run_at, created_at, updated_at
		FROM bot_routes ORDER BY created_at ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.BotRoute, 0)
	for rows.Next() {
		r, err := scanBotRoute(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetBotRoute 按 ID 查询单条推送路由规则；未命中返回 ErrNotFound。
func (s *Store) GetBotRoute(ctx context.Context, id string) (domain.BotRoute, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, bot_id, name, role, event_kind, cron_expr, filter_json, enabled, last_run_at, created_at, updated_at
		FROM bot_routes WHERE id = ?
	`, id)
	r, err := scanBotRoute(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.BotRoute{}, ErrNotFound
	}
	return r, err
}

// CreateBotRoute 新增一条机器人主动推送或报告订阅路由。
func (s *Store) CreateBotRoute(ctx context.Context, r domain.BotRoute) (domain.BotRoute, error) {
	if r.ID == "" {
		r.ID = uuid.NewString()
	}
	now := time.Now().UTC()
	r.CreatedAt = now
	r.UpdatedAt = now
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO bot_routes (id, bot_id, name, role, event_kind, cron_expr, filter_json, enabled, last_run_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?)
	`,
		r.ID, r.BotID, r.Name, r.Role, r.EventKind, r.CronExpr, marshalJSON(r.Filter, "{}"),
		boolToInt(r.Enabled), r.CreatedAt.UTC().Format(time.RFC3339Nano), r.UpdatedAt.UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return domain.BotRoute{}, err
	}
	return r, nil
}

// UpdateBotRoute 通过回调更新推送路由的过滤口径、Cron 计划或启用状态。
func (s *Store) UpdateBotRoute(ctx context.Context, id string, fn func(*domain.BotRoute) error) (domain.BotRoute, error) {
	r, err := s.GetBotRoute(ctx, id)
	if err != nil {
		return domain.BotRoute{}, err
	}
	if err := fn(&r); err != nil {
		return domain.BotRoute{}, err
	}
	r.UpdatedAt = time.Now().UTC()
	lastRunRaw := ""
	if r.LastRunAt != nil && !r.LastRunAt.IsZero() {
		lastRunRaw = r.LastRunAt.UTC().Format(time.RFC3339Nano)
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE bot_routes
		SET bot_id = ?, name = ?, role = ?, event_kind = ?, cron_expr = ?, filter_json = ?,
		    enabled = ?, last_run_at = ?, updated_at = ?
		WHERE id = ?
	`,
		r.BotID, r.Name, r.Role, r.EventKind, r.CronExpr, marshalJSON(r.Filter, "{}"),
		boolToInt(r.Enabled), lastRunRaw, r.UpdatedAt.UTC().Format(time.RFC3339Nano), r.ID,
	)
	if err != nil {
		return domain.BotRoute{}, err
	}
	return r, nil
}

// MarkBotRouteRan 更新推送路由最近一次执行时间戳。
func (s *Store) MarkBotRouteRan(ctx context.Context, id string, at time.Time) error {
	ts := at.UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `UPDATE bot_routes SET last_run_at = ?, updated_at = ? WHERE id = ?`, ts, ts, id)
	return err
}

// DeleteBotRoute 删除指定推送路由；未命中返回 ErrNotFound。
func (s *Store) DeleteBotRoute(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM bot_routes WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// EnqueueOutboxMessage 将外发消息幂等写入 Outbox 投递队列，返回 (消息, 是否实际新入队, 错误)。
//
// Outbox 幂等去重契约：
//   - 依赖 outbox_messages.dedupe_key 唯一索引与 INSERT OR IGNORE 语义；
//   - 当调用方传入相同的业务 dedupe_key（例如同一 Cron 周期的巡检、同一报告快照或同一决策告警）时，
//     重复写入被数据库层直接静默忽略并返回 enqueued=false，彻底杜绝多触发源或进程重启导致的重复推送。
func (s *Store) EnqueueOutboxMessage(ctx context.Context, m domain.OutboxMessage) (domain.OutboxMessage, bool, error) {
	if m.ID == "" {
		m.ID = uuid.NewString()
	}
	now := time.Now().UTC()
	m.CreatedAt = now
	m.UpdatedAt = now
	if m.Status == "" {
		m.Status = "pending"
	}
	if m.MaxAttempts <= 0 {
		m.MaxAttempts = 5
	}
	nextRetry := now.Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO outbox_messages (
			id, bot_id, role, target, title, content_md, card_json, dedupe_key,
			status, attempts, max_attempts, next_retry_at, last_error, sent_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, '', '', ?, ?)
	`,
		m.ID, m.BotID, m.Role, m.Target, m.Title, m.ContentMD, m.CardJSON, m.DedupeKey,
		m.Status, m.MaxAttempts, nextRetry,
		m.CreatedAt.UTC().Format(time.RFC3339Nano),
		m.UpdatedAt.UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return domain.OutboxMessage{}, false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return m, false, nil // deduplicated
	}
	return m, true, nil
}

// ListOutboxMessages 按创建时间倒序查询 Outbox 消息列表，可按状态过滤。
func (s *Store) ListOutboxMessages(ctx context.Context, status string, limit int) ([]domain.OutboxMessage, error) {
	if limit <= 0 || limit > 200 {
		limit = 60
	}
	var where string
	var args []any
	if st := strings.TrimSpace(status); st != "" {
		where = " WHERE om.status = ?"
		args = append(args, st)
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `
		SELECT om.id, om.bot_id, COALESCE(b.name, om.bot_id), om.role, om.target, om.title, om.content_md,
		       COALESCE(om.card_json, ''), om.dedupe_key, om.status, om.attempts, om.max_attempts, om.next_retry_at, om.last_error,
		       om.sent_at, om.created_at, om.updated_at
		FROM outbox_messages om
		LEFT JOIN bot_instances b ON b.id = om.bot_id
	`+where+` ORDER BY om.created_at DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.OutboxMessage, 0)
	for rows.Next() {
		m, err := scanOutboxMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ListDueOutboxMessages 按 FIFO 检索当前到期可投递的 pending/failed 消息，供 Outbox Worker 消费。
func (s *Store) ListDueOutboxMessages(ctx context.Context, now time.Time, limit int) ([]domain.OutboxMessage, error) {
	if limit <= 0 {
		limit = 30
	}
	nowStr := now.UTC().Format(time.RFC3339Nano)
	rows, err := s.db.QueryContext(ctx, `
		SELECT om.id, om.bot_id, COALESCE(b.name, om.bot_id), om.role, om.target, om.title, om.content_md,
		       COALESCE(om.card_json, ''), om.dedupe_key, om.status, om.attempts, om.max_attempts, om.next_retry_at, om.last_error,
		       om.sent_at, om.created_at, om.updated_at
		FROM outbox_messages om
		LEFT JOIN bot_instances b ON b.id = om.bot_id
		WHERE om.status IN ('pending', 'failed')
		  AND (om.next_retry_at = '' OR om.next_retry_at <= ?)
		ORDER BY om.created_at ASC
		LIMIT ?
	`, nowStr, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.OutboxMessage, 0)
	for rows.Next() {
		m, err := scanOutboxMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// MarkOutboxSent 标记 Outbox 消息已成功投递并记录发送时间。
func (s *Store) MarkOutboxSent(ctx context.Context, id string, attempts int) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
		UPDATE outbox_messages
		SET status = 'sent', attempts = ?, last_error = '', sent_at = ?, updated_at = ?
		WHERE id = ?
	`, attempts, now, now, id)
	return err
}

// MarkOutboxFailed 记录投递失败原因与下次退避重试时间；当重试次数达到 maxAttempts 时转入 dead 死信终态。
func (s *Store) MarkOutboxFailed(ctx context.Context, id string, attempts, maxAttempts int, errMsg string, nextRetry time.Time) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	status := "failed"
	retryStr := nextRetry.UTC().Format(time.RFC3339Nano)
	if attempts >= maxAttempts {
		status = "dead"
		retryStr = ""
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE outbox_messages
		SET status = ?, attempts = ?, next_retry_at = ?, last_error = ?, updated_at = ?
		WHERE id = ?
	`, status, attempts, retryStr, errMsg, now, id)
	return err
}

// ResetOutboxForRetry 将失败或死信的 Outbox 消息重置为 pending 并立即重新排队投递；未命中返回 ErrNotFound。
func (s *Store) ResetOutboxForRetry(ctx context.Context, id string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `
		UPDATE outbox_messages
		SET status = 'pending', attempts = 0, next_retry_at = ?, last_error = '', updated_at = ?
		WHERE id = ?
	`, now, now, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteOutboxMessage 删除指定的 Outbox 队列记录；未命中返回 ErrNotFound。
func (s *Store) DeleteOutboxMessage(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM outbox_messages WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func scanBotInstance(row mcpRowScanner) (domain.BotInstance, error) {
	var b domain.BotInstance
	var rolesRaw, optsRaw, hbRaw, createdRaw, updatedRaw string
	var enabled int
	if err := row.Scan(
		&b.ID, &b.Name, &b.Driver, &b.SecretRef, &rolesRaw, &optsRaw, &enabled,
		&b.Status, &hbRaw, &b.LastError, &createdRaw, &updatedRaw,
	); err != nil {
		return domain.BotInstance{}, err
	}
	b.Roles = unmarshalStringSlice(rolesRaw)
	b.Options = unmarshalStringMap(optsRaw)
	b.Enabled = enabled != 0
	b.HasSecret = b.SecretRef != ""
	if strings.TrimSpace(hbRaw) != "" {
		t := parseTime(hbRaw)
		if !t.IsZero() {
			b.LastHeartbeatAt = &t
		}
	}
	b.CreatedAt = parseTime(createdRaw)
	b.UpdatedAt = parseTime(updatedRaw)
	return b, nil
}

func scanBotRoute(row mcpRowScanner) (domain.BotRoute, error) {
	var r domain.BotRoute
	var filterRaw, lastRunRaw, createdRaw, updatedRaw string
	var enabled int
	if err := row.Scan(
		&r.ID, &r.BotID, &r.Name, &r.Role, &r.EventKind, &r.CronExpr,
		&filterRaw, &enabled, &lastRunRaw, &createdRaw, &updatedRaw,
	); err != nil {
		return domain.BotRoute{}, err
	}
	r.Filter = unmarshalStringMap(filterRaw)
	r.Enabled = enabled != 0
	if strings.TrimSpace(lastRunRaw) != "" {
		t := parseTime(lastRunRaw)
		if !t.IsZero() {
			r.LastRunAt = &t
		}
	}
	r.CreatedAt = parseTime(createdRaw)
	r.UpdatedAt = parseTime(updatedRaw)
	return r, nil
}

func scanOutboxMessage(row mcpRowScanner) (domain.OutboxMessage, error) {
	var m domain.OutboxMessage
	var retryRaw, sentRaw, createdRaw, updatedRaw string
	if err := row.Scan(
		&m.ID, &m.BotID, &m.BotName, &m.Role, &m.Target, &m.Title, &m.ContentMD,
		&m.CardJSON, &m.DedupeKey, &m.Status, &m.Attempts, &m.MaxAttempts, &retryRaw, &m.LastError,
		&sentRaw, &createdRaw, &updatedRaw,
	); err != nil {
		return domain.OutboxMessage{}, err
	}
	if strings.TrimSpace(retryRaw) != "" {
		t := parseTime(retryRaw)
		if !t.IsZero() {
			m.NextRetryAt = &t
		}
	}
	if strings.TrimSpace(sentRaw) != "" {
		t := parseTime(sentRaw)
		if !t.IsZero() {
			m.SentAt = &t
		}
	}
	m.CreatedAt = parseTime(createdRaw)
	m.UpdatedAt = parseTime(updatedRaw)
	return m, nil
}

func marshalJSON(v any, fallback string) string {
	b, err := json.Marshal(v)
	if err != nil || len(b) == 0 || string(b) == "null" {
		return fallback
	}
	return string(b)
}

func unmarshalStringMap(raw string) map[string]string {
	out := map[string]string{}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

func unmarshalStringSlice(raw string) []string {
	out := []string{}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}
