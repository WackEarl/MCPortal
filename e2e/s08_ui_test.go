package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mxschmitt/playwright-go"
)

// Scenario 8: the pages in a browser. Most scenarios go over HTTP; the browser
// is here for what only a browser shows: that the approval page names the
// request and can be used with the keyboard and with a finger, and that the
// pages of approk and MCPortal pass a first accessibility check on a desktop
// and on a 390 px phone, in the light and the dark theme. Screenshots go to the
// artifacts, and so does the Playwright trace of a test that failed (see
// newPage). E2E_BROWSER=0 skips all of it.

// profile is a way to look at a page.
type profile struct {
	name          string
	width, height int
	mobile, dark  bool
}

var (
	desktopLight = profile{"desktop-light", 1280, 900, false, false}
	phoneLight   = profile{"phone-light", 390, 844, true, false}
	profiles     = []profile{
		desktopLight,
		{"desktop-dark", 1280, 900, false, true},
		phoneLight,
		{"phone-dark", 390, 844, true, true},
	}
)

// startBrowser starts the Playwright driver and a headless Chromium for the
// test and stops both with it.
func startBrowser(t *testing.T) playwright.Browser {
	t.Helper()
	if os.Getenv("E2E_BROWSER") == "0" {
		t.Skip("E2E_BROWSER=0")
	}
	pw, err := playwright.Run()
	if err != nil {
		t.Fatalf("start playwright (is the browser installed? see README.md): %v", err)
	}
	br, err := pw.Chromium.Launch(playwright.BrowserTypeLaunchOptions{Headless: playwright.Bool(true)})
	if err != nil {
		_ = pw.Stop()
		t.Fatalf("launch chromium: %v", err)
	}
	t.Cleanup(func() {
		_ = br.Close()
		_ = pw.Stop()
	})
	return br
}

// pageLog collects what the browser complains about.
type pageLog struct {
	mu     sync.Mutex
	errors []string
}

func (l *pageLog) add(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errors = append(l.errors, s)
}

// assertClean fails the test for every console error and uncaught exception.
func (l *pageLog) assertClean(t *testing.T) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range l.errors {
		t.Errorf("browser console: %s", e)
	}
}

var fileSafe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func artifactPath(t *testing.T, dir, name string) string {
	t.Helper()
	d := filepath.Join(stack.artifacts, dir)
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(d, fileSafe.ReplaceAllString(name, "_"))
}

// newPage opens a fresh browser context (own cookies) in the profile. It has a
// fake client address, like the API clients, so that the logins of one test do
// not count against the limits of another.
//
// The Playwright trace of the context holds what the page sent and saw: the
// passwords typed in, a one-time code and the session cookies of this run. It
// is written to the artifacts only when the test failed (it is what one needs
// then), and the values of this run's secrets are blanked in it first
// (redactTrace). The artifact of a run is public in a public repository.
func newPage(t *testing.T, br playwright.Browser, p profile) (playwright.Page, *pageLog) {
	t.Helper()
	opts := playwright.BrowserNewContextOptions{
		Viewport:          &playwright.Size{Width: p.width, Height: p.height},
		ExtraHttpHeaders:  map[string]string{"X-Forwarded-For": freshIP()},
		IsMobile:          playwright.Bool(p.mobile),
		HasTouch:          playwright.Bool(p.mobile),
		DeviceScaleFactor: playwright.Float(map[bool]float64{true: 2, false: 1}[p.mobile]),
		Locale:            playwright.String("en-US"),
		ColorScheme:       playwright.ColorSchemeLight,
	}
	if p.dark {
		opts.ColorScheme = playwright.ColorSchemeDark
	}
	bc, err := br.NewContext(opts)
	if err != nil {
		t.Fatalf("new browser context: %v", err)
	}
	bc.SetDefaultTimeout(15000)
	if err := bc.Tracing().Start(playwright.TracingStartOptions{Screenshots: playwright.Bool(true), Snapshots: playwright.Bool(true)}); err != nil {
		t.Fatalf("start trace: %v", err)
	}
	t.Cleanup(func() {
		defer func() { _ = bc.Close() }()
		if !t.Failed() {
			_ = bc.Tracing().Stop() // no path: the trace is dropped
			return
		}
		var cookies []string
		if cs, err := bc.Cookies(); err == nil {
			for _, c := range cs {
				cookies = append(cookies, c.Value)
			}
		}
		file := artifactPath(t, "traces", t.Name()+"-"+p.name+".zip")
		if err := bc.Tracing().Stop(file); err != nil {
			t.Logf("write trace: %v", err)
			return
		}
		if err := redactTrace(file, append(secretValues(), cookies...)); err != nil {
			// An unredacted trace must not stay in the artifacts.
			_ = os.Remove(file)
			t.Logf("trace dropped, it could not be redacted: %v", err)
		}
	})
	page, err := bc.NewPage()
	if err != nil {
		t.Fatalf("new page: %v", err)
	}
	log := &pageLog{}
	page.OnConsole(func(m playwright.ConsoleMessage) {
		if m.Type() == "error" {
			loc := m.Location()
			log.add(fmt.Sprintf("%s (%s)", m.Text(), loc.URL))
		}
	})
	page.OnPageError(func(err error) { log.add("uncaught exception: " + err.Error()) })
	return page, log
}

