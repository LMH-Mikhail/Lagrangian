<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import {
  PhArrowLeft,
  PhArrowRight,
  PhArrowUpRight,
  PhArrowsClockwise,
  PhCheckCircle,
  PhCpu,
  PhGitBranch,
  PhKanban,
  PhMagnifyingGlass,
  PhPause,
  PhPlanet,
  PhPlay,
  PhSquaresFour,
  PhTicket,
  PhWarningCircle,
  PhX,
} from '@phosphor-icons/vue'
import { api } from '../api/client'
import type { OrbitEdge, OrbitNode, OrbitSnapshot } from '../types/models'
import { useTheme } from '../utils/theme'

const { isDark } = useTheme()

const props = defineProps<{
  snapshot: OrbitSnapshot | null
  loading: boolean
}>()

type NavTab =
  | 'orbit'
  | 'tasks'
  | 'repos'
  | 'integrations'
  | 'knowledge'
  | 'agents'
  | 'runner'
  | 'reports'
  | 'settings'

interface NavTarget {
  section?: string
  repo?: string
  conn?: string
  issue?: string
  kb?: string
  ws?: string
}

const emit = defineEmits<{
  (e: 'refresh'): void
  (e: 'open-task', taskId: string): void
  (e: 'navigate', tab: NavTab, target?: string | NavTarget): void
}>()

type SectorId = 'tasks' | 'products' | 'components' | 'repos' | 'issues'
type ParticleFormation = 'universe' | SectorId

interface ProductLineSummary {
  name: string
  taskNodes: OrbitNode[]
  issueNodes: OrbitNode[]
  repoNodes: OrbitNode[]
  activeCount: number
  blockedCount: number
  accentLight: string
  accentDark: string
}

interface PortalSpec {
  id: SectorId
  eyebrow: string
  title: string
  angleDeg: number
  accentDark: string
  accentLight: string
}

const PORTALS: PortalSpec[] = [
  {
    id: 'tasks',
    eyebrow: 'ACTIVE TASKS',
    title: '活跃任务',
    angleDeg: -90,
    accentDark: '#34d399',
    accentLight: '#059669',
  },
  {
    id: 'products',
    eyebrow: 'PRODUCT LINES',
    title: '业务产品线',
    angleDeg: -18,
    accentDark: '#818cf8',
    accentLight: '#4f46e5',
  },
  {
    id: 'components',
    eyebrow: 'SYSTEM COMPONENTS',
    title: '系统组件',
    angleDeg: 54,
    accentDark: '#38bdf8',
    accentLight: '#0284c7',
  },
  {
    id: 'repos',
    eyebrow: 'CODE REPOSITORIES',
    title: '代码仓库',
    angleDeg: 126,
    accentDark: '#60a5fa',
    accentLight: '#2563eb',
  },
  {
    id: 'issues',
    eyebrow: 'EXTERNAL ISSUES',
    title: '外部工单',
    angleDeg: 198,
    accentDark: '#fbbf24',
    accentLight: '#d97706',
  },
]

const PRODUCT_PALETTE_LIGHT = ['#2563eb', '#7c3aed', '#0d9488', '#d97706', '#e11d48', '#0284c7', '#4f46e5', '#059669']
const PRODUCT_PALETTE_DARK = ['#60a5fa', '#a78bfa', '#2dd4bf', '#fbbf24', '#f472b6', '#38bdf8', '#818cf8', '#34d399']

// --- Navigation & Interaction State ---
const activeSector = ref<SectorId | null>(null) // null = universe overview
const hoveredPortal = ref<SectorId | null>(null)
const selectedProductLine = ref<string>('') // filter inside tasks/issues/repos OR focused product line inside 'products'
const showCatalogOverlay = ref(false)
const catalogSearch = ref('')
const isOrbitRunning = ref(true)

// Inspector state
const selectedNodeId = ref<string>('')
const inspectorOpen = ref(false)
const projectMainBranchDraft = ref('')
const projectBranchCustomMode = ref(false)
const savingProjectBranch = ref(false)
const projectBranchHint = ref('')
const taskProductLineDraft = ref('')
const savingTaskProductLine = ref(false)
const taskProductLineHint = ref('')

// Canvas refs
const stageRef = ref<HTMLElement | null>(null)
const canvasRef = ref<HTMLCanvasElement | null>(null)

// --- Data Extraction & Aggregations ---
function splitCSV(raw?: string): string[] {
  if (!raw) return []
  return raw
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean)
}

const allNodes = computed<OrbitNode[]>(() => props.snapshot?.nodes || [])
const allEdges = computed<OrbitEdge[]>(() => props.snapshot?.edges || [])

const nodeById = computed<Map<string, OrbitNode>>(() => {
  const m = new Map<string, OrbitNode>()
  for (const n of allNodes.value) m.set(n.id, n)
  return m
})

const taskNodes = computed<OrbitNode[]>(() => allNodes.value.filter((n) => n.ring === 1))
const issueNodes = computed<OrbitNode[]>(() => allNodes.value.filter((n) => n.ring === 2))
const repoNodes = computed<OrbitNode[]>(() => allNodes.value.filter((n) => n.ring === 3))
const componentNodes = computed<OrbitNode[]>(() => allNodes.value.filter((n) => n.ring === 4))

const linkedRepoIds = computed<Set<string>>(() => {
  const set = new Set<string>()
  for (const e of allEdges.value) {
    if (e.kind === 'task_project' && e.to_id) set.add(e.to_id)
  }
  return set
})

const linkedIssueIds = computed<Set<string>>(() => {
  const set = new Set<string>()
  for (const e of allEdges.value) {
    if (e.kind === 'task_issue' && e.to_id) set.add(e.to_id)
  }
  return set
})

const activeRepoNodes = computed<OrbitNode[]>(() => {
  const linked = linkedRepoIds.value
  const list = repoNodes.value.filter((n) => linked.has(n.id) || n.status === 'dirty')
  return list.length > 0 ? list : repoNodes.value.slice(0, 12)
})

const degradedComponents = computed<OrbitNode[]>(() =>
  componentNodes.value.filter((n) => n.status === 'degraded' || n.status === 'offline'),
)

const sortedComponents = computed<OrbitNode[]>(() => {
  const rank = (st?: string) => {
    if (st === 'degraded' || st === 'offline') return 0
    if (st === 'online' || st === 'healthy') return 1
    if (st === 'planned') return 2
    return 3
  }
  return [...componentNodes.value].sort((a, b) => rank(a.status) - rank(b.status) || a.label.localeCompare(b.label))
})

const productLineSummaries = computed<ProductLineSummary[]>(() => {
  const byName = new Map<string, ProductLineSummary>()
  const ensure = (raw: string): ProductLineSummary => {
    const name = raw.trim() || '未分组'
    let s = byName.get(name)
    if (!s) {
      s = {
        name,
        taskNodes: [],
        issueNodes: [],
        repoNodes: [],
        activeCount: 0,
        blockedCount: 0,
        accentLight: '#2563eb',
        accentDark: '#60a5fa',
      }
      byName.set(name, s)
    }
    return s
  }

  for (const n of taskNodes.value) {
    const pl = ensure(n.meta?.product_line || '未分组')
    pl.taskNodes.push(n)
    if (n.status === 'in_progress') pl.activeCount++
    if (n.status === 'blocked') pl.blockedCount++
  }
  for (const n of issueNodes.value) {
    for (const plName of splitCSV(n.meta?.product_lines)) {
      byName.get(plName)?.issueNodes.push(n)
    }
  }
  for (const n of repoNodes.value) {
    for (const plName of splitCSV(n.meta?.product_lines)) {
      byName.get(plName)?.repoNodes.push(n)
    }
  }

  const list = Array.from(byName.values())
  list.sort((a, b) => {
    if (a.name === '未分组') return 1
    if (b.name === '未分组') return -1
    if (b.taskNodes.length !== a.taskNodes.length) return b.taskNodes.length - a.taskNodes.length
    return a.name.localeCompare(b.name)
  })
  list.forEach((pl, idx) => {
    pl.accentLight = PRODUCT_PALETTE_LIGHT[idx % PRODUCT_PALETTE_LIGHT.length]
    pl.accentDark = PRODUCT_PALETTE_DARK[idx % PRODUCT_PALETTE_DARK.length]
  })
  return list
})

const existingProductLineNames = computed<string[]>(() =>
  productLineSummaries.value.map((p) => p.name).filter((name) => name !== '未分组'),
)

const focusedProductSummary = computed<ProductLineSummary | null>(() => {
  if (activeSector.value !== 'products' || !selectedProductLine.value) return null
  return productLineSummaries.value.find((p) => p.name === selectedProductLine.value) || null
})

// Filtered sector item lists
const filteredTasks = computed<OrbitNode[]>(() => {
  const pl = selectedProductLine.value
  const list = pl
    ? taskNodes.value.filter((n) => (n.meta?.product_line || '未分组') === pl)
    : taskNodes.value
  const rank = (st?: string) => {
    if (st === 'blocked') return 0
    if (st === 'in_progress') return 1
    if (st === 'in_review' || st === 'review') return 2
    return 3
  }
  return [...list].sort((a, b) => rank(a.status) - rank(b.status))
})

const filteredIssues = computed<OrbitNode[]>(() => {
  const pl = selectedProductLine.value
  if (!pl) return issueNodes.value
  return issueNodes.value.filter((n) => splitCSV(n.meta?.product_lines).includes(pl))
})

const filteredActiveRepos = computed<OrbitNode[]>(() => {
  const pl = selectedProductLine.value
  if (!pl) return activeRepoNodes.value
  return repoNodes.value.filter((n) => splitCSV(n.meta?.product_lines).includes(pl))
})

const catalogRepos = computed<OrbitNode[]>(() => {
  const q = catalogSearch.value.trim().toLowerCase()
  const linked = linkedRepoIds.value
  let list = [...repoNodes.value]
  if (q) {
    list = list.filter(
      (n) =>
        n.label.toLowerCase().includes(q) ||
        (n.subtitle || '').toLowerCase().includes(q) ||
        (n.meta?.product_lines || '').toLowerCase().includes(q),
    )
  }
  list.sort((a, b) => {
    const aAct = linked.has(a.id) ? 0 : 1
    const bAct = linked.has(b.id) ? 0 : 1
    if (aAct !== bAct) return aAct - bAct
    return a.label.localeCompare(b.label)
  })
  return list
})

// Portal dynamic metrics & hover preview captions
function portalCountText(id: SectorId): string {
  switch (id) {
    case 'tasks':
      return `${taskNodes.value.length} 项`
    case 'products':
      return `${productLineSummaries.value.length} 条`
    case 'components':
      return degradedComponents.value.length > 0
        ? `${degradedComponents.value.length} 项异常 · 共 ${componentNodes.value.length}`
        : `${componentNodes.value.length} 项正常`
    case 'repos':
      return `${repoNodes.value.length} 个`
    case 'issues':
      return `${issueNodes.value.length} 项`
  }
}

function portalPreviewText(id: SectorId): string {
  switch (id) {
    case 'tasks': {
      const inProg = taskNodes.value.filter((n) => n.status === 'in_progress').length
      const blocked = taskNodes.value.filter((n) => n.status === 'blocked').length
      return blocked > 0 ? `${inProg} 项推进中 · ${blocked} 项阻塞` : `${inProg} 项推进中 · 点击展开任务矩阵`
    }
    case 'products': {
      const names = productLineSummaries.value
        .slice(0, 5)
        .map((p) => p.name)
        .join(' · ')
      return names || '暂无产品线归组'
    }
    case 'components': {
      if (degradedComponents.value.length > 0) {
        return `需关注：${degradedComponents.value.map((c) => c.label).slice(0, 2).join('、')}`
      }
      const online = componentNodes.value.filter((n) => n.status === 'online').length
      return `${online} 项在线运行 · 全部健康`
    }
    case 'repos':
      return `${activeRepoNodes.value.length} 个已关联活跃任务 · 支持全量检索`
    case 'issues': {
      const keys = issueNodes.value.slice(0, 4).map((n) => n.label).join(' · ')
      return keys || '当前无待跟进外部工单'
    }
  }
}

