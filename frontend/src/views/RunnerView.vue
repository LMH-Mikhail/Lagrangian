<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { api } from '../api/client'
import FloatingToast from '../components/FloatingToast.vue'
import type {
  AgentRunner,
  AutoRun,
  AutoRunDetail,
  LLMProfile,
  Task,
  WorkflowTemplate,
} from '../types/models'

const emit = defineEmits<{
  (e: 'changed'): void
  (e: 'open-task', taskId: string): void
  (e: 'open-settings'): void
}>()

type SubTab = 'runs' | 'templates'

const ALL_STAGES: { key: string; label: string }[] = [
  { key: 'context_gather', label: '上下文装配' },
  { key: 'plan_contract', label: '契约与隔离' },
  { key: 'reproduce', label: '失败复现(TDD)' },
  { key: 'execute', label: 'Agent 执行' },
  { key: 'scope_guard', label: '范围守卫' },
  { key: 'verify_gate', label: '命令门禁' },
  { key: 'independent_review', label: '独立审校' },
  { key: 'deliver', label: '安全交付' },
]

const subTab = ref<SubTab>('runs')
const loading = ref(false)
const error = ref('')
const notice = ref('')

const tasks = ref<Task[]>([])
const templates = ref<WorkflowTemplate[]>([])
const runners = ref<AgentRunner[]>([])
const llmProfiles = ref<LLMProfile[]>([])
const runs = ref<AutoRun[]>([])

const statusFilter = ref('')
const selectedRunId = ref('')
const selectedDetail = ref<AutoRunDetail | null>(null)
const detailLoading = ref(false)
const expandedStage = ref('')

// Explicit enqueue form
const showEnqueueForm = ref(false)
const enqueueBusy = ref(false)
const enq = ref({
  task_id: '',
  template_id: 'feature',
  runner_id: '',
  execution_mode: '',
  workstation_id: '',
  repo_path: '',
  base_branch: '',
  schedule_mode: 'immediate',
  schedule_window: '23:00-07:00',
  scheduled_at: '',
  delivery_policy: '',
  goal: '',
  acceptance_criteria: '',
  reference_anchors: '',
  allowed_paths: '',
  forbidden_paths: '',
  verify_commands: '',
  reproduce_command: '',
})

// Template editor
const editingTemplateId = ref('')
const isCreatingTemplate = ref(false)
const tplBusy = ref(false)
const tplForm = ref({
  id: '',
  name: '',
  description: '',
  workspace_mode: 'worktree',
  stages: ['context_gather', 'plan_contract', 'execute', 'scope_guard', 'verify_gate', 'independent_review', 'deliver'] as string[],
  prompt_template: '',
  allowed_paths: '',
  forbidden_paths: '',
  max_diff_files: 25,
  max_diff_lines: 1200,
  verify_commands: '',
  reproduce_command: '',
  max_fix_rounds: 2,
  timeout_sec: 1800,
  delivery_policy: 'local_branch_only',
  review_llm_profile_id: '',
  enabled: true,
})

const selectedTemplate = computed(() =>
  templates.value.find((t) => t.id === enq.value.template_id) || null,
)

const hasActiveRuns = computed(() =>
  runs.value.some((r) => r.status === 'running' || r.status === 'claimed' || r.status === 'queued'),
)

let pollTimer: number | null = null

onMounted(async () => {
  await loadAll()
  pollTimer = window.setInterval(async () => {
    if (subTab.value === 'runs' && hasActiveRuns.value) {
      await loadRuns(true)
    }
  }, 4000)
})

onUnmounted(() => {
  if (pollTimer !== null) {
    window.clearInterval(pollTimer)
  }
})

watch(
  () => enq.value.task_id,
  async (taskId) => {
    if (!taskId) return
    try {
      const d = await api.getTaskDetail(taskId)
      if (!enq.value.goal.trim()) {
        enq.value.goal = d.task.title
      }
      if (!enq.value.repo_path.trim() && d.repos.length > 0) {
        enq.value.repo_path = d.repos[0].repo_path
        enq.value.base_branch = d.repos[0].branch_name || ''
      }
    } catch {
      // ignore
    }
  },
)

watch(
  () => enq.value.template_id,
  (tplId) => {
    const t = templates.value.find((x) => x.id === tplId)
    if (t) {
      enq.value.delivery_policy = t.delivery_policy
    }
  },
)

