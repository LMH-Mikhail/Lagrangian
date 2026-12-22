<script setup lang="ts">
/**
 * 外部工单跟踪视图（IntegrationsView）：查询已接入工单系统（如 Jira）的远端工单、维护本地跟进状态并支持批量送入自动执行。
 *
 * 设计与契约：
 * - `initialConnectionId` / `initialIssueKey`：支持从星轨节点或 URL 参数直达指定连接并自动触发该工单号检索（自动取消“仅指派给我”限制）；
 * - 本地跟进状态（`active / paused / pending_retest / verified`）与备注仅落本地 SQLite，绝不反向修改远端工单；
 * - `launch-batch-runner`：将勾选工单打包为 `RunIssueRef[]` 交由 `App.vue` 中转至 `RunnerView` 批量拆分入队。
 */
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

// 工单查询筛选态与每条工单对应的本地跟进草稿/目标任务选择映射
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

/** 将已勾选的工单组装为标准 `RunIssueRef[]` 并通过父级中转到自动执行视图批量入队。 */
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

// 监听跨视图路由焦点变化：若携带具体工单号则放开“仅指派给我”过滤并立即拉取，避免漏检他人名下工单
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

/** 查询远端工单列表，同时清理已不在结果集中的勾选状态，并为每条工单初始化本地跟进草稿与默认关联任务。 */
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

/** 保存单条工单的本地跟进状态与搁置/复测备注（仅本地留存，不回写远端系统）。 */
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
  <div class="issues-shell">
    <FloatingToast
      :error="errMsg"
      :notice="noticeMsg"
      @clear-error="errMsg = ''"
      @clear-notice="noticeMsg = ''"
    />

    <section v-if="jiraConns.length === 0" class="card stack issues-empty-card">
      <p class="muted" style="margin: 0">尚未连接外部工单系统。</p>
      <button class="primary" @click="emit('open-settings')">前往「接入与设置 → 工单系统」添加连接</button>
    </section>

    <template v-else>
      <!-- Fixed Compact Filter + State Tabs Header -->
      <div class="card stack issues-header-card">
        <div class="filter-bar-row">
          <select v-model="selectedJiraId" style="width: 220px; flex-shrink: 0" title="工单系统">
            <option v-for="c in jiraConns" :key="c.id" :value="c.id">
              {{ c.name }} ({{ c.base_url }})
            </option>
          </select>
          <input
            v-model="jiraFilter.project"
            style="width: 150px; flex-shrink: 0"
            :placeholder="activeJiraConn?.options?.default_project || '项目 Key（可选）'"
            @keyup.enter="queryJira"
          />
          <input
            v-model="jiraFilter.statuses"
            style="width: 200px; flex-shrink: 0"
            :placeholder="activeJiraConn?.options?.inspection_statuses || '状态筛选（逗号分隔）'"
            @keyup.enter="queryJira"
          />
          <input
            v-model="jiraFilter.q"
            style="flex: 1; min-width: 160px"
            placeholder="搜索标题或工单号…"
            @keyup.enter="queryJira"
          />
          <label class="row muted" style="cursor: pointer; font-size: 12.5px; gap: 5px; flex-shrink: 0">
            <input v-model="jiraFilter.onlyMe" type="checkbox" style="width: auto" />
            <span>仅指派给我</span>
          </label>
          <button class="primary" :disabled="loading" @click="queryJira">
            {{ loading ? '查询中…' : '查询工单' }}
          </button>
          <button class="ghost" @click="emit('open-settings')">管理</button>
        </div>

        <div class="issues-subbar">
          <div class="issues-tabs" role="tablist">
            <button
              v-for="opt in [
                { key: '', label: '全部' },
                { key: 'active', label: '跟踪中' },
                { key: 'paused', label: '已搁置' },
                { key: 'pending_retest', label: '待复测' },
                { key: 'verified', label: '已验收' },
              ]"
              :key="opt.key"
              type="button"
              role="tab"
              class="detail-tab-btn"
              :class="{ active: localStateFilter === opt.key }"
              @click="localStateFilter = opt.key"
            >
              <span>{{ opt.label }}</span>
              <span v-if="localStateFilter === opt.key" class="detail-tab-badge">{{ filteredJiraIssues.length }}</span>
            </button>
          </div>

          <div v-if="filteredJiraIssues.length > 0" class="row" style="gap: 8px; flex-wrap: wrap; align-items: center; padding-bottom: 4px">
            <label class="row muted" style="gap: 5px; cursor: pointer; font-size: 12px">
              <input
                type="checkbox"
                style="width: auto"
                :checked="allVisibleSelected"
                @change="toggleSelectAllVisible"
              />
              <span>全选 ({{ filteredJiraIssues.length }})</span>
            </label>
            <button
              v-if="selectedIssueKeys.length > 0"
              class="ghost"
              style="padding: 3px 8px; font-size: 12px"
              @click="selectedIssueKeys = []"
            >
              清空 ({{ selectedIssueKeys.length }})
            </button>
            <button
              :class="selectedIssueKeys.length > 0 ? 'primary' : 'ghost'"
              style="padding: 4px 10px; font-size: 12px"
              :disabled="selectedIssueKeys.length === 0"
              @click="launchBatchAutoRun"
            >
              {{
                selectedIssueKeys.length > 0
                  ? `提交自动执行（${selectedIssueKeys.length} 个工单）`
                  : '勾选后批量自动执行'
              }}
            </button>
          </div>
        </div>
      </div>

      <!-- Full-Height Independently Scrollable Issues List -->
      <section class="card issues-list-card">
        <div class="issues-scroll stack" style="gap: 10px">
          <div v-if="filteredJiraIssues.length === 0" class="muted" style="text-align: center; padding: 48px 12px; font-size: 13.5px">
            暂无工单结果，请调整筛选条件后点击「查询工单」。
          </div>

          <div
            v-for="issue in filteredJiraIssues"
            :key="issue.key"
            class="item-card stack"
            :class="{ 'item-selected': selectedIssueSet.has(issue.key) }"
          >
            <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
              <div class="row" style="flex-wrap: wrap; align-items: center; gap: 8px; min-width: 0; flex: 1">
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
                <strong style="font-size: 14px">{{ issue.title }}</strong>
              </div>
              <div class="row" style="gap: 6px; flex-shrink: 0">
                <span class="badge">远端：{{ issue.status || '-' }}</span>
                <span v-if="issue.assignee" class="badge">指派：{{ issue.assignee }}</span>
                <span
                  class="badge"
                  :style="{ color: localStateMeta[issue.local_state]?.color || 'var(--accent-cyan)' }"
                >
                  {{ localStateMeta[issue.local_state]?.label || issue.local_state }}
                </span>
              </div>
            </div>

            <div class="action-bar">
              <div class="row" style="flex: 1; flex-wrap: wrap; gap: 6px">
                <select
                  v-if="followupDrafts[issue.key]"
                  v-model="followupDrafts[issue.key].state"
                  style="width: 130px; font-size: 12px"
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
                  style="flex: 1; min-width: 180px; font-size: 12.5px"
                />
                <button class="ghost" style="font-size: 12px" @click="saveFollowup(issue)">保存状态</button>
              </div>

              <div class="row" style="flex-wrap: wrap; gap: 6px">
                <select v-model="linkTaskMap[issue.key]" style="width: 200px; font-size: 12px">
                  <option value="" disabled>选择目标任务…</option>
                  <option v-for="t in tasks" :key="t.id" :value="t.id">{{ t.title }}</option>
                </select>
                <button style="font-size: 12px" :disabled="!tasks.length" @click="linkJiraIssue(issue)">
                  关联到任务
                </button>
              </div>
            </div>
          </div>
        </div>
      </section>
    </template>
  </div>
