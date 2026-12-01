<script setup lang="ts">
import { onBeforeUnmount, watch } from 'vue'

const props = withDefaults(
  defineProps<{
    error?: string
    notice?: string
    errorDuration?: number
    noticeDuration?: number
  }>(),
  {
    error: '',
    notice: '',
    errorDuration: 6000,
    noticeDuration: 3500,
  },
)

const emit = defineEmits<{
  (e: 'clear-error'): void
  (e: 'clear-notice'): void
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
  () => props.notice,
  (val) => {
    clearNoticeTimer()
    if (val && props.noticeDuration > 0) {
      noticeTimer = setTimeout(() => {
        emit('clear-notice')
        noticeTimer = null
      }, props.noticeDuration)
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
