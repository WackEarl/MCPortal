// Package ratelimit counts the calls of a bot to a tool and refuses a call
// once the limit of the tool is used up.
//
// The counter is a sliding window: a call is allowed if the bot made fewer than
// Calls calls to the tool in the last Window. It is kept in memory only, so a
// restart of MCPortal starts every counter at zero; a reload of the config
// keeps them and applies the new limit to the calls already counted.
package ratelimit

import (
	"slices"
	"sync"
	"time"
)

// Bounds of what a Limiter keeps. They match the largest limit the config
// accepts (config.MaxRateCalls, config.MaxRateMinutes).
const (
	// MaxCalls is the most calls kept per key.
	MaxCalls = 1000
	// MaxWindow is the longest time a call is kept.
	MaxWindow = 7 * 24 * time.Hour
)

// Key identifies one counter: the calls of one bot to one tool of one server.
type Key struct {
	Bot, Server, Tool string
}

// Limiter keeps the counters. It is safe for concurrent use. The keys come from
// the config (server and tool of a limit) and from authenticated bots, never
// from what a bot sends, so their number is bounded by the config.
type Limiter struct {
	now func() time.Time

	mu    sync.Mutex
	calls map[Key][]time.Time // ascending
}

// New returns a Limiter that reads the time from now (time.Now if nil).
func New(now func() time.Time) *Limiter {
	if now == nil {
		now = time.Now
	}
	return &Limiter{now: now, calls: map[Key][]time.Time{}}
}

// Reservation is the result of Take.
type Reservation struct {
	// Allowed tells whether the call may go on. The call is counted then.
	Allowed bool
	// RetryAfter is, if the call is refused, how long until a call is allowed
	// again (if no other call is made until then).
	RetryAfter time.Duration
	at         time.Time
}

// Take counts one call under k if fewer than calls calls were made within the
// last window, and refuses it otherwise. A refused call is not counted, so
// trying again does not keep the limit closed. Take is atomic: concurrent
// calls never get more than calls slots in one window. calls below 1 and
// windows below 1 ns refuse every call.
func (l *Limiter) Take(k Key, calls int, window time.Duration) Reservation {
	if calls < 1 || window <= 0 {
		return Reservation{RetryAfter: window}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	// The time is read under the lock, so that the calls of a counter are
	// stored in ascending order of their time even when they run in parallel.
	now := l.now()
	hist := l.calls[k]
	// Forget what no limit can still need.
	drop := 0
	for drop < len(hist) && now.Sub(hist[drop]) >= MaxWindow {
		drop++
	}
	hist = hist[drop:]
	// hist[inWindow:] are the calls within the window.
	inWindow := 0
	for inWindow < len(hist) && now.Sub(hist[inWindow]) >= window {
		inWindow++
	}
	if used := len(hist) - inWindow; used >= calls {
		// The call that has to leave the window to free a slot.
		oldest := hist[len(hist)-calls]
		l.store(k, hist)
		return Reservation{RetryAfter: max(oldest.Add(window).Sub(now), 0)}
	}
	hist = append(hist, now)
	if len(hist) > MaxCalls {
		hist = hist[len(hist)-MaxCalls:]
	}
	l.store(k, hist)
	return Reservation{Allowed: true, at: now}
}

// Release takes back the count of an allowed call that did not run (for
// example because the unlock gate refused it afterwards). It does nothing for
// a refused Reservation.
func (l *Limiter) Release(k Key, r Reservation) {
	if !r.Allowed {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	hist := l.calls[k]
	for i, t := range slices.Backward(hist) {
		if t.Equal(r.at) {
			l.store(k, append(hist[:i:i], hist[i+1:]...))
			return
		}
	}
}

// store keeps hist for k, or forgets k if it is empty. The caller holds l.mu.
func (l *Limiter) store(k Key, hist []time.Time) {
	if len(hist) == 0 {
		delete(l.calls, k)
		return
	}
	l.calls[k] = hist
}

// Len returns the number of counters in use (keys with at least one call).
func (l *Limiter) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.calls)
}
