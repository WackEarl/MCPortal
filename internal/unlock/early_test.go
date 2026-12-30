package unlock

import (
	"fmt"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/store"
)

// decidedOutcome is the outcome of a run that the approval service decided
// for req.
func decidedOutcome(req ApprovalRequest, d Decision, created time.Time) Outcome {
	return Outcome{Decision: d, CreatedAt: created, Params: map[string]string{
		"server": req.Server, "minutes": strconv.Itoa(req.Minutes), "tool": req.Tool, "code": req.Code, "bot": req.Bot,
	}}
}

// The approval service creates the run, the decision and its callback can
// reach MCPortal before the answer that names the run: the callback then
// names a run that is not recorded yet. The decision must not be lost.
func TestCallbackBeforeTheRunIsRecordedIsApplied(t *testing.T) {
	cases := []struct {
		name      string
		decision  Decision
		wantState string
		wantGrant bool
	}{
		{"approved", Approved, store.StateGranted, true},
		{"denied", Rejected, store.StateDenied, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, true)
			ctx := t.Context()
			e.appr.afterRequest = func(req ApprovalRequest, run RunRef) {
				e.appr.set(run.ID, decidedOutcome(req, tc.decision, e.clk.Now()))
				if err := e.svc.ReconcileRun(ctx, run.ID); err != nil {
					t.Errorf("ReconcileRun(early callback) = %v", err)
				}
			}
			st, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "send"})
			if err != nil || st.Request.RunID != "run-1" {
				t.Fatalf("RequestUnlock() = %+v, %v", st, err)
			}
			got, err := e.st.GetRequest(ctx, st.Request.ID)
			if err != nil || got.State != tc.wantState {
				t.Errorf("state = %q (%v), want %q", got.State, err, tc.wantState)
			}
			if _, granted, _ := e.svc.UnlockedUntil(ctx, "alpha", "mail", "send"); granted != tc.wantGrant {
				t.Errorf("granted = %v, want %v", granted, tc.wantGrant)
			}
			if n := earlyCount(&e.svc.early); n != 0 {
				t.Errorf("%d early runs left", n)
			}
		})
	}
}

// The early callback also covers a single-call request created by Gate.
func TestEarlyCallbackGrantsASingleCall(t *testing.T) {
	e := newEnv(t, true)
	ctx := t.Context()
	e.appr.afterRequest = func(req ApprovalRequest, run RunRef) {
		e.appr.set(run.ID, decidedOutcome(req, Approved, e.clk.Now()))
		if err := e.svc.ReconcileRun(ctx, run.ID); err != nil {
			t.Errorf("ReconcileRun(early callback) = %v", err)
		}
	}
	c := call("alpha", "send", `{"to":"x"}`)
	lockedErr(t, e.svc.Gate(ctx, c)) // the call that asked is still answered as locked
	if err := e.svc.Gate(ctx, c); err != nil {
		t.Errorf("second Gate() = %v, want the single call granted by the early callback", err)
	}
}

// What an early callback names is only read back, never trusted: an
// approval that does not match the request grants nothing.
func TestEarlyCallbackWithMismatchingApprovalGrantsNothing(t *testing.T) {
	e := newEnv(t, true)
	ctx := t.Context()
	e.appr.afterRequest = func(req ApprovalRequest, run RunRef) {
		o := decidedOutcome(req, Approved, e.clk.Now())
		o.Params["server"] = "other"
		e.appr.set(run.ID, o)
		if err := e.svc.ReconcileRun(ctx, run.ID); err != nil {
			t.Errorf("ReconcileRun(early callback) = %v", err)
		}
	}
	if _, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "send"}); err != nil {
		t.Fatal(err)
	}
	if _, granted, _ := e.svc.UnlockedUntil(ctx, "alpha", "mail", "send"); granted {
		t.Error("a mismatching approval granted the unlock")
	}
}

