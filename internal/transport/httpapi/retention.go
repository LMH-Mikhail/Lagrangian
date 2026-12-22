// 文件职责：注册存储占用统计、Dry-Run 清理预览与手动执行清理的 HTTP REST 接口。
// 安全边界：全部路由受主 Bearer Token 鉴权中间件 s.auth 保护，禁止未鉴权或 MCP 令牌直接调用。
package httpapi

import "net/http"

func (s *Server) registerRetentionRoutes() {
	s.mux.HandleFunc("GET /api/v1/system/storage-stats", s.auth(s.handleStorageStats))
	s.mux.HandleFunc("POST /api/v1/system/cleanup/preview", s.auth(s.handlePreviewCleanup))
	s.mux.HandleFunc("POST /api/v1/system/cleanup/run", s.auth(s.handleRunCleanup))
}

func (s *Server) handleStorageStats(w http.ResponseWriter, r *http.Request) {
	stats, err := s.svc.GetStorageStats(r.Context())
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, stats)
}

func (s *Server) handlePreviewCleanup(w http.ResponseWriter, r *http.Request) {
	report, err := s.svc.PreviewRetentionCleanup(r.Context())
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleRunCleanup(w http.ResponseWriter, r *http.Request) {
	report, err := s.svc.RunRetentionCleanup(r.Context(), "manual")
	if err != nil {
		handleServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}
