package unlock

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/store"
)

// fakeApprover records requests and answers Reconcile from a table.
type fakeApprover struct {
	mu       sync.Mutex
	requests []ApprovalRequest
	outcomes map[string]Outcome
	fail     error
	n        int

	cancelCalls []string
	cancelErr   error

	// afterRequest, if set, runs once a run exists at the approval service
	// and before Request returns it, like a callback that overtakes the
	// answer.
	afterRequest func(ApprovalRequest, RunRef)
}

func (f *fakeApprover) Request(_ context.Context, r ApprovalRequest) (RunRef, error) {
	f.mu.Lock()
	if f.fail != nil {
		f.mu.Unlock()
		return RunRef{}, f.fail
	}
	f.n++
	f.requests = append(f.requests, r)
	run := RunRef{ID: "run-" + strconv.Itoa(f.n), ApprovalURL: "https://approve.example/" + strconv.Itoa(f.n)}
	hook := f.afterRequest
	f.mu.Unlock()
	if hook != nil {
		hook(r, run)
	}
	return run, nil
}

func (f *fakeApprover) Reconcile(_ context.Context, run RunRef) (Outcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return Outcome{}, f.fail
	}
	return f.outcomes[run.ID], nil
}

// Cancel records the run and fails with cancelErr (when set).
func (f *fakeApprover) Cancel(_ context.Context, run RunRef) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancelCalls = append(f.cancelCalls, run.ID)
	return f.cancelErr
}

func (f *fakeApprover) cancels() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cancelCalls...)
}

func (f *fakeApprover) setCancelErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancelErr = err
}

func (f *fakeApprover) set(runID string, o Outcome) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.outcomes[runID] = o
}

func (f *fakeApprover) last() ApprovalRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[len(f.requests)-1]
}

type env struct {
	svc   *Service
	st    *store.Store
	clk   *clock.Fake
	appr  *fakeApprover
	ended chan string
	dir   string // of the database
}

