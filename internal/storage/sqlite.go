// Package storage 实现 Lagrangian 的 SQLite 持久化层与本地附件存储。
// 全程基于纯 Go 驱动 modernc.org/sqlite，保持零 CGO 单二进制部署特性。
// 并发模型采用「单写连接 + SQLite WAL 模式 + 独立只读连接池」以消除写锁竞争。
package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

var (
	// ErrNotFound 表示按主键或唯一条件未检索到目标记录。
	ErrNotFound = errors.New("record not found")
	// ErrConflict 表示写入触发唯一性约束冲突或受保护资源状态不允许当前变更。
	ErrConflict = errors.New("record conflict")
)

// Store 封装 SQLite 读写连接池及本地附件根目录。
// db 固定为单连接用于串行化写入；readDB 在非内存库场景下以 query_only(ON) 打开多连接池供高并发读取。
type Store struct {
	db             *sql.DB
	readDB         *sql.DB
	attachmentsDir string
}

// TaskFilter 定义任务列表的过滤条件。
type TaskFilter struct {
	Status          string
	Search          string
	IncludeArchived bool
}

// Open 初始化 SQLite 数据库与附件目录，并自动执行待应用的迁移脚本及内置工作流模板初始化。
//
// 并发策略说明：
//   - 写连接启用 SQLite WAL、foreign_keys(ON)、Busy Timeout (5000ms) 与 synchronous(NORMAL)，
//     并显式限制 SetMaxOpenConns(1) 串行化写事务，避免纯 Go SQLite 驱动下并发写入触发 SQLITE_BUSY。
//   - 对磁盘数据库额外开启 query_only(ON) 独立读连接池（最多 8 连接），利用 WAL 读写不互斥特性提升查询吞吐；
//     内存库（:memory:）无法跨连接共享数据，因此读写复用同一连接。
func Open(dbPath, attachmentsDir string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("create db parent dir: %w", err)
	}
	if err := os.MkdirAll(attachmentsDir, 0o755); err != nil {
		return nil, fmt.Errorf("create attachments dir: %w", err)
	}

	dsn := dbPath + "?_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)

	readDB := db
	trimmedPath := strings.TrimSpace(dbPath)
	if trimmedPath != ":memory:" && !strings.HasPrefix(trimmedPath, "file::memory:") {
		readDSN := dbPath + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=query_only(ON)"
		rdb, rerr := sql.Open("sqlite", readDSN)
		if rerr != nil {
			_ = db.Close()
			return nil, fmt.Errorf("open sqlite reader: %w", rerr)
		}
		rdb.SetMaxOpenConns(8)
		rdb.SetMaxIdleConns(4)
		readDB = rdb
	}

	s := &Store{db: db, readDB: readDB, attachmentsDir: attachmentsDir}
	if err := s.migrate(context.Background()); err != nil {
		_ = s.Close()
		return nil, err
	}
	if err := s.EnsureBuiltinWorkflowTemplates(context.Background()); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

// reader 返回用于只读查询的连接池（磁盘库走 WAL 只读池，内存库回退到主连接）。
func (s *Store) reader() *sql.DB {
	if s.readDB != nil {
		return s.readDB
	}
	return s.db
}

