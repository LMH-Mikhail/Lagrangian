<script setup lang="ts">
/**
 * 多源知识库阅读、编辑、双链关系图谱与外部 Wiki 在线协作视图（KnowledgeView）。
 *
 * 核心业务流与交互约束：
 * - `initialKbId`：支持星轨与全局检索跨视图定位并自动选中指定知识库；
 * - 统一承载三类知识库（`local_dir` / `remote_git` / `wiki`）：前两类在非只读时支持站内编辑与分屏预览，Wiki 源通过独立弹窗支持 Markdown 或原始 Storage 宏编辑（乐观锁 `expected_version`）；
 * - 集成本地 FTS5 全文检索、目录树自然排序、TOC 滚动高亮锁、WikiLink 站内跳转与 Mermaid 异步渲染/全屏缩放 Lightbox。
 */
import { computed, nextTick, onMounted, onUnmounted, reactive, ref, watch } from 'vue'
import { api } from '../api/client'
import FloatingToast from '../components/FloatingToast.vue'
import KnowledgeGraphView from '../components/KnowledgeGraphView.vue'
import type {
  IntegrationConnection,
  KnowledgeBase,
  KnowledgeDoc,
  KnowledgeDocContent,
  KnowledgeGraph,
  KnowledgeSearchHit,
  WikiPage,
  WikiPageSummary,
} from '../types/models'
import { renderKnowledgeMarkdown, resolveWikiTarget } from '../utils/markdown'
import { renderMermaidBlocks } from '../utils/mermaid'
import { useTheme } from '../utils/theme'

const { isDark } = useTheme()

const props = defineProps<{
  initialKbId?: string
}>()

const emit = defineEmits<{
  (e: 'changed'): void
  (e: 'open-settings'): void
}>()

interface DirNode {
  name: string
  path: string
  dirs: Map<string, DirNode>
  files: KnowledgeDoc[]
  docCount: number
}

interface TreeRow {
  kind: 'dir' | 'file'
  key: string
  name: string
  path: string
  depth: number
  docCount?: number
  expanded?: boolean
  doc?: KnowledgeDoc
}

type WorkspaceMode = 'doc' | 'graph'
type DocViewMode = 'read' | 'split' | 'edit'

const bases = ref<KnowledgeBase[]>([])
const selectedKBId = ref('')
const docs = ref<KnowledgeDoc[]>([])
const activeDoc = ref<KnowledgeDocContent | null>(null)
const editorContent = ref('')
const dirty = ref(false)

const workspaceMode = ref<WorkspaceMode>('doc')
const docViewMode = ref<DocViewMode>('read')
const showToc = ref(true)
const showFrontmatter = ref(true)
const htmlFullscreen = ref(false)
const htmlPreviewDoc = ref('')
let htmlPreviewTimer: ReturnType<typeof setTimeout> | null = null
const previewPaneRef = ref<HTMLElement | null>(null)
const tocRailRef = ref<HTMLElement | null>(null)
const activeTocId = ref('')
let tocScrollLockUntil = 0

const kbGraph = ref<KnowledgeGraph | null>(null)
const loadingGraph = ref(false)

const treeFilter = ref('')
const expandedDirs = ref<Set<string>>(new Set())

const searchQuery = ref('')
const searchKBScope = ref('')
const searchHits = ref<KnowledgeSearchHit[]>([])
const hasSearched = ref(false)
const searchPanelCollapsed = ref(false)
const readerLayoutRef = ref<HTMLElement | null>(null)

const showNewDoc = ref(false)
const newDocForm = reactive({
  path: '',
  content: '# 新文档\n\n',
})

const syncing = ref(false)
const saving = ref(false)
const errMsg = ref('')
const noticeMsg = ref('')

// Mermaid 全屏 Lightbox 状态：克隆已渲染 SVG 并支持滚轮缩放与 Pointer Capture 拖拽平移
const mermaidLightboxOpen = ref(false)
const mermaidLightboxSvg = ref('')
const mermaidZoom = ref(1)
const mermaidPanX = ref(0)
const mermaidPanY = ref(0)
const mermaidFitZoom = ref(1)
const mermaidDragging = ref(false)
let mermaidNaturalHeight = 540
let mermaidDragStartX = 0
let mermaidDragStartY = 0
let mermaidDragOriginX = 0
let mermaidDragOriginY = 0

/** 打开 Mermaid 全屏预览：按视口比例计算自适应缩放比，并将超长图表的初始纵坐标对齐到顶部区域便于阅读。 */
function openMermaidLightbox(diagramEl: HTMLElement) {
  const svgEl = diagramEl.querySelector('svg')
  if (!svgEl) return
  const clone = svgEl.cloneNode(true) as SVGSVGElement
  const vb = svgEl.viewBox?.baseVal
  const rect = svgEl.getBoundingClientRect()
  const natW = vb && vb.width > 0 ? vb.width : rect.width || 960
  const natH = vb && vb.height > 0 ? vb.height : rect.height || 540
  mermaidNaturalHeight = natH
  clone.removeAttribute('width')
  clone.removeAttribute('height')
  clone.style.width = `${natW}px`
  clone.style.height = `${natH}px`
  clone.style.maxWidth = 'none'
  mermaidLightboxSvg.value = clone.outerHTML

  const vw = Math.max(480, window.innerWidth * 0.88)
  const vh = Math.max(360, window.innerHeight * 0.78)
  const fit = Math.min(2.2, Math.max(0.5, Math.min(vw / natW, vh / natH)))
  mermaidFitZoom.value = Math.round(fit * 100) / 100
  mermaidZoom.value = mermaidFitZoom.value
  mermaidPanX.value = 0
  mermaidPanY.value = initialMermaidPanY(mermaidZoom.value)
  mermaidLightboxOpen.value = true
}

function initialMermaidPanY(zoom: number): number {
  const stageH = Math.max(300, window.innerHeight - 64)
  const scaledH = (mermaidNaturalHeight + 48) * zoom
  if (scaledH > stageH - 24) {
    return Math.round((scaledH - stageH) / 2 + 16)
  }
  return 0
}

function closeMermaidLightbox() {
  mermaidLightboxOpen.value = false
  mermaidDragging.value = false
}

function zoomMermaidBy(delta: number) {
  mermaidZoom.value = Math.round(Math.max(0.3, Math.min(4.5, mermaidZoom.value + delta)) * 100) / 100
}

function resetMermaidFit() {
  mermaidZoom.value = mermaidFitZoom.value
  mermaidPanX.value = 0
  mermaidPanY.value = initialMermaidPanY(mermaidZoom.value)
}

function setMermaidActualSize() {
  mermaidZoom.value = 1
  mermaidPanX.value = 0
  mermaidPanY.value = initialMermaidPanY(1)
}

function onMermaidWheel(ev: WheelEvent) {
  ev.preventDefault()
  ev.stopPropagation()
  const factor = ev.deltaY < 0 ? 1.12 : 0.89
  mermaidZoom.value = Math.round(Math.max(0.3, Math.min(4.5, mermaidZoom.value * factor)) * 100) / 100
}

function onMermaidPointerDown(ev: PointerEvent) {
  if (ev.button !== 0 || (ev.target as HTMLElement | null)?.closest('button')) return
  mermaidDragging.value = true
  mermaidDragStartX = ev.clientX
  mermaidDragStartY = ev.clientY
  mermaidDragOriginX = mermaidPanX.value
  mermaidDragOriginY = mermaidPanY.value
  ;(ev.currentTarget as HTMLElement | null)?.setPointerCapture?.(ev.pointerId)
}

function onMermaidPointerMove(ev: PointerEvent) {
  if (!mermaidDragging.value) return
  mermaidPanX.value = mermaidDragOriginX + (ev.clientX - mermaidDragStartX)
  mermaidPanY.value = mermaidDragOriginY + (ev.clientY - mermaidDragStartY)
}

function onMermaidPointerUp(ev: PointerEvent) {
  if (!mermaidDragging.value) return
  mermaidDragging.value = false
  ;(ev.currentTarget as HTMLElement | null)?.releasePointerCapture?.(ev.pointerId)
}

function onWindowKeyDown(ev: KeyboardEvent) {
  if (ev.key === 'Escape') {
    if (mermaidLightboxOpen.value) closeMermaidLightbox()
    if (htmlFullscreen.value) htmlFullscreen.value = false
  }
}

onMounted(() => {
  window.addEventListener('keydown', onWindowKeyDown)
})

onUnmounted(() => {
  window.removeEventListener('keydown', onWindowKeyDown)
  if (htmlPreviewTimer) {
    clearTimeout(htmlPreviewTimer)
    htmlPreviewTimer = null
  }
})

function isHtmlDocPath(relPath: string): boolean {
  return /\.html?$/i.test(relPath.trim())
}

const isActiveHtmlDoc = computed(
  () => !!activeDoc.value && isHtmlDocPath(activeDoc.value.doc.rel_path),
)

const activeRawSource = computed(() => {
  if (!activeDoc.value) return ''
  return canEditActiveKB.value ? editorContent.value : activeDoc.value.content
})

watch(
  [activeRawSource, isActiveHtmlDoc, docViewMode, () => activeDoc.value?.doc.rel_path],
  ([src, isHtml, mode], [_oldSrc, _oldHtml, oldMode, oldPath]) => {
    if (htmlPreviewTimer) {
      clearTimeout(htmlPreviewTimer)
      htmlPreviewTimer = null
    }
    if (!isHtml) {
      htmlPreviewDoc.value = ''
      htmlFullscreen.value = false
      return
    }
    // 切文档或切回阅读模式时立即刷新，分栏实时敲字时做 280ms 防抖避免频繁重建 iframe
    const switchedDocOrMode = oldPath !== activeDoc.value?.doc.rel_path || oldMode !== mode
    if (mode !== 'split' || switchedDocOrMode) {
      htmlPreviewDoc.value = src
      return
    }
    htmlPreviewTimer = setTimeout(() => {
      htmlPreviewDoc.value = src
      htmlPreviewTimer = null
    }, 280)
  },
  { immediate: true },
)

const activeKB = computed(() =>
  bases.value.find((kb) => kb.id === selectedKBId.value) || null,
)

const canEditActiveKB = computed(
  () => !!activeKB.value && !activeKB.value.readonly && activeKB.value.source_type !== 'wiki',
)

