package ratelimit

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newTest() (*Limiter, *testClock) {
	c := &testClock{now: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)}
	return New(c.Now), c
}

var key = Key{Bot: "alpha", Server: "mail", Tool: "send_mail"}

func TestSlidingWindow(t *testing.T) {
	l, c := newTest()
	const hour = time.Hour
	for i := range 3 {
		if r := l.Take(key, 3, hour); !r.Allowed {
			t.Fatalf("call %d refused", i+1)
		}
		c.Advance(10 * time.Minute) // calls at 0, 10, 20 min; now 30 min
	}
	r := l.Take(key, 3, hour)
	if r.Allowed {
		t.Fatal("fourth call within the window allowed")
	}
	if want := 30 * time.Minute; r.RetryAfter != want {
		t.Errorf("RetryAfter = %v, want %v (the first call leaves at 60 min)", r.RetryAfter, want)
	}
	// Just before the first call leaves the window: still closed.
	c.Advance(30*time.Minute - time.Nanosecond)
	if l.Take(key, 3, hour).Allowed {
		t.Error("allowed one nanosecond before the first call leaves the window")
	}
	// At the edge the call is out of the window (a window is half-open).
	c.Advance(time.Nanosecond)
	if !l.Take(key, 3, hour).Allowed {
		t.Error("refused although the first call left the window")
	}
	// The call at 10 min leaves at 70 min, the one at 20 min at 80 min; the new
	// one counts: now (60 min) has calls at 10, 20 and 60.
	r = l.Take(key, 3, hour)
	if r.Allowed || r.RetryAfter != 10*time.Minute {
		t.Errorf("after the refill: allowed=%v RetryAfter=%v, want refused for 10m", r.Allowed, r.RetryAfter)
	}
}

// A refused call is not counted: trying again does not keep the limit closed.
func TestRefusedCallsAreNotCounted(t *testing.T) {
	l, c := newTest()
	l.Take(key, 1, time.Hour)
	for range 100 {
		c.Advance(time.Second)
		if l.Take(key, 1, time.Hour).Allowed {
			t.Fatal("allowed within the window")
		}
	}
	c.Advance(time.Hour - 100*time.Second)
	if !l.Take(key, 1, time.Hour).Allowed {
		t.Error("refused after the one counted call left the window")
	}
}

func TestKeysAreIndependent(t *testing.T) {
	l, _ := newTest()
	other := []Key{
		{Bot: "beta", Server: "mail", Tool: "send_mail"},
		{Bot: "alpha", Server: "other", Tool: "send_mail"},
		{Bot: "alpha", Server: "mail", Tool: "send_sms"},
	}
	if !l.Take(key, 1, time.Hour).Allowed {
		t.Fatal("first call refused")
	}
	if l.Take(key, 1, time.Hour).Allowed {
		t.Fatal("second call allowed")
	}
	for _, k := range other {
		if !l.Take(k, 1, time.Hour).Allowed {
			t.Errorf("%+v was limited by the calls of another key", k)
		}
	}
}

func TestRelease(t *testing.T) {
	l, c := newTest()
	r1 := l.Take(key, 2, time.Hour)
	c.Advance(time.Minute)
	r2 := l.Take(key, 2, time.Hour)
	if l.Take(key, 2, time.Hour).Allowed {
		t.Fatal("third call allowed")
	}
	l.Release(key, r2)
	if !l.Take(key, 2, time.Hour).Allowed {
		t.Error("the released slot was not given back")
	}
	if l.Take(key, 2, time.Hour).Allowed {
		t.Error("more calls than the limit after a release")
	}
	// Releasing a refused reservation takes nothing back.
	l.Release(key, Reservation{})
	if l.Take(key, 2, time.Hour).Allowed {
		t.Error("a release of a refused reservation gave a slot back")
	}
	// A call that has left the window cannot be given back (nothing to find).
	c.Advance(2 * time.Hour)
	l.Release(key, r1)
	if !l.Take(key, 1, time.Hour).Allowed {
		t.Error("refused after every call left the window")
	}
}

// Release of the same instant removes one call only.
func TestReleaseOfCallsAtTheSameInstant(t *testing.T) {
	l, _ := newTest()
	a := l.Take(key, 5, time.Hour)
	b := l.Take(key, 5, time.Hour)
	l.Release(key, a)
	// One call is still counted: four more fit, the fifth does not.
	for i := range 4 {
		if !l.Take(key, 5, time.Hour).Allowed {
			t.Fatalf("call %d refused", i+1)
		}
	}
	if l.Take(key, 5, time.Hour).Allowed {
		t.Error("allowed more than 5 counted calls")
	}
	l.Release(key, b)
}

