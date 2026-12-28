package supervisor

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/store"
)

const stdioCfg = `{"mcpServers": {"s": {"command": "x", "idleMinutes": 10, "description": "stdio"}}}`

func TestStdioIsOnDemand(t *testing.T) {
	h := newHarness(t, stdioCfg)
	if got := h.status("s"); got != StatusSleeping {
		t.Errorf("status before the first call = %q, want sleeping", got)
	}
	if n := h.conn.count.Load(); n != 0 {
		t.Errorf("connects before the first call = %d, want 0", n)
	}
	res, err := h.sv.Call(t.Context(), "s", "echo", nil)
	if err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	if tc := res.Content[0].(*mcp.TextContent); tc.Text != "echo" {
		t.Errorf("Call() = %q, want echo", tc.Text)
	}
	if got := h.status("s"); got != StatusUp {
		t.Errorf("status after the call = %q, want up", got)
	}
}

func TestParallelWakesConnectOnce(t *testing.T) {
	h := newHarness(t, stdioCfg)
	release := make(chan struct{})
	h.conn.setConnect(func(context.Context, *config.Server) (*fakeConn, error) {
		<-release
		return newFakeConn(), nil
	})
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for range 20 {
		wg.Go(func() {
			_, err := h.sv.Call(t.Context(), "s", "echo", nil)
			errs <- err
		})
	}
	eventually(t, "connect started", func() bool { return h.conn.count.Load() == 1 })
	h.waitStatus("s", StatusStarting)
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("Call() error = %v", err)
		}
	}
	if n := h.conn.count.Load(); n != 1 {
		t.Errorf("connects = %d, want 1", n)
	}
}

func TestIdleSleepAndCallsKeepAlive(t *testing.T) {
	h := newHarness(t, stdioCfg)
	if _, err := h.sv.Call(t.Context(), "s", "echo", nil); err != nil {
		t.Fatal(err)
	}
	conn := h.conn.last(t)
	h.clock.Advance(9 * time.Minute)
	if _, err := h.sv.Call(t.Context(), "s", "echo", nil); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(9 * time.Minute) // 18 min after start, 9 after the last call
	if got := h.status("s"); got != StatusUp {
		t.Fatalf("status 9 min after the last call = %q, want up", got)
	}
	// A running call keeps the server awake past the idle time.
	started, finish := make(chan struct{}), make(chan struct{})
	conn.call = nil
	h.conn.mu.Lock()
	conn.call = func(context.Context, string) (*mcp.CallToolResult, error) {
		close(started)
		<-finish
		return &mcp.CallToolResult{}, nil
	}
	h.conn.mu.Unlock()
	callDone := make(chan error, 1)
	go func() {
		_, err := h.sv.Call(t.Context(), "s", "echo", nil)
		callDone <- err
	}()
	<-started
	h.clock.Advance(11 * time.Minute)
	time.Sleep(20 * time.Millisecond)
	if got := h.status("s"); got != StatusUp {
		t.Errorf("status with a running call after the idle time = %q, want up", got)
	}
	close(finish)
	if err := <-callDone; err != nil {
		t.Fatal(err)
	}
	// The actor handles the release of the call after Call returned. A
	// no-op command round trip makes sure it re-armed the idle timer before
	// the clock moves on.
	if err := h.sv.Prewarm(t.Context(), "s"); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(10 * time.Minute)
	h.waitStatus("s", StatusSleeping)
	eventually(t, "session closed", conn.closed.Load)
}

func TestDefaultIdleFromOptions(t *testing.T) {
	h := newHarness(t, `{"mcpServers": {"s": {"command": "x"}}}`, func(o *Options) { o.DefaultIdle = 3 * time.Minute })
	if _, err := h.sv.Call(t.Context(), "s", "echo", nil); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(3 * time.Minute)
	h.waitStatus("s", StatusSleeping)
}

