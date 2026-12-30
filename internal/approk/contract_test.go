package approk_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/approk"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/unlock"
)

// The contract test runs MCPortal's approk binding against a real approk
// binary: action file, API client, run creation, approval by a signed-in
// approver, signed callback, read-back of GET /runs/{id}, denial and a
// single-call unlock. It runs when MCPORTAL_APPROK_BIN names the binary
// (CI downloads a pinned, checksum-verified release).

const contractAction = `id: mcportal-unlock
title: "MCPortal: unlock server"
approval: required
rate_limit: {max: 20, per: 1h}
params:
  - {name: server,  type: string, pattern: '^[a-z0-9][a-z0-9_-]{0,63}$', required: true}
  - {name: minutes, type: int, min: 0, max: 240, required: true}
  - {name: tool,    type: string, pattern: '^[A-Za-z0-9_.*-]{0,128}$', default: ""}
  - {name: tools,   type: string, pattern: '^([A-Za-z0-9_.-]{1,128}(, [A-Za-z0-9_.-]{1,128}){0,7})?$', default: ""}
  - {name: code,    type: string, pattern: '^[A-HJ-NP-Z2-9]{6}$', required: true}
  - {name: bot,     type: string, pattern: '^[a-z0-9][a-z0-9_-]{0,63}$', required: true}
  - {name: arguments, type: string, max_len: 8192, default: ""}
  - {name: request, type: string, pattern: '^[A-Za-z0-9-]{0,64}$', default: ""}
` + contractDisplay + `parts:
  - id: confirm
    title: "Confirm unlock"
    purpose: "Harmless read-only call to MCPortal; MCPortal grants access itself after checking the run"
    category: safe
    executor: mcportal
    language: http
    code: "call health"
`

const contractDisplay = `display:
  title: "Unlock ${server}"
  requested_by: bot
  highlight:
    - {param: tool,    label: "Tool"}
    - {param: tools,   label: "Tools"}
    - {param: minutes, label: "Access", values: {"0": "one call"}, suffix: " min"}
    - {param: code,    label: "Code"}
  details: [request]
`

const contractConfig = `server:
  listen: "%[1]s"
  base_url: "http://%[1]s"
paths:
  data: %[2]s/data
  actions: %[2]s/actions
  archive: %[2]s/archive
callbacks:
  timeout: 5s
  attempts: 3
  backoff: 1s
  allow_loopback: true
push:
  disabled: true
executors:
  mcportal:
    type: http
    base_url: "%[3]s"
    requests:
      health:
        method: GET
        path: /livez
        read_only: true
        expect: { status: [200] }
`

// apConfig varies the approk of a contract test.
type apConfig struct {
	// TTL is approvals.ttl (default of approk: 24 h).
	TTL string
	// Script, if set, runs the unlock action on a script executor with this
	// sandbox profile (workdir or readonly) instead of the HTTP one: the
	// profile is part of what an approval is bound to, so changing it makes
	// open approvals stale.
	Script string
	// NoApproval sets the unlock action to "approval: none": its runs
	// succeed without anybody approving them.
	NoApproval bool
	// NoArgumentsParam leaves the "arguments" parameter out of the action, as
	// an action from before that parameter existed.
	NoArgumentsParam bool
	// NoToolsParam does the same for the "tools" parameter.
	NoToolsParam bool
	// NoRequestParam leaves out the "request" parameter and the block
	// "display", as an action from before both.
	NoRequestParam bool
	// Other adds a second action, "other-action", with the same parameters.
	Other bool
	// Addr is the address to try first (default: a free one); only the test
	// of the address collision sets it.
	Addr string
}

func (c apConfig) config(addr, dir, target string) string {
	out := fmt.Sprintf(contractConfig, addr, dir, target)
	if c.TTL != "" {
		out += "approvals:\n  ttl: " + c.TTL + "\n"
	}
	if c.Script != "" {
		out += "sandbox:\n  allow_unconfined: true\n  run_as: none\n"
		out += "  # the script executor of the stale test\n"
		out = strings.Replace(out, "executors:\n", "executors:\n  scr:\n    type: script\n    work_dir: "+dir+"/work\n    sandbox: "+c.Script+"\n", 1)
	}
	return out
}

