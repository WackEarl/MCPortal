package web

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testCommit = "0123456789abcdef0123456789abcdef01234567"

func statusEnv(t *testing.T, mod func(*Options)) *env {
	t.Helper()
	e := newEnvWith(t, true, mod)
	e.mustLogin()
	return e
}

func releaseServer(t *testing.T, body string, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestStatusPageShowsBuildAndChecks(t *testing.T) {
	e := statusEnv(t, func(o *Options) {
		o.Build = Build{Version: "v1.2.3", Commit: testCommit, Date: "2026-12-13T10:20:30Z"}
		o.Checks = func(context.Context) []Check {
			return []Check{
				{Label: "Database", State: "ok", Text: "ok"},
				{Label: "approk", State: "warn", Text: "connected, approval not required", Detail: "the unlock action does not require an approval"},
				{Label: "Webhook", State: "failed", Text: "refused"},
				{Label: "Other", State: "off", Text: "off", Detail: "not configured"},
			}
		}
	})
	e.clk.Advance(12*time.Minute + 40*time.Second)
	resp, body := e.get("/status")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/status: %d", resp.StatusCode)
	}
	for _, want := range []string{
		"<h1>Status</h1>", "<dd>v1.2.3</dd>", "<code>0123456789ab</code>", "2026-12-13 10:20 UTC",
		"12 min 40 s", "(since 2026-12-10 12:00:00 UTC)",
		`<span class="status light-ok"><span class="light-mark" aria-hidden="true"></span>ok</span>`, `<span class="status light-warn"><span class="light-mark" aria-hidden="true"></span>connected, approval not required</span>`,
		`<span class="status light-failed"><span class="light-mark" aria-hidden="true"></span>refused</span>`, `<span class="status light-off"><span class="light-mark" aria-hidden="true"></span>off</span>`,
		"the unlock action does not require an approval",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("status page lacks %q", want)
		}
	}
	if strings.Contains(body, testCommit) {
		t.Error("the status page shows the whole commit hash, not the short one")
	}
	if strings.Contains(body, "Updates") {
		t.Error("the update hint is off by default, yet the page has an Updates section")
	}
}

func TestStatusPageNeedsASession(t *testing.T) {
	e := newEnv(t, true)
	resp, _ := e.get("/status")
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login?next=%2Fstatus" {
		t.Fatalf("/status signed out: %d %q, want a redirect to the sign-in", resp.StatusCode, resp.Header.Get("Location"))
	}
	// After the sign-in the operator lands on the page again.
	_, form := e.get("/login?next=%2Fstatus")
	if !strings.Contains(form, `name="next" value="/status"`) {
		t.Error("the sign-in form does not carry /status as the next page")
	}
	off := newEnv(t, false)
	if resp, _ := off.get("/status"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("/status without an operator password: %d, want 404 like the other pages", resp.StatusCode)
	}
}

// The status page is linked in the navigation of every signed-in page, and
// the version is shown on the status page only.
func TestNavigationLinksToStatusPage(t *testing.T) {
	e := newEnvWith(t, true, func(o *Options) { o.Build = Build{Version: "v1.2.3"} })
	const link = `<a href="/status">Status</a>`
	const current = `<a href="/status" aria-current="page">Status</a>`
	e.mustLogin()
	for _, path := range []string{"/unlock", "/unlock/audit", "/servers"} {
		_, body := e.get(path)
		if !strings.Contains(body, link) {
			t.Errorf("%s has no link to the status page in the navigation", path)
		}
		if strings.Contains(body, "v1.2.3") || strings.Contains(body, "site-footer") {
			t.Errorf("%s shows the version or a footer; only the status page shows the version", path)
		}
	}
	_, body := e.get("/status")
	if !strings.Contains(body, current) {
		t.Error("the status page does not mark its own navigation link as the current page")
	}
	// Exactly one link is the current page: Unlock for the overview, the audit
	// log and a request, Servers for the servers.
	for path, href := range map[string]string{"/unlock": "/unlock", "/unlock/audit": "/unlock", "/servers": "/servers", "/status": "/status"} {
		_, body := e.get(path)
		if n := strings.Count(body, `aria-current="page"`); n != 1 || !strings.Contains(body, `<a href="`+href+`" aria-current="page">`) {
			t.Errorf("%s: %d navigation links are marked as the current page, want only %s", path, n, href)
		}
	}
	if !strings.Contains(body, "v1.2.3") {
		t.Error("the status page does not show the version")
	}
}

// Visitors without a session see no navigation, no footer and no version.
func TestSignInPageShowsNoVersion(t *testing.T) {
	for _, on := range []bool{true, false} {
		e := newEnvWith(t, on, func(o *Options) { o.Build = Build{Version: "v1.2.3"} })
		_, body := e.get("/login")
		if strings.Contains(body, "v1.2.3") || strings.Contains(body, "site-footer") || strings.Contains(body, `href="/status"`) {
			t.Errorf("the sign-in page (password page on: %v) shows the version, a footer or a status link", on)
		}
	}
}

