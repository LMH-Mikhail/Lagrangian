package httpapi_test

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGzipMiddlewareCompressesJSONAndSkipsMCPAndPlain(t *testing.T) {
	srv, _, token := setupAuthedPhase3Server(t)

	// Seed a task so GET /api/v1/tasks/{id} returns substantial JSON.
	createRR := doAuthedJSON(t, srv, token, http.MethodPost, "/api/v1/tasks", map[string]any{
		"title":       "Gzip Compression Test Task",
		"description": strings.Repeat("compressible-payload-segment-", 80),
	})
	if createRR.Code != http.StatusCreated {
		t.Fatalf("create task failed: status=%d body=%s", createRR.Code, createRR.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(createRR.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created task: %v", err)
	}

	// 1. With Accept-Encoding: gzip -> response must be gzip-compressed and smaller than plain JSON.
	gzReq := httptest.NewRequest(http.MethodGet, "/api/v1/tasks/"+created.ID, nil)
	gzReq.Header.Set("Authorization", "Bearer "+token)
	gzReq.Header.Set("Accept-Encoding", "gzip")
	gzRR := httptest.NewRecorder()
	srv.ServeHTTP(gzRR, gzReq)

	if gzRR.Code != http.StatusOK {
		t.Fatalf("gzip task detail status=%d", gzRR.Code)
	}
	if got := gzRR.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("expected Content-Encoding=gzip, got %q", got)
	}
	compressedLen := gzRR.Body.Len()
	gr, err := gzip.NewReader(gzRR.Body)
	if err != nil {
		t.Fatalf("open gzip reader: %v", err)
	}
	plainFromGz, err := io.ReadAll(gr)
	_ = gr.Close()
	if err != nil {
		t.Fatalf("read gzip body: %v", err)
	}

	// 2. Without Accept-Encoding -> uncompressed plain JSON identical to decompressed body.
	rawReq := httptest.NewRequest(http.MethodGet, "/api/v1/tasks/"+created.ID, nil)
	rawReq.Header.Set("Authorization", "Bearer "+token)
	rawRR := httptest.NewRecorder()
	srv.ServeHTTP(rawRR, rawReq)

	if rawRR.Code != http.StatusOK {
		t.Fatalf("plain task detail status=%d", rawRR.Code)
	}
	if got := rawRR.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("expected empty Content-Encoding, got %q", got)
	}
	if string(plainFromGz) != rawRR.Body.String() {
		t.Fatalf("decompressed gzip payload mismatch")
	}
	if compressedLen >= rawRR.Body.Len() {
		t.Fatalf("expected compressed size (%d) < plain size (%d)", compressedLen, rawRR.Body.Len())
	}

	// 3. MCP path with gzip header must remain uncompressed (preserves SSE/Flusher).
	mcpReq := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	mcpReq.Header.Set("Authorization", "Bearer "+token)
	mcpReq.Header.Set("Accept-Encoding", "gzip")
	mcpRR := httptest.NewRecorder()
	srv.ServeHTTP(mcpRR, mcpReq)
	if got := mcpRR.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("expected /mcp to bypass gzip, got Content-Encoding=%q", got)
	}
}
