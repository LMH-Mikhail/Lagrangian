<script setup lang="ts">
/**
 * TaskConfigModal — 任务基础元信息与外部工单自动归集规则配置弹窗
 *
 * 契约边界：
 * - Props：`open` 显隐、`task` 目标任务对象、`workspaceRepos` 工作区仓库目录（用于规范化 `仓库@分支` 匹配）。
 * - Emits：`close` 关闭弹窗；`saved` 保存成功后通知父级刷新任务详情；`error` 上报保存异常。
 */
import { reactive, ref, watch } from 'vue'
import { api } from '../api/client'
import type {
  AgentRunner,
  RunRepoTarget,
  Task,
  TaskAutoScope,
  WorkflowTemplate,
  WorkspaceRepo,
} from '../types/models'

const props = defineProps<{
  open: boolean
  task: Task | null
  workspaceRepos: WorkspaceRepo[]
}>()

const emit = defineEmits<{
  (e: 'close'): void
  (e: 'saved', msg: string): void
  (e: 'error', msg: string): void
}>()

const savingTaskMeta = ref(false)
const scopeTemplates = ref<WorkflowTemplate[]>([])
const scopeRunners = ref<AgentRunner[]>([])

const taskMetaDraft = reactive({
  priority: 'medium' as Task['priority'],
  due_date: '',
  tagsText: '',
  description: '',
  next_action: '',
  blocker: '',
  resume_condition: '',
  scopeEnabled: false,
  scopePrefixesText: '',
  scopeKeywordsText: '',
  scopeActionMode: 'confirm_bot' as 'link_only' | 'confirm_bot' | 'auto_enqueue',
  scopeTemplateId: 'bugfix',
  scopeRunnerId: '',
  scopeReposText: '',
  scopeExtraContext: '',
})

function formatScopeRepos(repos?: RunRepoTarget[]): string {
  if (!repos || repos.length === 0) return ''
  return repos
    .map((r) => {
      const ref = (r.repo_path || r.repo_name || '').trim()
      if (!ref) return ''
      return r.base_branch?.trim() ? `${ref}@${r.base_branch.trim()}` : ref
    })
    .filter(Boolean)
    .join('\n')
}

/**
 * 解析每行 `仓库名@基线分支` 配置：
 * - 使用 `lastIndexOf('@')` 兼容路径中本身包含 `@` 符号的情况；
 * - 优先与已扫描的 `workspaceRepos` 做大小写不敏感匹配以补全规范 `repo_name` / `rel_path`，未命中则原样保留。
 */
function parseScopeRepos(raw: string): RunRepoTarget[] {
  const out: RunRepoTarget[] = []
  for (const line of raw.split('\n')) {
    const s = line.trim()
    if (!s) continue
    let repoRef = s
    let baseBranch = ''
    const at = s.lastIndexOf('@')
    if (at > 0) {
      repoRef = s.slice(0, at).trim()
      baseBranch = s.slice(at + 1).trim()
    }
    if (!repoRef) continue
    const matched = props.workspaceRepos.find(
      (w) =>
        w.name.toLowerCase() === repoRef.toLowerCase() ||
        w.rel_path.toLowerCase() === repoRef.toLowerCase(),
    )
    out.push({
      repo_name: matched?.name || repoRef.split('/').pop() || repoRef,
      repo_path: matched?.rel_path || repoRef,
      base_branch: baseBranch,
    })
  }
  return out
}

// 工作流模板与执行器候选列表在弹窗首次打开时懒加载并缓存，拉取失败不阻塞任务基础元信息保存
async function ensureScopeMetaOptions() {
  try {
    const [tplRes, runRes] = await Promise.all([
      scopeTemplates.value.length ? Promise.resolve(null) : api.listWorkflowTemplates(),
      scopeRunners.value.length ? Promise.resolve(null) : api.listAgentRunners(),
    ])
    if (tplRes) scopeTemplates.value = tplRes.templates || []
    if (runRes) scopeRunners.value = runRes.runners || []
  } catch {
    // non-fatal; inputs remain editable
  }
}

