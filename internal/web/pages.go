package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/unlock"
)

//go:embed templates/*.html static/* static/fonts/*
var assets embed.FS

var templates = template.Must(template.New("").Funcs(template.FuncMap{
	"left":       leftText,
	"stamp":      func(t time.Time) string { return t.Local().Format("2006-01-02 15:04:05") },
	"uptime":     func(now time.Time, s ServerStatus) string { return s.Uptime(now) },
	"minutesFor": minutesFor,
}).ParseFS(assets, "templates/*.html"))

// leftText is the time until t as "28 min left" or "3 h 5 min left"; under a
// minute it says "<1 min left".
func leftText(now, t time.Time) string {
	d := t.Sub(now)
	switch {
	case d <= 0:
		return "expired"
	case d < time.Minute:
		return "<1 min left"
	}
	m := int((d + time.Minute - 1) / time.Minute) // round up: never show less than is left, except under a minute
	if m < 60 {
		return fmt.Sprintf("%d min left", m)
	}
	return fmt.Sprintf("%d h %d min left", m/60, m%60)
}

// waitWords is the pause d as "30 seconds" or, from a minute on, "2 minutes";
// rounded up, so never less than is left.
func waitWords(d time.Duration) string {
	n, unit := int((d+time.Second-1)/time.Second), "second"
	if n >= 60 {
		n, unit = (n+59)/60, "minute"
	}
	if n != 1 {
		unit += "s"
	}
	return fmt.Sprintf("%d %s", n, unit)
}

// Unlocker is what the pages need from the unlock service.
type Unlocker interface {
	Decide(ctx context.Context, requestID string, grant bool, minutes *int, via, actor string) (store.UnlockRequest, error)
	GrantInAdvance(ctx context.Context, bot, server, tool string, minutes int, via, actor string) (store.Grant, error)
	Revoke(ctx context.Context, bot, server, actor string) (int, error)
	MaxMinutes(server string) (int, bool)
}

// Options configure the password pages.
type Options struct {
	Store  *store.Store
	Unlock Unlocker
	// LockedServers lists the servers with unlock settings (for the
	// "unlock in advance" form).
	LockedServers func() []string
	// Servers lists the configured servers for the status page; nil means
	// none.
	Servers func() []ServerStatus
	Clock   clock.Clock
	Logger  *slog.Logger
	// SecretKey decrypts the operator's TOTP secret; nil if not set.
	SecretKey *auth.SecretKey
	// ClientIP returns the client address (honouring trusted proxies).
	ClientIP func(*http.Request) netip.Addr
	// InsecureCookies drops the Secure flag of the cookies, for plain
	// http on a LAN. Browsers send Secure cookies only over https (and to
	// localhost).
	InsecureCookies bool
	// Build is shown on the status page.
	Build Build
	// Checks returns the lights of the status page; nil shows none.
	Checks func(context.Context) []Check
	// Updates, if set, adds the update hint to the status page.
	Updates *UpdateChecker
}

// Session and login rules (spec 9.1, 9.2).
const (
	sessionIdle     = 30 * time.Minute
	sessionMax      = 8 * time.Hour
	freshLogin      = 15 * time.Minute
	sessionCookie   = "mcportal_session"
	loginCookie     = "mcportal_login"
	auditOnOverview = 5  // newest entries on the overview
	auditPageSize   = 50 // entries per page of the full audit log
	maxFormBytes    = 16 << 10
	operatorActor   = "operator"
	csrfField       = "csrf"
	passwordVia     = "password"
	loginFailureMsg = "login failure from "
)

// Pages serves /login, /logout and /unlock….
type Pages struct {
	opts     Options
	log      *slog.Logger
	throttle *loginThrottle
	started  time.Time // when the pages were set up: the start of the process

	// The warning about a login without the sign-in cookie needs no
	// credential to trigger, so it is limited.
	cookieMu         sync.Mutex
	cookieLast       time.Time
	cookieSuppressed int
}

