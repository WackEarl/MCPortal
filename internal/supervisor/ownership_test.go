package supervisor

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/dockerctl"
	"github.com/WackEarl/mcportal/internal/testutil/fakedocker"
	"github.com/WackEarl/mcportal/internal/upstream"
)

const (
	boxImage = "example/server@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	boxCfg   = `{"mcpServers": {"box": {"type": "docker", "image": "` + boxImage + `"}}}`
)

// newSandboxHarness runs the docker server "box" against a fake Docker API.
// Its containers need a moment to exit after their stdin was closed, and
// another one to be removed, so that the teardown of a session overlaps with
// what comes next.
func newSandboxHarness(t *testing.T) (*harness, *fakedocker.Server) {
	t.Helper()
	d := fakedocker.New(t)
	d.AddImage(boxImage)
	d.RemoveDelay = 50 * time.Millisecond
	d.Program = func(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) {
		fakedocker.MCPProgram(ctx, stdin, stdout, stderr)
		select {
		case <-ctx.Done():
		case <-time.After(50 * time.Millisecond):
		}
	}
	h := newHarness(t, boxCfg, func(o *Options) {
		o.Connector = Upstream(upstream.NewConnector(upstream.Options{Sandbox: dockerctl.New(d.URL, nil), Grace: 2 * time.Second}))
	})
	return h, d
}

// asyncCall is a call in the background.
type asyncCall struct {
	res *mcp.CallToolResult
	err error
}

func (h *harness) goCall(server, tool string, args any) <-chan asyncCall {
	out := make(chan asyncCall, 1)
	go func() {
		res, err := h.sv.Call(h.t.Context(), server, tool, args)
		out <- asyncCall{res, err}
	}()
	return out
}

func wantText(t *testing.T, what string, c asyncCall, want string) {
	t.Helper()
	if c.err != nil {
		t.Fatalf("%s: error = %v", what, c.err)
	}
	if got := c.res.Content[0].(*mcp.TextContent).Text; got != want {
		t.Fatalf("%s = %q, want %q", what, got, want)
	}
}

// A call right after the sandbox was put to sleep works, whatever the
// teardown of the old container is doing at that moment.
func TestSandboxSleepThenCall(t *testing.T) {
	h, d := newSandboxHarness(t)
	delays := []int{0, 20, 50, 70, 100, 200, 500}
	for i, ms := range delays {
		wantText(t, "call before the sleep", <-h.goCall("box", "echo", map[string]any{"text": "a"}), "a")
		if err := h.sv.Sleep(t.Context(), "box"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Duration(ms) * time.Millisecond)
		// Long enough for a late remove to hit the container it runs in.
		if c := <-h.goCall("box", "slow", map[string]any{"ms": 100}); c.err != nil {
			t.Fatalf("call %d ms after the sleep: error = %v", ms, c.err)
		}
		if n := len(d.Removed()); n != i+1 {
			t.Fatalf("removed containers after round %d = %d, want one per sleep", i, n)
		}
	}
}

// A call that runs while the sandbox is put to sleep gets its result; the
// next call waits for it and then gets a container of its own.
func TestSandboxSleepThenCallWhileACallRuns(t *testing.T) {
	h, d := newSandboxHarness(t)
	if err := h.sv.Wake(t.Context(), "box"); err != nil {
		t.Fatal(err)
	}
	old := h.goCall("box", "slow", map[string]any{"ms": 300})
	time.Sleep(50 * time.Millisecond) // the call has reached the server
	if err := h.sv.Sleep(t.Context(), "box"); err != nil {
		t.Fatal(err)
	}
	next := h.goCall("box", "echo", map[string]any{"text": "new"})
	wantText(t, "the call that was running", <-old, "done")
	wantText(t, "the call after the sleep", <-next, "new")
	if got := d.Removed(); len(got) != 1 {
		t.Errorf("removed = %+v, want only the container of the old session", got)
	}
}

// sleepWhileClosing brings the docker server "box" up on fake connections and
// puts it to sleep; closing the session blocks until the result is closed.
func sleepWhileClosing(t *testing.T, h *harness) chan struct{} {
	t.Helper()
	gate := make(chan struct{})
	h.conn.setConnect(func(context.Context, *config.Server) (*fakeConn, error) {
		c := newFakeConn()
		c.closeGate = gate
		return c, nil
	})
	if err := h.sv.Wake(t.Context(), "box"); err != nil {
		t.Fatal(err)
	}
	h.conn.setConnect(nil)
	if err := h.sv.Sleep(t.Context(), "box"); err != nil {
		t.Fatal(err)
	}
	return gate
}