// Close 依次释放只读连接池与主写连接，返回首个关闭错误。
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	var firstErr error
	if s.readDB != nil && s.readDB != s.db {
		if err := s.readDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.db != nil {
		if err := s.db.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// AttachmentsDir 返回本地附件文件落盘根目录。
func (s *Store) AttachmentsDir() string {
	return s.attachmentsDir
}

// migrate 按嵌入目录 migrations/*.sql 的文件名字典序单向执行尚未应用的 DDL 迁移。
//
// 迁移版本不可变约束：
//   - schema_migrations 仅按文件名记录已应用版本，不校验内容哈希也不支持回滚；
//   - 已发布或已执行过的迁移脚本严禁原地修改，后续表结构变更必须追加更高编号的新迁移文件；
//   - 每个迁移脚本在独立事务内与版本记录原子提交，防止半成品 Schema 残留。
func (s *Store) migrate(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version TEXT PRIMARY KEY,
			applied_at TEXT NOT NULL
		)
	`)
	if err != nil {
		return fmt.Errorf("init schema_migrations: %w", err)
	}

	entries, err := migrationFS.ReadDir("migrations")
	if err != nil {
		return fmt.Errorf("read migrations: %w", err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		version := entry.Name()
		var exists int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM schema_migrations WHERE version = ?`, version).Scan(&exists); err != nil {
			return err
		}
		if exists > 0 {
			continue
		}
		sqlBytes, err := migrationFS.ReadFile("migrations/" + version)
		if err != nil {
			return err
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, string(sqlBytes)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply migration %s: %w", version, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?)`, version, time.Now().UTC().Format(time.RFC3339)); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// --- Workstation Nodes ---

// UpsertWorkstation 注册或刷新工作站节点元数据及心跳时间。
// 冲突更新时保留已存在的有效非空字段，避免部分字段缺失的心跳覆盖既有主机信息。
func (s *Store) UpsertWorkstation(ctx context.Context, node domain.WorkstationNode) error {
	mode := strings.TrimSpace(node.Mode)
	if mode == "" {
		if node.AgentVersion == "local-direct" || strings.HasPrefix(node.ID, "local:") {
			mode = "local_direct"
		} else {
			mode = "remote_push"
		}
	}
	hbStr := ""
	if !node.LastHeartbeatAt.IsZero() {
		hbStr = node.LastHeartbeatAt.UTC().Format(time.RFC3339Nano)
	}
	createdAt := node.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO workstation_nodes (id, name, mode, os, arch, agent_version, last_heartbeat_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = CASE WHEN excluded.name != '' THEN excluded.name ELSE workstation_nodes.name END,
			mode = CASE WHEN excluded.mode != '' THEN excluded.mode ELSE workstation_nodes.mode END,
			os = CASE WHEN excluded.os != '' AND excluded.os != 'unknown' THEN excluded.os ELSE workstation_nodes.os END,
			arch = CASE WHEN excluded.arch != '' AND excluded.arch != 'unknown' THEN excluded.arch ELSE workstation_nodes.arch END,
			agent_version = CASE WHEN excluded.agent_version != '' THEN excluded.agent_version ELSE workstation_nodes.agent_version END,
			last_heartbeat_at = CASE WHEN excluded.last_heartbeat_at != '' THEN excluded.last_heartbeat_at ELSE workstation_nodes.last_heartbeat_at END
	`, node.ID, node.Name, mode, node.OS, node.Arch, node.AgentVersion,
		hbStr,
		createdAt.UTC().Format(time.RFC3339Nano))
	return err
}

// ListWorkstations 按最近心跳时间降序返回所有已注册工作站（无心跳记录排在末尾）。
func (s *Store) ListWorkstations(ctx context.Context) ([]domain.WorkstationNode, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, mode, os, arch, agent_version, last_heartbeat_at, created_at
		FROM workstation_nodes
		ORDER BY CASE WHEN last_heartbeat_at = '' THEN 1 ELSE 0 END, last_heartbeat_at DESC, created_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]domain.WorkstationNode, 0)
	for rows.Next() {
		var n domain.WorkstationNode
		var hbRaw, createdRaw string
		if err := rows.Scan(&n.ID, &n.Name, &n.Mode, &n.OS, &n.Arch, &n.AgentVersion, &hbRaw, &createdRaw); err != nil {
			return nil, err
		}
		n.LastHeartbeatAt = parseTime(hbRaw)
		n.CreatedAt = parseTime(createdRaw)
		out = append(out, n)
	}
	return out, rows.Err()
}

// --- Tasks ---

func encodeTaskAutoScope(scope *domain.TaskAutoScope) string {
	if scope == nil {
		return "{}"
	}
	b, err := json.Marshal(scope)
	if err != nil || len(b) == 0 {
		return "{}"
	}
	return string(b)
}

func decodeTaskAutoScope(raw string) *domain.TaskAutoScope {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" || trimmed == "null" {
		return nil
	}
	var s domain.TaskAutoScope
	if err := json.Unmarshal([]byte(trimmed), &s); err != nil {
		return nil
	}
	if !s.Enabled && len(s.IssuePrefixes) == 0 && len(s.TitleKeywords) == 0 &&
		strings.TrimSpace(s.ActionMode) == "" && strings.TrimSpace(s.DefaultTemplateID) == "" &&
		strings.TrimSpace(s.DefaultRunnerID) == "" && len(s.DefaultRepos) == 0 &&
		strings.TrimSpace(s.ExtraContext) == "" {
		return nil
	}
	return &s
}

// CreateTask 持久化新建任务及其初始标签、自动作用域与实时态快照。
func (s *Store) CreateTask(ctx context.Context, t domain.Task) (domain.Task, error) {
	tagsBytes, _ := json.Marshal(nonNilStrings(t.Tags))
	scopeRaw := encodeTaskAutoScope(t.AutoScope)
	var completedAt any
	if t.CompletedAt != nil {
		completedAt = t.CompletedAt.UTC().Format(time.RFC3339Nano)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO tasks (
			id, title, description, status, priority, next_action, blocker,
			resume_condition, tags_json, due_date, product_line, auto_scope_json,
			live_snapshot_json, live_snapshot_fingerprint, live_snapshot_updated_at,
			auto_managed, status_locked_at, archived, created_at, updated_at, completed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		t.ID, t.Title, t.Description, t.Status, t.Priority, t.NextAction, t.Blocker,
		t.ResumeCondition, string(tagsBytes), t.DueDate, t.ProductLine, scopeRaw,
		encodeTaskLiveSnapshot(t.LiveSnapshot), liveSnapshotFingerprint(t.LiveSnapshot), t.LiveSnapshotUpdatedAt,
		boolToInt(t.AutoManaged), t.StatusLockedAt, boolToInt(t.Archived),
		t.CreatedAt.UTC().Format(time.RFC3339Nano),
		t.UpdatedAt.UTC().Format(time.RFC3339Nano),
		completedAt,
	)
	if err != nil {
		return domain.Task{}, err
	}
	t.Tags = nonNilStrings(t.Tags)
	return t, nil
}

// UpdateTask 更新任务核心字段与归档/完成状态；不覆盖自动生成的实时态快照字段。
// 若目标任务不存在返回 ErrNotFound。
func (s *Store) UpdateTask(ctx context.Context, t domain.Task) (domain.Task, error) {
	tagsBytes, _ := json.Marshal(nonNilStrings(t.Tags))
	scopeRaw := encodeTaskAutoScope(t.AutoScope)
	var completedAt any
	if t.CompletedAt != nil {
		completedAt = t.CompletedAt.UTC().Format(time.RFC3339Nano)
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE tasks SET
			title = ?, description = ?, status = ?, priority = ?,
			next_action = ?, blocker = ?, resume_condition = ?,
			tags_json = ?, due_date = ?, product_line = ?, auto_scope_json = ?,
			status_locked_at = ?, archived = ?, updated_at = ?, completed_at = ?
		WHERE id = ?
	`,
		t.Title, t.Description, t.Status, t.Priority,
		t.NextAction, t.Blocker, t.ResumeCondition,
		string(tagsBytes), t.DueDate, t.ProductLine, scopeRaw,
		t.StatusLockedAt, boolToInt(t.Archived),
		t.UpdatedAt.UTC().Format(time.RFC3339Nano), completedAt, t.ID,
	)
	if err != nil {
		return domain.Task{}, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return domain.Task{}, ErrNotFound
	}
	t.Tags = nonNilStrings(t.Tags)
	return t, nil
}

// DeleteTask 删除任务记录（由外键级联清理关联子表），并在删除成功后同步清理该任务关联的本地附件文件。
// 若任务不存在返回 ErrNotFound。
func (s *Store) DeleteTask(ctx context.Context, id string) error {
	atts, _ := s.ListAttachments(ctx, id)
	res, err := s.db.ExecContext(ctx, `DELETE FROM tasks WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	for _, a := range atts {
		if a.StorageRelPath != "" {
			_ = os.Remove(filepath.Join(s.attachmentsDir, a.StorageRelPath))
		}
	}
	return nil
}

// GetTask 通过 WAL 只读池查询单条任务，并聚合进展、有效提交、仓库绑定、附件、子任务及开启中 MR 计数。
// 未命中时返回 ErrNotFound。
func (s *Store) GetTask(ctx context.Context, id string) (domain.Task, error) {
	row := s.reader().QueryRowContext(ctx, `
		SELECT
			t.id, t.title, t.description, t.status, t.priority, t.next_action,
			t.blocker, t.resume_condition, t.tags_json, t.due_date, t.product_line, t.auto_scope_json,
			t.live_snapshot_json, t.live_snapshot_updated_at, t.auto_managed, t.status_locked_at, t.archived,
			t.created_at, t.updated_at, t.completed_at,
			(SELECT COUNT(1) FROM task_progress p WHERE p.task_id = t.id),
			(SELECT COUNT(1) FROM commit_links c WHERE c.task_id = t.id AND c.superseded_by = ''),
			(SELECT COUNT(1) FROM repo_bindings r WHERE r.task_id = t.id),
			(SELECT COUNT(1) FROM attachments a WHERE a.task_id = t.id),
			(SELECT COUNT(1) FROM task_subtasks st WHERE st.task_id = t.id AND st.deleted = 0 AND st.status != 'canceled'),
			(SELECT COUNT(1) FROM task_subtasks st WHERE st.task_id = t.id AND st.deleted = 0 AND st.status = 'done'),
			(SELECT COUNT(1) FROM task_subtasks st WHERE st.task_id = t.id AND st.deleted = 0 AND st.status = 'blocked'),
			(SELECT COUNT(1) FROM remote_links rl WHERE rl.task_id = t.id AND rl.remote_kind IN ('merge_request', 'mr', 'pr') AND LOWER(rl.remote_state) IN ('opened', 'open'))
		FROM tasks t
		WHERE t.id = ?
	`, id)
	t, err := scanTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Task{}, ErrNotFound
	}
	return t, err
}

// ListTasks 通过 WAL 只读池按条件检索任务列表，默认排除已归档任务并按未归档优先、更新时间降序排列。
func (s *Store) ListTasks(ctx context.Context, f TaskFilter) ([]domain.Task, error) {
	var conds []string
	var args []any

	if !f.IncludeArchived {
		conds = append(conds, "t.archived = 0")
	}
	if f.Status != "" {
		conds = append(conds, "t.status = ?")
		args = append(args, f.Status)
	}
	if q := strings.TrimSpace(f.Search); q != "" {
		like := "%" + q + "%"
		conds = append(conds, "(t.title LIKE ? OR t.description LIKE ? OR t.next_action LIKE ? OR t.blocker LIKE ? OR t.tags_json LIKE ?)")
		args = append(args, like, like, like, like, like)
	}

	where := ""
	if len(conds) > 0 {
		where = "WHERE " + strings.Join(conds, " AND ")
	}

	query := fmt.Sprintf(`
		SELECT
			t.id, t.title, t.description, t.status, t.priority, t.next_action,
			t.blocker, t.resume_condition, t.tags_json, t.due_date, t.product_line, t.auto_scope_json,
			t.live_snapshot_json, t.live_snapshot_updated_at, t.auto_managed, t.status_locked_at, t.archived,
			t.created_at, t.updated_at, t.completed_at,
			(SELECT COUNT(1) FROM task_progress p WHERE p.task_id = t.id),
			(SELECT COUNT(1) FROM commit_links c WHERE c.task_id = t.id AND c.superseded_by = ''),
			(SELECT COUNT(1) FROM repo_bindings r WHERE r.task_id = t.id),
			(SELECT COUNT(1) FROM attachments a WHERE a.task_id = t.id),
			(SELECT COUNT(1) FROM task_subtasks st WHERE st.task_id = t.id AND st.deleted = 0 AND st.status != 'canceled'),
			(SELECT COUNT(1) FROM task_subtasks st WHERE st.task_id = t.id AND st.deleted = 0 AND st.status = 'done'),
			(SELECT COUNT(1) FROM task_subtasks st WHERE st.task_id = t.id AND st.deleted = 0 AND st.status = 'blocked'),
			(SELECT COUNT(1) FROM remote_links rl WHERE rl.task_id = t.id AND rl.remote_kind IN ('merge_request', 'mr', 'pr') AND LOWER(rl.remote_state) IN ('opened', 'open'))
		FROM tasks t
		%s
		ORDER BY t.archived ASC, t.updated_at DESC
	`, where)

	rows, err := s.reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	tasks := make([]domain.Task, 0)
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

// --- Progress Entries ---

// CreateProgress 追加一条任务进展记录，并同步推进所属任务的 updated_at。
func (s *Store) CreateProgress(ctx context.Context, p domain.ProgressEntry) (domain.ProgressEntry, error) {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO task_progress (id, task_id, title, body, occurred_on, source, dedup_key, evidence_fingerprint, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, p.ID, p.TaskID, p.Title, p.Body, p.OccurredOn, p.Source, p.DedupKey, p.EvidenceFingerprint,
		p.CreatedAt.UTC().Format(time.RFC3339Nano),
		p.UpdatedAt.UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return domain.ProgressEntry{}, err
	}
	_, _ = s.db.ExecContext(ctx, `UPDATE tasks SET updated_at = ? WHERE id = ?`, p.UpdatedAt.UTC().Format(time.RFC3339Nano), p.TaskID)
	return p, nil
}

// GetProgressByDedupKey 按 (task_id, dedup_key) 查找最新进展记录，供自动同步幂等去重使用。
func (s *Store) GetProgressByDedupKey(ctx context.Context, taskID, dedupKey string) (domain.ProgressEntry, error) {
	dedupKey = strings.TrimSpace(dedupKey)
	if dedupKey == "" {
		return domain.ProgressEntry{}, ErrNotFound
	}
	var p domain.ProgressEntry
	var createdRaw, updatedRaw string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, task_id, title, body, occurred_on, source, dedup_key, evidence_fingerprint, created_at, updated_at
		FROM task_progress
		WHERE task_id = ? AND dedup_key = ?
		ORDER BY updated_at DESC
		LIMIT 1
	`, taskID, dedupKey).Scan(&p.ID, &p.TaskID, &p.Title, &p.Body, &p.OccurredOn, &p.Source, &p.DedupKey, &p.EvidenceFingerprint, &createdRaw, &updatedRaw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ProgressEntry{}, ErrNotFound
		}
		return domain.ProgressEntry{}, err
	}
	p.CreatedAt = parseTime(createdRaw)
	p.UpdatedAt = parseTime(updatedRaw)
	return p, nil
}

// UpsertProgressByDedupKey 按 dedup_key 幂等写入或更新进展；dedup_key 为空时直接新增记录。
func (s *Store) UpsertProgressByDedupKey(ctx context.Context, p domain.ProgressEntry) (domain.ProgressEntry, error) {
	p.DedupKey = strings.TrimSpace(p.DedupKey)
	if p.DedupKey == "" {
		return s.CreateProgress(ctx, p)
	}
	existing, err := s.GetProgressByDedupKey(ctx, p.TaskID, p.DedupKey)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return s.CreateProgress(ctx, p)
		}
		return domain.ProgressEntry{}, err
	}
	nowStr := p.UpdatedAt.UTC().Format(time.RFC3339Nano)
	_, err = s.db.ExecContext(ctx, `
		UPDATE task_progress
		SET title = ?, body = ?, occurred_on = ?, source = ?, evidence_fingerprint = ?, updated_at = ?
		WHERE id = ? AND task_id = ?
	`, p.Title, p.Body, p.OccurredOn, p.Source, p.EvidenceFingerprint, nowStr, existing.ID, p.TaskID)
	if err != nil {
		return domain.ProgressEntry{}, err
	}
	_, _ = s.db.ExecContext(ctx, `UPDATE tasks SET updated_at = ? WHERE id = ?`, nowStr, p.TaskID)
	p.ID = existing.ID
	p.CreatedAt = existing.CreatedAt
	return p, nil
}

