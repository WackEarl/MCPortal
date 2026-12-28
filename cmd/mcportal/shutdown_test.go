package main

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/approk"
	"github.com/WackEarl/mcportal/internal/events"
	"github.com/WackEarl/mcportal/internal/testutil/approkfake"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

// hangingServer is an HTTP server that never answers. hit is closed by its
// first request to path (any path if it is empty).
func hangingServer(t *testing.T, path string) (url string, hit <-chan struct{}) {
	t.Helper()
	first, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if path == "" || r.URL.Path == path {
			once.Do(func() { close(first) })
		}
		<-release
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	return srv.URL, first
}

func waitHit(t *testing.T, what string, hit <-chan struct{}) {
	t.Helper()
	select {
	case <-hit:
	case <-time.After(15 * time.Second):
		t.Fatalf("%s got no request within 15 s", what)
	}
}

// TestShutdownBudget: everything that can hold a shutdown hangs at the same
// time: a call, a submission to approk, the receiver of an event and a
// connection to the metrics address. The process still ends with exit code 0 in
// under 8 s (waitExit).
func TestShutdownBudget(t *testing.T) {
	receiver, eventSent := hangingServer(t, "")
	approkURL, submitted := hangingServer(t, "/api/v1/actions/"+approk.DefaultAction+"/runs")
	exe, args := fakemcp.StdioCommand()
	server := func(extra map[string]any) map[string]any {
		s := map[string]any{"command": exe, "args": args, "env": fakemcp.StdioEnv()}
		for k, v := range extra {
			s[k] = v
		}
		return s
	}
	cfgJSON, _ := json.Marshal(map[string]any{
		"mcpServers": map[string]any{
			"s":    server(nil), // crashes, for the event
			"slow": server(nil),
			"mail": server(map[string]any{"unlock": map[string]any{"tools": []string{"send_*"}}}),
		},
		"events": map[string]any{"ops": map[string]any{
			"url": receiver, "secret": eventsSecret, "events": []string{events.ServerDown}, "timeoutSeconds": 30,
		}},
	})
	metricsAddr := freeAddr(t)
	cmd, base, _ := startServe(t, writeConfig(t, string(cfgJSON)),
		"MCPORTAL_APPROK_URL="+approkURL, "MCPORTAL_APPROK_TOKEN="+approkfake.Token,
		"MCPORTAL_METRICS_TOKEN=metrics-token-0123456789", "MCPORTAL_METRICS_LISTEN="+metricsAddr,
		// The race detector sleeps 1 s at the exit of a process by default.
		"GORACE=atexit_sleep_ms=0")

	callTool(t, connectHub(t, base), "crash")
	waitHit(t, "the event receiver", eventSent)
	hang := func(server, tool string, arguments map[string]any) {
		cs := connectHub(t, base)
		go func() {
			_, _ = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "call_tool", Arguments: map[string]any{"server": server, "tool": tool, "arguments": arguments}})
		}()
	}
	hang("mail", "send_mail", map[string]any{"to": "x"})
	waitHit(t, "approk", submitted)
	hang("slow", "slow", map[string]any{"ms": 120000})
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", metricsAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("GET /metrics HTTP/1.1\r\n")); err != nil { // and nothing more
		t.Fatal(err)
	}
	time.Sleep(time.Second) // the slow call is running in its child now

	start := time.Now()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitExit(t, cmd, start)
	waitLog(t, `"msg":"stopped"`)
}
