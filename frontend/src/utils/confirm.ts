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

export const confirmState = reactive<ConfirmState>({
  open: false,
  title: '',
  message: '',
  confirmText: '确认',
  cancelText: '取消',
  danger: false,
})

let pendingResolver: ((ok: boolean) => void) | null = null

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

export function resolveConfirm(ok: boolean) {
  confirmState.open = false
  if (pendingResolver) {
    const fn = pendingResolver
    pendingResolver = null
    fn(ok)
  }
}
