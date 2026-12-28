package hub

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// rejectingURL is an upstream that answers method with a JSON-RPC error.
func rejectingURL(t *testing.T, method, message string) string {
	t.Helper()
	s := fakemcp.NewServer()
	fakemcp.Reject(s, method, message)
	up := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, nil))
	t.Cleanup(up.Close)
	return up.URL
}

// The error texts for bots and the log are built without configured values.
func TestErrorTextOfRejectedRequests(t *testing.T) {
	const value = "configured-value-1"
	message := "rejected credential " + value
	cmd, args := fakemcp.StdioCommand()
	for _, method := range []string{"tools/call", "tools/list"} {
		env := fakemcp.StdioEnv()
		env["FAKE_REJECT"], env["API_TOKEN"] = method, value
		servers := map[string]map[string]any{
			"header": {"url": rejectingURL(t, method, message), "headers": map[string]string{"X-Key": value}},
			"query":  {"url": rejectingURL(t, method, message) + "/mcp?key=" + value + "&mode=full"},
			"env":    {"command": cmd, "args": args, "env": env},
		}
		for name, server := range servers {
			t.Run(name+" "+method, func(t *testing.T) {
				var logs syncBuffer
				e := newEnv(t, map[string]any{name: server, "@log": slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
				res := e.call("call_tool", map[string]any{"server": name, "tool": "echo", "arguments": map[string]any{"text": "hi"}})
				got := text(res)
				if !res.IsError || strings.Contains(got, value) {
					t.Errorf("call_tool = %q, want an error without the value", got)
				}
				if method == "tools/call" && (!strings.Contains(got, "code -32602") || !strings.Contains(got, "rejected credential [redacted]")) {
					t.Errorf("call_tool = %q, want the code and the cleaned message", got)
				}
				if method == "tools/list" && !strings.Contains(logs.String(), "[redacted]") {
					t.Errorf("log lacks the cleaned message:\n%s", logs.String())
				}
				if strings.Contains(logs.String(), value) {
					t.Errorf("log has the value:\n%s", logs.String())
				}
			})
		}
	}
}
