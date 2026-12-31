package upstream

import (
	"context"
	"errors"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

func TestMain(m *testing.M) {
	fakemcp.MaybeRunStdio(context.Background())
	os.Exit(m.Run())
}

func stdioServer(extraEnv map[string]string) *config.Server {
	cmd, args := fakemcp.StdioCommand()
	env := fakemcp.StdioEnv()
	maps.Copy(env, extraEnv)
	return &config.Server{Name: "fake", Kind: config.KindStdio, Command: cmd, Args: args, Env: env}
}

func testLookup(k string) (string, bool) {
	switch k {
	case "PATH":
		return os.Getenv("PATH"), true
	case "HOME":
		return "/home/test", true
	case "MCPORTAL_SECRET_TOKEN":
		return "must-not-leak", true
	}
	return "", false
}

func connect(ctx context.Context, t *testing.T, srv *config.Server, opts Options) *Session {
	t.Helper()
	if opts.Lookup == nil {
		opts.Lookup = testLookup
	}
	opts.Grace = time.Second
	s, err := NewConnector(opts).Connect(ctx, srv, 30*time.Second)
	if err != nil {
		t.Fatalf("Connect(%s) error = %v", srv.Name, err)
	}
	t.Cleanup(func() { s.Close(context.WithoutCancel(ctx)) })
	return s
}

func resultText(t *testing.T, r *mcp.CallToolResult) string {
	t.Helper()
	if r == nil || len(r.Content) == 0 {
		t.Fatalf("result has no content: %+v", r)
	}
	tc, ok := r.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("content is %T, want text", r.Content[0])
	}
	return tc.Text
}

func TestStdioToolsAndCall(t *testing.T) {
	s := connect(t.Context(), t, stdioServer(nil), Options{})
	tools, err := s.Tools(t.Context())
	if err != nil {
		t.Fatalf("Tools() error = %v", err)
	}
	names := map[string]bool{}
	for _, tool := range tools {
		names[tool.Name] = true
	}
	if !names["echo"] || !names["read_status"] {
		t.Errorf("Tools() = %v, want echo and read_status", names)
	}
	res, err := s.Call(t.Context(), "echo", map[string]any{"text": "hi"}, time.Minute)
	if err != nil {
		t.Fatalf("Call(echo) error = %v", err)
	}
	if got := resultText(t, res); got != "hi" {
		t.Errorf("Call(echo) = %q, want %q", got, "hi")
	}
	if err := s.Ping(t.Context()); err != nil {
		t.Errorf("Ping() error = %v", err)
	}
	if !strings.Contains(s.kid.stderrText(), "fake server starting") {
		t.Errorf("stderr = %q, want the child's stderr", s.kid.stderrText())
	}
}

func TestStdioEnvironmentIsRestricted(t *testing.T) {
	s := connect(t.Context(), t, stdioServer(map[string]string{"SERVER_VAR": "x", "HOME": "/srv/home"}), Options{})
	res, err := s.Call(t.Context(), "env", nil, time.Minute)
	if err != nil {
		t.Fatalf("Call(env) error = %v", err)
	}
	env := resultText(t, res)
	if strings.Contains(env, "must-not-leak") || strings.Contains(env, "MCPORTAL_SECRET_TOKEN") {
		t.Error("child sees a variable outside the whitelist")
	}
	for _, want := range []string{"SERVER_VAR=x", "HOME=/srv/home", "PATH="} {
		if !strings.Contains(env, want) {
			t.Errorf("child env does not contain %q:\n%s", want, env)
		}
	}
	// The real process environment of the test is not inherited either.
	if strings.Contains(env, "GOCACHE=") || strings.Contains(env, "GOPATH=") {
		t.Error("child inherited MCPortal's environment")
	}
}

func TestChildEnv(t *testing.T) {
	got := ChildEnv(testLookup, map[string]string{"PATH": "/override", "A": "1"})
	want := "A=1,HOME=/home/test,PATH=/override"
	if strings.Join(got, ",") != want {
		t.Errorf("ChildEnv() = %q, want %q", got, want)
	}
}

