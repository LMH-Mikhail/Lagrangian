<script setup lang="ts">
/**
 * WorkflowTemplateModal — 工作流模板新建/编辑全屏弹窗（Teleport 至 body）
 *
 * 契约边界：
 * - Props：`open` 显隐、`isCreating` / `isBuiltin` 决定 ID 输入与「恢复默认」按钮可见性、`busy` 提交态、`modelValue` 表单草稿、`llmProfiles` 审校模型候选。
 * - Emits：`update:modelValue` 同步草稿；`close` / `save` / `reset` 将关闭、持久化保存与内置模板重置委派给父级。
 */
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import WorkflowFlowEditor, {
  PRESET_STAGES,
  type WorkflowFlowDraft,
} from './WorkflowFlowEditor.vue'
import type { LLMProfile } from '../types/models'

export interface TemplateFormModel extends WorkflowFlowDraft {
  id: string
  name: string
  description: string
  enabled: boolean
}

const props = defineProps<{
  open: boolean
  isCreating: boolean
  isBuiltin: boolean
  busy: boolean
  modelValue: TemplateFormModel
  llmProfiles: LLMProfile[]
}>()

const emit = defineEmits<{
  (e: 'update:modelValue', v: TemplateFormModel): void
  (e: 'close'): void
  (e: 'save'): void
  (e: 'reset'): void
}>()

const editorMode = ref<'custom' | 'preset'>('custom')

const form = computed({
  get: () => props.modelValue,
  set: (v: TemplateFormModel) => emit('update:modelValue', v),
})

watch(
  () => props.open,
  (val) => {
    if (!val) return
    // 每次打开弹窗按模板既有结构自动落位模式：新建或已定义自定义 steps 时进入自由流程图，否则沿用经典 8 阶段视图
    if (props.isCreating || (props.modelValue.steps && props.modelValue.steps.length > 0)) {
      editorMode.value = 'custom'
    } else {
      editorMode.value = 'preset'
    }
  },
)

function onKeydown(e: KeyboardEvent) {
  if (!props.open) return
  if (e.key === 'Escape') {
    e.preventDefault()
    emit('close')
  }
}

onMounted(() => window.addEventListener('keydown', onKeydown))
onBeforeUnmount(() => window.removeEventListener('keydown', onKeydown))

function handleSave() {
  // 经典预设模式下保存前主动清空 steps 与 edges，确保后端执行引擎按 stages 管线调度而不被旧自定义步骤残留覆盖
  if (editorMode.value === 'preset') {
    form.value.steps = []
    form.value.edges = []
  }
  emit('save')
}

const footerFlowPreview = computed(() => {
  if (editorMode.value === 'custom') {
    const active = form.value.steps.filter((s) => s.enabled)
    const modeTag = form.value.step_execution_mode === 'single_session' ? '单次连续会话' : '逐节点引擎调度'
    const edgeCount = (form.value.edges || []).length
    const loopCount = (form.value.edges || []).filter((e) => e.is_loop).length
    const topoSuffix =
      edgeCount > 0 ? ` · ${edgeCount} 条连线${loopCount > 0 ? `（含 ${loopCount} 处循环）` : ''}` : ''
    return active.length > 0
      ? `[${modeTag}${topoSuffix}] ${active.map((s) => s.name || '未命名步骤').join(' → ')}`
      : '请至少保留 1 个启用步骤'
  }
  return form.value.stages
    .map((k) => PRESET_STAGES.find((s) => s.key === k)?.label || k)
    .join(' → ')
})

const canSave = computed(() => {
  if (!form.value.name.trim()) return false
  if (editorMode.value === 'custom') {
    return form.value.steps.some((s) => s.enabled)
  }
  return form.value.stages.length > 0
})
</script>

