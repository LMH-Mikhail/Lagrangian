// runner.go 注册 7x24 Autonomous Task Runner、工作流模板、Agent Runner 执行器、
// 周期调度（Autopilot）、人机协同决策、环境互斥锁、外部编排同步及远端 Worker 协议的 HTTP 路由与处理器。
package httpapi

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/core"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

// registerRunnerRoutes 分组注册自动化执行子系统的全部 REST 接口（统一受主令牌 s.auth 保护）：
//   - 工作流模板（含知识库 SSOT 同步、契约校验渲染与派单）与 Agent Runner 运维；
//   - AutoRun 队列、批量操作、实时纠偏（Steer）、结构化事件流与周期调度；
//   - 人机协同决策、步骤级环境互斥锁、外部编排同步与远端 Worker 认领/上报协议；
//   - 隐藏内部能力 pickup-rules：当 components.runner.enable_auto_pickup=false 时由核心层返回 403 feature_disabled。
func (s *Server) registerRunnerRoutes() {
	// Workflow Templates (KB-synced SSOT + customizable built-ins + custom user templates)
	s.mux.HandleFunc("GET /api/v1/runner/templates", s.auth(s.handleListWorkflowTemplates))
	s.mux.HandleFunc("POST /api/v1/runner/templates", s.auth(s.handleCreateWorkflowTemplate))
	s.mux.HandleFunc("POST /api/v1/runner/templates/sync-kb", s.auth(s.handleSyncKBWorkflowTemplates))
	s.mux.HandleFunc("PATCH /api/v1/runner/templates/{id}", s.auth(s.handleUpdateWorkflowTemplate))
	s.mux.HandleFunc("DELETE /api/v1/runner/templates/{id}", s.auth(s.handleDeleteWorkflowTemplate))
	s.mux.HandleFunc("POST /api/v1/runner/templates/{id}/reset", s.auth(s.handleResetWorkflowTemplate))
	s.mux.HandleFunc("POST /api/v1/runner/templates/{id}/render", s.auth(s.handleRenderWorkflowTemplate))
	s.mux.HandleFunc("POST /api/v1/runner/templates/{id}/dispatch-orchestrator", s.auth(s.handleDispatchWorkflowToOrchestrator))
	s.mux.HandleFunc("POST /api/v1/runner/templates/{id}/create-run", s.auth(s.handleCreateAutoRunFromTemplate))
	s.mux.HandleFunc("GET /api/v1/orchestrators/targets", s.auth(s.handleListOrchestratorTargets))

	// Agent Runners (local_runner + remote_worker)
	s.mux.HandleFunc("GET /api/v1/runner/agents", s.auth(s.handleListAgentRunners))
	s.mux.HandleFunc("POST /api/v1/runner/agents", s.auth(s.handleCreateAgentRunner))
	s.mux.HandleFunc("PATCH /api/v1/runner/agents/{id}", s.auth(s.handleUpdateAgentRunner))
	s.mux.HandleFunc("DELETE /api/v1/runner/agents/{id}", s.auth(s.handleDeleteAgentRunner))
	s.mux.HandleFunc("POST /api/v1/runner/agents/{id}/check", s.auth(s.handleCheckAgentRunnerHealth))
	s.mux.HandleFunc("POST /api/v1/runner/agents/{id}/fix", s.auth(s.handleFixAgentRunnerIssue))
	s.mux.HandleFunc("POST /api/v1/runner/preflight", s.auth(s.handlePreflightAutoRun))

	// Explicit Autonomous Runs Queue & Execution Control
	s.mux.HandleFunc("GET /api/v1/runner/metrics", s.auth(s.handleGetRunnerMetrics))
	s.mux.HandleFunc("GET /api/v1/runner/runs", s.auth(s.handleListAutoRuns))
	s.mux.HandleFunc("POST /api/v1/runner/runs", s.auth(s.handleEnqueueAutoRun))
	s.mux.HandleFunc("POST /api/v1/runner/runs/batch", s.auth(s.handleEnqueueAutoRunBatch))
	s.mux.HandleFunc("POST /api/v1/runner/batches/{id}/cancel", s.auth(s.handleCancelAutoRunBatch))
	s.mux.HandleFunc("DELETE /api/v1/runner/batches/{id}", s.auth(s.handleDeleteAutoRunBatch))
	s.mux.HandleFunc("GET /api/v1/runner/runs/{id}", s.auth(s.handleGetAutoRun))
	s.mux.HandleFunc("DELETE /api/v1/runner/runs/{id}", s.auth(s.handleDeleteAutoRun))
	s.mux.HandleFunc("GET /api/v1/runner/runs/{id}/file", s.auth(s.handleGetAutoRunFile))
	s.mux.HandleFunc("PATCH /api/v1/runner/runs/{id}", s.auth(s.handleUpdateAutoRun))
	s.mux.HandleFunc("POST /api/v1/runner/runs/{id}/start", s.auth(s.handleStartAutoRun))
	s.mux.HandleFunc("POST /api/v1/runner/runs/{id}/cancel", s.auth(s.handleCancelAutoRun))
	s.mux.HandleFunc("POST /api/v1/runner/runs/{id}/resume", s.auth(s.handleResumeAutoRun))
	s.mux.HandleFunc("POST /api/v1/runner/runs/{id}/steer", s.auth(s.handleSteerAutoRun))
	s.mux.HandleFunc("GET /api/v1/runner/runs/{id}/events", s.auth(s.handleListAutoRunEvents))
	s.mux.HandleFunc("POST /api/v1/runner/runs/{id}/cleanup-worktree", s.auth(s.handleCleanupRunWorktree))

	// Recurring Cron Schedules (Autopilot)
	s.mux.HandleFunc("GET /api/v1/runner/schedules", s.auth(s.handleListAutoRunSchedules))
	s.mux.HandleFunc("POST /api/v1/runner/schedules", s.auth(s.handleCreateAutoRunSchedule))
	s.mux.HandleFunc("PATCH /api/v1/runner/schedules/{id}", s.auth(s.handleUpdateAutoRunSchedule))
	s.mux.HandleFunc("DELETE /api/v1/runner/schedules/{id}", s.auth(s.handleDeleteAutoRunSchedule))
	s.mux.HandleFunc("POST /api/v1/runner/schedules/{id}/trigger", s.auth(s.handleTriggerAutoRunSchedule))

	// Human-in-the-Loop Pending Decisions & Deferred Digest Flush
	s.mux.HandleFunc("GET /api/v1/runner/decisions", s.auth(s.handleListAutoRunDecisions))
	s.mux.HandleFunc("POST /api/v1/runner/decisions/{id}/answer", s.auth(s.handleAnswerAutoRunDecision))
	s.mux.HandleFunc("POST /api/v1/runner/decisions/flush-deferred", s.auth(s.handleFlushDeferredDecisions))

	// Step-Level Environment Mutual Exclusion Locks
	s.mux.HandleFunc("GET /api/v1/runner/env-locks", s.auth(s.handleListEnvLocks))
	s.mux.HandleFunc("DELETE /api/v1/runner/env-locks/{key}", s.auth(s.handleForceReleaseEnvLock))

	// External Agent Orchestrator Runs (e.g. Multica)
	s.mux.HandleFunc("GET /api/v1/runner/external-runs", s.auth(s.handleListExternalRuns))
	s.mux.HandleFunc("POST /api/v1/runner/external-runs/sync", s.auth(s.handleSyncExternalRuns))
	s.mux.HandleFunc("PATCH /api/v1/runner/external-runs/{id}/task", s.auth(s.handleLinkExternalRunTask))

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
	q := r.URL.Query()
	includeUnverified := true
	if raw := strings.TrimSpace(q.Get("include_unverified")); raw != "" {
		includeUnverified = raw == "1" || strings.EqualFold(raw, "true")
	}
	includeHidden := false
	if raw := strings.TrimSpace(q.Get("include_hidden")); raw != "" {
		includeHidden = raw == "1" || strings.EqualFold(raw, "true")
	}
	items, err := s.svc.ListWorkflowTemplatesWithOptions(r.Context(), core.WorkflowTemplateListOptions{
		IncludeUnverified: includeUnverified,
		IncludeHidden:     includeHidden,
		Target:            strings.TrimSpace(q.Get("target")),
	})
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

func (s *Server) handleCheckAgentRunnerHealth(w http.ResponseWriter, r *http.Request) {
	probe := r.URL.Query().Get("probe_model") == "1" || strings.EqualFold(r.URL.Query().Get("probe_model"), "true")
	res, err := s.svc.CheckAgentRunnerHealth(r.Context(), r.PathValue("id"), probe)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleFixAgentRunnerIssue(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Action string `json:"action"`
	}
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	updated, checkRes, err := s.svc.FixAgentRunnerIssue(r.Context(), r.PathValue("id"), in.Action)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"runner": updated,
		"check":  checkRes,
	})
}

