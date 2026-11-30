export interface StatusSpec {
  key: string
  label: string
  category: 'todo' | 'active' | 'blocked' | 'done' | string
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
  }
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
  archived: boolean
  created_at: string
  updated_at: string
  completed_at?: string
  progress_count?: number
  commit_count?: number
  repo_count?: number
  attachment_count?: number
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

export interface TaskDetail {
  task: Task
  progress: ProgressEntry[]
  attachments: Attachment[]
  repos: RepoBinding[]
  commits: CommitLink[]
  remote_links: RemoteLink[]
  agent_threads?: AgentThread[]
}

export interface IntegrationConnection {
  id: string
  kind: 'code_host' | 'issue_tracker' | string
  driver: 'gitlab' | 'github' | 'jira' | string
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

export interface GitLabProject {
  id: number
  name: string
  path_with_namespace: string
  default_branch: string
  web_url: string
}

export interface GitLabMR {
  id: string
  title: string
  state: string
  source_branch: string
  target_branch: string
  web_url: string
}

export interface GitLabRemoteCommit {
  sha: string
  title: string
  author: string
  committed_at: string
  web_url: string
}

export interface JiraIssueWithFollowup {
  key: string
  title: string
  status: string
  assignee: string
  web_url: string
  local_state: 'active' | 'paused' | 'pending_retest' | 'verified' | string
  reason: string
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

export interface RemoteLink {
  id: string
  task_id: string
  connection_id: string
  remote_kind: 'issue' | 'merge_request' | string
  remote_key: string
  title: string
  remote_state: string
  web_url: string
  synced_at: string
  created_at: string
}

export interface KnowledgeBase {
  id: string
  name: string
  source_type: 'local_dir' | 'remote_git' | string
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

export interface OrbitNode {
  id: string
  ring: 1 | 2 | 3
  kind: 'task' | 'repo' | 'component'
  label: string
  subtitle: string
  status: string
  color: string
  meta?: Record<string, string>
}

export interface OrbitSnapshot {
  center_label: string
  mode: string
  host_os: string
  nodes: OrbitNode[]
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

// --- Phase 4: Multi-LLM Router, Configurable Report Engine, Multi-Bot WeCom & Outbox ---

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

export interface ReportConfig {
  id: string
  name: string
  period_type: 'daily' | 'weekly' | 'custom' | string
  sources: string[]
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

export interface FactCheckResult {
  enabled: boolean
  passed: boolean
  verified_items: number
  warnings?: string[]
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

export interface BotRoute {
  id: string
  bot_id: string
  name: string
  role: string
  event_kind: 'inspection' | 'nightly_digest' | 'report' | 'task_alert' | 'inbound_command' | string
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
