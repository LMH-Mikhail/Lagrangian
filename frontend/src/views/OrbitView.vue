<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import {
  PhArrowRight,
  PhArrowUpRight,
  PhArrowsClockwise,
  PhCompass,
  PhPause,
  PhPlay,
  PhSidebarSimple,
  PhX,
} from '@phosphor-icons/vue'
import { api } from '../api/client'
import type { OrbitEdge, OrbitNode, OrbitSnapshot, Task } from '../types/models'
import { useTheme } from '../utils/theme'

const { isDark } = useTheme()

const props = defineProps<{
  snapshot: OrbitSnapshot | null
  loading: boolean
}>()

type NavTab = 'orbit' | 'tasks' | 'repos' | 'integrations' | 'knowledge' | 'agents' | 'runner' | 'reports' | 'settings'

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

type ScopeMode = 'all' | 'active'

const scope = ref<ScopeMode>('all')
const selectedId = ref<string>('')
const hoveredId = ref<string>('')
const inspectorOpen = ref(false)
const projectMainBranchDraft = ref('')
const projectBranchCustomMode = ref(false)
const savingProjectBranch = ref(false)
const projectBranchHint = ref('')
const taskProductLineDraft = ref('')
const savingTaskProductLine = ref(false)
const taskProductLineHint = ref('')
const recentTasks = ref<Task[]>([])
const isOrbitRunning = ref(true)

const stageRef = ref<HTMLElement | null>(null)
const canvasRef = ref<HTMLCanvasElement | null>(null)

// 3D Camera orientation calibrated for wide 4-ring legibility with generous inter-ring channels
const DEFAULT_ELEV = 0.72
const DEFAULT_ROLL = -0.14
const DEFAULT_ZOOM = 1.0
const elevAngle = ref(DEFAULT_ELEV)
const rollZ = ref(DEFAULT_ROLL)
const cameraZoom = ref(DEFAULT_ZOOM)

// Interactive drag-to-tilt state
let dragging = false
let dragMoved = false
let dragStartX = 0
let dragStartY = 0
let dragInitElev = DEFAULT_ELEV
let dragInitRoll = DEFAULT_ROLL

// Animation clock
let rafId: number | null = null
let lastFrameTs = 0
let elapsedSec = 0
let currentSpeedFactor = 1
let isHoveringNode = false
let canvasW = 1280
let canvasH = 800
let dpr = 1

// 4-Ring 3D Orbital radii in galaxy space (widely spaced channels for all 4 layers):
// Ring 1 = Tasks, Ring 2 = Jira Issues, Ring 3 = Projects (all), Ring 4 = Components
const RING_RADII: Record<number, number> = {
  1: 0.24,
  2: 0.49,
  3: 0.78,
  4: 1.06,
}

// Keplerian differential angular speeds (rad/s)
const RING_SPEED: Record<number, number> = {
  1: 0.105,
  2: 0.068,
  3: 0.042,
  4: 0.026,
}

// --- Pre-generated 3D Galactic Starfield Particles ---
interface StarParticle {
  r: number       // radial distance in galaxy units (0.04 .. 1.12)
  angle: number   // initial azimuth (rad)
  y: number       // slight vertical thickness off galactic plane
  speed: number   // differential orbital angular speed
  size: number    // sprite radius
  alpha: number   // base opacity
  tint: 0 | 1 | 2 | 3 // 0=white, 1=ice-blue, 2=periwinkle, 3=violet
  twinklePhase: number
}

interface BgStar {
  nx: number
  ny: number
  r: number
  alpha: number
  phase: number
}

function createStarfield(): StarParticle[] {
  const list: StarParticle[] = []
  let seed = 20261130
  const rand = () => {
    seed = (seed * 1664525 + 1013904223) >>> 0
    return seed / 4294967296
  }
  const gauss = () => (rand() + rand() + rand() - 1.5) * 0.66

  // 1. Dense blazing white-blue galactic core (650 fine stars)
  for (let i = 0; i < 650; i++) {
    const r = Math.pow(rand(), 1.9) * 0.28
    const angle = rand() * Math.PI * 2
    list.push({
      r,
      angle,
      y: gauss() * 0.036 * (1 - r * 2.2),
      speed: 0.18 + (0.28 - r) * 0.35,
      size: 0.75 + rand() * 1.35,
      alpha: 0.5 + rand() * 0.5,
      tint: rand() < 0.62 ? 0 : 1,
      twinklePhase: rand() * Math.PI * 2,
    })
  }

  // 2. Silky multi-turn logarithmic spiral arms (2,800 fine luminous stars)
  // Matches the bright multi-ring blue-white -> violet spiral structure in the reference
  const arms = 2
  const turns = 2.6
  for (let i = 0; i < 2800; i++) {
    const t = Math.pow(rand(), 0.72) // denser toward outer visible arms too
    const r = 0.12 + t * 0.98
    const armIndex = i % arms
    const baseSpiralAngle = t * turns * Math.PI * 2 + (armIndex * Math.PI * 2) / arms
    const radialScatter = gauss() * (0.042 + t * 0.068)
    const angularScatter = gauss() * (0.26 + (1 - t) * 0.22)
    const finalR = Math.max(0.08, r + radialScatter)
    const y = gauss() * (0.018 + t * 0.022)
    const speed = 0.048 + (1.15 - Math.min(finalR, 1.1)) * 0.11

    const roll = rand()
    const tint: 0 | 1 | 2 | 3 =
      finalR < 0.42
        ? roll < 0.48
          ? 0
          : roll < 0.88
            ? 1
            : 2
        : finalR < 0.74
          ? roll < 0.22
            ? 0
            : roll < 0.56
              ? 1
              : roll < 0.86
                ? 2
                : 3
          : roll < 0.14
            ? 0
            : roll < 0.34
              ? 1
              : roll < 0.62
                ? 2
                : 3

    list.push({
      r: finalR,
      angle: baseSpiralAngle + angularScatter,
      y,
      speed,
      size: 0.62 + rand() * 1.25,
      alpha: 0.34 + rand() * 0.62,
      tint,
      twinklePhase: rand() * Math.PI * 2,
    })
  }

  // 3. Four subtle concentric orbital dust bands anchoring the 4 interactive rings (1,360 stars)
  const bandCenters = [0.24, 0.49, 0.78, 1.06]
  const bandCounts = [280, 320, 380, 380]
  for (let b = 0; b < 4; b++) {
    const baseR = bandCenters[b]
    for (let i = 0; i < bandCounts[b]; i++) {
      const r = Math.max(0.10, baseR + gauss() * 0.044)
      const tint: 0 | 1 | 2 | 3 =
        b === 0
          ? rand() < 0.5 ? 0 : 1
          : b === 1
            ? rand() < 0.5 ? 1 : 2
            : b === 2
              ? rand() < 0.5 ? 1 : 2
              : rand() < 0.5 ? 2 : 3
      list.push({
        r,
        angle: rand() * Math.PI * 2,
        y: gauss() * 0.018,
        speed: RING_SPEED[b + 1] * (0.92 + rand() * 0.16),
        size: 0.58 + rand() * 1.1,
        alpha: 0.24 + rand() * 0.48,
        tint,
        twinklePhase: rand() * Math.PI * 2,
      })
    }
  }

  // 4. Outer violet cosmic mist (550 pinpoint dust stars)
  for (let i = 0; i < 550; i++) {
    const r = 0.35 + rand() * 0.85
    list.push({
      r,
      angle: rand() * Math.PI * 2,
      y: gauss() * 0.065,
      speed: 0.028 + (1.2 - Math.min(r, 1.15)) * 0.04,
      size: 0.55 + rand() * 0.95,
      alpha: 0.16 + rand() * 0.32,
      tint: rand() < 0.35 ? 2 : 3,
      twinklePhase: rand() * Math.PI * 2,
    })
  }

  return list
}

function createBgStars(): BgStar[] {
  let seed = 987654321
  const rand = () => {
    seed = (seed * 1664525 + 1013904223) >>> 0
    return seed / 4294967296
  }
  const out: BgStar[] = []
  for (let i = 0; i < 110; i++) {
    out.push({
      nx: rand(),
      ny: rand(),
      r: 0.5 + rand() * 1.15,
      alpha: 0.14 + rand() * 0.34,
      phase: rand() * Math.PI * 2,
    })
  }
  return out
}

const starParticles = createStarfield()
const bgStars = createBgStars()

// Offscreen pre-rendered glow sprites for zero-cost 60fps star rendering (dark additive & light ink)
let darkStarSprites: HTMLCanvasElement[] = []
let lightStarSprites: HTMLCanvasElement[] = []

function buildSpritesFromPalettes(palettes: [string, string, string][]): HTMLCanvasElement[] {
  return palettes.map(([c0, c1, c2]) => {
    const c = document.createElement('canvas')
    c.width = 32
    c.height = 32
    const g = c.getContext('2d')!
    const grad = g.createRadialGradient(16, 16, 0, 16, 16, 16)
    grad.addColorStop(0, c0)
    grad.addColorStop(0.28, c1)
    grad.addColorStop(1, c2)
    g.fillStyle = grad
    g.fillRect(0, 0, 32, 32)
    return c
  })
}

function buildDarkStarSprites(): HTMLCanvasElement[] {
  return buildSpritesFromPalettes([
    ['rgba(255,255,255,1)', 'rgba(219,234,254,0.65)', 'rgba(147,197,253,0)'], // 0: white-core
    ['rgba(224,242,254,1)', 'rgba(125,211,252,0.58)', 'rgba(56,189,248,0)'], // 1: ice-blue
    ['rgba(224,231,255,0.98)', 'rgba(129,140,248,0.55)', 'rgba(99,102,241,0)'], // 2: periwinkle
    ['rgba(243,232,255,0.95)', 'rgba(167,139,250,0.52)', 'rgba(124,58,237,0)'], // 3: cosmic violet
  ])
}

function buildLightStarSprites(): HTMLCanvasElement[] {
  return buildSpritesFromPalettes([
    ['rgba(30,58,138,0.95)', 'rgba(37,99,235,0.45)', 'rgba(37,99,235,0)'], // 0: deep sapphire
    ['rgba(2,132,199,0.92)', 'rgba(56,189,248,0.42)', 'rgba(56,189,248,0)'], // 1: cerulean
    ['rgba(67,56,202,0.9)', 'rgba(99,102,241,0.42)', 'rgba(99,102,241,0)'], // 2: indigo
    ['rgba(109,40,217,0.85)', 'rgba(139,92,246,0.38)', 'rgba(139,92,246,0)'], // 3: royal violet
  ])
}

// --- 3D Perspective Projection ---
interface ProjectedPoint {
  sx: number
  sy: number
  depth: number // z in camera space (>0 closer to viewer, <0 behind core)
  scale: number
}

function project3D(gx: number, gy: number, gz: number): ProjectedPoint {
  const baseScale = Math.min(canvasW * 0.415, canvasH * 0.49) * cameraZoom.value
  const aspectStretchX = Math.min(1.26, Math.max(1.0, (canvasW / Math.max(canvasH, 1)) * 0.72))
  const cx = canvasW * 0.5
  // Compensate for 3D perspective asymmetry (near bottom arc projects ~1.58x farther from core than far top arc)
  const cy = canvasH * 0.435

  // 1. Apply camera elevation angle
  const sinE = Math.sin(elevAngle.value)
  const cosE = Math.cos(elevAngle.value)
  const py0 = gy * cosE - gz * sinE
  const pz = gy * sinE + gz * cosE

  // 2. Perspective divide (viewer along +Z looking at origin)
  const camDist = 3.55
  const persp = camDist / (camDist - pz)
  const ux = gx * baseScale * aspectStretchX * persp
  const uy = -py0 * baseScale * persp

  // 3. Subtle diagonal screen-plane galactic roll
  const cosR = Math.cos(rollZ.value)
  const sinR = Math.sin(rollZ.value)
  return {
    sx: cx + (ux * cosR - uy * sinR),
    sy: cy + (ux * sinR + uy * cosR),
    depth: pz,
    scale: persp,
  }
}

interface MiniGalaxyVisual {
  innerColors: string[]
  outerColors: string[]
  innerR: number
  outerR: number
  isProduct: boolean
  seed: number
  screenAnchored?: boolean
  anchorCorner?: 'top_left' | 'bottom_right'
  hasAlert?: boolean
}

// Interactive projected nodes stored each frame for hit-testing & reactive label/inspector sync
interface ProjectedOrbitNode {
  node: OrbitNode
  gx: number
  gz: number
  sx: number
  sy: number
  depth: number
  scale: number
  angle: number
  ringRadius: number
  planetRadius: number
  miniGalaxy?: MiniGalaxyVisual
  displayLabel: string
  branchTag: string
  branchHighlighted: boolean
  highlighted: boolean
  dimmed: boolean
  labelX: number
  labelY: number
  labelHW: number
  labelHH: number
  labelAlpha: number
  labelPriority: number
  leaderNeeded: boolean
}

const textWidthCache = new Map<string, number>()
const labelAlphaMap = new Map<string, number>()

function measureLabelTextWidth(ctx: CanvasRenderingContext2D | null, text: string, font: string, fallbackFontSize: number): number {
  const key = `${font}|${text}`
  const cached = textWidthCache.get(key)
  if (cached !== undefined) return cached
  let w = 0
  if (ctx) {
    ctx.save()
    ctx.font = font
    w = ctx.measureText(text).width
    ctx.restore()
  } else {
    for (const ch of text) {
      w += ch.charCodeAt(0) > 127 ? fallbackFontSize * 1.02 : fallbackFontSize * 0.62
    }
  }
  if (textWidthCache.size > 2000) {
    textWidthCache.clear()
  }
  textWidthCache.set(key, w)
  return w
}

function measureLabelBox(
  ctx: CanvasRenderingContext2D | null,
  text: string,
  branchTag: string,
  ring: number,
  emphasized: boolean,
): { hw: number; hh: number } {
  const fontSize = ring === 1 ? 13 : ring === 4 ? 12 : 11.5
  const fontWeight = ring === 1 || emphasized ? 600 : 500
  const mainFont = `${fontWeight} ${fontSize}px -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif`
  const textW = measureLabelTextWidth(ctx, text, mainFont, fontSize)
  let branchW = 0
  if (branchTag) {
    const branchFont = `500 10.5px ui-monospace, SFMono-Regular, Menlo, monospace`
    branchW = measureLabelTextWidth(ctx, branchTag, branchFont, 10.5) + 14
  }
  const w = Math.max(40, Math.max(textW, branchW) + 16)
  const h = branchTag ? 36 : 22
  return { hw: w * 0.5, hh: h * 0.5 }
}

const projectedNodesRef = ref<ProjectedOrbitNode[]>([])
const coreScreenRef = ref<{ sx: number; sy: number; scale: number }>({ sx: 600, sy: 420, scale: 1 })
const showAllRepos = ref(false)
const hiddenLabelsCountRef = ref(0)

const IDLE_REPO_CLUSTER_ID = '__cluster:idle_repos'
const PRODUCT_CLUSTER_PREFIX = '__product:'
const LAYER_HUB_PREFIX = '__layer:'

type OrbitLayerKind = 'tasks' | 'issues' | 'repos' | 'components'
type OrbitViewMode =
  | { kind: 'universe' }
  | { kind: 'product'; name: string }
  | { kind: 'layer'; layer: OrbitLayerKind }
  | { kind: 'classic' }

const viewMode = ref<OrbitViewMode>({ kind: 'universe' })

const LAYER_LABELS: Record<OrbitLayerKind, string> = {
  tasks: '任务轨道',
  issues: '工单轨道',
  repos: '项目仓库',
  components: '系统组件',
}

function truncateLabel(raw: string, max = 14): string {
  const chars = Array.from(raw.trim())
  if (chars.length <= max) return raw.trim()
  return chars.slice(0, max - 1).join('') + '…'
}