async function loadAll() {
  loading.value = true
  error.value = ''
  try {
    const [tRes, tplRes, rRes, llmRes] = await Promise.all([
      api.listTasks({ include_archived: false }),
      api.listWorkflowTemplates(),
      api.listAgentRunners(),
      api.listLLMProfiles(),
    ])
    tasks.value = tRes.tasks || []
    templates.value = tplRes.templates || []
    runners.value = rRes.runners || []
    llmProfiles.value = llmRes.profiles || []
    if (!enq.value.task_id && tasks.value.length > 0) {
      enq.value.task_id = tasks.value[0].id
    }
    if (!enq.value.runner_id && runners.value.length > 0) {
      enq.value.runner_id = runners.value[0].id
    }
    await loadRuns(false)
  } catch (err) {
    error.value = err instanceof Error ? err.message : '加载自主执行数据失败'
  } finally {
    loading.value = false
  }
}

async function loadRuns(silent: boolean) {
  try {
    const res = await api.listAutoRuns({ status: statusFilter.value || undefined, limit: 80 })
    runs.value = res.runs || []
    if (selectedRunId.value) {
      await selectRun(selectedRunId.value, silent)
    } else if (runs.value.length > 0 && !silent) {
      await selectRun(runs.value[0].id, true)
    }
  } catch (err) {
    if (!silent) {
      error.value = err instanceof Error ? err.message : '加载执行队列失败'
    }
  }
}

async function selectRun(id: string, silent = false) {
  selectedRunId.value = id
  if (!silent) detailLoading.value = true
  try {
    selectedDetail.value = await api.getAutoRun(id)
  } catch (err) {
    if (!silent) error.value = err instanceof Error ? err.message : '读取执行详情失败'
  } finally {
    detailLoading.value = false
  }
}

function splitLines(raw: string): string[] {
  return raw
    .split('\n')
    .map((s) => s.trim())
    .filter(Boolean)
}

async function submitEnqueue() {
  if (!enq.value.task_id) {
    error.value = '请先选择关联任务'
    return
  }
  enqueueBusy.value = true
  error.value = ''
  notice.value = ''
  try {
    const payload: Record<string, unknown> = {
      task_id: enq.value.task_id,
      template_id: enq.value.template_id,
      runner_id: enq.value.runner_id,
      execution_mode: enq.value.execution_mode,
      workstation_id: enq.value.workstation_id,
      repo_path: enq.value.repo_path.trim(),
      base_branch: enq.value.base_branch.trim(),
      schedule_mode: enq.value.schedule_mode,
      schedule_window: enq.value.schedule_mode === 'window' ? enq.value.schedule_window.trim() : '',
      scheduled_at: enq.value.schedule_mode === 'scheduled' ? enq.value.scheduled_at.trim() : '',
      delivery_policy: enq.value.delivery_policy,
      goal: enq.value.goal.trim(),
      acceptance_criteria: enq.value.acceptance_criteria.trim(),
      reference_anchors: splitLines(enq.value.reference_anchors),
      allowed_paths: splitLines(enq.value.allowed_paths),
      forbidden_paths: splitLines(enq.value.forbidden_paths),
      verify_commands: splitLines(enq.value.verify_commands),
      reproduce_command: enq.value.reproduce_command.trim(),
    }
    const created = await api.enqueueAutoRun(payload)
      notice.value = `已提交任务：${created.run.id}（调度：${scheduleLabel(created.run.schedule_mode)}）`
      enq.value.acceptance_criteria = ''
      enq.value.reference_anchors = ''
      showEnqueueForm.value = false
    await loadRuns(false)
    await selectRun(created.run.id)
    emit('changed')
  } catch (err) {
    error.value = err instanceof Error ? err.message : '入队失败'
  } finally {
    enqueueBusy.value = false
  }
}

async function startRunNow(id: string) {
  error.value = ''
  notice.value = ''
  try {
    await api.startAutoRun(id, false)
    notice.value = `已触发执行 ${id}`
    await loadRuns(false)
  } catch (err) {
    error.value = err instanceof Error ? err.message : '触发执行失败'
  }
}

async function cancelRun(id: string) {
  error.value = ''
  try {
    await api.cancelAutoRun(id)
    notice.value = `已取消执行 ${id}`
    await loadRuns(false)
  } catch (err) {
    error.value = err instanceof Error ? err.message : '取消失败'
  }
}

async function cleanupWorktree(id: string) {
  error.value = ''
  try {
    await api.cleanupRunWorktree(id)
    notice.value = `已清理 Worktree（${id}）`
    await loadRuns(false)
  } catch (err) {
    error.value = err instanceof Error ? err.message : '清理 Worktree 失败'
  }
}

// --- Template Actions ---