func (c apConfig) action(id string) string {
	a := strings.Replace(contractAction, "id: mcportal-unlock", "id: "+id, 1)
	if c.NoApproval {
		a = strings.Replace(a, "approval: required", "approval: none", 1)
	}
	// approk accepts free text in a parameter only if somebody approves the run.
	if c.NoArgumentsParam || c.NoApproval {
		a = strings.Replace(a, "  - {name: arguments, type: string, max_len: 8192, default: \"\"}\n", "", 1)
	}
	if c.NoRequestParam {
		a = strings.Replace(a, "  - {name: request, type: string, pattern: '^[A-Za-z0-9-]{0,64}$', default: \"\"}\n", "", 1)
		a = strings.Replace(a, contractDisplay, "", 1)
	}
	if c.NoToolsParam || c.NoApproval {
		a = strings.Replace(a, "    - {param: tools,   label: \"Tools\"}\n", "", 1)
		a = strings.Replace(a, "  - {name: tools,   type: string, pattern: '^([A-Za-z0-9_.-]{1,128}(, [A-Za-z0-9_.-]{1,128}){0,7})?$', default: \"\"}\n", "", 1)
	}
	if c.Script != "" {
		a = strings.Replace(a, "executor: mcportal\n    language: http\n    code: \"call health\"", "executor: scr\n    language: sh\n    code: \"true\"", 1)
	}
	return a
}

const contractPassword = "contract test password"

