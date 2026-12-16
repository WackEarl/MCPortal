package e2e

import (
	"testing"
	"time"
)

// The scenarios that wait: an unlock request is valid for ten minutes and the
// cooldown after a denial lasts two. Each starts early (it creates its request
// here, in the first test of the package), then calls t.Parallel(), so that the
// other scenarios run while it waits; the rest of the test is checked when
// the clock has run out. E2E_FAST=1 skips them.

const (
	requestTTL     = 10 * time.Minute
	denialCooldown = 2 * time.Minute
	clockMargin    = 20 * time.Second
	cooldownMargin = 15 * time.Second
	approvalSettle = 8 * time.Second // callback or poll, then the read-back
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
func TestA0CooldownEnds(t *testing.T) {
	if stack.fast {
		t.Skip("E2E_FAST=1")
	}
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
	t.Parallel()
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
