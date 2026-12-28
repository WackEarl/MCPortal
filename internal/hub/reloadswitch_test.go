package hub

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/supervisor"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

// callsAt counts the calls that reached a server by the end of its URL and the
// tool.
type callsAt struct {
	mu  sync.Mutex
	got []string
}

func (c *callsAt) onCall(srv *config.Server, tool string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.got = append(c.got, srv.URL[strings.LastIndex(srv.URL, "/"):]+" "+tool)
	return nil
}

func (c *callsAt) count(call string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, g := range c.got {
		if g == call {
			n++
		}
	}
	return n
}

// newSwitchEnv is an env that counts the calls that reach a server, with the
// address of its HTTP server.
func newSwitchEnv(t *testing.T) (*env, *callsAt, string) {
	t.Helper()
	calls := &callsAt{}
	e := newEnvWith(t, nil, func(c supervisor.Connector) supervisor.Connector {
		return &callHook{Connector: c, onCall: calls.onCall}
	})
	info, err := e.sv.Lookup("remote")
	if err != nil {
		t.Fatal(err)
	}
	return e, calls, info.Config.URL
}

func (e *env) load(cfg *config.Config) {
	e.t.Helper()
	if _, err := e.sv.Reload(e.t.Context(), cfg); err != nil {
		e.t.Fatal(err)
	}
	e.hub.SetAccess(cfg.Access)
}

func botServers(names ...string) map[string]any {
	return map[string]any{"servers": append([]string{}, names...)}
}

func echoAt(server string) map[string]any {
	return map[string]any{"server": server, "tool": "echo", "arguments": map[string]any{"text": "x"}}
}