// ListProgress 按发生日期与创建时间降序返回任务的全部进展记录。
func (s *Store) ListProgress(ctx context.Context, taskID string) ([]domain.ProgressEntry, error) {
	rows, err := s.reader().QueryContext(ctx, `
		SELECT id, task_id, title, body, occurred_on, source, dedup_key, evidence_fingerprint, created_at, updated_at
		FROM task_progress
		WHERE task_id = ?
		ORDER BY occurred_on DESC, created_at DESC
	`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]domain.ProgressEntry, 0)
	for rows.Next() {
		var p domain.ProgressEntry
		var createdRaw, updatedRaw string
		if err := rows.Scan(&p.ID, &p.TaskID, &p.Title, &p.Body, &p.OccurredOn, &p.Source, &p.DedupKey, &p.EvidenceFingerprint, &createdRaw, &updatedRaw); err != nil {
			return nil, err
		}
		p.CreatedAt = parseTime(createdRaw)
		p.UpdatedAt = parseTime(updatedRaw)
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetProgress 按 (task_id, progress_id) 查询单条进展记录；未找到返回 ErrNotFound。
func (s *Store) GetProgress(ctx context.Context, taskID, progressID string) (domain.ProgressEntry, error) {
	var p domain.ProgressEntry
	var createdRaw, updatedRaw string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, task_id, title, body, occurred_on, source, dedup_key, evidence_fingerprint, created_at, updated_at
		FROM task_progress
		WHERE id = ? AND task_id = ?
	`, progressID, taskID).Scan(&p.ID, &p.TaskID, &p.Title, &p.Body, &p.OccurredOn, &p.Source, &p.DedupKey, &p.EvidenceFingerprint, &createdRaw, &updatedRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ProgressEntry{}, ErrNotFound
	}
	if err != nil {
		return domain.ProgressEntry{}, err
	}
	p.CreatedAt = parseTime(createdRaw)
	p.UpdatedAt = parseTime(updatedRaw)
	return p, nil
}

// UpdateProgress 更新单条进展内容并刷新所属任务的 updated_at；未命中返回 ErrNotFound。
func (s *Store) UpdateProgress(ctx context.Context, p domain.ProgressEntry) (domain.ProgressEntry, error) {
	nowStr := p.UpdatedAt.UTC().Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `
		UPDATE task_progress
		SET title = ?, body = ?, occurred_on = ?, source = ?, dedup_key = ?, evidence_fingerprint = ?, updated_at = ?
		WHERE id = ? AND task_id = ?
	`, p.Title, p.Body, p.OccurredOn, p.Source, p.DedupKey, p.EvidenceFingerprint, nowStr, p.ID, p.TaskID)
	if err != nil {
		return domain.ProgressEntry{}, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return domain.ProgressEntry{}, ErrNotFound
	}
	_, _ = s.db.ExecContext(ctx, `UPDATE tasks SET updated_at = ? WHERE id = ?`, nowStr, p.TaskID)
	return p, nil
}

// DeleteProgress 删除任务下的指定进展记录；未命中返回 ErrNotFound。
func (s *Store) DeleteProgress(ctx context.Context, taskID, progressID string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM task_progress WHERE id = ? AND task_id = ?`, progressID, taskID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- Attachments ---

// SaveAttachment 流式写入附件到临时文件并同步计算 SHA256，校验落盘后再原子重命名并写入数据库。
// 若数据库插入失败，自动删除已落盘文件，避免孤儿文件泄漏。
func (s *Store) SaveAttachment(ctx context.Context, att domain.Attachment, content io.Reader) (domain.Attachment, error) {
	taskDir := filepath.Join(s.attachmentsDir, sanitizeSegment(att.TaskID))
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		return domain.Attachment{}, fmt.Errorf("create attachment task dir: %w", err)
	}

	tmpFile, err := os.CreateTemp(taskDir, "upload-*")
	if err != nil {
		return domain.Attachment{}, err
	}
	tmpPath := tmpFile.Name()
	hasher := sha256.New()
	size, copyErr := io.Copy(io.MultiWriter(tmpFile, hasher), content)
	closeErr := tmpFile.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(tmpPath)
		if copyErr != nil {
			return domain.Attachment{}, copyErr
		}
		return domain.Attachment{}, closeErr
	}

	sum := hex.EncodeToString(hasher.Sum(nil))
	safeName := sanitizeFilename(att.Filename)
	relPath := filepath.Join(sanitizeSegment(att.TaskID), sum[:12]+"_"+safeName)
	finalPath := filepath.Join(s.attachmentsDir, relPath)
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return domain.Attachment{}, err
	}

	att.SHA256 = sum
	att.SizeBytes = size
	att.StorageRelPath = relPath
	att.DownloadURL = "/api/v1/attachments/" + att.ID

	var progID any
	if att.ProgressID != "" {
		progID = att.ProgressID
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO attachments (id, task_id, progress_id, filename, mime_type, size_bytes, sha256, storage_rel_path, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, att.ID, att.TaskID, progID, att.Filename, att.MimeType, att.SizeBytes, att.SHA256, att.StorageRelPath, att.CreatedAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		_ = os.Remove(finalPath)
		return domain.Attachment{}, err
	}
	return att, nil
}

