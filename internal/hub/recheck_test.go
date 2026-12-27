package hub

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/ratelimit"
	"github.com/WackEarl/mcportal/internal/supervisor"
	"github.com/WackEarl/mcportal/internal/unlock"
)

// callCounter counts the calls that reach a server.
type callCounter struct {
	supervisor.Connector
	calls atomic.Int32
}

type countedConn struct {
	supervisor.Conn
	calls *atomic.Int32
}

func (c countedConn) Call(ctx context.Context, name string, args any, idle time.Duration) (*mcp.CallToolResult, error) {
	c.calls.Add(1)
	return c.Conn.Call(ctx, name, args, idle)
}

func (c *callCounter) Connect(ctx context.Context, srv *config.Server, handshake time.Duration) (supervisor.Conn, error) {
	conn, err := c.Connector.Connect(ctx, srv, handshake)
	if err != nil {
		return nil, err
	}
	return countedConn{conn, &c.calls}, nil
}

// The configurations of "mail": send_mail allows one call an hour, so that a
// call that is not given back shows.
var (
	sendLocked       = map[string]any{"tools": []string{"send_*"}, "maxMinutes": 60}
	sendLockedByRule = map[string]any{"maxMinutes": 60, "rules": []any{map[string]any{
		"tools": []string{"send_mail"}, "when": []any{map[string]any{"arg": "/to", "notUnder": "/files"}},
	}}}
	sendOpen = map[string]any{"tools": []string{"crash"}, "maxMinutes": 60} // send_mail is open
)

func recheckMail(unlockCfg map[string]any, extra map[string]any) map[string]any {
	m := mailServer(extra)
	m["unlock"] = unlockCfg
	m["rateLimit"] = map[string]any{"send_mail": map[string]any{"calls": 1, "perMinutes": 60}}
	return m
}

// recheckWorld is a sleeping server "mail" and what a case changes while it
// starts for a call. Its methods run on the goroutine of the start, so they
// report with Errorf.
type recheckWorld struct {
	t     *testing.T
	e     *env
	clk   *clock.Fake
	hook  *startHook
	calls *atomic.Int32
	ctx   context.Context //nolint:containedctx // of the test, without its end
}

func newRecheckWorld(t *testing.T, unlockCfg map[string]any) *recheckWorld {
	t.Helper()
	w := &recheckWorld{t: t, clk: clock.NewFake(time.Now()), ctx: context.WithoutCancel(t.Context())}
	w.e = newEnvClock(t, map[string]any{"mail": recheckMail(unlockCfg, nil)}, func(c supervisor.Connector) supervisor.Connector {
		counter := &callCounter{Connector: c}
		w.calls = &counter.calls
		w.hook = &startHook{Connector: counter, server: "mail"}
		return w.hook
	}, w.clk)
	return w
}

// reload applies a new configuration of "mail"; it must not restart the server.
func (w *recheckWorld) reload(unlockCfg, extra map[string]any) {
	js, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"mail": recheckMail(unlockCfg, extra)}})
	cfg, err := config.Parse(js, os.LookupEnv)
	if err != nil {
		w.t.Error(err)
		return
	}
	if msg := cfg.Servers["mail"].Error; msg != "" {
		w.t.Errorf("config error of mail: %s", msg)
	}
	changes, err := w.e.sv.Reload(w.ctx, cfg)
	if err != nil {
		w.t.Error(err)
	}
	for _, ch := range changes {
		if ch.Name == "mail" && ch.Kind != config.Update {
			w.t.Errorf("reload of mail is %s, want update", ch.Kind)
		}
	}
}

func (w *recheckWorld) access(bots string) {
	cfg, err := config.Parse([]byte(`{"mcpServers": {"local": {"command": "x"}, "mail": {"command": "x"}}, `+bots+`}`), os.LookupEnv)
	if err != nil {
		w.t.Error(err)
		return
	}
	w.e.hub.SetAccess(cfg.Access)
}

