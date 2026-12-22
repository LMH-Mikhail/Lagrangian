<script setup lang="ts">
/**
 * 项目代码仓库目录、分支安全管理、在线代码浏览与 MR/PR 聚合视图（ReposView）。
 *
 * 核心设计：
 * - 多来源同仓归并：基于规范化后的远端 URL（兼容 SSH 与 HTTP(S)）或仓库名将同一项目在「工作节点 / 服务节点 / 远端托管」
 *   的多个实例聚合成单张卡片，按本地优先顺序（`workstation -> server_local -> remote_host`）选定主视图实例；
 * - Safe Git 预览执行闭环：切分支、建分支与 fetch 均走“服务端生成待执行命令预览（`previewBranchAction`）-> 用户确认 ->
 *   本地立即执行或派发远端节点队列并轮询状态（1.5s，上限 40 次）”，组件卸载前主动停止轮询；
 * - 支持 `initialRepo` / `initialConnectionId` 跨视图定位，以及按目录懒加载缓存的代码树与单文件只读浏览。
 */
import DOMPurify from 'dompurify'
import { marked } from 'marked'
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { api, repoFileAccessURL } from '../api/client'
import FloatingToast from '../components/FloatingToast.vue'
import type {
  BoundTaskRef,
  BranchActionJob,
  CodeHostMR,
  CodeHostProject,
  IntegrationConnection,
  RepoSource,
  Task,
  WorkspaceRepo,
  WorkstationSummary,
} from '../types/models'

const props = defineProps<{
  initialRepo?: string
  initialConnectionId?: string
}>()

const emit = defineEmits<{
  (e: 'changed'): void
  (e: 'open-task', taskId: string): void
  (e: 'open-settings'): void
}>()

type ReposSubTab = 'catalog' | 'mrs'
const subTab = ref<ReposSubTab>('catalog')

const repos = ref<WorkspaceRepo[]>([])
const sources = ref<RepoSource[]>([])
const workstations = ref<WorkstationSummary[]>([])
const codeHostConns = ref<IntegrationConnection[]>([])
const tasks = ref<Task[]>([])
const jobs = ref<BranchActionJob[]>([])

const loading = ref(false)
const syncingAll = ref(false)
const errMsg = ref('')
const noticeMsg = ref('')

// Catalog filters
const filterSourceMode = ref<'' | 'workstation' | 'server_local' | 'remote_host'>('')
const filterSourceKey = ref('')
const filterState = ref<'all' | 'dirty' | 'clean' | 'bound'>('all')
const searchQuery = ref('')

// Selected repository
const selectedId = ref('')
const selectedRepo = computed(
  () => repos.value.find((r) => r.id === selectedId.value) || null,
)

const isSelectedRemote = computed(() => {
  const r = selectedRepo.value
  if (!r) return false
  return r.source_mode === 'remote_host' || r.workstation_id.startsWith('remote:')
})

// Bind selected repo -> task
const bindForm = reactive({
  task_id: '',
  branch_name: '',
})
const binding = ref(false)

// Project-level manual main branch editor
const mainBranchDraft = ref('')
const mainBranchCustomMode = ref(false)
const savingMainBranch = ref(false)

// Branch action forms
const switchTarget = ref('')
const createForm = reactive({
  base_ref: '',
  new_branch: '',
  push_remote: false,
})
const previewJob = ref<BranchActionJob | null>(null)
const activeJob = ref<BranchActionJob | null>(null)
const actionBusy = ref(false)

// MR / PR sub-tab state
const selectedCodeHostId = ref('')
const mrFilter = reactive({
  project: '',
  scope: 'all',
  state: 'opened',
  q: '',
})
const mrLoading = ref(false)
const suggestedProjects = ref<CodeHostProject[]>([])
const mergeRequests = ref<CodeHostMR[]>([])
const mrLinkTaskMap = reactive<Record<string, string>>({})

let pollTimer: ReturnType<typeof setInterval> | null = null

function resolveSourceMode(r: WorkspaceRepo): 'workstation' | 'server_local' | 'remote_host' {
  if (r.source_mode === 'remote_host' || r.workstation_id.startsWith('remote:')) return 'remote_host'
  if (r.source_mode === 'server_local' || r.workstation_id.startsWith('local:')) return 'server_local'
  return 'workstation'
}

function sourceModeLabel(mode: string): string {
  if (mode === 'remote_host') return '远端仓库'
  if (mode === 'server_local') return '服务节点'
  return '工作节点'
}

interface SourceFilterOption {
  key: string
  mode: 'workstation' | 'server_local' | 'remote_host'
  label: string
  sourceId?: string
  workstationId?: string
}

const sourceFilterOptions = computed<SourceFilterOption[]>(() => {
  const opts: SourceFilterOption[] = []
  const coveredWsByMode = new Set<string>()

  for (const s of sources.value) {
    const mode = s.mode
    if (filterSourceMode.value && mode !== filterSourceMode.value) continue
    let label = s.name
    if (mode === 'remote_host' && s.connection_name && !label.includes(s.connection_name)) {
      label = `${s.name} · ${s.connection_name}`
    }
    opts.push({
      key: `src:${s.id}`,
      mode,
      label,
      sourceId: s.id,
      workstationId: s.workstation_id || undefined,
    })
    if (s.workstation_id) {
      coveredWsByMode.add(`${mode}:${s.workstation_id}`)
    }
  }

  const seenFallback = new Set<string>()
  for (const r of repos.value) {
    if (r.source_id) continue
    const mode = resolveSourceMode(r)
    if (filterSourceMode.value && mode !== filterSourceMode.value) continue
    const dedupeKey = `${mode}:${r.workstation_id}`
    if (coveredWsByMode.has(dedupeKey) || seenFallback.has(dedupeKey)) continue
    seenFallback.add(dedupeKey)
    opts.push({
      key: `ws:${r.workstation_id}`,
      mode,
      label: r.workstation_name || r.workstation_id,
      workstationId: r.workstation_id,
    })
  }

  return opts
})

const sourceFilterPlaceholder = computed(() => {
  const n = sourceFilterOptions.value.length
  if (filterSourceMode.value === 'remote_host') return `全部远端托管源 (${n})`
  if (filterSourceMode.value === 'workstation') return `全部工作节点 (${n})`
  if (filterSourceMode.value === 'server_local') return `全部服务节点来源 (${n})`
  return `全部来源实例 (${n})`
})

watch(sourceFilterOptions, (opts) => {
  if (filterSourceKey.value && !opts.some((o) => o.key === filterSourceKey.value)) {
    filterSourceKey.value = ''
  }
})

/**
 * 将 SSH（`git@host:group/repo.git`）或 HTTP(S) 远端地址归一化为 `host/path`，
 * 用于跨工作站、服务端镜像与远端代码托管识别并合并同一物理仓库。
 */
function normalizeRemoteIdentity(raw?: string): string {
  const s = (raw || '').trim()
  if (!s) return ''
  const ssh = s.match(/^[^@]+@([^:/]+):(.+)$/)
  if (ssh) {
    const host = ssh[1].toLowerCase()
    const path = ssh[2].replace(/^\/+/, '').replace(/\.git$/i, '').replace(/\/+$/, '').toLowerCase()
    if (host && path) return `${host}/${path}`
  }
  try {
    const u = new URL(s)
    const path = u.pathname.replace(/^\/+/, '').replace(/\.git$/i, '').replace(/\/+$/, '').toLowerCase()
    if (u.hostname && path) return `${u.hostname.toLowerCase()}/${path}`
  } catch {
    // ignore non-URL strings
  }
  return ''
}

function canonicalRepoKey(r: WorkspaceRepo): string {
  const remoteId = normalizeRemoteIdentity(r.remote_url) || normalizeRemoteIdentity(r.web_url)
  if (remoteId) return `url:${remoteId}`
  return `name:${(r.name || r.repo_path).trim().toLowerCase()}`
}

/** 同一项目的默认实例展示优先级：优先本机工作站，其次服务端本地，最后远端只读托管。 */
const MODE_PRIORITY: Record<'workstation' | 'server_local' | 'remote_host', number> = {
  workstation: 0,
  server_local: 1,
  remote_host: 2,
}

interface MergedRepoGroup {
  key: string
  name: string
  subtitle: string
  instances: WorkspaceRepo[]
  modes: Array<'workstation' | 'server_local' | 'remote_host'>
  primary: WorkspaceRepo
  anyDirty: boolean
  anyError: boolean
  webURL: string
  remoteURL: string
  connectionId: string
  allBoundTasks: BoundTaskRef[]
  allBranches: string[]
  totalRemoteBranches: number
}

function instanceMatchesFilter(
  r: WorkspaceRepo,
  activeOpt: SourceFilterOption | null,
): boolean {
  const mode = resolveSourceMode(r)
  if (filterSourceMode.value && mode !== filterSourceMode.value) return false
  if (activeOpt) {
    const matchBySource = Boolean(activeOpt.sourceId && r.source_id === activeOpt.sourceId)
    const matchByWs = Boolean(
      !r.source_id && activeOpt.workstationId && r.workstation_id === activeOpt.workstationId,
    )
    if (!matchBySource && !matchByWs) return false
  }
  return true
}

