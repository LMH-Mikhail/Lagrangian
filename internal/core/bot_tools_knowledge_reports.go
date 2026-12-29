// 文件职责：装配并执行机器人对话中的星轨总览、知识库、工作报告及 AI 对话历史相关 Tool Calling 工具。
// 关键不变量：写操作受 allowWrite 策略严格门控；覆写已有文档与删除知识库/报告配置/历史快照均走 C# 两阶段确认，
// 且严禁通过对话通道传入明文凭据参数。

package core

import (
	"context"
	"fmt"
	"strings"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

// buildBotKnowledgeReportsOrbitAgentTools 按当前机器人的写权限动态装配星轨、知识库、报告与 AI 对话工具定义。
func buildBotKnowledgeReportsOrbitAgentTools(allowWrite bool) []components.ToolDefinition {
	kbActions := []string{"list_bases", "list_docs", "read_doc", "doc_links"}
	if allowWrite {
		kbActions = append(kbActions, "sync_base", "create_base", "save_doc", "delete_base")
	}
	reportActions := []string{"list_configs", "list_snapshots", "get_snapshot"}
	if allowWrite {
		reportActions = append(reportActions, "create_config", "update_config", "delete_config", "delete_snapshot", "dispatch_snapshot")
	}
	agentActions := []string{"list", "detail"}
	if allowWrite {
		agentActions = append(agentActions, "sync_local", "ignore", "restore", "link_task", "unlink_task")
	}

	return []components.ToolDefinition{
		{
			Name:        "get_orbit_snapshot",
			Description: "获取星轨总览全局态势快照与真实星轨层级排布（按用户配置的层数、每层容量上限、加入时间排序与手动固定规则，返回各星区第 1..N 层与未上轨节点列表）。当用户询问星轨层级、第几层有哪些任务/仓库/组件/工单/产品线时必须调用此工具。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"sector": map[string]any{
						"type":        "string",
						"enum":        []string{"all", "tasks", "products", "components", "repos", "issues"},
						"description": "可选：指定要展开完整星轨层级列表的星区（tasks/products/components/repos/issues/all）；留空默认展开 tasks 完整层级并返回其余星区汇总。",
					},
				},
			},
		},
		{
			Name:        "manage_knowledge",
			Description: "管理知识库与文档：查看知识库（list_bases）、列出目录文档（list_docs）、读取全文（read_doc）、查看双向链接与反向链接（doc_links）、同步知识库（sync_base）、挂载本地或免密远端知识库（create_base）、新建或更新文档（save_doc，覆写已有文档需 C# 二次确认）、删除知识库（delete_base，需 C# 二次确认）。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":      map[string]any{"type": "string", "enum": kbActions, "description": "操作类型"},
					"kb_id":       map[string]any{"type": "string", "description": "知识库 ID 或名称（留空在仅有 1 个知识库时自动选中）"},
					"rel_path":    map[string]any{"type": "string", "description": "文档相对路径（如 notes/arch.md 或 reports/matrix.html）"},
					"search":      map[string]any{"type": "string", "description": "list_docs 时的可选路径或标题筛选词"},
					"content":     map[string]any{"type": "string", "description": "save_doc 时的完整 Markdown 正文"},
					"name":        map[string]any{"type": "string", "description": "create_base 时的知识库名称"},
					"source_type": map[string]any{"type": "string", "enum": []string{"local_dir", "remote_git"}, "description": "create_base 时的来源类型"},
					"location":    map[string]any{"type": "string", "description": "create_base 时的本地目录或免密 Git 仓库地址"},
					"branch":      map[string]any{"type": "string", "description": "create_base 为 remote_git 时的分支名"},
					"readonly":    map[string]any{"type": "boolean", "description": "create_base 时是否只读，默认 false"},
				},
				"required": []string{"action"},
			},
		},
		{
			Name:        "manage_reports",
			Description: "管理工作报告配置与历史快照：查/建/改/删报告配置（list_configs / create_config / update_config / delete_config）、查历史快照列表与详情（list_snapshots / get_snapshot）、删快照（delete_snapshot，需 C# 二次确认）、手动推送指定快照到机器人（dispatch_snapshot）。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":         map[string]any{"type": "string", "enum": reportActions, "description": "操作类型"},
					"config_id":      map[string]any{"type": "string", "description": "报告配置 ID 或名称"},
					"snapshot_id":    map[string]any{"type": "string", "description": "历史报告快照 ID"},
					"limit":          map[string]any{"type": "integer", "description": "list_snapshots 返回条数上限，默认 15"},
					"name":           map[string]any{"type": "string", "description": "报告配置名称"},
					"period_type":    map[string]any{"type": "string", "enum": []string{"daily", "weekly", "monthly", "custom"}, "description": "报告周期类型"},
					"sources":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "数据来源列表（tasks/commits/remote_links/agent_threads/knowledge）"},
					"template":       map[string]any{"type": "string", "description": "自定义 Markdown 报告模板"},
					"llm_profile_id": map[string]any{"type": "string", "description": "可选指定 LLM 模型配置 ID"},
					"verify_facts":   map[string]any{"type": "boolean", "description": "是否启用事实核验"},
					"cron_expr":      map[string]any{"type": "string", "description": "可选定时生成 Cron 表达式（仅定时生成存档；若需自动推送请在机器人规则中订阅此模板）"},
					"bot_role":       map[string]any{"type": "string", "description": "dispatch_snapshot 手动推送时的目标机器人职责角色（如 report）"},
					"bot_id":         map[string]any{"type": "string", "description": "dispatch_snapshot 时可选指定目标机器人 ID"},
					"target":         map[string]any{"type": "string", "description": "dispatch_snapshot 时可选指定接收人 userid"},
					"enabled":        map[string]any{"type": "boolean", "description": "是否启用"},
				},
				"required": []string{"action"},
			},
		},
		{
			Name:        "manage_agent_threads",
			Description: "管理 AI 对话历史：查询对话列表（list）、查看单条对话正文摘要与关联任务（detail）、同步本机 AI 对话（sync_local）、忽略/恢复对话（ignore / restore）、关联或解绑到任务（link_task / unlink_task）。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":         map[string]any{"type": "string", "enum": agentActions, "description": "操作类型"},
					"thread_id":      map[string]any{"type": "string", "description": "对话线程 ID（detail/ignore/restore/link_task/unlink_task 必填）"},
					"task_id":        map[string]any{"type": "string", "description": "link_task / unlink_task 时的任务 ID 或标题关键词"},
					"workstation_id": map[string]any{"type": "string", "description": "list 时的可选工作站 ID 筛选"},
					"source":         map[string]any{"type": "string", "description": "list 时的可选来源过滤（codex / antigravity）"},
					"search":         map[string]any{"type": "string", "description": "list 时的可选关键词"},
					"ignored":        map[string]any{"type": "string", "enum": []string{"exclude", "only", "all"}, "description": "list 时的忽略状态筛选，默认 exclude"},
					"limit":          map[string]any{"type": "integer", "description": "list 返回条数上限，默认 20"},
					"slot_id":        map[string]any{"type": "string", "description": "sync_local 时可选采集槽位 ID"},
				},
				"required": []string{"action"},
			},
		},
	}
}