func alive(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	// A zombie is gone for our purposes.
	fields := strings.Fields(string(stat))
	return len(fields) > 2 && fields[2] != "Z"
}

func waitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for alive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("process %d still alive", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestStdioProcessGroupIsCleanedUp(t *testing.T) {
	s := connect(t.Context(), t, stdioServer(nil), Options{})
	res, err := s.Call(t.Context(), "ids", nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	f := strings.Fields(resultText(t, res))
	if len(f) != 4 || f[2] != f[3] {
		t.Errorf("child ids = %v, want pgid == pid (own process group)", f)
	}
	childPid, _ := strconv.Atoi(f[3])
	res, err = s.Call(t.Context(), "spawn", nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	grandchild, _ := strconv.Atoi(resultText(t, res))
	if !alive(grandchild) {
		t.Fatal("grandchild not running")
	}
	if err := s.Close(t.Context()); err != nil {
		t.Logf("Close() = %v", err)
	}
	waitGone(t, childPid)
	waitGone(t, grandchild)
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Error("Done() not closed after Close")
	}
}

func TestStdioCrashEndsSession(t *testing.T) {
	s := connect(t.Context(), t, stdioServer(nil), Options{})
	_, err := s.Call(t.Context(), "crash", nil, time.Minute)
	if !errors.Is(err, ErrTransport) {
		t.Errorf("Call(crash) error = %v, want ErrTransport", err)
	}
	select {
	case <-s.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("Done() not closed after the child crashed")
	}
}

func TestCancelContextStopsChild(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	s := connect(ctx, t, stdioServer(nil), Options{})
	res, err := s.Call(ctx, "ids", nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.Fields(resultText(t, res))[3])
	cancel()
	waitGone(t, pid)
	select {
	case <-s.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("Done() not closed after ctx was cancelled")
	}
}

func TestCancelContextStopsCall(t *testing.T) {
	s := connect(t.Context(), t, stdioServer(nil), Options{})
	ctx, cancel := context.WithCancel(t.Context())
	errc := make(chan error, 1)
	go func() {
		_, err := s.Call(ctx, "slow", map[string]any{"ms": 60000}, time.Hour)
		errc <- err
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Call() after cancel error = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancelled call did not return")
	}
	// The session stays usable.
	if _, err := s.Call(t.Context(), "echo", map[string]any{"text": "x"}, time.Minute); err != nil {
		t.Errorf("Call(echo) after a cancelled call error = %v", err)
	}
}

func TestCallIdleTimeout(t *testing.T) {
	clk := clock.NewFake(time.Unix(0, 0))
	s := connect(t.Context(), t, stdioServer(nil), Options{Clock: clk})
	errc := make(chan error, 1)
	go func() {
		_, err := s.Call(t.Context(), "slow", map[string]any{"ms": 60000}, 5*time.Minute)
		errc <- err
	}()
	if !clk.WaitForTimers(1, 5*time.Second) {
		t.Fatal("call timer not armed")
	}
	clk.Advance(5 * time.Minute)
	select {
	case err := <-errc:
		if !errors.Is(err, ErrCallTimeout) {
			t.Errorf("Call() error = %v, want ErrCallTimeout", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("call did not time out")
	}
}

func TestProgressResetsTimeout(t *testing.T) {
	// Real clock: the call takes 400 ms, the idle timeout is 150 ms, and
	// progress every 20 ms keeps it alive.
	s := connect(t.Context(), t, stdioServer(nil), Options{})
	if _, err := s.Call(t.Context(), "slow", map[string]any{"ms": 400, "progress": true}, 150*time.Millisecond); err != nil {
		t.Errorf("Call(slow with progress) error = %v, want success", err)
	}
	if _, err := s.Call(t.Context(), "slow", map[string]any{"ms": 400}, 150*time.Millisecond); !errors.Is(err, ErrCallTimeout) {
		t.Errorf("Call(slow without progress) error = %v, want ErrCallTimeout", err)
	}
}

func TestProtocolError(t *testing.T) {
	s := connect(t.Context(), t, stdioServer(nil), Options{})
	_, err := s.Call(t.Context(), "no_such_tool", nil, time.Minute)
	if !errors.Is(err, ErrProtocol) {
		t.Errorf("Call(no_such_tool) error = %v, want ErrProtocol", err)
	}
}

func TestHandshakeTimeoutKillsChild(t *testing.T) {
	srv := &config.Server{Name: "mute", Kind: config.KindStdio, Command: "sleep", Args: []string{"30"}}
	start := time.Now()
	_, err := NewConnector(Options{Lookup: testLookup, Grace: 200 * time.Millisecond}).Connect(t.Context(), srv, 300*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Connect(mute) error = %v, want DeadlineExceeded", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("Connect(mute) took %v", d)
	}
}

func TestStartFailure(t *testing.T) {
	srv := &config.Server{Name: "missing", Kind: config.KindStdio, Command: "/nonexistent/binary"}
	if _, err := NewConnector(Options{Lookup: testLookup}).Connect(t.Context(), srv, time.Second); err == nil {
		t.Error("Connect(missing binary) error = nil, want error")
	}
	srv = stdioServer(map[string]string{"FAKE_FAIL_START": "1"})
	if _, err := NewConnector(Options{Lookup: testLookup}).Connect(t.Context(), srv, 10*time.Second); err == nil {
		t.Error("Connect(child exits at start) error = nil, want error")
	}
}

func httpServer(t *testing.T) *httptest.Server {
	t.Helper()
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return fakemcp.NewServer() }, nil)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer upstream-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	return ts
}

func TestHTTPWithFixedHeaders(t *testing.T) {
	ts := httpServer(t)
	srv := &config.Server{Name: "remote", Kind: config.KindHTTP, URL: ts.URL, Headers: map[string]string{"Authorization": "Bearer upstream-token"}}
	s := connect(t.Context(), t, srv, Options{})
	res, err := s.Call(t.Context(), "echo", map[string]any{"text": "over http"}, time.Minute)
	if err != nil {
		t.Fatalf("Call(echo) error = %v", err)
	}
	if got := resultText(t, res); got != "over http" {
		t.Errorf("Call(echo) = %q", got)
	}
	if err := s.Ping(t.Context()); err != nil {
		t.Errorf("Ping() error = %v", err)
	}
	if s.kid != nil {
		t.Error("an HTTP session has a child")
	}
	srv.Headers = map[string]string{"Authorization": "Bearer wrong"}
	if _, err := NewConnector(Options{}).Connect(t.Context(), srv, 5*time.Second); err == nil {
		t.Error("Connect() with a wrong header error = nil, want error")
	}
}

func TestHTTPServerGoneIsTransportError(t *testing.T) {
	ts := httpServer(t)
	srv := &config.Server{Name: "remote", Kind: config.KindHTTP, URL: ts.URL, Headers: map[string]string{"Authorization": "Bearer upstream-token"}}
	s := connect(t.Context(), t, srv, Options{})
	ts.CloseClientConnections()
	ts.Close()
	if err := s.Ping(t.Context()); !errors.Is(err, ErrTransport) {
		t.Errorf("Ping() after the server stopped error = %v, want ErrTransport", err)
	}
}

func TestChildUIDAndGID(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root to switch the child's uid")
	}
	uid, gid := uint32(65534), uint32(65534)
	// The test binary lives in a private build directory; the child user
	// needs a copy it can execute.
	dir := t.TempDir()
	for _, d := range []string{filepath.Dir(dir), dir} {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	bin, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "fake")
	if err := os.WriteFile(exe, bin, 0o755); err != nil {
		t.Fatal(err)
	}
	srv := stdioServer(map[string]string{"HOME": dir})
	srv.Command = exe
	s := connect(t.Context(), t, srv, Options{ChildUID: &uid, ChildGID: &gid})
	res, err := s.Call(t.Context(), "ids", nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if f := strings.Fields(resultText(t, res)); f[0] != "65534" || f[1] != "65534" {
		t.Errorf("child uid/gid = %s/%s, want 65534/65534", f[0], f[1])
	}
}

func TestRingBuffer(t *testing.T) {
	r := newRingBuffer(5)
	r.Write([]byte("abc"))
	r.Write([]byte("defg"))
	if got := r.String(); got != "cdefg" {
		t.Errorf("ringBuffer.String() = %q, want %q", got, "cdefg")
	}
}

func TestCloseWithDeadlineFitsBudget(t *testing.T) {
	// A child that ignores stdin EOF and SIGTERM is killed within the
	// deadline of the close context.
	srv := &config.Server{Name: "stubborn", Kind: config.KindStdio, Command: "sh", Args: []string{"-c", `trap "" TERM; exec 0<&-; while :; do sleep 1; done`}}
	opts := Options{Lookup: testLookup, Grace: 5 * time.Second}
	opts.defaults()
	p, _, err := startProcess(t.Context(), srv, opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 900*time.Millisecond)
	defer cancel()
	start := time.Now()
	p.stop(ctx, 5*time.Second)
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("stop() took %v, want about the 900 ms budget", d)
	}
	waitGone(t, p.pgid)
}

// TestHugeStderrLineKeepsChildAlive: a stderr line longer than the line
// buffer must neither close the pipe (the child would die on SIGPIPE) nor
// stop it from being drained (the child would block).
func TestHugeStderrLineKeepsChildAlive(t *testing.T) {
	s := connect(t.Context(), t, stdioServer(map[string]string{"FAKE_STDERR_BYTES": "300000"}), Options{})
	res, err := s.Call(t.Context(), "echo", map[string]any{"text": "still alive"}, time.Minute)
	if err != nil {
		t.Fatalf("Call(echo) after a 300 kB stderr line error = %v", err)
	}
	if got := resultText(t, res); got != "still alive" {
		t.Errorf("Call(echo) = %q", got)
	}
	if got := s.kid.stderrText(); len(got) > stderrLimit {
		t.Errorf("stderr has %d bytes, want at most %d", len(got), stderrLimit)
	}
}

// TestSignalBeforeStartNeverKillsOwnGroup: the process group id is unknown
// until the child has started. kill(0, sig) would signal MCPortal's own
// process group, so signal must do nothing then.
func TestSignalBeforeStartNeverKillsOwnGroup(t *testing.T) {
	var pids []int
	p := &process{kill: func(pid int, _ syscall.Signal) error {
		pids = append(pids, pid)
		return nil
	}}
	if err := p.signal(syscall.SIGTERM); err != nil {
		t.Errorf("signal() error = %v", err)
	}
	if len(pids) != 0 {
		t.Errorf("signal() before start called kill(%v), want no call", pids)
	}
	p.pgid = 4242
	_ = p.signal(syscall.SIGTERM)
	if len(pids) != 1 || pids[0] != -4242 {
		t.Errorf("signal() after start called kill(%v), want [-4242]", pids)
	}
}

// TestCancelDuringStartTerminatesChild: cancelling the context while the
// child starts must still end it (the cancel hook runs concurrently with
// Start and must see the process group id).
func TestCancelDuringStartTerminatesChild(t *testing.T) {
	srv := &config.Server{Name: "sleeper", Kind: config.KindStdio, Command: "sleep", Args: []string{"300"}}
	opts := Options{Lookup: testLookup, Grace: time.Second}
	opts.defaults()
	for range 20 {
		ctx, cancel := context.WithCancel(t.Context())
		type started struct {
			p   *process
			err error
		}
		ch := make(chan started, 1)
		go func() {
			p, _, err := startProcess(ctx, srv, opts)
			ch <- started{p, err}
		}()
		cancel()
		r := <-ch
		if r.err != nil {
			continue // cancelled before the child started
		}
		select {
		case <-r.p.exited:
		case <-time.After(5 * time.Second):
			t.Fatalf("child %d still running after its context was cancelled", r.p.pgid)
		}
	}
}

// TestTransportErrorsDoNotLeakConfiguredValues: the URL (query string,
// credentials) and the header values are resolved secrets; they must not
// appear in errors, which end up in the log.
func TestTransportErrorsDoNotLeakConfiguredValues(t *testing.T) {
	ts := httpServer(t)
	srv := &config.Server{
		Name: "remote", Kind: config.KindHTTP, URL: ts.URL + "/mcp?token=QUERYSECRET",
		Headers: map[string]string{"Authorization": "Bearer upstream-token", "X-Key": "HEADERSECRET"},
	}
	s := connect(t.Context(), t, srv, Options{})
	ts.CloseClientConnections()
	ts.Close()
	_, callErr := s.Call(t.Context(), "echo", map[string]any{"text": "x"}, time.Minute)
	_, toolsErr := s.Tools(t.Context())
	for name, err := range map[string]error{"Call": callErr, "Tools": toolsErr, "Ping": s.Ping(t.Context())} {
		if !errors.Is(err, ErrTransport) {
			t.Errorf("%s() after the server stopped error = %v, want ErrTransport", name, err)
			continue
		}
		for _, secret := range []string{"QUERYSECRET", "upstream-token", "HEADERSECRET", "/mcp"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s() error %q contains %q", name, err, secret)
			}
		}
	}
}

