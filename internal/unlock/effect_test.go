package unlock

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/store"
)

// pendingAfter asserts that the request is still open and nothing was granted.
func pendingAfter(t *testing.T, e *env, id string) {
	t.Helper()
	r, err := e.st.GetRequest(t.Context(), id)
	if err != nil || r.State != store.StatePending {
		t.Errorf("request = %q, %v, want pending", r.State, err)
	}
	if g, err := e.st.ListGrants(t.Context()); err != nil || len(g) != 0 {
		t.Errorf("grants = %+v, %v, want none", g, err)
	}
}

func TestDecideWithoutEffectIsRefused(t *testing.T) {
	five := 5
	for name, tc := range map[string]struct {
		server  string
		minutes *int
		limits  Limits
	}{
		"window on a single-call server": {"once-only", &five, nil},
		"server not locked any more":     {"once-only", nil, func(string) (int, bool) { return 0, false }},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, false)
			ctx := t.Context()
			le := lockedErr(t, e.svc.Gate(ctx, Call{Bot: "alpha", Server: tc.server, Tool: "send"}))
			if tc.limits != nil {
				e.svc.opts.Limits = tc.limits
			}
			if _, err := e.svc.Decide(ctx, le.Request.ID, true, tc.minutes, "cli", "cli"); !errors.Is(err, ErrNotAllowed) {
				t.Fatalf("Decide() error = %v, want ErrNotAllowed", err)
			}
			pendingAfter(t, e, le.Request.ID)
			if a, err := e.st.ListAudit(ctx, 50, ""); err != nil || len(a) != 1 {
				t.Errorf("audit = %+v, %v, want only the request", a, err)
			}
			if r, err := e.svc.Decide(ctx, le.Request.ID, false, nil, "cli", "cli"); err != nil || r.State != store.StateDenied {
				t.Errorf("deny = %q, %v", r.State, err)
			}
		})
	}
}

func TestDecideWithoutEffectKeepsSingleCallsAndExpiry(t *testing.T) {
	e := newEnv(t, false)
	ctx := t.Context()
	five := 5
	once := lockedErr(t, e.svc.Gate(ctx, Call{Bot: "alpha", Server: "once-only", Tool: "send"}))
	if r, err := e.svc.Decide(ctx, once.Request.ID, true, nil, "cli", "cli"); err != nil || r.State != store.StateGranted {
		t.Errorf("single call on a single-call server = %q, %v, want granted", r.State, err)
	}
	old := lockedErr(t, e.svc.Gate(ctx, Call{Bot: "beta", Server: "once-only", Tool: "send"}))
	e.clk.Advance(11 * time.Minute)
	if _, err := e.svc.Decide(ctx, old.Request.ID, true, &five, "cli", "cli"); !errors.Is(err, store.ErrNotPending) {
		t.Errorf("expired request: %v, want ErrNotPending", err)
	}
}

func TestDecideWithoutEffectEndsAnApprovalOfTheApprovalService(t *testing.T) {
	e, h, logs := hookedEnv(t)
	ctx := t.Context()
	st, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "send"})
	if err != nil || st.Request.RunID == "" {
		t.Fatalf("RequestUnlock() = %+v, %v", st, err)
	}
	r := st.Request
	e.svc.opts.Limits = func(string) (int, bool) { return 0, true }
	e.appr.set(r.RunID, Outcome{Decision: Approved, CreatedAt: e.clk.Now(), Params: map[string]string{
		"server": r.Server, "minutes": strconv.Itoa(r.Minutes), "tool": r.Tool, "code": r.Code, "bot": r.Bot,
	}})
	e.tickOnce(t)
	got, err := e.st.GetRequest(context.Background(), r.ID)
	if err != nil || got.State != store.StateExpired {
		t.Errorf("request = %q, %v, want expired", got.State, err)
	}
	if g, err := e.st.ListGrants(ctx); err != nil || len(g) != 0 {
		t.Errorf("grants = %+v, %v, want none", g, err)
	}
	e.tickOnce(t)
	if n, m := h.count(), logs.count("approval would have no effect"); n != 1 || m != 1 {
		t.Errorf("requests = %d, warnings = %d, want 1 and 1", n, m)
	}
}
