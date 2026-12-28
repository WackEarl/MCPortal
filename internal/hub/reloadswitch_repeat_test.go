package hub

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/ratelimit"
	"github.com/WackEarl/mcportal/internal/supervisor"
	"github.com/WackEarl/mcportal/internal/upstream"
)

// callHook runs onCall before every call that reaches a server; an error of it
// is the answer. Every tool reports itself as read-only.
type callHook struct {
	supervisor.Connector
	onCall func(srv *config.Server, tool string) error
}

type hookedConn struct {
	supervisor.Conn
	srv    *config.Server
	onCall func(srv *config.Server, tool string) error
}

func (c *callHook) Connect(ctx context.Context, srv *config.Server, handshake time.Duration) (supervisor.Conn, error) {
	conn, err := c.Connector.Connect(ctx, srv, handshake)
	if err != nil {
		return nil, err
	}
	return hookedConn{conn, srv, c.onCall}, nil
}

func (c hookedConn) Tools(ctx context.Context) ([]*mcp.Tool, error) {
	tools, err := c.Conn.Tools(ctx)
	for _, t := range tools {
		t.Annotations = &mcp.ToolAnnotations{ReadOnlyHint: true}
	}
	return tools, err
}

func (c hookedConn) Call(ctx context.Context, name string, args any, idle time.Duration) (*mcp.CallToolResult, error) {
	if err := c.onCall(c.srv, name); err != nil {
		return nil, err
	}
	return c.Conn.Call(ctx, name, args, idle)
}

// parseTop parses a whole config.
func parseTop(t *testing.T, servers, bots map[string]any) *config.Config {
	t.Helper()
	js, err := json.Marshal(map[string]any{"mcpServers": servers, "bots": bots})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse(js, os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	for name, s := range cfg.Servers {
		if s.Error != "" {
			t.Fatalf("config error of %s: %s", name, s.Error)
		}
	}
	return cfg
}

// A read-only call whose connection breaks is checked again before it is
// repeated. A reload during the first attempt decides the case; the call stays
// one that was sent, whatever the check says.
func TestReloadSwitchRepeatedCallIsCheckedAgain(t *testing.T) {
	settings := func(url string, extra map[string]any) map[string]any {
		m := map[string]any{"url": url, "secretScan": map[string]any{"arguments": "warn"},
			"rateLimit": map[string]any{"echo": map[string]any{"calls": 1, "perMinutes": 60}}}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	has := map[string]any{"alpha": map[string]any{"servers": []string{"rep"}}}
	none := map[string]any{"alpha": map[string]any{"servers": []string{}}}
	for _, tc := range []struct {
		name   string
		bots   map[string]any
		extra  map[string]any
		path   string
		repeat bool
		logged string // the reason, only in the log
	}{
		{name: "still allowed", bots: has, extra: map[string]any{"description": "new"}, repeat: true},
		{name: "still allowed after a restart", bots: has, path: "/two", repeat: true},
		{name: "server taken away", bots: none, logged: "unknown_server"},
		{name: "server taken away with a restart", bots: none, path: "/two", logged: "unknown_server"},
		{name: "tool hidden", bots: has, extra: map[string]any{"denyTools": []string{"echo"}}, logged: "unknown_tool"},
		{name: "tool locked", bots: has, extra: map[string]any{"unlock": map[string]any{"tools": []string{"echo"}}}, logged: "locked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var e *env
			var mu sync.Mutex
			sent := 0
			onCall := func(*config.Server, string) error {
				mu.Lock()
				defer mu.Unlock()
				if sent++; sent > 1 {
					return nil
				}
				info, err := e.sv.Lookup("rep")
				if err != nil {
					return err
				}
				cfg := parseTop(t, map[string]any{"rep": settings(info.Config.URL+tc.path, tc.extra)}, tc.bots)
				if _, err := e.sv.Reload(context.WithoutCancel(t.Context()), cfg); err != nil {
					return err
				}
				e.hub.SetAccess(cfg.Access)
				return upstream.ErrTransport
			}
			logs := &syncBuffer{}
			e = newEnvWith(t, map[string]any{"@log": slog.New(slog.NewTextHandler(logs, nil)), "@top": map[string]any{"bots": map[string]any{"alpha": map[string]any{"servers": []string{"remote"}}}}},
				func(c supervisor.Connector) supervisor.Connector { return &callHook{Connector: c, onCall: onCall} })
			e.hub.log = slog.New(slog.NewTextHandler(logs, nil))
			remote, err := e.sv.Lookup("remote")
			if err != nil {
				t.Fatal(err)
			}
			start := parseTop(t, map[string]any{"rep": settings(remote.Config.URL, nil)}, has)
			if _, err := e.sv.Reload(t.Context(), start); err != nil {
				t.Fatal(err)
			}
			e.hub.SetAccess(start.Access)
			rec := &secretRecorder{}
			e.hub.opts.OnSecret = rec.on
			var events []CallEvent
			e.hub.opts.OnCall = func(ev CallEvent) { mu.Lock(); defer mu.Unlock(); events = append(events, ev) }

			args := map[string]any{"server": "rep", "tool": "echo", "arguments": map[string]any{"text": "token " + ghToken}}
			var answer string
			wantSent, wantOutcome := 1, string(CodeUpstreamError)
			if tc.repeat {
				wantSent, wantOutcome = 2, OutcomeOK
				if res := e.call(ToolCallTool, args); res.IsError {
					t.Errorf("call = %q, want it repeated and answered", text(res))
				}
			} else {
				answer = e.fails(ToolCallTool, args, CodeUpstreamError)
				if !strings.Contains(answer, "may or may not have run") || strings.Contains(answer, tc.logged) || strings.Contains(answer, "not repeated") {
					t.Errorf("answer = %q, want that the call may have run, without the reason", answer)
				}
				if got := logs.String(); !strings.Contains(got, "not repeated: "+tc.logged+":") {
					t.Errorf("the log does not name the reason %q:\n%s", tc.logged, got)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if sent != wantSent {
				t.Errorf("calls that reached the server = %d, want %d", sent, wantSent)
			}
			if len(events) != 1 || events[0].Outcome != wantOutcome || events[0].Server != "rep" {
				t.Errorf("call events = %+v, want one of server rep with outcome %q", events, wantOutcome)
			}
			if n := len(rec.events()); n != 1 {
				t.Errorf("secret warnings = %d, want 1", n)
			}
			key := ratelimit.Key{Bot: "alpha", Server: "rep", Tool: "echo"}
			if e.hub.limits.Take(key, 1, time.Hour).Allowed {
				t.Error("the call limit got the call back, want it counted: it was sent")
			}
			if reqs, err := e.store.ListRequests(t.Context(), true); err != nil || len(reqs) != 0 {
				t.Errorf("unlock requests = %v (%v), want none: the bot is not told of one", reqs, err)
			}
		})
	}
}