func (s *Server) handlePreflightAutoRun(w http.ResponseWriter, r *http.Request) {
	var in core.RunPreflightInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	res, err := s.svc.PreflightAutoRun(r.Context(), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- Auto Runs ---

func (s *Server) handleGetRunnerMetrics(w http.ResponseWriter, r *http.Request) {
	windowDays := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("window_days")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			windowDays = n
		}
	}
	metrics, err := s.svc.GetRunnerMetrics(r.Context(), windowDays)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, metrics)
}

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

func (s *Server) handleEnqueueAutoRunBatch(w http.ResponseWriter, r *http.Request) {
	var in core.EnqueueAutoRunInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	batchID, runs, err := s.svc.EnqueueAutoRunBatch(r.Context(), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"batch_id": batchID,
		"runs":     runs,
	})
}

func (s *Server) handleCancelAutoRunBatch(w http.ResponseWriter, r *http.Request) {
	batchID := r.PathValue("id")
	canceled, err := s.svc.CancelAutoRunBatch(r.Context(), batchID)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"batch_id": batchID,
		"canceled": canceled,
	})
}

func (s *Server) handleDeleteAutoRunBatch(w http.ResponseWriter, r *http.Request) {
	batchID := r.PathValue("id")
	deleted, err := s.svc.DeleteAutoRunBatch(r.Context(), batchID)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"batch_id": batchID,
		"deleted":  deleted,
	})
}