func (s *Service) resolveBotKnowledgeBase(ctx context.Context, hint string) (domain.KnowledgeBase, []domain.KnowledgeBase, error) {
	bases, err := s.ListKnowledgeBases(ctx)
	if err != nil {
		return domain.KnowledgeBase{}, nil, err
	}
	if len(bases) == 0 {
		return domain.KnowledgeBase{}, nil, fmt.Errorf("当前尚未挂载任何知识库")
	}
	needle := strings.TrimSpace(hint)
	if needle == "" {
		if len(bases) == 1 {
			return bases[0], nil, nil
		}
		return domain.KnowledgeBase{}, bases, nil
	}
	low := strings.ToLower(needle)
	var partial []domain.KnowledgeBase
	for _, kb := range bases {
		if kb.ID == needle || strings.EqualFold(kb.Name, needle) {
			return kb, nil, nil
		}
		if strings.Contains(strings.ToLower(kb.Name), low) {
			partial = append(partial, kb)
		}
	}
	if len(partial) == 1 {
		return partial[0], nil, nil
	}
	if len(partial) > 1 {
		return domain.KnowledgeBase{}, partial, nil
	}
	return domain.KnowledgeBase{}, nil, fmt.Errorf("未找到匹配「%s」的知识库", needle)
}

func kbCandidatesJSON(hint string, bases []domain.KnowledgeBase) string {
	out := make([]map[string]any, 0, len(bases))
	for _, kb := range bases {
		out = append(out, map[string]any{
			"id":          kb.ID,
			"name":        kb.Name,
			"source_type": kb.SourceType,
			"doc_count":   kb.DocCount,
			"readonly":    kb.ReadOnly,
		})
	}
	return mustToolJSON(map[string]any{
		"needs_disambiguation": true,
		"message":              fmt.Sprintf("匹配「%s」的知识库有多个，请向用户确认具体 kb_id", hint),
		"candidates":           out,
	})
}

