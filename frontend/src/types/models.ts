/**
 * 前端全局领域模型与前后端 API 响应契约定义。
 *
 * 按业务领域分段组织：
 * 1. 系统配置、星轨布局、自动归类与进展提炼配置；
 * 2. 任务台账、子任务、进展日志、附件与代码/提交关联；
 * 3. 外部系统连接（代码托管 / 工单跟踪 / 外部 Wiki）；
 * 4. 知识库文档、全文检索与关系图谱；
 * 5. 星轨快照（OrbitSnapshot）；
 * 6. 工作站节点、Agent 对话同步与 MCP 网关；
 * 7. 多模型路由（LLM）、工作报告与聊天机器人/Outbox；
 * 8. 自主执行引擎（AutoRun）、工作流模板（DAG/契约）与外部编排器；
 * 9. 工作区代码仓库目录、分支安全操作作业与全局检索。
 */

// =========================================================================
// 1. 系统配置、工作流状态与平台级自动化策略
// =========================================================================

export interface StatusSpec {
  key: string
  label: string
  category: 'todo' | 'active' | 'blocked' | 'paused' | 'done' | string
  color: string
}

export interface ComponentSlot {
  id: string
  name: string
  driver: string
  enabled: boolean
  secret_ref?: string
  options?: Record<string, string>
}

export interface OrbitSectorConfig {
  ring_count: number
  ring_capacities: number[]
  sort_order: 'newest_first' | 'oldest_first'
  node_rings: Record<string, number>
}

export interface OrbitConfig {
  sectors: Record<string, OrbitSectorConfig>
}

export interface AppConfig {
  version: number
  server: {
    mode: 'standalone' | 'server'
    host?: string
    port: number
    auth_enabled: boolean
    api_token_ref: string
  }
  storage: {
    data_dir: string
    db_path: string
    attachments_dir: string
  }
  workflow: {
    task_statuses: StatusSpec[]
  }
  git: {
    author_aliases: string[]
    auto_reconcile_rebase: boolean
    base_branch_patterns?: string[]
  }
  components: {
    code_hosts: ComponentSlot[]
    issue_trackers: ComponentSlot[]
    bots: ComponentSlot[]
    agent_sources: ComponentSlot[]
    llm_providers: ComponentSlot[]
    knowledge_bases: ComponentSlot[]
    mcp: {
      enabled: boolean
      transport: string
      allow_write: boolean
    }
    runner?: {
      enabled: boolean
      max_concurrent: number
      default_window?: string
      worktree_base_dir?: string
      notify_bot_role?: string
      ask_window?: string
      ask_digest_time?: string
    }
  }
  orbit?: OrbitConfig
  progress_digest?: ProgressDigestConfig
  auto_triage?: AutoTriageConfig
  workflow_template_sync?: WorkflowTemplateSyncConfig
  retention?: RetentionConfig
}

/** L3 数据保留周期与自动清理策略配置（0 表示永不自动删除）。 */
export interface RetentionConfig {
  enabled: boolean
  cron_expr: string
  outbox_messages_days: number
  bot_pending_actions_days: number
  branch_action_jobs_days: number
  auto_run_events_days: number
  succeeded_worktree_days: number
  run_artifacts_days: number
  failed_worktree_days: number
  auto_runs_days: number
  external_runs_days: number
  report_snapshots_days: number
  unlinked_agent_threads_days: number
  toolchain_cache_max_gb?: number
  temp_runtime_cache_days?: number
}

export interface StorageDirectoryStat {
  key: string
  label: string
  path: string
  bytes: number
  file_count: number
  entry_count: number
  exists: boolean
}

export interface StorageTableStat {
  table: string
  label: string
  group: 'process' | 'history' | 'core' | string
  rows: number
}

export interface RetentionCleanupItem {
  key: string
  label: string
  category: 'memory' | 'database' | 'disk' | string
  retention_days: number
  enabled: boolean
  count: number
  freed_bytes?: number
  note?: string
}

export interface RetentionCleanupReport {
  trigger: 'preview' | 'manual' | 'cron' | string
  dry_run: boolean
  started_at: string
  finished_at: string
  duration_ms: number
  total_removed: number
  total_freed_bytes: number
  items: RetentionCleanupItem[]
  warnings?: string[]
}

export interface StorageStats {
  db_path: string
  db_bytes: number
  wal_bytes: number
  total_disk_bytes: number
  tables: StorageTableStat[]
  directories: StorageDirectoryStat[]
  last_cleanup?: RetentionCleanupReport
  measured_at: string
}

export interface WorkflowTemplateSyncConfig {
  enabled: boolean
  knowledge_base_id?: string
  path_prefix?: string
  require_verified_status: boolean
  hide_builtin_templates: boolean
}

export interface AutoTriageConfig {
  enabled: boolean
  debounce_minutes: number
  auto_create_deliverable_task: boolean
  new_task_policy?: 'notify_confirm' | 'auto' | 'off' | string
  support_bucket_enabled: boolean
  support_bucket_task_id?: string
  support_bucket_title?: string
  auto_ignore_noise: boolean
  auto_update_task_status: boolean
  llm_route?: string
}

// =========================================================================
// 2. 任务台账、实时态势、子任务、进展与本地代码/提交绑定
// =========================================================================

