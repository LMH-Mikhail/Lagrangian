// workflow_templates.go 实现工作流模板的高级编排处理器：知识库 SSOT 模板同步、
// 五段式契约入参校验与渲染、外部编排平台派单及基于模板创建 AutoRun。
// 契约参数校验失败时统一映射为 422 Unprocessable Entity 并返回逐字段 issues 明细。
package httpapi

import (
	"net/http"
	"strings"

	"github.com/lagrangian-dev/lagrangian/internal/core"
)

// handleSyncKBWorkflowTemplates 从已配置的知识库同步只读工作流模板；默认先拉取最新知识库提交再解析。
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

// handleRenderWorkflowTemplate 校验模板核验状态与必填入参并渲染标准执行指令；
// 存在字段级契约错误时返回 422 Unprocessable Entity 及 issues 列表，其余错误交由 handleServiceError 映射。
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

// handleDispatchWorkflowToOrchestrator 基于模板强校验后向外部编排平台创建单条或批量任务；
// 字段校验失败返回 422 及 issues 明细，派单成功返回 201 Created。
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

// handleCreateAutoRunFromTemplate 基于模板强校验后入队单条或批量 AutoRun；
// 字段校验失败返回 422 及 issues 明细，入队成功返回 201 Created。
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
