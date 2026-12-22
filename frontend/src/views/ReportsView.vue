<script setup lang="ts">
/**
 * 工作报告模板、异步生成任务与历史快照审阅视图（ReportsView）。
 *
 * 架构职责边界：
 * - 工作报告模板（`ReportConfig`）负责统计周期、多源证据采集、事实核验与唯一定时 Cron 计划；
 * - 推送解耦：模板侧不再维护直推角色（提交时固定清空 `bot_role`），由机器人侧通过 `event_kind: 'report'` 订阅定时产出，
 *   并在事实核验不通过时自动阻断投递，直到人工审阅微调或确认放行；
 * - 轮询策略：有进行中生成任务时按 1.5s 高频轮询并驱动 1s 耗时读秒，空闲时降频至 10s，组件卸载时完整清理定时器。
 */
import { computed, onMounted, onUnmounted, reactive, ref, watch } from 'vue'
import DOMPurify from 'dompurify'
import { marked } from 'marked'
import { api } from '../api/client'
import FloatingToast from '../components/FloatingToast.vue'
import SchedulePicker from '../components/SchedulePicker.vue'
import { describeCronExpr } from '../utils/schedule'
import type {
  BotInstance,
  BotRoute,
  LLMProfile,
  ReportConfig,
  ReportGenerationJob,
  ReportGenerationStep,
  ReportPeriodRule,
  ReportSnapshot,
  Task,
} from '../types/models'

const emit = defineEmits<{
  (e: 'changed'): void
  (e: 'open-settings'): void
}>()

const SOURCE_OPTIONS = [
  { key: 'tasks', label: '任务台账与进展' },
  { key: 'commits', label: 'Git 提交记录' },
  { key: 'remote_links', label: '外部工单与 MR' },
  { key: 'agent_threads', label: 'Agent 对话线索' },
  { key: 'knowledge', label: '知识库文档更新' },
]

const WEEKDAY_OPTIONS = [
  { value: 1, label: '周一' },
  { value: 2, label: '周二' },
  { value: 3, label: '周三' },
  { value: 4, label: '周四' },
  { value: 5, label: '周五' },
  { value: 6, label: '周六' },
  { value: 7, label: '周日' },
]

const ROLLING_PRESETS = [7, 14, 30, 90]

function formatLocalDate(d: Date): string {
  const y = d.getFullYear()
  const m = String(d.getMonth() + 1).padStart(2, '0')
  const day = String(d.getDate()).padStart(2, '0')
  return `${y}-${m}-${day}`
}

function addDays(base: Date, delta: number): Date {
  const d = new Date(base.getFullYear(), base.getMonth(), base.getDate())
  d.setDate(d.getDate() + delta)
  return d
}

function isoWeekday(d: Date): number {
  const wd = d.getDay()
  return wd === 0 ? 7 : wd
}

/** 按模板周期规则（日报 / 周报 / 滚动近 N 天 / 自然周期及星期区间）在本地时区推算统计起止日期，供表单实时预览与手动生成预填。 */
function resolvePeriodPreview(periodType: string, rule?: ReportPeriodRule | null, refDate = new Date()): { start: string; end: string } {
  const ref = new Date(refDate.getFullYear(), refDate.getMonth(), refDate.getDate())
  const endStr = formatLocalDate(ref)
  if (periodType === 'weekly') {
    return { start: formatLocalDate(addDays(ref, -6)), end: endStr }
  }
  if (periodType === 'custom' && rule) {
    if (rule.mode === 'rolling_days') {
      const days = Math.min(365, Math.max(1, Number(rule.days) || 7))
      return { start: formatLocalDate(addDays(ref, -(days - 1))), end: endStr }
    }
    if (rule.mode === 'natural') {
      const thisMon = addDays(ref, -(isoWeekday(ref) - 1))
      switch (rule.preset) {
        case 'this_week':
          return { start: formatLocalDate(thisMon), end: endStr }
        case 'last_week':
          return { start: formatLocalDate(addDays(thisMon, -7)), end: formatLocalDate(addDays(thisMon, -1)) }
        case 'this_month':
          return { start: formatLocalDate(new Date(ref.getFullYear(), ref.getMonth(), 1)), end: endStr }
        case 'last_month': {
          const lastPrev = new Date(ref.getFullYear(), ref.getMonth(), 0)
          const firstPrev = new Date(lastPrev.getFullYear(), lastPrev.getMonth(), 1)
          return { start: formatLocalDate(firstPrev), end: formatLocalDate(lastPrev) }
        }
        case 'weekday_range': {
          const startWD = rule.start_weekday && rule.start_weekday >= 1 && rule.start_weekday <= 7 ? rule.start_weekday : 1
          const endWD = rule.end_weekday && rule.end_weekday >= 1 && rule.end_weekday <= 7 ? rule.end_weekday : 0
          let targetEnd = ref
          if (endWD >= 1) {
            const diff = (isoWeekday(ref) - endWD + 7) % 7
            targetEnd = addDays(ref, -diff)
          }
          const diffStart = (isoWeekday(targetEnd) - startWD + 7) % 7
          const targetStart = addDays(targetEnd, -diffStart)
          return { start: formatLocalDate(targetStart), end: formatLocalDate(targetEnd) }
        }
      }
    }
  }
  return { start: endStr, end: endStr }
}

function describePeriod(periodType: string, rule?: ReportPeriodRule | null): string {
  if (periodType === 'daily') return '日报（当天）'
  if (periodType === 'weekly') return '周报（近 7 天）'
  if (periodType === 'custom' && rule) {
    if (rule.mode === 'rolling_days') {
      const days = Math.min(365, Math.max(1, Number(rule.days) || 7))
      return `近 ${days} 天`
    }
    if (rule.mode === 'natural') {
      const wdName = (n?: number) => WEEKDAY_OPTIONS.find((w) => w.value === n)?.label || '周一'
      switch (rule.preset) {
        case 'this_week':
          return '本周一至今'
        case 'last_week':
          return '上周完整周'
        case 'this_month':
          return '本月至今'
        case 'last_month':
          return '上月完整月'
        case 'weekday_range':
          return `${wdName(rule.start_weekday)}~${rule.end_weekday ? wdName(rule.end_weekday) : '触发当天'}`
      }
    }
  }
  return '自定义区间'
}

const configs = ref<ReportConfig[]>([])
const snapshots = ref<ReportSnapshot[]>([])
const reportJobs = ref<ReportGenerationJob[]>([])
const dismissedJobIds = ref<Record<string, boolean>>({})
const trackedRunningIds = ref<Record<string, boolean>>({})
const cancelingJobId = ref('')
const nowTick = ref(Date.now())
const llmProfiles = ref<LLMProfile[]>([])
const bots = ref<BotInstance[]>([])
const botRoutes = ref<BotRoute[]>([])
const selectedSnapshot = ref<ReportSnapshot | null>(null)
const leftTab = ref<'snapshots' | 'templates'>('snapshots')
const showGenerateBox = ref(false)
const snapshotQuery = ref('')
const snapshotConfigFilter = ref('')
const showDispatchMenu = ref(false)
const showReportMoreMenu = ref(false)
const reportScrollRef = ref<HTMLElement | null>(null)
const activeHeadingId = ref('')
const showCreateConfig = ref(false)
const editingConfigId = ref('')
const generating = ref(false)
const dispatching = ref(false)
const msg = ref('')
const errMsg = ref('')

function closeReportMenus() {
  showDispatchMenu.value = false
  showReportMoreMenu.value = false
}

const filteredSnapshots = computed(() => {
  const q = snapshotQuery.value.trim().toLowerCase()
  const cid = snapshotConfigFilter.value.trim()
  return snapshots.value.filter((sn) => {
    if (cid && (sn.config_id || '') !== cid) return false
    if (!q) return true
    return (
      (sn.title || '').toLowerCase().includes(q) ||
      (sn.period_start || '').toLowerCase().includes(q) ||
      (sn.period_end || '').toLowerCase().includes(q) ||
      (sn.llm_model || '').toLowerCase().includes(q)
    )
  })
})

function quickOpenGenerateForConfig(c: ReportConfig) {
  genForm.config_id = c.id
  const p = resolvePeriodPreview(c.period_type, c.period_rule)
  genForm.period_start = p.start
  genForm.period_end = p.end
  leftTab.value = 'snapshots'
  showGenerateBox.value = true
}

function dispatchToTarget(botId: string) {
  dispatchTarget.bot_id = botId
  showDispatchMenu.value = false
  dispatchSelected()
}

