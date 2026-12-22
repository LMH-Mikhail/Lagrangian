<script setup lang="ts">
/**
 * AI 对话同步与溯源视图（AgentsView）：管理各工作站采集的 Codex / Antigravity 历史对话、结构化证据及任务关联。
 *
 * Props / Emits 契约：
 * - `initialWorkstationId`：支持从星轨或全局检索跳转时预筛选指定工作站节点；
 * - `changed`：批量归类、屏蔽/恢复或同步完成后通知父级刷新星轨快照；
 * - `open-task` / `open-settings`：支持从关联标签直达任务台账或跳转同步源设置。
 */
import DOMPurify from 'dompurify'
import { marked } from 'marked'
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { api } from '../api/client'
import FloatingToast from '../components/FloatingToast.vue'
import { askConfirm } from '../utils/confirm'
import type {
  AgentMessage,
  AgentThread,
  AgentThreadDetail,
  Task,
  WorkstationSummary,
} from '../types/models'

const props = defineProps<{
  initialWorkstationId?: string
}>()

const emit = defineEmits<{
  (e: 'changed'): void
  (e: 'open-task', taskId: string): void
  (e: 'open-settings'): void
}>()

const workstations = ref<WorkstationSummary[]>([])
const threads = ref<AgentThread[]>([])
const tasks = ref<Task[]>([])
const selectedId = ref('')
const detail = ref<AgentThreadDetail | null>(null)

const filterWorkstation = ref(props.initialWorkstationId || '')
const filterSource = ref('')
const searchQuery = ref('')
const showIgnored = ref(false)
const showAgentMoreMenu = ref(false)

function closeAgentMenus() {
  showAgentMoreMenu.value = false
}

function onAgentKeydown(ev: KeyboardEvent) {
  if (ev.key === 'Escape') {
    closeAgentMenus()
  }
}

/** 切换「活跃对话 / 已屏蔽」标签页：清空当前勾选与右侧详情避免跨状态误操作，随后按新口径重载列表。 */
function setShowIgnoredMode(val: boolean) {
  if (showIgnored.value === val) return
  showIgnored.value = val
  selectedThreadIds.value = []
  selectedId.value = ''
  detail.value = null
  refreshThreads()
}
const unlinkedOnly = ref(false)
const selectedThreadIds = ref<string[]>([])
const batchBusy = ref(false)
const bindTaskId = ref('')
const detailTab = ref<'messages' | 'summary'>('messages')
const msgFilter = ref('')

watch(
  () => props.initialWorkstationId,
  (ws) => {
    if (ws !== undefined && ws !== filterWorkstation.value) {
      filterWorkstation.value = ws
      loadAll()
    }
  },
)

const loading = ref(false)
const syncingNodeId = ref('')
const showScanModal = ref(false)
const scanSourceScope = ref<'all' | 'codex' | 'antigravity'>('all')
const useConfigCmd = ref(false)
const copiedNodeId = ref('')
const binding = ref(false)
const busyThreadId = ref('')
const msg = ref('')
const errMsg = ref('')

const SCAN_SCOPE_OPTIONS: { key: 'all' | 'codex' | 'antigravity'; label: string }[] = [
  { key: 'all', label: '全部（Codex + Antigravity）' },
  { key: 'codex', label: '仅 Codex' },
  { key: 'antigravity', label: '仅 Antigravity' },
]

const currentOrigin = computed(() =>
  typeof window !== 'undefined' && window.location?.origin
    ? window.location.origin
    : 'http://127.0.0.1:19000',
)

const taskMap = computed(() => {
  const m = new Map<string, Task>()
  for (const t of tasks.value) {
    m.set(t.id, t)
  }
  return m
})

const onlineCount = computed(() => workstations.value.filter((w) => w.online).length)

const filteredMessages = computed<AgentMessage[]>(() => {
  const list = detail.value?.messages || []
  const q = msgFilter.value.trim().toLowerCase()
  if (!q) return list
  return list.filter(
    (m) =>
      m.content.toLowerCase().includes(q) ||
      (m.tool_summary && m.tool_summary.toLowerCase().includes(q)),
  )
})

onMounted(() => {
  window.addEventListener('click', closeAgentMenus)
  window.addEventListener('keydown', onAgentKeydown)
  loadAll()
})

onUnmounted(() => {
  window.removeEventListener('click', closeAgentMenus)
  window.removeEventListener('keydown', onAgentKeydown)
})