function splitCSV(raw?: string): string[] {
  if (!raw) return []
  return raw
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean)
}

interface ProductLineSummary {
  name: string
  taskNodes: OrbitNode[]
  issueNodes: OrbitNode[]
  repoNodes: OrbitNode[]
  blockedCount: number
  activeCount: number
  color: string
  colorLight: string
  colorDark: string
  status: string
}

const PRODUCT_GALAXY_PALETTE_LIGHT = [
  '#2563eb', // Cobalt Blue
  '#7c3aed', // Royal Violet
  '#0d9488', // Deep Teal
  '#d97706', // Warm Amber
  '#db2777', // Berry Rose
  '#0284c7', // Cerulean
  '#4f46e5', // Indigo
  '#059669', // Emerald
]

const PRODUCT_GALAXY_PALETTE_DARK = [
  '#60a5fa', // Sky Blue
  '#a78bfa', // Lavender Violet
  '#2dd4bf', // Bright Teal
  '#fbbf24', // Golden Amber
  '#f472b6', // Rose Pink
  '#38bdf8', // Cyan Sky
  '#818cf8', // Periwinkle Indigo
  '#34d399', // Mint Emerald
]

const linkedProjectIds = computed<Set<string>>(() => {
  const set = new Set<string>()
  for (const e of props.snapshot?.edges || []) {
    if (e.kind === 'task_project' && e.to_id) {
      set.add(e.to_id)
    }
  }
  return set
})

const productLineSummaries = computed<ProductLineSummary[]>(() => {
  if (!props.snapshot) return []
  const byName = new Map<string, ProductLineSummary>()
  const ensurePL = (raw: string): ProductLineSummary => {
    const name = raw.trim() || '未分组'
    let s = byName.get(name)
    if (!s) {
      s = {
        name,
        taskNodes: [],
        issueNodes: [],
        repoNodes: [],
        blockedCount: 0,
        activeCount: 0,
        color: '#2563eb',
        colorLight: '#2563eb',
        colorDark: '#60a5fa',
        status: 'in_progress',
      }
      byName.set(name, s)
    }
    return s
  }

  for (const n of props.snapshot.nodes) {
    if (n.ring === 1) {
      const pl = ensurePL(n.meta?.product_line || '未分组')
      pl.taskNodes.push(n)
      if (n.status === 'blocked') pl.blockedCount++
      if (n.status === 'in_progress') pl.activeCount++
    }
  }
  for (const n of props.snapshot.nodes) {
    if (n.ring === 2) {
      const pls = splitCSV(n.meta?.product_lines)
      for (const plName of pls) {
        const pl = byName.get(plName)
        if (pl) pl.issueNodes.push(n)
      }
    } else if (n.ring === 3) {
      const pls = splitCSV(n.meta?.product_lines)
      for (const plName of pls) {
        const pl = byName.get(plName)
        if (pl) pl.repoNodes.push(n)
      }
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
    const lightC = PRODUCT_GALAXY_PALETTE_LIGHT[idx % PRODUCT_GALAXY_PALETTE_LIGHT.length]
    const darkC = PRODUCT_GALAXY_PALETTE_DARK[idx % PRODUCT_GALAXY_PALETTE_DARK.length]
    pl.colorLight = lightC
    pl.colorDark = darkC
    pl.color = isDark.value ? darkC : lightC
    if (pl.blockedCount > 0) {
      pl.status = 'blocked'
    } else if (pl.activeCount > 0) {
      pl.status = 'in_progress'
    } else {
      pl.status = 'in_review'
    }
  })
  return list
})

const layerCounts = computed<Record<OrbitLayerKind, number>>(() => {
  const nodes = props.snapshot?.nodes || []
  return {
    tasks: nodes.filter((n) => n.ring === 1).length,
    issues: nodes.filter((n) => n.ring === 2).length,
    repos: nodes.filter((n) => n.ring === 3).length,
    components: nodes.filter((n) => n.ring === 4).length,
  }
})

const ring3IdleCount = computed<number>(() => {
  if (!props.snapshot) return 0
  const allRing3 = props.snapshot.nodes.filter((n) => n.ring === 3)
  if (allRing3.length <= 8) return 0
  const linked = linkedProjectIds.value
  let idle = 0
  for (const n of allRing3) {
    if (!linked.has(n.id) && n.status !== 'dirty') idle++
  }
  return idle >= 3 ? idle : 0
})

const inlineProductLines = computed<ProductLineSummary[]>(() => productLineSummaries.value.slice(0, 6))
const overflowProductLines = computed<ProductLineSummary[]>(() => productLineSummaries.value.slice(6))
const activeProductLineName = computed<string>(() => (viewMode.value.kind === 'product' ? viewMode.value.name : ''))
const isOverflowProductActive = computed<boolean>(() =>
  Boolean(activeProductLineName.value) &&
  overflowProductLines.value.some((p) => p.name === activeProductLineName.value),
)

const activeMainRepos = computed<OrbitNode[]>(() => {
  if (!props.snapshot) return []
  const linked = linkedProjectIds.value
  return props.snapshot.nodes.filter((n) => n.ring === 3 && (linked.has(n.id) || n.status === 'dirty'))
})

const idleMainRepos = computed<OrbitNode[]>(() => {
  if (!props.snapshot) return []
  const linked = linkedProjectIds.value
  return props.snapshot.nodes.filter((n) => n.ring === 3 && !linked.has(n.id) && n.status !== 'dirty')
})

function formatPreviewList(nodes: OrbitNode[], maxItems: number): string {
  if (nodes.length === 0) return ''
  const shown = nodes.slice(0, maxItems).map((n) => truncateLabel(n.label, 18))
  const rest = nodes.length - shown.length
  return rest > 0 ? `${shown.join(' · ')} +${rest}` : shown.join(' · ')
}

const viewCenterLabel = computed<string>(() => {
  const m = viewMode.value
  if (m.kind === 'product') return m.name
  if (m.kind === 'layer') return LAYER_LABELS[m.layer]
  return 'Lagrangian'
})

const viewLegendText = computed<string>(() => {
  const m = viewMode.value
  if (m.kind === 'universe') {
    return `活跃业务主星系（内→外）：任务 ${layerCounts.value.tasks} · 工单 ${layerCounts.value.issues} · 活跃仓库 ${activeMainRepos.value.length} · 周边伴星系：代码仓库库 / 系统组件`
  }
  if (m.kind === 'product') return `${m.name} 产品线星系 · 内 → 外：任务 · 外部工单 · 关联项目仓库`
  if (m.kind === 'layer') {
    if (m.layer === 'tasks') return '任务轨道 · 内圈：进行中/阻塞 · 外圈：待验收/待规划'
    if (m.layer === 'issues') return '工单轨道 · 内圈：进行中 / 已关联任务 · 外圈：待办及其他'
    if (m.layer === 'repos') return '项目仓库 · 内圈：活跃任务关联仓库 · 中/外圈：其余分组仓库'
    return '系统组件 · 内圈：核心运行引擎 · 外圈：外部连接与工作节点'
  }
  return '内 → 外：任务 · 外部工单 · 项目 · 组件'
})

const activeVisibleRings = computed<number[]>(() => {
  const m = viewMode.value
  if (m.kind === 'universe') {
    const rings: number[] = []
    if (activeMainRepos.value.length > 0) rings.push(3)
    if (layerCounts.value.issues > 0) rings.push(2)
    rings.push(1)
    return rings
  }
  if (m.kind === 'product') return [3, 2, 1]
  if (m.kind === 'layer') {
    const present = new Set<number>()
    for (const n of filteredRawNodes.value) present.add(n.ring)
    return [4, 3, 2, 1].filter((r) => present.has(r))
  }
  return scope.value === 'all' ? [4, 3, 2, 1] : [3, 2, 1]
})

const activeRingRadii = computed<Record<number, number>>(() => {
  const m = viewMode.value
  if (m.kind === 'universe') {
    return { 1: 0.30, 2: 0.56, 3: 0.84, 4: 1.06 }
  }
  if (m.kind === 'product') {
    return { 1: 0.34, 2: 0.65, 3: 0.96, 4: 1.06 }
  }
  if (m.kind === 'layer') {
    if (m.layer === 'repos') {
      return { 1: 0.34, 2: 0.66, 3: 0.98, 4: 1.06 }
    }
    return { 1: 0.42, 2: 0.86, 3: 0.98, 4: 1.06 }
  }
  return RING_RADII
})

const filteredRawNodes = computed<OrbitNode[]>(() => {
  if (!props.snapshot) return []
  const m = viewMode.value

  // 1. Universe Active Business Main Galaxy + 2 Complementary Corner Satellite Mini-Galaxies:
  //    - Main Galaxy (Rings 1..3): Active tasks + active Jira issues + active task-linked repos (zero idle-repo clutter)
  //    - Corner Satellite Mini-Galaxies (no 4th concentric ring, zero duplication):
  //        * Upper-Left: Repo Vault (remaining idle repos / full repo layer)
  //        * Lower-Right: System Components (integrations, LLM, bots, workstations)
  if (m.kind === 'universe') {
    const tasks = props.snapshot.nodes.filter((n) => n.ring === 1)
    const issues = props.snapshot.nodes.filter((n) => n.ring === 2)
    const repos = activeMainRepos.value
    const out: OrbitNode[] = [...tasks, ...issues, ...repos]

    const idleRepos = idleMainRepos.value
    const totalRepos = layerCounts.value.repos
    if (totalRepos > 0) {
      out.push({
        id: LAYER_HUB_PREFIX + 'repos',
        kind: 'layer_hub',
        ring: 4,
        label: '代码仓库库',
        subtitle:
          idleRepos.length > 0
            ? `其余 ${idleRepos.length} 个 · 共 ${totalRepos} 个`
            : `全部 ${totalRepos} 个仓库`,
        status: 'remote',
        color: isDark.value ? '#38bdf8' : '#0284c7',
        meta: {
          layer: 'repos',
          anchor_corner: 'top_left',
          preview_label: idleRepos.length > 0 ? '其余仓库' : '仓库列表',
          preview_items: formatPreviewList(idleRepos.length > 0 ? idleRepos : repos, 6),
        },
      })
    }

    const compNodes = props.snapshot.nodes.filter((n) => n.ring === 4)
    if (compNodes.length > 0) {
      const degraded = compNodes.filter((n) => n.status === 'degraded' || n.status === 'offline')
      out.push({
        id: LAYER_HUB_PREFIX + 'components',
        kind: 'layer_hub',
        ring: 4,
        label: '系统组件',
        subtitle:
          degraded.length > 0
            ? `${degraded.length} 项异常 · 共 ${compNodes.length} 项`
            : `${compNodes.length} 项服务就绪`,
        status: degraded.length > 0 ? 'degraded' : 'online',
        color:
          degraded.length > 0
            ? isDark.value
              ? '#fb923c'
              : '#ea580c'
            : isDark.value
              ? '#a78bfa'
              : '#7c3aed',
        meta: {
          layer: 'components',
          anchor_corner: 'bottom_right',
          alert_count: String(degraded.length),
          preview_label: degraded.length > 0 ? '异常/离线' : '已接入服务',
          preview_items: formatPreviewList(degraded.length > 0 ? degraded : compNodes, 5),
        },
      })
    }
    return out
  }

  // 2. Product-Line Sub-Orbit: only this product line's tasks (Ring 1), issues (Ring 2), and repos (Ring 3)
  if (m.kind === 'product') {
    const pl = productLineSummaries.value.find((item) => item.name === m.name)
    if (!pl) return []
    return [...pl.taskNodes, ...pl.issueNodes, ...pl.repoNodes]
  }

  // 3. Orbital-Layer Sub-Orbit: spread one dimension across 2-3 spacious rings
  if (m.kind === 'layer') {
    if (m.layer === 'tasks') {
      return props.snapshot.nodes
        .filter((n) => n.ring === 1)
        .map((n) => ({
          ...n,
          ring: (n.status === 'in_progress' || n.status === 'blocked' ? 1 : 2) as OrbitNode['ring'],
        }))
    }
    if (m.layer === 'issues') {
      const linkedIssueIds = new Set<string>()
      for (const e of props.snapshot.edges || []) {
        if (e.kind === 'task_issue' && e.to_id) linkedIssueIds.add(e.to_id)
      }
      return props.snapshot.nodes
        .filter((n) => n.ring === 2)
        .map((n) => {
          const cat = (n.meta?.state_category || '').toLowerCase()
          const isHot = cat === 'in_progress' || linkedIssueIds.has(n.id)
          return { ...n, ring: (isHot ? 1 : 2) as OrbitNode['ring'] }
        })
    }
    if (m.layer === 'repos') {
      const linked = linkedProjectIds.value
      const allRepos = props.snapshot.nodes.filter((n) => n.ring === 3)
      const activeRepos: OrbitNode[] = []
      const otherRepos: OrbitNode[] = []
      for (const n of allRepos) {
        if (linked.has(n.id) || n.status === 'dirty') activeRepos.push(n)
        else otherRepos.push(n)
      }
      otherRepos.sort((a, b) => {
        const ga = a.meta?.repo_group || ''
        const gb = b.meta?.repo_group || ''
        if (ga !== gb) return ga.localeCompare(gb)
        return a.label.localeCompare(b.label)
      })
      const mid = Math.ceil(otherRepos.length / 2)
      return [
        ...activeRepos.map((n) => ({ ...n, ring: 1 as const })),
        ...otherRepos.slice(0, mid).map((n) => ({ ...n, ring: 2 as const })),
        ...otherRepos.slice(mid).map((n) => ({ ...n, ring: 3 as const })),
      ]
    }
    // components
    const coreKinds = new Set(['llm_provider', 'bot_channel', 'auto_runner', 'mcp_gateway'])
    return props.snapshot.nodes
      .filter((n) => n.ring === 4)
      .map((n) => ({
        ...n,
        ring: (coreKinds.has(n.meta?.kind || '') ? 1 : 2) as OrbitNode['ring'],
      }))
  }

  // 4. Classic 4-ring overview
  const linked = linkedProjectIds.value
  const shouldFoldIdleRepos = !showAllRepos.value && ring3IdleCount.value >= 3
  const out: OrbitNode[] = []
  let foldedCount = 0

  for (const n of props.snapshot.nodes) {
    if (n.ring === 4 && scope.value === 'active') continue
    if (n.ring === 3 && shouldFoldIdleRepos && !linked.has(n.id) && n.status !== 'dirty') {
      foldedCount++
      continue
    }
    out.push(n)
  }

  if (foldedCount > 0) {
    out.push({
      id: IDLE_REPO_CLUSTER_ID,
      kind: 'project',
      ring: 3,
      label: `其他仓库 (+${foldedCount})`,
      subtitle: '未关联当前活跃任务的仓库 · 点击展开全部',
      status: 'remote',
      color: '#64748b',
      meta: { folded_count: String(foldedCount) },
    })
  }
  return out
})

function switchViewMode(next: OrbitViewMode, focusNodeId = '') {
  viewMode.value = next
  hoveredId.value = ''
  isHoveringNode = false
  if (focusNodeId) {
    selectedId.value = focusNodeId
    inspectorOpen.value = true
  } else {
    selectedId.value = ''
  }
}

watch(productLineSummaries, (list) => {
  if (viewMode.value.kind === 'product' && !list.some((item) => item.name === (viewMode.value as { kind: 'product'; name: string }).name)) {
    viewMode.value = { kind: 'universe' }
  }
})

// Clear selection if selected node disappears after snapshot refresh; DO NOT auto-select on load
watch(
  () => props.snapshot?.nodes,
  (nodes) => {
    if (!nodes || nodes.length === 0) {
      selectedId.value = ''
      return
    }
    if (selectedId.value && !nodes.some((n) => n.id === selectedId.value)) {
      selectedId.value = ''
    }
  },
)

