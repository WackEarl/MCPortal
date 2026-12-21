package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/supervisor"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
	"github.com/WackEarl/mcportal/internal/unlock"
)

// failingStarts makes the first starts of one server fail.
type failingStarts struct {
	supervisor.Connector
	server string
	left   atomic.Int32
}

func (f *failingStarts) Connect(ctx context.Context, srv *config.Server, handshake time.Duration) (supervisor.Conn, error) {
	if srv.Name == f.server && f.left.Add(-1) >= 0 {
		return nil, errors.New("start failed")
	}
	return f.Connector.Connect(ctx, srv, handshake)
}

// usedGrants counts the audit entries that say a grant of alpha was used.
func usedGrants(t *testing.T, e *env) int {
	t.Helper()
	entries, err := e.store.ListAudit(t.Context(), 100, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, a := range entries {
		if a.Event == "grant_used" {
			n++
		}
	}
	return n
}

// approveOnce asks for the call and approves it as a single call.
func approveOnce(t *testing.T, e *env, callArgs map[string]any) {
	t.Helper()
	u := lockedDetail(t, e.call(ToolCallTool, callArgs))
	if _, err := e.unlock.Decide(t.Context(), u.RequestID, true, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
}

// A single-call grant is used up when the call is sent, not before: if the
// server cannot be started the call never leaves MCPortal, and the operator's
// approval must still be there for the next try.
func TestSingleCallGrantSurvivesAStartThatFails(t *testing.T) {
	var starts *failingStarts
	e := newEnvWith(t, nil, func(c supervisor.Connector) supervisor.Connector {
		starts = &failingStarts{Connector: c, server: "mail"}
		starts.left.Store(1)
		return starts
	})
	callArgs := map[string]any{"server": "mail", "tool": "send_mail", "arguments": map[string]any{"to": "ops"}}
	approveOnce(t, e, callArgs)

	e.fails(ToolCallTool, callArgs, CodeServerDown)
	if n := usedGrants(t, e); n != 0 {
		t.Errorf("grant_used entries after a call that was never sent = %d, want 0", n)
	}
	res := e.call(ToolCallTool, callArgs)
	if res.IsError || text(res) != "sent to ops" {
		t.Fatalf("second call = %q (error %v), want the approved call to go through", text(res), res.IsError)
	}
	if n := usedGrants(t, e); n != 1 {
		t.Errorf("grant_used entries after the call was sent = %d, want 1", n)
	}
	e.fails(ToolCallTool, callArgs, CodeLocked) // used up now
}

// Two calls that race for one single-call grant send the call once; the other
// one is told that it is locked again.
func TestSingleCallGrantIsUsedByOneParallelCall(t *testing.T) {
	e := newEnv(t, nil)
	callArgs := map[string]any{"server": "mail", "tool": "send_mail", "arguments": map[string]any{"to": "ops"}}
	approveOnce(t, e, callArgs)

	const callers = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	var sent, locked int
	for range callers {
		wg.Go(func() {
			res, err := e.client.CallTool(t.Context(), &mcp.CallToolParams{Name: ToolCallTool, Arguments: callArgs})
			if err != nil {
				t.Errorf("CallTool error = %v", err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			switch {
			case !res.IsError && text(res) == "sent to ops":
				sent++
			case res.IsError && lockedCode(res):
				locked++
			default:
				t.Errorf("unexpected result %q (error %v)", text(res), res.IsError)
			}
		})
	}
	wg.Wait()
	if sent != 1 || locked != callers-1 {
		t.Errorf("parallel calls: sent %d, locked %d; want 1 and %d", sent, locked, callers-1)
	}
	if n := usedGrants(t, e); n != 1 {
		t.Errorf("grant_used entries = %d, want 1", n)
	}
}

func lockedCode(res *mcp.CallToolResult) bool {
	sc, ok := res.StructuredContent.(map[string]any)
	return ok && sc["code"] == string(CodeLocked)
}

// A call that fails after it was sent has used its grant: the server may have
// acted on it, so the call is not repeated without a new approval.
func TestSingleCallGrantIsUsedWhenTheCallFailsAfterSending(t *testing.T) {
	cmd, args := fakemcp.StdioCommand()
	e := newEnv(t, map[string]any{
		"ops": map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(), "unlock": map[string]any{"tools": []string{"crash"}}},
	})
	callArgs := map[string]any{"server": "ops", "tool": "crash"}
	approveOnce(t, e, callArgs)

	e.fails(ToolCallTool, callArgs, CodeUpstreamError)
	if n := usedGrants(t, e); n != 1 {
		t.Errorf("grant_used entries after a call that was sent = %d, want 1", n)
	}
	e.fails(ToolCallTool, callArgs, CodeLocked)
}

// startHook runs a function when a server of the test is about to start. That
// is the time between the unlock gate, which only checks a single-call grant,
// and the moment the call is sent, which uses it up: a test changes the world
// there (the grant expires or is revoked, the bot gives up, the database goes
// away) and sees that the call is not sent.
type startHook struct {
	supervisor.Connector
	server string
	fn     atomic.Pointer[func(context.Context)]
	starts atomic.Int32
}

func (s *startHook) Connect(ctx context.Context, srv *config.Server, handshake time.Duration) (supervisor.Conn, error) {
	if srv.Name == s.server {
		s.starts.Add(1)
		if f := s.fn.Load(); f != nil {
			(*f)(ctx)
		}
	}
	return s.Connector.Connect(ctx, srv, handshake)
}

func (s *startHook) onStart(f func(context.Context)) { s.fn.Store(&f) }

// onceEnv is an env on a clock the test moves, whose server "mail" runs
// onStart before it starts.
func onceEnv(t *testing.T, extra map[string]any) (*env, *startHook, *clock.Fake) {
	t.Helper()
	var hook *startHook
	clk := clock.NewFake(time.Now())
	e := newEnvClock(t, extra, func(c supervisor.Connector) supervisor.Connector {
		hook = &startHook{Connector: c, server: "mail"}
		return hook
	}, clk)
	return e, hook, clk
}

var mailCall = map[string]any{"server": "mail", "tool": "send_mail", "arguments": map[string]any{"to": "ops"}}

func wasSent(res *mcp.CallToolResult) bool { return !res.IsError && text(res) == "sent to ops" }

// codeOfResult is the code of an error result, which is a struct when the hub
// is called directly and a map after the trip over the wire.
func codeOfResult(res *mcp.CallToolResult) Code {
	var p struct {
		Code Code `json:"code"`
	}
	data, _ := json.Marshal(res.StructuredContent)
	_ = json.Unmarshal(data, &p)
	return p.Code
}

// forward sends mailCall as the bot alpha straight into the hub, with a
// context that the test can cancel.
func forward(ctx context.Context, t *testing.T, e *env) *mcp.CallToolResult {
	t.Helper()
	raw, err := json.Marshal(mailCall)
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.hub.forwardCall(auth.WithBot(ctx, "alpha"), &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: ToolCallTool, Arguments: raw}})
	if err != nil {
		t.Fatalf("forwardCall error = %v", err)
	}
	return res
}

// A grant that ran out before the call is not found by the gate: the call is
// locked and the server is not even started for it.
func TestSingleCallGrantThatExpiredIsNotFoundAtTheGate(t *testing.T) {
	e, hook, clk := onceEnv(t, nil)
	approveOnce(t, e, mailCall)
	clk.Advance(11 * time.Minute) // single-call grants last 10 minutes

	e.fails(ToolCallTool, mailCall, CodeLocked)
	if n := hook.starts.Load(); n != 0 {
		t.Errorf("server starts for a call with an expired approval = %d, want 0", n)
	}
	if n := usedGrants(t, e); n != 0 {
		t.Errorf("grant_used entries = %d, want 0", n)
	}
}

// The same for a grant that the operator took back.
func TestSingleCallGrantThatWasRevokedIsNotFoundAtTheGate(t *testing.T) {
	e, hook, _ := onceEnv(t, nil)
	approveOnce(t, e, mailCall)
	if n, err := e.unlock.Lock(t.Context(), "alpha", "mail"); err != nil || n != 1 {
		t.Fatalf("Lock() = %d, %v, want 1 grant revoked", n, err)
	}

	e.fails(ToolCallTool, mailCall, CodeLocked)
	if n := hook.starts.Load(); n != 0 {
		t.Errorf("server starts for a call with a revoked approval = %d, want 0", n)
	}
}

// What happens to the grant between the gate and the moment the call is sent
// decides whether the call is sent. Whenever the grant cannot be used up the
// call is not sent, whatever the reason: only a grant that was used up lets a
// call through.
func TestSingleCallIsNotSentWhenTheGrantCannotBeUsedUp(t *testing.T) {
	// world is what a case may change while the server starts.
	type world struct {
		t      *testing.T
		e      *env
		clk    *clock.Fake
		cancel context.CancelFunc
	}
	cases := []struct {
		name string
		do   func(w world)
		want Code
	}{
		{"expired", func(w world) { w.clk.Advance(11 * time.Minute) }, CodeLocked},
		{"revoked", func(w world) {
			if _, err := w.e.unlock.Lock(context.WithoutCancel(w.t.Context()), "alpha", "mail"); err != nil {
				w.t.Error(err)
			}
		}, CodeLocked},
		// The operator took the approval back and denied the next request: the
		// last step does not answer "locked" but "deny_cooldown", which is no
		// reason to send the call either.
		{"revoked and denied", func(w world) {
			ctx := context.WithoutCancel(w.t.Context())
			if _, err := w.e.unlock.Lock(ctx, "alpha", "mail"); err != nil {
				w.t.Error(err)
			}
			other := unlock.Call{Bot: "alpha", Server: "mail", Tool: "send_mail", Args: json.RawMessage(`{"to":"elsewhere"}`)}
			_, err := w.e.unlock.Admit(ctx, other)
			le, ok := errors.AsType[*unlock.LockedError](err)
			if !ok {
				w.t.Errorf("Admit() = %v, want a request for the other call", err)
				return
			}
			if _, err := w.e.unlock.Decide(ctx, le.Request.ID, false, nil, "cli", "operator"); err != nil {
				w.t.Error(err)
			}
		}, CodeDenyCooldown},
		{"database fails", func(w world) { _ = w.e.store.Close() }, CodeLocked},
		{"bot gives up", func(w world) { w.cancel() }, CodeTimeout},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, hook, clk := onceEnv(t, nil)
			approveOnce(t, e, mailCall)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			hook.onStart(func(context.Context) { tc.do(world{t, e, clk, cancel}) })

			res := forward(ctx, t, e)
			if wasSent(res) {
				t.Fatalf("the call was sent although its approval could not be used up")
			}
			if got := codeOfResult(res); got != tc.want {
				t.Errorf("code = %q (%s), want %q", got, text(res), tc.want)
			}
			if tc.name != "database fails" { // nothing can be read from a closed database
				if n := usedGrants(t, e); n != 0 {
					t.Errorf("grant_used entries = %d, want 0", n)
				}
			}
		})
	}
}

