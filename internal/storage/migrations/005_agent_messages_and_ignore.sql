-- 005_agent_messages_and_ignore.sql: Complete human-AI conversation messages
-- and per-thread ignore/mute tombstone so removed useless threads are not
-- re-imported on future lagrangian-agent syncs.

ALTER TABLE agent_threads ADD COLUMN ignored INTEGER NOT NULL DEFAULT 0;

CREATE INDEX IF NOT EXISTS idx_agent_threads_ignored ON agent_threads(ignored, updated_at DESC);

CREATE TABLE IF NOT EXISTS agent_messages (
    id TEXT PRIMARY KEY,
    thread_id TEXT NOT NULL REFERENCES agent_threads(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL,
    role TEXT NOT NULL, -- "user" | "assistant"
    content TEXT NOT NULL DEFAULT '',
    tool_summary TEXT NOT NULL DEFAULT '',
    occurred_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_agent_messages_thread_seq ON agent_messages(thread_id, seq ASC);
