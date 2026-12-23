<script setup lang="ts">
/**
 * SchedulePicker — 可视化 5 段 Cron 表达式选择器（支持 v-model 双向同步）
 *
 * 契约边界：
 * - Props：`modelValue` 当前 5 段 Cron 表达式（空串表示仅手动）；`allowManual` 控制是否展示「仅手动」模式页签。
 * - Emits：`update:modelValue` 向上游输出归一化后的 Cron 字符串或手写原始值。
 * - 同步机制：可视化控件、快捷预设与高级手写输入框三方双向联动；合法手写值实时反解回可视化模式，非法/复杂值退回 `custom` 模式保留原文。
 */
import { computed, nextTick, reactive, ref, watch } from 'vue'
import {
  SCHEDULE_PRESETS,
  WEEKDAY_OPTIONS,
  buildCronFromSchedule,
  describeCronExpr,
  parseCronToSchedule,
  previewNextRuns,
  validateCronExpr,
  type ScheduleMode,
} from '../utils/schedule'

const props = withDefaults(
  defineProps<{
    modelValue: string
    allowManual?: boolean
  }>(),
  {
    allowManual: true,
  },
)

const emit = defineEmits<{
  'update:modelValue': [value: string]
}>()

const state = reactive(parseCronToSchedule(props.modelValue))
const rawInput = ref(props.modelValue || '')
const addingTime = ref(false)
const pendingTime = ref('')
const pendingTimeInput = ref<HTMLInputElement | null>(null)

const MODE_TABS: { key: ScheduleMode; label: string }[] = [
  ...(props.allowManual ? [{ key: 'manual' as const, label: '仅手动' }] : []),
  { key: 'hours', label: '每隔几小时' },
  { key: 'minutes', label: '每隔几分钟' },
  { key: 'daily', label: '每天定时' },
  { key: 'weekly', label: '每周定时' },
]

const HOUR_INTERVALS = [1, 2, 3, 4, 6, 8, 12]
const MINUTE_INTERVALS = [5, 10, 15, 20, 30]
const QUICK_MINUTES = [0, 15, 30, 45]
const ALL_HOURS = Array.from({ length: 24 }, (_, i) => i)

// 仅在外部 modelValue 与本地 rawInput 存在实质差异时反解同步（如切换编辑不同规则），
// 避免内部手写或点选触发 emit 后回流覆盖用户正在输入中的自定义表达式
watch(
  () => props.modelValue,
  (val) => {
    const next = (val || '').trim()
    if (next === rawInput.value.trim()) return
    const parsed = parseCronToSchedule(next)
    Object.assign(state, parsed)
    rawInput.value = next
  },
)

function emitFromState() {
  const expr = buildCronFromSchedule(state)
  rawInput.value = expr
  emit('update:modelValue', expr)
}

function selectMode(mode: ScheduleMode) {
  state.mode = mode
  if (mode === 'daily' && state.times.length === 0) {
    state.times = [{ hour: 10, minute: 0 }]
    state.hours = [10]
    state.minute = 0
  }
  if (mode === 'weekly') {
    if (state.weekdays.length === 0) state.weekdays = [5]
    if (state.times.length === 0) {
      state.times = [{ hour: 18, minute: 0 }]
      state.hours = [18]
      state.minute = 0
    }
  }
  emitFromState()
}

function applyPreset(cron: string) {
  const parsed = parseCronToSchedule(cron)
  Object.assign(state, parsed)
  rawInput.value = cron
  emit('update:modelValue', cron)
}

function toggleWeekday(day: number) {
  const idx = state.weekdays.indexOf(day)
  if (idx >= 0) {
    // 至少保留 1 个星期，防止周字段被清空生成非法 Cron
    if (state.weekdays.length > 1) {
      state.weekdays.splice(idx, 1)
    }
  } else {
    state.weekdays.push(day)
  }
  emitFromState()
}

function formatTimeValue(h: number, m: number): string {
  return `${pad2(h)}:${pad2(m)}`
}

