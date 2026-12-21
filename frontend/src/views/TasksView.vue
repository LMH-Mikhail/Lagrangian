<script setup lang="ts">
import { computed, onMounted, onUnmounted, reactive, ref, watch } from 'vue'
import { api, attachmentAccessURL, runFileAccessURL } from '../api/client'
import FloatingToast from '../components/FloatingToast.vue'
import MarkdownAttachmentPreview from '../components/MarkdownAttachmentPreview.vue'
import TextAttachmentPreview from '../components/TextAttachmentPreview.vue'
import { askConfirm } from '../utils/confirm'
import { renderSafeMarkdown } from '../utils/markdown'
import type {
  AgentRunner,
  AppConfig,
  Attachment,
  BranchActionJob,
  CommitCandidate,
  CodeHostRemoteCommit,
  IntegrationConnection,
  ProgressEntry,
  RunRepoTarget,
  Task,
  TaskAutoScope,
  TaskDetail,
  TaskSubtask,
  TemplateLaunchContext,
  WikiPage,
  WikiPageSummary,
  WorkflowTemplate,
  WorkspaceRepo,
} from '../types/models'

const props = defineProps<{
  config: AppConfig
  initialTaskId?: string
  initialDetailTab?: 'overview' | 'progress' | 'code' | 'agents' | ''
  initialDetailTabSeq?: number
  createTrigger?: number
}>()

const emit = defineEmits<{
  (e: 'changed'): void
  (e: 'launch-template', ctx: TemplateLaunchContext): void
}>()

const verifiedTemplates = ref<WorkflowTemplate[]>([])
const showLaunchTplMenu = ref(false)
const showMoreActionsMenu = ref(false)
const showStatusMenu = ref(false)

function closeHeaderMenus() {
  showLaunchTplMenu.value = false
  showMoreActionsMenu.value = false
  showStatusMenu.value = false
}

async function copyText(text: string, label: string) {
  const val = (text || '').trim()
  if (!val) return
  try {
    await navigator.clipboard.writeText(val)
    pendingUndoSubtask.value = null
    noticeMsg.value = `已复制${label}：${val}`
  } catch {
    errorMsg.value = `复制${label}失败`
  }
}

async function loadVerifiedTemplates() {
  try {
    const res = await api.listWorkflowTemplates()
    verifiedTemplates.value = (res.templates || []).filter(
      (t) => t.enabled && (t.verification_status === 'verified' || (t.source_kind === 'kb' && t.verification_status !== 'deprecated' && t.verification_status !== 'draft')),
    )
  } catch {
    // non-fatal
  }
}

function launchTemplateForCurrentTask(tpl: WorkflowTemplate) {
  if (!detail.value) return
  showLaunchTplMenu.value = false
  const d = detail.value
  const repos = d.repos || []
  const primaryBinding = repos.find((r) => r.branch_name && !['main', 'master', 'develop', 'dev'].includes(r.branch_name.toLowerCase())) || repos[0]
  const repoNames = Array.from(new Set(repos.map((r) => r.repo_name).filter(Boolean)))
  const realIssues = (d.remote_links || []).filter(
    (rl) => rl.remote_kind === 'issue' && rl.remote_key && !/^[A-Z][A-Z0-9]+-0+$/i.test(rl.remote_key.trim()),
  )
  const openIssue = realIssues.find((rl) => (rl.state_category || '').toLowerCase() !== 'done') || realIssues[0]

  const defaultInputs: Record<string, string> = {
    writeback_target: d.task.id,
    verify_title: d.task.title,
    audit_title: d.task.title,
    repo_name: repoNames.join(', '),
    target_ref: primaryBinding?.branch_name || '',
    issue_key: openIssue?.remote_key || '',
    issue_summary: openIssue?.title || d.task.title,
    requirement_scope: d.task.live_snapshot?.summary || d.task.description || d.task.title,
  }
  emit('launch-template', {
    template_id: tpl.id,
    task_id: d.task.id,
    task_title: d.task.title,
    primary_repo: primaryBinding?.repo_path || primaryBinding?.repo_name || '',
    primary_branch: primaryBinding?.branch_name || '',
    default_inputs: defaultInputs,
  })
}

const tasks = ref<Task[]>([])
const selectedId = ref<string>(props.initialTaskId || '')
const detail = ref<TaskDetail | null>(null)
const detailLoading = ref(false)
const detailRefreshing = ref(false)
const detailCache = new Map<string, TaskDetail>()
const DETAIL_CACHE_MAX = 50
let detailAbortController: AbortController | null = null
let detailRequestSeq = 0

function setCachedDetail(id: string, data: TaskDetail) {
  detailCache.delete(id)
  detailCache.set(id, data)
  if (detailCache.size > DETAIL_CACHE_MAX) {
    const oldest = detailCache.keys().next().value
    if (oldest) detailCache.delete(oldest)
  }
}
const statusFilter = ref('')
const searchQuery = ref('')
const includeArchived = ref(false)
const errorMsg = ref('')
const noticeMsg = ref('')

const showNewTask = ref(false)
const showTaskMetaModal = ref(false)
const savingTaskMeta = ref(false)
const autoLinkingTask = ref(false)
const autoSyncingAll = ref(false)
const digestingProgress = ref(false)
const refreshingLiveState = ref(false)
type DetailTab = 'overview' | 'progress' | 'code' | 'agents'
const detailTab = ref<DetailTab>('overview')
const detailBodyRef = ref<HTMLElement | null>(null)
const liveSnapshotCollapsed = ref(false)
const descExpanded = ref(false)
const isLongDescription = computed(() => {
  const txt = (detail.value?.task.description || '').trim()
  if (!txt) return false
  return txt.split('\n').length > 2 || txt.length > 140
})
function switchDetailTab(tab: DetailTab) {
  detailTab.value = tab
  if (detailBodyRef.value) {
    detailBodyRef.value.scrollTop = 0
  }
}
const subtaskFilter = ref<'open' | 'all' | 'done'>('open')
const showAddSubtask = ref(false)
const savingSubtask = ref(false)
const newSubtask = reactive({
  title: '',
  category: 'general',
  detail: '',
})

const allSubtasks = computed(() => detail.value?.subtasks || [])
const activeSubtaskTotal = computed(
  () => allSubtasks.value.filter((s) => s.status !== 'canceled').length,
)
const activeSubtaskDone = computed(
  () => allSubtasks.value.filter((s) => s.status === 'done').length,
)
const activeSubtaskOpen = computed(
  () => allSubtasks.value.filter((s) => s.status !== 'done' && s.status !== 'canceled').length,
)
const subtaskSegments = computed(() => {
  const active = allSubtasks.value.filter((s) => s.status !== 'canceled')
  const total = active.length
  const counts = { done: 0, in_progress: 0, blocked: 0, todo: 0 }
  for (const s of active) {
    if (s.status === 'done') counts.done++
    else if (s.status === 'blocked') counts.blocked++
    else if (s.status === 'in_progress') counts.in_progress++
    else counts.todo++
  }
  const pct = (n: number) => (total > 0 ? Math.round((n * 1000) / total) / 10 : 0)
  const parts: string[] = []
  if (counts.done > 0) parts.push(`已完成 ${counts.done}`)
  if (counts.in_progress > 0) parts.push(`进行中 ${counts.in_progress}`)
  if (counts.blocked > 0) parts.push(`阻塞 ${counts.blocked}`)
  if (counts.todo > 0) parts.push(`待处理 ${counts.todo}`)
  return {
    counts,
    donePct: pct(counts.done),
    inProgressPct: pct(counts.in_progress),
    blockedPct: pct(counts.blocked),
    todoPct: pct(counts.todo),
    tooltip: parts.join(' · ') || '暂无子任务',
  }
})
const codeTabCount = computed(
  () => (detail.value?.remote_links?.length || 0) + (detail.value?.commits?.length || 0),
)
const pendingUndoSubtask = ref<{
  taskId: string
  subtaskId: string
  prevStatus: string
  title: string
} | null>(null)
let searchDebounceTimer: ReturnType<typeof setTimeout> | null = null
const filteredSubtasks = computed(() => {
  const list = allSubtasks.value
  if (subtaskFilter.value === 'open') {
    return list.filter((s) => s.status !== 'done' && s.status !== 'canceled')
  }
  if (subtaskFilter.value === 'done') {
    return list.filter((s) => s.status === 'done' || s.status === 'canceled')
  }
  return list
})

function subtaskCategoryLabel(cat: string): string {
  const m: Record<string, string> = {
    code_mr: '代码/MR',
    issue: '工单',
    verification: '验证',
    deployment: '部署',
    investigation: '排查',
    general: '子项',
  }
  return m[cat] || '子项'
}

function subtaskSourceLabel(st: TaskSubtask): string {
  if (st.manual_locked) return '已人工锁定'
  if (st.source === 'auto_rule') return '自动同步'
  if (st.source === 'auto_ai') return 'AI 提炼'
  return '手动'
}

function subtaskPercent(done?: number, total?: number): number {
  if (!total || total <= 0) return 0
  return Math.min(100, Math.round(((done || 0) / total) * 100))
}

function formatSnapshotTime(raw?: string): string {
  if (!raw) return ''
  const d = new Date(raw)
  if (Number.isNaN(d.getTime())) return raw
  return d.toLocaleString('zh-CN', {
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
  })
}

async function refreshCurrentLiveState() {
  if (!detail.value || refreshingLiveState.value) return
  refreshingLiveState.value = true
  errorMsg.value = ''
  noticeMsg.value = ''
  try {
    const res = await api.refreshTaskLiveState(detail.value.task.id, { force: true, reason: 'manual' })
    await loadTasks()
    await loadDetail(detail.value.task.id)
    emit('changed')
    if (res.skipped) {
      noticeMsg.value = res.skip_reason || '实时态势已是最新。'
    } else {
      const mode = res.used_ai ? 'AI 实时态势' : '规则态势'
      noticeMsg.value = `已刷新${mode}（同步子项 ${res.subtasks_synced} 条${res.status_updated ? `，状态更新为 ${statusMap.value.get(res.new_status || '')?.label || res.new_status}` : ''}）。`
    }
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '刷新实时态势失败'
  } finally {
    refreshingLiveState.value = false
  }
}

async function createSubtaskItem() {
  if (!detail.value || savingSubtask.value) return
  const title = newSubtask.title.trim()
  if (!title) {
    errorMsg.value = '请输入子任务标题'
    return
  }
  savingSubtask.value = true
  errorMsg.value = ''
  try {
    await api.createTaskSubtask(detail.value.task.id, {
      title,
      category: newSubtask.category,
      status: 'todo',
      detail: newSubtask.detail.trim(),
    })
    newSubtask.title = ''
    newSubtask.detail = ''
    showAddSubtask.value = false
    await loadTasks()
    await loadDetail(detail.value.task.id)
    emit('changed')
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '添加子任务失败'
  } finally {
    savingSubtask.value = false
  }
}

async function toggleSubtaskDone(st: TaskSubtask) {
  if (!detail.value) return
  const taskId = detail.value.task.id
  const prevStatus = st.status
  const nextStatus = st.status === 'done' ? 'in_progress' : 'done'
  try {
    await api.updateTaskSubtask(taskId, st.id, { status: nextStatus })
    await loadTasks()
    await loadDetail(taskId)
    emit('changed')
    if (nextStatus === 'done') {
      pendingUndoSubtask.value = {
        taskId,
        subtaskId: st.id,
        prevStatus: prevStatus || 'todo',
        title: st.title,
      }
      noticeMsg.value = `已完成「${st.title}」`
    } else {
      pendingUndoSubtask.value = null
    }
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '更新子任务状态失败'
  }
}

async function undoLastSubtaskToggle() {
  const target = pendingUndoSubtask.value
  if (!target) return
  pendingUndoSubtask.value = null
  try {
    await api.updateTaskSubtask(target.taskId, target.subtaskId, { status: target.prevStatus })
    await loadTasks()
    if (detail.value?.task.id === target.taskId) {
      await loadDetail(target.taskId)
    }
    emit('changed')
    noticeMsg.value = `已撤销完成「${target.title}」`
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '撤销子任务状态失败'
  }
}

async function changeSubtaskStatus(st: TaskSubtask, nextStatus: string) {
  if (!detail.value || st.status === nextStatus) return
  try {
    await api.updateTaskSubtask(detail.value.task.id, st.id, { status: nextStatus })
    await loadTasks()
    await loadDetail(detail.value.task.id)
    emit('changed')
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '更新子任务状态失败'
  }
}

async function removeSubtaskItem(st: TaskSubtask) {
  if (!detail.value) return
  try {
    await api.deleteTaskSubtask(detail.value.task.id, st.id)
    await loadTasks()
    await loadDetail(detail.value.task.id)
    emit('changed')
    noticeMsg.value = '子任务已移除（自动归类将不再重建该项）。'
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '删除子任务失败'
  }
}
const scopeTemplates = ref<WorkflowTemplate[]>([])
const scopeRunners = ref<AgentRunner[]>([])
const taskMetaDraft = reactive({
  priority: 'medium' as Task['priority'],
  due_date: '',
  tagsText: '',
  description: '',
  next_action: '',
  blocker: '',
  resume_condition: '',
  scopeEnabled: false,
  scopePrefixesText: '',
  scopeKeywordsText: '',
  scopeActionMode: 'confirm_bot' as 'link_only' | 'confirm_bot' | 'auto_enqueue',
  scopeTemplateId: 'bugfix',
  scopeRunnerId: '',
  scopeReposText: '',
  scopeExtraContext: '',
})
const showProgressModal = ref(false)
const savingProgress = ref(false)
const editingProgressId = ref<string | null>(null)
const editingProgressSource = ref<string>('')
const existingEditAttachments = ref<Attachment[]>([])
const removedAttachmentIds = ref<string[]>([])
const showBindRepoModal = ref(false)
const savingBindRepo = ref(false)

const DEFAULT_SECTION_LIMIT = 3
const LOAD_MORE_STEP = 10
const progressLimit = ref(DEFAULT_SECTION_LIMIT)
const commitsLimit = ref(DEFAULT_SECTION_LIMIT)
const threadsLimit = ref(DEFAULT_SECTION_LIMIT)

const visibleProgress = computed(() => (detail.value?.progress || []).slice(0, progressLimit.value))
const visibleCommits = computed(() => (detail.value?.commits || []).slice(0, commitsLimit.value))
const visibleAgentThreads = computed(() =>
  (detail.value?.agent_threads || []).slice(0, threadsLimit.value),
)

watch(selectedId, () => {
  descExpanded.value = false
  progressLimit.value = DEFAULT_SECTION_LIMIT
  commitsLimit.value = DEFAULT_SECTION_LIMIT
  threadsLimit.value = DEFAULT_SECTION_LIMIT
})

const collapsedHtmlPreviews = reactive<Record<string, boolean>>({})
const collapsedMdPreviews = reactive<Record<string, boolean>>({})
const expandedProgressIds = reactive<Record<string, boolean>>({})
let lastProgressTaskId = ''
let knownProgressIds = new Set<string>()
const lightboxAttachment = ref<Attachment | null>(null)

function isProgressExpanded(id: string): boolean {
  return !!expandedProgressIds[id]
}

function toggleProgressItem(id: string) {
  expandedProgressIds[id] = !expandedProgressIds[id]
}

const allVisibleProgressExpanded = computed(() => {
  const list = visibleProgress.value
  return list.length > 0 && list.every((p) => !!expandedProgressIds[p.id])
})

function toggleAllVisibleProgress() {
  const expand = !allVisibleProgressExpanded.value
  for (const p of visibleProgress.value) {
    expandedProgressIds[p.id] = expand
  }
}

function syncProgressExpandState(taskId: string, list: Array<{ id: string }>) {
  if (taskId !== lastProgressTaskId) {
    for (const k of Object.keys(expandedProgressIds)) {
      delete expandedProgressIds[k]
    }
    if (list.length > 0) {
      expandedProgressIds[list[0].id] = true
    }
    lastProgressTaskId = taskId
    knownProgressIds = new Set(list.map((p) => p.id))
    return
  }
  if (list.length > 0 && !knownProgressIds.has(list[0].id)) {
    expandedProgressIds[list[0].id] = true
  }
  knownProgressIds = new Set(list.map((p) => p.id))
}

function isHtmlAttachment(a: Attachment): boolean {
  const mt = (a.mime_type || '').toLowerCase()
  const fn = (a.filename || '').toLowerCase()
  return mt.includes('text/html') || fn.endsWith('.html') || fn.endsWith('.htm')
}

function isMarkdownAttachment(a: Attachment): boolean {
  const mt = (a.mime_type || '').toLowerCase()
  const fn = (a.filename || '').toLowerCase()
  return mt.includes('text/markdown') || fn.endsWith('.md') || fn.endsWith('.markdown')
}

function isImageAttachment(a: Attachment): boolean {
  const mt = (a.mime_type || '').toLowerCase()
  const fn = (a.filename || '').toLowerCase()
  return mt.startsWith('image/') || /\.(png|jpe?g|gif|webp|svg)$/i.test(fn)
}

function isPdfAttachment(a: Attachment): boolean {
  const mt = (a.mime_type || '').toLowerCase()
  const fn = (a.filename || '').toLowerCase()
  return mt === 'application/pdf' || fn.endsWith('.pdf')
}

function isTextAttachment(a: Attachment): boolean {
  if (isHtmlAttachment(a) || isMarkdownAttachment(a) || isImageAttachment(a) || isPdfAttachment(a)) {
    return false
  }
  const mt = (a.mime_type || '').toLowerCase()
  const fn = (a.filename || '').toLowerCase()
  const base = fn.split('/').pop() || fn
  if (
    mt.startsWith('text/') ||
    mt.includes('yaml') ||
    mt.includes('json') ||
    mt.includes('xml') ||
    mt.includes('toml') ||
    mt.includes('javascript') ||
    mt.includes('x-sh') ||
    mt.includes('sql')
  ) {
    return true
  }
  if (/^(dockerfile|makefile|sha256sums|checksums|\.gitignore|\.dockerignore)$/.test(base)) {
    return true
  }
  return /\.(ya?ml|json|toml|xml|ini|conf|cfg|env|properties|txt|log|sh|bash|zsh|sql|csv|tsv|diff|patch|go|py|tsx?|jsx?|vue|css|scss|less|java|c|h|cpp|rs|rb|php|tf|hcl|proto|graphql|dockerfile)$/i.test(
    fn,
  )
}

function lightboxTypeLabel(a: Attachment): string {
  if (isHtmlAttachment(a)) return 'HTML 可视化'
  if (isMarkdownAttachment(a)) return 'Markdown 预览'
  if (isImageAttachment(a)) return '图片预览'
  if (isPdfAttachment(a)) return 'PDF 预览'
  const fn = (a.filename || '').toLowerCase()
  const mt = (a.mime_type || '').toLowerCase()
  if (fn.endsWith('.yaml') || fn.endsWith('.yml') || mt.includes('yaml')) return 'YAML 预览'
  if (fn.endsWith('.json') || mt.includes('json')) return 'JSON 预览'
  if (fn.endsWith('.log')) return '日志预览'
  if (isTextAttachment(a)) return '文本预览'
  return '文档预览'
}

function toggleHtmlPreview(attId: string) {
  collapsedHtmlPreviews[attId] = !collapsedHtmlPreviews[attId]
}

