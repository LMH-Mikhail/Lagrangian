-- Phase 4: Unified Multi-LLM Router, Configurable Report Engine, Multi-Bot WeCom & Outbox

CREATE TABLE IF NOT EXISTS llm_profiles (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    driver TEXT NOT NULL, -- 'openai_compat' | 'ollama' | 'cli_command'
    base_url TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    secret_ref TEXT NOT NULL DEFAULT '',
    command_template TEXT NOT NULL DEFAULT '',
    timeout_sec INTEGER NOT NULL DEFAULT 60,
    temperature REAL NOT NULL DEFAULT 0.2,
    max_tokens INTEGER NOT NULL DEFAULT 2048,
    supports_tools INTEGER NOT NULL DEFAULT 0,
    enabled INTEGER NOT NULL DEFAULT 1,
    options_json TEXT NOT NULL DEFAULT '{}',
    last_error TEXT NOT NULL DEFAULT '',
    last_tested_at TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS llm_routes (
    scenario TEXT PRIMARY KEY, -- 'report' | 'bot' | 'digest' | 'knowledge_qa'
    profile_id TEXT NOT NULL DEFAULT '',
    fallback_profile_id TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS report_configs (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    period_type TEXT NOT NULL DEFAULT 'daily', -- 'daily' | 'weekly' | 'custom'
    sources_json TEXT NOT NULL DEFAULT '["tasks","commits","remote_links","agent_threads"]',
    template TEXT NOT NULL DEFAULT '',
    llm_profile_id TEXT NOT NULL DEFAULT '',
    verify_facts INTEGER NOT NULL DEFAULT 1,
    cron_expr TEXT NOT NULL DEFAULT '',
    bot_role TEXT NOT NULL DEFAULT '',
    enabled INTEGER NOT NULL DEFAULT 1,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS report_snapshots (
    id TEXT PRIMARY KEY,
    config_id TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL,
    period_start TEXT NOT NULL,
    period_end TEXT NOT NULL,
    sources_json TEXT NOT NULL DEFAULT '[]',
    evidence_json TEXT NOT NULL DEFAULT '{}',
    rendered_md TEXT NOT NULL,
    llm_profile_id TEXT NOT NULL DEFAULT '',
    llm_model TEXT NOT NULL DEFAULT '',
    fact_check_json TEXT NOT NULL DEFAULT '{}',
    status TEXT NOT NULL DEFAULT 'completed',
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_report_snapshots_created ON report_snapshots(created_at DESC);

CREATE TABLE IF NOT EXISTS bot_instances (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    driver TEXT NOT NULL, -- 'wecom_aibot' | 'wecom_webhook' | 'wecom_app' | 'generic_webhook'
    secret_ref TEXT NOT NULL DEFAULT '',
    roles_json TEXT NOT NULL DEFAULT '[]',
    options_json TEXT NOT NULL DEFAULT '{}',
    enabled INTEGER NOT NULL DEFAULT 1,
    status TEXT NOT NULL DEFAULT 'idle', -- 'online' | 'idle' | 'degraded' | 'disabled'
    last_heartbeat_at TEXT NOT NULL DEFAULT '',
    last_error TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS bot_routes (
    id TEXT PRIMARY KEY,
    bot_id TEXT NOT NULL DEFAULT '',
    name TEXT NOT NULL,
    role TEXT NOT NULL DEFAULT '',
    event_kind TEXT NOT NULL, -- 'inspection' | 'nightly_digest' | 'report' | 'task_alert' | 'inbound_command'
    cron_expr TEXT NOT NULL DEFAULT '',
    filter_json TEXT NOT NULL DEFAULT '{}',
    enabled INTEGER NOT NULL DEFAULT 1,
    last_run_at TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_bot_routes_bot ON bot_routes(bot_id);

CREATE TABLE IF NOT EXISTS outbox_messages (
    id TEXT PRIMARY KEY,
    bot_id TEXT NOT NULL,
    role TEXT NOT NULL DEFAULT '',
    target TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    content_md TEXT NOT NULL,
    dedupe_key TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'pending', -- 'pending' | 'sent' | 'failed' | 'dead'
    attempts INTEGER NOT NULL DEFAULT 0,
    max_attempts INTEGER NOT NULL DEFAULT 5,
    next_retry_at TEXT NOT NULL DEFAULT '',
    last_error TEXT NOT NULL DEFAULT '',
    sent_at TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    FOREIGN KEY(bot_id) REFERENCES bot_instances(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_outbox_status_retry ON outbox_messages(status, next_retry_at);
CREATE UNIQUE INDEX IF NOT EXISTS idx_outbox_dedupe_nonempty ON outbox_messages(dedupe_key) WHERE dedupe_key <> '';
