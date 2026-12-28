package main

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

const (
	// stopTimeout is how long the whole shutdown may take, from the signal
	// until the process ends. SPEC 4.3 promises 8 s, and a container runtime
	// sends SIGKILL after 10 s by default, which would end the process with
	// exit code 137.
	stopTimeout = 7500 * time.Millisecond
	// stopMoment is what a step of the shutdown gets when the time is up:
	// enough for a step that has nothing left to do.
	stopMoment = 50 * time.Millisecond
)

// stopBudget is the deadline that all steps of the shutdown share.
type stopBudget struct {
	log      *slog.Logger
	deadline func() time.Time // fixed by the first call
}

// newStopBudget returns a budget that starts when ctx (the signal context) is
// done, or earlier with the first step of a shutdown that has another cause.
// The caller calls release when it returns.
func newStopBudget(ctx context.Context, log *slog.Logger) (b *stopBudget, release func() bool) {
	b = &stopBudget{log: log, deadline: sync.OnceValue(func() time.Time { return time.Now().Add(stopTimeout) })}
	return b, context.AfterFunc(ctx, func() { b.deadline() })
}

// atMost returns the time a step may take: d, or what is left of the budget.
func (b *stopBudget) atMost(d time.Duration) time.Duration {
	return max(stopMoment, min(d, time.Until(b.deadline())))
}

// wait runs f, which waits for a part of MCPortal to end, and returns when f
// has returned or the budget is used up. The process ends soon after, so what
// is still running then ends with it.
func (b *stopBudget) wait(part string, f func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	t := time.NewTimer(b.atMost(stopTimeout))
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		b.log.Warn("not waiting any longer for a part to stop", "part", part)
	}
}