func TestStdioCrashIsNotRestartedInBackground(t *testing.T) {
	h := newHarness(t, stdioCfg)
	if _, err := h.sv.Call(t.Context(), "s", "echo", nil); err != nil {
		t.Fatal(err)
	}
	h.conn.last(t).crash()
	h.waitStatus("s", StatusDown)
	h.clock.Advance(time.Hour)
	time.Sleep(20 * time.Millisecond)
	if n := h.conn.count.Load(); n != 1 {
		t.Errorf("connects after a crash without calls = %d, want 1", n)
	}
	if _, err := h.sv.Call(t.Context(), "s", "echo", nil); err != nil {
		t.Errorf("Call() after a crash error = %v, want a fresh start", err)
	}
	if n := h.conn.count.Load(); n != 2 {
		t.Errorf("connects = %d, want 2", n)
	}
}

func TestStartFailureAndWakeTimeout(t *testing.T) {
	h := newHarness(t, stdioCfg)
	h.conn.setConnect(func(context.Context, *config.Server) (*fakeConn, error) { return nil, errBoom })
	if _, err := h.sv.Call(t.Context(), "s", "echo", nil); !errors.Is(err, ErrServerDown) {
		t.Errorf("Call() with a failing start error = %v, want ErrServerDown", err)
	}
	h.waitStatus("s", StatusDown)
	h.conn.setConnect(func(context.Context, *config.Server) (*fakeConn, error) { return nil, context.DeadlineExceeded })
	if err := h.sv.Wake(t.Context(), "s"); !errors.Is(err, ErrWakeTimeout) {
		t.Errorf("Wake() with a slow start error = %v, want ErrWakeTimeout", err)
	}
}

const httpCfg = `{"mcpServers": {"h": {"url": "http://upstream.test/mcp"}}}`

func TestHTTPConnectsAtBootAndPings(t *testing.T) {
	h := newHarness(t, httpCfg)
	h.waitStatus("h", StatusUp)
	conn := h.conn.last(t)
	if err := h.sv.Wake(t.Context(), "h"); !errors.Is(err, ErrAlwaysRunning) {
		t.Errorf("Wake(http) error = %v, want ErrAlwaysRunning", err)
	}
	failing := errBoom
	conn.pingErr.Store(&failing)
	// First failed ping: still up.
	if !h.clock.WaitForTimers(1, 5*time.Second) {
		t.Fatal("ping timer not armed")
	}
	h.clock.Advance(time.Minute)
	eventually(t, "second ping timer", func() bool { return h.clock.Waiters() >= 1 })
	if got := h.status("h"); got != StatusUp {
		t.Errorf("status after one failed ping = %q, want up", got)
	}
	h.clock.Advance(time.Minute)
	h.waitStatus("h", StatusDown)
	eventually(t, "old session closed", conn.closed.Load)
	// Background reconnect after the first backoff step (1 s).
	if !h.clock.WaitForTimers(1, 5*time.Second) {
		t.Fatal("backoff timer not armed")
	}
	h.clock.Advance(time.Second)
	h.waitStatus("h", StatusUp)
	if n := h.conn.count.Load(); n != 2 {
		t.Errorf("connects = %d, want 2", n)
	}
}

func TestHTTPBackoffDoublesAndCaps(t *testing.T) {
	h := newHarness(t, httpCfg)
	h.waitStatus("h", StatusUp)
	h.conn.setConnect(func(context.Context, *config.Server) (*fakeConn, error) { return nil, errBoom })
	h.conn.last(t).crash()
	h.waitStatus("h", StatusDown)
	want := []time.Duration{1, 2, 4, 8, 16, 30, 30}
	for i, d := range want {
		before := h.conn.count.Load()
		if !h.clock.WaitForTimers(1, 5*time.Second) {
			t.Fatalf("backoff step %d not armed", i)
		}
		h.clock.Advance(d*time.Second - time.Millisecond)
		time.Sleep(10 * time.Millisecond)
		if got := h.conn.count.Load(); got != before {
			t.Fatalf("step %d: reconnected before %v", i, d*time.Second)
		}
		h.clock.Advance(time.Millisecond)
		eventually(t, "reconnect attempt", func() bool { return h.conn.count.Load() == before+1 })
	}
}

