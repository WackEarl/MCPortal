package supervisor

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
)

// repeatHarness has a server "s" whose first session holds a call of "read"
// until the session is closed. Later sessions answer at once.
type repeatHarness struct {
	*harness
	args    chan []string // of every start of the server
	repeats atomic.Int32  // calls of "read" in later sessions
	first   *fakeConn
	result  chan error // of the held call
}

func newRepeatHarness(t *testing.T, js string) *repeatHarness {
	t.Helper()
	h := &repeatHarness{harness: newHarness(t, js), args: make(chan []string, 8), result: make(chan error, 1)}
	var sessions atomic.Int32
	started := make(chan struct{})
	h.conn.setConnect(func(_ context.Context, srv *config.Server) (*fakeConn, error) {
		h.args <- srv.Args
		c := newFakeConn()
		first := sessions.Add(1) == 1
		c.call = func(ctx context.Context, name string) (*mcp.CallToolResult, error) {
			if !first {
				if name == "read" {
					h.repeats.Add(1)
				}
				return &mcp.CallToolResult{}, nil
			}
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
	go func() {
		_, err := h.sv.Call(t.Context(), "s", "read", nil)
		h.result <- err
	}()
	<-started
	h.first = h.conn.last(t)
	return h
}

// endDrain lets DrainTimeout pass and returns the result of the held call.
func (h *repeatHarness) endDrain() error {
	h.t.Helper()
	if h.first.closed.Load() {
		h.t.Fatal("the session was closed before DrainTimeout")
	}
	h.clock.Advance(30 * time.Second)
	select {
	case err := <-h.result:
		return err
	case <-time.After(10 * time.Second):
		h.t.Fatal("the call did not end after DrainTimeout")
		return nil
	}
}

func TestSleepDoesNotRepeatTheCallItEnded(t *testing.T) {
	sleeps := map[string]func(context.Context, *Supervisor) error{
		"sleep": func(ctx context.Context, sv *Supervisor) error { return sv.Sleep(ctx, "s") },
		"end of a grant": func(ctx context.Context, sv *Supervisor) error {
			return sv.SleepAfterUnlock(ctx, "s", []string{"bot"}, nil)
		},
	}
	for name, sleep := range sleeps {
		t.Run(name, func(t *testing.T) {
			h := newRepeatHarness(t, stdioCfg)
			if err := sleep(t.Context(), h.sv); err != nil {
				t.Fatal(err)
			}
			if err := h.endDrain(); !errors.Is(err, ErrCallInterrupted) {
				t.Errorf("Call(read) error = %v, want ErrCallInterrupted", err)
			}
			if got := h.status("s"); got != StatusSleeping {
				t.Errorf("status = %q, want sleeping", got)
			}
			if n := h.conn.count.Load(); n != 1 {
				t.Errorf("the server was started %d times, want 1", n)
			}
		})
	}
}

// Another call woke the server while the old session was still draining.
func TestSleepDoesNotRepeatInALaterSession(t *testing.T) {
	h := newRepeatHarness(t, stdioCfg)
	if err := h.sv.Sleep(t.Context(), "s"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.sv.Call(t.Context(), "s", "echo", nil); err != nil {
		t.Fatal(err)
	}
	second := h.conn.last(t)
	if err := h.endDrain(); !errors.Is(err, ErrCallInterrupted) {
		t.Errorf("Call(read) error = %v, want ErrCallInterrupted", err)
	}
	if n := h.repeats.Load(); n != 0 {
		t.Errorf("the call was repeated %d times in the new session, want 0", n)
	}
	if second == h.first || second.closing.Load() || h.status("s") != StatusUp {
		t.Errorf("the new session did not stay up: status %q", h.status("s"))
	}
	if n := h.conn.count.Load(); n != 2 {
		t.Errorf("the server was started %d times, want 2", n)
	}
}

func TestReloadRepeatsAReadOnlyCallWithTheNewConfig(t *testing.T) {
	h := newRepeatHarness(t, `{"mcpServers": {"s": {"command": "x", "args": ["old"]}}}`)
	if _, err := h.sv.Reload(t.Context(), parseConfig(t, `{"mcpServers": {"s": {"command": "x", "args": ["new"]}}}`)); err != nil {
		t.Fatal(err)
	}
	h.waitStatus("s", StatusSleeping) // the old session drains
	if err := h.endDrain(); err != nil {
		t.Errorf("Call(read) error = %v, want a successful repeat", err)
	}
	if n := h.repeats.Load(); n != 1 {
		t.Fatalf("the call was repeated %d times, want 1", n)
	}
	if old, repeated := <-h.args, <-h.args; !slices.Equal(old, []string{"old"}) || !slices.Equal(repeated, []string{"new"}) {
		t.Errorf("arguments of the starts = %v, %v, want old, new", old, repeated)
	}
}
