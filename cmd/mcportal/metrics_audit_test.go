package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

// Every documented outcome of mcportal_tool_calls_total can occur and is
// counted, including the unlock outcomes (locked, deny_cooldown), failures to
// start or reach a server, and calls that crash the server. The duration
// histogram counts every finished call_tool once.
func TestToolCallOutcomesAreAllCounted(t *testing.T) {
	up := metricsUpstream(t)
	cmd, args := fakemcp.StdioCommand()
	servers := map[string]any{
		"http":     map[string]any{"url": up.URL},
		"nolist":   map[string]any{"url": up.URL},
		"locked":   map[string]any{"url": up.URL, "unlock": map[string]any{"maxMinutes": 30}},
		"denied":   map[string]any{"url": up.URL, "unlock": map[string]any{"maxMinutes": 30}},
		"bad":      map[string]any{"command": "x", "unlock": map[string]any{"tool": "*"}},
		"nostart":  map[string]any{"command": "/nonexistent/mcportal-test-binary"},
		"stdio":    map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv()},
		"filtered": map[string]any{"url": up.URL, "denyTools": []string{"get_secret"}},
		"downhttp": map[string]any{"url": "http://127.0.0.1:1/mcp"},
		"limited":  map[string]any{"url": up.URL, "rateLimit": map[string]any{"echo": map[string]any{"calls": 1, "perMinutes": 60}}},
	}
	cfg, _ := json.Marshal(map[string]any{"mcpServers": servers, "bots": map[string]any{"test-bot": map[string]any{
		"servers": []string{"http", "locked", "denied", "bad", "nostart", "stdio", "filtered", "downhttp", "limited"},
	}}})
	cfgPath := writeConfig(t, string(cfg))
	_, base, _ := startServe(t, cfgPath, "MCPORTAL_METRICS_TOKEN="+testMetricsToken)
	// Before the first connection nothing says which tools a server has: a
	// locked call, which wakes nothing, is then counted as tool="unknown".
	waitServersUp(t, base, "http", "nolist", "locked", "denied", "filtered", "limited")
	cs := connectHub(t, base)
	calls := 0
	call := func(arguments map[string]any) *mcp.CallToolResult {
		t.Helper()
		calls++
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "call_tool", Arguments: arguments})
		if err != nil {
			t.Fatalf("call_tool(%v): %v", arguments, err)
		}
		return res
	}
	tool := func(server, name string) *mcp.CallToolResult {
		// The arguments must fit the tool's input schema: echo needs text, the others take none.
		args := map[string]any{}
		if name == "echo" {
			args["text"] = "x"
		}
		return call(map[string]any{"server": server, "tool": name, "arguments": args})
	}
	tool("http", "echo")
	tool("http", "fail")
	tool("http", "nope")
	tool("filtered", "get_secret")
	tool("nolist", "echo")
	tool("nope", "echo")
	call(map[string]any{"tool": "echo"}) // missing server
	tool("locked", "echo")
	res := tool("denied", "echo")
	var p struct {
		Unlock struct {
			RequestID string `json:"requestId"`
		} `json:"unlock"`
	}
	b, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(b, &p); err != nil || p.Unlock.RequestID == "" {
		t.Fatalf("locked call has no request id: %s", b)
	}
	var out, errOut bytes.Buffer
	data := testData(t)
	if code := run(t.Context(), []string{"unlock", "deny", p.Unlock.RequestID}, strings.NewReader(""), &out, &errOut, func(k string) string {
		return map[string]string{"MCPORTAL_CONFIG": cfgPath, "MCPORTAL_DATA": data}[k]
	}); code != 0 {
		t.Fatalf("unlock deny = %d: %s %s", code, out.String(), errOut.String())
	}
	tool("denied", "echo")
	tool("bad", "echo")
	tool("nostart", "echo")
	tool("downhttp", "echo")
	tool("stdio", "crash")
	tool("stdio", "echo")
	tool("limited", "echo")
	tool("limited", "echo")

	_, m := get(t, base+"/metrics", "Bearer "+testMetricsToken)
	for _, want := range []string{
		`mcportal_tool_calls_total{server="http",tool="echo",outcome="ok"} 1`,
		`mcportal_tool_calls_total{server="http",tool="fail",outcome="tool_error"} 1`,
		`mcportal_tool_calls_total{server="http",tool="unknown",outcome="unknown_tool"} 1`,
		`mcportal_tool_calls_total{server="filtered",tool="unknown",outcome="unknown_tool"} 1`,
		`mcportal_tool_calls_total{server="nolist",tool="unknown",outcome="denied"} 1`,
		`mcportal_tool_calls_total{server="unknown",tool="unknown",outcome="unknown_server"} 1`,
		`mcportal_tool_calls_total{server="unknown",tool="unknown",outcome="invalid_arguments"} 1`,
		`mcportal_tool_calls_total{server="locked",tool="echo",outcome="locked"} 1`,
		`mcportal_tool_calls_total{server="denied",tool="echo",outcome="locked"} 1`,
		`mcportal_tool_calls_total{server="denied",tool="echo",outcome="deny_cooldown"} 1`,
		`mcportal_tool_calls_total{server="bad",tool="unknown",outcome="config_error"} 1`,
		`mcportal_tool_calls_total{server="nostart",tool="unknown",outcome="server_down"} 1`,
		`mcportal_tool_calls_total{server="downhttp",tool="unknown",outcome="server_down"} 1`,
		`mcportal_tool_calls_total{server="stdio",tool="echo",outcome="ok"} 1`,
		`mcportal_tool_calls_total{server="limited",tool="echo",outcome="ok"} 1`,
		`mcportal_tool_calls_total{server="limited",tool="echo",outcome="rate_limited"} 1`,
	} {
		if !strings.Contains(m, want+"\n") {
			t.Errorf("metrics lack %q", want)
		}
	}
	// A crash ends the call either with the server's error result or with
	// the lost connection, depending on timing.
	if !strings.Contains(m, `mcportal_tool_calls_total{server="stdio",tool="crash",outcome="tool_error"} 1
`) &&
		!strings.Contains(m, `mcportal_tool_calls_total{server="stdio",tool="crash",outcome="upstream_error"} 1
`) {
		t.Errorf("metrics do not count the crashed call\n%s", m)
	}
	total := 0
	for line := range strings.SplitSeq(m, "\n") {
		if strings.HasPrefix(line, "mcportal_tool_calls_total{") {
			var n int
			_, _ = fmt.Sscanf(line[strings.LastIndex(line, " ")+1:], "%d", &n)
			total += n
		}
	}
	if total != calls {
		t.Errorf("mcportal_tool_calls_total sums to %d, want %d finished calls\n%s", total, calls, m)
	}
	durations := 0
	for line := range strings.SplitSeq(m, "\n") {
		if strings.HasPrefix(line, "mcportal_tool_call_duration_seconds_count{") {
			var n int
			_, _ = fmt.Sscanf(line[strings.LastIndex(line, " ")+1:], "%d", &n)
			durations += n
		}
	}
	if durations != calls {
		t.Errorf("mcportal_tool_call_duration_seconds counts %d calls, want %d\n%s", durations, calls, m)
	}
}
