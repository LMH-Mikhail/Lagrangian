-- Two-phase confirmation queue for high-risk bot conversational actions (C1, C2, ...)
CREATE TABLE IF NOT EXISTS bot_pending_actions (
    id TEXT PRIMARY KEY,
    short_code TEXT NOT NULL,
    bot_id TEXT NOT NULL,
    sender_id TEXT NOT NULL,
    action_type TEXT NOT NULL,
    target_summary TEXT NOT NULL DEFAULT '',
    payload_json TEXT NOT NULL DEFAULT '{}',
    preview_md TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'pending', -- 'pending' | 'confirmed' | 'canceled' | 'expired'
    result_md TEXT NOT NULL DEFAULT '',
    expires_at TEXT NOT NULL,
    created_at TEXT NOT NULL,
    resolved_at TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_bot_pending_actions_session
    ON bot_pending_actions(bot_id, sender_id, status, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_bot_pending_actions_code
    ON bot_pending_actions(bot_id, sender_id, short_code);
