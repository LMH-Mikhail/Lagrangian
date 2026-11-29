<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import { api } from '../api/client'
import { useAutoDismiss } from '../utils/autoDismiss'
import type {
  AppConfig,
  ComponentStatus,
  IntegrationConnection,
  KnowledgeBase,
  MCPClient,
  MCPClientCreated,
  MCPToolsResponse,
  WorkstationAgentSource,
  WorkstationSummary,
} from '../types/models'

const props = defineProps<{
  config: AppConfig
}>()

const emit = defineEmits<{
  (e: 'updated', cfg: AppConfig): void
  (e: 'changed'): void
}>()

type SectionKey =
  | 'system'
  | 'code_host'
  | 'issue_tracker'
  | 'knowledge_base'
  | 'agent_source'
  | 'mcp_gateway'
  | 'llm_provider'
  | 'bot_channel'

interface SectionMeta {
  key: SectionKey
  title: string
  phase: string
  contract: string
  description: string
}

const sections: SectionMeta[] = [
  {
    key: 'system',
    title: '基础系统',
    phase: 'Phase 1',
    contract: 'core.Config',
    description: '控制运行模式、网络监听与 SQLite/附件存储目录，不包含任何外部组件参数。',
  },
  {
    key: 'code_host',
    title: 'Git 与代码托管',
    phase: 'Phase 1 + 2',
    contract: 'components.CodeHost',
    description: '统一管理本地 Git 提交作者筛选、patch-id Rebase 自动归并，以及多实例远端 GitLab / GitHub 连接。',
  },
  {
    key: 'issue_tracker',
    title: '工单系统 (Jira)',
    phase: 'Phase 2',
    contract: 'components.IssueTracker',
    description: '多实例 Jira REST API v2 连接管理、可配置巡检状态白名单与本地搁置/验收跟踪。',
  },
  {
    key: 'knowledge_base',
    title: '通用知识库',
    phase: 'Phase 2',
    contract: 'components.KnowledgeSource',
    description: '自定义任意数量本地目录或远端 Git 知识库，支持同步镜像与 SQLite FTS5 全文检索。',
  },
  {
    key: 'agent_source',
    title: 'Agent 对话同步',
    phase: 'Phase 3',
    contract: 'components.AgentSource',
    description: '支持本机直连 (local_direct) 与跨工作节点推送 (remote_push) 同步 Codex / Antigravity 对话索引与脱敏证据。',
  },
  {
    key: 'mcp_gateway',
    title: '通用 MCP 网关',
    phase: 'Phase 3',
    contract: 'transport.MCPServer',
    description: '支持跨主机 Streamable HTTP/SSE (/mcp) 与本地 stdio (lagrangian-mcp) 接入任意兼容 MCP 的客户端。',
  },
  {
    key: 'llm_provider',
    title: 'LLM 模型路由',
    phase: 'Phase 4',
    contract: 'components.LLMProvider',
    description: '统一接入本地模型（Ollama / CLI）与远端模型（OpenAI 兼容 API），按场景路由（将在 Phase 4 激活）。',
  },
  {
    key: 'bot_channel',
    title: '多机器人通道',
    phase: 'Phase 4',
    contract: 'components.BotChannel',
    description: '支持绑定多个企业微信等机器人实例并按规则分配巡检、任务、汇报职责（将在 Phase 4 激活）。',
  },
]

function cloneConfig(cfg: AppConfig): AppConfig {
  return JSON.parse(JSON.stringify(cfg)) as AppConfig
}

const activeSection = ref<SectionKey>('system')
const draft = ref<AppConfig>(cloneConfig(props.config))
const aliasesText = ref((props.config.git?.author_aliases || []).join(', '))
const components = ref<ComponentStatus[]>([])
const connections = ref<IntegrationConnection[]>([])
const knowledgeBases = ref<KnowledgeBase[]>([])
const workstations = ref<WorkstationSummary[]>([])
const selectedWorkstationId = ref('')
const showAddWorkstation = ref(false)
const mcpToolsInfo = ref<MCPToolsResponse | null>(null)
const mcpClients = ref<MCPClient[]>([])
const newMCPClientForm = reactive({
  name: '',
  allow_write: false,
})
const issuedMCPToken = ref<MCPClientCreated | null>(null)
const syncingLocalAgents = ref(false)
const copiedTip = ref('')

const newWorkstationForm = reactive({
  mode: (props.config.server.mode === 'server' ? 'remote_push' : 'local_direct') as
    | 'local_direct'
    | 'remote_push',
  name: '',
})

const agentSourceForm = reactive({
  driver: 'codex' as 'codex' | 'antigravity',
  name: '',
  base_dir: '',
  redact_secrets: false,
  max_threads: 60,
})

const editingSourceId = ref('')
const editSourceForm = reactive({
  name: '',
  base_dir: '',
  enabled: true,
  redact_secrets: true,
  max_threads: 60,
})

const selectedWorkstation = computed(
  () => workstations.value.find((w) => w.id === selectedWorkstationId.value) || null,
)

const currentOrigin = computed(() =>
  typeof window !== 'undefined' && window.location?.origin
    ? window.location.origin
    : `http://127.0.0.1:${draft.value.server.port || 19000}`,
)

const mcpSnippetToken = computed(() => {
  if (issuedMCPToken.value?.token) return issuedMCPToken.value.token
  if (draft.value.server.auth_enabled || mcpClients.value.length > 0) {
    return '<MCP_CLIENT_TOKEN>'
  }
  return ''
})

const mcpHttpSnippet = computed(() => {
  const headers: Record<string, string> = mcpSnippetToken.value
    ? { Authorization: `Bearer ${mcpSnippetToken.value}` }
    : {}
  return JSON.stringify(
    {
      mcpServers: {
        lagrangian: {
          url: `${currentOrigin.value}/mcp`,
          ...(Object.keys(headers).length ? { headers } : {}),
        },
      },
    },
    null,
    2,
  )
})

const mcpStdioSnippet = computed(() => {
  const args = ['--server', currentOrigin.value]
  if (mcpSnippetToken.value) {
    args.push('--token', mcpSnippetToken.value)
  }
  return JSON.stringify(
    {
      mcpServers: {
        lagrangian: {
          command: 'lagrangian-mcp',
          args,
        },
      },
    },
    null,
    2,
  )
})
const saving = ref(false)
const testingDraft = ref(false)
const busyId = ref('')
const msg = ref('')
const errMsg = ref('')
useAutoDismiss(msg, 3000)
useAutoDismiss(errMsg, 3000)

// New CodeHost (GitLab / GitHub) connection form
const gitlabForm = reactive({
  driver: 'gitlab' as 'gitlab' | 'github',
  name: '',
  base_url: '',
  auth_type: 'pat' as 'pat' | 'oauth_password',
  username: '',
  secret: '',
})
const gitlabDraftVerified = reactive({
  ok: false,
  identity: '',
  fingerprint: '',
})

function onCodeHostDriverChange() {
  gitlabDraftVerified.ok = false
  if (gitlabForm.driver === 'github') {
    gitlabForm.auth_type = 'pat'
    if (!gitlabForm.base_url.trim()) {
      gitlabForm.base_url = 'https://api.github.com'
    }
  } else if (gitlabForm.base_url.trim() === 'https://api.github.com') {
    gitlabForm.base_url = ''
  }
}

// New Jira connection form
const jiraForm = reactive({
  name: '',
  base_url: '',
  auth_type: 'pat' as 'pat' | 'basic',
  username: '',
  secret: '',
  default_project: '',
  inspection_statuses: '',
})
const jiraDraftVerified = reactive({
  ok: false,
  identity: '',
  fingerprint: '',
  statuses: [] as string[],
})

const gitlabFingerprint = computed(() =>
  [gitlabForm.driver, gitlabForm.base_url.trim(), gitlabForm.auth_type, gitlabForm.username.trim(), gitlabForm.secret.trim()].join('|'),
)
const isGitLabDraftReady = computed(
  () => gitlabDraftVerified.ok && gitlabDraftVerified.fingerprint === gitlabFingerprint.value,
)

const jiraFingerprint = computed(() =>
  [jiraForm.base_url.trim(), jiraForm.auth_type, jiraForm.username.trim(), jiraForm.secret.trim()].join('|'),
)
const isJiraDraftReady = computed(
  () => jiraDraftVerified.ok && jiraDraftVerified.fingerprint === jiraFingerprint.value,
)

const selectedJiraStatuses = computed(() =>
  jiraForm.inspection_statuses
    .split(/[,，\n]/)
    .map((s) => s.trim())
    .filter(Boolean),
)

// Edit existing connection state (shared for GitLab & Jira)
const editingConnId = ref('')
const loadingEditStatuses = ref(false)
const editForm = reactive({
  id: '',
  kind: '',
  driver: '',
  name: '',
  base_url: '',
  auth_type: 'pat',
  username: '',
  secret: '',
  author_aliases: '',
  default_project: '',
  inspection_statuses: '',
  origFingerprint: '',
  origHasError: false,
})
const editVerified = reactive({
  ok: false,
  identity: '',
  fingerprint: '',
  statuses: [] as string[],
})

const editFingerprint = computed(() =>
  [editForm.base_url.trim(), editForm.auth_type, editForm.username.trim(), editForm.secret.trim()].join('|'),
)
const editNeedsTest = computed(
  () => editForm.origHasError || editFingerprint.value !== editForm.origFingerprint,
)
const isEditReadyToSave = computed(
  () => !editNeedsTest.value || (editVerified.ok && editVerified.fingerprint === editFingerprint.value),
)
const editSelectedJiraStatuses = computed(() =>
  editForm.inspection_statuses
    .split(/[,，\n]/)
    .map((s) => s.trim())
    .filter(Boolean),
)

// New KnowledgeBase form
const kbForm = reactive({
  name: '',
  source_type: 'local_dir' as 'local_dir' | 'remote_git',
  location: '',
  branch: 'main',
  secret: '',
  readonly: false,
})

const currentMeta = computed(
  () => sections.find((s) => s.key === activeSection.value) || sections[0],
)

const gitlabConnections = computed(() =>
  connections.value.filter((c) => c.kind === 'code_host'),
)

const jiraConnections = computed(() =>
  connections.value.filter((c) => c.kind === 'issue_tracker'),
)

const statusByKind = computed(() => {
  const rank: Record<string, number> = {
    degraded: 4,
    ready: 3,
    planned: 2,
    disabled: 1,
  }
  const m = new Map<string, ComponentStatus>()
  for (const c of components.value) {
    const existing = m.get(c.kind)
    if (!existing || (rank[c.state] || 0) > (rank[existing.state] || 0)) {
      m.set(c.kind, c)
    }
  }
  return m
})

onMounted(loadAll)

async function loadAll() {
  await Promise.all([
    loadComponentStatuses(),
    loadConnections(),
    loadKnowledgeBases(),
    loadWorkstations(),
    loadMCPTools(),
  ])
}

async function loadWorkstations() {
  try {
    const res = await api.listWorkstations()
    workstations.value = res.workstations || []
    if (workstations.value.length === 0) {
      selectedWorkstationId.value = ''
    } else if (!workstations.value.some((w) => w.id === selectedWorkstationId.value)) {
      selectedWorkstationId.value = workstations.value[0].id
    }
  } catch {
    // ignore transient load failure
  }
}