func TestBuildValuesAreEscaped(t *testing.T) {
	e := statusEnv(t, func(o *Options) {
		o.Build = Build{Version: "<script>alert(1)</script>", Commit: "<b>x</b>", Date: "<i>"}
		o.Checks = func(context.Context) []Check {
			return []Check{{Label: "<u>l</u>", State: "ok", Text: "<s>t</s>", Detail: "<em>d</em>"}}
		}
	})
	e.setServers([]ServerStatus{{Name: "<img src=x>", Status: "up"}})
	_, body := e.get("/status")
	for _, raw := range []string{"<script>alert(1)</script>", "<b>x</b>", "<i>", "<u>l</u>", "<s>t</s>", "<em>d</em>", "<img src=x>"} {
		if strings.Contains(body, raw) {
			t.Errorf("%q is not escaped", raw)
		}
	}
	if !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") || !strings.Contains(body, "<code>unknown</code>") {
		t.Error("the version is not shown as text, or a non-hash commit is not shown as unknown")
	}
}

func TestStatusPageWithoutBuildInfoOrChecks(t *testing.T) {
	e := statusEnv(t, nil)
	_, body := e.get("/status")
	if !strings.Contains(body, "<code>unknown</code>") || !strings.Contains(body, "<dd>unknown</dd>") {
		t.Errorf("a build without commit and date shows unknown:\n%s", body)
	}
	if strings.Contains(body, "Checks") {
		t.Error("without checks the page must not have an empty Checks section")
	}
}

