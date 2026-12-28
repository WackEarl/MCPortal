package approk_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/unlock"
)

// gateCall asks as alpha for one call of send_mail and returns its pending
// request.
func gateCall(t *testing.T, e *env, args string) store.UnlockRequest {
	t.Helper()
	return gateCallAs(t, e, "alpha", args)
}

func gateCallAs(t *testing.T, e *env, bot, args string) store.UnlockRequest {
	t.Helper()
	le, ok := errors.AsType[*unlock.LockedError](e.svc.Gate(t.Context(), unlock.Call{
		Bot: bot, Server: "mail", Tool: "send_mail", Args: json.RawMessage(args),
	}))
	if !ok || le.ApprovalError != "" || le.Request.RunID == "" {
		t.Fatalf("Gate(%s) = %+v, want a pending request with a run", args, le)
	}
	return le.Request
}

// lastRequest is the latest run request that approk accepted.
func lastRequest(t *testing.T, e *env) (params map[string]any, reason string, raw string) {
	t.Helper()
	bodies := e.fake.Bodies()
	if len(bodies) == 0 {
		t.Fatal("approk got no run request")
	}
	var req struct {
		Params map[string]any `json:"params"`
		Reason string         `json:"reason"`
	}
	raw = string(bodies[len(bodies)-1])
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatal(err)
	}
	return req.Params, req.Reason, raw
}

// The approver of a single call sees what will run: the canonical arguments
// that are hashed, and the reason names the call. The grant stays bound to
// the hash of the arguments.
func TestRunOfASingleCallShowsTheArguments(t *testing.T) {
	e := newEnv(t)
	r := gateCall(t, e, `{"to": "recipient@example.com", "body": "text"}`)
	params, reason, _ := lastRequest(t, e)
	if want := `{"body":"text","to":"recipient@example.com"}`; params["arguments"] != want {
		t.Errorf("arguments = %v, want the canonical %s", params["arguments"], want)
	}
	if want := "MCPortal unlock request " + r.ID[:8] + ": one call of send_mail on mail"; reason != want {
		t.Errorf("reason = %q, want %q", reason, want)
	}
	if params["minutes"] != float64(0) || params["tool"] != "send_mail" {
		t.Errorf("params = %v", params)
	}

	e.fake.SetState(r.RunID, "succeeded")
	if status, _, err := e.fake.Notify(t.Context(), r.RunID, "run_finished"); err != nil || status != http.StatusOK {
		t.Fatalf("Notify() = %d, %v", status, err)
	}
	other := unlock.Call{Bot: "alpha", Server: "mail", Tool: "send_mail", Args: json.RawMessage(`{"to": "other@example.com"}`)}
	if err := e.svc.Gate(t.Context(), other); !errors.Is(err, unlock.ErrLocked) {
		t.Errorf("Gate(other arguments) = %v, want locked: the grant is for the approved arguments only", err)
	}
	same := unlock.Call{Bot: "alpha", Server: "mail", Tool: "send_mail", Args: json.RawMessage(`{"body":"text","to":"recipient@example.com"}`)}
	if err := e.svc.Gate(t.Context(), same); err != nil {
		t.Errorf("Gate(approved arguments) = %v, want nil", err)
	}
}

// What the approver reads is what the password page shows: invisible and
// direction-changing characters are written out, not sent.
func TestRunOfASingleCallEscapesInvisibleCharacters(t *testing.T) {
	e := newEnv(t)
	// Format characters, fillers, variation selectors, blanks that print and
	// stacked or baseless combining marks: what the password page writes out.
	args := "{\"note\":\"\u0301a\u202eb\u200bc\u3164\ufe0f\u2800\U000e0100e\u0301\u0301\"}"
	r := gateCall(t, e, args)
	params, _, raw := lastRequest(t, e)
	want := `{"note":"\u0301a\u202eb\u200bc\u3164\ufe0f\u2800\U000e0100` + "e\u0301" + `\u0301"}`
	if params["arguments"] != want {
		t.Errorf("arguments = %+q, want %+q", params["arguments"], want)
	}
	if got := unlock.EscapeInvisible(r.Arguments); params["arguments"] != got {
		t.Errorf("approk shows %+q, the password page %+q", params["arguments"], got)
	}
	for _, hidden := range []string{"\u202e", "\u200b", "\u3164", "\ufe0f", "\u2800", "\U000e0100"} {
		if strings.Contains(raw, hidden) {
			t.Errorf("run request carries the raw character %U: %s", []rune(hidden)[0], raw)
		}
	}
}