function openEditTemplate(t: WorkflowTemplate) {
  isCreatingTemplate.value = false
  editingTemplateId.value = t.id
  tplForm.value = {
    id: t.id,
    name: t.name,
    description: t.description,
    workspace_mode: t.workspace_mode,
    stages: [...(t.stages || [])],
    prompt_template: t.prompt_template || '',
    allowed_paths: (t.allowed_paths || []).join('\n'),
    forbidden_paths: (t.forbidden_paths || []).join('\n'),
    max_diff_files: t.max_diff_files,
    max_diff_lines: t.max_diff_lines,
    verify_commands: (t.verify_commands || []).join('\n'),
    reproduce_command: t.reproduce_command || '',
    max_fix_rounds: t.max_fix_rounds,
    timeout_sec: t.timeout_sec,
    delivery_policy: t.delivery_policy,
    review_llm_profile_id: t.review_llm_profile_id || '',
    enabled: t.enabled,
  }
}

function openCreateTemplate() {
  isCreatingTemplate.value = true
  editingTemplateId.value = '__new__'
  tplForm.value = {
    id: '',
    name: '',
    description: '',
    workspace_mode: 'worktree',
    stages: ['context_gather', 'plan_contract', 'execute', 'scope_guard', 'verify_gate', 'independent_review', 'deliver'],
    prompt_template: '',
    allowed_paths: '',
    forbidden_paths: '.env*\n**/*.key\n**/*.pem',
    max_diff_files: 25,
    max_diff_lines: 1200,
    verify_commands: '',
    reproduce_command: '',
    max_fix_rounds: 2,
    timeout_sec: 1800,
    delivery_policy: 'local_branch_only',
    review_llm_profile_id: '',
    enabled: true,
  }
}

function toggleStage(stageKey: string) {
  const cur = new Set(tplForm.value.stages)
  if (cur.has(stageKey)) {
    cur.delete(stageKey)
  } else {
    cur.add(stageKey)
  }
  tplForm.value.stages = ALL_STAGES.map((s) => s.key).filter((k) => cur.has(k))
}

async function saveTemplate() {
  tplBusy.value = true
  error.value = ''
  notice.value = ''
  try {
    const payload = {
      id: tplForm.value.id.trim(),
      name: tplForm.value.name.trim(),
      description: tplForm.value.description.trim(),
      workspace_mode: tplForm.value.workspace_mode,
      stages: tplForm.value.stages,
      prompt_template: tplForm.value.prompt_template,
      allowed_paths: splitLines(tplForm.value.allowed_paths),
      forbidden_paths: splitLines(tplForm.value.forbidden_paths),
      max_diff_files: Number(tplForm.value.max_diff_files),
      max_diff_lines: Number(tplForm.value.max_diff_lines),
      verify_commands: splitLines(tplForm.value.verify_commands),
      reproduce_command: tplForm.value.reproduce_command.trim(),
      max_fix_rounds: Number(tplForm.value.max_fix_rounds),
      timeout_sec: Number(tplForm.value.timeout_sec),
      delivery_policy: tplForm.value.delivery_policy,
      review_llm_profile_id: tplForm.value.review_llm_profile_id,
      enabled: tplForm.value.enabled,
    }
    if (isCreatingTemplate.value) {
      await api.createWorkflowTemplate(payload)
      notice.value = `已新建自定义工作流模板「${payload.name}」`
    } else {
      await api.updateWorkflowTemplate(editingTemplateId.value, payload)
      notice.value = `已保存模板「${payload.name}」个性化配置`
    }
    editingTemplateId.value = ''
    isCreatingTemplate.value = false
    const res = await api.listWorkflowTemplates()
    templates.value = res.templates || []
  } catch (err) {
    error.value = err instanceof Error ? err.message : '保存模板失败'
  } finally {
    tplBusy.value = false
  }
}

async function resetTemplate(id: string) {
  error.value = ''
  try {
    const restored = await api.resetWorkflowTemplate(id)
    notice.value = `已将内置模板「${restored.name}」恢复为默认配置`
    const res = await api.listWorkflowTemplates()
    templates.value = res.templates || []
    if (editingTemplateId.value === id) {
      openEditTemplate(restored)
    }
  } catch (err) {
    error.value = err instanceof Error ? err.message : '恢复默认失败'
  }
}

async function deleteTemplate(id: string) {
  error.value = ''
  try {
    await api.deleteWorkflowTemplate(id)
    notice.value = '已删除自定义模板'
    if (editingTemplateId.value === id) editingTemplateId.value = ''
    const res = await api.listWorkflowTemplates()
    templates.value = res.templates || []
  } catch (err) {
    error.value = err instanceof Error ? err.message : '删除模板失败'
  }
}

// --- Display Helpers ---

function statusLabel(st: string): string {
  const m: Record<string, string> = {
    queued: '排队中',
    claimed: '已认领',
    running: '执行中',
    succeeded: '已通过',
    needs_review: '待人工复核',
    failed: '已熔断',
    canceled: '已取消',
    pending: '等待',
    passed: '通过',
    skipped: '跳过',
  }
  return m[st] || st
}

