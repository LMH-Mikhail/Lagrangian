<script setup lang="ts">
/**
 * OrbitSettingsPanel — 星轨总览层级排布配置面板
 *
 * 契约边界：
 * - Props：`config` 当前全局配置（含各星区轨道规则）；`snapshot` 可选的实时星轨节点快照（为空时挂载后自动拉取）。
 * - Emits：`updated` 在持久化保存后回传最新 `AppConfig`，供父级同步全局状态。
 * - 核心不变量：每个星区的每一层均受硬容量上限约束；减少层数或下调上限时即时裁剪溢出固定项，保证草稿与排布预览始终一致。
 */
import { computed, onMounted, ref, watch } from 'vue'
import { api } from '../api/client'
import type { AppConfig, OrbitConfig, OrbitSectorConfig, OrbitSnapshot } from '../types/models'
import {
  ORBIT_SECTORS,
  assignOrbitRings,
  countPinnedPerRing,
  defaultOrbitSectorConfig,
  defaultRingCapacities,
  extractSectorNodes,
  formatJoinedAtShort,
  normalizeOrbitConfig,
  type OrbitSectorKey,
} from '../utils/orbitLayout'

const props = defineProps<{
  config: AppConfig
  snapshot: OrbitSnapshot | null
}>()

const emit = defineEmits<{
  (e: 'updated', cfg: AppConfig): void
}>()

const activeSector = ref<OrbitSectorKey>('tasks')
const orbitDraft = ref<OrbitConfig>(normalizeOrbitConfig(props.config.orbit))
const liveSnapshot = ref<OrbitSnapshot | null>(props.snapshot)
const nodeSearch = ref('')
const loadingSnap = ref(false)
const saving = ref(false)
const toastMsg = ref('')
const errMsg = ref('')

watch(
  () => props.config.orbit,
  (next) => {
    orbitDraft.value = normalizeOrbitConfig(next)
  },
  { deep: true },
)

watch(
  () => props.snapshot,
  (next) => {
    if (next) liveSnapshot.value = next
  },
)

onMounted(async () => {
  if (!liveSnapshot.value) {
    await refreshSnapshot()
  }
})

async function refreshSnapshot() {
  loadingSnap.value = true
  try {
    liveSnapshot.value = await api.orbitSnapshot()
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '拉取星轨节点失败'
  } finally {
    loadingSnap.value = false
  }
}

const currentSectorMeta = computed(
  () => ORBIT_SECTORS.find((s) => s.key === activeSector.value) || ORBIT_SECTORS[0],
)

const currentCfg = computed<OrbitSectorConfig>(() => {
  return orbitDraft.value.sectors[activeSector.value] || defaultOrbitSectorConfig()
})

function updateCurrentSector(updater: (sc: OrbitSectorConfig) => OrbitSectorConfig) {
  const prev = currentCfg.value
  orbitDraft.value = {
    sectors: {
      ...orbitDraft.value.sectors,
      [activeSector.value]: updater(prev),
    },
  }
  toastMsg.value = ''
  errMsg.value = ''
}

/**
 * 在层数或单层上限变更后裁剪超额的手动固定节点：
 * - 对当前快照中的节点按确定性顺序逐层校验余量，超额固定项自动释放为默认自动排布；
 * - 对暂未出现在当前快照中的历史固定 ID 保留并钳位至新层数上限，避免临时未加载节点丢配置。
 */
function pruneExcessPins(sc: OrbitSectorConfig): Record<string, number> {
  const presentIds = new Set(sectorNodes.value.map((n) => n.id))
  const byRingCount = new Array<number>(sc.ring_count + 1).fill(0)
  const next: Record<string, number> = {}
  for (const node of sectorNodes.value) {
    const raw = sc.node_rings?.[node.id]
    if (!raw || raw < 1) continue
    const r = Math.min(sc.ring_count, Math.floor(raw))
    if (byRingCount[r] < sc.ring_capacities[r - 1]) {
      next[node.id] = r
      byRingCount[r]++
    }
  }
  for (const [id, raw] of Object.entries(sc.node_rings || {})) {
    if (presentIds.has(id) || !raw || raw < 1) continue
    next[id] = Math.min(sc.ring_count, Math.floor(raw))
  }
  return next
}

