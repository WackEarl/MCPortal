package unlock

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/store"
)

// withData returns canonical arguments of exactly size bytes.
func withData(size int) string {
	const frame = `{"data":""}`
	return `{"data":"` + strings.Repeat("y", size-len(frame)) + `"}`
}

// Arguments that cannot be shown to an approver in full: the first two are
// larger than the password page keeps; the last is small but larger than the
// approver's field once its invisible characters are written out.
var notShown = map[string]string{
	"too large to keep":          `{"data":"` + strings.Repeat("x", store.MaxStoredArguments) + `"}`,
	"one byte over the limit":    withData(store.MaxStoredArguments + 1),
	"large once written out":     `{"data":"` + strings.Repeat("\u200b", 2000) + `"}`,
	"just over once written out": `{"data":"` + strings.Repeat("\u200b", 1366) + `"}`, // 1366 * 6 characters
}

// A single call whose arguments the approver could not read in full is not
// sent to the approval service: nobody may approve a call blind.
func TestSingleCallWithArgumentsNotShownIsNotSubmitted(t *testing.T) {
	for name, args := range notShown {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, true)
			le := lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "send", args)))
			if n := len(e.appr.requests); n != 0 {
				t.Fatalf("%d approval requests were made for arguments that cannot be shown", n)
			}
			if le.Request.RunID != "" || !strings.Contains(le.ApprovalError, "password page") {
				t.Errorf("run %q, approval error %q; want no run and the place where the operator can decide", le.Request.RunID, le.ApprovalError)
			}
			// The request stays open for the operator's own decision, and the
			// sweep does not submit it later.
			var wg sync.WaitGroup
			e.svc.tick(t.Context(), &wg)
			wg.Wait()
			if n := len(e.appr.requests); n != 0 {
				t.Errorf("the sweep made %d approval requests", n)
			}
		})
	}
	// What fits is still submitted, up to the last byte.
	for name, args := range map[string]string{"small": `{"to":"x"}`, "exactly the limit": withData(store.MaxStoredArguments)} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, true)
			if le := lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "send", args))); le.Request.RunID == "" || le.ApprovalError != "" {
				t.Errorf("run %q, approval error %q; want a run", le.Request.RunID, le.ApprovalError)
			}
		})
	}
}

// An approval of a single call whose arguments were not shown is refused: it
// can be a run from before the approval service stopped receiving such
// requests. The request ends, the bot asks again, and nothing is granted.
func TestApprovalOfASingleCallWithoutShownArgumentsGrantsNothing(t *testing.T) {
	e := newEnv(t, true)
	ctx := t.Context()
	r, _, err := e.st.CreateRequest(ctx, store.UnlockRequest{
		ID: "big", Code: "ABC234", Bot: "alpha", Server: "mail", Tool: "send", ArgHash: "h",
		ExpiresAt: e.clk.Now().Add(10 * time.Minute), ArgsSize: 20000, // too large: no arguments kept
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetRun(ctx, r.ID, "run-big", "https://approve.example/big"); err != nil {
		t.Fatal(err)
	}
	e.appr.set("run-big", Outcome{Decision: Approved, CreatedAt: r.CreatedAt, Params: map[string]string{
		"server": "mail", "minutes": "0", "tool": "send", "code": "ABC234", "bot": "alpha",
	}})
	if err := e.svc.ReconcileRun(ctx, "run-big"); err != nil {
		t.Fatal(err)
	}
	got, _ := e.st.GetRequest(ctx, r.ID)
	if got.State != store.StateExpired {
		t.Errorf("state = %q, want %q", got.State, store.StateExpired)
	}
	if ok, _ := e.st.ConsumeOnce(ctx, "alpha", "mail", "send", "h"); ok {
		t.Error("a single-call grant exists for a call whose arguments were never shown")
	}
}

// The operator can grant a single call only where the arguments can be read in
// full on the password page or by the CLI; a time window for the tool is
// always possible.
func TestDecideRefusesASingleCallWithoutKeptArguments(t *testing.T) {
	for _, name := range []string{"too large to keep", "one byte over the limit"} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, false)
			ctx := t.Context()
			r := lockedErr(t, e.svc.Gate(ctx, call("alpha", "send", notShown[name]))).Request
			if _, err := e.svc.Decide(ctx, r.ID, true, nil, "cli", "operator"); !errors.Is(err, ErrArgumentsNotShown) {
				t.Fatalf("Decide(single call) = %v, want ErrArgumentsNotShown", err)
			}
			if got, _ := e.st.GetRequest(ctx, r.ID); got.State != store.StatePending {
				t.Fatalf("state = %q, want the request to stay pending", got.State)
			}
			if _, err := e.svc.Decide(ctx, r.ID, false, nil, "cli", "operator"); err != nil {
				t.Errorf("Decide(deny) = %v, want it to work", err)
			}
		})
	}
	t.Run("time window instead", func(t *testing.T) {
		e := newEnv(t, false)
		ctx := t.Context()
		r := lockedErr(t, e.svc.Gate(ctx, call("alpha", "send", notShown["too large to keep"]))).Request
		minutes := 10
		if _, err := e.svc.Decide(ctx, r.ID, true, &minutes, "cli", "operator"); err != nil {
			t.Fatalf("Decide(window) = %v", err)
		}
		if err := e.svc.Gate(ctx, call("alpha", "send", `{}`)); err != nil {
			t.Errorf("Gate() inside the window = %v", err)
		}
	})
	// The page shows these in full, so the operator may grant them.
	t.Run("readable arguments", func(t *testing.T) {
		e := newEnv(t, false)
		ctx := t.Context()
		for _, args := range []string{`{"to":"x"}`, notShown["large once written out"]} {
			r := lockedErr(t, e.svc.Gate(ctx, call("alpha", "send", args))).Request
			if _, err := e.svc.Decide(ctx, r.ID, true, nil, "cli", "operator"); err != nil {
				t.Errorf("Decide(single call, %.20s...) = %v", args, err)
			}
			if err := e.svc.Gate(ctx, call("alpha", "send", args)); err != nil {
				t.Errorf("granted call: %v", err)
			}
		}
	})
}

// A request that is decided has lost its arguments (a trigger clears them).
// Granting it must answer that it is not pending, as before, and not that the
// arguments are too large to show.
func TestDecideOfADecidedRequestIsNotPending(t *testing.T) {
	for _, name := range []string{"too large to keep", "one byte over the limit"} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, false)
			ctx := t.Context()
			r := lockedErr(t, e.svc.Gate(ctx, call("alpha", "send", notShown[name]))).Request
			if _, err := e.svc.Decide(ctx, r.ID, false, nil, "cli", "operator"); err != nil {
				t.Fatal(err)
			}
			if _, err := e.svc.Decide(ctx, r.ID, true, nil, "cli", "operator"); !errors.Is(err, store.ErrNotPending) {
				t.Errorf("Decide(grant, decided) = %v, want ErrNotPending", err)
			}
		})
	}
	t.Run("expired", func(t *testing.T) {
		e := newEnv(t, false)
		ctx := t.Context()
		r := lockedErr(t, e.svc.Gate(ctx, call("alpha", "send", notShown["too large to keep"]))).Request
		e.clk.Advance(11 * time.Minute)
		if _, err := e.svc.Decide(ctx, r.ID, true, nil, "cli", "operator"); !errors.Is(err, store.ErrNotPending) {
			t.Errorf("Decide(grant, expired) = %v, want ErrNotPending", err)
		}
	})
}
