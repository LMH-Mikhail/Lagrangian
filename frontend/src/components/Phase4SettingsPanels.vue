<script setup lang="ts">
import { onMounted, reactive, ref } from 'vue'
import { api } from '../api/client'
import { useAutoDismiss } from '../utils/autoDismiss'
import type { BotInstance, BotRoute, LLMProfile, LLMRoute, OutboxMessage } from '../types/models'

const props = defineProps<{
  section: 'llm_provider' | 'bot_channel'
}>()

const emit = defineEmits<{
  (e: 'changed'): void
}>()

const SCENARIO_LABELS: Record<string, string> = {
  report: '工作报告合成 (report)',
  bot: '机器人交互问答 (bot)',
  digest: '晚间任务小结 (digest)',
  knowledge_qa: '知识库检索问答 (knowledge_qa)',
}

const ROLE_OPTIONS = [
  { key: 'inspection', label: '巡检 (inspection)' },
  { key: 'task_entry', label: '任务录入 (task_entry)' },
  { key: 'digest', label: '晚间汇报 (digest)' },
  { key: 'report', label: '工作报告 (report)' },
  { key: 'all', label: '全能 (all)' },
]

const llmProfiles = ref<LLMProfile[]>([])
const llmRoutes = ref<LLMRoute[]>([])
const bots = ref<BotInstance[]>([])
const botRoutes = ref<BotRoute[]>([])
const outbox = ref<OutboxMessage[]>([])
const busy = ref(false)
const msg = ref('')
const errMsg = ref('')
useAutoDismiss(msg, 3000)
useAutoDismiss(errMsg, 3000)

const editingLLMId = ref('')
const llmForm = reactive({
  name: '',
  driver: 'openai_compat' as 'openai_compat' | 'ollama' | 'cli_command',
  base_url: '',
  model: '',
  secret: '',
  command_template: '',
  timeout_sec: 60,
})

const editingBotId = ref('')
const botForm = reactive({
  name: '',
  driver: 'wecom_aibot' as 'wecom_aibot' | 'wecom_webhook' | 'wecom_app' | 'generic_webhook',
  secret: '',
  roles: ['inspection', 'task_entry'] as string[],
  webhook_url: '',
  bot_id: '',
  owner_userid: '',
  ws_url: '',
  corp_id: '',
  agent_id: '',
  touser: '',
})

const routeForm = reactive({
  name: '',
  bot_id: '',
  role: 'inspection',
  event_kind: 'inspection',
  cron_expr: '0 * * * *',
})

const inboundTest = reactive({
  bot_id: '',
  sender: 'tester',
  text: '我的任务',
  reply: '',
})

onMounted(loadData)

