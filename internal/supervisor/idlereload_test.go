package supervisor

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func idleCfg(minutes int) string {
	return fmt.Sprintf(`{"mcpServers": {"s": {"command": "x", "idleMinutes": %d}}}`, minutes)
}

// reloadIdle sets idleMinutes and waits until the actor has handled it.
func (h *harness) reloadIdle(minutes int) {
	h.t.Helper()
	if _, err := h.sv.Reload(h.t.Context(), parseConfig(h.t, idleCfg(minutes))); err != nil {
		h.t.Fatal(err)
	}
	h.settle()
}

// settle returns once the actor has handled the commands before it. The value
// it sends is no command, so the actor does nothing with it.
func (h *harness) settle() {
	h.t.Helper()
	s, err := h.sv.lookup("s")
	if err != nil {
		h.t.Fatal(err)
	}
	if err := s.send(h.t.Context(), struct{}{}); err != nil {
		h.t.Fatal(err)
	}
}

// stillUp fails unless the server is up after the actor had time to react.
func (h *harness) stillUp(when string) {
	h.t.Helper()
	time.Sleep(20 * time.Millisecond)
	if got := h.status("s"); got != StatusUp {
		h.t.Fatalf("status %s = %q, want up", when, got)
	}
}

// A changed idleMinutes applies to the running idle timer, counted from the
// last call.
func TestIdleReload(t *testing.T) {
	start := func(t *testing.T, minutes int) *harness {
		t.Helper()
		h := newHarness(t, idleCfg(minutes))
		if _, err := h.sv.Call(t.Context(), "s", "echo", nil); err != nil {
			t.Fatal(err)
		}
		h.settle()
		return h
	}
	t.Run("shorter", func(t *testing.T) {
		h := start(t, 600)
		h.clock.Advance(2 * time.Minute)
		h.reloadIdle(5)
		h.clock.Advance(3*time.Minute - time.Second)
		h.stillUp("just before 5 minutes after the last call")
		h.clock.Advance(time.Second)
		h.waitStatus("s", StatusSleeping)
	})
	t.Run("already over", func(t *testing.T) {
		h := start(t, 600)
		h.clock.Advance(10 * time.Minute)
		h.reloadIdle(5)
		h.waitStatus("s", StatusSleeping)
	})
	t.Run("longer", func(t *testing.T) {
		h := start(t, 5)
		h.clock.Advance(4 * time.Minute)
		h.reloadIdle(60)
		h.clock.Advance(55 * time.Minute)
		h.stillUp("59 minutes after the last call")
		h.clock.Advance(time.Minute)
		h.waitStatus("s", StatusSleeping)
	})
	t.Run("asleep", func(t *testing.T) {
		h := newHarness(t, idleCfg(600))
		h.reloadIdle(5)
		if got := h.status("s"); got != StatusSleeping || h.conn.count.Load() != 0 {
			t.Errorf("status = %q after %d connects, want sleeping and none", got, h.conn.count.Load())
		}
	})
	t.Run("running call", func(t *testing.T) {
		h := start(t, 600)
		started, finish := make(chan struct{}), make(chan struct{})
		conn := h.conn.last(t)
		conn.call = func(context.Context, string) (*mcp.CallToolResult, error) {
			close(started)
			<-finish
			return &mcp.CallToolResult{}, nil
		}
		call := make(chan error, 1)
		go func() {
			_, err := h.sv.Call(t.Context(), "s", "echo", nil)
			call <- err
		}()
		<-started
		h.clock.Advance(10 * time.Minute)
		h.reloadIdle(5)
		h.stillUp("while a call runs")
		close(finish)
		if err := <-call; err != nil {
			t.Fatal(err)
		}
		h.settle()
		h.stillUp("right after the call")
		h.clock.Advance(5 * time.Minute)
		h.waitStatus("s", StatusSleeping)
	})
}
