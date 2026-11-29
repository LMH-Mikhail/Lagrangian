-- 003_agents_sync.sql: Phase 3 Multi-Agent conversation sync & structured evidence schema.
-- Only thread indexes, redacted summaries, and structured evidence items are stored centrally;
-- raw conversation transcripts remain on the originating workstation.

CREATE TABLE IF NOT EXISTS agent_threads (
    id TEXT PRIMARY KEY,
    workstation_id TEXT NOT NULL REFERENCES workstation_nodes(id) ON DELETE CASCADE,
    source TEXT NOT NULL, -- "codex" | "antigravity"
    external_id TEXT NOT NULL,
    title TEXT NOT NULL DEFAULT '',
    workspace TEXT NOT NULL DEFAULT '',
    summary TEXT NOT NULL DEFAULT '',
    message_count INTEGER NOT NULL DEFAULT 0,
    redacted INTEGER NOT NULL DEFAULT 1,
    started_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    synced_at TEXT NOT NULL,
    UNIQUE(workstation_id, source, external_id)
);

CREATE INDEX IF NOT EXISTS idx_agent_threads_ws_updated ON agent_threads(workstation_id, updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_agent_threads_source_updated ON agent_threads(source, updated_at DESC);

CREATE TABLE IF NOT EXISTS evidence_items (
    id TEXT PRIMARY KEY,
    thread_id TEXT NOT NULL REFERENCES agent_threads(id) ON DELETE CASCADE,
    kind TEXT NOT NULL DEFAULT 'summary', -- "summary" | "decision" | "command" | "file_change" | "artifact"
    title TEXT NOT NULL DEFAULT '',
    snippet TEXT NOT NULL DEFAULT '',
    occurred_at TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_evidence_items_thread ON evidence_items(thread_id, occurred_at DESC);

CREATE TABLE IF NOT EXISTS task_agent_threads (
    id TEXT PRIMARY KEY,
    task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    thread_id TEXT NOT NULL REFERENCES agent_threads(id) ON DELETE CASCADE,
    created_at TEXT NOT NULL,
    UNIQUE(task_id, thread_id)
);

CREATE INDEX IF NOT EXISTS idx_task_agent_threads_task ON task_agent_threads(task_id);
CREATE INDEX IF NOT EXISTS idx_task_agent_threads_thread ON task_agent_threads(thread_id);
