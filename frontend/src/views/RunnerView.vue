<script setup lang="ts">
import DOMPurify from 'dompurify'
import { marked } from 'marked'
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import { api, runFileAccessURL } from '../api/client'
import FloatingToast from '../components/FloatingToast.vue'
import RunnerMetricsStrip from '../components/RunnerMetricsStrip.vue'
import RunnerResumeModal from '../components/RunnerResumeModal.vue'
import SchedulePicker from '../components/SchedulePicker.vue'
import WorkflowFlowEditor, {
  PRESET_STAGES,
  type WorkflowFlowDraft,
} from '../components/WorkflowFlowEditor.vue'
import WorkflowTemplateModal from '../components/WorkflowTemplateModal.vue'
import { askConfirm } from '../utils/confirm'
import type {
  AgentRunner,
  Attachment,
  AutoRun,
  AutoRunDecision,
  AutoRunDetail,
  AutoRunEvent,
  AutoRunSchedule,
  EnvLockRecord,
  ExternalRun,
  IntegrationConnection,
  IssueDetail,
  KnowledgeBase,
  KnowledgeSearchHit,
  LLMProfile,
  OrchestratorConnectionTargets,
  RenderedWorkflowSpec,
  RepoBinding,
  RunIssueRef,
  RunKnowledgeRef,
  RunPreflightResult,
  RunRepoTarget,
  RunnerCheckItem,
  RunnerMetricsSummary,
  RunnerTemplateMetrics,
  Task,
  TemplateLaunchContext,
  WorkflowEdge,
  WorkflowStep,
  WorkflowTemplate,
  WorkflowValidationIssue,
  WorkspaceRepo,
} from '../types/models'

const props = defineProps<{
  initialBatchIssues?: RunIssueRef[]
  initialTemplateLaunch?: TemplateLaunchContext | null
}>()

const emit = defineEmits<{
  (e: 'changed'): void
  (e: 'open-task', taskId: string): void
  (e: 'open-settings'): void
  (e: 'consumed-batch-issues'): void
  (e: 'consumed-template-launch'): void
}>()

type SubTab = 'runs' | 'templates' | 'schedules'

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
const workspaceRepos = ref<WorkspaceRepo[]>([])
const issueTrackerConns = ref<IntegrationConnection[]>([])
const knowledgeBases = ref<KnowledgeBase[]>([])
const runs = ref<AutoRun[]>([])
const schedules = ref<AutoRunSchedule[]>([])
const externalRuns = ref<ExternalRun[]>([])
const orchestratorConns = ref<IntegrationConnection[]>([])
const sourceFilter = ref<'all' | 'local' | 'external'>('all')
const selectedExternalRunId = ref('')
const syncingExternal = ref(false)
const linkingExternalId = ref('')

// Phase 1: Failure Checkpoint Resume modal state
const showResumeModal = ref(false)
const resumeBusy = ref(false)

// Runner reliability & template metrics state
const runnerMetrics = ref<RunnerMetricsSummary | null>(null)
const metricsWindowDays = ref<number>(0)
const metricsLoading = ref(false)
const templateMetricsMap = computed<Record<string, RunnerTemplateMetrics>>(() => {
  const m: Record<string, RunnerTemplateMetrics> = {}
  for (const item of runnerMetrics.value?.templates || []) {
    m[item.template_id] = item
  }
  return m
})

// Phase 2: Mid-run Live Steer state
const steerInput = ref('')
const steerBusy = ref(false)
const showEventTimeline = ref(true)

// Phase 3: Recurring Cron Schedules modal state
const showScheduleModal = ref(false)
const scheduleBusy = ref(false)
const triggeringScheduleId = ref('')
const editingScheduleId = ref('')
const scheduleForm = ref({
  name: '',
  cron_expr: '0 2 * * *',
  task_id: '',
  template_id: 'design',
  runner_id: '',
  delivery_policy: 'local_branch_only',
  overlap_policy: 'skip_if_running',
  goal: '',
  description: '',
  target_env: '',
  enabled: true,
})
const openDecisions = ref<AutoRunDecision[]>([])
const envLocks = ref<EnvLockRecord[]>([])
const releasingEnvLockKey = ref('')
const decisionDrafts = ref<Record<string, string>>({})
const decisionBusyId = ref('')
const flushingDecisions = ref(false)

// Task-scoped context helpers inside Submit / Edit modal
const selectedTaskRepos = ref<RepoBinding[]>([])
const selectedTaskAttachments = ref<Attachment[]>([])
const enqIssueRefs = ref<RunIssueRef[]>([])
const enqIssuePreviews = ref<Record<string, IssueDetail>>({})
const issueKeyInput = ref('')
const issueConnIdInput = ref('')
const fetchingIssue = ref(false)
const splitByIssue = ref(true)
const batchMode = ref<'serial' | 'parallel'>('serial')
const batchCancelBusy = ref(false)
const enqKnowledgeRefs = ref<RunKnowledgeRef[]>([])
const kbQueryInput = ref('')
const kbSearchHits = ref<KnowledgeSearchHit[]>([])
const searchingKB = ref(false)
const enqAttachments = ref<Attachment[]>([])
const uploadingAttachment = ref(false)
const attachInputRef = ref<HTMLInputElement | null>(null)
const selectedRepoOptionKey = ref('')
const enqRepos = ref<RunRepoTarget[]>([])
const showManualRepoAdd = ref(false)
const manualRepoPath = ref('')
const manualRepoBranch = ref('')

const deferredDecisionCount = computed(
  () => openDecisions.value.filter((d) => d.status === 'deferred').length,
)

const statusFilter = ref('')
const selectedRunId = ref('')
const selectedDetail = ref<AutoRunDetail | null>(null)
const detailLoading = ref(false)
const expandedStage = ref('')
const userOverrideStage = ref(false)

// Pre-submission lightweight preflight state
const preflight = ref<RunPreflightResult | null>(null)
const preflightBusy = ref(false)
const preflightFixingAction = ref('')
let preflightTimer: number | null = null

function makeDefaultFlowDraft(): WorkflowFlowDraft {
  return {
    workspace_mode: 'worktree',
    stages: ['context_gather', 'plan_contract', 'execute', 'scope_guard', 'verify_gate', 'independent_review', 'deliver'],
    steps: [
      {
        id: `step-${Date.now().toString(36)}`,
        name: '步骤 1',
        kind: 'agent_prompt',
        prompt: '',
        commands: [],
        on_failure: 'abort',
        max_retries: 0,
        timeout_sec: 0,
        delivery_policy: '',
        enabled: true,
      },
    ],
    edges: [],
    step_execution_mode: 'per_step',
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
  }
}

// Explicit enqueue / edit form (per-task workflow first, public templates optional)
const showEnqueueForm = ref(false)
const editingRunId = ref('')
const editingRunStatus = ref('')
const enqueueBusy = ref(false)
const enqFlowMode = ref<'custom' | 'preset'>('custom')
const enqFlow = ref<WorkflowFlowDraft>(makeDefaultFlowDraft())
const showSaveAsTemplate = ref(false)
const savingAsTemplate = ref(false)
const saveTplDraft = ref({ id: '', name: '', description: '' })
const enq = ref({
  task_id: '',
  template_id: '',
  runner_id: '',
  execution_mode: '',
  workstation_id: '',
  repo_path: '',
  base_branch: '',
  schedule_mode: 'immediate',
  schedule_window: '23:00-07:00',
  scheduled_at: '',
  goal: '',
  target_env: '',
  description: '',
  acceptance_criteria: '',
  reference_anchors: '',
  depends_on_run_id: '',
  trigger_on: 'succeeded',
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
  steps: [] as WorkflowStep[],
  edges: [] as WorkflowEdge[],
  step_execution_mode: 'per_step',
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

const enqueueFlowSummary = computed(() => {
  if (enqFlowMode.value === 'custom') {
    const active = enqFlow.value.steps.filter((s) => s.enabled)
    const modeTag = enqFlow.value.step_execution_mode === 'single_session' ? '单次连续会话' : '逐节点引擎调度'
    const edgeCount = (enqFlow.value.edges || []).length
    const loopCount = (enqFlow.value.edges || []).filter((e) => e.is_loop).length
    const topoSuffix =
      edgeCount > 0 ? ` · ${edgeCount} 条连线${loopCount > 0 ? `（含 ${loopCount} 处循环）` : ''}` : ''
    return active.length > 0
      ? `[${modeTag}${topoSuffix}] ${active.map((s) => s.name || '未命名步骤').join(' → ')}`
      : '请至少保留 1 个启用步骤'
  }
  return enqFlow.value.stages
    .map((k) => PRESET_STAGES.find((s) => s.key === k)?.label || k)
    .join(' → ')
})

const canSubmitEnqueue = computed(() => {
  if (!enq.value.task_id) return false
  if (enqFlowMode.value === 'custom') {
    return enqFlow.value.steps.some((s) => s.enabled)
  }
  return enqFlow.value.stages.length > 0
})

const hasActiveRuns = computed(() =>
  runs.value.some((r) => r.status === 'running' || r.status === 'claimed' || r.status === 'queued'),
)

let pollTimer: number | null = null

onMounted(async () => {
  await loadAll()
  applyIncomingBatchIssues(props.initialBatchIssues)
  void applyIncomingTemplateLaunch(props.initialTemplateLaunch)
  pollTimer = window.setInterval(async () => {
    if (subTab.value === 'runs' && hasActiveRuns.value) {
      await loadRuns(true)
    }
  }, 2000)
})

onUnmounted(() => {
  if (pollTimer !== null) {
    window.clearInterval(pollTimer)
  }
  if (preflightTimer !== null) {
    window.clearTimeout(preflightTimer)
  }
})

async function runPreflightCheck() {
  if (!showEnqueueForm.value) return
  preflightBusy.value = true
  try {
    const cleanRepos = enqRepos.value
      .map((rt) => ({
        repo_name: (rt.repo_name || '').trim() || repoBaseName(rt.repo_path),
        repo_path: (rt.repo_path || '').trim(),
        base_branch: (rt.base_branch || '').trim(),
      }))
      .filter((rt) => rt.repo_path)
    preflight.value = await api.preflightAutoRun({
      runner_id: enq.value.runner_id || undefined,
      workspace_mode: enqFlow.value.workspace_mode || 'worktree',
      repos: cleanRepos,
      repo_path: cleanRepos[0]?.repo_path || enq.value.repo_path.trim(),
      goal: enq.value.goal.trim(),
      description: enq.value.description.trim(),
      steps: enqFlowMode.value === 'custom' ? enqFlow.value.steps : [],
    })
  } catch {
    // non-blocking
  } finally {
    preflightBusy.value = false
  }
}

function schedulePreflightCheck(delayMs = 350) {
  if (!showEnqueueForm.value) return
  if (preflightTimer !== null) {
    window.clearTimeout(preflightTimer)
  }
  preflightTimer = window.setTimeout(() => {
    preflightTimer = null
    void runPreflightCheck()
  }, delayMs)
}

async function fixPreflightIssue(item: RunnerCheckItem) {
  if (!item.fix_action) return
  const targetRunnerId = preflight.value?.runner_id || enq.value.runner_id
  if (!targetRunnerId) {
    error.value = '请先选择一个 AI 执行器后再执行一键修复'
    return
  }
  preflightFixingAction.value = item.fix_action
  error.value = ''
  notice.value = ''
  try {
    await api.fixAgentRunner(targetRunnerId, item.fix_action)
    const rRes = await api.listAgentRunners()
    runners.value = rRes.runners || []
    notice.value = `已完成修复：${item.fix_label || item.fix_action}`
    await runPreflightCheck()
  } catch (err) {
    error.value = err instanceof Error ? err.message : '一键修复失败'
  } finally {
    preflightFixingAction.value = ''
  }
}

function preflightToneColor(status: string): string {
  if (status === 'ok') return 'var(--accent-emerald)'
  if (status === 'warn') return 'var(--accent-amber)'
  if (status === 'error') return 'var(--accent-rose)'
  return 'var(--accent-sky)'
}

watch(
  [
    showEnqueueForm,
    () => enq.value.runner_id,
    () => enq.value.goal,
    () => enq.value.description,
    () => enqFlow.value.workspace_mode,
    enqRepos,
    () => enqFlow.value.steps,
  ],
  ([open]) => {
    if (!open) {
      preflight.value = null
      return
    }
    schedulePreflightCheck(300)
  },
  { deep: true },
)

function toggleStageExpand(stageKey: string) {
  const runningStage = (selectedDetail.value?.stages || []).find((s) => s.status === 'running')
  if (expandedStage.value === stageKey) {
    expandedStage.value = ''
    userOverrideStage.value = true
  } else {
    expandedStage.value = stageKey
    // Resume auto-follow only when the user explicitly expands the currently running stage;
    // keep manual focus pinned when viewing any completed/pending step.
    userOverrideStage.value = !(runningStage && runningStage.stage === stageKey)
  }
}

const hasEnabledIssueTracker = computed(() =>
  issueTrackerConns.value.some((c) => c.enabled),
)

interface RepoPickerOption {
  key: string
  label: string
  repo_path: string
  branch: string
  group: 'task' | 'catalog'
}

const repoPickerOptions = computed<RepoPickerOption[]>(() => {
  const out: RepoPickerOption[] = []
  const seen = new Set<string>()
  const resolveLocalPath = (repoName: string, rawPath: string): string => {
    if (rawPath.trim()) return rawPath.trim()
    const target = repoName.trim().toLowerCase()
    const shortTarget = target.includes('/') ? target.slice(target.lastIndexOf('/') + 1) : target
    const match = workspaceRepos.value.find((wr) => {
      if (!wr.repo_path) return false
      const wn = (wr.name || '').trim().toLowerCase()
      return wn === target || wn === shortTarget
    })
    return match?.repo_path || ''
  }

  for (const rb of selectedTaskRepos.value) {
    const resolvedPath = resolveLocalPath(rb.repo_name, rb.repo_path || '')
    const key = `task:${rb.id}`
    if (seen.has(key)) continue
    seen.add(key)
    out.push({
      key,
      label: `[任务已绑] ${rb.repo_name} @ ${rb.branch_name || 'HEAD'}${resolvedPath ? '' : '（仅远端，无本地路径）'}`,
      repo_path: resolvedPath,
      branch: rb.branch_name || '',
      group: 'task',
    })
  }
  for (const wr of workspaceRepos.value) {
    if (!wr.repo_path) continue
    const key = `ws:${wr.id}`
    if (seen.has(key)) continue
    seen.add(key)
    const originTag =
      wr.source_mode === 'remote_host'
        ? '远端自动镜像'
        : wr.workstation_name || wr.workstation_id
    out.push({
      key,
      label: `${wr.name} (${wr.branch || 'HEAD'}) · ${originTag}`,
      repo_path: wr.repo_path,
      branch: wr.branch || '',
      group: 'catalog',
    })
  }
  return out
})

function repoBaseName(repoPath: string): string {
  const cleaned = repoPath.trim().replace(/\/+$/, '')
  const idx = cleaned.lastIndexOf('/')
  return idx >= 0 ? cleaned.slice(idx + 1) : cleaned
}

const taskLocalRepoOptions = computed(() => {
  const unique: RepoPickerOption[] = []
  const seenPaths = new Set<string>()
  for (const opt of repoPickerOptions.value) {
    if (opt.group !== 'task' || !opt.repo_path) continue
    if (seenPaths.has(opt.repo_path)) continue
    seenPaths.add(opt.repo_path)
    unique.push(opt)
  }
  return unique
})

function addRepoTarget(repoPath: string, baseBranch = '', repoName = '') {
  const rp = repoPath.trim()
  if (!rp) return
  const existing = enqRepos.value.find((x) => x.repo_path === rp)
  if (existing) {
    if (baseBranch.trim()) {
      existing.base_branch = baseBranch.trim()
    }
    return
  }
  enqRepos.value.push({
    repo_name: repoName.trim() || repoBaseName(rp),
    repo_path: rp,
    base_branch: baseBranch.trim(),
  })
}

function removeRepoTarget(idx: number) {
  enqRepos.value.splice(idx, 1)
}

function onPickTargetRepo(optionKey: string) {
  selectedRepoOptionKey.value = ''
  if (!optionKey) return
  const found = repoPickerOptions.value.find((o) => o.key === optionKey)
  if (!found) return
  if (!found.repo_path) {
    error.value = '该绑定仓库暂无本机路径，请先在「项目与代码」中同步本机目录或使用手动添加路径。'
    return
  }
  addRepoTarget(found.repo_path, found.branch)
}

function addAllTaskLocalRepos() {
  for (const opt of taskLocalRepoOptions.value) {
    addRepoTarget(opt.repo_path, opt.branch)
  }
}

function addManualRepoTarget() {
  const rp = manualRepoPath.value.trim()
  if (!rp) return
  addRepoTarget(rp, manualRepoBranch.value.trim())
  manualRepoPath.value = ''
  manualRepoBranch.value = ''
  showManualRepoAdd.value = false
}

async function syncSelectedTaskContext(taskId: string, autofillRepo: boolean) {
  if (!taskId) {
    selectedTaskRepos.value = []
    selectedTaskAttachments.value = []
    return
  }
  try {
    const d = await api.getTaskDetail(taskId)
    selectedTaskRepos.value = d.repos || []
    selectedTaskAttachments.value = d.attachments || []
    if (autofillRepo && enqRepos.value.length === 0 && taskLocalRepoOptions.value.length > 0) {
      const firstOpt = taskLocalRepoOptions.value[0]
      addRepoTarget(firstOpt.repo_path, firstOpt.branch)
    }
  } catch {
    // ignore
  }
}

watch(
  () => enq.value.task_id,
  async (taskId) => {
    await syncSelectedTaskContext(taskId, true)
  },
)

function openFreshEnqueueForm() {
  editingRunId.value = ''
  editingRunStatus.value = ''
  enq.value.template_id = ''
  enq.value.goal = ''
  enq.value.target_env = ''
  enq.value.description = ''
  enq.value.acceptance_criteria = ''
  enq.value.reference_anchors = ''
  enq.value.depends_on_run_id = ''
  enq.value.trigger_on = 'succeeded'
  enqIssueRefs.value = []
  enqIssuePreviews.value = {}
  issueKeyInput.value = ''
  enqKnowledgeRefs.value = []
  kbQueryInput.value = ''
  kbSearchHits.value = []
  enqAttachments.value = []
  selectedRepoOptionKey.value = ''
  enqRepos.value = []
  showManualRepoAdd.value = false
  manualRepoPath.value = ''
  manualRepoBranch.value = ''
  enqFlow.value = makeDefaultFlowDraft()
  enqFlowMode.value = 'custom'
  showSaveAsTemplate.value = false
  saveTplDraft.value = { id: '', name: '', description: '' }
  splitByIssue.value = true
  showEnqueueForm.value = true
  if (enq.value.task_id) {
    void syncSelectedTaskContext(enq.value.task_id, true)
  }
}

function applyIncomingBatchIssues(incoming?: RunIssueRef[]) {
  if (!incoming || incoming.length === 0) return
  subTab.value = 'runs'
  openFreshEnqueueForm()
  enqIssueRefs.value = incoming.map((x) => ({ ...x }))
  splitByIssue.value = incoming.length > 1
  if (incoming.length === 1 && !enq.value.goal.trim()) {
    enq.value.goal = `${incoming[0].key} ${incoming[0].title || ''}`.trim()
  }
  notice.value = `已从「工单跟踪」载入 ${incoming.length} 个工单，选择模板与仓库后即可一键${incoming.length > 1 ? '按工单批量拆分入队' : '提交执行'}。`
  emit('consumed-batch-issues')
}

watch(
  () => props.initialBatchIssues,
  (next) => {
    if (next && next.length > 0 && !loading.value) {
      applyIncomingBatchIssues(next)
    }
  },
)

async function applyIncomingTemplateLaunch(incoming?: TemplateLaunchContext | null) {
  if (!incoming || !incoming.template_id) return
  const tpl = templates.value.find((t) => t.id === incoming.template_id)
  if (!tpl) return
  subTab.value = 'templates'
  await openContractDispatch(tpl)
  contractTaskId.value = incoming.task_id || ''
  if (incoming.primary_repo) {
    contractRepoPath.value = incoming.primary_repo
  }
  if (incoming.primary_branch && !contractBaseBranch.value) {
    contractBaseBranch.value = incoming.primary_branch
  }
  const merged = { ...contractInputs.value }
  for (const field of tpl.contract_spec?.inputs || []) {
    const candidate = incoming.default_inputs?.[field.name]
    if (candidate && (!merged[field.name] || String(merged[field.name]).trim() === '')) {
      merged[field.name] = candidate
    }
  }
  contractInputs.value = merged
  notice.value = `已从任务「${incoming.task_title}」预填模板「${tpl.name}」上下文，核对入参后即可下发。`
  emit('consumed-template-launch')
}

watch(
  () => props.initialTemplateLaunch,
  (next) => {
    if (next && !loading.value) {
      void applyIncomingTemplateLaunch(next)
    }
  },
)

async function fetchAndMountIssue() {
  const raw = issueKeyInput.value.trim()
  if (!raw) return
  const tokens = Array.from(
    new Set(
      raw
        .split(/[\s,，;；、]+/)
        .map((s) => s.trim())
        .filter(Boolean),
    ),
  )
  if (tokens.length === 0) return
  fetchingIssue.value = true
  error.value = ''
  const addedKeys: string[] = []
  const failedTokens: string[] = []
  try {
    for (const tok of tokens) {
      try {
        const det = await api.getIssueDetail(tok, issueConnIdInput.value || undefined)
        const canon = det.key.toUpperCase()
        enqIssuePreviews.value = { ...enqIssuePreviews.value, [canon]: det }
        if (!enqIssueRefs.value.some((r) => r.key.toUpperCase() === canon)) {
          enqIssueRefs.value.push({
            connection_id: det.connection_id || issueConnIdInput.value || '',
            key: det.key,
            title: det.title,
            web_url: det.web_url,
          })
        }
        addedKeys.push(det.key)
      } catch {
        failedTokens.push(tok)
      }
    }
    if (enqIssueRefs.value.length === 1 && !enq.value.goal.trim()) {
      const only = enqIssueRefs.value[0]
      enq.value.goal = `${only.key} ${only.title || ''}`.trim()
    } else if (enqIssueRefs.value.length > 1 && !editingRunId.value) {
      splitByIssue.value = true
    }
    if (addedKeys.length > 0) {
      issueKeyInput.value = failedTokens.join(', ')
      notice.value =
        addedKeys.length === 1
          ? `已挂载工单 ${addedKeys[0]}（执行时自动装配正文、评论与附件给 AI）。`
          : `已批量挂载 ${addedKeys.length} 个工单（${addedKeys.join('、')}）；默认按每个工单拆分为独立任务依次执行。`
    }
    if (failedTokens.length > 0) {
      error.value = `以下工单拉取失败，请检查工单号或连接状态：${failedTokens.join('、')}`
    }
  } finally {
    fetchingIssue.value = false
  }
}

function removeMountedIssue(key: string) {
  enqIssueRefs.value = enqIssueRefs.value.filter((r) => r.key !== key)
}

async function searchKBForMount() {
  const q = kbQueryInput.value.trim()
  if (!q) {
    kbSearchHits.value = []
    return
  }
  searchingKB.value = true
  try {
    const res = await api.searchKnowledge(q, undefined, 8)
    kbSearchHits.value = res.hits || []
  } catch (err) {
    error.value = err instanceof Error ? err.message : '搜索知识库失败'
  } finally {
    searchingKB.value = false
  }
}

function mountKnowledgeHit(hit: KnowledgeSearchHit) {
  if (enqKnowledgeRefs.value.some((x) => x.kb_id === hit.kb_id && x.rel_path === hit.rel_path)) {
    return
  }
  enqKnowledgeRefs.value.push({
    kb_id: hit.kb_id,
    rel_path: hit.rel_path,
    title: hit.title || hit.rel_path,
  })
}

function removeMountedKnowledge(idx: number) {
  enqKnowledgeRefs.value.splice(idx, 1)
}

async function uploadFilesForRun(files: FileList | File[]) {
  if (!enq.value.task_id) {
    error.value = '请先选择关联任务台账后再上传附件'
    return
  }
  const arr = Array.from(files)
  if (arr.length === 0) return
  uploadingAttachment.value = true
  error.value = ''
  try {
    for (const file of arr) {
      const uploaded = await api.uploadAttachment(enq.value.task_id, file)
      if (!enqAttachments.value.some((a) => a.id === uploaded.id)) {
        enqAttachments.value.push(uploaded)
      }
    }
    notice.value = `已上传并挂载 ${arr.length} 个附件。`
  } catch (err) {
    error.value = err instanceof Error ? err.message : '上传附件失败'
  } finally {
    uploadingAttachment.value = false
    if (attachInputRef.value) attachInputRef.value.value = ''
  }
}

function onAttachFileInput(e: Event) {
  const input = e.target as HTMLInputElement
  if (input.files && input.files.length > 0) {
    void uploadFilesForRun(input.files)
  }
}

function handleDescriptionPaste(e: ClipboardEvent) {
  const items = e.clipboardData?.items
  if (!items) return
  const files: File[] = []
  for (let i = 0; i < items.length; i++) {
    const it = items[i]
    if (it.kind === 'file') {
      const f = it.getAsFile()
      if (f) files.push(f)
    }
  }
  if (files.length > 0) {
    e.preventDefault()
    void uploadFilesForRun(files)
  }
}

function removeMountedAttachment(id: string) {
  enqAttachments.value = enqAttachments.value.filter((a) => a.id !== id)
}

function closeEnqueueForm() {
  showEnqueueForm.value = false
  editingRunId.value = ''
  editingRunStatus.value = ''
}

function pad2(n: number): string {
  return String(n).padStart(2, '0')
}

function toDateTimeLocalInput(raw?: string): string {
  const s = (raw || '').trim()
  if (!s) return ''
  if (/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(:\d{2})?$/.test(s)) {
    return s.slice(0, 16)
  }
  const d = new Date(s)
  if (Number.isNaN(d.getTime())) return ''
  return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())}T${pad2(d.getHours())}:${pad2(d.getMinutes())}`
}

function toRFC3339Local(raw: string): string {
  const s = raw.trim()
  if (!s) return ''
  if (/(?:Z|[+-]\d{2}:\d{2})$/i.test(s)) return s
  const base = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/.test(s) ? `${s}:00` : s
  const d = new Date(base)
  const offsetMin = Number.isNaN(d.getTime()) ? -480 : d.getTimezoneOffset()
  const sign = offsetMin <= 0 ? '+' : '-'
  const abs = Math.abs(offsetMin)
  const hh = pad2(Math.floor(abs / 60))
  const mm = pad2(abs % 60)
  return `${base}${sign}${hh}:${mm}`
}

function defaultScheduledAtLocal(): string {
  const d = new Date(Date.now() + 60 * 60 * 1000)
  d.setMinutes(0, 0, 0)
  return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())}T${pad2(d.getHours())}:${pad2(d.getMinutes())}`
}

watch(
  () => enq.value.schedule_mode,
  (mode) => {
    if (mode === 'scheduled' && !enq.value.scheduled_at.trim()) {
      enq.value.scheduled_at = defaultScheduledAtLocal()
    }
  },
)

function populateEnqueueFromRun(detail: AutoRunDetail) {
  const r = detail.run
  const c = r.contract
  enq.value = {
    task_id: r.task_id,
    template_id: r.template_id && r.template_id !== 'custom' ? r.template_id : '',
    runner_id: r.runner_id || enq.value.runner_id,
    execution_mode: r.execution_mode || '',
    workstation_id: r.workstation_id || '',
    repo_path: r.repo_path || '',
    base_branch: r.base_branch || '',
    schedule_mode: r.schedule_mode || 'immediate',
    schedule_window: r.schedule_window || '23:00-07:00',
    scheduled_at: toDateTimeLocalInput(r.scheduled_at),
    goal: c?.goal || r.task_title || '',
    target_env: c?.target_env || '',
    description: c?.description || '',
    acceptance_criteria: c?.acceptance_criteria || '',
    reference_anchors: (c?.reference_anchors || []).join('\n'),
    depends_on_run_id: r.depends_on_run_id || '',
    trigger_on: r.trigger_on || 'succeeded',
  }
  enqIssueRefs.value = (c?.issue_refs || []).map((x) => ({ ...x }))
  enqKnowledgeRefs.value = (c?.knowledge_refs || []).map((x) => ({ ...x }))
  enqIssuePreviews.value = {}
  issueKeyInput.value = ''
  kbQueryInput.value = ''
  kbSearchHits.value = []
  selectedRepoOptionKey.value = ''
  showManualRepoAdd.value = false
  manualRepoPath.value = ''
  manualRepoBranch.value = ''
  if (c?.repos && c.repos.length > 0) {
    enqRepos.value = c.repos.map((rt) => ({
      repo_name: rt.repo_name || repoBaseName(rt.repo_path),
      repo_path: rt.repo_path,
      base_branch: rt.base_branch || '',
    }))
  } else if (r.repo_path) {
    enqRepos.value = [
      {
        repo_name: repoBaseName(r.repo_path),
        repo_path: r.repo_path,
        base_branch: r.base_branch || '',
      },
    ]
  } else {
    enqRepos.value = []
  }
  const attIds = c?.attachment_ids || []
  enqAttachments.value = attIds.map((id) => {
    const matched = selectedTaskAttachments.value.find((a) => a.id === id)
    return (
      matched || {
        id,
        task_id: r.task_id,
        filename: id,
        mime_type: '',
        size_bytes: 0,
        sha256: '',
        download_url: `/api/v1/attachments/${id}`,
        created_at: '',
      }
    )
  })
  void syncSelectedTaskContext(r.task_id, false).then(() => {
    if (attIds.length > 0) {
      enqAttachments.value = attIds.map((id) => {
        const matched = selectedTaskAttachments.value.find((a) => a.id === id)
        return (
          matched || {
            id,
            task_id: r.task_id,
            filename: id,
            mime_type: '',
            size_bytes: 0,
            sha256: '',
            download_url: `/api/v1/attachments/${id}`,
            created_at: '',
          }
        )
      })
    }
  })
  const clonedSteps: WorkflowStep[] = (c?.steps || []).map((st, idx) => ({
    id: st.id || `step-${idx + 1}`,
    name: st.name || `步骤 ${idx + 1}`,
    kind: st.kind || 'agent_prompt',
    prompt: st.prompt || '',
    commands: [...(st.commands || [])],
    on_failure: st.on_failure || 'abort',
    max_retries: st.max_retries || 0,
    timeout_sec: st.timeout_sec || 0,
    inactivity_timeout_sec: st.inactivity_timeout_sec || 0,
    session_mode: st.session_mode || '',
    delivery_policy: st.delivery_policy || '',
    require_env_lock: Boolean(st.require_env_lock),
    env_lock_key: st.env_lock_key || '',
    enabled: st.enabled !== false,
  }))
  enqFlow.value = {
    workspace_mode: c?.workspace_mode || 'worktree',
    stages: [...(c?.stages || ['context_gather', 'plan_contract', 'execute', 'scope_guard', 'verify_gate', 'independent_review', 'deliver'])],
    steps: clonedSteps,
    edges: (c?.edges || []).map((e) => ({ ...e })),
    step_execution_mode: c?.step_execution_mode || 'per_step',
    prompt_template: c?.prompt_template || '',
    allowed_paths: (c?.allowed_paths || []).join('\n'),
    forbidden_paths: (c?.forbidden_paths || []).join('\n'),
    max_diff_files: c?.max_diff_files ?? 25,
    max_diff_lines: c?.max_diff_lines ?? 1200,
    verify_commands: (c?.verify_commands || []).join('\n'),
    reproduce_command: c?.reproduce_command || '',
    max_fix_rounds: c?.max_fix_rounds ?? 2,
    timeout_sec: c?.timeout_sec || 1800,
    delivery_policy: r.delivery_policy || 'local_branch_only',
    review_llm_profile_id: '',
  }
  enqFlowMode.value = clonedSteps.length > 0 ? 'custom' : 'preset'
  showSaveAsTemplate.value = false
  saveTplDraft.value = { id: '', name: '', description: '' }
}

