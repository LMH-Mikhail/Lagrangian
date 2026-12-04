-- 018_task_auto_scope.sql
-- Adds optional per-task auto-linking & Jira triage scope configuration.

ALTER TABLE tasks ADD COLUMN auto_scope_json TEXT NOT NULL DEFAULT '{}';
