package main

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/hub"
	"github.com/WackEarl/mcportal/internal/supervisor"
	"github.com/WackEarl/mcportal/internal/upstream"
)

// The switch is stopped halfway: the server "m" restarts, and its actor is held
// while it does. The servers before m have their new settings by then, those
// after it the old ones. In this state and all the time around it a bot may use
// exactly what both configs allow.
func TestReloadSwitchStoppedHalfway(t *testing.T) {
	for _, tc := range []struct{ name, suffix string }{{"servers", ""}, {"servers with bot variables", "-${bot.name}"}} {
		t.Run(tc.name, func(t *testing.T) { testSwitchStoppedHalfway(t, tc.suffix) })
	}
}

func testSwitchStoppedHalfway(t *testing.T, suffix string) {
	t.Helper()
	type m = map[string]any
	up := newSwitchUpstream(t, "/removed"+strings.ReplaceAll(suffix, "${bot.name}", "alpha"))
	pathOf := func(name string) string { return "/" + name + strings.ReplaceAll(suffix, "${bot.name}", "alpha") }
	srv := func(name string, extra m) m {
		s := m{"url": up.url + "/" + name + suffix}
		maps.Copy(s, extra)
		return s
	}
	deny := m{"denyTools": []string{"echo"}}
	parse := func(servers, bot m) *config.Config {
		js, err := json.Marshal(m{"mcpServers": servers, "bots": m{"alpha": bot}})
		if err != nil {
			t.Fatal(err)
		}
		c, err := config.Parse(js, os.LookupEnv)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	// Both configs forbid echo on every server but "kept" and "zkept": by the
	// access list or by the settings of the server. b* come before m, z* after.
	old := parse(m{
		"blost": srv("blost", deny), "bfilter": srv("bfilter", deny), "kept": srv("kept", nil), "m": m{"url": up.url + "/m1"},
		"removed": srv("removed", nil), "zfilter": srv("zfilter", nil), "zgained": srv("zgained", nil), "zkept": srv("zkept", nil),
	}, m{"servers": []string{"blost", "bfilter", "kept", "removed", "zfilter", "zkept"}, "tools": m{"zfilter": deny}})
	next := parse(m{
		"blost": srv("blost", nil), "bfilter": srv("bfilter", nil), "kept": srv("kept", m{"description": "new"}), "m": m{"url": up.url + "/m2"},
		"zfilter": srv("zfilter", deny), "zgained": srv("zgained", deny), "zkept": srv("zkept", m{"description": "new"}),
	}, m{"servers": []string{"bfilter", "kept", "zfilter", "zgained", "zkept"}, "tools": m{"bfilter": deny}})

	var armed atomic.Bool
	held, release := make(chan struct{}), make(chan struct{})
	free := sync.OnceFunc(func() { close(release) })
	sv := supervisor.New(supervisor.Options{
		Connector: supervisor.Upstream(upstream.NewConnector(upstream.Options{Grace: time.Second})),
		OnStatus: func(server string, _, to supervisor.Status) {
			if server == "m" && to == supervisor.StatusStarting && armed.CompareAndSwap(true, false) {
				close(held)
				<-release
			}
		},
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- sv.Run(ctx, old) }()
	t.Cleanup(func() { free(); cancel(); <-done })
	if err := sv.WaitReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	hb := hub.New(sv, hub.Options{Version: "test"})
	hb.SetAccess(old.Access)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hb.Handler().ServeHTTP(w, r.WithContext(auth.WithBot(r.Context(), "alpha")))
	}))
	t.Cleanup(ts.Close)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: ts.URL, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	echo := func(server string) string {
		res, err := cs.CallTool(context.WithoutCancel(t.Context()), &mcp.CallToolParams{Name: "call_tool", Arguments: m{"server": server, "tool": "echo", "arguments": m{"text": "x"}}})
		if err != nil {
			return err.Error()
		}
		if !res.IsError {
			return "ok"
		}
		data, _ := json.Marshal(res.StructuredContent)
		var p struct{ Code string }
		_ = json.Unmarshal(data, &p)
		return p.Code
	}
	forbidden, kept := []string{"blost", "bfilter", "zfilter", "zgained"}, []string{"kept", "zkept"}
	check := func(when string) {
		t.Helper()
		for _, name := range forbidden {
			if got := echo(name); got != "unknown_server" && got != "unknown_tool" {
				t.Errorf("%s: %s/echo = %s, want it refused", when, name, got)
			}
		}
		for _, name := range kept {
			if got := echo(name); got != "ok" {
				t.Errorf("%s: %s/echo = %s, want ok", when, name, got)
			}
		}
	}
	check("before")
	if got := echo("removed"); got != "ok" {
		t.Fatalf("before: removed/echo = %s, want ok", got)
	}

	// Calls run all the time as well, for the moments the test does not stop at.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for _, name := range append(append([]string{}, forbidden...), kept...) {
		isKept := strings.HasSuffix(name, "kept")
		wg.Go(func() {
			for !isClosed(stop) {
				if got := echo(name); (got == "ok") != isKept {
					t.Errorf("during the switch: %s/echo = %s", name, got)
					return
				}
			}
		})
	}

	// A reload of a server that is still starting changes no status.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if info, err := sv.Info("m"); err == nil && info.Status == supervisor.StatusUp {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("m is not up: %v %v", info.Status, err)
		}
	}
	armed.Store(true)
	switched := make(chan error, 1)
	go func() { switched <- switchConfig(t.Context(), hb, sv, next) }()
	select {
	case <-held:
	case <-time.After(10 * time.Second):
		t.Fatal("the reload did not restart m")
	}
	check("halfway")
	if hb.Allows("alpha", "zgained") {
		t.Error("halfway: the bot has a server that only the new config gives it")
	}
	free()
	if err := <-switched; err != nil {
		t.Fatal(err)
	}
	check("after")
	close(stop)
	wg.Wait()
	for _, name := range forbidden {
		if n := up.count(pathOf(name)); n != 0 {
			t.Errorf("%d calls reached %s, want none: neither config allows them", n, name)
		}
	}
}
