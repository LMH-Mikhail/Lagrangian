-- Phase 4.5+: Step-level environment mutual exclusion locks across runs and batches
CREATE TABLE IF NOT EXISTS runner_env_locks (
    env_key TEXT PRIMARY KEY,
    holder_run_id TEXT NOT NULL,
    holder_stage TEXT NOT NULL DEFAULT '',
    acquired_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_runner_env_locks_holder ON runner_env_locks(holder_run_id);
