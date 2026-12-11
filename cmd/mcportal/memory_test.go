package main

import (
	"encoding/json"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

func TestHealthAndMetricsShowTheMemoryOfARunningStdioServer(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("memory is read from /proc")
	}
	cmd, args := fakemcp.StdioCommand()
	cfg, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"local": map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv()},
		"idle":  map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv()},
	}})
	_, base, _ := startServe(t, writeConfig(t, string(cfg)), "MCPORTAL_METRICS_TOKEN="+testMetricsToken)
	cs := connectHub(t, base)
	if _, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "wake_server", Arguments: map[string]any{"server": "local"}}); err != nil {
		t.Fatal(err)
	}

	code, body := get(t, base+"/health", "Bearer "+botToken(t))
	if code != 200 {
		t.Fatalf("GET /health = %d %q", code, body)
	}
	var health struct {
		Servers []struct {
			Name        string `json:"name"`
			Status      string `json:"status"`
			MemoryBytes *int64 `json:"memoryBytes"`
		} `json:"servers"`
	}
	if err := json.Unmarshal([]byte(body), &health); err != nil {
		t.Fatal(err)
	}
	for _, s := range health.Servers {
		switch s.Name {
		case "local":
			if s.MemoryBytes == nil || *s.MemoryBytes <= 0 {
				t.Errorf("/health local = %+v, want a positive memoryBytes", s)
			}
		case "idle":
			if s.MemoryBytes != nil {
				t.Errorf("/health idle = %+v, want no memoryBytes while it sleeps", s)
			}
		}
	}
	if _, open := get(t, base+"/health", ""); strings.Contains(open, "memoryBytes") {
		t.Errorf("/health without a token shows memory: %s", open)
	}

	code, metrics := get(t, base+"/metrics", "Bearer "+testMetricsToken)
	if code != 200 {
		t.Fatalf("GET /metrics = %d %q", code, metrics)
	}
	if !regexp.MustCompile(`(?m)^mcportal_server_memory_bytes\{server="local"\} [0-9.e+]*[1-9][0-9.e+]*$`).MatchString(metrics) {
		t.Errorf("metrics lack the memory of local:\n%s", metrics)
	}
	if strings.Contains(metrics, `mcportal_server_memory_bytes{server="idle"}`) {
		t.Errorf("metrics show memory for the sleeping server idle:\n%s", metrics)
	}
}
