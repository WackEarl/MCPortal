package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/unlock"
)

const testPassword = "correct horse battery"

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type env struct {
	t    *testing.T
	srv  *httptest.Server
	c    *http.Client
	clk  *clock.Fake
	st   *store.Store
	svc  *unlock.Service
	key  *auth.SecretKey
	logs *syncBuffer
	ip   string // the client address the pages see

	mu      sync.Mutex
	servers []ServerStatus // what the status page lists
}

func (e *env) setServers(s []ServerStatus) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.servers = s
}

func newEnv(t *testing.T, withPassword bool) *env {
	t.Helper()
	return newEnvWith(t, withPassword, nil)
}

// newEnvWith is newEnv with a change to the options of the pages.
func newEnvWith(t *testing.T, withPassword bool, mod func(*Options)) *env {
	t.Helper()
	clk := clock.NewFake(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "data"), clk)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if withPassword {
		hash, err := auth.HashPassword(testPassword)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SetPassword(t.Context(), hash, "test"); err != nil {
			t.Fatal(err)
		}
	}
	svc := unlock.New(unlock.Options{Store: st, Clock: clk, Limits: func(server string) (int, bool) {
		return 120, server == "mail" || server == evilServer
	}, ToolLocked: func(server, tool string) bool { return (server == "mail" || server == evilServer) && tool != "read" }})
	key, _ := auth.ParseSecretKey(strings.Repeat("ab", 32))
	e := &env{t: t, clk: clk, st: st, svc: svc, key: key, logs: &syncBuffer{}, ip: "192.0.2.10"}
	opts := Options{
		Store: st, Unlock: svc, Clock: clk, Logger: slog.New(slog.NewJSONHandler(e.logs, nil)), SecretKey: key,
		LockedServers: func() []string { return []string{"mail"} }, InsecureCookies: true,
		Servers: func() []ServerStatus {
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.servers
		},
		ClientIP: func(*http.Request) netip.Addr { return netip.MustParseAddr(e.ip) },
	}
	if mod != nil {
		mod(&opts)
	}
	pages := New(opts)
	mux := http.NewServeMux()
	pages.Register(mux)
	e.srv = httptest.NewServer(mux)
	t.Cleanup(e.srv.Close)
	e.c = e.client()
	return e
}

