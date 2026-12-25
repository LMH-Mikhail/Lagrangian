<script lang="ts">
import type { WorkflowEdge, WorkflowStep } from '../types/models'

export interface WorkflowFlowDraft {
  workspace_mode: string
  stages: string[]
  steps: WorkflowStep[]
  edges: WorkflowEdge[]
  step_execution_mode: string
  prompt_template: string
  allowed_paths: string
  forbidden_paths: string
  max_diff_files: number
  max_diff_lines: number
  verify_commands: string
  reproduce_command: string
  max_fix_rounds: number
  timeout_sec: number
  delivery_policy: string
  review_llm_profile_id: string
}

export interface PresetStageMeta {
  key: string
  label: string
  shortDesc: string
  detailDesc: string
  row: 1 | 2
}

export const PRESET_STAGES: PresetStageMeta[] = [
  {
    key: 'context_gather',
    label: '上下文装配',
    shortDesc: '收集任务、仓库与知识库线索',
    detailDesc: '执行前自动收集关联任务、仓库状态、分支与知识库文档，并依据工作区模式准备运行环境。',
    row: 1,
  },
  {
    key: 'plan_contract',
    label: '契约与隔离',
    shortDesc: '生成执行目标与 Prompt 约束',
    detailDesc: '基于任务目标与 Prompt 约束模板生成本次自动执行的正式契约，明确边界和验收口径。',
    row: 1,
  },
  {
    key: 'reproduce',
    label: '失败复现',
    shortDesc: '改动前先验证问题可复现',
    detailDesc: '适用于缺陷修复（TDD）：在 AI 改代码前先运行复现命令，确认问题确实存在。',
    row: 1,
  },
  {
    key: 'execute',
    label: 'Agent 执行',
    shortDesc: '调用 AI 工具编码或分析',
    detailDesc: '调用已注册的命令行 AI 工具在隔离工作区执行实际修改或只读分析，受单次超时保护。',
    row: 1,
  },
  {
    key: 'scope_guard',
    label: '范围守卫',
    shortDesc: '检查改动路径与行数上限',
    detailDesc: '校验 Git 改动是否触碰黑名单路径、是否超出白名单以及是否超过文件数/行数上限。',
    row: 2,
  },
  {
    key: 'verify_gate',
    label: '命令门禁',
    shortDesc: '运行测试与编译命令校验',
    detailDesc: '依次执行验证命令；失败时若自动修复轮次 > 0，则自动退回「Agent 执行」重试。',
    row: 2,
  },
  {
    key: 'independent_review',
    label: '独立审校',
    shortDesc: '独立大模型二次审查 Diff',
    detailDesc: '由独立大模型以只读视角审查改动内容，检查逻辑漏洞、边界条件与风险项。',
    row: 2,
  },
  {
    key: 'deliver',
    label: '安全交付',
    shortDesc: '提交隔离分支或准备合并',
    detailDesc: '全部门禁通过后按交付策略落盘本地提交、推送远端隔离分支或准备 Draft MR。',
    row: 2,
  },
]
</script>

<script setup lang="ts">
/**
 * WorkflowFlowEditor — 工作流可视化编排编辑器（自由 DAG/受控循环图 + 经典 8 阶段预设双模式）
 *
 * 契约边界：
 * - Props：`modelValue`（`WorkflowFlowDraft` 流程草稿）、`mode`（`'custom' | 'preset'`）、`llmProfiles`（独立审校模型候选）、`showWorkspaceMode`。
 * - Emits：`update:modelValue` / `update:mode` 实现双向绑定（草稿内步骤与边数组就地维护，确保父弹窗表单直接同步）。
 * - 核心设计：
 *   1) 延迟显式化连线：未配置 `edges` 时自动按步骤顺序推导隐式线性链，首次编辑分支/循环边时再物化为显式 `edges`；
 *   2) 循环边安全约束：按节点拓扑序号自动识别回跳边（`toIdx <= fromIdx`）并强制补齐 `max_iterations` 与 `on_limit` 防死循环；
 *   3) 分层自动布局：对前向非循环边做最长路径拓扑分层，循环边走顶部独立拱形轨道、提前结束边走底部通道，避免交叉遮挡。
 */
import { computed, ref, watch } from 'vue'
import type {
  LLMProfile,
  WorkflowEdgeKind,
  WorkflowStepFailurePolicy,
  WorkflowStepKind,
} from '../types/models'

const ROW1_STAGES = PRESET_STAGES.filter((s) => s.row === 1)
const ROW2_STAGES = PRESET_STAGES.filter((s) => s.row === 2)

const STEP_KIND_LABELS: Record<WorkflowStepKind, string> = {
  agent_prompt: 'AI 自主执行（默认）',
  shell_cmd: '仅执行 Shell 命令',
  llm_review: '独立大模型审校',
  scope_guard: '代码范围守卫',
  deliver: '安全交付',
}

const EDGE_KIND_LABELS: Record<WorkflowEdgeKind, string> = {
  always: '直接流转 / 并行',
  on_success: '成功 / 通过时',
  on_failure: '失败 / 未通过时',
  condition: '自定义条件',
}

const DELIVERY_OPTIONS = [
  {
    key: 'local_branch_only',
    title: '仅本地隔离分支（默认）',
    desc: '验证通过后仅在隔离分支提交，不自动推送远端。',
  },
  {
    key: 'auto_push_branch',
    title: '通过后推送隔离分支',
    desc: '自动推送通过门禁的隔离分支，不触碰主分支。',
  },
  {
    key: 'auto_create_draft_mr',
    title: '推送并准备 Draft MR',
    desc: '推送隔离分支并自动生成草稿合并请求。',
  },
]

const props = withDefaults(
  defineProps<{
    modelValue: WorkflowFlowDraft
    mode: 'custom' | 'preset'
    llmProfiles: LLMProfile[]
    showWorkspaceMode?: boolean
  }>(),
  {
    showWorkspaceMode: false,
  },
)

const emit = defineEmits<{
  (e: 'update:modelValue', v: WorkflowFlowDraft): void
  (e: 'update:mode', v: 'custom' | 'preset'): void
}>()

const selectedStepIndex = ref(0)
const selectedPresetKey = ref('context_gather')
const showQuickLoopBar = ref(false)
const quickLoopDraft = ref({
  from: '',
  to: '',
  kind: 'on_failure' as WorkflowEdgeKind,
  condition: '',
  max_iterations: 3,
  on_limit: 'ask_human' as 'ask_human' | 'fail',
})

const form = computed({
  get: () => props.modelValue,
  set: (v: WorkflowFlowDraft) => emit('update:modelValue', v),
})

watch(
  () => props.modelValue.steps.length,
  (len) => {
    if (selectedStepIndex.value >= len) {
      selectedStepIndex.value = Math.max(0, len - 1)
    }
  },
)

watch(
  () => props.mode,
  (m) => {
    if (m === 'preset') {
      const firstActive = PRESET_STAGES.find((s) => form.value.stages.includes(s.key))
      selectedPresetKey.value = firstActive?.key || 'context_gather'
    } else if (selectedStepIndex.value >= form.value.steps.length) {
      selectedStepIndex.value = 0
    }
  },
)

function nextStepId(): string {
  return `step-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 5)}`
}

function nextEdgeId(): string {
  return `edge-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 5)}`
}

// 虚拟终结节点 ID：用于显式表达「某分支条件满足时直接结束流程」，避免和真实步骤 ID 冲突
const END_NODE_ID = '__end__'

// 有效边集合：用户已配置显式 edges 时过滤掉因删步产生的悬空边；否则按 steps 顺序推导隐式线性链
const hasCustomEdges = computed(() => (form.value.edges || []).length > 0)

const effectiveEdges = computed<WorkflowEdge[]>(() => {
  const steps = form.value.steps
  if (hasCustomEdges.value) {
    const validIds = new Set(steps.map((s) => s.id))
    return (form.value.edges || []).filter(
      (e) => validIds.has(e.from) && (validIds.has(e.to) || e.to === END_NODE_ID),
    )
  }
  const implicit: WorkflowEdge[] = []
  for (let i = 0; i < steps.length - 1; i++) {
    implicit.push({
      id: `implicit-${i}`,
      from: steps[i].id,
      to: steps[i + 1].id,
      kind: 'always',
      is_loop: false,
    })
  }
  return implicit
})

// 延迟物化显式边：在线性流程首次引入分支、循环或删改边前，先把隐式相邻连线固化进 form.edges，避免已有顺序流丢失
function ensureExplicitEdges(): WorkflowEdge[] {
  if (!form.value.edges) {
    form.value.edges = []
  }
  if (form.value.edges.length === 0 && form.value.steps.length > 1) {
    const steps = form.value.steps
    const init: WorkflowEdge[] = []
    for (let i = 0; i < steps.length - 1; i++) {
      init.push({
        id: nextEdgeId(),
        from: steps[i].id,
        to: steps[i + 1].id,
        kind: 'always',
        is_loop: false,
      })
    }
    form.value.edges = init
  }
  return form.value.edges
}

/**
 * 依据步骤列表中的相对顺序自动判定循环边并维护防死循环约束：
 * - 指向终结节点 `__end__` 永不为循环；
 * - 目标步骤位于当前步骤之前或自身（`toIdx <= fromIdx`）则标记 `is_loop = true`，强制补齐最大轮次（默认 3）与超限策略（默认 ask_human）。
 */
function syncEdgeLoopFlag(edge: WorkflowEdge) {
  if (edge.to === END_NODE_ID) {
    edge.is_loop = false
    edge.max_iterations = 0
    edge.on_limit = ''
    return
  }
  const fromIdx = form.value.steps.findIndex((s) => s.id === edge.from)
  const toIdx = form.value.steps.findIndex((s) => s.id === edge.to)
  const isLoop = toIdx >= 0 && fromIdx >= 0 && toIdx <= fromIdx
  edge.is_loop = isLoop
  if (isLoop) {
    if (!edge.max_iterations || edge.max_iterations < 1) {
      edge.max_iterations = 3
    }
    if (edge.on_limit !== 'fail') {
      edge.on_limit = 'ask_human'
    }
  } else {
    edge.max_iterations = 0
    edge.on_limit = ''
  }
}