// A bot that gets a server that the same reload restarts reaches only the new
// session: when the new access lists are in force alone, the actor has switched.
func TestReloadSwitchNewRightGetsTheNewSession(t *testing.T) {
	e, calls, url := newSwitchEnv(t)
	e.load(parseTop(t, map[string]any{"z": map[string]any{"url": url + "/one"}},
		map[string]any{"alpha": botServers(), "beta": botServers("z")}))
	var out any
	if res := e.clientFor("beta").call(ToolCallTool, echoAt("z")); res.IsError {
		t.Fatalf("call of beta failed: %s", text(res))
	}
	e.fails(ToolCallTool, echoAt("z"), CodeUnknownServer)

	next := parseTop(t, map[string]any{"z": map[string]any{"url": url + "/two"}},
		map[string]any{"alpha": botServers("z"), "beta": botServers("z")})
	e.hub.NarrowAccess(next.Access)
	_, err := e.sv.ReloadWith(t.Context(), next, func() {
		// Runs on another goroutine than the test: no Fatal here.
		if e.hub.Allows("alpha", "z") {
			t.Error("alpha may use z before the new lists are in force alone")
		}
		e.hub.SetAccess(next.Access)
		if res, err := e.client.CallTool(t.Context(), &mcp.CallToolParams{Name: ToolCallTool, Arguments: echoAt("z")}); err != nil || res.IsError {
			t.Errorf("call right after the switch = %v, %v, want it to pass", res, err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if one, two := calls.count("/one echo"), calls.count("/two echo"); one != 1 || two != 1 {
		t.Errorf("calls at /one = %d, at /two = %d, want only the one of beta at /one and the one of alpha at /two", one, two)
	}
	e.ok(ToolListServers, map[string]any{}, &out)
}

// Servers with bot variables: once the servers have their new settings and
// before the new access lists are in force alone, a bot may use what both
// configs allow, and nothing else.
func TestReloadSwitchBotVariables(t *testing.T) {
	e, calls, url := newSwitchEnv(t)
	deny := map[string]any{"denyTools": []string{"echo"}}
	srv := func(name string, extra map[string]any) map[string]any {
		m := map[string]any{"url": url + "/${bot.name}-" + name}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	e.load(parseTop(t,
		map[string]any{"lost": srv("lost", deny), "gained": srv("gained", nil), "kept": srv("kept", nil)},
		map[string]any{"alpha": botServers("lost", "kept")}))
	// The bot has its instances before the reload.
	for _, name := range []string{"lost", "kept"} {
		e.ok(ToolWakeServer, map[string]any{"server": name}, new(any))
	}
	probe := func(when string, server string, want Code) {
		res, err := e.client.CallTool(context.WithoutCancel(t.Context()), &mcp.CallToolParams{Name: ToolCallTool, Arguments: echoAt(server)})
		if err != nil {
			t.Errorf("%s: %v", when, err)
			return
		}
		if got := text(res); res.IsError != (want != "") || want != "" && !strings.HasPrefix(got, string(want)+": ") {
			t.Errorf("%s: %s/echo = %q, want code %q", when, server, got, want)
		}
	}
	probe("before", "lost", CodeUnknownTool)
	probe("before", "gained", CodeUnknownServer)

	next := parseTop(t,
		map[string]any{"lost": srv("lost", nil), "gained": srv("gained", deny), "kept": srv("kept", map[string]any{"description": "new"})},
		map[string]any{"alpha": botServers("gained", "kept")})
	e.hub.NarrowAccess(next.Access)
	probe("lists narrowed", "lost", CodeUnknownServer)
	probe("lists narrowed", "gained", CodeUnknownServer)
	probe("lists narrowed", "kept", "")
	if _, err := e.sv.ReloadWith(t.Context(), next, func() {
		probe("servers switched", "lost", CodeUnknownServer)
		probe("servers switched", "gained", CodeUnknownServer)
		probe("servers switched", "kept", "")
		e.hub.SetAccess(next.Access)
		probe("lists switched", "lost", CodeUnknownServer)
		probe("lists switched", "gained", CodeUnknownTool)
		probe("lists switched", "kept", "")
	}); err != nil {
		t.Fatal(err)
	}
	if l, g := calls.count("/alpha-lost echo"), calls.count("/alpha-gained echo"); l != 0 || g != 0 {
		t.Errorf("calls that reached lost = %d, gained = %d, want none", l, g)
	}
	if n := calls.count("/alpha-kept echo"); n != 3 {
		t.Errorf("calls that reached kept = %d, want 3", n)
	}
}

// lookupHook runs before and after once around the next lookup of a server or
// of all servers.
type lookupHook struct {
	Backend
	before, after func()
}

func (l *lookupHook) around(read func()) {
	before, after := l.before, l.after
	l.before, l.after = nil, nil
	if before != nil {
		before()
	}
	read()
	if after != nil {
		after()
	}
}

func (l *lookupHook) LookupFor(bot, name string) (info supervisor.Info, err error) {
	l.around(func() { info, err = l.Backend.LookupFor(bot, name) })
	return info, err
}

func (l *lookupHook) ListFor(bot string) (infos []supervisor.Info) {
	l.around(func() { infos = l.Backend.ListFor(bot) })
	return infos
}

// A whole reload that falls between reading the access lists and reading the
// settings of a server is noticed: both are read again, so that a decision never
// combines the two configs. The server sleeps, so a call that got past the first
// check would start it.
func TestReloadSwitchWhileAServerIsLookedUp(t *testing.T) {
	cmd, args := fakemcp.StdioCommand()
	z := func(extra map[string]any) map[string]any {
		m := map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv()}
		for k, v := range extra {
			m[k] = v
		}
		return map[string]any{"z": m}
	}
	deny := map[string]any{"denyTools": []string{"echo"}}
	has, none := map[string]any{"alpha": botServers("z")}, map[string]any{"alpha": botServers()}
	for _, tc := range []struct {
		name             string
		old, next        map[string]any
		oldBots, newBots map[string]any
		want             Code
	}{
		{"server gained and tool hidden", z(nil), z(deny), none, has, CodeUnknownTool},
		{"server lost and tool opened", z(deny), z(nil), has, none, CodeUnknownServer},
	} {
		for _, place := range []string{"before", "after"} {
			t.Run(tc.name+", "+place+" the settings are read", func(t *testing.T) {
				var hook *startHook
				e := newEnvWith(t, nil, func(c supervisor.Connector) supervisor.Connector {
					hook = &startHook{Connector: c, server: "z"}
					return hook
				})
				lookup := &lookupHook{Backend: e.hub.b}
				e.hub.b = lookup
				old, next := parseTop(t, tc.old, tc.oldBots), parseTop(t, tc.next, tc.newBots)
				arm := func() {
					e.load(old)
					reload := func() {
						e.hub.NarrowAccess(next.Access)
						if _, err := e.sv.ReloadWith(context.WithoutCancel(t.Context()), next, func() { e.hub.SetAccess(next.Access) }); err != nil {
							t.Error(err)
						}
					}
					if place == "before" {
						lookup.before = reload
					} else {
						lookup.after = reload
					}
				}

				arm()
				e.fails(ToolCallTool, echoAt("z"), tc.want)
				if n := hook.starts.Load(); n != 0 {
					t.Errorf("the server was started %d times, want the call refused before that", n)
				}

				arm()
				var list struct {
					Servers []serverEntry `json:"servers"`
				}
				e.ok(ToolListServers, map[string]any{}, &list)
				if got, want := len(list.Servers), map[Code]int{CodeUnknownTool: 1, CodeUnknownServer: 0}[tc.want]; got != want {
					t.Errorf("list_servers shows %d servers, want the %d of the new config", got, want)
				}
			})
		}
	}
}

// Between NarrowAccess and SetAccess both lists have to allow a server and a
// tool; a narrowing that is not finished is not widened by the next one.
func TestReloadSwitchNarrowedListsAllowWhatAllAllow(t *testing.T) {
	h := New(nil, Options{})
	if !h.Allows("alpha", "local") {
		t.Error("a hub without lists refuses a server")
	}
	h.SetAccess(accessOf(t, `{"alpha": {"servers": ["local", "mail"], "tools": {"local": {"denyTools": ["echo"]}}}}`))
	next := accessOf(t, `{"alpha": {"servers": ["local", "remote"], "tools": {"local": {"denyTools": ["env"]}}}}`)
	h.NarrowAccess(next)
	check := func(when string, servers, tools string) {
		t.Helper()
		var s, f []string
		for _, name := range []string{"local", "mail", "remote"} {
			if h.Allows("alpha", name) {
				s = append(s, name)
			}
		}
		for _, name := range []string{"echo", "env", "slow"} {
			if h.access.Load().tools("alpha", "local").Allowed(name) {
				f = append(f, name)
			}
		}
		if got := strings.Join(s, " "); got != servers {
			t.Errorf("%s: servers = %q, want %q", when, got, servers)
		}
		if got := strings.Join(f, " "); got != tools {
			t.Errorf("%s: tools of local = %q, want %q", when, got, tools)
		}
	}
	check("narrowed", "local", "slow")
	h.NarrowAccess(accessOf(t, `{"alpha": {"servers": ["local", "mail", "remote"]}}`))
	check("narrowed twice", "local", "slow")
	h.SetAccess(next)
	check("switched", "local remote", "echo slow")
}