func (e *env) client() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (e *env) do(c *http.Client, method, path string, form url.Values) (*http.Response, string) {
	e.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(e.t.Context(), method, e.srv.URL+path, body)
	if err != nil {
		e.t.Fatal(err)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func (e *env) get(path string) (*http.Response, string) { return e.do(e.c, http.MethodGet, path, nil) }

func (e *env) post(path string, form url.Values) (*http.Response, string) {
	return e.do(e.c, http.MethodPost, path, form)
}

var csrfRE = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func csrfOf(t *testing.T, body string) string {
	t.Helper()
	m := csrfRE.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no csrf field in %s", body)
	}
	return m[1]
}

// login logs in with c and returns the answer to the POST.
func (e *env) login(c *http.Client, password, code string) *http.Response {
	e.t.Helper()
	_, body := e.do(c, http.MethodGet, "/login", nil)
	form := url.Values{"csrf": {csrfOf(e.t, body)}, "password": {password}, "next": {"/unlock"}}
	if code != "" {
		form.Set("code", code)
	}
	resp, _ := e.do(c, http.MethodPost, "/login", form)
	return resp
}

func (e *env) mustLogin() {
	e.t.Helper()
	if resp := e.login(e.c, testPassword, ""); resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/unlock" {
		e.t.Fatalf("login = %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
}

// pageCSRF returns the session's CSRF token from the overview.
func (e *env) pageCSRF() string {
	e.t.Helper()
	_, body := e.get("/unlock")
	return csrfOf(e.t, body)
}

func (e *env) pendingRequest(args string) store.UnlockRequest {
	e.t.Helper()
	return e.gate("alpha", args)
}

// gate is a locked call of bot; it returns the request it opened.
func (e *env) gate(bot, args string) store.UnlockRequest {
	e.t.Helper()
	err := e.svc.Gate(e.t.Context(), unlock.Call{Bot: bot, Server: "mail", Tool: "send", Args: json.RawMessage(args)})
	le, ok := errors.AsType[*unlock.LockedError](err)
	if !ok {
		e.t.Fatalf("Gate() = %v, want a pending request", err)
	}
	return le.Request
}

func TestPagesOffWithoutPassword(t *testing.T) {
	e := newEnv(t, false)
	for _, path := range []string{"/login", "/unlock", "/unlock/r/x"} {
		if resp, body := e.get(path); resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "mcportal passwd") {
			t.Errorf("GET %s without password = %d", path, resp.StatusCode)
		}
	}
	if resp, _ := e.post("/login", url.Values{"password": {"x"}}); resp.StatusCode != http.StatusNotFound {
		t.Errorf("POST /login without password = %d", resp.StatusCode)
	}
}

func TestSecurityHeadersAndCookies(t *testing.T) {
	e := newEnv(t, true)
	resp, body := e.get("/login")
	h := resp.Header
	for k, want := range map[string]string{
		"X-Frame-Options": "DENY", "X-Content-Type-Options": "nosniff", "Cache-Control": "no-store", "Referrer-Policy": "no-referrer",
	} {
		if h.Get(k) != want {
			t.Errorf("%s = %q, want %q", k, h.Get(k), want)
		}
	}
	if csp := h.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "frame-ancestors 'none'") || strings.Contains(csp, "unsafe") {
		t.Errorf("CSP = %q", csp)
	}
	if strings.Contains(body, "http://") || strings.Contains(body, "https://") {
		t.Error("the login page loads third-party resources")
	}
	if csp := h.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") {
		t.Errorf("CSP = %q, want script-src 'self' for the theme toggle", csp)
	}
	if resp, css := e.get("/static/style.css"); resp.StatusCode != http.StatusOK || !strings.Contains(css, "body") {
		t.Errorf("GET /static/style.css = %d", resp.StatusCode)
	}

	// Without InsecureCookies the cookies are Secure, HttpOnly and SameSite=Strict.
	pages := New(Options{Store: e.st, Unlock: e.svc, Clock: e.clk})
	rec := httptest.NewRecorder()
	mux := http.NewServeMux()
	pages.Register(mux)
	mux.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/login", nil))
	c := rec.Header().Get("Set-Cookie")
	for _, want := range []string{"HttpOnly", "Secure", "SameSite=Strict"} {
		if !strings.Contains(c, want) {
			t.Errorf("login cookie %q lacks %s", c, want)
		}
	}
}

func TestLoginLogoutAndSessionRules(t *testing.T) {
	e := newEnv(t, true)
	// Unauthenticated: the overview and request links lead to the login.
	resp, _ := e.get("/unlock/r/abc")
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login?next=%2Funlock%2Fr%2Fabc" {
		t.Errorf("GET /unlock/r/abc logged out = %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if resp := e.login(e.c, "wrong password!!", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("wrong password = %d, want 401", resp.StatusCode)
	}
	if !strings.Contains(e.logs.String(), `"msg":"login failure from 192.0.2.10"`) {
		t.Error("no fail2ban line for the failed login")
	}
	if strings.Contains(e.logs.String(), "wrong password") {
		t.Error("the password appears in the log")
	}
	e.mustLogin()
	if resp, body := e.get("/unlock"); resp.StatusCode != http.StatusOK || !strings.Contains(body, "Open requests") {
		t.Fatalf("overview after login = %d", resp.StatusCode)
	}
	// Idle timeout 30 min.
	e.clk.Advance(31 * time.Minute)
	if resp, _ := e.get("/unlock"); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("overview after 31 idle minutes = %d, want a redirect to the login", resp.StatusCode)
	}
	// Absolute limit 8 h, even when active.
	e.mustLogin()
	for range 16 { // 7 h 44 min
		e.clk.Advance(29 * time.Minute)
		if resp, _ := e.get("/unlock"); resp.StatusCode != http.StatusOK {
			t.Fatalf("active session refused after %v", e.clk.Now())
		}
	}
	e.clk.Advance(29 * time.Minute) // 8 h 13 min after the login
	if resp, _ := e.get("/unlock"); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("session older than 8 h = %d, want a redirect", resp.StatusCode)
	}
	// Logout needs the CSRF token and ends the session.
	e.mustLogin()
	if resp, _ := e.post("/logout", url.Values{"csrf": {"wrong"}}); resp.StatusCode != http.StatusForbidden {
		t.Errorf("logout without CSRF = %d", resp.StatusCode)
	}
	if resp, _ := e.post("/logout", url.Values{"csrf": {e.pageCSRF()}}); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("logout = %d", resp.StatusCode)
	}
	if resp, _ := e.get("/unlock"); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("overview after logout = %d", resp.StatusCode)
	}
	entries, _ := e.st.ListAudit(t.Context(), 50, "")
	var ok, fail int
	for _, en := range entries {
		switch en.Event {
		case "login_ok":
			ok++
		case "login_fail":
			fail++
		}
	}
	if ok != 3 || fail != 1 {
		t.Errorf("audit login_ok=%d login_fail=%d, want 3 and 1", ok, fail)
	}
}