const selectedNode = computed<OrbitNode | null>(() => {
  if (!props.snapshot || !selectedId.value) return null
  return (
    filteredRawNodes.value.find((n) => n.id === selectedId.value) ||
    props.snapshot.nodes.find((n) => n.id === selectedId.value) ||
    null
  )
})

interface ConstellationBeam {
  fromId: string
  toId: string
  kind: 'task_issue' | 'task_project' | 'issue_project'
  branch?: string
}

interface FocusConstellation {
  active: boolean
  highlightedIds: Set<string>
  projectBranchMap: Map<string, string[]>
  beams: ConstellationBeam[]
}

// Constellation target: preview immediately on hovering a Task/Jira Issue/Satellite Galaxy, or stay locked on clicked node
const constellationTargetNode = computed<OrbitNode | null>(() => {
  if (!props.snapshot) return null
  const findNode = (id: string) =>
    filteredRawNodes.value.find((n) => n.id === id) ||
    props.snapshot?.nodes.find((n) => n.id === id) ||
    null

  if (hoveredId.value) {
    const hov = findNode(hoveredId.value)
    if (hov && (hov.kind === 'task' || hov.kind === 'issue')) {
      return hov
    }
  }
  if (selectedNode.value && (selectedNode.value.kind === 'task' || selectedNode.value.kind === 'issue')) {
    return selectedNode.value
  }
  return null
})

// Active highlight constellation triggered when a Task, Jira Issue, or Satellite Galaxy is hovered or selected
const focusConstellation = computed<FocusConstellation>(() => {
  const empty: FocusConstellation = {
    active: false,
    highlightedIds: new Set<string>(),
    projectBranchMap: new Map<string, string[]>(),
    beams: [],
  }
  const sel = constellationTargetNode.value
  if (!sel || !props.snapshot) return empty

  const edges: OrbitEdge[] = props.snapshot.edges || []
  const highlightedIds = new Set<string>([sel.id])
  const projectBranchMap = new Map<string, string[]>()
  const beams: ConstellationBeam[] = []
  const seenBeam = new Set<string>()
  const isUniverse = viewMode.value.kind === 'universe'
  const visibleIds = new Set(filteredRawNodes.value.map((n) => n.id))

  const addBranch = (projId: string, branch?: string) => {
    const b = (branch || '').trim()
    if (!b) return
    const list = projectBranchMap.get(projId) || []
    if (!list.includes(b)) {
      list.push(b)
      projectBranchMap.set(projId, list)
    }
  }
  const addBeam = (fromId: string, toId: string, kind: ConstellationBeam['kind'], branch?: string) => {
    const key = `${kind}:${fromId}->${toId}`
    if (seenBeam.has(key)) return
    seenBeam.add(key)
    beams.push({ fromId, toId, kind, branch })
  }

  if (sel.kind === 'product_cluster') {
    const plName = sel.meta?.product_line || sel.label
    const curPL = productLineSummaries.value.find((p) => p.name === plName)
    if (curPL) {
      // Bridge to all visible tasks, issues, and repos belonging to this product line inside the Main Galaxy
      for (const t of curPL.taskNodes) {
        if (visibleIds.has(t.id)) {
          highlightedIds.add(t.id)
          addBeam(sel.id, t.id, 'task_project')
        }
      }
      for (const iss of curPL.issueNodes) {
        if (visibleIds.has(iss.id)) {
          highlightedIds.add(iss.id)
          addBeam(sel.id, iss.id, 'task_issue')
        }
      }
      for (const repo of curPL.repoNodes) {
        if (visibleIds.has(repo.id)) {
          highlightedIds.add(repo.id)
          addBeam(sel.id, repo.id, 'task_project')
        }
      }
      if (curPL.repoNodes.length > 0) {
        const myRepos = new Set(curPL.repoNodes.map((r) => r.id))
        for (const other of productLineSummaries.value) {
          if (other.name === curPL.name) continue
          if (other.repoNodes.some((r) => myRepos.has(r.id))) {
            const otherId = PRODUCT_CLUSTER_PREFIX + other.name
            if (visibleIds.has(otherId)) {
              highlightedIds.add(otherId)
              addBeam(sel.id, otherId, 'issue_project')
            }
          }
        }
      }
    }
  } else if (sel.kind === 'task') {
    const taskId = sel.id
    for (const e of edges) {
      if (e.kind === 'task_issue' && e.from_id === taskId) {
        highlightedIds.add(e.to_id)
        addBeam(taskId, e.to_id, 'task_issue')
      } else if (e.kind === 'task_project' && e.from_id === taskId) {
        highlightedIds.add(e.to_id)
        addBranch(e.to_id, e.branch)
        addBeam(taskId, e.to_id, 'task_project', e.branch)
      }
    }
    if (isUniverse) {
      const plName = (sel.meta?.product_line || '未分组').trim() || '未分组'
      const clusterId = PRODUCT_CLUSTER_PREFIX + plName
      if (visibleIds.has(clusterId)) {
        highlightedIds.add(clusterId)
        addBeam(taskId, clusterId, 'task_project')
      }
    }
  } else if (sel.kind === 'issue') {
    const issueId = sel.id
    const linkedTaskIds = new Set<string>()
    for (const e of edges) {
      if (e.kind === 'task_issue' && e.to_id === issueId) {
        linkedTaskIds.add(e.from_id)
        highlightedIds.add(e.from_id)
        addBeam(e.from_id, issueId, 'task_issue')
      }
    }
    for (const e of edges) {
      if (e.kind === 'task_project' && linkedTaskIds.has(e.from_id)) {
        highlightedIds.add(e.to_id)
        addBranch(e.to_id, e.branch)
        addBeam(issueId, e.to_id, 'issue_project', e.branch)
      }
    }
    if (isUniverse) {
      for (const plName of splitCSV(sel.meta?.product_lines)) {
        const clusterId = PRODUCT_CLUSTER_PREFIX + plName
        if (visibleIds.has(clusterId)) {
          highlightedIds.add(clusterId)
          addBeam(issueId, clusterId, 'task_issue')
        }
      }
    }
  }

  return {
    active: true,
    highlightedIds,
    projectBranchMap,
    beams,
  }
})

function computeProjectedNodes(ctx: CanvasRenderingContext2D | null): ProjectedOrbitNode[] {
  const byRing: Record<number, OrbitNode[]> = { 1: [], 2: [], 3: [], 4: [] }
  for (const n of filteredRawNodes.value) {
    byRing[n.ring]?.push(n)
  }
  const baseOffsets: Record<number, number> = {
    1: -0.65,
    2: 0.38,
    3: -1.12,
    4: 0.85,
  }
  const coreProj = project3D(0, 0, 0)
  coreScreenRef.value = { sx: coreProj.sx, sy: coreProj.sy, scale: coreProj.scale }

  const fc = focusConstellation.value
  const linked = linkedProjectIds.value
  const out: ProjectedOrbitNode[] = []

  const radii = activeRingRadii.value
  const isUniverse = viewMode.value.kind === 'universe'
  const plByName = new Map<string, ProductLineSummary>()
  for (const pl of productLineSummaries.value) plByName.set(pl.name, pl)

  const buildMiniGalaxy = (node: OrbitNode, idx: number): MiniGalaxyVisual | undefined => {
    if (node.kind === 'layer_hub' && props.snapshot) {
      const layer = node.meta?.layer as OrbitLayerKind | undefined
      const baseTint = node.color || (isDark.value ? '#38bdf8' : '#0284c7')
      const corner = node.meta?.anchor_corner as 'top_left' | 'bottom_right' | undefined
      if (layer === 'repos') {
        const repoNodes = idleMainRepos.value.length > 0 ? idleMainRepos.value : activeMainRepos.value
        const innerColors = repoNodes.slice(0, 6).map(() => baseTint)
        const outerColors = repoNodes.slice(6, 14).map(() => (isDark.value ? '#93c5fd' : '#64748b'))
        return {
          innerColors: innerColors.length > 0 ? innerColors : [baseTint],
          outerColors,
          innerR: 0.068,
          outerR: 0.118,
          isProduct: false,
          seed: 0.7,
          screenAnchored: Boolean(corner),
          anchorCorner: corner,
          hasAlert: false,
        }
      }
      if (layer === 'components') {
        const compNodes = props.snapshot.nodes.filter((n) => n.ring === 4)
        const alertCnt = Number(node.meta?.alert_count || '0')
        const innerColors = compNodes
          .slice(0, 6)
          .map((n) => (n.status === 'degraded' || n.status === 'offline' ? '#f59e0b' : baseTint))
        const outerColors = compNodes
          .slice(6, 14)
          .map((n) => (n.status === 'degraded' || n.status === 'offline' ? '#fb923c' : isDark.value ? '#c4b5fd' : '#6366f1'))
        return {
          innerColors: innerColors.length > 0 ? innerColors : [baseTint],
          outerColors,
          innerR: 0.068,
          outerR: 0.118,
          isProduct: false,
          seed: 2.1,
          screenAnchored: Boolean(corner),
          anchorCorner: corner,
          hasAlert: alertCnt > 0,
        }
      }
    }
    if (node.kind === 'product_cluster') {
      const pl = plByName.get(node.meta?.product_line || node.label)
      const baseTint = node.color || (isDark.value ? '#60a5fa' : '#2563eb')
      const innerColors = (pl?.taskNodes || [])
        .slice(0, 7)
        .map((n) => (n.status === 'blocked' ? '#f59e0b' : baseTint))
      const outerColors = [
        ...(pl?.issueNodes || []).slice(0, 4).map(() => '#f59e0b'),
        ...(pl?.repoNodes || []).slice(0, 6).map(() => (isDark.value ? '#93c5fd' : '#475569')),
      ]
      return {
        innerColors: innerColors.length > 0 ? innerColors : [baseTint],
        outerColors,
        innerR: 0.060,
        outerR: 0.102,
        isProduct: true,
        seed: idx * 1.47 + 0.5,
      }
    }
    return undefined
  }

  for (const ring of [1, 2, 3, 4]) {
    const items = byRing[ring]
    const r = radii[ring]
    const omega = isUniverse
      ? ring === 1
        ? 0.078
        : ring === 2
          ? 0.052
          : ring === 3
            ? 0.034
            : 0
      : RING_SPEED[ring]
    const count = Math.max(items.length, 1)
    items.forEach((node, idx) => {
      const miniGalaxy = buildMiniGalaxy(node, idx)
      let angle = baseOffsets[ring] + (2 * Math.PI * idx) / count + elapsedSec * omega
      let gx = r * Math.cos(angle)
      let gz = r * Math.sin(angle)
      let p = project3D(gx, 0, gz)

      if (miniGalaxy?.screenAnchored) {
        const marginX = Math.max(106, Math.min(168, canvasW * 0.115))
        if (miniGalaxy.anchorCorner === 'top_left') {
          p = {
            sx: marginX,
            sy: Math.max(142, Math.min(206, canvasH * 0.255)),
            depth: 0.25,
            scale: 1.0,
          }
        } else {
          const rightEdge = inspectorOpen.value ? Math.max(540, canvasW - 360) : canvasW
          p = {
            sx: rightEdge - marginX,
            sy: Math.min(canvasH - 112, Math.max(canvasH * 0.74, 420)),
            depth: 0.25,
            scale: 1.0,
          }
        }
        angle = Math.atan2(p.sy - coreProj.sy, p.sx - coreProj.sx)
        gx = 0
        gz = 0
      }

      const baseR =
        node.kind === 'layer_hub'
          ? 26
          : node.kind === 'product_cluster'
            ? 22
            : ring === 1
              ? 10.2
              : ring === 2
                ? 8.5
                : ring === 3
                  ? 8.2
                  : 8.8
      const planetRadius = baseR * p.scale

      const isHovered = hoveredId.value === node.id
      const isSelected = selectedId.value === node.id
      const highlighted = fc.active && fc.highlightedIds.has(node.id)
      const dimmed = fc.active && !highlighted && !isHovered && !isSelected

      // Project nodes: show branch on hover, direct selection, or Task/Jira highlight
      let branchTag = ''
      let branchHighlighted = false
      if (node.kind === 'project' && node.id !== IDLE_REPO_CLUSTER_ID) {
        const boundBranches = fc.active ? fc.projectBranchMap.get(node.id) : undefined
        if (boundBranches && boundBranches.length > 0) {
          branchTag = boundBranches.join(', ')
          branchHighlighted = true
        } else if (isHovered || isSelected) {
          branchTag = node.meta?.default_branch || node.subtitle || 'main'
        }
      }

      const maxChars =
        isHovered || isSelected
          ? 40
          : node.kind === 'product_cluster' || node.kind === 'layer_hub'
            ? 20
            : ring === 1
              ? 13
              : ring === 3
                ? 15
                : 12
      const displayLabel = isHovered || isSelected ? node.label : truncateLabel(node.label, maxChars)
      const isMiniCluster = node.kind === 'product_cluster' || node.kind === 'layer_hub'
      const measureSubTag = branchTag || (isMiniCluster ? node.subtitle || '' : '')
      const measureRing = isMiniCluster ? 1 : ring
      const { hw, hh } = measureLabelBox(ctx, displayLabel, measureSubTag, measureRing, isHovered || isSelected || highlighted)

      // Priority determines which labels stay visible when orbital density increases (LOD)
      let priority = 180
      if (isHovered) {
        priority = 1100
      } else if (isSelected) {
        priority = 1000
      } else if (highlighted) {
        priority = 850
      } else if (node.kind === 'layer_hub') {
        priority = 840
      } else if (node.kind === 'product_cluster') {
        priority = 820
      } else if (ring === 1) {
        priority = node.status === 'blocked' ? 680 : node.status === 'in_progress' ? 650 : 610
      } else if (ring === 2) {
        priority = 540
      } else if (ring === 3) {
        if (node.id === IDLE_REPO_CLUSTER_ID) priority = 430
        else if (linked.has(node.id)) priority = 480
        else if (node.status === 'dirty') priority = 380
        else priority = 220
      } else {
        priority = node.status === 'degraded' || node.status === 'offline' ? 350 : 200
      }

      out.push({
        node,
        gx,
        gz,
        sx: p.sx,
        sy: p.sy,
        depth: p.depth,
        scale: p.scale,
        angle,
        ringRadius: r,
        planetRadius,
        miniGalaxy,
        displayLabel,
        branchTag,
        branchHighlighted,
        highlighted,
        dimmed,
        labelX: p.sx,
        labelY: p.sy - planetRadius - hh - 8,
        labelHW: hw,
        labelHH: hh,
        labelAlpha: labelAlphaMap.get(node.id) ?? 1,
        labelPriority: priority,
        leaderNeeded: false,
      })
    })
  }

  // Strict zero-overlap priority-based multi-slot placement + LOD culling
  interface PlacedBox {
    x: number
    y: number
    hw: number
    hh: number
  }
  const placedBoxes: PlacedBox[] = [
    // Reserve the central "Lagrangian" core label box so no planet label collides with it
    {
      x: coreProj.sx,
      y: coreProj.sy + 28 * coreProj.scale + 9,
      hw: 44,
      hh: 12,
    },
  ]

  const boxOverlapsPlaced = (cx: number, cy: number, hw: number, hh: number): boolean => {
    for (let i = 0; i < placedBoxes.length; i++) {
      const b = placedBoxes[i]
      if (Math.abs(cx - b.x) < hw + b.hw + 8 && Math.abs(cy - b.y) < hh + b.hh + 4) {
        return true
      }
    }
    return false
  }

  const boxOverlapsAnyPlanet = (cx: number, cy: number, hw: number, hh: number): boolean => {
    for (let i = 0; i < out.length; i++) {
      const pl = out[i]
      const minClear = pl.planetRadius + 5
      const qx = Math.max(cx - hw, Math.min(pl.sx, cx + hw))
      const qy = Math.max(cy - hh, Math.min(pl.sy, cy + hh))
      if (Math.hypot(qx - pl.sx, qy - pl.sy) < minClear) {
        return true
      }
    }
    return false
  }

  const order = out.map((_, i) => i)
  order.sort((ia, ib) => {
    const a = out[ia]
    const b = out[ib]
    if (b.labelPriority !== a.labelPriority) return b.labelPriority - a.labelPriority
    return b.scale - a.scale
  })

  let hiddenCount = 0
  const activeIds = new Set<string>()

  for (const idx of order) {
    const item = out[idx]
    activeIds.add(item.node.id)
    const isPinned = item.node.id === hoveredId.value || item.node.id === selectedId.value
    const isolatedOut = fc.active && item.dimmed && !isPinned

    const dx = item.sx - coreProj.sx
    const dy = item.sy - coreProj.sy
    const dist = Math.hypot(dx, dy) || 1
    const ux = dx / dist
    const uy = dy / dist
    const hw = item.labelHW
    const hh = item.labelHH
    const baseGap = item.planetRadius + 9

    const clampX = (x: number) => Math.max(hw + 10, Math.min(canvasW - hw - 10, x))
    const clampY = (y: number) => Math.max(60 + hh, Math.min(canvasH - hh - 10, y))

    // Satellite mini-galaxies prefer a clean centered astronomical nameplate directly below (or above) the mini-disk;
    // regular planets use radial outward-first 7-slot anti-overlap placement.
    const candidates: [number, number][] = item.miniGalaxy
      ? [
          [clampX(item.sx), clampY(item.sy + item.planetRadius + hh + 6)],
          [clampX(item.sx), clampY(item.sy - item.planetRadius - hh - 6)],
          [clampX(item.sx + item.planetRadius + hw + 10), clampY(item.sy)],
          [clampX(item.sx - item.planetRadius - hw - 10), clampY(item.sy)],
          [clampX(item.sx + ux * (baseGap + hw * Math.abs(ux))), clampY(item.sy + uy * (baseGap + hh * Math.abs(uy)))],
        ]
      : [
          [clampX(item.sx + ux * (baseGap + hw * Math.abs(ux))), clampY(item.sy + uy * (baseGap + hh * Math.abs(uy)))],
          [clampX(item.sx + ux * (baseGap + 15 + hw * Math.abs(ux))), clampY(item.sy + uy * (baseGap + 15 + hh * Math.abs(uy)))],
          [clampX(item.sx), clampY(item.sy - baseGap - hh)],
          [clampX(item.sx), clampY(item.sy + baseGap + hh)],
          [clampX(item.sx + baseGap + hw), clampY(item.sy)],
          [clampX(item.sx - baseGap - hw), clampY(item.sy)],
          [clampX(item.sx - ux * (baseGap + hw * Math.abs(ux))), clampY(item.sy - uy * (baseGap + hh * Math.abs(uy)))],
        ]

    let placed = false
    if (!isolatedOut) {
      for (const [cx, cy] of candidates) {
        if (!boxOverlapsPlaced(cx, cy, hw, hh) && !boxOverlapsAnyPlanet(cx, cy, hw, hh)) {
          item.labelX = cx
          item.labelY = cy
          placedBoxes.push({ x: cx, y: cy, hw, hh })
          placed = true
          break
        }
      }
      // Pinned (hovered/selected) node ALWAYS stays visible even in extreme zoom-out density
      if (!placed && isPinned) {
        const [cx, cy] = candidates[0]
        item.labelX = cx
        item.labelY = cy
        placedBoxes.push({ x: cx, y: cy, hw, hh })
        placed = true
      }
    }

    if (!placed) {
      item.labelX = candidates[0][0]
      item.labelY = candidates[0][1]
      if (!isolatedOut) hiddenCount++
    }

    const targetAlpha = placed ? 1 : 0
    const prevAlpha = labelAlphaMap.get(item.node.id) ?? targetAlpha
    let nextAlpha = isPinned ? 1 : prevAlpha + (targetAlpha - prevAlpha) * 0.24
    if (nextAlpha < 0.02) nextAlpha = 0
    if (nextAlpha > 0.98) nextAlpha = 1
    labelAlphaMap.set(item.node.id, nextAlpha)
    item.labelAlpha = nextAlpha

    if (nextAlpha > 0.05) {
      const qx = Math.max(item.labelX - hw, Math.min(item.sx, item.labelX + hw))
      const qy = Math.max(item.labelY - hh, Math.min(item.sy, item.labelY + hh))
      const edgeGap = Math.hypot(qx - item.sx, qy - item.sy) - item.planetRadius
      item.leaderNeeded = edgeGap > 14
    }
  }

  for (const key of labelAlphaMap.keys()) {
    if (!activeIds.has(key)) labelAlphaMap.delete(key)
  }
  hiddenLabelsCountRef.value = hiddenCount

  out.sort((a, b) => a.depth - b.depth)
  return out
}