/** 任务级实时态势快照：由规则引擎或 AI 汇总关联工单、MR、提交与对话产出。 */
export interface TaskLiveSnapshot {
  summary: string
  completed_items: string[]
  pending_items: string[]
  blockers: string[]
  next_actions: string[]
  updated_at: string
  used_ai: boolean
  evidence_fingerprint?: string
}

export interface TaskSubtask {
  id: string
  task_id: string
  dedup_key?: string
  title: string
  category: 'code_mr' | 'issue' | 'verification' | 'deployment' | 'investigation' | 'general' | string
  status: 'todo' | 'in_progress' | 'blocked' | 'done' | 'canceled' | string
  detail?: string
  source: 'manual' | 'auto_rule' | 'auto_ai' | string
  source_ref?: Record<string, string>
  manual_locked: boolean
  deleted?: boolean
  sort_order: number
  created_at: string
  updated_at: string
  completed_at?: string
}

export interface RefreshLiveStateResult {
  task_id: string
  snapshot?: TaskLiveSnapshot
  subtasks_synced: number
  status_updated: boolean
  new_status?: string
  used_ai: boolean
  skipped: boolean
  skip_reason?: string
  fallback_error?: string
}

export interface AutoTriageCycleResult {
  threads_evaluated: number
  orphan_mrs_evaluated: number
  external_runs_evaluated: number
  threads_linked: number
  mrs_linked: number
  external_runs_linked: number
  tasks_created: number
  support_items_routed: number
  noise_ignored: number
  tasks_refreshed: number
  warnings?: string[]
}

export interface ProgressDigestConfig {
  enabled: boolean
  auto_draft: boolean
  daily_time: string
  daily_times: string[]
  on_status_change: boolean
  template?: string
}

export interface DigestTaskProgressResult {
  progress?: ProgressEntry
  skipped: boolean
  skip_reason?: string
  used_ai: boolean
  used_profile?: string
  fallback_error?: string
}

export interface ComponentStatus {
  id: string
  kind: string
  driver: string
  name: string
  enabled: boolean
  state: 'ready' | 'degraded' | 'disabled' | 'planned'
  detail: string
  checked_at: string
}

/** 任务自动吸附规则（AutoScope）：声明命中的工单前缀/关键词与后续动作模式。 */
export interface TaskAutoScope {
  enabled: boolean
  issue_prefixes?: string[]
  title_keywords?: string[]
  action_mode?: 'link_only' | 'confirm_bot' | 'auto_enqueue' | string
  default_template_id?: string
  default_runner_id?: string
  default_repos?: RunRepoTarget[]
  extra_context?: string
}

export interface AutoLinkTaskResult {
  task_id: string
  auto_run_issues_linked: number
  auto_run_branches_bound: number
  cross_repo_branches_bound: number
  issue_branches_bound: number
  remote_commits_bound: number
  remote_commits_upgraded: number
  mrs_discovered: number
  mrs_updated: number
  issues_updated: number
  warnings?: string[]
}

export interface AutoLinkCycleResult {
  tasks_scanned: number
  jira_issues_triaged: number
  bot_confirm_staged: number
  auto_runs_enqueued: number
  auto_run_issues_linked: number
  auto_run_branches_bound: number
  cross_repo_branches_bound: number
  issue_branches_bound: number
  remote_commits_bound: number
  remote_commits_upgraded: number
  mrs_discovered: number
  warnings?: string[]
}

/** 任务主实体：承载状态流、优先级、阻塞信息、聚合计数与可选自动托管状态。 */
export interface Task {
  id: string
  title: string
  description: string
  status: string
  priority: 'low' | 'medium' | 'high' | 'urgent'
  next_action: string
  blocker: string
  resume_condition: string
  tags: string[]
  due_date: string
  product_line?: string
  auto_scope?: TaskAutoScope | null
  live_snapshot?: TaskLiveSnapshot | null
  live_snapshot_updated_at?: string
  auto_managed?: boolean
  status_locked_at?: string
  archived: boolean
  created_at: string
  updated_at: string
  completed_at?: string
  progress_count?: number
  commit_count?: number
  repo_count?: number
  attachment_count?: number
  subtask_total?: number
  subtask_done?: number
  subtask_blocked?: number
  open_mr_count?: number
}

export interface Attachment {
  id: string
  task_id: string
  progress_id?: string
  filename: string
  mime_type: string
  size_bytes: number
  sha256: string
  download_url: string
  created_at: string
}

export interface ProgressEntry {
  id: string
  task_id: string
  title: string
  body: string
  occurred_on: string
  source: string
  dedup_key?: string
  evidence_fingerprint?: string
  created_at: string
  updated_at: string
  attachments?: Attachment[]
}

export interface RepoBinding {
  id: string
  task_id: string
  workstation_id?: string
  repo_name: string
  repo_path: string
  branch_name: string
  remote_url: string
  created_at: string
}

export interface CommitLink {
  id: string
  task_id: string
  repo_name: string
  branch_name: string
  sha: string
  title: string
  author: string
  committed_at: string
  patch_id: string
  source: string
  superseded_by?: string
  created_at: string
}

export interface CommitCandidate {
  repo_name: string
  repo_path: string
  branch_name: string
  sha: string
  title: string
  author: string
  committed_at: string
  patch_id: string
  already_bound: boolean
  superseded: boolean
  bound_task_id?: string
}