func TestLoginNeedsFormToken(t *testing.T) {
	e := newEnv(t, true)
	// A cross-site form post has no login cookie.
	resp, _ := e.post("/login", url.Values{"csrf": {"forged"}, "password": {testPassword}})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("login without the form token = %d, want 403", resp.StatusCode)
	}
}

func TestSessionFixation(t *testing.T) {
	e := newEnv(t, true)
	// An attacker plants a session cookie value before the login.
	u, _ := url.Parse(e.srv.URL)
	planted := strings.Repeat("a", 64)
	e.c.Jar.SetCookies(u, []*http.Cookie{{Name: sessionCookie, Value: planted, Path: "/"}})
	e.mustLogin()
	for _, c := range e.c.Jar.Cookies(u) {
		if c.Name == sessionCookie && c.Value == planted {
			t.Fatal("the planted session ID survived the login")
		}
	}
	attacker := e.client()
	attacker.Jar.SetCookies(u, []*http.Cookie{{Name: sessionCookie, Value: planted, Path: "/"}})
	if resp, _ := e.do(attacker, http.MethodGet, "/unlock", nil); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("planted session after the victim's login = %d, want no access", resp.StatusCode)
	}
}

func TestSafeNext(t *testing.T) {
	for in, want := range map[string]string{
		"/unlock": "/unlock", "/unlock/r/abc": "/unlock/r/abc", "": "/unlock", "https://evil.example": "/unlock",
		"//evil.example": "/unlock", "/unlock/r/abc/../../x": "/unlock", "/unlock/r/a?x": "/unlock", "/unlock/r/\\evil": "/unlock",
		// The login link of the servers page returns there (M18); the live
		// data of that page and anything below it are no page to land on.
		"/servers": "/servers", "/servers/live": "/unlock", "/servers/": "/unlock", "/servers?x=1": "/unlock", "/Servers": "/unlock",
	} {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDecideSingleCallOnThePage(t *testing.T) {
	e := newEnv(t, true)
	r := e.pendingRequest(`{"to":"<b>x</b>","note":"a\u202eb"}`)
	e.mustLogin()
	resp, body := e.get("/unlock/r/" + r.ID)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("request page = %d", resp.StatusCode)
	}
	for _, want := range []string{r.Code, "alpha", "written by the model", "&lt;b&gt;x&lt;/b&gt;", `a\u202eb`, `value="once" selected`} {
		if !strings.Contains(body, want) {
			t.Errorf("request page lacks %q", want)
		}
	}
	if strings.Contains(body, "<b>x</b>") || strings.Contains(body, "\u202e") {
		t.Error("arguments are not escaped")
	}
	csrf := csrfOf(t, body)
	if resp, _ := e.post("/unlock/r/"+r.ID, url.Values{"csrf": {"bad"}, "action": {"grant"}, "minutes": {"once"}}); resp.StatusCode != http.StatusForbidden {
		t.Errorf("grant without CSRF = %d", resp.StatusCode)
	}
	if resp, _ := e.post("/unlock/r/"+r.ID, url.Values{"csrf": {csrf}, "action": {"grant"}, "minutes": {"once"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("grant = %d", resp.StatusCode)
	}
	ctx := t.Context()
	if err := e.svc.Gate(ctx, unlock.Call{Bot: "alpha", Server: "mail", Tool: "send", Args: json.RawMessage(`{"note":"a\u202eb","to":"<b>x</b>"}`)}); err != nil {
		t.Errorf("granted call = %v", err)
	}
	entries, _ := e.st.ListAudit(ctx, 10, "alpha")
	found := false
	for _, en := range entries {
		found = found || en.Event == "granted_via_password" && en.Actor == "operator"
	}
	if !found {
		t.Error("no granted_via_password audit entry")
	}
	if resp, _ := e.post("/unlock/r/"+r.ID, url.Values{"csrf": {csrf}, "action": {"deny"}}); resp.StatusCode != http.StatusConflict {
		t.Errorf("second decision = %d, want 409", resp.StatusCode)
	}
}

func TestGrantNeedsFreshLogin(t *testing.T) {
	e := newEnv(t, true)
	e.mustLogin()
	for range 2 { // active, but the login is 20 minutes old
		e.clk.Advance(10 * time.Minute)
		e.get("/unlock")
	}
	r := e.pendingRequest(`{}`)
	resp, _ := e.post("/unlock/r/"+r.ID, url.Values{"csrf": {e.pageCSRF()}, "action": {"grant"}, "minutes": {"30"}})
	if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(resp.Header.Get("Location"), "/login?reauth=1") {
		t.Fatalf("grant with an old login = %d %s, want a new login", resp.StatusCode, resp.Header.Get("Location"))
	}
	if got, _ := e.st.GetRequest(t.Context(), r.ID); got.State != store.StatePending {
		t.Errorf("request state = %s, want still pending", got.State)
	}
	// Denying does not need a fresh login.
	if resp, _ := e.post("/unlock/r/"+r.ID, url.Values{"csrf": {e.pageCSRF()}, "action": {"deny"}}); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("deny = %d", resp.StatusCode)
	}
	if got, _ := e.st.GetRequest(t.Context(), r.ID); got.State != store.StateDenied {
		t.Errorf("request state = %s, want denied", got.State)
	}
}

func TestWindowLockAndAdvance(t *testing.T) {
	e := newEnv(t, true)
	ctx := t.Context()
	st, err := e.svc.RequestUnlock(ctx, unlock.Ask{Bot: "alpha", Server: "mail", Tool: "send"})
	if err != nil {
		t.Fatal(err)
	}
	e.mustLogin()
	_, body := e.get("/unlock/r/" + st.Request.ID)
	if strings.Contains(body, `value="once"`) {
		t.Error(`a time-window request offers "only this call"`)
	}
	if resp, _ := e.post("/unlock/r/"+st.Request.ID, url.Values{"csrf": {csrfOf(t, body)}, "action": {"grant"}, "minutes": {"15"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("grant = %d", resp.StatusCode)
	}
	if until, ok, _ := e.svc.UnlockedUntil(ctx, "alpha", "mail", "send"); !ok || !until.Equal(e.clk.Now().Add(15*time.Minute)) {
		t.Errorf("unlocked until %v, %v; want 15 minutes (operator's choice)", until, ok)
	}
	_, body = e.get("/unlock")
	if !strings.Contains(body, "Lock now") {
		t.Error("overview shows no active unlock")
	}
	if resp, _ := e.post("/unlock/lock", url.Values{"csrf": {e.pageCSRF()}, "bot": {"alpha"}, "server": {"mail"}}); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("lock now = %d", resp.StatusCode)
	}
	if _, ok, _ := e.svc.UnlockedUntil(ctx, "alpha", "mail", "send"); ok {
		t.Error("still unlocked after Lock now")
	}
	if resp, _ := e.post("/unlock/advance", url.Values{"csrf": {e.pageCSRF()}, "bot": {"beta"}, "server": {"mail"}, "tool": {"send"}, "minutes": {"20"}}); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("unlock in advance = %d", resp.StatusCode)
	}
	if _, ok, _ := e.svc.UnlockedUntil(ctx, "beta", "mail", "send"); !ok {
		t.Error("beta is not unlocked in advance")
	}
	if _, ok, _ := e.svc.UnlockedUntil(ctx, "beta", "mail", "delete"); ok {
		t.Error("the unlock in advance for send also opens delete")
	}
	for _, form := range []url.Values{
		{"bot": {"Bad Bot"}, "server": {"mail"}, "tool": {"send"}, "minutes": {"20"}},
		{"bot": {"beta"}, "server": {"mail"}, "tool": {"send"}, "minutes": {"999"}},
		{"bot": {"beta"}, "server": {"notlocked"}, "tool": {"send"}, "minutes": {"5"}},
		{"bot": {"gamma"}, "server": {"mail"}, "minutes": {"5"}},
		{"bot": {"gamma"}, "server": {"mail"}, "tool": {"send_*"}, "minutes": {"5"}},
		{"bot": {"gamma"}, "server": {"mail"}, "tool": {"read"}, "minutes": {"5"}},
	} {
		form.Set("csrf", e.pageCSRF())
		if resp, _ := e.post("/unlock/advance", form); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("advance %v = %d, want 400", form, resp.StatusCode)
		}
	}
}

func TestLargeArgumentsOfferNoSingleCall(t *testing.T) {
	e := newEnv(t, true)
	r := e.pendingRequest(`{"blob":"` + strings.Repeat("x", 9000) + `"}`)
	e.mustLogin()
	_, body := e.get("/unlock/r/" + r.ID)
	if strings.Contains(body, `value="once"`) || !strings.Contains(body, "too large to show") {
		t.Error(`large arguments: "only this call" offered or no notice`)
	}
	// No duration is preselected, and the page says that the window is for
	// this tool only.
	if !strings.Contains(body, `<option value="" selected disabled>`) || !strings.Contains(body, "and no other tool") {
		t.Errorf("large arguments: a duration is preselected or the page does not say what a duration unlocks:\n%s", body)
	}
	resp, _ := e.post("/unlock/r/"+r.ID, url.Values{"csrf": {csrfOf(t, body)}, "action": {"grant"}, "minutes": {"once"}})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("forced single-call grant = %d, want 400", resp.StatusCode)
	}
	if resp, _ := e.post("/unlock/r/"+r.ID, url.Values{"csrf": {csrfOf(t, body)}, "action": {"grant"}, "minutes": {""}}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("grant without a duration = %d, want 400", resp.StatusCode)
	}
	if resp, _ := e.post("/unlock/r/"+r.ID, url.Values{"csrf": {csrfOf(t, body)}, "action": {"grant"}, "minutes": {"15"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("grant for 15 minutes = %d, want 303", resp.StatusCode)
	}
	if _, ok, _ := e.svc.UnlockedUntil(t.Context(), r.Bot, r.Server, r.Tool); !ok {
		t.Error("the window is not bound to the tool of the request")
	}
	if _, ok, _ := e.svc.UnlockedUntil(t.Context(), r.Bot, r.Server, "some_other_tool"); ok {
		t.Error("the window of a single-call request also opens another tool")
	}
}

// Once a request is decided its arguments are dropped; the page must not
// then claim that a tiny argument object was too large.
func TestDecidedRequestDoesNotCallSmallArgumentsTooLarge(t *testing.T) {
	e := newEnv(t, true)
	r := e.pendingRequest(`{}`)
	if _, err := e.svc.Decide(t.Context(), r.ID, false, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	e.mustLogin()
	_, body := e.get("/unlock/r/" + r.ID)
	if strings.Contains(body, "too large") || !strings.Contains(body, "no longer kept") {
		t.Errorf("decided request page: want \"no longer kept\", got:\n%s", body)
	}
}

func TestRootRedirectsToTheUnlockPage(t *testing.T) {
	e := newEnv(t, true)
	resp, _ := e.get("/")
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/unlock" {
		t.Errorf("GET / = %d %q, want 303 to /unlock", resp.StatusCode, resp.Header.Get("Location"))
	}
	if resp, _ := newEnv(t, false).get("/"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET / without an operator password = %d, want 404 like the other pages", resp.StatusCode)
	}
}

func TestLoginWithoutTheCookieSaysSo(t *testing.T) {
	e := newEnv(t, true)
	resp, body := e.post("/login", url.Values{"csrf": {"x"}, "password": {"whatever"}})
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "Sign-in cookie missing") || strings.Contains(body, "Form expired") {
		t.Errorf("POST /login without the cookie = %d:\n%s", resp.StatusCode, body)
	}
	if !strings.Contains(e.logs.String(), "login without the sign-in cookie") {
		t.Errorf("no warning logged: %s", e.logs.String())
	}
}

func TestMissingCookieLogIsLimited(t *testing.T) {
	e := newEnv(t, true)
	post := func() {
		t.Helper()
		resp, _ := e.post("/login", url.Values{"csrf": {"x"}, "password": {"whatever"}})
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("POST /login without the cookie = %d, want 403", resp.StatusCode)
		}
	}
	lines := func() int { return strings.Count(e.logs.String(), "login without the sign-in cookie") }
	for range 20 {
		post()
	}
	if n := lines(); n != 1 {
		t.Fatalf("warnings after 20 requests = %d, want 1", n)
	}
	if strings.Contains(e.logs.String(), "suppressed") {
		t.Errorf("first warning counts suppressed ones: %s", e.logs.String())
	}
	e.clk.Advance(time.Minute)
	post()
	if n := lines(); n != 2 || !strings.Contains(e.logs.String(), `"suppressed":19`) {
		t.Errorf("after a minute: %d warnings, want 2, the second with suppressed=19: %s", n, e.logs.String())
	}
}

