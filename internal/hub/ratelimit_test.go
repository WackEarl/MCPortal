package hub

import (
	"encoding/json"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/ratelimit"
	"github.com/WackEarl/mcportal/internal/supervisor"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

func rateServers() map[string]any {
	cmd, args := fakemcp.StdioCommand()
	return map[string]any{
		// echo: 2 calls per hour; fail has no limit.
		"limited": map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(),
			"rateLimit": map[string]any{"echo": map[string]any{"calls": 2, "perMinutes": 60}}},
		// send_mail is locked and limited to one call per hour.
		"limitedmail": map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(),
			"unlock":    map[string]any{"tools": []string{"send_*"}},
			"rateLimit": map[string]any{"send_mail": map[string]any{"calls": 1, "perMinutes": 60}}},
		// get_secret is hidden by the server's filter and has a limit too.
		"hidden": map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(),
			"denyTools": []string{"get_secret"},
			"rateLimit": map[string]any{"get_secret": map[string]any{"calls": 1, "perMinutes": 60}}},
	}
}

// rateEnv is newEnv with the limited servers and a clock the test moves.
func rateEnv(t *testing.T) (*env, *clock.Fake) {
	t.Helper()
	e := newEnv(t, rateServers())
	fc := clock.NewFake(time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC))
	e.hub.limits = ratelimit.New(fc.Now) // before the first call
	return e, fc
}

func echoCall(server, textArg string) map[string]any {
	return map[string]any{"server": server, "tool": "echo", "arguments": map[string]any{"text": textArg}}
}

