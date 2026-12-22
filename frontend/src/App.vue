<script setup lang="ts">
/**
 * 应用根外壳（App Shell）：负责全局鉴权门控、URL 路由同步、顶栏导航、外观切换、全局检索面板（⌘K）与跨视图上下文中转。
 *
 * 架构约定：
 * - 不引入 `vue-router`，通过 `window.history.pushState/replaceState` 与 `popstate` 维护单级路径 + 查询参数路由状态（`RouteState`）；
 * - 9 个一级视图均通过 `defineAsyncComponent` 按需分包加载，降低首屏体积；
 * - 跨视图联动（如工单批量送入自动执行、任务台账预填工作流模板）通过一次性 `pending*` 状态中转，子视图消费后立即发事件清空，避免切回标签页重复触发。
 */
import { computed, defineAsyncComponent, onMounted, onUnmounted, ref } from 'vue'
import {
  PhCheck,
  PhGearSix,
  PhMonitor,
  PhMoon,
  PhPlus,
  PhSignOut,
  PhSun,
} from '@phosphor-icons/vue'
import { APIError, api, saveToken } from './api/client'
import FloatingToast from './components/FloatingToast.vue'
import ConfirmDialog from './components/ConfirmDialog.vue'
import CommandPalette from './components/CommandPalette.vue'
import { useTheme, type ThemePreference } from './utils/theme'
import type {
  AppConfig,
  GlobalSearchHit,
  OrbitSnapshot,
  RunIssueRef,
  TemplateLaunchContext,
} from './types/models'

const OrbitView = defineAsyncComponent(() => import('./views/OrbitView.vue'))
const AgentsView = defineAsyncComponent(() => import('./views/AgentsView.vue'))
const IntegrationsView = defineAsyncComponent(() => import('./views/IntegrationsView.vue'))
const KnowledgeView = defineAsyncComponent(() => import('./views/KnowledgeView.vue'))
const ReposView = defineAsyncComponent(() => import('./views/ReposView.vue'))
const ReportsView = defineAsyncComponent(() => import('./views/ReportsView.vue'))
const RunnerView = defineAsyncComponent(() => import('./views/RunnerView.vue'))
const SettingsView = defineAsyncComponent(() => import('./views/SettingsView.vue'))
const TasksView = defineAsyncComponent(() => import('./views/TasksView.vue'))

type Tab =
  | 'orbit'
  | 'tasks'
  | 'repos'
  | 'integrations'
  | 'knowledge'
  | 'agents'
  | 'runner'
  | 'reports'
  | 'settings'

const VALID_TABS = new Set<Tab>([
  'orbit',
  'tasks',
  'repos',
  'integrations',
  'knowledge',
  'agents',
  'runner',
  'reports',
  'settings',
])

const primaryNavItems: { key: Exclude<Tab, 'settings'>; label: string }[] = [
  { key: 'orbit', label: '星轨总览' },
  { key: 'tasks', label: '任务台账' },
  { key: 'repos', label: '项目与代码' },
  { key: 'integrations', label: '工单跟踪' },
]

const secondaryNavItems: { key: Exclude<Tab, 'settings'>; label: string }[] = [
  { key: 'knowledge', label: '知识库' },
  { key: 'agents', label: 'AI 对话' },
  { key: 'reports', label: '工作报告' },
  { key: 'runner', label: '自动执行' },
]

/**
 * 各一级视图共享的 URL 路由状态契约：
 * 首段路径决定 `tab`，其余查询参数仅在对应视图下有效（切换视图时由 `navigateTo` 自动清理无关字段）。
 */
interface RouteState {
  tab: Tab
  taskId: string
  section: string
  repo: string
  conn: string
  issue: string
  kb: string
  ws: string
}