// A callback for a run that is never recorded does nothing, and what was
// remembered of it expires, so it cannot be applied to a later run that
// happens to carry the same ID.
func TestEarlyCallbackExpires(t *testing.T) {
	e := newEnv(t, true)
	ctx := t.Context()
	if err := e.svc.ReconcileRun(ctx, "run-1"); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(earlyRunTTL + time.Second)
	e.appr.afterRequest = func(req ApprovalRequest, run RunRef) {
		e.appr.set(run.ID, decidedOutcome(req, Approved, e.clk.Now()))
	}
	st, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "send"})
	if err != nil || st.Request.RunID != "run-1" {
		t.Fatalf("RequestUnlock() = %+v, %v", st, err)
	}
	if got, _ := e.st.GetRequest(ctx, st.Request.ID); got.State != store.StatePending {
		t.Errorf("state = %q, want pending: the expired callback must not be applied", got.State)
	}
}

func TestEarlyRunsStayBounded(t *testing.T) {
	var e earlyRuns
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	for i := range 3 * maxEarlyRun {
		e.add(fmt.Sprintf("run-%d", i), now.Add(time.Duration(i)*time.Millisecond))
	}
	if n := earlyCount(&e); n != maxEarlyRun {
		t.Fatalf("len = %d, want %d", n, maxEarlyRun)
	}
	last := now.Add(time.Duration(3*maxEarlyRun) * time.Millisecond)
	if e.take("run-0", last) {
		t.Error("the oldest entry survived the cap")
	}
	if !e.take(fmt.Sprintf("run-%d", 3*maxEarlyRun-1), last) {
		t.Error("the newest entry was dropped")
	}
	if e.take("run-1", last) {
		t.Error("an entry that was dropped by the cap was taken")
	}
	// Expired entries go before live ones when the cap is reached.
	var f earlyRuns
	f.add("old", now)
	for i := range maxEarlyRun - 1 {
		f.add(fmt.Sprintf("live-%d", i), now.Add(earlyRunTTL))
	}
	f.add("new", now.Add(earlyRunTTL+time.Second))
	if !f.take("live-0", now.Add(earlyRunTTL+time.Second)) || f.take("old", now.Add(earlyRunTTL+time.Second)) {
		t.Error("an expired entry did not make room before a live one")
	}
}

func TestEarlyRunTakenOnce(t *testing.T) {
	var e earlyRuns
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	e.add("run-1", now)
	if !e.take("run-1", now.Add(time.Second)) {
		t.Fatal("entry not taken")
	}
	if e.take("run-1", now.Add(time.Second)) {
		t.Error("entry taken twice")
	}
	e.add("run-2", now)
	if e.take("run-2", now.Add(earlyRunTTL)) {
		t.Error("an expired entry was taken")
	}
}

// The callback may arrive at any moment while the answer is being
// recorded. Whichever way they interleave, the decision is applied. Run
// with -race.
func TestEarlyCallbackRacingWithTheRecordedRun(t *testing.T) {
	for i := range 40 {
		e := newEnv(t, true)
		ctx := t.Context()
		issued := make(chan RunRef, 1)
		e.appr.afterRequest = func(req ApprovalRequest, run RunRef) {
			e.appr.set(run.ID, decidedOutcome(req, Approved, e.clk.Now()))
			issued <- run
		}
		var wg sync.WaitGroup
		wg.Go(func() {
			run := <-issued
			for range i % 7 { // vary where the callback lands relative to the recording
				runtime.Gosched()
			}
			if err := e.svc.ReconcileRun(ctx, run.ID); err != nil {
				t.Errorf("ReconcileRun(callback) = %v", err)
			}
		})
		st, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "send"})
		wg.Wait()
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := e.st.GetRequest(ctx, st.Request.ID); got.State != store.StateGranted {
			t.Fatalf("iteration %d: state = %q, want granted", i, got.State)
		}
	}
}

func earlyCount(e *earlyRuns) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.seen)
}
