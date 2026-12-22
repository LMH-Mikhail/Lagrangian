<script setup lang="ts">
/**
 * 星轨总览视图（OrbitView）：基于 HTML5 Canvas 2D + 3D 透视投影驱动的全局工程态势交互星图。
 *
 * 双渲染模式状态机：
 * 1. 宇宙总览态（`activeSector === null`）：5 颗按实体体量缩放的星区主行星绕中心太阳公转，附带真实子项卫星群与引力丝线；
 * 2. 星区下钻稳态星图（`activeSector !== null`）：通过 `orbitLayout.ts` 严格按每层硬容量分配多环轨道，
 *    经 22 轮 AABB 标签碰撞松弛实现零重叠展示，超容节点自动收纳至左下角目录浮层；支持平移/缩放、悬停高亮关联星群、
 *    以及右侧滑出检查器（支持直接修改项目默认主分支、任务归属产品线与节点轨道层级并持久化）。
 *
 * Props / Emits 契约：
 * - `snapshot` / `config`：由 `App.vue` 下发最新拓扑快照与星轨配置；
 * - `open-task` / `navigate`：点击检查器主动作按节点类型路由至对应业务视图或设置页；
 * - `config-updated` / `refresh`：修改星轨层级、产品线或主分支后回传父级同步全局状态。
 */
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import {
  PhArrowLeft,
  PhArrowRight,
  PhArrowUpRight,
  PhArrowsClockwise,
  PhCompass,
  PhCpu,
  PhGitBranch,
  PhKanban,
  PhMagnifyingGlass,
  PhPause,
  PhPlanet,
  PhPlay,
  PhSlidersHorizontal,
  PhSquaresFour,
  PhTicket,
  PhX,
} from '@phosphor-icons/vue'
import { api } from '../api/client'
import type { AppConfig, OrbitEdge, OrbitNode, OrbitSnapshot } from '../types/models'
import {
  assignOrbitRings,
  countPinnedPerRing,
  extractSectorNodes,
  formatJoinedAtShort,
  getOrbitSectorConfig,
  normalizeOrbitConfig,
  pickProductLineJoinedAt,
  type OrbitSectorKey,
} from '../utils/orbitLayout'
import { useTheme } from '../utils/theme'

const { isDark } = useTheme()

const props = defineProps<{
  snapshot: OrbitSnapshot | null
  config?: AppConfig | null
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
  (e: 'config-updated', cfg: AppConfig): void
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
  baseAngleRad: number
  accentDark: string
  accentLight: string
  hasRing: boolean
}

const PORTALS: PortalSpec[] = [
  {
    id: 'tasks',
    eyebrow: 'ACTIVE TASKS',
    title: '活跃任务',
    baseAngleRad: -Math.PI / 2,
    accentDark: '#34d399',
    accentLight: '#059669',
    hasRing: true,
  },
  {
    id: 'products',
    eyebrow: 'PRODUCT LINES',
    title: '业务产品线',
    baseAngleRad: -Math.PI / 2 + (Math.PI * 2) / 5,
    accentDark: '#a78bfa',
    accentLight: '#7c3aed',
    hasRing: true,
  },
  {
    id: 'components',
    eyebrow: 'SYSTEM COMPONENTS',
    title: '系统组件',
    baseAngleRad: -Math.PI / 2 + (Math.PI * 4) / 5,
    accentDark: '#38bdf8',
    accentLight: '#0284c7',
    hasRing: false,
  },
  {
    id: 'repos',
    eyebrow: 'CODE REPOSITORIES',
    title: '代码仓库',
    baseAngleRad: -Math.PI / 2 + (Math.PI * 6) / 5,
    accentDark: '#60a5fa',
    accentLight: '#2563eb',
    hasRing: true,
  },
  {
    id: 'issues',
    eyebrow: 'EXTERNAL ISSUES',
    title: '外部工单',
    baseAngleRad: -Math.PI / 2 + (Math.PI * 8) / 5,
    accentDark: '#fbbf24',
    accentLight: '#d97706',
    hasRing: false,
  },
]

const PRODUCT_PALETTE_LIGHT = ['#2563eb', '#7c3aed', '#0d9488', '#d97706', '#e11d48', '#0284c7', '#4f46e5', '#059669']
const PRODUCT_PALETTE_DARK = ['#60a5fa', '#a78bfa', '#2dd4bf', '#fbbf24', '#f472b6', '#38bdf8', '#818cf8', '#34d399']

// --- 视图核心交互状态：星区下钻、悬停焦点、目录检索浮层与公转动画开关 ---
const activeSector = ref<SectorId | null>(null)
const hoveredPortal = ref<SectorId | null>(null)
const hoveredStarId = ref<string>('')
const selectedProductLine = ref<string>('')
const showCatalogOverlay = ref(false)
const catalogSearch = ref('')
const catalogOnlyOverflow = ref(false)
const isOrbitRunning = ref(true)

// Pan & Zoom for Steady-State Star Map
const mapPanX = ref(0)
const mapPanY = ref(0)
const mapZoom = ref(1)

// Slide-Over Inspector Drawer state
const selectedNodeId = ref<string>('')
const inspectorOpen = ref(false)
const projectMainBranchDraft = ref('')
const projectBranchCustomMode = ref(false)
const savingProjectBranch = ref(false)
const projectBranchHint = ref('')
const taskProductLineDraft = ref('')
const savingTaskProductLine = ref(false)
const taskProductLineHint = ref('')

// Canvas refs & viewport
const stageRef = ref<HTMLElement | null>(null)
const canvasRef = ref<HTMLCanvasElement | null>(null)
const stageW = ref(1280)
const stageH = ref(760)

// --- Data Extraction & Graph Indices ---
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

const edgeDegree = computed<Map<string, number>>(() => {
  const m = new Map<string, number>()
  for (const e of allEdges.value) {
    if (e.from_id) m.set(e.from_id, (m.get(e.from_id) || 0) + 1)
    if (e.to_id) m.set(e.to_id, (m.get(e.to_id) || 0) + 1)
  }
  return m
})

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

const idleRepoCount = computed<number>(() => Math.max(0, repoNodes.value.length - activeRepoNodes.value.length))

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

interface SectorCatalogItem {
  id: string
  label: string
  subtitle: string
  searchExtra: string
  tone: string
  ring: number // 1..N = on-orbit, 0 = overflow
  manual: boolean
  activeTag?: string
  node?: OrbitNode
  productName?: string
}

const sectorCatalogMeta = computed<{ eyebrow: string; title: string; placeholder: string }>(() => {
  switch (activeSector.value) {
    case 'tasks':
      return { eyebrow: 'ALL ACTIVE TASKS', title: '全部活跃任务', placeholder: '搜索任务名称、状态或产品线…' }
    case 'products':
      return { eyebrow: 'ALL PRODUCT LINES', title: '全部业务产品线', placeholder: '搜索产品线名称…' }
    case 'components':
      return { eyebrow: 'ALL SYSTEM COMPONENTS', title: '全部系统组件', placeholder: '搜索组件名称或状态…' }
    case 'issues':
      return { eyebrow: 'ALL EXTERNAL ISSUES', title: '全部外部工单', placeholder: '搜索工单编号、标题或产品线…' }
    case 'repos':
    default:
      return { eyebrow: 'ALL CODE REPOSITORIES', title: '全部代码仓库', placeholder: '搜索仓库名、分支或产品线…' }
  }
})

const sectorCatalogAll = computed<SectorCatalogItem[]>(() => {
  const sec = activeSector.value
  if (!sec) return []
  const cfg = getOrbitSectorConfig(props.config, sec)
  const plFilter = selectedProductLine.value

  if (sec === 'products') {
    const pls = productLineSummaries.value
    const assign = assignOrbitRings(
      pls.map((pl) => ({
        id: `pl:${pl.name}`,
        label: pl.name,
        joinedAt: pickProductLineJoinedAt([...pl.taskNodes, ...pl.repoNodes, ...pl.issueNodes], cfg.sort_order),
      })),
      cfg,
    )
    return pls
      .map((pl): SectorCatalogItem => {
        const a = assign.get(`pl:${pl.name}`) || { ring: 0, manual: false }
        return {
          id: `pl:${pl.name}`,
          label: pl.name,
          subtitle: `${pl.taskNodes.length} 任务 · ${pl.issueNodes.length} 工单 · ${pl.repoNodes.length} 仓库`,
          searchExtra: '',
          tone: pl.blockedCount > 0 ? 'danger' : pl.activeCount > 0 ? 'success' : 'primary',
          ring: a.ring,
          manual: a.manual,
          productName: pl.name,
        }
      })
      .sort((a, b) => {
        const ra = a.ring > 0 ? a.ring : 999
        const rb = b.ring > 0 ? b.ring : 999
        if (ra !== rb) return ra - rb
        return a.label.localeCompare(b.label, 'zh-CN')
      })
  }

  let nodes: OrbitNode[] = []
  if (sec === 'tasks') {
    nodes = plFilter ? taskNodes.value.filter((n) => (n.meta?.product_line || '未分组') === plFilter) : taskNodes.value
  } else if (sec === 'issues') {
    nodes = plFilter ? issueNodes.value.filter((n) => splitCSV(n.meta?.product_lines).includes(plFilter)) : issueNodes.value
  } else if (sec === 'repos') {
    nodes = plFilter ? repoNodes.value.filter((n) => splitCSV(n.meta?.product_lines).includes(plFilter)) : repoNodes.value
  } else if (sec === 'components') {
    nodes = sortedComponents.value
  }

  const assign = assignOrbitRings(
    nodes.map((n) => ({ id: n.id, label: n.label, joinedAt: n.meta?.joined_at })),
    cfg,
  )
  const linkedRepos = linkedRepoIds.value
  const linkedIssues = linkedIssueIds.value

  return nodes
    .map((n): SectorCatalogItem => {
      const a = assign.get(n.id) || { ring: 0, manual: false }
      let subtitle = n.subtitle || statusLabel(n.status)
      let activeTag = ''
      if (sec === 'repos') {
        subtitle = n.meta?.default_branch || n.subtitle || 'main'
        if (linkedRepos.has(n.id)) activeTag = '活跃绑定'
      } else if (sec === 'tasks') {
        subtitle = `${statusLabel(n.status)}${n.meta?.product_line ? ` · ${n.meta.product_line}` : ''}`
      } else if (sec === 'issues') {
        subtitle = `${n.meta?.state || statusLabel(n.status)}${n.subtitle ? ` · ${n.subtitle}` : ''}`
        if (linkedIssues.has(n.id)) activeTag = '已关联任务'
      } else if (sec === 'components') {
        subtitle = statusLabel(n.status)
      }
      return {
        id: n.id,
        label: n.label,
        subtitle,
        searchExtra: `${n.meta?.product_line || ''} ${n.meta?.product_lines || ''}`,
        tone: statusTone(n),
        ring: a.ring,
        manual: a.manual,
        activeTag,
        node: n,
      }
    })
    .sort((a, b) => {
      const ra = a.ring > 0 ? a.ring : 999
      const rb = b.ring > 0 ? b.ring : 999
      if (ra !== rb) return ra - rb
      return a.label.localeCompare(b.label, 'zh-CN')
    })
})

const sectorCatalogOverflowCount = computed<number>(() =>
  sectorCatalogAll.value.filter((item) => item.ring === 0).length,
)

const sectorCatalogItems = computed<SectorCatalogItem[]>(() => {
  const q = catalogSearch.value.trim().toLowerCase()
  let list = sectorCatalogAll.value
  if (catalogOnlyOverflow.value) {
    list = list.filter((item) => item.ring === 0)
  }
  if (q) {
    list = list.filter(
      (item) =>
        item.label.toLowerCase().includes(q) ||
        item.subtitle.toLowerCase().includes(q) ||
        item.searchExtra.toLowerCase().includes(q),
    )
  }
  return list
})

function openCatalogItem(item: SectorCatalogItem) {
  showCatalogOverlay.value = false
  if (item.productName) {
    focusProductLine(item.productName)
  } else if (item.node) {
    openNodeInspector(item.node)
  }
}

// --- Status & Tone Helpers ---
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

