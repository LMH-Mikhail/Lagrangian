<script setup lang="ts">
/**
 * CliReferencePanel — CLI 命令与运维速查面板（纯展示组件）
 *
 * 契约边界：
 * - Props：接收当前服务端 Origin、数据库路径、监听端口与鉴权开关，动态代入命令示例，免去用户手动替换参数。
 * - Emits：无（复制反馈与错误提示由内部 FloatingToast 自闭环处理）。
 */
import { computed, ref } from 'vue'
import FloatingToast from './FloatingToast.vue'

const props = defineProps<{
  serverOrigin: string
  dbPath?: string
  dataDir?: string
  port?: number
  authEnabled?: boolean
}>()

type CategoryKey = 'all' | 'server' | 'agent' | 'mcp' | 'ops' | 'env'

interface FlagSpec {
  flag: string
  defaultVal: string
  desc: string
}

interface CommandItem {
  id: string
  category: Exclude<CategoryKey, 'all' | 'env'>
  binary: string
  title: string
  summary: string
  when: string
  command: string
  note?: string
  flags: FlagSpec[]
}

const activeCategory = ref<CategoryKey>('all')
const query = ref('')
const toastMsg = ref('')
const errMsg = ref('')
const copiedId = ref('')

const CATEGORIES: { key: CategoryKey; label: string }[] = [
  { key: 'all', label: '全部命令' },
  { key: 'server', label: 'lagrangian-server（服务端）' },
  { key: 'agent', label: 'lagrangian-agent（客户端代理）' },
  { key: 'mcp', label: 'lagrangian-mcp（MCP 桥接）' },
  { key: 'ops', label: '常用运维命令' },
  { key: 'env', label: '环境变量' },
]

const origin = computed(() => props.serverOrigin || `http://127.0.0.1:${props.port || 19000}`)
const resolvedDbPath = computed(() => (props.dbPath || '').trim() || '~/.lagrangian/data/lagrangian.sqlite')
const resolvedPort = computed(() => props.port || 19000)
// 仅在服务端开启鉴权时拼入 --token 占位参数，避免单机免鉴权模式下生成多余参数造成困惑
const tokenFlagSnippet = computed(() => (props.authEnabled ? ' \\\n  --token "<你的访问令牌>"' : ''))

const ENV_VARS = [
  {
    name: 'LAGRANGIAN_HOME',
    scope: 'lagrangian-server / lagrangian-mcp',
    desc: '覆盖默认主目录（配置文件 config.yaml、数据库与密钥存储的根目录）；效果等同于 --home。',
  },
  {
    name: 'LAGRANGIAN_SERVER',
    scope: 'lagrangian-agent / lagrangian-mcp',
    desc: '默认服务端地址（例如当前地址），设置后命令行可省略 --server。',
  },
  {
    name: 'LAGRANGIAN_TOKEN',
    scope: 'lagrangian-agent / lagrangian-mcp',
    desc: '默认 Bearer 访问令牌，设置后命令行可省略 --token，避免令牌出现在 shell 历史中。',
  },
]

