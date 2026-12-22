<script setup lang="ts">
/**
 * TextAttachmentPreview — 文本/配置/日志/Diff 附件语法高亮预览组件
 *
 * 契约边界：
 * - Props：`attachment` 目标附件元信息（内部监听变更并自动中止旧请求、拉取新内容）。
 * - Emits：无（预览截断提示、自动换行切换与剪贴板复制均在组件内闭环）。
 * - 性能保护：单次预览硬性限制 512KB / 5000 行，通过 ReadableStream 流式截断 + 空字节二进制嗅探避免大文件或二进制文件卡死页面。
 */
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { attachmentAccessURL } from '../api/client'
import type { Attachment } from '../types/models'

const MAX_PREVIEW_BYTES = 512 * 1024
const MAX_PREVIEW_LINES = 5000

interface CachedTextEntry {
  text: string
  truncated: boolean
  isBinary: boolean
  loadedBytes: number
}

// 模块级按附件 ID 缓存已解码与截断的预览结果，重复打开同一附件免于再次拉取与高亮解析
const textCache = new Map<string, CachedTextEntry>()

const props = defineProps<{
  attachment: Attachment
}>()

const loading = ref(false)
const loadError = ref('')
const rawText = ref('')
const truncated = ref(false)
const isBinary = ref(false)
const loadedBytes = ref(0)
const wrapLines = ref(false)
const copied = ref(false)

let activeController: AbortController | null = null
let copyTimer: ReturnType<typeof setTimeout> | null = null

type TextLang = 'yaml' | 'json' | 'ini' | 'shell' | 'diff' | 'log' | 'plain'

function detectLang(att: Attachment): TextLang {
  const fn = (att.filename || '').toLowerCase()
  const mt = (att.mime_type || '').toLowerCase()
  if (fn.endsWith('.yaml') || fn.endsWith('.yml') || mt.includes('yaml')) return 'yaml'
  if (fn.endsWith('.json') || mt.includes('json')) return 'json'
  if (/\.(toml|ini|conf|cfg|env|properties)$/i.test(fn)) return 'ini'
  if (/\.(sh|bash|zsh)$/i.test(fn)) return 'shell'
  if (/\.(diff|patch)$/i.test(fn)) return 'diff'
  if (fn.endsWith('.log')) return 'log'
  return 'plain'
}

const lang = computed<TextLang>(() => detectLang(props.attachment))

const langLabel = computed(() => {
  const map: Record<TextLang, string> = {
    yaml: 'YAML',
    json: 'JSON',
    ini: '配置',
    shell: 'Shell',
    diff: 'Diff',
    log: '日志',
    plain: '纯文本',
  }
  return map[lang.value]
})

function escapeHtml(input: string): string {
  return input
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;')
}

// 逐字符扫描分离 YAML/配置行尾注释：忽略单双引号包裹内的 `#`，并要求 `#` 前置空白避免误切 URL 锚点或色值
function splitInlineComment(raw: string): { value: string; comment: string } {
  let inSingle = false
  let inDouble = false
  for (let i = 0; i < raw.length; i++) {
    const ch = raw[i]
    if (ch === "'" && !inDouble) {
      inSingle = !inSingle
    } else if (ch === '"' && !inSingle && raw[i - 1] !== '\\') {
      inDouble = !inDouble
    } else if (ch === '#' && !inSingle && !inDouble && (i === 0 || /\s/.test(raw[i - 1]))) {
      return { value: raw.slice(0, i), comment: raw.slice(i) }
    }
  }
  return { value: raw, comment: '' }
}

function highlightYamlScalar(raw: string): string {
  const { value, comment } = splitInlineComment(raw)
  const lead = value.match(/^\s*/)?.[0] || ''
  const trimmed = value.slice(lead.length)
  const trail = trimmed.match(/\s*$/)?.[0] || ''
  const core = trimmed.slice(0, trimmed.length - trail.length)

  let renderedCore = escapeHtml(core)
  if (!core) {
    renderedCore = ''
  } else if (/^[|>][+-]?\d*$/.test(core)) {
    renderedCore = `<span class="tok-punct">${escapeHtml(core)}</span>`
  } else if (/^[&*][A-Za-z0-9_.-]+$/.test(core)) {
    renderedCore = `<span class="tok-anchor">${escapeHtml(core)}</span>`
  } else if (
    (core.startsWith('"') && core.endsWith('"') && core.length >= 2) ||
    (core.startsWith("'") && core.endsWith("'") && core.length >= 2)
  ) {
    renderedCore = `<span class="tok-str">${escapeHtml(core)}</span>`
  } else if (/^(true|false|yes|no|on|off|null|~)$/i.test(core)) {
    renderedCore = `<span class="tok-bool">${escapeHtml(core)}</span>`
  } else if (/^[+-]?(\d+(\.\d+)?([eE][+-]?\d+)?|0x[0-9a-fA-F]+)$/.test(core)) {
    renderedCore = `<span class="tok-num">${escapeHtml(core)}</span>`
  } else if (/^(\[\]|\{\})$/.test(core)) {
    renderedCore = `<span class="tok-punct">${escapeHtml(core)}</span>`
  } else {
    renderedCore = `<span class="tok-val">${escapeHtml(core)}</span>`
  }

  const renderedComment = comment ? `<span class="tok-comment">${escapeHtml(comment)}</span>` : ''
  return `${escapeHtml(lead)}${renderedCore}${escapeHtml(trail)}${renderedComment}`
}

