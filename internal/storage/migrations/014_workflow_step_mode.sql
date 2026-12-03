-- Phase 4.5+: Execution mode for custom composable workflow steps ("per_step" | "single_session")
ALTER TABLE workflow_templates ADD COLUMN step_execution_mode TEXT NOT NULL DEFAULT 'per_step';
