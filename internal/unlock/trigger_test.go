package unlock

import (
	"bytes"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/WackEarl/mcportal/internal/store"
)

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// line returns the first log line that contains msg.
func (l *logBuffer) line(msg string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	for line := range strings.SplitSeq(l.b.String(), "\n") {
		if strings.Contains(line, msg) {
			return line
		}
	}
	return ""
}

func approve(e *env, r store.UnlockRequest) {
	e.appr.set(r.RunID, Outcome{Decision: Approved, CreatedAt: r.CreatedAt, Params: map[string]string{
		"server": r.Server, "minutes": strconv.Itoa(r.Minutes), "tool": r.Tool, "code": r.Code, "bot": r.Bot,
	}})
}

// The log line of an approved unlock says how the approval arrived (a
// callback or the polling of open requests) and what it unlocks.
func TestApprovedUnlockLogNamesTriggerAndScope(t *testing.T) {
	cases := []struct {
		name       string
		singleCall bool // else a time window requested with request_unlock
		callback   bool // else the polling finds the approval
		want       []string
	}{
		{"callback, time window", false, true, []string{"trigger=callback", "kind=window", `scope="all locked tools"`, "tool=send", "via=approk"}},
		{"polling, time window", false, false, []string{"trigger=polling", "kind=window", `scope="all locked tools"`}},
		{"polling, single call", true, false, []string{"trigger=polling", "kind=once", `scope="one call of send"`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, true)
			var logs logBuffer
			e.svc.log = slog.New(slog.NewTextHandler(&logs, nil))
			var r store.UnlockRequest
			if tc.singleCall {
				r = e.pendingRun(t, "alpha")
			} else {
				r = askWindow(t, e)
			}
			approve(e, r)
			if tc.callback {
				if err := e.svc.ReconcileRun(WithTrigger(t.Context(), TriggerCallback), r.RunID); err != nil {
					t.Fatal(err)
				}
			} else {
				e.tickOnce(t)
			}
			line := logs.line("unlock granted")
			if line == "" {
				t.Fatal("no unlock granted log line")
			}
			for _, w := range tc.want {
				if !strings.Contains(line, w) {
					t.Errorf("log line %q does not contain %q", line, w)
				}
			}
		})
	}
}

func askWindow(t *testing.T, e *env) store.UnlockRequest {
	t.Helper()
	st, err := e.svc.RequestUnlock(t.Context(), Ask{Bot: "alpha", Server: "mail", Tool: "send"})
	if err != nil || st.Request.RunID == "" {
		t.Fatalf("RequestUnlock() = %+v, %v", st, err)
	}
	return st.Request
}

// A callback that arrives before the run is recorded is a callback too.
func TestEarlyCallbackIsLoggedAsCallback(t *testing.T) {
	e := newEnv(t, true)
	var logs logBuffer
	e.svc.log = slog.New(slog.NewTextHandler(&logs, nil))
	e.appr.afterRequest = func(req ApprovalRequest, run RunRef) {
		e.appr.set(run.ID, decidedOutcome(req, Approved, e.clk.Now()))
		if err := e.svc.ReconcileRun(WithTrigger(t.Context(), TriggerCallback), run.ID); err != nil {
			t.Errorf("ReconcileRun(early callback) = %v", err)
		}
	}
	if _, err := e.svc.RequestUnlock(t.Context(), Ask{Bot: "alpha", Server: "mail", Tool: "send"}); err != nil {
		t.Fatal(err)
	}
	if line := logs.line("unlock granted"); !strings.Contains(line, "trigger=callback") {
		t.Errorf("log line = %q, want trigger=callback", line)
	}
}
