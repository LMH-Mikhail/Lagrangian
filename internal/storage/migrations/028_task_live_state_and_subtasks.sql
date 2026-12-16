-- Task live snapshot state, structured subtasks, and agent thread triage tracking

CREATE TABLE IF NOT EXISTS task_subtasks (
    id TEXT PRIMARY KEY,
    task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    dedup_key TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL,
    category TEXT NOT NULL DEFAULT 'general',
    status TEXT NOT NULL DEFAULT 'todo',
    detail TEXT NOT NULL DEFAULT '',
    source TEXT NOT NULL DEFAULT 'manual',
    source_ref TEXT NOT NULL DEFAULT '{}',
    manual_locked INTEGER NOT NULL DEFAULT 0,
    deleted INTEGER NOT NULL DEFAULT 0,
    sort_order INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    completed_at TEXT
);

CREATE INDEX IF NOT EXISTS idx_task_subtasks_task_order
    ON task_subtasks(task_id, deleted, sort_order, updated_at DESC);

CREATE UNIQUE INDEX IF NOT EXISTS idx_task_subtasks_task_dedup
    ON task_subtasks(task_id, dedup_key)
    WHERE dedup_key != '';

ALTER TABLE tasks ADD COLUMN live_snapshot_json TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN live_snapshot_fingerprint TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN live_snapshot_updated_at TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN auto_managed INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tasks ADD COLUMN status_locked_at TEXT NOT NULL DEFAULT '';

ALTER TABLE agent_threads ADD COLUMN triage_state TEXT NOT NULL DEFAULT 'pending';
ALTER TABLE agent_threads ADD COLUMN triage_fingerprint TEXT NOT NULL DEFAULT '';
ALTER TABLE agent_threads ADD COLUMN triage_locked INTEGER NOT NULL DEFAULT 0;

CREATE INDEX IF NOT EXISTS idx_agent_threads_triage
    ON agent_threads(ignored, triage_locked, triage_state, updated_at DESC);
