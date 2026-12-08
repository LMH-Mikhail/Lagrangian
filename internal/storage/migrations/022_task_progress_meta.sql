ALTER TABLE task_progress ADD COLUMN dedup_key TEXT NOT NULL DEFAULT '';
ALTER TABLE task_progress ADD COLUMN evidence_fingerprint TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_task_progress_dedup
    ON task_progress(task_id, dedup_key);
