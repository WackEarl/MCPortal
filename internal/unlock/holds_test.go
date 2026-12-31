package unlock

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/store"
)

func TestRefusedForGoodHoldIsForgottenWithTheRequest(t *testing.T) {
	e, h, _ := hookedEnv(t)
	h.setBefore(failWith(fmt.Errorf("test: %w", ErrRefusedForGood)))
	lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "send", `{}`)))
	e.sweep(t, ticksInTTL)
	if n := len(e.svc.holds.ids()); n != 1 {
		t.Errorf("holds while the request is open = %d, want 1", n)
	}
	e.sweep(t, 2)
	if n := len(e.svc.holds.ids()); n != 0 {
		t.Errorf("holds after the request ended = %d, want 0", n)
	}
}

// A hold that was added after the IDs were taken belongs to a request that the
// list of open requests may not have yet.
func TestRefusedForGoodHoldOfANewRequestSurvivesTheSweep(t *testing.T) {
	var h holds
	h.add("gone", time.Time{}, "x")
	h.add("open", time.Time{}, "x")
	ids := h.ids()
	h.add("new", time.Time{}, "x")
	h.forget(ids, []store.UnlockRequest{{ID: "open"}})
	for id, want := range map[string]bool{"gone": false, "open": true, "new": true} {
		if _, ok := h.problem(id, time.Now()); ok != want {
			t.Errorf("held %q = %v, want %v", id, ok, want)
		}
	}
}

// listHookCtx calls hook when Store.ListRequests has run its query: then
// database/sql asks the context for Done (Rows.initContextClose). This is the
// only way to act between the list and what tick does with it.
type listHookCtx struct {
	context.Context
	hook func()
}

func (c listHookCtx) Done() <-chan struct{} {
	pcs := make([]uintptr, 32)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	after := false
	for more := true; more; {
		var f runtime.Frame
		f, more = frames.Next()
		after = after || strings.HasSuffix(f.Function, "(*Rows).initContextClose")
		if after && strings.HasSuffix(f.Function, "(*Store).ListRequests") {
			c.hook()
			break
		}
	}
	return c.Context.Done()
}

// A request that is created and refused after tick has read the list of open
// requests is not in that list, and must stay held all the same.
func TestRefusedForGoodHoldOfARequestCreatedAfterTheListStays(t *testing.T) {
	e, h, _ := hookedEnv(t)
	h.setBefore(failWith(errors.New("approk is down")))
	lockedErr(t, e.svc.Gate(t.Context(), call("first", "send", `{}`))) // the list has a row to read

	// One bot gets a request that is not held (the probe) and then another one
	// a request that is.
	var probe, held store.UnlockRequest
	hook := sync.OnceFunc(func() { // Done is asked for more than once
		h.setBefore(failWith(errors.New("approk is down")))
		probe = lockedErr(t, e.svc.Gate(t.Context(), call("probe", "send", `{}`))).Request
		h.setBefore(failWith(fmt.Errorf("test: %w", ErrRefusedForGood)))
		held = lockedErr(t, e.svc.Gate(t.Context(), call("held", "send", `{}`))).Request
		h.setBefore(nil)
	})
	var wg sync.WaitGroup
	e.svc.tick(listHookCtx{t.Context(), hook}, &wg)
	wg.Wait()

	if held.ID == "" {
		t.Fatal("the hook did not run")
	}
	// tick submits the requests of its list that are not held: a probe without
	// a run was not in it, so the held request, created later, was not either.
	r, err := e.st.GetRequest(t.Context(), probe.ID)
	if err != nil {
		t.Fatal(err)
	}
	if r.RunID != "" {
		t.Fatalf("the probe has run %q: the hook did not run after the list was read", r.RunID)
	}
	if _, ok := e.svc.holds.problem(held.ID, e.clk.Now()); !ok {
		t.Error("the request that was refused after the list was read is not held any more")
	}
}