func mustNav(t *testing.T, page playwright.Page, url string) {
	t.Helper()
	resp, err := page.Goto(url, playwright.PageGotoOptions{WaitUntil: playwright.WaitUntilStateLoad})
	if err != nil {
		t.Fatalf("open %s: %v", url, err)
	}
	if resp != nil && resp.Status() >= 400 {
		t.Fatalf("open %s: HTTP %d", url, resp.Status())
	}
}

func notLogin(u string) bool { return !strings.Contains(u, "/login") }

// signInApprok signs in on the login page of approk. totp may be empty.
func signInApprok(t *testing.T, page playwright.Page, user, password, totp string) {
	t.Helper()
	mustNav(t, page, stack.approk+"/login")
	if err := page.Locator("input[name=username]").Fill(user); err != nil {
		t.Fatal(err)
	}
	if err := page.Locator("input[name=password]").Fill(password); err != nil {
		t.Fatal(err)
	}
	if totp != "" {
		if err := page.Locator("input[name=totp]").Fill(totp); err != nil {
			t.Fatal(err)
		}
	}
	if err := page.Locator("button:has-text('Sign in')").Click(); err != nil {
		t.Fatal(err)
	}
	if err := page.WaitForURL(notLogin); err != nil {
		t.Fatalf("approk sign-in did not leave the login page (%s): %v", page.URL(), err)
	}
}

// signInPortal signs in the operator of MCPortal.
func signInPortal(t *testing.T, page playwright.Page) {
	t.Helper()
	mustNav(t, page, stack.mcportal+"/login")
	if err := page.Locator("#password").Fill(secret(t, "mcportal_operator_password")); err != nil {
		t.Fatal(err)
	}
	if err := page.Locator("button:has-text('Sign in')").Click(); err != nil {
		t.Fatal(err)
	}
	if err := page.WaitForURL(notLogin); err != nil {
		t.Fatalf("MCPortal sign-in did not leave the login page (%s): %v", page.URL(), err)
	}
}

var (
	axeOnce   sync.Once
	axeSource string
	axeErr    error
)

// axeJS is axe-core, installed by `npm ci` in e2e/axe (pinned by the lock file).
func axeJS(t *testing.T) string {
	t.Helper()
	axeOnce.Do(func() {
		b, err := os.ReadFile(filepath.Join("axe", "node_modules", "axe-core", "axe.min.js"))
		axeSource, axeErr = string(b), err
	})
	if axeErr != nil {
		t.Fatalf("axe-core is missing (run `npm ci` in e2e/axe): %v", axeErr)
	}
	return axeSource
}

type axeViolation struct {
	ID, Impact, Help string
	Nodes            []string
}

const axeRun = `async () => {
  const r = await axe.run(document, {runOnly: {type: 'tag', values: ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa']}});
  return JSON.stringify(r.violations.map(v => ({ID: v.id, Impact: v.impact, Help: v.help, Nodes: v.nodes.slice(0, 3).map(n => n.target.join(' '))})));
}`

// smallTargets lists the visible controls that are smaller than min CSS pixels
// in either direction.
const smallTargets = `(min) => {
  const out = [];
  for (const e of document.querySelectorAll('a[href], button, input:not([type=hidden]), select, textarea, summary, [role=button]')) {
    if (e.closest('.skip-link') || e.classList.contains('skip-link')) continue;
    const cs = getComputedStyle(e);
    if (cs.visibility === 'hidden' || cs.display === 'none') continue;
    const r = e.getBoundingClientRect();
    if (r.width === 0 || r.height === 0) continue;
    // half a pixel of rounding is not a small target (a 43.6 px button is 44)
    if (r.width + 0.5 < min || r.height + 0.5 < min) {
      // a link inside a sentence is exempt, like in WCAG 2.5.8
      if (e.tagName === 'A' && cs.display === 'inline') continue;
      out.push(e.tagName.toLowerCase() + ' "' + (e.innerText || e.value || e.getAttribute('aria-label') || '').trim().slice(0, 30) + '" ' + Math.round(r.width) + 'x' + Math.round(r.height));
    }
  }
  return JSON.stringify(out);
}`