func TestLoginThrottle(t *testing.T) {
	e := newEnv(t, true)
	for i := range freeFailuresPerIP {
		if resp := e.login(e.c, "wrong password!!", ""); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("failure %d = %d, want 401", i+1, resp.StatusCode)
		}
	}
	// Now even the right password has to wait.
	resp := e.login(e.c, testPassword, "")
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("login during the pause = %d, want 429 with Retry-After", resp.StatusCode)
	}
	// Another address is not affected.
	e.ip = "198.51.100.7"
	if resp := e.login(e.client(), testPassword, ""); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("login from another address = %d", resp.StatusCode)
	}
	e.ip = "192.0.2.10"
	e.clk.Advance(2 * time.Second)
	e.mustLogin()
}

func TestThrottlePauseGrowsAndIsGlobal(t *testing.T) {
	clk := clock.NewFake(time.Unix(0, 0))
	th := newLoginThrottle(clk)
	a := netip.MustParseAddr("192.0.2.1")
	var last time.Duration
	for i := range 8 {
		d := th.begin(a) // the attempt after i failures; every attempt fails
		if i < freeFailuresPerIP {
			if d != 0 {
				t.Fatalf("attempt %d has to wait %v, want a free one", i+1, d)
			}
			continue
		}
		if d <= last {
			t.Errorf("pause before attempt %d = %v, want more than %v", i+1, d, last)
		}
		last = d
		clk.Advance(d)
		if d := th.begin(a); d != 0 {
			t.Fatalf("attempt %d still has to wait %v after the pause", i+1, d)
		}
	}
	clk.Advance(maxLoginPause + failureMemory + time.Minute)
	if d := th.begin(a); d != 0 {
		t.Errorf("pause after an hour = %v, want 0", d)
	}
	th.succeed(a)
	for i := range freeFailuresGlobal {
		th.begin(netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)}))
	}
	if d := th.begin(netip.MustParseAddr("203.0.113.9")); d <= 0 {
		t.Error("no global pause after many failures from many addresses")
	}
}