function addBlankStep() {
  const newStep: WorkflowStep = {
    id: nextStepId(),
    name: `步骤 ${form.value.steps.length + 1}`,
    kind: 'agent_prompt',
    prompt: '',
    commands: [],
    on_failure: 'abort',
    max_retries: 0,
    timeout_sec: 0,
    inactivity_timeout_sec: 0,
    session_mode: '',
    delivery_policy: '',
    enabled: true,
  }
  const prevStep = form.value.steps[selectedStepIndex.value]
  const insertAt =
    form.value.steps.length === 0
      ? 0
      : Math.min(form.value.steps.length, selectedStepIndex.value + 1)
  form.value.steps.splice(insertAt, 0, newStep)
  if (hasCustomEdges.value && prevStep) {
    form.value.edges.push({
      id: nextEdgeId(),
      from: prevStep.id,
      to: newStep.id,
      kind: 'always',
      is_loop: false,
    })
  }
  selectedStepIndex.value = insertAt
}

function removeStep(idx: number) {
  if (form.value.steps.length <= 1) return
  const removed = form.value.steps[idx]
  form.value.steps.splice(idx, 1)
  if (hasCustomEdges.value && removed) {
    const incoming = form.value.edges.filter((e) => e.to === removed.id && !e.is_loop)
    const outgoing = form.value.edges.filter((e) => e.from === removed.id && !e.is_loop)
    form.value.edges = form.value.edges.filter((e) => e.from !== removed.id && e.to !== removed.id)
    // 若被删节点恰好处于单入单出的主干链路中，自动桥接其前驱与后继节点，避免删步后流程图断裂成孤岛
    if (incoming.length === 1 && outgoing.length === 1 && incoming[0].from !== outgoing[0].to) {
      const bridged: WorkflowEdge = {
        id: nextEdgeId(),
        from: incoming[0].from,
        to: outgoing[0].to,
        kind: 'always',
        is_loop: false,
      }
      syncEdgeLoopFlag(bridged)
      form.value.edges.push(bridged)
    }
  }
  if (selectedStepIndex.value >= form.value.steps.length) {
    selectedStepIndex.value = Math.max(0, form.value.steps.length - 1)
  }
}

function moveStep(idx: number, delta: number) {
  const target = idx + delta
  if (target < 0 || target >= form.value.steps.length) return
  const arr = [...form.value.steps]
  const [item] = arr.splice(idx, 1)
  arr.splice(target, 0, item)
  form.value.steps = arr
  // 步骤重排会改变节点前后次序，需同步重算全部显式边的 is_loop 标志与迭代上限
  if (hasCustomEdges.value) {
    for (const e of form.value.edges) {
      syncEdgeLoopFlag(e)
    }
  }
  selectedStepIndex.value = target
}

function resetToLinearFlow() {
  form.value.edges = []
  showQuickLoopBar.value = false
}

function openQuickLoopBar() {
  const steps = form.value.steps
  if (steps.length === 0) return
  const curIdx = Math.max(0, Math.min(steps.length - 1, selectedStepIndex.value))
  const fromStep = steps[curIdx]
  const toStep = curIdx > 0 ? steps[curIdx - 1] : steps[0]
  quickLoopDraft.value = {
    from: fromStep.id,
    to: toStep.id,
    kind: 'on_failure',
    condition: '验证/测试未通过，回退修复',
    max_iterations: 3,
    on_limit: 'ask_human',
  }
  showQuickLoopBar.value = !showQuickLoopBar.value
}

function confirmAddQuickLoop() {
  if (!quickLoopDraft.value.from || !quickLoopDraft.value.to) return
  const edges = ensureExplicitEdges()
  edges.push({
    id: nextEdgeId(),
    from: quickLoopDraft.value.from,
    to: quickLoopDraft.value.to,
    kind: quickLoopDraft.value.kind,
    label: quickLoopDraft.value.condition.trim(),
    condition: quickLoopDraft.value.condition.trim(),
    is_loop: true,
    max_iterations: Math.max(1, Number(quickLoopDraft.value.max_iterations) || 3),
    on_limit: quickLoopDraft.value.on_limit || 'ask_human',
  })
  showQuickLoopBar.value = false
}

const selectedStep = computed<WorkflowStep | null>(() => {
  if (form.value.steps.length === 0) return null
  const idx = Math.max(0, Math.min(form.value.steps.length - 1, selectedStepIndex.value))
  return form.value.steps[idx] || null
})

const selectedStepOutgoingEdges = computed<WorkflowEdge[]>(() => {
  const st = selectedStep.value
  if (!st) return []
  return effectiveEdges.value.filter((e) => e.from === st.id)
})

const selectedStepBranchModeHint = computed(() => {
  const outs = selectedStepOutgoingEdges.value
  if (outs.length === 0) return { tag: '终点步骤', desc: '本步执行完毕后该分支结束。', tone: 'muted' }
  if (outs.length === 1) {
    return outs[0].is_loop
      ? { tag: '循环回跳', desc: '执行后按规则回跳至上游步骤。', tone: 'loop' }
      : { tag: '单线流转', desc: '完成后流转至单个下游步骤。', tone: 'muted' }
  }
  const allAlways = outs.every((e) => !e.is_loop && (!e.kind || e.kind === 'always'))
  if (allAlways) {
    return {
      tag: `并行分叉（${outs.length} 路）`,
      desc: '同时触发以下全部下游分支并在汇合节点自动等待合并。',
      tone: 'parallel',
    }
  }
  return {
    tag: `条件分支 / 循环（${outs.length} 出口）`,
    desc: '按命令结果或 AI 分支路由协议选择匹配出口流转。',
    tone: 'branch',
  }
})

function addOutgoingEdgeForSelected(preferLoop = false) {
  const st = selectedStep.value
  if (!st) return
  const edges = ensureExplicitEdges()
  const curIdx = selectedStepIndex.value
  const existingTargets = new Set(edges.filter((e) => e.from === st.id).map((e) => e.to))

  let targetId = ''
  if (preferLoop) {
    const targetStep =
      form.value.steps.slice(0, curIdx).reverse().find((s) => !existingTargets.has(s.id)) ||
      form.value.steps[Math.max(0, curIdx - 1)]
    targetId = targetStep?.id || ''
  } else {
    const nextStep = form.value.steps.slice(curIdx + 1).find((s) => !existingTargets.has(s.id))
    if (nextStep) {
      targetId = nextStep.id
    } else if (!existingTargets.has(END_NODE_ID)) {
      targetId = END_NODE_ID
    } else {
      const fallback =
        form.value.steps.find((s) => s.id !== st.id && !existingTargets.has(s.id)) ||
        form.value.steps[Math.min(form.value.steps.length - 1, curIdx + 1)]
      targetId = fallback?.id || END_NODE_ID
    }
  }
  if (!targetId) return

  const isLoop =
    targetId !== END_NODE_ID &&
    (preferLoop || form.value.steps.findIndex((s) => s.id === targetId) <= curIdx)
  edges.push({
    id: nextEdgeId(),
    from: st.id,
    to: targetId,
    kind: isLoop ? 'on_failure' : targetId === END_NODE_ID ? 'on_failure' : 'always',
    label: isLoop ? '未通过，回退重试' : '',
    condition: isLoop ? '未通过，回退重试' : '',
    is_loop: isLoop,
    max_iterations: isLoop ? 3 : 0,
    on_limit: isLoop ? 'ask_human' : '',
  })
}

function updateOutgoingEdge(edgeId: string, patch: Partial<WorkflowEdge>) {
  // 若当前仍为隐式线性链，先记录目标边在隐式数组中的下标再物化显式边，避免物化生成新 edgeId 后无法定位原边
  const wasImplicit = !hasCustomEdges.value
  const curEdgeIndex = wasImplicit
    ? effectiveEdges.value.findIndex((e) => e.id === edgeId)
    : -1
  const edges = ensureExplicitEdges()
  const target = wasImplicit && curEdgeIndex >= 0 ? edges[curEdgeIndex] : edges.find((e) => e.id === edgeId)
  if (!target) return
  Object.assign(target, patch)
  if ('to' in patch) {
    syncEdgeLoopFlag(target)
  }
  if ('label' in patch && target.kind === 'condition') {
    target.condition = target.label
  }
}

function removeOutgoingEdge(edgeId: string) {
  // 同 updateOutgoingEdge：在隐式链模式下按位置映射删除对应物化后的显式边
  const wasImplicit = !hasCustomEdges.value
  const curEdgeIndex = wasImplicit
    ? effectiveEdges.value.findIndex((e) => e.id === edgeId)
    : -1
  const edges = ensureExplicitEdges()
  if (wasImplicit && curEdgeIndex >= 0) {
    edges.splice(curEdgeIndex, 1)
    return
  }
  const idx = edges.findIndex((e) => e.id === edgeId)
  if (idx >= 0) {
    edges.splice(idx, 1)
  }
}

function selectStepById(stepId: string) {
  const idx = form.value.steps.findIndex((s) => s.id === stepId)
  if (idx >= 0) {
    selectedStepIndex.value = idx
  }
}

// --- Auto-Layout Layered SVG Flowchart Engine ---
const NODE_W = 196
const NODE_H = 88
const COL_GAP = 66
const ROW_GAP = 30
const TERM_W = 54
const TERM_H = 30

interface LayoutNode {
  step: WorkflowStep
  index: number
  layer: number
  row: number
  x: number
  y: number
}

interface LayoutEdge {
  edge: WorkflowEdge
  path: string
  labelX: number
  labelY: number
  labelText: string
  color: string
  dashed: boolean
  isLoop: boolean
}

function edgeShortLabel(e: WorkflowEdge): string {
  const custom = (e.label || e.condition || '').trim()
  const base =
    custom ||
    (e.kind === 'on_success'
      ? '通过'
      : e.kind === 'on_failure'
        ? '失败'
        : e.kind === 'condition'
          ? '条件'
          : '')
  const trimmed = base.length > 14 ? `${base.slice(0, 14)}…` : base
  if (e.is_loop) {
    const n = e.max_iterations || 3
    return trimmed ? `↺ ${trimmed} · ≤${n}轮` : `↺ 循环 · ≤${n}轮`
  }
  return trimmed
}