const commands = computed<CommandItem[]>(() => [
  // --- lagrangian-server ---
  {
    id: 'server-init',
    category: 'server',
    binary: 'lagrangian-server',
    title: '交互式初始化配置（init）',
    summary: '首次部署时在终端按步骤生成 config.yaml、数据目录与访问令牌。',
    when: '全新机器首次启动，或需要重新选择单机/局域网模式、端口与鉴权时使用。',
    command: `lagrangian-server init\n# 如需覆盖已有配置：\nlagrangian-server init --force`,
    flags: [
      { flag: '--home DIR', defaultVal: '系统默认目录', desc: '指定主目录（等价于 LAGRANGIAN_HOME）' },
      { flag: '--config FILE', defaultVal: '<home>/config.yaml', desc: '显式指定配置文件路径' },
      { flag: '--force', defaultVal: 'false', desc: '强制覆盖已存在的 config.yaml' },
    ],
  },
  {
    id: 'server-run',
    category: 'server',
    binary: 'lagrangian-server',
    title: '启动服务端（默认命令）',
    summary: '启动 Web 控制台、HTTP API、定时推送/报告调度器、重试队列与机器人长连接。',
    when: '日常启动服务或临时切换监听地址/端口调试时使用；首次未初始化且处于交互终端会自动进入 init 向导。',
    command: `lagrangian-server\n# 临时覆盖端口并开启调试日志：\nlagrangian-server --port ${resolvedPort.value} --dev`,
    flags: [
      { flag: '--home DIR', defaultVal: '系统默认目录', desc: '覆盖主目录' },
      { flag: '--config FILE', defaultVal: '<home>/config.yaml', desc: '显式指定配置文件路径' },
      { flag: '--host HOST', defaultVal: '随模式自动决定', desc: '临时覆盖监听网卡（单机默认 127.0.0.1，服务端默认 0.0.0.0）' },
      { flag: '--port PORT', defaultVal: String(resolvedPort.value), desc: '临时覆盖监听端口' },
      { flag: '--dev', defaultVal: 'false', desc: '开启开发模式日志' },
    ],
  },
  {
    id: 'server-token-show',
    category: 'server',
    binary: 'lagrangian-server',
    title: '查看当前访问令牌（token show）',
    summary: '从本地加密凭据库读取并输出当前服务端 API 访问令牌。',
    when: '给新工作机配置 lagrangian-agent、配置 MCP 桥接或忘记登录令牌时使用。',
    command: `lagrangian-server token show`,
    flags: [
      { flag: '--home DIR', defaultVal: '系统默认目录', desc: '指定服务端运行主目录（需与运行中的服务一致）' },
      { flag: '--config FILE', defaultVal: '<home>/config.yaml', desc: '显式指定配置文件路径' },
    ],
  },
  {
    id: 'server-token-set',
    category: 'server',
    binary: 'lagrangian-server',
    title: '修改或重置访问令牌（token set）',
    summary: '手动指定新令牌或自动生成高强度随机令牌，并跨实例热生效（无需重启服务）。',
    when: '令牌疑似泄露、需要轮换凭据或统一自定义令牌时使用。',
    command: `# 自动生成高强度随机令牌：\nlagrangian-server token set --generate\n# 或显式设置新令牌：\nlagrangian-server token set "<新的访问令牌>"`,
    note: '轮换后需同步更新已部署的 lagrangian-agent 配置与外部客户端令牌。',
    flags: [
      { flag: '--generate', defaultVal: 'false', desc: '自动生成随机高强度令牌（lg_ 前缀）' },
      { flag: '[NEW_TOKEN]', defaultVal: '交互输入', desc: '位置参数直接传入新令牌；省略且未加 --generate 时进入交互输入' },
      { flag: '--home DIR', defaultVal: '系统默认目录', desc: '指定主目录' },
      { flag: '--config FILE', defaultVal: '<home>/config.yaml', desc: '显式指定配置文件路径' },
    ],
  },

  // --- lagrangian-agent ---
  {
    id: 'agent-once',
    category: 'agent',
    binary: 'lagrangian-agent',
    title: '单次同步测试（--once）',
    summary: '立即执行一次同步后退出：上报本机工作节点心跳、AI 对话线索与工作区 Git 仓库状态。',
    when: '新机器初次接入、排障连通性、或刚修改配置想立刻验证上报结果时使用。',
    command: `lagrangian-agent \\\n  --server ${origin.value}${tokenFlagSnippet.value} \\\n  --once`,
    note: '已绑定节点会自动拉取服务端保存的最新对话源与工作区目录配置，无需每次重复传参。',
    flags: [
      { flag: '--server URL', defaultVal: '$LAGRANGIAN_SERVER', desc: 'Lagrangian 服务端地址' },
      { flag: '--token TOKEN', defaultVal: '$LAGRANGIAN_TOKEN', desc: '服务端 Bearer 访问令牌' },
      { flag: '--config FILE', defaultVal: '空', desc: '从 YAML 配置文件加载 server_url、token、sources 等参数' },
      { flag: '--id ID', defaultVal: '按主机名生成', desc: '工作节点唯一标识（如 ws:my-macbook）' },
      { flag: '--name NAME', defaultVal: '本机主机名', desc: '在页面中显示的工作节点名称' },
      { flag: '--once', defaultVal: 'false', desc: '强制仅执行一次同步后退出（覆盖配置中的 interval）' },
    ],
  },
  {
    id: 'agent-daemon',
    category: 'agent',
    binary: 'lagrangian-agent',
    title: '后台周期守护同步（--interval）',
    summary: '按固定间隔持续同步本地 AI 对话与工作区仓库，并实时轮询执行页面下发的分支操作指令。',
    when: '开发机长期挂在后台运行（或交由 launchd / systemd 托管）时使用。',
    command: `lagrangian-agent \\\n  --config ~/.lagrangian/agent.yaml \\\n  --interval 1m \\\n  --repo-job-interval 5s`,
    flags: [
      { flag: '--config FILE', defaultVal: '空', desc: 'YAML 配置文件路径（推荐把 token 放在权限 600 的独立文件）' },
      { flag: '--interval DUR', defaultVal: '空（单次退出）', desc: '周期同步间隔（如 30s、1m、5m）' },
      { flag: '--repo-job-interval DUR', defaultVal: '3s', desc: '轮询服务端下发分支切换/新建指令的间隔' },
    ],
  },
  {
    id: 'agent-sources-repos',
    category: 'agent',
    binary: 'lagrangian-agent',
    title: '自定义对话源与仓库目录扫描',
    summary: '首次注册或覆盖本机 Codex / Antigravity 对话源目录、隐私脱敏规则及本地工作区 Git 根目录。',
    when: '对话目录不在默认路径、只想同步单一工具、或希望命令行直接声明扫描目录时使用。',
    command: `lagrangian-agent \\\n  --server ${origin.value}${tokenFlagSnippet.value} \\\n  --sources codex,antigravity \\\n  --workspace-roots "~/workspace" \\\n  --scan-depth 4 \\\n  --once`,
    flags: [
      { flag: '--sources LIST', defaultVal: '全部', desc: '仅注册指定对话源（codex / antigravity，逗号分隔）' },
      { flag: '--codex / --antigravity', defaultVal: 'true', desc: '对应对话源开关' },
      { flag: '--codex-dir / --antigravity-dir', defaultVal: '~/.codex / ~/.gemini/antigravity', desc: '自定义对话数据本地目录' },
      { flag: '--codex-redact / --antigravity-redact', defaultVal: 'false', desc: '是否对敏感凭据脱敏后再上报' },
      { flag: '--max-threads N', defaultVal: '60', desc: '每个对话源单次最大扫描条数（可用 --codex-max-threads 等单独覆盖）' },
      { flag: '--override-sources', defaultVal: 'false', desc: '用本次命令行参数强制覆盖服务端已保存的对话源配置' },
      { flag: '--workspace-roots LIST', defaultVal: '空', desc: '逗号分隔的本机工作区根目录（自动递归发现所有 Git 仓库）' },
      { flag: '--scan-depth N', defaultVal: '5', desc: '工作区目录递归扫描最大深度' },
      { flag: '--repos LIST', defaultVal: '空', desc: '显式指定参与跨机提交归并的本地 Git 仓库路径（逗号分隔）' },
    ],
  },
  {
    id: 'agent-worker',
    category: 'agent',
    binary: 'lagrangian-agent',
    title: '远端自动执行节点模式（--worker）',
    summary: '让本机作为自动执行 Worker，轮询认领服务端派发的任务并在隔离 git worktree 中调用本地 AI 工具完成编码。',
    when: '在「8. 自动执行引擎」注册了跨机执行器，需要工作机接单自动编码与验证时使用。',
    command: `lagrangian-agent \\\n  --config ~/.lagrangian/agent.yaml \\\n  --interval 1m \\\n  --worker \\\n  --worker-interval 15s`,
    flags: [
      { flag: '--worker', defaultVal: 'false', desc: '开启远端自主执行工作节点模式' },
      { flag: '--worker-interval DUR', defaultVal: '15s', desc: '轮询认领服务端自动执行任务的间隔' },
      { flag: '--runner-id ID', defaultVal: '空（认领全部）', desc: '仅认领指定执行器 ID 的任务' },
      { flag: '--worktree-dir DIR', defaultVal: '~/.lagrangian/worktrees', desc: '隔离 git worktree 根目录，避免污染日常开发目录' },
    ],
  },

  // --- lagrangian-mcp ---
  {
    id: 'mcp-remote',
    category: 'mcp',
    binary: 'lagrangian-mcp',
    title: 'MCP 跨机 stdio 桥接模式',
    summary: '将本地 IDE / AI 客户端的 stdio MCP 请求转发到远端 Lagrangian 服务端的 /mcp 接口。',
    when: '客户端仅支持 stdio MCP（不支持直接填 HTTP URL），且服务端部署在另一台主机时使用。',
    command: `lagrangian-mcp \\\n  --server ${origin.value}${tokenFlagSnippet.value}`,
    flags: [
      { flag: '--server URL', defaultVal: '$LAGRANGIAN_SERVER', desc: '设置后自动进入远端桥接模式' },
      { flag: '--token TOKEN', defaultVal: '$LAGRANGIAN_TOKEN', desc: 'MCP 客户端令牌或服务端访问令牌' },
    ],
  },
  {
    id: 'mcp-local',
    category: 'mcp',
    binary: 'lagrangian-mcp',
    title: 'MCP 本机直连模式',
    summary: '不经过 HTTP，直接以 stdio 方式挂载本机 Lagrangian SQLite 与配置供 AI 工具调用。',
    when: '单机模式下希望 Codex / Cursor / Claude Desktop 直接读写本机任务与知识库时使用。',
    command: `lagrangian-mcp\n# 指定非默认主目录：\nlagrangian-mcp --home ~/.lagrangian`,
    flags: [
      { flag: '--home DIR', defaultVal: '系统默认目录', desc: '本机直连模式下的 Lagrangian 主目录' },
      { flag: '--config FILE', defaultVal: '<home>/config.yaml', desc: '本机直连模式下的配置文件路径' },
    ],
  },

  // --- Common Ops ---
  {
    id: 'ops-health',
    category: 'ops',
    binary: '运维',
    title: '检查服务端存活与初始化状态',
    summary: '通过健康检查接口确认服务进程在线且已完成初始化（无需鉴权）。',
    when: '重启服务后验证状态、排查页面打不开或客户端同步报错时使用。',
    command: `curl -sf ${origin.value}/api/v1/health && echo ""`,
    flags: [],
  },
  {
    id: 'ops-backup',
    category: 'ops',
    binary: '运维',
    title: 'SQLite 在线热备份与完整性校验',
    summary: '使用 sqlite3 .backup 对 WAL 模式数据库做一致性快照，校验通过后压缩存档（无需停服）。',
    when: '做大批量数据迁移、版本升级前或配置定时备份任务时使用。',
    command: `TS=$(date +%Y%m%d-%H%M%S)\nTMP="/tmp/lagrangian-\${TS}.sqlite"\nsqlite3 "${resolvedDbPath.value}" ".timeout 10000" ".backup '\${TMP}'"\nsqlite3 "\${TMP}" "PRAGMA integrity_check;"\nrm -f "\${TMP}-wal" "\${TMP}-shm"\ngzip -c "\${TMP}" > "./lagrangian-\${TS}.sqlite.gz" && rm -f "\${TMP}"`,
    note: '不要直接 cp 正在写入的 .sqlite 文件，WAL 模式下直接拷贝可能导致快照损坏。',
    flags: [],
  },
  {
    id: 'ops-restore',
    category: 'ops',
    binary: '运维',
    title: '从压缩快照恢复数据库',
    summary: '停服后清理旧 WAL/SHM 残余文件，将已验证的 .sqlite.gz 解压回原数据库路径并重启。',
    when: '误删重要数据或需要回滚到历史快照时使用。',
    command: `# 1. 先停止 lagrangian-server 进程\n# 2. 清理旧 WAL 残余并恢复快照：\nrm -f "${resolvedDbPath.value}-wal" "${resolvedDbPath.value}-shm"\ngunzip -c "./lagrangian-YYYYMMDD-HHMMSS.sqlite.gz" > "${resolvedDbPath.value}"\nsqlite3 "${resolvedDbPath.value}" "PRAGMA integrity_check;"\n# 3. 重新启动 lagrangian-server`,
    flags: [],
  },
  {
    id: 'ops-launchd',
    category: 'ops',
    binary: '运维',
    title: 'macOS launchd 守护进程查看与重启',
    summary: '查看已安装的 Lagrangian 后台守护进程状态，或无损重启服务端/客户端。',
    when: '在 macOS 上通过 LaunchAgents 托管 lagrangian-server 或 lagrangian-agent 时使用。',
    command: `# 查看运行状态与 PID：\nlaunchctl list | grep lagrangian\n# 平滑重启服务端：\nlaunchctl kickstart -k "gui/$(id -u)/dev.lagrangian.server"\n# 平滑重启本机同步代理：\nlaunchctl kickstart -k "gui/$(id -u)/dev.lagrangian.agent"`,
    flags: [],
  },
])