// waitForStart waits until a start waits for the previous session.
func waitForStart(t *testing.T, h *harness) {
	t.Helper()
	h.waitStatus("box", StatusStarting)
	if !h.clock.WaitForTimers(1, 5*time.Second) {
		t.Fatal("the start budget is not armed")
	}
	if n := h.conn.count.Load(); n != 1 {
		t.Fatalf("connects while the old session closes = %d, want 1", n)
	}
}

func TestSandboxStartWaitCountsForTheBudget(t *testing.T) {
	handshakes := make(chan time.Duration, 4)
	h := newHarness(t, boxCfg, func(o *Options) {
		inner := o.Connector
		o.Connector = ConnectFunc(func(ctx context.Context, srv *config.Server, d time.Duration) (Conn, error) {
			handshakes <- d
			return inner.Connect(ctx, srv, d)
		})
	})
	gate := sleepWhileClosing(t, h)
	if d := <-handshakes; d != 120*time.Second {
		t.Errorf("budget of the first start = %v, want 2m0s", d)
	}

	// The wait uses up the budget: wake_timeout, and nothing was started.
	errc := make(chan error, 1)
	go func() { errc <- h.sv.Wake(t.Context(), "box") }()
	waitForStart(t, h)
	h.clock.Advance(120 * time.Second)
	if err := <-errc; !errors.Is(err, ErrWakeTimeout) {
		t.Fatalf("Wake() error = %v, want ErrWakeTimeout", err)
	}

	// The next one gets through, with what is left.
	go func() { errc <- h.sv.Wake(t.Context(), "box") }()
	waitForStart(t, h)
	h.clock.Advance(20 * time.Second)
	close(gate)
	if err := <-errc; err != nil {
		t.Fatalf("Wake() error = %v", err)
	}
	if d := <-handshakes; d != 100*time.Second {
		t.Errorf("budget after a wait of 20 s = %v, want 1m40s", d)
	}
}

func TestSandboxStartWaitIsAborted(t *testing.T) {
	t.Run("sleep", func(t *testing.T) {
		h := newHarness(t, boxCfg)
		gate := sleepWhileClosing(t, h)
		defer close(gate)
		call := h.goCall("box", "echo", nil)
		waitForStart(t, h)
		if err := h.sv.Sleep(t.Context(), "box"); err != nil {
			t.Fatal(err)
		}
		if c := <-call; !errors.Is(c.err, ErrServerDown) {
			t.Errorf("Call() error = %v, want ErrServerDown", c.err)
		}
		if got := h.status("box"); got != StatusSleeping {
			t.Errorf("status = %q, want sleeping", got)
		}
	})
	t.Run("reload", func(t *testing.T) {
		h := newHarness(t, boxCfg)
		gate := sleepWhileClosing(t, h)
		call := h.goCall("box", "echo", nil)
		waitForStart(t, h)
		starts := make(chan string, 4)
		h.conn.setConnect(func(_ context.Context, srv *config.Server) (*fakeConn, error) {
			starts <- strings.Join(srv.Args, " ")
			return newFakeConn(), nil
		})
		next := strings.Replace(boxCfg, `"type"`, `"args": ["new"], "type"`, 1)
		if _, err := h.sv.Reload(t.Context(), parseConfig(t, next)); err != nil {
			t.Fatal(err)
		}
		// Reload returns when the actor has taken the command; the next one is
		// taken after it was handled.
		if err := h.sv.Prewarm(t.Context(), "box"); err != nil {
			t.Fatal(err)
		}
		close(gate)
		wantText(t, "the waiting call", <-call, "echo")
		if got := <-starts; got != "new" || len(starts) != 0 {
			t.Errorf("started with args %q and %d more starts, want one start with the new config", got, len(starts))
		}
	})
	t.Run("shutdown", func(t *testing.T) {
		h := newHarness(t, boxCfg)
		gate := sleepWhileClosing(t, h)
		call := h.goCall("box", "echo", nil)
		waitForStart(t, h)
		h.stop()
		if c := <-call; !errors.Is(c.err, ErrStopped) {
			t.Errorf("Call() error = %v, want ErrStopped", c.err)
		}
		close(gate)
		h.shutdown()
		if n := h.conn.count.Load(); n != 1 {
			t.Errorf("connects = %d, want 1", n)
		}
	})
}