function toneHex(tone: string): [string, string] {
  if (tone === 'danger') return ['#fb7185', '#e11d48']
  if (tone === 'warning') return ['#fbbf24', '#d97706']
  if (tone === 'success') return ['#34d399', '#059669']
  if (tone === 'primary') return ['#60a5fa', '#2563eb']
  return ['#94a3b8', '#64748b']
}

function nodeLayerCaption(node: OrbitNode): string {
  if (node.kind === 'task') return '活跃任务'
  if (node.kind === 'issue') return '外部工单'
  if (node.kind === 'project') return '代码仓库'
  if (node.kind === 'component') return '系统组件'
  return '星轨节点'
}

function truncateText(s: string, maxChars: number): string {
  if (s.length <= maxChars) return s
  return s.slice(0, maxChars - 1) + '…'
}

// --- Universe Portal Metrics & Real Satellite Swarms ---
function portalVolume(id: SectorId): number {
  switch (id) {
    case 'tasks':
      return taskNodes.value.length
    case 'products':
      return productLineSummaries.value.length
    case 'components':
      return componentNodes.value.length
    case 'repos':
      return repoNodes.value.length
    case 'issues':
      return issueNodes.value.length
  }
}

/** 依据星区实体总量计算总览态行星半径（20px..33px 平方根缩放），使高体量星区在视觉上更具引力权重。 */
function portalRadius(id: SectorId): number {
  const n = portalVolume(id)
  return Math.round(20 + Math.min(13, Math.sqrt(Math.max(1, n)) * 2.4))
}

function portalSatelliteColors(id: SectorId, dark: boolean): string[] {
  switch (id) {
    case 'tasks':
      return taskNodes.value.slice(0, 14).map((n) => {
        const [cd, cl] = toneHex(statusTone(n))
        return dark ? cd : cl
      })
    case 'products':
      return productLineSummaries.value.slice(0, 10).map((pl) => (dark ? pl.accentDark : pl.accentLight))
    case 'components':
      return sortedComponents.value.slice(0, 15).map((n) => {
        const [cd, cl] = toneHex(statusTone(n))
        return dark ? cd : cl
      })
    case 'repos':
      return repoNodes.value.slice(0, 18).map((n) => {
        const act = linkedRepoIds.value.has(n.id)
        return act ? (dark ? '#38bdf8' : '#0284c7') : dark ? '#64748b' : '#94a3b8'
      })
    case 'issues':
      return issueNodes.value.slice(0, 12).map(() => (dark ? '#fbbf24' : '#d97706'))
  }
}

function portalCountText(id: SectorId): string {
  switch (id) {
    case 'tasks':
      return `${taskNodes.value.length} 项任务`
    case 'products':
      return `${productLineSummaries.value.length} 条产品线`
    case 'components':
      return degradedComponents.value.length > 0
        ? `${degradedComponents.value.length} 项异常 · 共 ${componentNodes.value.length}`
        : `${componentNodes.value.length} 项在线`
    case 'repos':
      return `${repoNodes.value.length} 个仓库`
    case 'issues':
      return `${issueNodes.value.length} 项工单`
  }
}

function portalPreviewText(id: SectorId): string {
  switch (id) {
    case 'tasks': {
      const inProg = taskNodes.value.filter((n) => n.status === 'in_progress').length
      const blocked = taskNodes.value.filter((n) => n.status === 'blocked').length
      return blocked > 0 ? `${inProg} 进行中 · ${blocked} 阻塞` : `${inProg} 进行中 · 点击进入稳态星图`
    }
    case 'products':
      return productLineSummaries.value.slice(0, 5).map((p) => p.name).join(' · ') || '暂无产品线'
    case 'components':
      return degradedComponents.value.length > 0
        ? `异常：${degradedComponents.value.map((c) => c.label).slice(0, 2).join('、')}`
        : '全部系统组件健康'
    case 'repos':
      return `${activeRepoNodes.value.length} 个活跃绑定 · ${idleRepoCount.value} 个待命`
    case 'issues':
      return issueNodes.value.slice(0, 4).map((n) => n.label).join(' · ') || '暂无待跟进工单'
  }
}

const sectorHeader = computed<{ eyebrow: string; title: string; hint: string }>(() => {
  const s = activeSector.value
  if (s === 'tasks') {
    const list = selectedProductLine.value
      ? taskNodes.value.filter((n) => (n.meta?.product_line || '未分组') === selectedProductLine.value)
      : taskNodes.value
    const inProg = list.filter((n) => n.status === 'in_progress').length
    const review = list.filter((n) => n.status === 'in_review' || n.status === 'review').length
    return {
      eyebrow: 'TASKS STAR MAP',
      title: `${list.length} 项活跃任务 · ${inProg} 进行中 · ${review} 待验收`,
      hint: '严格按每层容量与加入时间排布，超出总容量的任务收纳至左下角检索；悬停查看引力拓扑',
    }
  }
  if (s === 'products') {
    if (focusedProductSummary.value) {
      const fp = focusedProductSummary.value
      return {
        eyebrow: `PRODUCT SYSTEM · ${fp.name}`,
        title: `${fp.name} 业务星系 · ${fp.taskNodes.length} 任务 · ${fp.issueNodes.length} 工单 · ${fp.repoNodes.length} 仓库`,
        hint: '内环任务星 ↔ 外环工单 / 仓库星实时引力连线；悬停任一星球高亮完整影响面，点击查看详情',
      }
    }
    return {
      eyebrow: 'PRODUCT LINE CLUSTERS',
      title: `${productLineSummaries.value.length} 条业务产品线星团`,
      hint: '星体大小代表业务负载，星团间虚线表示共用代码仓库；点击任一产品线主星深入其引力拓扑',
    }
  }
  if (s === 'issues') {
    return {
      eyebrow: 'EXTERNAL ISSUES MAP',
      title: `${issueNodes.value.length} 项外部工单稳态星图`,
      hint: '严格按每层容量与加入时间排布，已关联任务保持引力连线；点击查看详情或跳转原工单',
    }
  }
  if (s === 'repos') {
    return {
      eyebrow: 'REPOSITORIES STAR MAP',
      title: `共 ${repoNodes.value.length} 个代码仓库 · 活跃关联 ${activeRepoNodes.value.length} 个`,
      hint: '严格按每层容量与加入时间排布，超出总容量的仓库收纳至左下角检索；星体大小代表活跃关联任务数',
    }
  }
  if (s === 'components') {
    const deg = degradedComponents.value.length
    return {
      eyebrow: 'SYSTEM TELEMETRY MAP',
      title: deg > 0 ? `${componentNodes.value.length} 项系统组件 · ${deg} 项异常警报` : `${componentNodes.value.length} 项系统组件 · 全部在线健康`,
      hint: '严格按每层容量与加入时间排布，异常组件红色脉冲提示；点击查看详情或跳转对应配置页',
    }
  }
  return { eyebrow: 'LAGRANGIAN', title: '星轨总览', hint: '' }
})

// =========================================================================
// 星区下钻稳态星图数据模型：按 `activeSector` 将快照节点转换为多环星球与引力连线
// =========================================================================
interface MapStar {
  id: string
  label: string
  sublabel: string
  ring: number // 0 = center star, 1..N = concentric rings (inner to outer)
  radius: number
  colorDark: string
  colorLight: string
  hasRing: boolean
  alert: boolean
  satColorsDark?: string[]
  satColorsLight?: string[]
  // Computed steady-state screen coordinates
  x: number
  y: number
  // Collision-relaxed label box
  lx: number
  ly: number
  lw: number
  lh: number
  leaderNeeded: boolean
  node?: OrbitNode
  productName?: string
}

interface MapLink {
  fromId: string
  toId: string
  kind: 'task_repo' | 'task_issue' | 'shared_repo' | 'telemetry'
  alert?: boolean
  caption?: string
}

interface SteadyMapData {
  centerLabel: string
  centerSub: string
  centerColorDark: string
  centerColorLight: string
  stars: MapStar[]
  links: MapLink[]
  ringCount?: number
  ring1Label?: string
  ring2Label?: string
  showAsteroidBelt?: boolean
  overflowCount?: number
  totalCount?: number
}

