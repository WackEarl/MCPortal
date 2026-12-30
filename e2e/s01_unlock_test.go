package e2e

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// Scenario 0: the stack is wired the way the other scenarios assume.
func TestS00Smoke(t *testing.T) {
	b := newBot(t, 24)

	servers := b.meta("list_servers", nil)
	if servers.IsError || !strings.Contains(servers.Text, `"name":"dummy"`) || !strings.Contains(servers.Text, `"lockedTools":["echo"]`) {
		t.Fatalf("list_servers does not show the locked dummy server: %s", clip(servers.Text, 400))
	}
	if r := b.call("ping", nil); !r.isOK("pong") {
		t.Fatalf("the open tool does not work: %s", clip(r.Text, 300))
	}
	if r := b.echo("smoke"); r.Code() != "locked" {
		t.Fatalf("the locked tool is not locked: %s", clip(r.Text, 300))
	}

	// A token that MCPortal does not know is refused.
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, stack.mcportal+"/hub", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer mcp_"+strings.Repeat("x", 43))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", freshIP())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("/hub with an unknown token = %d, want 401", resp.StatusCode)
	}
}

// Scenario 1, over the API: a locked call becomes an unlock request in approk,
// an approver approves it, and the same call goes through (a single-call
// grant).
func TestS01UnlockSingleCall(t *testing.T) {
	b := newBot(t, 1)
	ap := loginApprover(t)
	before := getDummyStats(t)

	u := mustLocked(t, b.echo("s01 hello"))
	if u.ApprovalURL == "" {
		t.Fatalf("no approval URL (approk binding off?): %s", u.ApprovalError)
	}
	info := ap.approval(u.ApprovalURL)
	if info.State != "pending" || info.Params["bot"] != b.name || info.Params["code"] != u.Code || info.Params["tool"] != "echo" || info.Params["minutes"] != "0" {
		t.Fatalf("the approval in approk does not show the request: %+v", info)
	}
	if info.Reason != "" || u.RequestID == "" || info.Params["request"] != u.RequestID[:8] {
		t.Errorf("reason %q, request %v; want no reason, because the bot gave none, and the start of %q", info.Reason, info.Params["request"], u.RequestID)
	}
	if args, _ := info.Params["arguments"].(string); args != `{"text":"s01 hello"}` {
		t.Errorf("the approver does not see the arguments: %q", args)
	}
	if got := getDummyStats(t); got.Echo != before.Echo {
		t.Fatalf("a locked call reached the server: %d -> %d", before.Echo, got.Echo)
	}

	ap.mustApprove(u.ApprovalURL)
	start := time.Now()
	res := b.waitEcho("s01 hello")
	t.Logf("granted %s after the approval", time.Since(start).Round(100*time.Millisecond))
	if !res.isOK("s01 hello") {
		t.Fatalf("unexpected answer: %s", clip(res.Text, 300))
	}
	if got := getDummyStats(t); got.Echo != before.Echo+1 {
		t.Fatalf("echo calls %d -> %d, want exactly one", before.Echo, got.Echo)
	}
}

// Scenario 1, time window: one approval opens echo for any arguments until the
// window ends or the bot locks the server again.
func TestS01UnlockWindow(t *testing.T) {
	b := newBot(t, 2)
	ap := loginApprover(t)
	before := getDummyStats(t)

	r := b.requestWindow(5, "s01 window")
	u, ok := r.Unlock()
	if r.IsError || !ok || u.Minutes != 5 || u.ApprovalURL == "" {
		t.Fatalf("request_unlock: %s", clip(r.Text, 400))
	}
	info := ap.approval(u.ApprovalURL)
	if info.Params["minutes"] != "5" || info.Params["tool"] != "echo" {
		t.Fatalf("the approval does not show the window: %+v", info.Params)
	}
	if info.Reason != `"s01 window"` {
		t.Errorf("reason = %q, want only the quoted reason of the bot", info.Reason)
	}
	ap.mustApprove(u.ApprovalURL)

	// Any arguments work, as often as the bot likes, until the window ends.
	b.waitEcho("window one")
	for _, text := range []string{"window two", "window three", "window one"} {
		if r := b.echo(text); !r.isOK(text) {
			t.Fatalf("call %q inside the window: %s", text, clip(r.Text, 300))
		}
	}
	if got := getDummyStats(t); got.Echo != before.Echo+4 {
		t.Fatalf("echo calls %d -> %d, want 4", before.Echo, got.Echo)
	}

	// The window is for this bot only, and the server shows it.
	if r := newBot(t, 3).echo("window one"); r.Code() != "locked" {
		t.Fatalf("another bot used the window: %s", clip(r.Text, 300))
	}
	if s := b.meta("list_servers", nil); !strings.Contains(s.Text, `"unlockedTools":[{"tool":"echo"`) {
		t.Errorf("list_servers does not show the window: %s", clip(s.Text, 400))
	}

	// lock_server ends the bot's own grants.
	if r := b.meta("lock_server", map[string]any{"server": "dummy"}); r.IsError {
		t.Fatalf("lock_server: %s", r.Text)
	}
	if r := b.echo("after the lock"); r.Code() != "locked" {
		t.Fatalf("the call works after lock_server: %s", clip(r.Text, 300))
	}
}
