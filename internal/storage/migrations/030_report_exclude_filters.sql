ALTER TABLE report_configs ADD COLUMN exclude_task_ids_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE report_configs ADD COLUMN exclude_tags_json TEXT NOT NULL DEFAULT '[]';