func (w *recheckWorld) grantWindow() {
	if _, err := w.e.unlock.GrantInAdvance(w.ctx, "alpha", "mail", "send_mail", 20, "cli", "operator"); err != nil {
		w.t.Error(err)
	}
}

// hasOnce reports whether the single-call grant for mailCall is still there.
func (w *recheckWorld) hasOnce() bool {
	via, err := w.e.unlock.Check(w.ctx, unlock.Call{Bot: "alpha", Server: "mail", Tool: "send_mail", Args: json.RawMessage(`{"to":"ops"}`)})
	return err == nil && via == unlock.ViaSingleCall
}

// limitFree reports whether the one call an hour is still to be had, without
// using it.
func (w *recheckWorld) limitFree() bool {
	key := ratelimit.Key{Bot: "alpha", Server: "mail", Tool: "send_mail"}
	r := w.e.hub.limits.Take(key, 1, time.Hour)
	if r.Allowed {
		w.e.hub.limits.Release(key, r)
	}
	return r.Allowed
}

// wantCalls checks how many calls the server got and how many uses of a grant
// the audit log has.
func (w *recheckWorld) wantCalls(calls int32, used int) {
	w.t.Helper()
	if n := w.calls.Load(); n != calls {
		w.t.Errorf("calls that reached the server = %d, want %d", n, calls)
	}
	if n := usedGrants(w.t, w.e); n != used {
		w.t.Errorf("grant_used entries = %d, want %d", n, used)
	}
}