// A start that was cancelled by sleep may still be cleaning up its container:
// the next start waits for it as for a session.
func TestSandboxStartWaitsForACancelledStart(t *testing.T) {
	h := newHarness(t, boxCfg)
	connecting, release := make(chan struct{}, 1), make(chan struct{})
	h.conn.setConnect(func(ctx context.Context, _ *config.Server) (*fakeConn, error) {
		connecting <- struct{}{}
		<-release
		return nil, ctx.Err()
	})
	first := h.goCall("box", "echo", nil)
	<-connecting
	if err := h.sv.Sleep(t.Context(), "box"); err != nil {
		t.Fatal(err)
	}
	<-first
	h.conn.setConnect(nil)
	next := h.goCall("box", "echo", nil)
	waitForStart(t, h)
	time.Sleep(20 * time.Millisecond)
	if n := h.conn.count.Load(); n != 1 {
		t.Errorf("connects while the cancelled start cleans up = %d, want 1", n)
	}
	close(release)
	wantText(t, "the next call", <-next, "echo")
}

// drainingWake wakes the server "w", starts a call that runs until finish is
// called and puts the server to sleep: its first session is draining.
func drainingWake(t *testing.T, h *harness) (old <-chan asyncCall, finish func()) {
	t.Helper()
	gate, running := make(chan struct{}), make(chan struct{})
	h.conn.setConnect(func(context.Context, *config.Server) (*fakeConn, error) {
		c := newFakeConn()
		c.call = func(context.Context, string) (*mcp.CallToolResult, error) {
			close(running)
			<-gate
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "old result"}}}, nil
		}
		return c, nil
	})
	old = h.goCall("w", "echo", nil)
	<-running
	h.conn.setConnect(nil)
	if err := h.sv.Sleep(t.Context(), "w"); err != nil {
		t.Fatal(err)
	}
	return old, func() { close(gate) }
}

func (h *harness) mustSleep(server string) {
	h.t.Helper()
	if err := h.sv.Sleep(h.t.Context(), server); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) mustWake(server string) {
	h.t.Helper()
	if err := h.sv.Wake(h.t.Context(), server); err != nil {
		h.t.Fatalf("Wake(%s) error = %v", server, err)
	}
}

// staysLog fails if the container operations change within a moment.
func (f *fakeContainers) staysLog(t *testing.T, want string) {
	t.Helper()
	f.waitLog(t, want)
	time.Sleep(20 * time.Millisecond)
	if got := f.log(); got != want {
		t.Fatalf("container operations = %q, want still %q", got, want)
	}
}

const adopted = "start db, start app, adopt db, adopt app"