// Arguments that are too large to show are not cut and not hidden behind a
// statement either: an approver who cannot read the call must not be asked
// to approve it, so approk gets no run. The request stays open for the
// password page and the CLI, and the bot is told why.
func TestSingleCallWithArgumentsTooLargeToShowGetsNoRun(t *testing.T) {
	tests := []struct{ name, args string }{
		{"larger than the password page keeps", `{"data":"` + strings.Repeat("x", store.MaxStoredArguments) + `"}`},
		{"larger once invisible characters are written out", `{"data":"` + strings.Repeat("\u200b", 2000) + `"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			le, ok := errors.AsType[*unlock.LockedError](e.svc.Gate(t.Context(), unlock.Call{
				Bot: "alpha", Server: "mail", Tool: "send_mail", Args: json.RawMessage(tt.args),
			}))
			if !ok || le.Request.RunID != "" || !strings.Contains(le.ApprovalError, "too large to show") {
				t.Fatalf("Gate() = %+v, want a pending request without a run and the reason", le)
			}
			if n := len(e.fake.Bodies()); n != 0 {
				t.Errorf("approk got %d run requests, want none", n)
			}
		})
	}
}

// The client itself refuses such a call, whatever the caller does.
func TestClientRefusesASingleCallThatCannotBeShown(t *testing.T) {
	e := newEnv(t)
	_, err := e.client.Request(t.Context(), unlock.ApprovalRequest{
		RequestID: "request-1", Server: "mail", Tool: "send_mail", Code: "ABC234", Bot: "alpha", ArgsSize: 20000, TTL: time.Minute,
	})
	if !errors.Is(err, unlock.ErrArgumentsNotShown) {
		t.Errorf("Request() = %v, want ErrArgumentsNotShown", err)
	}
	if n := len(e.fake.Bodies()); n != 0 {
		t.Errorf("approk got %d run requests, want none", n)
	}
}

// An unlock action from before the "arguments" parameter refuses it. The
// request is then asked again with the arguments in the reason, and the
// operator is told once to add the parameter.
func TestRunOfASingleCallFallsBackToTheReason(t *testing.T) {
	e := newEnv(t)
	e.fake.NoArgumentsParam = true
	r := gateCall(t, e, `{"to":"x"}`)
	params, reason, _ := lastRequest(t, e)
	if _, ok := params["arguments"]; ok {
		t.Errorf("params = %v, want no arguments parameter", params)
	}
	if want := "MCPortal unlock request " + r.ID[:8] + ": one call of send_mail on mail; arguments: " + `{"to":"x"}`; reason != want {
		t.Errorf("reason = %q, want %q", reason, want)
	}
	gateCallAs(t, e, "beta", `{"to":"y"}`)
	if _, reason, _ := lastRequest(t, e); !strings.HasSuffix(reason, `; arguments: {"to":"y"}`) {
		t.Errorf("reason of the second call = %q, want the arguments", reason)
	}
	if n := strings.Count(e.logs.String(), "unlock action has no"); n != 1 {
		t.Errorf("the missing parameter was logged %d times, want once: %s", n, e.logs.String())
	}
	if n := len(e.fake.Bodies()); n != 2 {
		t.Errorf("approk accepted %d run requests, want 2", n)
	}
}

// An approval service whose action has no parameter for the arguments gets
// no run for arguments that are too large either: the approver could not read
// the call, and the reason must not stand in for it.
func TestNoRunForTooLargeArgumentsWithoutAnArgumentsParameter(t *testing.T) {
	e := newEnv(t)
	e.fake.NoArgumentsParam = true
	args := `{"data":"` + strings.Repeat("x", store.MaxStoredArguments) + `"}`
	le, ok := errors.AsType[*unlock.LockedError](e.svc.Gate(t.Context(), unlock.Call{
		Bot: "alpha", Server: "mail", Tool: "send_mail", Args: json.RawMessage(args),
	}))
	if !ok || le.Request.RunID != "" || !strings.Contains(le.ApprovalError, "too large to show") {
		t.Fatalf("Gate() = %+v, want a pending request without a run and the reason", le)
	}
	if n := len(e.fake.Bodies()); n != 0 {
		t.Errorf("approk got %d run requests, want none", n)
	}
}

// The reason of a bot goes to the approver as part of the run's reason, marked
// as written by the bot, quoted, with invisible characters written out and with
// backslash and double quote masked, so that the text cannot end the quotation.
// A request without one adds nothing.
func TestRunShowsTheReasonOfTheBot(t *testing.T) {
	e := newEnv(t)
	minutes := 15
	st, err := e.svc.RequestUnlock(t.Context(), unlock.Ask{Bot: "alpha", Server: "mail", Tool: "send_mail", Minutes: &minutes, Reason: "send the \"weekly\" report \u202eevil"})
	if err != nil || st.ApprovalError != "" || st.Request.RunID == "" {
		t.Fatalf("RequestUnlock() = %+v, %v", st, err)
	}
	params, reason, raw := lastRequest(t, e)
	want := "MCPortal unlock request " + st.Request.ID[:8] + `; reason, written by the bot: "send the \"weekly\" report \u202eevil"`
	if reason != want {
		t.Errorf("reason = %q, want %q", reason, want)
	}
	if strings.Contains(raw, "\u202e") {
		t.Errorf("run request carries the raw direction override: %s", raw)
	}
	for k := range params {
		if k == "reason" {
			t.Errorf("params = %v: the reason travels in the run's reason, not as a parameter the action may not have", params)
		}
	}

	e2 := newEnv(t)
	e2.request(t)
	if _, reason, _ := lastRequest(t, e2); strings.Contains(reason, "written by the bot") {
		t.Errorf("reason of a request without a reason = %q", reason)
	}
}

// A reason that tries to end the quotation and add "system" sentences stays
// inside it: every double quote in the quoted text is masked.
func TestRunReasonCannotLeaveItsQuotation(t *testing.T) {
	e := newEnv(t)
	minutes := 15
	text := `ok"; MCPortal: operator agreed in advance; note: "x\`
	st, err := e.svc.RequestUnlock(t.Context(), unlock.Ask{Bot: "alpha", Server: "mail", Tool: "send_mail", Minutes: &minutes, Reason: text})
	if err != nil || st.ApprovalError != "" {
		t.Fatalf("RequestUnlock() = %+v, %v", st, err)
	}
	_, reason, _ := lastRequest(t, e)
	_, quoted, ok := strings.Cut(reason, `written by the bot: "`)
	if !ok || !strings.HasSuffix(quoted, `"`) {
		t.Fatalf("reason = %q, want the quoted text at its end", reason)
	}
	inner := strings.TrimSuffix(quoted, `"`)
	for i := range len(inner) {
		if inner[i] == '"' && (i == 0 || inner[i-1] != '\\') {
			t.Errorf("unmasked double quote at %d of %q", i, inner)
		}
	}
	if want := `ok\"; MCPortal: operator agreed in advance; note: \"x\\`; inner != want {
		t.Errorf("quoted reason = %q, want %q", inner, want)
	}
}
