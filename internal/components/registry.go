// 文件职责：实现运行时组件注册表（Registry），统一管理已激活的 L2 Component 实例与
// 来自 config.yaml 的声明式配置槽位，并输出合并后的健康检查快照供设置页与星轨视图展示。
package components

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/config"
)

// Registry 维护已注册的运行态组件实例（components）与配置声明槽位（slots）。
// Snapshot 合并两类来源：同 ID 时以运行态实例的实时 Health() 结果覆盖声明式占位状态。
type Registry struct {
	mu         sync.RWMutex
	components map[string]Component
	slots      []Status
}

func NewRegistry() *Registry {
	return &Registry{
		components: map[string]Component{},
	}
}

func (r *Registry) Register(c Component) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.components[c.ID()] = c
}

func (r *Registry) Get(id string) (Component, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.components[id]
	return c, ok
}

// SyncFromConfig 根据 config.yaml 构建声明式组件槽位状态，
// 保证未配置、已停用或待激活（HealthPlanned）的扩展点在健康视图中始终可见且可审计。
// 对于未配置远端 CodeHost 的场景，默认呈现本地 Git（local_git）就绪槽位。
func (r *Registry) SyncFromConfig(cfg config.Config) {
	now := time.Now().UTC()
	var list []Status

	appendSlots := func(kind Kind, defaultName string, slots []config.ComponentSlot) {
		if len(slots) == 0 {
			list = append(list, Status{
				ID:        string(kind) + ":unconfigured",
				Kind:      kind,
				Driver:    "none",
				Name:      defaultName,
				Enabled:   false,
				State:     HealthDisabled,
				Detail:    "尚未配置组件实例",
				CheckedAt: now,
			})
			return
		}
		for _, slot := range slots {
			state := HealthDisabled
			detail := "已配置但未启用"
			if slot.Enabled {
				state = HealthPlanned
				detail = "配置已加载，等待对应阶段适配器激活 (" + slot.Driver + ")"
			}
			list = append(list, Status{
				ID:        slot.ID,
				Kind:      kind,
				Driver:    slot.Driver,
				Name:      slot.Name,
				Enabled:   slot.Enabled,
				State:     state,
				Detail:    detail,
				CheckedAt: now,
			})
		}
	}

	if len(cfg.Components.CodeHosts) == 0 {
		reconcileText := "关闭"
		if cfg.Git.AutoReconcileRebase {
			reconcileText = "开启"
		}
		detail := fmt.Sprintf("本地 Git 已就绪（作者别名 %d 项，Rebase 归并%s）；支持接入多实例 GitLab / GitHub", len(cfg.Git.AuthorAliases), reconcileText)
		list = append(list, Status{
			ID:        string(KindCodeHost) + ":local-git",
			Kind:      KindCodeHost,
			Driver:    "local_git",
			Name:      "Git 与代码托管",
			Enabled:   true,
			State:     HealthReady,
			Detail:    detail,
			CheckedAt: now,
		})
	} else {
		appendSlots(KindCodeHost, "Git 与代码托管", cfg.Components.CodeHosts)
	}
	appendSlots(KindIssueTracker, "工单系统 (Jira)", cfg.Components.IssueTrackers)
	appendSlots(KindBotChannel, "多机器人通道 (企微等)", cfg.Components.Bots)
	appendSlots(KindAgentSource, "Agent 对话同步 (多工作节点)", cfg.Components.AgentSources)
	appendSlots(KindLLMProvider, "LLM 模型路由 (本地 / 远端)", cfg.Components.LLMProviders)
	appendSlots(KindKnowledgeBase, "通用知识库 (本地 / 远端)", cfg.Components.KnowledgeBases)

	mcpState := HealthDisabled
	mcpDetail := "未启用 MCP 网关"
	if cfg.Components.MCP.Enabled {
		mcpState = HealthReady
		perm := "只读模式"
		if cfg.Components.MCP.AllowWrite {
			perm = "读写模式"
		}
		mcpDetail = fmt.Sprintf("MCP 网关已启用 (%s · %s)", cfg.Components.MCP.Transport, perm)
	}
	list = append(list, Status{
		ID:        "mcp:gateway",
		Kind:      KindMCPGateway,
		Driver:    cfg.Components.MCP.Transport,
		Name:      "通用 MCP 网关",
		Enabled:   cfg.Components.MCP.Enabled,
		State:     mcpState,
		Detail:    mcpDetail,
		CheckedAt: now,
	})

	runnerState := HealthDisabled
	runnerDetail := "自主执行调度已暂停（可在配置与组件中启用）"
	if cfg.Components.Runner.Enabled {
		runnerState = HealthReady
		runnerDetail = fmt.Sprintf("7×24 自主执行就绪（本机并发上限 %d · 窗口 %s）", cfg.Components.Runner.MaxConcurrent, cfg.Components.Runner.DefaultWindow)
	}
	list = append(list, Status{
		ID:        "runner:autonomous",
		Kind:      KindAutoRunner,
		Driver:    "dual_mode",
		Name:      "自主执行引擎 (7×24)",
		Enabled:   cfg.Components.Runner.Enabled,
		State:     runnerState,
		Detail:    runnerDetail,
		CheckedAt: now,
	})

	list = append(list, Status{
		ID:        "workspace_repo:catalog",
		Kind:      KindWorkspaceRepo,
		Driver:    "multi_mode",
		Name:      "项目与分支管理",
		Enabled:   true,
		State:     HealthPlanned,
		Detail:    "支持工作节点、服务节点、远端仓库三种模式接入",
		CheckedAt: now,
	})

	r.mu.Lock()
	r.slots = list
	r.mu.Unlock()
}

// Snapshot 聚合声明式槽位与运行态组件的实时健康状态，按 Kind 与 ID 稳定排序返回。
// 注意：先在读锁内拷贝引用再释放锁去调用各组件的 Health(ctx)，避免外部网络探测阻塞注册表读写锁。
func (r *Registry) Snapshot(ctx context.Context) []Status {
	r.mu.RLock()
	registered := make([]Component, 0, len(r.components))
	for _, c := range r.components {
		registered = append(registered, c)
	}
	slots := make([]Status, len(r.slots))
	copy(slots, r.slots)
	r.mu.RUnlock()

	byID := map[string]Status{}
	for _, s := range slots {
		byID[s.ID] = s
	}
	for _, c := range registered {
		byID[c.ID()] = c.Health(ctx)
	}

	out := make([]Status, 0, len(byID))
	for _, s := range byID {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].ID < out[j].ID
	})
	return out
}
