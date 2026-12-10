package supervisor

import (
	"context"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/config"
)

// A connection that finishes while the server shuts down must still be
// closed, also when its result arrives together with the end of the
// background work.
func TestShutdownWhileHTTPConnects(t *testing.T) {
	for i := range 30 {
		release := make(chan struct{})
		h := newHarness(t, `{"mcpServers": {"h": {"url": "http://u.test"}}}`)
		// Boot connects normally; the reconnect after a lost connection is
		// gated.
		h.waitStatus("h", StatusUp)
		h.conn.setConnect(func(context.Context, *config.Server) (*fakeConn, error) {
			<-release // ignores ctx like a slow handshake
			return newFakeConn(), nil
		})
		h.conn.last(t).crash()
		h.waitStatus("h", StatusDown)
		if !h.clock.WaitForTimers(1, 5*time.Second) {
			t.Fatal("backoff not armed")
		}
		h.clock.Advance(time.Second)
		eventually(t, "gated connect", func() bool { return h.conn.count.Load() == 2 })
		h.stop()
		time.Sleep(time.Millisecond)
		close(release)
		select {
		case <-h.done:
		case <-time.After(10 * time.Second):
			t.Fatal("Run did not return")
		}
		h.once.Do(func() {})
		c := h.conn.last(t)
		if !c.closed.Load() {
			t.Fatalf("iteration %d: connection that finished during shutdown was not closed", i)
		}
	}
}
