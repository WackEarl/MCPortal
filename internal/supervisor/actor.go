package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/store"
)

// lease is one session together with the number of calls using it.
type lease struct {
	conn     Conn
	tools    []*mcp.Tool
	cancel   context.CancelFunc // ends the session context (stdio: the child)
	inflight int
	drain    clock.Timer // set while draining
}

type connectResult struct {
	gen    int
	conn   Conn
	tools  []*mcp.Tool
	cancel context.CancelFunc
	err    error
}

type pingResult struct {
	lease *lease
	err   error
}

type drainExpired struct{ lease *lease }

// actor holds the state of one server. All fields are owned by the actor
// goroutine (run); nothing else reads or writes them.
type actor struct {
	sv  *Supervisor
	s   *server
	log *slog.Logger
	cfg *config.Server

	status   Status
	current  *lease
	draining map[*lease]bool
	waiters  []chan acquireResult

	gen           int // incremented when a pending connect becomes stale
	connecting    bool
	connectCancel context.CancelFunc
	connResults   chan connectResult // capacity 1: one connect at a time
	pingResults   chan pingResult    // capacity 1: one ping at a time
	events        chan any           // timer callbacks
	pinging       bool

	idle, ping, backoff clock.Timer
	pingFailures        int
	attempt             int
	upSince             time.Time

	bg     sync.WaitGroup // connect, ping and close goroutines
	exited chan struct{}  // closed when run returns, ends timer callbacks
}

func newActor(sv *Supervisor, s *server) *actor {
	return &actor{
		sv:          sv,
		s:           s,
		log:         sv.opts.Logger.With("server", s.name),
		cfg:         s.cfg,
		status:      s.status,
		draining:    map[*lease]bool{},
		connResults: make(chan connectResult, 1),
		pingResults: make(chan pingResult, 1),
		events:      make(chan any),
		exited:      make(chan struct{}),
	}
}

func (a *actor) opts() *Options { return &a.sv.opts }

func (a *actor) setStatus(st Status) {
	if a.status != st {
		a.log.Info("status", "status", string(st))
	}
	a.status = st
	a.s.setStatus(st)
}

// run is the actor loop. ctx is the server's runtime context.
func (a *actor) run(ctx context.Context) {
	defer close(a.s.done)
	defer close(a.exited)
	if a.cfg.Error == "" && a.cfg.Kind == config.KindHTTP {
		a.setStatus(StatusStarting)
		a.startConnect(ctx)
	}
	for {
		var connDone <-chan struct{}
		if a.current != nil {
			connDone = a.current.conn.Done()
		}
		select {
		case <-ctx.Done():
			a.shutdown(ctx)
			return
		case cmd := <-a.s.cmds:
			a.handle(ctx, cmd)
		case r := <-a.connResults:
			a.connected(ctx, r)
		case r := <-a.pingResults:
			a.pinged(ctx, r)
		case ev := <-a.events:
			if e, ok := ev.(drainExpired); ok && a.draining[e.lease] {
				delete(a.draining, e.lease)
				a.closeLease(ctx, e.lease)
			}
		case <-connDone:
			a.log.Warn("connection lost")
			a.lost(ctx)
		case <-timerC(a.idle):
			a.idleFired(ctx)
		case <-timerC(a.ping):
			a.startPing(ctx)
		case <-timerC(a.backoff):
			a.backoff = nil
			if a.current == nil && !a.connecting {
				a.startConnect(ctx)
			}
		}
	}
}

func timerC(t clock.Timer) <-chan time.Time {
	if t == nil {
		return nil
	}
	return t.C()
}

func stopTimer(t *clock.Timer) {
	if *t != nil {
		(*t).Stop()
		*t = nil
	}
}

