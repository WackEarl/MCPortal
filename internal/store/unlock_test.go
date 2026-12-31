package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/WackEarl/mcportal/internal/clock"
)

func openFake(t *testing.T) (*Store, *clock.Fake) {
	t.Helper()
	clk := clock.NewFake(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "data"), clk)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, clk
}

func newReq(id, bot, server string, minutes int, now time.Time) UnlockRequest {
	return UnlockRequest{ID: id, Code: "ABC234", Bot: bot, Server: server, Tool: "send", ArgHash: "h", Minutes: minutes, ExpiresAt: now.Add(10 * time.Minute)}
}

func TestCreateRequestDedupPerBotAndServer(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	r1, created, err := s.CreateRequest(ctx, newReq("r1", "alpha", "mail", 30, clk.Now()))
	if err != nil || !created || r1.State != StatePending {
		t.Fatalf("CreateRequest(r1) = %+v, %v, %v", r1, created, err)
	}
	r2, created, err := s.CreateRequest(ctx, newReq("r2", "alpha", "mail", 0, clk.Now()))
	if err != nil || created || r2.ID != "r1" {
		t.Errorf("CreateRequest(r2) = %s, created %v, %v; want the open r1", r2.ID, created, err)
	}
	if _, created, err := s.CreateRequest(ctx, newReq("r3", "beta", "mail", 30, clk.Now())); err != nil || !created {
		t.Errorf("CreateRequest(other bot) created = %v, %v", created, err)
	}
	// After expiry a new request is possible; the old one is audited as expired.
	clk.Advance(10 * time.Minute)
	if r, created, err := s.CreateRequest(ctx, newReq("r4", "alpha", "mail", 30, clk.Now())); err != nil || !created || r.ID != "r4" {
		t.Errorf("CreateRequest(after expiry) = %s, %v, %v", r.ID, created, err)
	}
	old, err := s.GetRequest(ctx, "r1")
	if err != nil || old.State != StateExpired {
		t.Errorf("r1 state = %q, %v, want expired", old.State, err)
	}
}

func TestDecideIsAtomic(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	if _, _, err := s.CreateRequest(ctx, newReq("r1", "alpha", "mail", 30, clk.Now())); err != nil {
		t.Fatal(err)
	}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			_, err := s.Decide(ctx, Decision{RequestID: "r1", Grant: i%2 == 0, Duration: 30 * time.Minute, Via: "cli", Actor: "op"})
			switch {
			case err == nil:
				wins.Add(1)
			case !errors.Is(err, ErrNotPending):
				t.Errorf("Decide() error = %v", err)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Errorf("%d decisions won, want exactly 1", wins.Load())
	}
}

func TestDecideRejectsExpiredRequest(t *testing.T) {
	s, clk := openFake(t)
	if _, _, err := s.CreateRequest(t.Context(), newReq("r1", "alpha", "mail", 30, clk.Now())); err != nil {
		t.Fatal(err)
	}
	clk.Advance(10 * time.Minute)
	if _, err := s.Decide(t.Context(), Decision{RequestID: "r1", Grant: true, Duration: time.Hour, Via: "cli"}); !errors.Is(err, ErrNotPending) {
		t.Errorf("Decide(expired) error = %v, want ErrNotPending", err)
	}
}

func TestWindowGrantAndExpiry(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	if _, _, err := s.CreateRequest(ctx, newReq("r1", "alpha", "mail", 30, clk.Now())); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(ctx, Decision{RequestID: "r1", Grant: true, Duration: 30 * time.Minute, Via: "approk", Actor: "approk"}); err != nil {
		t.Fatal(err)
	}
	until, ok, err := windowUntil(ctx, s, "alpha", "mail", "send")
	if err != nil || !ok || !until.Equal(clk.Now().Add(30*time.Minute)) {
		t.Errorf("windowUntil() = %v, %v, %v", until, ok, err)
	}
	if _, ok, _ := windowUntil(ctx, s, "beta", "mail", "send"); ok {
		t.Error("grant of alpha applies to beta")
	}
	clk.Advance(30 * time.Minute)
	if _, ok, _ := windowUntil(ctx, s, "alpha", "mail", "send"); ok {
		t.Error("grant still active at its expiry")
	}
	ended, err := s.Sweep(ctx)
	if err != nil || len(ended) != 1 || ended[0] != (BotServer{"alpha", "mail"}) {
		t.Errorf("Sweep() = %v, %v, want alpha on mail", ended, err)
	}
	if ended, _ := s.Sweep(ctx); len(ended) != 0 {
		t.Errorf("second Sweep() = %v, want none", ended)
	}
}