// A call that is counted for the call limit and then refused because its
// grant is gone is given back: it did not run. The tool allows one call, so
// the next approved call only goes through if the refused one was not kept.
func TestRefusedSingleCallIsGivenBackToTheCallLimit(t *testing.T) {
	e, hook, _ := onceEnv(t, map[string]any{"mail": mailServer(map[string]any{
		"rateLimit": map[string]any{"send_mail": map[string]any{"calls": 1, "perMinutes": 60}}})})
	approveOnce(t, e, mailCall)
	hook.onStart(func(ctx context.Context) {
		if _, err := e.unlock.Lock(context.WithoutCancel(ctx), "alpha", "mail"); err != nil {
			t.Error(err)
		}
	})
	e.fails(ToolCallTool, mailCall, CodeLocked) // gate passes, the grant is gone when the call is to be sent

	hook.onStart(func(context.Context) {})
	res := e.call(ToolCallTool, mailCall)
	if codeOfResult(res) == CodeRateLimited {
		t.Fatalf("the call that was refused at the last step is still counted against the call limit: %s", text(res))
	}
	u := lockedDetail(t, res)
	if _, err := e.unlock.Decide(t.Context(), u.RequestID, true, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	if res := e.call(ToolCallTool, mailCall); !wasSent(res) {
		t.Fatalf("approved call = %q (%s), want it sent", text(res), codeOfResult(res))
	}
}

// mailServer is the server "mail" of newEnv with more settings.
func mailServer(extra map[string]any) map[string]any {
	cmd, args := fakemcp.StdioCommand()
	m := map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(), "unlock": map[string]any{"tools": []string{"send_*"}}}
	maps.Copy(m, extra)
	return m
}