const sectorHeadline = computed<{ eyebrow: string; title: string; subtitle: string }>(() => {
  const s = activeSector.value
  if (s === 'tasks') {
    const inProg = filteredTasks.value.filter((n) => n.status === 'in_progress').length
    const review = filteredTasks.value.filter((n) => n.status === 'in_review' || n.status === 'review').length
    const blocked = filteredTasks.value.filter((n) => n.status === 'blocked').length
    const parts = [`${filteredTasks.value.length} 项活跃任务`]
    if (inProg > 0) parts.push(`${inProg} 项进行中`)
    if (review > 0) parts.push(`${review} 项待验收`)
    if (blocked > 0) parts.push(`${blocked} 项阻塞`)
    return {
      eyebrow: 'ACTIVE TASKS',
      title: parts.join(' · '),
      subtitle: '点击任一任务查看关联工单、仓库分支或直接进入任务台账',
    }
  }
  if (s === 'issues') {
    const inProg = filteredIssues.value.filter((n) => n.meta?.state_category === 'in_progress' || linkedIssueIds.value.has(n.id)).length
    return {
      eyebrow: 'EXTERNAL ISSUES',
      title: `${filteredIssues.value.length} 项外部工单 · ${inProg} 项活跃跟进`,
      subtitle: '实时聚合已同步且未暂停的外部工单，点击查看关联任务或跳转原工单',
    }
  }
  if (s === 'repos') {
    return {
      eyebrow: 'CODE REPOSITORIES',
      title: `${activeRepoNodes.value.length} 个活跃关联仓库 · 共索引 ${repoNodes.value.length} 个`,
      subtitle: '优先聚焦与当前任务绑定的代码仓，点击下方按钮可检索全部仓库',
    }
  }
  if (s === 'components') {
    const deg = degradedComponents.value.length
    const online = componentNodes.value.filter((n) => n.status === 'online').length
    return {
      eyebrow: 'SYSTEM COMPONENTS',
      title:
        deg > 0
          ? `${componentNodes.value.length} 项系统组件 · ${deg} 项异常待关注`
          : `${componentNodes.value.length} 项系统组件 · ${online} 项在线健康`,
      subtitle: '覆盖代码托管、工单系统、工作站、AI 模型、机器人与知识库实时状态',
    }
  }
  if (s === 'products') {
    if (focusedProductSummary.value) {
      const fp = focusedProductSummary.value
      return {
        eyebrow: `PRODUCT LINE · ${fp.name}`,
        title: `${fp.name} 业务星域`,
        subtitle: `${fp.taskNodes.length} 项任务 · ${fp.issueNodes.length} 项外部工单 · ${fp.repoNodes.length} 个关联仓库`,
      }
    }
    return {
      eyebrow: 'PRODUCT LINES',
      title: `${productLineSummaries.value.length} 条业务产品线星域`,
      subtitle: '按业务域聚合任务、外部工单与关联代码仓，点击任一产品线深入全貌',
    }
  }
  return { eyebrow: 'LAGRANGIAN', title: '星轨总览', subtitle: '' }
})

// --- Actions ---
function enterSector(id: SectorId) {
  activeSector.value = id
  hoveredPortal.value = null
  selectedProductLine.value = ''
  showCatalogOverlay.value = false
  catalogSearch.value = ''
}

function backToUniverse() {
  activeSector.value = null
  hoveredPortal.value = null
  selectedProductLine.value = ''
  showCatalogOverlay.value = false
  inspectorOpen.value = false
  selectedNodeId.value = ''
}

function focusProductLine(name: string) {
  activeSector.value = 'products'
  selectedProductLine.value = name
  showCatalogOverlay.value = false
}

function openNodeInspector(node: OrbitNode) {
  selectedNodeId.value = node.id
  inspectorOpen.value = true
}

function closeInspector() {
  inspectorOpen.value = false
}

const selectedNode = computed<OrbitNode | null>(() => {
  if (!selectedNodeId.value) return null
  return nodeById.value.get(selectedNodeId.value) || null
})

const selectedNodeRelated = computed<OrbitNode[]>(() => {
  const node = selectedNode.value
  if (!node) return []
  const ids = new Set<string>()
  for (const e of allEdges.value) {
    if (e.from_id === node.id && e.to_id) ids.add(e.to_id)
    if (e.to_id === node.id && e.from_id) ids.add(e.from_id)
  }
  const out: OrbitNode[] = []
  ids.forEach((id) => {
    const hit = nodeById.value.get(id)
    if (hit) out.push(hit)
  })
  return out
})

interface NodeDestination {
  primaryLabel: string
  tab: NavTab
  target?: NavTarget
  secondarySettingsSection?: string
}

function stripPrefix(id: string, prefix: string): string {
  if (!id.startsWith(prefix)) return ''
  const rest = id.slice(prefix.length)
  if (!rest || rest === 'unconfigured' || rest === 'local-git' || rest === 'catalog') return ''
  return rest
}

function resolveNodeDestination(node: OrbitNode | null): NodeDestination | null {
  if (!node) return null
  if (node.kind === 'task' && node.meta?.task_id) {
    return { primaryLabel: '打开任务详情', tab: 'tasks' }
  }
  if (node.kind === 'issue') {
    if (node.meta?.task_id) return { primaryLabel: '查看所属任务', tab: 'tasks' }
    return {
      primaryLabel: '进入外部工单',
      tab: 'integrations',
      target: { issue: node.meta?.issue_key || node.label },
    }
  }
  if (node.kind === 'project') {
    return {
      primaryLabel: '进入项目与分支',
      tab: 'repos',
      target: { repo: node.meta?.repo_name || node.label },
    }
  }
  if (node.kind !== 'component') return null
  const compKind = node.meta?.kind || ''
  switch (compKind) {
    case 'code_host': {
      const connId = stripPrefix(node.id, 'code_host:')
      return {
        primaryLabel: '进入项目与分支',
        tab: 'repos',
        target: connId ? { conn: connId } : undefined,
        secondarySettingsSection: 'code_host',
      }
    }
    case 'workspace_repo':
      return { primaryLabel: '进入项目与分支', tab: 'repos', secondarySettingsSection: 'code_host' }
    case 'issue_tracker': {
      const connId = stripPrefix(node.id, 'issue_tracker:')
      return {
        primaryLabel: '进入外部工单',
        tab: 'integrations',
        target: connId ? { conn: connId } : undefined,
        secondarySettingsSection: 'issue_tracker',
      }
    }
    case 'knowledge_base': {
      const kbId = stripPrefix(node.id, 'knowledge_base:')
      return {
        primaryLabel: '进入知识库',
        tab: 'knowledge',
        target: kbId ? { kb: kbId } : undefined,
        secondarySettingsSection: 'knowledge_base',
      }
    }
    case 'workstation':
      return {
        primaryLabel: '查看该节点对话',
        tab: 'agents',
        target: node.meta?.workstation_id ? { ws: node.meta.workstation_id } : undefined,
        secondarySettingsSection: 'agent_source',
      }
    case 'agent_source':
      return { primaryLabel: '进入 AI 对话', tab: 'agents', secondarySettingsSection: 'agent_source' }
    case 'auto_runner':
      return { primaryLabel: '进入自主执行', tab: 'runner', secondarySettingsSection: 'auto_runner' }
    case 'llm_provider':
      return { primaryLabel: '进入工作报告', tab: 'reports', secondarySettingsSection: 'llm_provider' }
    case 'bot_channel':
      return { primaryLabel: '进入工作报告', tab: 'reports', secondarySettingsSection: 'bot_channel' }
    case 'mcp_gateway':
      return { primaryLabel: '打开 MCP 网关配置', tab: 'settings', target: { section: 'mcp_gateway' } }
    default:
      return { primaryLabel: '打开接入与设置', tab: 'settings' }
  }
}

const selectedDestination = computed(() => resolveNodeDestination(selectedNode.value))

function openNodeDestination(node: OrbitNode | null) {
  if (!node) return
  if ((node.kind === 'task' || node.kind === 'issue') && node.meta?.task_id) {
    emit('open-task', node.meta.task_id)
    return
  }
  const dest = resolveNodeDestination(node)
  if (!dest) return
  emit('navigate', dest.tab, dest.target)
}

function statusLabel(st?: string): string {
  const map: Record<string, string> = {
    backlog: '待规划',
    todo: '待规划',
    ready: '就绪',
    in_progress: '进行中',
    blocked: '阻塞中',
    in_review: '待验收',
    review: '待验收',
    done: '已完成',
    canceled: '已取消',
    bound: '已关联',
    open: '开放中',
    merged: '已合并',
    closed: '已关闭',
    online: '在线',
    offline: '离线',
    degraded: '异常',
    disabled: '已停用',
    planned: '待配置',
    dirty: '有改动',
    remote: '远端托管',
  }
  return (st && map[st]) || st || '运行中'
}

function statusTone(node: OrbitNode): string {
  if (node.status === 'blocked' || node.status === 'degraded' || node.status === 'offline') return 'danger'
  if (node.status === 'in_review' || node.status === 'review' || node.status === 'dirty') return 'warning'
  if (node.status === 'in_progress' || node.status === 'online') return 'success'
  if (node.kind === 'issue') return 'warning'
  if (node.kind === 'project') return linkedRepoIds.value.has(node.id) ? 'primary' : 'muted'
  return 'muted'
}

function nodeLayerCaption(node: OrbitNode): string {
  if (node.kind === 'task') return '活跃任务'
  if (node.kind === 'issue') return '外部工单'
  if (node.kind === 'project') return '代码仓库'
  if (node.kind === 'component') return '系统组件'
  return '星轨节点'
}

const selectedProjectBranches = computed<string[]>(() => {
  const set = new Set<string>()
  const def = (selectedNode.value?.meta?.default_branch || selectedNode.value?.subtitle || '').trim()
  if (def) set.add(def)
  for (const s of splitCSV(selectedNode.value?.meta?.branches)) set.add(s)
  return Array.from(set)
})

watch(
  selectedNode,
  (node) => {
    projectBranchHint.value = ''
    projectBranchCustomMode.value = false
    taskProductLineHint.value = ''
    if (node && node.kind === 'project') {
      projectMainBranchDraft.value = node.meta?.default_branch || node.subtitle || 'main'
    } else {
      projectMainBranchDraft.value = ''
    }
    if (node && node.kind === 'task') {
      taskProductLineDraft.value =
        node.meta?.product_line_source === 'manual'
          ? node.meta?.product_line || ''
          : node.meta?.product_line && node.meta.product_line !== '未分组'
            ? node.meta.product_line
            : ''
    } else {
      taskProductLineDraft.value = ''
    }
  },
  { immediate: true },
)

async function saveOrbitTaskProductLine(clearOverride = false) {
  const node = selectedNode.value
  if (!node || node.kind !== 'task' || !node.meta?.task_id) return
  const target = clearOverride ? '' : taskProductLineDraft.value.trim()
  if (!clearOverride && !target) {
    taskProductLineHint.value = '产品线名称不能为空'
    return
  }
  savingTaskProductLine.value = true
  taskProductLineHint.value = ''
  try {
    await api.updateTask(node.meta.task_id, { product_line: target })
    taskProductLineHint.value = clearOverride ? '已恢复自动归属' : `已归属到产品线：${target}`
    emit('refresh')
  } catch (err) {
    taskProductLineHint.value = err instanceof Error ? err.message : '保存失败'
  } finally {
    savingTaskProductLine.value = false
  }
}

