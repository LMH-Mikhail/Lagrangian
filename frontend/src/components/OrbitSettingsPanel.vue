<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import { api } from '../api/client'
import type { AppConfig, OrbitConfig, OrbitSectorConfig, OrbitSnapshot } from '../types/models'
import {
  ORBIT_SECTORS,
  assignOrbitRings,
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

function setRingCount(count: number) {
  const n = Math.max(1, Math.min(5, Math.floor(count)))
  updateCurrentSector((sc) => {
    const defs = defaultRingCapacities(n)
    const nextCaps = Array.from({ length: n }, (_, i) => sc.ring_capacities[i] || defs[i])
    const nextNodes: Record<string, number> = {}
    for (const [k, v] of Object.entries(sc.node_rings || {})) {
      if (v >= 1) nextNodes[k] = Math.min(n, v)
    }
    return {
      ...sc,
      ring_count: n,
      ring_capacities: nextCaps,
      node_rings: nextNodes,
    }
  })
}

function setRingCapacity(ringIdx: number, rawVal: string) {
  const parsed = Math.max(1, Math.min(100, Math.floor(Number(rawVal) || 1)))
  updateCurrentSector((sc) => {
    const caps = [...sc.ring_capacities]
    caps[ringIdx] = parsed
    return { ...sc, ring_capacities: caps }
  })
}

function setSortOrder(order: 'newest_first' | 'oldest_first') {
  updateCurrentSector((sc) => ({ ...sc, sort_order: order }))
}

function setNodeRing(nodeId: string, rawVal: string) {
  const r = Math.floor(Number(rawVal) || 0)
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
    const idx = Math.max(0, Math.min(counts.length - 1, a.ring - 1))
    counts[idx]++
  })
  return counts
})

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
    const ra = assign.get(a.id)?.ring ?? 99
    const rb = assign.get(b.id)?.ring ?? 99
    if (ra !== rb) return ra - rb
    return a.label.localeCompare(b.label, 'zh-CN')
  })
})

const manualPinCount = computed(() => Object.keys(currentCfg.value.node_rings || {}).length)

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
      <div class="row" style="justify-content: space-between; align-items: flex-start; gap: 12px; flex-wrap: wrap">
        <div>
          <div class="cfg-heading">{{ currentSectorMeta.title }} · 层级排布规则</div>
          <div class="muted" style="font-size: 12.5px">{{ currentSectorMeta.subtitle }}</div>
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
          <label class="rule-label">轨道总层数</label>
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
          <span class="muted" style="font-size: 12px">
            第 1 层为最内环，第 {{ currentCfg.ring_count }} 层为最外环；超出总容量的节点自动归入最外层。
          </span>
        </div>

        <div class="rule-block">
          <label class="rule-label">默认排布顺序（按加入工作台时间）</label>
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
          <span class="muted" style="font-size: 12px">
            未手动指定的节点按此时间顺序依次填满各层剩余空位。
          </span>
        </div>
      </div>

      <!-- Per-ring Capacity Inputs -->
      <div class="rule-block">
        <label class="rule-label">每层默认放置数量</label>
        <div class="cap-grid">
          <div v-for="(cap, idx) in currentCfg.ring_capacities" :key="idx" class="cap-card">
            <div class="cap-head">
              <span class="cap-title">
                第 {{ idx + 1 }} 层
                <span v-if="idx === 0" class="muted">（最内）</span>
                <span v-else-if="idx === currentCfg.ring_count - 1" class="muted">（最外）</span>
              </span>
              <span class="badge">当前 {{ perRingCounts[idx] || 0 }} 个</span>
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
        <div>
          <div class="cfg-heading">
            节点层级归属（共 {{ sectorNodes.length }} 项
            <span v-if="manualPinCount > 0" class="muted">· 已手动固定 {{ manualPinCount }} 项</span>）
          </div>
          <div class="muted" style="font-size: 12px">
            手动固定到某一层的节点优先落在该层，不受容量截断；设为「自动」即恢复按加入时间排布。
          </div>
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
                :class="{ manual: ringAssignments.get(node.id)?.manual }"
              >
                第 {{ ringAssignments.get(node.id)?.ring || 1 }} 层 ·
                {{ ringAssignments.get(node.id)?.manual ? '手动固定' : '自动排布' }}
              </span>
            </div>
            <div class="node-meta muted">
              <span v-if="node.subtitle">{{ node.subtitle }} · </span>
              <span>加入时间：{{ formatJoinedAtShort(node.joinedAt) }}</span>
            </div>
          </div>

          <select
            class="ring-select"
            :value="currentCfg.node_rings[node.id] || 0"
            @change="setNodeRing(node.id, ($event.target as HTMLSelectElement).value)"
          >
            <option :value="0">自动（按加入时间）</option>
            <option v-for="r in currentCfg.ring_count" :key="r" :value="r">
              固定到第 {{ r }} 层{{ r === 1 ? '（最内）' : r === currentCfg.ring_count ? '（最外）' : '' }}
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
