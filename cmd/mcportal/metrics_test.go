package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

const testMetricsToken = "metrics-token-0123456789"

func get(t *testing.T, url, auth string) (int, string) {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func metricsUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	up := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return fakemcp.NewServer() }, nil))
	t.Cleanup(up.Close)
	return up
}

// waitServersUp waits until each of the servers is up on /metrics, which needs
// MCPORTAL_METRICS_TOKEN=testMetricsToken. serve connects them after it has
// started to listen. A server that is up has its tool list.
func waitServersUp(t *testing.T, base string, servers ...string) {
	t.Helper()
	var missing []string
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		_, body := get(t, base+"/metrics", "Bearer "+testMetricsToken)
		missing = nil
		for _, s := range servers {
			if !strings.Contains(body, `mcportal_server_status{server="`+s+`",status="up"} 1`+"\n") {
				missing = append(missing, s)
			}
		}
		if len(missing) == 0 {
			return
		}
	}
	t.Fatalf("servers not up after 30 s: %v", missing)
}

func TestProbesThroughServe(t *testing.T) {
	_, base, _ := startServe(t, writeConfig(t, `{"mcpServers": {"a": {"command": "x"}}}`))
	for path, want := range map[string]string{
		"/livez":   `{"status":"ok"}`,
		"/healthz": `{"status":"ok"}`, // deprecated alias of /livez
		"/health":  `{"status":"ok"}`, // without a token
		"/version": `{"version":"` + version + `"}`,
	} {
		if code, body := get(t, base+path, ""); code != 200 || strings.TrimSpace(body) != want {
			t.Errorf("GET %s = %d %q, want 200 %s", path, code, body, want)
		}
	}
	// Ready once the servers exist and the database answers; poll because the
	// supervisor starts concurrently with the listener.
	var code int
	var body string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if code, body = get(t, base+"/readyz", ""); code == 200 {
			break
		}
	}
	if code != 200 || strings.TrimSpace(body) != `{"status":"ok"}` {
		t.Errorf("GET /readyz = %d %q, want 200 ok", code, body)
	}
}

func TestMetricsAreOffByDefault(t *testing.T) {
	_, base, _ := startServe(t, writeConfig(t, `{"mcpServers": {"a": {"command": "x"}}}`))
	for _, auth := range []string{"", "Bearer " + testMetricsToken} {
		if code, body := get(t, base+"/metrics", auth); code != http.StatusNotFound {
			t.Errorf("GET /metrics = %d %q, want 404 while metrics are off", code, body)
		}
	}
}