function onOrbitBranchSelectChange(ev: Event) {
  const val = (ev.target as HTMLSelectElement).value
  if (val === '__custom__') {
    projectBranchCustomMode.value = true
    projectMainBranchDraft.value = ''
  } else {
    projectBranchCustomMode.value = false
    projectMainBranchDraft.value = val
  }
}

async function saveOrbitProjectMainBranch(clearOverride = false) {
  const node = selectedNode.value
  if (!node || node.kind !== 'project') return
  const projectName = node.meta?.repo_name || node.label
  const target = clearOverride ? '' : projectMainBranchDraft.value.trim()
  if (!clearOverride && !target) {
    projectBranchHint.value = '主分支名不能为空'
    return
  }
  savingProjectBranch.value = true
  projectBranchHint.value = ''
  try {
    await api.setProjectDefaultBranch(projectName, target)
    projectBranchHint.value = clearOverride ? '已恢复自动识别' : `已保存主分支：${target}`
    emit('refresh')
  } catch (err) {
    projectBranchHint.value = err instanceof Error ? err.message : '保存失败'
  } finally {
    savingProjectBranch.value = false
  }
}

// --- Portal Screen Coordinates (synchronized between DOM buttons and Canvas Spotlight) ---
const stageW = ref(1280)
const stageH = ref(760)

function getPortalScreenPos(portal: PortalSpec): { x: number; y: number } {
  const w = stageW.value
  const h = stageH.value
  const cx = w * 0.5
  const cy = h * 0.51
  const rx = Math.min(w * 0.36, 440)
  const ry = Math.min(h * 0.35, 255)
  const rad = (portal.angleDeg * Math.PI) / 180
  return {
    x: cx + Math.cos(rad) * rx,
    y: cy + Math.sin(rad) * ry,
  }
}

function portalStyle(portal: PortalSpec) {
  const pos = getPortalScreenPos(portal)
  const isHovered = hoveredPortal.value === portal.id
  const isDimmed = hoveredPortal.value !== null && !isHovered
  return {
    left: `${pos.x}px`,
    top: `${pos.y}px`,
    opacity: isDimmed ? 0.38 : 1,
    '--portal-accent': isDark.value ? portal.accentDark : portal.accentLight,
  }
}

// =========================================================================
// 3D Multi-Morphing Particle Galaxy Engine (BlueYard-inspired, Dual-Theme)
// =========================================================================
interface Vec3 {
  x: number
  y: number
  z: number
}

interface GalaxyParticle {
  // Current animated 3D position
  x: number
  y: number
  z: number
  // Pre-computed target formations
  targets: Record<ParticleFormation, Vec3>
  size: number
  baseAlpha: number
  tint: number // 0..4
  phase: number
  spinSpeed: number
  morphSpeed: number
}

interface SpotlightSpark {
  angle: number
  radius: number
  speed: number
  size: number
  alpha: number
  phase: number
}

const PARTICLE_COUNT = 3000
let particles: GalaxyParticle[] = []
let spotlightSparks: SpotlightSpark[] = []
let darkSprites: HTMLCanvasElement[] = []
let lightSprites: HTMLCanvasElement[] = []

let rafId: number | null = null
let lastTs = 0
let elapsed = 0
let dpr = 1

// Camera & interaction smoothing
let pointerNormX = 0
let pointerNormY = 0
let camPitch = 0.62
let camYaw = 0
let targetCamPitch = 0.62
let targetCamYaw = 0
let camZoom = 1.0
let targetCamZoom = 1.0
let spotlightMix = 0
let lastSpotX = 640
let lastSpotY = 380
let lastSpotColor = '#60a5fa'

let dragging = false
let dragStartX = 0
let dragStartY = 0
let dragInitYaw = 0
let dragInitPitch = 0.62

function seededRand(seed: number): () => number {
  let s = seed % 2147483647
  if (s <= 0) s += 2147483646
  return () => {
    s = (s * 16807) % 2147483647
    return (s - 1) / 2147483646
  }
}

function buildSprites(dark: boolean): HTMLCanvasElement[] {
  const palettes = dark
    ? [
        ['rgba(248,250,252,1)', 'rgba(219,234,254,0.65)', 'rgba(147,197,253,0)'], // Starlight white
        ['rgba(147,197,253,1)', 'rgba(59,130,246,0.68)', 'rgba(37,99,235,0)'], // Electric sapphire
        ['rgba(125,211,252,1)', 'rgba(14,165,233,0.62)', 'rgba(2,132,199,0)'], // Luminous cyan
        ['rgba(196,181,253,1)', 'rgba(139,92,246,0.58)', 'rgba(109,40,217,0)'], // Nebula violet
        ['rgba(249,168,212,0.95)', 'rgba(192,132,252,0.52)', 'rgba(147,51,234,0)'], // Rose-violet edge
      ]
    : [
        ['rgba(30,58,138,0.92)', 'rgba(37,99,235,0.42)', 'rgba(37,99,235,0)'], // Deep cobalt ink
        ['rgba(29,78,216,0.88)', 'rgba(59,130,246,0.36)', 'rgba(59,130,246,0)'], // Royal sapphire
        ['rgba(3,105,161,0.86)', 'rgba(14,165,233,0.34)', 'rgba(14,165,233,0)'], // Cerulean ink
        ['rgba(79,70,229,0.84)', 'rgba(124,58,237,0.32)', 'rgba(124,58,237,0)'], // Indigo-amethyst
        ['rgba(147,51,234,0.78)', 'rgba(192,132,252,0.28)', 'rgba(192,132,252,0)'], // Plum dust
      ]

  return palettes.map(([c0, c1, c2]) => {
    const sz = 28
    const off = document.createElement('canvas')
    off.width = sz
    off.height = sz
    const g = off.getContext('2d')!
    const grad = g.createRadialGradient(sz / 2, sz / 2, 0, sz / 2, sz / 2, sz / 2)
    grad.addColorStop(0, c0)
    grad.addColorStop(0.32, c1)
    grad.addColorStop(1, c2)
    g.fillStyle = grad
    g.fillRect(0, 0, sz, sz)
    return off
  })
}

function initParticles() {
  const rand = seededRand(20261207)
  particles = []

  for (let i = 0; i < PARTICLE_COUNT; i++) {
    const frac = i / PARTICLE_COUNT

    // 1. UNIVERSE: Multi-ring / spiral nebula galaxy (BlueYard core + concentric spiral arms)
    let ux = 0
    let uy = 0
    let uz = 0
    if (frac < 0.2) {
      // Dense luminous core
      const r = Math.pow(rand(), 1.45) * 0.25
      const a = rand() * Math.PI * 2
      ux = Math.cos(a) * r
      uz = Math.sin(a) * r
      uy = (rand() - 0.5) * 0.08 * (1 - r * 2)
    } else if (frac < 0.78) {
      // Sweeping 3-arm logarithmic spiral bands + nested concentric nebula ridges (BlueYard signature)
      const arm = i % 3
      const t = Math.pow(rand(), 0.78)
      const r = 0.22 + t * 0.78
      const spiralTwist = r * 4.8
      const spread = (rand() - 0.5) * (0.38 + r * 0.36)
      const a = (arm * Math.PI * 2) / 3 + spiralTwist + spread
      const ringBias = Math.sin(r * 19) * 0.045
      ux = Math.cos(a) * (r + ringBias)
      uz = Math.sin(a) * (r + ringBias)
      uy = (rand() - 0.5) * (0.075 + 0.065 * (1 - t))
    } else {
      // Outer gossamer violet-cyan halo dust
      const r = 0.54 + rand() * 0.62
      const a = rand() * Math.PI * 2
      ux = Math.cos(a) * r
      uz = Math.sin(a) * r
      uy = (rand() - 0.5) * 0.18
    }

    // 2. TASKS: Diagonal 3D double-helix ribbon (BlueYard Biology-inspired flow)
    const ht = (frac - 0.5) * 2.55
    const strand = i % 2 === 0 ? 0 : Math.PI
    const helixR = 0.24 + (rand() - 0.5) * 0.14
    const helixA = ht * 3.6 + strand
    const hx0 = ht * 0.85
    const hy0 = Math.sin(helixA) * helixR + (rand() - 0.5) * 0.12
    const hz0 = Math.cos(helixA) * helixR + (rand() - 0.5) * 0.12
    // Gentle diagonal tilt
    const tx = hx0 * 0.94 - hy0 * 0.34
    const ty = hx0 * 0.34 + hy0 * 0.94
    const tz = hz0

    // 3. ISSUES: Intersecting 3D atomic orbital rings (BlueYard Computation-inspired)
    const ringIdx = i % 3
    const oa = rand() * Math.PI * 2
    const orad = 0.54 + (rand() - 0.5) * 0.14
    let ix = Math.cos(oa) * orad
    let iy = (rand() - 0.5) * 0.07
    let iz = Math.sin(oa) * orad
    if (ringIdx === 1) {
      const tmp = iy
      iy = iz * 0.82 + tmp * 0.57
      iz = -iz * 0.57 + tmp * 0.82
    } else if (ringIdx === 2) {
      const tmp = ix
      ix = tmp * 0.65 - iy * 0.76
      iy = tmp * 0.76 + iy * 0.65
    }
    if (frac > 0.82) {
      // Outer ambient nebula scatter
      const r2 = 0.7 + rand() * 0.55
      const a2 = rand() * Math.PI * 2
      ix = Math.cos(a2) * r2
      iz = Math.sin(a2) * r2
      iy = (rand() - 0.5) * 0.4
    }

    // 4. REPOS: Structured 3D spherical geodesic lattice + orbital belt (BlueYard Networks-inspired)
    let rx = 0
    let ry = 0
    let rz = 0
    if (frac < 0.76) {
      const phi = Math.acos(1 - 2 * ((i + 0.5) / (PARTICLE_COUNT * 0.76)))
      const theta = Math.PI * (1 + Math.sqrt(5)) * i
      const sr = 0.62 + (rand() - 0.5) * 0.04
      rx = Math.sin(phi) * Math.cos(theta) * sr
      ry = Math.cos(phi) * sr
      rz = Math.sin(phi) * Math.sin(theta) * sr
    } else {
      const br = 0.78 + rand() * 0.42
      const ba = rand() * Math.PI * 2
      rx = Math.cos(ba) * br
      rz = Math.sin(ba) * br
      ry = (rand() - 0.5) * 0.25
    }

    // 5. COMPONENTS: Neural dual-hemisphere cloud & flowing wave (BlueYard Data-inspired)
    const lobe = i % 2 === 0 ? -1 : 1
    const na = rand() * Math.PI * 2
    const nr = Math.pow(rand(), 0.7) * 0.48
    const cx0 = lobe * 0.34 + Math.cos(na) * nr * 0.9
    const cy0 = Math.sin(na) * nr * 0.72 + Math.sin(cx0 * 5.2) * 0.08
    const cz0 = (rand() - 0.5) * 0.45

    // 6. PRODUCTS: Expansive calm deep-field star band (BlueYard brand view-inspired)
    const px = (rand() - 0.5) * 2.4
    const pz = (rand() - 0.5) * 1.4
    const py = Math.sin(px * 1.8) * 0.18 + (rand() - 0.5) * 0.42

    // Color tint biased by radius in universe mode (white/sapphire core -> cyan mid -> violet edge)
    const distU = Math.hypot(ux, uz)
    let tint = 1
    if (distU < 0.26) tint = rand() < 0.55 ? 0 : 1
    else if (distU < 0.62) tint = rand() < 0.5 ? 1 : 2
    else if (distU < 0.92) tint = rand() < 0.55 ? 3 : 2
    else tint = rand() < 0.6 ? 4 : 3

    particles.push({
      x: ux,
      y: uy,
      z: uz,
      targets: {
        universe: { x: ux, y: uy, z: uz },
        tasks: { x: tx, y: ty, z: tz },
        issues: { x: ix, y: iy, z: iz },
        repos: { x: rx, y: ry, z: rz },
        components: { x: cx0, y: cy0, z: cz0 },
        products: { x: px, y: py, z: pz },
      },
      size: distU < 0.26 ? 1.7 + rand() * 2.2 : 1.3 + rand() * 2.3,
      baseAlpha: distU < 0.26 ? 0.55 + rand() * 0.45 : 0.28 + rand() * 0.58,
      tint,
      phase: rand() * Math.PI * 2,
      spinSpeed: 0.045 + (1 - Math.min(distU, 1)) * 0.075,
      morphSpeed: 2.2 + rand() * 1.9,
    })
  }

  spotlightSparks = []
  for (let i = 0; i < 130; i++) {
    spotlightSparks.push({
      angle: rand() * Math.PI * 2,
      radius: 10 + Math.pow(rand(), 0.72) * 86,
      speed: (rand() < 0.5 ? 1 : -1) * (0.2 + rand() * 0.45),
      size: 1.1 + rand() * 2.1,
      alpha: 0.35 + rand() * 0.6,
      phase: rand() * Math.PI * 2,
    })
  }
}

