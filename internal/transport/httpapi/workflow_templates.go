package httpapi

import (
	"net/http"
	"strings"

	"github.com/lagrangian-dev/lagrangian/internal/core"
)

func (s *Server) handleSyncKBWorkflowTemplates(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SyncKBFirst *bool `json:"sync_kb_first"`
	}
	if r.ContentLength > 0 {
		_ = decodeJSON(r, &body)
	}
	syncKBFirst := true
	if body.SyncKBFirst != nil {
		syncKBFirst = *body.SyncKBFirst
	}
	res, err := s.svc.SyncWorkflowTemplatesFromKB(r.Context(), syncKBFirst)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRenderWorkflowTemplate(w http.ResponseWriter, r *http.Request) {
	var req core.RenderWorkflowTemplateRequest
	if r.ContentLength > 0 {
		if err := decodeJSON(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
	}
	req.TemplateID = r.PathValue("id")
	rendered, issues, err := s.svc.ValidateAndRenderWorkflowTemplate(r.Context(), req)
	if err != nil {
		if len(issues) > 0 {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
				"error":  "validation_failed",
				"detail": err.Error(),
				"issues": issues,
			})
			return
		}
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"rendered": rendered,
		"issues":   []core.WorkflowValidationIssue{},
	})
}

func (s *Server) handleDispatchWorkflowToOrchestrator(w http.ResponseWriter, r *http.Request) {
	var req core.DispatchOrchestratorTaskRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	req.TemplateID = r.PathValue("id")
	res, issues, err := s.svc.DispatchWorkflowToOrchestrator(r.Context(), req)
	if err != nil {
		if len(issues) > 0 {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
				"error":  "validation_failed",
				"detail": err.Error(),
				"issues": issues,
			})
			return
		}
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleCreateAutoRunFromTemplate(w http.ResponseWriter, r *http.Request) {
	var req core.CreateAutoRunFromTemplateRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	req.TemplateID = r.PathValue("id")
	res, issues, err := s.svc.CreateAutoRunFromTemplate(r.Context(), req)
	if err != nil {
		if len(issues) > 0 {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
				"error":  "validation_failed",
				"detail": err.Error(),
				"issues": issues,
			})
			return
		}
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleListOrchestratorTargets(w http.ResponseWriter, r *http.Request) {
	connID := strings.TrimSpace(r.URL.Query().Get("connection_id"))
	items, err := s.svc.ListOrchestratorDispatchTargets(r.Context(), connID)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"orchestrators": items})
}
