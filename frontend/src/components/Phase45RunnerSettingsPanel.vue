<script setup lang="ts">
import { onMounted, ref, watch } from 'vue'
import { api } from '../api/client'
import FloatingToast from './FloatingToast.vue'
import { askConfirm } from '../utils/confirm'
import type {
  AgentRunner,
  AppConfig,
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
  max_concurrent: '' as string | number,
  enabled: true,
})

onMounted(loadData)

async function loadData() {
  try {
    const [rRes, wsRes] = await Promise.all([api.listAgentRunners(), api.listWorkstations()])
    runners.value = rRes.runners || []
    workstations.value = wsRes.workstations || []
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '加载执行器列表失败'
  }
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
    max_concurrent: r.max_concurrent && r.max_concurrent > 0 ? r.max_concurrent : '',
    enabled: r.enabled,
  }
  codexTier.value = r.driver === 'codex_cli' ? detectCodexTier(r.command_template) : 'custom'
  showRunnerModal.value = true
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
    max_concurrent: '',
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
      workstation_id:
        runnerForm.value.execution_mode === 'remote_worker'
          ? runnerForm.value.workstation_id.trim()
          : '',
      command_template: runnerForm.value.command_template.trim(),
      timeout_sec: Number(runnerForm.value.timeout_sec) || 1800,
      max_concurrent: parsedConc,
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
    <div class="sub-card stack" style="gap: 10px">
      <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
        <div class="stack" style="gap: 2px">
          <strong>自动执行总开关与运行参数</strong>
          <span class="muted" style="font-size: 12px">控制并发数量、空闲时段窗口与执行完成后的机器人通知。</span>
        </div>
        <label class="row" style="gap: 6px; font-size: 13px; cursor: pointer">
          <input v-model="runnerCfg.enabled" type="checkbox" style="width: auto" />
          <span>启用后台自动调度</span>
        </label>
      </div>

      <div class="form-grid">
        <label class="field">
          <span>同时执行的任务上限</span>
          <input v-model.number="runnerCfg.max_concurrent" type="number" min="1" max="8" />
        </label>
        <label class="field">
          <span>默认定时窗口（例如夜间 23:00-07:00）</span>
          <input v-model="runnerCfg.default_window" placeholder="23:00-07:00" />
        </label>
        <label class="field">
          <span>隔离分支工作目录（留空使用系统默认）</span>
          <input v-model="runnerCfg.worktree_base_dir" placeholder="留空使用默认隔离目录" />
        </label>
        <label class="field">
          <span>完成后通知哪类机器人</span>
          <input v-model="runnerCfg.notify_bot_role" placeholder="report" />
        </label>
        <label class="field">
          <span>允许机器人主动提问时段（留空全天允许）</span>
          <input v-model="runnerCfg.ask_window" placeholder="例如 09:30-00:30（支持跨午夜）" />
          <span class="muted" style="font-size: 11px">
            超出该时段遇到需人工决策的问题时，任务将挂起留存并释放队列继续跑后续计划。
          </span>
        </label>
        <label class="field">
          <span>静默期留存问题次日汇总时间</span>
          <input v-model="runnerCfg.ask_digest_time" placeholder="09:30" />
          <span class="muted" style="font-size: 11px">
            到达该时间且进入允许提问时段后，通过机器人一次性汇总推送所有留存问题。
          </span>
        </label>
      </div>

      <div class="row" style="justify-content: flex-end">
        <button class="primary" :disabled="savingConfig" @click="saveRunnerConfig">
          {{ savingConfig ? '保存中…' : '保存设置' }}
        </button>
      </div>
    </div>

    <!-- 2. Registered Runners List -->
    <div class="sub-card stack" style="gap: 12px">
      <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
        <div class="stack" style="gap: 2px">
          <strong>已注册 AI 执行器 ({{ runners.length }})</strong>
          <span class="muted" style="font-size: 12px">支持 Codex、Claude Code 或任意命令行 AI 编程工具。</span>
        </div>
        <button class="primary" @click="openCreateRunner">+ 添加执行器</button>
      </div>

      <div v-if="runners.length === 0" class="muted" style="font-size: 13px; padding: 10px 0">
        尚未添加执行器。添加后即可在顶部「自动执行」页面提交任务，或在机器人配置中转交外部 AI 处理。
      </div>

      <div v-for="r in runners" :key="r.id" class="conn-item">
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

    <!-- 3. Collapsible Remote Worker Guide -->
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