const steadyMapModel = computed<SteadyMapData | null>(() => {
  const s = activeSector.value
  if (!s) return null

  const degMap = edgeDegree.value
  const stars: MapStar[] = []
  const links: MapLink[] = []

  // --- 1. PRODUCT LINES: Level 1 (Clusters) & Level 2 (Specific Product Topology!) ---
  if (s === 'products') {
    if (focusedProductSummary.value) {
      const fp = focusedProductSummary.value
      const taskIdSet = new Set(fp.taskNodes.map((t) => t.id))
      const issueIdSet = new Set(fp.issueNodes.map((i) => i.id))
      const repoIdSet = new Set(fp.repoNodes.map((r) => r.id))

      for (const t of fp.taskNodes) {
        const [cd, cl] = toneHex(statusTone(t))
        const w = degMap.get(t.id) || 1
        stars.push({
          id: t.id,
          label: truncateText(t.label, 14),
          sublabel: statusLabel(t.status),
          ring: 1,
          radius: 13 + Math.min(8, w * 2),
          colorDark: cd,
          colorLight: cl,
          hasRing: t.status === 'in_progress' || t.status === 'blocked',
          alert: t.status === 'blocked',
          x: 0,
          y: 0,
          lx: 0,
          ly: 0,
          lw: 0,
          lh: 0,
          leaderNeeded: false,
          node: t,
        })
      }

      for (const iss of fp.issueNodes) {
        stars.push({
          id: iss.id,
          label: iss.label,
          sublabel: iss.meta?.state || statusLabel(iss.status),
          ring: 2,
          radius: 12,
          colorDark: '#fbbf24',
          colorLight: '#d97706',
          hasRing: false,
          alert: false,
          x: 0,
          y: 0,
          lx: 0,
          ly: 0,
          lw: 0,
          lh: 0,
          leaderNeeded: false,
          node: iss,
        })
      }

      for (const rep of fp.repoNodes) {
        const w = degMap.get(rep.id) || 1
        stars.push({
          id: rep.id,
          label: truncateText(rep.label, 16),
          sublabel: rep.meta?.default_branch || rep.subtitle || 'main',
          ring: 2,
          radius: 11 + Math.min(7, w * 2),
          colorDark: rep.status === 'dirty' ? '#fbbf24' : '#60a5fa',
          colorLight: rep.status === 'dirty' ? '#d97706' : '#2563eb',
          hasRing: w >= 2,
          alert: false,
          x: 0,
          y: 0,
          lx: 0,
          ly: 0,
          lw: 0,
          lh: 0,
          leaderNeeded: false,
          node: rep,
        })
      }

      // Real gravitational links between Tasks <-> Issues / Repos inside this product line!
      for (const e of allEdges.value) {
        if (e.kind === 'task_issue' && taskIdSet.has(e.from_id) && issueIdSet.has(e.to_id)) {
          links.push({ fromId: e.from_id, toId: e.to_id, kind: 'task_issue' })
        } else if (e.kind === 'task_project' && taskIdSet.has(e.from_id) && repoIdSet.has(e.to_id)) {
          links.push({ fromId: e.from_id, toId: e.to_id, kind: 'task_repo' })
        }
      }

      return {
        centerLabel: fp.name,
        centerSub: `${fp.taskNodes.length} 任务 · ${fp.repoNodes.length} 仓库`,
        centerColorDark: fp.accentDark,
        centerColorLight: fp.accentLight,
        stars,
        links,
        ring1Label: '内环 · 活跃任务',
        ring2Label: '外环 · 工单与关联仓库',
      }
    }

    // Level 1: All Product-Line Clusters + Cross-Product Shared-Repo Gravity Bridges
    const pls = productLineSummaries.value
    const plCfg = getOrbitSectorConfig(props.config, 'products')
    const plAssign = assignOrbitRings(
      pls.map((pl) => ({
        id: `pl:${pl.name}`,
        label: pl.name,
        joinedAt: pickProductLineJoinedAt([...pl.taskNodes, ...pl.repoNodes, ...pl.issueNodes], plCfg.sort_order),
      })),
      plCfg,
    )
    const onOrbitPlIds = new Set<string>()
    for (const pl of pls) {
      const assignedRing = plAssign.get(`pl:${pl.name}`)?.ring ?? 0
      if (assignedRing < 1) continue
      onOrbitPlIds.add(`pl:${pl.name}`)
      const weight = pl.taskNodes.length * 2 + pl.issueNodes.length + pl.repoNodes.length
      const satD = [
        ...pl.taskNodes.slice(0, 6).map((t) => toneHex(statusTone(t))[0]),
        ...pl.repoNodes.slice(0, 6).map(() => '#60a5fa'),
      ]
      const satL = [
        ...pl.taskNodes.slice(0, 6).map((t) => toneHex(statusTone(t))[1]),
        ...pl.repoNodes.slice(0, 6).map(() => '#2563eb'),
      ]
      stars.push({
        id: `pl:${pl.name}`,
        label: pl.name,
        sublabel: `${pl.taskNodes.length} 任务 · ${pl.issueNodes.length} 工单 · ${pl.repoNodes.length} 仓库`,
        ring: assignedRing,
        radius: 18 + Math.min(14, Math.sqrt(Math.max(1, weight)) * 3.4),
        colorDark: pl.accentDark,
        colorLight: pl.accentLight,
        hasRing: true,
        alert: pl.blockedCount > 0,
        satColorsDark: satD,
        satColorsLight: satL,
        x: 0,
        y: 0,
        lx: 0,
        ly: 0,
        lw: 0,
        lh: 0,
        leaderNeeded: false,
        productName: pl.name,
      })
    }

    // Detect shared repos across on-orbit product lines -> draw cross-galaxy gravity bridges!
    for (let i = 0; i < pls.length; i++) {
      if (!onOrbitPlIds.has(`pl:${pls[i].name}`)) continue
      const setA = new Set(pls[i].repoNodes.map((r) => r.id))
      for (let j = i + 1; j < pls.length; j++) {
        if (!onOrbitPlIds.has(`pl:${pls[j].name}`)) continue
        let shared = 0
        for (const r of pls[j].repoNodes) {
          if (setA.has(r.id)) shared++
        }
        if (shared > 0) {
          links.push({
            fromId: `pl:${pls[i].name}`,
            toId: `pl:${pls[j].name}`,
            kind: 'shared_repo',
            caption: `共用 ${shared} 仓`,
          })
        }
      }
    }

    const overflowCount = Math.max(0, pls.length - stars.length)
    return {
      centerLabel: '业务星域',
      centerSub: overflowCount > 0 ? `上轨 ${stars.length} / 共 ${pls.length}` : `${pls.length} 条产品线`,
      centerColorDark: '#a78bfa',
      centerColorLight: '#7c3aed',
      stars,
      links,
      ringCount: plCfg.ring_count,
      overflowCount,
      totalCount: pls.length,
    }
  }

  // --- 2. ACTIVE TASKS STAR MAP (User-Configurable Multi-Ring + Strict Capacity Hard Cap!) ---
  if (s === 'tasks') {
    const plFilter = selectedProductLine.value
    const list = plFilter
      ? taskNodes.value.filter((n) => (n.meta?.product_line || '未分组') === plFilter)
      : taskNodes.value

    const taskCfg = getOrbitSectorConfig(props.config, 'tasks')
    const taskAssign = assignOrbitRings(
      list.map((t) => ({ id: t.id, label: t.label, joinedAt: t.meta?.joined_at })),
      taskCfg,
    )

    for (const t of list) {
      const assignedRing = taskAssign.get(t.id)?.ring ?? 0
      if (assignedRing < 1) continue
      const [cd, cl] = toneHex(statusTone(t))
      const deg = degMap.get(t.id) || 0
      const satD: string[] = []
      const satL: string[] = []
      for (const e of allEdges.value) {
        if (e.from_id === t.id) {
          if (e.kind === 'task_issue') {
            satD.push('#fbbf24')
            satL.push('#d97706')
          } else if (e.kind === 'task_project') {
            satD.push('#60a5fa')
            satL.push('#2563eb')
          }
        }
      }
      stars.push({
        id: t.id,
        label: truncateText(t.label, 14),
        sublabel: `${statusLabel(t.status)}${t.meta?.product_line ? ` · ${t.meta.product_line}` : ''}`,
        ring: assignedRing,
        radius: 12 + Math.min(9, deg * 2),
        colorDark: cd,
        colorLight: cl,
        hasRing: deg > 0,
        alert: t.status === 'blocked',
        satColorsDark: satD.slice(0, 8),
        satColorsLight: satL.slice(0, 8),
        x: 0,
        y: 0,
        lx: 0,
        ly: 0,
        lw: 0,
        lh: 0,
        leaderNeeded: false,
        node: t,
      })
    }

    // Draw subtle shared-repo gravity arcs between tasks that touch the same repository!
    const reposByTask = new Map<string, Set<string>>()
    for (const e of allEdges.value) {
      if (e.kind === 'task_project') {
        if (!reposByTask.has(e.from_id)) reposByTask.set(e.from_id, new Set())
        reposByTask.get(e.from_id)!.add(e.to_id)
      }
    }
    const visibleIds = stars.map((st) => st.id)
    for (let i = 0; i < visibleIds.length; i++) {
      const rA = reposByTask.get(visibleIds[i])
      if (!rA || rA.size === 0) continue
      for (let j = i + 1; j < visibleIds.length; j++) {
        const rB = reposByTask.get(visibleIds[j])
        if (!rB) continue
        let common = 0
        rA.forEach((rid) => {
          if (rB.has(rid)) common++
        })
        if (common > 0) {
          links.push({
            fromId: visibleIds[i],
            toId: visibleIds[j],
            kind: 'shared_repo',
            caption: `同仓 ×${common}`,
          })
        }
      }
    }

    const overflowCount = Math.max(0, list.length - stars.length)
    return {
      centerLabel: plFilter || '活跃任务',
      centerSub: overflowCount > 0 ? `上轨 ${stars.length} / 共 ${list.length}` : `${list.length} 项`,
      centerColorDark: '#34d399',
      centerColorLight: '#059669',
      stars,
      links,
      ringCount: taskCfg.ring_count,
      overflowCount,
      totalCount: list.length,
    }
  }

  // --- 3. EXTERNAL ISSUES STAR MAP ---
  if (s === 'issues') {
    const plFilter = selectedProductLine.value
    const list = plFilter
      ? issueNodes.value.filter((n) => splitCSV(n.meta?.product_lines).includes(plFilter))
      : issueNodes.value

    const issCfg = getOrbitSectorConfig(props.config, 'issues')
    const issAssign = assignOrbitRings(
      list.map((iss) => ({ id: iss.id, label: iss.label, joinedAt: iss.meta?.joined_at })),
      issCfg,
    )

    const linkedTaskNodes = new Map<string, OrbitNode>()
    let onOrbitIssues = 0
    for (const iss of list) {
      const assignedRing = issAssign.get(iss.id)?.ring ?? 0
      if (assignedRing < 1) continue
      onOrbitIssues++
      const bound = linkedIssueIds.value.has(iss.id)
      stars.push({
        id: iss.id,
        label: iss.label,
        sublabel: `${iss.meta?.state || statusLabel(iss.status)}${iss.subtitle ? ` · ${truncateText(iss.subtitle, 10)}` : ''}`,
        ring: assignedRing,
        radius: bound ? 15 : 13,
        colorDark: '#fbbf24',
        colorLight: '#d97706',
        hasRing: bound,
        alert: false,
        x: 0,
        y: 0,
        lx: 0,
        ly: 0,
        lw: 0,
        lh: 0,
        leaderNeeded: false,
        node: iss,
      })
      for (const e of allEdges.value) {
        if (e.kind === 'task_issue' && e.to_id === iss.id) {
          const tn = nodeById.value.get(e.from_id)
          if (tn) {
            linkedTaskNodes.set(tn.id, tn)
            links.push({ fromId: tn.id, toId: iss.id, kind: 'task_issue' })
          }
        }
      }
    }
    const outerTaskRing = Math.max(1, issCfg.ring_count)
    linkedTaskNodes.forEach((tn) => {
      const [cd, cl] = toneHex(statusTone(tn))
      stars.push({
        id: tn.id,
        label: truncateText(tn.label, 12),
        sublabel: `关联任务 · ${statusLabel(tn.status)}`,
        ring: outerTaskRing,
        radius: 12,
        colorDark: cd,
        colorLight: cl,
        hasRing: false,
        alert: tn.status === 'blocked',
        x: 0,
        y: 0,
        lx: 0,
        ly: 0,
        lw: 0,
        lh: 0,
        leaderNeeded: false,
        node: tn,
      })
    })

    const overflowCount = Math.max(0, list.length - onOrbitIssues)
    return {
      centerLabel: plFilter || '外部工单',
      centerSub: overflowCount > 0 ? `上轨 ${onOrbitIssues} / 共 ${list.length}` : `${list.length} 项`,
      centerColorDark: '#fbbf24',
      centerColorLight: '#d97706',
      stars,
      links,
      ringCount: issCfg.ring_count,
      overflowCount,
      totalCount: list.length,
    }
  }

  // --- 4. CODE REPOSITORIES STAR MAP (Strict Hard-Cap Multi-Ring + Overflow in Catalog) ---
  if (s === 'repos') {
    const plFilter = selectedProductLine.value
    const list = plFilter
      ? repoNodes.value.filter((n) => splitCSV(n.meta?.product_lines).includes(plFilter))
      : repoNodes.value

    const repoCfg = getOrbitSectorConfig(props.config, 'repos')
    const repoAssign = assignOrbitRings(
      list.map((rep) => ({ id: rep.id, label: rep.label, joinedAt: rep.meta?.joined_at })),
      repoCfg,
    )

    for (const rep of list) {
      const assignedRing = repoAssign.get(rep.id)?.ring ?? 0
      if (assignedRing < 1) continue
      const deg = degMap.get(rep.id) || 0
      stars.push({
        id: rep.id,
        label: truncateText(rep.label, 16),
        sublabel: `${rep.meta?.default_branch || rep.subtitle || 'main'}${deg > 0 ? ` · ${deg} 任务` : ''}`,
        ring: assignedRing,
        radius: 11 + Math.min(10, deg * 3),
        colorDark: rep.status === 'dirty' ? '#fbbf24' : '#60a5fa',
        colorLight: rep.status === 'dirty' ? '#d97706' : '#2563eb',
        hasRing: deg >= 2,
        alert: false,
        x: 0,
        y: 0,
        lx: 0,
        ly: 0,
        lw: 0,
        lh: 0,
        leaderNeeded: false,
        node: rep,
      })
    }

    const overflowCount = Math.max(0, list.length - stars.length)
    return {
      centerLabel: plFilter || '代码仓库',
      centerSub: overflowCount > 0 ? `上轨 ${stars.length} / 共 ${list.length}` : `共 ${list.length} 个`,
      centerColorDark: '#60a5fa',
      centerColorLight: '#2563eb',
      stars,
      links,
      ringCount: repoCfg.ring_count,
      overflowCount,
      totalCount: list.length,
    }
  }

  // --- 5. SYSTEM COMPONENTS TELEMETRY STAR MAP ---
  if (s === 'components') {
    const list = sortedComponents.value
    const compCfg = getOrbitSectorConfig(props.config, 'components')
    const compAssign = assignOrbitRings(
      list.map((c) => ({ id: c.id, label: c.label, joinedAt: c.meta?.joined_at })),
      compCfg,
    )

    for (const c of list) {
      const assignedRing = compAssign.get(c.id)?.ring ?? 0
      if (assignedRing < 1) continue
      const [cd, cl] = toneHex(statusTone(c))
      const isAlert = c.status === 'degraded' || c.status === 'offline'
      stars.push({
        id: c.id,
        label: truncateText(c.label, 14),
        sublabel: statusLabel(c.status),
        ring: assignedRing,
        radius: isAlert ? 18 : 11.5,
        colorDark: cd,
        colorLight: cl,
        hasRing: isAlert,
        alert: isAlert,
        x: 0,
        y: 0,
        lx: 0,
        ly: 0,
        lw: 0,
        lh: 0,
        leaderNeeded: false,
        node: c,
      })
      links.push({ fromId: '__core__', toId: c.id, kind: 'telemetry', alert: isAlert })
    }

    const overflowCount = Math.max(0, list.length - stars.length)
    return {
      centerLabel: '系统核心',
      centerSub:
        degradedComponents.value.length > 0
          ? `${degradedComponents.value.length} 项异常${overflowCount > 0 ? ` · 上轨 ${stars.length}/${list.length}` : ''}`
          : overflowCount > 0
            ? `上轨 ${stars.length} / 共 ${list.length}`
            : '全部健康',
      centerColorDark: degradedComponents.value.length > 0 ? '#fb7185' : '#38bdf8',
      centerColorLight: degradedComponents.value.length > 0 ? '#e11d48' : '#0284c7',
      stars,
      links,
      ringCount: compCfg.ring_count,
      overflowCount,
      totalCount: list.length,
    }
  }

  return null
})