// 双定时器：pollTimer 采用动态退避轮询后台生成任务，tickTimer 仅在存在运行中任务时刷新页面耗时读秒
let pollTimer: ReturnType<typeof setTimeout> | null = null
let tickTimer: ReturnType<typeof setInterval> | null = null

const runningJobs = computed(() => reportJobs.value.filter((j) => j.status === 'running'))

/** 可见任务条：始终展示运行中任务，以及本会话内曾跟踪过运行态且未被用户手动关闭的已结束任务。 */
const visibleJobs = computed(() => {
  const out: ReportGenerationJob[] = []
  for (const j of reportJobs.value) {
    if (j.status === 'running') {
      out.push(j)
    } else if (!dismissedJobIds.value[j.id] && trackedRunningIds.value[j.id]) {
      out.push(j)
    }
  }
  return out
})

function triggerLabel(t: string): string {
  if (t === 'cron') return '定时 Cron'
  if (t === 'bot') return '机器人'
  if (t === 'api') return 'API'
  return '手动'
}

function jobStatusLabel(s: string): string {
  if (s === 'running') return '生成中'
  if (s === 'completed') return '已完成'
  if (s === 'fallback') return '模板回退'
  if (s === 'canceled') return '已取消'
  if (s === 'failed') return '失败'
  return s
}

function stepGlyph(s: ReportGenerationStep['status']): string {
  if (s === 'done') return '✓'
  if (s === 'running') return '●'
  if (s === 'failed') return '✕'
  if (s === 'canceled') return '⊘'
  if (s === 'skipped') return '–'
  return '○'
}

function formatDurationMs(ms?: number): string {
  if (!ms || ms < 0) return ''
  if (ms < 1000) return `${ms}ms`
  return `${(ms / 1000).toFixed(1)}s`
}

function formatElapsed(job: ReportGenerationJob): string {
  const start = Date.parse(job.started_at)
  if (!Number.isFinite(start)) return ''
  const end = job.finished_at ? Date.parse(job.finished_at) : nowTick.value
  const sec = Math.max(0, Math.floor((end - start) / 1000))
  if (sec < 60) return `${sec}s`
  const m = Math.floor(sec / 60)
  const s = sec % 60
  return `${m}m ${s}s`
}

function dismissJob(id: string) {
  dismissedJobIds.value = { ...dismissedJobIds.value, [id]: true }
}

function selectSnapshotById(snapId?: string) {
  if (!snapId) return
  const found = snapshots.value.find((s) => s.id === snapId)
  if (found) selectedSnapshot.value = found
}

const todayStr = formatLocalDate(new Date())
const genForm = reactive({
  config_id: '',
  period_start: todayStr,
  period_end: todayStr,
  dispatch_bot_role: '',
})

const dispatchTarget = reactive({
  bot_id: '',
  role: 'report',
})

const allTasks = ref<Task[]>([])

const configForm = reactive({
  name: '',
  period_type: 'daily',
  period_mode: 'rolling_days' as 'rolling_days' | 'natural',
  period_days: 14,
  period_preset: 'this_week' as 'this_week' | 'last_week' | 'this_month' | 'last_month' | 'weekday_range',
  period_start_weekday: 1,
  period_end_weekday: 6,
  sources: ['tasks', 'commits', 'remote_links', 'agent_threads'] as string[],
  exclude_task_ids: [] as string[],
  exclude_tags_text: '',
  template: '',
  llm_profile_id: '',
  verify_facts: true,
  cron_expr: '',
  bot_role: '',
})

/** 筛选订阅了指定报告模板的启用中机器人路由（规则未限定 `report_config_id(s)` 时视为订阅全部模板）。 */
function subscribedRoutesForConfig(configId: string): BotRoute[] {
  const id = (configId || '').trim()
  return botRoutes.value.filter((r) => {
    if (!r.enabled || r.event_kind !== 'report') return false
    const raw = [r.filter?.report_config_ids || '', r.filter?.report_config_id || '']
      .join(',')
      .split(',')
      .map((s) => s.trim())
      .filter(Boolean)
    if (raw.length === 0) return true
    return id !== '' && raw.includes(id)
  })
}

function routeBotTargetLabel(r: BotRoute): string {
  if (r.bot_id) {
    const found = bots.value.find((b) => b.id === r.bot_id)
    return found ? found.name : r.bot_id
  }
  return '按职责匹配机器人'
}

function buildCurrentPeriodRule(): ReportPeriodRule | null {
  if (configForm.period_type !== 'custom') return null
  if (configForm.period_mode === 'rolling_days') {
    return {
      mode: 'rolling_days',
      days: Math.min(365, Math.max(1, Number(configForm.period_days) || 7)),
    }
  }
  if (configForm.period_preset === 'weekday_range') {
    return {
      mode: 'natural',
      preset: 'weekday_range',
      start_weekday: configForm.period_start_weekday,
      end_weekday: configForm.period_end_weekday,
    }
  }
  return {
    mode: 'natural',
    preset: configForm.period_preset,
  }
}

const customPeriodPreview = computed(() =>
  resolvePeriodPreview(configForm.period_type, buildCurrentPeriodRule()),
)

watch(
  () => genForm.config_id,
  (cid) => {
    const c = configs.value.find((item) => item.id === cid)
    if (!c) return
    const p = resolvePeriodPreview(c.period_type, c.period_rule)
    genForm.period_start = p.start
    genForm.period_end = p.end
  },
)

interface ReportHeading {
  id: string
  level: number
  text: string
}

/** 净化并渲染当前选中快照的 Markdown 正文，同时为 h1~h3 注入锚点 ID 以驱动右侧大纲导航。 */
const renderedReport = computed<{ html: string; headings: ReportHeading[] }>(() => {
  const md = selectedSnapshot.value?.rendered_md || ''
  if (!md) return { html: '', headings: [] }
  const clean = DOMPurify.sanitize(marked.parse(md, { async: false }) as string)
  const headings: ReportHeading[] = []
  let idx = 0
  const withIds = clean.replace(/<h([1-3])([^>]*)>([\s\S]*?)<\/h\1>/gi, (_m, lvlRaw, attrs, inner) => {
    const level = Number(lvlRaw) || 2
    const plain = String(inner).replace(/<[^>]+>/g, '').trim()
    const id = `rep-h-${idx++}`
    if (plain) {
      headings.push({ id, level, text: plain })
    }
    return `<h${level}${attrs} id="${id}">${inner}</h${level}>`
  })
  return { html: withIds, headings }
})

const renderedHTML = computed(() => renderedReport.value.html)
const reportHeadings = computed(() => renderedReport.value.headings)

function scrollToHeading(id: string) {
  activeHeadingId.value = id
  const container = reportScrollRef.value
  if (!container) return
  const target = container.querySelector<HTMLElement>(`#${id}`)
  if (!target) return
  const top = target.offsetTop - 16
  container.scrollTo({ top: Math.max(0, top), behavior: 'smooth' })
}

function onReportScroll() {
  const container = reportScrollRef.value
  if (!container || reportHeadings.value.length === 0) return
  const scrollTop = container.scrollTop + 40
  let current = reportHeadings.value[0]?.id || ''
  for (const h of reportHeadings.value) {
    const el = container.querySelector<HTMLElement>(`#${h.id}`)
    if (el && el.offsetTop <= scrollTop) {
      current = h.id
    }
  }
  activeHeadingId.value = current
}

function onReportKeydown(ev: KeyboardEvent) {
  if (ev.key === 'Escape') {
    closeReportMenus()
  }
}

onMounted(() => {
  window.addEventListener('click', closeReportMenus)
  window.addEventListener('keydown', onReportKeydown)
  loadAll()
  tickTimer = setInterval(() => {
    if (runningJobs.value.length > 0) {
      nowTick.value = Date.now()
    }
  }, 1000)
})

onUnmounted(() => {
  window.removeEventListener('click', closeReportMenus)
  window.removeEventListener('keydown', onReportKeydown)
  if (pollTimer) {
    clearTimeout(pollTimer)
    pollTimer = null
  }
  if (tickTimer) {
    clearInterval(tickTimer)
    tickTimer = null
  }
})

/** 自适应轮询调度：存在运行中报告任务时 1.5s 轮询以实时展现阶段进度，空闲时降至 10s 探测 Cron/机器人触发的新任务。 */
function scheduleNextPoll() {
  if (pollTimer) {
    clearTimeout(pollTimer)
    pollTimer = null
  }
  const interval = runningJobs.value.length > 0 ? 1500 : 10000
  pollTimer = setTimeout(pollReportJobs, interval)
}