func TestThrottleGlobalCap(t *testing.T) {
	clk := clock.NewFake(time.Unix(0, 0))
	th := newLoginThrottle(clk)
	n := 0
	// failUpTo records failures, each from another address, until total.
	failUpTo := func(total int) {
		for n < total {
			addr := netip.AddrFrom4([4]byte{10, 0, byte(n >> 8), byte(n)})
			if d := th.begin(addr); d != 0 {
				clk.Advance(d)
				continue
			}
			n++
		}
	}
	for i, total := range []int{30, 60} {
		failUpTo(total)
		fresh := netip.AddrFrom4([4]byte{203, 0, 113, byte(i + 1)})
		d := th.begin(fresh)
		if d <= 0 || d > 5*time.Second {
			t.Fatalf("after %d failures a fresh address waits %v, want more than 0 and at most 5s", total, d)
		}
		clk.Advance(d)
		if d := th.begin(fresh); d != 0 {
			t.Fatalf("after %d failures a fresh address still waits %v after the pause", total, d)
		}
		n++
	}
	// The pause of a single address still grows up to 15 minutes.
	a := netip.MustParseAddr("192.0.2.1")
	for i := 0; i < 13; {
		if d := th.begin(a); d != 0 {
			clk.Advance(d)
			continue
		}
		i++
	}
	if d := th.begin(a); d != 15*time.Minute {
		t.Errorf("pause of one address after 13 failures = %v, want 15m", d)
	}
}

