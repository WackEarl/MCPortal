package supervisor

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
	"github.com/WackEarl/mcportal/internal/upstream"
)

func TestLargeResultIsNotRepeated(t *testing.T) {
	calls := filepath.Join(t.TempDir(), "calls")
	cmd, args := fakemcp.StdioCommand()
	env := fakemcp.StdioEnv()
	maps.Copy(env, map[string]string{fakemcp.EnvBlob: "1", fakemcp.EnvCallLog: calls})
	sv := New(Options{Connector: Upstream(upstream.NewConnector(upstream.Options{Grace: time.Second}))})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	cfg := &config.Config{Servers: map[string]*config.Server{
		"big": {Name: "big", Kind: config.KindStdio, Command: cmd, Args: args, Env: env},
	}}
	go func() { done <- sv.Run(ctx, cfg) }()
	t.Cleanup(func() { cancel(); <-done })
	if err := sv.WaitReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	sent := func() int {
		b, err := os.ReadFile(calls)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(b), "\n")
	}

	_, err := sv.Call(t.Context(), "big", "blob", map[string]any{"line": 16<<20 + 1})
	if !errors.Is(err, ErrCallInterrupted) || !errors.Is(err, upstream.ErrResultTooLarge) {
		t.Fatalf("Call() error = %v, want ErrCallInterrupted and ErrResultTooLarge", err)
	}
	if n := sent(); n != 1 {
		t.Errorf("the server got %d calls, want 1", n)
	}
	// The server starts again for the next call.
	if _, err := sv.Call(t.Context(), "big", "blob", map[string]any{"bytes": 10}); err != nil {
		t.Fatalf("next Call() error = %v", err)
	}
	// Any other broken connection is still repeated once for a read-only tool.
	before := sent()
	_, err = sv.Call(t.Context(), "big", "blob", map[string]any{"exit": true})
	if !errors.Is(err, ErrCallInterrupted) || errors.Is(err, upstream.ErrResultTooLarge) {
		t.Fatalf("Call(exit) error = %v, want a plain ErrCallInterrupted", err)
	}
	if n := sent() - before; n != 2 {
		t.Errorf("the server got %d calls, want 2", n)
	}
}
