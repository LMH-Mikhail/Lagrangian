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
  hasRing: boolean
}

const PORTALS: PortalSpec[] = [
  {
    id: 'tasks',
    eyebrow: 'ACTIVE TASKS',
    title: '活跃任务',
    angleDeg: -90,
    accentDark: '#34d399',
    accentLight: '#059669',
    hasRing: true,
  },
  {
    id: 'products',
    eyebrow: 'PRODUCT LINES',
    title: '业务产品线',
    angleDeg: -18,
    accentDark: '#a78bfa',
    accentLight: '#7c3aed',
    hasRing: true,
  },
  {
    id: 'components',
    eyebrow: 'SYSTEM COMPONENTS',
    title: '系统组件',
    angleDeg: 54,
    accentDark: '#38bdf8',
    accentLight: '#0284c7',
    hasRing: false,
  },
  {
    id: 'repos',
    eyebrow: 'CODE REPOSITORIES',
    title: '代码仓库',
    angleDeg: 126,
    accentDark: '#60a5fa',
    accentLight: '#2563eb',
    hasRing: true,
  },
  {
    id: 'issues',
    eyebrow: 'EXTERNAL ISSUES',
    title: '外部工单',
    angleDeg: 198,
    accentDark: '#fbbf24',
    accentLight: '#d97706',
    hasRing: false,
  },
]

const PRODUCT_PALETTE_LIGHT = ['#2563eb', '#7c3aed', '#0d9488', '#d97706', '#e11d48', '#0284c7', '#4f46e5', '#059669']
const PRODUCT_PALETTE_DARK = ['#60a5fa', '#a78bfa', '#2dd4bf', '#fbbf24', '#f472b6', '#38bdf8', '#818cf8', '#34d399']

// --- State ---
const activeSector = ref<SectorId | null>(null)
const hoveredPortal = ref<SectorId | null>(null)
const hoveredEntryId = ref<string>('') // synced between top planet satellites and bottom frameless grid
const selectedProductLine = ref<string>('')
const showCatalogOverlay = ref(false)
const catalogSearch = ref('')
const isOrbitRunning = ref(true)

// Slide-over Inspector Drawer state
const selectedNodeId = ref<string>('')
const inspectorOpen = ref(false)
const projectMainBranchDraft = ref('')
const projectBranchCustomMode = ref(false)
const savingProjectBranch = ref(false)
const projectBranchHint = ref('')
const taskProductLineDraft = ref('')
const savingTaskProductLine = ref(false)
const taskProductLineHint = ref('')

// Canvas refs & dimensions
const stageRef = ref<HTMLElement | null>(null)
const canvasRef = ref<HTMLCanvasElement | null>(null)
const stageW = ref(1280)
const stageH = ref(760)

// --- Data Extraction ---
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

// Unified satellite items orbiting the top 3D planet in Option A (synced 1:1 with bottom frameless items!)
interface SatelliteEntry {
  id: string
  label: string
  meta: string
  colorDark: string
  colorLight: string
  node?: OrbitNode
  productName?: string
}

const activeSatellites = computed<SatelliteEntry[]>(() => {
  const s = activeSector.value
  if (!s) return []
  if (s === 'tasks') {
    return filteredTasks.value.map((n) => {
      const tone = statusTone(n)
      const [cd, cl] = toneHex(tone)
      return {
        id: n.id,
        label: n.label,
        meta: `${statusLabel(n.status)}${n.meta?.product_line ? ` · ${n.meta.product_line}` : ''}`,
        colorDark: cd,
        colorLight: cl,
        node: n,
      }
    })
  }
  if (s === 'issues') {
    return filteredIssues.value.map((n) => ({
      id: n.id,
      label: n.label,
      meta: `${n.meta?.state || statusLabel(n.status)}${n.subtitle ? ` · ${n.subtitle}` : ''}`,
      colorDark: '#fbbf24',
      colorLight: '#d97706',
      node: n,
    }))
  }
  if (s === 'repos') {
    return filteredActiveRepos.value.map((n) => ({
      id: n.id,
      label: n.label,
      meta: n.meta?.default_branch || n.subtitle || 'main',
      colorDark: n.status === 'dirty' ? '#fbbf24' : '#60a5fa',
      colorLight: n.status === 'dirty' ? '#d97706' : '#2563eb',
      node: n,
    }))
  }
  if (s === 'components') {
    return sortedComponents.value.map((n) => {
      const tone = statusTone(n)
      const [cd, cl] = toneHex(tone)
      return {
        id: n.id,
        label: n.label,
        meta: statusLabel(n.status),
        colorDark: cd,
        colorLight: cl,
        node: n,
      }
    })
  }
  if (s === 'products') {
    if (focusedProductSummary.value) {
      const fp = focusedProductSummary.value
      const out: SatelliteEntry[] = []
      for (const n of fp.taskNodes) {
        const [cd, cl] = toneHex(statusTone(n))
        out.push({ id: n.id, label: n.label, meta: `任务 · ${statusLabel(n.status)}`, colorDark: cd, colorLight: cl, node: n })
      }
      for (const n of fp.issueNodes) {
        out.push({ id: n.id, label: n.label, meta: `工单 · ${n.meta?.state || statusLabel(n.status)}`, colorDark: '#fbbf24', colorLight: '#d97706', node: n })
      }
      for (const n of fp.repoNodes) {
        out.push({ id: n.id, label: n.label, meta: `仓库 · ${n.meta?.default_branch || n.subtitle || 'main'}`, colorDark: '#818cf8', colorLight: '#4f46e5', node: n })
      }
      return out
    }
    return productLineSummaries.value.map((pl) => ({
      id: `pl:${pl.name}`,
      label: pl.name,
      meta: `${pl.taskNodes.length} 任务 · ${pl.issueNodes.length} 工单 · ${pl.repoNodes.length} 仓库`,
      colorDark: pl.accentDark,
      colorLight: pl.accentLight,
      productName: pl.name,
    }))
  }
  return []
})

function toneHex(tone: string): [string, string] {
  if (tone === 'danger') return ['#fb7185', '#e11d48']
  if (tone === 'warning') return ['#fbbf24', '#d97706']
  if (tone === 'success') return ['#34d399', '#059669']
  if (tone === 'primary') return ['#60a5fa', '#2563eb']
  return ['#94a3b8', '#64748b']
}

function portalCountText(id: SectorId): string {
  switch (id) {
    case 'tasks':
      return `${taskNodes.value.length} 项`
    case 'products':
      return `${productLineSummaries.value.length} 条星域`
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
      return blocked > 0 ? `${inProg} 项推进中 · ${blocked} 项阻塞` : `${inProg} 项推进中 · 点击飞入任务星系`
    }
    case 'products':
      return productLineSummaries.value.slice(0, 5).map((p) => p.name).join(' · ') || '暂无产品线'
    case 'components':
      return degradedComponents.value.length > 0
        ? `需关注：${degradedComponents.value.map((c) => c.label).slice(0, 2).join('、')}`
        : `全部组件运行健康`
    case 'repos':
      return `${activeRepoNodes.value.length} 个活跃绑定 · 支持全量检索`
    case 'issues':
      return issueNodes.value.slice(0, 4).map((n) => n.label).join(' · ') || '暂无待跟进外部工单'
  }
}

