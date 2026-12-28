package web

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestServersPageNeedsASession(t *testing.T) {
	e := newEnv(t, true)
	for _, path := range []string{"/servers", "/servers/live"} {
		resp, _ := e.get(path)
		if resp.StatusCode != http.StatusSeeOther && resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("GET %s without a session = %d, want a redirect to the login or 401", path, resp.StatusCode)
		}
	}
}

func TestServersPageShowsTheServers(t *testing.T) {
	e := newEnv(t, true)
	e.mustLogin()
	now := e.clk.Now()
	e.setServers([]ServerStatus{
		{Name: "alpha", Kind: "stdio", Status: "up", Since: now.Add(-90 * time.Minute), MemoryBytes: new(int64(52 << 20)), CPUPercent: new(12.34), Tools: 7, ToolsKnown: true},
		{Name: "beta", Kind: "http", Status: "sleeping"},
		{Name: "gamma", Kind: "stdio", Status: "down", Error: `start failed: <script>alert(1)</script>`},
		{Name: "delta", Kind: "docker", Status: "config_error", Error: "image is not pinned"},
	})
	resp, body := e.get("/servers")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /servers = %d", resp.StatusCode)
	}
	for _, want := range []string{
		"<strong>alpha</strong>", ">stdio<", `class="status status-up">running<`, "1 h 30 min", "52.0 MiB", "12.3 %", ">7<",
		`class="status status-sleeping">sleeping<`,
		`class="status status-down">down<`, "start failed: &lt;script&gt;alert(1)&lt;/script&gt;",
		`class="status status-config_error">config error<`, "image is not pinned",
		`href="/servers" aria-current="page"`, `data-live-url="/servers/live"`, `src="/static/live.js"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("servers page lacks %q", want)
		}
	}
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Error("the last error is not escaped")
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") {
		t.Errorf("CSP = %q", csp)
	}
	// The overview links to the page too.
	if _, overview := e.get("/unlock"); !strings.Contains(overview, `href="/servers"`) {
		t.Error("the overview does not link to /servers")
	}

	_, live := e.get("/servers/live")
	if !strings.Contains(live, `data-live="servers"`) || !strings.Contains(live, "<strong>alpha</strong>") || strings.Contains(live, "<html") {
		t.Errorf("live fragment = %q", live)
	}
}

func TestServersPageEmptyState(t *testing.T) {
	e := newEnv(t, true)
	e.mustLogin()
	_, body := e.get("/servers")
	if !strings.Contains(body, "No servers are configured.") {
		t.Errorf("empty page = %q", body)
	}
}

func TestServerStatusFormatting(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		since time.Time
		want  string
	}{
		{time.Time{}, "-"},
		{now.Add(-5 * time.Second), "5 s"},
		{now.Add(-3 * time.Minute), "3 min"},
		{now.Add(-125 * time.Minute), "2 h 5 min"},
		{now.Add(-50 * time.Hour), "2 d 2 h"},
	} {
		if got := (ServerStatus{Status: "up", Since: tt.since}).Uptime(now); got != tt.want {
			t.Errorf("Uptime(%v) = %q, want %q", tt.since, got, tt.want)
		}
	}
	if got := (ServerStatus{Status: "sleeping", Since: now}).Uptime(now); got != "-" {
		t.Errorf("Uptime of a sleeping server = %q, want -", got)
	}
	for _, tt := range []struct {
		b    *int64
		want string
	}{{nil, "-"}, {new(int64(512)), "512 B"}, {new(int64(2048)), "2 KiB"}, {new(int64(3 << 20)), "3.0 MiB"}, {new(int64(3 << 30)), "3.0 GiB"}} {
		if got := (ServerStatus{MemoryBytes: tt.b}).Memory(); got != tt.want {
			t.Errorf("Memory(%v) = %q, want %q", tt.b, got, tt.want)
		}
	}
	if got := (ServerStatus{}).CPU(); got != "-" {
		t.Errorf("CPU without value = %q", got)
	}
	if got := (ServerStatus{CPUPercent: new(0.0)}).CPU(); got != "0.0 %" {
		t.Errorf("CPU 0 = %q", got)
	}
}

func TestServersPageEscapesError(t *testing.T) {
	e := newEnv(t, true)
	e.mustLogin()
	e.setServers([]ServerStatus{{Name: "gamma", Kind: "stdio", Status: "down", Error: "start failed: \u202eevil \x1b[2J"}})
	for _, path := range []string{"/servers", "/servers/live"} {
		_, body := e.get(path)
		if !strings.Contains(body, `start failed: \u202eevil \u001b[2J`) || strings.ContainsAny(body, "\u202e\x1b") {
			t.Errorf("GET %s does not write out the last error: %q", path, body)
		}
	}
}