watch(
  () => [props.open, props.task] as const,
  ([isOpen, t]) => {
    if (!isOpen || !t) return
    const sc = t.auto_scope
    taskMetaDraft.priority = t.priority || 'medium'
    taskMetaDraft.due_date = t.due_date || ''
    taskMetaDraft.tagsText = (t.tags || []).join(', ')
    taskMetaDraft.description = t.description || ''
    taskMetaDraft.next_action = t.next_action || ''
    taskMetaDraft.blocker = t.blocker || ''
    taskMetaDraft.resume_condition = t.resume_condition || ''
    taskMetaDraft.scopeEnabled = Boolean(sc?.enabled)
    taskMetaDraft.scopePrefixesText = (sc?.issue_prefixes || []).join(', ')
    taskMetaDraft.scopeKeywordsText = (sc?.title_keywords || []).join(', ')
    taskMetaDraft.scopeActionMode =
      sc?.action_mode === 'link_only' || sc?.action_mode === 'auto_enqueue'
        ? sc.action_mode
        : 'confirm_bot'
    taskMetaDraft.scopeTemplateId = sc?.default_template_id || 'bugfix'
    taskMetaDraft.scopeRunnerId = sc?.default_runner_id || ''
    taskMetaDraft.scopeReposText = formatScopeRepos(sc?.default_repos)
    taskMetaDraft.scopeExtraContext = sc?.extra_context || ''
    void ensureScopeMetaOptions()
  },
  { immediate: true },
)

async function saveTaskMetaModal() {
  if (!props.task) return
  savingTaskMeta.value = true
  try {
    const autoScope: TaskAutoScope = {
      enabled: taskMetaDraft.scopeEnabled,
      issue_prefixes: taskMetaDraft.scopePrefixesText
        .split(/[,，\s]+/)
        .map((s) => s.trim().toUpperCase())
        .filter(Boolean),
      title_keywords: taskMetaDraft.scopeKeywordsText
        .split(/[,，]+/)
        .map((s) => s.trim())
        .filter(Boolean),
      action_mode: taskMetaDraft.scopeActionMode,
      default_template_id: taskMetaDraft.scopeTemplateId.trim(),
      default_runner_id: taskMetaDraft.scopeRunnerId.trim(),
      default_repos: parseScopeRepos(taskMetaDraft.scopeReposText),
      extra_context: taskMetaDraft.scopeExtraContext.trim(),
    }
    await api.updateTask(props.task.id, {
      priority: taskMetaDraft.priority,
      due_date: taskMetaDraft.due_date,
      tags: taskMetaDraft.tagsText
        .split(/[,，]/)
        .map((s) => s.trim())
        .filter(Boolean),
      description: taskMetaDraft.description,
      next_action: taskMetaDraft.next_action,
      blocker: taskMetaDraft.blocker,
      resume_condition: taskMetaDraft.resume_condition,
      auto_scope: autoScope,
    })
    emit('saved', '任务配置与自动归集规则已保存。')
  } catch (err) {
    emit('error', err instanceof Error ? err.message : '保存任务配置失败')
  } finally {
    savingTaskMeta.value = false
  }
}
</script>