function toggleMdPreview(attId: string) {
  collapsedMdPreviews[attId] = !collapsedMdPreviews[attId]
}

function priorityLabel(p: string): string {
  const m: Record<string, string> = {
    low: '低优先级',
    medium: '中优先级',
    high: '高优先级',
    urgent: '紧急',
  }
  return m[p] || p
}
const newTask = reactive({
  title: '',
  description: '',
  status: '',
  priority: 'medium' as Task['priority'],
  due_date: '',
  next_action: '',
  tagsText: '',
})

const progressForm = reactive({
  title: '',
  body: '',
  occurred_on: new Date().toISOString().slice(0, 10),
})
const pendingFiles = ref<File[]>([])

const repoForm = reactive({
  workstation_id: '',
  repo_name: '',
  repo_path: '',
  branch_name: '',
})
const workspaceRepos = ref<WorkspaceRepo[]>([])
const selectedCatalogRepoId = ref('')
const preparePreviewJob = ref<BranchActionJob | null>(null)
const preparingBranches = ref(false)

const selectedCatalogRepo = computed(
  () => workspaceRepos.value.find((r) => r.id === selectedCatalogRepoId.value) || null,
)
const catalogBranchOptions = computed(() => {
  const r = selectedCatalogRepo.value
  if (!r) return []
  const set = new Set<string>()
  if (r.branch) set.add(r.branch)
  for (const b of r.local_branches || []) set.add(b)
  for (const rb of r.remote_branches || []) {
    const idx = rb.indexOf('/')
    set.add(idx > 0 ? rb.slice(idx + 1) : rb)
  }
  return Array.from(set)
})

const showCandidates = ref(false)
const candidates = ref<CommitCandidate[]>([])
const candidateWarnings = ref<string[]>([])
const selectedSHAs = ref<string[]>([])

// Phase 2: Remote GitLab/GitHub commit lookup & binding
const gitlabConns = ref<IntegrationConnection[]>([])
const wikiConns = ref<IntegrationConnection[]>([])
const showLinkWikiModal = ref(false)
const linkWikiConnId = ref('')
const linkWikiInput = ref('')
const linkWikiSpace = ref('')
const linkWikiSearchHits = ref<WikiPageSummary[]>([])
const linkWikiSearching = ref(false)
const linkWikiBusy = ref(false)
const wikiPreviewModalOpen = ref(false)
const wikiPreviewLoading = ref(false)
const wikiPreviewError = ref('')
const wikiPreviewPage = ref<WikiPage | null>(null)

const runFileModal = reactive({
  open: false,
  runId: '',
  rawPath: '',
  title: '',
  relPath: '',
  loading: false,
  error: '',
  content: '',
  isDir: false,
  entries: [] as Array<{ name: string; rel_path: string; kind: 'dir' | 'file'; size: number }>,
  history: [] as Array<{ rawPath: string; title: string }>,
  downloadURL: '',
})

function extractRunIdFromProgress(p: ProgressEntry): string {
  const combined = `${p.title || ''}\n${p.body || ''}`
  const m = combined.match(/\brun-[0-9a-f]{6,}\b/i)
  return m ? m[0] : ''
}

async function openProgressRunFilePreview(
  runId: string,
  rawPath: string,
  titleHint = '',
  opts?: { pushHistory?: boolean; preserveHistory?: boolean },
) {
  if (opts?.pushHistory && runFileModal.open && runFileModal.rawPath) {
    runFileModal.history = [
      ...runFileModal.history,
      { rawPath: runFileModal.rawPath, title: runFileModal.title },
    ]
  } else if (!opts?.preserveHistory) {
    runFileModal.history = []
  }
  runFileModal.open = true
  runFileModal.runId = runId
  runFileModal.rawPath = rawPath
  runFileModal.title = titleHint || rawPath
  runFileModal.relPath = rawPath
  runFileModal.loading = true
  runFileModal.error = ''
  runFileModal.content = ''
  runFileModal.isDir = false
  runFileModal.entries = []
  runFileModal.downloadURL = runFileAccessURL(runId, rawPath, true)
  try {
    const res = await api.getAutoRunFileText(runId, rawPath)
    runFileModal.title = titleHint || res.filename || rawPath
    runFileModal.relPath = res.rel_path || rawPath
    runFileModal.content = res.content || ''
    runFileModal.isDir = !!res.is_dir
    const rawEntries = Array.isArray(res.entries) ? [...res.entries] : []
    rawEntries.sort((a, b) => {
      if (a.kind !== b.kind) return a.kind === 'dir' ? -1 : 1
      return a.name.localeCompare(b.name)
    })
    runFileModal.entries = rawEntries
  } catch (err) {
    runFileModal.error = err instanceof Error ? err.message : '读取运行产物失败'
  } finally {
    runFileModal.loading = false
  }
}

function goBackProgressRunFilePreview() {
  if (!runFileModal.history.length || !runFileModal.runId) return
  const next = [...runFileModal.history]
  const prev = next.pop()
  runFileModal.history = next
  if (prev) {
    void openProgressRunFilePreview(runFileModal.runId, prev.rawPath, prev.title, {
      preserveHistory: true,
    })
  }
}

function onProgressMarkdownClick(ev: MouseEvent, p: ProgressEntry) {
  const target = ev.target as HTMLElement | null
  const linkEl = target?.closest('a[data-local-href]') as HTMLAnchorElement | null
  if (!linkEl) return
  ev.preventDefault()
  const localHref = (linkEl.getAttribute('data-local-href') || '').trim()
  if (!localHref) return
  const runId = extractRunIdFromProgress(p)
  if (runId) {
    void openProgressRunFilePreview(runId, localHref, (linkEl.textContent || '').trim())
  } else {
    noticeMsg.value = `该链接为相对/本地路径（${localHref}），未关联自动执行记录，无法在浏览器直接打开。`
  }
}
const showRemoteCommits = ref(false)
const remoteForm = reactive({
  connection_id: '',
  project: '',
  branch: '',
})
const remoteProjectOptions = ref<string[]>([])
const remoteBranchOptions = ref<string[]>([])
const loadingRemoteBranches = ref(false)
let remoteBranchTimer: ReturnType<typeof setTimeout> | null = null
let remoteBranchReqSeq = 0
const remoteCommits = ref<CodeHostRemoteCommit[]>([])
const selectedRemoteSHAs = ref<string[]>([])
const loadingRemoteCommits = ref(false)
const syncingRemoteLinks = ref(false)
const lastRemoteSyncAt = new Map<string, number>()
const unlinkedMRInSession = new Set<string>()
const AUTO_SYNC_TTL_MS = 60_000

const remoteBranchFuzzyChips = computed(() => {
  const q = remoteForm.branch.trim()
  if (remoteBranchOptions.value.length === 0) return []
  if (q && remoteBranchOptions.value.includes(q)) return []
  return remoteBranchOptions.value.slice(0, 8)
})

const statusMap = computed(() => {
  const m = new Map<string, { label: string; color: string }>()
  for (const s of props.config.workflow.task_statuses) {
    m.set(s.key, { label: s.label, color: s.color })
  }
  return m
})

watch(
  () => props.initialTaskId,
  (id) => {
    if (id) {
      selectedId.value = id
      loadDetail(id)
    }
  },
)

watch(
  () => props.createTrigger,
  (n) => {
    if (n && n > 0) {
      showNewTask.value = true
    }
  },
)

watch(
  () => props.initialDetailTabSeq,
  () => {
    if (props.initialDetailTab) {
      detailTab.value = props.initialDetailTab
    }
  },
  { immediate: true },
)

watch(searchQuery, () => {
  if (searchDebounceTimer) clearTimeout(searchDebounceTimer)
  searchDebounceTimer = setTimeout(() => {
    searchDebounceTimer = null
    loadTasks()
  }, 250)
})

function onTasksKeydown(ev: KeyboardEvent) {
  if (ev.key === 'Escape') {
    if (lightboxAttachment.value) {
      lightboxAttachment.value = null
    }
    closeHeaderMenus()
  }
}

onMounted(async () => {
  window.addEventListener('keydown', onTasksKeydown)
  window.addEventListener('click', closeHeaderMenus)
  newTask.status = props.config.workflow.task_statuses[0]?.key || 'backlog'
  await Promise.all([loadTasks(), loadGitLabConnections(), loadWorkspaceRepos(), loadVerifiedTemplates()])
  if (selectedId.value) {
    await loadDetail(selectedId.value)
  } else if (tasks.value.length > 0) {
    selectedId.value = tasks.value[0].id
    await loadDetail(selectedId.value)
  }
})

async function loadWorkspaceRepos() {
  try {
    const res = await api.listWorkspaceRepos()
    workspaceRepos.value = res.repos || []
  } catch {
    // non-fatal
  }
}

function applyCatalogRepo() {
  const r = selectedCatalogRepo.value
  if (!r) return
  repoForm.workstation_id = r.workstation_id
  repoForm.repo_name = r.name
  repoForm.repo_path = r.repo_path
  repoForm.branch_name = r.branch || ''
}

async function loadGitLabConnections() {
  try {
    const [chRes, wkRes] = await Promise.all([
      api.listConnections('code_host'),
      api.listConnections('wiki_provider'),
    ])
    gitlabConns.value = chRes.connections.filter(
      (c) => c.enabled && (c.driver === 'gitlab' || c.driver === 'github'),
    )
    if (!remoteForm.connection_id && gitlabConns.value.length > 0) {
      remoteForm.connection_id = gitlabConns.value[0].id
    }
    wikiConns.value = (wkRes.connections || []).filter((c) => c.enabled)
    if (!linkWikiConnId.value && wikiConns.value.length > 0) {
      linkWikiConnId.value = wikiConns.value[0].id
    }
  } catch {
    // non-fatal
  }
}

function openLinkWikiModal() {
  linkWikiInput.value = ''
  linkWikiSpace.value = ''
  linkWikiSearchHits.value = []
  if (!linkWikiConnId.value && wikiConns.value.length > 0) {
    linkWikiConnId.value = wikiConns.value[0].id
  }
  showLinkWikiModal.value = true
}

async function searchWikiForTask() {
  const q = linkWikiInput.value.trim()
  if (!q) return
  if (/^https?:\/\//i.test(q) || /^\d+$/.test(q)) {
    await bindWikiToCurrentTask(q)
    return
  }
  linkWikiSearching.value = true
  errorMsg.value = ''
  try {
    const res = await api.searchWikiPages(q, {
      connectionId: linkWikiConnId.value || wikiConns.value[0]?.id || '',
      spaceKey: linkWikiSpace.value.trim(),
      limit: 20,
    })
    linkWikiSearchHits.value = res.pages || []
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '搜索 Wiki 页面失败'
  } finally {
    linkWikiSearching.value = false
  }
}

async function bindWikiToCurrentTask(pageIdOrUrl: string) {
  if (!detail.value || !pageIdOrUrl.trim()) return
  linkWikiBusy.value = true
  errorMsg.value = ''
  noticeMsg.value = ''
  try {
    const link = await api.linkRemote(detail.value.task.id, {
      connection_id: linkWikiConnId.value || wikiConns.value[0]?.id || '',
      remote_kind: 'wiki_page',
      remote_key: pageIdOrUrl.trim(),
    })
    showLinkWikiModal.value = false
    await loadDetail(detail.value.task.id)
    emit('changed')
    noticeMsg.value = `已关联 Wiki 文档「${link.title || link.remote_key}」（${link.remote_state || '已同步'}），后续自动执行将自动注入最新正文。`
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '关联 Wiki 文档失败'
  } finally {
    linkWikiBusy.value = false
  }
}

function extractWikiRefFromLink(remoteKey: string, webUrl: string): string {
  const rk = (remoteKey || '').trim()
  const idx = rk.lastIndexOf('#')
  if (idx >= 0 && idx + 1 < rk.length) return rk.slice(idx + 1).trim()
  return rk || (webUrl || '').trim()
}

async function openWikiLinkPreview(rl: { connection_id: string; remote_key: string; web_url: string }) {
  wikiPreviewModalOpen.value = true
  wikiPreviewLoading.value = true
  wikiPreviewError.value = ''
  wikiPreviewPage.value = null
  try {
    wikiPreviewPage.value = await api.getWikiPage(
      extractWikiRefFromLink(rl.remote_key, rl.web_url),
      rl.connection_id,
    )
  } catch (err) {
    wikiPreviewError.value = err instanceof Error ? err.message : '读取 Wiki 页面内容失败'
  } finally {
    wikiPreviewLoading.value = false
  }
}

async function loadTasks() {
  errorMsg.value = ''
  try {
    const res = await api.listTasks({
      status: statusFilter.value,
      q: searchQuery.value,
      include_archived: includeArchived.value,
    })
    tasks.value = res.tasks
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '加载任务列表失败'
  }
}

async function loadDetail(id: string) {
  if (!id) {
    detailAbortController?.abort()
    detailAbortController = null
    detailRequestSeq++
    detailLoading.value = false
    detailRefreshing.value = false
    detail.value = null
    return
  }

  detailAbortController?.abort()
  const controller = new AbortController()
  detailAbortController = controller
  const seq = ++detailRequestSeq
  errorMsg.value = ''

  // Stale-while-revalidate: render cached detail immediately on switch, then refresh silently.
  const cached = detailCache.get(id)
  if (cached) {
    if (detail.value?.task.id !== id) {
      detail.value = cached
      syncProgressExpandState(id, cached.progress || [])
      showCandidates.value = false
    }
    detailLoading.value = false
    detailRefreshing.value = true
  } else {
    detailLoading.value = true
    detailRefreshing.value = false
  }

  try {
    const fresh = await api.getTaskDetail(id, controller.signal)
    if (seq !== detailRequestSeq || selectedId.value !== id) {
      return
    }
    setCachedDetail(id, fresh)
    detail.value = fresh
    syncProgressExpandState(id, fresh.progress || [])
    showCandidates.value = false
    // Background non-blocking refresh of bound issue states & branch MRs (60s throttle per task)
    const hasRemoteTargets =
      (fresh.remote_links?.length || 0) > 0 || (fresh.repos?.length || 0) > 0
    const prevSync = lastRemoteSyncAt.get(id) || 0
    if (hasRemoteTargets && Date.now() - prevSync > AUTO_SYNC_TTL_MS) {
      const discover = !unlinkedMRInSession.has(id)
      void syncRemoteLinks(id, discover, true)
    }
  } catch (err) {
    if (
      seq !== detailRequestSeq ||
      (err instanceof DOMException && err.name === 'AbortError') ||
      (err instanceof Error && err.name === 'AbortError')
    ) {
      return
    }
    errorMsg.value = err instanceof Error ? err.message : '加载任务详情失败'
  } finally {
    if (seq === detailRequestSeq) {
      detailLoading.value = false
      detailRefreshing.value = false
    }
  }
}

async function syncRemoteLinks(taskId?: string, discoverMRs = true, silent = false) {
  const id = taskId || detail.value?.task.id
  if (!id || syncingRemoteLinks.value) return
  syncingRemoteLinks.value = true
  if (!silent) {
    errorMsg.value = ''
    noticeMsg.value = ''
  }
  try {
    lastRemoteSyncAt.set(id, Date.now())
    if (!silent) {
      unlinkedMRInSession.delete(id)
    }
    const res = await api.syncTaskRemoteLinks(id, discoverMRs)
    if (detail.value && detail.value.task.id === id) {
      const updated = {
        ...detail.value,
        remote_links: res.remote_links || [],
      }
      detail.value = updated
      setCachedDetail(id, updated)
    } else if (detailCache.has(id)) {
      const prev = detailCache.get(id)!
      setCachedDetail(id, { ...prev, remote_links: res.remote_links || [] })
    }
    if (!silent) {
      const parts: string[] = []
      if (res.issues_updated > 0) parts.push(`更新 ${res.issues_updated} 条工单状态`)
      if (res.mrs_discovered > 0) parts.push(`新关联 ${res.mrs_discovered} 条 MR/PR`)
      if (res.mrs_updated > 0) parts.push(`更新 ${res.mrs_updated} 条 MR/PR`)
      if ((res.wikis_updated || 0) > 0) parts.push(`更新 ${res.wikis_updated} 篇 Wiki 需求版本`)
      if (parts.length > 0) {
        noticeMsg.value = `远端同步完成：${parts.join('，')}。`
      } else {
        noticeMsg.value = '远端状态与 Wiki 需求版本均已是最新。'
      }
      if (res.warnings && res.warnings.length > 0) {
        errorMsg.value = res.warnings[0]
      }
      emit('changed')
    }
  } catch (err) {
    if (!silent) {
      errorMsg.value = err instanceof Error ? err.message : '同步远端工单与 MR 失败'
    }
  } finally {
    syncingRemoteLinks.value = false
  }
}

function remoteStateBadgeStyle(kind: string, state?: string, stateCategory?: string): Record<string, string> {
  const cat = (stateCategory || '').trim().toLowerCase()
  const s = (state || '').trim().toLowerCase()
  if (cat === 'done' || s === 'merged' || s === 'done' || s === 'resolved') {
    return { background: 'var(--ok-bg)', color: 'var(--accent-emerald)' }
  }
  if (cat === 'in_progress' || s === 'opened' || s === 'open' || s === 'in progress') {
    return { background: 'var(--bg-active)', color: 'var(--accent-primary)' }
  }
  if (s === 'closed') {
    return { opacity: '0.75' }
  }
  if (kind === 'merge_request') {
    return { background: 'var(--bg-active)', color: 'var(--accent-primary)' }
  }
  return {}
}

function remoteStateLabel(kind: string, state?: string): string {
  const s = (state || '').trim()
  if (!s) return '-'
  if (kind === 'merge_request') {
    const low = s.toLowerCase()
    if (low === 'opened' || low === 'open') return '待合并 (opened)'
    if (low === 'merged') return '已合并 (merged)'
    if (low === 'closed') return '已关闭 (closed)'
  }
  return s
}

async function selectTask(id: string) {
  selectedId.value = id
  await loadDetail(id)
}

async function createTask() {
  if (!newTask.title.trim()) return
  errorMsg.value = ''
  try {
    const created = await api.createTask({
      title: newTask.title,
      description: newTask.description,
      status: newTask.status || props.config.workflow.task_statuses[0]?.key,
      priority: newTask.priority,
      due_date: newTask.due_date,
      next_action: newTask.next_action,
      tags: newTask.tagsText
        .split(/[,，]/)
        .map((s) => s.trim())
        .filter(Boolean),
    })
    newTask.title = ''
    newTask.description = ''
    newTask.due_date = ''
    newTask.next_action = ''
    newTask.tagsText = ''
    showNewTask.value = false
    await loadTasks()
    await selectTask(created.id)
    emit('changed')
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '创建任务失败'
  }
}

function formatScopeRepos(repos?: RunRepoTarget[]): string {
  if (!repos || repos.length === 0) return ''
  return repos
    .map((r) => {
      const ref = (r.repo_path || r.repo_name || '').trim()
      if (!ref) return ''
      return r.base_branch?.trim() ? `${ref}@${r.base_branch.trim()}` : ref
    })
    .filter(Boolean)
    .join('\n')
}