/** 从当前浏览器 `location` 解析 SPA 路由状态；未知路径一律回退到 `orbit`。 */
function parseLocation(): RouteState {
  if (typeof window === 'undefined') {
    return { tab: 'orbit', taskId: '', section: '', repo: '', conn: '', issue: '', kb: '', ws: '' }
  }
  const seg = window.location.pathname.replace(/^\/+|\/+$/g, '').split('/')[0] as Tab
  const tab: Tab = VALID_TABS.has(seg) ? seg : 'orbit'
  const params = new URLSearchParams(window.location.search)
  return {
    tab,
    taskId: params.get('id') || '',
    section: params.get('section') || '',
    repo: params.get('repo') || '',
    conn: params.get('conn') || '',
    issue: params.get('issue') || '',
    kb: params.get('kb') || '',
    ws: params.get('ws') || '',
  }
}

/** 将 `RouteState` 序列化为规范 URL；仅保留当前 `tab` 语义允许的查询参数以保持地址栏整洁。 */
function buildURL(state: RouteState): string {
  const params = new URLSearchParams()
  if (state.tab === 'tasks' && state.taskId) params.set('id', state.taskId)
  if (state.tab === 'settings' && state.section) params.set('section', state.section)
  if (state.tab === 'repos') {
    if (state.repo) params.set('repo', state.repo)
    if (state.conn) params.set('conn', state.conn)
  }
  if (state.tab === 'integrations') {
    if (state.conn) params.set('conn', state.conn)
    if (state.issue) params.set('issue', state.issue)
  }
  if (state.tab === 'knowledge' && state.kb) params.set('kb', state.kb)
  if (state.tab === 'agents' && state.ws) params.set('ws', state.ws)
  const qs = params.toString()
  return `/${state.tab}${qs ? '?' + qs : ''}`
}

const initialRoute = parseLocation()
const loading = ref(true)
const appConfig = ref<AppConfig | null>(null)
const orbit = ref<OrbitSnapshot | null>(null)
const activeTab = ref<Tab>(initialRoute.tab)
const focusTaskId = ref<string>(initialRoute.taskId)
const focusTaskTab = ref<'overview' | 'progress' | 'code' | 'agents' | ''>('')
const focusTaskTabSeq = ref(0)
const focusRepo = ref<string>(initialRoute.repo)
const focusConn = ref<string>(initialRoute.conn)
const focusIssue = ref<string>(initialRoute.issue)
const focusKB = ref<string>(initialRoute.kb)
const focusWS = ref<string>(initialRoute.ws)
const createTaskTrigger = ref(0)
// 跨视图一次性上下文：从「工单跟踪」批量下发或从「任务台账」启动模板时写入，由 RunnerView 消费后清空
const pendingBatchIssues = ref<RunIssueRef[]>([])
const pendingTemplateLaunch = ref<TemplateLaunchContext | null>(null)
const showCommandPalette = ref(false)
const settingsSection = ref<string>(initialRoute.section)

/** 接收工单视图选中的工单列表，深拷贝后跳转至自动执行视图入队。 */
function launchBatchRunnerFromIssues(issues: RunIssueRef[]) {
  pendingBatchIssues.value = issues.map((x) => ({ ...x }))
  navigateTo('runner')
}

/** 接收任务台账构造的工作流模板预填上下文并跳转至自动执行视图。 */
function launchTemplateFromTask(ctx: TemplateLaunchContext) {
  pendingTemplateLaunch.value = { ...ctx, default_inputs: { ...ctx.default_inputs } }
  navigateTo('runner')
}

/** 全局快捷键监听：在已鉴权状态下响应 `⌘K / Ctrl+K` 开关跨实体检索面板。 */
function handleGlobalKeydown(ev: KeyboardEvent) {
  if ((ev.metaKey || ev.ctrlKey) && ev.key.toLowerCase() === 'k') {
    ev.preventDefault()
    if (appConfig.value && !needAuth.value) {
      showCommandPalette.value = !showCommandPalette.value
    }
  }
}

