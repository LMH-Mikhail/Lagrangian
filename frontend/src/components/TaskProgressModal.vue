<script setup lang="ts">
/**
 * TaskProgressModal — 任务工作进展记录与证据附件编辑弹窗
 *
 * 契约边界：
 * - Props：`open` 显隐、`taskId` 所属任务 ID、`editingEntry` 待编辑进展（为 null 时进入新建模式）。
 * - Emits：`close` 关闭弹窗；`saved` 回传目标 `progressId` 与提示文案供父级刷新；`error` 上报校验或接口异常。
 * - 交互约定：支持 Ctrl/Cmd+V 直接粘贴剪贴板截图；已有附件删除采用「先标记、保存时再真实提交删除」防误操作。
 */
import { reactive, ref, watch } from 'vue'
import { api } from '../api/client'
import type { Attachment, ProgressEntry } from '../types/models'

const props = defineProps<{
  open: boolean
  taskId: string
  editingEntry: ProgressEntry | null
}>()

const emit = defineEmits<{
  (e: 'close'): void
  (e: 'saved', payload: { progressId: string; msg: string }): void
  (e: 'error', msg: string): void
}>()

const savingProgress = ref(false)
const existingEditAttachments = ref<Attachment[]>([])
const removedAttachmentIds = ref<string[]>([])
const pendingFiles = ref<File[]>([])

const progressForm = reactive({
  title: '',
  body: '',
  occurred_on: new Date().toISOString().slice(0, 10),
})

watch(
  () => [props.open, props.editingEntry] as const,
  ([isOpen, entry]) => {
    if (!isOpen) {
      existingEditAttachments.value = []
      removedAttachmentIds.value = []
      pendingFiles.value = []
      return
    }
    if (entry) {
      progressForm.title = entry.title || ''
      progressForm.body = entry.body || ''
      progressForm.occurred_on = entry.occurred_on || new Date().toISOString().slice(0, 10)
      existingEditAttachments.value = [...(entry.attachments || [])]
    } else {
      progressForm.title = ''
      progressForm.body = ''
      progressForm.occurred_on = new Date().toISOString().slice(0, 10)
      existingEditAttachments.value = []
    }
    removedAttachmentIds.value = []
    pendingFiles.value = []
  },
  { immediate: true },
)

// 已有附件采用软标记删除（仅在最终点击保存时调用删除 API），支持误点撤销且取消弹窗时不破坏原数据
function toggleRemoveExistingAttachment(attId: string) {
  const idx = removedAttachmentIds.value.indexOf(attId)
  if (idx >= 0) {
    removedAttachmentIds.value.splice(idx, 1)
  } else {
    removedAttachmentIds.value.push(attId)
  }
}

function isAttachmentMarkedRemoved(attId: string): boolean {
  return removedAttachmentIds.value.includes(attId)
}

function removePendingFile(idx: number) {
  pendingFiles.value.splice(idx, 1)
}

function onFileSelect(ev: Event) {
  const input = ev.target as HTMLInputElement
  if (input.files) {
    pendingFiles.value.push(...Array.from(input.files))
    // 立即清空 input.value，防止用户移除待上传项后重新选择同名文件时不触发 change 事件
    input.value = ''
  }
}

// 在弹窗容器捕获粘贴事件中的文件项，支持用户直接粘贴截屏图片作为进展证据附件
function onPasteProgress(ev: ClipboardEvent) {
  const items = ev.clipboardData?.items
  if (!items) return
  for (const item of Array.from(items)) {
    if (item.kind === 'file') {
      const f = item.getAsFile()
      if (f) pendingFiles.value.push(f)
    }
  }
}

async function submitProgress() {
  if (!props.taskId) return
  if (!progressForm.title.trim() && !progressForm.body.trim()) {
    emit('error', '请填写进展标题或进展正文。')
    return
  }
  savingProgress.value = true
  const taskId = props.taskId
  const editId = props.editingEntry?.id || null
  try {
    // 严格按「落盘进展正文 → 删除已标记旧附件 → 顺序上传新附件」次序执行：
    // 既保证新建模式先获得 progressId 再挂载附件，也避免正文保存失败时误删原有附件
    let targetProgressId: string
    if (editId) {
      await api.updateProgress(taskId, editId, {
        title: progressForm.title,
        body: progressForm.body,
        occurred_on: progressForm.occurred_on,
      })
      for (const attId of removedAttachmentIds.value) {
        await api.deleteAttachment(taskId, attId)
      }
      targetProgressId = editId
    } else {
      const entry = await api.addProgress(taskId, {
        title: progressForm.title,
        body: progressForm.body,
        occurred_on: progressForm.occurred_on,
      })
      targetProgressId = entry.id
    }
    for (const f of pendingFiles.value) {
      await api.uploadAttachment(taskId, f, targetProgressId)
    }
    progressForm.title = ''
    progressForm.body = ''
    emit('saved', {
      progressId: targetProgressId,
      msg: editId ? '工作进展已更新。' : '工作进展已保存。',
    })
  } catch (err) {
    emit('error', err instanceof Error ? err.message : '保存进展失败')
  } finally {
    savingProgress.value = false
  }
}
</script>

