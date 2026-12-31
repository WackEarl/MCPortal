package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/dockerctl"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/upstream"
)

// lease is one session together with the number of calls using it.
type lease struct {
	conn   Conn
	tools  []*mcp.Tool
	cancel context.CancelFunc // ends the session context (stdio: the child)
	// containers are used by this session (wake); see containerUse.
	containers []string
	ended      chan struct{} // closed when the session is completely gone
	inflight   int
	drain      clock.Timer // set while draining
	// asleep: the session ends because the server was put to sleep. Set by the
	// actor before the session is closed, read by the calls that used it.
	asleep atomic.Bool
}

type connectResult struct {
	gen    int
	conn   Conn
	tools  []*mcp.Tool
	cancel context.CancelFunc
	// containers are claimed by this connect; started lists those of them
	// that it started, also on failure.
	containers, started []string
	ended               chan struct{} // see lease
	err                 error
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
	idleSince           time.Time // when the idle timer was last restarted
	pingFailures        int
	attempt             int
	upSince             time.Time

	// sessions has the ended channel of every session that is not completely
	// gone, from the start of its connect; closing has those being closed.
	sessions, closing []<-chan struct{}

	bg     sync.WaitGroup // connect, ping and close goroutines
	exited chan struct{}  // closed when run returns, ends timer callbacks
}