// --- Actions ---
function resetMapCamera() {
  mapPanX.value = 0
  mapPanY.value = 0
  mapZoom.value = 1
}

function enterSector(id: SectorId) {
  activeSector.value = id
  hoveredPortal.value = null
  hoveredStarId.value = ''
  selectedProductLine.value = ''
  showCatalogOverlay.value = false
  catalogSearch.value = ''
  catalogOnlyOverflow.value = false
  resetMapCamera()
}

function backToUniverse() {
  activeSector.value = null
  hoveredPortal.value = null
  hoveredStarId.value = ''
  selectedProductLine.value = ''
  showCatalogOverlay.value = false
  inspectorOpen.value = false
  selectedNodeId.value = ''
  resetMapCamera()
}

function focusProductLine(name: string) {
  activeSector.value = 'products'
  selectedProductLine.value = name
  hoveredStarId.value = ''
  showCatalogOverlay.value = false
  resetMapCamera()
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

/** 将检查器中选中的任意星轨节点解析为目标业务视图路由及次级设置跳转入口。 */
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

const selectedProjectBranches = computed<string[]>(() => {
  const set = new Set<string>()
  const def = (selectedNode.value?.meta?.default_branch || selectedNode.value?.subtitle || '').trim()
  if (def) set.add(def)
  for (const s of splitCSV(selectedNode.value?.meta?.branches)) set.add(s)
  return Array.from(set)
})

const savingNodeRing = ref(false)
const nodeRingDraft = ref<number>(0) // 0 = auto, 1..N = pinned ring
const nodeRingHint = ref('')

const selectedNodeSector = computed<OrbitSectorKey | null>(() => {
  const n = selectedNode.value
  if (!n) return null
  if (n.ring === 1) return 'tasks'
  if (n.ring === 2) return 'issues'
  if (n.ring === 3) return 'repos'
  if (n.ring === 4) return 'components'
  return null
})

const selectedNodeSectorConfig = computed(() =>
  selectedNodeSector.value ? getOrbitSectorConfig(props.config, selectedNodeSector.value) : null,
)

const selectedNodeSectorEntries = computed(() => {
  const sec = selectedNodeSector.value
  const cfg = selectedNodeSectorConfig.value
  if (!sec || !cfg) return []
  return extractSectorNodes(props.snapshot, sec, cfg.sort_order)
})

const selectedNodeSectorPinnedCounts = computed<number[]>(() => {
  const cfg = selectedNodeSectorConfig.value
  const node = selectedNode.value
  if (!cfg) return []
  return countPinnedPerRing(
    selectedNodeSectorEntries.value.map((n) => n.id),
    cfg,
    node?.id,
  )
})

const selectedNodeCurrentAssignment = computed(() => {
  const node = selectedNode.value
  const cfg = selectedNodeSectorConfig.value
  if (!node || !cfg) return null
  return assignOrbitRings(selectedNodeSectorEntries.value, cfg).get(node.id) || null
})

function isDrawerRingPinFull(ring: number): boolean {
  const cfg = selectedNodeSectorConfig.value
  if (!cfg) return false
  const cap = cfg.ring_capacities[ring - 1] ?? 1
  return (selectedNodeSectorPinnedCounts.value[ring] || 0) >= cap
}

watch(
  [selectedNode, () => props.config?.orbit],
  ([node]) => {
    projectBranchHint.value = ''
    projectBranchCustomMode.value = false
    taskProductLineHint.value = ''
    nodeRingHint.value = ''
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
    const sec = selectedNodeSector.value
    if (node && sec) {
      const cfg = getOrbitSectorConfig(props.config, sec)
      nodeRingDraft.value = cfg.node_rings[node.id] || 0
    } else {
      nodeRingDraft.value = 0
    }
  },
  { immediate: true },
)

/** 持久化当前节点的手工轨道层级绑定（`0` 恢复自动排布，`1..N` 固定至指定环，保存前校验目标环固定数不超硬容量）。 */
async function saveOrbitNodeRing() {
  const node = selectedNode.value
  const sec = selectedNodeSector.value
  if (!node || !sec) return
  savingNodeRing.value = true
  nodeRingHint.value = ''
  try {
    const nextOrbit = normalizeOrbitConfig(props.config?.orbit)
    const sc = nextOrbit.sectors[sec]
    const nextMap = { ...sc.node_rings }
    const val = Math.floor(Number(nodeRingDraft.value))
    if (val >= 1 && val <= sc.ring_count) {
      const ids = extractSectorNodes(props.snapshot, sec, sc.sort_order).map((n) => n.id)
      const pinnedCounts = countPinnedPerRing(ids, sc, node.id)
      const cap = sc.ring_capacities[val - 1] ?? 1
      if ((pinnedCounts[val] || 0) >= cap) {
        nodeRingHint.value = `第 ${val} 层手动固定已达上限（${cap}/${cap}），请先调大该层容量或释放其他节点`
        savingNodeRing.value = false
        return
      }
      nextMap[node.id] = val
    } else {
      delete nextMap[node.id]
    }
    nextOrbit.sectors[sec] = { ...sc, node_rings: nextMap }
    const updated = await api.updateSystemConfig({ orbit: nextOrbit })
    emit('config-updated', updated)
    nodeRingHint.value = val >= 1 ? `已固定至第 ${val} 层` : '已恢复按加入时间自动排布'
  } catch (err) {
    nodeRingHint.value = err instanceof Error ? err.message : '保存失败'
  } finally {
    savingNodeRing.value = false
  }
}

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
// Canvas 3D 天体渲染引擎：
// 1) 宇宙总览态：3D 透视 5 星区公转星系 + 深度排序 + 卫星群
// 2) 星区下钻态：稳态多环星图 + 22 轮 AABB 标签防重叠松弛 + 引力拓扑连线
// =========================================================================
interface Vec3 {
  x: number
  y: number
  z: number
}

interface DustParticle {
  x: number
  y: number
  z: number
  size: number
  alpha: number
  tint: number
  phase: number
  spinSpeed: number
}

interface HitTarget {
  x: number
  y: number
  r: number
  kind: 'portal' | 'star' | 'asteroid_belt'
  portalId?: SectorId
  star?: MapStar
}

const DUST_COUNT = 2600
let dustParticles: DustParticle[] = []
let planetDots: Vec3[] = []
let darkSprites: HTMLCanvasElement[] = []
let lightSprites: HTMLCanvasElement[] = []
let hitTargets: HitTarget[] = []

let rafId: number | null = null
let lastTs = 0
let elapsed = 0
let universeOrbitPhase = 0
let speedFactor = 1
let spotlightMix = 0
let dpr = 1

let isPanning = false
let panMoved = false
let panStartX = 0
let panStartY = 0
let panInitX = 0
let panInitY = 0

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
        ['rgba(248,250,252,1)', 'rgba(219,234,254,0.72)', 'rgba(147,197,253,0)'],
        ['rgba(147,197,253,1)', 'rgba(59,130,246,0.72)', 'rgba(37,99,235,0)'],
        ['rgba(125,211,252,1)', 'rgba(14,165,233,0.66)', 'rgba(2,132,199,0)'],
        ['rgba(196,181,253,1)', 'rgba(139,92,246,0.60)', 'rgba(109,40,217,0)'],
        ['rgba(249,168,212,0.92)', 'rgba(192,132,252,0.50)', 'rgba(147,51,234,0)'],
      ]
    : [
        ['rgba(29,78,216,0.92)', 'rgba(37,99,235,0.46)', 'rgba(37,99,235,0)'],
        ['rgba(37,99,235,0.88)', 'rgba(59,130,246,0.42)', 'rgba(59,130,246,0)'],
        ['rgba(2,132,199,0.86)', 'rgba(14,165,233,0.38)', 'rgba(14,165,233,0)'],
        ['rgba(79,70,229,0.86)', 'rgba(124,58,237,0.36)', 'rgba(124,58,237,0)'],
        ['rgba(126,34,206,0.78)', 'rgba(168,85,247,0.30)', 'rgba(147,51,234,0)'],
      ]

  return palettes.map(([c0, c1, c2]) => {
    const sz = 28
    const off = document.createElement('canvas')
    off.width = sz
    off.height = sz
    const g = off.getContext('2d')!
    const grad = g.createRadialGradient(sz / 2, sz / 2, 0, sz / 2, sz / 2, sz / 2)
    grad.addColorStop(0, c0)
    grad.addColorStop(0.36, c1)
    grad.addColorStop(1, c2)
    g.fillStyle = grad
    g.fillRect(0, 0, sz, sz)
    return off
  })
}

function initDust() {
  const rand = seededRand(20261207)
  dustParticles = []
  for (let i = 0; i < DUST_COUNT; i++) {
    const f = i / DUST_COUNT
    let x = 0
    let y = 0
    let z = 0
    if (f < 0.2) {
      const r = Math.pow(rand(), 1.45) * 0.24
      const a = rand() * Math.PI * 2
      x = Math.cos(a) * r
      z = Math.sin(a) * r
      y = (rand() - 0.5) * 0.06
    } else if (f < 0.8) {
      const arm = i % 3
      const t = Math.pow(rand(), 0.78)
      const r = 0.22 + t * 0.82
      const a = (arm * Math.PI * 2) / 3 + r * 4.8 + (rand() - 0.5) * (0.36 + r * 0.34)
      const ridge = Math.sin(r * 17) * 0.04
      x = Math.cos(a) * (r + ridge)
      z = Math.sin(a) * (r + ridge)
      y = (rand() - 0.5) * (0.075 + 0.055 * (1 - t))
    } else {
      const r = 0.52 + rand() * 0.68
      const a = rand() * Math.PI * 2
      x = Math.cos(a) * r
      z = Math.sin(a) * r
      y = (rand() - 0.5) * 0.18
    }
    const dist = Math.hypot(x, z)
    let tint = 1
    if (dist < 0.26) tint = rand() < 0.55 ? 0 : 1
    else if (dist < 0.62) tint = rand() < 0.5 ? 1 : 2
    else if (dist < 0.92) tint = rand() < 0.55 ? 3 : 2
    else tint = rand() < 0.6 ? 4 : 3

    dustParticles.push({
      x,
      y,
      z,
      size: dist < 0.26 ? 1.6 + rand() * 2.1 : 1.25 + rand() * 2.2,
      alpha: 0.34 + rand() * 0.6,
      tint,
      phase: rand() * Math.PI * 2,
      spinSpeed: 0.035 + (1 - Math.min(dist, 1)) * 0.05,
    })
  }

  planetDots = []
  for (let i = 0; i < 72; i++) {
    const phi = Math.acos(1 - 2 * ((i + 0.5) / 72))
    const theta = Math.PI * (1 + Math.sqrt(5)) * i
    planetDots.push({
      x: Math.sin(phi) * Math.cos(theta),
      y: Math.cos(phi),
      z: Math.sin(phi) * Math.sin(theta),
    })
  }
}

