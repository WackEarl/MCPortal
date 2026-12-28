package unlock

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/store"
)

// hookedApprover is the fake approver with a function that runs at the start of
// every Request: it can wait, fail or change the world. It counts the calls,
// the failed ones too.
type hookedApprover struct {
	*fakeApprover
	mu     sync.Mutex
	calls  int
	before func(ctx context.Context, r ApprovalRequest) error
}

func (h *hookedApprover) Request(ctx context.Context, r ApprovalRequest) (RunRef, error) {
	h.mu.Lock()
	h.calls++
	before := h.before
	h.mu.Unlock()
	if before != nil {
		if err := before(ctx, r); err != nil {
			return RunRef{}, err
		}
	}
	return h.fakeApprover.Request(ctx, r)
}

func (h *hookedApprover) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls
}

func (h *hookedApprover) setBefore(f func(context.Context, ApprovalRequest) error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.before = f
}

// hookedEnv is an env whose approver is a hookedApprover, and its log.
func hookedEnv(t *testing.T) (*env, *hookedApprover, *logBuffer) {
	t.Helper()
	e := newEnv(t, true)
	h := &hookedApprover{fakeApprover: e.appr}
	logs := &logBuffer{}
	e.svc.opts.Approver = h
	e.svc.log = slog.New(slog.NewTextHandler(logs, nil))
	return e, h, logs
}

// count returns how often the log contains s.
func (l *logBuffer) count(s string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.b.String(), s)
}

// waitSubmitting waits until n goroutines are blocked in submit: one in the
// approval service, the others waiting for it (or, without the joining, all of
// them in the approval service).
func waitSubmitting(t *testing.T, n int) {
	t.Helper()
	buf := make([]byte, 4<<20)
	blocked := 0
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		blocked = 0
		for g := range strings.SplitSeq(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			if strings.Contains(g, "(*Service).submit(") &&
				(strings.Contains(g, "sync.(*WaitGroup).Wait") || strings.Contains(g, "(*hookedApprover).Request")) {
				blocked++
			}
		}
		if blocked == n {
			return
		}
	}
	t.Errorf("%d goroutines wait in submit, want %d", blocked, n)
}

// unsubmitted makes the open request of bot for send whose submission failed.
func unsubmitted(t *testing.T, e *env, h *hookedApprover, bot string) store.UnlockRequest {
	t.Helper()
	h.setBefore(func(context.Context, ApprovalRequest) error { return errors.New("approk is down") })
	defer h.setBefore(nil)
	le := lockedErr(t, e.svc.Gate(t.Context(), call(bot, "send", `{"to":"x"}`)))
	if le.Request.RunID != "" || le.ApprovalError == "" {
		t.Fatalf("request = %+v, problem %q, want one without a run", le.Request, le.ApprovalError)
	}
	return le.Request
}

// parallelCalls makes n parallel calls of one bot, releases the approval
// service once all of them wait and returns their answers.
func parallelCalls(t *testing.T, e *env, n int, release func()) []*LockedError {
	t.Helper()
	out := make([]*LockedError, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			_, err := e.svc.Admit(t.Context(), call("alpha", "send", `{"to":"x"}`))
			le, ok := errors.AsType[*LockedError](err)
			if !ok {
				t.Errorf("Admit() = %v, want *LockedError", err)
				le = &LockedError{}
			}
			out[i] = le
		})
	}
	waitSubmitting(t, n)
	release()
	wg.Wait()
	return out
}

// Parallel calls for one request submit it once and all name its run.
func TestSubmitOnceForParallelCalls(t *testing.T) {
	e, h, _ := hookedEnv(t)
	gate := make(chan struct{})
	h.setBefore(func(context.Context, ApprovalRequest) error { <-gate; return nil })
	for i, le := range parallelCalls(t, e, 10, func() { close(gate) }) {
		if le.Request.RunID != "run-1" || le.Request.ApprovalURL == "" || le.ApprovalError != "" {
			t.Errorf("call %d: run %q, link %q, problem %q, want run-1", i, le.Request.RunID, le.Request.ApprovalURL, le.ApprovalError)
		}
	}
	if n := h.count(); n != 1 {
		t.Errorf("approval service asked %d times, want 1", n)
	}
}

