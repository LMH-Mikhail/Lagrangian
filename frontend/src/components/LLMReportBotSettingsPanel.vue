<script setup lang="ts">
/**
 * LLMReportBotSettingsPanel — AI 模型路由与聊天机器人通道配置面板
 *
 * 契约边界：
 * - Props：`section`（`'llm_provider' | 'bot_channel'`）决定渲染「模型接入与场景路由」或「机器人实例、主动推送规则、Outbox 与指令联调」。
 * - Emits：`changed` 在配置增删改或 Outbox/测试操作后通知父级刷新组件健康摘要。
 * - 架构边界（生成与推送解耦）：
 *   1) 实时态巡检/告警（`inspection` / `task_alert`）由机器人推送规则自身持有 Cron、筛选口径与模板；
 *   2) 工作报告（`event_kind: 'report'`）采用订阅制，不设独立 Cron，完全跟随所订阅 `ReportConfig` 模板的定时生成计划并受事实核验门禁约束。
 */
import { onMounted, reactive, ref } from 'vue'
import { api } from '../api/client'
import FloatingToast from './FloatingToast.vue'
import SchedulePicker from './SchedulePicker.vue'
import { describeCronExpr, validateCronExpr } from '../utils/schedule'
import type {
  AgentRunner,
  BotInstance,
  BotRoute,
  LLMProfile,
  LLMRoute,
  OutboxMessage,
  ReportConfig,
} from '../types/models'

const props = defineProps<{
  section: 'llm_provider' | 'bot_channel'
}>()

const emit = defineEmits<{
  (e: 'changed'): void
}>()

const SCENARIO_LABELS: Record<string, string> = {
  report: '工作报告生成',
  bot: '机器人日常对话',
  digest: '每日工作小结',
  knowledge_qa: '知识库智能问答',
}

const ROLE_OPTIONS = [
  { key: 'inspection', label: '例行巡检' },
  { key: 'task_entry', label: '任务录入与更新' },
  { key: 'digest', label: '每日小结' },
  { key: 'report', label: '工作报告' },
  { key: 'all', label: '全部权限' },
]

function llmDriverLabel(d: string): string {
  if (d === 'openai_compat') return 'OpenAI 兼容接口'
  if (d === 'ollama') return '本地 / 局域网 Ollama'
  if (d === 'cli_command') return '命令行模型工具'
  return d
}

function botDriverLabel(d: string): string {
  if (d === 'wecom_aibot') return '企业微信智能机器人'
  if (d === 'wecom_webhook') return '企业微信群机器人'
  if (d === 'wecom_app') return '企业微信自建应用'
  if (d === 'generic_webhook') return '通用 Webhook'
  return d
}

function botStatusLabel(st: string): string {
  if (st === 'online') return '在线'
  if (st === 'degraded') return '异常'
  if (st === 'disabled') return '已停用'
  return '待连接'
}

function roleLabel(key: string): string {
  return ROLE_OPTIONS.find((r) => r.key === key)?.label || key
}

function eventKindLabel(k: string): string {
  const m: Record<string, string> = {
    inspection: '例行巡检',
    report: '订阅工作报告',
    task_alert: '阻塞告警',
  }
  return m[k] || k
}

function outboxStatusLabel(st: string): string {
  const m: Record<string, string> = {
    sent: '已送达',
    pending: '待发送',
    failed: '重试中',
    dead: '发送失败',
  }
  return m[st] || st
}

const llmProfiles = ref<LLMProfile[]>([])
const llmRoutes = ref<LLMRoute[]>([])
const bots = ref<BotInstance[]>([])
const botRoutes = ref<BotRoute[]>([])
const reportConfigs = ref<ReportConfig[]>([])
const outbox = ref<OutboxMessage[]>([])
const runners = ref<AgentRunner[]>([])
const busy = ref(false)
const msg = ref('')
const errMsg = ref('')

const editingLLMId = ref('')
const showLLMModal = ref(false)
const llmForm = reactive({
  name: '',
  driver: 'openai_compat' as 'openai_compat' | 'ollama' | 'cli_command',
  base_url: '',
  model: '',
  secret: '',
  command_template: '',
  timeout_sec: 60,
  max_tokens: 4096,
})

const editingBotId = ref('')
const showBotModal = ref(false)
const editingRouteId = ref('')
const showRouteModal = ref(false)
const botForm = reactive({
  name: '',
  driver: 'wecom_aibot' as 'wecom_aibot' | 'wecom_webhook' | 'wecom_app' | 'generic_webhook',
  secret: '',
  roles: ['inspection', 'task_entry'] as string[],
  webhook_url: '',
  bot_id: '',
  owner_userid: '',
  ws_url: '',
  corp_id: '',
  agent_id: '',
  touser: '',
  conversation_mode: 'builtin_tools' as 'builtin_tools' | 'external_runner',
  runner_id: '',
  tool_policy: 'role_based' as 'role_based' | 'read_only' | 'read_write',
  memory_turns: 12,
  system_prompt: '',
})

const routeForm = reactive({
  name: '',
  bot_id: '',
  role: 'inspection',
  event_kind: 'inspection',
  cron_expr: '0 * * * *',
  include_tasks: true,
  include_issues: true,
  include_mrs: true,
  silent_when_empty: false,
  issue_assignee: 'me',
  issue_exclude_done: true,
  project: '',
  issue_statuses: '',
  mr_scope: 'assigned_to_me,created_by_me',
  template: '',
  report_config_ids: [] as string[],
})

const inboundTest = reactive({
  bot_id: '',
  sender: 'tester',
  text: '我的任务',
  reply: '',
})

onMounted(loadData)

