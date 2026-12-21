package web

import (
	"errors"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/unlock"
)

// What a bot writes (a tool name, its own name) must not reach the operator's
// browser with an invisible or direction-changing character in it: a
// right-to-left mark could turn one tool name into another, an escape
// character or a line break could fake a line of the page.
const (
	evilTool = "send\x1b[31m\u202egnorw"
	evilBot  = "bot\u202ed\x1b[2J"
	// A bot names the server of its call too.
	evilServer = "mail\u202eevil"
)

// hiddenField is a hidden field of a form. The button that locks an unlock again
// sends the bot and the server as they are stored, so its fields are not written
// out (TestLockNowSendsTheNamesAsStored checks them).
var hiddenField = regexp.MustCompile(`<input type="hidden"[^>]*>`)

// assertWrittenOut checks that body has no raw escape or right-to-left
// character and has each of want, which is the same text written as \uXXXX.
func assertWrittenOut(t *testing.T, page, body string, want ...string) {
	t.Helper()
	body = hiddenField.ReplaceAllString(body, "")
	for _, bad := range []string{"\x1b", "\u202e"} {
		if strings.Contains(body, bad) {
			t.Errorf("%s has %q raw", page, bad)
		}
	}
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("%s does not have %q written out", page, w)
		}
	}
}

func (e *env) requestOf(bot, server, tool string) store.UnlockRequest {
	e.t.Helper()
	le, ok := errors.AsType[*unlock.LockedError](e.svc.Gate(e.t.Context(), unlock.Call{Bot: bot, Server: server, Tool: tool, Args: []byte("{}")}))
	if !ok {
		e.t.Fatal("Gate() did not create a request")
	}
	return le.Request
}

func TestRequestPageWritesBotTextSafely(t *testing.T) {
	e := newEnv(t, true)
	r := e.requestOf(evilBot, evilServer, evilTool)
	e.mustLogin()
	_, body := e.get("/unlock/r/" + r.ID)
	assertWrittenOut(t, "the request page", body, `send\u001b[31m\u202egnorw`, `bot\u202ed\u001b[2J`, `mail\u202eevil`)
}

func TestOverviewWritesBotTextSafely(t *testing.T) {
	e := newEnv(t, true)
	e.requestOf(evilBot, evilServer, evilTool)
	// The active unlock is for the bad bot and server too: both are written in
	// its line and again in the text for a screen reader.
	if _, err := e.svc.GrantInAdvance(t.Context(), evilBot, evilServer, evilTool, 15, "cli", "cli"); err != nil {
		t.Fatal(err)
	}
	if err := e.st.Audit(t.Context(), store.AuditEntry{Actor: evilBot, Event: "test"}); err != nil {
		t.Fatal(err)
	}
	e.mustLogin()
	_, body := e.get("/unlock")
	const tool = `<code>send\u001b[31m\u202egnorw</code>`
	assertWrittenOut(t, "the overview", body, tool, `bot\u202ed\u001b[2J`, `mail\u202eevil`)
	// The open request and the active unlock both name the tool.
	if n := strings.Count(body, tool); n != 2 {
		t.Errorf("the overview writes the tool out %d times, want 2 (request, unlock)", n)
	}
}

func TestAuditPageWritesBotTextSafely(t *testing.T) {
	e := newEnv(t, true)
	if err := e.st.Audit(t.Context(), store.AuditEntry{Actor: evilBot, Event: "test", Bot: evilBot, Server: "mail\u202e", Tool: evilTool, Detail: evilTool}); err != nil {
		t.Fatal(err)
	}
	e.mustLogin()
	_, body := e.get("/unlock/audit")
	assertWrittenOut(t, "the audit page", body, `send\u001b[31m\u202egnorw`, `bot\u202ed\u001b[2J`, `mail\u202e`)
	// Each of actor, bot, tool and detail names it: four fields with the same text.
	if n := strings.Count(body, `\u202e`); n != 5 {
		t.Errorf("the audit page writes the right-to-left mark out %d times, want 5 (actor, bot, server, tool, detail)", n)
	}
}

// The button that locks an unlock again sends the bot and the server as they
// are stored; writing a name out for the eye must not change what it sends.
func TestLockNowSendsTheNamesAsStored(t *testing.T) {
	e := newEnv(t, true)
	if _, err := e.svc.GrantInAdvance(t.Context(), evilBot, evilServer, "send", 15, "cli", "cli"); err != nil {
		t.Fatal(err)
	}
	e.mustLogin()
	_, body := e.get("/unlock")
	for field, want := range map[string]string{"bot": evilBot, "server": evilServer} {
		m := regexp.MustCompile(`name="` + field + `" value="([^"]*)"`).FindStringSubmatch(body)
		if m == nil || html.UnescapeString(m[1]) != want {
			t.Fatalf("the lock button sends %s %q, want the stored name %q", field, m, want)
		}
	}
	if resp, _ := e.post("/unlock/lock", url.Values{"csrf": {csrfOf(t, body)}, "bot": {evilBot}, "server": {evilServer}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("lock = %d", resp.StatusCode)
	}
	if g, err := e.st.ListGrants(t.Context()); err != nil || len(g) != 0 {
		t.Errorf("grants after lock = %v, %v, want none", g, err)
	}
}
