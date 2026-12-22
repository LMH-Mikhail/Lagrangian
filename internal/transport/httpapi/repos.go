// repos.go 注册工作区代码仓库（三模式数据源）、只读代码树/文件浏览、项目级默认主分支覆盖、
// 两阶段安全 Git 分支操作（预览 + 确认执行）以及远端工作站代理认领/上报协议的 HTTP 路由与处理器。
package httpapi

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/lagrangian-dev/lagrangian/internal/core"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

// registerRepoRoutes 分组注册三模式仓库源、工作区目录浏览、项目主分支覆盖、安全分支操作队列与远端代理协议路由。
func (s *Server) registerRepoRoutes() {
	// Three-mode repository source management (workstation / server_local / remote_host)
	s.mux.HandleFunc("GET /api/v1/repos/sources", s.auth(s.handleListRepoSources))
	s.mux.HandleFunc("POST /api/v1/repos/sources", s.auth(s.handleCreateRepoSource))
	s.mux.HandleFunc("PATCH /api/v1/repos/sources/{id}", s.auth(s.handleUpdateRepoSource))
	s.mux.HandleFunc("DELETE /api/v1/repos/sources/{id}", s.auth(s.handleDeleteRepoSource))
	s.mux.HandleFunc("POST /api/v1/repos/sources/{id}/sync", s.auth(s.handleSyncRepoSource))

	// Workspace repository catalog & local scan
	s.mux.HandleFunc("GET /api/v1/repos", s.auth(s.handleListWorkspaceRepos))
	s.mux.HandleFunc("GET /api/v1/repos/browse/tree", s.auth(s.handleBrowseRepoTree))
	s.mux.HandleFunc("GET /api/v1/repos/browse/file", s.auth(s.handleBrowseRepoFile))
	s.mux.HandleFunc("POST /api/v1/repos/scan/local", s.auth(s.handleScanLocalWorkspaceRepos))

	// Project-level manual settings (pinned default/main branch)
	s.mux.HandleFunc("GET /api/v1/repos/project-settings", s.auth(s.handleListProjectSettings))
	s.mux.HandleFunc("PUT /api/v1/repos/project-settings", s.auth(s.handleSetProjectDefaultBranch))

	// Per-workstation workspace scan root configuration
	s.mux.HandleFunc("GET /api/v1/workstations/{id}/workspace-config", s.auth(s.handleGetWorkstationWorkspaceConfig))
	s.mux.HandleFunc("PUT /api/v1/workstations/{id}/workspace-config", s.auth(s.handleSaveWorkstationWorkspaceConfig))

	// Preview + confirm branch operations (local sync or remote agent queued)
	s.mux.HandleFunc("POST /api/v1/repos/actions/preview", s.auth(s.handlePreviewBranchAction))
	s.mux.HandleFunc("POST /api/v1/repos/actions/{id}/execute", s.auth(s.handleExecuteBranchAction))
	s.mux.HandleFunc("GET /api/v1/repos/actions", s.auth(s.handleListBranchActionJobs))
	s.mux.HandleFunc("GET /api/v1/repos/actions/{id}", s.auth(s.handleGetBranchActionJob))

	// Remote workstation agent branch-job claim & report endpoints
	s.mux.HandleFunc("POST /api/v1/repos/jobs/claim", s.auth(s.handleClaimBranchActionJob))
	s.mux.HandleFunc("POST /api/v1/repos/jobs/{id}/report", s.auth(s.handleReportBranchActionJob))
}

func (s *Server) handleListRepoSources(w http.ResponseWriter, r *http.Request) {
	sources, err := s.svc.ListRepoSources(r.Context())
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sources": sources})
}

func (s *Server) handleCreateRepoSource(w http.ResponseWriter, r *http.Request) {
	var in core.RepoSourceInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	src, err := s.svc.CreateRepoSource(r.Context(), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, src)
}

func (s *Server) handleUpdateRepoSource(w http.ResponseWriter, r *http.Request) {
	var in core.RepoSourceInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	src, err := s.svc.UpdateRepoSource(r.Context(), r.PathValue("id"), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, src)
}

