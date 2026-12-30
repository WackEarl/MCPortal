package e2e

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Scenario 6: signing in to approk. The second factor is switched on for the
// admin through the API (approk needs no test mode for it: the secret comes
// back from the setup call).

var (
	totpMu      sync.Mutex
	totpSecret  string
	totpLastUse int64 // the 30-second step of the last code that was used
)

// adminTOTP switches on the second factor of the admin once and returns the
// secret.
func adminTOTP(tb testing.TB) string {
	tb.Helper()
	totpMu.Lock()
	defer totpMu.Unlock()
	if totpSecret != "" {
		return totpSecret
	}
	// A second run against the same stack finds the secret of the first.
	secretFile := filepath.Join(stack.secrets, "approk_admin_totp")
	if b, err := os.ReadFile(secretFile); err == nil {
		totpSecret, totpLastUse = strings.TrimSpace(string(b)), time.Now().Unix()/30
		return totpSecret
	}
	c := newAPIClient(tb)
	if r := c.login("admin", secret(tb, "approk_bootstrap_password"), ""); r.Status != http.StatusOK {
		tb.Fatalf("admin login before TOTP: %d %s", r.Status, clip(string(r.Body), 300))
	}
	s, _ := c.must(http.MethodPost, "/api/v1/me/totp", nil).JSON()["secret"].(string)
	if s == "" {
		tb.Fatal("approk returned no TOTP secret")
	}
	now := time.Now()
	c.must(http.MethodPost, "/api/v1/me/totp/confirm", map[string]any{"code": totpCode(s, now)})
	if err := os.WriteFile(secretFile, []byte(s+"\n"), 0o600); err != nil {
		tb.Fatalf("keep the TOTP secret: %v", err)
	}
	totpSecret, totpLastUse = s, now.Unix()/30
	return totpSecret
}

// freshTOTP returns a code that approk has not seen: a code is good once, so a
// second login in the same 30 seconds waits for the next step.
func freshTOTP(tb testing.TB) string {
	tb.Helper()
	s := adminTOTP(tb)
	totpMu.Lock()
	defer totpMu.Unlock()
	for time.Now().Unix()/30 <= totpLastUse {
		time.Sleep(500 * time.Millisecond)
	}
	now := time.Now()
	totpLastUse = now.Unix() / 30
	return totpCode(s, now)
}

func TestS06LoginRefusesWrongPassword(t *testing.T) {
	pw := secret(t, "approk_approver_password")
	wrong := newAPIClient(t).login("approver", pw+"x", "")
	unknown := newAPIClient(t).login("nobody-by-that-name", pw, "")
	for name, r := range map[string]apiResult{"wrong password": wrong, "unknown user": unknown} {
		if r.Status != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401: %s", name, r.Status, clip(string(r.Body), 200))
		}
		if _, ok := r.JSON()["csrf_token"]; ok || len(r.Header.Values("Set-Cookie")) > 0 {
			t.Errorf("%s: the refusal carries a session", name)
		}
	}
	// The same answer for both, so that nobody can find out which users exist.
	if wrong.ErrorCode() != unknown.ErrorCode() || string(wrong.Body) != string(unknown.Body) {
		t.Errorf("the refusals differ: %s / %s", clip(string(wrong.Body), 200), clip(string(unknown.Body), 200))
	}
}

func TestS06LoginNeedsTheSecondFactor(t *testing.T) {
	pw := secret(t, "approk_bootstrap_password")
	adminTOTP(t)

	if r := newAPIClient(t).login("admin", pw, ""); r.Status != http.StatusUnauthorized || r.ErrorCode() != "totp_required" {
		t.Errorf("no code: %d %s, want 401 totp_required", r.Status, clip(string(r.Body), 200))
	}
	if r := newAPIClient(t).login("admin", pw, "000000"); r.Status != http.StatusUnauthorized || r.ErrorCode() != "bad_totp" {
		t.Errorf("wrong code: %d %s, want 401 bad_totp", r.Status, clip(string(r.Body), 200))
	}
	if r := newAPIClient(t).login("admin", pw+"x", totpCode(adminTOTP(t), time.Now())); r.Status != http.StatusUnauthorized {
		t.Errorf("right code, wrong password: %d, want 401", r.Status)
	}

	c := newAPIClient(t)
	r := c.login("admin", pw, freshTOTP(t))
	if r.Status != http.StatusOK || c.csrf == "" {
		t.Fatalf("right password and code: %d %s", r.Status, clip(string(r.Body), 200))
	}
	if me := c.must(http.MethodGet, "/api/v1/me", nil).JSON(); me["user"] == nil {
		t.Errorf("no session after the login: %v", me)
	}
}

// Five wrong passwords lock the user at that address, also against the right
// one. Somebody who guesses from another address cannot lock the user out
// where they really sign in.
func TestS06LoginIsThrottled(t *testing.T) {
	pw := secret(t, "approk_approver_password")
	guesser, owner := newAPIClient(t), newAPIClient(t)

	for i := range 5 {
		if r := guesser.login("approver", fmt.Sprintf("wrong password %d", i), ""); r.Status != http.StatusUnauthorized {
			t.Fatalf("wrong password %d: %d, want 401", i, r.Status)
		}
	}
	if r := guesser.login("approver", pw, ""); r.Status != http.StatusTooManyRequests || r.ErrorCode() != "throttled" {
		t.Fatalf("the right password after five failures: %d %s, want 429 throttled", r.Status, clip(string(r.Body), 200))
	}
	if r := owner.login("approver", pw, ""); r.Status != http.StatusOK {
		t.Fatalf("the user from another address: %d %s, want 200", r.Status, clip(string(r.Body), 200))
	}
}

// A3 (Vikunja #392): the user name of a login is checked before the audit
// entry and the counters are made from it.
func TestS06LoginWithAHugeUserName(t *testing.T) {
	ap := loginApprover(t)
	name := strings.Repeat("a", 3<<20)

	start := time.Now()
	r := newAPIClient(t).login(name, "x", "")
	if r.Status < 400 || r.Status >= 500 {
		t.Fatalf("a login with a 3 MiB user name: %d, want a 4xx", r.Status)
	}
	t.Logf("refused with %d after %s", r.Status, time.Since(start).Round(time.Millisecond))

	knownIssue(t, "#392 (A3)", "a huge user name of a login does not end up in the audit log", func() error {
		j := ap.must(http.MethodGet, "/api/v1/audit?q=login", nil)
		if len(j.Body) > 256<<10 {
			return fmt.Errorf("the audit log answers with %d bytes after one login with a 3 MiB user name", len(j.Body))
		}
		return nil
	})
}

// A5 (Vikunja #392): successful logins are no failures; the counters of the
// user and of the address must not run into their limits (50) by success.
func TestS06ManySuccessfulLoginsAreNotLockedOut(t *testing.T) {
	pw := secret(t, "approk_loginuser_password")

	knownIssue(t, "#392 (A5)", "successful logins do not count towards the lockout", func() error {
		for i := 1; i <= 60; i++ {
			if r := newAPIClient(t).login("loginuser", pw, ""); r.Status != http.StatusOK {
				return fmt.Errorf("successful login number %d with the right password: %d %s", i, r.Status, r.ErrorCode())
			}
		}
		return nil
	})
}