function setRingCount(count: number) {
  const n = Math.max(1, Math.min(5, Math.floor(count)))
  updateCurrentSector((sc) => {
    const defs = defaultRingCapacities(n)
    const nextCaps = Array.from({ length: n }, (_, i) => sc.ring_capacities[i] || defs[i])
    const draft: OrbitSectorConfig = {
      ...sc,
      ring_count: n,
      ring_capacities: nextCaps,
    }
    return {
      ...draft,
      node_rings: pruneExcessPins(draft),
    }
  })
}

function setRingCapacity(ringIdx: number, rawVal: string) {
  const parsed = Math.max(1, Math.min(100, Math.floor(Number(rawVal) || 1)))
  updateCurrentSector((sc) => {
    const caps = [...sc.ring_capacities]
    caps[ringIdx] = parsed
    const draft: OrbitSectorConfig = { ...sc, ring_capacities: caps }
    return { ...draft, node_rings: pruneExcessPins(draft) }
  })
}

function setSortOrder(order: 'newest_first' | 'oldest_first') {
  updateCurrentSector((sc) => ({ ...sc, sort_order: order }))
}

// 统计目标层已占用固定名额时排除当前 nodeId 自身，防止已固定在该层的节点把自己所在选项误标为已满
function isRingPinFullForNode(nodeId: string, ring: number): boolean {
  const cap = currentCfg.value.ring_capacities[ring - 1] ?? 1
  const pinnedCounts = countPinnedPerRing(
    sectorNodes.value.map((n) => n.id),
    currentCfg.value,
    nodeId,
  )
  return pinnedCounts[ring] >= cap
}

function setNodeRing(nodeId: string, rawVal: string) {
  const r = Math.floor(Number(rawVal) || 0)
  if (r >= 1 && r <= currentCfg.value.ring_count && isRingPinFullForNode(nodeId, r)) {
    errMsg.value = `第 ${r} 层手动固定数量已达上限（${currentCfg.value.ring_capacities[r - 1]} 个），请先调大该层上限或释放其他固定节点`
    return
  }
  updateCurrentSector((sc) => {
    const next = { ...(sc.node_rings || {}) }
    if (r >= 1 && r <= sc.ring_count) {
      next[nodeId] = r
    } else {
      delete next[nodeId]
    }
    return { ...sc, node_rings: next }
  })
}

function clearSectorManualPins() {
  updateCurrentSector((sc) => ({ ...sc, node_rings: {} }))
}

function resetCurrentSectorDefaults() {
  updateCurrentSector(() => defaultOrbitSectorConfig())
}

const sectorNodes = computed(() =>
  extractSectorNodes(liveSnapshot.value, activeSector.value, currentCfg.value.sort_order),
)

const ringAssignments = computed(() => assignOrbitRings(sectorNodes.value, currentCfg.value))

const perRingCounts = computed<number[]>(() => {
  const counts = new Array<number>(currentCfg.value.ring_count).fill(0)
  ringAssignments.value.forEach((a) => {
    if (a.ring >= 1 && a.ring <= counts.length) {
      counts[a.ring - 1]++
    }
  })
  return counts
})

const totalCapacity = computed(() =>
  currentCfg.value.ring_capacities.reduce((sum, v) => sum + v, 0),
)

const onOrbitCount = computed(() => {
  let n = 0
  ringAssignments.value.forEach((a) => {
    if (a.ring >= 1) n++
  })
  return n
})

const overflowCount = computed(() => Math.max(0, sectorNodes.value.length - onOrbitCount.value))

const filteredNodes = computed(() => {
  const q = nodeSearch.value.trim().toLowerCase()
  const assign = ringAssignments.value
  const list = sectorNodes.value.filter((n) => {
    if (!q) return true
    return (
      n.label.toLowerCase().includes(q) ||
      n.subtitle.toLowerCase().includes(q) ||
      n.id.toLowerCase().includes(q)
    )
  })
  return [...list].sort((a, b) => {
    const ra = assign.get(a.id)?.ring || 99
    const rb = assign.get(b.id)?.ring || 99
    if (ra !== rb) return ra - rb
    return a.label.localeCompare(b.label, 'zh-CN')
  })
})

