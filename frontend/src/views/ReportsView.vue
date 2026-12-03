<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import DOMPurify from 'dompurify'
import { marked } from 'marked'
import { api } from '../api/client'
import FloatingToast from '../components/FloatingToast.vue'
import SchedulePicker from '../components/SchedulePicker.vue'
import { describeCronExpr } from '../utils/schedule'
import type { BotInstance, LLMProfile, ReportConfig, ReportSnapshot } from '../types/models'

const emit = defineEmits<{
  (e: 'changed'): void
  (e: 'open-settings'): void
}>()

const SOURCE_OPTIONS = [
  { key: 'tasks', label: '任务台账与进展' },
  { key: 'commits', label: 'Git 提交记录' },
  { key: 'remote_links', label: '外部工单与 MR' },
  { key: 'agent_threads', label: 'Agent 对话线索' },
  { key: 'knowledge', label: '知识库文档更新' },
]

const configs = ref<ReportConfig[]>([])
const snapshots = ref<ReportSnapshot[]>([])
const llmProfiles = ref<LLMProfile[]>([])
const bots = ref<BotInstance[]>([])
const selectedSnapshot = ref<ReportSnapshot | null>(null)
const showCreateConfig = ref(false)
const editingConfigId = ref('')
const generating = ref(false)
const dispatching = ref(false)
const msg = ref('')
const errMsg = ref('')

const todayStr = new Date().toISOString().slice(0, 10)
const genForm = reactive({
  config_id: '',
  period_start: todayStr,
  period_end: todayStr,
  dispatch_bot_role: '',
})

const dispatchTarget = reactive({
  bot_id: '',
  role: 'report',
})

const configForm = reactive({
  name: '',
  period_type: 'daily',
  sources: ['tasks', 'commits', 'remote_links', 'agent_threads'] as string[],
  template: '',
  llm_profile_id: '',
  verify_facts: true,
  cron_expr: '',
  bot_role: 'report',
})

const renderedHTML = computed(() => {
  const md = selectedSnapshot.value?.rendered_md || ''
  if (!md) return ''
  return DOMPurify.sanitize(marked.parse(md, { async: false }) as string)
})

onMounted(loadAll)

