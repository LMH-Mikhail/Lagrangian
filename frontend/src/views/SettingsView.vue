<script setup lang="ts">
/**
 * 系统接入与全局配置中心视图（SettingsView）。
 *
 * 模块结构与配置持久化约定：
 * - 左侧按“上手引导 + 3 阶段 10 个核心模块 + 命令行手册”组织，支持外部视图通过 `initialSection` 精准深链定位；
 * - 组件配置隔离持久化：系统基础/状态流/自动归类走 `PATCH /api/v1/config/system`，本地 Git 与 MCP 网关走 `PUT /api/v1/config/components/:kind`，
 *   避免单一表单覆盖其他独立子面板（LLM / Bot / Runner / Orbit / WorkspaceRepo）的配置；
 * - 外部连接校验门禁：新增或修改地址/凭据的外部连接（GitLab/GitHub、Jira、Confluence）通过字段指纹（`*Fingerprint`）强制要求先通过连通性测试再保存，
 *   敏感凭据仅提交服务端加密落库，前端不回显明文。
 */
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { api } from '../api/client'
import FloatingToast from '../components/FloatingToast.vue'
import { askConfirm } from '../utils/confirm'
import CliReferencePanel from '../components/CliReferencePanel.vue'
import OrbitSettingsPanel from '../components/OrbitSettingsPanel.vue'
import LLMReportBotSettingsPanel from '../components/LLMReportBotSettingsPanel.vue'
import RunnerSettingsPanel from '../components/RunnerSettingsPanel.vue'
import StorageRetentionPanel from '../components/StorageRetentionPanel.vue'
import WorkspaceRepoSettingsPanel from '../components/WorkspaceRepoSettingsPanel.vue'
import type {
  AppConfig,
  ComponentStatus,
  IntegrationConnection,
  KnowledgeBase,
  MCPClient,
  MCPClientCreated,
  MCPToolsResponse,
  OrbitSnapshot,
  WikiSpace,
  WorkstationAgentSource,
  WorkstationSummary,
} from '../types/models'

const props = defineProps<{
  config: AppConfig
  orbitSnapshot?: OrbitSnapshot | null
  initialSection?: string
}>()

const emit = defineEmits<{
  (e: 'updated', cfg: AppConfig): void
  (e: 'changed'): void
}>()

type SectionKey =
  | 'guide'
  | 'code_host'
  | 'issue_tracker'
  | 'knowledge_base'
  | 'llm_provider'
  | 'bot_channel'
  | 'agent_source'
  | 'mcp_gateway'
  | 'auto_runner'
  | 'orbit_layout'
  | 'system'
  | 'storage_retention'
  | 'cli_reference'

interface SectionMeta {
  key: SectionKey
  group: 'start' | 'stage1' | 'stage2' | 'stage3'
  step?: string
  title: string
  tag: string
  prerequisite?: string
  description: string
}

const sections: SectionMeta[] = [
  {
    key: 'guide',
    group: 'start',
    title: '快速开始',
    tag: '推荐顺序',
    description: '按以下 3 个阶段从上到下接入即可，标「可选」的模块随时需要随时再配。',
  },
  {
    key: 'code_host',
    group: 'stage1',
    step: '1',
    title: '代码与仓库',
    tag: '常用',
    description: '连接 GitLab / GitHub 账号或本机开发目录，让「项目与代码」和任务分支联动起来。',
  },
  {
    key: 'issue_tracker',
    group: 'stage1',
    step: '2',
    title: '工单系统',
    tag: '可选',
    description: '连接 Jira 后，可在「工单跟踪」与机器人巡检中统一查看指派给你的未完成工单。',
  },
  {
    key: 'knowledge_base',
    group: 'stage1',
    step: '3',
    title: '知识库',
    tag: '可选',
    description: '挂载本地 Markdown 目录或远端 Git 文档库，自动建立全文检索供页面查阅与 AI 问答使用。',
  },
  {
    key: 'llm_provider',
    group: 'stage2',
    step: '4',
    title: 'AI 大模型',
    tag: '推荐',
    description: '接入一个可用的大模型（OpenAI 兼容接口或本地 Ollama），为机器人对话和工作报告提供 AI 能力。',
  },
  {
    key: 'bot_channel',
    group: 'stage2',
    step: '5',
    title: '聊天机器人',
    tag: '可选',
    prerequisite: '建议先完成「4. AI 大模型」以开启自然语言问答',
    description: '接入企业微信智能机器人或群机器人，在聊天窗口里随时问进度、查工单、收定时巡检。',
  },
  {
    key: 'agent_source',
    group: 'stage3',
    step: '6',
    title: 'AI 对话同步',
    tag: '进阶',
    description: '同步本机或开发机上的 Codex / Antigravity 历史对话，便于关联到对应任务做过程追溯。',
  },
  {
    key: 'mcp_gateway',
    group: 'stage3',
    step: '7',
    title: 'MCP 工具接入',
    tag: '进阶',
    description: '签发访问令牌给外部 AI 编程工具，让它们在写代码时直接读写 Lagrangian 任务与知识库。',
  },
  {
    key: 'auto_runner',
    group: 'stage3',
    step: '8',
    title: '自动执行引擎',
    tag: '进阶',
    description: '注册本机或开发机上的命令行 AI 工具，按任务契约在隔离分支自动完成编码与验证。',
  },
  {
    key: 'orbit_layout',
    group: 'stage3',
    step: '9',
    title: '星轨层级',
    tag: '自定义',
    description: '按星区独立设定星轨总层数、每层容量、加入时间排序方向与单节点所属层级。',
  },
  {
    key: 'system',
    group: 'stage3',
    step: '10',
    title: '系统基础设置',
    tag: '默认已就绪',
    description: '调整部署方式、端口、数据目录与自定义任务状态流（默认开箱即用，无需改动）。',
  },
  {
    key: 'storage_retention',
    group: 'stage3',
    title: '存储与数据清理',
    tag: '已开启',
    description: '查看 SQLite 与磁盘占用，配置过程数据、隔离 Worktree 与历史记录保留周期，支持 Dry-Run 预览与手动清理。',
  },
  {
    key: 'cli_reference',
    group: 'stage3',
    title: '命令行手册',
    tag: '参考',
    description: '查看 lagrangian-server、lagrangian-agent、lagrangian-mcp 全部黑屏命令、参数说明、环境变量及常用运维命令。',
  },
]

const navGroups: { key: SectionMeta['group']; label: string }[] = [
  { key: 'start', label: '概览' },
  { key: 'stage1', label: '外部接入' },
  { key: 'stage2', label: 'AI 与消息' },
  { key: 'stage3', label: '系统与维护' },
]

type SystemSubTab = 'runtime' | 'workflow' | 'automation' | 'templates'
const systemSubTab = ref<SystemSubTab>('runtime')

function sectionsInGroup(group: SectionMeta['group']): SectionMeta[] {
  return sections.filter((s) => s.group === group)
}

function isSectionReady(key: SectionKey): boolean {
  if (key === 'system' || key === 'storage_retention' || key === 'cli_reference' || key === 'orbit_layout') return true
  if (key === 'guide') return false
  return statusByKind.value.get(key)?.state === 'ready'
}

/** 生成「接入概览」各模块卡片的单行实时运行状态摘要。 */
function guideSectionSummary(key: SectionKey): string {
  const st = statusByKind.value.get(key)
  switch (key) {
    case 'code_host': {
      const wsDetail = statusByKind.value.get('workspace_repo')?.detail
      const parts: string[] = []
      if (gitlabConnections.value.length > 0) parts.push(`${gitlabConnections.value.length} 个托管连接`)
      if (wsDetail) parts.push(wsDetail)
      return parts.join(' · ') || st?.detail || '尚未接入代码托管或本地仓库'
    }
    case 'issue_tracker': {
      if (jiraConnections.value.length > 0) {
        return `已接入 ${jiraConnections.value.length} 个工单系统连接`
      }
      return st?.detail || '尚未接入工单系统'
    }
    case 'knowledge_base': {
      const parts: string[] = []
      if (knowledgeBases.value.length > 0) parts.push(`${knowledgeBases.value.length} 个知识库`)
      if (wikiConnections.value.length > 0) parts.push(`${wikiConnections.value.length} 个 Wiki 连接`)
      return parts.join(' · ') || st?.detail || '尚未挂载知识库或 Wiki'
    }
    case 'agent_source': {
      if (st?.detail) return st.detail
      return workstations.value.length > 0 ? `${workstations.value.length} 个工作节点` : '尚未配置工作节点'
    }
    case 'mcp_gateway': {
      const toolsCnt = mcpToolsInfo.value?.tools?.length || 0
      const clientsCnt = mcpClients.value.length
      if (draft.value.components.mcp.enabled) {
        const perm = draft.value.components.mcp.allow_write ? '读写' : '只读'
        const extras: string[] = [`${draft.value.components.mcp.transport} · ${perm}`]
        if (toolsCnt > 0) extras.push(`${toolsCnt} 个工具`)
        if (clientsCnt > 0) extras.push(`${clientsCnt} 个客户端`)
        return extras.join(' · ')
      }
      return st?.detail || '未启用 MCP 网关'
    }
    case 'orbit_layout': {
      const nodeCount = props.orbitSnapshot?.nodes?.length || 0
      return nodeCount > 0 ? `当前星轨节点 ${nodeCount} 个 · 按星区配置层数与容量` : '按星区配置星轨层数与节点分布'
    }
    case 'system': {
      const modeLabel = draft.value.server.mode === 'server' ? '服务端常驻' : '单机自用'
      const statusCount = draft.value.workflow?.task_statuses?.length || 0
      return `${modeLabel} · 端口 ${draft.value.server.port} · ${statusCount} 个任务状态`
    }
    case 'storage_retention': {
      return 'SQLite 与磁盘占用监测 · 过程数据保留策略'
    }
    default:
      return st?.detail || ''
  }
}

const setupProgress = computed(() => {
  const trackable = sections.filter(
    (s) =>
      s.key !== 'guide' &&
      s.key !== 'system' &&
      s.key !== 'storage_retention' &&
      s.key !== 'cli_reference' &&
      s.key !== 'orbit_layout',
  )
  const ready = trackable.filter((s) => isSectionReady(s.key)).length
  return { ready, total: trackable.length }
})

const showAddCodeHostModal = ref(false)
const showAddJiraModal = ref(false)
const showAddKBModal = ref(false)
const showAddWikiModal = ref(false)

/**
 * 深拷贝 `AppConfig` 作为本地编辑草稿，并为老版本配置文件缺失的嵌套段（`progress_digest / auto_triage / workflow_template_sync`）
 * 补齐中性默认值，确保双向绑定表单不会访问 `undefined`。
 */