/** 任务详情聚合载荷：单次详情请求返回主任务及全部子实体集合。 */
export interface TaskDetail {
  task: Task
  subtasks: TaskSubtask[]
  progress: ProgressEntry[]
  attachments: Attachment[]
  repos: RepoBinding[]
  commits: CommitLink[]
  remote_links: RemoteLink[]
  agent_threads?: AgentThread[]
}

// =========================================================================
// 3. 外部系统连接（代码托管、工单跟踪、编排器）与本地跟进状态
// =========================================================================

/** 外部集成连接配置（凭据仅服务端加密存储，前端通过 `has_secret` 感知是否已配置）。 */
export interface IntegrationConnection {
  id: string
  kind: 'code_host' | 'issue_tracker' | 'agent_orchestrator' | string
  driver: 'gitlab' | 'github' | 'jira' | 'multica' | string
  name: string
  base_url: string
  auth_type: 'pat' | 'basic' | 'oauth_password' | string
  username: string
  has_secret: boolean
  options: Record<string, string>
  enabled: boolean
  last_checked_at: string
  last_error: string
  created_at: string
  updated_at: string
}

export interface ConnectionTestResult {
  ok: boolean
  identity?: string
  error?: string
  checked_at: string
  statuses?: string[]
}

export interface CodeHostProject {
  id: number
  name: string
  path_with_namespace: string
  default_branch: string
  web_url: string
}

export interface CodeHostMR {
  id: string
  title: string
  state: string
  source_branch: string
  target_branch: string
  web_url: string
}

export interface CodeHostRemoteCommit {
  sha: string
  title: string
  author: string
  committed_at: string
  web_url: string
}

export interface TrackedIssueWithFollowup {
  key: string
  title: string
  status: string
  status_category?: string
  assignee: string
  web_url: string
  local_state: 'active' | 'paused' | 'pending_retest' | 'verified' | string
  reason: string
}

export interface IssueComment {
  author: string
  body: string
  created_at?: string
}

export interface IssueAttachment {
  id?: string
  filename: string
  mime_type?: string
  size_bytes?: number
  content_url?: string
}

export interface IssueDetail {
  key: string
  title: string
  status: string
  assignee: string
  web_url: string
  connection_id?: string
  priority?: string
  reporter?: string
  description?: string
  comments?: IssueComment[]
  attachments?: IssueAttachment[]
}

export interface IssueFollowup {
  id: string
  connection_id: string
  issue_key: string
  title: string
  web_url: string
  remote_state: string
  local_state: 'active' | 'paused' | 'pending_retest' | 'verified' | string
  reason: string
  revision: string
  updated_at: string
  created_at: string
}

/** 任务与外部实体（工单 / MR / Wiki 页面）的双向关联记录。 */
export interface RemoteLink {
  id: string
  task_id: string
  connection_id: string
  remote_kind: 'issue' | 'merge_request' | 'wiki_page' | string
  remote_key: string
  title: string
  remote_state: string
  state_category?: string
  web_url: string
  synced_at: string
  created_at: string
}

// =========================================================================
// 4. 多源知识库（本地目录 / 远端 Git / Wiki）、全文检索与关系图谱
// =========================================================================

export interface KnowledgeBase {
  id: string
  name: string
  source_type: 'local_dir' | 'remote_git' | 'wiki' | string
  location: string
  branch: string
  has_secret: boolean
  readonly: boolean
  mirror_dir?: string
  last_commit_sha: string
  last_synced_at: string
  last_error: string
  doc_count: number
  created_at: string
  updated_at: string
}

export interface WikiSpace {
  id: string
  key: string
  name: string
  type?: string
  homepage_id?: string
  web_url?: string
}

export interface WikiPageSummary {
  page_id: string
  space_key: string
  space_name?: string
  title: string
  excerpt?: string
  version?: number
  updated_at?: string
  web_url?: string
}

export interface WikiPage {
  page_id: string
  space_key: string
  space_name?: string
  parent_id?: string
  ancestor_titles?: string[]
  title: string
  version: number
  updated_at?: string
  updated_by?: string
  web_url?: string
  markdown: string
  raw_storage?: string
  has_complex_macros: boolean
  complex_macros?: string[]
}

export interface KnowledgeDoc {
  id: string
  kb_id: string
  rel_path: string
  title: string
  content_sha256: string
  size_bytes: number
  updated_at: string
}

export interface KnowledgeDocContent {
  doc: KnowledgeDoc
  content: string
}

export interface KnowledgeSearchHit {
  doc_id: string
  kb_id: string
  kb_name: string
  rel_path: string
  title: string
  snippet: string
}

export interface KnowledgeGraphNode {
  id: string
  title: string
  group: string
  degree: number
  in_links: number
  out_links: number
}

export interface KnowledgeGraphEdge {
  source: string
  target: string
}

export interface KnowledgeGraph {
  kb_id: string
  kb_name: string
  nodes: KnowledgeGraphNode[]
  edges: KnowledgeGraphEdge[]
  groups: string[]
}

// =========================================================================
// 5. 星轨总览（Orbit）拓扑快照与 Git Rebase 归并结果
// =========================================================================

/** 星轨节点：`ring` 1..4 分别对应任务、工单、代码仓库、系统组件四类实体。 */
export interface OrbitNode {
  id: string
  ring: 1 | 2 | 3 | 4
  kind: 'task' | 'issue' | 'project' | 'component' | 'repo' | 'product_cluster' | 'layer_hub'
  label: string
  subtitle: string
  status: string
  color: string
  meta?: Record<string, string>
}

