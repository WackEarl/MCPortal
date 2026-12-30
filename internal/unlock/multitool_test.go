package unlock

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/store"
)

// listEnv is a service whose settings of the server "mail" can change.
type listEnv struct {
	*env
	maxMinutes, maxTools atomic.Int32
	unlocked             atomic.Pointer[string] // a tool that is not locked (any more)
}

func newListEnv(t *testing.T) *listEnv {
	t.Helper()
	clk := clock.NewFake(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "data"), clk)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e := &listEnv{env: &env{st: st, clk: clk, appr: &fakeApprover{outcomes: map[string]Outcome{}}}}
	e.maxMinutes.Store(60)
	e.maxTools.Store(8)
	e.unlock("read")
	e.svc = New(Options{
		Store: st, Clock: clk, Approver: e.appr,
		Limits:     func(server string) (int, bool) { return int(e.maxMinutes.Load()), server == "mail" },
		MaxTools:   func(string) int { return int(e.maxTools.Load()) },
		ToolLocked: func(server, tool string) bool { return server == "mail" && tool != *e.unlocked.Load() },
	})
	return e
}

func (e *listEnv) unlock(tool string) { e.unlocked.Store(&tool) }

func (e *listEnv) ask(t *testing.T, tools ...string) Status {
	t.Helper()
	st, err := e.svc.RequestUnlock(t.Context(), Ask{Bot: "alpha", Server: "mail", Tools: tools})
	if err != nil {
		t.Fatalf("RequestUnlock(%v) = %v", tools, err)
	}
	return st
}

func (e *listEnv) open(t *testing.T, bot, tool string) bool {
	t.Helper()
	_, ok, err := e.svc.UnlockedUntil(t.Context(), bot, "mail", tool)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func TestMultiToolOpensExactlyTheList(t *testing.T) {
	e := newEnv(t, true) // without MaxTools: the default
	st, err := e.svc.RequestUnlock(t.Context(), Ask{Bot: "alpha", Server: "mail", Tools: []string{"a", "b"}})
	if err != nil || st.Granted || st.Other || st.Request.Tool != "" || !slices.Equal(st.Request.Tools, []string{"a", "b"}) {
		t.Fatalf("RequestUnlock() = %+v, %v", st, err)
	}
	if r := e.appr.last(); r.Tool != "" || !slices.Equal(r.Tools, []string{"a", "b"}) {
		t.Errorf("the approval service was asked about %q %v, want the list", r.Tool, r.Tools)
	}
	if _, err := e.svc.Decide(t.Context(), st.Request.ID, true, nil, "cli", "op"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		bot, tool string
		want      bool
	}{{"alpha", "a", true}, {"alpha", "b", true}, {"alpha", "c", false}, {"beta", "a", false}} {
		if err := e.svc.Gate(t.Context(), call(tc.bot, tc.tool, `{}`)); (err == nil) != tc.want {
			t.Errorf("Gate(%s, %s) = %v, want open %v", tc.bot, tc.tool, err, tc.want)
		}
	}
}

func TestMultiToolRefusedLists(t *testing.T) {
	e := newListEnv(t)
	e.maxTools.Store(3)
	for name, tc := range map[string]struct {
		ask  Ask
		want string
	}{
		"empty":          {Ask{Tools: []string{}}, "between 1 and 3"},
		"too many":       {Ask{Tools: []string{"a", "b", "c", "d"}}, "between 1 and 3"},
		"pattern":        {Ask{Tools: []string{"a", "b*"}}, "not the pattern"},
		"twice":          {Ask{Tools: []string{"a", "b", "a"}}, `names "a" twice`},
		"no name":        {Ask{Tools: []string{"a", ""}}, "1 to 128 characters"},
		"long name":      {Ask{Tools: []string{"a", strings.Repeat("x", 129)}}, "1 to 128 characters"},
		"not locked":     {Ask{Tools: []string{"a", "read"}}, `tool "read"`},
		"tool and tools": {Ask{Tool: "a", Tools: []string{"a", "b"}}, "not both"},
		"neither":        {Ask{}, "a tool is required"},
	} {
		tc.ask.Bot, tc.ask.Server = "alpha", "mail"
		if _, err := e.svc.RequestUnlock(t.Context(), tc.ask); !errors.Is(err, ErrNotAllowed) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want ErrNotAllowed with %q", name, err, tc.want)
		}
	}
	e.maxTools.Store(1)
	if _, err := e.svc.RequestUnlock(t.Context(), Ask{Bot: "alpha", Server: "mail", Tools: []string{"a", "b"}}); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("a list with maxTools 1: %v, want ErrNotAllowed", err)
	}
	if reqs, err := e.st.ListRequests(t.Context(), false); err != nil || len(reqs) != 0 {
		t.Errorf("requests = %+v, %v, want none", reqs, err)
	}
	if st := e.ask(t, "a"); st.Request.Tool != "a" || st.Request.Tools != nil {
		t.Errorf("a list of one = %+v, want a request for the tool", st.Request)
	}
}