const filteredCommands = computed(() => {
  const q = query.value.trim().toLowerCase()
  return commands.value.filter((item) => {
    if (activeCategory.value === 'env') return false
    if (activeCategory.value !== 'all' && item.category !== activeCategory.value) return false
    if (!q) return true
    const haystack = [
      item.binary,
      item.title,
      item.summary,
      item.when,
      item.command,
      item.note || '',
      ...item.flags.map((f) => `${f.flag} ${f.desc}`),
    ]
      .join(' ')
      .toLowerCase()
    return haystack.includes(q)
  })
})

const filteredEnvVars = computed(() => {
  if (activeCategory.value !== 'all' && activeCategory.value !== 'env') return []
  const q = query.value.trim().toLowerCase()
  if (!q) return ENV_VARS
  return ENV_VARS.filter((v) =>
    `${v.name} ${v.scope} ${v.desc}`.toLowerCase().includes(q),
  )
})

async function copyCommand(id: string, text: string) {
  errMsg.value = ''
  let ok = false
  // 优先走标准 Clipboard API；局域网 HTTP 等非安全上下文下自动降级为隐藏 textarea + execCommand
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
    copiedId.value = id
    toastMsg.value = '命令已复制到剪贴板。'
    window.setTimeout(() => {
      // 仅当仍停留在同一条目时复位，防止快速连续复制多条命令时旧定时器误清当前高亮
      if (copiedId.value === id) copiedId.value = ''
    }, 1800)
  } else {
    errMsg.value = '浏览器拦截了剪贴板权限，请手动选中复制。'
  }
}
</script>