func newEnv(t *testing.T, withApprover bool) *env {
	t.Helper()
	clk := clock.NewFake(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	dir := filepath.Join(t.TempDir(), "data")
	st, err := store.Open(t.Context(), dir, clk)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e := &env{dir: dir, st: st, clk: clk, appr: &fakeApprover{outcomes: map[string]Outcome{}}, ended: make(chan string, 10)}
	opts := Options{
		Store: st, Clock: clk,
		Limits: func(server string) (int, bool) {
			switch server {
			case "mail":
				return 30, true
			case "once-only":
				return 0, true
			}
			return 0, false
		},
		// Every tool of mail except read is locked.
		ToolLocked: func(server, tool string) bool { return server == "mail" && tool != "read" },
		OnGrantsEnded: func(_ context.Context, server string, _, holders []string) {
			if len(holders) == 0 {
				e.ended <- server
			}
		},
	}
	if withApprover {
		opts.Approver = e.appr
	}
	e.svc = New(opts)
	return e
}

func call(bot, tool, args string) Call {
	return Call{Bot: bot, Server: "mail", Tool: tool, Args: json.RawMessage(args)}
}

func lockedErr(t *testing.T, err error) *LockedError {
	t.Helper()
	le, ok := errors.AsType[*LockedError](err)
	if !ok {
		t.Fatalf("error = %v, want *LockedError", err)
	}
	return le
}

func TestGateCreatesSingleCallRequestAndConsumesGrantOnce(t *testing.T) {
	e := newEnv(t, false)
	ctx := t.Context()
	le := lockedErr(t, e.svc.Gate(ctx, call("alpha", "send", `{"to": "x", "n": 1}`)))
	r := le.Request
	if r.Minutes != 0 || r.Tool != "send" || r.ArgHash == "" || le.Other || r.Code == "" {
		t.Errorf("request = %+v, other %v", r, le.Other)
	}
	// Same call again (keys reordered): the same open request.
	if le2 := lockedErr(t, e.svc.Gate(ctx, call("alpha", "send", `{"n":1,"to":"x"}`))); le2.Request.ID != r.ID || le2.Other {
		t.Errorf("repeated call: request %s other %v, want %s", le2.Request.ID, le2.Other, r.ID)
	}
	// Another call while one request is open: reported as another call.
	if le3 := lockedErr(t, e.svc.Gate(ctx, call("alpha", "send", `{"to": "y"}`))); le3.Request.ID != r.ID || !le3.Other {
		t.Errorf("other call: request %s other %v", le3.Request.ID, le3.Other)
	}
	if _, err := e.svc.Decide(ctx, r.ID, true, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	// The grant is bound to bot, tool and arguments.
	if err := e.svc.Gate(ctx, call("beta", "send", `{"to": "x", "n": 1}`)); !errors.Is(err, ErrLocked) {
		t.Errorf("other bot: %v, want locked", err)
	}
	if err := e.svc.Gate(ctx, call("alpha", "send", `{"to": "x", "n": 2}`)); !errors.Is(err, ErrLocked) {
		t.Errorf("other arguments: %v, want locked", err)
	}
	if err := e.svc.Gate(ctx, call("alpha", "send", `{"to": "x", "n": 1}`)); err != nil {
		t.Errorf("granted call: %v, want nil", err)
	}
	if err := e.svc.Gate(ctx, call("alpha", "send", `{"to": "x", "n": 1}`)); !errors.Is(err, ErrLocked) {
		t.Errorf("second use of a single-call grant: %v, want locked", err)
	}
}

// Check finds a single-call grant without using it up; Admit uses it up, once.
func TestCheckLeavesASingleCallGrantForAdmit(t *testing.T) {
	e := newEnv(t, false)
	ctx := t.Context()
	c := call("alpha", "send", `{"to": "x"}`)
	// Without a grant Check asks like Admit does, and names the same request.
	first := lockedErr(t, errOf(e.svc.Check(ctx, c)))
	if _, err := e.svc.Decide(ctx, first.Request.ID, true, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if via, err := e.svc.Check(ctx, c); err != nil || via != ViaSingleCall {
			t.Fatalf("Check #%d = %v, %v, want the single-call grant", i+1, via, err)
		}
	}
	if _, err := e.svc.Check(ctx, call("alpha", "send", `{"to": "y"}`)); !errors.Is(err, ErrLocked) {
		t.Errorf("Check(other arguments) = %v, want locked", err)
	}
	if _, err := e.svc.Check(ctx, call("beta", "send", `{"to": "x"}`)); !errors.Is(err, ErrLocked) {
		t.Errorf("Check(other bot) = %v, want locked", err)
	}
	if via, err := e.svc.Admit(ctx, c); err != nil || via != ViaSingleCall {
		t.Fatalf("Admit() = %v, %v, want the single-call grant", via, err)
	}
	if _, err := e.svc.Check(ctx, c); !errors.Is(err, ErrLocked) {
		t.Errorf("Check() after Admit = %v, want locked", err)
	}
	if _, err := e.svc.Admit(ctx, c); !errors.Is(err, ErrLocked) {
		t.Errorf("second Admit() = %v, want locked", err)
	}
	// An expired grant is not found.
	r := lockedErr(t, errOf(e.svc.Check(ctx, c))).Request
	if _, err := e.svc.Decide(ctx, r.ID, true, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(11 * time.Minute)
	if _, err := e.svc.Check(ctx, c); !errors.Is(err, ErrLocked) {
		t.Errorf("Check() of an expired grant = %v, want locked", err)
	}
}

func errOf(_ Admission, err error) error { return err }

func TestTimeWindowGrantCoversItsToolUntilExpiry(t *testing.T) {
	e := newEnv(t, false)
	ctx := t.Context()
	minutes := 20
	st, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "send", Minutes: &minutes})
	if err != nil || st.Granted || st.Request.Minutes != 20 || st.Request.State != store.StatePending {
		t.Fatalf("RequestUnlock() = %+v, %v", st, err)
	}
	if _, err := e.svc.Decide(ctx, st.Request.ID, true, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Gate(ctx, call("alpha", "send", `{}`)); err != nil {
		t.Errorf("Gate(send) = %v, want nil", err)
	}
	again, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "send"})
	if err != nil || !again.Granted || !again.UnlockedUntil.Equal(e.clk.Now().Add(20*time.Minute)) {
		t.Errorf("RequestUnlock(granted) = %+v, %v", again, err)
	}
	e.clk.Advance(20 * time.Minute)
	if err := e.svc.Gate(ctx, call("alpha", "send", `{}`)); !errors.Is(err, ErrLocked) {
		t.Errorf("Gate(after expiry) = %v, want locked", err)
	}
}

// A time window covers the tool the bot asked for and no other locked tool.
func TestTimeWindowDoesNotCoverOtherTools(t *testing.T) {
	e := newEnv(t, false)
	ctx := t.Context()
	minutes := 20
	st, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "send", Minutes: &minutes})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Decide(ctx, st.Request.ID, true, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Gate(ctx, call("alpha", "send", `{}`)); err != nil {
		t.Errorf("Gate(send) = %v, want nil: the window is for send", err)
	}
	if err := e.svc.Gate(ctx, call("alpha", "delete", `{}`)); !errors.Is(err, ErrLocked) {
		t.Errorf("Gate(delete) = %v, want locked: the window is for send only", err)
	}
	if err := e.svc.Gate(ctx, call("beta", "send", `{}`)); !errors.Is(err, ErrLocked) {
		t.Errorf("Gate(send as another bot) = %v, want locked: the window is for alpha", err)
	}
}

