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
// from many addresses, with a much shorter longest pause, so that failures
// from others do not keep the operator out for long.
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
	maxGlobalPause     = 5 * time.Second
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

// begin starts a login attempt for addr. If addr has to wait it returns
// how long and counts nothing. Otherwise the attempt is counted at once,
// before the password is checked, so that a burst of parallel requests
// cannot make more guesses than the free ones; succeed takes it back.
func (t *loginThrottle) begin(addr netip.Addr) time.Duration {
	now := t.clock.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.forget(now)
	var d time.Duration
	if f, ok := t.perIP[addr]; ok {
		d = f.last.Add(pause(*f, freeFailuresPerIP)).Sub(now)
	}
	globalPause := min(pause(t.global, freeFailuresGlobal), maxGlobalPause)
	d = max(d, t.global.last.Add(globalPause).Sub(now))
	if d > 0 {
		return d
	}
	f, ok := t.perIP[addr]
	if !ok {
		if len(t.perIP) >= maxThrottled {
			// Under an address flood the global counter still applies.
			t.global.n++
			t.global.last = now
			return 0
		}
		f = &failures{}
		t.perIP[addr] = f
	}
	f.n++
	f.last = now
	t.global.n++
	t.global.last = now
	return 0
}

// succeed takes back the attempt of a successful login and forgets the
// earlier failures of addr.
func (t *loginThrottle) succeed(addr netip.Addr) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.perIP, addr)
	t.global.n = max(t.global.n-1, 0)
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