func TestHTTPDownReconnectsImmediatelyOnCall(t *testing.T) {
	h := newHarness(t, httpCfg)
	h.waitStatus("h", StatusUp)
	h.conn.setConnect(func(context.Context, *config.Server) (*fakeConn, error) { return nil, errBoom })
	h.conn.last(t).crash()
	h.waitStatus("h", StatusDown)
	if !h.clock.WaitForTimers(1, 5*time.Second) {
		t.Fatal("backoff not armed")
	}
	h.conn.setConnect(nil)
	// No clock advance: the call must not wait for the backoff.
	if _, err := h.sv.Call(t.Context(), "h", "echo", nil); err != nil {
		t.Fatalf("Call() on a down server error = %v, want an immediate reconnect", err)
	}
	if got := h.status("h"); got != StatusUp {
		t.Errorf("status = %q, want up", got)
	}
}

func TestCallRetryOnlyForReadOnlyTools(t *testing.T) {
	h := newHarness(t, stdioCfg)
	var calls sync.Map
	h.conn.setConnect(func(context.Context, *config.Server) (*fakeConn, error) {
		c := newFakeConn()
		c.call = func(_ context.Context, name string) (*mcp.CallToolResult, error) {
			n, _ := calls.LoadOrStore(name, new(int))
			*n.(*int)++
			if *n.(*int) == 1 {
				return nil, transportErr()
			}
			return &mcp.CallToolResult{}, nil
		}
		return c, nil
	})
	if _, err := h.sv.Call(t.Context(), "s", "read", nil); err != nil {
		t.Errorf("Call(read-only tool) error = %v, want a successful retry", err)
	}
	if _, err := h.sv.Call(t.Context(), "s", "echo", nil); !errors.Is(err, ErrCallInterrupted) {
		t.Errorf("Call(non-read-only tool) error = %v, want ErrCallInterrupted", err)
	}
	if n, _ := calls.Load("echo"); *n.(*int) != 1 {
		t.Errorf("echo was sent %d times, want 1 (no blind retry)", *n.(*int))
	}
	h.waitStatus("s", StatusDown)
}

func TestCallErrorsPassThrough(t *testing.T) {
	h := newHarness(t, stdioCfg)
	h.conn.setConnect(func(context.Context, *config.Server) (*fakeConn, error) {
		c := newFakeConn()
		c.call = func(context.Context, string) (*mcp.CallToolResult, error) { return nil, errBoom }
		return c, nil
	})
	if _, err := h.sv.Call(t.Context(), "s", "echo", nil); !errors.Is(err, errBoom) {
		t.Errorf("Call() error = %v, want the upstream error", err)
	}
	if got := h.status("s"); got != StatusUp {
		t.Errorf("status after a non-transport error = %q, want up", got)
	}
	if _, err := h.sv.Call(t.Context(), "nope", "echo", nil); !errors.Is(err, ErrUnknownServer) {
		t.Errorf("Call(unknown server) error = %v, want ErrUnknownServer", err)
	}
}