function getFormation(): ParticleFormation {
  return activeSector.value || 'universe'
}

function drawFrame(dt: number) {
  const canvas = canvasRef.value
  if (!canvas) return
  const ctx = canvas.getContext('2d')
  if (!ctx) return

  const w = stageW.value
  const h = stageH.value
  const dark = isDark.value
  const formation = getFormation()
  const isUniverse = formation === 'universe'

  // Smooth camera transitions per mode
  const desiredPitch = isUniverse ? 0.62 + pointerNormY * 0.12 : 0.24 + pointerNormY * 0.08
  const desiredZoom = isUniverse ? 1.0 : 1.18
  if (!dragging) {
    targetCamPitch = desiredPitch
    targetCamYaw = pointerNormX * (isUniverse ? 0.16 : 0.12)
  }
  targetCamZoom = desiredZoom

  const camLerp = Math.min(1, dt * 3.8)
  camPitch += (targetCamPitch - camPitch) * camLerp
  camYaw += (targetCamYaw - camYaw) * camLerp
  camZoom += (targetCamZoom - camZoom) * camLerp

  // Smooth spotlight dimming on universe hover
  const hp = isUniverse ? hoveredPortal.value : null
  const targetSpot = hp ? 1 : 0
  spotlightMix += (targetSpot - spotlightMix) * Math.min(1, dt * 6.5)
  if (hp) {
    const spec = PORTALS.find((p) => p.id === hp)
    if (spec) {
      const pos = getPortalScreenPos(spec)
      lastSpotX = pos.x
      lastSpotY = pos.y
      lastSpotColor = dark ? spec.accentDark : spec.accentLight
    }
  }

  ctx.save()
  ctx.setTransform(dpr, 0, 0, dpr, 0, 0)

  // 1. Clean Seamless Backdrop (Dark Deep Cosmos vs Light Gallery Alabaster)
  const cx = w * 0.5
  const cy = isUniverse ? h * 0.51 : h * 0.48
  const bgGrad = ctx.createRadialGradient(cx, cy, 10, cx, cy, Math.max(w, h) * 0.72)
  if (dark) {
    bgGrad.addColorStop(0, isUniverse ? '#0b152c' : '#0a1224')
    bgGrad.addColorStop(0.48, '#060b16')
    bgGrad.addColorStop(1, '#03050a')
  } else {
    bgGrad.addColorStop(0, isUniverse ? '#ecf2fc' : '#eef3fb')
    bgGrad.addColorStop(0.55, '#f6f8fc')
    bgGrad.addColorStop(1, '#f3f6fb')
  }
  ctx.fillStyle = bgGrad
  ctx.fillRect(0, 0, w, h)

  // Subtle volumetric core glow under the spiral nebula (much softer in sector view so text shines)
  const coreGlowAlpha = (isUniverse ? 1 - spotlightMix * 0.65 : 0.45) * (dark ? 1 : 0.52)
  const coreRadius = Math.min(w, h) * (isUniverse ? 0.36 : 0.42)
  const coreGlow = ctx.createRadialGradient(cx, cy, 0, cx, cy, coreRadius)
  if (dark) {
    coreGlow.addColorStop(0, `rgba(59, 130, 246, ${0.24 * coreGlowAlpha})`)
    coreGlow.addColorStop(0.45, `rgba(99, 102, 241, ${0.1 * coreGlowAlpha})`)
    coreGlow.addColorStop(1, 'rgba(6, 11, 22, 0)')
  } else {
    coreGlow.addColorStop(0, `rgba(37, 99, 235, ${0.11 * coreGlowAlpha})`)
    coreGlow.addColorStop(0.5, `rgba(99, 102, 241, ${0.045 * coreGlowAlpha})`)
    coreGlow.addColorStop(1, 'rgba(246, 248, 252, 0)')
  }
  ctx.fillStyle = coreGlow
  ctx.fillRect(0, 0, w, h)

  // 2. Render 2,100 3D Morphing Nebula Particles
  const sprites = dark ? darkSprites : lightSprites
  ctx.globalCompositeOperation = dark ? 'lighter' : 'source-over'

  const baseScale = Math.min(w * 0.44, h * 0.52) * camZoom
  const cosPitch = Math.cos(camPitch)
  const sinPitch = Math.sin(camPitch)
  const globalSpin = isUniverse ? elapsed * 0.08 : elapsed * 0.055
  const globalAlphaScale = isUniverse
    ? 1 - spotlightMix * (dark ? 0.72 : 0.66)
    : dark
      ? 0.62
      : 0.42

  for (let i = 0; i < particles.length; i++) {
    const p = particles[i]
    const tgt = p.targets[formation]

    // Morph smoothly toward active formation
    const m = Math.min(1, dt * p.morphSpeed)
    p.x += (tgt.x - p.x) * m
    p.y += (tgt.y - p.y) * m
    p.z += (tgt.z - p.z) * m

    // Apply gentle orbital rotation around Y axis
    const rotA = camYaw + globalSpin * (isUniverse ? 0.65 + p.spinSpeed * 4 : 0.85)
    const cosA = Math.cos(rotA)
    const sinA = Math.sin(rotA)
    const rx = p.x * cosA - p.z * sinA
    const rz = p.x * sinA + p.z * cosA
    const ry = p.y

    // Apply camera pitch around X axis
    const py = ry * cosPitch - rz * sinPitch
    const pz = ry * sinPitch + rz * cosPitch

    const fov = 3.1
    const depthDenom = fov - pz
    if (depthDenom <= 0.35) continue
    const persp = fov / depthDenom

    const sx = cx + rx * baseScale * persp
    const sy = cy + py * baseScale * persp
    if (sx < -24 || sx > w + 24 || sy < -24 || sy > h + 24) continue

    const twinkle = 0.76 + 0.24 * Math.sin(elapsed * 2.1 + p.phase)
    const depthFade = Math.max(0.24, Math.min(1.08, 0.72 + pz * 0.35))
    const alpha = Math.min(1, p.baseAlpha * twinkle * depthFade * globalAlphaScale)
    if (alpha <= 0.015) continue

    const drawSz = p.size * persp * (dark ? 2.55 : 2.25)
    ctx.globalAlpha = alpha
    ctx.drawImage(sprites[p.tint], sx - drawSz * 0.5, sy - drawSz * 0.5, drawSz, drawSz)
  }

  // 3. BlueYard-Style Local Spotlight Particle Cloud on Portal Hover
  if (spotlightMix > 0.02) {
    ctx.globalCompositeOperation = dark ? 'lighter' : 'source-over'
    const spotR = 112
    const spotGrad = ctx.createRadialGradient(lastSpotX, lastSpotY, 4, lastSpotX, lastSpotY, spotR)
    if (dark) {
      spotGrad.addColorStop(0, `${lastSpotColor}44`)
      spotGrad.addColorStop(0.45, `${lastSpotColor}1c`)
      spotGrad.addColorStop(1, 'rgba(4,7,15,0)')
    } else {
      spotGrad.addColorStop(0, `${lastSpotColor}22`)
      spotGrad.addColorStop(0.5, `${lastSpotColor}0d`)
      spotGrad.addColorStop(1, 'rgba(246,248,252,0)')
    }
    ctx.globalAlpha = spotlightMix
    ctx.fillStyle = spotGrad
    ctx.beginPath()
    ctx.arc(lastSpotX, lastSpotY, spotR, 0, Math.PI * 2)
    ctx.fill()

    // Orbiting fine spotlight particles flaring around hovered portal
    for (let i = 0; i < spotlightSparks.length; i++) {
      const sp = spotlightSparks[i]
      const a = sp.angle + elapsed * sp.speed
      const r = sp.radius * (0.78 + 0.22 * spotlightMix)
      const sx = lastSpotX + Math.cos(a) * r
      const sy = lastSpotY + Math.sin(a) * r * 0.74
      const tw = 0.65 + 0.35 * Math.sin(elapsed * 3.4 + sp.phase)
      const aFinal = sp.alpha * tw * spotlightMix * (dark ? 0.92 : 0.72)
      ctx.globalAlpha = aFinal
      ctx.fillStyle = i % 3 === 0 ? (dark ? '#ffffff' : lastSpotColor) : lastSpotColor
      ctx.beginPath()
      ctx.arc(sx, sy, sp.size, 0, Math.PI * 2)
      ctx.fill()
    }
  }

  ctx.restore()
}

function stepLoop(ts: number) {
  if (!lastTs) lastTs = ts
  const dt = Math.min((ts - lastTs) / 1000, 0.05)
  lastTs = ts
  if (isOrbitRunning.value) {
    elapsed += dt
  }
  drawFrame(dt)
  rafId = window.requestAnimationFrame(stepLoop)
}

function resizeCanvas() {
  const el = stageRef.value
  const canvas = canvasRef.value
  if (!el || !canvas) return
  const rect = el.getBoundingClientRect()
  stageW.value = Math.max(360, Math.floor(rect.width))
  stageH.value = Math.max(520, Math.floor(rect.height))
  dpr = Math.min(window.devicePixelRatio || 1, 2)
  canvas.width = Math.floor(stageW.value * dpr)
  canvas.height = Math.floor(stageH.value * dpr)
}

function onPointerMove(ev: PointerEvent) {
  const el = stageRef.value
  if (!el) return
  const rect = el.getBoundingClientRect()
  pointerNormX = ((ev.clientX - rect.left) / Math.max(rect.width, 1) - 0.5) * 2
  pointerNormY = ((ev.clientY - rect.top) / Math.max(rect.height, 1) - 0.5) * 2
  if (dragging) {
    const dx = ev.clientX - dragStartX
    const dy = ev.clientY - dragStartY
    targetCamYaw = dragInitYaw + dx * 0.0042
    targetCamPitch = Math.max(0.14, Math.min(1.22, dragInitPitch + dy * 0.0036))
  }
}

function onPointerDown(ev: PointerEvent) {
  if ((ev.target as HTMLElement)?.closest('button, a, input, select, .sector-panel, .inspector-drawer, .catalog-modal')) {
    return
  }
  dragging = true
  dragStartX = ev.clientX
  dragStartY = ev.clientY
  dragInitYaw = targetCamYaw
  dragInitPitch = targetCamPitch
}

function onPointerUp() {
  dragging = false
}

function onKeyDown(ev: KeyboardEvent) {
  if (ev.key === 'Escape') {
    if (showCatalogOverlay.value) {
      showCatalogOverlay.value = false
    } else if (inspectorOpen.value) {
      inspectorOpen.value = false
    } else if (activeSector.value === 'products' && selectedProductLine.value) {
      selectedProductLine.value = ''
    } else if (activeSector.value) {
      backToUniverse()
    }
  }
}