// Windows for two tools of the same server are independent.
func TestTimeWindowsOfTwoToolsAreIndependent(t *testing.T) {
	e := newEnv(t, false)
	ctx := t.Context()
	minutes := 20
	for _, tool := range []string{"send", "delete"} {
		st, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: tool, Minutes: &minutes})
		if err != nil || st.Granted || st.Other || st.Request.Tool != tool {
			t.Fatalf("RequestUnlock(%s) = %+v, %v, want a new pending request for it", tool, st, err)
		}
		if _, err := e.svc.Decide(ctx, st.Request.ID, true, nil, "cli", "operator"); err != nil {
			t.Fatal(err)
		}
	}
	for _, tool := range []string{"send", "delete"} {
		if err := e.svc.Gate(ctx, call("alpha", tool, `{}`)); err != nil {
			t.Errorf("Gate(%s) with both windows = %v, want nil", tool, err)
		}
	}
	if err := e.svc.Gate(ctx, call("alpha", "forward", `{}`)); !errors.Is(err, ErrLocked) {
		t.Errorf("Gate(forward) = %v, want locked: no window names it", err)
	}
	if w, err := e.svc.Windows(ctx, "alpha", "mail"); err != nil || len(w) != 2 {
		t.Errorf("Windows() = %+v, %v, want one per tool", w, err)
	}
	// Locking ends all of the bot's windows of the server.
	if n, err := e.svc.Lock(ctx, "alpha", "mail"); err != nil || n != 2 {
		t.Errorf("Lock() = %d, %v, want 2", n, err)
	}
}

// request_unlock needs a tool that names one locked tool.
func TestRequestUnlockNeedsOneLockedTool(t *testing.T) {
	e := newEnv(t, false)
	ctx := t.Context()
	minutes := 10
	for _, tc := range []struct{ name, tool string }{
		{"no tool", ""},
		{"wildcard", "send_*"},
		{"star", "*"},
		{"tool that is not locked", "read"},
	} {
		st, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: tc.tool, Minutes: &minutes})
		if !errors.Is(err, ErrNotAllowed) {
			t.Errorf("RequestUnlock(%s) = %+v, %v, want ErrNotAllowed", tc.name, st, err)
		}
	}
	if got, err := e.st.ListRequests(ctx, true); err != nil || len(got) != 0 {
		t.Errorf("open requests after the refused ones = %+v, %v, want none", got, err)
	}
}

// While a request is open, a request for another tool is answered with the
// open one and says so.
func TestRequestUnlockForAnotherToolReportsThePendingRequest(t *testing.T) {
	e := newEnv(t, false)
	ctx := t.Context()
	first, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "send"})
	if err != nil || first.Other {
		t.Fatalf("RequestUnlock(send) = %+v, %v", first, err)
	}
	same, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "send"})
	if err != nil || same.Other || same.Request.ID != first.Request.ID {
		t.Errorf("RequestUnlock(send again) = %+v, %v, want the same request and no Other", same, err)
	}
	other, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "delete"})
	if err != nil || !other.Other || other.Request.ID != first.Request.ID || other.Request.Tool != "send" {
		t.Errorf("RequestUnlock(delete) = %+v, %v, want the pending request for send with Other", other, err)
	}
}

// An unlock in advance is for one tool, like every window.
func TestGrantInAdvanceNeedsOneLockedTool(t *testing.T) {
	e := newEnv(t, false)
	ctx := t.Context()
	for _, tool := range []string{"", "*", "send_*", "read"} {
		if _, err := e.svc.GrantInAdvance(ctx, "alpha", "mail", tool, 10, "cli", "operator"); !errors.Is(err, ErrNotAllowed) {
			t.Errorf("GrantInAdvance(tool %q) = %v, want ErrNotAllowed", tool, err)
		}
	}
	if _, err := e.svc.GrantInAdvance(ctx, "alpha", "mail", "send", 10, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Gate(ctx, call("alpha", "send", `{}`)); err != nil {
		t.Errorf("Gate(send) = %v, want nil", err)
	}
	if err := e.svc.Gate(ctx, call("alpha", "delete", `{}`)); !errors.Is(err, ErrLocked) {
		t.Errorf("Gate(delete) = %v, want locked", err)
	}
}

// A window covers one tool: none can be granted without a tool, and a running
// window for send does not open a call that names no tool.
func TestGrantWithoutToolOpensNothing(t *testing.T) {
	e := newEnv(t, false)
	ctx := t.Context()
	if _, err := e.st.GrantWindow(ctx, "g1", "alpha", "mail", "", time.Hour, "cli", "op"); !errors.Is(err, store.ErrToolRequired) {
		t.Fatalf("GrantWindow(no tool) = %v, want store.ErrToolRequired", err)
	}
	if _, err := e.st.GrantWindow(ctx, "g2", "alpha", "mail", "send", time.Hour, "cli", "op"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := e.svc.UnlockedUntil(ctx, "alpha", "mail", "send"); err != nil || !ok {
		t.Fatalf("UnlockedUntil(send) = %v, %v, want the window", ok, err)
	}
	if until, ok, err := e.svc.UnlockedUntil(ctx, "alpha", "mail", ""); err != nil || ok || !until.IsZero() {
		t.Errorf("UnlockedUntil(no tool) = %v, %v, %v, want locked", until, ok, err)
	}
	if err := e.svc.Gate(ctx, call("alpha", "", `{}`)); !errors.Is(err, ErrLocked) {
		t.Errorf("Gate(no tool) = %v, want locked", err)
	}
}

func TestRequestUnlockLimits(t *testing.T) {
	e := newEnv(t, false)
	ctx := t.Context()
	big, zero := 500, 0
	st, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "send", Minutes: &big})
	if err != nil || !st.Capped || st.Request.Minutes != 30 {
		t.Errorf("RequestUnlock(500 min) = %+v, %v; want capped to 30", st, err)
	}
	if _, err := e.svc.RequestUnlock(ctx, Ask{Bot: "beta", Server: "mail", Tool: "send", Minutes: &zero}); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("RequestUnlock(0 min) = %v, want ErrNotAllowed", err)
	}
	if _, err := e.svc.RequestUnlock(ctx, Ask{Bot: "beta", Server: "once-only"}); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("RequestUnlock(maxMinutes 0) = %v, want ErrNotAllowed", err)
	}
	if _, err := e.svc.RequestUnlock(ctx, Ask{Bot: "beta", Server: "open"}); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("RequestUnlock(not locked) = %v, want ErrNotAllowed", err)
	}
	// Default duration: 60, capped to maxMinutes 30.
	if st, err := e.svc.RequestUnlock(ctx, Ask{Bot: "gamma", Server: "mail", Tool: "send"}); err != nil || st.Request.Minutes != 30 {
		t.Errorf("RequestUnlock(default) minutes = %d, %v", st.Request.Minutes, err)
	}
	// The operator's choice is capped as well.
	r := st.Request
	more := 120
	if _, err := e.svc.Decide(ctx, r.ID, true, &more, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	if until, _, _ := e.svc.UnlockedUntil(ctx, "alpha", "mail", "send"); !until.Equal(e.clk.Now().Add(30 * time.Minute)) {
		t.Errorf("unlocked until %v, want capped to 30 min", until)
	}
}

