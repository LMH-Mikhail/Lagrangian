package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

type WorkspaceRepoFilter struct {
	WorkstationID string
	SourceMode    string
	SourceID      string
	DirtyOnly     bool
	CleanOnly     bool
	Query         string
	Branch        string
}

func inferSourceMode(r domain.WorkspaceRepo) string {
	m := strings.TrimSpace(r.SourceMode)
	if m == "workstation" || m == "server_local" || m == "remote_host" {
		return m
	}
	if strings.TrimSpace(r.ConnectionID) != "" || strings.HasPrefix(r.WorkstationID, "remote:") {
		return "remote_host"
	}
	if strings.HasPrefix(r.WorkstationID, "local:") {
		return "server_local"
	}
	return "workstation"
}

func deterministicRepoID(workstationID, repoPath string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(workstationID) + "\x00" + strings.TrimSpace(repoPath)))
	return "wrepo-" + hex.EncodeToString(sum[:8])
}

// ReplaceWorkstationRepos upserts the discovered repositories for a workstation
// and optionally prunes stale rows that no longer exist on disk when pruneMissing is true.
func (s *Store) ReplaceWorkstationRepos(ctx context.Context, workstationID string, repos []domain.WorkspaceRepo, pruneMissing bool) (int, error) {
	wsID := strings.TrimSpace(workstationID)
	if wsID == "" {
		return 0, fmt.Errorf("workstation_id is required")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	keepPaths := make(map[string]bool, len(repos))
	count := 0
	for _, r := range repos {
		rp := strings.TrimSpace(r.RepoPath)
		if rp == "" {
			continue
		}
		keepPaths[rp] = true
		id := strings.TrimSpace(r.ID)
		if id == "" {
			id = deterministicRepoID(wsID, rp)
		}
		localJSON, _ := json.Marshal(nonNilStrings(r.LocalBranches))
		remoteJSON, _ := json.Marshal(nonNilStrings(r.RemoteBranches))
		syncedAt := now
		if !r.SyncedAt.IsZero() {
			syncedAt = r.SyncedAt.UTC().Format(time.RFC3339Nano)
		}
		mode := inferSourceMode(r)
		_, err := tx.ExecContext(ctx, `
			INSERT INTO workspace_repos (
				id, workstation_id, source_mode, source_id, connection_id, web_url,
				name, rel_path, repo_path, branch,
				dirty, staged, modified, untracked, ahead, behind,
				last_commit_sha, last_commit_date, last_commit_subject, remote_url,
				local_branches_json, remote_branches_json, error_msg, synced_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(workstation_id, repo_path) DO UPDATE SET
				source_mode = excluded.source_mode,
				source_id = CASE WHEN excluded.source_id != '' THEN excluded.source_id ELSE workspace_repos.source_id END,
				connection_id = CASE WHEN excluded.connection_id != '' THEN excluded.connection_id ELSE workspace_repos.connection_id END,
				web_url = CASE WHEN excluded.web_url != '' THEN excluded.web_url ELSE workspace_repos.web_url END,
				name = excluded.name,
				rel_path = excluded.rel_path,
				branch = excluded.branch,
				dirty = excluded.dirty,
				staged = excluded.staged,
				modified = excluded.modified,
				untracked = excluded.untracked,
				ahead = excluded.ahead,
				behind = excluded.behind,
				last_commit_sha = excluded.last_commit_sha,
				last_commit_date = excluded.last_commit_date,
				last_commit_subject = excluded.last_commit_subject,
				remote_url = excluded.remote_url,
				local_branches_json = excluded.local_branches_json,
				remote_branches_json = excluded.remote_branches_json,
				error_msg = excluded.error_msg,
				synced_at = excluded.synced_at,
				updated_at = excluded.updated_at
		`,
			id, wsID, mode, strings.TrimSpace(r.SourceID), strings.TrimSpace(r.ConnectionID), strings.TrimSpace(r.WebURL),
			strings.TrimSpace(r.Name), strings.TrimSpace(r.RelPath), rp, strings.TrimSpace(r.Branch),
			boolToInt(r.Dirty), r.Staged, r.Modified, r.Untracked, r.Ahead, r.Behind,
			strings.TrimSpace(r.LastCommitSHA), strings.TrimSpace(r.LastCommitDate),
			strings.TrimSpace(r.LastCommitSubject), strings.TrimSpace(r.RemoteURL),
			string(localJSON), string(remoteJSON), strings.TrimSpace(r.Error), syncedAt, now,
		)
		if err != nil {
			return 0, err
		}
		count++
	}

	if pruneMissing {
		rows, err := tx.QueryContext(ctx, `SELECT id, repo_path FROM workspace_repos WHERE workstation_id = ?`, wsID)
		if err != nil {
			return 0, err
		}
		var staleIDs []string
		for rows.Next() {
			var id, rp string
			if err := rows.Scan(&id, &rp); err == nil && !keepPaths[rp] {
				staleIDs = append(staleIDs, id)
			}
		}
		_ = rows.Close()
		for _, sid := range staleIDs {
			if _, err := tx.ExecContext(ctx, `DELETE FROM workspace_repos WHERE id = ?`, sid); err != nil {
				return 0, err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return count, nil
}

// UpsertWorkspaceRepo updates a single discovered repository snapshot (e.g. after a branch action).
func (s *Store) UpsertWorkspaceRepo(ctx context.Context, r domain.WorkspaceRepo) error {
	_, err := s.ReplaceWorkstationRepos(ctx, r.WorkstationID, []domain.WorkspaceRepo{r}, false)
	return err
}

func (s *Store) ListWorkspaceRepos(ctx context.Context, f WorkspaceRepoFilter) ([]domain.WorkspaceRepo, error) {
	var where []string
	var args []any
	if ws := strings.TrimSpace(f.WorkstationID); ws != "" {
		where = append(where, "wr.workstation_id = ?")
		args = append(args, ws)
	}
	if sm := strings.TrimSpace(f.SourceMode); sm != "" {
		where = append(where, "wr.source_mode = ?")
		args = append(args, sm)
	}
	if sid := strings.TrimSpace(f.SourceID); sid != "" {
		where = append(where, "wr.source_id = ?")
		args = append(args, sid)
	}
	if f.DirtyOnly {
		where = append(where, "wr.dirty = 1")
	} else if f.CleanOnly {
		where = append(where, "wr.dirty = 0")
	}
	if br := strings.TrimSpace(f.Branch); br != "" {
		where = append(where, "wr.branch = ?")
		args = append(args, br)
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		like := "%" + strings.ToLower(q) + "%"
		where = append(where, "(LOWER(wr.name) LIKE ? OR LOWER(wr.rel_path) LIKE ? OR LOWER(wr.repo_path) LIKE ? OR LOWER(wr.branch) LIKE ? OR LOWER(wr.last_commit_subject) LIKE ?)")
		args = append(args, like, like, like, like, like)
	}

	query := `
		SELECT wr.id, wr.source_mode, wr.source_id, wr.connection_id, wr.web_url,
		       wr.workstation_id, COALESCE(wn.name, ic.name, wr.workstation_id),
		       wr.name, wr.rel_path, wr.repo_path, wr.branch,
		       wr.dirty, wr.staged, wr.modified, wr.untracked, wr.ahead, wr.behind,
		       wr.last_commit_sha, wr.last_commit_date, wr.last_commit_subject, wr.remote_url,
		       wr.local_branches_json, wr.remote_branches_json, wr.error_msg, wr.synced_at, wr.updated_at
		FROM workspace_repos wr
		LEFT JOIN workstation_nodes wn ON wn.id = wr.workstation_id
		LEFT JOIN integration_connections ic ON ic.id = wr.connection_id
	`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY wr.dirty DESC, LOWER(wr.name) ASC, wr.repo_path ASC"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []domain.WorkspaceRepo{}
	for rows.Next() {
		r, err := scanWorkspaceRepo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Enrich bound_tasks from repo_bindings + tasks
	bindRows, err := s.db.QueryContext(ctx, `
		SELECT rb.workstation_id, rb.repo_path, rb.repo_name, rb.branch_name,
		       t.id, t.title, t.status
		FROM repo_bindings rb
		JOIN tasks t ON t.id = rb.task_id
		WHERE t.archived = 0
		ORDER BY t.updated_at DESC
	`)
	if err == nil {
		defer bindRows.Close()
		byPath := map[string][]domain.BoundTaskRef{}
		byName := map[string][]domain.BoundTaskRef{}
		isLocalFSPath := func(p string) bool {
			return strings.HasPrefix(p, "/") || (len(p) >= 2 && p[1] == ':')
		}
		for bindRows.Next() {
			var wsID, rpath, rname, bname, tid, ttitle, tstatus string
			if err := bindRows.Scan(&wsID, &rpath, &rname, &bname, &tid, &ttitle, &tstatus); err != nil {
				continue
			}
			ref := domain.BoundTaskRef{
				TaskID:     tid,
				TaskTitle:  ttitle,
				TaskStatus: tstatus,
				BranchName: bname,
			}
			cleanPath := strings.TrimSpace(rpath)
			cleanName := strings.ToLower(strings.TrimSpace(rname))
			if cleanPath != "" {
				byPath[strings.ToLower(cleanPath)] = append(byPath[strings.ToLower(cleanPath)], ref)
			}
			if cleanName != "" && (cleanPath == "" || isLocalFSPath(cleanPath)) {
				byName[cleanName] = append(byName[cleanName], ref)
			}
		}
		for i := range out {
			refs := append([]domain.BoundTaskRef{}, byPath[strings.ToLower(strings.TrimSpace(out[i].RepoPath))]...)
			seen := map[string]bool{}
			for _, ref := range refs {
				seen[ref.TaskID+"|"+ref.BranchName] = true
			}
			for _, ref := range byName[strings.ToLower(strings.TrimSpace(out[i].Name))] {
				k := ref.TaskID + "|" + ref.BranchName
				if !seen[k] {
					refs = append(refs, ref)
					seen[k] = true
				}
			}
			out[i].BoundTasks = refs
		}
	}
	return out, nil
}

func (s *Store) GetWorkspaceRepoByPath(ctx context.Context, workstationID, repoPath string) (domain.WorkspaceRepo, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT wr.id, wr.source_mode, wr.source_id, wr.connection_id, wr.web_url,
		       wr.workstation_id, COALESCE(wn.name, ic.name, wr.workstation_id),
		       wr.name, wr.rel_path, wr.repo_path, wr.branch,
		       wr.dirty, wr.staged, wr.modified, wr.untracked, wr.ahead, wr.behind,
		       wr.last_commit_sha, wr.last_commit_date, wr.last_commit_subject, wr.remote_url,
		       wr.local_branches_json, wr.remote_branches_json, wr.error_msg, wr.synced_at, wr.updated_at
		FROM workspace_repos wr
		LEFT JOIN workstation_nodes wn ON wn.id = wr.workstation_id
		LEFT JOIN integration_connections ic ON ic.id = wr.connection_id
		WHERE wr.workstation_id = ? AND wr.repo_path = ?
	`, strings.TrimSpace(workstationID), strings.TrimSpace(repoPath))
	r, err := scanWorkspaceRepo(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.WorkspaceRepo{}, ErrNotFound
	}
	return r, err
}

func scanWorkspaceRepo(sc interface{ Scan(...any) error }) (domain.WorkspaceRepo, error) {
	var r domain.WorkspaceRepo
	var dirty int
	var localJSON, remoteJSON, syncedRaw, updatedRaw string
	err := sc.Scan(
		&r.ID, &r.SourceMode, &r.SourceID, &r.ConnectionID, &r.WebURL,
		&r.WorkstationID, &r.WorkstationName,
		&r.Name, &r.RelPath, &r.RepoPath, &r.Branch,
		&dirty, &r.Staged, &r.Modified, &r.Untracked, &r.Ahead, &r.Behind,
		&r.LastCommitSHA, &r.LastCommitDate, &r.LastCommitSubject, &r.RemoteURL,
		&localJSON, &remoteJSON, &r.Error, &syncedRaw, &updatedRaw,
	)
	if err != nil {
		return domain.WorkspaceRepo{}, err
	}
	r.SourceMode = inferSourceMode(r)
	r.Dirty = dirty != 0
	if err := json.Unmarshal([]byte(localJSON), &r.LocalBranches); err != nil || r.LocalBranches == nil {
		r.LocalBranches = []string{}
	}
	if err := json.Unmarshal([]byte(remoteJSON), &r.RemoteBranches); err != nil || r.RemoteBranches == nil {
		r.RemoteBranches = []string{}
	}
	r.SyncedAt = parseTime(syncedRaw)
	r.UpdatedAt = parseTime(updatedRaw)
	return r, nil
}

// ReplaceSourceRepos atomically replaces all workspace_repos owned by a specific RepoSource.
func (s *Store) ReplaceSourceRepos(ctx context.Context, sourceID string, repos []domain.WorkspaceRepo) (int, error) {
	sid := strings.TrimSpace(sourceID)
	if sid == "" {
		return 0, fmt.Errorf("source_id is required")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	keepKeys := make(map[string]bool, len(repos))
	count := 0
	for _, r := range repos {
		wsID := strings.TrimSpace(r.WorkstationID)
		rp := strings.TrimSpace(r.RepoPath)
		if wsID == "" || rp == "" {
			continue
		}
		keepKeys[wsID+"\x00"+rp] = true
		id := strings.TrimSpace(r.ID)
		if id == "" {
			id = deterministicRepoID(wsID, rp)
		}
		localJSON, _ := json.Marshal(nonNilStrings(r.LocalBranches))
		remoteJSON, _ := json.Marshal(nonNilStrings(r.RemoteBranches))
		syncedAt := now
		if !r.SyncedAt.IsZero() {
			syncedAt = r.SyncedAt.UTC().Format(time.RFC3339Nano)
		}
		mode := inferSourceMode(r)
		_, err := tx.ExecContext(ctx, `
			INSERT INTO workspace_repos (
				id, workstation_id, source_mode, source_id, connection_id, web_url,
				name, rel_path, repo_path, branch,
				dirty, staged, modified, untracked, ahead, behind,
				last_commit_sha, last_commit_date, last_commit_subject, remote_url,
				local_branches_json, remote_branches_json, error_msg, synced_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(workstation_id, repo_path) DO UPDATE SET
				source_mode = excluded.source_mode,
				source_id = excluded.source_id,
				connection_id = excluded.connection_id,
				web_url = excluded.web_url,
				name = excluded.name,
				rel_path = excluded.rel_path,
				branch = excluded.branch,
				dirty = excluded.dirty,
				staged = excluded.staged,
				modified = excluded.modified,
				untracked = excluded.untracked,
				ahead = excluded.ahead,
				behind = excluded.behind,
				last_commit_sha = excluded.last_commit_sha,
				last_commit_date = excluded.last_commit_date,
				last_commit_subject = excluded.last_commit_subject,
				remote_url = excluded.remote_url,
				local_branches_json = excluded.local_branches_json,
				remote_branches_json = excluded.remote_branches_json,
				error_msg = excluded.error_msg,
				synced_at = excluded.synced_at,
				updated_at = excluded.updated_at
		`,
			id, wsID, mode, sid, strings.TrimSpace(r.ConnectionID), strings.TrimSpace(r.WebURL),
			strings.TrimSpace(r.Name), strings.TrimSpace(r.RelPath), rp, strings.TrimSpace(r.Branch),
			boolToInt(r.Dirty), r.Staged, r.Modified, r.Untracked, r.Ahead, r.Behind,
			strings.TrimSpace(r.LastCommitSHA), strings.TrimSpace(r.LastCommitDate),
			strings.TrimSpace(r.LastCommitSubject), strings.TrimSpace(r.RemoteURL),
			string(localJSON), string(remoteJSON), strings.TrimSpace(r.Error), syncedAt, now,
		)
		if err != nil {
			return 0, err
		}
		count++
	}

	rows, err := tx.QueryContext(ctx, `SELECT id, workstation_id, repo_path FROM workspace_repos WHERE source_id = ?`, sid)
	if err != nil {
		return 0, err
	}
	var staleIDs []string
	for rows.Next() {
		var id, wsID, rp string
		if err := rows.Scan(&id, &wsID, &rp); err == nil && !keepKeys[wsID+"\x00"+rp] {
			staleIDs = append(staleIDs, id)
		}
	}
	_ = rows.Close()
	for _, stale := range staleIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM workspace_repos WHERE id = ?`, stale); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return count, nil
}

// --- Three-Mode Repo Sources CRUD ---

func (s *Store) ListRepoSources(ctx context.Context) ([]domain.RepoSource, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT rs.id, rs.name, rs.mode, rs.workstation_id, COALESCE(wn.name, ''),
		       rs.connection_id, COALESCE(ic.name, ''), COALESCE(ic.driver, ''),
		       rs.roots_json, rs.max_depth, rs.exclude_json, rs.search_filter, rs.selected_projects_json,
		       rs.enabled, rs.last_synced_at, rs.last_error, rs.created_at, rs.updated_at,
		       (SELECT COUNT(*) FROM workspace_repos wr
		        WHERE (wr.source_id = rs.id)
		           OR (rs.mode = 'workstation' AND rs.workstation_id != '' AND wr.workstation_id = rs.workstation_id)) AS repo_cnt
		FROM repo_sources rs
		LEFT JOIN workstation_nodes wn ON wn.id = rs.workstation_id
		LEFT JOIN integration_connections ic ON ic.id = rs.connection_id
		ORDER BY rs.created_at ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.RepoSource{}
	for rows.Next() {
		src, err := scanRepoSource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, src)
	}
	return out, rows.Err()
}

func (s *Store) GetRepoSource(ctx context.Context, id string) (domain.RepoSource, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT rs.id, rs.name, rs.mode, rs.workstation_id, COALESCE(wn.name, ''),
		       rs.connection_id, COALESCE(ic.name, ''), COALESCE(ic.driver, ''),
		       rs.roots_json, rs.max_depth, rs.exclude_json, rs.search_filter, rs.selected_projects_json,
		       rs.enabled, rs.last_synced_at, rs.last_error, rs.created_at, rs.updated_at,
		       (SELECT COUNT(*) FROM workspace_repos wr
		        WHERE (wr.source_id = rs.id)
		           OR (rs.mode = 'workstation' AND rs.workstation_id != '' AND wr.workstation_id = rs.workstation_id)) AS repo_cnt
		FROM repo_sources rs
		LEFT JOIN workstation_nodes wn ON wn.id = rs.workstation_id
		LEFT JOIN integration_connections ic ON ic.id = rs.connection_id
		WHERE rs.id = ?
	`, strings.TrimSpace(id))
	src, err := scanRepoSource(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.RepoSource{}, ErrNotFound
	}
	return src, err
}

func (s *Store) CreateRepoSource(ctx context.Context, src domain.RepoSource) (domain.RepoSource, error) {
	now := time.Now().UTC()
	if src.CreatedAt.IsZero() {
		src.CreatedAt = now
	}
	src.UpdatedAt = now
	if src.MaxDepth <= 0 {
		src.MaxDepth = 5
	}
	if len(src.ExcludeNames) == 0 {
		src.ExcludeNames = DefaultWorkspaceExcludes()
	}
	rootsJSON, _ := json.Marshal(nonNilStrings(src.Roots))
	exclJSON, _ := json.Marshal(nonNilStrings(src.ExcludeNames))
	selJSON, _ := json.Marshal(nonNilStrings(src.SelectedProjects))
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO repo_sources (
			id, name, mode, workstation_id, connection_id,
			roots_json, max_depth, exclude_json, search_filter, selected_projects_json,
			enabled, last_synced_at, last_error, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, '', ?, ?)
	`,
		src.ID, src.Name, src.Mode, src.WorkstationID, src.ConnectionID,
		string(rootsJSON), src.MaxDepth, string(exclJSON), src.SearchFilter, string(selJSON),
		boolToInt(src.Enabled), src.CreatedAt.Format(time.RFC3339Nano), src.UpdatedAt.Format(time.RFC3339Nano),
	)
	if err != nil {
		return domain.RepoSource{}, err
	}
	return s.GetRepoSource(ctx, src.ID)
}

func (s *Store) UpdateRepoSource(ctx context.Context, src domain.RepoSource) (domain.RepoSource, error) {
	now := time.Now().UTC()
	if src.MaxDepth <= 0 {
		src.MaxDepth = 5
	}
	if len(src.ExcludeNames) == 0 {
		src.ExcludeNames = DefaultWorkspaceExcludes()
	}
	rootsJSON, _ := json.Marshal(nonNilStrings(src.Roots))
	exclJSON, _ := json.Marshal(nonNilStrings(src.ExcludeNames))
	selJSON, _ := json.Marshal(nonNilStrings(src.SelectedProjects))
	res, err := s.db.ExecContext(ctx, `
		UPDATE repo_sources
		SET name = ?, mode = ?, workstation_id = ?, connection_id = ?,
		    roots_json = ?, max_depth = ?, exclude_json = ?, search_filter = ?,
		    selected_projects_json = ?, enabled = ?, updated_at = ?
		WHERE id = ?
	`,
		src.Name, src.Mode, src.WorkstationID, src.ConnectionID,
		string(rootsJSON), src.MaxDepth, string(exclJSON), src.SearchFilter,
		string(selJSON), boolToInt(src.Enabled), now.Format(time.RFC3339Nano), src.ID,
	)
	if err != nil {
		return domain.RepoSource{}, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return domain.RepoSource{}, ErrNotFound
	}
	return s.GetRepoSource(ctx, src.ID)
}

func (s *Store) MarkRepoSourceSynced(ctx context.Context, id, lastErr string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
		UPDATE repo_sources SET last_synced_at = ?, last_error = ?, updated_at = ? WHERE id = ?
	`, now, strings.TrimSpace(lastErr), now, strings.TrimSpace(id))
	return err
}

func (s *Store) DeleteRepoSource(ctx context.Context, id string) error {
	sid := strings.TrimSpace(id)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, _ = tx.ExecContext(ctx, `DELETE FROM workspace_repos WHERE source_id = ?`, sid)
	res, err := tx.ExecContext(ctx, `DELETE FROM repo_sources WHERE id = ?`, sid)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

func scanRepoSource(sc interface{ Scan(...any) error }) (domain.RepoSource, error) {
	var src domain.RepoSource
	var rootsJSON, exclJSON, selJSON, createdRaw, updatedRaw string
	var enabled int
	var lastSynced sql.NullString
	err := sc.Scan(
		&src.ID, &src.Name, &src.Mode, &src.WorkstationID, &src.WorkstationName,
		&src.ConnectionID, &src.ConnectionName, &src.ConnectionDriver,
		&rootsJSON, &src.MaxDepth, &exclJSON, &src.SearchFilter, &selJSON,
		&enabled, &lastSynced, &src.LastError, &createdRaw, &updatedRaw, &src.RepoCount,
	)
	if err != nil {
		return domain.RepoSource{}, err
	}
	src.Enabled = enabled != 0
	if err := json.Unmarshal([]byte(rootsJSON), &src.Roots); err != nil || src.Roots == nil {
		src.Roots = []string{}
	}
	if err := json.Unmarshal([]byte(exclJSON), &src.ExcludeNames); err != nil || len(src.ExcludeNames) == 0 {
		src.ExcludeNames = DefaultWorkspaceExcludes()
	}
	if err := json.Unmarshal([]byte(selJSON), &src.SelectedProjects); err != nil || src.SelectedProjects == nil {
		src.SelectedProjects = []string{}
	}
	if lastSynced.Valid && lastSynced.String != "" {
		t := parseTime(lastSynced.String)
		src.LastSyncedAt = &t
	}
	src.CreatedAt = parseTime(createdRaw)
	src.UpdatedAt = parseTime(updatedRaw)
	return src, nil
}

// --- Per-Workstation Workspace Scan Config ---

func DefaultWorkspaceExcludes() []string {
	return []string{".git", "node_modules", "vendor", ".venv", ".venv-desktop", ".idea", ".vscode", "dist", "build", "target", "__pycache__"}
}

func (s *Store) GetWorkstationWorkspaceConfig(ctx context.Context, workstationID string) (domain.WorkstationWorkspaceConfig, bool, error) {
	wsID := strings.TrimSpace(workstationID)
	var rootsJSON, excludeJSON, updatedRaw string
	var maxDepth int
	err := s.db.QueryRowContext(ctx, `
		SELECT roots_json, max_depth, exclude_json, updated_at
		FROM workstation_workspace_configs
		WHERE workstation_id = ?
	`, wsID).Scan(&rootsJSON, &maxDepth, &excludeJSON, &updatedRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.WorkstationWorkspaceConfig{
			WorkstationID: wsID,
			Roots:         []string{},
			MaxDepth:      5,
			ExcludeNames:  DefaultWorkspaceExcludes(),
		}, false, nil
	}
	if err != nil {
		return domain.WorkstationWorkspaceConfig{}, false, err
	}
	cfg := domain.WorkstationWorkspaceConfig{
		WorkstationID: wsID,
		MaxDepth:      maxDepth,
		UpdatedAt:     parseTime(updatedRaw),
	}
	if err := json.Unmarshal([]byte(rootsJSON), &cfg.Roots); err != nil || cfg.Roots == nil {
		cfg.Roots = []string{}
	}
	if err := json.Unmarshal([]byte(excludeJSON), &cfg.ExcludeNames); err != nil || len(cfg.ExcludeNames) == 0 {
		cfg.ExcludeNames = DefaultWorkspaceExcludes()
	}
	if cfg.MaxDepth <= 0 {
		cfg.MaxDepth = 5
	}
	return cfg, true, nil
}

func (s *Store) SaveWorkstationWorkspaceConfig(ctx context.Context, cfg domain.WorkstationWorkspaceConfig) (domain.WorkstationWorkspaceConfig, error) {
	wsID := strings.TrimSpace(cfg.WorkstationID)
	if wsID == "" {
		return domain.WorkstationWorkspaceConfig{}, fmt.Errorf("workstation_id is required")
	}
	if cfg.MaxDepth <= 0 {
		cfg.MaxDepth = 5
	}
	if cfg.MaxDepth > 10 {
		cfg.MaxDepth = 10
	}
	cleanRoots := make([]string, 0, len(cfg.Roots))
	seen := map[string]bool{}
	for _, r := range cfg.Roots {
		r = strings.TrimSpace(r)
		if r == "" || seen[r] {
			continue
		}
		seen[r] = true
		cleanRoots = append(cleanRoots, r)
	}
	excludes := cfg.ExcludeNames
	if len(excludes) == 0 {
		excludes = DefaultWorkspaceExcludes()
	}
	rootsJSON, _ := json.Marshal(cleanRoots)
	excludeJSON, _ := json.Marshal(excludes)
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO workstation_workspace_configs (workstation_id, roots_json, max_depth, exclude_json, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(workstation_id) DO UPDATE SET
			roots_json = excluded.roots_json,
			max_depth = excluded.max_depth,
			exclude_json = excluded.exclude_json,
			updated_at = excluded.updated_at
	`, wsID, string(rootsJSON), cfg.MaxDepth, string(excludeJSON), now.Format(time.RFC3339Nano))
	if err != nil {
		return domain.WorkstationWorkspaceConfig{}, err
	}
	cfg.WorkstationID = wsID
	cfg.Roots = cleanRoots
	cfg.ExcludeNames = excludes
	cfg.UpdatedAt = now
	return cfg, nil
}

// --- Branch Action Jobs ---

func (s *Store) CreateBranchActionJob(ctx context.Context, job domain.BranchActionJob) (domain.BranchActionJob, error) {
	now := time.Now().UTC()
	if job.CreatedAt.IsZero() {
		job.CreatedAt = now
	}
	if job.UpdatedAt.IsZero() {
		job.UpdatedAt = now
	}
	paramsJSON, _ := json.Marshal(job.Params)
	cmdsJSON, _ := json.Marshal(nonNilStrings(job.Commands))
	var fin any
	if job.FinishedAt != nil {
		fin = job.FinishedAt.UTC().Format(time.RFC3339Nano)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO branch_action_jobs (
			id, workstation_id, repo_path, repo_name, operation,
			params_json, commands_json, description, status, output, error_msg,
			expires_at, created_at, updated_at, finished_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		job.ID, job.WorkstationID, job.RepoPath, job.RepoName, job.Operation,
		string(paramsJSON), string(cmdsJSON), job.Description, job.Status, job.Output, job.ErrorMsg,
		job.ExpiresAt.UTC().Format(time.RFC3339Nano),
		job.CreatedAt.UTC().Format(time.RFC3339Nano),
		job.UpdatedAt.UTC().Format(time.RFC3339Nano),
		fin,
	)
	if err != nil {
		return domain.BranchActionJob{}, err
	}
	return job, nil
}

func (s *Store) GetBranchActionJob(ctx context.Context, id string) (domain.BranchActionJob, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT j.id, j.workstation_id, COALESCE(wn.name, j.workstation_id),
		       j.repo_path, j.repo_name, j.operation, j.params_json, j.commands_json,
		       j.description, j.status, j.output, j.error_msg,
		       j.expires_at, j.created_at, j.updated_at, j.finished_at
		FROM branch_action_jobs j
		LEFT JOIN workstation_nodes wn ON wn.id = j.workstation_id
		WHERE j.id = ?
	`, strings.TrimSpace(id))
	job, err := scanBranchActionJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.BranchActionJob{}, ErrNotFound
	}
	return job, err
}

func (s *Store) ListBranchActionJobs(ctx context.Context, workstationID string, limit int) ([]domain.BranchActionJob, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	var args []any
	q := `
		SELECT j.id, j.workstation_id, COALESCE(wn.name, j.workstation_id),
		       j.repo_path, j.repo_name, j.operation, j.params_json, j.commands_json,
		       j.description, j.status, j.output, j.error_msg,
		       j.expires_at, j.created_at, j.updated_at, j.finished_at
		FROM branch_action_jobs j
		LEFT JOIN workstation_nodes wn ON wn.id = j.workstation_id
		WHERE j.status != 'preview'
	`
	if ws := strings.TrimSpace(workstationID); ws != "" {
		q += " AND j.workstation_id = ?"
		args = append(args, ws)
	}
	q += " ORDER BY j.created_at DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []domain.BranchActionJob{}
	for rows.Next() {
		j, err := scanBranchActionJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *Store) UpdateBranchActionJob(ctx context.Context, id string, status, output, errMsg string, finished bool) (domain.BranchActionJob, error) {
	now := time.Now().UTC()
	var fin any
	if finished {
		fin = now.Format(time.RFC3339Nano)
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE branch_action_jobs
		SET status = ?, output = ?, error_msg = ?, updated_at = ?, finished_at = COALESCE(?, finished_at)
		WHERE id = ?
	`, status, output, errMsg, now.Format(time.RFC3339Nano), fin, strings.TrimSpace(id))
	if err != nil {
		return domain.BranchActionJob{}, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return domain.BranchActionJob{}, ErrNotFound
	}
	return s.GetBranchActionJob(ctx, id)
}

func (s *Store) CountPendingBranchJobs(ctx context.Context, workstationID string) (int, error) {
	var cnt int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM branch_action_jobs
		WHERE workstation_id = ? AND status = 'queued'
	`, strings.TrimSpace(workstationID)).Scan(&cnt)
	return cnt, err
}

// ClaimNextBranchActionJob atomically claims the oldest queued branch action job for a workstation.
func (s *Store) ClaimNextBranchActionJob(ctx context.Context, workstationID string) (*domain.BranchActionJob, error) {
	wsID := strings.TrimSpace(workstationID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var jobID string
	err = tx.QueryRowContext(ctx, `
		SELECT id FROM branch_action_jobs
		WHERE workstation_id = ? AND status = 'queued'
		ORDER BY created_at ASC
		LIMIT 1
	`, wsID).Scan(&jobID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = tx.ExecContext(ctx, `
		UPDATE branch_action_jobs SET status = 'running', updated_at = ? WHERE id = ? AND status = 'queued'
	`, now, jobID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	job, err := s.GetBranchActionJob(ctx, jobID)
	if err != nil {
		return nil, err
	}
	return &job, nil
}

func scanBranchActionJob(sc interface{ Scan(...any) error }) (domain.BranchActionJob, error) {
	var j domain.BranchActionJob
	var paramsJSON, cmdsJSON, expRaw, createdRaw, updatedRaw string
	var finRaw sql.NullString
	err := sc.Scan(
		&j.ID, &j.WorkstationID, &j.WorkstationName,
		&j.RepoPath, &j.RepoName, &j.Operation, &paramsJSON, &cmdsJSON,
		&j.Description, &j.Status, &j.Output, &j.ErrorMsg,
		&expRaw, &createdRaw, &updatedRaw, &finRaw,
	)
	if err != nil {
		return domain.BranchActionJob{}, err
	}
	_ = json.Unmarshal([]byte(paramsJSON), &j.Params)
	if err := json.Unmarshal([]byte(cmdsJSON), &j.Commands); err != nil || j.Commands == nil {
		j.Commands = []string{}
	}
	j.ExpiresAt = parseTime(expRaw)
	j.CreatedAt = parseTime(createdRaw)
	j.UpdatedAt = parseTime(updatedRaw)
	if finRaw.Valid && finRaw.String != "" {
		ft := parseTime(finRaw.String)
		j.FinishedAt = &ft
	}
	return j, nil
}

// --- Project-Level Manual Settings (e.g. Pinned Main Branch) ---

func (s *Store) ListProjectSettings(ctx context.Context) (map[string]domain.ProjectSetting, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT project_key, project_name, default_branch, updated_at
		FROM project_settings
		ORDER BY project_key ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]domain.ProjectSetting{}
	for rows.Next() {
		var ps domain.ProjectSetting
		var updatedRaw string
		if err := rows.Scan(&ps.ProjectKey, &ps.ProjectName, &ps.DefaultBranch, &updatedRaw); err != nil {
			return nil, err
		}
		ps.UpdatedAt = parseTime(updatedRaw)
		out[ps.ProjectKey] = ps
	}
	return out, rows.Err()
}

func (s *Store) UpsertProjectSetting(ctx context.Context, ps domain.ProjectSetting) (domain.ProjectSetting, error) {
	key := strings.ToLower(strings.TrimSpace(ps.ProjectKey))
	if key == "" {
		return domain.ProjectSetting{}, fmt.Errorf("project_key is required")
	}
	name := strings.TrimSpace(ps.ProjectName)
	if name == "" {
		name = key
	}
	branch := strings.TrimSpace(ps.DefaultBranch)
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO project_settings (project_key, project_name, default_branch, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(project_key) DO UPDATE SET
			project_name = excluded.project_name,
			default_branch = excluded.default_branch,
			updated_at = excluded.updated_at
	`, key, name, branch, now.Format(time.RFC3339Nano))
	if err != nil {
		return domain.ProjectSetting{}, err
	}
	return domain.ProjectSetting{
		ProjectKey:    key,
		ProjectName:   name,
		DefaultBranch: branch,
		UpdatedAt:     now,
	}, nil
}

func (s *Store) DeleteProjectSetting(ctx context.Context, projectKey string) error {
	key := strings.ToLower(strings.TrimSpace(projectKey))
	if key == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM project_settings WHERE project_key = ?`, key)
	return err
}
