package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
)

func TestWatcherReloadsAndKeepsOldOnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	write := func(s string, mtime time.Time) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	base := time.Now().Add(-time.Hour)
	write(`{"mcpServers": {"a": {"command": "x"}}}`, base)

	clk := clock.NewFake(time.Unix(0, 0))
	w := NewWatcher(t.Context(), path, env(nil), clk)
	changes := make(chan *Config, 1)
	errs := make(chan error, 1)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- w.Run(ctx,
			func(_ context.Context, c *Config) { changes <- c },
			func(_ context.Context, err error) { errs <- err })
	}()
	tick := func() {
		t.Helper()
		if !clk.WaitForTimers(1, 5*time.Second) {
			t.Fatal("watcher timer not armed")
		}
		clk.Advance(PollInterval)
	}

	// Same content with a new mtime: no change.
	write(`{"mcpServers": {"a": {"command": "x"}}}`, base.Add(time.Second))
	tick()
	// Invalid JSON: error, old config stays.
	write(`{`, base.Add(2*time.Second))
	tick()
	select {
	case err := <-errs:
		if err == nil {
			t.Error("onError got nil")
		}
	case c := <-changes:
		t.Fatalf("onChange called with %v for unchanged or invalid content", c.Names())
	case <-time.After(5 * time.Second):
		t.Fatal("no error reported for invalid JSON")
	}
	// Valid change.
	write(`{"mcpServers": {"a": {"command": "x"}, "b": {"command": "y"}}}`, base.Add(3*time.Second))
	tick()
	select {
	case c := <-changes:
		if len(c.Servers) != 2 {
			t.Errorf("reloaded config has %d servers, want 2", len(c.Servers))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("change not detected")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Run() = %v, want context.Canceled", err)
	}
}

func TestLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	if _, err := Load(t.Context(), path, env(nil)); err == nil {
		t.Error("Load(missing file) error = nil, want error")
	}
	if err := os.WriteFile(path, []byte(`{"mcpServers": {}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(t.Context(), path, env(nil)); err != nil {
		t.Errorf("Load() error = %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Load(ctx, path, env(nil)); err == nil {
		t.Error("Load(cancelled ctx) error = nil, want error")
	}
}