/** 简易 3D 欧拉角（yaw/pitch）透视投影，将归一化球/盘面坐标映射至 Canvas 2D 屏幕坐标与深度值（用于画家算法排序）。 */
function project3D(x: number, y: number, z: number, cx: number, cy: number, scale: number, pitch: number, yaw: number) {
  const ca = Math.cos(yaw)
  const sa = Math.sin(yaw)
  const rx = x * ca - z * sa
  const rz = x * sa + z * ca
  const cp = Math.cos(pitch)
  const sp = Math.sin(pitch)
  const py = y * cp - rz * sp
  const pz = y * sp + rz * cp
  const fov = 3.25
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
  alert: boolean,
  spin: number,
  dark: boolean,
  satColors?: string[],
) {
  ctx.save()
  const baseA = dim ? 0.2 : 1
  ctx.globalAlpha = baseA

  // Alert radar pulse ring for blocked / degraded stars
  if (alert && !dim) {
    const pulse = (elapsed * 0.85) % 1
    ctx.beginPath()
    ctx.arc(x, y, radius + 6 + pulse * 26, 0, Math.PI * 2)
    ctx.strokeStyle = dark ? '#fb7185' : '#e11d48'
    ctx.globalAlpha = (1 - pulse) * 0.55
    ctx.lineWidth = 1.6
    ctx.stroke()
    ctx.globalAlpha = baseA
  }

  // Rich volumetric atmospheric halo
  const haloR = radius * (emph ? 2.9 : 2.15)
  const halo = ctx.createRadialGradient(x, y, 0, x, y, haloR)
  halo.addColorStop(0, color + (dark ? '68' : '38'))
  halo.addColorStop(0.48, color + (dark ? '24' : '16'))
  halo.addColorStop(1, color + '00')
  ctx.fillStyle = halo
  ctx.beginPath()
  ctx.arc(x, y, haloR, 0, Math.PI * 2)
  ctx.fill()

  // Back half of tilted planetary ring
  if (hasRing) {
    ctx.save()
    ctx.translate(x, y)
    ctx.rotate(-0.3)
    ctx.beginPath()
    ctx.ellipse(0, 0, radius * 1.92, radius * 0.54, 0, Math.PI, Math.PI * 2)
    ctx.strokeStyle = color
    ctx.globalAlpha = baseA * (emph ? 0.82 : dark ? 0.44 : 0.52)
    ctx.lineWidth = emph ? 1.7 : 1.15
    ctx.stroke()
    ctx.restore()
  }

  // Translucent luminous celestial body (zero harsh black rim!)
  const cg = ctx.createRadialGradient(x - radius * 0.25, y - radius * 0.25, 0, x, y, radius)
  cg.addColorStop(0, dark ? '#ffffffdd' : '#ffffffeb')
  cg.addColorStop(0.38, color + (dark ? 'bb' : 'd6'))
  cg.addColorStop(1, color + (dark ? '2c' : '64'))
  ctx.fillStyle = cg
  ctx.beginPath()
  ctx.arc(x, y, radius * 0.88, 0, Math.PI * 2)
  ctx.fill()

  // Subtle crisp outer rim in light mode so planets look substantial and never washed out
  if (!dark) {
    ctx.beginPath()
    ctx.arc(x, y, radius * 0.88, 0, Math.PI * 2)
    ctx.strokeStyle = color + '66'
    ctx.lineWidth = 1
    ctx.stroke()
  }

  // 3D Rotating surface micro-particles
  const cosS = Math.cos(spin)
  const sinS = Math.sin(spin)
  for (let i = 0; i < planetDots.length; i++) {
    const d = planetDots[i]
    const rx = d.x * cosS - d.z * sinS
    const rz = d.x * sinS + d.z * cosS
    if (rz < -0.1) continue
    ctx.globalAlpha = (0.35 + 0.65 * Math.max(0, rz)) * baseA
    ctx.fillStyle = rz > 0.68 && dark ? '#ffffff' : color
    ctx.beginPath()
    ctx.arc(x + rx * radius, y + d.y * radius, radius > 16 ? 1.45 : 1.05, 0, Math.PI * 2)
    ctx.fill()
  }

  // Front half of tilted planetary ring
  if (hasRing) {
    ctx.save()
    ctx.translate(x, y)
    ctx.rotate(-0.3)
    ctx.beginPath()
    ctx.ellipse(0, 0, radius * 1.92, radius * 0.54, 0, 0, Math.PI)
    ctx.strokeStyle = color
    ctx.globalAlpha = baseA * (emph ? 0.94 : dark ? 0.62 : 0.68)
    ctx.lineWidth = emph ? 1.85 : 1.25
    ctx.stroke()
    ctx.restore()
  }

  // Real orbiting micro-satellite swarm (encodes actual child items around main planets / tasks!)
  if (satColors && satColors.length > 0) {
    const satOrbitR = radius * (emph ? 1.85 : 1.62) + 8
    // Subtle micro-orbit hairline
    ctx.beginPath()
    ctx.ellipse(x, y, satOrbitR, satOrbitR * 0.56, -0.22, 0, Math.PI * 2)
    ctx.strokeStyle = color
    ctx.globalAlpha = baseA * (emph ? 0.34 : 0.16)
    ctx.lineWidth = 0.85
    ctx.stroke()

    const cosTilt = Math.cos(-0.22)
    const sinTilt = Math.sin(-0.22)
    for (let i = 0; i < satColors.length; i++) {
      const a = (i / satColors.length) * Math.PI * 2 + spin * 0.72
      const lx = Math.cos(a) * satOrbitR
      const ly = Math.sin(a) * satOrbitR * 0.56
      const sx = x + lx * cosTilt - ly * sinTilt
      const sy = y + lx * sinTilt + ly * cosTilt
      ctx.globalAlpha = baseA * (emph ? 0.95 : 0.8)
      ctx.fillStyle = satColors[i]
      ctx.beginPath()
      ctx.arc(sx, sy, radius >= 22 ? 2.7 : 2.1, 0, Math.PI * 2)
      ctx.fill()
    }
  }

  ctx.restore()
}

/** 根据视口可用区域（扣除右侧检查器抽屉与顶底安全区）及缩放系数计算各同心椭圆轨道半轴 `(rx, ry)`。 */
function computeSteadyRingRadii(
  data: SteadyMapData,
  w: number,
  h: number,
): { ringRadii: Map<number, { rx: number; ry: number }>; maxRing: number; availW: number; availH: number } {
  const availW = Math.max(320, (w - (inspectorOpen.value ? 340 : 0)) * 0.86)
  const availH = Math.max(340, (h - 190) * 0.86)
  const zoom = mapZoom.value

  let highestStarRing = 1
  for (const st of data.stars) {
    if (st.ring > highestStarRing) highestStarRing = st.ring
  }
  const maxRing = Math.max(highestStarRing, data.ringCount || 1)
  const ringRadii = new Map<number, { rx: number; ry: number }>()

  if (maxRing === 1) {
    ringRadii.set(1, { rx: availW * 0.37 * zoom, ry: availH * 0.38 * zoom })
  } else {
    const innerFracX = maxRing >= 4 ? 0.16 : maxRing === 3 ? 0.20 : 0.25
    const innerFracY = maxRing >= 4 ? 0.17 : maxRing === 3 ? 0.21 : 0.27
    const outerFracX = 0.46
    const outerFracY = 0.45
    for (let r = 1; r <= maxRing; r++) {
      const t = (r - 1) / (maxRing - 1)
      ringRadii.set(r, {
        rx: (innerFracX + (outerFracX - innerFracX) * t) * availW * zoom,
        ry: (innerFracY + (outerFracY - innerFracY) * t) * availH * zoom,
      })
    }
  }
  return { ringRadii, maxRing, availW, availH }
}

/**
 * 稳态星图布局与 22 轮迭代式 AABB 碰撞松弛求解器：
 * 1. 按极坐标将各环星球均匀分布到同心椭圆上（偶数环交错半步相位角以错开视线）；
 * 2. 逐轮排斥「标签-标签」「标签-星球圆盘」「标签-中心恒星」并钳制在安全视口边界内，确保标签零重叠；
 * 3. 若标签被推离星球超过阈值，标记 `leaderNeeded` 绘制细指引线维持归属清晰。
 */
