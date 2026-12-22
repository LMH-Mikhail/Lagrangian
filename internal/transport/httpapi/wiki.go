// wiki.go 注册外部 Wiki 平台（如 Confluence）空间枚举、全文检索、页面读取
// 以及带乐观锁版本号保护的页面创建/更新 HTTP 路由与处理器。
package httpapi

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/lagrangian-dev/lagrangian/internal/components"
)

// registerWikiRoutes 注册外部 Wiki 在线读写路由（受主令牌 s.auth 保护）；
// 页面读取同时支持路径参数 /pages/{pageId} 与查询参数 /page?page_id=...&url=...。
func (s *Server) registerWikiRoutes() {
	s.mux.HandleFunc("GET /api/v1/wiki/spaces", s.auth(s.handleListWikiSpaces))
	s.mux.HandleFunc("GET /api/v1/wiki/search", s.auth(s.handleSearchWikiPages))
	s.mux.HandleFunc("GET /api/v1/wiki/page", s.auth(s.handleGetWikiPage))
	s.mux.HandleFunc("GET /api/v1/wiki/pages/{pageId}", s.auth(s.handleGetWikiPage))
	s.mux.HandleFunc("POST /api/v1/wiki/pages", s.auth(s.handleCreateWikiPage))
	s.mux.HandleFunc("PUT /api/v1/wiki/pages/{pageId}", s.auth(s.handleUpdateWikiPage))
}

func (s *Server) handleListWikiSpaces(w http.ResponseWriter, r *http.Request) {
	connID := strings.TrimSpace(r.URL.Query().Get("connection_id"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	spaces, err := s.svc.ListWikiSpaces(r.Context(), connID, limit)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"spaces": spaces})
}

func (s *Server) handleSearchWikiPages(w http.ResponseWriter, r *http.Request) {
	connID := strings.TrimSpace(r.URL.Query().Get("connection_id"))
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	spaceKey := strings.TrimSpace(r.URL.Query().Get("space_key"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	hits, err := s.svc.SearchWikiPages(r.Context(), connID, q, spaceKey, limit)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pages": hits})
}

// handleGetWikiPage 按路径参数 pageId、查询参数 page_id 或完整页面 URL 依次回退解析并读取远端 Wiki 页面。
func (s *Server) handleGetWikiPage(w http.ResponseWriter, r *http.Request) {
	connID := strings.TrimSpace(r.URL.Query().Get("connection_id"))
	pageRef := strings.TrimSpace(r.PathValue("pageId"))
	if pageRef == "" {
		pageRef = strings.TrimSpace(r.URL.Query().Get("page_id"))
	}
	if pageRef == "" {
		pageRef = strings.TrimSpace(r.URL.Query().Get("url"))
	}
	page, err := s.svc.GetWikiPage(r.Context(), connID, pageRef)
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleCreateWikiPage(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ConnectionID  string `json:"connection_id"`
		SpaceKey      string `json:"space_key"`
		ParentPageID  string `json:"parent_page_id"`
		Title         string `json:"title"`
		Content       string `json:"content"`
		ContentFormat string `json:"content_format"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	page, err := s.svc.CreateWikiPage(r.Context(), body.ConnectionID, components.WikiCreatePageInput{
		SpaceKey:      body.SpaceKey,
		ParentPageID:  body.ParentPageID,
		Title:         body.Title,
		Content:       body.Content,
		ContentFormat: body.ContentFormat,
	})
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, page)
}

func (s *Server) handleUpdateWikiPage(w http.ResponseWriter, r *http.Request) {
	pageID := strings.TrimSpace(r.PathValue("pageId"))
	var body struct {
		ConnectionID         string `json:"connection_id"`
		Title                string `json:"title"`
		Content              string `json:"content"`
		ContentFormat        string `json:"content_format"`
		ExpectedVersion      int    `json:"expected_version"`
		VersionMessage       string `json:"version_message"`
		ForceOverwriteMacros bool   `json:"force_overwrite_macros"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	page, err := s.svc.UpdateWikiPage(r.Context(), body.ConnectionID, components.WikiUpdatePageInput{
		PageID:               pageID,
		Title:                body.Title,
		Content:              body.Content,
		ContentFormat:        body.ContentFormat,
		ExpectedVersion:      body.ExpectedVersion,
		VersionMessage:       body.VersionMessage,
		ForceOverwriteMacros: body.ForceOverwriteMacros,
	})
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}
