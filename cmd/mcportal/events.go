package main

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/WackEarl/mcportal/internal/events"
	"github.com/WackEarl/mcportal/internal/metrics"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/supervisor"
)

// eventsCloseTimeout is how long queued events get at most to be delivered when
// MCPortal stops; it is less when the rest of the shutdown took its time.
const eventsCloseTimeout = 5 * time.Second

// portalEvents connects the signed events to what MCPortal does: server
// status changes from the supervisor and grant changes from the store. All
// callbacks are non-blocking, so they can run on the hot path.
type portalEvents struct {
	d *events.Dispatcher

	mu   sync.Mutex
	down map[string]bool // servers that went down and have not been up since

	results atomic.Pointer[metrics.Counter]

	// before holds the results reported before attach, which are counted
	// once the counter exists. pendingMu orders them against attach.
	pendingMu sync.Mutex
	pending   map[[2]string]uint64
	attached  bool
}

func newPortalEvents(ctx context.Context, log *slog.Logger, version string) *portalEvents {
	p := &portalEvents{down: map[string]bool{}, pending: map[[2]string]uint64{}}
	p.d = events.New(context.WithoutCancel(ctx), events.Options{Logger: log, Version: version, OnResult: p.onResult})
	return p
}

// setReceivers replaces the receivers (at start and on every reload).
func (p *portalEvents) setReceivers(rs []events.Receiver) { p.d.SetReceivers(rs) }

// close stops delivering; queued events get timeout.
func (p *portalEvents) close(ctx context.Context, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	p.d.Close(ctx)
}

// attach counts the deliveries in reg, including those that finished before:
// the supervisor and the unlock service start before the metrics exist, so a
// server can go down and its event be delivered before attach.
func (p *portalEvents) attach(reg *metrics.Registry) {
	c := reg.NewCounter("mcportal_event_deliveries_total",
		"Signed events by receiver name and final outcome (delivered, failed after all retries, or dropped).",
		"receiver", "outcome")
	p.pendingMu.Lock()
	defer p.pendingMu.Unlock()
	for k, n := range p.pending {
		for range n {
			c.Inc(k[0], k[1])
		}
	}
	p.pending = nil
	p.attached = true
	p.results.Store(c)
}

func (p *portalEvents) onResult(receiver, outcome string) {
	if c := p.results.Load(); c != nil {
		c.Inc(receiver, outcome)
		return
	}
	p.pendingMu.Lock()
	defer p.pendingMu.Unlock()
	// attach may have stored the counter while this call waited for the lock.
	if c := p.results.Load(); c != nil {
		c.Inc(receiver, outcome)
		return
	}
	if !p.attached {
		if p.pending == nil {
			p.pending = map[[2]string]uint64{}
		}
		p.pending[[2]string{receiver, outcome}]++
	}
}

// onStatus is supervisor.Options.OnStatus. A server is "down" when it failed;
// it is "up" again only after it was down, so that an on-demand server that
// wakes up for a call does not look like a recovery.
func (p *portalEvents) onStatus(server string, from, to supervisor.Status) {
	var typ string
	p.mu.Lock()
	switch {
	case to == supervisor.StatusDown:
		p.down[server] = true
		typ = events.ServerDown
	case to == supervisor.StatusUp && p.down[server]:
		delete(p.down, server)
		typ = events.ServerUp
	}
	p.mu.Unlock()
	if typ != "" {
		p.d.Emit(typ, map[string]any{"server": server, "status": string(to), "previous": string(from)})
	}
}

// onGrant is store.GrantObserver. The payload never holds the argument hash.
func (p *portalEvents) onGrant(e store.GrantEvent) {
	data := map[string]any{"bot": e.Bot, "server": e.Server, "kind": e.Kind}
	switch {
	case len(e.Tools) > 0:
		data["tools"] = e.Tools
	case e.Tool != "":
		data["tool"] = e.Tool
	}
	var typ string
	switch e.Change {
	case store.GrantGranted:
		typ = events.UnlockGranted
		data["via"] = e.Via
		data["expires_at"] = e.ExpiresAt.UTC().Truncate(time.Second)
	case store.GrantExpired:
		typ = events.UnlockExpired
	case store.GrantRevoked:
		typ = events.UnlockRevoked
		data["revoked_by"] = e.Actor
	default:
		return
	}
	p.d.Emit(typ, data)
}

// receiverNames lists the names for the start log.
func receiverNames(rs []events.Receiver) string {
	names := make([]string, len(rs))
	for i, r := range rs {
		names[i] = r.Name
	}
	return strings.Join(names, ", ")
}
