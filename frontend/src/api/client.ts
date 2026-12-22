/**
 * 前端统一 HTTP API 客户端。
 *
 * 核心机制：
 * - 鉴权注入：所有 `request()` 调用自动从 `LocalStorage` 读取 API Token 并附加 `Authorization: Bearer <token>`；
 * - 文件直链鉴权：浏览器 `<img src>` / `<a href>` / 下载无法自定义请求头，通过 `attachmentAccessURL` 系列辅助函数将 Token 拼接到查询参数；
 * - 401 与错误解包：非 2xx 响应统一封装为 `APIError`（保留 HTTP status、错误码及可选模板校验 `issues`），由 `App.vue` 在首屏捕获 401 切入令牌登录页；
 * - FormData 上传：当请求体为 `FormData` 时刻意不手动设置 `Content-Type`，由浏览器自动生成包含 `boundary` 的 `multipart/form-data`。
 */
import type {
  AgentRunner,
  AgentThread,
  AgentThreadDetail,
  AppConfig,
  Attachment,
  AutoLinkCycleResult,
  AutoLinkTaskResult,
  AutoTriageCycleResult,
  AutoRun,
  AutoRunDecision,
  AutoRunDetail,
  RunnerMetricsSummary,
  AutoRunEvent,
  AutoRunSchedule,
  AutoRunSteer,
  BotInboundResult,
  BotInstance,
  BotRoute,
  BranchActionJob,
  CommitCandidate,
  CommitLink,
  ComponentStatus,
  ConnectionTestResult,
  EnvLockRecord,
  ExternalRun,
  ExternalRunSyncResult,
  CodeHostMR,
  CodeHostProject,
  CodeHostRemoteCommit,
  CreateAutoRunFromTemplateResult,
  DispatchOrchestratorTaskResult,
  GlobalSearchHit,
  GlobalSearchResult,
  IntegrationConnection,
  IssueDetail,
  IssueFollowup,
  KBWorkflowTemplateSyncResult,
  TrackedIssueWithFollowup,
  KnowledgeBase,
  KnowledgeDoc,
  KnowledgeDocContent,
  KnowledgeGraph,
  KnowledgeSearchHit,
  LLMProfile,
  LLMRoute,
  LLMTestResult,
  MCPClient,
  MCPClientCreated,
  MCPToolsResponse,
  OrbitSnapshot,
  OrchestratorConnectionTargets,
  OutboxFlushResult,
  OutboxMessage,
  ProgressEntry,
  ProjectSetting,
  ReconcileResult,
  RefreshLiveStateResult,
  RemoteLink,
  RenderedWorkflowSpec,
  RepoBinding,
  RetentionCleanupReport,
  StorageStats,
  RepoSource,
  RepoSourceMode,
  ReportConfig,
  ReportSnapshot,
  RunPreflightResult,
  RunnerHealthCheckResult,
  SyncRepoSourceResult,
  WorkflowValidationIssue,
  Task,
  TaskDetail,
  TaskSubtask,
  WikiPage,
  WikiPageSummary,
  WikiSpace,
  WorkflowStep,
  WorkflowTemplate,
  WorkspaceRepo,
  WorkstationAgentSource,
  WorkstationSummary,
  WorkstationSyncResult,
  WorkstationWorkspaceConfig,
} from '../types/models'

const TOKEN_STORAGE_KEY = 'lagrangian_api_token'

/** 标准化后端 API 异常，透传 HTTP 状态码与业务错误码供视图层按状态分支处理（如 401 鉴权失败）。 */
export class APIError extends Error {
  constructor(
    public status: number,
    public code: string,
    message: string,
  ) {
    super(message)
  }
}

/** 读取保存在 `LocalStorage` 中的访问令牌。 */
export function getSavedToken(): string {
  return localStorage.getItem(TOKEN_STORAGE_KEY) || ''
}

/** 持久化访问令牌；传入空串时清除本地存储实现登出。 */
export function saveToken(token: string): void {
  if (token.trim()) {
    localStorage.setItem(TOKEN_STORAGE_KEY, token.trim())
  } else {
    localStorage.removeItem(TOKEN_STORAGE_KEY)
  }
}

/**
 * 为附件/文件直链（`<img>`、`<iframe>`、新标签下载）附加查询参数 `token` 与可选 `download=1`，
 * 解决浏览器原生资源加载无法携带 `Authorization` 请求头的问题。
 */
export function attachmentAccessURL(downloadURL: string, forceDownload = false): string {
  const params: string[] = []
  const token = getSavedToken()
  if (token) {
    params.push(`token=${encodeURIComponent(token)}`)
  }
  if (forceDownload) {
    params.push('download=1')
  }
  if (params.length === 0) return downloadURL
  const sep = downloadURL.includes('?') ? '&' : '?'
  return `${downloadURL}${sep}${params.join('&')}`
}

/** 构造自主执行产物文件的预览或下载直链（自动注入鉴权参数）。 */
export function runFileAccessURL(runId: string, rawPath: string, forceDownload = false): string {
  const base = `/api/v1/runner/runs/${encodeURIComponent(runId)}/file?path=${encodeURIComponent(rawPath)}`
  return attachmentAccessURL(base, forceDownload)
}

/** 构造代码仓库浏览单文件的直链（用于图片预览或原文件下载，自动注入鉴权参数）。 */
export function repoFileAccessURL(
  repoId: string,
  ref: string,
  filePath: string,
  forceDownload = false,
): string {
  const qs = new URLSearchParams()
  qs.set('repo_id', repoId)
  if (ref) qs.set('ref', ref)
  qs.set('path', filePath)
  const base = `/api/v1/repos/browse/file?${qs.toString()}`
  return attachmentAccessURL(base, forceDownload)
}

/**
 * 底层统一请求封装：
 * 1. 自动注入 `Bearer Token` 与 JSON `Content-Type`（跳过 `FormData` 上传以保留 multipart boundary）；
 * 2. 透传 `init.signal` 以支持 `AbortController` 竞态取消（如快速切换任务详情）；
 * 3. 非 2xx 响应解析后端 `{ error: { code, message }, issues }` 并抛出 `APIError`。
 */
async function request<T>(path: string, init: RequestInit = {}): Promise<T> {
  const headers = new Headers(init.headers)
  const token = getSavedToken()
  if (token) {
    headers.set('Authorization', `Bearer ${token}`)
  }
  if (init.body && !(init.body instanceof FormData) && !headers.has('Content-Type')) {
    headers.set('Content-Type', 'application/json')
  }

  const resp = await fetch(path, { ...init, headers })
  const text = await resp.text()
  const payload = text ? JSON.parse(text) : {}
  if (!resp.ok) {
    const errObj = payload?.error
    const msg =
      (typeof errObj === 'object' ? errObj?.message : '') ||
      payload?.detail ||
      `请求失败 (${resp.status})`
    const code =
      (typeof errObj === 'object' ? errObj?.code : typeof errObj === 'string' ? errObj : '') ||
      'request_failed'
    const apiErr = new APIError(resp.status, code, msg) as APIError & {
      issues?: WorkflowValidationIssue[]
    }
    if (Array.isArray(payload?.issues)) {
      apiErr.issues = payload.issues
    }
    throw apiErr
  }
  return payload as T
}

