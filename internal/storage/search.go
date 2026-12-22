// search.go 实现全局命令面板的跨实体子串检索（任务、远端链接、工作区仓库、知识库文档、Agent 会话与执行记录）。
// 查询统一走 SQLite WAL 只读连接池，避免交互式输入阻塞写事务。
package storage

import (
	"context"
	"strings"
)

// GlobalSearchHit 表示全局搜索返回的标准化单条命中结果。
type GlobalSearchHit struct {
	Kind      string `json:"kind"` // "task" | "remote_link" | "repo" | "knowledge_doc" | "agent_thread" | "auto_run" | "external_run"
	ID        string `json:"id"`
	Title     string `json:"title"`
	Subtitle  string `json:"subtitle,omitempty"`
	Badge     string `json:"badge,omitempty"`
	TaskID    string `json:"task_id,omitempty"`
	KBID      string `json:"kb_id,omitempty"`
	WSID      string `json:"workstation_id,omitempty"`
	RepoName  string `json:"repo_name,omitempty"`
	RelPath   string `json:"rel_path,omitempty"`
	WebURL    string `json:"web_url,omitempty"`
}

// GlobalSearchResult 按业务实体分组返回全局搜索命中结果。
type GlobalSearchResult struct {
	Query         string            `json:"query"`
	Tasks         []GlobalSearchHit `json:"tasks"`
	RemoteLinks   []GlobalSearchHit `json:"remote_links"`
	Repos         []GlobalSearchHit `json:"repos"`
	KnowledgeDocs []GlobalSearchHit `json:"knowledge_docs"`
	AgentThreads  []GlobalSearchHit `json:"agent_threads"`
	Runs          []GlobalSearchHit `json:"runs"`
}