function parseScopeRepos(raw: string): RunRepoTarget[] {
  const out: RunRepoTarget[] = []
  for (const line of raw.split('\n')) {
    const s = line.trim()
    if (!s) continue
    let repoRef = s
    let baseBranch = ''
    const at = s.lastIndexOf('@')
    if (at > 0) {
      repoRef = s.slice(0, at).trim()
      baseBranch = s.slice(at + 1).trim()
    }
    if (!repoRef) continue
    const matched = workspaceRepos.value.find(
      (w) =>
        w.name.toLowerCase() === repoRef.toLowerCase() ||
        w.rel_path.toLowerCase() === repoRef.toLowerCase(),
    )
    out.push({
      repo_name: matched?.name || repoRef.split('/').pop() || repoRef,
      repo_path: matched?.rel_path || repoRef,
      base_branch: baseBranch,
    })
  }
  return out
}

function autoScopeActionLabel(mode?: string): string {
  if (mode === 'auto_enqueue') return '命中即自动入队'
  if (mode === 'link_only') return '仅自动归组'
  return '企微确认后执行'
}

async function ensureScopeMetaOptions() {
  try {
    const [tplRes, runRes] = await Promise.all([
      scopeTemplates.value.length ? Promise.resolve(null) : api.listWorkflowTemplates(),
      scopeRunners.value.length ? Promise.resolve(null) : api.listAgentRunners(),
    ])
    if (tplRes) scopeTemplates.value = tplRes.templates || []
    if (runRes) scopeRunners.value = runRes.runners || []
  } catch {
    // non-fatal; inputs remain editable
  }
}

function openTaskMetaModal() {
  if (!detail.value) return
  const t = detail.value.task
  const sc = t.auto_scope
  taskMetaDraft.priority = t.priority || 'medium'
  taskMetaDraft.due_date = t.due_date || ''
  taskMetaDraft.tagsText = (t.tags || []).join(', ')
  taskMetaDraft.description = t.description || ''
  taskMetaDraft.next_action = t.next_action || ''
  taskMetaDraft.blocker = t.blocker || ''
  taskMetaDraft.resume_condition = t.resume_condition || ''
  taskMetaDraft.scopeEnabled = Boolean(sc?.enabled)
  taskMetaDraft.scopePrefixesText = (sc?.issue_prefixes || []).join(', ')
  taskMetaDraft.scopeKeywordsText = (sc?.title_keywords || []).join(', ')
  taskMetaDraft.scopeActionMode =
    sc?.action_mode === 'link_only' || sc?.action_mode === 'auto_enqueue'
      ? sc.action_mode
      : 'confirm_bot'
  taskMetaDraft.scopeTemplateId = sc?.default_template_id || 'bugfix'
  taskMetaDraft.scopeRunnerId = sc?.default_runner_id || ''
  taskMetaDraft.scopeReposText = formatScopeRepos(sc?.default_repos)
  taskMetaDraft.scopeExtraContext = sc?.extra_context || ''
  showTaskMetaModal.value = true
  void ensureScopeMetaOptions()
}

async function saveTaskMetaModal() {
  if (!detail.value) return
  savingTaskMeta.value = true
  errorMsg.value = ''
  try {
    const autoScope: TaskAutoScope = {
      enabled: taskMetaDraft.scopeEnabled,
      issue_prefixes: taskMetaDraft.scopePrefixesText
        .split(/[,，\s]+/)
        .map((s) => s.trim().toUpperCase())
        .filter(Boolean),
      title_keywords: taskMetaDraft.scopeKeywordsText
        .split(/[,，]+/)
        .map((s) => s.trim())
        .filter(Boolean),
      action_mode: taskMetaDraft.scopeActionMode,
      default_template_id: taskMetaDraft.scopeTemplateId.trim(),
      default_runner_id: taskMetaDraft.scopeRunnerId.trim(),
      default_repos: parseScopeRepos(taskMetaDraft.scopeReposText),
      extra_context: taskMetaDraft.scopeExtraContext.trim(),
    }
    await api.updateTask(detail.value.task.id, {
      priority: taskMetaDraft.priority,
      due_date: taskMetaDraft.due_date,
      tags: taskMetaDraft.tagsText
        .split(/[,，]/)
        .map((s) => s.trim())
        .filter(Boolean),
      description: taskMetaDraft.description,
      next_action: taskMetaDraft.next_action,
      blocker: taskMetaDraft.blocker,
      resume_condition: taskMetaDraft.resume_condition,
      auto_scope: autoScope,
    })
    showTaskMetaModal.value = false
    noticeMsg.value = '任务配置与自动归集规则已保存。'
    await Promise.all([loadTasks(), loadDetail(detail.value.task.id)])
    emit('changed')
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '保存任务配置失败'
  } finally {
    savingTaskMeta.value = false
  }
}

async function runAutoLinkForCurrentTask() {
  if (!detail.value || autoLinkingTask.value) return
  autoLinkingTask.value = true
  errorMsg.value = ''
  noticeMsg.value = ''
  try {
    const res = await api.autoLinkTask(detail.value.task.id)
    await Promise.all([loadTasks(), loadDetail(detail.value.task.id)])
    emit('changed')
    const parts: string[] = []
    if (res.auto_run_issues_linked > 0) parts.push(`反写 ${res.auto_run_issues_linked} 条执行工单`)
    if (res.auto_run_branches_bound > 0) parts.push(`反写 ${res.auto_run_branches_bound} 条执行分支`)
    if (res.cross_repo_branches_bound > 0) parts.push(`跨仓补绑 ${res.cross_repo_branches_bound} 条同名分支`)
    if (res.issue_branches_bound > 0) parts.push(`按工单吸附 ${res.issue_branches_bound} 条本人分支`)
    if (res.remote_commits_bound > 0) parts.push(`自动绑定 ${res.remote_commits_bound} 条本人提交`)
    if (res.remote_commits_upgraded > 0) parts.push(`补全 ${res.remote_commits_upgraded} 条真实提交标题`)
    if (res.mrs_discovered > 0) parts.push(`新发现 ${res.mrs_discovered} 条本人 MR`)
    if (res.mrs_updated > 0 || res.issues_updated > 0) {
      parts.push(`刷新 ${res.issues_updated + res.mrs_updated} 条远端状态`)
    }
    noticeMsg.value = parts.length > 0 ? `自动关联完成：${parts.join('，')}。` : '自动关联完成：已是最新，无新增绑定。'
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '自动关联同步失败'
  } finally {
    autoLinkingTask.value = false
  }
}

async function runAutoSyncAllTasks() {
  if (autoSyncingAll.value) return
  autoSyncingAll.value = true
  errorMsg.value = ''
  noticeMsg.value = ''
  try {
    const [res, triageRes] = await Promise.all([api.runAutoLinkCycle(), api.runAutoTriage(true)])
    await loadTasks()
    if (selectedId.value) {
      await loadDetail(selectedId.value)
    }
    emit('changed')
    const parts: string[] = []
    if (res.jira_issues_triaged > 0) parts.push(`归组 ${res.jira_issues_triaged} 条新工单`)
    if (res.bot_confirm_staged > 0) parts.push(`推送 ${res.bot_confirm_staged} 条企微确认`)
    if (res.auto_runs_enqueued > 0) parts.push(`自动入队 ${res.auto_runs_enqueued} 条`)
    if (res.auto_run_issues_linked > 0) parts.push(`反写 ${res.auto_run_issues_linked} 条执行工单`)
    if (res.auto_run_branches_bound > 0) parts.push(`反写 ${res.auto_run_branches_bound} 条执行分支`)
    if (res.cross_repo_branches_bound > 0) parts.push(`跨仓补绑 ${res.cross_repo_branches_bound} 条分支`)
    if (res.issue_branches_bound > 0) parts.push(`工单吸附 ${res.issue_branches_bound} 条分支`)
    if (res.remote_commits_bound > 0) parts.push(`绑定 ${res.remote_commits_bound} 条本人提交`)
    if (res.remote_commits_upgraded > 0) parts.push(`补全 ${res.remote_commits_upgraded} 条提交标题`)
    if (res.mrs_discovered > 0) parts.push(`发现 ${res.mrs_discovered} 条本人 MR`)
    if (triageRes.threads_linked > 0) parts.push(`自动归类 ${triageRes.threads_linked} 条对话`)
    if (triageRes.mrs_linked > 0) parts.push(`自动吸附 ${triageRes.mrs_linked} 条 MR`)
    if (triageRes.tasks_created > 0) parts.push(`新建 ${triageRes.tasks_created} 条任务`)
    if (triageRes.support_items_routed > 0) parts.push(`收口 ${triageRes.support_items_routed} 条排查项`)
    if (triageRes.tasks_refreshed > 0) parts.push(`刷新 ${triageRes.tasks_refreshed} 个任务全景态`)
    noticeMsg.value =
      parts.length > 0
        ? `全量自动同步完成（扫描 ${res.tasks_scanned} 条活跃任务）：${parts.join('，')}。`
        : `全量自动同步完成（扫描 ${res.tasks_scanned} 条活跃任务）：已是最新。`
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '全量自动同步失败'
  } finally {
    autoSyncingAll.value = false
  }
}

function openProgressModal() {
  editingProgressId.value = null
  editingProgressSource.value = ''
  existingEditAttachments.value = []
  removedAttachmentIds.value = []
  pendingFiles.value = []
  progressForm.title = ''
  progressForm.body = ''
  progressForm.occurred_on = new Date().toISOString().slice(0, 10)
  showProgressModal.value = true
}

function openEditProgressModal(p: ProgressEntry) {
  editingProgressId.value = p.id
  editingProgressSource.value = p.source || ''
  progressForm.title = p.title || ''
  progressForm.body = p.body || ''
  progressForm.occurred_on = p.occurred_on || new Date().toISOString().slice(0, 10)
  existingEditAttachments.value = [...(p.attachments || [])]
  removedAttachmentIds.value = []
  pendingFiles.value = []
  showProgressModal.value = true
}

function closeProgressModal() {
  showProgressModal.value = false
  editingProgressId.value = null
  editingProgressSource.value = ''
  existingEditAttachments.value = []
  removedAttachmentIds.value = []
  pendingFiles.value = []
}

function toggleRemoveExistingAttachment(attId: string) {
  const idx = removedAttachmentIds.value.indexOf(attId)
  if (idx >= 0) {
    removedAttachmentIds.value.splice(idx, 1)
  } else {
    removedAttachmentIds.value.push(attId)
  }
}

function isAttachmentMarkedRemoved(attId: string): boolean {
  return removedAttachmentIds.value.includes(attId)
}

function removePendingFile(idx: number) {
  pendingFiles.value.splice(idx, 1)
}

function openBindRepoModal() {
  showBindRepoModal.value = true
}

async function patchCurrentTask(patch: Partial<Task>) {
  if (!detail.value) return
  errorMsg.value = ''
  try {
    await api.updateTask(detail.value.task.id, patch)
    await Promise.all([loadTasks(), loadDetail(detail.value.task.id)])
    emit('changed')
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '更新任务失败'
  }
}

async function removeCurrentTask() {
  if (!detail.value) return
  const ok = await askConfirm({
    title: '删除任务',
    message: `确认删除任务「${detail.value.task.title}」及其关联记录？此操作不可撤销。`,
    confirmText: '确认删除',
    danger: true,
  })
  if (!ok) return
  const deletedId = detail.value.task.id
  await api.deleteTask(deletedId)
  detailCache.delete(deletedId)
  detail.value = null
  selectedId.value = ''
  await loadTasks()
  emit('changed')
}

function onFileSelect(ev: Event) {
  const input = ev.target as HTMLInputElement
  if (input.files) {
    pendingFiles.value.push(...Array.from(input.files))
    input.value = ''
  }
}

function onPasteProgress(ev: ClipboardEvent) {
  const items = ev.clipboardData?.items
  if (!items) return
  for (const item of Array.from(items)) {
    if (item.kind === 'file') {
      const f = item.getAsFile()
      if (f) pendingFiles.value.push(f)
    }
  }
}

async function submitProgress() {
  if (!detail.value) return
  if (!progressForm.title.trim() && !progressForm.body.trim()) {
    errorMsg.value = '请填写进展标题或进展正文。'
    return
  }
  savingProgress.value = true
  errorMsg.value = ''
  const taskId = detail.value.task.id
  const editId = editingProgressId.value
  try {
    let targetProgressId: string
    if (editId) {
      await api.updateProgress(taskId, editId, {
        title: progressForm.title,
        body: progressForm.body,
        occurred_on: progressForm.occurred_on,
      })
      for (const attId of removedAttachmentIds.value) {
        await api.deleteAttachment(taskId, attId)
      }
      targetProgressId = editId
    } else {
      const entry = await api.addProgress(taskId, {
        title: progressForm.title,
        body: progressForm.body,
        occurred_on: progressForm.occurred_on,
      })
      targetProgressId = entry.id
    }
    for (const f of pendingFiles.value) {
      await api.uploadAttachment(taskId, f, targetProgressId)
    }
    expandedProgressIds[targetProgressId] = true
    progressForm.title = ''
    progressForm.body = ''
    closeProgressModal()
    noticeMsg.value = editId ? '工作进展已更新。' : '工作进展已保存。'
    await Promise.all([loadTasks(), loadDetail(taskId)])
    emit('changed')
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '保存进展失败'
  } finally {
    savingProgress.value = false
  }
}

async function deleteProgress(progressId: string) {
  if (!detail.value) return
  await api.deleteProgress(detail.value.task.id, progressId)
  await Promise.all([loadTasks(), loadDetail(detail.value.task.id)])
  emit('changed')
}

function progressSourceLabel(source?: string): string {
  switch (source) {
    case 'auto_digest':
      return 'AI 提炼'
    case 'auto_sync':
      return '自动草稿'
    case 'mcp':
      return 'Agent 上报'
    case 'auto_runner':
      return '自主执行'
    case 'bot':
      return '机器人'
    case 'projectbench':
      return '历史迁移'
    default:
      return '手动'
  }
}

function progressSourceClass(source?: string): string {
  switch (source) {
    case 'auto_digest':
      return 'prog-src-ai'
    case 'auto_sync':
      return 'prog-src-draft'
    case 'mcp':
      return 'prog-src-mcp'
    case 'auto_runner':
      return 'prog-src-runner'
    default:
      return ''
  }
}

async function triggerProgressDigest() {
  if (!detail.value || digestingProgress.value) return
  digestingProgress.value = true
  errorMsg.value = ''
  noticeMsg.value = ''
  try {
    const res = await api.digestTaskProgress(detail.value.task.id, { force: true, reason: 'manual' })
    await Promise.all([loadTasks(), loadDetail(detail.value.task.id)])
    emit('changed')
    if (res.skipped) {
      if (res.fallback_error) {
        errorMsg.value = `${res.skip_reason || 'AI 提炼失败'}（${res.fallback_error}）`
      } else {
        noticeMsg.value = res.skip_reason || '暂无可提炼的新增活动。'
      }
    } else if (res.used_ai) {
      noticeMsg.value = `已完成 AI 阶段进展提炼${res.used_profile ? `（模型：${res.used_profile}）` : ''}。`
    } else {
      noticeMsg.value = `模型暂不可用，已生成规则阶段摘要${res.fallback_error ? `（${res.fallback_error}）` : ''}。`
    }
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '提炼任务进展失败'
  } finally {
    digestingProgress.value = false
  }
}

async function bindRepo() {
  if (!detail.value || !repoForm.branch_name.trim()) {
    errorMsg.value = '请填写分支名称。'
    return
  }
  savingBindRepo.value = true
  errorMsg.value = ''
  try {
    await api.bindRepo(detail.value.task.id, {
      workstation_id: repoForm.workstation_id || undefined,
      repo_name: repoForm.repo_name,
      repo_path: repoForm.repo_path,
      branch_name: repoForm.branch_name,
    })
    repoForm.workstation_id = ''
    repoForm.repo_name = ''
    repoForm.repo_path = ''
    repoForm.branch_name = ''
    selectedCatalogRepoId.value = ''
    showBindRepoModal.value = false
    noticeMsg.value = '仓库分支已绑定。'
    await Promise.all([loadTasks(), loadDetail(detail.value.task.id)])
    emit('changed')
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '绑定仓库失败'
  } finally {
    savingBindRepo.value = false
  }
}

async function previewPrepareTaskBranches() {
  if (!detail.value) return
  errorMsg.value = ''
  preparingBranches.value = true
  try {
    preparePreviewJob.value = await api.previewBranchAction({
      operation: 'prepare_task',
      task_id: detail.value.task.id,
    })
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '生成一键切齐预览失败'
  } finally {
    preparingBranches.value = false
  }
}

async function confirmPrepareTaskBranches() {
  if (!preparePreviewJob.value) return
  errorMsg.value = ''
  preparingBranches.value = true
  try {
    const job = await api.executeBranchAction(preparePreviewJob.value.id)
    preparePreviewJob.value = null
    if (job.status === 'succeeded') {
      noticeMsg.value = `已切齐本任务关联分支（${job.description}）。`
      await loadWorkspaceRepos()
    } else if (job.status === 'queued' || job.status === 'running') {
      noticeMsg.value = '一键切齐分支指令已派发至工作节点队列，等待 lagrangian-agent 执行。'
    } else {
      errorMsg.value = job.error_msg || '切齐分支执行失败'
    }
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '执行切齐分支失败'
  } finally {
    preparingBranches.value = false
  }
}

async function unbindRepo(repoId: string) {
  if (!detail.value) return
  await api.unbindRepo(detail.value.task.id, repoId)
  await Promise.all([loadTasks(), loadDetail(detail.value.task.id)])
  emit('changed')
}

async function loadCommitCandidates() {
  if (!detail.value) return
  errorMsg.value = ''
  try {
    const res = await api.commitCandidates(detail.value.task.id, 60)
    candidates.value = res.candidates
    candidateWarnings.value = res.warnings
    selectedSHAs.value = []
    showCandidates.value = true
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '读取提交候选失败'
  }
}

async function bindSelectedCommits() {
  if (!detail.value || selectedSHAs.value.length === 0) return
  const picked = candidates.value.filter((c) => selectedSHAs.value.includes(c.sha))
  const res = await api.bindCommits(detail.value.task.id, picked)
  noticeMsg.value = `已绑定 ${res.bound.length} 条提交` + (res.skipped.length ? `，跳过 ${res.skipped.length} 条` : '')
  showCandidates.value = false
  await Promise.all([loadTasks(), loadDetail(detail.value.task.id)])
  emit('changed')
}

async function unbindCommit(commitId: string) {
  if (!detail.value) return
  await api.unbindCommit(detail.value.task.id, commitId)
  await Promise.all([loadTasks(), loadDetail(detail.value.task.id)])
  emit('changed')
}

async function runRebaseReconcile() {
  if (!detail.value) return
  errorMsg.value = ''
  try {
    const res = await api.reconcileRebases(detail.value.task.id)
    noticeMsg.value = `扫描 ${res.scanned_branches} 条分支，归并 ${res.replaced.length} 条被 rebase 替代的提交。`
    await Promise.all([loadTasks(), loadDetail(detail.value.task.id)])
    emit('changed')
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '核验 Rebase 归并失败'
  }
}