function projectMiniLocal(item: ProjectedOrbitNode, lx: number, lz: number): { sx: number; sy: number; scale: number } {
  if (!item.miniGalaxy?.screenAnchored) {
    const p = project3D(item.gx + lx, 0, item.gz + lz)
    return { sx: p.sx, sy: p.sy, scale: p.scale }
  }
  const baseScale = Math.min(canvasW, canvasH) * 0.42 * Math.min(1.15, Math.max(0.88, cameraZoom.value))
  const sinE = Math.sin(elevAngle.value)
  const cosR = Math.cos(rollZ.value)
  const sinR = Math.sin(rollZ.value)
  const py0 = -lz * sinE
  const ux = lx * baseScale * 1.12
  const uy = -py0 * baseScale
  return {
    sx: item.sx + (ux * cosR - uy * sinR),
    sy: item.sy + (ux * sinR + uy * cosR),
    scale: item.scale,
  }
}

function drawSatelliteMiniGalaxy(
  ctx: CanvasRenderingContext2D,
  item: ProjectedOrbitNode,
  color: string,
  dark: boolean,
  isEmphasized: boolean,
  isSelectedOrHovered: boolean,
  finalAlpha: number,
) {
  const mg = item.miniGalaxy
  if (!mg) return

  ctx.save()

  // 1. Subtle tinted atmospheric cushion behind the tilted mini-galaxy disk
  const bloomR = 52 * item.scale * (isEmphasized ? 1.18 : 1.0)
  const nebula = ctx.createRadialGradient(item.sx, item.sy, 0, item.sx, item.sy, bloomR)
  nebula.addColorStop(0, dark ? `${color}55` : `${color}2a`)
  nebula.addColorStop(0.5, dark ? `${color}20` : `${color}10`)
  nebula.addColorStop(1, dark ? 'rgba(20, 21, 24, 0)' : 'rgba(243, 245, 248, 0)')
  ctx.globalAlpha = finalAlpha
  ctx.fillStyle = nebula
  ctx.beginPath()
  ctx.arc(item.sx, item.sy, bloomR, 0, Math.PI * 2)
  ctx.fill()

  // 2. Crisp 3D tilted elliptical orbital rings around this satellite galaxy's own center
  const miniRings = mg.outerColors.length > 0 ? [mg.outerR, mg.innerR] : [mg.innerR]
  const segs = 36
  for (let ri = 0; ri < miniRings.length; ri++) {
    const mr = miniRings[ri]
    ctx.beginPath()
    for (let s = 0; s <= segs; s++) {
      const a = (s / segs) * Math.PI * 2
      const p = projectMiniLocal(item, mr * Math.cos(a), mr * Math.sin(a))
      if (s === 0) ctx.moveTo(p.sx, p.sy)
      else ctx.lineTo(p.sx, p.sy)
    }
    ctx.strokeStyle = isSelectedOrHovered ? (dark ? '#ffffff' : color) : color
    ctx.globalAlpha = (isEmphasized ? (ri === 0 ? 0.45 : 0.72) : ri === 0 ? 0.24 : 0.42) * finalAlpha
    ctx.lineWidth = (isEmphasized ? 1.35 : 1.0) * item.scale
    ctx.stroke()
  }

  // 3. Delicate 2-arm logarithmic spiral micro-stars inside the satellite disk
  const dustCount = 20
  for (let i = 0; i < dustCount; i++) {
    const t = (i + 0.5) / dustCount
    const arm = i % 2
    const dr = mg.innerR * 0.34 + t * (mg.outerR * 1.04 - mg.innerR * 0.34)
    const da = mg.seed + t * 4.1 + arm * Math.PI + elapsedSec * (0.34 + (1 - t) * 0.28)
    const dp = projectMiniLocal(item, dr * Math.cos(da), dr * Math.sin(da))
    const dotR = (0.85 + (1 - t) * 0.75) * dp.scale
    ctx.fillStyle = color
    ctx.globalAlpha = (dark ? 0.52 : 0.38) * (0.68 + 0.32 * Math.sin(elapsedSec * 2 + i)) * finalAlpha
    ctx.beginPath()
    ctx.arc(dp.sx, dp.sy, dotR, 0, Math.PI * 2)
    ctx.fill()
  }

  // 4. Revolving 3D-lit miniature satellite orbs (matching the 3D sphere craft of the Main Galaxy)
  const drawMiniOrbs = (colors: string[], orbitR: number, speed: number, baseOrbR: number, phaseShift: number) => {
    const cnt = colors.length
    if (cnt === 0) return
    for (let i = 0; i < cnt; i++) {
      const a = mg.seed + phaseShift + (2 * Math.PI * i) / cnt + elapsedSec * speed
      const dp = projectMiniLocal(item, orbitR * Math.cos(a), orbitR * Math.sin(a))
      const orbR = baseOrbR * dp.scale * (isEmphasized ? 1.15 : 1.0)
      const orbColor = colors[i] || color
      const grad = ctx.createRadialGradient(
        dp.sx - orbR * 0.32,
        dp.sy - orbR * 0.32,
        orbR * 0.1,
        dp.sx,
        dp.sy,
        orbR,
      )
      grad.addColorStop(0, '#ffffff')
      grad.addColorStop(0.45, orbColor)
      grad.addColorStop(1, dark ? '#0f172a' : '#1e293b')
      ctx.fillStyle = grad
      ctx.globalAlpha = (isEmphasized ? 0.98 : 0.90) * finalAlpha
      ctx.beginPath()
      ctx.arc(dp.sx, dp.sy, orbR, 0, Math.PI * 2)
      ctx.fill()
    }
  }
  drawMiniOrbs(mg.innerColors, mg.innerR, 0.44, 3.6, 0.25)
  drawMiniOrbs(mg.outerColors, mg.outerR, 0.26, 2.8, 1.35)

  // 5. Solid jewel-like 3D shaded star core
  const coreR = 10.8 * item.scale * (isEmphasized ? 1.15 : 1.0)

  ctx.globalAlpha = finalAlpha
  const auraR = coreR * (isEmphasized ? 2.8 : 2.15)
  const auraGrad = ctx.createRadialGradient(item.sx, item.sy, coreR * 0.4, item.sx, item.sy, auraR)
  auraGrad.addColorStop(0, dark ? `${color}88` : `${color}55`)
  auraGrad.addColorStop(1, dark ? 'rgba(20, 21, 24, 0)' : 'rgba(243, 245, 248, 0)')
  ctx.fillStyle = auraGrad
  ctx.beginPath()
  ctx.arc(item.sx, item.sy, auraR, 0, Math.PI * 2)
  ctx.fill()

  const hasAlert = mg.hasAlert || Number(item.node.meta?.blocked_count || '0') > 0
  ctx.beginPath()
  ctx.arc(item.sx, item.sy, coreR + (isEmphasized ? 4.2 : 3.0), 0, Math.PI * 2)
  ctx.strokeStyle = isSelectedOrHovered
    ? dark
      ? '#ffffff'
      : '#0f172a'
    : hasAlert
      ? '#f59e0b'
      : color
  ctx.globalAlpha = (isEmphasized ? 0.95 : hasAlert ? 0.85 : 0.55) * finalAlpha
  ctx.lineWidth = isEmphasized ? 1.9 : hasAlert ? 1.6 : 1.15
  ctx.stroke()

  ctx.globalAlpha = finalAlpha
  const sphereGrad = ctx.createRadialGradient(
    item.sx - coreR * 0.34,
    item.sy - coreR * 0.34,
    coreR * 0.1,
    item.sx,
    item.sy,
    coreR,
  )
  sphereGrad.addColorStop(0, '#ffffff')
  sphereGrad.addColorStop(0.38, color)
  sphereGrad.addColorStop(1, dark ? '#0f172a' : '#1e293b')
  ctx.fillStyle = sphereGrad
  ctx.beginPath()
  ctx.arc(item.sx, item.sy, coreR, 0, Math.PI * 2)
  ctx.fill()

  ctx.restore()
}