<template>
  <div class="stack" style="gap: 14px">
    <FloatingToast
      :notice="toastMsg"
      :error="errMsg"
      @clear-notice="toastMsg = ''"
      @clear-error="errMsg = ''"
    />

    <!-- Search & Category Filter -->
    <div class="sub-card stack" style="gap: 10px">
      <div class="row" style="gap: 10px; flex-wrap: wrap; align-items: center">
        <input
          v-model="query"
          placeholder="搜索命令、参数或场景（如 token / worker / 备份 / launchctl / --once）…"
          style="flex: 1; min-width: 220px"
        />
        <span class="muted" style="font-size: 12px">
          当前示例已自动代入地址 <code>{{ origin }}</code>
        </span>
      </div>
      <div class="cat-bar">
        <button
          v-for="cat in CATEGORIES"
          :key="cat.key"
          type="button"
          class="cat-pill"
          :class="{ active: activeCategory === cat.key }"
          @click="activeCategory = cat.key"
        >
          {{ cat.label }}
        </button>
      </div>
    </div>

    <!-- Command Cards -->
    <div v-if="filteredCommands.length > 0" class="stack" style="gap: 12px">
      <div v-for="item in filteredCommands" :key="item.id" class="sub-card stack cmd-card" style="gap: 10px">
        <div class="row" style="justify-content: space-between; align-items: flex-start; gap: 10px; flex-wrap: wrap">
          <div class="stack" style="gap: 3px; flex: 1; min-width: 220px">
            <div class="row" style="gap: 8px; flex-wrap: wrap; align-items: center">
              <span class="badge bin-badge" :class="`bin-${item.category}`">{{ item.binary }}</span>
              <strong style="font-size: 14px">{{ item.title }}</strong>
            </div>
            <span style="font-size: 13px; color: var(--text-primary)">{{ item.summary }}</span>
            <span class="muted" style="font-size: 12px">适用场景：{{ item.when }}</span>
          </div>
          <button
            type="button"
            class="copy-btn"
            @click="copyCommand(item.id, item.command)"
          >
            {{ copiedId === item.id ? '已复制' : '复制命令' }}
          </button>
        </div>

        <pre class="code-box cmd-code">{{ item.command }}</pre>

        <div v-if="item.note" class="cmd-note">
          提示：{{ item.note }}
        </div>

        <details v-if="item.flags.length > 0" class="lg-disclosure">
          <summary>查看参数明细（{{ item.flags.length }} 项）</summary>
          <div class="lg-disclosure-body" style="padding: 8px 10px">
            <table class="flag-table">
              <thead>
                <tr>
                  <th>参数</th>
                  <th>默认值</th>
                  <th>说明</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="f in item.flags" :key="f.flag">
                  <td><code>{{ f.flag }}</code></td>
                  <td class="muted">{{ f.defaultVal }}</td>
                  <td>{{ f.desc }}</td>
                </tr>
              </tbody>
            </table>
          </div>
        </details>
      </div>
    </div>

    <!-- Environment Variables -->
    <div v-if="filteredEnvVars.length > 0" class="sub-card stack" style="gap: 10px">
      <div class="row" style="justify-content: space-between; align-items: center">
        <strong>全局环境变量（{{ filteredEnvVars.length }}）</strong>
        <span class="muted" style="font-size: 12px">命令行参数优先级高于环境变量</span>
      </div>
      <table class="flag-table">
        <thead>
          <tr>
            <th>变量名</th>
            <th>适用程序</th>
            <th>作用说明</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="v in filteredEnvVars" :key="v.name">
            <td><code>{{ v.name }}</code></td>
            <td class="muted">{{ v.scope }}</td>
            <td>{{ v.desc }}</td>
          </tr>
        </tbody>
      </table>
    </div>

    <!-- Empty State -->
    <div v-if="filteredCommands.length === 0 && filteredEnvVars.length === 0" class="sub-card muted" style="text-align: center; padding: 24px">
      未找到与「{{ query }}」匹配的命令或参数。
    </div>
  </div>
