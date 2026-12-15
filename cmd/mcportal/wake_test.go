package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

// wakeFixture is a Docker socket proxy with one container "browser" and
// the MCP server inside it, which only answers while the container runs.
type wakeFixture struct {
	mu      sync.Mutex
	running bool
	ops     []string
}

func (f *wakeFixture) isRunning() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running
}

func (f *wakeFixture) log() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.ops, ", ")
}

func (f *wakeFixture) proxy(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method + " " + r.URL.Path {
	case "GET /containers/browser/json":
		_ = json.NewEncoder(w).Encode(map[string]any{"State": map[string]any{"Running": f.running}})
	case "POST /containers/browser/start":
		f.running = true
		f.ops = append(f.ops, "start")
		w.WriteHeader(http.StatusNoContent)
	case "POST /containers/browser/stop":
		f.running = false
		f.ops = append(f.ops, "stop")
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, `{"message":"forbidden"}`, http.StatusForbidden)
	}
}

func TestContainerWakeThroughServe(t *testing.T) {
	f := &wakeFixture{}
	proxy := httptest.NewServer(http.HandlerFunc(f.proxy))
	defer proxy.Close()
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return fakemcp.NewServer() }, nil)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !f.isRunning() {
			http.Error(w, "container stopped", http.StatusServiceUnavailable)
			return
		}
		mcpHandler.ServeHTTP(w, r)
	}))
	defer upstream.Close()

	cfgJSON, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"browser": map[string]any{"url": upstream.URL + "/mcp", "wake": map[string]any{"containers": []string{"browser"}, "readyTimeoutSeconds": 20}},
	}})
	_, base, _ := startServe(t, writeConfig(t, string(cfgJSON)), "MCPORTAL_DOCKER_URL="+proxy.URL+"/")
	cs := connectHub(t, base)
	call := func(tool string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		return res
	}
	// Nothing runs before the first use.
	time.Sleep(100 * time.Millisecond)
	if got := f.log(); got != "" {
		t.Fatalf("container operations before the first call = %q", got)
	}
	if res := call("wake_server", map[string]any{"server": "browser"}); res.IsError {
		t.Fatalf("wake_server failed: %+v", res.Content)
	}
	res := call("call_tool", map[string]any{"server": "browser", "tool": "echo", "arguments": map[string]any{"text": "hello"}})
	if res.IsError || len(res.Content) != 1 {
		t.Fatalf("call_tool failed: %+v", res.Content)
	}
	if tc, ok := res.Content[0].(*mcp.TextContent); !ok || tc.Text != "hello" {
		t.Fatalf("call_tool = %+v, want hello", res.Content[0])
	}
	if res := call("sleep_server", map[string]any{"server": "browser"}); res.IsError {
		t.Fatalf("sleep_server failed: %+v", res.Content)
	}
	deadline := time.Now().Add(10 * time.Second)
	for f.log() != "start, stop" {
		if time.Now().After(deadline) {
			t.Fatalf("container operations = %q, want start, stop", f.log())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLogConfigNamesMissingDockerURL(t *testing.T) {
	cfg, err := config.Parse([]byte(`{"mcpServers": {"browser": {"url": "http://x/mcp", "wake": {"containers": ["browser"]}}}}`),
		func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	for _, docker := range []bool{false, true} {
		var buf bytes.Buffer
		logConfig(slog.New(slog.NewTextHandler(&buf, nil)), cfg, dockerProxies{wake: docker})
		if got := strings.Contains(buf.String(), "MCPORTAL_DOCKER_URL is not set"); got == docker {
			t.Errorf("docker=%v: log = %q", docker, buf.String())
		}
	}
}

func TestWakeWithoutDockerURLIsAConfigError(t *testing.T) {
	cfg := writeConfig(t, `{"mcpServers": {"browser": {"url": "http://127.0.0.1:1/mcp", "wake": {"containers": ["browser"]}}}}`)
	_, base, _ := startServe(t, cfg)
	cs := connectHub(t, base)
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "call_tool", Arguments: map[string]any{"server": "browser", "tool": "echo"}})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(res.StructuredContent)
	if !res.IsError || !strings.Contains(string(data), `"code":"config_error"`) {
		t.Errorf("call without Docker URL = %s, want config_error", data)
	}
}

func logOf(cfg *config.Config, docker dockerProxies) string {
	var buf bytes.Buffer
	logConfig(slog.New(slog.NewTextHandler(&buf, nil)), cfg, docker)
	return buf.String()
}

func sandboxConfigParsed(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte(`{"mcpServers": {"box": {"type": "docker", "image": "`+serveSandboxImage+`"}}}`),
		func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestLogConfigNamesTheLimitedTools(t *testing.T) {
	cfg, err := config.Parse([]byte(`{"mcpServers": {
		"mail": {"command": "x", "rateLimit": {"send_mail": {"calls": 3, "perMinutes": 60}, "delete": {"calls": 1, "perMinutes": 1}}},
		"plain": {"command": "x"},
		"broken": {"command": "x", "rateLimit": {"t": {"calls": 0, "perMinutes": 1}}}}}`),
		func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	out := logOf(cfg, dockerProxies{})
	if !strings.Contains(out, `msg="call limits" server=mail tools="[delete send_mail]"`) {
		t.Errorf("log lacks the limited tools of mail:\n%s", out)
	}
	if strings.Count(out, "call limits") != 1 {
		t.Errorf("a server without or with a broken limit is logged as limited:\n%s", out)
	}
}
