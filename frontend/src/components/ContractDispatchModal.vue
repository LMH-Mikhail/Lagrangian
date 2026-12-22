<script setup lang="ts">
/**
 * ContractDispatchModal — 工作流模板契约发起与下发弹窗
 *
 * 契约边界：
 * - Props：`template`（为 null 时隐藏）、关联候选 `tasks` / `runners`，以及可选的 `launchContext`（从任务/外部线索一键带入的初始上下文）。
 * - Emits：`close` 关闭弹窗；`dispatched` 下发成功后通知父级刷新队列并提示；`notice` / `error` 上报剪贴板等瞬态提示。
 * - 核心能力：依据 `contract_spec.inputs` 动态生成强校验表单；支持单条与批量拆单（公共共享入参 + 逐条差异覆盖）；
 *   支持外部编排平台、Lagrangian Runner（含 immediate / scheduled / window / cron 4 种调度模式）及纯预览直跑 3 种目标出口。
 */
import { computed, ref, watch } from 'vue'
import { api } from '../api/client'
import SchedulePicker from './SchedulePicker.vue'
import type {
  AgentRunner,
  OrchestratorConnectionTargets,
  RenderedWorkflowSpec,
  Task,
  TemplateLaunchContext,
  WorkflowTemplate,
  WorkflowValidationIssue,
} from '../types/models'

const props = defineProps<{
  template: WorkflowTemplate | null
  tasks: Task[]
  runners: AgentRunner[]
  launchContext?: TemplateLaunchContext | null
}>()

const emit = defineEmits<{
  (e: 'close'): void
  (e: 'dispatched', msg: string): void
  (e: 'notice', msg: string): void
  (e: 'error', msg: string): void
}>()

const contractDispatchTarget = ref<'orchestrator' | 'lagrangian_runner' | 'agent_direct'>('orchestrator')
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

function pad2(n: number): string {
  return n < 10 ? `0${n}` : `${n}`
}

/**
 * 将 `<input type="datetime-local">` 产出的无时区字符串补齐本机时区偏移并转为 RFC3339，
 * 防止服务端按 UTC 误解析导致计划执行时间整体偏移。
 */
function toRFC3339Local(raw: string): string {
  const s = raw.trim()
  if (!s) return ''
  const d = new Date(s)
  if (Number.isNaN(d.getTime())) return s
  const tzMin = -d.getTimezoneOffset()
  const sign = tzMin >= 0 ? '+' : '-'
  const absMin = Math.abs(tzMin)
  const offH = pad2(Math.floor(absMin / 60))
  const offM = pad2(absMin % 60)
  return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())}T${pad2(d.getHours())}:${pad2(d.getMinutes())}:00${sign}${offH}:${offM}`
}

// 定时单次执行的默认时间优先落到当日 23:00（若已过 23 点则顺延至次日 01:00），贴合夜间空闲算力调度习惯
function defaultScheduledAtLocal(): string {
  const now = new Date()
  const d = new Date(now)
  if (now.getHours() < 23) {
    d.setHours(23, 0, 0, 0)
  } else {
    d.setDate(d.getDate() + 1)
    d.setHours(1, 0, 0, 0)
  }
  return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())}T${pad2(d.getHours())}:${pad2(d.getMinutes())}`
}

watch(contractScheduleMode, (mode) => {
  if (mode === 'scheduled' && !contractScheduledAt.value.trim()) {
    contractScheduledAt.value = defaultScheduledAtLocal()
  }
})

// 统计已在公共区填写的非布尔字段：批量模式下这些字段在逐条卡片中折叠为「覆盖公共入参」，减少重复表单噪音
const contractSharedFilledFields = computed(() => {
  const filled = new Set<string>()
  const tpl = props.template
  for (const f of tpl?.contract_spec?.inputs || []) {
    if (f.type === 'boolean') continue
    const v = contractInputs.value[f.name]
    if (v !== undefined && v !== null && String(v).trim() !== '') {
      filled.add(f.name)
    }
  }
  return filled
})

