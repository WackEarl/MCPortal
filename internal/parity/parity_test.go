package parity

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
)

// The fixture has the field combinations of a production mcp.json (with
// made-up values): uvx from git with secrets in env, a native binary with
// idleMinutes and capped unlocks, a node script with "unlock": true, a
// --python 3.13 server, an unpinned uvx and npx package, npx with a filter,
// HTTP with a bearer header and allowTools, plain HTTP, a secret in the
// query string, an unsupported field, type sse and a typo in unlock.
func TestFixture(t *testing.T) {
	b, err := os.ReadFile("testdata/mcp.json")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse(b, func(k string) (string, bool) { return "secret-" + k, true })
	if err != nil {
		t.Fatal(err)
	}
	type want struct {
		kind     config.Kind
		err      string
		unlock   []string
		maxMin   int
		idle     int
		filtered string // a tool name that the filter hides
	}
	wants := map[string]want{
		"calendar":    {kind: config.KindStdio, unlock: []string{"update_*", "delete_*", "move_event"}, maxMin: 240},
		"mail-read":   {kind: config.KindStdio, unlock: []string{"delete_messages", "manage_mailbox"}, maxMin: 60, idle: 15},
		"mail-send":   {kind: config.KindStdio, unlock: []string{"*"}, maxMin: 240},
		"time":        {kind: config.KindStdio},
		"fetch":       {kind: config.KindStdio},
		"files":       {kind: config.KindStdio, filtered: "write_file"},
		"notes":       {kind: config.KindStdio, idle: 240},
		"code-host":   {kind: config.KindHTTP, filtered: "create_issue"},
		"browser":     {kind: config.KindHTTP},
		"search":      {kind: config.KindHTTP},
		"legacy":      {kind: config.KindStdio},
		"old-sse":     {err: `type "sse" is not supported`},
		"typo-unlock": {err: "unlock: must be true or an object"},
	}
	if got, want := cfg.Names(), slices.Sorted(maps.Keys(wants)); !slices.Equal(got, want) {
		t.Fatalf("servers = %v, want %v", got, want)
	}
	for name, w := range wants {
		s := cfg.Servers[name]
		if w.err != "" {
			if !strings.Contains(s.Error, w.err) {
				t.Errorf("%s: error %q, want %q (the server must not be served)", name, s.Error, w.err)
			}
			continue
		}
		if s.Error != "" || s.Kind != w.kind || s.IdleMinutes != w.idle {
			t.Errorf("%s: kind %q, idle %d, error %q; want %q, %d", name, s.Kind, s.IdleMinutes, s.Error, w.kind, w.idle)
		}
		switch {
		case w.unlock == nil && s.Unlock != nil:
			t.Errorf("%s: unlock %+v, want none", name, s.Unlock)
		case w.unlock != nil && (s.Unlock == nil || !slices.Equal(s.Unlock.Tools, w.unlock) || s.Unlock.MaxMinutes != w.maxMin):
			t.Errorf("%s: unlock %+v, want %v up to %d minutes", name, s.Unlock, w.unlock, w.maxMin)
		}
		if w.filtered != "" && s.Filter().Allowed(w.filtered) {
			t.Errorf("%s: tool %s is visible, want it filtered", name, w.filtered)
		}
	}
	// Secrets are substituted, and only in env, headers and the URL.
	if got := cfg.Servers["calendar"].Env["CALDAV_PASSWORD"]; got != "secret-PARITY_CALDAV_PASSWORD" {
		t.Errorf("calendar env = %q", got)
	}
	if got := cfg.Servers["code-host"].Headers["Authorization"]; got != "Bearer secret-PARITY_CODE_TOKEN" {
		t.Errorf("code-host header = %q", got)
	}
	if got := cfg.Servers["search"].URL; !strings.HasSuffix(got, "?key=secret-PARITY_SEARCH_KEY") {
		t.Errorf("search url = %q", got)
	}
	wantWarnings := []string{
		`server "fetch": package is not pinned to a version`,
		`server "legacy": field "keepAlive" is not supported and ignored`,
		`server "notes": package is not pinned to a version`,
	}
	if !slices.Equal(cfg.Warnings, wantWarnings) {
		t.Errorf("warnings = %q, want %q", cfg.Warnings, wantWarnings)
	}
}

// fakeHub is a hub with the meta-tools of the previous hub, answering from
// fixed data.
type fakeHub struct {
	servers []map[string]any
	tools   map[string][]map[string]any
	calls   map[string]*mcp.CallToolResult // "server.tool"
	// args of the meta-tools: name -> properties, required
	props    map[string][]string
	required map[string][]string
	skip     string // a meta-tool that the hub does not offer
}