let resizeObserver: ResizeObserver | null = null

onMounted(() => {
  darkSprites = buildSprites(true)
  lightSprites = buildSprites(false)
  initParticles()
  resizeCanvas()
  if (stageRef.value && typeof ResizeObserver !== 'undefined') {
    resizeObserver = new ResizeObserver(() => resizeCanvas())
    resizeObserver.observe(stageRef.value)
  }
  window.addEventListener('resize', resizeCanvas)
  window.addEventListener('pointerup', onPointerUp)
  window.addEventListener('keydown', onKeyDown)
  rafId = window.requestAnimationFrame(stepLoop)
})

onUnmounted(() => {
  if (rafId !== null) window.cancelAnimationFrame(rafId)
  resizeObserver?.disconnect()
  window.removeEventListener('resize', resizeCanvas)
  window.removeEventListener('pointerup', onPointerUp)
  window.removeEventListener('keydown', onKeyDown)
})
</script>

<template>
  <div
    ref="stageRef"
    class="nebula-orbit"
    :class="{ 'is-dark': isDark, 'is-light': !isDark, 'is-sector': Boolean(activeSector) }"
    @pointermove="onPointerMove"
    @pointerdown="onPointerDown"
  >
    <!-- Live 3D Morphing Particle Galaxy Canvas -->
    <canvas ref="canvasRef" class="nebula-canvas" />

    <!-- Top-Left Return Button (only when inside a sector) -->
    <transition name="fade-slide">
      <div v-if="activeSector" class="top-left-nav">
        <button class="circle-back-btn" type="button" @click="backToUniverse" title="返回宇宙全景 (Esc)">
          <span class="circle-ring">
            <PhSquaresFour :size="15" />
          </span>
          <span class="back-label">返回全景</span>
        </button>

        <button
          v-if="activeSector === 'products' && selectedProductLine"
          class="sub-back-pill"
          type="button"
          @click="selectedProductLine = ''"
        >
          <PhArrowLeft :size="13" />
          <span>全部产品线</span>
        </button>
      </div>
    </transition>

    <!-- Minimal Top-Right Utility Controls -->
    <div class="top-right-controls">
      <button
        class="util-icon-btn"
        type="button"
        :title="isOrbitRunning ? '暂停粒子星云运动' : '恢复粒子星云运动'"
        @click="isOrbitRunning = !isOrbitRunning"
      >
        <PhPause v-if="isOrbitRunning" :size="14" weight="bold" />
        <PhPlay v-else :size="14" weight="fill" />
      </button>
      <button
        class="util-icon-btn"
        type="button"
        title="刷新实时星轨快照"
        @click="emit('refresh')"
      >
        <PhArrowsClockwise :size="14" :class="{ spinning: loading }" />
      </button>
    </div>

    <!-- ===========================================================
         VIEW 1: UNIVERSE OVERVIEW (BlueYard 5-Portal Symmetric Galaxy)
         =========================================================== -->
    <transition name="universe-fade">
      <div v-if="!activeSector" class="universe-layer">
        <!-- Whisper Core Brand Caption -->
        <div class="galaxy-core-caption" :class="{ dimmed: Boolean(hoveredPortal) }">
          <span class="core-brand">{{ snapshot?.center_label || 'Lagrangian' }}</span>
        </div>

        <!-- 5 Symmetric Domain Portals around the Spiral Nebula -->
        <button
          v-for="portal in PORTALS"
          :key="portal.id"
          type="button"
          class="portal-node"
          :class="{
            hovered: hoveredPortal === portal.id,
            hasAlert: portal.id === 'components' && degradedComponents.length > 0,
          }"
          :style="portalStyle(portal)"
          @mouseenter="hoveredPortal = portal.id"
          @mouseleave="hoveredPortal = hoveredPortal === portal.id ? null : hoveredPortal"
          @focus="hoveredPortal = portal.id"
          @blur="hoveredPortal = hoveredPortal === portal.id ? null : hoveredPortal"
          @click="enterSector(portal.id)"
        >
          <span class="portal-eyebrow">{{ portal.eyebrow }}</span>
          <span class="portal-title">{{ portal.title }}</span>
          <span class="portal-emblem">
            <PhKanban v-if="portal.id === 'tasks'" :size="16" weight="light" />
            <PhPlanet v-else-if="portal.id === 'products'" :size="16" weight="light" />
            <PhCpu v-else-if="portal.id === 'components'" :size="16" weight="light" />
            <PhGitBranch v-else-if="portal.id === 'repos'" :size="16" weight="light" />
            <PhTicket v-else :size="16" weight="light" />
            <span
              v-if="portal.id === 'components' && degradedComponents.length > 0"
              class="portal-alert-dot"
            />
          </span>
          <span class="portal-count">{{ portalCountText(portal.id) }}</span>
          <span class="portal-preview">{{ portalPreviewText(portal.id) }}</span>
        </button>

        <!-- Bottom-Left Whisper Hint -->
        <div class="universe-whisper">
          <span>悬停星区聚光预览 · 点击进入星区 · 拖拽微调星系视角</span>
        </div>
      </div>
    </transition>

    <!-- ===========================================================
         VIEW 2: SECTOR DIVE VIEW (Frameless Floating Content Wall)
         =========================================================== -->
    <transition name="sector-dive" mode="out-in">
      <div
        v-if="activeSector"
        :key="activeSector + ':' + selectedProductLine"
        class="sector-layer"
      >
        <div class="sector-panel">
          <!-- Centered Editorial Header -->
          <header class="sector-header">
            <span class="sector-eyebrow">{{ sectorHeadline.eyebrow }}</span>
            <h2 class="sector-title">{{ sectorHeadline.title }}</h2>
            <p class="sector-subtitle">{{ sectorHeadline.subtitle }}</p>

            <!-- Product-Line Filter Strip (inside tasks / issues / repos) -->
            <div
              v-if="(activeSector === 'tasks' || activeSector === 'issues' || activeSector === 'repos') && productLineSummaries.length > 1"
              class="pl-filter-row"
            >
              <button
                type="button"
                class="pl-chip"
                :class="{ active: selectedProductLine === '' }"
                @click="selectedProductLine = ''"
              >
                全部产品线
              </button>
              <button
                v-for="pl in productLineSummaries"
                :key="pl.name"
                type="button"
                class="pl-chip"
                :class="{ active: selectedProductLine === pl.name }"
                @click="selectedProductLine = selectedProductLine === pl.name ? '' : pl.name"
              >
                <span
                  class="pl-dot"
                  :style="{ background: isDark ? pl.accentDark : pl.accentLight }"
                />
                <span>{{ pl.name }}</span>
              </button>
            </div>
          </header>

          <!-- SECTOR: TASKS -->
          <div v-if="activeSector === 'tasks'" class="sector-body">
            <div v-if="filteredTasks.length === 0" class="sector-empty">
              当前筛选下暂无活跃任务
            </div>
            <div v-else class="frameless-grid cols-3">
              <button
                v-for="node in filteredTasks"
                :key="node.id"
                type="button"
                class="stellar-item"
                :class="{ selected: selectedNodeId === node.id && inspectorOpen }"
                @click="openNodeInspector(node)"
              >
                <div class="item-top">
                  <span class="status-dot" :class="statusTone(node)" />
                  <span class="item-title">{{ node.label }}</span>
                </div>
                <div class="item-meta">
                  <span class="meta-badge" :class="statusTone(node)">{{ statusLabel(node.status) }}</span>
                  <span v-if="node.meta?.product_line" class="meta-sep">·</span>
                  <span v-if="node.meta?.product_line" class="meta-pl">{{ node.meta.product_line }}</span>
                  <span
                    v-if="node.subtitle && node.subtitle.trim() !== statusLabel(node.status)"
                    class="meta-sub"
                  >· {{ node.subtitle }}</span>
                </div>
              </button>
            </div>
          </div>

          <!-- SECTOR: ISSUES -->
          <div v-else-if="activeSector === 'issues'" class="sector-body">
            <div v-if="filteredIssues.length === 0" class="sector-empty">
              当前无待跟进外部工单
            </div>
            <div v-else class="frameless-grid cols-2">
              <button
                v-for="node in filteredIssues"
                :key="node.id"
                type="button"
                class="stellar-item issue-item"
                :class="{ selected: selectedNodeId === node.id && inspectorOpen }"
                @click="openNodeInspector(node)"
              >
                <div class="item-top">
                  <span class="issue-key">{{ node.label }}</span>
                  <span class="meta-badge warning">{{ node.meta?.state || statusLabel(node.status) }}</span>
                </div>
                <div class="item-desc">{{ node.subtitle || '外部工单' }}</div>
                <div class="item-meta">
                  <span v-if="node.meta?.product_lines" class="meta-pl">{{ node.meta.product_lines }}</span>
                  <span v-if="node.meta?.task_title" class="meta-sub">已关联 · {{ node.meta.task_title }}</span>
                  <span v-else class="meta-sub">独立跟进中</span>
                </div>
              </button>
            </div>
          </div>

          <!-- SECTOR: REPOS -->
          <div v-else-if="activeSector === 'repos'" class="sector-body">
            <div v-if="filteredActiveRepos.length === 0" class="sector-empty">
              当前产品线暂无关联仓库
            </div>
            <div v-else class="frameless-grid cols-3">
              <button
                v-for="node in filteredActiveRepos"
                :key="node.id"
                type="button"
                class="stellar-item"
                :class="{ selected: selectedNodeId === node.id && inspectorOpen }"
                @click="openNodeInspector(node)"
              >
                <div class="item-top">
                  <span class="status-dot" :class="statusTone(node)" />
                  <span class="item-title mono">{{ node.label }}</span>
                </div>
                <div class="item-meta">
                  <span class="meta-branch">{{ node.meta?.default_branch || node.subtitle || 'main' }}</span>
                  <span v-if="node.meta?.product_lines" class="meta-sep">·</span>
                  <span v-if="node.meta?.product_lines" class="meta-pl">{{ node.meta.product_lines }}</span>
                </div>
              </button>
            </div>

            <!-- BlueYard-style "VIEW ALL" trigger for full 29-repo frosted modal -->
            <div v-if="repoNodes.length > filteredActiveRepos.length" class="catalog-trigger-wrap">
              <button type="button" class="catalog-trigger-btn" @click="showCatalogOverlay = true">
                <span>查看全部 {{ repoNodes.length }} 个代码仓库</span>
                <PhArrowUpRight :size="14" />
              </button>
            </div>
          </div>

          <!-- SECTOR: COMPONENTS -->
          <div v-else-if="activeSector === 'components'" class="sector-body">
            <div v-if="sortedComponents.length === 0" class="sector-empty">
              暂无已注册系统组件
            </div>
            <div v-else class="frameless-grid cols-3">
              <button
                v-for="node in sortedComponents"
                :key="node.id"
                type="button"
                class="stellar-item"
                :class="{
                  selected: selectedNodeId === node.id && inspectorOpen,
                  alertItem: node.status === 'degraded' || node.status === 'offline',
                }"
                @click="openNodeInspector(node)"
              >
                <div class="item-top">
                  <PhWarningCircle
                    v-if="node.status === 'degraded' || node.status === 'offline'"
                    :size="15"
                    weight="fill"
                    class="alert-icon"
                  />
                  <PhCheckCircle
                    v-else-if="node.status === 'online'"
                    :size="15"
                    weight="fill"
                    class="ok-icon"
                  />
                  <span v-else class="status-dot muted" />
                  <span class="item-title">{{ node.label }}</span>
                </div>
                <div class="item-meta">
                  <span
                    class="meta-badge"
                    :class="statusTone(node)"
                  >{{ statusLabel(node.status) }}</span>
                  <span v-if="node.subtitle" class="meta-sub">{{ node.subtitle }}</span>
                </div>
              </button>
            </div>
          </div>

          <!-- SECTOR: PRODUCT LINES (Level 1: All Product Lines / Level 2: Focused Product Panorama) -->
          <div v-else-if="activeSector === 'products'" class="sector-body">
            <!-- Level 1: All Product-Line Galaxy Cards -->
            <div v-if="!focusedProductSummary" class="frameless-grid cols-3">
              <button
                v-for="pl in productLineSummaries"
                :key="pl.name"
                type="button"
                class="stellar-item product-card"
                @click="focusProductLine(pl.name)"
              >
                <div class="item-top">
                  <span
                    class="pl-orb"
                    :style="{
                      background: isDark ? pl.accentDark : pl.accentLight,
                      boxShadow: isDark ? `0 0 12px ${pl.accentDark}88` : 'none',
                    }"
                  />
                  <span class="item-title">{{ pl.name }}</span>
                  <PhArrowRight :size="14" class="pl-arrow" />
                </div>
                <div class="product-counts">
                  <span><b>{{ pl.taskNodes.length }}</b> 任务</span>
                  <span class="meta-sep">·</span>
                  <span><b>{{ pl.issueNodes.length }}</b> 工单</span>
                  <span class="meta-sep">·</span>
                  <span><b>{{ pl.repoNodes.length }}</b> 仓库</span>
                </div>
                <div v-if="pl.taskNodes.length > 0" class="product-sample">
                  {{ pl.taskNodes.slice(0, 2).map((t) => t.label).join(' / ') }}
                </div>
              </button>
            </div>

            <!-- Level 2: Focused Product Line Unified Panorama (Tasks + Issues + Repos in one breath!) -->
            <div v-else class="product-panorama">
              <section class="pano-col">
                <h3 class="pano-col-title">活跃任务 ({{ focusedProductSummary.taskNodes.length }})</h3>
                <div v-if="focusedProductSummary.taskNodes.length === 0" class="pano-empty">暂无任务</div>
                <button
                  v-for="n in focusedProductSummary.taskNodes"
                  :key="n.id"
                  type="button"
                  class="stellar-item compact"
                  @click="openNodeInspector(n)"
                >
                  <div class="item-top">
                    <span class="status-dot" :class="statusTone(n)" />
                    <span class="item-title">{{ n.label }}</span>
                  </div>
                  <div class="item-meta">
                    <span class="meta-badge">{{ statusLabel(n.status) }}</span>
                  </div>
                </button>
              </section>

              <section class="pano-col">
                <h3 class="pano-col-title">外部工单 ({{ focusedProductSummary.issueNodes.length }})</h3>
                <div v-if="focusedProductSummary.issueNodes.length === 0" class="pano-empty">暂无关联工单</div>
                <button
                  v-for="n in focusedProductSummary.issueNodes"
                  :key="n.id"
                  type="button"
                  class="stellar-item compact"
                  @click="openNodeInspector(n)"
                >
                  <div class="item-top">
                    <span class="issue-key">{{ n.label }}</span>
                    <span class="meta-badge warning">{{ n.meta?.state || statusLabel(n.status) }}</span>
                  </div>
                  <div class="item-desc">{{ n.subtitle }}</div>
                </button>
              </section>

              <section class="pano-col">
                <h3 class="pano-col-title">关联仓库 ({{ focusedProductSummary.repoNodes.length }})</h3>
                <div v-if="focusedProductSummary.repoNodes.length === 0" class="pano-empty">暂无关联仓库</div>
                <button
                  v-for="n in focusedProductSummary.repoNodes"
                  :key="n.id"
                  type="button"
                  class="stellar-item compact"
                  @click="openNodeInspector(n)"
                >
                  <div class="item-top">
                    <span class="status-dot primary" />
                    <span class="item-title mono">{{ n.label }}</span>
                  </div>
                  <div class="item-meta">
                    <span class="meta-branch">{{ n.meta?.default_branch || n.subtitle || 'main' }}</span>
                  </div>
                </button>
              </section>
            </div>
          </div>
        </div>
      </div>
    </transition>

    <!-- ===========================================================
         BOTTOM-CENTER MINIMAL CIRCULAR SECTOR DOCK (BlueYard Signature)
         =========================================================== -->
    <transition name="fade-slide">
      <nav v-if="activeSector" class="bottom-sector-dock" aria-label="星区切换">
        <button
          v-for="portal in PORTALS"
          :key="portal.id"
          type="button"
          class="dock-circle"
          :class="{
            active: activeSector === portal.id,
            hasAlert: portal.id === 'components' && degradedComponents.length > 0,
          }"
          :title="`${portal.title}（${portalCountText(portal.id)}）`"
          @click="enterSector(portal.id)"
        >
          <PhKanban v-if="portal.id === 'tasks'" :size="16" />
          <PhPlanet v-else-if="portal.id === 'products'" :size="16" />
          <PhCpu v-else-if="portal.id === 'components'" :size="16" />
          <PhGitBranch v-else-if="portal.id === 'repos'" :size="16" />
          <PhTicket v-else :size="16" />
          <span class="dock-tip">{{ portal.title }}</span>
        </button>
      </nav>
    </transition>

    <!-- ===========================================================
         FROSTED FULL REPOSITORY CATALOG OVERLAY (BlueYard VIEW ALL)
         =========================================================== -->
    <transition name="fade-slide">
      <div
        v-if="showCatalogOverlay"
        class="catalog-backdrop"
        @click.self="showCatalogOverlay = false"
      >
        <div class="catalog-modal">
          <div class="catalog-head">
            <div>
              <span class="sector-eyebrow">ALL CODE REPOSITORIES</span>
              <h3>全部代码仓库（{{ catalogRepos.length }} / {{ repoNodes.length }}）</h3>
            </div>
            <div class="catalog-head-right">
              <div class="catalog-search">
                <PhMagnifyingGlass :size="14" />
                <input
                  v-model="catalogSearch"
                  type="text"
                  placeholder="搜索仓库名、分支或产品线…"
                />
              </div>
              <button class="util-icon-btn" type="button" @click="showCatalogOverlay = false">
                <PhX :size="15" />
              </button>
            </div>
          </div>

          <div class="catalog-grid">
            <button
              v-for="node in catalogRepos"
              :key="node.id"
              type="button"
              class="stellar-item compact"
              @click="showCatalogOverlay = false; openNodeInspector(node)"
            >
              <div class="item-top">
                <span class="status-dot" :class="statusTone(node)" />
                <span class="item-title mono">{{ node.label }}</span>
              </div>
              <div class="item-meta">
                <span class="meta-branch">{{ node.meta?.default_branch || node.subtitle || 'main' }}</span>
                <span v-if="linkedRepoIds.has(node.id)" class="meta-badge primary">活跃绑定</span>
              </div>
            </button>
          </div>
        </div>
      </div>
    </transition>

    <!-- ===========================================================
         ON-DEMAND SLIDE-OVER INSPECTOR DRAWER
         =========================================================== -->
    <transition name="drawer-slide">
      <aside v-if="inspectorOpen && selectedNode" class="inspector-drawer">
        <div class="drawer-head">
          <div>
            <span class="drawer-eyebrow">{{ nodeLayerCaption(selectedNode) }}</span>
            <h3 class="drawer-title">{{ selectedNode.label }}</h3>
          </div>
          <button class="util-icon-btn" type="button" @click="closeInspector">
            <PhX :size="15" />
          </button>
        </div>

        <div class="drawer-body">
          <div class="drawer-status-row">
            <span class="status-dot" :class="statusTone(selectedNode)" />
            <span class="drawer-status-text">{{ statusLabel(selectedNode.status) }}</span>
            <span v-if="selectedNode.subtitle" class="drawer-subtitle">{{ selectedNode.subtitle }}</span>
          </div>

          <!-- Primary Action Buttons -->
          <div class="drawer-actions">
            <button
              v-if="selectedDestination"
              type="button"
              class="drawer-primary-btn"
              @click="openNodeDestination(selectedNode)"
            >
              <span>{{ selectedDestination.primaryLabel }}</span>
              <PhArrowRight :size="14" />
            </button>
            <a
              v-if="selectedNode.meta?.web_url"
              :href="selectedNode.meta.web_url"
              target="_blank"
              rel="noopener noreferrer"
              class="drawer-secondary-btn"
            >
              <span>外部链接</span>
              <PhArrowUpRight :size="14" />
            </a>
            <button
              v-if="selectedDestination?.secondarySettingsSection"
              type="button"
              class="drawer-secondary-btn"
              @click="emit('navigate', 'settings', { section: selectedDestination.secondarySettingsSection })"
            >
              <span>组件配置</span>
            </button>
          </div>

          <!-- Task Product-Line Override Editor -->
          <div v-if="selectedNode.kind === 'task' && selectedNode.meta?.task_id" class="drawer-section">
            <div class="drawer-sec-title">所属产品线</div>
            <div class="drawer-form-row">
              <input
                v-model="taskProductLineDraft"
                type="text"
                list="orbit-pl-suggestions"
                placeholder="输入产品线（留空自动识别）"
                class="drawer-input"
              />
              <datalist id="orbit-pl-suggestions">
                <option v-for="pl in existingProductLineNames" :key="pl" :value="pl" />
              </datalist>
              <button
                type="button"
                class="drawer-small-btn"
                :disabled="savingTaskProductLine"
                @click="saveOrbitTaskProductLine(false)"
              >
                保存
              </button>
            </div>
            <div v-if="selectedNode.meta?.product_line_source === 'manual'" class="drawer-hint-row">
              <button
                type="button"
                class="drawer-link-btn"
                :disabled="savingTaskProductLine"
                @click="saveOrbitTaskProductLine(true)"
              >
                恢复自动识别
              </button>
            </div>
            <p v-if="taskProductLineHint" class="drawer-hint">{{ taskProductLineHint }}</p>
          </div>

          <!-- Repo Default Branch Editor -->
          <div v-if="selectedNode.kind === 'project'" class="drawer-section">
            <div class="drawer-sec-title">默认主分支</div>
            <div class="drawer-form-row">
              <select
                v-if="!projectBranchCustomMode"
                :value="projectMainBranchDraft"
                class="drawer-input"
                @change="onOrbitBranchSelectChange"
              >
                <option v-for="br in selectedProjectBranches" :key="br" :value="br">{{ br }}</option>
                <option value="__custom__">自定义分支名…</option>
              </select>
              <input
                v-else
                v-model="projectMainBranchDraft"
                type="text"
                placeholder="输入主分支名"
                class="drawer-input"
              />
              <button
                type="button"
                class="drawer-small-btn"
                :disabled="savingProjectBranch"
                @click="saveOrbitProjectMainBranch(false)"
              >
                保存
              </button>
            </div>
            <p v-if="projectBranchHint" class="drawer-hint">{{ projectBranchHint }}</p>
          </div>

          <!-- Related Nodes Cross-Jump -->
          <div v-if="selectedNodeRelated.length > 0" class="drawer-section">
            <div class="drawer-sec-title">关联节点（{{ selectedNodeRelated.length }}）</div>
            <div class="related-list">
              <button
                v-for="rel in selectedNodeRelated"
                :key="rel.id"
                type="button"
                class="related-chip"
                @click="openNodeInspector(rel)"
              >
                <span class="status-dot" :class="statusTone(rel)" />
                <span class="related-label">{{ rel.label }}</span>
                <span class="related-kind">{{ nodeLayerCaption(rel) }}</span>
              </button>
            </div>
          </div>

          <!-- Component Detail -->
          <div v-if="selectedNode.meta?.detail" class="drawer-section">
            <div class="drawer-sec-title">运行详情</div>
            <p class="drawer-detail-text">{{ selectedNode.meta.detail }}</p>
          </div>
        </div>
      </aside>
    </transition>
  </div>
