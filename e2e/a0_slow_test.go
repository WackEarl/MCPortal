package e2e

import (
	"testing"
	"time"
)

// The scenarios that wait: an unlock request is valid for ten minutes, the
// cooldown after a denial lasts two and a time window one. They all call
// t.Parallel(), so that the other scenarios run while they wait; the rest of the
// test is checked when the clock has run out. A parallel test goes on only when
// the sequential tests are through, so what must start its clock late (the
// cooldown, the window) calls t.Parallel() first, and the one that is worth
// starting early (the expiry of a request, ten minutes) creates its request
// first. Each also looks half-way: a time that is too short
// (an expiry or a cooldown that ends early) shows there, not only at the end.
// E2E_FAST=1 skips them.

const (
	requestTTL     = 10 * time.Minute
	denialCooldown = 2 * time.Minute
	clockMargin    = 20 * time.Second
	cooldownMargin = 15 * time.Second
	approvalSettle = 8 * time.Second // callback or poll, then the read-back

	windowMinutes = 1 // the shortest time window a bot can ask for
)

// Scenario 3: a request that expires grants nothing. The approval that the
// operator gives afterwards, in approk, opens nothing either.
func TestA0ExpiredRequestGrantsNothing(t *testing.T) {
	if stack.fast {
		t.Skip("E2E_FAST=1")
	}
	b := newBot(t, 11)
	ap := loginApprover(t)

	first := mustLocked(t, b.echo("s03 expires"))
	created := time.Now()
	t.Parallel()
	// Half-way the request is still the same, and still waiting for an
	// approval: it must not end early.
	time.Sleep(time.Until(created.Add(requestTTL / 2)))
	if mid := mustLocked(t, b.echo("s03 expires")); mid.RequestID != first.RequestID || mid.Code != first.Code {
		t.Fatalf("after %s of %s the request is not the same any more: %+v -> %+v", requestTTL/2, requestTTL, first, mid)
	}
	if st := ap.approval(first.ApprovalURL).State; st != "pending" {
		t.Fatalf("after %s of %s approk shows the approval as %q, want pending", requestTTL/2, requestTTL, st)
	}
	t.Logf("waiting until %s for the request to expire", created.Add(requestTTL+clockMargin).Format(time.TimeOnly))
	time.Sleep(time.Until(created.Add(requestTTL + clockMargin)))
	// Counted only now: the other scenarios ran, and echoed, while this one
	// waited.
	before := getDummyStats(t)

	// The expired request is gone: the same call asks anew, with another code.
	second := mustLocked(t, b.echo("s03 expires"))
	if second.RequestID == first.RequestID || second.Code == first.Code {
		t.Fatalf("the call after the expiry still has the old request: %+v", second)
	}
	t.Logf("approk reports the old approval as %q", ap.approval(first.ApprovalURL).State)

	// An approval of the expired request, whatever approk makes of it, grants
	// nothing: the new request stays pending, the call stays locked.
	r := ap.approve(first.ApprovalURL)
	t.Logf("approving the expired request: %d %s", r.Status, r.ErrorCode())
	time.Sleep(approvalSettle)
	after := b.echo("s03 expires")
	if u, ok := after.Unlock(); after.Code() != "locked" || !ok || u.RequestID != second.RequestID {
		t.Fatalf("after the approval of the expired request: %q: %s", after.Code(), clip(after.Text, 300))
	}
	if got := getDummyStats(t); got.Echo != before.Echo {
		t.Fatalf("a call reached the server: %d -> %d", before.Echo, got.Echo)
	}
}

// Scenario 3: after the two minutes of the cooldown the bot is told about the
// denial once, and the call after that asks anew.
//
// Like TestA0WindowEnds it calls t.Parallel() first: the cooldown must not start
// before the sequential tests are through, or half of it could be over when the
// test goes on, and the half-way look would no longer be half-way.
func TestA0CooldownEnds(t *testing.T) {
	if stack.fast {
		t.Skip("E2E_FAST=1")
	}
	t.Parallel()
	b := newBot(t, 12)
	ap := loginApprover(t)

	u := mustLocked(t, b.echo("s03 cooldown"))
	if r := ap.deny(u.ApprovalURL, "s03 cooldown"); r.Status/100 != 2 {
		t.Fatalf("deny: %d %s", r.Status, clip(string(r.Body), 300))
	}
	r := waitDenied(t, b, "s03 cooldown")
	denied := time.Now()
	if r.Code() != "deny_cooldown" {
		t.Fatalf("in the cooldown: %q: %s", r.Code(), clip(r.Text, 300))
	}
	// Half-way the cooldown still holds: it must not end early.
	time.Sleep(time.Until(denied.Add(denialCooldown / 2)))
	if mid := b.echo("s03 cooldown"); mid.Code() != "deny_cooldown" {
		t.Fatalf("after %s of %s the cooldown is over: %q: %s", denialCooldown/2, denialCooldown, mid.Code(), clip(mid.Text, 300))
	}
	time.Sleep(time.Until(denied.Add(denialCooldown + cooldownMargin)))

	// The bot has had deny_cooldown for this tool, so the call after the
	// cooldown asks anew (the "denied" notice is for a bot that was not told).
	next := mustLocked(t, b.echo("s03 cooldown"))
	if next.RequestID == u.RequestID || next.Code == u.Code {
		t.Fatalf("the call after the cooldown reused the denied request: %+v", next)
	}
	if st := ap.approval(next.ApprovalURL).State; st != "pending" {
		t.Fatalf("the new request has an approval in state %q, want pending", st)
	}
}

// Scenario 1: a time window ends. The call works for as long as the window
// lasts (checked half-way) and is locked again when the minute is over. The
// window starts with the grant, which is no later than the first call that
// went through, so the end is checked a margin after that call plus a minute.
//
// Unlike the two above, this test calls t.Parallel() first: the window must not
// start before the sequential tests are through, or it would be over when the
// test goes on.
func TestA0WindowEnds(t *testing.T) {
	if stack.fast {
		t.Skip("E2E_FAST=1")
	}
	t.Parallel()
	b := newBot(t, 21)
	ap := loginApprover(t)

	r := b.requestWindow(windowMinutes, "s01 window ends")
	u, ok := r.Unlock()
	if r.IsError || !ok || u.Minutes != windowMinutes || u.ApprovalURL == "" {
		t.Fatalf("request_unlock: %s", clip(r.Text, 400))
	}
	ap.mustApprove(u.ApprovalURL)
	b.waitEcho("window opens")
	granted := time.Now() // the grant is not later than this

	time.Sleep(time.Until(granted.Add(clockMargin)))
	if r := b.echo("window half-way"); !r.isOK("window half-way") {
		t.Fatalf("%s into a window of %d minute: %s", clockMargin, windowMinutes, clip(r.Text, 300))
	}
	time.Sleep(time.Until(granted.Add(time.Duration(windowMinutes)*time.Minute + clockMargin)))
	before := getDummyStats(t)
	if r := b.echo("after the window"); r.Code() != "locked" {
		t.Fatalf("the window of %d minute is still open after %s: %s", windowMinutes, time.Duration(windowMinutes)*time.Minute+clockMargin, clip(r.Text, 300))
	}
	if got := getDummyStats(t); got.Echo != before.Echo {
		t.Fatalf("a call after the window reached the server: %d -> %d", before.Echo, got.Echo)
	}
}
