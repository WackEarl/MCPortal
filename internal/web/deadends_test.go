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
			if got := strings.Contains(body, hint+box); got != tc.long {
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