/** 根据全局检索命中的实体类型路由至对应视图并携带定位参数；无关联任务的远端链接直接新标签打开。 */
function handleGlobalSearchSelect(hit: GlobalSearchHit) {
  switch (hit.kind) {
    case 'task':
      navigateTo('tasks', { taskId: hit.task_id || hit.id })
      break
    case 'remote_link':
      if (hit.task_id) {
        focusTaskTab.value = 'code'
        focusTaskTabSeq.value++
        navigateTo('tasks', { taskId: hit.task_id })
      } else if (hit.web_url) {
        window.open(hit.web_url, '_blank', 'noopener')
      }
      break
    case 'repo':
      navigateTo('repos', { repo: hit.repo_name || hit.title })
      break
    case 'knowledge_doc':
      navigateTo('knowledge', { kb: hit.kb_id || '' })
      break
    case 'agent_thread':
      navigateTo('agents', { ws: hit.workstation_id || '' })
      break
    case 'auto_run':
    case 'external_run':
      navigateTo('runner')
      break
    default:
      navigateTo('orbit')
  }
}
const needAuth = ref(false)
const tokenInput = ref('')
const authError = ref('')
const globalError = ref('')

function syncFromLocation() {
  const next = parseLocation()
  activeTab.value = next.tab
  focusTaskId.value = next.taskId
  settingsSection.value = next.section
  focusRepo.value = next.repo
  focusConn.value = next.conn
  focusIssue.value = next.issue
  focusKB.value = next.kb
  focusWS.value = next.ws
}

/**
 * 统一 SPA 导航入口：更新响应式视图焦点状态并同步浏览器 History 栈。
 * 为避免污染其他视图的筛选上下文，仅保留目标 `tab` 对应的参数字段，其余字段重置为空。
 */
function navigateTo(
  tab: Tab,
  opts?: {
    taskId?: string
    section?: string
    repo?: string
    conn?: string
    issue?: string
    kb?: string
    ws?: string
    replace?: boolean
  },
) {
  const next: RouteState = {
    tab,
    taskId: tab === 'tasks' ? (opts?.taskId ?? '') : '',
    section: tab === 'settings' ? (opts?.section ?? '') : '',
    repo: tab === 'repos' ? (opts?.repo ?? '') : '',
    conn: tab === 'repos' || tab === 'integrations' ? (opts?.conn ?? '') : '',
    issue: tab === 'integrations' ? (opts?.issue ?? '') : '',
    kb: tab === 'knowledge' ? (opts?.kb ?? '') : '',
    ws: tab === 'agents' ? (opts?.ws ?? '') : '',
  }
  const targetURL = buildURL(next)
  const currentURL = window.location.pathname + window.location.search

  activeTab.value = next.tab
  focusTaskId.value = next.taskId
  settingsSection.value = next.section
  focusRepo.value = next.repo
  focusConn.value = next.conn
  focusIssue.value = next.issue
  focusKB.value = next.kb
  focusWS.value = next.ws

  if (typeof window !== 'undefined' && currentURL !== targetURL) {
    if (opts?.replace) {
      window.history.replaceState(next, '', targetURL)
    } else {
      window.history.pushState(next, '', targetURL)
    }
  }
}

onMounted(() => {
  if (typeof window !== 'undefined') {
    const curState: RouteState = {
      tab: activeTab.value,
      taskId: focusTaskId.value,
      section: settingsSection.value,
      repo: focusRepo.value,
      conn: focusConn.value,
      issue: focusIssue.value,
      kb: focusKB.value,
      ws: focusWS.value,
    }
    const normalized = buildURL(curState)
    if (window.location.pathname === '/' || window.location.pathname === '') {
      window.history.replaceState(curState, '', normalized)
    }
    window.addEventListener('popstate', syncFromLocation)
    window.addEventListener('click', handleDocClick)
    window.addEventListener('keydown', handleGlobalKeydown)
    document.addEventListener('mouseover', handleHelpTipEnter, true)
    document.addEventListener('mouseout', handleHelpTipLeave, true)
    document.addEventListener('focusin', handleHelpTipEnter, true)
    document.addEventListener('focusout', handleHelpTipLeave, true)
    window.addEventListener('scroll', hideHelpTip, true)
  }
  bootstrap()
})

