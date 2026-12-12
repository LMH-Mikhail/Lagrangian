ALTER TABLE remote_links ADD COLUMN state_changed_at TEXT NOT NULL DEFAULT '';
UPDATE remote_links SET state_changed_at = created_at WHERE state_changed_at = '';