function syncTimes(nextList: Array<{ hour: number; minute: number }>) {
  const seen = new Set<string>()
  const deduped: Array<{ hour: number; minute: number }> = []
  for (const tp of nextList) {
    const h = Math.min(23, Math.max(0, Math.floor(tp.hour)))
    const m = Math.min(59, Math.max(0, Math.floor(tp.minute)))
    const key = `${h}:${m}`
    if (!seen.has(key)) {
      seen.add(key)
      deduped.push({ hour: h, minute: m })
    }
  }
  deduped.sort((a, b) => a.hour * 60 + a.minute - (b.hour * 60 + b.minute))
  state.times = deduped
  state.hours = Array.from(new Set(deduped.map((t) => t.hour))).sort((a, b) => a - b)
  if (deduped.length > 0) {
    state.minute = deduped[0].minute
  }
}

function updateTimePoint(idx: number, raw: string) {
  const m = raw.trim().match(/^(\d{1,2}):(\d{2})$/)
  if (!m) return
  const nextHour = Math.min(23, Math.max(0, Number.parseInt(m[1], 10)))
  const nextMinute = Math.min(59, Math.max(0, Number.parseInt(m[2], 10)))
  const nextTimes = state.times.map((tp, i) => (i === idx ? { hour: nextHour, minute: nextMinute } : tp))
  syncTimes(nextTimes)
  emitFromState()
}

function startAddTimePoint() {
  pendingTime.value = ''
  addingTime.value = true
  nextTick(() => {
    pendingTimeInput.value?.focus()
  })
}

function cancelAddTimePoint() {
  addingTime.value = false
  pendingTime.value = ''
}

function confirmAddTimePoint() {
  const m = pendingTime.value.trim().match(/^(\d{1,2}):(\d{2})$/)
  if (!m) return
  const nextHour = Math.min(23, Math.max(0, Number.parseInt(m[1], 10)))
  const nextMinute = Math.min(59, Math.max(0, Number.parseInt(m[2], 10)))
  syncTimes([...state.times, { hour: nextHour, minute: nextMinute }])
  addingTime.value = false
  pendingTime.value = ''
  emitFromState()
}

function removeTimePoint(idx: number) {
  // 至少保留 1 个触发时间点
  if (state.times.length <= 1) return
  syncTimes(state.times.filter((_, i) => i !== idx))
  emitFromState()
}

function onWindowChange() {
  // 保障 Cron 小时区间满足 startHour <= endHour，防止生成非法倒挂区间
  if (state.endHour < state.startHour) {
    state.endHour = state.startHour
  }
  emitFromState()
}

function onRawCronInput(val: string) {
  rawInput.value = val
  const trimmed = val.trim()
  if (!trimmed) {
    state.mode = 'manual'
    state.rawCron = ''
    emit('update:modelValue', '')
    return
  }
  // 合法表达式即时反解回可视化状态；尚未输入完整或语法有误时切入 custom 模式保留原文并由下方摘要展示错误
  if (validateCronExpr(trimmed) === null) {
    const parsed = parseCronToSchedule(trimmed)
    Object.assign(state, parsed)
  } else {
    state.mode = 'custom'
    state.rawCron = trimmed
  }
  emit('update:modelValue', trimmed)
}

const currentExpr = computed(() => (props.modelValue || '').trim())
const validationError = computed(() => validateCronExpr(currentExpr.value))
const summaryText = computed(() => describeCronExpr(currentExpr.value))
const nextRuns = computed(() => previewNextRuns(currentExpr.value, 3))

function pad2(n: number): string {
  return String(n).padStart(2, '0')
}
</script>

