package hub

import (
	"encoding/json"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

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
	}
}

// This pins the order of the stages of call_tool (SPEC 5.3): authentication,
// the bot's server list, the server, the tool filter, the tool list, canonical
// arguments, the schema check, the secret scan of the arguments, the call
// limit, the unlock gate, the wake, the call and the scan of the result. Every
// call below breaks its own stage and every later one as well (a secret in the
// arguments of a locked, limited tool), so a stage that moves up shows as an
// effect that should not have happened: a woken server, a counted call, an
// unlock request, a finding, a forwarded call.
func TestCallToolStageOrder(t *testing.T) {
	e := newEnv(t, orderServers())
	rec := &secretRecorder{}
	e.hub.opts.OnSecret = rec.on
	e.hub.SetAccess(accessOf(t, `{"beta": {"servers": ["ordres"]}}`))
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
	})
}
