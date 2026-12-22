<script setup lang="ts">
/**
 * RunnerSettingsPanel — 自动执行引擎与外部编排平台综合设置面板
 *
 * 契约边界：
 * - Props：`config` 当前全局配置（含 `components.runner` 并发上限、执行窗口、静默提问窗口与 Worktree 目录）。
 * - Emits：`updated` 在全局运行参数更新后回传最新 `AppConfig`；`changed` 在执行器或外部编排连接增删改后通知父级刷新状态。
 * - 核心职责：管理全局调度参数、本地/跨机 AI 执行器（含 Codex 权限档位预设、环境体检、模型实测与一键修复）以及外部编排平台连接。
 */
import { onMounted, ref, watch } from 'vue'
import { api } from '../api/client'
import FloatingToast from './FloatingToast.vue'
import { askConfirm } from '../utils/confirm'
import type {
  AgentRunner,
  AppConfig,
  IntegrationConnection,
  RunnerCheckItem,
  RunnerHealthCheckResult,
  WorkstationSummary,
} from '../types/models'

const CODEX_PRESETS = {
  workspace_only: 'codex exec --sandbox workspace-write -c approval_policy=never -C {worktree} "{prompt}"',
  workspace_net:
    'codex exec --sandbox workspace-write -c approval_policy=never -c sandbox_workspace_write.network_access=true -C {worktree} "{prompt}"',
  full_access: 'codex exec --sandbox danger-full-access -c approval_policy=never -C {worktree} "{prompt}"',
} as const

type CodexPermissionTier = 'workspace_only' | 'workspace_net' | 'full_access' | 'custom'

const CODEX_TIER_OPTIONS: {
  id: Exclude<CodexPermissionTier, 'custom'>
  title: string
  tag: string
  desc: string
}[] = [
  {
    id: 'workspace_only',
    title: '仅代码目录（离线隔离）',
    tag: '最严格',
    desc: '只允许读写当前任务 Worktree，禁止出站网络；适合纯本地代码分析与单测修复。',
  },
  {
    id: 'workspace_net',
    title: '代码目录隔离 + 开放联网',
    tag: '推荐默认',
    desc: '文件写入仍限制在任务 Worktree 内，允许访问工单、接口、测试环境与拉取依赖。',
  },
  {
    id: 'full_access',
    title: '完全宿主机访问',
    tag: '浏览器 / SSH / 推送',
    desc: '允许调用本机无头浏览器截图、SSH 连接测试机、Git 推送及跨目录环境操作。',
  },
]

// 通过命令特征反向识别 Codex 沙箱权限档位，实现预设单选卡片与自由编辑命令模板的双向同步
function detectCodexTier(tpl: string): CodexPermissionTier {
  const low = (tpl || '').toLowerCase()
  if (low.includes('danger-full-access') || low.includes('dangerously-bypass-approvals-and-sandbox')) {
    return 'full_access'
  }
  if (low.includes('network_access=true')) {
    return 'workspace_net'
  }
  if (low.includes('workspace-write') || low.includes('--full-auto')) {
    return 'workspace_only'
  }
  return 'custom'
}

function runnerPermissionSummary(r: AgentRunner): { text: string; tone: 'ok' | 'warn' | 'muted' } {
  const isCodex =
    r.driver === 'codex_cli' || (r.command_template || '').trim().toLowerCase().startsWith('codex')
  if (!isCodex) {
    return { text: '自定义命令', tone: 'muted' }
  }
  const tier = detectCodexTier(r.command_template)
  if (tier === 'full_access') return { text: '完全宿主机访问', tone: 'ok' }
  if (tier === 'workspace_net') return { text: '目录隔离 + 联网', tone: 'ok' }
  if (tier === 'workspace_only') return { text: '目录隔离（断网）', tone: 'warn' }
  return { text: '自定义命令', tone: 'muted' }
}

const props = defineProps<{
  config: AppConfig
}>()

const emit = defineEmits<{
  (e: 'updated', cfg: AppConfig): void
  (e: 'changed'): void
}>()

const savingConfig = ref(false)
const runnerBusy = ref(false)
const okMsg = ref('')
const errMsg = ref('')

const runners = ref<AgentRunner[]>([])
const workstations = ref<WorkstationSummary[]>([])
const orchConns = ref<IntegrationConnection[]>([])
const orchBusy = ref(false)
const orchTestingId = ref('')
const orchSyncingId = ref('')
const showOrchModal = ref(false)
const editingOrchId = ref('')
const orchDraftTesting = ref(false)
const orchDraftResult = ref<{ ok: boolean; text: string } | null>(null)
const orchForm = ref({
  driver: 'multica',
  name: '',
  base_url: '',
  app_url: '',
  secret: '',
  workspaces: '',
  sync_created_by_me: true,
  sync_assigned_to_me: true,
  sync_window_days: 14,
  agent_filter: '',
  project_filter: '',
  autopilot_filter: '',
  enabled: true,
})

function orchDriverLabel(driver: string): string {
  if (driver === 'multica') return 'Multica'
  return driver || '外部编排平台'
}

const healthMap = ref<Record<string, RunnerHealthCheckResult>>({})
const checkingId = ref('')
const probingModelId = ref('')
const fixingKey = ref('')

const runnerCfg = ref({
  enabled: props.config.components.runner?.enabled ?? true,
  max_concurrent: props.config.components.runner?.max_concurrent ?? 1,
  default_window: props.config.components.runner?.default_window || '23:00-07:00',
  worktree_base_dir: props.config.components.runner?.worktree_base_dir || '',
  notify_bot_role: props.config.components.runner?.notify_bot_role || 'report',
  ask_window: props.config.components.runner?.ask_window || '',
  ask_digest_time: props.config.components.runner?.ask_digest_time || '09:30',
})

watch(
  () => props.config.components.runner,
  (next) => {
    if (!next) return
    runnerCfg.value = {
      enabled: next.enabled,
      max_concurrent: next.max_concurrent || 1,
      default_window: next.default_window || '23:00-07:00',
      worktree_base_dir: next.worktree_base_dir || '',
      notify_bot_role: next.notify_bot_role || 'report',
      ask_window: next.ask_window || '',
      ask_digest_time: next.ask_digest_time || '09:30',
    }
  },
  { deep: true },
)

