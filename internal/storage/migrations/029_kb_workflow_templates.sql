-- Migration 029: Knowledge-Base-backed verified workflow templates & structured contract spec

ALTER TABLE workflow_templates ADD COLUMN source_kind TEXT NOT NULL DEFAULT 'manual';
ALTER TABLE workflow_templates ADD COLUMN source_kb_id TEXT NOT NULL DEFAULT '';
ALTER TABLE workflow_templates ADD COLUMN source_rel_path TEXT NOT NULL DEFAULT '';
ALTER TABLE workflow_templates ADD COLUMN source_commit_sha TEXT NOT NULL DEFAULT '';
ALTER TABLE workflow_templates ADD COLUMN readonly INTEGER NOT NULL DEFAULT 0;
ALTER TABLE workflow_templates ADD COLUMN verification_status TEXT NOT NULL DEFAULT 'verified';
ALTER TABLE workflow_templates ADD COLUMN verified_at TEXT NOT NULL DEFAULT '';
ALTER TABLE workflow_templates ADD COLUMN template_version TEXT NOT NULL DEFAULT '';
ALTER TABLE workflow_templates ADD COLUMN contract_spec_json TEXT NOT NULL DEFAULT '{}';

UPDATE workflow_templates SET source_kind = 'builtin' WHERE builtin = 1 AND source_kind = 'manual';

CREATE INDEX IF NOT EXISTS idx_workflow_templates_source_kb ON workflow_templates(source_kind, source_kb_id, source_rel_path);