func (a *actor) handle(ctx context.Context, cmd any) {
	switch c := cmd.(type) {
	case acquireCmd:
		a.acquire(ctx, c.reply)
	case releaseCmd:
		a.release(ctx, c.lease, c.failed)
	case prewarmCmd:
		if a.cfg.Error == "" && a.current == nil && !a.connecting {
			a.setStatus(StatusStarting)
			a.startConnect(ctx)
		}
	case sleepCmd:
		a.sleep(ctx)
		c.reply <- nil
	case reloadCmd:
		a.reload(ctx, c.cfg, c.restart)
	}
}

func (a *actor) acquire(ctx context.Context, reply chan acquireResult) {
	if a.cfg.Error != "" {
		reply <- acquireResult{err: ErrConfig}
		return
	}
	if a.current != nil {
		a.current.inflight++
		a.resetIdle()
		reply <- acquireResult{lease: a.current, conn: a.current.conn, tools: a.current.tools}
		return
	}
	a.waiters = append(a.waiters, reply)
	if !a.connecting {
		// stdio: on-demand start. HTTP: reconnect immediately instead of
		// waiting for the background backoff.
		stopTimer(&a.backoff)
		if a.cfg.Kind == config.KindStdio || a.status != StatusDown {
			a.setStatus(StatusStarting)
		}
		a.startConnect(ctx)
	}
}

func (a *actor) release(ctx context.Context, l *lease, failed bool) {
	l.inflight--
	switch {
	case l == a.current:
		if failed {
			a.log.Warn("call failed on a broken connection")
			a.lost(ctx)
			return
		}
		a.resetIdle()
	case a.draining[l] && l.inflight <= 0:
		delete(a.draining, l)
		if l.drain != nil {
			l.drain.Stop()
		}
		a.closeLease(ctx, l)
	}
}

func (a *actor) idleDuration() time.Duration {
	if a.cfg.IdleMinutes > 0 {
		return time.Duration(a.cfg.IdleMinutes) * time.Minute
	}
	return a.opts().DefaultIdle
}

// resetIdle restarts the idle timer of a stdio server. Only real calls do
// this, pings do not.
func (a *actor) resetIdle() {
	if a.cfg.Kind != config.KindStdio || a.current == nil {
		return
	}
	if a.idle == nil {
		a.idle = a.opts().Clock.NewTimer(a.idleDuration())
		return
	}
	a.idle.Stop()
	a.idle.Reset(a.idleDuration())
}

func (a *actor) idleFired(ctx context.Context) {
	a.idle = nil
	if a.current == nil {
		return
	}
	if a.current.inflight > 0 {
		a.resetIdle()
		return
	}
	a.log.Info("idle, going to sleep")
	a.detach(ctx)
	a.setStatus(StatusSleeping)
}

// startConnect connects in the background. ctx is the runtime context; the
// session context derived from it lives as long as the session.
func (a *actor) startConnect(ctx context.Context) {
	a.connecting = true
	cfg := a.cfg
	gen := a.gen
	budget := a.opts().WakeTimeout
	if cfg.Kind == config.KindHTTP {
		budget = a.opts().ReconnectTimeout
	}
	sctx, cancel := context.WithCancel(ctx)
	a.connectCancel = cancel
	connector, st, clk := a.opts().Connector, a.sv.opts.Store, a.opts().Clock
	a.bg.Go(func() {
		r := connectResult{gen: gen, cancel: cancel}
		conn, err := connector.Connect(sctx, cfg, budget)
		if err == nil {
			tctx, tcancel := context.WithTimeout(sctx, budget)
			r.tools, err = conn.Tools(tctx)
			tcancel()
			if err != nil {
				_ = conn.Close(sctx) // the listing error is what matters
			} else {
				r.conn = conn
				saveSnapshot(sctx, st, cfg, r.tools, clk.Now())
			}
		}
		r.err = err
		a.connResults <- r
	})
}

func saveSnapshot(ctx context.Context, st SnapshotStore, cfg *config.Server, tools []*mcp.Tool, now time.Time) {
	if st == nil {
		return
	}
	data, err := json.Marshal(tools)
	if err != nil {
		return
	}
	_ = st.SaveSnapshot(ctx, store.Snapshot{Server: cfg.Name, StartHash: cfg.StartHash(), Tools: data, UpdatedAt: now}) // a missing snapshot only costs a wake later
}