</template>

<style scoped>
.nebula-orbit {
  position: relative;
  width: 100%;
  height: calc(100vh - 56px);
  min-height: 580px;
  overflow: hidden;
  user-select: none;
  font-family: inherit;
}

/* Theme Tokens (Strictly synchronized with global Light / Dark theme) */
.nebula-orbit.is-dark {
  --orb-fg: #f1f5f9;
  --orb-fg-soft: #94a3b8;
  --orb-fg-muted: #64748b;
  --orb-surface: rgba(10, 16, 30, 0.56);
  --orb-surface-strong: rgba(8, 13, 25, 0.86);
  --orb-surface-hover: rgba(30, 41, 59, 0.52);
  --orb-border: rgba(148, 163, 184, 0.16);
  --orb-border-strong: rgba(148, 163, 184, 0.34);
  --orb-accent: #60a5fa;
  --orb-danger: #fb7185;
  --orb-warning: #fbbf24;
  --orb-success: #34d399;
}

.nebula-orbit.is-light {
  --orb-fg: #0f172a;
  --orb-fg-soft: #475569;
  --orb-fg-muted: #64748b;
  --orb-surface: rgba(255, 255, 255, 0.68);
  --orb-surface-strong: rgba(255, 255, 255, 0.94);
  --orb-surface-hover: rgba(255, 255, 255, 0.92);
  --orb-border: rgba(15, 23, 42, 0.1);
  --orb-border-strong: rgba(37, 99, 235, 0.36);
  --orb-accent: #2563eb;
  --orb-danger: #e11d48;
  --orb-warning: #d97706;
  --orb-success: #059669;
}

