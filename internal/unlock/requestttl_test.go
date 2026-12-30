package unlock

import (
	"errors"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/store"
)

// With the default values a request of either kind can be decided for 30
// minutes. After that a grant opens nothing.
func TestRequestTTLDefault(t *testing.T) {
	kinds := map[string]func(*testing.T, *env) store.UnlockRequest{
		"time window": func(t *testing.T, e *env) store.UnlockRequest {
			t.Helper()
			st, err := e.svc.RequestUnlock(t.Context(), Ask{Bot: "alpha", Server: "mail", Tool: "send"})
			if err != nil {
				t.Fatal(err)
			}
			return st.Request
		},
		"single call": func(t *testing.T, e *env) store.UnlockRequest {
			t.Helper()
			return lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "send", `{}`))).Request
		},
	}
	for name, ask := range kinds {
		for after, open := range map[time.Duration]bool{29 * time.Minute: true, 31 * time.Minute: false} {
			e := newEnv(t, true)
			r := ask(t, e)
			if ttl := e.appr.last().TTL; ttl != 30*time.Minute {
				t.Errorf("%s: TTL for the approval service = %s, want 30m", name, ttl)
			}
			e.clk.Advance(after)
			e.tickOnce(t)
			got, err := e.st.GetRequest(t.Context(), r.ID)
			if err != nil || (got.State == store.StatePending) != open {
				t.Errorf("%s after %s: state %s, %v, want open %v", name, after, got.State, err, open)
			}
			_, err = e.svc.Decide(t.Context(), r.ID, true, nil, "cli", "op")
			if open && err != nil || !open && !errors.Is(err, store.ErrNotPending) {
				t.Errorf("%s after %s: Decide() = %v, want granted %v", name, after, err, open)
			}
			if err := e.svc.Gate(t.Context(), call("alpha", "send", `{}`)); (err == nil) != open {
				t.Errorf("%s after %s: Gate() = %v, want open %v", name, after, err, open)
			}
		}
	}
}

// An approved single call still has to be made within 10 minutes.
func TestRequestTTLDoesNotChangeTheSingleCallGrant(t *testing.T) {
	for after, open := range map[time.Duration]bool{9 * time.Minute: true, 11 * time.Minute: false} {
		e := newEnv(t, false)
		r := lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "send", `{}`))).Request
		if _, err := e.svc.Decide(t.Context(), r.ID, true, nil, "cli", "op"); err != nil {
			t.Fatal(err)
		}
		e.clk.Advance(after)
		if err := e.svc.Gate(t.Context(), call("alpha", "send", `{}`)); (err == nil) != open {
			t.Errorf("%s after the approval: Gate() = %v, want open %v", after, err, open)
		}
	}
}
