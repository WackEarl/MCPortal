package clock

import (
	"testing"
	"time"
)

func TestFakeTimerFiresInOrder(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f := NewFake(start)
	late := f.NewTimer(2 * time.Second)
	early := f.NewTimer(time.Second)
	f.Advance(500 * time.Millisecond)
	select {
	case <-early.C():
		t.Fatal("early timer fired before its deadline")
	default:
	}
	f.Advance(time.Second)
	select {
	case got := <-early.C():
		if want := start.Add(time.Second); !got.Equal(want) {
			t.Errorf("early timer fired at %v, want %v", got, want)
		}
	default:
		t.Fatal("early timer did not fire after its deadline")
	}
	select {
	case <-late.C():
		t.Fatal("late timer fired too early")
	default:
	}
	if !late.Stop() {
		t.Error("Stop() on an active timer = false, want true")
	}
	f.Advance(time.Hour)
	select {
	case <-late.C():
		t.Error("stopped timer fired")
	default:
	}
	if got, want := f.Now(), start.Add(time.Hour+1500*time.Millisecond); !got.Equal(want) {
		t.Errorf("Now() = %v, want %v", got, want)
	}
}

func TestFakeAfterFunc(t *testing.T) {
	f := NewFake(time.Unix(0, 0))
	done := make(chan struct{})
	f.AfterFunc(time.Minute, func() { close(done) })
	if !f.WaitForTimers(1, time.Second) {
		t.Fatal("WaitForTimers(1) = false, want true")
	}
	f.Advance(time.Minute)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("AfterFunc callback did not run")
	}
	if got := f.Waiters(); got != 0 {
		t.Errorf("Waiters() = %d, want 0", got)
	}
}

func TestRealClock(t *testing.T) {
	c := Real()
	timer := c.NewTimer(time.Millisecond)
	select {
	case <-timer.C():
	case <-time.After(5 * time.Second):
		t.Fatal("real timer did not fire")
	}
	fired := make(chan struct{})
	c.AfterFunc(time.Millisecond, func() { close(fired) })
	<-fired
	if c.Now().IsZero() {
		t.Error("Now() is zero")
	}
}