// New returns the password pages.
func New(opts Options) *Pages {
	if opts.Clock == nil {
		opts.Clock = clock.Real()
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.LockedServers == nil {
		opts.LockedServers = func() []string { return nil }
	}
	if opts.ClientIP == nil {
		opts.ClientIP = func(r *http.Request) netip.Addr {
			ap, _ := netip.ParseAddrPort(r.RemoteAddr)
			return ap.Addr().Unmap()
		}
	}
	return &Pages{opts: opts, log: opts.Logger, throttle: newLoginThrottle(opts.Clock), started: opts.Clock.Now()}
}

// Register mounts the pages on mux.
func (p *Pages) Register(mux *http.ServeMux) {
	mux.Handle("GET /static/", p.secure(http.FileServerFS(assets)))
	mux.Handle("GET /{$}", p.secure(p.operator(func(w http.ResponseWriter, r *http.Request, _ store.Operator) {
		http.Redirect(w, r, "/unlock", http.StatusSeeOther)
	})))
	mux.Handle("GET /login", p.secure(p.operator(p.loginForm)))
	mux.Handle("POST /login", p.secure(p.operator(p.login)))
	mux.Handle("POST /logout", p.secure(p.operator(p.session(p.logout))))
	mux.Handle("GET /status", p.secure(p.operator(p.session(p.status))))
	mux.Handle("GET /servers", p.secure(p.operator(p.session(p.servers))))
	mux.Handle("GET /servers/live", p.secure(p.operator(p.quietSession(p.serversLive))))
	mux.Handle("GET /unlock", p.secure(p.operator(p.session(p.overview))))
	mux.Handle("GET /unlock/live", p.secure(p.operator(p.quietSession(p.live))))
	mux.Handle("GET /unlock/audit", p.secure(p.operator(p.session(p.auditLog))))
	mux.Handle("GET /unlock/r/{id}", p.secure(p.operator(p.session(p.request))))
	mux.Handle("POST /unlock/r/{id}", p.secure(p.operator(p.session(p.decide))))
	mux.Handle("POST /unlock/lock", p.secure(p.operator(p.session(p.lock))))
	mux.Handle("POST /unlock/advance", p.secure(p.operator(p.session(p.advance))))
}

// secure sets the security headers of every page.
func (p *Pages) secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; font-src 'self'; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
		next.ServeHTTP(w, r)
	})
}

type opHandler func(w http.ResponseWriter, r *http.Request, op store.Operator)

// operator serves the pages only if an operator password is set.
func (p *Pages) operator(next opHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		op, err := p.opts.Store.GetOperator(r.Context())
		if errors.Is(err, store.ErrNotFound) {
			p.render(w, http.StatusNotFound, "message.html", map[string]any{
				"Title": "Password page off", "Text": `No operator password is set. Set one with "mcportal passwd".`,
			})
			return
		}
		if err != nil {
			p.fail(w, "reading the operator failed", err)
			return
		}
		next(w, r, op)
	}
}

type sessHandler func(w http.ResponseWriter, r *http.Request, op store.Operator, s store.Session)

// session requires a valid session; GET requests without one are sent to
// the login, all others are refused.
func (p *Pages) session(next sessHandler) opHandler {
	return func(w http.ResponseWriter, r *http.Request, op store.Operator) {
		s, ok := p.currentSession(r)
		if !ok {
			if r.Method == http.MethodGet {
				http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.Path), http.StatusSeeOther)
				return
			}
			p.render(w, http.StatusForbidden, "message.html", map[string]any{
				"Title": "Not signed in", "Text": "Your session ended. Sign in again.",
				"Link": pageLink{loginURL(r.URL.Path), "Sign in"},
			})
			return
		}
		if r.Method == http.MethodPost {
			if err := r.ParseForm(); err != nil {
				p.render(w, http.StatusBadRequest, "message.html", map[string]any{"Title": "Bad request", "Text": "The form could not be read."})
				return
			}
			if subtle.ConstantTimeCompare([]byte(r.PostFormValue(csrfField)), []byte(s.CSRF)) != 1 {
				p.render(w, http.StatusForbidden, "message.html", map[string]any{
					"Title": "Form expired", "Text": "The form is not valid for this session. Reload the page and try again.",
					"Link": pageLink{safeNext(r.URL.Path), "Reload the page"},
				})
				return
			}
		}
		if err := p.opts.Store.TouchSession(r.Context(), s.TokenHash, false); err != nil {
			p.fail(w, "recording session activity failed", err)
			return
		}
		next(w, r, op, s)
	}
}

