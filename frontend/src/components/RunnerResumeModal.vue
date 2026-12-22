<script setup lang="ts">
/**
 * RunnerResumeModal — 自动执行断点续跑配置弹窗
 *
 * 契约边界：
 * - Props：`open` 显隐、`detail` 中断执行详情（含阶段快照与失败分类）、`runners` 候选执行器列表、`busy` 提交态。
 * - Emits：`close` 关闭弹窗；`submit` 携带 `run_id`、选定 `runner_id` 与可选补充排障提示交由父级触发续跑接口。
 */
import { computed, ref, watch } from 'vue'
import type { AgentRunner, AutoRunDetail } from '../types/models'

const props = defineProps<{
  open: boolean
  detail: AutoRunDetail | null
  runners: AgentRunner[]
  busy: boolean
}>()

const emit = defineEmits<{
  (e: 'close'): void
  (e: 'submit', payload: { run_id: string; runner_id: string; guidance: string }): void
}>()

const runnerId = ref('')
const guidance = ref('')

const enabledRunners = computed(() => props.runners.filter((r) => r.enabled))

const passedStages = computed(() =>
  (props.detail?.stages || []).filter((st) => st.status === 'passed' || st.status === 'skipped'),
)

// 定位首个未通过且未跳过的步骤作为续跑起点，与后端保留已完成阶段并从断点恢复的语义对齐
const resumeStage = computed(() => {
  const stages = props.detail?.stages || []
  const firstIncomplete = stages.find((st) => st.status !== 'passed' && st.status !== 'skipped')
  if (firstIncomplete) return firstIncomplete
  return null
})

const failureInfo = computed(() => {
  const cat = (props.detail?.run.failure_category || '').trim()
  switch (cat) {
    case 'quota_exhausted':
      return {
        label: '配额/限流耗尽',
        hint: '建议在下方切换至其他可用执行器后再续跑，避免立即再次触发限流。',
        suggestSwitch: true,
      }
    case 'auth_expired':
      return {
        label: '凭证/登录失效',
        hint: '建议先重新登录当前 CLI 或直接切换至备用执行器继续。',
        suggestSwitch: true,
      }
    case 'inactivity_timeout':
      return {
        label: '静默卡死超时',
        hint: '前序步骤与工作区改动已保留，建议补充明确的范围或排查约束后从中断步骤续跑。',
        suggestSwitch: false,
      }
    case 'step_timeout':
      return {
        label: '步骤执行超时',
        hint: '可保留原工作区续跑，或在下方提示中指示 Agent 分批处理未完成项。',
        suggestSwitch: false,
      }
    case 'network_error':
      return {
        label: '网络/上游异常',
        hint: '属于瞬态网络或上游抖动，通常可直接保留原执行器从断点续跑。',
        suggestSwitch: false,
      }
    case 'interrupted':
      return {
        label: '进程中断可恢复',
        hint: '执行现场已保留，可直接从断点恢复。',
        suggestSwitch: false,
      }
    case 'execution_error':
      return {
        label: '执行异常',
        hint: '可在下方补充排障提示或缩小改动范围后从中断节点续跑。',
        suggestSwitch: false,
      }
    default:
      return null
  }
})

watch(
  () => [props.open, props.detail?.run.id] as const,
  ([isOpen]) => {
    if (!isOpen || !props.detail) return
    const run = props.detail.run
    const currentId = run.active_runner_id || run.runner_id || ''
    if (failureInfo.value?.suggestSwitch) {
      // 配额耗尽或登录失效时自动推荐备用执行器，且限定相同 execution_mode 以确保仍可访问原隔离 Worktree
      const alt = enabledRunners.value.find((r) => r.id !== currentId && r.execution_mode === run.execution_mode)
      runnerId.value = alt?.id || currentId || enabledRunners.value[0]?.id || ''
    } else {
      // 瞬态异常或超时优先保留原执行器，最大化复用既有 CLI 会话上下文
      runnerId.value = currentId || enabledRunners.value[0]?.id || ''
    }
    guidance.value = ''
  },
  { immediate: true },
)