function edgeStrokeColor(e: WorkflowEdge): string {
  if (e.is_loop) return '#f59e0b'
  if (e.kind === 'on_success') return '#10b981'
  if (e.kind === 'on_failure') return '#ef4444'
  if (e.kind === 'condition') return '#f59e0b'
  return 'var(--accent-primary)'
}

const graphLayout = computed(() => {
  const steps = form.value.steps
  const edges = effectiveEdges.value
  const stepIdxMap = new Map<string, number>()
  steps.forEach((s, i) => stepIdxMap.set(s.id, i))

  const fwdAllEdges = edges.filter((e) => !e.is_loop)
  const fwdEdges = fwdAllEdges.filter((e) => e.to !== END_NODE_ID)
  const endEdges = fwdAllEdges.filter((e) => e.to === END_NODE_ID)
  const loopEdges = edges.filter((e) => e.is_loop)

  // 对前向非循环边执行最长路径拓扑分层（Bellman-Ford 风格松弛 + maxLayerCap 钳位），保证并发分叉自然对齐且容忍异常前向环不死循环
  const layerMap = new Map<string, number>()
  steps.forEach((s) => layerMap.set(s.id, 0))
  const maxLayerCap = Math.max(0, steps.length - 1)
  for (let pass = 0; pass < steps.length; pass++) {
    let changed = false
    for (const e of fwdEdges) {
      const lu = layerMap.get(e.from) ?? 0
      const lv = layerMap.get(e.to) ?? 0
      const cand = Math.min(maxLayerCap, lu + 1)
      if (cand > lv) {
        layerMap.set(e.to, cand)
        changed = true
      }
    }
    if (!changed) break
  }

  // Group steps into columns by layer
  const colMap = new Map<number, WorkflowStep[]>()
  for (const s of steps) {
    const l = layerMap.get(s.id) ?? 0
    const bucket = colMap.get(l) || []
    bucket.push(s)
    colMap.set(l, bucket)
  }
  const sortedLayers = Array.from(colMap.keys()).sort((a, b) => a - b)
  const maxRows = Math.max(1, ...sortedLayers.map((l) => (colMap.get(l) || []).length))

  const lastColIndex = Math.max(0, sortedLayers.length - 1)
  const earlyEndCount = endEdges.filter((e) => {
    const l = layerMap.get(e.from) ?? 0
    const colPos = sortedLayers.indexOf(l)
    return colPos < lastColIndex
  }).length

  const topPad = loopEdges.length > 0 ? 34 + loopEdges.length * 32 : 14
  const bottomPad = earlyEndCount > 0 ? 34 + earlyEndCount * 30 : 16
  const startX = 12
  const firstColX = startX + TERM_W + 40
  const bodyH = maxRows * NODE_H + (maxRows - 1) * ROW_GAP

  const nodes: LayoutNode[] = []
  const nodeById = new Map<string, LayoutNode>()
  sortedLayers.forEach((layerKey, colPos) => {
    const colSteps = colMap.get(layerKey) || []
    const colH = colSteps.length * NODE_H + (colSteps.length - 1) * ROW_GAP
    const yOffset = topPad + (bodyH - colH) / 2
    colSteps.forEach((st, rowPos) => {
      const x = firstColX + colPos * (NODE_W + COL_GAP)
      const y = yOffset + rowPos * (NODE_H + ROW_GAP)
      const ln: LayoutNode = {
        step: st,
        index: stepIdxMap.get(st.id) ?? 0,
        layer: colPos,
        row: rowPos,
        x,
        y,
      }
      nodes.push(ln)
      nodeById.set(st.id, ln)
    })
  })

  const lastColRight =
    sortedLayers.length > 0
      ? firstColX + (sortedLayers.length - 1) * (NODE_W + COL_GAP) + NODE_W
      : firstColX
  const endX = lastColRight + 40
  const centerY = topPad + bodyH / 2
  const startPos = { x: startX, y: centerY - TERM_H / 2 }
  const endPos = { x: endX, y: centerY - TERM_H / 2 }
  const width = endX + TERM_W + 14
  const height = topPad + bodyH + bottomPad

  // 判定入口节点（无前向入边）与隐式出口节点（无前向出边且未配置显式 __end__ 边，避免重复绘制指向「完成」的连线）
  const inFwdSet = new Set(fwdEdges.map((e) => e.to))
  const outFwdSet = new Set(fwdEdges.map((e) => e.from))
  const explicitEndFromSet = new Set(endEdges.map((e) => e.from))
  let entryNodes = nodes.filter((n) => !inFwdSet.has(n.step.id))
  if (entryNodes.length === 0 && nodes.length > 0) entryNodes = [nodes[0]]
  let exitNodes = nodes.filter((n) => !outFwdSet.has(n.step.id) && !explicitEndFromSet.has(n.step.id))
  if (exitNodes.length === 0 && endEdges.length === 0 && nodes.length > 0) {
    exitNodes = [nodes[nodes.length - 1]]
  }

  const terminalPaths: string[] = []
  for (const en of entryNodes) {
    const x1 = startPos.x + TERM_W
    const y1 = centerY
    const x2 = en.x
    const y2 = en.y + NODE_H / 2
    const cx = (x1 + x2) / 2
    terminalPaths.push(`M ${x1} ${y1} C ${cx} ${y1}, ${cx} ${y2}, ${x2} ${y2}`)
  }
  for (const ex of exitNodes) {
    const x1 = ex.x + NODE_W
    const y1 = ex.y + NODE_H / 2
    const x2 = endPos.x
    const y2 = centerY
    const cx = (x1 + x2) / 2
    terminalPaths.push(`M ${x1} ${y1} C ${cx} ${y1}, ${cx} ${y2}, ${x2} ${y2}`)
  }

  // Build SVG paths for forward step-to-step edges
  const renderedEdges: LayoutEdge[] = []
  for (const e of fwdEdges) {
    const src = nodeById.get(e.from)
    const dst = nodeById.get(e.to)
    if (!src || !dst) continue
    const x1 = src.x + NODE_W
    const y1 = src.y + NODE_H / 2
    const x2 = dst.x
    const y2 = dst.y + NODE_H / 2
    const dx = Math.max(36, (x2 - x1) * 0.48)
    const path = `M ${x1} ${y1} C ${x1 + dx} ${y1}, ${x2 - dx} ${y2}, ${x2} ${y2}`
    renderedEdges.push({
      edge: e,
      path,
      labelX: (x1 + x2) / 2,
      labelY: (y1 + y2) / 2 - 11,
      labelText: edgeShortLabel(e),
      color: edgeStrokeColor(e),
      dashed: e.kind === 'condition' || e.kind === 'on_failure',
      isLoop: false,
    })
  }

  // Build SVG paths for explicit edges directly targeting the terminal "完成" node
  let earlyEndLane = 0
  for (const e of endEdges) {
    const src = nodeById.get(e.from)
    if (!src) continue
    if (src.layer >= lastColIndex) {
      const x1 = src.x + NODE_W
      const y1 = src.y + NODE_H / 2
      const x2 = endPos.x
      const y2 = centerY
      const cx = (x1 + x2) / 2
      renderedEdges.push({
        edge: e,
        path: `M ${x1} ${y1} C ${cx} ${y1}, ${cx} ${y2}, ${x2} ${y2}`,
        labelX: cx,
        labelY: (y1 + y2) / 2 - 11,
        labelText: edgeShortLabel(e) || '直接完成',
        color: edgeStrokeColor(e),
        dashed: e.kind === 'condition' || e.kind === 'on_failure',
        isLoop: false,
      })
    } else {
      const x1 = src.x + NODE_W * 0.5
      const y1 = src.y + NODE_H
      const x2 = endPos.x + TERM_W * 0.5
      const y2 = endPos.y + TERM_H
      const laneY = topPad + bodyH + 22 + earlyEndLane * 28
      earlyEndLane++
      const r = 10
      const path = [
        `M ${x1} ${y1}`,
        `L ${x1} ${laneY - r}`,
        `Q ${x1} ${laneY} ${x1 + r} ${laneY}`,
        `L ${x2 - r} ${laneY}`,
        `Q ${x2} ${laneY} ${x2} ${laneY - r}`,
        `L ${x2} ${y2}`,
      ].join(' ')
      renderedEdges.push({
        edge: e,
        path,
        labelX: Math.min(x1 + 120, (x1 + x2) / 2),
        labelY: laneY,
        labelText: edgeShortLabel(e) || '直接完成',
        color: edgeStrokeColor(e),
        dashed: e.kind === 'condition' || e.kind === 'on_failure',
        isLoop: false,
      })
    }
  }

  // 为循环回跳边在画布顶部按 laneIdx 分层绘制非重叠拱形轨道；自环或极窄跨度改用三次贝塞尔曲线避免折角挤压
  loopEdges.forEach((e, laneIdx) => {
    const src = nodeById.get(e.from)
    const dst = nodeById.get(e.to)
    if (!src || !dst) return
    const x1 = src.x + NODE_W * 0.56
    const y1 = src.y
    const x2 = src.step.id === dst.step.id ? dst.x + NODE_W * 0.44 : dst.x + NODE_W * 0.5
    const y2 = dst.y
    const arcY = topPad - 18 - laneIdx * 30
    const r = 10
    const dir = x1 >= x2 ? -1 : 1
    const span = Math.abs(x1 - x2)
    let path: string
    if (span < 24) {
      path = `M ${x1} ${y1} C ${x1 + 24} ${arcY}, ${x2 - 24} ${arcY}, ${x2} ${y2}`
    } else {
      path = [
        `M ${x1} ${y1}`,
        `L ${x1} ${arcY + r}`,
        `Q ${x1} ${arcY} ${x1 + dir * r} ${arcY}`,
        `L ${x2 - dir * r} ${arcY}`,
        `Q ${x2} ${arcY} ${x2} ${arcY + r}`,
        `L ${x2} ${y2}`,
      ].join(' ')
    }
    renderedEdges.push({
      edge: e,
      path,
      labelX: (x1 + x2) / 2,
      labelY: arcY,
      labelText: edgeShortLabel(e),
      color: '#f59e0b',
      dashed: true,
      isLoop: true,
    })
  })

  return {
    width,
    height,
    startPos,
    endPos,
    nodes,
    terminalPaths,
    edges: renderedEdges,
    loopCount: loopEdges.length,
  }
})

