/**
 * 消息自动定时清空 Composable。
 * 用于通知/错误提示等短时文案：在内容更新为非空值后启动倒计时清空，并在连续写入时自动重置计时器。
 */
import { onBeforeUnmount, watch, type Ref } from 'vue'

/**
 * 监听目标字符串 `Ref`，每次变为非空值后延迟 `delayMs`（默认 3000ms）自动置空；
 * 组件卸载前主动清理定时器，避免悬空回调修改已卸载状态。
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