function cloneConfig(cfg: AppConfig): AppConfig {
  const copy = JSON.parse(JSON.stringify(cfg)) as AppConfig
  if (!copy.progress_digest) {
    copy.progress_digest = {
      enabled: true,
      auto_draft: true,
      daily_time: '18:30',
      daily_times: ['18:30'],
      on_status_change: true,
      template: '',
    }
  } else {
    if (copy.progress_digest.auto_draft === undefined) {
      copy.progress_digest.auto_draft = true
    }
    const rawTimes = Array.isArray(copy.progress_digest.daily_times)
      ? copy.progress_digest.daily_times.map((t) => String(t || '').trim()).filter(Boolean)
      : []
    if (rawTimes.length > 0) {
      copy.progress_digest.daily_times = rawTimes
      copy.progress_digest.daily_time = rawTimes[0]
    } else {
      const fallback = (copy.progress_digest.daily_time || '').trim() || '18:30'
      copy.progress_digest.daily_time = fallback
      copy.progress_digest.daily_times = [fallback]
    }
    if (copy.progress_digest.template === undefined) {
      copy.progress_digest.template = ''
    }
  }
  if (!copy.auto_triage) {
    copy.auto_triage = {
      enabled: true,
      debounce_minutes: 15,
      auto_create_deliverable_task: false,
      new_task_policy: 'notify_confirm',
      support_bucket_enabled: true,
      support_bucket_title: 'Support & Triage',
      auto_ignore_noise: true,
      auto_update_task_status: true,
      llm_route: 'digest',
    }
  } else if (!copy.auto_triage.new_task_policy) {
    copy.auto_triage.new_task_policy = copy.auto_triage.auto_create_deliverable_task ? 'auto' : 'notify_confirm'
  }
  if (!copy.workflow_template_sync) {
    copy.workflow_template_sync = {
      enabled: false,
      knowledge_base_id: '',
      path_prefix: 'Workflows/',
      require_verified_status: true,
      hide_builtin_templates: false,
    }
  }
  return copy
}

/** 归一化外部传入的路由分区标识（如历史别名 `workspace_repo` 统一归口至 `code_host`）。 */
function normalizeSectionKey(raw?: string): SectionKey {
  if (raw === 'workspace_repo') return 'code_host'
  if (raw && sections.some((s) => s.key === raw)) return raw as SectionKey
  return 'guide'
}

const activeSection = ref<SectionKey>(normalizeSectionKey(props.initialSection))

watch(
  () => props.initialSection,
  (next) => {
    if (next) {
      activeSection.value = normalizeSectionKey(next)
    }
  },
)
const draft = ref<AppConfig>(cloneConfig(props.config))
const aliasesText = ref((props.config.git?.author_aliases || []).join(', '))
const baseBranchPatternsText = ref((props.config.git?.base_branch_patterns || []).join(', '))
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

