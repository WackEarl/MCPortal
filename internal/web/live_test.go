package web

import (
	"bytes"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

var liveRegionRE = regexp.MustCompile(`data-live="(requests|grants|activity)"`)

// regionsOf returns the names of the live regions in the order they appear.
func regionsOf(body string) []string {
	var out []string
	for _, m := range liveRegionRE.FindAllStringSubmatch(body, -1) {
		out = append(out, m[1])
	}
	return out
}

func TestOverviewLoadsTheLiveScriptAndRegions(t *testing.T) {
	e := newEnv(t, true)
	e.mustLogin()
	_, body := e.get("/unlock")
	if !strings.Contains(body, `<script src="/static/live.js" defer></script>`) {
		t.Error("the overview does not load /static/live.js")
	}
	if got := strings.Join(regionsOf(body), ","); got != "requests,grants,activity" {
		t.Errorf("live regions of the overview = %q, want requests,grants,activity", got)
	}
	// Without JavaScript the page says it needs a reload.
	if !strings.Contains(body, "<noscript>") || !strings.Contains(body, "Reload it to see new requests") {
		t.Error("the overview lacks the note for browsers without JavaScript")
	}
	// Pages other than the overview do not poll.
	for _, path := range []string{"/unlock/audit", "/login"} {
		if _, other := e.get(path); strings.Contains(other, "live.js") {
			t.Errorf("GET %s loads the live script", path)
		}
	}
}

func TestLiveFragmentHasTheSamePartsAsTheOverview(t *testing.T) {
	e := newEnv(t, true)
	r := e.pendingRequest(`{"x":1}`)
	if _, err := e.svc.GrantInAdvance(t.Context(), "beta", "mail", "send", 30, "cli", "cli"); err != nil {
		t.Fatal(err)
	}
	e.mustLogin()
	_, page := e.get("/unlock")
	resp, live := e.get("/unlock/live")
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("GET /unlock/live = %d %q, want 200 text/html", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if got := strings.Join(regionsOf(live), ","); got != "requests,grants,activity" {
		t.Errorf("live regions of the fragment = %q", got)
	}
	for _, want := range []string{r.Code, `data-count="1"`, "/unlock/r/" + r.ID, `action="/unlock/lock"`, "Recent activity"} {
		if !strings.Contains(live, want) {
			t.Errorf("the fragment lacks %q:\n%s", want, live)
		}
	}
	// The overview is built from the same templates, so the fragment is a
	// part of it, character for character.
	for _, part := range strings.SplitAfter(live, "</div>\n") {
		if part != "" && !strings.Contains(page, strings.TrimSpace(part)) {
			t.Errorf("the overview does not contain this part of the fragment:\n%s", part)
		}
	}
	// A complete page would break the swap: no document around the parts.
	if strings.Contains(live, "<html") || strings.Contains(live, "<script") {
		t.Error("the fragment is a whole page")
	}
}

func TestLiveFragmentShowsNewRequestsAtOnce(t *testing.T) {
	e := newEnv(t, true)
	e.mustLogin()
	_, before := e.get("/unlock/live")
	if !strings.Contains(before, `data-count="0"`) {
		t.Fatalf("fragment without requests:\n%s", before)
	}
	r := e.pendingRequest(`{"x":1}`)
	_, after := e.get("/unlock/live")
	if !strings.Contains(after, `data-count="1"`) || !strings.Contains(after, r.Code) {
		t.Errorf("fragment after a request lacks it:\n%s", after)
	}
}

func TestLiveNeedsASessionAndAnswers401(t *testing.T) {
	e := newEnv(t, true)
	resp, body := e.get("/unlock/live")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET /unlock/live without a session = %d, want 401 (not a redirect, so the script can tell)", resp.StatusCode)
	}
	if strings.Contains(body, "data-live") {
		t.Error("the answer without a session contains the live parts")
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", resp.Header.Get("Cache-Control"))
	}
}

func TestLiveOffWithoutPassword(t *testing.T) {
	if resp, _ := newEnv(t, false).get("/unlock/live"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET /unlock/live without an operator password = %d, want 404 like the other pages", resp.StatusCode)
	}
}

// The refresh must not keep a session alive: a tab left open ends with the
// idle limit like any other.
func TestLivePollingDoesNotExtendTheSession(t *testing.T) {
	e := newEnv(t, true)
	e.mustLogin()
	e.get("/unlock") // the last real activity
	for range 5 {
		e.clk.Advance(sessionIdle / 6)
		if resp, _ := e.get("/unlock/live"); resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /unlock/live within the idle limit = %d, want 200", resp.StatusCode)
		}
	}
	e.clk.Advance(sessionIdle / 6 * 2) // now more than sessionIdle after the last real request
	if resp, _ := e.get("/unlock/live"); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET /unlock/live after the idle limit = %d, want 401: polling must not renew the session", resp.StatusCode)
	}
	if resp, _ := e.get("/unlock"); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("GET /unlock after the idle limit = %d, want the redirect to the login", resp.StatusCode)
	}
}