export interface OrbitEdge {
  from_id: string
  to_id: string
  kind: 'task_issue' | 'task_project' | string
  branch?: string
}

export interface OrbitSnapshot {
  center_label: string
  mode: string
  host_os: string
  nodes: OrbitNode[]
  edges?: OrbitEdge[]
  stats: {
    total_tasks: number
    active_tasks: number
    blocked_tasks: number
    bound_repos: number
    active_commits: number
    connected_workstations: number
    enabled_components: number
    total_components: number
  }
}

export interface ReconcileResult {
  scanned_branches: number
  replaced: Array<{
    repo_name: string
    branch_name: string
    old_sha: string
    new_sha: string
    title: string
    patch_id: string
  }>
  warnings: string[]
}

// =========================================================================
// 6. 工作站节点（Workstation）、Agent 对话同步与 MCP 网关
// =========================================================================

export interface WorkstationAgentSource {
  id: string
  workstation_id: string
  driver: 'codex' | 'antigravity' | string
  name: string
  base_dir: string
  enabled: boolean
  redact_secrets: boolean
  max_threads: number
  thread_count?: number
  created_at: string
  updated_at: string
}

export interface WorkstationSummary {
  id: string
  name: string
  mode: 'local_direct' | 'remote_push' | string
  os: string
  arch: string
  agent_version: string
  last_heartbeat_at: string
  created_at: string
  online: boolean
  status: 'online' | 'offline' | 'pending' | string
  thread_count: number
  source_counts: Record<string, number>
  sources: WorkstationAgentSource[]
}

export interface AgentThread {
  id: string
  workstation_id: string
  workstation_name?: string
  source: 'codex' | 'antigravity' | string
  external_id: string
  title: string
  workspace: string
  summary: string
  message_count: number
  evidence_count?: number
  linked_task_count?: number
  redacted: boolean
  ignored?: boolean
  started_at: string
  updated_at: string
  synced_at: string
}

export interface AgentMessage {
  id: string
  thread_id: string
  seq: number
  role: 'user' | 'assistant' | string
  content: string
  tool_summary?: string
  occurred_at: string
}

export interface EvidenceItem {
  id: string
  thread_id: string
  kind: 'summary' | 'decision' | 'command' | 'file_change' | 'artifact' | string
  title: string
  snippet: string
  occurred_at: string
  created_at: string
}

export interface AgentThreadDetail {
  thread: AgentThread
  messages?: AgentMessage[]
  evidence: EvidenceItem[]
  linked_task_ids: string[]
}

export interface WorkstationSyncResult {
  workstation: {
    id: string
    name: string
    os: string
    arch: string
    agent_version: string
  }
  threads_synced: number
  evidence_synced: number
  repos_processed: number
  commits_synced?: number
  commits_reconciled: number
  synced_at: string
  warnings?: string[]
}

export interface MCPToolSpec {
  name: string
  description: string
  inputSchema: Record<string, unknown>
}

export interface MCPToolsResponse {
  enabled: boolean
  transport: string
  allow_write: boolean
  endpoint: string
  tools: MCPToolSpec[]
}

export interface MCPClient {
  id: string
  name: string
  token_prefix: string
  allow_write: boolean
  enabled: boolean
  last_used_at?: string
  created_at: string
  updated_at: string
}

export interface MCPClientCreated extends MCPClient {
  token: string
}

// =========================================================================
// 7. 多模型路由（LLM）、定时工作报告引擎、聊天机器人与 Outbox 投递队列
// =========================================================================

export interface LLMProfile {
  id: string
  name: string
  driver: 'openai_compat' | 'ollama' | 'cli_command' | string
  base_url: string
  model: string
  has_secret: boolean
  command_template?: string
  timeout_sec: number
  temperature: number
  max_tokens: number
  supports_tools: boolean
  enabled: boolean
  options?: Record<string, string>
  last_error?: string
  last_tested_at?: string
  created_at: string
  updated_at: string
}

export interface LLMRoute {
  scenario: 'report' | 'bot' | 'digest' | 'knowledge_qa' | string
  profile_id: string
  fallback_profile_id: string
  updated_at?: string
}

export interface LLMTestResult {
  ok: boolean
  model: string
  latency_ms: number
  preview?: string
  error?: string
}

export interface ReportPeriodRule {
  mode: 'rolling_days' | 'natural'
  days?: number
  preset?: 'this_week' | 'last_week' | 'this_month' | 'last_month' | 'weekday_range'
  start_weekday?: number // 1=Mon..7=Sun
  end_weekday?: number // 0=trigger day, 1=Mon..7=Sun
}

export interface ReportConfig {
  id: string
  name: string
  period_type: 'daily' | 'weekly' | 'custom' | string
  period_rule?: ReportPeriodRule | null
  sources: string[]
  exclude_task_ids?: string[]
  exclude_tags?: string[]
  template: string
  llm_profile_id: string
  verify_facts: boolean
  cron_expr: string
  bot_role: string
  enabled: boolean
  created_at: string
  updated_at: string
}

export interface ReportEvidenceSummary {
  tasks_count: number
  progress_count: number
  commits_count: number
  remote_links_count: number
  agent_threads_count: number
  knowledge_count: number
  known_task_titles?: string[]
  known_commit_shas?: string[]
  known_remote_keys?: string[]
}

/**
 * 工作报告快照事实核验结果：
 * 核验未通过时将标记 `dispatch_blocked = true` 阻断自动推送，需人工审阅微调或确认放行（`manually_approved`）。
 */
