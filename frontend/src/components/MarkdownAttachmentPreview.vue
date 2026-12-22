<script setup lang="ts">
/**
 * MarkdownAttachmentPreview — Markdown 附件正文渲染与 Mermaid 流程图灯箱预览组件
 *
 * 契约边界：
 * - Props：`attachment` 目标附件元信息；`mode`（`'inline' | 'modal'`，默认 `'inline'`，仅 modal 模式展示右侧目录大纲 TOC）。
 * - Emits：无（内部闭环处理远程拉取、模块级内容缓存、Mermaid 异步渲染与全屏缩放平移灯箱）。
 */
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import { attachmentAccessURL } from '../api/client'
import type { Attachment } from '../types/models'
import { renderKnowledgeMarkdown } from '../utils/markdown'
import { renderMermaidBlocks } from '../utils/mermaid'
import { useTheme } from '../utils/theme'

// 模块级按附件 ID 缓存原文：在行内预览与放大弹窗之间切换同一附件时免于重复请求后端
const contentCache = new Map<string, string>()

const props = withDefaults(
  defineProps<{
    attachment: Attachment
    mode?: 'inline' | 'modal'
  }>(),
  {
    mode: 'inline',
  },
)

const { isDark } = useTheme()

const loading = ref(false)
const loadError = ref('')
const rawContent = ref('')
const showFrontmatter = ref(true)
const proseRef = ref<HTMLElement | null>(null)
const scrollContainerRef = ref<HTMLElement | null>(null)
const activeTocId = ref('')

// Mermaid Fullscreen Lightbox (zoom + pan)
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

const rendered = computed(() => {
  if (!rawContent.value) {
    return { frontmatter: [], html: '', toc: [] }
  }
  return renderKnowledgeMarkdown(rawContent.value, props.attachment.filename || '', [])
})

async function fetchMarkdown() {
  const att = props.attachment
  if (!att?.id || !att.download_url) return
  loadError.value = ''
  const cached = contentCache.get(att.id)
  if (cached !== undefined) {
    rawContent.value = cached
    return
  }
  loading.value = true
  try {
    const resp = await fetch(attachmentAccessURL(att.download_url))
    if (!resp.ok) {
      throw new Error(`加载失败 (HTTP ${resp.status})`)
    }
    const text = await resp.text()
    contentCache.set(att.id, text)
    // 校验当前活跃附件 ID，防止快速切换附件时先发后至的响应覆盖最新内容
    if (props.attachment.id === att.id) {
      rawContent.value = text
    }
  } catch (err) {
    if (props.attachment.id === att.id) {
      loadError.value = err instanceof Error ? err.message : '无法读取 Markdown 附件内容'
    }
  } finally {
    if (props.attachment.id === att.id) {
      loading.value = false
    }
  }
}

async function syncMermaid() {
  await nextTick()
  if (proseRef.value) {
    await renderMermaidBlocks(proseRef.value, isDark.value)
  }
}

watch(
  () => props.attachment.id,
  () => {
    void fetchMarkdown()
  },
  { immediate: true },
)

// flush: 'post' 确保 v-html 已将最新 Markdown DOM 落盘后再扫描渲染 Mermaid；
// 同时订阅 isDark，保证深浅色主题切换时图表自动按新主题重绘
watch(
  () => [rendered.value.html, isDark.value] as const,
  () => {
    void syncMermaid()
  },
  { flush: 'post' },
)

