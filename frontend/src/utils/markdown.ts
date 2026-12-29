/**
 * Markdown 解析、Frontmatter 提取、双向链接（WikiLink）解析与 XSS 安全净化工具。
 *
 * 安全边界：
 * - 所有经 `marked` 生成的 HTML 必须经过 `DOMPurify.sanitize` 净化后方可交给 `v-html` 渲染；
 * - 外部 `http(s)` 链接统一附加 `target="_blank" rel="noopener noreferrer"`；
 * - 通用富文本场景（`renderSafeMarkdown`）中会中和相对/本地文件路径链接，防止点击后破坏 SPA 路由并回退到星轨页。
 */
import DOMPurify from 'dompurify'
import { marked } from 'marked'
import type { KnowledgeDoc } from '../types/models'

export interface FrontmatterField {
  key: string
  value: string | string[]
  block?: string
}

export interface TocItem {
  id: string
  level: number
  text: string
}

export interface RenderedMarkdown {
  frontmatter: FrontmatterField[]
  html: string
  toc: TocItem[]
}

function stripExt(p: string): string {
  return p.replace(/\.(markdown|md|txt|html|htm)$/i, '')
}

function baseName(p: string): string {
  const idx = p.lastIndexOf('/')
  return idx >= 0 ? p.slice(idx + 1) : p
}

function dirName(p: string): string {
  const idx = p.lastIndexOf('/')
  return idx >= 0 ? p.slice(0, idx) : ''
}

function normalizePosix(p: string): string {
  const parts = p.split('/')
  const stack: string[] = []
  for (const part of parts) {
    if (!part || part === '.') continue
    if (part === '..') {
      stack.pop()
    } else {
      stack.push(part)
    }
  }
  return stack.join('/')
}

function topGroup(p: string): string {
  const idx = p.indexOf('/')
  return idx > 0 ? p.slice(0, idx) : ''
}

/**
 * 解析文档头部 `---` 包裹的 YAML Frontmatter 块并返回结构化字段与剩余正文。
 * 兼容标量值、行内数组 `[a, b]`、简单短横线列表及嵌套/多行缩进块（保留于 `block` 供展示）。
 */