async function loadMCPTools() {
  try {
    const [toolsRes, clientsRes] = await Promise.all([
      api.listMCPTools(),
      api.listMCPClients().catch(() => ({ clients: [] as MCPClient[] })),
    ])
    mcpToolsInfo.value = toolsRes
    mcpClients.value = clientsRes.clients || []
  } catch {
    // ignore transient load failure
  }
}

async function createMCPClientToken() {
  if (!newMCPClientForm.name.trim()) {
    errMsg.value = '请填写 MCP 客户端名称（如 Codex-MacBook、WeCom-Bot）。'
    return
  }
  saving.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    const created = await api.createMCPClient({
      name: newMCPClientForm.name.trim(),
      allow_write: newMCPClientForm.allow_write,
      enabled: true,
    })
    issuedMCPToken.value = created
    newMCPClientForm.name = ''
    newMCPClientForm.allow_write = false
    await loadMCPTools()
    msg.value = `已为「${created.name}」签发独立 MCP Token，请及时复制保存（明文仅展示一次）。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '签发 MCP 客户端 Token 失败'
  } finally {
    saving.value = false
  }
}

async function toggleMCPClientWrite(client: MCPClient) {
  busyId.value = client.id
  msg.value = ''
  errMsg.value = ''
  try {
    await api.updateMCPClient(client.id, { allow_write: !client.allow_write })
    await loadMCPTools()
    msg.value = `客户端「${client.name}」已切换为${!client.allow_write ? '读写权限' : '只读权限'}。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '更新客户端权限失败'
  } finally {
    busyId.value = ''
  }
}

async function toggleMCPClientEnabled(client: MCPClient) {
  busyId.value = client.id
  msg.value = ''
  errMsg.value = ''
  try {
    await api.updateMCPClient(client.id, { enabled: !client.enabled })
    await loadMCPTools()
    msg.value = `客户端「${client.name}」已${!client.enabled ? '启用' : '停用'}。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '更新客户端状态失败'
  } finally {
    busyId.value = ''
  }
}

async function rotateMCPClient(client: MCPClient) {
  busyId.value = client.id
  msg.value = ''
  errMsg.value = ''
  try {
    const rotated = await api.rotateMCPClientToken(client.id)
    issuedMCPToken.value = rotated
    await loadMCPTools()
    msg.value = `已轮换「${client.name}」的 MCP Token，旧 Token 立即失效。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '轮换 Token 失败'
  } finally {
    busyId.value = ''
  }
}

async function removeMCPClient(client: MCPClient) {
  busyId.value = client.id
  msg.value = ''
  errMsg.value = ''
  try {
    await api.deleteMCPClient(client.id)
    if (issuedMCPToken.value?.id === client.id) {
      issuedMCPToken.value = null
    }
    await loadMCPTools()
    msg.value = `已删除 MCP 客户端「${client.name}」。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '删除 MCP 客户端失败'
  } finally {
    busyId.value = ''
  }
}

async function loadComponentStatuses() {
  try {
    const res = await api.listComponents()
    components.value = res.components
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '加载组件状态失败'
  }
}

async function loadConnections() {
  try {
    const res = await api.listConnections()
    connections.value = res.connections
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '加载外部连接列表失败'
  }
}

async function loadKnowledgeBases() {
  try {
    const res = await api.listKnowledgeBases()
    knowledgeBases.value = res.knowledge_bases
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '加载知识库列表失败'
  }
}

function selectSection(key: SectionKey) {
  activeSection.value = key
  msg.value = ''
  errMsg.value = ''
}

// --- Phase 1: Base System & Local Git ---

async function saveSystem() {
  saving.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    const updated = await api.updateSystemConfig({
      server: {
        ...draft.value.server,
        host: '',
      },
      storage: draft.value.storage,
      workflow: draft.value.workflow,
    })
    draft.value = cloneConfig(updated)
    emit('updated', updated)
    await loadComponentStatuses()
    msg.value = '基础系统与任务状态流配置已保存。'
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '保存基础系统配置失败'
  } finally {
    saving.value = false
  }
}

function addStatusRow() {
  const idx = draft.value.workflow.task_statuses.length + 1
  draft.value.workflow.task_statuses.push({
    key: `custom_${idx}`,
    label: `自定义状态 ${idx}`,
    category: 'active',
    color: '#38bdf8',
  })
}

function removeStatusRow(index: number) {
  if (draft.value.workflow.task_statuses.length <= 1) return
  draft.value.workflow.task_statuses.splice(index, 1)
}

function moveStatusRow(index: number, delta: -1 | 1) {
  const target = index + delta
  const list = draft.value.workflow.task_statuses
  if (target < 0 || target >= list.length) return
  const [item] = list.splice(index, 1)
  list.splice(target, 0, item)
}

function resetDefaultStatuses() {
  draft.value.workflow.task_statuses = [
    { key: 'backlog', label: '待规划', category: 'todo', color: '#8b949e' },
    { key: 'ready', label: '就绪', category: 'todo', color: '#58a6ff' },
    { key: 'in_progress', label: '进行中', category: 'active', color: '#3fb950' },
    { key: 'blocked', label: '阻塞中', category: 'blocked', color: '#f85149' },
    { key: 'in_review', label: '待验收', category: 'active', color: '#d29922' },
    { key: 'done', label: '已完成', category: 'done', color: '#a371f7' },
    { key: 'canceled', label: '已取消', category: 'done', color: '#6e7681' },
  ]
}

async function saveCodeHostComponent() {
  saving.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    const aliases = aliasesText.value
      .split(/[,，\n]/)
      .map((s) => s.trim())
      .filter(Boolean)
    const updated = await api.updateComponentConfig('code_host', {
      git: {
        author_aliases: aliases,
        auto_reconcile_rebase: draft.value.git.auto_reconcile_rebase,
      },
    })
    draft.value = cloneConfig(updated)
    aliasesText.value = (updated.git?.author_aliases || []).join(', ')
    emit('updated', updated)
    await loadComponentStatuses()
    msg.value = '本地 Git 提交与 Rebase 归并规则已保存并热生效。'
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '保存 Git 组件配置失败'
  } finally {
    saving.value = false
  }
}

// --- Phase 2: External Connections (GitLab & Jira) ---

async function testGitLabDraft() {
  const effectiveURL =
    gitlabForm.base_url.trim() || (gitlabForm.driver === 'github' ? 'https://api.github.com' : '')
  if (!effectiveURL) {
    errMsg.value = '请先填写代码托管服务地址。'
    return
  }
  testingDraft.value = true
  msg.value = ''
  errMsg.value = ''
  gitlabDraftVerified.ok = false
  const label = gitlabForm.driver === 'github' ? 'GitHub' : 'GitLab'
  try {
    const res = await api.testConnectionDraft({
      kind: 'code_host',
      driver: gitlabForm.driver,
      name: gitlabForm.name.trim(),
      base_url: effectiveURL,
      auth_type: gitlabForm.driver === 'github' ? 'pat' : gitlabForm.auth_type,
      username: gitlabForm.username.trim(),
      secret: gitlabForm.secret.trim(),
    })
    if (res.ok) {
      gitlabDraftVerified.ok = true
      gitlabDraftVerified.identity = res.identity || '已验证'
      gitlabDraftVerified.fingerprint = gitlabFingerprint.value
      msg.value = `${label} 连通性测试通过（身份：${gitlabDraftVerified.identity}），现在可以点击「添加连接」保存。`
    } else {
      errMsg.value = `${label} 连通性测试失败：${res.error || '请核对地址与凭据'}`
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : `${label} 连通性测试失败`
  } finally {
    testingDraft.value = false
  }
}

async function addGitLabConnection() {
  const effectiveURL =
    gitlabForm.base_url.trim() || (gitlabForm.driver === 'github' ? 'https://api.github.com' : '')
  if (!gitlabForm.name.trim() || !effectiveURL) {
    errMsg.value = '请填写连接名称与服务地址。'
    return
  }
  if (!isGitLabDraftReady.value) {
    errMsg.value = '请先点击「测试连通性」验证通过后再保存。'
    return
  }
  saving.value = true
  msg.value = ''
  errMsg.value = ''
  const label = gitlabForm.driver === 'github' ? 'GitHub' : 'GitLab'
  try {
    await api.createConnection({
      kind: 'code_host',
      driver: gitlabForm.driver,
      name: gitlabForm.name.trim(),
      base_url: effectiveURL,
      auth_type: gitlabForm.driver === 'github' ? 'pat' : gitlabForm.auth_type,
      username: gitlabForm.username.trim(),
      secret: gitlabForm.secret.trim(),
      options: {},
      enabled: true,
    })
    gitlabForm.name = ''
    gitlabForm.base_url = gitlabForm.driver === 'github' ? 'https://api.github.com' : ''
    gitlabForm.username = ''
    gitlabForm.secret = ''
    gitlabDraftVerified.ok = false
    gitlabDraftVerified.identity = ''
    gitlabDraftVerified.fingerprint = ''
    await Promise.all([loadConnections(), loadComponentStatuses()])
    emit('changed')
    msg.value = `${label} 连接已验证并保存，凭据已写入安全存储。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : `创建 ${label} 连接失败`
  } finally {
    saving.value = false
  }
}

async function testJiraDraft() {
  if (!jiraForm.base_url.trim()) {
    errMsg.value = '请先填写 Jira 服务地址。'
    return
  }
  testingDraft.value = true
  msg.value = ''
  errMsg.value = ''
  jiraDraftVerified.ok = false
  jiraDraftVerified.statuses = []
  try {
    const res = await api.testConnectionDraft({
      kind: 'issue_tracker',
      driver: 'jira',
      name: jiraForm.name.trim(),
      base_url: jiraForm.base_url.trim(),
      auth_type: jiraForm.auth_type,
      username: jiraForm.username.trim(),
      secret: jiraForm.secret.trim(),
    })
    if (res.ok) {
      jiraDraftVerified.ok = true
      jiraDraftVerified.identity = res.identity || '已验证'
      jiraDraftVerified.fingerprint = jiraFingerprint.value
      jiraDraftVerified.statuses = res.statuses || []
      msg.value =
        `Jira 连通性测试通过（身份：${jiraDraftVerified.identity}）` +
        (jiraDraftVerified.statuses.length
          ? `，已读取该实例 ${jiraDraftVerified.statuses.length} 个工单状态供点选。`
          : '，现在可以点击「添加 Jira 连接」保存。')
    } else {
      errMsg.value = `Jira 连通性测试失败：${res.error || '请核对地址与凭据'}`
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : 'Jira 连通性测试失败'
  } finally {
    testingDraft.value = false
  }
}

function toggleJiraStatusChip(statusName: string) {
  const list = [...selectedJiraStatuses.value]
  const idx = list.indexOf(statusName)
  if (idx >= 0) {
    list.splice(idx, 1)
  } else {
    list.push(statusName)
  }
  jiraForm.inspection_statuses = list.join(', ')
}

async function addJiraConnection() {
  if (!jiraForm.name.trim() || !jiraForm.base_url.trim()) {
    errMsg.value = '请填写 Jira 连接名称与服务地址。'
    return
  }
  if (!isJiraDraftReady.value) {
    errMsg.value = '请先点击「测试连通性」验证通过后再保存。'
    return
  }
  saving.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    const opts: Record<string, string> = {}
    if (jiraForm.default_project.trim()) {
      opts.default_project = jiraForm.default_project.trim()
    }
    if (jiraForm.inspection_statuses.trim()) {
      opts.inspection_statuses = jiraForm.inspection_statuses.trim()
    }
    await api.createConnection({
      kind: 'issue_tracker',
      driver: 'jira',
      name: jiraForm.name.trim(),
      base_url: jiraForm.base_url.trim(),
      auth_type: jiraForm.auth_type,
      username: jiraForm.username.trim(),
      secret: jiraForm.secret.trim(),
      options: opts,
      enabled: true,
    })
    jiraForm.name = ''
    jiraForm.base_url = ''
    jiraForm.username = ''
    jiraForm.secret = ''
    jiraForm.default_project = ''
    jiraForm.inspection_statuses = ''
    jiraDraftVerified.ok = false
    jiraDraftVerified.identity = ''
    jiraDraftVerified.fingerprint = ''
    jiraDraftVerified.statuses = []
    await Promise.all([loadConnections(), loadComponentStatuses()])
    emit('changed')
    msg.value = 'Jira 连接已验证并保存，凭据已写入安全存储。'
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '创建 Jira 连接失败'
  } finally {
    saving.value = false
  }
}

