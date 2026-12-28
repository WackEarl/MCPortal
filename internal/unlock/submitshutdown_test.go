package unlock

import (
	"context"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/store"
)

// startRun runs the service; stop cancels it and returns how long it took to
// end.
func startRun(t *testing.T, e *env) (stop func() time.Duration) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = e.svc.Run(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })
	return func() time.Duration {
		start := time.Now()
		cancel()
		<-done
		return time.Since(start)
	}
}

// sweep fires the timer of the running service.
func sweep(t *testing.T, e *env) {
	t.Helper()
	if !e.clk.WaitForTimers(1, 10*time.Second) {
		t.Fatal("the sweep timer is not armed")
	}
	e.clk.Advance(e.svc.opts.SweepInterval)
}

// hangUntilDone is an approval service that does not answer.
func hangUntilDone(ctx context.Context, _ ApprovalRequest) error {
	<-ctx.Done()
	return ctx.Err()
}

// The sweeper submits a request again while the approval service hangs, and a
// call waits for the same submission: both end with the service.
func TestSubmitShutdownEndsTheSweepersSubmission(t *testing.T) {
	e, h, _ := hookedEnv(t)
	r := unsubmitted(t, e, h, "alpha")
	h.setBefore(hangUntilDone)
	stop := startRun(t, e)
	sweep(t, e)
	waitSubmitting(t, 1)
	answer := make(chan error, 1)
	go func() { answer <- e.svc.Gate(t.Context(), call("alpha", "send", `{"to":"x"}`)) }()
	waitSubmitting(t, 2)
	if d := stop(); d >= time.Second {
		t.Errorf("Run() returned %v after its context was cancelled, want under 1 s", d)
	}
	select {
	case err := <-answer:
		if le := lockedErr(t, err); le.Request.ID != r.ID || le.ApprovalError != notAsked {
			t.Errorf("waiting call = request %q, problem %q, want %q and the usual problem", le.Request.ID, le.ApprovalError, r.ID)
		}
	case <-time.After(5 * time.Second):
		t.Error("the call that waited for the submission hangs")
	}
	// Nothing is submitted any more: the store closes next.
	n := h.count()
	if le := lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "send", `{"to":"x"}`))); le.ApprovalError != notAsked || h.count() != n {
		t.Errorf("call after the end: problem %q, %d submissions, want the usual problem and none", le.ApprovalError, h.count()-n)
	}
}

// The first submission of a request survives the end of the bot's call.
func TestSubmitShutdownFirstSubmissionSurvivesTheCall(t *testing.T) {
	e, h, _ := hookedEnv(t)
	startRun(t, e)
	gate, asked := make(chan struct{}), make(chan context.Context, 1)
	h.setBefore(func(ctx context.Context, _ ApprovalRequest) error {
		asked <- ctx
		<-gate
		return ctx.Err()
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	answer := make(chan error, 1)
	go func() { answer <- e.svc.Gate(ctx, call("alpha", "send", `{}`)) }()
	actx := <-asked
	cancel()
	select {
	case <-actx.Done():
		t.Error("the submission was cancelled with the call")
	case <-time.After(100 * time.Millisecond):
	}
	close(gate)
	le := lockedErr(t, <-answer)
	if got, err := e.st.GetRequest(t.Context(), le.Request.ID); err != nil || got.RunID != "run-1" {
		t.Errorf("recorded run = %q, %v, want run-1", got.RunID, err)
	}
}

// The approval service answers just when the service stops: the run is recorded
// before Run returns, whoever submitted the request.
func TestSubmitShutdownRecordsAnAnswer(t *testing.T) {
	// The answer comes although the request was cancelled, and a moment later:
	// Run has to wait for it.
	answered := func(ctx context.Context, _ ApprovalRequest) error {
		<-ctx.Done()
		time.Sleep(200 * time.Millisecond)
		return nil
	}
	check := func(t *testing.T, e *env, stop func() time.Duration) {
		t.Helper()
		if d := stop(); d >= 2*time.Second {
			t.Errorf("Run() returned %v after its context was cancelled", d)
		}
		open, err := e.st.ListRequests(t.Context(), true)
		if err != nil || len(open) != 1 || open[0].State != store.StatePending || open[0].RunID != "run-1" {
			t.Errorf("open requests = %+v, %v, want one with run-1", open, err)
		}
		wantCancels(t, e)
	}
	t.Run("sweeper", func(t *testing.T) {
		e, h, _ := hookedEnv(t)
		unsubmitted(t, e, h, "alpha")
		h.setBefore(answered)
		stop := startRun(t, e)
		sweep(t, e)
		waitSubmitting(t, 1)
		check(t, e, stop)
	})
	t.Run("call", func(t *testing.T) {
		e, h, _ := hookedEnv(t)
		h.setBefore(answered)
		stop := startRun(t, e)
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = e.svc.Gate(t.Context(), call("alpha", "send", `{}`))
		}()
		waitSubmitting(t, 1)
		check(t, e, stop)
		<-done
	})
}