func TestDenialCooldown(t *testing.T) {
	e := newEnv(t, false)
	ctx := t.Context()
	st, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "send"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Decide(ctx, st.Request.ID, false, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "send"}); !errors.Is(err, ErrDenied) {
		t.Errorf("RequestUnlock(after denial) = %v, want ErrDenied", err)
	}
	err = e.svc.Gate(ctx, call("alpha", "send", `{}`))
	ce, ok := errors.AsType[*CooldownError](err)
	if !ok || !ce.Until.Equal(e.clk.Now().Add(2*time.Minute)) {
		t.Errorf("Gate(after denial) = %v, want cooldown until +2 min", err)
	}
	if err := e.svc.Gate(ctx, call("beta", "send", `{}`)); !errors.Is(err, ErrLocked) {
		t.Errorf("other bot during cooldown: %v, want locked", err)
	}
	e.clk.Advance(2 * time.Minute)
	if err := e.svc.Gate(ctx, call("alpha", "send", `{}`)); !errors.Is(err, ErrLocked) {
		t.Errorf("Gate(after cooldown) = %v, want locked", err)
	}
}

// A bot that repeats a denied call only after the cooldown is told once
// that it was denied; the call after that creates a new request.
func TestDeniedCallIsReportedOnceAfterTheCooldown(t *testing.T) {
	e := newEnv(t, false)
	ctx := t.Context()
	le := lockedErr(t, e.svc.Gate(ctx, call("alpha", "send", `{"to":"x"}`)))
	if _, err := e.svc.Decide(ctx, le.Request.ID, false, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	decided := e.clk.Now()
	e.clk.Advance(4 * time.Minute) // past the 2 min cooldown

	err := e.svc.Gate(ctx, call("alpha", "send", `{"to":"x"}`))
	de, ok := errors.AsType[*DeniedError](err)
	if !ok || !de.At.Equal(decided) || !errors.Is(err, ErrDenied) {
		t.Fatalf("Gate(first call after the cooldown) = %v, want *DeniedError at %v", err, decided)
	}
	if err := e.svc.Gate(ctx, call("alpha", "send", `{"to":"x"}`)); !errors.Is(err, ErrLocked) {
		t.Errorf("Gate(second call) = %v, want a new pending request (locked)", err)
	}
	// Another tool and another bot were not denied.
	if err := e.svc.Gate(ctx, call("alpha", "read", `{}`)); !errors.Is(err, ErrLocked) {
		t.Errorf("Gate(other tool) = %v, want locked", err)
	}
	if err := e.svc.Gate(ctx, call("beta", "send", `{"to":"x"}`)); !errors.Is(err, ErrLocked) {
		t.Errorf("Gate(other bot) = %v, want locked", err)
	}
}

// A bot that was told during the cooldown is not told a second time.
func TestDeniedCallToldDuringTheCooldownIsNotReportedAgain(t *testing.T) {
	e := newEnv(t, false)
	ctx := t.Context()
	le := lockedErr(t, e.svc.Gate(ctx, call("alpha", "send", `{}`)))
	if _, err := e.svc.Decide(ctx, le.Request.ID, false, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	if _, ok := errors.AsType[*CooldownError](e.svc.Gate(ctx, call("alpha", "send", `{}`))); !ok {
		t.Fatal("Gate(during the cooldown) is not a *CooldownError")
	}
	e.clk.Advance(3 * time.Minute)
	if err := e.svc.Gate(ctx, call("alpha", "send", `{}`)); !errors.Is(err, ErrLocked) {
		t.Errorf("Gate(after the cooldown, already told) = %v, want locked", err)
	}
}

// A denial older than an hour is not reported any more.
func TestOldDenialIsNotReported(t *testing.T) {
	e := newEnv(t, false)
	ctx := t.Context()
	le := lockedErr(t, e.svc.Gate(ctx, call("alpha", "send", `{}`)))
	if _, err := e.svc.Decide(ctx, le.Request.ID, false, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(deniedMemory)
	if err := e.svc.Gate(ctx, call("alpha", "send", `{}`)); !errors.Is(err, ErrLocked) {
		t.Errorf("Gate(an hour after the denial) = %v, want locked", err)
	}
}

func TestMarkDenialToldStaysBounded(t *testing.T) {
	e := newEnv(t, false)
	now := e.clk.Now()
	for i := range maxDeniedTold + 50 {
		e.svc.markDenialTold(deniedKey{bot: fmt.Sprint("b", i), server: "mail", tool: "send"}, now, now)
	}
	if got := len(e.svc.deniedTold); got > maxDeniedTold {
		t.Errorf("len(deniedTold) = %d, want at most %d", got, maxDeniedTold)
	}
}

func TestLockEndsOwnGrantsOnly(t *testing.T) {
	e := newEnv(t, false)
	ctx := t.Context()
	for _, bot := range []string{"alpha", "beta"} {
		if _, err := e.svc.GrantInAdvance(ctx, bot, "mail", "send", 10, "cli", "operator"); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := e.svc.Lock(ctx, "alpha", "mail"); err != nil || n != 1 {
		t.Errorf("Lock() = %d, %v", n, err)
	}
	if err := e.svc.Gate(ctx, call("alpha", "send", `{}`)); !errors.Is(err, ErrLocked) {
		t.Errorf("alpha after lock: %v", err)
	}
	if err := e.svc.Gate(ctx, call("beta", "send", `{}`)); err != nil {
		t.Errorf("beta after alpha's lock: %v", err)
	}
	if n, _ := e.svc.Lock(ctx, "alpha", "mail"); n != 0 {
		t.Errorf("second Lock() = %d", n)
	}
	if _, err := e.svc.GrantInAdvance(ctx, "alpha", "mail", "send", 31, "cli", "operator"); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("GrantInAdvance(over max) = %v", err)
	}
}

func TestApprovalBinding(t *testing.T) {
	type tamper func(o *Outcome, r store.UnlockRequest)
	cases := []struct {
		name      string
		decision  Decision
		tamper    tamper
		wantState string
	}{
		{"approved", Approved, nil, store.StateGranted},
		{"undecided", Undecided, nil, store.StatePending},
		{"rejected", Rejected, nil, store.StateDenied},
		{"ended", Ended, nil, store.StateExpired},
		{"other code", Approved, func(o *Outcome, _ store.UnlockRequest) { o.Params["code"] = "ZZZZZZ" }, store.StateExpired},
		{"other minutes", Approved, func(o *Outcome, _ store.UnlockRequest) { o.Params["minutes"] = "240" }, store.StateExpired},
		{"other bot", Approved, func(o *Outcome, _ store.UnlockRequest) { o.Params["bot"] = "beta" }, store.StateExpired},
		{"missing params", Approved, func(o *Outcome, _ store.UnlockRequest) { o.Params = nil }, store.StateExpired},
		{"older run", Approved, func(o *Outcome, r store.UnlockRequest) { o.CreatedAt = r.CreatedAt.Add(-2 * time.Minute) }, store.StateExpired},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, true)
			ctx := t.Context()
			st, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "send"})
			if err != nil || st.Request.RunID == "" || st.Request.ApprovalURL == "" {
				t.Fatalf("RequestUnlock() = %+v, %v", st, err)
			}
			sent := e.appr.last()
			if sent.Code != st.Request.Code || sent.Bot != "alpha" || sent.Server != "mail" || sent.Tool != "send" || sent.Minutes != 30 {
				t.Errorf("approval request = %+v", sent)
			}
			r := st.Request
			o := Outcome{Decision: tc.decision, CreatedAt: r.CreatedAt, Params: map[string]string{
				"server": "mail", "minutes": "30", "tool": "send", "code": r.Code, "bot": "alpha",
			}}
			if tc.tamper != nil {
				tc.tamper(&o, r)
			}
			e.appr.set(r.RunID, o)
			if err := e.svc.ReconcileRun(ctx, r.RunID); err != nil {
				t.Fatal(err)
			}
			got, _ := e.st.GetRequest(ctx, r.ID)
			if got.State != tc.wantState {
				t.Errorf("state = %q, want %q", got.State, tc.wantState)
			}
			_, granted, _ := e.svc.UnlockedUntil(ctx, "alpha", "mail", "send")
			if granted != (tc.wantState == store.StateGranted) {
				t.Errorf("granted = %v", granted)
			}
			if tc.wantState == store.StatePending {
				return
			}
			// A decided run is never applied twice.
			e.appr.set(r.RunID, Outcome{Decision: Rejected})
			if err := e.svc.ReconcileRun(ctx, r.RunID); err != nil {
				t.Fatal(err)
			}
			if again, _ := e.st.GetRequest(ctx, r.ID); again.State != got.State {
				t.Errorf("second reconcile changed %q to %q", got.State, again.State)
			}
		})
	}
}