// ListAttachments 查询任务下的全部附件元数据并补全下载路径。
func (s *Store) ListAttachments(ctx context.Context, taskID string) ([]domain.Attachment, error) {
	rows, err := s.reader().QueryContext(ctx, `
		SELECT id, task_id, COALESCE(progress_id, ''), filename, mime_type, size_bytes, sha256, storage_rel_path, created_at
		FROM attachments
		WHERE task_id = ?
		ORDER BY created_at DESC
	`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]domain.Attachment, 0)
	for rows.Next() {
		var a domain.Attachment
		var createdRaw string
		if err := rows.Scan(&a.ID, &a.TaskID, &a.ProgressID, &a.Filename, &a.MimeType, &a.SizeBytes, &a.SHA256, &a.StorageRelPath, &createdRaw); err != nil {
			return nil, err
		}
		a.CreatedAt = parseTime(createdRaw)
		a.DownloadURL = "/api/v1/attachments/" + a.ID
		out = append(out, a)
	}
	return out, rows.Err()
}

// GetAttachment 返回指定附件元数据及其本地绝对文件路径；未命中返回 ErrNotFound。
func (s *Store) GetAttachment(ctx context.Context, id string) (domain.Attachment, string, error) {
	var a domain.Attachment
	var createdRaw string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, task_id, COALESCE(progress_id, ''), filename, mime_type, size_bytes, sha256, storage_rel_path, created_at
		FROM attachments WHERE id = ?
	`, id).Scan(&a.ID, &a.TaskID, &a.ProgressID, &a.Filename, &a.MimeType, &a.SizeBytes, &a.SHA256, &a.StorageRelPath, &createdRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Attachment{}, "", ErrNotFound
	}
	if err != nil {
		return domain.Attachment{}, "", err
	}
	a.CreatedAt = parseTime(createdRaw)
	a.DownloadURL = "/api/v1/attachments/" + a.ID
	return a, filepath.Join(s.attachmentsDir, a.StorageRelPath), nil
}

// DeleteAttachment 删除附件数据库记录，仅当同一存储路径不再被任何其他附件引用时才清理磁盘文件。
func (s *Store) DeleteAttachment(ctx context.Context, taskID, attachmentID string) error {
	var relPath string
	err := s.db.QueryRowContext(ctx, `
		SELECT storage_rel_path FROM attachments WHERE id = ? AND task_id = ?
	`, attachmentID, taskID).Scan(&relPath)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM attachments WHERE id = ? AND task_id = ?`, attachmentID, taskID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	if strings.TrimSpace(relPath) != "" {
		var refCnt int
		if qErr := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM attachments WHERE storage_rel_path = ?`, relPath).Scan(&refCnt); qErr == nil && refCnt == 0 {
			_ = os.Remove(filepath.Join(s.attachmentsDir, relPath))
		}
	}
	return nil
}

// --- Repo Bindings ---

// CreateRepoBinding 绑定任务与代码仓库/分支；触发唯一索引冲突时返回 ErrConflict。
func (s *Store) CreateRepoBinding(ctx context.Context, b domain.RepoBinding) (domain.RepoBinding, error) {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO repo_bindings (id, task_id, workstation_id, repo_name, repo_path, branch_name, remote_url, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, b.ID, b.TaskID, b.WorkstationID, b.RepoName, b.RepoPath, b.BranchName, b.RemoteURL, b.CreatedAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return domain.RepoBinding{}, ErrConflict
		}
		return domain.RepoBinding{}, err
	}
	return b, nil
}

// ListRepoBindings 查询指定任务关联的全部仓库绑定。
func (s *Store) ListRepoBindings(ctx context.Context, taskID string) ([]domain.RepoBinding, error) {
	rows, err := s.reader().QueryContext(ctx, `
		SELECT id, task_id, workstation_id, repo_name, repo_path, branch_name, remote_url, created_at
		FROM repo_bindings WHERE task_id = ? ORDER BY created_at DESC
	`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]domain.RepoBinding, 0)
	for rows.Next() {
		var b domain.RepoBinding
		var createdRaw string
		if err := rows.Scan(&b.ID, &b.TaskID, &b.WorkstationID, &b.RepoName, &b.RepoPath, &b.BranchName, &b.RemoteURL, &createdRaw); err != nil {
			return nil, err
		}
		b.CreatedAt = parseTime(createdRaw)
		out = append(out, b)
	}
	return out, rows.Err()
}

// ListAllRepoBindings 返回全局所有仓库绑定记录，供跨任务匹配与索引使用。
func (s *Store) ListAllRepoBindings(ctx context.Context) ([]domain.RepoBinding, error) {
	rows, err := s.reader().QueryContext(ctx, `
		SELECT id, task_id, workstation_id, repo_name, repo_path, branch_name, remote_url, created_at
		FROM repo_bindings ORDER BY created_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]domain.RepoBinding, 0)
	for rows.Next() {
		var b domain.RepoBinding
		var createdRaw string
		if err := rows.Scan(&b.ID, &b.TaskID, &b.WorkstationID, &b.RepoName, &b.RepoPath, &b.BranchName, &b.RemoteURL, &createdRaw); err != nil {
			return nil, err
		}
		b.CreatedAt = parseTime(createdRaw)
		out = append(out, b)
	}
	return out, rows.Err()
}