<template>
  <div v-if="open && taskId" class="form-modal-backdrop" @click.self="emit('close')">
    <div class="form-modal stack" @paste="onPasteProgress">
      <div class="row form-modal-head">
        <strong>{{ editingEntry ? '编辑工作进展与证据附件' : '记录工作进展与证据附件' }}</strong>
        <button class="ghost" @click="emit('close')">关闭</button>
      </div>
      <div class="form-modal-body stack" style="gap: 12px">
        <div
          v-if="editingEntry && (editingEntry.source === 'auto_sync' || editingEntry.source === 'auto_digest')"
          class="edit-auto-hint"
        >
          保存后该条进展将转为「手动」记录，后续自动同步或定时 AI 提炼不会覆盖你的修改。
        </div>
        <div class="grid-2">
          <label class="field">
            <span>进展标题</span>
            <input v-model="progressForm.title" placeholder="留空默认取正文首行" />
          </label>
          <label class="field">
            <span>发生日期</span>
            <input v-model="progressForm.occurred_on" type="date" />
          </label>
        </div>
        <label class="field">
          <span>进展正文</span>
          <textarea
            v-model="progressForm.body"
            rows="8"
            placeholder="记录进展正文，支持直接 Ctrl/Cmd+V 粘贴截图作为附件…"
          ></textarea>
        </label>
        <div v-if="editingEntry && existingEditAttachments.length" class="stack" style="gap: 6px">
          <span class="muted" style="font-size: 12.5px">
            已有附件（{{ existingEditAttachments.length - removedAttachmentIds.length }}/{{ existingEditAttachments.length }}）
          </span>
          <div class="row" style="flex-wrap: wrap; gap: 6px">
            <span
              v-for="a in existingEditAttachments"
              :key="a.id"
              class="badge"
              :class="{ 'edit-att-removed': isAttachmentMarkedRemoved(a.id) }"
            >
              <span>{{ a.filename }}</span>
              <button
                type="button"
                class="ghost"
                style="padding: 0 4px; font-size: 12px"
                @click="toggleRemoveExistingAttachment(a.id)"
              >
                {{ isAttachmentMarkedRemoved(a.id) ? '撤销' : '×' }}
              </button>
            </span>
          </div>
        </div>
        <div class="stack" style="gap: 8px">
          <div class="row" style="gap: 10px; flex-wrap: wrap">
            <label class="file-btn">
              {{ editingEntry ? '追加新附件（图片/HTML/文件）' : '选择附件（图片/HTML/文件）' }}
              <input type="file" multiple hidden @change="onFileSelect" />
            </label>
            <span v-if="pendingFiles.length" class="muted" style="font-size: 12.5px">
              待上传 {{ pendingFiles.length }} 个文件
            </span>
          </div>
          <div v-if="pendingFiles.length" class="row" style="flex-wrap: wrap; gap: 6px">
            <span v-for="(f, idx) in pendingFiles" :key="`${f.name}-${idx}`" class="badge">
              {{ f.name }}
              <button
                type="button"
                class="ghost"
                style="padding: 0 4px; font-size: 12px"
                @click="removePendingFile(idx)"
              >
                ×
              </button>
            </span>
          </div>
        </div>
      </div>
      <div class="row form-modal-foot">
        <button class="ghost" @click="emit('close')">取消</button>
        <button class="primary" :disabled="savingProgress" @click="submitProgress">
          {{ savingProgress ? '保存中…' : editingEntry ? '保存修改' : '保存进展' }}
        </button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.form-modal-backdrop {
  position: fixed;
  inset: 0;
  z-index: 190;
  background: rgba(0, 0, 0, 0.58);
  backdrop-filter: blur(4px);
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 20px;
}
.form-modal {
  width: 100%;
  max-width: 720px;
  max-height: 88vh;
  background: var(--bg-panel);
  border: 1px solid var(--hairline-strong);
  border-radius: 12px;
  overflow: hidden;
  gap: 0;
  box-shadow: 0 24px 64px rgba(0, 0, 0, 0.42);
}
.form-modal-head {
  justify-content: space-between;
  align-items: center;
  gap: 12px;
  padding: 14px 22px;
  background: var(--bg-elevated);
  border-bottom: 1px solid var(--hairline);
}
.form-modal-body {
  padding: 20px 22px;
  overflow-y: auto;
}
.form-modal-foot {
  justify-content: flex-end;
  gap: 8px;
  padding: 12px 22px;
  background: var(--bg-elevated);
  border-top: 1px solid var(--hairline);
}
.edit-auto-hint {
  font-size: 12.5px;
  line-height: 1.5;
  color: var(--text-secondary);
  background: var(--bg-surface);
  border: 1px solid var(--hairline);
  border-radius: 8px;
  padding: 8px 12px;
}
.edit-att-removed {
  opacity: 0.55;
  text-decoration: line-through;
}
.file-btn {
  display: inline-flex;
  align-items: center;
  background: var(--bg-elevated);
  border-radius: 8px;
  padding: 7px 12px;
  cursor: pointer;
  font-size: 13px;
  color: var(--text-secondary);
}
.file-btn:hover {
  background: var(--bg-hover);
  color: var(--text-primary);
}
</style>
