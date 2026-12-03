-- Directed workflow edges supporting conditional branching, parallel fan-out/join, and multi-step loops
ALTER TABLE workflow_templates ADD COLUMN edges_json TEXT NOT NULL DEFAULT '[]';