const editingRunnerId = ref('')
const codexTier = ref<CodexPermissionTier>('workspace_net')
const runnerForm = ref({
  name: '',
  driver: 'codex_cli',
  execution_mode: 'local_runner',
  workstation_id: '',
  command_template: CODEX_PRESETS.workspace_net as string,
  timeout_sec: 1800,
  inactivity_timeout_sec: 600,
  max_concurrent: '' as string | number,
  fallback_runner_ids: [] as string[],
  enabled: true,
})

onMounted(loadData)

async function loadData() {
  try {
    const [rRes, wsRes, oRes] = await Promise.all([
      api.listAgentRunners(),
      api.listWorkstations(),
      api.listConnections('agent_orchestrator').catch(() => ({ connections: [] as IntegrationConnection[] })),
    ])
    runners.value = rRes.runners || []
    workstations.value = wsRes.workstations || []
    orchConns.value = oRes.connections || []
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '加载执行器列表失败'
  }
}

function openCreateOrch() {
  editingOrchId.value = ''
  orchDraftResult.value = null
  orchForm.value = {
    driver: 'multica',
    name: '',
    base_url: '',
    app_url: '',
    secret: '',
    workspaces: '',
    sync_created_by_me: true,
    sync_assigned_to_me: true,
    sync_window_days: 14,
    agent_filter: '',
    project_filter: '',
    autopilot_filter: '',
    enabled: true,
  }
  showOrchModal.value = true
}

function openEditOrch(c: IntegrationConnection) {
  editingOrchId.value = c.id
  orchDraftResult.value = null
  const opts = c.options || {}
  orchForm.value = {
    driver: c.driver || 'multica',
    name: c.name,
    base_url: c.base_url,
    app_url: opts.app_url || '',
    secret: '',
    workspaces: opts.workspaces || '',
    sync_created_by_me: opts.sync_created_by_me !== 'false',
    sync_assigned_to_me: opts.sync_assigned_to_me !== 'false',
    sync_window_days: Math.max(1, Number(opts.sync_window_days) || 14),
    agent_filter: opts.agent_filter || '',
    project_filter: opts.project_filter || '',
    autopilot_filter: opts.autopilot_filter || '',
    enabled: c.enabled,
  }
  showOrchModal.value = true
}

function closeOrchModal() {
  showOrchModal.value = false
  editingOrchId.value = ''
  orchDraftResult.value = null
}

function buildOrchOptions(): Record<string, string> {
  const opts: Record<string, string> = {
    sync_created_by_me: orchForm.value.sync_created_by_me ? 'true' : 'false',
    sync_assigned_to_me: orchForm.value.sync_assigned_to_me ? 'true' : 'false',
    sync_window_days: String(Math.min(180, Math.max(1, Number(orchForm.value.sync_window_days) || 14))),
  }
  if (orchForm.value.app_url.trim()) opts.app_url = orchForm.value.app_url.trim()
  if (orchForm.value.workspaces.trim()) opts.workspaces = orchForm.value.workspaces.trim()
  if (orchForm.value.agent_filter.trim()) opts.agent_filter = orchForm.value.agent_filter.trim()
  if (orchForm.value.project_filter.trim()) opts.project_filter = orchForm.value.project_filter.trim()
  if (orchForm.value.autopilot_filter.trim()) opts.autopilot_filter = orchForm.value.autopilot_filter.trim()
  return opts
}

async function testOrchDraft() {
  const label = orchDriverLabel(orchForm.value.driver)
  if (!orchForm.value.base_url.trim()) {
    orchDraftResult.value = { ok: false, text: `请先填写 ${label} API 服务地址` }
    return
  }
  orchDraftTesting.value = true
  orchDraftResult.value = null
  try {
    const res = await api.testConnectionDraft({
      connection_id: editingOrchId.value || undefined,
      kind: 'agent_orchestrator',
      driver: orchForm.value.driver || 'multica',
      name: orchForm.value.name.trim() || label,
      base_url: orchForm.value.base_url.trim(),
      auth_type: 'pat',
      secret: orchForm.value.secret.trim(),
    })
    orchDraftResult.value = res.ok
      ? { ok: true, text: `连通成功：${res.identity || '已鉴权'}` }
      : { ok: false, text: res.error || '连通性校验失败' }
  } catch (err) {
    orchDraftResult.value = { ok: false, text: err instanceof Error ? err.message : '测试失败' }
  } finally {
    orchDraftTesting.value = false
  }
}