export const api = {
  // --- 系统配置、组件健康态、星轨快照与全局检索 ---
  getConfig: () => request<AppConfig>('/api/v1/config'),
  updateConfig: (cfg: AppConfig) =>
    request<AppConfig>('/api/v1/config', {
      method: 'PUT',
      body: JSON.stringify(cfg),
    }),
  updateSystemConfig: (patch: {
    server?: AppConfig['server']
    storage?: AppConfig['storage']
    workflow?: AppConfig['workflow']
    orbit?: AppConfig['orbit']
    progress_digest?: AppConfig['progress_digest']
    auto_triage?: AppConfig['auto_triage']
    workflow_template_sync?: AppConfig['workflow_template_sync']
    retention?: AppConfig['retention']
  }) =>
    request<AppConfig>('/api/v1/config/system', {
      method: 'PATCH',
      body: JSON.stringify(patch),
    }),
  updateComponentConfig: (
    kind: string,
    body: {
      git?: AppConfig['git']
      slots?: AppConfig['components']['code_hosts']
      mcp?: AppConfig['components']['mcp']
      runner?: AppConfig['components']['runner']
    },
  ) =>
    request<AppConfig>(`/api/v1/config/components/${encodeURIComponent(kind)}`, {
      method: 'PUT',
      body: JSON.stringify(body),
    }),
  listComponents: () => request<{ components: ComponentStatus[] }>('/api/v1/components'),
  orbitSnapshot: () => request<OrbitSnapshot>('/api/v1/system/orbit'),
  getStorageStats: () => request<StorageStats>('/api/v1/system/storage-stats'),
  previewRetentionCleanup: () =>
    request<RetentionCleanupReport>('/api/v1/system/cleanup/preview', { method: 'POST' }),
  runRetentionCleanup: () =>
    request<RetentionCleanupReport>('/api/v1/system/cleanup/run', { method: 'POST' }),
  globalSearch: (q: string, limit = 6) => {
    const qs = new URLSearchParams()
    qs.set('q', q)
    qs.set('limit', String(limit))
    return request<GlobalSearchResult>(`/api/v1/search?${qs.toString()}`)
  },

  // --- 任务台账、子任务、实时态势、进展与附件上传 ---
  listTasks: (params?: { status?: string; q?: string; include_archived?: boolean }) => {
    const qs = new URLSearchParams()
    if (params?.status) qs.set('status', params.status)
    if (params?.q) qs.set('q', params.q)
    if (params?.include_archived) qs.set('include_archived', '1')
    const suffix = qs.toString() ? `?${qs.toString()}` : ''
    return request<{ tasks: Task[] }>(`/api/v1/tasks${suffix}`)
  },
  createTask: (body: Partial<Task>) =>
    request<Task>('/api/v1/tasks', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  getTaskDetail: (id: string, signal?: AbortSignal) =>
    request<TaskDetail>(`/api/v1/tasks/${id}`, { signal }),
  updateTask: (id: string, patch: Partial<Task>) =>
    request<Task>(`/api/v1/tasks/${id}`, {
      method: 'PATCH',
      body: JSON.stringify(patch),
    }),
  deleteTask: (id: string) =>
    request<{ deleted: boolean }>(`/api/v1/tasks/${id}`, { method: 'DELETE' }),

  listTaskSubtasks: (taskId: string) =>
    request<{ subtasks: TaskSubtask[] }>(`/api/v1/tasks/${taskId}/subtasks`),
  createTaskSubtask: (
    taskId: string,
    body: {
      title: string
      category?: string
      status?: string
      detail?: string
      source_ref?: Record<string, string>
      sort_order?: number
    },
  ) =>
    request<TaskSubtask>(`/api/v1/tasks/${taskId}/subtasks`, {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  updateTaskSubtask: (
    taskId: string,
    subtaskId: string,
    body: {
      title?: string
      category?: string
      status?: string
      detail?: string
      source_ref?: Record<string, string>
      sort_order?: number
    },
  ) =>
    request<TaskSubtask>(`/api/v1/tasks/${taskId}/subtasks/${subtaskId}`, {
      method: 'PATCH',
      body: JSON.stringify(body),
    }),
  deleteTaskSubtask: (taskId: string, subtaskId: string) =>
    request<{ deleted: boolean }>(`/api/v1/tasks/${taskId}/subtasks/${subtaskId}`, {
      method: 'DELETE',
    }),
  refreshTaskLiveState: (taskId: string, body?: { force?: boolean; reason?: string }) =>
    request<RefreshLiveStateResult>(`/api/v1/tasks/${taskId}/live-state/refresh`, {
      method: 'POST',
      body: JSON.stringify(body || { force: true, reason: 'manual' }),
    }),
  runAutoTriage: (force = false) =>
    request<AutoTriageCycleResult>('/api/v1/tasks/auto-triage', {
      method: 'POST',
      body: JSON.stringify({ force }),
    }),

  addProgress: (
    taskId: string,
    body: { title: string; body: string; occurred_on: string; source?: string },
  ) =>
    request<ProgressEntry>(`/api/v1/tasks/${taskId}/progress`, {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  updateProgress: (
    taskId: string,
    progressId: string,
    body: { title?: string; body?: string; occurred_on?: string },
  ) =>
    request<ProgressEntry>(`/api/v1/tasks/${taskId}/progress/${progressId}`, {
      method: 'PATCH',
      body: JSON.stringify(body),
    }),
  digestTaskProgress: (
    taskId: string,
    body?: { date?: string; force?: boolean; reason?: string },
  ) =>
    request<import('../types/models').DigestTaskProgressResult>(`/api/v1/tasks/${taskId}/progress/digest`, {
      method: 'POST',
      body: JSON.stringify(body || { force: true, reason: 'manual' }),
    }),
  deleteProgress: (taskId: string, progressId: string) =>
    request<{ deleted: boolean }>(`/api/v1/tasks/${taskId}/progress/${progressId}`, {
      method: 'DELETE',
    }),

  /** 以 `multipart/form-data` 上传任务或进展附件。 */
  uploadAttachment: (taskId: string, file: File, progressId?: string) => {
    const fd = new FormData()
    fd.append('file', file)
    if (progressId) fd.append('progress_id', progressId)
    return request<Attachment>(`/api/v1/tasks/${taskId}/attachments`, {
      method: 'POST',
      body: fd,
    })
  },
  deleteAttachment: (taskId: string, attachmentId: string) =>
    request<{ deleted: boolean }>(`/api/v1/tasks/${taskId}/attachments/${attachmentId}`, {
      method: 'DELETE',
    }),

  // --- 任务关联仓库、本地提交候选与 Rebase 归并 ---
  bindRepo: (
    taskId: string,
    body: {
      workstation_id?: string
      repo_name: string
      repo_path: string
      branch_name: string
      remote_url?: string
    },
  ) =>
    request<RepoBinding>(`/api/v1/tasks/${taskId}/repos`, {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  unbindRepo: (taskId: string, repoId: string) =>
    request<{ deleted: boolean }>(`/api/v1/tasks/${taskId}/repos/${repoId}`, {
      method: 'DELETE',
    }),

  commitCandidates: (taskId: string, limit = 50) =>
    request<{ candidates: CommitCandidate[]; warnings: string[] }>(
      `/api/v1/tasks/${taskId}/commits/candidates?limit=${limit}`,
    ),
  bindCommits: (
    taskId: string,
    commits: Array<Partial<CommitCandidate> & { source?: string }>,
  ) =>
    request<{ bound: CommitLink[]; skipped: string[] }>(`/api/v1/tasks/${taskId}/commits`, {
      method: 'POST',
      body: JSON.stringify({ commits }),
    }),
  unbindCommit: (taskId: string, commitId: string) =>
    request<{ deleted: boolean }>(`/api/v1/tasks/${taskId}/commits/${commitId}`, {
      method: 'DELETE',
    }),
  reconcileRebases: (taskId: string) =>
    request<ReconcileResult>(`/api/v1/tasks/${taskId}/commits/reconcile`, {
      method: 'POST',
    }),

  // --- 外部系统连接（GitLab / GitHub / Jira）与远端关联 ---
  listConnections: (kind?: string) => {
    const suffix = kind ? `?kind=${encodeURIComponent(kind)}` : ''
    return request<{ connections: IntegrationConnection[] }>(
      `/api/v1/integrations/connections${suffix}`,
    )
  },
  createConnection: (body: {
    kind: string
    driver: string
    name: string
    base_url: string
    auth_type: string
    username?: string
    secret?: string
    options?: Record<string, string>
    enabled?: boolean
  }) =>
    request<IntegrationConnection>('/api/v1/integrations/connections', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  updateConnection: (
    id: string,
    patch: {
      name?: string
      base_url?: string
      auth_type?: string
      username?: string
      secret?: string
      options?: Record<string, string>
      enabled?: boolean
    },
  ) =>
    request<IntegrationConnection>(`/api/v1/integrations/connections/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify(patch),
    }),
  deleteConnection: (id: string) =>
    request<{ deleted: boolean }>(`/api/v1/integrations/connections/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),
  testConnectionDraft: (body: {
    connection_id?: string
    kind: string
    driver: string
    name?: string
    base_url: string
    auth_type: string
    username?: string
    secret?: string
  }) =>
    request<ConnectionTestResult>('/api/v1/integrations/connections/test', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  testConnection: (id: string) =>
    request<ConnectionTestResult>(
      `/api/v1/integrations/connections/${encodeURIComponent(id)}/test`,
      { method: 'POST' },
    ),

  gitlabProjects: (connId: string, q?: string) => {
    const suffix = q ? `?q=${encodeURIComponent(q)}` : ''
    return request<{ projects: CodeHostProject[] }>(
      `/api/v1/integrations/connections/${encodeURIComponent(connId)}/codehost/projects${suffix}`,
    )
  },
  gitlabMRs: (
    connId: string,
    params?: { project?: string; scope?: string; state?: string; q?: string },
  ) => {
    const qs = new URLSearchParams()
    if (params?.project) qs.set('project', params.project)
    if (params?.scope) qs.set('scope', params.scope)
    if (params?.state) qs.set('state', params.state)
    if (params?.q) qs.set('q', params.q)
    const suffix = qs.toString() ? `?${qs.toString()}` : ''
    return request<{ merge_requests: CodeHostMR[] }>(
      `/api/v1/integrations/connections/${encodeURIComponent(connId)}/codehost/mrs${suffix}`,
    )
  },
  gitlabCommits: (connId: string, project: string, branch: string) => {
    const qs = new URLSearchParams({ project, branch })
    return request<{ commits: CodeHostRemoteCommit[] }>(
      `/api/v1/integrations/connections/${encodeURIComponent(connId)}/codehost/commits?${qs.toString()}`,
    )
  },
  codeHostBranches: (connId: string, project: string, search?: string, limit?: number) => {
    const qs = new URLSearchParams({ project })
    if (search && search.trim()) qs.set('search', search.trim())
    if (limit && limit > 0) qs.set('limit', String(limit))
    return request<{ branches: string[] }>(
      `/api/v1/integrations/connections/${encodeURIComponent(connId)}/codehost/branches?${qs.toString()}`,
    )
  },
  jiraIssues: (
    connId: string,
    params?: { project?: string; statuses?: string; assignee?: string; q?: string },
  ) => {
    const qs = new URLSearchParams()
    if (params?.project) qs.set('project', params.project)
    if (params?.statuses) qs.set('statuses', params.statuses)
    if (params?.assignee) qs.set('assignee', params.assignee)
    if (params?.q) qs.set('q', params.q)
    const suffix = qs.toString() ? `?${qs.toString()}` : ''
    return request<{ issues: TrackedIssueWithFollowup[] }>(
      `/api/v1/integrations/connections/${encodeURIComponent(connId)}/jira/issues${suffix}`,
    )
  },
  getIssueDetail: (key: string, connectionId?: string) => {
    const qs = new URLSearchParams({ key })
    if (connectionId) qs.set('connection_id', connectionId)
    return request<IssueDetail>(`/api/v1/integrations/issues/detail?${qs.toString()}`)
  },

  // --- 外部 Wiki（Confluence）在线检索与读写 ---
  listWikiSpaces: (connectionId?: string, limit = 200) => {
    const qs = new URLSearchParams({ limit: String(limit) })
    if (connectionId) qs.set('connection_id', connectionId)
    return request<{ spaces: WikiSpace[] }>(`/api/v1/wiki/spaces?${qs.toString()}`)
  },
  searchWikiPages: (query: string, opts?: { connectionId?: string; spaceKey?: string; limit?: number }) => {
    const qs = new URLSearchParams({ q: query, limit: String(opts?.limit || 20) })
    if (opts?.connectionId) qs.set('connection_id', opts.connectionId)
    if (opts?.spaceKey) qs.set('space_key', opts.spaceKey)
    return request<{ pages: WikiPageSummary[] }>(`/api/v1/wiki/search?${qs.toString()}`)
  },
  getWikiPage: (pageIdOrUrl: string, connectionId?: string) => {
    const qs = new URLSearchParams({ page_id: pageIdOrUrl })
    if (connectionId) qs.set('connection_id', connectionId)
    return request<WikiPage>(`/api/v1/wiki/page?${qs.toString()}`)
  },
  createWikiPage: (body: {
    connection_id?: string
    space_key: string
    parent_page_id?: string
    title: string
    content: string
    content_format?: 'markdown' | 'storage'
  }) =>
    request<WikiPage>('/api/v1/wiki/pages', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  updateWikiPage: (
    pageId: string,
    body: {
      connection_id?: string
      title?: string
      content: string
      content_format?: 'markdown' | 'storage'
      expected_version: number
      version_message?: string
      force_overwrite_macros?: boolean
    },
  ) =>
    request<WikiPage>(`/api/v1/wiki/pages/${encodeURIComponent(pageId)}`, {
      method: 'PUT',
      body: JSON.stringify(body),
    }),

  listFollowups: (params?: { connection_id?: string; local_state?: string }) => {
    const qs = new URLSearchParams()
    if (params?.connection_id) qs.set('connection_id', params.connection_id)
    if (params?.local_state) qs.set('local_state', params.local_state)
    const suffix = qs.toString() ? `?${qs.toString()}` : ''
    return request<{ followups: IssueFollowup[] }>(`/api/v1/integrations/followups${suffix}`)
  },
  setFollowup: (body: {
    connection_id: string
    issue_key: string
    title?: string
    web_url?: string
    remote_state?: string
    local_state: string
    reason?: string
  }) =>
    request<IssueFollowup>('/api/v1/integrations/followups', {
      method: 'PUT',
      body: JSON.stringify(body),
    }),

  linkRemote: (
    taskId: string,
    body: {
      connection_id?: string
      remote_kind: 'issue' | 'merge_request' | 'wiki_page'
      remote_key: string
      title?: string
      remote_state?: string
      web_url?: string
    },
  ) =>
    request<RemoteLink>(`/api/v1/tasks/${encodeURIComponent(taskId)}/remote-links`, {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  unlinkRemote: (taskId: string, linkId: string) =>
    request<{ deleted: boolean }>(
      `/api/v1/tasks/${encodeURIComponent(taskId)}/remote-links/${encodeURIComponent(linkId)}`,
      { method: 'DELETE' },
    ),
  syncTaskRemoteLinks: (taskId: string, discoverMRs = true) =>
    request<{
      remote_links: RemoteLink[]
      issues_updated: number
      mrs_updated: number
      mrs_discovered: number
      wikis_updated?: number
      warnings?: string[]
    }>(`/api/v1/tasks/${encodeURIComponent(taskId)}/remote-links/sync`, {
      method: 'POST',
      body: JSON.stringify({ discover_mrs: discoverMRs }),
    }),
  autoLinkTask: (taskId: string) =>
    request<AutoLinkTaskResult>(`/api/v1/tasks/${encodeURIComponent(taskId)}/auto-link`, {
      method: 'POST',
      body: '{}',
    }),
  runAutoLinkCycle: () =>
    request<AutoLinkCycleResult>('/api/v1/tasks/auto-sync', {
      method: 'POST',
      body: '{}',
    }),

  // --- 多源知识库管理、文档读写、图谱与 FTS5 全文检索 ---
  listKnowledgeBases: () =>
    request<{ knowledge_bases: KnowledgeBase[] }>('/api/v1/knowledge/bases'),
  createKnowledgeBase: (body: {
    name: string
    source_type: 'local_dir' | 'remote_git' | 'wiki'
    location: string
    branch?: string
    secret?: string
    readonly?: boolean
  }) =>
    request<KnowledgeBase>('/api/v1/knowledge/bases', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  deleteKnowledgeBase: (id: string) =>
    request<{ deleted: boolean }>(`/api/v1/knowledge/bases/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),
  syncKnowledgeBase: (id: string) =>
    request<KnowledgeBase>(`/api/v1/knowledge/bases/${encodeURIComponent(id)}/sync`, {
      method: 'POST',
    }),
  listKnowledgeDocs: (kbId: string) =>
    request<{ docs: KnowledgeDoc[] }>(`/api/v1/knowledge/bases/${encodeURIComponent(kbId)}/docs`),
  getKnowledgeGraph: (kbId: string) =>
    request<KnowledgeGraph>(`/api/v1/knowledge/bases/${encodeURIComponent(kbId)}/graph`),
  readKnowledgeDoc: (kbId: string, path: string) =>
    request<KnowledgeDocContent>(
      `/api/v1/knowledge/bases/${encodeURIComponent(kbId)}/doc?path=${encodeURIComponent(path)}`,
    ),
  saveKnowledgeDoc: (kbId: string, path: string, content: string) =>
    request<KnowledgeDocContent>(`/api/v1/knowledge/bases/${encodeURIComponent(kbId)}/doc`, {
      method: 'PUT',
      body: JSON.stringify({ path, content }),
    }),
  searchKnowledge: (q: string, kbId?: string, limit = 30) => {
    const qs = new URLSearchParams({ q, limit: String(limit) })
    if (kbId) qs.set('kb_id', kbId)
    return request<{ hits: KnowledgeSearchHit[] }>(`/api/v1/knowledge/search?${qs.toString()}`)
  },

  // --- 工作站节点、Agent 对话同步与通用 MCP 网关 ---
  listWorkstations: () =>
    request<{ workstations: WorkstationSummary[] }>('/api/v1/workstations'),
  createWorkstation: (body: { id?: string; name?: string; mode: 'local_direct' | 'remote_push' }) =>
    request<WorkstationSummary>('/api/v1/workstations', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  deleteWorkstation: (id: string) =>
    request<{ deleted: boolean }>(`/api/v1/workstations/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),
  syncLocalWorkstation: (id: string, sources?: string[]) =>
    request<WorkstationSyncResult>(`/api/v1/workstations/${encodeURIComponent(id)}/sync`, {
      method: 'POST',
      body: JSON.stringify(sources && sources.length > 0 ? { sources } : {}),
    }),
  createWorkstationSource: (
    wsId: string,
    body: {
      driver: 'codex' | 'antigravity'
      name?: string
      base_dir?: string
      enabled?: boolean
      redact_secrets?: boolean
      max_threads?: number
    },
  ) =>
    request<WorkstationAgentSource>(
      `/api/v1/workstations/${encodeURIComponent(wsId)}/sources`,
      {
        method: 'POST',
        body: JSON.stringify(body),
      },
    ),
  updateWorkstationSource: (
    wsId: string,
    sourceId: string,
    body: {
      driver?: 'codex' | 'antigravity'
      name?: string
      base_dir?: string
      enabled?: boolean
      redact_secrets?: boolean
      max_threads?: number
    },
  ) =>
    request<WorkstationAgentSource>(
      `/api/v1/workstations/${encodeURIComponent(wsId)}/sources/${encodeURIComponent(sourceId)}`,
      {
        method: 'PATCH',
        body: JSON.stringify(body),
      },
    ),
  deleteWorkstationSource: (wsId: string, sourceId: string) =>
    request<{ deleted: boolean }>(
      `/api/v1/workstations/${encodeURIComponent(wsId)}/sources/${encodeURIComponent(sourceId)}`,
      { method: 'DELETE' },
    ),
  listAgentThreads: (params?: {
    workstation_id?: string
    source?: string
    q?: string
    ignored?: 'exclude' | 'only' | 'all'
    unlinked_only?: boolean
    limit?: number
  }) => {
    const qs = new URLSearchParams()
    if (params?.workstation_id) qs.set('workstation_id', params.workstation_id)
    if (params?.source) qs.set('source', params.source)
    if (params?.q) qs.set('q', params.q)
    if (params?.ignored) qs.set('ignored', params.ignored)
    if (params?.unlinked_only) qs.set('unlinked_only', '1')
    if (params?.limit) qs.set('limit', String(params.limit))
    const suffix = qs.toString() ? `?${qs.toString()}` : ''
    return request<{ items: AgentThread[] }>(`/api/v1/agents/threads${suffix}`)
  },
  batchAgentThreadAction: (body: {
    action: 'ignore' | 'link' | 'reconcile'
    thread_ids?: string[]
    task_id?: string
  }) =>
    request<{ action: string; processed: number; reconciled?: number }>('/api/v1/agents/threads/batch', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  getAgentThread: (id: string) =>
    request<AgentThreadDetail>(`/api/v1/agents/threads/${encodeURIComponent(id)}`),
  ignoreAgentThread: (id: string) =>
    request<{ ignored: boolean }>(`/api/v1/agents/threads/${encodeURIComponent(id)}/ignore`, {
      method: 'POST',
    }),
  restoreAgentThread: (id: string) =>
    request<{ restored: boolean }>(`/api/v1/agents/threads/${encodeURIComponent(id)}/restore`, {
      method: 'POST',
    }),
  syncLocalAgents: (slotId?: string) =>
    request<WorkstationSyncResult>('/api/v1/agents/sync/local', {
      method: 'POST',
      body: JSON.stringify(slotId ? { slot_id: slotId } : {}),
    }),
  linkTaskAgentThread: (taskId: string, threadId: string) =>
    request<{ linked: boolean; task_id: string; thread_id: string }>(
      `/api/v1/tasks/${encodeURIComponent(taskId)}/agent-threads`,
      {
        method: 'POST',
        body: JSON.stringify({ thread_id: threadId }),
      },
    ),
  unlinkTaskAgentThread: (taskId: string, threadId: string) =>
    request<{ deleted: boolean }>(
      `/api/v1/tasks/${encodeURIComponent(taskId)}/agent-threads/${encodeURIComponent(threadId)}`,
      { method: 'DELETE' },
    ),
  listMCPTools: () => request<MCPToolsResponse>('/api/v1/mcp/tools'),
  listMCPClients: () => request<{ clients: MCPClient[] }>('/api/v1/mcp/clients'),
  createMCPClient: (body: { name: string; allow_write?: boolean; enabled?: boolean }) =>
    request<MCPClientCreated>('/api/v1/mcp/clients', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  updateMCPClient: (
    id: string,
    body: { name?: string; allow_write?: boolean; enabled?: boolean },
  ) =>
    request<MCPClient>(`/api/v1/mcp/clients/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify(body),
    }),
  rotateMCPClientToken: (id: string) =>
    request<MCPClientCreated>(`/api/v1/mcp/clients/${encodeURIComponent(id)}/rotate`, {
      method: 'POST',
    }),
  deleteMCPClient: (id: string) =>
    request<{ deleted: boolean }>(`/api/v1/mcp/clients/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  // --- 多模型路由（LLM）、工作报告引擎、聊天机器人与 Outbox 投递 ---
  listLLMProfiles: () => request<{ profiles: LLMProfile[] }>('/api/v1/llm/profiles'),
  createLLMProfile: (body: {
    name: string
    driver: string
    base_url?: string
    model?: string
    secret?: string
    command_template?: string
    timeout_sec?: number
    temperature?: number
    max_tokens?: number
    supports_tools?: boolean
    enabled?: boolean
  }) =>
    request<LLMProfile>('/api/v1/llm/profiles', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  updateLLMProfile: (
    id: string,
    body: Partial<{
      name: string
      driver: string
      base_url: string
      model: string
      secret: string
      command_template: string
      timeout_sec: number
      temperature: number
      max_tokens: number
      supports_tools: boolean
      enabled: boolean
    }>,
  ) =>
    request<LLMProfile>(`/api/v1/llm/profiles/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify(body),
    }),
  deleteLLMProfile: (id: string) =>
    request<{ deleted: boolean }>(`/api/v1/llm/profiles/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),
  testLLMProfile: (id: string, prompt?: string) =>
    request<LLMTestResult>(`/api/v1/llm/profiles/${encodeURIComponent(id)}/test`, {
      method: 'POST',
      body: JSON.stringify(prompt ? { prompt } : {}),
    }),
  listLLMRoutes: () => request<{ routes: LLMRoute[] }>('/api/v1/llm/routes'),
  updateLLMRoutes: (routes: LLMRoute[]) =>
    request<{ routes: LLMRoute[] }>('/api/v1/llm/routes', {
      method: 'PUT',
      body: JSON.stringify({ routes }),
    }),

  listReportConfigs: () => request<{ configs: ReportConfig[] }>('/api/v1/reports/configs'),
  createReportConfig: (body: {
    name: string
    period_type: string
    period_rule?: import('../types/models').ReportPeriodRule | null
    sources: string[]
    exclude_task_ids?: string[]
    exclude_tags?: string[]
    template?: string
    llm_profile_id?: string
    verify_facts?: boolean
    cron_expr?: string
    bot_role?: string
    enabled?: boolean
  }) =>
    request<ReportConfig>('/api/v1/reports/configs', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  updateReportConfig: (id: string, body: Record<string, unknown>) =>
    request<ReportConfig>(`/api/v1/reports/configs/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify(body),
    }),
  deleteReportConfig: (id: string) =>
    request<{ deleted: boolean }>(`/api/v1/reports/configs/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),
  generateReport: (body: {
    config_id?: string
    title?: string
    period_start?: string
    period_end?: string
    sources?: string[]
    template?: string
    llm_profile_id?: string
    verify_facts?: boolean
    dispatch_bot_role?: string
  }) =>
    request<ReportSnapshot>('/api/v1/reports/generate', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  startReportJob: (body: {
    config_id?: string
    title?: string
    trigger?: string
    period_start?: string
    period_end?: string
    sources?: string[]
    template?: string
    llm_profile_id?: string
    verify_facts?: boolean
    dispatch_bot_role?: string
  }) =>
    request<import('../types/models').ReportGenerationJob>('/api/v1/reports/jobs', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  listReportJobs: (limit = 15) =>
    request<{ jobs: import('../types/models').ReportGenerationJob[] }>(
      `/api/v1/reports/jobs?limit=${limit}`,
    ),
  cancelReportJob: (id: string) =>
    request<import('../types/models').ReportGenerationJob>(
      `/api/v1/reports/jobs/${encodeURIComponent(id)}/cancel`,
      { method: 'POST' },
    ),
  listReportSnapshots: (configId?: string, limit = 30) => {
    const qs = new URLSearchParams({ limit: String(limit) })
    if (configId) qs.set('config_id', configId)
    return request<{ snapshots: ReportSnapshot[] }>(`/api/v1/reports/snapshots?${qs.toString()}`)
  },
  deleteReportSnapshot: (id: string) =>
    request<{ deleted: boolean }>(`/api/v1/reports/snapshots/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),
  updateReportSnapshot: (
    id: string,
    body: {
      title?: string
      rendered_md?: string
      approve_fact_check?: boolean
      dispatch_after_approve?: boolean
      bot_id?: string
      role?: string
      target?: string
    },
  ) =>
    request<{ snapshot: ReportSnapshot; dispatched: number; messages: OutboxMessage[] }>(
      `/api/v1/reports/snapshots/${encodeURIComponent(id)}`,
      { method: 'PATCH', body: JSON.stringify(body) },
    ),
  dispatchReportSnapshot: (id: string, body: { bot_id?: string; role?: string; target?: string }) =>
    request<{ queued: number; messages: OutboxMessage[] }>(
      `/api/v1/reports/snapshots/${encodeURIComponent(id)}/dispatch`,
      { method: 'POST', body: JSON.stringify(body) },
    ),

  listBots: () => request<{ bots: BotInstance[] }>('/api/v1/bots'),
  createBot: (body: {
    name: string
    driver: string
    secret?: string
    roles: string[]
    options?: Record<string, string>
    enabled?: boolean
  }) =>
    request<BotInstance>('/api/v1/bots', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  updateBot: (id: string, body: Record<string, unknown>) =>
    request<BotInstance>(`/api/v1/bots/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify(body),
    }),
  deleteBot: (id: string) =>
    request<{ deleted: boolean }>(`/api/v1/bots/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),
  testBot: (id: string, body?: { target?: string; message?: string }) =>
    request<OutboxMessage>(`/api/v1/bots/${encodeURIComponent(id)}/test`, {
      method: 'POST',
      body: JSON.stringify(body || {}),
    }),
  sendBotInbound: (id: string, sender: string, text: string) =>
    request<BotInboundResult>(`/api/v1/bots/${encodeURIComponent(id)}/inbound`, {
      method: 'POST',
      body: JSON.stringify({ sender, text }),
    }),

  listBotRoutes: () => request<{ routes: BotRoute[] }>('/api/v1/bots/routes'),
  createBotRoute: (body: {
    bot_id?: string
    name: string
    role?: string
    event_kind: string
    cron_expr?: string
    filter?: Record<string, string>
    enabled?: boolean
  }) =>
    request<BotRoute>('/api/v1/bots/routes', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  updateBotRoute: (id: string, body: Record<string, unknown>) =>
    request<BotRoute>(`/api/v1/bots/routes/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify(body),
    }),
  deleteBotRoute: (id: string) =>
    request<{ deleted: boolean }>(`/api/v1/bots/routes/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),
  triggerBotRoute: (id: string) =>
    request<{ queued: number; messages: OutboxMessage[] }>(
      `/api/v1/bots/routes/${encodeURIComponent(id)}/trigger`,
      { method: 'POST' },
    ),

  listOutbox: (status?: string, limit = 60) => {
    const qs = new URLSearchParams({ limit: String(limit) })
    if (status) qs.set('status', status)
    return request<{ messages: OutboxMessage[] }>(`/api/v1/bots/outbox?${qs.toString()}`)
  },
  flushOutbox: () => request<OutboxFlushResult>('/api/v1/bots/outbox/flush', { method: 'POST' }),
  retryOutbox: (id: string) =>
    request<OutboxFlushResult>(`/api/v1/bots/outbox/${encodeURIComponent(id)}/retry`, {
      method: 'POST',
    }),
  deleteOutbox: (id: string) =>
    request<{ deleted: boolean }>(`/api/v1/bots/outbox/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  // --- 自主执行引擎（AutoRun）、工作流模板（DAG/契约）、定时任务与外部编排器 ---
  listWorkflowTemplates: () =>
    request<{ templates: WorkflowTemplate[] }>('/api/v1/runner/templates'),
  createWorkflowTemplate: (body: Record<string, unknown>) =>
    request<WorkflowTemplate>('/api/v1/runner/templates', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  updateWorkflowTemplate: (id: string, body: Record<string, unknown>) =>
    request<WorkflowTemplate>(`/api/v1/runner/templates/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify(body),
    }),
  deleteWorkflowTemplate: (id: string) =>
    request<{ deleted: boolean }>(`/api/v1/runner/templates/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),
  resetWorkflowTemplate: (id: string) =>
    request<WorkflowTemplate>(`/api/v1/runner/templates/${encodeURIComponent(id)}/reset`, {
      method: 'POST',
    }),
  syncKBWorkflowTemplates: (syncKBFirst = true) =>
    request<KBWorkflowTemplateSyncResult>('/api/v1/runner/templates/sync-kb', {
      method: 'POST',
      body: JSON.stringify({ sync_kb_first: syncKBFirst }),
    }),
  renderWorkflowTemplate: (
    id: string,
    body: {
      target: string
      inputs: Record<string, unknown>
      title_override?: string
      allow_unverified?: boolean
    },
  ) =>
    request<{ rendered: RenderedWorkflowSpec; issues: WorkflowValidationIssue[] }>(
      `/api/v1/runner/templates/${encodeURIComponent(id)}/render`,
      {
        method: 'POST',
        body: JSON.stringify(body),
      },
    ),
  dispatchWorkflowToOrchestrator: (
    id: string,
    body: {
      inputs: Record<string, unknown>
      batch_items?: Record<string, unknown>[]
      title_override?: string
      connection_id?: string
      workspace?: string
      assignee_agent?: string
      parent_issue?: string
      project?: string
      priority?: string
      status?: string
      task_id?: string
    },
  ) =>
    request<DispatchOrchestratorTaskResult>(
      `/api/v1/runner/templates/${encodeURIComponent(id)}/dispatch-orchestrator`,
      {
        method: 'POST',
        body: JSON.stringify(body),
      },
    ),
  createAutoRunFromTemplate: (
    id: string,
    body: {
      inputs: Record<string, unknown>
      batch_items?: Record<string, unknown>[]
      batch_mode?: 'parallel' | 'serial'
      title_override?: string
      task_id?: string
      runner_id?: string
      workstation_id?: string
      repo_path?: string
      base_branch?: string
      schedule_mode?: string
      schedule_window?: string
      scheduled_at?: string
      cron_expr?: string
      schedule_name?: string
      overlap_policy?: string
    },
  ) =>
    request<CreateAutoRunFromTemplateResult>(
      `/api/v1/runner/templates/${encodeURIComponent(id)}/create-run`,
      {
        method: 'POST',
        body: JSON.stringify(body),
      },
    ),
  listOrchestratorTargets: (connectionId?: string) => {
    const qs = connectionId ? `?connection_id=${encodeURIComponent(connectionId)}` : ''
    return request<{ orchestrators: OrchestratorConnectionTargets[] }>(
      `/api/v1/orchestrators/targets${qs}`,
    )
  },

  listAgentRunners: () =>
    request<{ runners: AgentRunner[] }>('/api/v1/runner/agents'),
  createAgentRunner: (body: Record<string, unknown>) =>
    request<AgentRunner>('/api/v1/runner/agents', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  updateAgentRunner: (id: string, body: Record<string, unknown>) =>
    request<AgentRunner>(`/api/v1/runner/agents/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify(body),
    }),
  deleteAgentRunner: (id: string) =>
    request<{ deleted: boolean }>(`/api/v1/runner/agents/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),
  checkAgentRunner: (id: string, probeModel = false) =>
    request<RunnerHealthCheckResult>(
      `/api/v1/runner/agents/${encodeURIComponent(id)}/check${probeModel ? '?probe_model=1' : ''}`,
      { method: 'POST' },
    ),
  fixAgentRunner: (id: string, action: string) =>
    request<{ runner: AgentRunner; check: RunnerHealthCheckResult }>(
      `/api/v1/runner/agents/${encodeURIComponent(id)}/fix`,
      {
        method: 'POST',
        body: JSON.stringify({ action }),
      },
    ),
  preflightAutoRun: (body: {
    runner_id?: string
    workspace_mode?: string
    repos?: { repo_name: string; repo_path: string; base_branch?: string }[]
    repo_path?: string
    goal?: string
    description?: string
    steps?: WorkflowStep[]
  }) =>
    request<RunPreflightResult>('/api/v1/runner/preflight', {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  getRunnerMetrics: (windowDays = 0) => {
    const qs = windowDays > 0 ? `?window_days=${encodeURIComponent(String(windowDays))}` : ''
    return request<RunnerMetricsSummary>(`/api/v1/runner/metrics${qs}`)
  },
  listAutoRuns: (params?: { task_id?: string; status?: string; limit?: number }) => {
    const qs = new URLSearchParams()
    if (params?.task_id) qs.set('task_id', params.task_id)
    if (params?.status) qs.set('status', params.status)
    if (params?.limit) qs.set('limit', String(params.limit))
    const suffix = qs.toString() ? `?${qs.toString()}` : ''
    return request<{ runs: AutoRun[] }>(`/api/v1/runner/runs${suffix}`)
  },
  enqueueAutoRun: (body: Record<string, unknown>) =>
    request<AutoRunDetail>('/api/v1/runner/runs', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  enqueueAutoRunBatch: (body: Record<string, unknown>) =>
    request<{ batch_id: string; runs: AutoRunDetail[] }>('/api/v1/runner/runs/batch', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  cancelAutoRunBatch: (batchId: string) =>
    request<{ batch_id: string; canceled: number }>(
      `/api/v1/runner/batches/${encodeURIComponent(batchId)}/cancel`,
      { method: 'POST' },
    ),
  deleteAutoRunBatch: (batchId: string) =>
    request<{ batch_id: string; deleted: number }>(
      `/api/v1/runner/batches/${encodeURIComponent(batchId)}`,
      { method: 'DELETE' },
    ),
  updateAutoRun: (id: string, body: Record<string, unknown>) =>
    request<AutoRunDetail>(`/api/v1/runner/runs/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify(body),
    }),
  getAutoRun: (id: string) =>
    request<AutoRunDetail>(`/api/v1/runner/runs/${encodeURIComponent(id)}`),
  deleteAutoRun: (id: string) =>
    request<{ id: string; deleted: boolean }>(
      `/api/v1/runner/runs/${encodeURIComponent(id)}`,
      { method: 'DELETE' },
    ),
  startAutoRun: (id: string, sync = false) =>
    request<AutoRunDetail | { started: boolean; run_id: string }>(
      `/api/v1/runner/runs/${encodeURIComponent(id)}/start${sync ? '?sync=1' : ''}`,
      { method: 'POST' },
    ),
  cancelAutoRun: (id: string) =>
    request<AutoRun>(`/api/v1/runner/runs/${encodeURIComponent(id)}/cancel`, {
      method: 'POST',
    }),
  resumeAutoRun: (id: string, body?: { runner_id?: string; guidance?: string }) =>
    request<AutoRunDetail>(`/api/v1/runner/runs/${encodeURIComponent(id)}/resume`, {
      method: 'POST',
      body: JSON.stringify(body || {}),
    }),
  steerAutoRun: (id: string, message: string) =>
    request<{ steer: AutoRunSteer; detail: AutoRunDetail }>(
      `/api/v1/runner/runs/${encodeURIComponent(id)}/steer`,
      {
        method: 'POST',
        body: JSON.stringify({ message }),
      },
    ),
  listAutoRunEvents: (id: string, limit = 200) =>
    request<{ events: AutoRunEvent[] }>(
      `/api/v1/runner/runs/${encodeURIComponent(id)}/events?limit=${limit}`,
    ),
  listAutoRunSchedules: () =>
    request<{ schedules: AutoRunSchedule[] }>('/api/v1/runner/schedules'),
  createAutoRunSchedule: (body: Record<string, unknown>) =>
    request<AutoRunSchedule>('/api/v1/runner/schedules', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  updateAutoRunSchedule: (id: string, body: Record<string, unknown>) =>
    request<AutoRunSchedule>(`/api/v1/runner/schedules/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify(body),
    }),
  deleteAutoRunSchedule: (id: string) =>
    request<{ deleted: boolean }>(`/api/v1/runner/schedules/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),
  triggerAutoRunSchedule: (id: string) =>
    request<AutoRunDetail>(`/api/v1/runner/schedules/${encodeURIComponent(id)}/trigger`, {
      method: 'POST',
    }),
  cleanupRunWorktree: (id: string) =>
    request<AutoRun>(`/api/v1/runner/runs/${encodeURIComponent(id)}/cleanup-worktree`, {
      method: 'POST',
    }),
  listRunnerDecisions: (params?: { status?: string; run_id?: string; limit?: number }) => {
    const qs = new URLSearchParams()
    if (params?.status) qs.set('status', params.status)
    if (params?.run_id) qs.set('run_id', params.run_id)
    if (params?.limit) qs.set('limit', String(params.limit))
    const suffix = qs.toString() ? `?${qs.toString()}` : ''
    return request<{ decisions: AutoRunDecision[] }>(`/api/v1/runner/decisions${suffix}`)
  },
  answerRunnerDecision: (idOrCode: string, body: { answer?: string; cancel?: boolean }) =>
    request<{ decision: AutoRunDecision; run: AutoRunDetail }>(
      `/api/v1/runner/decisions/${encodeURIComponent(idOrCode)}/answer`,
      {
        method: 'POST',
        body: JSON.stringify(body),
      },
    ),
  flushDeferredDecisions: (force = true) =>
    request<{ flushed: number }>('/api/v1/runner/decisions/flush-deferred', {
      method: 'POST',
      body: JSON.stringify({ force }),
    }),
  listEnvLocks: () =>
    request<{ locks: EnvLockRecord[] }>('/api/v1/runner/env-locks'),
  forceReleaseEnvLock: (envKey: string) =>
    request<{ released: boolean; env_key: string }>(
      `/api/v1/runner/env-locks/${encodeURIComponent(envKey)}`,
      { method: 'DELETE' },
    ),
  listExternalRuns: (params?: {
    connection_id?: string
    provider?: string
    task_id?: string
    status?: string
    since?: string
    until?: string
    limit?: number
  }) => {
    const qs = new URLSearchParams()
    if (params?.connection_id) qs.set('connection_id', params.connection_id)
    if (params?.provider) qs.set('provider', params.provider)
    if (params?.task_id) qs.set('task_id', params.task_id)
    if (params?.status) qs.set('status', params.status)
    if (params?.since) qs.set('since', params.since)
    if (params?.until) qs.set('until', params.until)
    if (params?.limit) qs.set('limit', String(params.limit))
    const suffix = qs.toString() ? `?${qs.toString()}` : ''
    return request<{ runs: ExternalRun[] }>(`/api/v1/runner/external-runs${suffix}`)
  },
  syncExternalRuns: (connectionId?: string) =>
    request<ExternalRunSyncResult>('/api/v1/runner/external-runs/sync', {
      method: 'POST',
      body: JSON.stringify(connectionId ? { connection_id: connectionId } : {}),
    }),
  linkExternalRunTask: (runId: string, taskId: string) =>
    request<ExternalRun>(`/api/v1/runner/external-runs/${encodeURIComponent(runId)}/task`, {
      method: 'PATCH',
      body: JSON.stringify({ task_id: taskId }),
    }),

  // --- 工作区代码仓库目录、分支安全操作作业与代码浏览 ---
  listRepoSources: () => request<{ sources: RepoSource[] }>('/api/v1/repos/sources'),
  createRepoSource: (body: {
    name: string
    mode: RepoSourceMode
    workstation_id?: string
    connection_id?: string
    roots?: string[]
    max_depth?: number
    exclude_names?: string[]
    search_filter?: string
    selected_projects?: string[]
    enabled?: boolean
  }) =>
    request<RepoSource>('/api/v1/repos/sources', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  updateRepoSource: (
    id: string,
    body: Partial<{
      name: string
      mode: RepoSourceMode
      workstation_id: string
      connection_id: string
      roots: string[]
      max_depth: number
      exclude_names: string[]
      search_filter: string
      selected_projects: string[]
      enabled: boolean
    }>,
  ) =>
    request<RepoSource>(`/api/v1/repos/sources/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify(body),
    }),
  deleteRepoSource: (id: string) =>
    request<{ deleted: boolean }>(`/api/v1/repos/sources/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),
  syncRepoSource: (id: string) =>
    request<SyncRepoSourceResult>(`/api/v1/repos/sources/${encodeURIComponent(id)}/sync`, {
      method: 'POST',
    }),

  listWorkspaceRepos: (params?: {
    workstation_id?: string
    source_mode?: string
    source_id?: string
    dirty?: 'true' | 'false' | ''
    q?: string
    branch?: string
  }) => {
    const qs = new URLSearchParams()
    if (params?.workstation_id) qs.set('workstation_id', params.workstation_id)
    if (params?.source_mode) qs.set('source_mode', params.source_mode)
    if (params?.source_id) qs.set('source_id', params.source_id)
    if (params?.dirty) qs.set('dirty', params.dirty)
    if (params?.q) qs.set('q', params.q)
    if (params?.branch) qs.set('branch', params.branch)
    const suffix = qs.toString() ? `?${qs.toString()}` : ''
    return request<{ repos: WorkspaceRepo[] }>(`/api/v1/repos${suffix}`)
  },
  listProjectSettings: () =>
    request<{ settings: ProjectSetting[] }>('/api/v1/repos/project-settings'),
  setProjectDefaultBranch: (projectName: string, defaultBranch: string) =>
    request<ProjectSetting>('/api/v1/repos/project-settings', {
      method: 'PUT',
      body: JSON.stringify({ project_name: projectName, default_branch: defaultBranch }),
    }),
  scanLocalWorkspaceRepos: (body: {
    workstation_id?: string
    roots?: string[]
    max_depth?: number
    exclude_names?: string[]
  }) =>
    request<{ workstation_id: string; scanned_count: number; dirty_count: number }>(
      '/api/v1/repos/scan/local',
      {
        method: 'POST',
        body: JSON.stringify(body),
      },
    ),
  getWorkstationWorkspaceConfig: (workstationId: string) =>
    request<WorkstationWorkspaceConfig>(
      `/api/v1/workstations/${encodeURIComponent(workstationId)}/workspace-config`,
    ),
  saveWorkstationWorkspaceConfig: (
    workstationId: string,
    body: { roots: string[]; max_depth?: number; exclude_names?: string[] },
  ) =>
    request<WorkstationWorkspaceConfig>(
      `/api/v1/workstations/${encodeURIComponent(workstationId)}/workspace-config`,
      {
        method: 'PUT',
        body: JSON.stringify(body),
      },
    ),
  previewBranchAction: (body: {
    workstation_id?: string
    repo_path?: string
    operation: 'fetch' | 'switch_existing' | 'create_branch' | 'prepare_task'
    target_branch?: string
    base_ref?: string
    push_remote?: boolean
    task_id?: string
  }) =>
    request<BranchActionJob>('/api/v1/repos/actions/preview', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  executeBranchAction: (jobId: string) =>
    request<BranchActionJob>(`/api/v1/repos/actions/${encodeURIComponent(jobId)}/execute`, {
      method: 'POST',
    }),
  listBranchActionJobs: (workstationId?: string, limit = 25) => {
    const qs = new URLSearchParams()
    if (workstationId) qs.set('workstation_id', workstationId)
    if (limit) qs.set('limit', String(limit))
    const suffix = qs.toString() ? `?${qs.toString()}` : ''
    return request<{ jobs: BranchActionJob[] }>(`/api/v1/repos/actions${suffix}`)
  },
  getBranchActionJob: (jobId: string) =>
    request<BranchActionJob>(`/api/v1/repos/actions/${encodeURIComponent(jobId)}`),
  getAutoRunFileText: (runId: string, rawPath: string) =>
    request<{
      filename: string
      rel_path: string
      mime_type: string
      is_image: boolean
      is_dir?: boolean
      entries?: Array<{
        name: string
        rel_path: string
        kind: 'dir' | 'file'
        size: number
      }>
      line: number
      content: string
      total_lines: number
      truncated: boolean
    }>(
      `/api/v1/runner/runs/${encodeURIComponent(runId)}/file?path=${encodeURIComponent(rawPath)}&format=json`,
    ),
  browseRepoTree: (repoId: string, ref = '', dirPath = '') => {
    const qs = new URLSearchParams()
    qs.set('repo_id', repoId)
    if (ref) qs.set('ref', ref)
    if (dirPath) qs.set('path', dirPath)
    return request<{
      repo_id: string
      repo_name: string
      ref: string
      path: string
      source_mode: string
      entries: Array<{ name: string; path: string; type: 'dir' | 'file'; size?: number }>
    }>(`/api/v1/repos/browse/tree?${qs.toString()}`)
  },
  browseRepoFile: (repoId: string, ref: string, filePath: string) => {
    const qs = new URLSearchParams()
    qs.set('repo_id', repoId)
    if (ref) qs.set('ref', ref)
    qs.set('path', filePath)
    qs.set('format', 'json')
    return request<{
      repo_id: string
      repo_name: string
      ref: string
      path: string
      filename: string
      mime_type: string
      is_image: boolean
      is_binary: boolean
      content?: string
      total_lines: number
      truncated: boolean
      size_bytes: number
    }>(`/api/v1/repos/browse/file?${qs.toString()}`)
  },
}
