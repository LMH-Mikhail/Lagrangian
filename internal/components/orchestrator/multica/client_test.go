package multica

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components"
)

func TestClientTestConnectionAndSyncRuns(t *testing.T) {
	now := time.Now().UTC()
	started := now.Add(-30 * time.Minute).Format(time.RFC3339)
	completed := now.Add(-10 * time.Minute).Format(time.RFC3339)
	oldTime := now.AddDate(0, 0, -40).Format(time.RFC3339)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/me":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "user-1", "name": "Alice", "email": "alice@example.com",
			})
		case "/api/workspaces":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": "ws-1", "name": "Core", "slug": "core", "issue_prefix": "CORE"},
				{"id": "ws-2", "name": "Other", "slug": "other", "issue_prefix": "OTH"},
			})
		case "/api/agents":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": "agent-1", "name": "qa-runner"},
				{"id": "agent-2", "name": "nightly-bot"},
			})
		case "/api/projects":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"projects": []map[string]any{
					{"id": "proj-1", "name": "Release-1.0"},
				},
			})
		case "/api/issues":
			if r.URL.Query().Get("creator_id") == "user-1" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"issues": []map[string]any{
						{
							"id":              "iss-1",
							"identifier":      "CORE-101",
							"title":           "Nightly regression suite",
							"status":          "in_review",
							"parent_issue_id": "iss-parent",
							"project_id":      "proj-1",
							"creator_id":      "user-1",
							"updated_at":      completed,
						},
						{
							"id":         "iss-old",
							"identifier": "CORE-10",
							"title":      "Archived old run",
							"status":     "done",
							"creator_id": "user-1",
							"updated_at": oldTime,
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"issues": []any{}})
		case "/api/issues/iss-parent":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "iss-parent", "identifier": "CORE-100", "title": "Epic",
			})
		case "/api/issues/iss-1/task-runs":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":           "run-1",
					"issue_id":     "iss-1",
					"agent_id":     "agent-1",
					"status":       "completed",
					"started_at":   started,
					"completed_at": completed,
					"result":       map[string]any{"output": "All 12 checks passed."},
				},
				{
					"id":           "run-2",
					"issue_id":     "iss-1",
					"agent_id":     "agent-2",
					"status":       "failed",
					"started_at":   started,
					"completed_at": completed,
					"error":        "connection timeout",
				},
			})
		case "/api/issues/iss-1/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":          "c-1",
					"author_type": "agent",
					"content":     "Fallback comment conclusion",
					"created_at":  completed,
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := New(Config{
		ID:      "conn-1",
		Name:    "Local Multica",
		BaseURL: srv.URL,
		Secret:  "test-token",
	})

	ident, err := client.TestConnection(context.Background())
	if err != nil {
		t.Fatalf("TestConnection failed: %v", err)
	}
	if !strings.Contains(ident, "Alice") || !strings.Contains(ident, "Core") {
		t.Fatalf("unexpected identity: %q", ident)
	}

	runs, err := client.SyncRuns(context.Background(), components.ExternalRunSyncOptions{
		AppURL:          "http://app.example.test:3000",
		Workspaces:      []string{"Core"},
		SyncCreatedByMe: true,
		WindowDays:      14,
	})
	if err != nil {
		t.Fatalf("SyncRuns failed: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("expected 2 runs, got %d", len(runs))
	}
	if runs[0].ExternalKey != "CORE-101" || runs[0].ParentKey != "CORE-100" || runs[0].ProjectName != "Release-1.0" {
		t.Fatalf("unexpected run metadata: %+v", runs[0])
	}
	if runs[0].RunStatus != "succeeded" || runs[0].DurationSec != 1200 {
		t.Fatalf("unexpected run status/duration: %+v", runs[0])
	}
	if runs[0].ResultSummary != "All 12 checks passed." {
		t.Fatalf("unexpected result summary: %q", runs[0].ResultSummary)
	}
	if runs[0].WebURL != "http://app.example.test:3000/core/issues/iss-1" {
		t.Fatalf("unexpected web url: %q", runs[0].WebURL)
	}
	if runs[1].RunStatus != "failed" || runs[1].ErrorMessage != "connection timeout" || runs[1].ResultSummary != "Fallback comment conclusion" {
		t.Fatalf("unexpected fallback run: %+v", runs[1])
	}
}

func TestSyncRuns_PrefersLatestAgentCommentOverProgressStreamAndTakesOutputTail(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339)
	longPrefix := strings.Repeat("Step progress log line waiting for completion.\n", 80)
	finalTail := "FINAL_SUMMARY: 全部 2 条用例复测通过。"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u1", "name": "Tester"})
		case "/api/workspaces":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": "ws1", "name": "Core", "slug": "core"}})
		case "/api/agents":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": "ag1", "name": "auto-test"}})
		case "/api/projects":
			_ = json.NewEncoder(w).Encode([]map[string]any{})
		case "/api/issues":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issues": []map[string]any{
					{"id": "iss-stream", "identifier": "CORE-201", "title": "Progress stream issue", "status": "in_review", "creator_id": "u1", "updated_at": now},
					{"id": "iss-tail", "identifier": "CORE-202", "title": "Long output without comment", "status": "in_review", "creator_id": "u1", "updated_at": now},
				},
			})
		case "/api/issues/iss-stream/task-runs":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"id": "r-stream", "issue_id": "iss-stream", "agent_id": "ag1", "status": "completed",
				"started_at": now, "completed_at": now,
				"result": map[string]any{
					"output": "I have initialized the test run. Waiting for completion.\nProbing routes. Waiting for completion.",
				},
			}})
		case "/api/issues/iss-stream/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"id": "cm-final", "author_type": "agent", "created_at": now,
				"content": "专项复测完成：2 项全部通过，待人工验收。",
			}})
		case "/api/issues/iss-tail/task-runs":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"id": "r-tail", "issue_id": "iss-tail", "agent_id": "ag1", "status": "completed",
				"started_at": now, "completed_at": now,
				"result": map[string]any{"output": longPrefix + "\n" + finalTail},
			}})
		case "/api/issues/iss-tail/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := New(Config{ID: "c1", Name: "MC", BaseURL: srv.URL, Secret: "tok"})
	runs, err := client.SyncRuns(context.Background(), components.ExternalRunSyncOptions{
		Workspaces: []string{"Core"}, SyncCreatedByMe: true, WindowDays: 7,
	})
	if err != nil {
		t.Fatalf("SyncRuns failed: %v", err)
	}
	byKey := map[string]components.ExternalRunRecord{}
	for _, r := range runs {
		byKey[r.ExternalKey] = r
	}
	if !strings.Contains(byKey["CORE-201"].ResultSummary, "专项复测完成") {
		t.Fatalf("expected latest agent comment preferred over progress stream, got %q", byKey["CORE-201"].ResultSummary)
	}
	if !strings.Contains(byKey["CORE-202"].ResultSummary, "FINAL_SUMMARY") {
		t.Fatalf("expected tail preserved for long raw output without comment, got %q", byKey["CORE-202"].ResultSummary)
	}
}
