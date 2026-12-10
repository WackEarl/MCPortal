package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
	"github.com/WackEarl/mcportal/internal/upstream"
)

func TestMain(m *testing.M) {
	fakemcp.MaybeRunStdio(context.Background())
	os.Exit(m.Run())
}

// TestRealTransports runs the supervisor against a real stdio child (the
// re-executed test binary) and a real Streamable HTTP server.
func TestRealTransports(t *testing.T) {
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return fakemcp.NewServer() }, nil))
	t.Cleanup(ts.Close)
	cmd, args := fakemcp.StdioCommand()
	servers := map[string]any{
		"local":  map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv()},
		"remote": map[string]any{"url": ts.URL},
	}
	js, _ := json.Marshal(map[string]any{"mcpServers": servers})
	cfg, err := config.Parse(js, os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	sv := New(Options{Connector: Upstream(upstream.NewConnector(upstream.Options{Grace: time.Second}))})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- sv.Run(ctx, cfg) }()
	t.Cleanup(func() { cancel(); <-done })
	if err := sv.WaitReady(t.Context()); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"local", "remote"} {
		res, err := sv.Call(t.Context(), name, "echo", map[string]any{"text": name})
		if err != nil {
			t.Fatalf("Call(%s, echo) error = %v", name, err)
		}
		if got := res.Content[0].(*mcp.TextContent).Text; got != name {
			t.Errorf("Call(%s, echo) = %q", name, got)
		}
	}
	tools, err := sv.Tools(t.Context(), "local")
	if err != nil || len(tools) < 5 {
		t.Errorf("Tools(local) = %d tools, %v", len(tools), err)
	}

	// Crash: down, and the next call starts a new child.
	if _, err := sv.Call(t.Context(), "local", "crash", nil); !errors.Is(err, ErrCallInterrupted) {
		t.Errorf("Call(crash) error = %v, want ErrCallInterrupted", err)
	}
	if _, err := sv.Call(t.Context(), "local", "echo", map[string]any{"text": "again"}); err != nil {
		t.Errorf("Call() after crash error = %v", err)
	}
	if err := sv.Sleep(t.Context(), "local"); err != nil {
		t.Fatal(err)
	}
	if info, _ := sv.Info("local"); info.Status != StatusSleeping {
		t.Errorf("status after Sleep = %q, want sleeping", info.Status)
	}
	if err := sv.Wake(t.Context(), "local"); err != nil {
		t.Errorf("Wake() error = %v", err)
	}
	if info, _ := sv.Info("local"); info.Status != StatusUp {
		t.Errorf("status after Wake = %q, want up", info.Status)
	}
}