func payloadOf(t *testing.T, e *env, args map[string]any) errorPayload {
	t.Helper()
	res := e.call(ToolCallTool, args)
	if !res.IsError {
		t.Fatalf("call succeeded, want an error: %s", text(res))
	}
	var p errorPayload
	data, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCallLimitRefusesTheCallOverTheLimit(t *testing.T) {
	e, fc := rateEnv(t)
	for i := range 2 {
		if res := e.call(ToolCallTool, echoCall("limited", "hi")); res.IsError || text(res) != "hi" {
			t.Fatalf("call %d = %q (error %v), want it to pass", i+1, text(res), res.IsError)
		}
		fc.Advance(time.Minute)
	}
	// The third call carries a value that must not come back.
	const secret = "s3cret-value-4711"
	p := payloadOf(t, e, echoCall("limited", secret))
	if p.Code != CodeRateLimited {
		t.Fatalf("third call: code %q (%s), want %q", p.Code, p.Message, CodeRateLimited)
	}
	if strings.Contains(p.Message, secret) {
		t.Errorf("the message repeats an argument value: %q", p.Message)
	}
	for _, want := range []string{`"echo"`, `"limited"`, "2 calls per 60 minutes", "try again in"} {
		if !strings.Contains(p.Message, want) {
			t.Errorf("message %q lacks %q", p.Message, want)
		}
	}
	// The first call was made 2 minutes ago: it leaves the window in 58 minutes.
	if want := 58 * 60; p.RetryAfterSeconds != want {
		t.Errorf("retryAfterSeconds = %d, want %d", p.RetryAfterSeconds, want)
	}
	// The text form carries the code like every other error.
	e.fails(ToolCallTool, echoCall("limited", "hi"), CodeRateLimited)

	// A refused call is not counted: when the first call leaves the window,
	// exactly one more is allowed (not the refused ones as well).
	fc.Advance(57*time.Minute + 59*time.Second)
	e.fails(ToolCallTool, echoCall("limited", "hi"), CodeRateLimited)
	fc.Advance(time.Second)
	if res := e.call(ToolCallTool, echoCall("limited", "again")); res.IsError {
		t.Fatalf("call after the window moved on: %s", text(res))
	}
	e.fails(ToolCallTool, echoCall("limited", "hi"), CodeRateLimited)
}

// A tool without a limit and another server are not affected.
func TestCallLimitIsPerTool(t *testing.T) {
	e, _ := rateEnv(t)
	for range 2 {
		e.call(ToolCallTool, echoCall("limited", "x"))
	}
	e.fails(ToolCallTool, echoCall("limited", "x"), CodeRateLimited)
	for range 5 {
		if res := e.call(ToolCallTool, map[string]any{"server": "limited", "tool": "env"}); res.IsError {
			t.Fatalf("env of the same server was limited: %s", text(res))
		}
		if res := e.call(ToolCallTool, echoCall("local", "x")); res.IsError {
			t.Fatalf("echo of another server was limited: %s", text(res))
		}
	}
}

// Every bot has its own counter.
func TestCallLimitIsPerBot(t *testing.T) {
	e, _ := rateEnv(t)
	alpha, beta := e.clientFor("alpha"), e.clientFor("beta")
	for range 2 {
		if res := alpha.call(ToolCallTool, echoCall("limited", "a")); res.IsError {
			t.Fatal(text(res))
		}
	}
	alpha.fails(ToolCallTool, echoCall("limited", "a"), CodeRateLimited)
	for range 2 {
		if res := beta.call(ToolCallTool, echoCall("limited", "b")); res.IsError {
			t.Fatalf("beta was limited by the calls of alpha: %s", text(res))
		}
	}
	beta.fails(ToolCallTool, echoCall("limited", "b"), CodeRateLimited)
}

// The order is: bot list, filter, schema, limit. A call that is refused
// earlier uses no call of the limit, and a tool the bot may not see does not
// say anything about its limit.
func TestCallLimitComesAfterListFilterAndSchema(t *testing.T) {
	e, _ := rateEnv(t)
	// The schema is only known once the server has been up.
	e.ok(ToolWakeServer, map[string]any{"server": "limited"}, &map[string]any{})
	bad := map[string]any{"server": "limited", "tool": "echo", "arguments": map[string]any{"text": 5}}
	for range 5 {
		e.fails(ToolCallTool, bad, CodeInvalidArguments)
		e.fails(ToolCallTool, map[string]any{"server": "limited", "tool": "no_such_tool"}, CodeUnknownTool)
	}
	for i := range 2 {
		if res := e.call(ToolCallTool, echoCall("limited", "ok")); res.IsError {
			t.Fatalf("call %d after refused ones: %s", i+1, text(res))
		}
	}
	e.fails(ToolCallTool, echoCall("limited", "ok"), CodeRateLimited)
	// Wrong schema over the limit: the schema answer, as the schema comes first.
	e.fails(ToolCallTool, bad, CodeInvalidArguments)

	// A tool hidden by the server's filter is unknown, whatever its limit is,
	// and the same holds for the bot's own filter and a server not on its list.
	for range 3 {
		e.fails(ToolCallTool, map[string]any{"server": "hidden", "tool": "get_secret"}, CodeUnknownTool)
	}
	e.hub.SetAccess(accessOf(t, `{"alpha": {"servers": ["limited"], "tools": {"limited": {"denyTools": ["echo"]}}}}`))
	e.fails(ToolCallTool, echoCall("limited", "x"), CodeUnknownTool)
	e.fails(ToolCallTool, echoCall("hidden", "x"), CodeUnknownServer)
}

// The limit comes before the unlock gate: a call over the limit neither asks
// for an approval nor uses one up, and a call the gate refuses is not counted.
func TestCallLimitComesBeforeUnlockGate(t *testing.T) {
	e, fc := rateEnv(t)
	ctx := t.Context()
	e.ok(ToolWakeServer, map[string]any{"server": "limitedmail"}, &map[string]any{})
	call := func(to string) map[string]any {
		return map[string]any{"server": "limitedmail", "tool": "send_mail", "arguments": map[string]any{"to": to}}
	}
	// Locked calls that wait for an approval use no call of the limit (the
	// limit is one call per hour): three of them, then the approved one passes.
	var u unlockInfo
	for range 3 {
		u = lockedDetail(t, e.call(ToolCallTool, call("ops")))
	}
	if _, err := e.unlock.Decide(ctx, u.RequestID, true, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	if res := e.call(ToolCallTool, call("ops")); res.IsError || text(res) != "sent to ops" {
		t.Fatalf("approved call = %q (error %v), want it to pass: the refused locked calls used the limit", text(res), res.IsError)
	}
	// The limit is used up now: no new request is created for the next call.
	before, err := e.store.ListRequests(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	e.fails(ToolCallTool, call("dev"), CodeRateLimited)
	after, err := e.store.ListRequests(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Errorf("a call over the limit created an unlock request (%d pending, was %d)", len(after), len(before))
	}
	// When the window has moved on, the next call is a locked one again.
	fc.Advance(61 * time.Minute)
	lockedDetail(t, e.call(ToolCallTool, call("dev")))
}

// Without a rateLimit nothing is counted or refused (the default).
func TestNoCallLimitByDefault(t *testing.T) {
	e := newEnv(t, nil)
	for range 50 {
		if res := e.call(ToolCallTool, echoCall("local", "x")); res.IsError {
			t.Fatal(text(res))
		}
	}
	// A counter would have the 50 calls and refuse one more at a limit of 1.
	key := ratelimit.Key{Bot: "alpha", Server: "local", Tool: "echo"}
	if !e.hub.limits.Take(key, 1, time.Hour).Allowed {
		t.Error("calls were counted without any limit")
	}
}

// A reload keeps the counters and applies the new limit to the calls already
// counted; removing the limit lifts it.
func TestCallLimitOnReload(t *testing.T) {
	e, _ := rateEnv(t)
	reload := func(rules any) {
		t.Helper()
		servers := rateServers()
		s := servers["limited"].(map[string]any)
		if rules == nil {
			delete(s, "rateLimit")
		} else {
			s["rateLimit"] = rules
		}
		js, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"limited": s}})
		cfg, err := config.Parse(js, os.LookupEnv)
		if err != nil {
			t.Fatal(err)
		}
		changes, err := e.sv.Reload(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		for _, ch := range changes {
			if ch.Name == "limited" && ch.Kind != config.Update {
				t.Fatalf("reload of the limit is %s, want update (no restart)", ch.Kind)
			}
		}
	}
	rate := func(calls int) map[string]any {
		return map[string]any{"echo": map[string]any{"calls": calls, "perMinutes": 60}}
	}
	for range 2 {
		e.call(ToolCallTool, echoCall("limited", "x"))
	}
	e.fails(ToolCallTool, echoCall("limited", "x"), CodeRateLimited)
	reload(rate(3)) // raised: the two counted calls stay, one more is allowed
	if res := e.call(ToolCallTool, echoCall("limited", "x")); res.IsError {
		t.Fatalf("after raising the limit: %s", text(res))
	}
	e.fails(ToolCallTool, echoCall("limited", "x"), CodeRateLimited)
	reload(rate(1)) // lowered below the counted calls: closed
	e.fails(ToolCallTool, echoCall("limited", "x"), CodeRateLimited)
	reload(nil) // removed: open
	for range 5 {
		if res := e.call(ToolCallTool, echoCall("limited", "x")); res.IsError {
			t.Fatalf("after removing the limit: %s", text(res))
		}
	}
}

// Concurrent calls never get more than the limit allows (the CI runs -race).
func TestCallLimitUnderConcurrency(t *testing.T) {
	e, _ := rateEnv(t)
	var ok, limited atomic.Int32
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			res, err := e.client.CallTool(e.t.Context(), &mcp.CallToolParams{Name: ToolCallTool, Arguments: echoCall("limited", "x")})
			if err != nil {
				t.Error(err)
				return
			}
			if !res.IsError {
				ok.Add(1)
				return
			}
			if strings.HasPrefix(text(res), string(CodeRateLimited)+": ") {
				limited.Add(1)
			}
		})
	}
	wg.Wait()
	if ok.Load() != 2 || limited.Load() != 10 {
		t.Errorf("%d calls passed and %d were limited, want 2 and 10", ok.Load(), limited.Load())
	}
}

