<script setup lang="ts">
/**
 * WorkspaceRepoSettingsPanel — 工作区代码仓库来源配置面板（工作节点 / 服务节点本地 / 远端代码托管三模式）
 *
 * 契约边界：
 * - Props：`embedded` 标识是否嵌入在统一设置页中（控制引导提示与跳转按钮显示）；`codeHostVersion` 递增时触发重拉可用代码托管连接。
 * - Emits：`changed` 在仓库来源增删改或同步后通知父级刷新目录；`switch-section` 引导父级跳转至代码托管连接配置区块。
 */
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { api } from '../api/client'
import FloatingToast from './FloatingToast.vue'
import { askConfirm } from '../utils/confirm'
import type {
  CodeHostProject,
  IntegrationConnection,
  RepoSource,
  RepoSourceMode,
  WorkstationSummary,
} from '../types/models'

const props = defineProps<{
  embedded?: boolean
  codeHostVersion?: string
}>()

const emit = defineEmits<{
  (e: 'changed'): void
  (e: 'switch-section', section: string): void
}>()

const sources = ref<RepoSource[]>([])
const workstations = ref<WorkstationSummary[]>([])
const codeHostConns = ref<IntegrationConnection[]>([])

const loading = ref(false)
const saving = ref(false)
const syncingId = ref('')
const deletingId = ref('')
const loadingProjects = ref(false)
const remoteProjects = ref<CodeHostProject[]>([])
const manualProjectPath = ref('')

const errMsg = ref('')
const noticeMsg = ref('')

const editingId = ref('')
const form = reactive({
  name: '',
  mode: 'workstation' as RepoSourceMode,
  workstation_id: '',
  custom_workstation_id: '',
  connection_id: '',
  rootsText: '',
  max_depth: 5,
  search_filter: '',
  selected_projects: [] as string[],
  sync_after_save: true,
})

const modeMeta: Record<RepoSourceMode, { label: string; desc: string; badgeClass: string }> = {
  workstation: {
    label: '工作节点模式',
    desc: '在开发机运行 lagrangian-agent 扫描本地目录并执行分支操作（适合 macOS / Linux 开发工作站）。',
    badgeClass: 'mode-ws',
  },
  server_local: {
    label: '服务节点模式',
    desc: '直接扫描 Lagrangian 服务端所在主机的本地目录并本机执行 Git 分支切换与建分支。',
    badgeClass: 'mode-srv',
  },
  remote_host: {
    label: '远端仓库模式',
    desc: '复用「Git 与代码托管」中的 GitLab / GitHub 连接，通过 API 直接列出项目与远端分支并在远端建分支（无需本地 Clone）。',
    badgeClass: 'mode-remote',
  },
}

const effectiveWorkstationId = computed(() => {
  if (form.workstation_id === '__custom__') {
    return form.custom_workstation_id.trim()
  }
  return form.workstation_id.trim()
})

const currentOrigin = computed(() =>
  typeof window !== 'undefined' && window.location?.origin
    ? window.location.origin
    : 'http://127.0.0.1:19000',
)

const agentCliSnippet = computed(() => {
  const wsId = effectiveWorkstationId.value
  const ws = workstations.value.find((w) => w.id === wsId)
  const roots = parseRoots(form.rootsText).join(',')
  const rootFlag = roots ? ` --workspace-roots "${roots}"` : ' --workspace-roots "~/workspace"'
  const idFlag = wsId ? ` --id "${wsId}"` : ''
  const nameFlag = ws?.name ? ` --name "${ws.name}"` : form.name.trim() ? ` --name "${form.name.trim()}"` : ''
  return `./lagrangian-agent --server "${currentOrigin.value}" --token "<TOKEN>"${idFlag}${nameFlag}${rootFlag} --interval 2m`
})

function parseRoots(raw: string): string[] {
  return raw
    .split('\n')
    .map((s) => s.trim())
    .filter(Boolean)
}

const showSourceModal = ref(false)

function openCreateSource() {
  resetForm()
  showSourceModal.value = true
}

function resetForm(keepMode?: RepoSourceMode) {
  editingId.value = ''
  showSourceModal.value = false
  form.name = ''
  form.mode = keepMode || 'workstation'
  form.workstation_id = workstations.value[0]?.id || '__custom__'
  form.custom_workstation_id = ''
  form.connection_id = codeHostConns.value[0]?.id || ''
  form.rootsText = ''
  form.max_depth = 5
  form.search_filter = ''
  form.selected_projects = []
  form.sync_after_save = true
  remoteProjects.value = []
  manualProjectPath.value = ''
}

