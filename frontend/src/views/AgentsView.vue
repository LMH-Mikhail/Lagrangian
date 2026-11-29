<script setup lang="ts">
import DOMPurify from 'dompurify'
import { marked } from 'marked'
import { computed, onMounted, ref } from 'vue'
import { api } from '../api/client'
import { useAutoDismiss } from '../utils/autoDismiss'
import type {
  AgentMessage,
  AgentThread,
  AgentThreadDetail,
  Task,
  WorkstationSummary,
} from '../types/models'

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

const filterWorkstation = ref('')
const filterSource = ref('')
const searchQuery = ref('')
const showIgnored = ref(false)
const bindTaskId = ref('')
const detailTab = ref<'messages' | 'summary'>('messages')
const msgFilter = ref('')

const loading = ref(false)
const syncing = ref(false)
const binding = ref(false)
const busyThreadId = ref('')
const msg = ref('')
const errMsg = ref('')
useAutoDismiss(msg, 3000)
useAutoDismiss(errMsg, 3000)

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

onMounted(loadAll)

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
      limit: 120,
    })
    threads.value = res.items || []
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
  selectedId.value = ''
  detail.value = null
  refreshThreads()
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

async function triggerLocalSync() {
  syncing.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    const res = await api.syncLocalAgents()
    msg.value =
      `本机直连扫描完成：同步 ${res.threads_synced} 条对话、${res.evidence_synced} 条证据` +
      (res.warnings?.length ? `（提示：${res.warnings.join('；')}）` : '。')
    await loadAll()
    emit('changed')
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '本机扫描失败'
  } finally {
    syncing.value = false
  }
}

