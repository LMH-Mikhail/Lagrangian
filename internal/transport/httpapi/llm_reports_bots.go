// llm_reports_bots.go 注册多模型 LLM 路由、工作报告模板/异步生成作业/历史快照，
// 以及多通道机器人实例、主动推送路由与 Outbox 投递队列管理的 HTTP 路由与处理器。
package httpapi

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/lagrangian-dev/lagrangian/internal/core"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

// registerLLMReportBotRoutes 分组注册三大子域接口（统一受主令牌 s.auth 保护）：
//   - /api/v1/llm/*：模型配置、连通性测试与场景主备路由；
//   - /api/v1/reports/*：工作报告模板、同步/异步生成作业及快照审阅分发；
//   - /api/v1/bots/*：机器人实例、入站消息测试、主动推送路由及 Outbox 队列运维。
func (s *Server) registerLLMReportBotRoutes() {
	// Unified Multi-LLM Router
	s.mux.HandleFunc("GET /api/v1/llm/profiles", s.auth(s.handleListLLMProfiles))
	s.mux.HandleFunc("POST /api/v1/llm/profiles", s.auth(s.handleCreateLLMProfile))
	s.mux.HandleFunc("PATCH /api/v1/llm/profiles/{id}", s.auth(s.handleUpdateLLMProfile))
	s.mux.HandleFunc("DELETE /api/v1/llm/profiles/{id}", s.auth(s.handleDeleteLLMProfile))
	s.mux.HandleFunc("POST /api/v1/llm/profiles/{id}/test", s.auth(s.handleTestLLMProfile))
	s.mux.HandleFunc("GET /api/v1/llm/routes", s.auth(s.handleListLLMRoutes))
	s.mux.HandleFunc("PUT /api/v1/llm/routes", s.auth(s.handleUpdateLLMRoutes))

	// Configurable Report Engine
	s.mux.HandleFunc("GET /api/v1/reports/configs", s.auth(s.handleListReportConfigs))
	s.mux.HandleFunc("POST /api/v1/reports/configs", s.auth(s.handleCreateReportConfig))
	s.mux.HandleFunc("PATCH /api/v1/reports/configs/{id}", s.auth(s.handleUpdateReportConfig))
	s.mux.HandleFunc("DELETE /api/v1/reports/configs/{id}", s.auth(s.handleDeleteReportConfig))
	s.mux.HandleFunc("POST /api/v1/reports/generate", s.auth(s.handleGenerateReport))
	s.mux.HandleFunc("POST /api/v1/reports/jobs", s.auth(s.handleStartReportJob))
	s.mux.HandleFunc("GET /api/v1/reports/jobs", s.auth(s.handleListReportJobs))
	s.mux.HandleFunc("GET /api/v1/reports/jobs/{id}", s.auth(s.handleGetReportJob))
	s.mux.HandleFunc("POST /api/v1/reports/jobs/{id}/cancel", s.auth(s.handleCancelReportJob))
	s.mux.HandleFunc("GET /api/v1/reports/snapshots", s.auth(s.handleListReportSnapshots))
	s.mux.HandleFunc("GET /api/v1/reports/snapshots/{id}", s.auth(s.handleGetReportSnapshot))
	s.mux.HandleFunc("PATCH /api/v1/reports/snapshots/{id}", s.auth(s.handleUpdateReportSnapshot))
	s.mux.HandleFunc("DELETE /api/v1/reports/snapshots/{id}", s.auth(s.handleDeleteReportSnapshot))
	s.mux.HandleFunc("POST /api/v1/reports/snapshots/{id}/dispatch", s.auth(s.handleDispatchReportSnapshot))

	// Multi-Bot Channels, Routing & Outbox Delivery
	s.mux.HandleFunc("GET /api/v1/bots", s.auth(s.handleListBots))
	s.mux.HandleFunc("POST /api/v1/bots", s.auth(s.handleCreateBot))
	s.mux.HandleFunc("PATCH /api/v1/bots/{id}", s.auth(s.handleUpdateBot))
	s.mux.HandleFunc("DELETE /api/v1/bots/{id}", s.auth(s.handleDeleteBot))
	s.mux.HandleFunc("POST /api/v1/bots/{id}/test", s.auth(s.handleTestBot))
	s.mux.HandleFunc("POST /api/v1/bots/{id}/inbound", s.auth(s.handleBotInbound))

	s.mux.HandleFunc("GET /api/v1/bots/routes", s.auth(s.handleListBotRoutes))
	s.mux.HandleFunc("POST /api/v1/bots/routes", s.auth(s.handleCreateBotRoute))
	s.mux.HandleFunc("PATCH /api/v1/bots/routes/{id}", s.auth(s.handleUpdateBotRoute))
	s.mux.HandleFunc("DELETE /api/v1/bots/routes/{id}", s.auth(s.handleDeleteBotRoute))
	s.mux.HandleFunc("POST /api/v1/bots/routes/{id}/trigger", s.auth(s.handleTriggerBotRoute))

	s.mux.HandleFunc("GET /api/v1/bots/outbox", s.auth(s.handleListOutbox))
	s.mux.HandleFunc("POST /api/v1/bots/outbox/flush", s.auth(s.handleFlushOutbox))
	s.mux.HandleFunc("POST /api/v1/bots/outbox/{id}/retry", s.auth(s.handleRetryOutbox))
	s.mux.HandleFunc("DELETE /api/v1/bots/outbox/{id}", s.auth(s.handleDeleteOutbox))
}