<template>
  <div v-if="open && task" class="form-modal-backdrop" @click.self="emit('close')">
    <div class="form-modal task-meta-modal stack">
      <div class="row form-modal-head">
        <div class="modal-title-group">
          <strong class="modal-title-main">任务配置</strong>
          <span class="modal-title-sub" :title="task.title">{{ task.title }}</span>
        </div>
        <button class="ghost" @click="emit('close')">关闭</button>
      </div>
      <div class="form-modal-body stack task-meta-body">
        <!-- Section 1: Basic Info -->
        <section class="modal-section stack">
          <div class="modal-section-title">基础信息</div>
          <div class="grid-3 modal-grid">
            <label class="field">
              <span>优先级</span>
              <select v-model="taskMetaDraft.priority">
                <option value="low">低优先级</option>
                <option value="medium">中优先级</option>
                <option value="high">高优先级</option>
                <option value="urgent">紧急</option>
              </select>
            </label>
            <label class="field">
              <span>截止日期</span>
              <input v-model="taskMetaDraft.due_date" type="date" />
            </label>
            <label class="field">
              <span>标签</span>
              <input v-model="taskMetaDraft.tagsText" placeholder="逗号分隔" />
            </label>
          </div>

          <label class="field">
            <span>任务描述</span>
            <textarea
              v-model="taskMetaDraft.description"
              rows="3"
              placeholder="补充任务背景、目标或验收条件"
            ></textarea>
          </label>
        </section>

        <!-- Section 2: Next Action & Blocker -->
        <section class="modal-section stack">
          <div class="modal-section-title">推进与阻塞</div>
          <label class="field">
            <span>下一步行动</span>
            <input v-model="taskMetaDraft.next_action" placeholder="明确接下来的推进计划或待办动作" />
          </label>
          <div class="grid-2 modal-grid">
            <label class="field">
              <span>阻塞项</span>
              <input v-model="taskMetaDraft.blocker" placeholder="当前阻塞原因（无则留空）" />
            </label>
            <label class="field">
              <span>恢复条件</span>
              <input v-model="taskMetaDraft.resume_condition" placeholder="解除阻塞的前置条件" />
            </label>
          </div>
        </section>

        <!-- Section 3: Per-Task Auto-Triage & Auto-Dispatch Scope -->
        <section class="auto-scope-box stack">
          <div class="auto-scope-head">
            <div class="auto-scope-info stack">
              <strong class="auto-scope-title">外部工单自动归集与联动规则（专项范围）</strong>
              <span class="muted auto-scope-desc">
                后台每 5 分钟扫描指派给本人的未关闭工单，命中后自动归入本任务。
              </span>
            </div>
            <label class="scope-toggle-pill" :class="{ active: taskMetaDraft.scopeEnabled }">
              <input v-model="taskMetaDraft.scopeEnabled" type="checkbox" style="width: auto" />
              <span>启用自动归集</span>
            </label>
          </div>

          <div v-if="taskMetaDraft.scopeEnabled" class="auto-scope-fields stack">
            <div class="grid-2 modal-grid">
              <label class="field">
                <span>工单项目前缀（逗号分隔）</span>
                <input v-model="taskMetaDraft.scopePrefixesText" placeholder="例如：PROJ, APP" />
              </label>
              <label class="field">
                <span>标题关键词（逗号分隔，任一命中）</span>
                <input v-model="taskMetaDraft.scopeKeywordsText" placeholder="例如：硬件中心, 电源" />
              </label>
            </div>

            <label class="field">
              <span>命中新工单后的动作</span>
              <select v-model="taskMetaDraft.scopeActionMode">
                <option value="link_only">仅自动归组到本任务</option>
                <option value="confirm_bot">归组并推送机器人确认启动</option>
                <option value="auto_enqueue">归组并直接自动入队执行</option>
              </select>
            </label>

            <div v-if="taskMetaDraft.scopeActionMode !== 'link_only'" class="stack" style="gap: 12px">
              <div class="grid-2 modal-grid">
                <label class="field">
                  <span>默认工作流模板</span>
                  <select v-model="taskMetaDraft.scopeTemplateId">
                    <option v-for="tpl in scopeTemplates" :key="tpl.id" :value="tpl.id">
                      {{ tpl.name }} ({{ tpl.id }})
                    </option>
                    <option v-if="scopeTemplates.length === 0" value="bugfix">bugfix</option>
                  </select>
                </label>
                <label class="field">
                  <span>默认 AI 执行器（留空自动选择）</span>
                  <select v-model="taskMetaDraft.scopeRunnerId">
                    <option value="">自动选择首个已启用本地执行器</option>
                    <option v-for="r in scopeRunners" :key="r.id" :value="r.id">
                      {{ r.name }}
                    </option>
                  </select>
                </label>
              </div>

              <div class="grid-2 modal-grid">
                <label class="field">
                  <span>默认关联仓库与基线分支（每行：仓库名@基线分支）</span>
                  <textarea
                    v-model="taskMetaDraft.scopeReposText"
                    rows="2"
                    placeholder="例如：&#10;backend-service@main&#10;frontend-web@main"
                  ></textarea>
                </label>
                <label class="field">
                  <span>默认需求补充说明（自动带入自动执行）</span>
                  <textarea
                    v-model="taskMetaDraft.scopeExtraContext"
                    rows="2"
                    placeholder="例如：测试环境地址、部署与复现说明…"
                  ></textarea>
                </label>
              </div>
            </div>
          </div>
        </section>
      </div>
      <div class="row form-modal-foot">
        <button class="ghost" @click="emit('close')">取消</button>
        <button class="primary" :disabled="savingTaskMeta" @click="saveTaskMetaModal">
          {{ savingTaskMeta ? '保存中…' : '保存配置' }}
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
.task-meta-modal {
  max-width: 780px;
}
.form-modal-head {
  justify-content: space-between;
  align-items: center;
  gap: 12px;
  padding: 14px 22px;
  background: var(--bg-elevated);
  border-bottom: 1px solid var(--hairline);
}
.modal-title-group {
  display: flex;
  align-items: baseline;
  gap: 10px;
  min-width: 0;
}
.modal-title-main {
  font-size: 15px;
  white-space: nowrap;
  flex-shrink: 0;
}
.modal-title-sub {
  font-size: 13px;
  color: var(--text-muted);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.form-modal-body {
  padding: 20px 22px;
  overflow-y: auto;
}
.task-meta-body {
  gap: 18px;
}
.modal-section {
  gap: 12px;
}
.modal-section + .modal-section {
  padding-top: 16px;
  border-top: 1px solid var(--hairline);
}
.modal-section-title {
  font-size: 12px;
  font-weight: 600;
  color: var(--text-muted);
  letter-spacing: 0.02em;
}
.modal-grid {
  gap: 12px 14px;
}
.form-modal-foot {
  justify-content: flex-end;
  gap: 8px;
  padding: 12px 22px;
  background: var(--bg-elevated);
  border-top: 1px solid var(--hairline);
}
.auto-scope-box {
  gap: 14px;
  padding: 14px 16px;
  border-radius: 10px;
  border: 1px solid var(--hairline);
  background: var(--bg-surface);
}
.auto-scope-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
}
.auto-scope-info {
  gap: 4px;
  min-width: 0;
  flex: 1;
}
.auto-scope-title {
  font-size: 13px;
  line-height: 1.4;
}
.auto-scope-desc {
  font-size: 12px;
  line-height: 1.5;
}
.scope-toggle-pill {
  display: inline-flex;
  align-items: center;
  gap: 7px;
  flex-shrink: 0;
  white-space: nowrap;
  padding: 6px 12px;
  border-radius: 999px;
  border: 1px solid var(--hairline-strong);
  background: var(--bg-panel);
  color: var(--text-secondary);
  font-size: 12.5px;
  font-weight: 500;
  cursor: pointer;
  user-select: none;
  transition: border-color 0.15s ease, background 0.15s ease, color 0.15s ease;
}
.scope-toggle-pill:hover {
  border-color: var(--accent-primary);
  color: var(--text-primary);
}
.scope-toggle-pill.active {
  border-color: var(--accent-primary);
  background: var(--bg-active);
  color: var(--accent-primary);
}
.auto-scope-fields {
  gap: 12px;
  padding-top: 14px;
  border-top: 1px solid var(--hairline);
}
</style>