export interface FactCheckResult {
  enabled: boolean
  passed: boolean
  verified_items: number
  warnings?: string[]
  manually_approved?: boolean
  approved_at?: string
  dispatch_blocked?: boolean
  blocked_reason?: string
}

export interface ReportSnapshot {
  id: string
  config_id: string
  title: string
  period_start: string
  period_end: string
  sources: string[]
  evidence: ReportEvidenceSummary
  rendered_md: string
  llm_profile_id?: string
  llm_model?: string
  fact_check: FactCheckResult
  status: string
  created_at: string
}

export interface ReportGenerationStep {
  key: string
  label: string
  status: 'pending' | 'running' | 'done' | 'skipped' | 'failed' | 'canceled' | string
  detail?: string
  started_at?: string
  finished_at?: string
  duration_ms?: number
}

export interface ReportGenerationJob {
  id: string
  config_id?: string
  title: string
  trigger: 'manual' | 'cron' | 'bot' | 'api' | string
  period_start?: string
  period_end?: string
  status: 'running' | 'completed' | 'fallback' | 'failed' | 'canceled' | string
  current_stage: string
  progress_pct: number
  steps: ReportGenerationStep[]
  logs?: string[]
  evidence?: ReportEvidenceSummary | null
  llm_model?: string
  snapshot_id?: string
  error?: string
  started_at: string
  updated_at: string
  finished_at?: string | null
}

export interface BotInstance {
  id: string
  name: string
  driver: 'wecom_aibot' | 'wecom_webhook' | 'wecom_app' | 'generic_webhook' | string
  has_secret: boolean
  roles: string[]
  options?: Record<string, string>
  enabled: boolean
  status: 'online' | 'idle' | 'degraded' | 'disabled' | string
  last_heartbeat_at?: string
  last_error?: string
  created_at: string
  updated_at: string
}

/** 机器人推送/订阅规则：结构化实时巡检/告警自带 Cron；工作报告订阅（`event_kind: 'report'`）不设独立 Cron，由模板定时生成后触发。 */
export interface BotRoute {
  id: string
  bot_id: string
  name: string
  role: string
  event_kind: 'inspection' | 'report' | 'task_alert' | 'inbound_command' | string
  cron_expr: string
  filter?: Record<string, string>
  enabled: boolean
  last_run_at?: string
  created_at: string
  updated_at: string
}

export interface OutboxMessage {
  id: string
  bot_id: string
  bot_name?: string
  role: string
  target: string
  title: string
  content_md: string
  dedupe_key?: string
  status: 'pending' | 'sent' | 'failed' | 'dead' | string
  attempts: number
  max_attempts: number
  next_retry_at?: string
  last_error?: string
  sent_at?: string
  created_at: string
  updated_at: string
}

export interface BotInboundResult {
  bot_id: string
  bot_name: string
  intent: string
  reply_md: string
  handled: boolean
}

export interface OutboxFlushResult {
  processed: number
  sent: number
  failed: number
  dead: number
}

// =========================================================================
// 8. 自主执行引擎（AutoRun）、可编排工作流模板（DAG/契约）与外部编排器
// =========================================================================

export type WorkflowStepKind =
  | 'agent_prompt'
  | 'shell_cmd'
  | 'llm_review'
  | 'scope_guard'
  | 'deliver'

export type WorkflowStepFailurePolicy = 'abort' | 'continue' | 'retry_with_agent'

export interface WorkflowStep {
  id: string
  name: string
  kind: WorkflowStepKind
  prompt?: string
  commands?: string[]
  on_failure?: WorkflowStepFailurePolicy
  max_retries?: number
  timeout_sec?: number
  inactivity_timeout_sec?: number
  session_mode?: 'fresh' | 'reuse' | string
  delivery_policy?: string
  require_env_lock?: boolean
  env_lock_key?: string
  env_lock_mode?: 'shared' | 'exclusive' | '' | string
  enabled: boolean
}

export type WorkflowEdgeKind = 'always' | 'on_success' | 'on_failure' | 'condition'
export type WorkflowLoopLimitPolicy = 'ask_human' | 'fail'

export interface WorkflowEdge {
  id: string
  from: string
  to: string
  kind?: WorkflowEdgeKind | string
  label?: string
  condition?: string
  is_loop?: boolean
  max_iterations?: number
  on_limit?: WorkflowLoopLimitPolicy | string
}

export interface WorkflowInputField {
  name: string
  label?: string
  type?: 'string' | 'number' | 'boolean' | 'enum' | 'string_list' | string
  required?: boolean
  default?: unknown
  options?: string[]
  pattern?: string
  placeholder?: string
  description?: string
}

export interface WorkflowPreflightCheck {
  id?: string
  title: string
  check: string
  on_fail?: 'abort' | 'block_and_report' | string
}

export interface WorkflowGuardrails {
  concurrency_lock?: string
  max_retries?: number
  max_poll_rounds?: number
  readonly?: boolean
  forbidden_actions?: string[]
}

export interface WorkflowOutputContract {
  summary_format?: string
  required_sections?: string[]
  writeback_rules?: string
}

export interface WorkflowOrchestratorDefaults {
  workspace?: string
  agent?: string
  project?: string
  priority?: string
  status?: string
  title_template?: string
}

