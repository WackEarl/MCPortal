package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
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
