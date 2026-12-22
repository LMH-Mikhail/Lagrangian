// agents_mcp.go 注册工作站节点、Agent 会话采集源、AI 会话索引与任务关联，
// 以及通用 MCP 网关（含独立客户端 Token 鉴权中间件）相关的 HTTP 路由与处理器。
package httpapi

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/lagrangian-dev/lagrangian/internal/core"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
	"github.com/lagrangian-dev/lagrangian/internal/transport/mcp"
)

// registerAgentMCPRoutes 按权限边界分组注册工作站/Agent 管理接口与 MCP 网关端点：
//   - 管理面（/api/v1/workstations/*、/api/v1/agents/*、/api/v1/mcp/tools|clients）：走主令牌 s.auth；
//   - 协议面（/mcp、/api/v1/mcp 的 GET/POST）：走独立客户端令牌中间件 s.mcpAuth，实现主 Token 与 MCP 外部调用凭据隔离。
func (s *Server) registerAgentMCPRoutes() {
	// Workstations management, per-node sources & sync
	s.mux.HandleFunc("POST /api/v1/workstations", s.auth(s.handleCreateWorkstation))
	s.mux.HandleFunc("POST /api/v1/workstations/sync", s.auth(s.handleWorkstationSync))
	s.mux.HandleFunc("DELETE /api/v1/workstations/{id}", s.auth(s.handleDeleteWorkstation))
	s.mux.HandleFunc("POST /api/v1/workstations/{id}/sync", s.auth(s.handleSyncLocalWorkstation))

	s.mux.HandleFunc("GET /api/v1/workstations/{id}/sources", s.auth(s.handleListWorkstationSources))
	s.mux.HandleFunc("POST /api/v1/workstations/{id}/sources", s.auth(s.handleCreateWorkstationSource))
	s.mux.HandleFunc("PATCH /api/v1/workstations/{id}/sources/{sid}", s.auth(s.handleUpdateWorkstationSource))
	s.mux.HandleFunc("DELETE /api/v1/workstations/{id}/sources/{sid}", s.auth(s.handleDeleteWorkstationSource))

	// Agent conversation threads & local direct scan
	s.mux.HandleFunc("GET /api/v1/agents/threads", s.auth(s.handleListAgentThreads))
	s.mux.HandleFunc("POST /api/v1/agents/threads/batch", s.auth(s.handleBatchAgentThreadAction))
	s.mux.HandleFunc("GET /api/v1/agents/threads/{id}", s.auth(s.handleGetAgentThread))
	s.mux.HandleFunc("POST /api/v1/agents/threads/{id}/ignore", s.auth(s.handleIgnoreAgentThread))
	s.mux.HandleFunc("POST /api/v1/agents/threads/{id}/restore", s.auth(s.handleRestoreAgentThread))
	s.mux.HandleFunc("POST /api/v1/agents/sync/local", s.auth(s.handleSyncLocalAgents))

	// Task <-> Agent thread binding
	s.mux.HandleFunc("POST /api/v1/tasks/{id}/agent-threads", s.auth(s.handleLinkTaskAgentThread))
	s.mux.HandleFunc("DELETE /api/v1/tasks/{id}/agent-threads/{tid}", s.auth(s.handleUnlinkTaskAgentThread))

	// Universal MCP Gateway (Streamable HTTP + SSE), tool metadata & per-client tokens
	s.mux.HandleFunc("GET /api/v1/mcp/tools", s.auth(s.handleListMCPTools))
	s.mux.HandleFunc("GET /api/v1/mcp/clients", s.auth(s.handleListMCPClients))
	s.mux.HandleFunc("POST /api/v1/mcp/clients", s.auth(s.handleCreateMCPClient))
	s.mux.HandleFunc("PATCH /api/v1/mcp/clients/{id}", s.auth(s.handleUpdateMCPClient))
	s.mux.HandleFunc("POST /api/v1/mcp/clients/{id}/rotate", s.auth(s.handleRotateMCPClient))
	s.mux.HandleFunc("DELETE /api/v1/mcp/clients/{id}", s.auth(s.handleDeleteMCPClient))
	s.mux.HandleFunc("POST /mcp", s.mcpAuth(s.mcpGateway.ServeHTTP))
	s.mux.HandleFunc("GET /mcp", s.mcpAuth(s.mcpGateway.ServeHTTP))
	s.mux.HandleFunc("POST /api/v1/mcp", s.mcpAuth(s.mcpGateway.ServeHTTP))
	s.mux.HandleFunc("GET /api/v1/mcp", s.mcpAuth(s.mcpGateway.ServeHTTP))
}

// mcpAuth 是 MCP 网关专用鉴权中间件，将外部 AI 客户端凭据与平台主 Bearer Token 隔离：
//   - 调用 AuthenticateMCPToken 校验独立 MCP 客户端 Token（禁用或未知令牌直接返回 401）；
//   - 将该客户端经与全局开关取交集后的最终写权限（AllowWrite）写入 ctx，交由 mcp.Gateway 执行工具级写门控。
func (s *Server) mcpAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.svc.IsInitialized() {
			writeError(w, http.StatusPreconditionRequired, "setup_required", "请先完成首次初始化配置")
			return
		}
		authRes, ok := s.svc.AuthenticateMCPToken(r.Context(), extractBearer(r))
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "无效或已停用的 MCP 访问令牌")
			return
		}
		ctx := mcp.WithAllowWrite(r.Context(), authRes.AllowWrite)
		next(w, r.WithContext(ctx))
	}
}