func (s *Server) handleDeleteRepoSource(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.DeleteRepoSource(r.Context(), r.PathValue("id")); err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleSyncRepoSource(w http.ResponseWriter, r *http.Request) {
	res, err := s.svc.SyncRepoSource(r.Context(), r.PathValue("id"))
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListWorkspaceRepos(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := storage.WorkspaceRepoFilter{
		WorkstationID: strings.TrimSpace(q.Get("workstation_id")),
		SourceMode:    strings.TrimSpace(q.Get("source_mode")),
		SourceID:      strings.TrimSpace(q.Get("source_id")),
		DirtyOnly:     q.Get("dirty") == "true" || q.Get("dirty") == "1",
		CleanOnly:     q.Get("dirty") == "false" || q.Get("dirty") == "0",
		Query:         strings.TrimSpace(q.Get("q")),
		Branch:        strings.TrimSpace(q.Get("branch")),
	}
	repos, err := s.svc.ListWorkspaceRepos(r.Context(), filter)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repos": repos})
}

func (s *Server) handleBrowseRepoTree(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	res, err := s.svc.ListRepoTree(r.Context(), q.Get("repo_id"), q.Get("ref"), q.Get("path"))
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleBrowseRepoFile 提供仓库文件的只读预览或下载。
// 体积与安全边界：JSON 预览模式限制 256 KiB，原始文件流限制 10 MiB；
// 对 SVG/HTML 响应强制附加 Content-Security-Policy: sandbox 与 nosniff，阻断仓库恶意脚本在工作台同源执行。
func (s *Server) handleBrowseRepoFile(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	isJSON := strings.EqualFold(strings.TrimSpace(q.Get("format")), "json")
	var maxBytes int64 = 10 << 20
	if isJSON {
		maxBytes = 256 * 1024
	}
	res, err := s.svc.ReadRepoFile(r.Context(), q.Get("repo_id"), q.Get("ref"), q.Get("path"), maxBytes)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	if isJSON {
		writeJSON(w, http.StatusOK, res)
		return
	}
	forceDownload := q.Get("download") == "1" || q.Get("download") == "true"
	disposition := "attachment"
	if !forceDownload && (res.IsImage || strings.HasPrefix(res.MimeType, "text/plain") || res.MimeType == "application/pdf") {
		disposition = "inline"
	}
	if res.MimeType != "" {
		w.Header().Set("Content-Type", res.MimeType)
	}
	if strings.Contains(strings.ToLower(res.MimeType), "svg") || strings.Contains(strings.ToLower(res.MimeType), "html") {
		w.Header().Set("Content-Security-Policy", "sandbox")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=120")
	w.Header().Set("Content-Disposition", fmt.Sprintf("%s; filename=%q", disposition, res.Filename))
	_, _ = w.Write(res.RawBytes)
}

func (s *Server) handleListProjectSettings(w http.ResponseWriter, r *http.Request) {
	settings, err := s.svc.ListProjectSettings(r.Context())
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"settings": settings})
}

func (s *Server) handleSetProjectDefaultBranch(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ProjectName   string `json:"project_name"`
		DefaultBranch string `json:"default_branch"`
	}
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	ps, err := s.svc.SetProjectDefaultBranch(r.Context(), in.ProjectName, in.DefaultBranch)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ps)
}

func (s *Server) handleScanLocalWorkspaceRepos(w http.ResponseWriter, r *http.Request) {
	var in core.ScanLocalWorkspaceInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	res, err := s.svc.ScanLocalWorkspaceRepos(r.Context(), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetWorkstationWorkspaceConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.svc.GetWorkstationWorkspaceConfig(r.Context(), r.PathValue("id"))
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cfg)
}

func (s *Server) handleSaveWorkstationWorkspaceConfig(w http.ResponseWriter, r *http.Request) {
	var cfg domain.WorkstationWorkspaceConfig
	if err := decodeJSON(r, &cfg); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	cfg.WorkstationID = r.PathValue("id")
	saved, err := s.svc.SaveWorkstationWorkspaceConfig(r.Context(), cfg)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

func (s *Server) handlePreviewBranchAction(w http.ResponseWriter, r *http.Request) {
	var in core.PreviewBranchActionInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	job, err := s.svc.PreviewBranchAction(r.Context(), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, job)
}

func (s *Server) handleExecuteBranchAction(w http.ResponseWriter, r *http.Request) {
	job, err := s.svc.ExecuteBranchAction(r.Context(), r.PathValue("id"))
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) handleListBranchActionJobs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	jobs, err := s.svc.ListBranchActionJobs(r.Context(), strings.TrimSpace(q.Get("workstation_id")), limit)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": jobs})
}

func (s *Server) handleGetBranchActionJob(w http.ResponseWriter, r *http.Request) {
	job, err := s.svc.GetBranchActionJob(r.Context(), r.PathValue("id"))
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) handleClaimBranchActionJob(w http.ResponseWriter, r *http.Request) {
	var in struct {
		WorkstationID string `json:"workstation_id"`
	}
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	job, err := s.svc.ClaimBranchActionJob(r.Context(), in.WorkstationID)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"job": job})
}

func (s *Server) handleReportBranchActionJob(w http.ResponseWriter, r *http.Request) {
	var in core.ReportBranchActionInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	job, err := s.svc.ReportBranchActionJob(r.Context(), r.PathValue("id"), in)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}