async function unlinkRemote(linkId: string) {
  if (!detail.value) return
  errorMsg.value = ''
  try {
    const target = detail.value.remote_links.find((x) => x.id === linkId)
    if (target?.remote_kind === 'merge_request') {
      unlinkedMRInSession.add(detail.value.task.id)
    }
    await api.unlinkRemote(detail.value.task.id, linkId)
    await loadDetail(detail.value.task.id)
    emit('changed')
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '解除外部关联失败'
  }
}

async function loadRemoteProjectOptions(connId: string) {
  remoteProjectOptions.value = []
  if (!connId) return
  try {
    const res = await api.gitlabProjects(connId)
    remoteProjectOptions.value = (res.projects || [])
      .map((p) => p.path_with_namespace)
      .filter(Boolean)
  } catch {
    // ignore autocomplete fetch failure
  }
}

function matchFullRemoteProject(raw: string): string {
  const s = raw.trim()
  if (!s || s.includes('/')) return s
  const low = s.toLowerCase()
  const hit = remoteProjectOptions.value.find((p) => {
    const seg = p.includes('/') ? p.slice(p.lastIndexOf('/') + 1) : p
    return seg.toLowerCase() === low
  })
  return hit || s
}

async function loadRemoteBranchOptions(searchOverride?: string) {
  const connId = remoteForm.connection_id
  const proj = matchFullRemoteProject(remoteForm.project)
  if (!connId || !proj) {
    remoteBranchOptions.value = []
    return
  }
  const seq = ++remoteBranchReqSeq
  loadingRemoteBranches.value = true
  try {
    const res = await api.codeHostBranches(
      connId,
      proj,
      (searchOverride ?? remoteForm.branch).trim(),
      30,
    )
    if (seq === remoteBranchReqSeq) {
      remoteBranchOptions.value = (res.branches || []).filter(Boolean)
    }
  } catch {
    // ignore autocomplete fetch failure while typing
  } finally {
    if (seq === remoteBranchReqSeq) {
      loadingRemoteBranches.value = false
    }
  }
}

function scheduleLoadRemoteBranches() {
  if (remoteBranchTimer) {
    clearTimeout(remoteBranchTimer)
    remoteBranchTimer = null
  }
  remoteBranchTimer = setTimeout(() => {
    remoteBranchTimer = null
    if (showRemoteCommits.value) {
      loadRemoteBranchOptions()
    }
  }, 220)
}

function onRemoteConnChange() {
  remoteBranchOptions.value = []
  loadRemoteProjectOptions(remoteForm.connection_id).then(() => {
    if (remoteForm.project.trim()) {
      remoteForm.project = matchFullRemoteProject(remoteForm.project)
      loadRemoteBranchOptions()
    }
  })
}

watch(
  () => [showRemoteCommits.value, remoteForm.connection_id, remoteForm.project, remoteForm.branch],
  ([open, connId, proj]) => {
    if (!open || !connId || !String(proj || '').trim()) return
    scheduleLoadRemoteBranches()
  },
)

onUnmounted(() => {
  window.removeEventListener('keydown', onTasksKeydown)
  window.removeEventListener('click', closeHeaderMenus)
  detailAbortController?.abort()
  detailAbortController = null
  if (searchDebounceTimer) {
    clearTimeout(searchDebounceTimer)
    searchDebounceTimer = null
  }
  if (remoteBranchTimer) {
    clearTimeout(remoteBranchTimer)
    remoteBranchTimer = null
  }
})

async function pickRemoteBranch(branchName: string) {
  remoteForm.branch = branchName
  await queryRemoteCommits()
}

async function openRemoteCommits() {
  showRemoteCommits.value = !showRemoteCommits.value
  if (showRemoteCommits.value) {
    if (gitlabConns.value.length === 0) {
      await loadGitLabConnections()
    }
    if (detail.value && detail.value.repos.length > 0) {
      if (!remoteForm.project.trim()) remoteForm.project = detail.value.repos[0].repo_name
      if (!remoteForm.branch.trim()) remoteForm.branch = detail.value.repos[0].branch_name
    }
    if (remoteForm.connection_id) {
      await loadRemoteProjectOptions(remoteForm.connection_id)
      if (remoteForm.project.trim()) {
        remoteForm.project = matchFullRemoteProject(remoteForm.project)
        await loadRemoteBranchOptions()
      }
    }
  }
}

async function queryRemoteCommits() {
  if (!remoteForm.connection_id || !remoteForm.project.trim() || !remoteForm.branch.trim()) {
    errorMsg.value = '请选择远端连接并填写仓库路径（如 owner/repo）与分支名。'
    return
  }
  loadingRemoteCommits.value = true
  errorMsg.value = ''
  try {
    const resolvedProj = matchFullRemoteProject(remoteForm.project)
    if (resolvedProj && resolvedProj !== remoteForm.project) {
      remoteForm.project = resolvedProj
    }
    let resolvedBranch = remoteForm.branch.trim()
    const exactKnown = remoteBranchOptions.value.find(
      (b) => b.toLowerCase() === resolvedBranch.toLowerCase(),
    )
    if (exactKnown) {
      resolvedBranch = exactKnown
      remoteForm.branch = exactKnown
    } else {
      try {
        const searchRes = await api.codeHostBranches(
          remoteForm.connection_id,
          resolvedProj,
          resolvedBranch,
          20,
        )
        const names = (searchRes.branches || []).filter(Boolean)
        if (names.length > 0) {
          remoteBranchOptions.value = names
          const exactHit = names.find((b) => b.toLowerCase() === resolvedBranch.toLowerCase())
          if (exactHit) {
            resolvedBranch = exactHit
            remoteForm.branch = exactHit
          } else if (names.length === 1) {
            resolvedBranch = names[0]
            remoteForm.branch = names[0]
            noticeMsg.value = `已模糊匹配分支：${names[0]}`
          } else {
            remoteCommits.value = []
            selectedRemoteSHAs.value = []
            noticeMsg.value = `模糊匹配到 ${names.length} 个分支，请点击下方候选分支或补充完整名称。`
            return
          }
        }
      } catch {
        // fallback to direct commit/MR query if branch search fails
      }
    }
    const res = await api.gitlabCommits(
      remoteForm.connection_id,
      resolvedProj,
      resolvedBranch,
    )
    remoteCommits.value = res.commits
    selectedRemoteSHAs.value = []
    if (res.commits.length === 0) {
      noticeMsg.value = '远端分支及已合并 MR 中未找到符合作者别名的提交。'
    }
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '查询远端 GitLab 提交失败'
  } finally {
    loadingRemoteCommits.value = false
  }
}

async function bindSelectedRemoteCommits() {
  if (!detail.value || selectedRemoteSHAs.value.length === 0) return
  errorMsg.value = ''
  try {
    const activeConn = gitlabConns.value.find((c) => c.id === remoteForm.connection_id)
    const src = activeConn ? `${activeConn.driver}_remote` : 'gitlab_remote'
    const picked = remoteCommits.value
      .filter((c) => selectedRemoteSHAs.value.includes(c.sha))
      .map((c) => ({
        repo_name: remoteForm.project.trim(),
        branch_name: remoteForm.branch.trim(),
        sha: c.sha,
        title: c.title,
        author: c.author,
        committed_at: c.committed_at,
        source: src,
      }))
    const res = await api.bindCommits(detail.value.task.id, picked)
    noticeMsg.value =
      `已绑定 ${res.bound.length} 条远端提交` +
      (res.skipped.length ? `，跳过 ${res.skipped.length} 条` : '')
    showRemoteCommits.value = false
    remoteCommits.value = []
    selectedRemoteSHAs.value = []
    await Promise.all([loadTasks(), loadDetail(detail.value.task.id)])
    emit('changed')
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '绑定远端提交失败'
  }
}

async function unlinkAgentThread(threadId: string) {
  if (!detail.value) return
  errorMsg.value = ''
  try {
    await api.unlinkTaskAgentThread(detail.value.task.id, threadId)
    await loadDetail(detail.value.task.id)
    emit('changed')
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '解除 Agent 对话绑定失败'
  }
}
</script>