const manualPinCount = computed(() => {
  let n = 0
  ringAssignments.value.forEach((a) => {
    if (a.manual && a.ring >= 1) n++
  })
  return n
})

async function saveOrbitSettings() {
  saving.value = true
  toastMsg.value = ''
  errMsg.value = ''
  try {
    const normalized = normalizeOrbitConfig(orbitDraft.value)
    const updated = await api.updateSystemConfig({ orbit: normalized })
    orbitDraft.value = normalizeOrbitConfig(updated.orbit)
    emit('updated', updated)
    toastMsg.value = '星轨层级配置已保存，切换至「星轨总览」即可生效'
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '保存星轨层级配置失败'
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <div class="stack orbit-settings-root">
    <!-- Sector Switcher Tabs -->
    <div class="sector-tabs">
      <button
        v-for="sec in ORBIT_SECTORS"
        :key="sec.key"
        type="button"
        class="sector-tab"
        :class="{ active: activeSector === sec.key }"
        @click="activeSector = sec.key; nodeSearch = ''"
      >
        <span>{{ sec.title }}</span>
        <span class="sector-tab-meta">
          {{ orbitDraft.sectors[sec.key]?.ring_count || 2 }} 层
        </span>
      </button>
    </div>

    <!-- Active Sector Rule Config -->
    <div class="sector-config-card stack">
      <div class="row" style="justify-content: space-between; align-items: center; gap: 12px; flex-wrap: wrap">
        <div class="row" style="gap: 4px">
          <div class="cfg-heading">{{ currentSectorMeta.title }} · 层级排布规则</div>
          <span v-if="currentSectorMeta.subtitle" class="help-tip" :title="currentSectorMeta.subtitle">?</span>
        </div>
        <div class="row" style="gap: 8px">
          <button type="button" class="ghost" style="font-size: 12px" @click="resetCurrentSectorDefaults">
            恢复默认
          </button>
          <button type="button" class="primary" :disabled="saving" @click="saveOrbitSettings">
            {{ saving ? '保存中…' : '保存星轨配置' }}
          </button>
        </div>
      </div>

      <div v-if="toastMsg" class="notice-ok">{{ toastMsg }}</div>
      <div v-if="errMsg" class="notice-err">{{ errMsg }}</div>

      <div class="rules-grid">
        <div class="rule-block">
          <label class="rule-label">
            轨道总层数
            <span
              class="help-tip"
              :title="`第 1 层为最内环，第 ${currentCfg.ring_count} 层为最外环；超出总容量（${totalCapacity} 个）的节点收纳至星轨左下角检索。`"
            >?</span>
          </label>
          <div class="count-pills">
            <button
              v-for="n in [1, 2, 3, 4, 5]"
              :key="n"
              type="button"
              class="count-pill"
              :class="{ active: currentCfg.ring_count === n }"
              @click="setRingCount(n)"
            >
              {{ n }} 层
            </button>
          </div>
        </div>

        <div class="rule-block">
          <label class="rule-label">
            默认排布顺序（按加入工作台时间）
            <span class="help-tip" title="未手动指定的节点按此时间顺序依次填满各层剩余空位。">?</span>
          </label>
          <div class="count-pills">
            <button
              type="button"
              class="count-pill"
              :class="{ active: currentCfg.sort_order === 'newest_first' }"
              @click="setSortOrder('newest_first')"
            >
              最新加入在内环
            </button>
            <button
              type="button"
              class="count-pill"
              :class="{ active: currentCfg.sort_order === 'oldest_first' }"
              @click="setSortOrder('oldest_first')"
            >
              最早加入在内环
            </button>
          </div>
        </div>
      </div>

      <!-- Per-ring Capacity Inputs -->
      <div class="rule-block">
        <label class="rule-label">每层放置数量上限（严格生效 · 总容量 {{ totalCapacity }} 个）</label>
        <div class="cap-grid">
          <div v-for="(cap, idx) in currentCfg.ring_capacities" :key="idx" class="cap-card">
            <div class="cap-head">
              <span class="cap-title">
                第 {{ idx + 1 }} 层
                <span v-if="idx === 0" class="muted">（最内）</span>
                <span v-else-if="idx === currentCfg.ring_count - 1" class="muted">（最外）</span>
              </span>
              <span class="badge">当前 {{ perRingCounts[idx] || 0 }} / {{ cap }}</span>
            </div>
            <div class="row" style="gap: 6px; align-items: center">
              <input
                type="number"
                min="1"
                max="100"
                :value="cap"
                class="cap-input"
                @input="setRingCapacity(idx, ($event.target as HTMLInputElement).value)"
              />
              <span class="muted" style="font-size: 12px">个 / 层</span>
            </div>
          </div>
        </div>
      </div>
    </div>

    <!-- Per-Node Manual Assignment Table -->
    <div class="sector-config-card stack">
      <div class="row" style="justify-content: space-between; align-items: center; gap: 10px; flex-wrap: wrap">
        <div class="row" style="gap: 4px">
          <div class="cfg-heading">
            节点层级归属（共 {{ sectorNodes.length }} 项 · 上轨 {{ onOrbitCount }} / {{ totalCapacity }}
            <span v-if="overflowCount > 0" class="muted">· 未上轨 {{ overflowCount }} 项</span>
            <span v-if="manualPinCount > 0" class="muted">· 已手动固定 {{ manualPinCount }} 项</span>）
          </div>
          <span
            class="help-tip"
            title="每层严格按设定上限控制数量；某层手动固定满额后需先调大上限或释放其他节点，超出总容量的节点可在星轨左下角检索。"
          >?</span>
        </div>
        <div class="row" style="gap: 8px; flex-wrap: wrap">
          <input
            v-model="nodeSearch"
            type="text"
            placeholder="搜索节点名称…"
            class="node-search"
          />
          <button
            v-if="manualPinCount > 0"
            type="button"
            class="ghost"
            style="font-size: 12px"
            @click="clearSectorManualPins"
          >
            清空手动固定
          </button>
          <button
            type="button"
            class="ghost"
            style="font-size: 12px"
            :disabled="loadingSnap"
            @click="refreshSnapshot"
          >
            {{ loadingSnap ? '刷新中…' : '刷新节点' }}
          </button>
        </div>
      </div>

      <div v-if="filteredNodes.length === 0" class="muted" style="padding: 14px 0; font-size: 13px">
        {{ sectorNodes.length === 0 ? '当前星区暂无可排布节点。' : '未匹配到符合条件的节点。' }}
      </div>

      <div v-else class="node-list">
        <div v-for="node in filteredNodes" :key="node.id" class="node-row">
          <div class="node-info">
            <div class="row" style="gap: 8px; align-items: center; flex-wrap: wrap">
              <strong class="node-title">{{ node.label }}</strong>
              <span
                class="ring-pill"
                :class="{
                  manual: ringAssignments.get(node.id)?.manual,
                  overflow: (ringAssignments.get(node.id)?.ring || 0) === 0,
                }"
              >
                <template v-if="(ringAssignments.get(node.id)?.ring || 0) >= 1">
                  第 {{ ringAssignments.get(node.id)?.ring }} 层 ·
                  {{ ringAssignments.get(node.id)?.manual ? '手动固定' : '自动排布' }}
                </template>
                <template v-else>
                  未上轨 · 收纳于检索
                </template>
              </span>
            </div>
            <div class="node-meta muted">
              <span v-if="node.subtitle">{{ node.subtitle }} · </span>
              <span>加入时间：{{ formatJoinedAtShort(node.joinedAt) }}</span>
            </div>
          </div>

          <select
            class="ring-select"
            :value="ringAssignments.get(node.id)?.manual ? currentCfg.node_rings[node.id] || 0 : 0"
            @change="setNodeRing(node.id, ($event.target as HTMLSelectElement).value)"
          >
            <option :value="0">自动（按加入时间）</option>
            <option
              v-for="r in currentCfg.ring_count"
              :key="r"
              :value="r"
              :disabled="isRingPinFullForNode(node.id, r)"
            >
              固定到第 {{ r }} 层{{ r === 1 ? '（最内）' : r === currentCfg.ring_count ? '（最外）' : '' }}{{ isRingPinFullForNode(node.id, r) ? `（已满 ${currentCfg.ring_capacities[r - 1]}/${currentCfg.ring_capacities[r - 1]}）` : '' }}
            </option>
          </select>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.orbit-settings-root {
  gap: 14px;
}

.sector-tabs {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

.sector-tab {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  padding: 7px 14px;
  border-radius: 9px;
  border: 1px solid var(--border);
  background: var(--bg-soft, transparent);
  color: var(--text);
  font-size: 13px;
  font-weight: 500;
  cursor: pointer;
  transition: all 0.16s ease;
}

.sector-tab:hover {
  border-color: var(--accent);
}

.sector-tab.active {
  background: var(--accent-soft, rgba(59, 130, 246, 0.12));
  border-color: var(--accent);
  color: var(--accent);
  font-weight: 600;
}

.sector-tab-meta {
  font-size: 11.5px;
  opacity: 0.78;
}

.sector-config-card {
  border: 1px solid var(--border);
  border-radius: 10px;
  padding: 14px 16px;
  gap: 14px;
  background: var(--panel-bg, transparent);
}

.cfg-heading {
  font-size: 14px;
  font-weight: 600;
}

.rules-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(260px, 1fr));
  gap: 14px;
}