// 将经典 8 阶段预设按当前勾选状态无损展开为自定义步骤列表，并清空 edges 交由隐式线性链衔接，便于继续做 DAG/循环定制
function convertPresetToCustomSteps() {
  const active = new Set(form.value.stages || [])
  const out: WorkflowStep[] = []
  if (active.has('reproduce') && form.value.reproduce_command.trim()) {
    out.push({
      id: nextStepId(),
      name: '复现前置检查',
      kind: 'shell_cmd',
      commands: [form.value.reproduce_command.trim()],
      on_failure: 'continue',
      enabled: true,
    })
  }
  if (active.has('execute')) {
    out.push({
      id: nextStepId(),
      name: 'AI 执行',
      kind: 'agent_prompt',
      prompt: form.value.prompt_template.trim(),
      on_failure: 'abort',
      enabled: true,
    })
  }
  if (active.has('scope_guard')) {
    out.push({
      id: nextStepId(),
      name: '代码范围守卫',
      kind: 'scope_guard',
      on_failure: 'abort',
      enabled: true,
    })
  }
  if (active.has('verify_gate')) {
    const cmds = form.value.verify_commands
      .split('\n')
      .map((s) => s.trim())
      .filter(Boolean)
    const retries = Number(form.value.max_fix_rounds) || 0
    out.push({
      id: nextStepId(),
      name: '命令门禁校验',
      kind: 'shell_cmd',
      commands: cmds,
      on_failure: retries > 0 ? 'retry_with_agent' : 'abort',
      max_retries: retries,
      enabled: true,
    })
  }
  if (active.has('independent_review')) {
    out.push({
      id: nextStepId(),
      name: '独立审校',
      kind: 'llm_review',
      prompt: '',
      on_failure: 'continue',
      enabled: true,
    })
  }
  if (active.has('deliver')) {
    out.push({
      id: nextStepId(),
      name: '安全交付',
      kind: 'deliver',
      delivery_policy: form.value.delivery_policy || 'local_branch_only',
      on_failure: 'abort',
      enabled: true,
    })
  }
  if (out.length === 0) {
    out.push({
      id: nextStepId(),
      name: '步骤 1',
      kind: 'agent_prompt',
      prompt: '',
      commands: [],
      on_failure: 'abort',
      enabled: true,
    })
  }
  form.value.steps = out
  form.value.edges = []
  emit('update:mode', 'custom')
  selectedStepIndex.value = 0
}

function switchToCustomMode() {
  if (form.value.steps.length === 0) {
    form.value.steps = [
      {
        id: nextStepId(),
        name: '步骤 1',
        kind: 'agent_prompt',
        prompt: '',
        commands: [],
        on_failure: 'abort',
        enabled: true,
      },
    ]
  }
  emit('update:mode', 'custom')
  if (selectedStepIndex.value >= form.value.steps.length) {
    selectedStepIndex.value = 0
  }
}

function switchToPresetMode() {
  emit('update:mode', 'preset')
  const firstActive = PRESET_STAGES.find((s) => form.value.stages.includes(s.key))
  selectedPresetKey.value = firstActive?.key || 'context_gather'
}

const selectedStepCommandsText = computed({
  get: () => (selectedStep.value?.commands || []).join('\n'),
  set: (raw: string) => {
    if (!selectedStep.value) return
    selectedStep.value.commands = raw.split('\n')
  },
})

const hasAdvancedOverride = computed(() => {
  const st = selectedStep.value
  if (!st) return false
  const cmdCount = (st.commands || []).map((x) => x.trim()).filter(Boolean).length
  return (
    st.kind !== 'agent_prompt' ||
    cmdCount > 0 ||
    (st.on_failure && st.on_failure !== 'abort') ||
    Number(st.timeout_sec) > 0 ||
    Number(st.inactivity_timeout_sec) > 0 ||
    st.session_mode === 'reuse'
  )
})

function setStepFailurePolicy(policy: WorkflowStepFailurePolicy) {
  if (!selectedStep.value) return
  selectedStep.value.on_failure = policy
  if (policy === 'retry_with_agent' && (!selectedStep.value.max_retries || selectedStep.value.max_retries < 1)) {
    selectedStep.value.max_retries = 2
  }
}

function onStepKindChange() {
  const st = selectedStep.value
  if (!st) return
  if (st.kind === 'deliver' && !st.delivery_policy) {
    st.delivery_policy = form.value.delivery_policy || 'local_branch_only'
  }
}

function stepCardPreview(st: WorkflowStep): string {
  const promptLine = (st.prompt || '').trim().split('\n')[0]?.trim() || ''
  if (promptLine) {
    return promptLine.length > 24 ? `${promptLine.slice(0, 24)}…` : promptLine
  }
  const cmds = (st.commands || []).map((x) => x.trim()).filter(Boolean)
  if (cmds.length > 0) return `附带 ${cmds.length} 条命令`
  if (st.kind === 'scope_guard') return `≤${form.value.max_diff_files}文件 · ≤${form.value.max_diff_lines}行`
  if (st.kind === 'deliver') return '按交付策略处理'
  if (st.kind === 'llm_review') return '独立大模型审校'
  return '点击填写步骤要求'
}

function stepExtraTag(st: WorkflowStep): string {
  if (st.kind === 'shell_cmd') return '纯命令'
  if (st.kind === 'llm_review') return '独立审校'
  if (st.kind === 'scope_guard') return '范围守卫'
  if (st.kind === 'deliver') return '交付'
  const cmds = (st.commands || []).map((x) => x.trim()).filter(Boolean)
  if (cmds.length > 0) return '+校验命令'
  return ''
}

function stepOutSummary(st: WorkflowStep): string {
  const outs = effectiveEdges.value.filter((e) => e.from === st.id)
  if (outs.length <= 1) return ''
  const allAlways = outs.every((e) => !e.is_loop && (!e.kind || e.kind === 'always'))
  if (allAlways) return `⑂ 并行 ${outs.length} 路`
  return `◇ ${outs.length} 出口`
}

function isPresetEnabled(key: string): boolean {
  return form.value.stages.includes(key)
}

function presetOrderNumber(key: string): number {
  const ordered = PRESET_STAGES.map((s) => s.key).filter((k) => form.value.stages.includes(k))
  return ordered.indexOf(key) + 1
}

function togglePresetStage(key: string) {
  const cur = new Set(form.value.stages)
  if (cur.has(key)) {
    if (cur.size <= 1) return
    cur.delete(key)
  } else {
    cur.add(key)
  }
  form.value.stages = PRESET_STAGES.map((s) => s.key).filter((k) => cur.has(k))
}

const selectedPresetStage = computed(
  () => PRESET_STAGES.find((s) => s.key === selectedPresetKey.value) || PRESET_STAGES[0],
)

const hasPresetFixLoop = computed(
  () =>
    isPresetEnabled('execute') &&
    isPresetEnabled('verify_gate') &&
    Number(form.value.max_fix_rounds) > 0,
)

function presetBadgeSummary(key: string): string {
  const f = form.value
  switch (key) {
    case 'context_gather':
      return f.workspace_mode === 'readonly' ? '只读零改动' : 'Worktree 隔离'
    case 'plan_contract': {
      const len = f.prompt_template.trim().length
      return len > 0 ? `约束提示 ${len} 字` : '默认执行契约'
    }
    case 'reproduce':
      return f.reproduce_command.trim() ? '已配复现命令' : '运行前可选填'
    case 'execute':
      return `超时 ${Math.round((Number(f.timeout_sec) || 1800) / 60)} 分钟`
    case 'scope_guard':
      return `≤${f.max_diff_files}文件 · ≤${f.max_diff_lines}行`
    case 'verify_gate': {
      const cmds = f.verify_commands.split('\n').filter((x) => x.trim()).length
      return `${cmds > 0 ? `${cmds}条命令` : '任务命令'} · 修${f.max_fix_rounds}轮`
    }
    case 'independent_review': {
      const p = props.llmProfiles.find((x) => x.id === f.review_llm_profile_id)
      return p ? p.name : '默认 AI 路由'
    }
    case 'deliver':
      if (f.delivery_policy === 'auto_push_branch') return '推送隔离分支'
      if (f.delivery_policy === 'auto_create_draft_mr') return '准备 Draft MR'
      return '仅本地隔离分支'
    default:
      return ''
  }
}
</script>