func TestWakeDuringDrain(t *testing.T) {
	t.Run("old session ends first", func(t *testing.T) {
		fc := newFakeContainers()
		h := newWakeHarness(t, fc, wakeCfg)
		old, finish := drainingWake(t, h)
		first := h.conn.last(t)
		h.mustWake("w") // does not wait for the running call
		finish()
		wantText(t, "the call that was running", <-old, "old result")
		eventually(t, "the old session to close", first.closed.Load)
		fc.staysLog(t, adopted)
		wantText(t, "a call on the new session", <-h.goCall("w", "echo", nil), "echo")
		h.mustSleep("w")
		fc.staysLog(t, adopted+", stop app, stop db")
		// Nothing is left behind: the next wake starts them again.
		h.mustWake("w")
		h.mustSleep("w")
		fc.staysLog(t, adopted+", stop app, stop db, start db, start app, stop app, stop db")
	})
	t.Run("new session ends first", func(t *testing.T) {
		fc := newFakeContainers()
		h := newWakeHarness(t, fc, wakeCfg)
		old, finish := drainingWake(t, h)
		h.mustWake("w")
		h.mustSleep("w")
		eventually(t, "the new session to close", h.conn.last(t).closed.Load)
		fc.staysLog(t, adopted)
		finish()
		wantText(t, "the call that was running", <-old, "old result")
		fc.staysLog(t, adopted+", stop app, stop db")
	})
	t.Run("new wake fails first", func(t *testing.T) {
		fc := newFakeContainers()
		h := newWakeHarness(t, fc, wakeCfg)
		old, finish := drainingWake(t, h)
		fc.mu.Lock()
		fc.startErr["app"] = errBoom
		fc.mu.Unlock()
		if err := h.sv.Wake(t.Context(), "w"); !errors.Is(err, ErrServerDown) {
			t.Fatalf("Wake() error = %v, want ErrServerDown", err)
		}
		const failed = "start db, start app, adopt db, start-failed app"
		fc.staysLog(t, failed)
		finish()
		wantText(t, "the call that was running", <-old, "old result")
		fc.staysLog(t, failed+", stop app, stop db")
	})
	t.Run("new wake fails last", func(t *testing.T) {
		fc := newFakeContainers()
		h := newWakeHarness(t, fc, wakeCfg)
		old, finish := drainingWake(t, h)
		first := h.conn.last(t)
		connecting, fail := make(chan struct{}, 1), make(chan struct{})
		h.conn.setConnect(func(ctx context.Context, _ *config.Server) (*fakeConn, error) {
			connecting <- struct{}{}
			<-fail
			return nil, ctx.Err()
		})
		call := h.goCall("w", "echo", nil)
		<-connecting
		finish()
		wantText(t, "the call that was running", <-old, "old result")
		eventually(t, "the old session to close", first.closed.Load)
		fc.staysLog(t, adopted)
		// The waking session started nothing itself, but is the last user.
		h.mustSleep("w")
		close(fail)
		if c := <-call; !errors.Is(c.err, ErrServerDown) {
			t.Errorf("Call() error = %v, want ErrServerDown", c.err)
		}
		fc.staysLog(t, adopted+", stop app, stop db")
	})
	t.Run("changed container list", func(t *testing.T) {
		fc := newFakeContainers()
		h := newWakeHarness(t, fc, wakeCfg)
		old, finish := drainingWake(t, h)
		next := strings.Replace(wakeCfg, `["db", "app"]`, `["app", "extra"]`, 1)
		if _, err := h.sv.Reload(t.Context(), parseConfig(t, next)); err != nil {
			t.Fatal(err)
		}
		h.mustWake("w")
		finish()
		wantText(t, "the call that was running", <-old, "old result")
		const ops = "start db, start app, adopt app, start extra, stop db"
		fc.staysLog(t, ops)
		h.mustSleep("w")
		fc.staysLog(t, ops+", stop extra, stop app")
	})
	t.Run("container moves to another server", func(t *testing.T) {
		fc := newFakeContainers()
		h := newWakeHarness(t, fc, wakeCfg)
		old, finish := drainingWake(t, h)
		const next = `{"mcpServers": {
			"w": {"url": "http://browser.test/mcp", "wake": {"containers": ["app"]}},
			"z": {"url": "http://other.test/mcp", "wake": {"containers": ["db"]}}}}`
		if _, err := h.sv.Reload(t.Context(), parseConfig(t, next)); err != nil {
			t.Fatal(err)
		}
		h.mustWake("z")
		finish()
		wantText(t, "the call that was running", <-old, "old result")
		const ops = "start db, start app, adopt db, stop app"
		fc.staysLog(t, ops)
		h.mustSleep("z")
		fc.staysLog(t, ops+", stop db")
	})
	t.Run("foreign container", func(t *testing.T) {
		fc := newFakeContainers("db")
		h := newWakeHarness(t, fc, wakeCfg)
		old, finish := drainingWake(t, h)
		h.mustWake("w")
		finish()
		wantText(t, "the call that was running", <-old, "old result")
		h.mustSleep("w")
		fc.staysLog(t, "adopt db, start app, adopt db, adopt app, stop app")
	})
	t.Run("shutdown", func(t *testing.T) {
		fc := newFakeContainers()
		h := newWakeHarness(t, fc, wakeCfg)
		old, finish := drainingWake(t, h)
		h.mustWake("w")
		h.shutdown()
		finish()
		<-old
		fc.staysLog(t, adopted+", stop app, stop db")
	})
}

// The containers stay up until every session is closed, not only until the
// last one starts to close.
func TestWakeDuringDrainStopsAfterEveryClose(t *testing.T) {
	fc := newFakeContainers()
	h := newWakeHarness(t, fc, wakeCfg)
	old, finish := drainingWake(t, h)
	gate := make(chan struct{})
	first := h.conn.last(t)
	first.closeGate = gate
	h.mustWake("w")
	finish()
	wantText(t, "the call that was running", <-old, "old result")
	eventually(t, "the old session to start closing", first.closing.Load)
	second := h.conn.last(t)
	h.mustSleep("w")
	eventually(t, "the new session to close", second.closed.Load)
	fc.staysLog(t, adopted)
	close(gate)
	fc.staysLog(t, adopted+", stop app, stop db")
}

// A wake that was cancelled by sleep may still be starting containers when
// the next one begins; its end does not stop them under the new session.
func TestWakeDuringDrainOfACancelledWake(t *testing.T) {
	fc := newFakeContainers()
	h := newWakeHarness(t, fc, wakeCfg)
	connecting, release := make(chan struct{}, 1), make(chan struct{})
	h.conn.setConnect(func(ctx context.Context, _ *config.Server) (*fakeConn, error) {
		connecting <- struct{}{}
		<-release
		return nil, ctx.Err()
	})
	call := h.goCall("w", "echo", nil)
	<-connecting
	h.mustSleep("w")
	if c := <-call; !errors.Is(c.err, ErrServerDown) {
		t.Fatalf("Call() error = %v, want ErrServerDown", c.err)
	}
	h.conn.setConnect(nil)
	h.mustWake("w")
	close(release)
	fc.staysLog(t, adopted)
	h.mustSleep("w")
	fc.staysLog(t, adopted+", stop app, stop db")
}