.rule-block {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.rule-label {
  font-size: 12.5px;
  font-weight: 600;
  color: var(--text-soft, var(--text));
}

.count-pills {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}

.count-pill {
  padding: 5px 12px;
  border-radius: 7px;
  border: 1px solid var(--border);
  background: transparent;
  color: var(--text);
  font-size: 12.5px;
  cursor: pointer;
}

.count-pill.active {
  background: var(--accent);
  border-color: var(--accent);
  color: #fff;
  font-weight: 600;
}

.cap-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(196px, 1fr));
  gap: 10px;
}

.cap-card {
  border: 1px solid var(--border);
  border-radius: 8px;
  padding: 10px 12px;
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.cap-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.cap-title {
  font-size: 12.5px;
  font-weight: 600;
  white-space: nowrap;
}

.cap-input {
  width: 76px;
  flex: 0 0 76px;
  padding: 5px 8px;
  font-size: 13px;
}

.node-search {
  width: 190px;
  flex: 0 0 190px;
  padding: 6px 10px;
  font-size: 12.5px;
}

.node-list {
  display: flex;
  flex-direction: column;
  max-height: 440px;
  overflow-y: auto;
  border: 1px solid var(--border);
  border-radius: 8px;
}

.node-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  padding: 10px 14px;
  border-bottom: 1px solid var(--border);
}