// A call that fails before it was sent keeps the approval, and the bot and the
// log are told so: the bot repeats the call instead of asking for a new
// approval, and the operator reading the log does not wonder.
func TestFailedStartTellsThatTheApprovalStays(t *testing.T) {
	e := newEnvWith(t, nil, func(c supervisor.Connector) supervisor.Connector {
		f := &failingStarts{Connector: c, server: "mail"}
		f.left.Store(1)
		return f
	})
	logs := &bytes.Buffer{}
	e.hub.log = slog.New(slog.NewTextHandler(syncWriter{logs}, nil))
	approveOnce(t, e, mailCall)

	res := e.call(ToolCallTool, mailCall)
	if got := codeOfResult(res); got != CodeServerDown {
		t.Fatalf("code = %q (%s), want %q", got, text(res), CodeServerDown)
	}
	for _, want := range []string{"approval", "not used up", "same call"} {
		if !strings.Contains(text(res), want) {
			t.Errorf("message to the bot = %q, want it to say %q", text(res), want)
		}
	}
	if log := logText(logs); !strings.Contains(log, "single-call approval kept") {
		t.Errorf("log = %q, want a line that the approval was kept", log)
	}
	if res := e.call(ToolCallTool, mailCall); !wasSent(res) {
		t.Fatalf("the repeated call = %q, want it sent on the same approval", text(res))
	}
}

