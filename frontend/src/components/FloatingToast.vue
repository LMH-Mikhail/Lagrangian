<script setup lang="ts">
/**
 * FloatingToast — 全局右上角浮动消息提示条（Teleport 至 body）
 *
 * 契约边界：
 * - Props：完全受控，接收 `error` / `notice` 文案、可选快捷动作按钮 `noticeActionLabel` 与自动消隐毫秒数（<=0 表示不自动消失）。
 * - Emits：定时结束或用户手动关闭时通过 `clear-error` / `clear-notice` 通知父组件清理文案；点击动作按钮触发 `notice-action`。
 */
import { onBeforeUnmount, watch } from 'vue'

const props = withDefaults(
  defineProps<{
    error?: string
    notice?: string
    noticeActionLabel?: string
    errorDuration?: number
    noticeDuration?: number
  }>(),
  {
    error: '',
    notice: '',
    noticeActionLabel: '',
    errorDuration: 6000,
    noticeDuration: 3500,
  },
)

const emit = defineEmits<{
  (e: 'clear-error'): void
  (e: 'clear-notice'): void
  (e: 'notice-action'): void
}>()

let errTimer: ReturnType<typeof setTimeout> | null = null
let noticeTimer: ReturnType<typeof setTimeout> | null = null

function clearErrTimer() {
  if (errTimer !== null) {
    clearTimeout(errTimer)
    errTimer = null
  }
}

function clearNoticeTimer() {
  if (noticeTimer !== null) {
    clearTimeout(noticeTimer)
    noticeTimer = null
  }
}

watch(
  () => props.error,
  (val) => {
    // 每次错误内容变化先重置旧定时器，防止前一条错误的倒计时提前把新错误关掉
    clearErrTimer()
    if (val && props.errorDuration > 0) {
      errTimer = setTimeout(() => {
        emit('clear-error')
        errTimer = null
      }, props.errorDuration)
    }
  },
  { immediate: true },
)

watch(
  () => [props.notice, props.noticeActionLabel] as const,
  ([val, actionLabel]) => {
    clearNoticeTimer()
    if (val && props.noticeDuration > 0) {
      // 携带交互动作按钮的通知至少保留 5000ms，留出用户阅读并点击跳转的操作窗口
      const dur = actionLabel ? Math.max(props.noticeDuration, 5000) : props.noticeDuration
      noticeTimer = setTimeout(() => {
        emit('clear-notice')
        noticeTimer = null
      }, dur)
    }
  },
  { immediate: true },
)

onBeforeUnmount(() => {
  clearErrTimer()
  clearNoticeTimer()
})
</script>

<template>
  <Teleport to="body">
    <div v-if="error || notice" class="lagrangian-toast-stack" role="alert" aria-live="assertive">
      <div v-if="error" class="lagrangian-toast lagrangian-toast-error">
        <span class="lagrangian-toast-text">{{ error }}</span>
        <button class="lagrangian-toast-close" aria-label="关闭" @click="emit('clear-error')">×</button>
      </div>
      <div v-if="notice" class="lagrangian-toast lagrangian-toast-ok">
        <span class="lagrangian-toast-text">{{ notice }}</span>
        <button
          v-if="noticeActionLabel"
          type="button"
          class="lagrangian-toast-action"
          @click="emit('notice-action')"
        >
          {{ noticeActionLabel }}
        </button>
        <button class="lagrangian-toast-close" aria-label="关闭" @click="emit('clear-notice')">×</button>
      </div>
    </div>
  </Teleport>
</template>

<style>
.lagrangian-toast-stack {
  position: fixed;
  top: 74px;
  right: 28px;
  z-index: 120;
  display: flex;
  flex-direction: column;
  gap: 10px;
  width: min(440px, calc(100vw - 32px));
  pointer-events: none;
}

.lagrangian-toast {
  pointer-events: auto;
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 12px;
  padding: 13px 16px;
  border-radius: 10px;
  background: var(--toast-bg);
  border: var(--toast-border);
  box-shadow: var(--toast-shadow);
  font-size: 14px;
  line-height: 1.5;
  animation: toastSlideIn 0.18s ease-out;
}

.lagrangian-toast-action {
  flex-shrink: 0;
  padding: 2px 10px;
  border-radius: 6px;
  border: 1px solid color-mix(in srgb, var(--accent-primary) 45%, transparent);
  background: color-mix(in srgb, var(--accent-primary) 14%, transparent);
  color: var(--accent-primary);
  font-size: 12.5px;
  font-weight: 600;
  cursor: pointer;
  line-height: 1.5;
}
.lagrangian-toast-action:hover {
  background: color-mix(in srgb, var(--accent-primary) 24%, transparent);
}
@keyframes toastSlideIn {
  from {
    opacity: 0;
    transform: translateY(-6px);
  }
  to {
    opacity: 1;
    transform: translateY(0);
  }
}

.lagrangian-toast-error {
  border-left: 3px solid var(--accent-rose);
  color: var(--toast-error-text);
}

.lagrangian-toast-ok {
  border-left: 3px solid var(--accent-emerald);
  color: var(--toast-ok-text);
}

.lagrangian-toast-text {
  flex: 1;
  word-break: break-word;
}

.lagrangian-toast-close {
  background: transparent;
  padding: 0 4px;
  font-size: 18px;
  line-height: 1;
  color: var(--text-secondary);
}

.lagrangian-toast-close:hover {
  background: transparent;
  color: var(--text-primary);
}
</style>