func (a *actor) loadSnapshot(ctx context.Context) {
	a.s.setTools(nil, false)
	if a.sv.opts.Store == nil || a.cfg.Error != "" {
		return
	}
	snap, err := a.sv.opts.Store.LoadSnapshot(ctx, a.cfg.Name, a.cfg.StartHash())
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			a.log.Warn("cannot load tool snapshot", "error", err.Error())
		}
		return
	}
	var tools []*mcp.Tool
	if err := json.Unmarshal(snap.Tools, &tools); err != nil {
		a.log.Warn("ignoring an unreadable tool snapshot")
		return
	}
	a.s.setTools(tools, true)
}

func (a *actor) connected(ctx context.Context, r connectResult) {
	if r.gen != a.gen {
		// Stale: the server was put to sleep or reloaded meanwhile.
		if r.conn != nil {
			a.closeLease(ctx, &lease{conn: r.conn, cancel: r.cancel})
		} else {
			r.cancel()
		}
		return
	}
	a.connecting = false
	a.connectCancel = nil
	if r.err != nil {
		r.cancel()
		werr := ErrServerDown
		if errors.Is(r.err, context.DeadlineExceeded) {
			werr = ErrWakeTimeout
		}
		a.log.Warn("connect failed", "error", r.err.Error())
		a.failWaiters(werr)
		a.setStatus(StatusDown)
		a.scheduleBackoff()
		return
	}
	a.current = &lease{conn: r.conn, tools: r.tools, cancel: r.cancel}
	a.s.setTools(r.tools, true)
	a.upSince = a.opts().Clock.Now()
	a.pingFailures = 0
	a.setStatus(StatusUp)
	for _, w := range a.waiters {
		a.current.inflight++
		w <- acquireResult{lease: a.current, conn: r.conn, tools: r.tools}
	}
	a.waiters = nil
	if a.cfg.Kind == config.KindHTTP {
		a.ping = a.opts().Clock.NewTimer(a.opts().PingInterval)
	} else {
		a.resetIdle()
	}
}

func (a *actor) failWaiters(err error) {
	for _, w := range a.waiters {
		w <- acquireResult{err: err}
	}
	a.waiters = nil
}

// scheduleBackoff arms the background reconnect of an HTTP server: 1 s,
// doubling, capped at 30 s, with jitter; reset after a stable period.
func (a *actor) scheduleBackoff() {
	if a.cfg.Kind != config.KindHTTP || a.cfg.Error != "" {
		return
	}
	o := a.opts()
	d := o.BackoffMin << min(a.attempt, 16)
	d = min(d, o.BackoffMax)
	a.attempt++
	stopTimer(&a.backoff)
	a.backoff = o.Clock.NewTimer(o.Jitter(d))
}

// lost handles a broken current connection.
func (a *actor) lost(ctx context.Context) {
	if !a.upSince.IsZero() && a.opts().Clock.Now().Sub(a.upSince) >= a.opts().StableAfter {
		a.attempt = 0
	}
	a.detach(ctx)
	a.setStatus(StatusDown)
	a.scheduleBackoff()
}

// detach takes the current lease out of service. It is closed now, or
// after its running calls ended (at most DrainTimeout).
func (a *actor) detach(ctx context.Context) {
	stopTimer(&a.idle)
	stopTimer(&a.ping)
	l := a.current
	a.current = nil
	if l == nil {
		return
	}
	if l.inflight <= 0 {
		a.closeLease(ctx, l)
		return
	}
	a.draining[l] = true
	events, exited := a.events, a.exited
	l.drain = a.opts().Clock.AfterFunc(a.opts().DrainTimeout, func() {
		select {
		case events <- drainExpired{lease: l}:
		case <-exited:
		}
	})
}

// closeLease closes a session in the background. Closing is bounded by
// CloseTimeout and survives the cancellation of the runtime context, so
// that a child is always terminated in order (stdin, SIGTERM, SIGKILL).
func (a *actor) closeLease(ctx context.Context, l *lease) {
	a.closeLeaseWithin(ctx, l, a.opts().CloseTimeout)
}