const sectorHeadline = computed<{ eyebrow: string; title: string }>(() => {
  const s = activeSector.value
  if (s === 'tasks') {
    const inProg = filteredTasks.value.filter((n) => n.status === 'in_progress').length
    const review = filteredTasks.value.filter((n) => n.status === 'in_review' || n.status === 'review').length
    const blocked = filteredTasks.value.filter((n) => n.status === 'blocked').length
    const parts = [`${filteredTasks.value.length} 项活跃任务`]
    if (inProg > 0) parts.push(`${inProg} 项进行中`)
    if (review > 0) parts.push(`${review} 项待验收`)
    if (blocked > 0) parts.push(`${blocked} 项阻塞`)
    return { eyebrow: 'ACTIVE TASKS', title: parts.join(' · ') }
  }
  if (s === 'issues') {
    const active = filteredIssues.value.filter((n) => n.meta?.state_category === 'in_progress' || linkedIssueIds.value.has(n.id)).length
    return { eyebrow: 'EXTERNAL ISSUES', title: `${filteredIssues.value.length} 项外部工单 · ${active} 项活跃跟进` }
  }
  if (s === 'repos') {
    return { eyebrow: 'CODE REPOSITORIES', title: `${activeRepoNodes.value.length} 个活跃关联仓库 · 共索引 ${repoNodes.value.length} 个` }
  }
  if (s === 'components') {
    const deg = degradedComponents.value.length
    return {
      eyebrow: 'SYSTEM COMPONENTS',
      title: deg > 0 ? `${componentNodes.value.length} 项系统组件 · ${deg} 项异常待关注` : `${componentNodes.value.length} 项系统组件 · 全部健康`,
    }
  }
  if (s === 'products') {
    if (focusedProductSummary.value) {
      const fp = focusedProductSummary.value
      return {
        eyebrow: `PRODUCT LINE · ${fp.name}`,
        title: `${fp.name} 业务星域 · ${fp.taskNodes.length} 任务 · ${fp.issueNodes.length} 工单 · ${fp.repoNodes.length} 仓库`,
      }
    }
    return { eyebrow: 'PRODUCT LINES', title: `${productLineSummaries.value.length} 条业务产品线星域` }
  }
  return { eyebrow: 'LAGRANGIAN', title: '星轨总览' }
})

// --- Navigation & Inspector Actions ---
function enterSector(id: SectorId) {
  activeSector.value = id
  hoveredPortal.value = null
  hoveredEntryId.value = ''
  selectedProductLine.value = ''
  showCatalogOverlay.value = false
  catalogSearch.value = ''
}

function backToUniverse() {
  activeSector.value = null
  hoveredPortal.value = null
  hoveredEntryId.value = ''
  selectedProductLine.value = ''
  showCatalogOverlay.value = false
  inspectorOpen.value = false
  selectedNodeId.value = ''
}

