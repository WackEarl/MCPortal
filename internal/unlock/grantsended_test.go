package unlock

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/store"
)

type endedCall struct {
	server         string
	ended, holders []string
}

type endedEnv struct {
	svc   *Service
	st    *store.Store
	clk   *clock.Fake
	max   atomic.Int32
	logs  bytes.Buffer
	calls []endedCall
	mu    sync.Mutex
}

func newEndedEnv(t *testing.T) *endedEnv {
	t.Helper()
	e := &endedEnv{clk: clock.NewFake(time.Unix(1_700_000_000, 0))}
	st, err := store.Open(t.Context(), t.TempDir(), e.clk)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e.st = st
	e.max.Store(60)
	e.svc = New(Options{Store: st, Clock: e.clk, Logger: slog.New(slog.NewTextHandler(&e.logs, nil)),
		Limits: func(string) (int, bool) { return int(e.max.Load()), true },
		OnGrantsEnded: func(_ context.Context, server string, ended, holders []string) {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.calls = append(e.calls, endedCall{server, ended, holders})
		},
	})
	return e
}

func (e *endedEnv) grant(t *testing.T, id, bot, server, tool string, d time.Duration) {
	t.Helper()
	if _, err := e.st.GrantWindow(t.Context(), id, bot, server, tool, d, "cli", "cli"); err != nil {
		t.Fatal(err)
	}
}

func (e *endedEnv) tick(t *testing.T) []endedCall {
	t.Helper()
	var wg sync.WaitGroup
	e.svc.tick(t.Context(), &wg)
	wg.Wait()
	e.mu.Lock()
	defer e.mu.Unlock()
	calls := e.calls
	e.calls = nil
	return calls
}

func equalCalls(a, b []endedCall) bool {
	return slices.EqualFunc(a, b, func(a, b endedCall) bool {
		return a.server == b.server && slices.Equal(a.ended, b.ended) && slices.Equal(a.holders, b.holders)
	})
}

func TestGrantsEndedByExpiry(t *testing.T) {
	e := newEndedEnv(t)
	e.grant(t, "g1", "alpha", "mail", "send", time.Minute)
	e.grant(t, "g2", "beta", "mail", "send", time.Hour)
	e.grant(t, "g3", "alpha", "web", "send", time.Minute)
	e.clk.Advance(2 * time.Minute)
	want := []endedCall{{"mail", []string{"alpha"}, []string{"beta"}}, {"web", []string{"alpha"}, nil}}
	if got := e.tick(t); !equalCalls(got, want) {
		t.Errorf("calls = %v, want %v", got, want)
	}
	if got := e.tick(t); len(got) != 0 {
		t.Errorf("calls of the next tick = %v, want none", got)
	}
}

// One call per server and tick, with the bots of expired and of cut windows.
func TestGrantsEndedByExpiryAndLoweredLimit(t *testing.T) {
	e := newEndedEnv(t)
	e.grant(t, "g1", "alpha", "mail", "send", time.Minute)
	e.grant(t, "g2", "beta", "mail", "send", time.Hour)
	e.clk.Advance(10 * time.Minute)
	e.max.Store(5)
	want := []endedCall{{"mail", []string{"alpha", "beta"}, nil}}
	if got := e.tick(t); !equalCalls(got, want) {
		t.Errorf("calls = %v, want %v", got, want)
	}
}

func TestGrantsEndedWithoutCallWhenGrantsCannotBeRead(t *testing.T) {
	e := newEndedEnv(t)
	if err := e.st.Close(); err != nil {
		t.Fatal(err)
	}
	e.svc.grantsEnded(t.Context(), []store.BotServer{{Bot: "alpha", Server: "mail"}})
	if len(e.calls) != 0 {
		t.Errorf("calls = %v, want none", e.calls)
	}
	if !strings.Contains(e.logs.String(), "reading the grants of a server after an unlock ended failed") {
		t.Errorf("no error logged: %s", e.logs.String())
	}
}
