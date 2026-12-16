// Command dummymcp is the small MCP server of the end-to-end tests: a
// Streamable HTTP server with two tools and a control port with which a test
// can make it unavailable and count what reached it.
//
//   - echo {text}: returns text. MCPortal locks it (mcp.json), so every call
//     needs an approval.
//   - ping: returns "pong". It is open and read-only.
//
// Control port (never published to anything but the test runner):
//
//	POST /ctl/down   every request to the MCP port answers 503
//	POST /ctl/up     back to normal
//	GET  /ctl/stats  {"echo":N,"ping":N,"down":bool}, calls that reached the tools
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type echoArgs struct {
	Text string `json:"text" jsonschema:"the text to return"`
}

type noArgs struct{}

var (
	down      atomic.Bool
	echoCalls atomic.Int64
	pingCalls atomic.Int64
)

func text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

func newServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "e2e-dummy", Version: "1"}, nil)
	mcp.AddTool(s, &mcp.Tool{Name: "echo", Description: "Returns its text (locked in the e2e configuration)"},
		func(_ context.Context, _ *mcp.CallToolRequest, in echoArgs) (*mcp.CallToolResult, any, error) {
			echoCalls.Add(1)
			return text(in.Text), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "ping", Description: "Returns pong (open, read-only)",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(_ context.Context, _ *mcp.CallToolRequest, _ noArgs) (*mcp.CallToolResult, any, error) {
			pingCalls.Add(1)
			return text("pong"), nil, nil
		})
	return s
}

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	mcpAddr := env("DUMMY_MCP_ADDR", ":9000")
	ctlAddr := env("DUMMY_CTL_ADDR", ":9001")

	server := newServer()
	streamable := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	mcpMux := http.NewServeMux()
	mcpMux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "the dummy is down", http.StatusServiceUnavailable)
			return
		}
		streamable.ServeHTTP(w, r)
	})
	mcpMux.HandleFunc("/livez", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

	ctl := http.NewServeMux()
	ctl.HandleFunc("POST /ctl/down", func(w http.ResponseWriter, _ *http.Request) { down.Store(true); w.WriteHeader(http.StatusNoContent) })
	ctl.HandleFunc("POST /ctl/up", func(w http.ResponseWriter, _ *http.Request) { down.Store(false); w.WriteHeader(http.StatusNoContent) })
	ctl.HandleFunc("GET /ctl/stats", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"echo": echoCalls.Load(), "ping": pingCalls.Load(), "down": down.Load()})
	})

	servers := []*http.Server{
		{Addr: mcpAddr, Handler: mcpMux, ReadHeaderTimeout: 10 * time.Second},
		{Addr: ctlAddr, Handler: ctl, ReadHeaderTimeout: 10 * time.Second},
	}
	for _, s := range servers {
		go func() {
			log.Info("listening", "addr", s.Addr)
			if err := s.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("serve", "error", err)
				os.Exit(1)
			}
		}()
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, s := range servers {
		_ = s.Shutdown(ctx)
	}
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