// The sweeper and a call at the same time submit a request once, whichever
// comes first; the log says "submitted again" only if the sweeper did it.
func TestSubmitOnceForSweeperAndCall(t *testing.T) {
	for _, tc := range []struct {
		name         string
		sweeperFirst bool
		wantAgain    int
	}{{"sweeper first", true, 1}, {"call first", false, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			e, h, logs := hookedEnv(t)
			r := unsubmitted(t, e, h, "alpha")
			before := h.count()
			gate := make(chan struct{})
			h.setBefore(func(context.Context, ApprovalRequest) error { <-gate; return nil })

			var wg, tickWG sync.WaitGroup
			sweep := func() { e.svc.tick(t.Context(), &tickWG) }
			callIt := func() {
				_, err := e.svc.Admit(t.Context(), call("alpha", "send", `{"to":"x"}`))
				le, ok := errors.AsType[*LockedError](err)
				if !ok || le.Request.RunID != "run-1" {
					t.Errorf("Admit() = %+v, want run-1", err)
				}
			}
			first, second := callIt, sweep
			if tc.sweeperFirst {
				first, second = sweep, callIt
			}
			wg.Go(first)
			waitSubmitting(t, 1)
			wg.Go(second)
			waitSubmitting(t, 2)
			close(gate)
			wg.Wait()
			tickWG.Wait()

			if n := h.count() - before; n != 1 {
				t.Errorf("approval service asked %d times, want 1", n)
			}
			if got, err := e.st.GetRequest(t.Context(), r.ID); err != nil || got.RunID != "run-1" {
				t.Errorf("recorded run = %q, %v, want run-1", got.RunID, err)
			}
			if n := logs.count("submitted again"); n != tc.wantAgain {
				t.Errorf("%d lines \"submitted again\", want %d", n, tc.wantAgain)
			}
		})
	}
}

// A failure is shared by everybody who waited for it, and the next call tries
// again.
func TestSubmitOnceSharesAFailure(t *testing.T) {
	e, h, _ := hookedEnv(t)
	gate := make(chan struct{})
	h.setBefore(func(context.Context, ApprovalRequest) error { <-gate; return errors.New("approk is down") })
	for i, le := range parallelCalls(t, e, 10, func() { close(gate) }) {
		if le.Request.RunID != "" || le.ApprovalError == "" {
			t.Errorf("call %d: run %q, problem %q, want the failure", i, le.Request.RunID, le.ApprovalError)
		}
	}
	if n := h.count(); n != 1 {
		t.Errorf("approval service asked %d times, want 1", n)
	}

	h.setBefore(nil)
	le := lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "send", `{"to":"x"}`)))
	if le.Request.RunID != "run-1" || le.ApprovalError != "" || h.count() != 2 {
		t.Errorf("next call: run %q, problem %q, asked %d times, want run-1 with the second", le.Request.RunID, le.ApprovalError, h.count())
	}
}

// What submit is given can be older than the request: a request that ended or
// got its run in the meantime is not submitted.
func TestSubmitOnceReadsTheRequestAgain(t *testing.T) {
	for _, tc := range []struct {
		name        string
		do          func(ctx context.Context, e *env, r store.UnlockRequest) error
		wantRun     string
		wantProblem string
	}{
		{"denied", func(ctx context.Context, e *env, r store.UnlockRequest) error {
			_, err := e.svc.Decide(ctx, r.ID, false, nil, "cli", "operator")
			return err
		}, "", "repeat the call"},
		{"expired, not swept yet", func(_ context.Context, e *env, _ store.UnlockRequest) error {
			e.clk.Advance(11 * time.Minute)
			return nil
		}, "", "repeat the call"},
		{"expired and swept", func(ctx context.Context, e *env, _ store.UnlockRequest) error {
			e.clk.Advance(11 * time.Minute)
			_, err := e.st.Sweep(ctx)
			return err
		}, "", "repeat the call"},
		{"replaced by a time window", func(ctx context.Context, e *env, r store.UnlockRequest) error {
			_, created, err := e.st.CreateRequest(ctx, store.UnlockRequest{
				ID: newID(), Code: newCode(), Bot: r.Bot, Server: r.Server, Tool: r.Tool, Minutes: 5, ExpiresAt: e.clk.Now().Add(time.Minute),
			})
			if err == nil && !created {
				err = errors.New("the open request was not replaced")
			}
			return err
		}, "", "repeat the call"},
		{"has a run", func(ctx context.Context, e *env, r store.UnlockRequest) error {
			return e.st.SetRun(ctx, r.ID, "run-known", "https://approve.example/known")
		}, "run-known", ""},
		{"cannot be read", func(_ context.Context, e *env, _ store.UnlockRequest) error { return e.st.Close() }, "", "could not be asked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, h, logs := hookedEnv(t)
			old := unsubmitted(t, e, h, "alpha")
			before := h.count()
			if err := tc.do(t.Context(), e, old); err != nil {
				t.Fatal(err)
			}

			got, problem := e.svc.submit(t.Context(), old, true)
			if n := h.count() - before; n != 0 {
				t.Errorf("approval service asked %d times, want 0", n)
			}
			if got.ID != old.ID || got.Arguments != old.Arguments || got.RunID != tc.wantRun {
				t.Errorf("request = %+v, want the same one with run %q", got, tc.wantRun)
			}
			if (tc.wantProblem == "") != (problem == "") || !strings.Contains(problem, tc.wantProblem) {
				t.Errorf("problem = %q, want %q", problem, tc.wantProblem)
			}
			if n := logs.count("submitted again"); n != 0 {
				t.Errorf("the log says %d times that the request was submitted again", n)
			}
		})
	}
}