async function loadAll() {
  loading.value = true
  errMsg.value = ''
  try {
    const [wsRes, tRes, taskRes] = await Promise.all([
      api.listWorkstations(),
      api.listAgentThreads({
        workstation_id: filterWorkstation.value || undefined,
        source: filterSource.value || undefined,
        q: searchQuery.value.trim() || undefined,
        ignored: showIgnored.value ? 'only' : 'exclude',
        unlinked_only: !showIgnored.value && unlinkedOnly.value ? true : undefined,
        limit: 120,
      }),
      api.listTasks({ include_archived: false }),
    ])
    workstations.value = wsRes.workstations || []
    threads.value = tRes.items || []
    tasks.value = taskRes.tasks || []
    if (!bindTaskId.value && tasks.value.length > 0) {
      bindTaskId.value = tasks.value[0].id
    }
    if (selectedId.value && threads.value.some((t) => t.id === selectedId.value)) {
      await selectThread(selectedId.value)
    } else if (threads.value.length > 0) {
      await selectThread(threads.value[0].id)
    } else {
      selectedId.value = ''
      detail.value = null
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '加载 Agent 对话失败'
  } finally {
    loading.value = false
  }
}

async function refreshThreads() {
  loading.value = true
  errMsg.value = ''
  try {
    const res = await api.listAgentThreads({
      workstation_id: filterWorkstation.value || undefined,
      source: filterSource.value || undefined,
      q: searchQuery.value.trim() || undefined,
      ignored: showIgnored.value ? 'only' : 'exclude',
      unlinked_only: !showIgnored.value && unlinkedOnly.value ? true : undefined,
      limit: 120,
    })
    threads.value = res.items || []
    selectedThreadIds.value = selectedThreadIds.value.filter((id) =>
      threads.value.some((t) => t.id === id),
    )
    if (selectedId.value && threads.value.some((t) => t.id === selectedId.value)) {
      await selectThread(selectedId.value)
    } else if (threads.value.length > 0) {
      await selectThread(threads.value[0].id)
    } else {
      selectedId.value = ''
      detail.value = null
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '检索对话失败'
  } finally {
    loading.value = false
  }
}

function toggleShowIgnored() {
  showIgnored.value = !showIgnored.value
  selectedThreadIds.value = []
  selectedId.value = ''
  detail.value = null
  refreshThreads()
}

function toggleThreadSelect(id: string) {
  if (selectedThreadIds.value.includes(id)) {
    selectedThreadIds.value = selectedThreadIds.value.filter((x) => x !== id)
  } else {
    selectedThreadIds.value = [...selectedThreadIds.value, id]
  }
}

function toggleSelectAllVisibleThreads() {
  if (selectedThreadIds.value.length === threads.value.length && threads.value.length > 0) {
    selectedThreadIds.value = []
  } else {
    selectedThreadIds.value = threads.value.map((t) => t.id)
  }
}

/**
 * 批量处理会话动作：
 * - `reconcile`：校准历史归类与关联计数，无需前置勾选；
 * - `link`：将已选会话批量关联至 `bindTaskId`；
 * - `ignore`：二次确认后批量移除并写入屏蔽表（本地源文件不受影响，后续同步自动跳过）。
 */
async function runBatchThreadAction(action: 'ignore' | 'link' | 'reconcile') {
  if (batchBusy.value) return
  if (action !== 'reconcile' && selectedThreadIds.value.length === 0) return
  if (action === 'link' && !bindTaskId.value) {
    errMsg.value = '请先在批量操作栏选择要关联的目标任务'
    return
  }
  if (action === 'ignore') {
    const ok = await askConfirm({
      title: '批量移除并屏蔽会话',
      message: `确认移除并屏蔽已选的 ${selectedThreadIds.value.length} 条会话？后续同步将不再导入。`,
      confirmText: '确认批量移除',
      danger: true,
    })
    if (!ok) return
  }
  batchBusy.value = true
  errMsg.value = ''
  msg.value = ''
  try {
    const res = await api.batchAgentThreadAction({
      action,
      thread_ids: action === 'reconcile' ? undefined : selectedThreadIds.value,
      task_id: action === 'link' ? bindTaskId.value : undefined,
    })
    selectedThreadIds.value = []
    if (action === 'reconcile') {
      msg.value = `已完成归类状态校准：修复 ${res.reconciled || 0} 条历史状态不一致记录。`
    } else if (action === 'ignore') {
      msg.value = `已批量移除并屏蔽 ${res.processed} 条会话。`
    } else {
      msg.value = `已批量关联 ${res.processed} 条会话到目标任务。`
    }
    await refreshThreads()
    emit('changed')
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '批量处理失败'
  } finally {
    batchBusy.value = false
  }
}

async function selectThread(id: string) {
  selectedId.value = id
  msgFilter.value = ''
  try {
    detail.value = await api.getAgentThread(id)
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '加载对话详情失败'
  }
}

async function openScanModal() {
  showScanModal.value = true
  try {
    const wsRes = await api.listWorkstations()
    workstations.value = wsRes.workstations || []
  } catch {
    // Keep existing workstation list if refresh fails
  }
}

async function syncLocalNode(ws: WorkstationSummary) {
  syncingNodeId.value = ws.id
  msg.value = ''
  errMsg.value = ''
  try {
    const sources = scanSourceScope.value === 'all' ? undefined : [scanSourceScope.value]
    const res = await api.syncLocalWorkstation(ws.id, sources)
    const scopeLabel =
      scanSourceScope.value === 'codex'
        ? 'Codex'
        : scanSourceScope.value === 'antigravity'
          ? 'Antigravity'
          : '全部来源'
    msg.value =
      `节点「${ws.name}」${scopeLabel}扫描完成：同步 ${res.threads_synced} 条对话、${res.evidence_synced} 条证据` +
      (res.warnings?.length ? `（提示：${res.warnings.join('；')}）` : '。')
    await loadAll()
    emit('changed')
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '本机扫描失败'
  } finally {
    syncingNodeId.value = ''
  }
}

/** 生成远端工作站单次同步 CLI 命令，按当前所选来源范围与配置模式拼接参数。 */
function buildRemoteSyncCommand(ws: WorkstationSummary): string {
  const sourceFlag =
    scanSourceScope.value === 'all' ? '' : ` \\\n  --sources ${scanSourceScope.value}`
  if (useConfigCmd.value) {
    return `lagrangian-agent \\\n  --config ~/.lagrangian/agent.yaml${sourceFlag} \\\n  --once`
  }
  const safeName = (ws.name || '').replace(/"/g, '\\"')
  const idPart = ws.id ? ` \\\n  --id "${ws.id}"` : ''
  const namePart = safeName ? ` \\\n  --name "${safeName}"` : ''
  return (
    `lagrangian-agent \\\n` +
    `  --server ${currentOrigin.value} \\\n` +
    `  --token "<你的访问令牌>"${idPart}${namePart}${sourceFlag} \\\n` +
    `  --once`
  )
}

/** 复制远端同步命令：优先使用 Clipboard API，非 HTTPS 或权限受限时降级为隐藏 textarea + `execCommand('copy')`。 */
async function copyRemoteCommand(ws: WorkstationSummary) {
  const text = buildRemoteSyncCommand(ws)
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
    copiedNodeId.value = ws.id
    msg.value = `已复制节点「${ws.name}」的同步命令。`
    window.setTimeout(() => {
      if (copiedNodeId.value === ws.id) copiedNodeId.value = ''
    }, 1800)
  } else {
    errMsg.value = '浏览器拦截了剪贴板权限，请手动选中命令复制。'
  }
}

/** 移除并屏蔽单条会话：提前计算相邻条目作为下一焦点，避免操作后右侧详情区出现空白闪烁。 */
async function ignoreThread(t: AgentThread) {
  const ok = await askConfirm({
    title: '移除并屏蔽会话',
    message: `确认移除并屏蔽会话「${t.title}」？\n不会删除工作机本地原文件，后续同步也不再重新导入。`,
    confirmText: '确认移除',
    danger: true,
  })
  if (!ok) return
  busyThreadId.value = t.id
  msg.value = ''
  errMsg.value = ''
  try {
    const idx = threads.value.findIndex((item) => item.id === t.id)
    const nextId =
      idx >= 0 ? threads.value[idx + 1]?.id || threads.value[idx - 1]?.id || '' : ''
    await api.ignoreAgentThread(t.id)
    msg.value = `已移除并屏蔽会话「${t.title}」。`
    if (selectedId.value === t.id) {
      selectedId.value = nextId
      if (!nextId) detail.value = null
    }
    await loadAll()
    emit('changed')
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '移除会话失败'
  } finally {
    busyThreadId.value = ''
  }
}

async function restoreThread(t: AgentThread) {
  busyThreadId.value = t.id
  msg.value = ''
  errMsg.value = ''
  try {
    const idx = threads.value.findIndex((item) => item.id === t.id)
    const nextId =
      idx >= 0 ? threads.value[idx + 1]?.id || threads.value[idx - 1]?.id || '' : ''
    await api.restoreAgentThread(t.id)
    msg.value = `已恢复会话「${t.title}」，下次同步将重新拉取完整正文。`
    if (selectedId.value === t.id) {
      selectedId.value = nextId
      if (!nextId) detail.value = null
    }
    await loadAll()
    emit('changed')
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '恢复会话失败'
  } finally {
    busyThreadId.value = ''
  }
}

async function bindToTask() {
  if (!detail.value || !bindTaskId.value) return
  binding.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    await api.linkTaskAgentThread(bindTaskId.value, detail.value.thread.id)
    msg.value = '已将当前 Agent 对话绑定至目标任务。'
    await Promise.all([selectThread(detail.value.thread.id), refreshThreads()])
    emit('changed')
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '绑定任务失败'
  } finally {
    binding.value = false
  }
}

async function unbindTask(taskId: string) {
  if (!detail.value) return
  binding.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    await api.unlinkTaskAgentThread(taskId, detail.value.thread.id)
    msg.value = '已解除与任务的关联。'
    await Promise.all([selectThread(detail.value.thread.id), refreshThreads()])
    emit('changed')
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '解绑失败'
  } finally {
    binding.value = false
  }
}

