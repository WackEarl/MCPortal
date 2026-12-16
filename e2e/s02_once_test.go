package e2e

import (
	"testing"
	"time"
)

// Scenario 2: the grant of a single call is for exactly one call.

// The approved call runs once; the same call again is locked and asks anew.
func TestS02OnceGrantIsUsedOnce(t *testing.T) {
	b := newBot(t, 4)
	ap := loginApprover(t)
	before := getDummyStats(t)

	first := mustLocked(t, b.echo("s02 once"))
	ap.mustApprove(first.ApprovalURL)
	if r := b.waitEcho("s02 once"); !r.isOK("s02 once") {
		t.Fatalf("the approved call: %s", clip(r.Text, 300))
	}

	again := mustLocked(t, b.echo("s02 once"))
	if again.RequestID == first.RequestID || again.Code == first.Code {
		t.Fatalf("the second call reused the request of the first: %+v", again)
	}
	if st := ap.approval(again.ApprovalURL).State; st != "pending" {
		t.Fatalf("the second call has an approval in state %q, want a new pending one", st)
	}
	if got := getDummyStats(t); got.Echo != before.Echo+1 {
		t.Fatalf("echo calls %d -> %d, want exactly one", before.Echo, got.Echo)
	}
}

// Bot B cannot use the grant that was approved for bot A, with the very same
// call; B gets a request of its own, and A's grant is still there.
func TestS02OnceGrantIsBoundToTheBot(t *testing.T) {
	a, b := newBot(t, 5), newBot(t, 6)
	ap := loginApprover(t)
	before := getDummyStats(t)

	ua := mustLocked(t, a.echo("s02 bound"))
	ub := mustLocked(t, b.echo("s02 bound"))
	if ua.RequestID == ub.RequestID || ua.ApprovalURL == ub.ApprovalURL {
		t.Fatalf("two bots share one request: %+v %+v", ua, ub)
	}
	ap.mustApprove(ua.ApprovalURL)
	a.waitEcho("s02 bound") // A's grant works...

	// ...and B, asking again with the same call, is still locked: with its own
	// pending request, which approk has not decided.
	again := mustLocked(t, b.echo("s02 bound"))
	if again.RequestID != ub.RequestID {
		t.Fatalf("B's request changed: %s -> %s", ub.RequestID, again.RequestID)
	}
	if st := ap.approval(ub.ApprovalURL).State; st != "pending" {
		t.Fatalf("B's approval is %q, want pending", st)
	}
	if got := getDummyStats(t); got.Echo != before.Echo+1 {
		t.Fatalf("echo calls %d -> %d, want exactly one (A's)", before.Echo, got.Echo)
	}

	// The other way round: what is approved for B opens nothing for A.
	ap.mustApprove(ub.ApprovalURL)
	b.waitEcho("s02 bound")
}

// The grant belongs to the arguments that the approver saw. A call with other
// arguments is locked and asks for itself; the approved one still runs.
func TestS02OnceGrantIsBoundToTheArguments(t *testing.T) {
	b := newBot(t, 7)
	ap := loginApprover(t)
	before := getDummyStats(t)

	u := mustLocked(t, b.echo("s02 approved text"))
	ap.mustApprove(u.ApprovalURL)

	// While the request is open, a call with other arguments cannot ask (one
	// open request per bot and server). Once the grant exists the request is
	// decided and the call with other arguments asks for itself: that is the
	// moment the grant is in place, and the call has not used it.
	var other unlockRequest
	waitFor(t, "the grant to exist", 20*time.Second, func() bool {
		r := b.echo("s02 other text")
		if !r.IsError {
			t.Fatalf("the call with other arguments went through: %s", clip(r.Text, 300))
		}
		n, ok := r.Unlock()
		if r.Code() != "locked" || !ok {
			t.Fatalf("unexpected answer: %s", clip(r.Text, 300))
		}
		other = n
		return n.RequestID != u.RequestID
	})
	if st := ap.approval(other.ApprovalURL).State; st != "pending" {
		t.Fatalf("the call with other arguments has an approval in state %q, want a new pending one", st)
	}

	if r := b.waitEcho("s02 approved text"); !r.isOK("s02 approved text") {
		t.Fatalf("the approved call no longer works: %s", clip(r.Text, 300))
	}
	if got := getDummyStats(t); got.Echo != before.Echo+1 {
		t.Fatalf("echo calls %d -> %d, want exactly one", before.Echo, got.Echo)
	}
}
