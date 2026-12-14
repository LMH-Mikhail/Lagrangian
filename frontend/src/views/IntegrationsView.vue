<script setup lang="ts">
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { api } from '../api/client'
import FloatingToast from '../components/FloatingToast.vue'
import type {
  IntegrationConnection,
  TrackedIssueWithFollowup,
  RunIssueRef,
  Task,
} from '../types/models'

const props = defineProps<{
  initialConnectionId?: string
  initialIssueKey?: string
}>()

const emit = defineEmits<{
  (e: 'changed'): void
  (e: 'open-settings'): void
  (e: 'launch-batch-runner', issues: RunIssueRef[]): void
}>()

const connections = ref<IntegrationConnection[]>([])
const tasks = ref<Task[]>([])
const loading = ref(false)
const errMsg = ref('')
const noticeMsg = ref('')

// Jira state
const selectedJiraId = ref('')
const jiraFilter = reactive({
  project: '',
  statuses: '',
  q: '',
  onlyMe: true,
})
const jiraIssues = ref<TrackedIssueWithFollowup[]>([])
const localStateFilter = ref('')
const followupDrafts = reactive<Record<string, { state: string; reason: string }>>({})
const linkTaskMap = reactive<Record<string, string>>({})
const selectedIssueKeys = ref<string[]>([])

const selectedIssueSet = computed(() => new Set(selectedIssueKeys.value))

const allVisibleSelected = computed(
  () =>
    filteredJiraIssues.value.length > 0 &&
    filteredJiraIssues.value.every((it) => selectedIssueSet.value.has(it.key)),
)

function toggleIssueSelected(key: string) {
  if (selectedIssueSet.value.has(key)) {
    selectedIssueKeys.value = selectedIssueKeys.value.filter((k) => k !== key)
  } else {
    selectedIssueKeys.value = [...selectedIssueKeys.value, key]
  }
}

function toggleSelectAllVisible() {
  if (allVisibleSelected.value) {
    const visibleSet = new Set(filteredJiraIssues.value.map((x) => x.key))
    selectedIssueKeys.value = selectedIssueKeys.value.filter((k) => !visibleSet.has(k))
  } else {
    const merged = new Set(selectedIssueKeys.value)
    for (const it of filteredJiraIssues.value) {
      merged.add(it.key)
    }
    selectedIssueKeys.value = Array.from(merged)
  }
}

function launchBatchAutoRun() {
  const byKey = new Map(jiraIssues.value.map((x) => [x.key, x]))
  const refs: RunIssueRef[] = []
  for (const k of selectedIssueKeys.value) {
    const it = byKey.get(k)
    if (!it) continue
    refs.push({
      connection_id: selectedJiraId.value,
      key: it.key,
      title: it.title,
      web_url: it.web_url,
    })
  }
  if (refs.length === 0) return
  emit('launch-batch-runner', refs)
}

const jiraConns = computed(() =>
  connections.value.filter((c) => c.kind === 'issue_tracker' && c.enabled),
)

const activeJiraConn = computed(() =>
  jiraConns.value.find((c) => c.id === selectedJiraId.value) || null,
)

const filteredJiraIssues = computed(() => {
  if (!localStateFilter.value) return jiraIssues.value
  return jiraIssues.value.filter((item) => item.local_state === localStateFilter.value)
})

const localStateMeta: Record<string, { label: string; color: string }> = {
  active: { label: '跟踪中', color: 'var(--accent-cyan)' },
  paused: { label: '已搁置', color: '#f59e0b' },
  pending_retest: { label: '待复测', color: '#c084fc' },
  verified: { label: '已验收', color: 'var(--accent-emerald)' },
}

watch(
  () => [props.initialConnectionId, props.initialIssueKey],
  async ([connId, issueKey]) => {
    if (connId && jiraConns.value.some((c) => c.id === connId)) {
      selectedJiraId.value = connId
    }
    if (issueKey && selectedJiraId.value) {
      jiraFilter.q = issueKey
      jiraFilter.onlyMe = false
      await queryJira()
    }
  },
)

onMounted(loadInit)