export interface WorkflowTemplateContractSpec {
  targets?: string[]
  title_template?: string
  inputs?: WorkflowInputField[]
  preflight_checks?: WorkflowPreflightCheck[]
  guardrails?: WorkflowGuardrails
  output_contract?: WorkflowOutputContract
  orchestrator_defaults?: WorkflowOrchestratorDefaults
  multica_defaults?: WorkflowOrchestratorDefaults
}

export interface WorkflowValidationIssue {
  field: string
  code: string
  message: string
}

export interface RenderedWorkflowSpec {
  template_id: string
  template_name: string
  template_version?: string
  source_kind: string
  source_kb_id?: string
  source_rel_path?: string
  source_commit_sha?: string
  verification_status: string
  target: string
  title: string
  resolved_inputs: Record<string, unknown>
  rendered_body: string
  concurrency_lock?: string
  orchestrator_hints?: WorkflowOrchestratorDefaults
  multica_hints?: WorkflowOrchestratorDefaults
}

export interface KBWorkflowTemplateSyncResult {
  knowledge_base_id: string
  knowledge_base_name?: string
  path_prefix: string
  commit_sha?: string
  scanned: number
  created: number
  updated: number
  removed: number
  verified_count: number
  draft_count: number
  deprecated_count: number
  errors?: string[]
}

export interface OrchestratorNamedOption {
  id: string
  name: string
  slug?: string
}

export interface OrchestratorWorkspaceTargets {
  workspace: OrchestratorNamedOption
  agents: OrchestratorNamedOption[]
  projects: OrchestratorNamedOption[]
}

export interface OrchestratorConnectionTargets {
  connection_id: string
  connection_name: string
  driver: string
  workspaces: OrchestratorWorkspaceTargets[]
  error?: string
}

export interface DispatchOrchestratorTaskResult {
  rendered: RenderedWorkflowSpec
  dispatched: {
    provider: string
    workspace_id: string
    workspace_name: string
    external_issue_id: string
    external_key: string
    title: string
    issue_status: string
    agent_name?: string
    project_name?: string
    parent_key?: string
    web_url?: string
  }
  external_run_id?: string
  task_id?: string
  batch_count?: number
  items?: DispatchOrchestratorTaskResult[]
}

export interface CreateAutoRunFromTemplateResult {
  rendered: RenderedWorkflowSpec
  run: AutoRunDetail
  schedule?: AutoRunSchedule
  schedules?: AutoRunSchedule[]
  batch_id?: string
  batch_mode?: 'parallel' | 'serial' | string
  batch_count?: number
  items?: Array<{
    index: number
    rendered: RenderedWorkflowSpec
    run: AutoRunDetail
  }>
}

export interface WorkflowTemplate {
  id: string
  name: string
  description: string
  builtin: boolean
  source_kind?: 'builtin' | 'manual' | 'knowledge_base' | string
  source_kb_id?: string
  source_rel_path?: string
  source_commit_sha?: string
  readonly?: boolean
  verification_status?: 'draft' | 'verified' | 'deprecated' | string
  verified_at?: string
  template_version?: string
  contract_spec?: WorkflowTemplateContractSpec
  workspace_mode: 'readonly' | 'worktree' | string
  stages: string[]
  steps?: WorkflowStep[]
  edges?: WorkflowEdge[]
  step_execution_mode?: 'per_step' | 'single_session' | string
  prompt_template: string
  allowed_paths: string[]
  forbidden_paths: string[]
  max_diff_files: number
  max_diff_lines: number
  verify_commands: string[]
  reproduce_command: string
  max_fix_rounds: number
  timeout_sec: number
  delivery_policy: 'local_branch_only' | 'auto_push_branch' | 'auto_create_draft_mr' | string
  review_llm_profile_id: string
  enabled: boolean
  created_at: string
  updated_at: string
}

export interface AgentRunner {
  id: string
  name: string
  driver: 'codex_cli' | 'claude_code' | 'generic_cli' | string
  execution_mode: 'local_runner' | 'remote_worker' | string
  workstation_id: string
  command_template: string
  extra_env?: Record<string, string>
  timeout_sec: number
  inactivity_timeout_sec?: number
  max_concurrent?: number
  fallback_runner_ids?: string[]
  enabled: boolean
  last_status: string
  last_error: string
  created_at: string
  updated_at: string
}

export interface RunnerCheckItem {
  id: string
  label: string
  status: 'ok' | 'warn' | 'error' | 'info' | string
  detail: string
  fix_action?: string
  fix_label?: string
}

export interface RunnerHealthCheckResult {
  runner_id: string
  runner_name: string
  ok: boolean
  checked_at: string
  checks: RunnerCheckItem[]
}

export interface RunPreflightResult {
  ready: boolean
  runner_id?: string
  items: RunnerCheckItem[]
}

export interface EnvLockWaiter {
  run_id: string
  mode?: 'shared' | 'exclusive' | string
  stage?: string
  waiting_at: string
}

export interface EnvLockHolder {
  run_id: string
  lock_mode?: 'shared' | 'exclusive' | string
  stage?: string
  status?: string
  task_title?: string
  acquired_at: string
  updated_at: string
}

export interface EnvLockRecord {
  env_key: string
  lock_mode?: 'shared' | 'exclusive' | string
  holder_run_id: string
  holder_stage?: string
  holder_status?: string
  holder_task_title?: string
  holders?: EnvLockHolder[]
  acquired_at: string
  updated_at: string
  waiters?: EnvLockWaiter[]
}

