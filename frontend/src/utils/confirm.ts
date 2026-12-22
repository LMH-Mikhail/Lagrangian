/**
 * 全局单例确认弹窗控制器。
 *
 * 与根级 `ConfirmDialog.vue` 配合使用，提供基于 `Promise<boolean>` 的命令式二次确认能力，
 * 避免各业务视图重复维护确认弹窗状态与模板。
 */
import { reactive } from 'vue'

export interface ConfirmOptions {
  title: string
  message: string
  confirmText?: string
  cancelText?: string
  danger?: boolean
}

interface ConfirmState {
  open: boolean
  title: string
  message: string
  confirmText: string
  cancelText: string
  danger: boolean
}

/** 供 `ConfirmDialog.vue` 直接绑定的全局响应式弹窗状态。 */
export const confirmState = reactive<ConfirmState>({
  open: false,
  title: '',
  message: '',
  confirmText: '确认',
  cancelText: '取消',
  danger: false,
})

let pendingResolver: ((ok: boolean) => void) | null = null

/**
 * 打开全局确认弹窗并返回用户选择结果。
 * 并发防重入：若上一个确认框尚未关闭，先以 `false` 结算旧 Promise，确保调用方不会永久挂起。
 */
export function askConfirm(opts: ConfirmOptions): Promise<boolean> {
  if (pendingResolver) {
    pendingResolver(false)
    pendingResolver = null
  }
  confirmState.title = opts.title
  confirmState.message = opts.message
  confirmState.confirmText = opts.confirmText || (opts.danger ? '确认移除' : '确认')
  confirmState.cancelText = opts.cancelText || '取消'
  confirmState.danger = Boolean(opts.danger)
  confirmState.open = true

  return new Promise<boolean>((resolve) => {
    pendingResolver = resolve
  })
}

/** 关闭弹窗并触发挂起的 Promise 回调（由 `ConfirmDialog.vue` 的确认/取消/遮罩关闭调用）。 */
export function resolveConfirm(ok: boolean) {
  confirmState.open = false
  if (pendingResolver) {
    const fn = pendingResolver
    pendingResolver = null
    fn(ok)
  }
}