// DeleteRepoBinding 解除任务与指定仓库的绑定关系；未命中返回 ErrNotFound。
func (s *Store) DeleteRepoBinding(ctx context.Context, taskID, bindingID string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM repo_bindings WHERE id = ? AND task_id = ?`, bindingID, taskID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- Commit Links & Rebase Supersede ---

// CreateCommitLink 记录任务与 Git 提交的关联；同一仓库重复 SHA 返回 ErrConflict。
func (s *Store) CreateCommitLink(ctx context.Context, c domain.CommitLink) (domain.CommitLink, error) {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO commit_links (
			id, task_id, repo_name, branch_name, sha, title, author,
			committed_at, patch_id, source, superseded_by, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, c.ID, c.TaskID, c.RepoName, c.BranchName, c.SHA, c.Title, c.Author,
		c.CommittedAt, c.PatchID, c.Source, c.SupersededBy, c.CreatedAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return domain.CommitLink{}, ErrConflict
		}
		return domain.CommitLink{}, err
	}
	return c, nil
}

// UpdateCommitLinkMetadata 仅用非空入参补充或修正既有提交记录的分支、标题、作者等元数据。
func (s *Store) UpdateCommitLinkMetadata(ctx context.Context, id, branchName, title, author, committedAt, source string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE commit_links
		SET branch_name = CASE WHEN ? != '' THEN ? ELSE branch_name END,
		    title = CASE WHEN ? != '' THEN ? ELSE title END,
		    author = CASE WHEN ? != '' THEN ? ELSE author END,
		    committed_at = CASE WHEN ? != '' THEN ? ELSE committed_at END,
		    source = CASE WHEN ? != '' THEN ? ELSE source END
		WHERE id = ?
	`, branchName, branchName, title, title, author, author, committedAt, committedAt, source, source, id)
	return err
}

