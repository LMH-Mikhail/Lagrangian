/**
 * 全局外观主题状态管理（跟随系统 / 浅色 / 深色）。
 *
 * 持久化与同步契约：
 * - 用户偏好持久化在 `LocalStorage`（key: `lagrangian-theme`），受隐私模式或沙箱限制时安全回退为 `system`；
 * - 实际生效主题同步写入 `document.documentElement.dataset.theme` 与 `style.colorScheme`，驱动 CSS 变量及原生滚动条/表单控件配色；
 * - 在 `main.ts` 挂载前应先调用 `initTheme()`，避免首屏闪烁，并注册系统深浅色切换监听。
 */
import { computed, ref } from 'vue'

export type ThemePreference = 'system' | 'light' | 'dark'
export type ResolvedTheme = 'light' | 'dark'

const STORAGE_KEY = 'lagrangian-theme'

function readStoredPreference(): ThemePreference {
  try {
    const raw = window.localStorage.getItem(STORAGE_KEY)
    if (raw === 'light' || raw === 'dark' || raw === 'system') {
      return raw
    }
  } catch {
    // 浏览器禁用或隔离 LocalStorage 时静默降级为跟随系统
  }
  return 'system'
}

const preference = ref<ThemePreference>(readStoredPreference())
const mediaQuery =
  typeof window !== 'undefined' && typeof window.matchMedia === 'function'
    ? window.matchMedia('(prefers-color-scheme: dark)')
    : null
const osDark = ref<boolean>(mediaQuery ? mediaQuery.matches : true)

const resolvedTheme = computed<ResolvedTheme>(() => {
  if (preference.value === 'system') {
    return osDark.value ? 'dark' : 'light'
  }
  return preference.value
})

const isDark = computed(() => resolvedTheme.value === 'dark')

/** 将解析后的主题同步至根元素属性与原生 `colorScheme`。 */
function applyThemeToDOM(resolved: ResolvedTheme) {
  if (typeof document === 'undefined') return
  const root = document.documentElement
  root.dataset.theme = resolved
  root.style.colorScheme = resolved
}

/** 切换并持久化用户主题偏好，立即生效至 DOM。 */
function setPreference(next: ThemePreference) {
  preference.value = next
  try {
    window.localStorage.setItem(STORAGE_KEY, next)
  } catch {
    // 存储受限时仍保持当前会话内切换生效
  }
  applyThemeToDOM(resolvedTheme.value)
}

function handleMediaChange(ev: MediaQueryListEvent) {
  osDark.value = ev.matches
  applyThemeToDOM(resolvedTheme.value)
}

let initialized = false

/** 幂等初始化主题系统并绑定操作系统配色变更事件（兼容旧版 `addListener`）。 */
export function initTheme() {
  if (initialized) return
  initialized = true
  if (mediaQuery) {
    osDark.value = mediaQuery.matches
    if (typeof mediaQuery.addEventListener === 'function') {
      mediaQuery.addEventListener('change', handleMediaChange)
    } else if (typeof mediaQuery.addListener === 'function') {
      mediaQuery.addListener(handleMediaChange)
    }
  }
  applyThemeToDOM(resolvedTheme.value)
}

/** 供组件消费响应式主题状态（`preference / resolvedTheme / isDark`）与切换方法。 */
export function useTheme() {
  initTheme()
  return {
    preference,
    resolvedTheme,
    isDark,
    setPreference,
  }
}
