<script setup lang="ts">
/**
 * 存储占用观测与三层数据清理策略面板（StorageRetentionPanel）。
 *
 * 职责与边界：
 * - 通过 `GET /api/v1/system/storage-stats` 展示 SQLite 主库/WAL、核心与过程表行数及受管磁盘目录占用；
 * - 通过 `PATCH /api/v1/config/system` 独立持久化 `retention` 配置（0 表示永久保留，安全优先分组展示）；
 * - 提供只读 Dry-Run 预览（`POST /api/v1/system/cleanup/preview`）与二次确认「立即清理」（`POST /api/v1/system/cleanup/run`）；
 * - 红线资产（任务台账、进展、已关联附件/代码/对话与知识库）由后端硬编码保护，永不自动删除。
 */
import { onMounted, reactive, ref, watch } from 'vue'
import { api } from '../api/client'
import { askConfirm } from '../utils/confirm'
import SchedulePicker from './SchedulePicker.vue'
import type {
  AppConfig,
  RetentionCleanupReport,
  RetentionConfig,
  StorageStats,
} from '../types/models'

const props = defineProps<{
  config: AppConfig
}>()

const emit = defineEmits<{
  (e: 'updated', cfg: AppConfig): void
}>()

function defaultRetention(): RetentionConfig {
  return {
    enabled: true,
    cron_expr: '30 3 * * *',
    outbox_messages_days: 30,
    bot_pending_actions_days: 7,
    branch_action_jobs_days: 14,
    auto_run_events_days: 30,
    succeeded_worktree_days: 7,
    run_artifacts_days: 30,
    failed_worktree_days: 0,
    auto_runs_days: 0,
    external_runs_days: 0,
    report_snapshots_days: 0,
    unlinked_agent_threads_days: 0,
    toolchain_cache_max_gb: 0,
    temp_runtime_cache_days: 0,
  }
}

const draft = reactive<RetentionConfig>(defaultRetention())
const stats = ref<StorageStats | null>(null)
const previewReport = ref<RetentionCleanupReport | null>(null)
const loadingStats = ref(false)
const saving = ref(false)
const previewing = ref(false)
const running = ref(false)
const notice = ref('')
const error = ref('')

function syncDraftFromConfig(cfg: AppConfig) {
  const base = { ...defaultRetention(), ...(cfg.retention || {}) }
  Object.assign(draft, base)
}

watch(
  () => props.config,
  (next) => syncDraftFromConfig(next),
  { immediate: true, deep: true },
)

async function loadStats() {
  loadingStats.value = true
  error.value = ''
  try {
    stats.value = await api.getStorageStats()
  } catch (err) {
    error.value = err instanceof Error ? err.message : '加载存储统计失败'
  } finally {
    loadingStats.value = false
  }
}

async function saveRetention() {
  saving.value = true
  notice.value = ''
  error.value = ''
  try {
    const updated = await api.updateSystemConfig({
      retention: { ...draft },
    })
    emit('updated', updated)
    notice.value = '数据保留与自动清理策略已保存。'
  } catch (err) {
    error.value = err instanceof Error ? err.message : '保存保留策略失败'
  } finally {
    saving.value = false
  }
}

async function runPreview() {
  previewing.value = true
  notice.value = ''
  error.value = ''
  try {
    previewReport.value = await api.previewRetentionCleanup()
    notice.value = `预览完成：预计可清理 ${previewReport.value.total_removed} 项，释放约 ${formatBytes(previewReport.value.total_freed_bytes)}。`
  } catch (err) {
    error.value = err instanceof Error ? err.message : '清理预览失败'
  } finally {
    previewing.value = false
  }
}

async function runCleanupNow() {
  const ok = await askConfirm({
    title: '确认立即执行数据清理',
    message:
      '将按当前已保存的保留天数清理超期过程数据与终态临时现场（已通过 Worktree 清理前会自动归档截图产物，任务台账/进展/已关联证据与知识库不受影响）。确认继续？',
    confirmText: '立即清理',
    danger: true,
  })
  if (!ok) return
  running.value = true
  notice.value = ''
  error.value = ''
  try {
    const rep = await api.runRetentionCleanup()
    previewReport.value = rep
    notice.value = `清理完成：共移除 ${rep.total_removed} 项，释放 ${formatBytes(rep.total_freed_bytes)}（耗时 ${rep.duration_ms}ms）。`
    await loadStats()
  } catch (err) {
    error.value = err instanceof Error ? err.message : '执行清理失败'
  } finally {
    running.value = false
  }
}