func previousHub() *fakeHub {
	ro := map[string]any{"readOnlyHint": true}
	return &fakeHub{
		servers: []map[string]any{
			{"name": "calendar", "description": "CalDAV calendars", "status": "up", "toolCount": 3, "locked": true, "lockedTools": []string{"update_*", "delete_*"}},
			{"name": "time", "description": "time", "status": "up", "toolCount": 2},
			{"name": "fetch", "description": "fetch", "status": "sleeping", "toolCount": 1},
		},
		tools: map[string][]map[string]any{
			"calendar": {{"name": "list_events", "description": "Lists events", "annotations": ro, "hasOutputSchema": true}, {"name": "update_event", "hasOutputSchema": false}, {"name": "delete_event", "hasOutputSchema": false}},
			"time":     {{"name": "get_current_time", "description": "Now", "hasOutputSchema": true}, {"name": "convert_time", "hasOutputSchema": true}},
		},
		calls: map[string]*mcp.CallToolResult{
			"time.get_current_time": {Content: []mcp.Content{&mcp.TextContent{Text: "12:00"}}, StructuredContent: map[string]any{"datetime": "12:00", "timezone": "UTC"}},
		},
		props: map[string][]string{
			"list_servers": nil, "list_tools": {"server"}, "get_tool_schema": {"server", "tool"},
			"call_tool": {"server", "tool", "arguments"}, "wake_server": {"server"}, "sleep_server": {"server"},
			"request_unlock": {"server"}, "lock_server": {"server"},
		},
		required: map[string][]string{
			"list_tools": {"server"}, "get_tool_schema": {"server", "tool"}, "call_tool": {"server", "tool"},
			"wake_server": {"server"}, "sleep_server": {"server"}, "request_unlock": {"server"}, "lock_server": {"server"},
		},
	}
}

func (f *fakeHub) clone() *fakeHub {
	var c fakeHub
	b, _ := json.Marshal(map[string]any{"s": f.servers, "t": f.tools, "p": f.props, "r": f.required})
	var m struct {
		S []map[string]any            `json:"s"`
		T map[string][]map[string]any `json:"t"`
		P map[string][]string         `json:"p"`
		R map[string][]string         `json:"r"`
	}
	_ = json.Unmarshal(b, &m)
	c.servers, c.tools, c.props, c.required = m.S, m.T, m.P, m.R
	c.calls = maps.Clone(f.calls)
	return &c
}

func structured(v any) *mcp.CallToolResult {
	b, _ := json.Marshal(v)
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}, StructuredContent: json.RawMessage(b)}
}

func (f *fakeHub) serve(t *testing.T) Endpoint {
	t.Helper()
	s := mcp.NewServer(&mcp.Implementation{Name: "fake-hub", Version: "1"}, nil)
	for name, props := range f.props {
		if name == f.skip {
			continue
		}
		p := map[string]any{}
		for _, k := range props {
			p[k] = map[string]any{"type": "string"}
		}
		if slices.Contains(props, "arguments") {
			p["arguments"] = map[string]any{"type": "object"}
		}
		schema := map[string]any{"type": "object", "properties": p}
		if r := f.required[name]; len(r) > 0 {
			schema["required"] = r
		}
		s.AddTool(&mcp.Tool{Name: name, InputSchema: schema}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			// A hub validates the arguments of its meta-tools as a record: a
			// JSON null is refused.
			if string(req.Params.Arguments) == "null" {
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "invalid_type: expected record, received null"}}}, nil
			}
			var a struct{ Server, Tool string }
			_ = json.Unmarshal(req.Params.Arguments, &a)
			switch name {
			case "list_servers":
				return structured(map[string]any{"servers": f.servers}), nil
			case "list_tools":
				return structured(map[string]any{"server": a.Server, "tools": f.tools[a.Server]}), nil
			case "call_tool":
				if r, ok := f.calls[a.Server+"."+a.Tool]; ok {
					return r, nil
				}
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "unknown_tool: no"}}}, nil
			}
			return structured(map[string]any{}), nil
		})
	}
	var token string
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	token = "token-" + t.Name()
	return Endpoint{URL: ts.URL, Token: token}
}

func levels(fs []Finding) map[string]Level {
	m := map[string]Level{}
	for _, f := range fs {
		key := f.Area + ": " + f.Detail
		m[key] = f.Level
	}
	return m
}