const activeWikiMeta = computed(() => {
  if (!activeDoc.value || activeKB.value?.source_type !== 'wiki') return null
  const fm = new Map<string, string>()
  for (const item of renderedDoc.value.frontmatter) {
    fm.set(item.key, Array.isArray(item.value) ? item.value.join(', ') : item.value)
  }
  const pageId = fm.get('wiki_page_id') || ''
  if (!pageId) return null
  return {
    pageId,
    connectionId: fm.get('wiki_connection_id') || activeKB.value.location || '',
    spaceKey: fm.get('wiki_space') || '',
    version: fm.get('wiki_version') || '',
    webUrl: fm.get('wiki_url') || '',
    hasComplexMacros: fm.get('wiki_has_complex_macros') === 'true',
    complexMacros: fm.get('wiki_complex_macros') || '',
  }
})

const renderedDoc = computed(() => {
  if (!activeDoc.value || isActiveHtmlDoc.value) {
    return { frontmatter: [], html: '', toc: [] }
  }
  const sourceText = canEditActiveKB.value ? editorContent.value : activeDoc.value.content
  return renderKnowledgeMarkdown(sourceText, activeDoc.value.doc.rel_path, docs.value)
})

const tocItems = computed(() => {
  const raw = renderedDoc.value.toc
  if (!raw.length) return []
  const minLevel = raw.reduce((min, item) => Math.min(min, item.level), raw[0].level)
  return raw.map((item) => ({
    ...item,
    depth: Math.max(0, Math.min(3, item.level - minLevel)),
  }))
})

watch(
  [tocItems, docViewMode],
  async ([items, mode]) => {
    if (mode !== 'read' || !items.length) {
      activeTocId.value = ''
      return
    }
    if (!items.some((item) => item.id === activeTocId.value)) {
      activeTocId.value = items[0].id
    }
    await nextTick()
    updateActiveTocHeading()
  },
  { immediate: true },
)

// 通过递增序号 `mermaidRenderSeq` 防止快速切换文档/分屏/主题时旧的异步 Mermaid 渲染结果污染当前 DOM
let mermaidRenderSeq = 0

watch(
  [() => renderedDoc.value.html, docViewMode, workspaceMode, showNewDoc, isDark],
  async ([html, mode, wsMode, isNew, dark]) => {
    if (!html || isNew || wsMode !== 'doc' || (mode !== 'read' && mode !== 'split')) {
      return
    }
    const seq = ++mermaidRenderSeq
    await nextTick()
    if (seq !== mermaidRenderSeq) return
    await renderMermaidBlocks(previewPaneRef.value, dark, () => seq !== mermaidRenderSeq)
  },
  { immediate: true, flush: 'post' },
)

const activeBacklinks = computed(() => {
  if (!activeDoc.value || !kbGraph.value) return []
  const target = activeDoc.value.doc.rel_path
  const nodeMap = new Map(kbGraph.value.nodes.map((n) => [n.id, n]))
  const out: Array<{ relPath: string; title: string }> = []
  for (const e of kbGraph.value.edges) {
    if (e.target === target) {
      const n = nodeMap.get(e.source)
      out.push({ relPath: e.source, title: n?.title || e.source })
    }
  }
  return out
})

const activeBreadcrumbs = computed(() => {
  if (!activeDoc.value) return []
  const parts = activeDoc.value.doc.rel_path.split('/').filter(Boolean)
  const crumbs: Array<{ label: string; dirPath: string; isFile: boolean }> = []
  let acc = ''
  parts.forEach((seg, idx) => {
    acc = acc ? `${acc}/${seg}` : seg
    crumbs.push({
      label: seg,
      dirPath: acc,
      isFile: idx === parts.length - 1,
    })
  })
  return crumbs
})

function naturalCompare(a: string, b: string): number {
  return a.localeCompare(b, 'zh-CN', { numeric: true, sensitivity: 'base' })
}

const filteredDocs = computed(() => {
  const q = treeFilter.value.trim().toLowerCase()
  if (!q) return docs.value
  return docs.value.filter(
    (d) =>
      d.rel_path.toLowerCase().includes(q) ||
      d.title.toLowerCase().includes(q),
  )
})

const allDirPaths = computed(() => {
  const dirs = new Set<string>()
  for (const d of docs.value) {
    const parts = d.rel_path.split('/').filter(Boolean)
    let acc = ''
    for (let i = 0; i < parts.length - 1; i++) {
      acc = acc ? `${acc}/${parts[i]}` : parts[i]
      dirs.add(acc)
    }
  }
  return dirs
})

const visibleTreeRows = computed<TreeRow[]>(() => {
  const root: DirNode = { name: '', path: '', dirs: new Map(), files: [], docCount: 0 }
  for (const doc of filteredDocs.value) {
    const parts = doc.rel_path.split('/').filter(Boolean)
    let cur = root
    cur.docCount++
    for (let i = 0; i < parts.length - 1; i++) {
      const seg = parts[i]
      const nextPath = cur.path ? `${cur.path}/${seg}` : seg
      let child = cur.dirs.get(seg)
      if (!child) {
        child = { name: seg, path: nextPath, dirs: new Map(), files: [], docCount: 0 }
        cur.dirs.set(seg, child)
      }
      child.docCount++
      cur = child
    }
    cur.files.push(doc)
  }

  const forceExpand = treeFilter.value.trim().length > 0
  const rows: TreeRow[] = []

  function walk(node: DirNode, depth: number) {
    const sortedDirs = Array.from(node.dirs.values()).sort((a, b) => naturalCompare(a.name, b.name))
    for (const dir of sortedDirs) {
      const isExpanded = forceExpand || expandedDirs.value.has(dir.path)
      rows.push({
        kind: 'dir',
        key: `dir:${dir.path}`,
        name: dir.name,
        path: dir.path,
        depth,
        docCount: dir.docCount,
        expanded: isExpanded,
      })
      if (isExpanded) {
        walk(dir, depth + 1)
      }
    }
    const sortedFiles = [...node.files].sort((a, b) => naturalCompare(a.rel_path, b.rel_path))
    for (const file of sortedFiles) {
      const segs = file.rel_path.split('/')
      const fileName = segs[segs.length - 1] || file.rel_path
      rows.push({
        kind: 'file',
        key: `file:${file.rel_path}`,
        name: file.title || fileName,
        path: file.rel_path,
        depth,
        doc: file,
      })
    }
  }

  walk(root, 0)
  return rows
})

function toggleDir(dirPath: string) {
  const next = new Set(expandedDirs.value)
  if (next.has(dirPath)) {
    next.delete(dirPath)
  } else {
    next.add(dirPath)
  }
  expandedDirs.value = next
}

function expandAncestors(relPath: string) {
  const parts = relPath.split('/').filter(Boolean)
  if (parts.length <= 1) return
  const next = new Set(expandedDirs.value)
  let acc = ''
  for (let i = 0; i < parts.length - 1; i++) {
    acc = acc ? `${acc}/${parts[i]}` : parts[i]
    next.add(acc)
  }
  expandedDirs.value = next
}

function expandAllDirs() {
  expandedDirs.value = new Set(allDirPaths.value)
}

function collapseAllDirs() {
  expandedDirs.value = new Set()
}

function openNewDocInDir(dirPath?: string) {
  if (!canEditActiveKB.value) return
  workspaceMode.value = 'doc'
  if (showNewDoc.value && dirPath === undefined) {
    showNewDoc.value = false
    return
  }
  let prefix = dirPath || ''
  if (!prefix && activeDoc.value) {
    const parts = activeDoc.value.doc.rel_path.split('/').filter(Boolean)
    if (parts.length > 1) {
      prefix = parts.slice(0, -1).join('/')
    }
  }
  newDocForm.path = prefix ? `${prefix}/` : ''
  newDocForm.content = '# 新文档\n\n'
  showNewDoc.value = true
}

/**
 * 根据预览容器滚动位置同步右侧 TOC 高亮项：
 * 点击目录项触发平滑滚动期间会写入 `tocScrollLockUntil`（450ms 锁窗），防止滚动动画中途触发的 scroll 事件导致高亮跳回。
 */
function updateActiveTocHeading() {
  if (Date.now() < tocScrollLockUntil) return
  const container = previewPaneRef.value
  const items = tocItems.value
  if (!container || !items.length) return

  const containerRect = container.getBoundingClientRect()
  let currentId = items[0].id
  for (const item of items) {
    const el = container.querySelector(`#${CSS.escape(item.id)}`)
    if (!el) continue
    const relTop = el.getBoundingClientRect().top - containerRect.top
    if (relTop <= 48) {
      currentId = item.id
    } else {
      break
    }
  }
  if (activeTocId.value !== currentId) {
    activeTocId.value = currentId
    const activeBtn = tocRailRef.value?.querySelector(`[data-toc-id="${CSS.escape(currentId)}"]`)
    activeBtn?.scrollIntoView({ block: 'nearest' })
  }
}

function scrollToHeading(id: string) {
  activeTocId.value = id
  tocScrollLockUntil = Date.now() + 450
  const container = previewPaneRef.value
  const target = container ? container.querySelector(`#${CSS.escape(id)}`) : document.getElementById(id)
  if (target) {
    target.scrollIntoView({ behavior: 'smooth', block: 'start' })
  }
}

function scrollToHeadingText(headingText: string) {
  if (!headingText) return
  const needle = headingText.trim().toLowerCase()
  const hit = renderedDoc.value.toc.find((t) => t.text.toLowerCase() === needle || t.text.toLowerCase().includes(needle))
  if (hit) {
    scrollToHeading(hit.id)
  }
}

/**
 * Markdown 预览区统一事件委托：
 * 1. 点击 `.mermaid-diagram` 打开全屏缩放 Lightbox；
 * 2. 点击 `[[wikilink]]`（`data-wiki-target`）执行库内跨文档跳转与标题锚点滚动；
 * 3. 拦截相对路径 Markdown 链接并复用 `resolveWikiTarget` 解析，避免浏览器跳离 SPA。
 */