// The same history is judged by the limit that is given with each call: a
// reload that raises, lowers or lengthens a limit applies to the calls made.
func TestChangedLimitAppliesToCountedCalls(t *testing.T) {
	l, c := newTest()
	for range 3 {
		l.Take(key, 10, time.Hour)
		c.Advance(time.Minute)
	}
	if l.Take(key, 3, time.Hour).Allowed {
		t.Error("allowed with 3 calls counted and a limit of 3")
	}
	if !l.Take(key, 4, time.Hour).Allowed {
		t.Error("refused after the limit was raised to 4")
	}
	if l.Take(key, 1, time.Hour).Allowed {
		t.Error("allowed after the limit was lowered below the counted calls")
	}
	// A shorter window sees fewer calls; a longer one sees them again.
	c.Advance(10 * time.Minute)
	if !l.Take(key, 1, 5*time.Minute).Allowed {
		t.Error("refused although no call is within the last 5 minutes")
	}
	if l.Take(key, 4, time.Hour).Allowed {
		t.Error("calls forgotten after a shorter window was used once")
	}
}

func TestBoundedMemory(t *testing.T) {
	l, c := newTest()
	// More calls than the largest limit: only the newest MaxCalls are kept.
	for range MaxCalls + 500 {
		l.Take(key, MaxCalls+500, time.Hour)
		c.Advance(time.Millisecond)
	}
	l.mu.Lock()
	n := len(l.calls[key])
	l.mu.Unlock()
	if n != MaxCalls {
		t.Errorf("%d calls kept, want %d", n, MaxCalls)
	}
	// Calls older than the longest window are dropped, and an empty counter is
	// forgotten.
	c.Advance(MaxWindow + time.Second)
	l.Take(key, 1, time.Minute)
	l.mu.Lock()
	n = len(l.calls[key])
	l.mu.Unlock()
	if n != 1 {
		t.Errorf("%d calls kept after MaxWindow, want only the new one", n)
	}
	r := l.Take(Key{Bot: "x"}, 1, time.Hour)
	l.Release(Key{Bot: "x"}, r)
	if counters(l) != 1 {
		t.Errorf("counters = %d, want the released counter forgotten", counters(l))
	}
}

// A limit that cannot be applied refuses everything (fail closed).
func TestInvalidLimitRefuses(t *testing.T) {
	l, _ := newTest()
	for _, tc := range []struct {
		calls  int
		window time.Duration
	}{{0, time.Hour}, {-1, time.Hour}, {1, 0}, {1, -time.Hour}} {
		if l.Take(key, tc.calls, tc.window).Allowed {
			t.Errorf("Take(%d, %v) allowed a call", tc.calls, tc.window)
		}
	}
	if counters(l) != 0 {
		t.Errorf("counters = %d, refused calls must leave no counter", counters(l))
	}
}

func TestNilClockUsesTheWallClock(t *testing.T) {
	l := New(nil)
	if !l.Take(key, 1, time.Hour).Allowed || l.Take(key, 1, time.Hour).Allowed {
		t.Error("limit of 1 not applied with the real clock")
	}
}

// Many goroutines never get more slots than the limit (the CI runs -race).
func TestConcurrentTakes(t *testing.T) {
	l, _ := newTest()
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for range 64 {
		wg.Go(func() {
			if l.Take(key, 10, time.Hour).Allowed {
				allowed.Add(1)
			}
		})
	}
	wg.Wait()
	if allowed.Load() != 10 {
		t.Errorf("%d calls allowed, want 10", allowed.Load())
	}
	// Takes, releases and reads at the same time.
	for i := range 32 {
		wg.Go(func() {
			k := Key{Bot: "b", Server: "s", Tool: "t"}
			r := l.Take(k, 1000, time.Hour)
			if i%2 == 0 {
				l.Release(k, r)
			}
			_ = counters(l)
		})
	}
	wg.Wait()
}

// The time of a call is read under the lock, so the calls of a counter are
// stored in ascending order even when many run in parallel. The clock here
// gives every reading a later time than the one before; a reading taken before
// the lock could be stored after a later one.
func TestParallelCallsAreStoredInOrder(t *testing.T) {
	var n atomic.Int64
	base := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	l := New(func() time.Time { return base.Add(time.Duration(n.Add(1)) * time.Nanosecond) })
	var wg sync.WaitGroup
	for range 200 {
		wg.Go(func() { l.Take(key, MaxCalls, time.Hour) })
	}
	wg.Wait()
	l.mu.Lock()
	defer l.mu.Unlock()
	hist := l.calls[key]
	if len(hist) != 200 {
		t.Fatalf("%d calls stored, want 200", len(hist))
	}
	for i := 1; i < len(hist); i++ {
		if hist[i].Before(hist[i-1]) {
			t.Fatalf("call %d (%v) is stored after a later call (%v)", i, hist[i], hist[i-1])
		}
	}
}

// counters is the number of counters in use (keys with at least one call).
func counters(l *Limiter) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.calls)
}
