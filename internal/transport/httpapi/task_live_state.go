package httpapi

import (
	"net/http"

	"github.com/lagrangian-dev/lagrangian/internal/core"
)

func (s *Server) registerTaskLiveStateRoutes() {
	s.mux.HandleFunc("GET /api/v1/tasks/{id}/subtasks", s.auth(s.handleListTaskSubtasks))
	s.mux.HandleFunc("POST /api/v1/tasks/{id}/subtasks", s.auth(s.handleCreateTaskSubtask))
	s.mux.HandleFunc("PATCH /api/v1/tasks/{id}/subtasks/{sid}", s.auth(s.handleUpdateTaskSubtask))
	s.mux.HandleFunc("DELETE /api/v1/tasks/{id}/subtasks/{sid}", s.auth(s.handleDeleteTaskSubtask))
	s.mux.HandleFunc("POST /api/v1/tasks/{id}/live-state/refresh", s.auth(s.handleRefreshTaskLiveState))
	s.mux.HandleFunc("POST /api/v1/tasks/auto-triage", s.auth(s.handleRunAutoTriage))
}

func (s *Server) handleListTaskSubtasks(w http.ResponseWriter, r *http.Request) {
	items, err := s.svc.ListTaskSubtasks(r.Context(), r.PathValue("id"))
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"subtasks": items})
}

func (s *Server) handleCreateTaskSubtask(w http.ResponseWriter, r *http.Request) {
	var in core.CreateSubtaskInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	created, err := s.svc.CreateTaskSubtask(r.Context(), r.PathValue("id"), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handleUpdateTaskSubtask(w http.ResponseWriter, r *http.Request) {
	var in core.UpdateSubtaskInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	updated, err := s.svc.UpdateTaskSubtask(r.Context(), r.PathValue("id"), r.PathValue("sid"), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleDeleteTaskSubtask(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.DeleteTaskSubtask(r.Context(), r.PathValue("id"), r.PathValue("sid")); err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Server) handleRefreshTaskLiveState(w http.ResponseWriter, r *http.Request) {
	var in core.RefreshLiveStateOptions
	if r.Body != nil && r.ContentLength != 0 {
		_ = decodeJSON(r, &in)
	}
	in.Force = true
	if in.Reason == "" {
		in.Reason = "manual"
	}
	res, err := s.svc.RefreshTaskLiveState(r.Context(), r.PathValue("id"), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRunAutoTriage(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Force bool `json:"force"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		_ = decodeJSON(r, &body)
	}
	res, err := s.svc.RunAutoTriageCycle(r.Context(), body.Force)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
