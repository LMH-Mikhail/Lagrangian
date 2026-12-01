package httpapi

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/core"
)

func (s *Server) registerPhase45Routes() {
	// Workflow Templates (6 customizable built-ins + custom user templates)
	s.mux.HandleFunc("GET /api/v1/runner/templates", s.auth(s.handleListWorkflowTemplates))
	s.mux.HandleFunc("POST /api/v1/runner/templates", s.auth(s.handleCreateWorkflowTemplate))
	s.mux.HandleFunc("PATCH /api/v1/runner/templates/{id}", s.auth(s.handleUpdateWorkflowTemplate))
	s.mux.HandleFunc("DELETE /api/v1/runner/templates/{id}", s.auth(s.handleDeleteWorkflowTemplate))
	s.mux.HandleFunc("POST /api/v1/runner/templates/{id}/reset", s.auth(s.handleResetWorkflowTemplate))

	// Agent Runners (local_runner + remote_worker)
	s.mux.HandleFunc("GET /api/v1/runner/agents", s.auth(s.handleListAgentRunners))
	s.mux.HandleFunc("POST /api/v1/runner/agents", s.auth(s.handleCreateAgentRunner))
	s.mux.HandleFunc("PATCH /api/v1/runner/agents/{id}", s.auth(s.handleUpdateAgentRunner))
	s.mux.HandleFunc("DELETE /api/v1/runner/agents/{id}", s.auth(s.handleDeleteAgentRunner))

	// Explicit Autonomous Runs Queue & Execution Control
	s.mux.HandleFunc("GET /api/v1/runner/runs", s.auth(s.handleListAutoRuns))
	s.mux.HandleFunc("POST /api/v1/runner/runs", s.auth(s.handleEnqueueAutoRun))
	s.mux.HandleFunc("GET /api/v1/runner/runs/{id}", s.auth(s.handleGetAutoRun))
	s.mux.HandleFunc("POST /api/v1/runner/runs/{id}/start", s.auth(s.handleStartAutoRun))
	s.mux.HandleFunc("POST /api/v1/runner/runs/{id}/cancel", s.auth(s.handleCancelAutoRun))
	s.mux.HandleFunc("POST /api/v1/runner/runs/{id}/cleanup-worktree", s.auth(s.handleCleanupRunWorktree))

	// Remote Worker Protocol (used by lagrangian-agent --worker)
	s.mux.HandleFunc("POST /api/v1/runner/claim", s.auth(s.handleClaimRemoteRun))
	s.mux.HandleFunc("POST /api/v1/runner/runs/{id}/report", s.auth(s.handleReportRemoteRun))

	// Hidden Internal Auto-Pickup Rules (returns 403 feature_disabled when components.runner.enable_auto_pickup=false)
	s.mux.HandleFunc("GET /api/v1/runner/pickup-rules", s.auth(s.handleListAutoPickupRules))
	s.mux.HandleFunc("POST /api/v1/runner/pickup-rules", s.auth(s.handleCreateAutoPickupRule))
	s.mux.HandleFunc("DELETE /api/v1/runner/pickup-rules/{id}", s.auth(s.handleDeleteAutoPickupRule))
	s.mux.HandleFunc("POST /api/v1/runner/pickup-rules/evaluate", s.auth(s.handleEvaluateAutoPickupRules))
}

// --- Workflow Templates ---

func (s *Server) handleListWorkflowTemplates(w http.ResponseWriter, r *http.Request) {
	items, err := s.svc.ListWorkflowTemplates(r.Context())
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"templates": items})
}