onUnmounted(() => {
  if (typeof window !== 'undefined') {
    window.removeEventListener('popstate', syncFromLocation)
    window.removeEventListener('click', handleDocClick)
    window.removeEventListener('keydown', handleGlobalKeydown)
    document.removeEventListener('mouseover', handleHelpTipEnter, true)
    document.removeEventListener('mouseout', handleHelpTipLeave, true)
    document.removeEventListener('focusin', handleHelpTipEnter, true)
    document.removeEventListener('focusout', handleHelpTipLeave, true)
    window.removeEventListener('scroll', hideHelpTip, true)
  }
})

const helpTooltip = ref<{
  visible: boolean
  text: string
  left: number
  top: number
  placement: 'top' | 'bottom'
}>({
  visible: false,
  text: '',
  left: 0,
  top: 0,
  placement: 'top',
})

function findHelpTipEl(target: EventTarget | null): HTMLElement | null {
  if (!(target instanceof Element)) return null
  return target.closest('.help-tip') as HTMLElement | null
}

function handleHelpTipEnter(ev: Event) {
  const el = findHelpTipEl(ev.target)
  if (!el) return
  const rawTitle = el.getAttribute('title')
  if (rawTitle) {
    el.setAttribute('data-tip', rawTitle)
    el.removeAttribute('title')
  }
  const text = (el.getAttribute('data-tip') || '').trim()
  if (!text) return
  const rect = el.getBoundingClientRect()
  const vw = window.innerWidth || 1280
  const halfMax = 168
  const centerX = rect.left + rect.width / 2
  const left = Math.min(Math.max(centerX, halfMax + 12), Math.max(halfMax + 12, vw - halfMax - 12))
  const showBelow = rect.top < 110
  helpTooltip.value = {
    visible: true,
    text,
    left,
    top: showBelow ? rect.bottom + 8 : rect.top - 8,
    placement: showBelow ? 'bottom' : 'top',
  }
}

function handleHelpTipLeave(ev: Event) {
  const el = findHelpTipEl(ev.target)
  if (!el) return
  helpTooltip.value.visible = false
}

function hideHelpTip() {
  if (helpTooltip.value.visible) {
    helpTooltip.value.visible = false
  }
}

const { preference: themePref, resolvedTheme, setPreference: setThemePref } = useTheme()
const showThemeMenu = ref(false)
const themeMenuRef = ref<HTMLElement | null>(null)

const themeTooltip = computed(() => {
  if (themePref.value === 'system') {
    return `外观：跟随系统（当前${resolvedTheme.value === 'dark' ? '深色' : '浅色'}）`
  }
  return themePref.value === 'dark' ? '外观：深色模式' : '外观：浅色模式'
})

function handleDocClick(ev: MouseEvent) {
  if (!showThemeMenu.value) return
  const el = themeMenuRef.value
  if (el && ev.target instanceof Node && !el.contains(ev.target)) {
    showThemeMenu.value = false
  }
}

function selectTheme(next: ThemePreference) {
  setThemePref(next)
  showThemeMenu.value = false
}

async function bootstrap() {
  loading.value = true
  globalError.value = ''
  try {
    await loadWorkspace()
  } catch (err) {
    globalError.value = err instanceof Error ? err.message : '无法连接 Lagrangian 服务端'
  } finally {
    loading.value = false
  }
}

/**
 * 启动期并发拉取系统配置与星轨快照：
 * 任一接口返回 HTTP 401 时切换至令牌登录屏（`needAuth = true`），而非将其视为服务端宕机错误。
 */