// GetCommitLinkByRepoSHA 按 (repo_name, sha) 查找提交关联记录；未命中返回 ErrNotFound。
func (s *Store) GetCommitLinkByRepoSHA(ctx context.Context, repoName, sha string) (domain.CommitLink, error) {
	var c domain.CommitLink
	var createdRaw string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, task_id, repo_name, branch_name, sha, title, author,
		       committed_at, patch_id, source, superseded_by, created_at
		FROM commit_links WHERE repo_name = ? AND sha = ?
	`, repoName, sha).Scan(
		&c.ID, &c.TaskID, &c.RepoName, &c.BranchName, &c.SHA, &c.Title, &c.Author,
		&c.CommittedAt, &c.PatchID, &c.Source, &c.SupersededBy, &createdRaw,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.CommitLink{}, ErrNotFound
	}
	if err != nil {
		return domain.CommitLink{}, err
	}
	c.CreatedAt = parseTime(createdRaw)
	return c, nil
}

// ListCommitLinks 查询任务关联的提交列表；includeSuperseded 为 false 时过滤掉已被 rebase 替代的旧提交。
func (s *Store) ListCommitLinks(ctx context.Context, taskID string, includeSuperseded bool) ([]domain.CommitLink, error) {
	cond := "task_id = ?"
	if !includeSuperseded {
		cond += " AND superseded_by = ''"
	}
	rows, err := s.reader().QueryContext(ctx, fmt.Sprintf(`
		SELECT id, task_id, repo_name, branch_name, sha, title, author,
		       committed_at, patch_id, source, superseded_by, created_at
		FROM commit_links
		WHERE %s
		ORDER BY committed_at DESC, created_at DESC
	`, cond), taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]domain.CommitLink, 0)
	for rows.Next() {
		var c domain.CommitLink
		var createdRaw string
		if err := rows.Scan(
			&c.ID, &c.TaskID, &c.RepoName, &c.BranchName, &c.SHA, &c.Title, &c.Author,
			&c.CommittedAt, &c.PatchID, &c.Source, &c.SupersededBy, &createdRaw,
		); err != nil {
			return nil, err
		}
		c.CreatedAt = parseTime(createdRaw)
		out = append(out, c)
	}
	return out, rows.Err()
}

// DeleteCommitLink 删除任务下的指定提交关联；未命中返回 ErrNotFound。
func (s *Store) DeleteCommitLink(ctx context.Context, taskID, commitID string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM commit_links WHERE id = ? AND task_id = ?`, commitID, taskID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SupersedeCommit 在单事务内原子标记 oldCommitID 已被 rebase 后的 newCommit.SHA 替代，
// 并确保新提交绑定到同一任务（若已存在则幂等跳过插入），避免历史重写产生重复计数。
func (s *Store) SupersedeCommit(ctx context.Context, oldCommitID string, newCommit domain.CommitLink) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `UPDATE commit_links SET superseded_by = ? WHERE id = ?`, newCommit.SHA, oldCommitID); err != nil {
		return err
	}

	var existingID string
	err = tx.QueryRowContext(ctx, `SELECT id FROM commit_links WHERE repo_name = ? AND sha = ?`, newCommit.RepoName, newCommit.SHA).Scan(&existingID)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO commit_links (
				id, task_id, repo_name, branch_name, sha, title, author,
				committed_at, patch_id, source, superseded_by, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?)
		`, newCommit.ID, newCommit.TaskID, newCommit.RepoName, newCommit.BranchName,
			newCommit.SHA, newCommit.Title, newCommit.Author, newCommit.CommittedAt,
			newCommit.PatchID, newCommit.Source, newCommit.CreatedAt.UTC().Format(time.RFC3339Nano))
		if err != nil {
			return err
		}
	} else if err != nil {
		return err
	}

	return tx.Commit()
}

// CountActiveCommits 统计全局未被 rebase 替代的有效提交总数。
func (s *Store) CountActiveCommits(ctx context.Context) (int, error) {
	var cnt int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM commit_links WHERE superseded_by = ''`).Scan(&cnt)
	return cnt, err
}