function drawGalaxyFrame(ctx: CanvasRenderingContext2D) {
  const dark = isDark.value
  const activeSprites = dark ? darkStarSprites : lightStarSprites
  const isUniverse = viewMode.value.kind === 'universe'

  ctx.save()
  ctx.setTransform(dpr, 0, 0, dpr, 0, 0)

  // Seamless spatial backdrop matching --bg-canvas in both dark & light themes
  ctx.fillStyle = dark ? '#141518' : '#f3f5f8'
  ctx.fillRect(0, 0, canvasW, canvasH)

  // Soft atmospheric nebula bloom behind the tilted central galaxy disk
  const coreProj = project3D(0, 0, 0)
  const nebulaR = Math.min(canvasW, canvasH) * (isUniverse ? 0.52 : 0.56) * cameraZoom.value
  const bgNebula = ctx.createRadialGradient(
    coreProj.sx,
    coreProj.sy,
    nebulaR * 0.04,
    coreProj.sx,
    coreProj.sy,
    nebulaR,
  )
  if (dark) {
    bgNebula.addColorStop(0, isUniverse ? 'rgba(99, 138, 255, 0.28)' : 'rgba(99, 128, 255, 0.22)')
    bgNebula.addColorStop(0.38, 'rgba(88, 76, 188, 0.12)')
    bgNebula.addColorStop(0.72, 'rgba(30, 32, 62, 0.05)')
    bgNebula.addColorStop(1, 'rgba(20, 21, 24, 0)')
  } else {
    bgNebula.addColorStop(0, isUniverse ? 'rgba(59, 130, 246, 0.18)' : 'rgba(59, 130, 246, 0.14)')
    bgNebula.addColorStop(0.38, 'rgba(99, 102, 241, 0.075)')
    bgNebula.addColorStop(0.72, 'rgba(139, 92, 246, 0.03)')
    bgNebula.addColorStop(1, 'rgba(243, 245, 248, 0)')
  }
  ctx.fillStyle = bgNebula
  ctx.fillRect(0, 0, canvasW, canvasH)

  // Distant subtle background starfield
  for (let i = 0; i < bgStars.length; i++) {
    const s = bgStars[i]
    const tw = 0.65 + 0.35 * Math.sin(elapsedSec * 1.4 + s.phase)
    ctx.fillStyle = dark
      ? `rgba(219, 234, 254, ${(s.alpha * tw).toFixed(3)})`
      : `rgba(71, 85, 105, ${(s.alpha * tw * 0.55).toFixed(3)})`
    ctx.beginPath()
    ctx.arc(s.nx * canvasW, s.ny * canvasH, s.r, 0, Math.PI * 2)
    ctx.fill()
  }

  // Delicate concentric guide orbits for the Main Galaxy (no 4th ring-on-ring clutter)
  const steps = 96
  const visibleRings = activeVisibleRings.value
  const radii = activeRingRadii.value
  for (const ring of visibleRings) {
    const r = radii[ring]
    ctx.save()
    ctx.beginPath()
    for (let i = 0; i <= steps; i++) {
      const a = (i / steps) * Math.PI * 2
      const p = project3D(r * Math.cos(a), 0, r * Math.sin(a))
      if (i === 0) ctx.moveTo(p.sx, p.sy)
      else ctx.lineTo(p.sx, p.sy)
    }
    if (dark) {
      ctx.strokeStyle =
        ring === 1
          ? 'rgba(165, 200, 255, 0.24)'
          : ring === 3
            ? 'rgba(125, 211, 252, 0.16)'
            : 'rgba(148, 163, 235, 0.12)'
    } else {
      ctx.strokeStyle =
        ring === 1
          ? 'rgba(37, 99, 235, 0.26)'
          : ring === 3
            ? 'rgba(2, 132, 199, 0.20)'
            : 'rgba(79, 70, 229, 0.14)'
    }
    ctx.lineWidth = ring === 1 ? 1.15 : ring === 3 ? 1.0 : 0.85
    ctx.stroke()
    ctx.restore()
  }

  // Star particles: additive glow in dark mode, refined celestial ink in light mode
  ctx.globalCompositeOperation = dark ? 'lighter' : 'source-over'

  const renderParticle = (sp: StarParticle, p: ProjectedPoint) => {
    const sprite = activeSprites[sp.tint]
    if (!sprite) return
    const depthFade = Math.max(0.32, Math.min(1.2, 0.72 + p.depth * 0.38))
    const twinkle = 0.76 + 0.24 * Math.sin(elapsedSec * 2.4 + sp.twinklePhase)
    const drawR = sp.size * p.scale * (dark ? 2.1 : 1.85)
    ctx.globalAlpha = Math.min(1, sp.alpha * depthFade * twinkle * (dark ? 1 : 0.78))
    ctx.drawImage(sprite, p.sx - drawR, p.sy - drawR, drawR * 2, drawR * 2)
  }

  // Pass A: Back-hemisphere stars (depth < 0)
  const diskScale = isUniverse ? 0.84 : 1.0
  const yScale = isUniverse ? 0.88 : 1.0
  const frontStars: { sp: StarParticle; p: ProjectedPoint }[] = []
  for (let i = 0; i < starParticles.length; i++) {
    const sp = starParticles[i]
    const a = sp.angle + elapsedSec * sp.speed
    const pr = sp.r * diskScale
    const p = project3D(pr * Math.cos(a), sp.y * yScale, pr * Math.sin(a))
    if (p.depth < 0) {
      renderParticle(sp, p)
    } else {
      frontStars.push({ sp, p })
    }
  }

  // Radiant central star core
  ctx.globalAlpha = 1
  const corePulse = 1 + 0.04 * Math.sin(elapsedSec * 1.8)
  const coreOuter = (dark ? 68 : 54) * coreProj.scale * corePulse
  const coreGrad = ctx.createRadialGradient(
    coreProj.sx,
    coreProj.sy,
    0,
    coreProj.sx,
    coreProj.sy,
    coreOuter,
  )
  if (dark) {
    coreGrad.addColorStop(0, 'rgba(255, 255, 255, 1)')
    coreGrad.addColorStop(0.14, 'rgba(224, 242, 254, 0.92)')
    coreGrad.addColorStop(0.36, 'rgba(147, 197, 253, 0.42)')
    coreGrad.addColorStop(0.7, 'rgba(129, 140, 248, 0.14)')
    coreGrad.addColorStop(1, 'rgba(129, 140, 248, 0)')
  } else {
    coreGrad.addColorStop(0, 'rgba(255, 255, 255, 0.98)')
    coreGrad.addColorStop(0.16, 'rgba(37, 99, 235, 0.92)')
    coreGrad.addColorStop(0.4, 'rgba(79, 70, 229, 0.36)')
    coreGrad.addColorStop(0.72, 'rgba(99, 102, 241, 0.12)')
    coreGrad.addColorStop(1, 'rgba(99, 102, 241, 0)')
  }
  ctx.fillStyle = coreGrad
  ctx.beginPath()
  ctx.arc(coreProj.sx, coreProj.sy, coreOuter, 0, Math.PI * 2)
  ctx.fill()

  // Pass B: Front-hemisphere stars (depth >= 0)
  for (let i = 0; i < frontStars.length; i++) {
    const item = frontStars[i]
    renderParticle(item.sp, item.p)
  }

  // Switch back to crisp normal blending for interactive orbital planets & readable labels
  ctx.globalCompositeOperation = 'source-over'
  ctx.globalAlpha = 1

  const projected = computeProjectedNodes(ctx)
  projectedNodesRef.value = projected

  const projById = new Map<string, ProjectedOrbitNode>()
  for (const p of projected) {
    projById.set(p.node.id, p)
  }

  const fc = focusConstellation.value

  // Subtle curved gravitational filament anchoring corner Satellite Mini-Galaxies toward the Main Galaxy outer rim
  if (isUniverse) {
    for (const item of projected) {
      if (!item.miniGalaxy?.screenAnchored) continue
      const isEmphasized = item.node.id === hoveredId.value || item.node.id === selectedId.value
      const dimmed = fc.active && !isEmphasized
      const color = item.node.color || (dark ? '#60a5fa' : '#2563eb')
      const dx = item.sx - coreProj.sx
      const dy = item.sy - coreProj.sy
      const dist = Math.hypot(dx, dy) || 1
      const ux = dx / dist
      const uy = dy / dist
      const startX = coreProj.sx + ux * Math.min(dist * 0.56, Math.min(canvasW, canvasH) * 0.34)
      const startY = coreProj.sy + uy * Math.min(dist * 0.56, Math.min(canvasW, canvasH) * 0.28)
      const endX = item.sx - ux * 36
      const endY = item.sy - uy * 30
      const mx = (startX + endX) * 0.5 - uy * 26
      const my = (startY + endY) * 0.5 + ux * 26

      ctx.save()
      const grad = ctx.createLinearGradient(startX, startY, endX, endY)
      grad.addColorStop(0, dark ? 'rgba(147, 197, 253, 0.04)' : 'rgba(37, 99, 235, 0.05)')
      grad.addColorStop(1, color)
      ctx.strokeStyle = grad
      ctx.setLineDash([3, 5])
      ctx.lineWidth = isEmphasized ? 1.5 : 1.0
      ctx.globalAlpha = dimmed ? 0.06 : isEmphasized ? 0.62 : dark ? 0.24 : 0.22
      ctx.beginPath()
      ctx.moveTo(startX, startY)
      ctx.quadraticCurveTo(mx, my, endX, endY)
      ctx.stroke()
      ctx.restore()
    }
  }

  // Draw constellation beams ONLY when a Task, Jira Issue, or Satellite Galaxy is hovered/selected
  if (fc.active && fc.beams.length > 0) {
    for (const beam of fc.beams) {
      const fromItem = projById.get(beam.fromId)
      const toItem = projById.get(beam.toId)
      if (!fromItem || !toItem) continue

      const isIssueBeam = beam.kind === 'task_issue'
      const grad = ctx.createLinearGradient(fromItem.sx, fromItem.sy, toItem.sx, toItem.sy)
      if (isIssueBeam) {
        grad.addColorStop(0, dark ? 'rgba(251, 191, 36, 0.92)' : 'rgba(217, 119, 6, 0.90)')
        grad.addColorStop(1, dark ? 'rgba(245, 158, 11, 0.70)' : 'rgba(245, 158, 11, 0.65)')
      } else {
        grad.addColorStop(0, dark ? 'rgba(56, 189, 248, 0.92)' : 'rgba(37, 99, 235, 0.88)')
        grad.addColorStop(1, dark ? 'rgba(125, 211, 252, 0.72)' : 'rgba(2, 132, 199, 0.68)')
      }

      // Gentle outward arc through midpoint so overlapping lines stay legible
      const mx = (fromItem.sx + toItem.sx) * 0.5
      const my = (fromItem.sy + toItem.sy) * 0.5
      const dx = toItem.sx - fromItem.sx
      const dy = toItem.sy - fromItem.sy
      const len = Math.hypot(dx, dy) || 1
      const bend = Math.min(34, len * 0.14)
      const cpx = mx - (dy / len) * bend
      const cpy = my + (dx / len) * bend

      // Soft outer glow stroke
      ctx.save()
      ctx.strokeStyle = grad
      ctx.lineWidth = 4.2
      ctx.globalAlpha = dark ? 0.24 : 0.18
      ctx.lineCap = 'round'
      ctx.beginPath()
      ctx.moveTo(fromItem.sx, fromItem.sy)
      ctx.quadraticCurveTo(cpx, cpy, toItem.sx, toItem.sy)
      ctx.stroke()

      // Crisp inner beam
      ctx.lineWidth = 1.85
      ctx.globalAlpha = 0.95
      ctx.beginPath()
      ctx.moveTo(fromItem.sx, fromItem.sy)
      ctx.quadraticCurveTo(cpx, cpy, toItem.sx, toItem.sy)
      ctx.stroke()
      ctx.restore()
    }
  }

  // Render subtle leader hairlines for labels pushed away by collision avoidance
  for (const item of projected) {
    if (!item.leaderNeeded || item.labelAlpha <= 0.05) continue
    const isEmphasized = item.node.id === selectedId.value || item.node.id === hoveredId.value || item.highlighted
    const qx = Math.max(item.labelX - item.labelHW, Math.min(item.sx, item.labelX + item.labelHW))
    const qy = Math.max(item.labelY - item.labelHH, Math.min(item.sy, item.labelY + item.labelHH))
    ctx.save()
    ctx.strokeStyle = isEmphasized
      ? dark
        ? 'rgba(125, 211, 252, 0.72)'
        : 'rgba(37, 99, 235, 0.65)'
      : dark
        ? 'rgba(148, 163, 184, 0.34)'
        : 'rgba(100, 116, 139, 0.32)'
    ctx.globalAlpha = (item.dimmed ? 0.25 : 1) * item.labelAlpha
    ctx.lineWidth = isEmphasized ? 1.1 : 0.8
    ctx.beginPath()
    ctx.moveTo(item.sx, item.sy)
    ctx.lineTo(qx, qy)
    ctx.stroke()
    ctx.restore()
  }

  // Render each interactive planet OR satellite mini-galaxy
  for (const item of projected) {
    const isSelected = item.node.id === selectedId.value
    const isHovered = item.node.id === hoveredId.value
    const isEmphasized = isSelected || isHovered || item.highlighted
    const dimmed = item.dimmed || (Boolean(hoveredId.value) && !fc.active && !isHovered && !isSelected)
    const depthAlpha = Math.max(0.72, Math.min(1, 0.88 + item.depth * 0.18))
    const finalAlpha = dimmed ? depthAlpha * 0.30 : depthAlpha
    const rawColor = item.node.color || (dark ? '#8cc2e8' : '#2563eb')
    const color =
      rawColor === '#64748b' || rawColor === '#475569'
        ? dark
          ? '#94a3b8'
          : '#475569'
        : rawColor

    if (item.miniGalaxy) {
      drawSatelliteMiniGalaxy(ctx, item, color, dark, isEmphasized, isSelected || isHovered, finalAlpha)
      continue
    }

    // 3D curved wake arc behind planet along its exact inclined circular trajectory
    const wakeSpan = item.node.ring === 1 ? 0.52 : item.node.ring === 2 ? 0.38 : item.node.ring === 3 ? 0.30 : 0.24
    ctx.beginPath()
    const segs = 16
    for (let s = 0; s <= segs; s++) {
      const a = item.angle - wakeSpan * (1 - s / segs)
      const wp = project3D(item.ringRadius * Math.cos(a), 0, item.ringRadius * Math.sin(a))
      if (s === 0) ctx.moveTo(wp.sx, wp.sy)
      else ctx.lineTo(wp.sx, wp.sy)
    }
    ctx.strokeStyle = color
    ctx.globalAlpha = (isEmphasized ? 0.85 : dark ? 0.38 : 0.50) * finalAlpha
    ctx.lineWidth = (item.node.ring === 1 ? 2.5 : 1.7) * item.scale
    ctx.lineCap = 'round'
    ctx.stroke()

    // Planet outer atmospheric halo
    ctx.globalAlpha = finalAlpha
    const haloR = item.planetRadius * (isEmphasized ? 3.4 : 2.25)
    const halo = ctx.createRadialGradient(item.sx, item.sy, 0, item.sx, item.sy, haloR)
    halo.addColorStop(0, color)
    halo.addColorStop(0.45, dark ? `${color}70` : `${color}48`)
    halo.addColorStop(1, dark ? 'rgba(20, 21, 24, 0)' : 'rgba(243, 245, 248, 0)')
    ctx.fillStyle = halo
    ctx.beginPath()
    ctx.arc(item.sx, item.sy, haloR, 0, Math.PI * 2)
    ctx.fill()

    // Planet orbital ring bezel
    ctx.beginPath()
    ctx.arc(item.sx, item.sy, item.planetRadius + (isEmphasized ? 4.4 : 3.2), 0, Math.PI * 2)
    ctx.strokeStyle = isSelected || isHovered ? (dark ? '#ffffff' : '#0f172a') : color
    ctx.globalAlpha = (isEmphasized ? 0.96 : 0.62) * finalAlpha
    ctx.lineWidth = isEmphasized ? 2.0 : 1.2
    ctx.stroke()

    // 3D lit planet sphere
    ctx.globalAlpha = finalAlpha
    const sphereGrad = ctx.createRadialGradient(
      item.sx - item.planetRadius * 0.34,
      item.sy - item.planetRadius * 0.34,
      item.planetRadius * 0.12,
      item.sx,
      item.sy,
      item.planetRadius,
    )
    sphereGrad.addColorStop(0, '#ffffff')
    sphereGrad.addColorStop(0.42, color)
    sphereGrad.addColorStop(1, dark ? '#111827' : '#1e293b')
    ctx.fillStyle = sphereGrad
    ctx.beginPath()
    ctx.arc(item.sx, item.sy, item.planetRadius, 0, Math.PI * 2)
    ctx.fill()
  }

  ctx.restore()
}

function stepLoop(ts: number) {
  if (!lastFrameTs) lastFrameTs = ts
  const dt = Math.min((ts - lastFrameTs) / 1000, 0.05)
  lastFrameTs = ts

  const targetSpeed = !isOrbitRunning.value ? 0 : isHoveringNode ? 0.14 : 1
  currentSpeedFactor += (targetSpeed - currentSpeedFactor) * Math.min(1, dt * 6)
  elapsedSec += dt * currentSpeedFactor

  const canvas = canvasRef.value
  if (canvas) {
    const ctx = canvas.getContext('2d')
    if (ctx) drawGalaxyFrame(ctx)
  }
  rafId = window.requestAnimationFrame(stepLoop)
}

function resizeCanvas() {
  const el = stageRef.value
  const canvas = canvasRef.value
  if (!el || !canvas) return
  const rect = el.getBoundingClientRect()
  canvasW = Math.max(360, Math.floor(rect.width))
  canvasH = Math.max(480, Math.floor(rect.height))
  dpr = Math.min(window.devicePixelRatio || 1, 2)
  canvas.width = Math.floor(canvasW * dpr)
  canvas.height = Math.floor(canvasH * dpr)
}

function hitTestNode(clientX: number, clientY: number): ProjectedOrbitNode | null {
  const canvas = canvasRef.value
  if (!canvas) return null
  const rect = canvas.getBoundingClientRect()
  const mx = clientX - rect.left
  const my = clientY - rect.top

  // Check front-to-back
  const nodes = projectedNodesRef.value
  let best: ProjectedOrbitNode | null = null
  let bestScore = Infinity
  for (let i = nodes.length - 1; i >= 0; i--) {
    const item = nodes[i]
    const dx = mx - item.sx
    const dy = my - item.sy
    const dist = Math.hypot(dx, dy)
    const hitR = item.miniGalaxy ? Math.max(26, item.planetRadius + 8) : 24
    if (dist <= hitR && dist < bestScore) {
      bestScore = dist
      best = item
    }
  }
  return best
}