function layoutSteadyStars(
  ctx: CanvasRenderingContext2D,
  data: SteadyMapData,
  w: number,
  h: number,
  cx: number,
  cy: number,
) {
  const stars = data.stars
  if (stars.length === 0) return

  const { ringRadii, maxRing } = computeSteadyRingRadii(data, w, h)
  const firstRing = ringRadii.get(1) || { rx: 140, ry: 120 }

  for (let r = 1; r <= maxRing; r++) {
    const bucket = stars.filter((s) => s.ring === r)
    if (bucket.length === 0) continue
    const geom = ringRadii.get(r) || firstRing
    const phaseOffset = r % 2 === 0 ? Math.PI / bucket.length : 0
    bucket.forEach((st, idx) => {
      const a = (idx / Math.max(1, bucket.length)) * Math.PI * 2 - Math.PI / 2 + phaseOffset
      st.x = cx + Math.cos(a) * geom.rx
      st.y = cy + Math.sin(a) * geom.ry
    })
  }

  // Measure crisp label boxes & initialize outward from center
  ctx.font = '600 12.5px -apple-system, BlinkMacSystemFont, "PingFang SC", sans-serif'
  for (const st of stars) {
    const w1 = ctx.measureText(st.label).width
    ctx.font = '500 11px -apple-system, BlinkMacSystemFont, "PingFang SC", sans-serif'
    const w2 = st.sublabel ? ctx.measureText(st.sublabel).width : 0
    ctx.font = '600 12.5px -apple-system, BlinkMacSystemFont, "PingFang SC", sans-serif'
    st.lw = Math.max(w1, w2) + 14
    st.lh = st.sublabel ? 34 : 20

    const dx = st.x - cx
    const dy = st.y - cy
    const dist = Math.hypot(dx, dy) || 1
    // Default label cleanly below planet (or slightly outward near top)
    if (dy < -firstRing.ry * 0.65 && Math.abs(dx) < firstRing.rx * 0.6) {
      st.lx = st.x
      st.ly = st.y - st.radius - st.lh * 0.5 - 10
    } else {
      st.lx = st.x + (dx / dist) * (st.radius * 0.35)
      st.ly = st.y + st.radius + st.lh * 0.5 + 10
    }
    st.leaderNeeded = false
  }

  // Safe viewport margins (below top header/filter pills, above bottom dock)
  const minY = 128
  const maxY = h - 88
  const minX = 16
  const maxX = w - (inspectorOpen.value ? 372 : 16)

  // 22-pass AABB collision solver: label-vs-label + label-vs-planet + label-vs-core + viewport clamp
  const padX = 8
  const padY = 6
  for (let iter = 0; iter < 22; iter++) {
    // Label vs Label
    for (let i = 0; i < stars.length; i++) {
      const a = stars[i]
      for (let j = i + 1; j < stars.length; j++) {
        const b = stars[j]
        const ox = (a.lw + b.lw) * 0.5 + padX - Math.abs(a.lx - b.lx)
        const oy = (a.lh + b.lh) * 0.5 + padY - Math.abs(a.ly - b.ly)
        if (ox > 0 && oy > 0) {
          if (oy <= ox) {
            const dir = a.ly <= b.ly ? -1 : 1
            const push = oy * 0.52
            a.ly += dir * push
            b.ly -= dir * push
          } else {
            const dir = a.lx <= b.lx ? -1 : 1
            const push = ox * 0.52
            a.lx += dir * push
            b.lx -= dir * push
          }
        }
      }
    }

    // Label vs all Planet discs & Center Core
    for (const a of stars) {
      for (const b of stars) {
        const halfW = a.lw * 0.5 + b.radius + 6
        const halfH = a.lh * 0.5 + b.radius + 6
        const ox = halfW - Math.abs(a.lx - b.x)
        const oy = halfH - Math.abs(a.ly - b.y)
        if (ox > 0 && oy > 0) {
          if (oy <= ox) {
            a.ly += (a.ly >= b.y ? 1 : -1) * oy
          } else {
            a.lx += (a.lx >= b.x ? 1 : -1) * ox
          }
        }
      }
      // Avoid Center Star Core
      const coreHW = a.lw * 0.5 + 48
      const coreHH = a.lh * 0.5 + 44
      const cox = coreHW - Math.abs(a.lx - cx)
      const coy = coreHH - Math.abs(a.ly - cy)
      if (cox > 0 && coy > 0) {
        if (coy <= cox) a.ly += (a.ly >= cy ? 1 : -1) * coy
        else a.lx += (a.lx >= cx ? 1 : -1) * cox
      }

      // Clamp inside safe viewport bounds
      a.lx = Math.max(minX + a.lw * 0.5, Math.min(maxX - a.lw * 0.5, a.lx))
      a.ly = Math.max(minY + a.lh * 0.5, Math.min(maxY - a.lh * 0.5, a.ly))
    }
  }

  for (const st of stars) {
    const gap = Math.hypot(st.lx - st.x, st.ly - st.y) - st.radius - st.lh * 0.5
    st.leaderNeeded = gap > 14
  }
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

  // Smooth orbital deceleration on hover in Universe mode
  const targetSpd = !isOrbitRunning.value ? 0 : hoveredPortal.value ? 0.12 : 1
  speedFactor += (targetSpd - speedFactor) * Math.min(1, dt * 5)
  if (isUniverse) {
    universeOrbitPhase += dt * 0.045 * speedFactor
  }

  const targetSpot = isUniverse && hoveredPortal.value ? 1 : 0
  spotlightMix += (targetSpot - spotlightMix) * Math.min(1, dt * 6.5)

  const cx = isUniverse
    ? w * 0.5
    : (w - (inspectorOpen.value ? 340 : 0)) * 0.5 + mapPanX.value
  const cy = isUniverse ? h * 0.51 : h * 0.54 + mapPanY.value

  ctx.save()
  ctx.setTransform(dpr, 0, 0, dpr, 0, 0)

  // 1. Rich Atmospheric Backdrop (Eliminates "flat white paper" feel in Light Mode!)
  const bg = ctx.createRadialGradient(cx, cy, 12, cx, cy, Math.max(w, h) * 0.72)
  if (dark) {
    bg.addColorStop(0, '#0d1935')
    bg.addColorStop(0.45, '#060c1a')
    bg.addColorStop(1, '#02040a')
  } else {
    bg.addColorStop(0, '#e3ecfa')
    bg.addColorStop(0.42, '#eef3fb')
    bg.addColorStop(0.78, '#f6f8fc')
    bg.addColorStop(1, '#f3f6fb')
  }
  ctx.fillStyle = bg
  ctx.fillRect(0, 0, w, h)

  // 2. Layered 3D Spiral Nebula Particles
  const sprites = dark ? darkSprites : lightSprites
  ctx.globalCompositeOperation = dark ? 'lighter' : 'source-over'
  const dustScale = Math.min(w * 0.44, h * 0.5) * (isUniverse ? 1.0 : 1.05 * mapZoom.value)
  const dustPitch = isUniverse ? 0.58 : 0.68
  const dustAlphaScale = isUniverse
    ? (1 - spotlightMix * 0.65) * (dark ? 1.0 : 0.85)
    : dark
      ? 0.34
      : 0.22

  for (let i = 0; i < dustParticles.length; i++) {
    const p = dustParticles[i]
    const rot = elapsed * p.spinSpeed
    const proj = project3D(p.x, p.y, p.z, cx, cy, dustScale, dustPitch, rot)
    if (proj.x < -20 || proj.x > w + 20 || proj.y < -20 || proj.y > h + 20) continue
    const tw = 0.78 + 0.22 * Math.sin(elapsed * 2 + p.phase)
    const a = Math.min(1, p.alpha * tw * Math.max(0.28, 0.74 + proj.depth * 0.34) * dustAlphaScale)
    if (a <= 0.015) continue
    const sz = p.size * proj.persp * (dark ? 2.45 : 2.35)
    ctx.globalAlpha = a
    ctx.drawImage(sprites[p.tint], proj.x - sz * 0.5, proj.y - sz * 0.5, sz, sz)
  }

  ctx.globalCompositeOperation = 'source-over'
  ctx.globalAlpha = 1
  hitTargets = []

  // =========================================================================
  // RENDER MODE 1: UNIVERSE OVERVIEW (Rich Orbiting 5-Planet Architecture)
  // =========================================================================
  if (isUniverse) {
    const orbitScale = Math.min(w * 0.42, h * 0.48)
    const mainR = 0.84

    // 3 Calibrated Concentric Gravity Rings (gives substantial spatial structure on both Light & Dark!)
    const ringSpecs = [
      { r: 0.36, alpha: dark ? 0.16 : 0.2, ticks: 24 },
      { r: 0.60, alpha: dark ? 0.12 : 0.15, ticks: 0 },
      { r: mainR, alpha: dark ? 0.24 : 0.26, ticks: 60 },
    ]
    for (const rs of ringSpecs) {
      ctx.save()
      ctx.globalAlpha = 1 - spotlightMix * 0.62
      ctx.beginPath()
      for (let s = 0; s <= 96; s++) {
        const a = (s / 96) * Math.PI * 2
        const pt = project3D(Math.cos(a) * rs.r, 0, Math.sin(a) * rs.r, cx, cy, orbitScale, 0.56, 0)
        if (s === 0) ctx.moveTo(pt.x, pt.y)
        else ctx.lineTo(pt.x, pt.y)
      }
      ctx.strokeStyle = dark ? `rgba(147,197,253,${rs.alpha})` : `rgba(37,99,235,${rs.alpha})`
      ctx.lineWidth = rs.r === mainR ? 1.25 : 0.9
      ctx.stroke()

      if (rs.ticks > 0) {
        ctx.strokeStyle = dark ? 'rgba(148,163,184,0.22)' : 'rgba(59,130,246,0.22)'
        ctx.lineWidth = 0.85
        for (let t = 0; t < rs.ticks; t++) {
          const a = (t / rs.ticks) * Math.PI * 2
          const major = t % 5 === 0
          const p0 = project3D(Math.cos(a) * rs.r, 0, Math.sin(a) * rs.r, cx, cy, orbitScale, 0.56, 0)
          const p1 = project3D(
            Math.cos(a) * (rs.r + (major ? 0.025 : 0.012)),
            0,
            Math.sin(a) * (rs.r + (major ? 0.025 : 0.012)),
            cx,
            cy,
            orbitScale,
            0.56,
            0,
          )
          ctx.beginPath()
          ctx.moveTo(p0.x, p0.y)
          ctx.lineTo(p1.x, p1.y)
          ctx.stroke()
        }
      }
      ctx.restore()
    }

    // Substantial Central Star Core (Lagrangian Astrolabe Sun)
    ctx.save()
    ctx.globalAlpha = 1 - spotlightMix * 0.72
    drawParticlePlanet(
      ctx,
      cx,
      cy,
      26,
      dark ? '#60a5fa' : '#2563eb',
      true,
      false,
      false,
      false,
      elapsed * 0.35,
      dark,
    )
    ctx.textAlign = 'center'
    ctx.textBaseline = 'top'
    ctx.font = '600 12.5px -apple-system, BlinkMacSystemFont, "PingFang SC", sans-serif'
    ctx.fillStyle = dark ? '#f8fafc' : '#0f172a'
    ctx.fillText((props.snapshot?.center_label || 'Lagrangian').toUpperCase(), cx, cy + 34)
    ctx.font = '500 11px -apple-system, BlinkMacSystemFont, "PingFang SC", sans-serif'
    ctx.fillStyle = dark ? '#94a3b8' : '#475569'
    ctx.fillText(
      `${taskNodes.value.length} 任务 · ${issueNodes.value.length} 工单 · ${repoNodes.value.length} 仓库`,
      cx,
      cy + 52,
    )
    ctx.restore()

    // Compute & Depth-Sort 5 Continuously Orbiting Volume-Scaled Main Planets
    const hasAlertComp = degradedComponents.value.length > 0
    const projectedPortals = PORTALS.map((portal, idx) => {
      const a = portal.baseAngleRad + universeOrbitPhase
      const pt = project3D(Math.cos(a) * mainR, 0, Math.sin(a) * mainR, cx, cy, orbitScale, 0.56, 0)
      return { portal, idx, a, ...pt }
    }).sort((a, b) => a.depth - b.depth)

    for (const item of projectedPortals) {
      const { portal, idx, x, y, persp } = item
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
      const baseR = portalRadius(portal.id)
      const rad = (emph ? baseR * 1.18 : baseR) * persp

      // Subtle curved tidal gravity filament to center
      ctx.save()
      ctx.beginPath()
      ctx.moveTo(cx, cy)
      ctx.quadraticCurveTo((cx + x) * 0.5, (cy + y) * 0.5 - 18, x, y)
      ctx.strokeStyle = col
      ctx.globalAlpha = dim ? 0.04 : emph ? 0.58 : dark ? 0.14 : 0.16
      ctx.lineWidth = emph ? 1.6 : 0.9
      ctx.setLineDash(emph ? [] : [3, 5])
      ctx.stroke()
      ctx.restore()

      const satCols = portalSatelliteColors(portal.id, dark)
      hitTargets.push({ x, y, r: rad + 26, kind: 'portal', portalId: portal.id })
      drawParticlePlanet(ctx, x, y, rad, col, portal.hasRing, emph, dim, isAlert, elapsed * 0.5 + idx, dark, satCols)

      // Clean outward label with generous halo clearance
      const dx = x - cx
      const dy = y - cy
      const above = dy < -orbitScale * 0.25
      const ly = above ? y - rad - 50 : y + rad + 22
      ctx.save()
      ctx.globalAlpha = dim ? 0.26 : 1
      ctx.textAlign = 'center'
      ctx.textBaseline = 'top'

      // Subtle readability stroke
      ctx.font = '600 14px -apple-system, BlinkMacSystemFont, "PingFang SC", sans-serif'
      ctx.lineWidth = 3.5
      ctx.strokeStyle = dark ? 'rgba(5,10,21,0.85)' : 'rgba(246,248,252,0.92)'
      ctx.strokeText(portal.title, x, ly)
      ctx.fillStyle = dark ? '#f8fafc' : '#0f172a'
      ctx.fillText(portal.title, x, ly)

      ctx.font = '500 11.5px -apple-system, BlinkMacSystemFont, "PingFang SC", sans-serif'
      const cntTxt = portalCountText(portal.id)
      ctx.strokeText(cntTxt, x, ly + 19)
      ctx.fillStyle = isAlert ? (dark ? '#fb7185' : '#e11d48') : dark ? '#94a3b8' : '#475569'
      ctx.fillText(cntTxt, x, ly + 19)

      if (emph) {
        const preview = portalPreviewText(portal.id)
        ctx.font = '500 11px -apple-system, BlinkMacSystemFont, "PingFang SC", sans-serif'
        ctx.strokeText(preview, x, above ? y + rad + 16 : ly + 37)
        ctx.fillStyle = col
        ctx.fillText(preview, x, above ? y + rad + 16 : ly + 37)
      }
      ctx.restore()
    }
    ctx.restore()
    return
  }

  // =========================================================================
  // RENDER MODE 2: STEADY-STATE FUNCTIONAL STAR MAP (Zero Redundant List!)
  // =========================================================================
  const mapData = steadyMapModel.value
  if (!mapData) {
    ctx.restore()
    return
  }

  // Compute collision-free steady-state positions & relaxed labels
  layoutSteadyStars(ctx, mapData, w, h, cx, cy)

  const starById = new Map<string, MapStar>()
  for (const st of mapData.stars) starById.set(st.id, st)

  // Determine highlighted constellation on hover / selection
  const focusId = hoveredStarId.value || (inspectorOpen.value ? selectedNodeId.value : '')
  const relatedIds = new Set<string>()
  if (focusId) {
    relatedIds.add(focusId)
    for (const lk of mapData.links) {
      if (lk.fromId === focusId) relatedIds.add(lk.toId)
      if (lk.toId === focusId) relatedIds.add(lk.fromId)
    }
  }
  const hasFocus = Boolean(focusId)

  // Draw clean steady-state orbital guides for all active rings (1..N)
  const { ringRadii, maxRing, availW, availH } = computeSteadyRingRadii(mapData, w, h)
  const zoom = mapZoom.value

  const drawGuideEllipse = (rx: number, ry: number, alpha: number, label?: string, atInner = false) => {
    ctx.save()
    ctx.beginPath()
    ctx.ellipse(cx, cy, rx, ry, 0, 0, Math.PI * 2)
    ctx.strokeStyle = dark ? `rgba(148,163,184,${alpha})` : `rgba(37,99,235,${alpha})`
    ctx.lineWidth = 1
    ctx.stroke()
    if (label && !atInner) {
      ctx.font = '500 10.5px -apple-system, BlinkMacSystemFont, "PingFang SC", sans-serif'
      ctx.textAlign = 'center'
      ctx.fillStyle = dark ? 'rgba(148,163,184,0.48)' : 'rgba(71,85,105,0.55)'
      ctx.fillText(label, cx, cy - ry - 10)
    }
    ctx.restore()
  }

  for (let r = 1; r <= maxRing; r++) {
    const geom = ringRadii.get(r)
    if (!geom) continue
    const baseAlpha = dark ? Math.max(0.09, 0.17 - (r - 1) * 0.02) : Math.max(0.10, 0.19 - (r - 1) * 0.02)
    const label = r === 1 ? mapData.ring1Label : r === 2 ? mapData.ring2Label : undefined
    drawGuideEllipse(geom.rx, geom.ry, baseAlpha, label, r === 1)
  }

  // Outer Asteroid Belt for idle/unlinked repos in Repos sector
  if (mapData.showAsteroidBelt) {
    const beltX = availW * 0.51 * zoom
    const beltY = availH * 0.50 * zoom
    ctx.save()
    for (let i = 0; i < Math.min(48, idleRepoCount.value * 2); i++) {
      const a = (i / Math.min(48, idleRepoCount.value * 2)) * Math.PI * 2 + elapsed * 0.015
      const bx = cx + Math.cos(a) * beltX
      const by = cy + Math.sin(a) * beltY
      ctx.fillStyle = dark ? 'rgba(148,163,184,0.34)' : 'rgba(100,116,139,0.34)'
      ctx.beginPath()
      ctx.arc(bx, by, 2.2, 0, Math.PI * 2)
      ctx.fill()
    }
    ctx.restore()
  }

  // Draw Real Gravitational Links (Tasks <-> Issues, Tasks <-> Repos, Shared-Repo Bridges, Telemetry!)
  for (const lk of mapData.links) {
    const pA = lk.fromId === '__core__' ? { x: cx, y: cy } : starById.get(lk.fromId)
    const pB = lk.toId === '__core__' ? { x: cx, y: cy } : starById.get(lk.toId)
    if (!pA || !pB) continue

    const isDirectFocus =
      hasFocus && (lk.fromId === focusId || lk.toId === focusId)
    const isDim = hasFocus && !isDirectFocus

    const mx = (pA.x + pB.x) * 0.5
    const my = (pA.y + pB.y) * 0.5
    const dx = pB.x - pA.x
    const dy = pB.y - pA.y
    const dist = Math.hypot(dx, dy) || 1
    const bend = lk.kind === 'telemetry' ? 0 : Math.min(28, dist * 0.14)
    const cpx = mx - (dy / dist) * bend
    const cpy = my + (dx / dist) * bend

    ctx.save()
    ctx.beginPath()
    ctx.moveTo(pA.x, pA.y)
    ctx.quadraticCurveTo(cpx, cpy, pB.x, pB.y)

    if (lk.kind === 'task_issue') {
      ctx.strokeStyle = dark ? '#fbbf24' : '#d97706'
      ctx.globalAlpha = isDim ? 0.08 : isDirectFocus ? 0.92 : 0.46
      ctx.lineWidth = isDirectFocus ? 2.2 : 1.25
    } else if (lk.kind === 'task_repo') {
      ctx.strokeStyle = dark ? '#60a5fa' : '#2563eb'
      ctx.globalAlpha = isDim ? 0.08 : isDirectFocus ? 0.92 : 0.42
      ctx.lineWidth = isDirectFocus ? 2.2 : 1.25
    } else if (lk.kind === 'shared_repo') {
      ctx.strokeStyle = dark ? '#a78bfa' : '#7c3aed'
      ctx.setLineDash([4, 4])
      ctx.globalAlpha = isDim ? 0.06 : isDirectFocus ? 0.88 : 0.34
      ctx.lineWidth = isDirectFocus ? 1.9 : 1.15
    } else {
      ctx.strokeStyle = lk.alert
        ? dark
          ? '#fb7185'
          : '#e11d48'
        : dark
          ? '#38bdf8'
          : '#0284c7'
      if (lk.alert) ctx.setLineDash([5, 4])
      ctx.globalAlpha = isDim ? 0.08 : isDirectFocus ? 0.9 : lk.alert ? 0.78 : 0.24
      ctx.lineWidth = lk.alert || isDirectFocus ? 1.8 : 1
    }
    ctx.stroke()

    if (lk.caption && isDirectFocus) {
      ctx.setLineDash([])
      ctx.font = '500 10.5px -apple-system, BlinkMacSystemFont, "PingFang SC", sans-serif'
      ctx.textAlign = 'center'
      ctx.textBaseline = 'middle'
      ctx.fillStyle = dark ? '#e2e8f0' : '#334155'
      ctx.fillText(lk.caption, cpx, cpy - 6)
    }
    ctx.restore()
  }

  // Draw Central Sector Core Planet
  ctx.save()
  ctx.globalAlpha = hasFocus ? 0.48 : 1
  drawParticlePlanet(
    ctx,
    cx,
    cy,
    24 * Math.min(1.15, zoom),
    dark ? mapData.centerColorDark : mapData.centerColorLight,
    true,
    false,
    false,
    false,
    elapsed * 0.4,
    dark,
  )
  ctx.textAlign = 'center'
  ctx.textBaseline = 'top'
  ctx.font = '600 12.5px -apple-system, BlinkMacSystemFont, "PingFang SC", sans-serif'
  ctx.fillStyle = dark ? '#f8fafc' : '#0f172a'
  ctx.fillText(mapData.centerLabel, cx, cy + 31 * Math.min(1.15, zoom))
  ctx.font = '500 10.5px -apple-system, BlinkMacSystemFont, "PingFang SC", sans-serif'
  ctx.fillStyle = dark ? '#94a3b8' : '#475569'
  ctx.fillText(mapData.centerSub, cx, cy + 48 * Math.min(1.15, zoom))
  ctx.restore()

  // Draw Leader Hairlines for any slightly nudged labels
  for (const st of mapData.stars) {
    if (!st.leaderNeeded) continue
    const dim = hasFocus && !relatedIds.has(st.id)
    ctx.save()
    ctx.strokeStyle = dark ? 'rgba(148,163,184,0.34)' : 'rgba(100,116,139,0.34)'
    ctx.globalAlpha = dim ? 0.12 : 0.75
    ctx.lineWidth = 0.8
    ctx.beginPath()
    ctx.moveTo(st.x, st.y)
    ctx.lineTo(st.lx, st.ly)
    ctx.stroke()
    ctx.restore()
  }

  // Draw Every Steady-State Functional Planet + Crisp Non-Overlapping Label
  for (let i = 0; i < mapData.stars.length; i++) {
    const st = mapData.stars[i]
    const emph = st.id === focusId || (hasFocus && relatedIds.has(st.id))
    const isDirect = st.id === focusId
    const dim = hasFocus && !relatedIds.has(st.id)
    const col = dark ? st.colorDark : st.colorLight
    // Subtle calm breathing motion (±2px) — NEVER collides!
    const breatheY = st.y + Math.sin(elapsed * 1.3 + i) * 1.8
    const rad = (isDirect ? st.radius * 1.18 : st.radius) * Math.min(1.2, zoom)

    hitTargets.push({ x: st.x, y: breatheY, r: Math.max(24, rad + 12), kind: 'star', star: st })
    drawParticlePlanet(
      ctx,
      st.x,
      breatheY,
      rad,
      col,
      st.hasRing,
      emph,
      dim,
      st.alert,
      elapsed * 0.45 + i,
      dark,
      dark ? st.satColorsDark : st.satColorsLight,
    )

    // Non-overlapping Label
    ctx.save()
    ctx.globalAlpha = dim ? 0.24 : 1
    ctx.textAlign = 'center'
    ctx.textBaseline = 'middle'
    const topTextY = st.sublabel ? st.ly - 7 : st.ly
    ctx.font = `${isDirect ? '700' : '600'} 12.5px -apple-system, BlinkMacSystemFont, "PingFang SC", sans-serif`
    ctx.lineWidth = 3.6
    ctx.strokeStyle = dark ? 'rgba(5,10,21,0.88)' : 'rgba(246,248,252,0.95)'
    ctx.strokeText(st.label, st.lx, topTextY)
    ctx.fillStyle = isDirect ? col : dark ? '#f8fafc' : '#0f172a'
    ctx.fillText(st.label, st.lx, topTextY)

    if (st.sublabel) {
      ctx.font = '500 10.5px -apple-system, BlinkMacSystemFont, "PingFang SC", sans-serif'
      ctx.strokeText(st.sublabel, st.lx, st.ly + 9)
      ctx.fillStyle = st.alert ? (dark ? '#fb7185' : '#e11d48') : dark ? '#94a3b8' : '#475569'
      ctx.fillText(st.sublabel, st.lx, st.ly + 9)
    }
    ctx.restore()
  }

  ctx.restore()
}