async function loadWorkspace() {
  needAuth.value = false
  authError.value = ''
  try {
    const [cfg, snap] = await Promise.all([api.getConfig(), api.orbitSnapshot()])
    appConfig.value = cfg
    orbit.value = snap
  } catch (err) {
    if (err instanceof APIError && err.status === 401) {
      needAuth.value = true
      return
    }
    throw err
  }
}

async function submitToken() {
  if (!tokenInput.value.trim()) return
  saveToken(tokenInput.value)
  tokenInput.value = ''
  try {
    await loadWorkspace()
    if (needAuth.value) {
      authError.value = '访问令牌无效，请核对后重试。'
    }
  } catch (err) {
    authError.value = err instanceof Error ? err.message : '验证失败'
  }
}

/** 静默刷新星轨快照：供各业务视图在数据变更（`@changed`）后同步更新总览，瞬态失败不阻断当前操作。 */
async function refreshOrbit() {
  try {
    orbit.value = await api.orbitSnapshot()
  } catch {
    // 后台刷新失败时静默忽略，避免打断当前视图交互
  }
}

/** 清空 LocalStorage 中的 API Token 与内存配置，强制回到令牌校验界面。 */
function logout() {
  saveToken('')
  appConfig.value = null
  orbit.value = null
  needAuth.value = true
  authError.value = ''
}

function openTask(taskId: string) {
  navigateTo('tasks', { taskId })
}

function triggerQuickNewTask() {
  navigateTo('tasks')
  createTaskTrigger.value++
}

function openSettings(section = '') {
  navigateTo('settings', { section })
}

function handleOrbitNavigate(
  tab: Tab,
  target?: string | { section?: string; repo?: string; conn?: string; issue?: string; kb?: string; ws?: string },
) {
  if (typeof target === 'string') {
    if (tab === 'settings') {
      openSettings(target)
      return
    }
    navigateTo(tab)
    return
  }
  if (tab === 'settings') {
    openSettings(target?.section || '')
    return
  }
  navigateTo(tab, {
    section: target?.section,
    repo: target?.repo,
    conn: target?.conn,
    issue: target?.issue,
    kb: target?.kb,
    ws: target?.ws,
  })
}
</script>

