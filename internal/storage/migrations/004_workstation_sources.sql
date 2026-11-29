-- 004_workstation_sources.sql: Per-workstation AgentSource configuration & node mode.
-- Each WorkstationNode owns its own AgentSource list (codex / antigravity),
-- allowing server-authoritative configuration for both local_direct and remote_push nodes.

ALTER TABLE workstation_nodes ADD COLUMN mode TEXT NOT NULL DEFAULT 'remote_push';

UPDATE workstation_nodes
SET mode = 'local_direct'
WHERE agent_version = 'local-direct' OR id LIKE 'local:%';

CREATE TABLE IF NOT EXISTS workstation_agent_sources (
    id TEXT PRIMARY KEY,
    workstation_id TEXT NOT NULL REFERENCES workstation_nodes(id) ON DELETE CASCADE,
    driver TEXT NOT NULL, -- "codex" | "antigravity"
    name TEXT NOT NULL,
    base_dir TEXT NOT NULL DEFAULT '',
    enabled INTEGER NOT NULL DEFAULT 1,
    redact_secrets INTEGER NOT NULL DEFAULT 1,
    max_threads INTEGER NOT NULL DEFAULT 60,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_ws_agent_sources_ws ON workstation_agent_sources(workstation_id, driver);
