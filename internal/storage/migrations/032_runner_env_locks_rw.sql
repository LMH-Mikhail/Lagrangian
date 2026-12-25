-- Upgrade runner_env_locks to support shared (read) and exclusive (write) environment locks
CREATE TABLE IF NOT EXISTS runner_env_locks_v2 (
    env_key TEXT NOT NULL,
    holder_run_id TEXT NOT NULL,
    lock_mode TEXT NOT NULL DEFAULT 'exclusive',
    holder_stage TEXT NOT NULL DEFAULT '',
    acquired_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (env_key, holder_run_id)
);

INSERT OR IGNORE INTO runner_env_locks_v2 (env_key, holder_run_id, lock_mode, holder_stage, acquired_at, updated_at)
SELECT env_key, holder_run_id, 'exclusive', holder_stage, acquired_at, updated_at
FROM runner_env_locks;

DROP TABLE runner_env_locks;
ALTER TABLE runner_env_locks_v2 RENAME TO runner_env_locks;

CREATE INDEX IF NOT EXISTS idx_runner_env_locks_holder ON runner_env_locks(holder_run_id);
CREATE INDEX IF NOT EXISTS idx_runner_env_locks_key ON runner_env_locks(env_key);
