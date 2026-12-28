package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

// switchUpstream is an HTTP server whose every path is an MCP server. It counts
// the calls of echo by path and holds the end of the session at slowPath.
type switchUpstream struct {
	url      string
	slowPath string
	ending   chan struct{} // closed when the session at slowPath begins to end
	ended    chan struct{} // closed when it has ended

	mu    sync.Mutex
	calls map[string]int
}

func newSwitchUpstream(t *testing.T, slowPath string) *switchUpstream {
	t.Helper()
	u := &switchUpstream{slowPath: slowPath, ending: make(chan struct{}), ended: make(chan struct{}), calls: map[string]int{}}
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return fakemcp.NewServer() }, nil)
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && r.URL.Path == u.slowPath {
			once.Do(func() {
				close(u.ending)
				<-r.Context().Done() // until MCPortal gives up waiting for the end
				close(u.ended)
			})
			return
		}
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(strings.NewReader(string(body)))
			if strings.Contains(string(body), `"tools/call"`) {
				u.mu.Lock()
				u.calls[r.URL.Path]++
				u.mu.Unlock()
			}
		}
		mcpHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	u.url = srv.URL
	return u
}

func (u *switchUpstream) count(path string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls[path]
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// A reload of the running process switches access lists and server settings
// together, while a removed server is still ending: what a bot loses is gone,
// new settings are in force, and what it gains is there.
func TestReloadSwitchOfTheRunningProcess(t *testing.T) {
	type m = map[string]any
	up := newSwitchUpstream(t, "/a")
	srv := func(name string, extra m) m {
		s := m{"url": up.url + "/" + name}
		for k, v := range extra {
			s[k] = v
		}
		return s
	}
	deny := m{"denyTools": []string{"echo"}}
	cfg := func(servers m, bot ...string) []byte {
		js, err := json.Marshal(m{"mcpServers": servers, "bots": m{"test-bot": m{"servers": bot}}})
		if err != nil {
			t.Fatal(err)
		}
		return js
	}
	path := writeConfig(t, string(cfg(m{
		"a": srv("a", nil), "gained": srv("gained", nil), "hidden": srv("hidden", nil), "kept": srv("kept", nil),
		"locked": srv("locked", nil), "lost": srv("lost", nil), "z": srv("z", nil),
	}, "a", "hidden", "kept", "locked", "lost")))
	_, base, _ := startServe(t, path, "MCPORTAL_BOT_RATE=0")
	cs := connectHub(t, base)
	call := func(server string) string {
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "call_tool", Arguments: m{"server": server, "tool": "echo", "arguments": m{"text": "x"}}})
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError {
			return "ok"
		}
		data, _ := json.Marshal(res.StructuredContent)
		var p struct{ Code string }
		_ = json.Unmarshal(data, &p)
		return p.Code
	}
	before := map[string]string{"a": "ok", "gained": "unknown_server", "hidden": "ok", "kept": "ok", "locked": "ok", "lost": "ok", "z": "unknown_server"}
	for name, want := range before {
		if got := call(name); got != want {
			t.Fatalf("before the reload: %s/echo = %s, want %s", name, got, want)
		}
	}

	// a goes away and takes long to end; z is given to the bot and hides echo.
	if err := os.WriteFile(path, cfg(m{
		"gained": srv("gained", nil), "hidden": srv("hidden", deny), "kept": srv("kept", m{"description": "new"}),
		"locked": srv("locked", m{"unlock": m{"tools": []string{"echo"}}}), "lost": srv("lost", nil), "z": srv("z", deny),
	}, "gained", "hidden", "kept", "locked", "z"), 0o600); err != nil {
		t.Fatal(err)
	}
	after := map[string]string{"gained": "ok", "hidden": "unknown_tool", "kept": "ok", "locked": "locked", "lost": "unknown_server", "z": "unknown_tool"}
	inForce := map[string]bool{} // seen while a was still ending
	deadline := time.Now().Add(20 * time.Second)
	for !isClosed(up.ended) {
		if time.Now().After(deadline) {
			t.Fatal("the reload did not end the session of a")
		}
		for name, want := range after {
			got := call(name)
			if got == want && isClosed(up.ending) && !isClosed(up.ended) {
				inForce[name] = true
			}
			if name == "kept" && got != "ok" {
				t.Errorf("kept/echo during the reload = %s, want ok all the time", got)
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	for name, want := range after {
		if !inForce[name] {
			t.Errorf("%s/echo was not %s while the removed server was ending", name, want)
		}
		if got := call(name); got != want {
			t.Errorf("after the reload: %s/echo = %s, want %s", name, got, want)
		}
	}
	if n := up.count("/z"); n != 0 {
		t.Errorf("%d calls reached z, want none: neither config allows them", n)
	}
}