func TestHasOnceUsesNothingUp(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	if _, _, err := s.CreateRequest(ctx, newReq("r1", "alpha", "mail", 0, clk.Now())); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.HasOnce(ctx, "alpha", "mail", "send", "h"); err != nil || ok {
		t.Errorf("HasOnce() before the grant = %v, %v, want false", ok, err)
	}
	if _, err := s.Decide(ctx, Decision{RequestID: "r1", Grant: true, Duration: 10 * time.Minute, Via: "cli"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ bot, server, tool, hash string }{
		{"beta", "mail", "send", "h"}, {"alpha", "other", "send", "h"}, {"alpha", "mail", "other", "h"}, {"alpha", "mail", "send", "other-hash"},
	} {
		if ok, err := s.HasOnce(ctx, tc.bot, tc.server, tc.tool, tc.hash); err != nil || ok {
			t.Errorf("HasOnce(%+v) = %v, %v, want false", tc, ok, err)
		}
	}
	for range 3 {
		if ok, err := s.HasOnce(ctx, "alpha", "mail", "send", "h"); err != nil || !ok {
			t.Fatalf("HasOnce() = %v, %v, want true every time", ok, err)
		}
	}
	if ok, _ := s.ConsumeOnce(ctx, "alpha", "mail", "send", "h"); !ok {
		t.Error("ConsumeOnce() after HasOnce = false, want the grant")
	}
	if ok, _ := s.HasOnce(ctx, "alpha", "mail", "send", "h"); ok {
		t.Error("HasOnce() after ConsumeOnce = true")
	}
}

// A grant that ran out is not found by HasOnce nor by ConsumeOnce, to the
// millisecond.
func TestOnceGrantEndsAtItsExpiry(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	if _, _, err := s.CreateRequest(ctx, newReq("r1", "alpha", "mail", 0, clk.Now())); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(ctx, Decision{RequestID: "r1", Grant: true, Duration: 10 * time.Minute, Via: "cli"}); err != nil {
		t.Fatal(err)
	}
	clk.Advance(10*time.Minute - time.Millisecond)
	if ok, err := s.HasOnce(ctx, "alpha", "mail", "send", "h"); err != nil || !ok {
		t.Fatalf("HasOnce() just before the expiry = %v, %v, want true", ok, err)
	}
	clk.Advance(time.Millisecond)
	if ok, err := s.HasOnce(ctx, "alpha", "mail", "send", "h"); err != nil || ok {
		t.Errorf("HasOnce() at the expiry = %v, %v, want false", ok, err)
	}
	if ok, err := s.ConsumeOnce(ctx, "alpha", "mail", "send", "h"); err != nil || ok {
		t.Errorf("ConsumeOnce() at the expiry = %v, %v, want false", ok, err)
	}
}

func TestConsumeOnceExactlyOnce(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	if _, _, err := s.CreateRequest(ctx, newReq("r1", "alpha", "mail", 0, clk.Now())); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(ctx, Decision{RequestID: "r1", Grant: true, Duration: 10 * time.Minute, Via: "cli"}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.ConsumeOnce(ctx, "alpha", "mail", "send", "other-hash"); ok {
		t.Error("ConsumeOnce(other argument hash) = true")
	}
	if ok, _ := s.ConsumeOnce(ctx, "alpha", "mail", "other", "h"); ok {
		t.Error("ConsumeOnce(other tool) = true")
	}
	if ok, _ := s.ConsumeOnce(ctx, "beta", "mail", "send", "h"); ok {
		t.Error("ConsumeOnce(other bot) = true")
	}
	var used atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			ok, err := s.ConsumeOnce(ctx, "alpha", "mail", "send", "h")
			if err != nil {
				t.Errorf("ConsumeOnce() error = %v", err)
			}
			if ok {
				used.Add(1)
			}
		})
	}
	wg.Wait()
	if used.Load() != 1 {
		t.Errorf("grant used %d times, want 1", used.Load())
	}
	if _, ok, _ := windowUntil(ctx, s, "alpha", "mail", "send"); ok {
		t.Error("single-call grant counts as a time window")
	}
}

