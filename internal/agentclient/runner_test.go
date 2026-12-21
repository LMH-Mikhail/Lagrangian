package agentclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

func TestBuildInitialSourcesSeparateConfig(t *testing.T) {
	f := false
	tr := true

	// 1. --sources codex only registers Codex with its own name/dir/redact/max
	srcs := BuildInitialSources(Config{
		WorkstationID:   "ws:dev",
		SelectedDrivers: []string{"codex"},
		EnableCodex:     true,
		CodexName:       "Work Codex",
		CodexDir:        "/custom/codex",
		CodexRedact:     &f,
		CodexMaxThreads: 25,
		EnableAnti:      true,
	})
	if len(srcs) != 1 || srcs[0].Driver != "codex" || srcs[0].Name != "Work Codex" || srcs[0].BaseDir != "/custom/codex" || srcs[0].RedactSecrets || srcs[0].MaxThreads != 25 {
		t.Fatalf("unexpected codex-only sources: %+v", srcs)
	}

	// 2. Default (both drivers) respects separate per-driver settings
	both := BuildInitialSources(Config{
		WorkstationID:        "ws:dev",
		EnableCodex:          true,
		CodexName:            "My Codex",
		CodexMaxThreads:      40,
		EnableAnti:           false,
		AntigravityName:      "My AG",
		AntigravityDir:       "/custom/ag",
		AntigravityRedact:    &tr,
		AntigravityMaxThread: 15,
	})
	if len(both) != 2 {
		t.Fatalf("expected 2 sources, got %d", len(both))
	}
	if both[0].Driver != "codex" || !both[0].Enabled || both[0].MaxThreads != 40 {
		t.Fatalf("unexpected codex config: %+v", both[0])
	}
	if both[1].Driver != "antigravity" || both[1].Enabled || both[1].BaseDir != "/custom/ag" || both[1].MaxThreads != 15 {
		t.Fatalf("unexpected antigravity config: %+v", both[1])
	}
}

func TestSyncOnceWithStateSkipsUnchangedThreads(t *testing.T) {
	codexDir := t.TempDir()
	sessionsDir := filepath.Join(codexDir, "sessions", "2026", "12", "21")
	if err := os.MkdirAll(sessionsDir, 0o755); err != nil {
		t.Fatalf("mkdir sessions: %v", err)
	}
	sessionFile := filepath.Join(sessionsDir, "rollout-test-1.jsonl")
	initialJSONL := `{"timestamp":"2026-12-21T06:00:00Z","type":"session_meta","payload":{"id":"sess-1","cwd":"/tmp/demo"}}
{"timestamp":"2026-12-21T06:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Implement feature X"}]}}
{"timestamp":"2026-12-21T06:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Feature X done."}]}}
`
	if err := os.WriteFile(sessionFile, []byte(initialJSONL), 0o644); err != nil {
		t.Fatalf("write session file: %v", err)
	}

	var pushedCounts []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/workstations/ws:test/sources":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/workstations/ws:test/workspace-config":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/workstations/sync":
			var p domain.WorkstationSyncPayload
			if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			pushedCounts = append(pushedCounts, len(p.Threads))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(domain.WorkstationSyncResult{
				Workstation:   p.Workstation,
				ThreadsSynced: len(p.Threads),
				SyncedAt:      time.Now().UTC(),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := Config{
		ServerURL:       srv.URL,
		WorkstationID:   "ws:test",
		Name:            "test",
		SelectedDrivers: []string{"codex"},
		EnableCodex:     true,
		CodexDir:        codexDir,
		MaxThreads:      10,
	}
	state := NewSyncState()

	// 1st sync: pushes the scanned thread.
	d1, _, err := SyncOnceWithState(context.Background(), cfg, srv.Client(), state)
	if err != nil {
		t.Fatalf("sync 1 failed: %v", err)
	}
	if d1.Result.ThreadsSynced != 1 || d1.ThreadsSkippedUnchanged != 0 {
		t.Fatalf("sync 1 unexpected counts: synced=%d skipped=%d", d1.Result.ThreadsSynced, d1.ThreadsSkippedUnchanged)
	}

	// 2nd sync (unchanged): sends lightweight heartbeat with 0 threads.
	d2, _, err := SyncOnceWithState(context.Background(), cfg, srv.Client(), state)
	if err != nil {
		t.Fatalf("sync 2 failed: %v", err)
	}
	if d2.Result.ThreadsSynced != 0 || d2.ThreadsSkippedUnchanged != 1 {
		t.Fatalf("sync 2 expected 0 synced / 1 skipped, got synced=%d skipped=%d", d2.Result.ThreadsSynced, d2.ThreadsSkippedUnchanged)
	}

	// 3rd sync after appending a message: detects change and pushes 1 thread.
	updatedJSONL := initialJSONL + `{"timestamp":"2026-12-21T06:01:00Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Add unit test"}]}}
`
	if err := os.WriteFile(sessionFile, []byte(updatedJSONL), 0o644); err != nil {
		t.Fatalf("update session file: %v", err)
	}
	d3, _, err := SyncOnceWithState(context.Background(), cfg, srv.Client(), state)
	if err != nil {
		t.Fatalf("sync 3 failed: %v", err)
	}
	if d3.Result.ThreadsSynced != 1 || d3.ThreadsSkippedUnchanged != 0 {
		t.Fatalf("sync 3 expected 1 synced / 0 skipped, got synced=%d skipped=%d", d3.Result.ThreadsSynced, d3.ThreadsSkippedUnchanged)
	}

	if len(pushedCounts) != 3 || pushedCounts[0] != 1 || pushedCounts[1] != 0 || pushedCounts[2] != 1 {
		t.Fatalf("unexpected pushed batch counts: %v", pushedCounts)
	}
}
