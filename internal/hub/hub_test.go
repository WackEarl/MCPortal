package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/files"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/supervisor"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
	"github.com/WackEarl/mcportal/internal/unlock"
	"github.com/WackEarl/mcportal/internal/upstream"
)

func TestMain(m *testing.M) {
	fakemcp.MaybeRunStdio(context.Background())
	os.Exit(m.Run())
}

type env struct {
	t      *testing.T
	sv     *supervisor.Supervisor
	hub    *Hub
	unlock *unlock.Service
	spy    *retrySpy
	store  *store.Store
	url    string
	client *mcp.ClientSession // bot "alpha"
}

// botHeader names the bot in tests; authentication sets it in production.
const botHeader = "X-Test-Bot"

func withTestBot(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bot := r.Header.Get(botHeader)
		if bot == "" {
			bot = "alpha"
		}
		next.ServeHTTP(w, r.WithContext(auth.WithBot(r.Context(), bot)))
	})
}

type botTransport struct{ bot string }

func (b botTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set(botHeader, b.bot)
	return http.DefaultTransport.RoundTrip(r)
}

// retrySpy records whether the last call_tool was marked as never to be
// repeated.
type retrySpy struct {
	Backend
	mu      sync.Mutex
	noRetry []bool
}

func (s *retrySpy) Call(ctx context.Context, name, tool string, args any) (*mcp.CallToolResult, error) {
	s.mu.Lock()
	s.noRetry = append(s.noRetry, supervisor.NoRetry(ctx))
	s.mu.Unlock()
	return s.Backend.Call(ctx, name, tool, args)
}

func (s *retrySpy) last() (noRetry, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.noRetry) == 0 {
		return false, false
	}
	return s.noRetry[len(s.noRetry)-1], true
}

// clientFor connects to /hub as bot.
func (e *env) clientFor(bot string) *env {
	e.t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: bot, Version: "1"}, nil)
	cs, err := client.Connect(e.t.Context(), &mcp.StreamableClientTransport{
		Endpoint: e.url, MaxRetries: -1, HTTPClient: &http.Client{Transport: botTransport{bot}},
	}, nil)
	if err != nil {
		e.t.Fatalf("connect as %s: %v", bot, err)
	}
	e.t.Cleanup(func() { cs.Close() })
	other := *e
	other.client = cs
	return &other
}

// newEnv starts a supervisor with real upstreams, the hub behind httptest
// and an MCP client connected to /hub.
func newEnv(t *testing.T, extra map[string]any) *env {
	t.Helper()
	return newEnvWith(t, extra, nil)
}

// newEnvWith is newEnv with the connector of the supervisor wrapped by wrap,
// for tests that need a server whose start fails.
func newEnvWith(t *testing.T, extra map[string]any, wrap func(supervisor.Connector) supervisor.Connector) *env {
	t.Helper()
	return newEnvClock(t, extra, wrap, nil)
}

// newEnvClock is newEnvWith with the clock of the store and the unlock service
// (nil: the real one), for tests that let an approval expire.
func newEnvClock(t *testing.T, extra map[string]any, wrap func(supervisor.Connector) supervisor.Connector, clk clock.Clock) *env {
	t.Helper()
	up := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return fakemcp.NewServer() }, nil))
	t.Cleanup(up.Close)
	cmd, args := fakemcp.StdioCommand()
	servers := map[string]any{
		"local":    map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(), "description": "Local fake", "denyTools": []string{"get_secret"}},
		"remote":   map[string]any{"url": up.URL},
		"mail":     map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(), "unlock": map[string]any{"tools": []string{"send_*"}}},
		"broken":   map[string]any{"command": "x", "unlock": map[string]any{"typo": true}},
		"filtered": map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(), "allowTools": []string{"echo"}},
	}
	// "@top" (more top-level fields of the config: roles, bots, ...) and
	// "@secrets" (the secrets directory) are no servers. With "@top" the hub gets
	// the access lists of the config.
	top, withTop := extra["@top"].(map[string]any)
	var parseOpts []config.Option
	if dir, ok := extra["@secrets"].(string); ok {
		parseOpts = append(parseOpts, config.WithSecretsDir(dir))
	}
	maxInstances, _ := extra["@instances"].(int)
	logger, _ := extra["@log"].(*slog.Logger)
	fileStore, _ := extra["@files"].(*files.Store)
	extra = maps.Clone(extra)
	delete(extra, "@files")
	delete(extra, "@log")
	delete(extra, "@instances")
	delete(extra, "@top")
	delete(extra, "@secrets")
	maps.Copy(servers, extra)
	all := map[string]any{"mcpServers": servers}
	maps.Copy(all, top)
	js, _ := json.Marshal(all)
	cfg, err := config.Parse(js, os.LookupEnv, parseOpts...)
	if err != nil {
		t.Fatal(err)
	}
	conn := supervisor.Upstream(upstream.NewConnector(upstream.Options{Grace: time.Second, Logger: logger}))
	if wrap != nil {
		conn = wrap(conn)
	}
	sv := supervisor.New(supervisor.Options{Connector: conn, MaxBotInstances: maxInstances, Logger: logger})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- sv.Run(ctx, cfg) }()
	t.Cleanup(func() { cancel(); <-done })
	if err := sv.WaitReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), t.TempDir(), clk)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	us := unlock.New(unlock.Options{Store: st, Clock: clk, Limits: func(server string) (int, bool) {
		info, err := sv.Info(server)
		if err != nil || info.Config.Unlock == nil {
			return 0, false
		}
		return info.Config.Unlock.MaxMinutes, true
	}, ToolLocked: func(server, tool string) bool {
		info, err := sv.Info(server)
		return err == nil && info.Config.Error == "" && info.Lockable(tool)
	}})
	spy := &retrySpy{Backend: sv}
	h := New(spy, Options{Version: "test", MaxBodyBytes: 1 << 20, Unlocker: us, Files: fileStore,
		UnlockPage: func(_ context.Context, id string) string { return "https://portal.example/unlock/r/" + id }})
	h.SetUnlockVisible(cfg.HasUnlock())
	if withTop {
		h.SetAccess(cfg.Access)
	}
	ts := httptest.NewServer(withTestBot(h.Handler()))
	t.Cleanup(ts.Close)
	client := mcp.NewClient(&mcp.Implementation{Name: "test-bot", Version: "1"}, nil)
	cs, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: ts.URL, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatalf("connect to /hub: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	return &env{t: t, sv: sv, hub: h, unlock: us, spy: spy, store: st, url: ts.URL, client: cs}
}

func (e *env) call(name string, args map[string]any) *mcp.CallToolResult {
	e.t.Helper()
	res, err := e.client.CallTool(e.t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		e.t.Fatalf("CallTool(%s) error = %v", name, err)
	}
	return res
}

// ok decodes a successful structured result.
func (e *env) ok(name string, args map[string]any, out any) {
	e.t.Helper()
	res := e.call(name, args)
	if res.IsError {
		e.t.Fatalf("%s(%v) failed: %s", name, args, text(res))
	}
	data, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(data, out); err != nil {
		e.t.Fatalf("%s(%v) structured content: %v", name, args, err)
	}
	var fromText any
	if err := json.Unmarshal([]byte(text(res)), &fromText); err != nil {
		e.t.Errorf("%s(%v) text content is not JSON: %v", name, args, err)
	}
}

