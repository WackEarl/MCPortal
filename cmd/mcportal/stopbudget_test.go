package main

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// The budget starts with the signal, all steps share it, and a step that never
// ends does not hold the ones after it.
func TestShutdownBudgetIsShared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		logs := &lockedBuffer{}
		b, release := newStopBudget(ctx, slog.New(slog.NewTextHandler(logs, nil)))
		defer release()
		time.Sleep(time.Hour) // running normally costs nothing
		cancel()
		start := time.Now()
		synctest.Wait()
		time.Sleep(3 * time.Second)
		if got := b.atMost(5 * time.Second); got != 4500*time.Millisecond {
			t.Errorf("atMost(5s) after 3 s = %v, want the remaining 4.5s", got)
		}
		if got := b.atMost(time.Second); got != time.Second {
			t.Errorf("atMost(1s) after 3 s = %v, want 1s", got)
		}
		never := make(chan struct{})
		defer close(never)
		b.wait("stuck", func() { <-never })
		if d := time.Since(start); d != stopTimeout {
			t.Errorf("a stuck step ended after %v, want %v", d, stopTimeout)
		}
		b.wait("quick", func() {})
		if d := time.Since(start); d != stopTimeout {
			t.Errorf("a quick step after it ended after %v, want at once", d)
		}
		if got := logs.String(); !strings.Contains(got, "part=stuck") || strings.Contains(got, "part=quick") {
			t.Errorf("log = %q, want a warning about the stuck step only", got)
		}
	})
}
