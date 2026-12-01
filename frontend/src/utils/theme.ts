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
    // ignore storage access restrictions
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

function applyThemeToDOM(resolved: ResolvedTheme) {
  if (typeof document === 'undefined') return
  const root = document.documentElement
  root.dataset.theme = resolved
  root.style.colorScheme = resolved
}

function setPreference(next: ThemePreference) {
  preference.value = next
  try {
    window.localStorage.setItem(STORAGE_KEY, next)
  } catch {
    // ignore storage access restrictions
  }
  applyThemeToDOM(resolvedTheme.value)
}

function handleMediaChange(ev: MediaQueryListEvent) {
  osDark.value = ev.matches
  applyThemeToDOM(resolvedTheme.value)
}

let initialized = false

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

export function useTheme() {
  initTheme()
  return {
    preference,
    resolvedTheme,
    isDark,
    setPreference,
  }
}