.nebula-canvas {
  position: absolute;
  inset: 0;
  width: 100%;
  height: 100%;
  display: block;
}

/* Top-Left Back Navigation */
.top-left-nav {
  position: absolute;
  top: 22px;
  left: 28px;
  z-index: 25;
  display: flex;
  align-items: center;
  gap: 12px;
}

.circle-back-btn {
  display: inline-flex;
  align-items: center;
  gap: 10px;
  background: transparent;
  border: none;
  color: var(--orb-fg);
  cursor: pointer;
  padding: 0;
  font-size: 12px;
  letter-spacing: 0.08em;
  transition: opacity 0.2s ease;
}

.circle-back-btn .circle-ring {
  width: 34px;
  height: 34px;
  border-radius: 999px;
  border: 1px solid var(--orb-border-strong);
  background: var(--orb-surface);
  backdrop-filter: blur(10px);
  display: inline-flex;
  align-items: center;
  justify-content: center;
  transition: transform 0.2s ease, border-color 0.2s ease;
}

.circle-back-btn:hover .circle-ring {
  transform: scale(1.06);
  border-color: var(--orb-accent);
}

.back-label {
  color: var(--orb-fg-soft);
  font-weight: 500;
}

.sub-back-pill {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 6px 12px;
  border-radius: 999px;
  border: 1px solid var(--orb-border);
  background: var(--orb-surface);
  backdrop-filter: blur(10px);
  color: var(--orb-fg-soft);
  font-size: 12px;
  cursor: pointer;
  transition: border-color 0.2s, color 0.2s;
}

.sub-back-pill:hover {
  border-color: var(--orb-accent);
  color: var(--orb-fg);
}

/* Top-Right Minimal Controls */
.top-right-controls {
  position: absolute;
  top: 22px;
  right: 28px;
  z-index: 25;
  display: flex;
  align-items: center;
  gap: 8px;
}

.util-icon-btn {
  width: 32px;
  height: 32px;
  padding: 0;
  border-radius: 999px;
  border: 1px solid var(--orb-border);
  background: var(--orb-surface);
  backdrop-filter: blur(10px);
  color: var(--orb-fg-soft);
  display: inline-flex;
  align-items: center;
  justify-content: center;
  cursor: pointer;
  transition: border-color 0.2s, color 0.2s, transform 0.2s;
}

.util-icon-btn :deep(svg),
.dock-circle :deep(svg) {
  flex-shrink: 0;
}

.util-icon-btn:hover {
  border-color: var(--orb-border-strong);
  color: var(--orb-fg);
}

.spinning {
  animation: spin 1s linear infinite;
}

@keyframes spin {
  to {
    transform: rotate(360deg);
  }
}

/* =========================================================
   VIEW 1: UNIVERSE OVERVIEW (BlueYard 5-Portal Layout)
   ========================================================= */
.universe-layer {
  position: absolute;
  inset: 0;
  z-index: 12;
  pointer-events: none;
}

.galaxy-core-caption {
  position: absolute;
  left: 50%;
  top: 51%;
  transform: translate(-50%, -50%);
  text-align: center;
  transition: opacity 0.35s ease;
}

.galaxy-core-caption.dimmed {
  opacity: 0.2;
}

.core-brand {
  font-size: 12px;
  font-weight: 600;
  letter-spacing: 0.28em;
  text-transform: uppercase;
  color: var(--orb-fg);
  opacity: 0.78;
}

.portal-node {
  position: absolute;
  transform: translate(-50%, -50%);
  pointer-events: auto;
  background: transparent;
  border: none;
  cursor: pointer;
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 5px;
  padding: 12px 16px;
  color: var(--orb-fg);
  transition: opacity 0.32s ease, transform 0.32s ease;
  text-align: center;
  min-width: 150px;
}

.portal-node:hover,
.portal-node.hovered {
  transform: translate(-50%, -50%) scale(1.04);
}

.portal-eyebrow {
  font-size: 10px;
  letter-spacing: 0.2em;
  font-weight: 500;
  color: var(--orb-fg-muted);
  text-transform: uppercase;
}

.portal-title {
  font-size: 15px;
  font-weight: 600;
  letter-spacing: 0.04em;
  color: var(--orb-fg);
}

.portal-emblem {
  position: relative;
  margin-top: 3px;
  width: 38px;
  height: 38px;
  border-radius: 999px;
  border: 1px solid var(--orb-border-strong);
  background: var(--orb-surface);
  backdrop-filter: blur(10px);
  display: inline-flex;
  align-items: center;
  justify-content: center;
  color: var(--orb-fg);
  transition: border-color 0.25s ease, box-shadow 0.25s ease, color 0.25s ease;
}

.portal-node.hovered .portal-emblem,
.portal-node:hover .portal-emblem {
  border-color: var(--portal-accent);
  color: var(--portal-accent);
  box-shadow: 0 0 22px color-mix(in srgb, var(--portal-accent) 32%, transparent);
}

.portal-alert-dot {
  position: absolute;
  top: 2px;
  right: 2px;
  width: 7px;
  height: 7px;
  border-radius: 999px;
  background: var(--orb-danger);
  box-shadow: 0 0 8px var(--orb-danger);
}

.portal-count {
  font-size: 12px;
  font-weight: 500;
  color: var(--orb-fg-soft);
}

.portal-node.hasAlert .portal-count {
  color: var(--orb-danger);
}

