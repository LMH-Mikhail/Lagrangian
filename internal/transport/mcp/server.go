// Package mcp 实现 Lagrangian 的通用 Model Context Protocol (MCP) 网关，
// 同时支持跨主机 Streamable HTTP / SSE、本地 stdio 直连以及 stdio -> HTTP 代理桥接，
// 并基于 JSON-RPC 2.0 协议与上下文写权限门控对外暴露任务、知识库、Wiki 与工作流编排工具。
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/core"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

const (
	ProtocolVersion = "2025-03-26"
	ServerName      = "lagrangian-mcp"
	ServerVersion   = "0.3.0"
)

type JSONRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type JSONRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *JSONRPCError   `json:"error,omitempty"`
}

type JSONRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type ToolSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Write       bool           `json:"-"`
}

type ResourceSpec struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description"`
	MimeType    string `json:"mimeType"`
}

type ctxKey string

const ctxKeyAllowWrite ctxKey = "mcp_allow_write"

// WithAllowWrite 将单次请求的最终生效写权限注入 ctx。
// 配合 HTTP 层的 mcpAuth 使用，使独立 MCP 客户端 Token 可以在全局 components.mcp.allow_write 开启时进一步收紧为只读。
func WithAllowWrite(ctx context.Context, allowWrite bool) context.Context {
	return context.WithValue(ctx, ctxKeyAllowWrite, allowWrite)
}

// allowWriteFromContext 读取单请求写权限；若未由鉴权中间件显式注入（例如本地 stdio 模式），则回退使用全局配置值。
func allowWriteFromContext(ctx context.Context, defaultAllow bool) bool {
	if ctx != nil {
		if v, ok := ctx.Value(ctxKeyAllowWrite).(bool); ok {
			return v
		}
	}
	return defaultAllow
}

// Gateway 封装 MCP 协议调度器，将 JSON-RPC 2.0 工具调用与资源读取映射至 core.Service。
type Gateway struct {
	svc *core.Service
}

// NewGateway 创建绑定到指定核心服务的 MCP 网关实例。
func NewGateway(svc *core.Service) *Gateway {
	return &Gateway{svc: svc}
}