<template>
  <div class="tasks-layout">
    <section class="card stack list-col">
      <div class="row" style="justify-content: space-between; gap: 6px">
        <strong>任务台账 ({{ tasks.length }})</strong>
        <div class="row" style="gap: 6px">
          <button
            class="ghost"
            :disabled="autoSyncingAll"
            title="扫描全部活跃任务：自动归组外部新工单、反写执行分支/工单、跨仓补齐同名分支并发现本人 MR/PR"
            @click="runAutoSyncAllTasks"
          >
            {{ autoSyncingAll ? '同步中…' : '自动同步' }}
          </button>
          <button v-if="showNewTask" class="ghost" @click="showNewTask = false">
            收起
          </button>
        </div>
      </div>

      <div v-if="showNewTask" class="new-task-box stack">
        <input v-model="newTask.title" placeholder="任务标题（必填）" />
        <textarea v-model="newTask.description" rows="2" placeholder="任务描述（可选）"></textarea>
        <div class="row">
          <select v-model="newTask.status">
            <option v-for="st in config.workflow.task_statuses" :key="st.key" :value="st.key">
              {{ st.label }}
            </option>
          </select>
          <select v-model="newTask.priority">
            <option value="low">低优先级</option>
            <option value="medium">中优先级</option>
            <option value="high">高优先级</option>
            <option value="urgent">紧急</option>
          </select>
        </div>
        <div class="row">
          <input v-model="newTask.due_date" type="date" title="截止日期" />
          <input v-model="newTask.tagsText" placeholder="标签，逗号分隔（可选）" />
        </div>
        <input v-model="newTask.next_action" placeholder="下一步行动（可选）" />
        <div class="row" style="justify-content: flex-end">
          <button class="primary" @click="createTask">创建</button>
        </div>
      </div>

      <div class="row">
        <input
          v-model="searchQuery"
          style="flex: 1; min-width: 0"
          placeholder="搜索任务…"
          @keyup.enter="loadTasks"
        />
        <select v-model="statusFilter" style="width: 112px; flex-shrink: 0" @change="loadTasks">
          <option value="">全部状态</option>
          <option v-for="st in config.workflow.task_statuses" :key="st.key" :value="st.key">
            {{ st.label }}
          </option>
        </select>
      </div>

      <label class="row muted" style="font-size: 12px; cursor: pointer">
        <input v-model="includeArchived" type="checkbox" style="width: auto" @change="loadTasks" />
        <span>包含已归档任务</span>
      </label>

      <div class="task-list stack">
        <div
          v-for="t in tasks"
          :key="t.id"
          class="task-item"
          :class="{ selected: t.id === selectedId }"
          @click="selectTask(t.id)"
        >
          <div class="row" style="justify-content: space-between">
            <span class="task-title">{{ t.title }}</span>
            <span class="badge">
              <span
                class="dot"
                :style="{ background: statusMap.get(t.status)?.color || '#64748b' }"
              ></span>
              {{ statusMap.get(t.status)?.label || t.status }}
            </span>
          </div>
          <div v-if="t.subtask_total && t.subtask_total > 0" class="task-progress-row">
            <div class="task-progress-track">
              <div
                class="task-progress-fill"
                :style="{ width: `${subtaskPercent(t.subtask_done, t.subtask_total)}%` }"
              ></div>
            </div>
            <span class="task-progress-text">{{ t.subtask_done || 0 }}/{{ t.subtask_total }}</span>
          </div>
          <div v-if="t.live_snapshot?.summary" class="muted task-live-line">
            {{ t.live_snapshot.summary }}
          </div>
          <div v-else-if="t.next_action" class="muted task-live-line">
            下一步：{{ t.next_action }}
          </div>
          <div class="row muted" style="font-size: 11px; flex-wrap: wrap; gap: 4px">
            <span>进展 {{ t.progress_count || 0 }}</span>
            <span>· 分支 {{ t.repo_count || 0 }}</span>
            <span>· 提交 {{ t.commit_count || 0 }}</span>
            <span v-if="t.open_mr_count && t.open_mr_count > 0" style="color: var(--accent-primary)">
              · 待合 MR {{ t.open_mr_count }}
            </span>
            <span
              v-if="(t.blocker && t.blocker.trim()) || (t.live_snapshot?.blockers?.length || 0) > 0"
              style="color: var(--accent-rose)"
            >
              · 有阻塞
            </span>
            <span
              v-else-if="t.subtask_blocked && t.subtask_blocked > 0"
              style="color: var(--accent-amber, #d29922)"
              title="任务主态势无阻塞，但子任务清单中仍有阻塞状态子项"
            >
              · 阻塞子项 {{ t.subtask_blocked }}
            </span>
          </div>
        </div>

        <p v-if="tasks.length === 0" class="muted" style="text-align: center; padding: 24px 0">
          暂无任务，点击右上角「+ 新建任务」开始记录。
        </p>
      </div>
    </section>

    <section class="stack detail-col">
      <FloatingToast
        :error="errorMsg"
        :notice="noticeMsg"
        :notice-action-label="pendingUndoSubtask ? '撤销' : ''"
        @clear-error="errorMsg = ''"
        @clear-notice="() => { noticeMsg = ''; pendingUndoSubtask = null }"
        @notice-action="undoLastSubtaskToggle"
      />

      <div
        v-if="detailLoading && (!detail || detail.task.id !== selectedId)"
        class="card row muted"
        style="padding: 10px 14px; font-size: 12px; gap: 8px"
      >
        <span>正在切换并加载任务详情…</span>
      </div>

      <template v-if="detail">
        <!-- Sticky Compact Task Header + 4-Tab Bar -->
        <div class="card stack task-sticky-header">
          <div class="row" style="justify-content: space-between; align-items: center; gap: 12px; flex-wrap: wrap">
            <input
              class="title-input"
              style="flex: 1; min-width: 220px"
              :value="detail.task.title"
              @change="patchCurrentTask({ title: ($event.target as HTMLInputElement).value })"
            />
            <div class="row" style="flex-wrap: wrap; gap: 6px; position: relative; flex-shrink: 0">
              <div v-if="verifiedTemplates.length > 0" style="position: relative">
                <button
                  class="primary"
                  title="带当前任务的仓库、分支、工单与任务 ID 上下文，一键预填工作流模板并发起执行"
                  @click.stop="showLaunchTplMenu = !showLaunchTplMenu; showMoreActionsMenu = false; showStatusMenu = false"
                >
                  发起模板 ▾
                </button>
                <div
                  v-if="showLaunchTplMenu"
                  class="card stack"
                  style="position: absolute; right: 0; top: calc(100% + 6px); z-index: 40; min-width: 260px; padding: 6px; gap: 4px; box-shadow: 0 12px 32px rgba(0, 0, 0, 0.28)"
                  @click.stop
                >
                  <button
                    v-for="tpl in verifiedTemplates"
                    :key="tpl.id"
                    type="button"
                    class="ghost"
                    style="text-align: left; justify-content: flex-start; padding: 7px 10px; display: flex; flex-direction: column; align-items: flex-start; gap: 2px"
                    @click="launchTemplateForCurrentTask(tpl)"
                  >
                    <span style="font-size: 12.5px; font-weight: 600">{{ tpl.name }}</span>
                    <span class="muted" style="font-size: 11px">{{ tpl.id }}</span>
                  </button>
                </div>
              </div>
              <button
                :disabled="autoLinkingTask"
                title="反写自动执行分支/工单、跨仓补齐本人同名分支、按真实工单吸附本人分支与 MR"
                @click="runAutoLinkForCurrentTask"
              >
                {{ autoLinkingTask ? '关联中…' : '自动关联' }}
              </button>
              <button @click="openTaskMetaModal">任务配置</button>
              <div style="position: relative">
                <button
                  type="button"
                  class="ghost"
                  title="更多操作"
                  aria-label="更多操作"
                  style="padding: 6px 9px; font-weight: 700; letter-spacing: 1px"
                  @click.stop="showMoreActionsMenu = !showMoreActionsMenu; showLaunchTplMenu = false; showStatusMenu = false"
                >
                  ···
                </button>
                <div
                  v-if="showMoreActionsMenu"
                  class="card stack header-dropdown-menu"
                  @click.stop
                >
                  <button
                    type="button"
                    class="ghost header-menu-item"
                    @click="showMoreActionsMenu = false; patchCurrentTask({ archived: !detail.task.archived })"
                  >
                    {{ detail.task.archived ? '恢复归档' : '归档任务' }}
                  </button>
                  <button
                    type="button"
                    class="ghost danger header-menu-item"
                    @click="showMoreActionsMenu = false; removeCurrentTask()"
                  >
                    删除任务
                  </button>
                </div>
              </div>
            </div>
          </div>

          <!-- Compact Status Dropdown & Meta Single Strip -->
          <div class="row task-header-meta-row">
            <div style="position: relative">
              <button
                type="button"
                class="status-pill-trigger"
                @click.stop="showStatusMenu = !showStatusMenu; showLaunchTplMenu = false; showMoreActionsMenu = false"
              >
                <span
                  class="dot"
                  :style="{ background: statusMap.get(detail.task.status)?.color || '#64748b' }"
                ></span>
                <span>{{ statusMap.get(detail.task.status)?.label || detail.task.status }}</span>
                <span class="muted" style="font-size: 10px">▾</span>
              </button>
              <div
                v-if="showStatusMenu"
                class="card stack header-dropdown-menu"
                style="left: 0; right: auto; min-width: 148px"
                @click.stop
              >
                <button
                  v-for="st in config.workflow.task_statuses"
                  :key="st.key"
                  type="button"
                  class="ghost header-menu-item"
                  :class="{ active: detail.task.status === st.key }"
                  @click="showStatusMenu = false; patchCurrentTask({ status: st.key })"
                >
                  <span class="dot" :style="{ background: st.color || '#64748b' }"></span>
                  <span style="flex: 1">{{ st.label }}</span>
                  <span v-if="detail.task.status === st.key" style="color: var(--accent-primary)">✓</span>
                </button>
              </div>
            </div>
            <div class="row task-meta-summary" style="flex-wrap: wrap; gap: 6px">
              <span class="badge">{{ priorityLabel(detail.task.priority) }}</span>
              <span v-if="detail.task.due_date" class="badge">截止 {{ detail.task.due_date }}</span>
              <span
                v-if="detail.task.auto_scope?.enabled"
                class="badge"
                style="color: var(--accent-primary)"
              >
                自动归集：{{
                  [
                    ...(detail.task.auto_scope.issue_prefixes || []),
                    ...(detail.task.auto_scope.title_keywords || []),
                  ].join(' / ') || '已开启'
                }}（{{ autoScopeActionLabel(detail.task.auto_scope.action_mode) }}）
              </span>
              <span v-for="tag in detail.task.tags || []" :key="tag" class="badge">#{{ tag }}</span>
            </div>
          </div>

          <!-- 4-Section Detail Sub-Tabs (Preserved Across Task Switches) -->
          <div class="detail-tabs" role="tablist">
            <button
              type="button"
              role="tab"
              class="detail-tab-btn"
              :class="{ active: detailTab === 'overview' }"
              @click="switchDetailTab('overview')"
            >
              <span>概览与待办</span>
              <span v-if="activeSubtaskOpen > 0" class="detail-tab-badge detail-tab-badge-accent">
                未完 {{ activeSubtaskOpen }}
              </span>
              <span v-else-if="activeSubtaskTotal > 0" class="detail-tab-badge">
                {{ activeSubtaskDone }}/{{ activeSubtaskTotal }}
              </span>
            </button>
            <button
              type="button"
              role="tab"
              class="detail-tab-btn"
              :class="{ active: detailTab === 'progress' }"
              @click="switchDetailTab('progress')"
            >
              <span>工作进展</span>
              <span class="detail-tab-badge">{{ detail.progress.length }}</span>
            </button>
            <button
              type="button"
              role="tab"
              class="detail-tab-btn"
              :class="{ active: detailTab === 'code' }"
              @click="switchDetailTab('code')"
            >
              <span>工单与代码</span>
              <span class="detail-tab-badge">{{ codeTabCount }}</span>
            </button>
            <button
              type="button"
              role="tab"
              class="detail-tab-btn"
              :class="{ active: detailTab === 'agents' }"
              @click="switchDetailTab('agents')"
            >
              <span>AI 对话</span>
              <span class="detail-tab-badge">{{ detail.agent_threads?.length || 0 }}</span>
            </button>
          </div>
        </div>

        <!-- Scrollable / Viewport-Aligned Tab Body -->
        <div ref="detailBodyRef" class="detail-body is-locked">
        <!-- TAB 1: Overview & Open Subtasks -->
        <template v-if="detailTab === 'overview'">
          <div
            v-if="
              detail.task.description ||
              (detail.task.blocker && (!detail.task.live_snapshot || !(detail.task.live_snapshot.blockers?.length))) ||
              (detail.task.next_action && !detail.task.live_snapshot)
            "
            class="card stack overview-desc-card"
            style="gap: 8px; padding: 10px 16px"
          >
            <div
              v-if="detail.task.blocker && (!detail.task.live_snapshot || !(detail.task.live_snapshot.blockers?.length))"
              style="
                color: var(--accent-rose);
                background: rgba(248, 81, 73, 0.08);
                border: 1px solid rgba(248, 81, 73, 0.25);
                border-radius: 8px;
                padding: 6px 10px;
                font-size: 12.5px;
                line-height: 1.5;
                white-space: normal;
                overflow-wrap: anywhere;
                word-break: break-word;
              "
            >
              <strong>阻塞：</strong>{{ detail.task.blocker }}
            </div>
            <div
              v-if="detail.task.next_action && !detail.task.live_snapshot"
              class="muted"
              style="font-size: 12.5px; line-height: 1.5; overflow-wrap: anywhere"
            >
              下一步：{{ detail.task.next_action }}
            </div>
            <div v-if="detail.task.description" class="task-desc-row">
              <p
                class="task-desc-preview"
                :class="{ 'is-clamped': isLongDescription && !descExpanded }"
                style="margin: 0; flex: 1; min-width: 0"
              >
                {{ detail.task.description }}
              </p>
              <button
                v-if="isLongDescription"
                type="button"
                class="ghost"
                style="padding: 2px 8px; font-size: 11.5px; flex-shrink: 0; align-self: flex-start"
                @click="descExpanded = !descExpanded"
              >
                {{ descExpanded ? '收起' : '展开全文' }}
              </button>
            </div>
          </div>

          <div class="overview-split-grid">
          <!-- Live Panoramic Snapshot Card -->
          <div class="card stack live-snapshot-card overview-pane-card">
            <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px; flex-shrink: 0">
              <div class="row" style="gap: 8px; flex-wrap: wrap">
                <strong>实时全景态</strong>
                <span v-if="detail.task.live_snapshot" class="badge">
                  {{ detail.task.live_snapshot.used_ai ? 'AI 自动维护' : '规则汇总' }}
                </span>
                <span v-if="detail.task.live_snapshot?.updated_at" class="muted" style="font-size: 12px">
                  更新于 {{ formatSnapshotTime(detail.task.live_snapshot.updated_at) }}
                </span>
              </div>
              <div class="row" style="gap: 6px">
                <button
                  v-if="detail.task.live_snapshot"
                  type="button"
                  class="ghost"
                  style="padding: 3px 8px; font-size: 12px"
                  @click="liveSnapshotCollapsed = !liveSnapshotCollapsed"
                >
                  {{ liveSnapshotCollapsed ? '展开四象限' : '收起四象限' }}
                </button>
                <button
                  type="button"
                  class="ghost"
                  :disabled="refreshingLiveState"
                  title="同步 MR/工单/分支与近期 AI 对话结论，立即更新实时全景态与子任务进度"
                  @click="refreshCurrentLiveState"
                >
                  {{ refreshingLiveState ? '刷新中…' : '刷新态势' }}
                </button>
              </div>
            </div>

            <div class="overview-pane-scroll stack">
            <template v-if="detail.task.live_snapshot">
              <p class="live-summary-text">{{ detail.task.live_snapshot.summary }}</p>
              <div v-if="!liveSnapshotCollapsed" class="live-grid">
              <div class="live-quad">
                <div class="live-quad-title live-done">已闭环事项 ({{ detail.task.live_snapshot.completed_items.length }})</div>
                <ul v-if="detail.task.live_snapshot.completed_items.length > 0" class="live-list">
                  <li v-for="(item, idx) in detail.task.live_snapshot.completed_items" :key="'c' + idx">
                    {{ item }}
                  </li>
                </ul>
                <div v-else class="muted" style="font-size: 12px">暂无已闭环记录</div>
              </div>
              <div class="live-quad">
                <div class="live-quad-title live-pending">待收尾项 ({{ detail.task.live_snapshot.pending_items.length }})</div>
                <ul v-if="detail.task.live_snapshot.pending_items.length > 0" class="live-list">
                  <li v-for="(item, idx) in detail.task.live_snapshot.pending_items" :key="'p' + idx">
                    {{ item }}
                  </li>
                </ul>
                <div v-else class="muted" style="font-size: 12px">当前无明显待收尾项</div>
              </div>
              <div class="live-quad">
                <div class="live-quad-title live-blocked">当前阻塞 ({{ detail.task.live_snapshot.blockers.length }})</div>
                <ul v-if="detail.task.live_snapshot.blockers.length > 0" class="live-list">
                  <li v-for="(item, idx) in detail.task.live_snapshot.blockers" :key="'b' + idx">
                    {{ item }}
                  </li>
                </ul>
                <div v-else class="muted" style="font-size: 12px">暂无阻塞</div>
              </div>
              <div class="live-quad">
                <div class="live-quad-title live-next">下一步行动 ({{ detail.task.live_snapshot.next_actions.length }})</div>
                <ul v-if="detail.task.live_snapshot.next_actions.length > 0" class="live-list">
                  <li v-for="(item, idx) in detail.task.live_snapshot.next_actions" :key="'n' + idx">
                    {{ item }}
                  </li>
                </ul>
                <div v-else class="muted" style="font-size: 12px">待后续活动自动补充</div>
              </div>
            </div>
          </template>
          <p v-else class="muted" style="font-size: 12.5px; margin: 0">
            暂无全景态快照；点击右上角「刷新态势」或等待系统下一次自动同步防抖触发后生成。
          </p>
            </div>
        </div>

        <!-- Structured Subtasks Checklist Card -->
        <div class="card stack overview-pane-card">
          <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px; flex-shrink: 0">
            <div class="row" style="gap: 8px; flex-wrap: wrap">
              <strong>子任务清单 ({{ activeSubtaskDone }}/{{ activeSubtaskTotal }})</strong>
              <div
                v-if="activeSubtaskTotal > 0"
                class="task-progress-track segmented"
                style="width: 120px"
                :title="subtaskSegments.tooltip"
              >
                <div
                  v-if="subtaskSegments.donePct > 0"
                  class="seg-done"
                  :style="{ width: `${subtaskSegments.donePct}%` }"
                ></div>
                <div
                  v-if="subtaskSegments.inProgressPct > 0"
                  class="seg-in-progress"
                  :style="{ width: `${subtaskSegments.inProgressPct}%` }"
                ></div>
                <div
                  v-if="subtaskSegments.blockedPct > 0"
                  class="seg-blocked"
                  :style="{ width: `${subtaskSegments.blockedPct}%` }"
                ></div>
                <div
                  v-if="subtaskSegments.todoPct > 0"
                  class="seg-todo"
                  :style="{ width: `${subtaskSegments.todoPct}%` }"
                ></div>
              </div>
            </div>
            <div class="row" style="gap: 6px; flex-wrap: wrap">
              <button
                type="button"
                :class="subtaskFilter === 'open' ? 'primary' : 'ghost'"
                style="padding: 3px 8px; font-size: 12px"
                @click="subtaskFilter = 'open'"
              >
                未完成
              </button>
              <button
                type="button"
                :class="subtaskFilter === 'all' ? 'primary' : 'ghost'"
                style="padding: 3px 8px; font-size: 12px"
                @click="subtaskFilter = 'all'"
              >
                全部
              </button>
              <button
                type="button"
                :class="subtaskFilter === 'done' ? 'primary' : 'ghost'"
                style="padding: 3px 8px; font-size: 12px"
                @click="subtaskFilter = 'done'"
              >
                已完成
              </button>
              <button type="button" @click="showAddSubtask = !showAddSubtask">
                {{ showAddSubtask ? '收起' : '+ 添加子项' }}
              </button>
            </div>
          </div>

          <div v-if="showAddSubtask" class="subtask-add-box stack">
            <div class="row" style="gap: 8px">
              <input
                v-model="newSubtask.title"
                style="flex: 1"
                placeholder="子任务标题（例如：MR !123 合入 / 冒烟回归复测）"
                @keyup.enter="createSubtaskItem"
              />
              <select v-model="newSubtask.category" style="width: 112px">
                <option value="code_mr">代码/MR</option>
                <option value="issue">工单</option>
                <option value="verification">验证</option>
                <option value="deployment">部署</option>
                <option value="investigation">排查</option>
                <option value="general">子项</option>
              </select>
              <button class="primary" :disabled="savingSubtask" @click="createSubtaskItem">
                {{ savingSubtask ? '保存中…' : '添加' }}
              </button>
            </div>
            <input v-model="newSubtask.detail" placeholder="补充说明或阻塞原因（可选）" />
          </div>

          <div v-if="filteredSubtasks.length > 0" class="overview-pane-scroll stack" style="gap: 6px">
            <div
              v-for="st in filteredSubtasks"
              :key="st.id"
              class="subtask-row"
              :class="{ 'is-done': st.status === 'done', 'is-blocked': st.status === 'blocked' }"
            >
              <input
                type="checkbox"
                class="subtask-check"
                :checked="st.status === 'done'"
                title="切换完成状态（手动修改将自动锁定，不被后续自动刷新覆写）"
                @change="toggleSubtaskDone(st)"
              />
              <div class="subtask-main">
                <div class="row" style="gap: 6px; flex-wrap: wrap">
                  <span class="badge subtask-cat">{{ subtaskCategoryLabel(st.category) }}</span>
                  <span class="subtask-title">{{ st.title }}</span>
                  <a
                    v-if="st.source_ref?.url"
                    :href="st.source_ref.url"
                    target="_blank"
                    rel="noreferrer"
                    class="subtask-link"
                  >
                    链接 ↗
                  </a>
                </div>
                <div v-if="st.detail" class="muted subtask-detail">{{ st.detail }}</div>
              </div>
              <div class="row subtask-actions" style="gap: 6px">
                <span class="muted" style="font-size: 11px">{{ subtaskSourceLabel(st) }}</span>
                <select
                  :value="st.status"
                  class="subtask-status-select"
                  @change="changeSubtaskStatus(st, ($event.target as HTMLSelectElement).value)"
                >
                  <option value="todo">待处理</option>
                  <option value="in_progress">进行中</option>
                  <option value="blocked">阻塞</option>
                  <option value="done">已完成</option>
                  <option value="canceled">已取消</option>
                </select>
                <button
                  type="button"
                  class="ghost"
                  style="padding: 2px 6px; font-size: 11.5px; color: var(--accent-rose)"
                  title="删除子任务（自动生成项删除后将锁定，不再自动重建）"
                  @click="removeSubtaskItem(st)"
                >
                  删
                </button>
              </div>
            </div>
          </div>
          <p v-else class="muted" style="font-size: 12.5px; margin: 0">
            {{ allSubtasks.length === 0 ? '暂无子任务；自动同步 MR/工单/对话后将自动生成，也可点击「+ 添加子项」手动补充。' : '当前筛选条件下无子任务。' }}
          </p>
        </div>
          </div>
        </template>

        <!-- TAB 2: Progress & Attachments -->
        <template v-else-if="detailTab === 'progress'">
        <div class="card stack overview-pane-card">
          <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px; flex-shrink: 0">
            <strong>工作进展与证据附件 ({{ detail.progress.length }})</strong>
            <div class="row" style="gap: 8px; flex-wrap: wrap">
              <button
                v-if="visibleProgress.length > 0"
                type="button"
                class="ghost"
                @click="toggleAllVisibleProgress"
              >
                {{ allVisibleProgressExpanded ? '全部收起' : '全部展开' }}
              </button>
              <button
                type="button"
                :disabled="digestingProgress"
                title="综合近期代码提交、MR/工单、AI 对话与 Agent 步骤记录，由 AI 提炼阶段进展"
                @click="triggerProgressDigest"
              >
                {{ digestingProgress ? 'AI 提炼中…' : 'AI 提炼进展' }}
              </button>
              <button class="primary" @click="openProgressModal">+ 记录进展</button>
            </div>
          </div>

          <div class="overview-pane-scroll stack">
          <div v-if="detail.progress.length === 0" class="muted" style="font-size: 12.5px">
            暂无进展记录。同步到新提交/MR/工单/AI 对话时将自动汇总当日草稿，也可点击「AI 提炼进展」立即总结或手动记录。
          </div>

          <div
            v-for="p in visibleProgress"
            :key="p.id"
            class="progress-item stack"
            :class="{ collapsed: !isProgressExpanded(p.id) }"
          >
            <div
              class="row progress-item-head"
              role="button"
              tabindex="0"
              :aria-expanded="isProgressExpanded(p.id)"
              @click="toggleProgressItem(p.id)"
              @keydown.enter.prevent="toggleProgressItem(p.id)"
              @keydown.space.prevent="toggleProgressItem(p.id)"
            >
              <div class="row progress-head-main">
                <span class="progress-chevron">{{ isProgressExpanded(p.id) ? '▾' : '▸' }}</span>
                <strong class="progress-title">{{ p.title }}</strong>
                <span class="badge">{{ p.occurred_on }}</span>
                <span class="badge" :class="progressSourceClass(p.source)">{{ progressSourceLabel(p.source) }}</span>
                <span
                  v-if="!isProgressExpanded(p.id) && p.attachments?.length"
                  class="badge"
                >
                  附件 {{ p.attachments.length }}
                </span>
              </div>
              <div class="row" style="gap: 4px; flex-shrink: 0">
                <button
                  type="button"
                  class="ghost"
                  style="padding: 3px 8px; font-size: 12px"
                  @click.stop="toggleProgressItem(p.id)"
                >
                  {{ isProgressExpanded(p.id) ? '收起' : '展开' }}
                </button>
                <button
                  type="button"
                  class="ghost"
                  style="padding: 3px 8px; font-size: 12px"
                  @click.stop="openEditProgressModal(p)"
                >
                  编辑
                </button>
                <button
                  type="button"
                  class="ghost danger"
                  style="padding: 3px 8px; font-size: 12px"
                  @click.stop="deleteProgress(p.id)"
                >
                  删除
                </button>
              </div>
            </div>
            <template v-if="isProgressExpanded(p.id)">
              <div
                v-if="p.body"
                class="progress-body progress-md"
                @click="onProgressMarkdownClick($event, p)"
                v-html="renderSafeMarkdown(p.body)"
              />
              <div v-if="p.attachments?.length" class="progress-attachments stack" style="gap: 10px">
              <!-- Inline Live HTML Visualizations -->
              <div
                v-for="a in p.attachments.filter((x) => isHtmlAttachment(x))"
                :key="a.id"
                class="html-viz-card stack"
              >
                <div class="row html-viz-bar">
                  <div class="row" style="gap: 8px; min-width: 0">
                    <span class="badge" style="color: var(--accent-primary)">HTML 可视化</span>
                    <strong class="viz-filename">{{ a.filename }}</strong>
                  </div>
                  <div class="row" style="gap: 6px; flex-wrap: wrap">
                    <button class="ghost" style="padding: 3px 8px; font-size: 12px" @click="toggleHtmlPreview(a.id)">
                      {{ collapsedHtmlPreviews[a.id] ? '展开预览' : '收起预览' }}
                    </button>
                    <button class="ghost" style="padding: 3px 8px; font-size: 12px" @click="lightboxAttachment = a">
                      放大查看
                    </button>
                    <a
                      :href="attachmentAccessURL(a.download_url)"
                      target="_blank"
                      rel="noopener"
                      class="viz-link-btn"
                    >
                      新标签打开 ↗
                    </a>
                    <a
                      :href="attachmentAccessURL(a.download_url, true)"
                      :download="a.filename"
                      class="viz-link-btn"
                    >
                      下载
                    </a>
                  </div>
                </div>
                <iframe
                  v-if="!collapsedHtmlPreviews[a.id]"
                  class="html-viz-frame"
                  :src="attachmentAccessURL(a.download_url)"
                  :title="a.filename"
                  sandbox="allow-scripts allow-popups"
                  loading="lazy"
                />
              </div>

              <!-- Inline Markdown Previews -->
              <div
                v-for="a in p.attachments.filter((x) => isMarkdownAttachment(x))"
                :key="a.id"
                class="html-viz-card stack"
              >
                <div class="row html-viz-bar">
                  <div class="row" style="gap: 8px; min-width: 0">
                    <span class="badge" style="color: var(--accent-cyan, var(--accent-primary))">Markdown 文档</span>
                    <strong class="viz-filename">{{ a.filename }}</strong>
                  </div>
                  <div class="row" style="gap: 6px; flex-wrap: wrap">
                    <button class="ghost" style="padding: 3px 8px; font-size: 12px" @click="toggleMdPreview(a.id)">
                      {{ collapsedMdPreviews[a.id] ? '展开预览' : '收起预览' }}
                    </button>
                    <button class="ghost" style="padding: 3px 8px; font-size: 12px" @click="lightboxAttachment = a">
                      放大查看
                    </button>
                    <a
                      :href="attachmentAccessURL(a.download_url, true)"
                      :download="a.filename"
                      class="viz-link-btn"
                    >
                      下载
                    </a>
                  </div>
                </div>
                <MarkdownAttachmentPreview
                  v-if="!collapsedMdPreviews[a.id]"
                  :attachment="a"
                  mode="inline"
                />
              </div>

              <!-- Image & Other Attachments -->
              <div
                v-if="p.attachments.some((x) => !isHtmlAttachment(x) && !isMarkdownAttachment(x))"
                class="row"
                style="flex-wrap: wrap; gap: 8px"
              >
                <template
                  v-for="a in p.attachments.filter((x) => !isHtmlAttachment(x) && !isMarkdownAttachment(x))"
                  :key="a.id"
                >
                  <button
                    v-if="isImageAttachment(a) || isPdfAttachment(a) || isTextAttachment(a)"
                    type="button"
                    class="att-chip"
                    @click="lightboxAttachment = a"
                  >
                    <img
                      v-if="isImageAttachment(a)"
                      :src="attachmentAccessURL(a.download_url)"
                      :alt="a.filename"
                      class="att-thumb"
                    />
                    <span>{{ a.filename }}</span>
                  </button>
                  <a
                    v-else
                    :href="attachmentAccessURL(a.download_url, true)"
                    :download="a.filename"
                    class="att-chip"
                  >
                    <span>{{ a.filename }}</span>
                  </a>
                </template>
              </div>
            </div>
            </template>
          </div>

          <div v-if="detail.progress.length > DEFAULT_SECTION_LIMIT" class="load-more-bar row">
            <span class="muted" style="font-size: 12px">
              已显示 {{ visibleProgress.length }} / {{ detail.progress.length }} 条进展
            </span>
            <div class="row" style="gap: 8px">
              <button
                v-if="detail.progress.length > progressLimit"
                @click="progressLimit += LOAD_MORE_STEP"
              >
                查看更多（+{{ Math.min(LOAD_MORE_STEP, detail.progress.length - progressLimit) }}）
              </button>
              <button
                v-if="progressLimit > DEFAULT_SECTION_LIMIT"
                class="ghost"
                @click="progressLimit = DEFAULT_SECTION_LIMIT"
              >
                收起
              </button>
            </div>
          </div>
          </div>
        </div>
        </template>

        <!-- TAB 3: Issues, MRs, Wiki, Repos & Commits -->
        <template v-else-if="detailTab === 'code'">
        <div
          class="overview-split-grid code-split-grid"
          :class="{ 'single-col': !(detail.remote_links?.length || detail.repos?.length || wikiConns.length) }"
        >
        <div
          v-if="detail.remote_links?.length || detail.repos?.length || wikiConns.length"
          class="card stack overview-pane-card"
        >
          <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px; flex-shrink: 0">
            <strong>关联外部工单、MR 与 Wiki 需求文档 ({{ detail.remote_links.length }})</strong>
            <div class="row" style="gap: 6px; flex-wrap: wrap">
              <button
                v-if="wikiConns.length"
                type="button"
                @click="openLinkWikiModal"
              >
                + 关联 Wiki 需求
              </button>
              <button
                class="ghost"
                :disabled="syncingRemoteLinks"
                @click="syncRemoteLinks(detail.task.id, true, false)"
              >
                {{ syncingRemoteLinks ? '同步远端中…' : '同步远端状态与版本' }}
              </button>
            </div>
          </div>
          <div class="overview-pane-scroll stack" style="gap: 6px">
          <div v-if="!detail.remote_links.length" class="muted" style="font-size: 13px">
            暂无已关联的外部工单、MR / PR 或 Wiki 需求文档；可点击「+ 关联 Wiki 需求」粘贴 Confluence 链接绑定，或点击「同步远端状态与版本」。
          </div>
          <div v-for="rl in detail.remote_links" :key="rl.id" class="row commit-row">
            <span
              class="badge"
              :style="
                rl.remote_kind === 'merge_request'
                  ? { background: 'var(--bg-active)', color: 'var(--accent-primary)' }
                  : rl.remote_kind === 'wiki_page'
                    ? { background: 'var(--ok-bg)', color: 'var(--accent-emerald)' }
                    : {}
              "
            >
              {{ rl.remote_kind === 'issue' ? '工单' : rl.remote_kind === 'wiki_page' ? 'Wiki 需求' : 'MR / PR' }}
            </span>
            <a
              v-if="rl.web_url"
              :href="rl.web_url"
              target="_blank"
              rel="noopener"
              style="color: var(--accent-cyan); text-decoration: none; font-weight: 600; white-space: nowrap"
            >
              {{ rl.remote_key }}
            </a>
            <code
              v-else
              class="copyable-code"
              title="点击复制标识"
              style="white-space: nowrap"
              @click="copyText(rl.remote_key, '标识')"
            >{{ rl.remote_key }}</code>
            <span style="flex: 1; min-width: 0">{{ rl.title }}</span>
            <span class="badge" :style="remoteStateBadgeStyle(rl.remote_kind, rl.remote_state, rl.state_category)">
              {{ remoteStateLabel(rl.remote_kind, rl.remote_state) }}
            </span>
            <button
              v-if="rl.remote_kind === 'wiki_page'"
              type="button"
              class="ghost"
              @click="openWikiLinkPreview(rl)"
            >
              页内预览
            </button>
            <button class="ghost danger" @click="unlinkRemote(rl.id)">解绑</button>
          </div>
          </div>
        </div>

        <div class="card stack overview-pane-card">
          <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px; flex-shrink: 0">
            <strong>关联仓库分支与 Git 提交 ({{ detail.commits.length }})</strong>
            <div class="row" style="flex-wrap: wrap; gap: 6px">
              <button class="primary" @click="openBindRepoModal">+ 绑定分支</button>
              <button v-if="detail.repos.length" :disabled="preparingBranches" @click="previewPrepareTaskBranches">
                一键切齐分支
              </button>
              <button @click="loadCommitCandidates">绑定本地提交</button>
              <button v-if="gitlabConns.length" @click="openRemoteCommits">
                {{ showRemoteCommits ? '收起远端拉取' : '拉取远端提交 (GitLab/GitHub)' }}
              </button>
              <button @click="runRebaseReconcile">核验 Rebase 归并</button>
            </div>
          </div>

          <div class="overview-pane-scroll stack">

          <div v-if="showRemoteCommits" class="candidates-box stack">
            <div class="row" style="justify-content: space-between; flex-wrap: wrap">
              <strong>从远端 GitLab / GitHub 拉取分支或已合并 MR / PR 提交</strong>
              <button
                v-if="remoteCommits.length"
                class="primary"
                :disabled="!selectedRemoteSHAs.length"
                @click="bindSelectedRemoteCommits"
              >
                绑定已选远端提交 ({{ selectedRemoteSHAs.length }})
              </button>
            </div>
            <div class="grid-3">
              <select
                v-model="remoteForm.connection_id"
                @change="onRemoteConnChange"
              >
                <option v-for="c in gitlabConns" :key="c.id" :value="c.id">
                  [{{ c.driver }}] {{ c.name }}
                </option>
              </select>
              <input
                v-model="remoteForm.project"
                list="remote-repo-suggestions"
                placeholder="仓库路径，如 owner/repo（支持直接输入仓库名或 URL）"
              />
              <datalist id="remote-repo-suggestions">
                <option v-for="p in remoteProjectOptions" :key="p" :value="p" />
              </datalist>
              <div class="row">
                <input
                  v-model="remoteForm.branch"
                  list="remote-branch-suggestions"
                  placeholder="远端分支名（支持模糊搜索，如 1466 / fix/）"
                  @keyup.enter="queryRemoteCommits"
                />
                <datalist id="remote-branch-suggestions">
                  <option v-for="b in remoteBranchOptions" :key="b" :value="b" />
                </datalist>
                <button
                  class="primary"
                  style="white-space: nowrap"
                  :disabled="loadingRemoteCommits"
                  @click="queryRemoteCommits"
                >
                  {{ loadingRemoteCommits ? '查询中…' : '查询' }}
                </button>
              </div>
            </div>
            <div
              v-if="loadingRemoteBranches || remoteBranchFuzzyChips.length"
              class="row"
              style="flex-wrap: wrap; gap: 6px; align-items: center"
            >
              <span class="muted" style="font-size: 12px">
                {{ loadingRemoteBranches ? '搜索候选分支…' : '候选分支（点击直接查询）：' }}
              </span>
              <button
                v-for="b in remoteBranchFuzzyChips"
                :key="b"
                type="button"
                class="ghost"
                style="padding: 2px 8px; font-size: 12px; border: 1px solid var(--hairline)"
                @click="pickRemoteBranch(b)"
              >
                {{ b }}
              </button>
            </div>
            <label v-for="rc in remoteCommits" :key="rc.sha" class="row cand-row">
              <input
                v-model="selectedRemoteSHAs"
                type="checkbox"
                :value="rc.sha"
                style="width: auto"
              />
              <code>{{ rc.sha.slice(0, 8) }}</code>
              <span style="flex: 1">{{ rc.title }}</span>
              <span class="muted">{{ rc.author }}</span>
            </label>
          </div>

          <div v-if="preparePreviewJob" class="candidates-box stack">
            <div class="row" style="justify-content: space-between; flex-wrap: wrap">
              <strong>确认执行：{{ preparePreviewJob.description }}</strong>
              <div class="row">
                <button class="primary" :disabled="preparingBranches" @click="confirmPrepareTaskBranches">
                  {{ preparingBranches ? '执行中…' : '确认切齐分支' }}
                </button>
                <button class="ghost" @click="preparePreviewJob = null">取消</button>
              </div>
            </div>
            <pre class="prepare-code">{{ preparePreviewJob.commands.join('\n') }}</pre>
          </div>

          <div v-if="detail.repos.length === 0 && detail.commits.length === 0" class="muted" style="font-size: 12.5px">
            暂未绑定仓库分支或提交，点击右上角「+ 绑定分支」关联代码分支。
          </div>

          <div v-if="detail.repos.length" class="row" style="flex-wrap: wrap">
            <span v-for="r in detail.repos" :key="r.id" class="badge">
              <span>{{ r.repo_name }} @ </span>
              <span
                class="copyable-inline"
                title="点击复制分支名"
                @click="copyText(r.branch_name, '分支名')"
              >{{ r.branch_name }}</span>
              <button class="ghost" style="padding: 0 4px" @click="unbindRepo(r.id)">×</button>
            </span>
          </div>

          <div v-if="showCandidates" class="candidates-box stack">
            <div class="row" style="justify-content: space-between">
              <strong>可选提交候选（已按作者别名过滤）</strong>
              <div class="row">
                <button class="primary" :disabled="!selectedSHAs.length" @click="bindSelectedCommits">
                  确认绑定 ({{ selectedSHAs.length }})
                </button>
                <button @click="showCandidates = false">关闭</button>
              </div>
            </div>
            <div v-for="w in candidateWarnings" :key="w" class="muted">{{ w }}</div>
            <label v-for="c in candidates" :key="c.sha" class="row cand-row">
              <input
                v-model="selectedSHAs"
                type="checkbox"
                :value="c.sha"
                :disabled="c.already_bound || c.superseded"
                style="width: auto"
              />
              <code>{{ c.sha.slice(0, 8) }}</code>
              <span style="flex: 1">{{ c.title }}</span>
              <span class="muted">{{ c.repo_name }}/{{ c.branch_name }}</span>
              <span v-if="c.superseded" class="badge">已归并</span>
              <span v-else-if="c.already_bound" class="badge">已绑定</span>
            </label>
          </div>

          <div v-for="c in visibleCommits" :key="c.id" class="row commit-row">
            <code
              class="copyable-code"
              :title="`点击复制完整 SHA (${c.sha})`"
              @click="copyText(c.sha, 'Commit SHA')"
            >{{ c.sha.slice(0, 8) }}</code>
            <span style="flex: 1">{{ c.title }}</span>
            <span class="badge">{{ c.repo_name }}</span>
            <span
              v-if="c.branch_name"
              class="muted copyable-inline"
              style="font-size: 11px"
              title="点击复制分支名"
              @click="copyText(c.branch_name, '分支名')"
            >{{ c.branch_name }}</span>
            <button class="ghost danger" @click="unbindCommit(c.id)">解绑</button>
          </div>

          <div v-if="detail.commits.length > DEFAULT_SECTION_LIMIT" class="load-more-bar row">
            <span class="muted" style="font-size: 12px">
              已显示 {{ visibleCommits.length }} / {{ detail.commits.length }} 条提交
            </span>
            <div class="row" style="gap: 8px">
              <button
                v-if="detail.commits.length > commitsLimit"
                @click="commitsLimit += LOAD_MORE_STEP"
              >
                查看更多（+{{ Math.min(LOAD_MORE_STEP, detail.commits.length - commitsLimit) }}）
              </button>
              <button
                v-if="commitsLimit > DEFAULT_SECTION_LIMIT"
                class="ghost"
                @click="commitsLimit = DEFAULT_SECTION_LIMIT"
              >
                收起
              </button>
            </div>
          </div>
          </div>
        </div>
        </div>
        </template>

        <!-- TAB 4: Linked Agent Threads -->
        <template v-else-if="detailTab === 'agents'">
        <div class="card stack overview-pane-card">
          <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px; flex-shrink: 0">
            <strong>关联 Agent 对话索引 ({{ detail.agent_threads?.length || 0 }})</strong>
            <span class="muted" style="font-size: 12px">在「Agent 对话」视图可绑定更多 Codex / Antigravity 会话</span>
          </div>
          <div class="overview-pane-scroll stack" style="gap: 8px">
          <div v-if="!detail.agent_threads || detail.agent_threads.length === 0" class="muted" style="font-size: 12px">
            暂未关联 Agent 对话索引。
          </div>
          <div v-for="at in visibleAgentThreads" :key="at.id" class="commit-row stack" style="gap: 4px">
            <div class="row" style="justify-content: space-between; flex-wrap: wrap">
              <div class="row" style="gap: 6px">
                <span class="badge">{{ at.source }}</span>
                <span class="badge">{{ at.workstation_name || at.workstation_id }}</span>
                <strong>{{ at.title }}</strong>
              </div>
              <button class="ghost danger" @click="unlinkAgentThread(at.id)">解绑</button>
            </div>
            <div v-if="at.summary" class="muted" style="font-size: 12px; white-space: pre-wrap">{{ at.summary }}</div>
          </div>

          <div v-if="(detail.agent_threads?.length || 0) > DEFAULT_SECTION_LIMIT" class="load-more-bar row">
            <span class="muted" style="font-size: 12px">
              已显示 {{ visibleAgentThreads.length }} / {{ detail.agent_threads?.length || 0 }} 条对话
            </span>
            <div class="row" style="gap: 8px">
              <button
                v-if="(detail.agent_threads?.length || 0) > threadsLimit"
                @click="threadsLimit += LOAD_MORE_STEP"
              >
                查看更多（+{{ Math.min(LOAD_MORE_STEP, (detail.agent_threads?.length || 0) - threadsLimit) }}）
              </button>
              <button
                v-if="threadsLimit > DEFAULT_SECTION_LIMIT"
                class="ghost"
                @click="threadsLimit = DEFAULT_SECTION_LIMIT"
              >
                收起
              </button>
            </div>
          </div>
          </div>
        </div>
        </template>
        </div>
      </template>

      <div v-else class="card muted" style="text-align: center; padding: 48px">
        请从左侧选择任务或新建任务。
      </div>
    </section>

    <!-- Modal 1: Task Configuration Dialog -->
    <div
      v-if="showTaskMetaModal && detail"
      class="form-modal-backdrop"
      @click.self="showTaskMetaModal = false"
    >
      <div class="form-modal task-meta-modal stack">
        <div class="row form-modal-head">
          <div class="modal-title-group">
            <strong class="modal-title-main">任务配置</strong>
            <span class="modal-title-sub" :title="detail.task.title">{{ detail.task.title }}</span>
          </div>
          <button class="ghost" @click="showTaskMetaModal = false">关闭</button>
        </div>
        <div class="form-modal-body stack task-meta-body">
          <!-- Section 1: Basic Info -->
          <section class="modal-section stack">
            <div class="modal-section-title">基础信息</div>
            <div class="grid-3 modal-grid">
              <label class="field">
                <span>优先级</span>
                <select v-model="taskMetaDraft.priority">
                  <option value="low">低优先级</option>
                  <option value="medium">中优先级</option>
                  <option value="high">高优先级</option>
                  <option value="urgent">紧急</option>
                </select>
              </label>
              <label class="field">
                <span>截止日期</span>
                <input v-model="taskMetaDraft.due_date" type="date" />
              </label>
              <label class="field">
                <span>标签</span>
                <input v-model="taskMetaDraft.tagsText" placeholder="逗号分隔" />
              </label>
            </div>

            <label class="field">
              <span>任务描述</span>
              <textarea
                v-model="taskMetaDraft.description"
                rows="3"
                placeholder="补充任务背景、目标或验收条件"
              ></textarea>
            </label>
          </section>

          <!-- Section 2: Next Action & Blocker -->
          <section class="modal-section stack">
            <div class="modal-section-title">推进与阻塞</div>
            <label class="field">
              <span>下一步行动</span>
              <input v-model="taskMetaDraft.next_action" placeholder="明确接下来的推进计划或待办动作" />
            </label>
            <div class="grid-2 modal-grid">
              <label class="field">
                <span>阻塞项</span>
                <input v-model="taskMetaDraft.blocker" placeholder="当前阻塞原因（无则留空）" />
              </label>
              <label class="field">
                <span>恢复条件</span>
                <input v-model="taskMetaDraft.resume_condition" placeholder="解除阻塞的前置条件" />
              </label>
            </div>
          </section>

          <!-- Section 3: Per-Task Auto-Triage & Auto-Dispatch Scope -->
          <section class="auto-scope-box stack">
            <div class="auto-scope-head">
              <div class="auto-scope-info stack">
                <strong class="auto-scope-title">外部工单自动归集与联动规则（专项范围）</strong>
                <span class="muted auto-scope-desc">
                  后台每 5 分钟扫描指派给本人的未关闭工单，命中后自动归入本任务。
                </span>
              </div>
              <label
                class="scope-toggle-pill"
                :class="{ active: taskMetaDraft.scopeEnabled }"
              >
                <input v-model="taskMetaDraft.scopeEnabled" type="checkbox" style="width: auto" />
                <span>启用自动归集</span>
              </label>
            </div>

            <div v-if="taskMetaDraft.scopeEnabled" class="auto-scope-fields stack">
              <div class="grid-2 modal-grid">
                <label class="field">
                  <span>工单项目前缀（逗号分隔）</span>
                  <input v-model="taskMetaDraft.scopePrefixesText" placeholder="例如：PROJ, APP" />
                </label>
                <label class="field">
                  <span>标题关键词（逗号分隔，任一命中）</span>
                  <input v-model="taskMetaDraft.scopeKeywordsText" placeholder="例如：硬件中心, 电源" />
                </label>
              </div>

              <label class="field">
                <span>命中新工单后的动作</span>
                <select v-model="taskMetaDraft.scopeActionMode">
                  <option value="link_only">仅自动归组到本任务</option>
                  <option value="confirm_bot">归组并推送机器人确认启动</option>
                  <option value="auto_enqueue">归组并直接自动入队执行</option>
                </select>
              </label>

              <div v-if="taskMetaDraft.scopeActionMode !== 'link_only'" class="stack" style="gap: 12px">
                <div class="grid-2 modal-grid">
                  <label class="field">
                    <span>默认工作流模板</span>
                    <select v-model="taskMetaDraft.scopeTemplateId">
                      <option v-for="tpl in scopeTemplates" :key="tpl.id" :value="tpl.id">
                        {{ tpl.name }} ({{ tpl.id }})
                      </option>
                      <option v-if="scopeTemplates.length === 0" value="bugfix">bugfix</option>
                    </select>
                  </label>
                  <label class="field">
                    <span>默认 AI 执行器（留空自动选择）</span>
                    <select v-model="taskMetaDraft.scopeRunnerId">
                      <option value="">自动选择首个已启用本地执行器</option>
                      <option v-for="r in scopeRunners" :key="r.id" :value="r.id">
                        {{ r.name }}
                      </option>
                    </select>
                  </label>
                </div>

                <div class="grid-2 modal-grid">
                  <label class="field">
                    <span>默认关联仓库与基线分支（每行：仓库名@基线分支）</span>
                    <textarea
                      v-model="taskMetaDraft.scopeReposText"
                      rows="2"
                      placeholder="例如：&#10;backend-service@main&#10;frontend-web@main"
                    ></textarea>
                  </label>
                  <label class="field">
                    <span>默认需求补充说明（自动带入自动执行）</span>
                    <textarea
                      v-model="taskMetaDraft.scopeExtraContext"
                      rows="2"
                      placeholder="例如：测试环境地址、部署与复现说明…"
                    ></textarea>
                  </label>
                </div>
              </div>
            </div>
          </section>
        </div>
        <div class="row form-modal-foot">
          <button class="ghost" @click="showTaskMetaModal = false">取消</button>
          <button class="primary" :disabled="savingTaskMeta" @click="saveTaskMetaModal">
            {{ savingTaskMeta ? '保存中…' : '保存配置' }}
          </button>
        </div>
      </div>
    </div>

    <!-- Modal 2: Record Progress & Attachments Dialog -->
    <div
      v-if="showProgressModal && detail"
      class="form-modal-backdrop"
      @click.self="closeProgressModal"
    >
      <div class="form-modal stack" @paste="onPasteProgress">
        <div class="row form-modal-head">
          <strong>{{ editingProgressId ? '编辑工作进展与证据附件' : '记录工作进展与证据附件' }}</strong>
          <button class="ghost" @click="closeProgressModal">关闭</button>
        </div>
        <div class="form-modal-body stack" style="gap: 12px">
          <div
            v-if="editingProgressId && (editingProgressSource === 'auto_sync' || editingProgressSource === 'auto_digest')"
            class="edit-auto-hint"
          >
            保存后该条进展将转为「手动」记录，后续自动同步或定时 AI 提炼不会覆盖你的修改。
          </div>
          <div class="grid-2">
            <label class="field">
              <span>进展标题</span>
              <input v-model="progressForm.title" placeholder="留空默认取正文首行" />
            </label>
            <label class="field">
              <span>发生日期</span>
              <input v-model="progressForm.occurred_on" type="date" />
            </label>
          </div>
          <label class="field">
            <span>进展正文</span>
            <textarea
              v-model="progressForm.body"
              rows="8"
              placeholder="记录进展正文，支持直接 Ctrl/Cmd+V 粘贴截图作为附件…"
            ></textarea>
          </label>
          <div v-if="editingProgressId && existingEditAttachments.length" class="stack" style="gap: 6px">
            <span class="muted" style="font-size: 12.5px">
              已有附件（{{ existingEditAttachments.length - removedAttachmentIds.length }}/{{ existingEditAttachments.length }}）
            </span>
            <div class="row" style="flex-wrap: wrap; gap: 6px">
              <span
                v-for="a in existingEditAttachments"
                :key="a.id"
                class="badge"
                :class="{ 'edit-att-removed': isAttachmentMarkedRemoved(a.id) }"
              >
                <span>{{ a.filename }}</span>
                <button
                  type="button"
                  class="ghost"
                  style="padding: 0 4px; font-size: 12px"
                  @click="toggleRemoveExistingAttachment(a.id)"
                >
                  {{ isAttachmentMarkedRemoved(a.id) ? '撤销' : '×' }}
                </button>
              </span>
            </div>
          </div>
          <div class="stack" style="gap: 8px">
            <div class="row" style="gap: 10px; flex-wrap: wrap">
              <label class="file-btn">
                {{ editingProgressId ? '追加新附件（图片/HTML/文件）' : '选择附件（图片/HTML/文件）' }}
                <input type="file" multiple hidden @change="onFileSelect" />
              </label>
              <span v-if="pendingFiles.length" class="muted" style="font-size: 12.5px">
                待上传 {{ pendingFiles.length }} 个文件
              </span>
            </div>
            <div v-if="pendingFiles.length" class="row" style="flex-wrap: wrap; gap: 6px">
              <span v-for="(f, idx) in pendingFiles" :key="`${f.name}-${idx}`" class="badge">
                {{ f.name }}
                <button
                  type="button"
                  class="ghost"
                  style="padding: 0 4px; font-size: 12px"
                  @click="removePendingFile(idx)"
                >
                  ×
                </button>
              </span>
            </div>
          </div>
        </div>
        <div class="row form-modal-foot">
          <button class="ghost" @click="closeProgressModal">取消</button>
          <button class="primary" :disabled="savingProgress" @click="submitProgress">
            {{ savingProgress ? '保存中…' : editingProgressId ? '保存修改' : '保存进展' }}
          </button>
        </div>
      </div>
    </div>

    <!-- Modal 3: Bind Repository & Branch Dialog -->
    <div
      v-if="showBindRepoModal && detail"
      class="form-modal-backdrop"
      @click.self="showBindRepoModal = false"
    >
      <div class="form-modal stack">
        <div class="row form-modal-head">
          <strong>绑定关联仓库与分支</strong>
          <button class="ghost" @click="showBindRepoModal = false">关闭</button>
        </div>
        <div class="form-modal-body stack" style="gap: 12px">
          <label v-if="workspaceRepos.length" class="field">
            <span>从「项目与分支」目录快速选择仓库（免手填路径）</span>
            <select v-model="selectedCatalogRepoId" @change="applyCatalogRepo">
              <option value="">选择已有仓库…</option>
              <option v-for="wr in workspaceRepos" :key="wr.id" :value="wr.id">
                {{ wr.name }} ({{ wr.branch || 'HEAD' }}) · {{ wr.workstation_name || wr.workstation_id }}
              </option>
            </select>
          </label>
          <label class="field">
            <span>仓库名称</span>
            <input v-model="repoForm.repo_name" placeholder="例如：group/repo 或项目名" />
          </label>
          <label class="field">
            <span>本机仓库路径（可选，仅本地扫描用）</span>
            <input v-model="repoForm.repo_path" placeholder="例如：/Users/you/workspace/repo" />
          </label>
          <label class="field">
            <span>分支名称</span>
            <input
              v-model="repoForm.branch_name"
              list="task-catalog-branches"
              placeholder="输入或选择分支名"
              @keyup.enter="bindRepo"
            />
            <datalist id="task-catalog-branches">
              <option v-for="b in catalogBranchOptions" :key="b" :value="b" />
            </datalist>
          </label>
        </div>
        <div class="row form-modal-foot">
          <button class="ghost" @click="showBindRepoModal = false">取消</button>
          <button class="primary" :disabled="savingBindRepo || !repoForm.branch_name.trim()" @click="bindRepo">
            {{ savingBindRepo ? '保存中…' : '保存绑定' }}
          </button>
        </div>
      </div>
    </div>

    <!-- Fullscreen Lightbox Modal for HTML / Markdown / Image / PDF Attachments -->
    <div
      v-if="lightboxAttachment"
      class="viz-modal-backdrop"
      @click.self="lightboxAttachment = null"
    >
      <div class="viz-modal stack">
        <div class="row viz-modal-head">
          <div class="row" style="gap: 8px; min-width: 0">
            <span class="badge">
              {{ lightboxTypeLabel(lightboxAttachment) }}
            </span>
            <strong class="viz-filename">{{ lightboxAttachment.filename }}</strong>
          </div>
          <div class="row" style="gap: 8px">
            <a
              v-if="!isMarkdownAttachment(lightboxAttachment)"
              :href="attachmentAccessURL(lightboxAttachment.download_url)"
              target="_blank"
              rel="noopener"
              class="viz-link-btn"
            >
              新标签打开 ↗
            </a>
            <a
              :href="attachmentAccessURL(lightboxAttachment.download_url, true)"
              :download="lightboxAttachment.filename"
              class="viz-link-btn"
            >
              下载
            </a>
            <button @click="lightboxAttachment = null">关闭</button>
          </div>
        </div>
        <div
          class="viz-modal-body"
          :class="{
            'viz-modal-body-md':
              isMarkdownAttachment(lightboxAttachment) || isTextAttachment(lightboxAttachment),
          }"
        >
          <iframe
            v-if="isHtmlAttachment(lightboxAttachment)"
            class="viz-modal-iframe"
            :src="attachmentAccessURL(lightboxAttachment.download_url)"
            :title="lightboxAttachment.filename"
            sandbox="allow-scripts allow-popups"
          />
          <MarkdownAttachmentPreview
            v-else-if="isMarkdownAttachment(lightboxAttachment)"
            :attachment="lightboxAttachment"
            mode="modal"
          />
          <TextAttachmentPreview
            v-else-if="isTextAttachment(lightboxAttachment)"
            :attachment="lightboxAttachment"
          />
          <iframe
            v-else-if="isPdfAttachment(lightboxAttachment)"
            class="viz-modal-iframe"
            :src="attachmentAccessURL(lightboxAttachment.download_url)"
            :title="lightboxAttachment.filename"
          />
          <img
            v-else-if="isImageAttachment(lightboxAttachment)"
            class="viz-modal-img"
            :src="attachmentAccessURL(lightboxAttachment.download_url)"
            :alt="lightboxAttachment.filename"
          />
        </div>
      </div>
    </div>

    <!-- Link Wiki Requirement Doc Modal -->
    <div v-if="showLinkWikiModal" class="lg-modal-backdrop" @click.self="showLinkWikiModal = false">
      <div class="lg-modal-card" style="max-width: 680px; width: 92vw">
        <div class="lg-modal-head">
          <h3>关联 Wiki 需求文档（自动注入自动执行上下文）</h3>
          <button class="ghost" @click="showLinkWikiModal = false">关闭</button>
        </div>
        <div class="lg-modal-body stack" style="gap: 10px">
          <div class="row" style="gap: 8px; flex-wrap: wrap">
            <select v-if="wikiConns.length > 1" v-model="linkWikiConnId" style="width: 160px">
              <option v-for="wc in wikiConns" :key="wc.id" :value="wc.id">{{ wc.name }}</option>
            </select>
            <input
              v-model="linkWikiInput"
              placeholder="直接粘贴 Confluence URL / Page ID，或输入关键词搜索…"
              style="flex: 1; min-width: 220px"
              @keyup.enter="searchWikiForTask"
            />
            <input
              v-model="linkWikiSpace"
              placeholder="空间 Key（可选）"
              style="width: 120px"
              @keyup.enter="searchWikiForTask"
            />
            <button
              class="primary"
              :disabled="linkWikiSearching || linkWikiBusy || !linkWikiInput.trim()"
              @click="searchWikiForTask"
            >
              {{
                linkWikiBusy
                  ? '关联中…'
                  : linkWikiSearching
                    ? '搜索中…'
                    : /^https?:\/\//i.test(linkWikiInput.trim()) || /^\d+$/.test(linkWikiInput.trim())
                      ? '直接关联'
                      : '在线搜索'
              }}
            </button>
          </div>
          <div class="muted" style="font-size: 12px">
            关联后可在任务页直接预览正文、同步感知 PM 文档版本变更（如 v3 → v4）；为该任务提交自动执行时会自动拉取最新正文作为需求背景。
          </div>
          <div v-if="linkWikiSearchHits.length" class="stack" style="max-height: 300px; overflow-y: auto; gap: 6px">
            <div
              v-for="hit in linkWikiSearchHits"
              :key="hit.page_id"
              class="row commit-row"
              style="justify-content: space-between; gap: 8px"
            >
              <div class="stack" style="gap: 2px; min-width: 0; flex: 1">
                <div class="row" style="gap: 6px">
                  <span class="badge">{{ hit.space_key }}</span>
                  <strong>{{ hit.title }}</strong>
                  <span v-if="hit.version" class="badge">v{{ hit.version }}</span>
                </div>
                <span v-if="hit.excerpt" class="muted" style="font-size: 12px">{{ hit.excerpt }}</span>
              </div>
              <button
                class="primary"
                :disabled="linkWikiBusy"
                @click="bindWikiToCurrentTask(hit.page_id)"
              >
                关联
              </button>
            </div>
          </div>
        </div>
      </div>
    </div>

    <!-- In-page Wiki Requirement Preview Modal -->
    <div v-if="wikiPreviewModalOpen" class="lg-modal-backdrop" @click.self="wikiPreviewModalOpen = false">
      <div class="lg-modal-card" style="max-width: 920px; width: 92vw; max-height: 88vh; display: flex; flex-direction: column">
        <div class="lg-modal-head">
          <div class="row" style="gap: 8px; flex-wrap: wrap">
            <h3 style="margin: 0">{{ wikiPreviewPage?.title || 'Wiki 需求文档预览' }}</h3>
            <span v-if="wikiPreviewPage" class="badge">{{ wikiPreviewPage.space_key }}</span>
            <span v-if="wikiPreviewPage" class="badge">v{{ wikiPreviewPage.version }}</span>
            <a
              v-if="wikiPreviewPage?.web_url"
              :href="wikiPreviewPage.web_url"
              target="_blank"
              rel="noopener"
              style="font-size: 12px"
            >
              在 Confluence 打开 ↗
            </a>
          </div>
          <button class="ghost" @click="wikiPreviewModalOpen = false">关闭</button>
        </div>
        <div class="lg-modal-body stack" style="overflow-y: auto; flex: 1; gap: 10px">
          <div v-if="wikiPreviewError" style="color: var(--accent-rose); font-size: 13px">
            {{ wikiPreviewError }}
          </div>
          <div v-else-if="wikiPreviewLoading" class="muted" style="padding: 24px 0; text-align: center">
            正在加载最新 Wiki 需求文档…
          </div>
          <template v-else-if="wikiPreviewPage">
            <div class="muted" style="font-size: 12px">
              Page ID: <code>{{ wikiPreviewPage.page_id }}</code>
              <span v-if="wikiPreviewPage.updated_by"> · 最近编辑：{{ wikiPreviewPage.updated_by }}</span>
              <span v-if="wikiPreviewPage.updated_at"> · 更新时间：{{ wikiPreviewPage.updated_at }}</span>
            </div>
            <div
              v-if="wikiPreviewPage.has_complex_macros"
              style="font-size: 12px; padding: 6px 10px; border-radius: 6px; border: 1px solid var(--accent-amber, #d29922); color: var(--accent-amber, #d29922)"
            >
              该页面包含复杂 Confluence 宏（{{ (wikiPreviewPage.complex_macros || []).join(', ') }}），部分图表/宏请点击右上角「在 Confluence 打开」查看原视图。
            </div>
            <div class="progress-md" v-html="renderSafeMarkdown(wikiPreviewPage.markdown || '')" />
          </template>
        </div>
      </div>
    </div>

    <!-- Run Artifact File / Directory Preview Modal (from Progress Markdown links) -->
    <div v-if="runFileModal.open" class="lg-modal-backdrop" @click.self="runFileModal.open = false">
      <div class="lg-modal-card" style="max-width: 920px; width: 92vw; max-height: 88vh; display: flex; flex-direction: column">
        <div class="lg-modal-head">
          <div class="row" style="gap: 8px; flex-wrap: wrap">
            <h3 style="margin: 0">{{ runFileModal.title }}</h3>
            <code class="muted" style="font-size: 12px">{{ runFileModal.runId }} / {{ runFileModal.relPath }}</code>
          </div>
          <div class="row" style="gap: 6px">
            <button
              v-if="runFileModal.history.length > 0"
              class="ghost"
              style="font-size: 12px"
              @click="goBackProgressRunFilePreview"
            >
              ← 返回上级
            </button>
            <a
              v-if="!runFileModal.isDir && runFileModal.downloadURL"
              :href="runFileModal.downloadURL"
              class="btn ghost"
              style="font-size: 12px; text-decoration: none"
            >
              下载文件
            </a>
            <button class="ghost" @click="runFileModal.open = false">关闭</button>
          </div>
        </div>
        <div class="lg-modal-body stack" style="overflow-y: auto; flex: 1; gap: 10px">
          <div v-if="runFileModal.error" style="color: var(--accent-rose); font-size: 13px">
            {{ runFileModal.error }}
          </div>
          <div v-else-if="runFileModal.loading" class="muted" style="padding: 24px 0; text-align: center">
            正在读取运行产物…
          </div>
          <template v-else-if="runFileModal.isDir">
            <div class="muted" style="font-size: 12px">点击下方文件直接预览或下载：</div>
            <div v-if="!runFileModal.entries.length" class="muted">目录为空。</div>
            <div
              v-for="item in runFileModal.entries"
              :key="item.rel_path"
              class="row commit-row"
              style="justify-content: space-between; cursor: pointer"
              @click="openProgressRunFilePreview(runFileModal.runId, item.rel_path, item.name, { pushHistory: true })"
            >
              <div class="row" style="gap: 8px">
                <span class="badge">{{ item.kind === 'dir' ? '目录' : '文件' }}</span>
                <code>{{ item.name }}</code>
              </div>
              <span class="muted" style="font-size: 12px">{{ item.kind === 'dir' ? '进入 →' : `${item.size} bytes` }}</span>
            </div>
          </template>
          <div
            v-else-if="/\.md$/i.test(runFileModal.relPath)"
            class="progress-md"
            v-html="renderSafeMarkdown(runFileModal.content)"
          />
          <pre
            v-else
            style="margin: 0; white-space: pre-wrap; word-break: break-word; font-size: 12.5px; line-height: 1.55"
          >{{ runFileModal.content }}</pre>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.tasks-layout {
  display: grid;
  grid-template-columns: 350px minmax(0, 1fr);
  gap: 18px;
  height: calc(100vh - 98px);
  align-items: stretch;
}
.detail-col {
  min-width: 0;
  height: 100%;
  min-height: 0;
  display: flex;
  flex-direction: column;
  gap: 14px;
}
.list-col {
  height: 100%;
  min-height: 0;
  display: flex;
  flex-direction: column;
  border: 1px solid var(--hairline);
}
.detail-body {
  flex: 1;
  min-height: 0;
  overflow-x: hidden;
  overflow-y: auto;
  display: flex;
  flex-direction: column;
  gap: 14px;
  padding-right: 2px;
}
.detail-body > .card {
  border: 1px solid var(--hairline);
}
.detail-body.is-locked {
  overflow: hidden;
  padding-right: 0;
}
.overview-desc-card {
  flex-shrink: 0;
  border: 1px solid var(--hairline);
}
.task-list {
  flex: 1;
  min-height: 0;
  overflow-x: hidden;
  overflow-y: auto;
  padding-right: 4px;
}
.new-task-box,
.progress-editor,
.candidates-box {
  background: var(--bg-surface);
  border: none;
  border-radius: 10px;
  padding: 14px 16px;
}
.task-item {
  border: none;
  border-bottom: 1px solid var(--hairline);
  border-radius: 8px;
  padding: 12px 12px;
  cursor: pointer;
  display: flex;
  flex-direction: column;
  gap: 6px;
  transition: background 0.14s ease;
}
.task-item:hover {
  background: var(--bg-subtle);
}
.task-item.selected {
  background: var(--bg-active);
}
.task-title {
  font-weight: 500;
  font-size: 14px;
  color: var(--text-primary);
}
.title-input {
  font-size: 22px;
  font-weight: 600;
  background: transparent;
  border-color: transparent;
  padding: 2px 6px;
  margin-left: -6px;
}
.title-input:hover,
.title-input:focus {
  background: var(--bg-input);
  border-color: var(--hairline-strong);
}
.grid-2 {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 14px;
}
.grid-3 {
  display: grid;
  grid-template-columns: 180px 1fr 1fr;
  gap: 12px;
}
.field {
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.field span {
  font-size: 13px;
  color: var(--text-secondary);
}
.progress-item {
  border-top: 1px solid var(--hairline);
  padding-top: 14px;
}
.progress-item.collapsed {
  padding-top: 10px;
}
.progress-item-head {
  justify-content: space-between;
  align-items: center;
  gap: 10px;
  cursor: pointer;
  user-select: none;
  border-radius: 8px;
  padding: 4px 6px;
  margin: -4px 0;
  transition: background 0.14s ease;
}
.progress-item-head:hover {
  background: var(--bg-subtle);
}
.progress-head-main {
  gap: 8px;
  flex-wrap: wrap;
  align-items: center;
  min-width: 0;
  flex: 1;
}
.progress-chevron {
  width: 14px;
  text-align: center;
  font-size: 12px;
  color: var(--text-muted);
  flex-shrink: 0;
}
.progress-title {
  font-size: 15px;
  font-weight: 600;
  color: var(--text-primary);
  line-height: 1.45;
  letter-spacing: -0.01em;
}
.progress-body {
  margin: 4px 0 0 22px;
  padding: 14px 18px;
  border-radius: 10px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
  color: var(--text-secondary);
  line-height: 1.7;
  font-size: 13px;
  min-width: 0;
  max-width: 100%;
  overflow-wrap: anywhere;
}
.progress-attachments {
  margin-left: 22px;
}
.progress-md :deep(h1),
.progress-md :deep(h2) {
  margin: 16px 0 8px;
  padding-bottom: 5px;
  border-bottom: 1px solid var(--hairline);
  font-size: 14px;
  font-weight: 600;
  color: var(--text-primary);
  line-height: 1.4;
}
.progress-md :deep(h3) {
  margin: 14px 0 6px;
  padding-left: 8px;
  border-left: 2.5px solid var(--accent-primary);
  font-size: 13.5px;
  font-weight: 600;
  color: var(--text-primary);
  line-height: 1.35;
}
.progress-md :deep(h4) {
  margin: 12px 0 4px;
  font-size: 13px;
  font-weight: 600;
  color: var(--text-primary);
  line-height: 1.4;
}
.progress-md :deep(> :first-child) {
  margin-top: 0;
}
.progress-md :deep(> :last-child) {
  margin-bottom: 0;
}
.progress-md :deep(p) {
  margin: 8px 0;
}
.progress-md :deep(p + p) {
  margin-top: 10px;
}
.progress-md :deep(strong) {
  font-weight: 600;
  color: var(--text-primary);
}
.progress-md :deep(ul),
.progress-md :deep(ol) {
  margin: 6px 0 10px;
  padding-left: 20px;
}
.progress-md :deep(li) {
  margin: 5px 0;
}
.progress-md :deep(li > ul),
.progress-md :deep(li > ol) {
  margin: 4px 0 4px;
  padding-left: 18px;
  font-size: 12.5px;
  color: var(--text-muted);
}
.progress-md :deep(li > ul li),
.progress-md :deep(li > ol li) {
  margin: 3px 0;
}
.progress-md :deep(code) {
  font-family: var(--font-mono);
  font-weight: 400;
  font-size: 12px;
  padding: 1px 5px;
  border-radius: 4px;
  background: var(--code-inline-bg, var(--bg-subtle));
  color: var(--text-code, var(--text-primary));
  overflow-wrap: anywhere;
}
.progress-md :deep(pre) {
  margin: 8px 0;
  padding: 10px 12px;
  border-radius: 8px;
  background: var(--bg-code);
  border: 1px solid var(--hairline);
  max-width: 100%;
  overflow-x: auto;
}
.progress-md :deep(pre code) {
  background: transparent;
  padding: 0;
  font-size: 12px;
  line-height: 1.55;
  overflow-wrap: normal;
}
.progress-md :deep(table) {
  display: block;
  max-width: 100%;
  overflow-x: auto;
  border-collapse: collapse;
  margin: 8px 0;
  font-size: 12.5px;
}
.progress-md :deep(th),
.progress-md :deep(td) {
  border: 1px solid var(--hairline);
  padding: 5px 10px;
  text-align: left;
}
.progress-md :deep(th) {
  background: var(--prose-table-head-bg);
  color: var(--text-primary);
  font-weight: 600;
}
.progress-md :deep(a) {
  color: var(--accent-link);
  text-decoration: none;
  word-break: break-all;
}
.progress-md :deep(a:hover) {
  text-decoration: underline;
}
.progress-md :deep(blockquote) {
  margin: 10px 0 0;
  padding: 6px 12px;
  border-left: 3px solid var(--hairline-strong);
  background: var(--bg-panel);
  border-radius: 0 6px 6px 0;
  color: var(--text-muted);
  font-size: 12px;
}
.prog-src-ai {
  color: var(--accent-primary);
  border-color: rgba(96, 165, 250, 0.35);
}
.prog-src-draft {
  color: var(--accent-amber, #f59e0b);
}
.prog-src-mcp {
  color: var(--accent-emerald, #10b981);
}
.prog-src-runner {
  color: var(--accent-purple, #8b5cf6);
}
.file-btn {
  display: inline-flex;
  align-items: center;
  background: var(--bg-elevated);
  border-radius: 8px;
  padding: 7px 12px;
  cursor: pointer;
  font-size: 13px;
  color: var(--text-secondary);
}
.file-btn:hover {
  background: var(--bg-hover);
  color: var(--text-primary);
}
.att-chip {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 4px 10px;
  background: var(--bg-subtle);
  border-radius: 6px;
  color: var(--accent-link);
  text-decoration: none;
  font-size: 13px;
  cursor: pointer;
}
.att-thumb {
  width: 32px;
  height: 32px;
  object-fit: cover;
  border-radius: 4px;
}
.task-meta-summary {
  padding-top: 2px;
}
.task-desc-row {
  display: flex;
  align-items: flex-start;
  gap: 10px;
}
.task-desc-preview {
  margin: 0;
  font-size: 13px;
  line-height: 1.6;
  color: var(--text-secondary);
  white-space: pre-wrap;
  overflow-wrap: anywhere;
}
.task-desc-preview.is-clamped {
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
  overflow: hidden;
}
.overview-split-grid {
  flex: 1;
  min-height: 0;
  display: grid;
  grid-template-columns: minmax(0, 1.15fr) minmax(380px, 0.95fr);
  gap: 14px;
  align-items: stretch;
}
.overview-split-grid.code-split-grid {
  grid-template-columns: minmax(0, 1fr) minmax(0, 1fr);
}
.overview-split-grid.single-col {
  grid-template-columns: 1fr;
}
.overview-split-grid > * {
  min-width: 0;
}
.overview-pane-card {
  flex: 1;
  height: 100%;
  min-height: 0;
  display: flex;
  flex-direction: column;
  overflow: hidden;
  border: 1px solid var(--hairline);
}
.overview-pane-scroll {
  flex: 1;
  min-height: 0;
  overflow-x: hidden;
  overflow-y: auto;
  padding-right: 4px;
}
@media (max-width: 1360px) {
  .detail-body.is-locked {
    overflow-y: auto;
    padding-right: 2px;
  }
  .overview-split-grid,
  .overview-split-grid.code-split-grid {
    flex: none;
    grid-template-columns: 1fr;
    align-items: start;
  }
  .overview-pane-card {
    flex: none;
    height: auto;
    overflow: visible;
  }
  .overview-pane-scroll {
    overflow: visible;
    padding-right: 0;
  }
}
.form-modal-backdrop {
  position: fixed;
  inset: 0;
  z-index: 190;
  background: rgba(0, 0, 0, 0.58);
  backdrop-filter: blur(4px);
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 20px;
}
.form-modal {
  width: 100%;
  max-width: 720px;
  max-height: 88vh;
  background: var(--bg-panel);
  border: 1px solid var(--hairline-strong);
  border-radius: 12px;
  overflow: hidden;
  gap: 0;
  box-shadow: 0 24px 64px rgba(0, 0, 0, 0.42);
}
.task-meta-modal {
  max-width: 780px;
}
.form-modal-head {
  justify-content: space-between;
  align-items: center;
  gap: 12px;
  padding: 14px 22px;
  background: var(--bg-elevated);
  border-bottom: 1px solid var(--hairline);
}
.modal-title-group {
  display: flex;
  align-items: baseline;
  gap: 10px;
  min-width: 0;
}
.modal-title-main {
  font-size: 15px;
  white-space: nowrap;
  flex-shrink: 0;
}
.modal-title-sub {
  font-size: 13px;
  color: var(--text-muted);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.form-modal-body {
  padding: 20px 22px;
  overflow-y: auto;
}
.task-meta-body {
  gap: 18px;
}
.modal-section {
  gap: 12px;
}
.modal-section + .modal-section {
  padding-top: 16px;
  border-top: 1px solid var(--hairline);
}
.modal-section-title {
  font-size: 12px;
  font-weight: 600;
  color: var(--text-muted);
  letter-spacing: 0.02em;
}
.modal-grid {
  gap: 12px 14px;
}
.form-modal-foot {
  justify-content: flex-end;
  gap: 8px;
  padding: 12px 22px;
  background: var(--bg-elevated);
  border-top: 1px solid var(--hairline);
}
.edit-auto-hint {
  font-size: 12.5px;
  line-height: 1.5;
  color: var(--text-secondary);
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
  border-radius: 8px;
  padding: 8px 12px;
}
.edit-att-removed {
  opacity: 0.55;
  text-decoration: line-through;
}
.html-viz-card {
  gap: 0;
  border-radius: 10px;
  border: 1px solid var(--hairline);
  background: var(--bg-surface);
  overflow: hidden;
}
.html-viz-bar {
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 8px;
  padding: 8px 12px;
  background: var(--bg-elevated);
  border-bottom: 1px solid var(--hairline);
}
.viz-filename {
  font-size: 13px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.viz-link-btn {
  display: inline-flex;
  align-items: center;
  padding: 3px 8px;
  border-radius: 6px;
  font-size: 12px;
  color: var(--accent-link);
  text-decoration: none;
}
.viz-link-btn:hover {
  background: var(--bg-subtle);
}
.html-viz-frame {
  width: 100%;
  height: 460px;
  min-height: 240px;
  resize: vertical;
  border: none;
  display: block;
  background: #ffffff;
}
.viz-modal-backdrop {
  position: fixed;
  inset: 0;
  z-index: 200;
  background: rgba(0, 0, 0, 0.68);
  backdrop-filter: blur(4px);
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 24px;
}
.viz-modal {
  width: 92vw;
  height: 88vh;
  max-width: 1480px;
  background: var(--bg-panel);
  border: 1px solid var(--hairline-strong);
  border-radius: 12px;
  overflow: hidden;
  gap: 0;
  box-shadow: 0 24px 64px rgba(0, 0, 0, 0.45);
}
.viz-modal-head {
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 10px;
  padding: 12px 16px;
  background: var(--bg-elevated);
  border-bottom: 1px solid var(--hairline);
}
.viz-modal-body {
  flex: 1;
  min-height: 0;
  display: flex;
  align-items: center;
  justify-content: center;
  background: var(--bg-canvas);
  overflow: auto;
}
.viz-modal-body-md {
  align-items: stretch;
  justify-content: flex-start;
  overflow: hidden;
}
.viz-modal-iframe {
  width: 100%;
  height: 100%;
  border: none;
  background: #ffffff;
}
.viz-modal-img {
  max-width: 100%;
  max-height: 100%;
  object-fit: contain;
}
.cand-row,
.commit-row {
  padding: 8px 0;
  border-top: 1px solid var(--hairline);
}
.load-more-bar {
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 8px;
  padding-top: 10px;
  border-top: 1px solid var(--hairline);
}
.prepare-code {
  margin: 0;
  padding: 10px 12px;
  border-radius: 8px;
  background: var(--bg-code);
  color: var(--text-code);
  border: 1px solid var(--hairline);
  font-size: 12.5px;
  white-space: pre-wrap;
  word-break: break-all;
}
.auto-scope-box {
  gap: 14px;
  padding: 14px 16px;
  border-radius: 10px;
  border: 1px solid var(--hairline);
  background: var(--bg-surface);
}
.auto-scope-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
}
.auto-scope-info {
  gap: 4px;
  min-width: 0;
  flex: 1;
}
.auto-scope-title {
  font-size: 13px;
  line-height: 1.4;
}
.auto-scope-desc {
  font-size: 12px;
  line-height: 1.5;
}
.scope-toggle-pill {
  display: inline-flex;
  align-items: center;
  gap: 7px;
  flex-shrink: 0;
  white-space: nowrap;
  padding: 6px 12px;
  border-radius: 999px;
  border: 1px solid var(--hairline-strong);
  background: var(--bg-panel);
  color: var(--text-secondary);
  font-size: 12.5px;
  font-weight: 500;
  cursor: pointer;
  user-select: none;
  transition: border-color 0.15s ease, background 0.15s ease, color 0.15s ease;
}
.scope-toggle-pill:hover {
  border-color: var(--accent-primary);
  color: var(--text-primary);
}
.scope-toggle-pill.active {
  border-color: var(--accent-primary);
  background: var(--bg-active);
  color: var(--accent-primary);
}
.auto-scope-fields {
  gap: 12px;
  padding-top: 14px;
  border-top: 1px solid var(--hairline);
}
.task-progress-row {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-top: 2px;
}
.task-progress-track {
  flex: 1;
  height: 5px;
  border-radius: 999px;
  background: var(--hairline-strong);
  overflow: hidden;
}
.task-progress-fill {
  height: 100%;
  border-radius: 999px;
  background: var(--accent-primary);
  transition: width 0.2s ease;
}
.task-progress-text {
  font-size: 11px;
  color: var(--text-secondary);
  font-variant-numeric: tabular-nums;
}
.task-live-line {
  font-size: 12px;
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
  overflow: hidden;
}
.live-snapshot-card {
  border-color: var(--hairline-strong);
}
.live-summary-text {
  margin: 0;
  font-size: 13px;
  line-height: 1.55;
  color: var(--text-primary);
}
.live-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 10px;
}
.live-quad {
  padding: 10px 12px;
  border-radius: 8px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
}
.live-quad-title {
  font-size: 12px;
  font-weight: 600;
  margin-bottom: 6px;
}
.live-done {
  color: #3fb950;
}
.live-pending {
  color: #d29922;
}
.live-blocked {
  color: var(--accent-rose);
}
.live-next {
  color: var(--accent-primary);
}
.live-list {
  margin: 0;
  padding-left: 16px;
  font-size: 12.5px;
  line-height: 1.5;
  color: var(--text-secondary);
}
.live-list li {
  margin-bottom: 3px;
}
.subtask-add-box {
  padding: 10px 12px;
  border-radius: 8px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
  gap: 8px;
}
.subtask-row {
  display: flex;
  align-items: flex-start;
  gap: 10px;
  padding: 9px 11px;
  border-radius: 8px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
}
.subtask-row.is-done {
  opacity: 0.72;
}
.subtask-row.is-done .subtask-title {
  text-decoration: line-through;
}
.subtask-row.is-blocked {
  border-color: rgba(248, 81, 73, 0.45);
}
.subtask-check {
  width: auto;
  margin-top: 3px;
  cursor: pointer;
}
.subtask-main {
  flex: 1;
  min-width: 0;
}
.subtask-cat {
  font-size: 11px;
  padding: 1px 6px;
}
.subtask-title {
  font-size: 13px;
  font-weight: 500;
  word-break: break-word;
}
.subtask-detail {
  font-size: 12px;
  margin-top: 3px;
  word-break: break-word;
}
.subtask-link {
  font-size: 11.5px;
  color: var(--accent-primary);
  text-decoration: none;
}
.subtask-actions {
  flex-shrink: 0;
  align-items: center;
  opacity: 0.32;
  transition: opacity 0.14s ease;
}
.subtask-row:hover .subtask-actions,
.subtask-row:focus-within .subtask-actions {
  opacity: 1;
}
@media (hover: none) {
  .subtask-actions {
    opacity: 1;
  }
}
.task-progress-track.segmented {
  display: flex;
  overflow: hidden;
  gap: 1px;
}
.task-progress-track.segmented .seg-done {
  background: var(--accent-emerald);
  height: 100%;
  transition: width 0.2s ease;
}
.task-progress-track.segmented .seg-in-progress {
  background: var(--accent-primary);
  height: 100%;
  transition: width 0.2s ease;
}
.task-progress-track.segmented .seg-blocked {
  background: var(--accent-rose);
  height: 100%;
  transition: width 0.2s ease;
}
.task-progress-track.segmented .seg-todo {
  background: var(--hairline-strong);
  height: 100%;
  transition: width 0.2s ease;
}
.header-dropdown-menu {
  position: absolute;
  right: 0;
  top: calc(100% + 6px);
  z-index: 40;
  min-width: 140px;
  padding: 5px;
  gap: 2px;
  box-shadow: 0 12px 32px rgba(0, 0, 0, 0.22);
}
.header-menu-item {
  width: 100%;
  display: flex;
  align-items: center;
  gap: 8px;
  justify-content: flex-start;
  text-align: left;
  padding: 6px 10px;
  font-size: 12.5px;
}
.header-menu-item.active {
  background: var(--bg-active);
  color: var(--accent-primary);
  font-weight: 600;
}
.status-pill-trigger {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 3px 10px;
  font-size: 12px;
  font-weight: 600;
  border-radius: 999px;
  background: var(--bg-subtle);
  color: var(--text-primary);
  border: 1px solid var(--hairline);
}
.status-pill-trigger:hover {
  background: var(--bg-subtle-hover);
  border-color: var(--hairline-strong);
}
.copyable-code,
.copyable-inline {
  cursor: pointer;
  transition: color 0.14s ease, background 0.14s ease;
}
.copyable-code:hover {
  color: var(--accent-primary);
  background: var(--bg-active);
}
.copyable-inline:hover {
  color: var(--accent-primary);
  text-decoration: underline;
}
.subtask-status-select {
  width: auto;
  padding: 2px 6px;
  font-size: 11.5px;
}
.task-sticky-header {
  position: relative;
  z-index: 20;
  flex-shrink: 0;
  gap: 10px;
  padding: 14px 18px 0;
  background: var(--bg-panel);
  border: 1px solid var(--hairline);
}
.task-header-meta-row {
  justify-content: space-between;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px 12px;
}
.detail-tabs {
  display: flex;
  align-items: center;
  gap: 4px;
  margin-top: 2px;
  border-top: 1px solid var(--hairline);
  padding-top: 4px;
  overflow-x: auto;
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
  white-space: nowrap;
  transition: color 0.14s ease, border-color 0.14s ease, background 0.14s ease;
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
.detail-tab-badge-accent {
  background: color-mix(in srgb, var(--accent-primary) 14%, transparent);
  color: var(--accent-primary);
}
@media (max-width: 960px) {
  .tasks-layout,
  .grid-2,
  .grid-3,
  .live-grid {
    grid-template-columns: 1fr;
  }
  .tasks-layout {
    height: auto;
  }
  .list-col,
  .detail-col,
  .detail-body {
    height: auto;
    overflow: visible;
  }
}
</style>