func (s *Server) handleDeleteAutoRun(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	if err := s.svc.DeleteAutoRun(r.Context(), runID); err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":      runID,
		"deleted": true,
	})
}

func (s *Server) handleGetAutoRun(w http.ResponseWriter, r *http.Request) {
	detail, err := s.svc.GetAutoRunDetail(r.Context(), r.PathValue("id"))
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

// handleGetAutoRunFile 提供 AutoRun 工作区产物目录与文件的只读预览或下载。
// 安全与体积边界：JSON 预览上限 256 KiB 超出截断；SVG/HTML 响应强制施加 Content-Security-Policy: sandbox 与 nosniff。
func (s *Server) handleGetAutoRunFile(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	rawPath := strings.TrimSpace(r.URL.Query().Get("path"))
	resolved, err := s.svc.ResolveAutoRunFile(r.Context(), runID, rawPath)
	if err != nil {
		handleServiceError(w, err)
		return
	}

	if resolved.IsDir {
		entries, derr := os.ReadDir(resolved.AbsPath)
		if derr != nil {
			writeError(w, http.StatusNotFound, "not_found", "读取目录失败")
			return
		}
		var sb strings.Builder
		sb.WriteString("# 目录：" + resolved.RelPath + "/\n\n")
		var items []map[string]any
		for _, de := range entries {
			name := de.Name()
			relItem := strings.TrimRight(resolved.RelPath, "/") + "/" + name
			size := int64(0)
			if fi, ferr := de.Info(); ferr == nil {
				size = fi.Size()
			}
			kind := "file"
			if de.IsDir() {
				kind = "dir"
				sb.WriteString("- [DIR] " + name + "/\n")
			} else {
				sb.WriteString("- " + name + " (" + strconv.FormatInt(size, 10) + " bytes)\n")
			}
			items = append(items, map[string]any{
				"name":     name,
				"rel_path": relItem,
				"kind":     kind,
				"size":     size,
			})
		}
		content := sb.String()
		if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("format")), "json") {
			writeJSON(w, http.StatusOK, map[string]any{
				"filename":    resolved.Filename,
				"rel_path":    resolved.RelPath,
				"mime_type":   "inode/directory",
				"is_image":    false,
				"is_dir":      true,
				"entries":     items,
				"line":        0,
				"content":     content,
				"total_lines": strings.Count(content, "\n") + 1,
				"truncated":   false,
			})
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(content))
		return
	}

	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("format")), "json") {
		const maxPreviewBytes = 256 * 1024
		f, err := os.Open(resolved.AbsPath)
		if err != nil {
			writeError(w, http.StatusNotFound, "not_found", "读取文件失败")
			return
		}
		defer f.Close()
		buf, err := io.ReadAll(io.LimitReader(f, maxPreviewBytes+1))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "read_failed", err.Error())
			return
		}
		truncated := len(buf) > maxPreviewBytes
		if truncated {
			buf = buf[:maxPreviewBytes]
		}
		content := string(buf)
		totalLines := strings.Count(content, "\n") + 1
		writeJSON(w, http.StatusOK, map[string]any{
			"filename":    resolved.Filename,
			"rel_path":    resolved.RelPath,
			"mime_type":   resolved.MimeType,
			"is_image":    resolved.IsImage,
			"line":        resolved.Line,
			"content":     content,
			"total_lines": totalLines,
			"truncated":   truncated,
		})
		return
	}

	forceDownload := r.URL.Query().Get("download") == "1" || r.URL.Query().Get("download") == "true"
	lowerMime := strings.ToLower(resolved.MimeType)
	isHTML := strings.HasPrefix(lowerMime, "text/html")
	isSVG := strings.Contains(lowerMime, "svg")
	disposition := "attachment"
	if !forceDownload && (resolved.IsImage ||
		isHTML ||
		strings.HasPrefix(lowerMime, "text/plain") ||
		lowerMime == "application/pdf") {
		disposition = "inline"
	}
	if resolved.MimeType != "" {
		w.Header().Set("Content-Type", resolved.MimeType)
	}
	if isHTML {
		w.Header().Set("Content-Security-Policy", "sandbox allow-scripts allow-popups")
	} else if isSVG {
		w.Header().Set("Content-Security-Policy", "sandbox")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=300")
	w.Header().Set("Content-Disposition", fmt.Sprintf("%s; filename=%q", disposition, resolved.Filename))
	http.ServeFile(w, r, resolved.AbsPath)
}

