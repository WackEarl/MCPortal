package main

import (
	"encoding/json"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

// cpuPercent is in list_servers, in the answer of wake_server, in GET /health
// with a bot token and in /metrics as mcportal_server_cpu_percent, from the
// second status request on.
func TestCPUPercentIsShownEverywhere(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("CPU is read from /proc")
	}
	cmd, args := fakemcp.StdioCommand()
	cfg, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"local": map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv()},
		"idle":  map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv()},
	}})
	_, base, _ := startServe(t, writeConfig(t, string(cfg)), "MCPORTAL_METRICS_TOKEN="+testMetricsToken)
	cs := connectHub(t, base)

	structured := func(name string, a map[string]any) map[string]any {
		t.Helper()
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: a})
		if err != nil || res.IsError {
			t.Fatalf("%s: %v %+v", name, err, res)
		}
		b, _ := json.Marshal(res.StructuredContent)
		var out map[string]any
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	health := func() map[string]map[string]any {
		t.Helper()
		code, body := get(t, base+"/health", "Bearer "+botToken(t))
		if code != 200 {
			t.Fatalf("GET /health = %d %q", code, body)
		}
		var h struct {
			Servers []map[string]any `json:"servers"`
		}
		if err := json.Unmarshal([]byte(body), &h); err != nil {
			t.Fatal(err)
		}
		out := map[string]map[string]any{}
		for _, s := range h.Servers {
			out[s["name"].(string)] = s
		}
		return out
	}
	listCPU := func(out map[string]any) (any, bool) {
		for _, s := range out["servers"].([]any) {
			m := s.(map[string]any)
			if m["name"] == "local" {
				v, ok := m["cpuPercent"]
				return v, ok
			}
		}
		return nil, false
	}
	nonNegative := func(v any) bool {
		f, ok := v.(float64)
		return ok && f >= 0
	}

	// First status request: the server runs, but there is no previous
	// sample yet, so cpuPercent is absent.
	if out := structured("wake_server", map[string]any{"server": "local"}); out["status"] != "up" {
		t.Fatalf("wake_server = %v, want up", out)
	}
	time.Sleep(700 * time.Millisecond) // CPU needs at least 0.5 s between samples

	ls := structured("list_servers", nil)
	if v, ok := listCPU(ls); !ok || !nonNegative(v) {
		t.Errorf("list_servers cpuPercent of local = %v (present %v), want a number >= 0", v, ok)
	}
	// Waking a server that is already up answers with its status again.
	time.Sleep(600 * time.Millisecond)
	wk := structured("wake_server", map[string]any{"server": "local"})
	if v, ok := wk["cpuPercent"]; !ok || !nonNegative(v) {
		t.Errorf("wake_server cpuPercent of local = %v (present %v), want a number >= 0", v, ok)
	}
	time.Sleep(600 * time.Millisecond)
	h := health()
	if v, ok := h["local"]["cpuPercent"]; !ok || !nonNegative(v) {
		t.Errorf("/health cpuPercent of local = %v (present %v), want a number >= 0", v, ok)
	}
	if _, ok := h["idle"]["cpuPercent"]; ok {
		t.Errorf("/health shows cpuPercent for the sleeping server idle: %v", h["idle"])
	}
	if _, open := get(t, base+"/health", ""); strings.Contains(open, "cpuPercent") {
		t.Errorf("/health without a token shows CPU: %s", open)
	}

	time.Sleep(600 * time.Millisecond)
	_, metrics := get(t, base+"/metrics", "Bearer "+testMetricsToken)
	if !regexp.MustCompile(`(?m)^mcportal_server_cpu_percent\{server="local"\} [0-9.e+-]+$`).MatchString(metrics) {
		t.Errorf("metrics lack the CPU use of local:\n%s", metrics)
	}
	if strings.Contains(metrics, `mcportal_server_cpu_percent{server="idle"}`) {
		t.Errorf("metrics show CPU for the sleeping server idle:\n%s", metrics)
	}
}

// A status request for one server (the answer of wake_server or
// sleep_server) must not make the other servers lose their previous CPU
// sample, and neither must a call_tool, which shows no status at all.
func TestCPUPercentOfOtherServersSurvivesSingleServerRequests(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("CPU is read from /proc")
	}
	cmd, args := fakemcp.StdioCommand()
	cfg, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"one": map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv()},
		"two": map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv()},
	}})
	_, base, _ := startServe(t, writeConfig(t, string(cfg)), "MCPORTAL_METRICS_TOKEN="+testMetricsToken)
	cs := connectHub(t, base)
	call := func(name string, a map[string]any) *mcp.CallToolResult {
		t.Helper()
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: a})
		if err != nil || res.IsError {
			t.Fatalf("%s(%v): %v %+v", name, a, err, res)
		}
		return res
	}
	cpuOf := func(server string) (float64, bool) {
		t.Helper()
		res := call("list_servers", nil)
		b, _ := json.Marshal(res.StructuredContent)
		var out struct {
			Servers []struct {
				Name       string   `json:"name"`
				CPUPercent *float64 `json:"cpuPercent"`
			} `json:"servers"`
		}
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatal(err)
		}
		for _, s := range out.Servers {
			if s.Name == server && s.CPUPercent != nil {
				return *s.CPUPercent, true
			}
		}
		return 0, false
	}
	call("wake_server", map[string]any{"server": "one"})
	call("wake_server", map[string]any{"server": "two"})
	time.Sleep(700 * time.Millisecond)
	call("list_servers", nil) // the first sample of both servers
	time.Sleep(700 * time.Millisecond)
	if _, ok := cpuOf("one"); !ok {
		t.Fatal("list_servers has no cpuPercent for one after the first sample")
	}

	for _, step := range []struct {
		name string
		do   func()
	}{
		{"wake_server of one", func() { call("wake_server", map[string]any{"server": "one"}) }},
		{"sleep_server of one", func() {
			call("sleep_server", map[string]any{"server": "one"})
			call("wake_server", map[string]any{"server": "one"})
		}},
		{"call_tool on one", func() {
			call("call_tool", map[string]any{"server": "one", "tool": "echo", "arguments": map[string]any{"text": "x"}})
		}},
	} {
		time.Sleep(700 * time.Millisecond)
		step.do()
		time.Sleep(700 * time.Millisecond)
		if _, ok := cpuOf("two"); !ok {
			t.Errorf("after %s, list_servers has no cpuPercent for two", step.name)
		}
	}
}