function openEditRun(detail: AutoRunDetail) {
  editingRunId.value = detail.run.id
  editingRunStatus.value = detail.run.status
  populateEnqueueFromRun(detail)
  showEnqueueForm.value = true
}

function cloneRunToEnqueue(detail: AutoRunDetail) {
  editingRunId.value = ''
  editingRunStatus.value = ''
  populateEnqueueFromRun(detail)
  showEnqueueForm.value = true
}

function applyPublicTemplateToEnqueue(tplId: string) {
  enq.value.template_id = tplId
  if (!tplId) {
    if (enqFlow.value.steps.length === 0) {
      enqFlow.value = makeDefaultFlowDraft()
    }
    return
  }
  const t = templates.value.find((x) => x.id === tplId)
  if (!t) return
  const clonedSteps: WorkflowStep[] = (t.steps || []).map((st, idx) => ({
    id: st.id || `step-${idx + 1}`,
    name: st.name || `步骤 ${idx + 1}`,
    kind: st.kind || 'agent_prompt',
    prompt: st.prompt || '',
    commands: [...(st.commands || [])],
    on_failure: st.on_failure || 'abort',
    max_retries: st.max_retries || 0,
    timeout_sec: st.timeout_sec || 0,
    inactivity_timeout_sec: st.inactivity_timeout_sec || 0,
    session_mode: st.session_mode || '',
    delivery_policy: st.delivery_policy || '',
    require_env_lock: Boolean(st.require_env_lock),
    env_lock_key: st.env_lock_key || '',
    enabled: st.enabled !== false,
  }))
  enqFlow.value = {
    workspace_mode: t.workspace_mode || 'worktree',
    stages: [...(t.stages || [])],
    steps: clonedSteps,
    edges: (t.edges || []).map((e) => ({ ...e })),
    step_execution_mode: t.step_execution_mode || 'per_step',
    prompt_template: t.prompt_template || '',
    allowed_paths: (t.allowed_paths || []).join('\n'),
    forbidden_paths: (t.forbidden_paths || []).join('\n'),
    max_diff_files: t.max_diff_files ?? 25,
    max_diff_lines: t.max_diff_lines ?? 1200,
    verify_commands: (t.verify_commands || []).join('\n'),
    reproduce_command: t.reproduce_command || '',
    max_fix_rounds: t.max_fix_rounds ?? 2,
    timeout_sec: t.timeout_sec || 1800,
    delivery_policy: t.delivery_policy || 'local_branch_only',
    review_llm_profile_id: t.review_llm_profile_id || '',
  }
  enqFlowMode.value = clonedSteps.length > 0 ? 'custom' : 'preset'
}

function buildNormalizedSteps(steps: WorkflowStep[]): WorkflowStep[] {
  return steps.map((st, idx) => ({
    id: st.id || `step-${idx + 1}`,
    name: (st.name || '').trim() || `步骤 ${idx + 1}`,
    kind: st.kind || 'agent_prompt',
    prompt: (st.prompt || '').trim(),
    commands: (st.commands || []).map((c) => c.trim()).filter(Boolean),
    on_failure: st.on_failure || 'abort',
    max_retries: Number(st.max_retries) || 0,
    timeout_sec: Number(st.timeout_sec) || 0,
    inactivity_timeout_sec: Number(st.inactivity_timeout_sec) || 0,
    session_mode: st.session_mode === 'reuse' ? 'reuse' : '',
    delivery_policy: st.delivery_policy || '',
    require_env_lock: Boolean(st.require_env_lock),
    env_lock_key: (st.env_lock_key || '').trim(),
    enabled: st.enabled !== false,
  }))
}

const enqNeedsTargetEnv = computed(() => {
  if (enqFlowMode.value !== 'custom') return false
  return enqFlow.value.steps.some((st) => {
    if (!st.enabled || !st.require_env_lock) return false
    const k = (st.env_lock_key || '').trim()
    return !k || k.includes('{env}') || k.includes('{target_env}')
  })
})

async function saveCurrentFlowAsTemplate() {
  const name = saveTplDraft.value.name.trim()
  if (!name) {
    error.value = '请填写公共模板名称'
    return
  }
  savingAsTemplate.value = true
  error.value = ''
  notice.value = ''
  try {
    const f = enqFlow.value
    const created = await api.createWorkflowTemplate({
      id: saveTplDraft.value.id.trim(),
      name,
      description: saveTplDraft.value.description.trim(),
      workspace_mode: f.workspace_mode,
      stages: enqFlowMode.value === 'preset' ? f.stages : [],
      steps: enqFlowMode.value === 'custom' ? buildNormalizedSteps(f.steps) : [],
      edges: enqFlowMode.value === 'custom' ? (f.edges || []).map((e) => ({ ...e })) : [],
      step_execution_mode: f.step_execution_mode || 'per_step',
      prompt_template: f.prompt_template,
      allowed_paths: splitLines(f.allowed_paths),
      forbidden_paths: splitLines(f.forbidden_paths),
      max_diff_files: Number(f.max_diff_files) || 0,
      max_diff_lines: Number(f.max_diff_lines) || 0,
      verify_commands: splitLines(f.verify_commands),
      reproduce_command: f.reproduce_command.trim(),
      max_fix_rounds: Number(f.max_fix_rounds) || 0,
      timeout_sec: Number(f.timeout_sec) || 1800,
      delivery_policy: f.delivery_policy || 'local_branch_only',
      review_llm_profile_id: f.review_llm_profile_id || '',
      enabled: true,
    })
    const res = await api.listWorkflowTemplates()
    templates.value = res.templates || []
    enq.value.template_id = created.id
    showSaveAsTemplate.value = false
    saveTplDraft.value = { id: '', name: '', description: '' }
    notice.value = `已将当前流程另存为公共模板「${created.name}」（${created.id}）。`
  } catch (err) {
    error.value = err instanceof Error ? err.message : '另存为公共模板失败'
  } finally {
    savingAsTemplate.value = false
  }
}

async function loadAll() {
  loading.value = true
  error.value = ''
  try {
    const [tRes, tplRes, rRes, llmRes, wrRes, connRes, orchRes, kbRes, schedRes, metricsRes] = await Promise.all([
      api.listTasks({ include_archived: false }),
      api.listWorkflowTemplates(),
      api.listAgentRunners(),
      api.listLLMProfiles(),
      api.listWorkspaceRepos().catch(() => ({ repos: [] as WorkspaceRepo[] })),
      api.listConnections('issue_tracker').catch(() => ({ connections: [] as IntegrationConnection[] })),
      api.listConnections('agent_orchestrator').catch(() => ({ connections: [] as IntegrationConnection[] })),
      api.listKnowledgeBases().catch(() => ({ knowledge_bases: [] as KnowledgeBase[] })),
      api.listAutoRunSchedules().catch(() => ({ schedules: [] as AutoRunSchedule[] })),
      api.getRunnerMetrics(metricsWindowDays.value).catch(() => null),
    ])
    tasks.value = tRes.tasks || []
    templates.value = tplRes.templates || []
    runners.value = rRes.runners || []
    llmProfiles.value = llmRes.profiles || []
    workspaceRepos.value = wrRes.repos || []
    issueTrackerConns.value = connRes.connections || []
    orchestratorConns.value = orchRes.connections || []
    knowledgeBases.value = kbRes.knowledge_bases || []
    schedules.value = schedRes.schedules || []
    if (metricsRes) runnerMetrics.value = metricsRes
    if (!issueConnIdInput.value) {
      const firstIssueConn = issueTrackerConns.value.find((c) => c.enabled)
      if (firstIssueConn) issueConnIdInput.value = firstIssueConn.id
    }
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
    const extStatusParam =
      statusFilter.value && ['queued', 'running', 'succeeded', 'failed', 'canceled'].includes(statusFilter.value)
        ? statusFilter.value
        : undefined
    const [res, extRes, decRes, lockRes] = await Promise.all([
      api.listAutoRuns({ status: statusFilter.value || undefined, limit: 80 }),
      api
        .listExternalRuns({
          status: extStatusParam,
          limit: 120,
        })
        .catch(() => ({ runs: [] as ExternalRun[] })),
      api.listRunnerDecisions({ status: 'open', limit: 50 }),
      api.listEnvLocks().catch(() => ({ locks: [] as EnvLockRecord[] })),
    ])
    runs.value = res.runs || []
    externalRuns.value =
      statusFilter.value && !extStatusParam ? [] : extRes.runs || []
    openDecisions.value = decRes.decisions || []
    envLocks.value = lockRes.locks || []
    if (selectedExternalRunId.value) {
      if (!externalRuns.value.some((x) => x.id === selectedExternalRunId.value)) {
        selectedExternalRunId.value = ''
      }
    }
    if (selectedRunId.value) {
      await selectRun(selectedRunId.value, silent)
    } else if (!selectedExternalRunId.value && !silent) {
      const firstEntry = groupedRunQueue.value[0]
      if (firstEntry) {
        if (firstEntry.kind === 'external') {
          selectExternalRun(firstEntry.extRun.id)
        } else if (firstEntry.kind === 'single') {
          await selectRun(firstEntry.run.id, true)
        } else if (firstEntry.runs.length > 0) {
          await selectRun(firstEntry.runs[0].id, true)
        }
      }
    }
  } catch (err) {
    if (!silent) {
      error.value = err instanceof Error ? err.message : '加载执行队列失败'
    }
  }
}

const hasEnabledOrchestrator = computed(() => orchestratorConns.value.some((c) => c.enabled))
const totalRunsCount = computed(() => runs.value.length + externalRuns.value.length)
const selectedExternalRun = computed<ExternalRun | null>(
  () => externalRuns.value.find((r) => r.id === selectedExternalRunId.value) || null,
)

function selectExternalRun(id: string) {
  selectedExternalRunId.value = id
  selectedRunId.value = ''
  selectedDetail.value = null
}

async function syncExternalRunsNow() {
  syncingExternal.value = true
  error.value = ''
  notice.value = ''
  try {
    const res = await api.syncExternalRuns()
    if (res.errors && res.errors.length > 0) {
      error.value = `同步外部执行记录部分失败：${res.errors.join('；')}`
    } else {
      notice.value = `已同步 ${res.upserted} 条外部执行记录（自动关联任务 ${res.auto_linked} 条）。`
    }
    await loadRuns(false)
    emit('changed')
  } catch (err) {
    error.value = err instanceof Error ? err.message : '同步外部执行记录失败'
  } finally {
    syncingExternal.value = false
  }
}

async function onChangeExternalRunTask(run: ExternalRun, taskId: string) {
  linkingExternalId.value = run.id
  error.value = ''
  try {
    const updated = await api.linkExternalRunTask(run.id, taskId)
    externalRuns.value = externalRuns.value.map((item) => (item.id === updated.id ? updated : item))
    notice.value = taskId
      ? `已将 ${run.external_key || run.title} 绑定到任务「${updated.task_title || taskId}」。`
      : `已解除 ${run.external_key || run.title} 的任务绑定（仍会进入工作报告）。`
    emit('changed')
  } catch (err) {
    error.value = err instanceof Error ? err.message : '更新任务关联失败'
  } finally {
    linkingExternalId.value = ''
  }
}

function fmtDurationSec(sec?: number): string {
  if (!sec || sec <= 0) return '-'
  if (sec < 60) return `${sec}s`
  const m = Math.floor(sec / 60)
  const s = sec % 60
  if (m < 60) return s > 0 ? `${m}m ${s}s` : `${m}m`
  const h = Math.floor(m / 60)
  const rm = m % 60
  return `${h}h ${rm}m`
}

function externalProviderLabel(provider?: string): string {
  const p = (provider || '').toLowerCase()
  if (p === 'multica') return 'Multica'
  return provider || '外部执行'
}

async function forceReleaseEnvLock(lock: EnvLockRecord) {
  const ok = await askConfirm({
    title: '强制释放环境锁',
    message: `确认强制释放环境锁「${lock.env_key}」（当前持有者：${lock.holder_run_id}）？若原任务仍在测试机部署或验证，强制释放可能导致后续排队任务提前进入该环境。`,
    confirmText: '确认强制释放',
    danger: true,
  })
  if (!ok) return
  releasingEnvLockKey.value = lock.env_key
  error.value = ''
  notice.value = ''
  try {
    await api.forceReleaseEnvLock(lock.env_key)
    notice.value = `已强制释放环境锁「${lock.env_key}」，排队任务将自动继续获取。`
    await loadRuns(false)
  } catch (err) {
    error.value = err instanceof Error ? err.message : '强制释放环境锁失败'
  } finally {
    releasingEnvLockKey.value = ''
  }
}

function pickDecisionOption(decId: string, opt: string) {
  decisionDrafts.value[decId] = opt
}

async function submitDecisionAnswer(dec: AutoRunDecision) {
  const answer = (decisionDrafts.value[dec.id] || '').trim()
  if (!answer) {
    error.value = `请先填写对 ${dec.short_code} 的决策内容或点击备选项`
    return
  }
  decisionBusyId.value = dec.id
  error.value = ''
  notice.value = ''
  try {
    await api.answerRunnerDecision(dec.id, { answer, cancel: false })
    delete decisionDrafts.value[dec.id]
    notice.value = `已提交决策 ${dec.short_code}，工作流已重新入队并从断点续跑。`
    await loadRuns(false)
    if (selectedRunId.value === dec.run_id) {
      await selectRun(dec.run_id, false)
    }
    emit('changed')
  } catch (err) {
    error.value = err instanceof Error ? err.message : '提交决策失败'
  } finally {
    decisionBusyId.value = ''
  }
}

async function cancelDecisionTask(dec: AutoRunDecision) {
  const ok = await askConfirm({
    title: `取消待决策任务（${dec.short_code}）`,
    message: `确认取消任务「${dec.task_title || dec.task_id}」的本次挂起工作流？`,
    confirmText: '确认取消',
    danger: true,
  })
  if (!ok) return
  decisionBusyId.value = dec.id
  error.value = ''
  notice.value = ''
  try {
    await api.answerRunnerDecision(dec.id, { answer: '用户在 Web 控制台取消', cancel: true })
    delete decisionDrafts.value[dec.id]
    notice.value = `已取消待决策问题 ${dec.short_code} 及其工作流。`
    await loadRuns(false)
    emit('changed')
  } catch (err) {
    error.value = err instanceof Error ? err.message : '取消失败'
  } finally {
    decisionBusyId.value = ''
  }
}

async function flushDeferredNow() {
  flushingDecisions.value = true
  error.value = ''
  notice.value = ''
  try {
    const res = await api.flushDeferredDecisions(true)
    notice.value =
      res.flushed > 0
        ? `已将 ${res.flushed} 条静默留存问题汇总推送至机器人发送队列。`
        : '当前没有处于静默留存状态的待决策问题。'
    await loadRuns(false)
  } catch (err) {
    error.value = err instanceof Error ? err.message : '汇总推送失败'
  } finally {
    flushingDecisions.value = false
  }
}