// quietSession is session for the page's own background refresh: it
// requires a valid session but does not count as activity, so that a tab
// left open does not keep the session alive past the idle limit. Without a
// session it answers 401 instead of redirecting, so that the script can tell.
func (p *Pages) quietSession(next sessHandler) opHandler {
	return func(w http.ResponseWriter, r *http.Request, op store.Operator) {
		s, ok := p.currentSession(r)
		if !ok {
			http.Error(w, "session ended", http.StatusUnauthorized)
			return
		}
		next(w, r, op, s)
	}
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails since Go 1.24
	return hex.EncodeToString(b)
}

func (p *Pages) currentSession(r *http.Request) (store.Session, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || len(c.Value) != 64 {
		return store.Session{}, false
	}
	s, err := p.opts.Store.GetSession(r.Context(), hashToken(c.Value))
	if err != nil {
		return store.Session{}, false
	}
	now := p.opts.Clock.Now()
	if now.Sub(s.LastSeenAt) > sessionIdle || now.Sub(s.CreatedAt) > sessionMax {
		return store.Session{}, false
	}
	return s, true
}

func (p *Pages) setCookie(w http.ResponseWriter, name, value, path string, maxAge time.Duration) {
	// Secure is dropped only for plain http on a LAN (InsecureCookies).
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // G124: HttpOnly and SameSite=Strict always; Secure unless InsecureCookies
		Name: name, Value: value, Path: path, MaxAge: int(maxAge / time.Second),
		HttpOnly: true, Secure: !p.opts.InsecureCookies, SameSite: http.SameSiteStrictMode,
	})
}

// notice returns the ?done= value of the redirects after a decision if it
// is one of ours; any other text would let a link put words on the page.
func notice(done string) string {
	switch done {
	case "granted", "denied", "locked":
		return done
	}
	return ""
}

// safeNext keeps redirects after the login on the unlock pages.
func safeNext(next string) string {
	if next == "/unlock" || next == "/unlock/audit" || next == "/status" || next == "/servers" || (strings.HasPrefix(next, "/unlock/r/") && !strings.ContainsAny(next[len("/unlock/r/"):], "/\\?#")) {
		return next
	}
	return "/unlock"
}

// pageLink is where a message page says to go on. Href is one of our own
// paths, built with safeNext.
type pageLink struct{ Href, Text string }

// loginURL is the login that leads on to next.
func loginURL(next string) string { return "/login?next=" + url.QueryEscape(safeNext(next)) }

func (p *Pages) loginForm(w http.ResponseWriter, r *http.Request, op store.Operator) {
	// Login CSRF: the form carries the value of a SameSite=Strict cookie.
	token := randomToken()
	p.setCookie(w, loginCookie, token, "/login", 15*time.Minute)
	p.render(w, http.StatusOK, "login.html", map[string]any{
		"Title": "Sign in", "LoginCSRF": token, "Next": safeNext(r.URL.Query().Get("next")), "TOTP": op.TOTPSecret != "",
		"Reauth": r.URL.Query().Get("reauth") != "",
	})
}

// cookieLogWindow is the shortest time between two warnings about a login
// without the sign-in cookie.
const cookieLogWindow = time.Minute

// warnMissingCookie logs at most one warning per cookieLogWindow; the next one
// says how many were left out.
func (p *Pages) warnMissingCookie(ip netip.Addr) {
	p.cookieMu.Lock()
	defer p.cookieMu.Unlock()
	now := p.opts.Clock.Now()
	if !p.cookieLast.IsZero() && now.Sub(p.cookieLast) < cookieLogWindow {
		p.cookieSuppressed++
		return
	}
	args := []any{"ip", ip}
	if p.cookieSuppressed > 0 {
		args = append(args, "suppressed", p.cookieSuppressed)
	}
	p.log.Warn("login without the sign-in cookie: the browser did not send it back; if the pages are opened over http://, set MCPORTAL_PUBLIC_URL to that address", args...)
	p.cookieSuppressed = 0
	p.cookieLast = now
}