function highlightYamlLines(lines: string[]): string[] {
  const out: string[] = []
  // 追踪 YAML 块标量（| / >）的起始缩进，块内缩进更深的行统一按字符串着色，避免正文冒号或 # 被误解析为键值/注释
  let blockScalarIndent: number | null = null

  for (const line of lines) {
    const indent = line.match(/^(\s*)/)?.[1].length ?? 0
    const trimmed = line.trim()

    if (blockScalarIndent !== null) {
      if (trimmed === '' || indent > blockScalarIndent) {
        out.push(`<span class="tok-str">${escapeHtml(line)}</span>`)
        continue
      }
      blockScalarIndent = null
    }

    if (trimmed === '') {
      out.push('')
      continue
    }
    if (/^(---|\.\.\.)(\s+#.*)?$/.test(trimmed)) {
      out.push(`<span class="tok-doc">${escapeHtml(line)}</span>`)
      continue
    }
    if (trimmed.startsWith('#')) {
      out.push(`<span class="tok-comment">${escapeHtml(line)}</span>`)
      continue
    }

    // Match mapping line: optional leading spaces, optional "- ", key, ":", optional value
    const kvMatch = line.match(/^(\s*)(-\s+)?([^:#\s][^:#\n]*?)(\s*:)(\s.*)?$/)
    if (kvMatch) {
      const [, sp, dash = '', key, colon, rest = ''] = kvMatch
      const dashHtml = dash ? `<span class="tok-punct">${escapeHtml(dash)}</span>` : ''
      const valTrimmed = splitInlineComment(rest).value.trim()
      if (/^[|>][+-]?\d*$/.test(valTrimmed)) {
        blockScalarIndent = indent + (dash ? dash.length : 0)
      }
      out.push(
        `${escapeHtml(sp)}${dashHtml}<span class="tok-key">${escapeHtml(key)}</span><span class="tok-punct">${escapeHtml(colon)}</span>${highlightYamlScalar(rest)}`,
      )
      continue
    }

    // Match sequence item line: "  - item"
    const listMatch = line.match(/^(\s*)(-\s+)(.*)$/)
    if (listMatch) {
      const [, sp, dash, rest] = listMatch
      const valTrimmed = splitInlineComment(rest).value.trim()
      if (/^[|>][+-]?\d*$/.test(valTrimmed)) {
        blockScalarIndent = indent + dash.length
      }
      out.push(
        `${escapeHtml(sp)}<span class="tok-punct">${escapeHtml(dash)}</span>${highlightYamlScalar(rest)}`,
      )
      continue
    }

    out.push(highlightYamlScalar(line))
  }

  return out
}

function highlightJsonLine(line: string): string {
  // Tokenize JSON primitives cleanly after escaping each piece individually
  const tokenRe = /"(?:\\.|[^"\\])*"(?=\s*:)|"(?:\\.|[^"\\])*"|\b(?:true|false|null)\b|-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?|[{}[\],:]/g
  let result = ''
  let lastIndex = 0
  let match: RegExpExecArray | null
  while ((match = tokenRe.exec(line)) !== null) {
    if (match.index > lastIndex) {
      result += escapeHtml(line.slice(lastIndex, match.index))
    }
    const tok = match[0]
    const esc = escapeHtml(tok)
    if (tok.startsWith('"')) {
      const after = line.slice(match.index + tok.length)
      if (/^\s*:/.test(after)) {
        result += `<span class="tok-key">${esc}</span>`
      } else {
        result += `<span class="tok-str">${esc}</span>`
      }
    } else if (/^(true|false|null)$/.test(tok)) {
      result += `<span class="tok-bool">${esc}</span>`
    } else if (/^[{}[\],:]$/.test(tok)) {
      result += `<span class="tok-punct">${esc}</span>`
    } else {
      result += `<span class="tok-num">${esc}</span>`
    }
    lastIndex = match.index + tok.length
  }
  if (lastIndex < line.length) {
    result += escapeHtml(line.slice(lastIndex))
  }
  return result
}

function highlightIniLine(line: string): string {
  const trimmed = line.trim()
  if (!trimmed) return ''
  if (trimmed.startsWith('#') || trimmed.startsWith(';')) {
    return `<span class="tok-comment">${escapeHtml(line)}</span>`
  }
  if (/^\[.+\]$/.test(trimmed)) {
    return `<span class="tok-doc">${escapeHtml(line)}</span>`
  }
  const kv = line.match(/^(\s*)([^=\s#;][^=]*)(\s*=\s*)(.*)$/)
  if (kv) {
    const [, sp, key, eq, val] = kv
    return `${escapeHtml(sp)}<span class="tok-key">${escapeHtml(key)}</span><span class="tok-punct">${escapeHtml(eq)}</span>${highlightYamlScalar(val)}`
  }
  return escapeHtml(line)
}

function highlightShellLine(line: string): string {
  const trimmed = line.trim()
  if (!trimmed) return ''
  if (trimmed.startsWith('#')) {
    return `<span class="tok-comment">${escapeHtml(line)}</span>`
  }
  const assign = line.match(/^(\s*)(export\s+)?([A-Za-z_][A-Za-z0-9_]*)(=)(.*)$/)
  if (assign) {
    const [, sp, exp = '', name, eq, val] = assign
    const expHtml = exp ? `<span class="tok-bool">${escapeHtml(exp)}</span>` : ''
    return `${escapeHtml(sp)}${expHtml}<span class="tok-key">${escapeHtml(name)}</span><span class="tok-punct">${escapeHtml(eq)}</span><span class="tok-str">${escapeHtml(val)}</span>`
  }
  return escapeHtml(line)
}

function highlightDiffLine(line: string): string {
  if (line.startsWith('@@')) return `<span class="tok-doc">${escapeHtml(line)}</span>`
  if (line.startsWith('+++') || line.startsWith('---')) {
    return `<span class="tok-key">${escapeHtml(line)}</span>`
  }
  if (line.startsWith('+')) return `<span class="tok-diff-add">${escapeHtml(line)}</span>`
  if (line.startsWith('-')) return `<span class="tok-diff-del">${escapeHtml(line)}</span>`
  return escapeHtml(line)
}

function highlightLogLine(line: string): string {
  const esc = escapeHtml(line)
  if (/\b(ERROR|FATAL|PANIC|CRITICAL|EXCEPTION)\b/i.test(line)) {
    return `<span class="tok-diff-del">${esc}</span>`
  }
  if (/\b(WARN|WARNING)\b/i.test(line)) {
    return `<span class="tok-num">${esc}</span>`
  }
  return esc
}

const highlightedLines = computed<string[]>(() => {
  if (!rawText.value) return []
  const lines = rawText.value.split('\n')
  switch (lang.value) {
    case 'yaml':
      return highlightYamlLines(lines)
    case 'json':
      return lines.map(highlightJsonLine)
    case 'ini':
      return lines.map(highlightIniLine)
    case 'shell':
      return lines.map(highlightShellLine)
    case 'diff':
      return lines.map(highlightDiffLine)
    case 'log':
      return lines.map(highlightLogLine)
    default:
      return lines.map(escapeHtml)
  }
})

function formatBytes(n: number): string {
  if (!Number.isFinite(n) || n <= 0) return '0 B'
  if (n < 1024) return `${n} B`
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`
  return `${(n / (1024 * 1024)).toFixed(2)} MB`
}

async function copyContent() {
  if (!rawText.value) return
  let ok = false
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(rawText.value)
      ok = true
    }
  } catch {
    ok = false
  }
  if (!ok) {
    const ta = document.createElement('textarea')
    ta.value = rawText.value
    ta.style.position = 'fixed'
    ta.style.opacity = '0'
    ta.style.pointerEvents = 'none'
    document.body.appendChild(ta)
    ta.select()
    try {
      ok = document.execCommand('copy')
    } finally {
      document.body.removeChild(ta)
    }
  }
  if (ok) {
    copied.value = true
    if (copyTimer) clearTimeout(copyTimer)
    copyTimer = setTimeout(() => {
      copied.value = false
    }, 1800)
  }
}

async function loadAttachment(att: Attachment) {
  // 切换附件时先中止前一个在途请求，防止慢响应覆盖当前选中附件的内容
  if (activeController) {
    activeController.abort()
    activeController = null
  }
  loadError.value = ''
  copied.value = false
  if (!att?.id || !att.download_url) return

  const cached = textCache.get(att.id)
  if (cached) {
    rawText.value = cached.text
    truncated.value = cached.truncated
    isBinary.value = cached.isBinary
    loadedBytes.value = cached.loadedBytes
    return
  }

  loading.value = true
  rawText.value = ''
  truncated.value = false
  isBinary.value = false
  loadedBytes.value = 0

  const controller = new AbortController()
  activeController = controller

  try {
    const resp = await fetch(attachmentAccessURL(att.download_url), {
      signal: controller.signal,
    })
    if (!resp.ok) {
      throw new Error(`HTTP ${resp.status}`)
    }

    let isTrunc = false
    let decoded = ''
    let totalRead = 0

    // 优先使用 ReadableStream 按块流式读取：达到 MAX_PREVIEW_BYTES 上限后立即 cancel 响应流，避免将数十 MB 日志完整下载进内存
    if (resp.body?.getReader) {
      const reader = resp.body.getReader()
      const chunks: Uint8Array[] = []
      while (true) {
        const { done, value } = await reader.read()
        if (done) break
        if (!value) continue
        if (totalRead + value.byteLength > MAX_PREVIEW_BYTES) {
          const remain = Math.max(0, MAX_PREVIEW_BYTES - totalRead)
          if (remain > 0) {
            chunks.push(value.subarray(0, remain))
            totalRead += remain
          }
          isTrunc = true
          await reader.cancel().catch(() => {})
          break
        }
        chunks.push(value)
        totalRead += value.byteLength
      }
      const merged = new Uint8Array(totalRead)
      let offset = 0
      for (const c of chunks) {
        merged.set(c, offset)
        offset += c.byteLength
      }
      decoded = new TextDecoder('utf-8', { fatal: false }).decode(merged)
    } else {
      const full = await resp.text()
      totalRead = new TextEncoder().encode(full).byteLength
      if (totalRead > MAX_PREVIEW_BYTES) {
        decoded = full.slice(0, MAX_PREVIEW_BYTES)
        isTrunc = true
      } else {
        decoded = full
      }
    }

    if (controller.signal.aborted) return

    // 以 NUL 字符嗅探二进制内容，避免将误标 MIME 的二进制附件渲染成乱码
    const binary = decoded.includes('\u0000')
    let normalized = decoded.replace(/\r\n?/g, '\n')
    if (!binary) {
      const split = normalized.split('\n')
      if (split.length > MAX_PREVIEW_LINES) {
        normalized = split.slice(0, MAX_PREVIEW_LINES).join('\n')
        isTrunc = true
      }
    }

    const entry: CachedTextEntry = {
      text: binary ? '' : normalized,
      truncated: isTrunc,
      isBinary: binary,
      loadedBytes: totalRead,
    }
    textCache.set(att.id, entry)
    rawText.value = entry.text
    truncated.value = entry.truncated
    isBinary.value = entry.isBinary
    loadedBytes.value = entry.loadedBytes
  } catch (err) {
    if (controller.signal.aborted) return
    loadError.value = err instanceof Error ? err.message : '加载附件失败'
  } finally {
    if (activeController === controller) {
      activeController = null
    }
    loading.value = false
  }
}

watch(
  () => props.attachment,
  (att) => {
    void loadAttachment(att)
  },
  { immediate: true },
)

onBeforeUnmount(() => {
  if (activeController) {
    activeController.abort()
    activeController = null
  }
  if (copyTimer) {
    clearTimeout(copyTimer)
    copyTimer = null
  }
})
</script>

<template>
  <div class="text-att-preview">
    <div class="text-att-toolbar">
      <div class="text-att-meta">
        <span class="badge">{{ langLabel }}</span>
        <span v-if="!loading && !loadError && !isBinary" class="muted">
          {{ highlightedLines.length }} 行
        </span>
        <span v-if="attachment.size_bytes > 0" class="muted">
          · {{ formatBytes(attachment.size_bytes) }}
        </span>
      </div>
      <div class="text-att-actions">
        <button
          v-if="!loading && !loadError && !isBinary"
          type="button"
          class="ghost text-att-btn"
          :class="{ 'is-active': wrapLines }"
          @click="wrapLines = !wrapLines"
        >
          {{ wrapLines ? '取消换行' : '自动换行' }}
        </button>
        <button
          v-if="!loading && !loadError && !isBinary && rawText"
          type="button"
          class="ghost text-att-btn"
          @click="copyContent"
        >
          {{ copied ? '已复制' : '复制内容' }}
        </button>
      </div>
    </div>

    <div v-if="truncated" class="text-att-banner">
      文件较大，当前仅预览前 {{ formatBytes(loadedBytes) }} / {{ highlightedLines.length }} 行；查看完整内容请点击右上角「下载」。
    </div>

    <div v-if="loading" class="text-att-state muted">正在加载文件内容…</div>
    <div v-else-if="loadError" class="text-att-state text-att-error">
      加载失败：{{ loadError }}
    </div>
    <div v-else-if="isBinary" class="text-att-state muted">
      该文件包含二进制内容，无法以文本预览，请点击右上角「下载」查看。
    </div>
    <div v-else-if="!rawText" class="text-att-state muted">（空文件）</div>
    <div v-else class="text-att-scroll" :class="{ 'is-wrap': wrapLines }">
      <div class="text-att-code" role="region" :aria-label="attachment.filename">
        <div
          v-for="(html, idx) in highlightedLines"
          :key="idx"
          class="text-att-line"
        >
          <span class="text-att-ln">{{ idx + 1 }}</span>
          <span class="text-att-src" v-html="html || '&nbsp;'" />
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.text-att-preview {
  width: 100%;
  height: 100%;
  min-height: 0;
  display: flex;
  flex-direction: column;
  background: var(--bg-code);
  color: var(--text-code);
}

.text-att-toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  flex-wrap: wrap;
  padding: 8px 14px;
  background: var(--bg-elevated);
  border-bottom: 1px solid var(--hairline);
  font-size: 12px;
}

.text-att-meta,
.text-att-actions {
  display: flex;
  align-items: center;
  gap: 8px;
}

.text-att-btn {
  padding: 3px 10px;
  font-size: 12px;
}

.text-att-btn.is-active {
  background: var(--bg-active);
  color: var(--accent-primary);
  border-color: var(--accent-primary);
}

.text-att-banner {
  padding: 8px 14px;
  background: var(--warn-bg);
  color: var(--warn-text);
  border-bottom: 1px solid var(--hairline);
  font-size: 12px;
}

.text-att-state {
  flex: 1;
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 28px 16px;
  font-size: 13px;
}

.text-att-error {
  color: var(--accent-rose);
}

.text-att-scroll {
  flex: 1;
  min-height: 0;
  overflow: auto;
  padding: 12px 0;
  font-family: var(--font-mono);
  font-size: 12.5px;
  line-height: 1.62;
}

.text-att-code {
  display: table;
  width: 100%;
  border-collapse: collapse;
}

.text-att-line {
  display: table-row;
}

.text-att-line:hover {
  background: var(--bg-subtle);
}

.text-att-ln {
  display: table-cell;
  width: 1%;
  min-width: 48px;
  padding: 0 12px 0 14px;
  text-align: right;
  vertical-align: top;
  user-select: none;
  color: var(--text-muted);
  border-right: 1px solid var(--hairline);
  white-space: nowrap;
}

.text-att-src {
  display: table-cell;
  padding: 0 16px 0 14px;
  white-space: pre;
  tab-size: 2;
  color: var(--text-primary);
}

.text-att-scroll.is-wrap .text-att-src {
  white-space: pre-wrap;
  overflow-wrap: anywhere;
  word-break: break-word;
}

.text-att-src :deep(.tok-comment) {
  color: var(--text-muted);
  font-style: italic;
}

.text-att-src :deep(.tok-doc) {
  color: var(--accent-violet);
  font-weight: 600;
}

.text-att-src :deep(.tok-key) {
  color: var(--accent-cyan);
}

.text-att-src :deep(.tok-punct) {
  color: var(--text-secondary);
}

.text-att-src :deep(.tok-str) {
  color: var(--accent-emerald);
}

.text-att-src :deep(.tok-num) {
  color: var(--accent-amber);
}

.text-att-src :deep(.tok-bool) {
  color: var(--accent-violet);
  font-weight: 500;
}

.text-att-src :deep(.tok-anchor) {
  color: var(--accent-amber);
  font-weight: 500;
}

.text-att-src :deep(.tok-val) {
  color: var(--text-primary);
}

.text-att-src :deep(.tok-diff-add) {
  color: var(--accent-emerald);
}

.text-att-src :deep(.tok-diff-del) {
  color: var(--accent-rose);
}
</style>