function startEditConn(conn: IntegrationConnection) {
  if (editingConnId.value === conn.id) {
    cancelEditConn()
    return
  }
  editingConnId.value = conn.id
  editForm.id = conn.id
  editForm.kind = conn.kind
  editForm.driver = conn.driver
  editForm.name = conn.name
  editForm.base_url = conn.base_url
  editForm.auth_type = conn.auth_type
  editForm.username = conn.username || ''
  editForm.secret = ''
  editForm.author_aliases = conn.options?.author_aliases || ''
  editForm.default_project = conn.options?.default_project || ''
  editForm.inspection_statuses = conn.options?.inspection_statuses || ''
  editForm.origFingerprint = [conn.base_url.trim(), conn.auth_type, (conn.username || '').trim(), ''].join('|')
  editForm.origHasError = !!conn.last_error
  editVerified.ok = false
  editVerified.identity = ''
  editVerified.fingerprint = ''
  editVerified.statuses = []
  msg.value = ''
  errMsg.value = ''

  if (conn.driver === 'jira' && !conn.last_error) {
    loadEditJiraStatuses(conn)
  }
}

async function loadEditJiraStatuses(conn: IntegrationConnection) {
  loadingEditStatuses.value = true
  try {
    const res = await api.testConnectionDraft({
      connection_id: conn.id,
      kind: conn.kind,
      driver: conn.driver,
      name: conn.name,
      base_url: conn.base_url,
      auth_type: conn.auth_type,
      username: conn.username || '',
      secret: '',
    })
    if (editingConnId.value === conn.id && res.ok && res.statuses?.length) {
      editVerified.statuses = res.statuses
    }
  } catch {
    // Non-fatal: user can still type statuses manually or click 测试连通性
  } finally {
    loadingEditStatuses.value = false
  }
}

function cancelEditConn() {
  editingConnId.value = ''
  editForm.secret = ''
  editVerified.ok = false
  editVerified.statuses = []
}

function toggleEditJiraStatusChip(statusName: string) {
  const list = [...editSelectedJiraStatuses.value]
  const idx = list.indexOf(statusName)
  if (idx >= 0) {
    list.splice(idx, 1)
  } else {
    list.push(statusName)
  }
  editForm.inspection_statuses = list.join(', ')
}

async function testEditConn() {
  if (!editForm.base_url.trim()) {
    errMsg.value = '请填写服务地址。'
    return
  }
  testingDraft.value = true
  msg.value = ''
  errMsg.value = ''
  editVerified.ok = false
  editVerified.statuses = []
  try {
    const res = await api.testConnectionDraft({
      connection_id: editForm.id,
      kind: editForm.kind,
      driver: editForm.driver,
      name: editForm.name.trim(),
      base_url: editForm.base_url.trim(),
      auth_type: editForm.auth_type,
      username: editForm.username.trim(),
      secret: editForm.secret.trim(),
    })
    if (res.ok) {
      editVerified.ok = true
      editVerified.identity = res.identity || '已验证'
      editVerified.fingerprint = editFingerprint.value
      editVerified.statuses = res.statuses || []
      msg.value =
        `连接「${editForm.name || editForm.driver}」连通性测试通过（身份：${editVerified.identity}）` +
        (editVerified.statuses.length
          ? `，已读取 ${editVerified.statuses.length} 个工单状态供点选。`
          : '，现在可以点击「保存修改」。')
    } else {
      errMsg.value = `连通性测试失败：${res.error || '请核对地址与凭据'}`
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '连通性测试失败'
  } finally {
    testingDraft.value = false
  }
}

async function saveEditConn() {
  if (!editForm.name.trim() || !editForm.base_url.trim()) {
    errMsg.value = '连接名称与服务地址不能为空。'
    return
  }
  if (!isEditReadyToSave.value) {
    errMsg.value = '地址或凭据已修改（或原连接处于异常状态），请先点击「测试连通性」验证通过后再保存。'
    return
  }
  saving.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    const opts: Record<string, string> = {}
    if (editForm.driver === 'jira') {
      if (editForm.default_project.trim()) {
        opts.default_project = editForm.default_project.trim()
      }
      if (editForm.inspection_statuses.trim()) {
        opts.inspection_statuses = editForm.inspection_statuses.trim()
      }
    }
    const patch: {
      name: string
      base_url: string
      auth_type: string
      username: string
      secret?: string
      options: Record<string, string>
    } = {
      name: editForm.name.trim(),
      base_url: editForm.base_url.trim(),
      auth_type: editForm.auth_type,
      username: editForm.username.trim(),
      options: opts,
    }
    if (editForm.secret.trim()) {
      patch.secret = editForm.secret.trim()
    }
    await api.updateConnection(editForm.id, patch)
    cancelEditConn()
    await Promise.all([loadConnections(), loadComponentStatuses()])
    emit('changed')
    msg.value = '连接配置已更新。'
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '更新连接失败'
  } finally {
    saving.value = false
  }
}

async function testConn(conn: IntegrationConnection) {
  busyId.value = conn.id
  msg.value = ''
  errMsg.value = ''
  try {
    const res = await api.testConnection(conn.id)
    await Promise.all([loadConnections(), loadComponentStatuses()])
    emit('changed')
    if (res.ok) {
      msg.value = `连接「${conn.name}」连通性正常（身份：${res.identity || 'OK'}）。`
    } else {
      errMsg.value = `连接「${conn.name}」检测失败：${res.error || '未知错误'}`
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '连通性检测失败'
  } finally {
    busyId.value = ''
  }
}

async function toggleConn(conn: IntegrationConnection) {
  busyId.value = conn.id
  msg.value = ''
  errMsg.value = ''
  try {
    await api.updateConnection(conn.id, { enabled: !conn.enabled })
    await Promise.all([loadConnections(), loadComponentStatuses()])
    emit('changed')
    msg.value = `连接「${conn.name}」已${conn.enabled ? '停用' : '启用'}。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '更新连接状态失败'
  } finally {
    busyId.value = ''
  }
}

async function removeConn(conn: IntegrationConnection) {
  if (!confirm(`确认删除外部连接「${conn.name}」及其安全存储中的凭据？`)) return
  busyId.value = conn.id
  msg.value = ''
  errMsg.value = ''
  try {
    await api.deleteConnection(conn.id)
    await Promise.all([loadConnections(), loadComponentStatuses()])
    emit('changed')
    msg.value = `连接「${conn.name}」已删除。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '删除连接失败'
  } finally {
    busyId.value = ''
  }
}

// --- Phase 2: Knowledge Bases ---

async function addKnowledgeBase() {
  if (!kbForm.name.trim() || !kbForm.location.trim()) {
    errMsg.value = '请填写知识库名称与本地目录路径或远端 Git 地址。'
    return
  }
  saving.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    const created = await api.createKnowledgeBase({
      name: kbForm.name.trim(),
      source_type: kbForm.source_type,
      location: kbForm.location.trim(),
      branch: kbForm.source_type === 'remote_git' ? kbForm.branch.trim() : '',
      secret: kbForm.source_type === 'remote_git' ? kbForm.secret.trim() : '',
      readonly: kbForm.readonly,
    })
    kbForm.name = ''
    kbForm.location = ''
    kbForm.secret = ''
    kbForm.readonly = false
    await Promise.all([loadKnowledgeBases(), loadComponentStatuses()])
    emit('changed')
    if (created.last_error) {
      errMsg.value = `知识库已创建，但首次同步失败：${created.last_error}`
    } else {
      msg.value = `知识库「${created.name}」已创建并完成索引（${created.doc_count} 篇文档）。`
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '创建知识库失败'
  } finally {
    saving.value = false
  }
}

async function syncKB(kb: KnowledgeBase) {
  busyId.value = kb.id
  msg.value = ''
  errMsg.value = ''
  try {
    const updated = await api.syncKnowledgeBase(kb.id)
    await Promise.all([loadKnowledgeBases(), loadComponentStatuses()])
    emit('changed')
    if (updated.last_error) {
      errMsg.value = `知识库「${kb.name}」同步失败：${updated.last_error}`
    } else {
      msg.value = `知识库「${kb.name}」同步完成，当前共索引 ${updated.doc_count} 篇文档。`
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '同步知识库失败'
  } finally {
    busyId.value = ''
  }
}

async function removeKB(kb: KnowledgeBase) {
  if (!confirm(`确认移除知识库「${kb.name}」？（本地目录源文件不会被删除，远端镜像缓存将被清理）`)) return
  busyId.value = kb.id
  msg.value = ''
  errMsg.value = ''
  try {
    await api.deleteKnowledgeBase(kb.id)
    await Promise.all([loadKnowledgeBases(), loadComponentStatuses()])
    emit('changed')
    msg.value = `知识库「${kb.name}」已移除。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '移除知识库失败'
  } finally {
    busyId.value = ''
  }
}

// --- Phase 3: Workstations, Per-Node Agent Sources & MCP Gateway ---

function selectWorkstation(id: string) {
  selectedWorkstationId.value = id
  editingSourceId.value = ''
}

async function addWorkstation() {
  const mode = draft.value.server.mode === 'server' ? newWorkstationForm.mode : 'local_direct'
  if (mode === 'remote_push' && !newWorkstationForm.name.trim()) {
    errMsg.value = '请填写远端工作节点名称（例如：MacBook-Pro）。'
    return
  }
  saving.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    const created = await api.createWorkstation({
      mode,
      name: newWorkstationForm.name.trim() || undefined,
    })
    newWorkstationForm.name = ''
    showAddWorkstation.value = false
    await Promise.all([loadWorkstations(), loadComponentStatuses()])
    selectedWorkstationId.value = created.id
    emit('changed')
    msg.value =
      mode === 'local_direct'
        ? `本机工作节点「${created.name}」已添加，请在下方按需添加该节点的对话源。`
        : `远端工作节点「${created.name}」已创建，可在下方预配对话源或通过 lagrangian-agent 自动注册。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '添加工作节点失败'
  } finally {
    saving.value = false
  }
}

async function addSourceToSelectedWorkstation() {
  const ws = selectedWorkstation.value
  if (!ws) return
  saving.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    const defaultName = agentSourceForm.driver === 'codex' ? 'Codex' : 'Antigravity'
    await api.createWorkstationSource(ws.id, {
      driver: agentSourceForm.driver,
      name: agentSourceForm.name.trim() || defaultName,
      base_dir: agentSourceForm.base_dir.trim(),
      enabled: true,
      redact_secrets: agentSourceForm.redact_secrets,
      max_threads: agentSourceForm.max_threads || 60,
    })
    agentSourceForm.name = ''
    agentSourceForm.base_dir = ''
    await Promise.all([loadWorkstations(), loadComponentStatuses()])
    emit('changed')
    msg.value =
      ws.mode === 'remote_push'
        ? `已为「${ws.name}」新增对话源，远端 lagrangian-agent 下次同步时将自动拉取生效。`
        : `已为「${ws.name}」新增对话源。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '添加对话源失败'
  } finally {
    saving.value = false
  }
}

function startEditSource(src: WorkstationAgentSource) {
  editingSourceId.value = src.id
  editSourceForm.name = src.name
  editSourceForm.base_dir = src.base_dir
  editSourceForm.enabled = src.enabled
  editSourceForm.redact_secrets = src.redact_secrets
  editSourceForm.max_threads = src.max_threads || 60
}

function cancelEditSource() {
  editingSourceId.value = ''
}

async function saveEditSource(src: WorkstationAgentSource) {
  const ws = selectedWorkstation.value
  if (!ws) return
  saving.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    await api.updateWorkstationSource(ws.id, src.id, {
      name: editSourceForm.name.trim() || src.name,
      base_dir: editSourceForm.base_dir.trim(),
      enabled: editSourceForm.enabled,
      redact_secrets: editSourceForm.redact_secrets,
      max_threads: editSourceForm.max_threads || 60,
    })
    editingSourceId.value = ''
    await Promise.all([loadWorkstations(), loadComponentStatuses()])
    emit('changed')
    msg.value =
      ws.mode === 'remote_push'
        ? `对话源「${editSourceForm.name.trim() || src.name}」已保存，远端 lagrangian-agent 下次同步将按服务端最新配置生效。`
        : `对话源「${editSourceForm.name.trim() || src.name}」已更新。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '更新对话源失败'
  } finally {
    saving.value = false
  }
}

async function toggleWorkstationSource(src: WorkstationAgentSource) {
  const ws = selectedWorkstation.value
  if (!ws) return
  saving.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    await api.updateWorkstationSource(ws.id, src.id, {
      name: src.name,
      base_dir: src.base_dir,
      enabled: !src.enabled,
      redact_secrets: src.redact_secrets,
      max_threads: src.max_threads,
    })
    await Promise.all([loadWorkstations(), loadComponentStatuses()])
    emit('changed')
    msg.value = `对话源「${src.name}」已${!src.enabled ? '启用' : '停用'}。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '切换对话源状态失败'
  } finally {
    saving.value = false
  }
}

async function removeWorkstationSource(src: WorkstationAgentSource) {
  const ws = selectedWorkstation.value
  if (!ws) return
  if (!confirm(`确认移除「${ws.name}」的对话源「${src.name}」？`)) return
  saving.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    await api.deleteWorkstationSource(ws.id, src.id)
    if (editingSourceId.value === src.id) {
      editingSourceId.value = ''
    }
    await Promise.all([loadWorkstations(), loadComponentStatuses()])
    emit('changed')
    msg.value = `对话源「${src.name}」已移除。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '删除对话源失败'
  } finally {
    saving.value = false
  }
}