// Settings that changed between the request and the decision count, whichever
// way the approval comes: the request ends and nothing is granted in part.
func TestMultiToolSettingsAtTheDecision(t *testing.T) {
	changes := map[string]func(*listEnv){
		"maxTools lowered":    func(e *listEnv) { e.maxTools.Store(1) },
		"a tool not locked":   func(e *listEnv) { e.unlock("b") },
		"nothing has changed": func(*listEnv) {},
	}
	for name, change := range changes {
		for _, via := range []string{"password", "cli", "approk"} {
			t.Run(name+" "+via, func(t *testing.T) {
				e := newListEnv(t)
				var events []store.GrantEvent
				e.st.SetGrantObserver(func(ev store.GrantEvent) { events = append(events, ev) })
				r := e.ask(t, "a", "b").Request
				change(e)
				want := name == "nothing has changed"
				if via == "approk" {
					e.appr.set(r.RunID, Outcome{Decision: Approved, CreatedAt: e.clk.Now(), Params: map[string]string{
						"server": "mail", "minutes": "60", "tool": "", "tools": "a, b", "code": r.Code, "bot": "alpha"}})
					if err := e.svc.ReconcileRun(t.Context(), r.RunID); err != nil {
						t.Fatal(err)
					}
				} else if _, err := e.svc.Decide(t.Context(), r.ID, true, nil, via, "op"); (err == nil) != want || err != nil && !errors.Is(err, ErrNotAllowed) {
					t.Errorf("Decide() = %v, want granted %v", err, want)
				}
				got, err := e.st.GetRequest(t.Context(), r.ID)
				if err != nil {
					t.Fatal(err)
				}
				if want {
					if got.State != store.StateGranted || !e.open(t, "alpha", "a") || !e.open(t, "alpha", "b") || len(events) != 1 {
						t.Errorf("request %s, events %+v, want both tools open and one event", got.State, events)
					}
					return
				}
				if got.State != store.StateExpired || e.open(t, "alpha", "a") || e.open(t, "alpha", "b") || len(events) != 0 {
					t.Errorf("request %s, events %+v, want it expired without a grant", got.State, events)
				}
				// A run that nobody decided at the approval service is cancelled.
				e.tickOnce(t)
				if cancelled := slices.Contains(e.appr.cancels(), r.RunID); cancelled != (via != "approk") {
					t.Errorf("run cancelled = %v", cancelled)
				}
			})
		}
	}
}

// Denying a list needs no valid settings.
func TestMultiToolDenyAfterALoweredLimit(t *testing.T) {
	e := newListEnv(t)
	r := e.ask(t, "a", "b").Request
	e.maxTools.Store(1)
	if got, err := e.svc.Decide(t.Context(), r.ID, false, nil, "password", "op"); err != nil || got.State != store.StateDenied {
		t.Errorf("Decide(deny) = %+v, %v", got, err)
	}
}

