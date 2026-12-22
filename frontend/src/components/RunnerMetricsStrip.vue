<script setup lang="ts">
/**
 * RunnerMetricsStrip — 自动执行引擎核心指标摘要条（纯展示 + 时间窗切换）
 *
 * 契约边界：
 * - Props：`metrics` 后端聚合的执行成功率、耗时与失败热点；`windowDays` 当前统计窗口（7/30/0=全部）；`loading` 切换中禁用态。
 * - Emits：`change-window` 向父级通知用户选择的统计窗口天数，由父级重新拉取汇总数据。
 */
import type { RunnerMetricsSummary } from '../types/models'

const props = defineProps<{
  metrics: RunnerMetricsSummary | null
  windowDays: number
  loading?: boolean
}>()

const emit = defineEmits<{
  (e: 'change-window', days: number): void
}>()

const WINDOW_OPTIONS = [
  { label: '近 7 天', value: 7 },
  { label: '近 30 天', value: 30 },
  { label: '全部', value: 0 },
]

function fmtDur(sec?: number): string {
  if (!sec || sec <= 0) return '-'
  if (sec < 60) return `${sec}s`
  const m = Math.floor(sec / 60)
  const s = sec % 60
  if (m < 60) return s > 0 ? `${m}m ${s}s` : `${m}m`
  const h = Math.floor(m / 60)
  const rm = m % 60
  return rm > 0 ? `${h}h ${rm}m` : `${h}h`
}

// 无终态样本时返回空样式，避免全部任务仍在排队/运行阶段时被误渲染为红色低成功率告警
function rateToneClass(rate: number, completed: number): string {
  if (completed === 0) return ''
  if (rate >= 80) return 'kpi-ok'
  if (rate >= 55) return 'kpi-warn'
  return 'kpi-err'
}
</script>

<template>
  <div v-if="metrics && metrics.total_runs > 0" class="card metrics-strip">
    <div class="metrics-strip-main">
      <div class="metrics-kpis">
        <div class="metric-item">
          <span class="metric-label">执行总数</span>
          <strong class="metric-val">{{ metrics.total_runs }}</strong>
          <span class="metric-sub">
            通过 {{ metrics.succeeded }} · 失败 {{ metrics.failed }}
            <template v-if="metrics.canceled > 0"> · 取消 {{ metrics.canceled }}</template>
          </span>
        </div>
        <div class="metric-divider" />
        <div class="metric-item">
          <span class="metric-label">完成成功率</span>
          <strong
            class="metric-val"
            :class="rateToneClass(metrics.success_rate, metrics.completed_runs)"
          >
            {{ metrics.completed_runs > 0 ? `${metrics.success_rate.toFixed(1)}%` : '-' }}
          </strong>
          <span class="metric-sub">计入 {{ metrics.completed_runs }} 次终态</span>
        </div>
        <div class="metric-divider" />
        <div class="metric-item">
          <span class="metric-label">平均耗时</span>
          <strong class="metric-val">{{ fmtDur(metrics.avg_duration_sec) }}</strong>
          <span class="metric-sub" v-if="metrics.retried_runs > 0">含重试 {{ metrics.retried_runs }} 次</span>
          <span class="metric-sub" v-else>无自动重试</span>
        </div>
      </div>

      <div class="metrics-window-tabs">
        <button
          v-for="opt in WINDOW_OPTIONS"
          :key="opt.value"
          type="button"
          class="win-btn"
          :class="{ active: props.windowDays === opt.value }"
          :disabled="loading"
          @click="emit('change-window', opt.value)"
        >
          {{ opt.label }}
        </button>
      </div>
    </div>

    <div
      v-if="metrics.failure_breakdown.length > 0 || metrics.hotspot_stages.some((s) => s.failed > 0)"
      class="metrics-strip-foot"
    >
      <div v-if="metrics.failure_breakdown.length > 0" class="metrics-chip-group">
        <span class="metrics-chip-title">失败分布</span>
        <span
          v-for="fb in metrics.failure_breakdown.slice(0, 4)"
          :key="fb.category"
          class="metrics-chip metrics-chip-err"
        >
          {{ fb.label }} ×{{ fb.count }}
        </span>
      </div>
      <div
        v-if="metrics.hotspot_stages.some((s) => s.failed > 0)"
        class="metrics-chip-group"
      >
        <span class="metrics-chip-title">高频失败步骤</span>
        <span
          v-for="st in metrics.hotspot_stages.filter((x) => x.failed > 0).slice(0, 3)"
          :key="st.stage"
          class="metrics-chip"
          :title="`总执行 ${st.total} · 通过 ${st.passed} · 失败 ${st.failed}`"
        >
          {{ st.stage }}（败 {{ st.failed }}<template v-if="st.avg_duration_sec > 0"> · 均 {{ fmtDur(st.avg_duration_sec) }}</template>）
        </span>
      </div>
    </div>
  </div>
</template>

<style scoped>
.metrics-strip {
  flex-shrink: 0;
  padding: 10px 16px;
  display: flex;
  flex-direction: column;
  gap: 8px;
  border: 1px solid var(--hairline);
}

.metrics-strip-main {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 14px;
  flex-wrap: wrap;
}

.metrics-kpis {
  display: flex;
  align-items: center;
  gap: 16px;
  flex-wrap: wrap;
}

.metric-item {
  display: flex;
  align-items: baseline;
  gap: 8px;
}

.metric-label {
  font-size: 12px;
  color: var(--text-muted);
}

.metric-val {
  font-size: 17px;
  font-weight: 700;
  font-variant-numeric: tabular-nums;
}

.metric-sub {
  font-size: 11.5px;
  color: var(--text-muted);
}

.metric-divider {
  width: 1px;
  height: 18px;
  background: var(--hairline);
}

.kpi-ok {
  color: var(--accent-green, #2ea043);
}

.kpi-warn {
  color: var(--accent-amber, #d29922);
}

.kpi-err {
  color: var(--accent-red, #cf222e);
}

.metrics-window-tabs {
  display: inline-flex;
  gap: 4px;
  padding: 2px;
  border-radius: 8px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
}

.win-btn {
  border: none;
  background: transparent;
  color: var(--text-muted);
  font-size: 11.5px;
  padding: 3px 9px;
  border-radius: 6px;
  cursor: pointer;
}

.win-btn.active {
  background: var(--accent, #2563eb);
  color: #fff;
  font-weight: 600;
}

.metrics-strip-foot {
  display: flex;
  align-items: center;
  gap: 16px;
  flex-wrap: wrap;
  padding-top: 8px;
  border-top: 1px dashed var(--hairline);
}

.metrics-chip-group {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
}

.metrics-chip-title {
  font-size: 11.5px;
  color: var(--text-muted);
}

.metrics-chip {
  font-size: 11.5px;
  padding: 2px 8px;
  border-radius: 999px;
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
}

.metrics-chip-err {
  background: color-mix(in srgb, var(--accent-red, #cf222e) 10%, transparent);
  border-color: color-mix(in srgb, var(--accent-red, #cf222e) 28%, transparent);
  color: var(--accent-red, #cf222e);
}
</style>