func TestTOTPLogin(t *testing.T) {
	e := newEnv(t, true)
	ctx := t.Context()
	secret := auth.NewTOTPSecret()
	if err := e.st.SetTOTP(ctx, e.key.Seal(secret), 0, "test"); err != nil {
		t.Fatal(err)
	}
	if resp := e.login(e.c, testPassword, ""); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("login without code = %d, want 401", resp.StatusCode)
	}
	code, _ := auth.TOTPCode(secret, e.clk.Now())
	if resp := e.login(e.c, "wrong password!!", code); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("wrong password with code = %d", resp.StatusCode)
	}
	e.clk.Advance(30 * time.Second) // next step; leaves the throttle's free failures
	code, _ = auth.TOTPCode(secret, e.clk.Now())
	if resp := e.login(e.c, testPassword, code); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login with code = %d", resp.StatusCode)
	}
	// The same code a second time is refused.
	if resp := e.login(e.client(), testPassword, code); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("reused code = %d, want 401", resp.StatusCode)
	}
}

func TestConcurrentLoginAttemptsAreThrottled(t *testing.T) {
	e := newEnv(t, true)
	const attempts = 12
	type form struct {
		c    *http.Client
		csrf string
	}
	forms := make([]form, attempts)
	for i := range forms {
		c := e.client()
		_, body := e.do(c, http.MethodGet, "/login", nil)
		forms[i] = form{c, csrfOf(t, body)}
	}
	var (
		wg       sync.WaitGroup
		start    = make(chan struct{})
		mu       sync.Mutex
		statuses = map[int]int{}
	)
	for _, f := range forms {
		wg.Go(func() {
			<-start
			resp, _ := e.do(f.c, http.MethodPost, "/login", url.Values{"csrf": {f.csrf}, "password": {"wrong password!!"}, "next": {"/unlock"}})
			mu.Lock()
			statuses[resp.StatusCode]++
			mu.Unlock()
		})
	}
	close(start)
	wg.Wait()
	// A burst must not get more guesses than the free failures: the attempt
	// is counted before the password is checked, not after.
	if statuses[http.StatusUnauthorized] != freeFailuresPerIP || statuses[http.StatusTooManyRequests] != attempts-freeFailuresPerIP {
		t.Errorf("burst of %d wrong passwords: statuses %v, want %d x 401 and %d x 429", attempts, statuses, freeFailuresPerIP, attempts-freeFailuresPerIP)
	}
}