// approkProcess is an approk with its own data directory; stop and launch
// make it restartable on the same address and data.
type approkProcess struct {
	t      *testing.T
	bin    string
	dir    string
	addr   string
	target string
	config string
	base   string
	env    []string
	log    *bytes.Buffer
	mu     sync.Mutex
	cmd    *exec.Cmd
	done   chan struct{}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

func startApprok(t *testing.T, bin, targetURL string, opts ...apConfig) *approkProcess {
	t.Helper()
	var c apConfig
	if len(opts) > 0 {
		c = opts[0]
	}
	dir := t.TempDir()
	for _, d := range []string{"data", "actions", "archive", "work"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	addr := c.Addr
	if addr == "" {
		addr = freeAddr(t)
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	p := &approkProcess{t: t, bin: bin, dir: dir, addr: addr, target: targetURL, config: filepath.Join(dir, "config.yaml"), base: "http://" + addr, log: &bytes.Buffer{},
		env: append(os.Environ(), "APPROK_SECRET_KEY="+base64.StdEncoding.EncodeToString(key))}
	if err := os.WriteFile(p.passwordFile(), []byte(contractPassword), 0o600); err != nil {
		t.Fatal(err)
	}
	p.configure(c)
	if err := os.WriteFile(filepath.Join(dir, "actions", "mcportal-unlock.yaml"), []byte(c.action("mcportal-unlock")), 0o600); err != nil {
		t.Fatal(err)
	}
	if c.Other {
		if err := os.WriteFile(filepath.Join(dir, "actions", "other-action.yaml"), []byte(c.action("other-action")), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if out := p.cli("", "validate"); !strings.Contains(out, "mcportal-unlock") {
		t.Fatalf("approk validate: %s", out)
	}
	t.Cleanup(func() {
		p.stop()
		if t.Failed() {
			p.mu.Lock()
			t.Logf("approk log:\n%s", p.log.String())
			p.mu.Unlock()
		}
	})
	p.launchOnFreeAddr(c)
	return p
}

// passwordFile is where the password of the first admin is kept: approk only
// reads it from a file.
func (p *approkProcess) passwordFile() string { return filepath.Join(p.dir, "bootstrap.password") }

// configure writes the config file for c.
func (p *approkProcess) configure(c apConfig) {
	p.t.Helper()
	if err := os.WriteFile(p.config, []byte(c.config(p.addr, p.dir, p.target)), 0o600); err != nil {
		p.t.Fatal(err)
	}
}

// errAddrInUse means another process (usually another parallel test) took
// the address between freeAddr and approk's bind.
var errAddrInUse = errors.New("approk: address already in use")

// launch starts approk and waits until it is ready.
func (p *approkProcess) launch() {
	p.t.Helper()
	if err := p.tryLaunch(); err != nil {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.t.Fatalf("approk did not get ready: %v\n%s", err, p.log.String())
	}
}

// launchOnFreeAddr is launch for a fresh approk: it picks another address
// and tries again when the one it got was taken in the meantime (an address
// cannot be handed over to the child process, so picking and binding are two
// steps and parallel tests can collide in between).
func (p *approkProcess) launchOnFreeAddr(c apConfig) {
	p.t.Helper()
	var err error
	for range 8 {
		if err = p.tryLaunch(); !errors.Is(err, errAddrInUse) {
			break
		}
		p.stop()
		p.mu.Lock()
		p.log.Reset()
		p.mu.Unlock()
		p.addr = freeAddr(p.t)
		p.base = "http://" + p.addr
		p.configure(c)
	}
	if err != nil {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.t.Fatalf("approk did not get ready: %v\n%s", err, p.log.String())
	}
}

// startupGrace is how long approk has to stay up after it logged that it
// listens before a successful /readyz is believed: when the address was
// taken, approk logs, fails to bind and exits right after, and the answer
// came from whoever owns the address.
const startupGrace = 400 * time.Millisecond

func (p *approkProcess) tryLaunch() error {
	cmd := exec.Command(p.bin, "-config", p.config, "serve")
	cmd.Env = append(slices.Clone(p.env), "APPROK_BOOTSTRAP_USER=admin", "APPROK_BOOTSTRAP_PASSWORD_FILE="+p.passwordFile())
	lw := &lockedWriter{mu: &p.mu, b: p.log}
	cmd.Stdout, cmd.Stderr = lw, lw
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	p.mu.Lock()
	p.cmd, p.done = cmd, done
	p.mu.Unlock()
	logged := func(s string) bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return strings.Contains(p.log.String(), s)
	}
	exited := func() error {
		select {
		case <-done:
			if logged("address already in use") {
				return errAddrInUse
			}
			return errors.New("approk exited while starting")
		default:
			return nil
		}
	}
	deadline := time.Now().Add(20 * time.Second)
	var listening time.Time
	var lastErr error
	for {
		if err := exited(); err != nil {
			return err
		}
		if listening.IsZero() && logged("approk listening") {
			listening = time.Now()
		}
		if !listening.IsZero() && time.Since(listening) >= startupGrace {
			resp, err := http.Get(p.base + "/readyz")
			lastErr = err
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					// Still up after the grace: the address is ours.
					return exited()
				}
			}
		}
		if time.Now().After(deadline) {
			if lastErr == nil {
				lastErr = errors.New("not ready")
			}
			return lastErr
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// stop ends approk (SIGINT, then SIGKILL after 10 s). It is safe to call twice.
func (p *approkProcess) stop() {
	p.mu.Lock()
	cmd, done := p.cmd, p.done
	p.cmd = nil
	p.mu.Unlock()
	if cmd == nil {
		return
	}
	_ = cmd.Process.Signal(os.Interrupt)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		<-done
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

// cli runs an approk command and returns its stdout.
func (p *approkProcess) cli(stdin string, args ...string) string {
	p.t.Helper()
	cmd := exec.Command(p.bin, append([]string{"-config", p.config}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Env = p.env
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		p.t.Fatalf("approk %v: %v\n%s", args, err, errOut.String())
	}
	return out.String()
}

// firstLine returns the first non-empty line, e.g. a printed token.
func firstLine(s string) string {
	sc := bufio.NewScanner(strings.NewReader(s))
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" {
			return line
		}
	}
	return ""
}

// approver is a signed-in approk user session.
type approver struct {
	t    *testing.T
	base string
	c    *http.Client
	csrf string
}

func (p *approkProcess) login(ctx context.Context) *approver {
	p.t.Helper()
	jar, _ := cookiejar.New(nil)
	a := &approver{t: p.t, base: p.base, c: &http.Client{Jar: jar, Timeout: 15 * time.Second}}
	var out struct {
		CSRF string `json:"csrf_token"`
	}
	a.post(ctx, "/api/v1/auth/login", map[string]any{"username": "admin", "password": contractPassword}, &out)
	if out.CSRF == "" {
		p.t.Fatal("approk login returned no csrf_token")
	}
	a.csrf = out.CSRF
	return a
}

func (a *approver) post(ctx context.Context, p string, body, out any) {
	a.t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, a.base+p, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if a.csrf != "" {
		req.Header.Set("X-CSRF-Token", a.csrf)
	}
	resp, err := a.c.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		a.t.Fatalf("POST %s = %d: %s", p, resp.StatusCode, data)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			a.t.Fatalf("POST %s: %v: %s", p, err, data)
		}
	}
}

func (a *approver) approve(ctx context.Context, approvalURL string) {
	a.t.Helper()
	a.post(ctx, "/api/v1/approvals/"+path.Base(approvalURL)+"/approve", map[string]any{"categories": map[string]string{"confirm": "safe"}}, nil)
}

func (a *approver) deny(ctx context.Context, approvalURL string) {
	a.t.Helper()
	a.post(ctx, "/api/v1/approvals/"+path.Base(approvalURL)+"/deny", map[string]any{"reason": "contract test"}, nil)
}

// switchHandler lets the callback server start before its secret exists.
type switchHandler struct{ h atomic.Pointer[http.Handler] }

func (s *switchHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h := s.h.Load(); h != nil {
		(*h).ServeHTTP(w, r)
		return
	}
	http.Error(w, "not ready", http.StatusServiceUnavailable)
}

// recordingReconciler counts callbacks that passed the signature check.
type recordingReconciler struct {
	svc  *unlock.Service
	mu   sync.Mutex
	runs []string
}

func (r *recordingReconciler) ReconcileRun(ctx context.Context, runID string) error {
	r.mu.Lock()
	r.runs = append(r.runs, runID)
	r.mu.Unlock()
	return r.svc.ReconcileRun(ctx, runID)
}

func (r *recordingReconciler) seen(runID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Contains(r.runs, runID)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// shownRun is what approk shows of a run besides its parameters.
type shownRun struct {
	Title  string            `json:"title"`
	Reason string            `json:"reason"`
	Params map[string]string `json:"params"`
}

// run reads a run with the token of the client that asked for it.
func (p *approkProcess) run(ctx context.Context, token, id string) shownRun {
	p.t.Helper()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, p.base+"/api/v1/runs/"+id, http.NoBody)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Run shownRun `json:"run"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || resp.StatusCode != http.StatusOK {
		p.t.Fatalf("GET run %s = %d, %v", id, resp.StatusCode, err)
	}
	return out.Run
}

// The binding works with the action of docs/approk.md and with one from before
// "request" and "display".
func TestContractWithRealApprok(t *testing.T) {
	t.Run("action with request and display", func(t *testing.T) { testContract(t, apConfig{}) })
	t.Run("action from before both", func(t *testing.T) { testContract(t, apConfig{NoRequestParam: true}) })
}

func testContract(t *testing.T, config apConfig) {
	t.Helper()
	bin := os.Getenv("MCPORTAL_APPROK_BIN")
	if bin == "" {
		t.Skip("MCPORTAL_APPROK_BIN is not set; the contract test needs an approk binary")
	}
	ctx := t.Context()
	var livez atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/livez" {
			livez.Add(1)
		}
		_, _ = w.Write([]byte("ok\n"))
	}))
	defer target.Close()
	ap := startApprok(t, bin, target.URL, config)

	token := firstLine(ap.cli("", "client", "add", "mcportal", "--actions", "mcportal-unlock", "--cancel"))
	if token == "" {
		t.Fatal("approk printed no client token")
	}
	client, err := approk.New(approk.Options{BaseURL: ap.base, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "mcportal"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// A service runs once, as in the process: it submits nothing after its Run
	// has ended. A test that needs Run has its own service on the same store.
	newService := func() *unlock.Service {
		return unlock.New(unlock.Options{Store: st, Approver: client, SweepInterval: 200 * time.Millisecond,
			Limits: func(server string) (int, bool) { return 30, server == "mail" }})
	}
	svc := newService()
	rec := &recordingReconciler{svc: svc}

	sw := &switchHandler{}
	cbServer := httptest.NewServer(sw)
	defer cbServer.Close()
	secret := firstLine(ap.cli("", "client", "callback", "mcportal", cbServer.URL+"/approk/callback"))
	if secret == "" {
		t.Fatal("approk printed no callback secret")
	}
	h := http.Handler(approk.NewCallbackHandler(approk.CallbackOptions{Secret: secret, Deliveries: st, Reconciler: rec}))
	sw.h.Store(&h)
	op := ap.login(ctx)

	// wantShown checks the title, the reason and the request ID the approver
	// reads. quoted is the reason of the bot; intro is what the reason has
	// after the request ID for an action without "request".
	wantShown := func(t *testing.T, r store.UnlockRequest, intro, quoted string) {
		t.Helper()
		short := r.ID[:8]
		want := shownRun{Title: "Unlock mail", Reason: quoted, Params: map[string]string{"request": short}}
		if config.NoRequestParam {
			want = shownRun{Title: "MCPortal: unlock server", Reason: "MCPortal unlock request " + short + intro}
			if quoted != "" {
				want.Reason += "; reason, written by the bot: " + quoted
			}
		}
		got := ap.run(ctx, token, r.RunID)
		if got.Title != want.Title || got.Reason != want.Reason || got.Params["request"] != want.Params["request"] {
			t.Errorf("run at approk = %+v, want %+v", got, want)
		}
	}

	t.Run("time window approved, decided by the callback", func(t *testing.T) {
		minutes := 15
		status, err := svc.RequestUnlock(ctx, unlock.Ask{Bot: "contract-bot", Server: "mail", Tool: "send_mail", Minutes: &minutes, Reason: weeklyReason})
		if err != nil || status.ApprovalError != "" {
			t.Fatalf("RequestUnlock() = %+v, %v", status, err)
		}
		r := status.Request
		if r.RunID == "" || !strings.HasPrefix(r.ApprovalURL, ap.base+"/approvals/") {
			t.Fatalf("request = %+v, want an approk run and approval link", r)
		}
		wantShown(t, r, "", weeklyQuoted)
		out, err := client.Reconcile(ctx, unlock.RunRef{ID: r.RunID})
		if err != nil || out.Decision != unlock.Undecided {
			t.Fatalf("Reconcile(pending) = %+v, %v", out, err)
		}
		want := map[string]string{"server": "mail", "minutes": "15", "tool": "send_mail", "code": r.Code, "bot": "contract-bot"}
		for k, v := range want {
			if out.Params[k] != v {
				t.Errorf("run param %s = %q, want %q (approk must expose the params)", k, out.Params[k], v)
			}
		}
		op.approve(ctx, r.ApprovalURL)
		waitFor(t, "the grant from the callback", func() bool {
			_, ok, _ := svc.UnlockedUntil(ctx, "contract-bot", "mail", "send_mail")
			return ok
		})
		if !rec.seen(r.RunID) {
			t.Error("the grant did not come through a verified callback")
		}
		if livez.Load() == 0 {
			t.Error("approk's part never called /livez")
		}
		got, _ := st.GetRequest(ctx, r.ID)
		if got.State != store.StateGranted || got.DecidedVia != "approk" {
			t.Errorf("request after approval = %s via %q", got.State, got.DecidedVia)
		}
	})

	t.Run("time window for two tools approved once", func(t *testing.T) {
		tools := []string{"send_mail", "delete_mail"}
		status, err := svc.RequestUnlock(ctx, unlock.Ask{Bot: "contract-bot-list", Server: "mail", Tools: tools})
		if err != nil || status.ApprovalError != "" || status.Request.RunID == "" {
			t.Fatalf("RequestUnlock() = %+v, %v", status, err)
		}
		out, err := client.Reconcile(ctx, unlock.RunRef{ID: status.Request.RunID})
		if err != nil || out.Params["tools"] != "send_mail, delete_mail" || out.Params["tool"] != "" {
			t.Fatalf("run at approk = %+v, %v, want both tools in \"tools\"", out, err)
		}
		wantShown(t, status.Request, "", "")
		op.approve(ctx, status.Request.ApprovalURL)
		waitFor(t, "the grants of the list", func() bool {
			got, _ := st.GetRequest(ctx, status.Request.ID)
			return got.State == store.StateGranted
		})
		for _, tool := range tools {
			if _, ok, err := svc.UnlockedUntil(ctx, "contract-bot-list", "mail", tool); err != nil || !ok {
				t.Errorf("window for %s = %v, %v, want one", tool, ok, err)
			}
		}
		if _, ok, _ := svc.UnlockedUntil(ctx, "contract-bot-list", "mail", "other"); ok {
			t.Error("a tool that is not in the list is unlocked")
		}
	})

	t.Run("single call approved, decided by polling", func(t *testing.T) {
		// No callback: polling alone must be enough.
		ap.cli("", "client", "callback", "mcportal", "-")
		svc := newService()
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- svc.Run(runCtx) }()
		defer func() { cancel(); <-done }()
		c := unlock.Call{Bot: "contract-bot2", Server: "mail", Tool: "send_mail", Args: json.RawMessage(`{"to":"private-recipient"}`)}
		le, ok := errors.AsType[*unlock.LockedError](svc.Gate(ctx, c))
		if !ok || le.Request.RunID == "" {
			t.Fatalf("Gate() = %v, want a pending request with a run", le)
		}
		out, err := client.Reconcile(ctx, unlock.RunRef{ID: le.Request.RunID})
		if err != nil || out.Params["minutes"] != "0" || out.Params["tool"] != "send_mail" {
			t.Fatalf("single-call run = %+v, %v", out, err)
		}
		if want := `{"to":"private-recipient"}`; out.Params["arguments"] != want {
			t.Fatalf("arguments at approk = %q, want %s: the approver is shown what will run", out.Params["arguments"], want)
		}
		wantShown(t, le.Request, ": one call of send_mail on mail", "")
		op.approve(ctx, le.Request.ApprovalURL)
		waitFor(t, "the single-call grant from polling", func() bool {
			got, _ := st.GetRequest(ctx, le.Request.ID)
			return got.State == store.StateGranted
		})
		if err := svc.Gate(ctx, c); err != nil {
			t.Errorf("granted call = %v", err)
		}
		if err := svc.Gate(ctx, c); !errors.Is(err, unlock.ErrLocked) {
			t.Errorf("second call = %v, want locked", err)
		}
	})

	t.Run("denied", func(t *testing.T) {
		status, err := svc.RequestUnlock(ctx, unlock.Ask{Bot: "contract-bot3", Server: "mail", Tool: "send_mail"})
		if err != nil {
			t.Fatal(err)
		}
		wantShown(t, status.Request, "", "")
		op.deny(ctx, status.Request.ApprovalURL)
		var out unlock.Outcome
		waitFor(t, "the denied run", func() bool {
			out, err = client.Reconcile(ctx, unlock.RunRef{ID: status.Request.RunID})
			return err == nil && out.Decision == unlock.Rejected
		})
		if err := svc.ReconcileRun(ctx, status.Request.RunID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.RequestUnlock(ctx, unlock.Ask{Bot: "contract-bot3", Server: "mail", Tool: "send_mail"}); !errors.Is(err, unlock.ErrDenied) {
			t.Errorf("request after the denial = %v, want the cooldown", err)
		}
	})

	t.Run("ended by MCPortal, the run is cancelled", func(t *testing.T) {
		svc := newService()
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- svc.Run(runCtx) }()
		defer func() { cancel(); <-done }()
		status, err := svc.RequestUnlock(ctx, unlock.Ask{Bot: "contract-bot4", Server: "mail", Tool: "send_mail"})
		if err != nil {
			t.Fatal(err)
		}
		// The operator decides on MCPortal's own page, not at approk.
		if _, err := svc.Decide(ctx, status.Request.ID, false, nil, "password", "operator"); err != nil {
			t.Fatal(err)
		}
		var out unlock.Outcome
		waitFor(t, "approk to cancel the run", func() bool {
			out, err = client.Reconcile(ctx, unlock.RunRef{ID: status.Request.RunID})
			return err == nil && out.Detail == "approk state cancelled"
		})
		if out.Decision != unlock.Ended {
			t.Errorf("cancelled run decision = %v, want Ended", out.Decision)
		}
		// Cancelling again, or a run that is over, is not an error.
		if err := client.Cancel(ctx, unlock.RunRef{ID: status.Request.RunID}); err != nil {
			t.Errorf("Cancel(cancelled run) = %v", err)
		}
	})
}