// The metrics see the refusal as its own outcome.
func TestCallLimitIsCountedAsOutcome(t *testing.T) {
	e, _ := rateEnv(t)
	var mu sync.Mutex
	var events []CallEvent
	e.hub.opts.OnCall = func(ev CallEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}
	for range 3 {
		e.call(ToolCallTool, echoCall("limited", "x"))
	}
	mu.Lock()
	defer mu.Unlock()
	var outcomes []string
	for _, ev := range events {
		outcomes = append(outcomes, ev.Server+"/"+ev.Tool+"/"+ev.Outcome)
	}
	want := []string{"limited/echo/ok", "limited/echo/ok", "limited/echo/rate_limited"}
	if strings.Join(outcomes, " ") != strings.Join(want, " ") {
		t.Errorf("outcomes = %v, want %v", outcomes, want)
	}
}

// Without a bot in the context (which the authentication never allows) the
// limit still applies: it is counted like a bot without a name.
func TestCallLimitWithoutBotStillApplies(t *testing.T) {
	h := New(nil, Options{Now: clock.NewFake(time.Unix(0, 0)).Now})
	cfg := &config.Server{RateLimits: map[string]config.Rate{"echo": {Calls: 1, Window: time.Hour}}}
	release, te := h.takeCall(t.Context(), cfg, "s", "echo")
	if te != nil {
		t.Fatal(te)
	}
	if _, te := h.takeCall(t.Context(), cfg, "s", "echo"); te == nil || te.code != CodeRateLimited {
		t.Fatalf("second call without a bot: %v, want rate_limited", te)
	}
	release()
	if _, te := h.takeCall(t.Context(), cfg, "s", "echo"); te != nil {
		t.Errorf("after the release: %v, want the call allowed", te)
	}
}

// A call over the limit does not wake a sleeping server: the refusal comes
// before the wake, like the filter and the unlock gate.
func TestCallLimitDoesNotWakeASleepingServer(t *testing.T) {
	e, _ := rateEnv(t)
	for range 2 {
		if res := e.call(ToolCallTool, echoCall("limited", "x")); res.IsError {
			t.Fatal(text(res))
		}
	}
	e.ok(ToolSleepServer, map[string]any{"server": "limited"}, &map[string]any{})
	if info, _ := e.sv.Info("limited"); info.Status != supervisor.StatusSleeping {
		t.Fatalf("status after sleep_server = %q, want sleeping", info.Status)
	}
	e.fails(ToolCallTool, echoCall("limited", "x"), CodeRateLimited)
	if info, _ := e.sv.Info("limited"); info.Status != supervisor.StatusSleeping {
		t.Errorf("a call over the limit woke the server: status %q", info.Status)
	}
}