// fails asserts an error result with code.
func (e *env) fails(name string, args map[string]any, code Code) string {
	e.t.Helper()
	res := e.call(name, args)
	if !res.IsError {
		e.t.Fatalf("%s(%v) succeeded, want error %s", name, args, code)
	}
	var p errorPayload
	data, _ := json.Marshal(res.StructuredContent)
	_ = json.Unmarshal(data, &p)
	if p.Code != code || !strings.HasPrefix(text(res), string(code)+": ") {
		e.t.Errorf("%s(%v) = %q (code %q), want code %q", name, args, text(res), p.Code, code)
	}
	return text(res)
}

func text(res *mcp.CallToolResult) string {
	if len(res.Content) == 0 {
		return ""
	}
	if tc, ok := res.Content[0].(*mcp.TextContent); ok {
		return tc.Text
	}
	return ""
}

func TestToolList(t *testing.T) {
	e := newEnv(t, nil)
	res, err := e.client.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	want := "call_tool,get_tool_schema,list_servers,list_tools,lock_server,request_unlock,sleep_server,wake_server"
	if got := strings.Join(sortedCopy(names), ","); got != want {
		t.Errorf("tools = %s, want %s", got, want)
	}
	e.hub.SetUnlockVisible(false)
	res, _ = e.client.ListTools(t.Context(), nil)
	for _, tool := range res.Tools {
		if tool.Name == ToolRequestUnlock {
			t.Error("request_unlock listed without any locked server")
		}
	}
}

func TestToolListAlwaysLoad(t *testing.T) {
	e := newEnv(t, nil)
	loaded := map[string]bool{"list_servers": true, "list_tools": true, "get_tool_schema": true, "call_tool": true}
	// With all eight tools, without request_unlock, and with it again.
	for _, step := range []struct {
		visible bool
		tools   int
	}{{true, 8}, {false, 7}, {true, 8}} {
		e.hub.SetUnlockVisible(step.visible)
		res, err := e.client.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Tools) != step.tools {
			t.Fatalf("unlock visible %v: %d tools, want %d", step.visible, len(res.Tools), step.tools)
		}
		for _, tool := range res.Tools {
			v, ok := tool.Meta["anthropic/alwaysLoad"]
			if loaded[tool.Name] && v != true {
				t.Errorf("%s: alwaysLoad = %v, want true", tool.Name, v)
			}
			if !loaded[tool.Name] && ok {
				t.Errorf("%s: has alwaysLoad", tool.Name)
			}
		}
	}
}

