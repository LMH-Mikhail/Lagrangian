<script setup lang="ts">
/**
 * CommandPalette — 全局跨实体快速检索面板（Teleport 至 body）
 *
 * 契约边界：
 * - Props：`open` 控制弹窗显隐（受控模式）。
 * - Emits：`select` 将用户选中的跨实体命中项回传父级执行跳转；`close` 请求关闭面板。
 * - 核心机制：160ms 输入防抖（Debounce）+ 递增序号防乱序覆盖 + 展平索引跨分组循环键盘导航。
 */
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import { api } from '../api/client'
import type { GlobalSearchHit, GlobalSearchResult } from '../types/models'

const props = defineProps<{
  open: boolean
}>()

const emit = defineEmits<{
  (e: 'close'): void
  (e: 'select', hit: GlobalSearchHit): void
}>()

const query = ref('')
const loading = ref(false)
const inputEl = ref<HTMLInputElement | null>(null)
const activeIndex = ref(0)
const result = ref<GlobalSearchResult | null>(null)
let debounceTimer: ReturnType<typeof setTimeout> | null = null
// 递增请求序号：用于丢弃慢返回的过期响应，防止快速输入时旧结果覆盖新结果
let reqSeq = 0

interface SearchGroup {
  key: string
  label: string
  items: GlobalSearchHit[]
}

const groups = computed<SearchGroup[]>(() => {
  const r = result.value
  if (!r) return []
  const list: SearchGroup[] = [
    { key: 'tasks', label: '任务台账', items: r.tasks || [] },
    { key: 'remote_links', label: '工单 / MR / Wiki', items: r.remote_links || [] },
    { key: 'repos', label: '项目与代码', items: r.repos || [] },
    { key: 'knowledge_docs', label: '知识库文档', items: r.knowledge_docs || [] },
    { key: 'agent_threads', label: 'AI 对话', items: r.agent_threads || [] },
    { key: 'runs', label: '自动执行记录', items: r.runs || [] },
  ]
  return list.filter((g) => g.items.length > 0)
})

// 将按实体分组的命中项展平为一维序列，使上下方向键与鼠标悬停共享统一高亮索引，支持无缝跨组移动
const flatHits = computed<GlobalSearchHit[]>(() => groups.value.flatMap((g) => g.items))

function hitIndex(hit: GlobalSearchHit): number {
  return flatHits.value.findIndex((h) => h.kind === hit.kind && h.id === hit.id)
}

watch(
  () => props.open,
  async (val) => {
    if (val) {
      // 每次呼出重置查询态并在 DOM 挂载后自动聚焦，确保即开即输
      query.value = ''
      result.value = null
      activeIndex.value = 0
      await nextTick()
      inputEl.value?.focus()
    } else if (debounceTimer) {
      // 关闭时立即取消待触发的防抖检索，避免隐藏后仍发无效请求
      clearTimeout(debounceTimer)
      debounceTimer = null
    }
  },
)

watch(query, (val) => {
  if (debounceTimer) clearTimeout(debounceTimer)
  const trimmed = val.trim()
  if (!trimmed) {
    // 清空关键词时立刻复位结果，避免残留上一次的检索列表
    result.value = null
    loading.value = false
    activeIndex.value = 0
    return
  }
  // 160ms Debounce：兼顾连续键入响应速度与后端多表模糊检索压力
  debounceTimer = setTimeout(() => {
    void runSearch(trimmed)
  }, 160)
})

async function runSearch(q: string) {
  const seq = ++reqSeq
  loading.value = true
  try {
    const res = await api.globalSearch(q, 6)
    if (seq !== reqSeq) return
    result.value = res
    activeIndex.value = 0
  } catch {
    if (seq !== reqSeq) return
    result.value = null
  } finally {
    if (seq === reqSeq) loading.value = false
  }
}

function choose(hit: GlobalSearchHit) {
  emit('select', hit)
  emit('close')
}

function onKeydown(e: KeyboardEvent) {
  // 面板未打开时直接放行，避免劫持页面其他区域的全局快捷键
  if (!props.open) return
  if (e.key === 'Escape') {
    e.preventDefault()
    emit('close')
    return
  }
  const total = flatHits.value.length
  if (total === 0) return
  // 取模实现首尾循环高亮，提升纯键盘长列表定位效率
  if (e.key === 'ArrowDown') {
    e.preventDefault()
    activeIndex.value = (activeIndex.value + 1) % total
  } else if (e.key === 'ArrowUp') {
    e.preventDefault()
    activeIndex.value = (activeIndex.value - 1 + total) % total
  } else if (e.key === 'Enter') {
    e.preventDefault()
    const target = flatHits.value[activeIndex.value]
    if (target) choose(target)
  }
}

