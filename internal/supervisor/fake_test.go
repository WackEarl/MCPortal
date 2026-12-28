package supervisor

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/upstream"
)

type fakeConn struct {
	done      chan struct{}
	closeOnce sync.Once
	closed    atomic.Bool
	closing   atomic.Bool   // Close was called
	closeGate chan struct{} // when set, Close blocks until it is closed
	pingErr   atomic.Pointer[error]
	call      func(ctx context.Context, name string) (*mcp.CallToolResult, error)
	tools     []*mcp.Tool // nil: fakeTools
	onTools   func(ctx context.Context)
}

func newFakeConn() *fakeConn { return &fakeConn{done: make(chan struct{})} }

var fakeTools = []*mcp.Tool{
	{Name: "echo"},
	{Name: "read", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
}

func (c *fakeConn) Tools(ctx context.Context) ([]*mcp.Tool, error) {
	if c.onTools != nil {
		c.onTools(ctx)
	}
	if c.tools != nil {
		return c.tools, nil
	}
	return fakeTools, nil
}

func (c *fakeConn) Call(ctx context.Context, name string, _ any, _ time.Duration) (*mcp.CallToolResult, error) {
	if c.call != nil {
		return c.call(ctx, name)
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: name}}}, nil
}

func (c *fakeConn) Ping(context.Context) error {
	if p := c.pingErr.Load(); p != nil {
		return *p
	}
	return nil
}

func (c *fakeConn) Done() <-chan struct{} { return c.done }

func (c *fakeConn) Close(context.Context) error {
	c.closing.Store(true)
	if c.closeGate != nil {
		<-c.closeGate
	}
	c.closeOnce.Do(func() { c.closed.Store(true); close(c.done) })
	return nil
}

// crash ends the session as if the child died.
func (c *fakeConn) crash() { c.closeOnce.Do(func() { close(c.done) }) }

// fakeConnector hands out connections; connect may be replaced per test.
type fakeConnector struct {
	mu      sync.Mutex
	count   atomic.Int32
	conns   []*fakeConn
	connect func(ctx context.Context, srv *config.Server) (*fakeConn, error)
	tools   []*mcp.Tool // what new connections list; nil: fakeTools
}

func (f *fakeConnector) Connect(ctx context.Context, srv *config.Server, _ time.Duration) (Conn, error) {
	f.count.Add(1)
	f.mu.Lock()
	hook := f.connect
	f.mu.Unlock()
	var c *fakeConn
	var err error
	if hook != nil {
		c, err = hook(ctx, srv)
	} else {
		c = newFakeConn()
	}
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	if c.tools == nil {
		c.tools = f.tools
	}
	f.conns = append(f.conns, c)
	f.mu.Unlock()
	return c, nil
}

func (f *fakeConnector) setConnect(h func(ctx context.Context, srv *config.Server) (*fakeConn, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connect = h
}

// setTools sets the tool list that later connections report.
func (f *fakeConnector) setTools(tools ...*mcp.Tool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tools = tools
}

func (f *fakeConnector) last(t *testing.T) *fakeConn {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.conns) == 0 {
		t.Fatal("no connection was made")
	}
	return f.conns[len(f.conns)-1]
}

type harness struct {
	t     *testing.T
	sv    *Supervisor
	conn  *fakeConnector
	clock *clock.Fake
	stop  context.CancelFunc
	done  chan error
	once  sync.Once
}

func parseConfig(t *testing.T, js string) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte(js), func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	return cfg
}

func newHarness(t *testing.T, js string, mod ...func(*Options)) *harness {
	t.Helper()
	h := &harness{t: t, conn: &fakeConnector{}, clock: clock.NewFake(time.Unix(1_700_000_000, 0)), done: make(chan error, 1)}
	opts := Options{Connector: h.conn, Clock: h.clock, Jitter: func(d time.Duration) time.Duration { return d }}
	for _, m := range mod {
		m(&opts)
	}
	h.sv = New(opts)
	ctx, cancel := context.WithCancel(t.Context())
	h.stop = cancel
	cfg := parseConfig(t, js)
	go func() { h.done <- h.sv.Run(ctx, cfg) }()
	if err := h.sv.WaitReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.shutdown)
	return h
}

func (h *harness) shutdown() {
	h.once.Do(func() {
		h.stop()
		select {
		case <-h.done:
		case <-time.After(20 * time.Second):
			h.t.Error("Run did not return after cancel")
		}
	})
}

func (h *harness) status(name string) Status {
	h.t.Helper()
	info, err := h.sv.Info(name)
	if err != nil {
		h.t.Fatalf("Info(%q) error = %v", name, err)
	}
	return info.Status
}

func (h *harness) waitStatus(name string, want Status) {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		got := h.status(name)
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("status of %q = %q, want %q", name, got, want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

var errBoom = errors.New("boom")

func transportErr() error { return fmt.Errorf("%w: %w", upstream.ErrTransport, errBoom) }