function statusClass(st: string): string {
  if (st === 'succeeded' || st === 'passed') return 'st-ok'
  if (st === 'failed') return 'st-err'
  if (st === 'needs_review') return 'st-warn'
  if (st === 'running' || st === 'claimed') return 'st-run'
  return 'st-muted'
}

function stageLabel(key: string): string {
  return ALL_STAGES.find((s) => s.key === key)?.label || key
}

function scheduleLabel(mode: string): string {
  if (mode === 'window') return '时间窗口'
  if (mode === 'scheduled') return '定时触发'
  return '全天候立即执行'
}

function policyLabel(p: string): string {
  if (p === 'auto_push_branch') return '门禁通过后推送隔离分支'
  if (p === 'auto_create_draft_mr') return '推送并准备 Draft MR'
  return '仅提交本地隔离分支（保守默认）'
}

function fmtTime(raw?: string): string {
  if (!raw) return '-'
  const d = new Date(raw)
  if (Number.isNaN(d.getTime())) return raw
  return d.toLocaleString('zh-CN', { hour12: false })
}
</script>

<template>
  <div class="stack" style="gap: 20px">
    <div class="view-header">
      <div class="row" style="gap: 20px">
        <h2 style="margin: 0">自动执行</h2>
        <div class="seg-tabs">
          <button class="seg-tab" :class="{ active: subTab === 'runs' }" @click="subTab = 'runs'">
            执行记录（{{ runs.length }}）
          </button>
          <button class="seg-tab" :class="{ active: subTab === 'templates' }" @click="subTab = 'templates'">
            执行模板（{{ templates.length }}）
          </button>
        </div>
      </div>
      <div class="row" style="gap: 10px">
        <button
          v-if="subTab === 'runs'"
          class="primary"
          @click="showEnqueueForm = true"
        >
          + 提交任务
        </button>
        <button class="ghost" @click="emit('open-settings')">
          配置 AI 执行器（{{ runners.length }}）
        </button>
        <button class="ghost" @click="loadAll" :disabled="loading">刷新</button>
      </div>
    </div>

    <FloatingToast
      :error="error"
      :notice="notice"
      @clear-error="error = ''"
      @clear-notice="notice = ''"
    />

    <!-- ==================== TAB 1: EXPLICIT QUEUE & LIVE RUNS ==================== -->
    <template v-if="subTab === 'runs'">
      <!-- Modal: Submit Autonomous Task -->
      <div v-if="showEnqueueForm" class="lg-modal-backdrop" @click.self="showEnqueueForm = false">
        <div class="lg-modal-card">
          <div class="lg-modal-head">
            <h3>提交自动执行任务</h3>
            <button class="ghost" @click="showEnqueueForm = false">关闭</button>
          </div>
          <div class="lg-modal-body">
            <div class="form-grid">
              <label class="field">
                <span>关联任务</span>
                <select v-model="enq.task_id">
                  <option value="">选择任务</option>
                  <option v-for="t in tasks" :key="t.id" :value="t.id">
                    {{ t.title }}
                  </option>
                </select>
              </label>

              <label class="field">
                <span>执行模板</span>
                <select v-model="enq.template_id">
                  <option v-for="t in templates" :key="t.id" :value="t.id">
                    {{ t.name }}
                  </option>
                </select>
              </label>

              <label class="field">
                <span>AI 执行器</span>
                <select v-model="enq.runner_id">
                  <option value="">默认 / 仅校验</option>
                  <option v-for="r in runners" :key="r.id" :value="r.id">
                    {{ r.name }}（{{ r.execution_mode === 'remote_worker' ? r.workstation_id : '本机' }}）
                  </option>
                </select>
              </label>

              <label class="field">
                <span>执行时机</span>
                <select v-model="enq.schedule_mode">
                  <option value="immediate">立即执行</option>
                  <option value="window">指定空闲时段</option>
                  <option value="scheduled">定时触发</option>
                </select>
              </label>

              <label v-if="enq.schedule_mode === 'window'" class="field">
                <span>时间窗口</span>
                <input v-model="enq.schedule_window" placeholder="23:00-07:00" />
              </label>

              <label v-if="enq.schedule_mode === 'scheduled'" class="field">
                <span>触发时间</span>
                <input v-model="enq.scheduled_at" placeholder="2026-12-01T23:00:00+08:00" />
              </label>

              <label class="field span-2">
                <span>本次执行目标</span>
                <input v-model="enq.goal" placeholder="用一句话说明这次想让 AI 完成什么" />
              </label>

              <label class="field span-2">
                <span>验收标准</span>
                <textarea
                  v-model="enq.acceptance_criteria"
                  rows="2"
                  placeholder="明确怎么算完成（用于自动核验）"
                />
              </label>
            </div>

            <details class="lg-disclosure">
              <summary>高级约束与代码范围（可选）</summary>
              <div class="lg-disclosure-body form-grid">
                <label class="field">
                  <span>完成后交付方式</span>
                  <select v-model="enq.delivery_policy">
                    <option value="local_branch_only">仅保留本地隔离分支（最安全）</option>
                    <option value="auto_push_branch">验证通过后推送分支</option>
                    <option value="auto_create_draft_mr">推送并创建草稿合并请求</option>
                  </select>
                </label>
                <label class="field">
                  <span>基线分支</span>
                  <input v-model="enq.base_branch" placeholder="默认当前分支" />
                </label>
                <label class="field span-2">
                  <span>仓库路径（留空自动读取任务已绑定的仓库）</span>
                  <input v-model="enq.repo_path" placeholder="留空自动读取任务绑定仓库" />
                </label>
                <label class="field">
                  <span>参考资料（每行一条提交或文档路径）</span>
                  <textarea v-model="enq.reference_anchors" rows="2" placeholder="可选" />
                </label>
                <label class="field">
                  <span>验证命令（每行一条，留空沿用模板默认）</span>
                  <textarea v-model="enq.verify_commands" rows="2" placeholder="例如：go test ./..." />
                </label>
                <label class="field">
                  <span>允许修改的路径范围</span>
                  <textarea v-model="enq.allowed_paths" rows="2" placeholder="每行一条规则，可选" />
                </label>
                <label class="field">
                  <span>缺陷复现命令（仅修 Bug 时填写）</span>
                  <input v-model="enq.reproduce_command" placeholder="可选" />
                </label>
              </div>
            </details>

            <div class="muted" style="font-size: 12px" v-if="selectedTemplate">
              执行步骤：{{ selectedTemplate.stages.map(stageLabel).join(' → ') }}
            </div>
          </div>
          <div class="lg-modal-foot">
            <button class="ghost" @click="showEnqueueForm = false">取消</button>
            <button class="primary" :disabled="enqueueBusy" @click="submitEnqueue">
              {{ enqueueBusy ? '提交中…' : '加入执行队列' }}
            </button>
          </div>
        </div>
      </div>

      <!-- Queue + Detail Split -->
      <div class="split-grid">
        <!-- Left: Runs List -->
        <div class="card stack">
          <div class="row" style="justify-content: space-between">
            <strong>执行记录队列</strong>
            <select v-model="statusFilter" @change="loadRuns(false)" style="width: 130px">
              <option value="">全部状态</option>
              <option value="queued">排队中</option>
              <option value="running">执行中</option>
              <option value="succeeded">已通过</option>
              <option value="needs_review">待人工复核</option>
              <option value="failed">已熔断</option>
              <option value="canceled">已取消</option>
            </select>
          </div>

          <div
            v-if="runs.length === 0"
            class="muted"
            style="padding: 24px 8px; text-align: center; font-size: 13px; text-wrap: balance"
          >
            暂无执行记录，点击「+ 提交任务」发起
          </div>

          <div
            v-for="r in runs"
            :key="r.id"
            class="run-item"
            :class="{ active: r.id === selectedRunId }"
            @click="selectRun(r.id)"
          >
            <div class="row" style="justify-content: space-between; gap: 6px">
              <strong style="font-size: 13px">{{ r.task_title || r.task_id }}</strong>
              <span class="pill" :class="statusClass(r.status)">{{ statusLabel(r.status) }}</span>
            </div>
            <div class="row muted" style="font-size: 11px; gap: 8px; flex-wrap: wrap; margin-top: 4px">
              <span><code>{{ r.template_id }}</code></span>
              <span>{{ r.execution_mode === 'remote_worker' ? '远端:' + r.workstation_id : '本机直跑' }}</span>
              <span>{{ scheduleLabel(r.schedule_mode) }}</span>
              <span>{{ fmtTime(r.created_at) }}</span>
            </div>
          </div>
        </div>

        <!-- Right: Selected Run Detail -->
        <div class="card stack">
          <div v-if="!selectedDetail" class="muted" style="padding: 24px 0; text-align: center">
            请选择左侧一条执行记录查看阶段流水线与产物。
          </div>

          <template v-else>
            <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
              <div>
                <div class="row" style="gap: 8px; align-items: center">
                  <strong style="font-size: 15px">{{ selectedDetail.run.task_title || selectedDetail.run.task_id }}</strong>
                  <span class="pill" :class="statusClass(selectedDetail.run.status)">
                    {{ statusLabel(selectedDetail.run.status) }}
                  </span>
                  <span class="badge">{{ selectedDetail.run.template_id }}</span>
                </div>
                <div class="muted" style="font-size: 12px; margin-top: 3px">
                  RunID: <code>{{ selectedDetail.run.id }}</code> ·
                  策略：{{ policyLabel(selectedDetail.run.delivery_policy) }} ·
                  调度：{{ scheduleLabel(selectedDetail.run.schedule_mode) }}
                  <span v-if="selectedDetail.run.schedule_window">（{{ selectedDetail.run.schedule_window }}）</span>
                </div>
              </div>
              <div class="row" style="gap: 6px">
                <button
                  v-if="selectedDetail.run.status === 'queued' && selectedDetail.run.execution_mode === 'local_runner'"
                  class="primary"
                  @click="startRunNow(selectedDetail.run.id)"
                >
                  立即执行
                </button>
                <button
                  v-if="['queued', 'claimed', 'running'].includes(selectedDetail.run.status)"
                  class="danger"
                  @click="cancelRun(selectedDetail.run.id)"
                >
                  取消执行
                </button>
                <button
                  v-if="selectedDetail.run.worktree_path && !selectedDetail.run.worktree_cleaned && !['running', 'claimed'].includes(selectedDetail.run.status)"
                  class="ghost"
                  @click="cleanupWorktree(selectedDetail.run.id)"
                >
                  清理 Worktree
                </button>
                <button class="ghost" @click="emit('open-task', selectedDetail.run.task_id)">
                  查看任务
                </button>
              </div>
            </div>

            <div v-if="selectedDetail.run.error_msg" class="error-banner">
              熔断/异常原因：{{ selectedDetail.run.error_msg }}
            </div>

            <!-- Metadata Grid -->
            <div class="meta-grid">
              <div>
                <span class="muted">隔离分支：</span>
                <code>{{ selectedDetail.run.work_branch || '-' }}</code>
              </div>
              <div>
                <span class="muted">提交 SHA：</span>
                <code>{{ selectedDetail.run.commit_sha ? selectedDetail.run.commit_sha.slice(0, 12) : '-' }}</code>
              </div>
              <div>
                <span class="muted">Diff 统计：</span>
                <span>{{ selectedDetail.run.diff_summary || '无代码变动' }}</span>
              </div>
              <div>
                <span class="muted">Worktree 现场：</span>
                <code>{{ selectedDetail.run.worktree_path || '只读/未创建' }}</code>
                <span v-if="selectedDetail.run.worktree_cleaned" class="badge" style="margin-left: 4px">已清理</span>
              </div>
            </div>

            <!-- Stage Pipeline -->
            <div class="stack" style="gap: 6px">
              <strong style="font-size: 13px">阶段流水线（点击展开日志）</strong>
              <div
                v-for="st in selectedDetail.stages"
                :key="st.stage"
                class="stage-card"
                @click="expandedStage = expandedStage === st.stage ? '' : st.stage"
              >
                <div class="row" style="justify-content: space-between; gap: 8px">
                  <div class="row" style="gap: 8px">
                    <span class="badge">#{{ st.seq }}</span>
                    <strong>{{ stageLabel(st.stage) }}</strong>
                    <span class="muted" style="font-size: 12px">{{ st.summary }}</span>
                  </div>
                  <span class="pill" :class="statusClass(st.status)">{{ statusLabel(st.status) }}</span>
                </div>
                <pre v-if="expandedStage === st.stage && st.output_log" class="stage-log">{{ st.output_log }}</pre>
              </div>
            </div>

            <!-- Independent Review -->
            <div v-if="selectedDetail.run.review_md" class="stack" style="gap: 4px">
              <strong style="font-size: 13px">
                独立审校结论
                <span class="pill" :class="selectedDetail.run.review_passed ? 'st-ok' : 'st-warn'" style="margin-left: 6px">
                  {{ selectedDetail.run.review_passed ? '审校通过' : '建议人工复核' }}
                </span>
              </strong>
              <pre class="md-box">{{ selectedDetail.run.review_md }}</pre>
            </div>

            <!-- Output Markdown -->
            <div v-if="selectedDetail.run.output_md" class="stack" style="gap: 4px">
              <strong style="font-size: 13px">Agent 产出报告 / 日志</strong>
              <pre class="md-box">{{ selectedDetail.run.output_md }}</pre>
            </div>
          </template>
        </div>
      </div>
    </template>

    <!-- ==================== TAB 2: 6 BUILT-IN CUSTOMIZABLE + CUSTOM TEMPLATES ==================== -->
    <template v-else-if="subTab === 'templates'">
      <div class="card row" style="justify-content: space-between">
        <div>
          <strong>工作流模板管理（6 套标准内置模板均支持用户个性化定制与一键恢复默认）</strong>
          <div class="muted" style="font-size: 12px">
            可按场景独立调整工作区模式、阶段组合、路径白名单/黑名单、改动上限、验证门禁命令、最大修复轮次与交付策略。
          </div>
        </div>
        <button class="primary" @click="openCreateTemplate">新建自定义模板</button>
      </div>

      <div class="tpl-grid">
        <div v-for="t in templates" :key="t.id" class="card stack" style="gap: 8px">
          <div class="row" style="justify-content: space-between; align-items: flex-start">
            <div>
              <strong>{{ t.name }}</strong>
              <div class="row" style="gap: 6px; margin-top: 4px">
                <span class="badge">{{ t.id }}</span>
                <span class="badge">{{ t.builtin ? '内置可定制' : '自定义' }}</span>
                <span class="badge">{{ t.workspace_mode === 'readonly' ? '只读零改动' : 'Worktree 隔离' }}</span>
              </div>
            </div>
            <div class="row" style="gap: 6px">
              <button class="ghost" @click="openEditTemplate(t)">自定义编辑</button>
              <button v-if="t.builtin" class="ghost" @click="resetTemplate(t.id)">恢复默认</button>
              <button v-else class="ghost danger" @click="deleteTemplate(t.id)">删除</button>
            </div>
          </div>
          <div class="muted" style="font-size: 12px">{{ t.description }}</div>
          <div class="muted" style="font-size: 11px">
            阶段：{{ (t.stages || []).map(stageLabel).join(' → ') }}
          </div>
          <div class="row muted" style="font-size: 11px; gap: 10px; flex-wrap: wrap">
            <span>改动上限：{{ t.max_diff_files }} 文件 / {{ t.max_diff_lines }} 行</span>
            <span>自动修复：{{ t.max_fix_rounds }} 轮</span>
            <span>交付：{{ policyLabel(t.delivery_policy) }}</span>
          </div>
        </div>
      </div>

      <!-- Template Editor Drawer/Card -->
      <div v-if="editingTemplateId" class="card stack" style="border-color: var(--accent-cyan)">
        <div class="row" style="justify-content: space-between">
          <strong>{{ isCreatingTemplate ? '新建自定义工作流模板' : '编辑模板：' + tplForm.id }}</strong>
          <button class="ghost" @click="editingTemplateId = ''">关闭</button>
        </div>

        <div class="form-grid">
          <label v-if="isCreatingTemplate" class="field">
            <span>模板标识 ID（留空自动生成）</span>
            <input v-model="tplForm.id" placeholder="例如 refactor_safe" />
          </label>
          <label class="field">
            <span>模板名称 *</span>
            <input v-model="tplForm.name" />
          </label>
          <label class="field">
            <span>工作区模式</span>
            <select v-model="tplForm.workspace_mode">
              <option value="worktree">worktree（独立隔离分支工作树）</option>
              <option value="readonly">readonly（只读模式，强校验仓库零改动）</option>
            </select>
          </label>
          <label class="field">
            <span>默认交付策略</span>
            <select v-model="tplForm.delivery_policy">
              <option value="local_branch_only">仅本地隔离分支（默认）</option>
              <option value="auto_push_branch">门禁通过后推送隔离分支</option>
              <option value="auto_create_draft_mr">推送隔离分支并准备 Draft MR</option>
            </select>
          </label>
          <label class="field">
            <span>最大改动文件数（0=不限）</span>
            <input v-model.number="tplForm.max_diff_files" type="number" min="0" />
          </label>
          <label class="field">
            <span>最大改动行数（0=不限）</span>
            <input v-model.number="tplForm.max_diff_lines" type="number" min="0" />
          </label>
          <label class="field">
            <span>验证失败最大自动修复轮次</span>
            <input v-model.number="tplForm.max_fix_rounds" type="number" min="0" max="5" />
          </label>
          <label class="field">
            <span>单次超时（秒）</span>
            <input v-model.number="tplForm.timeout_sec" type="number" min="30" />
          </label>
          <label class="field">
            <span>独立审校 LLM（留空走默认路由）</span>
            <select v-model="tplForm.review_llm_profile_id">
              <option value="">默认 LLM 路由</option>
              <option v-for="p in llmProfiles" :key="p.id" :value="p.id">{{ p.name }} ({{ p.model }})</option>
            </select>
          </label>

          <label class="field span-2">
            <span>模板说明</span>
            <input v-model="tplForm.description" />
          </label>

          <div class="field span-2">
            <span>启用流水线阶段</span>
            <div class="row" style="gap: 8px; flex-wrap: wrap; margin-top: 4px">
              <button
                v-for="s in ALL_STAGES"
                :key="s.key"
                type="button"
                :class="{ primary: tplForm.stages.includes(s.key) }"
                @click="toggleStage(s.key)"
              >
                {{ s.label }}
              </button>
            </div>
          </div>

          <label class="field">
            <span>允许路径白名单（每行一条 Glob，留空不限）</span>
            <textarea v-model="tplForm.allowed_paths" rows="3" placeholder="*_test.go&#10;tests/**" />
          </label>
          <label class="field">
            <span>禁止触碰黑名单（每行一条 Glob）</span>
            <textarea v-model="tplForm.forbidden_paths" rows="3" placeholder=".env*&#10;**/*.key" />
          </label>
          <label class="field">
            <span>验证门禁命令（每行一条，依次执行）</span>
            <textarea v-model="tplForm.verify_commands" rows="3" placeholder="go test ./..." />
          </label>
          <label class="field">
            <span>默认复现命令（Bugfix 模板 TDD 先失败检查）</span>
            <input v-model="tplForm.reproduce_command" placeholder="go test ./pkg/... -run TestBug" />
          </label>
          <label class="field span-2">
            <span>Prompt 约束模板</span>
            <textarea v-model="tplForm.prompt_template" rows="4" />
          </label>
        </div>

        <div class="row" style="justify-content: flex-end; gap: 8px">
          <button class="ghost" @click="editingTemplateId = ''">取消</button>
          <button class="primary" :disabled="tplBusy" @click="saveTemplate">
            {{ tplBusy ? '保存中…' : '保存模板配置' }}
          </button>
        </div>
      </div>
    </template>
  </div>