func TestReconcileUnknownRunIsIgnored(t *testing.T) {
	e := newEnv(t, true)
	if err := e.svc.ReconcileRun(t.Context(), "no-such-run"); err != nil {
		t.Errorf("ReconcileRun(unknown) = %v, want nil", err)
	}
}

func TestApproverUnavailableFailsClosedAndRetries(t *testing.T) {
	e := newEnv(t, true)
	ctx := t.Context()
	e.appr.fail = errors.New("connection refused")
	le := lockedErr(t, e.svc.Gate(ctx, call("alpha", "send", `{}`)))
	if le.ApprovalError == "" || le.Request.RunID != "" {
		t.Errorf("LockedError = %+v, want an approval error and no run", le)
	}
	e.appr.fail = nil
	le = lockedErr(t, e.svc.Gate(ctx, call("alpha", "send", `{}`)))
	if le.ApprovalError != "" || le.Request.RunID == "" {
		t.Errorf("retry: LockedError = %+v, want a run", le)
	}
	// Submitted once only.
	if le = lockedErr(t, e.svc.Gate(ctx, call("alpha", "send", `{}`))); le.Request.RunID != "run-1" || len(e.appr.requests) != 1 {
		t.Errorf("third call: run %q, %d submissions", le.Request.RunID, len(e.appr.requests))
	}
}

