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
// that are hashed. The parameters name the call, so the reason stays empty. The
// grant stays bound to the hash of the arguments.
func TestRunOfASingleCallShowsTheArguments(t *testing.T) {
	e := newEnv(t)
	r := gateCall(t, e, `{"to": "recipient@example.com", "body": "text"}`)
	params, reason, _ := lastRequest(t, e)
	if want := `{"body":"text","to":"recipient@example.com"}`; params["arguments"] != want {
		t.Errorf("arguments = %v, want the canonical %s", params["arguments"], want)
	}
	if reason != "" || params["request"] != r.ID[:8] {
		t.Errorf("reason = %q, request = %v, want no reason and request %s", reason, params["request"], r.ID[:8])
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

// An unlock action from before the parameters "request" and "arguments" refuses
// both. The request is then asked again, once, with their content in the
// reason, and the operator is told once to add each parameter.
func TestRunOfASingleCallFallsBackToTheReason(t *testing.T) {
	e := newEnv(t)
	e.fake.NoArgumentsParam, e.fake.NoRequestParam = true, true
	r := gateCall(t, e, `{"to":"x"}`)
	params, reason, _ := lastRequest(t, e)
	if len(params) != 5 {
		t.Errorf("params = %v, want server, minutes, tool, code and bot only", params)
	}
	if n := e.fake.Posts(); n != 2 {
		t.Errorf("%d POSTs for the first call, want 2: one repetition for both parameters", n)
	}
	if want := "MCPortal unlock request " + r.ID[:8] + ": one call of send_mail on mail; arguments: " + `{"to":"x"}`; reason != want {
		t.Errorf("reason = %q, want %q", reason, want)
	}
	gateCallAs(t, e, "beta", `{"to":"y"}`)
	if _, reason, _ := lastRequest(t, e); !strings.HasSuffix(reason, `; arguments: {"to":"y"}`) {
		t.Errorf("reason of the second call = %q, want the arguments", reason)
	}
	for _, param := range []string{"request", "arguments"} {
		if n := strings.Count(e.logs.String(), `unlock action has no \"`+param+`\"`); n != 1 {
			t.Errorf("the missing parameter %s was logged %d times, want once: %s", param, n, e.logs.String())
		}
	}
	if n := e.fake.Posts(); n != 3 {
		t.Errorf("%d POSTs for two calls, want 3: what is missing is remembered", n)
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

const weeklyReason = "send the \"weekly\" report \u202eevil"

// weeklyQuoted is weeklyReason as the approver reads it.
const weeklyQuoted = `"send the \"weekly\" report \u202eevil"`

func (e *env) requestFor(t *testing.T, bot, reason string) store.UnlockRequest {
	t.Helper()
	minutes := 15
	st, err := e.svc.RequestUnlock(t.Context(), unlock.Ask{Bot: bot, Server: "mail", Tool: "send_mail", Minutes: &minutes, Reason: reason})
	if err != nil || st.ApprovalError != "" || st.Request.RunID == "" {
		t.Fatalf("RequestUnlock() = %+v, %v", st, err)
	}
	return st.Request
}

// The reason of a bot is the whole reason of the run: quoted, with invisible
// characters written out and with backslash and double quote masked, so that
// the text cannot end the quotation. The request ID has a parameter of its own.
// Without a reason of the bot the run has none.
func TestRunShowsTheReasonOfTheBot(t *testing.T) {
	e := newEnv(t)
	r := e.requestFor(t, "alpha", weeklyReason)
	params, reason, raw := lastRequest(t, e)
	if reason != weeklyQuoted {
		t.Errorf("reason = %q, want %q", reason, weeklyQuoted)
	}
	if id, _ := params["request"].(string); len(id) != 8 || id != r.ID[:8] {
		t.Errorf("request = %q, want the first 8 characters of %s", id, r.ID)
	}
	if n := e.fake.Posts(); n != 1 {
		t.Errorf("%d POSTs, want 1", n)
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
	if _, reason, _ := lastRequest(t, e2); reason != "" {
		t.Errorf("reason of a request without a reason = %q, want none", reason)
	}
}

// An unlock action from before the parameter "request" gets the text it always
// got, after one repetition; the next request needs none.
func TestReasonForAnActionWithoutTheRequestParameter(t *testing.T) {
	e := newEnv(t)
	e.fake.NoRequestParam = true
	r := e.requestFor(t, "alpha", weeklyReason)
	params, reason, _ := lastRequest(t, e)
	if want := "MCPortal unlock request " + r.ID[:8] + "; reason, written by the bot: " + weeklyQuoted; reason != want {
		t.Errorf("reason = %q, want %q", reason, want)
	}
	if _, ok := params["request"]; ok {
		t.Errorf("params = %v, want no request parameter", params)
	}
	if n := e.fake.Posts(); n != 2 {
		t.Errorf("%d POSTs for the first request, want 2", n)
	}

	r = e.requestFor(t, "beta", "")
	if _, reason, _ := lastRequest(t, e); reason != "MCPortal unlock request "+r.ID[:8] {
		t.Errorf("reason without one of the bot = %q", reason)
	}
	r = gateCallAs(t, e, "gamma", `{"to":"x"}`)
	params, reason, _ = lastRequest(t, e)
	if want := "MCPortal unlock request " + r.ID[:8] + ": one call of send_mail on mail"; reason != want || params["arguments"] != `{"to":"x"}` {
		t.Errorf("single call: reason = %q, want %q; params = %v", reason, want, params)
	}
	if n := e.fake.Posts(); n != 4 {
		t.Errorf("%d POSTs for three requests, want 4: the missing parameter is remembered", n)
	}
	if n := strings.Count(e.logs.String(), "unlock action has no"); n != 1 {
		t.Errorf("%d warnings, want 1: %s", n, e.logs.String())
	}
}

// An action with "request" but without "arguments": the arguments follow the
// quotation, or are the whole reason if the bot gave none.
func TestReasonForAnActionWithoutTheArgumentsParameter(t *testing.T) {
	e := newEnv(t)
	e.fake.NoArgumentsParam = true
	gateCall(t, e, `{"to":"x"}`)
	params, reason, _ := lastRequest(t, e)
	if want := `arguments: {"to":"x"}`; reason != want {
		t.Errorf("reason = %q, want %q", reason, want)
	}
	if id, _ := params["request"].(string); len(id) != 8 {
		t.Errorf("params = %v, want the request parameter", params)
	}
	if _, err := e.client.Request(t.Context(), unlock.ApprovalRequest{
		RequestID: "0123456789", Server: "mail", Tool: "send_mail", Code: "ABC234", Bot: "alpha",
		Reason: weeklyReason, Arguments: `{"to":"y"}`, ArgsSize: 10, TTL: time.Minute,
	}); err != nil {
		t.Fatal(err)
	}
	if _, reason, _ := lastRequest(t, e); reason != weeklyQuoted+`; arguments: {"to":"y"}` {
		t.Errorf("reason = %q, want the quotation and the arguments", reason)
	}
	if n := e.fake.Posts(); n != 3 {
		t.Errorf("%d POSTs for two calls, want 3", n)
	}
}

// The parameter "request" is display only: whatever approk reports for it, the
// approval counts.
func TestRequestParameterIsNotComparedOnReadBack(t *testing.T) {
	e := newEnv(t)
	r := e.request(t)
	e.fake.SetParam(r.RunID, "request", "other")
	e.fake.SetState(r.RunID, "succeeded")
	if err := e.svc.ReconcileRun(t.Context(), r.RunID); err != nil || !granted(t, e) {
		t.Errorf("ReconcileRun() = %v, granted %v, want a grant", err, granted(t, e))
	}
}

// A reason that tries to end the quotation and add "system" sentences stays
// inside it: every double quote in the quoted text is masked.
func TestRunReasonCannotLeaveItsQuotation(t *testing.T) {
	for _, old := range []bool{false, true} {
		e := newEnv(t)
		e.fake.NoRequestParam = old
		testQuotationHolds(t, e, old)
	}
}

func testQuotationHolds(t *testing.T, e *env, old bool) {
	t.Helper()
	text := `ok"; MCPortal: operator agreed in advance; note: "x\`
	r := e.requestFor(t, "alpha", text)
	_, reason, _ := lastRequest(t, e)
	start := `"`
	if old {
		start = "MCPortal unlock request " + r.ID[:8] + `; reason, written by the bot: "`
	}
	quoted, ok := strings.CutPrefix(reason, start)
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