// The script is a file under script-src 'self'; fetching the fragment needs
// connect-src 'self' and nothing broader.
func TestCSPAllowsTheRefreshAndNothingElse(t *testing.T) {
	e := newEnv(t, true)
	e.mustLogin()
	for _, path := range []string{"/unlock", "/unlock/live"} {
		resp, _ := e.get(path)
		csp := resp.Header.Get("Content-Security-Policy")
		for _, want := range []string{"default-src 'none'", "script-src 'self'", "connect-src 'self'"} {
			if !strings.Contains(csp, want) {
				t.Errorf("GET %s: CSP %q lacks %s", path, csp, want)
			}
		}
		for _, bad := range []string{"unsafe", "data:", "*", "http:", "https:"} {
			if strings.Contains(csp, bad) {
				t.Errorf("GET %s: CSP %q contains %q", path, csp, bad)
			}
		}
	}
}

func TestLiveScriptCoversTheBehaviour(t *testing.T) {
	resp, js := newEnv(t, true).get("/static/live.js")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /static/live.js = %d", resp.StatusCode)
	}
	for _, want := range []string{
		`"/unlock/live"`,         // what it polls
		`"visibilitychange"`,     // pauses while the tab is hidden
		"document.hidden",        // and does not schedule then
		"resp.status === 401",    // ends with the session
		"document.activeElement", // does not take the focus away
		"live-announce",          // tells screen readers about new requests
		"MAX_DELAY",              // backs off after failures
	} {
		if !strings.Contains(js, want) {
			t.Errorf("live.js lacks %s", want)
		}
	}
	// Server HTML goes in as parsed nodes, never as a string.
	for _, bad := range []string{"eval(", "document.write", "XMLHttpRequest", "insertAdjacentHTML", "outerHTML"} {
		if strings.Contains(js, bad) {
			t.Errorf("live.js uses %s", bad)
		}
	}
	if regexp.MustCompile(`innerHTML\s*=[^=]`).MatchString(js) {
		t.Error("live.js assigns innerHTML")
	}
}

func TestEmptyStatesExplainWhatWillAppear(t *testing.T) {
	e := newEnv(t, true)
	e.mustLogin()
	_, body := e.get("/unlock")
	if strings.Contains(body, ">None.<") {
		t.Error("the overview still has a bare \"None.\"")
	}
	for _, want := range []string{
		"No open requests. When a bot calls a tool of a locked server, its request shows up here.",
		"Nothing is unlocked right now.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the overview lacks the empty state %q", want)
		}
	}
	// With data the empty states are gone.
	e.pendingRequest(`{"x":1}`)
	if _, err := e.svc.GrantInAdvance(t.Context(), "beta", "mail", "send", 30, "cli", "cli"); err != nil {
		t.Fatal(err)
	}
	_, full := e.get("/unlock")
	if strings.Contains(full, "No open requests") || strings.Contains(full, "Nothing is unlocked right now") {
		t.Error("the overview shows an empty state next to data")
	}
}

// The activity list is empty only before anything was recorded, which a
// signed-in page never sees; the template itself still has to say something.
func TestActivityEmptyState(t *testing.T) {
	var buf bytes.Buffer
	if err := templates.ExecuteTemplate(&buf, "live-activity", map[string]any{"Audit": nil}); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); !strings.Contains(got, "No activity yet.") || strings.Contains(got, "<ul") {
		t.Errorf("empty activity renders %q, want the empty state and no list", got)
	}
}

func TestSignOutReplacesLogOut(t *testing.T) {
	e := newEnv(t, true)
	_, login := e.get("/login")
	e.mustLogin()
	_, page := e.get("/unlock")
	if !strings.Contains(page, "<button>Sign out</button>") {
		t.Error("the header has no Sign out button")
	}
	if !strings.Contains(login, "Sign in") {
		t.Error("the login page does not say Sign in")
	}
	for _, body := range []string{login, page} {
		if strings.Contains(body, "Log out") || strings.Contains(body, "Log in") {
			t.Error("a page still says Log in or Log out")
		}
	}
}

func TestStyleSheetRespectsReducedMotion(t *testing.T) {
	_, css := newEnv(t, true).get("/static/style.css")
	i := strings.Index(css, "@media (prefers-reduced-motion: reduce)")
	if i < 0 {
		t.Fatal("style.css has no prefers-reduced-motion rule")
	}
	rule := css[i:]
	for _, want := range []string{"animation-duration", "transition-duration", "scroll-behavior"} {
		if !strings.Contains(rule, want) {
			t.Errorf("the reduced-motion rule lacks %s", want)
		}
	}
	if !strings.Contains(css, ".empty {") {
		t.Error("style.css lacks the empty-state style")
	}
}