async function onMarkdownClick(ev: MouseEvent) {
  const mermaidEl = (ev.target as HTMLElement | null)?.closest('.mermaid-diagram') as HTMLElement | null
  if (mermaidEl) {
    ev.preventDefault()
    openMermaidLightbox(mermaidEl)
    return
  }

  const el = (ev.target as HTMLElement | null)?.closest('a') as HTMLAnchorElement | null
  if (!el || !activeKB.value) return

  const wikiTarget = el.getAttribute('data-wiki-target')
  if (wikiTarget) {
    ev.preventDefault()
    const isResolved = el.getAttribute('data-wiki-resolved') === '1'
    if (!isResolved) {
      errMsg.value = `未在当前知识库中找到目标文档「${wikiTarget}」`
      return
    }
    const [pathPart, headingPart] = wikiTarget.split('#')
    if (pathPart && pathPart !== activeDoc.value?.doc.rel_path) {
      await openDoc(activeKB.value.id, pathPart)
      if (headingPart) {
        await nextTick()
        scrollToHeadingText(headingPart)
      }
    } else if (headingPart) {
      scrollToHeadingText(headingPart)
    }
    return
  }

  const href = el.getAttribute('href') || ''
  if (!href || /^https?:\/\//i.test(href) || href.startsWith('mailto:')) {
    return
  }
  if (href.startsWith('#')) {
    ev.preventDefault()
    scrollToHeadingText(decodeURIComponent(href.slice(1)))
    return
  }
  // Relative markdown link inside KB
  ev.preventDefault()
  const resolved = resolveWikiTarget(decodeURIComponent(href), activeDoc.value?.doc.rel_path || '', docs.value)
  if (resolved.relPath) {
    await openDoc(activeKB.value.id, resolved.relPath)
    if (resolved.heading) {
      await nextTick()
      scrollToHeadingText(resolved.heading)
    }
  } else {
    errMsg.value = `未在当前知识库中找到链接目标「${href}」`
  }
}

watch(
  () => props.initialKbId,
  async (nextId) => {
    if (nextId && bases.value.some((b) => b.id === nextId) && selectedKBId.value !== nextId) {
      await selectKB(nextId)
    }
  },
)

onMounted(() => {
  void loadBases()
  void loadWikiConnections()
})

// --- 外部 Wiki（Confluence）在线检索、直链打开、新建与版本受控更新 ---
const wikiConnections = ref<IntegrationConnection[]>([])
const searchMode = ref<'local' | 'wiki'>('local')
const selectedWikiConnId = ref('')
const wikiSearchSpace = ref('')
const wikiSearchHits = ref<WikiPageSummary[]>([])
const wikiSearching = ref(false)
const wikiHasSearched = ref(false)
const wikiSearchCollapsed = ref(false)

const wikiModalOpen = ref(false)
const wikiModalMode = ref<'read' | 'edit' | 'create'>('read')
const wikiModalLoading = ref(false)
const wikiModalSaving = ref(false)
const wikiModalError = ref('')
const activeWikiPage = ref<WikiPage | null>(null)
const wikiEditForm = reactive({
  connection_id: '',
  space_key: '',
  parent_page_id: '',
  title: '',
  content_format: 'markdown' as 'markdown' | 'storage',
  content: '',
  version_message: '',
  force_overwrite_macros: false,
})

const renderedWikiPreviewHTML = computed(() => {
  if (!activeWikiPage.value) return ''
  return renderKnowledgeMarkdown(activeWikiPage.value.markdown || '', `${activeWikiPage.value.title}.md`, []).html
})

async function loadWikiConnections() {
  try {
    const res = await api.listConnections('wiki_provider')
    wikiConnections.value = (res.connections || []).filter((c) => c.enabled)
    if (!selectedWikiConnId.value && wikiConnections.value.length > 0) {
      selectedWikiConnId.value = wikiConnections.value[0].id
    }
  } catch {
    // ignore if none configured
  }
}

/** 在线检索外部 Wiki：若输入为完整 HTTP URL 或纯数字 Page ID，则跳过列表搜索直接打开页面详情弹窗。 */
async function runWikiSearchOrOpen() {
  const q = searchQuery.value.trim()
  if (!q) {
    wikiSearchHits.value = []
    wikiHasSearched.value = false
    return
  }
  const connId = selectedWikiConnId.value || wikiConnections.value[0]?.id || ''
  // 识别粘贴的页面 URL 或纯数字 Page ID，直接进入单页阅读弹窗
  if (/^https?:\/\//i.test(q) || /^\d+$/.test(q)) {
    await openWikiPageModal(q, connId, 'read')
    return
  }
  wikiSearching.value = true
  errMsg.value = ''
  try {
    const res = await api.searchWikiPages(q, {
      connectionId: connId,
      spaceKey: wikiSearchSpace.value.trim(),
      limit: 30,
    })
    wikiSearchHits.value = res.pages || []
    wikiHasSearched.value = true
    wikiSearchCollapsed.value = false
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : 'Wiki 在线检索失败'
  } finally {
    wikiSearching.value = false
  }
}

/** 加载指定 Wiki 页面详情：若页面包含复杂宏则默认切入 `storage` 格式编辑，防止直接覆盖丢失宏结构。 */
async function openWikiPageModal(pageIdOrUrl: string, connId?: string, initialMode: 'read' | 'edit' = 'read') {
  const cid = connId || selectedWikiConnId.value || wikiConnections.value[0]?.id || ''
  wikiModalOpen.value = true
  wikiModalMode.value = initialMode
  wikiModalLoading.value = true
  wikiModalError.value = ''
  activeWikiPage.value = null
  try {
    const page = await api.getWikiPage(pageIdOrUrl, cid)
    activeWikiPage.value = page
    wikiEditForm.connection_id = cid
    wikiEditForm.space_key = page.space_key
    wikiEditForm.parent_page_id = page.parent_id || ''
    wikiEditForm.title = page.title
    wikiEditForm.version_message = ''
    wikiEditForm.force_overwrite_macros = false
    if (page.has_complex_macros && page.raw_storage) {
      wikiEditForm.content_format = 'storage'
      wikiEditForm.content = page.raw_storage
    } else {
      wikiEditForm.content_format = 'markdown'
      wikiEditForm.content = page.markdown
    }
  } catch (err) {
    wikiModalError.value = err instanceof Error ? err.message : '加载 Wiki 页面失败'
  } finally {
    wikiModalLoading.value = false
  }
}

function openCreateWikiPageModal() {
  const cid = selectedWikiConnId.value || wikiConnections.value[0]?.id || ''
  wikiModalOpen.value = true
  wikiModalMode.value = 'create'
  wikiModalLoading.value = false
  wikiModalError.value = ''
  activeWikiPage.value = null
  wikiEditForm.connection_id = cid
  wikiEditForm.space_key = wikiSearchSpace.value.trim() || (activeKB.value?.source_type === 'wiki' ? activeKB.value.branch.split(':')[0] || '' : '')
  wikiEditForm.parent_page_id = ''
  wikiEditForm.title = ''
  wikiEditForm.content_format = 'markdown'
  wikiEditForm.content = '# 新文档\n\n'
  wikiEditForm.version_message = ''
  wikiEditForm.force_overwrite_macros = false
}

function switchWikiEditFormat(fmt: 'markdown' | 'storage') {
  wikiEditForm.content_format = fmt
  if (activeWikiPage.value) {
    wikiEditForm.content = fmt === 'storage'
      ? (activeWikiPage.value.raw_storage || activeWikiPage.value.markdown)
      : activeWikiPage.value.markdown
  }
}

async function submitWikiModal() {
  wikiModalSaving.value = true
  wikiModalError.value = ''
  try {
    if (wikiModalMode.value === 'create') {
      if (!wikiEditForm.space_key.trim() || !wikiEditForm.title.trim()) {
        wikiModalError.value = '请填写目标空间 Key 和页面标题。'
        return
      }
      const created = await api.createWikiPage({
        connection_id: wikiEditForm.connection_id,
        space_key: wikiEditForm.space_key.trim(),
        parent_page_id: wikiEditForm.parent_page_id.trim(),
        title: wikiEditForm.title.trim(),
        content: wikiEditForm.content,
        content_format: wikiEditForm.content_format,
      })
      activeWikiPage.value = created
      wikiModalMode.value = 'read'
      noticeMsg.value = `已在 Wiki 空间 ${created.space_key} 创建页面「${created.title}」（v${created.version}）。`
      await loadBases()
      emit('changed')
    } else if (wikiModalMode.value === 'edit' && activeWikiPage.value) {
      const updated = await api.updateWikiPage(activeWikiPage.value.page_id, {
        connection_id: wikiEditForm.connection_id,
        title: wikiEditForm.title.trim() || activeWikiPage.value.title,
        content: wikiEditForm.content,
        content_format: wikiEditForm.content_format,
        expected_version: activeWikiPage.value.version,
        version_message: wikiEditForm.version_message.trim(),
        force_overwrite_macros: wikiEditForm.force_overwrite_macros,
      })
      activeWikiPage.value = updated
      wikiModalMode.value = 'read'
      noticeMsg.value = `已更新 Wiki 页面「${updated.title}」至 v${updated.version}。`
      await loadBases()
      if (activeDoc.value) {
        await openDoc(activeDoc.value.doc.kb_id, activeDoc.value.doc.rel_path)
      }
      emit('changed')
    }
  } catch (err) {
    wikiModalError.value = err instanceof Error ? err.message : '保存 Wiki 页面失败'
  } finally {
    wikiModalSaving.value = false
  }
}

