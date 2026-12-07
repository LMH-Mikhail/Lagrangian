import type { AppConfig, OrbitConfig, OrbitNode, OrbitSectorConfig, OrbitSnapshot } from '../types/models'

export type OrbitSectorKey = 'tasks' | 'products' | 'components' | 'repos' | 'issues'

export interface OrbitSectorMeta {
  key: OrbitSectorKey
  title: string
  subtitle: string
}

export const ORBIT_SECTORS: OrbitSectorMeta[] = [
  { key: 'tasks', title: '活跃任务', subtitle: '未归档任务节点（默认按任务创建时间排布）' },
  { key: 'products', title: '业务产品线', subtitle: '按任务与仓库聚合的产品线星系' },
  { key: 'components', title: '系统组件', subtitle: '工作站节点、外部连接、知识库与平台核心模块' },
  { key: 'repos', title: '代码仓库', subtitle: '全部已索引代码仓库（默认按加入时间排布，可按层分配）' },
  { key: 'issues', title: '外部工单', subtitle: '待跟进外部工单节点（关联任务保持引力连线）' },
]

const DEFAULT_RING_CAPS = [4, 8, 12, 16, 20]

export function defaultRingCapacities(ringCount: number): number[] {
  const n = Math.max(1, Math.min(5, Math.floor(ringCount || 2)))
  return Array.from({ length: n }, (_, i) => DEFAULT_RING_CAPS[i] ?? 20)
}

export function defaultOrbitSectorConfig(): OrbitSectorConfig {
  return {
    ring_count: 2,
    ring_capacities: defaultRingCapacities(2),
    sort_order: 'newest_first',
    node_rings: {},
  }
}

export function normalizeOrbitSectorConfig(raw?: Partial<OrbitSectorConfig> | null): OrbitSectorConfig {
  const ringCount = Math.max(1, Math.min(5, Math.floor(raw?.ring_count || 2)))
  const defaults = defaultRingCapacities(ringCount)
  const caps: number[] = []
  for (let i = 0; i < ringCount; i++) {
    const v = raw?.ring_capacities?.[i]
    const n = typeof v === 'number' && Number.isFinite(v) ? Math.floor(v) : defaults[i]
    caps.push(Math.max(1, Math.min(100, n)))
  }
  const sortOrder: 'newest_first' | 'oldest_first' =
    raw?.sort_order === 'oldest_first' ? 'oldest_first' : 'newest_first'
  const nodeRings: Record<string, number> = {}
  if (raw?.node_rings) {
    for (const [k, v] of Object.entries(raw.node_rings)) {
      const id = k.trim()
      const r = Math.floor(Number(v))
      if (!id || !Number.isFinite(r) || r < 1) continue
      nodeRings[id] = Math.min(ringCount, r)
    }
  }
  return {
    ring_count: ringCount,
    ring_capacities: caps,
    sort_order: sortOrder,
    node_rings: nodeRings,
  }
}

export function normalizeOrbitConfig(raw?: Partial<OrbitConfig> | null): OrbitConfig {
  const sectors: Record<string, OrbitSectorConfig> = {}
  for (const s of ORBIT_SECTORS) {
    sectors[s.key] = normalizeOrbitSectorConfig(raw?.sectors?.[s.key])
  }
  return { sectors }
}

export function getOrbitSectorConfig(config: AppConfig | null | undefined, sector: OrbitSectorKey): OrbitSectorConfig {
  return normalizeOrbitSectorConfig(config?.orbit?.sectors?.[sector])
}

export interface RingAssignableItem {
  id: string
  label: string
  joinedAt?: string
}

export interface RingAssignment {
  ring: number // 1..ring_count = on orbit, 0 = overflow (stored in catalog search, off-orbit)
  manual: boolean
}

function parseJoinTimestamp(raw?: string): number {
  if (!raw) return 0
  const ms = Date.parse(raw)
  return Number.isFinite(ms) ? ms : 0
}

/**
 * Strictly enforces per-ring hard capacities (1..ring_count):
 * 1) Manually pinned items are assigned first into their target ring (clamped
 *    to ring_count) ONLY while that ring has remaining capacity (< cap). Any
 *    excess manual pins after a capacity reduction fall back to unpinned queue.
 * 2) Unpinned items are ordered by joinedAt according to sort_order
 *    (newest_first or oldest_first), filling remaining slots in rings 1..ring_count.
 * 3) Items exceeding total capacity across all rings receive ring = 0
 *    (off-orbit, accessible via the bottom-left catalog search overlay).
 */
export function assignOrbitRings<T extends RingAssignableItem>(
  items: T[],
  rawCfg?: Partial<OrbitSectorConfig> | null,
): Map<string, RingAssignment> {
  const cfg = normalizeOrbitSectorConfig(rawCfg)
  const ringCount = cfg.ring_count
  const result = new Map<string, RingAssignment>()
  const usedCount = new Array<number>(ringCount + 1).fill(0)

  const sortByTime = (a: T, b: T) => {
    const ta = parseJoinTimestamp(a.joinedAt)
    const tb = parseJoinTimestamp(b.joinedAt)
    if (ta !== tb) {
      if (ta === 0) return 1
      if (tb === 0) return -1
      return cfg.sort_order === 'oldest_first' ? ta - tb : tb - ta
    }
    return a.label.localeCompare(b.label, 'zh-CN')
  }

  const pinnedCandidates: { item: T; targetRing: number }[] = []
  const unpinned: T[] = []

  for (const item of items) {
    const pinned = cfg.node_rings[item.id]
    if (pinned && pinned >= 1) {
      pinnedCandidates.push({ item, targetRing: Math.min(ringCount, Math.floor(pinned)) })
    } else {
      unpinned.push(item)
    }
  }

  // Deterministic order when capacity is shrunk below existing manual pins
  pinnedCandidates.sort((a, b) => sortByTime(a.item, b.item))
  for (const { item, targetRing } of pinnedCandidates) {
    if (usedCount[targetRing] < cfg.ring_capacities[targetRing - 1]) {
      result.set(item.id, { ring: targetRing, manual: true })
      usedCount[targetRing]++
    } else {
      unpinned.push(item)
    }
  }

  unpinned.sort(sortByTime)

  let curRing = 1
  for (const item of unpinned) {
    while (curRing <= ringCount && usedCount[curRing] >= cfg.ring_capacities[curRing - 1]) {
      curRing++
    }
    if (curRing <= ringCount) {
      result.set(item.id, { ring: curRing, manual: false })
      usedCount[curRing]++
    } else {
      result.set(item.id, { ring: 0, manual: false })
    }
  }

  return result
}