async function loadData() {
  try {
    const [pRes, rRes, bRes, brRes, obRes] = await Promise.all([
      api.listLLMProfiles().catch(() => ({ profiles: [] as LLMProfile[] })),
      api.listLLMRoutes().catch(() => ({ routes: [] as LLMRoute[] })),
      api.listBots().catch(() => ({ bots: [] as BotInstance[] })),
      api.listBotRoutes().catch(() => ({ routes: [] as BotRoute[] })),
      api.listOutbox('', 40).catch(() => ({ messages: [] as OutboxMessage[] })),
    ])
    llmProfiles.value = pRes.profiles || []
    llmRoutes.value = rRes.routes || []
    bots.value = bRes.bots || []
    botRoutes.value = brRes.routes || []
    outbox.value = obRes.messages || []
    if (!inboundTest.bot_id && bots.value.length > 0) {
      inboundTest.bot_id = bots.value[0].id
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '加载 Phase 4 配置失败'
  }
}

// --- LLM Actions ---

function startEditLLM(p: LLMProfile) {
  editingLLMId.value = p.id
  llmForm.name = p.name
  llmForm.driver = (p.driver as 'openai_compat' | 'ollama' | 'cli_command') || 'openai_compat'
  llmForm.base_url = p.base_url || ''
  llmForm.model = p.model || ''
  llmForm.secret = ''
  llmForm.command_template = p.command_template || ''
  llmForm.timeout_sec = p.timeout_sec || 60
}

function cancelEditLLM() {
  editingLLMId.value = ''
  llmForm.name = ''
  llmForm.driver = 'openai_compat'
  llmForm.base_url = ''
  llmForm.model = ''
  llmForm.secret = ''
  llmForm.command_template = ''
  llmForm.timeout_sec = 60
}

async function addLLMProfile() {
  if (!llmForm.name.trim()) {
    errMsg.value = '请填写模型配置名称。'
    return
  }
  busy.value = true
  try {
    const payload: Record<string, unknown> = {
      name: llmForm.name.trim(),
      driver: llmForm.driver,
      base_url: llmForm.base_url.trim(),
      model: llmForm.model.trim(),
      command_template: llmForm.command_template.trim(),
      timeout_sec: llmForm.timeout_sec,
    }
    if (llmForm.secret.trim()) {
      payload.secret = llmForm.secret.trim()
    }
    if (editingLLMId.value) {
      await api.updateLLMProfile(editingLLMId.value, payload)
      cancelEditLLM()
      await loadData()
      emit('changed')
      msg.value = '模型 Profile 已更新。'
    } else {
      await api.createLLMProfile({
        name: llmForm.name.trim(),
        driver: llmForm.driver,
        base_url: llmForm.base_url.trim(),
        model: llmForm.model.trim(),
        secret: llmForm.secret.trim(),
        command_template: llmForm.command_template.trim(),
        timeout_sec: llmForm.timeout_sec,
        enabled: true,
      })
      cancelEditLLM()
      await loadData()
      emit('changed')
      msg.value = '模型 Profile 已保存（凭据加密存储）。'
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '保存模型配置失败'
  } finally {
    busy.value = false
  }
}

async function testLLM(p: LLMProfile) {
  busy.value = true
  try {
    const res = await api.testLLMProfile(p.id, '请回复 OK')
    await loadData()
    if (res.ok) {
      msg.value = `模型「${p.name}」连通正常（${res.latency_ms}ms）：${res.preview || 'OK'}`
    } else {
      errMsg.value = `模型「${p.name}」测试失败：${res.error}`
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '测试失败'
  } finally {
    busy.value = false
  }
}

async function toggleLLM(p: LLMProfile) {
  await api.updateLLMProfile(p.id, { enabled: !p.enabled })
  await loadData()
  emit('changed')
}

async function deleteLLM(p: LLMProfile) {
  await api.deleteLLMProfile(p.id)
  await loadData()
  emit('changed')
  msg.value = `已删除模型「${p.name}」。`
}

async function saveLLMRoutes() {
  busy.value = true
  try {
    await api.updateLLMRoutes(llmRoutes.value)
    await loadData()
    emit('changed')
    msg.value = '场景模型路由表已热更新生效。'
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '保存路由失败'
  } finally {
    busy.value = false
  }
}

// --- Bot & Outbox Actions ---

function toggleBotRole(key: string) {
  const idx = botForm.roles.indexOf(key)
  if (idx >= 0) botForm.roles.splice(idx, 1)
  else botForm.roles.push(key)
}

function startEditBot(b: BotInstance) {
  editingBotId.value = b.id
  botForm.name = b.name
  botForm.driver =
    (b.driver as 'wecom_aibot' | 'wecom_webhook' | 'wecom_app' | 'generic_webhook') || 'wecom_aibot'
  botForm.secret = ''
  botForm.roles = [...(b.roles || [])]
  botForm.webhook_url = b.options?.webhook_url || ''
  botForm.bot_id = b.options?.bot_id || ''
  botForm.owner_userid = b.options?.owner_userid || ''
  botForm.ws_url = b.options?.ws_url || ''
  botForm.corp_id = b.options?.corp_id || ''
  botForm.agent_id = b.options?.agent_id || ''
  botForm.touser = b.options?.touser || ''
}

function cancelEditBot() {
  editingBotId.value = ''
  botForm.name = ''
  botForm.driver = 'wecom_aibot'
  botForm.secret = ''
  botForm.roles = ['inspection', 'task_entry']
  botForm.webhook_url = ''
  botForm.bot_id = ''
  botForm.owner_userid = ''
  botForm.ws_url = ''
  botForm.corp_id = ''
  botForm.agent_id = ''
  botForm.touser = ''
}

async function addBot() {
  if (!botForm.name.trim()) {
    errMsg.value = '请填写机器人实例名称。'
    return
  }
  busy.value = true
  try {
    const options: Record<string, string> = {}
    if (botForm.driver === 'wecom_aibot') {
      if (botForm.bot_id.trim()) options.bot_id = botForm.bot_id.trim()
      if (botForm.owner_userid.trim()) options.owner_userid = botForm.owner_userid.trim()
      if (botForm.ws_url.trim()) options.ws_url = botForm.ws_url.trim()
    } else if (botForm.driver === 'wecom_app') {
      if (botForm.corp_id.trim()) options.corp_id = botForm.corp_id.trim()
      if (botForm.agent_id.trim()) options.agent_id = botForm.agent_id.trim()
      if (botForm.touser.trim()) options.touser = botForm.touser.trim()
    } else {
      if (botForm.webhook_url.trim()) options.webhook_url = botForm.webhook_url.trim()
    }
    const roles = botForm.roles.length ? [...botForm.roles] : ['report']
    if (editingBotId.value) {
      const payload: Record<string, unknown> = {
        name: botForm.name.trim(),
        driver: botForm.driver,
        roles,
        options,
      }
      if (botForm.secret.trim()) payload.secret = botForm.secret.trim()
      await api.updateBot(editingBotId.value, payload)
      cancelEditBot()
      await loadData()
      emit('changed')
      msg.value = '机器人实例配置已更新。'
    } else {
      await api.createBot({
        name: botForm.name.trim(),
        driver: botForm.driver,
        secret: botForm.secret.trim(),
        roles,
        options,
        enabled: true,
      })
      cancelEditBot()
      await loadData()
      emit('changed')
      msg.value = '机器人实例已创建，凭据已安全存储。'
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '保存机器人失败'
  } finally {
    busy.value = false
  }
}

async function testBot(b: BotInstance) {
  busy.value = true
  try {
    const m = await api.testBot(b.id)
    await loadData()
    emit('changed')
    if (m.status === 'sent') {
      msg.value = `机器人「${b.name}」测试消息投递成功。`
    } else {
      errMsg.value = `测试消息已进入 Outbox（${m.status}）：${m.last_error || '等待重试'}`
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '发送测试失败'
  } finally {
    busy.value = false
  }
}

async function toggleBot(b: BotInstance) {
  await api.updateBot(b.id, { enabled: !b.enabled })
  await loadData()
  emit('changed')
}

async function removeBot(b: BotInstance) {
  await api.deleteBot(b.id)
  await loadData()
  emit('changed')
  msg.value = `已删除机器人「${b.name}」。`
}

async function addBotRoute() {
  if (!routeForm.name.trim()) {
    errMsg.value = '请填写定时路由名称。'
    return
  }
  busy.value = true
  try {
    await api.createBotRoute({
      name: routeForm.name.trim(),
      bot_id: routeForm.bot_id,
      role: routeForm.role,
      event_kind: routeForm.event_kind,
      cron_expr: routeForm.cron_expr.trim(),
      enabled: true,
    })
    routeForm.name = ''
    await loadData()
    msg.value = '机器人定时路由已创建。'
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '创建路由失败'
  } finally {
    busy.value = false
  }
}

async function triggerRoute(r: BotRoute) {
  busy.value = true
  try {
    const res = await api.triggerBotRoute(r.id)
    await loadData()
    emit('changed')
    msg.value = `路由「${r.name}」已触发，入队 ${res.queued} 条 Outbox 消息。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '触发失败'
  } finally {
    busy.value = false
  }
}

async function removeRoute(r: BotRoute) {
  await api.deleteBotRoute(r.id)
  await loadData()
}

async function flushOutboxNow() {
  busy.value = true
  try {
    const res = await api.flushOutbox()
    await loadData()
    emit('changed')
    msg.value = `Outbox 补发完成：处理 ${res.processed} · 成功 ${res.sent} · 待重试 ${res.failed}。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : 'Outbox 补发失败'
  } finally {
    busy.value = false
  }
}

async function retryOutboxItem(id: string) {
  await api.retryOutbox(id)
  await loadData()
  emit('changed')
}

async function removeOutboxItem(id: string) {
  await api.deleteOutbox(id)
  await loadData()
}

async function runInboundTest() {
  if (!inboundTest.bot_id || !inboundTest.text.trim()) return
  busy.value = true
  try {
    const res = await api.sendBotInbound(inboundTest.bot_id, inboundTest.sender || 'user', inboundTest.text)
    inboundTest.reply = `[intent: ${res.intent}]\n${res.reply_md}`
    emit('changed')
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '指令测试失败'
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <div class="stack" style="gap: 12px">
    <div v-if="msg" class="ok-banner">{{ msg }}</div>
    <div v-if="errMsg" class="error-banner">{{ errMsg }}</div>

    <!-- LLM Router Panel -->
    <template v-if="props.section === 'llm_provider'">
      <div class="sub-card stack" style="gap: 10px">
        <div class="row" style="justify-content: space-between">
          <strong>已注册模型 Profile ({{ llmProfiles.length }})</strong>
          <span class="badge">openai_compat · ollama · cli_command</span>
        </div>
        <div v-if="llmProfiles.length === 0" class="muted" style="font-size: 12px">
          尚未配置模型，可在下方添加 OpenAI 兼容接口、本地 Ollama 或命令行模型包装器。
        </div>
        <div v-for="p in llmProfiles" :key="p.id" class="item-row row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
          <div class="stack" style="gap: 2px">
            <div class="row" style="gap: 6px; flex-wrap: wrap">
              <strong>{{ p.name }}</strong>
              <span class="badge">{{ p.driver }}</span>
              <span v-if="p.model" class="badge"><code>{{ p.model }}</code></span>
              <span class="badge" :style="{ color: p.enabled ? 'var(--accent-emerald)' : 'var(--accent-rose)' }">
                {{ p.enabled ? '启用' : '停用' }}
              </span>
            </div>
            <span class="muted" style="font-size: 11px">
              {{ p.driver === 'cli_command' ? p.command_template : p.base_url }}
              <span v-if="p.last_error" style="color: var(--accent-rose)"> · {{ p.last_error }}</span>
            </span>
          </div>
          <div class="row" style="gap: 6px">
            <button :disabled="busy" @click="testLLM(p)">测试生成</button>
            <button @click="startEditLLM(p)">编辑</button>
            <button @click="toggleLLM(p)">{{ p.enabled ? '停用' : '启用' }}</button>
            <button class="danger" @click="deleteLLM(p)">删除</button>
          </div>
        </div>

        <div class="form-divider stack" style="gap: 8px">
          <div class="row" style="justify-content: space-between">
            <strong>{{ editingLLMId ? '编辑模型 Profile（留空 API Key 保留原凭据）' : '新增模型 Profile' }}</strong>
            <button v-if="editingLLMId" @click="cancelEditLLM">取消编辑</button>
          </div>
          <div class="grid-2">
            <label class="field">
              <span>名称</span>
              <input v-model="llmForm.name" placeholder="例如：本地 Ollama / 远端 DeepSeek" />
            </label>
            <label class="field">
              <span>驱动类型</span>
              <select v-model="llmForm.driver">
                <option value="openai_compat">openai_compat（OpenAI 兼容 HTTP API）</option>
                <option value="ollama">ollama（本地 / 远端 Ollama）</option>
                <option value="cli_command">cli_command（本地 CLI 命令模板）</option>
              </select>
            </label>
          </div>
          <div v-if="llmForm.driver !== 'cli_command'" class="grid-3">
            <label class="field">
              <span>Base URL</span>
              <input
                v-model="llmForm.base_url"
                :placeholder="llmForm.driver === 'ollama' ? 'http://127.0.0.1:11434' : 'https://api.openai.com/v1'"
              />
            </label>
            <label class="field">
              <span>模型名称 (model)</span>
              <input v-model="llmForm.model" placeholder="qwen3:8b / gpt-4o-mini" />
            </label>
            <label class="field">
              <span>API Key（加密存储，Ollama 可留空）</span>
              <input v-model="llmForm.secret" type="password" placeholder="sk-..." />
            </label>
          </div>
          <div v-else class="grid-2">
            <label class="field">
              <span>CLI 命令模板（支持 &#123;&#123;prompt&#125;&#125; / &#123;&#123;model&#125;&#125;，未写则通过 stdin 传入）</span>
              <input v-model="llmForm.command_template" placeholder="例如：claude -p &#123;&#123;prompt&#125;&#125;" />
            </label>
            <label class="field">
              <span>模型标识（可选）</span>
              <input v-model="llmForm.model" placeholder="cli-default" />
            </label>
          </div>
          <div>
            <button class="primary" :disabled="busy" @click="addLLMProfile">保存模型 Profile</button>
          </div>
        </div>
      </div>

      <div class="sub-card stack" style="gap: 10px">
        <div class="row" style="justify-content: space-between">
          <strong>按场景模型路由表（热切换，支持主备容灾）</strong>
          <button class="primary" :disabled="busy" @click="saveLLMRoutes">保存路由表</button>
        </div>
        <div v-for="r in llmRoutes" :key="r.scenario" class="grid-3" style="align-items: center">
          <strong>{{ SCENARIO_LABELS[r.scenario] || r.scenario }}</strong>
          <select v-model="r.profile_id">
            <option value="">主模型：未绑定</option>
            <option v-for="p in llmProfiles" :key="p.id" :value="p.id">主：{{ p.name }} ({{ p.model }})</option>
          </select>
          <select v-model="r.fallback_profile_id">
            <option value="">备选降级模型：无</option>
            <option v-for="p in llmProfiles" :key="p.id" :value="p.id">备：{{ p.name }} ({{ p.model }})</option>
          </select>
        </div>
      </div>
    </template>

    <!-- Multi-Bot Channel & Outbox Panel -->
    <template v-else>
      <div class="sub-card stack" style="gap: 10px">
        <div class="row" style="justify-content: space-between">
          <strong>多机器人实例 ({{ bots.length }})</strong>
          <span class="badge">wecom_aibot · wecom_webhook · wecom_app · generic_webhook</span>
        </div>
        <div v-if="bots.length === 0" class="muted" style="font-size: 12px">
          尚未配置机器人实例，可按职责（巡检 / 任务录入 / 晚间汇报 / 工作报告）添加多个互不干扰的机器人。
        </div>
        <div v-for="b in bots" :key="b.id" class="item-row row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
          <div class="stack" style="gap: 2px">
            <div class="row" style="gap: 6px; flex-wrap: wrap">
              <strong>{{ b.name }}</strong>
              <span class="badge">{{ b.driver }}</span>
              <span v-for="role in b.roles" :key="role" class="badge">{{ role }}</span>
              <span
                class="badge"
                :style="{ color: b.status === 'online' ? 'var(--accent-emerald)' : b.status === 'degraded' ? 'var(--accent-rose)' : undefined }"
              >
                {{ b.status }}
              </span>
            </div>
            <span v-if="b.last_error" class="muted" style="font-size: 11px; color: var(--accent-rose)">{{ b.last_error }}</span>
          </div>
          <div class="row" style="gap: 6px">
            <button :disabled="busy" @click="testBot(b)">发送测试</button>
            <button @click="startEditBot(b)">编辑</button>
            <button @click="toggleBot(b)">{{ b.enabled ? '停用' : '启用' }}</button>
            <button class="danger" @click="removeBot(b)">删除</button>
          </div>
        </div>

        <div class="form-divider stack" style="gap: 8px">
          <div class="row" style="justify-content: space-between">
            <strong>{{ editingBotId ? '编辑机器人实例（留空 Secret 保留原凭据）' : '新增机器人实例' }}</strong>
            <button v-if="editingBotId" @click="cancelEditBot">取消编辑</button>
          </div>
          <div class="grid-2">
            <label class="field">
              <span>机器人名称</span>
              <input v-model="botForm.name" placeholder="例如：工单巡检机器人 / 晚间汇报助手" />
            </label>
            <label class="field">
              <span>通道驱动</span>
              <select v-model="botForm.driver">
                <option value="wecom_aibot">wecom_aibot（企微智能机器人 WebSocket 长连接）</option>
                <option value="wecom_webhook">wecom_webhook（企微群机器人 Webhook）</option>
                <option value="wecom_app">wecom_app（企微自建应用 API）</option>
                <option value="generic_webhook">generic_webhook（通用 HTTP Webhook）</option>
              </select>
            </label>
          </div>

          <div class="row" style="flex-wrap: wrap; gap: 10px">
            <span class="muted" style="font-size: 12px">职责标签：</span>
            <label v-for="ro in ROLE_OPTIONS" :key="ro.key" class="row" style="cursor: pointer; font-size: 12px">
              <input type="checkbox" :checked="botForm.roles.includes(ro.key)" style="width: auto" @change="toggleBotRole(ro.key)" />
              <span>{{ ro.label }}</span>
            </label>
          </div>

          <div v-if="botForm.driver === 'wecom_aibot'" class="grid-3">
            <label class="field">
              <span>Bot ID</span>
              <input v-model="botForm.bot_id" placeholder="企微智能机器人 bot_id" />
            </label>
            <label class="field">
              <span>Secret（加密存储）</span>
              <input v-model="botForm.secret" type="password" placeholder="aibot secret" />
            </label>
            <label class="field">
              <span>默认推送用户 (owner_userid)</span>
              <input v-model="botForm.owner_userid" placeholder="企微 userid" />
            </label>
          </div>
          <div v-else-if="botForm.driver === 'wecom_app'" class="grid-2">
            <label class="field">
              <span>Corp ID</span>
              <input v-model="botForm.corp_id" placeholder="企业微信 CorpID" />
            </label>
            <label class="field">
              <span>Agent ID</span>
              <input v-model="botForm.agent_id" placeholder="应用 AgentID" />
            </label>
            <label class="field">
              <span>默认接收人 (touser)</span>
              <input v-model="botForm.touser" placeholder="企微成员 UserID（多个用 | 分隔，如 user1|user2）" />
            </label>
            <label class="field">
              <span>应用 Secret（加密存储）</span>
              <input v-model="botForm.secret" type="password" placeholder="留空保留已有凭据" />
            </label>
          </div>
          <div v-else class="grid-2">
            <label class="field">
              <span>Webhook URL</span>
              <input v-model="botForm.webhook_url" placeholder="https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=..." />
            </label>
            <label class="field">
              <span>Secret / Key（可选，加密存储）</span>
              <input v-model="botForm.secret" type="password" />
            </label>
          </div>
          <div>
            <button class="primary" :disabled="busy" @click="addBot">保存机器人实例</button>
          </div>
        </div>
      </div>

      <!-- Bot Cron Routes -->
      <div class="sub-card stack" style="gap: 10px">
        <strong>职责路由与定时调度 ({{ botRoutes.length }})</strong>
        <div v-for="r in botRoutes" :key="r.id" class="item-row row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
          <div>
            <strong>{{ r.name }}</strong>
            <span class="muted" style="font-size: 12px; margin-left: 8px">
              事件：{{ r.event_kind }} · 职责：{{ r.role || '指定实例' }} · Cron：<code>{{ r.cron_expr || '手动触发' }}</code>
            </span>
          </div>
          <div class="row" style="gap: 6px">
            <button :disabled="busy" @click="triggerRoute(r)">立即触发</button>
            <button class="danger" @click="removeRoute(r)">删除</button>
          </div>
        </div>
        <div class="grid-3">
          <input v-model="routeForm.name" placeholder="路由名称（如：工作日每小时巡检）" />
          <select v-model="routeForm.event_kind">
            <option value="inspection">inspection（例行巡检）</option>
            <option value="nightly_digest">nightly_digest（晚间小结）</option>
            <option value="report">report（定时报告）</option>
            <option value="task_alert">task_alert（阻塞告警）</option>
          </select>
          <input v-model="routeForm.cron_expr" placeholder="Cron，如 0 20 * * 1-5" />
        </div>
        <div class="row" style="gap: 8px; flex-wrap: wrap">
          <select v-model="routeForm.role" style="width: auto">
            <option value="inspection">目标职责：inspection</option>
            <option value="digest">目标职责：digest</option>
            <option value="report">目标职责：report</option>
            <option value="task_entry">目标职责：task_entry</option>
          </select>
          <select v-model="routeForm.bot_id" style="width: auto">
            <option value="">按职责自动匹配启用机器人</option>
            <option v-for="b in bots" :key="b.id" :value="b.id">仅路由至：{{ b.name }}</option>
          </select>
          <button class="primary" :disabled="busy" @click="addBotRoute">添加路由规则</button>
        </div>
      </div>

      <!-- Outbox Disconnect Recovery Queue -->
      <div class="sub-card stack" style="gap: 8px">
        <div class="row" style="justify-content: space-between">
          <strong>Outbox 断线补发队列 ({{ outbox.length }})</strong>
          <button :disabled="busy" @click="flushOutboxNow">立即执行一次补发</button>
        </div>
        <div v-if="outbox.length === 0" class="muted" style="font-size: 12px">队列为空。</div>
        <div v-for="m in outbox.slice(0, 12)" :key="m.id" class="item-row row" style="justify-content: space-between; flex-wrap: wrap; gap: 6px">
          <div class="stack" style="gap: 2px">
            <div class="row" style="gap: 6px">
              <strong>{{ m.title || m.role || '消息' }}</strong>
              <span class="badge">{{ m.bot_name || m.bot_id }}</span>
              <span
                class="badge"
                :style="{ color: m.status === 'sent' ? 'var(--accent-emerald)' : m.status === 'failed' || m.status === 'dead' ? 'var(--accent-rose)' : 'var(--accent-amber)' }"
              >
                {{ m.status }} ({{ m.attempts }}/{{ m.max_attempts }})
              </span>
            </div>
            <span v-if="m.last_error" class="muted" style="font-size: 11px; color: var(--accent-rose)">{{ m.last_error }}</span>
          </div>
          <div class="row" style="gap: 6px">
            <button v-if="m.status !== 'sent'" @click="retryOutboxItem(m.id)">重发</button>
            <button class="danger" @click="removeOutboxItem(m.id)">清除</button>
          </div>
        </div>
      </div>

      <!-- Interactive Inbound Command Simulator -->
      <div v-if="bots.length > 0" class="sub-card stack" style="gap: 8px">
        <strong>机器人交互指令测试（验证职责隔离与 LLM 问答）</strong>
        <div class="row" style="gap: 8px; flex-wrap: wrap">
          <select v-model="inboundTest.bot_id" style="width: auto">
            <option v-for="b in bots" :key="b.id" :value="b.id">{{ b.name }} ({{ b.roles.join(',') }})</option>
          </select>
          <input v-model="inboundTest.text" placeholder="输入：我的任务 / 新建任务 测试 / 立即巡检 / 生成日报" style="flex: 1" @keyup.enter="runInboundTest" />
          <button class="primary" :disabled="busy" @click="runInboundTest">发送测试指令</button>
        </div>
        <pre v-if="inboundTest.reply" class="code-box">{{ inboundTest.reply }}</pre>
      </div>
    </template>
  </div>
</template>

<style scoped>
.sub-card {
  background: rgba(7, 11, 20, 0.45);
  border: 1px solid var(--border-subtle);
  border-radius: 8px;
  padding: 12px 14px;
}
.item-row {
  border: 1px solid var(--border-subtle);
  border-radius: 8px;
  padding: 8px 10px;
  background: rgba(15, 23, 42, 0.55);
}
.form-divider {
  border-top: 1px dashed var(--border-strong);
  padding-top: 10px;
  margin-top: 4px;
}
.grid-2 {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 10px;
}
.grid-3 {
  display: grid;
  grid-template-columns: repeat(3, 1fr);
  gap: 10px;
}
@media (max-width: 900px) {
  .grid-2,
  .grid-3 {
    grid-template-columns: 1fr;
  }
}
</style>