// ToolCatalog 根据最终生效的 allowWrite 动态裁剪对外可见的 MCP 工具清单；
// 只读令牌下自动隐藏所有标记 Write=true 的变更类工具。
func (g *Gateway) ToolCatalog(allowWrite bool) []ToolSpec {
	all := []ToolSpec{
		{
			Name:        "lagrangian_orbit_snapshot",
			Description: "获取 Lagrangian 当前轨道总览（任务统计、关联仓库、在线工作节点与组件状态）",
			InputSchema: objSchema(nil, nil),
		},
		{
			Name:        "lagrangian_list_tasks",
			Description: "查询任务台账列表，支持按状态、关键词与归档标记过滤",
			InputSchema: objSchema(map[string]any{
				"status":           propStr("任务状态 key（如 in_progress、blocked），留空返回全部"),
				"q":                propStr("标题/描述关键词"),
				"include_archived": propBool("是否包含已归档任务"),
			}, nil),
		},
		{
			Name:        "lagrangian_get_task",
			Description: "获取指定任务的完整详情（进展、附件、仓库分支、提交、外部工单与关联的 Agent 对话）",
			InputSchema: objSchema(map[string]any{
				"task_id": propStr("任务 ID"),
			}, []string{"task_id"}),
		},
		{
			Name:        "lagrangian_list_knowledge_bases",
			Description: "列出已挂载的通用知识库（本地目录与远端 Git 仓库）及其同步状态",
			InputSchema: objSchema(nil, nil),
		},
		{
			Name:        "lagrangian_list_knowledge_docs",
			Description: "列出指定知识库内的文档路径与标题（支持按目录前缀过滤，写入新文档前可用于了解目标库既有目录结构、规范模板与索引文档）",
			InputSchema: objSchema(map[string]any{
				"base_id": propStr("知识库 ID 或名称（如「开发知识库」「项目知识库」「售后知识库」「基础知识库」或仓库名）"),
				"prefix":  propStr("可选：目录前缀过滤，例如 Rule/、00-索引/ 或产品线目录"),
				"limit":   propInt("最大返回条数（默认 100，最大 500）"),
			}, []string{"base_id"}),
		},
		{
			Name:        "lagrangian_sync_knowledge_base",
			Description: "同步指定知识库（远端 Git 知识库将拉取最新提交并重建检索索引；写入文档前建议先同步一次）",
			InputSchema: objSchema(map[string]any{
				"base_id": propStr("知识库 ID 或名称"),
			}, []string{"base_id"}),
		},
		{
			Name:        "lagrangian_search_knowledge",
			Description: "跨知识库执行 FTS5 全文检索（支持中英文）",
			InputSchema: objSchema(map[string]any{
				"query":   propStr("检索关键词"),
				"base_id": propStr("可选：限定单个知识库 ID 或名称"),
				"limit":   propInt("最大返回条数（默认 20）"),
			}, []string{"query"}),
		},
		{
			Name:        "lagrangian_read_knowledge_doc",
			Description: "读取指定知识库内某篇 Markdown 文档的完整内容（可用于读取 Rule 规范、模板与总索引）",
			InputSchema: objSchema(map[string]any{
				"base_id": propStr("知识库 ID 或名称"),
				"path":    propStr("文档相对路径，例如 00-索引/概览.md 或 Rule/开发文档规范.md"),
			}, []string{"base_id", "path"}),
		},
		{
			Name:        "lagrangian_list_agent_threads",
			Description: "列出从各工作节点同步的 Codex / Antigravity 对话索引与摘要（支持按节点、来源与关键词过滤）",
			InputSchema: objSchema(map[string]any{
				"workstation_id": propStr("可选：按工作节点 ID 过滤"),
				"source":         propStr("可选：codex 或 antigravity"),
				"q":              propStr("可选：按标题、工作目录或摘要搜索"),
				"limit":          propInt("最大返回条数（默认 30）"),
			}, nil),
		},
		{
			Name:        "lagrangian_create_task",
			Description: "创建一条新任务（需启用 MCP 写权限 allow_write）",
			Write:       true,
			InputSchema: objSchema(map[string]any{
				"title":       propStr("任务标题"),
				"description": propStr("任务描述"),
				"status":      propStr("任务状态 key，留空取默认首状态"),
				"priority":    propStr("优先级：low | medium | high | urgent"),
				"next_action": propStr("下一步动作"),
				"blocker":     propStr("当前阻塞原因"),
			}, []string{"title"}),
		},
		{
			Name:        "lagrangian_update_task",
			Description: "更新任务状态、优先级、下一步动作或阻塞信息（需启用 MCP 写权限 allow_write）",
			Write:       true,
			InputSchema: objSchema(map[string]any{
				"task_id":          propStr("任务 ID"),
				"title":            propStr("新标题（可选）"),
				"status":           propStr("新状态 key（可选）"),
				"priority":         propStr("新优先级（可选）"),
				"next_action":      propStr("下一步动作（可选）"),
				"blocker":          propStr("阻塞原因（可选）"),
				"resume_condition": propStr("恢复条件（可选）"),
			}, []string{"task_id"}),
		},
		{
			Name:        "lagrangian_add_progress",
			Description: "为指定任务记录阶段性开发进展与关键决策，来源自动标记为 mcp（编码 Agent 完成一个关键步骤/排障结论时建议调用；提供 step_key 可对同一步骤幂等更新不重复刷屏；需启用 MCP 写权限 allow_write）",
			Write:       true,
			InputSchema: objSchema(map[string]any{
				"task_id":     propStr("任务 ID"),
				"title":       propStr("本步骤进展标题"),
				"body":        propStr("进展详细内容（支持 Markdown，描述完成了什么与验证结果）"),
				"decision":    propStr("关键设计决策或排障根因结论（可选）"),
				"next_step":   propStr("下一步待推进动作或卡点（可选）"),
				"step_key":    propStr("步骤幂等键（可选，例如 feat-auth-step1；相同 step_key 会原地更新而非新增重复条目）"),
				"occurred_on": propStr("发生日期 YYYY-MM-DD（可选，默认当天）"),
			}, []string{"task_id", "title"}),
		},
		{
			Name:        "lagrangian_upload_task_attachment",
			Description: "为指定任务或某条工作进展上传附件（支持 Markdown/文本文件直接传 content，或图片/PDF/二进制文件传 content_base64；需启用 allow_write）",
			Write:       true,
			InputSchema: objSchema(map[string]any{
				"task_id":        propStr("任务 ID"),
				"filename":       propStr("附件文件名（含扩展名，例如 architecture.md、screenshot.png）"),
				"content":        propStr("UTF-8 文本文件内容（与 content_base64 二选一；适用于 .md/.txt/.json/.yaml/.log 等文本文件）"),
				"content_base64": propStr("Base64 编码的二进制文件内容（与 content 二选一；适用于图片、PDF 或其他二进制文件）"),
				"progress_id":    propStr("可选：关联到指定工作进展条目 ID（可取自 lagrangian_add_progress 返回的 id；留空则作为任务级附件）"),
				"mime_type":      propStr("可选：MIME 类型（留空时按文件名扩展名自动推断，例如 .md 自动设为 text/markdown）"),
			}, []string{"task_id", "filename"}),
		},
		{
			Name:        "lagrangian_delete_task_attachment",
			Description: "删除指定任务下的某条附件（需启用 allow_write）",
			Write:       true,
			InputSchema: objSchema(map[string]any{
				"task_id":       propStr("任务 ID"),
				"attachment_id": propStr("附件 ID（可通过 lagrangian_get_task 获取）"),
			}, []string{"task_id", "attachment_id"}),
		},
		{
			Name:        "lagrangian_digest_task_progress",
			Description: "触发服务端基于任务近期提交、MR/工单、AI 对话与 Agent 步骤记录，由 AI 提炼并更新当日阶段进展（需启用 allow_write）",
			Write:       true,
			InputSchema: objSchema(map[string]any{
				"task_id": propStr("任务 ID"),
				"date":    propStr("目标日期 YYYY-MM-DD（可选，默认当天）"),
				"force":   propBool("是否强制重新提炼（可选，默认 true）"),
			}, []string{"task_id"}),
		},
		{
			Name:        "lagrangian_list_subtasks",
			Description: "列出指定主任务下的全部子任务清单（含 MR/工单/验证/排查状态与人工锁定标记）",
			InputSchema: objSchema(map[string]any{
				"task_id": propStr("主任务 ID"),
			}, []string{"task_id"}),
		},
		{
			Name:        "lagrangian_upsert_subtask",
			Description: "在指定主任务下新增或更新一条子任务（传 subtask_id 为更新，留空为新增；需启用 allow_write）",
			Write:       true,
			InputSchema: objSchema(map[string]any{
				"task_id":    propStr("主任务 ID"),
				"subtask_id": propStr("可选：更新已有子任务时传入"),
				"title":      propStr("子任务标题"),
				"category":   propStr("分类：code_mr | issue | verification | deployment | investigation | general"),
				"status":     propStr("状态：todo | in_progress | blocked | done | canceled"),
				"detail":     propStr("进度或阻塞说明"),
			}, []string{"task_id"}),
		},
		{
			Name:        "lagrangian_refresh_task_live_state",
			Description: "立即同步指定任务的确定性子项并刷新顶部实时全景态快照与主状态（需启用 allow_write）",
			Write:       true,
			InputSchema: objSchema(map[string]any{
				"task_id": propStr("主任务 ID"),
			}, []string{"task_id"}),
		},
		{
			Name:        "lagrangian_save_knowledge_doc",
			Description: "向可写知识库创建或更新一篇文档（支持 .md / .markdown / .txt / .html / .htm；远端 Git 知识库将自动安全提交推送；需启用 allow_write）",
			Write:       true,
			InputSchema: objSchema(map[string]any{
				"base_id": propStr("知识库 ID 或名称"),
				"path":    propStr("文档相对路径（支持 .md / .markdown / .txt / .html / .htm 结尾）"),
				"content": propStr("文档全文内容（Markdown、纯文本或独立 HTML）"),
			}, []string{"base_id", "path", "content"}),
		},
		{
			Name:        "lagrangian_delete_knowledge_doc",
			Description: "从可写知识库中删除一篇已存在的文档（远端 Git 知识库将自动提交删除并安全推送，同时更新检索索引；需启用 allow_write）",
			Write:       true,
			InputSchema: objSchema(map[string]any{
				"base_id": propStr("知识库 ID 或名称"),
				"path":    propStr("要删除的文档相对路径（必须以 .md / .markdown / .txt / .html / .htm 结尾）"),
			}, []string{"base_id", "path"}),
		},
		{
			Name:        "lagrangian_link_agent_thread",
			Description: "将某条已同步的 Agent 对话索引绑定到指定任务（需启用 allow_write）",
			Write:       true,
			InputSchema: objSchema(map[string]any{
				"task_id":   propStr("任务 ID"),
				"thread_id": propStr("Agent 对话 ID"),
			}, []string{"task_id", "thread_id"}),
		},
		{
			Name:        "lagrangian_wiki_search",
			Description: "在线全文搜索已接入的 Wiki 平台（如 Confluence）全站或指定空间页面，返回页面 ID、标题、空间、版本号、摘要与链接",
			InputSchema: objSchema(map[string]any{
				"query":         propStr("搜索关键词"),
				"space_key":     propStr("可选：限定搜索指定空间 Key"),
				"connection_id": propStr("可选：Wiki 连接 ID，留空默认使用第一个启用的 Wiki 连接"),
				"limit":         propInt("最大返回条数，默认 20"),
			}, []string{"query"}),
		},
		{
			Name:        "lagrangian_wiki_get_page",
			Description: "按页面 ID 或完整页面 URL 读取已接入 Wiki 页面的 Markdown 内容、当前版本号与复杂宏检测结果；设置 include_raw_storage=true 可返回原始 Storage XHTML 用于精确局部修改",
			InputSchema: objSchema(map[string]any{
				"page_id_or_url":      propStr("Wiki 页面数字 ID 或完整页面 URL"),
				"connection_id":       propStr("可选：Wiki 连接 ID，留空默认使用第一个启用的 Wiki 连接"),
				"include_raw_storage": propBool("是否返回原始 Storage XHTML（当页面含复杂宏需精确编辑时设为 true）"),
			}, []string{"page_id_or_url"}),
		},
		{
			Name:        "lagrangian_wiki_create_page",
			Description: "在已接入的 Wiki 平台指定空间（可选父页面下）新建页面，默认支持 Markdown 自动转为 Wiki Storage 格式（需启用 allow_write）",
			Write:       true,
			InputSchema: objSchema(map[string]any{
				"space_key":      propStr("目标空间 Key"),
				"title":          propStr("页面标题"),
				"content":        propStr("页面正文（默认 Markdown；content_format=storage 时为原始 Storage XHTML）"),
				"parent_page_id": propStr("可选：父页面 ID"),
				"content_format": propStr("可选：markdown（默认）或 storage"),
				"connection_id":  propStr("可选：Wiki 连接 ID，留空默认使用第一个启用的 Wiki 连接"),
			}, []string{"space_key", "title", "content"}),
		},
		{
			Name:        "lagrangian_wiki_update_page",
			Description: "更新已接入的 Wiki 页面，必须提供 expected_version 乐观锁防并发覆盖；目标页含复杂宏时默认拒绝纯 Markdown 覆写，应先用 lagrangian_wiki_get_page(include_raw_storage=true) 获取原文并以 content_format=storage 精确回写（需启用 allow_write）",
			Write:       true,
			InputSchema: objSchema(map[string]any{
				"page_id":                propStr("目标页面 ID"),
				"expected_version":       propInt("当前页面版本号（必填，必须先通过 lagrangian_wiki_get_page 获取）"),
				"title":                  propStr("可选：新标题，留空保留原标题"),
				"content":                propStr("更新后的页面正文"),
				"content_format":         propStr("可选：markdown（默认）或 storage（修改含复杂宏的存量页面时使用）"),
				"version_message":        propStr("可选：本次版本变更说明"),
				"force_overwrite_macros": propBool("可选：确需用 Markdown 强制覆盖含复杂宏的页面时设为 true（默认 false）"),
				"connection_id":          propStr("可选：Wiki 连接 ID，留空默认使用第一个启用的 Wiki 连接"),
			}, []string{"page_id", "expected_version", "content"}),
		},
		{
			Name:        "lagrangian_link_task_wiki",
			Description: "将 Wiki（如 Confluence）需求或设计文档页面关联到指定任务（支持传入数字 Page ID 或完整页面 URL），关联后任务自动跟踪文档版本号，且自动执行会自动注入该文档正文（需启用 allow_write）",
			Write:       true,
			InputSchema: objSchema(map[string]any{
				"task_id":        propStr("任务 ID"),
				"page_id_or_url": propStr("Wiki 页面数字 ID 或完整页面 URL"),
				"connection_id":  propStr("可选：Wiki 连接 ID，留空默认使用第一个启用的 Wiki 连接"),
			}, []string{"task_id", "page_id_or_url"}),
		},
		{
			Name:        "lagrangian_list_workflow_templates",
			Description: "列出已核验且可用的自动执行模板清单（含知识库同步的唯一真源模板、必填入参 Schema、前置检查、护栏与适用执行入口），供 Agent 直接执行、外部编排平台任务下发或 Lagrangian 自动执行复用",
			InputSchema: objSchema(map[string]any{
				"target":             propStr("可选：按执行入口过滤（agent_direct / orchestrator / lagrangian_runner）"),
				"include_unverified": propBool("可选：是否包含尚未核验的 draft 模板（默认 false，仅返回已核验可用模板）"),
			}, nil),
		},
		{
			Name:        "lagrangian_render_workflow_template",
			Description: "校验指定自动执行模板的核验状态与必填入参，并输出标准化的五段式执行指令（入参表 + 前置就绪检查门禁 + 并发与轮次护栏 + 渲染后的流程正文 + 固定输出与回填契约）。缺参或未核验时直接返回逐字段校验错误",
			InputSchema: objSchema(map[string]any{
				"template_id":    propStr("模板 ID（来自 lagrangian_list_workflow_templates）"),
				"target":         propStr("执行入口：agent_direct / orchestrator / lagrangian_runner"),
				"inputs":         map[string]any{"type": "object", "description": "模板输入参数键值对对象"},
				"title_override": propStr("可选：自定义标题覆盖模板默认标题"),
			}, []string{"template_id", "inputs"}),
		},
		{
			Name:        "lagrangian_dispatch_orchestrator_task",
			Description: "基于已核验模板执行强入参校验与标准单据渲染，并直接向外部编排平台（如 Multica）创建单条或批量（batch_items）独立自动执行任务，同时回写并关联至 Lagrangian 任务台账（需启用 allow_write）",
			Write:       true,
			InputSchema: objSchema(map[string]any{
				"template_id":    propStr("模板 ID"),
				"inputs":         map[string]any{"type": "object", "description": "模板输入参数键值对对象（批量模式时作为公共共享参数）"},
				"batch_items":    map[string]any{"type": "array", "items": map[string]any{"type": "object"}, "description": "可选：批量拆单明细列表，每项与 inputs 合并后原子校验并各自独立建单"},
				"title_override": propStr("可选：自定义任务标题"),
				"connection_id":  propStr("可选：外部编排连接 ID 或名称（留空默认第一个启用连接）"),
				"workspace":      propStr("可选：目标工作区名称/Slug/ID（留空使用模板或连接默认）"),
				"assignee_agent": propStr("可选：指派的 Agent 名称或 UUID（留空使用模板默认）"),
				"parent_issue":   propStr("可选：父任务编号（如 TASK-123）或 UUID"),
				"project":        propStr("可选：项目名称或 UUID"),
				"priority":       propStr("可选：优先级"),
				"status":         propStr("可选：初始状态"),
				"task_id":        propStr("可选：需自动关联的 Lagrangian 任务 ID"),
			}, []string{"template_id"}),
		},
		{
			Name:        "lagrangian_create_auto_run",
			Description: "基于已核验模板执行强入参校验与标准契约渲染，并在 Lagrangian Autonomous Runner 中入队单条或批量（batch_items）独立自动执行任务（需启用 allow_write）",
			Write:       true,
			InputSchema: objSchema(map[string]any{
				"template_id":    propStr("模板 ID"),
				"inputs":         map[string]any{"type": "object", "description": "模板输入参数键值对对象（批量模式时作为公共共享参数）"},
				"batch_items":    map[string]any{"type": "array", "items": map[string]any{"type": "object"}, "description": "可选：批量拆单明细列表，每项与 inputs 合并后原子校验并拆为独立子任务（支持有工单与无工单混排）"},
				"batch_mode":     propStr("可选：批量模式执行策略：parallel（默认，改码并行+环境锁串行）或 serial（整批串行）"),
				"title_override": propStr("可选：自定义执行目标标题"),
				"task_id":        propStr("可选：关联的 Lagrangian 任务 ID"),
				"runner_id":      propStr("可选：指定执行器 Runner ID"),
				"workstation_id": propStr("可选：指定工作节点 ID"),
				"repo_path":      propStr("可选：本地代码仓库路径"),
				"base_branch":    propStr("可选：基线分支名"),
				"schedule_mode":  propStr("可选：immediate / window / scheduled"),
				"scheduled_at":   propStr("可选：定时启动时间 RFC3339"),
			}, []string{"template_id"}),
		},
	}

	out := make([]ToolSpec, 0, len(all))
	for _, t := range all {
		if t.Write && !allowWrite {
			continue
		}
		out = append(out, t)
	}
	return out
}