// TestCloseReleasesIdleHTTPConnections: every session has its own
// transport, so its idle connections must not outlive it.
func TestCloseReleasesIdleHTTPConnections(t *testing.T) {
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return fakemcp.NewServer() }, nil)
	var open atomic.Int32
	ts := httptest.NewUnstartedServer(h)
	ts.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		switch st {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed, http.StateHijacked:
			open.Add(-1)
		}
	}
	ts.Start()
	t.Cleanup(ts.Close)
	srv := &config.Server{Name: "remote", Kind: config.KindHTTP, URL: ts.URL}
	s, err := NewConnector(Options{}).Connect(t.Context(), srv, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Tools(t.Context()); err != nil {
		t.Fatal(err)
	}
	if open.Load() == 0 {
		t.Fatal("no connection to the server; the test does not test anything")
	}
	if err := s.Close(t.Context()); err != nil {
		t.Logf("Close() = %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for open.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := open.Load(); n > 0 {
		t.Errorf("%d connections still open 3 s after Close()", n)
	}
}

// A child that ignores SIGTERM and never answers the handshake must not
// block Connect for the three grace steps of a normal stop: after a failed
// handshake the whole cleanup gets one grace period.
func TestFailedHandshakeBoundsCleanupOfHungChild(t *testing.T) {
	srv := &config.Server{Name: "hung", Kind: config.KindStdio, Command: "sh", Args: []string{"-c", `trap "" TERM; sleep 30`}}
	const grace = 2 * time.Second
	start := time.Now()
	_, err := NewConnector(Options{Lookup: testLookup, Grace: grace}).Connect(t.Context(), srv, 200*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Connect(hung) error = %v, want DeadlineExceeded", err)
	}
	if d := time.Since(start); d > grace+time.Second {
		t.Errorf("Connect(hung) took %v, want at most handshake + grace (%v)", d, grace+200*time.Millisecond)
	}
}

// A cancelled caller (shutdown) must not wait for the grace period of a child
// that never completed its handshake: the process group is killed at once.
func TestCancelledHandshakeKillsHungChildImmediately(t *testing.T) {
	srv := &config.Server{Name: "hung", Kind: config.KindStdio, Command: "sh", Args: []string{"-c", `trap "" TERM; sleep 30`}}
	const grace = 5 * time.Second
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(200*time.Millisecond, cancel)
	defer cancel()
	start := time.Now()
	_, err := NewConnector(Options{Lookup: testLookup, Grace: grace}).Connect(ctx, srv, time.Minute)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Connect(cancelled) error = %v, want Canceled", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("Connect(cancelled) took %v, want a prompt return (grace is %v)", d, grace)
	}
}

func TestStdioChildCannotReadParentEnviron(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read it regardless")
	}
	s := connect(t.Context(), t, stdioServer(nil), Options{})
	res, err := s.Call(t.Context(), "read_parent_environ", nil, time.Minute)
	if err != nil {
		t.Fatalf("Call(read_parent_environ) error = %v", err)
	}
	if got := resultText(t, res); !strings.HasPrefix(got, "BLOCKED") {
		t.Errorf("child under MCPortal's UID reads the parent's environment: %s", got)
	}
}
