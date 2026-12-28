package unlock

import (
	"fmt"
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
