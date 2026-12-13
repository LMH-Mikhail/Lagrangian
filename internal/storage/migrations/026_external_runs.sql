CREATE TABLE IF NOT EXISTS external_runs (
    id                TEXT PRIMARY KEY,
    connection_id     TEXT NOT NULL,
    provider          TEXT NOT NULL,
    workspace_name    TEXT NOT NULL DEFAULT '',
    external_issue_id TEXT NOT NULL DEFAULT '',
    external_key      TEXT NOT NULL DEFAULT '',
    external_run_id   TEXT NOT NULL,
    parent_key        TEXT NOT NULL DEFAULT '',
    project_name      TEXT NOT NULL DEFAULT '',
    agent_name        TEXT NOT NULL DEFAULT '',
    title             TEXT NOT NULL DEFAULT '',
    issue_status      TEXT NOT NULL DEFAULT '',
    run_status        TEXT NOT NULL DEFAULT 'queued',
    started_at        TEXT NOT NULL DEFAULT '',
    completed_at      TEXT NOT NULL DEFAULT '',
    duration_sec      INTEGER NOT NULL DEFAULT 0,
    result_summary    TEXT NOT NULL DEFAULT '',
    error_message     TEXT NOT NULL DEFAULT '',
    web_url           TEXT NOT NULL DEFAULT '',
    task_id           TEXT NOT NULL DEFAULT '',
    link_source       TEXT NOT NULL DEFAULT '',
    synced_at         TEXT NOT NULL,
    created_at        TEXT NOT NULL,
    updated_at        TEXT NOT NULL,
    UNIQUE(connection_id, external_run_id)
);

CREATE INDEX IF NOT EXISTS idx_external_runs_task_id ON external_runs(task_id);
CREATE INDEX IF NOT EXISTS idx_external_runs_started_at ON external_runs(started_at DESC);
CREATE INDEX IF NOT EXISTS idx_external_runs_connection ON external_runs(connection_id, synced_at DESC);
CREATE INDEX IF NOT EXISTS idx_external_runs_key ON external_runs(external_key);
