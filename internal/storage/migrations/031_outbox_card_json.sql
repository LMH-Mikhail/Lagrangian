-- Add optional interactive button card payload to outbox_messages so channels supporting
-- interactive cards (such as wecom_aibot template_card) can render clickable buttons while
-- preserving content_md as universal fallback.
ALTER TABLE outbox_messages ADD COLUMN card_json TEXT NOT NULL DEFAULT '';
