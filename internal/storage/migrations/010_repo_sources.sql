-- Three-mode repository sources (workstation / server_local / remote_host)
-- and source metadata columns on workspace_repos.

CREATE TABLE IF NOT EXISTS repo_sources (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    mode TEXT NOT NULL, -- "workstation" | "server_local" | "remote_host"
    workstation_id TEXT NOT NULL DEFAULT '',
    connection_id TEXT NOT NULL DEFAULT '',
    roots_json TEXT NOT NULL DEFAULT '[]',
    max_depth INTEGER NOT NULL DEFAULT 5,
    exclude_json TEXT NOT NULL DEFAULT '[]',
    search_filter TEXT NOT NULL DEFAULT '',
    selected_projects_json TEXT NOT NULL DEFAULT '[]',
    enabled INTEGER NOT NULL DEFAULT 1,
    last_synced_at TEXT,
    last_error TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_repo_sources_mode ON repo_sources(mode, enabled);

ALTER TABLE workspace_repos ADD COLUMN source_mode TEXT NOT NULL DEFAULT 'workstation';
ALTER TABLE workspace_repos ADD COLUMN source_id TEXT NOT NULL DEFAULT '';
ALTER TABLE workspace_repos ADD COLUMN connection_id TEXT NOT NULL DEFAULT '';
ALTER TABLE workspace_repos ADD COLUMN web_url TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_workspace_repos_source ON workspace_repos(source_id, source_mode);