function focusProductLine(name: string) {
  activeSector.value = 'products'
  selectedProductLine.value = name
  hoveredEntryId.value = ''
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
  if (node.kind === 'task' && node.meta?.task_id) return { primaryLabel: '打开任务详情', tab: 'tasks' }
  if (node.kind === 'issue') {
    if (node.meta?.task_id) return { primaryLabel: '查看所属任务', tab: 'tasks' }
    return { primaryLabel: '进入外部工单', tab: 'integrations', target: { issue: node.meta?.issue_key || node.label } }
  }
  if (node.kind === 'project') {
    return { primaryLabel: '进入项目与分支', tab: 'repos', target: { repo: node.meta?.repo_name || node.label } }
  }
  if (node.kind !== 'component') return null
  switch (node.meta?.kind || '') {
    case 'code_host': {
      const connId = stripPrefix(node.id, 'code_host:')
      return { primaryLabel: '进入项目与分支', tab: 'repos', target: connId ? { conn: connId } : undefined, secondarySettingsSection: 'code_host' }
    }
    case 'workspace_repo':
      return { primaryLabel: '进入项目与分支', tab: 'repos', secondarySettingsSection: 'code_host' }
    case 'issue_tracker': {
      const connId = stripPrefix(node.id, 'issue_tracker:')
      return { primaryLabel: '进入外部工单', tab: 'integrations', target: connId ? { conn: connId } : undefined, secondarySettingsSection: 'issue_tracker' }
    }
    case 'knowledge_base': {
      const kbId = stripPrefix(node.id, 'knowledge_base:')
      return { primaryLabel: '进入知识库', tab: 'knowledge', target: kbId ? { kb: kbId } : undefined, secondarySettingsSection: 'knowledge_base' }
    }
    case 'workstation':
      return { primaryLabel: '查看该节点对话', tab: 'agents', target: node.meta?.workstation_id ? { ws: node.meta.workstation_id } : undefined, secondarySettingsSection: 'agent_source' }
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
  if (dest) emit('navigate', dest.tab, dest.target)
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

// =========================================================================
// 3D Celestial Engine:
// - Universe: 3,000-particle spiral galaxy + 5 genuine 3D particle main planets
// - Option A Sector Dive: Top 42% ringed 3D particle planet + orbiting satellites
//   (strictly separated from the bottom frameless text grid — 0% overlap!)
// =========================================================================
interface Vec3 {
  x: number
  y: number
  z: number
}

interface NebulaParticle {
  x: number
  y: number
  z: number
  u: Vec3 // universe spiral target
  p: Vec3 // ringed 3D particle planet target
  size: number
  alpha: number
  tint: number
  phase: number
  morphSpeed: number
}

interface HitZone {
  x: number
  y: number
  r: number
  kind: 'portal' | 'satellite'
  portalId?: SectorId
  sat?: SatelliteEntry
}

const PARTICLE_COUNT = 2800
let particles: NebulaParticle[] = []
let planetDots: Vec3[] = []
let darkSprites: HTMLCanvasElement[] = []
let lightSprites: HTMLCanvasElement[] = []
let hitZones: HitZone[] = []

let rafId: number | null = null
let lastTs = 0
let elapsed = 0
let dpr = 1
let spotlightMix = 0
let pointerX = 0
let pointerY = 0
let hoverFromCanvas = false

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
        ['rgba(248,250,252,1)', 'rgba(219,234,254,0.68)', 'rgba(147,197,253,0)'],
        ['rgba(147,197,253,1)', 'rgba(59,130,246,0.68)', 'rgba(37,99,235,0)'],
        ['rgba(125,211,252,1)', 'rgba(14,165,233,0.62)', 'rgba(2,132,199,0)'],
        ['rgba(196,181,253,1)', 'rgba(139,92,246,0.58)', 'rgba(109,40,217,0)'],
        ['rgba(249,168,212,0.92)', 'rgba(192,132,252,0.48)', 'rgba(147,51,234,0)'],
      ]
    : [
        ['rgba(30,58,138,0.90)', 'rgba(37,99,235,0.40)', 'rgba(37,99,235,0)'],
        ['rgba(29,78,216,0.86)', 'rgba(59,130,246,0.34)', 'rgba(59,130,246,0)'],
        ['rgba(3,105,161,0.84)', 'rgba(14,165,233,0.32)', 'rgba(14,165,233,0)'],
        ['rgba(79,70,229,0.82)', 'rgba(124,58,237,0.30)', 'rgba(124,58,237,0)'],
        ['rgba(147,51,234,0.74)', 'rgba(192,132,252,0.24)', 'rgba(147,51,234,0)'],
      ]

  return palettes.map(([c0, c1, c2]) => {
    const sz = 26
    const off = document.createElement('canvas')
    off.width = sz
    off.height = sz
    const g = off.getContext('2d')!
    const grad = g.createRadialGradient(sz / 2, sz / 2, 0, sz / 2, sz / 2, sz / 2)
    grad.addColorStop(0, c0)
    grad.addColorStop(0.34, c1)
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
    const f = i / PARTICLE_COUNT

    // Target 1: 3-Arm Spiral Galaxy (Universe)
    let ux = 0
    let uy = 0
    let uz = 0
    if (f < 0.21) {
      const r = Math.pow(rand(), 1.48) * 0.23
      const a = rand() * Math.PI * 2
      ux = Math.cos(a) * r
      uz = Math.sin(a) * r
      uy = (rand() - 0.5) * 0.065 * (1 - r * 2)
    } else if (f < 0.8) {
      const arm = i % 3
      const t = Math.pow(rand(), 0.78)
      const r = 0.21 + t * 0.72
      const a = (arm * Math.PI * 2) / 3 + r * 4.8 + (rand() - 0.5) * (0.36 + r * 0.34)
      const ridge = Math.sin(r * 18) * 0.04
      ux = Math.cos(a) * (r + ridge)
      uz = Math.sin(a) * (r + ridge)
      uy = (rand() - 0.5) * (0.07 + 0.055 * (1 - t))
    } else {
      const r = 0.48 + rand() * 0.56
      const a = rand() * Math.PI * 2
      ux = Math.cos(a) * r
      uz = Math.sin(a) * r
      uy = (rand() - 0.5) * 0.16
    }

    // Target 2: Ringed 3D Particle Planet Sculpture (Option A Top Stage)
    let px = 0
    let py = 0
    let pz = 0
    if (f < 0.6) {
      const phi = Math.acos(1 - 2 * (f / 0.6))
      const theta = Math.PI * (1 + Math.sqrt(5)) * i
      const sr = 0.36 + (rand() - 0.5) * 0.015
      px = Math.sin(phi) * Math.cos(theta) * sr
      py = Math.cos(phi) * sr
      pz = Math.sin(phi) * Math.sin(theta) * sr
    } else {
      const a = rand() * Math.PI * 2
      const rr = 0.50 + Math.pow(rand(), 0.74) * 0.34
      const rx0 = Math.cos(a) * rr
      const rz0 = Math.sin(a) * rr
      const ry0 = (rand() - 0.5) * 0.018
      px = rx0 * 0.93 - ry0 * 0.36
      py = rx0 * 0.24 + ry0 * 0.93
      pz = rz0
    }

    const distU = Math.hypot(ux, uz)
    let tint = 1
    if (distU < 0.24) tint = rand() < 0.55 ? 0 : 1
    else if (distU < 0.58) tint = rand() < 0.5 ? 1 : 2
    else if (distU < 0.85) tint = rand() < 0.55 ? 3 : 2
    else tint = rand() < 0.6 ? 4 : 3

    particles.push({
      x: ux,
      y: uy,
      z: uz,
      u: { x: ux, y: uy, z: uz },
      p: { x: px, y: py, z: pz },
      size: distU < 0.24 ? 1.5 + rand() * 2.0 : 1.15 + rand() * 2.1,
      alpha: 0.3 + rand() * 0.64,
      tint,
      phase: rand() * Math.PI * 2,
      morphSpeed: 2.8 + rand() * 2.0,
    })
  }

  planetDots = []
  for (let i = 0; i < 64; i++) {
    const phi = Math.acos(1 - 2 * ((i + 0.5) / 64))
    const theta = Math.PI * (1 + Math.sqrt(5)) * i
    planetDots.push({
      x: Math.sin(phi) * Math.cos(theta),
      y: Math.cos(phi),
      z: Math.sin(phi) * Math.sin(theta),
    })
  }
}

function project3D(
  x: number,
  y: number,
  z: number,
  cx: number,
  cy: number,
  scale: number,
  pitch: number,
  yaw: number,
) {
  const ca = Math.cos(yaw)
  const sa = Math.sin(yaw)
  const rx = x * ca - z * sa
  const rz = x * sa + z * ca
  const cp = Math.cos(pitch)
  const sp = Math.sin(pitch)
  const py = y * cp - rz * sp
  const pz = y * sp + rz * cp
  const fov = 3.2
  const persp = fov / Math.max(0.45, fov - pz)
  return { x: cx + rx * scale * persp, y: cy + py * scale * persp, persp, depth: pz }
}

function drawParticlePlanet(
  ctx: CanvasRenderingContext2D,
  x: number,
  y: number,
  radius: number,
  color: string,
  hasRing: boolean,
  emph: boolean,
  dim: boolean,
  spin: number,
  dark: boolean,
) {
  ctx.save()
  const baseA = dim ? 0.24 : 1
  ctx.globalAlpha = baseA

  // Volumetric atmospheric glow
  const haloR = radius * (emph ? 3.2 : 2.2)
  const halo = ctx.createRadialGradient(x, y, 0, x, y, haloR)
  halo.addColorStop(0, color + (dark ? '66' : '30'))
  halo.addColorStop(0.5, color + (dark ? '1c' : '0e'))
  halo.addColorStop(1, color + '00')
  ctx.fillStyle = halo
  ctx.beginPath()
  ctx.arc(x, y, haloR, 0, Math.PI * 2)
  ctx.fill()

  // Back half of planetary ring
  if (hasRing) {
    ctx.save()
    ctx.translate(x, y)
    ctx.rotate(-0.32)
    ctx.beginPath()
    ctx.ellipse(0, 0, radius * 1.95, radius * 0.55, 0, Math.PI, Math.PI * 2)
    ctx.strokeStyle = color
    ctx.globalAlpha = baseA * (emph ? 0.82 : 0.45)
    ctx.lineWidth = emph ? 1.55 : 1.05
    ctx.stroke()
    ctx.restore()
  }

  // Translucent luminous core (zero black plastic border!)
  const cg = ctx.createRadialGradient(x - radius * 0.22, y - radius * 0.22, 0, x, y, radius)
  cg.addColorStop(0, dark ? '#ffffffcc' : '#ffffffdd')
  cg.addColorStop(0.42, color + (dark ? 'aa' : 'cc'))
  cg.addColorStop(1, color + (dark ? '24' : '4e'))
  ctx.fillStyle = cg
  ctx.beginPath()
  ctx.arc(x, y, radius * 0.86, 0, Math.PI * 2)
  ctx.fill()

  // 3D Rotating particle surface dots
  const cosS = Math.cos(spin)
  const sinS = Math.sin(spin)
  for (let i = 0; i < planetDots.length; i++) {
    const d = planetDots[i]
    const rx = d.x * cosS - d.z * sinS
    const rz = d.x * sinS + d.z * cosS
    if (rz < -0.1) continue
    ctx.globalAlpha = (0.35 + 0.65 * Math.max(0, rz)) * baseA
    ctx.fillStyle = rz > 0.65 && dark ? '#ffffff' : color
    ctx.beginPath()
    ctx.arc(x + rx * radius, y + d.y * radius, radius > 11 ? 1.25 : 0.95, 0, Math.PI * 2)
    ctx.fill()
  }

  // Front half of planetary ring
  if (hasRing) {
    ctx.save()
    ctx.translate(x, y)
    ctx.rotate(-0.32)
    ctx.beginPath()
    ctx.ellipse(0, 0, radius * 1.95, radius * 0.55, 0, 0, Math.PI)
    ctx.strokeStyle = color
    ctx.globalAlpha = baseA * (emph ? 0.94 : 0.6)
    ctx.lineWidth = emph ? 1.65 : 1.15
    ctx.stroke()
    ctx.restore()
  }

  ctx.restore()
}

function drawFrame(dt: number) {
  const canvas = canvasRef.value
  if (!canvas) return
  const ctx = canvas.getContext('2d')
  if (!ctx) return

  const w = stageW.value
  const h = stageH.value
  const dark = isDark.value
  const isUniverse = activeSector.value === null

  // Dedicated non-overlapping celestial center:
  // - Universe: centered (50%, 51%)
  // - Option A Sector Dive: upper stage (50%, 22.5%), leaving 44%..90% completely clear for frameless text!
  const cx = w * 0.5
  const cy = isUniverse ? h * 0.51 : Math.max(138, h * 0.225)
  const scale = isUniverse
    ? Math.min(w * 0.35, h * 0.44)
    : Math.min(w * 0.2, h * 0.28, 220)

  const targetSpot = isUniverse && hoveredPortal.value ? 1 : 0
  spotlightMix += (targetSpot - spotlightMix) * Math.min(1, dt * 6.5)

  ctx.save()
  ctx.setTransform(dpr, 0, 0, dpr, 0, 0)

  // 1. Clean Seamless Backdrop
  const bg = ctx.createRadialGradient(cx, cy, 10, cx, cy, Math.max(w, h) * 0.74)
  if (dark) {
    bg.addColorStop(0, '#0b152c')
    bg.addColorStop(0.48, '#050a15')
    bg.addColorStop(1, '#02040a')
  } else {
    bg.addColorStop(0, '#ecf2fc')
    bg.addColorStop(0.55, '#f6f8fc')
    bg.addColorStop(1, '#f2f5fa')
  }
  ctx.fillStyle = bg
  ctx.fillRect(0, 0, w, h)

  // Subtle volumetric core glow under the spiral galaxy or top planet
  const glowR = scale * (isUniverse ? 0.92 : 1.15)
  const coreGlow = ctx.createRadialGradient(cx, cy, 0, cx, cy, glowR)
  const glowScale = isUniverse ? 1 - spotlightMix * 0.65 : 0.72
  if (dark) {
    coreGlow.addColorStop(0, `rgba(59,130,246,${0.22 * glowScale})`)
    coreGlow.addColorStop(0.5, `rgba(99,102,241,${0.08 * glowScale})`)
    coreGlow.addColorStop(1, 'rgba(5,10,21,0)')
  } else {
    coreGlow.addColorStop(0, `rgba(37,99,235,${0.10 * glowScale})`)
    coreGlow.addColorStop(0.5, `rgba(99,102,241,${0.04 * glowScale})`)
    coreGlow.addColorStop(1, 'rgba(246,248,252,0)')
  }
  ctx.fillStyle = coreGlow
  ctx.fillRect(0, 0, w, h)

  // 2. Render 2,800 3D Morphing Nebula / Ringed-Planet Particles
  const sprites = dark ? darkSprites : lightSprites
  ctx.globalCompositeOperation = dark ? 'lighter' : 'source-over'
  const pitch = isUniverse ? 0.62 + pointerY * 0.08 : 0.24 + pointerY * 0.05
  const yaw = pointerX * 0.12 + elapsed * (isUniverse ? 0.055 : 0.13)
  const alphaScale = isUniverse
    ? 1 - spotlightMix * (dark ? 0.72 : 0.66)
    : dark
      ? 0.92
      : 0.76

  for (let i = 0; i < particles.length; i++) {
    const p = particles[i]
    const tgt = isUniverse ? p.u : p.p
    const m = Math.min(1, dt * p.morphSpeed)
    p.x += (tgt.x - p.x) * m
    p.y += (tgt.y - p.y) * m
    p.z += (tgt.z - p.z) * m

    const proj = project3D(p.x, p.y, p.z, cx, cy, scale, pitch, yaw)
    const tw = 0.76 + 0.24 * Math.sin(elapsed * 2.1 + p.phase)
    const a = Math.min(1, p.alpha * tw * Math.max(0.26, 0.74 + proj.depth * 0.34) * alphaScale)
    if (a <= 0.015) continue

    const sz = p.size * proj.persp * (dark ? 2.35 : 2.0)
    ctx.globalAlpha = a
    ctx.drawImage(sprites[p.tint], proj.x - sz * 0.5, proj.y - sz * 0.5, sz, sz)
  }

  ctx.globalCompositeOperation = 'source-over'
  hitZones = []

  // 3. UNIVERSE OVERVIEW — 5 Fixed Symmetric 3D Particle Planets around the Spiral Galaxy
  if (isUniverse) {
    const rx = Math.min(w * 0.36, 440)
    const ry = Math.min(h * 0.34, 240)

    // Whisper central brand caption
    ctx.save()
    ctx.globalAlpha = (1 - spotlightMix * 0.8) * 0.78
    ctx.font = '600 12px -apple-system, BlinkMacSystemFont, "PingFang SC", sans-serif'
    ctx.textAlign = 'center'
    ctx.textBaseline = 'middle'
    ctx.fillStyle = dark ? '#e2e8f0' : '#1e293b'
    ctx.fillText((props.snapshot?.center_label || 'Lagrangian').toUpperCase().split('').join(' '), cx, cy)
    ctx.restore()

    const hasAlertComp = degradedComponents.value.length > 0
    PORTALS.forEach((portal, idx) => {
      const rad = (portal.angleDeg * Math.PI) / 180
      const px = cx + Math.cos(rad) * rx
      const py = cy + Math.sin(rad) * ry + Math.sin(elapsed * 1.15 + idx) * 3
      const isAlert = portal.id === 'components' && hasAlertComp
      const col = isAlert
        ? dark
          ? '#fb7185'
          : '#e11d48'
        : dark
          ? portal.accentDark
          : portal.accentLight
      const emph = hoveredPortal.value === portal.id
      const dim = hoveredPortal.value !== null && !emph
      const planetR = emph ? 19 : 15

      hitZones.push({ x: px, y: py, r: 42, kind: 'portal', portalId: portal.id })
      drawParticlePlanet(ctx, px, py, planetR, col, portal.hasRing, emph, dim, elapsed * 0.55 + idx, dark)

      // Guaranteed zero-overlap label placement (top planet puts label cleanly below? No: above if room, else cleanly below)
      const labelAbove = portal.angleDeg === -90 && py > 92
      const baseY = labelAbove ? py - planetR - 26 : py + planetR + 18

      ctx.save()
      ctx.globalAlpha = dim ? 0.28 : 1
      ctx.textAlign = 'center'
      ctx.textBaseline = 'top'
      ctx.font = '600 14px -apple-system, BlinkMacSystemFont, "PingFang SC", sans-serif'
      ctx.fillStyle = dark ? '#f8fafc' : '#0f172a'
      ctx.fillText(portal.title, px, baseY)

      ctx.font = '500 11.5px -apple-system, BlinkMacSystemFont, "PingFang SC", sans-serif'
      ctx.fillStyle = isAlert ? (dark ? '#fb7185' : '#e11d48') : dark ? '#94a3b8' : '#64748b'
      ctx.fillText(portalCountText(portal.id), px, baseY + 19)

      if (emph) {
        const preview = portalPreviewText(portal.id)
        ctx.font = '500 11px -apple-system, BlinkMacSystemFont, "PingFang SC", sans-serif'
        ctx.fillStyle = col
        ctx.fillText(preview, px, labelAbove ? py + planetR + 14 : baseY + 37)
      }
      ctx.restore()
    })
  } else {
    // 4. OPTION A SECTOR DIVE — Top 3D Particle Planet + Pure Orbiting Satellites (Zero text clutter!)
    const sats = activeSatellites.value
    const orbitR = 0.92

    // Whisper elliptical orbital track strictly inside top stage
    ctx.beginPath()
    for (let s = 0; s <= 88; s++) {
      const a = (s / 88) * Math.PI * 2
      const pt = project3D(Math.cos(a) * orbitR, 0, Math.sin(a) * orbitR, cx, cy, scale, 0.36, 0)
      if (s === 0) ctx.moveTo(pt.x, pt.y)
      else ctx.lineTo(pt.x, pt.y)
    }
    ctx.strokeStyle = dark ? 'rgba(148,163,184,0.16)' : 'rgba(37,99,235,0.16)'
    ctx.lineWidth = 1
    ctx.stroke()

    let focusPt: { x: number; y: number } | null = null
    let focusSat: SatelliteEntry | null = null

    sats.forEach((sat, idx) => {
      const a = (idx / Math.max(sats.length, 1)) * Math.PI * 2 + elapsed * 0.14
      const pt = project3D(Math.cos(a) * orbitR, 0, Math.sin(a) * orbitR, cx, cy, scale, 0.36, 0)
      const col = dark ? sat.colorDark : sat.colorLight
      const emph = hoveredEntryId.value === sat.id
      const dim = hoveredEntryId.value !== '' && !emph
      const rad = (emph ? 10 : 5.2) * pt.persp

      hitZones.push({ x: pt.x, y: pt.y, r: 17, kind: 'satellite', sat })

      if (emph) {
        focusPt = pt
        focusSat = sat
        ctx.save()
        ctx.beginPath()
        ctx.moveTo(cx, cy)
        ctx.quadraticCurveTo((cx + pt.x) * 0.5, (cy + pt.y) * 0.5 - 16, pt.x, pt.y)
        ctx.strokeStyle = col
        ctx.globalAlpha = 0.78
        ctx.lineWidth = 1.4
        ctx.stroke()
        ctx.restore()
      }

      drawParticlePlanet(ctx, pt.x, pt.y, rad, col, false, emph, dim, elapsed * 0.9 + idx, dark)
    })

    // Single clean focus callout pill ONLY when hovering a satellite directly on the top stage
    if (focusPt && focusSat && hoverFromCanvas) {
      const fp = focusPt as { x: number; y: number }
      const fs = focusSat as SatelliteEntry
      ctx.save()
      const text = `${fs.label}  ·  ${fs.meta}`
      ctx.font = '500 12px -apple-system, BlinkMacSystemFont, "PingFang SC", sans-serif'
      const boxW = Math.min(w - 40, ctx.measureText(text).width + 24)
      const bx = Math.max(20, Math.min(w - 20 - boxW, fp.x - boxW * 0.5))
      const by = Math.max(18, fp.y - 38)
      ctx.beginPath()
      ctx.roundRect(bx, by, boxW, 28, 999)
      ctx.fillStyle = dark ? 'rgba(8,14,28,0.92)' : 'rgba(255,255,255,0.96)'
      ctx.strokeStyle = dark ? 'rgba(96,165,250,0.45)' : 'rgba(37,99,235,0.34)'
      ctx.lineWidth = 1
      ctx.fill()
      ctx.stroke()
      ctx.fillStyle = dark ? '#f8fafc' : '#0f172a'
      ctx.textAlign = 'center'
      ctx.textBaseline = 'middle'
      ctx.fillText(text, bx + boxW * 0.5, by + 14)
      ctx.restore()
    }
  }

  ctx.restore()
}

function stepLoop(ts: number) {
  if (!lastTs) lastTs = ts
  const dt = Math.min((ts - lastTs) / 1000, 0.05)
  lastTs = ts
  if (isOrbitRunning.value) elapsed += dt
  drawFrame(dt)
  rafId = window.requestAnimationFrame(stepLoop)
}

function resizeCanvas() {
  const el = stageRef.value
  const canvas = canvasRef.value
  if (!el || !canvas) return
  const rect = el.getBoundingClientRect()
  stageW.value = Math.max(360, Math.floor(rect.width))
  stageH.value = Math.max(540, Math.floor(rect.height))
  dpr = Math.min(window.devicePixelRatio || 1, 2)
  canvas.width = Math.floor(stageW.value * dpr)
  canvas.height = Math.floor(stageH.value * dpr)
}

function onStagePointerMove(ev: PointerEvent) {
  const el = stageRef.value
  if (!el) return
  const rect = el.getBoundingClientRect()
  const mx = ev.clientX - rect.left
  const my = ev.clientY - rect.top
  pointerX = (mx / Math.max(rect.width, 1) - 0.5) * 2
  pointerY = (my / Math.max(rect.height, 1) - 0.5) * 2

  if ((ev.target as HTMLElement)?.closest('.option-a-panel, .inspector-drawer, .catalog-backdrop, button')) {
    return
  }

  let best: HitZone | null = null
  let minD = 999
  for (const z of hitZones) {
    const d = Math.hypot(z.x - mx, z.y - my)
    if (d < z.r && d < minD) {
      minD = d
      best = z
    }
  }

  if (activeSector.value === null) {
    hoveredPortal.value = best?.portalId || null
  } else {
    hoverFromCanvas = Boolean(best?.sat)
    hoveredEntryId.value = best?.sat?.id || ''
  }
  el.style.cursor = best ? 'pointer' : 'default'
}

function onStageClick(ev: MouseEvent) {
  if ((ev.target as HTMLElement)?.closest('.option-a-panel, .inspector-drawer, .catalog-backdrop, button, nav')) {
    return
  }
  const el = stageRef.value
  if (!el) return
  const rect = el.getBoundingClientRect()
  const mx = ev.clientX - rect.left
  const my = ev.clientY - rect.top

  let best: HitZone | null = null
  let minD = 999
  for (const z of hitZones) {
    const d = Math.hypot(z.x - mx, z.y - my)
    if (d < z.r && d < minD) {
      minD = d
      best = z
    }
  }
  if (!best) return
  if (best.kind === 'portal' && best.portalId) {
    enterSector(best.portalId)
  } else if (best.kind === 'satellite' && best.sat) {
    if (best.sat.productName) focusProductLine(best.sat.productName)
    else if (best.sat.node) openNodeInspector(best.sat.node)
  }
}

function onStageLeave() {
  hoveredPortal.value = null
  if (hoverFromCanvas) {
    hoveredEntryId.value = ''
    hoverFromCanvas = false
  }
}

function setGridHover(id: string) {
  hoverFromCanvas = false
  hoveredEntryId.value = id
}

function onKeyDown(ev: KeyboardEvent) {
  if (ev.key === 'Escape') {
    if (showCatalogOverlay.value) showCatalogOverlay.value = false
    else if (inspectorOpen.value) inspectorOpen.value = false
    else if (activeSector.value === 'products' && selectedProductLine.value) selectedProductLine.value = ''
    else if (activeSector.value) backToUniverse()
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
  window.addEventListener('keydown', onKeyDown)
  rafId = window.requestAnimationFrame(stepLoop)
})

onUnmounted(() => {
  if (rafId !== null) window.cancelAnimationFrame(rafId)
  resizeObserver?.disconnect()
  window.removeEventListener('resize', resizeCanvas)
  window.removeEventListener('keydown', onKeyDown)
})
</script>

<template>
  <div
    ref="stageRef"
    class="nebula-orbit"
    :class="{ 'is-dark': isDark, 'is-light': !isDark }"
    @pointermove="onStagePointerMove"
    @click="onStageClick"
    @mouseleave="onStageLeave"
  >
    <!-- Live 3D Particle Galaxy & Ringed Planet Stage -->
    <canvas ref="canvasRef" class="nebula-canvas" />

    <!-- Top-Left Return Navigation (in Sector Dive) -->
    <transition name="fade-fast">
      <div v-if="activeSector" class="top-left-nav">
        <button class="circle-back-btn" type="button" title="返回宇宙全景 (Esc)" @click="backToUniverse">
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
        :title="isOrbitRunning ? '暂停运动' : '恢复运动'"
        @click="isOrbitRunning = !isOrbitRunning"
      >
        <PhPause v-if="isOrbitRunning" :size="14" weight="bold" />
        <PhPlay v-else :size="14" weight="fill" />
      </button>
      <button class="util-icon-btn" type="button" title="刷新实时快照" @click="emit('refresh')">
        <PhArrowsClockwise :size="14" :class="{ spinning: loading }" />
      </button>
    </div>

    <!-- Bottom-Left Whisper Hint (Universe Overview only) -->
    <div v-if="!activeSector" class="universe-whisper">
      悬停 5 颗主星聚光预览 · 点击飞入对应星区
    </div>

    <!-- ===========================================================
         OPTION A: BOTTOM FRAMELESS STAR-LABEL ZONE (Strictly 44%..calc(100%-74px))
         Zero overlap with top 42% 3D Particle Planet Stage! Zero white card boxes!
         =========================================================== -->
    <transition name="sector-fade" mode="out-in">
      <section
        v-if="activeSector"
        :key="activeSector + ':' + selectedProductLine"
        class="option-a-panel"
      >
        <header class="panel-header">
          <span class="panel-eyebrow">{{ sectorHeadline.eyebrow }}</span>
          <h2 class="panel-title">{{ sectorHeadline.title }}</h2>

          <!-- Product-Line Filter Chips (Tasks / Issues / Repos) -->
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
              <span class="pl-dot" :style="{ background: isDark ? pl.accentDark : pl.accentLight }" />
              <span>{{ pl.name }}</span>
            </button>
          </div>
        </header>

        <div class="panel-scroll">
          <!-- SECTOR: TASKS -->
          <div v-if="activeSector === 'tasks'">
            <div v-if="filteredTasks.length === 0" class="panel-empty">当前筛选下暂无活跃任务</div>
            <div v-else class="star-grid cols-4">
              <button
                v-for="node in filteredTasks"
                :key="node.id"
                type="button"
                class="star-entry"
                :class="{ hl: hoveredEntryId === node.id || (selectedNodeId === node.id && inspectorOpen) }"
                @mouseenter="setGridHover(node.id)"
                @mouseleave="setGridHover('')"
                @click="openNodeInspector(node)"
              >
                <div class="entry-top">
                  <span class="status-dot" :class="statusTone(node)" />
                  <span class="entry-title">{{ node.label }}</span>
                </div>
                <div class="entry-sub">
                  <span class="meta-tone" :class="statusTone(node)">{{ statusLabel(node.status) }}</span>
                  <span v-if="node.meta?.product_line" class="meta-sep">·</span>
                  <span v-if="node.meta?.product_line">{{ node.meta.product_line }}</span>
                </div>
              </button>
            </div>
          </div>

          <!-- SECTOR: ISSUES -->
          <div v-else-if="activeSector === 'issues'">
            <div v-if="filteredIssues.length === 0" class="panel-empty">当前无待跟进外部工单</div>
            <div v-else class="star-grid cols-2 narrow">
              <button
                v-for="node in filteredIssues"
                :key="node.id"
                type="button"
                class="star-entry"
                :class="{ hl: hoveredEntryId === node.id || (selectedNodeId === node.id && inspectorOpen) }"
                @mouseenter="setGridHover(node.id)"
                @mouseleave="setGridHover('')"
                @click="openNodeInspector(node)"
              >
                <div class="entry-top">
                  <span class="issue-key">{{ node.label }}</span>
                  <span class="meta-tone warning">{{ node.meta?.state || statusLabel(node.status) }}</span>
                </div>
                <div class="entry-desc">{{ node.subtitle || '外部工单' }}</div>
                <div class="entry-sub">
                  <span v-if="node.meta?.product_lines">{{ node.meta.product_lines }}</span>
                  <span v-if="node.meta?.product_lines && node.meta?.task_title" class="meta-sep">·</span>
                  <span v-if="node.meta?.task_title">{{ node.meta.task_title }}</span>
                </div>
              </button>
            </div>
          </div>

          <!-- SECTOR: REPOS -->
          <div v-else-if="activeSector === 'repos'">
            <div v-if="filteredActiveRepos.length === 0" class="panel-empty">当前产品线暂无关联仓库</div>
            <div v-else class="star-grid cols-4">
              <button
                v-for="node in filteredActiveRepos"
                :key="node.id"
                type="button"
                class="star-entry"
                :class="{ hl: hoveredEntryId === node.id || (selectedNodeId === node.id && inspectorOpen) }"
                @mouseenter="setGridHover(node.id)"
                @mouseleave="setGridHover('')"
                @click="openNodeInspector(node)"
              >
                <div class="entry-top">
                  <span class="status-dot" :class="statusTone(node)" />
                  <span class="entry-title mono">{{ node.label }}</span>
                </div>
                <div class="entry-sub">
                  <span class="mono">{{ node.meta?.default_branch || node.subtitle || 'main' }}</span>
                  <span v-if="node.meta?.product_lines" class="meta-sep">·</span>
                  <span v-if="node.meta?.product_lines">{{ node.meta.product_lines }}</span>
                </div>
              </button>
            </div>

            <div v-if="repoNodes.length > filteredActiveRepos.length" class="catalog-trigger-wrap">
              <button type="button" class="catalog-trigger-btn" @click="showCatalogOverlay = true">
                <span>检索全部 {{ repoNodes.length }} 个代码仓库</span>
                <PhArrowUpRight :size="14" />
              </button>
            </div>
          </div>

          <!-- SECTOR: COMPONENTS -->
          <div v-else-if="activeSector === 'components'">
            <div v-if="sortedComponents.length === 0" class="panel-empty">暂无已注册系统组件</div>
            <div v-else class="star-grid cols-4">
              <button
                v-for="node in sortedComponents"
                :key="node.id"
                type="button"
                class="star-entry"
                :class="{
                  hl: hoveredEntryId === node.id || (selectedNodeId === node.id && inspectorOpen),
                  alertEntry: node.status === 'degraded' || node.status === 'offline',
                }"
                @mouseenter="setGridHover(node.id)"
                @mouseleave="setGridHover('')"
                @click="openNodeInspector(node)"
              >
                <div class="entry-top">
                  <PhWarningCircle
                    v-if="node.status === 'degraded' || node.status === 'offline'"
                    :size="14"
                    weight="fill"
                    class="alert-icon"
                  />
                  <PhCheckCircle
                    v-else-if="node.status === 'online'"
                    :size="14"
                    weight="fill"
                    class="ok-icon"
                  />
                  <span v-else class="status-dot muted" />
                  <span class="entry-title">{{ node.label }}</span>
                </div>
                <div class="entry-sub">
                  <span class="meta-tone" :class="statusTone(node)">{{ statusLabel(node.status) }}</span>
                  <span v-if="node.subtitle" class="meta-sep">·</span>
                  <span v-if="node.subtitle" class="entry-sub-clip">{{ node.subtitle }}</span>
                </div>
              </button>
            </div>
          </div>

          <!-- SECTOR: PRODUCT LINES -->
          <div v-else-if="activeSector === 'products'">
            <!-- Level 1: All Product Lines -->
            <div v-if="!focusedProductSummary" class="star-grid cols-3">
              <button
                v-for="pl in productLineSummaries"
                :key="pl.name"
                type="button"
                class="star-entry"
                :class="{ hl: hoveredEntryId === `pl:${pl.name}` }"
                @mouseenter="setGridHover(`pl:${pl.name}`)"
                @mouseleave="setGridHover('')"
                @click="focusProductLine(pl.name)"
              >
                <div class="entry-top">
                  <span
                    class="pl-orb"
                    :style="{
                      background: isDark ? pl.accentDark : pl.accentLight,
                      boxShadow: isDark ? `0 0 10px ${pl.accentDark}88` : 'none',
                    }"
                  />
                  <span class="entry-title">{{ pl.name }}</span>
                  <PhArrowRight :size="13" class="pl-arrow" />
                </div>
                <div class="entry-sub">
                  <span>{{ pl.taskNodes.length }} 任务</span>
                  <span class="meta-sep">·</span>
                  <span>{{ pl.issueNodes.length }} 工单</span>
                  <span class="meta-sep">·</span>
                  <span>{{ pl.repoNodes.length }} 仓库</span>
                </div>
              </button>
            </div>

            <!-- Level 2: Focused Product Line 3-Column Frameless Panorama -->
            <div v-else class="product-panorama">
              <div class="pano-col">
                <h3 class="pano-col-title">活跃任务 ({{ focusedProductSummary.taskNodes.length }})</h3>
                <div v-if="focusedProductSummary.taskNodes.length === 0" class="pano-empty">暂无任务</div>
                <button
                  v-for="n in focusedProductSummary.taskNodes"
                  :key="n.id"
                  type="button"
                  class="star-entry"
                  :class="{ hl: hoveredEntryId === n.id }"
                  @mouseenter="setGridHover(n.id)"
                  @mouseleave="setGridHover('')"
                  @click="openNodeInspector(n)"
                >
                  <div class="entry-top">
                    <span class="status-dot" :class="statusTone(n)" />
                    <span class="entry-title">{{ n.label }}</span>
                  </div>
                  <div class="entry-sub">
                    <span class="meta-tone" :class="statusTone(n)">{{ statusLabel(n.status) }}</span>
                  </div>
                </button>
              </div>

              <div class="pano-col">
                <h3 class="pano-col-title">外部工单 ({{ focusedProductSummary.issueNodes.length }})</h3>
                <div v-if="focusedProductSummary.issueNodes.length === 0" class="pano-empty">暂无关联工单</div>
                <button
                  v-for="n in focusedProductSummary.issueNodes"
                  :key="n.id"
                  type="button"
                  class="star-entry"
                  :class="{ hl: hoveredEntryId === n.id }"
                  @mouseenter="setGridHover(n.id)"
                  @mouseleave="setGridHover('')"
                  @click="openNodeInspector(n)"
                >
                  <div class="entry-top">
                    <span class="issue-key">{{ n.label }}</span>
                    <span class="meta-tone warning">{{ n.meta?.state || statusLabel(n.status) }}</span>
                  </div>
                  <div class="entry-desc">{{ n.subtitle }}</div>
                </button>
              </div>

              <div class="pano-col">
                <h3 class="pano-col-title">关联仓库 ({{ focusedProductSummary.repoNodes.length }})</h3>
                <div v-if="focusedProductSummary.repoNodes.length === 0" class="pano-empty">暂无关联仓库</div>
                <button
                  v-for="n in focusedProductSummary.repoNodes"
                  :key="n.id"
                  type="button"
                  class="star-entry"
                  :class="{ hl: hoveredEntryId === n.id }"
                  @mouseenter="setGridHover(n.id)"
                  @mouseleave="setGridHover('')"
                  @click="openNodeInspector(n)"
                >
                  <div class="entry-top">
                    <span class="status-dot primary" />
                    <span class="entry-title mono">{{ n.label }}</span>
                  </div>
                  <div class="entry-sub">
                    <span class="mono">{{ n.meta?.default_branch || n.subtitle || 'main' }}</span>
                  </div>
                </button>
              </div>
            </div>
          </div>
        </div>
      </section>
    </transition>

    <!-- Bottom-Center Minimal Circular Sector Switcher Dock -->
    <transition name="fade-fast">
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

    <!-- Full Repository Catalog Overlay Modal -->
    <transition name="fade-fast">
      <div v-if="showCatalogOverlay" class="catalog-backdrop" @click.self="showCatalogOverlay = false">
        <div class="catalog-modal">
          <div class="catalog-head">
            <div>
              <span class="panel-eyebrow">ALL CODE REPOSITORIES</span>
              <h3>全部代码仓库（{{ catalogRepos.length }} / {{ repoNodes.length }}）</h3>
            </div>
            <div class="catalog-head-right">
              <div class="catalog-search">
                <PhMagnifyingGlass :size="14" />
                <input v-model="catalogSearch" type="text" placeholder="搜索仓库名、分支或产品线…" />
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
              class="star-entry"
              @click="showCatalogOverlay = false; openNodeInspector(node)"
            >
              <div class="entry-top">
                <span class="status-dot" :class="statusTone(node)" />
                <span class="entry-title mono">{{ node.label }}</span>
              </div>
              <div class="entry-sub">
                <span class="mono">{{ node.meta?.default_branch || node.subtitle || 'main' }}</span>
                <span v-if="linkedRepoIds.has(node.id)" class="meta-sep">·</span>
                <span v-if="linkedRepoIds.has(node.id)" class="meta-tone primary">活跃绑定</span>
              </div>
            </button>
          </div>
        </div>
      </div>
    </transition>

    <!-- On-Demand Slide-Over Inspector Drawer -->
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
            <span
              v-if="selectedNode.subtitle && selectedNode.subtitle.trim() !== statusLabel(selectedNode.status)"
              class="drawer-subtitle"
            >{{ selectedNode.subtitle }}</span>
          </div>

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
  min-height: 600px;
  overflow: hidden;
  user-select: none;
  font-family: inherit;
}