func TestMetricsWithToken(t *testing.T) {
	up := metricsUpstream(t)
	cfg := `{"mcpServers": {"s1": {"url": "` + up.URL + `"}, "s2": {"url": "` + up.URL + `"}, "s3": {"command": "x"}},
		"bots": {"test-bot": {"servers": ["s1", "s3"]}}}`
	_, base, _ := startServe(t, writeConfig(t, cfg), "MCPORTAL_METRICS_TOKEN="+testMetricsToken)
	waitServersUp(t, base, "s1", "s2") // no call waits for s2: the bot may not use it
	cs := connectHub(t, base)
	call := func(server, tool string, args map[string]any) {
		t.Helper()
		if _, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "call_tool", Arguments: map[string]any{"server": server, "tool": tool, "arguments": args}}); err != nil {
			t.Fatal(err)
		}
	}
	call("s1", "echo", map[string]any{"text": "ARGUMENT-SECRET-1"})
	call("s1", "echo", map[string]any{"text": "ARGUMENT-SECRET-2"})
	call("s1", "fail", nil)
	call("s1", "bot-made-up-tool", nil)
	call("s2", "echo", map[string]any{"text": "x"}) // not on the list
	call("bot-made-up-server", "echo", nil)

	// Authentication first.
	for name, auth := range map[string]string{"none": "", "wrong": "Bearer nope", "bot token": "Bearer " + botToken(t), "basic": "Basic " + testMetricsToken} {
		if code, body := get(t, base+"/metrics", auth); code != http.StatusUnauthorized || strings.Contains(body, "mcportal_") {
			t.Errorf("%s: GET /metrics = %d %q, want 401 without metrics", name, code, body)
		}
	}
	code, body := get(t, base+"/metrics", "Bearer "+testMetricsToken)
	if code != 200 {
		t.Fatalf("GET /metrics = %d %q", code, body)
	}
	for _, want := range []string{
		`mcportal_build_info{version="` + version + `"} 1`,
		`mcportal_tool_calls_total{server="s1",tool="echo",outcome="ok"} 2`,
		`mcportal_tool_calls_total{server="s1",tool="fail",outcome="tool_error"} 1`,
		`mcportal_tool_calls_total{server="s1",tool="unknown",outcome="unknown_tool"} 1`,
		`mcportal_tool_calls_total{server="s2",tool="unknown",outcome="denied"} 1`,
		`mcportal_tool_calls_total{server="unknown",tool="unknown",outcome="unknown_server"} 1`,
		`mcportal_tool_call_duration_seconds_count{server="s1"} 4`,
		`mcportal_server_status{server="s1",status="up"} 1`,
		`mcportal_server_status{server="s3",status="sleeping"} 1`,
		`mcportal_server_status{server="s2",status="up"} 1`,
		"# TYPE mcportal_tool_call_duration_seconds histogram",
	} {
		if !strings.Contains(body, want+"\n") && !strings.Contains(body, want) {
			t.Errorf("metrics lack %q", want)
		}
	}
	// Nothing a bot or the operator keeps private is in there.
	for _, secret := range []string{"ARGUMENT-SECRET", "bot-made-up", "test-bot", botToken(t), testMetricsToken, up.URL, "127.0.0.1"} {
		if strings.Contains(body, secret) {
			t.Errorf("metrics contain %q:\n%s", secret, body)
		}
	}
	// Every sample uses one of the allowed label names.
	for line := range strings.SplitSeq(body, "\n") {
		if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, "{") {
			continue
		}
		labels := line[strings.Index(line, "{")+1 : strings.Index(line, "}")]
		for pair := range strings.SplitSeq(labels, ",") {
			name, _, _ := strings.Cut(pair, "=")
			switch name {
			case "server", "tool", "outcome", "status", "version", "le":
			default:
				t.Errorf("unexpected label %q in %q", name, line)
			}
		}
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func TestMetricsOnSeparateAddress(t *testing.T) {
	for name, token := range map[string]string{"without token": "", "with token": testMetricsToken} {
		t.Run(name, func(t *testing.T) {
			addr := freeAddr(t)
			env := []string{"MCPORTAL_METRICS_LISTEN=" + addr}
			auth := ""
			if token != "" {
				env = append(env, "MCPORTAL_METRICS_TOKEN="+token)
				auth = "Bearer " + token
			}
			_, base, _ := startServe(t, writeConfig(t, `{"mcpServers": {"a": {"command": "x"}}}`), env...)
			// The main address does not serve it, even with the token.
			if code, _ := get(t, base+"/metrics", auth); code != http.StatusNotFound {
				t.Errorf("main address GET /metrics = %d, want 404", code)
			}
			var code int
			var body string
			for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
				if code, body = get(t, "http://"+addr+"/metrics", auth); code == 200 {
					break
				}
			}
			if code != 200 || !strings.Contains(body, "mcportal_build_info") {
				t.Errorf("GET %s/metrics = %d %q", addr, code, body)
			}
			if token != "" {
				if code, _ := get(t, "http://"+addr+"/metrics", ""); code != http.StatusUnauthorized {
					t.Errorf("without the token = %d, want 401", code)
				}
			}
			// Nothing else is served there.
			for _, path := range []string{"/livez", "/hub", "/"} {
				if code, _ := get(t, "http://"+addr+path, auth); code != http.StatusNotFound {
					t.Errorf("GET %s on the metrics address = %d, want 404", path, code)
				}
			}
		})
	}
}

func TestMetricsListenBusyFailsStart(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var out strings.Builder
	getenv := func(k string) string {
		return map[string]string{
			"MCPORTAL_CONFIG": writeConfig(t, `{"mcpServers": {"a": {"command": "x"}}}`), "MCPORTAL_DATA": t.TempDir(),
			"MCPORTAL_LISTEN": "127.0.0.1:0", "MCPORTAL_METRICS_LISTEN": ln.Addr().String(),
		}[k]
	}
	if code := serve(t.Context(), nil, &out, getenv); code != 1 || !strings.Contains(out.String(), "metrics listen") {
		t.Errorf("serve() = %d, log %q; want exit 1 naming the metrics listener", code, out.String())
	}
}