function onPointerDown(e: PointerEvent) {
  dragging = true
  dragMoved = false
  dragStartX = e.clientX
  dragStartY = e.clientY
  dragInitElev = elevAngle.value
  dragInitRoll = rollZ.value
}

function onPointerMove(e: PointerEvent) {
  if (dragging) {
    const dx = e.clientX - dragStartX
    const dy = e.clientY - dragStartY
    if (Math.hypot(dx, dy) > 4) dragMoved = true
    elevAngle.value = Math.max(0.22, Math.min(1.38, dragInitElev + dy * 0.0045))
    rollZ.value = Math.max(-0.85, Math.min(0.85, dragInitRoll + dx * 0.0045))
    return
  }
  const hit = hitTestNode(e.clientX, e.clientY)
  hoveredId.value = hit ? hit.node.id : ''
  isHoveringNode = Boolean(hit)
}

function selectNode(nodeId: string) {
  if (nodeId.startsWith(PRODUCT_CLUSTER_PREFIX)) {
    const plName = nodeId.slice(PRODUCT_CLUSTER_PREFIX.length)
    switchViewMode({ kind: 'product', name: plName })
    return
  }
  if (nodeId.startsWith(LAYER_HUB_PREFIX)) {
    const layer = nodeId.slice(LAYER_HUB_PREFIX.length) as OrbitLayerKind
    switchViewMode({ kind: 'layer', layer })
    return
  }
  if (nodeId === IDLE_REPO_CLUSTER_ID) {
    showAllRepos.value = true
    hoveredId.value = ''
    isHoveringNode = false
    return
  }
  // Cross-view navigation: if the clicked related node isn't visible in the current sub-view, jump to an appropriate view containing it
  if (!filteredRawNodes.value.some((n) => n.id === nodeId) && props.snapshot) {
    const target = props.snapshot.nodes.find((n) => n.id === nodeId)
    if (target) {
      const targetPLs =
        target.kind === 'task'
          ? [target.meta?.product_line || '未分组']
          : splitCSV(target.meta?.product_lines)
      if (targetPLs.length > 0) {
        const currentPL = viewMode.value.kind === 'product' ? viewMode.value.name : ''
        const chosen = currentPL && targetPLs.includes(currentPL) ? currentPL : targetPLs[0]
        switchViewMode({ kind: 'product', name: chosen }, nodeId)
        return
      }
      if (target.kind === 'project') {
        switchViewMode({ kind: 'layer', layer: 'repos' }, nodeId)
        return
      }
      if (target.kind === 'component') {
        switchViewMode({ kind: 'layer', layer: 'components' }, nodeId)
        return
      }
      switchViewMode({ kind: 'classic' }, nodeId)
      return
    }
  }
  selectedId.value = nodeId
  inspectorOpen.value = true
}

function clearSelectionAndClose() {
  selectedId.value = ''
  inspectorOpen.value = false
}

function onPointerUp(e: PointerEvent) {
  if (!dragging) return
  dragging = false
  if (!dragMoved) {
    const hit = hitTestNode(e.clientX, e.clientY)
    if (hit) {
      selectNode(hit.node.id)
    } else {
      clearSelectionAndClose()
    }
  }
}

function onPointerLeave() {
  dragging = false
  hoveredId.value = ''
  isHoveringNode = false
}

function onWheel(e: WheelEvent) {
  e.preventDefault()
  const delta = e.deltaY > 0 ? -0.06 : 0.06
  cameraZoom.value = Math.max(0.75, Math.min(2.2, cameraZoom.value + delta))
}

function resetCamera() {
  elevAngle.value = DEFAULT_ELEV
  rollZ.value = DEFAULT_ROLL
  cameraZoom.value = DEFAULT_ZOOM
}

async function loadRecentTasks() {
  try {
    const res = await api.listTasks({ include_archived: false })
    recentTasks.value = (res.tasks || []).slice(0, 6)
  } catch {
    // ignore transient load failure
  }
}

let resizeObs: ResizeObserver | null = null

onMounted(() => {
  darkStarSprites = buildDarkStarSprites()
  lightStarSprites = buildLightStarSprites()
  resizeCanvas()
  if (stageRef.value && typeof ResizeObserver !== 'undefined') {
    resizeObs = new ResizeObserver(() => resizeCanvas())
    resizeObs.observe(stageRef.value)
  }
  if (typeof window !== 'undefined' && window.matchMedia?.('(prefers-reduced-motion: reduce)').matches) {
    isOrbitRunning.value = false
  }
  rafId = window.requestAnimationFrame(stepLoop)
  loadRecentTasks()
})

onUnmounted(() => {
  if (rafId !== null) window.cancelAnimationFrame(rafId)
  if (resizeObs) resizeObs.disconnect()
})

const friendlyMetaEntries = computed(() => {
  const meta = selectedNode.value?.meta
  if (!meta) return []
  const labels: Record<string, string> = {
    status: '当前状态',
    priority: '优先级',
    due_date: '截止日期',
    product_line: '所属产品线',
    product_lines: '关联产品线',
    repo_group: '仓库分组',
    default_branch: '默认主分支',
    source_mode: '仓库来源',
    branch: '关联分支',
    repo_name: '项目名称',
    issue_key: '工单号',
    driver: '驱动类型',
    workstation: '所属节点',
    remote_state: '远端状态',
    agent_version: '接入方式',
    kind: '组件分类',
    os: '操作系统',
    arch: '架构',
  }
  const sourceModeMap: Record<string, string> = {
    workstation: '工作节点',
    server_local: '服务节点',
    remote_host: '远端仓库',
  }
  const kindMap: Record<string, string> = {
    code_host: '代码托管',
    workspace_repo: '项目与分支管理',
    issue_tracker: '工单系统',
    knowledge_base: '知识库',
    agent_source: 'Agent 对话源',
    workstation: '工作节点',
    auto_runner: '自主执行引擎',
    llm_provider: 'LLM 模型路由',
    bot_channel: '机器人通道',
    mcp_gateway: 'MCP 网关',
  }
  const priorityMap: Record<string, string> = {
    low: '低优先级',
    medium: '中优先级',
    high: '高优先级',
    urgent: '紧急',
  }
  const hidden = new Set([
    'task_id',
    'task_ids',
    'web_url',
    'workstation_id',
    'repo_path',
    'remote_kind',
    'state_category',
    'blocker',
    'folded_count',
    'default_branch_source',
    'product_line_source',
    'branches',
  ])
  const entries = Object.entries(meta)
    .filter(([k, v]) => !hidden.has(k) && String(v || '').trim() !== '')
    .map(([k, v]) => ({
      key: k,
      label: labels[k] || k,
      value:
        k === 'priority'
          ? priorityMap[v] || v
          : k === 'kind'
            ? kindMap[v] || v
            : k === 'source_mode'
              ? sourceModeMap[v] || v
              : v,
    }))

  const sel = selectedNode.value
  if (sel && props.snapshot) {
    const edges = props.snapshot.edges || []
    if (sel.kind === 'task') {
      const issueCnt = edges.filter((e) => e.kind === 'task_issue' && e.from_id === sel.id).length
      const projCnt = new Set(
        edges.filter((e) => e.kind === 'task_project' && e.from_id === sel.id).map((e) => e.to_id),
      ).size
      const parts: string[] = []
      if (issueCnt > 0) parts.push(`${issueCnt} 个外部工单`)
      if (projCnt > 0) parts.push(`${projCnt} 个项目`)
      entries.push({
        key: 'linked_summary',
        label: '星轨关联',
        value: parts.length > 0 ? parts.join(' · ') : '暂无关联工单或项目',
      })
    }
  }
  return entries
})

// Detailed linked items for the Inspector panel (Task/Issue -> Projects+Branches, Project -> Tasks+Branches)
const inspectorRelatedItems = computed<
  Array<{ id: string; title: string; badge: string; kind: 'task' | 'issue' | 'project' }>