<template>
  <div class="sched-box stack" style="gap: 10px">
    <!-- Mode Tabs -->
    <div class="sched-tabs">
      <button
        v-for="tab in MODE_TABS"
        :key="tab.key"
        type="button"
        class="sched-tab"
        :class="{ active: state.mode === tab.key }"
        @click="selectMode(tab.key)"
      >
        {{ tab.label }}
      </button>
    </div>

    <!-- Quick Presets -->
    <div class="row sched-presets">
      <span class="muted" style="font-size: 11.5px">常用预设：</span>
      <button
        v-for="p in SCHEDULE_PRESETS"
        :key="p.cron"
        type="button"
        class="preset-chip"
        :class="{ active: currentExpr === p.cron }"
        @click="applyPreset(p.cron)"
      >
        {{ p.label }}
      </button>
    </div>

    <!-- Mode: Manual -->
    <div v-if="state.mode === 'manual'" class="muted" style="font-size: 12.5px">
      不自动定时执行，仅在点击「立即执行」或在聊天中手动提问时触发。
    </div>

    <!-- Mode: Every N Hours -->
    <div v-else-if="state.mode === 'hours'" class="stack" style="gap: 10px">
      <div class="sched-grid">
        <label class="field">
          <span>执行频率</span>
          <select v-model.number="state.intervalHours" @change="emitFromState">
            <option v-for="n in HOUR_INTERVALS" :key="n" :value="n">
              {{ n === 1 ? '每 1 小时' : `每隔 ${n} 小时` }}
            </option>
          </select>
        </label>
        <label class="field">
          <span>在每小时的第几分执行</span>
          <select v-model.number="state.minute" @change="emitFromState">
            <option v-for="m in QUICK_MINUTES" :key="m" :value="m">
              {{ m === 0 ? '整点 (:00)' : `:${pad2(m)}` }}
            </option>
          </select>
        </label>
        <label class="field">
          <span>执行日期</span>
          <select v-model="state.dayScope" @change="emitFromState">
            <option value="workdays">仅工作日（周一至周五）</option>
            <option value="every_day">每天（含周末）</option>
          </select>
        </label>
      </div>

      <div class="row" style="gap: 10px; flex-wrap: wrap">
        <label class="row" style="cursor: pointer; font-size: 12.5px">
          <input v-model="state.useHourWindow" type="checkbox" style="width: auto" @change="emitFromState" />
          <span>限定生效时段（避免夜间打扰）</span>
        </label>
        <template v-if="state.useHourWindow">
          <div class="row" style="gap: 6px; font-size: 12.5px">
            <select v-model.number="state.startHour" style="width: auto" @change="onWindowChange">
              <option v-for="h in ALL_HOURS" :key="h" :value="h">{{ pad2(h) }}:00</option>
            </select>
            <span class="muted">至</span>
            <select v-model.number="state.endHour" style="width: auto" @change="onWindowChange">
              <option v-for="h in ALL_HOURS" :key="h" :value="h" :disabled="h < state.startHour">
                {{ pad2(h) }}:00
              </option>
            </select>
          </div>
        </template>
      </div>
    </div>

    <!-- Mode: Every N Minutes -->
    <div v-else-if="state.mode === 'minutes'" class="stack" style="gap: 10px">
      <div class="sched-grid-2">
        <label class="field">
          <span>执行频率</span>
          <select v-model.number="state.intervalMinutes" @change="emitFromState">
            <option v-for="n in MINUTE_INTERVALS" :key="n" :value="n">每隔 {{ n }} 分钟</option>
          </select>
        </label>
        <label class="field">
          <span>执行日期</span>
          <select v-model="state.dayScope" @change="emitFromState">
            <option value="workdays">仅工作日（周一至周五）</option>
            <option value="every_day">每天（含周末）</option>
          </select>
        </label>
      </div>
      <div class="row" style="gap: 10px; flex-wrap: wrap">
        <label class="row" style="cursor: pointer; font-size: 12.5px">
          <input v-model="state.useHourWindow" type="checkbox" style="width: auto" @change="emitFromState" />
          <span>限定生效时段</span>
        </label>
        <template v-if="state.useHourWindow">
          <div class="row" style="gap: 6px; font-size: 12.5px">
            <select v-model.number="state.startHour" style="width: auto" @change="onWindowChange">
              <option v-for="h in ALL_HOURS" :key="h" :value="h">{{ pad2(h) }}:00</option>
            </select>
            <span class="muted">至</span>
            <select v-model.number="state.endHour" style="width: auto" @change="onWindowChange">
              <option v-for="h in ALL_HOURS" :key="h" :value="h" :disabled="h < state.startHour">
                {{ pad2(h) }}:59
              </option>
            </select>
          </div>
        </template>
      </div>
    </div>

    <!-- Mode: Daily / Weekly Fixed Time -->
    <div v-else-if="state.mode === 'daily' || state.mode === 'weekly'" class="stack" style="gap: 10px">
      <div v-if="state.mode === 'daily'" class="row" style="gap: 8px; flex-wrap: wrap">
        <span class="muted" style="font-size: 12.5px">执行日期：</span>
        <button
          type="button"
          class="day-pill"
          :class="{ active: state.dayScope === 'workdays' }"
          @click="state.dayScope = 'workdays'; emitFromState()"
        >
          仅工作日（周一至周五）
        </button>
        <button
          type="button"
          class="day-pill"
          :class="{ active: state.dayScope === 'every_day' }"
          @click="state.dayScope = 'every_day'; emitFromState()"
        >
          每天
        </button>
      </div>

      <div v-else class="row" style="gap: 6px; flex-wrap: wrap">
        <span class="muted" style="font-size: 12.5px">选择星期：</span>
        <button
          v-for="w in WEEKDAY_OPTIONS"
          :key="w.value"
          type="button"
          class="day-pill"
          :class="{ active: state.weekdays.includes(w.value) }"
          @click="toggleWeekday(w.value)"
        >
          {{ w.label }}
        </button>
      </div>

      <div class="stack" style="gap: 6px">
        <div class="row" style="gap: 8px; flex-wrap: wrap; align-items: center">
          <span class="muted" style="font-size: 13px">触发时间：</span>
          <span v-for="(tp, idx) in state.times" :key="`${idx}-${tp.hour}-${tp.minute}`" class="time-chip">
            <input
              type="time"
              class="time-chip-input"
              :value="formatTimeValue(tp.hour, tp.minute)"
              @change="updateTimePoint(idx, ($event.target as HTMLInputElement).value)"
            />
            <button
              v-if="state.times.length > 1"
              type="button"
              class="time-chip-del"
              title="移除该时间点"
              @click="removeTimePoint(idx)"
            >
              ×
            </button>
          </span>
          <template v-if="addingTime">
            <span class="time-chip time-chip-pending">
              <input
                ref="pendingTimeInput"
                v-model="pendingTime"
                type="time"
                class="time-chip-input"
                aria-label="选择新增触发时间"
                @keydown.enter.prevent="confirmAddTimePoint"
                @keydown.esc.prevent="cancelAddTimePoint"
              />
            </span>
            <button
              type="button"
              class="primary"
              style="padding: 4px 10px; font-size: 13px"
              :disabled="!/^\d{1,2}:\d{2}$/.test(pendingTime)"
              @click="confirmAddTimePoint"
            >
              确认
            </button>
            <button
              type="button"
              class="ghost"
              style="padding: 4px 10px; font-size: 13px"
              @click="cancelAddTimePoint"
            >
              取消
            </button>
          </template>
          <button
            v-else-if="state.times.length < 24"
            type="button"
            class="ghost"
            style="padding: 4px 10px; font-size: 13px"
            @click="startAddTimePoint"
          >
            + 添加时间点
          </button>
        </div>
      </div>
    </div>

    <!-- Mode: Custom fallback hint -->
    <div v-else class="muted" style="font-size: 12.5px">
      当前为自定义 Cron 表达式，可在下方「高级」栏修改，或点击上方标签切换回可视化选择。
    </div>

    <!-- Live Summary & Upcoming Runs -->
    <div class="sched-summary" :class="{ invalid: !!validationError }">
      <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 6px">
        <strong style="font-size: 13px">{{ validationError ? validationError : summaryText }}</strong>
        <code v-if="currentExpr && !validationError" class="sched-cron-badge">{{ currentExpr }}</code>
      </div>
      <div v-if="nextRuns.length > 0" class="muted" style="font-size: 11.5px; margin-top: 3px">
        最近执行：{{ nextRuns.join(' · ') }}
      </div>
    </div>

    <!-- Collapsible Advanced Cron Input -->
    <details class="lg-disclosure" :open="state.mode === 'custom' || !!validationError">
      <summary>高级：查看或手写 5 段 Cron 表达式</summary>
      <div class="lg-disclosure-body">
        <label class="field">
          <span>Cron 表达式（分 时 日 月 周，支持分号 `;` 分隔多条，留空表示仅手动触发）</span>
          <input
            :value="rawInput"
            placeholder="例如：30 3 * * *; 45 14 * * *"
            @input="onRawCronInput(($event.target as HTMLInputElement).value)"
          />
        </label>
      </div>
    </details>
  </div>
