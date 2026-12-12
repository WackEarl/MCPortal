package unlock

import (
	"sync"
	"time"
)

// Bounds of the early callbacks: a run's callback can arrive before the
// answer to the request that created it has been recorded. The wait is one
// request to the approval service (ApproverTimeout, 15 s), so a minute is
// ample; the cap keeps the memory fixed whatever is sent.
const (
	earlyRunTTL = time.Minute
	maxEarlyRun = 128
)

// earlyRuns remembers the IDs of runs that a callback named before any
// request had recorded them. It holds IDs only: whatever is decided is read
// back from the approval service when the run is recorded.
type earlyRuns struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

// add remembers runID at now. It first drops expired entries and, when the
// cap is still reached, the oldest one.
func (e *earlyRuns) add(runID string, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.seen == nil {
		e.seen = make(map[string]time.Time)
	}
	if _, ok := e.seen[runID]; !ok && len(e.seen) >= maxEarlyRun {
		var oldest string
		var oldestAt time.Time
		for id, at := range e.seen {
			if now.Sub(at) >= earlyRunTTL {
				delete(e.seen, id)
			} else if oldest == "" || at.Before(oldestAt) {
				oldest, oldestAt = id, at
			}
		}
		if len(e.seen) >= maxEarlyRun {
			delete(e.seen, oldest)
		}
	}
	e.seen[runID] = now
}

// take removes runID and reports whether it was remembered and had not
// expired at now. Of several takers only one gets true.
func (e *earlyRuns) take(runID string, now time.Time) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	at, ok := e.seen[runID]
	delete(e.seen, runID)
	return ok && now.Sub(at) < earlyRunTTL
}

func (e *earlyRuns) len() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.seen)
}