<template>
  <Teleport to="body">
    <div v-if="open" class="wf-backdrop" role="dialog" aria-modal="true" @click.self="emit('close')">
      <div class="wf-modal">
        <!-- Header -->
        <div class="wf-head">
          <div class="stack" style="gap: 2px">
            <div class="row" style="gap: 8px; align-items: center; flex-wrap: wrap">
              <h3 style="margin: 0; font-size: 16px">
                {{ isCreating ? '新建工作流模板' : `编辑工作流模板 · ${form.name || form.id}` }}
              </h3>
              <span v-if="!isCreating" class="badge">{{ form.id }}</span>
              <span class="badge">{{ isBuiltin ? '内置可定制' : '自定义模板' }}</span>
            </div>
            <span class="muted" style="font-size: 12px">
              像画流程图一样自由定义每一步的名称与给 AI 的要求，不限定任何固定业务场景。
            </span>
          </div>
          <div class="row" style="gap: 8px">
            <button v-if="!isCreating && isBuiltin" type="button" class="ghost" :disabled="busy" @click="emit('reset')">
              恢复默认
            </button>
            <button type="button" class="ghost" @click="emit('close')">关闭</button>
          </div>
        </div>

        <!-- Scrollable Body -->
        <div class="wf-body stack" style="gap: 14px">
          <!-- Basic Metadata Strip -->
          <div class="wf-meta-bar">
            <label v-if="isCreating" class="field">
              <span>模板 ID（留空自动生成）</span>
              <input v-model="form.id" placeholder="例如 my_workflow" />
            </label>
            <label class="field">
              <span>模板名称 *</span>
              <input v-model="form.name" placeholder="输入模板名称" />
            </label>
            <label class="field" style="flex: 1.4">
              <span>一句话说明</span>
              <input v-model="form.description" placeholder="简述该流程的目标与适用范围" />
            </label>
            <div class="field" style="min-width: 210px">
              <span>工作区隔离模式</span>
              <div class="row" style="gap: 6px; margin-top: 2px">
                <button
                  type="button"
                  class="mode-pill"
                  :class="{ active: form.workspace_mode !== 'readonly' }"
                  @click="form.workspace_mode = 'worktree'"
                >
                  Worktree 隔离
                </button>
                <button
                  type="button"
                  class="mode-pill"
                  :class="{ active: form.workspace_mode === 'readonly' }"
                  @click="form.workspace_mode = 'readonly'"
                >
                  只读零改动
                </button>
              </div>
            </div>
          </div>

          <WorkflowFlowEditor
            v-model="form"
            v-model:mode="editorMode"
            :llm-profiles="llmProfiles"
          />
        </div>

        <!-- Footer -->
        <div class="wf-foot">
          <span class="muted" style="font-size: 12px">{{ footerFlowPreview }}</span>
          <div class="row" style="gap: 8px">
            <button type="button" class="ghost" @click="emit('close')">取消</button>
            <button type="button" class="primary" :disabled="busy || !canSave" @click="handleSave">
              {{ busy ? '保存中…' : '保存模板配置' }}
            </button>
          </div>
        </div>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.wf-backdrop {
  position: fixed;
  inset: 0;
  z-index: 1100;
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 20px;
  background: rgba(0, 0, 0, 0.5);
  backdrop-filter: blur(4px);
}
.wf-modal {
  width: 100%;
  max-width: 1060px;
  max-height: 92vh;
  background: var(--bg-panel);
  color: var(--text-primary);
  border: 1px solid var(--hairline-strong);
  border-radius: var(--radius-lg);
  box-shadow: var(--overlay-shadow);
  display: flex;
  flex-direction: column;
  overflow: hidden;
}
.wf-head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 12px;
  padding: 15px 20px;
  border-bottom: 1px solid var(--hairline);
}
.wf-body {
  padding: 15px 20px;
  overflow-y: auto;
  flex: 1;
}
.wf-foot {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
  padding: 12px 20px;
  border-top: 1px solid var(--hairline);
  background: var(--bg-surface);
}
.wf-meta-bar {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
  padding: 12px 14px;
  border-radius: 10px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
}
.wf-meta-bar > .field {
  flex: 1;
  min-width: 170px;
}
.mode-pill {
  padding: 5px 11px;
  font-size: 12px;
  border-radius: 999px;
  background: var(--bg-elevated);
  color: var(--text-secondary);
  border: 1px solid var(--hairline);
}
.mode-pill:hover {
  background: var(--bg-hover);
  color: var(--text-primary);
}
.mode-pill.active,
.mode-pill.active:hover {
  background: var(--accent-primary);
  color: var(--accent-primary-ink);
  border-color: transparent;
  font-weight: 600;
}
</style>
