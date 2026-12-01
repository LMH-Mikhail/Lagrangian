-- Workspace Git repository catalog, per-workstation scan configuration,
-- and preview/queued branch operation jobs.

CREATE TABLE IF NOT EXISTS workspace_repos (
    id TEXT PRIMARY KEY,
    workstation_id TEXT NOT NULL,
    name TEXT NOT NULL,
    rel_path TEXT NOT NULL DEFAULT '',
    repo_path TEXT NOT NULL,
    branch TEXT NOT NULL DEFAULT '',
    dirty INTEGER NOT NULL DEFAULT 0,
    staged INTEGER NOT NULL DEFAULT 0,
    modified INTEGER NOT NULL DEFAULT 0,
    untracked INTEGER NOT NULL DEFAULT 0,
    ahead INTEGER NOT NULL DEFAULT 0,
    behind INTEGER NOT NULL DEFAULT 0,
    last_commit_sha TEXT NOT NULL DEFAULT '',
    last_commit_date TEXT NOT NULL DEFAULT '',
    last_commit_subject TEXT NOT NULL DEFAULT '',
    remote_url TEXT NOT NULL DEFAULT '',
    local_branches_json TEXT NOT NULL DEFAULT '[]',
    remote_branches_json TEXT NOT NULL DEFAULT '[]',
    error_msg TEXT NOT NULL DEFAULT '',
    synced_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE(workstation_id, repo_path)
);

CREATE INDEX IF NOT EXISTS idx_workspace_repos_ws ON workspace_repos(workstation_id, name);
CREATE INDEX IF NOT EXISTS idx_workspace_repos_dirty ON workspace_repos(dirty, name);

CREATE TABLE IF NOT EXISTS workstation_workspace_configs (
    workstation_id TEXT PRIMARY KEY REFERENCES workstation_nodes(id) ON DELETE CASCADE,
    roots_json TEXT NOT NULL DEFAULT '[]',
    max_depth INTEGER NOT NULL DEFAULT 5,
    exclude_json TEXT NOT NULL DEFAULT '[]',
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS branch_action_jobs (
    id TEXT PRIMARY KEY,
    workstation_id TEXT NOT NULL,
    repo_path TEXT NOT NULL DEFAULT '',
    repo_name TEXT NOT NULL DEFAULT '',
    operation TEXT NOT NULL,
    params_json TEXT NOT NULL DEFAULT '{}',
    commands_json TEXT NOT NULL DEFAULT '[]',
    description TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'preview',
    output TEXT NOT NULL DEFAULT '',
    error_msg TEXT NOT NULL DEFAULT '',
    expires_at TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    finished_at TEXT
);

CREATE INDEX IF NOT EXISTS idx_branch_jobs_ws_status ON branch_action_jobs(workstation_id, status, created_at ASC);
CREATE INDEX IF NOT EXISTS idx_branch_jobs_created ON branch_action_jobs(created_at DESC);