async function ignoreThread(t: AgentThread) {
  if (!confirm(`确认移除并屏蔽会话「${t.title}」？（不会删除工作机本地原文件，后续同步也不再重新导入）`)) return
  busyThreadId.value = t.id
  msg.value = ''
  errMsg.value = ''
  try {
    await api.ignoreAgentThread(t.id)
    msg.value = `已移除并屏蔽会话「${t.title}」。`
    if (selectedId.value === t.id) {
      selectedId.value = ''
      detail.value = null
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
    await api.restoreAgentThread(t.id)
    msg.value = `已恢复会话「${t.title}」，下次同步将重新拉取完整正文。`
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
  <div class="stack">
    <div class="card stack">
      <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 10px">
        <div>
          <div class="row">
            <h2 style="margin: 0; font-size: 16px">
              {{ showIgnored ? '已屏蔽的 Agent 会话' : 'Agent 对话与完整记录' }}
            </h2>
            <span class="badge">节点 {{ workstations.length }}（在线 {{ onlineCount }}）</span>
            <span class="badge">{{ showIgnored ? '已屏蔽' : '会话' }} {{ threads.length }}</span>
          </div>
          <span class="muted">
            汇聚本机与跨工作节点同步的 Codex / Antigravity 完整人机对话正文，支持任务绑定与屏蔽无用会话。
          </span>
        </div>
        <div class="row">
          <button :class="{ primary: showIgnored }" @click="toggleShowIgnored">
            {{ showIgnored ? '返回正常会话' : '查看已屏蔽会话' }}
          </button>
          <button :disabled="syncing" @click="triggerLocalSync">
            {{ syncing ? '扫描中…' : '扫描本机对话' }}
          </button>
          <button class="ghost" @click="emit('open-settings')">配置同步源与节点</button>
        </div>
      </div>

      <div class="filter-bar">
        <select v-model="filterWorkstation" @change="refreshThreads">
          <option value="">全部工作节点 ({{ workstations.length }})</option>
          <option v-for="ws in workstations" :key="ws.id" :value="ws.id">
            {{ ws.name }} ({{ ws.os }}/{{ ws.arch }} · {{ ws.online ? '在线' : '离线' }})
          </option>
        </select>
        <select v-model="filterSource" @change="refreshThreads">
          <option value="">全部来源 (Codex / Antigravity)</option>
          <option value="codex">Codex</option>
          <option value="antigravity">Antigravity</option>
        </select>
        <input
          v-model="searchQuery"
          placeholder="搜索对话标题、工作区目录或摘要关键词…"
          @keyup.enter="refreshThreads"
        />
        <button class="primary" :disabled="loading" @click="refreshThreads">检索</button>
      </div>
    </div>

    <div v-if="msg" class="notice-banner">{{ msg }}</div>
    <div v-if="errMsg" class="error-banner">{{ errMsg }}</div>

    <div class="agents-layout">
      <!-- Left: Thread List -->
      <section class="card stack list-pane">
        <div v-if="loading && threads.length === 0" class="muted" style="padding: 18px; text-align: center">
          正在加载会话列表…
        </div>
        <div v-else-if="threads.length === 0" class="muted stack" style="padding: 20px; text-align: center">
          <span>{{ showIgnored ? '当前没有已屏蔽的会话。' : '暂无已同步的 Agent 对话。' }}</span>
          <span v-if="!showIgnored" style="font-size: 12px">
            可在「配置与组件 → Agent 对话同步」添加工作节点并运行 <code>lagrangian-agent</code> 同步。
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
              class="ghost danger"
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
      </section>

      <!-- Right: Thread Detail & Complete Conversation -->
      <section class="card stack detail-pane">
        <template v-if="detail">
          <div class="row" style="justify-content: space-between; align-items: flex-start; gap: 10px; flex-wrap: wrap">
            <div class="stack" style="gap: 6px; flex: 1">
              <div class="row" style="flex-wrap: wrap; gap: 6px">
                <span class="badge source-badge" :class="detail.thread.source">{{ detail.thread.source }}</span>
                <span class="badge">{{ detail.thread.workstation_name || detail.thread.workstation_id }}</span>
                <span class="badge">ID: <code>{{ detail.thread.external_id }}</code></span>
                <span v-if="detail.thread.redacted" class="badge">已脱敏</span>
              </div>
              <h3 style="margin: 2px 0 0; font-size: 17px">{{ detail.thread.title }}</h3>
              <div class="muted" style="font-size: 12px">
                <span v-if="detail.thread.workspace">工作目录：<code>{{ detail.thread.workspace }}</code> · </span>
                <span>消息数：{{ detail.messages?.length || detail.thread.message_count }} · </span>
                <span>更新时间：{{ formatTime(detail.thread.updated_at) }}</span>
              </div>
            </div>

            <div class="row">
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
                class="danger"
                :disabled="busyThreadId === detail.thread.id"
                @click="ignoreThread(detail.thread)"
              >
                移除并屏蔽会话
              </button>
            </div>
          </div>

          <!-- Task Binding (for active threads) -->
          <div v-if="!detail.thread.ignored" class="sub-card stack" style="gap: 8px">
            <div class="row" style="justify-content: space-between; flex-wrap: wrap">
              <strong style="font-size: 13px">关联任务台账 ({{ detail.linked_task_ids.length }})</strong>
              <div v-if="tasks.length" class="row" style="gap: 6px">
                <select v-model="bindTaskId" style="min-width: 220px">
                  <option v-for="task in tasks" :key="task.id" :value="task.id">
                    {{ task.title }} ({{ task.status }})
                  </option>
                </select>
                <button class="primary" :disabled="binding || !bindTaskId" @click="bindToTask">
                  绑定到任务
                </button>
              </div>
              <span v-else class="muted" style="font-size: 12px">暂无可绑定任务</span>
            </div>

            <div v-if="detail.linked_task_ids.length" class="row" style="flex-wrap: wrap; gap: 6px">
              <span v-for="tid in detail.linked_task_ids" :key="tid" class="badge task-chip">
                <a href="#" @click.prevent="emit('open-task', tid)">
                  {{ taskMap.get(tid)?.title || tid }}
                </a>
                <button class="ghost" style="padding: 0 4px" @click="unbindTask(tid)">×</button>
              </span>
            </div>
          </div>

          <!-- Sub-tabs: Full Messages vs Summary & Evidence -->
          <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
            <div class="row" style="gap: 6px">
              <button :class="{ primary: detailTab === 'messages' }" @click="detailTab = 'messages'">
                完整对话 ({{ detail.messages?.length || 0 }})
              </button>
              <button :class="{ primary: detailTab === 'summary' }" @click="detailTab = 'summary'">
                摘要与证据 ({{ detail.evidence.length }})
              </button>
            </div>
            <input
              v-if="detailTab === 'messages' && (detail.messages?.length || 0) > 0"
              v-model="msgFilter"
              style="width: 240px"
              placeholder="在当前对话中过滤关键词…"
            />
          </div>

          <!-- Tab 1: Complete Human-AI Conversation -->
          <div v-if="detailTab === 'messages'" class="messages-stream stack">
            <div v-if="!(detail.messages?.length)" class="muted" style="padding: 20px; text-align: center; font-size: 13px">
              {{
                detail.thread.ignored
                  ? '该会话已屏蔽并清空正文缓存；点击右上角「恢复显示」后下次同步将重新拉取完整正文。'
                  : '当前会话尚未包含完整对话正文，请使用新版 lagrangian-agent 重新同步一次。'
              }}
            </div>
            <div
              v-else-if="filteredMessages.length === 0"
              class="muted"
              style="padding: 20px; text-align: center; font-size: 13px"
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
          <div v-else class="stack" style="gap: 10px">
            <div v-if="detail.thread.summary" class="sub-card stack" style="gap: 4px">
              <strong style="font-size: 12px; color: var(--accent-cyan)">对话摘要</strong>
              <pre class="summary-pre">{{ detail.thread.summary }}</pre>
            </div>

            <div class="stack" style="gap: 8px">
              <strong style="font-size: 13px">结构化证据线索 ({{ detail.evidence.length }})</strong>
              <div v-if="detail.evidence.length === 0" class="muted" style="font-size: 12px">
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
        </template>

        <div v-else class="muted" style="text-align: center; padding: 48px 12px">
          从左侧选择一条 Agent 对话以查看完整人机对话正文并绑定至任务。
        </div>
      </section>
    </div>
  </div>
</template>

<style scoped>
.filter-bar {
  display: grid;
  grid-template-columns: 240px 210px 1fr auto;
  gap: 8px;
}
.agents-layout {
  display: grid;
  grid-template-columns: 360px 1fr;
  gap: 14px;
  align-items: start;
}
.list-pane {
  max-height: calc(100vh - 230px);
  overflow-y: auto;
}
.detail-pane {
  min-width: 0;
}
.thread-item {
  border: 1px solid var(--border-subtle);
  border-radius: 8px;
  padding: 10px 12px;
  cursor: pointer;
  display: flex;
  flex-direction: column;
  gap: 6px;
  background: rgba(7, 11, 20, 0.35);
}
.thread-item:hover,
.thread-item.selected {
  border-color: var(--accent-cyan);
  background: rgba(56, 189, 248, 0.09);
}
.thread-title {
  font-weight: 500;
  font-size: 13px;
  line-height: 1.4;
}
.mono-ellipsis {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 11px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.source-badge.codex {
  border-color: rgba(56, 189, 248, 0.5);
  color: #7dd3fc;
}
.source-badge.antigravity {
  border-color: rgba(167, 139, 250, 0.5);
  color: #c4b5fd;
}
.sub-card {
  background: rgba(7, 11, 20, 0.45);
  border: 1px solid var(--border-subtle);
  border-radius: 8px;
  padding: 10px 12px;
}
.messages-stream {
  max-height: calc(100vh - 380px);
  overflow-y: auto;
  padding-right: 4px;
  gap: 10px;
}
.msg-card {
  border: 1px solid var(--border-subtle);
  border-radius: 9px;
  padding: 10px 14px;
  gap: 8px;
}
.msg-user {
  background: rgba(30, 58, 138, 0.22);
  border-color: rgba(56, 189, 248, 0.3);
}
.msg-assistant {
  background: rgba(15, 23, 42, 0.65);
}
.role-user {
  color: #7dd3fc;
  border-color: rgba(56, 189, 248, 0.45);
}
.role-assistant {
  color: #a7f3d0;
  border-color: rgba(52, 211, 153, 0.45);
}
.tool-badge {
  max-width: 360px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  color: #cbd5e1;
  font-size: 11px;
}
.user-text,
.summary-pre,
.ev-snippet {
  margin: 0;
  white-space: pre-wrap;
  word-break: break-word;
  font-family: inherit;
  font-size: 13px;
  line-height: 1.6;
  color: #e2e8f0;
}
.md-body {
  font-size: 13.5px;
  line-height: 1.65;
  color: #e2e8f0;
  word-break: break-word;
}
.md-body :deep(p) {
  margin: 0 0 8px;
}
.md-body :deep(p:last-child) {
  margin-bottom: 0;
}
.md-body :deep(pre) {
  background: rgba(2, 6, 23, 0.85);
  border: 1px solid var(--border-subtle);
  border-radius: 6px;
  padding: 10px 12px;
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
  background: rgba(15, 23, 42, 0.5);
  gap: 6px;
}
.ev-kind.decision {
  color: #34d399;
}
.ev-kind.command {
  color: #38bdf8;
}
.ev-kind.file_change {
  color: #fbbf24;
}
.ev-kind.artifact {
  color: #c084fc;
}
.task-chip a {
  color: var(--accent-cyan);
  text-decoration: none;
}
.notice-banner {
  background: rgba(52, 211, 153, 0.12);
  border: 1px solid rgba(52, 211, 153, 0.35);
  color: #a7f3d0;
  border-radius: 8px;
  padding: 8px 12px;
}
@media (max-width: 960px) {
  .filter-bar,
  .agents-layout {
    grid-template-columns: 1fr;
  }
}
</style>
