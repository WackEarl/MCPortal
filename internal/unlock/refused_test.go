package unlock

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// ticksInTTL is how many sweeps fall into the life of a request (30 minutes,
// one every 5 s), the request itself expiring with the next.
const ticksInTTL = 359

func (e *env) sweep(t *testing.T, n int) {
	t.Helper()
	for range n {
		e.clk.Advance(5 * time.Second)
		e.tickOnce(t)
	}
}

func failWith(err error) func(context.Context, ApprovalRequest) error {
	return func(context.Context, ApprovalRequest) error { return err }
}

func TestRefusedForGoodAsksOnce(t *testing.T) {
	for name, refusal := range map[string]error{
		"refused":   fmt.Errorf("test: %w", ErrRefusedForGood),
		"not shown": ErrArgumentsNotShown,
	} {
		t.Run(name, func(t *testing.T) {
			e, h, logs := hookedEnv(t)
			h.setBefore(failWith(refusal))
			for range 3 {
				le := lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "send", `{}`)))
				if !strings.Contains(le.ApprovalError, "refused this request") {
					t.Errorf("problem = %q", le.ApprovalError)
				}
			}
			e.sweep(t, ticksInTTL)
			if n, m := h.count(), logs.count("approval request failed"); n != 1 || m != 1 {
				t.Errorf("requests = %d, warnings = %d, want 1 and 1", n, m)
			}
			// The request ends; the next one is asked about again.
			h.setBefore(nil)
			e.sweep(t, 2)
			if le := lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "send", `{}`))); le.Request.RunID == "" || h.count() != 2 {
				t.Errorf("new request: run %q, requests %d", le.Request.RunID, h.count())
			}
		})
	}
}

func TestRefusedPauseWaitsAMinute(t *testing.T) {
	e, h, _ := hookedEnv(t)
	h.setBefore(failWith(fmt.Errorf("test: %w", ErrRefusedForNow)))
	lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "send", `{}`)))
	e.sweep(t, 11)
	if le := lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "send", `{}`))); le.ApprovalError != notAsked || h.count() != 1 {
		t.Errorf("inside the pause: problem %q, requests %d, want 1", le.ApprovalError, h.count())
	}
	e.sweep(t, ticksInTTL-11)
	if n := h.count(); n != 30 {
		t.Errorf("requests in 30 minutes = %d, want 30", n)
	}
}

// Failures that pass by themselves are tried at every sweep, and so is a
// submission that was cancelled, as at shutdown.
func TestPassingFailureIsTriedAtEverySweep(t *testing.T) {
	for name, err := range map[string]error{"connection": errors.New("connection refused"), "cancelled": context.Canceled} {
		t.Run(name, func(t *testing.T) {
			e, h, _ := hookedEnv(t)
			h.setBefore(failWith(err))
			lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "send", `{}`)))
			e.sweep(t, ticksInTTL)
			if n := h.count(); n != ticksInTTL+1 {
				t.Errorf("requests = %d, want %d", n, ticksInTTL+1)
			}
		})
	}
}