// A submission that hangs holds up only its own request.
func TestSubmitOnceDoesNotHoldUpOtherRequests(t *testing.T) {
	e, h, _ := hookedEnv(t)
	gate := make(chan struct{})
	h.setBefore(func(_ context.Context, r ApprovalRequest) error {
		if r.Bot == "alpha" {
			<-gate
		}
		return nil
	})
	var wg sync.WaitGroup
	wg.Go(func() { _ = e.svc.Gate(t.Context(), call("alpha", "send", `{}`)) })
	waitSubmitting(t, 1)
	if le := lockedErr(t, e.svc.Gate(t.Context(), call("beta", "send", `{}`))); le.Request.RunID == "" {
		t.Errorf("beta: no run (%s) while the submission of alpha hangs", le.ApprovalError)
	}
	close(gate)
	wg.Wait()
}

// raw runs a statement on the database, past the store.
func (e *env) raw(ctx context.Context, t *testing.T, stmt string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(e.dir, store.FileName)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, stmt, args...); err != nil {
		t.Fatal(err)
	}
}

func wantCancels(t *testing.T, e *env, want ...string) {
	t.Helper()
	if got := strings.Join(e.appr.cancels(), ","); got != strings.Join(want, ",") {
		t.Errorf("cancelled runs = %q, want %q", got, strings.Join(want, ","))
	}
}