/** 主渲染帧循环：将帧间隔 `dt` 钳制在 50ms 内防止切后台恢复后相位跳变，由 `onUnmounted` 取消 `requestAnimationFrame`。 */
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

function hitTest(mx: number, my: number): HitTarget | null {
  let best: HitTarget | null = null
  let minD = 999
  for (const t of hitTargets) {
    const d = Math.hypot(t.x - mx, t.y - my)
    if (d < t.r && d < minD) {
      minD = d
      best = t
    }
  }
  return best
}

function onPointerDown(ev: PointerEvent) {
  if ((ev.target as HTMLElement)?.closest('button, nav, aside, .catalog-backdrop, .top-sector-bar')) return
  if (activeSector.value !== null) {
    isPanning = true
    panMoved = false
    panStartX = ev.clientX
    panStartY = ev.clientY
    panInitX = mapPanX.value
    panInitY = mapPanY.value
  }
}

function onPointerMove(ev: PointerEvent) {
  const el = stageRef.value
  if (!el) return
  if (isPanning) {
    const dx = ev.clientX - panStartX
    const dy = ev.clientY - panStartY
    if (Math.hypot(dx, dy) > 4) panMoved = true
    mapPanX.value = panInitX + dx
    mapPanY.value = panInitY + dy
    el.style.cursor = 'grabbing'
    return
  }

  if ((ev.target as HTMLElement)?.closest('button, nav, aside, .catalog-backdrop')) {
    return
  }

  const rect = el.getBoundingClientRect()
  const hit = hitTest(ev.clientX - rect.left, ev.clientY - rect.top)
  if (activeSector.value === null) {
    hoveredPortal.value = hit?.portalId || null
  } else {
    hoveredStarId.value = hit?.star?.id || ''
  }
  el.style.cursor = hit ? 'pointer' : activeSector.value ? 'grab' : 'default'
}

function onPointerUp() {
  isPanning = false
}

function onWheel(ev: WheelEvent) {
  if (activeSector.value === null) return
  if ((ev.target as HTMLElement)?.closest('aside, .catalog-backdrop')) return
  ev.preventDefault()
  const factor = ev.deltaY < 0 ? 1.08 : 0.92
  mapZoom.value = Math.max(0.65, Math.min(1.85, mapZoom.value * factor))
}

function onStageClick(ev: MouseEvent) {
  if (panMoved) {
    panMoved = false
    return
  }
  if ((ev.target as HTMLElement)?.closest('button, nav, aside, .catalog-backdrop')) return
  const el = stageRef.value
  if (!el) return
  const rect = el.getBoundingClientRect()
  const hit = hitTest(ev.clientX - rect.left, ev.clientY - rect.top)
  if (!hit) return
  if (hit.kind === 'portal' && hit.portalId) {
    enterSector(hit.portalId)
  } else if (hit.kind === 'star' && hit.star) {
    if (hit.star.productName) {
      focusProductLine(hit.star.productName)
    } else if (hit.star.node) {
      openNodeInspector(hit.star.node)
    }
  }
}

function onStageLeave() {
  isPanning = false
  hoveredPortal.value = null
  hoveredStarId.value = ''
}