</template>

<style scoped>
.view-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 14px;
  padding-bottom: 16px;
  border-bottom: 1px solid var(--hairline);
}
.seg-tabs {
  display: inline-flex;
  align-items: center;
  gap: 16px;
}
.seg-tab {
  background: transparent;
  padding: 4px 0;
  border-radius: 0;
  color: var(--text-secondary);
  font-size: 14px;
  border-bottom: 2px solid transparent;
}
.seg-tab:hover {
  background: transparent;
  color: var(--text-primary);
}
.seg-tab.active {
  color: var(--text-primary);
  border-bottom-color: var(--text-primary);
}
.form-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 14px 18px;
}
.field {
  display: flex;
  flex-direction: column;
  gap: 6px;
  font-size: 13px;
}
.field > span {
  color: var(--text-secondary);
}
.span-2 {
  grid-column: span 2;
}
.split-grid {
  display: grid;
  grid-template-columns: 350px minmax(0, 1fr);
  gap: 24px;
  align-items: start;
}
.tpl-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 16px;
}
.run-item {
  border: none;
  border-bottom: 1px solid var(--hairline);
  border-radius: 8px;
  padding: 12px 12px;
  cursor: pointer;
  background: transparent;
  transition: background 0.14s ease;
}
.run-item:hover {
  background: var(--bg-subtle);
}
.run-item.active {
  background: var(--bg-active);
}
.meta-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 10px 18px;
  font-size: 13px;
  padding: 14px 16px;
  border-radius: 8px;
  background: var(--bg-surface);
}
.stage-card {
  border-radius: 8px;
  padding: 10px 14px;
  cursor: pointer;
  background: var(--bg-surface);
  transition: background 0.14s ease;
}
.stage-card:hover {
  background: var(--bg-elevated);
}
.stage-log,
.md-box {
  margin: 10px 0 0;
  padding: 14px;
  border-radius: 8px;
  background: var(--bg-code);
  color: var(--text-code);
  border: 1px solid var(--hairline);
  font-size: 13px;
  white-space: pre-wrap;
  word-break: break-word;
  max-height: 300px;
  overflow: auto;
}
.pill {
  padding: 2px 9px;
  border-radius: 999px;
  font-size: 12px;
  font-weight: 500;
}
.st-ok {
  background: var(--ok-bg);
  color: var(--accent-emerald);
}
.st-err {
  background: var(--error-bg);
  color: var(--accent-rose);
}
.st-warn {
  background: var(--warn-bg);
  color: var(--warn-text);
}
.st-run {
  background: var(--bg-active-strong);
  color: var(--accent-primary);
}
.st-muted {
  background: var(--bg-subtle);
  color: var(--text-secondary);
}
@media (max-width: 960px) {
  .form-grid,
  .split-grid,
  .tpl-grid,
  .meta-grid {
    grid-template-columns: 1fr;
  }
  .span-2 {
    grid-column: span 1;
  }
}
</style>
