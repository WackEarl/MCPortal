package supervisor

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
	"github.com/WackEarl/mcportal/internal/upstream"
)

func TestInfoShowsTheMemoryOfARunningStdioServer(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("memory is read from /proc")
	}
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return fakemcp.NewServer() }, nil))
	t.Cleanup(ts.Close)
	cmd, args := fakemcp.StdioCommand()
	js, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"local":  map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv()},
		"remote": map[string]any{"url": ts.URL},
	}})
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

	if info, _ := sv.Info("local"); info.MemoryBytes != nil {
		t.Errorf("memory of a sleeping server = %d, want none", *info.MemoryBytes)
	}
	if err := sv.Wake(t.Context(), "local"); err != nil {
		t.Fatal(err)
	}
	info, _ := sv.Info("local")
	if info.MemoryBytes == nil || *info.MemoryBytes <= 0 {
		t.Fatalf("memory of a running stdio server = %v, want a positive size", info.MemoryBytes)
	}
	if _, err := sv.Call(t.Context(), "remote", "echo", map[string]any{"text": "x"}); err != nil {
		t.Fatal(err)
	}
	if info, _ := sv.Info("remote"); info.MemoryBytes != nil {
		t.Errorf("memory of an HTTP server = %d, want none", *info.MemoryBytes)
	}
	found := false
	for _, i := range sv.List() {
		if i.Name == "local" && i.MemoryBytes != nil {
			found = true
		}
	}
	if !found {
		t.Error("List() does not show the memory of the running stdio server")
	}
	if err := sv.Sleep(t.Context(), "local"); err != nil {
		t.Fatal(err)
	}
	if info, _ := sv.Info("local"); info.MemoryBytes != nil {
		t.Errorf("memory after Sleep = %d, want none", *info.MemoryBytes)
	}
}
