<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import DOMPurify from 'dompurify'
import { marked } from 'marked'
import { api } from '../api/client'
import { useAutoDismiss } from '../utils/autoDismiss'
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
useAutoDismiss(msg, 3000)
useAutoDismiss(errMsg, 3000)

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
        ? `已将报告加入 ${res.queued} 个机器人的 Outbox 发送队列。`
        : '未匹配到启用中的目标机器人，请先在「配置与组件 → 多机器人通道」启用机器人。'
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
          <h2 style="margin: 0; font-size: 16px">可配置报告引擎</h2>
          <span class="badge">配置 {{ configs.length }}</span>
          <span class="badge">快照 {{ snapshots.length }}</span>
        </div>
        <span class="muted">
          自由组合任务进展、Git 提交、外部工单/MR、Agent 证据与知识库，支持自定义模板、LLM 路由合成与事实核验。
        </span>
      </div>
      <div class="row" style="gap: 8px">
        <button @click="showCreateConfig = !showCreateConfig">
          {{ showCreateConfig ? '收起模板表单' : '+ 新建报告模板' }}
        </button>
        <button @click="emit('open-settings')">配置 LLM 与机器人</button>
      </div>
    </div>

    <div v-if="msg" class="ok-banner">{{ msg }}</div>
    <div v-if="errMsg" class="error-banner">{{ errMsg }}</div>

    <!-- Create / Edit Report Config Form -->
    <div v-if="showCreateConfig" class="card stack" style="gap: 10px">
      <strong>{{ editingConfigId ? '编辑报告配置模板' : '新建报告配置模板' }}</strong>
      <div class="grid-3">
        <label class="field">
          <span>报告名称</span>
          <input v-model="configForm.name" placeholder="例如：每日工程日报 / 周度技术周报" />
        </label>
        <label class="field">
          <span>默认周期</span>
          <select v-model="configForm.period_type">
            <option value="daily">daily（日报：当天）</option>
            <option value="weekly">weekly（周报：近 7 天）</option>
            <option value="custom">custom（自定义区间）</option>
          </select>
        </label>
        <label class="field">
          <span>绑定 LLM Profile（留空走 report 场景路由）</span>
          <select v-model="configForm.llm_profile_id">
            <option value="">默认使用场景路由（无模型时退化为模板直出）</option>
            <option v-for="p in llmProfiles" :key="p.id" :value="p.id">
              {{ p.name }} ({{ p.driver }} · {{ p.model }})
            </option>
          </select>
        </label>
      </div>

      <div class="stack" style="gap: 4px">
        <span class="muted" style="font-size: 12px">选择采集数据源</span>
        <div class="row" style="flex-wrap: wrap; gap: 10px">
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

      <div class="grid-3">
        <label class="field">
          <span>定时 Cron（可选，5 段：分 时 日 月 周）</span>
          <input v-model="configForm.cron_expr" placeholder="例如：0 20 * * 1-5" />
        </label>
        <label class="field">
          <span>生成后自动推送机器人职责（可选）</span>
          <input v-model="configForm.bot_role" placeholder="report / digest（留空不自动推送）" />
        </label>
        <label class="row" style="cursor: pointer; align-self: end; padding-bottom: 6px">
          <input v-model="configForm.verify_facts" type="checkbox" style="width: auto" />
          <span>开启事实核验（校验工单号与提交哈希）</span>
        </label>
      </div>

      <label class="field">
        <span>自定义 Markdown 模板（留空使用标准模板，支持 &#123;&#123;title&#125;&#125; &#123;&#123;period&#125;&#125; &#123;&#123;tasks&#125;&#125; &#123;&#123;commits&#125;&#125; &#123;&#123;remote_links&#125;&#125; &#123;&#123;agent_threads&#125;&#125; &#123;&#123;knowledge&#125;&#125;）</span>
        <textarea v-model="configForm.template" rows="4" placeholder="留空采用默认五段式工程报告模板"></textarea>
      </label>

      <div class="row">
        <button class="primary" @click="createConfig">{{ editingConfigId ? '更新报告模板' : '保存报告模板' }}</button>
        <button @click="resetConfigForm">取消</button>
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
            <span class="muted" style="font-size: 11px">
              源：{{ c.sources.join(', ') }} {{ c.cron_expr ? `· Cron: ${c.cron_expr}` : '' }}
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
  padding: 8px 10px;
  border-radius: 8px;
  border: 1px solid var(--border-subtle);
  background: rgba(15, 23, 42, 0.5);
}
.list-item.selected {
  border-color: var(--accent-cyan);
  background: rgba(56, 189, 248, 0.12);
}
.fact-box {
  padding: 10px 12px;
  border-radius: 8px;
  font-size: 12px;
  border: 1px solid rgba(52, 211, 153, 0.45);
  background: rgba(16, 185, 129, 0.08);
  color: var(--accent-emerald);
}
.fact-box.warn {
  border-color: rgba(245, 158, 11, 0.55);
  background: rgba(245, 158, 11, 0.1);
  color: var(--accent-amber);
}
.markdown-body {
  padding: 12px 16px;
  border-radius: 8px;
  border: 1px solid var(--border-subtle);
  background: rgba(7, 11, 20, 0.45);
  line-height: 1.65;
  overflow-x: auto;
}
@media (max-width: 960px) {
  .reports-layout,
  .grid-3 {
    grid-template-columns: 1fr;
  }
}
</style>
