-- Project-level manual overrides (e.g. manually pinned default/main branch)
-- Keyed by canonical lowercase project name so settings persist across repository resyncs
-- and apply uniformly across workstation, server_local, remote_host, and task repo_bindings.

CREATE TABLE IF NOT EXISTS project_settings (
    project_key TEXT PRIMARY KEY,
    project_name TEXT NOT NULL DEFAULT '',
    default_branch TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL
);