export function parseFrontmatter(raw: string): {
  fields: FrontmatterField[]
  body: string
} {
  const normalized = raw.replace(/\r\n/g, '\n')
  if (!normalized.startsWith('---\n')) {
    return { fields: [], body: normalized }
  }
  const endIdx = normalized.indexOf('\n---', 4)
  if (endIdx < 0) {
    return { fields: [], body: normalized }
  }
  const afterClose = normalized.slice(endIdx + 4)
  if (afterClose.length > 0 && afterClose[0] !== '\n') {
    return { fields: [], body: normalized }
  }

  const yamlBlock = normalized.slice(4, endIdx)
  const body = afterClose.startsWith('\n') ? afterClose.slice(1) : afterClose
  const fields: FrontmatterField[] = []
  const lines = yamlBlock.split('\n')

  for (let i = 0; i < lines.length; i++) {
    const line = lines[i]
    if (!line.trim() || line.trim().startsWith('#')) continue
    const m = line.match(/^([A-Za-z0-9_\-\u4e00-\u9fff]+)\s*:\s*(.*)$/)
    if (!m) continue
    const key = m[1].trim()
    const rest = m[2].trim()

    if (rest.startsWith('[') && rest.endsWith(']')) {
      const inner = rest.slice(1, -1).trim()
      const arr = inner
        ? inner
            .split(',')
            .map((s) => s.trim().replace(/^["']|["']$/g, ''))
            .filter(Boolean)
        : []
      fields.push({ key, value: arr })
      continue
    }

    if (rest === '') {
      const rawBlock: string[] = []
      while (i + 1 < lines.length) {
        const nextLine = lines[i + 1]
        if (nextLine.trim() === '') {
          rawBlock.push(nextLine)
          i++
          continue
        }
        if (/^\s+/.test(nextLine)) {
          rawBlock.push(nextLine)
          i++
          continue
        }
        break
      }
      while (rawBlock.length > 0 && rawBlock[rawBlock.length - 1].trim() === '') {
        rawBlock.pop()
      }
      const nonEmpty = rawBlock.filter((l) => l.trim() !== '' && !l.trim().startsWith('#'))
      if (nonEmpty.length === 0) {
        fields.push({ key, value: '' })
        continue
      }
      const minIndent = nonEmpty.reduce((min, l) => {
        const ind = l.match(/^(\s*)/)?.[1].length ?? 0
        return Math.min(min, ind)
      }, Infinity)
      const dedented = rawBlock.map((l) => (l.length >= minIndent ? l.slice(minIndent) : l.trimStart()))
      const isSimpleScalarList = nonEmpty.every((l) => {
        const trimmed = l.slice(minIndent)
        if (!/^-\s+/.test(trimmed)) return false
        const itemBody = trimmed.replace(/^-\s+/, '').trim()
        return !/^[A-Za-z0-9_\-]+\s*:(\s|$)/.test(itemBody)
      })
      if (isSimpleScalarList) {
        const items = nonEmpty.map((l) =>
          l.slice(minIndent).replace(/^-\s+/, '').trim().replace(/^["']|["']$/g, ''),
        )
        fields.push({ key, value: items })
      } else {
        fields.push({ key, value: '', block: dedented.join('\n') })
      }
      continue
    }

    fields.push({ key, value: rest.replace(/^["']|["']$/g, '') })
  }

  return { fields, body }
}

/**
 * 按优先级将知识库 `[[wikilink]]` 或相对路径解析为目标文档的 `relPath` 与可选标题锚点 `heading`。
 * 匹配顺序：当前文档锚点 -> 全库精确路径/无扩展名路径 -> 相对当前目录解析 -> 同文件名 stem（多命中时优先同顶层分组与较短路径）。
 */
export function resolveWikiTarget(
  rawTarget: string,
  currentRelPath: string,
  docs: KnowledgeDoc[],
): { relPath: string | null; heading: string } {
  let t = rawTarget.trim()
  let heading = ''
  const hashIdx = t.indexOf('#')
  if (hashIdx >= 0) {
    heading = t.slice(hashIdx + 1).trim()
    t = t.slice(0, hashIdx).trim()
  }
  if (!t) {
    return { relPath: currentRelPath || null, heading }
  }
  t = t.replace(/^\.\//, '').replace(/^\//, '')

  const exactMap = new Map<string, string>()
  const noExtMap = new Map<string, string>()
  const stemMap = new Map<string, string[]>()

  for (const d of docs) {
    const low = d.rel_path.toLowerCase()
    exactMap.set(low, d.rel_path)
    noExtMap.set(stripExt(low), d.rel_path)
    const st = stripExt(baseName(low))
    const list = stemMap.get(st) || []
    list.push(d.rel_path)
    stemMap.set(st, list)
  }

  const lowT = t.toLowerCase()
  const lowNoExt = stripExt(lowT)
  if (exactMap.has(lowT)) return { relPath: exactMap.get(lowT)!, heading }
  if (noExtMap.has(lowNoExt)) return { relPath: noExtMap.get(lowNoExt)!, heading }

  const curDir = dirName(currentRelPath)
  if (curDir) {
    const joined = normalizePosix(`${curDir}/${t}`).toLowerCase()
    if (exactMap.has(joined)) return { relPath: exactMap.get(joined)!, heading }
    if (noExtMap.has(stripExt(joined))) return { relPath: noExtMap.get(stripExt(joined))!, heading }
  }

  const stem = stripExt(baseName(lowT))
  const candidates = stemMap.get(stem)
  if (candidates && candidates.length > 0) {
    if (candidates.length === 1) return { relPath: candidates[0], heading }
    const srcGrp = topGroup(currentRelPath)
    let best = candidates[0]
    for (const cand of candidates) {
      if (topGroup(cand) === srcGrp && topGroup(best) !== srcGrp) {
        best = cand
        continue
      }
      if (topGroup(cand) === topGroup(best) && cand.length < best.length) {
        best = cand
      }
    }
    return { relPath: best, heading }
  }

  return { relPath: null, heading }
}

function escapeAttr(s: string): string {
  return s
    .replace(/&/g, '&amp;')
    .replace(/"/g, '&quot;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
}

function escapeHtml(s: string): string {
  return s.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
}

/**
 * 在跳过围栏代码块（```）与行内代码片段（`...`）的前提下，将 `[[target|label]]` 转换为带 `data-wiki-*` 元属性的锚点标签，
 * 供视图层点击委托实现站内跳转与断链提示。
 */
function replaceWikiLinks(body: string, currentRelPath: string, docs: KnowledgeDoc[]): string {
  const lines = body.split('\n')
  let inFence = false
  const out = lines.map((line) => {
    if (/^\s*```/.test(line)) {
      inFence = !inFence
      return line
    }
    if (inFence) return line

    // 按行内代码边界切分，避免把反引号内的 `[[literal]]` 误解析为双链
    const segments = line.split(/(`[^`]+`)/g)
    return segments
      .map((seg, idx) => {
        if (idx % 2 === 1) return seg
        return seg.replace(/\[\[([^\[\]\r\n]+)\]\]/g, (_full, inner: string) => {
          let targetPart = inner
          let label = ''
          const escPipe = inner.indexOf('\\|')
          const rawPipe = inner.indexOf('|')
          if (escPipe >= 0) {
            targetPart = inner.slice(0, escPipe).trim()
            label = inner.slice(escPipe + 2).trim()
          } else if (rawPipe >= 0) {
            targetPart = inner.slice(0, rawPipe).trim()
            label = inner.slice(rawPipe + 1).trim()
          }
          const resolved = resolveWikiTarget(targetPart, currentRelPath, docs)
          const display = label || stripExt(baseName(targetPart.split('#')[0] || targetPart))
          const cls = resolved.relPath ? 'wiki-link' : 'wiki-link unresolved'
          const targetAttr = resolved.relPath
            ? `${resolved.relPath}${resolved.heading ? `#${resolved.heading}` : ''}`
            : targetPart
          return `<a href="#" class="${cls}" data-wiki-target="${escapeAttr(targetAttr)}" data-wiki-resolved="${resolved.relPath ? '1' : '0'}">${escapeHtml(display)}</a>`
        })
      })
      .join('')
  })
  return out.join('\n')
}

/**
 * 知识库文档完整渲染管线：Frontmatter 提取 -> WikiLink 改写 -> marked 渲染 -> DOMPurify 净化 -> 标题 ID 注入与 TOC 生成。
 * 白名单放行 `data-wiki-target` / `data-wiki-resolved`，以便净化后仍保留双链路由元数据。
 */
export function renderKnowledgeMarkdown(
  raw: string,
  currentRelPath: string,
  docs: KnowledgeDoc[],
): RenderedMarkdown {
  const { fields, body } = parseFrontmatter(raw)
  const withWiki = replaceWikiLinks(body, currentRelPath, docs)
  const rawHtml = marked.parse(withWiki, { gfm: true, breaks: false, async: false }) as string
  const safeHtml = DOMPurify.sanitize(rawHtml, {
    ADD_ATTR: ['data-wiki-target', 'data-wiki-resolved', 'target', 'rel'],
  })

  // 基于净化后的 DOM 为 h1~h4 分配确定性锚点 ID 并提取目录树（TOC）
  const toc: TocItem[] = []
  const parser = new DOMParser()
  const dom = parser.parseFromString(`<div>${safeHtml}</div>`, 'text/html')
  const container = dom.body.firstElementChild as HTMLElement | null
  if (container) {
    const headings = container.querySelectorAll('h1, h2, h3, h4')
    headings.forEach((h, idx) => {
      const id = `md-h-${idx}`
      h.setAttribute('id', id)
      const level = Number(h.tagName.slice(1))
      const text = (h.textContent || '').trim()
      if (text) {
        toc.push({ id, level, text })
      }
    })
    // 外链统一在新标签打开并隔离 opener 引用，防止反向 tabnabbing
    container.querySelectorAll('a').forEach((a) => {
      const href = a.getAttribute('href') || ''
      if (/^https?:\/\//i.test(href)) {
        a.setAttribute('target', '_blank')
        a.setAttribute('rel', 'noopener noreferrer')
      }
    })
    return {
      frontmatter: fields,
      html: container.innerHTML,
      toc,
    }
  }

  return { frontmatter: fields, html: safeHtml, toc }
}

/**
 * 通用安全 Markdown 渲染器（用于任务进展、摘要等非知识库富文本场景）。
 * 除 DOMPurify 净化与外链隔离外，还会把相对/本地文件路径链接中和为 `data-local-href` + `href="#"`，
 * 避免浏览器将其当作 SPA 站内路径跳转而意外回退到星轨页，同时允许视图层拦截后按运行产物预览。
 */
export function renderSafeMarkdown(raw: string): string {
  const text = (raw || '').trim()
  if (!text) return ''
  const rawHtml = marked.parse(text, { gfm: true, breaks: true, async: false }) as string
  const safe = DOMPurify.sanitize(rawHtml, {
    ADD_ATTR: ['target', 'rel'],
  })
  if (typeof DOMParser === 'undefined') return safe

  const dom = new DOMParser().parseFromString(`<div>${safe}</div>`, 'text/html')
  const root = dom.body.firstElementChild as HTMLElement | null
  if (!root) return safe

  root.querySelectorAll('a').forEach((a) => {
    const href = (a.getAttribute('href') || '').trim()
    if (!href) return
    if (/^https?:\/\//i.test(href)) {
      a.setAttribute('target', '_blank')
      a.setAttribute('rel', 'noopener noreferrer')
      return
    }
    if (/^(mailto:|tel:|data:|blob:|#|\/api\/)/i.test(href)) {
      return
    }
    // 中和相对路径或本地文件系统路径，防止点击触发无效 SPA 路由跳转
    a.setAttribute('data-local-href', href)
    a.setAttribute('href', '#')
    if (!a.getAttribute('title')) {
      a.setAttribute('title', `本地/运行产物路径：${href}`)
    }
    a.classList.add('local-file-link')
  })

  return root.innerHTML
}