func (p *Pages) login(w http.ResponseWriter, r *http.Request, op store.Operator) {
	ctx := r.Context()
	ip := p.opts.ClientIP(r)
	key := auth.ThrottleKey(ip)
	if err := r.ParseForm(); err != nil {
		p.render(w, http.StatusBadRequest, "message.html", map[string]any{"Title": "Bad request", "Text": "The form could not be read."})
		return
	}
	reload := pageLink{loginURL(r.PostFormValue("next")), "Reload the login page"}
	c, err := r.Cookie(loginCookie)
	if err != nil || c.Value == "" {
		// Most often the browser dropped the Secure cookie on a plain
		// http:// address because MCPORTAL_PUBLIC_URL is not set to it.
		p.warnMissingCookie(ip)
		p.render(w, http.StatusForbidden, "message.html", map[string]any{"Title": "Sign-in cookie missing", "Text": "Your browser did not send the sign-in cookie back. Allow cookies for this site and reload the login page. If you open MCPortal over http://, MCPORTAL_PUBLIC_URL must be set to that address.", "Link": reload})
		return
	}
	if subtle.ConstantTimeCompare([]byte(c.Value), []byte(r.PostFormValue(csrfField))) != 1 {
		p.render(w, http.StatusForbidden, "message.html", map[string]any{"Title": "Form expired", "Text": "Reload the login page and try again.", "Link": reload})
		return
	}
	if d := p.throttle.begin(key); d > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(d.Round(time.Second)/time.Second)+1))
		p.render(w, http.StatusTooManyRequests, "message.html", map[string]any{
			"Title": "Too many attempts", "Text": "Too many failed logins. Wait " + waitWords(d) + " and try again.",
		})
		return
	}
	next := safeNext(r.PostFormValue("next"))
	ok := auth.CheckPassword(op.PasswordHash, r.PostFormValue("password"))
	if ok && op.TOTPSecret != "" {
		ok = p.checkTOTP(ctx, op, r.PostFormValue("code"))
	}
	if !ok {
		p.log.Warn(loginFailureMsg+ip.String(), "ip", ip.String()) // fixed format for fail2ban; ip is a parsed address
		p.audit(ctx, "login_fail", "ip="+ip.String())
		p.render(w, http.StatusUnauthorized, "login.html", map[string]any{
			"Title": "Sign in", "LoginCSRF": c.Value, "Next": next, "TOTP": op.TOTPSecret != "", "Error": "Wrong password or code.",
		})
		return
	}
	p.throttle.succeed(key)
	now := p.opts.Clock.Now()
	if err := p.opts.Store.SweepSessions(ctx, now.Add(-sessionIdle), now.Add(-sessionMax)); err != nil {
		p.log.Warn("removing old sessions failed", "error", err.Error())
	}
	// A new session on every login: a session ID planted before the login
	// is never upgraded (session fixation).
	if old, err := r.Cookie(sessionCookie); err == nil {
		_ = p.opts.Store.DeleteSession(ctx, hashToken(old.Value))
	}
	token := randomToken()
	if _, err := p.opts.Store.CreateSession(ctx, hashToken(token), randomToken()); err != nil {
		p.fail(w, "creating a session failed", err)
		return
	}
	p.audit(ctx, "login_ok", "ip="+ip.String())
	p.setCookie(w, loginCookie, "", "/login", -1)
	p.setCookie(w, sessionCookie, token, "/", sessionMax)
	http.Redirect(w, r, next, http.StatusSeeOther) //nolint:gosec // G710: next passed safeNext, which only allows /unlock paths
}

func (p *Pages) checkTOTP(ctx context.Context, op store.Operator, code string) bool {
	if p.opts.SecretKey == nil {
		p.log.Error("TOTP is enabled but MCPORTAL_SECRET_KEY is not set; logins fail")
		return false
	}
	secret, err := p.opts.SecretKey.Open(op.TOTPSecret)
	if err != nil {
		p.log.Error("the TOTP secret cannot be decrypted; logins fail", "error", err.Error())
		return false
	}
	step, ok := auth.CheckTOTP(secret, code, p.opts.Clock.Now())
	if !ok {
		return false
	}
	fresh, err := p.opts.Store.UseTOTPStep(ctx, step)
	if err != nil {
		p.log.Error("recording the TOTP step failed", "error", err.Error())
		return false
	}
	return fresh // a code works only once
}