// audit looks at the page that is open: a screenshot for the artifacts, axe
// (serious and critical findings fail, the rest is logged), no sideways
// scrolling, and on a phone the size of the touch targets.
func audit(t *testing.T, page playwright.Page, p profile, name string) {
	t.Helper()
	t.Run(p.name+"/"+name, func(t *testing.T) {
		if err := page.WaitForLoadState(playwright.PageWaitForLoadStateOptions{State: playwright.LoadStateNetworkidle}); err != nil {
			t.Fatalf("wait for %s: %v", page.URL(), err)
		}
		if _, err := page.Screenshot(playwright.PageScreenshotOptions{Path: playwright.String(artifactPath(t, "screenshots", p.name+"-"+name+".png")), FullPage: playwright.Bool(true)}); err != nil {
			t.Errorf("screenshot: %v", err)
		}

		if _, err := page.Evaluate(axeJS(t)); err != nil {
			t.Fatalf("load axe-core into %s: %v", page.URL(), err)
		}
		raw, err := page.Evaluate(axeRun)
		if err != nil {
			t.Fatalf("axe on %s: %v", page.URL(), err)
		}
		var found []axeViolation
		if err := json.Unmarshal([]byte(fmt.Sprint(raw)), &found); err != nil {
			t.Fatalf("axe answer: %v", err)
		}
		for _, v := range found {
			msg := fmt.Sprintf("axe %s (%s): %s at %s", v.ID, v.Impact, v.Help, strings.Join(v.Nodes, "; "))
			if v.Impact == "serious" || v.Impact == "critical" {
				t.Error(msg)
			} else {
				t.Log(msg)
			}
		}

		over, err := page.Evaluate(`() => document.documentElement.scrollWidth - window.innerWidth`)
		if err != nil {
			t.Fatalf("measure the page: %v", err)
		}
		if n, _ := over.(float64); n > 1 {
			t.Errorf("the page scrolls sideways by %.0f px at %d px width", n, p.width)
		}

		for _, min := range []int{24, 44} {
			raw, err := page.Evaluate(smallTargets, min)
			if err != nil {
				t.Fatalf("measure the targets: %v", err)
			}
			var small []string
			_ = json.Unmarshal([]byte(fmt.Sprint(raw)), &small)
			switch {
			case len(small) == 0:
			case min == 24 && p.mobile:
				t.Errorf("touch targets under 24 px: %s", strings.Join(small, "; "))
			case min == 44 && p.mobile:
				t.Logf("touch targets under 44 px (advice, not a failure): %s", strings.Join(small, "; "))
			}
		}
	})
}

// Pages of approk and MCPortal, signed in, in the light and dark theme on a
// desktop and on a phone.
func TestS08PagesAreUsable(t *testing.T) {
	br := startBrowser(t)

	b := newBot(t, 20)
	u := mustLocked(t, b.echo("s08 pages"))
	if u.ApprovalURL == "" || u.RequestID == "" {
		t.Fatalf("no approval for the browser to show: %s", u.ApprovalError)
	}
	info := loginApprover(t).approval(u.ApprovalURL)

	for _, p := range profiles {
		t.Run(p.name, func(t *testing.T) {
			page, log := newPage(t, br, p)

			mustNav(t, page, stack.approk+"/login")
			audit(t, page, p, "approk-login")
			signInApprok(t, page, "approver", secret(t, "approk_approver_password"), "")
			mustNav(t, page, stack.approk+"/")
			audit(t, page, p, "approk-inbox")
			mustNav(t, page, stack.approk+"/approvals/"+approvalID(u.ApprovalURL))
			audit(t, page, p, "approk-approval")
			mustNav(t, page, stack.approk+"/runs/"+info.RunID)
			audit(t, page, p, "approk-run")

			mustNav(t, page, stack.mcportal+"/login")
			audit(t, page, p, "mcportal-login")
			signInPortal(t, page)
			mustNav(t, page, stack.mcportal+"/unlock")
			audit(t, page, p, "mcportal-unlock")
			mustNav(t, page, stack.mcportal+"/unlock/r/"+u.RequestID)
			audit(t, page, p, "mcportal-request")
			mustNav(t, page, stack.mcportal+"/servers")
			audit(t, page, p, "mcportal-servers")

			log.assertClean(t)
		})
	}
}

// focusedControl names the element that has the keyboard focus.
const focusedControl = `() => {
  const e = document.activeElement;
  if (!e || e === document.body) return '';
  return e.tagName.toLowerCase() + '|' + (e.innerText || e.value || '').trim();
}`

// focusRing says whether the focused element shows that it has the focus.
const focusRing = `() => {
  const cs = getComputedStyle(document.activeElement);
  const outline = cs.outlineStyle !== 'none' && parseFloat(cs.outlineWidth) > 0;
  return outline || (cs.boxShadow !== 'none' && cs.boxShadow !== '');
}`