<template>
  <div class="stack" style="gap: 12px">
    <!-- Mode & Execution Mode Switch -->
    <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 10px">
      <div class="row" style="gap: 6px; flex-wrap: wrap; align-items: center">
        <button
          type="button"
          class="mode-pill"
          :class="{ active: mode === 'custom' }"
          @click="switchToCustomMode"
        >
          自由定义步骤
        </button>
        <button
          type="button"
          class="mode-pill"
          :class="{ active: mode === 'preset' }"
          @click="switchToPresetMode"
        >
          标准 8 阶段预设
        </button>

        <template v-if="showWorkspaceMode">
          <span class="muted" style="font-size: 12px; margin-left: 8px">工作区：</span>
          <button
            type="button"
            class="quick-pill"
            :class="{ active: form.workspace_mode !== 'readonly' }"
            @click="form.workspace_mode = 'worktree'"
          >
            Worktree 隔离
          </button>
          <button
            type="button"
            class="quick-pill"
            :class="{ active: form.workspace_mode === 'readonly' }"
            @click="form.workspace_mode = 'readonly'"
          >
            只读零改动
          </button>
        </template>
      </div>

      <div v-if="mode === 'custom'" class="row" style="gap: 6px; flex-wrap: wrap; align-items: center">
        <span class="muted" style="font-size: 12px">AI 执行方式：</span>
        <button
          type="button"
          class="quick-pill"
          :class="{ active: form.step_execution_mode !== 'single_session' }"
          title="由引擎严格调度分支路由、并发分叉与循环上限，每步每轮记录独立日志"
          @click="form.step_execution_mode = 'per_step'"
        >
          逐节点引擎调度
        </button>
        <button
          type="button"
          class="quick-pill"
          :class="{ active: form.step_execution_mode === 'single_session' }"
          title="将整张有向流程图（含分支、并行与循环规则）编译为结构化指令交给单次 AI 会话执行"
          @click="form.step_execution_mode = 'single_session'"
        >
          单次会话连续执行
        </button>
      </div>
    </div>

    <!-- ==================== MODE A: AUTO-LAYOUT SVG DIRECTED FLOWCHART ==================== -->
    <template v-if="mode === 'custom'">
      <div class="wf-canvas stack" style="gap: 10px">
        <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
          <div class="row" style="gap: 8px; align-items: center; flex-wrap: wrap">
            <button type="button" class="primary" style="padding: 5px 12px; font-size: 12.5px" @click="addBlankStep">
              + 添加步骤
            </button>
            <button
              type="button"
              class="ghost"
              style="padding: 5px 10px; font-size: 12px"
              @click="openQuickLoopBar"
            >
              ↺ 配置循环回跳
            </button>
            <button
              v-if="hasCustomEdges"
              type="button"
              class="ghost"
              style="padding: 5px 10px; font-size: 12px"
              @click="resetToLinearFlow"
            >
              重置为顺序流
            </button>
            <span class="muted" style="font-size: 12px">
              {{
                form.step_execution_mode === 'single_session'
                  ? '单次会话模式：将整张流程图拓扑、分支条件与循环规则编译为结构化 SOP 一次性执行。'
                  : '引擎调度模式：支持真实并发分叉、条件/AI 路由与循环上限拦截。'
              }}
            </span>
          </div>
          <div class="row" style="gap: 6px; align-items: center">
            <span v-if="graphLayout.loopCount > 0" class="badge loop-badge">
              ↺ {{ graphLayout.loopCount }} 处循环
            </span>
            <span class="badge">共 {{ form.steps.length }} 步（启用 {{ form.steps.filter((s) => s.enabled).length }}）</span>
          </div>
        </div>

        <!-- Inline Quick Loop Authoring Bar -->
        <div v-if="showQuickLoopBar" class="quick-loop-bar">
          <div class="row" style="gap: 8px; flex-wrap: wrap; align-items: center">
            <strong style="font-size: 12.5px">新增跨步循环：</strong>
            <span class="muted" style="font-size: 12px">从</span>
            <select v-model="quickLoopDraft.from" style="width: auto; min-width: 150px">
              <option v-for="(s, i) in form.steps" :key="s.id" :value="s.id">
                {{ i + 1 }}. {{ s.name || `步骤 ${i + 1}` }}
              </option>
            </select>
            <span class="muted" style="font-size: 12px">当</span>
            <select v-model="quickLoopDraft.kind" style="width: auto; min-width: 120px">
              <option value="on_failure">失败 / 未通过</option>
              <option value="condition">满足自定义条件</option>
              <option value="always">直接回跳</option>
            </select>
            <input
              v-model="quickLoopDraft.condition"
              style="flex: 1; min-width: 160px"
              placeholder="循环触发说明（如：测试未通过）"
            />
            <span class="muted" style="font-size: 12px">回到</span>
            <select v-model="quickLoopDraft.to" style="width: auto; min-width: 150px">
              <option v-for="(s, i) in form.steps" :key="s.id" :value="s.id">
                {{ i + 1 }}. {{ s.name || `步骤 ${i + 1}` }}
              </option>
            </select>
            <span class="muted" style="font-size: 12px">最多</span>
            <input
              v-model.number="quickLoopDraft.max_iterations"
              type="number"
              min="1"
              max="50"
              style="width: 58px; padding: 4px 6px"
            />
            <span class="muted" style="font-size: 12px">轮，超限</span>
            <select v-model="quickLoopDraft.on_limit" style="width: auto">
              <option value="ask_human">挂起待人工决策</option>
              <option value="fail">直接熔断失败</option>
            </select>
            <button type="button" class="primary" style="padding: 4px 12px; font-size: 12px" @click="confirmAddQuickLoop">
              添加循环
            </button>
            <button type="button" class="ghost" style="padding: 4px 8px; font-size: 12px" @click="showQuickLoopBar = false">
              取消
            </button>
          </div>
        </div>

        <!-- Auto-Layout SVG Directed Graph Viewport -->
        <div class="svg-graph-scroll">
          <div
            class="svg-graph-stage"
            :style="{ width: graphLayout.width + 'px', height: graphLayout.height + 'px' }"
          >
            <!-- SVG Edges Layer -->
            <svg
              class="svg-edges-layer"
              :width="graphLayout.width"
              :height="graphLayout.height"
            >
              <defs>
                <marker id="wf-arrow-primary" markerWidth="8" markerHeight="8" refX="7" refY="4" orient="auto">
                  <path d="M 0 1 L 7 4 L 0 7 z" fill="var(--accent-primary)" />
                </marker>
                <marker id="wf-arrow-green" markerWidth="8" markerHeight="8" refX="7" refY="4" orient="auto">
                  <path d="M 0 1 L 7 4 L 0 7 z" fill="#10b981" />
                </marker>
                <marker id="wf-arrow-red" markerWidth="8" markerHeight="8" refX="7" refY="4" orient="auto">
                  <path d="M 0 1 L 7 4 L 0 7 z" fill="#ef4444" />
                </marker>
                <marker id="wf-arrow-amber" markerWidth="8" markerHeight="8" refX="7" refY="4" orient="auto">
                  <path d="M 0 1 L 7 4 L 0 7 z" fill="#f59e0b" />
                </marker>
                <marker id="wf-arrow-muted" markerWidth="7" markerHeight="7" refX="6" refY="3.5" orient="auto">
                  <path d="M 0 1 L 6 3.5 L 0 6 z" fill="var(--hairline-strong)" />
                </marker>
              </defs>

              <!-- Start / End terminal connectors -->
              <path
                v-for="(tp, idx) in graphLayout.terminalPaths"
                :key="'term-' + idx"
                :d="tp"
                fill="none"
                stroke="var(--hairline-strong)"
                stroke-width="1.6"
                marker-end="url(#wf-arrow-muted)"
              />

              <!-- Step-to-Step directed edges (forward, parallel, conditional, loop) -->
              <path
                v-for="re in graphLayout.edges"
                :key="re.edge.id"
                :d="re.path"
                fill="none"
                :stroke="re.color"
                :stroke-width="re.isLoop ? 2 : 1.9"
                :stroke-dasharray="re.dashed ? '5 4' : undefined"
                :marker-end="
                  re.isLoop || re.edge.kind === 'condition'
                    ? 'url(#wf-arrow-amber)'
                    : re.edge.kind === 'on_success'
                      ? 'url(#wf-arrow-green)'
                      : re.edge.kind === 'on_failure'
                        ? 'url(#wf-arrow-red)'
                        : 'url(#wf-arrow-primary)'
                "
              />
            </svg>

            <!-- Start / End Pills -->
            <div
              class="flow-terminal graph-abs"
              :style="{
                left: graphLayout.startPos.x + 'px',
                top: graphLayout.startPos.y + 'px',
                width: TERM_W + 'px',
                height: TERM_H + 'px',
              }"
            >
              开始
            </div>
            <div
              class="flow-terminal done graph-abs"
              :style="{
                left: graphLayout.endPos.x + 'px',
                top: graphLayout.endPos.y + 'px',
                width: TERM_W + 'px',
                height: TERM_H + 'px',
              }"
            >
              完成
            </div>

            <!-- Clickable Edge Labels (Conditions & Loop Arcs) -->
            <button
              v-for="re in graphLayout.edges.filter((x) => x.labelText)"
              :key="'lbl-' + re.edge.id"
              type="button"
              class="edge-label-pill"
              :class="{
                loop: re.isLoop,
                ok: !re.isLoop && re.edge.kind === 'on_success',
                err: !re.isLoop && re.edge.kind === 'on_failure',
                cond: !re.isLoop && re.edge.kind === 'condition',
              }"
              :style="{ left: re.labelX + 'px', top: re.labelY + 'px' }"
              title="点击定位起点步骤并编辑此连线"
              @click="selectStepById(re.edge.from)"
            >
              {{ re.labelText }}
            </button>

            <!-- Step Node Cards -->
            <div
              v-for="ln in graphLayout.nodes"
              :key="ln.step.id"
              class="custom-node graph-abs"
              :class="{
                selected: selectedStepIndex === ln.index,
                skipped: !ln.step.enabled,
              }"
              :style="{
                left: ln.x + 'px',
                top: ln.y + 'px',
                width: NODE_W + 'px',
                height: NODE_H + 'px',
              }"
              @click="selectedStepIndex = ln.index"
            >
              <div class="custom-node-top">
                <div class="row" style="gap: 4px; align-items: center; min-width: 0">
                  <span class="node-step" :class="{ off: !ln.step.enabled }">{{ ln.index + 1 }}</span>
                  <span v-if="stepExtraTag(ln.step)" class="kind-badge">{{ stepExtraTag(ln.step) }}</span>
                  <span v-if="ln.step.require_env_lock" class="kind-badge env-lock-mini" :title="`${ln.step.env_lock_mode === 'shared' ? '共享读锁' : '独占写锁'}：${ln.step.env_lock_key || '复用任务目标环境'}`">
                    {{ ln.step.env_lock_mode === 'shared' ? (ln.step.env_lock_key ? `读锁:${ln.step.env_lock_key}` : '读锁') : (ln.step.env_lock_key ? `写锁:${ln.step.env_lock_key}` : '写锁') }}
                  </span>
                  <span v-if="stepOutSummary(ln.step)" class="kind-badge branch-mini">{{ stepOutSummary(ln.step) }}</span>
                </div>
                <div class="row" style="gap: 2px; flex-shrink: 0">
                  <button
                    type="button"
                    class="mini-icon-btn"
                    title="前移"
                    :disabled="ln.index === 0"
                    @click.stop="moveStep(ln.index, -1)"
                  >←</button>
                  <button
                    type="button"
                    class="mini-icon-btn"
                    title="后移"
                    :disabled="ln.index === form.steps.length - 1"
                    @click.stop="moveStep(ln.index, 1)"
                  >→</button>
                  <button
                    type="button"
                    class="mini-icon-btn"
                    :class="{ off: !ln.step.enabled }"
                    :title="ln.step.enabled ? '关闭此步' : '启用此步'"
                    @click.stop="ln.step.enabled = !ln.step.enabled"
                  >{{ ln.step.enabled ? '开' : '关' }}</button>
                  <button
                    type="button"
                    class="mini-icon-btn del"
                    title="删除此步骤"
                    :disabled="form.steps.length <= 1"
                    @click.stop="removeStep(ln.index)"
                  >×</button>
                </div>
              </div>

              <div class="flow-node-title">{{ ln.step.name || `步骤 ${ln.index + 1}` }}</div>
              <div class="flow-node-desc">{{ stepCardPreview(ln.step) }}</div>
            </div>
          </div>
        </div>
      </div>

      <!-- Selected Step Inspector -->
      <div v-if="selectedStep" class="wf-inspector stack" style="gap: 12px">
        <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
          <div class="row" style="gap: 8px; align-items: center">
            <span class="badge inspector-badge">第 {{ selectedStepIndex + 1 }} 步配置</span>
            <strong>{{ selectedStep.name || `步骤 ${selectedStepIndex + 1}` }}</strong>
          </div>
          <div class="row" style="gap: 6px">
            <button type="button" class="ghost" :disabled="selectedStepIndex <= 0" @click="selectedStepIndex--">
              ← 上一步
            </button>
            <button
              type="button"
              class="ghost"
              :disabled="selectedStepIndex >= form.steps.length - 1"
              @click="selectedStepIndex++"
            >
              下一步 →
            </button>
          </div>
        </div>

        <label class="field">
          <span>步骤名称</span>
          <input v-model="selectedStep.name" placeholder="输入自定义步骤名称" />
        </label>

        <label v-if="selectedStep.kind === 'agent_prompt' || selectedStep.kind === 'llm_review'" class="field">
          <span>
            {{
              selectedStep.kind === 'llm_review'
                ? '审校 / 汇总要求'
                : '让 AI 在这一步做什么（自然语言指令与输出要求）'
            }}
          </span>
          <textarea
            v-model="selectedStep.prompt"
            rows="3"
            placeholder="用自然语言描述这一步需要 AI 完成什么、关注哪些边界、或期望产出什么格式的结果…"
          />
          <span v-if="selectedStep.kind === 'agent_prompt'" class="muted" style="font-size: 11.5px; line-height: 1.5">
            平台内置能力：执行时自动在隔离 Worktree 按基线检出代码（远端仓库自动镜像，不预建多余分支）；任务完成或 AI 输出 <code>[[NEED_DECISION]]</code> 时由服务端自动推送机器人通知并支持回复续跑，无需在步骤中手写机器人接口调用。
          </span>
        </label>

        <label v-else-if="selectedStep.kind === 'shell_cmd'" class="field">
          <span>要执行的 Shell 命令（每行一条，依次执行）</span>
          <textarea v-model="selectedStepCommandsText" rows="3" placeholder="输入命令，每行一条" />
        </label>

        <template v-else-if="selectedStep.kind === 'scope_guard'">
          <div class="grid-2">
            <label class="field">
              <span>最大改动文件数（0 = 不限）</span>
              <input v-model.number="form.max_diff_files" type="number" min="0" />
            </label>
            <label class="field">
              <span>最大改动行数（0 = 不限）</span>
              <input v-model.number="form.max_diff_lines" type="number" min="0" />
            </label>
            <label class="field">
              <span>允许路径白名单（每行一条 Glob，留空不限）</span>
              <textarea v-model="form.allowed_paths" rows="2" placeholder="*_test.go&#10;tests/**" />
            </label>
            <label class="field">
              <span>禁止触碰黑名单（每行一条 Glob）</span>
              <textarea v-model="form.forbidden_paths" rows="2" placeholder=".env*&#10;**/*.key" />
            </label>
          </div>
        </template>

        <template v-else-if="selectedStep.kind === 'deliver'">
          <div class="delivery-grid">
            <button
              v-for="opt in DELIVERY_OPTIONS"
              :key="opt.key"
              type="button"
              class="delivery-card"
              :class="{ active: (selectedStep.delivery_policy || form.delivery_policy) === opt.key }"
              @click="selectedStep.delivery_policy = opt.key; form.delivery_policy = opt.key"
            >
              <strong>{{ opt.title }}</strong>
              <span class="muted">{{ opt.desc }}</span>
            </button>
          </div>
        </template>

        <!-- Step-Level Environment Mutual Exclusion Lock -->
        <div class="env-lock-config-box">
          <div class="env-lock-config-head">
            <label class="env-lock-toggle">
              <input v-model="selectedStep.require_env_lock" type="checkbox" style="width: auto" />
              <strong>需要环境锁（进入本步前按环境排队互斥，步毕释锁）</strong>
            </label>
            <span class="muted" style="font-size: 11.5px">
              前置无锁步骤可与同环境其他任务并发；单次会话模式会自动在本步边界分段加锁。
            </span>
          </div>
          <div v-if="selectedStep.require_env_lock" class="row" style="margin-top: 8px; gap: 10px; flex-wrap: wrap; align-items: flex-end">
            <label class="field" style="min-width: 180px">
              <span>锁模式</span>
              <select v-model="selectedStep.env_lock_mode">
                <option value="exclusive">独占写锁（默认，换镜/改环境互斥）</option>
                <option value="shared">共享读锁（允许多个只读复现并发，与写锁互斥）</option>
              </select>
            </label>
            <label class="field" style="flex: 1; min-width: 220px">
              <span>环境锁标识（可选，留空自动复用任务级「目标环境」，支持 <code>{env}</code> 占位符）</span>
              <input
                v-model="selectedStep.env_lock_key"
                placeholder="留空复用任务目标环境，或填写固定标识如 staging-a"
              />
            </label>
          </div>
        </div>

        <!-- Directed Routing: Parallel Fan-out / Conditional Branching / Multi-Step Loop -->
        <div class="edge-editor-box stack" style="gap: 8px">
          <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px; align-items: center">
            <div class="row" style="gap: 8px; align-items: center; flex-wrap: wrap">
              <strong style="font-size: 13px">流转连线（分支 / 并行 / 循环回跳）</strong>
              <span class="badge" :class="'edge-mode-' + selectedStepBranchModeHint.tone">
                {{ selectedStepBranchModeHint.tag }}
              </span>
              <span class="muted" style="font-size: 11.5px">{{ selectedStepBranchModeHint.desc }}</span>
            </div>
            <div class="row" style="gap: 6px">
              <button
                type="button"
                class="ghost"
                style="padding: 3px 9px; font-size: 12px"
                :disabled="form.steps.length < 1"
                @click="addOutgoingEdgeForSelected(false)"
              >
                + 添加下游分支
              </button>
              <button
                type="button"
                class="ghost"
                style="padding: 3px 9px; font-size: 12px"
                @click="addOutgoingEdgeForSelected(true)"
              >
                + 添加循环回跳
              </button>
            </div>
          </div>

          <div v-if="selectedStepOutgoingEdges.length === 0" class="muted" style="font-size: 12px">
            无下游连线：执行完本步后流程在该分支结束（点击上方按钮可指向多个下游或回跳上游）。
          </div>

          <div
            v-for="edge in selectedStepOutgoingEdges"
            :key="edge.id"
            class="edge-row"
            :class="{ 'is-loop': edge.is_loop }"
          >
            <div class="row" style="gap: 6px; flex-wrap: wrap; align-items: center; flex: 1">
              <span v-if="edge.is_loop" class="badge loop-badge">↺ 循环</span>
              <select
                :value="edge.kind || 'always'"
                style="width: 142px; padding: 4px 7px; font-size: 12px"
                @change="updateOutgoingEdge(edge.id, { kind: ($event.target as HTMLSelectElement).value as WorkflowEdgeKind })"
              >
                <option v-for="(lbl, k) in EDGE_KIND_LABELS" :key="k" :value="k">{{ lbl }}</option>
              </select>
              <span class="muted" style="font-size: 12px">→</span>
              <select
                :value="edge.to"
                style="min-width: 160px; flex: 0.9; padding: 4px 7px; font-size: 12px"
                @change="updateOutgoingEdge(edge.id, { to: ($event.target as HTMLSelectElement).value })"
              >
                <option v-for="(s, i) in form.steps" :key="s.id" :value="s.id">
                  {{ i + 1 }}. {{ s.name || `步骤 ${i + 1}` }}{{ i <= selectedStepIndex ? '（回跳）' : '' }}
                </option>
                <option :value="END_NODE_ID">完成（直接结束流程）</option>
              </select>
              <input
                v-if="(edge.kind && edge.kind !== 'always') || edge.is_loop"
                :value="edge.label || edge.condition || ''"
                style="flex: 1.2; min-width: 150px; padding: 4px 8px; font-size: 12px"
                placeholder="分支条件说明（如：测试通过 / 仍有报错）"
                @input="
                  updateOutgoingEdge(edge.id, {
                    label: ($event.target as HTMLInputElement).value,
                    condition: ($event.target as HTMLInputElement).value,
                  })
                "
              />
              <template v-if="edge.is_loop">
                <span class="muted" style="font-size: 12px">最多</span>
                <input
                  :value="edge.max_iterations || 3"
                  type="number"
                  min="1"
                  max="50"
                  style="width: 54px; padding: 4px 6px; font-size: 12px"
                  @input="
                    updateOutgoingEdge(edge.id, {
                      max_iterations: Math.max(1, Number(($event.target as HTMLInputElement).value) || 1),
                    })
                  "
                />
                <span class="muted" style="font-size: 12px">轮，超限</span>
                <select
                  :value="edge.on_limit || 'ask_human'"
                  style="width: 128px; padding: 4px 6px; font-size: 12px"
                  @change="
                    updateOutgoingEdge(edge.id, {
                      on_limit: ($event.target as HTMLSelectElement).value as 'ask_human' | 'fail',
                    })
                  "
                >
                  <option value="ask_human">待人工决策</option>
                  <option value="fail">直接熔断失败</option>
                </select>
              </template>
            </div>
            <button
              type="button"
              class="ghost danger"
              style="padding: 3px 8px; font-size: 12px; flex-shrink: 0"
              @click="removeOutgoingEdge(edge.id)"
            >
              移除
            </button>
          </div>
        </div>

        <!-- Collapsible Advanced Step Options -->
        <details class="lg-disclosure" :open="hasAdvancedOverride">
          <summary>高级执行选项（可选：附加校验命令 / 切换特殊执行方式 / 失败策略 / 超时）</summary>
          <div class="lg-disclosure-body stack" style="gap: 12px">
            <div class="grid-2">
              <label class="field">
                <span>本步执行方式</span>
                <select v-model="selectedStep.kind" @change="onStepKindChange">
                  <option v-for="(label, k) in STEP_KIND_LABELS" :key="k" :value="k">
                    {{ label }}
                  </option>
                </select>
              </label>
              <label class="field">
                <span>单步超时（秒，0 = 沿用全局）</span>
                <input v-model.number="selectedStep.timeout_sec" type="number" min="0" />
              </label>
            </div>

            <div v-if="selectedStep.kind === 'agent_prompt'" class="grid-2">
              <label v-if="form.step_execution_mode !== 'single_session'" class="field">
                <span>本步会话策略</span>
                <select v-model="selectedStep.session_mode">
                  <option value="">默认独立新会话（推荐，防上下文爆仓）</option>
                  <option value="reuse">复用上一步原生会话</option>
                </select>
              </label>
              <label class="field">
                <span>静默超时上限（秒，0 = 沿用执行器）</span>
                <input v-model.number="selectedStep.inactivity_timeout_sec" type="number" min="0" placeholder="0 = 沿用执行器" />
              </label>
            </div>

            <label v-if="selectedStep.kind === 'agent_prompt'" class="field">
              <span>本步附加校验命令（可选，每行一条；AI 完成本步后自动运行校验）</span>
              <textarea v-model="selectedStepCommandsText" rows="2" placeholder="留空表示完全由 AI 自主执行" />
            </label>

            <label v-if="selectedStep.kind === 'llm_review'" class="field" style="max-width: 380px">
              <span>指定审校大模型（留空沿用系统默认路由）</span>
              <select v-model="form.review_llm_profile_id">
                <option value="">默认 AI 路由</option>
                <option v-for="p in llmProfiles" :key="p.id" :value="p.id">{{ p.name }} ({{ p.model }})</option>
              </select>
            </label>

            <div class="row" style="gap: 8px; flex-wrap: wrap; align-items: center">
              <span class="muted" style="font-size: 12px">本步失败且无失败分支连线时：</span>
              <button
                type="button"
                class="quick-pill"
                :class="{ active: (selectedStep.on_failure || 'abort') === 'abort' }"
                @click="setStepFailurePolicy('abort')"
              >
                立即中止流程
              </button>
              <button
                type="button"
                class="quick-pill"
                :class="{ active: selectedStep.on_failure === 'continue' }"
                @click="setStepFailurePolicy('continue')"
              >
                记录失败并继续下一步
              </button>
              <button
                v-if="selectedStep.kind === 'shell_cmd' || selectedStep.kind === 'agent_prompt'"
                type="button"
                class="quick-pill"
                :class="{ active: selectedStep.on_failure === 'retry_with_agent' }"
                @click="setStepFailurePolicy('retry_with_agent')"
              >
                单步内部交给 AI 重试
              </button>
              <label
                v-if="selectedStep.on_failure === 'retry_with_agent'"
                class="row"
                style="gap: 5px; font-size: 12px"
              >
                <span class="muted">最多</span>
                <input
                  v-model.number="selectedStep.max_retries"
                  type="number"
                  min="1"
                  max="5"
                  style="width: 58px; padding: 3px 6px"
                />
                <span class="muted">轮</span>
              </label>
            </div>
          </div>
        </details>
      </div>

      <!-- Collapsible Global Defaults -->
      <details class="lg-disclosure">
        <summary>全局公共约束与总超时设置（可选）</summary>
        <div class="lg-disclosure-body grid-2">
          <label class="field">
            <span>全局公共规则（注入到整个流程最前面）</span>
            <textarea v-model="form.prompt_template" rows="2" placeholder="可选：写给整个流程所有步骤的通用约束" />
          </label>
          <label class="field">
            <span>整个流程总超时上限（秒）</span>
            <input v-model.number="form.timeout_sec" type="number" min="30" />
          </label>
        </div>
      </details>
    </template>

    <!-- ==================== MODE B: PRESET 8-STAGE FLOWCHART ==================== -->
    <template v-else>
      <div class="wf-canvas stack" style="gap: 14px">
        <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
          <div class="row" style="gap: 10px; flex-wrap: wrap; align-items: center">
            <strong style="font-size: 13.5px">标准 8 阶段执行流程图</strong>
            <span class="badge">已启用 {{ form.stages.length }} / {{ PRESET_STAGES.length }} 个节点</span>
          </div>
          <button type="button" class="quick-pill" @click="convertPresetToCustomSteps">
            将以上预设导入为自由步骤 →
          </button>
        </div>

        <div class="flow-lane">
          <div class="flow-terminal">开始</div>
          <template v-for="st in ROW1_STAGES" :key="st.key">
            <div class="flow-arrow" :class="{ muted: !isPresetEnabled(st.key) }" aria-hidden="true">→</div>
            <div
              class="flow-node"
              :class="{ skipped: !isPresetEnabled(st.key), selected: selectedPresetKey === st.key }"
              @click="selectedPresetKey = st.key"
            >
              <div class="flow-node-top">
                <span class="node-step" :class="{ off: !isPresetEnabled(st.key) }">
                  {{ isPresetEnabled(st.key) ? presetOrderNumber(st.key) : '跳过' }}
                </span>
                <button
                  type="button"
                  class="node-switch"
                  :class="{ on: isPresetEnabled(st.key) }"
                  @click.stop="togglePresetStage(st.key)"
                >
                  {{ isPresetEnabled(st.key) ? '启用' : '关闭' }}
                </button>
              </div>
              <div class="flow-node-title">{{ st.label }}</div>
              <div class="flow-node-desc">{{ st.shortDesc }}</div>
              <div class="flow-node-meta">{{ presetBadgeSummary(st.key) }}</div>
            </div>
          </template>
        </div>

        <div class="flow-connector-bar">
          <div class="fix-loop-pill" :class="{ active: hasPresetFixLoop }">
            <span class="loop-icon">↩</span>
            <span v-if="hasPresetFixLoop">
              闭环自动修复：若「命令门禁」失败，自动退回「Agent 执行」修复（最多 {{ form.max_fix_rounds }} 轮）
            </span>
            <span v-else>未启用门禁失败自动回退</span>
          </div>
          <div class="lane-turn">进入守卫与交付 ↓</div>
        </div>

        <div class="flow-lane">
          <template v-for="(st, idx) in ROW2_STAGES" :key="st.key">
            <div v-if="idx > 0" class="flow-arrow" :class="{ muted: !isPresetEnabled(st.key) }" aria-hidden="true">→</div>
            <div
              class="flow-node"
              :class="{ skipped: !isPresetEnabled(st.key), selected: selectedPresetKey === st.key }"
              @click="selectedPresetKey = st.key"
            >
              <div class="flow-node-top">
                <span class="node-step" :class="{ off: !isPresetEnabled(st.key) }">
                  {{ isPresetEnabled(st.key) ? presetOrderNumber(st.key) : '跳过' }}
                </span>
                <button
                  type="button"
                  class="node-switch"
                  :class="{ on: isPresetEnabled(st.key) }"
                  @click.stop="togglePresetStage(st.key)"
                >
                  {{ isPresetEnabled(st.key) ? '启用' : '关闭' }}
                </button>
              </div>
              <div class="flow-node-title">{{ st.label }}</div>
              <div class="flow-node-desc">{{ st.shortDesc }}</div>
              <div class="flow-node-meta">{{ presetBadgeSummary(st.key) }}</div>
            </div>
          </template>
          <div class="flow-arrow" aria-hidden="true">→</div>
          <div class="flow-terminal done">完成</div>
        </div>
      </div>

      <!-- Preset Stage Inspector -->
      <div class="wf-inspector stack" style="gap: 10px">
        <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
          <div class="stack" style="gap: 2px">
            <strong>{{ selectedPresetStage.label }}</strong>
            <span class="muted" style="font-size: 12px">{{ selectedPresetStage.detailDesc }}</span>
          </div>
          <button type="button" class="ghost" @click="togglePresetStage(selectedPresetStage.key)">
            {{ isPresetEnabled(selectedPresetStage.key) ? '跳过此节点' : '启用此节点' }}
          </button>
        </div>
        <template v-if="selectedPresetStage.key === 'plan_contract'">
          <label class="field">
            <span>Prompt 约束模板</span>
            <textarea v-model="form.prompt_template" rows="3" />
          </label>
        </template>
        <template v-else-if="selectedPresetStage.key === 'reproduce'">
          <label class="field">
            <span>默认复现命令</span>
            <input v-model="form.reproduce_command" placeholder="可选" />
          </label>
        </template>
        <template v-else-if="selectedPresetStage.key === 'execute'">
          <label class="field" style="max-width: 240px">
            <span>单次超时（秒）</span>
            <input v-model.number="form.timeout_sec" type="number" min="30" />
          </label>
        </template>
        <template v-else-if="selectedPresetStage.key === 'scope_guard'">
          <div class="grid-2">
            <label class="field"><span>最大改动文件数</span><input v-model.number="form.max_diff_files" type="number" min="0" /></label>
            <label class="field"><span>最大改动行数</span><input v-model.number="form.max_diff_lines" type="number" min="0" /></label>
            <label class="field"><span>允许路径白名单</span><textarea v-model="form.allowed_paths" rows="2" /></label>
            <label class="field"><span>禁止触碰黑名单</span><textarea v-model="form.forbidden_paths" rows="2" /></label>
          </div>
        </template>
        <template v-else-if="selectedPresetStage.key === 'verify_gate'">
          <div class="grid-2">
            <label class="field"><span>验证门禁命令（每行一条）</span><textarea v-model="form.verify_commands" rows="3" /></label>
            <label class="field"><span>最大自动修复轮次（0–5）</span><input v-model.number="form.max_fix_rounds" type="number" min="0" max="5" /></label>
          </div>
        </template>
        <template v-else-if="selectedPresetStage.key === 'independent_review'">
          <label class="field" style="max-width: 380px">
            <span>独立审校 AI 模型</span>
            <select v-model="form.review_llm_profile_id">
              <option value="">默认 AI 路由</option>
              <option v-for="p in llmProfiles" :key="p.id" :value="p.id">{{ p.name }} ({{ p.model }})</option>
            </select>
          </label>
        </template>
        <template v-else-if="selectedPresetStage.key === 'deliver'">
          <div class="delivery-grid">
            <button
              v-for="opt in DELIVERY_OPTIONS"
              :key="opt.key"
              type="button"
              class="delivery-card"
              :class="{ active: form.delivery_policy === opt.key }"
              @click="form.delivery_policy = opt.key"
            >
              <strong>{{ opt.title }}</strong>
              <span class="muted">{{ opt.desc }}</span>
            </button>
          </div>
        </template>
      </div>
    </template>
  </div>