function selectMode(mode: RepoSourceMode) {
  form.mode = mode
  if (mode === 'workstation' && !form.workstation_id) {
    form.workstation_id = workstations.value[0]?.id || '__custom__'
  }
  if (mode === 'remote_host' && !form.connection_id) {
    form.connection_id = codeHostConns.value[0]?.id || ''
  }
}

function startEdit(src: RepoSource) {
  editingId.value = src.id
  form.name = src.name
  form.mode = src.mode
  if (src.mode === 'workstation') {
    const exists = workstations.value.some((w) => w.id === src.workstation_id)
    if (exists) {
      form.workstation_id = src.workstation_id || ''
      form.custom_workstation_id = ''
    } else {
      form.workstation_id = '__custom__'
      form.custom_workstation_id = src.workstation_id || ''
    }
  } else {
    form.workstation_id = src.workstation_id || ''
    form.custom_workstation_id = ''
  }
  form.connection_id = src.connection_id || ''
  form.rootsText = (src.roots || []).join('\n')
  form.max_depth = src.max_depth || 5
  form.search_filter = src.search_filter || ''
  form.selected_projects = [...(src.selected_projects || [])]
  form.sync_after_save = true
  remoteProjects.value = []
  manualProjectPath.value = ''
  showSourceModal.value = true
}