/** 安全渲染对话正文 Markdown：经 `DOMPurify.sanitize` 净化后供 `v-html` 展示。 */
function renderMarkdown(text: string): string {
  const html = marked.parse(text || '', { gfm: true, breaks: true }) as string
  return DOMPurify.sanitize(html)
}

function evidenceLabel(kind: string): string {
  switch (kind) {
    case 'decision':
      return '结论'
    case 'command':
      return '工具/命令'
    case 'file_change':
      return '文件变更'
    case 'artifact':
      return '产物'
    default:
      return '诉求/摘要'
  }
}

function formatTime(ts?: string): string {
  if (!ts) return '-'
  const d = new Date(ts)
  if (Number.isNaN(d.getTime())) return ts
  return d.toLocaleString('zh-CN', { hour12: false })
}
</script>

<template>
  <div class="agents-root">
    <FloatingToast
      :error="errMsg"
      :notice="msg"
      @clear-error="errMsg = ''"
      @clear-notice="msg = ''"
    />

    <div class="agents-layout">
      <!-- Left: Viewport-Locked Sidebar (Active / Ignored Tabs + Filters + Thread List) -->
      <aside class="card list-pane">
        <div class="sidebar-top-bar">
          <div class="sidebar-tabs" role="tablist">
            <button
              type="button"
              role="tab"
              class="sidebar-tab-btn"
              :class="{ active: !showIgnored }"
              @click="setShowIgnoredMode(false)"
            >
              <span>对话</span>
              <span v-if="!showIgnored" class="sidebar-tab-count">{{ threads.length }}</span>
            </button>
            <button
              type="button"
              role="tab"
              class="sidebar-tab-btn"
              :class="{ active: showIgnored }"
              @click="setShowIgnoredMode(true)"
            >
              <span>已屏蔽</span>
              <span v-if="showIgnored" class="sidebar-tab-count">{{ threads.length }}</span>
            </button>
          </div>

          <div class="row" style="gap: 4px; position: relative; flex-shrink: 0">
            <button
              v-if="!showIgnored"
              type="button"
              :class="unlinkedOnly ? 'primary' : 'ghost'"
              style="padding: 4px 8px; font-size: 11.5px"
              title="仅展示尚未关联任务的会话"
              @click="unlinkedOnly = !unlinkedOnly; refreshThreads()"
            >
              仅未关联
            </button>
            <button
              type="button"
              class="ghost"
              title="更多操作"
              aria-label="更多操作"
              style="padding: 4px 8px; font-weight: 700; letter-spacing: 1px"
              @click.stop="showAgentMoreMenu = !showAgentMoreMenu"
            >
              ···
            </button>
            <div v-if="showAgentMoreMenu" class="card stack agent-dropdown-menu" @click.stop>
              <button
                type="button"
                class="ghost agent-menu-item"
                @click="showAgentMoreMenu = false; openScanModal()"
              >
                扫描节点对话（在线 {{ onlineCount }}/{{ workstations.length }}）
              </button>
              <button
                type="button"
                class="ghost agent-menu-item"
                :disabled="batchBusy"
                @click="showAgentMoreMenu = false; runBatchThreadAction('reconcile')"
              >
                校准历史归类状态
              </button>
              <button
                type="button"
                class="ghost agent-menu-item"
                @click="showAgentMoreMenu = false; emit('open-settings')"
              >
                配置同步源与节点
              </button>
            </div>
          </div>
        </div>

        <div class="sidebar-filters stack" style="gap: 6px; flex-shrink: 0">
          <div class="row" style="gap: 6px">
            <input
              v-model="searchQuery"
              style="flex: 1; min-width: 0; font-size: 12.5px"
              placeholder="搜索标题、目录或关键词…"
              @keyup.enter="refreshThreads"
            />
            <button
              type="button"
              class="ghost"
              style="padding: 5px 9px; font-size: 12px; flex-shrink: 0"
              :disabled="loading"
              @click="refreshThreads"
            >
              检索
            </button>
          </div>
          <div class="row" style="gap: 6px">
            <select v-model="filterWorkstation" style="flex: 1; min-width: 0; font-size: 12px" @change="refreshThreads">
              <option value="">全部节点 ({{ workstations.length }})</option>
              <option v-for="ws in workstations" :key="ws.id" :value="ws.id">
                {{ ws.name }} ({{ ws.online ? '在线' : '离线' }})
              </option>
            </select>
            <select v-model="filterSource" style="width: 112px; flex-shrink: 0; font-size: 12px" @change="refreshThreads">
              <option value="">全部来源</option>
              <option value="codex">Codex</option>
              <option value="antigravity">Antigravity</option>
            </select>
          </div>
        </div>

        <div
          v-if="!showIgnored && threads.length > 0"
          class="row batch-bar"
        >
          <label class="row muted" style="font-size: 11.5px; cursor: pointer; gap: 6px">
            <input
              type="checkbox"
              style="width: auto"
              :checked="threads.length > 0 && selectedThreadIds.length === threads.length"
              @change="toggleSelectAllVisibleThreads"
            />
            <span>已选 {{ selectedThreadIds.length }}/{{ threads.length }}</span>
          </label>
          <div v-if="selectedThreadIds.length > 0" class="row" style="gap: 5px; flex-wrap: wrap">
            <select v-model="bindTaskId" style="max-width: 128px; padding: 2px 6px; font-size: 11px">
              <option v-for="tk in tasks" :key="tk.id" :value="tk.id">{{ tk.title }}</option>
            </select>
            <button
              class="primary"
              style="padding: 2px 7px; font-size: 11px"
              :disabled="batchBusy || !bindTaskId"
              @click="runBatchThreadAction('link')"
            >
              关联
            </button>
            <button
              class="ghost danger"
              style="padding: 2px 7px; font-size: 11px"
              :disabled="batchBusy"
              @click="runBatchThreadAction('ignore')"
            >
              移除
            </button>
          </div>
        </div>

        <div class="threads-scroll stack" style="gap: 4px">
          <div v-if="loading && threads.length === 0" class="muted" style="padding: 18px; text-align: center; font-size: 12.5px">
            正在加载会话列表…
          </div>
          <div v-else-if="threads.length === 0" class="muted stack" style="padding: 20px 8px; text-align: center; font-size: 12.5px">
            <span>{{ showIgnored ? '当前没有已屏蔽的会话。' : '暂无已同步的 Agent 对话。' }}</span>
            <span v-if="!showIgnored" style="font-size: 11.5px">
              可在右上角 <code>···</code> 中扫描节点对话或前往设置配置同步源。
            </span>
          </div>

          <div
            v-for="t in threads"
            :key="t.id"
            class="thread-item"
            :class="{ selected: selectedId === t.id }"
            @click="selectThread(t.id)"
          >
            <div class="row" style="justify-content: space-between; gap: 6px">
              <div class="row" style="gap: 5px; flex-wrap: wrap">
                <input
                  v-if="!showIgnored"
                  type="checkbox"
                  style="width: auto; margin: 0"
                  :checked="selectedThreadIds.includes(t.id)"
                  @click.stop
                  @change="toggleThreadSelect(t.id)"
                />
                <span class="badge source-badge" :class="t.source">{{ t.source }}</span>
                <span class="badge">{{ t.workstation_name || t.workstation_id }}</span>
              </div>
              <button
                v-if="showIgnored"
                class="ghost"
                style="padding: 2px 6px; font-size: 11px; color: var(--accent-emerald)"
                :disabled="busyThreadId === t.id"
                @click.stop="restoreThread(t)"
              >
                恢复
              </button>
              <button
                v-else
                class="ghost danger thread-row-action"
                style="padding: 2px 6px; font-size: 11px"
                title="移除并屏蔽该会话（下次同步不再导入）"
                :disabled="busyThreadId === t.id"
                @click.stop="ignoreThread(t)"
              >
                移除
              </button>
            </div>
            <div class="thread-title">{{ t.title }}</div>
            <div v-if="t.workspace" class="muted mono-ellipsis">{{ t.workspace }}</div>
            <div class="row muted" style="font-size: 11px; justify-content: space-between">
              <span>消息 {{ t.message_count }} · 关联任务 {{ t.linked_task_count || 0 }}</span>
              <span>{{ formatTime(t.updated_at) }}</span>
            </div>
          </div>
        </div>
      </aside>

      <!-- Right: Fixed Header + Viewport-Locked Conversation Stream -->
      <div class="detail-pane">
        <template v-if="detail">
          <div class="card stack agent-detail-header" style="gap: 10px">
            <div class="row" style="justify-content: space-between; align-items: flex-start; gap: 10px; flex-wrap: wrap">
              <div class="stack" style="gap: 4px; flex: 1; min-width: 0">
                <div class="row" style="flex-wrap: wrap; gap: 6px; align-items: center">
                  <h2 style="margin: 0; font-size: 17px; line-height: 1.3">{{ detail.thread.title }}</h2>
                  <span class="badge source-badge" :class="detail.thread.source">{{ detail.thread.source }}</span>
                  <span class="badge">{{ detail.thread.workstation_name || detail.thread.workstation_id }}</span>
                  <span v-if="detail.thread.redacted" class="badge">已脱敏</span>
                </div>
                <div class="muted" style="font-size: 12px">
                  <span v-if="detail.thread.workspace">目录：<code>{{ detail.thread.workspace }}</code> · </span>
                  <span>ID：<code>{{ detail.thread.external_id }}</code> · </span>
                  <span>消息 {{ detail.messages?.length || detail.thread.message_count }} · </span>
                  <span>{{ formatTime(detail.thread.updated_at) }}</span>
                </div>
              </div>

              <div class="row" style="gap: 6px; flex-shrink: 0">
                <button
                  v-if="detail.thread.ignored"
                  class="primary"
                  :disabled="busyThreadId === detail.thread.id"
                  @click="restoreThread(detail.thread)"
                >
                  恢复显示
                </button>
                <button
                  v-else
                  class="ghost danger"
                  :disabled="busyThreadId === detail.thread.id"
                  @click="ignoreThread(detail.thread)"
                >
                  移除并屏蔽
                </button>
              </div>
            </div>

            <!-- Compact Task Binding Bar -->
            <div v-if="!detail.thread.ignored" class="row agent-bind-row">
              <div class="row" style="gap: 6px; flex-wrap: wrap; flex: 1; min-width: 0">
                <span class="muted" style="font-size: 12px">关联任务：</span>
                <span v-for="tid in detail.linked_task_ids" :key="tid" class="badge task-chip">
                  <a href="#" @click.prevent="emit('open-task', tid)">
                    {{ taskMap.get(tid)?.title || tid }}
                  </a>
                  <button class="ghost" style="padding: 0 4px" @click="unbindTask(tid)">×</button>
                </span>
                <span v-if="detail.linked_task_ids.length === 0" class="muted" style="font-size: 12px">未关联</span>
              </div>
              <div v-if="tasks.length" class="row" style="gap: 6px; flex-shrink: 0">
                <select v-model="bindTaskId" style="min-width: 200px; max-width: 260px; font-size: 12px; padding: 4px 8px">
                  <option v-for="task in tasks" :key="task.id" :value="task.id">
                    {{ task.title }} ({{ task.status }})
                  </option>
                </select>
                <button class="primary" style="padding: 4px 10px; font-size: 12px" :disabled="binding || !bindTaskId" @click="bindToTask">
                  绑定
                </button>
              </div>
            </div>

            <!-- Embedded Sub-Tabs + Inline Message Filter -->
            <div class="agent-subtabs-bar">
              <div class="agent-subtabs" role="tablist">
                <button
                  type="button"
                  role="tab"
                  class="detail-tab-btn"
                  :class="{ active: detailTab === 'messages' }"
                  @click="detailTab = 'messages'"
                >
                  <span>完整对话</span>
                  <span class="detail-tab-badge">{{ detail.messages?.length || 0 }}</span>
                </button>
                <button
                  type="button"
                  role="tab"
                  class="detail-tab-btn"
                  :class="{ active: detailTab === 'summary' }"
                  @click="detailTab = 'summary'"
                >
                  <span>摘要与证据</span>
                  <span class="detail-tab-badge">{{ detail.evidence.length }}</span>
                </button>
              </div>
              <input
                v-if="detailTab === 'messages' && (detail.messages?.length || 0) > 0"
                v-model="msgFilter"
                style="width: 220px; font-size: 12px; padding: 4px 8px"
                placeholder="在当前对话中过滤关键词…"
              />
            </div>
          </div>

          <section class="card agent-detail-body">
            <!-- Tab 1: Complete Human-AI Conversation -->
            <div v-if="detailTab === 'messages'" class="messages-stream stack">
              <div v-if="!(detail.messages?.length)" class="muted" style="padding: 32px 12px; text-align: center; font-size: 13px">
                {{
                  detail.thread.ignored
                    ? '该会话已屏蔽并清空正文缓存；点击右上角「恢复显示」后下次同步将重新拉取完整正文。'
                    : '当前会话尚未包含完整对话正文，请使用新版 lagrangian-agent 重新同步一次。'
                }}
              </div>
              <div
                v-else-if="filteredMessages.length === 0"
                class="muted"
                style="padding: 32px 12px; text-align: center; font-size: 13px"
              >
                未匹配到包含「{{ msgFilter }}」的消息。
              </div>

              <div
                v-for="m in filteredMessages"
                :key="m.id"
                class="msg-card stack"
                :class="m.role === 'user' ? 'msg-user' : 'msg-assistant'"
              >
                <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 6px">
                  <div class="row" style="gap: 6px">
                    <span class="badge" :class="m.role === 'user' ? 'role-user' : 'role-assistant'">
                      {{ m.role === 'user' ? '用户' : 'Agent' }}
                    </span>
                    <span class="muted" style="font-size: 11px">#{{ m.seq }}</span>
                    <span v-if="m.tool_summary" class="badge tool-badge" :title="m.tool_summary">
                      工具: {{ m.tool_summary }}
                    </span>
                  </div>
                  <span class="muted" style="font-size: 11px">{{ formatTime(m.occurred_at) }}</span>
                </div>
                <pre v-if="m.role === 'user'" class="user-text">{{ m.content }}</pre>
                <!-- eslint-disable-next-line vue/no-v-html -->
                <div v-else class="md-body" v-html="renderMarkdown(m.content)"></div>
              </div>
            </div>

            <!-- Tab 2: Summary & Structured Evidence -->
            <div v-else class="messages-stream stack" style="gap: 12px">
              <div v-if="detail.thread.summary" class="sub-card stack" style="gap: 6px">
                <strong style="font-size: 12.5px; color: var(--accent-cyan)">对话摘要</strong>
                <pre class="summary-pre">{{ detail.thread.summary }}</pre>
              </div>

              <div class="stack" style="gap: 8px">
                <strong style="font-size: 13px">结构化证据线索 ({{ detail.evidence.length }})</strong>
                <div v-if="detail.evidence.length === 0" class="muted" style="font-size: 12.5px">
                  该对话暂无额外提取的结构化证据条目。
                </div>
                <div v-for="ev in detail.evidence" :key="ev.id" class="evidence-item stack">
                  <div class="row" style="justify-content: space-between">
                    <div class="row" style="gap: 6px">
                      <span class="badge ev-kind" :class="ev.kind">{{ evidenceLabel(ev.kind) }}</span>
                      <strong style="font-size: 13px">{{ ev.title }}</strong>
                    </div>
                    <span class="muted" style="font-size: 11px">{{ formatTime(ev.occurred_at) }}</span>
                  </div>
                  <pre class="ev-snippet">{{ ev.snippet }}</pre>
                </div>
              </div>
            </div>
          </section>
        </template>

        <section v-else class="card agent-detail-body agent-empty-state">
          <div class="muted" style="text-align: center; font-size: 13.5px">
            从左侧选择一条 Agent 对话以查看完整人机对话正文并绑定至任务。
          </div>
        </section>
      </div>
    </div>

    <!-- Modal: Scan Node Conversations -->
    <div v-if="showScanModal" class="lg-modal-backdrop" @click.self="showScanModal = false">
      <div class="lg-modal-card scan-modal">
        <div class="lg-modal-head">
          <div class="stack" style="gap: 2px">
            <h3>扫描节点对话</h3>
            <span class="muted" style="font-size: 12px">
              选择要同步的对话来源；本机直连节点可直接扫描，远端节点提供对应终端命令一键复制。
            </span>
          </div>
          <button class="ghost" @click="showScanModal = false">关闭</button>
        </div>

        <div class="lg-modal-body stack" style="gap: 14px">
          <!-- Source Scope Selector -->
          <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 10px">
            <div class="row" style="gap: 6px; flex-wrap: wrap; align-items: center">
              <span class="muted" style="font-size: 12.5px">同步范围：</span>
              <button
                v-for="opt in SCAN_SCOPE_OPTIONS"
                :key="opt.key"
                type="button"
                class="scope-pill"
                :class="{ active: scanSourceScope === opt.key }"
                @click="scanSourceScope = opt.key"
              >
                {{ opt.label }}
              </button>
            </div>
            <label
              v-if="workstations.some((w) => w.mode !== 'local_direct')"
              class="row"
              style="cursor: pointer; font-size: 12px; gap: 6px"
            >
              <input v-model="useConfigCmd" type="checkbox" style="width: auto" />
              <span class="muted">远端已配 agent.yaml（使用精简命令）</span>
            </label>
          </div>

          <!-- Empty State -->
          <div v-if="workstations.length === 0" class="sub-card stack" style="gap: 10px; text-align: center; padding: 24px">
            <span class="muted">尚未添加任何工作节点。</span>
            <div>
              <button
                class="primary"
                @click="showScanModal = false; emit('open-settings')"
              >
                前往配置同步源与节点
              </button>
            </div>
          </div>

          <!-- Workstation Cards -->
          <div v-else class="stack" style="gap: 10px">
            <div v-for="ws in workstations" :key="ws.id" class="scan-node-card stack" style="gap: 10px">
              <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
                <div class="stack" style="gap: 4px">
                  <div class="row" style="gap: 7px; flex-wrap: wrap; align-items: center">
                    <strong style="font-size: 14px">{{ ws.name }}</strong>
                    <span
                      class="badge mode-badge"
                      :class="ws.mode === 'local_direct' ? 'mode-local' : 'mode-remote'"
                    >
                      {{ ws.mode === 'local_direct' ? '本机直连' : '远端代理' }}
                    </span>
                    <span
                      class="badge"
                      :style="{ color: ws.online ? 'var(--accent-emerald)' : 'var(--text-secondary)' }"
                    >
                      {{ ws.online ? '在线' : ws.status === 'pending' ? '未连接' : '离线' }}
                    </span>
                  </div>
                  <span class="muted" style="font-size: 12px">
                    ID：<code>{{ ws.id }}</code>
                    <template v-if="ws.os"> · {{ ws.os }}/{{ ws.arch }}</template>
                    · 已同步会话 {{ ws.thread_count }} 条
                    <template v-if="ws.sources?.length">
                      · 对话源：{{ ws.sources.map((s) => `${s.driver}${s.enabled ? '' : '(停用)'}`).join(' / ') }}
                    </template>
                  </span>
                </div>

                <div class="row" style="gap: 6px">
                  <button
                    v-if="ws.mode === 'local_direct'"
                    class="primary"
                    :disabled="syncingNodeId !== ''"
                    @click="syncLocalNode(ws)"
                  >
                    {{ syncingNodeId === ws.id ? '同步中…' : '立即同步' }}
                  </button>
                  <button
                    v-else
                    type="button"
                    @click="copyRemoteCommand(ws)"
                  >
                    {{ copiedNodeId === ws.id ? '已复制' : '复制同步命令' }}
                  </button>
                </div>
              </div>

              <!-- Remote Command Block -->
              <template v-if="ws.mode !== 'local_direct'">
                <pre class="scan-cmd-code">{{ buildRemoteSyncCommand(ws) }}</pre>
                <span class="muted" style="font-size: 11.5px">
                  在「{{ ws.name }}」终端执行以上命令即可触发一次{{
                    scanSourceScope === 'codex'
                      ? ' Codex '
                      : scanSourceScope === 'antigravity'
                        ? ' Antigravity '
                        : '全量'
                  }}同步（不影响该节点原有服务端配置）。
                </span>
              </template>
            </div>
          </div>
        </div>

        <div class="lg-modal-foot">
          <button class="ghost" @click="showScanModal = false; emit('open-settings')">
            管理工作节点与对话源
          </button>
          <button class="primary" @click="showScanModal = false">完成</button>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.agents-root {
  display: flex;
  flex-direction: column;
}
.agents-layout {
  display: grid;
  grid-template-columns: 350px minmax(0, 1fr);
  gap: 18px;
  height: calc(100vh - 98px);
  align-items: stretch;
}
.list-pane {
  height: 100%;
  min-height: 0;
  display: flex;
  flex-direction: column;
  gap: 10px;
  overflow: visible;
  border: 1px solid var(--hairline);
}
.sidebar-top-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  flex-shrink: 0;
  padding-bottom: 8px;
  border-bottom: 1px solid var(--hairline);
}
.sidebar-tabs {
  display: inline-flex;
  gap: 4px;
}
.sidebar-tab-btn {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  padding: 5px 10px;
  font-size: 13px;
  font-weight: 500;
  color: var(--text-secondary);
  background: transparent;
  border: none;
  border-radius: 7px;
  cursor: pointer;
}
.sidebar-tab-btn:hover {
  background: var(--bg-subtle);
  color: var(--text-primary);
}
.sidebar-tab-btn.active {
  background: var(--bg-active);
  color: var(--accent-primary);
  font-weight: 600;
}
.sidebar-tab-count {
  font-size: 11px;
  padding: 1px 6px;
  border-radius: 999px;
  background: var(--bg-subtle);
  color: var(--text-muted);
  font-variant-numeric: tabular-nums;
}
.sidebar-tab-btn.active .sidebar-tab-count {
  background: color-mix(in srgb, var(--accent-primary) 18%, transparent);
  color: var(--accent-primary);
}
.agent-dropdown-menu {
  position: absolute;
  right: 0;
  top: calc(100% + 6px);
  z-index: 40;
  min-width: 210px;
  padding: 5px;
  gap: 2px;
  border: 1px solid var(--hairline-strong);
  box-shadow: 0 12px 32px rgba(0, 0, 0, 0.24);
}
.agent-menu-item {
  width: 100%;
  display: flex;
  align-items: center;
  justify-content: flex-start;
  text-align: left;
  padding: 7px 10px;
  font-size: 12.5px;
}
.batch-bar {
  justify-content: space-between;
  gap: 6px;
  padding-bottom: 8px;
  border-bottom: 1px solid var(--hairline);
  flex-wrap: wrap;
  flex-shrink: 0;
}
.threads-scroll {
  flex: 1;
  min-height: 0;
  overflow-y: auto;
  overflow-x: hidden;
  padding-right: 2px;
}
.thread-row-action {
  opacity: 0.35;
  transition: opacity 0.14s ease;
}
.thread-item:hover .thread-row-action {
  opacity: 1;
}
.detail-pane {
  min-width: 0;
  height: 100%;
  min-height: 0;
  display: flex;
  flex-direction: column;
  gap: 14px;
}
.agent-detail-header {
  flex-shrink: 0;
  padding: 14px 18px 0;
  border: 1px solid var(--hairline);
}
.agent-bind-row {
  justify-content: space-between;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
  padding: 8px 10px;
  border-radius: 8px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
}
.agent-subtabs-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  flex-wrap: wrap;
  border-top: 1px solid var(--hairline);
  padding-top: 4px;
}
.agent-subtabs {
  display: flex;
  align-items: center;
  gap: 4px;
}
.detail-tab-btn {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 8px 12px;
  font-size: 13px;
  font-weight: 500;
  color: var(--text-secondary);
  background: transparent;
  border: none;
  border-bottom: 2px solid transparent;
  border-radius: 6px 6px 0 0;
  cursor: pointer;
}
.detail-tab-btn:hover {
  color: var(--text-primary);
  background: var(--bg-subtle);
}
.detail-tab-btn.active {
  color: var(--accent-primary);
  border-bottom-color: var(--accent-primary);
  font-weight: 600;
}
.detail-tab-badge {
  font-size: 11px;
  line-height: 1;
  padding: 2px 6px;
  border-radius: 999px;
  background: var(--bg-subtle);
  color: var(--text-secondary);
  font-variant-numeric: tabular-nums;
}
.detail-tab-btn.active .detail-tab-badge {
  background: color-mix(in srgb, var(--accent-primary) 14%, transparent);
  color: var(--accent-primary);
}
.agent-detail-body {
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
  overflow: hidden;
  border: 1px solid var(--hairline);
}
.agent-empty-state {
  align-items: center;
  justify-content: center;
  padding: 40px;
}
.thread-item {
  border: none;
  border-bottom: 1px solid var(--hairline);
  border-radius: 8px;
  padding: 10px 10px;
  cursor: pointer;
  display: flex;
  flex-direction: column;
  gap: 5px;
  background: transparent;
  transition: background 0.14s ease;
}
.thread-item:hover {
  background: var(--bg-subtle);
}
.thread-item.selected {
  background: var(--bg-active);
}
.thread-title {
  font-weight: 500;
  font-size: 13.5px;
  line-height: 1.45;
  word-break: break-word;
}
.mono-ellipsis {
  font-family: var(--font-mono);
  font-size: 11.5px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.source-badge.codex {
  color: var(--accent-cyan);
}
.source-badge.antigravity {
  color: var(--accent-violet);
}
.sub-card {
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
  border-radius: 10px;
  padding: 14px 16px;
}
.messages-stream {
  flex: 1;
  min-height: 0;
  overflow-y: auto;
  overflow-x: hidden;
  padding-right: 4px;
  gap: 12px;
}
.msg-card {
  border: none;
  border-radius: 10px;
  padding: 14px 16px;
  gap: 8px;
}
.msg-user {
  background: var(--bg-active);
}
.msg-assistant {
  background: var(--bg-surface);
}
.role-user {
  color: var(--accent-cyan);
}
.role-assistant {
  color: var(--accent-emerald);
}
.tool-badge {
  max-width: 360px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  color: var(--text-secondary);
  font-size: 12px;
}
.user-text,
.summary-pre,
.ev-snippet {
  margin: 0;
  white-space: pre-wrap;
  word-break: break-word;
  font-family: inherit;
  font-size: 14px;
  line-height: 1.65;
  color: var(--text-primary);
}
.md-body {
  font-size: 14px;
  line-height: 1.7;
  color: var(--text-primary);
  word-break: break-word;
}
.md-body :deep(p) {
  margin: 0 0 8px;
}
.md-body :deep(p:last-child) {
  margin-bottom: 0;
}
.md-body :deep(pre) {
  background: var(--bg-code);
  border: 1px solid var(--hairline);
  border-radius: 8px;
  padding: 12px 14px;
  overflow-x: auto;
  font-size: 12px;
}
.md-body :deep(code) {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 12px;
}
.md-body :deep(table) {
  border-collapse: collapse;
  width: 100%;
  margin: 8px 0;
  font-size: 12.5px;
}
.md-body :deep(th),
.md-body :deep(td) {
  border: 1px solid var(--border-subtle);
  padding: 5px 8px;
  text-align: left;
}
.md-body :deep(a) {
  color: var(--accent-cyan);
}
.evidence-item {
  border: 1px solid var(--border-subtle);
  border-radius: 8px;
  padding: 10px 12px;
  background: var(--bg-surface);
  gap: 6px;
}
.ev-kind.decision {
  color: var(--accent-emerald);
}
.ev-kind.command {
  color: var(--accent-cyan);
}
.ev-kind.file_change {
  color: var(--accent-amber);
}
.ev-kind.artifact {
  color: var(--accent-violet);
}
.task-chip a {
  color: var(--accent-cyan);
  text-decoration: none;
}
.scan-modal {
  max-width: 720px;
}
.scope-pill {
  padding: 5px 12px;
  font-size: 12.5px;
  border-radius: 999px;
  background: var(--bg-elevated);
  color: var(--text-secondary);
  border: 1px solid var(--hairline);
}
.scope-pill:hover {
  background: var(--bg-hover);
  color: var(--text-primary);
}
.scope-pill.active,
.scope-pill.active:hover {
  background: var(--accent-primary);
  color: var(--accent-primary-ink);
  border-color: transparent;
  font-weight: 600;
}
.scan-node-card {
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
  border-radius: 10px;
  padding: 12px 14px;
}
.mode-badge {
  font-weight: 600;
}
.mode-local {
  background: var(--ok-bg);
  color: var(--accent-emerald);
}
.mode-remote {
  background: var(--bg-active);
  color: var(--accent-primary);
}
.scan-cmd-code {
  margin: 0;
  padding: 10px 12px;
  border-radius: var(--radius);
  background: var(--bg-code);
  color: var(--text-code);
  border: 1px solid var(--hairline);
  font-family: var(--font-mono);
  font-size: 12px;
  line-height: 1.55;
  overflow-x: auto;
  white-space: pre;
}
@media (max-width: 960px) {
  .agents-layout {
    grid-template-columns: 1fr;
    height: auto;
  }
  .list-pane,
  .detail-pane,
  .agent-detail-body {
    height: auto;
    overflow: visible;
  }
  .threads-scroll,
  .messages-stream {
    overflow: visible;
  }
}
</style>