/** 轮询后台生成任务并在检测到运行中任务刚完成（`completed` / `fallback`）时自动刷新快照列表并选中新产物。 */
async function pollReportJobs() {
  try {
    const prevRunning = new Set(runningJobs.value.map((j) => j.id))
    const res = await api.listReportJobs(15)
    const jobs = res.jobs || []
    reportJobs.value = jobs

    let newlyFinishedSnapId = ''
    for (const j of jobs) {
      if (j.status === 'running') {
        trackedRunningIds.value = { ...trackedRunningIds.value, [j.id]: true }
      } else if (prevRunning.has(j.id)) {
        trackedRunningIds.value = { ...trackedRunningIds.value, [j.id]: true }
        if ((j.status === 'completed' || j.status === 'fallback') && j.snapshot_id) {
          newlyFinishedSnapId = j.snapshot_id
        }
      }
    }

    if (newlyFinishedSnapId) {
      const snapRes = await api.listReportSnapshots('', 30)
      snapshots.value = snapRes.snapshots || []
      selectSnapshotById(newlyFinishedSnapId)
      emit('changed')
    }
  } catch {
    // 后台轮询瞬态失败不弹出错误，等待下一周期重试
  } finally {
    scheduleNextPoll()
  }
}

async function loadAll() {
  try {
    const [cfgRes, snapRes, llmRes, botRes, routeRes, jobRes, taskRes] = await Promise.all([
      api.listReportConfigs(),
      api.listReportSnapshots('', 30),
      api.listLLMProfiles().catch(() => ({ profiles: [] as LLMProfile[] })),
      api.listBots().catch(() => ({ bots: [] as BotInstance[] })),
      api.listBotRoutes().catch(() => ({ routes: [] as BotRoute[] })),
      api.listReportJobs(15).catch(() => ({ jobs: [] as ReportGenerationJob[] })),
      api.listTasks({ include_archived: false }).catch(() => ({ tasks: [] as Task[] })),
    ])
    configs.value = cfgRes.configs || []
    snapshots.value = snapRes.snapshots || []
    llmProfiles.value = llmRes.profiles || []
    bots.value = botRes.bots || []
    botRoutes.value = routeRes.routes || []
    reportJobs.value = jobRes.jobs || []
    allTasks.value = taskRes.tasks || []
    for (const j of reportJobs.value) {
      if (j.status === 'running') {
        trackedRunningIds.value = { ...trackedRunningIds.value, [j.id]: true }
      }
    }
    if (!genForm.config_id && configs.value.length > 0) {
      genForm.config_id = configs.value[0].id
    }
    if (!selectedSnapshot.value && snapshots.value.length > 0) {
      selectedSnapshot.value = snapshots.value[0]
    }
    scheduleNextPoll()
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '加载报告数据失败'
  }
}

function toggleSource(key: string) {
  const idx = configForm.sources.indexOf(key)
  if (idx >= 0) {
    configForm.sources.splice(idx, 1)
  } else {
    configForm.sources.push(key)
  }
}

function toggleExcludeTask(taskId: string) {
  const idx = configForm.exclude_task_ids.indexOf(taskId)
  if (idx >= 0) {
    configForm.exclude_task_ids.splice(idx, 1)
  } else {
    configForm.exclude_task_ids.push(taskId)
  }
}

function startEditConfig(c: ReportConfig) {
  editingConfigId.value = c.id
  configForm.name = c.name
  configForm.period_type = c.period_type || 'daily'
  configForm.period_mode = c.period_rule?.mode === 'natural' ? 'natural' : 'rolling_days'
  configForm.period_days = c.period_rule?.days && c.period_rule.days > 0 ? c.period_rule.days : 14
  configForm.period_preset = c.period_rule?.preset || 'this_week'
  configForm.period_start_weekday = c.period_rule?.start_weekday || 1
  configForm.period_end_weekday = c.period_rule?.end_weekday ?? 6
  configForm.sources = [...(c.sources || [])]
  configForm.exclude_task_ids = [...(c.exclude_task_ids || [])]
  configForm.exclude_tags_text = (c.exclude_tags || []).join(', ')
  configForm.template = c.template || ''
  configForm.llm_profile_id = c.llm_profile_id || ''
  configForm.verify_facts = c.verify_facts
  configForm.cron_expr = c.cron_expr || ''
  configForm.bot_role = c.bot_role || ''
  showCreateConfig.value = true
}

function resetConfigForm() {
  editingConfigId.value = ''
  configForm.name = ''
  configForm.period_type = 'daily'
  configForm.period_mode = 'rolling_days'
  configForm.period_days = 14
  configForm.period_preset = 'this_week'
  configForm.period_start_weekday = 1
  configForm.period_end_weekday = 6
  configForm.sources = ['tasks', 'commits', 'remote_links', 'agent_threads']
  configForm.exclude_task_ids = []
  configForm.exclude_tags_text = ''
  configForm.template = ''
  configForm.llm_profile_id = ''
  configForm.verify_facts = true
  configForm.cron_expr = ''
  configForm.bot_role = ''
  showCreateConfig.value = false
}