<template>
  <div v-if="loading" class="center-screen muted">正在连接 Lagrangian…</div>

  <div v-else-if="needAuth" class="center-screen">
    <div class="auth-panel stack">
      <div class="brand-lockup">
        <img src="/Logo.svg" alt="Lagrangian" class="brand-icon" width="24" height="24" />
        <span class="brand-name">Lagrangian</span>
      </div>
      <h2 style="margin: 4px 0 0">输入访问令牌</h2>
      <p class="muted" style="margin: 0">
        当前实例已启用令牌鉴权，请输入初始化时生成的访问令牌。
      </p>
      <FloatingToast :error="authError" @clear-error="authError = ''" />
      <input v-model="tokenInput" type="password" placeholder="输入访问令牌…" @keyup.enter="submitToken" />
      <button class="primary" style="width: 100%; padding: 10px 16px" @click="submitToken">
        验证并进入
      </button>
    </div>
  </div>

  <div v-else-if="appConfig" class="app-shell">
    <header class="topbar">
      <button class="brand-btn" @click="navigateTo('orbit')">
        <img src="/Logo.svg" alt="Lagrangian" class="brand-icon" width="24" height="24" />
        <span class="brand-name">Lagrangian</span>
      </button>

      <nav class="top-nav" aria-label="主导航">
        <div class="nav-group" role="group" aria-label="日常工作">
          <button
            v-for="item in primaryNavItems"
            :key="item.key"
            class="nav-link"
            :class="{ active: activeTab === item.key }"
            @click="navigateTo(item.key)"
          >
            {{ item.label }}
          </button>
        </div>
        <span class="nav-divider" aria-hidden="true"></span>
        <div class="nav-group" role="group" aria-label="沉淀与自动">
          <button
            v-for="item in secondaryNavItems"
            :key="item.key"
            class="nav-link"
            :class="{ active: activeTab === item.key }"
            @click="navigateTo(item.key)"
          >
            {{ item.label }}
          </button>
        </div>
      </nav>

      <div class="top-actions">
        <button
          class="ghost"
          style="padding: 5px 10px; font-size: 12px; border: 1px solid var(--border); gap: 6px"
          title="全局跨实体检索（快捷键 ⌘K / Ctrl+K）"
          @click="showCommandPalette = true"
        >
          <span>搜索</span>
          <span class="muted" style="font-size: 11px">⌘K</span>
        </button>
        <button class="primary cta-btn" @click="triggerQuickNewTask">
          <PhPlus :size="15" weight="bold" />
          <span>新建任务</span>
        </button>
        <div ref="themeMenuRef" class="theme-picker">
          <button
            class="icon-btn"
            :class="{ active: showThemeMenu }"
            :title="themeTooltip"
            :aria-label="themeTooltip"
            @click.stop="showThemeMenu = !showThemeMenu"
          >
            <PhMonitor v-if="themePref === 'system'" :size="18" weight="regular" />
            <PhSun v-else-if="themePref === 'light'" :size="18" weight="regular" />
            <PhMoon v-else :size="18" weight="regular" />
          </button>
          <div v-if="showThemeMenu" class="theme-menu" role="menu">
            <button
              class="theme-opt"
              :class="{ active: themePref === 'system' }"
              role="menuitemradio"
              :aria-checked="themePref === 'system'"
              @click="selectTheme('system')"
            >
              <PhMonitor :size="15" />
              <span>跟随系统</span>
              <PhCheck v-if="themePref === 'system'" :size="14" class="theme-check" />
            </button>
            <button
              class="theme-opt"
              :class="{ active: themePref === 'light' }"
              role="menuitemradio"
              :aria-checked="themePref === 'light'"
              @click="selectTheme('light')"
            >
              <PhSun :size="15" />
              <span>浅色模式</span>
              <PhCheck v-if="themePref === 'light'" :size="14" class="theme-check" />
            </button>
            <button
              class="theme-opt"
              :class="{ active: themePref === 'dark' }"
              role="menuitemradio"
              :aria-checked="themePref === 'dark'"
              @click="selectTheme('dark')"
            >
              <PhMoon :size="15" />
              <span>深色模式</span>
              <PhCheck v-if="themePref === 'dark'" :size="14" class="theme-check" />
            </button>
          </div>
        </div>
        <button
          class="icon-btn"
          :class="{ active: activeTab === 'settings' }"
          title="接入与设置"
          aria-label="接入与设置"
          @click="openSettings()"
        >
          <PhGearSix :size="19" :weight="activeTab === 'settings' ? 'fill' : 'regular'" />
        </button>
        <button
          v-if="appConfig.server.auth_enabled"
          class="icon-btn danger-hover"
          title="退出登录"
          aria-label="退出登录"
          @click="logout"
        >
          <PhSignOut :size="18" weight="regular" />
        </button>
      </div>
    </header>

    <main class="main-content" :class="{ 'full-bleed': activeTab === 'orbit' }">
      <FloatingToast :error="globalError" @clear-error="globalError = ''" />

      <OrbitView
        v-if="activeTab === 'orbit'"
        :snapshot="orbit"
        :config="appConfig"
        :loading="false"
        @refresh="refreshOrbit"
        @open-task="openTask"
        @navigate="handleOrbitNavigate"
        @config-updated="(cfg) => { appConfig = cfg; refreshOrbit() }"
      />

      <TasksView
        v-else-if="activeTab === 'tasks'"
        :config="appConfig"
        :initial-task-id="focusTaskId"
        :initial-detail-tab="focusTaskTab"
        :initial-detail-tab-seq="focusTaskTabSeq"
        :create-trigger="createTaskTrigger"
        @changed="refreshOrbit"
        @launch-template="launchTemplateFromTask"
      />

      <ReposView
        v-else-if="activeTab === 'repos'"
        :initial-repo="focusRepo"
        :initial-connection-id="focusConn"
        @changed="refreshOrbit"
        @open-task="openTask"
        @open-settings="openSettings('code_host')"
      />

      <IntegrationsView
        v-else-if="activeTab === 'integrations'"
        :initial-connection-id="focusConn"
        :initial-issue-key="focusIssue"
        @changed="refreshOrbit"
        @open-settings="openSettings('issue_tracker')"
        @launch-batch-runner="launchBatchRunnerFromIssues"
      />

      <KnowledgeView
        v-else-if="activeTab === 'knowledge'"
        :initial-kb-id="focusKB"
        @changed="refreshOrbit"
        @open-settings="openSettings('knowledge_base')"
      />

      <AgentsView
        v-else-if="activeTab === 'agents'"
        :initial-workstation-id="focusWS"
        @changed="refreshOrbit"
        @open-task="openTask"
        @open-settings="openSettings('agent_source')"
      />

      <RunnerView
        v-else-if="activeTab === 'runner'"
        :initial-batch-issues="pendingBatchIssues"
        :initial-template-launch="pendingTemplateLaunch"
        @consumed-batch-issues="pendingBatchIssues = []"
        @consumed-template-launch="pendingTemplateLaunch = null"
        @changed="refreshOrbit"
        @open-task="openTask"
        @open-settings="openSettings('auto_runner')"
      />

      <ReportsView
        v-else-if="activeTab === 'reports'"
        @changed="refreshOrbit"
        @open-settings="openSettings('llm_provider')"
      />

      <SettingsView
        v-else
        :config="appConfig"
        :orbit-snapshot="orbit"
        :initial-section="settingsSection"
        @updated="(cfg) => { appConfig = cfg; refreshOrbit() }"
        @changed="refreshOrbit"
      />
    </main>
  </div>

  <div v-else class="center-screen">
    <div class="error-banner">{{ globalError || '无法加载 Lagrangian 工作台' }}</div>
  </div>

  <ConfirmDialog />
  <div
    v-if="helpTooltip.visible"
    class="help-tip-popover"
    :class="`is-${helpTooltip.placement}`"
    :style="{ left: `${helpTooltip.left}px`, top: `${helpTooltip.top}px` }"
    role="tooltip"
  >
    {{ helpTooltip.text }}
  </div>
  <CommandPalette
    :open="showCommandPalette"
    @close="showCommandPalette = false"
    @select="handleGlobalSearchSelect"
  />
