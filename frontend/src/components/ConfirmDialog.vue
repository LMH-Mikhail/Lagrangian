<script setup lang="ts">
/**
 * ConfirmDialog — 全局单例二次确认弹窗（Teleport 至 body）
 *
 * 契约边界：
 * - 无 Props / Emits，直接绑定 `utils/confirm` 维护的全局响应式状态 `confirmState`。
 * - 需在应用根节点挂载一次；任意业务模块调用 `askConfirm(...)` 时由本组件承接展示，并通过 `resolveConfirm` 兑现 Promise。
 */
import { onBeforeUnmount, onMounted } from 'vue'
import { confirmState, resolveConfirm } from '../utils/confirm'

function onKeydown(e: KeyboardEvent) {
  if (!confirmState.open) return
  // 按下 Esc 视为明确取消，确保挂起的 askConfirm Promise 不会悬空
  if (e.key === 'Escape') {
    e.preventDefault()
    resolveConfirm(false)
  }
}

onMounted(() => {
  window.addEventListener('keydown', onKeydown)
})

onBeforeUnmount(() => {
  window.removeEventListener('keydown', onKeydown)
})
</script>

<template>
  <Teleport to="body">
    <div
      v-if="confirmState.open"
      class="confirm-backdrop"
      role="dialog"
      aria-modal="true"
      @click.self="resolveConfirm(false)"
    >
      <div class="confirm-card">
        <div class="confirm-head">
          <h3 class="confirm-title">{{ confirmState.title }}</h3>
        </div>
        <p class="confirm-msg">{{ confirmState.message }}</p>
        <div class="confirm-foot">
          <button type="button" class="ghost" @click="resolveConfirm(false)">
            {{ confirmState.cancelText }}
          </button>
          <button
            type="button"
            :class="confirmState.danger ? 'confirm-danger' : 'primary'"
            @click="resolveConfirm(true)"
          >
            {{ confirmState.confirmText }}
          </button>
        </div>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.confirm-backdrop {
  position: fixed;
  inset: 0;
  z-index: 1200;
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 20px;
  background: rgba(0, 0, 0, 0.45);
  backdrop-filter: blur(4px);
}
.confirm-card {
  width: 100%;
  max-width: 440px;
  background: var(--bg-panel);
  color: var(--text-primary);
  border: 1px solid var(--hairline-strong);
  border-radius: var(--radius-lg);
  box-shadow: var(--overlay-shadow);
  padding: 20px 22px 18px;
  display: flex;
  flex-direction: column;
  gap: 12px;
}
.confirm-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
}
.confirm-title {
  margin: 0;
  font-size: 16px;
  font-weight: 600;
  color: var(--text-primary);
}
.confirm-msg {
  margin: 0;
  font-size: 13.5px;
  line-height: 1.6;
  color: var(--text-secondary);
  white-space: pre-line;
  word-break: break-word;
}
.confirm-foot {
  display: flex;
  justify-content: flex-end;
  gap: 8px;
  margin-top: 6px;
}
.confirm-danger {
  background: var(--accent-rose);
  color: #ffffff;
  font-weight: 600;
}
.confirm-danger:hover {
  opacity: 0.9;
}
</style>