func TestMultiToolWindowsFollowALoweredMaxMinutes(t *testing.T) {
	e := newListEnv(t)
	r := e.ask(t, "a", "b").Request
	if _, err := e.svc.Decide(t.Context(), r.ID, true, nil, "cli", "op"); err != nil {
		t.Fatal(err)
	}
	e.maxMinutes.Store(10)
	e.clk.Advance(9 * time.Minute)
	if !e.open(t, "alpha", "a") || !e.open(t, "alpha", "b") {
		t.Error("a window ended before the lowered limit")
	}
	e.clk.Advance(2 * time.Minute)
	if e.open(t, "alpha", "a") || e.open(t, "alpha", "b") {
		t.Error("a window outlives the lowered limit")
	}
}

// Granted means that every tool of the list is open; until then the request is
// for the whole list.
func TestMultiToolGrantedOnlyIfAllAreOpen(t *testing.T) {
	e := newListEnv(t)
	if _, err := e.svc.GrantInAdvance(t.Context(), "alpha", "mail", "a", 20, "cli", "op"); err != nil {
		t.Fatal(err)
	}
	st := e.ask(t, "a", "b")
	if st.Granted || !slices.Equal(st.Request.Tools, []string{"a", "b"}) {
		t.Fatalf("with one window: %+v, want a request for the whole list", st)
	}
	if _, err := e.svc.GrantInAdvance(t.Context(), "alpha", "mail", "b", 40, "cli", "op"); err != nil {
		t.Fatal(err)
	}
	if st := e.ask(t, "b", "a"); !st.Granted || !st.UnlockedUntil.Equal(e.clk.Now().Add(20*time.Minute)) {
		t.Errorf("with both windows: %+v, want granted until the first one ends", st)
	}
}

func TestMultiToolSameListIsTheSameRequest(t *testing.T) {
	e := newListEnv(t)
	first := e.ask(t, "a", "b")
	if st := e.ask(t, "b", "a"); st.Other || st.Request.ID != first.Request.ID {
		t.Errorf("the same tools in another order: %+v, want the open request", st)
	}
	for _, tools := range [][]string{{"a"}, {"a", "c"}, {"a", "b", "c"}} {
		if st := e.ask(t, tools...); !st.Other || st.Request.ID != first.Request.ID {
			t.Errorf("asking for %v: %+v, want the open request as another one", tools, st)
		}
	}
	le := lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "a", `{}`)))
	if !le.Other || le.Request.ID != first.Request.ID {
		t.Errorf("a call during the request: %+v, want the open request", le)
	}
}

func TestMultiToolReplacesAnOpenSingleCall(t *testing.T) {
	e := newListEnv(t)
	single := lockedErr(t, e.svc.Gate(t.Context(), call("alpha", "b", `{}`))).Request
	if st := e.ask(t, "a", "b"); st.Other || st.Request.ID == single.ID {
		t.Errorf("RequestUnlock() = %+v, want a new request", st)
	}
	if r, err := e.st.GetRequest(t.Context(), single.ID); err != nil || r.DecidedVia != "superseded" {
		t.Errorf("single call = %+v, %v, want it superseded", r, err)
	}
}

// The one answer "denied" after a denial is given for every tool of the list.
func TestMultiToolDenialIsToldPerTool(t *testing.T) {
	e := newListEnv(t)
	r := e.ask(t, "a", "b").Request
	if _, err := e.svc.Decide(t.Context(), r.ID, false, nil, "cli", "op"); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(3 * time.Minute) // past the cooldown
	for _, tool := range []string{"a", "b"} {
		if _, ok := errors.AsType[*DeniedError](e.svc.Gate(t.Context(), call("alpha", tool, `{}`))); !ok {
			t.Errorf("first call of %s after the denial is not told about it", tool)
		}
	}
	if err := e.svc.Gate(t.Context(), call("alpha", "a", `{}`)); !errors.Is(err, ErrLocked) {
		t.Errorf("second call = %v, want a new request", err)
	}
}
