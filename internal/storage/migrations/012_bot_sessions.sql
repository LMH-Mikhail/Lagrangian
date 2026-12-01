-- Multi-turn conversation memory for bot channels (scoped per bot + sender)
CREATE TABLE IF NOT EXISTS bot_chat_messages (
    id TEXT PRIMARY KEY,
    bot_id TEXT NOT NULL,
    sender_id TEXT NOT NULL,
    role TEXT NOT NULL,
    content TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_bot_chat_messages_session
    ON bot_chat_messages(bot_id, sender_id, created_at DESC);
