let mermaidPromise: Promise<typeof import('mermaid')> | null = null
let initializedTheme: 'dark' | 'default' | null = null
let diagramCounter = 0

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
 * Finds all ```mermaid code blocks (`pre > code.language-mermaid`) and any previously
 * rendered `.mermaid-diagram` whose theme differs from current isDark, and renders
 * them into responsive SVG diagrams. Lazy-loads mermaid only when needed.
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