</template>

<style scoped>
.center-screen {
  min-height: 100vh;
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 24px;
}

.help-tip-popover {
  position: fixed;
  z-index: 10050;
  width: max-content;
  max-width: 320px;
  padding: 8px 11px;
  border-radius: 8px;
  background: var(--bg-elevated, var(--bg-panel));
  border: 1px solid var(--hairline-strong, var(--hairline));
  box-shadow: var(--overlay-shadow, 0 10px 28px rgba(0, 0, 0, 0.35));
  color: var(--text-primary);
  font-size: 12px;
  line-height: 1.5;
  white-space: normal;
  word-break: break-word;
  pointer-events: none;
}

.help-tip-popover.is-top {
  transform: translate(-50%, -100%);
}

.help-tip-popover.is-bottom {
  transform: translate(-50%, 0);
}

.auth-panel {
  width: 380px;
  background: var(--bg-panel);
  border-radius: var(--radius-lg);
  padding: 28px;
}

.app-shell {
  min-height: 100vh;
  display: flex;
  flex-direction: column;
  background: var(--bg-canvas);
}

.topbar {
  height: 58px;
  padding: 0 28px;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 24px;
  background: var(--bg-canvas);
  border-bottom: 1px solid var(--hairline);
  position: sticky;
  top: 0;
  z-index: 20;
}

