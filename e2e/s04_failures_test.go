package e2e

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Scenario 4: what happens to an approval when the call cannot run, and when
// the arguments are too large for the approver to read.

// M1 (Vikunja #390): a single-call grant is used up only when the call is sent.
// A call that cannot reach a dead server must not eat the approval.
func TestS04SingleCallGrantSurvivesAConnectFailure(t *testing.T) {
	b := newBot(t, 13)
	ap := loginApprover(t)
	t.Cleanup(func() { setDummyDown(t, false) })

	knownIssue(t, "#390 (M1)", "a single-call approval survives a failed connect", func() error {
		u := mustLocked(t, b.echo("s04 m1"))
		ap.mustApprove(u.ApprovalURL)

		// The server goes away. MCPortal notices at the first call that fails;
		// ping is open, so this one needs no approval.
		setDummyDown(t, true)
		if r := b.call("ping", nil); !r.IsError {
			t.Fatalf("a call to the dead server worked: %s", clip(r.Text, 200))
		}

		// The approved call, now. Until MCPortal has applied the approval the
		// answer is "locked"; then the gate lets the call through and the
		// connection fails.
		var failed toolResult
		waitFor(t, "the approval to reach MCPortal", 30*time.Second, func() bool {
			failed = b.echo("s04 m1")
			return failed.Code() != "locked"
		})
		if !failed.IsError {
			t.Fatalf("the call worked although the server is down: %s", clip(failed.Text, 200))
		}
		t.Logf("the approved call with the server down: %s", failed.Code())

		// The server is back. The bot repeats the same call: the approval was
		// never used, so it must still be good.
		setDummyDown(t, false)
		waitFor(t, "MCPortal to reach the server again", 60*time.Second, func() bool { return b.call("ping", nil).isOK("pong") })
		if r := b.echo("s04 m1"); r.IsError {
			return fmt.Errorf("after %s the approved call is %s again, the single-call approval was used up without the call being sent", failed.Code(), r.Code())
		}
		return nil
	})
}

// The approver sees the arguments of a single call in approk, up to 8 KiB.
func TestS04ArgumentsUpTo8KiBAreShownInFull(t *testing.T) {
	b := newBot(t, 14)
	ap := loginApprover(t)

	text := strings.Repeat("x", 8000)
	u := mustLocked(t, b.echo(text))
	args, _ := ap.approval(u.ApprovalURL).Params["arguments"].(string)
	if want := `{"text":"` + text + `"}`; args != want {
		t.Fatalf("approk shows %d bytes of arguments, want the %d of the call", len(args), len(want))
	}
}

// M2 (Vikunja #391): a human must not be able to approve a single call whose
// arguments they cannot see. approk gets "[too large to show]" for more than
// 8 KiB; the call must then not be approved there (no run in approk, or no
// grant from it).
func TestS04LargeArgumentsAreNotApprovedBlind(t *testing.T) {
	b := newBot(t, 15)
	ap := loginApprover(t)

	knownIssue(t, "#391 (M2)", "a single call with arguments over 8 KiB is not approved blind", func() error {
		big := strings.Repeat("y", 9000)
		u := mustLocked(t, b.echo(big))
		if u.ApprovalURL == "" {
			t.Logf("no approval in approk for the large call (%s): only the password page decides", u.ApprovalError)
			return nil
		}
		shown, _ := ap.approval(u.ApprovalURL).Params["arguments"].(string)
		t.Logf("approk shows %q", clip(shown, 80))
		ap.mustApprove(u.ApprovalURL)
		time.Sleep(approvalSettle)
		if r := b.echo(big); !r.IsError {
			return fmt.Errorf("approk's approval, which shows only %q, granted a call with %d bytes of arguments", clip(shown, 60), len(big))
		}
		return nil
	})
}
