package unlock

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/store"
)

// limitEnv is a service whose server "mail" can be reconfigured after a grant,
// like a reload of the configuration.
type limitEnv struct {
	svc    *Service
	st     *store.Store
	clk    *clock.Fake
	max    atomic.Int32
	locked atomic.Bool
	ended  chan string
}

func newLimitEnv(t *testing.T) *limitEnv {
	t.Helper()
	e := &limitEnv{clk: clock.NewFake(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)), ended: make(chan string, 4)}
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "data"), e.clk)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e.st = st
	e.max.Store(60)
	e.locked.Store(true)
	e.svc = New(Options{Store: st, Clock: e.clk,
		Limits:        func(server string) (int, bool) { return int(e.max.Load()), server == "mail" && e.locked.Load() },
		OnGrantsEnded: func(_ context.Context, server string, _, _ []string) { e.ended <- server },
	})
	if _, err := e.svc.GrantInAdvance(t.Context(), "alpha", "mail", "delete_mail", 60, "cli", "cli"); err != nil {
		t.Fatalf("GrantInAdvance(60 min) = %v", err)
	}
	return e
}

func (e *limitEnv) gate(t *testing.T) error {
	t.Helper()
	return e.svc.Gate(t.Context(), Call{Bot: "alpha", Server: "mail", Tool: "delete_mail", Args: json.RawMessage(`{"id":"1"}`)})
}

// maxMinutes is read when a window is granted. A window that was granted
// before the configuration was reloaded with a lower limit, or without unlock
// settings, must not outlive the new limit.
func TestWindowFollowsAReloadedLimit(t *testing.T) {
	tests := []struct {
		name       string
		reload     func(e *limitEnv)
		after      time.Duration
		wantPassed bool
	}{
		{name: "unchanged limit, inside the window", reload: func(*limitEnv) {}, after: 59 * time.Minute, wantPassed: true},
		{name: "unchanged limit, after the window", reload: func(*limitEnv) {}, after: 61 * time.Minute},
		{name: "lowered to 30, 10 min after the grant", reload: func(e *limitEnv) { e.max.Store(30) }, after: 10 * time.Minute, wantPassed: true},
		{name: "lowered to 30, 29 min after the grant", reload: func(e *limitEnv) { e.max.Store(30) }, after: 29 * time.Minute, wantPassed: true},
		{name: "lowered to 30, 31 min after the grant", reload: func(e *limitEnv) { e.max.Store(30) }, after: 31 * time.Minute},
		{name: "raised to 240 does not extend", reload: func(e *limitEnv) { e.max.Store(240) }, after: 61 * time.Minute},
		{name: "single calls only, 1 min after the grant", reload: func(e *limitEnv) { e.max.Store(0) }, after: time.Minute},
		{name: "unlock settings removed, 1 min after the grant", reload: func(e *limitEnv) { e.locked.Store(false) }, after: time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newLimitEnv(t)
			tt.reload(e)
			e.clk.Advance(tt.after)
			err := e.gate(t)
			if passed := err == nil; passed != tt.wantPassed {
				t.Errorf("Gate(delete_mail) %v after the reload = %v, want passed %v", tt.after, err, tt.wantPassed)
			}
			if err != nil && !errors.Is(err, ErrLocked) {
				t.Errorf("Gate(delete_mail) = %v, want a locked error", err)
			}
		})
	}
}

// What the bot is told (request_unlock, list_servers) follows the same limit
// as the gate.
func TestWindowEndReportedAsLimited(t *testing.T) {
	e := newLimitEnv(t)
	start := e.clk.Now()
	e.max.Store(30)
	e.clk.Advance(5 * time.Minute)
	until, ok, err := e.svc.UnlockedUntil(t.Context(), "alpha", "mail", "delete_mail")
	if want := start.Add(30 * time.Minute); err != nil || !ok || !until.Equal(want) {
		t.Errorf("UnlockedUntil() = %v, %v, %v; want %v", until, ok, err, want)
	}
	e.max.Store(0)
	if _, ok, err := e.svc.UnlockedUntil(t.Context(), "alpha", "mail", "delete_mail"); err != nil || ok {
		t.Errorf("UnlockedUntil() after the limit dropped to 0 = %v, %v; want no window", ok, err)
	}
	minutes := 15
	st, err := e.svc.RequestUnlock(t.Context(), Ask{Bot: "alpha", Server: "mail", Minutes: &minutes})
	if !errors.Is(err, ErrNotAllowed) {
		t.Errorf("RequestUnlock() with maxMinutes 0 = %+v, %v; want ErrNotAllowed, not a grant", st, err)
	}
}