/**
 * Counts how many currently present nodes are manually pinned to each ring
 * (1..ring_count), optionally excluding one nodeId (for dropdown availability).
 */
export function countPinnedPerRing(
  nodeIds: string[],
  cfg: OrbitSectorConfig,
  excludeNodeId?: string,
): number[] {
  const counts = new Array<number>(cfg.ring_count + 1).fill(0)
  for (const id of nodeIds) {
    if (excludeNodeId && id === excludeNodeId) continue
    const r = cfg.node_rings[id]
    if (r && r >= 1) {
      const clamped = Math.min(cfg.ring_count, Math.floor(r))
      counts[clamped]++
    }
  }
  return counts
}

export function pickProductLineJoinedAt(
  nodes: OrbitNode[],
  sortOrder: 'newest_first' | 'oldest_first',
): string {
  let bestMs = 0
  let bestStr = ''
  for (const n of nodes) {
    const raw = n.meta?.joined_at || ''
    const ms = parseJoinTimestamp(raw)
    if (ms <= 0) continue
    if (
      bestMs === 0 ||
      (sortOrder === 'oldest_first' ? ms < bestMs : ms > bestMs)
    ) {
      bestMs = ms
      bestStr = raw
    }
  }
  return bestStr
}

export function formatJoinedAtShort(raw?: string): string {
  const ms = parseJoinTimestamp(raw)
  if (ms <= 0) return '系统内置'
  const d = new Date(ms)
  const mm = String(d.getMonth() + 1).padStart(2, '0')
  const dd = String(d.getDate()).padStart(2, '0')
  const hh = String(d.getHours()).padStart(2, '0')
  const mi = String(d.getMinutes()).padStart(2, '0')
  return `${d.getFullYear()}-${mm}-${dd} ${hh}:${mi}`
}

export interface SectorNodeEntry {
  id: string
  label: string
  subtitle: string
  joinedAt: string
}

/**
 * Extracts the exact list of assignable nodes for a given orbit sector from an
 * OrbitSnapshot, matching OrbitView's sector entities 1-to-1.
 */
export function extractSectorNodes(
  snapshot: OrbitSnapshot | null,
  sector: OrbitSectorKey,
  sortOrder: 'newest_first' | 'oldest_first' = 'newest_first',
): SectorNodeEntry[] {
  if (!snapshot) return []
  const nodes = snapshot.nodes || []
  const edges = snapshot.edges || []

  if (sector === 'tasks') {
    return nodes
      .filter((n) => n.ring === 1)
      .map((n) => ({
        id: n.id,
        label: n.label,
        subtitle: n.meta?.product_line || n.subtitle || '',
        joinedAt: n.meta?.joined_at || '',
      }))
  }

  if (sector === 'issues') {
    return nodes
      .filter((n) => n.ring === 2)
      .map((n) => ({
        id: n.id,
        label: n.label,
        subtitle: n.subtitle || n.status || '',
        joinedAt: n.meta?.joined_at || '',
      }))
  }

  if (sector === 'repos') {
    const repos = nodes.filter((n) => n.ring === 3)
    return repos.map((n) => ({
      id: n.id,
      label: n.label,
      subtitle: n.meta?.default_branch || n.subtitle || 'main',
      joinedAt: n.meta?.joined_at || '',
    }))
  }

  if (sector === 'components') {
    return nodes
      .filter((n) => n.ring === 4)
      .map((n) => ({
        id: n.id,
        label: n.label,
        subtitle: n.status || '',
        joinedAt: n.meta?.joined_at || '',
      }))
  }

  // products
  const byName = new Map<string, OrbitNode[]>()
  const add = (raw: string, n: OrbitNode) => {
    const name = raw.trim() || '未分组'
    const arr = byName.get(name) || []
    arr.push(n)
    byName.set(name, arr)
  }
  for (const n of nodes.filter((x) => x.ring === 1)) {
    add(n.meta?.product_line || '未分组', n)
  }
  for (const n of nodes.filter((x) => x.ring === 2 || x.ring === 3)) {
    const pls = (n.meta?.product_lines || '')
      .split(',')
      .map((s) => s.trim())
      .filter(Boolean)
    for (const pl of pls) {
      if (byName.has(pl)) add(pl, n)
    }
  }
  return Array.from(byName.entries()).map(([name, groupNodes]) => ({
    id: `pl:${name}`,
    label: name,
    subtitle: `${groupNodes.filter((n) => n.ring === 1).length} 项活跃任务`,
    joinedAt: pickProductLineJoinedAt(groupNodes, sortOrder),
  }))
}
