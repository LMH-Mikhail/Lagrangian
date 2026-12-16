package codex

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components/agentsource"
)

func TestScanThreadsMergesSegmentsAndSkipsOversizedLines(t *testing.T) {
	dir := t.TempDir()
	seg1Dir := filepath.Join(dir, "sessions", "2026", "11", "17")
	seg2Dir := filepath.Join(dir, "sessions", "2026", "12", "16")
	if err := os.MkdirAll(seg1Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(seg2Dir, 0o755); err != nil {
		t.Fatal(err)
	}

	threadID := "01a16160-ee19-7452-b839-70c99e155cc2"
	seg1 := filepath.Join(seg1Dir, "rollout-2026-11-17T11-28-25-"+threadID+"_01a1e78c-78c1-70c1-b28f-ad4a787810d2.jsonl")
	seg2 := filepath.Join(seg2Dir, "rollout-2026-12-16T11-17-28-"+threadID+"_01a27cda-df31-74c3-9c5b-52f79b364d51.jsonl")

	seg1Body := strings.Join([]string{
		`{"timestamp":"2026-11-17T03:28:25Z","type":"session_meta","payload":{"id":"` + threadID + `","cwd":"/tmp/demo-repo"}}`,
		`{"timestamp":"2026-11-17T03:29:00Z","type":"response_item","payload":{"type":"message","role":"user","content":"initial task request"}}`,
		`{"timestamp":"2026-11-17T03:30:00Z","type":"response_item","payload":{"type":"message","role":"assistant","content":"initial response"}}`,
	}, "\n") + "\n"

	// Include an oversized (>8MB) compacted line in segment 2 to verify bounded reading skips it and continues.
	hugeLine := `{"timestamp":"2026-12-16T04:00:00Z","type":"compacted","payload":{"blob":"` + strings.Repeat("x", 9*1024*1024) + `"}}`
	seg2Body := strings.Join([]string{
		`{"timestamp":"2026-12-16T03:17:28Z","type":"session_meta","payload":{"id":"` + threadID + `","cwd":"/tmp/demo-repo"}}`,
		`{"timestamp":"2026-12-16T03:18:00Z","type":"response_item","payload":{"type":"message","role":"user","content":"follow-up request on dec 16"}}`,
		hugeLine,
		`{"timestamp":"2026-12-16T07:29:43Z","type":"event_msg","payload":{"type":"task_complete","last_agent_message":"final verified conclusion after huge line"}}`,
	}, "\n") + "\n"

	if err := os.WriteFile(seg1, []byte(seg1Body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(seg2, []byte(seg2Body), 0o644); err != nil {
		t.Fatal(err)
	}
	oldMod := time.Date(2026, 11, 17, 3, 30, 0, 0, time.UTC)
	newMod := time.Date(2026, 12, 16, 7, 30, 0, 0, time.UTC)
	_ = os.Chtimes(seg1, oldMod, oldMod)
	_ = os.Chtimes(seg2, newMod, newMod)

	threads, err := ScanThreads(context.Background(), agentsource.ScanOptions{
		BaseDir:    dir,
		MaxThreads: 10,
	})
	if err != nil {
		t.Fatalf("ScanThreads: %v", err)
	}
	if len(threads) != 1 {
		t.Fatalf("expected 1 merged thread, got %d", len(threads))
	}
	th := threads[0]
	if th.ExternalID != threadID {
		t.Fatalf("unexpected external_id: %s", th.ExternalID)
	}
	if th.StartedAt.Format("2006-01-02") != "2026-11-17" {
		t.Fatalf("expected started_at from older segment 2026-11-17, got %s", th.StartedAt)
	}
	if th.UpdatedAt.Format("2006-01-02") != "2026-12-16" {
		t.Fatalf("expected updated_at from newer segment 2026-12-16, got %s", th.UpdatedAt)
	}
	if len(th.Messages) != 4 {
		t.Fatalf("expected 4 merged messages across both segments, got %d: %+v", len(th.Messages), th.Messages)
	}
	if !strings.Contains(th.Messages[len(th.Messages)-1].Content, "final verified conclusion after huge line") {
		t.Fatalf("expected final message after oversized line to be preserved, got %q", th.Messages[len(th.Messages)-1].Content)
	}
}