export interface ExternalRun {
  id: string
  connection_id: string
  provider: string
  workspace_name?: string
  external_issue_id?: string
  external_key?: string
  external_run_id: string
  parent_key?: string
  project_name?: string
  agent_name?: string
  title: string
  issue_status?: string
  run_status: 'queued' | 'running' | 'succeeded' | 'failed' | 'canceled' | string
  started_at?: string
  completed_at?: string
  duration_sec: number
  result_summary?: string
  error_message?: string
  web_url?: string
  task_id?: string
  task_title?: string
  link_source?: '' | 'auto' | 'manual' | string
  synced_at: string
  created_at: string
  updated_at: string
}

export interface ExternalRunSyncResult {
  connection_id?: string
  connections: number
  fetched: number
  upserted: number
  auto_linked: number
  errors?: string[]
  synced_at: string
}

export interface RunIssueRef {
  connection_id?: string
  key: string
  title?: string
  web_url?: string
}

export interface RunKnowledgeRef {
  kb_id: string
  rel_path: string
  title?: string
}

export interface RunBranchResult {
  branch: string
  commit_sha?: string
  diff_summary?: string
}

export interface RunRepoTarget {
  repo_name: string
  repo_path: string
  base_branch?: string
  work_branch?: string
  work_branches?: string[]
  branch_results?: RunBranchResult[]
  worktree_path?: string
  commit_sha?: string
  diff_summary?: string
}

/** 单次自主执行的完整执行契约快照（冻结入队时的步骤、护栏、仓库与上下文引用，避免模板后续变更影响历史记录）。 */
export interface RunContract {
  batch_id?: string
  batch_title?: string
  batch_mode?: 'serial' | 'parallel' | string
  target_env?: string
  goal: string
  description?: string
  acceptance_criteria: string
  reference_anchors: string[]
  issue_refs?: RunIssueRef[]
  knowledge_refs?: RunKnowledgeRef[]
  attachment_ids?: string[]
  repos?: RunRepoTarget[]
  workspace_mode: string
  stages: string[]
  steps?: WorkflowStep[]
  edges?: WorkflowEdge[]
  step_execution_mode?: 'per_step' | 'single_session' | string
  prompt_template?: string
  allowed_paths: string[]
  forbidden_paths: string[]
  max_diff_files: number
  max_diff_lines: number
  verify_commands: string[]
  reproduce_command: string
  max_fix_rounds: number
  timeout_sec: number
  inactivity_timeout_sec?: number
}

/** 自主执行任务主记录：跟踪调度模式、Worktree 隔离路径、阶段状态机、失败分类与心跳。 */
export interface AutoRun {
  id: string
  task_id: string
  task_title?: string
  template_id: string
  runner_id: string
  execution_mode: 'local_runner' | 'remote_worker' | string
  workstation_id: string
  repo_path: string
  base_branch: string
  work_branch: string
  worktree_path: string
  worktree_cleaned: boolean
  schedule_mode: 'immediate' | 'window' | 'scheduled' | string
  schedule_window: string
  scheduled_at?: string
  delivery_policy: 'local_branch_only' | 'auto_push_branch' | 'auto_create_draft_mr' | string
  status:
    | 'queued'
    | 'claimed'
    | 'running'
    | 'waiting_input'
    | 'succeeded'
    | 'needs_review'
    | 'failed'
    | 'canceled'
    | string
  current_stage: string
  contract: RunContract
  fix_rounds_used: number
  commit_sha: string
  diff_summary: string
  diff_files: number
  diff_lines: number
  output_md: string
  review_md: string
  review_passed: boolean
  error_msg: string
  failure_category?: string
  attempt_count?: number
  max_attempts?: number
  active_runner_id?: string
  cli_session_id?: string
  last_heartbeat_at?: string
  depends_on_run_id?: string
  trigger_on?: 'succeeded' | 'completed' | string
  schedule_id?: string
  claimed_by: string
  started_at?: string
  finished_at?: string
  created_at: string
  updated_at: string
}

export interface AutoRunStage {
  id: string
  run_id: string
  seq: number
  stage: string
  status: 'pending' | 'running' | 'waiting_input' | 'passed' | 'failed' | 'skipped' | string
  summary: string
  output_log: string
  started_at?: string
  finished_at?: string
}

export interface AutoRunDecision {
  id: string
  short_code: string
  run_id: string
  task_id: string
  task_title?: string
  stage_seq: number
  stage_name: string
  question: string
  options?: string[]
  status: 'deferred' | 'notified' | 'answered' | 'canceled' | string
  answer?: string
  answered_by?: string
  notified_at?: string
  answered_at?: string
  created_at: string
  updated_at: string
}

export interface AutoRunEvent {
  id: string
  run_id: string
  stage?: string
  seq: number
  kind:
    | 'session'
    | 'thinking'
    | 'command'
    | 'file_change'
    | 'message'
    | 'steer'
    | 'failover'
    | 'retry'
    | 'error'
    | 'system'
    | string
  title?: string
  body?: string
  meta?: Record<string, string>
  created_at: string
}

export interface AutoRunSteer {
  id: string
  run_id: string
  message: string
  status: 'pending' | 'applied' | 'canceled' | string
  applied_at?: string
  created_at: string
}