// 为「每行快捷粘贴批量生成」自动选定主列：优先取尚未在公共区填写的必填 string 字段，其次回退到首个必填/普通 string 字段
const contractBatchPrimaryField = computed(() => {
  const inputs = props.template?.contract_spec?.inputs || []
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
    contractBatchRows.value = [makeEmptyBatchRow(props.template)]
  }
}

function addContractBatchRow() {
  contractBatchRows.value.push(makeEmptyBatchRow(props.template))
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
  const tpl = props.template
  const generated = lines.map((line) => {
    const row = makeEmptyBatchRow(tpl)
    row[primary.name] = line
    return row
  })
  // 若当前仅剩初始化时的唯一全空占位行，直接替换以避免留下多余空条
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

const activeOrchConn = computed(
  () =>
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

/**
 * 切换模板或带入新的 launchContext 时彻底重置表单草稿与下发反馈，避免上一个模板的入参和调度参数串扰。
 * 入参回填优先级：模板自身默认值优先，仅当仍为空时再使用 launchContext.default_inputs 补位。
 */
async function initForTemplate(tpl: WorkflowTemplate, incoming?: TemplateLaunchContext | null) {
  contractRendered.value = null
  contractIssues.value = []
  contractResult.value = { msg: '' }
  contractBatchEnabled.value = false
  contractBatchMode.value = 'parallel'
  contractBatchRows.value = [makeEmptyBatchRow(tpl)]
  contractBatchQuickPaste.value = ''
  contractTitleOverride.value = ''
  contractTaskId.value = incoming?.task_id || ''
  contractRepoPath.value = incoming?.primary_repo || ''
  contractBaseBranch.value = incoming?.primary_branch || ''
  contractScheduleMode.value = 'immediate'
  contractScheduledAt.value = ''
  contractScheduleWindow.value = '23:00-07:00'
  contractCronExpr.value = '0 2 * * *'
  contractScheduleName.value = ''
  contractOverlapPolicy.value = 'skip_if_running'
  contractOrchParent.value = ''

  const supported = tpl.contract_spec?.targets || []
  if (supported.includes('orchestrator') || supported.includes('multica')) {
    contractDispatchTarget.value = 'orchestrator'
  } else if (supported.includes('lagrangian_runner')) {
    contractDispatchTarget.value = 'lagrangian_runner'
  } else {
    contractDispatchTarget.value = 'agent_direct'
  }

  const initInputs: Record<string, any> = {}
  for (const field of tpl.contract_spec?.inputs || []) {
    if (field.default !== undefined && field.default !== null) {
      initInputs[field.name] = Array.isArray(field.default) ? field.default.join('\n') : field.default
    } else if (field.type === 'boolean') {
      initInputs[field.name] = false
    } else {
      initInputs[field.name] = ''
    }
    const candidate = incoming?.default_inputs?.[field.name]
    if (candidate && (!initInputs[field.name] || String(initInputs[field.name]).trim() === '')) {
      initInputs[field.name] = candidate
    }
  }
  contractInputs.value = initInputs

  const md = tpl.contract_spec?.orchestrator_defaults || tpl.contract_spec?.multica_defaults
  contractOrchWorkspace.value = md?.workspace || ''
  contractOrchAgent.value = md?.agent || ''
  contractOrchProject.value = md?.project || ''

  const enabledRunners = props.runners.filter((r) => r.enabled)
  contractRunnerId.value = enabledRunners[0]?.id || ''

  // 外部编排目标列表在弹窗生命周期内懒加载一次并缓存，避免每次切换模板重复拉取远端工作区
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
      // 未配置外部编排平台时静默降级，允许手动填写或切换至本地 Runner
    } finally {
      contractOrchLoading.value = false
    }
  }
}

watch(
  () => [props.template, props.launchContext] as const,
  ([tpl, incoming]) => {
    if (tpl) {
      void initForTemplate(tpl, incoming)
    }
  },
  { immediate: true },
)