async function saveOrch() {
  const label = orchDriverLabel(orchForm.value.driver)
  if (!orchForm.value.name.trim() || !orchForm.value.base_url.trim()) {
    errMsg.value = '请填写连接名称与 API 服务地址'
    return
  }
  if (!editingOrchId.value && !orchForm.value.secret.trim()) {
    errMsg.value = `请填写 ${label} Personal Access Token`
    return
  }
  orchBusy.value = true
  errMsg.value = ''
  okMsg.value = ''
  try {
    const opts = buildOrchOptions()
    let savedId = editingOrchId.value
    if (editingOrchId.value) {
      await api.updateConnection(editingOrchId.value, {
        name: orchForm.value.name.trim(),
        base_url: orchForm.value.base_url.trim(),
        auth_type: 'pat',
        // 编辑模式下留空 PAT 时传 undefined，保持后端加密库中的既有凭据不被覆盖
        secret: orchForm.value.secret.trim() || undefined,
        options: opts,
        enabled: orchForm.value.enabled,
      })
      okMsg.value = `已更新外部编排平台「${orchForm.value.name.trim()}」。`
    } else {
      const created = await api.createConnection({
        kind: 'agent_orchestrator',
        driver: orchForm.value.driver || 'multica',
        name: orchForm.value.name.trim(),
        base_url: orchForm.value.base_url.trim(),
        auth_type: 'pat',
        secret: orchForm.value.secret.trim(),
        options: opts,
        enabled: orchForm.value.enabled,
      })
      savedId = created.id
      okMsg.value = `已接入外部编排平台「${created.name}」。`
    }
    closeOrchModal()
    await loadData()
    emit('changed')
    // 启用态连接保存后后台异步触发一次即时同步，避免用户等待下一轮定时轮询才能看到外部执行记录
    if (savedId && orchForm.value.enabled) {
      void syncOrchNow(savedId)
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '保存外部编排平台连接失败'
  } finally {
    orchBusy.value = false
  }
}

async function testOrchConn(c: IntegrationConnection) {
  orchTestingId.value = c.id
  errMsg.value = ''
  okMsg.value = ''
  try {
    const res = await api.testConnection(c.id)
    if (res.ok) {
      okMsg.value = `「${c.name}」连通正常：${res.identity || '已鉴权'}`
    } else {
      errMsg.value = `「${c.name}」连通失败：${res.error || '未知错误'}`
    }
    await loadData()
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '测试连接失败'
  } finally {
    orchTestingId.value = ''
  }
}

async function syncOrchNow(connId: string) {
  orchSyncingId.value = connId
  errMsg.value = ''
  try {
    const res = await api.syncExternalRuns(connId)
    if (res.errors && res.errors.length > 0) {
      errMsg.value = `同步部分失败：${res.errors.join('；')}`
    } else {
      okMsg.value = `已同步 ${res.upserted} 条外部执行记录（自动关联任务 ${res.auto_linked} 条）。`
    }
    await loadData()
    emit('changed')
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '同步外部执行记录失败'
  } finally {
    orchSyncingId.value = ''
  }
}

async function deleteOrchConn(c: IntegrationConnection) {
  const ok = await askConfirm({
    title: '删除外部编排平台连接',
    message: `确认删除「${c.name}」？该连接已同步的外部执行记录也会一并清除。`,
    confirmText: '确认删除',
    danger: true,
  })
  if (!ok) return
  errMsg.value = ''
  okMsg.value = ''
  try {
    await api.deleteConnection(c.id)
    okMsg.value = `已删除「${c.name}」。`
    await loadData()
    emit('changed')
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '删除连接失败'
  }
}

function orchFilterSummary(c: IntegrationConnection): string {
  const opts = c.options || {}
  const parts: string[] = []
  if (opts.workspaces) parts.push(`工作区: ${opts.workspaces}`)
  const scopes: string[] = []
  if (opts.sync_created_by_me !== 'false') scopes.push('我创建的')
  if (opts.sync_assigned_to_me !== 'false') scopes.push('指派给我的')
  if (scopes.length > 0) parts.push(scopes.join(' + '))
  if (opts.agent_filter) parts.push(`Agent: ${opts.agent_filter}`)
  if (opts.project_filter) parts.push(`项目: ${opts.project_filter}`)
  if (opts.autopilot_filter) parts.push(`Autopilot: ${opts.autopilot_filter}`)
  parts.push(`近 ${opts.sync_window_days || '14'} 天`)
  return parts.join(' · ')
}

async function checkRunner(r: AgentRunner, probeModel = false) {
  errMsg.value = ''
  if (probeModel) {
    probingModelId.value = r.id
  } else {
    checkingId.value = r.id
  }
  try {
    const res = await api.checkAgentRunner(r.id, probeModel)
    healthMap.value = { ...healthMap.value, [r.id]: res }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '环境体检失败'
  } finally {
    if (probeModel) {
      probingModelId.value = ''
    } else {
      checkingId.value = ''
    }
  }
}

async function fixRunner(r: AgentRunner, item: RunnerCheckItem) {
  if (!item.fix_action) return
  fixingKey.value = `${r.id}:${item.fix_action}`
  errMsg.value = ''
  okMsg.value = ''
  try {
    const res = await api.fixAgentRunner(r.id, item.fix_action)
    healthMap.value = { ...healthMap.value, [r.id]: res.check }
    await loadData()
    emit('changed')
    okMsg.value = `已为「${r.name}」执行：${item.fix_label || item.fix_action}`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '一键修复失败'
  } finally {
    fixingKey.value = ''
  }
}

function checkToneColor(status: string): string {
  if (status === 'ok') return 'var(--accent-emerald)'
  if (status === 'warn') return 'var(--accent-amber)'
  if (status === 'error') return 'var(--accent-rose)'
  return 'var(--accent-primary)'
}

function checkStatusText(status: string): string {
  if (status === 'ok') return '通过'
  if (status === 'warn') return '建议调整'
  if (status === 'error') return '异常'
  return '提示'
}

async function saveRunnerConfig() {
  savingConfig.value = true
  okMsg.value = ''
  errMsg.value = ''
  try {
    const updated = await api.updateComponentConfig('auto_runner', {
      runner: {
        enabled: runnerCfg.value.enabled,
        max_concurrent: Math.max(1, Number(runnerCfg.value.max_concurrent) || 1),
        default_window: runnerCfg.value.default_window.trim() || '23:00-07:00',
        worktree_base_dir: runnerCfg.value.worktree_base_dir.trim(),
        notify_bot_role: runnerCfg.value.notify_bot_role.trim() || 'report',
        ask_window: runnerCfg.value.ask_window.trim(),
        ask_digest_time: runnerCfg.value.ask_digest_time.trim() || '09:30',
      },
    })
    emit('updated', updated)
    emit('changed')
    okMsg.value = updated.components.runner?.enabled
      ? `自主执行引擎已启用（并发上限 ${updated.components.runner.max_concurrent} · 默认窗口 ${updated.components.runner.default_window || '23:00-07:00'}）。`
      : '自主执行引擎后台自动调度已暂停（已入队任务仍可手动触发或稍后恢复）。'
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '保存自主执行引擎配置失败'
  } finally {
    savingConfig.value = false
  }
}

function applyDriverPreset(driver: string) {
  runnerForm.value.driver = driver
  if (driver === 'codex_cli') {
    codexTier.value = 'workspace_net'
    runnerForm.value.command_template = CODEX_PRESETS.workspace_net
  } else if (driver === 'claude_code') {
    runnerForm.value.command_template = 'claude -p "{prompt}" --output-format text'
  } else {
    runnerForm.value.command_template = 'sh -c "cat {prompt_file}"'
  }
}

function selectCodexTier(tier: Exclude<CodexPermissionTier, 'custom'>) {
  codexTier.value = tier
  runnerForm.value.command_template = CODEX_PRESETS[tier]
}

function onCustomTemplateInput() {
  if (runnerForm.value.driver === 'codex_cli') {
    const cur = runnerForm.value.command_template.trim()
    if (cur === CODEX_PRESETS.workspace_only) codexTier.value = 'workspace_only'
    else if (cur === CODEX_PRESETS.workspace_net) codexTier.value = 'workspace_net'
    else if (cur === CODEX_PRESETS.full_access) codexTier.value = 'full_access'
    else codexTier.value = 'custom'
  }
}

const showRunnerModal = ref(false)

function openCreateRunner() {
  resetRunnerForm()
  showRunnerModal.value = true
}

function editRunner(r: AgentRunner) {
  editingRunnerId.value = r.id
  runnerForm.value = {
    name: r.name,
    driver: r.driver,
    execution_mode: r.execution_mode,
    workstation_id: r.workstation_id,
    command_template: r.command_template,
    timeout_sec: r.timeout_sec,
    inactivity_timeout_sec: r.inactivity_timeout_sec || 600,
    max_concurrent: r.max_concurrent && r.max_concurrent > 0 ? r.max_concurrent : '',
    fallback_runner_ids: [...(r.fallback_runner_ids || [])],
    enabled: r.enabled,
  }
  codexTier.value = r.driver === 'codex_cli' ? detectCodexTier(r.command_template) : 'custom'
  showRunnerModal.value = true
}

function toggleFallbackRunner(id: string) {
  const idx = runnerForm.value.fallback_runner_ids.indexOf(id)
  if (idx >= 0) {
    runnerForm.value.fallback_runner_ids.splice(idx, 1)
  } else {
    runnerForm.value.fallback_runner_ids.push(id)
  }
}

function runnerNameById(id: string): string {
  return runners.value.find((x) => x.id === id)?.name || id
}

function resetRunnerForm() {
  editingRunnerId.value = ''
  showRunnerModal.value = false
  codexTier.value = 'workspace_net'
  runnerForm.value = {
    name: '',
    driver: 'codex_cli',
    execution_mode: 'local_runner',
    workstation_id: '',
    command_template: CODEX_PRESETS.workspace_net,
    timeout_sec: 1800,
    inactivity_timeout_sec: 600,
    max_concurrent: '',
    fallback_runner_ids: [],
    enabled: true,
  }
}

async function saveRunner() {
  if (!runnerForm.value.name.trim()) {
    errMsg.value = '请填写执行器名称'
    return
  }
  runnerBusy.value = true
  okMsg.value = ''
  errMsg.value = ''
  try {
    const rawConc = runnerForm.value.max_concurrent
    const parsedConc =
      rawConc === '' || rawConc === null || rawConc === undefined
        ? 0
        : Math.max(0, Math.floor(Number(rawConc) || 0))
    const payload = {
      name: runnerForm.value.name.trim(),
      driver: runnerForm.value.driver,
      execution_mode: runnerForm.value.execution_mode,
      // 仅远端 Worker 模式携带 workstation_id，防止切回本机执行时残留旧节点绑定导致调度误路由
      workstation_id:
        runnerForm.value.execution_mode === 'remote_worker'
          ? runnerForm.value.workstation_id.trim()
          : '',
      command_template: runnerForm.value.command_template.trim(),
      timeout_sec: Number(runnerForm.value.timeout_sec) || 1800,
      inactivity_timeout_sec: Math.max(60, Number(runnerForm.value.inactivity_timeout_sec) || 600),
      max_concurrent: parsedConc,
      // 过滤指向自身的 ID，避免配置出自循环的备用执行器链
      fallback_runner_ids: runnerForm.value.fallback_runner_ids.filter((fid) => fid !== editingRunnerId.value),
      enabled: runnerForm.value.enabled,
    }
    let savedId = editingRunnerId.value
    if (editingRunnerId.value) {
      await api.updateAgentRunner(editingRunnerId.value, payload)
      okMsg.value = `已更新执行器「${payload.name}」。`
    } else {
      const created = await api.createAgentRunner(payload)
      savedId = created.id
      okMsg.value = `已注册执行器「${payload.name}」。`
    }
    resetRunnerForm()
    await loadData()
    emit('changed')
    // 保存后自动触发一次零模型消耗的环境体检，第一时间反馈 CLI 路径或权限配置问题
    const saved = runners.value.find((item) => item.id === savedId)
    if (saved) {
      void checkRunner(saved, false)
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '保存执行器失败'
  } finally {
    runnerBusy.value = false
  }
}

async function toggleRunnerEnabled(r: AgentRunner) {
  errMsg.value = ''
  try {
    await api.updateAgentRunner(r.id, { enabled: !r.enabled })
    await loadData()
    emit('changed')
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '切换执行器状态失败'
  }
}

async function deleteRunner(r: AgentRunner) {
  const ok = await askConfirm({
    title: '删除执行器',
    message: `确认删除执行器「${r.name}」？`,
    confirmText: '确认删除',
    danger: true,
  })
  if (!ok) return
  errMsg.value = ''
  try {
    await api.deleteAgentRunner(r.id)
    okMsg.value = `已删除执行器「${r.name}」。`
    if (editingRunnerId.value === r.id) resetRunnerForm()
    await loadData()
    emit('changed')
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '删除执行器失败'
  }
}
</script>

<template>
  <div class="stack" style="gap: 14px">
    <FloatingToast
      :error="errMsg"
      :notice="okMsg"
      @clear-error="errMsg = ''"
      @clear-notice="okMsg = ''"
    />

    <!-- 1. Global Runner Engine Settings -->
    <div class="sys-group">
      <div class="sys-group-head">
        <strong>自动执行总开关与运行参数</strong>
        <div class="row" style="gap: 10px">
          <button class="primary" :disabled="savingConfig" @click="saveRunnerConfig">
            {{ savingConfig ? '保存中…' : '保存设置' }}
          </button>
          <label class="sys-toggle" aria-label="启用后台自动调度">
            <input v-model="runnerCfg.enabled" type="checkbox" />
            <span class="sys-toggle-track"></span>
          </label>
        </div>
      </div>

      <div class="sys-group-rows" :class="{ 'is-disabled': !runnerCfg.enabled }">
        <div class="sys-row">
          <div class="sys-row-label">
            <span>同时执行的任务上限</span>
          </div>
          <div class="sys-row-control">
            <input v-model.number="runnerCfg.max_concurrent" type="number" min="1" max="8" class="sys-ctrl-xs tabular" />
          </div>
        </div>
        <div class="sys-row">
          <div class="sys-row-label">
            <span>默认定时窗口</span>
            <span class="help-tip" title="空闲时段窗口，例如夜间 23:00-07:00，留空表示不限制。">?</span>
          </div>
          <div class="sys-row-control">
            <input v-model="runnerCfg.default_window" class="sys-ctrl-md sys-mono" placeholder="23:00-07:00" />
          </div>
        </div>
        <div class="sys-row">
          <div class="sys-row-label">
            <span>隔离分支工作目录</span>
            <span class="help-tip" title="Git Worktree 隔离目录根路径，留空使用系统默认目录。">?</span>
          </div>
          <div class="sys-row-control">
            <input v-model="runnerCfg.worktree_base_dir" class="sys-ctrl-lg sys-mono" placeholder="留空使用默认隔离目录" />
          </div>
        </div>
        <div class="sys-row">
          <div class="sys-row-label">
            <span>完成后通知机器人角色</span>
          </div>
          <div class="sys-row-control">
            <input v-model="runnerCfg.notify_bot_role" class="sys-ctrl-sm sys-mono" placeholder="report" />
          </div>
        </div>
        <div class="sys-row">
          <div class="sys-row-label">
            <span>允许机器人主动提问时段</span>
            <span class="help-tip" title="支持跨午夜如 09:30-00:30，留空全天允许；超出该时段遇到人工决策将挂起留存并释放队列。">?</span>
          </div>
          <div class="sys-row-control">
            <input v-model="runnerCfg.ask_window" class="sys-ctrl-md sys-mono" placeholder="例如 09:30-00:30" />
          </div>
        </div>
        <div class="sys-row">
          <div class="sys-row-label">
            <span>静默期留存问题汇总时间</span>
            <span class="help-tip" title="到达该时间且进入允许提问时段后，通过机器人一次性汇总推送所有留存问题。">?</span>
          </div>
          <div class="sys-row-control">
            <input v-model="runnerCfg.ask_digest_time" class="sys-ctrl-xs sys-mono tabular" placeholder="09:30" />
          </div>
        </div>
      </div>
    </div>

    <!-- 2. Registered Runners List -->
    <div class="sys-group">
      <div class="sys-group-head">
        <strong>已注册 AI 执行器 ({{ runners.length }})</strong>
        <button class="primary" @click="openCreateRunner">+ 添加执行器</button>
      </div>

      <div v-if="runners.length === 0" class="sys-empty">
        尚未添加执行器，点击右上角「+ 添加执行器」接入 Codex / Claude Code 等工具。
      </div>

      <div v-for="r in runners" :key="r.id" class="sys-item">
        <div class="row" style="justify-content: space-between; gap: 8px; flex-wrap: wrap">
          <div class="row" style="gap: 6px; flex-wrap: wrap">
            <strong>{{ r.name }}</strong>
            <span class="badge">{{ r.driver === 'codex_cli' ? 'Codex' : r.driver === 'claude_code' ? 'Claude Code' : '通用命令' }}</span>
            <span class="badge">
              {{ r.execution_mode === 'remote_worker' ? '开发机执行：' + r.workstation_id : '本机直接执行' }}
            </span>
            <span
              class="badge"
              :style="{
                color:
                  runnerPermissionSummary(r).tone === 'warn'
                    ? 'var(--accent-amber)'
                    : runnerPermissionSummary(r).tone === 'ok'
                      ? 'var(--accent-primary)'
                      : 'var(--text-secondary)',
              }"
            >
              {{ runnerPermissionSummary(r).text }}
            </span>
            <span class="badge" :style="{ color: r.enabled ? 'var(--accent-emerald)' : 'var(--accent-rose)' }">
              {{ r.enabled ? '已启用' : '已停用' }}
            </span>
            <span class="badge" style="font-size: 11.5px">
              静默上限 {{ r.inactivity_timeout_sec || 600 }}s
            </span>
            <span
              v-if="r.fallback_runner_ids && r.fallback_runner_ids.length > 0"
              class="badge"
              style="font-size: 11.5px; color: var(--accent-primary)"
            >
              备用链：{{ r.fallback_runner_ids.map(runnerNameById).join(' → ') }}
            </span>
          </div>
          <div class="row" style="gap: 6px; flex-wrap: wrap">
            <button
              class="ghost"
              :disabled="checkingId === r.id || probingModelId === r.id"
              @click="checkRunner(r, false)"
            >
              {{ checkingId === r.id ? '体检中…' : '环境体检' }}
            </button>
            <button
              v-if="r.execution_mode === 'local_runner'"
              class="ghost"
              :disabled="checkingId === r.id || probingModelId === r.id"
              @click="checkRunner(r, true)"
            >
              {{ probingModelId === r.id ? '实测中…' : '模型实测' }}
            </button>
            <button class="ghost" @click="toggleRunnerEnabled(r)">
              {{ r.enabled ? '停用' : '启用' }}
            </button>
            <button class="ghost" @click="editRunner(r)">编辑</button>
            <button class="ghost danger" @click="deleteRunner(r)">删除</button>
          </div>
        </div>
        <div class="muted" style="font-size: 12px; margin-top: 4px">
          并发：{{
            r.max_concurrent && r.max_concurrent > 0
              ? `单执行器上限 ${r.max_concurrent}`
              : `跟随全局（${runnerCfg.max_concurrent}）`
          }}
          · 超时：{{ r.timeout_sec }} 秒 · 命令：<code>{{ r.command_template }}</code>
        </div>

        <div v-if="healthMap[r.id]" class="health-panel">
          <div
            v-for="item in healthMap[r.id].checks"
            :key="item.id"
            class="health-row"
          >
            <span class="health-dot" :style="{ background: checkToneColor(item.status) }" />
            <div class="health-copy">
              <div class="health-head">
                <strong>{{ item.label }}</strong>
                <span class="health-status" :style="{ color: checkToneColor(item.status) }">
                  {{ checkStatusText(item.status) }}
                </span>
              </div>
              <div class="muted health-detail">{{ item.detail }}</div>
            </div>
            <button
              v-if="item.fix_action"
              class="ghost health-fix-btn"
              :disabled="fixingKey === `${r.id}:${item.fix_action}`"
              @click="fixRunner(r, item)"
            >
              {{ fixingKey === `${r.id}:${item.fix_action}` ? '执行中…' : item.fix_label || '一键修复' }}
            </button>
          </div>
        </div>
      </div>
    </div>

    <!-- 3. External Agent Orchestrator Connections -->
    <div class="sys-group">
      <div class="sys-group-head">
        <div class="row" style="gap: 4px">
          <strong>外部编排平台回流（{{ orchConns.length }}）</strong>
          <span
            class="help-tip"
            title="定时拉取外部 Agent 编排平台的执行记录与结论，统一呈现于「自动执行 → 执行记录」并纳入日报/周报。"
          >?</span>
        </div>
        <button class="primary" @click="openCreateOrch">+ 接入外部编排平台</button>
      </div>

      <div v-if="orchConns.length === 0" class="sys-empty">
        尚未接入外部编排平台。
      </div>

      <div v-for="c in orchConns" :key="c.id" class="sys-item">
        <div class="row" style="justify-content: space-between; align-items: center; gap: 10px; flex-wrap: wrap">
          <div class="row" style="gap: 8px; flex-wrap: wrap; align-items: center">
            <strong>{{ c.name }}</strong>
            <span class="badge">{{ c.driver }}</span>
            <span class="pill" :class="c.enabled ? (c.last_error ? 'st-err' : 'st-ok') : 'st-muted'">
              {{ !c.enabled ? '已停用' : c.last_error ? '异常' : '已启用' }}
            </span>
          </div>
          <div class="row" style="gap: 6px; flex-wrap: wrap">
            <button
              class="ghost"
              :disabled="orchTestingId === c.id"
              @click="testOrchConn(c)"
            >
              {{ orchTestingId === c.id ? '测试中…' : '测试连通' }}
            </button>
            <button
              class="ghost"
              :disabled="orchSyncingId === c.id"
              @click="syncOrchNow(c.id)"
            >
              {{ orchSyncingId === c.id ? '同步中…' : '立即同步' }}
            </button>
            <button class="ghost" @click="openEditOrch(c)">编辑</button>
            <button class="danger" @click="deleteOrchConn(c)">删除</button>
          </div>
        </div>
        <div class="muted" style="font-size: 12px; display: flex; flex-wrap: wrap; gap: 6px 12px">
          <span>API: <code>{{ c.base_url }}</code></span>
          <span v-if="c.options?.app_url">Web: <code>{{ c.options.app_url }}</code></span>
          <span>{{ orchFilterSummary(c) }}</span>
        </div>
        <div v-if="c.last_error" style="font-size: 12px; color: var(--accent-rose)">
          最近错误：{{ c.last_error }}
        </div>
      </div>

      <details class="lg-disclosure">
        <summary>可选：为外部编排 Agent 挂载 Lagrangian MCP（主动上传报告附件 / 进展）</summary>
        <div class="lg-disclosure-body" style="gap: 8px">
          <span class="muted" style="font-size: 12px">
            服务端定时拉取已能兜底采集全部状态与结论；若需要外部执行 Agent 主动上传离线测试报告附件或细粒度步骤，可在其 MCP 配置中加入：
          </span>
          <pre class="code-box">{
  "mcpServers": {
    "lagrangian": {
      "command": "lagrangian-mcp",
      "args": ["--server", "http://&lt;Lagrangian服务地址&gt;:19000", "--token", "&lt;MCP客户端令牌&gt;"]
    }
  }
}</pre>
        </div>
      </details>
    </div>

    <!-- 4. Collapsible Remote Worker Guide -->
    <details class="lg-disclosure">
      <summary>在个人开发机上挂载远端执行节点（可选）</summary>
      <div class="lg-disclosure-body">
        <span class="muted" style="font-size: 12px">
          如果代码仓库在个人电脑而非服务端，在开发机运行以下命令即可自动认领服务端派发的任务：
        </span>
        <pre class="code-box">lagrangian-agent --worker --worker-interval 15s --server http://&lt;服务地址&gt;:19000 --token &lt;访问令牌&gt; --id ws:my-devbox</pre>
      </div>
    </details>

    <!-- Modal: Add / Edit Runner -->
    <div v-if="showRunnerModal" class="lg-modal-backdrop" @click.self="resetRunnerForm">
      <div class="lg-modal-card runner-modal-card">
        <div class="lg-modal-head">
          <h3>{{ editingRunnerId ? '编辑 AI 执行器' : '添加 AI 执行器' }}</h3>
          <button class="ghost" @click="resetRunnerForm">关闭</button>
        </div>
        <div class="lg-modal-body runner-modal-body">
          <div class="modal-section">
            <span class="modal-section-title">基础配置</span>
            <div class="form-grid">
              <label class="field">
                <span>执行器名称 *</span>
                <input v-model="runnerForm.name" placeholder="例如：本机 Codex / 开发机 Claude Code" />
              </label>
              <label class="field">
                <span>AI 工具类型</span>
                <select
                  :value="runnerForm.driver"
                  @change="applyDriverPreset(($event.target as HTMLSelectElement).value)"
                >
                  <option value="codex_cli">Codex CLI</option>
                  <option value="claude_code">Claude Code CLI</option>
                  <option value="generic_cli">通用命令行工具</option>
                </select>
              </label>
            </div>
            <div
              class="form-grid"
              :class="runnerForm.execution_mode === 'local_runner' ? 'form-grid-3' : ''"
            >
              <label class="field">
                <span>运行位置</span>
                <select v-model="runnerForm.execution_mode">
                  <option value="local_runner">服务端本机直接运行</option>
                  <option value="remote_worker">由个人开发机认领运行</option>
                </select>
              </label>
              <label v-if="runnerForm.execution_mode === 'remote_worker'" class="field">
                <span>指定开发机节点 ID *</span>
                <input v-model="runnerForm.workstation_id" list="settings-ws-list" placeholder="ws:my-devbox" />
                <datalist id="settings-ws-list">
                  <option v-for="w in workstations" :key="w.id" :value="w.id">{{ w.name }}</option>
                </datalist>
              </label>
              <label class="field">
                <span>单次任务超时（秒）</span>
                <input v-model.number="runnerForm.timeout_sec" type="number" min="30" />
              </label>
              <label class="field">
                <span>静默卡死超时（秒）</span>
                <input v-model.number="runnerForm.inactivity_timeout_sec" type="number" min="60" placeholder="默认 600" />
              </label>
              <label class="field">
                <span>单执行器并发上限</span>
                <input
                  v-model="runnerForm.max_concurrent"
                  type="number"
                  min="0"
                  max="16"
                  :placeholder="`留空或 0 跟随全局（当前 ${runnerCfg.max_concurrent}）`"
                />
              </label>
            </div>
            <div v-if="runners.filter((x) => x.id !== editingRunnerId && x.execution_mode === runnerForm.execution_mode).length > 0" class="field">
              <span>备用执行器回退链（遇到 429 配额耗尽或凭证失效时按勾选顺序自动切换）</span>
              <div class="row" style="gap: 8px; flex-wrap: wrap">
                <label
                  v-for="cand in runners.filter((x) => x.id !== editingRunnerId && x.execution_mode === runnerForm.execution_mode)"
                  :key="cand.id"
                  class="row"
                  style="gap: 6px; padding: 5px 10px; border-radius: 6px; background: var(--bg-surface); border: 1px solid var(--hairline); font-size: 12.5px; cursor: pointer"
                >
                  <input
                    type="checkbox"
                    style="width: auto"
                    :checked="runnerForm.fallback_runner_ids.includes(cand.id)"
                    @change="toggleFallbackRunner(cand.id)"
                  />
                  <span>{{ cand.name }}</span>
                  <span
                    v-if="runnerForm.fallback_runner_ids.includes(cand.id)"
                    class="badge"
                    style="font-size: 10.5px"
                  >
                    #{{ runnerForm.fallback_runner_ids.indexOf(cand.id) + 1 }}
                  </span>
                </label>
              </div>
            </div>
          </div>

          <div v-if="runnerForm.driver === 'codex_cli'" class="modal-section">
            <span class="modal-section-title">执行权限与网络策略</span>
            <div class="tier-grid">
              <button
                v-for="opt in CODEX_TIER_OPTIONS"
                :key="opt.id"
                type="button"
                class="tier-card"
                :class="{ active: codexTier === opt.id }"
                @click="selectCodexTier(opt.id)"
              >
                <div class="tier-card-head">
                  <strong class="tier-title">{{ opt.title }}</strong>
                  <span class="tier-tag">{{ opt.tag }}</span>
                </div>
                <p class="tier-desc">{{ opt.desc }}</p>
              </button>
            </div>
            <span v-if="codexTier === 'custom'" class="muted" style="font-size: 12px">
              当前使用下方高级区中的自定义命令模板；点击上方任意策略卡可恢复为标准预设。
            </span>
          </div>

          <div class="modal-section">
            <details class="lg-disclosure" :open="runnerForm.driver !== 'codex_cli' || codexTier === 'custom'">
              <summary>高级：查看或自定义原始启动命令模板</summary>
              <div class="lg-disclosure-body" style="padding-top: 10px; gap: 8px">
                <span class="muted" style="font-size: 12px">
                  支持占位符：<code>{worktree}</code> <code>{repo}</code> <code>{prompt}</code> <code>{prompt_file}</code>
                </span>
                <input
                  v-model="runnerForm.command_template"
                  class="cmd-template-input"
                  @input="onCustomTemplateInput"
                />
              </div>
            </details>
          </div>
        </div>
        <div class="lg-modal-foot">
          <button class="ghost" @click="resetRunnerForm">取消</button>
          <button class="primary" :disabled="runnerBusy" @click="saveRunner">
            {{ runnerBusy ? '保存中…' : editingRunnerId ? '保存修改' : '添加执行器' }}
          </button>
        </div>
      </div>
    </div>

    <!-- Modal: Add / Edit External Orchestrator Connection -->
    <div v-if="showOrchModal" class="lg-modal-backdrop" @click.self="closeOrchModal">
      <div class="lg-modal-card runner-modal-card">
        <div class="lg-modal-head">
          <h3>{{ editingOrchId ? `编辑 ${orchDriverLabel(orchForm.driver)} 连接` : '接入外部编排平台' }}</h3>
          <button class="ghost" @click="closeOrchModal">关闭</button>
        </div>
        <div class="lg-modal-body runner-modal-body">
          <div class="modal-section">
            <span class="modal-section-title">基础连接</span>
            <div class="form-grid form-grid-3">
              <label class="field">
                <span>平台驱动 *</span>
                <select v-model="orchForm.driver" :disabled="Boolean(editingOrchId)">
                  <option value="multica">Multica</option>
                </select>
              </label>
              <label class="field">
                <span>连接名称 *</span>
                <input v-model="orchForm.name" :placeholder="`例如：团队 ${orchDriverLabel(orchForm.driver)}`" />
              </label>
              <label class="field">
                <span>Personal Access Token {{ editingOrchId ? '（留空保持原凭据）' : '*' }}</span>
                <input v-model="orchForm.secret" type="password" :placeholder="`粘贴 ${orchDriverLabel(orchForm.driver)} PAT`" />
              </label>
            </div>
            <div class="form-grid">
              <label class="field">
                <span>{{ orchDriverLabel(orchForm.driver) }} API 地址 *</span>
                <input v-model="orchForm.base_url" placeholder="例如：http://host:8080" />
              </label>
              <label class="field">
                <span>Web 控制台地址（可选，用于外链跳转）</span>
                <input v-model="orchForm.app_url" placeholder="例如：http://host:3000" />
              </label>
            </div>
          </div>

          <div class="modal-section">
            <span class="modal-section-title">拉取范围与防噪音过滤</span>
            <div class="row" style="gap: 18px; flex-wrap: wrap">
              <label class="row" style="gap: 6px; font-size: 13px; cursor: pointer">
                <input v-model="orchForm.sync_created_by_me" type="checkbox" style="width: auto" />
                <span>同步我创建的任务</span>
              </label>
              <label class="row" style="gap: 6px; font-size: 13px; cursor: pointer">
                <input v-model="orchForm.sync_assigned_to_me" type="checkbox" style="width: auto" />
                <span>同步指派给我的任务</span>
              </label>
              <label class="row" style="gap: 6px; font-size: 13px; cursor: pointer">
                <input v-model="orchForm.enabled" type="checkbox" style="width: auto" />
                <span>启用后台自动同步</span>
              </label>
            </div>
            <div class="form-grid">
              <label class="field">
                <span>工作区白名单（逗号分隔，留空同步全部可访问工作区）</span>
                <input v-model="orchForm.workspaces" placeholder="例如：core, qa" />
              </label>
              <label class="field">
                <span>回溯天数（默认 14 天）</span>
                <input v-model.number="orchForm.sync_window_days" type="number" min="1" max="180" />
              </label>
            </div>
            <details class="lg-disclosure">
              <summary>高级可选白名单（按 Agent / 项目 / Autopilot 过滤）</summary>
              <div class="lg-disclosure-body" style="padding-top: 10px; gap: 10px">
                <label class="field">
                  <span>Agent 名称白名单（逗号分隔，留空不限制）</span>
                  <input v-model="orchForm.agent_filter" placeholder="例如：auto-test, nightly-runner" />
                </label>
                <div class="form-grid">
                  <label class="field">
                    <span>项目名称白名单（逗号分隔，留空不限制）</span>
                    <input v-model="orchForm.project_filter" placeholder="可选" />
                  </label>
                  <label class="field">
                    <span>Autopilot 名称白名单（逗号分隔，额外纳入该定时任务）</span>
                    <input v-model="orchForm.autopilot_filter" placeholder="可选" />
                  </label>
                </div>
              </div>
            </details>
          </div>

          <div
            v-if="orchDraftResult"
            :style="{
              fontSize: '12.5px',
              padding: '8px 12px',
              borderRadius: '8px',
              background: orchDraftResult.ok ? 'rgba(16, 185, 129, 0.12)' : 'rgba(244, 63, 94, 0.12)',
              color: orchDraftResult.ok ? 'var(--accent-emerald)' : 'var(--accent-rose)',
            }"
          >
            {{ orchDraftResult.text }}
          </div>
        </div>
        <div class="lg-modal-foot" style="justify-content: space-between">
          <button class="ghost" :disabled="orchDraftTesting" @click="testOrchDraft">
            {{ orchDraftTesting ? '测试中…' : '测试连通' }}
          </button>
          <div class="row" style="gap: 8px">
            <button class="ghost" @click="closeOrchModal">取消</button>
            <button class="primary" :disabled="orchBusy" @click="saveOrch">
              {{ orchBusy ? '保存中…' : editingOrchId ? '保存修改' : '保存并同步' }}
            </button>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.sub-card {
  background: var(--bg-surface);
  border: none;
  border-radius: 10px;
  padding: 16px 18px;
}
.conn-item {
  border: none;
  border-radius: 8px;
  padding: 12px 14px;
  background: var(--bg-elevated);
}
.health-panel {
  margin-top: 10px;
  padding-top: 10px;
  border-top: 1px solid var(--hairline);
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.health-row {
  display: flex;
  align-items: flex-start;
  gap: 10px;
  padding: 8px 10px;
  border-radius: 7px;
  background: var(--bg-surface);
}
.health-dot {
  width: 8px;
  height: 8px;
  border-radius: 999px;
  margin-top: 6px;
  flex: 0 0 auto;
}
.health-copy {
  flex: 1 1 auto;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.health-head {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 13px;
}
.health-status {
  font-size: 12px;
  font-weight: 500;
}
.health-detail {
  font-size: 12px;
  line-height: 1.5;
  word-break: break-word;
}
.health-fix-btn {
  flex: 0 0 auto;
  font-size: 12px;
  padding: 5px 10px;
  white-space: nowrap;
}
.runner-modal-card {
  width: min(780px, 100%);
}
.runner-modal-body {
  gap: 18px;
}
.modal-section {
  display: flex;
  flex-direction: column;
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
.tier-grid {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 12px;
  align-items: stretch;
}
.tier-card {
  width: 100%;
  height: 100%;
  min-width: 0;
  display: flex;
  flex-direction: column;
  align-items: stretch;
  justify-content: flex-start;
  text-align: left;
  white-space: normal;
  font-weight: 400;
  padding: 12px 14px;
  border-radius: 10px;
  border: 1px solid var(--hairline);
  background: var(--bg-surface);
  cursor: pointer;
  gap: 8px;
  transition: border-color 0.15s ease, background 0.15s ease, box-shadow 0.15s ease;
}
.tier-card:hover {
  border-color: var(--accent-primary);
  background: var(--bg-elevated);
}
.tier-card.active {
  border-color: var(--accent-primary);
  background: var(--bg-active);
  box-shadow: inset 0 0 0 1px var(--accent-primary);
}
.tier-card-head {
  display: flex;
  flex-direction: column;
  align-items: flex-start;
  gap: 5px;
  min-width: 0;
}
.tier-title {
  font-size: 13.5px;
  font-weight: 600;
  line-height: 1.35;
  color: var(--text-primary);
}
.tier-tag {
  display: inline-flex;
  align-items: center;
  padding: 2px 7px;
  border-radius: 999px;
  font-size: 11px;
  font-weight: 500;
  line-height: 1.3;
  background: var(--bg-elevated);
  color: var(--text-secondary);
}
.tier-card.active .tier-tag {
  background: color-mix(in srgb, var(--accent-primary) 14%, transparent);
  color: var(--accent-primary);
}
.tier-desc {
  margin: 0;
  font-size: 12px;
  line-height: 1.55;
  color: var(--text-secondary);
  white-space: normal;
  overflow-wrap: anywhere;
}
.cmd-template-input {
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
  font-size: 12.5px;
}
.form-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 12px 16px;
}
.form-grid-3 {
  grid-template-columns: repeat(3, minmax(0, 1fr));
}
.field {
  display: flex;
  flex-direction: column;
  gap: 6px;
  font-size: 13px;
  min-width: 0;
}
.field > span {
  color: var(--text-secondary);
}
.span-2 {
  grid-column: span 2;
}
.code-box {
  margin: 0;
  padding: 12px 14px;
  border-radius: 8px;
  background: var(--bg-code);
  color: var(--text-code);
  border: 1px solid var(--hairline);
  font-size: 13px;
  overflow-x: auto;
}
@media (max-width: 820px) {
  .form-grid,
  .form-grid-3,
  .tier-grid {
    grid-template-columns: 1fr;
  }
  .span-2 {
    grid-column: span 1;
  }
}
</style>
