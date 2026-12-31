package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
)

func openTest(t *testing.T) (*Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(t.Context(), dir, nil)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s, dir
}

// A consumed single-call grant must survive power loss, so every commit has to
// be synced to disk (FULL = 2); in WAL mode NORMAL (1) does not sync the commit.
func TestSynchronousIsFull(t *testing.T) {
	s, _ := openTest(t)
	level, err := s.Synchronous(t.Context())
	if err != nil || level != 2 {
		t.Errorf("Synchronous() = %d, %v, want 2 (FULL)", level, err)
	}
	mode, err := s.JournalMode(t.Context())
	if err != nil || mode != "wal" {
		t.Errorf("JournalMode() = %q, %v, want wal", mode, err)
	}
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
	v1, err := schemaVersion(t.Context(), s)
	if err != nil || v1 < 1 {
		t.Fatalf("schemaVersion() = %d, %v, want >= 1", v1, err)
	}
	s.Close()
	s2, err := Open(t.Context(), dir, nil)
	if err != nil {
		t.Fatalf("second Open() error = %v", err)
	}
	defer s2.Close()
	v2, err := schemaVersion(t.Context(), s2)
	if err != nil || v2 != v1 {
		t.Errorf("schemaVersion() after reopen = %d, %v, want %d", v2, err, v1)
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
	if _, err := Open(ctx, t.TempDir(), nil); err == nil {
		t.Error("Open(cancelled ctx) error = nil, want error")
	}
}

func TestMigrationsUseInjectedClock(t *testing.T) {
	at := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "data"), clock.NewFake(at))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var applied int64
	if err := s.db.QueryRowContext(t.Context(), "SELECT MIN(applied_at) FROM schema_migrations").Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if applied != at.Unix() {
		t.Errorf("applied_at = %v, want the injected clock's %v", time.Unix(applied, 0).UTC(), at)
	}
}

func TestPing(t *testing.T) {
	s, _ := openTest(t)
	if err := s.Ping(t.Context()); err != nil {
		t.Errorf("Ping() error = %v", err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.Ping(cancelled); err == nil {
		t.Error("Ping(cancelled ctx) error = nil, want error")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Ping(t.Context()); err == nil {
		t.Error("Ping() on a closed store error = nil, want error")
	}
}

// schemaVersion returns the highest applied migration.
func schemaVersion(ctx context.Context, s *Store) (int, error) {
	var v int
	err := s.db.QueryRowContext(ctx, "SELECT MAX(version) FROM schema_migrations").Scan(&v)
	return v, err
}