</template>

<style scoped>
.mode-pill,
.quick-pill {
  padding: 5px 11px;
  font-size: 12px;
  border-radius: 999px;
  background: var(--bg-elevated);
  color: var(--text-secondary);
  border: 1px solid var(--hairline);
}
.mode-pill:hover,
.quick-pill:hover {
  background: var(--bg-hover);
  color: var(--text-primary);
}
.mode-pill.active,
.mode-pill.active:hover,
.quick-pill.active,
.quick-pill.active:hover {
  background: var(--accent-primary);
  color: var(--accent-primary-ink);
  border-color: transparent;
  font-weight: 600;
}
.wf-canvas {
  padding: 14px 16px;
  border-radius: 12px;
  background-color: var(--bg-canvas);
  background-image: radial-gradient(var(--hairline-strong) 1px, transparent 1px);
  background-size: 16px 16px;
  border: 1px solid var(--hairline);
}
.quick-loop-bar {
  padding: 10px 12px;
  border-radius: 9px;
  background: var(--bg-panel);
  border: 1px solid var(--accent-amber);
}
.svg-graph-scroll {
  overflow-x: auto;
  overflow-y: hidden;
  padding: 4px 2px 6px;
}
.svg-graph-stage {
  position: relative;
  min-width: 100%;
}
.svg-edges-layer {
  position: absolute;
  inset: 0;
  pointer-events: none;
  overflow: visible;
}
.graph-abs {
  position: absolute;
}
.edge-label-pill {
  position: absolute;
  transform: translate(-50%, -50%);
  padding: 2px 8px;
  border-radius: 999px;
  font-size: 10.5px;
  font-weight: 600;
  white-space: nowrap;
  cursor: pointer;
  background: var(--bg-panel);
  color: var(--text-primary);
  border: 1px solid var(--hairline-strong);
  box-shadow: 0 1px 3px rgba(0, 0, 0, 0.08);
  z-index: 3;
}
.edge-label-pill.loop {
  background: var(--warn-bg);
  color: var(--warn-text);
  border-color: #f59e0b;
}
.edge-label-pill.ok {
  background: var(--ok-bg);
  color: var(--accent-emerald);
  border-color: #10b981;
}
.edge-label-pill.err {
  background: rgba(239, 68, 68, 0.12);
  color: #ef4444;
  border-color: #ef4444;
}
.edge-label-pill.cond {
  background: var(--warn-bg);
  color: var(--warn-text);
  border-color: #f59e0b;
}
.loop-badge {
  background: var(--warn-bg);
  color: var(--warn-text);
  border-color: #f59e0b;
}
.edge-mode-parallel {
  background: var(--bg-active);
  color: var(--accent-primary);
}
.edge-mode-branch,
.edge-mode-loop {
  background: var(--warn-bg);
  color: var(--warn-text);
}
.edge-editor-box {
  padding: 10px 12px;
  border-radius: 9px;
  background: var(--bg-panel);
  border: 1px solid var(--hairline);
}
.edge-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  padding: 7px 9px;
  border-radius: 8px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
}
.edge-row.is-loop {
  border-color: rgba(245, 158, 11, 0.55);
}
.flow-lane {
  display: flex;
  align-items: stretch;
  gap: 6px;
  overflow-x: auto;
  padding: 4px 2px;
}
.flow-terminal {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  align-self: center;
  padding: 0 10px;
  border-radius: 999px;
  font-size: 12px;
  font-weight: 600;
  background: var(--bg-elevated);
  color: var(--text-primary);
  border: 1px solid var(--hairline-strong);
  white-space: nowrap;
  flex-shrink: 0;
  z-index: 2;
}
.flow-terminal.done {
  background: var(--ok-bg);
  color: var(--accent-emerald);
  border-color: var(--accent-emerald);
}
.flow-arrow {
  align-self: center;
  color: var(--accent-primary);
  font-size: 16px;
  font-weight: 700;
  flex-shrink: 0;
  user-select: none;
}
.flow-arrow.muted {
  color: var(--text-muted);
  opacity: 0.45;
}
.custom-node {
  box-sizing: border-box;
  padding: 9px 11px;
  border-radius: 10px;
  background: var(--bg-panel);
  border: 1.5px solid var(--hairline-strong);
  cursor: pointer;
  display: flex;
  flex-direction: column;
  gap: 4px;
  z-index: 2;
  transition: border-color 0.14s ease, box-shadow 0.14s ease, opacity 0.14s ease;
}
.flow-node {
  flex: 1 1 0;
  min-width: 170px;
  padding: 10px 12px;
  border-radius: 10px;
  background: var(--bg-panel);
  border: 1.5px solid var(--hairline-strong);
  cursor: pointer;
  display: flex;
  flex-direction: column;
  gap: 5px;
  transition: border-color 0.14s ease, box-shadow 0.14s ease, transform 0.14s ease, opacity 0.14s ease;
}
.custom-node:hover,
.flow-node:hover {
  border-color: var(--accent-primary);
}
.custom-node.skipped,
.flow-node.skipped {
  border-style: dashed;
  background: var(--bg-surface);
  opacity: 0.56;
}
.custom-node.selected,
.flow-node.selected {
  border-style: solid;
  border-color: var(--accent-primary);
  box-shadow: 0 0 0 3px var(--bg-active-strong);
  opacity: 1;
}
.custom-node-top,
.flow-node-top {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 4px;
}
.node-step {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  min-width: 20px;
  height: 20px;
  padding: 0 6px;
  border-radius: 999px;
  font-size: 11px;
  font-weight: 700;
  background: var(--bg-active);
  color: var(--accent-primary);
}
.node-step.off {
  background: var(--bg-subtle);
  color: var(--text-muted);
}
.kind-badge {
  padding: 1px 5px;
  border-radius: 5px;
  font-size: 10px;
  font-weight: 600;
  background: var(--bg-subtle);
  color: var(--text-secondary);
  white-space: nowrap;
}
.kind-badge.branch-mini {
  background: var(--bg-active);
  color: var(--accent-primary);
}
.kind-badge.env-lock-mini {
  background: color-mix(in srgb, var(--accent-amber) 18%, transparent);
  color: var(--accent-amber);
  max-width: 96px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.env-lock-config-box {
  padding: 10px 12px;
  border-radius: 8px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
}
.env-lock-config-head {
  display: flex;
  flex-direction: column;
  gap: 4px;
}
.env-lock-toggle {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  cursor: pointer;
  font-size: 12.5px;
  color: var(--text-primary);
}
.mini-icon-btn {
  padding: 1px 4px;
  font-size: 10.5px;
  border-radius: 4px;
  background: var(--bg-elevated);
  color: var(--text-secondary);
  border: 1px solid var(--hairline);
}
.mini-icon-btn:hover:not(:disabled) {
  color: var(--text-primary);
  border-color: var(--accent-primary);
}
.mini-icon-btn.del:hover:not(:disabled) {
  color: var(--accent-rose);
  border-color: var(--accent-rose);
}
.mini-icon-btn.off {
  opacity: 0.6;
}
.node-switch {
  padding: 2px 8px;
  font-size: 11px;
  border-radius: 999px;
  background: var(--bg-elevated);
  color: var(--text-secondary);
  border: 1px solid var(--hairline);
}
.node-switch.on {
  background: var(--ok-bg);
  color: var(--accent-emerald);
  border-color: transparent;
  font-weight: 600;
}
.flow-node-title {
  font-size: 13px;
  font-weight: 600;
  color: var(--text-primary);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.flow-node-desc {
  font-size: 11.5px;
  color: var(--text-secondary);
  line-height: 1.35;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.flow-node-meta {
  font-size: 11px;
  color: var(--text-code);
  font-family: var(--font-mono);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.flow-connector-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  flex-wrap: wrap;
}
.fix-loop-pill {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 5px 11px;
  border-radius: 999px;
  font-size: 11.5px;
  background: var(--bg-surface);
  color: var(--text-secondary);
  border: 1px dashed var(--hairline-strong);
}
.fix-loop-pill.active {
  background: var(--warn-bg);
  color: var(--warn-text);
  border: 1px solid var(--accent-amber);
}
.lane-turn {
  font-size: 12px;
  font-weight: 600;
  color: var(--accent-primary);
  padding: 3px 10px;
  border-radius: 999px;
  background: var(--bg-active);
}
.wf-inspector {
  padding: 14px 16px;
  border-radius: 10px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
}
.inspector-badge {
  background: var(--bg-active);
  color: var(--accent-primary);
  font-weight: 600;
}
.grid-2 {
  display: grid;
  grid-template-columns: repeat(2, 1fr);
  gap: 12px;
}
.delivery-grid {
  display: grid;
  grid-template-columns: repeat(3, 1fr);
  gap: 10px;
}
.delivery-card {
  text-align: left;
  padding: 11px 12px;
  border-radius: 9px;
  background: var(--bg-panel);
  color: var(--text-primary);
  border: 1.5px solid var(--hairline);
  display: flex;
  flex-direction: column;
  gap: 4px;
  white-space: normal;
  line-height: 1.45;
}
.delivery-card strong {
  font-size: 13px;
}
.delivery-card span {
  font-size: 11.5px;
}
.delivery-card:hover,
.delivery-card.active {
  border-color: var(--accent-primary);
}
.delivery-card.active {
  background: var(--bg-active);
}
@media (max-width: 820px) {
  .grid-2,
  .delivery-grid {
    grid-template-columns: 1fr;
  }
}
</style>