func (p *Pages) logout(w http.ResponseWriter, r *http.Request, _ store.Operator, s store.Session) {
	if err := p.opts.Store.DeleteSession(r.Context(), s.TokenHash); err != nil {
		p.fail(w, "ending the session failed", err)
		return
	}
	p.setCookie(w, sessionCookie, "", "/", -1)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// requestView is an unlock request as shown on the pages.
type requestView struct {
	store.UnlockRequest
	Arguments string   // pretty, with invisible characters made visible
	Reason    string   // the bot's reason, with invisible characters made visible
	Bot       string   // the name of the bot, with invisible characters made visible
	Server    string   // the server the bot named, with invisible characters made visible
	Tools     []string // the tools the bot named (all of them), with invisible characters made visible
	Full      bool     // the arguments are shown in full
	TooLarge  bool     // the arguments were too large to keep
	Max       int
	Locked    bool
}

func (p *Pages) view(r store.UnlockRequest) requestView {
	v := requestView{UnlockRequest: r}
	v.Max, v.Locked = p.opts.Unlock.MaxMinutes(r.Server)
	v.Reason = unlock.EscapeInvisible(r.Reason)
	v.Bot, v.Server = unlock.EscapeInvisible(r.Bot), unlock.EscapeInvisible(r.Server)
	for _, tool := range r.AllTools() {
		v.Tools = append(v.Tools, unlock.EscapeInvisible(tool))
	}
	if r.Minutes == 0 && unlock.ShownInFull(r) {
		v.Arguments, v.Full = prettyArgs(r.Arguments), true
	}
	v.TooLarge = r.ArgsSize > store.MaxStoredArguments
	return v
}

// grantView is an unlock as shown on the overview. The texts for the eye have
// invisible characters made visible; Bot and Server stay as stored, because the
// button that locks the unlock again sends them.
type grantView struct {
	store.Grant
	BotText, ServerText, ToolText string
}

func grantViews(grants []store.Grant) []grantView {
	out := make([]grantView, len(grants))
	for i, g := range grants {
		out[i] = grantView{
			Grant: g, BotText: unlock.EscapeInvisible(g.Bot),
			ServerText: unlock.EscapeInvisible(g.Server), ToolText: unlock.EscapeInvisible(g.Tool),
		}
	}
	return out
}

// auditViews prepares audit entries for the pages: what a bot wrote is shown
// with invisible and direction-changing characters made visible. The template
// still escapes HTML.
func auditViews(entries []store.AuditEntry) []store.AuditEntry {
	out := make([]store.AuditEntry, len(entries))
	for i, e := range entries {
		e.Actor, e.Bot, e.Server = unlock.EscapeInvisible(e.Actor), unlock.EscapeInvisible(e.Bot), unlock.EscapeInvisible(e.Server)
		e.Tool, e.Detail = unlock.EscapeInvisible(e.Tool), unlock.EscapeInvisible(e.Detail)
		out[i] = e
	}
	return out
}

// minutesFor lists the durations offered for a request: common steps up
// to maxMinutes plus the requested duration.
func minutesFor(v requestView) []int {
	var out []int
	for _, m := range []int{5, 15, 30, 60, 120, 240, 480, 1440} {
		if m < v.Max {
			out = append(out, m)
		}
	}
	if v.Max > 0 {
		out = append(out, v.Max)
	}
	if v.Minutes > 0 && v.Minutes < v.Max && !slices.Contains(out, v.Minutes) {
		out = append(out, v.Minutes)
		slices.Sort(out)
	}
	return out
}

// The box of the arguments (max-height in style.css) shows about argsBoxLines
// lines; argsLineChars is about what fits in one line on a phone.
const (
	argsBoxLines  = 15
	argsLineChars = 40
)

// argsLong estimates whether the box has to be scrolled. It counts the lines
// as they wrap on a phone, so a desktop may get the hint a bit early.
func argsLong(args string) bool {
	n := 0
	for line := range strings.SplitSeq(args, "\n") {
		n += max(1, (utf8.RuneCountInString(line)+argsLineChars-1)/argsLineChars)
	}
	return n > argsBoxLines
}

// prettyArgs indents the arguments and escapes invisible and
// direction-changing characters, so that the text cannot hide anything.
func prettyArgs(canon string) string {
	var buf bytes.Buffer
	if err := json.Indent(&buf, []byte(canon), "", "  "); err != nil {
		buf.Reset()
		buf.WriteString(canon)
	}
	return unlock.EscapeInvisible(buf.String())
}

// overviewData reads what the overview and its live fragment show.
func (p *Pages) overviewData(ctx context.Context, s store.Session) (map[string]any, error) {
	reqs, err := p.opts.Store.ListRequests(ctx, true)
	if err != nil {
		return nil, fmt.Errorf("listing requests: %w", err)
	}
	now := p.opts.Clock.Now()
	var views []requestView
	for _, rq := range reqs {
		if rq.ExpiresAt.After(now) {
			views = append(views, p.view(rq))
		}
	}
	grants, err := p.opts.Store.ListGrants(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing grants: %w", err)
	}
	entries, err := p.opts.Store.ListAudit(ctx, auditOnOverview, "")
	if err != nil {
		return nil, fmt.Errorf("reading the audit log: %w", err)
	}
	servers := slices.Clone(p.opts.LockedServers())
	slices.Sort(servers)
	return map[string]any{
		"Title": "Unlock", "Nav": "unlock", "CSRF": s.CSRF, "Now": now, "Requests": views, "Grants": grantViews(grants), "Audit": auditViews(entries), "Servers": servers,
	}, nil
}

func (p *Pages) overview(w http.ResponseWriter, r *http.Request, _ store.Operator, s store.Session) {
	data, err := p.overviewData(r.Context(), s)
	if err != nil {
		p.fail(w, "reading the overview failed", err)
		return
	}
	data["Notice"] = notice(r.URL.Query().Get("done"))
	p.render(w, http.StatusOK, "overview.html", data)
}

// live answers the overview's background refresh with the three parts that
// change: open requests, active unlocks and recent activity.
func (p *Pages) live(w http.ResponseWriter, r *http.Request, _ store.Operator, s store.Session) {
	data, err := p.overviewData(r.Context(), s)
	if err != nil {
		p.fail(w, "reading the overview failed", err)
		return
	}
	p.render(w, http.StatusOK, "live.html", data)
}

func (p *Pages) request(w http.ResponseWriter, r *http.Request, _ store.Operator, s store.Session) {
	rq, err := p.opts.Store.GetRequest(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		p.render(w, http.StatusNotFound, "message.html", map[string]any{"Title": "Unknown request", "Text": "There is no such unlock request.", "Back": true})
		return
	}
	if err != nil {
		p.fail(w, "reading the request failed", err)
		return
	}
	now := p.opts.Clock.Now()
	v := p.view(rq)
	open := rq.State == store.StatePending && rq.ExpiresAt.After(now)
	p.render(w, http.StatusOK, "request.html", map[string]any{
		"Title": "Unlock request", "Nav": "unlock", "CSRF": s.CSRF, "Now": now, "R": v,
		"Open":     open,
		"LongArgs": open && argsLong(v.Arguments),
		"Fresh":    now.Sub(s.AuthAt) <= freshLogin,
	})
}

// fresh sends the operator to log in again if the last login is older
// than 15 minutes; grants need a fresh login (spec 9.1).
func (p *Pages) fresh(w http.ResponseWriter, r *http.Request, s store.Session, back string) bool {
	if p.opts.Clock.Now().Sub(s.AuthAt) <= freshLogin {
		return true
	}
	http.Redirect(w, r, "/login?reauth=1&next="+url.QueryEscape(back), http.StatusSeeOther)
	return false
}

func (p *Pages) decide(w http.ResponseWriter, r *http.Request, _ store.Operator, s store.Session) {
	id := r.PathValue("id")
	back := "/unlock/r/" + id
	grant := r.PostFormValue("action") == "grant"
	if grant && !p.fresh(w, r, s, back) {
		return
	}
	var minutes *int
	if grant {
		if m := r.PostFormValue("minutes"); m != "once" {
			n, err := strconv.Atoi(m)
			if err != nil || n < 1 {
				p.render(w, http.StatusBadRequest, "message.html", map[string]any{"Title": "Bad duration", "Text": "Choose a duration.", "Back": true})
				return
			}
			minutes = &n
		} else if rq, err := p.opts.Store.GetRequest(r.Context(), id); err != nil || !p.view(rq).Full {
			p.render(w, http.StatusBadRequest, "message.html", map[string]any{"Title": "Not possible", "Text": `"Only this call" needs the arguments shown in full.`, "Back": true})
			return
		}
	} else if r.PostFormValue("action") != "deny" {
		p.render(w, http.StatusBadRequest, "message.html", map[string]any{"Title": "Bad request", "Text": "Unknown action.", "Back": true})
		return
	}
	rq, err := p.opts.Unlock.Decide(r.Context(), id, grant, minutes, passwordVia, operatorActor)
	switch {
	case errors.Is(err, store.ErrNotPending), errors.Is(err, store.ErrNotFound):
		p.render(w, http.StatusConflict, "message.html", map[string]any{"Title": "Already decided", "Text": "The request is no longer open.", "Back": true})
		return
	case errors.Is(err, unlock.ErrNotAllowed):
		p.render(w, http.StatusBadRequest, "message.html", map[string]any{"Title": "Not possible", "Text": err.Error(), "Back": true})
		return
	case err != nil:
		p.fail(w, "deciding the request failed", err)
		return
	}
	verb := "denied"
	if grant {
		verb = "granted"
	}
	p.log.Info("unlock "+verb, "via", passwordVia, "bot", rq.Bot, "server", rq.Server, "request", rq.ID)
	http.Redirect(w, r, "/unlock?done="+verb, http.StatusSeeOther)
}

func (p *Pages) lock(w http.ResponseWriter, r *http.Request, _ store.Operator, _ store.Session) {
	bot, server := r.PostFormValue("bot"), r.PostFormValue("server")
	if server == "" {
		p.render(w, http.StatusBadRequest, "message.html", map[string]any{"Title": "Bad request", "Text": "No server given.", "Back": true})
		return
	}
	if _, err := p.opts.Unlock.Revoke(r.Context(), bot, server, operatorActor); err != nil {
		p.fail(w, "locking failed", err)
		return
	}
	http.Redirect(w, r, "/unlock?done=locked", http.StatusSeeOther)
}

func (p *Pages) advance(w http.ResponseWriter, r *http.Request, _ store.Operator, s store.Session) {
	if !p.fresh(w, r, s, "/unlock") {
		return
	}
	bot, server, tool := strings.TrimSpace(r.PostFormValue("bot")), r.PostFormValue("server"), strings.TrimSpace(r.PostFormValue("tool"))
	minutes, err := strconv.Atoi(r.PostFormValue("minutes"))
	if err != nil || !auth.ValidBotName(bot) || tool == "" {
		p.render(w, http.StatusBadRequest, "message.html", map[string]any{"Title": "Bad request", "Text": "Give a valid bot name, a tool and a duration.", "Back": true})
		return
	}
	if _, err := p.opts.Unlock.GrantInAdvance(r.Context(), bot, server, tool, minutes, passwordVia, operatorActor); err != nil {
		p.render(w, http.StatusBadRequest, "message.html", map[string]any{"Title": "Not granted", "Text": err.Error(), "Back": true})
		return
	}
	http.Redirect(w, r, "/unlock?done=granted", http.StatusSeeOther)
}

func (p *Pages) audit(ctx context.Context, event, detail string) {
	if err := p.opts.Store.Audit(ctx, store.AuditEntry{Actor: operatorActor, Event: event, Detail: detail}); err != nil {
		p.log.Error("writing the audit log failed", "event", event, "error", err.Error())
	}
}

func (p *Pages) fail(w http.ResponseWriter, msg string, err error) {
	p.log.Error(msg, "error", err.Error())
	p.render(w, http.StatusInternalServerError, "message.html", map[string]any{"Title": "Error", "Text": "Something went wrong; see the server log."})
}

// auditLog shows the full audit log, one page at a time (?page=N, from 1).
func (p *Pages) auditLog(w http.ResponseWriter, r *http.Request, _ store.Operator, s store.Session) {
	page := 1
	if q := r.URL.Query().Get("page"); q != "" {
		n, err := strconv.Atoi(q)
		if err != nil || n < 1 || n > 1_000_000 {
			p.render(w, http.StatusBadRequest, "message.html", map[string]any{"Title": "Bad request", "Text": "The page number is not valid.", "Back": true})
			return
		}
		page = n
	}
	entries, more, err := p.opts.Store.AuditPage(r.Context(), auditPageSize, (page-1)*auditPageSize)
	if err != nil {
		p.fail(w, "reading the audit log failed", err)
		return
	}
	p.render(w, http.StatusOK, "audit.html", map[string]any{
		"Title": "Audit log", "Nav": "unlock", "CSRF": s.CSRF, "Audit": auditViews(entries), "Page": page,
		"Newer": page - 1, "Older": page + 1, "HasOlder": more,
	})
}

func (p *Pages) render(w http.ResponseWriter, status int, name string, data map[string]any) {
	var buf bytes.Buffer
	if err := templates.ExecuteTemplate(&buf, name, data); err != nil {
		p.log.Error("rendering a page failed", "page", name, "error", err.Error())
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}
