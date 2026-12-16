package e2e

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"testing"
	"time"
)

// Scenario 7: MCPortal's endpoint for approk's callbacks. A callback is only a
// wake-up call: it needs the right signature, and even then it grants nothing
// that approk does not confirm when MCPortal reads the run back.

// sign builds the header of approk's signature: t=<unix>,v1=<HMAC-SHA256 of
// "<unix>.<body>">.
func sign(key string, at time.Time, body []byte) string {
	ts := strconv.FormatInt(at.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(ts + "."))
	mac.Write(body)
	return "t=" + ts + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}

func callbackBody(runID, event string) []byte {
	return fmt.Appendf(nil, `{"source":"approk","event":%q,"delivery_id":"e2e-%d","run_id":%q,"action":"mcportal-unlock","kind":"fixed","state":"succeeded"}`, event, time.Now().UnixNano(), runID)
}

// postCallback sends a callback; header "" sends none.
func postCallback(t *testing.T, method, header string, body []byte) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, stack.mcportal+"/approk/callback", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", freshIP())
	if header != "" {
		req.Header.Set("X-Approk-Signature", header)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, string(data)
}

func TestS07CallbackWithAWrongSignatureIsRefused(t *testing.T) {
	b := newBot(t, 16)
	ap := loginApprover(t)
	key := secret(t, "approk_callback_secret")

	u := mustLocked(t, b.echo("s07 signature"))
	runID := ap.approval(u.ApprovalURL).RunID
	body := callbackBody(runID, "approved")
	now := time.Now()

	cases := []struct {
		name, method, header string
		body                 []byte
	}{
		{"no signature", http.MethodPost, "", body},
		{"wrong key", http.MethodPost, sign("not the secret of approk", now, body), body},
		{"body changed after signing", http.MethodPost, sign(key, now, body), callbackBody(runID, "denied")},
		{"malformed header", http.MethodPost, "t=abc,v1=zz", body},
		{"signature of the empty key", http.MethodPost, sign("", now, body), body},
		{"timestamp too old", http.MethodPost, sign(key, now.Add(-10*time.Minute), body), body},
		{"timestamp in the future", http.MethodPost, sign(key, now.Add(5*time.Minute), body), body},
	}
	for _, c := range cases {
		status, answer := postCallback(t, c.method, c.header, c.body)
		if status != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", c.name, status)
		}
		if len(answer) > 100 {
			t.Errorf("%s: the refusal carries %d bytes, it should say nothing about the reason: %q", c.name, len(answer), clip(answer, 120))
		}
	}
	if status, _ := postCallback(t, http.MethodGet, sign(key, now, body), nil); status != http.StatusMethodNotAllowed && status != http.StatusUnauthorized {
		t.Errorf("GET: status %d, want 405 or 401", status)
	}

	// Nothing of this changed the request.
	if again := mustLocked(t, b.echo("s07 signature")); again.RequestID != u.RequestID {
		t.Fatalf("the request changed: %s -> %s", u.RequestID, again.RequestID)
	}
	if st := ap.approval(u.ApprovalURL).State; st != "pending" {
		t.Fatalf("approk's approval is %q after the refused callbacks", st)
	}
}

// A callback with the right signature that says "approved" for a run that is
// still waiting: MCPortal reads the run back from approk and grants nothing.
// For a run that it does not know the answer is 200 and nothing happens.
func TestS07SignedCallbackGrantsNothingOnItsOwn(t *testing.T) {
	b := newBot(t, 17)
	ap := loginApprover(t)
	key := secret(t, "approk_callback_secret")
	before := getDummyStats(t)

	u := mustLocked(t, b.echo("s07 forged"))
	runID := ap.approval(u.ApprovalURL).RunID

	for _, event := range []string{"approved", "run_finished"} {
		body := callbackBody(runID, event)
		status, answer := postCallback(t, http.MethodPost, sign(key, time.Now(), body), body)
		t.Logf("signed %q for the waiting run: %d %s", event, status, clip(answer, 80))
		if status == http.StatusUnauthorized {
			t.Fatalf("a callback with the right signature was refused: %q", event)
		}
	}
	unknown := callbackBody("01ZZZZZZZZZZZZZZZZZZZZZZZZ", "approved")
	if status, _ := postCallback(t, http.MethodPost, sign(key, time.Now(), unknown), unknown); status != http.StatusOK {
		t.Errorf("a signed callback for an unknown run: %d, want 200 (ignored)", status)
	}

	time.Sleep(2 * time.Second)
	if again := mustLocked(t, b.echo("s07 forged")); again.RequestID != u.RequestID {
		t.Fatalf("the request changed: %s -> %s", u.RequestID, again.RequestID)
	}
	if got := getDummyStats(t); got.Echo != before.Echo {
		t.Fatalf("a call reached the server: %d -> %d", before.Echo, got.Echo)
	}

	// The real approval then works as always.
	ap.mustApprove(u.ApprovalURL)
	b.waitEcho("s07 forged")
}