// HandleRequest 分发并执行单条 JSON-RPC 2.0 MCP 消息，返回 (响应, 是否需要回包)。
//
// 协议与错误码映射契约：
//   - 通知消息（notifications/* 或无有效 id）静默处理并返回 hasResponse=false；
//   - -32601：未知 JSON-RPC 方法或未注册工具（errUnknownTool）；
//   - -32602：tools/call 或 resources/read 参数结构无效；
//   - -32003：写权限门控拦截（errWriteDenied，覆盖客户端绕过 tools/list 直接调用写工具的场景）；
//   - -32002：resources/read 目标资源不存在或读取失败；
//   - 其余工具执行期的业务/校验错误按 MCP 规范包装为 result.isError=true，便于 LLM 读取错误原因并自纠正。
func (g *Gateway) HandleRequest(ctx context.Context, req JSONRPCRequest) (JSONRPCResponse, bool) {
	isNotification := len(bytes.TrimSpace(req.ID)) == 0 || string(bytes.TrimSpace(req.ID)) == "null"
	if strings.HasPrefix(req.Method, "notifications/") {
		return JSONRPCResponse{}, false
	}

	resp := JSONRPCResponse{
		JSONRPC: "2.0",
		ID:      req.ID,
	}

	cfg := g.svc.Config()
	allowWrite := allowWriteFromContext(ctx, cfg.Components.MCP.AllowWrite)

	switch req.Method {
	case "initialize":
		resp.Result = map[string]any{
			"protocolVersion": ProtocolVersion,
			"capabilities": map[string]any{
				"tools":     map[string]any{"listChanged": false},
				"resources": map[string]any{"subscribe": false, "listChanged": false},
			},
			"serverInfo": map[string]any{
				"name":    ServerName,
				"version": ServerVersion,
			},
			"instructions": "Lagrangian universal engineering workbench MCP gateway.\n" +
				"Workflow 1 (Record task progress & attachments): When the user asks to record task progress, first call lagrangian_list_tasks to identify the matching active task (ask the user if ambiguous), summarize accomplishments, key design/debugging decisions, and next steps from the current session, then call lagrangian_add_progress (use step_key for idempotent updates of the same milestone). When the user wants a design doc, report, log, or screenshot attached to a task or progress entry instead of published to a knowledge base, call lagrangian_upload_task_attachment (pass progress_id from lagrangian_add_progress when binding to a specific progress entry; use content for UTF-8 text/Markdown or content_base64 for binary files).\n" +
				"Workflow 2 (Manage knowledge docs): Before writing to a knowledge base, call lagrangian_list_knowledge_bases and lagrangian_list_knowledge_docs to inspect the target knowledge base's existing directory structure, guidelines/templates, and index/README files; follow that knowledge base's own conventions and update its index or README if applicable. Use lagrangian_delete_knowledge_doc only when explicitly removing a draft or obsolete document (and update any index/README references accordingly).\n" +
				"Workflow 3 (Read & write external Wiki / Confluence): Use lagrangian_wiki_search and lagrangian_wiki_get_page to inspect remote Wiki pages. Before calling lagrangian_wiki_update_page, always fetch the latest page version via lagrangian_wiki_get_page; if has_complex_macros is true, fetch with include_raw_storage=true and edit using content_format='storage' so existing macros/layouts are preserved.",
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{
			"tools": g.ToolCatalog(allowWrite),
		}
	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			resp.Error = &JSONRPCError{Code: -32602, Message: "invalid tools/call params: " + err.Error()}
			break
		}
		result, err := g.callTool(ctx, params.Name, params.Arguments, allowWrite)
		if err != nil {
			if errors.Is(err, errWriteDenied) {
				resp.Error = &JSONRPCError{Code: -32003, Message: err.Error()}
			} else if errors.Is(err, errUnknownTool) {
				resp.Error = &JSONRPCError{Code: -32601, Message: err.Error()}
			} else {
				resp.Result = map[string]any{
					"content": []map[string]any{{"type": "text", "text": err.Error()}},
					"isError": true,
				}
			}
			break
		}
		pretty, _ := json.MarshalIndent(result, "", "  ")
		resp.Result = map[string]any{
			"content": []map[string]any{{"type": "text", "text": string(pretty)}},
			"isError": false,
		}
	case "resources/list":
		resp.Result = map[string]any{
			"resources": []ResourceSpec{
				{
					URI:         "lagrangian://orbit",
					Name:        "Orbit Snapshot",
					Description: "当前 Lagrangian 星轨总览（任务、仓库、工作节点、组件状态）",
					MimeType:    "application/json",
				},
				{
					URI:         "lagrangian://tasks",
					Name:        "Active Tasks",
					Description: "当前未归档任务台账列表",
					MimeType:    "application/json",
				},
				{
					URI:         "lagrangian://workstations",
					Name:        "Connected Workstations",
					Description: "已注册与在线工作节点列表",
					MimeType:    "application/json",
				},
			},
		}
	case "resources/read":
		var params struct {
			URI string `json:"uri"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			resp.Error = &JSONRPCError{Code: -32602, Message: "invalid resources/read params"}
			break
		}
		payload, err := g.readResource(ctx, params.URI)
		if err != nil {
			resp.Error = &JSONRPCError{Code: -32002, Message: err.Error()}
			break
		}
		raw, _ := json.MarshalIndent(payload, "", "  ")
		resp.Result = map[string]any{
			"contents": []map[string]any{
				{
					"uri":      params.URI,
					"mimeType": "application/json",
					"text":     string(raw),
				},
			},
		}
	default:
		resp.Error = &JSONRPCError{Code: -32601, Message: "method not found: " + req.Method}
	}

	if isNotification {
		return JSONRPCResponse{}, false
	}
	return resp, true
}

var (
	errWriteDenied = errors.New("MCP 写入权限未开启（请先在 Lagrangian 设置 -> 通用 MCP 网关中启用 allow_write）")
	errUnknownTool = errors.New("unknown tool")
)

// callTool 执行具体的 MCP 工具逻辑；所有写工具入口均强制复核 allowWrite 门控。
func (g *Gateway) callTool(ctx context.Context, name string, args map[string]any, allowWrite bool) (any, error) {
	if args == nil {
		args = map[string]any{}
	}
	switch name {
	case "lagrangian_orbit_snapshot":
		return g.svc.OrbitSnapshot(ctx)
	case "lagrangian_list_tasks":
		return g.svc.ListTasks(ctx, storage.TaskFilter{
			Status:          argStr(args, "status"),
			Search:          argStr(args, "q"),
			IncludeArchived: argBool(args, "include_archived"),
		})
	case "lagrangian_get_task":
		taskID := argStr(args, "task_id")
		if taskID == "" {
			return nil, errors.New("task_id 不能为空")
		}
		return g.svc.GetTaskDetail(ctx, taskID)
	case "lagrangian_list_knowledge_bases":
		return g.svc.ListKnowledgeBases(ctx)
	case "lagrangian_list_knowledge_docs":
		kbRef := argStr(args, "base_id")
		if kbRef == "" {
			return nil, errors.New("base_id 不能为空")
		}
		baseID, err := g.resolveKnowledgeBaseID(ctx, kbRef)
		if err != nil {
			return nil, err
		}
		docs, err := g.svc.ListKnowledgeDocs(ctx, baseID)
		if err != nil {
			return nil, err
		}
		prefix := strings.TrimPrefix(strings.TrimSpace(argStr(args, "prefix")), "/")
		limit := argInt(args, "limit", 100)
		if limit <= 0 {
			limit = 100
		}
		if limit > 500 {
			limit = 500
		}
		out := make([]any, 0, min(len(docs), limit))
		totalMatched := 0
		for _, d := range docs {
			if prefix != "" && !strings.HasPrefix(strings.ToLower(d.RelPath), strings.ToLower(prefix)) {
				continue
			}
			totalMatched++
			if len(out) < limit {
				out = append(out, map[string]any{
					"path":       d.RelPath,
					"title":      d.Title,
					"size_bytes": d.SizeBytes,
					"updated_at": d.UpdatedAt,
				})
			}
		}
		return map[string]any{
			"base_id":   baseID,
			"total":     totalMatched,
			"truncated": totalMatched > len(out),
			"docs":      out,
		}, nil
	case "lagrangian_sync_knowledge_base":
		kbRef := argStr(args, "base_id")
		if kbRef == "" {
			return nil, errors.New("base_id 不能为空")
		}
		baseID, err := g.resolveKnowledgeBaseID(ctx, kbRef)
		if err != nil {
			return nil, err
		}
		return g.svc.SyncKnowledgeBase(ctx, baseID)
	case "lagrangian_search_knowledge":
		q := argStr(args, "query")
		if q == "" {
			return nil, errors.New("query 不能为空")
		}
		baseID := ""
		if kbRef := argStr(args, "base_id"); kbRef != "" {
			resolved, err := g.resolveKnowledgeBaseID(ctx, kbRef)
			if err != nil {
				return nil, err
			}
			baseID = resolved
		}
		return g.svc.SearchKnowledge(ctx, q, baseID, argInt(args, "limit", 20))
	case "lagrangian_read_knowledge_doc":
		kbRef := argStr(args, "base_id")
		relPath := argStr(args, "path")
		if kbRef == "" || relPath == "" {
			return nil, errors.New("base_id 和 path 不能为空")
		}
		baseID, err := g.resolveKnowledgeBaseID(ctx, kbRef)
		if err != nil {
			return nil, err
		}
		return g.svc.ReadKnowledgeDoc(ctx, baseID, relPath)
	case "lagrangian_list_agent_threads":
		return g.svc.ListAgentThreads(ctx, storage.AgentThreadFilter{
			WorkstationID: argStr(args, "workstation_id"),
			Source:        argStr(args, "source"),
			Search:        argStr(args, "q"),
			Limit:         argInt(args, "limit", 30),
		})
	case "lagrangian_create_task":
		if !allowWrite {
			return nil, errWriteDenied
		}
		return g.svc.CreateTask(ctx, core.CreateTaskInput{
			Title:       argStr(args, "title"),
			Description: argStr(args, "description"),
			Status:      argStr(args, "status"),
			Priority:    argStr(args, "priority"),
			NextAction:  argStr(args, "next_action"),
			Blocker:     argStr(args, "blocker"),
		})
	case "lagrangian_update_task":
		if !allowWrite {
			return nil, errWriteDenied
		}
		taskID := argStr(args, "task_id")
		if taskID == "" {
			return nil, errors.New("task_id 不能为空")
		}
		var in core.UpdateTaskInput
		if v, ok := optStr(args, "title"); ok {
			in.Title = &v
		}
		if v, ok := optStr(args, "status"); ok {
			in.Status = &v
		}
		if v, ok := optStr(args, "priority"); ok {
			in.Priority = &v
		}
		if v, ok := optStr(args, "next_action"); ok {
			in.NextAction = &v
		}
		if v, ok := optStr(args, "blocker"); ok {
			in.Blocker = &v
		}
		if v, ok := optStr(args, "resume_condition"); ok {
			in.ResumeCondition = &v
		}
		return g.svc.UpdateTask(ctx, taskID, in)
	case "lagrangian_add_progress":
		if !allowWrite {
			return nil, errWriteDenied
		}
		taskID := argStr(args, "task_id")
		if taskID == "" {
			return nil, errors.New("task_id 不能为空")
		}
		var bodyParts []string
		if b := strings.TrimSpace(argStr(args, "body")); b != "" {
			bodyParts = append(bodyParts, b)
		}
		if d := strings.TrimSpace(argStr(args, "decision")); d != "" {
			bodyParts = append(bodyParts, "**关键决策 / 结论**："+d)
		}
		if n := strings.TrimSpace(argStr(args, "next_step")); n != "" {
			bodyParts = append(bodyParts, "**下一步**："+n)
		}
		dedupKey := ""
		if sk := strings.TrimSpace(argStr(args, "step_key")); sk != "" {
			dedupKey = "mcp:" + sk
		}
		return g.svc.AddProgress(ctx, taskID, core.AddProgressInput{
			Title:      argStr(args, "title"),
			Body:       strings.Join(bodyParts, "\n\n"),
			OccurredOn: argStr(args, "occurred_on"),
			Source:     "mcp",
			DedupKey:   dedupKey,
		})
	case "lagrangian_upload_task_attachment":
		if !allowWrite {
			return nil, errWriteDenied
		}
		taskID := argStr(args, "task_id")
		filename := filepath.Base(argStr(args, "filename"))
		if taskID == "" || filename == "" || filename == "." || filename == "/" {
			return nil, errors.New("task_id 和 filename 不能为空")
		}
		rawText, hasText := args["content"].(string)
		rawB64, hasB64 := args["content_base64"].(string)
		hasText = hasText && rawText != ""
		hasB64 = hasB64 && strings.TrimSpace(rawB64) != ""
		if hasText && hasB64 {
			return nil, errors.New("content 与 content_base64 不能同时传入，请二选一")
		}
		var payload []byte
		if hasB64 {
			decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(rawB64))
			if err != nil {
				return nil, fmt.Errorf("content_base64 解码失败: %w", err)
			}
			payload = decoded
		} else if _, ok := args["content"].(string); ok {
			payload = []byte(rawText)
		} else {
			return nil, errors.New("必须提供 content 或 content_base64")
		}
		const maxAttachmentBytes = 16 << 20
		if len(payload) > maxAttachmentBytes {
			return nil, fmt.Errorf("附件体积超过限制（最大 %d MB）", maxAttachmentBytes>>20)
		}
		mimeType := argStr(args, "mime_type")
		if mimeType == "" {
			mimeType = inferAttachmentMime(filename)
		}
		return g.svc.UploadAttachment(ctx, taskID, argStr(args, "progress_id"), filename, mimeType, bytes.NewReader(payload))
	case "lagrangian_delete_task_attachment":
		if !allowWrite {
			return nil, errWriteDenied
		}
		taskID := argStr(args, "task_id")
		attachmentID := argStr(args, "attachment_id")
		if taskID == "" || attachmentID == "" {
			return nil, errors.New("task_id 和 attachment_id 不能为空")
		}
		if err := g.svc.DeleteAttachment(ctx, taskID, attachmentID); err != nil {
			return nil, err
		}
		return map[string]any{"deleted": true, "task_id": taskID, "attachment_id": attachmentID}, nil
	case "lagrangian_digest_task_progress":
		if !allowWrite {
			return nil, errWriteDenied
		}
		taskID := argStr(args, "task_id")
		if taskID == "" {
			return nil, errors.New("task_id 不能为空")
		}
		force := true
		if _, exists := args["force"]; exists {
			force = argBool(args, "force")
		}
		return g.svc.DigestTaskProgress(ctx, taskID, core.DigestTaskProgressInput{
			Date:   argStr(args, "date"),
			Force:  force,
			Reason: "manual",
		})
	case "lagrangian_list_subtasks":
		taskID := argStr(args, "task_id")
		if taskID == "" {
			return nil, errors.New("task_id 不能为空")
		}
		items, err := g.svc.ListTaskSubtasks(ctx, taskID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"task_id": taskID, "subtasks": items}, nil
	case "lagrangian_upsert_subtask":
		if !allowWrite {
			return nil, errWriteDenied
		}
		taskID := argStr(args, "task_id")
		if taskID == "" {
			return nil, errors.New("task_id 不能为空")
		}
		subID := argStr(args, "subtask_id")
		if subID != "" {
			in := core.UpdateSubtaskInput{}
			if v := argStr(args, "title"); v != "" {
				in.Title = &v
			}
			if v := argStr(args, "category"); v != "" {
				in.Category = &v
			}
			if v := argStr(args, "status"); v != "" {
				in.Status = &v
			}
			if _, ok := args["detail"]; ok {
				v := argStr(args, "detail")
				in.Detail = &v
			}
			return g.svc.UpdateTaskSubtask(ctx, taskID, subID, in)
		}
		return g.svc.CreateTaskSubtask(ctx, taskID, core.CreateSubtaskInput{
			Title:    argStr(args, "title"),
			Category: argStr(args, "category"),
			Status:   argStr(args, "status"),
			Detail:   argStr(args, "detail"),
		})
	case "lagrangian_refresh_task_live_state":
		if !allowWrite {
			return nil, errWriteDenied
		}
		taskID := argStr(args, "task_id")
		if taskID == "" {
			return nil, errors.New("task_id 不能为空")
		}
		return g.svc.RefreshTaskLiveState(ctx, taskID, core.RefreshLiveStateOptions{
			Force:  true,
			Reason: "mcp",
		})
	case "lagrangian_list_workflow_templates":
		items, err := g.svc.ListWorkflowTemplatesWithOptions(ctx, core.WorkflowTemplateListOptions{
			IncludeUnverified: argBool(args, "include_unverified"),
			IncludeHidden:     false,
			Target:            argStr(args, "target"),
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"templates": items, "count": len(items)}, nil
	case "lagrangian_render_workflow_template":
		rawInputs, _ := args["inputs"].(map[string]any)
		rendered, issues, err := g.svc.ValidateAndRenderWorkflowTemplate(ctx, core.RenderWorkflowTemplateRequest{
			TemplateID:    argStr(args, "template_id"),
			Target:        argStr(args, "target"),
			Inputs:        rawInputs,
			TitleOverride: argStr(args, "title_override"),
		})
		if err != nil {
			if len(issues) > 0 {
				return map[string]any{
					"valid":  false,
					"error":  err.Error(),
					"issues": issues,
				}, nil
			}
			return nil, err
		}
		return map[string]any{
			"valid":    true,
			"rendered": rendered,
		}, nil
	case "lagrangian_dispatch_orchestrator_task":
		if !allowWrite {
			return nil, errWriteDenied
		}
		rawInputs, _ := args["inputs"].(map[string]any)
		batchItems := argObjectSlice(args, "batch_items")
		res, issues, err := g.svc.DispatchWorkflowToOrchestrator(ctx, core.DispatchOrchestratorTaskRequest{
			TemplateID:    argStr(args, "template_id"),
			Inputs:        rawInputs,
			BatchItems:    batchItems,
			TitleOverride: argStr(args, "title_override"),
			ConnectionID:  argStr(args, "connection_id"),
			Workspace:     argStr(args, "workspace"),
			AssigneeAgent: argStr(args, "assignee_agent"),
			ParentIssue:   argStr(args, "parent_issue"),
			Project:       argStr(args, "project"),
			Priority:      argStr(args, "priority"),
			Status:        argStr(args, "status"),
			TaskID:        argStr(args, "task_id"),
		})
		if err != nil {
			if len(issues) > 0 {
				return map[string]any{
					"valid":  false,
					"error":  err.Error(),
					"issues": issues,
				}, nil
			}
			return nil, err
		}
		return res, nil
	case "lagrangian_create_auto_run":
		if !allowWrite {
			return nil, errWriteDenied
		}
		rawInputs, _ := args["inputs"].(map[string]any)
		batchItems := argObjectSlice(args, "batch_items")
		res, issues, err := g.svc.CreateAutoRunFromTemplate(ctx, core.CreateAutoRunFromTemplateRequest{
			TemplateID:    argStr(args, "template_id"),
			Inputs:        rawInputs,
			BatchItems:    batchItems,
			BatchMode:     argStr(args, "batch_mode"),
			TitleOverride: argStr(args, "title_override"),
			TaskID:        argStr(args, "task_id"),
			RunnerID:      argStr(args, "runner_id"),
			WorkstationID: argStr(args, "workstation_id"),
			RepoPath:      argStr(args, "repo_path"),
			BaseBranch:    argStr(args, "base_branch"),
			ScheduleMode:  argStr(args, "schedule_mode"),
			ScheduledAt:   argStr(args, "scheduled_at"),
		})
		if err != nil {
			if len(issues) > 0 {
				return map[string]any{
					"valid":  false,
					"error":  err.Error(),
					"issues": issues,
				}, nil
			}
			return nil, err
		}
		return res, nil
	case "lagrangian_save_knowledge_doc":
		if !allowWrite {
			return nil, errWriteDenied
		}
		kbRef := argStr(args, "base_id")
		relPath := argStr(args, "path")
		content, _ := args["content"].(string)
		if kbRef == "" || relPath == "" {
			return nil, errors.New("base_id 和 path 不能为空")
		}
		baseID, err := g.resolveKnowledgeBaseID(ctx, kbRef)
		if err != nil {
			return nil, err
		}
		return g.svc.SaveKnowledgeDoc(ctx, baseID, relPath, content)
	case "lagrangian_delete_knowledge_doc":
		if !allowWrite {
			return nil, errWriteDenied
		}
		kbRef := argStr(args, "base_id")
		relPath := argStr(args, "path")
		if kbRef == "" || relPath == "" {
			return nil, errors.New("base_id 和 path 不能为空")
		}
		baseID, err := g.resolveKnowledgeBaseID(ctx, kbRef)
		if err != nil {
			return nil, err
		}
		if err := g.svc.DeleteKnowledgeDoc(ctx, baseID, relPath); err != nil {
			return nil, err
		}
		return map[string]any{"deleted": true, "base_id": baseID, "path": relPath}, nil
	case "lagrangian_link_agent_thread":
		if !allowWrite {
			return nil, errWriteDenied
		}
		taskID := argStr(args, "task_id")
		threadID := argStr(args, "thread_id")
		if taskID == "" || threadID == "" {
			return nil, errors.New("task_id 和 thread_id 不能为空")
		}
		if err := g.svc.LinkTaskAgentThread(ctx, taskID, threadID); err != nil {
			return nil, err
		}
		return map[string]any{"linked": true, "task_id": taskID, "thread_id": threadID}, nil
	case "lagrangian_wiki_search":
		q := argStr(args, "query")
		if q == "" {
			return nil, errors.New("query 不能为空")
		}
		pages, err := g.svc.SearchWikiPages(ctx, argStr(args, "connection_id"), q, argStr(args, "space_key"), argInt(args, "limit", 20))
		if err != nil {
			return nil, err
		}
		return map[string]any{"pages": pages, "count": len(pages)}, nil
	case "lagrangian_wiki_get_page":
		ref := argStr(args, "page_id_or_url")
		if ref == "" {
			return nil, errors.New("page_id_or_url 不能为空")
		}
		page, err := g.svc.GetWikiPage(ctx, argStr(args, "connection_id"), ref)
		if err != nil {
			return nil, err
		}
		if !argBool(args, "include_raw_storage") {
			page.RawStorage = ""
		}
		return page, nil
	case "lagrangian_wiki_create_page":
		if !allowWrite {
			return nil, errWriteDenied
		}
		content, _ := args["content"].(string)
		page, err := g.svc.CreateWikiPage(ctx, argStr(args, "connection_id"), components.WikiCreatePageInput{
			SpaceKey:      argStr(args, "space_key"),
			ParentPageID:  argStr(args, "parent_page_id"),
			Title:         argStr(args, "title"),
			Content:       content,
			ContentFormat: argStr(args, "content_format"),
		})
		if err != nil {
			return nil, err
		}
		page.RawStorage = ""
		return page, nil
	case "lagrangian_wiki_update_page":
		if !allowWrite {
			return nil, errWriteDenied
		}
		content, _ := args["content"].(string)
		page, err := g.svc.UpdateWikiPage(ctx, argStr(args, "connection_id"), components.WikiUpdatePageInput{
			PageID:               argStr(args, "page_id"),
			Title:                argStr(args, "title"),
			Content:              content,
			ContentFormat:        argStr(args, "content_format"),
			ExpectedVersion:      argInt(args, "expected_version", 0),
			VersionMessage:       argStr(args, "version_message"),
			ForceOverwriteMacros: argBool(args, "force_overwrite_macros"),
		})
		if err != nil {
			return nil, err
		}
		page.RawStorage = ""
		return page, nil
	case "lagrangian_link_task_wiki":
		if !allowWrite {
			return nil, errWriteDenied
		}
		taskID := argStr(args, "task_id")
		pageRef := argStr(args, "page_id_or_url")
		if taskID == "" || pageRef == "" {
			return nil, errors.New("task_id 和 page_id_or_url 不能为空")
		}
		return g.svc.LinkRemote(ctx, taskID, core.CreateRemoteLinkInput{
			ConnectionID: argStr(args, "connection_id"),
			RemoteKind:   "wiki_page",
			RemoteKey:    pageRef,
		})
	default:
		return nil, fmt.Errorf("%w: %s", errUnknownTool, name)
	}
}

// resolveKnowledgeBaseID 将调用方传入的知识库 ID、名称或仓库尾段解析为唯一知识库 ID；命中多个候选时返回明确消歧提示。
func (g *Gateway) resolveKnowledgeBaseID(ctx context.Context, ref string) (string, error) {
	needle := strings.TrimSpace(ref)
	if needle == "" {
		return "", errors.New("base_id 不能为空")
	}
	bases, err := g.svc.ListKnowledgeBases(ctx)
	if err != nil {
		return "", err
	}
	if len(bases) == 0 {
		return "", errors.New("当前尚未挂载任何知识库")
	}
	lower := strings.ToLower(needle)
	// 1. Exact ID or exact case-insensitive name match
	for _, kb := range bases {
		if kb.ID == needle || strings.EqualFold(strings.TrimSpace(kb.Name), needle) {
			return kb.ID, nil
		}
	}
	// 2. Match repo basename in location (e.g. "DevKnowledge" -> ".../DevKnowledge.git")
	var matches []string
	var matchedNames []string
	for _, kb := range bases {
		loc := strings.ToLower(strings.TrimSuffix(strings.TrimRight(kb.Location, "/"), ".git"))
		nameL := strings.ToLower(kb.Name)
		if strings.HasSuffix(loc, "/"+lower) || strings.HasSuffix(loc, ":"+lower) || strings.Contains(nameL, lower) {
			matches = append(matches, kb.ID)
			matchedNames = append(matchedNames, fmt.Sprintf("%s (%s)", kb.Name, kb.ID))
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("知识库标识 %q 命中多个候选，请改用精确 ID：%s", needle, strings.Join(matchedNames, "、"))
	}
	avail := make([]string, 0, len(bases))
	for _, kb := range bases {
		avail = append(avail, fmt.Sprintf("%s (%s)", kb.Name, kb.ID))
	}
	return "", fmt.Errorf("未找到匹配 %q 的知识库；可用知识库：%s", needle, strings.Join(avail, "、"))
}

func (g *Gateway) readResource(ctx context.Context, uri string) (any, error) {
	switch uri {
	case "lagrangian://orbit":
		return g.svc.OrbitSnapshot(ctx)
	case "lagrangian://tasks":
		return g.svc.ListTasks(ctx, storage.TaskFilter{IncludeArchived: false})
	case "lagrangian://workstations":
		return g.svc.ListWorkstationSummaries(ctx)
	default:
		return nil, fmt.Errorf("unknown resource uri: %s", uri)
	}
}

// ServeHTTP 处理挂载于 /mcp 与 /api/v1/mcp 的 Streamable HTTP 及 SSE 协议请求。
//
// 传输与门控契约：
//   - 全局开关 components.mcp.enabled 关闭时直接拒绝并返回 403 (mcp_disabled)；
//   - GET 请求：Accept 包含 text/event-stream 时建立 SSE 长连接并每 15 秒发送保活注释帧；否则返回服务端能力自省 JSON；
//   - POST 请求：限制请求体 20 MiB，兼容单条与数组批量 JSON-RPC 2.0 请求；纯通知回 202 Accepted；
//     支持按客户端 Accept 头选择 text/event-stream 或 application/json 响应编码。
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cfg := g.svc.Config()
	if !cfg.Components.MCP.Enabled {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]string{
				"code":    "mcp_disabled",
				"message": "MCP 网关未启用，请先在配置中开启 components.mcp.enabled",
			},
		})
		return
	}

	if r.Method == http.MethodGet {
		accept := strings.ToLower(r.Header.Get("Accept"))
		if strings.Contains(accept, "text/event-stream") {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Connection", "keep-alive")
			flusher, ok := w.(http.Flusher)
			_, _ = fmt.Fprintf(w, "event: endpoint\ndata: %s\n\n", r.URL.Path)
			if ok {
				flusher.Flush()
			}
			// Keep stream open until client disconnects or 30s heartbeat
			ticker := time.NewTicker(15 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-r.Context().Done():
					return
				case <-ticker.C:
					_, _ = fmt.Fprint(w, ": ping\n\n")
					if ok {
						flusher.Flush()
					}
				}
			}
		}
		effectiveAllowWrite := allowWriteFromContext(r.Context(), cfg.Components.MCP.AllowWrite)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"server":           ServerName,
			"version":          ServerVersion,
			"protocol_version": ProtocolVersion,
			"transport":        cfg.Components.MCP.Transport,
			"allow_write":      effectiveAllowWrite,
			"tools_count":      len(g.ToolCatalog(effectiveAllowWrite)),
		})
		return
	}

	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 20<<20))
	if err != nil {
		writeRPCError(w, http.StatusBadRequest, -32700, "read body failed")
		return
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		writeRPCError(w, http.StatusBadRequest, -32700, "empty json-rpc body")
		return
	}

	var respPayload any
	hasResp := false
	if trimmed[0] == '[' {
		var batch []JSONRPCRequest
		if err := json.Unmarshal(trimmed, &batch); err != nil {
			writeRPCError(w, http.StatusBadRequest, -32700, "invalid json-rpc batch: "+err.Error())
			return
		}
		out := make([]JSONRPCResponse, 0, len(batch))
		for _, item := range batch {
			if res, ok := g.HandleRequest(r.Context(), item); ok {
				out = append(out, res)
			}
		}
		if len(out) > 0 {
			respPayload = out
			hasResp = true
		}
	} else {
		var req JSONRPCRequest
		if err := json.Unmarshal(trimmed, &req); err != nil {
			writeRPCError(w, http.StatusBadRequest, -32700, "invalid json-rpc request: "+err.Error())
			return
		}
		if res, ok := g.HandleRequest(r.Context(), req); ok {
			respPayload = res
			hasResp = true
		}
	}

	if !hasResp {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	accept := strings.ToLower(r.Header.Get("Accept"))
	if strings.Contains(accept, "text/event-stream") && !strings.Contains(accept, "application/json") {
		raw, _ := json.Marshal(respPayload)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", raw)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(respPayload)
}

// ServeStdio 在本地标准输入/输出上运行按行分隔的 JSON-RPC 2.0 MCP 事件循环（单行缓冲上限 20 MiB），
// 直接调用同进程内嵌的 core.Service。
func (g *Gateway) ServeStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), 20*1024*1024)
	enc := json.NewEncoder(out)

	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var req JSONRPCRequest
		if err := json.Unmarshal(line, &req); err != nil {
			_ = enc.Encode(JSONRPCResponse{
				JSONRPC: "2.0",
				Error:   &JSONRPCError{Code: -32700, Message: "parse error: " + err.Error()},
			})
			continue
		}
		if resp, ok := g.HandleRequest(ctx, req); ok {
			if err := enc.Encode(resp); err != nil {
				return err
			}
		}
	}
	return scanner.Err()
}

// ServeStdioProxy 将本地 stdin/stdout JSON-RPC 2.0 消息通过 Bearer Token 透传至远端 Lagrangian /mcp 端点。
// 远端网络故障映射为 JSON-RPC 错误码 -32000，HTTP >= 400 响应映射为 -32001，单次响应读取上限 8 MiB。
func ServeStdioProxy(ctx context.Context, serverURL, token string, in io.Reader, out io.Writer) error {
	endpoint := strings.TrimRight(strings.TrimSpace(serverURL), "/")
	if !strings.HasSuffix(endpoint, "/mcp") {
		endpoint += "/mcp"
	}
	client := &http.Client{Timeout: 45 * time.Second}
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), 20*1024*1024)

	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var reqMeta JSONRPCRequest
		_ = json.Unmarshal(line, &reqMeta)

		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(line))
		if err != nil {
			return err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Accept", "application/json")
		if strings.TrimSpace(token) != "" {
			httpReq.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
		}
		httpResp, err := client.Do(httpReq)
		if err != nil {
			if len(bytes.TrimSpace(reqMeta.ID)) > 0 {
				_ = json.NewEncoder(out).Encode(JSONRPCResponse{
					JSONRPC: "2.0",
					ID:      reqMeta.ID,
					Error:   &JSONRPCError{Code: -32000, Message: "remote mcp error: " + err.Error()},
				})
			}
			continue
		}
		respBody, _ := io.ReadAll(io.LimitReader(httpResp.Body, 8<<20))
		_ = httpResp.Body.Close()

		if httpResp.StatusCode == http.StatusAccepted || len(bytes.TrimSpace(respBody)) == 0 {
			continue
		}
		if httpResp.StatusCode >= 400 {
			if len(bytes.TrimSpace(reqMeta.ID)) > 0 {
				_ = json.NewEncoder(out).Encode(JSONRPCResponse{
					JSONRPC: "2.0",
					ID:      reqMeta.ID,
					Error:   &JSONRPCError{Code: -32001, Message: fmt.Sprintf("HTTP %d: %s", httpResp.StatusCode, strings.TrimSpace(string(respBody)))},
				})
			}
			continue
		}
		trimmed := bytes.TrimSpace(respBody)
		if _, err := out.Write(append(trimmed, '\n')); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func writeRPCError(w http.ResponseWriter, status, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(JSONRPCResponse{
		JSONRPC: "2.0",
		Error:   &JSONRPCError{Code: code, Message: msg},
	})
}

func objSchema(props map[string]any, required []string) map[string]any {
	if props == nil {
		props = map[string]any{}
	}
	schema := map[string]any{
		"type":       "object",
		"properties": props,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func propStr(desc string) map[string]any  { return map[string]any{"type": "string", "description": desc} }
func propBool(desc string) map[string]any { return map[string]any{"type": "boolean", "description": desc} }
func propInt(desc string) map[string]any  { return map[string]any{"type": "integer", "description": desc} }

func argStr(args map[string]any, key string) string {
	if v, ok := args[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func optStr(args map[string]any, key string) (string, bool) {
	raw, exists := args[key]
	if !exists || raw == nil {
		return "", false
	}
	if s, ok := raw.(string); ok {
		return strings.TrimSpace(s), true
	}
	return "", false
}

func argBool(args map[string]any, key string) bool {
	if v, ok := args[key].(bool); ok {
		return v
	}
	return false
}

func argInt(args map[string]any, key string, fallback int) int {
	if v, ok := args[key].(float64); ok && int(v) > 0 {
		return int(v)
	}
	return fallback
}

func argObjectSlice(args map[string]any, key string) []map[string]any {
	raw, ok := args[key].([]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func inferAttachmentMime(filename string) string {
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(filename)))
	switch ext {
	case ".md", ".markdown":
		return "text/markdown; charset=utf-8"
	case ".txt", ".log":
		return "text/plain; charset=utf-8"
	case ".yaml", ".yml":
		return "application/yaml"
	case ".json":
		return "application/json"
	}
	if ext != "" {
		if m := mime.TypeByExtension(ext); m != "" {
			return m
		}
	}
	return "application/octet-stream"
}