async function createConfig() {
  if (!configForm.name.trim()) {
    errMsg.value = '请填写报告配置名称。'
    return
  }
  try {
    const excludeTags = configForm.exclude_tags_text
      .split(/[,，;\n]+/)
      .map((s) => s.trim())
      .filter(Boolean)
    const body = {
      name: configForm.name.trim(),
      period_type: configForm.period_type,
      period_rule: buildCurrentPeriodRule(),
      sources: [...configForm.sources],
      exclude_task_ids: [...configForm.exclude_task_ids],
      exclude_tags: excludeTags,
      template: configForm.template.trim(),
      llm_profile_id: configForm.llm_profile_id,
      verify_facts: configForm.verify_facts,
      cron_expr: configForm.cron_expr.trim(),
      bot_role: '',
      enabled: true,
    }
    if (editingConfigId.value) {
      const updated = await api.updateReportConfig(editingConfigId.value, body)
      resetConfigForm()
      await loadAll()
      msg.value = `已更新报告模板「${updated.name}」。`
    } else {
      const created = await api.createReportConfig(body)
      resetConfigForm()
      genForm.config_id = created.id
      await loadAll()
      msg.value = `已创建报告模板「${created.name}」。`
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '保存报告配置失败'
  }
}

async function removeConfig(id: string) {
  try {
    await api.deleteReportConfig(id)
    if (genForm.config_id === id) genForm.config_id = ''
    await loadAll()
    msg.value = '已删除报告配置。'
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '删除失败'
  }
}

async function runGenerate() {
  generating.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    const job = await api.startReportJob({
      config_id: genForm.config_id || undefined,
      trigger: 'manual',
      period_start: genForm.period_start || undefined,
      period_end: genForm.period_end || undefined,
      dispatch_bot_role: genForm.dispatch_bot_role || undefined,
    })
    trackedRunningIds.value = { ...trackedRunningIds.value, [job.id]: true }
    const nextDismissed = { ...dismissedJobIds.value }
    delete nextDismissed[job.id]
    dismissedJobIds.value = nextDismissed
    reportJobs.value = [job, ...reportJobs.value.filter((j) => j.id !== job.id)]
    nowTick.value = Date.now()
    showGenerateBox.value = false
    scheduleNextPoll()
    msg.value = `已启动后台报告生成任务「${job.title}」，右侧可实时查看各阶段进展。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '启动报告生成失败'
  } finally {
    generating.value = false
  }
}

async function cancelJob(id: string) {
  cancelingJobId.value = id
  try {
    const updated = await api.cancelReportJob(id)
    reportJobs.value = reportJobs.value.map((j) => (j.id === id ? updated : j))
    msg.value = '已取消该报告生成任务。'
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '取消任务失败'
  } finally {
    cancelingJobId.value = ''
  }
}

async function removeSnapshot(id: string) {
  try {
    await api.deleteReportSnapshot(id)
    if (selectedSnapshot.value?.id === id) selectedSnapshot.value = null
    await loadAll()
    msg.value = '已删除报告快照。'
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '删除报告快照失败'
  }
}

const editingSnapshot = ref(false)
const snapshotEditTitle = ref('')
const snapshotEditMD = ref('')
const savingSnapshot = ref(false)

watch(selectedSnapshot, () => {
  editingSnapshot.value = false
  activeHeadingId.value = ''
  if (reportScrollRef.value) {
    reportScrollRef.value.scrollTop = 0
  }
})

function startEditSnapshot() {
  if (!selectedSnapshot.value) return
  snapshotEditTitle.value = selectedSnapshot.value.title
  snapshotEditMD.value = selectedSnapshot.value.rendered_md || ''
  editingSnapshot.value = true
}

function cancelEditSnapshot() {
  editingSnapshot.value = false
}

function applyUpdatedSnapshot(updated: ReportSnapshot) {
  snapshots.value = snapshots.value.map((s) => (s.id === updated.id ? updated : s))
  if (selectedSnapshot.value?.id === updated.id) {
    selectedSnapshot.value = updated
  }
}

/** 保存人工修订后的快照正文；当 `approveAndDispatch` 为 true 时同步解除事实核验阻断并投递到目标机器人。 */
async function saveEditedSnapshot(approveAndDispatch = false) {
  if (!selectedSnapshot.value) return
  savingSnapshot.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    const res = await api.updateReportSnapshot(selectedSnapshot.value.id, {
      title: snapshotEditTitle.value.trim() || selectedSnapshot.value.title,
      rendered_md: snapshotEditMD.value,
      approve_fact_check: approveAndDispatch ? true : undefined,
      dispatch_after_approve: approveAndDispatch,
      bot_id: approveAndDispatch ? dispatchTarget.bot_id || undefined : undefined,
      role: approveAndDispatch && !dispatchTarget.bot_id ? dispatchTarget.role || 'report' : undefined,
    })
    applyUpdatedSnapshot(res.snapshot)
    editingSnapshot.value = false
    emit('changed')
    if (approveAndDispatch) {
      msg.value =
        res.dispatched > 0
          ? `已保存正文、确认放行并推送至 ${res.dispatched} 个机器人。`
          : '已保存正文并确认放行（未匹配到启用中的推送机器人）。'
    } else if (res.snapshot.fact_check?.enabled) {
      msg.value = res.snapshot.fact_check.passed
        ? '已保存正文，重新核验通过。'
        : `已保存正文，仍有 ${res.snapshot.fact_check.warnings?.length || 0} 条待核实引用。`
    } else {
      msg.value = '已保存报告正文。'
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '保存报告失败'
  } finally {
    savingSnapshot.value = false
  }
}

async function approveSnapshot(dispatchNow: boolean) {
  if (!selectedSnapshot.value) return
  savingSnapshot.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    const res = await api.updateReportSnapshot(selectedSnapshot.value.id, {
      approve_fact_check: true,
      dispatch_after_approve: dispatchNow,
      bot_id: dispatchNow ? dispatchTarget.bot_id || undefined : undefined,
      role: dispatchNow && !dispatchTarget.bot_id ? dispatchTarget.role || 'report' : undefined,
    })
    applyUpdatedSnapshot(res.snapshot)
    emit('changed')
    if (dispatchNow) {
      msg.value =
        res.dispatched > 0
          ? `已人工确认放行，并将报告推送至 ${res.dispatched} 个机器人。`
          : '已人工确认放行（未匹配到启用中的目标机器人）。'
    } else {
      msg.value = '已人工确认无误并放行该报告快照。'
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '人工放行失败'
  } finally {
    savingSnapshot.value = false
  }
}

function snapshotFactBadge(sn: ReportSnapshot): { text: string; color: string } {
  const fc = sn.fact_check
  if (!fc?.enabled) return { text: '未核验', color: 'var(--text-muted)' }
  if (fc.manually_approved) return { text: '已人工放行', color: 'var(--accent-emerald)' }
  if (fc.passed) return { text: '核验通过', color: 'var(--accent-emerald)' }
  if (fc.dispatch_blocked) return { text: '已阻断推送', color: 'var(--accent-rose)' }
  return { text: '需核查', color: 'var(--accent-amber)' }
}

async function dispatchSelected() {
  if (!selectedSnapshot.value) return
  dispatching.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    const res = await api.dispatchReportSnapshot(selectedSnapshot.value.id, {
      bot_id: dispatchTarget.bot_id || undefined,
      role: dispatchTarget.bot_id ? undefined : dispatchTarget.role || 'report',
    })
    emit('changed')
    msg.value =
      res.queued > 0
        ? `已将报告加入 ${res.queued} 个机器人的发送队列。`
        : '未匹配到启用中的目标机器人，请先在「接入与设置 → 聊天机器人」启用机器人。'
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '推送报告失败'
  } finally {
    dispatching.value = false
  }
}

async function copyMarkdown() {
  const md = selectedSnapshot.value?.rendered_md || ''
  if (!md) return
  try {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(md)
    } else {
      const ta = document.createElement('textarea')
      ta.value = md
      ta.style.position = 'fixed'
      ta.style.left = '-9999px'
      document.body.appendChild(ta)
      ta.select()
      document.execCommand('copy')
      document.body.removeChild(ta)
    }
    msg.value = '已复制报告 Markdown 原文。'
  } catch {
    errMsg.value = '复制失败，请手动复制。'
  }
}
</script>

<template>
  <div class="reports-root">
    <FloatingToast
      :error="errMsg"
      :notice="msg"
      @clear-error="errMsg = ''"
      @clear-notice="msg = ''"
    />

    <!-- Modal: Create / Edit Report Config Form -->
    <div v-if="showCreateConfig" class="lg-modal-backdrop" @click.self="resetConfigForm">
      <div class="lg-modal-card">
        <div class="lg-modal-head">
          <h3>{{ editingConfigId ? '编辑报告模板' : '新建报告模板' }}</h3>
          <button class="ghost" @click="resetConfigForm">关闭</button>
        </div>
        <div class="lg-modal-body">
          <div class="grid-2">
            <label class="field">
              <span>模板名称</span>
              <input v-model="configForm.name" placeholder="例如：每日工作日报 / 技术周报" />
            </label>
            <label class="field">
              <span>统计周期</span>
              <select v-model="configForm.period_type">
                <option value="daily">日报（当天）</option>
                <option value="weekly">周报（近 7 天）</option>
                <option value="custom">自定义日期区间</option>
              </select>
            </label>
          </div>

          <div v-if="configForm.period_type === 'custom'" class="custom-period-box stack" style="gap: 10px">
            <div class="row" style="gap: 6px; flex-wrap: wrap">
              <button
                type="button"
                :class="configForm.period_mode === 'rolling_days' ? 'primary' : 'ghost'"
                style="padding: 5px 10px; font-size: 12px"
                @click="configForm.period_mode = 'rolling_days'"
              >
                滚动回溯天数（近 N 天）
              </button>
              <button
                type="button"
                :class="configForm.period_mode === 'natural' ? 'primary' : 'ghost'"
                style="padding: 5px 10px; font-size: 12px"
                @click="configForm.period_mode = 'natural'"
              >
                自然周期 / 星期范围
              </button>
            </div>

            <div v-if="configForm.period_mode === 'rolling_days'" class="stack" style="gap: 8px">
              <div class="row" style="gap: 8px; flex-wrap: wrap; align-items: center">
                <span class="muted" style="font-size: 12px">回溯天数（含触发当天）：</span>
                <input
                  v-model.number="configForm.period_days"
                  type="number"
                  min="1"
                  max="365"
                  style="width: 84px"
                />
                <span class="muted" style="font-size: 12px">天</span>
                <button
                  v-for="d in ROLLING_PRESETS"
                  :key="d"
                  type="button"
                  class="ghost"
                  style="padding: 3px 8px; font-size: 11px"
                  @click="configForm.period_days = d"
                >
                  近 {{ d }} 天
                </button>
              </div>
            </div>

            <div v-else class="stack" style="gap: 8px">
              <label class="field">
                <span>自然周期规则</span>
                <select v-model="configForm.period_preset">
                  <option value="this_week">本周一至今（如周六触发则统计周一 ~ 周六）</option>
                  <option value="last_week">上周完整周（上周一 ~ 上周日）</option>
                  <option value="this_month">本月 1 日至今</option>
                  <option value="last_month">上月完整自然月（上月 1 日 ~ 月末）</option>
                  <option value="weekday_range">自定义起止星期（如周一 ~ 周六 / 上周日 ~ 周六）</option>
                </select>
              </label>
              <div v-if="configForm.period_preset === 'weekday_range'" class="grid-2">
                <label class="field">
                  <span>起始星期</span>
                  <select v-model.number="configForm.period_start_weekday">
                    <option v-for="w in WEEKDAY_OPTIONS" :key="w.value" :value="w.value">{{ w.label }}</option>
                  </select>
                </label>
                <label class="field">
                  <span>结束星期</span>
                  <select v-model.number="configForm.period_end_weekday">
                    <option :value="0">触发当天</option>
                    <option v-for="w in WEEKDAY_OPTIONS" :key="w.value" :value="w.value">{{ w.label }}</option>
                  </select>
                </label>
              </div>
            </div>

            <div class="muted" style="font-size: 12px">
              按今日触发预览：<strong>{{ customPeriodPreview.start }} ~ {{ customPeriodPreview.end }}</strong>（手动生成时仍可在左侧覆盖起止日期）
            </div>
          </div>

          <div class="stack" style="gap: 6px">
            <span class="muted" style="font-size: 12px">报告包含的数据来源：</span>
            <div class="row" style="flex-wrap: wrap; gap: 12px">
              <label v-for="s in SOURCE_OPTIONS" :key="s.key" class="row" style="cursor: pointer; font-size: 13px">
                <input
                  type="checkbox"
                  :checked="configForm.sources.includes(s.key)"
                  style="width: auto"
                  @change="toggleSource(s.key)"
                />
                <span>{{ s.label }}</span>
              </label>
            </div>
          </div>

          <details class="lg-disclosure">
            <summary>高级选项（AI 模型、定时生成与自定义模板）</summary>
            <div class="lg-disclosure-body">
              <label class="field">
                <span>指定 AI 模型（留空使用系统默认）</span>
                <select v-model="configForm.llm_profile_id">
                  <option value="">使用默认模型（未配置模型时直接输出整理草稿）</option>
                  <option v-for="p in llmProfiles" :key="p.id" :value="p.id">
                    {{ p.name }} ({{ p.model }})
                  </option>
                </select>
              </label>
              <div class="stack" style="gap: 6px">
                <span class="muted" style="font-size: 12.5px">定时生成计划（可选，仅控制何时自动生成存档）</span>
                <SchedulePicker v-model="configForm.cron_expr" />
              </div>
              <div class="custom-period-box stack" style="gap: 6px; font-size: 12px">
                <div class="row" style="justify-content: space-between; gap: 8px; flex-wrap: wrap">
                  <strong>机器人自动推送订阅</strong>
                  <button type="button" class="ghost" style="padding: 2px 8px; font-size: 11px" @click="emit('open-settings')">
                    前往聊天机器人配置订阅
                  </button>
                </div>
                <template v-if="editingConfigId && subscribedRoutesForConfig(editingConfigId).length > 0">
                  <span class="muted">
                    定时生成并通过事实核验后，将自动推送至以下订阅规则（手动生成仅存档不推送）：
                  </span>
                  <div class="row" style="gap: 6px; flex-wrap: wrap">
                    <span v-for="sr in subscribedRoutesForConfig(editingConfigId)" :key="sr.id" class="badge">
                      {{ sr.name }} → {{ routeBotTargetLabel(sr) }}
                    </span>
                  </div>
                </template>
                <span v-else class="muted">
                  当前无机器人订阅：定时生成后仅存档至历史快照，不会自动推送。如需自动推送，请在「设置 → 聊天机器人 → 主动推送规则」中新增「订阅工作报告」。
                </span>
              </div>
              <label class="row" style="cursor: pointer; font-size: 13px">
                <input v-model="configForm.verify_facts" type="checkbox" style="width: auto" />
                <span>开启事实核验（检查工单号与提交记录是否真实存在）</span>
              </label>
              <div class="stack" style="gap: 6px">
                <span class="muted" style="font-size: 12.5px">
                  排除以下任务（不计入本报告，已选 {{ configForm.exclude_task_ids.length }} 项）：
                </span>
                <div
                  v-if="allTasks.length"
                  style="display: grid; grid-template-columns: repeat(auto-fill, minmax(210px, 1fr)); gap: 6px; max-height: 150px; overflow-y: auto; padding: 8px; border: 1px solid var(--hairline); border-radius: 8px; background: var(--bg-canvas)"
                >
                  <label
                    v-for="tk in allTasks"
                    :key="tk.id"
                    class="row"
                    style="cursor: pointer; font-size: 12px; gap: 6px"
                  >
                    <input
                      type="checkbox"
                      :checked="configForm.exclude_task_ids.includes(tk.id)"
                      style="width: auto"
                      @change="toggleExcludeTask(tk.id)"
                    />
                    <span style="overflow: hidden; text-overflow: ellipsis; white-space: nowrap" :title="tk.title">
                      {{ tk.title }}
                    </span>
                  </label>
                </div>
              </div>
              <label class="field">
                <span>排除任务标签（可选，逗号分隔，如 internal, personal）</span>
                <input
                  v-model="configForm.exclude_tags_text"
                  type="text"
                  placeholder="例如：internal, personal, research"
                />
              </label>
              <label class="field">
                <span>自定义 Markdown 格式模板（留空使用标准模板）</span>
                <textarea v-model="configForm.template" rows="8" placeholder="留空采用默认报告格式"></textarea>
              </label>
            </div>
          </details>
        </div>
        <div class="lg-modal-foot">
          <button class="ghost" @click="resetConfigForm">取消</button>
          <button class="primary" @click="createConfig">
            {{ editingConfigId ? '保存修改' : '保存模板' }}
          </button>
        </div>
      </div>
    </div>

    <div class="reports-layout">
      <!-- Left: Viewport-Locked Sidebar (Snapshots / Templates Tabs + Collapsible Generator) -->
      <aside class="card reports-sidebar">
        <div class="sidebar-top-bar">
          <div class="sidebar-tabs" role="tablist">
            <button
              type="button"
              role="tab"
              class="sidebar-tab-btn"
              :class="{ active: leftTab === 'snapshots' }"
              @click="leftTab = 'snapshots'"
            >
              <span>历史快照</span>
              <span class="sidebar-tab-count">{{ snapshots.length }}</span>
            </button>
            <button
              type="button"
              role="tab"
              class="sidebar-tab-btn"
              :class="{ active: leftTab === 'templates' }"
              @click="leftTab = 'templates'"
            >
              <span>报告模板</span>
              <span class="sidebar-tab-count">{{ configs.length }}</span>
            </button>
          </div>
          <button
            v-if="leftTab === 'snapshots'"
            type="button"
            :class="showGenerateBox ? 'ghost' : 'primary'"
            style="padding: 5px 10px; font-size: 12px; flex-shrink: 0"
            @click="showGenerateBox = !showGenerateBox"
          >
            {{ showGenerateBox ? '收起' : '+ 生成' }}
          </button>
          <button
            v-else
            type="button"
            class="primary"
            style="padding: 5px 10px; font-size: 12px; flex-shrink: 0"
            @click="showCreateConfig = true"
          >
            + 新建模板
          </button>
        </div>

        <!-- Collapsible Inline Report Generator -->
        <div v-if="showGenerateBox && leftTab === 'snapshots'" class="gen-drawer stack" style="gap: 8px">
          <label class="field">
            <span>选用报告模板</span>
            <select v-model="genForm.config_id">
              <option value="">临时标准报告（全量证据）</option>
              <option v-for="c in configs" :key="c.id" :value="c.id">
                {{ c.name }} ({{ describePeriod(c.period_type, c.period_rule) }})
              </option>
            </select>
          </label>
          <div class="row" style="gap: 6px">
            <label class="field" style="flex: 1">
              <span>开始日期</span>
              <input v-model="genForm.period_start" type="date" />
            </label>
            <label class="field" style="flex: 1">
              <span>结束日期</span>
              <input v-model="genForm.period_end" type="date" />
            </label>
          </div>
          <button class="primary" :disabled="generating" @click="runGenerate">
            {{
              generating
                ? '正在提交生成任务…'
                : runningJobs.length > 0
                  ? `生成报告快照（后台 ${runningJobs.length} 项运行中）`
                  : '立即生成快照'
            }}
          </button>
        </div>

        <!-- Left Tab 1: Historical Snapshots -->
        <template v-if="leftTab === 'snapshots'">
          <div class="sidebar-filter-row">
            <input
              v-model="snapshotQuery"
              placeholder="搜索标题、日期或模型…"
              style="flex: 1; min-width: 0; font-size: 12.5px"
            />
            <select
              v-if="configs.length > 0"
              v-model="snapshotConfigFilter"
              style="width: 110px; flex-shrink: 0; font-size: 12px"
              title="按报告模板筛选"
            >
              <option value="">全部模板</option>
              <option v-for="c in configs" :key="c.id" :value="c.id">{{ c.name }}</option>
            </select>
          </div>

          <div class="reports-list-scroll stack" style="gap: 4px">
            <div v-if="filteredSnapshots.length === 0" class="muted" style="font-size: 12.5px; padding: 16px 4px; text-align: center">
              {{ snapshots.length === 0 ? '暂无报告快照，点击右上角「+ 生成」创建。' : '当前筛选条件下无匹配快照。' }}
            </div>
            <div
              v-for="sn in filteredSnapshots"
              :key="sn.id"
              class="list-item stack"
              :class="{ selected: selectedSnapshot?.id === sn.id }"
              style="gap: 4px; cursor: pointer"
              @click="selectedSnapshot = sn"
            >
              <div class="row" style="justify-content: space-between; align-items: flex-start; gap: 6px">
                <strong class="snap-item-title">{{ sn.title }}</strong>
                <span
                  class="badge snap-fact-badge"
                  :style="{ color: snapshotFactBadge(sn).color }"
                >
                  {{ snapshotFactBadge(sn).text }}
                </span>
              </div>
              <div class="row muted" style="justify-content: space-between; font-size: 11px; gap: 6px">
                <span>{{ sn.period_start }} ~ {{ sn.period_end }}</span>
                <span class="snap-model-tag">{{ sn.llm_model || '模板直出' }}</span>
              </div>
            </div>
          </div>
        </template>

        <!-- Left Tab 2: Saved Report Templates -->
        <template v-else>
          <div class="row" style="justify-content: space-between; align-items: center; flex-shrink: 0">
            <span class="muted" style="font-size: 12px">定时仅存档，推送由机器人订阅控制</span>
            <button type="button" class="ghost" style="padding: 3px 8px; font-size: 11.5px" @click="emit('open-settings')">
              模型与机器人
            </button>
          </div>

          <div class="reports-list-scroll stack" style="gap: 8px">
            <div v-if="configs.length === 0" class="muted" style="font-size: 12.5px; padding: 16px 4px; text-align: center">
              暂无报告模板，点击右上角「+ 新建模板」创建。
            </div>
            <div v-for="c in configs" :key="c.id" class="tpl-sidebar-card stack" style="gap: 6px">
              <div class="row" style="justify-content: space-between; align-items: center; gap: 6px">
                <strong style="font-size: 13.5px">{{ c.name }}</strong>
                <div class="row" style="gap: 4px; flex-shrink: 0">
                  <button
                    type="button"
                    class="ghost"
                    style="padding: 2px 7px; font-size: 11.5px; color: var(--accent-primary)"
                    @click="quickOpenGenerateForConfig(c)"
                  >
                    生成
                  </button>
                  <button
                    type="button"
                    class="ghost"
                    style="padding: 2px 7px; font-size: 11.5px"
                    @click="startEditConfig(c)"
                  >
                    编辑
                  </button>
                  <button
                    type="button"
                    class="ghost danger"
                    style="padding: 2px 7px; font-size: 11.5px"
                    @click="removeConfig(c.id)"
                  >
                    删除
                  </button>
                </div>
              </div>
              <div class="row" style="flex-wrap: wrap; gap: 4px">
                <span class="badge">{{ describePeriod(c.period_type, c.period_rule) }}</span>
                <span v-if="c.cron_expr" class="badge" :title="`Cron: ${c.cron_expr}`">
                  定时：{{ describeCronExpr(c.cron_expr) }}
                </span>
                <span
                  v-if="subscribedRoutesForConfig(c.id).length > 0"
                  class="badge"
                  style="color: var(--accent-emerald)"
                >
                  已订阅推送 ({{ subscribedRoutesForConfig(c.id).length }})
                </span>
                <span v-else-if="c.cron_expr" class="badge">仅定时存档</span>
              </div>
              <span class="muted" style="font-size: 11px">数据源：{{ c.sources.join(', ') }}</span>
            </div>
          </div>
        </template>
      </aside>

      <!-- Right: Viewport-Locked Reader + Live Progress + TOC -->
      <div class="reports-main">
        <!-- Active Background Generation Jobs -->
        <section v-if="visibleJobs.length > 0" class="card stack report-job-panel" style="gap: 10px; flex-shrink: 0">
          <div
            v-for="job in visibleJobs"
            :key="job.id"
            class="report-job-card stack"
            :class="`job-${job.status}`"
            style="gap: 8px"
          >
            <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
              <div class="row" style="gap: 8px; flex-wrap: wrap">
                <strong>{{ job.title }}</strong>
                <span class="badge">{{ triggerLabel(job.trigger) }}</span>
                <span class="badge" :class="`job-badge-${job.status}`">{{ jobStatusLabel(job.status) }}</span>
                <span class="muted" style="font-size: 12px">
                  {{ job.period_start }} ~ {{ job.period_end }} · 已耗时 {{ formatElapsed(job) }}
                </span>
              </div>
              <div class="row" style="gap: 6px">
                <button
                  v-if="job.status === 'running'"
                  class="danger"
                  style="padding: 4px 10px; font-size: 12px"
                  :disabled="cancelingJobId === job.id"
                  @click="cancelJob(job.id)"
                >
                  {{ cancelingJobId === job.id ? '取消中…' : '取消生成' }}
                </button>
                <button
                  v-if="job.snapshot_id"
                  style="padding: 4px 10px; font-size: 12px"
                  @click="selectSnapshotById(job.snapshot_id)"
                >
                  查看快照
                </button>
                <button
                  v-if="job.status !== 'running'"
                  class="ghost"
                  style="padding: 4px 10px; font-size: 12px"
                  @click="dismissJob(job.id)"
                >
                  收起
                </button>
              </div>
            </div>

            <div class="job-progress-track">
              <div
                class="job-progress-fill"
                :class="`fill-${job.status}`"
                :style="{ width: `${Math.min(100, Math.max(5, job.progress_pct))}%` }"
              ></div>
            </div>

            <div class="job-steps-list">
              <div
                v-for="st in job.steps"
                :key="st.key"
                class="job-step-row"
                :class="`step-${st.status}`"
              >
                <span class="job-step-glyph">{{ stepGlyph(st.status) }}</span>
                <span class="job-step-label">{{ st.label }}</span>
                <span class="job-step-detail muted">{{ st.detail || (st.status === 'pending' ? '等待中' : '') }}</span>
                <span v-if="st.duration_ms" class="job-step-dur muted">{{ formatDurationMs(st.duration_ms) }}</span>
              </div>
            </div>

            <details v-if="job.logs && job.logs.length > 0" class="lg-disclosure" :open="job.status === 'running' || job.status === 'fallback' || job.status === 'failed'">
              <summary>实时执行日志（{{ job.logs.length }}）</summary>
              <div class="lg-disclosure-body job-log-box">
                <div v-for="(line, idx) in job.logs" :key="idx" class="job-log-line">{{ line }}</div>
              </div>
            </details>
          </div>
        </section>

        <template v-if="selectedSnapshot">
          <!-- Fixed Top Reader Header -->
          <div class="card report-reader-header stack" style="gap: 8px">
            <div class="row" style="justify-content: space-between; align-items: center; gap: 12px; flex-wrap: wrap">
              <div class="stack" style="gap: 4px; min-width: 0; flex: 1">
                <div class="row" style="gap: 8px; align-items: center; flex-wrap: wrap">
                  <h2 style="margin: 0; font-size: 18px; line-height: 1.3">{{ selectedSnapshot.title }}</h2>
                  <span
                    v-if="selectedSnapshot.fact_check?.enabled && selectedSnapshot.fact_check.passed"
                    class="badge fact-pass-pill"
                    :title="`已核对 ${selectedSnapshot.fact_check.verified_items} 项实体引用`"
                  >
                    ✓ {{ selectedSnapshot.fact_check.manually_approved ? '已人工放行' : '核验通过' }} · {{ selectedSnapshot.fact_check.verified_items }} 项
                  </span>
                </div>
                <div class="row muted" style="gap: 8px; font-size: 12px; flex-wrap: wrap">
                  <span>{{ selectedSnapshot.period_start }} ~ {{ selectedSnapshot.period_end }}</span>
                  <span>·</span>
                  <span>任务 {{ selectedSnapshot.evidence.tasks_count }}</span>
                  <span>进展 {{ selectedSnapshot.evidence.progress_count }}</span>
                  <span>提交 {{ selectedSnapshot.evidence.commits_count }}</span>
                  <span>工单/MR {{ selectedSnapshot.evidence.remote_links_count }}</span>
                  <span>对话 {{ selectedSnapshot.evidence.agent_threads_count }}</span>
                  <template v-if="selectedSnapshot.llm_model">
                    <span>·</span>
                    <span>{{ selectedSnapshot.llm_model }}</span>
                  </template>
                </div>
              </div>

              <div class="row" style="gap: 6px; flex-wrap: wrap; flex-shrink: 0; position: relative">
                <button v-if="!editingSnapshot" class="ghost" @click="startEditSnapshot">编辑正文</button>
                <button class="ghost" @click="copyMarkdown">复制 Markdown</button>

                <!-- Combined Push Dropdown -->
                <div style="position: relative">
                  <button
                    type="button"
                    class="primary"
                    :disabled="dispatching"
                    @click.stop="showDispatchMenu = !showDispatchMenu; showReportMoreMenu = false"
                  >
                    {{ dispatching ? '推送中…' : '推送 ▾' }}
                  </button>
                  <div v-if="showDispatchMenu" class="card stack report-dropdown-menu" @click.stop>
                    <button
                      type="button"
                      class="ghost report-menu-item"
                      @click="dispatchToTarget('')"
                    >
                      <span>按职责 role=report 群发</span>
                    </button>
                    <button
                      v-for="b in bots"
                      :key="b.id"
                      type="button"
                      class="ghost report-menu-item"
                      @click="dispatchToTarget(b.id)"
                    >
                      <span>推送至：{{ b.name }}</span>
                    </button>
                  </div>
                </div>

                <!-- More Menu (Settings + Delete) -->
                <div style="position: relative">
                  <button
                    type="button"
                    class="ghost"
                    title="更多操作"
                    aria-label="更多操作"
                    style="padding: 6px 9px; font-weight: 700; letter-spacing: 1px"
                    @click.stop="showReportMoreMenu = !showReportMoreMenu; showDispatchMenu = false"
                  >
                    ···
                  </button>
                  <div v-if="showReportMoreMenu" class="card stack report-dropdown-menu" @click.stop>
                    <button
                      type="button"
                      class="ghost report-menu-item"
                      @click="showReportMoreMenu = false; emit('open-settings')"
                    >
                      配置 AI 模型与机器人
                    </button>
                    <button
                      type="button"
                      class="ghost danger report-menu-item"
                      @click="showReportMoreMenu = false; removeSnapshot(selectedSnapshot.id)"
                    >
                      删除此快照
                    </button>
                  </div>
                </div>
              </div>
            </div>

            <!-- Fact-Check Warning Banner (Only Rendered When Unpassed / Blocked) -->
            <div
              v-if="selectedSnapshot.fact_check?.enabled && !selectedSnapshot.fact_check.passed"
              class="fact-box warn stack"
              style="gap: 8px"
            >
              <div class="row" style="justify-content: space-between; align-items: center; flex-wrap: wrap; gap: 8px">
                <div class="row" style="gap: 8px; flex-wrap: wrap; align-items: center">
                  <strong>
                    事实核验：发现待核实引用（已核对 {{ selectedSnapshot.fact_check.verified_items }} 项实体引用）
                  </strong>
                  <span
                    v-if="selectedSnapshot.fact_check.dispatch_blocked"
                    class="badge"
                    style="color: var(--accent-rose); border-color: rgba(248,81,73,0.45)"
                  >
                    已阻断自动推送
                  </span>
                </div>
                <div class="row" style="gap: 6px; flex-wrap: wrap">
                  <button
                    type="button"
                    style="padding: 4px 10px; font-size: 12px"
                    :disabled="savingSnapshot"
                    @click="startEditSnapshot"
                  >
                    编辑正文修正
                  </button>
                  <button
                    type="button"
                    style="padding: 4px 10px; font-size: 12px"
                    :disabled="savingSnapshot"
                    @click="approveSnapshot(false)"
                  >
                    人工确认放行
                  </button>
                  <button
                    type="button"
                    class="primary"
                    style="padding: 4px 10px; font-size: 12px"
                    :disabled="savingSnapshot"
                    @click="approveSnapshot(true)"
                  >
                    确认放行并推送
                  </button>
                </div>
              </div>
              <div v-if="selectedSnapshot.fact_check.blocked_reason" style="font-size: 12px">
                {{ selectedSnapshot.fact_check.blocked_reason }}
              </div>
              <ul v-if="selectedSnapshot.fact_check.warnings?.length" style="margin: 0 0 0 18px; padding: 0">
                <li v-for="(w, idx) in selectedSnapshot.fact_check.warnings" :key="idx">{{ w }}</li>
              </ul>
            </div>
          </div>

          <!-- Full-Height Reader / Editor Panel -->
          <section class="card report-reader-card">
            <div v-if="editingSnapshot" class="report-editor-wrap">
              <label class="field" style="flex-shrink: 0">
                <span>报告标题</span>
                <input v-model="snapshotEditTitle" type="text" />
              </label>
              <label class="field report-editor-area">
                <span>Markdown 正文（保存后自动重新执行事实核验）</span>
                <textarea
                  v-model="snapshotEditMD"
                  class="report-editor-textarea"
                />
              </label>
              <div class="row" style="justify-content: flex-end; gap: 8px; flex-wrap: wrap; flex-shrink: 0">
                <button type="button" class="ghost" :disabled="savingSnapshot" @click="cancelEditSnapshot">
                  取消
                </button>
                <button type="button" :disabled="savingSnapshot" @click="saveEditedSnapshot(false)">
                  {{ savingSnapshot ? '保存中…' : '保存并重新核验' }}
                </button>
                <button type="button" class="primary" :disabled="savingSnapshot" @click="saveEditedSnapshot(true)">
                  {{ savingSnapshot ? '处理中…' : '保存、放行并推送' }}
                </button>
              </div>
            </div>

            <div v-else class="report-reader-split" :class="{ 'has-toc': reportHeadings.length >= 2 }">
              <div ref="reportScrollRef" class="report-md-scroll" @scroll="onReportScroll">
                <article class="markdown-body" v-html="renderedHTML"></article>
              </div>
              <nav v-if="reportHeadings.length >= 2" class="report-toc" aria-label="报告章节目录">
                <div class="report-toc-title">章节目录</div>
                <button
                  v-for="h in reportHeadings"
                  :key="h.id"
                  type="button"
                  class="report-toc-item"
                  :class="[`toc-lvl-${h.level}`, { active: activeHeadingId === h.id }]"
                  @click="scrollToHeading(h.id)"
                >
                  {{ h.text }}
                </button>
              </nav>
            </div>
          </section>
        </template>

        <section v-else class="card report-reader-card report-empty-state">
          <div class="muted" style="text-align: center; font-size: 13.5px">
            请从左侧选择历史报告快照，或点击左上角「+ 生成」创建新报告。
          </div>
        </section>
      </div>
    </div>
  </div>
</template>

<style scoped>
.reports-root {
  display: flex;
  flex-direction: column;
}
.reports-layout {
  display: grid;
  grid-template-columns: 340px minmax(0, 1fr);
  gap: 18px;
  height: calc(100vh - 98px);
  align-items: stretch;
}
.reports-sidebar {
  height: 100%;
  min-height: 0;
  display: flex;
  flex-direction: column;
  gap: 10px;
  overflow: hidden;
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
.gen-drawer {
  flex-shrink: 0;
  padding: 10px 12px;
  border-radius: 10px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
}
.sidebar-filter-row {
  display: flex;
  gap: 6px;
  flex-shrink: 0;
}
.reports-list-scroll {
  flex: 1;
  min-height: 0;
  overflow-y: auto;
  overflow-x: hidden;
  padding-right: 2px;
}
.snap-item-title {
  font-size: 13px;
  line-height: 1.4;
  flex: 1;
  min-width: 0;
  word-break: break-word;
}
.snap-fact-badge {
  flex-shrink: 0;
  font-size: 10.5px;
}
.snap-model-tag {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  max-width: 110px;
}
.tpl-sidebar-card {
  padding: 10px 12px;
  border-radius: 8px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
}
.reports-main {
  min-width: 0;
  height: 100%;
  min-height: 0;
  display: flex;
  flex-direction: column;
  gap: 14px;
}
.report-job-panel {
  border: 1px solid var(--hairline);
}
.report-reader-header {
  position: relative;
  z-index: 20;
  flex-shrink: 0;
  padding: 14px 18px;
  border: 1px solid var(--hairline);
}
.fact-pass-pill {
  background: var(--ok-bg);
  color: var(--ok-text);
  font-size: 11.5px;
  font-weight: 500;
}
.report-dropdown-menu {
  position: absolute;
  right: 0;
  top: calc(100% + 6px);
  z-index: 40;
  min-width: 196px;
  padding: 5px;
  gap: 2px;
  border: 1px solid var(--hairline-strong);
  box-shadow: 0 12px 32px rgba(0, 0, 0, 0.24);
}
.report-menu-item {
  width: 100%;
  display: flex;
  align-items: center;
  justify-content: flex-start;
  text-align: left;
  padding: 7px 10px;
  font-size: 12.5px;
}
.report-reader-card {
  flex: 1;
  min-height: 0;
  padding: 0;
  display: flex;
  flex-direction: column;
  overflow: hidden;
  border: 1px solid var(--hairline);
}
.report-empty-state {
  align-items: center;
  justify-content: center;
  padding: 40px;
}
.report-editor-wrap {
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
  gap: 12px;
  padding: 16px 20px;
}
.report-editor-area {
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
}
.report-editor-textarea {
  flex: 1;
  min-height: 260px;
  resize: none;
  font-family: var(--font-mono);
  font-size: 13px;
  line-height: 1.65;
}
.report-reader-split {
  flex: 1;
  min-height: 0;
  display: grid;
  grid-template-columns: minmax(0, 1fr);
}
.report-reader-split.has-toc {
  grid-template-columns: minmax(0, 1fr) 230px;
}
.report-md-scroll {
  height: 100%;
  min-height: 0;
  overflow-y: auto;
  overflow-x: hidden;
  padding: 22px 28px 36px;
}
.report-toc {
  height: 100%;
  min-height: 0;
  overflow-y: auto;
  overflow-x: hidden;
  padding: 16px 12px;
  border-left: 1px solid var(--hairline);
  background: var(--bg-surface);
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.report-toc-title {
  font-size: 11.5px;
  font-weight: 600;
  color: var(--text-muted);
  padding: 2px 8px 8px;
  letter-spacing: 0.02em;
}
.report-toc-item {
  width: 100%;
  text-align: left;
  justify-content: flex-start;
  background: transparent;
  border: none;
  border-left: 2px solid transparent;
  border-radius: 0 6px 6px 0;
  padding: 5px 8px;
  font-size: 12px;
  line-height: 1.4;
  color: var(--text-secondary);
  cursor: pointer;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.report-toc-item.toc-lvl-2 {
  padding-left: 14px;
}
.report-toc-item.toc-lvl-3 {
  padding-left: 22px;
  font-size: 11.5px;
}
.report-toc-item:hover {
  background: var(--bg-subtle);
  color: var(--text-primary);
}
.report-toc-item.active {
  border-left-color: var(--accent-primary);
  background: var(--bg-active);
  color: var(--accent-primary);
  font-weight: 600;
}
.grid-3 {
  display: grid;
  grid-template-columns: repeat(3, 1fr);
  gap: 10px;
}
.list-item {
  padding: 10px 10px;
  border-radius: 8px;
  border: none;
  border-bottom: 1px solid var(--hairline);
  background: transparent;
  transition: background 0.14s ease;
}
.list-item:hover {
  background: var(--bg-subtle);
}
.list-item.selected {
  background: var(--bg-active);
}
.custom-period-box {
  padding: 12px 14px;
  border-radius: 8px;
  border: 1px solid var(--hairline);
  background: var(--bg-surface);
}
.report-job-card {
  padding: 12px 14px;
  border-radius: 8px;
  border: 1px solid var(--hairline);
  background: var(--bg-surface);
}
.report-job-card.job-running {
  border-color: var(--accent-primary);
}
.job-badge-running {
  color: var(--accent-primary);
}
.job-badge-completed {
  color: var(--accent-emerald);
}
.job-badge-fallback,
.job-badge-canceled {
  color: var(--accent-amber);
}
.job-badge-failed {
  color: var(--accent-rose);
}
.job-progress-track {
  height: 4px;
  border-radius: 999px;
  background: var(--hairline);
  overflow: hidden;
}
.job-progress-fill {
  height: 100%;
  background: var(--accent-primary);
  transition: width 0.35s ease;
}
.job-progress-fill.fill-completed {
  background: var(--accent-emerald);
}
.job-progress-fill.fill-fallback,
.job-progress-fill.fill-canceled {
  background: var(--accent-amber);
}
.job-progress-fill.fill-failed {
  background: var(--accent-rose);
}
.job-steps-list {
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.job-step-row {
  display: grid;
  grid-template-columns: 18px 112px 1fr auto;
  align-items: center;
  gap: 8px;
  font-size: 12.5px;
}
.job-step-glyph {
  text-align: center;
  font-weight: 700;
}
.step-done .job-step-glyph {
  color: var(--accent-emerald);
}
.step-running .job-step-glyph {
  color: var(--accent-primary);
}
.step-failed .job-step-glyph {
  color: var(--accent-rose);
}
.step-canceled .job-step-glyph {
  color: var(--accent-amber);
}
.step-pending .job-step-glyph,
.step-skipped .job-step-glyph {
  color: var(--text-muted);
}
.job-step-label {
  font-weight: 500;
}
.job-step-detail {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.job-step-dur {
  font-variant-numeric: tabular-nums;
  font-size: 11.5px;
}
.job-log-box {
  max-height: 140px;
  overflow-y: auto;
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 11.5px;
  gap: 4px;
}
.job-log-line {
  color: var(--text-secondary);
  word-break: break-word;
}
.fact-box {
  padding: 10px 14px;
  border-radius: 8px;
  font-size: 12.5px;
  border: 1px solid transparent;
  background: var(--ok-bg);
  color: var(--ok-text);
}
.fact-box.warn {
  background: var(--warn-bg);
  border-color: color-mix(in srgb, var(--accent-amber) 30%, transparent);
  color: var(--warn-text);
}
.markdown-body {
  max-width: 920px;
  color: var(--prose-body);
  font-size: 14px;
  line-height: 1.75;
  overflow-wrap: anywhere;
}
.markdown-body :deep(h1),
.markdown-body :deep(h2) {
  margin: 22px 0 10px;
  padding-bottom: 6px;
  border-bottom: 1px solid var(--hairline);
  color: var(--prose-heading);
  font-size: 16px;
  font-weight: 600;
  line-height: 1.4;
}
.markdown-body :deep(h3) {
  margin: 16px 0 8px;
  padding-left: 9px;
  border-left: 3px solid var(--accent-primary);
  color: var(--prose-heading);
  font-size: 14.5px;
  font-weight: 600;
  line-height: 1.4;
}
.markdown-body :deep(> :first-child) {
  margin-top: 0;
}
.markdown-body :deep(ul),
.markdown-body :deep(ol) {
  margin: 6px 0 12px;
  padding-left: 22px;
}
.markdown-body :deep(li) {
  margin: 5px 0;
}
.markdown-body :deep(pre) {
  padding: 12px 14px;
  border-radius: 8px;
  background: var(--bg-code);
  border: 1px solid var(--hairline);
  overflow-x: auto;
}
.markdown-body :deep(table) {
  display: block;
  max-width: 100%;
  overflow-x: auto;
  border-collapse: collapse;
  margin: 10px 0;
  font-size: 13px;
}
.markdown-body :deep(th),
.markdown-body :deep(td) {
  border: 1px solid var(--hairline);
  padding: 6px 10px;
  text-align: left;
}
.markdown-body :deep(th) {
  background: var(--prose-table-head-bg);
  color: var(--text-primary);
}
@media (max-width: 1280px) {
  .report-reader-split.has-toc {
    grid-template-columns: minmax(0, 1fr);
  }
  .report-toc {
    display: none;
  }
}
@media (max-width: 960px) {
  .reports-layout,
  .grid-3 {
    grid-template-columns: 1fr;
  }
  .reports-layout {
    height: auto;
  }
  .reports-sidebar,
  .reports-main,
  .report-reader-card {
    height: auto;
    overflow: visible;
  }
  .reports-list-scroll,
  .report-md-scroll {
    overflow: visible;
  }
}
</style>