func TestRunPollsSweepsAndStopsWithContext(t *testing.T) {
	e := newEnv(t, true)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- e.svc.Run(ctx) }()

	st, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "send"})
	if err != nil {
		t.Fatal(err)
	}
	r := st.Request
	e.appr.set(r.RunID, Outcome{Decision: Approved, CreatedAt: r.CreatedAt, Params: map[string]string{
		"server": "mail", "minutes": "30", "tool": "send", "code": r.Code, "bot": "alpha",
	}})
	tick := func() {
		t.Helper()
		if !e.clk.WaitForTimers(1, 5*time.Second) {
			t.Fatal("sweeper timer not armed")
		}
		e.clk.Advance(5 * time.Second)
	}
	// Without any callback, polling grants.
	tick()
	waitFor(t, func() bool { _, ok, _ := e.svc.UnlockedUntil(ctx, "alpha", "mail", "send"); return ok })
	// Expiry: the sweeper reports the server whose last grant ended. The
	// sweeper re-arms its timer only after the tick, so wait for that
	// first; advancing earlier would leave the new timer in the future.
	if !e.clk.WaitForTimers(1, 5*time.Second) {
		t.Fatal("sweeper timer not re-armed")
	}
	e.clk.Advance(30 * time.Minute)
	select {
	case server := <-e.ended:
		if server != "mail" {
			t.Errorf("ended server = %q", server)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("OnGrantsEnded not called after expiry")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Run() = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop after cancel")
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPendingRequestExpires(t *testing.T) {
	e := newEnv(t, false)
	ctx := t.Context()
	st, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "send"})
	if err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(30 * time.Minute)
	if _, err := e.svc.Decide(ctx, st.Request.ID, true, nil, "cli", "operator"); !errors.Is(err, store.ErrNotPending) {
		t.Errorf("Decide(expired) = %v, want ErrNotPending", err)
	}
	var wg sync.WaitGroup
	e.svc.tick(ctx, &wg)
	wg.Wait()
	if r, _ := e.st.GetRequest(ctx, st.Request.ID); r.State != store.StateExpired {
		t.Errorf("state = %q, want expired", r.State)
	}
}