func wantFinding(t *testing.T, fs []Finding, level Level, area, detail string) {
	t.Helper()
	for _, f := range fs {
		if f.Level == level && f.Area == area && strings.Contains(f.Detail, detail) {
			return
		}
	}
	t.Errorf("no %s finding %q in %q; findings:\n%v", level, area, detail, levels(fs))
}

func TestSameHubs(t *testing.T) {
	prev := previousHub()
	fs, err := Run(t.Context(), Options{
		Previous: prev.serve(t), Next: prev.clone().serve(t),
		Calls: []Call{{Server: "time", Tool: "get_current_time", Arguments: map[string]any{"timezone": "UTC"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if Differs(fs) {
		t.Errorf("Differs() = true:\n%v", levels(fs))
	}
	wantFinding(t, fs, Same, "meta-tools", "call_tool")
	wantFinding(t, fs, Same, "servers", "calendar")
	wantFinding(t, fs, Same, "tools calendar", "3 tools")
	wantFinding(t, fs, Same, "call time.get_current_time", "same result")
	for _, f := range fs {
		if f.Area == "tools fetch" {
			t.Errorf("tools of a sleeping server compared without AllTools: %+v", f)
		}
	}
}

func TestDifferences(t *testing.T) {
	prev := previousHub()
	next := prev.clone()
	next.skip = "sleep_server"
	next.props["request_unlock"] = []string{"server", "minutes", "tool"}
	next.required["list_tools"] = []string{"server", "verbose"}
	next.props["list_tools"] = []string{"server", "verbose"}
	next.servers = []map[string]any{
		{"name": "calendar", "description": "Calendars", "status": "up", "toolCount": 3, "locked": true, "lockedTools": []string{"delete_*"}},
		{"name": "time", "description": "time", "status": "up"},
		{"name": "extra", "description": "new", "status": "sleeping"},
	}
	next.tools["calendar"] = []map[string]any{
		{"name": "list_events", "description": "Lists all events", "annotations": map[string]any{"readOnlyHint": false}, "hasOutputSchema": true},
		{"name": "update_event", "hasOutputSchema": true},
		{"name": "create_event", "hasOutputSchema": false},
	}
	next.calls["time.get_current_time"] = &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "server_down: no"}}}
	fs, err := Run(t.Context(), Options{
		Previous: prev.serve(t), Next: next.serve(t), AllTools: true,
		Calls: []Call{{Server: "time", Tool: "get_current_time"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !Differs(fs) {
		t.Fatal("Differs() = false")
	}
	wantFinding(t, fs, Diff, "meta-tools", "sleep_server is missing")
	wantFinding(t, fs, Diff, "meta-tools", `list_tools: argument "verbose" is now required`)
	wantFinding(t, fs, Info, "meta-tools", "request_unlock: new optional arguments minutes, tool")
	wantFinding(t, fs, Diff, "servers", "calendar: locked tools [delete_*], were [delete_* update_*]")
	wantFinding(t, fs, Diff, "servers", "fetch is missing")
	wantFinding(t, fs, Info, "servers", "extra is new")
	wantFinding(t, fs, Info, "servers", "time: tool count unknown until its first start")
	wantFinding(t, fs, Diff, "tools calendar", "list_events: other annotations")
	wantFinding(t, fs, Diff, "tools calendar", "update_event: hasOutputSchema true, was false")
	wantFinding(t, fs, Diff, "tools calendar", "delete_event is missing")
	wantFinding(t, fs, Diff, "tools calendar", "create_event is new")
	wantFinding(t, fs, Diff, "call time.get_current_time", "isError true (server_down: no), was false")
}

func TestUnreachableHub(t *testing.T) {
	prev := previousHub().serve(t)
	bad := prev
	bad.Token = "wrong"
	if _, err := Run(t.Context(), Options{Previous: prev, Next: bad}); err == nil || !strings.Contains(err.Error(), "MCPortal:") {
		t.Errorf("Run() with a wrong token error = %v, want an MCPortal connection error", err)
	}
}

// A meta-tool without arguments is called with an empty record: a hub
// refuses a JSON null.
func TestCallJSONWithoutArgumentsSendsRecord(t *testing.T) {
	ep := previousHub().serve(t)
	cs, err := connect(t.Context(), nil, ep)
	if err != nil {
		t.Fatalf("connect() error = %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	var out struct {
		Servers []serverEntry `json:"servers"`
	}
	if err := callJSON(t.Context(), cs, "list_servers", nil, &out); err != nil {
		t.Fatalf("callJSON(list_servers, nil) error = %v", err)
	}
	if len(out.Servers) == 0 {
		t.Error("callJSON(list_servers, nil) returned no servers")
	}
}