func sortedCopy(s []string) []string {
	out := append([]string(nil), s...)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

type listServersOut struct {
	Servers []serverEntry `json:"servers"`
}

func TestListServersNeverWakes(t *testing.T) {
	e := newEnv(t, nil)
	var out listServersOut
	e.ok(ToolListServers, nil, &out)
	byName := map[string]serverEntry{}
	for _, s := range out.Servers {
		byName[s.Name] = s
	}
	if len(byName) != 5 {
		t.Fatalf("list_servers returned %d servers, want 5", len(byName))
	}
	if s := byName["local"]; s.Description != "Local fake" || s.Status != "sleeping" || s.ToolCount != nil {
		t.Errorf("local = %+v, want description, sleeping and no tool count yet", s)
	}
	if s := byName["remote"]; s.Description != "remote" {
		t.Errorf("remote description = %q, want the server name", s.Description)
	}
	if s := byName["broken"]; s.Status != "config_error" || s.Error == "" {
		t.Errorf("broken = %+v, want config_error with a reason", s)
	}
	if s := byName["mail"]; !s.Locked || len(s.LockedTools) != 1 {
		t.Errorf("mail = %+v, want locked send_*", s)
	}
	if info, _ := e.sv.Info("local"); info.Status != supervisor.StatusSleeping {
		t.Errorf("list_servers woke local: status %q", info.Status)
	}
}

func TestListToolsAndSchema(t *testing.T) {
	e := newEnv(t, nil)
	var out struct {
		Tools []toolEntry `json:"tools"`
	}
	e.ok(ToolListTools, map[string]any{"server": "local"}, &out)
	names := map[string]toolEntry{}
	for _, tool := range out.Tools {
		names[tool.Name] = tool
	}
	if _, ok := names["get_secret"]; ok {
		t.Error("denied tool get_secret is listed")
	}
	if got := names["echo"].Description; got != "Echo text." {
		t.Errorf("echo description = %q, want the first line only", got)
	}
	if a := names["read_status"].Annotations; a == nil || !a.ReadOnlyHint {
		t.Errorf("read_status annotations = %+v, want readOnlyHint", a)
	}
	var schema map[string]any
	e.ok(ToolGetToolSchema, map[string]any{"server": "local", "tool": "echo"}, &schema)
	if schema["description"] != "Echo text.\nSecond line." || schema["inputSchema"] == nil {
		t.Errorf("get_tool_schema(echo) = %v, want full description and input schema", schema)
	}
	e.fails(ToolGetToolSchema, map[string]any{"server": "local", "tool": "get_secret"}, CodeUnknownTool)
	e.fails(ToolGetToolSchema, map[string]any{"server": "local", "tool": "nope"}, CodeUnknownTool)

	var listed listServersOut
	e.ok(ToolListServers, nil, &listed)
	for _, s := range listed.Servers {
		if s.Name == "local" && (s.ToolCount == nil || *s.ToolCount != len(out.Tools)) {
			t.Errorf("toolCount of local = %v, want %d (filtered)", s.ToolCount, len(out.Tools))
		}
	}
}

func TestCallTool(t *testing.T) {
	e := newEnv(t, nil)
	for _, server := range []string{"local", "remote"} {
		res := e.call(ToolCallTool, map[string]any{"server": server, "tool": "echo", "arguments": map[string]any{"text": "hi " + server}})
		if res.IsError || text(res) != "hi "+server {
			t.Errorf("call_tool(%s, echo) = %q (error %v)", server, text(res), res.IsError)
		}
	}
	// Upstream tool errors pass through unchanged.
	res := e.call(ToolCallTool, map[string]any{"server": "local", "tool": "fail"})
	if !res.IsError || text(res) != "it failed" {
		t.Errorf("call_tool(fail) = %q (error %v), want the upstream error unchanged", text(res), res.IsError)
	}
	e.fails(ToolCallTool, map[string]any{"server": "nope", "tool": "echo"}, CodeUnknownServer)
	e.fails(ToolCallTool, map[string]any{"server": "local"}, CodeInvalidArguments)
	e.fails(ToolCallTool, map[string]any{"server": "local", "tool": "echo", "arguments": []any{1}}, CodeInvalidArguments)
	e.fails(ToolCallTool, map[string]any{"server": "broken", "tool": "echo"}, CodeConfigError)
	e.fails(ToolCallTool, map[string]any{"server": "local", "tool": "no_such_tool"}, CodeUnknownTool)
}

func TestFilterAndLockActBeforeWake(t *testing.T) {
	e := newEnv(t, nil)
	e.fails(ToolCallTool, map[string]any{"server": "filtered", "tool": "env"}, CodeUnknownTool)
	msg := e.fails(ToolCallTool, map[string]any{"server": "mail", "tool": "send_mail"}, CodeLocked)
	if !strings.Contains(msg, "tell the operator the code") {
		t.Errorf("locked message = %q, want a clear hint", msg)
	}
	for _, name := range []string{"filtered", "mail"} {
		if info, _ := e.sv.Info(name); info.Status != supervisor.StatusSleeping {
			t.Errorf("server %q status = %q, want sleeping (no wake before filter and gate)", name, info.Status)
		}
	}
	// Unlocked tools of a locked server work.
	res := e.call(ToolCallTool, map[string]any{"server": "mail", "tool": "echo", "arguments": map[string]any{"text": "x"}})
	if res.IsError {
		t.Errorf("call_tool(mail, echo) failed: %s", text(res))
	}
	e.fails(ToolRequestUnlock, map[string]any{"server": "nope"}, CodeUnknownServer)
	e.fails(ToolRequestUnlock, map[string]any{"server": "local"}, CodeInvalidArguments)
	e.fails(ToolRequestUnlock, map[string]any{"server": "mail", "minutes": 241}, CodeInvalidArguments)
	e.fails(ToolRequestUnlock, map[string]any{"server": "mail", "tool": "a b"}, CodeInvalidArguments)
}

func TestWakeAndSleep(t *testing.T) {
	e := newEnv(t, nil)
	var out map[string]any
	e.ok(ToolWakeServer, map[string]any{"server": "local"}, &out)
	if out["status"] != "up" {
		t.Errorf("wake_server status = %q, want up", out["status"])
	}
	e.ok(ToolSleepServer, map[string]any{"server": "local"}, &out)
	if out["status"] != "sleeping" {
		t.Errorf("sleep_server status = %q, want sleeping", out["status"])
	}
	e.fails(ToolWakeServer, map[string]any{"server": "remote"}, CodeInvalidArguments)
	e.fails(ToolWakeServer, map[string]any{"server": "broken"}, CodeConfigError)
	e.fails(ToolSleepServer, map[string]any{"server": "nope"}, CodeUnknownServer)
	e.fails(ToolWakeServer, nil, CodeInvalidArguments)
}

func TestServerDown(t *testing.T) {
	e := newEnv(t, map[string]any{"dead": map[string]any{"command": "/nonexistent/server"}})
	msg := e.fails(ToolCallTool, map[string]any{"server": "dead", "tool": "x"}, CodeServerDown)
	if strings.Contains(msg, "/nonexistent") {
		t.Errorf("error %q leaks a path", msg)
	}
}

func TestCrashDuringCall(t *testing.T) {
	e := newEnv(t, nil)
	e.fails(ToolCallTool, map[string]any{"server": "local", "tool": "crash"}, CodeUpstreamError)
	res := e.call(ToolCallTool, map[string]any{"server": "local", "tool": "echo", "arguments": map[string]any{"text": "back"}})
	if res.IsError || text(res) != "back" {
		t.Errorf("call after crash = %q, want a fresh start", text(res))
	}
}

func TestBodyLimit(t *testing.T) {
	e := newEnv(t, nil)
	big := strings.Repeat("x", 2<<20)
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"call_tool","arguments":{"server":"local","tool":"echo","arguments":{"text":%q}}}}`, big)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, e.url, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body status = %d, want 413", resp.StatusCode)
	}
}

func TestMapError(t *testing.T) {
	ctx := t.Context()
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	tests := []struct {
		err       error
		cancelled bool // the request context is cancelled
		want      Code
	}{
		{supervisor.ErrUnknownServer, false, CodeUnknownServer},
		{supervisor.ErrConfig, false, CodeConfigError},
		{supervisor.ErrWakeTimeout, false, CodeWakeTimeout},
		{fmt.Errorf("%w: \"emulator\"", supervisor.ErrWakeConflict), false, CodeWakeConflict},
		{supervisor.ErrServerDown, false, CodeServerDown},
		{supervisor.ErrStopped, false, CodeServerDown},
		{supervisor.ErrServerRemoved, false, CodeServerDown},
		{fmt.Errorf("x: %w", supervisor.ErrCallInterrupted), false, CodeUpstreamError},
		{upstream.ErrCallTimeout, false, CodeTimeout},
		{fmt.Errorf("%w: %w", upstream.ErrProtocol, &jsonrpc.Error{Code: -32602, Message: "bad params"}), false, CodeUpstreamError},
		{fmt.Errorf("%w: dial tcp 10.0.0.1:443", upstream.ErrTransport), false, CodeServerDown},
		{fmt.Errorf("%w: handshake failed: sending \"initialize\": Unauthorized (the child exited: exit status 7)", upstream.ErrTransport), false, CodeServerDown},
		{context.Canceled, true, CodeTimeout},
		{errors.New("internal detail /secret/path"), false, CodeUpstreamError},
	}
	for _, tt := range tests {
		reqCtx := ctx
		if tt.cancelled {
			reqCtx = cancelled
		}
		got := mapError(reqCtx, "srv", tt.err)
		if got.code != tt.want {
			t.Errorf("mapError(%v) = %s, want %s", tt.err, got.code, tt.want)
		}
		for _, leak := range []string{"10.0.0.1", "/secret/path", "Unauthorized", "exit status", "handshake"} {
			if strings.Contains(got.msg, leak) {
				t.Errorf("mapError(%v) message %q leaks %q", tt.err, got.msg, leak)
			}
		}
	}
}

func TestOneLine(t *testing.T) {
	long := strings.Repeat("ä", 130)
	tests := map[string]string{
		"First.\nSecond.": "First.",
		"  padded  \n":    "padded",
		long:              strings.Repeat("ä", 119) + "…",
		"":                "",
	}
	for in, want := range tests {
		if got := oneLine(in); got != want {
			t.Errorf("oneLine(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOlderProtocolRevision(t *testing.T) {
	e := newEnv(t, nil)
	client := mcp.NewClient(&mcp.Implementation{Name: "old-bot", Version: "1"}, nil)
	cs, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: e.url, MaxRetries: -1}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatalf("connect with protocol 2025-11-25: %v", err)
	}
	defer cs.Close()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: ToolCallTool, Arguments: map[string]any{"server": "remote", "tool": "echo", "arguments": map[string]any{"text": "old"}}})
	if err != nil || res.IsError || text(res) != "old" {
		t.Errorf("call_tool over 2025-11-25 = %v, %v", res, err)
	}
}

// lockedDetail returns the structured unlock detail of a locked result.
func lockedDetail(t *testing.T, res *mcp.CallToolResult) unlockInfo {
	t.Helper()
	var p struct {
		Code   Code        `json:"code"`
		Unlock *unlockInfo `json:"unlock"`
	}
	data, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(data, &p); err != nil || p.Code != CodeLocked || p.Unlock == nil {
		t.Fatalf("result %q is not locked with unlock detail", text(res))
	}
	return *p.Unlock
}

func TestSingleCallUnlock(t *testing.T) {
	e := newEnv(t, nil)
	ctx := t.Context()
	callArgs := map[string]any{"server": "mail", "tool": "send_mail", "arguments": map[string]any{"to": "ops"}}
	res := e.call(ToolCallTool, callArgs)
	u := lockedDetail(t, res)
	if u.UnlockURL != "https://portal.example/unlock/r/"+u.RequestID {
		t.Errorf("unlockUrl = %q, want the password page link of the request", u.UnlockURL)
	}
	if u.Code == "" || u.RequestID == "" || u.Minutes != 0 || u.Tool != "send_mail" {
		t.Errorf("unlock detail = %+v", u)
	}
	if info, _ := e.sv.Info("mail"); info.Status != supervisor.StatusSleeping {
		t.Errorf("mail woken before the gate: %s", info.Status)
	}
	if _, err := e.unlock.Decide(ctx, u.RequestID, true, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	// Other arguments or another bot: still locked.
	e.fails(ToolCallTool, map[string]any{"server": "mail", "tool": "send_mail", "arguments": map[string]any{"to": "all"}}, CodeLocked)
	e.clientFor("beta").fails(ToolCallTool, callArgs, CodeLocked)
	res = e.call(ToolCallTool, callArgs)
	if res.IsError || text(res) != "sent to ops" {
		t.Fatalf("granted call = %q", text(res))
	}
	e.fails(ToolCallTool, callArgs, CodeLocked) // used up
}

// A single call whose arguments cannot be shown to an approver is never
// submitted for approval, so the bot must not be told to wait for one: the
// text says that only a time window helps. A call that fits keeps the old
// text.
func TestBlindSingleCallTellsTheBotNotToWait(t *testing.T) {
	e := newEnv(t, nil)
	big := map[string]any{"server": "mail", "tool": "send_mail", "arguments": map[string]any{"data": strings.Repeat("y", 9000)}}
	msg := e.fails(ToolCallTool, big, CodeLocked)
	for _, want := range []string{"cannot be shown to the operator in full", "do not wait for an approval", "time window"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
	if strings.Contains(msg, "wait for the approval and repeat") {
		t.Errorf("message %q still tells the bot to wait for the approval", msg)
	}
	e2 := newEnv(t, nil)
	small := map[string]any{"server": "mail", "tool": "send_mail", "arguments": map[string]any{"to": "ops"}}
	if msg := e2.fails(ToolCallTool, small, CodeLocked); !strings.Contains(msg, "wait for the approval and repeat") {
		t.Errorf("message %q lost the instruction for a call that can be approved", msg)
	}
}

// The call that an operator approved once must never be sent twice. A call
// inside a time window and a call to an open tool may be repeated, like any
// read-only call.
func TestOnlyASingleCallIsMarkedAsNeverRepeated(t *testing.T) {
	e := newEnv(t, nil)
	ctx := t.Context()
	callArgs := map[string]any{"server": "mail", "tool": "send_mail", "arguments": map[string]any{"to": "ops"}}
	u := lockedDetail(t, e.call(ToolCallTool, callArgs))
	if _, ok := e.spy.last(); ok {
		t.Fatal("a locked call reached the server")
	}
	if _, err := e.unlock.Decide(ctx, u.RequestID, true, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	if res := e.call(ToolCallTool, callArgs); res.IsError {
		t.Fatalf("approved call failed: %s", text(res))
	}
	if noRetry, ok := e.spy.last(); !ok || !noRetry {
		t.Errorf("single-call grant: marked as never repeated = %v (sent %v), want true", noRetry, ok)
	}

	if _, err := e.unlock.GrantInAdvance(ctx, "alpha", "mail", "send_mail", 30, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	if res := e.call(ToolCallTool, callArgs); res.IsError {
		t.Fatalf("call inside the window failed: %s", text(res))
	}
	if noRetry, _ := e.spy.last(); noRetry {
		t.Error("call inside a time window: marked as never repeated, want it repeatable")
	}

	if res := e.call(ToolCallTool, map[string]any{"server": "local", "tool": "echo", "arguments": map[string]any{"text": "x"}}); res.IsError {
		t.Fatalf("echo failed: %s", text(res))
	}
	if noRetry, _ := e.spy.last(); noRetry {
		t.Error("call to an open tool: marked as never repeated, want it repeatable")
	}
}

func TestTimeWindowUnlockAndLock(t *testing.T) {
	e := newEnv(t, nil)
	ctx := t.Context()
	var pending struct {
		Status  string     `json:"status"`
		Unlock  unlockInfo `json:"unlock"`
		Message string     `json:"message"`
	}
	e.ok(ToolRequestUnlock, map[string]any{"server": "mail", "minutes": 30, "tool": "send_mail"}, &pending)
	if pending.Status != "pending" || pending.Unlock.Minutes != 30 || pending.Unlock.Code == "" || !strings.Contains(pending.Message, pending.Unlock.Code) {
		t.Fatalf("request_unlock = %+v", pending)
	}
	if _, err := e.unlock.Decide(ctx, pending.Unlock.RequestID, true, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	var granted struct {
		Status        string    `json:"status"`
		UnlockedUntil time.Time `json:"unlockedUntil"`
	}
	e.ok(ToolRequestUnlock, map[string]any{"server": "mail", "tool": "send_mail"}, &granted)
	if granted.Status != "granted" || time.Until(granted.UnlockedUntil) < 29*time.Minute {
		t.Errorf("request_unlock after grant = %+v", granted)
	}
	var list struct {
		Servers []serverEntry `json:"servers"`
	}
	e.ok(ToolListServers, nil, &list)
	for _, s := range list.Servers {
		if (s.Name == "mail") != (len(s.UnlockedTools) == 1) {
			t.Errorf("%s unlockedTools = %v", s.Name, s.UnlockedTools)
		}
		if s.Name == "mail" && (s.UnlockedTools[0].Tool != "send_mail" || time.Until(s.UnlockedTools[0].UnlockedUntil) < 29*time.Minute) {
			t.Errorf("mail unlockedTools = %v, want send_mail for 30 minutes", s.UnlockedTools)
		}
	}
	beta := e.clientFor("beta")
	list.Servers = nil
	beta.ok(ToolListServers, nil, &list)
	for _, s := range list.Servers {
		if len(s.UnlockedTools) != 0 {
			t.Errorf("beta sees alpha's unlock of %s", s.Name)
		}
	}
	for _, args := range []map[string]any{{"to": "a"}, {"to": "b"}} {
		res := e.call(ToolCallTool, map[string]any{"server": "mail", "tool": "send_mail", "arguments": args})
		if res.IsError {
			t.Errorf("call in the time window failed: %s", text(res))
		}
	}
	beta.fails(ToolCallTool, map[string]any{"server": "mail", "tool": "send_mail"}, CodeLocked)
	// beta's lock_server does not touch alpha's grant.
	var locked map[string]any
	beta.ok(ToolLockServer, map[string]any{"server": "mail"}, &locked)
	if locked["endedGrants"] != float64(0) {
		t.Errorf("beta lock_server = %v", locked)
	}
	e.ok(ToolLockServer, map[string]any{"server": "mail"}, &locked)
	if locked["endedGrants"] != float64(1) || locked["status"] != "locked" {
		t.Errorf("lock_server = %v", locked)
	}
	e.fails(ToolCallTool, map[string]any{"server": "mail", "tool": "send_mail"}, CodeLocked)
}

// request_unlock needs a tool, and the time window it creates covers that tool
// and no other locked tool of the server.
func TestTimeWindowCoversOnlyItsTool(t *testing.T) {
	cmd, args := fakemcp.StdioCommand()
	e := newEnv(t, map[string]any{
		"ops": map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(), "unlock": map[string]any{"tools": []string{"send_mail", "echo"}}},
	})
	ctx := t.Context()

	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"no tool", map[string]any{"server": "ops", "minutes": 5}},
		{"wildcard", map[string]any{"server": "ops", "minutes": 5, "tool": "send_*"}},
		{"tool that is not locked", map[string]any{"server": "ops", "minutes": 5, "tool": "read_status"}},
	} {
		if msg := e.fails(ToolRequestUnlock, tc.args, CodeInvalidArguments); !strings.Contains(msg, "tool") {
			t.Errorf("request_unlock(%s) = %q, want a message that names the tool", tc.name, msg)
		}
	}

	var pending struct {
		Unlock unlockInfo `json:"unlock"`
	}
	e.ok(ToolRequestUnlock, map[string]any{"server": "ops", "minutes": 30, "tool": "send_mail"}, &pending)
	if pending.Unlock.Tool != "send_mail" || pending.Unlock.Minutes != 30 {
		t.Fatalf("request_unlock = %+v, want a 30 minute request for send_mail", pending.Unlock)
	}
	// Asking for the other tool while the first request is open names the
	// open one instead of pretending to have made a new request.
	var other struct {
		Unlock  unlockInfo `json:"unlock"`
		Message string     `json:"message"`
	}
	e.ok(ToolRequestUnlock, map[string]any{"server": "ops", "minutes": 30, "tool": "echo"}, &other)
	if other.Unlock.RequestID != pending.Unlock.RequestID || !strings.Contains(other.Message, "send_mail") {
		t.Errorf("request_unlock(echo) while send_mail is pending = %+v, want the pending send_mail request named", other)
	}
	if _, err := e.unlock.Decide(ctx, pending.Unlock.RequestID, true, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	if res := e.call(ToolCallTool, map[string]any{"server": "ops", "tool": "send_mail"}); res.IsError {
		t.Errorf("send_mail inside its window failed: %s", text(res))
	}
	e.fails(ToolCallTool, map[string]any{"server": "ops", "tool": "echo", "arguments": map[string]any{"text": "x"}}, CodeLocked)

	var list struct {
		Servers []serverEntry `json:"servers"`
	}
	e.ok(ToolListServers, nil, &list)
	for _, s := range list.Servers {
		if s.Name == "ops" && (len(s.UnlockedTools) != 1 || s.UnlockedTools[0].Tool != "send_mail") {
			t.Errorf("list_servers ops unlockedTools = %+v, want only send_mail", s.UnlockedTools)
		}
	}
	// The window of send_mail is found when it is asked for again.
	var again struct {
		Status string `json:"status"`
		Tool   string `json:"tool"`
	}
	e.ok(ToolRequestUnlock, map[string]any{"server": "ops", "minutes": 30, "tool": "send_mail"}, &again)
	if again.Status != "granted" || again.Tool != "send_mail" {
		t.Errorf("request_unlock(send_mail) inside its window = %+v, want granted for send_mail", again)
	}
}

func TestDenyCooldown(t *testing.T) {
	e := newEnv(t, nil)
	var pending struct {
		Unlock unlockInfo `json:"unlock"`
	}
	e.ok(ToolRequestUnlock, map[string]any{"server": "mail", "tool": "send_mail"}, &pending)
	if _, err := e.unlock.Decide(t.Context(), pending.Unlock.RequestID, false, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	e.fails(ToolRequestUnlock, map[string]any{"server": "mail", "tool": "send_mail"}, CodeDenyCooldown)
	e.fails(ToolCallTool, map[string]any{"server": "mail", "tool": "send_mail"}, CodeDenyCooldown)
}

func TestLockedWithoutUnlockerOrBotFailsClosed(t *testing.T) {
	e := newEnv(t, nil)
	h := New(e.sv, Options{Version: "test"})
	h.SetUnlockVisible(true)
	ts := httptest.NewServer(h.Handler()) // no bot in the context
	defer ts.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "anon", Version: "1"}, nil)
	cs, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: ts.URL, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	other := *e
	other.client = cs
	other.fails(ToolCallTool, map[string]any{"server": "mail", "tool": "send_mail"}, CodeLocked)
	other.fails(ToolRequestUnlock, map[string]any{"server": "mail", "tool": "send_mail"}, CodeLocked)
}

func TestConcurrentCallToolsUseSingleCallGrantOnce(t *testing.T) {
	e := newEnv(t, nil)
	ctx := t.Context()
	callArgs := map[string]any{"server": "mail", "tool": "send_mail", "arguments": map[string]any{"to": "ops"}}
	u := lockedDetail(t, e.call(ToolCallTool, callArgs))
	if _, err := e.unlock.Decide(ctx, u.RequestID, true, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	const callers = 8
	var (
		wg      sync.WaitGroup
		start   = make(chan struct{})
		sent    atomic.Int32
		blocked atomic.Int32
	)
	for range callers {
		wg.Go(func() {
			<-start
			res, err := e.client.CallTool(ctx, &mcp.CallToolParams{Name: ToolCallTool, Arguments: callArgs})
			switch {
			case err != nil:
				t.Errorf("CallTool() error = %v", err)
			case !res.IsError && text(res) == "sent to ops":
				sent.Add(1)
			case res.IsError && strings.HasPrefix(text(res), string(CodeLocked)+": "):
				blocked.Add(1)
			default:
				t.Errorf("unexpected result: error %v, %q", res.IsError, text(res))
			}
		})
	}
	close(start)
	wg.Wait()
	if sent.Load() != 1 || blocked.Load() != callers-1 {
		t.Errorf("%d calls reached the server and %d were locked, want 1 and %d", sent.Load(), blocked.Load(), callers-1)
	}
}

// accessOf parses a "bots" object (the servers of the test config are
// irrelevant for the lists).
func accessOf(t *testing.T, bots string) *config.Access {
	t.Helper()
	cfg, err := config.Parse([]byte(`{"mcpServers": {"local": {"command": "x"}}, "bots": `+bots+`}`), os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Access
}

func serverNames(t *testing.T, e *env) []string {
	t.Helper()
	var out listServersOut
	e.ok(ToolListServers, nil, &out)
	names := []string{}
	for _, s := range out.Servers {
		names = append(names, s.Name)
	}
	return sortedCopy(names)
}

func TestBotAccessList(t *testing.T) {
	e := newEnv(t, nil)
	e.hub.SetAccess(accessOf(t, `{"alpha": {"servers": ["local"]}, "beta": {"servers": []}, "typo": {"server": ["local"]}}`))
	alpha, beta, gamma, typo := e, e.clientFor("beta"), e.clientFor("gamma"), e.clientFor("typo")

	if got := strings.Join(serverNames(t, alpha), ","); got != "local" {
		t.Errorf("alpha sees %q, want only local", got)
	}
	if got := serverNames(t, beta); len(got) != 0 {
		t.Errorf("beta (empty list) sees %v, want none", got)
	}
	if got := serverNames(t, typo); len(got) != 0 {
		t.Errorf("a bot with a broken entry sees %v, want none", got)
	}
	if got := serverNames(t, gamma); len(got) != 5 {
		t.Errorf("gamma (no entry) sees %v, want all 5", got)
	}

	// Allowed server: everything works.
	if res := alpha.call(ToolCallTool, map[string]any{"server": "local", "tool": "echo", "arguments": map[string]any{"text": "hi"}}); res.IsError || text(res) != "hi" {
		t.Errorf("call_tool(local) = %q (error %v)", text(res), res.IsError)
	}

	// Every tool that names a server treats a server off the list exactly like
	// a server that does not exist: no way to find out which exist.
	for _, tool := range []string{ToolListTools, ToolGetToolSchema, ToolCallTool, ToolWakeServer, ToolSleepServer, ToolRequestUnlock, ToolLockServer} {
		args := func(server string) map[string]any {
			return map[string]any{"server": server, "tool": "echo"}
		}
		hidden := alpha.fails(tool, args("remote"), CodeUnknownServer)
		missing := alpha.fails(tool, args("nope"), CodeUnknownServer)
		if strings.ReplaceAll(hidden, "remote", "nope") != missing {
			t.Errorf("%s: off-list answer %q differs from the answer for a missing server %q", tool, hidden, missing)
		}
		beta.fails(tool, args("local"), CodeUnknownServer)
		typo.fails(tool, args("local"), CodeUnknownServer)
	}
	// An off-list server that does not exist (a "config_error" one too) is
	// unknown, not a config error.
	alpha.fails(ToolCallTool, map[string]any{"server": "broken", "tool": "echo"}, CodeUnknownServer)
	// gamma has no list.
	gamma.fails(ToolCallTool, map[string]any{"server": "broken", "tool": "echo"}, CodeConfigError)
	if res := gamma.call(ToolCallTool, map[string]any{"server": "remote", "tool": "echo", "arguments": map[string]any{"text": "x"}}); res.IsError {
		t.Errorf("gamma call_tool(remote) failed: %s", text(res))
	}
}

// A denied call must not start the server or touch its grants.
func TestBotAccessDeniesBeforeWake(t *testing.T) {
	e := newEnv(t, nil)
	e.hub.SetAccess(accessOf(t, `{"alpha": {"servers": ["remote"]}}`))
	for _, tool := range []string{ToolCallTool, ToolWakeServer, ToolListTools, ToolGetToolSchema} {
		e.fails(tool, map[string]any{"server": "local", "tool": "echo"}, CodeUnknownServer)
	}
	if info, _ := e.sv.Info("local"); info.Status != supervisor.StatusSleeping {
		t.Errorf("a denied request started local: status %q", info.Status)
	}
	// Not even a request to unlock a server off the list is possible.
	e.fails(ToolRequestUnlock, map[string]any{"server": "mail", "tool": "send_mail", "minutes": 5}, CodeUnknownServer)
}

// The lists apply to the next request after SetAccess, also on a session that
// is already open.
func TestBotAccessHotReload(t *testing.T) {
	e := newEnv(t, nil)
	call := func() *mcp.CallToolResult {
		return e.call(ToolCallTool, map[string]any{"server": "remote", "tool": "echo", "arguments": map[string]any{"text": "x"}})
	}
	if res := call(); res.IsError {
		t.Fatalf("before any list: %s", text(res))
	}
	e.hub.SetAccess(accessOf(t, `{"alpha": {"servers": ["local"]}}`))
	e.fails(ToolCallTool, map[string]any{"server": "remote", "tool": "echo"}, CodeUnknownServer)
	e.hub.SetAccess(accessOf(t, `{"alpha": {"servers": ["local", "remote"]}}`))
	if res := call(); res.IsError {
		t.Errorf("after adding remote to the list: %s", text(res))
	}
	e.hub.SetAccess(nil)
	if res := call(); res.IsError {
		t.Errorf("after removing the lists: %s", text(res))
	}
	e.hub.SetAccess(accessOf(t, `{}`))
	if res := call(); res.IsError {
		t.Errorf("with an empty bots object: %s", text(res))
	}
}

// callEvents collects the events of OnCall.
type callEvents struct {
	mu  sync.Mutex
	got []CallEvent
}

func (c *callEvents) add(ev CallEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.got = append(c.got, ev)
}

func (c *callEvents) take() []CallEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.got
	c.got = nil
	return out
}

// Whatever a bot sends, the labels of an event come from small known sets:
// configured servers, their tools, a fixed set of outcomes.
func TestOnCallLabels(t *testing.T) {
	e := newEnv(t, nil)
	var ev callEvents
	e.hub.opts.OnCall = ev.add
	e.hub.SetAccess(accessOf(t, `{"beta": {"servers": ["remote"]}}`))
	beta := e.clientFor("beta")

	type want struct{ server, tool, outcome string }
	tests := []struct {
		name string
		c    *env
		args map[string]any
		want want
	}{
		{"ok", e, map[string]any{"server": "local", "tool": "echo", "arguments": map[string]any{"text": "SECRET-ARGUMENT"}}, want{"local", "echo", "ok"}},
		{"upstream tool error", e, map[string]any{"server": "local", "tool": "fail"}, want{"local", "fail", "tool_error"}},
		{"unknown tool is not a label", e, map[string]any{"server": "local", "tool": "bot-made-up-tool"}, want{"local", "unknown", "unknown_tool"}},
		{"filtered tool is not a label", e, map[string]any{"server": "local", "tool": "get_secret"}, want{"local", "unknown", "unknown_tool"}},
		{"unknown server is not a label", e, map[string]any{"server": "bot-made-up-server", "tool": "echo"}, want{"unknown", "unknown", "unknown_server"}},
		{"config error", e, map[string]any{"server": "broken", "tool": "echo"}, want{"broken", "unknown", "config_error"}},
		{"missing tool", e, map[string]any{"server": "local"}, want{"unknown", "unknown", "invalid_arguments"}},
		{"locked", e, map[string]any{"server": "mail", "tool": "send_mail"}, want{"mail", "unknown", "locked"}},
		{"off the bot's list", beta, map[string]any{"server": "local", "tool": "echo"}, want{"local", "unknown", "denied"}},
		{"on the bot's list", beta, map[string]any{"server": "remote", "tool": "echo", "arguments": map[string]any{"text": "x"}}, want{"remote", "echo", "ok"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.c.call(ToolCallTool, tt.args)
			got := ev.take()
			if len(got) != 1 {
				t.Fatalf("%d events, want 1: %+v", len(got), got)
			}
			if g := (want{got[0].Server, got[0].Tool, got[0].Outcome}); g != tt.want {
				t.Errorf("event = %+v, want %+v", g, tt.want)
			}
			if got[0].Duration < 0 {
				t.Errorf("Duration = %v", got[0].Duration)
			}
		})
	}
	// Other meta-tools are no calls.
	e.call(ToolListServers, nil)
	if got := ev.take(); len(got) != 0 {
		t.Errorf("list_servers produced events: %+v", got)
	}
}

// The server must receive exactly the canonical bytes that the gate hashes
// and the operator sees, and arguments that parsers read differently are
// refused before anything reaches the server.
func TestCallToolForwardsCanonicalArguments(t *testing.T) {
	e := newEnv(t, nil)
	res := e.call(ToolCallTool, map[string]any{
		"server": "local", "tool": "raw_args",
		"arguments": json.RawMessage(`{ "b": 1.50, "a": {"z": "x", "y": [1, 2]} }`),
	})
	if res.IsError {
		t.Fatalf("call failed: %s", text(res))
	}
	if got, want := text(res), `{"a":{"y":[1,2],"z":"x"},"b":1.50}`; got != want {
		t.Errorf("server received %s, want %s", got, want)
	}
}

func TestCallToolRefusesAmbiguousArguments(t *testing.T) {
	for name, raw := range map[string]string{
		"repeated key":                `{"path":"/etc/shadow","path":"/tmp/x"}`,
		"repeated nested key":         `{"a":{"k":1,"k":2}}`,
		"repeated key in list":        `{"a":[{"k":1,"k":2}]}`,
		"invalid UTF-8":               "{\"a\":\"\xff\"}",
		"lone high surrogate":         `{"a":"\ud800"}`,
		"lone low surrogate":          `{"a":"\udc00x"}`,
		"high then non-low":           `{"a":"\ud800\u0041"}`,
		"surrogate in a key":          `{"\ud800":1}`,
		"repeated key by escape":      `{"a":1,"\u0061":2}`,
		"keys differ in case":         `{"path":"/a","Path":"/b"}`,
		"keys differ in case, nested": `{"a":{"k":1,"K":2}}`,
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, nil)
			msg := e.fails(ToolCallTool, map[string]any{"server": "local", "tool": "raw_args", "arguments": rawJSON(raw)}, CodeInvalidArguments)
			if strings.Contains(msg, "shadow") || strings.Contains(msg, "/tmp/x") {
				t.Errorf("the error repeats the arguments: %s", msg)
			}
		})
	}
}

// Valid pairs, escapes and a literal U+FFFD are not ambiguous.
func TestCallToolAcceptsEscapesAndSurrogatePairs(t *testing.T) {
	e := newEnv(t, nil)
	for _, raw := range []string{`{"a":"\ud83d\ude00"}`, `{"a":"\\ud800"}`, `{"a":"\u00e9 \n \" \\"}`, "{\"a\":\"\uFFFD\"}"} {
		if res := e.call(ToolCallTool, map[string]any{"server": "local", "tool": "raw_args", "arguments": rawJSON(raw)}); res.IsError {
			t.Errorf("arguments %s refused: %s", raw, text(res))
		}
	}
}

// A repeated key must not slip past the gate of a locked tool either.
func TestLockedCallRefusesAmbiguousArgumentsBeforeRequest(t *testing.T) {
	e := newEnv(t, nil)
	e.fails(ToolCallTool, map[string]any{"server": "mail", "tool": "send_mail", "arguments": rawJSON(`{"to":"a","to":"b"}`)}, CodeInvalidArguments)
	reqs, err := e.store.ListRequests(t.Context(), false)
	if err != nil || len(reqs) != 0 {
		t.Errorf("requests = %v, %v; want none", reqs, err)
	}
}

// rawJSON passes raw bytes through the client unchanged.
type rawJSON string

func (r rawJSON) MarshalJSON() ([]byte, error) { return []byte(r), nil }

// toolNames lists the tools a bot sees on a server.
func toolNames(t *testing.T, e *env, server string) []string {
	t.Helper()
	var out struct {
		Tools []toolEntry `json:"tools"`
	}
	e.ok(ToolListTools, map[string]any{"server": server}, &out)
	var names []string
	for _, tool := range out.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

func serverEntryOf(t *testing.T, e *env, server string) serverEntry {
	t.Helper()
	var list struct {
		Servers []serverEntry `json:"servers"`
	}
	e.ok(ToolListServers, nil, &list)
	for _, s := range list.Servers {
		if s.Name == server {
			return s
		}
	}
	t.Fatalf("server %q is not listed", server)
	return serverEntry{}
}

// A tool filter in the entry of a bot narrows what the bot sees of a server,
// on top of the server's own filter, and a hidden tool does not exist for the
// bot anywhere: not in the list or the count, not as a schema, a call, an
// unlock request or a suggestion, and the answers are those for a tool that
// is not there.
func TestBotToolFilterHidesToolsEverywhere(t *testing.T) {
	e := newEnv(t, nil)
	e.hub.SetAccess(accessOf(t, `{
		"alpha": {"servers": ["local", "mail"], "tools": {"local": {"allowTools": ["echo", "get_secret", "read_*"]}, "mail": {"denyTools": ["send_mail"]}}}
	}`))
	beta := e.clientFor("beta") // no entry: sees what the servers show

	// The list and the count: the server's own denyTools (get_secret) still
	// applies, the bot's allow list narrows the rest.
	if got := toolNames(t, e, "local"); !slices.Equal(got, []string{"echo", "read_parent_environ", "read_status"}) {
		t.Errorf("alpha sees %v on local, want echo, read_parent_environ and read_status", got)
	}
	if n := serverEntryOf(t, e, "local").ToolCount; n == nil || *n != 3 {
		t.Errorf("alpha's toolCount of local = %v, want 3", n)
	}
	if got := toolNames(t, beta, "local"); !slices.Contains(got, "env") || slices.Contains(got, "get_secret") || len(got) <= 3 {
		t.Errorf("beta sees %v on local, want every tool but the server's own denied ones", got)
	}
	if n := serverEntryOf(t, beta, "local").ToolCount; n == nil || *n != len(toolNames(t, beta, "local")) {
		t.Errorf("beta's toolCount of local = %v", n)
	}

	// A hidden tool answers like a tool that does not exist.
	missing := e.fails(ToolCallTool, map[string]any{"server": "local", "tool": "nope_tool"}, CodeUnknownTool)
	for _, tool := range []string{ToolCallTool, ToolGetToolSchema, ToolRequestUnlock} {
		if hidden := e.fails(tool, map[string]any{"server": "mail", "tool": "send_mail"}, CodeUnknownTool); strings.Contains(hidden, "did you mean") {
			t.Errorf("%s: %q suggests something", tool, hidden)
		}
	}
	hiddenCall := e.fails(ToolCallTool, map[string]any{"server": "local", "tool": "crash"}, CodeUnknownTool)
	if strings.ReplaceAll(hiddenCall, `"crash"`, `"nope_tool"`) != missing {
		t.Errorf("hidden tool answer %q differs from the answer for a missing tool %q", hiddenCall, missing)
	}
	for _, tool := range []string{ToolGetToolSchema, ToolCallTool} {
		e.fails(tool, map[string]any{"server": "local", "tool": "env"}, CodeUnknownTool)
	}
	// What the bot may call still works.
	if res := e.call(ToolCallTool, map[string]any{"server": "local", "tool": "echo", "arguments": map[string]any{"text": "hi"}}); res.IsError || text(res) != "hi" {
		t.Errorf("echo = %q (error %v)", text(res), res.IsError)
	}
	// The other bot is not affected.
	beta.fails(ToolRequestUnlock, map[string]any{"server": "mail", "tool": "nope_tool", "minutes": 5}, CodeInvalidArguments)
	var pending struct{ Status string }
	beta.ok(ToolRequestUnlock, map[string]any{"server": "mail", "tool": "send_mail", "minutes": 5}, &pending)
	if pending.Status != "pending" {
		t.Errorf("beta's request_unlock = %+v, want pending", pending)
	}
}

// Nothing a hidden tool is called leaks through a suggestion, the list of
// locked tools or an unlock request, and the request creates nothing.
func TestBotToolFilterDoesNotLeakHiddenNames(t *testing.T) {
	e := newEnv(t, nil)
	e.hub.SetAccess(accessOf(t, `{"alpha": {"servers": ["mail"], "tools": {"mail": {"allowTools": ["echo"]}}}}`))

	// The server locks send_*; the bot cannot see such a tool, so the pattern
	// is not shown to it either.
	if s := serverEntryOf(t, e, "mail"); len(s.LockedTools) != 0 || !s.Locked {
		t.Errorf("mail for alpha: locked = %v, lockedTools = %v, want locked without names", s.Locked, s.LockedTools)
	}
	if got := serverEntryOf(t, e.clientFor("beta"), "mail").LockedTools; !slices.Equal(got, []string{"send_*"}) {
		t.Errorf("beta sees lockedTools %v, want [send_*]", got)
	}
	// Close misspellings of a hidden tool suggest nothing, also not a name of
	// another hidden one.
	for _, typed := range []string{"Send_Mail", "send-mail", "send_mai", "sendmail", "send_mail "} {
		msg := e.fails(ToolCallTool, map[string]any{"server": "mail", "tool": typed}, CodeUnknownTool)
		// The typed name is quoted back; nothing else may name the hidden tool.
		if strings.Contains(strings.ReplaceAll(msg, typed, ""), "send_mail") || strings.Contains(msg, "did you mean") {
			t.Errorf("tool %q: %q names a hidden tool", typed, msg)
		}
	}
	// A request for a hidden tool creates no request, so nothing for the
	// operator and nothing in the store.
	e.fails(ToolRequestUnlock, map[string]any{"server": "mail", "tool": "send_mail", "minutes": 5}, CodeUnknownTool)
	if got, err := e.store.ListRequests(t.Context(), true); err != nil || len(got) != 0 {
		t.Errorf("open requests = %+v, %v, want none", got, err)
	}
	// A wildcard still gets the plain answer for patterns, not "unknown tool".
	e.fails(ToolRequestUnlock, map[string]any{"server": "mail", "tool": "send_*", "minutes": 5}, CodeInvalidArguments)
}

// A hidden tool never wakes its server, and the filter applies to the next
// request after a reload of the lists.
func TestBotToolFilterBeforeWakeAndOnReload(t *testing.T) {
	e := newEnv(t, nil)
	e.hub.SetAccess(accessOf(t, `{"alpha": {"servers": ["local"], "tools": {"local": {"allowTools": ["echo"]}}}}`))
	e.fails(ToolCallTool, map[string]any{"server": "local", "tool": "env"}, CodeUnknownTool)
	if info, _ := e.sv.Info("local"); info.Status != supervisor.StatusSleeping {
		t.Errorf("a call to a hidden tool started local: status %q", info.Status)
	}
	e.hub.SetAccess(accessOf(t, `{"alpha": {"servers": ["local"], "tools": {"local": {"allowTools": ["echo", "env"]}}}}`))
	if res := e.call(ToolCallTool, map[string]any{"server": "local", "tool": "env"}); res.IsError {
		t.Errorf("env after the reload: %s", text(res))
	}
	e.hub.SetAccess(accessOf(t, `{"alpha": {"servers": ["local"]}}`))
	if got := toolNames(t, e, "local"); !slices.Contains(got, "slow") {
		t.Errorf("without tools the bot sees %v, want every tool", got)
	}
	// A broken tools entry closes every server of the bot.
	e.hub.SetAccess(accessOf(t, `{"alpha": {"servers": ["local"], "tools": {"local": {"allowTool": ["echo"]}}}}`))
	e.fails(ToolListTools, map[string]any{"server": "local"}, CodeUnknownServer)
}

// request_unlock for a tool that the server's own filter hides answers like
// call_tool does: the tool does not exist for the bot, and nothing is created.
func TestRequestUnlockForAToolTheServerHides(t *testing.T) {
	cmd, args := fakemcp.StdioCommand()
	e := newEnv(t, map[string]any{
		"vault": map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(), "denyTools": []string{"send_mail"}, "unlock": map[string]any{"tools": []string{"send_*"}}},
	})
	e.fails(ToolRequestUnlock, map[string]any{"server": "vault", "tool": "send_mail", "minutes": 5}, CodeUnknownTool)
	if got, err := e.store.ListRequests(t.Context(), true); err != nil || len(got) != 0 {
		t.Errorf("open requests = %+v, %v, want none", got, err)

	}
}

// request_unlock takes an optional reason, which is kept with the request; a
// reason that is too long, has a line break or is not text is refused with
// invalid_arguments, and the answer never repeats it.
func TestRequestUnlockTakesAReason(t *testing.T) {
	e := newEnv(t, nil)
	ctx := t.Context()

	for name, reason := range map[string]string{
		"too long":   strings.Repeat("a", unlock.MaxReasonRunes+1),
		"line break": "first line\nsecond line",
	} {
		msg := e.fails(ToolRequestUnlock, map[string]any{"server": "mail", "tool": "send_mail", "reason": reason}, CodeInvalidArguments)
		if !strings.Contains(msg, "reason") || strings.Contains(msg, "first line") || strings.Contains(msg, "aaaa") {
			t.Errorf("%s: message = %q, want it to name \"reason\" and not repeat the text", name, msg)
		}
	}
	if msg := e.fails(ToolRequestUnlock, map[string]any{"server": "mail", "tool": "send_mail", "reason": 7777}, CodeInvalidArguments); strings.Contains(msg, "7777") {
		t.Errorf("message for a reason that is not a string repeats the value: %q", msg)
	}
	if got, err := e.store.ListRequests(ctx, true); err != nil || len(got) != 0 {
		t.Fatalf("open requests after the refused reasons = %+v, %v, want none", got, err)
	}

	var pending struct {
		Status string     `json:"status"`
		Unlock unlockInfo `json:"unlock"`
	}
	e.ok(ToolRequestUnlock, map[string]any{"server": "mail", "tool": "send_mail", "reason": " mail the monthly report "}, &pending)
	if pending.Status != "pending" {
		t.Fatalf("request_unlock = %+v", pending)
	}
	r, err := e.store.GetRequest(ctx, pending.Unlock.RequestID)
	if err != nil || r.Reason != "mail the monthly report" {
		t.Errorf("stored request = %+v, %v, want the trimmed reason", r, err)
	}
}

// A time window the bot holds for a tool that a reload then hides from it is
// not listed in unlockedTools: the tool does not exist for the bot.
func TestBotToolFilterHidesUnlockedToolsToo(t *testing.T) {
	e := newEnv(t, nil)
	ctx := t.Context()
	var pending struct {
		Unlock unlockInfo `json:"unlock"`
	}
	e.ok(ToolRequestUnlock, map[string]any{"server": "mail", "tool": "send_mail", "minutes": 30}, &pending)
	if _, err := e.unlock.Decide(ctx, pending.Unlock.RequestID, true, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	if got := serverEntryOf(t, e, "mail").UnlockedTools; len(got) != 1 || got[0].Tool != "send_mail" {
		t.Fatalf("unlockedTools = %v, want send_mail", got)
	}
	e.hub.SetAccess(accessOf(t, `{"alpha": {"servers": ["mail"], "tools": {"mail": {"denyTools": ["send_mail"]}}}}`))
	if got := serverEntryOf(t, e, "mail").UnlockedTools; len(got) != 0 {
		t.Errorf("unlockedTools after the tool was hidden = %v, want none", got)
	}
	e.fails(ToolCallTool, map[string]any{"server": "mail", "tool": "send_mail"}, CodeUnknownTool)
	// The window itself is still there: showing the tool again shows it.
	e.hub.SetAccess(accessOf(t, `{"alpha": {"servers": ["mail"]}}`))
	if got := serverEntryOf(t, e, "mail").UnlockedTools; len(got) != 1 {
		t.Errorf("unlockedTools after the filter was removed = %v, want send_mail again", got)
	}
}

// Unlock patterns of tools that the server itself hides are not named to a bot
// either, also a bot without its own tool filter. A server that hides nothing
// is shown as before.
func TestLockedToolsOfAServerThatHidesTools(t *testing.T) {
	cmd, args := fakemcp.StdioCommand()
	e := newEnv(t, map[string]any{
		"vault": map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(), "denyTools": []string{"send_mail"}, "unlock": map[string]any{"tools": []string{"send_*", "echo"}}},
	})
	// Tools known after the first list_tools.
	e.ok(ToolListTools, map[string]any{"server": "vault"}, &struct{}{})
	s := serverEntryOf(t, e, "vault")
	if !s.Locked || !slices.Equal(s.LockedTools, []string{"echo"}) {
		t.Errorf("vault: locked = %v, lockedTools = %v, want locked with only echo (send_* matches nothing the bot can see)", s.Locked, s.LockedTools)
	}
	if got := serverEntryOf(t, e, "mail").LockedTools; !slices.Equal(got, []string{"send_*"}) {
		t.Errorf("mail (no hidden tools) lockedTools = %v, want [send_*]", got)
	}
}