func TestConcurrentCallsConsumeSingleCallGrantExactlyOnce(t *testing.T) {
	e := newEnv(t, false)
	ctx := t.Context()
	le := lockedErr(t, e.svc.Gate(ctx, call("alpha", "send", `{"to": "x"}`)))
	if _, err := e.svc.Decide(ctx, le.Request.ID, true, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	const callers = 16
	var (
		wg      sync.WaitGroup
		start   = make(chan struct{})
		allowed atomic.Int32
		locked  atomic.Int32
	)
	for range callers {
		wg.Go(func() {
			<-start
			switch err := e.svc.Gate(ctx, call("alpha", "send", `{"to":"x"}`)); {
			case err == nil:
				allowed.Add(1)
			case errors.Is(err, ErrLocked):
				locked.Add(1)
			default:
				t.Errorf("Gate() error = %v", err)
			}
		})
	}
	close(start)
	wg.Wait()
	if allowed.Load() != 1 || locked.Load() != callers-1 {
		t.Errorf("%d calls passed and %d stayed locked, want 1 and %d", allowed.Load(), locked.Load(), callers-1)
	}
}

// The operator may answer a single-call request with a time window
// (password page); the request keeps the canonical arguments for the page.
func TestDecideSingleCallRequestAsWindow(t *testing.T) {
	e := newEnv(t, false)
	ctx := t.Context()
	le := lockedErr(t, e.svc.Gate(ctx, call("alpha", "send", `{"to": "<x>", "n": 1.50}`)))
	if got := le.Request.Arguments; got != `{"n":1.50,"to":"<x>"}` || le.Request.ArgsSize != len(got) {
		t.Errorf("stored arguments = %q (size %d), want canonical JSON", got, le.Request.ArgsSize)
	}
	minutes := 45 // above maxMinutes 30: capped
	if _, err := e.svc.Decide(ctx, le.Request.ID, true, &minutes, "password", "operator"); err != nil {
		t.Fatal(err)
	}
	until, ok, err := e.svc.UnlockedUntil(ctx, "alpha", "mail", "send")
	if err != nil || !ok || !until.Equal(e.clk.Now().Add(30*time.Minute)) {
		t.Errorf("UnlockedUntil() = %v, %v, %v; want a 30 min window", until, ok, err)
	}
	if err := e.svc.Gate(ctx, call("alpha", "other", `{}`)); !errors.Is(err, ErrLocked) {
		t.Errorf("other tool inside the window of send = %v, want locked", err)
	}
}

func TestRevokeAndGrantInAdvanceViaPassword(t *testing.T) {
	e := newEnv(t, false)
	ctx := t.Context()
	if _, err := e.svc.GrantInAdvance(ctx, "alpha", "mail", "send", 10, "password", "operator"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.GrantInAdvance(ctx, "beta", "mail", "send", 10, "password", "operator"); err != nil {
		t.Fatal(err)
	}
	if n, err := e.svc.Revoke(ctx, "", "mail", "operator"); err != nil || n != 2 {
		t.Errorf("Revoke(all bots) = %d, %v; want 2", n, err)
	}
	entries, _ := e.st.ListAudit(ctx, 5, "alpha")
	if len(entries) == 0 || entries[len(entries)-1].Event != "granted_via_password" {
		t.Errorf("audit of alpha = %+v, want granted_via_password first", entries)
	}
	if m, ok := e.svc.MaxMinutes("mail"); m != 30 || !ok {
		t.Errorf("MaxMinutes(mail) = %d, %v", m, ok)
	}
}

func (f *fakeApprover) setFail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = err
}

func (f *fakeApprover) submissions() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

// A request whose submission failed is submitted again by the sweeper, so
// the approval does not depend on the bot calling once more.
func TestSweeperResubmitsFailedSubmissions(t *testing.T) {
	e := newEnv(t, true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e.appr.setFail(errors.New("connection refused"))
	le := lockedErr(t, e.svc.Gate(ctx, call("alpha", "send", `{}`)))
	if le.Request.RunID != "" {
		t.Fatalf("request = %+v, want no run", le.Request)
	}
	done := make(chan error, 1)
	go func() { done <- e.svc.Run(ctx) }()
	tick := func() {
		t.Helper()
		if !e.clk.WaitForTimers(1, 5*time.Second) {
			t.Fatal("sweeper timer not armed")
		}
		e.clk.Advance(5 * time.Second)
	}
	tick() // still failing: no run
	e.appr.setFail(nil)
	tick()
	waitFor(t, func() bool {
		r, err := e.st.GetRequest(ctx, le.Request.ID)
		return err == nil && r.RunID == "run-1"
	})
	tick()
	if !e.clk.WaitForTimers(1, 5*time.Second) {
		t.Fatal("sweeper timer not armed")
	}
	if n := e.appr.submissions(); n != 1 {
		t.Errorf("submissions = %d, want exactly 1 after the run is recorded", n)
	}
	cancel()
	<-done
}

// tickOnce runs one sweep and poll.
func (e *env) tickOnce(t *testing.T) {
	t.Helper()
	var wg sync.WaitGroup
	e.svc.tick(t.Context(), &wg)
	wg.Wait()
}

// pendingRun creates a single-call request and returns it with its run.
func (e *env) pendingRun(t *testing.T, bot string) store.UnlockRequest {
	t.Helper()
	le := lockedErr(t, e.svc.Gate(t.Context(), call(bot, "send", `{"to":"`+bot+`"}`)))
	if le.Request.RunID == "" {
		t.Fatalf("request has no run: %+v", le.Request)
	}
	return le.Request
}

func TestCancelRunWhenTheOperatorDecidesElsewhere(t *testing.T) {
	for name, grant := range map[string]bool{"denied": false, "granted": true} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, true)
			r := e.pendingRun(t, "alpha")
			if _, err := e.svc.Decide(t.Context(), r.ID, grant, nil, "password", "operator"); err != nil {
				t.Fatal(err)
			}
			e.tickOnce(t)
			if got := e.appr.cancels(); len(got) != 1 || got[0] != r.RunID {
				t.Errorf("cancelled runs = %v, want [%s]", got, r.RunID)
			}
			e.tickOnce(t) // once only
			if got := e.appr.cancels(); len(got) != 1 {
				t.Errorf("cancelled runs after a second tick = %v, want one", got)
			}
		})
	}
}

