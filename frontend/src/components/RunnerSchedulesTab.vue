<script setup lang="ts">
/**
 * RunnerSchedulesTab — 自动执行周期定时编排（Autopilot）管理页签
 *
 * 契约边界：
 * - Props：接收已持久化的定时编排 `schedules` 及新建/编辑所需的关联候选列表（`tasks` / `templates` / `runners`）。
 * - Emits：`updated` 回传最新编排列表；`notice` / `error` 上报反馈；`jump-run` / `triggered` 通知父级切换并定位到对应执行记录。
 * - Expose：通过 `defineExpose({ openCreateSchedule })` 供父级顶栏快捷按钮直接拉起创建弹窗。
 */
import { ref } from 'vue'
import { api } from '../api/client'
import { askConfirm } from '../utils/confirm'
import type { AgentRunner, AutoRunSchedule, Task, WorkflowTemplate } from '../types/models'

const props = defineProps<{
  schedules: AutoRunSchedule[]
  tasks: Task[]
  templates: WorkflowTemplate[]
  runners: AgentRunner[]
}>()

const emit = defineEmits<{
  (e: 'updated', schedules: AutoRunSchedule[]): void
  (e: 'notice', msg: string): void
  (e: 'error', msg: string): void
  (e: 'jump-run', runId: string): void
  (e: 'triggered', runId: string): void
}>()

const showScheduleModal = ref(false)
const editingScheduleId = ref('')
const scheduleBusy = ref(false)
const triggeringScheduleId = ref('')
const scheduleForm = ref({
  name: '',
  cron_expr: '0 2 * * *',
  task_id: '',
  template_id: 'design',
  runner_id: '',
  delivery_policy: 'local_branch_only',
  overlap_policy: 'skip_if_running' as 'skip_if_running' | 'allow',
  goal: '',
  description: '',
  target_env: '',
  enabled: true,
})

function openCreateSchedule() {
  editingScheduleId.value = ''
  scheduleForm.value = {
    name: '',
    cron_expr: '0 2 * * *',
    task_id: props.tasks[0]?.id || '',
    template_id: props.templates[0]?.id || 'design',
    runner_id: props.runners[0]?.id || '',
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
    overlap_policy: sc.overlap_policy === 'allow' ? 'allow' : 'skip_if_running',
    goal: sc.contract?.goal || '',
    description: sc.contract?.description || '',
    target_env: sc.contract?.target_env || '',
    enabled: sc.enabled,
  }
  showScheduleModal.value = true
}

async function saveSchedule() {
  if (!scheduleForm.value.name.trim() || !scheduleForm.value.cron_expr.trim() || !scheduleForm.value.task_id) {
    emit('error', '请填写编排名称、5 位 Cron 表达式并选择关联任务')
    return
  }
  scheduleBusy.value = true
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
        // 目标留空时按编排名称自动生成兜底契约标题，确保定时触发生成的执行记录可辨识
        goal: scheduleForm.value.goal.trim() || `[定时] ${scheduleForm.value.name.trim()}`,
        description: scheduleForm.value.description.trim(),
        target_env: scheduleForm.value.target_env.trim(),
      },
    }
    if (editingScheduleId.value) {
      await api.updateAutoRunSchedule(editingScheduleId.value, payload)
      emit('notice', `已更新定时编排「${payload.name}」。`)
    } else {
      await api.createAutoRunSchedule(payload)
      emit('notice', `已创建定时编排「${payload.name}」。`)
    }
    showScheduleModal.value = false
    const res = await api.listAutoRunSchedules()
    emit('updated', res.schedules || [])
  } catch (err) {
    emit('error', err instanceof Error ? err.message : '保存定时编排失败')
  } finally {
    scheduleBusy.value = false
  }
}

async function toggleScheduleEnabled(sc: AutoRunSchedule) {
  try {
    await api.updateAutoRunSchedule(sc.id, { enabled: !sc.enabled })
    const res = await api.listAutoRunSchedules()
    emit('updated', res.schedules || [])
  } catch (err) {
    emit('error', err instanceof Error ? err.message : '切换定时编排状态失败')
  }
}

async function triggerScheduleNow(sc: AutoRunSchedule) {
  triggeringScheduleId.value = sc.id
  try {
    const det = await api.triggerAutoRunSchedule(sc.id)
    emit('notice', `已触发定时编排「${sc.name}」，生成执行记录 ${det.run.id}。`)
    // 先刷新编排列表以同步 last_triggered_at / last_run_id，再通知父级跳转到新生成的执行详情
    const res = await api.listAutoRunSchedules()
    emit('updated', res.schedules || [])
    emit('triggered', det.run.id)
  } catch (err) {
    emit('error', err instanceof Error ? err.message : '手动触发定时编排失败')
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
  try {
    await api.deleteAutoRunSchedule(sc.id)
    emit('notice', `已删除定时编排「${sc.name}」。`)
    const res = await api.listAutoRunSchedules()
    emit('updated', res.schedules || [])
  } catch (err) {
    emit('error', err instanceof Error ? err.message : '删除定时编排失败')
  }
}

function runTemplateLabel(tplId?: string): string {
  if (!tplId || tplId === 'custom') return '任务专属流程'
  const found = props.templates.find((t) => t.id === tplId)
  return found ? found.name : tplId
}

function fmtTime(raw?: string): string {
  if (!raw) return '-'
  const d = new Date(raw)
  if (Number.isNaN(d.getTime())) return raw
  return d.toLocaleString('zh-CN', { hour12: false })
}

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
  }
  return m[st] || st
}

defineExpose({ openCreateSchedule })
</script>

<template>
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
          <button type="button" class="ghost" style="padding: 2px 8px; font-size: 11.5px" @click="emit('jump-run', sc.last_run_id)">
            查看记录 {{ sc.last_run_id }}（{{ statusLabel(sc.last_run_status || 'queued') }}）
          </button>
        </div>
      </div>
    </div>

    <!-- Create / Edit Recurring Schedule Modal -->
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
  </div>
</template>

<style scoped>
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
.tpl-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 16px;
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
.st-muted {
  background: var(--bg-subtle);
  color: var(--text-secondary);
}
</style>
