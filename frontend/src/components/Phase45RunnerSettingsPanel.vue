<script setup lang="ts">
import { onMounted, ref, watch } from 'vue'
import { api } from '../api/client'
import FloatingToast from './FloatingToast.vue'
import type { AgentRunner, AppConfig, WorkstationSummary } from '../types/models'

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

const runnerCfg = ref({
  enabled: props.config.components.runner?.enabled ?? true,
  max_concurrent: props.config.components.runner?.max_concurrent ?? 1,
  default_window: props.config.components.runner?.default_window || '23:00-07:00',
  worktree_base_dir: props.config.components.runner?.worktree_base_dir || '',
  notify_bot_role: props.config.components.runner?.notify_bot_role || 'report',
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
    }
  },
  { deep: true },
)

const editingRunnerId = ref('')
const runnerForm = ref({
  name: '',
  driver: 'codex_cli',
  execution_mode: 'local_runner',
  workstation_id: '',
  command_template: 'codex exec --full-auto -C {worktree} "{prompt}"',
  timeout_sec: 1800,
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
    runnerForm.value.command_template = 'codex exec --full-auto -C {worktree} "{prompt}"'
  } else if (driver === 'claude_code') {
    runnerForm.value.command_template = 'claude -p "{prompt}" --output-format text'
  } else {
    runnerForm.value.command_template = 'sh -c "cat {prompt_file}"'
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
    enabled: r.enabled,
  }
  showRunnerModal.value = true
}

function resetRunnerForm() {
  editingRunnerId.value = ''
  showRunnerModal.value = false
  runnerForm.value = {
    name: '',
    driver: 'codex_cli',
    execution_mode: 'local_runner',
    workstation_id: '',
    command_template: 'codex exec --full-auto -C {worktree} "{prompt}"',
    timeout_sec: 1800,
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
      enabled: runnerForm.value.enabled,
    }
    if (editingRunnerId.value) {
      await api.updateAgentRunner(editingRunnerId.value, payload)
      okMsg.value = `已更新执行器「${payload.name}」。`
    } else {
      await api.createAgentRunner(payload)
      okMsg.value = `已注册执行器「${payload.name}」。`
    }
    resetRunnerForm()
    await loadData()
    emit('changed')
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
  if (!confirm(`确认删除执行器「${r.name}」？`)) return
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
            <span class="badge" :style="{ color: r.enabled ? 'var(--accent-emerald)' : 'var(--accent-rose)' }">
              {{ r.enabled ? '已启用' : '已停用' }}
            </span>
          </div>
          <div class="row" style="gap: 6px">
            <button class="ghost" @click="toggleRunnerEnabled(r)">
              {{ r.enabled ? '停用' : '启用' }}
            </button>
            <button class="ghost" @click="editRunner(r)">编辑</button>
            <button class="ghost danger" @click="deleteRunner(r)">删除</button>
          </div>
        </div>
        <div class="muted" style="font-size: 12px; margin-top: 4px">
          命令：<code>{{ r.command_template }}</code> · 超时：{{ r.timeout_sec }} 秒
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
      <div class="lg-modal-card">
        <div class="lg-modal-head">
          <h3>{{ editingRunnerId ? '编辑 AI 执行器' : '添加 AI 执行器' }}</h3>
          <button class="ghost" @click="resetRunnerForm">关闭</button>
        </div>
        <div class="lg-modal-body">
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
            <label class="field span-2">
              <span>启动命令模板（支持占位符：{worktree} {repo} {prompt} {prompt_file}）</span>
              <input v-model="runnerForm.command_template" />
            </label>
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
  .form-grid {
    grid-template-columns: 1fr;
  }
  .span-2 {
    grid-column: span 1;
  }
}
</style>