func (s *Server) handleCreateWorkflowTemplate(w http.ResponseWriter, r *http.Request) {
	var in core.WorkflowTemplateInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	created, err := s.svc.CreateWorkflowTemplate(r.Context(), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handleUpdateWorkflowTemplate(w http.ResponseWriter, r *http.Request) {
	var in core.WorkflowTemplateInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	updated, err := s.svc.UpdateWorkflowTemplate(r.Context(), r.PathValue("id"), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleDeleteWorkflowTemplate(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.DeleteWorkflowTemplate(r.Context(), r.PathValue("id")); err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Server) handleResetWorkflowTemplate(w http.ResponseWriter, r *http.Request) {
	restored, err := s.svc.ResetBuiltinWorkflowTemplate(r.Context(), r.PathValue("id"))
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, restored)
}

// --- Agent Runners ---

func (s *Server) handleListAgentRunners(w http.ResponseWriter, r *http.Request) {
	items, err := s.svc.ListAgentRunners(r.Context())
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runners": items})
}

func (s *Server) handleCreateAgentRunner(w http.ResponseWriter, r *http.Request) {
	var in core.AgentRunnerInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	created, err := s.svc.CreateAgentRunner(r.Context(), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handleUpdateAgentRunner(w http.ResponseWriter, r *http.Request) {
	var in core.AgentRunnerInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	updated, err := s.svc.UpdateAgentRunner(r.Context(), r.PathValue("id"), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleDeleteAgentRunner(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.DeleteAgentRunner(r.Context(), r.PathValue("id")); err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

// --- Auto Runs ---

func (s *Server) handleListAutoRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := 50
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	items, err := s.svc.ListAutoRuns(r.Context(), strings.TrimSpace(q.Get("task_id")), strings.TrimSpace(q.Get("status")), limit)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": items})
}

func (s *Server) handleEnqueueAutoRun(w http.ResponseWriter, r *http.Request) {
	var in core.EnqueueAutoRunInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	run, err := s.svc.EnqueueAutoRun(r.Context(), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, run)
}

func (s *Server) handleGetAutoRun(w http.ResponseWriter, r *http.Request) {
	detail, err := s.svc.GetAutoRunDetail(r.Context(), r.PathValue("id"))
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) handleStartAutoRun(w http.ResponseWriter, r *http.Request) {
	syncMode := r.URL.Query().Get("sync") == "1" || r.URL.Query().Get("sync") == "true"
	id := r.PathValue("id")
	if syncMode {
		detail, err := s.svc.ExecuteAutoRunNow(r.Context(), id)
		if err != nil {
			handleServiceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, detail)
		return
	}
	// Validate existence & mode before kicking off background execution
	detail, err := s.svc.GetAutoRunDetail(r.Context(), id)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	if detail.Run.ExecutionMode != "local_runner" {
		writeError(w, http.StatusBadRequest, "validation_error", "远端节点任务需由对应 lagrangian-agent --worker 认领执行")
		return
	}
	go func(runID string) {
		_, _ = s.svc.ExecuteAutoRunNow(context.Background(), runID)
	}(id)
	writeJSON(w, http.StatusAccepted, map[string]any{"started": true, "run_id": id})
}

func (s *Server) handleCancelAutoRun(w http.ResponseWriter, r *http.Request) {
	updated, err := s.svc.CancelAutoRun(r.Context(), r.PathValue("id"))
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleCleanupRunWorktree(w http.ResponseWriter, r *http.Request) {
	updated, err := s.svc.CleanupRunWorktree(r.Context(), r.PathValue("id"))
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// --- Remote Worker Protocol ---

func (s *Server) handleClaimRemoteRun(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WorkstationID string `json:"workstation_id"`
		RunnerID      string `json:"runner_id"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	claimed, err := s.svc.ClaimNextRemoteRun(r.Context(), body.WorkstationID, body.RunnerID)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	if claimed == nil {
		writeJSON(w, http.StatusOK, map[string]any{"claimed": nil})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"claimed": claimed})
}

func (s *Server) handleReportRemoteRun(w http.ResponseWriter, r *http.Request) {
	var in core.RemoteRunReportInput
	if err := decodeJSONLimit(r, &in, 16<<20); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	detail, err := s.svc.ReportRemoteRun(r.Context(), r.PathValue("id"), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

// --- Hidden Internal Auto-Pickup Rules ---

func (s *Server) handleListAutoPickupRules(w http.ResponseWriter, r *http.Request) {
	rules, err := s.svc.ListAutoPickupRules(r.Context())
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rules": rules})
}

func (s *Server) handleCreateAutoPickupRule(w http.ResponseWriter, r *http.Request) {
	var in core.AutoPickupRuleInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	rule, err := s.svc.CreateAutoPickupRule(r.Context(), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, rule)
}

func (s *Server) handleDeleteAutoPickupRule(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.DeleteAutoPickupRule(r.Context(), r.PathValue("id")); err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Server) handleEvaluateAutoPickupRules(w http.ResponseWriter, r *http.Request) {
	count, err := s.svc.EvaluateAutoPickupRules(r.Context(), time.Now())
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enqueued": count})
}
