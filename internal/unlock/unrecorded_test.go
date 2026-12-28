package unlock

import (
	"strings"
	"testing"
)

func TestUnrecordedRunPause(t *testing.T) {
	e, h, _ := hookedEnv(t)
	e.raw(t.Context(), t, `CREATE TRIGGER no_run BEFORE UPDATE OF approk_run_id ON unlock_requests BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
	le := lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "send", `{}`)))
	if again := lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "send", `{}`))); !strings.Contains(again.ApprovalError, "could not be recorded") {
		t.Errorf("problem = %q", again.ApprovalError)
	}
	e.sweep(t, 101)
	if n, c := h.count(), len(e.appr.cancels()); n > 10 || n < 2 || c != n {
		t.Errorf("runs = %d, cancelled = %d, want at most 10, all cancelled", n, c)
	}
	e.raw(t.Context(), t, `DROP TRIGGER no_run`)
	e.sweep(t, 13)
	if got, err := e.st.GetRequest(t.Context(), le.Request.ID); err != nil || got.RunID == "" {
		t.Errorf("recorded run = %q, %v, want one", got.RunID, err)
	}
}