func TestOverviewShowsOnlyKnownNotices(t *testing.T) {
	e := newEnv(t, true)
	e.mustLogin()
	_, body := e.get("/unlock?done=" + url.QueryEscape("Your account is locked, call 0800-PHISH"))
	if strings.Contains(body, "PHISH") {
		t.Error("the overview repeats any text from ?done=")
	}
	if _, body := e.get("/unlock?done=granted"); !strings.Contains(body, "Done: granted.") {
		t.Error("the notice for ?done=granted is missing")
	}
}

// A time-window request and its grant show the tool they are for, on the
// request page, among the open requests and among the active unlocks.
func TestWindowRequestAndGrantShowTheirTool(t *testing.T) {
	e := newEnv(t, true)
	ctx := t.Context()
	minutes := 30
	st, err := e.svc.RequestUnlock(ctx, unlock.Ask{Bot: "alpha", Server: "mail", Tool: "cancel_job", Minutes: &minutes})
	if err != nil {
		t.Fatal(err)
	}
	e.mustLogin()

	_, body := e.get("/unlock/r/" + st.Request.ID)
	if !strings.Contains(body, "<code>cancel_job</code>") {
		t.Errorf("request page of a time window does not name its tool:\n%s", body)
	}
	_, overview := e.get("/unlock")
	if !strings.Contains(overview, "<code>cancel_job</code>") {
		t.Errorf("open requests do not name the tool of the time window:\n%s", overview)
	}

	if resp, _ := e.post("/unlock/r/"+st.Request.ID, url.Values{"csrf": {csrfOf(t, body)}, "action": {"grant"}, "minutes": {"15"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("grant = %d", resp.StatusCode)
	}
	_, overview = e.get("/unlock")
	if !strings.Contains(overview, "Lock now") || !strings.Contains(overview, "<code>cancel_job</code>") {
		t.Errorf("active unlocks do not name the tool of the time window:\n%s", overview)
	}
	if strings.Contains(overview, "all locked tools") || strings.Contains(body, "all locked tools") {
		t.Error("a page says that a time window unlocks all locked tools")
	}
}

// A single-call request is bound to its tool, and the page says what happens
// when the operator picks a duration instead: the tool is unlocked for that
// time, no other.
func TestSingleCallRequestShowsItsToolAndTheEffectOfADuration(t *testing.T) {
	e := newEnv(t, true)
	le, ok := errors.AsType[*unlock.LockedError](e.svc.Gate(t.Context(), unlock.Call{Bot: "alpha", Server: "mail", Tool: "cancel_job", Args: []byte("{}")}))
	if !ok {
		t.Fatal("Gate() did not create a single-call request")
	}
	e.mustLogin()
	_, body := e.get("/unlock/r/" + le.Request.ID)
	if !strings.Contains(body, "<code>cancel_job</code>") || !strings.Contains(body, "only this call") {
		t.Errorf("request page of a single call does not show its tool:\n%s", body)
	}
	if !strings.Contains(body, "<code>cancel_job</code> of mail for that time, for any arguments, and no other tool") {
		t.Errorf("request page does not say that a duration unlocks the tool for that time:\n%s", body)
	}
}

// The reason of a bot is shown on the request page as bot-written text: HTML
// is escaped, invisible characters are written out, and the label says who
// wrote it. A request without a reason has no such row.
func TestRequestPageShowsTheReasonOfTheBot(t *testing.T) {
	e := newEnv(t, true)
	ctx := t.Context()
	minutes := 30
	st, err := e.svc.RequestUnlock(ctx, unlock.Ask{Bot: "alpha", Server: "mail", Tool: "cancel_job", Minutes: &minutes,
		Reason: `<script>alert("x")</script> pay <b>now</b> & done` + "\u202e"})
	if err != nil {
		t.Fatal(err)
	}
	st2, err := e.svc.RequestUnlock(ctx, unlock.Ask{Bot: "beta", Server: "mail", Tool: "cancel_job", Minutes: &minutes})
	if err != nil {
		t.Fatal(err)
	}
	e.mustLogin()

	_, body := e.get("/unlock/r/" + st.Request.ID)
	if !strings.Contains(body, "Reason") || !strings.Contains(body, "(written by the bot)") {
		t.Errorf("request page does not show the reason marked as written by the bot:\n%s", body)
	}
	for _, bad := range []string{"<script>alert", "<b>now</b>", "\u202e"} {
		if strings.Contains(body, bad) {
			t.Errorf("request page contains the unescaped %q:\n%s", bad, body)
		}
	}
	for _, want := range []string{"&lt;script&gt;alert(", "pay &lt;b&gt;now&lt;/b&gt; &amp;", `\u202e`} {
		if !strings.Contains(body, want) {
			t.Errorf("request page lacks %q:\n%s", want, body)
		}
	}

	_, plain := e.get("/unlock/r/" + st2.Request.ID)
	if strings.Contains(plain, "written by the bot") {
		t.Errorf("request page without a reason has a reason row:\n%s", plain)
	}
}
