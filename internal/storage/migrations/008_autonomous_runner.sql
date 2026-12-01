-- Phase 4.5: 7x24 Autonomous Task Runner, Customizable Workflow Templates & Hidden Auto-Pickup Rules

CREATE TABLE IF NOT EXISTS workflow_templates (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    builtin INTEGER NOT NULL DEFAULT 0,
    workspace_mode TEXT NOT NULL DEFAULT 'worktree', -- 'readonly' | 'worktree'
    stages_json TEXT NOT NULL DEFAULT '[]',
    prompt_template TEXT NOT NULL DEFAULT '',
    allowed_paths_json TEXT NOT NULL DEFAULT '[]',
    forbidden_paths_json TEXT NOT NULL DEFAULT '[]',
    max_diff_files INTEGER NOT NULL DEFAULT 25,
    max_diff_lines INTEGER NOT NULL DEFAULT 1200,
    verify_commands_json TEXT NOT NULL DEFAULT '[]',
    reproduce_command TEXT NOT NULL DEFAULT '',
    max_fix_rounds INTEGER NOT NULL DEFAULT 2,
    timeout_sec INTEGER NOT NULL DEFAULT 1800,
    delivery_policy TEXT NOT NULL DEFAULT 'local_branch_only', -- 'local_branch_only' | 'auto_push_branch' | 'auto_create_draft_mr'
    review_llm_profile_id TEXT NOT NULL DEFAULT '',
    enabled INTEGER NOT NULL DEFAULT 1,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS agent_runners (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    driver TEXT NOT NULL DEFAULT 'generic_cli', -- 'codex_cli' | 'claude_code' | 'generic_cli'
    execution_mode TEXT NOT NULL DEFAULT 'local_runner', -- 'local_runner' | 'remote_worker'
    workstation_id TEXT NOT NULL DEFAULT '',
    command_template TEXT NOT NULL DEFAULT '',
    timeout_sec INTEGER NOT NULL DEFAULT 1800,
    max_concurrent INTEGER NOT NULL DEFAULT 1,
    enabled INTEGER NOT NULL DEFAULT 1,
    last_error TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS auto_runs (
    id TEXT PRIMARY KEY,
    task_id TEXT NOT NULL,
    template_id TEXT NOT NULL,
    runner_id TEXT NOT NULL DEFAULT '',
    execution_mode TEXT NOT NULL DEFAULT 'local_runner', -- 'local_runner' | 'remote_worker'
    workstation_id TEXT NOT NULL DEFAULT '',
    repo_path TEXT NOT NULL DEFAULT '',
    base_branch TEXT NOT NULL DEFAULT '',
    work_branch TEXT NOT NULL DEFAULT '',
    worktree_path TEXT NOT NULL DEFAULT '',
    worktree_cleaned INTEGER NOT NULL DEFAULT 0,
    schedule_mode TEXT NOT NULL DEFAULT 'immediate', -- 'immediate' | 'window' | 'scheduled'
    schedule_window TEXT NOT NULL DEFAULT '',
    scheduled_at TEXT NOT NULL DEFAULT '',
    delivery_policy TEXT NOT NULL DEFAULT 'local_branch_only',
    contract_json TEXT NOT NULL DEFAULT '{}',
    status TEXT NOT NULL DEFAULT 'queued', -- 'queued' | 'claimed' | 'running' | 'succeeded' | 'needs_review' | 'failed' | 'canceled'
    current_stage TEXT NOT NULL DEFAULT '',
    fix_rounds_used INTEGER NOT NULL DEFAULT 0,
    commit_sha TEXT NOT NULL DEFAULT '',
    diff_summary TEXT NOT NULL DEFAULT '',
    diff_files INTEGER NOT NULL DEFAULT 0,
    diff_lines INTEGER NOT NULL DEFAULT 0,
    output_md TEXT NOT NULL DEFAULT '',
    review_md TEXT NOT NULL DEFAULT '',
    review_passed INTEGER NOT NULL DEFAULT 0,
    mr_url TEXT NOT NULL DEFAULT '',
    error_msg TEXT NOT NULL DEFAULT '',
    claimed_by TEXT NOT NULL DEFAULT '',
    started_at TEXT NOT NULL DEFAULT '',
    finished_at TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    FOREIGN KEY(task_id) REFERENCES tasks(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_auto_runs_status ON auto_runs(status, created_at);
CREATE INDEX IF NOT EXISTS idx_auto_runs_task ON auto_runs(task_id, created_at DESC);

CREATE TABLE IF NOT EXISTS auto_run_stages (
    id TEXT PRIMARY KEY,
    run_id TEXT NOT NULL,
    seq INTEGER NOT NULL,
    stage TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending', -- 'pending' | 'running' | 'passed' | 'failed' | 'skipped'
    summary TEXT NOT NULL DEFAULT '',
    output_log TEXT NOT NULL DEFAULT '',
    started_at TEXT NOT NULL DEFAULT '',
    finished_at TEXT NOT NULL DEFAULT '',
    FOREIGN KEY(run_id) REFERENCES auto_runs(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_auto_run_stages_run ON auto_run_stages(run_id, seq);

CREATE TABLE IF NOT EXISTS auto_pickup_rules (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    task_status TEXT NOT NULL DEFAULT 'ready',
    required_tags_json TEXT NOT NULL DEFAULT '[]',
    template_id TEXT NOT NULL,
    runner_id TEXT NOT NULL DEFAULT '',
    schedule_mode TEXT NOT NULL DEFAULT 'window',
    schedule_window TEXT NOT NULL DEFAULT '23:00-07:00',
    delivery_policy TEXT NOT NULL DEFAULT 'local_branch_only',
    enabled INTEGER NOT NULL DEFAULT 1,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