async function loadInit() {
  errMsg.value = ''
  try {
    const [connRes, taskRes] = await Promise.all([
      api.listConnections('issue_tracker'),
      api.listTasks({ include_archived: false }),
    ])
    connections.value = connRes.connections
    tasks.value = taskRes.tasks
    const wantConn = (props.initialConnectionId || '').trim()
    if (wantConn && jiraConns.value.some((c) => c.id === wantConn)) {
      selectedJiraId.value = wantConn
    } else if (!selectedJiraId.value && jiraConns.value.length > 0) {
      selectedJiraId.value = jiraConns.value[0].id
    }
    const wantIssue = (props.initialIssueKey || '').trim()
    if (wantIssue && selectedJiraId.value) {
      jiraFilter.q = wantIssue
      jiraFilter.onlyMe = false
      await queryJira()
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '加载外部工单初始化数据失败'
  }
}

async function queryJira() {
  if (!selectedJiraId.value) return
  loading.value = true
  errMsg.value = ''
  noticeMsg.value = ''
  try {
    const res = await api.jiraIssues(selectedJiraId.value, {
      project: jiraFilter.project.trim(),
      statuses: jiraFilter.statuses.trim(),
      assignee: jiraFilter.onlyMe ? 'me' : '',
      q: jiraFilter.q.trim(),
    })
    jiraIssues.value = res.issues
    const validKeys = new Set(res.issues.map((x) => x.key))
    selectedIssueKeys.value = selectedIssueKeys.value.filter((k) => validKeys.has(k))
    for (const item of res.issues) {
      followupDrafts[item.key] = {
        state: item.local_state || 'active',
        reason: item.reason || '',
      }
      if (!linkTaskMap[item.key] && tasks.value.length > 0) {
        linkTaskMap[item.key] = tasks.value[0].id
      }
    }
    noticeMsg.value = `查询完成，返回 ${res.issues.length} 条工单。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '查询工单失败'
  } finally {
    loading.value = false
  }
}

async function saveFollowup(issue: TrackedIssueWithFollowup) {
  if (!selectedJiraId.value) return
  const draft = followupDrafts[issue.key] || { state: issue.local_state, reason: issue.reason }
  errMsg.value = ''
  noticeMsg.value = ''
  try {
    const saved = await api.setFollowup({
      connection_id: selectedJiraId.value,
      issue_key: issue.key,
      title: issue.title,
      web_url: issue.web_url,
      remote_state: issue.status,
      local_state: draft.state,
      reason: draft.reason,
    })
    issue.local_state = saved.local_state
    issue.reason = saved.reason
    noticeMsg.value = `已更新 ${issue.key} 本地跟踪状态为「${localStateMeta[saved.local_state]?.label || saved.local_state}」（不回写远端系统）。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '保存本地跟踪状态失败'
  }
}

async function linkJiraIssue(issue: TrackedIssueWithFollowup) {
  const taskId = linkTaskMap[issue.key]
  if (!selectedJiraId.value || !taskId) {
    errMsg.value = '请先选择要关联的目标任务。'
    return
  }
  errMsg.value = ''
  noticeMsg.value = ''
  try {
    await api.linkRemote(taskId, {
      connection_id: selectedJiraId.value,
      remote_kind: 'issue',
      remote_key: issue.key,
      title: issue.title,
      remote_state: issue.status,
      web_url: issue.web_url,
    })
    emit('changed')
    const target = tasks.value.find((t) => t.id === taskId)
    noticeMsg.value = `已将工单 ${issue.key} 关联到任务「${target?.title || taskId}」。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '关联工单失败'
  }
}
</script>

<template>
  <div class="stack">
    <div class="card row" style="justify-content: space-between; flex-wrap: wrap">
      <div>
        <div class="row" style="gap: 8px; flex-wrap: wrap">
          <h2 style="margin: 0; font-size: 16px">工单跟踪</h2>
          <span class="badge tabular">已连接 {{ jiraConns.length }} 个系统</span>
        </div>
        <span class="muted">
          查看指派给你的外部工单，标记跟踪/搁置/待复测状态，并关联到对应任务。
        </span>
      </div>
      <div class="row">
        <button class="ghost" @click="emit('open-settings')">管理工单系统</button>
      </div>
    </div>

    <FloatingToast
      :error="errMsg"
      :notice="noticeMsg"
      @clear-error="errMsg = ''"
      @clear-notice="noticeMsg = ''"
    />

    <section class="card stack">
      <div v-if="jiraConns.length === 0" class="stack" style="align-items: center; padding: 32px 12px">
        <p class="muted" style="margin: 0">尚未连接外部工单系统。</p>
        <button class="primary" @click="emit('open-settings')">前往「接入与设置 → 工单系统」添加连接</button>
      </div>

      <template v-else>
        <div class="filter-grid">
          <label class="field">
            <span>工单系统</span>
            <select v-model="selectedJiraId">
              <option v-for="c in jiraConns" :key="c.id" :value="c.id">
                {{ c.name }} ({{ c.base_url }})
              </option>
            </select>
          </label>
          <label class="field">
            <span>项目 Key（可选）</span>
            <input
              v-model="jiraFilter.project"
              :placeholder="activeJiraConn?.options?.default_project || '留空不限项目'"
            />
          </label>
          <label class="field">
            <span>状态筛选（可选，逗号分隔）</span>
            <input
              v-model="jiraFilter.statuses"
              :placeholder="activeJiraConn?.options?.inspection_statuses || '留空使用默认筛选'"
            />
          </label>
          <label class="field">
            <span>关键词 / 工单号</span>
            <input v-model="jiraFilter.q" placeholder="搜索标题或工单号…" @keyup.enter="queryJira" />
          </label>
        </div>

        <div class="row" style="justify-content: space-between; flex-wrap: wrap">
          <div class="row" style="flex-wrap: wrap">
            <label class="row" style="cursor: pointer">
              <input v-model="jiraFilter.onlyMe" type="checkbox" style="width: auto" />
              <span>仅看指派给我</span>
            </label>
            <span class="muted">| 本地状态筛选：</span>
            <button
              v-for="opt in [
                { key: '', label: '全部' },
                { key: 'active', label: '跟踪中' },
                { key: 'paused', label: '已搁置' },
                { key: 'pending_retest', label: '待复测' },
                { key: 'verified', label: '已验收' },
              ]"
              :key="opt.key"
              :class="{ primary: localStateFilter === opt.key }"
              style="padding: 3px 8px; font-size: 12px"
              @click="localStateFilter = opt.key"
            >
              {{ opt.label }}
            </button>
          </div>
          <button class="primary" :disabled="loading" @click="queryJira">
            {{ loading ? '查询中…' : '查询工单' }}
          </button>
        </div>

        <div v-if="filteredJiraIssues.length === 0" class="muted" style="text-align: center; padding: 24px 0">
          暂无工单结果，请调整筛选条件后点击「查询工单」。
        </div>

        <div
          v-if="filteredJiraIssues.length > 0"
          class="batch-select-bar row"
          style="justify-content: space-between; flex-wrap: wrap; gap: 10px"
        >
          <div class="row" style="gap: 10px; align-items: center; flex-wrap: wrap">
            <label class="row" style="gap: 6px; cursor: pointer; font-size: 13px">
              <input
                type="checkbox"
                style="width: auto"
                :checked="allVisibleSelected"
                @change="toggleSelectAllVisible"
              />
              <span>全选当前列表（{{ filteredJiraIssues.length }}）</span>
            </label>
            <span v-if="selectedIssueKeys.length > 0" class="badge">
              已选 {{ selectedIssueKeys.length }} 个工单
            </span>
          </div>
          <div class="row" style="gap: 8px; flex-wrap: wrap">
            <button
              v-if="selectedIssueKeys.length > 0"
              class="ghost"
              @click="selectedIssueKeys = []"
            >
              清空选择
            </button>
            <button
              class="primary"
              :disabled="selectedIssueKeys.length === 0"
              @click="launchBatchAutoRun"
            >
              {{
                selectedIssueKeys.length > 1
                  ? `批量提交自动执行（${selectedIssueKeys.length} 条独立任务）`
                  : selectedIssueKeys.length === 1
                    ? '提交自动执行（1 个工单）'
                    : '勾选工单后批量提交自动执行'
              }}
            </button>
          </div>
        </div>

        <div
          v-for="issue in filteredJiraIssues"
          :key="issue.key"
          class="item-card stack"
          :class="{ 'item-selected': selectedIssueSet.has(issue.key) }"
        >
          <div class="row" style="justify-content: space-between; flex-wrap: wrap">
            <div class="row" style="flex-wrap: wrap; align-items: center; gap: 8px">
              <input
                type="checkbox"
                style="width: auto; cursor: pointer"
                :checked="selectedIssueSet.has(issue.key)"
                @change="toggleIssueSelected(issue.key)"
              />
              <a
                v-if="issue.web_url"
                :href="issue.web_url"
                target="_blank"
                rel="noopener"
                class="remote-key"
              >
                {{ issue.key }}
              </a>
              <code v-else>{{ issue.key }}</code>
              <strong>{{ issue.title }}</strong>
            </div>
            <div class="row">
              <span class="badge">远端：{{ issue.status || '-' }}</span>
              <span v-if="issue.assignee" class="badge">指派：{{ issue.assignee }}</span>
              <span
                class="badge"
                :style="{ color: localStateMeta[issue.local_state]?.color || 'var(--accent-cyan)' }"
              >
                本地：{{ localStateMeta[issue.local_state]?.label || issue.local_state }}
              </span>
            </div>
          </div>

          <div class="action-bar">
            <div class="row" style="flex: 1; flex-wrap: wrap">
              <select
                v-if="followupDrafts[issue.key]"
                v-model="followupDrafts[issue.key].state"
                style="width: 130px"
              >
                <option value="active">跟踪中 (active)</option>
                <option value="paused">本地搁置 (paused)</option>
                <option value="pending_retest">待复测 (pending_retest)</option>
                <option value="verified">已验收 (verified)</option>
              </select>
              <input
                v-if="followupDrafts[issue.key]"
                v-model="followupDrafts[issue.key].reason"
                placeholder="本地备注 / 搁置原因（仅本地留存，不回写远端）"
                style="flex: 1; min-width: 180px"
              />
              <button @click="saveFollowup(issue)">保存本地状态</button>
            </div>

            <div class="row" style="flex-wrap: wrap">
              <select v-model="linkTaskMap[issue.key]" style="width: 190px">
                <option value="" disabled>选择目标任务…</option>
                <option v-for="t in tasks" :key="t.id" :value="t.id">{{ t.title }}</option>
              </select>
              <button class="primary" :disabled="!tasks.length" @click="linkJiraIssue(issue)">
                关联到任务
              </button>
            </div>
          </div>
        </div>
      </template>
    </section>
  </div>
</template>

<style scoped>
.filter-grid {
  display: grid;
  grid-template-columns: repeat(4, 1fr);
  gap: 10px;
}
.field {
  display: flex;
  flex-direction: column;
  gap: 4px;
}
.field span {
  font-size: 12px;
  color: var(--text-secondary);
}
.item-card {
  border: 1px solid transparent;
  border-bottom: 1px solid var(--hairline);
  border-radius: 8px;
  padding: 14px 16px;
  background: var(--bg-surface);
}
.item-card.item-selected {
  border-color: color-mix(in srgb, var(--accent-primary) 45%, var(--hairline));
  background: color-mix(in srgb, var(--accent-primary) 6%, var(--bg-surface));
}
.batch-select-bar {
  padding: 10px 14px;
  border-radius: 8px;
  background: var(--bg-elevated);
  border: 1px solid var(--hairline);
}
.remote-key {
  font-family: var(--font-mono);
  font-weight: 600;
  color: var(--accent-link);
  text-decoration: none;
}
.remote-key:hover {
  text-decoration: underline;
}
.action-bar {
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 12px;
  flex-wrap: wrap;
  border-top: 1px solid var(--hairline);
  padding-top: 12px;
}
@media (max-width: 960px) {
  .filter-grid {
    grid-template-columns: 1fr;
  }
}
</style>