>(() => {
  const sel = selectedNode.value
  if (!sel || !props.snapshot) return []
  const edges = props.snapshot.edges || []
  const nodeById = new Map<string, OrbitNode>()
  for (const n of props.snapshot.nodes) nodeById.set(n.id, n)

  const out: Array<{ id: string; title: string; badge: string; kind: 'task' | 'issue' | 'project' }> = []
  if (sel.kind === 'task') {
    for (const e of edges) {
      if (e.kind === 'task_issue' && e.from_id === sel.id) {
        const n = nodeById.get(e.to_id)
        if (n) out.push({ id: n.id, title: n.label, badge: '工单', kind: 'issue' })
      } else if (e.kind === 'task_project' && e.from_id === sel.id) {
        const n = nodeById.get(e.to_id)
        if (n) out.push({ id: n.id, title: n.label, badge: e.branch || 'main', kind: 'project' })
      }
    }
  } else if (sel.kind === 'issue') {
    const taskIds = new Set<string>()
    for (const e of edges) {
      if (e.kind === 'task_issue' && e.to_id === sel.id) {
        taskIds.add(e.from_id)
        const tn = nodeById.get(e.from_id)
        if (tn) out.push({ id: tn.id, title: tn.label, badge: '任务', kind: 'task' })
      }
    }
    for (const e of edges) {
      if (e.kind === 'task_project' && taskIds.has(e.from_id)) {
        const pn = nodeById.get(e.to_id)
        if (pn) out.push({ id: pn.id, title: pn.label, badge: e.branch || 'main', kind: 'project' })
      }
    }
  } else if (sel.kind === 'project') {
    for (const e of edges) {
      if (e.kind === 'task_project' && e.to_id === sel.id) {
        const tn = nodeById.get(e.from_id)
        if (tn) out.push({ id: tn.id, title: tn.label, badge: e.branch || 'main', kind: 'task' })
      }
    }
  }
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
    if (node.meta?.task_id) {
      return { primaryLabel: '查看所属任务', tab: 'tasks' }
    }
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
  if (node.kind === 'repo' && node.meta?.task_id) {
    return { primaryLabel: '查看所属任务', tab: 'tasks' }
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
      return { primaryLabel: '进入 Agent 对话', tab: 'agents', secondarySettingsSection: 'agent_source' }
    case 'auto_runner':
      return { primaryLabel: '进入自主执行', tab: 'runner', secondarySettingsSection: 'auto_runner' }
    case 'llm_provider':
      return { primaryLabel: '进入工作报告', tab: 'reports', secondarySettingsSection: 'llm_provider' }
    case 'bot_channel':
      return { primaryLabel: '进入工作报告', tab: 'reports', secondarySettingsSection: 'bot_channel' }
    case 'mcp_gateway':
      return {
        primaryLabel: '打开 MCP 网关配置',
        tab: 'settings',
        target: { section: 'mcp_gateway' },
      }
    default:
      return { primaryLabel: '打开接入与设置', tab: 'settings' }
  }
}

const selectedDestination = computed(() => resolveNodeDestination(selectedNode.value))

function openNodeDestination(node: OrbitNode | null) {
  if (!node) return
  if (node.id.startsWith(PRODUCT_CLUSTER_PREFIX)) {
    switchViewMode({ kind: 'product', name: node.id.slice(PRODUCT_CLUSTER_PREFIX.length) })
    return
  }
  if (node.id.startsWith(LAYER_HUB_PREFIX)) {
    switchViewMode({ kind: 'layer', layer: node.id.slice(LAYER_HUB_PREFIX.length) as OrbitLayerKind })
    return
  }
  if (node.id === IDLE_REPO_CLUSTER_ID) {
    showAllRepos.value = true
    return
  }
  if ((node.kind === 'task' || node.kind === 'issue' || node.kind === 'repo') && node.meta?.task_id) {
    emit('open-task', node.meta.task_id)
    return
  }
  const dest = resolveNodeDestination(node)
  if (!dest) return
  emit('navigate', dest.tab, dest.target)
}

const existingProductLineNames = computed<string[]>(() =>
  productLineSummaries.value.map((p) => p.name).filter((name) => name !== '未分组'),
)

const selectedNodeProductLines = computed<string[]>(() => {
  const node = selectedNode.value
  if (!node) return []
  if (node.kind === 'task') {
    const pl = (node.meta?.product_line || '').trim()
    return pl ? [pl] : []
  }
  return splitCSV(node.meta?.product_lines)
})

const selectedNodeLayer = computed<OrbitLayerKind | null>(() => {
  const node = selectedNode.value
  if (!node) return null
  if (node.kind === 'task') return 'tasks'
  if (node.kind === 'issue') return 'issues'
  if (node.kind === 'project') return 'repos'
  if (node.kind === 'component') return 'components'
  return null
})

function nodeLayerCaption(node: OrbitNode): string {
  if (node.kind === 'task') return '核心任务'
  if (node.kind === 'issue') return '外部工单'
  if (node.kind === 'project') return '项目仓库'
  if (node.kind === 'component') return '实时组件'
  if (node.kind === 'product_cluster') return '产品线星团'
  if (node.kind === 'layer_hub') return '轨道入口'
  return '星轨节点'
}

function onProductSelectChange(ev: Event) {
  const val = (ev.target as HTMLSelectElement).value
  if (!val) {
    switchViewMode({ kind: 'universe' })
  } else {
    switchViewMode({ kind: 'product', name: val })
  }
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

function formatClock(raw?: string): string {
  if (!raw) return ''
  const d = new Date(raw)
  if (Number.isNaN(d.getTime())) return ''
  return d.toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit', hour12: false })
}

const selectedProjectBranches = computed<string[]>(() => {
  const set = new Set<string>()
  const def = (selectedNode.value?.meta?.default_branch || selectedNode.value?.subtitle || '').trim()
  if (def) set.add(def)
  const raw = selectedNode.value?.meta?.branches || ''
  if (raw) {
    for (const s of raw.split(',')) {
      const t = s.trim()
      if (t) set.add(t)
    }
  }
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

function handleRefresh() {
  emit('refresh')
  loadRecentTasks()
}
</script>

<template>
  <div class="spatial-orbit" :class="{ 'is-light': !isDark, 'inspector-open': inspectorOpen }">
    <!-- Full-Bleed 3D Tilted Luminous Particle Galaxy -->
    <section class="orbit-stage" ref="stageRef">
      <canvas
        ref="canvasRef"
        class="galaxy-canvas"
        :class="{ 'is-pointer': Boolean(hoveredId) }"
        aria-label="Lagrangian 四层三维星系动态星轨"
        @pointerdown="onPointerDown"
        @pointermove="onPointerMove"
        @pointerup="onPointerUp"
        @pointerleave="onPointerLeave"
        @dblclick="(e) => { const hit = hitTestNode(e.clientX, e.clientY); if (hit) openNodeDestination(hit.node) }"
        @wheel="onWheel"
      />

      <!-- Floating quiet top toolbar -->
      <div class="stage-toolbar">
        <div class="toolbar-left">
          <div class="scope-switch" role="tablist" aria-label="多视图星轨切换">
            <button
              class="plain-tab"
              :class="{ active: viewMode.kind === 'universe' }"
              @click="switchViewMode({ kind: 'universe' })"
            >
              全部活跃
            </button>
            <div v-if="inlineProductLines.length > 0" class="pl-pills" role="group" aria-label="按业务产品线筛选">
              <button
                v-for="pl in inlineProductLines"
                :key="pl.name"
                class="pl-pill"
                :class="{ active: viewMode.kind === 'product' && viewMode.name === pl.name }"
                :title="`${pl.name}（${pl.taskNodes.length} 任务 · ${pl.repoNodes.length} 仓库）`"
                @click="switchViewMode({ kind: 'product', name: pl.name })"
              >
                <span class="pl-pill-dot" :style="{ background: pl.color }"></span>
                <span>{{ pl.name }}</span>
              </button>
              <select
                v-if="overflowProductLines.length > 0"
                class="view-select"
                :class="{ active: isOverflowProductActive }"
                aria-label="更多业务产品线"
                :value="isOverflowProductActive ? activeProductLineName : ''"
                @change="onProductSelectChange"
              >
                <option value="">更多 ({{ overflowProductLines.length }})</option>
                <option v-for="pl in overflowProductLines" :key="pl.name" :value="pl.name">
                  {{ pl.name }} · {{ pl.taskNodes.length }} 任务
                </option>
              </select>
            </div>
            <span class="sep">|</span>
            <button
              class="plain-tab"
              :class="{ active: viewMode.kind === 'layer' && viewMode.layer === 'tasks' }"
              @click="switchViewMode({ kind: 'layer', layer: 'tasks' })"
            >
              任务 <span class="tab-count tabular">{{ layerCounts.tasks }}</span>
            </button>
            <button
              class="plain-tab"
              :class="{ active: viewMode.kind === 'layer' && viewMode.layer === 'issues' }"
              @click="switchViewMode({ kind: 'layer', layer: 'issues' })"
            >
              工单 <span class="tab-count tabular">{{ layerCounts.issues }}</span>
            </button>
            <button
              class="plain-tab"
              :class="{ active: viewMode.kind === 'layer' && viewMode.layer === 'repos' }"
              @click="switchViewMode({ kind: 'layer', layer: 'repos' })"
            >
              仓库 <span class="tab-count tabular">{{ layerCounts.repos }}</span>
            </button>
            <button
              class="plain-tab"
              :class="{ active: viewMode.kind === 'layer' && viewMode.layer === 'components' }"
              @click="switchViewMode({ kind: 'layer', layer: 'components' })"
            >
              组件 <span class="tab-count tabular">{{ layerCounts.components }}</span>
            </button>
            <span class="sep">|</span>
            <button
              class="plain-tab"
              :class="{ active: viewMode.kind === 'classic' }"
              @click="switchViewMode({ kind: 'classic' })"
            >
              全景
            </button>
          </div>
          <template v-if="viewMode.kind === 'classic'">
            <button
              class="plain-ctrl"
              :class="{ active: scope === 'active' }"
              @click="scope = scope === 'all' ? 'active' : 'all'"
            >
              <span>{{ scope === 'all' ? '隐藏组件层' : '显示组件层' }}</span>
            </button>
            <button
              v-if="ring3IdleCount > 0"
              class="plain-ctrl"
              :class="{ active: showAllRepos }"
              :title="showAllRepos ? '折叠未关联活跃任务的仓库以减少拥挤' : '展开全部非活跃仓库'"
              @click="showAllRepos = !showAllRepos"
            >
              <span>{{ showAllRepos ? '仅看关联仓库' : `展开其余仓库 (+${ring3IdleCount})` }}</span>
            </button>
          </template>
        </div>

        <div class="stage-controls">
          <button
            class="plain-ctrl"
            :title="isOrbitRunning ? '暂停星系公转' : '恢复星系公转'"
            @click="isOrbitRunning = !isOrbitRunning"
          >
            <PhPause v-if="isOrbitRunning" :size="14" weight="bold" />
            <PhPlay v-else :size="14" weight="fill" />
            <span>{{ isOrbitRunning ? '公转中' : '已暂停' }}</span>
          </button>
          <button class="plain-ctrl" title="重置 3D 视角" @click="resetCamera">
            <PhCompass :size="15" />
            <span>重置视角</span>
          </button>
          <button class="plain-ctrl" :disabled="loading" @click="handleRefresh">
            <PhArrowsClockwise :size="15" :class="{ spinning: loading }" />
            <span>刷新</span>
          </button>
          <button
            class="plain-ctrl sidebar-toggle"
            :class="{ active: inspectorOpen }"
            :title="inspectorOpen ? '收起侧边栏' : '展开侧边栏'"
            @click="inspectorOpen = !inspectorOpen"
          >
            <PhSidebarSimple :size="15" :weight="inspectorOpen ? 'fill' : 'regular'" />
            <span>{{ inspectorOpen ? '收起详情' : '展开详情' }}</span>
          </button>
        </div>
      </div>

      <!-- Native Retina-sharp DOM overlay labels synced 60fps to 3D projected planets -->
      <div class="planet-labels-layer" aria-label="轨道节点标签">
        <div
          class="core-dom-label"
          :style="{
            transform: `translate3d(${coreScreenRef.sx.toFixed(1)}px, ${(coreScreenRef.sy + 28 * coreScreenRef.scale).toFixed(1)}px, 0) translate(-50%, 0)`,
          }"
        >
          {{ viewCenterLabel }}
        </div>

        <button
          v-for="item in projectedNodesRef"
          :key="item.node.id"
          class="planet-dom-label"
          :class="[
            `ring-${item.node.ring}`,
            {
              active: selectedId === item.node.id,
              highlighted: item.highlighted,
              dimmed: item.dimmed,
              hovered: hoveredId === item.node.id,
              primary: item.node.ring === 1 || item.node.kind === 'product_cluster' || item.node.kind === 'layer_hub',
            },
          ]"
          :data-node-id="item.node.id"
          :data-sx="item.sx.toFixed(2)"
          :data-sy="item.sy.toFixed(2)"
          :title="item.branchTag ? `${item.node.label} (${item.branchTag})` : item.node.label"
          :style="{
            transform: `translate3d(${item.labelX.toFixed(1)}px, ${item.labelY.toFixed(1)}px, 0) translate(-50%, -50%)`,
            opacity: item.labelAlpha.toFixed(3),
            pointerEvents: item.labelAlpha > 0.35 ? 'auto' : 'none',
            zIndex: hoveredId === item.node.id ? 30 : selectedId === item.node.id ? 25 : item.highlighted ? 18 : 10,
          }"
          @click="selectNode(item.node.id)"
          @dblclick="openNodeDestination(item.node)"
          @mouseenter="hoveredId = item.node.id; isHoveringNode = true"
          @mouseleave="hoveredId = ''; isHoveringNode = false"
        >
          <span class="label-main">
            <span
              v-if="item.node.kind === 'product_cluster' || item.node.kind === 'layer_hub'"
              class="cluster-dot"
              :style="{ background: item.node.color || 'var(--accent-primary)' }"
            ></span>
            {{ hoveredId === item.node.id ? item.node.label : item.displayLabel }}
          </span>
          <span
            v-if="item.branchTag"
            class="label-branch"
            :class="{ emphasized: item.branchHighlighted }"
          >
            {{ item.branchTag }}
          </span>
          <span
            v-else-if="(item.node.kind === 'product_cluster' || item.node.kind === 'layer_hub') && item.node.subtitle"
            class="label-cluster-sub"
          >
            {{ item.node.subtitle }}
          </span>
          <span
            v-if="item.node.kind === 'layer_hub' && hoveredId === item.node.id && item.node.meta?.preview_items"
            class="label-cluster-preview"
          >
            <span class="preview-line">
              {{ item.node.meta.preview_label || '包含' }}：{{ item.node.meta.preview_items }}
            </span>
          </span>
          <span
            v-else-if="item.node.kind === 'product_cluster' && hoveredId === item.node.id"
            class="label-cluster-preview"
          >
            <span v-if="item.node.meta?.repo_preview" class="preview-line">
              仓库：{{ item.node.meta.repo_preview }}
            </span>
            <span v-if="item.node.meta?.issue_preview" class="preview-line">
              工单：{{ item.node.meta.issue_preview }}
            </span>
            <span v-if="item.node.meta?.task_preview" class="preview-line">
              任务：{{ item.node.meta.task_preview }}
            </span>
          </span>
          <span
            v-else-if="hoveredId === item.node.id && item.node.subtitle && item.node.subtitle.trim() !== statusLabel(item.node.status)"
            class="label-sub"
          >
            {{ item.node.subtitle }}
          </span>
        </button>
      </div>

      <!-- Quiet bottom-left spatial caption -->
      <div class="stage-footer-legend">
        <span>{{ viewLegendText }}</span>
        <span v-if="hiddenLabelsCountRef > 0" class="footer-note">
          · 已收敛 {{ hiddenLabelsCountRef }} 个次要标签（悬停或放大查看）
        </span>
      </div>
    </section>

    <!-- Collapsible Right Overlay Inspector Drawer (collapsed by default, auto-expands on node click) -->
    <aside v-if="inspectorOpen" class="orbit-inspector">
      <div class="inspector-header">
        <span class="section-caption">星轨详情</span>
        <button
          class="plain-ctrl"
          title="收起侧边栏"
          @click="inspectorOpen = false"
        >
          <PhX :size="15" />
          <span>收起</span>
        </button>
      </div>

      <div class="kpi-strip" v-if="snapshot">
        <div class="kpi-item">
          <strong class="tabular">{{ snapshot.stats.active_tasks }}</strong>
          <span>进行中</span>
        </div>
        <div class="kpi-item">
          <strong class="tabular" :class="{ 'kpi-alert': snapshot.stats.blocked_tasks > 0 }">
            {{ snapshot.stats.blocked_tasks }}
          </strong>
          <span>阻塞</span>
        </div>
        <div class="kpi-item">
          <strong class="tabular">{{ snapshot.stats.enabled_components }}</strong>
          <span>组件就绪</span>
        </div>
      </div>

      <div class="hairline-divider"></div>

      <div class="inspector-section">
        <div class="section-caption">当前焦点</div>

        <template v-if="selectedNode">
          <h2 class="focus-title">{{ selectedNode.label }}</h2>
          <div class="focus-meta">
            <span class="dot" :style="{ background: selectedNode.color || 'var(--accent-emerald)' }"></span>
            <span>{{ statusLabel(selectedNode.status) }}</span>
            <span>· {{ nodeLayerCaption(selectedNode) }}</span>
          </div>

          <p
            v-if="selectedNode.subtitle && selectedNode.subtitle.trim() !== statusLabel(selectedNode.status)"
            class="focus-desc"
          >
            {{ selectedNode.subtitle }}
          </p>

          <!-- Cross-view linked navigation pills -->
          <div
            v-if="selectedNodeProductLines.length > 0 || selectedNodeLayer || viewMode.kind !== 'universe'"
            class="cross-view-box"
          >
            <div class="section-caption">跨视图联动</div>
            <div class="cross-view-pills">
              <button
                v-for="pl in selectedNodeProductLines"
                :key="pl"
                v-show="!(viewMode.kind === 'product' && viewMode.name === pl)"
                class="cross-view-pill"
                @click="switchViewMode({ kind: 'product', name: pl }, selectedNode.id)"
              >
                进入 {{ pl }} 产品线星轨
              </button>
              <button
                v-if="selectedNodeLayer && !(viewMode.kind === 'layer' && viewMode.layer === selectedNodeLayer)"
                class="cross-view-pill"
                @click="switchViewMode({ kind: 'layer', layer: selectedNodeLayer }, selectedNode.id)"
              >
                在{{ LAYER_LABELS[selectedNodeLayer] }}查看
              </button>
              <button
                v-if="viewMode.kind !== 'universe'"
                class="cross-view-pill muted-pill"
                @click="switchViewMode({ kind: 'universe' })"
              >
                返回全部活跃
              </button>
            </div>
          </div>

          <dl v-if="friendlyMetaEntries.length > 0" class="kv-list">
            <div v-for="entry in friendlyMetaEntries" :key="entry.key" class="kv-row">
              <dt>{{ entry.label }}</dt>
              <dd>{{ entry.value }}</dd>
            </div>
          </dl>

          <!-- Task-level Manual Product Line Editor -->
          <div v-if="selectedNode.kind === 'task' && selectedNode.meta?.task_id" class="project-branch-box">
            <div class="branch-box-head">
              <span class="section-caption">所属产品线</span>
              <span class="branch-source-tag">
                {{ selectedNode.meta?.product_line_source === 'manual' ? '已手动指定' : '自动归属' }}
              </span>
            </div>
            <div class="branch-box-row">
              <input
                v-model="taskProductLineDraft"
                list="orbit-product-line-options"
                placeholder="输入或选择产品线名称"
                @keyup.enter="saveOrbitTaskProductLine(false)"
              />
              <datalist id="orbit-product-line-options">
                <option v-for="pl in existingProductLineNames" :key="pl" :value="pl" />
              </datalist>
            </div>
            <div class="branch-box-actions">
              <button
                class="primary"
                style="padding: 5px 12px; font-size: 12.5px"
                :disabled="savingTaskProductLine || !taskProductLineDraft.trim()"
                @click="saveOrbitTaskProductLine(false)"
              >
                {{ savingTaskProductLine ? '保存中…' : '保存归属' }}
              </button>
              <button
                v-if="selectedNode.meta?.product_line_source === 'manual'"
                class="ghost"
                style="padding: 5px 10px; font-size: 12.5px"
                :disabled="savingTaskProductLine"
                @click="saveOrbitTaskProductLine(true)"
              >
                恢复自动
              </button>
            </div>
            <div v-if="taskProductLineHint" class="branch-hint">{{ taskProductLineHint }}</div>
          </div>

          <!-- Project-level Manual Main Branch Editor -->
          <div v-if="selectedNode.kind === 'project'" class="project-branch-box">
            <div class="branch-box-head">
              <span class="section-caption">手动指定主分支</span>
              <span class="branch-source-tag">
                {{ selectedNode.meta?.default_branch_source === 'manual' ? '已手动指定' : '自动识别' }}
              </span>
            </div>
            <div class="branch-box-row">
              <select
                v-if="!projectBranchCustomMode"
                :value="projectMainBranchDraft"
                @change="onOrbitBranchSelectChange"
              >
                <option v-for="b in selectedProjectBranches" :key="b" :value="b">{{ b }}</option>
                <option value="__custom__">+ 手动输入其他分支名…</option>
              </select>
              <input
                v-else
                v-model="projectMainBranchDraft"
                placeholder="输入自定义主分支名"
                @keyup.enter="saveOrbitProjectMainBranch(false)"
              />
            </div>
            <div class="branch-box-actions">
              <button
                class="primary"
                style="padding: 5px 12px; font-size: 12.5px"
                :disabled="savingProjectBranch || !projectMainBranchDraft.trim()"
                @click="saveOrbitProjectMainBranch(false)"
              >
                {{ savingProjectBranch ? '保存中…' : '保存主分支' }}
              </button>
              <button
                v-if="projectBranchCustomMode"
                class="ghost"
                style="padding: 5px 10px; font-size: 12.5px"
                @click="
                  projectBranchCustomMode = false;
                  projectMainBranchDraft = selectedNode.meta?.default_branch || selectedNode.subtitle || 'main'
                "
              >
                返回列表
              </button>
              <button
                v-if="selectedNode.meta?.default_branch_source === 'manual'"
                class="ghost"
                style="padding: 5px 10px; font-size: 12.5px"
                :disabled="savingProjectBranch"
                @click="saveOrbitProjectMainBranch(true)"
              >
                恢复自动
              </button>
            </div>
            <div v-if="projectBranchHint" class="branch-hint">{{ projectBranchHint }}</div>
          </div>

          <div v-if="inspectorRelatedItems.length > 0" class="related-block">
            <div class="section-caption">
              {{ selectedNode.kind === 'project' ? '关联任务与分支' : '关联工单 / 项目分支' }}
            </div>
            <div class="related-list">
              <button
                v-for="(rel, idx) in inspectorRelatedItems"
                :key="`${rel.id}-${rel.badge}-${idx}`"
                class="related-chip"
                @click="selectNode(rel.id)"
              >
                <span class="related-title">{{ rel.title }}</span>
                <code class="related-branch">{{ rel.badge }}</code>
              </button>
            </div>
          </div>

          <div class="focus-actions">
            <button
              v-if="selectedDestination"
              class="text-link"
              @click="openNodeDestination(selectedNode)"
            >
              <span>{{ selectedDestination.primaryLabel }}</span>
              <PhArrowRight :size="15" />
            </button>
            <a
              v-if="selectedNode.meta?.web_url"
              :href="selectedNode.meta.web_url"
              target="_blank"
              rel="noopener"
              class="text-link"
            >
              <span>外部链接</span>
              <PhArrowUpRight :size="15" />
            </a>
            <button
              v-if="selectedDestination?.secondarySettingsSection"
              class="text-link secondary-link"
              @click="emit('navigate', 'settings', selectedDestination.secondarySettingsSection)"
            >
              <span>组件配置</span>
            </button>
          </div>
        </template>

        <p v-else class="muted" style="margin: 8px 0 0; font-size: 13px">
          中心主星系展示当前全部活跃任务、工单与关联仓库；点击顶部产品线可按业务线聚焦，点击周边伴星系可展开全量仓库或系统组件。
        </p>
      </div>

      <div class="hairline-divider"></div>

      <div class="inspector-section feed-section">
        <div class="section-caption">近期动态</div>
        <div v-if="recentTasks.length === 0" class="muted" style="font-size: 13px">
          暂无活跃任务动态。
        </div>
        <ul v-else class="activity-list">
          <li
            v-for="t in recentTasks"
            :key="t.id"
            class="activity-row"
            @click="emit('open-task', t.id)"
          >
            <span class="activity-time tabular">{{ formatClock(t.updated_at) || '今日' }}</span>
            <span class="activity-title">{{ t.title }}</span>
          </li>
        </ul>
      </div>
    </aside>
  </div>
</template>

<style scoped>
.spatial-orbit {
  position: relative;
  flex: 1;
  display: block;
  min-height: calc(100vh - 58px);
  background: var(--bg-canvas);
  overflow: hidden;
}

.orbit-stage {
  position: relative;
  width: 100%;
  min-width: 0;
  min-height: calc(100vh - 58px);
  overflow: hidden;
  user-select: none;
}

.toolbar-left {
  display: inline-flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 16px;
  pointer-events: auto;
}

.ring-legend {
  font-size: 12px;
  color: var(--text-muted);
  letter-spacing: 0.02em;
}

.sidebar-toggle.active {
  background: var(--bg-active);
  color: var(--accent-primary);
}

.galaxy-canvas {
  position: absolute;
  inset: 0;
  width: 100%;
  height: 100%;
  display: block;
  cursor: grab;
}

.galaxy-canvas:active {
  cursor: grabbing;
}

.galaxy-canvas.is-pointer {
  cursor: pointer;
}

.stage-toolbar {
  position: relative;
  z-index: 2;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  padding: 22px 28px 0;
  pointer-events: none;
}

.scope-switch,
.stage-controls {
  pointer-events: auto;
}

.scope-switch {
  display: inline-flex;
  align-items: center;
  gap: 10px;
}

.sep {
  color: var(--text-muted);
  font-size: 13px;
}

.plain-tab {
  background: transparent;
  padding: 2px 0;
  font-size: 14px;
  font-weight: 500;
  color: var(--text-muted);
  border-radius: 0;
}

.plain-tab:hover {
  background: transparent;
  color: var(--text-secondary);
}

.plain-tab.active {
  color: var(--text-primary);
  font-weight: 600;
}

.tab-count {
  font-size: 11.5px;
  font-weight: 500;
  color: var(--text-muted);
  margin-left: 2px;
}

.plain-tab.active .tab-count {
  color: var(--accent-primary);
}

.pl-pills {
  display: inline-flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px;
}

.pl-pill {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  padding: 2px 9px;
  border-radius: 999px;
  border: 1px solid var(--hairline);
  background: transparent;
  font-size: 12.5px;
  font-weight: 500;
  color: var(--text-secondary);
  cursor: pointer;
  transition: background 0.14s ease, border-color 0.14s ease, color 0.14s ease;
}

.pl-pill:hover {
  background: var(--bg-subtle-hover);
  color: var(--text-primary);
}

.pl-pill.active {
  background: var(--bg-active);
  border-color: var(--accent-primary);
  color: var(--text-primary);
  font-weight: 600;
}

.pl-pill-dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  flex-shrink: 0;
}

