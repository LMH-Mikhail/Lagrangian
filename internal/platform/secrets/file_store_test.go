package secrets

import (
	"errors"
	"testing"
)

func TestFileStoreRoundTrip(t *testing.T) {
	store, err := NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if _, err := store.Get("missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	if err := store.Set("api.token", "super-secret-value-123"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, err := store.Get("api.token")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got != "super-secret-value-123" {
		t.Fatalf("got %q, want %q", got, "super-secret-value-123")
	}
	if err := store.Delete("api.token"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := store.Get("api.token"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestOpenAutoDetectsExistingFileVault(t *testing.T) {
	dir := t.TempDir()
	fs, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := fs.Set("server.api_token", "Orbit@2026#Dev"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	opened, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	got, err := opened.Get("server.api_token")
	if err != nil || got != "Orbit@2026#Dev" {
		t.Fatalf("Open did not read existing file vault: got=%q err=%v", got, err)
	}
}
