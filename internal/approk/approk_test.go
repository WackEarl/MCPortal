package approk_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/approk"
	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/testutil/approkfake"
	"github.com/WackEarl/mcportal/internal/unlock"
)

const secret = "whsec_test"

type env struct {
	fake   *approkfake.Fake
	client *approk.Client
	svc    *unlock.Service
	st     *store.Store
	clk    *clock.Fake
	cb     *httptest.Server
	logs   *logBuffer
}

// logBuffer collects log output written from several goroutines.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func newEnv(t *testing.T) *env {
	t.Helper()
	return newEnvAt(t, filepath.Join(t.TempDir(), "data"), nil)
}

// newEnvAt is newEnv with the data directory and, if fake is not nil, the
// approk fake given: a second environment on the same directory is a restart.
func newEnvAt(t *testing.T, dir string, fake *approkfake.Fake) *env {
	t.Helper()
	if fake == nil {
		fake = approkfake.New(approk.DefaultAction)
		t.Cleanup(fake.Close)
	}
	client, err := approk.New(approk.Options{BaseURL: fake.URL, Token: approkfake.Token})
	if err != nil {
		t.Fatal(err)
	}
	clk := clock.NewFake(time.Now())
	fake.Now = clk.Now
	st, err := store.Open(t.Context(), dir, clk)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	logs := &logBuffer{}
	svc := unlock.New(unlock.Options{Store: st, Clock: clk, Approver: client, Logger: slog.New(slog.NewTextHandler(logs, nil)),
		Limits: func(server string) (int, bool) { return 60, server == "mail" }})
	cb := httptest.NewServer(approk.NewCallbackHandler(approk.CallbackOptions{
		Secret: secret, Clock: clk, Deliveries: st, Reconciler: svc,
	}))
	t.Cleanup(cb.Close)
	fake.Callback, fake.Secret = cb.URL, secret
	return &env{fake: fake, client: client, svc: svc, st: st, clk: clk, cb: cb, logs: logs}
}

func (e *env) request(t *testing.T) store.UnlockRequest {
	t.Helper()
	minutes := 15
	st, err := e.svc.RequestUnlock(t.Context(), unlock.Ask{Bot: "alpha", Server: "mail", Tool: "send_mail", Minutes: &minutes})
	if err != nil || st.ApprovalError != "" || st.Request.RunID == "" {
		t.Fatalf("RequestUnlock() = %+v, %v", st, err)
	}
	return st.Request
}