func TestCancelRunWhenTheRequestExpires(t *testing.T) {
	e := newEnv(t, true)
	r := e.pendingRun(t, "alpha")
	e.clk.Advance(31 * time.Minute)
	e.tickOnce(t)
	if got := e.appr.cancels(); len(got) != 1 || got[0] != r.RunID {
		t.Errorf("cancelled runs = %v, want [%s]", got, r.RunID)
	}
}

func TestNoCancelWhenTheApprovalServiceDecided(t *testing.T) {
	e := newEnv(t, true)
	granted := e.pendingRun(t, "alpha")
	e.appr.set(granted.RunID, Outcome{Decision: Rejected, Detail: "approk state denied"})
	ended := e.pendingRun(t, "beta")
	e.appr.set(ended.RunID, Outcome{Decision: Ended, Detail: "approk state expired"})
	e.tickOnce(t)
	e.tickOnce(t)
	if got := e.appr.cancels(); len(got) != 0 {
		t.Errorf("cancelled runs = %v, want none: the service already ended them", got)
	}
}

func TestCancelIsRetriedAndThenGivenUp(t *testing.T) {
	e := newEnv(t, true)
	r := e.pendingRun(t, "alpha")
	e.appr.setCancelErr(errors.New("connection refused"))
	if _, err := e.svc.Decide(t.Context(), r.ID, false, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	e.tickOnce(t)
	e.tickOnce(t)
	if got := e.appr.cancels(); len(got) != 2 {
		t.Fatalf("cancel attempts = %d, want a retry on every tick", len(got))
	}
	e.appr.setCancelErr(nil)
	e.tickOnce(t)
	e.tickOnce(t)
	if got := e.appr.cancels(); len(got) != 3 {
		t.Errorf("cancel attempts = %d, want 3: done after the first success", len(got))
	}
	// Another run that never gets through is dropped after CancelRetry.
	r2 := e.pendingRun(t, "beta")
	e.appr.setCancelErr(errors.New("connection refused"))
	if _, err := e.svc.Decide(t.Context(), r2.ID, false, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(61 * time.Minute)
	e.tickOnce(t)
	n := len(e.appr.cancels())
	e.tickOnce(t)
	if got := len(e.appr.cancels()); got != n {
		t.Errorf("cancel attempts grew from %d to %d after the retry window", n, got)
	}
}

func TestCancelWithoutTheRightWarnsOnceAndStops(t *testing.T) {
	var buf bytes.Buffer
	e := newEnv(t, true)
	e.svc.log = slog.New(slog.NewTextHandler(&buf, nil))
	e.appr.setCancelErr(ErrCancelForbidden)
	for _, bot := range []string{"alpha", "beta"} {
		r := e.pendingRun(t, bot)
		if _, err := e.svc.Decide(t.Context(), r.ID, false, nil, "cli", "operator"); err != nil {
			t.Fatal(err)
		}
	}
	e.tickOnce(t)
	e.tickOnce(t)
	if got := e.appr.cancels(); len(got) != 2 {
		t.Errorf("cancel attempts = %d, want one per request and no retries", len(got))
	}
	if n := strings.Count(buf.String(), "no right to cancel"); n != 1 {
		t.Errorf("warnings = %d, want 1:\n%s", n, buf.String())
	}
}

// An approver without Cancel (and no approver at all) is fine.
func TestEndedRequestsWithoutCancelSupport(t *testing.T) {
	e := newEnv(t, false)
	r := lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "send", `{}`))).Request
	if _, err := e.svc.Decide(t.Context(), r.ID, false, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	e.tickOnce(t)
}

// Rejected credentials (401) are not a missing right: the log must say so,
// and the cancel is retried, so that it goes through once the token is fixed.
func TestCancelWithRejectedCredentialsIsRetried(t *testing.T) {
	var buf bytes.Buffer
	e := newEnv(t, true)
	e.svc.log = slog.New(slog.NewTextHandler(&buf, nil))
	e.appr.setCancelErr(fmt.Errorf("%w: HTTP 401", ErrCancelUnauthorized))
	r := e.pendingRun(t, "alpha")
	if _, err := e.svc.Decide(t.Context(), r.ID, false, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	e.tickOnce(t)
	e.tickOnce(t)
	if got := e.appr.cancels(); len(got) != 2 {
		t.Errorf("cancel attempts = %d, want a retry on the next tick", len(got))
	}
	if strings.Contains(buf.String(), "no right to cancel") {
		t.Errorf("a rejected token was reported as a missing right:\n%s", buf.String())
	}
	if n := strings.Count(buf.String(), "rejected MCPortal's credentials"); n != 1 {
		t.Errorf("credential warnings = %d, want 1:\n%s", n, buf.String())
	}
	e.appr.setCancelErr(nil)
	e.tickOnce(t)
	e.tickOnce(t)
	if got := e.appr.cancels(); len(got) != 3 {
		t.Errorf("cancel attempts = %d, want 3: done after the first success", len(got))
	}
}