// A window covers one tool. Lowering the limit shortens the windows of every
// tool, and what the bot is told lists each tool with its limited end.
func TestWindowLimitAppliesToEveryTool(t *testing.T) {
	e := newLimitEnv(t) // alpha: delete_mail for 60 min
	start := e.clk.Now()
	if _, err := e.svc.GrantInAdvance(t.Context(), "alpha", "mail", "send_mail", 50, "cli", "cli"); err != nil {
		t.Fatal(err)
	}
	e.max.Store(30)
	e.clk.Advance(10 * time.Minute)
	want := []store.ToolWindow{
		{Tool: "delete_mail", Until: start.Add(30 * time.Minute)},
		{Tool: "send_mail", Until: start.Add(30 * time.Minute)},
	}
	got, err := e.svc.Windows(t.Context(), "alpha", "mail")
	if err != nil || !slices.EqualFunc(got, want, func(a, b store.ToolWindow) bool { return a.Tool == b.Tool && a.Until.Equal(b.Until) }) {
		t.Errorf("Windows() = %+v, %v; want %+v", got, err, want)
	}
	for _, tool := range []string{"delete_mail", "send_mail"} {
		if err := e.svc.Gate(t.Context(), Call{Bot: "alpha", Server: "mail", Tool: tool, Args: json.RawMessage(`{}`)}); err != nil {
			t.Errorf("Gate(%s) inside the lowered limit = %v, want nil", tool, err)
		}
	}
	e.clk.Advance(21 * time.Minute)
	if got, err := e.svc.Windows(t.Context(), "alpha", "mail"); err != nil || len(got) != 0 {
		t.Errorf("Windows() after the lowered limit = %+v, %v; want none", got, err)
	}
	for _, tool := range []string{"delete_mail", "send_mail"} {
		if err := e.svc.Gate(t.Context(), Call{Bot: "alpha", Server: "mail", Tool: tool, Args: json.RawMessage(`{}`)}); !errors.Is(err, ErrLocked) {
			t.Errorf("Gate(%s) after the lowered limit = %v, want locked", tool, err)
		}
	}
}

// The sweeper applies the limit to the stored windows, so that the overview
// and the audit show it and the server goes to sleep when its last window
// ended.
func TestSweeperCutsWindowsToTheLimit(t *testing.T) {
	e := newLimitEnv(t)
	if _, err := e.svc.GrantInAdvance(t.Context(), "beta", "mail", "send_mail", 50, "cli", "cli"); err != nil {
		t.Fatal(err)
	}
	e.max.Store(30)
	e.clk.Advance(5 * time.Minute)
	var wg sync.WaitGroup
	e.svc.tick(t.Context(), &wg)
	wg.Wait()
	grants, err := e.st.ListGrants(t.Context())
	if err != nil || len(grants) != 2 {
		t.Fatalf("ListGrants() = %+v, %v; want both windows, shortened", grants, err)
	}
	for _, g := range grants {
		if want := g.CreatedAt.Add(30 * time.Minute); !g.ExpiresAt.Equal(want) {
			t.Errorf("window of %s ends %v, want %v", g.Bot, g.ExpiresAt, want)
		}
	}
	e.max.Store(0)
	e.svc.tick(t.Context(), &wg)
	wg.Wait()
	if grants, err := e.st.ListGrants(t.Context()); err != nil || len(grants) != 0 {
		t.Errorf("ListGrants() after the limit dropped to 0 = %+v, %v; want none", grants, err)
	}
	select {
	case server := <-e.ended:
		if server != "mail" {
			t.Errorf("OnGrantsEnded(%q), want mail", server)
		}
	default:
		t.Error("OnGrantsEnded was not called after the last window ended")
	}
	audit, err := e.st.ListAudit(t.Context(), 20, "")
	if err != nil {
		t.Fatal(err)
	}
	var shortened, revoked bool
	for _, a := range audit {
		shortened = shortened || a.Event == "grant_shortened"
		revoked = revoked || a.Event == "grant_revoked" && a.Actor == "mcportal"
	}
	if !shortened || !revoked {
		t.Errorf("audit has grant_shortened = %v, grant_revoked by mcportal = %v; want both: %+v", shortened, revoked, audit)
	}
}
