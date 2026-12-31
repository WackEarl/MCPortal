package hub

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/supervisor"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

// effects are what a call_tool can set in motion. The order test reads them
// after every call: a stage that refuses a call must leave every later effect
// untouched.
type effects struct {
	Awake    bool // the server was woken
	Forwards int  // calls that reached the server
	Requests int  // unlock requests created
	Secrets  int  // secret findings reported
}

func orderServers() map[string]any {
	cmd, args := fakemcp.StdioCommand()
	return map[string]any{
		// Every stage can refuse a call here: the filter hides fail, the scan
		// blocks secrets in arguments, echo is locked and limited to one call.
		"ord": map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(),
			"denyTools":  []string{"fail"},
			"secretScan": map[string]any{"arguments": "block"},
			"unlock":     map[string]any{"tools": []string{"echo"}},
			"rateLimit":  map[string]any{"echo": map[string]any{"calls": 1, "perMinutes": 60}}},
		// The last stage: the result is scanned after the call.
		"ordres": map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(),
			"secretScan": map[string]any{"results": "block"}},
		// The same with a field that is redacted before the scan.
		"ordredact": map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(),
			"secretScan": map[string]any{"results": "block"}, "redactResults": redactRules("raw_args", "text")},
	}
}

// This pins the order of the stages of call_tool (SPEC 5.3): authentication,
// the bot's server list, the server, the tool filter, the tool list, canonical
// arguments, the schema check, the secret scan of the arguments, the call
// limit, the unlock gate, the wake, the call, the redaction and the scan of the
// result (the steps for files are in the test after this one). Every
// call below breaks its own stage and every later one as well (a secret in the
// arguments of a locked, limited tool), so a stage that moves up shows as an
// effect that should not have happened: a woken server, a counted call, an
// unlock request, a finding, a forwarded call.
func TestCallToolStageOrder(t *testing.T) {
	e := newEnv(t, orderServers())
	rec := &secretRecorder{}
	e.hub.opts.OnSecret = rec.on
	e.hub.SetAccess(accessOf(t, `{"beta": {"servers": ["ordres", "ordredact"]}}`))
	beta := e.clientFor("beta")

	snapshot := func() effects {
		t.Helper()
		info, err := e.sv.Info("ord")
		if err != nil {
			t.Fatal(err)
		}
		reqs, err := e.store.ListRequests(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		e.spy.mu.Lock()
		defer e.spy.mu.Unlock()
		return effects{
			Awake: info.Status != supervisor.StatusSleeping, Forwards: len(e.spy.noRetry),
			Requests: len(reqs), Secrets: len(rec.events()),
		}
	}
	codeOf := func(res *mcp.CallToolResult) Code {
		if !res.IsError {
			return ""
		}
		var p errorPayload
		data, _ := json.Marshal(res.StructuredContent)
		_ = json.Unmarshal(data, &p)
		return p.Code
	}
	call := func(c *env, a map[string]any) *mcp.CallToolResult {
		t.Helper()
		return c.call(ToolCallTool, a)
	}
	secretArg := map[string]any{"text": "token " + ghToken}
	callOrd := func(tool string, arguments any) map[string]any {
		return map[string]any{"server": "ord", "tool": tool, "arguments": arguments}
	}

	type step struct {
		name string
		c    *env
		args map[string]any
		want Code
		eff  effects // what has happened in total after the step
	}
	run := func(steps []step) {
		t.Helper()
		for _, s := range steps {
			res := call(s.c, s.args)
			if got := codeOf(res); got != s.want {
				t.Fatalf("%s: code %q (%s), want %q", s.name, got, text(res), s.want)
			}
			if got := snapshot(); got != s.eff {
				t.Fatalf("%s: effects %+v, want %+v", s.name, got, s.eff)
			}
		}
	}

	// The server sleeps, so its tools are not known: no stage may wake it
	// before the call itself.
	run([]step{
		{"missing tool", e, map[string]any{"server": "ord", "arguments": secretArg}, CodeInvalidArguments, effects{}},
		{"server not on the bot's list", beta, callOrd("echo", secretArg), CodeUnknownServer, effects{}},
		{"server with a config error", e, map[string]any{"server": "broken", "tool": "echo", "arguments": secretArg}, CodeConfigError, effects{}},
		{"tool hidden by the filter", e, callOrd("fail", secretArg), CodeUnknownTool, effects{}},
		{"ambiguous arguments", e, callOrd("echo", rawJSON(`{"text":"a","text":"b","x":"`+ghToken+`"}`)), CodeInvalidArguments, effects{}},
		{"secret in the arguments", e, callOrd("echo", secretArg), CodeSecretDetected, effects{Secrets: 1}},
	})

	// The gate is the last stage before the wake: a call that it refuses has
	// been counted against the limit and given it back, and it asks for an
	// unlock. The server still sleeps.
	clean := map[string]any{"text": "hi"}
	res := call(e, callOrd("echo", clean))
	u := lockedDetail(t, res)
	if got, want := snapshot(), (effects{Requests: 1, Secrets: 1}); got != want {
		t.Fatalf("locked call: effects %+v, want %+v", got, want)
	}

	// With the tools known, the tool list and the schema act before the scan.
	e.wake("ord")
	run([]step{
		{"tool not in the list", e, callOrd("nope", secretArg), CodeUnknownTool, effects{Awake: true, Requests: 1, Secrets: 1}},
		{"arguments that do not fit the schema", e, callOrd("echo", map[string]any{"text": 5, "x": ghToken}), CodeInvalidArguments, effects{Awake: true, Requests: 1, Secrets: 1}},
		{"secret in the arguments, tools known", e, callOrd("echo", secretArg), CodeSecretDetected, effects{Awake: true, Requests: 1, Secrets: 2}},
	})

	// The operator approves the one call; it passes the limit (one call, still
	// free: every refusal above gave it back) and the gate and is forwarded.
	if _, err := e.unlock.Decide(t.Context(), u.RequestID, true, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	run([]step{
		{"approved call", e, callOrd("echo", clean), "", effects{Awake: true, Forwards: 1, Requests: 1, Secrets: 2}},
		// The limit is used up and comes before the gate: no new request.
		{"over the limit", e, callOrd("echo", clean), CodeRateLimited, effects{Awake: true, Forwards: 1, Requests: 1, Secrets: 2}},
	})

	// The result is scanned after the call: the call reaches the server, and
	// what comes back is replaced.
	run([]step{
		{"secret in the result", beta, map[string]any{"server": "ordres", "tool": "raw_args", "arguments": secretArg}, CodeSecretDetected,
			effects{Awake: true, Forwards: 2, Requests: 1, Secrets: 3}},
		{"secret in a redacted field", beta, map[string]any{"server": "ordredact", "tool": "raw_args", "arguments": secretArg}, "",
			effects{Awake: true, Forwards: 3, Requests: 1, Secrets: 3}},
	})
}

// The steps for a result: repeated binary data is replaced, then the listed fields
// are redacted, then the result is scanned, then links are made. The base64 is only
// recognized while the file is as the server sent it, the scan finds nothing
// because the secret is redacted, and the link leads to the redacted file.
func TestCallToolStageOrderOfTheResult(t *testing.T) {
	e := newFileEnv(t, map[string]any{"ord": map[string]any{"command": "x",
		"secretScan": map[string]any{"results": "block"}, "redactResults": redactRules("*", "key")}})
	data := []byte("key: " + ghToken + "\n" + strings.Repeat("a: 1\n", 100))
	h, call := e.resultHub(&mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.ImageContent{Data: data}},
		StructuredContent: map[string]any{"data": base64.StdEncoding.EncodeToString(data)},
	})
	rec := &secretRecorder{}
	h.opts.OnSecret = rec.on
	out := call("ord", true)
	if out.IsError || len(rec.events()) != 0 {
		t.Fatalf("result = %s, findings %+v", text(out), rec.events())
	}
	if got := asJSON(t, out.StructuredContent); !strings.Contains(got, "base64 data omitted") {
		t.Errorf("structuredContent = %.200s", got)
	}
	var l gotLink
	if err := json.Unmarshal([]byte(text(out)), &l); err != nil {
		t.Fatal(err)
	}
	want := "key: [redacted]\n" + strings.Repeat("a: 1\n", 100)
	if got := e.transfer(http.MethodGet, l.Authorization, nil).Body.String(); got != want {
		t.Errorf("download = %.100q, want the redacted file", got)
	}

	// The fields of "omitResultFields" are left out behind the scan, which so
	// finds a secret in one of them, and before the links.
	e = newFileEnv(t, map[string]any{"ord": map[string]any{"command": "x",
		"secretScan": map[string]any{"results": "block"}, "omitResultFields": redactRules("*", "token")}})
	h, call = e.resultHub(&mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"token":"` + ghToken + `"}`}}})
	rec = &secretRecorder{}
	h.opts.OnSecret = rec.on
	if out := call("ord", true); !out.IsError || len(rec.events()) == 0 {
		t.Errorf("result = %s, findings %+v", text(out), rec.events())
	}
}

// The filter acts before the tool list. A pinned server whose tools are not
// known is woken to read them, so a call to a tool that the filter hides must
// be refused before that: the hidden tool does not exist for the bot, and it
// must not cost a wake. (newEnv has no approvals store, so the pinned server
// is set up like in the pin tests.)
func TestCallToolFilterActsBeforeTheToolListOfAPinnedServer(t *testing.T) {
	pe := newPinEnv(t, map[string]any{"mail": map[string]any{"command": "x", "pinTools": true, "denyTools": []string{"send"}}},
		map[string][]*mcp.Tool{"mail": {pinTool("echo", "Echo.", false), pinTool("send", "Send.", false)}})
	status := func() supervisor.Status {
		t.Helper()
		info, err := pe.sv.Info("mail")
		if err != nil {
			t.Fatal(err)
		}
		return info.Status
	}
	callMail := func(tool string) {
		t.Helper()
		pe.fails(ToolCallTool, map[string]any{"server": "mail", "tool": tool, "arguments": map[string]any{"text": "hi"}}, CodeUnknownTool)
	}
	if got := status(); got != supervisor.StatusSleeping {
		t.Fatalf("before the calls: status %v, want sleeping", got)
	}
	callMail("send")
	if got := status(); got != supervisor.StatusSleeping {
		t.Fatalf("a tool hidden by the filter woke the server: status %v", got)
	}
	// The control: a tool that the filter lets pass is looked up in the tool
	// list, which wakes the server (and it is not approved, so it is unknown).
	callMail("echo")
	if got := status(); got == supervisor.StatusSleeping {
		t.Fatalf("a tool that the filter allows did not read the tool list: status %v", got)
	}
	if calls := pe.calls.get(); len(calls) != 0 {
		t.Errorf("the server received %v", calls)
	}
}

// The stages are listed in one place, but a gate that runs without the limit
// stage before it (the list changed) has no counted call to give back: it must
// still refuse the call, not panic.
func TestStageGateWithoutTheLimitStageRefuses(t *testing.T) {
	e := newEnv(t, orderServers())
	req := &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: ToolCallTool,
		Arguments: json.RawMessage(`{"server":"ord","tool":"echo","arguments":{"text":"hi"}}`)}}
	ctx := auth.WithBot(t.Context(), "alpha")
	c := newCallCtx(req)
	for _, stage := range []callStage{e.hub.stageRequest, e.hub.stageServer, e.hub.stageFilter, e.hub.stageToolList, e.hub.stageCanonicalArguments} {
		if res := stage(ctx, c); res != nil {
			t.Fatalf("stage before the gate refused: %s", text(res))
		}
	}
	res := e.hub.stageGate(ctx, c)
	if res == nil || !res.IsError {
		t.Fatalf("the gate let a call to a locked tool pass: %+v", res)
	}
	var p errorPayload
	data, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(data, &p); err != nil || p.Code != CodeLocked {
		t.Errorf("code %q (%s), want %q", p.Code, text(res), CodeLocked)
	}
}

// The name of a server that is not on the bot's list is bot input: the log
// line gets it cut, like the log line of fail does.
func TestServerNotOnTheBotsListIsLoggedShort(t *testing.T) {
	e := newEnv(t, nil)
	e.hub.SetAccess(accessOf(t, `{"alpha": {"servers": ["local"]}}`))
	var buf bytes.Buffer
	e.hub.log = slog.New(slog.NewTextHandler(&buf, nil))
	name := strings.Repeat("s", 1<<20)
	r, err := e.hub.resolveServer(auth.WithBot(t.Context(), "alpha"), name)
	if r.listed || !errors.Is(err, supervisor.ErrUnknownServer) {
		t.Fatalf("listed = %v, err = %v, want the server unknown and not listed", r.listed, err)
	}
	if n := buf.Len(); n == 0 || n > 1000 {
		t.Errorf("log entry has %d bytes, want it short but present", n)
	}
	if !strings.Contains(buf.String(), "…") {
		t.Errorf("log entry has no cut mark: %.300q", buf.String())
	}
}
