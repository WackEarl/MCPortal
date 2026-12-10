// Package clock abstracts time so that timers, backoff and idle handling can
// be tested deterministically with a fake clock.
package clock

import "time"

// Clock is the source of time for MCPortal. Implementations are safe for
// concurrent use.
type Clock interface {
	Now() time.Time
	// NewTimer creates a timer that sends the current time on its channel
	// after at least d.
	NewTimer(d time.Duration) Timer
	// AfterFunc calls f in its own goroutine after at least d.
	AfterFunc(d time.Duration, f func()) Timer
}

// Timer is the subset of *time.Timer that MCPortal uses.
type Timer interface {
	// C returns the channel on which the timer fires. It is nil for timers
	// created with AfterFunc.
	C() <-chan time.Time
	Stop() bool
	Reset(d time.Duration) bool
}

// Real returns the wall clock.
func Real() Clock { return realClock{} }

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) NewTimer(d time.Duration) Timer { return realTimer{t: time.NewTimer(d)} }

func (realClock) AfterFunc(d time.Duration, f func()) Timer {
	return realTimer{t: time.AfterFunc(d, f)}
}

type realTimer struct{ t *time.Timer }

func (r realTimer) C() <-chan time.Time        { return r.t.C }
func (r realTimer) Stop() bool                 { return r.t.Stop() }
func (r realTimer) Reset(d time.Duration) bool { return r.t.Reset(d) }