</template>

<style scoped>
.sched-box {
  background: var(--bg-elevated);
  border: none;
  border-radius: 10px;
  padding: 12px 14px;
}
.sched-tabs {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}
.sched-tab {
  padding: 5px 12px;
  font-size: 13px;
  border-radius: 7px;
  background: var(--bg-surface);
  color: var(--text-secondary);
  border: none;
}
.sched-tab:hover {
  background: var(--bg-hover);
  color: var(--text-primary);
}
.sched-tab.active,
.sched-tab.active:hover {
  background: var(--accent-primary);
  color: var(--accent-primary-ink);
  font-weight: 600;
}
.sched-presets {
  flex-wrap: wrap;
  gap: 6px;
  align-items: center;
}
.preset-chip {
  padding: 3px 10px;
  font-size: 12px;
  border-radius: 999px;
  background: var(--bg-surface);
  color: var(--text-secondary);
  border: none;
}
.preset-chip:hover,
.preset-chip.active {
  color: var(--accent-primary);
  background: var(--bg-active);
}
.sched-grid {
  display: grid;
  grid-template-columns: repeat(3, 1fr);
  gap: 10px;
}
.sched-grid-2 {
  display: grid;
  grid-template-columns: repeat(2, 1fr);
  gap: 10px;
}
.day-pill {
  padding: 5px 11px;
  font-size: 13px;
  border-radius: 7px;
  background: var(--bg-surface);
  color: var(--text-secondary);
  border: none;
}
.day-pill:hover {
  background: var(--bg-hover);
  color: var(--text-primary);
}
.day-pill.active,
.day-pill.active:hover {
  background: var(--bg-active-strong);
  color: var(--accent-primary);
  font-weight: 600;
}
.time-chip {
  display: inline-flex;
  align-items: center;
  gap: 2px;
  padding: 2px 6px 2px 10px;
  border-radius: 7px;
  background: var(--bg-surface);
}
.time-chip-pending {
  background: var(--bg-input);
  box-shadow: inset 0 0 0 1px var(--focus-ring);
}
.time-chip-input {
  width: 104px;
  height: 30px;
  border: none !important;
  background: transparent !important;
  padding: 0 !important;
  font-size: 13.5px;
  font-weight: 600;
  color: var(--text-primary);
  font-variant-numeric: tabular-nums;
}
.time-chip-del {
  width: 22px;
  height: 22px;
  padding: 0;
  border: none;
  border-radius: 4px;
  background: transparent;
  color: var(--text-secondary);
  font-size: 14px;
  line-height: 1;
  cursor: pointer;
}
.time-chip-del:hover {
  color: var(--accent-rose);
  background: var(--bg-hover);
}
.sched-summary {
  padding: 8px 10px;
  border-radius: 8px;
  background: var(--bg-surface);
  color: var(--text-primary);
  border-left: 3px solid var(--accent-primary);
}
.sched-summary.invalid {
  border-left-color: var(--accent-rose);
  color: var(--accent-rose);
}
.sched-cron-badge {
  font-size: 11px;
  padding: 2px 6px;
  border-radius: 5px;
  background: var(--code-inline-bg);
  color: var(--text-code);
}
@media (max-width: 720px) {
  .sched-grid,
  .sched-grid-2 {
    grid-template-columns: 1fr;
  }
}
</style>