function openMermaidLightbox(diagramEl: HTMLElement) {
  const svgEl = diagramEl.querySelector('svg')
  if (!svgEl) return
  // 克隆 SVG 并显式写入自然尺寸、移除 maxWidth 约束，避免进入灯箱后仍受正文宽度压缩导致放大失真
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

// 纵向长图在默认居中缩放时会把顶部裁出视口，向下补偿初始偏移量使图表起点优先可见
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
  const next = Math.round((mermaidZoom.value + delta) * 100) / 100
  mermaidZoom.value = Math.min(4.5, Math.max(0.25, next))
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

function onMermaidWheel(e: WheelEvent) {
  e.preventDefault()
  e.stopPropagation()
  const factor = e.deltaY < 0 ? 1.12 : 1 / 1.12
  const next = Math.round(mermaidZoom.value * factor * 100) / 100
  mermaidZoom.value = Math.min(4.5, Math.max(0.25, next))
}

function onMermaidPointerDown(e: PointerEvent) {
  if (e.button !== 0) return
  mermaidDragging.value = true
  mermaidDragStartX = e.clientX
  mermaidDragStartY = e.clientY
  mermaidDragOriginX = mermaidPanX.value
  mermaidDragOriginY = mermaidPanY.value
  ;(e.currentTarget as HTMLElement | null)?.setPointerCapture?.(e.pointerId)
}

function onMermaidPointerMove(e: PointerEvent) {
  if (!mermaidDragging.value) return
  mermaidPanX.value = mermaidDragOriginX + (e.clientX - mermaidDragStartX)
  mermaidPanY.value = mermaidDragOriginY + (e.clientY - mermaidDragStartY)
}

function onMermaidPointerUp(e: PointerEvent) {
  if (!mermaidDragging.value) return
  mermaidDragging.value = false
  ;(e.currentTarget as HTMLElement | null)?.releasePointerCapture?.(e.pointerId)
}

function onProseClick(e: MouseEvent) {
  const target = e.target as HTMLElement | null
  if (!target) return
  const diagram = target.closest('.mermaid-diagram') as HTMLElement | null
  if (diagram && diagram.querySelector('svg')) {
    e.preventDefault()
    openMermaidLightbox(diagram)
  }
}

function scrollToHeading(id: string) {
  activeTocId.value = id
  const root = proseRef.value
  if (!root) return
  const el = root.querySelector(`#${CSS.escape(id)}`) as HTMLElement | null
  if (el) {
    el.scrollIntoView({ behavior: 'smooth', block: 'start' })
  }
}

function onKeyDown(e: KeyboardEvent) {
  // 在捕获阶段拦截 Esc 并阻断后续监听器：确保全屏 Mermaid 灯箱打开时按 Esc 仅关闭灯箱，不连带关掉外层附件弹窗
  if (e.key === 'Escape' && mermaidLightboxOpen.value) {
    e.stopImmediatePropagation()
    closeMermaidLightbox()
  }
}

onMounted(() => {
  window.addEventListener('keydown', onKeyDown, true)
})

onUnmounted(() => {
  window.removeEventListener('keydown', onKeyDown, true)
})
</script>

<template>
  <div class="md-att-root" :class="mode === 'modal' ? 'mode-modal' : 'mode-inline'">
    <div v-if="loading" class="md-att-state muted">正在加载 Markdown 文档…</div>
    <div v-else-if="loadError" class="md-att-state md-att-err">{{ loadError }}</div>
    <div
      v-else
      class="md-att-layout"
      :class="{ 'with-toc': mode === 'modal' && rendered.toc.length > 0 }"
    >
      <div ref="scrollContainerRef" class="md-att-scroll stack">
        <!-- Frontmatter Properties Card -->
        <div v-if="rendered.frontmatter.length > 0" class="fm-card">
          <button
            type="button"
            class="fm-head row"
            @click="showFrontmatter = !showFrontmatter"
          >
            <span>{{ showFrontmatter ? '▾' : '▸' }} 文档属性 ({{ rendered.frontmatter.length }})</span>
          </button>
          <div v-if="showFrontmatter" class="fm-grid">
            <template v-for="field in rendered.frontmatter" :key="field.key">
              <span class="fm-key" :title="field.key">{{ field.key }}</span>
              <span class="fm-val">
                <details v-if="field.block" class="fm-block">
                  <summary class="fm-block-summary">展开结构化配置 ({{ field.block.split('\n').length }} 行)</summary>
                  <pre class="fm-code">{{ field.block }}</pre>
                </details>
                <template v-else-if="Array.isArray(field.value)">
                  <span v-for="item in field.value" :key="item" class="fm-pill">{{ item }}</span>
                  <span v-if="field.value.length === 0" class="muted">-</span>
                </template>
                <template v-else>{{ field.value || '-' }}</template>
              </span>
            </template>
          </div>
        </div>

        <!-- Rendered Markdown + Mermaid -->
        <div
          ref="proseRef"
          class="md-prose"
          v-html="rendered.html"
          @click="onProseClick"
        />
      </div>

      <!-- TOC Sidebar in Modal Mode -->
      <aside v-if="mode === 'modal' && rendered.toc.length > 0" class="md-att-toc">
        <div class="toc-title">目录大纲 ({{ rendered.toc.length }})</div>
        <nav class="toc-list">
          <button
            v-for="item in rendered.toc"
            :key="item.id"
            type="button"
            class="toc-item"
            :class="[`toc-depth-${Math.min(item.level, 3)}`, { active: activeTocId === item.id }]"
            :style="{ paddingLeft: `${8 + Math.max(0, item.level - 1) * 12}px` }"
            :title="item.text"
            @click="scrollToHeading(item.id)"
          >
            {{ item.text }}
          </button>
        </nav>
      </aside>
    </div>

    <!-- Mermaid Fullscreen Zoom & Pan Lightbox -->
    <Teleport to="body">
      <div
        v-if="mermaidLightboxOpen"
        class="mermaid-lightbox"
        @click.stop
      >
        <div class="mermaid-lightbox-bar">
          <span class="mermaid-lightbox-title">流程图放大预览 · 滚轮缩放 · 鼠标左键拖拽平移</span>
          <div class="row" style="gap: 6px">
            <button type="button" class="ghost" title="缩小" @click="zoomMermaidBy(-0.2)">−</button>
            <span class="mermaid-zoom-pct">{{ Math.round(mermaidZoom * 100) }}%</span>
            <button type="button" class="ghost" title="放大" @click="zoomMermaidBy(0.2)">+</button>
            <button type="button" class="ghost" @click="setMermaidActualSize">100%</button>
            <button type="button" class="ghost" @click="resetMermaidFit">适应屏幕</button>
            <button type="button" @click="closeMermaidLightbox">关闭 (Esc)</button>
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
    </Teleport>
  </div>
</template>

<style scoped>
.md-att-root {
  width: 100%;
  background: var(--bg-canvas);
}
.md-att-root.mode-inline {
  max-height: 460px;
  overflow-y: auto;
  padding: 16px 20px;
}
.md-att-root.mode-modal {
  height: 100%;
  display: flex;
  flex-direction: column;
  min-height: 0;
}
.md-att-state {
  padding: 28px 20px;
  text-align: center;
  font-size: 13px;
}
.md-att-err {
  color: var(--accent-red, #ef4444);
}
.md-att-layout {
  width: 100%;
  height: 100%;
  min-height: 0;
}
.md-att-root.mode-modal .md-att-layout {
  display: grid;
  grid-template-columns: 1fr;
  flex: 1;
}
.md-att-root.mode-modal .md-att-layout.with-toc {
  grid-template-columns: minmax(0, 1fr) 240px;
}
.md-att-scroll {
  gap: 14px;
  min-width: 0;
}
.md-att-root.mode-modal .md-att-scroll {
  overflow-y: auto;
  padding: 22px 28px;
}
.md-att-toc {
  border-left: 1px solid var(--hairline);
  background: var(--bg-surface);
  padding: 16px 12px;
  overflow-y: auto;
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.toc-title {
  font-size: 12px;
  font-weight: 600;
  color: var(--text-muted);
  padding: 0 8px;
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
  border-radius: 6px;
  padding: 5px 8px;
  font-size: 12.5px;
  font-weight: 400;
  line-height: 1.4;
  color: var(--text-secondary);
  cursor: pointer;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  transition: background 0.14s ease, color 0.14s ease;
}
.toc-item.toc-depth-1 {
  font-size: 13px;
  font-weight: 600;
  color: var(--text-primary);
}
.toc-item.toc-depth-2 {
  font-size: 12.5px;
  font-weight: 500;
  color: var(--text-secondary);
}
.toc-item.toc-depth-3 {
  font-size: 12px;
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
  border: 1px solid var(--hairline);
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
  color: var(--accent-cyan);
}

/* Rendered Markdown Typography */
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
  margin: 1.15em 0 0.55em;
  line-height: 1.35;
  scroll-margin-top: 12px;
}
.md-prose :deep(h1) {
  font-size: 1.42em;
  border-bottom: 1px solid var(--border-subtle);
  padding-bottom: 6px;
}
.md-prose :deep(h2) {
  font-size: 1.2em;
  border-bottom: 1px solid var(--border-subtle);
  padding-bottom: 4px;
}
.md-prose :deep(h3) {
  font-size: 1.06em;
}
.md-prose :deep(p) {
  margin: 0.6em 0;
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
@media (max-width: 900px) {
  .md-att-root.mode-modal .md-att-layout.with-toc {
    grid-template-columns: 1fr;
  }
  .md-att-toc {
    display: none;
  }
}
</style>

<style>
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
</style>