// --- LLM Handlers ---

func (s *Server) handleListLLMProfiles(w http.ResponseWriter, r *http.Request) {
	items, err := s.svc.ListLLMProfiles(r.Context())
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"profiles": items})
}

func (s *Server) handleCreateLLMProfile(w http.ResponseWriter, r *http.Request) {
	var in core.LLMProfileInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	p, err := s.svc.CreateLLMProfile(r.Context(), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

func (s *Server) handleUpdateLLMProfile(w http.ResponseWriter, r *http.Request) {
	var in core.LLMProfileInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	p, err := s.svc.UpdateLLMProfile(r.Context(), r.PathValue("id"), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handleDeleteLLMProfile(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.DeleteLLMProfile(r.Context(), r.PathValue("id")); err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleTestLLMProfile(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Prompt string `json:"prompt"`
	}
	if r.Body != nil {
		_ = decodeJSON(r, &body)
	}
	res, err := s.svc.TestLLMProfile(r.Context(), r.PathValue("id"), body.Prompt)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListLLMRoutes(w http.ResponseWriter, r *http.Request) {
	routes, err := s.svc.ListLLMRoutes(r.Context())
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"routes": routes})
}

func (s *Server) handleUpdateLLMRoutes(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Routes []domain.LLMRoute `json:"routes"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	routes, err := s.svc.UpdateLLMRoutes(r.Context(), body.Routes)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"routes": routes})
}

// --- Report Handlers ---

func (s *Server) handleListReportConfigs(w http.ResponseWriter, r *http.Request) {
	items, err := s.svc.ListReportConfigs(r.Context())
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"configs": items})
}

func (s *Server) handleCreateReportConfig(w http.ResponseWriter, r *http.Request) {
	var in core.ReportConfigInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	c, err := s.svc.CreateReportConfig(r.Context(), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

func (s *Server) handleUpdateReportConfig(w http.ResponseWriter, r *http.Request) {
	var in core.ReportConfigInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	c, err := s.svc.UpdateReportConfig(r.Context(), r.PathValue("id"), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) handleDeleteReportConfig(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.DeleteReportConfig(r.Context(), r.PathValue("id")); err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleGenerateReport(w http.ResponseWriter, r *http.Request) {
	var in core.GenerateReportInput
	if r.Body != nil {
		_ = decodeJSON(r, &in)
	}
	snap, err := s.svc.GenerateReport(r.Context(), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, snap)
}

// handleStartReportJob 异步启动工作报告生成作业并立即返回 202 Accepted；
// 未显式指定 trigger 时默认标为 "manual"（手动触发仅存档供审阅，不自动触发机器人订阅推送）。
func (s *Server) handleStartReportJob(w http.ResponseWriter, r *http.Request) {
	var in core.GenerateReportInput
	if r.Body != nil {
		_ = decodeJSON(r, &in)
	}
	if strings.TrimSpace(in.Trigger) == "" {
		in.Trigger = "manual"
	}
	job, err := s.svc.StartReportGenerationJob(r.Context(), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, job)
}

func (s *Server) handleListReportJobs(w http.ResponseWriter, r *http.Request) {
	limit := 20
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	items := s.svc.ListReportJobs(limit)
	writeJSON(w, http.StatusOK, map[string]any{"jobs": items})
}

func (s *Server) handleGetReportJob(w http.ResponseWriter, r *http.Request) {
	job, err := s.svc.GetReportJob(r.PathValue("id"))
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) handleCancelReportJob(w http.ResponseWriter, r *http.Request) {
	job, err := s.svc.CancelReportJob(r.PathValue("id"))
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) handleListReportSnapshots(w http.ResponseWriter, r *http.Request) {
	limit := 30
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	items, err := s.svc.ListReportSnapshots(r.Context(), r.URL.Query().Get("config_id"), limit)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"snapshots": items})
}

func (s *Server) handleGetReportSnapshot(w http.ResponseWriter, r *http.Request) {
	snap, err := s.svc.GetReportSnapshot(r.Context(), r.PathValue("id"))
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleUpdateReportSnapshot(w http.ResponseWriter, r *http.Request) {
	var in core.UpdateReportSnapshotInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	snap, msgs, err := s.svc.UpdateReportSnapshot(r.Context(), r.PathValue("id"), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"snapshot":   snap,
		"dispatched": len(msgs),
		"messages":   msgs,
	})
}

func (s *Server) handleDeleteReportSnapshot(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.DeleteReportSnapshot(r.Context(), r.PathValue("id")); err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleDispatchReportSnapshot(w http.ResponseWriter, r *http.Request) {
	var body struct {
		BotID  string `json:"bot_id"`
		Role   string `json:"role"`
		Target string `json:"target"`
	}
	if r.Body != nil {
		_ = decodeJSON(r, &body)
	}
	msgs, err := s.svc.DispatchReportSnapshot(r.Context(), r.PathValue("id"), body.BotID, body.Role, body.Target)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"queued": len(msgs), "messages": msgs})
}

// --- Bot & Outbox Handlers ---

func (s *Server) handleListBots(w http.ResponseWriter, r *http.Request) {
	items, err := s.svc.ListBotInstances(r.Context())
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"bots": items})
}

func (s *Server) handleCreateBot(w http.ResponseWriter, r *http.Request) {
	var in core.BotInstanceInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	b, err := s.svc.CreateBotInstance(r.Context(), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, b)
}

func (s *Server) handleUpdateBot(w http.ResponseWriter, r *http.Request) {
	var in core.BotInstanceInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	b, err := s.svc.UpdateBotInstance(r.Context(), r.PathValue("id"), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, b)
}

func (s *Server) handleDeleteBot(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.DeleteBotInstance(r.Context(), r.PathValue("id")); err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleTestBot(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Target  string `json:"target"`
		Message string `json:"message"`
	}
	if r.Body != nil {
		_ = decodeJSON(r, &body)
	}
	msg, err := s.svc.TestBotInstance(r.Context(), r.PathValue("id"), body.Target, body.Message)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, msg)
}

func (s *Server) handleBotInbound(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Sender string `json:"sender"`
		Text   string `json:"text"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	res, err := s.svc.HandleBotInbound(r.Context(), r.PathValue("id"), body.Sender, body.Text)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListBotRoutes(w http.ResponseWriter, r *http.Request) {
	items, err := s.svc.ListBotRoutes(r.Context())
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"routes": items})
}

func (s *Server) handleCreateBotRoute(w http.ResponseWriter, r *http.Request) {
	var in core.BotRouteInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	route, err := s.svc.CreateBotRoute(r.Context(), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, route)
}

func (s *Server) handleUpdateBotRoute(w http.ResponseWriter, r *http.Request) {
	var in core.BotRouteInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	route, err := s.svc.UpdateBotRoute(r.Context(), r.PathValue("id"), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, route)
}

func (s *Server) handleDeleteBotRoute(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.DeleteBotRoute(r.Context(), r.PathValue("id")); err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleTriggerBotRoute(w http.ResponseWriter, r *http.Request) {
	msgs, err := s.svc.TriggerBotRoute(r.Context(), r.PathValue("id"), "")
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"queued": len(msgs), "messages": msgs})
}

func (s *Server) handleListOutbox(w http.ResponseWriter, r *http.Request) {
	limit := 60
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	items, err := s.svc.ListOutboxMessages(r.Context(), r.URL.Query().Get("status"), limit)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": items})
}

func (s *Server) handleFlushOutbox(w http.ResponseWriter, r *http.Request) {
	res, err := s.svc.FlushOutbox(r.Context())
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRetryOutbox(w http.ResponseWriter, r *http.Request) {
	res, err := s.svc.RetryOutboxMessage(r.Context(), r.PathValue("id"))
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDeleteOutbox(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.DeleteOutboxMessage(r.Context(), r.PathValue("id")); err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}