async function loadAll() {
  loading.value = true
  errMsg.value = ''
  try {
    const [srcRes, wsRes, connRes] = await Promise.all([
      api.listRepoSources(),
      api.listWorkstations(),
      api.listConnections('code_host'),
    ])
    sources.value = srcRes.sources || []
    workstations.value = wsRes.workstations || []
    codeHostConns.value = (connRes.connections || []).filter((c) => c.enabled)
    if (!editingId.value) {
      if (!form.workstation_id) {
        form.workstation_id = workstations.value[0]?.id || '__custom__'
      }
      if (!form.connection_id && codeHostConns.value.length > 0) {
        form.connection_id = codeHostConns.value[0].id
      }
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '加载项目与分支来源配置失败'
  } finally {
    loading.value = false
  }
}

async function fetchRemoteProjects() {
  if (!form.connection_id) {
    errMsg.value = '请先选择一个 GitLab / GitHub 连接实例'
    return
  }
  loadingProjects.value = true
  errMsg.value = ''
  try {
    const res = await api.gitlabProjects(form.connection_id, form.search_filter.trim() || undefined)
    remoteProjects.value = res.projects || []
    if (remoteProjects.value.length === 0) {
      noticeMsg.value = '未查询到匹配的远端仓库，可调整关键字后重试。'
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '拉取远端项目列表失败'
  } finally {
    loadingProjects.value = false
  }
}

function toggleRemoteProject(pathWithNs: string) {
  const idx = form.selected_projects.indexOf(pathWithNs)
  if (idx >= 0) {
    form.selected_projects.splice(idx, 1)
  } else {
    form.selected_projects.push(pathWithNs)
  }
}

function selectAllRemoteProjects() {
  const set = new Set(form.selected_projects)
  for (const p of remoteProjects.value) {
    set.add(p.path_with_namespace)
  }
  form.selected_projects = Array.from(set)
}

function clearSelectedRemoteProjects() {
  form.selected_projects = []
}

// 兼容用户粘贴的 SSH（git@host:group/repo.git）、HTTP(S) 仓库页（含 GitLab `/-/` 子路径）及简写路径，统一归一化为 `namespace/repo`
function normalizeManualProjectPath(raw: string): string {
  let s = raw.trim()
  if (!s) return ''
  if (s.startsWith('git@')) {
    const colon = s.indexOf(':')
    if (colon >= 0) s = s.slice(colon + 1)
  } else if (s.startsWith('http://') || s.startsWith('https://')) {
    try {
      const u = new URL(s)
      s = u.pathname
    } catch {
      // keep raw
    }
  }
  const dashIdx = s.indexOf('/-/')
  if (dashIdx >= 0) s = s.slice(0, dashIdx)
  s = s.replace(/\.git$/i, '').replace(/^\/+|\/+$/g, '')
  return s
}

function addManualRemoteProject() {
  const path = normalizeManualProjectPath(manualProjectPath.value)
  if (!path || !path.includes('/')) {
    errMsg.value = '请输入有效的项目路径（如 group/repo 或完整 GitLab/GitHub 仓库 URL）'
    return
  }
  errMsg.value = ''
  const exists = form.selected_projects.some((p) => p.toLowerCase() === path.toLowerCase())
  if (!exists) {
    form.selected_projects.push(path)
  }
  manualProjectPath.value = ''
}

function removeSelectedRemoteProject(pathWithNs: string) {
  form.selected_projects = form.selected_projects.filter((p) => p !== pathWithNs)
}

async function saveSource() {
  const name = form.name.trim()
  if (!name) {
    errMsg.value = '请填写来源名称'
    return
  }
  const roots = parseRoots(form.rootsText)
  if ((form.mode === 'workstation' || form.mode === 'server_local') && roots.length === 0) {
    errMsg.value = '请至少填写一个扫描根目录'
    return
  }
  if (form.mode === 'workstation' && !effectiveWorkstationId.value) {
    errMsg.value = '请选择或填写工作节点 ID'
    return
  }
  if (form.mode === 'remote_host' && !form.connection_id) {
    errMsg.value = '请选择一个代码托管连接实例（GitLab / GitHub）'
    return
  }

  saving.value = true
  errMsg.value = ''
  try {
    const payload = {
      name,
      mode: form.mode,
      workstation_id: form.mode === 'workstation' ? effectiveWorkstationId.value : undefined,
      connection_id: form.mode === 'remote_host' ? form.connection_id : undefined,
      roots: form.mode === 'remote_host' ? [] : roots,
      max_depth: Number(form.max_depth) || 5,
      search_filter: form.mode === 'remote_host' ? form.search_filter.trim() : '',
      selected_projects: form.mode === 'remote_host' ? form.selected_projects : [],
      enabled: true,
    }

    let saved: RepoSource
    if (editingId.value) {
      saved = await api.updateRepoSource(editingId.value, payload)
      noticeMsg.value = `已更新仓库来源「${saved.name}」。`
    } else {
      saved = await api.createRepoSource(payload)
      noticeMsg.value = `已添加仓库来源「${saved.name}」。`
    }

    // workstation 模式由开发机侧 lagrangian-agent 异步拉取配置并扫描上报，服务端无法直接扫盘，因此仅对 server_local / remote_host 执行保存后即时同步
    const shouldSync = form.sync_after_save && form.mode !== 'workstation'
    const prevMode = form.mode
    resetForm(prevMode)

    if (shouldSync) {
      syncingId.value = saved.id
      try {
        const res = await api.syncRepoSource(saved.id)
        if (res.deferred_note) {
          noticeMsg.value = res.deferred_note
        } else {
          noticeMsg.value = `来源「${saved.name}」已保存并同步：发现 ${res.synced_count} 个仓库${
            res.dirty_count > 0 ? `（${res.dirty_count} 个有改动）` : ''
          }。`
        }
      } catch (syncErr) {
        errMsg.value = `来源已保存，但首次同步失败：${syncErr instanceof Error ? syncErr.message : '未知错误'}`
      } finally {
        syncingId.value = ''
      }
    }

    await loadAll()
    emit('changed')
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '保存仓库来源失败'
  } finally {
    saving.value = false
  }
}

async function syncSource(src: RepoSource) {
  syncingId.value = src.id
  errMsg.value = ''
  try {
    const res = await api.syncRepoSource(src.id)
    if (res.deferred_note) {
      noticeMsg.value = res.deferred_note
    } else {
      noticeMsg.value = `来源「${src.name}」同步完成：${res.synced_count} 个仓库${
        res.dirty_count > 0 ? `（${res.dirty_count} 个有改动）` : ''
      }。`
    }
    await loadAll()
    emit('changed')
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '同步仓库来源失败'
  } finally {
    syncingId.value = ''
  }
}

async function removeSource(src: RepoSource) {
  const ok = await askConfirm({
    title: '删除仓库来源',
    message: `确认删除仓库来源「${src.name}」？\n关联同步进目录的仓库索引将一并移除（不影响本机文件与已绑定的任务）。`,
    confirmText: '确认删除',
    danger: true,
  })
  if (!ok) {
    return
  }
  deletingId.value = src.id
  errMsg.value = ''
  try {
    await api.deleteRepoSource(src.id)
    if (editingId.value === src.id) {
      resetForm()
    }
    noticeMsg.value = `已删除仓库来源「${src.name}」。`
    await loadAll()
    emit('changed')
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '删除仓库来源失败'
  } finally {
    deletingId.value = ''
  }
}

async function copyCliSnippet() {
  const text = agentCliSnippet.value
  let ok = false
  // 优先走 Clipboard API；局域网 HTTP 等非安全上下文下自动降级为隐藏 textarea + execCommand，保证内网环境可一键复制
  if (typeof navigator !== 'undefined' && navigator.clipboard && window.isSecureContext) {
    try {
      await navigator.clipboard.writeText(text)
      ok = true
    } catch {
      ok = false
    }
  }
  if (!ok) {
    try {
      const ta = document.createElement('textarea')
      ta.value = text
      ta.setAttribute('readonly', '')
      ta.style.position = 'fixed'
      ta.style.left = '-9999px'
      ta.style.top = '0'
      document.body.appendChild(ta)
      ta.focus()
      ta.select()
      ta.setSelectionRange(0, text.length)
      ok = document.execCommand('copy')
      document.body.removeChild(ta)
    } catch {
      ok = false
    }
  }
  if (ok) {
    noticeMsg.value = '已复制 lagrangian-agent 启动命令'
  } else {
    errMsg.value = '复制失败，请手动选中命令复制'
  }
}

function shortTime(raw?: string): string {
  if (!raw) return '尚未同步'
  const d = new Date(raw)
  if (Number.isNaN(d.getTime())) return raw.slice(0, 16)
  return `${d.getMonth() + 1}/${d.getDate()} ${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`
}

// 父级增删改代码托管连接后会递增 codeHostVersion，此处同步刷新可选 GitLab/GitHub 连接列表
watch(
  () => props.codeHostVersion,
  (next, prev) => {
    if (next !== undefined && next !== prev) {
      loadAll()
    }
  },
)

onMounted(loadAll)
</script>

<template>
  <div class="stack" style="gap: 16px">
    <FloatingToast
      :error="errMsg"
      :notice="noticeMsg"
      @clear-error="errMsg = ''"
      @clear-notice="noticeMsg = ''"
    />

    <!-- Existing Repo Sources -->
    <div class="sub-card stack" style="gap: 12px">
      <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
        <div class="stack" style="gap: 2px">
          <strong>已配置的仓库来源 ({{ sources.length }})</strong>
          <span class="muted" style="font-size: 12px">支持从个人电脑工作区、服务端本地目录或 GitLab / GitHub 远端直接同步项目。</span>
        </div>
        <div class="row" style="gap: 8px">
          <button class="ghost" :disabled="loading" @click="loadAll">
            {{ loading ? '刷新中…' : '刷新列表' }}
          </button>
          <button class="primary" @click="openCreateSource">+ 添加仓库来源</button>
        </div>
      </div>

      <div v-if="sources.length === 0" class="muted" style="font-size: 13px; padding: 8px 0">
        尚未添加仓库来源。点击右上角「+ 添加仓库来源」，选择个人电脑、服务端目录或远端代码托管即可同步。
      </div>

      <div v-for="src in sources" :key="src.id" class="source-item stack">
        <div class="row" style="justify-content: space-between; flex-wrap: wrap; gap: 8px">
          <div class="row" style="gap: 8px; flex-wrap: wrap">
            <strong>{{ src.name }}</strong>
            <span class="badge" :class="modeMeta[src.mode]?.badgeClass">
              {{ modeMeta[src.mode]?.label || src.mode }}
            </span>
            <span class="badge tabular">{{ src.repo_count ?? 0 }} 仓库</span>
            <span class="muted" style="font-size: 12px">
              上次同步：{{ shortTime(src.last_synced_at) }}
            </span>
          </div>
          <div class="row" style="gap: 6px">
            <button
              :disabled="syncingId === src.id"
              @click="syncSource(src)"
            >
              {{ syncingId === src.id ? '同步中…' : src.mode === 'workstation' ? '下发配置' : '立即同步' }}
            </button>
            <button class="ghost" @click="startEdit(src)">编辑</button>
            <button
              class="ghost danger"
              :disabled="deletingId === src.id"
              @click="removeSource(src)"
            >
              删除
            </button>
          </div>
        </div>

        <div class="source-meta muted">
          <template v-if="src.mode === 'workstation'">
            <span>工作节点：<code>{{ src.workstation_name || src.workstation_id }}</code></span>
            <span>深度：{{ src.max_depth }}</span>
            <span>目录：<code>{{ (src.roots || []).join(', ') }}</code></span>
          </template>
          <template v-else-if="src.mode === 'server_local'">
            <span>服务节点本机扫描</span>
            <span>深度：{{ src.max_depth }}</span>
            <span>目录：<code>{{ (src.roots || []).join(', ') }}</code></span>
          </template>
          <template v-else-if="src.mode === 'remote_host'">
            <span>
              托管实例：<code>{{ src.connection_name || src.connection_id }}</code>
              <template v-if="src.connection_driver"> ({{ src.connection_driver }})</template>
            </span>
            <span v-if="src.search_filter">过滤词：<code>{{ src.search_filter }}</code></span>
            <span v-if="src.selected_projects && src.selected_projects.length > 0">
              指定项目：{{ src.selected_projects.length }} 个
            </span>
            <span v-else>同步全部匹配项目（上限 40）</span>
          </template>
        </div>

        <div v-if="src.last_error" style="font-size: 12px; color: var(--accent-rose)">
          最近同步错误：{{ src.last_error }}
        </div>
      </div>
    </div>

    <!-- Modal: Add / Edit Repo Source Form -->
    <div v-if="showSourceModal" class="lg-modal-backdrop" @click.self="resetForm()">
      <div class="lg-modal-card">
        <div class="lg-modal-head">
          <h3>{{ editingId ? '编辑仓库来源' : '添加仓库来源' }}</h3>
          <button class="ghost" @click="resetForm()">关闭</button>
        </div>
        <div class="lg-modal-body">

      <!-- Mode Selector -->
      <div class="mode-grid">
        <button
          v-for="m in (['workstation', 'server_local', 'remote_host'] as RepoSourceMode[])"
          :key="m"
          type="button"
          class="mode-card"
          :class="{ active: form.mode === m }"
          @click="selectMode(m)"
        >
          <div class="row" style="justify-content: space-between; width: 100%">
            <strong>{{ modeMeta[m].label }}</strong>
            <span v-if="form.mode === m" class="badge" :class="modeMeta[m].badgeClass">当前模式</span>
          </div>
          <span class="muted" style="font-size: 12px; line-height: 1.45; text-align: left">
            {{ modeMeta[m].desc }}
          </span>
        </button>
      </div>

      <label class="field">
        <span>来源名称</span>
        <input
          v-model="form.name"
          :placeholder="
            form.mode === 'workstation'
              ? '例如：MacBook Pro 开发工作区'
              : form.mode === 'server_local'
                ? '例如：Mac mini 服务端代码库'
                : '例如：公司 GitLab 核心服务群组'
          "
        />
      </label>

      <!-- Mode 1: Workstation -->
      <template v-if="form.mode === 'workstation'">
        <div class="grid-2">
          <label class="field">
            <span>目标工作节点</span>
            <select v-model="form.workstation_id">
              <option v-for="ws in workstations" :key="ws.id" :value="ws.id">
                {{ ws.name }} ({{ ws.online ? '在线' : '离线' }} · {{ ws.id }})
              </option>
              <option value="__custom__">+ 自定义工作节点 ID（预先配置）</option>
            </select>
          </label>
          <label class="field">
            <span>最大扫描深度</span>
            <input v-model.number="form.max_depth" type="number" min="1" max="12" />
          </label>
        </div>

        <label v-if="form.workstation_id === '__custom__'" class="field">
          <span>自定义工作节点 ID</span>
          <input
            v-model="form.custom_workstation_id"
            placeholder="例如：ws:macbook-pro（需与 lagrangian-agent --id 一致）"
          />
        </label>

        <label class="field">
          <span>工作节点本地扫描根目录（每行一个路径，支持 ~）</span>
          <textarea
            v-model="form.rootsText"
            rows="3"
            placeholder="/Users/you/Documents/workspace&#10;/Users/you/projects"
          />
        </label>

        <div class="cli-box stack" style="gap: 6px">
          <div class="row" style="justify-content: space-between">
            <span class="muted" style="font-size: 12px">
              开发机启动 <code>lagrangian-agent</code> 参考命令（保存后也会通过配置接口自动下发给该节点）：
            </span>
            <button type="button" class="ghost" style="font-size: 12px" @click="copyCliSnippet">
              复制命令
            </button>
          </div>
          <code class="cli-code">{{ agentCliSnippet }}</code>
        </div>
      </template>

      <!-- Mode 2: Server Local -->
      <template v-else-if="form.mode === 'server_local'">
        <label class="field">
          <span>服务节点本机扫描根目录（每行一个绝对路径）</span>
          <textarea
            v-model="form.rootsText"
            rows="3"
            placeholder="/Users/server/workspace&#10;/opt/repos"
          />
        </label>
        <div class="grid-2">
          <label class="field">
            <span>最大扫描深度</span>
            <input v-model.number="form.max_depth" type="number" min="1" max="12" />
          </label>
          <label class="row" style="align-self: end; padding-bottom: 8px; cursor: pointer">
            <input v-model="form.sync_after_save" type="checkbox" style="width: auto" />
            <span>保存后立即扫描服务节点目录</span>
          </label>
        </div>
      </template>

      <!-- Mode 3: Remote Host (GitLab / GitHub) -->
      <template v-else-if="form.mode === 'remote_host'">
        <div v-if="codeHostConns.length === 0" class="empty-conn-tip row">
          <span class="muted" style="font-size: 13px">
            {{
              props.embedded
                ? '尚未配置可用的 GitLab / GitHub 连接实例，请先在上方「远端代码托管连接实例」中添加并验证连接。'
                : '尚未配置可用的 GitLab / GitHub 连接实例，请先在「代码与分支管理」中添加并验证连接。'
            }}
          </span>
          <button v-if="!props.embedded" type="button" @click="emit('switch-section', 'code_host')">
            前往配置代码托管连接 →
          </button>
        </div>

        <template v-else>
          <div class="grid-2">
            <label class="field">
              <span>代码托管连接实例</span>
              <select v-model="form.connection_id" @change="remoteProjects = []">
                <option v-for="c in codeHostConns" :key="c.id" :value="c.id">
                  {{ c.name }} ({{ c.driver }} · {{ c.base_url }})
                </option>
              </select>
            </label>
            <label class="field">
              <span>项目关键字 / 分组过滤（可选）</span>
              <div class="row" style="gap: 6px">
                <input
                  v-model="form.search_filter"
                  placeholder="例如：backend 或 group-name"
                  style="flex: 1"
                />
                <button type="button" :disabled="loadingProjects" @click="fetchRemoteProjects">
                  {{ loadingProjects ? '加载中…' : '加载项目列表' }}
                </button>
              </div>
            </label>
          </div>

          <!-- Optional specific project picker -->
          <div v-if="remoteProjects.length > 0" class="picker-box stack" style="gap: 8px">
            <div class="row" style="justify-content: space-between; flex-wrap: wrap">
              <span class="muted" style="font-size: 12px">
                勾选需要纳入目录的仓库（已选 {{ form.selected_projects.length }} / {{ remoteProjects.length }}；不勾选则按关键字同步全部匹配项目）：
              </span>
              <div class="row" style="gap: 6px">
                <button type="button" class="ghost" style="font-size: 12px" @click="selectAllRemoteProjects">
                  全选当前
                </button>
                <button type="button" class="ghost" style="font-size: 12px" @click="clearSelectedRemoteProjects">
                  清空已选
                </button>
              </div>
            </div>
            <div class="project-list">
              <label
                v-for="p in remoteProjects"
                :key="p.path_with_namespace"
                class="project-opt row"
              >
                <input
                  type="checkbox"
                  style="width: auto"
                  :checked="form.selected_projects.includes(p.path_with_namespace)"
                  @change="toggleRemoteProject(p.path_with_namespace)"
                />
                <span class="proj-path">{{ p.path_with_namespace }}</span>
                <span class="badge" style="margin-left: auto">{{ p.default_branch || 'main' }}</span>
              </label>
            </div>
          </div>

          <div v-else-if="form.selected_projects.length > 0" class="stack" style="gap: 6px">
            <div class="row" style="justify-content: space-between">
              <span class="muted" style="font-size: 12px">
                当前已指定 {{ form.selected_projects.length }} 个远端项目：
              </span>
              <button type="button" class="ghost" style="font-size: 12px" @click="clearSelectedRemoteProjects">
                清空改为按过滤词同步
              </button>
            </div>
            <div class="row" style="flex-wrap: wrap; gap: 6px">
              <span v-for="p in form.selected_projects" :key="p" class="badge selected-proj-chip">
                <span>{{ p }}</span>
                <button
                  type="button"
                  class="chip-remove-btn"
                  title="移除该项目"
                  @click="removeSelectedRemoteProject(p)"
                >
                  ×
                </button>
              </span>
            </div>
          </div>

          <label class="field">
            <span>手动添加项目路径（支持 group/repo 或完整仓库链接，列表中未显示时可直接添加）</span>
            <div class="row" style="gap: 6px">
              <input
                v-model="manualProjectPath"
                placeholder="例如：group/repo 或完整仓库 URL"
                style="flex: 1; min-width: 0"
                @keyup.enter.prevent="addManualRemoteProject"
              />
              <button type="button" style="flex-shrink: 0" @click="addManualRemoteProject">
                添加路径
              </button>
            </div>
          </label>

          <label class="row" style="cursor: pointer">
            <input v-model="form.sync_after_save" type="checkbox" style="width: auto" />
            <span>保存后立即通过 API 同步远端项目与分支列表</span>
          </label>
        </template>
      </template>

        </div>
        <div class="lg-modal-foot">
          <button type="button" class="ghost" @click="resetForm()">取消</button>
          <button
            type="button"
            class="primary"
            :disabled="saving || (form.mode === 'remote_host' && codeHostConns.length === 0)"
            @click="saveSource"
          >
            {{ saving ? '保存中…' : editingId ? '保存修改' : '添加仓库来源' }}
          </button>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.sub-card {
  background: var(--bg-surface);
  border-radius: 10px;
  padding: 16px 18px;
}
.source-item {
  background: var(--bg-elevated);
  border-radius: 8px;
  padding: 12px 14px;
  gap: 6px;
}
.source-meta {
  display: flex;
  flex-wrap: wrap;
  gap: 8px 16px;
  font-size: 12px;
}
.mode-grid {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 10px;
}
.mode-card {
  display: flex;
  flex-direction: column;
  align-items: flex-start;
  justify-content: flex-start;
  gap: 6px;
  width: 100%;
  min-width: 0;
  height: auto;
  white-space: normal;
  word-break: break-word;
  text-align: left;
  padding: 12px 14px;
  border-radius: 10px;
  background: var(--bg-elevated);
  border: 1px solid var(--border-subtle, var(--hairline));
  color: var(--text-primary);
  cursor: pointer;
  transition: border-color 0.15s ease, background 0.15s ease;
}
.mode-card:hover {
  border-color: var(--border-strong, var(--focus-ring));
}
.mode-card.active {
  border-color: var(--accent-primary);
  background: var(--bg-active);
}
.mode-ws {
  color: var(--accent-primary);
}
.mode-srv {
  color: var(--accent-emerald);
}
.mode-remote {
  color: var(--accent-purple, #8b5cf6);
}
.grid-2 {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 12px;
}
.cli-box {
  background: var(--bg-elevated);
  border-radius: 8px;
  padding: 10px 12px;
}
.cli-code {
  display: block;
  font-size: 12px;
  word-break: break-all;
  color: var(--text-primary);
}
.empty-conn-tip {
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 10px;
  background: var(--bg-elevated);
  border-radius: 8px;
  padding: 12px 14px;
}
.picker-box {
  background: var(--bg-elevated);
  border-radius: 8px;
  padding: 12px;
}
.project-list {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 6px 12px;
  max-height: 220px;
  overflow-y: auto;
}
.project-opt {
  gap: 8px;
  font-size: 13px;
  cursor: pointer;
  padding: 4px 6px;
  border-radius: 6px;
}
.project-opt:hover {
  background: var(--bg-subtle);
}
.proj-path {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.selected-proj-chip {
  display: inline-flex;
  align-items: center;
  gap: 5px;
}
.chip-remove-btn {
  border: none;
  background: transparent;
  color: inherit;
  cursor: pointer;
  padding: 0 2px;
  line-height: 1;
  font-size: 13px;
  opacity: 0.7;
}
.chip-remove-btn:hover {
  opacity: 1;
}
@media (max-width: 900px) {
  .mode-grid,
  .grid-2,
  .project-list {
    grid-template-columns: 1fr;
  }
}
</style>
