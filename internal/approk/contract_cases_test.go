package approk_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/approk"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/unlock"
)

// More contract cases against a real approk: what happens to an unlock request
// when approk ends the run in another way than "approved", when callbacks fail,
// when either side restarts, and when a run does not belong to the request.
// Every case has its own approk and MCPortal.

type capturedCallback struct {
	body   []byte
	header http.Header
	// status is the answer approk got; 0 while the callback is being handled.
	status int
}

// callbackAttempts is how often approk tries to deliver one event
// (callbacks.attempts in contractConfig).
const callbackAttempts = 3

// statusWriter remembers the status of an answer.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

// Unwrap lets the handler set its read deadline (http.ResponseController).
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// callbackProxy sits between approk and MCPortal's callback handler: it can
// refuse the first deliveries and keeps every one it saw.
type callbackProxy struct {
	srv *httptest.Server
	to  switchHandler

	mu       sync.Mutex
	failLeft int
	// lateEvent names an event whose callbacks are passed on lateBy later,
	// as on a slow machine.
	lateEvent string
	lateBy    time.Duration
	seen      []capturedCallback
	failed    int
}

func newCallbackProxy(t *testing.T, fail int) *callbackProxy {
	t.Helper()
	p := &callbackProxy{failLeft: fail}
	p.srv = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w := &statusWriter{ResponseWriter: rw, status: http.StatusOK}
		body, _ := io.ReadAll(r.Body)
		p.mu.Lock()
		i := len(p.seen)
		p.seen = append(p.seen, capturedCallback{body: body, header: r.Header.Clone()})
		refuse := p.failLeft > 0
		if refuse {
			p.failLeft--
			p.failed++
		}
		p.mu.Unlock()
		defer func() {
			p.mu.Lock()
			p.seen[i].status = w.status
			p.mu.Unlock()
		}()
		if refuse {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		if p.lateEvent != "" && r.Header.Get(approk.HeaderEvent) == p.lateEvent {
			time.Sleep(p.lateBy)
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		p.to.ServeHTTP(w, r)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *callbackProxy) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.seen)
}

// has reports whether a callback of the given event (X-Approk-Event) arrived.
func (p *callbackProxy) has(event string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.ContainsFunc(p.seen, func(cb capturedCallback) bool { return cb.header.Get(approk.HeaderEvent) == event })
}

// ended reports whether approk is done with each of these events of a run:
// the callback was accepted or all attempts were used, and none of them is
// still being handled.
func (p *callbackProxy) ended(events ...string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, event := range events {
		attempts, accepted := 0, false
		for _, cb := range p.seen {
			if cb.header.Get(approk.HeaderEvent) != event {
				continue
			}
			if cb.status == 0 {
				return false
			}
			attempts++
			accepted = accepted || cb.status == http.StatusOK
		}
		if !accepted && attempts < callbackAttempts {
			return false
		}
	}
	return true
}

func (p *callbackProxy) first() capturedCallback {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seen[0]
}

// rig is one approk with one MCPortal binding on top of it.
type rig struct {
	t      *testing.T
	ctx    context.Context
	ap     *approkProcess
	token  string
	secret string
	dir    string
	proxy  *callbackProxy
	op     *approver

	client   *approk.Client
	approver unlock.Approver
	st       *store.Store
	svc      *unlock.Service
	rec      *recordingReconciler
	stopRun  context.CancelFunc
	runDone  chan error
}

type rigOptions struct {
	config        apConfig
	failCallbacks int
	// lateEvent and lateBy: see callbackProxy.
	lateEvent string
	lateBy    time.Duration
	// approver wraps the real client (nil: use it as it is).
	approver func(*approk.Client) unlock.Approver
}