func (s *Server) handleCreateWorkstation(w http.ResponseWriter, r *http.Request) {
	var in core.CreateWorkstationInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	ws, err := s.svc.CreateWorkstation(r.Context(), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, ws)
}

// handleWorkstationSync 接收远端工作站代理上报的批量会话与仓库快照；单次载荷上限放宽至 32 MiB。
func (s *Server) handleWorkstationSync(w http.ResponseWriter, r *http.Request) {
	var payload domain.WorkstationSyncPayload
	if err := decodeJSONLimit(r, &payload, 32<<20); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	res, err := s.svc.IngestWorkstationSync(r.Context(), payload)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDeleteWorkstation(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.svc.DeleteWorkstation(r.Context(), id); err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleSyncLocalWorkstation(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Sources []string `json:"sources"`
	}
	if r.Body != nil {
		_ = decodeJSON(r, &body)
	}
	res, err := s.svc.SyncLocalWorkstation(r.Context(), r.PathValue("id"), body.Sources...)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListWorkstationSources(w http.ResponseWriter, r *http.Request) {
	sources, err := s.svc.ListWorkstationSources(r.Context(), r.PathValue("id"))
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sources": sources})
}

func (s *Server) handleCreateWorkstationSource(w http.ResponseWriter, r *http.Request) {
	var in core.WorkstationSourceInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	src, err := s.svc.CreateWorkstationSource(r.Context(), r.PathValue("id"), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, src)
}

func (s *Server) handleUpdateWorkstationSource(w http.ResponseWriter, r *http.Request) {
	var in core.WorkstationSourceInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	src, err := s.svc.UpdateWorkstationSource(r.Context(), r.PathValue("id"), r.PathValue("sid"), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, src)
}

func (s *Server) handleDeleteWorkstationSource(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.DeleteWorkstationSource(r.Context(), r.PathValue("id"), r.PathValue("sid")); err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleListAgentThreads(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	unlinkedOnly := strings.TrimSpace(r.URL.Query().Get("unlinked_only"))
	items, err := s.svc.ListAgentThreads(r.Context(), storage.AgentThreadFilter{
		WorkstationID: r.URL.Query().Get("workstation_id"),
		Source:        r.URL.Query().Get("source"),
		Search:        r.URL.Query().Get("q"),
		Ignored:       r.URL.Query().Get("ignored"),
		UnlinkedOnly:  unlinkedOnly == "1" || strings.EqualFold(unlinkedOnly, "true"),
		Limit:         limit,
	})
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleBatchAgentThreadAction(w http.ResponseWriter, r *http.Request) {
	var in core.BatchAgentThreadActionInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	res, err := s.svc.BatchAgentThreadAction(r.Context(), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetAgentThread(w http.ResponseWriter, r *http.Request) {
	detail, err := s.svc.GetAgentThreadDetail(r.Context(), r.PathValue("id"))
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) handleIgnoreAgentThread(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.IgnoreAgentThread(r.Context(), r.PathValue("id")); err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ignored": true})
}

func (s *Server) handleRestoreAgentThread(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.RestoreAgentThread(r.Context(), r.PathValue("id")); err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"restored": true})
}

func (s *Server) handleSyncLocalAgents(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SlotID string `json:"slot_id"`
	}
	if r.Body != nil {
		_ = decodeJSON(r, &body)
	}
	res, err := s.svc.SyncLocalAgents(r.Context(), body.SlotID)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleLinkTaskAgentThread(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ThreadID string `json:"thread_id"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if strings.TrimSpace(body.ThreadID) == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "thread_id 不能为空")
		return
	}
	taskID := r.PathValue("id")
	if err := s.svc.LinkTaskAgentThread(r.Context(), taskID, body.ThreadID); err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"linked":    true,
		"task_id":   taskID,
		"thread_id": body.ThreadID,
	})
}

func (s *Server) handleUnlinkTaskAgentThread(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.UnlinkTaskAgentThread(r.Context(), r.PathValue("id"), r.PathValue("tid")); err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleListMCPTools(w http.ResponseWriter, _ *http.Request) {
	cfg := s.svc.Config().Components.MCP
	tools := s.mcpGateway.ToolCatalog(cfg.AllowWrite)
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":     cfg.Enabled,
		"transport":   cfg.Transport,
		"allow_write": cfg.AllowWrite,
		"endpoint":    "/mcp",
		"tools":       tools,
	})
}

func (s *Server) handleListMCPClients(w http.ResponseWriter, r *http.Request) {
	items, err := s.svc.ListMCPClients(r.Context())
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"clients": items})
}

func (s *Server) handleCreateMCPClient(w http.ResponseWriter, r *http.Request) {
	var in core.MCPClientInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	created, err := s.svc.CreateMCPClient(r.Context(), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handleUpdateMCPClient(w http.ResponseWriter, r *http.Request) {
	var in core.MCPClientInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	updated, err := s.svc.UpdateMCPClient(r.Context(), r.PathValue("id"), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleRotateMCPClient(w http.ResponseWriter, r *http.Request) {
	rotated, err := s.svc.RotateMCPClientToken(r.Context(), r.PathValue("id"))
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rotated)
}

func (s *Server) handleDeleteMCPClient(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.DeleteMCPClient(r.Context(), r.PathValue("id")); err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}
