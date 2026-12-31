package approk_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/approk"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/unlock"
)

func (e *env) requestList(t *testing.T, tools ...string) unlock.Status {
	t.Helper()
	st, err := e.svc.RequestUnlock(t.Context(), unlock.Ask{Bot: "alpha", Server: "mail", Tools: tools})
	if err != nil {
		t.Fatalf("RequestUnlock(%v) = %v", tools, err)
	}
	return st
}

func longNames(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = strings.Repeat(string(rune('a'+i)), 128)
	}
	return names
}

func TestMultiToolRunCarriesEveryName(t *testing.T) {
	for _, tools := range [][]string{{"send_mail", "delete_mail"}, longNames(8)} {
		e := newEnv(t)
		st := e.requestList(t, tools...)
		if st.ApprovalError != "" || st.Request.RunID == "" {
			t.Fatalf("status = %+v, want a run", st)
		}
		p := e.fake.Runs()[0].Params
		if p["tools"] != strings.Join(tools, ", ") || p["tool"] != "" || p["code"] != st.Request.Code {
			t.Errorf("run params = %v, want all %d names in tools and no tool", p, len(tools))
		}
		e.fake.SetState(st.Request.RunID, "succeeded")
		if err := e.svc.ReconcileRun(t.Context(), st.Request.RunID); err != nil {
			t.Fatal(err)
		}
		for _, tool := range tools {
			if _, ok, err := e.svc.UnlockedUntil(t.Context(), "alpha", "mail", tool); err != nil || !ok {
				t.Errorf("%.10s: unlocked %v, %v, want true", tool, ok, err)
			}
		}
	}
}

// A request for one tool never sends the parameter, so an old action keeps
// working for it.
func TestMultiToolParameterIsOnlySentForLists(t *testing.T) {
	e := newEnv(t)
	e.fake.NoToolsParam = true
	e.request(t)
	if st := e.svcList(t, "beta", "send_mail"); st.ApprovalError != "" || st.Request.Tool != "send_mail" {
		t.Errorf("a list of one = %+v, want the same as tool", st)
	}
	for _, body := range e.fake.Bodies() {
		if bytes.Contains(body, []byte(`"tools"`)) {
			t.Errorf("run request = %s, want no tools", body)
		}
	}
}

