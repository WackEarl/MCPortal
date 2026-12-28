package supervisor

import (
	"context"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/config"
)

// tools/list gets what is left of the start budget (120 s), not all of it
// again. An HTTP server keeps its connect budget for each.
func TestStartBudgetToolsGetTheRest(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg      string
		min, max time.Duration
	}{
		"stdio":  {`{"mcpServers": {"s": {"command": "x"}}}`, 15 * time.Second, 20 * time.Second},
		"docker": {`{"mcpServers": {"s": {"type": "docker", "image": "` + boxImage + `"}}}`, 15 * time.Second, 20 * time.Second},
		"http":   {`{"mcpServers": {"s": {"type": "http", "url": "http://x"}}}`, 5 * time.Second, 10 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			left := make(chan time.Duration, 1)
			var h *harness
			ready := make(chan struct{})
			conn := &fakeConnector{}
			conn.setConnect(func(context.Context, *config.Server) (*fakeConn, error) {
				<-ready
				h.clock.Advance(100 * time.Second) // the start itself
				c := newFakeConn()
				c.onTools = func(ctx context.Context) {
					deadline, ok := ctx.Deadline()
					if !ok {
						deadline = time.Now().Add(time.Hour)
					}
					left <- time.Until(deadline)
				}
				return c, nil
			})
			h = newHarness(t, tc.cfg, func(o *Options) { o.Connector = conn })
			close(ready)
			if name != "http" {
				if _, err := h.sv.Tools(t.Context(), "s"); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case got := <-left:
				if got <= tc.min || got > tc.max {
					t.Errorf("tools/list got %v, want more than %v and at most %v", got, tc.min, tc.max)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("tools/list was not asked")
			}
		})
	}
}