/**
 * 按模板契约类型归一化入参对象：
 * - `omitEmpty = false` 用于公共入参，保留空值供服务端执行必填校验；
 * - `omitEmpty = true` 用于批量逐条明细，剔除未填键以防止空串在服务端合并时覆盖公共共享入参。
 */
function normalizeContractInputRecord(source: Record<string, any>, omitEmpty: boolean): Record<string, unknown> {
  const tpl = props.template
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
  const tpl = props.template
  if (!tpl) return
  contractBusy.value = true
  contractIssues.value = []
  contractResult.value = { msg: '' }
  try {
    const shared = buildNormalizedContractInputs()
    // 批量拆单预览时合并第 1 条明细作为样本，便于在正式批量下发前核对渲染口径
    const previewInputs =
      contractBatchEnabled.value && contractBatchRows.value.length > 0
        ? { ...shared, ...normalizeContractInputRecord(contractBatchRows.value[0], true) }
        : shared
    const res = await api.renderWorkflowTemplate(tpl.id, {
      target: contractDispatchTarget.value,
      inputs: previewInputs,
      title_override: contractTitleOverride.value.trim() || undefined,
      // 允许对尚未 verified 的知识库模板先做预览排查，正式下发仍受后端核验门禁约束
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
    emit('notice', '已复制标准执行单到剪贴板')
  } catch {
    emit('error', '复制失败，请手动选中文本复制')
  }
}

async function submitContractDispatch() {
  const tpl = props.template
  if (!tpl) return
  contractBusy.value = true
  contractIssues.value = []
  contractResult.value = { msg: '' }
  try {
    const inputs = buildNormalizedContractInputs()
    const batchItems = contractBatchEnabled.value ? buildNormalizedBatchItems() : undefined
    if (contractDispatchTarget.value === 'orchestrator') {
      const orchLabel = activeOrchConn.value?.connection_name || '外部编排平台'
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
          msg: `已批量下发 ${res.batch_count} 条独立任务至 ${orchLabel}`,
          links: res.items
            .filter((it) => it.dispatched.web_url)
            .map((it) => ({
              label: it.dispatched.external_key || it.dispatched.title,
              url: it.dispatched.web_url!,
            })),
        }
      } else {
        contractResult.value = {
          msg: `已下发至 ${orchLabel}：${res.dispatched.external_key || res.dispatched.external_issue_id}（${res.dispatched.title}）`,
          url: res.dispatched.web_url,
        }
      }
      emit('dispatched', contractResult.value.msg)
    } else if (contractDispatchTarget.value === 'lagrangian_runner') {
      // Runner 支持 4 种触发模式（immediate / scheduled / window / cron），按模式精确透传专属参数避免互斥字段污染：
      // cron 模式落盘为周期定时编排（不传 batch_mode），其余模式直接拆单入队执行队列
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
      emit('dispatched', contractResult.value.msg)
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
</script>

<template>
  <div v-if="template" class="lg-modal-backdrop" @click.self="emit('close')">
    <div class="lg-modal-card" style="width: min(820px, 96vw); max-height: 90vh; overflow-y: auto">
      <div class="lg-modal-head">
        <div>
          <h3>按模板契约发起 / 下发：{{ template.name }}</h3>
          <div class="muted" style="font-size: 12px">
            模板 ID：<code>{{ template.id }}</code>
            <span v-if="template.source_rel_path"> · 真源：<code>{{ template.source_rel_path }}</code></span>
          </div>
        </div>
        <button class="ghost" @click="emit('close')">关闭</button>
      </div>

      <div class="lg-modal-body stack" style="gap: 14px">
        <div
          v-if="template.source_kind === 'knowledge_base' && template.verification_status !== 'verified'"
          class="card"
          style="border-color: rgba(210,153,34,0.6); background: rgba(210,153,34,0.1); font-size: 12.5px"
        >
          该模板当前状态为 <strong>{{ template.verification_status }}</strong>（尚未人工核验）。你可以先预览渲染效果，但需在知识库中将 Frontmatter 改为 <code>status: verified</code> 并重新同步后才能正式下发。
        </div>

        <div class="row" style="gap: 10px; flex-wrap: wrap">
          <label class="field" style="min-width: 220px; flex: 1">
            <span>执行目标入口</span>
            <select v-model="contractDispatchTarget">
              <option value="orchestrator">直接下发到外部编排平台{{ activeOrchConn ? `（${activeOrchConn.connection_name}）` : '' }}</option>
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
        <div v-if="template.contract_spec?.inputs?.length" class="row" style="gap: 10px; align-items: center; flex-wrap: wrap">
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
        <div v-if="template.contract_spec?.inputs?.length" class="sub-card stack" style="gap: 10px">
          <strong>
            {{ contractBatchEnabled ? '公共共享入参（整批复用；留空字段在下方逐条填写）' : '模板必填/可选入参（提交前强校验）' }}
          </strong>
          <div v-for="field in template.contract_spec.inputs" :key="field.name" class="field">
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
        <div v-if="contractBatchEnabled && template.contract_spec?.inputs?.length" class="sub-card stack" style="gap: 10px">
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
          <div v-for="(row, rIdx) in contractBatchRows" :key="rIdx" class="card stack" style="gap: 8px; padding: 10px">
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
                v-for="field in template.contract_spec.inputs.filter((f) => f.type !== 'boolean' && !contractSharedFilledFields.has(f.name))"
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
                  v-for="field in template.contract_spec.inputs.filter((f) => f.type !== 'boolean' && contractSharedFilledFields.has(f.name))"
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

        <!-- Target-specific options: External Orchestrator -->
        <div v-if="contractDispatchTarget === 'orchestrator'" class="sub-card stack" style="gap: 10px">
          <strong>外部编排平台下发目标{{ activeOrchConn ? `（${activeOrchConn.connection_name}）` : '' }}</strong>
          <div v-if="contractOrchLoading" class="muted" style="font-size: 12px">正在读取外部编排平台工作区与 Agent 列表...</div>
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
              <input v-model="contractOrchParent" type="text" placeholder="例如 TASK-123" />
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
          v-if="template.contract_spec?.preflight_checks?.length || template.contract_spec?.guardrails?.concurrency_lock"
          class="muted"
          style="font-size: 12px"
        >
          <strong>自动注入门禁：</strong>
          前置检查 {{ template.contract_spec?.preflight_checks?.length || 0 }} 项
          <span v-if="template.contract_spec?.guardrails?.concurrency_lock">
            · 并发锁 <code>{{ template.contract_spec.guardrails.concurrency_lock }}</code>
          </span>
          <span v-if="template.contract_spec?.guardrails?.max_poll_rounds">
            · 最大续查 {{ template.contract_spec.guardrails.max_poll_rounds }} 轮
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
            <a v-if="contractResult.url" :href="contractResult.url" target="_blank" rel="noopener">打开外部编排任务 →</a>
          </div>
          <div v-if="contractResult.links?.length" class="row" style="gap: 8px; flex-wrap: wrap; font-size: 12px">
            <a v-for="(lk, lIdx) in contractResult.links" :key="lIdx" :href="lk.url" target="_blank" rel="noopener">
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
                : contractDispatchTarget === 'orchestrator'
                  ? contractBatchEnabled
                    ? `校验并批量下发 ${contractBatchRows.length} 条至${activeOrchConn?.connection_name || '外部编排平台'}`
                    : `校验并直接下发到${activeOrchConn?.connection_name || '外部编排平台'}`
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
                          ? `校验并批量入队 ${contractBatchRows.length} 条`
                          : '校验并启动 Lagrangian 自动执行'
            }}
          </button>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.sub-card {
  padding: 12px 14px;
  border-radius: 10px;
  border: 1px solid var(--hairline);
  background: var(--bg-surface);
}
.field {
  display: flex;
  flex-direction: column;
  gap: 6px;
  font-size: 13px;
}
</style>