func TestRevokeDenialAndDeliveries(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	if _, err := s.GrantWindow(ctx, "g1", "alpha", "mail", "send", time.Hour, "cli", "op"); err != nil {
		t.Fatal(err)
	}
	if holders, _ := s.GrantHolders(ctx, "mail"); len(holders) == 0 {
		t.Error("GrantHolders() is empty after GrantWindow")
	}
	if n, err := s.RevokeGrants(ctx, "alpha", "mail", "alpha"); err != nil || n != 1 {
		t.Errorf("RevokeGrants() = %d, %v, want 1", n, err)
	}
	if _, _, err := s.CreateRequest(ctx, newReq("r1", "alpha", "mail", 5, clk.Now())); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(ctx, Decision{RequestID: "r1", Via: "cli"}); err != nil {
		t.Fatal(err)
	}
	if at, ok, err := s.LastDenial(ctx, "alpha", "mail"); err != nil || !ok || !at.Equal(clk.Now()) {
		t.Errorf("LastDenial() = %v, %v, %v", at, ok, err)
	}
	if known, _ := s.DeliveryKnown(ctx, "d1"); known {
		t.Error("unknown delivery reported as known")
	}
	if _, ok, err := s.LastDelivery(ctx); err != nil || ok {
		t.Errorf("LastDelivery() without deliveries = %v, %v", ok, err)
	}
	if err := s.RecordDelivery(ctx, "d1"); err != nil {
		t.Fatal(err)
	}
	if at, ok, err := s.LastDelivery(ctx); err != nil || !ok || !at.Equal(clk.Now()) {
		t.Errorf("LastDelivery() = %v, %v, %v; want the time of d1", at, ok, err)
	}
	clk.Advance(time.Hour)
	if err := s.RecordDelivery(ctx, "d2"); err != nil {
		t.Fatal(err)
	}
	if at, _, _ := s.LastDelivery(ctx); !at.Equal(clk.Now()) {
		t.Errorf("LastDelivery() = %v, want the newest delivery %v", at, clk.Now())
	}
	clk.Advance(-time.Hour)
	if known, _ := s.DeliveryKnown(ctx, "d1"); !known {
		t.Error("recorded delivery not known")
	}
	clk.Advance(25 * time.Hour)
	if _, err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if known, _ := s.DeliveryKnown(ctx, "d1"); known {
		t.Error("delivery older than 24 h not swept")
	}
	entries, err := s.ListAudit(ctx, 10, "")
	if err != nil || len(entries) < 4 {
		t.Fatalf("ListAudit() = %d entries, %v", len(entries), err)
	}
	var events []string
	for _, e := range entries {
		events = append(events, e.Event)
	}
	if got := fmt.Sprint(events); got != "[denied request_created grant_revoked granted_via_cli]" {
		t.Errorf("audit events (newest first) = %s", got)
	}
	if other, err := s.ListAudit(ctx, 10, "beta"); err != nil || len(other) != 0 {
		t.Errorf("ListAudit(beta) = %v, %v, want none", other, err)
	}
}