async function loadData() {
  try {
    // 各子资源独立 catch 降级为空列表，避免单个未启用组件报错阻塞整个配置面板渲染
    const [pRes, rRes, bRes, brRes, rcRes, obRes, rnRes] = await Promise.all([
      api.listLLMProfiles().catch(() => ({ profiles: [] as LLMProfile[] })),
      api.listLLMRoutes().catch(() => ({ routes: [] as LLMRoute[] })),
      api.listBots().catch(() => ({ bots: [] as BotInstance[] })),
      api.listBotRoutes().catch(() => ({ routes: [] as BotRoute[] })),
      api.listReportConfigs().catch(() => ({ configs: [] as ReportConfig[] })),
      api.listOutbox('', 40).catch(() => ({ messages: [] as OutboxMessage[] })),
      api.listAgentRunners().catch(() => ({ runners: [] as AgentRunner[] })),
    ])
    llmProfiles.value = pRes.profiles || []
    llmRoutes.value = rRes.routes || []
    bots.value = bRes.bots || []
    botRoutes.value = brRes.routes || []
    reportConfigs.value = rcRes.configs || []
    outbox.value = obRes.messages || []
    runners.value = rnRes.runners || []
    if (!inboundTest.bot_id && bots.value.length > 0) {
      inboundTest.bot_id = bots.value[0].id
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '加载 Phase 4 配置失败'
  }
}

// --- LLM Actions ---

function openCreateLLM() {
  cancelEditLLM()
  showLLMModal.value = true
}

function startEditLLM(p: LLMProfile) {
  editingLLMId.value = p.id
  llmForm.name = p.name
  llmForm.driver = (p.driver as 'openai_compat' | 'ollama' | 'cli_command') || 'openai_compat'
  llmForm.base_url = p.base_url || ''
  llmForm.model = p.model || ''
  llmForm.secret = ''
  llmForm.command_template = p.command_template || ''
  llmForm.timeout_sec = p.timeout_sec || 60
  llmForm.max_tokens = p.max_tokens || 4096
  showLLMModal.value = true
}

function cancelEditLLM() {
  editingLLMId.value = ''
  showLLMModal.value = false
  llmForm.name = ''
  llmForm.driver = 'openai_compat'
  llmForm.base_url = ''
  llmForm.model = ''
  llmForm.secret = ''
  llmForm.command_template = ''
  llmForm.timeout_sec = 60
  llmForm.max_tokens = 4096
}

async function addLLMProfile() {
  if (!llmForm.name.trim()) {
    errMsg.value = '请填写模型配置名称。'
    return
  }
  busy.value = true
  try {
    const payload: Record<string, unknown> = {
      name: llmForm.name.trim(),
      driver: llmForm.driver,
      base_url: llmForm.base_url.trim(),
      model: llmForm.model.trim(),
      command_template: llmForm.command_template.trim(),
      timeout_sec: Number(llmForm.timeout_sec) || 60,
      max_tokens: Number(llmForm.max_tokens) || 4096,
    }
    // 凭据遵循「只写不回显」安全约定：编辑模式下仅在用户显式输入新密钥时才覆盖后端加密存储
    if (llmForm.secret.trim()) {
      payload.secret = llmForm.secret.trim()
    }
    if (editingLLMId.value) {
      await api.updateLLMProfile(editingLLMId.value, payload)
      cancelEditLLM()
      await loadData()
      emit('changed')
      msg.value = '模型 Profile 已更新。'
    } else {
      await api.createLLMProfile({
        name: llmForm.name.trim(),
        driver: llmForm.driver,
        base_url: llmForm.base_url.trim(),
        model: llmForm.model.trim(),
        secret: llmForm.secret.trim(),
        command_template: llmForm.command_template.trim(),
        timeout_sec: Number(llmForm.timeout_sec) || 60,
        max_tokens: Number(llmForm.max_tokens) || 4096,
        enabled: true,
      })
      cancelEditLLM()
      await loadData()
      emit('changed')
      msg.value = '模型 Profile 已保存（凭据加密存储）。'
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '保存模型配置失败'
  } finally {
    busy.value = false
  }
}

async function testLLM(p: LLMProfile) {
  busy.value = true
  try {
    const res = await api.testLLMProfile(p.id, '请回复 OK')
    await loadData()
    if (res.ok) {
      msg.value = `模型「${p.name}」连通正常（${res.latency_ms}ms）：${res.preview || 'OK'}`
    } else {
      errMsg.value = `模型「${p.name}」测试失败：${res.error}`
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '测试失败'
  } finally {
    busy.value = false
  }
}

async function toggleLLM(p: LLMProfile) {
  await api.updateLLMProfile(p.id, { enabled: !p.enabled })
  await loadData()
  emit('changed')
}

async function deleteLLM(p: LLMProfile) {
  await api.deleteLLMProfile(p.id)
  await loadData()
  emit('changed')
  msg.value = `已删除模型「${p.name}」。`
}

async function saveLLMRoutes() {
  busy.value = true
  try {
    await api.updateLLMRoutes(llmRoutes.value)
    await loadData()
    emit('changed')
    msg.value = '场景模型路由表已热更新生效。'
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '保存路由失败'
  } finally {
    busy.value = false
  }
}

// --- Bot & Outbox Actions ---

function toggleBotRole(key: string) {
  const idx = botForm.roles.indexOf(key)
  if (idx >= 0) botForm.roles.splice(idx, 1)
  else botForm.roles.push(key)
}

function openCreateBot() {
  cancelEditBot()
  showBotModal.value = true
}

function startEditBot(b: BotInstance) {
  editingBotId.value = b.id
  botForm.name = b.name
  botForm.driver =
    (b.driver as 'wecom_aibot' | 'wecom_webhook' | 'wecom_app' | 'generic_webhook') || 'wecom_aibot'
  botForm.secret = ''
  botForm.roles = [...(b.roles || [])]
  botForm.webhook_url = b.options?.webhook_url || ''
  botForm.bot_id = b.options?.bot_id || ''
  botForm.owner_userid = b.options?.owner_userid || ''
  botForm.ws_url = b.options?.ws_url || ''
  botForm.corp_id = b.options?.corp_id || ''
  botForm.agent_id = b.options?.agent_id || ''
  botForm.touser = b.options?.touser || ''
  botForm.conversation_mode =
    (b.options?.conversation_mode as 'builtin_tools' | 'external_runner') || 'builtin_tools'
  botForm.runner_id = b.options?.runner_id || ''
  botForm.tool_policy =
    (b.options?.tool_policy as 'role_based' | 'read_only' | 'read_write') || 'role_based'
  botForm.memory_turns = Number(b.options?.memory_turns) || 12
  botForm.system_prompt = b.options?.system_prompt || ''
  showBotModal.value = true
}

function cancelEditBot() {
  editingBotId.value = ''
  showBotModal.value = false
  botForm.name = ''
  botForm.driver = 'wecom_aibot'
  botForm.secret = ''
  botForm.roles = ['inspection', 'task_entry']
  botForm.webhook_url = ''
  botForm.bot_id = ''
  botForm.owner_userid = ''
  botForm.ws_url = ''
  botForm.corp_id = ''
  botForm.agent_id = ''
  botForm.touser = ''
  botForm.conversation_mode = 'builtin_tools'
  botForm.runner_id = ''
  botForm.tool_policy = 'role_based'
  botForm.memory_turns = 12
  botForm.system_prompt = ''
}

async function addBot() {
  if (!botForm.name.trim()) {
    errMsg.value = '请填写机器人实例名称。'
    return
  }
  busy.value = true
  try {
    const options: Record<string, string> = {}
    if (botForm.driver === 'wecom_aibot') {
      if (botForm.bot_id.trim()) options.bot_id = botForm.bot_id.trim()
      if (botForm.owner_userid.trim()) options.owner_userid = botForm.owner_userid.trim()
      if (botForm.ws_url.trim()) options.ws_url = botForm.ws_url.trim()
    } else if (botForm.driver === 'wecom_app') {
      if (botForm.corp_id.trim()) options.corp_id = botForm.corp_id.trim()
      if (botForm.agent_id.trim()) options.agent_id = botForm.agent_id.trim()
      if (botForm.touser.trim()) options.touser = botForm.touser.trim()
    } else {
      if (botForm.webhook_url.trim()) options.webhook_url = botForm.webhook_url.trim()
    }
    options.conversation_mode = botForm.conversation_mode || 'builtin_tools'
    if (botForm.conversation_mode === 'external_runner' && botForm.runner_id.trim()) {
      options.runner_id = botForm.runner_id.trim()
    }
    options.tool_policy = botForm.tool_policy || 'role_based'
    if (botForm.memory_turns > 0) {
      options.memory_turns = String(botForm.memory_turns)
    }
    if (botForm.system_prompt.trim()) {
      options.system_prompt = botForm.system_prompt.trim()
    }
    const roles = botForm.roles.length ? [...botForm.roles] : ['report']
    if (editingBotId.value) {
      const payload: Record<string, unknown> = {
        name: botForm.name.trim(),
        driver: botForm.driver,
        roles,
        options,
      }
      // 留空密钥时不下发 secret 字段，保留后端已加密存储的原机器人凭据
      if (botForm.secret.trim()) payload.secret = botForm.secret.trim()
      await api.updateBot(editingBotId.value, payload)
      cancelEditBot()
      await loadData()
      emit('changed')
      msg.value = '机器人实例配置已更新。'
    } else {
      await api.createBot({
        name: botForm.name.trim(),
        driver: botForm.driver,
        secret: botForm.secret.trim(),
        roles,
        options,
        enabled: true,
      })
      cancelEditBot()
      await loadData()
      emit('changed')
      msg.value = '机器人实例已创建，凭据已安全存储。'
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '保存机器人失败'
  } finally {
    busy.value = false
  }
}

async function testBot(b: BotInstance) {
  busy.value = true
  try {
    const m = await api.testBot(b.id)
    await loadData()
    emit('changed')
    if (m.status === 'sent') {
      msg.value = `机器人「${b.name}」测试消息投递成功。`
    } else {
      errMsg.value = `测试消息已进入 Outbox（${m.status}）：${m.last_error || '等待重试'}`
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '发送测试失败'
  } finally {
    busy.value = false
  }
}

async function toggleBot(b: BotInstance) {
  await api.updateBot(b.id, { enabled: !b.enabled })
  await loadData()
  emit('changed')
}

async function removeBot(b: BotInstance) {
  await api.deleteBot(b.id)
  await loadData()
  emit('changed')
  msg.value = `已删除机器人「${b.name}」。`
}

function roleForEventKind(kind: string): string {
  if (kind === 'report') return 'report'
  return 'inspection'
}

function resetRouteForm() {
  editingRouteId.value = ''
  routeForm.name = ''
  routeForm.bot_id = ''
  routeForm.role = 'inspection'
  routeForm.event_kind = 'inspection'
  routeForm.cron_expr = '0 10-18/2 * * 1-5'
  routeForm.include_tasks = true
  routeForm.include_issues = true
  routeForm.include_mrs = true
  routeForm.silent_when_empty = false
  routeForm.issue_assignee = 'me'
  routeForm.issue_exclude_done = true
  routeForm.project = ''
  routeForm.issue_statuses = ''
  routeForm.mr_scope = 'assigned_to_me,created_by_me'
  routeForm.template = ''
  routeForm.report_config_ids = []
}

function toggleSubscribedReportConfig(id: string) {
  const idx = routeForm.report_config_ids.indexOf(id)
  if (idx >= 0) {
    routeForm.report_config_ids.splice(idx, 1)
  } else {
    routeForm.report_config_ids.push(id)
  }
}

// 兼容历史单值键 report_config_id 与现行多值键 report_config_ids，统一归一化为去重后的模板 ID 列表
function parseSubscribedConfigIDs(f?: Record<string, string>): string[] {
  if (!f) return []
  return [f.report_config_ids || '', f.report_config_id || '']
    .join(',')
    .split(',')
    .map((s) => s.trim())
    .filter((s, idx, arr) => s.length > 0 && arr.indexOf(s) === idx)
}

// 报告订阅规则自身不持有 Cron，展示其所订阅工作报告模板的实际定时计划以明确单一调度真源
function routeScheduleLabel(r: BotRoute): string {
  if (r.event_kind === 'report') {
    const ids = parseSubscribedConfigIDs(r.filter)
    if (ids.length === 0) return '跟随全部报告模板的定时计划'
    const matched = reportConfigs.value.filter((c) => ids.includes(c.id))
    const scheds = matched
      .filter((c) => c.cron_expr)
      .map((c) => `${c.name}(${describeCronExpr(c.cron_expr)})`)
    if (scheds.length > 0) return `跟随模板定时：${scheds.join('、')}`
    return '所选报告模板暂未开启定时生成'
  }
  return describeCronExpr(r.cron_expr)
}

function openCreateRoute() {
  resetRouteForm()
  showRouteModal.value = true
}

function startEditRoute(r: BotRoute) {
  editingRouteId.value = r.id
  routeForm.name = r.name || ''
  routeForm.bot_id = r.bot_id || ''
  routeForm.role = r.role || roleForEventKind(r.event_kind)
  routeForm.event_kind = r.event_kind || 'inspection'
  routeForm.cron_expr = r.cron_expr || ''
  const f = r.filter || {}
  routeForm.include_tasks = f.include_tasks !== 'false'
  routeForm.include_issues = f.include_issues !== 'false'
  routeForm.include_mrs = f.include_mrs !== 'false'
  routeForm.silent_when_empty = f.silent_when_empty === 'true'
  routeForm.issue_assignee = f.issue_assignee || 'me'
  routeForm.issue_exclude_done = f.issue_exclude_done !== 'false'
  routeForm.project = f.project || ''
  routeForm.issue_statuses = f.issue_statuses || ''
  routeForm.mr_scope = f.mr_scope || 'assigned_to_me,created_by_me'
  routeForm.template = f.template || ''
  routeForm.report_config_ids = parseSubscribedConfigIDs(f)
  showRouteModal.value = true
}

function cancelEditRoute() {
  showRouteModal.value = false
  resetRouteForm()
}

async function saveBotRoute() {
  if (!routeForm.name.trim()) {
    errMsg.value = '请填写主动推送规则名称。'
    return
  }
  // 报告订阅规则（event_kind === 'report'）强制清空 cron_expr 并跳过 Cron 校验，
  // 杜绝机器人侧与工作报告模板侧出现双 Cron 重复触发或绕过报告事实核验直接推送
  const isReportSub = routeForm.event_kind === 'report'
  const cronTrimmed = isReportSub ? '' : routeForm.cron_expr.trim()
  if (!isReportSub) {
    const cronErr = validateCronExpr(cronTrimmed)
    if (cronErr) {
      errMsg.value = `执行时间表有误：${cronErr}`
      return
    }
  }
  busy.value = true
  try {
    // 按规则类型隔离 filter 字段，避免切换 event_kind 后遗留无关筛选参数污染持久化策略
    const filter: Record<string, string> = {}
    if (routeForm.event_kind === 'inspection') {
      filter.include_tasks = routeForm.include_tasks ? 'true' : 'false'
      filter.include_issues = routeForm.include_issues ? 'true' : 'false'
      filter.include_mrs = routeForm.include_mrs ? 'true' : 'false'
      if (routeForm.silent_when_empty) filter.silent_when_empty = 'true'
      if (routeForm.issue_assignee.trim()) filter.issue_assignee = routeForm.issue_assignee.trim()
      filter.issue_exclude_done = routeForm.issue_exclude_done ? 'true' : 'false'
      if (routeForm.project.trim()) filter.project = routeForm.project.trim()
      if (routeForm.issue_statuses.trim()) filter.issue_statuses = routeForm.issue_statuses.trim()
      if (routeForm.mr_scope.trim()) filter.mr_scope = routeForm.mr_scope.trim()
      if (routeForm.template.trim()) filter.template = routeForm.template.trim()
    } else if (routeForm.event_kind === 'task_alert') {
      if (routeForm.silent_when_empty) filter.silent_when_empty = 'true'
      if (routeForm.template.trim()) filter.template = routeForm.template.trim()
    } else if (isReportSub) {
      if (routeForm.report_config_ids.length > 0) {
        filter.report_config_ids = routeForm.report_config_ids.join(',')
      }
    }
    const payload = {
      name: routeForm.name.trim(),
      bot_id: routeForm.bot_id,
      role: roleForEventKind(routeForm.event_kind),
      event_kind: routeForm.event_kind,
      cron_expr: cronTrimmed,
      filter,
      enabled: true,
    }
    if (editingRouteId.value) {
      await api.updateBotRoute(editingRouteId.value, payload)
      msg.value = `推送规则「${payload.name}」已更新。`
    } else {
      await api.createBotRoute(payload)
      msg.value = `推送规则「${payload.name}」已创建。`
    }
    showRouteModal.value = false
    resetRouteForm()
    await loadData()
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '保存推送规则失败'
  } finally {
    busy.value = false
  }
}

function formatRouteFilter(r: BotRoute): string {
  const f = r.filter || {}
  const tags: string[] = []
  if (r.event_kind === 'report') {
    const ids = parseSubscribedConfigIDs(f)
    if (ids.length === 0) {
      tags.push('订阅全部报告模板')
    } else {
      const names = ids.map((id) => reportConfigs.value.find((c) => c.id === id)?.name || id)
      tags.push(`订阅模板：${names.join('、')}`)
    }
    return tags.join(' · ')
  }
  if (f.include_tasks === 'false') tags.push('不含任务')
  if (f.include_issues === 'false') tags.push('不含工单')
  if (f.include_mrs === 'false') tags.push('不含MR')
  if (f.issue_assignee) tags.push(`指派=${f.issue_assignee}`)
  if (f.issue_exclude_done === 'false') tags.push('含已完成')
  if (f.project) tags.push(`项目=${f.project}`)
  if (f.issue_statuses) tags.push(`状态=${f.issue_statuses}`)
  if (f.mr_scope) tags.push(`MR=${f.mr_scope}`)
  if (f.silent_when_empty === 'true') tags.push('空结果静默')
  if (f.template) tags.push('自定义模板')
  return tags.join(' · ')
}

async function triggerRoute(r: BotRoute) {
  busy.value = true
  try {
    const res = await api.triggerBotRoute(r.id)
    await loadData()
    emit('changed')
    msg.value = `规则「${r.name}」已触发，入队 ${res.queued} 条待发送消息。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '触发失败'
  } finally {
    busy.value = false
  }
}

async function removeRoute(r: BotRoute) {
  await api.deleteBotRoute(r.id)
  await loadData()
}

async function flushOutboxNow() {
  busy.value = true
  try {
    const res = await api.flushOutbox()
    await loadData()
    emit('changed')
    msg.value = `Outbox 补发完成：处理 ${res.processed} · 成功 ${res.sent} · 待重试 ${res.failed}。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : 'Outbox 补发失败'
  } finally {
    busy.value = false
  }
}

async function retryOutboxItem(id: string) {
  await api.retryOutbox(id)
  await loadData()
  emit('changed')
}

async function removeOutboxItem(id: string) {
  await api.deleteOutbox(id)
  await loadData()
}

async function runInboundTest() {
  if (!inboundTest.bot_id || !inboundTest.text.trim()) return
  busy.value = true
  try {
    const res = await api.sendBotInbound(inboundTest.bot_id, inboundTest.sender || 'user', inboundTest.text)
    inboundTest.reply = `[intent: ${res.intent}]\n${res.reply_md}`
    emit('changed')
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '指令测试失败'
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <div class="stack" style="gap: 12px">
    <FloatingToast
      :error="errMsg"
      :notice="msg"
      @clear-error="errMsg = ''"
      @clear-notice="msg = ''"
    />

    <!-- LLM Router Panel -->
    <template v-if="props.section === 'llm_provider'">
      <div class="sub-card stack" style="gap: 12px">
        <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
          <div class="stack" style="gap: 2px">
            <strong>已接入 AI 模型 ({{ llmProfiles.length }})</strong>
            <span class="muted" style="font-size: 12px">接入一个可用模型后，机器人智能问答、知识库检索与报告整理会自动生效。</span>
          </div>
          <button class="primary" @click="openCreateLLM">+ 添加 AI 模型</button>
        </div>
        <div v-if="llmProfiles.length === 0" class="muted" style="font-size: 13px; padding: 12px 0">
          尚未接入任何 AI 模型，点击右上角「+ 添加 AI 模型」即可配置 OpenAI 兼容接口、本地 Ollama 或命令行工具。
        </div>
        <div v-for="p in llmProfiles" :key="p.id" class="item-row row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
          <div class="stack" style="gap: 3px">
            <div class="row" style="gap: 6px; flex-wrap: wrap">
              <strong>{{ p.name }}</strong>
              <span class="badge">{{ llmDriverLabel(p.driver) }}</span>
              <span v-if="p.model" class="badge"><code>{{ p.model }}</code></span>
              <span v-if="p.max_tokens" class="badge tabular">上限 {{ p.max_tokens }}</span>
              <span class="badge" :style="{ color: p.enabled ? 'var(--accent-emerald)' : 'var(--accent-rose)' }">
                {{ p.enabled ? '已启用' : '已停用' }}
              </span>
            </div>
            <span class="muted" style="font-size: 12px">
              {{ p.driver === 'cli_command' ? p.command_template : p.base_url }}
              <span v-if="p.last_error" style="color: var(--accent-rose)"> · {{ p.last_error }}</span>
            </span>
          </div>
          <div class="row" style="gap: 6px">
            <button :disabled="busy" @click="testLLM(p)">测试连通</button>
            <button @click="startEditLLM(p)">编辑</button>
            <button @click="toggleLLM(p)">{{ p.enabled ? '停用' : '启用' }}</button>
            <button class="danger" @click="deleteLLM(p)">删除</button>
          </div>
        </div>
      </div>

      <div class="sub-card stack" style="gap: 10px">
        <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
          <div class="stack" style="gap: 2px">
            <strong>各场景默认模型</strong>
            <span class="muted" style="font-size: 12px">为不同功能指定主用模型，可选配备用模型用于异常自动切换。</span>
          </div>
          <button class="primary" :disabled="busy" @click="saveLLMRoutes">保存分配</button>
        </div>
        <div v-for="r in llmRoutes" :key="r.scenario" class="grid-3" style="align-items: center">
          <strong style="font-size: 13px">{{ SCENARIO_LABELS[r.scenario] || r.scenario }}</strong>
          <select v-model="r.profile_id">
            <option value="">主模型：未指定</option>
            <option v-for="p in llmProfiles" :key="p.id" :value="p.id">主：{{ p.name }} ({{ p.model }})</option>
          </select>
          <select v-model="r.fallback_profile_id">
            <option value="">备用模型：无</option>
            <option v-for="p in llmProfiles" :key="p.id" :value="p.id">备：{{ p.name }} ({{ p.model }})</option>
          </select>
        </div>
      </div>

      <!-- Modal: Add / Edit LLM -->
      <div v-if="showLLMModal" class="lg-modal-backdrop" @click.self="cancelEditLLM">
        <div class="lg-modal-card">
          <div class="lg-modal-head">
            <h3>{{ editingLLMId ? '编辑 AI 模型' : '添加 AI 模型' }}</h3>
            <button class="ghost" @click="cancelEditLLM">关闭</button>
          </div>
          <div class="lg-modal-body">
            <div class="grid-2">
              <label class="field">
                <span>模型名称（便于识别）</span>
                <input v-model="llmForm.name" placeholder="例如：公司 GLM / 本地 Ollama / DeepSeek" />
              </label>
              <label class="field">
                <span>接入方式</span>
                <select v-model="llmForm.driver">
                  <option value="openai_compat">OpenAI 兼容接口（推荐，支持主流云端与内网模型）</option>
                  <option value="ollama">本地 / 局域网 Ollama</option>
                  <option value="cli_command">命令行模型工具（如 agy / gemini / claude / codex）</option>
                </select>
              </label>
            </div>
            <div v-if="llmForm.driver !== 'cli_command'" class="stack" style="gap: 12px">
              <label class="field">
                <span>接口地址（Base URL）</span>
                <input
                  v-model="llmForm.base_url"
                  :placeholder="llmForm.driver === 'ollama' ? 'http://127.0.0.1:11434' : 'https://api.openai.com/v1'"
                />
              </label>
              <div class="grid-2">
                <label class="field">
                  <span>模型标识（model）</span>
                  <input v-model="llmForm.model" placeholder="例如：gpt-4o-mini / qwen3:8b" />
                </label>
                <label class="field">
                  <span>API Key（加密保存{{ editingLLMId ? '，留空保持不变' : '，本地模型可留空' }}）</span>
                  <input v-model="llmForm.secret" type="password" placeholder="sk-..." />
                </label>
              </div>
            </div>
            <div v-else class="grid-2">
              <label class="field">
                <span>命令行模板（支持 &#123;&#123;prompt&#125;&#125; / &#123;&#123;model&#125;&#125;，未写则通过 stdin 传入）</span>
                <input
                  v-model="llmForm.command_template"
                  placeholder="例如：agy -p &quot;&#123;&#123;prompt&#125;&#125;&quot; --disable-slash-commands --output-format text"
                />
              </label>
              <label class="field">
                <span>模型标识（可选）</span>
                <input v-model="llmForm.model" placeholder="cli-default" />
              </label>
            </div>
            <details class="lg-disclosure">
              <summary>高级参数（输出长度与超时）</summary>
              <div class="lg-disclosure-body grid-2">
                <label class="field">
                  <span>最大输出 Token（推理模型建议 ≥ 4096）</span>
                  <input v-model.number="llmForm.max_tokens" type="number" min="256" step="512" placeholder="4096" />
                </label>
                <label class="field">
                  <span>请求超时（秒）</span>
                  <input v-model.number="llmForm.timeout_sec" type="number" min="10" step="10" placeholder="60" />
                </label>
              </div>
            </details>
          </div>
          <div class="lg-modal-foot">
            <button class="ghost" @click="cancelEditLLM">取消</button>
            <button class="primary" :disabled="busy" @click="addLLMProfile">
              {{ busy ? '保存中…' : '保存模型' }}
            </button>
          </div>
        </div>
      </div>
    </template>

    <!-- Multi-Bot Channel Panel -->
    <template v-else>
      <div class="sub-card stack" style="gap: 12px">
        <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
          <div class="stack" style="gap: 2px">
            <strong>已接入机器人 ({{ bots.length }})</strong>
            <span class="muted" style="font-size: 12px">支持企业微信智能机器人（长连接，无需公网）、群机器人及通用 Webhook。</span>
          </div>
          <button class="primary" @click="openCreateBot">+ 添加机器人</button>
        </div>
        <div v-if="bots.length === 0" class="muted" style="font-size: 13px; padding: 12px 0">
          尚未接入聊天机器人。点击右上角「+ 添加机器人」即可开启企微实时问答与定时推送。
        </div>
        <div v-for="b in bots" :key="b.id" class="item-row row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
          <div class="stack" style="gap: 3px">
            <div class="row" style="gap: 6px; flex-wrap: wrap">
              <strong>{{ b.name }}</strong>
              <span class="badge">{{ botDriverLabel(b.driver) }}</span>
              <span v-for="role in b.roles" :key="role" class="badge">{{ roleLabel(role) }}</span>
              <span
                class="badge"
                :style="{ color: b.status === 'online' ? 'var(--accent-emerald)' : b.status === 'degraded' ? 'var(--accent-rose)' : undefined }"
              >
                {{ botStatusLabel(b.status) }}
              </span>
            </div>
            <span v-if="b.last_error" class="muted" style="font-size: 12px; color: var(--accent-rose)">{{ b.last_error }}</span>
          </div>
          <div class="row" style="gap: 6px">
            <button :disabled="busy" @click="testBot(b)">发送测试</button>
            <button @click="startEditBot(b)">编辑</button>
            <button @click="toggleBot(b)">{{ b.enabled ? '停用' : '启用' }}</button>
            <button class="danger" @click="removeBot(b)">删除</button>
          </div>
        </div>
      </div>

      <!-- Bot Proactive Push Routes -->
      <div class="sub-card stack" style="gap: 12px">
        <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
          <div class="stack" style="gap: 2px">
            <strong>主动推送规则 ({{ botRoutes.length }})</strong>
            <span class="muted" style="font-size: 12px">
              结构化实时态/高频触发（例行巡检、阻塞告警）在此独立定时并可自定义模板；需总结与存档的报告在「工作报告」中定时，并在此添加「订阅工作报告」。
            </span>
          </div>
          <button class="primary" @click="openCreateRoute">+ 添加推送规则</button>
        </div>
        <div v-if="botRoutes.length === 0" class="muted" style="font-size: 13px; padding: 8px 0">
          暂无主动推送规则。不添加时机器人仍支持随时在聊天中手动触发对话与巡检，工作报告定时生成后仅存档不推送。
        </div>
        <div v-for="r in botRoutes" :key="r.id" class="item-row row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
          <div class="stack" style="gap: 2px">
            <strong>{{ r.name }}</strong>
            <span class="muted" style="font-size: 12px" :title="r.cron_expr ? `Cron: ${r.cron_expr}` : '事件订阅 / 手动触发'">
              类型：{{ eventKindLabel(r.event_kind) }} · 触发：<strong>{{ routeScheduleLabel(r) }}</strong>
              <template v-if="formatRouteFilter(r)"> · {{ formatRouteFilter(r) }}</template>
            </span>
          </div>
          <div class="row" style="gap: 6px">
            <button :disabled="busy" @click="startEditRoute(r)">编辑</button>
            <button :disabled="busy" @click="triggerRoute(r)">{{ r.event_kind === 'report' ? '推送最新快照' : '立即执行' }}</button>
            <button class="danger" @click="removeRoute(r)">删除</button>
          </div>
        </div>
      </div>

      <!-- Collapsible Retry Queue & Simulator -->
      <details class="lg-disclosure" :open="outbox.some((m) => m.status !== 'sent')">
        <summary>
          发送队列与对话联调（队列 {{ outbox.length }} 条{{ outbox.some((m) => m.status !== 'sent') ? ' · 有待重试' : '' }}）
        </summary>
        <div class="lg-disclosure-body">
          <div class="row" style="justify-content: space-between">
            <strong style="font-size: 13px">断线重试队列 ({{ outbox.length }})</strong>
            <button :disabled="busy" @click="flushOutboxNow">立即补发</button>
          </div>
          <div v-if="outbox.length === 0" class="muted" style="font-size: 12px">暂无待发送或失败消息。</div>
          <div v-for="m in outbox.slice(0, 12)" :key="m.id" class="item-row row" style="justify-content: space-between; flex-wrap: wrap; gap: 6px">
            <div class="stack" style="gap: 2px">
              <div class="row" style="gap: 6px">
                <strong>{{ m.title || '消息' }}</strong>
                <span class="badge">{{ m.bot_name || m.bot_id }}</span>
                <span
                  class="badge"
                  :style="{ color: m.status === 'sent' ? 'var(--accent-emerald)' : m.status === 'failed' || m.status === 'dead' ? 'var(--accent-rose)' : 'var(--accent-amber)' }"
                >
                  {{ outboxStatusLabel(m.status) }} ({{ m.attempts }}/{{ m.max_attempts }})
                </span>
              </div>
              <span v-if="m.last_error" class="muted" style="font-size: 11px; color: var(--accent-rose)">{{ m.last_error }}</span>
            </div>
            <div class="row" style="gap: 6px">
              <button v-if="m.status !== 'sent'" @click="retryOutboxItem(m.id)">重发</button>
              <button class="danger" @click="removeOutboxItem(m.id)">清除</button>
            </div>
          </div>

          <div v-if="bots.length > 0" class="stack" style="gap: 8px; padding-top: 8px; border-top: 1px solid var(--hairline)">
            <strong style="font-size: 13px">站内对话联调测试</strong>
            <div class="row" style="gap: 8px; flex-wrap: wrap">
              <select v-model="inboundTest.bot_id" style="width: auto">
                <option v-for="b in bots" :key="b.id" :value="b.id">{{ b.name }}</option>
              </select>
              <input v-model="inboundTest.text" placeholder="输入测试问题或指令，如：我的任务 / 立即巡检" style="flex: 1" @keyup.enter="runInboundTest" />
              <button class="primary" :disabled="busy" @click="runInboundTest">发送测试</button>
            </div>
            <pre v-if="inboundTest.reply" class="code-box">{{ inboundTest.reply }}</pre>
          </div>
        </div>
      </details>

      <!-- Modal: Add / Edit Bot -->
      <div v-if="showBotModal" class="lg-modal-backdrop" @click.self="cancelEditBot">
        <div class="lg-modal-card">
          <div class="lg-modal-head">
            <h3>{{ editingBotId ? '编辑机器人' : '添加机器人' }}</h3>
            <button class="ghost" @click="cancelEditBot">关闭</button>
          </div>
          <div class="lg-modal-body">
            <div class="grid-2">
              <label class="field">
                <span>机器人名称</span>
                <input v-model="botForm.name" placeholder="例如：工作助手 / 巡检机器人" />
              </label>
              <label class="field">
                <span>接入方式</span>
                <select v-model="botForm.driver">
                  <option value="wecom_aibot">企业微信智能机器人（长连接，推荐，无需公网）</option>
                  <option value="wecom_webhook">企业微信群机器人（Webhook）</option>
                  <option value="wecom_app">企业微信自建应用</option>
                  <option value="generic_webhook">通用 HTTP Webhook</option>
                </select>
              </label>
            </div>

            <div class="stack" style="gap: 6px">
              <span class="muted" style="font-size: 12px">允许该机器人参与的功能：</span>
              <div class="row" style="flex-wrap: wrap; gap: 12px">
                <label v-for="ro in ROLE_OPTIONS" :key="ro.key" class="row" style="cursor: pointer; font-size: 13px">
                  <input type="checkbox" :checked="botForm.roles.includes(ro.key)" style="width: auto" @change="toggleBotRole(ro.key)" />
                  <span>{{ ro.label }}</span>
                </label>
              </div>
            </div>

            <div v-if="botForm.driver === 'wecom_aibot'" class="stack" style="gap: 12px">
              <div class="grid-2">
                <label class="field">
                  <span>Bot ID</span>
                  <input v-model="botForm.bot_id" placeholder="企微后台生成的 Bot ID" />
                </label>
                <label class="field">
                  <span>Secret（加密保存{{ editingBotId ? '，留空保持不变' : '' }}）</span>
                  <input v-model="botForm.secret" type="password" placeholder="企微后台生成的 Secret" />
                </label>
              </div>
              <label class="field">
                <span>默认接收人 ID（可先留空，私聊机器人发「我的id」即可自动获取）</span>
                <input v-model="botForm.owner_userid" placeholder="首次接入可留空" />
              </label>
            </div>
            <div v-else-if="botForm.driver === 'wecom_app'" class="grid-2">
              <label class="field">
                <span>企业 Corp ID</span>
                <input v-model="botForm.corp_id" placeholder="企业微信 CorpID" />
              </label>
              <label class="field">
                <span>应用 Agent ID</span>
                <input v-model="botForm.agent_id" placeholder="应用 AgentID" />
              </label>
              <label class="field">
                <span>默认接收成员（多个用 | 分隔）</span>
                <input v-model="botForm.touser" placeholder="如：user1|user2" />
              </label>
              <label class="field">
                <span>应用 Secret（加密保存）</span>
                <input v-model="botForm.secret" type="password" placeholder="留空保持不变" />
              </label>
            </div>
            <div v-else class="grid-2">
              <label class="field">
                <span>Webhook 地址</span>
                <input v-model="botForm.webhook_url" placeholder="https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=..." />
              </label>
              <label class="field">
                <span>签名密钥（可选）</span>
                <input v-model="botForm.secret" type="password" />
              </label>
            </div>

            <details class="lg-disclosure">
              <summary>高级对话与权限设置（可选）</summary>
              <div class="lg-disclosure-body">
                <div class="grid-3">
                  <label class="field">
                    <span>对话处理方式</span>
                    <select v-model="botForm.conversation_mode">
                      <option value="builtin_tools">内置智能问答（默认）</option>
                      <option value="external_runner">转交外部 AI 助手处理</option>
                    </select>
                  </label>
                  <label v-if="botForm.conversation_mode === 'external_runner'" class="field">
                    <span>绑定外部执行器</span>
                    <select v-model="botForm.runner_id">
                      <option value="">请选择已启用的执行器…</option>
                      <option v-for="rn in runners" :key="rn.id" :value="rn.id">
                        {{ rn.name }}
                      </option>
                    </select>
                  </label>
                  <label v-else class="field">
                    <span>对话写入权限</span>
                    <select v-model="botForm.tool_policy">
                      <option value="role_based">按勾选功能自动开放（默认）</option>
                      <option value="read_only">仅允许查询（禁止写入）</option>
                      <option value="read_write">允许读写全部数据</option>
                    </select>
                  </label>
                  <label class="field">
                    <span>记忆上下文轮数</span>
                    <input v-model.number="botForm.memory_turns" type="number" min="2" max="40" placeholder="12" />
                  </label>
                </div>
                <label class="field">
                  <span>自定义回复风格与规则（可选）</span>
                  <textarea
                    v-model="botForm.system_prompt"
                    rows="2"
                    placeholder="例如：巡检时优先突出高优先级阻塞项；回答尽量精简在 5 条以内。"
                  />
                </label>
              </div>
            </details>
          </div>
          <div class="lg-modal-foot">
            <button class="ghost" @click="cancelEditBot">取消</button>
            <button class="primary" :disabled="busy" @click="addBot">
              {{ busy ? '保存中…' : '保存机器人' }}
            </button>
          </div>
        </div>
      </div>

      <!-- Modal: Add / Edit Bot Push Route -->
      <div v-if="showRouteModal" class="lg-modal-backdrop" @click.self="cancelEditRoute">
        <div class="lg-modal-card">
          <div class="lg-modal-head">
            <h3>{{ editingRouteId ? '编辑主动推送规则' : '添加主动推送规则' }}</h3>
            <button class="ghost" @click="cancelEditRoute">关闭</button>
          </div>
          <div class="lg-modal-body">
            <div class="grid-2">
              <label class="field">
                <span>规则名称</span>
                <input v-model="routeForm.name" placeholder="例如：工作日例行巡检 / 周报自动推送" />
              </label>
              <label class="field">
                <span>推送内容类型</span>
                <select v-model="routeForm.event_kind">
                  <option value="inspection">例行巡检（高频定时 · 任务 / 工单 / 待合并代码）</option>
                  <option value="task_alert">阻塞任务告警（高频定时 · 仅阻塞项）</option>
                  <option value="report">订阅工作报告（跟随报告模板定时 · 受核验阻断保护）</option>
                </select>
              </label>
            </div>

            <label class="field">
              <span>发送到哪个机器人</span>
              <select v-model="routeForm.bot_id">
                <option value="">自动发送到匹配该功能的机器人</option>
                <option v-for="b in bots" :key="b.id" :value="b.id">仅发送至：{{ b.name }}</option>
              </select>
            </label>

            <template v-if="routeForm.event_kind === 'report'">
              <div class="stack" style="gap: 8px; padding: 10px 12px; border-radius: 8px; border: 1px solid var(--hairline); background: var(--bg-canvas)">
                <span style="font-size: 12.5px; font-weight: 500">
                  订阅的工作报告模板（全不选表示订阅全部模板）
                </span>
                <div v-if="reportConfigs.length === 0" class="muted" style="font-size: 12px">
                  尚未创建工作报告模板，请先在「工作报告」页面新建并配置定时生成计划。
                </div>
                <div v-else class="stack" style="gap: 6px">
                  <label
                    v-for="rc in reportConfigs"
                    :key="rc.id"
                    class="row"
                    style="cursor: pointer; font-size: 12.5px; gap: 8px"
                  >
                    <input
                      type="checkbox"
                      :checked="routeForm.report_config_ids.includes(rc.id)"
                      style="width: auto"
                      @change="toggleSubscribedReportConfig(rc.id)"
                    />
                    <span>
                      <strong>{{ rc.name }}</strong>
                      <span class="muted" style="margin-left: 6px">
                        {{ rc.cron_expr ? `定时：${describeCronExpr(rc.cron_expr)}` : '暂未配置定时（仅手动生成）' }}
                      </span>
                    </span>
                  </label>
                </div>
                <span class="muted" style="font-size: 11.5px">
                  订阅规则无需重复配置 Cron：仅在所选报告模板定时生成完成后自动推送（手动生成仅存档不推送）；若事实核验未通过，将自动阻断正文并仅推送核查提醒。
                </span>
              </div>
            </template>

            <div v-else class="stack" style="gap: 6px">
              <span class="muted" style="font-size: 12.5px">执行时间表</span>
              <SchedulePicker v-model="routeForm.cron_expr" />
            </div>

            <template v-if="routeForm.event_kind === 'inspection'">
              <details class="lg-disclosure" open>
                <summary>巡检板块与筛选范围</summary>
                <div class="lg-disclosure-body">
                  <div class="row" style="gap: 14px; flex-wrap: wrap">
                    <label class="row" style="cursor: pointer; font-size: 13px">
                      <input v-model="routeForm.include_tasks" type="checkbox" style="width: auto" />
                      <span>包含任务与阻塞</span>
                    </label>
                    <label class="row" style="cursor: pointer; font-size: 13px">
                      <input v-model="routeForm.include_issues" type="checkbox" style="width: auto" />
                      <span>包含待跟进工单</span>
                    </label>
                    <label class="row" style="cursor: pointer; font-size: 13px">
                      <input v-model="routeForm.include_mrs" type="checkbox" style="width: auto" />
                      <span>包含待合并 MR/PR</span>
                    </label>
                    <label class="row" style="cursor: pointer; font-size: 13px">
                      <input v-model="routeForm.silent_when_empty" type="checkbox" style="width: auto" />
                      <span>无阻塞且无待办时静默不推送</span>
                    </label>
                  </div>
                  <div class="grid-3">
                    <label class="field">
                      <span>工单指派人</span>
                      <input v-model="routeForm.issue_assignee" placeholder="me（仅自己）/ all / 账号" />
                    </label>
                    <label class="field">
                      <span>限定项目 Key（可选）</span>
                      <input v-model="routeForm.project" placeholder="留空表示不限项目" />
                    </label>
                    <label class="field">
                      <span>指定状态（可选，逗号分隔）</span>
                      <input v-model="routeForm.issue_statuses" placeholder="留空默认仅看未完成" />
                    </label>
                  </div>
                  <div class="row" style="gap: 14px; flex-wrap: wrap">
                    <label class="row" style="cursor: pointer; font-size: 13px">
                      <input v-model="routeForm.issue_exclude_done" type="checkbox" style="width: auto" />
                      <span>排除已完成工单</span>
                    </label>
                    <label class="row" style="gap: 6px; font-size: 13px">
                      <span class="muted">代码合并请求范围：</span>
                      <select v-model="routeForm.mr_scope" style="width: auto">
                        <option value="assigned_to_me,created_by_me">指派给我 + 我创建（默认）</option>
                        <option value="assigned_to_me">仅指派给我</option>
                        <option value="created_by_me">仅我创建</option>
                        <option value="all">全部待合并</option>
                      </select>
                    </label>
                  </div>
                </div>
              </details>

              <details class="lg-disclosure" :open="!!routeForm.template">
                <summary>自定义巡检消息结构模板（可选，留空用默认排版）</summary>
                <div class="lg-disclosure-body">
                  <span class="muted" style="font-size: 11.5px">
                    可用变量：<code>&#123;&#123;time&#125;&#125;</code>、<code>&#123;&#123;kpi&#125;&#125;</code>、<code>&#123;&#123;filter&#125;&#125;</code>、<code>&#123;&#123;tasks_count&#125;&#125;</code>、<code>&#123;&#123;blocked_count&#125;&#125;</code>、<code>&#123;&#123;issues_count&#125;&#125;</code>、<code>&#123;&#123;mrs_count&#125;&#125;</code>、<code>&#123;&#123;blocked_tasks&#125;&#125;</code>、<code>&#123;&#123;issues&#125;&#125;</code>、<code>&#123;&#123;mrs&#125;&#125;</code>、<code>&#123;&#123;errors&#125;&#125;</code>
                  </span>
                  <textarea
                    v-model="routeForm.template"
                    rows="5"
                    style="font-family: var(--font-mono); font-size: 12px"
                    placeholder="留空采用系统默认巡检卡片结构"
                  />
                </div>
              </details>
            </template>

            <template v-else-if="routeForm.event_kind === 'task_alert'">
              <label class="row" style="cursor: pointer; font-size: 13px">
                <input v-model="routeForm.silent_when_empty" type="checkbox" style="width: auto" />
                <span>当前无阻塞任务时静默不推送</span>
              </label>
              <details class="lg-disclosure" :open="!!routeForm.template">
                <summary>自定义告警消息结构模板（可选，留空用默认排版）</summary>
                <div class="lg-disclosure-body">
                  <span class="muted" style="font-size: 11.5px">
                    可用变量：<code>&#123;&#123;time&#125;&#125;</code>、<code>&#123;&#123;count&#125;&#125;</code>、<code>&#123;&#123;blocked_tasks&#125;&#125;</code>
                  </span>
                  <textarea
                    v-model="routeForm.template"
                    rows="4"
                    style="font-family: var(--font-mono); font-size: 12px"
                    placeholder="留空采用系统默认阻塞告警格式"
                  />
                </div>
              </details>
            </template>
          </div>
          <div class="lg-modal-foot">
            <button class="ghost" @click="cancelEditRoute">取消</button>
            <button class="primary" :disabled="busy" @click="saveBotRoute">
              {{ busy ? '保存中…' : editingRouteId ? '保存修改' : '保存规则' }}
            </button>
          </div>
        </div>
      </div>
    </template>
  </div>
</template>

<style scoped>
.sub-card {
  background: var(--bg-surface);
  border: none;
  border-radius: 10px;
  padding: 16px 18px;
}
.item-row {
  border: none;
  border-radius: 8px;
  padding: 12px 14px;
  background: var(--bg-elevated);
}
.form-divider {
  border-top: 1px solid var(--hairline);
  padding-top: 14px;
  margin-top: 6px;
}
.grid-2 {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 12px;
}
.grid-3 {
  display: grid;
  grid-template-columns: repeat(3, 1fr);
  gap: 12px;
}
@media (max-width: 900px) {
  .grid-2,
  .grid-3 {
    grid-template-columns: 1fr;
  }
}
</style>