.portal-preview {
  max-width: 220px;
  font-size: 11.5px;
  color: var(--orb-fg-soft);
  opacity: 0;
  transform: translateY(4px);
  transition: opacity 0.25s ease, transform 0.25s ease;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.portal-node.hovered .portal-preview,
.portal-node:hover .portal-preview {
  opacity: 0.92;
  transform: translateY(0);
}

.universe-whisper {
  position: absolute;
  left: 28px;
  bottom: 22px;
  font-size: 11.5px;
  letter-spacing: 0.04em;
  color: var(--orb-fg-muted);
  opacity: 0.8;
}

/* =========================================================
   VIEW 2: SECTOR DIVE VIEW (Frameless Floating Content)
   ========================================================= */
.sector-layer {
  position: absolute;
  inset: 0;
  z-index: 15;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  padding: 68px 32px 92px;
  pointer-events: none;
}

.sector-panel {
  pointer-events: auto;
  width: 100%;
  max-width: 1020px;
  max-height: 100%;
  display: flex;
  flex-direction: column;
  align-items: center;
}

.sector-header {
  text-align: center;
  margin-bottom: 28px;
  max-width: 760px;
}

.sector-eyebrow {
  display: inline-block;
  font-size: 11px;
  letter-spacing: 0.22em;
  text-transform: uppercase;
  color: var(--orb-accent);
  font-weight: 600;
  margin-bottom: 8px;
}

.sector-title {
  margin: 0;
  font-size: clamp(20px, 2.4vw, 28px);
  font-weight: 500;
  letter-spacing: 0.02em;
  color: var(--orb-fg);
  line-height: 1.3;
}

.sector-subtitle {
  margin: 8px 0 0;
  font-size: 13px;
  color: var(--orb-fg-soft);
}

.pl-filter-row {
  margin-top: 16px;
  display: flex;
  flex-wrap: wrap;
  justify-content: center;
  gap: 8px;
}

.pl-chip {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 5px 12px;
  border-radius: 999px;
  border: 1px solid var(--orb-border);
  background: var(--orb-surface);
  backdrop-filter: blur(10px);
  color: var(--orb-fg-soft);
  font-size: 12px;
  cursor: pointer;
  transition: border-color 0.18s, color 0.18s, background 0.18s;
}

.pl-chip:hover {
  border-color: var(--orb-border-strong);
  color: var(--orb-fg);
}

.pl-chip.active {
  border-color: var(--orb-accent);
  color: var(--orb-fg);
  background: color-mix(in srgb, var(--orb-accent) 14%, var(--orb-surface));
}

.pl-dot {
  width: 7px;
  height: 7px;
  border-radius: 999px;
}

.sector-body {
  width: 100%;
  overflow-y: auto;
  padding: 4px 6px 12px;
  max-height: calc(100vh - 300px);
  scrollbar-width: thin;
}

.sector-empty {
  text-align: center;
  padding: 40px 0;
  font-size: 13px;
  color: var(--orb-fg-muted);
}

/* Frameless High-Breathability Item Grid (BlueYard Portfolio Wall Aesthetic) */
.frameless-grid {
  display: grid;
  gap: 14px 20px;
}

.frameless-grid.cols-3 {
  grid-template-columns: repeat(3, minmax(0, 1fr));
}

.frameless-grid.cols-2 {
  grid-template-columns: repeat(2, minmax(0, 1fr));
  max-width: 820px;
  margin: 0 auto;
}

@media (max-width: 960px) {
  .frameless-grid.cols-3 {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}

@media (max-width: 640px) {
  .frameless-grid.cols-3,
  .frameless-grid.cols-2 {
    grid-template-columns: 1fr;
  }
}

.stellar-item {
  width: 100%;
  text-align: left;
  background: var(--orb-surface);
  backdrop-filter: blur(12px);
  border: 1px solid var(--orb-border);
  border-radius: 12px;
  padding: 13px 16px;
  cursor: pointer;
  color: var(--orb-fg);
  display: flex;
  flex-direction: column;
  align-items: stretch;
  justify-content: flex-start;
  gap: 6px;
  transition: transform 0.18s ease, border-color 0.18s ease, background 0.18s ease;
}

.stellar-item.compact {
  padding: 10px 13px;
  gap: 4px;
}

.stellar-item:hover {
  transform: translateY(-2px);
  border-color: var(--orb-border-strong);
  background: var(--orb-surface-hover);
}

.stellar-item.selected {
  border-color: var(--orb-accent);
  box-shadow: 0 0 0 1px color-mix(in srgb, var(--orb-accent) 40%, transparent);
}

.stellar-item.alertItem {
  border-color: color-mix(in srgb, var(--orb-danger) 48%, transparent);
}

.item-top {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
}

.item-title {
  font-size: 13.5px;
  font-weight: 500;
  color: var(--orb-fg);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  flex: 1;
}

.item-title.mono {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 13px;
}

.item-desc {
  font-size: 12.5px;
  color: var(--orb-fg-soft);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.item-meta {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 11.5px;
  color: var(--orb-fg-muted);
  min-width: 0;
  overflow: hidden;
}

.meta-badge {
  color: var(--orb-fg-soft);
  font-weight: 500;
  flex-shrink: 0;
}

.meta-badge.danger {
  color: var(--orb-danger);
}

.meta-badge.warning {
  color: var(--orb-warning);
}

.meta-badge.success {
  color: var(--orb-success);
}

.meta-badge.primary {
  color: var(--orb-accent);
}

.meta-sep {
  opacity: 0.45;
}

.meta-pl {
  color: var(--orb-fg-soft);
  flex-shrink: 0;
}

.meta-branch {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  color: var(--orb-fg-soft);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.meta-sub {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.issue-key {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 13px;
  font-weight: 600;
  color: var(--orb-warning);
}

.status-dot {
  width: 7px;
  height: 7px;
  border-radius: 999px;
  flex-shrink: 0;
  background: var(--orb-fg-muted);
}

.status-dot.success {
  background: var(--orb-success);
}

.status-dot.warning {
  background: var(--orb-warning);
}

.status-dot.danger {
  background: var(--orb-danger);
}

.status-dot.primary {
  background: var(--orb-accent);
}

.alert-icon {
  color: var(--orb-danger);
  flex-shrink: 0;
}

.ok-icon {
  color: var(--orb-success);
  flex-shrink: 0;
}

/* Product Line Cards & Focused Panorama */
.pl-orb {
  width: 10px;
  height: 10px;
  border-radius: 999px;
  flex-shrink: 0;
}

.pl-arrow {
  color: var(--orb-fg-muted);
  transition: transform 0.18s ease, color 0.18s ease;
}

.product-card:hover .pl-arrow {
  transform: translateX(3px);
  color: var(--orb-fg);
}

.product-counts {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 12px;
  color: var(--orb-fg-soft);
}

.product-counts b {
  color: var(--orb-fg);
  font-weight: 600;
}

.product-sample {
  font-size: 11.5px;
  color: var(--orb-fg-muted);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.product-panorama {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 18px;
}

@media (max-width: 860px) {
  .product-panorama {
    grid-template-columns: 1fr;
  }
}

.pano-col {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.pano-col-title {
  margin: 0 0 2px;
  font-size: 12px;
  font-weight: 600;
  letter-spacing: 0.08em;
  color: var(--orb-fg-soft);
}

.pano-empty {
  padding: 18px 12px;
  border-radius: 10px;
  border: 1px dashed var(--orb-border);
  text-align: center;
  font-size: 12px;
  color: var(--orb-fg-muted);
}

/* View All Repos Trigger */
.catalog-trigger-wrap {
  display: flex;
  justify-content: center;
  margin-top: 22px;
}

.catalog-trigger-btn {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  padding: 8px 18px;
  border-radius: 999px;
  border: 1px solid var(--orb-border-strong);
  background: var(--orb-surface);
  backdrop-filter: blur(10px);
  color: var(--orb-fg);
  font-size: 12.5px;
  font-weight: 500;
  cursor: pointer;
  transition: border-color 0.2s, transform 0.2s;
}

.catalog-trigger-btn:hover {
  border-color: var(--orb-accent);
  transform: translateY(-1px);
}

/* =========================================================
   BOTTOM-CENTER MINIMAL CIRCULAR SECTOR DOCK
   ========================================================= */
.bottom-sector-dock {
  position: absolute;
  left: 50%;
  bottom: 24px;
  transform: translateX(-50%);
  z-index: 25;
  display: inline-flex;
  align-items: center;
  gap: 12px;
  padding: 6px 14px;
  border-radius: 999px;
  border: 1px solid var(--orb-border);
  background: var(--orb-surface);
  backdrop-filter: blur(14px);
}

.dock-circle {
  position: relative;
  width: 36px;
  height: 36px;
  padding: 0;
  border-radius: 999px;
  border: 1px solid transparent;
  background: transparent;
  color: var(--orb-fg-soft);
  display: inline-flex;
  align-items: center;
  justify-content: center;
  cursor: pointer;
  transition: color 0.2s, border-color 0.2s, background 0.2s, transform 0.2s;
}

.dock-circle:hover {
  color: var(--orb-fg);
  transform: translateY(-1px);
}

.dock-circle.active {
  color: var(--orb-accent);
  border-color: var(--orb-accent);
  background: color-mix(in srgb, var(--orb-accent) 14%, transparent);
}

.dock-circle.hasAlert::after {
  content: '';
  position: absolute;
  top: 4px;
  right: 4px;
  width: 6px;
  height: 6px;
  border-radius: 999px;
  background: var(--orb-danger);
}

.dock-tip {
  position: absolute;
  bottom: calc(100% + 10px);
  left: 50%;
  transform: translateX(-50%) translateY(4px);
  white-space: nowrap;
  padding: 3px 8px;
  border-radius: 6px;
  font-size: 11px;
  background: var(--orb-surface-strong);
  border: 1px solid var(--orb-border);
  color: var(--orb-fg);
  opacity: 0;
  pointer-events: none;
  transition: opacity 0.18s, transform 0.18s;
}

.dock-circle:hover .dock-tip {
  opacity: 1;
  transform: translateX(-50%) translateY(0);
}

/* =========================================================
   FULL REPOSITORY CATALOG OVERLAY MODAL
   ========================================================= */
.catalog-backdrop {
  position: absolute;
  inset: 0;
  z-index: 40;
  background: rgba(4, 7, 15, 0.56);
  backdrop-filter: blur(10px);
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 32px;
}

.catalog-modal {
  width: 100%;
  max-width: 960px;
  max-height: 82%;
  background: var(--orb-surface-strong);
  border: 1px solid var(--orb-border-strong);
  border-radius: 16px;
  padding: 22px 24px;
  display: flex;
  flex-direction: column;
  gap: 18px;
  box-shadow: 0 24px 64px rgba(0, 0, 0, 0.35);
}

.catalog-head {
  display: flex;
  align-items: flex-end;
  justify-content: space-between;
  gap: 16px;
  flex-wrap: wrap;
}

.catalog-head h3 {
  margin: 2px 0 0;
  font-size: 17px;
  font-weight: 600;
  color: var(--orb-fg);
}

.catalog-head-right {
  display: flex;
  align-items: center;
  gap: 10px;
}

.catalog-search {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  padding: 6px 12px;
  border-radius: 999px;
  border: 1px solid var(--orb-border-strong);
  background: var(--orb-surface);
  color: var(--orb-fg-soft);
}

.catalog-search input {
  border: none;
  outline: none;
  background: transparent;
  color: var(--orb-fg);
  font-size: 12.5px;
  width: 200px;
}

.catalog-grid {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 10px 14px;
  overflow-y: auto;
  padding-right: 4px;
}

@media (max-width: 780px) {
  .catalog-grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}

/* =========================================================
   SLIDE-OVER INSPECTOR DRAWER
   ========================================================= */
.inspector-drawer {
  position: absolute;
  top: 16px;
  right: 16px;
  bottom: 16px;
  width: 348px;
  max-width: calc(100% - 32px);
  z-index: 35;
  background: var(--orb-surface-strong);
  backdrop-filter: blur(18px);
  border: 1px solid var(--orb-border-strong);
  border-radius: 14px;
  display: flex;
  flex-direction: column;
  box-shadow: 0 20px 50px rgba(0, 0, 0, 0.25);
}

.drawer-head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 12px;
  padding: 18px 18px 14px;
  border-bottom: 1px solid var(--orb-border);
}

.drawer-eyebrow {
  font-size: 11px;
  letter-spacing: 0.14em;
  color: var(--orb-accent);
  font-weight: 600;
}

.drawer-title {
  margin: 4px 0 0;
  font-size: 15px;
  font-weight: 600;
  color: var(--orb-fg);
  line-height: 1.35;
  word-break: break-word;
}

.drawer-body {
  flex: 1;
  overflow-y: auto;
  padding: 16px 18px 20px;
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.drawer-status-row {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 12.5px;
}

.drawer-status-text {
  font-weight: 600;
  color: var(--orb-fg);
}

.drawer-subtitle {
  color: var(--orb-fg-soft);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.drawer-actions {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

.drawer-primary-btn {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 7px 14px;
  border-radius: 8px;
  border: none;
  background: var(--orb-accent);
  color: #ffffff;
  font-size: 12.5px;
  font-weight: 500;
  cursor: pointer;
}

.drawer-secondary-btn {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  padding: 7px 12px;
  border-radius: 8px;
  border: 1px solid var(--orb-border-strong);
  background: transparent;
  color: var(--orb-fg);
  font-size: 12px;
  text-decoration: none;
  cursor: pointer;
}

.drawer-section {
  display: flex;
  flex-direction: column;
  gap: 8px;
  padding-top: 12px;
  border-top: 1px solid var(--orb-border);
}

.drawer-sec-title {
  font-size: 11.5px;
  font-weight: 600;
  color: var(--orb-fg-soft);
}

.drawer-form-row {
  display: flex;
  gap: 8px;
}

.drawer-input {
  flex: 1;
  min-width: 0;
  padding: 6px 10px;
  border-radius: 8px;
  border: 1px solid var(--orb-border-strong);
  background: var(--orb-surface);
  color: var(--orb-fg);
  font-size: 12.5px;
}

.drawer-small-btn {
  padding: 6px 12px;
  border-radius: 8px;
  border: 1px solid var(--orb-border-strong);
  background: var(--orb-surface);
  color: var(--orb-fg);
  font-size: 12px;
  cursor: pointer;
}

.drawer-hint-row {
  display: flex;
  justify-content: flex-end;
}

.drawer-link-btn {
  border: none;
  background: transparent;
  color: var(--orb-accent);
  font-size: 11.5px;
  cursor: pointer;
  padding: 0;
}

.drawer-hint {
  margin: 0;
  font-size: 11.5px;
  color: var(--orb-fg-soft);
}

.related-list {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.related-chip {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 8px 10px;
  border-radius: 8px;
  border: 1px solid var(--orb-border);
  background: var(--orb-surface);
  color: var(--orb-fg);
  font-size: 12px;
  cursor: pointer;
  text-align: left;
}

.related-chip:hover {
  border-color: var(--orb-border-strong);
}

.related-label {
  flex: 1;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.related-kind {
  font-size: 11px;
  color: var(--orb-fg-muted);
}

.drawer-detail-text {
  margin: 0;
  font-size: 12px;
  line-height: 1.55;
  color: var(--orb-fg-soft);
  word-break: break-word;
}

/* Transitions */
.universe-fade-enter-active,
.universe-fade-leave-active {
  transition: opacity 0.35s ease, transform 0.35s ease;
}

.universe-fade-enter-from,
.universe-fade-leave-to {
  opacity: 0;
  transform: scale(0.96);
}

.sector-dive-enter-active,
.sector-dive-leave-active {
  transition: opacity 0.28s ease, transform 0.28s ease;
}

.sector-dive-enter-from {
  opacity: 0;
  transform: translateY(10px) scale(0.985);
}

.sector-dive-leave-to {
  opacity: 0;
  transform: translateY(-8px) scale(0.985);
}

.fade-slide-enter-active,
.fade-slide-leave-active {
  transition: opacity 0.22s ease;
}

.fade-slide-enter-from,
.fade-slide-leave-to {
  opacity: 0;
}

.drawer-slide-enter-active,
.drawer-slide-leave-active {
  transition: transform 0.24s ease, opacity 0.24s ease;
}

.drawer-slide-enter-from,
.drawer-slide-leave-to {
  transform: translateX(24px);
  opacity: 0;
}
</style>