func (s *Server) handleUpdateAutoRun(w http.ResponseWriter, r *http.Request) {
	var in core.EnqueueAutoRunInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	updated, err := s.svc.UpdateAutoRun(r.Context(), r.PathValue("id"), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// handleStartAutoRun 触发指定 AutoRun 执行：
//   - 传 ?sync=1 时同步阻塞至执行完成返回 200；
//   - 默认模式先校验存在性与执行模式（非 local_runner 拒绝并提示由远端 Worker 认领），随后异步启动并返回 202 Accepted。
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

// --- Human-in-the-Loop Decisions ---

func (s *Server) handleListAutoRunDecisions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := 50
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	items, err := s.svc.ListAutoRunDecisions(r.Context(), strings.TrimSpace(q.Get("status")), strings.TrimSpace(q.Get("run_id")), limit)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"decisions": items})
}

func (s *Server) handleAnswerAutoRunDecision(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Answer string `json:"answer"`
		Cancel bool   `json:"cancel"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	dec, detail, err := s.svc.AnswerAutoRunDecision(r.Context(), r.PathValue("id"), body.Answer, "web", body.Cancel)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"decision": dec, "run": detail})
}

func (s *Server) handleFlushDeferredDecisions(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Force *bool `json:"force"`
	}
	_ = decodeJSON(r, &body)
	force := true
	if body.Force != nil {
		force = *body.Force
	}
	n, err := s.svc.FlushDeferredDecisions(r.Context(), time.Now(), force)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"flushed": n})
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

// handleReportRemoteRun 接收远端 Worker 回传的阶段日志与执行产物；请求体上限放宽至 16 MiB。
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

func (s *Server) handleListEnvLocks(w http.ResponseWriter, r *http.Request) {
	locks, err := s.svc.ListEnvLocks(r.Context())
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"locks": locks})
}

func (s *Server) handleForceReleaseEnvLock(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.PathValue("key"))
	if key == "" {
		key = strings.TrimSpace(r.URL.Query().Get("key"))
	}
	released, err := s.svc.ForceReleaseEnvLock(r.Context(), key)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"released": released, "env_key": key})
}

// --- External Agent Orchestrator Runs (e.g. Multica) ---

func (s *Server) handleListExternalRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := 200
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	items, err := s.svc.ListExternalRuns(r.Context(), storage.ExternalRunFilter{
		ConnectionID: q.Get("connection_id"),
		Provider:     q.Get("provider"),
		TaskID:       q.Get("task_id"),
		Status:       q.Get("status"),
		Since:        q.Get("since"),
		Until:        q.Get("until"),
		Limit:        limit,
	})
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": items})
}

func (s *Server) handleSyncExternalRuns(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ConnectionID string `json:"connection_id"`
	}
	if r.Body != nil {
		_ = decodeJSON(r, &body)
	}
	if body.ConnectionID == "" {
		body.ConnectionID = strings.TrimSpace(r.URL.Query().Get("connection_id"))
	}
	res, err := s.svc.SyncExternalRuns(r.Context(), body.ConnectionID)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleLinkExternalRunTask(w http.ResponseWriter, r *http.Request) {
	var body struct {
		TaskID string `json:"task_id"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	updated, err := s.svc.LinkExternalRunTask(r.Context(), r.PathValue("id"), body.TaskID)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// --- Runner V2: Resume, Live Steer, Structured Events & Cron Schedules ---

func (s *Server) handleResumeAutoRun(w http.ResponseWriter, r *http.Request) {
	var in core.ResumeAutoRunInput
	if r.Body != nil {
		_ = decodeJSON(r, &in)
	}
	det, err := s.svc.ResumeAutoRun(r.Context(), r.PathValue("id"), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, det)
}

func (s *Server) handleSteerAutoRun(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Message string `json:"message"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	steer, det, err := s.svc.SteerAutoRun(r.Context(), r.PathValue("id"), body.Message)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"steer": steer, "detail": det})
}

func (s *Server) handleListAutoRunEvents(w http.ResponseWriter, r *http.Request) {
	limit := 200
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	events, err := s.svc.ListAutoRunEvents(r.Context(), r.PathValue("id"), limit)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}

func (s *Server) handleListAutoRunSchedules(w http.ResponseWriter, r *http.Request) {
	items, err := s.svc.ListAutoRunSchedules(r.Context())
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"schedules": items})
}

func (s *Server) handleCreateAutoRunSchedule(w http.ResponseWriter, r *http.Request) {
	var in core.AutoRunScheduleInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	created, err := s.svc.CreateAutoRunSchedule(r.Context(), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handleUpdateAutoRunSchedule(w http.ResponseWriter, r *http.Request) {
	var in core.AutoRunScheduleInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	updated, err := s.svc.UpdateAutoRunSchedule(r.Context(), r.PathValue("id"), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleDeleteAutoRunSchedule(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.DeleteAutoRunSchedule(r.Context(), r.PathValue("id")); err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Server) handleTriggerAutoRunSchedule(w http.ResponseWriter, r *http.Request) {
	det, err := s.svc.TriggerAutoRunSchedule(r.Context(), r.PathValue("id"), "manual")
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, det)
}