</template>

<style scoped>
.sub-card {
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
  border-radius: 10px;
  padding: 14px 16px;
}
.cat-bar {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}
.cat-pill {
  padding: 5px 12px;
  font-size: 12.5px;
  border-radius: 999px;
  background: var(--bg-elevated);
  color: var(--text-secondary);
  border: 1px solid var(--hairline);
}
.cat-pill:hover {
  background: var(--bg-hover);
  color: var(--text-primary);
}
.cat-pill.active,
.cat-pill.active:hover {
  background: var(--accent-primary);
  color: var(--accent-primary-ink);
  border-color: transparent;
  font-weight: 600;
}
.bin-badge {
  font-family: var(--font-mono);
  font-size: 11.5px;
  font-weight: 600;
}
.bin-server {
  color: var(--accent-primary);
  background: var(--bg-active);
}
.bin-agent {
  color: var(--accent-emerald);
  background: var(--ok-bg);
}
.bin-mcp {
  color: var(--accent-violet);
  background: var(--bg-subtle);
}
.bin-ops {
  color: var(--accent-amber);
  background: var(--warn-bg);
}
.copy-btn {
  padding: 5px 11px;
  font-size: 12px;
  white-space: nowrap;
  color: var(--text-primary);
}
.cmd-code {
  margin: 0;
  padding: 10px 12px;
  border-radius: var(--radius);
  background: var(--bg-code);
  color: var(--text-code);
  border: 1px solid var(--hairline);
  font-family: var(--font-mono);
  font-size: 12.5px;
  line-height: 1.6;
  overflow-x: auto;
  white-space: pre;
}
.cmd-note {
  font-size: 12px;
  color: var(--text-primary);
  padding: 7px 11px;
  border-radius: 6px;
  background: var(--warn-bg);
  border-left: 3px solid var(--accent-amber);
}
.flag-table {
  width: 100%;
  border-collapse: collapse;
  font-size: 12.5px;
  color: var(--text-primary);
}
.flag-table th,
.flag-table td {
  text-align: left;
  padding: 6px 8px;
  border-bottom: 1px solid var(--hairline);
  vertical-align: top;
}
.flag-table td code {
  color: var(--text-code);
  background: var(--code-inline-bg);
  padding: 1px 5px;
  border-radius: 4px;
}
.flag-table th {
  font-size: 11.5px;
  color: var(--text-secondary);
  font-weight: 600;
}
.flag-table tr:last-child td {
  border-bottom: none;
}
</style>