async function loadAll() {
  try {
    const [cfgRes, snapRes, llmRes, botRes] = await Promise.all([
      api.listReportConfigs(),
      api.listReportSnapshots('', 30),
      api.listLLMProfiles().catch(() => ({ profiles: [] as LLMProfile[] })),
      api.listBots().catch(() => ({ bots: [] as BotInstance[] })),
    ])
    configs.value = cfgRes.configs || []
    snapshots.value = snapRes.snapshots || []
    llmProfiles.value = llmRes.profiles || []
    bots.value = botRes.bots || []
    if (!genForm.config_id && configs.value.length > 0) {
      genForm.config_id = configs.value[0].id
    }
    if (!selectedSnapshot.value && snapshots.value.length > 0) {
      selectedSnapshot.value = snapshots.value[0]
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '加载报告数据失败'
  }
}

function toggleSource(key: string) {
  const idx = configForm.sources.indexOf(key)
  if (idx >= 0) {
    configForm.sources.splice(idx, 1)
  } else {
    configForm.sources.push(key)
  }
}

function startEditConfig(c: ReportConfig) {
  editingConfigId.value = c.id
  configForm.name = c.name
  configForm.period_type = c.period_type || 'daily'
  configForm.sources = [...(c.sources || [])]
  configForm.template = c.template || ''
  configForm.llm_profile_id = c.llm_profile_id || ''
  configForm.verify_facts = c.verify_facts
  configForm.cron_expr = c.cron_expr || ''
  configForm.bot_role = c.bot_role || ''
  showCreateConfig.value = true
}

function resetConfigForm() {
  editingConfigId.value = ''
  configForm.name = ''
  configForm.period_type = 'daily'
  configForm.sources = ['tasks', 'commits', 'remote_links', 'agent_threads']
  configForm.template = ''
  configForm.llm_profile_id = ''
  configForm.verify_facts = true
  configForm.cron_expr = ''
  configForm.bot_role = 'report'
  showCreateConfig.value = false
}

async function createConfig() {
  if (!configForm.name.trim()) {
    errMsg.value = '请填写报告配置名称。'
    return
  }
  try {
    const body = {
      name: configForm.name.trim(),
      period_type: configForm.period_type,
      sources: [...configForm.sources],
      template: configForm.template.trim(),
      llm_profile_id: configForm.llm_profile_id,
      verify_facts: configForm.verify_facts,
      cron_expr: configForm.cron_expr.trim(),
      bot_role: configForm.bot_role.trim(),
      enabled: true,
    }
    if (editingConfigId.value) {
      const updated = await api.updateReportConfig(editingConfigId.value, body)
      resetConfigForm()
      await loadAll()
      msg.value = `已更新报告模板「${updated.name}」。`
    } else {
      const created = await api.createReportConfig(body)
      resetConfigForm()
      genForm.config_id = created.id
      await loadAll()
      msg.value = `已创建报告模板「${created.name}」。`
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '保存报告配置失败'
  }
}

async function removeConfig(id: string) {
  try {
    await api.deleteReportConfig(id)
    if (genForm.config_id === id) genForm.config_id = ''
    await loadAll()
    msg.value = '已删除报告配置。'
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '删除失败'
  }
}

async function runGenerate() {
  generating.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    const snap = await api.generateReport({
      config_id: genForm.config_id || undefined,
      period_start: genForm.period_start || undefined,
      period_end: genForm.period_end || undefined,
      dispatch_bot_role: genForm.dispatch_bot_role || undefined,
    })
    await loadAll()
    selectedSnapshot.value = snap
    emit('changed')
    msg.value = `报告已生成（证据：任务 ${snap.evidence.tasks_count} · 提交 ${snap.evidence.commits_count} · 对话 ${snap.evidence.agent_threads_count}）。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '生成报告失败'
  } finally {
    generating.value = false
  }
}

async function removeSnapshot(id: string) {
  try {
    await api.deleteReportSnapshot(id)
    if (selectedSnapshot.value?.id === id) selectedSnapshot.value = null
    await loadAll()
    msg.value = '已删除报告快照。'
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '删除报告快照失败'
  }
}

async function dispatchSelected() {
  if (!selectedSnapshot.value) return
  dispatching.value = true
  msg.value = ''
  errMsg.value = ''
  try {
    const res = await api.dispatchReportSnapshot(selectedSnapshot.value.id, {
      bot_id: dispatchTarget.bot_id || undefined,
      role: dispatchTarget.bot_id ? undefined : dispatchTarget.role || 'report',
    })
    emit('changed')
    msg.value =
      res.queued > 0
        ? `已将报告加入 ${res.queued} 个机器人的发送队列。`
        : '未匹配到启用中的目标机器人，请先在「接入与设置 → 聊天机器人」启用机器人。'
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '推送报告失败'
  } finally {
    dispatching.value = false
  }
}

async function copyMarkdown() {
  const md = selectedSnapshot.value?.rendered_md || ''
  if (!md) return
  try {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(md)
    } else {
      const ta = document.createElement('textarea')
      ta.value = md
      ta.style.position = 'fixed'
      ta.style.left = '-9999px'
      document.body.appendChild(ta)
      ta.select()
      document.execCommand('copy')
      document.body.removeChild(ta)
    }
    msg.value = '已复制报告 Markdown 原文。'
  } catch {
    errMsg.value = '复制失败，请手动复制。'
  }
}
</script>

<template>
  <div class="stack" style="gap: 14px">
    <div class="card row" style="justify-content: space-between; flex-wrap: wrap; gap: 10px">
      <div>
        <div class="row" style="gap: 8px">
          <h2 style="margin: 0; font-size: 16px">工作报告</h2>
          <span class="badge">模板 {{ configs.length }}</span>
          <span class="badge">历史报告 {{ snapshots.length }}</span>
        </div>
        <span class="muted">
          自动汇总任务进展、代码提交、工单记录与知识库变更，支持按模板生成日报/周报并推送到聊天机器人。
        </span>
      </div>
      <div class="row" style="gap: 8px">
        <button class="primary" @click="showCreateConfig = true">+ 新建报告模板</button>
        <button @click="emit('open-settings')">配置 AI 模型与机器人</button>
      </div>
    </div>

    <FloatingToast
      :error="errMsg"
      :notice="msg"
      @clear-error="errMsg = ''"
      @clear-notice="msg = ''"
    />

    <!-- Modal: Create / Edit Report Config Form -->
    <div v-if="showCreateConfig" class="lg-modal-backdrop" @click.self="resetConfigForm">
      <div class="lg-modal-card">
        <div class="lg-modal-head">
          <h3>{{ editingConfigId ? '编辑报告模板' : '新建报告模板' }}</h3>
          <button class="ghost" @click="resetConfigForm">关闭</button>
        </div>
        <div class="lg-modal-body">
          <div class="grid-2">
            <label class="field">
              <span>模板名称</span>
              <input v-model="configForm.name" placeholder="例如：每日工作日报 / 技术周报" />
            </label>
            <label class="field">
              <span>统计周期</span>
              <select v-model="configForm.period_type">
                <option value="daily">日报（当天）</option>
                <option value="weekly">周报（近 7 天）</option>
                <option value="custom">自定义日期区间</option>
              </select>
            </label>
          </div>

          <div class="stack" style="gap: 6px">
            <span class="muted" style="font-size: 12px">报告包含的数据来源：</span>
            <div class="row" style="flex-wrap: wrap; gap: 12px">
              <label v-for="s in SOURCE_OPTIONS" :key="s.key" class="row" style="cursor: pointer; font-size: 13px">
                <input
                  type="checkbox"
                  :checked="configForm.sources.includes(s.key)"
                  style="width: auto"
                  @change="toggleSource(s.key)"
                />
                <span>{{ s.label }}</span>
              </label>
            </div>
          </div>

          <details class="lg-disclosure">
            <summary>高级选项（AI 模型、定时推送与自定义模板）</summary>
            <div class="lg-disclosure-body">
              <label class="field">
                <span>指定 AI 模型（留空使用系统默认）</span>
                <select v-model="configForm.llm_profile_id">
                  <option value="">使用默认模型（未配置模型时直接输出整理草稿）</option>
                  <option v-for="p in llmProfiles" :key="p.id" :value="p.id">
                    {{ p.name }} ({{ p.model }})
                  </option>
                </select>
              </label>
              <div class="stack" style="gap: 6px">
                <span class="muted" style="font-size: 12.5px">定时生成计划（可选）</span>
                <SchedulePicker v-model="configForm.cron_expr" />
              </div>
              <label class="field">
                <span>生成后自动推送机器人类型（可选）</span>
                <select v-model="configForm.bot_role">
                  <option value="">仅存档，不自动推送</option>
                  <option value="report">工作报告机器人 (report)</option>
                  <option value="digest">每日小结机器人 (digest)</option>
                </select>
              </label>
              <label class="row" style="cursor: pointer; font-size: 13px">
                <input v-model="configForm.verify_facts" type="checkbox" style="width: auto" />
                <span>开启事实核验（检查工单号与提交记录是否真实存在）</span>
              </label>
              <label class="field">
                <span>自定义 Markdown 格式模板（留空使用标准模板）</span>
                <textarea v-model="configForm.template" rows="3" placeholder="留空采用默认报告格式"></textarea>
              </label>
            </div>
          </details>
        </div>
        <div class="lg-modal-foot">
          <button class="ghost" @click="resetConfigForm">取消</button>
          <button class="primary" @click="createConfig">
            {{ editingConfigId ? '保存修改' : '保存模板' }}
          </button>
        </div>
      </div>
    </div>

    <div class="reports-layout">
      <!-- Left: Quick Generator + Templates + History -->
      <aside class="stack" style="gap: 12px">
        <div class="card stack" style="gap: 8px">
          <strong>立即生成报告</strong>
          <label class="field">
            <span>选用报告模板</span>
            <select v-model="genForm.config_id">
              <option value="">临时标准报告（全量证据）</option>
              <option v-for="c in configs" :key="c.id" :value="c.id">
                {{ c.name }} ({{ c.period_type }})
              </option>
            </select>
          </label>
          <div class="row" style="gap: 6px">
            <label class="field" style="flex: 1">
              <span>开始日期</span>
              <input v-model="genForm.period_start" type="date" />
            </label>
            <label class="field" style="flex: 1">
              <span>结束日期</span>
              <input v-model="genForm.period_end" type="date" />
            </label>
          </div>
          <button class="primary" :disabled="generating" @click="runGenerate">
            {{ generating ? '正在采集证据并生成…' : '生成报告快照' }}
          </button>
        </div>

        <div v-if="configs.length > 0" class="card stack" style="gap: 8px">
          <strong>已保存模板 ({{ configs.length }})</strong>
          <div v-for="c in configs" :key="c.id" class="list-item stack" style="gap: 4px">
            <div class="row" style="justify-content: space-between">
              <strong>{{ c.name }}</strong>
              <div class="row" style="gap: 4px">
                <button style="padding: 2px 6px; font-size: 11px" @click="startEditConfig(c)">编辑</button>
                <button class="danger" style="padding: 2px 6px; font-size: 11px" @click="removeConfig(c.id)">删除</button>
              </div>
            </div>
            <span class="muted" style="font-size: 11px" :title="c.cron_expr ? `Cron: ${c.cron_expr}` : '仅手动生成'">
              源：{{ c.sources.join(', ') }} {{ c.cron_expr ? `· 定时：${describeCronExpr(c.cron_expr)}` : '' }}
            </span>
          </div>
        </div>

        <div class="card stack" style="gap: 8px">
          <strong>历史快照 ({{ snapshots.length }})</strong>
          <div v-if="snapshots.length === 0" class="muted" style="font-size: 12px">暂无报告快照，点击上方生成。</div>
          <div
            v-for="sn in snapshots"
            :key="sn.id"
            class="list-item stack"
            :class="{ selected: selectedSnapshot?.id === sn.id }"
            style="gap: 3px; cursor: pointer"
            @click="selectedSnapshot = sn"
          >
            <div class="row" style="justify-content: space-between; gap: 6px">
              <strong style="font-size: 13px">{{ sn.title }}</strong>
              <span
                class="badge"
                :style="{ color: sn.fact_check?.passed ? 'var(--accent-emerald)' : 'var(--accent-amber)' }"
              >
                {{ sn.fact_check?.enabled ? (sn.fact_check.passed ? '核验通过' : '需核查') : '未核验' }}
              </span>
            </div>
            <span class="muted" style="font-size: 11px">
              {{ sn.period_start }} ~ {{ sn.period_end }} · {{ sn.llm_model || '模板直出' }}
            </span>
          </div>
        </div>
      </aside>

      <!-- Right: Snapshot Viewer -->
      <section class="card stack" style="gap: 12px; min-height: 520px">
        <template v-if="selectedSnapshot">
          <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
            <div>
              <h3 style="margin: 0">{{ selectedSnapshot.title }}</h3>
              <span class="muted" style="font-size: 12px">
                周期：{{ selectedSnapshot.period_start }} ~ {{ selectedSnapshot.period_end }} ·
                任务 {{ selectedSnapshot.evidence.tasks_count }} ·
                进展 {{ selectedSnapshot.evidence.progress_count }} ·
                提交 {{ selectedSnapshot.evidence.commits_count }} ·
                工单/MR {{ selectedSnapshot.evidence.remote_links_count }} ·
                对话 {{ selectedSnapshot.evidence.agent_threads_count }}
              </span>
            </div>
            <div class="row" style="gap: 6px; flex-wrap: wrap">
              <button @click="copyMarkdown">复制 Markdown</button>
              <select v-model="dispatchTarget.bot_id" style="width: auto">
                <option value="">按职责 role=report 群发</option>
                <option v-for="b in bots" :key="b.id" :value="b.id">
                  指定机器人：{{ b.name }}
                </option>
              </select>
              <button class="primary" :disabled="dispatching" @click="dispatchSelected">
                {{ dispatching ? '推送中…' : '推送至机器人' }}
              </button>
              <button class="danger" @click="removeSnapshot(selectedSnapshot.id)">删除</button>
            </div>
          </div>

          <div
            v-if="selectedSnapshot.fact_check?.enabled"
            class="fact-box"
            :class="{ warn: !selectedSnapshot.fact_check.passed }"
          >
            <strong>
              事实核验：{{ selectedSnapshot.fact_check.passed ? '通过' : '发现待核实引用' }}
              （已核对 {{ selectedSnapshot.fact_check.verified_items }} 项实体引用）
            </strong>
            <ul v-if="selectedSnapshot.fact_check.warnings?.length" style="margin: 6px 0 0 18px; padding: 0">
              <li v-for="(w, idx) in selectedSnapshot.fact_check.warnings" :key="idx">{{ w }}</li>
            </ul>
          </div>

          <div class="markdown-body" v-html="renderedHTML"></div>
        </template>
        <div v-else class="muted" style="padding: 40px; text-align: center">
          请从左侧选择历史报告快照，或点击「生成报告快照」。
        </div>
      </section>
    </div>
  </div>
</template>

<style scoped>
.reports-layout {
  display: grid;
  grid-template-columns: 330px 1fr;
  gap: 14px;
  align-items: start;
}
.grid-3 {
  display: grid;
  grid-template-columns: repeat(3, 1fr);
  gap: 10px;
}
.list-item {
  padding: 12px 12px;
  border-radius: 8px;
  border: none;
  border-bottom: 1px solid var(--hairline);
  background: transparent;
  transition: background 0.14s ease;
}
.list-item:hover {
  background: var(--bg-subtle);
}
.list-item.selected {
  background: var(--bg-active);
}
.fact-box {
  padding: 12px 14px;
  border-radius: 8px;
  font-size: 13px;
  border: none;
  background: var(--ok-bg);
  color: var(--ok-text);
}
.fact-box.warn {
  background: var(--warn-bg);
  color: var(--warn-text);
}
.markdown-body {
  padding: 18px 22px;
  border-radius: 10px;
  border: none;
  background: var(--bg-surface);
  line-height: 1.75;
  overflow-x: auto;
}
@media (max-width: 960px) {
  .reports-layout,
  .grid-3 {
    grid-template-columns: 1fr;
  }
}
</style>