onMounted(() => window.addEventListener('keydown', onKeydown))
onUnmounted(() => {
  window.removeEventListener('keydown', onKeydown)
  if (debounceTimer) clearTimeout(debounceTimer)
})
</script>

<template>
  <Teleport to="body">
    <div v-if="open" class="cp-backdrop" @click.self="emit('close')">
      <div class="cp-dialog card" role="dialog" aria-modal="true" aria-label="全局跨实体检索">
        <div class="cp-input-row">
          <input
            ref="inputEl"
            v-model="query"
            class="cp-input"
            placeholder="输入任务标题、工单号（如 PROJ-123）、分支名、文档或对话关键词…"
          />
          <span v-if="loading" class="muted" style="font-size: 12px">检索中…</span>
          <kbd class="cp-kbd">ESC</kbd>
        </div>

        <div class="cp-body">
          <div v-if="!query.trim()" class="cp-empty muted">
            支持跨实体一键直达：任务台账 · 工单/MR/Wiki · 仓库与分支 · 知识库 · AI 对话 · 执行记录（↑↓ 选择，Enter 跳转）
          </div>
          <div v-else-if="!loading && groups.length === 0" class="cp-empty muted">
            未找到与「{{ query.trim() }}」匹配的记录。
          </div>
          <div v-for="g in groups" :key="g.key" class="cp-group">
            <div class="cp-group-label">{{ g.label }}</div>
            <button
              v-for="hit in g.items"
              :key="hit.kind + ':' + hit.id"
              type="button"
              class="cp-item"
              :class="{ active: hitIndex(hit) === activeIndex }"
              @mouseenter="activeIndex = hitIndex(hit)"
              @click="choose(hit)"
            >
              <div class="cp-item-main">
                <div class="cp-item-title">{{ hit.title }}</div>
                <div v-if="hit.subtitle" class="cp-item-sub muted">{{ hit.subtitle }}</div>
              </div>
              <span v-if="hit.badge" class="badge cp-item-badge">{{ hit.badge }}</span>
            </button>
          </div>
        </div>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.cp-backdrop {
  position: fixed;
  inset: 0;
  z-index: 1200;
  background: rgba(10, 14, 24, 0.56);
  backdrop-filter: blur(4px);
  display: flex;
  align-items: flex-start;
  justify-content: center;
  padding: 10vh 16px 24px;
}

.cp-dialog {
  width: min(680px, 100%);
  max-height: 72vh;
  display: flex;
  flex-direction: column;
  padding: 0;
  overflow: hidden;
  border: 1px solid var(--border-strong, var(--border));
  box-shadow: 0 24px 64px rgba(0, 0, 0, 0.36);
}

.cp-input-row {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 12px 16px;
  border-bottom: 1px solid var(--border);
}

.cp-input {
  flex: 1;
  border: none !important;
  background: transparent !important;
  box-shadow: none !important;
  font-size: 14px;
  padding: 4px 0 !important;
}

.cp-kbd {
  font-size: 11px;
  padding: 2px 6px;
  border-radius: 5px;
  border: 1px solid var(--border);
  color: var(--text-muted);
  font-family: inherit;
}

.cp-body {
  overflow-y: auto;
  padding: 8px 10px 12px;
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.cp-empty {
  padding: 28px 14px;
  text-align: center;
  font-size: 13px;
}

.cp-group {
  display: flex;
  flex-direction: column;
  gap: 2px;
}

.cp-group-label {
  font-size: 11px;
  font-weight: 600;
  color: var(--text-muted);
  padding: 4px 8px;
}

.cp-item {
  width: 100%;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 8px 10px;
  border-radius: 8px;
  border: 1px solid transparent;
  background: transparent;
  text-align: left;
  cursor: pointer;
}

.cp-item.active,
.cp-item:hover {
  background: var(--bg-active);
  border-color: var(--border);
}

.cp-item-main {
  min-width: 0;
  flex: 1;
}

.cp-item-title {
  font-size: 13px;
  font-weight: 500;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.cp-item-sub {
  font-size: 11.5px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.cp-item-badge {
  flex-shrink: 0;
  font-size: 11px;
}
</style>