.node-row:last-child {
  border-bottom: none;
}

.node-info {
  flex: 1 1 auto;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.node-title {
  font-size: 13px;
  font-weight: 600;
  line-height: 1.35;
}

.node-meta {
  font-size: 12px;
  line-height: 1.4;
}

.ring-pill {
  display: inline-flex;
  align-items: center;
  white-space: nowrap;
  flex-shrink: 0;
  padding: 2px 8px;
  border-radius: 999px;
  font-size: 11px;
  background: rgba(148, 163, 184, 0.14);
  color: var(--text-soft, var(--text));
}

.ring-pill.manual {
  background: rgba(59, 130, 246, 0.14);
  color: var(--accent);
  font-weight: 600;
}

.ring-pill.overflow {
  background: rgba(245, 158, 11, 0.12);
  color: #d97706;
}

.ring-select {
  width: 196px;
  flex: 0 0 196px;
  font-size: 12.5px;
  padding: 6px 10px;
}

.notice-ok {
  padding: 8px 12px;
  border-radius: 8px;
  font-size: 12.5px;
  background: rgba(16, 185, 129, 0.12);
  color: #059669;
  border: 1px solid rgba(16, 185, 129, 0.3);
}

.notice-err {
  padding: 8px 12px;
  border-radius: 8px;
  font-size: 12.5px;
  background: rgba(239, 68, 68, 0.12);
  color: #dc2626;
  border: 1px solid rgba(239, 68, 68, 0.3);
}
</style>