func TestSleepDrainsRunningCalls(t *testing.T) {
	h := newHarness(t, stdioCfg)
	started, finish := make(chan struct{}), make(chan struct{})
	h.conn.setConnect(func(context.Context, *config.Server) (*fakeConn, error) {
		c := newFakeConn()
		c.call = func(ctx context.Context, _ string) (*mcp.CallToolResult, error) {
			close(started)
			select {
			case <-finish:
				return &mcp.CallToolResult{}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return c, nil
	})
	callDone := make(chan error, 1)
	go func() {
		_, err := h.sv.Call(t.Context(), "s", "echo", nil)
		callDone <- err
	}()
	<-started
	conn := h.conn.last(t)
	if err := h.sv.Sleep(t.Context(), "s"); err != nil {
		t.Fatal(err)
	}
	if got := h.status("s"); got != StatusSleeping {
		t.Errorf("status after Sleep = %q, want sleeping", got)
	}
	time.Sleep(20 * time.Millisecond)
	if conn.closed.Load() {
		t.Fatal("session closed while a call was running")
	}
	close(finish)
	if err := <-callDone; err != nil {
		t.Errorf("running call error = %v, want success", err)
	}
	eventually(t, "session closed after the call", conn.closed.Load)
}

func TestSleepForceClosesAfterDrainTimeout(t *testing.T) {
	h := newHarness(t, stdioCfg)
	started := make(chan struct{})
	h.conn.setConnect(func(context.Context, *config.Server) (*fakeConn, error) {
		c := newFakeConn()
		c.call = func(ctx context.Context, _ string) (*mcp.CallToolResult, error) {
			close(started)
			select {
			case <-c.done:
				return nil, transportErr()
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return c, nil
	})
	callDone := make(chan error, 1)
	go func() {
		_, err := h.sv.Call(t.Context(), "s", "echo", nil)
		callDone <- err
	}()
	<-started
	conn := h.conn.last(t)
	if err := h.sv.Sleep(t.Context(), "s"); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(30 * time.Second)
	eventually(t, "forced close", conn.closed.Load)
	if err := <-callDone; err == nil {
		t.Error("aborted call returned no error")
	}
}

func TestReload(t *testing.T) {
	h := newHarness(t, `{"mcpServers": {
		"a": {"command": "x", "args": ["1"]},
		"b": {"command": "x"},
		"c": {"command": "x"}
	}}`)
	for _, n := range []string{"a", "b", "c"} {
		if _, err := h.sv.Call(t.Context(), n, "echo", nil); err != nil {
			t.Fatal(err)
		}
	}
	h.conn.mu.Lock()
	connA, connB, connC := h.conn.conns[0], h.conn.conns[1], h.conn.conns[2]
	h.conn.mu.Unlock()
	changes, err := h.sv.Reload(t.Context(), parseConfig(t, `{"mcpServers": {
		"a": {"command": "x", "args": ["2"]},
		"b": {"command": "x", "description": "new"},
		"d": {"command": "x"},
		"e": {"command": "x", "unlock": {"bad": 1}}
	}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 5 {
		t.Errorf("Reload() changes = %+v, want 5", changes)
	}
	eventually(t, "restarted server closed", connA.closed.Load)
	// The connection is closed before the status changes: wait for it.
	eventually(t, "restarted stdio server to sleep", func() bool { return h.status("a") == StatusSleeping })
	if connB.closed.Load() || h.status("b") != StatusUp {
		t.Error("an in-place update restarted the server")
	}
	if info, _ := h.sv.Info("b"); info.Config.Description != "new" {
		t.Errorf("description after reload = %q, want new", info.Config.Description)
	}
	eventually(t, "removed server closed", connC.closed.Load)
	if _, err := h.sv.Info("c"); !errors.Is(err, ErrUnknownServer) {
		t.Errorf("Info(removed) error = %v, want ErrUnknownServer", err)
	}
	if got := h.status("d"); got != StatusSleeping {
		t.Errorf("status of added server = %q, want sleeping", got)
	}
	if got := h.status("e"); got != StatusConfigError {
		t.Errorf("status of broken server = %q, want config_error", got)
	}
	if _, err := h.sv.Call(t.Context(), "e", "echo", nil); !errors.Is(err, ErrConfig) {
		t.Errorf("Call(config_error) error = %v, want ErrConfig", err)
	}
	// Fix the broken server.
	if _, err := h.sv.Reload(t.Context(), parseConfig(t, `{"mcpServers": {"e": {"command": "x"}}}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.sv.Call(t.Context(), "e", "echo", nil); err != nil {
		t.Errorf("Call() after fixing the config error = %v", err)
	}
	if len(h.sv.List()) != 1 {
		t.Errorf("List() = %d servers, want 1", len(h.sv.List()))
	}
	if got := h.sv.Names(); !slices.Equal(got, []string{"e"}) {
		t.Errorf("Names() = %v, want [e]", got)
	}
}

func TestWakeCancelledByCaller(t *testing.T) {
	h := newHarness(t, stdioCfg)
	connectCtx := make(chan context.Context, 1)
	h.conn.setConnect(func(ctx context.Context, _ *config.Server) (*fakeConn, error) {
		connectCtx <- ctx
		<-ctx.Done()
		return nil, ctx.Err()
	})
	ctx, cancel := context.WithCancel(t.Context())
	errc := make(chan error, 1)
	go func() { errc <- h.sv.Wake(ctx, "s") }()
	cctx := <-connectCtx
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Wake() after cancel error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Wake() did not return after its ctx was cancelled")
	}
	// The start itself belongs to the server, not to the request.
	if cctx.Err() != nil {
		t.Error("cancelling the request cancelled the server start")
	}
	// Stopping the supervisor cancels it.
	h.shutdown()
	if cctx.Err() == nil {
		t.Error("supervisor shutdown did not cancel the start")
	}
}

func TestCallCancelledByCaller(t *testing.T) {
	h := newHarness(t, stdioCfg)
	h.conn.setConnect(func(context.Context, *config.Server) (*fakeConn, error) {
		c := newFakeConn()
		c.call = func(ctx context.Context, _ string) (*mcp.CallToolResult, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return c, nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	errc := make(chan error, 1)
	go func() {
		_, err := h.sv.Call(ctx, "s", "echo", nil)
		errc <- err
	}()
	h.waitStatus("s", StatusUp)
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Call() after cancel error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Call() did not return after its ctx was cancelled")
	}
	if got := h.status("s"); got != StatusUp {
		t.Errorf("status after a cancelled call = %q, want up", got)
	}
}

func TestShutdownClosesEverything(t *testing.T) {
	h := newHarness(t, `{"mcpServers": {"s": {"command": "x"}, "h": {"url": "http://u.test"}}}`)
	if _, err := h.sv.Call(t.Context(), "s", "echo", nil); err != nil {
		t.Fatal(err)
	}
	h.waitStatus("h", StatusUp)
	h.conn.mu.Lock()
	conns := append([]*fakeConn(nil), h.conn.conns...)
	h.conn.mu.Unlock()
	start := time.Now()
	h.shutdown()
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("shutdown took %v", d)
	}
	for i, c := range conns {
		if !c.closed.Load() {
			t.Errorf("connection %d not closed on shutdown", i)
		}
	}
	if _, err := h.sv.Call(t.Context(), "s", "echo", nil); !errors.Is(err, ErrStopped) {
		t.Errorf("Call() after shutdown error = %v, want ErrStopped", err)
	}
}

func TestSnapshotServesToolsWithoutWake(t *testing.T) {
	st, err := store.Open(t.Context(), t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	withStore := func(o *Options) { o.Store = st }
	h := newHarness(t, stdioCfg, withStore)
	tools, err := h.sv.Tools(t.Context(), "s") // no snapshot yet: wakes
	if err != nil || len(tools) != 2 {
		t.Fatalf("Tools() = %d tools, %v, want 2", len(tools), err)
	}
	h.shutdown()

	h2 := newHarness(t, stdioCfg, withStore)
	info, _ := h2.sv.Info("s")
	if !info.ToolsKnown || len(info.Tools) != 2 {
		t.Errorf("Info() after restart = known %v, %d tools, want the snapshot", info.ToolsKnown, len(info.Tools))
	}
	if _, err := h2.sv.Tools(t.Context(), "s"); err != nil {
		t.Fatal(err)
	}
	if n := h2.conn.count.Load(); n != 0 {
		t.Errorf("connects for a snapshot answer = %d, want 0", n)
	}
	if err := h2.sv.Prewarm(t.Context(), "s"); err != nil {
		t.Fatal(err)
	}
	h2.waitStatus("s", StatusUp)
	// A different start hash invalidates the snapshot.
	h3 := newHarness(t, `{"mcpServers": {"s": {"command": "y"}}}`, withStore)
	if info, _ := h3.sv.Info("s"); info.ToolsKnown {
		t.Error("snapshot used although the start parameters changed")
	}
}

// TestDefaultShutdownFitsBudget: serve gives running requests 5 s and
// has to exit within 8 s in total (docker stop sends SIGKILL after 10 s), so
// closing the sessions may take at most 2 s.
func TestDefaultShutdownFitsBudget(t *testing.T) {
	var o Options
	o.defaults()
	if o.ShutdownTimeout > 2*time.Second {
		t.Errorf("default ShutdownTimeout = %v, want at most 2s", o.ShutdownTimeout)
	}
}

func TestReady(t *testing.T) {
	sv := New(Options{Connector: &fakeConnector{}})
	if sv.Ready() {
		t.Error("Ready() = true before Run")
	}
	h := newHarness(t, stdioCfg)
	if !h.sv.Ready() {
		t.Error("Ready() = false after Run created the servers")
	}
}

type statusChange struct {
	server   string
	from, to Status
}

func TestOnStatusReportsEveryChangeInOrder(t *testing.T) {
	var mu sync.Mutex
	var got []statusChange
	h := newHarness(t, stdioCfg, func(o *Options) {
		o.OnStatus = func(server string, from, to Status) {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, statusChange{server, from, to})
		}
	})
	if _, err := h.sv.Call(t.Context(), "s", "echo", nil); err != nil {
		t.Fatal(err)
	}
	h.conn.last(t).crash()
	h.waitStatus("s", StatusDown)
	if _, err := h.sv.Call(t.Context(), "s", "echo", nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []statusChange{
		{"s", StatusSleeping, StatusStarting}, {"s", StatusStarting, StatusUp},
		{"s", StatusUp, StatusDown},
		{"s", StatusDown, StatusStarting}, {"s", StatusStarting, StatusUp},
	}
	if diff := cmp.Diff(want, got, cmp.AllowUnexported(statusChange{})); diff != "" {
		t.Errorf("status changes (-want +got):\n%s", diff)
	}
}

// A single call that an operator approved must not be sent a second time
// when the connection breaks after it was sent, not even for a tool that the
// upstream marks as read-only. Any other read-only call is repeated once.
func TestWithoutRetryIsHonouredForReadOnlyTools(t *testing.T) {
	tests := []struct {
		name      string
		ctx       func(context.Context) context.Context
		wantSent  int32
		wantError bool
	}{
		{name: "single call", ctx: WithoutRetry, wantSent: 1, wantError: true},
		{name: "any other call", ctx: func(c context.Context) context.Context { return c }, wantSent: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, `{"mcpServers": {"s": {"command": "x", "unlock": {"tools": ["read"]}}}}`)
			var sent atomic.Int32
			h.conn.setConnect(func(context.Context, *config.Server) (*fakeConn, error) {
				c := newFakeConn()
				c.call = func(context.Context, string) (*mcp.CallToolResult, error) {
					if sent.Add(1) == 1 {
						return nil, transportErr()
					}
					return &mcp.CallToolResult{}, nil
				}
				return c, nil
			})
			_, err := h.sv.Call(tt.ctx(t.Context()), "s", "read", nil)
			if gotErr := errors.Is(err, ErrCallInterrupted); gotErr != tt.wantError || (err != nil) != tt.wantError {
				t.Errorf("Call(read) error = %v, want ErrCallInterrupted: %v", err, tt.wantError)
			}
			if n := sent.Load(); n != tt.wantSent {
				t.Errorf("the call was sent %d times, want %d", n, tt.wantSent)
			}
		})
	}
}

// The lock (unlock.lockUnlessReadOnly) and the retry after a broken connection
// use the same rule for "read-only": a tool the server contradicts itself about,
// one that is listed twice with a differing claim, one without the claim and
// one that is not listed are not read-only. Only a tool whose every entry
// claims readOnlyHint (and not destructiveHint) is open and may be sent twice.
func TestLockAndRetryShareTheReadOnlyRule(t *testing.T) {
	yes := true
	tools := []*mcp.Tool{
		{Name: "read", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		{Name: "contradiction", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: &yes}},
		{Name: "twice", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		{Name: "twice"},
		{Name: "both", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		{Name: "both", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		{Name: "write", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false}},
		{Name: "plain"},
	}
	tests := []struct {
		tool     string
		readOnly bool
	}{
		{"read", true},
		{"contradiction", false},
		{"twice", false},
		{"both", true},
		{"write", false},
		{"plain", false},
	}
	for _, tc := range tests {
		t.Run(tc.tool, func(t *testing.T) {
			h := newHarness(t, `{"mcpServers": {"s": {"command": "x", "unlock": {"lockUnlessReadOnly": true}}}}`)
			h.conn.setTools(tools...)
			var sent atomic.Int32
			h.conn.setConnect(func(context.Context, *config.Server) (*fakeConn, error) {
				c := newFakeConn()
				c.call = func(context.Context, string) (*mcp.CallToolResult, error) {
					if sent.Add(1) == 1 {
						return nil, transportErr()
					}
					return &mcp.CallToolResult{}, nil
				}
				return c, nil
			})
			_, err := h.sv.Call(t.Context(), "s", tc.tool, nil)
			info, infoErr := h.sv.Info("s")
			if infoErr != nil {
				t.Fatal(infoErr)
			}
			if locked := info.Locked(tc.tool); locked == tc.readOnly {
				t.Errorf("Locked(%q) = %v, want %v", tc.tool, locked, !tc.readOnly)
			}
			wantSent, wantErr := int32(1), true
			if tc.readOnly {
				wantSent, wantErr = 2, false
			}
			if n := sent.Load(); n != wantSent {
				t.Errorf("the call of %q was sent %d times, want %d", tc.tool, n, wantSent)
			}
			if gotErr := errors.Is(err, ErrCallInterrupted); gotErr != wantErr || (err != nil) != wantErr {
				t.Errorf("Call(%q) error = %v, want ErrCallInterrupted: %v", tc.tool, err, wantErr)
			}
		})
	}
}

// Info shows the new config as soon as Reload has returned, so that a reload
// that tightens a rule holds for the very next call. The actor takes the
// command over a channel without a buffer, so a config published only by the
// actor is visible a moment later. This test cannot tell who publishes it, as
// long as it is there before Reload returns; see
// TestReloadPublishesTheConfigBeforeTheActorTakesTheCommand for the order.
func TestReloadPublishesTheConfigBeforeItReturns(t *testing.T) {
	h := newHarness(t, `{"mcpServers": {"s": {"command": "x", "description": "0"}}}`)
	for i := 1; i <= 300; i++ {
		want := strconv.Itoa(i)
		cfg := parseConfig(t, `{"mcpServers": {"s": {"command": "x", "description": "`+want+`"}}}`)
		if _, err := h.sv.Reload(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
		info, err := h.sv.Info("s")
		if err != nil {
			t.Fatal(err)
		}
		if info.Config.Description != want {
			t.Fatalf("Info().Config.Description right after reload %d = %q, want %q", i, info.Config.Description, want)
		}
	}
}

// Apply publishes the config (setConfig) before it sends the command to the
// actor, not after: a reload that is waiting for a busy actor must not leave
// the old config in force. The actor is held in its OnStatus hook, so the
// command cannot be taken and Reload cannot return; the new config has to be
// visible all the same. Without the order (setConfig behind send, or only the
// actor publishing) Info shows the old description until the actor is free.
func TestReloadPublishesTheConfigBeforeTheActorTakesTheCommand(t *testing.T) {
	var armed atomic.Bool
	entered, release := make(chan struct{}), make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	free := func() { releaseOnce.Do(func() { close(release) }) }
	h := newHarness(t, `{"mcpServers": {"s": {"command": "x", "description": "old"}}}`, func(o *Options) {
		o.OnStatus = func(_ string, _, to Status) {
			if armed.Load() && to == StatusStarting {
				enteredOnce.Do(func() { close(entered) })
				<-release
			}
		}
	})
	t.Cleanup(free) // before the harness shuts down: the actor must be free to end

	armed.Store(true)
	if err := h.sv.Prewarm(t.Context(), "s"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the actor did not reach its status hook")
	}

	reloaded := make(chan error, 1)
	go func() {
		_, err := h.sv.Reload(t.Context(), parseConfig(t, `{"mcpServers": {"s": {"command": "x", "description": "new"}}}`))
		reloaded <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		info, err := h.sv.Info("s")
		if err != nil {
			t.Fatal(err)
		}
		if info.Config.Description == "new" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Info().Config.Description = %q while the actor is busy, want the new config at once", info.Config.Description)
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case err := <-reloaded:
		t.Fatalf("Reload returned (%v) while the actor was held: the test does not hold the command back", err)
	default:
	}
	free()
	if err := <-reloaded; err != nil {
		t.Fatalf("Reload() error = %v", err)
	}
}

// The function of WithBeforeSend runs after the server is ready and before
// the call is sent, every time: also before a read-only call is repeated.
func TestBeforeSendRunsBetweenStartAndEverySend(t *testing.T) {
	h := newHarness(t, stdioCfg)
	var started, sent, ran atomic.Int32
	h.conn.setConnect(func(context.Context, *config.Server) (*fakeConn, error) {
		started.Add(1)
		c := newFakeConn()
		c.call = func(context.Context, string) (*mcp.CallToolResult, error) {
			n := sent.Add(1)
			if ran.Load() != n {
				t.Errorf("attempt %d sent with the function run %d times, want once before each", n, ran.Load())
			}
			if n == 1 {
				return nil, transportErr()
			}
			return &mcp.CallToolResult{}, nil
		}
		return c, nil
	})
	ctx := WithBeforeSend(t.Context(), func(context.Context) error {
		if n := ran.Add(1); started.Load() != n {
			t.Errorf("function ran for the %d. time with %d starts, want the server started for each attempt", n, started.Load())
		}
		return nil
	})
	if _, err := h.sv.Call(ctx, "s", "read", nil); err != nil {
		t.Fatalf("Call(read) = %v", err)
	}
	if ran.Load() != 2 || sent.Load() != 2 {
		t.Errorf("function ran %d times, call sent %d times, want 2 and 2", ran.Load(), sent.Load())
	}
}

// A call that fails before it is sent never runs the function: that is what
// keeps a single-call approval for the next try.
func TestBeforeSendDoesNotRunWhenTheCallCannotBeSent(t *testing.T) {
	h := newHarness(t, stdioCfg)
	var ran atomic.Int32
	h.conn.setConnect(func(context.Context, *config.Server) (*fakeConn, error) {
		return nil, errors.New("does not start")
	})
	ctx := WithBeforeSend(t.Context(), func(context.Context) error { ran.Add(1); return nil })
	if _, err := h.sv.Call(ctx, "s", "echo", nil); err == nil {
		t.Fatal("Call() on a server that does not start succeeded")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := h.sv.Call(cancelled, "s", "echo", nil); err == nil {
		t.Fatal("Call() with a cancelled context succeeded")
	}
	if ran.Load() != 0 {
		t.Errorf("function ran %d times for calls that were never sent", ran.Load())
	}
}

// If the function fails the call is not sent, its error comes back unchanged
// and the server stays up and usable.
func TestBeforeSendFailureStopsTheCall(t *testing.T) {
	h := newHarness(t, stdioCfg)
	var sent atomic.Int32
	h.conn.setConnect(func(context.Context, *config.Server) (*fakeConn, error) {
		c := newFakeConn()
		c.call = func(context.Context, string) (*mcp.CallToolResult, error) {
			sent.Add(1)
			return &mcp.CallToolResult{}, nil
		}
		return c, nil
	})
	refused := errors.New("refused")
	ctx := WithBeforeSend(t.Context(), func(context.Context) error { return refused })
	if _, err := h.sv.Call(ctx, "s", "echo", nil); !errors.Is(err, refused) {
		t.Fatalf("Call() = %v, want the error of the function", err)
	}
	if sent.Load() != 0 {
		t.Error("the call was sent although the function refused it")
	}
	if _, err := h.sv.Call(t.Context(), "s", "echo", nil); err != nil {
		t.Errorf("Call() after a refused call = %v, want the server to work", err)
	}
	if sent.Load() != 1 {
		t.Errorf("sent = %d, want 1", sent.Load())
	}
}
