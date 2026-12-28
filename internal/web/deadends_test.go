package web

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// noDurations is an unlock service whose server offers no time window
// (maxMinutes: 0).
type noDurations struct{ Unlocker }

func (noDurations) MaxMinutes(string) (int, bool) { return 0, true }

func tooLargeArgs() string { return `{"text":"` + strings.Repeat("a", 9000) + `"}` }

// mainOf is the page without its head, for failure messages.
func mainOf(body string) string {
	_, rest, _ := strings.Cut(body, "<main")
	return rest
}

// TestDenyWithoutDuration: the duration is required to unlock, never to deny.
func TestDenyWithoutDuration(t *testing.T) {
	for name, mod := range map[string]func(*Options){
		"durations":     nil,
		"maxMinutes: 0": func(o *Options) { o.Unlock = noDurations{o.Unlock} },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnvWith(t, true, mod)
			e.mustLogin()
			req := e.pendingRequest(tooLargeArgs())
			_, body := e.get("/unlock/r/" + req.ID)
			if !strings.Contains(body, `name="minutes" required`) {
				t.Error("the duration is not required")
			}
			if !strings.Contains(body, `name="action" value="deny" formnovalidate>Deny<`) {
				t.Error("the Deny button asks for a duration")
			}
			if !strings.Contains(body, `name="action" value="grant">Unlock<`) {
				t.Error("the Unlock button no longer asks for a duration")
			}
			resp, _ := e.post("/unlock/r/"+req.ID, url.Values{"csrf": {csrfOf(t, body)}, "action": {"deny"}})
			if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/unlock?done=denied" {
				t.Errorf("deny without minutes = %d %s", resp.StatusCode, resp.Header.Get("Location"))
			}
		})
	}
}

