/**
 * Mermaid 图表按需懒加载与增量重绘工具。
 *
 * 设计要点：
 * - 仅在容器内确实存在未渲染的 `code.language-mermaid` 或主题已过期的 `.mermaid-diagram` 时动态导入 `mermaid`，避免拖慢首屏；
 * - 强制开启 `securityLevel: 'strict'`，阻断图表源码中内嵌脚本或危险事件处理；
 * - 通过调用方传入的 `isStale` 回调支持竞态取消，防止快速切换文档/主题时旧异步渲染覆盖新 DOM。
 */
let mermaidPromise: Promise<typeof import('mermaid')> | null = null
let initializedTheme: 'dark' | 'default' | null = null
let diagramCounter = 0

/** 懒加载 Mermaid 单例，并在深/浅色主题变化时重新初始化主题配置。 */
async function loadMermaid(isDark: boolean) {
  if (!mermaidPromise) {
    mermaidPromise = import('mermaid')
  }
  const mod = await mermaidPromise
  const m = mod.default
  const theme: 'dark' | 'default' = isDark ? 'dark' : 'default'
  if (initializedTheme !== theme) {
    m.initialize({
      startOnLoad: false,
      securityLevel: 'strict',
      theme,
      flowchart: {
        useMaxWidth: true,
        htmlLabels: true,
        curve: 'basis',
      },
      sequence: {
        useMaxWidth: true,
      },
    })
    initializedTheme = theme
  }
  return m
}

/**
 * 扫描容器内所有未渲染的 ```mermaid 代码块（`pre > code.language-mermaid`）以及与当前主题不一致的已渲染图表，
 * 将其替换为可全屏缩放的响应式 SVG 容器；若语法解析失败则保留原代码块并清理 Mermaid 遗留的临时错误 DOM，同时追加降级提示。
 */
export async function renderMermaidBlocks(
  container: HTMLElement | null,
  isDark: boolean,
  isStale?: () => boolean,
): Promise<void> {
  if (!container) return
  const targetTheme: 'dark' | 'default' = isDark ? 'dark' : 'default'
  const codeBlocks = Array.from(
    container.querySelectorAll<HTMLElement>('pre > code.language-mermaid'),
  )
  const themeStaleDiagrams = Array.from(
    container.querySelectorAll<HTMLElement>('.mermaid-diagram[data-mermaid-source]'),
  ).filter((el) => el.dataset.mermaidTheme !== targetTheme)

  if (codeBlocks.length === 0 && themeStaleDiagrams.length === 0) return

  const mermaid = await loadMermaid(isDark)
  if (isStale?.()) return

  for (const codeEl of codeBlocks) {
    if (isStale?.()) return
    const preEl = codeEl.parentElement
    if (!preEl || !preEl.parentElement) continue
    const source = (codeEl.textContent || '').trim()
    if (!source) continue

    const renderId = `lg-mermaid-${++diagramCounter}`
    try {
      const { svg, bindFunctions } = await mermaid.render(renderId, source)
      if (isStale?.()) return
      const wrapper = document.createElement('div')
      wrapper.className = 'mermaid-diagram'
      wrapper.dataset.mermaidSource = source
      wrapper.dataset.mermaidTheme = targetTheme
      wrapper.setAttribute('title', '点击全屏放大查看（支持滚轮缩放与拖拽）')
      wrapper.innerHTML = `<span class="mermaid-zoom-badge">放大查看</span>${svg}`
      if (bindFunctions) {
        bindFunctions(wrapper)
      }
      preEl.replaceWith(wrapper)
    } catch (err) {
      // Mermaid 渲染抛错时会在 document.body 残留临时 SVG 节点（id 为 `d${renderId}` 或 `${renderId}`），必须主动清理
      const stray = document.getElementById(`d${renderId}`) || document.getElementById(renderId)
      stray?.remove()
      preEl.classList.add('mermaid-error-block')
      const msg = err instanceof Error ? err.message : String(err)
      const note = document.createElement('div')
      note.className = 'mermaid-error-note'
      note.textContent = `Mermaid 渲染失败，已回退源码展示：${msg.slice(0, 160)}`
      preEl.insertAdjacentElement('afterend', note)
    }
  }

  for (const el of themeStaleDiagrams) {
    if (isStale?.()) return
    const source = (el.dataset.mermaidSource || '').trim()
    if (!source) continue
    const renderId = `lg-mermaid-${++diagramCounter}`
    try {
      const { svg, bindFunctions } = await mermaid.render(renderId, source)
      if (isStale?.()) return
      el.dataset.mermaidTheme = targetTheme
      el.innerHTML = `<span class="mermaid-zoom-badge">放大查看</span>${svg}`
      if (bindFunctions) {
        bindFunctions(el)
      }
    } catch {
      const stray = document.getElementById(`d${renderId}`) || document.getElementById(renderId)
      stray?.remove()
    }
  }
}