async function selectRun(id: string, silent = false) {
  selectedExternalRunId.value = ''
  const switched = selectedRunId.value !== id
  selectedRunId.value = id
  if (switched) {
    userOverrideStage.value = false
    expandedStage.value = ''
  }
  if (!silent) detailLoading.value = true
  try {
    const det = await api.getAutoRun(id)
    selectedDetail.value = det
    const runningStage = (det.stages || []).find((s) => s.status === 'running')
    if (runningStage && !userOverrideStage.value) {
      expandedStage.value = runningStage.stage
    }
    if (runningStage && expandedStage.value === runningStage.stage) {
      void nextTick(() => {
        const el = document.querySelector('.stage-log-live') as HTMLElement | null
        if (el) {
          const nearBottom = el.scrollHeight - el.scrollTop - el.clientHeight < 120
          if (switched || nearBottom) {
            el.scrollTop = el.scrollHeight
          }
        }
      })
    }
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
  const f = enqFlow.value
  const isCustom = enqFlowMode.value === 'custom'
  if (isCustom && !f.steps.some((s) => s.enabled)) {
    error.value = '请至少保留 1 个启用步骤'
    return
  }
  if (!isCustom && f.stages.length === 0) {
    error.value = '请至少启用 1 个执行阶段'
    return
  }
  if (enqNeedsTargetEnv.value && !enq.value.target_env.trim()) {
    error.value = '当前流程包含需要环境锁的步骤，请填写「目标环境」（如测试机 IP 或环境标识）'
    return
  }
  enqueueBusy.value = true
  error.value = ''
  notice.value = ''
  try {
    const cleanRepos = enqRepos.value
      .map((rt) => ({
        repo_name: (rt.repo_name || '').trim() || repoBaseName(rt.repo_path),
        repo_path: (rt.repo_path || '').trim(),
        base_branch: (rt.base_branch || '').trim(),
      }))
      .filter((rt) => rt.repo_path)
    const payload: Record<string, unknown> = {
      task_id: enq.value.task_id,
      template_id: enq.value.template_id || '',
      runner_id: enq.value.runner_id,
      execution_mode: enq.value.execution_mode,
      workstation_id: enq.value.workstation_id,
      repo_path: cleanRepos[0]?.repo_path || enq.value.repo_path.trim(),
      base_branch: cleanRepos[0]?.base_branch || enq.value.base_branch.trim(),
      schedule_mode: enq.value.schedule_mode,
      schedule_window: enq.value.schedule_mode === 'window' ? enq.value.schedule_window.trim() : '',
      scheduled_at: enq.value.schedule_mode === 'scheduled' ? toRFC3339Local(enq.value.scheduled_at) : '',
      delivery_policy: f.delivery_policy || 'local_branch_only',
      depends_on_run_id: enq.value.depends_on_run_id || '',
      trigger_on: enq.value.depends_on_run_id ? enq.value.trigger_on || 'succeeded' : '',
      contract: {
        goal: enq.value.goal.trim(),
        target_env: enq.value.target_env.trim(),
        description: enq.value.description.trim(),
        acceptance_criteria: enq.value.acceptance_criteria.trim(),
        reference_anchors: splitLines(enq.value.reference_anchors),
        issue_refs: enqIssueRefs.value.map((x) => ({ ...x })),
        knowledge_refs: enqKnowledgeRefs.value.map((x) => ({ ...x })),
        attachment_ids: enqAttachments.value.map((a) => a.id),
        repos: cleanRepos,
        workspace_mode: f.workspace_mode || 'worktree',
        stages: isCustom ? [] : [...f.stages],
        steps: isCustom ? buildNormalizedSteps(f.steps) : [],
        edges: isCustom ? (f.edges || []).map((e) => ({ ...e })) : [],
        step_execution_mode: f.step_execution_mode || 'per_step',
        prompt_template: f.prompt_template,
        allowed_paths: splitLines(f.allowed_paths),
        forbidden_paths: splitLines(f.forbidden_paths),
        max_diff_files: Number(f.max_diff_files) || 0,
        max_diff_lines: Number(f.max_diff_lines) || 0,
        verify_commands: splitLines(f.verify_commands),
        reproduce_command: f.reproduce_command.trim(),
        max_fix_rounds: Number(f.max_fix_rounds) || 0,
        timeout_sec: Number(f.timeout_sec) || 1800,
      },
    }
    if (editingRunId.value) {
      const updated = await api.updateAutoRun(editingRunId.value, payload)
      notice.value = `已保存任务 ${updated.run.id} 的修改并重置为排队中（调度：${scheduleLabel(updated.run.schedule_mode)}）`
      closeEnqueueForm()
      await loadRuns(false)
      await selectRun(updated.run.id)
      emit('changed')
    } else if (splitByIssue.value && enqIssueRefs.value.length > 1) {
      ;(payload.contract as Record<string, unknown>).batch_mode = batchMode.value
      const res = await api.enqueueAutoRunBatch(payload)
      const modeText = batchMode.value === 'parallel' ? '并发' : '串行'
      notice.value = `已按工单批量拆分入队 ${res.runs.length} 条独立任务（批次 ${res.batch_id} · ${modeText} · 调度：${scheduleLabel(enq.value.schedule_mode)}）`
      enq.value.acceptance_criteria = ''
      enq.value.reference_anchors = ''
      closeEnqueueForm()
      await loadRuns(false)
      if (res.runs.length > 0) {
        await selectRun(res.runs[0].run.id)
      }
      emit('changed')
    } else {
      const created = await api.enqueueAutoRun(payload)
      notice.value = `已提交任务：${created.run.id}（调度：${scheduleLabel(created.run.schedule_mode)}）`
      enq.value.acceptance_criteria = ''
      enq.value.reference_anchors = ''
      closeEnqueueForm()
      await loadRuns(false)
      await selectRun(created.run.id)
      emit('changed')
    }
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

const deletingRunId = ref('')
const batchDeleteBusy = ref(false)

async function deleteRun(run: AutoRun) {
  const ok = await askConfirm({
    title: '删除自动化任务记录',
    message: `确认永久删除任务记录「${runDisplayTitle(run)}」（${run.id}）？\n若存在未清理的临时 Worktree 目录将自动清理；本地 Git 分支、已有提交与任务台账历史进展均会保留。`,
    confirmText: '确认删除',
    danger: true,
  })
  if (!ok) return
  deletingRunId.value = run.id
  error.value = ''
  notice.value = ''
  try {
    await api.deleteAutoRun(run.id)
    if (selectedRunId.value === run.id) {
      selectedRunId.value = ''
      selectedDetail.value = null
    }
    notice.value = `已删除自动化任务记录 ${run.id}`
    await loadRuns(false)
    api.getRunnerMetrics(metricsWindowDays.value).then((m) => (runnerMetrics.value = m)).catch(() => {})
    emit('changed')
  } catch (err) {
    error.value = err instanceof Error ? err.message : '删除失败'
  } finally {
    deletingRunId.value = ''
  }
}

async function deleteBatchRuns(batchId: string, totalCount: number) {
  const ok = await askConfirm({
    title: '整批删除自动化任务记录',
    message: `确认永久删除批次 ${batchId} 下的全部 ${totalCount} 条任务记录？\n未清理的临时 Worktree 目录将自动清理；本地 Git 分支、已有提交与任务台账历史进展均会保留。`,
    confirmText: `确认删除整批 (${totalCount})`,
    danger: true,
  })
  if (!ok) return
  batchDeleteBusy.value = true
  error.value = ''
  notice.value = ''
  try {
    const res = await api.deleteAutoRunBatch(batchId)
    if (selectedDetail.value?.run.contract?.batch_id === batchId) {
      selectedRunId.value = ''
      selectedDetail.value = null
    }
    notice.value = `已整批删除 ${res.deleted} 条自动化任务记录`
    await loadRuns(false)
    api.getRunnerMetrics(metricsWindowDays.value).then((m) => (runnerMetrics.value = m)).catch(() => {})
    emit('changed')
  } catch (err) {
    error.value = err instanceof Error ? err.message : '整批删除失败'
  } finally {
    batchDeleteBusy.value = false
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

const sameBatchQueuedCount = computed(() => {
  const bid = selectedDetail.value?.run.contract?.batch_id
  if (!bid) return 0
  return runs.value.filter((r) => r.contract?.batch_id === bid && r.status === 'queued').length
})

const collapsedBatches = ref<Record<string, boolean>>({})
const copiedPath = ref(false)
const showRawOutputMD = ref(false)
const expandFinalResult = ref(true)
const stepRawMode = ref<Record<string, boolean>>({})
const brokenGalleryPaths = ref<Record<string, boolean>>({})

interface RunResultImageItem {
  label: string
  rawPath: string
  url: string
}

interface RunFileDirEntry {
  name: string
  rel_path: string
  kind: 'dir' | 'file'
  size: number
}

interface RunFilePreviewState {
  open: boolean
  kind: 'image' | 'text' | 'dir'
  title: string
  rawPath: string
  relPath: string
  openURL: string
  downloadURL: string
  loading: boolean
  error: string
  lines: string[]
  entries: RunFileDirEntry[]
  history: Array<{ rawPath: string; title: string }>
  targetLine: number
  truncated: boolean
  galleryIndex: number
}

const filePreview = ref<RunFilePreviewState>({
  open: false,
  kind: 'image',
  title: '',
  rawPath: '',
  relPath: '',
  openURL: '',
  downloadURL: '',
  loading: false,
  error: '',
  lines: [],
  entries: [],
  history: [],
  targetLine: 0,
  truncated: false,
  galleryIndex: -1,
})

function isExternalHref(href: string): boolean {
  return /^(https?:\/\/|mailto:|tel:|data:|blob:|#)/i.test(href.trim())
}

function stripLineAnchor(rawPath: string): { cleanPath: string; line: number } {
  const s = rawPath.trim().replace(/^file:\/\//i, '')
  const m = s.match(/^(.*?)(?:#L(\d+)(?:-L?\d+)?|:(\d+)(?::\d+)?)$/)
  if (m && m[1]) {
    const line = Number(m[2] || m[3] || 0)
    return { cleanPath: m[1], line: Number.isFinite(line) ? line : 0 }
  }
  return { cleanPath: s, line: 0 }
}

function isImagePath(rawPath: string): boolean {
  const { cleanPath } = stripLineAnchor(rawPath)
  return /\.(png|jpe?g|webp|gif|svg|bmp|ico)$/i.test(cleanPath)
}

function renderMarkdown(raw?: string): string {
  const txt = (raw || '').trim()
  if (!txt) return ''
  const parsed = marked.parse(txt, { gfm: true, breaks: true, async: false }) as string
  const safe = DOMPurify.sanitize(parsed, { ADD_ATTR: ['target', 'rel'] })
  const runId = selectedDetail.value?.run.id || ''
  if (!runId || typeof DOMParser === 'undefined') return safe

  const dom = new DOMParser().parseFromString(`<div>${safe}</div>`, 'text/html')
  const root = dom.body.firstElementChild as HTMLElement | null
  if (!root) return safe

  root.querySelectorAll('a').forEach((a) => {
    const href = (a.getAttribute('href') || '').trim()
    if (!href) return
    if (isExternalHref(href)) {
      if (/^https?:\/\//i.test(href)) {
        a.setAttribute('target', '_blank')
        a.setAttribute('rel', 'noopener noreferrer')
      }
      return
    }
    a.setAttribute('data-run-file-path', href)
    a.setAttribute('href', runFileAccessURL(runId, href))
    a.setAttribute('target', '_blank')
    a.setAttribute('rel', 'noopener noreferrer')
    a.classList.add('run-file-link')
    if (isImagePath(href)) {
      a.classList.add('run-file-image')
    }
  })

  root.querySelectorAll('img').forEach((img) => {
    const src = (img.getAttribute('src') || '').trim()
    if (!src || isExternalHref(src)) return
    img.setAttribute('data-run-file-path', src)
    img.setAttribute('src', runFileAccessURL(runId, src))
    img.classList.add('run-inline-img')
  })

  return root.innerHTML
}

const resultImageGallery = computed<RunResultImageItem[]>(() => {
  const run = selectedDetail.value?.run
  if (!run?.id) return []
  const combined = `${run.output_md || ''}\n${run.review_md || ''}`
  if (!combined.trim()) return []
  const re = /!?\[([^\]]*)\]\(([^)\s]+)(?:\s+"[^"]*")?\)/g
  const seen = new Set<string>()
  const out: RunResultImageItem[] = []
  let m: RegExpExecArray | null
  while ((m = re.exec(combined)) !== null) {
    const label = (m[1] || '').trim()
    const rawPath = (m[2] || '').trim()
    if (!rawPath || isExternalHref(rawPath) || !isImagePath(rawPath)) continue
    if (seen.has(rawPath)) continue
    seen.add(rawPath)
    const fallbackName = rawPath.split('/').pop() || rawPath
    out.push({
      label: label || fallbackName,
      rawPath,
      url: runFileAccessURL(run.id, rawPath),
    })
  }
  return out
})

watch(
  () => selectedDetail.value?.run.id,
  () => {
    brokenGalleryPaths.value = {}
    closeRunFilePreview()
  },
)

function closeRunFilePreview() {
  filePreview.value.open = false
  filePreview.value.history = []
}

function formatRunFileSize(size: number): string {
  if (!Number.isFinite(size) || size < 0) return ''
  if (size < 1024) return `${size} B`
  if (size < 1024 * 1024) return `${(size / 1024).toFixed(1)} KB`
  return `${(size / (1024 * 1024)).toFixed(2)} MB`
}

async function openRunFilePreview(
  rawPath: string,
  titleHint = '',
  opts?: { pushHistory?: boolean; preserveHistory?: boolean },
) {
  const runId = selectedDetail.value?.run.id
  if (!runId || !rawPath) return
  const img = isImagePath(rawPath)
  const galleryIdx = img ? resultImageGallery.value.findIndex((item) => item.rawPath === rawPath) : -1
  const fallbackName = stripLineAnchor(rawPath).cleanPath.replace(/\/+$/, '').split('/').pop() || rawPath
  const openURL = runFileAccessURL(runId, rawPath, false)
  const downloadURL = runFileAccessURL(runId, rawPath, true)

  let nextHistory: Array<{ rawPath: string; title: string }> = []
  if (opts?.pushHistory && filePreview.value.open && filePreview.value.rawPath) {
    nextHistory = [
      ...filePreview.value.history,
      { rawPath: filePreview.value.rawPath, title: filePreview.value.title },
    ]
  } else if (opts?.preserveHistory) {
    nextHistory = [...filePreview.value.history]
  }

  filePreview.value = {
    open: true,
    kind: img ? 'image' : 'text',
    title: titleHint || fallbackName,
    rawPath,
    relPath: fallbackName,
    openURL,
    downloadURL,
    loading: !img,
    error: '',
    lines: [],
    entries: [],
    history: nextHistory,
    targetLine: stripLineAnchor(rawPath).line,
    truncated: false,
    galleryIndex: galleryIdx,
  }

  if (img) return

  try {
    const data = await api.getAutoRunFileText(runId, rawPath)
    filePreview.value.title = titleHint || data.filename || fallbackName
    filePreview.value.relPath = data.rel_path || data.filename || fallbackName
    if (data.is_dir) {
      filePreview.value.kind = 'dir'
      const rawEntries = Array.isArray(data.entries) ? [...data.entries] : []
      rawEntries.sort((a, b) => {
        if (a.kind !== b.kind) return a.kind === 'dir' ? -1 : 1
        return a.name.localeCompare(b.name)
      })
      filePreview.value.entries = rawEntries
      filePreview.value.lines = []
      filePreview.value.truncated = false
      filePreview.value.loading = false
      return
    }
    filePreview.value.lines = data.content ? data.content.split('\n') : []
    filePreview.value.targetLine = data.line || filePreview.value.targetLine
    filePreview.value.truncated = !!data.truncated
    filePreview.value.loading = false
    if (filePreview.value.targetLine > 0) {
      await nextTick()
      const lineEl = document.getElementById(`run-code-line-${filePreview.value.targetLine}`)
      lineEl?.scrollIntoView({ behavior: 'smooth', block: 'center' })
    }
  } catch (err) {
    filePreview.value.loading = false
    filePreview.value.error = err instanceof Error ? err.message : '读取文件失败'
  }
}

function goBackRunFilePreview() {
  if (!filePreview.value.history.length) return
  const next = [...filePreview.value.history]
  const prev = next.pop()
  filePreview.value.history = next
  if (prev) {
    void openRunFilePreview(prev.rawPath, prev.title, { preserveHistory: true })
  }
}

function stepGalleryPreview(delta: number) {
  const items = resultImageGallery.value
  if (items.length <= 1 || filePreview.value.galleryIndex < 0) return
  const nextIdx = (filePreview.value.galleryIndex + delta + items.length) % items.length
  const next = items[nextIdx]
  if (next) {
    void openRunFilePreview(next.rawPath, next.label)
  }
}

function onRunMarkdownClick(ev: MouseEvent) {
  if (ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey || ev.button !== 0) return
  const target = ev.target as HTMLElement | null
  if (!target) return

  const imgEl = target.closest('img[data-run-file-path]') as HTMLImageElement | null
  if (imgEl) {
    const p = imgEl.getAttribute('data-run-file-path') || ''
    if (p) {
      ev.preventDefault()
      void openRunFilePreview(p, imgEl.alt || '')
      return
    }
  }

  const linkEl = target.closest('a[data-run-file-path]') as HTMLAnchorElement | null
  if (linkEl) {
    const p = linkEl.getAttribute('data-run-file-path') || ''
    if (p) {
      ev.preventDefault()
      void openRunFilePreview(p, (linkEl.textContent || '').trim())
    }
  }
}

function onPreviewKeydown(ev: KeyboardEvent) {
  if (!filePreview.value.open) return
  if (ev.key === 'Escape') {
    closeRunFilePreview()
  } else if (filePreview.value.kind === 'image' && ev.key === 'ArrowLeft') {
    stepGalleryPreview(-1)
  } else if (filePreview.value.kind === 'image' && ev.key === 'ArrowRight') {
    stepGalleryPreview(1)
  }
}

onMounted(() => {
  window.addEventListener('keydown', onPreviewKeydown)
})
onUnmounted(() => {
  window.removeEventListener('keydown', onPreviewKeydown)
})

function formatDurationShort(startRaw?: string, endRaw?: string): string {
  if (!startRaw || !endRaw) return ''
  const s = new Date(startRaw).getTime()
  const e = new Date(endRaw).getTime()
  if (Number.isNaN(s) || Number.isNaN(e) || e < s) return ''
  const sec = Math.round((e - s) / 1000)
  if (sec < 60) return `${sec}s`
  const m = Math.floor(sec / 60)
  const r = sec % 60
  if (m < 60) return `${m}m ${String(r).padStart(2, '0')}s`
  const h = Math.floor(m / 60)
  return `${h}h ${String(m % 60).padStart(2, '0')}m`
}

interface DisplayStepCard {
  key: string
  seq: number
  title: string
  status: string
  summary: string
  detailText: string
  duration: string
  isLive: boolean
  isRawLogOnly: boolean
}

function firstSummaryLineFromMD(body: string): string {
  for (const raw of body.split('\n')) {
    const s = raw.trim()
    if (!s || s.startsWith('```') || s.startsWith('---')) continue
    const clean = s.replace(/^[#>*•\-\s]+/, '').trim()
    if (clean) return clean.length > 140 ? clean.slice(0, 140) + '…' : clean
  }
  return ''
}

function parseLegacyNumberedStepsFromMD(
  md: string,
  fallbackStatus: string,
  configuredSteps?: WorkflowStep[],
): DisplayStepCard[] {
  const stepNameByNum = new Map<number, string>()
  if (configuredSteps && configuredSteps.length > 0) {
    let seq = 0
    for (const st of configuredSteps) {
      if (!st.enabled) continue
      const k = (st.kind || '').toLowerCase()
      if (k === 'scope_guard' || k === 'llm_review' || k === 'deliver') continue
      seq++
      if (st.name?.trim()) stepNameByNum.set(seq, st.name.trim())
    }
  }

  const lines = md.split('\n')
  let inFence = false
  const sections: { num: number; endNum: number; title: string; isBullet: boolean; lines: string[] }[] = []
  let cur: { num: number; endNum: number; title: string; isBullet: boolean; lines: string[] } | null = null
  const bulletRe = /^[-*•]\s*(?:\*\*)?步骤\s*(\d+)(?:\s*[-–—~到至]\s*(\d+))?(?:\*\*)?\s*[:：\-—]?\s*(.*)$/

  for (let i = 0; i < lines.length; i++) {
    const line = lines[i]
    const trimmed = line.trim()
    if (trimmed.startsWith('```')) {
      inFence = !inFence
    }
    if (!inFence) {
      const mHead = line.match(/^\s*#{1,4}\s*(?:步骤\s*)?(\d+)\s*[.、:：\-—\s]+\s*(.+?)\s*$/)
      const mBold = !mHead ? line.match(/^\s*\*\*(?:步骤\s*)?(\d+)\s*[.、:：\-—\s]+(.+?)\*\*\s*$/) : null
      const mBullet = !mHead && !mBold ? line.match(bulletRe) : null
      const prevBlank = i === 0 || lines[i - 1].trim() === ''
      const mPlain =
        !mHead && !mBold && !mBullet && prevBlank ? line.match(/^\s*(\d+)\s*[.、]\s+([^\n]{1,60})\s*$/) : null

      if (mBullet) {
        if (cur) sections.push(cur)
        const n1 = Number(mBullet[1])
        const n2 = mBullet[2] ? Math.max(n1, Number(mBullet[2])) : n1
        const rest = (mBullet[3] || '').trim()
        const cfgTitle =
          n2 > n1
            ? [stepNameByNum.get(n1), stepNameByNum.get(n2)].filter(Boolean).join(' / ') || `步骤 ${n1}–${n2}`
            : stepNameByNum.get(n1) || `步骤 ${n1}`
        cur = {
          num: n1,
          endNum: n2,
          title: cfgTitle,
          isBullet: true,
          lines: rest ? [rest] : [],
        }
        continue
      }
      const m = mHead || mBold || mPlain
      if (m) {
        if (cur) sections.push(cur)
        const n = Number(m[1])
        cur = { num: n, endNum: n, title: m[2].trim(), isBullet: false, lines: [] }
        continue
      }
    }
    if (cur) {
      if (cur.isBullet && trimmed === '' && cur.lines.length > 0) {
        let nextNonEmpty = ''
        for (let j = i + 1; j < lines.length; j++) {
          if (lines[j].trim() !== '') {
            nextNonEmpty = lines[j]
            break
          }
        }
        if (
          nextNonEmpty &&
          !nextNonEmpty.startsWith(' ') &&
          !nextNonEmpty.startsWith('\t') &&
          !bulletRe.test(nextNonEmpty)
        ) {
          sections.push(cur)
          cur = null
          continue
        }
      }
      cur.lines.push(line)
    }
  }
  if (cur) sections.push(cur)
  if (sections.length < 2) return []

  return sections.map((sec, idx) => {
    // Dedent nested bullet lines cleanly so Markdown renders nicely
    const body = sec.lines
      .map((l) => (sec.isBullet && l.startsWith('  ') ? l.slice(2) : l))
      .join('\n')
      .trim()
    return {
      key: `parsed-step-${sec.num}-${idx}`,
      seq: sec.num,
      title: sec.endNum > sec.num ? `步骤 ${sec.num}–${sec.endNum} · ${sec.title}` : sec.title,
      status: fallbackStatus,
      summary: firstSummaryLineFromMD(body) || sec.title,
      detailText: body,
      duration: '',
      isLive: false,
      isRawLogOnly: false,
    }
  })
}

const finalConclusionLead = computed(() => {
  const md = (selectedDetail.value?.run.output_md || '').trim()
  if (!md) return ''
  const lines = md.split('\n')
  const lead: string[] = []
  for (const line of lines) {
    const t = line.trim()
    if (!t) {
      if (lead.length > 0) break
      continue
    }
    if (/^(#{1,4}\s|\d+[.、]\s|\*\*步骤)/.test(t)) break
    lead.push(t.replace(/^[#>*\s]+/, '').trim())
    if (lead.length >= 2) break
  }
  return lead.join(' ')
})

const displayStepCards = computed<DisplayStepCard[]>(() => {
  const det = selectedDetail.value
  if (!det) return []
  const stages = det.stages || []
  // Historical single_session fallback: parse numbered sections from output_md when backend recorded only 1 collapsed row
  if (
    stages.length === 1 &&
    stages[0].stage.includes('单次会话') &&
    stages[0].status !== 'running' &&
    det.run.output_md
  ) {
    const parsed = parseLegacyNumberedStepsFromMD(
      det.run.output_md,
      stages[0].status === 'failed' ? 'failed' : 'passed',
      det.run.contract?.steps,
    )
    if (parsed.length >= 2) {
      return parsed
    }
  }
  return stages.map((st) => {
    const cleanTitle = stageLabel(st.stage).replace(/^\d+\.\s*/, '')
    const isLive = st.status === 'running'
    const looksRawCLI =
      isLive ||
      (st.output_log || '').includes('\nexec\n') ||
      (st.output_log || '').startsWith('warning: failed to parse hooks')
    return {
      key: st.stage,
      seq: st.seq,
      title: cleanTitle,
      status: st.status,
      summary: st.summary || (st.status === 'pending' ? '等待前序步骤完成' : ''),
      detailText: st.output_log || '',
      duration: formatDurationShort(st.started_at, st.finished_at),
      isLive,
      isRawLogOnly: looksRawCLI,
    }
  })
})

const stepProgressStats = computed(() => {
  const list = displayStepCards.value
  const total = list.length
  let passed = 0
  let runningSeq = 0
  let failed = 0
  let waiting = 0
  for (const s of list) {
    if (s.status === 'passed' || s.status === 'skipped') passed++
    else if (s.status === 'running') runningSeq = s.seq
    else if (s.status === 'failed') failed++
    else if (s.status === 'waiting_input') waiting++
  }
  return { total, passed, runningSeq, failed, waiting }
})

function stepIcon(status: string): string {
  switch (status) {
    case 'passed':
      return '✓'
    case 'failed':
      return '✕'
    case 'running':
      return '●'
    case 'waiting_input':
      return '⏸'
    case 'skipped':
      return '–'
    default:
      return '○'
  }
}

function toggleStepRawMode(key: string) {
  stepRawMode.value[key] = !stepRawMode.value[key]
}

type BatchCounts = {
  succeeded: number
  running: number
  waiting: number
  failed: number
  needsReview: number
  queued: number
  canceled: number
  total: number
}

type QueueEntry =
  | {
      kind: 'batch'
      batchId: string
      title: string
      mode: 'serial' | 'parallel'
      runs: AutoRun[]
      queuedCount: number
      isActive: boolean
      counts: BatchCounts
      statusLabel: string
      statusClass: string
      summaryText: string
      createdAt: string
    }
  | {
      kind: 'single'
      run: AutoRun
      sortTime: number
    }
  | {
      kind: 'external'
      extRun: ExternalRun
      sortTime: number
    }

function resolveBatchTitle(list: AutoRun[]): string {
  for (const r of list) {
    const bt = (r.contract?.batch_title || '').trim()
    if (bt && !bt.includes('{issue_key}') && !bt.includes('{issue_title}')) {
      return bt
    }
  }
  const first = list[0]
  if (!first) return '批量执行任务'
  const rawGoal = (first.contract?.goal || '').trim()
  if (rawGoal) {
    const stripped = rawGoal.replace(/^\[[^\]]+\]\s*/, '').trim()
    if (stripped) return stripped
  }
  return first.task_title?.trim() || first.id
}

function resolveBatchChildMeta(r: AutoRun): { key: string; title: string } {
  const ir = r.contract?.issue_refs?.[0]
  if (ir?.key) {
    return {
      key: ir.key.trim(),
      title: (ir.title || '').trim() || runDisplayTitle(r),
    }
  }
  return {
    key: '',
    title: runDisplayTitle(r),
  }
}

function aggregateBatchStatus(list: AutoRun[]): { label: string; cssClass: string } {
  let waiting = 0
  let running = 0
  let queued = 0
  let succeeded = 0
  let needsReview = 0
  let failed = 0
  let canceled = 0
  for (const r of list) {
    switch (r.status) {
      case 'waiting_input':
        waiting++
        break
      case 'running':
      case 'claimed':
        running++
        break
      case 'queued':
        queued++
        break
      case 'succeeded':
        succeeded++
        break
      case 'needs_review':
        needsReview++
        break
      case 'failed':
        failed++
        break
      case 'canceled':
        canceled++
        break
    }
  }
  const total = list.length
  if (waiting > 0) return { label: '待人工决策', cssClass: 'st-warn' }
  if (running > 0) return { label: '执行中', cssClass: 'st-run' }
  if (queued === total) return { label: '排队中', cssClass: 'st-muted' }
  if (succeeded === total) return { label: '已通过', cssClass: 'st-ok' }
  if (canceled === total) return { label: '已取消', cssClass: 'st-muted' }
  if (failed > 0 && succeeded === 0 && needsReview === 0 && queued === 0) {
    return { label: '已熔断', cssClass: 'st-err' }
  }
  if (failed > 0 || (succeeded > 0 && (canceled > 0 || queued > 0))) {
    return { label: '部分完成', cssClass: 'st-warn' }
  }
  if (needsReview > 0) return { label: '待人工复核', cssClass: 'st-warn' }
  if (queued > 0) return { label: '排队中', cssClass: 'st-muted' }
  return { label: '已取消', cssClass: 'st-muted' }
}

function summarizeBatchRuns(list: AutoRun[], mode: 'serial' | 'parallel'): string {
  const counts: Record<string, number> = {}
  for (const r of list) {
    const k = r.status === 'claimed' ? 'running' : r.status
    counts[k] = (counts[k] || 0) + 1
  }
  const order: [string, string][] = [
    ['running', '执行中'],
    ['waiting_input', '待决策'],
    ['queued', '排队'],
    ['succeeded', '通过'],
    ['needs_review', '待复核'],
    ['failed', '熔断'],
    ['canceled', '取消'],
  ]
  const parts: string[] = [mode === 'parallel' ? '并发' : '串行', `共 ${list.length} 项`]
  for (const [k, label] of order) {
    if (counts[k]) parts.push(`${counts[k]} ${label}`)
  }
  return parts.join(' · ')
}

function countBatchRuns(list: AutoRun[]): BatchCounts {
  const c: BatchCounts = {
    succeeded: 0,
    running: 0,
    waiting: 0,
    failed: 0,
    needsReview: 0,
    queued: 0,
    canceled: 0,
    total: list.length,
  }
  for (const r of list) {
    switch (r.status) {
      case 'succeeded':
        c.succeeded++
        break
      case 'running':
      case 'claimed':
        c.running++
        break
      case 'waiting_input':
        c.waiting++
        break
      case 'failed':
        c.failed++
        break
      case 'needs_review':
        c.needsReview++
        break
      case 'queued':
        c.queued++
        break
      case 'canceled':
        c.canceled++
        break
    }
  }
  return c
}

const groupedRunQueue = computed<QueueEntry[]>(() => {
  const entries: QueueEntry[] = []
  const parseTs = (raw?: string): number => {
    if (!raw) return 0
    const ms = Date.parse(raw)
    return Number.isNaN(ms) ? 0 : ms
  }
  if (sourceFilter.value !== 'external') {
    const batchMap = new Map<string, Extract<QueueEntry, { kind: 'batch' }>>()
    for (const r of runs.value) {
      const bid = (r.contract?.batch_id || '').trim()
      if (!bid) {
        entries.push({ kind: 'single', run: r, sortTime: parseTs(r.started_at || r.created_at) })
        continue
      }
      let grp = batchMap.get(bid)
      if (!grp) {
        grp = {
          kind: 'batch',
          batchId: bid,
          title: '',
          mode: r.contract?.batch_mode === 'parallel' ? 'parallel' : 'serial',
          runs: [],
          queuedCount: 0,
          isActive: false,
          counts: {
            succeeded: 0,
            running: 0,
            waiting: 0,
            failed: 0,
            needsReview: 0,
            queued: 0,
            canceled: 0,
            total: 0,
          },
          statusLabel: '',
          statusClass: 'st-muted',
          summaryText: '',
          createdAt: r.created_at,
        }
        batchMap.set(bid, grp)
        entries.push(grp)
      }
      grp.runs.push(r)
      if (r.status === 'queued') grp.queuedCount++
    }
    for (const grp of batchMap.values()) {
      grp.title = resolveBatchTitle(grp.runs)
      grp.counts = countBatchRuns(grp.runs)
      grp.isActive = grp.counts.running > 0 || grp.counts.waiting > 0 || grp.counts.queued > 0
      const agg = aggregateBatchStatus(grp.runs)
      grp.statusLabel = agg.label
      grp.statusClass = agg.cssClass
      grp.summaryText = summarizeBatchRuns(grp.runs, grp.mode)
    }
  }
  if (sourceFilter.value !== 'local') {
    for (const er of externalRuns.value) {
      entries.push({
        kind: 'external',
        extRun: er,
        sortTime: parseTs(er.started_at || er.completed_at || er.synced_at || er.created_at),
      })
    }
  }
  const entryTs = (e: QueueEntry): number => {
    if (e.kind === 'batch') return parseTs(e.createdAt)
    return e.sortTime
  }
  entries.sort((a, b) => entryTs(b) - entryTs(a))
  return entries
})

function batchContainsSelected(entry: Extract<QueueEntry, { kind: 'batch' }>): boolean {
  return entry.runs.some((r) => r.id === selectedRunId.value)
}

function isBatchCollapsed(entry: Extract<QueueEntry, { kind: 'batch' }>): boolean {
  const manual = collapsedBatches.value[entry.batchId]
  if (manual !== undefined) return manual
  if (batchContainsSelected(entry)) return false
  return !entry.isActive
}

function toggleBatchCollapse(entry: Extract<QueueEntry, { kind: 'batch' }>) {
  collapsedBatches.value[entry.batchId] = !isBatchCollapsed(entry)
}

function statusDotClass(status: string): string {
  switch (status) {
    case 'running':
    case 'claimed':
      return 'dot-run'
    case 'succeeded':
      return 'dot-ok'
    case 'waiting_input':
    case 'needs_review':
      return 'dot-warn'
    case 'failed':
      return 'dot-err'
    default:
      return 'dot-muted'
  }
}

function repoWorkBranches(rt: RunRepoTarget): string[] {
  const seen = new Set<string>()
  const out: string[] = []
  const add = (b?: string) => {
    const s = (b || '').trim()
    if (s && s !== 'HEAD' && !seen.has(s)) {
      seen.add(s)
      out.push(s)
    }
  }
  for (const b of rt.work_branches || []) add(b)
  add(rt.work_branch)
  return out
}

interface RepoBranchDisplayRow {
  repoName: string
  branch: string
  commitSha: string
  diffSummary: string
}

function repoBranchRows(rt: RunRepoTarget): RepoBranchDisplayRow[] {
  if (rt.branch_results && rt.branch_results.length > 0) {
    return rt.branch_results.map((br) => ({
      repoName: rt.repo_name,
      branch: br.branch,
      commitSha: br.commit_sha || '',
      diffSummary: br.diff_summary || '',
    }))
  }
  const branches = repoWorkBranches(rt)
  if (branches.length > 0) {
    return branches.map((b, idx) => ({
      repoName: rt.repo_name,
      branch: b,
      commitSha: idx === 0 ? rt.commit_sha || '' : '',
      diffSummary: idx === 0 ? rt.diff_summary || '' : '',
    }))
  }
  return []
}

const selectedRunBranchRows = computed<RepoBranchDisplayRow[]>(() => {
  const run = selectedDetail.value?.run
  if (!run) return []
  const rows: RepoBranchDisplayRow[] = []
  const seen = new Set<string>()
  for (const rt of run.contract?.repos || []) {
    for (const row of repoBranchRows(rt)) {
      const k = `${row.repoName}::${row.branch}`
      if (!seen.has(k)) {
        seen.add(k)
        rows.push(row)
      }
    }
  }
  if (rows.length === 0 && run.work_branch && run.work_branch !== 'HEAD') {
    rows.push({
      repoName: '',
      branch: run.work_branch,
      commitSha: run.commit_sha || '',
      diffSummary: run.diff_summary || '',
    })
  }
  return rows
})

async function copyWorktreePath(pathStr: string) {
  if (!pathStr) return
  try {
    await navigator.clipboard.writeText(pathStr)
    copiedPath.value = true
    setTimeout(() => {
      copiedPath.value = false
    }, 1500)
  } catch {
    notice.value = `路径：${pathStr}`
  }
}

async function cancelBatchQueued(batchId: string, countOverride?: number) {
  const count = countOverride ?? runs.value.filter((r) => r.contract?.batch_id === batchId && r.status === 'queued').length
  const ok = await askConfirm({
    title: '取消同批次排队任务',
    message: `确认取消批次 ${batchId} 中所有尚未开始的排队任务（共 ${count} 条）？正在执行或已完成的任务不受影响。`,
    confirmText: '确认取消剩余排队',
    danger: true,
  })
  if (!ok) return
  batchCancelBusy.value = true
  error.value = ''
  try {
    const res = await api.cancelAutoRunBatch(batchId)
    notice.value = `已取消批次 ${batchId} 中的 ${res.canceled} 条排队任务。`
    await loadRuns(false)
    emit('changed')
  } catch (err) {
    error.value = err instanceof Error ? err.message : '批量取消失败'
  } finally {
    batchCancelBusy.value = false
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

function cloneSteps(steps?: WorkflowStep[]): WorkflowStep[] {
  return (steps || []).map((s) => ({
    ...s,
    commands: [...(s.commands || [])],
  }))
}

function openEditTemplate(t: WorkflowTemplate) {
  isCreatingTemplate.value = false
  editingTemplateId.value = t.id
  tplForm.value = {
    id: t.id,
    name: t.name,
    description: t.description,
    workspace_mode: t.workspace_mode,
    stages: [...(t.stages || [])],
    steps: cloneSteps(t.steps),
    edges: (t.edges || []).map((e) => ({ ...e })),
    step_execution_mode: t.step_execution_mode || 'per_step',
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
    steps: [
      {
        id: 'step-1',
        name: '步骤 1',
        kind: 'agent_prompt',
        prompt: '',
        commands: [],
        on_failure: 'abort',
        enabled: true,
      },
    ],
    edges: [],
    step_execution_mode: 'per_step',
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

const editingTemplateBuiltin = computed(() => {
  if (isCreatingTemplate.value || !editingTemplateId.value) return false
  return Boolean(templates.value.find((t) => t.id === editingTemplateId.value)?.builtin)
})

async function saveTemplate() {
  tplBusy.value = true
  error.value = ''
  notice.value = ''
  try {
    const cleanSteps = (tplForm.value.steps || []).map((st, idx) => ({
      ...st,
      id: (st.id || '').trim() || `step-${idx + 1}`,
      name: (st.name || '').trim() || `步骤 ${idx + 1}`,
      prompt: (st.prompt || '').trim(),
      commands: (st.commands || []).map((c) => c.trim()).filter(Boolean),
    }))
    const payload = {
      id: tplForm.value.id.trim(),
      name: tplForm.value.name.trim(),
      description: tplForm.value.description.trim(),
      workspace_mode: tplForm.value.workspace_mode,
      stages: tplForm.value.stages,
      steps: cleanSteps,
      edges: (tplForm.value.edges || []).map((e) => ({ ...e })),
      step_execution_mode: tplForm.value.step_execution_mode || 'per_step',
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
  const tpl = templates.value.find((x) => x.id === id)
  const ok = await askConfirm({
    title: '恢复模板默认配置',
    message: `确认将内置模板「${tpl?.name || id}」恢复为初始默认配置？你对该模板的个性化修改将被覆盖。`,
    confirmText: '恢复默认',
    danger: true,
  })
  if (!ok) return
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
  const tpl = templates.value.find((x) => x.id === id)
  const ok = await askConfirm({
    title: '删除自定义模板',
    message: `确认删除自定义工作流模板「${tpl?.name || id}」？此操作不可撤销。`,
    confirmText: '确认删除',
    danger: true,
  })
  if (!ok) return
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

// --- KB Template Sync & Contract Dispatch Modal ---
const syncingKBTemplates = ref(false)

async function syncKBTemplatesNow() {
  syncingKBTemplates.value = true
  error.value = ''
  try {
    const res = await api.syncKBWorkflowTemplates(true)
    const listRes = await api.listWorkflowTemplates()
    templates.value = listRes.templates || []
    const errSuffix = res.errors?.length ? `（告警 ${res.errors.length} 项：${res.errors[0]}）` : ''
    notice.value = `知识库模板同步完成：扫描 ${res.scanned}，已核验 ${res.verified_count}，草稿 ${res.draft_count}${errSuffix}`
  } catch (err) {
    error.value = err instanceof Error ? err.message : '从知识库同步模板失败'
  } finally {
    syncingKBTemplates.value = false
  }
}

const contractDispatchTpl = ref<WorkflowTemplate | null>(null)
const contractDispatchTarget = ref<'multica' | 'lagrangian_runner' | 'agent_direct'>('multica')
const contractInputs = ref<Record<string, any>>({})
const contractBatchEnabled = ref(false)
const contractBatchMode = ref<'parallel' | 'serial'>('parallel')
const contractBatchRows = ref<Record<string, any>[]>([])
const contractBatchQuickPaste = ref('')
const contractTitleOverride = ref('')
const contractTaskId = ref('')
const contractRunnerId = ref('')
const contractRepoPath = ref('')
const contractBaseBranch = ref('')
const contractScheduleMode = ref<'immediate' | 'scheduled' | 'window' | 'cron'>('immediate')
const contractScheduledAt = ref('')
const contractScheduleWindow = ref('23:00-07:00')
const contractCronExpr = ref('0 2 * * *')
const contractScheduleName = ref('')
const contractOverlapPolicy = ref<'skip_if_running' | 'allow'>('skip_if_running')
const contractOrchTargets = ref<OrchestratorConnectionTargets[]>([])

watch(contractScheduleMode, (mode) => {
  if (mode === 'scheduled' && !contractScheduledAt.value.trim()) {
    contractScheduledAt.value = defaultScheduledAtLocal()
  }
})
const contractOrchLoading = ref(false)
const contractOrchConnId = ref('')
const contractOrchWorkspace = ref('')
const contractOrchAgent = ref('')
const contractOrchProject = ref('')
const contractOrchParent = ref('')
const contractRendered = ref<RenderedWorkflowSpec | null>(null)
const contractIssues = ref<WorkflowValidationIssue[]>([])
const contractBusy = ref(false)
const contractResult = ref<{ msg: string; url?: string; links?: { label: string; url: string }[] }>({ msg: '' })

const contractSharedFilledFields = computed(() => {
  const filled = new Set<string>()
  const tpl = contractDispatchTpl.value
  for (const f of tpl?.contract_spec?.inputs || []) {
    if (f.type === 'boolean') continue
    const v = contractInputs.value[f.name]
    if (v !== undefined && v !== null && String(v).trim() !== '') {
      filled.add(f.name)
    }
  }
  return filled
})

const contractBatchPrimaryField = computed(() => {
  const inputs = contractDispatchTpl.value?.contract_spec?.inputs || []
  return (
    inputs.find((f) => f.required && f.type === 'string' && !contractSharedFilledFields.value.has(f.name)) ||
    inputs.find((f) => f.required && f.type === 'string') ||
    inputs.find((f) => f.type === 'string') ||
    null
  )
})

function makeEmptyBatchRow(tpl: WorkflowTemplate | null): Record<string, any> {
  const row: Record<string, any> = {}
  for (const f of tpl?.contract_spec?.inputs || []) {
    if (f.type !== 'boolean') {
      row[f.name] = ''
    }
  }
  return row
}

function toggleContractBatch(enabled: boolean) {
  contractBatchEnabled.value = enabled
  if (enabled && contractBatchRows.value.length === 0) {
    contractBatchRows.value = [makeEmptyBatchRow(contractDispatchTpl.value)]
  }
}

function addContractBatchRow() {
  contractBatchRows.value.push(makeEmptyBatchRow(contractDispatchTpl.value))
}

function removeContractBatchRow(idx: number) {
  if (contractBatchRows.value.length <= 1) return
  contractBatchRows.value.splice(idx, 1)
}

function applyBatchQuickPaste() {
  const primary = contractBatchPrimaryField.value
  if (!primary) return
  const lines = contractBatchQuickPaste.value
    .split(/[\r\n]+/)
    .map((s) => s.trim())
    .filter(Boolean)
  if (!lines.length) return
  const tpl = contractDispatchTpl.value
  const generated = lines.map((line) => {
    const row = makeEmptyBatchRow(tpl)
    row[primary.name] = line
    return row
  })
  const hasOnlyOneBlankRow =
    contractBatchRows.value.length === 1 &&
    Object.values(contractBatchRows.value[0]).every((v) => String(v || '').trim() === '')
  if (hasOnlyOneBlankRow) {
    contractBatchRows.value = generated
  } else {
    contractBatchRows.value.push(...generated)
  }
  contractBatchQuickPaste.value = ''
}

const activeOrchConn = computed(() =>
  contractOrchTargets.value.find((c) => c.connection_id === contractOrchConnId.value) ||
  contractOrchTargets.value[0] ||
  null,
)

const activeOrchWorkspace = computed(() => {
  const wsList = activeOrchConn.value?.workspaces || []
  if (!wsList.length) return null
  const q = contractOrchWorkspace.value.trim().toLowerCase()
  return (
    wsList.find(
      (w) =>
        w.workspace.name.toLowerCase() === q ||
        (w.workspace.slug || '').toLowerCase() === q ||
        w.workspace.id === contractOrchWorkspace.value,
    ) || wsList[0]
  )
})

async function openContractDispatch(tpl: WorkflowTemplate) {
  contractDispatchTpl.value = tpl
  contractRendered.value = null
  contractIssues.value = []
  contractResult.value = { msg: '' }
  contractBatchEnabled.value = false
  contractBatchMode.value = 'parallel'
  contractBatchRows.value = [makeEmptyBatchRow(tpl)]
  contractBatchQuickPaste.value = ''
  contractTitleOverride.value = ''
  contractTaskId.value = ''
  contractRepoPath.value = ''
  contractBaseBranch.value = ''
  contractScheduleMode.value = 'immediate'
  contractScheduledAt.value = ''
  contractScheduleWindow.value = '23:00-07:00'
  contractCronExpr.value = '0 2 * * *'
  contractScheduleName.value = ''
  contractOverlapPolicy.value = 'skip_if_running'
  contractOrchParent.value = ''

  const supported = tpl.contract_spec?.targets || []
  if (supported.includes('multica')) {
    contractDispatchTarget.value = 'multica'
  } else if (supported.includes('lagrangian_runner')) {
    contractDispatchTarget.value = 'lagrangian_runner'
  } else {
    contractDispatchTarget.value = 'agent_direct'
  }

  const initInputs: Record<string, any> = {}
  for (const field of tpl.contract_spec?.inputs || []) {
    if (field.default !== undefined && field.default !== null) {
      initInputs[field.name] = Array.isArray(field.default)
        ? field.default.join('\n')
        : field.default
    } else if (field.type === 'boolean') {
      initInputs[field.name] = false
    } else {
      initInputs[field.name] = ''
    }
  }
  contractInputs.value = initInputs

  const md = tpl.contract_spec?.multica_defaults
  contractOrchWorkspace.value = md?.workspace || ''
  contractOrchAgent.value = md?.agent || ''
  contractOrchProject.value = md?.project || ''

  const enabledRunners = runners.value.filter((r) => r.enabled)
  contractRunnerId.value = enabledRunners[0]?.id || ''

  if (contractOrchTargets.value.length === 0) {
    contractOrchLoading.value = true
    try {
      const res = await api.listOrchestratorTargets()
      contractOrchTargets.value = res.orchestrators || []
      if (contractOrchTargets.value.length > 0) {
        contractOrchConnId.value = contractOrchTargets.value[0].connection_id
        if (!contractOrchWorkspace.value && contractOrchTargets.value[0].workspaces?.length) {
          contractOrchWorkspace.value = contractOrchTargets.value[0].workspaces[0].workspace.name
        }
      }
    } catch {
      // Ignore if no orchestrator configured
    } finally {
      contractOrchLoading.value = false
    }
  }
}

function normalizeContractInputRecord(
  source: Record<string, any>,
  omitEmpty: boolean,
): Record<string, unknown> {
  const tpl = contractDispatchTpl.value
  const out: Record<string, unknown> = {}
  for (const f of tpl?.contract_spec?.inputs || []) {
    const raw = source[f.name]
    if (f.type === 'string_list') {
      const list = String(raw || '')
        .split(/[\n,;]+/)
        .map((s) => s.trim())
        .filter(Boolean)
      if (!omitEmpty || list.length > 0) {
        out[f.name] = list
      }
    } else if (f.type === 'number') {
      if (raw === '' || raw === null || raw === undefined) {
        if (!omitEmpty) out[f.name] = ''
      } else {
        out[f.name] = Number(raw)
      }
    } else if (f.type === 'boolean') {
      if (raw !== undefined) {
        out[f.name] = Boolean(raw)
      }
    } else {
      const text = raw === null || raw === undefined ? '' : String(raw)
      if (!omitEmpty || text.trim() !== '') {
        out[f.name] = text
      }
    }
  }
  return out
}

function buildNormalizedContractInputs(): Record<string, unknown> {
  return normalizeContractInputRecord(contractInputs.value, false)
}

function buildNormalizedBatchItems(): Record<string, unknown>[] {
  return contractBatchRows.value.map((row) => normalizeContractInputRecord(row, true))
}

async function previewContractRender() {
  const tpl = contractDispatchTpl.value
  if (!tpl) return
  contractBusy.value = true
  contractIssues.value = []
  contractResult.value = { msg: '' }
  try {
    const shared = buildNormalizedContractInputs()
    const previewInputs =
      contractBatchEnabled.value && contractBatchRows.value.length > 0
        ? { ...shared, ...normalizeContractInputRecord(contractBatchRows.value[0], true) }
        : shared
    const res = await api.renderWorkflowTemplate(tpl.id, {
      target: contractDispatchTarget.value,
      inputs: previewInputs,
      title_override: contractTitleOverride.value.trim() || undefined,
      allow_unverified: tpl.verification_status !== 'verified',
    })
    contractRendered.value = res.rendered
  } catch (err: any) {
    if (Array.isArray(err?.issues) && err.issues.length > 0) {
      contractIssues.value = err.issues
    } else {
      contractIssues.value = [
        { field: 'template', code: 'error', message: err instanceof Error ? err.message : '校验渲染失败' },
      ]
    }
  } finally {
    contractBusy.value = false
  }
}

async function copyRenderedSpec() {
  if (!contractRendered.value?.rendered_body) return
  try {
    await navigator.clipboard.writeText(contractRendered.value.rendered_body)
    notice.value = '已复制标准执行单到剪贴板'
  } catch {
    error.value = '复制失败，请手动选中文本复制'
  }
}

async function submitContractDispatch() {
  const tpl = contractDispatchTpl.value
  if (!tpl) return
  contractBusy.value = true
  contractIssues.value = []
  contractResult.value = { msg: '' }
  try {
    const inputs = buildNormalizedContractInputs()
    const batchItems = contractBatchEnabled.value ? buildNormalizedBatchItems() : undefined
    if (contractDispatchTarget.value === 'multica') {
      const res = await api.dispatchWorkflowToOrchestrator(tpl.id, {
        inputs,
        batch_items: batchItems,
        title_override: contractTitleOverride.value.trim() || undefined,
        connection_id: contractOrchConnId.value || undefined,
        workspace: contractOrchWorkspace.value.trim() || undefined,
        assignee_agent: contractOrchAgent.value.trim() || undefined,
        parent_issue: contractOrchParent.value.trim() || undefined,
        project: contractOrchProject.value.trim() || undefined,
        task_id: contractTaskId.value || undefined,
      })
      contractRendered.value = res.rendered
      if (res.batch_count && res.items?.length) {
        contractResult.value = {
          msg: `已批量下发 ${res.batch_count} 条独立任务至 Multica`,
          links: res.items
            .filter((it) => it.dispatched.web_url)
            .map((it) => ({
              label: it.dispatched.external_key || it.dispatched.title,
              url: it.dispatched.web_url!,
            })),
        }
      } else {
        contractResult.value = {
          msg: `已下发至 Multica：${res.dispatched.external_key || res.dispatched.external_issue_id}（${res.dispatched.title}）`,
          url: res.dispatched.web_url,
        }
      }
      notice.value = contractResult.value.msg
      await loadAll()
    } else if (contractDispatchTarget.value === 'lagrangian_runner') {
      const mode = contractScheduleMode.value
      const res = await api.createAutoRunFromTemplate(tpl.id, {
        inputs,
        batch_items: batchItems,
        batch_mode: batchItems && mode !== 'cron' ? contractBatchMode.value : undefined,
        title_override: contractTitleOverride.value.trim() || undefined,
        task_id: contractTaskId.value || undefined,
        runner_id: contractRunnerId.value || undefined,
        repo_path: contractRepoPath.value.trim() || undefined,
        base_branch: contractBaseBranch.value.trim() || undefined,
        schedule_mode: mode,
        schedule_window: mode === 'window' ? contractScheduleWindow.value.trim() || '23:00-07:00' : undefined,
        scheduled_at: mode === 'scheduled' ? toRFC3339Local(contractScheduledAt.value) : undefined,
        cron_expr: mode === 'cron' ? contractCronExpr.value.trim() : undefined,
        schedule_name: mode === 'cron' ? contractScheduleName.value.trim() || undefined : undefined,
        overlap_policy: mode === 'cron' ? contractOverlapPolicy.value : undefined,
      })
      contractRendered.value = res.rendered
      if (mode === 'cron' && (res.schedule || res.schedules?.length)) {
        const count = res.schedules?.length || 1
        const expr = res.schedule?.cron_expr || contractCronExpr.value.trim()
        contractResult.value = {
          msg:
            count > 1
              ? `已保存 ${count} 条周期定时编排（Cron: ${expr}），可在「定时编排」页签查看与管理`
              : `已保存周期定时编排：${res.schedule?.name || res.rendered.title}（Cron: ${expr}），可在「定时编排」页签查看与管理`,
        }
      } else if (res.batch_count && res.batch_count > 0) {
        const modeLabel = res.batch_mode === 'serial' ? '整批串行' : '改码并行 + 环境锁串行'
        const schedSuffix =
          mode === 'scheduled'
            ? ` · 定时 ${contractScheduledAt.value.replace('T', ' ')}`
            : mode === 'window'
              ? ` · 窗口 ${contractScheduleWindow.value.trim() || '23:00-07:00'}`
              : ''
        contractResult.value = {
          msg: `已批量拆单入队 ${res.batch_count} 条独立任务（批次 ${res.batch_id} · ${modeLabel}${schedSuffix}）`,
        }
      } else {
        const schedSuffix =
          mode === 'scheduled'
            ? `（计划执行时间：${contractScheduledAt.value.replace('T', ' ')}）`
            : mode === 'window'
              ? `（执行窗口：${contractScheduleWindow.value.trim() || '23:00-07:00'}）`
              : ''
        contractResult.value = {
          msg: `已入队 Lagrangian 自动执行：${res.rendered.title || res.run.run.id}${schedSuffix}`,
        }
      }
      notice.value = contractResult.value.msg
      await loadAll()
    } else {
      await previewContractRender()
    }
  } catch (err: any) {
    if (Array.isArray(err?.issues) && err.issues.length > 0) {
      contractIssues.value = err.issues
    } else {
      contractIssues.value = [
        { field: 'dispatch', code: 'error', message: err instanceof Error ? err.message : '下发失败' },
      ]
    }
  } finally {
    contractBusy.value = false
  }
}

// --- Display Helpers ---

function statusLabel(st: string): string {
  const m: Record<string, string> = {
    queued: '排队中',
    claimed: '已认领',
    running: '执行中',
    waiting_input: '待人工决策',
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
  if (st === 'needs_review' || st === 'waiting_input') return 'st-warn'
  if (st === 'running' || st === 'claimed') return 'st-run'
  return 'st-muted'
}

function decisionStatusLabel(st: string): string {
  if (st === 'deferred') return '静默留存中'
  if (st === 'notified') return '已推送机器人'
  if (st === 'answered') return '已决策'
  if (st === 'canceled') return '已取消'
  return st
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

function runDisplayTitle(r: AutoRun): string {
  const g = (r.contract?.goal || '').trim()
  return g || r.task_title || r.id
}

function runTemplateLabel(tplId?: string): string {
  if (!tplId || tplId === 'custom') return '任务专属流程'
  const found = templates.value.find((t) => t.id === tplId)
  return found ? found.name : tplId
}

function fmtTime(raw?: string): string {
  if (!raw) return '-'
  const d = new Date(raw)
  if (Number.isNaN(d.getTime())) return raw
  return d.toLocaleString('zh-CN', { hour12: false })
}

function failureCategoryLabel(cat?: string): string {
  switch ((cat || '').trim()) {
    case 'quota_exhausted':
      return '配额/限流耗尽'
    case 'auth_expired':
      return '凭证/登录失效'
    case 'inactivity_timeout':
      return '静默卡死超时'
    case 'step_timeout':
      return '步骤执行超时'
    case 'network_error':
      return '网络/上游异常'
    case 'interrupted':
      return '进程中断可恢复'
    case 'execution_error':
      return '执行异常'
    default:
      return ''
  }
}

function runnerDisplayName(id?: string): string {
  if (!id) return ''
  return runners.value.find((r) => r.id === id)?.name || id
}

function eventKindMeta(kind: string): { label: string; cls: string } {
  switch (kind) {
    case 'session':
      return { label: '会话', cls: 'st-muted' }
    case 'command':
      return { label: '命令', cls: 'st-run' }
    case 'file_change':
      return { label: '文件变更', cls: 'st-ok' }
    case 'thinking':
      return { label: '推理', cls: 'st-muted' }
    case 'message':
      return { label: '输出', cls: 'st-muted' }
    case 'steer':
      return { label: '插话纠偏', cls: 'st-warn' }
    case 'failover':
      return { label: '自动切换', cls: 'st-warn' }
    case 'retry':
      return { label: '断点重试', cls: 'st-warn' }
    case 'error':
      return { label: '报错', cls: 'st-err' }
    default:
      return { label: '系统', cls: 'st-muted' }
  }
}

function failureActionHint(cat?: string): string {
  switch ((cat || '').trim()) {
    case 'quota_exhausted':
      return '建议切换备用执行器后从断点续跑'
    case 'auth_expired':
      return '建议重新登录 CLI 或切换备用执行器续跑'
    case 'inactivity_timeout':
      return '已保留前序步骤与工作区，可补充约束后从中断节点续跑'
    case 'step_timeout':
      return '可保留现场续跑并指示分批执行未完成部分'
    case 'network_error':
      return '上游/网络瞬态抖动，可直接保留现场断点续跑'
    case 'interrupted':
      return '进程中断但现场完好，可直接断点恢复'
    default:
      return ''
  }
}

async function changeMetricsWindow(days: number) {
  metricsWindowDays.value = days
  metricsLoading.value = true
  try {
    runnerMetrics.value = await api.getRunnerMetrics(days)
  } catch {
    // non-fatal
  } finally {
    metricsLoading.value = false
  }
}

function openResumeModal(_run: AutoRun) {
  showResumeModal.value = true
}

async function submitResumeRun(payload: { run_id: string; runner_id: string; guidance: string }) {
  if (!payload.run_id) return
  resumeBusy.value = true
  error.value = ''
  notice.value = ''
  try {
    const det = await api.resumeAutoRun(payload.run_id, {
      runner_id: payload.runner_id || undefined,
      guidance: payload.guidance || undefined,
    })
    showResumeModal.value = false
    selectedDetail.value = det
    notice.value = `已保留原工作区并从断点续跑任务 ${det.run.id}。`
    await loadRuns(false)
    api.getRunnerMetrics(metricsWindowDays.value).then((m) => (runnerMetrics.value = m)).catch(() => {})
    emit('changed')
  } catch (err) {
    error.value = err instanceof Error ? err.message : '断点续跑失败'
  } finally {
    resumeBusy.value = false
  }
}

async function submitSteer() {
  const det = selectedDetail.value
  const msg = steerInput.value.trim()
  if (!det || !msg) return
  steerBusy.value = true
  error.value = ''
  notice.value = ''
  try {
    const res = await api.steerAutoRun(det.run.id, msg)
    steerInput.value = ''
    selectedDetail.value = res.detail
    notice.value =
      det.run.status === 'running' || det.run.status === 'claimed'
        ? '插话指令已发送，引擎正在当前会话与工作区内立即按新指令续跑。'
        : '指令已提交并恢复任务执行。'
    await loadRuns(false)
    emit('changed')
  } catch (err) {
    error.value = err instanceof Error ? err.message : '发送插话指令失败'
  } finally {
    steerBusy.value = false
  }
}

function openCreateSchedule() {
  editingScheduleId.value = ''
  scheduleForm.value = {
    name: '',
    cron_expr: '0 2 * * *',
    task_id: tasks.value[0]?.id || '',
    template_id: templates.value[0]?.id || 'design',
    runner_id: runners.value[0]?.id || '',
    delivery_policy: 'local_branch_only',
    overlap_policy: 'skip_if_running',
    goal: '',
    description: '',
    target_env: '',
    enabled: true,
  }
  showScheduleModal.value = true
}

function openEditSchedule(sc: AutoRunSchedule) {
  editingScheduleId.value = sc.id
  scheduleForm.value = {
    name: sc.name,
    cron_expr: sc.cron_expr,
    task_id: sc.task_id || '',
    template_id: sc.template_id || 'design',
    runner_id: sc.runner_id || '',
    delivery_policy: sc.delivery_policy || 'local_branch_only',
    overlap_policy: sc.overlap_policy || 'skip_if_running',
    goal: sc.contract?.goal || '',
    description: sc.contract?.description || '',
    target_env: sc.contract?.target_env || '',
    enabled: sc.enabled,
  }
  showScheduleModal.value = true
}

async function saveSchedule() {
  if (!scheduleForm.value.name.trim() || !scheduleForm.value.cron_expr.trim() || !scheduleForm.value.task_id) {
    error.value = '请填写编排名称、5 位 Cron 表达式并选择关联任务'
    return
  }
  scheduleBusy.value = true
  error.value = ''
  notice.value = ''
  try {
    const payload = {
      name: scheduleForm.value.name.trim(),
      cron_expr: scheduleForm.value.cron_expr.trim(),
      task_id: scheduleForm.value.task_id,
      template_id: scheduleForm.value.template_id,
      runner_id: scheduleForm.value.runner_id,
      execution_mode: 'local_runner',
      delivery_policy: scheduleForm.value.delivery_policy,
      overlap_policy: scheduleForm.value.overlap_policy,
      enabled: scheduleForm.value.enabled,
      contract: {
        goal: scheduleForm.value.goal.trim() || `[定时] ${scheduleForm.value.name.trim()}`,
        description: scheduleForm.value.description.trim(),
        target_env: scheduleForm.value.target_env.trim(),
      },
    }
    if (editingScheduleId.value) {
      await api.updateAutoRunSchedule(editingScheduleId.value, payload)
      notice.value = `已更新定时编排「${payload.name}」。`
    } else {
      await api.createAutoRunSchedule(payload)
      notice.value = `已创建定时编排「${payload.name}」。`
    }
    showScheduleModal.value = false
    const res = await api.listAutoRunSchedules()
    schedules.value = res.schedules || []
  } catch (err) {
    error.value = err instanceof Error ? err.message : '保存定时编排失败'
  } finally {
    scheduleBusy.value = false
  }
}

async function toggleScheduleEnabled(sc: AutoRunSchedule) {
  error.value = ''
  try {
    await api.updateAutoRunSchedule(sc.id, { enabled: !sc.enabled })
    const res = await api.listAutoRunSchedules()
    schedules.value = res.schedules || []
  } catch (err) {
    error.value = err instanceof Error ? err.message : '切换定时编排状态失败'
  }
}

async function triggerScheduleNow(sc: AutoRunSchedule) {
  triggeringScheduleId.value = sc.id
  error.value = ''
  notice.value = ''
  try {
    const det = await api.triggerAutoRunSchedule(sc.id)
    notice.value = `已触发定时编排「${sc.name}」，生成执行记录 ${det.run.id}。`
    const res = await api.listAutoRunSchedules()
    schedules.value = res.schedules || []
    await loadRuns(false)
    subTab.value = 'runs'
    await selectRun(det.run.id)
  } catch (err) {
    error.value = err instanceof Error ? err.message : '手动触发定时编排失败'
  } finally {
    triggeringScheduleId.value = ''
  }
}

async function deleteSchedule(sc: AutoRunSchedule) {
  const ok = await askConfirm({
    title: '删除定时编排',
    message: `确认删除定时编排「${sc.name}」？（已生成的历史执行记录不受影响）`,
    confirmText: '确认删除',
    danger: true,
  })
  if (!ok) return
  error.value = ''
  try {
    await api.deleteAutoRunSchedule(sc.id)
    notice.value = `已删除定时编排「${sc.name}」。`
    const res = await api.listAutoRunSchedules()
    schedules.value = res.schedules || []
  } catch (err) {
    error.value = err instanceof Error ? err.message : '删除定时编排失败'
  }
}

async function jumpToRunById(runId: string) {
  if (!runId) return
  subTab.value = 'runs'
  await loadRuns(false)
  await selectRun(runId)
}
</script>

<template>
  <div class="runner-shell">
    <div class="card view-header">
      <div class="row" style="gap: 16px; flex-wrap: wrap">
        <div class="seg-tabs">
          <button class="seg-tab" :class="{ active: subTab === 'runs' }" @click="subTab = 'runs'">
            <span>执行记录</span>
            <span class="seg-tab-count">{{ totalRunsCount }}</span>
          </button>
          <button class="seg-tab" :class="{ active: subTab === 'templates' }" @click="subTab = 'templates'">
            <span>执行模板</span>
            <span class="seg-tab-count">{{ templates.length }}</span>
          </button>
          <button class="seg-tab" :class="{ active: subTab === 'schedules' }" @click="subTab = 'schedules'">
            <span>定时编排</span>
            <span class="seg-tab-count">{{ schedules.length }}</span>
          </button>
        </div>
      </div>
      <div class="row" style="gap: 8px; flex-wrap: wrap">
        <button
          v-if="subTab === 'runs'"
          class="primary"
          @click="openFreshEnqueueForm"
        >
          + 提交任务
        </button>
        <button
          v-if="subTab === 'schedules'"
          class="primary"
          @click="openCreateSchedule"
        >
          + 新建定时编排
        </button>
        <button
          v-if="subTab === 'runs' && hasEnabledOrchestrator"
          class="ghost"
          :disabled="syncingExternal"
          @click="syncExternalRunsNow"
        >
          {{ syncingExternal ? '同步中…' : '同步外部记录' }}
        </button>
        <button class="ghost" @click="emit('open-settings')">
          执行器 ({{ runners.length }})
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

    <RunnerMetricsStrip
      v-if="subTab !== 'schedules'"
      :metrics="runnerMetrics"
      :window-days="metricsWindowDays"
      :loading="metricsLoading"
      @change-window="changeMetricsWindow"
    />

    <!-- ==================== TAB 1: EXPLICIT QUEUE & LIVE RUNS ==================== -->
    <template v-if="subTab === 'runs'">
      <!-- Modal: Submit / Edit Autonomous Task (Per-Task Visual Workflow Editor) -->
      <div v-if="showEnqueueForm" class="lg-modal-backdrop" @click.self="closeEnqueueForm">
        <div class="lg-modal-card lg-modal-wide">
          <div class="lg-modal-head">
            <div class="stack" style="gap: 2px">
              <div class="row" style="gap: 8px; align-items: center">
                <h3 style="margin: 0">
                  {{ editingRunId ? '编辑自动执行任务' : '提交自动执行任务' }}
                </h3>
                <span v-if="editingRunId" class="badge">{{ editingRunId }}</span>
              </div>
              <span class="muted" style="font-size: 12px">
                {{
                  editingRunId
                    ? '保存修改后将清空上次异常与日志，并直接重置为「排队中」等待重新执行。'
                    : '直接为本次任务编排专属执行步骤，也可按需载入公共模板作为起点并局部微调（不影响原公共模板）。'
                }}
              </span>
            </div>
            <button class="ghost" @click="closeEnqueueForm">关闭</button>
          </div>
          <div class="lg-modal-body stack" style="gap: 16px">
            <!-- Section 1: Task & Schedule Metadata -->
            <div class="form-grid">
              <label class="field span-2">
                <span>本次执行目标（作为本条自动执行的名称）</span>
                <input
                  v-model="enq.goal"
                  placeholder="输入本条自动执行的名称与目标（留空默认沿用关联任务名）"
                />
              </label>

              <label class="field">
                <span>关联任务台账 *</span>
                <select v-model="enq.task_id">
                  <option value="">选择任务</option>
                  <option v-for="t in tasks" :key="t.id" :value="t.id">
                    {{ t.title }}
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
              <label v-else-if="enq.schedule_mode === 'scheduled'" class="field">
                <span>触发时间（自动按本地时区提交）</span>
                <input v-model="enq.scheduled_at" type="datetime-local" />
              </label>
              <label v-else class="field">
                <span>完成后交付方式</span>
                <select v-model="enqFlow.delivery_policy">
                  <option value="local_branch_only">仅保留本地隔离分支（默认）</option>
                  <option value="auto_push_branch">验证通过后推送分支</option>
                  <option value="auto_create_draft_mr">推送并创建草稿合并请求</option>
                </select>
              </label>

              <div class="field span-2">
                <div class="row" style="justify-content: space-between; align-items: center; flex-wrap: wrap; gap: 6px">
                  <span>目标代码仓库（支持选择 1 个或多个仓库协同修改；只读模式可不选）</span>
                  <div class="row" style="gap: 6px; flex-wrap: wrap">
                    <button
                      v-if="taskLocalRepoOptions.length > 1"
                      type="button"
                      class="ghost"
                      style="padding: 2px 8px; font-size: 12px"
                      @click="addAllTaskLocalRepos"
                    >
                      + 一键加入任务全部仓库（{{ taskLocalRepoOptions.length }}）
                    </button>
                    <button
                      type="button"
                      class="ghost"
                      style="padding: 2px 8px; font-size: 12px"
                      @click="showManualRepoAdd = !showManualRepoAdd"
                    >
                      {{ showManualRepoAdd ? '收起手动路径' : '+ 手动填写本地路径' }}
                    </button>
                  </div>
                </div>

                <div class="row" style="gap: 8px; flex-wrap: wrap">
                  <select
                    :value="selectedRepoOptionKey"
                    style="flex: 1; min-width: 260px"
                    @change="onPickTargetRepo(($event.target as HTMLSelectElement).value)"
                  >
                    <option value="">+ 从任务已绑仓库或项目目录添加代码仓库…</option>
                    <optgroup v-if="repoPickerOptions.some((o) => o.group === 'task')" label="任务已绑定仓库">
                      <option
                        v-for="opt in repoPickerOptions.filter((o) => o.group === 'task')"
                        :key="opt.key"
                        :value="opt.key"
                      >
                        {{ opt.label }}
                      </option>
                    </optgroup>
                    <optgroup v-if="repoPickerOptions.some((o) => o.group === 'catalog')" label="项目与代码目录">
                      <option
                        v-for="opt in repoPickerOptions.filter((o) => o.group === 'catalog')"
                        :key="opt.key"
                        :value="opt.key"
                      >
                        {{ opt.label }}
                      </option>
                    </optgroup>
                  </select>
                </div>

                <div v-if="showManualRepoAdd" class="row" style="gap: 8px; flex-wrap: wrap; margin-top: 6px">
                  <input
                    v-model="manualRepoPath"
                    style="flex: 1.6; min-width: 240px"
                    placeholder="仓库本地绝对路径（如 /path/to/repo）"
                    @keyup.enter="addManualRepoTarget"
                  />
                  <input
                    v-model="manualRepoBranch"
                    style="flex: 0.7; min-width: 150px"
                    placeholder="基线分支（留空用当前分支）"
                    @keyup.enter="addManualRepoTarget"
                  />
                  <button
                    type="button"
                    class="ghost"
                    :disabled="!manualRepoPath.trim()"
                    @click="addManualRepoTarget"
                  >
                    添加仓库
                  </button>
                </div>

                <div v-if="enqRepos.length > 0" class="repo-target-list stack" style="gap: 6px; margin-top: 6px">
                  <div v-for="(rt, idx) in enqRepos" :key="rt.repo_path" class="repo-target-row">
                    <div class="repo-target-meta">
                      <span class="badge">{{ rt.repo_name }}</span>
                      <code class="repo-target-path">{{ rt.repo_path }}</code>
                    </div>
                    <div class="row" style="gap: 6px; align-items: center">
                      <input
                        v-model="rt.base_branch"
                        style="width: 190px; padding: 4px 8px; font-size: 12px"
                        placeholder="基线分支（留空用当前分支）"
                      />
                      <button
                        type="button"
                        class="ghost danger"
                        style="padding: 3px 8px; font-size: 12px"
                        @click="removeRepoTarget(idx)"
                      >
                        移除
                      </button>
                    </div>
                  </div>
                  <div v-if="enqRepos.length > 1" class="multi-repo-hint">
                    多仓协同模式（共 {{ enqRepos.length }} 个仓库）：系统将按基线分离头指针检出各仓库的隔离工作区（不预建多余分支）并汇总至同一联合目录，AI 可按需仅为有改动的仓库创建分支，结束后按仓库独立守卫、提交与关联追溯。
                  </div>
                </div>
                <div v-else class="muted" style="font-size: 12px; margin-top: 4px">
                  未指定仓库（留空时，只读模式可直接运行；代码修改模式默认沿用关联任务的首个绑定仓库）。
                </div>
              </div>

              <label class="field span-2">
                <span>详细需求说明（支持 Markdown / 复现步骤 / 报错日志，可直接粘贴截图上传）</span>
                <textarea
                  v-model="enq.description"
                  rows="4"
                  placeholder="在这里完整描述本次任务的背景、预期改动、复现步骤、报错日志或边界限制；支持直接按 Ctrl/Cmd+V 粘贴截图作为附件挂载…"
                  @paste="handleDescriptionPaste"
                />
              </label>

              <label class="field span-2">
                <span>验收标准（可选）</span>
                <textarea
                  v-model="enq.acceptance_criteria"
                  rows="2"
                  placeholder="明确怎么算完成（用于自动核验与独立审校）"
                />
              </label>

              <label class="field span-2">
                <span>
                  目标环境{{ enqNeedsTargetEnv ? ' *（当前流程含环境锁步骤，必填）' : '（可选，供步骤级环境锁按环境排队互斥）' }}
                </span>
                <input
                  v-model="enq.target_env"
                  placeholder="例如：staging-a 或 qa-env-1（步骤 Prompt 中也可用 {env} 引用）"
                />
              </label>

              <label class="field">
                <span>前置依赖任务（可选，等待前置结束后再自动启动）</span>
                <select v-model="enq.depends_on_run_id">
                  <option value="">无前置依赖</option>
                  <option
                    v-for="cand in runs.filter((r) => r.id !== editingRunId && ['queued', 'claimed', 'running', 'waiting_input'].includes(r.status))"
                    :key="cand.id"
                    :value="cand.id"
                  >
                    {{ cand.id }} · {{ runDisplayTitle(cand).slice(0, 36) }}（{{ statusLabel(cand.status) }}）
                  </option>
                </select>
              </label>

              <label v-if="enq.depends_on_run_id" class="field">
                <span>前置触发条件</span>
                <select v-model="enq.trigger_on">
                  <option value="succeeded">前置任务成功时自动启动（失败则自动取消）</option>
                  <option value="completed">前置任务结束即启动（无论成功或失败）</option>
                </select>
              </label>
            </div>

            <!-- Context Mounting Box (100% L1 Generic: External Issues / Knowledge Docs / Attachments) -->
            <div class="ctx-mount-box stack" style="gap: 12px">
              <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
                <strong style="font-size: 13.5px">挂载补充上下文（执行时自动装配正文并把附件落盘至隔离目录供 AI 读取）</strong>
                <div class="row" style="gap: 8px">
                  <input
                    ref="attachInputRef"
                    type="file"
                    multiple
                    accept="image/*,.log,.txt,.md,.json,.yaml,.yml,.xml,.csv,.sql,.pdf"
                    style="display: none"
                    @change="onAttachFileInput"
                  />
                  <button
                    type="button"
                    class="ghost"
                    :disabled="uploadingAttachment"
                    @click="attachInputRef?.click()"
                  >
                    {{ uploadingAttachment ? '上传中…' : '+ 上传截图 / 日志附件' }}
                  </button>
                </div>
              </div>

              <!-- 1. External Issue Mounting (only when an issue_tracker component is enabled) -->
              <div v-if="hasEnabledIssueTracker" class="stack" style="gap: 8px">
                <div class="row" style="gap: 8px; flex-wrap: wrap">
                  <select
                    v-if="issueTrackerConns.filter((c) => c.enabled).length > 1"
                    v-model="issueConnIdInput"
                    style="width: auto; min-width: 150px"
                  >
                    <option
                      v-for="c in issueTrackerConns.filter((x) => x.enabled)"
                      :key="c.id"
                      :value="c.id"
                    >
                      {{ c.name }}
                    </option>
                  </select>
                  <input
                    v-model="issueKeyInput"
                    style="flex: 1; min-width: 220px"
                    placeholder="输入单个或多个工单号/链接（逗号或空格分隔，如 PROJ-101, PROJ-102），回车批量拉取挂载…"
                    @keyup.enter="fetchAndMountIssue"
                  />
                  <button
                    type="button"
                    class="ghost"
                    :disabled="fetchingIssue || !issueKeyInput.trim()"
                    @click="fetchAndMountIssue"
                  >
                    {{ fetchingIssue ? '拉取中…' : '拉取并挂载工单' }}
                  </button>
                </div>

                <div
                  v-if="!editingRunId && enqIssueRefs.length > 1"
                  class="batch-split-box stack"
                >
                  <label class="batch-split-toggle">
                    <input v-model="splitByIssue" type="checkbox" style="width: auto" />
                    <strong>
                      按挂载工单拆分为 {{ enqIssueRefs.length }} 条独立自动执行任务（推荐：每工单独立分支与工作区）
                    </strong>
                  </label>
                  <div v-if="splitByIssue" class="batch-mode-section">
                    <span class="batch-mode-label">批次执行方式</span>
                    <div class="batch-mode-grid">
                      <label class="batch-mode-option" :class="{ active: batchMode === 'serial' }">
                        <input v-model="batchMode" type="radio" value="serial" />
                        <div class="batch-mode-copy">
                          <div class="batch-mode-head">
                            <strong>串行执行</strong>
                            <span class="batch-mode-tag">默认</span>
                          </div>
                          <span class="batch-mode-desc">
                            共用测试环境防冲突；挂起时等待、失败时自动继续下一条
                          </span>
                        </div>
                      </label>
                      <label class="batch-mode-option" :class="{ active: batchMode === 'parallel' }">
                        <input v-model="batchMode" type="radio" value="parallel" />
                        <div class="batch-mode-copy">
                          <div class="batch-mode-head">
                            <strong>并发执行</strong>
                            <span class="batch-mode-tag">按并发上限</span>
                          </div>
                          <span class="batch-mode-desc">
                            受执行器并发上限约束，适用于无共用环境依赖的任务
                          </span>
                        </div>
                      </label>
                    </div>
                  </div>
                  <span class="muted batch-split-hint">
                    提交时只需编排 1 套单工单流程；支持在目标、需求说明和步骤中使用 <code>{issue_key}</code>、<code>{issue_title}</code>、<code>{issue_url}</code>，平台会自动为每条任务单独装配对应工单的正文、附件与单工单隔离边界。
                  </span>
                </div>

                <div v-if="enqIssueRefs.length > 0" class="stack" style="gap: 6px">
                  <div v-for="refItem in enqIssueRefs" :key="refItem.key" class="ctx-preview-card">
                    <div class="row" style="justify-content: space-between; gap: 8px; flex-wrap: wrap">
                      <div class="row" style="gap: 8px; align-items: center; flex-wrap: wrap">
                        <span class="badge">{{ refItem.key }}</span>
                        <strong>{{ enqIssuePreviews[refItem.key.toUpperCase()]?.title || refItem.title || '外部工单' }}</strong>
                        <span
                          v-if="enqIssuePreviews[refItem.key.toUpperCase()]?.status"
                          class="pill st-muted"
                        >
                          {{ enqIssuePreviews[refItem.key.toUpperCase()]?.status }}
                        </span>
                        <span
                          v-if="enqIssuePreviews[refItem.key.toUpperCase()]"
                          class="muted"
                          style="font-size: 11.5px"
                        >
                          评论 {{ enqIssuePreviews[refItem.key.toUpperCase()]?.comments?.length || 0 }} ·
                          附件 {{ enqIssuePreviews[refItem.key.toUpperCase()]?.attachments?.length || 0 }}
                        </span>
                      </div>
                      <button
                        type="button"
                        class="ghost danger"
                        style="padding: 2px 8px; font-size: 12px"
                        @click="removeMountedIssue(refItem.key)"
                      >
                        移除
                      </button>
                    </div>
                    <div
                      v-if="enqIssuePreviews[refItem.key.toUpperCase()]?.description"
                      class="muted ctx-preview-excerpt"
                    >
                      {{ enqIssuePreviews[refItem.key.toUpperCase()]?.description }}
                    </div>
                  </div>
                </div>
              </div>

              <!-- 2. Knowledge Base Doc Mounting (only when knowledge bases exist) -->
              <div v-if="knowledgeBases.length > 0" class="stack" style="gap: 6px">
                <div class="row" style="gap: 8px; flex-wrap: wrap">
                  <input
                    v-model="kbQueryInput"
                    style="flex: 1; min-width: 220px"
                    placeholder="检索知识库参考文档关键词（可选）…"
                    @keyup.enter="searchKBForMount"
                  />
                  <button
                    type="button"
                    class="ghost"
                    :disabled="searchingKB || !kbQueryInput.trim()"
                    @click="searchKBForMount"
                  >
                    {{ searchingKB ? '搜索中…' : '搜索知识库' }}
                  </button>
                </div>
                <div v-if="kbSearchHits.length > 0" class="row" style="gap: 6px; flex-wrap: wrap">
                  <button
                    v-for="hit in kbSearchHits"
                    :key="hit.kb_id + ':' + hit.rel_path"
                    type="button"
                    class="decision-opt-chip"
                    @click="mountKnowledgeHit(hit)"
                  >
                    + {{ hit.title || hit.rel_path }}（{{ hit.kb_name }}）
                  </button>
                </div>
                <div v-if="enqKnowledgeRefs.length > 0" class="row" style="gap: 6px; flex-wrap: wrap">
                  <span v-for="(kr, idx) in enqKnowledgeRefs" :key="kr.kb_id + ':' + kr.rel_path" class="ctx-chip">
                    文档：{{ kr.title || kr.rel_path }}
                    <button type="button" class="ctx-chip-del" @click="removeMountedKnowledge(idx)">×</button>
                  </span>
                </div>
              </div>

              <!-- 3. Mounted Uploaded Attachments -->
              <div v-if="enqAttachments.length > 0" class="row" style="gap: 6px; flex-wrap: wrap">
                <span v-for="att in enqAttachments" :key="att.id" class="ctx-chip">
                  附件：{{ att.filename }}
                  <button type="button" class="ctx-chip-del" @click="removeMountedAttachment(att.id)">×</button>
                </span>
              </div>
            </div>

            <!-- Section 2: Per-Task Visual Workflow Editor -->
            <div class="enq-flow-section stack" style="gap: 12px">
              <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 10px; align-items: center">
                <div class="row" style="gap: 8px; flex-wrap: wrap; align-items: center">
                  <strong style="font-size: 14px">本次任务执行流程</strong>
                  <select
                    :value="enq.template_id"
                    style="width: auto; min-width: 240px"
                    @change="applyPublicTemplateToEnqueue(($event.target as HTMLSelectElement).value)"
                  >
                    <option value="">不套用模板（自由编排本次专属流程）</option>
                    <option v-for="t in templates" :key="t.id" :value="t.id">
                      载入公共模板：{{ t.name }}
                    </option>
                  </select>
                </div>
                <button
                  type="button"
                  class="ghost"
                  @click="showSaveAsTemplate = !showSaveAsTemplate"
                >
                  {{ showSaveAsTemplate ? '收起另存模板' : '另存为公共模板' }}
                </button>
              </div>

              <!-- Optional Inline Save-as-Public-Template Bar -->
              <div v-if="showSaveAsTemplate" class="save-tpl-bar stack" style="gap: 10px">
                <div class="muted" style="font-size: 12px">
                  将当前编排好的流程图沉淀为公共模板，方便后续其他任务直接套用（不影响当前继续提交）。
                </div>
                <div class="row" style="gap: 10px; flex-wrap: wrap; align-items: flex-end">
                  <label class="field" style="flex: 1.2; min-width: 180px">
                    <span>模板名称 *</span>
                    <input v-model="saveTplDraft.name" placeholder="例如：前端页面联调验证流程" />
                  </label>
                  <label class="field" style="flex: 0.9; min-width: 150px">
                    <span>模板 ID（留空自动生成）</span>
                    <input v-model="saveTplDraft.id" placeholder="可选" />
                  </label>
                  <label class="field" style="flex: 1.5; min-width: 200px">
                    <span>一句话说明（可选）</span>
                    <input v-model="saveTplDraft.description" placeholder="适用场景简述" />
                  </label>
                  <button
                    type="button"
                    class="primary"
                    :disabled="savingAsTemplate || !saveTplDraft.name.trim()"
                    @click="saveCurrentFlowAsTemplate"
                  >
                    {{ savingAsTemplate ? '保存中…' : '确认保存模板' }}
                  </button>
                </div>
              </div>

              <WorkflowFlowEditor
                v-model="enqFlow"
                v-model:mode="enqFlowMode"
                :llm-profiles="llmProfiles"
                show-workspace-mode
              />
            </div>

            <!-- Section 3: Optional Reference Anchors -->
            <details class="lg-disclosure">
              <summary>额外参考锚点与交付策略（可选）</summary>
              <div class="lg-disclosure-body form-grid">
                <label class="field">
                  <span>完成后交付方式</span>
                  <select v-model="enqFlow.delivery_policy">
                    <option value="local_branch_only">仅保留本地隔离分支（最安全）</option>
                    <option value="auto_push_branch">验证通过后推送分支</option>
                    <option value="auto_create_draft_mr">推送并创建草稿合并请求</option>
                  </select>
                </label>
                <label class="field span-2">
                  <span>参考资料（每行一条提交哈希或文件路径）</span>
                  <textarea v-model="enq.reference_anchors" rows="2" placeholder="可选" />
                </label>
              </div>
            </details>

            <!-- Section 4: Lightweight Pre-Submission Preflight Strip -->
            <div v-if="preflight || preflightBusy" class="preflight-box stack" style="gap: 8px">
              <div class="row" style="justify-content: space-between; align-items: center; gap: 8px; flex-wrap: wrap">
                <div class="row" style="gap: 8px; align-items: center">
                  <strong style="font-size: 13px">提交前环境预检</strong>
                  <span
                    v-if="preflightBusy"
                    class="pill st-muted"
                  >
                    检查中…
                  </span>
                  <span
                    v-else-if="preflight"
                    class="pill"
                    :class="
                      !preflight.ready
                        ? 'st-err'
                        : preflight.items.some((x) => x.status === 'warn')
                          ? 'st-warn'
                          : 'st-ok'
                    "
                  >
                    {{
                      !preflight.ready
                        ? '存在阻塞项'
                        : preflight.items.some((x) => x.status === 'warn')
                          ? '可提交 · 建议处理以下项'
                          : '环境就绪'
                    }}
                  </span>
                </div>
                <button
                  type="button"
                  class="ghost"
                  style="padding: 3px 9px; font-size: 12px"
                  :disabled="preflightBusy"
                  @click="runPreflightCheck"
                >
                  重新检查
                </button>
              </div>
              <div v-if="preflight && preflight.items.length > 0" class="stack" style="gap: 6px">
                <div v-for="item in preflight.items" :key="item.id" class="preflight-row">
                  <span class="preflight-dot" :style="{ background: preflightToneColor(item.status) }" />
                  <div class="preflight-copy">
                    <strong>{{ item.label }}</strong>
                    <span class="muted">{{ item.detail }}</span>
                  </div>
                  <button
                    v-if="item.fix_action"
                    type="button"
                    class="ghost preflight-fix-btn"
                    :disabled="preflightFixingAction === item.fix_action"
                    @click="fixPreflightIssue(item)"
                  >
                    {{
                      preflightFixingAction === item.fix_action
                        ? '修复中…'
                        : item.fix_label || '一键修复'
                    }}
                  </button>
                </div>
              </div>
              <div v-else-if="preflight && !preflightBusy" class="muted" style="font-size: 12px">
                执行器与目标环境检查通过，未发现配置异常。
              </div>
            </div>
          </div>
          <div class="lg-modal-foot" style="justify-content: space-between; flex-wrap: wrap; gap: 10px">
            <span class="muted" style="font-size: 12px">{{ enqueueFlowSummary }}</span>
            <div class="row" style="gap: 8px">
              <button class="ghost" @click="closeEnqueueForm">取消</button>
              <button class="primary" :disabled="enqueueBusy || !canSubmitEnqueue" @click="submitEnqueue">
                {{
                  enqueueBusy
                    ? '保存中…'
                    : editingRunId
                      ? editingRunStatus === 'queued'
                        ? '保存修改'
                        : '保存修改并重新入队'
                      : splitByIssue && enqIssueRefs.length > 1
                        ? `批量拆分入队（${enqIssueRefs.length} 条）`
                        : '加入执行队列'
                }}
              </button>
            </div>
          </div>
        </div>
      </div>

      <!-- Active Step-Level Environment Locks Bar -->
      <div v-if="envLocks.length > 0" class="card env-lock-bar stack" style="gap: 8px">
        <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
          <div class="row" style="gap: 8px; align-items: center">
            <strong style="font-size: 13.5px">活跃环境锁（{{ envLocks.length }}）</strong>
            <span class="muted" style="font-size: 12px">
              同一目标环境的带锁步骤按 FIFO 顺序互斥执行；前置无锁步骤可并发。
            </span>
          </div>
        </div>
        <div v-for="lk in envLocks" :key="lk.env_key" class="env-lock-row">
          <div class="row" style="gap: 8px; align-items: center; flex-wrap: wrap; min-width: 0; flex: 1">
            <span class="badge env-lock-badge">{{ lk.env_key }}</span>
            <strong style="font-size: 13px">{{ lk.holder_task_title || lk.holder_run_id }}</strong>
            <span class="muted" style="font-size: 12px">
              持有者 <code>{{ lk.holder_run_id }}</code>
              <template v-if="lk.holder_stage"> · {{ lk.holder_stage }}</template>
            </span>
            <span class="pill" :class="lk.holder_status === 'waiting_input' ? 'st-warn' : 'st-run'">
              {{ lk.holder_status === 'waiting_input' ? '挂起持有' : '执行持有中' }}
            </span>
            <span v-if="lk.waiters && lk.waiters.length > 0" class="badge">
              排队等待 {{ lk.waiters.length }} 条
            </span>
          </div>
          <div class="row" style="gap: 6px; flex-shrink: 0">
            <button
              type="button"
              class="ghost"
              style="padding: 3px 8px; font-size: 12px"
              @click="selectRun(lk.holder_run_id)"
            >
              定位任务
            </button>
            <button
              type="button"
              class="ghost danger"
              style="padding: 3px 8px; font-size: 12px"
              :disabled="releasingEnvLockKey === lk.env_key"
              @click="forceReleaseEnvLock(lk)"
            >
              {{ releasingEnvLockKey === lk.env_key ? '释放中…' : '强制释放' }}
            </button>
          </div>
        </div>
      </div>

      <!-- Pending Human-in-the-Loop Decisions Inbox -->
      <div v-if="openDecisions.length > 0" class="card decision-inbox stack" style="gap: 12px">
        <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 10px">
          <div class="row" style="gap: 8px; align-items: center">
            <strong>待人工决策（{{ openDecisions.length }}）</strong>
            <span class="muted" style="font-size: 12px">
              挂起任务已释放并发槽位；也可直接通过机器人回复 <code>/decide 编号 你的决定</code> 或自然语言答复自动续跑。
            </span>
          </div>
          <button
            v-if="deferredDecisionCount > 0"
            class="ghost"
            :disabled="flushingDecisions"
            @click="flushDeferredNow"
          >
            {{ flushingDecisions ? '推送中…' : `立即汇总推送留存问题（${deferredDecisionCount}）` }}
          </button>
        </div>

        <div v-for="dec in openDecisions" :key="dec.id" class="decision-card stack" style="gap: 8px">
          <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
            <div class="row" style="gap: 8px; align-items: center; flex-wrap: wrap">
              <span class="decision-code">{{ dec.short_code }}</span>
              <strong>{{ dec.task_title || dec.task_id }}</strong>
              <span class="badge">步骤：{{ dec.stage_name }}</span>
              <span class="pill" :class="dec.status === 'deferred' ? 'st-muted' : 'st-warn'">
                {{ decisionStatusLabel(dec.status) }}
              </span>
            </div>
            <div class="row" style="gap: 8px">
              <span class="muted" style="font-size: 11.5px">{{ fmtTime(dec.created_at) }}</span>
              <button class="ghost" style="padding: 3px 8px; font-size: 12px" @click="selectRun(dec.run_id)">
                定位记录
              </button>
            </div>
          </div>

          <div class="decision-question">{{ dec.question }}</div>

          <div v-if="dec.options && dec.options.length > 0" class="row" style="gap: 6px; flex-wrap: wrap">
            <button
              v-for="(opt, idx) in dec.options"
              :key="idx"
              type="button"
              class="decision-opt-chip"
              :class="{ selected: decisionDrafts[dec.id] === opt }"
              @click="pickDecisionOption(dec.id, opt)"
            >
              {{ idx + 1 }}. {{ opt }}
            </button>
          </div>

          <div class="row" style="gap: 8px; flex-wrap: wrap">
            <input
              v-model="decisionDrafts[dec.id]"
              style="flex: 1; min-width: 240px"
              placeholder="输入你的决策指令，或点击上方参考选项…"
              @keyup.enter="submitDecisionAnswer(dec)"
            />
            <button
              class="primary"
              :disabled="decisionBusyId === dec.id"
              @click="submitDecisionAnswer(dec)"
            >
              {{ decisionBusyId === dec.id ? '提交中…' : '提交决策并继续执行' }}
            </button>
            <button
              class="ghost danger"
              :disabled="decisionBusyId === dec.id"
              @click="cancelDecisionTask(dec)"
            >
              取消任务
            </button>
          </div>
        </div>
      </div>

      <!-- Queue + Detail Split -->
      <div class="split-grid">
        <!-- Left: Runs Queue (with Batch Grouping + External Orchestrator Runs) -->
        <div class="card queue-card">
          <div class="queue-header-wrap">
            <div class="row queue-header">
              <strong>执行记录队列</strong>
              <select v-model="statusFilter" @change="loadRuns(false)" style="width: 118px">
                <option value="">全部状态</option>
                <option value="queued">排队中</option>
                <option value="running">执行中</option>
                <option value="waiting_input">待人工决策</option>
                <option value="succeeded">已通过</option>
                <option value="needs_review">待人工复核</option>
                <option value="failed">已熔断</option>
                <option value="canceled">已取消</option>
              </select>
            </div>
            <div v-if="externalRuns.length > 0 || hasEnabledOrchestrator" class="source-filter-bar">
              <button
                type="button"
                class="source-filter-btn"
                :class="{ active: sourceFilter === 'all' }"
                @click="sourceFilter = 'all'"
              >
                全部 ({{ totalRunsCount }})
              </button>
              <button
                type="button"
                class="source-filter-btn"
                :class="{ active: sourceFilter === 'local' }"
                @click="sourceFilter = 'local'"
              >
                本机 ({{ runs.length }})
              </button>
              <button
                type="button"
                class="source-filter-btn"
                :class="{ active: sourceFilter === 'external' }"
                @click="sourceFilter = 'external'"
              >
                外部平台 ({{ externalRuns.length }})
              </button>
            </div>
          </div>

          <div
            v-if="groupedRunQueue.length === 0"
            class="muted"
            style="padding: 28px 8px; text-align: center; font-size: 13px; text-wrap: balance"
          >
            {{
              sourceFilter === 'external'
                ? '暂无外部执行记录，可在「设置 → 自动执行引擎」接入外部编排平台或点击「同步外部记录」'
                : '暂无执行记录，点击「+ 提交任务」发起'
            }}
          </div>

          <div v-else class="queue-list">
            <template
              v-for="entry in groupedRunQueue"
              :key="
                entry.kind === 'batch'
                  ? 'b:' + entry.batchId
                  : entry.kind === 'external'
                    ? 'ext:' + entry.extRun.id
                    : entry.run.id
              "
            >
              <!-- Parent Task Group Card (Split Sub-Runs) -->
              <div
                v-if="entry.kind === 'batch'"
                class="batch-group"
                :class="{
                  'is-live': entry.isActive,
                  'has-selected': batchContainsSelected(entry),
                  'is-collapsed': isBatchCollapsed(entry),
                }"
              >
                <div
                  class="batch-group-header"
                  :title="`${entry.title}（${entry.summaryText}）`"
                  @click="toggleBatchCollapse(entry)"
                >
                  <div class="batch-group-head">
                    <div class="batch-group-head-left">
                      <span class="batch-caret" :class="{ open: !isBatchCollapsed(entry) }" aria-hidden="true">
                        <svg width="14" height="14" viewBox="0 0 16 16" fill="none">
                          <path
                            d="M6 3.75L10.25 8L6 12.25"
                            stroke="currentColor"
                            stroke-width="1.6"
                            stroke-linecap="round"
                            stroke-linejoin="round"
                          />
                        </svg>
                      </span>
                      <strong class="batch-group-title">{{ entry.title }}</strong>
                    </div>
                    <span class="pill queue-pill" :class="entry.statusClass">{{ entry.statusLabel }}</span>
                  </div>

                  <div class="batch-group-sub muted">
                    <span class="run-meta-trunc">{{ entry.summaryText }}</span>
                    <div class="row" style="gap: 6px; flex-shrink: 0">
                      <button
                        v-if="entry.queuedCount > 0"
                        type="button"
                        class="batch-cancel-link"
                        :disabled="batchCancelBusy"
                        @click.stop="cancelBatchQueued(entry.batchId, entry.queuedCount)"
                      >
                        取消排队({{ entry.queuedCount }})
                      </button>
                      <button
                        v-if="entry.counts.running === 0"
                        type="button"
                        class="batch-cancel-link"
                        :disabled="batchDeleteBusy"
                        title="永久删除该批次全部记录（保留 Git 分支与任务进展）"
                        @click.stop="deleteBatchRuns(entry.batchId, entry.counts.total)"
                      >
                        删除整批
                      </button>
                      <span v-if="entry.queuedCount === 0 && entry.counts.running > 0" class="run-meta-time">
                        {{ fmtTime(entry.createdAt) }}
                      </span>
                    </div>
                  </div>

                  <div
                    v-if="entry.counts.total > 0"
                    class="batch-progress-bar"
                    :title="entry.summaryText"
                  >
                    <span
                      v-if="entry.counts.succeeded > 0"
                      class="bp-seg bp-ok"
                      :style="{ flexGrow: entry.counts.succeeded }"
                    />
                    <span
                      v-if="entry.counts.running > 0"
                      class="bp-seg bp-run"
                      :style="{ flexGrow: entry.counts.running }"
                    />
                    <span
                      v-if="entry.counts.waiting + entry.counts.needsReview > 0"
                      class="bp-seg bp-warn"
                      :style="{ flexGrow: entry.counts.waiting + entry.counts.needsReview }"
                    />
                    <span
                      v-if="entry.counts.failed > 0"
                      class="bp-seg bp-err"
                      :style="{ flexGrow: entry.counts.failed }"
                    />
                    <span
                      v-if="entry.counts.queued + entry.counts.canceled > 0"
                      class="bp-seg bp-muted"
                      :style="{ flexGrow: entry.counts.queued + entry.counts.canceled }"
                    />
                  </div>
                </div>

                <div v-if="!isBatchCollapsed(entry)" class="batch-group-items">
                  <div
                    v-for="r in entry.runs"
                    :key="r.id"
                    class="run-item run-item-nested"
                    :class="{ active: r.id === selectedRunId }"
                    :title="`${resolveBatchChildMeta(r).key ? resolveBatchChildMeta(r).key + ' ' : ''}${resolveBatchChildMeta(r).title}`"
                    @click="selectRun(r.id)"
                  >
                    <div class="child-top-row">
                      <div class="child-id-group">
                        <span class="status-dot" :class="statusDotClass(r.status)" />
                        <span v-if="resolveBatchChildMeta(r).key" class="child-key-tag">
                          {{ resolveBatchChildMeta(r).key }}
                        </span>
                        <span v-else class="child-key-tag child-key-fallback">{{ r.id.slice(0, 10) }}</span>
                      </div>
                      <span class="pill queue-pill" :class="statusClass(r.status)">{{ statusLabel(r.status) }}</span>
                    </div>
                    <div class="child-item-title">{{ resolveBatchChildMeta(r).title }}</div>
                  </div>
                </div>
              </div>

              <!-- External Orchestrator Run Card (Multica) -->
              <div
                v-else-if="entry.kind === 'external'"
                class="run-item run-item-standalone run-item-external"
                :class="{ active: entry.extRun.id === selectedExternalRunId }"
                :title="`${entry.extRun.external_key ? entry.extRun.external_key + ' ' : ''}${entry.extRun.title}`"
                @click="selectExternalRun(entry.extRun.id)"
              >
                <div class="run-item-head">
                  <div class="run-title-wrap">
                    <span class="status-dot" :class="statusDotClass(entry.extRun.run_status)" />
                    <span class="ext-provider-tag">{{ externalProviderLabel(entry.extRun.provider) }}</span>
                    <span v-if="entry.extRun.external_key" class="child-key-tag">{{ entry.extRun.external_key }}</span>
                  </div>
                  <span class="pill queue-pill" :class="statusClass(entry.extRun.run_status)">
                    {{ statusLabel(entry.extRun.run_status) }}
                  </span>
                </div>
                <div class="ext-run-title">{{ entry.extRun.title }}</div>
                <div class="run-item-meta muted">
                  <span class="run-meta-trunc">
                    {{
                      entry.extRun.task_title ||
                      entry.extRun.agent_name ||
                      entry.extRun.project_name ||
                      entry.extRun.workspace_name ||
                      '外部执行'
                    }}
                  </span>
                  <span v-if="entry.extRun.duration_sec > 0" class="badge badge-mini">
                    {{ fmtDurationSec(entry.extRun.duration_sec) }}
                  </span>
                  <span class="run-meta-time">
                    {{ fmtTime(entry.extRun.started_at || entry.extRun.completed_at || entry.extRun.synced_at) }}
                  </span>
                </div>
              </div>

              <!-- Standalone Run Card -->
              <div
                v-else
                class="run-item run-item-standalone"
                :class="{ active: entry.run.id === selectedRunId }"
                :title="`${runDisplayTitle(entry.run)} · ${runTemplateLabel(entry.run.template_id)}`"
                @click="selectRun(entry.run.id)"
              >
                <div class="run-item-head">
                  <div class="run-title-wrap">
                    <span class="status-dot" :class="statusDotClass(entry.run.status)" />
                    <strong class="run-item-title">{{ runDisplayTitle(entry.run) }}</strong>
                  </div>
                  <span class="pill queue-pill" :class="statusClass(entry.run.status)">
                    {{ statusLabel(entry.run.status) }}
                  </span>
                </div>
                <div class="run-item-meta muted">
                  <span
                    v-if="entry.run.task_title && entry.run.task_title !== runDisplayTitle(entry.run)"
                    class="run-meta-trunc"
                  >
                    {{ entry.run.task_title }}
                  </span>
                  <span v-else class="run-meta-trunc">{{ runTemplateLabel(entry.run.template_id) }}</span>
                  <span v-if="(entry.run.contract?.repos?.length || 0) > 1" class="badge badge-mini">
                    {{ entry.run.contract.repos!.length }} 仓
                  </span>
                  <span class="run-meta-time">{{ fmtTime(entry.run.created_at) }}</span>
                </div>
              </div>
            </template>
          </div>
        </div>

        <!-- Right: Selected Run Detail -->
        <div class="card stack detail-card">
          <template v-if="selectedExternalRun">
            <div class="detail-header stack" style="gap: 10px">
              <div class="detail-title-row">
                <div class="detail-title-main">
                  <span class="ext-provider-tag ext-provider-tag-lg">
                    {{ externalProviderLabel(selectedExternalRun.provider) }}
                  </span>
                  <span v-if="selectedExternalRun.external_key" class="badge">
                    {{ selectedExternalRun.external_key }}
                  </span>
                  <h3 class="detail-title">{{ selectedExternalRun.title }}</h3>
                  <span class="pill" :class="statusClass(selectedExternalRun.run_status)">
                    {{ statusLabel(selectedExternalRun.run_status) }}
                  </span>
                </div>
                <div class="detail-actions">
                  <a
                    v-if="selectedExternalRun.web_url"
                    :href="selectedExternalRun.web_url"
                    target="_blank"
                    rel="noopener noreferrer"
                    class="ghost ext-open-link"
                  >
                    在 {{ externalProviderLabel(selectedExternalRun.provider) }} 打开 ↗
                  </a>
                  <button
                    v-if="selectedExternalRun.task_id"
                    class="ghost"
                    @click="emit('open-task', selectedExternalRun.task_id)"
                  >
                    查看关联任务
                  </button>
                </div>
              </div>

              <div class="detail-submeta muted">
                <span v-if="selectedExternalRun.workspace_name" class="badge">
                  工作区：{{ selectedExternalRun.workspace_name }}
                </span>
                <span v-if="selectedExternalRun.project_name" class="badge">
                  项目：{{ selectedExternalRun.project_name }}
                </span>
                <span v-if="selectedExternalRun.agent_name" class="badge">
                  Agent：{{ selectedExternalRun.agent_name }}
                </span>
                <span v-if="selectedExternalRun.parent_key">
                  父工单：<code>{{ selectedExternalRun.parent_key }}</code>
                </span>
                <span v-if="selectedExternalRun.issue_status">
                  工单状态：{{ selectedExternalRun.issue_status }}
                </span>
                <span>RunID <code>{{ selectedExternalRun.external_run_id }}</code></span>
              </div>

              <!-- Task Binding Bar -->
              <div class="ext-task-bind-bar">
                <span class="muted" style="font-size: 12.5px; white-space: nowrap">
                  关联 Lagrangian 任务：
                </span>
                <select
                  :value="selectedExternalRun.task_id || ''"
                  :disabled="linkingExternalId === selectedExternalRun.id"
                  style="flex: 1; min-width: 220px"
                  @change="onChangeExternalRunTask(selectedExternalRun, ($event.target as HTMLSelectElement).value)"
                >
                  <option value="">不绑定任务（仍作为个人自动化记录进入周报）</option>
                  <option v-for="t in tasks" :key="t.id" :value="t.id">
                    [{{ t.status }}] {{ t.title }}
                  </option>
                </select>
                <span v-if="selectedExternalRun.task_id" class="badge">
                  {{ selectedExternalRun.link_source === 'manual' ? '手动绑定' : '自动关联' }}
                </span>
              </div>
            </div>

            <div v-if="selectedExternalRun.error_message" class="error-banner">
              执行异常：{{ selectedExternalRun.error_message }}
            </div>

            <div class="ext-kpi-grid">
              <div class="ext-kpi-item">
                <span class="muted">开始时间</span>
                <strong>{{ fmtTime(selectedExternalRun.started_at) }}</strong>
              </div>
              <div class="ext-kpi-item">
                <span class="muted">结束时间</span>
                <strong>{{ fmtTime(selectedExternalRun.completed_at) }}</strong>
              </div>
              <div class="ext-kpi-item">
                <span class="muted">执行耗时</span>
                <strong>{{ fmtDurationSec(selectedExternalRun.duration_sec) }}</strong>
              </div>
              <div class="ext-kpi-item">
                <span class="muted">最近同步</span>
                <strong>{{ fmtTime(selectedExternalRun.synced_at) }}</strong>
              </div>
            </div>

            <div class="stack" style="gap: 8px">
              <strong style="font-size: 13.5px">执行结论摘要</strong>
              <div
                v-if="selectedExternalRun.result_summary"
                class="ext-summary-md markdown-body"
                v-html="renderMarkdown(selectedExternalRun.result_summary)"
              />
              <div v-else class="muted" style="font-size: 13px; padding: 12px 0">
                该次执行暂无返回结论摘要。
              </div>
            </div>
          </template>

          <div v-else-if="!selectedDetail" class="muted" style="padding: 36px 0; text-align: center">
            请选择左侧一条执行记录查看阶段流水线与产物。
          </div>

          <template v-else>
            <!-- Structured Header: Title + Status + Right-Aligned Actions -->
            <div class="detail-header stack" style="gap: 8px">
              <div class="detail-title-row">
                <div class="detail-title-main">
                  <h3 class="detail-title">{{ runDisplayTitle(selectedDetail.run) }}</h3>
                  <span class="pill" :class="statusClass(selectedDetail.run.status)">
                    {{ statusLabel(selectedDetail.run.status) }}
                  </span>
                </div>
                <div class="detail-actions">
                  <button
                    v-if="selectedDetail.run.status === 'queued' && selectedDetail.run.execution_mode === 'local_runner'"
                    class="primary"
                    @click="startRunNow(selectedDetail.run.id)"
                  >
                    立即执行
                  </button>
                  <button
                    v-if="['failed', 'canceled'].includes(selectedDetail.run.status)"
                    class="primary"
                    @click="openResumeModal(selectedDetail.run)"
                  >
                    断点续跑
                  </button>
                  <button
                    v-if="!['running', 'claimed'].includes(selectedDetail.run.status)"
                    class="ghost"
                    @click="openEditRun(selectedDetail)"
                  >
                    编辑任务
                  </button>
                  <button
                    class="ghost"
                    @click="cloneRunToEnqueue(selectedDetail)"
                  >
                    复用流程
                  </button>
                  <button
                    v-if="['queued', 'claimed', 'running', 'waiting_input'].includes(selectedDetail.run.status)"
                    class="danger"
                    @click="cancelRun(selectedDetail.run.id)"
                  >
                    取消执行
                  </button>
                  <button
                    v-if="selectedDetail.run.contract?.batch_id && sameBatchQueuedCount > 0"
                    class="ghost danger"
                    :disabled="batchCancelBusy"
                    @click="cancelBatchQueued(selectedDetail.run.contract.batch_id)"
                  >
                    {{ batchCancelBusy ? '取消中…' : `取消同批排队 (${sameBatchQueuedCount})` }}
                  </button>
                  <button
                    v-if="selectedDetail.run.worktree_path && !selectedDetail.run.worktree_cleaned && !['running', 'claimed'].includes(selectedDetail.run.status)"
                    class="ghost"
                    @click="cleanupWorktree(selectedDetail.run.id)"
                  >
                    清理 Worktree
                  </button>
                  <button
                    v-if="!['running', 'claimed'].includes(selectedDetail.run.status)"
                    class="ghost danger"
                    :disabled="deletingRunId === selectedDetail.run.id"
                    title="永久删除该执行记录并自动清理临时 Worktree（保留 Git 分支与任务进展）"
                    @click="deleteRun(selectedDetail.run)"
                  >
                    {{ deletingRunId === selectedDetail.run.id ? '删除中…' : '删除' }}
                  </button>
                  <button class="ghost" @click="emit('open-task', selectedDetail.run.task_id)">
                    查看任务
                  </button>
                </div>
              </div>

              <div class="detail-submeta muted">
                <span class="badge">{{ runTemplateLabel(selectedDetail.run.template_id) }}</span>
                <span
                  v-if="selectedDetail.run.contract?.batch_id"
                  class="badge batch-badge"
                  :title="`批次标识：${selectedDetail.run.contract.batch_id}`"
                >
                  拆分子任务 · {{ selectedDetail.run.contract.batch_mode === 'parallel' ? '并发' : '串行' }}
                </span>
                <span
                  v-if="selectedDetail.run.contract?.target_env"
                  class="badge env-lock-badge"
                >
                  目标环境：{{ selectedDetail.run.contract.target_env }}
                </span>
                <span v-if="selectedDetail.run.task_title">关联任务：{{ selectedDetail.run.task_title }}</span>
                <span
                  v-if="selectedDetail.run.active_runner_id"
                  class="badge"
                  :title="`实际执行器：${selectedDetail.run.active_runner_id}`"
                >
                  执行器：{{ runnerDisplayName(selectedDetail.run.active_runner_id) }}
                </span>
                <span v-if="(selectedDetail.run.attempt_count || 0) > 1" class="badge">
                  尝试 {{ selectedDetail.run.attempt_count }}/{{ selectedDetail.run.max_attempts || 2 }}
                </span>
                <span
                  v-if="selectedDetail.run.depends_on_run_id"
                  class="badge"
                  style="cursor: pointer"
                  @click="jumpToRunById(selectedDetail.run.depends_on_run_id!)"
                >
                  前置依赖：{{ selectedDetail.run.depends_on_run_id }}
                </span>
                <span v-if="selectedDetail.run.cli_session_id" class="badge" :title="selectedDetail.run.cli_session_id">
                  会话 {{ selectedDetail.run.cli_session_id.slice(0, 8) }}
                </span>
                <span>RunID <code>{{ selectedDetail.run.id }}</code></span>
                <span>{{ selectedDetail.run.execution_mode === 'remote_worker' ? '远端节点: ' + selectedDetail.run.workstation_id : '本机直跑' }}</span>
                <span>{{ policyLabel(selectedDetail.run.delivery_policy) }}</span>
                <span>
                  {{ scheduleLabel(selectedDetail.run.schedule_mode) }}<template v-if="selectedDetail.run.schedule_window">（{{ selectedDetail.run.schedule_window }}）</template>
                </span>
              </div>
            </div>

            <div v-if="selectedDetail.run.error_msg" class="error-banner stack" style="gap: 6px">
              <div class="row" style="justify-content: space-between; align-items: flex-start; gap: 10px; flex-wrap: wrap">
                <div style="min-width: 0; flex: 1">
                  <span v-if="failureCategoryLabel(selectedDetail.run.failure_category)" class="pill st-err" style="margin-right: 8px">
                    {{ failureCategoryLabel(selectedDetail.run.failure_category) }}
                  </span>
                  <span>熔断/异常原因：{{ selectedDetail.run.error_msg }}</span>
                </div>
                <button
                  v-if="['failed', 'canceled'].includes(selectedDetail.run.status)"
                  type="button"
                  class="primary"
                  style="padding: 4px 10px; font-size: 12px; flex-shrink: 0"
                  @click="openResumeModal(selectedDetail.run)"
                >
                  从中断节点续跑
                </button>
              </div>
              <div
                v-if="failureActionHint(selectedDetail.run.failure_category)"
                class="muted"
                style="font-size: 11.5px"
              >
                处置建议：{{ failureActionHint(selectedDetail.run.failure_category) }}
              </div>
            </div>

            <!-- Metadata Panel: Multi-Branch Table or 3-Column Single KPI Strip + Worktree Path Bar -->
            <div class="meta-panel">
              <div v-if="selectedRunBranchRows.length > 1" class="meta-branch-table">
                <div class="meta-branch-head">
                  <span>隔离分支（共 {{ selectedRunBranchRows.length }} 个）</span>
                  <span>提交 SHA</span>
                  <span>Diff 统计</span>
                </div>
                <div
                  v-for="row in selectedRunBranchRows"
                  :key="`${row.repoName}:${row.branch}`"
                  class="meta-branch-row"
                >
                  <div class="meta-branch-name">
                    <span v-if="row.repoName && (selectedDetail.run.contract?.repos?.length || 0) > 1" class="badge badge-mini">
                      {{ row.repoName }}
                    </span>
                    <code>{{ row.branch }}</code>
                  </div>
                  <div class="meta-branch-sha">
                    <code v-if="row.commitSha" class="pill st-ok" :title="row.commitSha">
                      {{ row.commitSha.slice(0, 10) }}
                    </code>
                    <span v-else class="muted">-</span>
                  </div>
                  <div class="meta-branch-diff" :title="row.diffSummary || '无代码变动'">
                    {{ row.diffSummary || '无代码变动' }}
                  </div>
                </div>
              </div>
              <div v-else class="meta-kpi-grid">
                <div class="meta-kpi-cell">
                  <span class="meta-kpi-label">隔离分支</span>
                  <code
                    class="meta-kpi-val"
                    :title="selectedRunBranchRows[0]?.branch || selectedDetail.run.work_branch || '-'"
                  >
                    {{ selectedRunBranchRows[0]?.branch || selectedDetail.run.work_branch || '-' }}
                  </code>
                </div>
                <div class="meta-kpi-cell">
                  <span class="meta-kpi-label">提交 SHA</span>
                  <code class="meta-kpi-val" :title="selectedRunBranchRows[0]?.commitSha || selectedDetail.run.commit_sha || '-'">
                    {{
                      (selectedRunBranchRows[0]?.commitSha || selectedDetail.run.commit_sha)
                        ? (selectedRunBranchRows[0]?.commitSha || selectedDetail.run.commit_sha).slice(0, 12)
                        : '-'
                    }}
                  </code>
                </div>
                <div class="meta-kpi-cell">
                  <span class="meta-kpi-label">Diff 统计</span>
                  <span
                    class="meta-kpi-val"
                    :title="selectedRunBranchRows[0]?.diffSummary || selectedDetail.run.diff_summary || '无代码变动'"
                  >
                    {{ selectedRunBranchRows[0]?.diffSummary || selectedDetail.run.diff_summary || '无代码变动' }}
                  </span>
                </div>
              </div>
              <div class="meta-path-bar">
                <span class="meta-path-label muted">Worktree 现场</span>
                <code class="meta-path-code" :title="selectedDetail.run.worktree_path || '只读/未创建'">
                  {{ selectedDetail.run.worktree_path || '只读/未创建' }}
                </code>
                <span v-if="selectedDetail.run.worktree_cleaned" class="badge">已清理</span>
                <button
                  v-if="selectedDetail.run.worktree_path"
                  type="button"
                  class="ghost meta-copy-btn"
                  @click="copyWorktreePath(selectedDetail.run.worktree_path)"
                >
                  {{ copiedPath ? '已复制' : '复制路径' }}
                </button>
              </div>
            </div>

            <!-- Prominent Final Execution Conclusion (Rendered Markdown) -->
            <div
              v-if="selectedDetail.run.output_md"
              class="result-summary-card stack"
              :class="`result-tone-${selectedDetail.run.status}`"
              style="gap: 10px"
            >
              <div class="row" style="justify-content: space-between; align-items: center; gap: 8px; flex-wrap: wrap">
                <div class="row" style="gap: 8px; align-items: center">
                  <strong style="font-size: 14px">最终执行结果</strong>
                  <span class="pill" :class="statusClass(selectedDetail.run.status)">
                    {{ statusLabel(selectedDetail.run.status) }}
                  </span>
                </div>
                <div class="row" style="gap: 6px">
                  <button
                    type="button"
                    class="ghost meta-copy-btn"
                    @click="showRawOutputMD = !showRawOutputMD"
                  >
                    {{ showRawOutputMD ? '富文本视图' : '查看原文' }}
                  </button>
                  <button
                    type="button"
                    class="ghost meta-copy-btn"
                    @click="expandFinalResult = !expandFinalResult"
                  >
                    {{ expandFinalResult ? '收起全文' : '展开全文' }}
                  </button>
                </div>
              </div>
              <div v-if="finalConclusionLead" class="result-lead-banner">
                {{ finalConclusionLead }}
              </div>
              <template v-if="expandFinalResult">
                <pre v-if="showRawOutputMD" class="md-box" style="margin-top: 0; max-height: 460px">{{ selectedDetail.run.output_md }}</pre>
                <div
                  v-else
                  class="md-rendered"
                  @click="onRunMarkdownClick"
                  v-html="renderMarkdown(selectedDetail.run.output_md)"
                ></div>
                <div v-if="resultImageGallery.length > 0" class="run-gallery-box stack" style="gap: 8px">
                  <div class="row" style="justify-content: space-between; align-items: center">
                    <strong style="font-size: 12.5px">验收截图（{{ resultImageGallery.length }} 张）</strong>
                    <span class="muted" style="font-size: 11.5px">点击缩略图查看大图</span>
                  </div>
                  <div class="run-gallery-grid">
                    <button
                      v-for="img in resultImageGallery"
                      :key="img.rawPath"
                      type="button"
                      class="run-gallery-card"
                      :title="img.label"
                      @click="openRunFilePreview(img.rawPath, img.label)"
                    >
                      <div class="run-gallery-thumb">
                        <img
                          v-if="!brokenGalleryPaths[img.rawPath]"
                          :src="img.url"
                          :alt="img.label"
                          loading="lazy"
                          @error="brokenGalleryPaths[img.rawPath] = true"
                        />
                        <div v-else class="run-gallery-fallback muted">截图不可用</div>
                      </div>
                      <span class="run-gallery-caption">{{ img.label }}</span>
                    </button>
                  </div>
                </div>
              </template>
            </div>

            <!-- Structured Step-by-Step Progress & Per-Step Result Cards -->
            <div v-if="displayStepCards.length > 0" class="stack" style="gap: 8px">
              <div class="row" style="justify-content: space-between; align-items: center; gap: 8px; flex-wrap: wrap">
                <div class="row" style="gap: 8px; align-items: center">
                  <strong style="font-size: 13.5px">分步执行进度与结果</strong>
                  <span class="muted" style="font-size: 12px">
                    <template v-if="stepProgressStats.runningSeq > 0">
                      正在执行第 {{ stepProgressStats.runningSeq }} / {{ stepProgressStats.total }} 步
                    </template>
                    <template v-else-if="stepProgressStats.waiting > 0">
                      挂起等待人工决策（已完成 {{ stepProgressStats.passed }} / {{ stepProgressStats.total }} 步）
                    </template>
                    <template v-else>
                      已完成 {{ stepProgressStats.passed }} / {{ stepProgressStats.total }} 步
                    </template>
                  </span>
                </div>
                <span class="muted" style="font-size: 11.5px">点击任意步骤展开该步详细结果或实时日志</span>
              </div>

              <!-- Segmented Step Progress Track -->
              <div class="step-track" :title="`共 ${stepProgressStats.total} 步`">
                <div
                  v-for="s in displayStepCards"
                  :key="'seg:' + s.key"
                  class="step-track-seg"
                  :class="`seg-${s.status}`"
                  :title="`#${s.seq} ${s.title}（${statusLabel(s.status)}）`"
                ></div>
              </div>

              <div
                v-for="s in displayStepCards"
                :key="s.key"
                class="step-result-card"
                :class="[`step-st-${s.status}`, { expanded: expandedStage === s.key }]"
                @click="toggleStageExpand(s.key)"
              >
                <div class="step-card-head">
                  <div class="step-card-title-row">
                    <span class="step-icon" :class="`icon-${s.status}`">{{ stepIcon(s.status) }}</span>
                    <span class="badge badge-mini">#{{ s.seq }}</span>
                    <strong class="step-card-title">{{ s.title }}</strong>
                    <span v-if="s.isLive" class="live-log-badge">实时日志</span>
                  </div>
                  <div class="row" style="gap: 8px; align-items: center; flex-shrink: 0">
                    <span v-if="s.duration" class="muted tabular" style="font-size: 11.5px">{{ s.duration }}</span>
                    <span class="pill" :class="statusClass(s.status)">{{ statusLabel(s.status) }}</span>
                  </div>
                </div>
                <div v-if="s.summary" class="step-summary-line">
                  {{ s.summary }}
                </div>
                <div
                  v-if="expandedStage === s.key && (s.detailText || s.isLive)"
                  class="step-detail-body"
                  @click.stop
                >
                  <div v-if="!s.isRawLogOnly && s.detailText" class="row" style="justify-content: flex-end; margin-bottom: 6px">
                    <button
                      type="button"
                      class="ghost meta-copy-btn"
                      @click="toggleStepRawMode(s.key)"
                    >
                      {{ stepRawMode[s.key] ? '富文本视图' : '查看原始文本' }}
                    </button>
                  </div>
                  <pre
                    v-if="s.isRawLogOnly || stepRawMode[s.key]"
                    class="stage-log"
                    :class="{ 'stage-log-live': s.isLive }"
                    style="margin-top: 0"
                  >{{ s.detailText || '等待 AI 产生首段实时输出（每 2 秒自动刷新）…' }}</pre>
                  <div
                    v-else
                    class="md-rendered md-rendered-compact"
                    @click="onRunMarkdownClick"
                    v-html="renderMarkdown(s.detailText)"
                  ></div>
                </div>
              </div>
            </div>

            <!-- Multi-Repo Coordinated Breakdown -->
            <div
              v-if="(selectedDetail.run.contract?.repos?.length || 0) > 1"
              class="ctx-detail-box stack"
              style="gap: 6px"
            >
              <strong style="font-size: 13px">
                多仓协同明细（共 {{ selectedDetail.run.contract.repos!.length }} 个仓库）
              </strong>
              <template v-for="rt in selectedDetail.run.contract.repos" :key="rt.repo_path">
                <!-- Repo with multiple branches: expandable-free clear sub-rows per branch -->
                <div v-if="repoBranchRows(rt).length > 1" class="repo-detail-multi">
                  <div class="repo-detail-multi-head">
                    <div class="repo-detail-left">
                      <span class="badge">{{ rt.repo_name }}</span>
                      <span class="muted" style="font-size: 12px">
                        基线 <code>{{ rt.base_branch || 'HEAD' }}</code> · 共 {{ repoBranchRows(rt).length }} 个分支
                      </span>
                    </div>
                    <div class="repo-detail-right muted" :title="rt.repo_path">
                      {{ rt.repo_path }}
                    </div>
                  </div>
                  <div
                    v-for="br in repoBranchRows(rt)"
                    :key="br.branch"
                    class="repo-branch-subrow"
                  >
                    <div class="repo-detail-left">
                      <span class="muted" style="font-size: 12px">→</span>
                      <code style="font-size: 12px">{{ br.branch }}</code>
                      <code v-if="br.commitSha" class="pill st-ok" :title="br.commitSha">
                        {{ br.commitSha.slice(0, 10) }}
                      </code>
                      <span v-else class="muted" style="font-size: 12px">未产生提交</span>
                    </div>
                    <div class="repo-detail-right muted" :title="br.diffSummary || '无代码变动'">
                      {{ br.diffSummary || '无代码变动' }}
                    </div>
                  </div>
                </div>

                <!-- Standard single-branch or untouched repo row -->
                <div v-else class="repo-detail-row">
                  <div class="repo-detail-left">
                    <span class="badge">{{ rt.repo_name }}</span>
                    <span class="muted" style="font-size: 12px">
                      基线 <code>{{ rt.base_branch || 'HEAD' }}</code>
                      <template v-if="repoBranchRows(rt)[0]?.branch">
                        → <code>{{ repoBranchRows(rt)[0].branch }}</code>
                      </template>
                    </span>
                    <code v-if="repoBranchRows(rt)[0]?.commitSha || rt.commit_sha" class="pill st-ok">
                      {{ (repoBranchRows(rt)[0]?.commitSha || rt.commit_sha || '').slice(0, 10) }}
                    </code>
                    <span v-else class="muted" style="font-size: 12px">未产生提交</span>
                  </div>
                  <div
                    class="repo-detail-right muted"
                    :title="repoBranchRows(rt)[0]?.diffSummary || rt.diff_summary || rt.repo_path"
                  >
                    {{ repoBranchRows(rt)[0]?.diffSummary || rt.diff_summary || rt.repo_path }}
                  </div>
                </div>
              </template>
            </div>

            <!-- Mounted Requirement Description & Context Summary -->
            <div
              v-if="
                selectedDetail.run.contract?.description ||
                selectedDetail.run.contract?.issue_refs?.length ||
                selectedDetail.run.contract?.knowledge_refs?.length ||
                selectedDetail.run.contract?.attachment_ids?.length
              "
              class="ctx-detail-box stack"
              style="gap: 8px"
            >
              <div class="row" style="gap: 6px; flex-wrap: wrap; align-items: center">
                <strong style="font-size: 13px">需求说明与挂载上下文</strong>
                <span
                  v-for="ir in selectedDetail.run.contract?.issue_refs || []"
                  :key="ir.key"
                  class="badge"
                >
                  工单：{{ ir.key }}
                </span>
                <span
                  v-for="kr in selectedDetail.run.contract?.knowledge_refs || []"
                  :key="kr.kb_id + ':' + kr.rel_path"
                  class="badge"
                >
                  文档：{{ kr.title || kr.rel_path }}
                </span>
                <span
                  v-if="selectedDetail.run.contract?.attachment_ids?.length"
                  class="badge"
                >
                  附件 {{ selectedDetail.run.contract.attachment_ids.length }} 个
                </span>
              </div>
              <pre v-if="selectedDetail.run.contract?.description" class="md-box" style="margin-top: 0; max-height: 180px">{{ selectedDetail.run.contract.description }}</pre>
            </div>

            <!-- Decisions History for this Run -->
            <div v-if="selectedDetail.decisions && selectedDetail.decisions.length > 0" class="stack" style="gap: 6px">
              <strong style="font-size: 13px">人工决策记录（{{ selectedDetail.decisions.length }}）</strong>
              <div
                v-for="dec in selectedDetail.decisions"
                :key="dec.id"
                class="decision-card stack"
                style="gap: 6px"
              >
                <div class="row" style="justify-content: space-between; gap: 8px; flex-wrap: wrap">
                  <div class="row" style="gap: 8px; align-items: center">
                    <span class="decision-code">{{ dec.short_code }}</span>
                    <span class="badge">{{ dec.stage_name }}</span>
                    <span
                      class="pill"
                      :class="dec.status === 'answered' ? 'st-ok' : dec.status === 'canceled' ? 'st-err' : 'st-warn'"
                    >
                      {{ decisionStatusLabel(dec.status) }}
                    </span>
                  </div>
                  <span class="muted" style="font-size: 11.5px">{{ fmtTime(dec.answered_at || dec.created_at) }}</span>
                </div>
                <div class="decision-question">{{ dec.question }}</div>
                <div v-if="dec.answer" class="muted" style="font-size: 12.5px">
                  决策结果：<strong style="color: var(--text-primary)">{{ dec.answer }}</strong>
                  <span v-if="dec.answered_by">（来源：{{ dec.answered_by }}）</span>
                </div>
              </div>
            </div>

            <!-- Independent Review -->
            <div v-if="selectedDetail.run.review_md" class="ctx-detail-box stack" style="gap: 8px">
              <strong style="font-size: 13px">
                独立审校结论
                <span class="pill" :class="selectedDetail.run.review_passed ? 'st-ok' : 'st-warn'" style="margin-left: 6px">
                  {{ selectedDetail.run.review_passed ? '审校通过' : '建议人工复核' }}
                </span>
              </strong>
              <div
                class="md-rendered md-rendered-compact"
                @click="onRunMarkdownClick"
                v-html="renderMarkdown(selectedDetail.run.review_md)"
              ></div>
            </div>

            <!-- Structured Live Execution Event Timeline (Phase 2) -->
            <div v-if="selectedDetail.events && selectedDetail.events.length > 0" class="stack event-timeline-box" style="gap: 8px">
              <div class="row" style="justify-content: space-between; align-items: center">
                <strong style="font-size: 13px">
                  结构化执行事件流（{{ selectedDetail.events.length }}）
                </strong>
                <button type="button" class="ghost" style="padding: 2px 8px; font-size: 12px" @click="showEventTimeline = !showEventTimeline">
                  {{ showEventTimeline ? '收起事件流' : '展开事件流' }}
                </button>
              </div>
              <div v-if="showEventTimeline" class="event-timeline-list">
                <div v-for="ev in selectedDetail.events" :key="ev.id" class="event-timeline-row">
                  <div class="row" style="justify-content: space-between; gap: 8px; align-items: center; flex-wrap: wrap">
                    <div class="row" style="gap: 6px; align-items: center; min-width: 0">
                      <span class="pill queue-pill" :class="eventKindMeta(ev.kind).cls">
                        {{ eventKindMeta(ev.kind).label }}
                      </span>
                      <strong class="event-title">{{ ev.title || ev.kind }}</strong>
                      <span v-if="ev.stage" class="muted" style="font-size: 11.5px">{{ ev.stage }}</span>
                    </div>
                    <span class="muted" style="font-size: 11px; flex-shrink: 0">{{ fmtTime(ev.created_at) }}</span>
                  </div>
                  <pre v-if="ev.body" class="event-body">{{ ev.body }}</pre>
                </div>
              </div>
            </div>

            <!-- Mid-Run Live Steering Bar (Phase 2) -->
            <div
              v-if="['running', 'claimed', 'waiting_input', 'failed', 'canceled'].includes(selectedDetail.run.status)"
              class="steer-bar-box stack"
              style="gap: 6px"
            >
              <strong style="font-size: 12.5px">
                {{
                  ['running', 'claimed'].includes(selectedDetail.run.status)
                    ? '运行中即时插话纠偏（发送后将优雅中止当前回合，保留工作区与会话立刻按新指令续跑）'
                    : selectedDetail.run.status === 'waiting_input'
                      ? '回复挂起决策并继续执行'
                      : '附带补充指令一键断点续跑'
                }}
              </strong>
              <div class="row" style="gap: 8px">
                <input
                  v-model="steerInput"
                  style="flex: 1"
                  placeholder="输入纠偏指令、补充上下文或下一步要求，回车发送…"
                  @keyup.enter="submitSteer"
                />
                <button
                  type="button"
                  class="primary"
                  :disabled="steerBusy || !steerInput.trim()"
                  @click="submitSteer"
                >
                  {{ steerBusy ? '发送中…' : '发送指令' }}
                </button>
              </div>
            </div>
          </template>
        </div>
      </div>
    </template>

    <!-- ==================== TAB 3: RECURRING CRON SCHEDULES (AUTOPILOT) ==================== -->
    <template v-else-if="subTab === 'schedules'">
      <div class="runner-tab-scroll stack" style="gap: 14px">
      <div class="card row runner-subhead-card" style="justify-content: space-between; align-items: center; flex-wrap: wrap; gap: 10px">
        <div class="row" style="gap: 8px; flex-wrap: wrap; align-items: center">
          <strong>周期定时编排（Autopilot · {{ schedules.length }}）</strong>
          <span class="muted" style="font-size: 12px">按 Cron 周期自动调度，默认防重叠跳过</span>
        </div>
        <button class="primary" @click="openCreateSchedule">+ 新建定时编排</button>
      </div>

      <div v-if="schedules.length === 0" class="card muted" style="padding: 28px; text-align: center; font-size: 13px">
        暂无定时编排，点击「+ 新建定时编排」创建周期巡检或夜间回归任务。
      </div>

      <div v-else class="tpl-grid">
        <div v-for="sc in schedules" :key="sc.id" class="card stack" style="gap: 8px">
          <div class="row" style="justify-content: space-between; align-items: flex-start; gap: 8px">
            <div>
              <strong>{{ sc.name }}</strong>
              <div class="row" style="gap: 6px; margin-top: 4px; flex-wrap: wrap">
                <span class="badge"><code>{{ sc.cron_expr }}</code></span>
                <span class="pill" :class="sc.enabled ? 'st-ok' : 'st-muted'">
                  {{ sc.enabled ? '已启用' : '已暂停' }}
                </span>
                <span class="badge">{{ sc.overlap_policy === 'allow' ? '允许重叠' : '防重叠跳过' }}</span>
              </div>
            </div>
            <div class="row" style="gap: 6px; flex-wrap: wrap">
              <button
                class="primary"
                style="padding: 4px 10px; font-size: 12px"
                :disabled="triggeringScheduleId === sc.id"
                @click="triggerScheduleNow(sc)"
              >
                {{ triggeringScheduleId === sc.id ? '触发中…' : '立即触发' }}
              </button>
              <button class="ghost" style="padding: 4px 10px; font-size: 12px" @click="toggleScheduleEnabled(sc)">
                {{ sc.enabled ? '暂停' : '启用' }}
              </button>
              <button class="ghost" style="padding: 4px 10px; font-size: 12px" @click="openEditSchedule(sc)">编辑</button>
              <button class="danger" style="padding: 4px 10px; font-size: 12px" @click="deleteSchedule(sc)">删除</button>
            </div>
          </div>
          <div class="muted" style="font-size: 12.5px; display: flex; flex-wrap: wrap; gap: 6px 14px">
            <span v-if="sc.task_title">关联任务：{{ sc.task_title }}</span>
            <span v-if="sc.runner_name">执行器：{{ sc.runner_name }}</span>
            <span>模板：{{ runTemplateLabel(sc.template_id) }}</span>
            <span v-if="sc.contract?.target_env">目标环境：{{ sc.contract.target_env }}</span>
          </div>
          <div v-if="sc.contract?.goal" style="font-size: 12.5px; color: var(--text-secondary)">
            目标：{{ sc.contract.goal }}
          </div>
          <div v-if="sc.last_run_id" class="row muted" style="font-size: 12px; gap: 10px; align-items: center">
            <span>最近触发：{{ fmtTime(sc.last_triggered_at) }}</span>
            <button type="button" class="ghost" style="padding: 2px 8px; font-size: 11.5px" @click="jumpToRunById(sc.last_run_id)">
              查看记录 {{ sc.last_run_id }}（{{ statusLabel(sc.last_run_status || 'queued') }}）
            </button>
          </div>
        </div>
      </div>
      </div>
    </template>

    <!-- ==================== TAB 2: KB SSOT + BUILT-IN + CUSTOM TEMPLATES ==================== -->
    <template v-else-if="subTab === 'templates'">
      <div class="runner-tab-scroll stack" style="gap: 14px">
      <div class="card row runner-subhead-card" style="justify-content: space-between; gap: 12px; flex-wrap: wrap">
        <div class="row" style="gap: 8px; flex-wrap: wrap; align-items: center">
          <strong>工作流执行模板（{{ templates.length }}）</strong>
          <span class="muted" style="font-size: 12px">知识库只读真源 · 仅 verified 允许下发</span>
        </div>
        <div class="row" style="gap: 8px">
          <button class="ghost" :disabled="syncingKBTemplates" @click="syncKBTemplatesNow">
            {{ syncingKBTemplates ? '同步中...' : '从知识库同步模板' }}
          </button>
          <button class="primary" @click="openCreateTemplate">新建自定义模板</button>
        </div>
      </div>

      <div class="tpl-grid">
        <div v-for="t in templates" :key="t.id" class="card stack" style="gap: 8px">
          <div class="row" style="justify-content: space-between; align-items: flex-start; gap: 8px">
            <div>
              <strong>{{ t.name }}</strong>
              <div class="row" style="gap: 6px; margin-top: 4px; flex-wrap: wrap">
                <span class="badge">{{ t.id }}</span>
                <span v-if="t.source_kind === 'knowledge_base'" class="badge" style="background: rgba(56,189,248,0.16); color: #7dd3fc">
                  知识库真源 · 只读
                </span>
                <span v-else class="badge">{{ t.builtin ? '内置可定制' : '自定义' }}</span>
                <span
                  v-if="t.source_kind === 'knowledge_base'"
                  class="badge"
                  :style="
                    t.verification_status === 'verified'
                      ? 'background: rgba(63,185,80,0.18); color: #7ee787'
                      : t.verification_status === 'deprecated'
                        ? 'background: rgba(139,148,158,0.18); color: #8b949e'
                        : 'background: rgba(210,153,34,0.18); color: #f2cc60'
                  "
                >
                  {{
                    t.verification_status === 'verified'
                      ? '已核验'
                      : t.verification_status === 'deprecated'
                        ? '已废弃'
                        : '草稿 · 待核验'
                  }}
                </span>
                <span class="badge">{{ t.workspace_mode === 'readonly' ? '只读零改动' : 'Worktree 隔离' }}</span>
              </div>
            </div>
            <div class="row" style="gap: 6px; flex-wrap: wrap; justify-content: flex-end">
              <button
                class="primary"
                :disabled="t.verification_status === 'deprecated'"
                @click="openContractDispatch(t)"
              >
                按契约发起 / 下发
              </button>
              <template v-if="!t.readonly">
                <button class="ghost" @click="openEditTemplate(t)">自定义编辑</button>
                <button v-if="t.builtin" class="ghost" @click="resetTemplate(t.id)">恢复默认</button>
                <button v-else class="ghost danger" @click="deleteTemplate(t.id)">删除</button>
              </template>
            </div>
          </div>
          <div class="muted" style="font-size: 12px">{{ t.description }}</div>
          <div
            v-if="t.source_rel_path || t.contract_spec?.inputs?.length || t.contract_spec?.preflight_checks?.length"
            class="row muted"
            style="font-size: 11px; gap: 10px; flex-wrap: wrap"
          >
            <span v-if="t.source_rel_path">真源：<code>{{ t.source_rel_path }}</code></span>
            <span v-if="t.contract_spec?.inputs?.length">
              入参：{{ t.contract_spec.inputs.length }} 项（必填 {{ t.contract_spec.inputs.filter((x) => x.required).length }}）
            </span>
            <span v-if="t.contract_spec?.preflight_checks?.length">
              前置门禁：{{ t.contract_spec.preflight_checks.length }} 项
            </span>
            <span v-if="t.contract_spec?.targets?.length">
              入口：{{ t.contract_spec.targets.join(' / ') }}
            </span>
          </div>
          <div class="mini-flow">
            <template v-if="t.steps?.length">
              <template v-for="(st, idx) in t.steps.filter((x) => x.enabled)" :key="st.id || idx">
                <span v-if="idx > 0" class="mini-flow-arrow" aria-hidden="true">→</span>
                <span class="mini-flow-node">{{ st.name }}</span>
              </template>
              <span class="badge" style="font-size: 10.5px">
                {{ t.step_execution_mode === 'single_session' ? '自由步骤 · 单次会话' : '自由步骤 · 逐节点' }}
              </span>
            </template>
            <template v-else>
              <template v-for="(stKey, idx) in t.stages || []" :key="stKey">
                <span v-if="idx > 0" class="mini-flow-arrow" aria-hidden="true">→</span>
                <span class="mini-flow-node">{{ stageLabel(stKey) }}</span>
              </template>
              <span
                v-if="t.max_fix_rounds > 0 && (t.stages || []).includes('execute') && (t.stages || []).includes('verify_gate')"
                class="mini-flow-loop"
                title="命令门禁失败时自动退回 Agent 执行修复"
              >
                ↩ 自动修 {{ t.max_fix_rounds }} 轮
              </span>
            </template>
          </div>
          <div class="row muted" style="font-size: 11px; gap: 10px; flex-wrap: wrap">
            <span>改动上限：{{ t.max_diff_files }} 文件 / {{ t.max_diff_lines }} 行</span>
            <span>自动修复：{{ t.max_fix_rounds }} 轮</span>
            <span>交付：{{ policyLabel(t.delivery_policy) }}</span>
          </div>
          <div
            v-if="templateMetricsMap[t.id]"
            class="row tpl-metrics-row"
          >
            <span class="badge">历史执行 {{ templateMetricsMap[t.id].total_runs }} 次</span>
            <span
              v-if="templateMetricsMap[t.id].completed_runs > 0"
              class="pill"
              :class="
                templateMetricsMap[t.id].success_rate >= 80
                  ? 'st-ok'
                  : templateMetricsMap[t.id].success_rate >= 55
                    ? 'st-warn'
                    : 'st-err'
              "
            >
              成功率 {{ templateMetricsMap[t.id].success_rate.toFixed(1) }}%
            </span>
            <span v-if="templateMetricsMap[t.id].avg_duration_sec > 0" class="badge">
              均耗 {{ fmtDurationSec(templateMetricsMap[t.id].avg_duration_sec) }}
            </span>
            <span v-if="templateMetricsMap[t.id].top_failure_label" class="pill st-err">
              常见失败：{{ templateMetricsMap[t.id].top_failure_label }}
            </span>
          </div>
        </div>
      </div>
      </div>

      <WorkflowTemplateModal
        v-model="tplForm"
        :open="!!editingTemplateId"
        :is-creating="isCreatingTemplate"
        :is-builtin="editingTemplateBuiltin"
        :busy="tplBusy"
        :llm-profiles="llmProfiles"
        @close="editingTemplateId = ''"
        @save="saveTemplate"
        @reset="resetTemplate(editingTemplateId)"
      />

      <!-- Contract-Validated Template Dispatch Modal (Lagrangian Runner / Multica / Agent Direct) -->
      <div
        v-if="contractDispatchTpl"
        class="lg-modal-backdrop"
        @click.self="contractDispatchTpl = null"
      >
        <div class="lg-modal-card" style="width: min(820px, 96vw); max-height: 90vh; overflow-y: auto">
          <div class="lg-modal-head">
            <div>
              <h3>按模板契约发起 / 下发：{{ contractDispatchTpl.name }}</h3>
              <div class="muted" style="font-size: 12px">
                模板 ID：<code>{{ contractDispatchTpl.id }}</code>
                <span v-if="contractDispatchTpl.source_rel_path"> · 真源：<code>{{ contractDispatchTpl.source_rel_path }}</code></span>
              </div>
            </div>
            <button class="ghost" @click="contractDispatchTpl = null">关闭</button>
          </div>

          <div class="lg-modal-body stack" style="gap: 14px">
            <div
              v-if="contractDispatchTpl.source_kind === 'knowledge_base' && contractDispatchTpl.verification_status !== 'verified'"
              class="card"
              style="border-color: rgba(210,153,34,0.6); background: rgba(210,153,34,0.1); font-size: 12.5px"
            >
              该模板当前状态为 <strong>{{ contractDispatchTpl.verification_status }}</strong>（尚未人工核验）。你可以先预览渲染效果，但需在知识库中将 Frontmatter 改为 <code>status: verified</code> 并重新同步后才能正式下发。
            </div>

            <div class="row" style="gap: 10px; flex-wrap: wrap">
              <label class="field" style="min-width: 220px; flex: 1">
                <span>执行目标入口</span>
                <select v-model="contractDispatchTarget">
                  <option value="multica">直接下发到 Multica</option>
                  <option value="lagrangian_runner">启动 Lagrangian 自动执行</option>
                  <option value="agent_direct">仅校验并渲染标准单（复制给 Agent 直跑）</option>
                </select>
              </label>
              <label class="field" style="min-width: 220px; flex: 1">
                <span>
                  关联 Lagrangian 任务
                  <span v-if="contractDispatchTarget === 'lagrangian_runner'" style="color: #f85149; margin-left: 4px">* 必填</span>
                  <span v-else>（可选）</span>
                </span>
                <select v-model="contractTaskId">
                  <option value="">
                    {{ contractDispatchTarget === 'lagrangian_runner' ? '（请选择关联任务）' : '（不指定，交由自动归类关联）' }}
                  </option>
                  <option v-for="tk in tasks" :key="tk.id" :value="tk.id">{{ tk.title }}</option>
                </select>
              </label>
            </div>

            <!-- Single vs Batch Dispatch Mode -->
            <div v-if="contractDispatchTpl.contract_spec?.inputs?.length" class="row" style="gap: 10px; align-items: center; flex-wrap: wrap">
              <div class="row" style="gap: 6px">
                <button
                  type="button"
                  :class="contractBatchEnabled ? 'ghost' : 'primary'"
                  style="padding: 4px 10px; font-size: 12px"
                  @click="toggleContractBatch(false)"
                >
                  单条发起
                </button>
                <button
                  type="button"
                  :class="contractBatchEnabled ? 'primary' : 'ghost'"
                  style="padding: 4px 10px; font-size: 12px"
                  @click="toggleContractBatch(true)"
                >
                  批量拆单（混排多条独立任务）
                </button>
              </div>
              <label
                v-if="contractBatchEnabled && contractDispatchTarget === 'lagrangian_runner'"
                class="row"
                style="gap: 6px; font-size: 12px"
              >
                <span class="muted">批次执行策略：</span>
                <select v-model="contractBatchMode" style="width: auto; padding: 4px 8px; font-size: 12px">
                  <option value="parallel">改码并行 + 环境锁串行（默认）</option>
                  <option value="serial">整批串行</option>
                </select>
              </label>
            </div>

            <label class="field">
              <span>自定义任务标题（可选，留空自动按模板 title_template 渲染）</span>
              <input v-model="contractTitleOverride" type="text" placeholder="留空使用模板默认标题" />
            </label>

            <!-- Dynamic typed inputs from contract_spec.inputs -->
            <div v-if="contractDispatchTpl.contract_spec?.inputs?.length" class="sub-card stack" style="gap: 10px">
              <strong>
                {{ contractBatchEnabled ? '公共共享入参（整批复用；留空字段在下方逐条填写）' : '模板必填/可选入参（提交前强校验）' }}
              </strong>
              <div
                v-for="field in contractDispatchTpl.contract_spec.inputs"
                :key="field.name"
                class="field"
              >
                <span>
                  {{ field.label || field.name }}
                  <code style="font-size: 11px; margin-left: 4px">{{ field.name }}</code>
                  <span v-if="field.required && !contractBatchEnabled" style="color: #f85149; margin-left: 4px">* 必填</span>
                  <span v-else-if="field.required && contractBatchEnabled" class="muted" style="font-size: 11px; margin-left: 4px">（公共留空则逐条必填）</span>
                </span>
                <select v-if="field.type === 'enum'" v-model="contractInputs[field.name]">
                  <option value="">（请选择）</option>
                  <option v-for="opt in field.options || []" :key="opt" :value="opt">{{ opt }}</option>
                </select>
                <label v-else-if="field.type === 'boolean'" class="row" style="gap: 8px; cursor: pointer">
                  <input v-model="contractInputs[field.name]" type="checkbox" style="width: auto" />
                  <span class="muted" style="font-size: 12px">{{ field.description || '启用' }}</span>
                </label>
                <textarea
                  v-else-if="field.type === 'string_list'"
                  v-model="contractInputs[field.name]"
                  rows="2"
                  :placeholder="field.placeholder || '每行或逗号分隔多项'"
                />
                <input
                  v-else-if="field.type === 'number'"
                  v-model="contractInputs[field.name]"
                  type="number"
                  :placeholder="field.placeholder || ''"
                />
                <input
                  v-else
                  v-model="contractInputs[field.name]"
                  type="text"
                  :placeholder="field.placeholder || ''"
                />
                <span v-if="field.description && field.type !== 'boolean'" class="muted" style="font-size: 11.5px">
                  {{ field.description }}
                </span>
              </div>
            </div>

            <!-- Batch Items Per-Row Editor -->
            <div v-if="contractBatchEnabled && contractDispatchTpl.contract_spec?.inputs?.length" class="sub-card stack" style="gap: 10px">
              <div class="row" style="justify-content: space-between; align-items: center; flex-wrap: wrap; gap: 8px">
                <strong>逐条任务明细（共 {{ contractBatchRows.length }} 条 · 原子校验后拆成独立子任务）</strong>
                <button type="button" class="ghost" style="padding: 4px 10px; font-size: 12px" @click="addContractBatchRow">
                  + 添加一条
                </button>
              </div>
              <div v-if="contractBatchPrimaryField" class="row" style="gap: 8px; align-items: flex-end">
                <label class="field" style="flex: 1">
                  <span style="font-size: 12px">快捷批量生成（每行 1 个「{{ contractBatchPrimaryField.label || contractBatchPrimaryField.name }}」）</span>
                  <textarea
                    v-model="contractBatchQuickPaste"
                    rows="2"
                    :placeholder="`每行粘贴一个，例如：\n${contractBatchPrimaryField.placeholder || 'ITEM-1'}`"
                  />
                </label>
                <button
                  type="button"
                  class="ghost"
                  style="padding: 6px 10px; font-size: 12px; white-space: nowrap"
                  @click="applyBatchQuickPaste"
                >
                  按行生成明细
                </button>
              </div>
              <div
                v-for="(row, rIdx) in contractBatchRows"
                :key="rIdx"
                class="card stack"
                style="gap: 8px; padding: 10px"
              >
                <div class="row" style="justify-content: space-between; align-items: center">
                  <strong style="font-size: 12.5px">第 {{ rIdx + 1 }} 条</strong>
                  <button
                    v-if="contractBatchRows.length > 1"
                    type="button"
                    class="ghost"
                    style="padding: 2px 8px; font-size: 11.5px; color: #f85149"
                    @click="removeContractBatchRow(rIdx)"
                  >
                    删除
                  </button>
                </div>
                <div style="display: grid; grid-template-columns: repeat(auto-fit, minmax(220px, 1fr)); gap: 8px">
                  <div
                    v-for="field in contractDispatchTpl.contract_spec.inputs.filter((f) => f.type !== 'boolean' && !contractSharedFilledFields.has(f.name))"
                    :key="field.name"
                    class="field"
                  >
                    <span style="font-size: 12px">
                      {{ field.label || field.name }}
                      <span v-if="field.required" style="color: #f85149; margin-left: 2px">*</span>
                    </span>
                    <select v-if="field.type === 'enum'" v-model="row[field.name]">
                      <option value="">（沿用公共/默认）</option>
                      <option v-for="opt in field.options || []" :key="opt" :value="opt">{{ opt }}</option>
                    </select>
                    <textarea
                      v-else-if="field.type === 'string_list'"
                      v-model="row[field.name]"
                      rows="1"
                      :placeholder="field.placeholder || '留空沿用公共入参'"
                    />
                    <input
                      v-else-if="field.type === 'number'"
                      v-model="row[field.name]"
                      type="number"
                      :placeholder="field.placeholder || '留空沿用公共入参'"
                    />
                    <input
                      v-else
                      v-model="row[field.name]"
                      type="text"
                      :placeholder="field.placeholder || '留空沿用公共入参'"
                    />
                  </div>
                </div>
                <details v-if="contractSharedFilledFields.size > 0" style="font-size: 12px">
                  <summary class="muted" style="cursor: pointer">覆盖已填公共入参（{{ contractSharedFilledFields.size }} 项）</summary>
                  <div style="display: grid; grid-template-columns: repeat(auto-fit, minmax(200px, 1fr)); gap: 8px; margin-top: 8px">
                    <div
                      v-for="field in contractDispatchTpl.contract_spec.inputs.filter((f) => f.type !== 'boolean' && contractSharedFilledFields.has(f.name))"
                      :key="field.name"
                      class="field"
                    >
                      <span style="font-size: 11.5px">{{ field.label || field.name }}</span>
                      <input v-model="row[field.name]" type="text" placeholder="留空沿用公共入参" />
                    </div>
                  </div>
                </details>
              </div>
            </div>

            <!-- Target-specific options: Multica -->
            <div v-if="contractDispatchTarget === 'multica'" class="sub-card stack" style="gap: 10px">
              <strong>Multica 下发目标</strong>
              <div v-if="contractOrchLoading" class="muted" style="font-size: 12px">正在读取 Multica 工作区与 Agent 列表...</div>
              <div class="row" style="gap: 10px; flex-wrap: wrap">
                <label class="field" style="flex: 1; min-width: 170px">
                  <span>编排连接</span>
                  <select v-model="contractOrchConnId">
                    <option v-for="c in contractOrchTargets" :key="c.connection_id" :value="c.connection_id">
                      {{ c.connection_name }}（{{ c.driver }}）
                    </option>
                  </select>
                </label>
                <label class="field" style="flex: 1; min-width: 170px">
                  <span>工作区</span>
                  <select v-if="activeOrchConn?.workspaces?.length" v-model="contractOrchWorkspace">
                    <option v-for="ws in activeOrchConn.workspaces" :key="ws.workspace.id" :value="ws.workspace.name">
                      {{ ws.workspace.name }}
                    </option>
                  </select>
                  <input v-else v-model="contractOrchWorkspace" type="text" placeholder="工作区名称" />
                </label>
                <label class="field" style="flex: 1; min-width: 170px">
                  <span>执行 Agent</span>
                  <select v-if="activeOrchWorkspace?.agents?.length" v-model="contractOrchAgent">
                    <option value="">（不指派）</option>
                    <option v-for="ag in activeOrchWorkspace.agents" :key="ag.id" :value="ag.name">
                      {{ ag.name }}
                    </option>
                  </select>
                  <input v-else v-model="contractOrchAgent" type="text" placeholder="Agent 名称（如 auto-test）" />
                </label>
              </div>
              <div class="row" style="gap: 10px; flex-wrap: wrap">
                <label class="field" style="flex: 1; min-width: 180px">
                  <span>父任务编号（可选）</span>
                  <input v-model="contractOrchParent" type="text" placeholder="例如 CLOUD-287" />
                </label>
                <label class="field" style="flex: 1; min-width: 180px">
                  <span>项目（可选）</span>
                  <select v-if="activeOrchWorkspace?.projects?.length" v-model="contractOrchProject">
                    <option value="">（不指定）</option>
                    <option v-for="pr in activeOrchWorkspace.projects" :key="pr.id" :value="pr.name">
                      {{ pr.name }}
                    </option>
                  </select>
                  <input v-else v-model="contractOrchProject" type="text" placeholder="项目名称" />
                </label>
              </div>
            </div>

            <!-- Target-specific options: Lagrangian Runner -->
            <div v-else-if="contractDispatchTarget === 'lagrangian_runner'" class="sub-card stack" style="gap: 10px">
              <strong>Lagrangian Runner 目标</strong>
              <div class="row" style="gap: 10px; flex-wrap: wrap">
                <label class="field" style="flex: 1; min-width: 180px">
                  <span>执行器</span>
                  <select v-model="contractRunnerId">
                    <option value="">（自动选择）</option>
                    <option v-for="r in runners.filter((x) => x.enabled)" :key="r.id" :value="r.id">
                      {{ r.name }}（{{ r.driver }}）
                    </option>
                  </select>
                </label>
                <label class="field" style="flex: 1; min-width: 200px">
                  <span>本地仓库路径（可选）</span>
                  <input v-model="contractRepoPath" type="text" placeholder="只读模板可留空" />
                </label>
                <label class="field" style="width: 160px">
                  <span>基线分支（可选）</span>
                  <input v-model="contractBaseBranch" type="text" placeholder="main" />
                </label>
              </div>
              <div class="row" style="gap: 10px; flex-wrap: wrap; align-items: flex-end">
                <label class="field" style="width: 210px">
                  <span>触发与定时方式</span>
                  <select v-model="contractScheduleMode">
                    <option value="immediate">立即执行</option>
                    <option value="scheduled">指定时间单次执行</option>
                    <option value="window">夜间 / 时间窗口执行</option>
                    <option value="cron">周期定时编排（Cron）</option>
                  </select>
                </label>
                <label v-if="contractScheduleMode === 'scheduled'" class="field" style="flex: 1; min-width: 220px">
                  <span>计划执行时间</span>
                  <input v-model="contractScheduledAt" type="datetime-local" />
                </label>
                <label v-else-if="contractScheduleMode === 'window'" class="field" style="flex: 1; min-width: 200px">
                  <span>允许执行时间窗口</span>
                  <input v-model="contractScheduleWindow" type="text" placeholder="23:00-07:00" />
                </label>
                <template v-else-if="contractScheduleMode === 'cron'">
                  <label class="field" style="flex: 1; min-width: 200px">
                    <span>定时编排名称（可选）</span>
                    <input v-model="contractScheduleName" type="text" placeholder="留空则使用模板渲染标题" />
                  </label>
                  <label class="field" style="width: 190px">
                    <span>上次未完时策略</span>
                    <select v-model="contractOverlapPolicy">
                      <option value="skip_if_running">跳过本次（推荐）</option>
                      <option value="allow">允许并发触发</option>
                    </select>
                  </label>
                </template>
              </div>
              <div v-if="contractScheduleMode === 'cron'" class="stack" style="gap: 6px">
                <SchedulePicker v-model="contractCronExpr" :allow-manual="false" />
                <div class="muted" style="font-size: 11.5px">
                  保存后将写入「自动执行 → 定时编排」，不会立即入队执行；到达 Cron 时间点自动按当前契约与步骤创建执行记录。
                </div>
              </div>
            </div>

            <!-- Preflight & Guardrails summary -->
            <div
              v-if="contractDispatchTpl.contract_spec?.preflight_checks?.length || contractDispatchTpl.contract_spec?.guardrails?.concurrency_lock"
              class="muted"
              style="font-size: 12px"
            >
              <strong>自动注入门禁：</strong>
              前置检查 {{ contractDispatchTpl.contract_spec?.preflight_checks?.length || 0 }} 项
              <span v-if="contractDispatchTpl.contract_spec?.guardrails?.concurrency_lock">
                · 并发锁 <code>{{ contractDispatchTpl.contract_spec.guardrails.concurrency_lock }}</code>
              </span>
              <span v-if="contractDispatchTpl.contract_spec?.guardrails?.max_poll_rounds">
                · 最大续查 {{ contractDispatchTpl.contract_spec.guardrails.max_poll_rounds }} 轮
              </span>
            </div>

            <!-- Validation Errors -->
            <div
              v-if="contractIssues.length"
              class="card stack"
              style="border-color: rgba(248,81,73,0.6); background: rgba(248,81,73,0.08); gap: 4px"
            >
              <strong style="color: #ff7b72; font-size: 12.5px">入参/核验校验未通过（已拦截）：</strong>
              <div v-for="(iss, idx) in contractIssues" :key="idx" style="font-size: 12px; color: #ffa198">
                • [{{ iss.field }}] {{ iss.message }}
              </div>
            </div>

            <!-- Dispatch Success -->
            <div
              v-if="contractResult.msg"
              class="card stack"
              style="border-color: rgba(63,185,80,0.6); background: rgba(63,185,80,0.08); gap: 6px"
            >
              <div class="row" style="justify-content: space-between; gap: 8px; flex-wrap: wrap">
                <span style="color: #7ee787; font-size: 12.5px">{{ contractResult.msg }}</span>
                <a v-if="contractResult.url" :href="contractResult.url" target="_blank" rel="noopener">打开 Multica 任务 →</a>
              </div>
              <div v-if="contractResult.links?.length" class="row" style="gap: 8px; flex-wrap: wrap; font-size: 12px">
                <a
                  v-for="(lk, lIdx) in contractResult.links"
                  :key="lIdx"
                  :href="lk.url"
                  target="_blank"
                  rel="noopener"
                >
                  {{ lk.label }} →
                </a>
              </div>
            </div>

            <!-- Rendered preview -->
            <div v-if="contractRendered" class="sub-card stack" style="gap: 8px">
              <div class="row" style="justify-content: space-between">
                <strong>渲染预览：{{ contractRendered.title }}</strong>
                <button class="ghost" @click="copyRenderedSpec">复制标准执行单</button>
              </div>
              <pre style="white-space: pre-wrap; max-height: 280px; overflow-y: auto; font-size: 12px; margin: 0">{{ contractRendered.rendered_body }}</pre>
            </div>

            <div class="row" style="justify-content: flex-end; gap: 8px">
              <button class="ghost" :disabled="contractBusy" @click="previewContractRender">
                {{ contractBusy ? '校验中...' : contractBatchEnabled ? '校验并预览第 1 条' : '校验并预览标准单' }}
              </button>
              <button
                v-if="contractDispatchTarget !== 'agent_direct'"
                class="primary"
                :disabled="contractBusy"
                @click="submitContractDispatch"
              >
                {{
                  contractBusy
                    ? '下发中...'
                    : contractDispatchTarget === 'multica'
                      ? contractBatchEnabled
                        ? `校验并批量下发 ${contractBatchRows.length} 条至 Multica`
                        : '校验并直接下发到 Multica'
                      : contractScheduleMode === 'cron'
                        ? contractBatchEnabled
                          ? `校验并保存 ${contractBatchRows.length} 条定时编排`
                          : '校验并保存为周期定时编排'
                        : contractScheduleMode === 'scheduled'
                          ? contractBatchEnabled
                            ? `校验并定时拆单入队 ${contractBatchRows.length} 条`
                            : '校验并按指定时间入队'
                          : contractScheduleMode === 'window'
                            ? contractBatchEnabled
                              ? `校验并按窗口拆单入队 ${contractBatchRows.length} 条`
                              : '校验并按时间窗口入队'
                            : contractBatchEnabled
                              ? `校验并批量拆单入队 ${contractBatchRows.length} 条`
                              : '校验并启动 Lagrangian 执行'
                }}
              </button>
            </div>
          </div>
        </div>
      </div>
    </template>

    <!-- Resume Failed/Canceled Run Modal (Extracted Modular Component) -->
    <RunnerResumeModal
      :open="showResumeModal"
      :detail="selectedDetail"
      :runners="runners"
      :busy="resumeBusy"
      @close="showResumeModal = false"
      @submit="submitResumeRun"
    />

    <!-- Create / Edit Recurring Schedule Modal (Phase 3) -->
    <div v-if="showScheduleModal" class="lg-modal-backdrop" @click.self="showScheduleModal = false">
      <div class="lg-modal-card" style="width: min(640px, 100%)">
        <div class="lg-modal-head">
          <h3>{{ editingScheduleId ? '编辑定时编排' : '新建定时编排（Cron）' }}</h3>
          <button class="ghost" @click="showScheduleModal = false">关闭</button>
        </div>
        <div class="lg-modal-body stack" style="gap: 12px">
          <div class="form-grid">
            <label class="field">
              <span>编排名称 *</span>
              <input v-model="scheduleForm.name" placeholder="例如：夜间回归巡检" />
            </label>
            <label class="field">
              <span>Cron 表达式（分 时 日 月 周）*</span>
              <input v-model="scheduleForm.cron_expr" placeholder="例如：0 2 * * *" />
            </label>
          </div>
          <div class="form-grid">
            <label class="field">
              <span>关联任务 *</span>
              <select v-model="scheduleForm.task_id">
                <option v-for="t in tasks" :key="t.id" :value="t.id">[{{ t.status }}] {{ t.title }}</option>
              </select>
            </label>
            <label class="field">
              <span>执行器</span>
              <select v-model="scheduleForm.runner_id">
                <option value="">默认执行器</option>
                <option v-for="r in runners.filter((x) => x.enabled)" :key="r.id" :value="r.id">{{ r.name }}</option>
              </select>
            </label>
          </div>
          <div class="form-grid">
            <label class="field">
              <span>执行模板</span>
              <select v-model="scheduleForm.template_id">
                <option v-for="tpl in templates" :key="tpl.id" :value="tpl.id">{{ tpl.name }}</option>
              </select>
            </label>
            <label class="field">
              <span>重叠防堆积策略</span>
              <select v-model="scheduleForm.overlap_policy">
                <option value="skip_if_running">上一轮未结束自动跳过（推荐）</option>
                <option value="allow">允许同时排队多个实例</option>
              </select>
            </label>
          </div>
          <label class="field">
            <span>执行目标</span>
            <input v-model="scheduleForm.goal" placeholder="描述每次定时触发需要完成的目标" />
          </label>
          <label class="field">
            <span>详细指令（可选）</span>
            <textarea v-model="scheduleForm.description" rows="3" placeholder="可选补充上下文或验证要求" />
          </label>
          <div class="form-grid">
            <label class="field">
              <span>目标环境（可选）</span>
              <input v-model="scheduleForm.target_env" placeholder="例如：staging-a" />
            </label>
            <label class="row" style="gap: 8px; align-items: center; padding-top: 22px; font-size: 13px; cursor: pointer">
              <input v-model="scheduleForm.enabled" type="checkbox" style="width: auto" />
              <span>启用定时触发</span>
            </label>
          </div>
        </div>
        <div class="lg-modal-foot">
          <button class="ghost" @click="showScheduleModal = false">取消</button>
          <button class="primary" :disabled="scheduleBusy" @click="saveSchedule">
            {{ scheduleBusy ? '保存中…' : editingScheduleId ? '保存修改' : '创建定时编排' }}
          </button>
        </div>
      </div>
    </div>

    <!-- In-Page Screenshot & Worktree File Preview Modal -->
    <div
      v-if="filePreview.open"
      class="run-preview-backdrop"
      @click.self="closeRunFilePreview"
    >
      <div class="run-preview-dialog" :class="{ 'is-image': filePreview.kind === 'image' }">
        <div class="run-preview-header">
          <div class="run-preview-title-wrap">
            <strong class="run-preview-title">{{ filePreview.title }}</strong>
            <span v-if="filePreview.relPath" class="muted run-preview-sub">
              {{ filePreview.relPath }}
              <template v-if="filePreview.targetLine > 0"> :{{ filePreview.targetLine }}</template>
            </span>
          </div>
          <div class="row" style="gap: 6px; flex-shrink: 0">
            <button
              v-if="filePreview.history.length > 0"
              type="button"
              class="ghost meta-copy-btn"
              @click="goBackRunFilePreview"
            >
              ← 返回上级
            </button>
            <button
              v-if="filePreview.kind === 'image' && resultImageGallery.length > 1 && filePreview.galleryIndex >= 0"
              type="button"
              class="ghost meta-copy-btn"
              @click="stepGalleryPreview(-1)"
            >
              上一张
            </button>
            <button
              v-if="filePreview.kind === 'image' && resultImageGallery.length > 1 && filePreview.galleryIndex >= 0"
              type="button"
              class="ghost meta-copy-btn"
              @click="stepGalleryPreview(1)"
            >
              下一张
            </button>
            <a
              v-if="filePreview.kind !== 'dir'"
              :href="filePreview.openURL"
              target="_blank"
              rel="noopener noreferrer"
              class="run-preview-action-link"
            >
              新标签打开
            </a>
            <a
              v-if="filePreview.kind !== 'dir'"
              :href="filePreview.downloadURL"
              class="run-preview-action-link"
            >
              下载
            </a>
            <button type="button" class="ghost meta-copy-btn" @click="closeRunFilePreview">
              关闭
            </button>
          </div>
        </div>

        <div class="run-preview-body">
          <div v-if="filePreview.loading" class="muted" style="padding: 36px; text-align: center">
            正在加载文件内容…
          </div>
          <div v-else-if="filePreview.error" class="run-preview-error">
            {{ filePreview.error }}
          </div>
          <div v-else-if="filePreview.kind === 'dir'" class="run-dir-viewer">
            <div class="run-dir-hint muted">
              共 {{ filePreview.entries.length }} 项，点击文件直接查看内容，点击子目录继续展开：
            </div>
            <div v-if="!filePreview.entries.length" class="muted" style="padding: 24px; text-align: center">
              目录为空
            </div>
            <button
              v-for="item in filePreview.entries"
              :key="item.rel_path"
              type="button"
              class="run-dir-row"
              @click="openRunFilePreview(item.rel_path, item.name, { pushHistory: true })"
            >
              <span class="run-dir-left">
                <span class="badge" :class="item.kind === 'dir' ? 'run-dir-badge-dir' : ''">
                  {{ item.kind === 'dir' ? '目录' : '文件' }}
                </span>
                <code class="run-dir-name">{{ item.name }}</code>
              </span>
              <span class="run-dir-right muted">
                {{ item.kind === 'dir' ? '进入 →' : `${formatRunFileSize(item.size)} · 查看 →` }}
              </span>
            </button>
          </div>
          <div v-else-if="filePreview.kind === 'image'" class="run-preview-image-stage">
            <img
              :src="filePreview.openURL"
              :alt="filePreview.title"
              @error="filePreview.error = '截图加载失败（文件可能不存在或 Worktree 已被清理）'"
            />
          </div>
          <div v-else class="run-code-viewer">
            <div v-if="filePreview.truncated" class="muted" style="padding: 6px 12px; font-size: 11.5px; border-bottom: 1px solid var(--hairline)">
              文件超过 256KB，仅展示前段内容，完整内容请点击右上角「下载」。
            </div>
            <div
              v-for="(lineText, idx) in filePreview.lines"
              :id="`run-code-line-${idx + 1}`"
              :key="idx"
              class="run-code-line"
              :class="{ 'is-target': filePreview.targetLine === idx + 1 }"
            >
              <span class="run-code-no">{{ idx + 1 }}</span>
              <span class="run-code-text">{{ lineText || ' ' }}</span>
            </div>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.runner-shell {
  display: flex;
  flex-direction: column;
  gap: 12px;
  height: calc(100vh - 98px);
}
.view-header {
  flex-shrink: 0;
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 12px;
  padding: 10px 16px;
  border: 1px solid var(--hairline);
}
.seg-tabs {
  display: inline-flex;
  align-items: center;
  gap: 4px;
}
.seg-tab {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  background: transparent;
  padding: 5px 11px;
  border-radius: 7px;
  color: var(--text-secondary);
  font-size: 13px;
  font-weight: 500;
  border: none;
}
.seg-tab:hover {
  background: var(--bg-subtle);
  color: var(--text-primary);
}
.seg-tab.active {
  background: var(--bg-active);
  color: var(--accent-primary);
  font-weight: 600;
}
.seg-tab-count {
  font-size: 11px;
  padding: 1px 6px;
  border-radius: 999px;
  background: var(--bg-subtle);
  color: var(--text-muted);
  font-variant-numeric: tabular-nums;
}
.seg-tab.active .seg-tab-count {
  background: color-mix(in srgb, var(--accent-primary) 18%, transparent);
  color: var(--accent-primary);
}
.runner-tab-scroll {
  flex: 1;
  min-height: 0;
  overflow-y: auto;
  overflow-x: hidden;
  padding-right: 2px;
}
.runner-subhead-card {
  flex-shrink: 0;
  padding: 10px 16px;
  border: 1px solid var(--hairline);
}
.tpl-grid > .card {
  border: 1px solid var(--hairline);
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
  flex: 1;
  min-height: 0;
  display: grid;
  grid-template-columns: 340px minmax(0, 1fr);
  gap: 16px;
  align-items: stretch;
  overflow: hidden;
}
.queue-card {
  height: 100%;
  min-height: 0;
  overflow: hidden;
  display: flex;
  flex-direction: column;
  gap: 10px;
  padding: 14px 12px;
  border: 1px solid var(--hairline);
}
.detail-card {
  height: 100%;
  min-height: 0;
  overflow-y: auto;
  overflow-x: hidden;
  border: 1px solid var(--hairline);
}
.queue-header-wrap {
  display: flex;
  flex-direction: column;
  gap: 8px;
  flex: 0 0 auto;
  padding: 0 2px 10px;
  border-bottom: 1px solid var(--hairline);
}
.queue-header {
  justify-content: space-between;
  gap: 8px;
  flex: 0 0 auto;
}
.source-filter-bar {
  display: flex;
  gap: 4px;
  flex-wrap: wrap;
}
.source-filter-btn {
  flex: 1 1 auto;
  padding: 4px 8px;
  font-size: 11.5px;
  border-radius: 6px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
  color: var(--text-secondary);
  cursor: pointer;
  white-space: nowrap;
}
.source-filter-btn.active {
  background: var(--bg-active);
  border-color: color-mix(in srgb, var(--accent-primary) 42%, var(--hairline));
  color: var(--text-primary);
  font-weight: 600;
}
.ext-provider-tag {
  display: inline-flex;
  align-items: center;
  padding: 1px 6px;
  border-radius: 5px;
  font-size: 10.5px;
  font-weight: 600;
  background: color-mix(in srgb, var(--accent-indigo, #6366f1) 16%, transparent);
  color: var(--accent-indigo, #818cf8);
  flex-shrink: 0;
}
.ext-provider-tag-lg {
  font-size: 11.5px;
  padding: 2px 8px;
}
.ext-run-title {
  font-size: 12.5px;
  font-weight: 500;
  color: var(--text-primary);
  line-height: 1.4;
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
  overflow: hidden;
  word-break: break-word;
}
.ext-task-bind-bar {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  padding: 8px 10px;
  border-radius: 8px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
}
.ext-kpi-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(140px, 1fr));
  gap: 10px;
}
.ext-kpi-item {
  display: flex;
  flex-direction: column;
  gap: 3px;
  padding: 10px 12px;
  border-radius: 8px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
  font-size: 12px;
}
.ext-kpi-item strong {
  font-size: 13px;
  color: var(--text-primary);
}
.ext-summary-md {
  padding: 14px 16px;
  border-radius: 10px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
  font-size: 13.5px;
  line-height: 1.65;
  overflow-x: auto;
  word-break: break-word;
}
.ext-open-link {
  display: inline-flex;
  align-items: center;
  padding: 6px 12px;
  border-radius: 8px;
  font-size: 12.5px;
  text-decoration: none;
  border: 1px solid var(--hairline-strong);
  color: var(--text-primary);
}
.ext-open-link:hover {
  background: var(--bg-subtle);
}
.event-timeline-box {
  padding: 12px 14px;
  border-radius: 10px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
}
.event-timeline-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
  max-height: 360px;
  overflow-y: auto;
}
.event-timeline-row {
  display: flex;
  flex-direction: column;
  gap: 4px;
  padding: 8px 10px;
  border-radius: 8px;
  background: var(--bg-elevated);
  border: 1px solid var(--hairline);
}
.event-title {
  font-size: 12.5px;
  word-break: break-word;
}
.event-body {
  margin: 0;
  padding: 6px 8px;
  border-radius: 6px;
  background: var(--bg-surface);
  font-size: 12px;
  line-height: 1.5;
  white-space: pre-wrap;
  word-break: break-word;
  max-height: 180px;
  overflow-y: auto;
}
.steer-bar-box {
  padding: 12px 14px;
  border-radius: 10px;
  background: var(--bg-surface);
  border: 1px solid color-mix(in srgb, var(--accent-primary) 32%, var(--hairline));
}
.queue-list {
  flex: 1 1 auto;
  min-height: 0;
  overflow-y: auto;
  display: flex;
  flex-direction: column;
  gap: 8px;
  padding-right: 3px;
}
.queue-pill {
  font-size: 11px;
  padding: 1px 7px;
  line-height: 1.5;
}
.batch-group {
  flex: 0 0 auto;
  border-radius: 10px;
  border: 1px solid var(--hairline);
  background: var(--bg-surface);
  overflow: hidden;
  transition: border-color 0.16s ease, background 0.16s ease;
}
.batch-group:hover {
  border-color: var(--hairline-strong);
}
.batch-group.is-live,
.batch-group.has-selected {
  border-color: color-mix(in srgb, var(--accent-primary) 34%, var(--hairline));
}
.batch-group-header {
  padding: 10px 10px 9px;
  cursor: pointer;
  user-select: none;
  display: flex;
  flex-direction: column;
  gap: 6px;
  transition: background 0.14s ease;
}
.batch-group-header:hover {
  background: var(--bg-subtle);
}
.batch-group-head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 8px;
}
.batch-group-head-left {
  display: flex;
  align-items: flex-start;
  gap: 6px;
  min-width: 0;
  flex: 1 1 auto;
}
.batch-caret {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 16px;
  height: 18px;
  color: var(--text-muted);
  flex: 0 0 auto;
  transition: transform 0.16s ease, color 0.16s ease;
}
.batch-caret.open {
  transform: rotate(90deg);
  color: var(--text-secondary);
}
.batch-group-title {
  flex: 1 1 auto;
  min-width: 0;
  font-size: 13px;
  font-weight: 600;
  line-height: 1.38;
  color: var(--text-primary);
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
  overflow: hidden;
  word-break: break-word;
}
.batch-group-sub {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  padding-left: 22px;
  font-size: 11px;
  line-height: 1.35;
}
.batch-cancel-link {
  border: none;
  background: transparent;
  padding: 0;
  margin: 0;
  font-size: 11px;
  font-weight: 500;
  color: var(--accent-rose);
  white-space: nowrap;
  flex: 0 0 auto;
  cursor: pointer;
  opacity: 0.86;
  transition: opacity 0.14s ease;
}
.batch-cancel-link:hover {
  background: transparent;
  opacity: 1;
  text-decoration: underline;
}
.batch-cancel-link:disabled {
  opacity: 0.45;
  cursor: not-allowed;
}
.batch-progress-bar {
  display: flex;
  align-items: stretch;
  gap: 2px;
  height: 3px;
  margin-left: 22px;
  border-radius: 999px;
  overflow: hidden;
  background: var(--bg-subtle);
}
.bp-seg {
  min-width: 4px;
  border-radius: 999px;
}
.bp-ok {
  background: var(--accent-emerald);
}
.bp-run {
  background: var(--accent-primary);
}
.bp-warn {
  background: var(--accent-amber);
}
.bp-err {
  background: var(--accent-rose);
}
.bp-muted {
  background: color-mix(in srgb, var(--text-muted) 28%, transparent);
}
.batch-group-items {
  display: flex;
  flex-direction: column;
  border-top: 1px solid var(--hairline);
  background: var(--bg-panel);
  padding: 4px 0;
}
.status-dot {
  width: 7px;
  height: 7px;
  border-radius: 999px;
  flex: 0 0 auto;
}
.dot-run {
  background: var(--accent-primary);
  box-shadow: 0 0 0 3px color-mix(in srgb, var(--accent-primary) 22%, transparent);
}
.dot-ok {
  background: var(--accent-emerald);
}
.dot-warn {
  background: var(--accent-amber);
}
.dot-err {
  background: var(--accent-rose);
}
.dot-muted {
  background: color-mix(in srgb, var(--text-muted) 48%, transparent);
}
.child-top-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
.child-id-group {
  display: flex;
  align-items: center;
  gap: 6px;
  min-width: 0;
}
.child-key-tag {
  font-family: var(--font-mono);
  font-size: 11px;
  font-weight: 600;
  color: var(--text-secondary);
  background: var(--bg-subtle);
  padding: 1px 6px;
  border-radius: 5px;
  white-space: nowrap;
  letter-spacing: 0.01em;
}
.child-key-fallback {
  font-weight: 500;
}
.child-item-title {
  margin-top: 4px;
  padding-left: 13px;
  font-size: 12.5px;
  line-height: 1.4;
  color: var(--text-primary);
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
  overflow: hidden;
  word-break: break-word;
}
.tpl-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 16px;
}
.run-item {
  flex: 0 0 auto;
  cursor: pointer;
  background: transparent;
  transition: background 0.14s ease, border-color 0.14s ease, box-shadow 0.14s ease;
}
.run-item-standalone {
  border: 1px solid var(--hairline);
  border-radius: 10px;
  padding: 10px 11px;
  background: var(--bg-panel);
}
.run-item-standalone:hover {
  background: var(--bg-surface);
  border-color: var(--hairline-strong);
}
.run-item-standalone.active {
  background: var(--bg-active);
  border-color: color-mix(in srgb, var(--accent-primary) 42%, var(--hairline));
  box-shadow: inset 3px 0 0 var(--accent-primary);
}
.run-item-nested {
  position: relative;
  margin: 1px 6px;
  padding: 8px 9px 8px 12px;
  border-radius: 7px;
  border: 1px solid transparent;
}
.run-item-nested::before {
  content: '';
  position: absolute;
  left: 4px;
  top: 6px;
  bottom: 6px;
  width: 1.5px;
  border-radius: 2px;
  background: var(--hairline);
}
.run-item-nested:hover {
  background: var(--bg-subtle);
}
.run-item-nested.active {
  background: var(--bg-active);
  border-color: color-mix(in srgb, var(--accent-primary) 26%, transparent);
}
.run-item-nested.active::before {
  width: 3px;
  left: 3px;
  top: 4px;
  bottom: 4px;
  background: var(--accent-primary);
}
.run-item-nested.active .child-key-tag {
  color: var(--accent-primary);
  background: color-mix(in srgb, var(--accent-primary) 14%, transparent);
}
.run-item-nested.active .child-item-title {
  font-weight: 500;
}
.run-item-head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 8px;
}
.run-title-wrap {
  display: flex;
  align-items: flex-start;
  gap: 7px;
  flex: 1 1 auto;
  min-width: 0;
}
.run-title-wrap .status-dot {
  margin-top: 5px;
}
.run-item-title {
  flex: 1 1 auto;
  min-width: 0;
  font-size: 13px;
  font-weight: 600;
  line-height: 1.38;
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
  overflow: hidden;
  word-break: break-word;
}
.run-item-meta {
  display: flex;
  align-items: center;
  gap: 6px;
  margin-top: 6px;
  padding-left: 14px;
  font-size: 11px;
  min-width: 0;
}
.run-meta-trunc {
  flex: 1 1 auto;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.run-meta-time {
  flex: 0 0 auto;
  white-space: nowrap;
  font-variant-numeric: tabular-nums;
}
.badge-mini {
  padding: 1px 6px;
  font-size: 10.5px;
  flex: 0 0 auto;
  white-space: nowrap;
}
.detail-card {
  min-width: 0;
}
.detail-header {
  padding-bottom: 12px;
  border-bottom: 1px solid var(--hairline);
}
.detail-title-row {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
}
.detail-title-main {
  display: flex;
  align-items: center;
  gap: 8px;
  flex: 1 1 280px;
  min-width: 0;
  flex-wrap: wrap;
}
.detail-title {
  margin: 0;
  font-size: 16px;
  font-weight: 650;
  line-height: 1.35;
  word-break: break-word;
}
.detail-actions {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
  justify-content: flex-end;
  flex: 0 0 auto;
}
.detail-actions button {
  padding: 5px 10px;
  font-size: 12.5px;
  white-space: nowrap;
}
.detail-submeta {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px 10px;
  font-size: 12px;
  line-height: 1.5;
}
.meta-panel {
  border-radius: 10px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
  overflow: hidden;
}
.meta-branch-table {
  display: flex;
  flex-direction: column;
}
.meta-branch-head {
  display: grid;
  grid-template-columns: minmax(220px, 1.4fr) 118px minmax(180px, 1fr);
  gap: 10px;
  padding: 8px 14px;
  font-size: 11.5px;
  color: var(--text-secondary);
  border-bottom: 1px solid var(--hairline);
}
.meta-branch-row {
  display: grid;
  grid-template-columns: minmax(220px, 1.4fr) 118px minmax(180px, 1fr);
  gap: 10px;
  align-items: center;
  padding: 9px 14px;
  font-size: 12.5px;
  border-bottom: 1px solid var(--hairline);
}
.meta-branch-row:last-child {
  border-bottom: none;
}
.meta-branch-name {
  display: flex;
  align-items: center;
  gap: 6px;
  min-width: 0;
  flex-wrap: wrap;
}
.meta-branch-name code {
  word-break: break-all;
  background: transparent;
  padding: 0;
  border-radius: 0;
  font-size: 12.5px;
  color: var(--text-primary);
}
.meta-branch-sha {
  display: flex;
  align-items: center;
}
.meta-branch-diff {
  color: var(--text-primary);
  font-size: 12.5px;
  word-break: break-word;
}
.repo-detail-multi {
  display: flex;
  flex-direction: column;
  border-radius: 6px;
  background: var(--bg-panel);
  border: 1px solid var(--hairline);
  overflow: hidden;
}
.repo-detail-multi-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 7px 10px;
  background: color-mix(in srgb, var(--bg-surface) 60%, var(--bg-panel));
  border-bottom: 1px solid var(--hairline);
  min-width: 0;
}
.repo-branch-subrow {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 7px 10px 7px 20px;
  border-bottom: 1px solid var(--hairline);
  min-width: 0;
}
.repo-branch-subrow:last-child {
  border-bottom: none;
}
.meta-kpi-grid {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 0;
}
.meta-kpi-cell {
  display: flex;
  flex-direction: column;
  gap: 4px;
  padding: 11px 14px;
  min-width: 0;
  border-right: 1px solid var(--hairline);
}
.meta-kpi-cell:last-child {
  border-right: none;
}
.meta-kpi-label {
  font-size: 11.5px;
  color: var(--text-secondary);
  white-space: nowrap;
}
.meta-kpi-val {
  font-size: 13px;
  line-height: 1.45;
  font-weight: 500;
  color: var(--text-primary);
  background: transparent;
  padding: 0;
  border-radius: 0;
  font-variant-numeric: tabular-nums;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  display: block;
}
.meta-path-bar {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 9px 14px;
  border-top: 1px solid var(--hairline);
  background: color-mix(in srgb, var(--bg-panel) 55%, var(--bg-surface));
  min-width: 0;
}
.meta-path-label {
  font-size: 12px;
  white-space: nowrap;
  flex: 0 0 auto;
}
.meta-path-code {
  flex: 1 1 auto;
  min-width: 0;
  font-size: 12.5px;
  line-height: 1.45;
  color: var(--text-primary);
  background: transparent;
  padding: 0;
  border-radius: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.meta-copy-btn {
  padding: 2px 8px;
  font-size: 11.5px;
  white-space: nowrap;
  flex: 0 0 auto;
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
.result-summary-card {
  padding: 14px 16px;
  border-radius: 10px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
  border-left: 4px solid var(--accent-primary);
}
.result-tone-succeeded {
  border-left-color: var(--accent-emerald);
}
.result-tone-failed {
  border-left-color: var(--accent-rose);
}
.result-tone-needs_review,
.result-tone-waiting_input {
  border-left-color: #d97706;
}
.result-lead-banner {
  padding: 9px 12px;
  border-radius: 8px;
  background: var(--bg-panel);
  border: 1px solid var(--hairline);
  font-size: 13.5px;
  font-weight: 550;
  line-height: 1.5;
  color: var(--text-primary);
}
.step-track {
  display: flex;
  gap: 4px;
  height: 5px;
  width: 100%;
}
.step-track-seg {
  flex: 1 1 0;
  border-radius: 999px;
  background: var(--hairline-strong);
  transition: background 0.2s ease;
}
.step-track-seg.seg-passed {
  background: var(--accent-emerald);
}
.step-track-seg.seg-running {
  background: var(--accent-primary);
}
.step-track-seg.seg-failed {
  background: var(--accent-rose);
}
.step-track-seg.seg-waiting_input {
  background: #d97706;
}
.step-track-seg.seg-skipped {
  background: var(--text-tertiary, var(--hairline-strong));
}
.step-result-card {
  border-radius: 9px;
  padding: 10px 14px;
  cursor: pointer;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
  transition: background 0.14s ease, border-color 0.14s ease;
}
.step-result-card:hover {
  background: var(--bg-elevated);
  border-color: var(--hairline-strong);
}
.step-result-card.step-st-running {
  border-color: color-mix(in srgb, var(--accent-primary) 45%, var(--hairline));
}
.step-result-card.step-st-failed {
  border-color: color-mix(in srgb, var(--accent-rose) 45%, var(--hairline));
}
.step-card-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
}
.step-card-title-row {
  display: flex;
  align-items: center;
  gap: 7px;
  min-width: 0;
  flex: 1 1 auto;
  flex-wrap: wrap;
}
.step-card-title {
  font-size: 13px;
  line-height: 1.35;
}
.step-icon {
  width: 18px;
  height: 18px;
  border-radius: 999px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  font-size: 11px;
  font-weight: 700;
  flex: 0 0 auto;
  background: var(--bg-panel);
  color: var(--text-secondary);
  border: 1px solid var(--hairline-strong);
}
.step-icon.icon-passed {
  background: var(--ok-bg);
  color: var(--accent-emerald);
  border-color: transparent;
}
.step-icon.icon-failed {
  background: var(--error-bg);
  color: var(--accent-rose);
  border-color: transparent;
}
.step-icon.icon-running {
  background: var(--bg-active-strong);
  color: var(--accent-primary);
  border-color: transparent;
}
.step-icon.icon-waiting_input {
  background: var(--warn-bg);
  color: #d97706;
  border-color: transparent;
}
.step-summary-line {
  margin-top: 5px;
  padding-left: 25px;
  font-size: 12.5px;
  line-height: 1.48;
  color: var(--text-secondary);
  word-break: break-word;
}
.step-detail-body {
  margin-top: 10px;
  padding-top: 10px;
  border-top: 1px solid var(--hairline);
}
.md-rendered {
  font-size: 13px;
  line-height: 1.65;
  color: var(--text-primary);
  padding: 12px 14px;
  border-radius: 8px;
  background: var(--bg-panel);
  border: 1px solid var(--hairline);
  max-height: 480px;
  overflow: auto;
  word-break: break-word;
}
.md-rendered-compact {
  max-height: 360px;
  padding: 10px 12px;
}
.md-rendered :deep(h1),
.md-rendered :deep(h2),
.md-rendered :deep(h3),
.md-rendered :deep(h4) {
  margin: 12px 0 6px;
  font-size: 13.5px;
  font-weight: 650;
  line-height: 1.4;
}
.md-rendered :deep(h1:first-child),
.md-rendered :deep(h2:first-child),
.md-rendered :deep(h3:first-child),
.md-rendered :deep(p:first-child) {
  margin-top: 0;
}
.md-rendered :deep(p) {
  margin: 6px 0;
}
.md-rendered :deep(ul),
.md-rendered :deep(ol) {
  margin: 6px 0;
  padding-left: 20px;
}
.md-rendered :deep(li) {
  margin: 3px 0;
}
.md-rendered :deep(pre) {
  margin: 8px 0;
  padding: 10px 12px;
  border-radius: 6px;
  background: var(--bg-code);
  color: var(--text-code);
  border: 1px solid var(--hairline);
  overflow-x: auto;
  font-size: 12px;
}
.md-rendered :deep(code) {
  font-family: var(--font-mono);
  font-size: 12px;
}
.md-rendered :deep(a) {
  color: var(--accent-primary);
  text-decoration: none;
}
.md-rendered :deep(a:hover) {
  text-decoration: underline;
}
.md-rendered :deep(blockquote) {
  margin: 8px 0;
  padding: 6px 12px;
  border-left: 3px solid var(--accent-primary);
  background: var(--bg-surface);
  color: var(--text-secondary);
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
  display: inline-flex;
  align-items: center;
  padding: 2px 9px;
  border-radius: 999px;
  font-size: 12px;
  font-weight: 500;
  white-space: nowrap;
  flex-shrink: 0;
  line-height: 1.4;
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
.mini-flow {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 5px;
  padding: 8px 10px;
  border-radius: 8px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
}
.mini-flow-node {
  padding: 2px 8px;
  border-radius: 6px;
  font-size: 11.5px;
  font-weight: 500;
  background: var(--bg-panel);
  color: var(--text-primary);
  border: 1px solid var(--hairline-strong);
  white-space: nowrap;
}
.mini-flow-arrow {
  font-size: 11px;
  color: var(--accent-primary);
  font-weight: 700;
}
.mini-flow-loop {
  padding: 2px 8px;
  border-radius: 999px;
  font-size: 11px;
  font-weight: 600;
  background: var(--warn-bg);
  color: var(--warn-text);
  white-space: nowrap;
}
.decision-inbox {
  border: 1px solid var(--warn-text);
  background: var(--bg-panel);
}
.decision-card {
  padding: 12px 14px;
  border-radius: 8px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
}
.decision-code {
  display: inline-flex;
  align-items: center;
  padding: 2px 8px;
  border-radius: 6px;
  font-size: 12px;
  font-weight: 700;
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
  background: var(--accent-primary);
  color: var(--accent-primary-ink);
}
.decision-question {
  font-size: 13.5px;
  line-height: 1.55;
  color: var(--text-primary);
  white-space: pre-wrap;
}
.decision-opt-chip {
  padding: 5px 10px;
  border-radius: 999px;
  font-size: 12px;
  background: var(--bg-panel);
  color: var(--text-primary);
  border: 1px solid var(--hairline-strong);
  cursor: pointer;
  transition: background 0.14s ease, border-color 0.14s ease;
}
.decision-opt-chip:hover {
  background: var(--bg-active);
  border-color: var(--accent-primary);
}
.decision-opt-chip.selected {
  background: var(--accent-primary);
  color: var(--accent-primary-ink);
  border-color: var(--accent-primary);
}
.lg-modal-wide {
  max-width: 1060px;
  width: 96vw;
  max-height: 92vh;
}
.enq-flow-section {
  padding-top: 12px;
  border-top: 1px solid var(--hairline);
}
.save-tpl-bar {
  padding: 12px 14px;
  border-radius: 10px;
  background: var(--bg-surface);
  border: 1px solid var(--accent-primary);
}
.ctx-mount-box,
.ctx-detail-box {
  padding: 12px 14px;
  border-radius: 10px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
}
.ctx-preview-card {
  padding: 10px 12px;
  border-radius: 8px;
  background: var(--bg-panel);
  border: 1px solid var(--hairline);
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.batch-split-box {
  padding: 12px 14px;
  gap: 10px;
  border-radius: 10px;
  background: color-mix(in srgb, var(--accent-primary) 7%, var(--bg-panel));
  border: 1px solid color-mix(in srgb, var(--accent-primary) 30%, var(--hairline));
}
.batch-split-toggle {
  display: flex;
  align-items: center;
  gap: 8px;
  cursor: pointer;
  font-size: 13px;
}
.batch-mode-section {
  display: flex;
  flex-direction: column;
  gap: 6px;
  padding-left: 22px;
}
.batch-mode-label {
  font-size: 12px;
  font-weight: 500;
  color: var(--text-secondary);
}
.batch-mode-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 10px;
}
.batch-mode-option {
  display: flex;
  align-items: flex-start;
  gap: 8px;
  padding: 9px 11px;
  border-radius: 8px;
  border: 1px solid var(--hairline);
  background: var(--bg-panel);
  cursor: pointer;
  transition: border-color 0.15s ease, background 0.15s ease, box-shadow 0.15s ease;
}
.batch-mode-option:hover {
  border-color: var(--accent-primary);
}
.batch-mode-option.active {
  border-color: var(--accent-primary);
  background: var(--bg-active);
  box-shadow: inset 0 0 0 1px color-mix(in srgb, var(--accent-primary) 50%, transparent);
}
.batch-mode-option input[type='radio'] {
  width: auto;
  margin-top: 2px;
  flex-shrink: 0;
}
.batch-mode-copy {
  display: flex;
  flex-direction: column;
  gap: 3px;
  min-width: 0;
}
.batch-mode-head {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 13px;
  line-height: 1.35;
  color: var(--text-primary);
}
.batch-mode-tag {
  font-size: 11px;
  padding: 1px 6px;
  border-radius: 999px;
  background: var(--bg-surface);
  color: var(--text-secondary);
}
.batch-mode-option.active .batch-mode-tag {
  background: color-mix(in srgb, var(--accent-primary) 14%, transparent);
  color: var(--accent-primary);
}
.batch-mode-desc {
  font-size: 12px;
  line-height: 1.45;
  color: var(--text-secondary);
}
.batch-split-hint {
  font-size: 12px;
  padding-left: 22px;
  line-height: 1.5;
}
@media (max-width: 720px) {
  .batch-mode-grid {
    grid-template-columns: 1fr;
  }
}
.ctx-preview-excerpt {
  font-size: 12px;
  line-height: 1.5;
  white-space: pre-wrap;
  display: -webkit-box;
  -webkit-line-clamp: 3;
  -webkit-box-orient: vertical;
  overflow: hidden;
}
.ctx-chip {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 4px 10px;
  border-radius: 999px;
  font-size: 12px;
  background: var(--bg-active);
  color: var(--text-primary);
  border: 1px solid var(--hairline-strong);
}
.ctx-chip-del {
  background: transparent;
  border: none;
  padding: 0 2px;
  font-size: 14px;
  line-height: 1;
  color: var(--text-secondary);
  cursor: pointer;
}
.ctx-chip-del:hover {
  color: var(--accent-rose);
}
.repo-target-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  flex-wrap: wrap;
  padding: 7px 10px;
  border-radius: 8px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
}
.repo-target-meta {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
  flex: 1;
}
.repo-target-path {
  font-size: 12px;
  color: var(--text-secondary);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.multi-repo-hint {
  font-size: 12px;
  line-height: 1.45;
  color: var(--text-secondary);
  padding: 7px 10px;
  border-radius: 8px;
  background: var(--bg-active);
  border: 1px solid var(--hairline-strong);
}
.repo-detail-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 7px 10px;
  border-radius: 6px;
  background: var(--bg-panel);
  border: 1px solid var(--hairline);
  min-width: 0;
}
.repo-detail-left {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  min-width: 0;
  flex: 1 1 auto;
}
.repo-detail-right {
  font-size: 12px;
  flex: 0 1 44%;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  text-align: right;
}
@media (max-width: 1024px) {
  .runner-shell {
    height: auto;
  }
  .split-grid {
    grid-template-columns: 1fr;
    overflow: visible;
  }
  .queue-card,
  .detail-card,
  .runner-tab-scroll {
    height: auto;
    overflow: visible;
  }
}
@media (max-width: 720px) {
  .meta-kpi-grid {
    grid-template-columns: 1fr;
  }
  .meta-kpi-cell {
    border-right: none;
    border-bottom: 1px solid var(--hairline);
  }
  .meta-kpi-cell:last-child {
    border-bottom: none;
  }
  .repo-detail-row {
    flex-direction: column;
    align-items: flex-start;
  }
  .repo-detail-right {
    max-width: 100%;
    text-align: left;
  }
}
.preflight-box {
  padding: 12px 14px;
  border-radius: 10px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
}
.preflight-row {
  display: flex;
  align-items: flex-start;
  gap: 10px;
  padding: 7px 10px;
  border-radius: 7px;
  background: var(--bg-panel);
}
.preflight-dot {
  width: 8px;
  height: 8px;
  border-radius: 999px;
  margin-top: 6px;
  flex: 0 0 auto;
}
.preflight-copy {
  flex: 1 1 auto;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 2px;
  font-size: 12.5px;
  line-height: 1.45;
  word-break: break-word;
}
.preflight-fix-btn {
  flex: 0 0 auto;
  font-size: 12px;
  padding: 4px 10px;
  white-space: nowrap;
}
.live-log-badge {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  padding: 1px 7px;
  border-radius: 999px;
  font-size: 11px;
  font-weight: 500;
  background: var(--bg-active-strong);
  color: var(--accent-primary);
}
.live-log-badge::before {
  content: '';
  width: 6px;
  height: 6px;
  border-radius: 999px;
  background: currentColor;
}
.stage-log-live {
  max-height: 420px;
}
.md-rendered :deep(a.run-file-link) {
  color: var(--accent-link);
  text-decoration: underline;
  text-underline-offset: 2px;
  cursor: pointer;
}
.md-rendered :deep(img.run-inline-img) {
  max-width: 100%;
  max-height: 360px;
  border-radius: 8px;
  border: 1px solid var(--hairline);
  cursor: zoom-in;
  display: block;
  margin: 8px 0;
}
.run-gallery-box {
  padding-top: 10px;
  border-top: 1px solid var(--hairline);
}
.run-gallery-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(180px, 1fr));
  gap: 10px;
}
.run-gallery-card {
  display: flex;
  flex-direction: column;
  align-items: stretch;
  justify-content: flex-start;
  gap: 6px;
  padding: 6px;
  border-radius: 8px;
  border: 1px solid var(--hairline);
  background: var(--bg-surface);
  text-align: left;
  transition: border-color 0.15s ease, background 0.15s ease;
}
.run-gallery-card:hover {
  border-color: var(--accent-primary);
  background: var(--bg-active);
}
.run-gallery-thumb {
  width: 100%;
  height: 112px;
  border-radius: 5px;
  overflow: hidden;
  background: var(--bg-code);
  display: flex;
  align-items: center;
  justify-content: center;
}
.run-gallery-thumb img {
  width: 100%;
  height: 100%;
  object-fit: cover;
  display: block;
}
.run-gallery-fallback {
  font-size: 12px;
}
.run-gallery-caption {
  font-size: 12px;
  font-weight: 500;
  color: var(--text-primary);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.run-preview-backdrop {
  position: fixed;
  inset: 0;
  z-index: 1200;
  background: rgba(15, 23, 42, 0.62);
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 20px;
}
.run-preview-dialog {
  width: min(960px, 94vw);
  max-height: 90vh;
  background: var(--bg-panel);
  border: 1px solid var(--hairline-strong);
  border-radius: 12px;
  box-shadow: var(--overlay-shadow);
  display: flex;
  flex-direction: column;
  overflow: hidden;
}
.run-preview-dialog.is-image {
  width: min(1120px, 95vw);
}
.run-preview-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 12px 16px;
  border-bottom: 1px solid var(--hairline);
  background: var(--bg-surface);
}
.run-preview-title-wrap {
  display: flex;
  flex-direction: column;
  min-width: 0;
  gap: 2px;
}
.run-preview-title {
  font-size: 14px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.run-preview-sub {
  font-size: 11.5px;
  font-family: var(--font-mono);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.run-preview-action-link {
  display: inline-flex;
  align-items: center;
  padding: 4px 10px;
  border-radius: 6px;
  font-size: 12px;
  font-weight: 500;
  color: var(--text-primary);
  background: var(--bg-elevated);
  text-decoration: none;
}
.run-preview-action-link:hover {
  background: var(--bg-hover);
}
.run-preview-body {
  flex: 1 1 auto;
  overflow: auto;
  background: var(--bg-canvas);
}
.run-preview-error {
  padding: 24px;
  color: var(--error-text);
  background: var(--error-bg);
  margin: 16px;
  border-radius: 8px;
  font-size: 13px;
}
.run-dir-viewer {
  display: flex;
  flex-direction: column;
  padding: 12px 16px 16px;
  gap: 6px;
}
.run-dir-hint {
  font-size: 12px;
  padding: 2px 2px 6px;
}
.run-dir-row {
  width: 100%;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 9px 12px;
  border-radius: 8px;
  border: 1px solid var(--hairline);
  background: var(--bg-surface);
  color: var(--text-primary);
  text-align: left;
  cursor: pointer;
  transition: background 0.14s ease, border-color 0.14s ease;
}
.run-dir-row:hover {
  background: var(--bg-hover);
  border-color: var(--accent-primary);
}
.run-dir-left {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
}
.run-dir-name {
  font-family: var(--font-mono);
  font-size: 12.5px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.run-dir-badge-dir {
  color: var(--accent-primary);
}
.run-dir-right {
  font-size: 12px;
  white-space: nowrap;
  flex-shrink: 0;
}
.run-preview-image-stage {
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 16px;
  min-height: 260px;
}
.run-preview-image-stage img {
  max-width: 100%;
  max-height: 76vh;
  border-radius: 6px;
  box-shadow: 0 4px 20px rgba(0, 0, 0, 0.22);
}
.run-code-viewer {
  font-family: var(--font-mono);
  font-size: 12px;
  line-height: 1.55;
  background: var(--bg-code);
  padding: 8px 0;
}
.run-code-line {
  display: grid;
  grid-template-columns: 52px minmax(0, 1fr);
  padding: 0 12px 0 0;
}
.run-code-line.is-target {
  background: var(--bg-active-strong);
}
.run-code-no {
  text-align: right;
  padding-right: 12px;
  color: var(--text-muted);
  user-select: none;
}
.run-code-text {
  white-space: pre-wrap;
  word-break: break-all;
  color: var(--text-code);
}
.env-lock-bar {
  padding: 12px 16px;
  border-left: 3px solid var(--accent-amber);
}
.env-lock-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  flex-wrap: wrap;
  padding: 8px 10px;
  border-radius: 8px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
}
.tpl-metrics-row {
  gap: 6px;
  flex-wrap: wrap;
  padding-top: 6px;
  border-top: 1px dashed var(--hairline);
  font-size: 11.5px;
}
.env-lock-badge {
  background: color-mix(in srgb, var(--accent-amber) 16%, transparent);
  color: var(--accent-amber);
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