// TestArgsBoxAccessible: the box of the arguments can be reached with the
// keyboard, and long arguments of an open request are announced.
func TestArgsBoxAccessible(t *testing.T) {
	const box = `<pre class="args" tabindex="0" role="region" aria-label="Arguments of this call">`
	const hint = `<p class="muted">The arguments are longer than the box. Scroll to the end before you decide.</p>`
	lines, _ := json.Marshal(map[string]any{"list": make([]int, 40)})
	for name, tc := range map[string]struct {
		args string
		long bool
	}{
		"40 short lines": {string(lines), true},
		"one long line":  {`{"text":"` + strings.Repeat("a", 2000) + `"}`, true},
		"5 short lines":  {`{"a":1,"b":2,"c":3}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, true)
			e.mustLogin()
			req := e.pendingRequest(tc.args)
			_, body := e.get("/unlock/r/" + req.ID)
			if !strings.Contains(body, box) {
				t.Error("the box is not reachable with the keyboard")
			}
			if got := strings.Contains(body, hint+"\n"+box); got != tc.long {
				t.Errorf("hint above the box = %v, want %v", got, tc.long)
			}
			// Once the request has run out, there is nothing left to decide.
			e.clk.Advance(req.ExpiresAt.Sub(e.clk.Now()) + time.Second)
			e.mustLogin()
			if _, body = e.get("/unlock/r/" + req.ID); strings.Contains(body, "longer than the box") {
				t.Error("hint on a request that is no longer open")
			}
			if strings.Contains(body, `<pre class="args"`) && !strings.Contains(body, box) {
				t.Error("the box of an ended request is not reachable with the keyboard")
			}
		})
	}
	for _, tc := range []struct {
		text string
		long bool
	}{
		{strings.Repeat("x\n", 14) + "x", false},
		{strings.Repeat("x\n", 15) + "x", true},
		{strings.Repeat("\n", 15), true}, // an empty line takes a line too
		{strings.Repeat("ä", 15*40), false},
		{strings.Repeat("ä", 15*40+1), true},
	} {
		if got := argsLong(tc.text); got != tc.long {
			t.Errorf("argsLong(%d bytes, %d breaks) = %v, want %v", len(tc.text), strings.Count(tc.text, "\n"), got, tc.long)
		}
	}
}

// TestDeadEndLinks: the refusals say where to go on, and every target stays
// on MCPortal's own pages.
func TestDeadEndLinks(t *testing.T) {
	link := func(href, text string) string { return `<p><a href="` + href + `">` + text + `</a></p>` }
	check := func(t *testing.T, resp *http.Response, body, title, want string) {
		t.Helper()
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "<h1>"+title+"</h1>") || !strings.Contains(body, want) {
			t.Errorf("%d, want 403 %q with %s in:\n%s", resp.StatusCode, title, want, mainOf(body))
		}
		if strings.Contains(body, "evil") {
			t.Error("a foreign target is on the page")
		}
	}
	e := newEnv(t, true)
	e.mustLogin()
	req := e.pendingRequest(`{"a":1}`)
	csrf := e.pageCSRF()

	form := url.Values{"csrf": {"stale"}, "action": {"deny"}}
	resp, body := e.post("/unlock/r/"+req.ID, form)
	check(t, resp, body, "Form expired", link("/unlock/r/"+req.ID, "Reload the page"))
	resp, body = e.post("/unlock/advance", form)
	check(t, resp, body, "Form expired", link("/unlock", "Reload the page"))

	e.clk.Advance(sessionIdle + time.Minute)
	form.Set("csrf", csrf)
	resp, body = e.post("/unlock/r/"+req.ID, form)
	check(t, resp, body, "Not signed in", link("/login?next=%2Funlock%2Fr%2F"+req.ID, "Sign in"))
	resp, body = e.post("/unlock/lock", form)
	check(t, resp, body, "Not signed in", link("/login?next=%2Funlock", "Sign in"))

	for next, want := range map[string]string{
		"/status":              "/login?next=%2Fstatus",
		"//evil.example":       "/login?next=%2Funlock",
		"https://evil.example": "/login?next=%2Funlock",
	} {
		form := url.Values{"csrf": {"stale"}, "password": {testPassword}, "next": {next}}
		c := e.client()
		resp, body = e.do(c, http.MethodPost, "/login", form)
		check(t, resp, body, "Sign-in cookie missing", link(want, "Reload the login page"))
		e.do(c, http.MethodGet, "/login", nil)
		resp, body = e.do(c, http.MethodPost, "/login", form)
		check(t, resp, body, "Form expired", link(want, "Reload the login page"))
	}
}

// TestThrottleWords: the pause after failed logins is said in words, rounded
// up.
func TestThrottleWords(t *testing.T) {
	for d, want := range map[time.Duration]string{
		time.Nanosecond:          "1 second",
		400 * time.Millisecond:   "1 second",
		time.Second:              "1 second",
		1100 * time.Millisecond:  "2 seconds",
		30 * time.Second:         "30 seconds",
		59 * time.Second:         "59 seconds",
		59500 * time.Millisecond: "1 minute",
		time.Minute:              "1 minute",
		61 * time.Second:         "2 minutes",
		15 * time.Minute:         "15 minutes",
	} {
		if got := waitWords(d); got != want {
			t.Errorf("waitWords(%v) = %q, want %q", d, got, want)
		}
	}
	e := newEnv(t, true)
	for range freeFailuresPerIP {
		e.login(e.c, "wrong password!!", "")
	}
	e.clk.Advance(600 * time.Millisecond)
	_, body := e.get("/login")
	resp, body := e.post("/login", url.Values{"csrf": {csrfOf(t, body)}, "password": {testPassword}})
	if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(body, "Too many failed logins. Wait 1 second and try again.") {
		t.Errorf("throttled = %d:\n%s", resp.StatusCode, mainOf(body))
	}
	if got := resp.Header.Get("Retry-After"); got != "1" {
		t.Errorf("Retry-After = %q", got)
	}
}
