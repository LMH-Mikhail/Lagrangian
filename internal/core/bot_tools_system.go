// 文件职责：装配并执行机器人对话中的系统概览、星轨排布、外部连接、LLM 路由、机器人路由/发件箱及采集源运维工具。
// 关键不变量：强制执行三重安全护栏——禁止对话传入明文密钥/Token、防自锁保护（禁止停用唯一启用模型或停用/删除机器人实例）、
// 所有停用/删除/重置等高风险配置变更一律经 C# 两阶段确认后落地；自动接单规则受 enableAutoPickup 隐藏开关门控。

package core

import (
	"context"
	"fmt"
	"strings"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/components/agentsource"
	"github.com/lagrangian-dev/lagrangian/internal/config"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

// buildBotSystemConfigTools 按写权限与隐藏开关 enableAutoPickup 动态装配系统级非敏感配置运维工具。
func buildBotSystemConfigTools(allowWrite, enableAutoPickup bool) []components.ToolDefinition {
	sysActions := []string{"status", "get_config", "list_mcp"}
	if allowWrite {
		sysActions = append(sysActions, "update_orbit_layout", "update_git_config", "update_runner_config", "toggle_component")
	}
	connActions := []string{"list", "test"}
	if allowWrite {
		connActions = append(connActions, "update_options", "toggle", "delete")
	}
	llmActions := []string{"list_profiles", "test_profile", "list_routes"}
	if allowWrite {
		llmActions = append(llmActions, "update_routes", "toggle_profile")
	}
	botActions := []string{"list_bots", "list_routes", "list_outbox"}
	if allowWrite {
		botActions = append(botActions, "test_bot", "create_route", "update_route", "delete_route", "trigger_route", "flush_outbox", "retry_outbox", "delete_outbox")
	}

	tools := []components.ToolDefinition{
		{
			Name:        "manage_system_overview",
			Description: "查看与运维系统级非敏感配置：组件状态（status）、配置概览（get_config，含星轨层级配置）、只读查看 MCP 客户端（list_mcp）、修改星轨层级参数与节点固定（update_orbit_layout，支持调整层数/单层或各层容量/排序方向/固定或取消固定节点）、更新 Git 别名与 Rebase 开关（update_git_config）、更新自主执行器并发/夜间静默窗口配置（update_runner_config）、启停 MCP/Runner 组件（toggle_component，停用需 C# 二次确认）。严禁通过对话操作 API Token 等密钥。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":                map[string]any{"type": "string", "enum": sysActions, "description": "操作类型"},
					"sector":                map[string]any{"type": "string", "enum": []string{"tasks", "products", "components", "repos", "issues"}, "description": "update_orbit_layout 时的目标星区（tasks=活跃任务/products=业务产品线/components=系统组件/repos=代码仓库/issues=外部工单）"},
					"ring_count":            map[string]any{"type": "integer", "description": "update_orbit_layout 时的轨道总层数（1~5）"},
					"ring_capacities":       map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "update_orbit_layout 时的各层容量数组（如 [4,8,12]）"},
					"ring_index":            map[string]any{"type": "integer", "description": "update_orbit_layout 时要单独调整容量的层序号（1 为最内层）"},
					"ring_capacity":         map[string]any{"type": "integer", "description": "update_orbit_layout 时与 ring_index 配合使用的该层新容量上限（1~100）"},
					"sort_order":            map[string]any{"type": "string", "enum": []string{"newest_first", "oldest_first"}, "description": "update_orbit_layout 时的默认排序方向（newest_first=最新加入在内环，oldest_first=最早加入在内环）"},
					"pin_node":              map[string]any{"type": "string", "description": "update_orbit_layout 时要固定或取消固定的节点 ID 或名称（如任务名、仓库名、产品线名）"},
					"pin_ring":              map[string]any{"type": "integer", "description": "update_orbit_layout 时配合 pin_node 使用：1~N 固定到指定层，0 表示取消固定恢复自动排布"},
					"clear_pins":            map[string]any{"type": "boolean", "description": "update_orbit_layout 时是否清空该星区全部手动固定"},
					"author_aliases":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "update_git_config 时的 Git 作者别名列表"},
					"auto_reconcile_rebase": map[string]any{"type": "boolean", "description": "update_git_config 时是否开启自动 Rebase 核对"},
					"base_branch_patterns":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "update_git_config 时的额外基线/公共分支通配排除规则列表"},
					"max_concurrent":        map[string]any{"type": "integer", "description": "update_runner_config 时的全局最大并发数"},
					"default_window":        map[string]any{"type": "string", "description": "update_runner_config 时的默认执行窗口（如 23:00-07:00）"},
					"ask_window":            map[string]any{"type": "string", "description": "update_runner_config 时的人工决策即时提问窗口（如 09:30-00:30）"},
					"ask_digest_time":       map[string]any{"type": "string", "description": "update_runner_config 时的静默汇总推送时间（如 09:30）"},
					"notify_bot_role":       map[string]any{"type": "string", "description": "update_runner_config 时的通知机器人角色"},
					"component":             map[string]any{"type": "string", "enum": []string{"mcp_gateway", "auto_runner"}, "description": "toggle_component 时的目标组件"},
					"enabled":               map[string]any{"type": "boolean", "description": "toggle_component 时启用或停用"},
				},
				"required": []string{"action"},
			},
		},
		{
			Name:        "manage_integrations",
			Description: "管理外部系统连接（Jira / GitLab / GitHub）：查连接列表（list）、测试连通性（test）、调整非密钥配置与选项（update_options，如名称、branch_limit、branch_sort）、启停（toggle，停用需 C# 二次确认）、删除（delete，需 C# 二次确认）。禁止在对话中传入明文密钥/Token。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":        map[string]any{"type": "string", "enum": connActions, "description": "操作类型"},
					"kind":          map[string]any{"type": "string", "description": "list 时的可选类型过滤：code_host / issue_tracker"},
					"connection_id": map[string]any{"type": "string", "description": "连接 ID 或名称"},
					"name":          map[string]any{"type": "string", "description": "update_options 时可选新名称"},
					"options":       map[string]any{"type": "object", "description": "update_options 时要合并的非敏感选项键值（如 branch_limit、branch_sort）"},
					"enabled":       map[string]any{"type": "boolean", "description": "toggle 时是否启用"},
				},
				"required": []string{"action"},
			},
		},
		{
			Name:        "manage_llm_routing",
			Description: "管理 LLM 模型配置与场景路由：查模型列表（list_profiles）、测试模型连通性（test_profile）、查场景路由（list_routes）、切换场景路由（update_routes，支持 report/bot/digest/knowledge_qa）、启停模型（toggle_profile，停用需 C# 二次确认且禁止停用唯一可用模型）。禁止在对话中传入明文 API Key。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":              map[string]any{"type": "string", "enum": llmActions, "description": "操作类型"},
					"profile_id":          map[string]any{"type": "string", "description": "LLM 模型配置 ID 或名称"},
					"prompt":              map[string]any{"type": "string", "description": "test_profile 时的测试提示词"},
					"scenario":            map[string]any{"type": "string", "enum": []string{"report", "bot", "digest", "knowledge_qa"}, "description": "update_routes 时的目标场景"},
					"primary_profile_id":  map[string]any{"type": "string", "description": "update_routes 时的主模型配置 ID 或名称"},
					"fallback_profile_id": map[string]any{"type": "string", "description": "update_routes 时的备选模型配置 ID 或名称（留空清空）"},
					"enabled":             map[string]any{"type": "boolean", "description": "toggle_profile 时是否启用"},
				},
				"required": []string{"action"},
			},
		},
		{
			Name:        "manage_bots_and_outbox",
			Description: "管理机器人实例状态、定时/事件推送路由与发件箱：查机器人（list_bots）、测试发送（test_bot）、查/建/改/删/立即触发推送路由（list_routes / create_route / update_route / delete_route / trigger_route）、查/刷新/重发/删除发件箱（list_outbox / flush_outbox / retry_outbox / delete_outbox）。删除操作需 C# 二次确认；禁止停用/删除当前响应机器人自身。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":     map[string]any{"type": "string", "enum": botActions, "description": "操作类型"},
					"bot_id":     map[string]any{"type": "string", "description": "机器人 ID 或名称"},
					"route_id":   map[string]any{"type": "string", "description": "推送路由 ID 或名称"},
					"outbox_id":  map[string]any{"type": "string", "description": "发件箱消息 ID"},
					"name":       map[string]any{"type": "string", "description": "路由名称"},
					"role":       map[string]any{"type": "string", "description": "路由职责角色（inspection/report/digest/task_entry）"},
					"event_kind": map[string]any{"type": "string", "enum": []string{"inspection", "task_alert", "report", "inbound_command"}, "description": "路由类型：inspection（高频例行巡检）/ task_alert（阻塞告警）/ report（订阅工作报告定时生成事件，无需独立 cron）"},
					"cron_expr":  map[string]any{"type": "string", "description": "Cron 定时表达式（仅 inspection / task_alert 需要；report 订阅自动跟随报告模板定时）"},
					"filter":     map[string]any{"type": "object", "description": "路由配置键值（巡检支持 project/issue_assignee/include_tasks/include_issues/include_mrs/silent_when_empty/template；报告订阅支持 report_config_ids；通用支持 target）"},
					"enabled":    map[string]any{"type": "boolean", "description": "是否启用"},
					"target":     map[string]any{"type": "string", "description": "test_bot 时的目标接收人"},
					"message":    map[string]any{"type": "string", "description": "test_bot 时的测试消息"},
					"status":     map[string]any{"type": "string", "description": "list_outbox 时的状态过滤（pending/sent/failed/dead）"},
					"limit":      map[string]any{"type": "integer", "description": "list_outbox 返回条数，默认 20"},
				},
				"required": []string{"action"},
			},
		},
	}

	if allowWrite {
		tools = append(tools,
			components.ToolDefinition{
				Name:        "manage_workflow_templates",
				Description: "管理自主执行工作流模板：新建（create）、更新（update）、重置内置模板（reset，需 C# 二次确认）、删除自定义模板（delete，需 C# 二次确认）。查询模板请用 list_workflow_templates。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"action":              map[string]any{"type": "string", "enum": []string{"create", "update", "reset", "delete"}, "description": "操作类型"},
						"template_id":         map[string]any{"type": "string", "description": "模板 ID（update/reset/delete 必填，create 可选）"},
						"name":                map[string]any{"type": "string", "description": "模板名称"},
						"description":         map[string]any{"type": "string", "description": "模板说明"},
						"workspace_mode":      map[string]any{"type": "string", "enum": []string{"worktree", "readonly"}, "description": "工作区模式"},
						"step_execution_mode": map[string]any{"type": "string", "enum": []string{"single_session", "per_step"}, "description": "步骤执行模式"},
						"prompt_template":     map[string]any{"type": "string", "description": "主提示词模板"},
						"allowed_paths":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "允许改动路径白名单"},
						"forbidden_paths":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "禁止改动路径黑名单"},
						"verify_commands":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "验证命令列表"},
						"max_diff_files":      map[string]any{"type": "integer", "description": "最大改动文件数"},
						"max_diff_lines":      map[string]any{"type": "integer", "description": "最大改动行数"},
						"timeout_sec":         map[string]any{"type": "integer", "description": "超时时间（秒）"},
						"delivery_policy":     map[string]any{"type": "string", "description": "交付策略"},
						"enabled":             map[string]any{"type": "boolean", "description": "是否启用"},
					},
					"required": []string{"action"},
				},
			},
		)
		if enableAutoPickup {
			tools = append(tools,
				components.ToolDefinition{
					Name:        "manage_pickup_rules",
					Description: "管理自主执行自动接单规则：新建规则（create）或删除规则（delete，需 C# 二次确认）。查询和手动评估规则请用 preflight_and_runner_health。",
					Parameters: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"action":          map[string]any{"type": "string", "enum": []string{"create", "delete"}, "description": "操作类型"},
							"rule_id":         map[string]any{"type": "string", "description": "delete 时的规则 ID 或名称"},
							"name":            map[string]any{"type": "string", "description": "create 时的规则名称"},
							"task_status":     map[string]any{"type": "string", "description": "匹配的任务状态，默认 ready"},
							"required_tags":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "需命中的标签列表"},
							"template_id":     map[string]any{"type": "string", "description": "触发的工作流模板 ID"},
							"runner_id":       map[string]any{"type": "string", "description": "可选指定 Runner ID"},
							"schedule_mode":   map[string]any{"type": "string", "description": "调度方式：immediate / window"},
							"schedule_window": map[string]any{"type": "string", "description": "调度时段"},
							"delivery_policy": map[string]any{"type": "string", "description": "可选交付策略"},
							"enabled":         map[string]any{"type": "boolean", "description": "是否启用"},
						},
						"required": []string{"action"},
					},
				},
			)
		}
		tools = append(tools,
			components.ToolDefinition{
				Name:        "manage_repo_and_workstation_sources",
				Description: "管理代码仓库源、工作站扫描目录配置与工作站 AI 对话采集源：create/update/delete_repo_source、get/save_workspace_config、list/create/update/delete_workstation_source、sync_local_workstation。所有删除操作均走 C# 二次确认。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"action":            map[string]any{"type": "string", "enum": []string{"create_repo_source", "update_repo_source", "delete_repo_source", "get_workspace_config", "save_workspace_config", "list_workstation_sources", "create_workstation_source", "update_workstation_source", "delete_workstation_source", "sync_local_workstation"}, "description": "操作类型"},
						"source_id":         map[string]any{"type": "string", "description": "仓库源或工作站采集源 ID"},
						"workstation_id":    map[string]any{"type": "string", "description": "工作站 ID"},
						"connection_id":     map[string]any{"type": "string", "description": "remote_host 仓库源绑定的外部代码托管连接 ID"},
						"name":              map[string]any{"type": "string", "description": "源名称"},
						"mode":              map[string]any{"type": "string", "enum": []string{"workstation", "server_local", "remote_host"}, "description": "仓库源模式"},
						"driver":            map[string]any{"type": "string", "enum": agentsource.SupportedDrivers(), "description": "工作站 AI 采集源驱动"},
						"base_dir":          map[string]any{"type": "string", "description": "工作站 AI 采集源自定义目录"},
						"roots":             map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "本地扫描根目录列表"},
						"max_depth":         map[string]any{"type": "integer", "description": "目录最大扫描深度"},
						"exclude_names":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "忽略目录名列表"},
						"search_filter":     map[string]any{"type": "string", "description": "远端仓库源搜索过滤词"},
						"selected_projects": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "远端仓库源指定项目路径列表"},
						"max_threads":       map[string]any{"type": "integer", "description": "工作站 AI 采集源最大会话数"},
						"redact_secrets":    map[string]any{"type": "boolean", "description": "是否脱敏对话内容"},
						"enabled":           map[string]any{"type": "boolean", "description": "是否启用"},
					},
					"required": []string{"action"},
				},
			},
		)
	}

	return tools
}