export interface AutoRunSchedule {
  id: string
  name: string
  cron_expr: string
  task_id?: string
  task_title?: string
  template_id?: string
  runner_id?: string
  runner_name?: string
  execution_mode: string
  workstation_id?: string
  delivery_policy: string
  contract: RunContract
  overlap_policy: 'skip_if_running' | 'allow' | string
  enabled: boolean
  last_run_id?: string
  last_run_status?: string
  last_triggered_at?: string
  created_at: string
  updated_at: string
}

export interface AutoRunDetail {
  run: AutoRun
  stages: AutoRunStage[]
  decisions?: AutoRunDecision[]
  events?: AutoRunEvent[]
  steers?: AutoRunSteer[]
}

export interface RunnerFailureBucket {
  category: string
  label: string
  count: number
}

export interface RunnerStageMetrics {
  stage: string
  total: number
  passed: number
  failed: number
  avg_duration_sec: number
}

export interface RunnerTemplateMetrics {
  template_id: string
  total_runs: number
  completed_runs: number
  succeeded: number
  needs_review: number
  failed: number
  canceled: number
  active: number
  success_rate: number
  avg_duration_sec: number
  retried_runs: number
  top_failure_category?: string
  top_failure_label?: string
  failure_breakdown: RunnerFailureBucket[]
}

export interface RunnerMetricsSummary {
  window_days: number
  total_runs: number
  completed_runs: number
  succeeded: number
  needs_review: number
  failed: number
  canceled: number
  active: number
  success_rate: number
  avg_duration_sec: number
  retried_runs: number
  failure_breakdown: RunnerFailureBucket[]
  templates: RunnerTemplateMetrics[]
  hotspot_stages: RunnerStageMetrics[]
}

// =========================================================================
// 9. 工作区代码仓库目录、分支安全预览/执行作业与跨视图上下文
// =========================================================================

export interface BoundTaskRef {
  task_id: string
  task_title: string
  task_status: string
  branch_name: string
}

export type RepoSourceMode = 'workstation' | 'server_local' | 'remote_host'

export interface RepoSource {
  id: string
  name: string
  mode: RepoSourceMode
  workstation_id?: string
  workstation_name?: string
  connection_id?: string
  connection_name?: string
  connection_driver?: string
  roots: string[]
  max_depth: number
  exclude_names: string[]
  search_filter?: string
  selected_projects?: string[]
  enabled: boolean
  repo_count?: number
  last_synced_at?: string
  last_error?: string
  created_at: string
  updated_at: string
}

export interface SyncRepoSourceResult {
  source: RepoSource
  synced_count: number
  dirty_count: number
  deferred_note?: string
}

export interface ProjectSetting {
  project_key: string
  project_name: string
  default_branch: string
  updated_at: string
}

export interface WorkspaceRepo {
  id: string
  source_mode?: RepoSourceMode | string
  source_id?: string
  connection_id?: string
  workstation_id: string
  workstation_name?: string
  name: string
  rel_path: string
  repo_path: string
  branch: string
  default_branch?: string
  default_branch_source?: 'manual' | 'auto' | string
  dirty: boolean
  staged: number
  modified: number
  untracked: number
  ahead: number
  behind: number
  last_commit_sha: string
  last_commit_date: string
  last_commit_subject: string
  remote_url: string
  web_url?: string
  local_branches: string[]
  remote_branches: string[]
  error?: string
  bound_tasks?: BoundTaskRef[]
  synced_at: string
  updated_at: string
}

export interface WorkstationWorkspaceConfig {
  workstation_id: string
  roots: string[]
  max_depth: number
  exclude_names: string[]
  updated_at: string
}

export interface PrepareRepoTarget {
  repo_path: string
  repo_name: string
  branch_name: string
}

export interface BranchActionParams {
  target_branch?: string
  base_ref?: string
  push_remote?: boolean
  task_id?: string
  items?: PrepareRepoTarget[]
}

export interface BranchActionJob {
  id: string
  workstation_id: string
  workstation_name?: string
  repo_path: string
  repo_name: string
  operation: 'fetch' | 'switch_existing' | 'create_branch' | 'prepare_task' | string
  params: BranchActionParams
  commands: string[]
  description: string
  status: 'preview' | 'queued' | 'running' | 'succeeded' | 'failed' | 'expired' | string
  output?: string
  error_msg?: string
  expires_at: string
  created_at: string
  updated_at: string
  finished_at?: string
}

/** 全局跨实体检索（⌘K）单条命中项，携带跳转到目标视图所需的定位字段。 */
export interface GlobalSearchHit {
  kind: 'task' | 'remote_link' | 'repo' | 'knowledge_doc' | 'agent_thread' | 'auto_run' | 'external_run' | string
  id: string
  title: string
  subtitle?: string
  badge?: string
  task_id?: string
  kb_id?: string
  workstation_id?: string
  repo_name?: string
  rel_path?: string
  web_url?: string
}

export interface GlobalSearchResult {
  query: string
  tasks: GlobalSearchHit[]
  remote_links: GlobalSearchHit[]
  repos: GlobalSearchHit[]
  knowledge_docs: GlobalSearchHit[]
  agent_threads: GlobalSearchHit[]
  runs: GlobalSearchHit[]
}

/** 从任务台账一键启动工作流模板时跨视图传递给 `RunnerView` 的预填上下文。 */
export interface TemplateLaunchContext {
  template_id: string
  task_id: string
  task_title: string
  primary_repo?: string
  primary_branch?: string
  default_inputs: Record<string, string>
}