func newRig(t *testing.T, o rigOptions) *rig {
	t.Helper()
	bin := os.Getenv("MCPORTAL_APPROK_BIN")
	if bin == "" {
		t.Skip("MCPORTAL_APPROK_BIN is not set; the contract test needs an approk binary")
	}
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) }))
	t.Cleanup(target.Close)
	r := &rig{t: t, ctx: t.Context(), dir: filepath.Join(t.TempDir(), "mcportal")}
	r.ap = startApprok(t, bin, target.URL, o.config)
	actions := "mcportal-unlock"
	if o.config.Other {
		actions += ",other-action"
	}
	r.token = firstLine(r.ap.cli("", "client", "add", "mcportal", "--actions", actions, "--cancel"))
	var err error
	if r.client, err = approk.New(approk.Options{BaseURL: r.ap.base, Token: r.token}); err != nil {
		t.Fatal(err)
	}
	r.approver = r.client
	if o.approver != nil {
		r.approver = o.approver(r.client)
	}
	r.proxy = newCallbackProxy(t, o.failCallbacks)
	r.proxy.lateEvent, r.proxy.lateBy = o.lateEvent, o.lateBy
	r.secret = firstLine(r.ap.cli("", "client", "callback", "mcportal", r.proxy.srv.URL))
	if r.token == "" || r.secret == "" {
		t.Fatal("approk printed no client token or callback secret")
	}
	r.openMCPortal()
	r.op = r.ap.login(r.ctx)
	t.Cleanup(r.closeMCPortal)
	return r
}

