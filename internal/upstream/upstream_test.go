package upstream

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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
	if !strings.Contains(s.Stderr(), "fake server starting") {
		t.Errorf("Stderr() = %q, want the child's stderr", s.Stderr())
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
	if s.Stderr() != "" {
		t.Error("Stderr() of an HTTP session is not empty")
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