func TestRevokeClientEndsItsGrantsAndRequests(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	for _, bot := range []string{"alpha", "beta"} {
		if err := s.CreateClient(ctx, bot, "hash-"+bot, "mcp_"+bot, "test"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.GrantWindow(ctx, "g-alpha", "alpha", "mail", "send", time.Hour, "cli", "op"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GrantWindow(ctx, "g-beta", "beta", "mail", "send", time.Hour, "cli", "op"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateRequest(ctx, newReq("r-alpha", "alpha", "files", 30, clk.Now())); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeClient(ctx, "alpha", "op"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := windowUntil(ctx, s, "alpha", "mail", "send"); ok {
		t.Error("revoked bot keeps its grant")
	}
	if _, ok, _ := windowUntil(ctx, s, "beta", "mail", "send"); !ok {
		t.Error("revoking alpha ended beta's grant")
	}
	if r, err := s.GetRequest(ctx, "r-alpha"); err != nil || r.State == StatePending {
		t.Errorf("request of the revoked bot = %+v, %v; want it ended", r, err)
	}
	// A new bot of the same name must not inherit anything.
	if err := s.CreateClient(ctx, "alpha", "hash-new", "mcp_new", "op"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := windowUntil(ctx, s, "alpha", "mail", "send"); ok {
		t.Error("re-created bot inherited a grant")
	}
}

// Two submissions of one request (the bot's call and the sweeper's retry)
// must not replace the run that was recorded first.
func TestSetRunKeepsTheFirstRun(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	if _, _, err := s.CreateRequest(ctx, newReq("r1", "alpha", "mail", 30, clk.Now())); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRun(ctx, "r1", "run-1", "https://approve.example/1"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRun(ctx, "r1", "run-2", "https://approve.example/2"); err != nil {
		t.Fatal(err)
	}
	r, err := s.GetRequest(ctx, "r1")
	if err != nil || r.RunID != "run-1" || r.ApprovalURL != "https://approve.example/1" {
		t.Errorf("request = run %q url %q, %v; want the first run kept", r.RunID, r.ApprovalURL, err)
	}
}

// Requests that MCPortal ends itself are handed out for a cancel at the
// approval service until it is recorded; the service's own decisions never.
func TestListCancelable(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	for _, id := range []string{"expired", "denied", "granted", "approk-ended", "approk-denied", "swept", "no-run", "revoked"} {
		bot := "bot-" + id
		if _, _, err := s.CreateRequest(ctx, newReq("r-"+id, bot, "mail", 30, clk.Now())); err != nil {
			t.Fatal(err)
		}
		if id != "no-run" {
			if err := s.SetRun(ctx, "r-"+id, "run-"+id, ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := s.Decide(ctx, Decision{RequestID: "r-denied", Via: "password", Actor: "op"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(ctx, Decision{RequestID: "r-granted", Grant: true, Duration: time.Hour, Via: "cli", Actor: "op"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(ctx, Decision{RequestID: "r-approk-denied", Via: "approk", Actor: "approk"}); err != nil {
		t.Fatal(err)
	}
	if err := s.EndRequest(ctx, "r-approk-ended", "approk", "run expired"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateClient(ctx, "bot-revoked", "h", "p", "op"); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeClient(ctx, "bot-revoked", "op"); err != nil {
		t.Fatal(err)
	}
	clk.Advance(11 * time.Minute)
	if _, err := s.Sweep(ctx); err != nil { // expires the rest that is still pending
		t.Fatal(err)
	}

	got, err := s.ListCancelable(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range got {
		ids = append(ids, r.ID)
	}
	slices.Sort(ids)
	want := []string{"r-denied", "r-expired", "r-granted", "r-revoked", "r-swept"}
	if diff := cmp.Diff(want, ids); diff != "" {
		t.Errorf("ListCancelable() (-want +got):\n%s", diff)
	}
	for _, r := range got {
		if err := s.MarkCancelDone(ctx, r.ID); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := s.ListCancelable(ctx, 50); err != nil || len(got) != 0 {
		t.Errorf("ListCancelable() after MarkCancelDone = %v, %v; want none", got, err)
	}
}

// The observer hears about every way a grant starts and ends, after the
// change is committed, and about nothing else.
func TestGrantObserver(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	var got []GrantEvent
	var stateSeen []int
	s.SetGrantObserver(func(e GrantEvent) {
		// Committed already: the grants table shows the new state.
		g, _ := s.ListGrants(ctx)
		stateSeen = append(stateSeen, len(g))
		got = append(got, e)
	})
	expires := func(d time.Duration) time.Time { return clk.Now().Add(d) }

	// A single-call request granted via approk, a window granted by hand.
	if _, _, err := s.CreateRequest(ctx, newReq("r-once", "alpha", "mail", 0, clk.Now())); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(ctx, Decision{RequestID: "r-once", Grant: true, Duration: 10 * time.Minute, Via: "approk", Actor: "approk"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GrantWindow(ctx, "g-1", "beta", "mail", "send", time.Hour, "cli", "op"); err != nil {
		t.Fatal(err)
	}
	// A denial and a repeated decision are no grants.
	if _, _, err := s.CreateRequest(ctx, newReq("r-deny", "gamma", "mail", 30, clk.Now())); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(ctx, Decision{RequestID: "r-deny", Via: "cli", Actor: "op"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(ctx, Decision{RequestID: "r-deny", Grant: true, Duration: time.Hour, Via: "cli", Actor: "op"}); !errors.Is(err, ErrNotPending) {
		t.Fatalf("second Decide() = %v, want ErrNotPending", err)
	}
	want := []GrantEvent{
		{Change: GrantGranted, Kind: KindOnce, Bot: "alpha", Server: "mail", Tool: "send", Via: "approk", RequestID: "r-once", ExpiresAt: expires(10 * time.Minute)},
		{Change: GrantGranted, Kind: KindWindow, Bot: "beta", Server: "mail", Tool: "send", Via: "cli", ExpiresAt: expires(time.Hour)},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("events after granting (-want +got):\n%s", diff)
	}
	if !slices.Equal(stateSeen, []int{1, 2}) {
		t.Errorf("grants visible to the observer = %v, want [1 2]: it must run after the commit", stateSeen)
	}

	// Expiry.
	got = nil
	clk.Advance(11 * time.Minute)
	if _, err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Change != GrantExpired || got[0].Kind != KindOnce || got[0].Bot != "alpha" || got[0].Tool != "send" {
		t.Errorf("events after the sweep = %+v, want the expired single-call grant", got)
	}
	got = nil
	if _, err := s.Sweep(ctx); err != nil || len(got) != 0 {
		t.Errorf("second sweep: %v, events %+v; want none", err, got)
	}

	// Revocation by the operator, by lock, and by revoking the token.
	got = nil
	if n, err := s.RevokeGrants(ctx, "beta", "mail", "operator"); err != nil || n != 1 {
		t.Fatalf("RevokeGrants() = %d, %v", n, err)
	}
	if len(got) != 1 || got[0].Change != GrantRevoked || got[0].Actor != "operator" || got[0].Bot != "beta" {
		t.Errorf("events after RevokeGrants = %+v", got)
	}
	got = nil
	if n, err := s.RevokeGrants(ctx, "beta", "mail", "operator"); err != nil || n != 0 || len(got) != 0 {
		t.Errorf("revoking nothing: %d, %v, events %+v; want none", n, err, got)
	}
	if err := s.CreateClient(ctx, "delta", "hash-d", "mcp_d", "op"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GrantWindow(ctx, "g-2", "delta", "files", "send", time.Hour, "cli", "op"); err != nil {
		t.Fatal(err)
	}
	got = nil
	if err := s.RevokeClient(ctx, "delta", "op"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Change != GrantRevoked || got[0].Bot != "delta" || got[0].Server != "files" {
		t.Errorf("events after RevokeClient = %+v", got)
	}

	// Without an observer nothing breaks.
	s.SetGrantObserver(nil)
	if _, err := s.GrantWindow(ctx, "g-3", "beta", "mail", "send", time.Hour, "cli", "op"); err != nil {
		t.Fatal(err)
	}
}

// Every grant, and the audit entry of its decision, names the tool the request
// named; a time window is not bound to the server alone.
func TestGrantsAreBoundToTheRequestsTool(t *testing.T) {
	for _, tc := range []struct {
		name     string
		minutes  int
		window   bool
		wantKind string
	}{
		{"time window", 30, false, KindWindow},
		{"single call", 0, false, KindOnce},
		{"single call turned into a window", 0, true, KindWindow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, clk := openFake(t)
			ctx := t.Context()
			if _, _, err := s.CreateRequest(ctx, newReq("r1", "alpha", "mail", tc.minutes, clk.Now())); err != nil {
				t.Fatal(err)
			}
			var events []GrantEvent
			s.SetGrantObserver(func(e GrantEvent) { events = append(events, e) })
			if _, err := s.Decide(ctx, Decision{RequestID: "r1", Grant: true, Duration: 30 * time.Minute, Via: "cli", Actor: "op", Window: tc.window, Detail: "minutes=30"}); err != nil {
				t.Fatal(err)
			}
			grants, err := s.ListGrants(ctx)
			if err != nil || len(grants) != 1 || grants[0].Kind != tc.wantKind || grants[0].Tool != "send" {
				t.Errorf("ListGrants() = %+v, %v, want one %s grant for send", grants, err, tc.wantKind)
			}
			if len(events) != 1 || events[0].Kind != tc.wantKind || events[0].Tool != "send" {
				t.Errorf("grant events = %+v, want one %s event with the tool send", events, tc.wantKind)
			}
			entries, err := s.ListAudit(ctx, 10, "alpha")
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if e.Event == "granted_via_cli" {
					if e.Tool != "send" || e.Detail != "minutes=30" {
						t.Errorf("audit entry = %+v, want the tool send and the detail minutes=30", e)
					}
					return
				}
			}
			t.Error("no granted_via_cli audit entry")
		})
	}
}

func TestGrantInAdvanceAuditNamesTheTool(t *testing.T) {
	s, _ := openFake(t)
	ctx := t.Context()
	if _, err := s.GrantWindow(ctx, "g1", "alpha", "mail", "send", 10*time.Minute, "cli", "op"); err != nil {
		t.Fatal(err)
	}
	entries, err := s.ListAudit(ctx, 10, "alpha")
	if err != nil || len(entries) != 1 {
		t.Fatalf("ListAudit() = %v, %v", entries, err)
	}
	if entries[0].Tool != "send" || entries[0].Detail != "minutes=10" {
		t.Errorf("audit entry = %+v, want the tool send and the detail minutes=10", entries[0])
	}
}

// A time window belongs to one tool: another tool, another server and
// another bot find nothing.
func TestWindowIsBoundToBotServerAndTool(t *testing.T) {
	s, _ := openFake(t)
	ctx := t.Context()
	if _, err := s.GrantWindow(ctx, "g1", "alpha", "mail", "send", time.Hour, "cli", "op"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		bot, server, tool string
		want              bool
	}{
		{"alpha", "mail", "send", true},
		{"alpha", "mail", "delete", false},
		{"alpha", "files", "send", false},
		{"beta", "mail", "send", false},
	} {
		if _, ok, err := windowUntil(ctx, s, tc.bot, tc.server, tc.tool); err != nil || ok != tc.want {
			t.Errorf("windowUntil(%q, %q, %q) = %v, %v, want %v", tc.bot, tc.server, tc.tool, ok, err, tc.want)
		}
	}
	if _, err := s.GrantWindow(ctx, "g2", "alpha", "mail", "delete", time.Hour, "cli", "op"); err != nil {
		t.Fatal(err)
	}
	if got := grantedTools(t, s, "alpha"); !slices.Equal(got, []string{"delete", "send"}) {
		t.Errorf("tools with a window = %v, want delete and send", got)
	}
	if got := grantedTools(t, s, "beta"); len(got) != 0 {
		t.Errorf("tools with a window of beta = %v, want none", got)
	}
}

// A window can only be created for a tool; a request for minutes that names
// none stays pending when it is approved.
func TestWindowNeedsATool(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	if _, err := s.GrantWindow(ctx, "g1", "alpha", "mail", "", time.Hour, "cli", "op"); !errors.Is(err, ErrToolRequired) {
		t.Errorf("GrantWindow(no tool) = %v, want ErrToolRequired", err)
	}
	req := newReq("r1", "alpha", "mail", 30, clk.Now())
	req.Tool = ""
	if _, _, err := s.CreateRequest(ctx, req); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(ctx, Decision{RequestID: "r1", Grant: true, Duration: time.Hour, Via: "cli", Actor: "op"}); !errors.Is(err, ErrToolRequired) {
		t.Errorf("Decide(window without tool) = %v, want ErrToolRequired", err)
	}
	if got, err := s.GetRequest(ctx, "r1"); err != nil || got.State != StatePending {
		t.Errorf("request after the refused grant = %+v, %v, want it still pending", got, err)
	}
	if grants, err := s.ListGrants(ctx); err != nil || len(grants) != 0 {
		t.Errorf("ListGrants() = %+v, %v, want none", grants, err)
	}
	// A denial needs no tool.
	if _, err := s.Decide(ctx, Decision{RequestID: "r1", Via: "cli", Actor: "op"}); err != nil {
		t.Errorf("Decide(deny) = %v", err)
	}
}

// The reason of a request is stored with it and read back as it was written.
func TestRequestKeepsItsReason(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	req := newReq("r1", "alpha", "mail", 30, clk.Now())
	req.Reason = `send the "weekly" report <b>é</b>`
	if _, created, err := s.CreateRequest(ctx, req); err != nil || !created {
		t.Fatalf("CreateRequest() = %v, %v", created, err)
	}
	got, err := s.GetRequest(ctx, "r1")
	if err != nil || got.Reason != req.Reason {
		t.Errorf("GetRequest() = %q, %v, want the reason %q", got.Reason, err, req.Reason)
	}
	// A second request of the bot for the server returns the open one with its
	// reason, whatever the new one says.
	other := newReq("r2", "alpha", "mail", 30, clk.Now())
	other.Reason = "other"
	if r, created, err := s.CreateRequest(ctx, other); err != nil || created || r.Reason != req.Reason {
		t.Errorf("CreateRequest(second) = %q, %v, %v, want the open request with its reason", r.Reason, created, err)
	}
	// A request without one has none.
	if _, _, err := s.CreateRequest(ctx, newReq("r3", "beta", "mail", 30, clk.Now())); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetRequest(ctx, "r3"); err != nil || got.Reason != "" {
		t.Errorf("GetRequest(r3) = %q, %v, want no reason", got.Reason, err)
	}
}

// Sweep and ClampWindows name each bot and server once, however many grants
// of the pair ended.
func TestSweepAndClampReportEachPairOnce(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	grant := func(id, bot, tool string, d time.Duration) {
		t.Helper()
		if _, err := s.GrantWindow(ctx, id, bot, "mail", tool, d, "cli", "cli"); err != nil {
			t.Fatal(err)
		}
	}
	grant("g1", "alpha", "send", time.Minute)
	grant("g2", "alpha", "delete", time.Minute)
	clk.Advance(2 * time.Minute)
	if got, err := s.Sweep(ctx); err != nil || !slices.Equal(got, []BotServer{{"alpha", "mail"}}) {
		t.Errorf("Sweep() = %v, %v, want alpha on mail once", got, err)
	}
	grant("g3", "beta", "send", time.Hour)
	grant("g4", "beta", "delete", time.Hour)
	clk.Advance(10 * time.Minute)
	got, shortened, err := s.ClampWindows(ctx, "mail", 5*time.Minute)
	if err != nil || shortened != 0 || !slices.Equal(got, []BotServer{{"beta", "mail"}}) {
		t.Errorf("ClampWindows() = %v, %d, %v, want beta on mail once", got, shortened, err)
	}
}

// windowUntil returns the end of the bot's active time window for tool.
func windowUntil(ctx context.Context, s *Store, bot, server, tool string) (time.Time, bool, error) {
	grants, err := s.ActiveWindows(ctx, bot, server, tool)
	if err != nil || len(grants) == 0 {
		return time.Time{}, false, err
	}
	return grants[len(grants)-1].ExpiresAt, true, nil // sorted by their end
}
