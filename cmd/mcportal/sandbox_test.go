package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/testutil/fakedocker"
)

const serveSandboxImage = "example/server@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func sandboxConfig(t *testing.T) string {
	t.Helper()
	cfg, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"box": map[string]any{"type": "docker", "image": serveSandboxImage, "memory": "128m"},
	}})
	return writeConfig(t, string(cfg))
}

func TestDockerSandboxThroughServe(t *testing.T) {
	d := fakedocker.New(t)
	d.AddImage(serveSandboxImage)
	_, base, _ := startServe(t, sandboxConfig(t), "MCPORTAL_DOCKER_SANDBOX_URL="+d.URL)
	cs := connectHub(t, base)
	call := func(tool string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		return res
	}
	// On demand: nothing is created before the first use.
	time.Sleep(100 * time.Millisecond)
	if names := d.Names(); len(names) != 0 {
		t.Fatalf("containers before the first call = %v", names)
	}
	echo := func() {
		t.Helper()
		res := call("call_tool", map[string]any{"server": "box", "tool": "echo", "arguments": map[string]any{"text": "hello"}})
		if res.IsError || len(res.Content) != 1 {
			t.Fatalf("call_tool failed: %+v", res.Content)
		}
		if tc, ok := res.Content[0].(*mcp.TextContent); !ok || tc.Text != "hello" {
			t.Fatalf("call_tool = %+v, want hello", res.Content[0])
		}
	}
	echo()
	c, ok := d.Container("mcportal-sandbox-box")
	if !ok || !c.Running {
		t.Fatalf("container = %+v, %v; want a running sandbox", c, ok)
	}
	if hc := c.Body["HostConfig"].(map[string]any); hc["Memory"] != float64(128<<20) || hc["NetworkMode"] != "none" {
		t.Errorf("HostConfig = %v", hc)
	}

	// Sleeping removes the container; the next call creates a new one.
	if res := call("sleep_server", map[string]any{"server": "box"}); res.IsError {
		t.Fatalf("sleep_server failed: %+v", res.Content)
	}
	deadline := time.Now().Add(10 * time.Second)
	for len(d.Names()) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("containers after sleep_server = %v, want none", d.Names())
		}
		time.Sleep(10 * time.Millisecond)
	}
	echo()
	if got := len(d.Removed()); got != 1 {
		t.Errorf("removed containers = %d, want 1", got)
	}
}

func TestDockerSandboxWithoutProxyIsAConfigError(t *testing.T) {
	_, base, _ := startServe(t, sandboxConfig(t))
	cs := connectHub(t, base)
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "call_tool", Arguments: map[string]any{"server": "box", "tool": "echo"}})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(res.StructuredContent)
	if !res.IsError || !strings.Contains(string(data), `"code":"config_error"`) {
		t.Errorf("call without the sandbox proxy = %s, want config_error", data)
	}
}

func TestLogConfigNamesMissingSandboxURL(t *testing.T) {
	cfg := sandboxConfigParsed(t)
	for _, on := range []bool{false, true} {
		got := logOf(cfg, dockerProxies{sandbox: on})
		if has := strings.Contains(got, "MCPORTAL_DOCKER_SANDBOX_URL is not set"); has == on {
			t.Errorf("sandbox=%v: log = %q", on, got)
		}
	}
}