// A call passes the checks, the server starts for it, and in that time it is no
// longer allowed: it is not sent, and the bot gets the answer it would have got
// had it called later.
func TestRecheckBeforeSendRefuses(t *testing.T) {
	window := func(w *recheckWorld) { w.grantWindow() }
	once := func(w *recheckWorld) { approveOnce(w.t, w.e, mailCall) }
	open := func(*recheckWorld) {}
	const unlisted = `"bots": {"alpha": {"servers": ["local"]}}`
	denySend := map[string]any{"denyTools": []string{"send_mail"}}
	cases := []struct {
		name      string
		unlockCfg map[string]any
		prepare   func(w *recheckWorld)
		during    func(w *recheckWorld)
		want      Code
		used      int    // grant_used entries: the gate writes one for a window
		says      string // part of the answer
		keepsOnce bool
		outcome   string // of the call event, if not the code
	}{
		{name: "window revoked by the operator", unlockCfg: sendLocked, prepare: window, during: func(w *recheckWorld) {
			if n, err := w.e.unlock.Revoke(w.ctx, "alpha", "mail", "operator"); err != nil || n != 1 {
				w.t.Errorf("Revoke() = %d, %v", n, err)
			}
		}, want: CodeLocked, used: 1, says: "tell the operator the code"},
		{name: "lock_server", unlockCfg: sendLocked, prepare: window, during: func(w *recheckWorld) {
			res, err := w.e.client.CallTool(w.ctx, &mcp.CallToolParams{Name: ToolLockServer, Arguments: map[string]any{"server": "mail"}})
			if err != nil || res.IsError {
				w.t.Errorf("lock_server = %+v, %v", res, err)
			}
		}, want: CodeLocked, used: 1, says: "tell the operator the code"},
		{name: "window expired", unlockCfg: sendLocked, prepare: window, during: func(w *recheckWorld) {
			w.clk.Advance(21 * time.Minute)
		}, want: CodeLocked, used: 1, says: "tell the operator the code"},
		{name: "maxMinutes lowered", unlockCfg: sendLocked, prepare: window, during: func(w *recheckWorld) {
			w.clk.Advance(6 * time.Minute)
			w.reload(map[string]any{"tools": []string{"send_*"}, "maxMinutes": 5}, nil)
		}, want: CodeLocked, used: 1, says: "tell the operator the code"},
		{name: "open tool locked by unlock.tools", unlockCfg: sendOpen, prepare: open, during: func(w *recheckWorld) {
			w.reload(sendLocked, nil)
		}, want: CodeLocked, says: "tell the operator the code"},
		{name: "open tool locked by a rule", unlockCfg: sendOpen, prepare: open, during: func(w *recheckWorld) {
			w.reload(sendLockedByRule, nil)
		}, want: CodeLocked, says: "because of its arguments"},
		{name: "window, denyTools of the server", unlockCfg: sendLocked, prepare: window, during: func(w *recheckWorld) {
			w.reload(sendLocked, denySend)
		}, want: CodeUnknownTool, used: 1},
		{name: "open tool, denyTools of the server", unlockCfg: sendOpen, prepare: open, during: func(w *recheckWorld) {
			w.reload(sendOpen, denySend)
		}, want: CodeUnknownTool},
		{name: "open tool, denyTools of the role", unlockCfg: sendOpen, prepare: open, during: func(w *recheckWorld) {
			w.access(`"roles": {"r": {"servers": {"allow": ["mail"]}, "tools": {"mail": {"denyTools": ["send_mail"]}}}}, "bots": {"alpha": {"role": "r"}}`)
		}, want: CodeUnknownTool},
		{name: "open tool, server taken from the bot", unlockCfg: sendOpen, prepare: open, during: func(w *recheckWorld) {
			w.access(unlisted)
		}, want: CodeUnknownServer, outcome: OutcomeDenied},
		{name: "window, server taken from the bot", unlockCfg: sendLocked, prepare: window, during: func(w *recheckWorld) {
			w.access(unlisted)
		}, want: CodeUnknownServer, used: 1, outcome: OutcomeDenied},
		{name: "single call, denyTools of the server", unlockCfg: sendLocked, prepare: once, during: func(w *recheckWorld) {
			w.reload(sendLocked, denySend)
		}, want: CodeUnknownTool, keepsOnce: true},
		{name: "single call, server taken from the bot", unlockCfg: sendLocked, prepare: once, during: func(w *recheckWorld) {
			w.access(unlisted)
		}, want: CodeUnknownServer, keepsOnce: true, outcome: OutcomeDenied},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newRecheckWorld(t, tc.unlockCfg)
			var events []CallEvent
			tc.prepare(w)
			w.e.hub.opts.OnCall = func(ev CallEvent) { events = append(events, ev) }
			w.hook.onStart(func(context.Context) { tc.during(w) })

			res := w.e.call(ToolCallTool, mailCall)
			if got := codeOfResult(res); got != tc.want || !strings.Contains(text(res), tc.says) {
				t.Errorf("answer = %q (code %q), want code %q and %q", text(res), got, tc.want, tc.says)
			}
			w.wantCalls(0, tc.used)
			if n := w.hook.starts.Load(); n != 1 {
				t.Errorf("server starts = %d, want 1: the call has to pass the gate", n)
			}
			if !w.limitFree() {
				t.Error("the refused call still counts against the call limit")
			}
			if tc.keepsOnce && !w.hasOnce() {
				t.Error("the single-call approval is gone")
			}
			wantOutcome := string(tc.want)
			if tc.outcome != "" {
				wantOutcome = tc.outcome
			}
			if len(events) != 1 || events[0].Outcome != wantOutcome || events[0].Server != "mail" {
				t.Errorf("call events = %+v, want one of mail with outcome %q", events, wantOutcome)
			}

			// The same call now meets the change at the stages: same answer.
			if again := w.e.call(ToolCallTool, mailCall); !tc.keepsOnce && text(again) != text(res) {
				t.Errorf("answer at the gate = %q, before the send it was %q", text(again), text(res))
			}
			if n := w.calls.Load(); n != 0 {
				t.Errorf("calls that reached the server after the second try = %d, want 0", n)
			}
		})
	}
}

