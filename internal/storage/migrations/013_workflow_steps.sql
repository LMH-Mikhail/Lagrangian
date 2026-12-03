-- Phase 4.5+: Composable custom workflow steps (free-form step flowchart per template)
ALTER TABLE workflow_templates ADD COLUMN steps_json TEXT NOT NULL DEFAULT '[]';