function formatBytes(bytes?: number): string {
  const n = Math.max(0, Number(bytes || 0))
  if (n < 1024) return `${n} B`
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`
  if (n < 1024 * 1024 * 1024) return `${(n / (1024 * 1024)).toFixed(2)} MB`
  return `${(n / (1024 * 1024 * 1024)).toFixed(2)} GB`
}

function formatTime(raw?: string): string {
  if (!raw) return '-'
  const d = new Date(raw)
  return Number.isNaN(d.getTime()) ? raw : d.toLocaleString('zh-CN', { hour12: false })
}

function categoryLabel(cat: string): string {
  if (cat === 'memory') return '内存'
  if (cat === 'database') return '数据库'
  if (cat === 'disk') return '磁盘'
  return cat
}

onMounted(() => {
  void loadStats()
})
</script>

<template>
  <div class="stack" style="gap: 16px">
    <div v-if="notice" class="banner banner-ok">{{ notice }}</div>
    <div v-if="error" class="banner banner-err">{{ error }}</div>

    <!-- 1. Storage Usage Overview -->
    <div class="sys-group">
      <div class="sys-group-head">
        <div class="row" style="gap: 8px; flex-wrap: wrap">
          <strong>存储占用概览</strong>
          <span v-if="stats" class="muted" style="font-size: 12px">
            受管总占用 {{ formatBytes(stats.total_disk_bytes) }} · SQLite {{ formatBytes(stats.db_bytes) }} + WAL {{ formatBytes(stats.wal_bytes) }}
          </span>
        </div>
        <button class="ghost" style="font-size: 12.5px" :disabled="loadingStats" @click="loadStats">
          {{ loadingStats ? '刷新中…' : '刷新统计' }}
        </button>
      </div>
      <div class="stack" style="padding: 14px 16px; gap: 12px">

      <div v-if="stats" class="storage-grid">
        <div v-for="d in stats.directories" :key="d.key" class="stat-tile">
          <div class="stat-title">{{ d.label }}</div>
          <div class="stat-val">{{ formatBytes(d.bytes) }}</div>
          <div class="muted" style="font-size: 11.5px">
            {{ d.exists ? `${d.entry_count} 个子项 · ${d.file_count} 文件` : '目录尚未创建' }}
          </div>
        </div>
      </div>

      <details v-if="stats?.tables?.length" style="font-size: 12.5px">
        <summary class="muted" style="cursor: pointer">查看 SQLite 各表记录行数（{{ stats.tables.length }} 张表）</summary>
        <div class="table-grid" style="margin-top: 8px">
          <div v-for="tb in stats.tables" :key="tb.table" class="table-row">
            <span>{{ tb.label }} <code style="font-size: 11px">{{ tb.table }}</code></span>
            <strong>{{ tb.rows }}</strong>
          </div>
        </div>
      </details>

      <div v-if="stats?.last_cleanup" class="muted" style="font-size: 12px">
        最近一次自动/手动清理：{{ formatTime(stats.last_cleanup.finished_at) }}
        （触发方式：{{ stats.last_cleanup.trigger }} · 清理 {{ stats.last_cleanup.total_removed }} 项 · 释放 {{ formatBytes(stats.last_cleanup.total_freed_bytes) }}）
      </div>
      </div>
    </div>

    <!-- 2. Retention Policy Form -->
    <div class="sys-group">
      <div class="sys-group-head">
        <div class="row" style="gap: 4px">
          <strong>定时清理计划与保留策略（0 = 永久保留）</strong>
          <span
            class="help-tip"
            title="进程内缓存每小时自动淘汰；红线资产（任务台账、进展、已关联证据与知识库）永不自动删除。"
          >?</span>
        </div>
        <label class="sys-toggle" aria-label="启用定时自动清理">
          <input v-model="draft.enabled" type="checkbox" />
          <span class="sys-toggle-track"></span>
        </label>
      </div>
      <div class="stack" style="padding: 14px 16px; gap: 14px">

      <div v-if="draft.enabled" class="stack" style="gap: 6px">
        <span style="font-size: 12.5px; font-weight: 500">自动清理执行计划（默认每日凌晨 03:30）</span>
        <SchedulePicker v-model="draft.cron_expr" :allow-manual="false" />
      </div>

      <div class="stack" style="gap: 8px">
        <strong style="font-size: 13px">一、过程数据与终态临时现场（单位：天，默认开启）</strong>
        <div class="days-grid">
          <label class="field">
            <span title="机器人已发送/死信发件箱（天）">机器人发件箱</span>
            <input v-model.number="draft.outbox_messages_days" type="number" min="0" max="3650" />
          </label>
          <label class="field">
            <span title="机器人已过期/已处理确认记录（天）">机器人确认记录</span>
            <input v-model.number="draft.bot_pending_actions_days" type="number" min="0" max="3650" />
          </label>
          <label class="field">
            <span title="Git 分支历史操作与过期预览（天）">Git 分支操作记录</span>
            <input v-model.number="draft.branch_action_jobs_days" type="number" min="0" max="3650" />
          </label>
          <label class="field">
            <span title="已终态自动执行实时事件流（天）">自动执行事件流</span>
            <input v-model.number="draft.auto_run_events_days" type="number" min="0" max="3650" />
          </label>
          <label class="field">
            <span class="field-label-inline" title="已通过/已取消 Worktree 现场，删除前自动归档截图">
              已通过/取消 Worktree
              <span class="help-tip" title="清理前会自动归档截图产物">?</span>
            </span>
            <input v-model.number="draft.succeeded_worktree_days" type="number" min="0" max="3650" />
          </label>
          <label class="field">
            <span title="已终态运行产物目录与孤儿工作区（天）">运行产物与孤儿工作区</span>
            <input v-model.number="draft.run_artifacts_days" type="number" min="0" max="3650" />
          </label>
        </div>
      </div>

      <div class="stack" style="gap: 8px">
        <strong style="font-size: 13px">二、中长期历史资产（单位：天，0 = 永久保留）</strong>
        <div class="days-grid">
          <label class="field">
            <span title="失败/待复核 Worktree 现场（天，0=永不删）">失败/待复核 Worktree</span>
            <input v-model.number="draft.failed_worktree_days" type="number" min="0" max="3650" />
          </label>
          <label class="field">
            <span title="终态自动执行主记录与阶段日志（天，0=永不删）">自动执行记录与日志</span>
            <input v-model.number="draft.auto_runs_days" type="number" min="0" max="3650" />
          </label>
          <label class="field">
            <span title="终态外部编排同步记录（天，0=永不删）">外部编排同步记录</span>
            <input v-model.number="draft.external_runs_days" type="number" min="0" max="3650" />
          </label>
          <label class="field">
            <span class="field-label-inline" title="工作报告历史快照，每个模板至少保留最新 1 条">
              工作报告历史快照
              <span class="help-tip" title="每个模板至少保留最新 1 条快照">?</span>
            </span>
            <input v-model.number="draft.report_snapshots_days" type="number" min="0" max="3650" />
          </label>
          <label class="field">
            <span title="未关联任何任务的旧 AI 对话（天，0=永不删）">未关联任务的 AI 对话</span>
            <input v-model.number="draft.unlinked_agent_threads_days" type="number" min="0" max="3650" />
          </label>
        </div>
      </div>

      <div class="stack" style="gap: 8px">
        <strong style="font-size: 13px">三、宿主机工具链与临时运行缓存（可选，0 = 不清理，有活跃任务时自动跳过）</strong>
        <div class="days-grid">
          <label class="field">
            <span class="field-label-inline" title="当 Go / pip / Homebrew 等标准编译缓存总占用超过该 GB 上限且无运行中任务时自动清空">
              编译缓存上限 (GB)
              <span class="help-tip" title="超限时自动清空 Go / pip / Homebrew 标准缓存，0 = 不清理">?</span>
            </span>
            <input v-model.number="draft.toolchain_cache_max_gb" type="number" min="0" max="500" />
          </label>
          <label class="field">
            <span class="field-label-inline" title="清理系统临时目录中超期的编译临时目录、Playwright/Chrome 配置目录与签名克隆">
              浏览器与临时目录 (天)
              <span class="help-tip" title="仅清理超期且无运行中任务占用的通用临时目录，0 = 不清理">?</span>
            </span>
            <input v-model.number="draft.temp_runtime_cache_days" type="number" min="0" max="3650" />
          </label>
        </div>
      </div>

      <div class="row" style="justify-content: flex-end; gap: 8px; flex-wrap: wrap">
        <button class="ghost" :disabled="previewing || running" @click="runPreview">
          {{ previewing ? '评估中…' : '预览可清理空间（Dry-Run）' }}
        </button>
        <button class="danger" :disabled="running || previewing" @click="runCleanupNow">
          {{ running ? '清理中…' : '立即执行清理' }}
        </button>
        <button class="primary" :disabled="saving" @click="saveRetention">
          {{ saving ? '保存中…' : '保存保留策略' }}
        </button>
      </div>
      </div>
    </div>

    <!-- 3. Dry-Run Preview / Last Execution Result -->
    <div v-if="previewReport" class="sys-group">
      <div class="sys-group-head">
        <strong>
          {{ previewReport.dry_run ? '清理预览结果（未修改任何数据）' : '本次清理执行报告' }}
        </strong>
        <span class="muted" style="font-size: 12px">
          合计 {{ previewReport.total_removed }} 项 · 释放 {{ formatBytes(previewReport.total_freed_bytes) }} · {{ previewReport.duration_ms }}ms
        </span>
      </div>

      <div class="report-list" style="padding: 12px 16px">
        <div v-for="it in previewReport.items" :key="it.key" class="report-row">
          <div class="row" style="gap: 8px; align-items: center">
            <span class="badge">{{ categoryLabel(it.category) }}</span>
            <span>{{ it.label }}</span>
          </div>
          <div class="row" style="gap: 10px; align-items: center; font-size: 12.5px">
            <span v-if="!it.enabled" class="muted">{{ it.note || '永久保留' }}</span>
            <template v-else-if="it.count === 0 && it.note">
              <span class="muted">{{ it.note }}</span>
            </template>
            <template v-else>
              <strong>{{ it.count }} 项</strong>
              <span v-if="it.freed_bytes" class="muted">{{ formatBytes(it.freed_bytes) }}</span>
            </template>
          </div>
        </div>
      </div>

      <div v-if="previewReport.warnings?.length" class="banner banner-err">
        <div v-for="(w, i) in previewReport.warnings" :key="i">• {{ w }}</div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.sub-card {
  padding: 16px 18px;
  border-radius: 10px;
  border: none;
  background: var(--bg-surface);
}
.storage-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(170px, 1fr));
  gap: 10px;
}
.stat-tile {
  padding: 12px 14px;
  border-radius: 8px;
  border: none;
  background: var(--bg-elevated);
  display: flex;
  flex-direction: column;
  gap: 4px;
}
.stat-title {
  font-size: 13px;
  color: var(--text-secondary);
}
.stat-val {
  font-size: 17px;
  font-weight: 600;
  font-variant-numeric: tabular-nums;
}
.table-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(240px, 1fr));
  gap: 8px 14px;
}
.table-row {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 6px 10px;
  border-radius: 6px;
  background: var(--bg-elevated);
  border: none;
}
.days-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
  gap: 12px 16px;
  align-items: stretch;
}
.field {
  display: flex;
  flex-direction: column;
  justify-content: space-between;
  gap: 6px;
  font-size: 13.5px;
  min-width: 0;
}
.field > span {
  line-height: 1.4;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.field-label-inline {
  display: inline-flex;
  align-items: center;
}
.field-label-inline .help-tip {
  flex-shrink: 0;
}
.report-list {
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.report-row {
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 10px;
  padding: 8px 12px;
  border-radius: 7px;
  background: var(--bg-elevated);
  border: none;
  font-size: 13.5px;
}
.banner {
  padding: 9px 12px;
  border-radius: 8px;
  font-size: 12.5px;
}
.banner-ok {
  border: 1px solid rgba(63, 185, 80, 0.5);
  background: rgba(63, 185, 80, 0.08);
  color: #7ee787;
}
.banner-err {
  border: 1px solid rgba(248, 81, 73, 0.5);
  background: rgba(248, 81, 73, 0.08);
  color: #ffa198;
}
</style>