</template>

<style scoped>
.issues-shell {
  display: flex;
  flex-direction: column;
  gap: 14px;
  height: calc(100vh - 98px);
}
.issues-empty-card {
  flex: 1;
  align-items: center;
  justify-content: center;
  border: 1px solid var(--hairline);
}
.issues-header-card {
  flex-shrink: 0;
  gap: 10px;
  padding: 14px 18px 0;
  border: 1px solid var(--hairline);
}
.filter-bar-row {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}
.issues-subbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
  border-top: 1px solid var(--hairline);
  padding-top: 4px;
}
.issues-tabs {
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
  background: color-mix(in srgb, var(--accent-primary) 14%, transparent);
  color: var(--accent-primary);
  font-variant-numeric: tabular-nums;
}
.issues-list-card {
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
  overflow: hidden;
  border: 1px solid var(--hairline);
}
.issues-scroll {
  flex: 1;
  min-height: 0;
  overflow-y: auto;
  overflow-x: hidden;
  padding-right: 4px;
}
.item-card {
  border: 1px solid var(--hairline);
  border-radius: 10px;
  padding: 12px 14px;
  background: var(--bg-surface);
  gap: 10px;
}
.item-card.item-selected {
  border-color: color-mix(in srgb, var(--accent-primary) 50%, var(--hairline));
  background: color-mix(in srgb, var(--accent-primary) 7%, var(--bg-surface));
}
.remote-key {
  font-family: var(--font-mono);
  font-weight: 600;
  color: var(--accent-link);
  text-decoration: none;
  white-space: nowrap;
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
  padding-top: 10px;
}
@media (max-width: 960px) {
  .issues-shell {
    height: auto;
  }
  .issues-list-card,
  .issues-scroll {
    overflow: visible;
  }
}
</style>
