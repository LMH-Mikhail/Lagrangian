package storage

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

func TestWALReadPoolAllowsConcurrentReadDuringWriteTx(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "test.sqlite"), filepath.Join(dir, "attachments"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	task, err := st.CreateTask(ctx, domain.Task{
		ID:        "task-wal-1",
		Title:     "WAL Concurrent Read",
		Status:    "in_progress",
		Priority:  "medium",
		CreatedAt: now,
		UpdatedAt: now,
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}

	// Hold an explicit write transaction on the single write connection.
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET description = 'in-flight' WHERE id = ?`, task.ID); err != nil {
		_ = tx.Rollback()
		t.Fatalf("update inside tx: %v", err)
	}

	// Concurrent read via readDB must complete immediately without blocking on write tx.
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	got, err := st.GetTask(readCtx, task.ID)
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("concurrent GetTask while write tx open failed: %v", err)
	}
	if got.ID != task.ID || got.Title != "WAL Concurrent Read" {
		_ = tx.Rollback()
		t.Fatalf("unexpected task from read pool: %+v", got)
	}

	if err := tx.Commit(); err != nil {
		t.Fatalf("commit tx: %v", err)
	}
}

func TestUpsertAgentThreadSkipsRewriteWhenUnchanged(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "test.sqlite"), filepath.Join(dir, "attachments"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := st.UpsertWorkstation(ctx, domain.WorkstationNode{
		ID:              "ws:test",
		Name:            "test-node",
		Mode:            "remote_push",
		LastHeartbeatAt: now,
		CreatedAt:       now,
	}); err != nil {
		t.Fatalf("upsert workstation: %v", err)
	}

	thread := domain.AgentThread{
		WorkstationID: "ws:test",
		Source:        "codex",
		ExternalID:    "ext-1",
		Title:         "Thread 1",
		Workspace:     "/repo",
		Summary:       "summary",
		MessageCount:  2,
		StartedAt:     now,
		UpdatedAt:     now,
		SyncedAt:      now,
	}
	ev := []domain.EvidenceItem{{ID: "ev-1", Kind: "summary", Title: "t", Snippet: "s", OccurredAt: now, CreatedAt: now}}
	msgs := []domain.AgentMessage{
		{ID: "msg-1", Seq: 1, Role: "user", Content: "hello", OccurredAt: now},
		{ID: "msg-2", Seq: 2, Role: "assistant", Content: "world", OccurredAt: now},
	}

	th1, evCnt1, skipped1, err := st.UpsertAgentThreadWithEvidence(ctx, thread, ev, msgs)
	if err != nil || skipped1 || evCnt1 != 1 {
		t.Fatalf("first upsert failed: ev=%d skipped=%v err=%v", evCnt1, skipped1, err)
	}

	// Second identical upsert with different transient message IDs must keep existing rows untouched.
	msgs2 := []domain.AgentMessage{
		{ID: "msg-new-1", Seq: 1, Role: "user", Content: "hello", OccurredAt: now},
		{ID: "msg-new-2", Seq: 2, Role: "assistant", Content: "world", OccurredAt: now},
	}
	thread.SyncedAt = now.Add(time.Minute)
	_, evCnt2, skipped2, err := st.UpsertAgentThreadWithEvidence(ctx, thread, ev, msgs2)
	if err != nil || skipped2 || evCnt2 != 1 {
		t.Fatalf("second upsert failed: ev=%d skipped=%v err=%v", evCnt2, skipped2, err)
	}

	var firstMsgID string
	if err := st.db.QueryRowContext(ctx, `SELECT id FROM agent_messages WHERE thread_id = ? AND seq = 1`, th1.ID).Scan(&firstMsgID); err != nil {
		t.Fatalf("query message id: %v", err)
	}
	if firstMsgID != "msg-1" {
		t.Fatalf("expected unchanged thread to keep existing message row msg-1, got %q", firstMsgID)
	}
}