// The database fails while the server starts: the window cannot be checked and
// the call is not sent.
func TestRecheckBeforeSendRefusesWithoutADatabase(t *testing.T) {
	w := newRecheckWorld(t, sendLocked)
	w.grantWindow()
	w.hook.onStart(func(context.Context) { _ = w.e.store.Close() })
	w.e.fails(ToolCallTool, mailCall, CodeLocked)
	if n := w.calls.Load(); n != 0 {
		t.Errorf("calls that reached the server = %d, want 0", n)
	}
	if !w.limitFree() {
		t.Error("the refused call still counts against the call limit")
	}
}

// What is still allowed is sent, once, with one entry per use of a grant.
func TestRecheckBeforeSendLetsAllowedCallsPass(t *testing.T) {
	nothing := func(*recheckWorld) {}
	for _, tc := range []struct {
		name      string
		unlockCfg map[string]any
		prepare   func(w *recheckWorld)
		during    func(w *recheckWorld)
		used      int
	}{
		{"window unchanged", sendLocked, (*recheckWorld).grantWindow, nothing, 1},
		{"window revoked and granted again", sendLocked, (*recheckWorld).grantWindow, func(w *recheckWorld) {
			if _, err := w.e.unlock.Revoke(w.ctx, "alpha", "mail", "operator"); err != nil {
				w.t.Error(err)
			}
			w.grantWindow()
		}, 1},
		{"lock removed by a reload", sendLocked, (*recheckWorld).grantWindow, func(w *recheckWorld) { w.reload(sendOpen, nil) }, 1},
		{"open tool unchanged", sendOpen, nothing, nothing, 0},
		{"open tool locked, with a window", sendOpen, nothing, func(w *recheckWorld) {
			w.reload(sendLocked, nil)
			w.grantWindow()
		}, 1},
		{"single call", sendLocked, func(w *recheckWorld) { approveOnce(w.t, w.e, mailCall) }, nothing, 1},
		{"single call, lock removed by a reload", sendLocked, func(w *recheckWorld) { approveOnce(w.t, w.e, mailCall) },
			func(w *recheckWorld) { w.reload(sendOpen, nil) }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newRecheckWorld(t, tc.unlockCfg)
			tc.prepare(w)
			w.hook.onStart(func(context.Context) { tc.during(w) })
			if res := w.e.call(ToolCallTool, mailCall); !wasSent(res) {
				t.Errorf("answer = %q, want the call sent", text(res))
			}
			w.wantCalls(1, tc.used)
			if w.limitFree() {
				t.Error("the call that was sent does not count against the call limit")
			}
			if w.hasOnce() {
				t.Error("the single-call approval is still there after the call was sent")
			}
		})
	}
}

// A tool that was open at the gate is locked while the server starts, and the
// bot holds a single-call approval for the call from before. The call is not
// marked as never to be repeated, so it must not use the approval; the bot is
// asked to repeat it, and that call goes through on it.
func TestRecheckBeforeSendKeepsASingleCallTheGateDidNotSee(t *testing.T) {
	w := newRecheckWorld(t, sendLocked)
	approveOnce(t, w.e, mailCall)
	w.reload(sendOpen, nil)
	w.hook.onStart(func(context.Context) { w.reload(sendLocked, nil) })

	if msg := w.e.fails(ToolCallTool, mailCall, CodeLocked); !strings.Contains(msg, "repeat the same call") {
		t.Errorf("answer = %q, want it to ask for the same call again", msg)
	}
	w.wantCalls(0, 0)
	if !w.hasOnce() || !w.limitFree() {
		t.Errorf("approval there: %v, call limit free: %v, want both", w.hasOnce(), w.limitFree())
	}

	if res := w.e.call(ToolCallTool, mailCall); !wasSent(res) {
		t.Errorf("repeated call = %q, want it sent", text(res))
	}
	if noRetry, ok := w.e.spy.last(); !ok || !noRetry {
		t.Error("the call on the single-call approval is not marked as never to be repeated")
	}
	w.wantCalls(1, 1)
}
