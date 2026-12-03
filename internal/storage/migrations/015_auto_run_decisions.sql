-- Phase 4.5+: Human-in-the-loop workflow decision requests with quiet-window deferral & digest
CREATE TABLE IF NOT EXISTS auto_run_decisions (
    id TEXT PRIMARY KEY,
    short_code TEXT NOT NULL UNIQUE,
    run_id TEXT NOT NULL,
    task_id TEXT NOT NULL,
    stage_seq INTEGER NOT NULL DEFAULT 0,
    stage_name TEXT NOT NULL DEFAULT '',
    question TEXT NOT NULL,
    options_json TEXT NOT NULL DEFAULT '[]',
    context_snapshot TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'notified', -- 'deferred' | 'notified' | 'answered' | 'canceled'
    answer TEXT NOT NULL DEFAULT '',
    answered_by TEXT NOT NULL DEFAULT '',
    notified_at TEXT NOT NULL DEFAULT '',
    answered_at TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    FOREIGN KEY(run_id) REFERENCES auto_runs(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_auto_run_decisions_status ON auto_run_decisions(status, created_at);
CREATE INDEX IF NOT EXISTS idx_auto_run_decisions_run ON auto_run_decisions(run_id, created_at);