// executeBotSystemConfigTool 分发执行系统配置与运维工具，并落实凭据拦截、防自锁与两阶段确认约束。
func (s *Service) executeBotSystemConfigTool(
	ctx context.Context,
	store *storage.Store,
	b domain.BotInstance,
	sender string,
	allowWrite bool,
	name string,
	args botToolArgs,
) (string, bool) {
	switch name {
	case "manage_system_overview":
		action := strings.ToLower(args.str("action"))
		switch action {
		case "status":
			statuses := s.ComponentStatuses(ctx)
			return mustToolJSON(map[string]any{"count": len(statuses), "components": statuses}), true

		case "get_config":
			cfg := s.Config()
			return mustToolJSON(map[string]any{
				"server": map[string]any{
					"mode":         cfg.Server.Mode,
					"host":         cfg.Server.EffectiveHost(),
					"port":         cfg.Server.Port,
					"auth_enabled": cfg.Server.AuthEnabled,
				},
				"git":             cfg.Git,
				"mcp":             cfg.Components.MCP,
				"runner":          cfg.Components.Runner,
				"orbit":           cfg.Orbit,
				"progress_digest": cfg.ProgressDigest,
			}), true

		case "update_orbit_layout":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			sector := strings.ToLower(strings.TrimSpace(args.str("sector")))
			validSector := false
			for _, k := range config.OrbitSectorKeys {
				if k == sector {
					validSector = true
					break
				}
			}
			if !validSector {
				return toolErrJSON(fmt.Errorf("sector 必填且必须为 tasks / products / components / repos / issues 之一")), true
			}

			cfg := s.Config()
			nextOrbit := cfg.Orbit
			if nextOrbit.Sectors == nil {
				nextOrbit = config.DefaultOrbitConfig()
			}
			// 深拷贝星区映射，避免在参数校验失败或落盘前意外污染内存中的全局配置副本。
			copiedSectors := make(map[string]config.OrbitSectorConfig, len(nextOrbit.Sectors))
			for k, v := range nextOrbit.Sectors {
				cpCaps := append([]int(nil), v.RingCapacities...)
				cpPins := make(map[string]int, len(v.NodeRings))
				for nk, nv := range v.NodeRings {
					cpPins[nk] = nv
				}
				v.RingCapacities = cpCaps
				v.NodeRings = cpPins
				copiedSectors[k] = v
			}
			nextOrbit.Sectors = copiedSectors

			sc, ok := nextOrbit.Sectors[sector]
			if !ok {
				sc = config.DefaultOrbitSectorConfig()
			}
			if sc.NodeRings == nil {
				sc.NodeRings = map[string]int{}
			}
			defaultCaps := []int{4, 8, 12, 16, 20}

			if rc := args.optIntPtr("ring_count"); rc != nil {
				n := *rc
				if n < 1 || n > 5 {
					return toolErrJSON(fmt.Errorf("ring_count 必须在 1~5 之间，当前为 %d", n)), true
				}
				sc.RingCount = n
			}
			if sc.RingCount < 1 {
				sc.RingCount = 2
			}
			if sc.RingCount > 5 {
				sc.RingCount = 5
			}
			// Ensure RingCapacities matches RingCount
			resized := make([]int, sc.RingCount)
			for i := 0; i < sc.RingCount; i++ {
				if i < len(sc.RingCapacities) && sc.RingCapacities[i] >= 1 {
					resized[i] = sc.RingCapacities[i]
				} else {
					resized[i] = defaultCaps[i]
				}
			}
			sc.RingCapacities = resized

			// Apply full ring_capacities array if provided
			if rawCaps, exists := args.raw["ring_capacities"]; exists && rawCaps != nil {
				arr, ok := rawCaps.([]any)
				if !ok || len(arr) == 0 {
					return toolErrJSON(fmt.Errorf("ring_capacities 必须为正整数数组")), true
				}
				newCaps := make([]int, sc.RingCount)
				copy(newCaps, sc.RingCapacities)
				for i := 0; i < len(arr) && i < sc.RingCount; i++ {
					var val int
					switch v := arr[i].(type) {
					case float64:
						val = int(v)
					case int:
						val = v
					}
					if val < 1 || val > 100 {
						return toolErrJSON(fmt.Errorf("第 %d 层容量必须在 1~100 之间", i+1)), true
					}
					newCaps[i] = val
				}
				sc.RingCapacities = newCaps
			}

			// Apply single-ring update (ring_index + ring_capacity) if provided
			if rIdx := args.optIntPtr("ring_index"); rIdx != nil {
				rCap := args.optIntPtr("ring_capacity")
				if rCap == nil {
					return toolErrJSON(fmt.Errorf("指定 ring_index 时必须同时提供 ring_capacity")), true
				}
				if *rIdx < 1 || *rIdx > sc.RingCount {
					return toolErrJSON(fmt.Errorf("ring_index=%d 超出当前星区层数（1~%d）", *rIdx, sc.RingCount)), true
				}
				if *rCap < 1 || *rCap > 100 {
					return toolErrJSON(fmt.Errorf("ring_capacity=%d 必须在 1~100 之间", *rCap)), true
				}
				sc.RingCapacities[*rIdx-1] = *rCap
			}

			if so := strings.TrimSpace(args.str("sort_order")); so != "" {
				if so != "newest_first" && so != "oldest_first" {
					return toolErrJSON(fmt.Errorf("sort_order 仅支持 newest_first 或 oldest_first")), true
				}
				sc.SortOrder = so
			}

			if args.bool("clear_pins", false) {
				sc.NodeRings = map[string]int{}
			}

			// 调整层数或单层容量后裁剪越界及超容的手动固定节点，但保留暂未出现在当前快照中的历史固定项。
			snap, err := s.OrbitSnapshot(ctx)
			if err != nil {
				return toolErrJSON(err), true
			}
			sectorItems := extractSectorLayoutItems(snap, sector, sc.SortOrder)
			presentSet := make(map[string]bool, len(sectorItems))
			for _, it := range sectorItems {
				presentSet[it.ID] = true
			}
			usedPins := make([]int, sc.RingCount+1)
			prunedPins := map[string]int{}
			for _, it := range sectorItems {
				r := sc.NodeRings[it.ID]
				if r >= 1 && r <= sc.RingCount && usedPins[r] < sc.RingCapacities[r-1] {
					prunedPins[it.ID] = r
					usedPins[r]++
				}
			}
			// Keep pins for nodes not currently in snapshot if within ring_count
			for nid, r := range sc.NodeRings {
				if !presentSet[nid] && r >= 1 && r <= sc.RingCount {
					prunedPins[nid] = r
				}
			}
			sc.NodeRings = prunedPins

			// Apply pin_node / pin_ring if provided
			if pinHint := strings.TrimSpace(args.str("pin_node")); pinHint != "" {
				pinRingPtr := args.optIntPtr("pin_ring")
				if pinRingPtr == nil {
					return toolErrJSON(fmt.Errorf("指定 pin_node 时必须提供 pin_ring（1~%d 固定，0 取消固定）", sc.RingCount)), true
				}
				targetRing := *pinRingPtr
				if targetRing < 0 || targetRing > sc.RingCount {
					return toolErrJSON(fmt.Errorf("pin_ring=%d 超出范围（0~%d）", targetRing, sc.RingCount)), true
				}
				lowerHint := strings.ToLower(pinHint)
				var exactID string
				var partials []OrbitSectorNodeLayout
				for _, it := range sectorItems {
					if it.ID == pinHint || strings.EqualFold(it.Label, pinHint) {
						exactID = it.ID
						break
					}
					if strings.Contains(strings.ToLower(it.Label), lowerHint) || strings.Contains(strings.ToLower(it.ID), lowerHint) {
						partials = append(partials, it)
					}
				}
				if exactID == "" {
					if len(partials) == 1 {
						exactID = partials[0].ID
					} else if len(partials) > 1 {
						cands := make([]string, 0, len(partials))
						for _, p := range partials {
							cands = append(cands, fmt.Sprintf("%s (%s)", p.Label, p.ID))
						}
						return mustToolJSON(map[string]any{
							"needs_disambiguation": true,
							"candidates":           cands,
							"message":              fmt.Sprintf("节点「%s」匹配到多个候选，请明确指定完整名称或 ID", pinHint),
						}), true
					} else {
						return toolErrJSON(fmt.Errorf("在星区 %s 中未找到匹配「%s」的节点", sector, pinHint)), true
					}
				}
				if targetRing == 0 {
					delete(sc.NodeRings, exactID)
				} else {
					otherPins := 0
					for _, it := range sectorItems {
						if it.ID != exactID && sc.NodeRings[it.ID] == targetRing {
							otherPins++
						}
					}
					capLimit := sc.RingCapacities[targetRing-1]
					if otherPins >= capLimit {
						return toolErrJSON(fmt.Errorf("第 %d 层手动固定已达上限（%d/%d），请先调大该层容量或取消其他节点固定", targetRing, capLimit, capLimit)), true
					}
					sc.NodeRings[exactID] = targetRing
				}
			}

			nextOrbit.Sectors[sector] = sc
			updated, err := s.UpdateSystemConfig(SystemConfigPatch{Orbit: &nextOrbit})
			if err != nil {
				return toolErrJSON(err), true
			}
			newLayout := ComputeOrbitSectorLayout(snap, updated.Orbit, sector)
			return mustToolJSON(map[string]any{
				"ok":           true,
				"sector":       sector,
				"orbit_config": updated.Orbit.Sectors[sector],
				"orbit_layout": newLayout,
			}), true

		case "list_mcp":
			clients, err := s.ListMCPClients(ctx)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{
				"count":   len(clients),
				"clients": clients,
				"note":    "出于安全策略，MCP Token 创建或轮换请在白屏系统设置中执行。",
			}), true

		case "update_git_config":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			cfg := s.Config()
			nextGit := cfg.Git
			if args.has("author_aliases") {
				nextGit.AuthorAliases = args.strSlice("author_aliases")
			}
			if args.has("auto_reconcile_rebase") {
				nextGit.AutoReconcileRebase = args.bool("auto_reconcile_rebase", nextGit.AutoReconcileRebase)
			}
			if args.has("base_branch_patterns") {
				nextGit.BaseBranchPatterns = args.strSlice("base_branch_patterns")
			}
			updated, err := s.UpdateComponentConfig(components.KindCodeHost, ComponentConfigInput{Git: &nextGit})
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "git": updated.Git}), true

		case "update_runner_config":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			cfg := s.Config()
			nextR := cfg.Components.Runner
			if v := args.optIntPtr("max_concurrent"); v != nil && *v > 0 {
				nextR.MaxConcurrent = *v
			}
			if args.has("default_window") {
				nextR.DefaultWindow = args.str("default_window")
			}
			if args.has("ask_window") {
				nextR.AskWindow = args.str("ask_window")
			}
			if args.has("ask_digest_time") {
				nextR.AskDigestTime = args.str("ask_digest_time")
			}
			if args.has("notify_bot_role") {
				nextR.NotifyBotRole = args.str("notify_bot_role")
			}
			updated, err := s.UpdateComponentConfig(components.KindAutoRunner, ComponentConfigInput{Runner: &nextR})
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "runner": updated.Components.Runner}), true

		case "toggle_component":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			comp := strings.ToLower(args.str("component"))
			enable := args.bool("enabled", true)
			if comp != "mcp_gateway" && comp != "auto_runner" {
				return toolErrJSON(fmt.Errorf("component 仅支持 mcp_gateway 或 auto_runner")), true
			}
			if !enable {
				previewMD := fmt.Sprintf("**高风险操作待确认：停用核心组件**\n- 目标组件：`%s`\n- 停用后该组件关联的自动调度或外部接入将暂停。", comp)
				act, err := s.stageBotPendingAction(ctx, b, sender, "disable_component", "停用组件 "+comp, disableComponentPayload{Kind: comp}, previewMD)
				if err != nil {
					return toolErrJSON(err), true
				}
				return mustToolJSON(formatPendingActionPreview(act)), true
			}
			cfg := s.Config()
			if comp == "mcp_gateway" {
				m := cfg.Components.MCP
				m.Enabled = true
				updated, err := s.UpdateComponentConfig(components.KindMCPGateway, ComponentConfigInput{MCP: &m})
				if err != nil {
					return toolErrJSON(err), true
				}
				return mustToolJSON(map[string]any{"ok": true, "mcp": updated.Components.MCP}), true
			}
			r := cfg.Components.Runner
			r.Enabled = true
			updated, err := s.UpdateComponentConfig(components.KindAutoRunner, ComponentConfigInput{Runner: &r})
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "runner": updated.Components.Runner}), true

		default:
			return toolErrJSON(fmt.Errorf("不支持的 manage_system_overview action %q", action)), true
		}

	case "manage_integrations":
		action := strings.ToLower(args.str("action"))
		// 安全门控：阻止通过机器人对话提交明文凭据，凭据写入统一收口到 Web 加密表单。
		if args.has("secret") || args.has("token") || args.has("password") {
			return toolErrJSON(fmt.Errorf("出于安全策略，禁止通过机器人对话传入明文密钥/Token；新增或修改凭据请前往白屏「系统设置」操作")), true
		}
		resolveConn := func(hint string) (domain.IntegrationConnection, error) {
			conns, err := s.ListConnections(ctx, "")
			if err != nil {
				return domain.IntegrationConnection{}, err
			}
			needle := strings.TrimSpace(hint)
			for _, c := range conns {
				if c.ID == needle || strings.EqualFold(c.Name, needle) {
					return c, nil
				}
			}
			return domain.IntegrationConnection{}, fmt.Errorf("未找到匹配「%s」的外部连接", needle)
		}
		switch action {
		case "list":
			conns, err := s.ListConnections(ctx, args.str("kind"))
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"count": len(conns), "connections": conns}), true

		case "test":
			c, err := resolveConn(args.str("connection_id"))
			if err != nil {
				return toolErrJSON(err), true
			}
			res, err := s.TestConnection(ctx, c.ID)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"connection_id": c.ID, "name": c.Name, "result": res}), true

		case "update_options":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			c, err := resolveConn(args.str("connection_id"))
			if err != nil {
				return toolErrJSON(err), true
			}
			in := UpdateConnectionInput{Name: args.optStrPtr("name")}
			if patchOpts := args.strMap("options"); patchOpts != nil {
				merged := map[string]string{}
				for k, v := range c.Options {
					merged[k] = v
				}
				for k, v := range patchOpts {
					low := strings.ToLower(k)
					if strings.Contains(low, "secret") || strings.Contains(low, "token") || strings.Contains(low, "password") || strings.Contains(low, "key") {
						return toolErrJSON(fmt.Errorf("禁止通过对话修改敏感选项 %q", k)), true
					}
					merged[k] = v
				}
				in.Options = &merged
			}
			updated, err := s.UpdateConnection(ctx, c.ID, in)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "connection": updated}), true

		case "toggle":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			c, err := resolveConn(args.str("connection_id"))
			if err != nil {
				return toolErrJSON(err), true
			}
			enable := args.bool("enabled", true)
			if !enable {
				previewMD := fmt.Sprintf("**高风险操作待确认：停用外部连接**\n- 连接：**%s**（`%s` · %s/%s）\n- 停用后相关工单/MR 同步与代码托管查询将跳过该连接。", c.Name, c.ID, c.Kind, c.Driver)
				act, err := s.stageBotPendingAction(ctx, b, sender, "connection_risk", "停用外部连接「"+c.Name+"」", connectionRiskPayload{
					Op: "disable", ConnectionID: c.ID, Name: c.Name,
				}, previewMD)
				if err != nil {
					return toolErrJSON(err), true
				}
				return mustToolJSON(formatPendingActionPreview(act)), true
			}
			updated, err := s.UpdateConnection(ctx, c.ID, UpdateConnectionInput{Enabled: &enable})
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "connection": updated}), true

		case "delete":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			c, err := resolveConn(args.str("connection_id"))
			if err != nil {
				return toolErrJSON(err), true
			}
			previewMD := fmt.Sprintf("**高风险操作待确认：删除外部连接**\n- 连接：**%s**（`%s` · %s/%s · %s）\n- 删除后将同时移除其本地凭据引用。", c.Name, c.ID, c.Kind, c.Driver, c.BaseURL)
			act, err := s.stageBotPendingAction(ctx, b, sender, "connection_risk", "删除外部连接「"+c.Name+"」", connectionRiskPayload{
				Op: "delete", ConnectionID: c.ID, Name: c.Name,
			}, previewMD)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(formatPendingActionPreview(act)), true

		default:
			return toolErrJSON(fmt.Errorf("不支持的 manage_integrations action %q", action)), true
		}

	case "manage_llm_routing":
		action := strings.ToLower(args.str("action"))
		if args.has("secret") || args.has("api_key") || args.has("token") {
			return toolErrJSON(fmt.Errorf("出于安全策略，禁止通过机器人对话传入明文 API Key；新增或更换密钥请前往白屏「系统设置」操作")), true
		}
		resolveProfile := func(hint string) (domain.LLMProfile, error) {
			list, err := s.ListLLMProfiles(ctx)
			if err != nil {
				return domain.LLMProfile{}, err
			}
			needle := strings.TrimSpace(hint)
			for _, p := range list {
				if p.ID == needle || strings.EqualFold(p.Name, needle) {
					return p, nil
				}
			}
			return domain.LLMProfile{}, fmt.Errorf("未找到匹配「%s」的 LLM 模型配置", needle)
		}
		switch action {
		case "list_profiles":
			list, err := s.ListLLMProfiles(ctx)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"count": len(list), "profiles": list}), true

		case "test_profile":
			p, err := resolveProfile(args.str("profile_id"))
			if err != nil {
				return toolErrJSON(err), true
			}
			res, err := s.TestLLMProfile(ctx, p.ID, args.str("prompt"))
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"profile_id": p.ID, "name": p.Name, "result": res}), true

		case "list_routes":
			routes, err := s.ListLLMRoutes(ctx)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"routes": routes}), true

		case "update_routes":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			scenario := strings.ToLower(args.str("scenario"))
			if scenario == "" {
				return toolErrJSON(fmt.Errorf("缺少 scenario（report / bot / digest / knowledge_qa）")), true
			}
			primaryID := args.str("primary_profile_id")
			if primaryID != "" {
				if p, err := resolveProfile(primaryID); err == nil {
					primaryID = p.ID
				} else {
					return toolErrJSON(err), true
				}
			}
			fallbackID := args.str("fallback_profile_id")
			if fallbackID != "" {
				if p, err := resolveProfile(fallbackID); err == nil {
					fallbackID = p.ID
				} else {
					return toolErrJSON(err), true
				}
			}
			curRoutes, err := s.ListLLMRoutes(ctx)
			if err != nil {
				return toolErrJSON(err), true
			}
			found := false
			for i := range curRoutes {
				if curRoutes[i].Scenario == scenario {
					curRoutes[i].ProfileID = primaryID
					curRoutes[i].FallbackProfileID = fallbackID
					found = true
					break
				}
			}
			if !found {
				curRoutes = append(curRoutes, domain.LLMRoute{
					Scenario:          scenario,
					ProfileID:         primaryID,
					FallbackProfileID: fallbackID,
				})
			}
			updated, err := s.UpdateLLMRoutes(ctx, curRoutes)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "routes": updated}), true

		case "toggle_profile":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			p, err := resolveProfile(args.str("profile_id"))
			if err != nil {
				return toolErrJSON(err), true
			}
			enable := args.bool("enabled", true)
			if !enable {
				// 防自锁保护：禁止通过机器人对话停用最后一个可用 LLM 配置，避免停用后机器人自身彻底失语无法恢复。
				all, _ := s.ListLLMProfiles(ctx)
				enabledOthers := 0
				for _, item := range all {
					if item.Enabled && item.ID != p.ID {
						enabledOthers++
					}
				}
				if enabledOthers == 0 {
					return toolErrJSON(fmt.Errorf("防自锁保护：模型「%s」是当前唯一已启用的 LLM 配置，禁止通过对话停用", p.Name)), true
				}
				previewMD := fmt.Sprintf("**高风险操作待确认：停用 LLM 模型配置**\n- 模型：**%s**（`%s` · `%s`）\n- 停用后引用该模型的场景将回退至备选模型。", p.Name, p.ID, p.Model)
				act, err := s.stageBotPendingAction(ctx, b, sender, "disable_llm_profile", "停用 LLM 模型「"+p.Name+"」", disableLLMProfilePayload{
					ProfileID: p.ID, Name: p.Name,
				}, previewMD)
				if err != nil {
					return toolErrJSON(err), true
				}
				return mustToolJSON(formatPendingActionPreview(act)), true
			}
			updated, err := s.UpdateLLMProfile(ctx, p.ID, LLMProfileInput{Enabled: &enable})
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "profile": updated}), true

		default:
			return toolErrJSON(fmt.Errorf("不支持的 manage_llm_routing action %q", action)), true
		}

	case "manage_bots_and_outbox":
		action := strings.ToLower(args.str("action"))
		if args.has("secret") || args.has("token") {
			return toolErrJSON(fmt.Errorf("出于安全策略，禁止通过机器人对话传入明文机器人 Secret；请在白屏操作")), true
		}
		resolveBot := func(hint string) (domain.BotInstance, error) {
			bots, err := s.ListBotInstances(ctx)
			if err != nil {
				return domain.BotInstance{}, err
			}
			needle := strings.TrimSpace(hint)
			if needle == "" {
				return b, nil
			}
			for _, item := range bots {
				if item.ID == needle || strings.EqualFold(item.Name, needle) {
					return item, nil
				}
			}
			return domain.BotInstance{}, fmt.Errorf("未找到匹配「%s」的机器人实例", needle)
		}
		resolveRoute := func(hint string) (domain.BotRoute, error) {
			routes, err := s.ListBotRoutes(ctx)
			if err != nil {
				return domain.BotRoute{}, err
			}
			needle := strings.TrimSpace(hint)
			for _, r := range routes {
				if r.ID == needle || strings.EqualFold(r.Name, needle) {
					return r, nil
				}
			}
			return domain.BotRoute{}, fmt.Errorf("未找到匹配「%s」的机器人推送路由", needle)
		}
		switch action {
		case "list_bots":
			bots, err := s.ListBotInstances(ctx)
			if err != nil {
				return toolErrJSON(err), true
			}
			out := make([]map[string]any, 0, len(bots))
			for _, item := range bots {
				out = append(out, map[string]any{
					"id":             item.ID,
					"name":           item.Name,
					"driver":         item.Driver,
					"roles":          item.Roles,
					"enabled":        item.Enabled,
					"status":         item.Status,
					"is_current_bot": item.ID == b.ID,
					"last_error":     item.LastError,
				})
			}
			return mustToolJSON(map[string]any{"count": len(out), "bots": out}), true

		case "test_bot":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			targetBot, err := resolveBot(args.str("bot_id"))
			if err != nil {
				return toolErrJSON(err), true
			}
			msg, err := s.TestBotInstance(ctx, targetBot.ID, args.str("target"), args.str("message"))
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "outbox_message": msg}), true

		case "list_routes":
			routes, err := s.ListBotRoutes(ctx)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"count": len(routes), "routes": routes}), true

		case "create_route":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			route, err := s.CreateBotRoute(ctx, BotRouteInput{
				BotID:     args.str("bot_id"),
				Name:      args.str("name"),
				Role:      args.str("role"),
				EventKind: args.str("event_kind"),
				CronExpr:  args.str("cron_expr"),
				Filter:    args.strMap("filter"),
				Enabled:   args.optBoolPtr("enabled"),
			})
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "route": route}), true

		case "update_route":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			existing, err := resolveRoute(args.str("route_id"))
			if err != nil {
				return toolErrJSON(err), true
			}
			in := BotRouteInput{
				BotID:     firstNonEmpty(args.str("bot_id"), existing.BotID),
				Name:      firstNonEmpty(args.str("name"), existing.Name),
				Role:      firstNonEmpty(args.str("role"), existing.Role),
				EventKind: firstNonEmpty(args.str("event_kind"), existing.EventKind),
				CronExpr:  existing.CronExpr,
				Filter:    existing.Filter,
				Enabled:   args.optBoolPtr("enabled"),
			}
			if args.has("cron_expr") {
				in.CronExpr = args.str("cron_expr")
			}
			if f := args.strMap("filter"); f != nil {
				in.Filter = f
			}
			updated, err := s.UpdateBotRoute(ctx, existing.ID, in)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "route": updated}), true

		case "delete_route":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			existing, err := resolveRoute(args.str("route_id"))
			if err != nil {
				return toolErrJSON(err), true
			}
			previewMD := fmt.Sprintf("**高风险操作待确认：删除机器人推送路由**\n- 路由：**%s**（`%s` · 类型：`%s` · Cron：`%s`）", existing.Name, existing.ID, existing.EventKind, existing.CronExpr)
			act, err := s.stageBotPendingAction(ctx, b, sender, "delete_bot_route", "删除机器人路由「"+existing.Name+"」", deleteBotRoutePayload{
				RouteID: existing.ID, Name: existing.Name,
			}, previewMD)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(formatPendingActionPreview(act)), true

		case "trigger_route":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			existing, err := resolveRoute(args.str("route_id"))
			if err != nil {
				return toolErrJSON(err), true
			}
			queued, err := s.TriggerBotRoute(ctx, existing.ID, "")
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "route_id": existing.ID, "queued_count": len(queued)}), true

		case "list_outbox":
			limit := args.int("limit", 20)
			if limit <= 0 || limit > 50 {
				limit = 20
			}
			list, err := s.ListOutboxMessages(ctx, args.str("status"), limit)
			if err != nil {
				return toolErrJSON(err), true
			}
			out := make([]map[string]any, 0, len(list))
			for _, m := range list {
				out = append(out, map[string]any{
					"id":         m.ID,
					"bot_name":   m.BotName,
					"title":      m.Title,
					"status":     m.Status,
					"attempts":   m.Attempts,
					"last_error": m.LastError,
					"created_at": m.CreatedAt.Local().Format("2006-01-02 15:04"),
				})
			}
			return mustToolJSON(map[string]any{"count": len(out), "messages": out}), true

		case "flush_outbox":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			res, err := s.FlushOutbox(ctx)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "result": res}), true

		case "retry_outbox":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			oid := args.str("outbox_id")
			if oid == "" {
				return toolErrJSON(fmt.Errorf("缺少 outbox_id")), true
			}
			res, err := s.RetryOutboxMessage(ctx, oid)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "result": res}), true

		case "delete_outbox":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			oid := args.str("outbox_id")
			if oid == "" {
				return toolErrJSON(fmt.Errorf("缺少 outbox_id")), true
			}
			previewMD := fmt.Sprintf("**高风险操作待确认：删除发件箱记录**\n- OutboxID：`%s`", oid)
			act, err := s.stageBotPendingAction(ctx, b, sender, "delete_outbox_message", "删除发件箱记录 "+oid, deleteOutboxPayload{
				OutboxID: oid, Title: oid,
			}, previewMD)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(formatPendingActionPreview(act)), true

		// 防自锁保护：禁止在机器人对话内停用或删除机器人实例，避免误杀当前响应通道导致失联。
		case "disable_bot", "delete_bot":
			return toolErrJSON(fmt.Errorf("防自锁保护：不支持通过机器人对话停用或删除机器人实例，请前往白屏系统设置操作")), true

		default:
			return toolErrJSON(fmt.Errorf("不支持的 manage_bots_and_outbox action %q", action)), true
		}

	case "manage_workflow_templates":
		if !allowWrite {
			return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
		}
		action := strings.ToLower(args.str("action"))
		switch action {
		case "create":
			tpl, err := s.CreateWorkflowTemplate(ctx, WorkflowTemplateInput{
				ID:                args.str("template_id"),
				Name:              args.str("name"),
				Description:       args.str("description"),
				WorkspaceMode:     args.str("workspace_mode"),
				StepExecutionMode: args.str("step_execution_mode"),
				PromptTemplate:    args.str("prompt_template"),
				AllowedPaths:      args.strSlice("allowed_paths"),
				ForbiddenPaths:    args.strSlice("forbidden_paths"),
				VerifyCommands:    args.strSlice("verify_commands"),
				MaxDiffFiles:      args.optIntPtr("max_diff_files"),
				MaxDiffLines:      args.optIntPtr("max_diff_lines"),
				TimeoutSec:        args.optIntPtr("timeout_sec"),
				DeliveryPolicy:    args.str("delivery_policy"),
				Enabled:           args.optBoolPtr("enabled"),
			})
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "template": tpl}), true

		case "update":
			tid := args.str("template_id")
			if tid == "" {
				return toolErrJSON(fmt.Errorf("缺少 template_id")), true
			}
			tpl, err := s.UpdateWorkflowTemplate(ctx, tid, WorkflowTemplateInput{
				Name:              args.str("name"),
				Description:       args.str("description"),
				WorkspaceMode:     args.str("workspace_mode"),
				StepExecutionMode: args.str("step_execution_mode"),
				PromptTemplate:    args.str("prompt_template"),
				AllowedPaths:      args.strSlice("allowed_paths"),
				ForbiddenPaths:    args.strSlice("forbidden_paths"),
				VerifyCommands:    args.strSlice("verify_commands"),
				MaxDiffFiles:      args.optIntPtr("max_diff_files"),
				MaxDiffLines:      args.optIntPtr("max_diff_lines"),
				TimeoutSec:        args.optIntPtr("timeout_sec"),
				DeliveryPolicy:    args.str("delivery_policy"),
				Enabled:           args.optBoolPtr("enabled"),
			})
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "template": tpl}), true

		case "reset", "delete":
			tid := args.str("template_id")
			if tid == "" {
				return toolErrJSON(fmt.Errorf("缺少 template_id")), true
			}
			tpls, _ := s.ListWorkflowTemplates(ctx)
			tplName := tid
			for _, t := range tpls {
				if t.ID == tid {
					tplName = t.Name
					break
				}
			}
			verb := "删除工作流模板"
			if action == "reset" {
				verb = "重置内置工作流模板为默认值"
			}
			previewMD := fmt.Sprintf("**高风险操作待确认：%s**\n- 模板：**%s**（`%s`）", verb, tplName, tid)
			act, err := s.stageBotPendingAction(ctx, b, sender, "workflow_template_risk", verb+"「"+tplName+"」", workflowTemplateRiskPayload{
				Op: action, TemplateID: tid, Name: tplName,
			}, previewMD)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(formatPendingActionPreview(act)), true

		default:
			return toolErrJSON(fmt.Errorf("不支持的 manage_workflow_templates action %q", action)), true
		}

	case "manage_pickup_rules":
		if !allowWrite {
			return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
		}
		action := strings.ToLower(args.str("action"))
		switch action {
		case "create":
			rule, err := s.CreateAutoPickupRule(ctx, AutoPickupRuleInput{
				Name:           args.str("name"),
				TaskStatus:     args.str("task_status"),
				RequiredTags:   args.strSlice("required_tags"),
				TemplateID:     args.str("template_id"),
				RunnerID:       args.str("runner_id"),
				ScheduleMode:   args.str("schedule_mode"),
				ScheduleWindow: args.str("schedule_window"),
				DeliveryPolicy: args.str("delivery_policy"),
				Enabled:        args.optBoolPtr("enabled"),
			})
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "rule": rule}), true

		case "delete":
			rid := args.str("rule_id")
			if rid == "" {
				return toolErrJSON(fmt.Errorf("缺少 rule_id")), true
			}
			rules, err := s.ListAutoPickupRules(ctx)
			if err != nil {
				return toolErrJSON(err), true
			}
			var target *domain.AutoPickupRule
			for i := range rules {
				if rules[i].ID == rid || strings.EqualFold(rules[i].Name, rid) {
					target = &rules[i]
					break
				}
			}
			if target == nil {
				return toolErrJSON(fmt.Errorf("未找到自动接单规则 %q", rid)), true
			}
			previewMD := fmt.Sprintf("**高风险操作待确认：删除自动接单规则**\n- 规则：**%s**（`%s` · 模板：`%s`）", target.Name, target.ID, target.TemplateID)
			act, err := s.stageBotPendingAction(ctx, b, sender, "delete_pickup_rule", "删除自动接单规则「"+target.Name+"」", deletePickupRulePayload{
				RuleID: target.ID, Name: target.Name,
			}, previewMD)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(formatPendingActionPreview(act)), true

		default:
			return toolErrJSON(fmt.Errorf("不支持的 manage_pickup_rules action %q", action)), true
		}

	case "manage_repo_and_workstation_sources":
		if !allowWrite {
			return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
		}
		action := strings.ToLower(args.str("action"))
		switch action {
		case "create_repo_source":
			src, err := s.CreateRepoSource(ctx, RepoSourceInput{
				Name:             args.str("name"),
				Mode:             args.str("mode"),
				WorkstationID:    args.str("workstation_id"),
				ConnectionID:     args.str("connection_id"),
				Roots:            args.strSlice("roots"),
				MaxDepth:         args.int("max_depth", 0),
				ExcludeNames:     args.strSlice("exclude_names"),
				SearchFilter:     args.str("search_filter"),
				SelectedProjects: args.strSlice("selected_projects"),
				Enabled:          args.optBoolPtr("enabled"),
			})
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "source": src}), true

		case "update_repo_source":
			sid := args.str("source_id")
			if sid == "" {
				return toolErrJSON(fmt.Errorf("缺少 source_id")), true
			}
			src, err := s.UpdateRepoSource(ctx, sid, RepoSourceInput{
				Name:             args.str("name"),
				Mode:             args.str("mode"),
				WorkstationID:    args.str("workstation_id"),
				ConnectionID:     args.str("connection_id"),
				Roots:            args.strSlice("roots"),
				MaxDepth:         args.int("max_depth", 0),
				ExcludeNames:     args.strSlice("exclude_names"),
				SearchFilter:     args.str("search_filter"),
				SelectedProjects: args.strSlice("selected_projects"),
				Enabled:          args.optBoolPtr("enabled"),
			})
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "source": src}), true

		case "delete_repo_source":
			sid := args.str("source_id")
			if sid == "" {
				return toolErrJSON(fmt.Errorf("缺少 source_id")), true
			}
			srcs, _ := s.ListRepoSources(ctx)
			sName := sid
			for _, item := range srcs {
				if item.ID == sid {
					sName = item.Name
					break
				}
			}
			previewMD := fmt.Sprintf("**高风险操作待确认：删除代码仓库源**\n- 仓库源：**%s**（`%s`）", sName, sid)
			act, err := s.stageBotPendingAction(ctx, b, sender, "delete_repo_source", "删除仓库源「"+sName+"」", deleteRepoSourcePayload{
				SourceID: sid, Name: sName,
			}, previewMD)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(formatPendingActionPreview(act)), true

		case "get_workspace_config":
			wsID := args.str("workstation_id")
			if wsID == "" {
				return toolErrJSON(fmt.Errorf("缺少 workstation_id")), true
			}
			cfg, err := s.GetWorkstationWorkspaceConfig(ctx, wsID)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"config": cfg}), true

		case "save_workspace_config":
			wsID := args.str("workstation_id")
			if wsID == "" {
				return toolErrJSON(fmt.Errorf("缺少 workstation_id")), true
			}
			cur, _ := s.GetWorkstationWorkspaceConfig(ctx, wsID)
			cur.WorkstationID = wsID
			if args.has("roots") {
				cur.Roots = args.strSlice("roots")
			}
			if v := args.int("max_depth", 0); v > 0 {
				cur.MaxDepth = v
			}
			if args.has("exclude_names") {
				cur.ExcludeNames = args.strSlice("exclude_names")
			}
			saved, err := s.SaveWorkstationWorkspaceConfig(ctx, cur)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "config": saved}), true

		case "list_workstation_sources":
			wsID := args.str("workstation_id")
			if wsID == "" {
				return toolErrJSON(fmt.Errorf("缺少 workstation_id")), true
			}
			srcs, err := s.ListWorkstationSources(ctx, wsID)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"count": len(srcs), "sources": srcs}), true

		case "create_workstation_source":
			wsID := args.str("workstation_id")
			if wsID == "" {
				return toolErrJSON(fmt.Errorf("缺少 workstation_id")), true
			}
			src, err := s.CreateWorkstationSource(ctx, wsID, WorkstationSourceInput{
				Driver:        args.str("driver"),
				Name:          args.str("name"),
				BaseDir:       args.optStrPtr("base_dir"),
				Enabled:       args.optBoolPtr("enabled"),
				RedactSecrets: args.optBoolPtr("redact_secrets"),
				MaxThreads:    args.optIntPtr("max_threads"),
			})
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "source": src}), true

		case "update_workstation_source":
			wsID := args.str("workstation_id")
			sid := args.str("source_id")
			if wsID == "" || sid == "" {
				return toolErrJSON(fmt.Errorf("workstation_id 与 source_id 不能为空")), true
			}
			src, err := s.UpdateWorkstationSource(ctx, wsID, sid, WorkstationSourceInput{
				Name:          args.str("name"),
				BaseDir:       args.optStrPtr("base_dir"),
				Enabled:       args.optBoolPtr("enabled"),
				RedactSecrets: args.optBoolPtr("redact_secrets"),
				MaxThreads:    args.optIntPtr("max_threads"),
			})
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "source": src}), true

		case "delete_workstation_source":
			wsID := args.str("workstation_id")
			sid := args.str("source_id")
			if wsID == "" || sid == "" {
				return toolErrJSON(fmt.Errorf("workstation_id 与 source_id 不能为空")), true
			}
			previewMD := fmt.Sprintf("**高风险操作待确认：删除工作站 AI 采集源**\n- 工作站：`%s`\n- 采集源 ID：`%s`", wsID, sid)
			act, err := s.stageBotPendingAction(ctx, b, sender, "delete_workstation_source", "删除工作站采集源 "+sid, deleteWorkstationSourcePayload{
				WorkstationID: wsID, SourceID: sid, Name: sid,
			}, previewMD)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(formatPendingActionPreview(act)), true

		case "sync_local_workstation":
			wsID := args.str("workstation_id")
			if wsID == "" {
				return toolErrJSON(fmt.Errorf("缺少 workstation_id")), true
			}
			res, err := s.SyncLocalWorkstation(ctx, wsID)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "result": res}), true

		default:
			return toolErrJSON(fmt.Errorf("不支持的 manage_repo_and_workstation_sources action %q", action)), true
		}

	default:
		return "", false
	}
}