.brand-btn,
.brand-lockup {
  display: inline-flex;
  align-items: center;
  gap: 10px;
  background: transparent;
  padding: 4px 0;
  color: var(--text-primary);
}

.brand-btn:hover {
  background: transparent;
}

.brand-icon {
  width: 24px;
  height: 24px;
  display: block;
  flex-shrink: 0;
}

.brand-name {
  font-size: 16px;
  font-weight: 600;
  letter-spacing: -0.01em;
}

.top-nav {
  display: flex;
  align-items: center;
  gap: 18px;
  height: 100%;
  overflow-x: auto;
  scrollbar-width: none;
}

.nav-group {
  display: flex;
  align-items: stretch;
  gap: 22px;
  height: 100%;
}

.nav-divider {
  width: 1px;
  height: 18px;
  background: var(--hairline-strong);
  flex-shrink: 0;
}

.top-nav::-webkit-scrollbar {
  display: none;
}

.nav-link {
  position: relative;
  background: transparent;
  border-radius: 0;
  padding: 0 2px;
  height: 100%;
  font-size: 14px;
  font-weight: 500;
  color: var(--text-secondary);
  white-space: nowrap;
}

.nav-link:hover {
  background: transparent;
  color: var(--text-primary);
}

.nav-link.active {
  color: var(--text-primary);
  font-weight: 600;
}

.nav-link.active::after {
  content: '';
  position: absolute;
  left: 0;
  right: 0;
  bottom: 0;
  height: 2px;
  background: var(--text-primary);
  border-radius: 2px 2px 0 0;
}

.top-actions {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-shrink: 0;
}

.cta-btn {
  padding: 7px 14px;
  font-size: 14px;
  border-radius: 8px;
}

.icon-btn {
  width: 34px;
  height: 34px;
  padding: 0;
  background: transparent;
  color: var(--text-secondary);
  border-radius: 8px;
}

.icon-btn:hover {
  background: var(--bg-subtle-hover);
  color: var(--text-primary);
}

.icon-btn.active {
  background: var(--bg-hover);
  color: var(--text-primary);
}

.theme-picker {
  position: relative;
}

.theme-menu {
  position: absolute;
  top: calc(100% + 8px);
  right: 0;
  min-width: 146px;
  padding: 6px;
  border-radius: 10px;
  background: var(--overlay-surface);
  border: 1px solid var(--hairline-strong);
  box-shadow: var(--overlay-shadow);
  backdrop-filter: blur(12px);
  display: flex;
  flex-direction: column;
  gap: 2px;
  z-index: 60;
}

.theme-opt {
  width: 100%;
  justify-content: flex-start;
  gap: 8px;
  padding: 7px 10px;
  border-radius: 7px;
  background: transparent;
  color: var(--text-secondary);
  font-size: 13px;
  font-weight: 500;
}

.theme-opt:hover {
  background: var(--bg-subtle-hover);
  color: var(--text-primary);
}

.theme-opt.active {
  background: var(--bg-active);
  color: var(--text-primary);
}

.theme-check {
  margin-left: auto;
  color: var(--accent-primary);
}

.icon-btn.danger-hover:hover {
  color: var(--accent-rose);
}

.main-content {
  flex: 1;
  width: 100%;
  max-width: none;
  margin: 0;
  padding: 20px 28px 20px;
}

.main-content.full-bleed {
  max-width: none;
  padding: 0;
  display: flex;
  flex-direction: column;
}

@media (max-width: 1024px) {
  .topbar {
    padding: 0 16px;
    gap: 12px;
  }
  .top-nav {
    gap: 16px;
  }
  .main-content {
    padding: 18px 16px 36px;
  }
}
</style>