async function syncSelectedLocalWorkstation() {
  const ws = selectedWorkstation.value
  if (!ws || ws.mode !== 'local_direct') return
  syncingLocalAgents.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    const res = await api.syncLocalWorkstation(ws.id)
    await Promise.all([loadWorkstations(), loadComponentStatuses()])
    emit('changed')
    msg.value =
      `本机扫描完成：同步 ${res.threads_synced} 条对话索引、${res.evidence_synced} 条结构化证据` +
      (res.warnings?.length ? `（提示：${res.warnings.join('；')}）` : '。')
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '本机 Agent 对话扫描失败'
  } finally {
    syncingLocalAgents.value = false
  }
}

async function removeWorkstation(ws: WorkstationSummary) {
  if (!confirm(`确认移除工作节点「${ws.name}」及其对话源和 ${ws.thread_count} 条对话索引？`)) return
  busyId.value = ws.id
  msg.value = ''
  errMsg.value = ''
  try {
    await api.deleteWorkstation(ws.id)
    if (selectedWorkstationId.value === ws.id) {
      selectedWorkstationId.value = ''
    }
    await Promise.all([loadWorkstations(), loadComponentStatuses()])
    emit('changed')
    msg.value = `工作节点「${ws.name}」已移除。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '移除工作节点失败'
  } finally {
    busyId.value = ''
  }
}

function workstationStatusLabel(ws: WorkstationSummary): string {
  if (ws.status === 'pending') return '待接入'
  return ws.online ? '在线' : '离线'
}

function workstationStatusColor(ws: WorkstationSummary): string | undefined {
  if (ws.status === 'pending') return 'var(--accent-amber)'
  if (ws.online) return 'var(--accent-emerald)'
  return undefined
}

async function saveMCPConfig() {
  saving.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    const updated = await api.updateComponentConfig('mcp_gateway', {
      mcp: {
        enabled: draft.value.components.mcp.enabled,
        transport: draft.value.components.mcp.transport || 'http_sse',
        allow_write: draft.value.components.mcp.allow_write,
      },
    })
    draft.value = cloneConfig(updated)
    emit('updated', updated)
    await Promise.all([loadComponentStatuses(), loadMCPTools()])
    msg.value = updated.components.mcp.enabled
      ? `通用 MCP 网关已启用（${updated.components.mcp.transport} · ${updated.components.mcp.allow_write ? '读写模式' : '只读模式'}）。`
      : '通用 MCP 网关已停用。'
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '保存 MCP 网关配置失败'
  } finally {
    saving.value = false
  }
}

async function copySnippet(text: string, label: string) {
  errMsg.value = ''
  let ok = false
  if (typeof navigator !== 'undefined' && navigator.clipboard && window.isSecureContext) {
    try {
      await navigator.clipboard.writeText(text)
      ok = true
    } catch {
      ok = false
    }
  }
  if (!ok) {
    try {
      const ta = document.createElement('textarea')
      ta.value = text
      ta.setAttribute('readonly', '')
      ta.style.position = 'fixed'
      ta.style.left = '-9999px'
      ta.style.top = '0'
      document.body.appendChild(ta)
      ta.focus()
      ta.select()
      ta.setSelectionRange(0, text.length)
      ok = document.execCommand('copy')
      document.body.removeChild(ta)
    } catch {
      ok = false
    }
  }
  if (ok) {
    copiedTip.value = `已复制「${label}」`
    setTimeout(() => {
      copiedTip.value = ''
    }, 2200)
  } else {
    errMsg.value = '浏览器未授予剪贴板权限，请手动全选复制。'
  }
}
</script>

<template>
  <div class="settings-layout">
    <!-- Left Independent Navigation -->
    <aside class="card stack nav-col">
      <div class="muted" style="font-size: 11px; letter-spacing: 0.08em">基础与组件配置</div>
      <button
        v-for="sec in sections"
        :key="sec.key"
        class="nav-item"
        :class="{ active: activeSection === sec.key }"
        @click="selectSection(sec.key)"
      >
        <div class="row" style="justify-content: space-between; width: 100%">
          <span>{{ sec.title }}</span>
          <span
            v-if="sec.key === 'system'"
            class="badge"
            style="color: var(--accent-emerald)"
          >
            ready
          </span>
          <span
            v-else
            class="badge"
            :style="{
              color:
                statusByKind.get(sec.key)?.state === 'ready'
                  ? 'var(--accent-emerald)'
                  : statusByKind.get(sec.key)?.state === 'degraded'
                    ? 'var(--accent-rose)'
                    : 'var(--text-secondary)',
            }"
          >
            {{ statusByKind.get(sec.key)?.state || 'disabled' }}
          </span>
        </div>
        <span class="muted" style="font-size: 11px">{{ sec.phase }}</span>
      </button>
    </aside>

    <!-- Right Independent Config Panel -->
    <section class="stack panel-col">
      <div v-if="errMsg" class="error-banner">{{ errMsg }}</div>
      <div v-if="msg" class="card" style="border-color: var(--accent-emerald)">{{ msg }}</div>

      <!-- 1. Base System Panel -->
      <div v-if="activeSection === 'system'" class="card stack">
        <div class="row" style="justify-content: space-between">
          <div>
            <h2 style="margin: 0; font-size: 16px">{{ currentMeta.title }}</h2>
            <span class="muted">{{ currentMeta.description }}</span>
          </div>
          <button class="primary" :disabled="saving" @click="saveSystem">
            {{ saving ? '保存中…' : '保存基础配置' }}
          </button>
        </div>

        <div class="grid-2">
          <label class="field">
            <span>部署模式</span>
            <select v-model="draft.server.mode">
              <option value="standalone">standalone (单机 · 自动监听 127.0.0.1)</option>
              <option value="server">server (常驻节点 · 自动监听 0.0.0.0)</option>
            </select>
          </label>
          <label class="field">
            <span>监听端口</span>
            <input v-model.number="draft.server.port" type="number" />
          </label>
        </div>

        <label class="field">
          <span>数据目录（SQLite 台账与附件目录）</span>
          <input v-model="draft.storage.data_dir" />
        </label>

        <div class="sub-card stack">
          <div class="row" style="justify-content: space-between; flex-wrap: wrap">
            <div>
              <strong>自定义任务状态流（workflow.task_statuses）</strong>
              <div class="muted" style="font-size: 12px">
                可按个人工作流增删改状态名称、分类与颜色，保存后立即同步到任务台账与星轨总览。
              </div>
            </div>
            <div class="row">
              <button type="button" @click="addStatusRow">+ 新增状态</button>
              <button type="button" class="ghost" @click="resetDefaultStatuses">恢复默认</button>
            </div>
          </div>

          <div
            v-for="(st, idx) in draft.workflow.task_statuses"
            :key="idx"
            class="status-row"
          >
            <input v-model="st.key" placeholder="状态键 (如 in_progress)" />
            <input v-model="st.label" placeholder="显示名称" />
            <select v-model="st.category">
              <option value="todo">todo (待办)</option>
              <option value="active">active (进行中)</option>
              <option value="blocked">blocked (阻塞)</option>
              <option value="done">done (结束)</option>
            </select>
            <input v-model="st.color" type="color" class="color-input" title="状态颜色" />
            <div class="row" style="gap: 4px">
              <button type="button" class="ghost" :disabled="idx === 0" @click="moveStatusRow(idx, -1)">↑</button>
              <button
                type="button"
                class="ghost"
                :disabled="idx === draft.workflow.task_statuses.length - 1"
                @click="moveStatusRow(idx, 1)"
              >↓</button>
              <button
                type="button"
                class="ghost danger"
                :disabled="draft.workflow.task_statuses.length <= 1"
                @click="removeStatusRow(idx)"
              >删</button>
            </div>
          </div>
        </div>

        <div class="muted" style="font-size: 12px">
          监听地址随部署模式自动推导（<code>standalone → 127.0.0.1</code>，<code>server → 0.0.0.0</code>），高级场景可在启动命令使用 <code>--host</code> 覆盖；修改模式或端口后需重启 <code>lagrangian-server</code> 生效。
        </div>
      </div>

      <!-- 2. Git & CodeHost Component Panel (Phase 1 Local + Phase 2 GitLab) -->
      <div v-else-if="activeSection === 'code_host'" class="card stack">
        <div class="row" style="justify-content: space-between">
          <div>
            <div class="row">
              <h2 style="margin: 0; font-size: 16px">{{ currentMeta.title }}</h2>
              <span class="badge"><code>{{ currentMeta.contract }}</code></span>
            </div>
            <span class="muted">{{ currentMeta.description }}</span>
          </div>
          <button class="primary" :disabled="saving" @click="saveCodeHostComponent">
            {{ saving ? '保存中…' : '保存本地 Git 规则' }}
          </button>
        </div>

        <div class="sub-card stack">
          <strong>本地 Git 提交与归并规则</strong>
          <label class="field">
            <span>Git 提交作者别名（逗号分隔，用于扫描本地与远端分支时筛选个人提交）</span>
            <input v-model="aliasesText" placeholder="例如：alice, alice@example.com" />
          </label>

          <label class="row" style="cursor: pointer">
            <input v-model="draft.git.auto_reconcile_rebase" type="checkbox" style="width: auto" />
            <span>启用基于 git patch-id 一对一核验的 Rebase 自动归并</span>
          </label>
        </div>

        <div class="sub-card stack">
          <div class="row" style="justify-content: space-between">
            <strong>远端代码托管连接实例 ({{ gitlabConnections.length }})</strong>
            <span class="badge">GitLab v4 / GitHub v3 · 凭据隔离存储</span>
          </div>

          <div v-if="gitlabConnections.length === 0" class="muted" style="font-size: 12px">
            尚未配置 GitLab 或 GitHub 实例。配置后可在「集成中心」浏览 MR / PR 并在任务台账拉取远端分支与已合并提交。
          </div>

          <div v-for="c in gitlabConnections" :key="c.id" class="conn-item stack">
            <div class="row" style="justify-content: space-between; flex-wrap: wrap">
              <div class="row">
                <strong>{{ c.name }}</strong>
                <span class="badge">{{ c.driver }}</span>
                <span class="badge">{{ c.auth_type }}</span>
                <span v-if="c.has_secret" class="badge" style="color: var(--accent-emerald)">已存凭据</span>
                <span
                  class="badge"
                  :style="{
                    color: !c.enabled
                      ? 'var(--text-secondary)'
                      : c.last_error
                        ? 'var(--accent-rose)'
                        : 'var(--accent-emerald)',
                  }"
                >
                  {{ !c.enabled ? '已停用' : c.last_error ? '异常' : '就绪' }}
                </span>
              </div>
              <div class="row">
                <button class="ghost" :disabled="busyId === c.id" @click="startEditConn(c)">
                  {{ editingConnId === c.id ? '收起编辑' : '编辑' }}
                </button>
                <button :disabled="busyId === c.id" @click="testConn(c)">测试连通性</button>
                <button class="ghost" :disabled="busyId === c.id" @click="toggleConn(c)">
                  {{ c.enabled ? '停用' : '启用' }}
                </button>
                <button class="ghost danger" :disabled="busyId === c.id" @click="removeConn(c)">删除</button>
              </div>
            </div>
            <div class="muted" style="font-size: 12px">
              地址：<code>{{ c.base_url }}</code>
              <span v-if="c.last_checked_at"> · 最近检测：{{ c.last_checked_at }}</span>
            </div>
            <div v-if="c.last_error" style="font-size: 12px; color: var(--accent-rose)">
              错误：{{ c.last_error }}
            </div>

            <!-- Inline CodeHost Edit Form -->
            <div v-if="editingConnId === c.id" class="form-box stack">
              <strong style="font-size: 13px">编辑 {{ c.driver === 'github' ? 'GitHub' : 'GitLab' }} 连接</strong>
              <div class="grid-even">
                <label class="field">
                  <span>连接名称</span>
                  <input v-model="editForm.name" />
                </label>
                <label class="field">
                  <span>服务地址（Base URL）</span>
                  <input v-model="editForm.base_url" />
                </label>
              </div>
              <div v-if="editForm.driver === 'gitlab'" class="grid-3-even">
                <label class="field">
                  <span>认证方式</span>
                  <select v-model="editForm.auth_type">
                    <option value="pat">Personal Access Token (PAT，推荐)</option>
                    <option value="oauth_password">OAuth2 密码登录 (/oauth/token)</option>
                  </select>
                </label>
                <label class="field">
                  <span>{{ editForm.auth_type === 'oauth_password' ? '用户名（必填）' : '用户名（可选）' }}</span>
                  <input v-model="editForm.username" />
                </label>
                <label class="field">
                  <span>新 Token / 密码（留空保持原凭据不变）</span>
                  <input v-model="editForm.secret" type="password" placeholder="不修改请留空" />
                </label>
              </div>
              <label v-else class="field">
                <span>新 GitHub Personal Access Token（留空保持原凭据不变）</span>
                <input v-model="editForm.secret" type="password" placeholder="不修改请留空" />
              </label>
              <div class="row" style="justify-content: space-between; flex-wrap: wrap">
                <span
                  class="muted"
                  style="font-size: 12px"
                  :style="{ color: isEditReadyToSave ? 'var(--accent-emerald)' : undefined }"
                >
                  {{
                    editNeedsTest
                      ? isEditReadyToSave
                        ? `✓ 连通性已通过（${editVerified.identity}）`
                        : '凭据或地址已变动（或原连接异常），请先测试连通性再保存'
                      : '仅修改名称可直接保存'
                  }}
                </span>
                <div class="row">
                  <button class="ghost" @click="cancelEditConn">取消</button>
                  <button :disabled="testingDraft || saving" @click="testEditConn">
                    {{ testingDraft ? '测试中…' : '测试连通性' }}
                  </button>
                  <button
                    class="primary"
                    :disabled="saving || testingDraft || !isEditReadyToSave"
                    @click="saveEditConn"
                  >
                    保存修改
                  </button>
                </div>
              </div>
            </div>
          </div>

          <div class="form-box stack">
            <strong style="font-size: 13px">+ 新增代码托管实例（GitLab / GitHub）</strong>
            <div class="grid-3-even">
              <label class="field">
                <span>平台类型</span>
                <select v-model="gitlabForm.driver" @change="onCodeHostDriverChange">
                  <option value="gitlab">GitLab (REST API v4)</option>
                  <option value="github">GitHub (REST API v3)</option>
                </select>
              </label>
              <label class="field">
                <span>连接名称</span>
                <input
                  v-model="gitlabForm.name"
                  :placeholder="gitlabForm.driver === 'github' ? '例如：个人 GitHub' : '例如：主代码仓 GitLab'"
                />
              </label>
              <label class="field">
                <span>{{ gitlabForm.driver === 'github' ? 'API 地址（公有云填 https://api.github.com）' : '服务地址（Base URL）' }}</span>
                <input
                  v-model="gitlabForm.base_url"
                  :placeholder="gitlabForm.driver === 'github' ? 'https://api.github.com' : 'https://gitlab.example.com'"
                />
              </label>
            </div>
            <div v-if="gitlabForm.driver === 'gitlab'" class="grid-3-even">
              <label class="field">
                <span>认证方式</span>
                <select v-model="gitlabForm.auth_type">
                  <option value="pat">Personal Access Token (PAT，推荐)</option>
                  <option value="oauth_password">OAuth2 密码登录 (/oauth/token)</option>
                </select>
              </label>
              <label class="field">
                <span>{{ gitlabForm.auth_type === 'oauth_password' ? '用户名（必填）' : '用户名（PAT 可留空）' }}</span>
                <input
                  v-model="gitlabForm.username"
                  :placeholder="gitlabForm.auth_type === 'oauth_password' ? 'GitLab 登录用户名' : '可选'"
                />
              </label>
              <label class="field">
                <span>{{
                  gitlabForm.auth_type === 'oauth_password'
                    ? '登录密码（仅换取 OAuth Token，不存明文密码）'
                    : 'Personal Access Token（需 read_api 权限）'
                }}</span>
                <input
                  v-model="gitlabForm.secret"
                  type="password"
                  :placeholder="gitlabForm.auth_type === 'oauth_password' ? '输入 GitLab 登录密码' : 'glpat-...'"
                />
              </label>
            </div>
            <label v-else class="field">
              <span>GitHub Personal Access Token（需 repo 权限，默认 PAT 认证）</span>
              <input v-model="gitlabForm.secret" type="password" placeholder="ghp_... 或 github_pat_..." />
            </label>
            <div v-if="gitlabForm.driver === 'gitlab' && gitlabForm.auth_type === 'oauth_password'" class="muted" style="font-size: 12px">
              GitLab REST API v4 不支持账号密码 Basic Auth；此模式通过 <code>POST /oauth/token</code> 换取临时会话令牌。若实例禁用密码授权或账号已开启 2FA，请改用 PAT。
            </div>
            <div class="row" style="justify-content: space-between; flex-wrap: wrap">
              <span
                class="muted"
                style="font-size: 12px"
                :style="{ color: isGitLabDraftReady ? 'var(--accent-emerald)' : undefined }"
              >
                {{
                  isGitLabDraftReady
                    ? `✓ 连通性已通过（${gitlabDraftVerified.identity}）`
                    : '请先测试连通性，通过后才允许保存连接'
                }}
              </span>
              <div class="row">
                <button :disabled="testingDraft || saving" @click="testGitLabDraft">
                  {{ testingDraft ? '测试中…' : '测试连通性' }}
                </button>
                <button
                  class="primary"
                  :disabled="saving || testingDraft || !isGitLabDraftReady"
                  @click="addGitLabConnection"
                >
                  添加 {{ gitlabForm.driver === 'github' ? 'GitHub' : 'GitLab' }} 连接
                </button>
              </div>
            </div>
          </div>
        </div>
      </div>

      <!-- 3. IssueTracker (Jira) Component Panel (Phase 2) -->
      <div v-else-if="activeSection === 'issue_tracker'" class="card stack">
        <div class="row" style="justify-content: space-between">
          <div>
            <div class="row">
              <h2 style="margin: 0; font-size: 16px">{{ currentMeta.title }}</h2>
              <span class="badge"><code>{{ currentMeta.contract }}</code></span>
              <span class="badge">REST API v2</span>
            </div>
            <span class="muted">{{ currentMeta.description }}</span>
          </div>
        </div>

        <div class="sub-card stack">
          <div class="row" style="justify-content: space-between">
            <strong>Jira 连接实例 ({{ jiraConnections.length }})</strong>
            <span class="badge">支持任意项目与自定义状态白名单</span>
          </div>

          <div v-if="jiraConnections.length === 0" class="muted" style="font-size: 12px">
            尚未配置 Jira 实例。添加后可在「集成中心」按自定义状态白名单检索工单、标记本地搁置/复测状态并关联任务。
          </div>

          <div v-for="c in jiraConnections" :key="c.id" class="conn-item stack">
            <div class="row" style="justify-content: space-between; flex-wrap: wrap">
              <div class="row">
                <strong>{{ c.name }}</strong>
                <span class="badge">{{ c.auth_type }}</span>
                <span v-if="c.has_secret" class="badge" style="color: var(--accent-emerald)">已存凭据</span>
                <span
                  class="badge"
                  :style="{
                    color: !c.enabled
                      ? 'var(--text-secondary)'
                      : c.last_error
                        ? 'var(--accent-rose)'
                        : 'var(--accent-emerald)',
                  }"
                >
                  {{ !c.enabled ? '已停用' : c.last_error ? '异常' : '就绪' }}
                </span>
              </div>
              <div class="row">
                <button class="ghost" :disabled="busyId === c.id" @click="startEditConn(c)">
                  {{ editingConnId === c.id ? '收起编辑' : '编辑' }}
                </button>
                <button :disabled="busyId === c.id" @click="testConn(c)">测试连通性</button>
                <button class="ghost" :disabled="busyId === c.id" @click="toggleConn(c)">
                  {{ c.enabled ? '停用' : '启用' }}
                </button>
                <button class="ghost danger" :disabled="busyId === c.id" @click="removeConn(c)">删除</button>
              </div>
            </div>
            <div class="muted" style="font-size: 12px">
              地址：<code>{{ c.base_url }}</code>
              <span v-if="c.options?.default_project"> · 默认项目：<code>{{ c.options.default_project }}</code></span>
              <span v-if="c.options?.inspection_statuses"> · 巡检状态白名单：{{ c.options.inspection_statuses }}</span>
            </div>
            <div v-if="c.last_error" style="font-size: 12px; color: var(--accent-rose)">
              错误：{{ c.last_error }}
            </div>

            <!-- Inline Jira Edit Form -->
            <div v-if="editingConnId === c.id" class="form-box stack">
              <strong style="font-size: 13px">编辑 Jira 连接</strong>
              <div class="grid-even">
                <label class="field">
                  <span>连接名称</span>
                  <input v-model="editForm.name" />
                </label>
                <label class="field">
                  <span>服务地址（Base URL）</span>
                  <input v-model="editForm.base_url" />
                </label>
              </div>
              <div class="grid-3-even">
                <label class="field">
                  <span>认证方式</span>
                  <select v-model="editForm.auth_type">
                    <option value="pat">Bearer Token (PAT)</option>
                    <option value="basic">Basic Auth (账号/API Token)</option>
                  </select>
                </label>
                <label class="field">
                  <span>用户名（Basic 必填：Server 填短用户名，Cloud 填邮箱）</span>
                  <input v-model="editForm.username" placeholder="Jira Server 填短用户名，Jira Cloud 填邮箱" />
                </label>
                <label class="field">
                  <span>新 Token / 密码（留空保持原凭据不变）</span>
                  <input v-model="editForm.secret" type="password" placeholder="不修改请留空" />
                </label>
              </div>
              <div class="grid-even">
                <label class="field">
                  <span>默认项目键（可选）</span>
                  <input v-model="editForm.default_project" placeholder="留空表示跨项目查询" />
                </label>
                <label class="field">
                  <span>默认巡检状态白名单（留空不限状态，逗号分隔）</span>
                  <input
                    v-model="editForm.inspection_statuses"
                    placeholder="留空不限状态；例如：开放, 处理中, 重新打开"
                  />
                </label>
              </div>
              <div v-if="loadingEditStatuses" class="muted" style="font-size: 12px">
                正在读取当前 Jira 实例的可选状态列表…
              </div>
              <div v-else-if="editVerified.statuses.length" class="stack" style="gap: 6px">
                <span class="muted" style="font-size: 12px">
                  已从当前 Jira 实例读取到以下状态（点击快速加入/移出白名单）：
                </span>
                <div class="row" style="flex-wrap: wrap; gap: 6px">
                  <button
                    v-for="st in editVerified.statuses"
                    :key="st"
                    type="button"
                    :class="{ primary: editSelectedJiraStatuses.includes(st) }"
                    style="padding: 3px 9px; font-size: 12px"
                    @click="toggleEditJiraStatusChip(st)"
                  >
                    {{ editSelectedJiraStatuses.includes(st) ? '✓ ' : '+ ' }}{{ st }}
                  </button>
                </div>
              </div>
              <div class="row" style="justify-content: space-between; flex-wrap: wrap">
                <span
                  class="muted"
                  style="font-size: 12px"
                  :style="{ color: isEditReadyToSave ? 'var(--accent-emerald)' : undefined }"
                >
                  {{
                    editNeedsTest
                      ? isEditReadyToSave
                        ? `✓ 连通性已通过（${editVerified.identity}）`
                        : '凭据或地址已变动（或原连接异常），请先测试连通性再保存'
                      : '仅修改名称、项目或白名单可直接保存（也可点测试以拉取状态列表）'
                  }}
                </span>
                <div class="row">
                  <button class="ghost" @click="cancelEditConn">取消</button>
                  <button :disabled="testingDraft || saving" @click="testEditConn">
                    {{ testingDraft ? '测试中…' : '测试连通性' }}
                  </button>
                  <button
                    class="primary"
                    :disabled="saving || testingDraft || !isEditReadyToSave"
                    @click="saveEditConn"
                  >
                    保存修改
                  </button>
                </div>
              </div>
            </div>
          </div>

          <div class="form-box stack">
            <strong style="font-size: 13px">+ 新增 Jira 实例</strong>
            <div class="grid-even">
              <label class="field">
                <span>连接名称</span>
                <input v-model="jiraForm.name" placeholder="例如：研发 Jira" />
              </label>
              <label class="field">
                <span>服务地址（Base URL）</span>
                <input v-model="jiraForm.base_url" placeholder="https://jira.example.com" />
              </label>
            </div>
            <div class="grid-3-even">
              <label class="field">
                <span>认证方式</span>
                <select v-model="jiraForm.auth_type">
                  <option value="pat">Bearer Token (PAT)</option>
                  <option value="basic">Basic Auth (账号/API Token)</option>
                </select>
              </label>
              <label class="field">
                <span>用户名（Basic 必填：Server 填短用户名，Cloud 填邮箱）</span>
                <input v-model="jiraForm.username" placeholder="Jira Server 填短用户名，Jira Cloud 填邮箱" />
              </label>
              <label class="field">
                <span>Token / 密码（仅入安全存储）</span>
                <input v-model="jiraForm.secret" type="password" placeholder="输入 Token 或密码" />
              </label>
            </div>
            <div class="grid-even">
              <label class="field">
                <span>默认项目键（可选，例如 PROJ）</span>
                <input v-model="jiraForm.default_project" placeholder="留空表示跨项目查询" />
              </label>
              <label class="field">
                <span>默认巡检状态白名单（留空不限状态，多个用逗号分隔）</span>
                <input
                  v-model="jiraForm.inspection_statuses"
                  placeholder="留空不限状态；例如：开放, 处理中, 重新打开"
                />
              </label>
            </div>
            <div v-if="isJiraDraftReady && jiraDraftVerified.statuses.length" class="stack" style="gap: 6px">
              <span class="muted" style="font-size: 12px">
                已从当前 Jira 实例读取到以下状态（点击快速加入/移出白名单）：
              </span>
              <div class="row" style="flex-wrap: wrap; gap: 6px">
                <button
                  v-for="st in jiraDraftVerified.statuses"
                  :key="st"
                  type="button"
                  :class="{ primary: selectedJiraStatuses.includes(st) }"
                  style="padding: 3px 9px; font-size: 12px"
                  @click="toggleJiraStatusChip(st)"
                >
                  {{ selectedJiraStatuses.includes(st) ? '✓ ' : '+ ' }}{{ st }}
                </button>
              </div>
            </div>
            <div class="row" style="justify-content: space-between; flex-wrap: wrap">
              <span
                class="muted"
                style="font-size: 12px"
                :style="{ color: isJiraDraftReady ? 'var(--accent-emerald)' : undefined }"
              >
                {{
                  isJiraDraftReady
                    ? `✓ 连通性已通过（${jiraDraftVerified.identity}）`
                    : '请先测试连通性，通过后才允许保存连接'
                }}
              </span>
              <div class="row">
                <button :disabled="testingDraft || saving" @click="testJiraDraft">
                  {{ testingDraft ? '测试中…' : '测试连通性' }}
                </button>
                <button
                  class="primary"
                  :disabled="saving || testingDraft || !isJiraDraftReady"
                  @click="addJiraConnection"
                >
                  添加 Jira 连接
                </button>
              </div>
            </div>
          </div>
        </div>
      </div>

      <!-- 4. KnowledgeBase Component Panel (Phase 2) -->
      <div v-else-if="activeSection === 'knowledge_base'" class="card stack">
        <div class="row" style="justify-content: space-between">
          <div>
            <div class="row">
              <h2 style="margin: 0; font-size: 16px">{{ currentMeta.title }}</h2>
              <span class="badge"><code>{{ currentMeta.contract }}</code></span>
              <span class="badge">SQLite FTS5</span>
            </div>
            <span class="muted">{{ currentMeta.description }}</span>
          </div>
        </div>

        <div class="sub-card stack">
          <div class="row" style="justify-content: space-between">
            <strong>已配置知识库 ({{ knowledgeBases.length }})</strong>
            <span class="badge">支持本地目录与远端 Git 双向同步</span>
          </div>

          <div v-if="knowledgeBases.length === 0" class="muted" style="font-size: 12px">
            尚未配置知识库。添加本地 Markdown 目录或远端 Git 仓库后，系统将自动建立 FTS5 全文索引并在「知识库」视图中可用。
          </div>

          <div v-for="kb in knowledgeBases" :key="kb.id" class="conn-item stack">
            <div class="row" style="justify-content: space-between; flex-wrap: wrap">
              <div class="row">
                <strong>{{ kb.name }}</strong>
                <span class="badge">{{ kb.source_type === 'local_dir' ? '本地目录' : '远端 Git' }}</span>
                <span class="badge">{{ kb.readonly ? '只读' : '可编辑' }}</span>
                <span class="badge">{{ kb.doc_count }} 篇文档</span>
                <span v-if="kb.last_commit_sha" class="badge"><code>{{ kb.last_commit_sha.slice(0, 8) }}</code></span>
              </div>
              <div class="row">
                <button :disabled="busyId === kb.id" @click="syncKB(kb)">
                  {{ busyId === kb.id ? '同步中…' : '立即同步' }}
                </button>
                <button class="ghost danger" :disabled="busyId === kb.id" @click="removeKB(kb)">移除</button>
              </div>
            </div>
            <div class="muted" style="font-size: 12px">
              源位置：<code>{{ kb.location }}</code>
              <span v-if="kb.branch"> · 分支：<code>{{ kb.branch }}</code></span>
              <span v-if="kb.last_synced_at"> · 最近同步：{{ kb.last_synced_at }}</span>
            </div>
            <div v-if="kb.last_error" style="font-size: 12px; color: var(--accent-rose)">
              同步错误：{{ kb.last_error }}
            </div>
          </div>

          <div class="form-box stack">
            <strong style="font-size: 13px">+ 新增知识库</strong>
            <div class="grid-even">
              <label class="field">
                <span>知识库名称</span>
                <input v-model="kbForm.name" placeholder="例如：工程规范手册 / 个人架构笔记" />
              </label>
              <label class="field">
                <span>来源类型</span>
                <select v-model="kbForm.source_type">
                  <option value="local_dir">local_dir（本地 Markdown 目录）</option>
                  <option value="remote_git">remote_git（远端 Git 仓库，支持可写自动推送或只读）</option>
                </select>
              </label>
            </div>
            <label class="field">
              <span>{{ kbForm.source_type === 'local_dir' ? '本地目录绝对路径' : 'Git 仓库地址（HTTP/HTTPS/SSH/本地路径）' }}</span>
              <input
                v-model="kbForm.location"
                :placeholder="kbForm.source_type === 'local_dir' ? '/path/to/docs' : 'https://git.example.com/team/wiki.git'"
              />
            </label>
            <div v-if="kbForm.source_type === 'remote_git'" class="grid-even">
              <label class="field">
                <span>跟踪分支（可选，留空用默认分支）</span>
                <input v-model="kbForm.branch" placeholder="main" />
              </label>
              <label class="field">
                <span>访问凭据 Token（私有 HTTPS 仓库必填，可写模式需具备 write_repository 权限）</span>
                <input v-model="kbForm.secret" type="password" placeholder="公开或 SSH 仓库可留空" />
              </label>
            </div>
            <label class="row" style="cursor: pointer">
              <input v-model="kbForm.readonly" type="checkbox" style="width: auto" />
              <span>{{
                kbForm.source_type === 'remote_git'
                  ? '以只读模式挂载（取消勾选则保存文档时自动安全变基并 commit + push 回远端分支）'
                  : '以只读模式挂载（禁止在页面中编辑写入）'
              }}</span>
            </label>
            <div class="row" style="justify-content: flex-end">
              <button class="primary" :disabled="saving" @click="addKnowledgeBase">
                添加并建立索引
              </button>
            </div>
          </div>
        </div>
      </div>

      <!-- 5. Agent Source & Workstation Sync Panel (Phase 3: Workstation-First Master-Detail) -->
      <div v-else-if="activeSection === 'agent_source'" class="card stack">
        <div class="row" style="justify-content: space-between; flex-wrap: wrap">
          <div>
            <div class="row">
              <h2 style="margin: 0; font-size: 16px">{{ currentMeta.title }}</h2>
              <span class="badge"><code>{{ currentMeta.contract }}</code></span>
              <span class="badge">Codex / Antigravity</span>
            </div>
            <span class="muted">
              先添加或选择工作节点，再管理该节点专属的对话源配置；服务端保存的最新配置对远端代理与本机扫描统一生效。
            </span>
          </div>
          <button class="primary" @click="showAddWorkstation = !showAddWorkstation">
            {{ showAddWorkstation ? '收起表单' : '+ 添加工作节点' }}
          </button>
        </div>

        <!-- Section 1: Workstation Nodes (Always Visible) -->
        <div class="sub-card stack">
          <div class="row" style="justify-content: space-between; flex-wrap: wrap">
            <strong>工作节点 ({{ workstations.length }})</strong>
            <span class="muted" style="font-size: 12px">
              点击工作节点切换查看和编辑其专属对话源
            </span>
          </div>

          <!-- Add Workstation Form -->
          <div v-if="showAddWorkstation || workstations.length === 0" class="form-box stack">
            <strong style="font-size: 13px">+ 添加工作节点</strong>
            <div :class="draft.server.mode === 'server' ? 'grid-even' : 'stack'">
              <label v-if="draft.server.mode === 'server'" class="field">
                <span>节点类型</span>
                <select v-model="newWorkstationForm.mode">
                  <option value="remote_push">远端工作节点（开发机运行 lagrangian-agent 推送）</option>
                  <option value="local_direct">本机直连节点（直接扫描当前服务端主机磁盘）</option>
                </select>
              </label>
              <label class="field">
                <span>
                  {{
                    draft.server.mode === 'server' && newWorkstationForm.mode === 'remote_push'
                      ? '工作节点名称（必填）'
                      : '工作节点名称（可选，留空自动使用主机名）'
                  }}
                </span>
                <input
                  v-model="newWorkstationForm.name"
                  :placeholder="
                    draft.server.mode === 'server' && newWorkstationForm.mode === 'remote_push'
                      ? '例如：MacBook-Pro / Linux-Dev'
                      : '例如：本机工作台'
                  "
                />
              </label>
            </div>
            <div class="row" style="justify-content: flex-end">
              <button class="primary" :disabled="saving" @click="addWorkstation">
                {{
                  draft.server.mode === 'server' && newWorkstationForm.mode === 'remote_push'
                    ? '创建远端工作节点'
                    : '添加本机工作节点'
                }}
              </button>
            </div>
          </div>

          <div v-if="workstations.length === 0" class="muted" style="font-size: 12px">
            尚未配置工作节点。请先在上方添加一个工作节点，添加后将展开该节点的对话源配置。
          </div>

          <div v-else class="stack" style="gap: 8px">
            <div
              v-for="ws in workstations"
              :key="ws.id"
              class="ws-card row"
              :class="{ selected: selectedWorkstationId === ws.id }"
              style="justify-content: space-between; flex-wrap: wrap"
              @click="selectWorkstation(ws.id)"
            >
              <div class="stack" style="gap: 4px">
                <div class="row" style="flex-wrap: wrap">
                  <strong>{{ ws.name }}</strong>
                  <span class="badge">{{ ws.mode === 'local_direct' ? '本机直连' : '远端代理' }}</span>
                  <span class="badge" :style="{ color: workstationStatusColor(ws) }">
                    {{ workstationStatusLabel(ws) }}
                  </span>
                  <span v-if="ws.os && ws.os !== 'unknown'" class="badge">{{ ws.os }}/{{ ws.arch }}</span>
                  <span class="badge">对话源 {{ ws.sources?.length || 0 }}</span>
                  <span v-if="(ws.source_counts?.codex || 0) > 0" class="badge">
                    codex: {{ ws.source_counts.codex }}
                  </span>
                  <span v-if="(ws.source_counts?.antigravity || 0) > 0" class="badge">
                    antigravity: {{ ws.source_counts.antigravity }}
                  </span>
                  <span v-if="ws.thread_count === 0" class="badge">0 条对话</span>
                </div>
                <div class="muted" style="font-size: 12px">
                  ID: <code>{{ ws.id }}</code>
                  <span v-if="ws.last_heartbeat_at && !ws.last_heartbeat_at.startsWith('0001-')">
                    · 最近心跳: {{ ws.last_heartbeat_at }}
                  </span>
                  <span v-else> · 等待工作机运行 lagrangian-agent 首次接入</span>
                </div>
              </div>
              <button
                class="ghost danger"
                :disabled="busyId === ws.id"
                @click.stop="removeWorkstation(ws)"
              >
                移除
              </button>
            </div>
          </div>
        </div>

        <!-- Section 2: Selected Workstation's Dedicated Agent Sources (Hidden when no workstations) -->
        <div v-if="selectedWorkstation" class="sub-card stack">
          <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
            <div class="row" style="flex-wrap: wrap">
              <strong>「{{ selectedWorkstation.name }}」的对话源 ({{ selectedWorkstation.sources?.length || 0 }})</strong>
              <span class="badge">
                {{ selectedWorkstation.mode === 'local_direct' ? '本机直连扫描' : '服务端配置下发优先' }}
              </span>
              <span class="badge">仅同步脱敏索引与证据，原始对话留存工作机</span>
            </div>
            <button
              v-if="selectedWorkstation.mode === 'local_direct'"
              class="primary"
              :disabled="syncingLocalAgents || saving"
              @click="syncSelectedLocalWorkstation"
            >
              {{ syncingLocalAgents ? '本机扫描中…' : '立即扫描该节点对话' }}
            </button>
          </div>

          <!-- Per-Node Sources List -->
          <div v-if="selectedWorkstation.sources.length === 0" class="muted" style="font-size: 12px">
            {{
              selectedWorkstation.mode === 'remote_push'
                ? '该远端节点尚未登记对话源。可在目标工作机运行 lagrangian-agent 自动注册，或在下方提前为该节点预配对话源。'
                : '该本机节点尚未添加对话源，请在下方添加 Codex 或 Antigravity 目录。'
            }}
          </div>

          <div
            v-for="src in selectedWorkstation.sources"
            :key="src.id"
            class="conn-item stack"
          >
            <template v-if="editingSourceId === src.id">
              <div class="grid-even">
                <label class="field">
                  <span>显示名称</span>
                  <input v-model="editSourceForm.name" />
                </label>
                <label class="field">
                  <span>最大扫描条数</span>
                  <input v-model.number="editSourceForm.max_threads" type="number" min="1" max="500" />
                </label>
              </div>
              <label class="field">
                <span>数据目录（留空使用工作机系统默认目录 {{ src.driver === 'codex' ? '~/.codex' : '~/.gemini/antigravity' }}）</span>
                <input
                  v-model="editSourceForm.base_dir"
                  :placeholder="src.driver === 'codex' ? '~/.codex' : '~/.gemini/antigravity'"
                />
              </label>
              <div class="row" style="gap: 16px; flex-wrap: wrap">
                <label class="row" style="cursor: pointer">
                  <input v-model="editSourceForm.enabled" type="checkbox" style="width: auto" />
                  <span>启用同步</span>
                </label>
                <label class="row" style="cursor: pointer">
                  <input v-model="editSourceForm.redact_secrets" type="checkbox" style="width: auto" />
                  <span>启用敏感凭据脱敏</span>
                </label>
              </div>
              <div class="row" style="justify-content: flex-end">
                <button class="ghost" @click="cancelEditSource">取消</button>
                <button class="primary" :disabled="saving" @click="saveEditSource(src)">保存修改</button>
              </div>
            </template>

            <template v-else>
              <div class="row" style="justify-content: space-between; flex-wrap: wrap">
                <div class="row" style="flex-wrap: wrap">
                  <strong>{{ src.name }}</strong>
                  <span class="badge">{{ src.driver }}</span>
                  <span
                    class="badge"
                    :style="{ color: src.enabled ? 'var(--accent-emerald)' : undefined }"
                  >
                    {{ src.enabled ? '已启用' : '已停用' }}
                  </span>
                  <span class="badge">{{ src.thread_count || 0 }} 条对话</span>
                </div>
                <div class="row">
                  <button :disabled="saving" @click="startEditSource(src)">编辑</button>
                  <button :disabled="saving" @click="toggleWorkstationSource(src)">
                    {{ src.enabled ? '停用' : '启用' }}
                  </button>
                  <button class="ghost danger" :disabled="saving" @click="removeWorkstationSource(src)">
                    删除
                  </button>
                </div>
              </div>
              <div class="muted" style="font-size: 12px">
                目录：<code>{{ src.base_dir || (src.driver === 'codex' ? '~/.codex（默认规则）' : '~/.gemini/antigravity（默认规则）') }}</code>
                · 脱敏：{{ src.redact_secrets ? '开启' : '关闭' }}
                · 上限：{{ src.max_threads || 60 }} 条
              </div>
            </template>
          </div>

          <!-- Add New Source For Currently Selected Workstation -->
          <div class="form-box stack">
            <strong style="font-size: 13px">+ 为「{{ selectedWorkstation.name }}」新增对话源</strong>
            <div class="grid-even">
              <label class="field">
                <span>Agent 驱动</span>
                <select v-model="agentSourceForm.driver">
                  <option value="codex">Codex (rollout JSONL / history)</option>
                  <option value="antigravity">Antigravity (brain transcript & artifacts)</option>
                </select>
              </label>
              <label class="field">
                <span>显示名称（可选）</span>
                <input v-model="agentSourceForm.name" placeholder="例如：Codex / Antigravity" />
              </label>
            </div>
            <label class="field">
              <span>
                {{
                  selectedWorkstation.mode === 'remote_push'
                    ? '目标工作机数据目录（可选，留空走该工作机默认目录）'
                    : '本机数据目录（可选，留空走系统默认目录）'
                }}
              </span>
              <input
                v-model="agentSourceForm.base_dir"
                :placeholder="agentSourceForm.driver === 'codex' ? '~/.codex' : '~/.gemini/antigravity'"
              />
            </label>
            <label class="row" style="cursor: pointer">
              <input v-model="agentSourceForm.redact_secrets" type="checkbox" style="width: auto" />
              <span>启用隐私脱敏规则（自动抹除 Token、密码与密钥片段，仅上报索引与结构化证据）</span>
            </label>
            <div class="row" style="justify-content: flex-end">
              <button class="primary" :disabled="saving" @click="addSourceToSelectedWorkstation">
                添加到当前工作节点
              </button>
            </div>
          </div>
        </div>
      </div>

      <!-- 6. Universal MCP Gateway Panel (Phase 3) -->
      <div v-else-if="activeSection === 'mcp_gateway'" class="card stack">
        <div class="row" style="justify-content: space-between; flex-wrap: wrap">
          <div>
            <div class="row">
              <h2 style="margin: 0; font-size: 16px">{{ currentMeta.title }}</h2>
              <span class="badge"><code>{{ currentMeta.contract }}</code></span>
              <span class="badge">JSON-RPC 2.0 · /mcp</span>
            </div>
            <span class="muted">{{ currentMeta.description }}</span>
          </div>
          <button class="primary" :disabled="saving" @click="saveMCPConfig">保存 MCP 网关配置</button>
        </div>

        <div class="sub-card stack">
          <strong>网关开关与安全权限</strong>
          <label class="row" style="cursor: pointer">
            <input v-model="draft.components.mcp.enabled" type="checkbox" style="width: auto" />
            <span>启用通用 MCP 网关（对外开放 <code>/mcp</code> Streamable HTTP / SSE 端点）</span>
          </label>

          <div class="grid-even">
            <label class="field">
              <span>首选传输模式</span>
              <select v-model="draft.components.mcp.transport">
                <option value="http_sse">http_sse（跨主机 Streamable HTTP / SSE，推荐 server 模式）</option>
                <option value="stdio">stdio（本机标准输入输出，配合 lagrangian-mcp 使用）</option>
              </select>
            </label>
            <div class="field">
              <span>当前端点地址</span>
              <input :value="`${currentOrigin}/mcp`" readonly />
            </div>
          </div>

          <label class="row" style="cursor: pointer">
            <input v-model="draft.components.mcp.allow_write" type="checkbox" style="width: auto" />
            <span>
              允许外部 MCP 客户端执行写操作（<code>allow_write</code>：开启后开放创建/更新任务、追加进展、写入可写知识库与关联 Agent 对话工具；关闭时严格保持只读）
            </span>
          </label>
        </div>

        <div class="sub-card stack">
          <div class="row" style="justify-content: space-between; flex-wrap: wrap">
            <div>
              <strong>客户端独立 API Token ({{ mcpClients.length }})</strong>
              <div class="muted" style="font-size: 12px">
                为不同 Agent / IDE 分别签发仅限 <code>/mcp</code> 使用的独立 Token（仅存哈希），支持按客户端控制只读/读写、停用与轮换，不暴露主管理令牌。
              </div>
            </div>
          </div>

          <div class="row" style="flex-wrap: wrap; gap: 8px; align-items: center">
            <input
              v-model="newMCPClientForm.name"
              placeholder="客户端名称，例如 Codex-MacBook / Antigravity / Claude"
              style="flex: 1; min-width: 220px"
            />
            <label class="row" style="cursor: pointer; font-size: 12px">
              <input v-model="newMCPClientForm.allow_write" type="checkbox" style="width: auto" />
              <span>允许写操作</span>
            </label>
            <button class="primary" :disabled="saving" @click="createMCPClientToken">签发独立 Token</button>
          </div>

          <div v-if="issuedMCPToken" class="conn-item stack" style="border-color: var(--accent-emerald)">
            <div class="row" style="justify-content: space-between; flex-wrap: wrap">
              <strong style="color: var(--accent-emerald)">
                新签发 Token（{{ issuedMCPToken.name }} · 明文仅显示一次，下方配置片段已自动代入）
              </strong>
              <div class="row">
                <button @click="copySnippet(issuedMCPToken.token, `${issuedMCPToken.name} Token`)">复制 Token</button>
                <button @click="issuedMCPToken = null">收起</button>
              </div>
            </div>
            <code style="word-break: break-all; font-size: 12px">{{ issuedMCPToken.token }}</code>
          </div>

          <div v-if="mcpClients.length > 0" class="stack" style="gap: 8px">
            <div v-for="client in mcpClients" :key="client.id" class="conn-item row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
              <div class="stack" style="gap: 2px">
                <div class="row" style="gap: 6px; flex-wrap: wrap">
                  <strong>{{ client.name }}</strong>
                  <span class="badge"><code>{{ client.token_prefix }}</code></span>
                  <span class="badge" :style="{ color: client.enabled ? 'var(--accent-emerald)' : 'var(--accent-rose)' }">
                    {{ client.enabled ? '已启用' : '已停用' }}
                  </span>
                  <span class="badge" :style="{ color: client.allow_write ? 'var(--accent-amber)' : 'var(--accent-cyan)' }">
                    {{ client.allow_write ? '可读写' : '仅只读' }}
                  </span>
                </div>
                <span class="muted" style="font-size: 11px">
                  最近调用：{{ client.last_used_at ? new Date(client.last_used_at).toLocaleString() : '尚未使用' }}
                </span>
              </div>
              <div class="row" style="gap: 6px">
                <button :disabled="busyId === client.id" @click="toggleMCPClientWrite(client)">
                  {{ client.allow_write ? '降为只读' : '授予写权限' }}
                </button>
                <button :disabled="busyId === client.id" @click="toggleMCPClientEnabled(client)">
                  {{ client.enabled ? '停用' : '启用' }}
                </button>
                <button :disabled="busyId === client.id" @click="rotateMCPClient(client)">轮换</button>
                <button class="danger" :disabled="busyId === client.id" @click="removeMCPClient(client)">删除</button>
              </div>
            </div>
          </div>
          <span v-else class="muted" style="font-size: 12px">
            尚未签发独立客户端 Token（当前仍兼容使用服务端主 Bearer Token 访问 <code>/mcp</code>）。
          </span>
        </div>

        <div class="sub-card stack">
          <div class="row" style="justify-content: space-between">
            <strong>当前暴露的 MCP Tools 白名单 ({{ mcpToolsInfo?.tools?.length || 0 }})</strong>
            <span class="badge" :style="{ color: mcpToolsInfo?.allow_write ? 'var(--accent-amber)' : 'var(--accent-emerald)' }">
              {{ mcpToolsInfo?.allow_write ? '读写权限已开启' : '仅只读工具' }}
            </span>
          </div>
          <div class="tools-grid">
            <div v-for="tool in mcpToolsInfo?.tools || []" :key="tool.name" class="tool-card">
              <code>{{ tool.name }}</code>
              <span class="muted" style="font-size: 12px">{{ tool.description }}</span>
            </div>
          </div>
        </div>

        <div class="sub-card stack">
          <div class="row" style="justify-content: space-between">
            <strong>MCP 客户端配置片段：方式 A — 跨主机 Streamable HTTP</strong>
            <button @click="copySnippet(mcpHttpSnippet, 'MCP HTTP 配置')">复制 JSON</button>
          </div>
          <pre class="code-box">{{ mcpHttpSnippet }}</pre>

          <div class="row" style="justify-content: space-between; margin-top: 6px">
            <strong>MCP 客户端配置片段：方式 B — 本地 stdio 桥接（Codex / Antigravity / Cursor / Claude）</strong>
            <button @click="copySnippet(mcpStdioSnippet, 'MCP stdio 配置')">复制 JSON</button>
          </div>
          <pre class="code-box">{{ mcpStdioSnippet }}</pre>
          <span v-if="copiedTip" class="muted" style="font-size: 12px; color: var(--accent-emerald)">{{ copiedTip }}</span>
        </div>
      </div>

      <!-- 7. Phase 4 Component Slot Info Panels -->
      <div v-else class="card stack">
        <div class="row" style="justify-content: space-between">
          <div>
            <div class="row">
              <h2 style="margin: 0; font-size: 16px">{{ currentMeta.title }}</h2>
              <span class="badge"><code>{{ currentMeta.contract }}</code></span>
              <span class="badge">{{ currentMeta.phase }}</span>
            </div>
            <span class="muted">{{ currentMeta.description }}</span>
          </div>
        </div>

        <div class="sub-card stack">
          <div class="row" style="justify-content: space-between">
            <strong>当前运行时状态</strong>
            <span class="badge">{{ statusByKind.get(activeSection)?.state || 'disabled' }}</span>
          </div>
          <p class="muted" style="margin: 0">
            {{ statusByKind.get(activeSection)?.detail || '尚未配置组件实例' }}
          </p>
          <p class="muted" style="margin: 0; font-size: 12px">
            该组件的接口契约与配置槽位已预留，具体适配器表单与连通性测试将在
            <strong>{{ currentMeta.phase }}</strong> 落地。
          </p>
        </div>
      </div>
    </section>
  </div>
</template>

<style scoped>
.settings-layout {
  display: grid;
  grid-template-columns: 260px 1fr;
  gap: 14px;
  align-items: start;
}
.nav-item {
  display: flex;
  flex-direction: column;
  align-items: flex-start;
  gap: 4px;
  width: 100%;
  text-align: left;
  background: rgba(7, 11, 20, 0.4);
  border: 1px solid var(--border-subtle);
  padding: 9px 10px;
}
.nav-item.active {
  border-color: var(--accent-cyan);
  background: rgba(56, 189, 248, 0.12);
}
.sub-card {
  background: rgba(7, 11, 20, 0.45);
  border: 1px solid var(--border-subtle);
  border-radius: 8px;
  padding: 12px 14px;
}
.conn-item {
  border: 1px solid var(--border-subtle);
  border-radius: 8px;
  padding: 10px 12px;
  background: rgba(15, 23, 42, 0.55);
}
.ws-card {
  border: 1px solid var(--border-subtle);
  border-radius: 8px;
  padding: 10px 12px;
  background: rgba(15, 23, 42, 0.55);
  cursor: pointer;
  transition: border-color 0.15s ease, background 0.15s ease;
}
.ws-card:hover {
  border-color: rgba(56, 189, 248, 0.55);
}
.ws-card.selected {
  border-color: var(--accent-cyan);
  background: rgba(56, 189, 248, 0.12);
}
.form-box {
  border-top: 1px dashed var(--border-strong);
  padding-top: 12px;
  margin-top: 4px;
}
.grid-2 {
  display: grid;
  grid-template-columns: 1fr 160px;
  gap: 10px;
}
.grid-even {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 10px;
}
.grid-3-even {
  display: grid;
  grid-template-columns: 1fr 1fr 1fr;
  gap: 10px;
}
.status-row {
  display: grid;
  grid-template-columns: 130px 1fr 140px 44px auto;
  gap: 8px;
  align-items: center;
}
.color-input {
  padding: 2px;
  height: 32px;
  cursor: pointer;
}
.field {
  display: flex;
  flex-direction: column;
  gap: 4px;
}
.field span {
  font-size: 12px;
  color: var(--text-secondary);
}
.code-box {
  margin: 0;
  padding: 10px 12px;
  border-radius: 8px;
  background: rgba(2, 6, 23, 0.85);
  border: 1px solid var(--border-subtle);
  color: #cbd5e1;
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 12px;
  line-height: 1.5;
  overflow-x: auto;
  white-space: pre;
}
.tools-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(260px, 1fr));
  gap: 8px;
}
.tool-card {
  display: flex;
  flex-direction: column;
  gap: 4px;
  padding: 8px 10px;
  border-radius: 7px;
  border: 1px solid var(--border-subtle);
  background: rgba(15, 23, 42, 0.55);
}
.tool-card code {
  color: var(--accent-cyan);
  font-size: 12px;
}
@media (max-width: 900px) {
  .settings-layout,
  .grid-2,
  .grid-even,
  .grid-3-even,
  .status-row {
    grid-template-columns: 1fr;
  }
}
</style>