func TestStatusPageServerOverview(t *testing.T) {
	e := statusEnv(t, nil)
	e.setServers([]ServerStatus{
		{Name: "mail", Status: "up"}, {Name: "files", Status: "up"}, {Name: "calendar", Status: "sleeping"},
		{Name: "notes", Status: "down", Error: "dial tcp 10.1.2.3:9000: connection refused, token=s3cret"},
		{Name: "broken", Status: "config_error", Error: "/etc/secret/path is missing"},
	})
	_, body := e.get("/status")
	for _, want := range []string{
		"5 configured:", "2 running", "1 sleeping", "1 down", "1 config error", "<strong>2 need attention.</strong>",
		`<li>mail <span class="status status-up">running</span>`, `<li>notes <span class="status status-down">down</span>`, `href="/servers"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("overview lacks %q", want)
		}
	}
	for _, leak := range []string{"10.1.2.3", "s3cret", "/etc/secret"} {
		if strings.Contains(body, leak) {
			t.Errorf("the status page repeats the server error: %q", leak)
		}
	}
	e.setServers(nil)
	if _, body := e.get("/status"); !strings.Contains(body, "No servers are configured.") {
		t.Error("an empty server list should say so")
	}
}

func TestStatusPageUpdateHint(t *testing.T) {
	newer := releaseServer(t, `{"tag_name":"v1.3.0","draft":false,"prerelease":false}`, 200)
	same := releaseServer(t, `{"tag_name":"v1.2.3"}`, 200)
	broken := releaseServer(t, `not json`, 200)
	for _, tc := range []struct{ name, url, want string }{
		{"newer", newer.URL, `A newer version is available:</strong> <a href="https://github.com/WackEarl/MCPortal/releases/tag/v1.3.0" rel="noopener noreferrer">v1.3.0</a>`},
		{"current", same.URL, "This is the latest release (v1.2.3)."},
		{"unreachable", broken.URL, "The latest release is not known yet."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := NewUpdateChecker(t.Context())
			u.url = tc.url
			u.refresh() // fill the cache now, not in the background
			e := statusEnv(t, func(o *Options) { o.Build = Build{Version: "v1.2.3"}; o.Updates = u })
			if _, body := e.get("/status"); !strings.Contains(body, tc.want) {
				t.Errorf("want %q in\n%s", tc.want, body)
			}
		})
	}
}

func TestUpdateCheckNeverBlocksAndCaches(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		<-release
		fmt.Fprint(w, `{"tag_name":"v2.0.0"}`)
	}))
	t.Cleanup(srv.Close)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	done := make(chan struct{}, 4)
	u := NewUpdateChecker(t.Context())
	u.url, u.now, u.done = srv.URL, func() time.Time { return now }, func() { done <- struct{}{} }

	// The lookup hangs; the page still gets an answer at once.
	if st := u.Status("v1.0.0"); st.State != "unknown" || st.Latest != "" {
		t.Fatalf("before the lookup finished: %+v", st)
	}
	u.Status("v1.0.0") // a second page view must not start a second lookup
	close(release)
	<-done
	if st := u.Status("v1.0.0"); st.State != "newer" || st.Latest != "v2.0.0" {
		t.Fatalf("after the lookup: %+v", st)
	}
	// Cached: no new lookup within the TTL, a new one after it.
	u.mu.Lock()
	now = now.Add(updateTTL - time.Minute)
	u.mu.Unlock()
	u.Status("v1.0.0")
	if n := calls.Load(); n != 1 {
		t.Fatalf("%d lookups within the TTL, want 1", n)
	}
	u.mu.Lock()
	now = now.Add(2 * time.Minute)
	u.mu.Unlock()
	u.Status("v1.0.0")
	<-done
	if n := calls.Load(); n != 2 {
		t.Fatalf("%d lookups after the TTL, want 2", n)
	}
}

func TestUpdateCheckStopsWithItsContext(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	u := NewUpdateChecker(ctx)
	u.url = srv.URL
	u.Status("v1.0.0")
	if st := u.Status("v1.0.0"); st.State != "unknown" || calls.Load() != 0 {
		t.Errorf("a checker whose context ended looked up the release: %d calls, %+v", calls.Load(), st)
	}
}

func TestUpdateCheckFailureKeepsLastValue(t *testing.T) {
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fail.Load() {
			http.Error(w, "rate limited", http.StatusForbidden)
			return
		}
		fmt.Fprint(w, `{"tag_name":"v1.5.0"}`)
	}))
	t.Cleanup(srv.Close)
	now := time.Now()
	done := make(chan struct{}, 4)
	u := NewUpdateChecker(t.Context())
	u.url, u.now, u.done = srv.URL, func() time.Time { return now }, func() { done <- struct{}{} }
	u.Status("v1.0.0")
	<-done
	fail.Store(true)
	u.mu.Lock()
	now = now.Add(updateTTL + time.Minute)
	u.mu.Unlock()
	u.Status("v1.0.0")
	<-done
	if st := u.Status("v1.0.0"); st.Latest != "v1.5.0" || st.State != "newer" {
		t.Fatalf("a failed lookup dropped the cached release: %+v", st)
	}
	u.mu.Lock()
	next := u.next
	u.mu.Unlock()
	if !next.After(now) || next.After(now.Add(updateRetry+time.Second)) {
		t.Errorf("after a failure the next try is at %v, want within %v", next.Sub(now), updateRetry)
	}
}

func TestUpdateCheckIgnoresWhatIsNotAStableRelease(t *testing.T) {
	for _, body := range []string{
		`{"tag_name":"v9.0.0","draft":true}`, `{"tag_name":"v9.0.0","prerelease":true}`,
		`{"tag_name":"v9.0.0-rc1"}`, `{"tag_name":"latest"}`, `{}`,
	} {
		u := NewUpdateChecker(t.Context())
		u.url = releaseServer(t, body, 200).URL
		if tag, ok := u.fetch(); ok {
			t.Errorf("%s: accepted %q", body, tag)
		}
	}
	u := NewUpdateChecker(t.Context())
	u.url = releaseServer(t, `{"tag_name":"v9.0.0"}`, 500).URL
	if _, ok := u.fetch(); ok {
		t.Error("accepted an error response")
	}
}

func TestNewerThan(t *testing.T) {
	for _, tc := range []struct {
		latest, running string
		want            bool
	}{
		{"v1.0.5", "v1.0.4", true}, {"v1.1.0", "v1.0.9", true}, {"v2.0.0", "v1.9.9", true}, {"v1.0.10", "v1.0.9", true},
		{"v1.0.4", "v1.0.4", false}, {"v1.0.4", "v1.0.5", false}, {"v1.0.4", "dev", false},
		{"v1.0.4", "v1.0.0-rc4", false}, {"v1.0.4", "", false}, {"nonsense", "v1.0.0", false},
	} {
		if got := newerThan(tc.latest, tc.running); got != tc.want {
			t.Errorf("newerThan(%q, %q) = %v, want %v", tc.latest, tc.running, got, tc.want)
		}
	}
}

func TestBuildHelpers(t *testing.T) {
	if got := NewBuild("v1", "abc", "2026-01-01T00:00:00Z"); got != (Build{"v1", "abc", "2026-01-01T00:00:00Z"}) {
		t.Errorf("NewBuild overwrote the linker values: %+v", got)
	}
	for in, want := range map[string]string{testCommit: "0123456789ab", "abcdef1": "abcdef1", "": "unknown", "xyz": "unknown", "ABCDEF1": "unknown"} {
		if got := shortCommit(in); got != want {
			t.Errorf("shortCommit(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"2026-12-13T11:20:30+01:00": "2026-12-13 10:20 UTC", "2026-12-13T10:20:30Z": "2026-12-13 10:20 UTC", "": "unknown", "yesterday": "unknown"} {
		if got := buildDate(in); got != want {
			t.Errorf("buildDate(%q) = %q, want %q", in, got, want)
		}
	}
	for d, want := range map[time.Duration]string{
		-time.Second: "0 s", 4 * time.Second: "4 s", 5*time.Minute + 3*time.Second: "5 min 3 s",
		3*time.Hour + 12*time.Minute + 40*time.Second: "3 h 12 min", 47 * time.Hour: "47 h 0 min", 52*time.Hour + 10*time.Minute: "2 d 4 h",
	} {
		if got := runningFor(d); got != want {
			t.Errorf("runningFor(%v) = %q, want %q", d, got, want)
		}
	}
}
