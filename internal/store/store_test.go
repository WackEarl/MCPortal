package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func openTest(t *testing.T) (*Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s, dir
}

func TestOpenWALAndPermissions(t *testing.T) {
	s, dir := openTest(t)
	mode, err := s.JournalMode(t.Context())
	if err != nil || mode != "wal" {
		t.Errorf("JournalMode() = %q, %v, want wal", mode, err)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o700 {
		t.Errorf("data dir mode = %o, want 700", got)
	}
	fi, err = os.Stat(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Errorf("db file mode = %o, want 600", got)
	}
}

func TestMigrationsAreIdempotent(t *testing.T) {
	s, dir := openTest(t)
	v1, err := s.SchemaVersion(t.Context())
	if err != nil || v1 < 1 {
		t.Fatalf("SchemaVersion() = %d, %v, want >= 1", v1, err)
	}
	s.Close()
	s2, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("second Open() error = %v", err)
	}
	defer s2.Close()
	v2, err := s2.SchemaVersion(t.Context())
	if err != nil || v2 != v1 {
		t.Errorf("SchemaVersion() after reopen = %d, %v, want %d", v2, err, v1)
	}
}

func TestSnapshots(t *testing.T) {
	s, _ := openTest(t)
	ctx := t.Context()
	if _, err := s.LoadSnapshot(ctx, "a", "h1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("LoadSnapshot(missing) error = %v, want ErrNotFound", err)
	}
	now := time.Unix(1700000000, 0)
	if err := s.SaveSnapshot(ctx, Snapshot{Server: "a", StartHash: "h1", Tools: []byte(`[1]`), UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveSnapshot(ctx, Snapshot{Server: "a", StartHash: "h1", Tools: []byte(`[2]`), UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadSnapshot(ctx, "a", "h1")
	if err != nil || string(got.Tools) != `[2]` || !got.UpdatedAt.Equal(now) {
		t.Errorf("LoadSnapshot() = %+v, %v, want the replaced snapshot", got, err)
	}
	if _, err := s.LoadSnapshot(ctx, "a", "other"); !errors.Is(err, ErrNotFound) {
		t.Errorf("LoadSnapshot(other hash) error = %v, want ErrNotFound", err)
	}
}

func TestCancelledContext(t *testing.T) {
	s, _ := openTest(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.SaveSnapshot(ctx, Snapshot{Server: "a"}); err == nil {
		t.Error("SaveSnapshot(cancelled ctx) error = nil, want error")
	}
	if _, err := Open(ctx, t.TempDir()); err == nil {
		t.Error("Open(cancelled ctx) error = nil, want error")
	}
}