.nebula-orbit.is-dark {
  --orb-fg: #f8fafc;
  --orb-fg-soft: #94a3b8;
  --orb-fg-muted: #64748b;
  --orb-surface: rgba(8, 14, 28, 0.64);
  --orb-surface-strong: rgba(7, 12, 24, 0.92);
  --orb-entry-hover: rgba(96, 165, 250, 0.1);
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
  --orb-surface: rgba(255, 255, 255, 0.78);
  --orb-surface-strong: rgba(255, 255, 255, 0.96);
  --orb-entry-hover: rgba(37, 99, 235, 0.06);
  --orb-border: rgba(15, 23, 42, 0.1);
  --orb-border-strong: rgba(37, 99, 235, 0.34);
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

/* Top-Left Back Controls */
.top-left-nav {
  position: absolute;
  top: 20px;
  left: 26px;
  z-index: 25;
  display: flex;
  align-items: center;
  gap: 10px;
}

.circle-back-btn {
  display: inline-flex;
  align-items: center;
  gap: 9px;
  background: transparent;
  border: none;
  padding: 0;
  color: var(--orb-fg);
  cursor: pointer;
  font-size: 12px;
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
  transition: transform 0.18s ease, border-color 0.18s ease;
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
}

.sub-back-pill:hover {
  border-color: var(--orb-accent);
  color: var(--orb-fg);
}

/* Top-Right Controls */
.top-right-controls {
  position: absolute;
  top: 20px;
  right: 26px;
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
  transition: border-color 0.18s, color 0.18s;
}

.util-icon-btn:hover {
  border-color: var(--orb-border-strong);
  color: var(--orb-fg);
}

.util-icon-btn :deep(svg),
.dock-circle :deep(svg) {
  flex-shrink: 0;
}

.spinning {
  animation: spin 1s linear infinite;
}

@keyframes spin {
  to {
    transform: rotate(360deg);
  }
}

.universe-whisper {
  position: absolute;
  left: 26px;
  bottom: 20px;
  z-index: 15;
  font-size: 11.5px;
  letter-spacing: 0.04em;
  color: var(--orb-fg-muted);
  pointer-events: none;
}

/* =========================================================
   OPTION A: BOTTOM FRAMELESS STAR-LABEL ZONE (44% .. bottom-74px)
   Strictly separated from top 42% 3D Particle Planet Stage!
   ========================================================= */
.option-a-panel {
  position: absolute;
  top: 44%;
  left: 0;
  right: 0;
  bottom: 72px;
  z-index: 16;
  display: flex;
  flex-direction: column;
  align-items: center;
  padding: 6px 36px 8px;
}

.panel-header {
  text-align: center;
  margin-bottom: 14px;
  flex-shrink: 0;
}

.panel-eyebrow {
  display: inline-block;
  font-size: 10.5px;
  letter-spacing: 0.22em;
  text-transform: uppercase;
  color: var(--orb-accent);
  font-weight: 600;
}

.panel-title {
  margin: 4px 0 0;
  font-size: clamp(17px, 1.9vw, 22px);
  font-weight: 500;
  color: var(--orb-fg);
  letter-spacing: 0.02em;
}

.pl-filter-row {
  margin-top: 10px;
  display: flex;
  flex-wrap: wrap;
  justify-content: center;
  gap: 7px;
}

.pl-chip {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 4px 11px;
  border-radius: 999px;
  border: 1px solid var(--orb-border);
  background: transparent;
  color: var(--orb-fg-soft);
  font-size: 11.5px;
  cursor: pointer;
  transition: border-color 0.16s, color 0.16s, background 0.16s;
}

.pl-chip:hover {
  border-color: var(--orb-border-strong);
  color: var(--orb-fg);
}

.pl-chip.active {
  border-color: var(--orb-accent);
  color: var(--orb-fg);
  background: var(--orb-entry-hover);
}

.pl-dot {
  width: 6px;
  height: 6px;
  border-radius: 999px;
}

.panel-scroll {
  width: 100%;
  max-width: 1080px;
  flex: 1;
  min-height: 0;
  overflow-y: auto;
  padding: 4px 6px 12px;
  scrollbar-width: thin;
}

.panel-empty {
  text-align: center;
  padding: 28px 0;
  font-size: 13px;
  color: var(--orb-fg-muted);
}

/* Completely Frameless High-Breathability Grid (ZERO White Box Cards!) */
.star-grid {
  display: grid;
  gap: 10px 24px;
}

.star-grid.cols-4 {
  grid-template-columns: repeat(4, minmax(0, 1fr));
}

.star-grid.cols-3 {
  grid-template-columns: repeat(3, minmax(0, 1fr));
}

.star-grid.cols-2 {
  grid-template-columns: repeat(2, minmax(0, 1fr));
}

.star-grid.narrow {
  max-width: 820px;
  margin: 0 auto;
}

@media (max-width: 1080px) {
  .star-grid.cols-4 {
    grid-template-columns: repeat(3, minmax(0, 1fr));
  }
}

@media (max-width: 780px) {
  .star-grid.cols-4,
  .star-grid.cols-3,
  .star-grid.cols-2 {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}

@media (max-width: 540px) {
  .star-grid.cols-4,
  .star-grid.cols-3,
  .star-grid.cols-2 {
    grid-template-columns: 1fr;
  }
}

.star-entry {
  width: 100%;
  background: transparent;
  border: 1px solid transparent;
  border-radius: 10px;
  padding: 8px 11px;
  text-align: left;
  cursor: pointer;
  color: var(--orb-fg);
  display: flex;
  flex-direction: column;
  align-items: stretch;
  justify-content: flex-start;
  gap: 3px;
  transition: background 0.16s ease, border-color 0.16s ease, transform 0.16s ease;
}

.star-entry:hover,
.star-entry.hl {
  background: var(--orb-entry-hover);
  border-color: var(--orb-border);
  transform: translateY(-1px);
}

.star-entry.alertEntry .entry-title {
  color: var(--orb-danger);
}

.entry-top {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
}

.entry-title {
  font-size: 13.5px;
  font-weight: 500;
  color: var(--orb-fg);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  flex: 1;
}

.entry-title.mono,
.mono {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 12.5px;
}

.entry-desc {
  font-size: 12px;
  color: var(--orb-fg-soft);
  padding-left: 2px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.entry-sub {
  display: flex;
  align-items: center;
  gap: 5px;
  padding-left: 15px;
  font-size: 11.5px;
  color: var(--orb-fg-muted);
  min-width: 0;
  overflow: hidden;
}

.entry-sub-clip {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.meta-sep {
  opacity: 0.45;
}

.meta-tone {
  font-weight: 500;
  color: var(--orb-fg-soft);
  flex-shrink: 0;
}

.meta-tone.success {
  color: var(--orb-success);
}

.meta-tone.warning {
  color: var(--orb-warning);
}

.meta-tone.danger {
  color: var(--orb-danger);
}

.meta-tone.primary {
  color: var(--orb-accent);
}

.issue-key {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 13px;
  font-weight: 600;
  color: var(--orb-warning);
}

.status-dot {
  width: 6.5px;
  height: 6.5px;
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

.pl-orb {
  width: 9px;
  height: 9px;
  border-radius: 999px;
  flex-shrink: 0;
}

.pl-arrow {
  color: var(--orb-fg-muted);
  transition: transform 0.16s ease, color 0.16s ease;
}

.star-entry:hover .pl-arrow {
  transform: translateX(3px);
  color: var(--orb-fg);
}

/* Focused Product Line 3-Column Frameless Panorama */
.product-panorama {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 20px;
}

@media (max-width: 820px) {
  .product-panorama {
    grid-template-columns: 1fr;
  }
}

.pano-col {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.pano-col-title {
  margin: 0 0 4px;
  padding-left: 11px;
  font-size: 11.5px;
  font-weight: 600;
  letter-spacing: 0.08em;
  color: var(--orb-fg-soft);
}

.pano-empty {
  padding: 12px 11px;
  font-size: 12px;
  color: var(--orb-fg-muted);
}

.catalog-trigger-wrap {
  display: flex;
  justify-content: center;
  margin-top: 16px;
}

.catalog-trigger-btn {
  display: inline-flex;
  align-items: center;
  gap: 7px;
  padding: 7px 16px;
  border-radius: 999px;
  border: 1px solid var(--orb-border-strong);
  background: var(--orb-surface);
  color: var(--orb-fg);
  font-size: 12px;
  font-weight: 500;
  cursor: pointer;
}

.catalog-trigger-btn:hover {
  border-color: var(--orb-accent);
}

/* Bottom Circular Sector Dock */
.bottom-sector-dock {
  position: absolute;
  left: 50%;
  bottom: 18px;
  transform: translateX(-50%);
  z-index: 25;
  display: inline-flex;
  align-items: center;
  gap: 10px;
  padding: 5px 12px;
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
  transition: color 0.18s, border-color 0.18s, background 0.18s;
}

.dock-circle:hover {
  color: var(--orb-fg);
}

.dock-circle.active {
  color: var(--orb-accent);
  border-color: var(--orb-accent);
  background: var(--orb-entry-hover);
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
  transition: opacity 0.16s, transform 0.16s;
}

.dock-circle:hover .dock-tip {
  opacity: 1;
  transform: translateX(-50%) translateY(0);
}

/* Catalog Modal */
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
  gap: 16px;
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
  font-size: 16px;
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
  gap: 8px 16px;
  overflow-y: auto;
}

@media (max-width: 780px) {
  .catalog-grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}

/* Slide-Over Inspector Drawer */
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
  justify-content: flex-start;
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
.sector-fade-enter-active,
.sector-fade-leave-active {
  transition: opacity 0.24s ease, transform 0.24s ease;
}

.sector-fade-enter-from {
  opacity: 0;
  transform: translateY(10px);
}

.sector-fade-leave-to {
  opacity: 0;
  transform: translateY(-6px);
}

.fade-fast-enter-active,
.fade-fast-leave-active {
  transition: opacity 0.2s ease;
}

.fade-fast-enter-from,
.fade-fast-leave-to {
  opacity: 0;
}

.drawer-slide-enter-active,
.drawer-slide-leave-active {
  transition: transform 0.22s ease, opacity 0.22s ease;
}

.drawer-slide-enter-from,
.drawer-slide-leave-to {
  transform: translateX(24px);
  opacity: 0;
}
</style>