// A call that fails after it was sent has used its approval: nothing stays, and
// the message does not say so. The same for a call that is refused because the
// approval is gone.
func TestCallThatWasSentDoesNotSayTheApprovalStays(t *testing.T) {
	cmd, args := fakemcp.StdioCommand()
	e := newEnv(t, map[string]any{
		"ops": map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(), "unlock": map[string]any{"tools": []string{"crash"}}},
	})
	crash := map[string]any{"server": "ops", "tool": "crash"}
	approveOnce(t, e, crash)
	for i, want := range []Code{CodeUpstreamError, CodeLocked} {
		res := e.call(ToolCallTool, crash)
		if got := codeOfResult(res); got != want {
			t.Fatalf("call %d: code = %q (%s), want %q", i+1, got, text(res), want)
		}
		if strings.Contains(text(res), "not used up") {
			t.Errorf("call %d says that an approval stays: %q", i+1, text(res))
		}
	}
}

// secretMail is a server that only warns about secrets, with a single-call
// lock on send_mail.
func secretMail() map[string]any { return mailServer(map[string]any{"secretScan": true}) }

var secretMailCall = map[string]any{"server": "mail", "tool": "send_mail", "arguments": map[string]any{"to": ghToken}}

// argumentFindings counts the findings in the arguments of calls that were
// reported (a result has its own).
func argumentFindings(rec *secretRecorder) int {
	n := 0
	for _, ev := range rec.events() {
		if ev.Direction == DirectionArguments {
			n++
		}
	}
	return n
}

// The warning about a secret in the arguments is for a call that was sent. A
// call whose approval is gone by the time it is to be sent, or whose server
// does not start, is not sent and is not reported.
func TestSecretWarnedOnlyForACallThatWasSent(t *testing.T) {
	e, hook, _ := onceEnv(t, map[string]any{"mail": secretMail()})
	rec := &secretRecorder{}
	e.hub.opts.OnSecret = rec.on
	approveOnce(t, e, secretMailCall)

	hook.onStart(func(ctx context.Context) {
		if _, err := e.unlock.Lock(context.WithoutCancel(ctx), "alpha", "mail"); err != nil {
			t.Error(err)
		}
	})
	e.fails(ToolCallTool, secretMailCall, CodeLocked)
	if n := argumentFindings(rec); n != 0 {
		t.Errorf("secret_warned events for a call that was refused when it was to be sent = %d, want 0", n)
	}

	hook.onStart(func(context.Context) {})
	approveOnce(t, e, secretMailCall)
	if res := e.call(ToolCallTool, secretMailCall); res.IsError {
		t.Fatalf("approved call = %q, want it sent", text(res))
	}
	if n := argumentFindings(rec); n != 1 {
		t.Errorf("secret_warned events for the call that was sent = %d, want 1 (in all, none of them for the refused call)", n)
	}
}

func TestSecretNotWarnedForACallWhoseServerDoesNotStart(t *testing.T) {
	cmd, args := fakemcp.StdioCommand()
	warned := map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(), "secretScan": true}
	e := newEnvWith(t, map[string]any{"warned": warned}, func(c supervisor.Connector) supervisor.Connector {
		f := &failingStarts{Connector: c, server: "warned"}
		f.left.Store(1)
		return f
	})
	rec := &secretRecorder{}
	e.hub.opts.OnSecret = rec.on

	e.fails(ToolCallTool, echoCall("warned", "token "+ghToken), CodeServerDown)
	if n := argumentFindings(rec); n != 0 {
		t.Errorf("secret_warned events for a call that was never sent = %d, want 0", n)
	}
	if res := e.call(ToolCallTool, echoCall("warned", "token "+ghToken)); res.IsError {
		t.Fatalf("second call = %q, want it sent", text(res))
	}
	if n := argumentFindings(rec); n != 1 {
		t.Errorf("secret_warned events for the call that was sent = %d, want 1 (in all, none of them for the call that was not sent)", n)
	}
}