function handleSubmit() {
  if (!props.detail?.run.id) return
  emit('submit', {
    run_id: props.detail.run.id,
    runner_id: runnerId.value,
    guidance: guidance.value.trim(),
  })
}
</script>

<template>
  <div v-if="open && detail" class="lg-modal-backdrop" @click.self="emit('close')">
    <div class="lg-modal-card" style="width: min(600px, 100%)">
      <div class="lg-modal-head">
        <h3>断点续跑（保留原 Worktree 与已完成步骤）</h3>
        <button class="ghost" @click="emit('close')">关闭</button>
      </div>
      <div class="lg-modal-body stack" style="gap: 12px">
        <!-- Checkpoint summary -->
        <div class="resume-checkpoint-box stack" style="gap: 6px">
          <div class="row" style="justify-content: space-between; gap: 8px; flex-wrap: wrap">
            <strong style="font-size: 12.5px">断点现场概览</strong>
            <span v-if="failureInfo" class="pill st-err">{{ failureInfo.label }}</span>
          </div>
          <div class="resume-checkpoint-grid">
            <div>
              <span class="muted">已通过可跳过：</span>
              <strong>{{ passedStages.length }} / {{ detail.stages.length || 1 }} 步</strong>
            </div>
            <div>
              <span class="muted">续跑起点：</span>
              <strong>
                {{
                  resumeStage
                    ? `步骤 ${resumeStage.seq}「${resumeStage.stage}」`
                    : detail.run.current_stage || '当前中断节点'
                }}
              </strong>
            </div>
            <div>
              <span class="muted">隔离工作区：</span>
              <span v-if="detail.run.worktree_path && !detail.run.worktree_cleaned" class="ckpt-ok">
                完好保留（<code>{{ detail.run.work_branch || 'worktree' }}</code>）
              </span>
              <span v-else-if="detail.run.worktree_cleaned" class="ckpt-warn">
                已清理，续跑将重建工作区
              </span>
              <span v-else class="muted">只读/默认目录</span>
            </div>
          </div>
          <div v-if="failureInfo?.hint" class="resume-hint">
            {{ failureInfo.hint }}
          </div>
          <div v-if="detail.run.error_msg" class="resume-err-snippet" :title="detail.run.error_msg">
            上次报错：{{ detail.run.error_msg.slice(0, 180) }}{{ detail.run.error_msg.length > 180 ? '…' : '' }}
          </div>
        </div>

        <label class="field">
          <span>执行器（保持原执行器可复用会话，或切换备用执行器）</span>
          <select v-model="runnerId">
            <option v-for="r in enabledRunners" :key="r.id" :value="r.id">
              {{ r.name }}（{{ r.driver }}）{{ r.id === (detail.run.active_runner_id || detail.run.runner_id) ? ' · 原执行器' : '' }}
            </option>
          </select>
        </label>

        <label class="field">
          <span>补充指令或排障提示（可选）</span>
          <textarea
            v-model="guidance"
            rows="3"
            placeholder="例如：跳过已验证的步骤，直接修复单元测试失败并提交…"
          />
        </label>
      </div>
      <div class="lg-modal-foot">
        <button class="ghost" @click="emit('close')">取消</button>
        <button class="primary" :disabled="busy" @click="handleSubmit">
          {{ busy ? '恢复中…' : '立即断点续跑' }}
        </button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.resume-checkpoint-box {
  padding: 10px 12px;
  border-radius: 10px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
  font-size: 12px;
}

.resume-checkpoint-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(170px, 1fr));
  gap: 6px 12px;
}

.ckpt-ok {
  color: var(--accent-green, #2ea043);
  font-weight: 500;
}

.ckpt-warn {
  color: var(--accent-amber, #d29922);
  font-weight: 500;
}

.resume-hint {
  color: var(--text-muted);
  font-size: 11.5px;
  line-height: 1.5;
}

.resume-err-snippet {
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
  font-size: 11px;
  color: var(--accent-red, #cf222e);
  background: color-mix(in srgb, var(--accent-red, #cf222e) 9%, transparent);
  border-radius: 6px;
  padding: 6px 8px;
  word-break: break-word;
}
</style>