func (a *actor) closeLeaseWithin(ctx context.Context, l *lease, timeout time.Duration) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	a.bg.Go(func() {
		defer cancel()
		_ = l.conn.Close(cctx) // nothing to do about a failed close
		if l.cancel != nil {
			l.cancel()
		}
	})
}

func (a *actor) sleep(ctx context.Context) {
	if a.cfg.Error != "" {
		return
	}
	a.cancelConnect(ErrServerDown)
	stopTimer(&a.backoff)
	a.detach(ctx)
	a.setStatus(StatusSleeping)
}

// cancelConnect abandons a running connect; its result is discarded.
func (a *actor) cancelConnect(waiterErr error) {
	if !a.connecting {
		return
	}
	a.gen++
	a.connecting = false
	if a.connectCancel != nil {
		a.connectCancel()
		a.connectCancel = nil
	}
	a.failWaiters(waiterErr)
}

func (a *actor) reload(ctx context.Context, cfg *config.Server, restart bool) {
	a.cfg = cfg
	a.s.setConfig(cfg)
	if !restart {
		return
	}
	waiting := a.waiters
	a.waiters = nil
	a.cancelConnect(ErrServerDown)
	stopTimer(&a.backoff)
	a.detach(ctx)
	a.attempt = 0
	a.loadSnapshot(ctx)
	if cfg.Error != "" {
		for _, w := range waiting {
			w <- acquireResult{err: ErrConfig}
		}
		a.setStatus(StatusConfigError)
		return
	}
	a.waiters = waiting
	if cfg.Kind == config.KindHTTP || len(a.waiters) > 0 {
		a.setStatus(StatusStarting)
		a.startConnect(ctx)
		return
	}
	a.setStatus(StatusSleeping)
}

func (a *actor) startPing(ctx context.Context) {
	a.ping = nil
	if a.current == nil || a.pinging {
		return
	}
	a.pinging = true
	l := a.current
	pctx, cancel := context.WithTimeout(ctx, a.opts().ReconnectTimeout)
	a.bg.Go(func() {
		defer cancel()
		a.pingResults <- pingResult{lease: l, err: l.conn.Ping(pctx)}
	})
}

func (a *actor) pinged(ctx context.Context, r pingResult) {
	a.pinging = false
	if r.lease != a.current {
		return
	}
	if r.err != nil {
		a.pingFailures++
		a.log.Warn("ping failed", "failures", a.pingFailures)
		if a.pingFailures >= 2 {
			a.lost(ctx)
			return
		}
	} else {
		a.pingFailures = 0
	}
	a.ping = a.opts().Clock.NewTimer(a.opts().PingInterval)
}

// shutdown closes every session within ShutdownTimeout: the process has to
// exit before the container runtime sends SIGKILL.
func (a *actor) shutdown(ctx context.Context) {
	a.cancelConnect(ErrStopped)
	a.failWaiters(ErrStopped)
	stopTimer(&a.backoff)
	stopTimer(&a.idle)
	stopTimer(&a.ping)
	if a.current != nil {
		a.draining[a.current] = true
		a.current = nil
	}
	for l := range a.draining {
		if l.drain != nil {
			l.drain.Stop()
		}
		a.closeLeaseWithin(ctx, l, a.opts().ShutdownTimeout)
	}
	a.draining = nil
	// Drain results so that background goroutines never block, then wait.
	done := make(chan struct{})
	go func() {
		a.bg.Wait()
		close(done)
	}()
	for {
		select {
		case r := <-a.connResults:
			if r.conn != nil {
				a.closeLeaseWithin(ctx, &lease{conn: r.conn, cancel: r.cancel}, a.opts().ShutdownTimeout)
			} else {
				r.cancel()
			}
		case <-a.pingResults:
		case <-done:
			a.setStatus(StatusStopped)
			return
		}
	}
}