// executeBotKnowledgeReportsOrbitAgentTool 分发执行星轨、知识库、报告与 AI 对话工具；
// 返回的 bool 指示该工具名是否归属本模块，以便主路由继续向下游工具组尝试匹配。
func (s *Service) executeBotKnowledgeReportsOrbitAgentTool(
	ctx context.Context,
	store *storage.Store,
	b domain.BotInstance,
	sender string,
	allowWrite bool,
	name string,
	args botToolArgs,
) (string, bool) {
	switch name {
	case "get_orbit_snapshot":
		reqSector := strings.ToLower(strings.TrimSpace(args.str("sector")))
		snap, allLayouts, err := s.OrbitSectorLayouts(ctx, "all")
		if err != nil {
			return toolErrJSON(err), true
		}
		nodesByKind := map[string]int{}
		for _, n := range snap.Nodes {
			nodesByKind[n.Kind]++
		}
		sectorSummary := map[string]any{}
		detailedLayers := map[string]OrbitSectorLayout{}
		for k, lay := range allLayouts {
			sectorSummary[k] = map[string]any{
				"ring_count":      lay.RingCount,
				"ring_capacities": lay.RingCapacities,
				"total_capacity":  lay.TotalCapacity,
				"sort_order":      lay.SortOrder,
				"total_nodes":     lay.TotalNodes,
				"on_orbit_count":  lay.OnOrbitCount,
				"overflow_count":  lay.OverflowCount,
			}
			if reqSector == "all" || (reqSector == "" && k == "tasks") || reqSector == k {
				detailedLayers[k] = lay
			}
		}
		return mustToolJSON(map[string]any{
			"center_label":   snap.CenterLabel,
			"mode":           snap.Mode,
			"host_os":        snap.HostOS,
			"stats":          snap.Stats,
			"nodes_by_kind":  nodesByKind,
			"sector_summary": sectorSummary,
			"orbit_layers":   detailedLayers,
		}), true

	case "manage_knowledge":
		action := strings.ToLower(args.str("action"))
		switch action {
		case "list_bases":
			bases, err := s.ListKnowledgeBases(ctx)
			if err != nil {
				return toolErrJSON(err), true
			}
			out := make([]map[string]any, 0, len(bases))
			for _, kb := range bases {
				out = append(out, map[string]any{
					"id":             kb.ID,
					"name":           kb.Name,
					"source_type":    kb.SourceType,
					"location":       kb.Location,
					"branch":         kb.Branch,
					"readonly":       kb.ReadOnly,
					"doc_count":      kb.DocCount,
					"last_error":     kb.LastError,
					"last_synced_at": kb.LastSyncedAt,
				})
			}
			return mustToolJSON(map[string]any{"count": len(out), "bases": out}), true

		case "list_docs":
			kb, cands, err := s.resolveBotKnowledgeBase(ctx, args.str("kb_id"))
			if err != nil {
				return toolErrJSON(err), true
			}
			if len(cands) > 0 {
				return kbCandidatesJSON(args.str("kb_id"), cands), true
			}
			docs, err := s.ListKnowledgeDocs(ctx, kb.ID)
			if err != nil {
				return toolErrJSON(err), true
			}
			search := strings.ToLower(args.str("search"))
			out := make([]map[string]any, 0, len(docs))
			for _, d := range docs {
				if search != "" &&
					!strings.Contains(strings.ToLower(d.RelPath), search) &&
					!strings.Contains(strings.ToLower(d.Title), search) {
					continue
				}
				if len(out) >= 40 {
					break
				}
				out = append(out, map[string]any{
					"rel_path":   d.RelPath,
					"title":      d.Title,
					"size_bytes": d.SizeBytes,
					"updated_at": d.UpdatedAt.Local().Format("2006-01-02 15:04"),
				})
			}
			return mustToolJSON(map[string]any{"kb_id": kb.ID, "kb_name": kb.Name, "count": len(out), "docs": out}), true

		case "read_doc":
			kb, cands, err := s.resolveBotKnowledgeBase(ctx, args.str("kb_id"))
			if err != nil {
				return toolErrJSON(err), true
			}
			if len(cands) > 0 {
				return kbCandidatesJSON(args.str("kb_id"), cands), true
			}
			relPath := args.str("rel_path")
			if relPath == "" {
				return toolErrJSON(fmt.Errorf("缺少 rel_path")), true
			}
			doc, err := s.ReadKnowledgeDoc(ctx, kb.ID, relPath)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{
				"kb_id":      kb.ID,
				"kb_name":    kb.Name,
				"rel_path":   doc.Doc.RelPath,
				"title":      doc.Doc.Title,
				"size_bytes": doc.Doc.SizeBytes,
				"content":    truncateRunes(doc.Content, 3500),
				"truncated":  len([]rune(doc.Content)) > 3500,
			}), true

		case "doc_links":
			kb, cands, err := s.resolveBotKnowledgeBase(ctx, args.str("kb_id"))
			if err != nil {
				return toolErrJSON(err), true
			}
			if len(cands) > 0 {
				return kbCandidatesJSON(args.str("kb_id"), cands), true
			}
			graph, err := s.KnowledgeGraph(ctx, kb.ID)
			if err != nil {
				return toolErrJSON(err), true
			}
			relPath := args.str("rel_path")
			if relPath == "" {
				return mustToolJSON(map[string]any{
					"kb_id":      kb.ID,
					"kb_name":    kb.Name,
					"node_count": len(graph.Nodes),
					"edge_count": len(graph.Edges),
				}), true
			}
			var outgoing, backlinks []string
			for _, e := range graph.Edges {
				if e.Source == relPath {
					outgoing = append(outgoing, e.Target)
				}
				if e.Target == relPath {
					backlinks = append(backlinks, e.Source)
				}
			}
			return mustToolJSON(map[string]any{
				"kb_id":     kb.ID,
				"rel_path":  relPath,
				"outgoing":  outgoing,
				"backlinks": backlinks,
			}), true

		case "sync_base":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			kb, cands, err := s.resolveBotKnowledgeBase(ctx, args.str("kb_id"))
			if err != nil {
				return toolErrJSON(err), true
			}
			if len(cands) > 0 {
				return kbCandidatesJSON(args.str("kb_id"), cands), true
			}
			synced, err := s.SyncKnowledgeBase(ctx, kb.ID)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": synced.LastError == "", "kb": synced}), true

		case "create_base":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			// 安全门控：禁止经由对话或 LLM 参数传递明文密钥，需鉴权的远端知识库必须在 Web 加密表单配置。
			if args.has("secret") || args.has("token") || args.has("password") {
				return toolErrJSON(fmt.Errorf("出于安全策略，禁止通过机器人对话传入明文密钥/Token；如需配置鉴权远端知识库，请前往白屏「知识库」管理界面操作")), true
			}
			kb, err := s.CreateKnowledgeBase(ctx, CreateKnowledgeBaseInput{
				Name:       args.str("name"),
				SourceType: args.str("source_type"),
				Location:   args.str("location"),
				Branch:     args.str("branch"),
				ReadOnly:   args.bool("readonly", false),
			})
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "kb": kb}), true

		case "save_doc":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			kb, cands, err := s.resolveBotKnowledgeBase(ctx, args.str("kb_id"))
			if err != nil {
				return toolErrJSON(err), true
			}
			if len(cands) > 0 {
				return kbCandidatesJSON(args.str("kb_id"), cands), true
			}
			relPath := args.str("rel_path")
			content := args.str("content")
			if relPath == "" {
				return toolErrJSON(fmt.Errorf("缺少 rel_path")), true
			}
			if kb.ReadOnly {
				return toolErrJSON(fmt.Errorf("知识库「%s」为只读模式，无法写入文档", kb.Name)), true
			}
			// 区分新建与覆写：已有文档的覆写属于破坏性变更，必须挂起为 C# 待确认预览；全新文档允许直接写入。
			if existing, rerr := s.ReadKnowledgeDoc(ctx, kb.ID, relPath); rerr == nil {
				previewMD := fmt.Sprintf("**高风险操作待确认：覆写已有知识库文档**\n- 知识库：**%s**（`%s`）\n- 文档路径：`%s`\n- 原内容大小：%d 字节 → 新内容长度：%d 字符\n- 新内容摘要：%s",
					kb.Name, kb.ID, existing.Doc.RelPath, existing.Doc.SizeBytes, len([]rune(content)), truncateRunes(content, 200))
				act, err := s.stageBotPendingAction(ctx, b, sender, "overwrite_knowledge_doc", "覆写文档 "+kb.Name+"/"+relPath, overwriteKnowledgeDocPayload{
					KBID:    kb.ID,
					KBName:  kb.Name,
					RelPath: relPath,
					Content: content,
				}, previewMD)
				if err != nil {
					return toolErrJSON(err), true
				}
				return mustToolJSON(formatPendingActionPreview(act)), true
			}
			saved, err := s.SaveKnowledgeDoc(ctx, kb.ID, relPath, content)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "kb_id": kb.ID, "doc": saved.Doc}), true

		case "delete_base":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			kb, cands, err := s.resolveBotKnowledgeBase(ctx, args.str("kb_id"))
			if err != nil {
				return toolErrJSON(err), true
			}
			if len(cands) > 0 {
				return kbCandidatesJSON(args.str("kb_id"), cands), true
			}
			previewMD := fmt.Sprintf("**高风险操作待确认：删除知识库配置**\n- 知识库：**%s**（ID: `%s` · 类型：`%s`）\n- 文档数：%d 篇（将移除知识库挂载与全文索引）",
				kb.Name, kb.ID, kb.SourceType, kb.DocCount)
			act, err := s.stageBotPendingAction(ctx, b, sender, "delete_knowledge_base", "删除知识库「"+kb.Name+"」", deleteKnowledgeBasePayload{
				KBID:   kb.ID,
				KBName: kb.Name,
			}, previewMD)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(formatPendingActionPreview(act)), true

		default:
			return toolErrJSON(fmt.Errorf("不支持的 manage_knowledge action %q", action)), true
		}

	case "manage_reports":
		action := strings.ToLower(args.str("action"))
		resolveReportConfig := func(hint string) (domain.ReportConfig, error) {
			cfgs, err := s.ListReportConfigs(ctx)
			if err != nil {
				return domain.ReportConfig{}, err
			}
			needle := strings.TrimSpace(hint)
			for _, c := range cfgs {
				if c.ID == needle || strings.EqualFold(c.Name, needle) {
					return c, nil
				}
			}
			return domain.ReportConfig{}, fmt.Errorf("未找到匹配「%s」的工作报告配置", needle)
		}
		switch action {
		case "list_configs":
			cfgs, err := s.ListReportConfigs(ctx)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"count": len(cfgs), "configs": cfgs}), true

		case "create_config":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			cfg, err := s.CreateReportConfig(ctx, ReportConfigInput{
				Name:         args.str("name"),
				PeriodType:   args.str("period_type"),
				Sources:      args.strSlice("sources"),
				Template:     args.str("template"),
				LLMProfileID: args.str("llm_profile_id"),
				VerifyFacts:  args.optBoolPtr("verify_facts"),
				CronExpr:     args.str("cron_expr"),
				BotRole:      args.str("bot_role"),
				Enabled:      args.optBoolPtr("enabled"),
			})
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "config": cfg}), true

		case "update_config":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			existing, err := resolveReportConfig(args.str("config_id"))
			if err != nil {
				return toolErrJSON(err), true
			}
			updated, err := s.UpdateReportConfig(ctx, existing.ID, ReportConfigInput{
				Name:         args.str("name"),
				PeriodType:   args.str("period_type"),
				Sources:      args.strSlice("sources"),
				Template:     args.str("template"),
				LLMProfileID: args.str("llm_profile_id"),
				VerifyFacts:  args.optBoolPtr("verify_facts"),
				CronExpr:     args.str("cron_expr"),
				BotRole:      args.str("bot_role"),
				Enabled:      args.optBoolPtr("enabled"),
			})
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "config": updated}), true

		case "delete_config":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			existing, err := resolveReportConfig(args.str("config_id"))
			if err != nil {
				return toolErrJSON(err), true
			}
			previewMD := fmt.Sprintf("**高风险操作待确认：删除工作报告配置**\n- 配置名称：**%s**（ID: `%s` · 周期：`%s`）", existing.Name, existing.ID, existing.PeriodType)
			act, err := s.stageBotPendingAction(ctx, b, sender, "delete_report_config", "删除报告配置「"+existing.Name+"」", deleteReportConfigPayload{
				ConfigID: existing.ID,
				Name:     existing.Name,
			}, previewMD)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(formatPendingActionPreview(act)), true

		case "list_snapshots":
			limit := args.int("limit", 15)
			if limit <= 0 || limit > 40 {
				limit = 15
			}
			snaps, err := s.ListReportSnapshots(ctx, args.str("config_id"), limit)
			if err != nil {
				return toolErrJSON(err), true
			}
			out := make([]map[string]any, 0, len(snaps))
			for _, sn := range snaps {
				out = append(out, map[string]any{
					"id":           sn.ID,
					"config_id":    sn.ConfigID,
					"title":        sn.Title,
					"period_start": sn.PeriodStart,
					"period_end":   sn.PeriodEnd,
					"status":       sn.Status,
					"created_at":   sn.CreatedAt.Local().Format("2006-01-02 15:04"),
				})
			}
			return mustToolJSON(map[string]any{"count": len(out), "snapshots": out}), true

		case "get_snapshot":
			sid := args.str("snapshot_id")
			if sid == "" {
				return toolErrJSON(fmt.Errorf("缺少 snapshot_id")), true
			}
			snap, err := s.GetReportSnapshot(ctx, sid)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{
				"id":           snap.ID,
				"title":        snap.Title,
				"period_start": snap.PeriodStart,
				"period_end":   snap.PeriodEnd,
				"status":       snap.Status,
				"rendered_md":  truncateRunes(snap.RenderedMD, 3500),
				"fact_check":   snap.FactCheck,
			}), true

		case "delete_snapshot":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			sid := args.str("snapshot_id")
			if sid == "" {
				return toolErrJSON(fmt.Errorf("缺少 snapshot_id")), true
			}
			snap, err := s.GetReportSnapshot(ctx, sid)
			if err != nil {
				return toolErrJSON(err), true
			}
			previewMD := fmt.Sprintf("**高风险操作待确认：删除历史报告快照**\n- 标题：**%s**（ID: `%s` · 周期：%s ~ %s）", snap.Title, snap.ID, snap.PeriodStart, snap.PeriodEnd)
			act, err := s.stageBotPendingAction(ctx, b, sender, "delete_report_snapshot", "删除报告快照「"+snap.Title+"」", deleteReportSnapshotPayload{
				SnapshotID: snap.ID,
				Title:      snap.Title,
			}, previewMD)
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(formatPendingActionPreview(act)), true

		case "dispatch_snapshot":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			sid := args.str("snapshot_id")
			if sid == "" {
				return toolErrJSON(fmt.Errorf("缺少 snapshot_id")), true
			}
			msgs, err := s.DispatchReportSnapshot(ctx, sid, args.str("bot_id"), args.str("bot_role"), args.str("target"))
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "queued_count": len(msgs), "messages": msgs}), true

		default:
			return toolErrJSON(fmt.Errorf("不支持的 manage_reports action %q", action)), true
		}

	case "manage_agent_threads":
		action := strings.ToLower(args.str("action"))
		switch action {
		case "list":
			limit := args.int("limit", 20)
			if limit <= 0 || limit > 40 {
				limit = 20
			}
			threads, err := s.ListAgentThreads(ctx, storage.AgentThreadFilter{
				WorkstationID: args.str("workstation_id"),
				Source:        args.str("source"),
				Search:        args.str("search"),
				Ignored:       args.str("ignored"),
				Limit:         limit,
			})
			if err != nil {
				return toolErrJSON(err), true
			}
			out := make([]map[string]any, 0, len(threads))
			for _, th := range threads {
				out = append(out, map[string]any{
					"id":             th.ID,
					"title":          th.Title,
					"source":         th.Source,
					"workstation_id": th.WorkstationID,
					"workspace":      th.Workspace,
					"summary":        truncateRunes(th.Summary, 160),
					"ignored":        th.Ignored,
					"updated_at":     th.UpdatedAt.Local().Format("2006-01-02 15:04"),
				})
			}
			return mustToolJSON(map[string]any{"count": len(out), "threads": out}), true

		case "detail":
			tid := args.str("thread_id")
			if tid == "" {
				return toolErrJSON(fmt.Errorf("缺少 thread_id")), true
			}
			det, err := s.GetAgentThreadDetail(ctx, tid)
			if err != nil {
				return toolErrJSON(err), true
			}
			msgs := make([]map[string]any, 0, 10)
			start := 0
			if len(det.Messages) > 10 {
				start = len(det.Messages) - 10
			}
			for _, m := range det.Messages[start:] {
				msgs = append(msgs, map[string]any{
					"role":    m.Role,
					"content": truncateRunes(m.Content, 320),
				})
			}
			return mustToolJSON(map[string]any{
				"thread":          det.Thread,
				"linked_task_ids": det.LinkedTaskIDs,
				"message_count":   len(det.Messages),
				"recent_messages": msgs,
			}), true

		case "sync_local":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			res, err := s.SyncLocalAgents(ctx, args.str("slot_id"))
			if err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "result": res}), true

		case "ignore":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			tid := args.str("thread_id")
			if tid == "" {
				return toolErrJSON(fmt.Errorf("缺少 thread_id")), true
			}
			if err := s.IgnoreAgentThread(ctx, tid); err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "thread_id": tid, "ignored": true}), true

		case "restore":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			tid := args.str("thread_id")
			if tid == "" {
				return toolErrJSON(fmt.Errorf("缺少 thread_id")), true
			}
			if err := s.RestoreAgentThread(ctx, tid); err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "thread_id": tid, "ignored": false}), true

		case "link_task", "unlink_task":
			if !allowWrite {
				return toolErrJSON(fmt.Errorf("当前机器人未开启写入权限")), true
			}
			threadID := args.str("thread_id")
			if threadID == "" {
				return toolErrJSON(fmt.Errorf("缺少 thread_id")), true
			}
			task, cands, err := s.resolveBotTask(ctx, store, args.str("task_id"), true)
			if err != nil {
				return toolErrJSON(err), true
			}
			if len(cands) > 0 {
				return taskCandidatesJSON(args.str("task_id"), cands), true
			}
			if action == "link_task" {
				if err := s.LinkTaskAgentThread(ctx, task.ID, threadID); err != nil {
					return toolErrJSON(err), true
				}
				return mustToolJSON(map[string]any{"ok": true, "task_id": task.ID, "thread_id": threadID, "linked": true}), true
			}
			if err := s.UnlinkTaskAgentThread(ctx, task.ID, threadID); err != nil {
				return toolErrJSON(err), true
			}
			return mustToolJSON(map[string]any{"ok": true, "task_id": task.ID, "thread_id": threadID, "linked": false}), true

		default:
			return toolErrJSON(fmt.Errorf("不支持的 manage_agent_threads action %q", action)), true
		}

	default:
		return "", false
	}
}
