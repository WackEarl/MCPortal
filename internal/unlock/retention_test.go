package unlock

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/store"
)

const retentionDays = 30

func newRetentionEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t, false)
	e.svc.opts.AuditRetentionDays = retentionDays
	return e
}

// addOld writes n audit entries that are older than the retention.
func (e *env) addOld(t *testing.T, n int) {
	t.Helper()
	at := e.clk.Now().Add(-(retentionDays + 1) * 24 * time.Hour)
	// In one statement: a thousand transactions take many seconds.
	db, err := sql.Open("sqlite", "file:"+filepath.Join(e.dir, store.FileName)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), `WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < ?)
		INSERT INTO audit (at, actor, event) SELECT ?, 'alpha', 'old' FROM c`, n, at.UnixMilli()); err != nil {
		t.Fatal(err)
	}
}

// count returns how many audit entries have the event.
func (e *env) count(t *testing.T, event string) int {
	t.Helper()
	list, err := e.st.ListAudit(t.Context(), 10000, "")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, a := range list {
		if a.Event == event {
			n++
		}
	}
	return n
}

// inTime fails the test if f does not return.
func inTime(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not return", what)
	}
}

func TestRetentionSweepRunsOncePerHour(t *testing.T) {
	e := newRetentionEnv(t)
	for i, step := range []struct {
		advance time.Duration
		want    int // old entries left
	}{
		{0, 0}, // the first tick
		{5 * time.Second, 1},
		{time.Hour - 5*time.Second - time.Millisecond, 2},
		{time.Millisecond, 0},
		{time.Hour - time.Millisecond, 1},
		{time.Millisecond, 0},
	} {
		e.clk.Advance(step.advance)
		e.addOld(t, 1)
		var wg sync.WaitGroup
		e.svc.tick(t.Context(), &wg)
		wg.Wait()
		if got := e.count(t, "old"); got != step.want {
			t.Errorf("step %d: %d old entries left, want %d", i, got, step.want)
		}
	}
	if got := e.count(t, "audit_pruned"); got != 3 {
		t.Errorf("%d audit_pruned entries, want 3", got)
	}
}

func TestRetentionSweepIsOffWithZeroDays(t *testing.T) {
	e := newEnv(t, false)
	e.addOld(t, 1)
	var wg sync.WaitGroup
	e.svc.tick(t.Context(), &wg)
	wg.Wait()
	if got := e.count(t, "old"); got != 1 {
		t.Errorf("%d old entries left, want 1", got)
	}
}

// A run that waits between two blocks holds up neither the end of a grant nor
// calls, and no second run starts beside it.
func TestRetentionSweepDoesNotHoldUpTheSweeper(t *testing.T) {
	e := newRetentionEnv(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e.addOld(t, 1001)
	// Ends before the pause of the run does.
	if _, err := e.st.GrantWindow(ctx, "g1", "alpha", "mail", "send", 50*time.Millisecond, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	inTime(t, "the tick that starts the run", func() { e.svc.tick(ctx, &wg) })
	if !e.clk.WaitForTimers(1, 5*time.Second) {
		t.Fatal("the run does not pause after its first block")
	}
	if err := e.svc.Gate(ctx, call("alpha", "send", `{}`)); err != nil {
		t.Errorf("call within the window during the run: %v", err)
	}
	e.clk.Advance(50 * time.Millisecond)
	inTime(t, "the tick during the run", func() { e.svc.tick(ctx, &wg) })
	select {
	case server := <-e.ended:
		if server != "mail" {
			t.Errorf("ended server = %q, want mail", server)
		}
	case <-time.After(5 * time.Second):
		t.Error("the grant did not end during the run")
	}
	if old, pruned := e.count(t, "old"), e.count(t, "audit_pruned"); old != 1 || pruned != 0 {
		t.Errorf("during the run: %d old entries and %d audit_pruned, want 1 and 0", old, pruned)
	}
	// Also when an hour is over, no second run starts beside this one.
	e.svc.retention.last = e.clk.Now().Add(-2 * time.Hour)
	inTime(t, "the tick an hour later", func() { e.svc.tick(ctx, &wg) })
	if old := e.count(t, "old"); old != 1 {
		t.Errorf("%d old entries left, want 1: a second run started", old)
	}
	// The run ends with ctx.
	cancel()
	inTime(t, "the run after the end of its context", wg.Wait)
	if old, pruned := e.count(t, "old"), e.count(t, "audit_pruned"); old != 1 || pruned != 1 {
		t.Errorf("after the end: %d old entries and %d audit_pruned, want 1 and 1", old, pruned)
	}
}

func TestRetentionSweepWithConcurrentCalls(t *testing.T) {
	e := newRetentionEnv(t)
	ctx := t.Context()
	e.addOld(t, 900)
	if _, err := e.st.GrantWindow(ctx, "g1", "alpha", "mail", "send", 30*time.Minute, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	var wg, calls sync.WaitGroup
	for i := range 20 {
		calls.Go(func() {
			if err := e.svc.Gate(ctx, call("alpha", "send", fmt.Sprintf(`{"n": %d}`, i))); err != nil {
				t.Errorf("call %d: %v", i, err)
			}
		})
	}
	e.svc.tick(ctx, &wg)
	calls.Wait()
	wg.Wait()
	if old, used := e.count(t, "old"), e.count(t, "grant_used"); old != 0 || used != 20 {
		t.Errorf("%d old entries and %d grant_used, want 0 and 20", old, used)
	}
}