// Scenario 1 in the browser, desktop: the approver signs in with a password and
// a second factor, finds the code and the arguments on the approval page,
// reaches Approve with the Tab key alone and presses Enter. The single-call
// grant then lets the call through exactly once.
func TestS08ApproveWithTheKeyboard(t *testing.T) {
	br := startBrowser(t)
	b := newBot(t, 18)
	before := getDummyStats(t)
	u := mustLocked(t, b.echo("s08 keyboard"))
	if u.ApprovalURL == "" {
		t.Fatalf("no approval URL: %s", u.ApprovalError)
	}

	page, log := newPage(t, br, desktopLight)
	signInApprok(t, page, "admin", secret(t, "approk_bootstrap_password"), freshTOTP(t))
	mustNav(t, page, stack.approk+"/approvals/"+approvalID(u.ApprovalURL))

	body, err := page.Locator("main").InnerText()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{u.Code, "s08 keyboard", "23 bytes"} {
		if !strings.Contains(body, want) {
			t.Errorf("the approval page does not show %q:\n%s", want, clip(body, 1500))
		}
	}

	reached := false
	for range 60 {
		if err := page.Keyboard().Press("Tab"); err != nil {
			t.Fatal(err)
		}
		f, err := page.Evaluate(focusedControl)
		if err != nil {
			t.Fatal(err)
		}
		if s, _ := f.(string); s == "button|Approve" {
			reached = true
			break
		}
	}
	if !reached {
		t.Fatal("the Tab key does not reach the Approve button")
	}
	if ring, _ := page.Evaluate(focusRing); ring != true {
		t.Error("the focused Approve button shows no focus indicator")
	}
	if _, err := page.Screenshot(playwright.PageScreenshotOptions{Path: playwright.String(artifactPath(t, "screenshots", "keyboard-approve-focused.png")), FullPage: playwright.Bool(true)}); err != nil {
		t.Errorf("screenshot: %v", err)
	}
	if err := page.Keyboard().Press("Enter"); err != nil {
		t.Fatal(err)
	}

	waitFor(t, "approk to show the approval as approved", 20*time.Second, func() bool {
		return loginApprover(t).approval(u.ApprovalURL).State == "approved"
	})
	if res := b.waitEcho("s08 keyboard"); !res.isOK("s08 keyboard") {
		t.Fatalf("unexpected answer: %s", clip(res.Text, 300))
	}
	if got := getDummyStats(t); got.Echo != before.Echo+1 {
		t.Fatalf("echo calls %d -> %d, want exactly one", before.Echo, got.Echo)
	}
	if r := b.echo("s08 keyboard"); r.Code() != "locked" {
		t.Fatalf("the single-call grant worked twice: %s", clip(r.Text, 300))
	}
	log.assertClean(t)
}

// Scenario 1 in the browser, phone: the time window is approved with a tap on a
// 390 px screen.
func TestS08ApproveOnAPhone(t *testing.T) {
	br := startBrowser(t)
	b := newBot(t, 19)
	r := b.requestWindow(5, "s08 phone")
	u, ok := r.Unlock()
	if r.IsError || !ok || u.ApprovalURL == "" {
		t.Fatalf("request_unlock: %s", clip(r.Text, 400))
	}

	page, log := newPage(t, br, phoneLight)
	signInApprok(t, page, "approver", secret(t, "approk_approver_password"), "")
	mustNav(t, page, stack.approk+"/approvals/"+approvalID(u.ApprovalURL))
	body, err := page.Locator("main").InnerText()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{u.Code, b.name, "5"} {
		if !strings.Contains(body, want) {
			t.Errorf("the approval page does not show %q:\n%s", want, clip(body, 1500))
		}
	}
	// The exact name: the user button in the header is called "approver".
	btn := page.GetByRole("button", playwright.PageGetByRoleOptions{Name: "Approve", Exact: playwright.Bool(true)})
	if err := btn.ScrollIntoViewIfNeeded(); err != nil {
		t.Fatal(err)
	}
	if box, err := btn.BoundingBox(); err != nil || box.Width < 44 || box.Height < 44 {
		t.Errorf("the Approve button is small for a finger: %+v (%v)", box, err)
	}
	if _, err := page.Screenshot(playwright.PageScreenshotOptions{Path: playwright.String(artifactPath(t, "screenshots", "phone-approve.png"))}); err != nil {
		t.Errorf("screenshot: %v", err)
	}
	if err := btn.Tap(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "approk to show the approval as approved", 20*time.Second, func() bool {
		return loginApprover(t).approval(u.ApprovalURL).State == "approved"
	})
	b.waitEcho("window on the phone")
	for _, text := range []string{"second", "third"} {
		if r := b.echo(text); !r.isOK(text) {
			t.Fatalf("call %q inside the window: %s", text, clip(r.Text, 300))
		}
	}
	log.assertClean(t)
}