func (e *env) svcList(t *testing.T, bot string, tools ...string) unlock.Status {
	t.Helper()
	st, err := e.svc.RequestUnlock(t.Context(), unlock.Ask{Bot: bot, Server: "mail", Tools: tools})
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestMultiToolMismatchGrantsNothing(t *testing.T) {
	for _, shown := range []string{"", "send_mail", "delete_mail, send_mail", "send_mail, delete_mail, purge"} {
		e := newEnv(t)
		st := e.requestList(t, "send_mail", "delete_mail")
		e.fake.SetParam(st.Request.RunID, "tools", shown)
		e.fake.SetState(st.Request.RunID, "succeeded")
		if err := e.svc.ReconcileRun(t.Context(), st.Request.RunID); err != nil {
			t.Fatal(err)
		}
		r, err := e.st.GetRequest(t.Context(), st.Request.ID)
		if err != nil || r.State != store.StateExpired || granted(t, e) {
			t.Errorf("approved with tools %q: request %s, granted %v, %v; want it ended without a grant", shown, r.State, granted(t, e), err)
		}
	}
	// A run for one tool that was approved with a list is no better.
	e := newEnv(t)
	r := e.request(t)
	e.fake.SetParam(r.RunID, "tools", "send_mail, delete_mail")
	e.fake.SetState(r.RunID, "succeeded")
	if err := e.svc.ReconcileRun(t.Context(), r.RunID); err != nil || granted(t, e) {
		t.Errorf("one tool approved with a list: granted %v, %v", granted(t, e), err)
	}
}

// An action without the parameter cannot show the list: approk is asked once,
// also over many sweeps, there is no run, and the bot is told.
func TestMultiToolActionWithoutTheParameter(t *testing.T) {
	e := newEnv(t)
	e.fake.NoToolsParam = true
	for range 3 {
		st := e.requestList(t, "send_mail", "delete_mail")
		if st.Request.RunID != "" || !strings.Contains(st.ApprovalError, "cannot show a list of tools") || !strings.Contains(st.ApprovalError, "password page") {
			t.Errorf("status = %+v, want no run and what to do", st)
		}
		e.clk.Advance(2 * time.Minute)
	}
	if posts, runs := e.fake.Posts(), len(e.fake.Runs()); posts != 1 || runs != 0 {
		t.Errorf("%d POSTs and %d runs, want 1 and 0", posts, runs)
	}
	if n := strings.Count(e.logs.String(), `no \"tools\" parameter`); n != 1 {
		t.Errorf("%d warnings about the action, want 1", n)
	}
	// The operator can still decide here.
	reqs, err := e.st.ListRequests(t.Context(), true)
	if err != nil || len(reqs) != 1 {
		t.Fatalf("open requests = %+v, %v", reqs, err)
	}
	if _, err := e.svc.Decide(t.Context(), reqs[0].ID, true, nil, "password", "operator"); err != nil || !granted(t, e) {
		t.Errorf("Decide() = %v, granted %v", err, granted(t, e))
	}
}

// Without "request" a list is asked for once more, with all its tools and the
// text that names the request.
func TestMultiToolRequestWithoutTheRequestParameter(t *testing.T) {
	e := newEnv(t)
	e.fake.NoRequestParam = true
	st := e.requestList(t, "send_mail", "delete_mail")
	if st.ApprovalError != "" || st.Request.RunID == "" {
		t.Fatalf("status = %+v, want a run", st)
	}
	params, reason, _ := lastRequest(t, e)
	if params["tools"] != "send_mail, delete_mail" || params["tool"] != "" || reason != "MCPortal unlock request "+st.Request.ID[:8] {
		t.Errorf("params = %v, reason = %q, want both tools and the request in the reason", params, reason)
	}
	if n := e.fake.Posts(); n != 2 {
		t.Errorf("%d POSTs, want 2", n)
	}
}

// Without "tools" there is no repetition and no run, also when "request" is
// missing in the same answer. That one is remembered.
func TestMultiToolRequestWithoutBothParameters(t *testing.T) {
	e := newEnv(t)
	e.fake.NoRequestParam, e.fake.NoToolsParam = true, true
	st := e.requestList(t, "send_mail", "delete_mail")
	if st.Request.RunID != "" || !strings.Contains(st.ApprovalError, "cannot show a list of tools") {
		t.Errorf("status = %+v, want no run and the reason", st)
	}
	if posts, runs := e.fake.Posts(), len(e.fake.Runs()); posts != 1 || runs != 0 {
		t.Errorf("%d POSTs and %d runs, want 1 and 0", posts, runs)
	}
	e.requestFor(t, "beta", "")
	if n := e.fake.Posts(); n != 2 {
		t.Errorf("%d POSTs after a request for one tool, want 2", n)
	}
}

func TestMultiToolNameThatDoesNotFitIsNotSent(t *testing.T) {
	e := newEnv(t)
	good := unlock.ApprovalRequest{RequestID: "0123456789", Server: "mail", Minutes: 5, Code: "ABC234", Bot: "alpha"}
	for name, change := range map[string]func(*unlock.ApprovalRequest){
		"comma":         func(r *unlock.ApprovalRequest) { r.Tools = []string{"a", "b, c"} },
		"pattern":       func(r *unlock.ApprovalRequest) { r.Tools = []string{"a", "b*"} },
		"empty":         func(r *unlock.ApprovalRequest) { r.Tools = []string{"a", ""} },
		"too long":      func(r *unlock.ApprovalRequest) { r.Tools = []string{"a", strings.Repeat("b", 129)} },
		"nine":          func(r *unlock.ApprovalRequest) { r.Tools = longNames(9) },
		"tool as well":  func(r *unlock.ApprovalRequest) { r.Tools, r.Tool = []string{"a", "b"}, "a" },
		"a single call": func(r *unlock.ApprovalRequest) { r.Tools, r.Minutes = []string{"a", "b"}, 0 },
	} {
		r := good
		change(&r)
		if _, err := e.client.Request(t.Context(), r); err == nil || !strings.Contains(err.Error(), approk.ErrInvalidParams.Error()) {
			t.Errorf("%s: Request() = %v, want ErrInvalidParams", name, err)
		}
	}
	if n := e.fake.Posts(); n != 0 {
		t.Errorf("%d POSTs, want none", n)
	}
}