.stage-footer-legend {
  position: absolute;
  left: 28px;
  bottom: 18px;
  z-index: 2;
  font-size: 12px;
  color: var(--text-muted);
  letter-spacing: 0.015em;
  pointer-events: none;
  user-select: none;
}

.footer-note {
  opacity: 0.85;
}

.view-select {
  background: transparent;
  border: 1px solid var(--hairline);
  border-radius: 6px;
  padding: 2px 8px;
  font-size: 13px;
  font-weight: 500;
  color: var(--text-secondary);
  cursor: pointer;
}

.view-select:hover {
  border-color: var(--text-muted);
  color: var(--text-primary);
}

.view-select.active {
  border-color: var(--accent-primary);
  color: var(--text-primary);
  font-weight: 600;
}

.stage-controls {
  display: inline-flex;
  align-items: center;
  gap: 12px;
}

.plain-ctrl {
  background: transparent;
  padding: 4px 8px;
  font-size: 13px;
  color: var(--text-secondary);
  border-radius: 6px;
}

.plain-ctrl:hover {
  background: var(--bg-subtle-hover);
  color: var(--text-primary);
}

.spinning {
  animation: spin 1s linear infinite;
}

@keyframes spin {
  to {
    transform: rotate(360deg);
  }
}

.planet-labels-layer {
  position: absolute;
  inset: 0;
  z-index: 1;
  pointer-events: none;
  overflow: hidden;
}

.core-dom-label {
  position: absolute;
  top: 0;
  left: 0;
  font-size: 13px;
  font-weight: 600;
  letter-spacing: 0.02em;
  color: rgba(242, 243, 245, 0.92);
  text-shadow: 0 1px 6px rgba(10, 11, 16, 0.98), 0 0 14px rgba(10, 11, 16, 0.95);
  pointer-events: none;
  user-select: none;
  will-change: transform;
}

.planet-dom-label {
  position: absolute;
  top: 0;
  left: 0;
  z-index: 1;
  display: inline-flex;
  flex-direction: column;
  align-items: center;
  gap: 2px;
  pointer-events: auto;
  background: transparent;
  border: none;
  border-radius: 6px;
  padding: 2px 4px;
  font-size: 12px;
  font-weight: 500;
  line-height: 1.25;
  color: #eef1f6;
  text-align: center;
  text-shadow: 0 1px 4px rgba(10, 11, 16, 0.96), 0 0 12px rgba(10, 11, 16, 0.9);
  white-space: nowrap;
  cursor: pointer;
  will-change: transform;
  transition: background 0.14s ease, color 0.14s ease, box-shadow 0.14s ease;
}

.planet-dom-label.ring-1,
.planet-dom-label.primary {
  font-size: 13px;
  font-weight: 600;
  color: #ffffff;
}

.planet-dom-label.ring-2,
.planet-dom-label.ring-3 {
  font-size: 11.5px;
}

.planet-dom-label.ring-4 {
  font-size: 12px;
}

.planet-dom-label.active,
.planet-dom-label.highlighted {
  z-index: 6;
  color: #ffffff;
  font-weight: 600;
}

.planet-dom-label.dimmed {
  opacity: 0.32;
}

.planet-dom-label:hover,
.planet-dom-label.hovered {
  z-index: 20;
  opacity: 1;
  max-width: 340px;
  white-space: normal;
  padding: 7px 12px;
  border-radius: 8px;
  background: rgba(22, 25, 32, 0.95);
  color: #ffffff;
  text-shadow: none;
  box-shadow: 0 10px 28px rgba(0, 0, 0, 0.55);
}

.spatial-orbit.is-light .core-dom-label {
  color: #1e293b;
  text-shadow: 0 0 6px rgba(243, 245, 248, 0.98), 0 0 12px rgba(243, 245, 248, 0.94);
}

.spatial-orbit.is-light .planet-dom-label {
  background: transparent;
  border: none;
  box-shadow: none;
  color: #1e293b;
  text-shadow: 0 0 6px rgba(243, 245, 248, 0.98), 0 0 12px rgba(243, 245, 248, 0.95);
}

.spatial-orbit.is-light .planet-dom-label.primary {
  color: #0f172a;
}

.spatial-orbit.is-light .planet-dom-label.active,
.spatial-orbit.is-light .planet-dom-label.highlighted {
  color: #2563eb;
  font-weight: 600;
}

.spatial-orbit.is-light .planet-dom-label:hover,
.spatial-orbit.is-light .planet-dom-label.hovered {
  background: rgba(255, 255, 255, 0.96);
  border: none;
  color: #0f172a;
  text-shadow: none;
  box-shadow: 0 10px 28px rgba(15, 23, 42, 0.14);
}

.label-main {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  word-break: break-word;
}

.cluster-dot {
  width: 6.5px;
  height: 6.5px;
  border-radius: 50%;
  flex-shrink: 0;
  box-shadow: 0 0 6px currentColor;
}

.label-branch {
  font-family: var(--font-mono);
  font-size: 11px;
  font-weight: 500;
  line-height: 1.2;
  color: rgba(186, 230, 253, 0.72);
}

.spatial-orbit.is-light .label-branch {
  color: #64748b;
}

.label-branch.emphasized {
  padding: 1px 6px;
  border-radius: 4px;
  background: rgba(56, 189, 248, 0.22);
  color: #7dd3fc;
  font-weight: 600;
  text-shadow: none;
}

.spatial-orbit.is-light .label-branch.emphasized {
  background: rgba(37, 99, 235, 0.14);
  color: #1d4ed8;
}

.label-sub {
  font-size: 12px;
  font-weight: 400;
  color: var(--text-secondary);
  line-height: 1.45;
  text-shadow: none;
  word-break: break-word;
}

.label-cluster-sub {
  font-size: 11px;
  font-weight: 500;
  line-height: 1.25;
  color: rgba(203, 213, 225, 0.88);
  letter-spacing: 0.01em;
}

.spatial-orbit.is-light .label-cluster-sub {
  color: #475569;
}

.label-cluster-preview {
  display: flex;
  flex-direction: column;
  align-items: flex-start;
  gap: 2px;
  margin-top: 4px;
  padding-top: 4px;
  border-top: 1px solid rgba(148, 163, 184, 0.22);
  font-size: 11px;
  font-weight: 400;
  line-height: 1.4;
  text-align: left;
  color: rgba(226, 232, 240, 0.9);
  text-shadow: none;
}

.spatial-orbit.is-light .label-cluster-preview {
  border-top-color: rgba(15, 23, 42, 0.1);
  color: #334155;
}

.preview-line {
  word-break: break-word;
}

.cross-view-box {
  display: flex;
  flex-direction: column;
  gap: 8px;
  margin-top: 4px;
}

.cross-view-pills {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}

.cross-view-pill {
  padding: 4px 10px;
  border-radius: 999px;
  border: 1px solid var(--hairline);
  background: var(--bg-surface);
  color: var(--accent-primary);
  font-size: 12px;
  font-weight: 500;
  cursor: pointer;
  transition: background 0.14s ease, border-color 0.14s ease;
}

.cross-view-pill:hover {
  background: var(--bg-active);
  border-color: var(--accent-primary);
}

.cross-view-pill.muted-pill {
  color: var(--text-secondary);
}

/* Right Collapsible Overlay Inspector */
.orbit-inspector {
  position: absolute;
  top: 0;
  right: 0;
  bottom: 0;
  width: 360px;
  max-width: 92vw;
  background: var(--bg-panel);
  border-left: 1px solid var(--hairline);
  box-shadow: -12px 0 32px rgba(0, 0, 0, 0.16);
  padding: 20px 24px 28px;
  display: flex;
  flex-direction: column;
  gap: 20px;
  z-index: 12;
  overflow-y: auto;
}

.inspector-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.related-block {
  display: flex;
  flex-direction: column;
  gap: 8px;
  margin-top: 6px;
}

.related-list {
  display: flex;
  flex-direction: column;
  gap: 6px;
  max-height: 180px;
  overflow-y: auto;
}

.related-chip {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  padding: 6px 10px;
  border-radius: 7px;
  background: var(--bg-surface);
  color: var(--text-primary);
  font-size: 12.5px;
  text-align: left;
  cursor: pointer;
}

.related-chip:hover {
  background: var(--bg-active);
}

.related-title {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.related-branch {
  flex-shrink: 0;
  font-size: 11px;
  color: var(--accent-primary);
}

.project-branch-box {
  display: flex;
  flex-direction: column;
  gap: 8px;
  margin-top: 6px;
  padding: 12px;
  border-radius: 8px;
  background: var(--bg-surface);
}

.branch-box-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.branch-source-tag {
  font-size: 11.5px;
  color: var(--accent-primary);
}

.branch-box-row input,
.branch-box-row select {
  width: 100%;
  font-family: var(--font-mono);
  font-size: 12.5px;
}

.branch-box-actions {
  display: flex;
  align-items: center;
  gap: 8px;
}

.branch-hint {
  font-size: 12px;
  color: var(--accent-emerald);
}

.kpi-strip {
  display: grid;
  grid-template-columns: repeat(3, 1fr);
  gap: 12px;
  text-align: center;
}

.kpi-item {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 4px;
}

.kpi-item strong {
  font-size: 28px;
  font-weight: 600;
  line-height: 1.1;
  color: var(--text-primary);
}

.kpi-item strong.kpi-alert {
  color: var(--accent-rose);
}

.kpi-item span {
  font-size: 13px;
  color: var(--text-secondary);
}

.inspector-section {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.section-caption {
  font-size: 13px;
  font-weight: 500;
  color: var(--text-muted);
}

.focus-title {
  margin: 0;
  font-size: 20px;
  font-weight: 600;
  color: var(--text-primary);
  line-height: 1.35;
}

.focus-meta {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 13px;
  color: var(--text-secondary);
}

.focus-desc {
  margin: 4px 0 0;
  font-size: 14px;
  line-height: 1.65;
  color: var(--text-secondary);
}

.kv-list {
  margin: 6px 0 0;
  padding: 0;
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.kv-row {
  display: flex;
  justify-content: space-between;
  align-items: baseline;
  gap: 12px;
  font-size: 13px;
}

.kv-row dt {
  color: var(--text-muted);
}

.kv-row dd {
  margin: 0;
  color: var(--text-primary);
  text-align: right;
  word-break: break-all;
}

.focus-actions {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 18px;
  margin-top: 6px;
}

.secondary-link {
  color: var(--text-secondary);
  font-size: 13px;
}

.secondary-link:hover {
  color: var(--text-primary);
}

.feed-section {
  flex: 1;
}

.activity-list {
  list-style: none;
  margin: 2px 0 0;
  padding: 0;
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.activity-row {
  display: flex;
  align-items: baseline;
  gap: 14px;
  cursor: pointer;
  padding: 4px 6px;
  margin: 0 -6px;
  border-radius: 6px;
  transition: background 0.14s ease;
}

.activity-row:hover {
  background: var(--bg-subtle);
}

.activity-time {
  font-size: 13px;
  color: var(--text-muted);
  flex-shrink: 0;
  width: 44px;
}

.activity-title {
  font-size: 14px;
  color: var(--text-secondary);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.activity-row:hover .activity-title {
  color: var(--text-primary);
}

@media (max-width: 1024px) {
  .spatial-orbit {
    grid-template-columns: 1fr;
  }
  .orbit-stage {
    min-height: 540px;
  }
  .orbit-inspector {
    border-left: none;
    border-top: 1px solid var(--hairline);
  }
}
</style>