// New CodeHost (GitLab / GitHub) connection form
const gitlabForm = reactive({
  driver: 'gitlab' as 'gitlab' | 'github',
  name: '',
  base_url: '',
  auth_type: 'pat' as 'pat' | 'oauth_password',
  username: '',
  secret: '',
  branch_limit: 100,
  branch_sort: 'updated_desc' as 'updated_desc' | 'name_asc',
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

// 新建外部连接（代码托管 / Jira / Wiki）使用“连接参数指纹”实现强校验门禁：
// 仅当最近一次连通性测试对应的参数指纹与当前表单完全一致时，才允许点击保存；改动任一关键字段即自动失效。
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
  branch_limit: 100,
  branch_sort: 'updated_desc',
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

// 编辑既有连接时的增量校验逻辑：若原连接健康且未改动地址/鉴权参数，允许直接保存别名或巡检选项；否则强制重新测试连通性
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

// New Wiki connection form (Confluence)
const wikiForm = reactive({
  name: '',
  driver: 'confluence',
  base_url: '',
  auth_type: 'basic' as 'basic' | 'pat',
  username: '',
  secret: '',
})
const wikiDraftVerified = reactive({
  ok: false,
  identity: '',
  fingerprint: '',
})
const wikiFingerprint = computed(
  () => `${wikiForm.driver}|${wikiForm.base_url.trim()}|${wikiForm.auth_type}|${wikiForm.username.trim()}|${wikiForm.secret}`,
)
const isWikiDraftReady = computed(
  () => wikiDraftVerified.ok && wikiDraftVerified.fingerprint === wikiFingerprint.value,
)
const wikiSpacesForKB = ref<WikiSpace[]>([])
const loadingWikiSpaces = ref(false)

// New KnowledgeBase form
const kbForm = reactive({
  name: '',
  source_type: 'local_dir' as 'local_dir' | 'remote_git' | 'wiki',
  location: '',
  branch: 'main',
  wiki_root_page_id: '',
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

const wikiConnections = computed(() =>
  connections.value.filter((c) => c.kind === 'wiki_provider'),
)

/** 按组件类别聚合健康态：同一 `kind` 存在多个槽位时按严重度优先展示（`degraded > ready > planned > disabled`）。 */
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

/** 局部提交系统级基础设置（服务端口、任务状态流、进展摘要时间点、自动归类与模板同步），不影响其他组件配置。 */
async function saveSystem() {
  saving.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    const pd = draft.value.progress_digest
    const cleanTimes = Array.from(
      new Set((pd?.daily_times || []).map((t) => t.trim()).filter(Boolean)),
    ).sort()
    const normalizedDigest = pd
      ? {
          ...pd,
          daily_times: cleanTimes.length > 0 ? cleanTimes : [(pd.daily_time || '18:30').trim() || '18:30'],
          daily_time: cleanTimes[0] || (pd.daily_time || '18:30').trim() || '18:30',
        }
      : undefined
    const updated = await api.updateSystemConfig({
      server: {
        ...draft.value.server,
        host: '',
      },
      storage: draft.value.storage,
      workflow: draft.value.workflow,
      progress_digest: normalizedDigest,
      auto_triage: draft.value.auto_triage,
      workflow_template_sync: draft.value.workflow_template_sync,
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

function addDigestTime() {
  if (!draft.value.progress_digest) return
  const existing = new Set(draft.value.progress_digest.daily_times || [])
  const presets = ['12:00', '18:30', '21:30', '09:30', '15:00']
  const next = presets.find((t) => !existing.has(t)) || '18:30'
  draft.value.progress_digest.daily_times.push(next)
  draft.value.progress_digest.daily_time = draft.value.progress_digest.daily_times[0] || next
}

function removeDigestTime(index: number) {
  if (!draft.value.progress_digest) return
  if (draft.value.progress_digest.daily_times.length <= 1) return
  draft.value.progress_digest.daily_times.splice(index, 1)
  draft.value.progress_digest.daily_time = draft.value.progress_digest.daily_times[0] || '18:30'
}

const syncingKBTemplates = ref(false)
const kbTemplateSyncMsg = ref('')

async function syncKBWorkflowTemplatesNow() {
  if (!draft.value.workflow_template_sync?.knowledge_base_id) return
  syncingKBTemplates.value = true
  kbTemplateSyncMsg.value = ''
  errMsg.value = ''
  try {
    await saveSystem()
    const res = await api.syncKBWorkflowTemplates(true)
    const errPart = res.errors?.length ? `，告警 ${res.errors.length} 条：${res.errors[0]}` : ''
    kbTemplateSyncMsg.value = `同步完成（${res.path_prefix}）：扫描 ${res.scanned} 篇，新增 ${res.created} / 更新 ${res.updated} / 清理 ${res.removed}；已核验 ${res.verified_count}，草稿 ${res.draft_count}${errPart}`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '同步知识库模板失败'
  } finally {
    syncingKBTemplates.value = false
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
    { key: 'paused', label: '已搁置', category: 'paused', color: '#94a3b8' },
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
    const baseBranchPatterns = baseBranchPatternsText.value
      .split(/[,，\n]/)
      .map((s) => s.trim())
      .filter(Boolean)
    const updated = await api.updateComponentConfig('code_host', {
      git: {
        author_aliases: aliases,
        auto_reconcile_rebase: draft.value.git.auto_reconcile_rebase,
        base_branch_patterns: baseBranchPatterns,
      },
    })
    draft.value = cloneConfig(updated)
    aliasesText.value = (updated.git?.author_aliases || []).join(', ')
    baseBranchPatternsText.value = (updated.git?.base_branch_patterns || []).join(', ')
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
      options: {
        branch_limit: String(Math.max(10, Math.min(1000, Number(gitlabForm.branch_limit) || 100))),
        branch_sort: gitlabForm.branch_sort === 'name_asc' ? 'name_asc' : 'updated_desc',
      },
      enabled: true,
    })
    gitlabForm.name = ''
    gitlabForm.base_url = gitlabForm.driver === 'github' ? 'https://api.github.com' : ''
    gitlabForm.username = ''
    gitlabForm.secret = ''
    gitlabForm.branch_limit = 100
    gitlabForm.branch_sort = 'updated_desc'
    gitlabDraftVerified.ok = false
    gitlabDraftVerified.identity = ''
    gitlabDraftVerified.fingerprint = ''
    showAddCodeHostModal.value = false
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
    showAddJiraModal.value = false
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

/** 编辑既有外部连接：若原连接为健康状态的 Jira，异步预拉取远端工单状态清单供巡检标签点选。 */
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
  editForm.branch_limit = Math.max(10, Math.min(1000, Number(conn.options?.branch_limit) || 100))
  editForm.branch_sort = conn.options?.branch_sort === 'name_asc' ? 'name_asc' : 'updated_desc'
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
    if (editForm.kind === 'code_host') {
      if (editForm.author_aliases.trim()) {
        opts.author_aliases = editForm.author_aliases.trim()
      }
      opts.branch_limit = String(Math.max(10, Math.min(1000, Number(editForm.branch_limit) || 100)))
      opts.branch_sort = editForm.branch_sort === 'name_asc' ? 'name_asc' : 'updated_desc'
    } else if (editForm.driver === 'jira') {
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
  const ok = await askConfirm({
    title: '删除外部连接',
    message: `确认删除外部连接「${conn.name}」及其安全存储中的凭据？`,
    confirmText: '确认删除',
    danger: true,
  })
  if (!ok) return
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

// --- Phase 2: External Wiki (Confluence) ---

async function testWikiDraft() {
  if (!wikiForm.base_url.trim()) {
    errMsg.value = '请先填写 Wiki 服务地址。'
    return
  }
  testingDraft.value = true
  msg.value = ''
  errMsg.value = ''
  wikiDraftVerified.ok = false
  try {
    const res = await api.testConnectionDraft({
      kind: 'wiki_provider',
      driver: wikiForm.driver,
      base_url: wikiForm.base_url.trim(),
      auth_type: wikiForm.auth_type,
      username: wikiForm.username.trim(),
      secret: wikiForm.secret.trim(),
    })
    if (res.ok) {
      wikiDraftVerified.ok = true
      wikiDraftVerified.identity = res.identity || '已验证'
      wikiDraftVerified.fingerprint = wikiFingerprint.value
      msg.value = `Wiki 连通性测试通过（${wikiDraftVerified.identity}）`
    } else {
      errMsg.value = `Wiki 连通性测试失败：${res.error || '请检查地址或认证凭据'}`
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '测试 Wiki 连通性失败'
  } finally {
    testingDraft.value = false
  }
}

async function addWikiConnection() {
  if (!wikiForm.name.trim() || !wikiForm.base_url.trim()) {
    errMsg.value = '请填写 Wiki 连接名称与服务地址。'
    return
  }
  if (!isWikiDraftReady.value) {
    errMsg.value = '请先点击「测试连通性」验证通过后再保存。'
    return
  }
  saving.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    await api.createConnection({
      kind: 'wiki_provider',
      driver: wikiForm.driver,
      name: wikiForm.name.trim(),
      base_url: wikiForm.base_url.trim(),
      auth_type: wikiForm.auth_type,
      username: wikiForm.username.trim(),
      secret: wikiForm.secret.trim(),
      enabled: true,
    })
    wikiForm.name = ''
    wikiForm.base_url = ''
    wikiForm.username = ''
    wikiForm.secret = ''
    wikiDraftVerified.ok = false
    wikiDraftVerified.identity = ''
    wikiDraftVerified.fingerprint = ''
    showAddWikiModal.value = false
    await Promise.all([loadConnections(), loadComponentStatuses()])
    emit('changed')
    msg.value = 'Wiki 连接已保存并验证通过。'
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '保存 Wiki 连接失败'
  } finally {
    saving.value = false
  }
}

async function loadWikiSpacesForKB() {
  if (!kbForm.location.trim()) {
    errMsg.value = '请先选择 Wiki 连接。'
    return
  }
  loadingWikiSpaces.value = true
  errMsg.value = ''
  try {
    const res = await api.listWikiSpaces(kbForm.location.trim(), 200)
    wikiSpacesForKB.value = res.spaces || []
    if (wikiSpacesForKB.value.length > 0 && !kbForm.branch.trim()) {
      kbForm.branch = wikiSpacesForKB.value[0].key
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '获取 Wiki 空间列表失败'
  } finally {
    loadingWikiSpaces.value = false
  }
}

function openAddKBModal() {
  wikiSpacesForKB.value = []
  if (kbForm.source_type === 'wiki' && !kbForm.location && wikiConnections.value.length > 0) {
    kbForm.location = wikiConnections.value[0].id
  }
  showAddKBModal.value = true
}

function onKBSourceTypeChange() {
  kbForm.location = ''
  kbForm.branch = kbForm.source_type === 'remote_git' ? 'main' : ''
  kbForm.wiki_root_page_id = ''
  wikiSpacesForKB.value = []
  if (kbForm.source_type === 'wiki' && wikiConnections.value.length > 0) {
    kbForm.location = wikiConnections.value[0].id
  }
}

// --- Phase 2: Knowledge Bases ---

/**
 * 新增知识库：对 `wiki` 类型按 `spaceKey[:rootPageId]` 约定编码至 `branch` 字段透传后端；
 * 若首次同步报错仍保留弹窗并提示原因，便于用户就地修正配置。
 */
async function addKnowledgeBase() {
  if (!kbForm.name.trim() || !kbForm.location.trim()) {
    errMsg.value = kbForm.source_type === 'wiki'
      ? '请填写知识库名称并选择 Wiki 连接。'
      : '请填写知识库名称与本地目录路径或远端 Git 地址。'
    return
  }
  let branchSpec = ''
  if (kbForm.source_type === 'remote_git') {
    branchSpec = kbForm.branch.trim()
  } else if (kbForm.source_type === 'wiki') {
    const sk = kbForm.branch.trim()
    const rootId = kbForm.wiki_root_page_id.trim()
    if (!sk && !rootId) {
      errMsg.value = 'Wiki 知识库需填写空间 Key（Space Key）或父页面 ID。'
      return
    }
    branchSpec = rootId ? `${sk}:${rootId}` : sk
  }
  saving.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    const created = await api.createKnowledgeBase({
      name: kbForm.name.trim(),
      source_type: kbForm.source_type,
      location: kbForm.location.trim(),
      branch: branchSpec,
      secret: kbForm.source_type === 'remote_git' ? kbForm.secret.trim() : '',
      readonly: kbForm.readonly,
    })
    kbForm.name = ''
    kbForm.location = ''
    kbForm.branch = kbForm.source_type === 'remote_git' ? 'main' : ''
    kbForm.wiki_root_page_id = ''
    kbForm.secret = ''
    kbForm.readonly = false
    await Promise.all([loadKnowledgeBases(), loadComponentStatuses()])
    emit('changed')
    if (created.last_error) {
      errMsg.value = `知识库已创建，但首次同步失败：${created.last_error}`
    } else {
      showAddKBModal.value = false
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
  const ok = await askConfirm({
    title: '移除知识库',
    message: `确认移除知识库「${kb.name}」？\n本地目录源文件不会被删除，远端镜像缓存将被清理。`,
    confirmText: '确认移除',
    danger: true,
  })
  if (!ok) return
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
  const ok = await askConfirm({
    title: '移除对话源',
    message: `确认移除「${ws.name}」的对话源「${src.name}」？`,
    confirmText: '确认移除',
    danger: true,
  })
  if (!ok) return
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
  const ok = await askConfirm({
    title: '移除工作节点',
    message: `确认移除工作节点「${ws.name}」及其对话源和 ${ws.thread_count} 条对话索引？`,
    confirmText: '确认移除',
    danger: true,
  })
  if (!ok) return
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
    <!-- Left Ordered Navigation -->
    <aside class="card stack nav-col">
      <div class="row" style="justify-content: space-between; padding: 2px 8px 6px">
        <span style="font-size: 13px; font-weight: 600">设置</span>
        <span class="badge tabular">{{ setupProgress.ready }}/{{ setupProgress.total }}</span>
      </div>
      <div v-for="grp in navGroups" :key="grp.key" class="nav-stage stack" style="gap: 2px">
        <div class="nav-group-label">{{ grp.label }}</div>
        <button
          v-for="sec in sectionsInGroup(grp.key)"
          :key="sec.key"
          class="nav-item"
          :class="{ active: activeSection === sec.key }"
          @click="selectSection(sec.key)"
        >
          <div class="row" style="justify-content: space-between; width: 100%; gap: 8px">
            <span class="nav-item-title">{{ sec.title }}</span>
            <span
              v-if="sec.key !== 'guide' && sec.key !== 'cli_reference'"
              class="dot"
              :title="isSectionReady(sec.key) ? '已就绪' : statusByKind.get(sec.key)?.state === 'degraded' ? '配置异常' : '未配置'"
              :style="{
                background: isSectionReady(sec.key)
                  ? 'var(--accent-emerald)'
                  : statusByKind.get(sec.key)?.state === 'degraded'
                    ? 'var(--accent-rose)'
                    : 'var(--text-muted)',
              }"
            ></span>
          </div>
        </button>
      </div>
    </aside>

    <!-- Right Independent Config Panel -->
    <section class="panel-col">
      <FloatingToast
        :error="errMsg"
        :notice="msg"
        @clear-error="errMsg = ''"
        @clear-notice="msg = ''"
      />

      <!-- 0. Guided Quick-Start Checklist -->
      <div v-if="activeSection === 'guide'" class="card sys-shell">
        <div class="sys-sticky-head">
          <div class="row" style="justify-content: space-between; align-items: center; gap: 10px; flex-wrap: wrap">
            <div class="row" style="gap: 4px; align-items: center">
              <h2 style="margin: 0">接入概览</h2>
              <span class="help-tip" title="按需启用各模块，未使用的外部集成可直接跳过。">?</span>
            </div>
            <span class="badge tabular" style="font-size: 12px">
              已就绪 {{ setupProgress.ready }} / {{ setupProgress.total }}
            </span>
          </div>
        </div>

        <div class="sys-tab-body guide-body">
          <section
            v-for="grp in navGroups.filter((g) => g.key !== 'start')"
            :key="grp.key"
            class="guide-section"
          >
            <div class="guide-section-title">{{ grp.label }}</div>
            <div class="guide-grid">
              <div
                v-for="sec in sectionsInGroup(grp.key).filter((s) => s.key !== 'cli_reference')"
                :key="sec.key"
                class="guide-card"
                role="button"
                tabindex="0"
                @click="selectSection(sec.key)"
                @keydown.enter="selectSection(sec.key)"
              >
                <div class="guide-card-head">
                  <div class="row" style="gap: 8px; min-width: 0; flex: 1">
                    <span
                      class="dot"
                      :style="{
                        background: isSectionReady(sec.key)
                          ? 'var(--accent-emerald)'
                          : statusByKind.get(sec.key)?.state === 'degraded'
                            ? 'var(--accent-rose)'
                            : 'var(--text-muted)',
                      }"
                    ></span>
                    <strong class="guide-card-title">{{ sec.title }}</strong>
                    <span class="help-tip" :title="sec.description" @click.stop>?</span>
                  </div>
                  <span
                    class="badge"
                    :style="{
                      color: isSectionReady(sec.key)
                        ? 'var(--accent-emerald)'
                        : statusByKind.get(sec.key)?.state === 'degraded'
                          ? 'var(--accent-rose)'
                          : undefined,
                    }"
                  >
                    {{
                      isSectionReady(sec.key)
                        ? '已就绪'
                        : statusByKind.get(sec.key)?.state === 'degraded'
                          ? '异常'
                          : '未配置'
                    }}
                  </span>
                </div>

                <div class="guide-card-summary">
                  {{ guideSectionSummary(sec.key) }}
                </div>

                <div v-if="sec.prerequisite && !isSectionReady('llm_provider')" class="guide-card-prereq">
                  前置：{{ sec.prerequisite }}
                </div>

                <div class="guide-card-foot">
                  <span class="guide-card-action" :class="{ 'is-primary': !isSectionReady(sec.key) && sec.key !== 'system' }">
                    {{ isSectionReady(sec.key) ? '管理 →' : '去配置 →' }}
                  </span>
                </div>
              </div>
            </div>
          </section>
        </div>
      </div>

      <!-- 1. Base System Panel -->
      <div v-else-if="activeSection === 'system'" class="card sys-shell">
        <div class="sys-sticky-head">
          <div class="row" style="justify-content: space-between; align-items: center; gap: 12px; flex-wrap: wrap">
            <h2 style="margin: 0">{{ currentMeta.title }}</h2>
            <button class="primary" :disabled="saving" @click="saveSystem">
              {{ saving ? '保存中…' : '保存基础设置' }}
            </button>
          </div>
          <div class="sys-seg-tabs" role="tablist" aria-label="系统基础设置分区">
            <button
              type="button"
              role="tab"
              class="sys-seg-btn"
              :class="{ active: systemSubTab === 'runtime' }"
              @click="systemSubTab = 'runtime'"
            >
              <span>运行与存储</span>
            </button>
            <button
              type="button"
              role="tab"
              class="sys-seg-btn"
              :class="{ active: systemSubTab === 'workflow' }"
              @click="systemSubTab = 'workflow'"
            >
              <span>任务状态流</span>
              <span class="sys-seg-count">{{ draft.workflow.task_statuses.length }}</span>
            </button>
            <button
              type="button"
              role="tab"
              class="sys-seg-btn"
              :class="{ active: systemSubTab === 'automation' }"
              @click="systemSubTab = 'automation'"
            >
              <span>AI 自动整理</span>
            </button>
            <button
              type="button"
              role="tab"
              class="sys-seg-btn"
              :class="{ active: systemSubTab === 'templates' }"
              @click="systemSubTab = 'templates'"
            >
              <span>模板真源</span>
            </button>
          </div>
        </div>

        <!-- Sub-Tab 1: Runtime & Storage -->
        <div v-if="systemSubTab === 'runtime'" class="sys-tab-body stack">
          <div class="sys-group">
            <div class="sys-group-head">
              <strong>服务与存储配置</strong>
              <span class="muted" style="font-size: 12px">修改部署方式或端口后需重启服务生效</span>
            </div>
            <div class="sys-row">
              <div class="sys-row-label">
                <span>部署方式</span>
              </div>
              <div class="sys-row-control">
                <select v-model="draft.server.mode" class="sys-ctrl-md">
                  <option value="standalone">单机自用（127.0.0.1）</option>
                  <option value="server">服务端常驻（0.0.0.0）</option>
                </select>
              </div>
            </div>
            <div class="sys-row">
              <div class="sys-row-label">
                <span>服务端口</span>
              </div>
              <div class="sys-row-control">
                <input v-model.number="draft.server.port" type="number" class="sys-ctrl-xs tabular" />
              </div>
            </div>
            <div class="sys-row">
              <div class="sys-row-label">
                <span>数据存储目录</span>
                <span class="help-tip" title="SQLite 数据库、上传附件与运行归档产物所在本地目录。">?</span>
              </div>
              <div class="sys-row-control">
                <input v-model="draft.storage.data_dir" class="sys-ctrl-lg sys-mono" />
              </div>
            </div>
          </div>
        </div>

        <!-- Sub-Tab 2: Workflow Statuses -->
        <div v-else-if="systemSubTab === 'workflow'" class="sys-tab-body stack">
          <div class="sys-group">
            <div class="sys-group-head">
              <div class="row" style="gap: 4px">
                <strong>任务状态流（{{ draft.workflow.task_statuses.length }}）</strong>
                <span class="help-tip" title="按实际习惯调整状态名称、阶段归类与颜色，保存后全局同步生效；「已搁置」类别自动静默巡检、工作报告与后台同步。">?</span>
              </div>
              <div class="row" style="gap: 8px">
                <button type="button" class="ghost" @click="resetDefaultStatuses">恢复默认</button>
                <button type="button" @click="addStatusRow">+ 新增状态</button>
              </div>
            </div>

            <div class="sys-status-preview">
              <template v-for="(st, idx) in draft.workflow.task_statuses" :key="`pv-${idx}`">
                <span class="sys-status-chip">
                  <span class="dot" :style="{ background: st.color || '#64748b' }"></span>
                  <span>{{ st.label || st.key || '未命名' }}</span>
                </span>
                <span v-if="idx < draft.workflow.task_statuses.length - 1" class="sys-status-arrow">→</span>
              </template>
            </div>

            <div class="sys-status-head">
              <span>颜色</span>
              <span>内部标识</span>
              <span>显示名称</span>
              <span>阶段归类</span>
              <span style="text-align: right">排序 / 删除</span>
            </div>

            <div
              v-for="(st, idx) in draft.workflow.task_statuses"
              :key="idx"
              class="sys-status-item"
            >
              <input v-model="st.color" type="color" class="sys-color-swatch" title="状态颜色" />
              <input v-model="st.key" class="sys-mono" placeholder="如 in_progress" />
              <input v-model="st.label" placeholder="显示名称" />
              <select v-model="st.category">
                <option value="todo">待办</option>
                <option value="active">进行中</option>
                <option value="blocked">阻塞</option>
                <option value="paused">已搁置（静默）</option>
                <option value="done">已结束</option>
              </select>
              <div class="row" style="gap: 4px; justify-content: flex-end">
                <button type="button" class="ghost sys-icon-btn" :disabled="idx === 0" title="上移" @click="moveStatusRow(idx, -1)">↑</button>
                <button
                  type="button"
                  class="ghost sys-icon-btn"
                  :disabled="idx === draft.workflow.task_statuses.length - 1"
                  title="下移"
                  @click="moveStatusRow(idx, 1)"
                >↓</button>
                <button
                  type="button"
                  class="ghost danger sys-icon-btn"
                  :disabled="draft.workflow.task_statuses.length <= 1"
                  title="删除"
                  @click="removeStatusRow(idx)"
                >×</button>
              </div>
            </div>
          </div>
        </div>

        <!-- Sub-Tab 3: AI Automation (Auto-Triage + Progress Digest) -->
        <div v-else-if="systemSubTab === 'automation'" class="sys-tab-body stack">
          <div v-if="draft.auto_triage" class="sys-group">
            <div class="sys-group-head">
              <div class="row" style="gap: 4px">
                <strong>后台自动整理与任务状态更新</strong>
                <span
                  class="help-tip"
                  title="后台自动将未归属的 AI 对话、MR、分支和执行记录归类到对应任务，并按冷却间隔用 AI 刷新任务顶部的「实时全景态」；人工修改的状态与内容会自动锁定不被覆盖。"
                >?</span>
              </div>
              <label class="sys-toggle" aria-label="开启后台 AI 自动归类与全景态刷新">
                <input v-model="draft.auto_triage.enabled" type="checkbox" />
                <span class="sys-toggle-track"></span>
              </label>
            </div>

            <div class="sys-group-rows" :class="{ 'is-disabled': !draft.auto_triage.enabled }">
              <div class="sys-row">
                <div class="sys-row-label">
                  <span>发现未归属的新工作时</span>
                  <span class="help-tip" title="仅控制无法归属到现有任务的新工作；已有任务的自动关联始终保留。">?</span>
                </div>
                <div class="sys-row-control">
                  <select
                    v-model="draft.auto_triage.new_task_policy"
                    class="sys-ctrl-md"
                    :disabled="!draft.auto_triage.enabled"
                    @change="draft.auto_triage.auto_create_deliverable_task = draft.auto_triage.new_task_policy === 'auto'"
                  >
                    <option value="notify_confirm">通过机器人通知确认后再建任务（推荐）</option>
                    <option value="auto">直接自动新建任务</option>
                    <option value="off">仅关联已有任务（不新建也不通知）</option>
                  </select>
                </div>
              </div>

              <div class="sys-row">
                <div class="sys-row-label">
                  <span>AI 刷新冷却间隔</span>
                  <span class="help-tip" title="同一任务在此时间间隔内最多调用 1 次 AI 刷新实时全景态，避免频繁消耗 Token。">?</span>
                </div>
                <div class="sys-row-control row" style="gap: 8px">
                  <input
                    v-model.number="draft.auto_triage.debounce_minutes"
                    type="number"
                    min="1"
                    max="1440"
                    class="sys-ctrl-xs tabular"
                    :disabled="!draft.auto_triage.enabled"
                  />
                  <span class="muted" style="font-size: 12.5px">分钟</span>
                </div>
              </div>

              <div class="sys-row">
                <div class="sys-row-label">
                  <span>自动忽略无关闲聊与杂项记录</span>
                </div>
                <div class="sys-row-control">
                  <label class="sys-toggle">
                    <input v-model="draft.auto_triage.auto_ignore_noise" type="checkbox" :disabled="!draft.auto_triage.enabled" />
                    <span class="sys-toggle-track"></span>
                  </label>
                </div>
              </div>

              <div class="sys-row">
                <div class="sys-row-label">
                  <span>允许 AI 自动更新任务状态</span>
                  <span class="help-tip" title="不会覆盖人工刚改过的状态、存在未合入 MR 或未完子项时不自动改为已完成、已搁置任务绝不改写。">?</span>
                </div>
                <div class="sys-row-control">
                  <label class="sys-toggle">
                    <input v-model="draft.auto_triage.auto_update_task_status" type="checkbox" :disabled="!draft.auto_triage.enabled" />
                    <span class="sys-toggle-track"></span>
                  </label>
                </div>
              </div>

              <div class="sys-row">
                <div class="sys-row-label">
                  <span>临时排查与零碎协助归入固定汇总任务</span>
                </div>
                <div class="sys-row-control">
                  <label class="sys-toggle">
                    <input v-model="draft.auto_triage.support_bucket_enabled" type="checkbox" :disabled="!draft.auto_triage.enabled" />
                    <span class="sys-toggle-track"></span>
                  </label>
                </div>
              </div>

              <div v-if="draft.auto_triage.support_bucket_enabled" class="sys-row">
                <div class="sys-row-label">
                  <span>临时排查汇总任务名称</span>
                </div>
                <div class="sys-row-control">
                  <input
                    v-model="draft.auto_triage.support_bucket_title"
                    type="text"
                    class="sys-ctrl-md"
                    placeholder="Support & Triage"
                    :disabled="!draft.auto_triage.enabled"
                  />
                </div>
              </div>
            </div>
          </div>

          <div v-if="draft.progress_digest" class="sys-group">
            <div class="sys-group-head">
              <div class="row" style="gap: 4px">
                <strong>自动任务进展提炼</strong>
                <span
                  class="help-tip"
                  title="每日定点及切换任务状态时由「摘要（digest）」大模型提炼为可读阶段进展（同任务同日仅维护 1 条）；白天同步时的规则草稿可独立开关。"
                >?</span>
              </div>
              <label class="sys-toggle" aria-label="启用自动 AI 阶段进展提炼">
                <input v-model="draft.progress_digest.enabled" type="checkbox" />
                <span class="sys-toggle-track"></span>
              </label>
            </div>

            <div class="sys-group-rows" :class="{ 'is-disabled': !draft.progress_digest.enabled }">
              <div class="sys-row">
                <div class="sys-row-label">
                  <span>白天同步时自动生成规则草稿</span>
                </div>
                <div class="sys-row-control">
                  <label class="sys-toggle">
                    <input v-model="draft.progress_digest.auto_draft" type="checkbox" :disabled="!draft.progress_digest.enabled" />
                    <span class="sys-toggle-track"></span>
                  </label>
                </div>
              </div>

              <div class="sys-row">
                <div class="sys-row-label">
                  <span>任务切换状态时自动触发 AI 提炼</span>
                </div>
                <div class="sys-row-control">
                  <label class="sys-toggle">
                    <input v-model="draft.progress_digest.on_status_change" type="checkbox" :disabled="!draft.progress_digest.enabled" />
                    <span class="sys-toggle-track"></span>
                  </label>
                </div>
              </div>

              <div class="sys-row sys-row-wrap">
                <div class="sys-row-label">
                  <span>每日定时提炼时间</span>
                  <span class="help-tip" title="按本机时间 HH:MM 执行，支持配置多个时间点，同日有新活动则原地更新。">?</span>
                </div>
                <div class="sys-row-control sys-time-chips">
                  <div
                    v-for="(_, idx) in draft.progress_digest.daily_times"
                    :key="idx"
                    class="sys-time-chip"
                  >
                    <input
                      v-model="draft.progress_digest.daily_times[idx]"
                      type="time"
                      class="sys-time-input"
                      :disabled="!draft.progress_digest.enabled"
                    />
                    <button
                      type="button"
                      class="sys-time-del"
                      title="移除时间点"
                      :disabled="!draft.progress_digest.enabled || draft.progress_digest.daily_times.length <= 1"
                      @click="removeDigestTime(idx)"
                    >×</button>
                  </div>
                  <button
                    type="button"
                    class="ghost sys-add-chip-btn"
                    :disabled="!draft.progress_digest.enabled"
                    @click="addDigestTime"
                  >
                    + 添加时间
                  </button>
                </div>
              </div>

              <details class="sys-disclosure">
                <summary class="sys-disclosure-summary">
                  <span>自定义 AI 提炼模板（可选）</span>
                  <span v-if="draft.progress_digest.template?.trim()" class="badge">已自定义</span>
                  <span v-else class="muted" style="font-size: 12px">默认 4 段结构</span>
                </summary>
                <div class="sys-disclosure-body">
                  <textarea
                    v-model="draft.progress_digest.template"
                    rows="4"
                    :disabled="!draft.progress_digest.enabled"
                    placeholder="留空则按默认「阶段进展 / 关键改动与设计决策 / 当前状态与下一步 / 溯源索引」输出；可自定义章节结构与语言要求"
                  />
                </div>
              </details>
            </div>
          </div>
        </div>

        <!-- Sub-Tab 4: KB Workflow Template SSOT -->
        <div v-else class="sys-tab-body stack">
          <div v-if="draft.workflow_template_sync" class="sys-group">
            <div class="sys-group-head">
              <div class="row" style="gap: 4px">
                <strong>知识库自动执行模板真源</strong>
                <span
                  class="help-tip"
                  title="从指定知识库目录单向同步 YAML Frontmatter + Markdown 执行模板，供 Agent 直跑、外部编排与自动执行统一校验复用。"
                >?</span>
              </div>
              <div class="row" style="gap: 10px">
                <button
                  type="button"
                  class="ghost"
                  :disabled="syncingKBTemplates || !draft.workflow_template_sync.knowledge_base_id"
                  @click="syncKBWorkflowTemplatesNow"
                >
                  {{ syncingKBTemplates ? '同步中…' : '立即同步模板' }}
                </button>
                <label class="sys-toggle" aria-label="启用知识库模板自动同步">
                  <input v-model="draft.workflow_template_sync.enabled" type="checkbox" />
                  <span class="sys-toggle-track"></span>
                </label>
              </div>
            </div>

            <div class="sys-group-rows" :class="{ 'is-disabled': !draft.workflow_template_sync.enabled }">
              <div class="sys-row">
                <div class="sys-row-label">
                  <span>模板来源知识库</span>
                </div>
                <div class="sys-row-control">
                  <select v-model="draft.workflow_template_sync.knowledge_base_id" class="sys-ctrl-md">
                    <option value="">（未选择）</option>
                    <option v-for="kb in knowledgeBases" :key="kb.id" :value="kb.id">
                      {{ kb.name }}（{{ kb.doc_count }} 篇）
                    </option>
                  </select>
                </div>
              </div>

              <div class="sys-row">
                <div class="sys-row-label">
                  <span>目录前缀</span>
                </div>
                <div class="sys-row-control">
                  <input
                    v-model="draft.workflow_template_sync.path_prefix"
                    type="text"
                    class="sys-ctrl-md sys-mono"
                    placeholder="Workflows/"
                  />
                </div>
              </div>

              <div class="sys-row">
                <div class="sys-row-label">
                  <span>核验门禁</span>
                  <span class="help-tip" title="开启后仅允许 Frontmatter 中 status: verified 的模板对外下发执行。">?</span>
                </div>
                <div class="sys-row-control">
                  <label class="sys-toggle">
                    <input v-model="draft.workflow_template_sync.require_verified_status" type="checkbox" />
                    <span class="sys-toggle-track"></span>
                  </label>
                </div>
              </div>

              <div class="sys-row">
                <div class="sys-row-label">
                  <span>隐藏默认内置模板</span>
                  <span class="help-tip" title="开启后工作流模板列表隐藏系统内置模板，优先展示知识库真源模板。">?</span>
                </div>
                <div class="sys-row-control">
                  <label class="sys-toggle">
                    <input v-model="draft.workflow_template_sync.hide_builtin_templates" type="checkbox" />
                    <span class="sys-toggle-track"></span>
                  </label>
                </div>
              </div>
            </div>

            <div v-if="kbTemplateSyncMsg" class="sys-sync-msg">{{ kbTemplateSyncMsg }}</div>
          </div>
        </div>
      </div>

      <!-- 2. Git & CodeHost Component Panel -->
      <div v-else-if="activeSection === 'code_host'" class="card sys-shell">
        <div class="sys-sticky-head">
          <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
            <h2 style="margin: 0">{{ currentMeta.title }}</h2>
            <button class="primary" @click="showAddCodeHostModal = true">+ 添加平台连接</button>
          </div>
        </div>

        <div class="sys-tab-body">
          <div class="sys-group">
            <div class="sys-group-head">
              <strong>代码托管平台连接 ({{ gitlabConnections.length }})</strong>
            </div>

            <div v-if="gitlabConnections.length === 0" class="sys-empty">
              尚未连接 GitLab 或 GitHub，点击右上角「+ 添加平台连接」接入。
            </div>

            <div v-for="c in gitlabConnections" :key="c.id" class="sys-item">
              <div class="sys-item-bar">
                <div class="row" style="flex-wrap: wrap; gap: 6px">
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
                <div class="row" style="gap: 6px">
                  <button class="ghost" :disabled="busyId === c.id" @click="startEditConn(c)">
                    {{ editingConnId === c.id ? '收起' : '编辑' }}
                  </button>
                  <button class="ghost" :disabled="busyId === c.id" @click="testConn(c)">测试连通</button>
                  <button class="ghost" :disabled="busyId === c.id" @click="toggleConn(c)">
                    {{ c.enabled ? '停用' : '启用' }}
                  </button>
                  <button class="ghost danger" :disabled="busyId === c.id" @click="removeConn(c)">删除</button>
                </div>
              </div>
              <div class="muted" style="font-size: 12px">
                <code>{{ c.base_url }}</code>
                <span>
                  · 远端分支：{{ c.options?.branch_sort === 'name_asc' ? '字母升序' : '更新时间倒序' }}（上限
                  {{ Number(c.options?.branch_limit) || 100 }}）
                </span>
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
              <div class="grid-even">
                <label class="field">
                  <span>远端分支拉取上限（10 ~ 1000，默认 100）</span>
                  <input v-model.number="editForm.branch_limit" type="number" min="10" max="1000" />
                </label>
                <label class="field">
                  <span>远端分支排序方式</span>
                  <select v-model="editForm.branch_sort">
                    <option value="updated_desc">按更新时间倒序（最新分支优先，推荐）</option>
                    <option value="name_asc">按分支名字母升序</option>
                  </select>
                </label>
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
                      : '仅修改名称或分支拉取策略可直接保存'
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

          <div v-if="showAddCodeHostModal" class="lg-modal-backdrop" @click.self="showAddCodeHostModal = false">
            <div class="lg-modal-card">
              <div class="lg-modal-head">
                <h3>添加代码托管连接（GitLab / GitHub）</h3>
                <button class="ghost" @click="showAddCodeHostModal = false">关闭</button>
              </div>
              <div class="lg-modal-body">
                <div class="grid-2">
                  <label class="field">
                    <span>平台类型</span>
                    <select v-model="gitlabForm.driver" @change="onCodeHostDriverChange">
                      <option value="gitlab">GitLab</option>
                      <option value="github">GitHub</option>
                    </select>
                  </label>
                  <label class="field">
                    <span>连接名称</span>
                    <input
                      v-model="gitlabForm.name"
                      :placeholder="gitlabForm.driver === 'github' ? '例如：个人 GitHub' : '例如：公司 GitLab'"
                    />
                  </label>
                </div>
                <label class="field">
                  <span>{{ gitlabForm.driver === 'github' ? 'API 地址（公有云默认 https://api.github.com）' : '服务地址' }}</span>
                  <input
                    v-model="gitlabForm.base_url"
                    :placeholder="gitlabForm.driver === 'github' ? 'https://api.github.com' : 'https://gitlab.example.com'"
                  />
                </label>
                <div v-if="gitlabForm.driver === 'gitlab'" class="stack" style="gap: 12px">
                  <div class="grid-2">
                    <label class="field">
                      <span>认证方式</span>
                      <select v-model="gitlabForm.auth_type">
                        <option value="pat">访问令牌 PAT（推荐）</option>
                        <option value="oauth_password">账号密码登录</option>
                      </select>
                    </label>
                    <label class="field">
                      <span>{{ gitlabForm.auth_type === 'oauth_password' ? '用户名（必填）' : '用户名（可选）' }}</span>
                      <input
                        v-model="gitlabForm.username"
                        :placeholder="gitlabForm.auth_type === 'oauth_password' ? 'GitLab 登录用户名' : '可选'"
                      />
                    </label>
                  </div>
                  <label class="field">
                    <span>{{
                      gitlabForm.auth_type === 'oauth_password'
                        ? '登录密码（仅换取令牌，不保存明文密码）'
                        : 'Personal Access Token（需 read_api 权限）'
                    }}</span>
                    <input
                      v-model="gitlabForm.secret"
                      type="password"
                      :placeholder="gitlabForm.auth_type === 'oauth_password' ? '输入登录密码' : 'glpat-...'"
                    />
                  </label>
                </div>
                <label v-else class="field">
                  <span>GitHub Access Token（需 repo 权限）</span>
                  <input v-model="gitlabForm.secret" type="password" placeholder="ghp_... 或 github_pat_..." />
                </label>
                <div class="grid-2">
                  <label class="field">
                    <span>远端分支拉取上限（10 ~ 1000）</span>
                    <input v-model.number="gitlabForm.branch_limit" type="number" min="10" max="1000" />
                  </label>
                  <label class="field">
                    <span>远端分支排序方式</span>
                    <select v-model="gitlabForm.branch_sort">
                      <option value="updated_desc">按更新时间倒序（最新优先）</option>
                      <option value="name_asc">按分支名字母升序</option>
                    </select>
                  </label>
                </div>
                <span
                  class="muted"
                  style="font-size: 12px"
                  :style="{ color: isGitLabDraftReady ? 'var(--accent-emerald)' : undefined }"
                >
                  {{
                    isGitLabDraftReady
                      ? `✓ 连通性已通过（${gitlabDraftVerified.identity}）`
                      : '请先点击「测试连通性」，通过后再保存。'
                  }}
                </span>
              </div>
              <div class="lg-modal-foot">
                <button class="ghost" @click="showAddCodeHostModal = false">取消</button>
                <button :disabled="testingDraft || saving" @click="testGitLabDraft">
                  {{ testingDraft ? '测试中…' : '测试连通性' }}
                </button>
                <button
                  class="primary"
                  :disabled="saving || testingDraft || !isGitLabDraftReady"
                  @click="addGitLabConnection"
                >
                  保存连接
                </button>
              </div>
            </div>
          </div>
        </div>

        <WorkspaceRepoSettingsPanel
          embedded
          :code-host-version="gitlabConnections.map((c) => `${c.id}:${c.enabled}`).join('|')"
          @changed="() => { loadComponentStatuses(); emit('changed') }"
        />

        <div class="sys-group">
          <div class="sys-group-head">
            <div class="row" style="gap: 4px">
              <strong>本地 Git 提交识别规则</strong>
              <span class="help-tip" title="用于筛选本人提交、排除公共基线分支并自动归并 Rebase 变基提交。">?</span>
            </div>
            <button class="primary" :disabled="saving" @click="saveCodeHostComponent">
              {{ saving ? '保存中…' : '保存 Git 规则' }}
            </button>
          </div>
          <div class="sys-row">
            <div class="sys-row-label">
              <span>提交作者别名</span>
              <span class="help-tip" title="逗号分隔，用于自动筛选你的 Git 提交记录。">?</span>
            </div>
            <div class="sys-row-control">
              <input v-model="aliasesText" class="sys-ctrl-lg" placeholder="例如：alice, alice@example.com" />
            </div>
          </div>
          <div class="sys-row">
            <div class="sys-row-label">
              <span>额外公共分支排除规则</span>
              <span class="help-tip" title="默认已排除 main / master / develop / release-*，支持 * 通配符，逗号分隔。">?</span>
            </div>
            <div class="sys-row-control">
              <input v-model="baseBranchPatternsText" class="sys-ctrl-lg sys-mono" placeholder="如 r-*, *-master" />
            </div>
          </div>
          <div class="sys-row">
            <div class="sys-row-label">
              <span>自动识别 Rebase 变基同名提交</span>
            </div>
            <div class="sys-row-control">
              <label class="sys-toggle">
                <input v-model="draft.git.auto_reconcile_rebase" type="checkbox" />
                <span class="sys-toggle-track"></span>
              </label>
            </div>
          </div>
        </div>
        </div>
      </div>

      <!-- 3. IssueTracker (Jira) Component Panel -->
      <div v-else-if="activeSection === 'issue_tracker'" class="card sys-shell">
        <div class="sys-sticky-head">
          <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
            <h2 style="margin: 0">{{ currentMeta.title }}</h2>
            <button class="primary" @click="showAddJiraModal = true">+ 添加 Jira 连接</button>
          </div>
        </div>

        <div class="sys-tab-body">
        <div class="sys-group">
          <div class="sys-group-head">
            <strong>已连接工单系统 ({{ jiraConnections.length }})</strong>
          </div>

          <div v-if="jiraConnections.length === 0" class="sys-empty">
            尚未连接工单系统，点击右上角「+ 添加 Jira 连接」接入。
          </div>

          <div v-for="c in jiraConnections" :key="c.id" class="sys-item">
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

          <div v-if="showAddJiraModal" class="lg-modal-backdrop" @click.self="showAddJiraModal = false">
            <div class="lg-modal-card">
              <div class="lg-modal-head">
                <h3>添加 Jira 工单系统</h3>
                <button class="ghost" @click="showAddJiraModal = false">关闭</button>
              </div>
              <div class="lg-modal-body">
                <div class="grid-even">
                  <label class="field">
                    <span>连接名称</span>
                    <input v-model="jiraForm.name" placeholder="例如：研发 Jira" />
                  </label>
                  <label class="field">
                    <span>服务地址</span>
                    <input v-model="jiraForm.base_url" placeholder="https://jira.example.com" />
                  </label>
                </div>
                <div class="grid-3-even">
                  <label class="field">
                    <span>认证方式</span>
                    <select v-model="jiraForm.auth_type">
                      <option value="pat">访问令牌 (PAT)</option>
                      <option value="basic">账号密码 / API Token</option>
                    </select>
                  </label>
                  <label class="field">
                    <span>用户名（账号认证必填）</span>
                    <input v-model="jiraForm.username" placeholder="Server 填用户名，Cloud 填邮箱" />
                  </label>
                  <label class="field">
                    <span>Token / 密码（加密保存）</span>
                    <input v-model="jiraForm.secret" type="password" placeholder="输入 Token 或密码" />
                  </label>
                </div>
                <details class="lg-disclosure">
                  <summary>默认筛选范围（可选，留空默认拉取未完成工单）</summary>
                  <div class="lg-disclosure-body">
                    <div class="grid-even">
                      <label class="field">
                        <span>默认项目 Key（可选）</span>
                        <input v-model="jiraForm.default_project" placeholder="留空表示不限项目" />
                      </label>
                      <label class="field">
                        <span>默认状态白名单（可选，逗号分隔）</span>
                        <input
                          v-model="jiraForm.inspection_statuses"
                          placeholder="留空默认自动排除已完成状态"
                        />
                      </label>
                    </div>
                    <div v-if="isJiraDraftReady && jiraDraftVerified.statuses.length" class="stack" style="gap: 6px">
                      <span class="muted" style="font-size: 12px">
                        从该实例读取到的状态（点击快速勾选）：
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
                  </div>
                </details>
                <span
                  class="muted"
                  style="font-size: 12px"
                  :style="{ color: isJiraDraftReady ? 'var(--accent-emerald)' : undefined }"
                >
                  {{
                    isJiraDraftReady
                      ? `✓ 连通性已通过（${jiraDraftVerified.identity}）`
                      : '请先点击「测试连通性」，通过后再保存。'
                  }}
                </span>
              </div>
              <div class="lg-modal-foot">
                <button class="ghost" @click="showAddJiraModal = false">取消</button>
                <button :disabled="testingDraft || saving" @click="testJiraDraft">
                  {{ testingDraft ? '测试中…' : '测试连通性' }}
                </button>
                <button
                  class="primary"
                  :disabled="saving || testingDraft || !isJiraDraftReady"
                  @click="addJiraConnection"
                >
                  保存连接
                </button>
              </div>
            </div>
          </div>
        </div>
        </div>
      </div>

      <!-- 4. KnowledgeBase Component Panel -->
      <div v-else-if="activeSection === 'knowledge_base'" class="card sys-shell">
        <div class="sys-sticky-head">
          <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
            <h2 style="margin: 0">{{ currentMeta.title }}</h2>
            <div class="row" style="gap: 8px">
              <button class="ghost" @click="showAddWikiModal = true">+ 连接外部 Wiki</button>
              <button class="primary" @click="openAddKBModal">+ 添加知识库</button>
            </div>
          </div>
        </div>

        <div class="sys-tab-body">
        <div class="sys-group">
          <div class="sys-group-head">
            <strong>外部 Wiki 平台连接 ({{ wikiConnections.length }})</strong>
          </div>
          <div v-if="wikiConnections.length === 0" class="sys-empty">
            尚未连接外部 Wiki，点击右上角「+ 连接外部 Wiki」接入 Confluence。
          </div>
          <div v-for="c in wikiConnections" :key="c.id" class="sys-item">
            <div class="row" style="justify-content: space-between; flex-wrap: wrap">
              <div class="row">
                <strong>{{ c.name }}</strong>
                <span class="badge">{{ c.driver }}</span>
                <span class="badge">{{ c.auth_type === 'basic' ? '账号密码' : 'PAT' }}</span>
                <span v-if="c.username" class="badge">{{ c.username }}</span>
                <span v-if="!c.last_error" class="badge" style="color: var(--accent-emerald)">已连通</span>
                <span v-else class="badge" style="color: var(--accent-rose)">异常</span>
              </div>
              <div class="row">
                <button :disabled="busyId === c.id" @click="testConn(c)">
                  {{ busyId === c.id ? '测试中…' : '测试连通' }}
                </button>
                <button class="ghost danger" :disabled="busyId === c.id" @click="removeConn(c)">移除</button>
              </div>
            </div>
            <div class="muted" style="font-size: 12px">
              地址：<code>{{ c.base_url }}</code>
              <span v-if="c.last_checked_at"> · 最近检查：{{ c.last_checked_at }}</span>
            </div>
            <div v-if="c.last_error" style="font-size: 12px; color: var(--accent-rose)">
              错误：{{ c.last_error }}
            </div>
          </div>

          <div v-if="showAddWikiModal" class="lg-modal-backdrop" @click.self="showAddWikiModal = false">
            <div class="lg-modal-card">
              <div class="lg-modal-head">
                <h3>连接外部 Wiki（Confluence）</h3>
                <button class="ghost" @click="showAddWikiModal = false">关闭</button>
              </div>
              <div class="lg-modal-body">
                <div class="grid-even">
                  <label class="field">
                    <span>连接名称</span>
                    <input v-model="wikiForm.name" placeholder="例如：研发 Wiki / Confluence" />
                  </label>
                  <label class="field">
                    <span>Wiki 根地址</span>
                    <input v-model="wikiForm.base_url" placeholder="https://wiki.example.com" />
                  </label>
                </div>
                <div class="grid-3-even">
                  <label class="field">
                    <span>认证方式</span>
                    <select v-model="wikiForm.auth_type">
                      <option value="basic">账号密码 (Basic Auth)</option>
                      <option value="pat">访问令牌 (PAT)</option>
                    </select>
                  </label>
                  <label class="field">
                    <span>账号（Basic Auth 必填）</span>
                    <input v-model="wikiForm.username" placeholder="Confluence 登录用户名" />
                  </label>
                  <label class="field">
                    <span>密码 / PAT（加密保存）</span>
                    <input v-model="wikiForm.secret" type="password" placeholder="输入密码或 PAT" />
                  </label>
                </div>
                <span
                  class="muted"
                  style="font-size: 12px"
                  :style="{ color: isWikiDraftReady ? 'var(--accent-emerald)' : undefined }"
                >
                  {{
                    isWikiDraftReady
                      ? `✓ 连通性已通过（${wikiDraftVerified.identity}）`
                      : '请先点击「测试连通性」，通过后再保存。'
                  }}
                </span>
              </div>
              <div class="lg-modal-foot">
                <button class="ghost" @click="showAddWikiModal = false">取消</button>
                <button :disabled="testingDraft || saving" @click="testWikiDraft">
                  {{ testingDraft ? '测试中…' : '测试连通性' }}
                </button>
                <button
                  class="primary"
                  :disabled="saving || testingDraft || !isWikiDraftReady"
                  @click="addWikiConnection"
                >
                  保存连接
                </button>
              </div>
            </div>
          </div>
        </div>

        <div class="sys-group">
          <div class="sys-group-head">
            <strong>已挂载知识库 ({{ knowledgeBases.length }})</strong>
          </div>

          <div v-if="knowledgeBases.length === 0" class="sys-empty">
            尚未挂载知识库，点击右上角「+ 添加知识库」接入本地目录、远端 Git 或 Wiki 空间。
          </div>

          <div v-for="kb in knowledgeBases" :key="kb.id" class="sys-item">
            <div class="row" style="justify-content: space-between; flex-wrap: wrap">
              <div class="row">
                <strong>{{ kb.name }}</strong>
                <span class="badge">
                  {{ kb.source_type === 'local_dir' ? '本地目录' : kb.source_type === 'wiki' ? 'Wiki 空间' : '远端 Git' }}
                </span>
                <span class="badge">{{ kb.readonly ? '只读' : '可编辑' }}</span>
                <span class="badge">{{ kb.doc_count }} 篇文档</span>
                <span v-if="kb.last_commit_sha" class="badge"><code>{{ kb.last_commit_sha.slice(0, 12) }}</code></span>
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
              <span v-if="kb.branch"> · {{ kb.source_type === 'wiki' ? '空间/子树' : '分支' }}：<code>{{ kb.branch }}</code></span>
              <span v-if="kb.last_synced_at"> · 最近同步：{{ kb.last_synced_at }}</span>
            </div>
            <div v-if="kb.last_error" style="font-size: 12px; color: var(--accent-rose)">
              同步错误：{{ kb.last_error }}
            </div>
          </div>

          <div v-if="showAddKBModal" class="lg-modal-backdrop" @click.self="showAddKBModal = false">
            <div class="lg-modal-card">
              <div class="lg-modal-head">
                <h3>添加知识库</h3>
                <button class="ghost" @click="showAddKBModal = false">关闭</button>
              </div>
              <div class="lg-modal-body">
                <div class="grid-even">
                  <label class="field">
                    <span>知识库名称</span>
                    <input v-model="kbForm.name" placeholder="例如：工程手册 / 产品线 Wiki" />
                  </label>
                  <label class="field">
                    <span>来源方式</span>
                    <select v-model="kbForm.source_type" @change="onKBSourceTypeChange">
                      <option value="local_dir">本地 Markdown 目录</option>
                      <option value="remote_git">远端 Git 文档仓库</option>
                      <option value="wiki">外部 Wiki 空间同步 (Confluence)</option>
                    </select>
                  </label>
                </div>

                <template v-if="kbForm.source_type === 'wiki'">
                  <div class="row" style="align-items: flex-end; gap: 8px">
                    <label class="field" style="flex: 1">
                      <span>选择已连接的 Wiki 平台</span>
                      <select v-model="kbForm.location">
                        <option value="">请选择 Wiki 连接</option>
                        <option v-for="wc in wikiConnections" :key="wc.id" :value="wc.id">
                          {{ wc.name }} ({{ wc.base_url }})
                        </option>
                      </select>
                    </label>
                    <button
                      type="button"
                      :disabled="!kbForm.location || loadingWikiSpaces"
                      @click="loadWikiSpacesForKB"
                    >
                      {{ loadingWikiSpaces ? '拉取中…' : '拉取空间列表' }}
                    </button>
                  </div>
                  <div class="grid-even">
                    <label class="field">
                      <span>空间 Key（Space Key）</span>
                      <input v-model="kbForm.branch" list="wiki-spaces-datalist" placeholder="例如：ENG 或点右侧拉取选择" />
                      <datalist id="wiki-spaces-datalist">
                        <option v-for="sp in wikiSpacesForKB" :key="sp.key" :value="sp.key">
                          {{ sp.key }} - {{ sp.name }}
                        </option>
                      </datalist>
                    </label>
                    <label class="field">
                      <span>父页面 ID（可选，仅同步该子树）</span>
                      <input v-model="kbForm.wiki_root_page_id" placeholder="留空则同步整个空间（最多 500 页）" />
                    </label>
                  </div>
                </template>
                <template v-else>
                  <label class="field">
                    <span>{{ kbForm.source_type === 'local_dir' ? '本地目录路径' : 'Git 仓库地址' }}</span>
                    <input
                      v-model="kbForm.location"
                      :placeholder="kbForm.source_type === 'local_dir' ? '/path/to/docs' : 'https://git.example.com/team/wiki.git'"
                    />
                  </label>
                  <div v-if="kbForm.source_type === 'remote_git'" class="grid-even">
                    <label class="field">
                      <span>分支名（留空使用默认分支）</span>
                      <input v-model="kbForm.branch" placeholder="main" />
                    </label>
                    <label class="field">
                      <span>访问令牌 Token（私有仓库必填）</span>
                      <input v-model="kbForm.secret" type="password" placeholder="公开或 SSH 仓库可留空" />
                    </label>
                  </div>
                </template>

                <label v-if="kbForm.source_type !== 'wiki'" class="row" style="cursor: pointer">
                  <input v-model="kbForm.readonly" type="checkbox" style="width: auto" />
                  <span>以只读方式挂载（勾选后仅查阅，不允许在页面编辑保存）</span>
                </label>
              </div>
              <div class="lg-modal-foot">
                <button class="ghost" @click="showAddKBModal = false">取消</button>
                <button class="primary" :disabled="saving" @click="addKnowledgeBase">
                  {{ saving ? '同步索引中…' : '添加并建立索引' }}
                </button>
              </div>
            </div>
          </div>
        </div>
        </div>
      </div>

      <!-- 5. Agent Source & Workstation Sync Panel -->
      <div v-else-if="activeSection === 'agent_source'" class="card sys-shell">
        <div class="sys-sticky-head">
          <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
            <div class="row" style="gap: 4px">
              <h2 style="margin: 0">{{ currentMeta.title }}</h2>
              <span class="help-tip" title="先选择或添加电脑节点，再配置该节点上 Codex / Antigravity 对话目录的同步规则。">?</span>
            </div>
            <button class="primary" @click="showAddWorkstation = !showAddWorkstation">
              {{ showAddWorkstation ? '收起表单' : '+ 添加电脑节点' }}
            </button>
          </div>
        </div>

        <div class="sys-tab-body">
        <!-- Section 1: Workstation Nodes (Always Visible) -->
        <div class="sys-group">
          <div class="sys-group-head">
            <strong>工作节点 ({{ workstations.length }})</strong>
          </div>
          <div class="stack" style="padding: 14px 16px">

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
        </div>

        <!-- Section 2: Selected Workstation's Dedicated Agent Sources (Hidden when no workstations) -->
        <div v-if="selectedWorkstation" class="sys-group">
          <div class="sys-group-head">
            <div class="row" style="flex-wrap: wrap; gap: 6px">
              <strong>「{{ selectedWorkstation.name }}」的对话源 ({{ selectedWorkstation.sources?.length || 0 }})</strong>
              <span class="badge">
                {{ selectedWorkstation.mode === 'local_direct' ? '本机直连扫描' : '服务端配置下发优先' }}
              </span>
              <span class="help-tip" title="仅同步脱敏索引与证据，原始对话留存工作机。">?</span>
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
          <div class="stack" style="padding: 14px 16px">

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
        </div>
      </div>

      <!-- 6. Universal MCP Gateway Panel (Phase 3) -->
      <div v-else-if="activeSection === 'mcp_gateway'" class="card sys-shell">
        <div class="sys-sticky-head">
          <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
            <h2 style="margin: 0">{{ currentMeta.title }}</h2>
            <button class="primary" :disabled="saving" @click="saveMCPConfig">保存设置</button>
          </div>
        </div>

        <div class="sys-tab-body">
        <div class="sys-group">
          <div class="sys-group-head">
            <strong>网关开关与默认权限</strong>
            <label class="sys-toggle" aria-label="启用 MCP 服务">
              <input v-model="draft.components.mcp.enabled" type="checkbox" />
              <span class="sys-toggle-track"></span>
            </label>
          </div>
          <div class="sys-group-rows" :class="{ 'is-disabled': !draft.components.mcp.enabled }">
            <div class="sys-row">
              <div class="sys-row-label">
                <span>连接方式</span>
              </div>
              <div class="sys-row-control">
                <select v-model="draft.components.mcp.transport" class="sys-ctrl-md">
                  <option value="http_sse">HTTP 远程接入（推荐）</option>
                  <option value="stdio">本机命令桥接（stdio）</option>
                </select>
              </div>
            </div>
            <div class="sys-row">
              <div class="sys-row-label">
                <span>当前接入地址</span>
              </div>
              <div class="sys-row-control">
                <input :value="`${currentOrigin}/mcp`" readonly class="sys-ctrl-lg sys-mono" />
              </div>
            </div>
            <div class="sys-row">
              <div class="sys-row-label">
                <span>允许外部 AI 工具写入数据</span>
                <span class="help-tip" title="开启后允许创建/更新任务、记录进展与写入知识库；关闭时仅允许只读查询。">?</span>
              </div>
              <div class="sys-row-control">
                <label class="sys-toggle">
                  <input v-model="draft.components.mcp.allow_write" type="checkbox" />
                  <span class="sys-toggle-track"></span>
                </label>
              </div>
            </div>
          </div>
        </div>

        <div class="sys-group">
          <div class="sys-group-head">
            <div class="row" style="gap: 4px">
              <strong>外部客户端访问令牌 ({{ mcpClients.length }})</strong>
              <span class="help-tip" title="为每个 IDE / AI 客户端生成独立令牌，支持单独开关读写权限或随时吊销。">?</span>
            </div>
          </div>

          <div class="sys-item">
            <div class="row" style="flex-wrap: wrap; gap: 10px; align-items: center">
              <input
                v-model="newMCPClientForm.name"
                placeholder="客户端名称，例如 Codex-MacBook / Antigravity / Claude"
                style="flex: 1; min-width: 220px"
              />
              <label class="row" style="cursor: pointer; font-size: 12.5px; gap: 6px">
                <span class="sys-toggle">
                  <input v-model="newMCPClientForm.allow_write" type="checkbox" />
                  <span class="sys-toggle-track"></span>
                </span>
                <span>允许写入</span>
              </label>
              <button class="primary" :disabled="saving" @click="createMCPClientToken">生成访问令牌</button>
            </div>
          </div>

          <div v-if="issuedMCPToken" class="sys-item" style="background: rgba(63, 185, 80, 0.08)">
            <div class="sys-item-bar">
              <strong style="color: var(--accent-emerald); font-size: 13px">
                新令牌已生成（{{ issuedMCPToken.name }} · 仅显示一次，下方配置示例已自动填入）
              </strong>
              <div class="row" style="gap: 6px">
                <button @click="copySnippet(issuedMCPToken.token, `${issuedMCPToken.name} Token`)">复制令牌</button>
                <button class="ghost" @click="issuedMCPToken = null">收起</button>
              </div>
            </div>
            <code style="word-break: break-all; font-size: 12px">{{ issuedMCPToken.token }}</code>
          </div>

          <div v-for="client in mcpClients" :key="client.id" class="sys-item">
            <div class="sys-item-bar">
              <div class="stack" style="gap: 3px">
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
                <span class="muted" style="font-size: 11.5px">
                  最近使用：{{ client.last_used_at ? new Date(client.last_used_at).toLocaleString() : '尚未使用' }}
                </span>
              </div>
              <div class="row" style="gap: 6px">
                <button class="ghost" :disabled="busyId === client.id" @click="toggleMCPClientWrite(client)">
                  {{ client.allow_write ? '改为只读' : '开放写入' }}
                </button>
                <button class="ghost" :disabled="busyId === client.id" @click="toggleMCPClientEnabled(client)">
                  {{ client.enabled ? '停用' : '启用' }}
                </button>
                <button class="ghost" :disabled="busyId === client.id" @click="rotateMCPClient(client)">重置</button>
                <button class="ghost danger" :disabled="busyId === client.id" @click="removeMCPClient(client)">删除</button>
              </div>
            </div>
          </div>
          <div v-if="mcpClients.length === 0" class="sys-empty">
            尚未生成独立客户端令牌。
          </div>
        </div>

        <details class="lg-disclosure" :open="Boolean(issuedMCPToken)">
          <summary>复制客户端接入配置 JSON（Codex / Antigravity / Cursor / Claude）</summary>
          <div class="lg-disclosure-body">
            <div class="row" style="justify-content: space-between">
              <strong style="font-size: 13px">方式 A：HTTP 远程接入（推荐）</strong>
              <button @click="copySnippet(mcpHttpSnippet, 'MCP HTTP 配置')">复制 JSON</button>
            </div>
            <pre class="code-box">{{ mcpHttpSnippet }}</pre>

            <div class="row" style="justify-content: space-between; margin-top: 6px">
              <strong style="font-size: 13px">方式 B：本机命令桥接</strong>
              <button @click="copySnippet(mcpStdioSnippet, 'MCP 本机配置')">复制 JSON</button>
            </div>
            <pre class="code-box">{{ mcpStdioSnippet }}</pre>
            <span v-if="copiedTip" class="muted" style="font-size: 12px; color: var(--accent-emerald)">{{ copiedTip }}</span>
          </div>
        </details>

        <details class="lg-disclosure">
          <summary>查看当前开放的 MCP 工具列表 ({{ mcpToolsInfo?.tools?.length || 0 }} 项)</summary>
          <div class="lg-disclosure-body">
            <div class="tools-grid">
              <div v-for="tool in mcpToolsInfo?.tools || []" :key="tool.name" class="tool-card">
                <code>{{ tool.name }}</code>
                <span class="muted" style="font-size: 12px">{{ tool.description }}</span>
              </div>
            </div>
          </div>
        </details>
        </div>
      </div>

      <!-- 7. AI Model & Bot Panels -->
      <div v-else-if="activeSection === 'llm_provider' || activeSection === 'bot_channel'" class="card sys-shell">
        <div class="sys-sticky-head">
          <h2 style="margin: 0">{{ currentMeta.title }}</h2>
        </div>
        <div class="sys-tab-body">
          <LLMReportBotSettingsPanel
            :section="activeSection === 'llm_provider' ? 'llm_provider' : 'bot_channel'"
            @changed="() => { loadComponentStatuses(); emit('changed') }"
          />
        </div>
      </div>

      <!-- Orbit Star Map Layering Settings -->
      <div v-else-if="activeSection === 'orbit_layout'" class="card sys-shell">
        <div class="sys-sticky-head">
          <h2 style="margin: 0">{{ currentMeta.title }}</h2>
        </div>
        <div class="sys-tab-body">
          <OrbitSettingsPanel
            :config="props.config"
            :snapshot="props.orbitSnapshot || null"
            @updated="(cfg) => { draft = cloneConfig(cfg); emit('updated', cfg) }"
          />
        </div>
      </div>

      <!-- Storage & Retention Cleanup Panel -->
      <div v-else-if="activeSection === 'storage_retention'" class="card sys-shell">
        <div class="sys-sticky-head">
          <h2 style="margin: 0">{{ currentMeta.title }}</h2>
        </div>
        <div class="sys-tab-body">
          <StorageRetentionPanel
            :config="props.config"
            @updated="(cfg) => { draft = cloneConfig(cfg); emit('updated', cfg) }"
          />
        </div>
      </div>

      <!-- 9. CLI Command Reference -->
      <div v-else-if="activeSection === 'cli_reference'" class="card sys-shell">
        <div class="sys-sticky-head">
          <h2 style="margin: 0">{{ currentMeta.title }}</h2>
        </div>
        <div class="sys-tab-body">
          <CliReferencePanel
            :server-origin="currentOrigin"
            :db-path="draft.storage.db_path"
            :data-dir="draft.storage.data_dir"
            :port="draft.server.port"
            :auth-enabled="draft.server.auth_enabled"
          />
        </div>
      </div>

      <!-- 8. Autonomous Runner Panel -->
      <div v-else class="card sys-shell">
        <div class="sys-sticky-head">
          <h2 style="margin: 0">{{ currentMeta.title }}</h2>
        </div>
        <div class="sys-tab-body">
          <RunnerSettingsPanel
            :config="draft"
            @updated="(cfg) => { draft = cloneConfig(cfg); emit('updated', cfg); loadComponentStatuses() }"
            @changed="() => { loadComponentStatuses(); emit('changed') }"
          />
        </div>
      </div>
    </section>
  </div>
</template>

<style scoped>
.settings-layout {
  display: grid;
  grid-template-columns: 224px minmax(0, 1fr);
  gap: 16px;
  height: calc(100vh - 98px);
  min-height: 0;
  align-items: stretch;
}
.nav-col {
  height: 100%;
  overflow-y: auto;
  gap: 10px;
  padding: 14px 10px;
  border: none;
}
.panel-col {
  height: 100%;
  min-height: 0;
  overflow: hidden;
  display: flex;
  flex-direction: column;
}
.nav-group-label {
  font-size: 11px;
  font-weight: 600;
  color: var(--text-muted);
  padding: 6px 10px 2px;
  letter-spacing: 0.03em;
}
.nav-item {
  display: flex;
  align-items: center;
  width: 100%;
  text-align: left;
  background: transparent;
  border: none;
  border-radius: 7px;
  padding: 8px 10px;
  color: var(--text-secondary);
  font-size: 14px;
  transition: background 0.14s ease, color 0.14s ease;
}
.nav-item:hover {
  background: var(--bg-subtle);
  color: var(--text-primary);
}
.nav-item.active {
  background: var(--bg-active);
  color: var(--text-primary);
  font-weight: 500;
}
.nav-item-title {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
/* Guided Overview Multi-Column Card Grid */
.guide-body {
  gap: 20px;
}
.guide-section {
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.guide-section-title {
  font-size: 14px;
  font-weight: 600;
  color: var(--text-secondary);
}
.guide-grid {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 12px;
}
.guide-card {
  display: flex;
  flex-direction: column;
  gap: 8px;
  padding: 14px 16px;
  border-radius: 10px;
  background: var(--bg-surface);
  border: none;
  cursor: pointer;
  transition: background 0.15s ease, transform 0.15s ease;
  min-width: 0;
}
.guide-card:hover {
  background: var(--bg-elevated);
}
.guide-card:focus-visible {
  outline: 2px solid var(--focus-ring);
  outline-offset: 2px;
}
.guide-card-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
.guide-card-title {
  font-size: 14.5px;
  font-weight: 600;
  color: var(--text-primary);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.guide-card-summary {
  font-size: 13px;
  line-height: 1.5;
  color: var(--text-secondary);
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
  overflow: hidden;
  min-height: 20px;
}
.guide-card-prereq {
  font-size: 12px;
  color: var(--accent-amber);
}
.guide-card-foot {
  margin-top: auto;
  padding-top: 4px;
  display: flex;
  justify-content: flex-end;
}
.guide-card-action {
  font-size: 13px;
  font-weight: 500;
  color: var(--text-secondary);
  transition: color 0.15s ease;
}
.guide-card:hover .guide-card-action,
.guide-card-action.is-primary {
  color: var(--accent-primary);
}
@media (max-width: 1120px) {
  .guide-grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}
@media (max-width: 720px) {
  .guide-grid {
    grid-template-columns: 1fr;
  }
}
.sub-card {
  background: var(--bg-surface);
  border: none;
  border-radius: 10px;
  padding: 16px 18px;
}
.conn-item {
  border: none;
  border-radius: 8px;
  padding: 12px 14px;
  background: var(--bg-elevated);
}
.ws-card {
  border: none;
  border-radius: 8px;
  padding: 12px 14px;
  background: var(--bg-elevated);
  cursor: pointer;
  transition: background 0.15s ease;
}
.ws-card:hover {
  background: var(--bg-hover);
}
.ws-card.selected {
  background: var(--bg-active-strong);
}
.form-box {
  border-top: 1px solid var(--hairline);
  padding-top: 14px;
  margin-top: 6px;
}
.grid-2 {
  display: grid;
  grid-template-columns: 1fr 160px;
  gap: 12px;
}
.grid-even {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 12px;
}
.grid-3-even {
  display: grid;
  grid-template-columns: 1fr 1fr 1fr;
  gap: 12px;
}
.status-row {
  display: grid;
  grid-template-columns: 130px 1fr 140px 44px auto;
  gap: 10px;
  align-items: center;
}
.color-input {
  padding: 2px;
  height: 36px;
  cursor: pointer;
}
.field {
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.field span {
  font-size: 13px;
  color: var(--text-secondary);
}
.code-box {
  margin: 0;
  padding: 12px 14px;
  border-radius: 8px;
  background: var(--bg-code);
  border: none;
  color: var(--text-code);
  font-family: var(--font-mono);
  font-size: 13px;
  line-height: 1.55;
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
  gap: 6px;
  padding: 12px 14px;
  border-radius: 8px;
  border: none;
  background: var(--bg-elevated);
}
.tool-card code {
  color: var(--accent-cyan);
  font-size: 12px;
}

/* ==================== System Settings Specific Styles ==================== */
/* Status Flow Preview & Table */
.sys-status-preview {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px;
  padding: 10px 12px;
  border-radius: 8px;
  background: var(--bg-panel);
  margin-bottom: 6px;
}
.sys-status-chip {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 4px 10px;
  border-radius: 999px;
  font-size: 13px;
  background: var(--bg-elevated);
  border: none;
  color: var(--text-primary);
}
.sys-status-arrow {
  font-size: 12px;
  color: var(--text-secondary);
}
.sys-status-head,
.sys-status-item {
  display: grid;
  grid-template-columns: 44px 160px 1fr 180px 104px;
  gap: 12px;
  align-items: center;
  padding: 6px 6px;
  border-bottom: none;
}
.sys-status-head {
  font-size: 12.5px;
  font-weight: 600;
  color: var(--text-secondary);
  background: transparent;
  padding-top: 6px;
  padding-bottom: 4px;
}
.sys-status-item {
  border-radius: 8px;
}
.sys-status-item:hover {
  background: var(--bg-subtle);
}
.sys-color-swatch {
  width: 36px;
  height: 36px;
  padding: 2px;
  border-radius: 6px;
  cursor: pointer;
}
.sys-icon-btn {
  width: 30px;
  height: 30px;
  padding: 0;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  font-size: 14px;
}
/* Time Chips */
.sys-time-chips {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
}
.sys-time-chip {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  padding: 3px 8px 3px 10px;
  border-radius: 7px;
  background: var(--bg-elevated);
  border: none;
}
.sys-time-input {
  width: 102px;
  height: 28px;
  border: none !important;
  background: transparent !important;
  padding: 0 !important;
  font-size: 13.5px;
  font-variant-numeric: tabular-nums;
}
.sys-time-del {
  width: 22px;
  height: 22px;
  padding: 0;
  border: none;
  border-radius: 4px;
  background: transparent;
  color: var(--text-secondary);
  cursor: pointer;
  font-size: 14px;
  line-height: 1;
}
.sys-time-del:hover:not(:disabled) {
  color: var(--accent-rose);
  background: var(--bg-hover);
}
.sys-add-chip-btn {
  height: 34px;
  padding: 0 12px;
  font-size: 13px;
}

@media (max-width: 900px) {
  .settings-layout,
  .grid-2,
  .grid-even,
  .grid-3-even,
  .status-row,
  .sys-status-head,
  .sys-status-item {
    grid-template-columns: 1fr;
  }
  .sys-status-head {
    display: none;
  }
}
</style>
