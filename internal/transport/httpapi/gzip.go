// gzip.go 实现面向大文本与 JSON 响应的自适应 Gzip 压缩中间件。
// 通过 sync.Pool 复用 gzip.Writer 降低高并发场景下的内存分配开销，并在延迟决策阶段自动跳过流式与二进制响应。
package httpapi

import (
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"sync"
)

var gzipWriterPool = sync.Pool{
	New: func() any {
		return gzip.NewWriter(io.Discard)
	},
}

// shouldAttemptGzip 在请求入口预判是否允许尝试 Gzip 压缩。
// 以下场景必须保持原样透传：HEAD、Range 分片请求、客户端未声明接受 gzip、
// SSE (text/event-stream) 流式推送、/mcp 与 /api/v1/mcp 网关端点以及附件/文件二进制下载路径。
func shouldAttemptGzip(r *http.Request) bool {
	if r.Method == http.MethodHead {
		return false
	}
	if r.Header.Get("Range") != "" {
		return false
	}
	if !strings.Contains(strings.ToLower(r.Header.Get("Accept-Encoding")), "gzip") {
		return false
	}
	if strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream") {
		return false
	}
	p := r.URL.Path
	if p == "/mcp" || p == "/api/v1/mcp" {
		return false
	}
	if strings.HasPrefix(p, "/api/v1/attachments/") || strings.HasSuffix(p, "/file") {
		return false
	}
	return true
}

// isCompressibleContentType 判定响应 MIME 类型是否适合 Gzip 压缩（仅放行文本、JSON、JS、XML 与 SVG，显式排除 SSE）。
func isCompressibleContentType(ct string) bool {
	ct = strings.ToLower(strings.TrimSpace(ct))
	if idx := strings.IndexByte(ct, ';'); idx >= 0 {
		ct = strings.TrimSpace(ct[:idx])
	}
	if ct == "" {
		return false
	}
	if ct == "text/event-stream" {
		return false
	}
	if strings.HasPrefix(ct, "text/") {
		return true
	}
	switch ct {
	case "application/json",
		"application/javascript",
		"application/x-javascript",
		"application/xml",
		"image/svg+xml":
		return true
	default:
		return false
	}
}

// gzipResponseWriter 包装底层 http.ResponseWriter，延迟到首个 Write/WriteHeader 时根据状态码与 Content-Type 决定是否启用压缩。
type gzipResponseWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	decided     bool
	compressing bool
	wroteHeader bool
}

// decide 执行一次性压缩决策：跳过无体响应与已编码响应，确认可压缩后清除原始 Content-Length 并设置 Content-Encoding 与 Vary。
func (w *gzipResponseWriter) decide(status int, sniff []byte) {
	if w.decided {
		return
	}
	w.decided = true

	// Never compress responses without body or already encoded.
	if status == http.StatusNoContent || status == http.StatusNotModified || (status >= 100 && status < 200) {
		return
	}
	h := w.Header()
	if h.Get("Content-Encoding") != "" {
		return
	}
	ct := h.Get("Content-Type")
	if ct == "" && len(sniff) > 0 {
		ct = http.DetectContentType(sniff)
		h.Set("Content-Type", ct)
	}
	if !isCompressibleContentType(ct) {
		return
	}

	h.Del("Content-Length")
	h.Set("Content-Encoding", "gzip")
	h.Add("Vary", "Accept-Encoding")
	gz := gzipWriterPool.Get().(*gzip.Writer)
	gz.Reset(w.ResponseWriter)
	w.gz = gz
	w.compressing = true
}

func (w *gzipResponseWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.decide(status, nil)
	w.ResponseWriter.WriteHeader(status)
}

func (w *gzipResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.wroteHeader = true
		w.decide(http.StatusOK, p)
		w.ResponseWriter.WriteHeader(http.StatusOK)
	}
	if w.compressing && w.gz != nil {
		return w.gz.Write(p)
	}
	return w.ResponseWriter.Write(p)
}

// Flush 透传流式刷新能力（兼容依赖 http.Flusher 的长连接/分块输出场景）。
func (w *gzipResponseWriter) Flush() {
	if w.compressing && w.gz != nil {
		_ = w.gz.Flush()
	}
	if fl, ok := w.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

// Unwrap 暴露底层 http.ResponseWriter 以兼容标准库 http.ResponseController。
func (w *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// Close 完成 Gzip 尾部校验帧刷写，并将 gzip.Writer 重置归还至对象池。
func (w *gzipResponseWriter) Close() {
	if w.gz != nil {
		_ = w.gz.Close()
		w.gz.Reset(io.Discard)
		gzipWriterPool.Put(w.gz)
		w.gz = nil
	}
}