func granted(t *testing.T, e *env) bool {
	t.Helper()
	_, ok, err := e.svc.UnlockedUntil(t.Context(), "alpha", "mail")
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func TestRunRequestCarriesOnlyTheFiveParameters(t *testing.T) {
	e := newEnv(t)
	le, ok := errors.AsType[*unlock.LockedError](e.svc.Gate(t.Context(), unlock.Call{
		Bot: "alpha", Server: "mail", Tool: "send_mail", Args: []byte(`{"to": "secret-recipient@example.com", "body": "top secret"}`),
	}))
	if !ok || le.ApprovalError != "" {
		t.Fatalf("Gate() = %v", le)
	}
	runs := e.fake.Runs()
	if len(runs) != 1 {
		t.Fatalf("%d runs, want 1", len(runs))
	}
	p := runs[0].Params
	if p["server"] != "mail" || p["minutes"] != "0" || p["tool"] != "send_mail" || p["code"] != le.Request.Code || p["bot"] != "alpha" || len(p) != 5 {
		t.Errorf("run params = %v", p)
	}
	for _, body := range e.fake.Bodies() {
		if bytes.Contains(body, []byte("secret-recipient")) || bytes.Contains(body, []byte("top secret")) {
			t.Errorf("tool arguments sent to approk: %s", body)
		}
		if !bytes.Contains(body, []byte(`"reason":"MCPortal unlock request `+le.Request.ID[:8]+`: one call of send_mail on mail"`)) {
			t.Errorf("reason missing: %s", body)
		}
	}
}

// The run carries MCPortal's deadline, so approk ends the approval when
// MCPortal ends the request instead of after its own default.
func TestRunRequestCarriesTheRequestDeadline(t *testing.T) {
	e := newEnv(t)
	e.request(t)
	bodies := e.fake.Bodies()
	if len(bodies) == 0 {
		t.Fatal("no run requested")
	}
	if !bytes.Contains(bodies[0], []byte(`"approval_ttl":"10m0s"`)) {
		t.Errorf("run request = %s, want approval_ttl 10m0s (the request's validity)", bodies[0])
	}
}

func TestCallbackTriggersReadBackAndGrantsOnce(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	r := e.request(t)
	// approved but not finished: nothing yet.
	e.fake.SetState(r.RunID, "running")
	if status, _, err := e.fake.Notify(ctx, r.RunID, "approved"); err != nil || status != http.StatusOK {
		t.Fatalf("Notify(approved) = %d, %v", status, err)
	}
	if granted(t, e) {
		t.Fatal("granted before the run succeeded")
	}
	e.fake.SetState(r.RunID, "succeeded")
	status, delivery, err := e.fake.Notify(ctx, r.RunID, "run_finished")
	if err != nil || status != http.StatusOK || !granted(t, e) {
		t.Fatalf("Notify(run_finished) = %d, %v, granted %v", status, err, granted(t, e))
	}
	until, _, _ := e.svc.UnlockedUntil(ctx, "alpha", "mail")
	if !until.Equal(e.clk.Now().Add(15 * time.Minute).Truncate(time.Millisecond)) {
		t.Errorf("unlocked until %v, want +15 min from the request", until)
	}
	if known, _ := e.st.DeliveryKnown(ctx, delivery); !known {
		t.Error("delivery not recorded")
	}
	got, _ := e.st.GetRequest(ctx, r.ID)
	if got.State != store.StateGranted || got.DecidedVia != "approk" {
		t.Errorf("request = %+v", got)
	}
}

// The log line of the grant says that a callback brought the approval and
// that it unlocks every locked tool, although the request named one.
func TestCallbackGrantIsLoggedWithTriggerAndScope(t *testing.T) {
	e := newEnv(t)
	r := e.request(t)
	e.fake.SetState(r.RunID, "succeeded")
	if status, _, err := e.fake.Notify(t.Context(), r.RunID, "run_finished"); err != nil || status != http.StatusOK {
		t.Fatalf("Notify(run_finished) = %d, %v", status, err)
	}
	var line string
	for l := range strings.SplitSeq(e.logs.String(), "\n") {
		if strings.Contains(l, "unlock granted") {
			line = l
		}
	}
	for _, want := range []string{"via=approk", "trigger=callback", "kind=window", `scope="all locked tools"`, "tool=send_mail"} {
		if !strings.Contains(line, want) {
			t.Errorf("log line %q does not contain %q", line, want)
		}
	}
}

// The approver sees the reason of the run, so it says what a time window
// unlocks: every locked tool, not only the one the bot asked about.
func TestRunReasonOfATimeWindowSaysItUnlocksAllLockedTools(t *testing.T) {
	e := newEnv(t)
	r := e.request(t)
	want := `"reason":"MCPortal unlock request ` + r.ID[:8] + `: all locked tools of mail for 15 minutes"`
	for _, body := range e.fake.Bodies() {
		if !bytes.Contains(body, []byte(want)) {
			t.Errorf("run request = %s, want %s", body, want)
		}
	}
}

func TestPollingWorksWithoutCallback(t *testing.T) {
	e := newEnv(t)
	r := e.request(t)
	e.fake.SetState(r.RunID, "succeeded")
	if err := e.svc.ReconcileRun(t.Context(), r.RunID); err != nil {
		t.Fatal(err)
	}
	if !granted(t, e) {
		t.Error("poll did not grant")
	}
}

func TestDeniedRunEndsRequestWithCooldown(t *testing.T) {
	e := newEnv(t)
	r := e.request(t)
	e.fake.SetState(r.RunID, "denied")
	if status, _, _ := e.fake.Notify(t.Context(), r.RunID, "denied"); status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
	if _, err := e.svc.RequestUnlock(t.Context(), unlock.Ask{Bot: "alpha", Server: "mail"}); !errors.Is(err, unlock.ErrDenied) {
		t.Errorf("RequestUnlock(after denial) = %v, want ErrDenied", err)
	}
}

func TestTamperedRunIsNotGranted(t *testing.T) {
	e := newEnv(t)
	r := e.request(t)
	e.fake.SetParam(r.RunID, "minutes", "240")
	e.fake.SetState(r.RunID, "succeeded")
	if status, _, _ := e.fake.Notify(t.Context(), r.RunID, "run_finished"); status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
	if granted(t, e) {
		t.Error("run with other parameters granted")
	}
}

func TestCallbackChecks(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	r := e.request(t)
	e.fake.SetState(r.RunID, "succeeded")
	body := []byte(`{"source":"approk","event":"run_finished","delivery_id":"d-1","run_id":"` + r.RunID + `"}`)
	post := func(method string, body []byte, sig, delivery string) int {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, method, e.cb.URL, bytes.NewReader(body))
		if sig != "" {
			req.Header.Set(approk.HeaderSignature, sig)
		}
		if delivery != "" {
			req.Header.Set(approk.HeaderDelivery, delivery)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var b bytes.Buffer
		_, _ = b.ReadFrom(resp.Body)
		if resp.StatusCode == http.StatusUnauthorized && b.Len() > 0 {
			t.Errorf("401 with a reason in the body: %q", b.String())
		}
		return resp.StatusCode
	}
	now := e.clk.Now()
	cases := []struct {
		name   string
		method string
		body   []byte
		sig    string
		want   int
	}{
		{"GET", http.MethodGet, body, approk.Sign(secret, now, body), http.StatusUnauthorized},
		{"no signature", http.MethodPost, body, "", http.StatusUnauthorized},
		{"wrong secret", http.MethodPost, body, approk.Sign("other", now, body), http.StatusUnauthorized},
		{"other body", http.MethodPost, append(bytes.Clone(body), ' '), approk.Sign(secret, now, body), http.StatusUnauthorized},
		{"too old", http.MethodPost, body, approk.Sign(secret, now.Add(-6*time.Minute), body), http.StatusUnauthorized},
		{"in the future", http.MethodPost, body, approk.Sign(secret, now.Add(2*time.Minute), body), http.StatusUnauthorized},
		{"garbage signature", http.MethodPost, body, "t=abc,v1=zz", http.StatusUnauthorized},
		{"too large", http.MethodPost, bytes.Repeat([]byte("x"), 65<<10), approk.Sign(secret, now, bytes.Repeat([]byte("x"), 65<<10)), http.StatusUnauthorized},
		{"not JSON", http.MethodPost, []byte("hello"), approk.Sign(secret, now, []byte("hello")), http.StatusUnauthorized},
	}
	for _, tc := range cases {
		if got := post(tc.method, tc.body, tc.sig, ""); got != tc.want {
			t.Errorf("%s: status %d, want %d", tc.name, got, tc.want)
		}
	}
	if granted(t, e) {
		t.Fatal("a rejected callback granted")
	}
	if got := post(http.MethodPost, body, approk.Sign(secret, now, body), "other-delivery"); got != http.StatusUnauthorized {
		t.Errorf("delivery header differing from the body: %d", got)
	}
	// 4:59 old is still fine.
	if got := post(http.MethodPost, body, approk.Sign(secret, now.Add(-299*time.Second), body), "d-1"); got != http.StatusOK || !granted(t, e) {
		t.Fatalf("valid callback: status %d, granted %v", got, granted(t, e))
	}
	// Replay of the same delivery: no effect. Revoke first to see it.
	if _, err := e.svc.Lock(ctx, "alpha", "mail"); err != nil {
		t.Fatal(err)
	}
	if got := post(http.MethodPost, body, approk.Sign(secret, now, body), "d-1"); got != http.StatusOK || granted(t, e) {
		t.Errorf("replay: status %d, granted %v", got, granted(t, e))
	}
	// A new delivery for the same run: the run grants only once.
	body2 := []byte(`{"delivery_id":"d-2","run_id":"` + r.RunID + `"}`)
	if got := post(http.MethodPost, body2, approk.Sign(secret, now, body2), ""); got != http.StatusOK || granted(t, e) {
		t.Errorf("second delivery for the run: status %d, granted %v", got, granted(t, e))
	}
	// Unknown run: 200, ignored.
	body3 := []byte(`{"delivery_id":"d-3","run_id":"unknown"}`)
	if got := post(http.MethodPost, body3, approk.Sign(secret, now, body3), ""); got != http.StatusOK {
		t.Errorf("unknown run: status %d, want 200", got)
	}
}

func TestCallbackReturns503WhenReadBackFails(t *testing.T) {
	e := newEnv(t)
	r := e.request(t)
	e.fake.SetFail(true)
	status, delivery, err := e.fake.Notify(t.Context(), r.RunID, "run_finished")
	if err != nil || status != http.StatusServiceUnavailable {
		t.Errorf("Notify() = %d, %v, want 503", status, err)
	}
	if known, _ := e.st.DeliveryKnown(t.Context(), delivery); known {
		t.Error("failed delivery recorded; approk's retry would be dropped")
	}
	// The retry succeeds once approk answers again.
	e.fake.SetFail(false)
	e.fake.SetState(r.RunID, "succeeded")
	if status, _, _ := e.fake.Notify(t.Context(), r.RunID, "run_finished"); status != http.StatusOK || !granted(t, e) {
		t.Errorf("retry: %d, granted %v", status, granted(t, e))
	}
}

func TestClientErrors(t *testing.T) {
	for _, raw := range []string{"", "ftp://x", "https://user:pw@x", "https://x?q=1", "/relative"} {
		if _, err := approk.New(approk.Options{BaseURL: raw, Token: "t"}); err == nil {
			t.Errorf("New(%q) error = nil", raw)
		}
	}
	if _, err := approk.New(approk.Options{BaseURL: "https://x"}); err == nil {
		t.Error("New(no token) error = nil")
	}
	fake := approkfake.New(approk.DefaultAction)
	defer fake.Close()
	ctx := t.Context()
	good := unlock.ApprovalRequest{RequestID: "0123456789", Server: "mail", Tool: "send", Minutes: 5, Code: "ABC234", Bot: "alpha"}

	wrongToken, _ := approk.New(approk.Options{BaseURL: fake.URL, Token: "wrong"})
	if _, err := wrongToken.Request(ctx, good); !errors.Is(err, approk.ErrRefused) {
		t.Errorf("wrong token: %v, want ErrRefused", err)
	}
	if strings.Contains(fmtErr(ctx, wrongToken, good), "wrong") {
		t.Error("error text contains the token")
	}
	c, _ := approk.New(approk.Options{BaseURL: fake.URL, Token: approkfake.Token})
	for name, r := range map[string]unlock.ApprovalRequest{
		"server": {Server: "Mail.Server", Bot: "alpha", Code: "ABC234"},
		"bot":    {Server: "mail", Bot: "Alpha", Code: "ABC234"},
		"tool":   {Server: "mail", Bot: "alpha", Code: "ABC234", Tool: "a b"},
		"code":   {Server: "mail", Bot: "alpha", Code: "ABC10O"},
	} {
		if _, err := c.Request(ctx, r); !errors.Is(err, approk.ErrInvalidParams) {
			t.Errorf("invalid %s: %v, want ErrInvalidParams", name, err)
		}
	}
	fake.SetFail(true)
	if _, err := c.Request(ctx, good); !errors.Is(err, approk.ErrUnavailable) {
		t.Errorf("approk down: %v, want ErrUnavailable", err)
	}
	if _, err := c.Reconcile(ctx, unlock.RunRef{ID: "x"}); !errors.Is(err, approk.ErrUnavailable) {
		t.Errorf("Reconcile(approk down): %v", err)
	}
	fake.SetFail(false)
	if _, err := c.Reconcile(ctx, unlock.RunRef{ID: "missing"}); !errors.Is(err, approk.ErrRefused) {
		t.Errorf("Reconcile(unknown run): %v, want ErrRefused", err)
	}
	other, _ := approk.New(approk.Options{BaseURL: fake.URL, Token: approkfake.Token, Action: "other-action"})
	if _, err := other.Request(ctx, good); !errors.Is(err, approk.ErrRefused) {
		t.Errorf("unknown action: %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := c.Request(cctx, good); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled ctx: %v, want context.Canceled", err)
	}
}

func fmtErr(ctx context.Context, c *approk.Client, r unlock.ApprovalRequest) string {
	_, err := c.Request(ctx, r)
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestReconcileChecksActionAndKind(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"run":{"id":"r1","action_id":"other","kind":"fixed","state":"succeeded","params":{},"created_at":"2026-12-10T12:00:00Z"}}`))
	}))
	defer srv.Close()
	c, _ := approk.New(approk.Options{BaseURL: srv.URL, Token: "t"})
	out, err := c.Reconcile(t.Context(), unlock.RunRef{ID: "r1"})
	if err != nil || out.Decision != unlock.Ended {
		t.Errorf("Reconcile(other action) = %+v, %v, want Ended", out, err)
	}
}

func FuzzCallbackBody(f *testing.F) {
	f.Add([]byte(`{"delivery_id":"d","run_id":"r"}`))
	f.Add([]byte(`{"delivery_id":"","run_id":null}`))
	f.Add([]byte(`[]`))
	clk := clock.NewFake(time.Unix(1_800_000_000, 0))
	h := approk.NewCallbackHandler(approk.CallbackOptions{
		Secret: secret, Clock: clk, Deliveries: memDeliveries{}, Reconciler: nopReconciler{},
	})
	f.Fuzz(func(t *testing.T, body []byte) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/approk/callback", bytes.NewReader(body))
		req.Header.Set(approk.HeaderSignature, approk.Sign(secret, clk.Now(), body))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK && rec.Code != http.StatusUnauthorized {
			t.Errorf("status %d for %q", rec.Code, body)
		}
	})
}

type memDeliveries struct{}

func (memDeliveries) DeliveryKnown(context.Context, string) (bool, error) { return false, nil }
func (memDeliveries) RecordDelivery(context.Context, string) error        { return nil }

type nopReconciler struct{}

func (nopReconciler) ReconcileRun(context.Context, string) error { return nil }

func TestCallbackWithoutSecretRejectsEverything(t *testing.T) {
	e := newEnv(t)
	r := e.request(t)
	e.fake.SetState(r.RunID, "succeeded")
	srv := httptest.NewServer(approk.NewCallbackHandler(approk.CallbackOptions{
		Secret: "", Clock: e.clk, Deliveries: e.st, Reconciler: e.svc,
	}))
	t.Cleanup(srv.Close)
	// With an empty secret anybody could compute a valid signature.
	body := []byte(`{"delivery_id":"d-1","run_id":"` + r.RunID + `"}`)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, bytes.NewReader(body))
	req.Header.Set(approk.HeaderSignature, approk.Sign("", e.clk.Now(), body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || granted(t, e) {
		t.Errorf("callback signed with an empty secret: status %d, granted %v; want 401 and no grant", resp.StatusCode, granted(t, e))
	}
}

func TestCallbackBodyReadHasADeadline(t *testing.T) {
	e := newEnv(t)
	srv := httptest.NewServer(approk.NewCallbackHandler(approk.CallbackOptions{
		Secret: secret, Clock: e.clk, Deliveries: e.st, Reconciler: e.svc, ReadTimeout: 300 * time.Millisecond,
	}))
	t.Cleanup(srv.Close)
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Promise a body and never send it (slow-body client).
	if _, err := conn.Write([]byte("POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\n{")); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	start := time.Now()
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil && line == "" && time.Since(start) >= 3*time.Second-100*time.Millisecond {
		t.Fatalf("a stalled callback body was not cut off within 3 s: %v", err)
	}
	if line != "" && !strings.Contains(line, "401") {
		t.Errorf("response = %q, want 401", line)
	}
}

func TestClientDoesNotFollowRedirects(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { hits.Add(1) }))
	t.Cleanup(other.Close)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirector.Close)
	c, err := approk.New(approk.Options{BaseURL: redirector.URL, Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Reconcile(t.Context(), unlock.RunRef{ID: "run1"}); err == nil {
		t.Error("Reconcile() followed a redirect without an error")
	}
	if _, err := c.Request(t.Context(), unlock.ApprovalRequest{Server: "mail", Bot: "alpha", Tool: "t", Code: "ABC234", RequestID: "0123456789abcdef"}); err == nil {
		t.Error("Request() followed a redirect without an error")
	}
	if hits.Load() != 0 {
		t.Errorf("the redirect target received %d requests, want 0", hits.Load())
	}
}

// run drives the unlock service's sweeper for one tick.
func (e *env) tick(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- e.svc.Run(ctx) }()
	if !e.clk.WaitForTimers(1, 5*time.Second) {
		t.Fatal("sweeper timer not armed")
	}
	e.clk.Advance(5 * time.Second)
	if !e.clk.WaitForTimers(1, 5*time.Second) { // the tick is over when the timer is armed again
		t.Fatal("sweeper did not finish its tick")
	}
	cancel()
	<-done
}

func TestEndedRequestCancelsTheApproval(t *testing.T) {
	e := newEnv(t)
	r := e.request(t)
	// The operator denies on the password page (or CLI): approk must not
	// stay open for a late approval that would show "succeeded".
	if _, err := e.svc.Decide(t.Context(), r.ID, false, nil, "password", "operator"); err != nil {
		t.Fatal(err)
	}
	e.tick(t)
	if got := e.fake.Cancelled(); len(got) != 1 || got[0] != r.RunID {
		t.Errorf("cancelled runs = %v, want [%s]", got, r.RunID)
	}
	// A late approval at approk is not possible any more, and a late
	// callback grants nothing.
	if err := e.svc.ReconcileRun(t.Context(), r.RunID); err != nil {
		t.Fatal(err)
	}
	if granted(t, e) {
		t.Error("a cancelled run granted the unlock")
	}
}

func TestExpiredRequestCancelsTheApproval(t *testing.T) {
	e := newEnv(t)
	r := e.request(t)
	e.clk.Advance(11 * time.Minute)
	e.tick(t)
	if got := e.fake.Cancelled(); len(got) != 1 || got[0] != r.RunID {
		t.Errorf("cancelled runs = %v, want [%s]", got, r.RunID)
	}
}

func TestCancelAnswers(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	r := e.request(t)
	ref := unlock.RunRef{ID: r.RunID}
	if err := e.client.Cancel(ctx, ref); err != nil {
		t.Errorf("Cancel(open run) = %v", err)
	}
	if err := e.client.Cancel(ctx, ref); err != nil {
		t.Errorf("Cancel(already cancelled, 409) = %v, want nil: nothing is open any more", err)
	}
	if err := e.client.Cancel(ctx, unlock.RunRef{ID: "does-not-exist"}); err != nil {
		t.Errorf("Cancel(unknown run, 404) = %v, want nil", err)
	}
	e.fake.SetNoCancelRight(true)
	if err := e.client.Cancel(ctx, ref); !errors.Is(err, approk.ErrCancelForbidden) {
		t.Errorf("Cancel(no right) = %v, want ErrCancelForbidden", err)
	}
	e.fake.SetNoCancelRight(false)
	e.fake.SetFail(true)
	if err := e.client.Cancel(ctx, ref); !errors.Is(err, approk.ErrUnavailable) {
		t.Errorf("Cancel(approk down) = %v, want ErrUnavailable", err)
	}
}

// ValidServerName must agree with the pattern of approk's unlock action.
func TestValidServerName(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"a", true},
		{"a-b_1", true},
		{"0server", true},
		{strings.Repeat("a", 64), true},
		{"", false},
		{"Mail", false},
		{"-a", false},
		{"_a", false},
		{strings.Repeat("a", 65), false},
		{"mail server", false},
		{"mail.server", false},
		{"mail/../x", false},
		{"mäil", false},
		{"日本", false},
		{"a\n", false}, // $ must not match before a trailing newline
		{"a\x00", false},
	}
	for _, tt := range tests {
		if got := approk.ValidServerName(tt.name); got != tt.want {
			t.Errorf("ValidServerName(%q) = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// countingReconciler counts the read-backs a callback starts and can hold the
// first one.
type countingReconciler struct {
	inner   approk.Reconciler
	calls   atomic.Int32
	entered chan struct{} // closed when the first call started
	release chan struct{} // the first call waits for it, if not nil
	once    sync.Once
}

func (c *countingReconciler) ReconcileRun(ctx context.Context, runID string) error {
	c.calls.Add(1)
	c.once.Do(func() {
		close(c.entered)
		if c.release != nil {
			<-c.release
		}
	})
	return c.inner.ReconcileRun(ctx, runID)
}

func signedCallback(t *testing.T, url string, clk clock.Clock, body []byte) int {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(body))
	req.Header.Set(approk.HeaderSignature, approk.Sign(secret, clk.Now(), body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func grantCount(t *testing.T, st *store.Store) int {
	t.Helper()
	g, err := st.ListGrants(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return len(g)
}

// The same delivery arriving several times at once starts one read-back and
// creates one grant; the copies that arrive while it runs are told to retry,
// and afterwards the delivery is known.
func TestConcurrentSameDeliveryReadsBackOnce(t *testing.T) {
	e := newEnv(t)
	r := e.request(t)
	e.fake.SetState(r.RunID, "succeeded")
	rec := &countingReconciler{inner: e.svc, entered: make(chan struct{}), release: make(chan struct{})}
	srv := httptest.NewServer(approk.NewCallbackHandler(approk.CallbackOptions{Secret: secret, Clock: e.clk, Deliveries: e.st, Reconciler: rec}))
	defer srv.Close()
	body := []byte(`{"event":"run_finished","delivery_id":"d-1","run_id":"` + r.RunID + `"}`)

	first := make(chan int, 1)
	go func() { first <- signedCallback(t, srv.URL, e.clk, body) }()
	<-rec.entered
	var wg sync.WaitGroup
	statuses := make(chan int, 9)
	for range 9 {
		wg.Go(func() { statuses <- signedCallback(t, srv.URL, e.clk, body) })
	}
	wg.Wait()
	close(statuses)
	for code := range statuses {
		if code != http.StatusServiceUnavailable {
			t.Errorf("a copy of the delivery that is being processed got %d, want 503", code)
		}
	}
	if n := rec.calls.Load(); n != 1 {
		t.Errorf("read-backs while the first is running = %d, want 1", n)
	}
	close(rec.release)
	if code := <-first; code != http.StatusOK {
		t.Errorf("first delivery = %d, want 200", code)
	}
	if n := grantCount(t, e.st); n != 1 {
		t.Errorf("grants = %d, want 1", n)
	}
	if code := signedCallback(t, srv.URL, e.clk, body); code != http.StatusOK || rec.calls.Load() != 1 {
		t.Errorf("replay after the delivery finished = %d with %d read-backs, want 200 and 1", code, rec.calls.Load())
	}
}

// Ten identical deliveries racing without any gate: one grant, one read-back,
// no 4xx, whatever the interleaving.
func TestRacingSameDeliveryGrantsOnce(t *testing.T) {
	e := newEnv(t)
	r := e.request(t)
	e.fake.SetState(r.RunID, "succeeded")
	rec := &countingReconciler{inner: e.svc, entered: make(chan struct{})}
	srv := httptest.NewServer(approk.NewCallbackHandler(approk.CallbackOptions{Secret: secret, Clock: e.clk, Deliveries: e.st, Reconciler: rec}))
	defer srv.Close()
	body := []byte(`{"event":"run_finished","delivery_id":"d-race","run_id":"` + r.RunID + `"}`)
	var wg sync.WaitGroup
	codes := make(chan int, 10)
	for range 10 {
		wg.Go(func() { codes <- signedCallback(t, srv.URL, e.clk, body) })
	}
	wg.Wait()
	close(codes)
	ok := 0
	for code := range codes {
		switch code {
		case http.StatusOK:
			ok++
		case http.StatusServiceUnavailable:
		default:
			t.Errorf("status %d, want 200 or 503", code)
		}
	}
	if ok == 0 {
		t.Error("no copy was answered 200")
	}
	if n := rec.calls.Load(); n != 1 {
		t.Errorf("read-backs = %d, want 1", n)
	}
	if n := grantCount(t, e.st); n != 1 {
		t.Errorf("grants = %d, want 1", n)
	}
}

// A delivery stays known over a restart: the replay is answered 200, starts no
// read-back and brings back no grant that was revoked meanwhile.
func TestReplayAfterRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	e := newEnvAt(t, dir, nil)
	r := e.request(t)
	e.fake.SetState(r.RunID, "succeeded")
	body := []byte(`{"event":"run_finished","delivery_id":"d-restart","run_id":"` + r.RunID + `"}`)
	if code := signedCallback(t, e.cb.URL, e.clk, body); code != http.StatusOK || !granted(t, e) {
		t.Fatalf("first delivery = %d, granted %v", code, granted(t, e))
	}
	if _, err := e.svc.Lock(t.Context(), "alpha", "mail"); err != nil {
		t.Fatal(err)
	}
	if err := e.st.Close(); err != nil {
		t.Fatal(err)
	}

	e2 := newEnvAt(t, dir, e.fake)
	rec := &countingReconciler{inner: e2.svc, entered: make(chan struct{})}
	srv := httptest.NewServer(approk.NewCallbackHandler(approk.CallbackOptions{Secret: secret, Clock: e2.clk, Deliveries: e2.st, Reconciler: rec}))
	defer srv.Close()
	if code := signedCallback(t, srv.URL, e2.clk, body); code != http.StatusOK {
		t.Errorf("replay after the restart = %d, want 200", code)
	}
	if n := rec.calls.Load(); n != 0 {
		t.Errorf("read-backs for the replay = %d, want 0", n)
	}
	if granted(t, e2) {
		t.Error("the replay brought the revoked grant back")
	}
}

// FuzzSignatureHeader feeds arbitrary signature headers, bodies and secrets to
// the check. It must never panic, and it may only say yes to a header that
// really carries the HMAC of this body: whatever is checked is re-derived here
// from the header without the production parser.
func FuzzSignatureHeader(f *testing.F) {
	now := time.Unix(1_800_000_000, 0)
	body := []byte(`{"delivery_id":"d","run_id":"r"}`)
	good := approk.Sign(secret, now, body)
	f.Add(good, body, secret)
	f.Add("", body, secret)
	f.Add("t=1800000000", body, secret)
	f.Add("t=1800000000,v1=", body, secret)
	f.Add("t=1800000000,v1=zz", body, secret)
	f.Add("t=1800000000,v1=abc", body, secret) // odd length
	f.Add("t=-1,v1=00", body, secret)
	f.Add("t=99999999999999999999,v1=00", body, secret)
	f.Add("v1=00,t=1800000000,v1=11", body, secret)
	f.Add(strings.ToUpper(good), body, secret)
	f.Add(good+",extra=1", body, secret)
	f.Add(" "+good, body, secret)
	f.Add(good, body, "")
	f.Fuzz(func(t *testing.T, header string, body []byte, sec string) {
		if !approk.Verify(sec, header, body, now) {
			return
		}
		// Accepted: some "t=<ts>" and "v1=<hex>" in the header must match.
		var ok bool
		for _, ts := range fieldValues(header, "t") {
			n, err := strconv.ParseInt(ts, 10, 64)
			if err != nil {
				continue
			}
			if d := now.Sub(time.Unix(n, 0)); d > 5*time.Minute || d < -time.Minute {
				continue
			}
			want := approk.Sign(sec, time.Unix(n, 0), body)
			for _, sig := range fieldValues(header, "v1") {
				if strings.HasSuffix(want, ",v1="+strings.ToLower(sig)) && strings.HasPrefix(want, "t="+strconv.FormatInt(n, 10)+",") {
					ok = true
				}
			}
		}
		if !ok {
			t.Errorf("Verify accepted %q for body %q and secret %q, but no t/v1 pair of it matches the HMAC", header, body, sec)
		}
	})
}

// fieldValues returns the values of all key=value pairs of a comma list.
func fieldValues(header, key string) []string {
	var out []string
	for p := range strings.SplitSeq(header, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(p), "=")
		if k == key {
			out = append(out, v)
		}
	}
	return out
}

// A 401 means approk did not accept the token. It must not be reported as a
// missing cancel right, which is a 403.
func TestCancelWithRejectedTokenIsNotForbidden(t *testing.T) {
	e := newEnv(t)
	bad, err := approk.New(approk.Options{BaseURL: e.fake.URL, Token: "wrong-token"})
	if err != nil {
		t.Fatal(err)
	}
	r := e.request(t)
	err = bad.Cancel(t.Context(), unlock.RunRef{ID: r.RunID})
	if !errors.Is(err, approk.ErrCancelUnauthorized) {
		t.Errorf("Cancel(rejected token) = %v, want ErrCancelUnauthorized", err)
	}
	if errors.Is(err, approk.ErrCancelForbidden) {
		t.Errorf("Cancel(rejected token) = %v, must not be ErrCancelForbidden", err)
	}
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("Cancel(rejected token) = %v, want the status in the message", err)
	}
}