// A run that cannot be recorded is cancelled, and the next sweep makes a new
// one that is.
func TestOrphanRunIsCancelledWhenItCannotBeRecorded(t *testing.T) {
	e, _, _ := hookedEnv(t)
	e.raw(t.Context(), t, `CREATE TRIGGER no_run BEFORE UPDATE OF approk_run_id ON unlock_requests BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
	le := lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "send", `{}`)))
	if le.Request.RunID != "" || !strings.Contains(le.ApprovalError, "could not be recorded") {
		t.Errorf("run %q, problem %q, want none and the problem", le.Request.RunID, le.ApprovalError)
	}
	wantCancels(t, e, "run-1")

	e.raw(t.Context(), t, `DROP TRIGGER no_run`)
	e.clk.Advance(refusedPause)
	e.svc.tick(t.Context(), &sync.WaitGroup{})
	if got, err := e.st.GetRequest(t.Context(), le.Request.ID); err != nil || got.RunID != "run-2" {
		t.Errorf("recorded run = %q, %v, want run-2", got.RunID, err)
	}
	wantCancels(t, e, "run-1")
}

// Recording can fail after the run was written (the answer got lost): then the
// run is known and stays.
func TestOrphanRunIsNotAssumedWhenTheRunWasRecorded(t *testing.T) {
	e, _, _ := hookedEnv(t)
	e.raw(t.Context(), t, `CREATE TRIGGER late_error AFTER UPDATE OF approk_run_id ON unlock_requests BEGIN SELECT RAISE(FAIL, 'late'); END`)
	le := lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "send", `{}`)))
	if le.Request.RunID != "run-1" || le.ApprovalError != "" {
		t.Errorf("run %q, problem %q, want run-1", le.Request.RunID, le.ApprovalError)
	}
	wantCancels(t, e)
}

// An approval service that answers when its time is just over still gets its
// run recorded.
func TestOrphanRunIsAvoidedWhenTheAnswerIsLate(t *testing.T) {
	e, h, _ := hookedEnv(t)
	e.svc.opts.ApproverTimeout = 20 * time.Millisecond
	h.setBefore(func(ctx context.Context, _ ApprovalRequest) error { <-ctx.Done(); return nil })
	le := lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "send", `{}`)))
	if le.Request.RunID != "run-1" || le.ApprovalError != "" {
		t.Errorf("run %q, problem %q, want run-1", le.Request.RunID, le.ApprovalError)
	}
	if got, err := e.st.GetRequest(t.Context(), le.Request.ID); err != nil || got.RunID != "run-1" {
		t.Errorf("recorded run = %q, %v, want run-1", got.RunID, err)
	}
	wantCancels(t, e)
}

// A run that belongs to another request is not cancelled: that would take the
// approval away from it.
func TestOrphanRunOfAnotherRequestIsLeftAlone(t *testing.T) {
	e, _, _ := hookedEnv(t)
	alpha := lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "send", `{}`))).Request
	e.appr.mu.Lock()
	e.appr.n = 0 // the next run is called run-1 again
	e.appr.mu.Unlock()
	le := lockedErr(t, e.svc.Gate(t.Context(), call("beta", "send", `{}`)))
	if le.Request.RunID != "" || !strings.Contains(le.ApprovalError, "could not be recorded") {
		t.Errorf("beta: run %q, problem %q, want none and the problem", le.Request.RunID, le.ApprovalError)
	}
	wantCancels(t, e)
	if got, err := e.st.GetRequest(t.Context(), alpha.ID); err != nil || got.RunID != "run-1" || got.State != store.StatePending {
		t.Errorf("alpha = %+v, %v, want it unchanged", got, err)
	}
}

// Another process recorded a run first, or the request is gone: the own run is
// cancelled.
func TestOrphanRunIsCancelledWhenAnotherRunCounts(t *testing.T) {
	t.Run("another run", func(t *testing.T) {
		e, h, _ := hookedEnv(t)
		h.setBefore(func(ctx context.Context, r ApprovalRequest) error {
			return e.st.SetRun(ctx, r.RequestID, "run-other", "https://approve.example/other")
		})
		le := lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "send", `{}`)))
		if le.Request.RunID != "run-other" || le.Request.ApprovalURL != "https://approve.example/other" {
			t.Errorf("run = %q (%s), want run-other", le.Request.RunID, le.Request.ApprovalURL)
		}
		wantCancels(t, e, "run-1")
	})
	t.Run("request gone", func(t *testing.T) {
		e, h, _ := hookedEnv(t)
		h.setBefore(func(ctx context.Context, r ApprovalRequest) error {
			e.raw(ctx, t, `DELETE FROM unlock_requests WHERE id = ?`, r.RequestID)
			return nil
		})
		lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "send", `{}`)))
		wantCancels(t, e, "run-1")
	})
}

// A request that ends while the approval service is asked keeps its run on
// record, and the next sweep cancels it.
func TestOrphanRunOfARequestThatEndedMeanwhile(t *testing.T) {
	e, h, _ := hookedEnv(t)
	h.setBefore(func(ctx context.Context, r ApprovalRequest) error {
		_, err := e.svc.Decide(ctx, r.RequestID, false, nil, "cli", "operator")
		return err
	})
	le := lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "send", `{}`)))
	if got, err := e.st.GetRequest(t.Context(), le.Request.ID); err != nil || got.RunID != "run-1" || got.State != store.StateDenied {
		t.Errorf("request = %+v, %v, want it denied with run-1", got, err)
	}
	wantCancels(t, e)
	for range 2 {
		e.svc.tick(t.Context(), &sync.WaitGroup{})
	}
	wantCancels(t, e, "run-1")
}

// An approval service that cannot cancel, or does not let MCPortal cancel,
// changes nothing for the bot and is reported once at most.
func TestOrphanRunThatCannotBeCancelled(t *testing.T) {
	for _, tc := range []struct {
		name     string
		noCancel bool
		err      error
		line     string
		want     int
	}{
		{"no Canceler", true, nil, "cancel", 0},
		{"no right", false, ErrCancelForbidden, "no right to cancel", 1},
		{"credentials rejected", false, ErrCancelUnauthorized, "rejected MCPortal's credentials", 1},
		{"unreachable", false, errors.New("connection refused"), "stays open until it expires", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, h, logs := hookedEnv(t)
			if tc.noCancel {
				e.svc.opts.Approver = struct{ Approver }{h}
			}
			e.appr.setCancelErr(tc.err)
			e.raw(t.Context(), t, `CREATE TRIGGER no_run BEFORE UPDATE OF approk_run_id ON unlock_requests BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
			for range 3 {
				le := lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "send", `{}`)))
				if !strings.Contains(le.ApprovalError, "could not be recorded") {
					t.Errorf("problem = %q", le.ApprovalError)
				}
				e.clk.Advance(refusedPause) // the next attempt
			}
			if n := logs.count(tc.line); n != tc.want {
				t.Errorf("%d log lines %q, want %d", n, tc.line, tc.want)
			}
		})
	}
}
