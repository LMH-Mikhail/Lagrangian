ALTER TABLE agent_runners ADD COLUMN fallback_runner_ids_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE agent_runners ADD COLUMN inactivity_timeout_sec INTEGER NOT NULL DEFAULT 600;

ALTER TABLE auto_runs ADD COLUMN attempt_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE auto_runs ADD COLUMN max_attempts INTEGER NOT NULL DEFAULT 2;
ALTER TABLE auto_runs ADD COLUMN failure_category TEXT NOT NULL DEFAULT '';
ALTER TABLE auto_runs ADD COLUMN active_runner_id TEXT NOT NULL DEFAULT '';
ALTER TABLE auto_runs ADD COLUMN cli_session_id TEXT NOT NULL DEFAULT '';
ALTER TABLE auto_runs ADD COLUMN last_heartbeat_at TEXT NOT NULL DEFAULT '';
ALTER TABLE auto_runs ADD COLUMN depends_on_run_id TEXT NOT NULL DEFAULT '';
ALTER TABLE auto_runs ADD COLUMN trigger_on TEXT NOT NULL DEFAULT 'succeeded';
ALTER TABLE auto_runs ADD COLUMN schedule_id TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS auto_run_events (
    id         TEXT PRIMARY KEY,
    run_id     TEXT NOT NULL,
    stage      TEXT NOT NULL DEFAULT '',
    seq        INTEGER NOT NULL DEFAULT 0,
    kind       TEXT NOT NULL,
    title      TEXT NOT NULL DEFAULT '',
    body       TEXT NOT NULL DEFAULT '',
    meta_json  TEXT NOT NULL DEFAULT '{}',
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_auto_run_events_run_seq ON auto_run_events(run_id, seq ASC, created_at ASC);

CREATE TABLE IF NOT EXISTS auto_run_steers (
    id         TEXT PRIMARY KEY,
    run_id     TEXT NOT NULL,
    message    TEXT NOT NULL,
    status     TEXT NOT NULL DEFAULT 'pending',
    applied_at TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_auto_run_steers_run_status ON auto_run_steers(run_id, status, created_at ASC);

CREATE TABLE IF NOT EXISTS auto_run_schedules (
    id                TEXT PRIMARY KEY,
    name              TEXT NOT NULL,
    cron_expr         TEXT NOT NULL,
    task_id           TEXT NOT NULL DEFAULT '',
    template_id       TEXT NOT NULL DEFAULT '',
    runner_id         TEXT NOT NULL DEFAULT '',
    execution_mode    TEXT NOT NULL DEFAULT 'local_runner',
    workstation_id    TEXT NOT NULL DEFAULT '',
    delivery_policy   TEXT NOT NULL DEFAULT 'local_branch_only',
    contract_json     TEXT NOT NULL DEFAULT '{}',
    overlap_policy    TEXT NOT NULL DEFAULT 'skip_if_running',
    enabled           INTEGER NOT NULL DEFAULT 1,
    last_run_id       TEXT NOT NULL DEFAULT '',
    last_run_status   TEXT NOT NULL DEFAULT '',
    last_triggered_at TEXT NOT NULL DEFAULT '',
    created_at        TEXT NOT NULL,
    updated_at        TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_auto_runs_depends_on ON auto_runs(depends_on_run_id);
CREATE INDEX IF NOT EXISTS idx_auto_runs_schedule_id ON auto_runs(schedule_id, created_at DESC);