// openMCPortal opens the store and starts the service, its poller and the
// callback handler. Calling it again after closeMCPortal is a restart of
// MCPortal on the same data.
func (r *rig) openMCPortal() {
	r.t.Helper()
	st, err := store.Open(r.ctx, r.dir, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	r.st = st
	r.svc = unlock.New(unlock.Options{Store: st, Approver: r.approver, SweepInterval: 200 * time.Millisecond,
		Limits: func(server string) (int, bool) { return 30, server == "mail" }})
	r.rec = &recordingReconciler{svc: r.svc}
	h := http.Handler(approk.NewCallbackHandler(approk.CallbackOptions{Secret: r.secret, Deliveries: st, Reconciler: r.rec}))
	r.proxy.to.h.Store(&h)
	runCtx, cancel := context.WithCancel(context.WithoutCancel(r.ctx))
	r.stopRun, r.runDone = cancel, make(chan error, 1)
	go func() { r.runDone <- r.svc.Run(runCtx) }()
}

func (r *rig) closeMCPortal() {
	if r.stopRun == nil {
		return
	}
	r.stopRun()
	<-r.runDone
	r.stopRun = nil
	_ = r.st.Close()
}

func (r *rig) request(bot string) store.UnlockRequest {
	r.t.Helper()
	minutes := 15
	status, err := r.svc.RequestUnlock(r.ctx, unlock.Ask{Bot: bot, Server: "mail", Tool: "send_mail", Minutes: &minutes})
	if err != nil || status.ApprovalError != "" || status.Request.RunID == "" {
		r.t.Fatalf("RequestUnlock(%s) = %+v, %v", bot, status, err)
	}
	return status.Request
}

func (r *rig) state(id string) store.UnlockRequest {
	r.t.Helper()
	got, err := r.st.GetRequest(r.ctx, id)
	if err != nil {
		r.t.Fatal(err)
	}
	return got
}

// waitEnded waits until the request is no longer pending.
func (r *rig) waitEnded(what string, id string, limit time.Duration) store.UnlockRequest {
	r.t.Helper()
	deadline := time.Now().Add(limit)
	for {
		if got := r.state(id); got.State != store.StatePending {
			return got
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// wantRunState checks that approk itself reports the run in this state, so
// that a case really tests the situation it names.
func (r *rig) wantRunState(runID, state string) {
	r.t.Helper()
	out, err := r.client.Reconcile(r.ctx, unlock.RunRef{ID: runID})
	if err != nil || out.Detail != "approk state "+state {
		r.t.Errorf("run at approk = %+v, %v; want state %s", out, err, state)
	}
}

func (r *rig) noGrant(bot string) {
	r.t.Helper()
	if _, ok, err := r.svc.UnlockedUntil(r.ctx, bot, "mail", "send_mail"); err != nil || ok {
		r.t.Errorf("UnlockedUntil(%s) = %v, %v; want no grant", bot, ok, err)
	}
	if n := r.grants(); n != 0 {
		r.t.Errorf("grants = %d, want 0", n)
	}
}

func (r *rig) grants() int {
	r.t.Helper()
	g, err := r.st.ListGrants(r.ctx)
	if err != nil {
		r.t.Fatal(err)
	}
	return len(g)
}

// try posts as the signed-in approver and returns the status.
func (a *approver) try(ctx context.Context, p string, body any) int {
	a.t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, a.base+p, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", a.csrf)
	resp, err := a.c.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func (a *approver) tryApprove(ctx context.Context, approvalURL string) int {
	return a.try(ctx, "/api/v1/approvals/"+path.Base(approvalURL)+"/approve", map[string]any{"categories": map[string]string{"confirm": "safe"}})
}

// approk ends the run without an approval (cancelled by the operator): the
// request ends, no grant, and approving afterwards is refused.
func TestContractRunCancelledAtApprok(t *testing.T) {
	r := newRig(t, rigOptions{})
	req := r.request("cancel-bot")
	if code := r.op.try(r.ctx, "/api/v1/runs/"+req.RunID+"/cancel", map[string]any{}); code/100 != 2 {
		t.Fatalf("cancelling the run at approk = %d", code)
	}
	r.wantRunState(req.RunID, "cancelled")
	got := r.waitEnded("MCPortal to notice the cancelled run", req.ID, 30*time.Second)
	if got.State == store.StateGranted || got.DecidedVia != "approk" {
		t.Errorf("request = %s via %q, want ended through approk without a grant", got.State, got.DecidedVia)
	}
	r.noGrant("cancel-bot")
	if code := r.op.tryApprove(r.ctx, req.ApprovalURL); code != http.StatusConflict {
		t.Errorf("approving the cancelled run = %d, want 409", code)
	}
	if _, err := r.svc.RequestUnlock(r.ctx, unlock.Ask{Bot: "cancel-bot", Server: "mail", Tool: "send_mail"}); err != nil {
		t.Errorf("a new request after the cancelled one: %v", err)
	}
}

// The approval deadline passes at approk (approvals.ttl): the request ends
// without a grant, and a late approval is refused. approk checks deadlines in
// a sweep every 30 s, so this case takes up to half a minute.
func TestContractApprovalExpiresAtApprok(t *testing.T) {
	t.Parallel()
	r := newRig(t, rigOptions{config: apConfig{TTL: "2s"}})
	req := r.request("ttl-bot")
	got := r.waitEnded("approk to expire the approval", req.ID, 70*time.Second)
	r.wantRunState(req.RunID, "expired")
	if got.State == store.StateGranted || got.DecidedVia != "approk" {
		t.Errorf("request = %s via %q, want ended through approk without a grant", got.State, got.DecidedVia)
	}
	r.noGrant("ttl-bot")
	if code := r.op.tryApprove(r.ctx, req.ApprovalURL); code != http.StatusConflict {
		t.Errorf("late approval = %d, want 409", code)
	}
	r.noGrant("ttl-bot")
}

// A change of the executor's sandbox profile makes an open approval stale
// when approk restarts: the request ends, no grant.
func TestContractStaleApproval(t *testing.T) {
	t.Parallel()
	r := newRig(t, rigOptions{config: apConfig{Script: "workdir"}})
	req := r.request("stale-bot")

	r.ap.stop()
	r.ap.configure(apConfig{Script: "readonly"})
	r.ap.launch()
	r.op = r.ap.login(r.ctx)

	got := r.waitEnded("approk to mark the approval stale", req.ID, 30*time.Second)
	r.wantRunState(req.RunID, "stale")
	if got.State == store.StateGranted {
		t.Errorf("request = %s, want ended without a grant", got.State)
	}
	r.noGrant("stale-bot")
	if code := r.op.tryApprove(r.ctx, req.ApprovalURL); code != http.StatusConflict {
		t.Errorf("approving the stale run = %d, want 409", code)
	}
	r.noGrant("stale-bot")
}

// approk's callbacks are refused (MCPortal down or unreachable): polling
// decides, MCPortal can restart in between, and the callbacks that arrive
// late, or a replay of any of them, change nothing.
func TestContractCallbacksRefusedPollingDecides(t *testing.T) {
	r := newRig(t, rigOptions{failCallbacks: 3})
	req := r.request("poll-bot")
	r.closeMCPortal() // approval happens while MCPortal is down
	r.op.approve(r.ctx, req.ApprovalURL)
	waitFor(t, "approk to try the callbacks", func() bool { return r.proxy.count() >= 3 })
	r.openMCPortal() // restart: the request is still pending in the database
	if got := r.state(req.ID); got.State != store.StatePending {
		t.Fatalf("request after the restart = %s, want pending", got.State)
	}
	got := r.waitEnded("polling to find the approval", req.ID, 30*time.Second)
	if got.State != store.StateGranted || got.DecidedVia != "approk" {
		t.Fatalf("request = %s via %q, want granted via approk", got.State, got.DecidedVia)
	}
	if n := r.grants(); n != 1 {
		t.Fatalf("grants = %d, want 1", n)
	}
	// The refused callbacks can belong to different events, which approk then
	// tries again. A replay that arrives while MCPortal handles such an attempt
	// of the same delivery is rightly answered 503, so replay only once approk
	// is done with all events of the run.
	waitFor(t, "approk to end its own deliveries", func() bool {
		return r.proxy.ended("approval_requested", "approved", "run_finished")
	})
	// Every callback approk sent, replayed now (a late delivery): accepted
	// as known or harmless, never a second grant.
	r.proxy.mu.Lock()
	seen := append([]capturedCallback(nil), r.proxy.seen...)
	r.proxy.mu.Unlock()
	for i, cb := range seen {
		req, _ := http.NewRequestWithContext(r.ctx, http.MethodPost, r.proxy.srv.URL, bytes.NewReader(cb.body))
		req.Header = cb.header.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("late callback %d = %d, want 200 (or 401 once its timestamp is too old)", i, resp.StatusCode)
		}
	}
	if n := r.grants(); n != 1 {
		t.Errorf("grants after the late callbacks = %d, want 1", n)
	}
}

// A real callback replayed byte for byte is answered 200 without a read-back;
// the same body with another signature or another body is refused.
func TestContractReplayOfRealCallback(t *testing.T) {
	// run_finished is the last callback of a run and reaches MCPortal after
	// the others (here a second later, on a slow machine a few milliseconds).
	r := newRig(t, rigOptions{lateEvent: "run_finished", lateBy: time.Second})
	req := r.request("replay-bot")
	r.op.approve(r.ctx, req.ApprovalURL)
	waitFor(t, "the grant", func() bool { return r.state(req.ID).State == store.StateGranted })
	// Count the read-backs only once approk has sent all of its callbacks and
	// MCPortal has handled each of them; otherwise a late callback of its own
	// would be taken for the replay.
	waitFor(t, "all callbacks of the run", func() bool {
		return r.proxy.has("run_finished") && r.rec.count() == r.proxy.count()
	})
	before := r.rec.count()
	cb := r.proxy.first()

	send := func(body []byte, h http.Header) int {
		t.Helper()
		rq, _ := http.NewRequestWithContext(r.ctx, http.MethodPost, r.proxy.srv.URL, bytes.NewReader(body))
		rq.Header = h.Clone()
		resp, err := http.DefaultClient.Do(rq)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	// Revoke so that a wrongly accepted replay would show.
	if _, err := r.svc.Lock(r.ctx, "replay-bot", "mail"); err != nil {
		t.Fatal(err)
	}
	if code := send(cb.body, cb.header); code != http.StatusOK && code != http.StatusUnauthorized {
		t.Errorf("replay = %d, want 200 (or 401 if its timestamp is too old)", code)
	}
	if n := r.rec.count(); n != before {
		t.Errorf("a replayed delivery started %d more read-backs", n-before)
	}
	altered := bytes.Replace(cb.body, []byte(req.RunID), []byte("01ZZZZZZZZZZZZZZZZZZZZZZZZ"), 1)
	if bytes.Equal(altered, cb.body) {
		t.Fatalf("callback body does not contain the run id: %s", cb.body)
	}
	if code := send(altered, cb.header); code != http.StatusUnauthorized {
		t.Errorf("altered body with the old signature = %d, want 401", code)
	}
	badSig := cb.header.Clone()
	badSig.Set(approk.HeaderSignature, "t=1,v1=00")
	if code := send(cb.body, badSig); code != http.StatusUnauthorized {
		t.Errorf("bad signature = %d, want 401", code)
	}
	if _, ok, _ := r.svc.UnlockedUntil(r.ctx, "replay-bot", "mail", "send_mail"); ok {
		t.Error("a replay brought the revoked grant back")
	}
}

func (r *recordingReconciler) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.runs)
}

// redirectApprover creates the run somewhere else than MCPortal asked: on
// another action, or with other parameters. It stands for an approval that
// does not belong to the request.
type redirectApprover struct {
	*approk.Client
	base, token, action string
	mutate              func(params map[string]any)
}

func (a redirectApprover) Request(ctx context.Context, req unlock.ApprovalRequest) (unlock.RunRef, error) {
	params := map[string]any{"server": req.Server, "minutes": req.Minutes, "tool": req.Tool, "code": req.Code, "bot": req.Bot}
	if a.mutate != nil {
		a.mutate(params)
	}
	body, _ := json.Marshal(map[string]any{"params": params, "reason": "contract test"})
	rq, _ := http.NewRequestWithContext(ctx, http.MethodPost, a.base+"/api/v1/actions/"+a.action+"/runs", bytes.NewReader(body))
	rq.Header.Set("Authorization", "Bearer "+a.token)
	rq.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(rq)
	if err != nil {
		return unlock.RunRef{}, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var out struct {
		RunID       string `json:"run_id"`
		ApprovalURL string `json:"approval_url"`
	}
	if resp.StatusCode/100 != 2 || json.Unmarshal(data, &out) != nil || out.RunID == "" {
		return unlock.RunRef{}, approk.ErrRefused
	}
	return unlock.RunRef{ID: out.RunID, ApprovalURL: out.ApprovalURL}, nil
}

// An approval of the wrong action, or of other parameters than the request has,
// grants nothing even though it is a real, approved and successful run.
func TestContractApprovalThatDoesNotBelongToTheRequest(t *testing.T) {
	cases := []struct {
		name   string
		action string
		mutate func(map[string]any)
	}{
		{"other action", "other-action", nil},
		{"other bot", "mcportal-unlock", func(p map[string]any) { p["bot"] = "mallory" }},
		{"longer time window", "mcportal-unlock", func(p map[string]any) { p["minutes"] = 240 }},
		{"other server", "mcportal-unlock", func(p map[string]any) { p["server"] = "other" }},
		{"other tool", "mcportal-unlock", func(p map[string]any) { p["tool"] = "delete_mail" }},
		{"other code", "mcportal-unlock", func(p map[string]any) { p["code"] = "ZZZZZZ" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var token, base string
			r := newRig(t, rigOptions{config: apConfig{Other: true}, approver: func(c *approk.Client) unlock.Approver {
				return &lazyRedirect{c: c, action: tc.action, mutate: tc.mutate, token: &token, base: &base}
			}})
			token, base = r.token, r.ap.base
			bot := "mismatch-bot"
			req := r.request(bot)
			r.op.approve(r.ctx, req.ApprovalURL)
			// approk runs it to the end; MCPortal must not grant.
			waitFor(t, "approk to finish the run", func() bool {
				out, err := r.client.Reconcile(r.ctx, unlock.RunRef{ID: req.RunID})
				return err == nil && out.Detail == "approk state succeeded" || out.Decision == unlock.Ended
			})
			got := r.waitEnded("MCPortal to end the request", req.ID, 30*time.Second)
			if got.State == store.StateGranted {
				t.Errorf("request = %s, want ended without a grant", got.State)
			}
			r.noGrant(bot)
		})
	}
}

// lazyRedirect is a redirectApprover whose address and token are known only
// after approk started.
type lazyRedirect struct {
	c           *approk.Client
	action      string
	mutate      func(map[string]any)
	token, base *string
}

func (l *lazyRedirect) Request(ctx context.Context, req unlock.ApprovalRequest) (unlock.RunRef, error) {
	return redirectApprover{Client: l.c, base: *l.base, token: *l.token, action: l.action, mutate: l.mutate}.Request(ctx, req)
}

func (l *lazyRedirect) Reconcile(ctx context.Context, run unlock.RunRef) (unlock.Outcome, error) {
	return l.c.Reconcile(ctx, run)
}

func (l *lazyRedirect) Cancel(ctx context.Context, run unlock.RunRef) error {
	return l.c.Cancel(ctx, run)
}

// approk restarts while a request is open: the run is still there, MCPortal
// keeps the request pending while approk is away, and an approval after the
// restart is found by polling.
func TestContractApprokRestartsWhileOpen(t *testing.T) {
	r := newRig(t, rigOptions{})
	req := r.request("restart-bot")
	r.ap.stop()
	time.Sleep(600 * time.Millisecond) // a few polls fail
	if got := r.state(req.ID); got.State != store.StatePending {
		t.Fatalf("request while approk is away = %s, want pending", got.State)
	}
	r.ap.launch()
	r.op = r.ap.login(r.ctx)
	if got := r.state(req.ID); got.State != store.StatePending {
		t.Fatalf("request after approk came back = %s, want pending", got.State)
	}
	out, err := r.client.Reconcile(r.ctx, unlock.RunRef{ID: req.RunID})
	if err != nil || out.Decision != unlock.Undecided {
		t.Fatalf("Reconcile() after the restart = %+v, %v, want the run still open", out, err)
	}
	r.op.approve(r.ctx, req.ApprovalURL)
	got := r.waitEnded("the grant after the restart", req.ID, 30*time.Second)
	if got.State != store.StateGranted || r.grants() != 1 {
		t.Errorf("request = %s with %d grants, want granted once", got.State, r.grants())
	}
	if !strings.HasPrefix(req.ApprovalURL, r.ap.base) {
		t.Errorf("approval link %q does not point at approk", req.ApprovalURL)
	}
}

// The address that was free a moment ago can be taken when approk binds
// (parallel tests): approk must be started again on another address, and a
// /readyz answer from the new owner of the first address must not count.
func TestContractStartSurvivesATakenAddress(t *testing.T) {
	bin := os.Getenv("MCPORTAL_APPROK_BIN")
	if bin == "" {
		t.Skip("MCPORTAL_APPROK_BIN is not set; the contract test needs an approk binary")
	}
	// Answers every request, /readyz included, with 200 like a ready approk.
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer other.Close()
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer target.Close()

	taken := other.Listener.Addr().String()
	ap := startApprok(t, bin, target.URL, apConfig{Addr: taken})
	if ap.addr == taken {
		t.Fatalf("approk was declared ready on %s, which belongs to another server", taken)
	}
	resp, err := http.Get(ap.base + "/version")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET %s/version = %d", ap.base, resp.StatusCode)
	}
}

// The unlock action in approk takes the arguments of a single call as an
// optional parameter and shows them with the approval. An action without the
// parameter refuses it as an unknown parameter; MCPortal then asks again with
// the arguments in the reason.
func TestContractSingleCallArgumentsAtApprok(t *testing.T) {
	for _, tt := range []struct {
		name      string
		config    apConfig
		wantParam string
	}{
		{name: "action with the parameter", wantParam: `{"to":"x"}`},
		{name: "action from before the parameter", config: apConfig{NoArgumentsParam: true}},
		{name: "action from before arguments and request", config: apConfig{NoArgumentsParam: true, NoRequestParam: true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t, rigOptions{config: tt.config})
			le, ok := errors.AsType[*unlock.LockedError](r.svc.Gate(r.ctx, unlock.Call{Bot: "args-bot", Server: "mail", Tool: "send_mail", Args: json.RawMessage(`{"to": "x"}`)}))
			if !ok || le.ApprovalError != "" || le.Request.RunID == "" {
				t.Fatalf("Gate() = %+v, want a pending request with a run", le)
			}
			out, err := r.client.Reconcile(r.ctx, unlock.RunRef{ID: le.Request.RunID})
			if err != nil || out.Params["tool"] != "send_mail" || out.Params["minutes"] != "0" {
				t.Fatalf("run at approk = %+v, %v", out, err)
			}
			if got, has := out.Params["arguments"]; got != tt.wantParam || has != (tt.wantParam != "") {
				t.Errorf("arguments = %q (present %v), want %q", got, has, tt.wantParam)
			}
			if reason := r.ap.run(r.ctx, r.token, le.Request.RunID).Reason; strings.HasSuffix(reason, `arguments: {"to":"x"}`) != (tt.wantParam == "") {
				t.Errorf("reason = %q, want the arguments there only if the action has no parameter for them", reason)
			}
		})
	}
}

// The unlock action in approk is set to "approval: none", so the run succeeds
// by itself, with nobody approving it: the request ends without a grant, and
// the action's setting is readable for the start-up warning.
func TestContractRunWithoutApprovalGrantsNothing(t *testing.T) {
	r := newRig(t, rigOptions{config: apConfig{NoApproval: true}})
	if got, err := r.client.ActionApproval(r.ctx); err != nil || got != "none" {
		t.Errorf("ActionApproval() = %q, %v; want none", got, err)
	}
	req := r.request("auto-bot")
	got := r.waitEnded("MCPortal to end the request of the run without approval", req.ID, 30*time.Second)
	if out, err := r.client.Reconcile(r.ctx, unlock.RunRef{ID: req.RunID}); err != nil || out.Decision != unlock.Ended || out.Detail != "approk state succeeded without an approval by a person" {
		t.Errorf("run at approk = %+v, %v; want a succeeded run without approval, ended", out, err)
	}
	if got.State == store.StateGranted {
		t.Errorf("request = %s via %q, want ended without a grant", got.State, got.DecidedVia)
	}
	r.noGrant("auto-bot")
}

// An unlock action from before the parameter "tools" cannot show a list, so
// approk refuses the request and there is no run; one tool still works.
func TestContractToolListNeedsTheParameter(t *testing.T) {
	r := newRig(t, rigOptions{config: apConfig{NoToolsParam: true}})
	status, err := r.svc.RequestUnlock(r.ctx, unlock.Ask{Bot: "list-bot", Server: "mail", Tools: []string{"send_mail", "delete_mail"}})
	if err != nil || status.Request.RunID != "" || !strings.Contains(status.ApprovalError, "cannot show a list of tools") {
		t.Errorf("RequestUnlock(list) = %+v, %v, want no run and the reason", status, err)
	}
	r.request("one-bot")
}
