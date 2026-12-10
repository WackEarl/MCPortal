package web

import (
	"net/netip"
	"sync"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
)

// loginThrottle slows down password guessing: after a few failures from an
// address (IPv6 per /64) every further attempt has to wait, and the pause
// doubles with each failure. A global counter does the same for attempts
// from many addresses.
type loginThrottle struct {
	clock clock.Clock

	mu     sync.Mutex
	perIP  map[netip.Addr]*failures
	global failures
}

type failures struct {
	n    int
	last time.Time
}

const (
	freeFailuresPerIP  = 3
	freeFailuresGlobal = 30
	maxLoginPause      = 15 * time.Minute
	// failureMemory is how long failures count after the last one.
	failureMemory = time.Hour
	maxThrottled  = 10000
)

func newLoginThrottle(clk clock.Clock) *loginThrottle {
	return &loginThrottle{clock: clk, perIP: map[netip.Addr]*failures{}}
}

func pause(f failures, free int) time.Duration {
	if f.n < free {
		return 0
	}
	d := time.Second << min(f.n-free, 20)
	return min(d, maxLoginPause)
}

// wait returns how long addr has to wait before the next attempt.
func (t *loginThrottle) wait(addr netip.Addr) time.Duration {
	now := t.clock.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.forget(now)
	var d time.Duration
	if f, ok := t.perIP[addr]; ok {
		d = f.last.Add(pause(*f, freeFailuresPerIP)).Sub(now)
	}
	d = max(d, t.global.last.Add(pause(t.global, freeFailuresGlobal)).Sub(now))
	return max(d, 0)
}

func (t *loginThrottle) fail(addr netip.Addr) {
	now := t.clock.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.forget(now)
	f, ok := t.perIP[addr]
	if !ok {
		if len(t.perIP) >= maxThrottled {
			// Under an address flood the global counter still applies.
			t.global.n++
			t.global.last = now
			return
		}
		f = &failures{}
		t.perIP[addr] = f
	}
	f.n++
	f.last = now
	t.global.n++
	t.global.last = now
}

func (t *loginThrottle) succeed(addr netip.Addr) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.perIP, addr)
}

// forget drops failures older than failureMemory. t.mu is held.
func (t *loginThrottle) forget(now time.Time) {
	for k, f := range t.perIP {
		if now.Sub(f.last) > failureMemory {
			delete(t.perIP, k)
		}
	}
	if now.Sub(t.global.last) > failureMemory {
		t.global = failures{}
	}
}
