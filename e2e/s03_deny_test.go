package e2e

import (
	"net/http"
	"testing"
	"time"
)

// Scenario 3: a denial ends the request and starts a cooldown for the bot and
// the server; the expiry of a request grants nothing (a0_slow_test.go).

func pendingApprovals(t *testing.T, ap *apiClient) int {
	t.Helper()
	j := ap.must(http.MethodGet, "/api/v1/approvals", nil).JSON()
	list, _ := j["approvals"].([]any)
	return len(list)
}

// waitDenied calls echo until the answer is no longer "locked" and returns it.
func waitDenied(t *testing.T, b *bot, text string) toolResult {
	t.Helper()
	var last toolResult
	waitFor(t, "the denial to reach MCPortal", 30*time.Second, func() bool {
		last = b.echo(text)
		return last.Code() != "locked"
	})
	return last
}

func TestS03DenyStartsTheCooldown(t *testing.T) {
	b, other := newBot(t, 9), newBot(t, 10)
	ap := loginApprover(t)
	before := getDummyStats(t)

	u := mustLocked(t, b.echo("s03 denied"))
	if r := ap.deny(u.ApprovalURL, "s03: not today"); r.Status/100 != 2 {
		t.Fatalf("deny: %d %s", r.Status, clip(string(r.Body), 300))
	}

	r := waitDenied(t, b, "s03 denied")
	if r.Code() != "deny_cooldown" {
		t.Fatalf("after the denial: %q: %s; want deny_cooldown", r.Code(), clip(r.Text, 300))
	}
	if _, ok := r.Unlock(); ok {
		t.Fatal("a call in the cooldown created an unlock request")
	}

	// The cooldown holds for any call to the server, with other arguments and
	// for a window too, and it asks approk for nothing.
	pending := pendingApprovals(t, ap)
	if r := b.echo("s03 other arguments"); r.Code() != "deny_cooldown" {
		t.Fatalf("other arguments in the cooldown: %q: %s", r.Code(), clip(r.Text, 300))
	}
	if r := b.requestWindow(5, ""); r.Code() != "deny_cooldown" {
		t.Fatalf("a window in the cooldown: %q: %s", r.Code(), clip(r.Text, 300))
	}
	if n := pendingApprovals(t, ap); n != pending {
		t.Fatalf("approvals pending in approk: %d -> %d; the cooldown must not ask approk", pending, n)
	}

	// Another bot is not affected.
	mustLocked(t, other.echo("s03 denied"))
	if got := getDummyStats(t); got.Echo != before.Echo {
		t.Fatalf("a denied call reached the server: %d -> %d", before.Echo, got.Echo)
	}
}