// --- Helpers ---

type rowScanner interface {
	Scan(dest ...any) error
}

func scanTask(row rowScanner) (domain.Task, error) {
	var t domain.Task
	var tagsRaw, scopeRaw, snapRaw, createdRaw, updatedRaw string
	var autoManagedInt, archivedInt int
	var completedRaw sql.NullString
	err := row.Scan(
		&t.ID, &t.Title, &t.Description, &t.Status, &t.Priority, &t.NextAction,
		&t.Blocker, &t.ResumeCondition, &tagsRaw, &t.DueDate, &t.ProductLine, &scopeRaw,
		&snapRaw, &t.LiveSnapshotUpdatedAt, &autoManagedInt, &t.StatusLockedAt, &archivedInt,
		&createdRaw, &updatedRaw, &completedRaw,
		&t.ProgressCount, &t.CommitCount, &t.RepoCount, &t.AttachmentCount,
		&t.SubtaskTotal, &t.SubtaskDone, &t.SubtaskBlocked, &t.OpenMRCount,
	)
	if err != nil {
		return domain.Task{}, err
	}
	t.AutoManaged = autoManagedInt != 0
	t.Archived = archivedInt != 0
	t.AutoScope = decodeTaskAutoScope(scopeRaw)
	t.LiveSnapshot = decodeTaskLiveSnapshot(snapRaw)
	t.CreatedAt = parseTime(createdRaw)
	t.UpdatedAt = parseTime(updatedRaw)
	if completedRaw.Valid && completedRaw.String != "" {
		ct := parseTime(completedRaw.String)
		t.CompletedAt = &ct
	}
	if err := json.Unmarshal([]byte(tagsRaw), &t.Tags); err != nil || t.Tags == nil {
		t.Tags = []string{}
	}
	return t, nil
}

func parseTime(v string) time.Time {
	if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t
	}
	return time.Time{}
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func sanitizeSegment(s string) string {
	s = strings.ReplaceAll(s, "/", "_")
	s = strings.ReplaceAll(s, "\\", "_")
	s = strings.ReplaceAll(s, "..", "_")
	return s
}

func sanitizeFilename(name string) string {
	base := filepath.Base(strings.TrimSpace(name))
	if base == "" || base == "." || base == "/" {
		return "file.bin"
	}
	replacer := strings.NewReplacer(" ", "_", "/", "_", "\\", "_", ":", "_", "..", "_")
	return replacer.Replace(base)
}
