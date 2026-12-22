package unlock

import (
	"errors"
	"sync"
	"testing"

	"github.com/WackEarl/mcportal/internal/store"
)

// A bot that has an open single-call request (made by the gate) asks for a
// time window for the same tool: the window request replaces it. The answer
// is the new request with its own code, the old one is expired as
// superseded, one request is open.
func TestWindowRequestReplacesTheSingleCallRequest(t *testing.T) {
	e := newEnv(t, true)
	ctx := t.Context()
	le := lockedErr(t, e.svc.Gate(ctx, call("alpha", "send", `{"to": "x"}`)))
	old := le.Request
	if old.Minutes != 0 || old.RunID != "run-1" {
		t.Fatalf("single-call request = %+v", old)
	}
	minutes := 10
	st, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "send", Minutes: &minutes})
	if err != nil {
		t.Fatal(err)
	}
	if st.Other || st.Request.ID == old.ID || st.Request.Code == old.Code || st.Request.Minutes != 10 || st.Request.State != store.StatePending || st.Request.RunID != "run-2" {
		t.Errorf("RequestUnlock() = %+v; want a new pending window request with its own code and run", st)
	}
	got, err := e.st.GetRequest(ctx, old.ID)
	if err != nil || got.State != store.StateExpired || got.DecidedVia != "superseded" {
		t.Errorf("old request = %+v, %v; want expired via superseded", got, err)
	}
	open, err := e.st.ListRequests(ctx, true)
	if err != nil || len(open) != 1 || open[0].ID != st.Request.ID {
		t.Errorf("open requests = %+v, %v; want exactly the new one", open, err)
	}
	// The approval service is not told to cancel the run of the old request.
	e.svc.cancelEnded(ctx)
	if c := e.appr.cancels(); len(c) != 0 {
		t.Errorf("cancelled runs = %v, want none", c)
	}
}

// An approval of the replaced request that arrives later (callback) grants
// nothing: not the single call and no window.
func TestCallbackOfTheReplacedRequestGrantsNothing(t *testing.T) {
	e := newEnv(t, true)
	ctx := t.Context()
	c := call("alpha", "send", `{"to": "x"}`)
	old := lockedErr(t, e.svc.Gate(ctx, c)).Request
	minutes := 10
	if _, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "send", Minutes: &minutes}); err != nil {
		t.Fatal(err)
	}
	e.appr.set(old.RunID, decidedOutcome(ApprovalRequest{Server: old.Server, Tool: old.Tool, Minutes: old.Minutes, Code: old.Code, Bot: old.Bot}, Approved, e.clk.Now()))
	if err := e.svc.ReconcileRun(WithTrigger(ctx, TriggerCallback), old.RunID); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := e.svc.UnlockedUntil(ctx, "alpha", "mail", "send"); ok {
		t.Error("a window was granted by the approval of the replaced request")
	}
	if _, err := e.svc.Admit(ctx, c); !errors.Is(err, ErrLocked) {
		t.Errorf("Admit(single call) = %v, want locked: the replaced request granted it", err)
	}
	if got, err := e.st.GetRequest(ctx, old.ID); err != nil || got.State != store.StateExpired {
		t.Errorf("old request = %+v, %v; want still expired", got, err)
	}
	// The operator deciding on it grants nothing either.
	if _, err := e.svc.Decide(ctx, old.ID, true, nil, "cli", "operator"); err == nil {
		t.Error("Decide(grant) on the replaced request succeeded")
	}
}

// What is not a window for the same tool stays refused as before.
func TestWindowRequestDoesNotReplaceOtherRequests(t *testing.T) {
	e := newEnv(t, false)
	ctx := t.Context()
	lockedErr(t, e.svc.Gate(ctx, call("alpha", "send", `{}`)))
	minutes := 10
	other, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "delete", Minutes: &minutes})
	if err != nil || !other.Other || other.Request.Minutes != 0 || other.Request.Tool != "send" {
		t.Errorf("window for another tool = %+v, %v; want the open single-call request with Other", other, err)
	}
}

// Two window requests and a gate call at the same time: one request is open.
func TestConcurrentWindowRequestsLeaveOneOpenRequest(t *testing.T) {
	e := newEnv(t, false)
	ctx := t.Context()
	lockedErr(t, e.svc.Gate(ctx, call("alpha", "send", `{}`)))
	minutes := 10
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "send", Minutes: &minutes}); err != nil {
				t.Errorf("RequestUnlock() = %v", err)
			}
		})
	}
	wg.Wait()
	if open, err := e.st.ListRequests(ctx, true); err != nil || len(open) != 1 || open[0].Minutes != 10 {
		t.Errorf("open requests = %+v, %v; want exactly one window request", open, err)
	}
}