func newActor(sv *Supervisor, s *server) *actor {
	return &actor{
		sv:          sv,
		s:           s,
		log:         instanceLogger(sv.opts.Logger, s),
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
	from := a.status
	if from != st {
		a.log.Info("status", "status", string(st))
	}
	a.status = st
	a.s.setStatus(st)
	// An instance of a template is not the server: its changes are not the
	// server's.
	if from != st && a.opts().OnStatus != nil && !a.s.lazy {
		a.opts().OnStatus(a.s.name, from, st)
	}
}

// run is the actor loop. ctx is the server's runtime context.
func (a *actor) run(ctx context.Context) {
	defer close(a.s.done)
	defer close(a.exited)
	if a.cfg.Error == "" && a.alwaysConnected() {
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
			a.s.setLastError("connection lost")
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

// woken reports whether the server is an HTTP server with container wake.
func (a *actor) woken() bool { return a.cfg.Kind == config.KindHTTP && a.cfg.Wake != nil }

// onDemand reports whether the server only runs while it is used.
func (a *actor) onDemand() bool {
	return a.s.lazy || startsChild(a.cfg) || a.woken()
}

// startsChild reports whether MCPortal starts the server itself, as a process or
// a container, and stops it when it is idle.
func startsChild(cfg *config.Server) bool {
	return cfg.Kind == config.KindStdio || cfg.Kind == config.KindDocker || cfg.Kind == config.KindDownload
}

// alwaysConnected reports whether the server is connected from the start
// and reconnected in the background.
func (a *actor) alwaysConnected() bool {
	return alwaysConnected(a.cfg, a.s.lazy)
}

// alwaysConnected reports whether a server is not on demand: an HTTP server
// without "wake" keeps its connection. The instances of a template are lazy.
func alwaysConnected(cfg *config.Server, lazy bool) bool {
	return !lazy && cfg.Kind == config.KindHTTP && cfg.Wake == nil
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
		if c.done != nil {
			a.s.setConfig(c.cfg)
		}
		a.reload(ctx, c.cfg, c.restart)
		if c.done != nil {
			close(c.done)
		}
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
		if a.onDemand() || a.status != StatusDown {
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
	if a.cfg.Wake != nil && a.cfg.Wake.IdleMinutes > 0 {
		return time.Duration(a.cfg.Wake.IdleMinutes) * time.Minute
	}
	if a.cfg.IdleMinutes > 0 {
		return time.Duration(a.cfg.IdleMinutes) * time.Minute
	}
	return a.opts().DefaultIdle
}

// resetIdle restarts the idle timer of an on-demand server. Only real
// calls do this, pings do not.
func (a *actor) resetIdle() {
	if !a.onDemand() || a.current == nil {
		return
	}
	a.idleSince = a.opts().Clock.Now()
	if a.idle == nil {
		a.idle = a.opts().Clock.NewTimer(a.idleDuration())
		return
	}
	a.idle.Stop()
	a.idle.Reset(a.idleDuration())
}

// adjustIdle applies a changed idle time to the running idle timer: it counts
// from the last call, not from the reload.
func (a *actor) adjustIdle(ctx context.Context) {
	if a.idle == nil {
		return
	}
	a.idle.Stop()
	left := a.idleDuration() - a.opts().Clock.Now().Sub(a.idleSince)
	if left <= 0 {
		a.idleFired(ctx)
		return
	}
	a.idle.Reset(left)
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
	onTools := a.opts().OnTools
	r := connectResult{gen: gen, cancel: cancel, ended: make(chan struct{})}
	before := pending(a.sessions)
	a.sessions = append(pending(a.sessions), r.ended)
	woken := a.woken()
	var stops []<-chan struct{}
	if woken {
		r.containers = cfg.Wake.Containers
		stops = a.sv.containers.claim(r.containers)
	}
	a.bg.Go(func() {
		var conn Conn
		var err error
		var begin time.Time // of the start of a child, for what is left of budget
		switch {
		case woken:
			conn, r.started, err = a.wakeConnect(sctx, cfg, stops)
		case cfg.Kind == config.KindDocker:
			// One container name per server: two sessions cannot overlap.
			if budget, err = a.waitSessions(sctx, before, budget); err == nil {
				begin = clk.Now()
				conn, err = connector.Connect(sctx, cfg, budget)
			}
		default:
			begin = clk.Now()
			conn, err = connector.Connect(sctx, cfg, budget)
		}
		if err == nil {
			// The start of a child has one budget for all of it, so listing
			// gets the rest. HTTP servers and wake keep budget for each step.
			listing := budget
			if startsChild(cfg) {
				listing = max(budget-clk.Now().Sub(begin), time.Millisecond)
			}
			tctx, tcancel := context.WithTimeout(sctx, listing)
			r.tools, err = conn.Tools(tctx)
			tcancel()
			if err != nil {
				_ = conn.Close(sctx) // the listing error is what matters
			} else {
				r.conn = conn
				saveSnapshot(sctx, st, cfg, r.tools, clk.Now())
				if onTools != nil {
					onTools(sctx, cfg, r.tools)
				}
			}
		}
		r.err = err
		a.connResults <- r
	})
}

// waitSessions waits until the earlier sessions are gone, for at most budget,
// and returns what is left of it. It runs in a background goroutine and
// touches no actor state.
func (a *actor) waitSessions(ctx context.Context, sessions []<-chan struct{}, budget time.Duration) (time.Duration, error) {
	clk := a.opts().Clock
	start := clk.Now()
	wctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	deadline := clk.AfterFunc(budget, func() { cancel(context.DeadlineExceeded) })
	defer deadline.Stop()
	if waitAll(wctx, sessions) != nil {
		return 0, fmt.Errorf("waiting for the end of the previous session: %w", context.Cause(wctx))
	}
	return max(budget-clk.Now().Sub(start), time.Millisecond), nil
}

// wakeConnect starts the containers of cfg in order and connects, retrying
// until the ready timeout. ctx is the session context. It runs in a
// background goroutine and touches no actor state; stops are the container
// stops still in progress. It returns the containers it started, also on
// failure, so that the caller stops them again.
func (a *actor) wakeConnect(ctx context.Context, cfg *config.Server, stops []<-chan struct{}) (Conn, []string, error) {
	o := a.opts()
	if o.Containers == nil {
		return nil, nil, ErrNoDocker
	}
	clk := o.Clock
	start := clk.Now()
	ready, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	deadline := clk.AfterFunc(cfg.Wake.ReadyTimeout, func() { cancel(context.DeadlineExceeded) })
	defer deadline.Stop()
	fail := func(started []string, err error) (Conn, []string, error) {
		if ctx.Err() == nil && errors.Is(context.Cause(ready), context.DeadlineExceeded) {
			err = context.DeadlineExceeded
		}
		return nil, started, err
	}
	if err := waitAll(ready, stops); err != nil {
		return fail(nil, err)
	}
	// Checked even when the own containers already run: someone else may have
	// started them. Any doubt means no start.
	for _, name := range cfg.Wake.ConflictsWith {
		running, err := o.Containers.Running(ready, name)
		if errors.Is(err, dockerctl.ErrNoSuchContainer) {
			continue
		}
		if err != nil {
			return fail(nil, err)
		}
		if running {
			return fail(nil, fmt.Errorf("%w: %q", ErrWakeConflict, name))
		}
	}
	var started []string
	for _, name := range cfg.Wake.Containers {
		ok, err := o.Containers.Start(ready, name)
		if ok { // also with err: the start may have happened
			started = append(started, name)
		}
		if err != nil {
			return fail(started, err)
		}
	}
	for {
		handshake := min(o.ReconnectTimeout, cfg.Wake.ReadyTimeout-clk.Now().Sub(start))
		// ctx, not ready: the session must outlive the wake.
		conn, err := o.Connector.Connect(ctx, cfg, max(handshake, time.Millisecond))
		if err == nil {
			return conn, started, nil
		}
		if ready.Err() != nil {
			return fail(started, err)
		}
		t := clk.NewTimer(o.WakeRetry)
		select {
		case <-t.C():
		case <-ready.Done():
			t.Stop()
			return fail(started, err)
		}
	}
}

func saveSnapshot(ctx context.Context, st SnapshotStore, cfg *config.Server, tools []*mcp.Tool, now time.Time) {
	if st == nil {
		return
	}
	data, err := json.Marshal(tools)
	if err != nil {
		return
	}
	_ = st.SaveSnapshot(ctx, store.Snapshot{Server: cfg.Name, StartHash: cfg.SnapshotHash(), Tools: data, UpdatedAt: now}) // a missing snapshot only costs a wake later
}

func (a *actor) loadSnapshot(ctx context.Context) {
	a.s.setTools(nil, false)
	if a.sv.opts.Store == nil || a.cfg.Error != "" {
		return
	}
	snap, err := a.sv.opts.Store.LoadSnapshot(ctx, a.cfg.Name, a.cfg.SnapshotHash())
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
		a.discard(ctx, r, a.opts().CloseTimeout, &a.bg)
		return
	}
	a.connecting = false
	a.connectCancel = nil
	if r.err != nil {
		a.discard(ctx, r, a.opts().CloseTimeout, &a.bg)
		werr := ErrServerDown
		switch {
		case errors.Is(r.err, ErrWakeConflict):
			werr = ErrWakeConflict
		case errors.Is(r.err, ErrNoDocker):
			werr = ErrNoDocker
		case errors.Is(r.err, upstream.ErrNoSandbox):
			werr = ErrNoSandbox
		case errors.Is(r.err, context.DeadlineExceeded):
			werr = ErrWakeTimeout
		}
		a.log.Warn("connect failed", "error", r.err.Error())
		a.s.setLastError(r.err.Error())
		a.failWaiters(werr)
		a.setStatus(StatusDown)
		a.scheduleBackoff()
		return
	}
	a.sv.containers.markStarted(r.started)
	a.current = &lease{conn: r.conn, tools: r.tools, cancel: r.cancel, containers: r.containers, ended: r.ended}
	if g, ok := r.conn.(processGroup); ok {
		a.s.setProcessGroup(g.ProcessGroup())
	}
	a.s.setTools(r.tools, true)
	a.upSince = a.opts().Clock.Now()
	a.s.setSince(a.upSince)
	a.s.setLastError("")
	a.pingFailures = 0
	a.setStatus(StatusUp)
	for _, w := range a.waiters {
		a.current.inflight++
		w <- acquireResult{lease: a.current, conn: r.conn, tools: r.tools}
	}
	a.waiters = nil
	if a.cfg.Kind == config.KindHTTP {
		a.ping = a.opts().Clock.NewTimer(a.opts().PingInterval)
	}
	a.resetIdle()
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
	if !a.alwaysConnected() || a.cfg.Error != "" {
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
	a.s.setProcessGroup(0)
	a.s.setSince(time.Time{})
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
	a.closeLeaseWithin(ctx, l, a.opts().CloseTimeout, &a.bg)
}

// closeLeaseWithin closes the session and then stops the containers that
// MCPortal started and no other session uses, all within timeout, in a
// goroutine tracked by wg. It is called from the actor goroutine only.
func (a *actor) closeLeaseWithin(ctx context.Context, l *lease, timeout time.Duration, wg *sync.WaitGroup) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	// Earlier sessions that are still closing may use the containers too, and
	// their stops come first.
	earlier := pending(a.closing)
	a.closing = append(pending(a.closing), l.ended)
	stop := a.sv.containers.release(l.containers, l.ended)
	wg.Go(func() {
		defer close(l.ended)
		defer cancel()
		if l.conn != nil {
			_ = l.conn.Close(cctx) // nothing to do about a failed close
		}
		if l.cancel != nil {
			l.cancel()
		}
		if len(stop) > 0 {
			_ = waitAll(cctx, earlier) // out of time: the stops report it
			a.stopContainers(cctx, stop, timeout)
		}
	})
}

// discard ends the session of a connect result that is not used. A failed
// wake that started nothing also gives up its claim: it may be the last user
// of containers that an earlier session started.
func (a *actor) discard(ctx context.Context, r connectResult, timeout time.Duration, wg *sync.WaitGroup) {
	a.sv.containers.markStarted(r.started)
	if r.conn == nil && len(r.containers) == 0 {
		r.cancel()
		close(r.ended)
		return
	}
	a.closeLeaseWithin(ctx, &lease{conn: r.conn, cancel: r.cancel, containers: r.containers, ended: r.ended}, timeout, wg)
}

// stopContainers stops names in this order. budget is the time of the caller
// for the whole close: Docker kills a container after the stop timeout, which
// has to stay within it.
func (a *actor) stopContainers(ctx context.Context, names []string, budget time.Duration) {
	timeout := min(a.opts().ContainerStop, budget/2)
	for _, name := range names {
		if err := a.opts().Containers.Stop(ctx, name, timeout); err != nil {
			a.log.Warn("cannot stop container", "container", name, "error", err.Error())
		}
	}
}

func (a *actor) sleep(ctx context.Context) {
	if a.cfg.Error != "" {
		return
	}
	a.cancelConnect(ErrServerDown)
	stopTimer(&a.backoff)
	if a.current != nil {
		a.current.asleep.Store(true)
	}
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
	if !restart {
		a.adjustIdle(ctx)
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
	if a.alwaysConnected() || len(a.waiters) > 0 {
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
		a.log.Warn("ping failed", "failures", a.pingFailures, "error", r.err.Error())
		if a.pingFailures >= 2 {
			a.lost(ctx)
			return
		}
	} else {
		a.pingFailures = 0
	}
	a.ping = a.opts().Clock.NewTimer(a.opts().PingInterval)
}

// shutdown ends the actor, with the supervisor or because the server was
// removed. It closes every session within ShutdownTimeout: the process has to
// exit before the container runtime sends SIGKILL.
func (a *actor) shutdown(ctx context.Context) {
	a.cancelConnect(a.s.stopped())
	a.failWaiters(a.s.stopped())
	stopTimer(&a.backoff)
	stopTimer(&a.idle)
	stopTimer(&a.ping)
	if a.current != nil {
		a.draining[a.current] = true
		a.current = nil
		a.s.setProcessGroup(0)
		a.s.setSince(time.Time{})
	}
	for l := range a.draining {
		if l.drain != nil {
			l.drain.Stop()
		}
		a.closeLeaseWithin(ctx, l, a.opts().ShutdownTimeout, &a.bg)
	}
	a.draining = nil
	// Drain results so that background goroutines never block, then wait.
	// Sessions that arrive now are closed under their own WaitGroup: adding
	// to a.bg while it is waited for is not allowed.
	var late sync.WaitGroup
	done := make(chan struct{})
	go func() {
		a.bg.Wait()
		close(done)
	}()
	for {
		select {
		case r := <-a.connResults:
			a.discard(ctx, r, a.opts().ShutdownTimeout, &late)
		case <-a.pingResults:
		case <-done:
			// A result sent right before its goroutine ended.
			select {
			case r := <-a.connResults:
				a.discard(ctx, r, a.opts().ShutdownTimeout, &late)
			default:
			}
			late.Wait()
			a.setStatus(StatusStopped)
			return
		}
	}
}

// instanceLogger is the logger of a server; an instance of a template also
// names itself by the start of its key, never by a resolved value.
func instanceLogger(l *slog.Logger, s *server) *slog.Logger {
	l = l.With("server", s.name)
	if s.lazy {
		_, hash, _ := strings.Cut(s.key, "\x00")
		l = l.With("instance", hash[:min(8, len(hash))])
	}
	return l
}