/** 将同一仓库的多个来源实例聚合为 `MergedRepoGroup`，汇总脏状态、绑定任务与分支集合并确定当前主实例。 */
function buildMergedGroup(key: string, rawInstances: WorkspaceRepo[], activeOpt: SourceFilterOption | null): MergedRepoGroup {
  // 本地优先排序：workstation -> server_local -> remote_host；同模式下有未提交改动的实例排前
  const instances = [...rawInstances].sort((a, b) => {
    const pa = MODE_PRIORITY[resolveSourceMode(a)]
    const pb = MODE_PRIORITY[resolveSourceMode(b)]
    if (pa !== pb) return pa - pb
    if (a.dirty !== b.dirty) return a.dirty ? -1 : 1
    return (a.workstation_name || a.workstation_id).localeCompare(b.workstation_name || b.workstation_id)
  })

  const modesSet = new Set<'workstation' | 'server_local' | 'remote_host'>()
  const branchSet = new Set<string>()
  const boundMap = new Map<string, BoundTaskRef>()
  let anyDirty = false
  let anyError = false
  let webURL = ''
  let remoteURL = ''
  let connectionId = ''
  let subtitle = ''
  let totalRemoteBranches = 0

  for (const inst of instances) {
    const m = resolveSourceMode(inst)
    modesSet.add(m)
    if (inst.dirty) anyDirty = true
    if (inst.error) anyError = true
    if (!webURL && inst.web_url) webURL = inst.web_url
    if (!remoteURL && inst.remote_url) remoteURL = inst.remote_url
    if (!connectionId && inst.connection_id) connectionId = inst.connection_id
    if (m === 'remote_host' && inst.repo_path) subtitle = inst.repo_path
    if ((inst.remote_branches?.length || 0) > totalRemoteBranches) {
      totalRemoteBranches = inst.remote_branches?.length || 0
    }
    const addBr = (raw?: string) => {
      const clean = (raw || '').trim().replace(/^origin\//, '')
      if (clean && clean !== 'HEAD') branchSet.add(clean)
    }
    addBr(inst.default_branch)
    addBr(inst.branch)
    for (const rb of inst.remote_branches || []) addBr(rb)
    for (const lb of inst.local_branches || []) addBr(lb)
    for (const bt of inst.bound_tasks || []) {
      boundMap.set(`${bt.task_id}:${bt.branch_name}`, bt)
    }
  }

  // Primary instance: respect active mode/source filter if set; otherwise local-first (instances[0])
  const filteredMatch = instances.find((inst) => instanceMatchesFilter(inst, activeOpt))
  const primary = filteredMatch || instances[0]
  if (!subtitle) {
    subtitle = primary.rel_path || primary.repo_path
  }

  return {
    key,
    name: primary.name || instances[0].name,
    subtitle,
    instances,
    modes: Array.from(modesSet).sort((a, b) => MODE_PRIORITY[a] - MODE_PRIORITY[b]),
    primary,
    anyDirty,
    anyError,
    webURL,
    remoteURL,
    connectionId,
    allBoundTasks: Array.from(boundMap.values()),
    allBranches: Array.from(branchSet),
    totalRemoteBranches,
  }
}

const mergedAllGroups = computed<MergedRepoGroup[]>(() => {
  const activeOpt = filterSourceKey.value
    ? sourceFilterOptions.value.find((o) => o.key === filterSourceKey.value) || null
    : null
  const byKey = new Map<string, WorkspaceRepo[]>()
  for (const r of repos.value) {
    const k = canonicalRepoKey(r)
    const list = byKey.get(k)
    if (list) list.push(r)
    else byKey.set(k, [r])
  }
  const out: MergedRepoGroup[] = []
  for (const [k, list] of byKey.entries()) {
    out.push(buildMergedGroup(k, list, activeOpt))
  }
  out.sort((a, b) => {
    if (a.anyDirty !== b.anyDirty) return a.anyDirty ? -1 : 1
    return a.name.localeCompare(b.name)
  })
  return out
})

const filteredGroups = computed<MergedRepoGroup[]>(() => {
  const q = searchQuery.value.trim().toLowerCase()
  const activeOpt = filterSourceKey.value
    ? sourceFilterOptions.value.find((o) => o.key === filterSourceKey.value) || null
    : null
  return mergedAllGroups.value.filter((g) => {
    const matchingInstances = g.instances.filter((inst) => instanceMatchesFilter(inst, activeOpt))
    if (matchingInstances.length === 0) return false
    if (filterState.value === 'dirty' && !matchingInstances.some((i) => i.dirty)) return false
    if (
      filterState.value === 'clean' &&
      !matchingInstances.some((i) => !i.dirty && resolveSourceMode(i) !== 'remote_host')
    ) {
      return false
    }
    if (filterState.value === 'bound' && g.allBoundTasks.length === 0) return false
    if (q) {
      const hay = [
        g.name,
        g.subtitle,
        ...g.instances.map((i) => `${i.rel_path} ${i.repo_path} ${i.branch} ${i.last_commit_subject} ${i.workstation_name || ''}`),
      ]
        .join(' ')
        .toLowerCase()
      if (!hay.includes(q)) return false
    }
    return true
  })
})

const selectedGroup = computed<MergedRepoGroup | null>(() => {
  if (!selectedId.value) return null
  return mergedAllGroups.value.find((g) => g.instances.some((i) => i.id === selectedId.value)) || null
})

function selectGroup(g: MergedRepoGroup) {
  selectedId.value = g.primary.id
}

// 筛选条件变化时保持选中焦点连续性：若当前仓库组仍可见则优先留在同组，否则切到筛选结果首项
watch([filterSourceMode, filterSourceKey, filterState, searchQuery], () => {
  if (filteredGroups.value.length === 0) {
    selectedId.value = ''
    return
  }
  const cur = selectedRepo.value
  const curGroupKey = selectedGroup.value?.key
  const activeOpt = filterSourceKey.value
    ? sourceFilterOptions.value.find((o) => o.key === filterSourceKey.value) || null
    : null
  const sameGroup = curGroupKey
    ? filteredGroups.value.find((g) => g.key === curGroupKey)
    : undefined
  if (cur && sameGroup && instanceMatchesFilter(cur, activeOpt)) return
  if (sameGroup) {
    selectedId.value = sameGroup.primary.id
  } else {
    selectedId.value = filteredGroups.value[0].primary.id
  }
})

function instanceTabLabel(r: WorkspaceRepo): string {
  const mode = resolveSourceMode(r)
  const prefix = sourceModeLabel(mode)
  const host = (r.workstation_name || '').trim()
  if (host) return `${prefix} · ${host}`
  return prefix
}

const stats = computed(() => {
  let dirty = 0
  let bound = 0
  let remoteOnly = 0
  for (const g of mergedAllGroups.value) {
    if (g.anyDirty) dirty++
    if (g.allBoundTasks.length > 0) bound++
    if (g.modes.length === 1 && g.modes[0] === 'remote_host') remoteOnly++
  }
  return {
    projects: mergedAllGroups.value.length,
    instances: repos.value.length,
    dirty,
    remoteOnly,
    bound,
  }
})

const directSyncableSources = computed(() =>
  sources.value.filter((s) => s.enabled && (s.mode === 'server_local' || s.mode === 'remote_host')),
)

const allBranchesForSelected = computed(() => {
  const r = selectedRepo.value
  if (!r) return []
  const out: { label: string; value: string; kind: 'local' | 'remote' }[] = []
  for (const b of r.local_branches || []) {
    out.push({ label: `[本地] ${b}`, value: b, kind: 'local' })
  }
  for (const rb of r.remote_branches || []) {
    out.push({ label: `[远端] ${rb}`, value: rb, kind: 'remote' })
  }
  return out
})

const baseBranchOptions = computed(() => {
  const r = selectedRepo.value
  if (!r) return []
  const opts: string[] = []
  for (const rb of r.remote_branches || []) opts.push(rb)
  for (const lb of r.local_branches || []) {
    if (!opts.includes(lb)) opts.push(lb)
  }
  if (r.default_branch && !opts.includes(r.default_branch) && !opts.includes(`origin/${r.default_branch}`)) {
    opts.unshift(r.default_branch)
  }
  if (r.branch && !opts.includes(r.branch)) {
    opts.unshift(r.branch)
  }
  return opts
})

const mainBranchSuggestions = computed(() => {
  const r = selectedRepo.value
  const g = selectedGroup.value
  if (!r) return []
  const set = new Set<string>()
  const add = (raw?: string) => {
    const clean = (raw || '').trim().replace(/^origin\//, '')
    if (clean && clean !== 'HEAD') set.add(clean)
  }
  add(r.default_branch)
  add(r.branch)
  if (g) {
    for (const b of g.allBranches) add(b)
  } else {
    for (const rb of r.remote_branches || []) add(rb)
    for (const lb of r.local_branches || []) add(lb)
  }
  return Array.from(set)
})

function resolvePreferredBaseRef(r: WorkspaceRepo): string {
  const remoteList = r.remote_branches || []
  const localList = r.local_branches || []
  const def = (r.default_branch || '').trim()
  if (def) {
    if (resolveSourceMode(r) === 'remote_host') {
      if (remoteList.includes(def)) return def
      return def
    }
    const originDef = `origin/${def}`
    if (remoteList.includes(originDef)) return originDef
    if (remoteList.includes(def)) return def
    if (localList.includes(def)) return def
    return def
  }
  return (
    remoteList.find(
      (b) => b === 'main' || b === 'master' || b.endsWith('/main') || b.endsWith('/master'),
    ) ||
    remoteList[0] ||
    r.branch ||
    ''
  )
}

const repoJobs = computed(() => {
  const r = selectedRepo.value
  if (!r) return jobs.value.slice(0, 10)
  return jobs.value
    .filter((j) => j.repo_path === r.repo_path || j.operation === 'prepare_task')
    .slice(0, 10)
})

const selectedWorkstation = computed(() => {
  const r = selectedRepo.value
  if (!r) return null
  return workstations.value.find((w) => w.id === r.workstation_id) || null
})

const remoteBranchQuery = ref('')
const remoteBranchSearchHits = ref<string[] | null>(null)
const searchingRemoteBranches = ref(false)

const visibleRemoteBranches = computed(() => {
  const r = selectedRepo.value
  if (!r) return []
  if (remoteBranchSearchHits.value !== null) {
    return remoteBranchSearchHits.value
  }
  const all = r.remote_branches || []
  const q = remoteBranchQuery.value.trim().toLowerCase()
  if (!q) return all
  return all.filter((b) => b.toLowerCase().includes(q))
})

const bindBranchSuggestions = computed(() => {
  const set = new Set<string>()
  for (const b of allBranchesForSelected.value) {
    set.add(b.value)
  }
  for (const b of remoteBranchSearchHits.value || []) {
    set.add(b)
  }
  return Array.from(set)
})

async function searchRemoteBranchesLive() {
  const r = selectedRepo.value
  const q = remoteBranchQuery.value.trim()
  if (!q) {
    remoteBranchSearchHits.value = null
    return
  }
  if (!r) return
  const connId = matchCodeHostConnForRepo(r)
  if (!connId) {
    errMsg.value = '未找到该仓库对应的远端代码托管连接。'
    return
  }
  searchingRemoteBranches.value = true
  errMsg.value = ''
  try {
    const res = await api.codeHostBranches(connId, r.repo_path, q, 50)
    remoteBranchSearchHits.value = (res.branches || []).filter(Boolean)
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '搜索远端分支失败'
  } finally {
    searchingRemoteBranches.value = false
  }
}

function clearRemoteBranchSearch() {
  remoteBranchQuery.value = ''
  remoteBranchSearchHits.value = null
}

function displayRepoBranch(r: WorkspaceRepo): string {
  if (resolveSourceMode(r) === 'remote_host') {
    return r.default_branch || r.branch || 'main'
  }
  return r.branch || r.default_branch || 'HEAD'
}

watch(selectedRepo, (r) => {
  previewJob.value = null
  remoteBranchQuery.value = ''
  remoteBranchSearchHits.value = null
  resetCodeBrowserState(r)
  if (!r) return
  bindForm.branch_name = displayRepoBranch(r)
  mainBranchDraft.value = r.default_branch || r.branch || 'main'
  mainBranchCustomMode.value = false
  switchTarget.value = ''
  createForm.base_ref = resolvePreferredBaseRef(r)
  createForm.new_branch = ''
  createForm.push_remote = false
  if (detailViewMode.value === 'code') {
    void loadCodeTreeDir('')
  }
})

// --- 只读代码浏览器状态（按目录路径懒加载并缓存于 `codeTreeCache`，切换仓库或分支 ref 时整体重置） ---
type RepoDetailViewMode = 'manage' | 'code'
interface CodeTreeEntry {
  name: string
  path: string
  type: 'dir' | 'file'
  size?: number
}
interface FlatCodeTreeRow {
  name: string
  path: string
  type: 'dir' | 'file'
  depth: number
  expanded: boolean
  loading: boolean
}
interface ActiveCodeFile {
  path: string
  filename: string
  ref: string
  mimeType: string
  isImage: boolean
  isBinary: boolean
  content: string
  lines: string[]
  totalLines: number
  truncated: boolean
  sizeBytes: number
}

const detailViewMode = ref<RepoDetailViewMode>('manage')
const codeBrowseRef = ref('')
const codeTreeFilter = ref('')
const codeTreeCache = ref<Record<string, CodeTreeEntry[]>>({})
const codeTreeLoading = ref<Record<string, boolean>>({})
const codeTreeError = ref('')
const expandedCodeDirs = ref<Set<string>>(new Set())
const activeCodeFile = ref<ActiveCodeFile | null>(null)
const codeFileLoading = ref(false)
const codeFileError = ref('')
const highlightedCodeLine = ref(0)
const codeRenderMD = ref(true)
const copiedCode = ref(false)

const codeBranchSuggestions = computed(() => {
  const r = selectedRepo.value
  if (!r) return [] as string[]
  const seen = new Set<string>()
  const out: string[] = []
  const push = (b?: string) => {
    const clean = (b || '').trim().replace(/^origin\//, '')
    if (!clean || clean === 'HEAD' || seen.has(clean)) return
    seen.add(clean)
    out.push(clean)
  }
  push(r.branch)
  push(r.default_branch)
  for (const b of r.local_branches || []) push(b)
  for (const b of r.remote_branches || []) push(b)
  return out
})

const isActiveFileMarkdown = computed(() => {
  const fn = activeCodeFile.value?.filename || ''
  return /\.(md|markdown)$/i.test(fn)
})

const renderedCodeMarkdown = computed(() => {
  if (!activeCodeFile.value || !isActiveFileMarkdown.value) return ''
  const html = marked.parse(activeCodeFile.value.content || '', { gfm: true, breaks: false, async: false }) as string
  return DOMPurify.sanitize(html, { ADD_ATTR: ['target', 'rel'] })
})

const codeFileBreadcrumbs = computed(() => {
  const p = activeCodeFile.value?.path || ''
  if (!p) return [] as Array<{ label: string; path: string; isFile: boolean }>
  const parts = p.split('/').filter(Boolean)
  let acc = ''
  return parts.map((seg, idx) => {
    acc = acc ? `${acc}/${seg}` : seg
    return { label: seg, path: acc, isFile: idx === parts.length - 1 }
  })
})

const flatCodeTreeRows = computed<FlatCodeTreeRow[]>(() => {
  const rows: FlatCodeTreeRow[] = []
  const filter = codeTreeFilter.value.trim().toLowerCase()
  const walk = (dirPath: string, depth: number) => {
    const entries = codeTreeCache.value[dirPath] || []
    for (const item of entries) {
      const expanded = item.type === 'dir' && expandedCodeDirs.value.has(item.path)
      const matches = !filter || item.name.toLowerCase().includes(filter) || item.path.toLowerCase().includes(filter)
      if (item.type === 'dir') {
        const beforeLen = rows.length
        rows.push({
          name: item.name,
          path: item.path,
          type: 'dir',
          depth,
          expanded,
          loading: !!codeTreeLoading.value[item.path],
        })
        if (expanded) {
          walk(item.path, depth + 1)
        }
        // Hide non-matching directory when filtering if none of its loaded children matched
        if (filter && !matches && rows.length === beforeLen + 1) {
          rows.pop()
        }
      } else if (matches) {
        rows.push({
          name: item.name,
          path: item.path,
          type: 'file',
          depth,
          expanded: false,
          loading: false,
        })
      }
    }
  }
  walk('', 0)
  return rows
})

function resetCodeBrowserState(r: WorkspaceRepo | null) {
  codeBrowseRef.value = r ? displayRepoBranch(r) : ''
  codeTreeFilter.value = ''
  codeTreeCache.value = {}
  codeTreeLoading.value = {}
  codeTreeError.value = ''
  expandedCodeDirs.value = new Set()
  activeCodeFile.value = null
  codeFileError.value = ''
  highlightedCodeLine.value = 0
}

function switchDetailViewMode(mode: RepoDetailViewMode) {
  detailViewMode.value = mode
  if (mode === 'code' && selectedRepo.value && !codeTreeCache.value['']) {
    void loadCodeTreeDir('')
  }
}

async function reloadCodeBrowserForRef() {
  codeTreeCache.value = {}
  expandedCodeDirs.value = new Set()
  const prevPath = activeCodeFile.value?.path || ''
  activeCodeFile.value = null
  highlightedCodeLine.value = 0
  await loadCodeTreeDir('')
  if (prevPath) {
    await openCodeFile(prevPath)
  }
}

async function loadCodeTreeDir(dirPath: string) {
  const r = selectedRepo.value
  if (!r) return
  codeTreeLoading.value = { ...codeTreeLoading.value, [dirPath]: true }
  if (dirPath === '') {
    codeTreeError.value = ''
  }
  try {
    const res = await api.browseRepoTree(r.id, codeBrowseRef.value.trim(), dirPath)
    if (!codeBrowseRef.value.trim() && res.ref) {
      codeBrowseRef.value = res.ref
    }
    codeTreeCache.value = { ...codeTreeCache.value, [dirPath]: res.entries || [] }
  } catch (err) {
    const msg = err instanceof Error ? err.message : '加载目录树失败'
    if (dirPath === '') {
      codeTreeError.value = msg
    } else {
      errMsg.value = msg
    }
  } finally {
    const next = { ...codeTreeLoading.value }
    delete next[dirPath]
    codeTreeLoading.value = next
  }
}

async function toggleCodeTreeDir(dirPath: string) {
  const next = new Set(expandedCodeDirs.value)
  if (next.has(dirPath)) {
    next.delete(dirPath)
    expandedCodeDirs.value = next
    return
  }
  next.add(dirPath)
  expandedCodeDirs.value = next
  if (!codeTreeCache.value[dirPath]) {
    await loadCodeTreeDir(dirPath)
  }
}

async function openCodeFile(filePath: string) {
  const r = selectedRepo.value
  if (!r || !filePath) return
  codeFileLoading.value = true
  codeFileError.value = ''
  highlightedCodeLine.value = 0
  try {
    const res = await api.browseRepoFile(r.id, codeBrowseRef.value.trim(), filePath)
    activeCodeFile.value = {
      path: res.path,
      filename: res.filename,
      ref: res.ref || codeBrowseRef.value.trim(),
      mimeType: res.mime_type,
      isImage: res.is_image,
      isBinary: res.is_binary,
      content: res.content || '',
      lines: res.content ? res.content.split('\n') : [],
      totalLines: res.total_lines || 0,
      truncated: !!res.truncated,
      sizeBytes: res.size_bytes || 0,
    }
  } catch (err) {
    activeCodeFile.value = null
    codeFileError.value = err instanceof Error ? err.message : '读取文件内容失败'
  } finally {
    codeFileLoading.value = false
  }
}

async function expandBreadcrumbDir(dirPath: string) {
  const parts = dirPath.split('/').filter(Boolean)
  let acc = ''
  const next = new Set(expandedCodeDirs.value)
  for (const seg of parts) {
    acc = acc ? `${acc}/${seg}` : seg
    next.add(acc)
    if (!codeTreeCache.value[acc]) {
      await loadCodeTreeDir(acc)
    }
  }
  expandedCodeDirs.value = next
}

async function copyActiveCodeContent() {
  const text = activeCodeFile.value?.content
  if (!text) return
  try {
    await navigator.clipboard.writeText(text)
    copiedCode.value = true
    window.setTimeout(() => {
      copiedCode.value = false
    }, 1500)
  } catch {
    errMsg.value = '复制代码失败'
  }
}

function formatBytesShort(n: number): string {
  if (n < 1024) return `${n} B`
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`
  return `${(n / (1024 * 1024)).toFixed(1)} MB`
}

function onMainBranchSelectChange(ev: Event) {
  const val = (ev.target as HTMLSelectElement).value
  if (val === '__custom__') {
    mainBranchCustomMode.value = true
    mainBranchDraft.value = ''
  } else {
    mainBranchCustomMode.value = false
    mainBranchDraft.value = val
  }
}

function extractProjectPathFromRemote(remoteUrl?: string): string {
  if (!remoteUrl) return ''
  const trimmed = remoteUrl.trim().replace(/\.git$/i, '')
  const sshMatch = trimmed.match(/^[^@]+@[^:]+:(.+)$/)
  if (sshMatch?.[1]) return sshMatch[1].replace(/^\/+/, '')
  try {
    const u = new URL(trimmed)
    return u.pathname.replace(/^\/+/, '')
  } catch {
    return ''
  }
}

function matchCodeHostConnForRepo(r: WorkspaceRepo): string {
  if (r.connection_id && codeHostConns.value.some((c) => c.id === r.connection_id)) {
    return r.connection_id
  }
  const urlStr = (r.remote_url || r.web_url || '').toLowerCase()
  if (urlStr) {
    for (const c of codeHostConns.value) {
      try {
        const host = new URL(c.base_url).hostname.toLowerCase()
        if (host && urlStr.includes(host)) return c.id
      } catch {
        // ignore invalid url
      }
    }
  }
  return selectedCodeHostId.value || codeHostConns.value[0]?.id || ''
}

async function openMRsForRepo(r: WorkspaceRepo) {
  const connId = matchCodeHostConnForRepo(r)
  if (!connId) {
    emit('open-settings')
    return
  }
  selectedCodeHostId.value = connId
  mrFilter.project =
    resolveSourceMode(r) === 'remote_host'
      ? r.repo_path
      : extractProjectPathFromRemote(r.remote_url || r.web_url)
  mrFilter.scope = 'all'
  mrFilter.state = 'opened'
  mrFilter.q = ''
  subTab.value = 'mrs'
  await queryCodeHostMRs()
}

/** 消费来自星轨或 URL 参数的初始定位目标：优先按仓库名/路径匹配目录项，其次按代码托管连接 ID 过滤或切至 MR 列表。 */
function applyInitialTarget() {
  const wantRepo = (props.initialRepo || '').trim().toLowerCase()
  if (wantRepo) {
    const matchGroup =
      mergedAllGroups.value.find((g) => g.name.trim().toLowerCase() === wantRepo) ||
      mergedAllGroups.value.find((g) =>
        g.instances.some(
          (r) =>
            r.repo_path.trim().toLowerCase() === wantRepo ||
            r.rel_path.trim().toLowerCase() === wantRepo ||
            r.name.trim().toLowerCase().includes(wantRepo),
        ),
      )
    if (matchGroup) {
      subTab.value = 'catalog'
      filterSourceMode.value = ''
      filterSourceKey.value = ''
      filterState.value = 'all'
      searchQuery.value = ''
      selectedId.value = matchGroup.primary.id
      nextTick(() => {
        document
          .querySelector<HTMLElement>(`.repo-item[data-group-key="${CSS.escape(matchGroup.key)}"]`)
          ?.scrollIntoView({ block: 'nearest' })
      })
      return true
    }
  }
  const wantConn = (props.initialConnectionId || '').trim()
  if (wantConn) {
    if (codeHostConns.value.some((c) => c.id === wantConn)) {
      selectedCodeHostId.value = wantConn
    }
    const matchingRepos = repos.value.filter(
      (r) => r.connection_id === wantConn || r.workstation_id === `remote:${wantConn}`,
    )
    if (matchingRepos.length > 0) {
      subTab.value = 'catalog'
      filterSourceMode.value = 'remote_host'
      const matchingSrc = sources.value.find((s) => s.mode === 'remote_host' && s.connection_id === wantConn)
      filterSourceKey.value = matchingSrc ? `src:${matchingSrc.id}` : ''
      selectedId.value = matchingRepos[0].id
      return true
    }
    if (codeHostConns.value.some((c) => c.id === wantConn)) {
      subTab.value = 'mrs'
      return true
    }
  }
  return false
}

watch(
  () => [props.initialRepo, props.initialConnectionId],
  () => {
    if (repos.value.length > 0 || codeHostConns.value.length > 0) {
      applyInitialTarget()
    }
  },
)

async function loadAll() {
  loading.value = true
  errMsg.value = ''
  try {
    const [repoRes, srcRes, wsRes, connRes, taskRes, jobRes] = await Promise.all([
      api.listWorkspaceRepos(),
      api.listRepoSources(),
      api.listWorkstations(),
      api.listConnections('code_host'),
      api.listTasks({ include_archived: false }),
      api.listBranchActionJobs('', 30),
    ])
    repos.value = repoRes.repos || []
    sources.value = srcRes.sources || []
    workstations.value = wsRes.workstations || []
    codeHostConns.value = (connRes.connections || []).filter((c) => c.enabled)
    tasks.value = taskRes.tasks || []
    jobs.value = jobRes.jobs || []

    if (!selectedCodeHostId.value && codeHostConns.value.length > 0) {
      selectedCodeHostId.value = codeHostConns.value[0].id
    }
    if (!selectedId.value) {
      if (!applyInitialTarget() && filteredGroups.value.length > 0) {
        selectedId.value = filteredGroups.value[0].primary.id
      }
    } else if (!repos.value.some((r) => r.id === selectedId.value)) {
      selectedId.value = filteredGroups.value[0]?.primary.id || ''
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '加载项目与分支目录失败'
  } finally {
    loading.value = false
  }
}

async function syncConfiguredSources() {
  if (directSyncableSources.value.length === 0) {
    if (sources.value.length === 0) {
      emit('open-settings')
      return
    }
    noticeMsg.value = '当前仅配置了工作节点来源，由各节点 lagrangian-agent 定时自动上报。'
    return
  }
  syncingAll.value = true
  errMsg.value = ''
  let totalSynced = 0
  const errs: string[] = []
  try {
    for (const s of directSyncableSources.value) {
      try {
        const res = await api.syncRepoSource(s.id)
        totalSynced += res.synced_count || 0
      } catch (e) {
        errs.push(`${s.name}: ${e instanceof Error ? e.message : '同步失败'}`)
      }
    }
    if (errs.length > 0) {
      errMsg.value = `部分来源同步失败：${errs.join('；')}`
    } else {
      noticeMsg.value = `已完成 ${directSyncableSources.value.length} 个来源同步，共索引 ${totalSynced} 个仓库。`
    }
    await loadAll()
    emit('changed')
  } finally {
    syncingAll.value = false
  }
}

async function saveProjectMainBranch(clearOverride = false) {
  const r = selectedRepo.value
  if (!r) return
  const target = clearOverride ? '' : mainBranchDraft.value.trim()
  if (!clearOverride && !target) {
    errMsg.value = '主分支名不能为空，如需恢复自动推断请点击「恢复自动」。'
    return
  }
  savingMainBranch.value = true
  errMsg.value = ''
  try {
    await api.setProjectDefaultBranch(r.name, target)
    noticeMsg.value = clearOverride
      ? `已恢复项目「${r.name}」的自动主分支识别。`
      : `已将项目「${r.name}」的主分支手动指定为 ${target}（全局同步至星轨与新建分支基准）。`
    await loadAll()
    const refreshed = selectedRepo.value
    if (refreshed) {
      mainBranchDraft.value = refreshed.default_branch || refreshed.branch || 'main'
      mainBranchCustomMode.value = false
      createForm.base_ref = resolvePreferredBaseRef(refreshed)
    }
    emit('changed')
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '保存项目主分支失败'
  } finally {
    savingMainBranch.value = false
  }
}

async function bindToTask() {
  const r = selectedRepo.value
  if (!r || !bindForm.task_id) {
    errMsg.value = '请先选择要关联的任务'
    return
  }
  const branch = (bindForm.branch_name || r.branch || '').trim()
  if (!branch) {
    errMsg.value = '分支名不能为空'
    return
  }
  binding.value = true
  errMsg.value = ''
  try {
    await api.bindRepo(bindForm.task_id, {
      workstation_id: r.workstation_id,
      repo_name: r.name,
      repo_path: r.repo_path,
      branch_name: branch,
      remote_url: r.remote_url || r.web_url || '',
    })
    noticeMsg.value = `已将 ${r.name} @ ${branch} 绑定到目标任务。`
    await loadAll()
    emit('changed')
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '绑定仓库到任务失败'
  } finally {
    binding.value = false
  }
}

const fetchingRemote = ref(false)

async function refreshRemoteBranchesNow() {
  const r = selectedRepo.value
  if (!r || fetchingRemote.value || actionBusy.value) return
  errMsg.value = ''
  noticeMsg.value = ''
  fetchingRemote.value = true
  try {
    const preview = await api.previewBranchAction({
      workstation_id: r.workstation_id,
      repo_path: r.repo_path,
      operation: 'fetch',
    })
    const job = await api.executeBranchAction(preview.id)
    activeJob.value = job
    if (job.status === 'succeeded') {
      noticeMsg.value = `刷新完成：${job.description}`
      await loadAll()
      emit('changed')
    } else if (job.status === 'failed') {
      errMsg.value = job.error_msg || '刷新远端分支失败'
      await loadAll()
    } else if (job.status === 'queued' || job.status === 'running') {
      noticeMsg.value = '已派发刷新远端分支指令至工作节点，等待 lagrangian-agent 执行…'
      startPollingJob(job.id)
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '刷新远端分支失败'
  } finally {
    fetchingRemote.value = false
  }
}

async function requestPreview(op: 'fetch' | 'switch_existing' | 'create_branch') {
  const r = selectedRepo.value
  if (!r) return
  errMsg.value = ''
  actionBusy.value = true
  try {
    const body: Parameters<typeof api.previewBranchAction>[0] = {
      workstation_id: r.workstation_id,
      repo_path: r.repo_path,
      operation: op,
    }
    if (op === 'switch_existing') {
      if (!switchTarget.value.trim()) {
        errMsg.value = '请先选择要切换的目标分支'
        return
      }
      body.target_branch = switchTarget.value.trim()
    } else if (op === 'create_branch') {
      if (!createForm.base_ref.trim() || !createForm.new_branch.trim()) {
        errMsg.value = '请选择基准分支并填写新分支名称'
        return
      }
      body.base_ref = createForm.base_ref.trim()
      body.target_branch = createForm.new_branch.trim()
      body.push_remote = isSelectedRemote.value ? true : createForm.push_remote
    }
    previewJob.value = await api.previewBranchAction(body)
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '生成分支操作预览失败'
  } finally {
    actionBusy.value = false
  }
}

function stopPolling() {
  if (pollTimer !== null) {
    clearInterval(pollTimer)
    pollTimer = null
  }
}

/** 轮询远端工作节点异步认领的分支操作作业（每 1.5s 查询，达终态或超过 40 次自动停表），完成后刷新目录与星轨。 */
function startPollingJob(jobId: string) {
  stopPolling()
  let tries = 0
  pollTimer = setInterval(async () => {
    tries++
    try {
      const updated = await api.getBranchActionJob(jobId)
      activeJob.value = updated
      if (updated.status === 'succeeded' || updated.status === 'failed' || updated.status === 'expired') {
        stopPolling()
        if (updated.status === 'succeeded') {
          noticeMsg.value = `分支操作执行完成：${updated.description}`
        } else {
          errMsg.value = updated.error_msg || `分支操作失败（${updated.status}）`
        }
        await loadAll()
        emit('changed')
      } else if (tries >= 40) {
        stopPolling()
      }
    } catch {
      stopPolling()
    }
  }, 1500)
}

async function confirmExecutePreview() {
  if (!previewJob.value) return
  actionBusy.value = true
  errMsg.value = ''
  try {
    const job = await api.executeBranchAction(previewJob.value.id)
    previewJob.value = null
    activeJob.value = job
    if (job.status === 'succeeded') {
      noticeMsg.value = `执行完成：${job.description}`
      await loadAll()
      emit('changed')
    } else if (job.status === 'failed') {
      errMsg.value = job.error_msg || '执行失败'
      await loadAll()
    } else if (job.status === 'queued' || job.status === 'running') {
      noticeMsg.value = '指令已派发至工作节点队列，等待 lagrangian-agent 认领执行…'
      startPollingJob(job.id)
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '执行分支操作失败'
  } finally {
    actionBusy.value = false
  }
}

// --- MR / PR Actions ---
async function loadSuggestedProjects() {
  if (!selectedCodeHostId.value) return
  errMsg.value = ''
  try {
    const res = await api.gitlabProjects(selectedCodeHostId.value, mrFilter.project.trim())
    suggestedProjects.value = res.projects
    noticeMsg.value = `已加载 ${res.projects.length} 个可见仓库建议。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '加载仓库建议失败'
  }
}

async function queryCodeHostMRs() {
  if (!selectedCodeHostId.value) return
  mrLoading.value = true
  errMsg.value = ''
  noticeMsg.value = ''
  try {
    const res = await api.gitlabMRs(selectedCodeHostId.value, {
      project: mrFilter.project.trim(),
      scope: mrFilter.scope,
      state: mrFilter.state,
      q: mrFilter.q.trim(),
    })
    mergeRequests.value = res.merge_requests
    for (const mr of res.merge_requests) {
      const k = `mr:${mr.id}`
      if (!mrLinkTaskMap[k] && tasks.value.length > 0) {
        mrLinkTaskMap[k] = tasks.value[0].id
      }
    }
    noticeMsg.value = `查询完成，返回 ${res.merge_requests.length} 条 MR / PR。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '查询 MR / PR 失败'
  } finally {
    mrLoading.value = false
  }
}

async function linkMR(mr: CodeHostMR) {
  const k = `mr:${mr.id}`
  const taskId = mrLinkTaskMap[k]
  if (!selectedCodeHostId.value || !taskId) {
    errMsg.value = '请先选择要关联的目标任务。'
    return
  }
  errMsg.value = ''
  noticeMsg.value = ''
  const remoteKey = mr.id.includes('#') || mr.id.includes('!') ? mr.id : `!${mr.id}`
  try {
    await api.linkRemote(taskId, {
      connection_id: selectedCodeHostId.value,
      remote_kind: 'merge_request',
      remote_key: remoteKey,
      title: mr.title,
      remote_state: mr.state,
      web_url: mr.web_url,
    })
    emit('changed')
    const target = tasks.value.find((t) => t.id === taskId)
    noticeMsg.value = `已将 ${remoteKey} 关联到任务「${target?.title || taskId}」。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '关联 MR / PR 失败'
  }
}

function jobStatusText(st: string): string {
  const m: Record<string, string> = {
    queued: '等待节点认领',
    running: '执行中',
    succeeded: '已完成',
    failed: '失败',
    expired: '已过期',
  }
  return m[st] || st
}

function shortTime(raw?: string): string {
  if (!raw) return ''
  const d = new Date(raw)
  if (Number.isNaN(d.getTime())) return raw.slice(0, 16)
  return `${d.getMonth() + 1}/${d.getDate()} ${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`
}

onMounted(loadAll)
onBeforeUnmount(stopPolling)
</script>

<template>
  <div class="repos-shell">
    <FloatingToast
      :error="errMsg"
      :notice="noticeMsg"
      @clear-error="errMsg = ''"
      @clear-notice="noticeMsg = ''"
    />

    <!-- Compact Single-Row Top Bar -->
    <div class="card repos-top-bar">
      <div class="row" style="gap: 10px; flex-wrap: wrap; align-items: center">
        <div class="repos-seg-tabs" role="tablist">
          <button
            type="button"
            role="tab"
            class="repos-seg-btn"
            :class="{ active: subTab === 'catalog' }"
            @click="subTab = 'catalog'"
          >
            <span>仓库与分支</span>
            <span class="repos-seg-count">{{ stats.projects }}</span>
          </button>
          <button
            type="button"
            role="tab"
            class="repos-seg-btn"
            :class="{ active: subTab === 'mrs' }"
            @click="subTab = 'mrs'"
          >
            <span>合并请求 (MR / PR)</span>
            <span v-if="codeHostConns.length" class="repos-seg-count">{{ codeHostConns.length }}</span>
          </button>
        </div>

        <div class="row" style="gap: 6px; flex-wrap: wrap">
          <span class="badge tabular">{{ sources.length }} 来源</span>
          <span
            class="badge tabular"
            :style="{ color: stats.dirty > 0 ? 'var(--accent-amber)' : 'var(--accent-emerald)' }"
          >
            {{ stats.dirty }} 有改动
          </span>
          <span class="badge tabular">{{ stats.bound }} 已关联任务</span>
        </div>
      </div>

      <div class="row" style="gap: 6px; flex-wrap: wrap">
        <template v-if="subTab === 'catalog'">
          <button class="ghost" :disabled="syncingAll" @click="syncConfiguredSources">
            {{ syncingAll ? '同步中…' : '同步来源' }}
          </button>
          <button class="ghost" :disabled="loading" @click="loadAll">
            {{ loading ? '刷新中…' : '刷新' }}
          </button>
        </template>
        <button class="ghost" @click="emit('open-settings')">
          管理来源
        </button>
      </div>
    </div>

    <!-- Sub-Tab 1: Repository Catalog & Branch Workbench -->
    <div v-if="subTab === 'catalog'" class="repos-layout">
      <!-- Left Sticky Repo Catalog -->
      <aside class="card stack list-col">
        <div class="row" style="gap: 8px">
          <input v-model="searchQuery" placeholder="搜索仓库名、路径、分支或提交…" />
        </div>
        <div class="row" style="gap: 6px; flex-wrap: wrap">
          <select v-model="filterSourceMode" style="flex: 1; min-width: 104px">
            <option value="">全部来源模式</option>
            <option value="workstation">工作节点</option>
            <option value="server_local">服务节点</option>
            <option value="remote_host">远端仓库</option>
          </select>
          <select v-model="filterState" style="flex: 1; min-width: 104px">
            <option value="all">全部状态</option>
            <option value="dirty">仅未提交改动</option>
            <option value="clean">仅干净工作区</option>
            <option value="bound">仅已关联任务</option>
          </select>
        </div>
        <div v-if="sourceFilterOptions.length > 1" class="row" style="gap: 8px">
          <select v-model="filterSourceKey" style="width: 100%">
            <option value="">{{ sourceFilterPlaceholder }}</option>
            <option v-for="opt in sourceFilterOptions" :key="opt.key" :value="opt.key">
              {{ opt.label }}
            </option>
          </select>
        </div>

        <div v-if="filteredGroups.length === 0" class="muted stack" style="padding: 28px 10px; text-align: center; gap: 10px">
          <span>暂无已索引的 Git 仓库。</span>
          <span style="font-size: 12px">前往「接入与设置 → 代码与仓库」添加个人电脑目录、服务端目录或远端代码托管来源。</span>
          <div>
            <button @click="emit('open-settings')">前往配置代码与来源</button>
          </div>
        </div>

        <div class="repo-list">
          <div
            v-for="g in filteredGroups"
            :key="g.key"
            :data-group-key="g.key"
            class="repo-item"
            :class="{ selected: selectedGroup?.key === g.key }"
            @click="selectGroup(g)"
          >
            <div class="row" style="justify-content: space-between; gap: 8px">
              <strong class="repo-name">{{ g.name }}</strong>
              <span
                v-if="g.modes.length === 1 && g.modes[0] === 'remote_host'"
                class="pill st-remote"
              >
                远端
              </span>
              <span
                v-else
                class="pill"
                :class="g.anyError ? 'st-err' : g.anyDirty ? 'st-warn' : 'st-ok'"
              >
                {{ g.anyError ? '异常' : g.anyDirty ? '有改动' : '干净' }}
              </span>
            </div>
            <div class="row" style="justify-content: space-between; gap: 6px; font-size: 12px">
              <code class="branch-pill">{{ displayRepoBranch(g.primary) }}</code>
              <span class="muted tabular">
                <template v-if="resolveSourceMode(g.primary) === 'remote_host'">
                  {{ g.totalRemoteBranches }} 分支
                </template>
                <template v-else>
                  <template v-if="g.primary.ahead > 0">↑{{ g.primary.ahead }} </template>
                  <template v-if="g.primary.behind > 0">↓{{ g.primary.behind }}</template>
                  <template v-if="g.primary.dirty">
                    · +{{ g.primary.staged }} ~{{ g.primary.modified }} ?{{ g.primary.untracked }}
                  </template>
                  <template v-else-if="g.totalRemoteBranches > 0">
                    {{ g.totalRemoteBranches }} 分支
                  </template>
                </template>
              </span>
            </div>
            <div class="row" style="justify-content: space-between; gap: 6px; font-size: 11px">
              <span class="muted mono-ellipsis">{{ g.subtitle }}</span>
              <div class="row" style="gap: 4px; flex-shrink: 0; flex-wrap: wrap; justify-content: flex-end">
                <span
                  v-for="m in g.modes"
                  :key="m"
                  class="badge"
                  style="font-size: 10.5px"
                >
                  {{ sourceModeLabel(m) }}
                </span>
                <span v-if="g.allBoundTasks.length" class="badge" style="font-size: 10.5px">
                  {{ g.allBoundTasks.length }} 任务
                </span>
              </div>
            </div>
          </div>
        </div>
      </aside>

      <!-- Right Detail & Branch Workbench -->
      <section class="stack detail-col">
        <template v-if="selectedRepo">
          <!-- Repo Identity & Status Card -->
          <div class="card stack" style="gap: 12px">
            <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 10px">
              <div class="stack" style="gap: 4px">
                <div class="row" style="gap: 8px; flex-wrap: wrap">
                  <h2 style="margin: 0">{{ selectedRepo.name }}</h2>
                  <code>{{ displayRepoBranch(selectedRepo) }}</code>
                  <span class="badge">
                    {{ sourceModeLabel(resolveSourceMode(selectedRepo)) }}
                  </span>
                  <span v-if="selectedRepo.workstation_name" class="badge">
                    {{ selectedRepo.workstation_name }}
                  </span>
                  <span v-if="isSelectedRemote" class="pill st-remote">
                    远端托管 (API)
                  </span>
                  <span
                    v-else
                    class="pill"
                    :class="selectedRepo.dirty ? 'st-warn' : 'st-ok'"
                  >
                    {{ selectedRepo.dirty
                      ? `改动：+${selectedRepo.staged} 暂存 / ~${selectedRepo.modified} 修改 / ?${selectedRepo.untracked} 未跟踪`
                      : '工作区干净' }}
                  </span>
                </div>
                <span class="muted" style="font-family: var(--font-mono); font-size: 12px; word-break: break-all">
                  {{ selectedRepo.repo_path }}
                </span>
              </div>
              <div class="row" style="gap: 8px; flex-wrap: wrap">
                <div class="detail-mode-switch" role="tablist" aria-label="仓库视图模式">
                  <button
                    type="button"
                    :class="{ active: detailViewMode === 'manage' }"
                    @click="switchDetailViewMode('manage')"
                  >
                    分支与管理
                  </button>
                  <button
                    type="button"
                    :class="{ active: detailViewMode === 'code' }"
                    @click="switchDetailViewMode('code')"
                  >
                    代码浏览
                  </button>
                </div>
                <a
                  v-if="selectedRepo.web_url || selectedGroup?.webURL"
                  :href="selectedRepo.web_url || selectedGroup?.webURL"
                  target="_blank"
                  rel="noopener noreferrer"
                  class="btn-link"
                >
                  打开远端仓库 ↗
                </a>
                <button
                  v-if="codeHostConns.length > 0 && (selectedRepo.connection_id || selectedRepo.remote_url || selectedGroup?.connectionId || selectedGroup?.remoteURL)"
                  @click="
                    openMRsForRepo({
                      ...selectedRepo,
                      connection_id: selectedRepo.connection_id || selectedGroup?.connectionId,
                      remote_url: selectedRepo.remote_url || selectedGroup?.remoteURL || '',
                      web_url: selectedRepo.web_url || selectedGroup?.webURL,
                    })
                  "
                >
                  查看 MR / PR
                </button>
                <button :disabled="actionBusy || fetchingRemote" @click="refreshRemoteBranchesNow">
                  {{
                    fetchingRemote
                      ? '刷新中…'
                      : isSelectedRemote
                        ? '刷新远端分支 (API)'
                        : '刷新远端分支 (fetch)'
                  }}
                </button>
              </div>
            </div>

            <!-- Multi-Source Instance Switcher (when the same repository exists in multiple sources) -->
            <div v-if="selectedGroup && selectedGroup.instances.length > 1" class="instance-switcher stack" style="gap: 8px">
              <span class="muted" style="font-size: 12px">
                当前项目存在 {{ selectedGroup.instances.length }} 个来源副本（切换以查看各自路径/改动并执行对应操作）：
              </span>
              <div class="row" style="flex-wrap: wrap; gap: 8px">
                <button
                  v-for="inst in selectedGroup.instances"
                  :key="inst.id"
                  type="button"
                  class="instance-tab"
                  :class="{ active: inst.id === selectedRepo.id }"
                  @click="selectedId = inst.id"
                >
                  <span>{{ instanceTabLabel(inst) }}</span>
                  <code>{{ displayRepoBranch(inst) }}</code>
                  <span
                    v-if="resolveSourceMode(inst) === 'remote_host'"
                    class="pill st-remote"
                  >
                    {{ inst.remote_branches?.length || 0 }} 分支
                  </span>
                  <span
                    v-else
                    class="pill"
                    :class="inst.dirty ? 'st-warn' : 'st-ok'"
                  >
                    {{ inst.dirty ? '有改动' : '干净' }}
                  </span>
                </button>
              </div>
            </div>

            <template v-if="detailViewMode === 'manage'">
            <div class="meta-grid">
              <div>
                <span class="muted">最近提交：</span>
                <code v-if="selectedRepo.last_commit_sha">{{ selectedRepo.last_commit_sha.slice(0, 8) }}</code>
                {{ selectedRepo.last_commit_subject || '无提交记录' }}
                <span v-if="selectedRepo.last_commit_date" class="muted">
                  （{{ shortTime(selectedRepo.last_commit_date) }}）
                </span>
              </div>
              <div>
                <span class="muted">远端地址：</span>
                <span style="font-family: var(--font-mono); font-size: 12px; word-break: break-all">
                  {{ selectedRepo.remote_url || selectedRepo.web_url || '未配置 origin' }}
                </span>
              </div>
              <div v-if="!isSelectedRemote">
                <span class="muted">上游偏差：</span>
                <span class="tabular">领先 {{ selectedRepo.ahead }} · 落后 {{ selectedRepo.behind }}</span>
              </div>
              <div v-else>
                <span class="muted">默认分支：</span>
                <code>{{ selectedRepo.default_branch || selectedRepo.branch || 'main' }}</code>
                <span
                  v-if="selectedRepo.default_branch_source === 'manual' && selectedRepo.branch && selectedRepo.branch !== selectedRepo.default_branch"
                  class="muted"
                  style="font-size: 11.5px; margin-left: 6px"
                >
                  （远端默认：<code>{{ selectedRepo.branch }}</code>）
                </span>
              </div>
              <div>
                <span class="muted">分支数量：</span>
                <span class="tabular">
                  <template v-if="isSelectedRemote">
                    远端 {{ selectedRepo.remote_branches?.length || 0 }} 个分支
                  </template>
                  <template v-else>
                    本地 {{ selectedRepo.local_branches?.length || 0 }} · 远端 {{ selectedRepo.remote_branches?.length || 0 }}
                  </template>
                </span>
              </div>
            </div>

            <!-- Bound Tasks (aggregated across all instances of the project) -->
            <div v-if="(selectedGroup?.allBoundTasks.length || 0) > 0" class="row" style="flex-wrap: wrap; gap: 8px">
              <span class="muted" style="font-size: 12px">已关联任务：</span>
              <button
                v-for="bt in selectedGroup?.allBoundTasks || []"
                :key="`${bt.task_id}-${bt.branch_name}`"
                class="task-link-chip"
                @click="emit('open-task', bt.task_id)"
              >
                {{ bt.task_title }} <code>@ {{ bt.branch_name }}</code>
              </button>
            </div>

            <!-- Project-Level Manual Main Branch Setting -->
            <div class="sub-box row" style="flex-wrap: wrap; gap: 8px">
              <span class="muted" style="font-size: 13px; white-space: nowrap">项目主分支：</span>
              <span
                class="badge"
                :style="{
                  color:
                    selectedRepo.default_branch_source === 'manual'
                      ? 'var(--accent-primary)'
                      : undefined,
                }"
              >
                {{ selectedRepo.default_branch_source === 'manual' ? '手动指定' : '自动识别' }}
              </span>
              <select
                v-if="!mainBranchCustomMode"
                :value="mainBranchDraft"
                style="flex: 1; min-width: 180px"
                @change="onMainBranchSelectChange"
              >
                <option v-for="b in mainBranchSuggestions" :key="b" :value="b">{{ b }}</option>
                <option value="__custom__">+ 手动输入其他分支名…</option>
              </select>
              <template v-else>
                <input
                  v-model="mainBranchDraft"
                  placeholder="输入自定义主分支名（如 main / release-1.0）"
                  style="flex: 1; min-width: 180px"
                  @keyup.enter="saveProjectMainBranch(false)"
                />
                <button
                  class="ghost"
                  @click="
                    mainBranchCustomMode = false;
                    mainBranchDraft = selectedRepo.default_branch || selectedRepo.branch || 'main'
                  "
                >
                  返回列表
                </button>
              </template>
              <button
                :disabled="savingMainBranch || !mainBranchDraft.trim()"
                @click="saveProjectMainBranch(false)"
              >
                {{ savingMainBranch ? '保存中…' : '保存主分支' }}
              </button>
              <button
                v-if="selectedRepo.default_branch_source === 'manual'"
                class="ghost"
                :disabled="savingMainBranch"
                @click="saveProjectMainBranch(true)"
              >
                恢复自动
              </button>
            </div>

            <!-- Quick Bind to Task -->
            <div class="sub-box row" style="flex-wrap: wrap; gap: 8px">
              <span class="muted" style="font-size: 13px; white-space: nowrap">绑定到任务：</span>
              <select v-model="bindForm.task_id" style="flex: 2; min-width: 180px">
                <option value="">选择任务…</option>
                <option v-for="t in tasks" :key="t.id" :value="t.id">{{ t.title }}</option>
              </select>
              <input
                v-model="bindForm.branch_name"
                list="repo-bind-branch-options"
                placeholder="分支名（支持模糊联想，默认当前/默认分支）"
                style="flex: 1; min-width: 140px"
              />
              <datalist id="repo-bind-branch-options">
                <option v-for="b in bindBranchSuggestions" :key="b" :value="b" />
              </datalist>
              <button class="primary" :disabled="binding || !bindForm.task_id" @click="bindToTask">
                {{ binding ? '绑定中…' : '绑定分支' }}
              </button>
            </div>
            </template>
          </div>

          <template v-if="detailViewMode === 'code'">
            <div class="card code-browser-card stack" style="gap: 12px">
              <div class="code-browser-toolbar">
                <div class="row" style="gap: 6px; flex-wrap: wrap; align-items: center">
                  <span class="muted" style="font-size: 12px; white-space: nowrap">浏览分支 / 引用</span>
                  <input
                    v-model="codeBrowseRef"
                    list="code-browse-branch-list"
                    class="code-ref-input"
                    placeholder="分支名 / Tag / SHA"
                    @keyup.enter="reloadCodeBrowserForRef"
                  />
                  <datalist id="code-browse-branch-list">
                    <option v-for="b in codeBranchSuggestions" :key="b" :value="b" />
                  </datalist>
                  <button
                    type="button"
                    class="ghost code-sm-btn"
                    :disabled="!!codeTreeLoading['']"
                    @click="reloadCodeBrowserForRef"
                  >
                    {{ codeTreeLoading[''] ? '加载中…' : '切换/刷新' }}
                  </button>
                </div>

                <div v-if="activeCodeFile" class="row" style="gap: 6px; flex-wrap: wrap; align-items: center">
                  <button
                    v-if="isActiveFileMarkdown"
                    type="button"
                    class="ghost code-sm-btn"
                    @click="codeRenderMD = !codeRenderMD"
                  >
                    {{ codeRenderMD ? '源码视图' : '富文本渲染' }}
                  </button>
                  <button
                    v-if="!activeCodeFile.isImage && !activeCodeFile.isBinary"
                    type="button"
                    class="ghost code-sm-btn"
                    @click="copyActiveCodeContent"
                  >
                    {{ copiedCode ? '已复制' : '复制代码' }}
                  </button>
                  <a
                    :href="repoFileAccessURL(selectedRepo.id, activeCodeFile.ref, activeCodeFile.path, false)"
                    target="_blank"
                    rel="noopener noreferrer"
                    class="code-action-link"
                  >
                    新标签打开
                  </a>
                  <a
                    :href="repoFileAccessURL(selectedRepo.id, activeCodeFile.ref, activeCodeFile.path, true)"
                    class="code-action-link"
                  >
                    下载
                  </a>
                </div>
              </div>

              <div v-if="codeTreeError" class="banner error">{{ codeTreeError }}</div>

              <div class="code-browser-split">
                <!-- Left Directory Tree -->
                <div class="code-tree-pane">
                  <input
                    v-model="codeTreeFilter"
                    class="code-tree-filter"
                    placeholder="过滤已展开目录/文件…"
                  />
                  <div v-if="codeTreeLoading[''] && flatCodeTreeRows.length === 0" class="muted" style="padding: 16px 8px; font-size: 12px">
                    正在加载仓库目录…
                  </div>
                  <div v-else-if="flatCodeTreeRows.length === 0" class="muted" style="padding: 16px 8px; font-size: 12px">
                    当前目录为空或无匹配项。
                  </div>
                  <div v-else class="code-tree-list">
                    <button
                      v-for="row in flatCodeTreeRows"
                      :key="row.path"
                      type="button"
                      class="code-tree-row"
                      :class="{
                        'is-dir': row.type === 'dir',
                        'is-active': row.type === 'file' && activeCodeFile?.path === row.path,
                      }"
                      :style="{ paddingLeft: `${8 + row.depth * 14}px` }"
                      :title="row.path"
                      @click="row.type === 'dir' ? toggleCodeTreeDir(row.path) : openCodeFile(row.path)"
                    >
                      <span class="code-tree-caret">
                        <template v-if="row.type === 'dir'">
                          {{ row.loading ? '…' : row.expanded ? '▾' : '▸' }}
                        </template>
                        <template v-else>·</template>
                      </span>
                      <span class="code-tree-name">{{ row.name }}</span>
                    </button>
                  </div>
                </div>

                <!-- Right File Reader -->
                <div class="code-reader-pane">
                  <div v-if="activeCodeFile" class="code-reader-head">
                    <div class="code-breadcrumbs">
                      <button
                        type="button"
                        class="code-crumb"
                        @click="loadCodeTreeDir('')"
                      >
                        {{ selectedRepo.name }}
                      </button>
                      <template v-for="c in codeFileBreadcrumbs" :key="c.path">
                        <span class="muted">/</span>
                        <button
                          v-if="!c.isFile"
                          type="button"
                          class="code-crumb"
                          @click="expandBreadcrumbDir(c.path)"
                        >
                          {{ c.label }}
                        </button>
                        <strong v-else class="code-crumb-file">{{ c.label }}</strong>
                      </template>
                    </div>
                    <span class="muted" style="font-size: 11.5px; white-space: nowrap">
                      <template v-if="!activeCodeFile.isImage && !activeCodeFile.isBinary">
                        {{ activeCodeFile.totalLines }} 行 ·
                      </template>
                      {{ formatBytesShort(activeCodeFile.sizeBytes) }}
                    </span>
                  </div>

                  <div v-if="codeFileLoading" class="muted" style="padding: 40px 16px; text-align: center">
                    正在读取文件内容…
                  </div>
                  <div v-else-if="codeFileError" class="banner error" style="margin: 12px">
                    {{ codeFileError }}
                  </div>
                  <div v-else-if="!activeCodeFile" class="muted" style="padding: 48px 16px; text-align: center; font-size: 13px">
                    从左侧目录树选择文件查看源码、Markdown 文档或图片。
                  </div>
                  <div v-else-if="activeCodeFile.isImage" class="code-image-stage">
                    <img
                      :src="repoFileAccessURL(selectedRepo.id, activeCodeFile.ref, activeCodeFile.path, false)"
                      :alt="activeCodeFile.filename"
                    />
                  </div>
                  <div v-else-if="activeCodeFile.isBinary" class="muted stack" style="padding: 40px 16px; align-items: center; gap: 10px">
                    <span>二进制文件（{{ activeCodeFile.mimeType }} · {{ formatBytesShort(activeCodeFile.sizeBytes) }}），不支持源码预览。</span>
                    <a
                      :href="repoFileAccessURL(selectedRepo.id, activeCodeFile.ref, activeCodeFile.path, true)"
                      class="code-action-link"
                    >
                      下载文件
                    </a>
                  </div>
                  <div
                    v-else-if="isActiveFileMarkdown && codeRenderMD"
                    class="code-md-preview"
                    v-html="renderedCodeMarkdown"
                  ></div>
                  <div v-else class="repo-code-viewer">
                    <div v-if="activeCodeFile.truncated" class="muted code-trunc-bar">
                      文件超过 256KB，仅展示前段内容；完整文件请点击右上角「下载」。
                    </div>
                    <div
                      v-for="(lineText, idx) in activeCodeFile.lines"
                      :key="idx"
                      class="repo-code-line"
                      :class="{ 'is-target': highlightedCodeLine === idx + 1 }"
                    >
                      <button
                        type="button"
                        class="repo-code-no"
                        @click="highlightedCodeLine = highlightedCodeLine === idx + 1 ? 0 : idx + 1"
                      >
                        {{ idx + 1 }}
                      </button>
                      <span class="repo-code-text">{{ lineText || ' ' }}</span>
                    </div>
                  </div>
                </div>
              </div>
            </div>
          </template>

          <template v-else>

          <!-- Branch Operations Workbench (Preview + Confirm) -->
          <div class="card stack" style="gap: 14px">
            <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
              <strong>
                {{ isSelectedRemote ? '远端分支管理（GitLab / GitHub API）' : '分支切换与创建（安全预览确认）' }}
              </strong>
              <span
                v-if="!isSelectedRemote && selectedWorkstation && !selectedWorkstation.online && selectedWorkstation.mode === 'remote_push'"
                class="pill st-warn"
              >
                节点离线：确认后将入队等待 lagrangian-agent 上线执行
              </span>
            </div>

            <div class="ops-grid">
              <!-- Remote Mode: Remote Branch Inventory -->
              <div v-if="isSelectedRemote" class="sub-box stack" style="gap: 10px">
                <strong style="font-size: 14px">
                  远端分支清单 ({{ visibleRemoteBranches.length }}<template v-if="remoteBranchSearchHits !== null"> · 远端搜索</template><template v-else-if="remoteBranchQuery.trim()"> / {{ selectedRepo.remote_branches?.length || 0 }}</template>)
                </strong>
                <div class="muted" style="font-size: 12px">
                  默认按最近更新时间排序；点击任意远端分支可快速填入上方「绑定到任务」输入框。
                </div>
                <div class="row" style="gap: 6px">
                  <input
                    v-model="remoteBranchQuery"
                    placeholder="输入关键词模糊过滤，回车搜远端全量分支…"
                    style="flex: 1"
                    @input="remoteBranchSearchHits = null"
                    @keyup.enter="searchRemoteBranchesLive"
                  />
                  <button
                    type="button"
                    class="ghost"
                    style="white-space: nowrap"
                    :disabled="searchingRemoteBranches || !remoteBranchQuery.trim()"
                    @click="searchRemoteBranchesLive"
                  >
                    {{ searchingRemoteBranches ? '搜索中…' : '搜远端' }}
                  </button>
                  <button
                    v-if="remoteBranchQuery || remoteBranchSearchHits !== null"
                    type="button"
                    class="ghost"
                    style="white-space: nowrap"
                    @click="clearRemoteBranchSearch"
                  >
                    清空
                  </button>
                </div>
                <div class="branch-chip-list">
                  <button
                    v-for="rb in visibleRemoteBranches"
                    :key="rb"
                    type="button"
                    class="branch-chip"
                    :class="{ active: bindForm.branch_name === rb }"
                    @click="bindForm.branch_name = rb"
                  >
                    {{ rb }}
                  </button>
                  <span v-if="!visibleRemoteBranches.length" class="muted" style="font-size: 12px">
                    {{
                      remoteBranchSearchHits !== null
                        ? '远端未匹配到包含该关键词的分支。'
                        : remoteBranchQuery.trim()
                          ? '当前缓存清单无匹配项，可点击「搜远端」按关键词检索全部远端分支。'
                          : '暂无远端分支记录，点击右上角「刷新远端分支 (API)」拉取。'
                    }}
                  </span>
                </div>
              </div>

              <!-- Local / Workstation Mode: Switch Existing Branch -->
              <div v-else class="sub-box stack" style="gap: 10px">
                <strong style="font-size: 14px">切换到已有分支</strong>
                <label class="field">
                  <span>选择本地或远端分支</span>
                  <select v-model="switchTarget">
                    <option value="">选择目标分支…</option>
                    <option v-for="b in allBranchesForSelected" :key="b.value" :value="b.value">
                      {{ b.label }}
                    </option>
                  </select>
                </label>
                <button
                  :disabled="actionBusy || !switchTarget || selectedRepo.dirty"
                  @click="requestPreview('switch_existing')"
                >
                  预览切换命令
                </button>
                <span v-if="selectedRepo.dirty" class="muted" style="font-size: 12px">
                  当前工作区有未提交改动，切换分支已锁定以防丢失修改。
                </span>
              </div>

              <!-- Create New Branch (Both Local/Workstation & Remote API) -->
              <div class="sub-box stack" style="gap: 10px">
                <strong style="font-size: 14px">
                  {{ isSelectedRemote ? '在远端直接创建新分支' : '基于基准分支创建新分支' }}
                </strong>
                <label class="field">
                  <span>基准分支</span>
                  <select v-model="createForm.base_ref">
                    <option value="">选择基准分支…</option>
                    <option v-for="b in baseBranchOptions" :key="b" :value="b">{{ b }}</option>
                  </select>
                </label>
                <label class="field">
                  <span>新分支名称</span>
                  <input v-model="createForm.new_branch" placeholder="例如：feat/workspace-repos" />
                </label>
                <label v-if="!isSelectedRemote" class="row" style="cursor: pointer; font-size: 13px">
                  <input v-model="createForm.push_remote" type="checkbox" style="width: auto" />
                  <span>创建后立即推送到远端（<code>git push -u</code>）</span>
                </label>
                <span v-else class="muted" style="font-size: 12px">
                  确认后将直接调用远端代码托管 API 创建分支，无需本地克隆。
                </span>
                <button
                  class="primary"
                  :disabled="
                    actionBusy ||
                    !createForm.base_ref ||
                    !createForm.new_branch.trim() ||
                    (!isSelectedRemote && selectedRepo.dirty)
                  "
                  @click="requestPreview('create_branch')"
                >
                  {{ isSelectedRemote ? '预览远端创建操作' : '预览创建命令' }}
                </button>
              </div>
            </div>

            <!-- Live / Latest Active Job Output -->
            <div v-if="activeJob" class="sub-box stack" style="gap: 6px">
              <div class="row" style="justify-content: space-between">
                <strong>最近执行：{{ activeJob.description }}</strong>
                <span
                  class="pill"
                  :class="
                    activeJob.status === 'succeeded'
                      ? 'st-ok'
                      : activeJob.status === 'failed' || activeJob.status === 'expired'
                        ? 'st-err'
                        : 'st-run'
                  "
                >
                  {{ jobStatusText(activeJob.status) }}
                </span>
              </div>
              <pre v-if="activeJob.output || activeJob.error_msg" class="code-box">{{ activeJob.output || activeJob.error_msg }}</pre>
            </div>
          </div>

          <!-- Recent Branch Job History -->
          <div v-if="repoJobs.length > 0" class="card stack" style="gap: 10px">
            <strong>最近分支操作记录 ({{ repoJobs.length }})</strong>
            <div v-for="j in repoJobs" :key="j.id" class="job-row stack" style="gap: 4px">
              <div class="row" style="justify-content: space-between; gap: 8px">
                <span>{{ j.description }}</span>
                <div class="row" style="gap: 6px">
                  <span class="muted" style="font-size: 12px">{{ shortTime(j.created_at) }}</span>
                  <span
                    class="pill"
                    :class="
                      j.status === 'succeeded'
                        ? 'st-ok'
                        : j.status === 'failed' || j.status === 'expired'
                          ? 'st-err'
                          : 'st-run'
                    "
                  >
                    {{ jobStatusText(j.status) }}
                  </span>
                </div>
              </div>
              <pre v-if="j.error_msg || j.output" class="code-box" style="max-height: 120px">{{ j.error_msg || j.output }}</pre>
            </div>
          </div>
          </template>
        </template>

        <div v-else class="card muted stack" style="padding: 48px 20px; text-align: center; align-items: center; gap: 12px">
          <span>请从左侧选择一个项目查看详情，或前往「接入与设置 → 代码与仓库」添加仓库来源。</span>
          <button @click="emit('open-settings')">管理代码与来源 →</button>
        </div>
      </section>
    </div>

    <!-- Sub-Tab 2: CodeHost MR / PR Management -->
    <section v-else class="card stack" style="gap: 14px">
      <div v-if="codeHostConns.length === 0" class="stack" style="align-items: center; padding: 36px 12px; gap: 10px">
        <p class="muted" style="margin: 0">尚未配置已启用的 GitLab / GitHub 连接实例。</p>
        <button class="primary" @click="emit('open-settings')">
          前往「接入与设置 → 代码与仓库」添加连接
        </button>
      </div>

      <template v-else>
        <div class="mr-filter-grid">
          <label class="field">
            <span>代码托管实例</span>
            <select v-model="selectedCodeHostId">
              <option v-for="c in codeHostConns" :key="c.id" :value="c.id">
                [{{ c.driver }}] {{ c.name }} ({{ c.base_url }})
              </option>
            </select>
          </label>
          <label class="field">
            <span>仓库路径（可选，如 owner/repo 或 group/repo）</span>
            <input
              v-model="mrFilter.project"
              list="codehost-projects-datalist"
              placeholder="留空查与我相关的全部 MR / PR"
              @keyup.enter="queryCodeHostMRs"
            />
            <datalist id="codehost-projects-datalist">
              <option
                v-for="p in suggestedProjects"
                :key="p.id"
                :value="p.path_with_namespace"
              />
            </datalist>
          </label>
          <label class="field">
            <span>范围 / 状态</span>
            <div class="row" style="gap: 6px">
              <select v-model="mrFilter.scope" style="flex: 1">
                <option value="all">全部范围</option>
                <option value="assigned_to_me">指派给我</option>
                <option value="created_by_me">由我创建</option>
              </select>
              <select v-model="mrFilter.state" style="flex: 1">
                <option value="opened">opened / open</option>
                <option value="merged">merged</option>
                <option value="closed">closed</option>
                <option value="all">all</option>
              </select>
            </div>
          </label>
          <label class="field">
            <span>关键词</span>
            <input
              v-model="mrFilter.q"
              placeholder="搜索 MR / PR 标题…"
              @keyup.enter="queryCodeHostMRs"
            />
          </label>
        </div>

        <div class="row" style="justify-content: flex-end; gap: 8px; flex-shrink: 0">
          <button class="ghost" @click="loadSuggestedProjects">载入仓库建议</button>
          <button class="primary" :disabled="mrLoading" @click="queryCodeHostMRs">
            {{ mrLoading ? '查询中…' : '查询 MR / PR' }}
          </button>
        </div>

        <div class="mr-list-scroll stack" style="gap: 10px">
        <div v-if="mergeRequests.length === 0" class="muted" style="text-align: center; padding: 28px 0">
          暂无 MR / PR 结果，请调整筛选条件后点击「查询 MR / PR」。
        </div>

        <div v-for="mr in mergeRequests" :key="mr.id" class="mr-card stack" style="gap: 10px">
          <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
            <div class="row" style="flex-wrap: wrap; gap: 8px">
              <a
                v-if="mr.web_url"
                :href="mr.web_url"
                target="_blank"
                rel="noopener"
                class="remote-key"
              >
                {{ mr.id.includes('#') || mr.id.includes('!') ? mr.id : `!${mr.id}` }}
              </a>
              <code v-else>{{ mr.id.includes('#') || mr.id.includes('!') ? mr.id : `!${mr.id}` }}</code>
              <strong>{{ mr.title }}</strong>
            </div>
            <div class="row" style="gap: 6px; flex-wrap: wrap">
              <span class="badge">{{ mr.state }}</span>
              <span v-if="mr.source_branch || mr.target_branch" class="badge">
                <code>{{ mr.source_branch }}</code> → <code>{{ mr.target_branch }}</code>
              </span>
            </div>
          </div>

          <div class="row" style="justify-content: flex-end; flex-wrap: wrap; gap: 8px">
            <select v-model="mrLinkTaskMap[`mr:${mr.id}`]" style="width: 240px">
              <option value="" disabled>选择目标任务…</option>
              <option v-for="t in tasks" :key="t.id" :value="t.id">{{ t.title }}</option>
            </select>
            <button class="primary" :disabled="!tasks.length" @click="linkMR(mr)">
              关联到任务
            </button>
          </div>
        </div>
        </div>
      </template>
    </section>

    <!-- Centered Branch Action Preview & Confirmation Modal -->
    <div
      v-if="previewJob"
      class="preview-modal-backdrop"
      @click.self="!actionBusy && (previewJob = null)"
    >
      <div class="preview-modal card stack" style="gap: 14px">
        <div class="row" style="justify-content: space-between; align-items: flex-start; gap: 12px">
          <div class="stack" style="gap: 4px">
            <strong style="font-size: 15px">确认执行：{{ previewJob.description }}</strong>
            <span class="muted" style="font-size: 12px">
              目标：{{ previewJob.workstation_name || previewJob.workstation_id }}
            </span>
          </div>
          <button
            type="button"
            class="ghost"
            style="padding: 2px 8px"
            :disabled="actionBusy"
            @click="previewJob = null"
          >
            关闭
          </button>
        </div>
        <pre class="code-box">{{ previewJob.commands.join('\n') }}</pre>
        <div class="row" style="justify-content: flex-end; gap: 8px">
          <button type="button" class="ghost" :disabled="actionBusy" @click="previewJob = null">
            取消
          </button>
          <button type="button" class="primary" :disabled="actionBusy" @click="confirmExecutePreview">
            {{ actionBusy ? '执行中…' : '确认执行' }}
          </button>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.repos-shell {
  display: flex;
  flex-direction: column;
  gap: 14px;
  height: calc(100vh - 98px);
}
.repos-top-bar {
  flex-shrink: 0;
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 10px;
  padding: 10px 16px;
  border: 1px solid var(--hairline);
}
.repos-seg-tabs {
  display: inline-flex;
  gap: 4px;
}
.repos-seg-btn {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 5px 11px;
  font-size: 13px;
  font-weight: 500;
  color: var(--text-secondary);
  background: transparent;
  border: none;
  border-radius: 7px;
  cursor: pointer;
}
.repos-seg-btn:hover {
  background: var(--bg-subtle);
  color: var(--text-primary);
}
.repos-seg-btn.active {
  background: var(--bg-active);
  color: var(--accent-primary);
  font-weight: 600;
}
.repos-seg-count {
  font-size: 11px;
  padding: 1px 6px;
  border-radius: 999px;
  background: var(--bg-subtle);
  color: var(--text-muted);
  font-variant-numeric: tabular-nums;
}
.repos-seg-btn.active .repos-seg-count {
  background: color-mix(in srgb, var(--accent-primary) 18%, transparent);
  color: var(--accent-primary);
}
.repos-layout {
  flex: 1;
  min-height: 0;
  display: grid;
  grid-template-columns: 340px minmax(0, 1fr);
  gap: 16px;
  align-items: stretch;
}
.list-col {
  height: 100%;
  min-height: 0;
  overflow: hidden;
  display: flex;
  flex-direction: column;
  gap: 10px;
  border: 1px solid var(--hairline);
}
.detail-col {
  min-width: 0;
  height: 100%;
  min-height: 0;
  overflow-y: auto;
  overflow-x: hidden;
  padding-right: 2px;
}
.detail-col > .card {
  border: 1px solid var(--hairline);
}
.repos-shell > section.card {
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
  overflow: hidden;
  border: 1px solid var(--hairline);
}
.mr-list-scroll {
  flex: 1;
  min-height: 0;
  overflow-y: auto;
  overflow-x: hidden;
  padding-right: 2px;
}
.repo-list {
  flex: 1;
  min-height: 0;
  overflow-y: auto;
  overflow-x: hidden;
  display: flex;
  flex-direction: column;
  gap: 4px;
  padding-right: 2px;
}
.repo-item {
  border-bottom: 1px solid var(--hairline);
  border-radius: 8px;
  padding: 10px 12px;
  cursor: pointer;
  display: flex;
  flex-direction: column;
  gap: 5px;
  transition: background 0.14s ease;
}
.repo-item:hover {
  background: var(--bg-subtle);
}
.repo-item.selected {
  background: var(--bg-active);
}
.repo-name {
  font-size: 14px;
  font-weight: 600;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.branch-pill {
  max-width: 170px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  font-size: 12px;
}
.mono-ellipsis {
  font-family: var(--font-mono);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.ops-grid,
.meta-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 12px;
}
.mr-filter-grid {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: 10px;
}
.meta-grid {
  font-size: 13px;
  padding: 12px 14px;
  border-radius: 8px;
  background: var(--bg-surface);
}
.instance-switcher {
  padding: 10px 12px;
  border-radius: 8px;
  background: var(--bg-surface);
}
.instance-tab {
  display: inline-flex;
  align-items: center;
  gap: 7px;
  padding: 6px 11px;
  border-radius: 8px;
  background: var(--bg-elevated);
  border: 1px solid var(--hairline);
  color: var(--text-secondary);
  font-size: 12.5px;
  cursor: pointer;
}
.instance-tab:hover {
  border-color: var(--hairline-strong);
  color: var(--text-primary);
}
.instance-tab.active {
  background: var(--bg-active);
  border-color: var(--accent-primary);
  color: var(--text-primary);
  font-weight: 500;
}
.sub-box {
  padding: 14px 16px;
  border-radius: 10px;
  background: var(--bg-surface);
}
.mr-card {
  border-bottom: 1px solid var(--hairline);
  border-radius: 8px;
  padding: 14px 16px;
  background: var(--bg-surface);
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
.preview-modal-backdrop {
  position: fixed;
  inset: 0;
  z-index: 120;
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 20px;
  background: rgba(15, 23, 42, 0.42);
  backdrop-filter: blur(2px);
}
.preview-modal {
  width: min(640px, 100%);
  max-height: 80vh;
  overflow: auto;
  padding: 18px 20px;
  border-radius: 12px;
  background: var(--bg-panel);
  border: 1px solid var(--hairline-strong);
  box-shadow: 0 20px 50px rgba(0, 0, 0, 0.24);
}
.field {
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.field > span {
  font-size: 13px;
  color: var(--text-secondary);
}
.code-box {
  margin: 0;
  padding: 10px 12px;
  border-radius: 8px;
  background: var(--bg-code);
  color: var(--text-code);
  border: 1px solid var(--hairline);
  font-size: 12.5px;
  line-height: 1.5;
  overflow-x: auto;
  white-space: pre-wrap;
  word-break: break-all;
}
.branch-chip-list {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  max-height: 170px;
  overflow-y: auto;
}
.branch-chip {
  padding: 4px 10px;
  border-radius: 6px;
  font-size: 12px;
  font-family: var(--font-mono);
  background: var(--bg-elevated);
  color: var(--text-primary);
}
.branch-chip.active {
  background: var(--bg-active-strong);
  color: var(--accent-primary);
}
.btn-link {
  display: inline-flex;
  align-items: center;
  padding: 6px 12px;
  border-radius: 8px;
  font-size: 13px;
  background: var(--bg-surface);
  color: var(--accent-link);
  text-decoration: none;
}
.btn-link:hover {
  background: var(--bg-subtle);
}
.task-link-chip {
  padding: 4px 10px;
  border-radius: 6px;
  background: var(--bg-active);
  color: var(--accent-link);
  font-size: 12.5px;
}
.task-link-chip:hover {
  background: var(--bg-active-strong);
}
.job-row {
  padding-top: 10px;
  border-top: 1px solid var(--hairline);
  font-size: 13px;
}
.pill {
  padding: 2px 8px;
  border-radius: 999px;
  font-size: 11.5px;
  font-weight: 500;
  white-space: nowrap;
}
.st-ok {
  background: var(--ok-bg);
  color: var(--accent-emerald);
}
.st-warn {
  background: var(--warn-bg);
  color: var(--warn-text);
}
.st-err {
  background: var(--error-bg);
  color: var(--accent-rose);
}
.st-run {
  background: var(--bg-active-strong);
  color: var(--accent-primary);
}
.st-remote {
  background: rgba(139, 92, 246, 0.14);
  color: var(--accent-purple, #8b5cf6);
}
.detail-mode-switch {
  display: inline-flex;
  border-radius: 8px;
  overflow: hidden;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
}
.detail-mode-switch button {
  border: none;
  border-radius: 0;
  padding: 5px 12px;
  font-size: 12.5px;
  background: transparent;
  color: var(--text-secondary);
}
.detail-mode-switch button.active {
  background: var(--bg-active-strong);
  color: var(--text-primary);
  font-weight: 600;
}
.code-browser-toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  flex-wrap: wrap;
  padding-bottom: 10px;
  border-bottom: 1px solid var(--hairline);
}
.code-ref-input {
  width: 210px;
  padding: 5px 9px;
  font-size: 12.5px;
  font-family: var(--font-mono);
}
.code-sm-btn {
  padding: 4px 10px;
  font-size: 12px;
}
.code-action-link {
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
.code-action-link:hover {
  background: var(--bg-hover);
}
.code-browser-split {
  display: grid;
  grid-template-columns: 248px minmax(0, 1fr);
  gap: 12px;
  align-items: start;
}
.code-tree-pane {
  display: flex;
  flex-direction: column;
  gap: 8px;
  border: 1px solid var(--hairline);
  border-radius: 8px;
  background: var(--bg-surface);
  padding: 8px;
  height: calc(100vh - 340px);
  min-height: 360px;
  overflow: hidden;
}
.code-tree-filter {
  width: 100%;
  padding: 5px 8px;
  font-size: 12px;
}
.code-tree-list {
  overflow-y: auto;
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.code-tree-row {
  display: flex;
  align-items: center;
  justify-content: flex-start;
  width: 100%;
  gap: 6px;
  padding: 4px 8px;
  border: none;
  border-radius: 6px;
  background: transparent;
  color: var(--text-secondary);
  font-size: 12.5px;
  font-weight: 400;
  text-align: left;
  cursor: pointer;
}
.code-tree-row.is-dir {
  color: var(--text-primary);
  font-weight: 500;
}
.code-tree-row:hover {
  background: var(--bg-subtle);
  color: var(--text-primary);
}
.code-tree-row.is-active {
  background: var(--bg-active);
  color: var(--accent-primary);
  font-weight: 600;
}
.code-tree-caret {
  width: 12px;
  flex-shrink: 0;
  text-align: center;
  font-size: 11px;
  color: var(--text-muted);
}
.code-tree-name {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  min-width: 0;
}
.code-reader-pane {
  border: 1px solid var(--hairline);
  border-radius: 8px;
  background: var(--bg-code);
  overflow: hidden;
  min-width: 0;
  display: flex;
  flex-direction: column;
  height: calc(100vh - 340px);
  min-height: 360px;
}
.code-reader-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  padding: 8px 12px;
  background: var(--bg-surface);
  border-bottom: 1px solid var(--hairline);
}
.code-breadcrumbs {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 4px;
  font-size: 12px;
  font-family: var(--font-mono);
  min-width: 0;
}
.code-crumb {
  background: transparent;
  border: none;
  padding: 1px 4px;
  font-size: 12px;
  color: var(--accent-link);
}
.code-crumb:hover {
  background: var(--bg-subtle);
}
.code-crumb-file {
  font-size: 12px;
  color: var(--text-primary);
}
.repo-code-viewer {
  overflow: auto;
  font-family: var(--font-mono);
  font-size: 12px;
  line-height: 1.58;
  padding: 8px 0;
  flex: 1 1 auto;
}
.code-trunc-bar {
  padding: 6px 12px;
  font-size: 11.5px;
  border-bottom: 1px solid var(--hairline);
}
.repo-code-line {
  display: grid;
  grid-template-columns: 54px minmax(0, 1fr);
  padding-right: 12px;
}
.repo-code-line.is-target {
  background: var(--bg-active-strong);
}
.repo-code-no {
  display: block;
  width: 100%;
  background: transparent;
  border: none;
  border-radius: 0;
  padding: 0 12px 0 0;
  text-align: right;
  font-family: var(--font-mono);
  font-size: 12px;
  color: var(--text-muted);
  cursor: pointer;
  user-select: none;
}
.repo-code-no:hover {
  background: transparent;
  color: var(--accent-primary);
}
.repo-code-text {
  white-space: pre-wrap;
  word-break: break-all;
  color: var(--text-code);
}
.code-image-stage {
  padding: 20px;
  display: flex;
  align-items: center;
  justify-content: center;
  overflow: auto;
}
.code-image-stage img {
  max-width: 100%;
  max-height: 540px;
  border-radius: 6px;
}
.code-md-preview {
  padding: 16px 20px;
  overflow: auto;
  background: var(--bg-panel);
  color: var(--prose-body);
  font-size: 13.5px;
  line-height: 1.65;
}
@media (max-width: 960px) {
  .repos-shell {
    height: auto;
  }
  .repos-layout,
  .ops-grid,
  .meta-grid,
  .mr-filter-grid,
  .code-browser-split {
    grid-template-columns: 1fr;
  }
  .list-col,
  .detail-col,
  .repos-shell > section.card,
  .mr-list-scroll {
    height: auto;
    overflow: visible;
  }
  .code-tree-pane,
  .code-reader-pane {
    height: auto;
    max-height: 520px;
  }
}
</style>