async function loadBases() {
  errMsg.value = ''
  try {
    const res = await api.listKnowledgeBases()
    bases.value = res.knowledge_bases
    if (bases.value.length > 0) {
      const wantId = (props.initialKbId || '').trim()
      if (wantId && bases.value.some((b) => b.id === wantId)) {
        selectedKBId.value = wantId
      } else if (!selectedKBId.value || !bases.value.some((b) => b.id === selectedKBId.value)) {
        selectedKBId.value = bases.value[0].id
      }
      await Promise.all([loadDocs(selectedKBId.value), loadGraph(selectedKBId.value)])
    } else {
      selectedKBId.value = ''
      docs.value = []
      activeDoc.value = null
      kbGraph.value = null
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '加载知识库列表失败'
  }
}

async function selectKB(kbId: string) {
  selectedKBId.value = kbId
  activeDoc.value = null
  kbGraph.value = null
  showNewDoc.value = false
  dirty.value = false
  treeFilter.value = ''
  expandedDirs.value = new Set()
  docViewMode.value = 'read'
  await Promise.all([loadDocs(kbId), loadGraph(kbId)])
}

async function loadGraph(kbId: string) {
  if (!kbId) {
    kbGraph.value = null
    return
  }
  loadingGraph.value = true
  try {
    kbGraph.value = await api.getKnowledgeGraph(kbId)
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '加载知识库关系图谱失败'
  } finally {
    loadingGraph.value = false
  }
}

/** 为知识库挑选默认首开文档：优先根目录 README -> 最浅层子目录 README -> 列表首篇。 */
function pickDefaultDoc(list: KnowledgeDoc[]): KnowledgeDoc | null {
  if (list.length === 0) return null
  const isReadmeName = (name: string) => /^readme(\.(md|markdown|txt))?$/i.test(name)
  const rootReadme = list.find((d) => {
    const p = d.rel_path.replace(/^\/+/, '')
    return !p.includes('/') && isReadmeName(p)
  })
  if (rootReadme) return rootReadme
  const nestedReadmes = list
    .filter((d) => isReadmeName(d.rel_path.split('/').pop() || ''))
    .sort((a, b) => a.rel_path.length - b.rel_path.length)
  if (nestedReadmes.length > 0) return nestedReadmes[0]
  return list[0]
}

async function loadDocs(kbId: string) {
  if (!kbId) return
  errMsg.value = ''
  try {
    const res = await api.listKnowledgeDocs(kbId)
    docs.value = res.docs
    if (docs.value.length > 0 && !activeDoc.value) {
      const target = pickDefaultDoc(docs.value)
      if (target) {
        await openDoc(kbId, target.rel_path, false)
      }
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '加载文档目录失败'
  }
}

async function openDoc(kbId: string, relPath: string, expandTree = true) {
  errMsg.value = ''
  noticeMsg.value = ''
  showNewDoc.value = false
  workspaceMode.value = 'doc'
  try {
    if (kbId !== selectedKBId.value) {
      selectedKBId.value = kbId
      expandedDirs.value = new Set()
      const [listRes] = await Promise.all([api.listKnowledgeDocs(kbId), loadGraph(kbId)])
      docs.value = listRes.docs
    }
    if (expandTree) {
      expandAncestors(relPath)
    }
    const res = await api.readKnowledgeDoc(kbId, relPath)
    activeDoc.value = res
    editorContent.value = res.content
    dirty.value = false
    if (!canEditActiveKB.value && docViewMode.value === 'split') {
      docViewMode.value = 'read'
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '读取文档内容失败'
  }
}

async function openFromGraph(relPath: string) {
  if (!selectedKBId.value) return
  docViewMode.value = 'read'
  await openDoc(selectedKBId.value, relPath)
}

async function saveCurrentDoc() {
  if (!activeKB.value || !activeDoc.value || !canEditActiveKB.value) return
  saving.value = true
  errMsg.value = ''
  noticeMsg.value = ''
  try {
    const saved = await api.saveKnowledgeDoc(
      activeKB.value.id,
      activeDoc.value.doc.rel_path,
      editorContent.value,
    )
    activeDoc.value = saved
    editorContent.value = saved.content
    dirty.value = false
    await loadBases()
    noticeMsg.value =
      activeKB.value.source_type === 'remote_git'
        ? `已保存「${saved.doc.rel_path}」，自动提交并推送到远端 Git 仓库，索引与图谱已更新。`
        : `已保存「${saved.doc.rel_path}」并实时更新全文索引与关系图谱。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '保存文档失败'
  } finally {
    saving.value = false
  }
}

async function createNewDoc() {
  if (!activeKB.value || !canEditActiveKB.value) return
  let relPath = newDocForm.path.trim()
  if (!relPath || relPath.endsWith('/')) {
    errMsg.value = '请输入完整的文档相对路径与文件名，例如 notes/guide.md'
    return
  }
  if (!/\.(md|markdown|txt|html|htm)$/i.test(relPath)) {
    relPath += '.md'
  }
  saving.value = true
  errMsg.value = ''
  noticeMsg.value = ''
  try {
    const saved = await api.saveKnowledgeDoc(activeKB.value.id, relPath, newDocForm.content)
    showNewDoc.value = false
    newDocForm.path = ''
    newDocForm.content = '# 新文档\n\n'
    await loadBases()
    expandAncestors(saved.doc.rel_path)
    activeDoc.value = saved
    editorContent.value = saved.content
    dirty.value = false
    docViewMode.value = 'read'
    emit('changed')
    noticeMsg.value =
      activeKB.value.source_type === 'remote_git'
        ? `已创建文档「${saved.doc.rel_path}」，自动提交并推送到远端 Git 仓库。`
        : `已创建文档「${saved.doc.rel_path}」并加入全文检索与图谱索引。`
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '创建文档失败'
  } finally {
    saving.value = false
  }
}

async function syncCurrentKB() {
  if (!activeKB.value) return
  syncing.value = true
  errMsg.value = ''
  noticeMsg.value = ''
  try {
    const updated = await api.syncKnowledgeBase(activeKB.value.id)
    await loadBases()
    emit('changed')
    if (updated.last_error) {
      errMsg.value = `同步失败：${updated.last_error}`
    } else {
      noticeMsg.value = `知识库「${updated.name}」同步完成，共索引 ${updated.doc_count} 篇文档。`
    }
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '同步知识库失败'
  } finally {
    syncing.value = false
  }
}

async function runSearch() {
  const q = searchQuery.value.trim()
  if (!q) {
    searchHits.value = []
    hasSearched.value = false
    searchPanelCollapsed.value = false
    return
  }
  errMsg.value = ''
  try {
    const res = await api.searchKnowledge(q, searchKBScope.value, 30)
    searchHits.value = res.hits
    hasSearched.value = true
    searchPanelCollapsed.value = false
  } catch (err) {
    errMsg.value = err instanceof Error ? err.message : '全文检索失败'
  }
}

async function openSearchHit(hit: KnowledgeSearchHit) {
  await openDoc(hit.kb_id, hit.rel_path)
  searchPanelCollapsed.value = true
  await nextTick()
  readerLayoutRef.value?.scrollIntoView({ behavior: 'smooth', block: 'start' })
}

function clearSearch() {
  searchQuery.value = ''
  searchHits.value = []
  hasSearched.value = false
  searchPanelCollapsed.value = false
  wikiSearchHits.value = []
  wikiHasSearched.value = false
  wikiSearchCollapsed.value = false
}
</script>

<template>
  <div class="kb-shell">
    <!-- Compact Single-Row Top Search & Mode Bar -->
    <div class="card stack kb-top-bar">
      <div class="row" style="flex-wrap: wrap; gap: 8px; align-items: center">
        <div v-if="wikiConnections.length > 0" class="mode-switch">
          <button :class="{ active: searchMode === 'local' }" @click="searchMode = 'local'">本地索引</button>
          <button :class="{ active: searchMode === 'wiki' }" @click="searchMode = 'wiki'">Wiki 在线</button>
        </div>
        <input
          v-model="searchQuery"
          :placeholder="
            searchMode === 'wiki'
              ? '输入关键词在线检索 Confluence，或粘贴页面 URL / Page ID 打开…'
              : '跨知识库全文检索（支持中英文）…'
          "
          style="flex: 1; min-width: 220px"
          @keyup.enter="searchMode === 'wiki' ? runWikiSearchOrOpen() : runSearch()"
        />
        <template v-if="searchMode === 'local'">
          <select v-model="searchKBScope" style="width: 170px">
            <option value="">全部知识库</option>
            <option v-for="kb in bases" :key="kb.id" :value="kb.id">{{ kb.name }}</option>
          </select>
          <button class="primary" @click="runSearch">全文检索</button>
        </template>
        <template v-else>
          <select v-if="wikiConnections.length > 1" v-model="selectedWikiConnId" style="width: 150px">
            <option v-for="wc in wikiConnections" :key="wc.id" :value="wc.id">{{ wc.name }}</option>
          </select>
          <input
            v-model="wikiSearchSpace"
            placeholder="空间 Key（可选）"
            style="width: 120px"
            @keyup.enter="runWikiSearchOrOpen"
          />
          <button class="primary" :disabled="wikiSearching" @click="runWikiSearchOrOpen">
            {{ wikiSearching ? '检索中…' : '在线检索/打开' }}
          </button>
          <button type="button" @click="openCreateWikiPageModal">+ 新建 Wiki</button>
        </template>
        <button v-if="hasSearched || wikiHasSearched" class="ghost" @click="clearSearch">清除</button>

        <div v-if="activeKB" class="mode-switch" style="margin-left: auto">
          <button :class="{ active: workspaceMode === 'doc' }" @click="workspaceMode = 'doc'">
            文档阅读
          </button>
          <button :class="{ active: workspaceMode === 'graph' }" @click="workspaceMode = 'graph'">
            关系图谱 ({{ kbGraph?.edges.length || 0 }})
          </button>
        </div>
        <button class="ghost" @click="emit('open-settings')">管理</button>
      </div>

      <div v-if="searchMode === 'wiki' && wikiHasSearched" class="search-panel stack">
        <div class="row" style="justify-content: space-between; align-items: center; gap: 8px; flex-wrap: wrap">
          <div class="muted" style="font-size: 12px">
            Wiki 在线检索「{{ searchQuery }}」命中 {{ wikiSearchHits.length }} 篇页面
          </div>
          <button
            v-if="wikiSearchHits.length > 0"
            type="button"
            class="ghost"
            style="padding: 3px 10px; font-size: 12px"
            @click="wikiSearchCollapsed = !wikiSearchCollapsed"
          >
            {{ wikiSearchCollapsed ? `展开结果 (${wikiSearchHits.length})` : '收起结果' }}
          </button>
        </div>
        <div v-if="wikiSearchHits.length === 0" class="muted">未在 Wiki 命中任何页面。</div>
        <div v-else-if="!wikiSearchCollapsed" class="search-hits-scroll stack">
          <div
            v-for="hit in wikiSearchHits"
            :key="hit.page_id"
            class="hit-row"
            @click="openWikiPageModal(hit.page_id, selectedWikiConnId, 'read')"
          >
            <div class="row" style="justify-content: space-between; gap: 8px">
              <strong>{{ hit.title }}</strong>
              <div class="row" style="gap: 6px; flex-shrink: 0">
                <span class="badge">{{ hit.space_key }}</span>
                <span v-if="hit.version" class="badge">v{{ hit.version }}</span>
                <code class="muted" style="font-size: 11px">#{{ hit.page_id }}</code>
              </div>
            </div>
            <div v-if="hit.excerpt" class="muted" style="font-size: 12px; margin-top: 4px">{{ hit.excerpt }}</div>
          </div>
        </div>
      </div>

      <div v-if="searchMode === 'local' && hasSearched" class="search-panel stack">
        <div class="row" style="justify-content: space-between; align-items: center; gap: 8px; flex-wrap: wrap">
          <div class="muted" style="font-size: 12px">
            检索「{{ searchQuery }}」命中 {{ searchHits.length }} 篇文档
          </div>
          <button
            v-if="searchHits.length > 0"
            type="button"
            class="ghost"
            style="padding: 3px 10px; font-size: 12px"
            @click="searchPanelCollapsed = !searchPanelCollapsed"
          >
            {{ searchPanelCollapsed ? `展开检索结果 (${searchHits.length})` : '收起结果' }}
          </button>
        </div>
        <div v-if="searchHits.length === 0" class="muted">未命中任何文档。</div>
        <div v-else-if="!searchPanelCollapsed" class="search-hits-scroll stack">
          <div
            v-for="hit in searchHits"
            :key="hit.doc_id"
            class="hit-row"
            :class="{ active: activeDoc?.doc.kb_id === hit.kb_id && activeDoc?.doc.rel_path === hit.rel_path }"
            @click="openSearchHit(hit)"
          >
            <div class="row" style="justify-content: space-between; gap: 8px">
              <strong>{{ hit.title }}</strong>
              <div class="row" style="gap: 6px; flex-shrink: 0">
                <span class="badge">{{ hit.kb_name }}</span>
                <code class="muted" style="font-size: 11px">{{ hit.rel_path }}</code>
              </div>
            </div>
            <div class="muted" style="font-size: 12px; margin-top: 4px">{{ hit.snippet }}</div>
          </div>
        </div>
      </div>
    </div>

    <FloatingToast
      :error="errMsg"
      :notice="noticeMsg"
      @clear-error="errMsg = ''"
      @clear-notice="noticeMsg = ''"
    />

    <!-- Empty State -->
    <div v-if="bases.length === 0" class="card stack" style="align-items: center; padding: 48px 16px">
      <p class="muted" style="margin: 0">尚未挂载任何知识库。</p>
      <button class="primary" @click="emit('open-settings')">
        前往「接入与设置 → 知识库」添加本地目录或远端 Git 仓库
      </button>
    </div>

    <!-- Main Two-Column Directory Tree + Reader/Editor or Graph -->
    <div v-else ref="readerLayoutRef" class="kb-layout">
      <aside class="card stack sidebar-col">
        <div class="row">
          <select
            :value="selectedKBId"
            style="flex: 1; min-width: 0"
            @change="selectKB(($event.target as HTMLSelectElement).value)"
          >
            <option v-for="kb in bases" :key="kb.id" :value="kb.id">
              {{ kb.name }} ({{ kb.doc_count }})
            </option>
          </select>
          <button :disabled="syncing" @click="syncCurrentKB">
            {{ syncing ? '同步…' : '同步' }}
          </button>
        </div>

        <div v-if="activeKB" class="row" style="flex-wrap: wrap">
          <span class="badge">
            {{ activeKB.source_type === 'local_dir' ? '本地目录' : activeKB.source_type === 'wiki' ? 'Wiki 空间' : '远端 Git' }}
          </span>
          <span class="badge">{{ activeKB.source_type === 'wiki' ? '镜像同步' : activeKB.readonly ? '只读' : '可编辑' }}</span>
          <span v-if="activeKB.last_commit_sha" class="badge">
            <code>{{ activeKB.last_commit_sha.slice(0, 12) }}</code>
          </span>
        </div>

        <div class="row" style="gap: 6px">
          <input
            v-model="treeFilter"
            placeholder="过滤目录或文档名…"
            style="flex: 1; min-width: 0; font-size: 12px; padding: 5px 8px"
          />
          <button class="ghost tree-tool-btn" title="全部展开" @click="expandAllDirs">展开</button>
          <button class="ghost tree-tool-btn" title="全部折叠" @click="collapseAllDirs">折叠</button>
        </div>

        <button
          v-if="canEditActiveKB"
          class="primary"
          @click="openNewDocInDir()"
        >
          {{ showNewDoc ? '取消新建' : '+ 新建文档' }}
        </button>

        <div class="doc-tree">
          <template v-for="row in visibleTreeRows" :key="row.key">
            <div
              v-if="row.kind === 'dir'"
              class="tree-row dir-row"
              :style="{ paddingLeft: `${row.depth * 14 + 8}px` }"
              @click="toggleDir(row.path)"
            >
              <span class="caret">{{ row.expanded ? '▾' : '▸' }}</span>
              <span class="dir-icon" aria-hidden="true">📁</span>
              <span class="tree-name" :title="row.path">{{ row.name }}</span>
              <span class="dir-count">{{ row.docCount }}</span>
              <button
                v-if="canEditActiveKB"
                class="ghost dir-add-btn"
                :title="`在 ${row.path}/ 下新建文档`"
                @click.stop="openNewDocInDir(row.path)"
              >
                +
              </button>
            </div>

            <div
              v-else
              class="tree-row file-row"
              :class="{ selected: activeDoc?.doc.rel_path === row.path && !showNewDoc && workspaceMode === 'doc' }"
              :style="{ paddingLeft: `${row.depth * 14 + 20}px` }"
              :title="row.path"
              @click="row.doc && openDoc(row.doc.kb_id, row.doc.rel_path)"
            >
              <span class="file-dot"></span>
              <span class="tree-name">{{ row.name }}</span>
              <span v-if="isHtmlDocPath(row.path)" class="file-kind-pill">HTML</span>
            </div>
          </template>

          <p v-if="visibleTreeRows.length === 0" class="muted" style="text-align: center; padding: 16px 0">
            {{ docs.length === 0 ? '该知识库暂无可索引文档（支持 Markdown / HTML / 文本）。' : '未匹配到符合过滤条件的目录或文档。' }}
          </p>
        </div>
      </aside>

      <!-- Right Pane: Per-KB Knowledge Graph -->
      <section v-if="workspaceMode === 'graph'" class="stack" style="min-width: 0">
        <KnowledgeGraphView
          :graph="kbGraph"
          :active-doc-path="activeDoc?.doc.rel_path"
          :loading="loadingGraph"
          @open-doc="openFromGraph"
          @refresh="loadGraph(selectedKBId)"
        />
      </section>

      <!-- Right Pane: Document Reader / Split Editor -->
      <section v-else class="card stack doc-main-col">
        <!-- New Doc Form -->
        <template v-if="showNewDoc && canEditActiveKB">
          <div class="row" style="justify-content: space-between">
            <strong>在「{{ activeKB?.name }}」中新建文档</strong>
            <button class="primary" :disabled="saving" @click="createNewDoc">
              {{
                saving
                  ? activeKB?.source_type === 'remote_git'
                    ? '提交并推送中…'
                    : '创建中…'
                  : activeKB?.source_type === 'remote_git'
                    ? '创建并推送到远端'
                    : '创建并索引'
              }}
            </button>
          </div>
          <input
            v-model="newDocForm.path"
            placeholder="相对路径（支持自动创建多级目录），例如 architecture/adr-001.md 或 reports/matrix.html"
          />
          <textarea
            v-model="newDocForm.content"
            rows="20"
            class="md-editor"
            placeholder="输入 Markdown 或独立 HTML 文档内容…"
          ></textarea>
        </template>

        <!-- Active Doc Reader / Split / Edit -->
        <template v-else-if="activeDoc">
          <div class="row doc-header">
            <div class="stack" style="gap: 4px; min-width: 0; flex: 1">
              <h3 style="margin: 0; font-size: 17px">{{ activeDoc.doc.title }}</h3>
              <div class="row breadcrumb-row">
                <template v-for="(crumb, idx) in activeBreadcrumbs" :key="crumb.dirPath">
                  <span v-if="idx > 0" class="muted">/</span>
                  <button
                    v-if="!crumb.isFile"
                    class="ghost crumb-btn"
                    @click="expandAncestors(activeDoc.doc.rel_path)"
                  >
                    {{ crumb.label }}
                  </button>
                  <code v-else style="font-size: 12px">{{ crumb.label }}</code>
                </template>
                <span class="muted" style="font-size: 11px">· {{ activeDoc.doc.size_bytes }} bytes</span>
              </div>
            </div>

            <div class="row" style="flex-wrap: wrap; gap: 6px">
              <div class="mode-switch">
                <button
                  :class="{ active: docViewMode === 'read' }"
                  @click="docViewMode = 'read'"
                >
                  阅读
                </button>
                <button
                  v-if="canEditActiveKB"
                  :class="{ active: docViewMode === 'split' }"
                  @click="docViewMode = 'split'"
                >
                  分栏
                </button>
                <button
                  :class="{ active: docViewMode === 'edit' }"
                  @click="docViewMode = 'edit'"
                >
                  {{ canEditActiveKB ? '编辑' : '源码' }}
                </button>
              </div>

              <button
                v-if="docViewMode === 'read' && isActiveHtmlDoc"
                class="ghost"
                style="font-size: 12px"
                @click="htmlFullscreen = true"
              >
                全屏预览
              </button>

              <button
                v-if="docViewMode === 'read' && renderedDoc.toc.length"
                class="ghost"
                style="font-size: 12px"
                @click="showToc = !showToc"
              >
                {{ showToc ? '隐藏大纲' : '显示大纲' }}
              </button>

              <template v-if="activeWikiMeta">
                <a
                  v-if="activeWikiMeta.webUrl"
                  :href="activeWikiMeta.webUrl"
                  target="_blank"
                  rel="noopener"
                  class="btn ghost"
                  style="font-size: 12px; text-decoration: none"
                >
                  原站打开 ↗
                </a>
                <button
                  class="primary"
                  style="font-size: 12px"
                  @click="openWikiPageModal(activeWikiMeta.pageId, activeWikiMeta.connectionId, 'edit')"
                >
                  在线编辑回写 Wiki
                </button>
              </template>
              <span v-else-if="!canEditActiveKB" class="badge">只读</span>
              <button
                v-else
                class="primary"
                :disabled="saving || !dirty"
                @click="saveCurrentDoc"
              >
                {{
                  saving
                    ? activeKB?.source_type === 'remote_git'
                      ? '变基并推送中…'
                      : '保存中…'
                    : dirty
                      ? activeKB?.source_type === 'remote_git'
                        ? '保存并推送'
                        : '保存'
                      : '已保存'
                }}
              </button>
            </div>
          </div>

          <!-- 1A. Standalone HTML Sandboxed Reading Mode -->
          <div v-if="docViewMode === 'read' && isActiveHtmlDoc" class="html-reader-wrap">
            <iframe
              class="html-sandbox-frame"
              sandbox="allow-scripts allow-downloads"
              referrerpolicy="no-referrer"
              :srcdoc="htmlPreviewDoc"
              :title="activeDoc.doc.title"
            ></iframe>
            <div v-if="activeBacklinks.length" class="backlinks-card html-backlinks stack">
              <strong style="font-size: 13px">反向链接 ({{ activeBacklinks.length }})</strong>
              <div class="row" style="flex-wrap: wrap; gap: 6px">
                <button
                  v-for="bl in activeBacklinks"
                  :key="bl.relPath"
                  class="backlink-chip"
                  :title="bl.relPath"
                  @click="activeKB && openDoc(activeKB.id, bl.relPath)"
                >
                  ↖ {{ bl.title }}
                </button>
              </div>
            </div>
          </div>

          <!-- 1B. Markdown Reading Mode (Markdown Render + Frontmatter Card + Right TOC + Backlinks) -->
          <div
            v-else-if="docViewMode === 'read'"
            class="reader-grid"
            :class="{ 'with-toc': showToc && tocItems.length > 0 }"
          >
            <div ref="previewPaneRef" class="reader-body stack" @scroll.passive="updateActiveTocHeading">
              <!-- Frontmatter Properties Card -->
              <div v-if="renderedDoc.frontmatter.length" class="fm-card">
                <button class="fm-head" @click="showFrontmatter = !showFrontmatter">
                  <span>{{ showFrontmatter ? '▾' : '▸' }} 文档属性 ({{ renderedDoc.frontmatter.length }})</span>
                </button>
                <div v-if="showFrontmatter" class="fm-grid">
                  <template v-for="field in renderedDoc.frontmatter" :key="field.key">
                    <div class="fm-key" :title="field.key">{{ field.key }}</div>
                    <div class="fm-val">
                      <details v-if="field.block" class="fm-block">
                        <summary class="fm-block-summary">展开结构化配置 ({{ field.block.split('\n').length }} 行)</summary>
                        <pre class="fm-code">{{ field.block }}</pre>
                      </details>
                      <template v-else-if="Array.isArray(field.value)">
                        <span v-for="tag in field.value" :key="tag" class="fm-pill">{{ tag }}</span>
                        <span v-if="field.value.length === 0" class="muted">-</span>
                      </template>
                      <span v-else>{{ field.value || '-' }}</span>
                    </div>
                  </template>
                </div>
              </div>

              <!-- Rendered Markdown -->
              <article
                class="md-prose"
                v-html="renderedDoc.html"
                @click="onMarkdownClick"
              ></article>

              <!-- Backlinks Footer -->
              <div v-if="activeBacklinks.length" class="backlinks-card stack">
                <strong style="font-size: 13px">反向链接 ({{ activeBacklinks.length }})</strong>
                <div class="row" style="flex-wrap: wrap; gap: 6px">
                  <button
                    v-for="bl in activeBacklinks"
                    :key="bl.relPath"
                    class="backlink-chip"
                    :title="bl.relPath"
                    @click="activeKB && openDoc(activeKB.id, bl.relPath)"
                  >
                    ↖ {{ bl.title }}
                  </button>
                </div>
              </div>
            </div>

            <!-- Right Heading Outline (TOC) -->
            <aside v-if="showToc && tocItems.length" ref="tocRailRef" class="toc-rail" aria-label="目录大纲">
              <div class="toc-header">
                <span class="toc-title">目录大纲</span>
                <span class="toc-count">{{ tocItems.length }}</span>
              </div>
              <nav class="toc-list">
                <button
                  v-for="item in tocItems"
                  :key="item.id"
                  type="button"
                  class="toc-item"
                  :class="[`toc-depth-${item.depth}`, { active: activeTocId === item.id }]"
                  :data-toc-id="item.id"
                  :title="item.text"
                  :style="{ paddingLeft: `${10 + item.depth * 12}px` }"
                  @click="scrollToHeading(item.id)"
                >
                  {{ item.text }}
                </button>
              </nav>
            </aside>
          </div>

          <!-- 2. Split Mode (Live Editor + Live Rendered Preview) -->
          <div v-else-if="docViewMode === 'split' && canEditActiveKB" class="split-grid">
            <textarea
              v-model="editorContent"
              class="md-editor split-editor"
              @input="dirty = true"
            ></textarea>
            <iframe
              v-if="isActiveHtmlDoc"
              class="html-sandbox-frame split-html-frame"
              sandbox="allow-scripts allow-downloads"
              referrerpolicy="no-referrer"
              :srcdoc="htmlPreviewDoc"
              :title="activeDoc.doc.title"
            ></iframe>
            <div v-else ref="previewPaneRef" class="split-preview stack">
              <div v-if="renderedDoc.frontmatter.length" class="fm-card">
                <div class="fm-grid">
                  <template v-for="field in renderedDoc.frontmatter" :key="field.key">
                    <div class="fm-key" :title="field.key">{{ field.key }}</div>
                    <div class="fm-val">
                      <details v-if="field.block" class="fm-block">
                        <summary class="fm-block-summary">展开结构化配置 ({{ field.block.split('\n').length }} 行)</summary>
                        <pre class="fm-code">{{ field.block }}</pre>
                      </details>
                      <template v-else-if="Array.isArray(field.value)">
                        <span v-for="tag in field.value" :key="tag" class="fm-pill">{{ tag }}</span>
                        <span v-if="field.value.length === 0" class="muted">-</span>
                      </template>
                      <span v-else>{{ field.value || '-' }}</span>
                    </div>
                  </template>
                </div>
              </div>
              <article
                class="md-prose"
                v-html="renderedDoc.html"
                @click="onMarkdownClick"
              ></article>
            </div>
          </div>

          <!-- 3. Edit / Raw Source Mode -->
          <template v-else>
            <textarea
              v-if="canEditActiveKB"
              v-model="editorContent"
              rows="26"
              class="md-editor"
              @input="dirty = true"
            ></textarea>
            <pre v-else class="md-readonly">{{ activeDoc.content }}</pre>
          </template>
        </template>

        <div v-else class="muted" style="text-align: center; padding: 48px 0">
          从左侧目录树选择文档浏览，或在上方执行全文检索。
        </div>
      </section>
    </div>

    <!-- Fullscreen Sandboxed HTML Preview Lightbox -->
    <div
      v-if="htmlFullscreen && activeDoc && isActiveHtmlDoc"
      class="mermaid-lightbox"
      @click.stop
    >
      <div class="mermaid-lightbox-bar">
        <span class="mermaid-lightbox-title">{{ activeDoc.doc.title }} · {{ activeDoc.doc.rel_path }}（隔离沙箱预览）</span>
        <div class="row" style="gap: 6px">
          <button type="button" class="primary" @click="htmlFullscreen = false">退出全屏 (Esc)</button>
        </div>
      </div>
      <div class="html-fullscreen-stage">
        <iframe
          class="html-sandbox-frame html-fullscreen-frame"
          sandbox="allow-scripts allow-downloads"
          referrerpolicy="no-referrer"
          :srcdoc="htmlPreviewDoc"
          :title="activeDoc.doc.title"
        ></iframe>
      </div>
    </div>

    <!-- Fullscreen Mermaid Zoom & Pan Lightbox -->
    <div
      v-if="mermaidLightboxOpen"
      class="mermaid-lightbox"
      @click.stop
    >
      <div class="mermaid-lightbox-bar">
        <span class="mermaid-lightbox-title">流程图放大预览 · 滚轮缩放 · 鼠标左键拖拽平移</span>
        <div class="row" style="gap: 6px">
          <button type="button" class="ghost" @click="zoomMermaidBy(-0.25)">−</button>
          <span class="mermaid-zoom-pct">{{ Math.round(mermaidZoom * 100) }}%</span>
          <button type="button" class="ghost" @click="zoomMermaidBy(0.25)">+</button>
          <button type="button" class="ghost" @click="setMermaidActualSize">100%</button>
          <button type="button" class="ghost" @click="resetMermaidFit">适应屏幕</button>
          <button type="button" class="primary" @click="closeMermaidLightbox">关闭 (Esc)</button>
        </div>
      </div>
      <div
        class="mermaid-lightbox-stage"
        :class="{ dragging: mermaidDragging }"
        @wheel="onMermaidWheel"
        @pointerdown="onMermaidPointerDown"
        @pointermove="onMermaidPointerMove"
        @pointerup="onMermaidPointerUp"
        @pointercancel="onMermaidPointerUp"
      >
        <div
          class="mermaid-lightbox-canvas"
          :style="{ transform: `translate(${mermaidPanX}px, ${mermaidPanY}px) scale(${mermaidZoom})` }"
          v-html="mermaidLightboxSvg"
        />
      </div>
    </div>

    <!-- External Wiki Online Read / Edit / Create Modal -->
    <div v-if="wikiModalOpen" class="lg-modal-backdrop" @click.self="wikiModalOpen = false">
      <div class="lg-modal-card" style="max-width: 960px; width: 92vw; max-height: 90vh; display: flex; flex-direction: column">
        <div class="lg-modal-head">
          <div class="row" style="gap: 8px; flex-wrap: wrap; min-width: 0">
            <h3 style="margin: 0">
              {{
                wikiModalMode === 'create'
                  ? '新建 Wiki 页面'
                  : activeWikiPage?.title || 'Wiki 页面'
              }}
            </h3>
            <span v-if="activeWikiPage" class="badge">{{ activeWikiPage.space_key }}</span>
            <span v-if="activeWikiPage" class="badge">v{{ activeWikiPage.version }}</span>
            <span v-if="activeWikiPage" class="badge">#{{ activeWikiPage.page_id }}</span>
            <a
              v-if="activeWikiPage?.web_url"
              :href="activeWikiPage.web_url"
              target="_blank"
              rel="noopener"
              style="font-size: 12px"
            >
              原站查看 ↗
            </a>
          </div>
          <div class="row" style="gap: 6px">
            <template v-if="activeWikiPage && wikiModalMode !== 'create'">
              <button
                :class="{ primary: wikiModalMode === 'read' }"
                @click="wikiModalMode = 'read'"
              >
                预览
              </button>
              <button
                :class="{ primary: wikiModalMode === 'edit' }"
                @click="wikiModalMode = 'edit'"
              >
                编辑回写
              </button>
            </template>
            <button class="ghost" @click="wikiModalOpen = false">关闭</button>
          </div>
        </div>

        <div class="lg-modal-body stack" style="overflow-y: auto; flex: 1; gap: 12px">
          <div v-if="wikiModalError" style="color: var(--accent-rose); font-size: 13px; padding: 8px 10px; border: 1px solid var(--accent-rose); border-radius: 8px">
            {{ wikiModalError }}
          </div>
          <div v-if="wikiModalLoading" class="muted" style="padding: 24px 0; text-align: center">
            正在从 Wiki 加载最新页面内容…
          </div>

          <template v-else-if="wikiModalMode === 'read' && activeWikiPage">
            <div
              v-if="activeWikiPage.has_complex_macros"
              style="font-size: 12px; padding: 8px 10px; border-radius: 8px; border: 1px solid var(--accent-amber, #d29922); color: var(--accent-amber, #d29922)"
            >
              检测到复杂 Confluence 宏/布局（{{ (activeWikiPage.complex_macros || []).join(', ') }}）。如需修改请切到「编辑回写」并使用原始 Storage XHTML 模式以保留原排版。
            </div>
            <div class="markdown-body" v-html="renderedWikiPreviewHTML" />
          </template>

          <template v-else-if="wikiModalMode === 'create' || wikiModalMode === 'edit'">
            <div v-if="wikiModalMode === 'create'" class="grid-3-even">
              <label v-if="wikiConnections.length > 1" class="field">
                <span>Wiki 连接</span>
                <select v-model="wikiEditForm.connection_id">
                  <option v-for="wc in wikiConnections" :key="wc.id" :value="wc.id">{{ wc.name }}</option>
                </select>
              </label>
              <label class="field">
                <span>目标空间 Key（必填）</span>
                <input v-model="wikiEditForm.space_key" placeholder="例如：ENG" />
              </label>
              <label class="field">
                <span>父页面 ID（可选）</span>
                <input v-model="wikiEditForm.parent_page_id" placeholder="留空创建到空间顶层" />
              </label>
            </div>

            <div class="grid-even">
              <label class="field">
                <span>页面标题</span>
                <input v-model="wikiEditForm.title" placeholder="输入 Wiki 页面标题" />
              </label>
              <label class="field">
                <span>编辑格式</span>
                <select
                  :value="wikiEditForm.content_format"
                  @change="switchWikiEditFormat(($event.target as HTMLSelectElement).value as 'markdown' | 'storage')"
                >
                  <option value="markdown">Markdown（自动转为 Confluence XHTML）</option>
                  <option value="storage">原始 Storage XHTML（保留复杂宏）</option>
                </select>
              </label>
            </div>

            <div
              v-if="wikiModalMode === 'edit' && activeWikiPage?.has_complex_macros && wikiEditForm.content_format === 'markdown'"
              class="stack"
              style="gap: 6px; font-size: 12px; padding: 8px 10px; border-radius: 8px; border: 1px solid var(--accent-amber, #d29922); color: var(--accent-amber, #d29922)"
            >
              <span>
                警告：当前页面包含复杂宏（{{ (activeWikiPage.complex_macros || []).join(', ') }}），直接用 Markdown 保存会被拦截以防破坏排版；推荐切换上方「编辑格式」为「原始 Storage XHTML」。
              </span>
              <label class="row" style="gap: 6px; cursor: pointer">
                <input v-model="wikiEditForm.force_overwrite_macros" type="checkbox" style="width: auto" />
                <span>我确认知晓风险，仍以 Markdown 强制覆盖原页面</span>
              </label>
            </div>

            <textarea
              v-model="wikiEditForm.content"
              rows="18"
              class="md-editor"
              :placeholder="wikiEditForm.content_format === 'storage' ? '输入 Confluence Storage XHTML…' : '输入 Markdown 正文…'"
            />

            <label v-if="wikiModalMode === 'edit'" class="field">
              <span>版本变更说明（可选）</span>
              <input v-model="wikiEditForm.version_message" placeholder="例如：补充部署与验收说明" />
            </label>
          </template>
        </div>

        <div v-if="wikiModalMode === 'create' || wikiModalMode === 'edit'" class="lg-modal-foot">
          <button class="ghost" @click="wikiModalOpen = false">取消</button>
          <button class="primary" :disabled="wikiModalSaving" @click="submitWikiModal">
            {{
              wikiModalSaving
                ? '提交中…'
                : wikiModalMode === 'create'
                  ? '创建到 Wiki'
                  : `保存回写 Wiki（基于 v${activeWikiPage?.version || 0}）`
            }}
          </button>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.kb-shell {
  display: flex;
  flex-direction: column;
  gap: 14px;
  height: calc(100vh - 98px);
}
.kb-top-bar {
  flex-shrink: 0;
  padding: 12px 16px;
  border: 1px solid var(--hairline);
}
.kb-layout {
  flex: 1;
  min-height: 0;
  display: grid;
  grid-template-columns: 320px minmax(0, 1fr);
  gap: 16px;
  align-items: stretch;
}
.sidebar-col {
  height: 100%;
  min-height: 0;
  gap: 8px;
  overflow: hidden;
  border: 1px solid var(--hairline);
}
.doc-main-col {
  min-width: 0;
  height: 100%;
  min-height: 0;
  overflow: hidden;
  border: 1px solid var(--hairline);
}
.doc-header {
  flex-shrink: 0;
  justify-content: space-between;
  align-items: flex-start;
  flex-wrap: wrap;
  gap: 10px;
  border-bottom: 1px solid var(--border-subtle);
  padding-bottom: 10px;
}
.mode-switch {
  display: inline-flex;
  border: none;
  border-radius: 8px;
  overflow: hidden;
  background: var(--bg-surface);
}
.mode-switch button {
  border: none;
  border-radius: 0;
  padding: 5px 12px;
  font-size: 13px;
  background: transparent;
}
.mode-switch button.active {
  background: var(--bg-active-strong);
  color: var(--text-primary);
}
.search-panel {
  border-top: 1px solid var(--hairline);
  padding-top: 12px;
}
.search-hits-scroll {
  max-height: 300px;
  overflow-y: auto;
  padding-right: 4px;
  gap: 6px;
}
.hit-row {
  border: 1px solid transparent;
  border-bottom: 1px solid var(--hairline);
  border-radius: 8px;
  padding: 10px 12px;
  cursor: pointer;
  background: var(--bg-surface);
}
.hit-row:hover {
  background: var(--bg-active);
}
.hit-row.active {
  background: var(--bg-active);
  border-color: color-mix(in srgb, var(--accent-primary) 42%, var(--hairline));
}
.tree-tool-btn {
  padding: 4px 7px;
  font-size: 11px;
  white-space: nowrap;
}
.doc-tree {
  flex: 1;
  min-height: 0;
  overflow-y: auto;
  overflow-x: hidden;
  display: flex;
  flex-direction: column;
  gap: 2px;
  border-top: 1px solid var(--border-subtle);
  padding-top: 6px;
}
.tree-row {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 5px 8px;
  border-radius: 6px;
  cursor: pointer;
  user-select: none;
  font-size: 13px;
  line-height: 1.35;
}
.dir-row {
  color: var(--text-primary);
  font-weight: 500;
}
.dir-row:hover {
  background: var(--bg-subtle);
}
.caret {
  width: 12px;
  font-size: 11px;
  color: var(--text-secondary);
  flex-shrink: 0;
  text-align: center;
}
.dir-icon {
  font-size: 12px;
  flex-shrink: 0;
  opacity: 0.85;
}
.dir-count {
  font-size: 11px;
  color: var(--text-secondary);
  margin-left: auto;
  padding: 0 5px;
  border-radius: 999px;
  background: var(--bg-subtle);
  flex-shrink: 0;
}
.dir-add-btn {
  padding: 0 5px;
  font-size: 13px;
  line-height: 1.2;
  opacity: 0.45;
  flex-shrink: 0;
}
.dir-row:hover .dir-add-btn {
  opacity: 1;
  color: var(--accent-cyan);
}
.file-row {
  color: var(--text-secondary);
  border: 1px solid transparent;
}
.file-row:hover {
  background: var(--bg-subtle);
  color: var(--text-primary);
}
.file-row.selected {
  border-color: var(--accent-cyan);
  background: var(--bg-active);
  color: var(--text-primary);
}
.file-dot {
  width: 5px;
  height: 5px;
  border-radius: 50%;
  background: var(--text-secondary);
  flex-shrink: 0;
}
.file-row.selected .file-dot {
  background: var(--accent-cyan);
}
.tree-name {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  flex: 1;
  min-width: 0;
}
.file-kind-pill {
  font-size: 10px;
  font-weight: 600;
  line-height: 1.3;
  padding: 1px 5px;
  border-radius: 4px;
  background: var(--bg-subtle);
  color: var(--accent-cyan);
  flex-shrink: 0;
}
.html-reader-wrap {
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.html-sandbox-frame {
  flex: 1;
  min-height: 460px;
  width: 100%;
  height: 100%;
  border: 1px solid var(--hairline);
  border-radius: 8px;
  background: #ffffff;
}
.split-html-frame {
  min-height: 0;
}
.html-backlinks {
  margin-top: 0;
  padding-top: 10px;
  flex-shrink: 0;
}
.html-fullscreen-stage {
  flex: 1;
  min-height: 0;
  padding: 12px;
  display: flex;
}
.html-fullscreen-frame {
  min-height: 0;
  border-radius: 6px;
}
.breadcrumb-row {
  flex-wrap: wrap;
  gap: 4px;
  font-size: 12px;
}
.crumb-btn {
  padding: 1px 4px;
  font-size: 12px;
  color: var(--accent-cyan);
}

/* Reader + TOC Layout */
.reader-grid {
  flex: 1;
  min-height: 0;
  display: grid;
  grid-template-columns: 1fr;
  gap: 16px;
  align-items: stretch;
  overflow: hidden;
}
.reader-grid.with-toc {
  grid-template-columns: minmax(0, 1fr) 228px;
}
.reader-body {
  min-width: 0;
  height: 100%;
  min-height: 0;
  overflow-y: auto;
  overflow-x: hidden;
  padding-right: 6px;
}
.toc-rail {
  border-left: 1px solid var(--border-subtle);
  padding: 2px 0 6px 12px;
  height: 100%;
  min-height: 0;
  overflow-y: auto;
  overflow-x: hidden;
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.toc-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 0 6px 4px 10px;
  border-bottom: 1px solid var(--border-subtle);
}
.toc-title {
  font-size: 12px;
  font-weight: 600;
  letter-spacing: 0.04em;
  color: var(--text-secondary);
}
.toc-count {
  font-size: 11px;
  color: var(--text-muted);
  background: var(--bg-subtle);
  padding: 1px 6px;
  border-radius: 999px;
}
.toc-list {
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.toc-item {
  display: block;
  width: 100%;
  position: relative;
  text-align: left;
  justify-content: flex-start;
  background: transparent;
  border: none;
  padding: 5px 8px 5px 10px;
  font-size: 12.5px;
  font-weight: 400;
  line-height: 1.4;
  color: var(--text-secondary);
  border-radius: 6px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  transition: background 0.14s ease, color 0.14s ease;
}
.toc-item.toc-depth-0 {
  font-size: 13px;
  font-weight: 600;
  color: var(--text-primary);
  margin-top: 4px;
}
.toc-item.toc-depth-0:first-child {
  margin-top: 0;
}
.toc-item.toc-depth-1 {
  font-size: 12.5px;
  font-weight: 500;
  color: var(--text-secondary);
}
.toc-item.toc-depth-2 {
  font-size: 12px;
  font-weight: 400;
  color: var(--text-secondary);
}
.toc-item.toc-depth-3 {
  font-size: 11.5px;
  font-weight: 400;
  color: var(--text-muted);
}
.toc-item:hover {
  background: var(--bg-subtle);
  color: var(--text-primary);
}
.toc-item.active {
  background: var(--bg-active);
  color: var(--accent-primary);
  font-weight: 600;
}
.toc-item.active::before {
  content: '';
  position: absolute;
  left: 0;
  top: 5px;
  bottom: 5px;
  width: 2.5px;
  border-radius: 2px;
  background: var(--accent-primary);
}

/* Frontmatter Properties Card */
.fm-card {
  border: none;
  border-radius: 10px;
  background: var(--bg-surface);
  padding: 12px 14px;
}
.fm-head {
  background: transparent;
  border: none;
  padding: 0;
  font-size: 13px;
  font-weight: 600;
  color: var(--text-secondary);
  cursor: pointer;
}
.fm-grid {
  display: grid;
  grid-template-columns: minmax(150px, 210px) minmax(0, 1fr);
  gap: 8px 16px;
  margin-top: 10px;
  font-size: 13px;
  align-items: start;
}
.fm-key {
  color: var(--text-muted);
  font-family: var(--font-mono);
  min-width: 0;
  overflow-wrap: anywhere;
  word-break: break-word;
  line-height: 1.45;
}
.fm-val {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  color: var(--text-primary);
  min-width: 0;
  word-break: break-word;
  overflow-wrap: anywhere;
  line-height: 1.45;
}
.fm-block {
  width: 100%;
  min-width: 0;
}
.fm-block-summary {
  cursor: pointer;
  color: var(--accent-primary);
  font-size: 12px;
  user-select: none;
}
.fm-code {
  margin: 6px 0 0;
  padding: 8px 10px;
  border-radius: 6px;
  background: var(--bg-canvas);
  border: 1px solid var(--hairline);
  font-family: var(--font-mono);
  font-size: 12px;
  line-height: 1.5;
  white-space: pre-wrap;
  word-break: break-word;
  overflow-x: auto;
  max-height: 280px;
  overflow-y: auto;
}
.fm-pill {
  font-size: 12px;
  padding: 2px 9px;
  border-radius: 999px;
  background: var(--bg-active);
  border: none;
  color: var(--accent-cyan);
}

/* Backlinks Card */
.backlinks-card {
  border-top: 1px solid var(--hairline);
  padding-top: 14px;
  margin-top: 14px;
}
.backlink-chip {
  font-size: 13px;
  padding: 5px 12px;
  border-radius: 6px;
  background: var(--bg-active);
  border: none;
  color: var(--accent-link);
}
.backlink-chip:hover {
  background: var(--bg-active-strong);
}

/* Split Editor + Live Preview */
.split-grid {
  flex: 1;
  min-height: 0;
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 12px;
}
.split-editor {
  height: 100%;
  min-height: 0;
  resize: none;
}
.split-preview {
  height: 100%;
  min-height: 0;
  overflow-y: auto;
  overflow-x: hidden;
  padding: 14px 18px;
  border-radius: 8px;
  border: 1px solid var(--hairline);
  background: var(--bg-surface);
}

/* Rendered Markdown Typography (Adaptive Light / Dark Prose) */
.md-prose {
  color: var(--prose-body);
  font-size: 14px;
  line-height: 1.72;
  word-break: break-word;
}
.md-prose :deep(h1),
.md-prose :deep(h2),
.md-prose :deep(h3),
.md-prose :deep(h4) {
  color: var(--prose-heading);
  margin: 1.2em 0 0.55em;
  line-height: 1.35;
  scroll-margin-top: 12px;
}
.md-prose :deep(h1) {
  font-size: 1.45em;
  border-bottom: 1px solid var(--border-subtle);
  padding-bottom: 6px;
}
.md-prose :deep(h2) {
  font-size: 1.22em;
  border-bottom: 1px solid var(--border-subtle);
  padding-bottom: 4px;
}
.md-prose :deep(h3) {
  font-size: 1.08em;
}
.md-prose :deep(p) {
  margin: 0.65em 0;
}
.md-prose :deep(ul),
.md-prose :deep(ol) {
  padding-left: 1.5em;
  margin: 0.5em 0;
}
.md-prose :deep(li) {
  margin: 0.25em 0;
}
.md-prose :deep(blockquote) {
  margin: 0.8em 0;
  padding: 6px 12px;
  border-left: 3px solid var(--accent-cyan);
  background: var(--prose-quote-bg);
  color: var(--prose-quote-text);
  border-radius: 0 6px 6px 0;
}
.md-prose :deep(code) {
  font-family: var(--font-mono);
  font-size: 0.88em;
  padding: 1px 5px;
  border-radius: 4px;
  background: var(--code-inline-bg);
  color: var(--text-code);
}
.md-prose :deep(pre) {
  background: var(--bg-code);
  border: 1px solid var(--hairline);
  border-radius: 8px;
  padding: 14px 16px;
  overflow-x: auto;
  margin: 0.8em 0;
}
.md-prose :deep(pre code) {
  background: transparent;
  padding: 0;
  font-size: 12.5px;
  line-height: 1.55;
}
.md-prose :deep(.mermaid-diagram) {
  position: relative;
  margin: 1em 0;
  padding: 20px 16px 16px;
  border-radius: 10px;
  border: 1px solid var(--hairline);
  background: var(--bg-code);
  overflow-x: auto;
  display: flex;
  justify-content: center;
  cursor: zoom-in;
  transition: border-color 0.16s ease;
}
.md-prose :deep(.mermaid-diagram:hover) {
  border-color: var(--accent-primary, var(--accent-cyan));
}
.md-prose :deep(.mermaid-zoom-badge) {
  position: absolute;
  top: 8px;
  right: 10px;
  font-size: 11px;
  padding: 2px 8px;
  border-radius: 999px;
  background: var(--bg-elevated);
  border: 1px solid var(--hairline);
  color: var(--text-secondary);
  opacity: 0.72;
  pointer-events: none;
  transition: opacity 0.16s ease, color 0.16s ease, border-color 0.16s ease;
}
.md-prose :deep(.mermaid-diagram:hover .mermaid-zoom-badge) {
  opacity: 1;
  color: var(--accent-primary, var(--accent-cyan));
  border-color: var(--accent-primary, var(--accent-cyan));
}
.md-prose :deep(.mermaid-diagram svg) {
  max-width: 100%;
  height: auto;
}
.mermaid-lightbox {
  position: fixed;
  inset: 0;
  z-index: 1200;
  background: rgba(5, 10, 20, 0.84);
  backdrop-filter: blur(8px);
  display: flex;
  flex-direction: column;
}
.mermaid-lightbox-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 12px 20px;
  background: var(--bg-surface);
  border-bottom: 1px solid var(--hairline);
  flex-wrap: wrap;
}
.mermaid-lightbox-title {
  font-size: 13px;
  font-weight: 500;
  color: var(--text-secondary);
}
.mermaid-zoom-pct {
  min-width: 48px;
  text-align: center;
  font-size: 12.5px;
  font-family: var(--font-mono);
  color: var(--text-primary);
}
.mermaid-lightbox-stage {
  flex: 1;
  min-height: 0;
  overflow: hidden;
  display: flex;
  align-items: center;
  justify-content: center;
  cursor: grab;
  user-select: none;
  touch-action: none;
}
.mermaid-lightbox-stage.dragging {
  cursor: grabbing;
}
.mermaid-lightbox-canvas {
  transform-origin: center center;
  will-change: transform;
  padding: 24px;
  border-radius: 12px;
  background: var(--bg-code);
  border: 1px solid var(--hairline);
  box-shadow: 0 24px 64px rgba(0, 0, 0, 0.45);
}
.md-prose :deep(.mermaid-error-block) {
  border-color: rgba(245, 158, 11, 0.5);
}
.md-prose :deep(.mermaid-error-note) {
  margin: -4px 0 10px;
  font-size: 12px;
  color: var(--accent-amber, #f59e0b);
}
.md-prose :deep(table) {
  width: 100%;
  border-collapse: collapse;
  margin: 0.9em 0;
  font-size: 13px;
}
.md-prose :deep(th),
.md-prose :deep(td) {
  border: 1px solid var(--border-subtle);
  padding: 6px 10px;
  text-align: left;
}
.md-prose :deep(th) {
  background: var(--prose-table-head-bg);
  color: var(--prose-heading);
  font-weight: 600;
}
.md-prose :deep(hr) {
  border: none;
  border-top: 1px solid var(--border-subtle);
  margin: 1.2em 0;
}
.md-prose :deep(a) {
  color: var(--accent-cyan);
  text-decoration: none;
}
.md-prose :deep(a:hover) {
  text-decoration: underline;
}
.md-prose :deep(a.wiki-link) {
  color: var(--prose-wiki-color);
  background: var(--prose-wiki-bg);
  padding: 0 4px;
  border-radius: 4px;
  border-bottom: 1px dashed var(--prose-wiki-border);
}
.md-prose :deep(a.wiki-link:hover) {
  background: var(--prose-wiki-bg-hover);
  text-decoration: none;
}
.md-prose :deep(a.wiki-link.unresolved) {
  color: var(--text-muted);
  background: var(--bg-subtle);
  border-bottom-color: var(--hairline-strong);
}
.md-editor {
  flex: 1;
  min-height: 0;
  width: 100%;
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
  font-size: 13px;
  line-height: 1.55;
  resize: none;
}
.md-readonly {
  flex: 1;
  min-height: 0;
  margin: 0;
  padding: 16px;
  border-radius: 8px;
  border: 1px solid var(--hairline);
  background: var(--bg-surface);
  white-space: pre-wrap;
  word-break: break-word;
  font-family: var(--font-mono);
  font-size: 13px;
  line-height: 1.65;
  overflow-y: auto;
  overflow-x: hidden;
}
@media (max-width: 1080px) {
  .kb-shell {
    height: auto;
  }
  .kb-layout,
  .reader-grid.with-toc,
  .split-grid {
    grid-template-columns: 1fr;
  }
  .sidebar-col,
  .doc-main-col,
  .reader-grid,
  .reader-body,
  .toc-rail {
    height: auto;
    overflow: visible;
  }
  .doc-tree {
    max-height: 360px;
  }
  .split-grid {
    height: auto;
  }
  .split-editor,
  .split-preview {
    height: 420px;
  }
}
</style>