// GlobalSearch 在 SQLite WAL 只读连接池上执行跨实体子串检索。
//
// 设计说明：
//   - 采用 LOWER(...) LIKE 子串匹配而非 FTS5，确保中英文、CJK 短词、工单号片段及路径片段均能直接命中；
//   - limitPerGroup 限制每组返回条数（默认 6、上限 20），保证输入联想响应延迟可控；
//   - 各分组独立容错，单表查询异常不会阻断其余分组结果返回；Runs 分组优先展示 AutoRun，剩余配额由 ExternalRun 补足。
func (s *Store) GlobalSearch(ctx context.Context, query string, limitPerGroup int) (GlobalSearchResult, error) {
	q := strings.TrimSpace(query)
	out := GlobalSearchResult{
		Query:         q,
		Tasks:         []GlobalSearchHit{},
		RemoteLinks:   []GlobalSearchHit{},
		Repos:         []GlobalSearchHit{},
		KnowledgeDocs: []GlobalSearchHit{},
		AgentThreads:  []GlobalSearchHit{},
		Runs:          []GlobalSearchHit{},
	}
	if q == "" {
		return out, nil
	}
	if limitPerGroup <= 0 || limitPerGroup > 20 {
		limitPerGroup = 6
	}
	like := "%" + strings.ToLower(q) + "%"
	rdb := s.reader()

	// 1. Tasks
	if rows, err := rdb.QueryContext(ctx, `
		SELECT id, title, status, COALESCE(next_action, ''), archived
		FROM tasks
		WHERE LOWER(title) LIKE ? OR LOWER(description) LIKE ? OR LOWER(next_action) LIKE ?
		   OR LOWER(blocker) LIKE ? OR LOWER(tags_json) LIKE ? OR LOWER(id) LIKE ?
		ORDER BY archived ASC, updated_at DESC
		LIMIT ?
	`, like, like, like, like, like, like, limitPerGroup); err == nil {
		for rows.Next() {
			var id, title, status, nextAct string
			var archived int
			if err := rows.Scan(&id, &title, &status, &nextAct, &archived); err == nil {
				badge := status
				if archived != 0 {
					badge = "archived"
				}
				out.Tasks = append(out.Tasks, GlobalSearchHit{
					Kind:     "task",
					ID:       id,
					TaskID:   id,
					Title:    title,
					Subtitle: nextAct,
					Badge:    badge,
				})
			}
		}
		_ = rows.Close()
	}

	// 2. Remote Links (Jira issues, GitLab MRs, Wiki pages)
	if rows, err := rdb.QueryContext(ctx, `
		SELECT rl.id, rl.task_id, rl.remote_kind, rl.remote_key, rl.title, rl.remote_state, rl.web_url, COALESCE(t.title, '')
		FROM remote_links rl
		LEFT JOIN tasks t ON t.id = rl.task_id
		WHERE LOWER(rl.remote_key) LIKE ? OR LOWER(rl.title) LIKE ? OR LOWER(rl.web_url) LIKE ?
		ORDER BY rl.synced_at DESC
		LIMIT ?
	`, like, like, like, limitPerGroup); err == nil {
		for rows.Next() {
			var id, taskID, kind, key, title, state, webURL, taskTitle string
			if err := rows.Scan(&id, &taskID, &kind, &key, &title, &state, &webURL, &taskTitle); err == nil {
				display := key
				if title != "" {
					display = key + " · " + title
				}
				sub := taskTitle
				if sub != "" {
					sub = "所属任务：" + sub
				}
				out.RemoteLinks = append(out.RemoteLinks, GlobalSearchHit{
					Kind:     "remote_link",
					ID:       id,
					TaskID:   taskID,
					Title:    display,
					Subtitle: sub,
					Badge:    state,
					WebURL:   webURL,
				})
			}
		}
		_ = rows.Close()
	}

	// 3. Workspace Repos
	if rows, err := rdb.QueryContext(ctx, `
		SELECT id, name, branch, repo_path, source_mode, workstation_id
		FROM workspace_repos
		WHERE LOWER(name) LIKE ? OR LOWER(branch) LIKE ? OR LOWER(repo_path) LIKE ?
		ORDER BY updated_at DESC
		LIMIT ?
	`, like, like, like, limitPerGroup); err == nil {
		for rows.Next() {
			var id, name, branch, repoPath, mode, wsID string
			if err := rows.Scan(&id, &name, &branch, &repoPath, &mode, &wsID); err == nil {
				out.Repos = append(out.Repos, GlobalSearchHit{
					Kind:     "repo",
					ID:       id,
					RepoName: name,
					WSID:     wsID,
					Title:    name,
					Subtitle: repoPath,
					Badge:    branch,
				})
			}
		}
		_ = rows.Close()
	}

	// 4. Knowledge Docs
	if rows, err := rdb.QueryContext(ctx, `
		SELECT d.id, d.kb_id, d.rel_path, d.title, COALESCE(kb.name, '')
		FROM knowledge_docs d
		LEFT JOIN knowledge_bases kb ON kb.id = d.kb_id
		WHERE LOWER(d.title) LIKE ? OR LOWER(d.rel_path) LIKE ? OR LOWER(d.content) LIKE ?
		ORDER BY d.updated_at DESC
		LIMIT ?
	`, like, like, like, limitPerGroup); err == nil {
		for rows.Next() {
			var id, kbID, relPath, title, kbName string
			if err := rows.Scan(&id, &kbID, &relPath, &title, &kbName); err == nil {
				display := title
				if display == "" {
					display = relPath
				}
				out.KnowledgeDocs = append(out.KnowledgeDocs, GlobalSearchHit{
					Kind:     "knowledge_doc",
					ID:       id,
					KBID:     kbID,
					RelPath:  relPath,
					Title:    display,
					Subtitle: relPath,
					Badge:    kbName,
				})
			}
		}
		_ = rows.Close()
	}

	// 5. Agent Threads
	if rows, err := rdb.QueryContext(ctx, `
		SELECT id, workstation_id, source, title, workspace
		FROM agent_threads
		WHERE ignored = 0 AND (LOWER(title) LIKE ? OR LOWER(summary) LIKE ? OR LOWER(workspace) LIKE ?)
		ORDER BY updated_at DESC
		LIMIT ?
	`, like, like, like, limitPerGroup); err == nil {
		for rows.Next() {
			var id, wsID, src, title, workspace string
			if err := rows.Scan(&id, &wsID, &src, &title, &workspace); err == nil {
				out.AgentThreads = append(out.AgentThreads, GlobalSearchHit{
					Kind:     "agent_thread",
					ID:       id,
					WSID:     wsID,
					Title:    title,
					Subtitle: workspace,
					Badge:    src,
				})
			}
		}
		_ = rows.Close()
	}

	// 6. Auto Runs + External Runs
	if rows, err := rdb.QueryContext(ctx, `
		SELECT ar.id, ar.task_id, ar.template_id, ar.status, COALESCE(t.title, ''), ar.work_branch
		FROM auto_runs ar
		LEFT JOIN tasks t ON t.id = ar.task_id
		WHERE LOWER(ar.id) LIKE ? OR LOWER(ar.template_id) LIKE ? OR LOWER(ar.work_branch) LIKE ? OR LOWER(COALESCE(t.title, '')) LIKE ?
		ORDER BY ar.created_at DESC
		LIMIT ?
	`, like, like, like, like, limitPerGroup); err == nil {
		for rows.Next() {
			var id, taskID, tplID, status, taskTitle, br string
			if err := rows.Scan(&id, &taskID, &tplID, &status, &taskTitle, &br); err == nil {
				sub := taskTitle
				if br != "" {
					sub = sub + " · " + br
				}
				out.Runs = append(out.Runs, GlobalSearchHit{
					Kind:     "auto_run",
					ID:       id,
					TaskID:   taskID,
					Title:    id + " (" + tplID + ")",
					Subtitle: sub,
					Badge:    status,
				})
			}
		}
		_ = rows.Close()
	}
	if len(out.Runs) < limitPerGroup {
		rem := limitPerGroup - len(out.Runs)
		if rows, err := rdb.QueryContext(ctx, `
			SELECT id, task_id, external_key, title, run_status, provider, web_url
			FROM external_runs
			WHERE LOWER(external_key) LIKE ? OR LOWER(title) LIKE ? OR LOWER(result_summary) LIKE ?
			ORDER BY synced_at DESC
			LIMIT ?
		`, like, like, like, rem); err == nil {
			for rows.Next() {
				var id, taskID, key, title, status, provider, webURL string
				if err := rows.Scan(&id, &taskID, &key, &title, &status, &provider, &webURL); err == nil {
					display := title
					if key != "" {
						display = "[" + key + "] " + title
					}
					out.Runs = append(out.Runs, GlobalSearchHit{
						Kind:     "external_run",
						ID:       id,
						TaskID:   taskID,
						Title:    display,
						Subtitle: provider,
						Badge:    status,
						WebURL:   webURL,
					})
				}
			}
			_ = rows.Close()
		}
	}

	return out, nil
}
