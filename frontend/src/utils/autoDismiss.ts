import { onBeforeUnmount, watch, type Ref } from 'vue'

/**
 * Automatically clears a string message ref after delayMs (default 3000ms)
 * whenever it transitions to a non-empty value.
 */
export function useAutoDismiss(target: Ref<string>, delayMs = 3000) {
  let timer: ReturnType<typeof setTimeout> | null = null

  const clear = () => {
    if (timer !== null) {
      clearTimeout(timer)
      timer = null
    }
  }

  watch(target, (val) => {
    clear()
    if (val) {
      timer = setTimeout(() => {
        target.value = ''
        timer = null
      }, delayMs)
    }
  })

  onBeforeUnmount(clear)
}