/** Esc 键逐级回退交互栈：目录检索浮层 -> 节点检查器抽屉 -> 产品线二级星系 -> 返回宇宙总览。 */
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
  initDust()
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
    :class="{ 'is-dark': isDark, 'is-light': !isDark }"
    @pointerdown="onPointerDown"
    @pointermove="onPointerMove"
    @click="onStageClick"
    @wheel="onWheel"
    @mouseleave="onStageLeave"
  >
    <!-- Full-Canvas 3D Dynamic Universe / Steady-State Functional Star Map -->
    <canvas ref="canvasRef" class="nebula-canvas" />

    <!-- Top-Left Return Controls (Sector Views) -->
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

    <!-- Top-Center Compact Header & Product-Line Filter Bar (Sector Views Only, Floating cleanly above Star Map) -->
    <transition name="fade-fast">
      <header v-if="activeSector" class="top-sector-bar">
        <div class="bar-headline">
          <span class="bar-eyebrow">{{ sectorHeader.eyebrow }}</span>
          <span class="bar-sep">·</span>
          <span class="bar-title">{{ sectorHeader.title }}</span>
        </div>

        <div
          v-if="(activeSector === 'tasks' || activeSector === 'issues' || activeSector === 'repos') && productLineSummaries.length > 1"
          class="pl-filter-row"
        >
          <button
            type="button"
            class="pl-chip"
            :class="{ active: selectedProductLine === '' }"
            @click="selectedProductLine = ''; resetMapCamera()"
          >
            全部
          </button>
          <button
            v-for="pl in productLineSummaries"
            :key="pl.name"
            type="button"
            class="pl-chip"
            :class="{ active: selectedProductLine === pl.name }"
            @click="selectedProductLine = selectedProductLine === pl.name ? '' : pl.name; resetMapCamera()"
          >
            <span class="pl-dot" :style="{ background: isDark ? pl.accentDark : pl.accentLight }" />
            <span>{{ pl.name }}</span>
          </button>
        </div>

        <div v-else class="bar-hint">{{ sectorHeader.hint }}</div>
      </header>
    </transition>

    <!-- Minimal Top-Right Utility Controls -->
    <div class="top-right-controls">
      <button
        class="util-icon-btn"
        type="button"
        title="配置星轨层级"
        @click="emit('navigate', 'settings', { section: 'orbit_layout' })"
      >
        <PhSlidersHorizontal :size="15" />
      </button>
      <button
        v-if="activeSector && (mapZoom !== 1 || mapPanX !== 0 || mapPanY !== 0)"
        class="util-icon-btn"
        type="button"
        title="重置星图视角"
        @click="resetMapCamera"
      >
        <PhCompass :size="15" />
      </button>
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

    <!-- Bottom-Left Whisper Legend / Hint -->
    <div class="bottom-left-whisper">
      <template v-if="!activeSector">
        5 颗主星体积反映实体规模 · 环绕微星代表实时挂载资产 · 点击主星进入稳态星图
      </template>
      <template
        v-else-if="
          !(activeSector === 'products' && focusedProductSummary) &&
          ((steadyMapModel?.overflowCount || 0) > 0 || (activeSector === 'repos' && repoNodes.length > 0))
        "
      >
        <button
          type="button"
          class="inline-catalog-btn"
          @click="catalogOnlyOverflow = false; showCatalogOverlay = true"
        >
          <PhMagnifyingGlass :size="13" />
          <span v-if="(steadyMapModel?.overflowCount || 0) > 0">
            检索全部 {{ steadyMapModel?.totalCount || sectorCatalogAll.length }} 项（含 {{ steadyMapModel?.overflowCount }} 项未上轨）
          </span>
          <span v-else>检索全部 {{ repoNodes.length }} 个代码仓库</span>
        </button>
      </template>
      <template v-else>
        悬停星球查看引力连线 · 点击星球打开详情 · 支持拖拽平移与滚轮缩放
      </template>
    </div>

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

    <!-- Full Sector Catalog Overlay Modal (Supports All 5 Sectors & Off-Orbit Overflow Nodes) -->
    <transition name="fade-fast">
      <div v-if="showCatalogOverlay && activeSector" class="catalog-backdrop" @click.self="showCatalogOverlay = false">
        <div class="catalog-modal">
          <div class="catalog-head">
            <div>
              <span class="bar-eyebrow">{{ sectorCatalogMeta.eyebrow }}</span>
              <h3>
                {{ sectorCatalogMeta.title }}（{{ sectorCatalogItems.length }} / {{ sectorCatalogAll.length }}）
              </h3>
            </div>
            <div class="catalog-head-right">
              <button
                v-if="sectorCatalogOverflowCount > 0"
                type="button"
                class="catalog-filter-pill"
                :class="{ active: catalogOnlyOverflow }"
                @click="catalogOnlyOverflow = !catalogOnlyOverflow"
              >
                仅看未上轨（{{ sectorCatalogOverflowCount }}）
              </button>
              <div class="catalog-search">
                <PhMagnifyingGlass :size="14" />
                <input v-model="catalogSearch" type="text" :placeholder="sectorCatalogMeta.placeholder" />
              </div>
              <button class="util-icon-btn" type="button" @click="showCatalogOverlay = false">
                <PhX :size="15" />
              </button>
            </div>
          </div>
          <div class="catalog-grid">
            <button
              v-for="item in sectorCatalogItems"
              :key="item.id"
              type="button"
              class="catalog-item"
              @click="openCatalogItem(item)"
            >
              <div class="catalog-item-top">
                <span class="status-dot" :class="item.tone" />
                <span class="catalog-item-name">{{ item.label }}</span>
                <span
                  class="catalog-ring-tag"
                  :class="{ overflow: item.ring === 0, manual: item.ring > 0 && item.manual }"
                >
                  {{ item.ring > 0 ? `第 ${item.ring} 层` : '未上轨' }}
                </span>
              </div>
              <div class="catalog-item-sub">
                <span>{{ item.subtitle }}</span>
                <span v-if="item.activeTag" class="catalog-active-tag">{{ item.activeTag }}</span>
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

          <div v-if="selectedNodeSector && selectedNodeSectorConfig" class="drawer-section">
            <div class="drawer-sec-title">
              星轨层级
              <span v-if="selectedNodeCurrentAssignment" class="drawer-sub-meta">
                ·
                {{
                  selectedNodeCurrentAssignment.ring > 0
                    ? `当前第 ${selectedNodeCurrentAssignment.ring} 层`
                    : '当前未上轨（超出容量）'
                }}
              </span>
              <span v-if="selectedNode.meta?.joined_at" class="drawer-sub-meta">
                · 加入于 {{ formatJoinedAtShort(selectedNode.meta.joined_at) }}
              </span>
            </div>
            <div class="drawer-form-row">
              <select v-model.number="nodeRingDraft" class="drawer-input">
                <option :value="0">自动（按加入时间排布）</option>
                <option
                  v-for="r in selectedNodeSectorConfig.ring_count"
                  :key="r"
                  :value="r"
                  :disabled="isDrawerRingPinFull(r)"
                >
                  固定到第 {{ r }} 层{{ r === 1 ? '（最内环）' : r === selectedNodeSectorConfig.ring_count ? '（最外环）' : '' }}{{ isDrawerRingPinFull(r) ? `（已满 ${selectedNodeSectorConfig.ring_capacities[r - 1]}/${selectedNodeSectorConfig.ring_capacities[r - 1]}）` : '' }}
                </option>
              </select>
              <button
                type="button"
                class="drawer-small-btn"
                :disabled="savingNodeRing"
                @click="saveOrbitNodeRing"
              >
                保存
              </button>
            </div>
            <p v-if="nodeRingHint" class="drawer-hint">{{ nodeRingHint }}</p>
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
            <div class="drawer-sec-title">关联星球（{{ selectedNodeRelated.length }}）</div>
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
  --orb-surface: rgba(8, 14, 28, 0.72);
  --orb-surface-strong: rgba(7, 12, 24, 0.94);
  --orb-entry-hover: rgba(96, 165, 250, 0.12);
  --orb-border: rgba(148, 163, 184, 0.18);
  --orb-border-strong: rgba(148, 163, 184, 0.36);
  --orb-accent: #60a5fa;
  --orb-danger: #fb7185;
  --orb-warning: #fbbf24;
  --orb-success: #34d399;
}

.nebula-orbit.is-light {
  --orb-fg: #0f172a;
  --orb-fg-soft: #475569;
  --orb-fg-muted: #64748b;
  --orb-surface: rgba(255, 255, 255, 0.82);
  --orb-surface-strong: rgba(255, 255, 255, 0.96);
  --orb-entry-hover: rgba(37, 99, 235, 0.08);
  --orb-border: rgba(15, 23, 42, 0.12);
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

/* Top-Left Back Controls */
.top-left-nav {
  position: absolute;
  top: 18px;
  left: 24px;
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

/* Top-Center Floating Sector Bar */
.top-sector-bar {
  position: absolute;
  top: 16px;
  left: 50%;
  transform: translateX(-50%);
  z-index: 22;
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 7px;
  max-width: min(760px, calc(100% - 280px));
  text-align: center;
  pointer-events: none;
}

.bar-headline {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  justify-content: center;
}

.bar-eyebrow {
  font-size: 10.5px;
  letter-spacing: 0.18em;
  text-transform: uppercase;
  font-weight: 700;
  color: var(--orb-accent);
}

.bar-sep {
  color: var(--orb-fg-muted);
}

.bar-title {
  font-size: 14px;
  font-weight: 600;
  color: var(--orb-fg);
}

.bar-hint {
  font-size: 11.5px;
  color: var(--orb-fg-soft);
}

.pl-filter-row {
  pointer-events: auto;
  display: flex;
  flex-wrap: wrap;
  justify-content: center;
  gap: 6px;
}

.pl-chip {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  padding: 4px 10px;
  border-radius: 999px;
  border: 1px solid var(--orb-border);
  background: var(--orb-surface);
  backdrop-filter: blur(10px);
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

/* Top-Right Controls */
.top-right-controls {
  position: absolute;
  top: 18px;
  right: 24px;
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

/* Bottom-Left Whisper / Catalog Trigger */
.bottom-left-whisper {
  position: absolute;
  left: 24px;
  bottom: 22px;
  z-index: 20;
  font-size: 11.5px;
  color: var(--orb-fg-muted);
}

.inline-catalog-btn {
  display: inline-flex;
  align-items: center;
  gap: 7px;
  padding: 6px 13px;
  border-radius: 999px;
  border: 1px solid var(--orb-border-strong);
  background: var(--orb-surface);
  backdrop-filter: blur(10px);
  color: var(--orb-fg);
  font-size: 12px;
  font-weight: 500;
  cursor: pointer;
}

.inline-catalog-btn:hover {
  border-color: var(--orb-accent);
}

/* Bottom-Center Circular Sector Dock */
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

/* Full Repo Catalog Modal */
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
  gap: 8px 14px;
  overflow-y: auto;
}

@media (max-width: 780px) {
  .catalog-grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}

.catalog-item {
  width: 100%;
  background: transparent;
  border: 1px solid transparent;
  border-radius: 10px;
  padding: 8px 10px;
  display: flex;
  flex-direction: column;
  align-items: stretch;
  justify-content: flex-start;
  text-align: left;
  gap: 3px;
  cursor: pointer;
  color: var(--orb-fg);
}

.catalog-item:hover {
  background: var(--orb-entry-hover);
  border-color: var(--orb-border);
}

.catalog-item-top {
  display: flex;
  align-items: center;
  gap: 7px;
  min-width: 0;
}

.catalog-item-name {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 12.5px;
  font-weight: 500;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.catalog-item-sub {
  display: flex;
  align-items: center;
  gap: 8px;
  padding-left: 14px;
  font-size: 11px;
  color: var(--orb-fg-muted);
}

.catalog-active-tag {
  color: var(--orb-accent);
  font-weight: 500;
}

.catalog-ring-tag {
  margin-left: auto;
  flex-shrink: 0;
  font-size: 10.5px;
  padding: 1px 6px;
  border-radius: 999px;
  border: 1px solid var(--orb-border);
  color: var(--orb-fg-soft);
  background: var(--orb-surface);
}

.catalog-ring-tag.manual {
  border-color: var(--orb-accent);
  color: var(--orb-accent);
}

.catalog-ring-tag.overflow {
  border-color: rgba(245, 158, 11, 0.45);
  color: var(--orb-warning);
  background: rgba(245, 158, 11, 0.12);
}

.catalog-filter-pill {
  padding: 6px 12px;
  border-radius: 999px;
  border: 1px solid var(--orb-border-strong);
  background: var(--orb-surface);
  color: var(--orb-fg-soft);
  font-size: 12px;
  cursor: pointer;
  white-space: nowrap;
}

.catalog-filter-pill.active {
  border-color: var(--orb-warning);
  color: var(--orb-warning);
  background: rgba(245, 158, 11, 0.14);
}

/* Status Dots */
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

.drawer-sub-meta {
  font-weight: 400;
  color: var(--orb-fg-mute);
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
