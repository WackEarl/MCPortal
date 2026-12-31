// Package supervisor manages the lifecycle of the upstream servers: one
// actor goroutine per server serialises all state transitions (wake, sleep,
// idle, ping, backoff, reload, shutdown) while calls run in parallel on the
// held session.
package supervisor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/procmem"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/toolhint"
	"github.com/WackEarl/mcportal/internal/toolpin"
	"github.com/WackEarl/mcportal/internal/upstream"
)

// Status is the public state of a server. The words are part of the
// public behaviour.
type Status string

// Server states.
const (
	StatusStarting    Status = "starting"
	StatusUp          Status = "up"
	StatusDown        Status = "down"
	StatusSleeping    Status = "sleeping"
	StatusStopped     Status = "stopped"
	StatusConfigError Status = "config_error"
)

// Errors returned by the supervisor.
var (
	ErrUnknownServer = errors.New("unknown server")
	ErrServerDown    = errors.New("server is down")
	ErrWakeTimeout   = errors.New("server did not start in time")
	ErrWakeConflict  = errors.New("a conflicting container is running")
	ErrConfig        = errors.New("server has a config error")
	ErrAlwaysRunning = errors.New("server is always running")
	ErrStopped       = errors.New("supervisor stopped")
	// ErrServerRemoved: a reload removed the server, or replaced the instance
	// of the bot, while the caller waited for it. MCPortal itself goes on.
	ErrServerRemoved = errors.New("server removed by a config change")
	// ErrNoDocker is returned when a server has "wake" but no Docker socket
	// proxy is configured (MCPORTAL_DOCKER_URL). It wraps ErrConfig.
	ErrNoDocker = fmt.Errorf("%w: container wake needs MCPORTAL_DOCKER_URL", ErrConfig)
	// ErrNoSandbox is returned when a docker server is started without a
	// Docker socket proxy for the sandbox (MCPORTAL_DOCKER_SANDBOX_URL). It
	// wraps ErrConfig.
	ErrNoSandbox = fmt.Errorf("%w: the docker sandbox needs MCPORTAL_DOCKER_SANDBOX_URL", ErrConfig)
	// ErrCallInterrupted: the connection failed after the call was sent and
	// the tool is not read-only, so it was not retried.
	ErrCallInterrupted = errors.New("connection failed during the call")

	// ErrToolsChanged: the server was woken or reconnected for the call and
	// its tool list is not the one the caller decided on (tool pinning): the
	// tool is no longer served, or its served definition differs. Nothing was
	// sent; the call may be repeated and is then decided on the new list.
	ErrToolsChanged = errors.New("the tool list changed while the server started")
	// ErrPinsUnreadable: the approved tool definitions of a server with
	// tool pinning cannot be read, so none of its tools is served.
	ErrPinsUnreadable = errors.New("the approved tools cannot be read")
)

// Conn is an upstream session. Close must be idempotent; Done is closed
// when the session ended for any reason.
type Conn interface {
	Tools(ctx context.Context) ([]*mcp.Tool, error)
	Call(ctx context.Context, name string, args any, idle time.Duration) (*mcp.CallToolResult, error)
	Ping(ctx context.Context) error
	Done() <-chan struct{}
	Close(ctx context.Context) error
}

// processGroup is implemented by connections that can name the process group
// of their stdio child, for the memory shown in the status.
type processGroup interface {
	ProcessGroup() int
}

// Connector opens sessions. For stdio servers ctx is the lifetime of the
// child process.
type Connector interface {
	Connect(ctx context.Context, srv *config.Server, handshake time.Duration) (Conn, error)
}

// ConnectFunc adapts a function to Connector.
type ConnectFunc func(ctx context.Context, srv *config.Server, handshake time.Duration) (Conn, error)

// Connect calls f.
func (f ConnectFunc) Connect(ctx context.Context, srv *config.Server, handshake time.Duration) (Conn, error) {
	return f(ctx, srv, handshake)
}

// Upstream adapts an *upstream.Connector.
func Upstream(c *upstream.Connector) Connector {
	return ConnectFunc(func(ctx context.Context, srv *config.Server, handshake time.Duration) (Conn, error) {
		s, err := c.Connect(ctx, srv, handshake)
		if err != nil {
			return nil, err
		}
		return s, nil
	})
}

// Containers starts and stops the containers of servers with "wake".
type Containers interface {
	// Start starts a container. started is false when it was already
	// running; such a container is never stopped. started is also true
	// together with an error when the start may have happened.
	Start(ctx context.Context, name string) (started bool, err error)
	// Running reports whether a container is running. For a container that
	// does not exist it returns dockerctl.ErrNoSuchContainer.
	Running(ctx context.Context, name string) (bool, error)
	// Stop stops a container; Docker kills it after timeout.
	Stop(ctx context.Context, name string, timeout time.Duration) error
}

// SnapshotStore persists tool snapshots.
type SnapshotStore interface {
	SaveSnapshot(ctx context.Context, snap store.Snapshot) error
	LoadSnapshot(ctx context.Context, server, startHash string) (store.Snapshot, error)
}

// Options configure the supervisor. Zero durations use the defaults from
// the specification.
type Options struct {
	Connector Connector
	Store     SnapshotStore
	Clock     clock.Clock
	Logger    *slog.Logger
	// Containers is nil when no Docker socket proxy is configured.
	Containers Containers
	// Pins holds the approved tool definitions of the servers with "pinTools".
	// Without it such a server serves no tool.
	Pins PinStore
	// OnTools is called with the tool list of a server after every successful
	// tools/list, from a goroutine of the connect: it must not call back into
	// the supervisor. The list is what the server sent, before tool pinning.
	// ctx belongs to the session; it ends if the session does.
	OnTools func(ctx context.Context, cfg *config.Server, tools []*mcp.Tool)

	// MaxBotInstances is the most instances of servers with bot variables
	// (default DefaultMaxBotInstances).
	MaxBotInstances int

	DefaultIdle      time.Duration // 60 min
	WakeTimeout      time.Duration // 120 s, stdio start budget
	ReconnectTimeout time.Duration // 10 s, HTTP connect budget
	PingInterval     time.Duration // 60 s, HTTP only
	CallTimeout      time.Duration // 5 min, reset by progress
	DrainTimeout     time.Duration // 30 s for running calls on sleep
	CloseTimeout     time.Duration // 20 s for closing a session
	ShutdownTimeout  time.Duration // 2 s for closing sessions on shutdown
	BackoffMin       time.Duration // 1 s
	BackoffMax       time.Duration // 30 s
	StableAfter      time.Duration // 60 s up resets the backoff
	WakeRetry        time.Duration // 1 s between connects after a container start
	ContainerStop    time.Duration // 10 s Docker stop timeout
	// OnStatus is called when a server's status changes, from the server's
	// own goroutine: it must return quickly and never call back into the
	// supervisor.
	OnStatus func(server string, from, to Status)
	// Jitter scales a backoff delay. Default: a random factor in [0.8, 1.2).
	Jitter func(time.Duration) time.Duration
}

func (o *Options) defaults() {
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&o.DefaultIdle, 60*time.Minute)
	def(&o.WakeTimeout, 120*time.Second)
	def(&o.ReconnectTimeout, 10*time.Second)
	def(&o.PingInterval, 60*time.Second)
	def(&o.CallTimeout, 5*time.Minute)
	def(&o.DrainTimeout, 30*time.Second)
	def(&o.CloseTimeout, 20*time.Second)
	def(&o.ShutdownTimeout, 2*time.Second)
	def(&o.BackoffMin, time.Second)
	def(&o.BackoffMax, 30*time.Second)
	def(&o.StableAfter, 60*time.Second)
	def(&o.WakeRetry, time.Second)
	def(&o.ContainerStop, 10*time.Second)
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Jitter == nil {
		o.Jitter = func(d time.Duration) time.Duration {
			return time.Duration(float64(d) * (0.8 + 0.4*rand.Float64())) //nolint:gosec // jitter, not security
		}
	}
}

// Supervisor owns all server actors. Create it with New and run it with
// Run; the query and call methods are safe for concurrent use.
type Supervisor struct {
	opts Options

	mu      sync.RWMutex
	servers map[string]*server
	// readPins reads the approved tool definitions of a server (see pinReader);
	// nil until Run has started.
	readPins func(server string) (map[string]store.ToolPin, error)
	// pinHashes remembers the hashes of the tools that the servers list. It has
	// its own lock.
	pinHashes toolpin.Hashes

	reloads chan reloadRequest
	ready   chan struct{} // closed once Run has created the actors
	readyMu sync.Once

	cpu *procmem.CPUMeter

	// containers knows which sessions use the containers of "wake".
	containers *containerUse

	// The templates (servers with bot variables) and their instances, see
	// instances.go. instMu guards all of them; it is taken before mu.
	instMu      sync.Mutex
	tmpls       map[string]*template
	insts       map[string]*instance
	failedFiles map[string][]config.SecretFile // by server and bot: the files of a resolution that failed
	cur         *config.Config
	runCtx      context.Context
	wg          *sync.WaitGroup
	closing     bool
}

// New returns a supervisor.
func New(opts Options) *Supervisor {
	opts.defaults()
	return &Supervisor{
		cpu:         procmem.NewCPUMeter(),
		containers:  newContainerUse(),
		tmpls:       map[string]*template{},
		insts:       map[string]*instance{},
		failedFiles: map[string][]config.SecretFile{},
		cur:         &config.Config{},
		opts:        opts,
		servers:     map[string]*server{},
		reloads:     make(chan reloadRequest),
		ready:       make(chan struct{}),
	}
}

type reloadRequest struct {
	cfg  *config.Config
	live func() // see ReloadWith; may be nil
	done chan []config.Change
}

// Run starts one actor per server of cfg and serves reloads until ctx is
// done. Then it stops all servers (children get SIGTERM, then SIGKILL) and
// returns once every actor has ended. ctx is the supervisor context: every
// server runtime context derives from it.
func (sv *Supervisor) Run(ctx context.Context, cfg *config.Config) error {
	sv.mu.Lock()
	sv.readPins = sv.pinReader(ctx)
	sv.mu.Unlock()
	var wg sync.WaitGroup
	sv.instMu.Lock()
	sv.runCtx, sv.wg = ctx, &wg
	sv.instMu.Unlock()
	for _, name := range cfg.Names() {
		sv.add(ctx, &wg, cfg.Servers[name])
	}
	sv.syncTemplates(cfg) //nolint:contextcheck // instances belong to the run of the supervisor
	sv.readyMu.Do(func() { close(sv.ready) })
	current := cfg
	for {
		select {
		case <-ctx.Done():
			sv.instMu.Lock()
			sv.closing = true
			for _, in := range sv.insts {
				in.srv.cancel()
			}
			sv.instMu.Unlock()
			sv.mu.RLock()
			for _, s := range sv.servers {
				s.cancel()
			}
			sv.mu.RUnlock()
			wg.Wait()
			return nil
		case req := <-sv.reloads:
			changes := config.Diff(current, req.cfg)
			removed := sv.apply(ctx, &wg, req.cfg, changes)
			current = req.cfg
			if req.live != nil {
				req.live()
			}
			for _, s := range removed {
				<-s.done
			}
			req.done <- changes
		}
	}
}

// Reload applies a new config: removed servers stop, new ones start,
// changed start parameters restart a server, other changes apply in place.
// It returns the applied changes, after the removed servers have ended.
func (sv *Supervisor) Reload(ctx context.Context, cfg *config.Config) ([]config.Change, error) {
	return sv.ReloadWith(ctx, cfg, nil)
}

// ReloadWith is Reload that calls live as soon as cfg is in force for every
// server and before it waits for the end of the removed ones: from then on no
// call is decided on the previous config or gets a session of it. live runs on
// the goroutine of Run: it must return quickly and must not reload. If
// ReloadWith returns an error (ctx is done), live may not have been called.
func (sv *Supervisor) ReloadWith(ctx context.Context, cfg *config.Config, live func()) ([]config.Change, error) {
	req := reloadRequest{cfg: cfg, live: live, done: make(chan []config.Change, 1)}
	select {
	case sv.reloads <- req:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case changes := <-req.done:
		return changes, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Ready reports whether Run has created the actors (the non-blocking
// WaitReady).
func (sv *Supervisor) Ready() bool {
	select {
	case <-sv.ready:
		return true
	default:
		return false
	}
}

// WaitReady blocks until Run has created the actors.
func (sv *Supervisor) WaitReady(ctx context.Context) error {
	select {
	case <-sv.ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// apply puts cfg in force and returns the removed servers. They are out of
// service and are ending, all at the same time; apply waits for the end of none
// of them.
func (sv *Supervisor) apply(ctx context.Context, wg *sync.WaitGroup, cfg *config.Config, changes []config.Change) (removed []*server) {
	log := sv.opts.Logger
	for _, ch := range changes {
		log.Info("config change", "server", ch.Name, "change", string(ch.Kind), "fields", ch.Fields)
		switch ch.Kind {
		case config.Added:
			sv.add(ctx, wg, cfg.Servers[ch.Name])
		case config.Removed:
			sv.mu.Lock()
			s := sv.servers[ch.Name]
			delete(sv.servers, ch.Name)
			sv.mu.Unlock()
			if s != nil {
				s.cancel()
				removed = append(removed, s)
			}
		case config.Restart, config.Update:
			sv.mu.RLock()
			s := sv.servers[ch.Name]
			sv.mu.RUnlock()
			if s != nil {
				// The new config is visible to readers (Info) before apply
				// returns, so that a reload that tightens the filter, the
				// unlock rules, pinning or a limit holds for the very next
				// call. Without a restart the session stays, so the config is
				// published here, also while the actor is busy: send only waits
				// until the actor has taken the command, and the actor keeps
				// its own copy. With a restart the actor publishes it when it
				// takes the command, so that a call that is decided on the new
				// config never gets the old session.
				cmd := reloadCmd{cfg: served(cfg.Servers[ch.Name]), restart: ch.Kind == config.Restart}
				if cmd.restart {
					cmd.done = make(chan struct{})
				} else {
					s.setConfig(cmd.cfg)
				}
				if err := s.send(ctx, cmd); err != nil {
					// Only on shutdown.
					log.Warn("config change not applied", "server", ch.Name, "error", err.Error())
				} else if cmd.restart {
					<-cmd.done // the actor has taken it, so this always comes
				}
			}
		}
	}
	// Also without a change: a secret file, a label or a role may have changed.
	sv.syncTemplates(cfg) //nolint:contextcheck // instances belong to the run of the supervisor
	return removed
}

// served is the config of the shell of a server: a template is an ordinary
// server with a config error for callers without a bot, its instances are the
// servers that run (instances.go).
func served(cfg *config.Server) *config.Server {
	if !cfg.PerBot || cfg.Error != "" {
		return cfg
	}
	c := *cfg
	c.Error = errNeedsBot
	return &c
}

func (sv *Supervisor) add(ctx context.Context, wg *sync.WaitGroup, cfg *config.Server) {
	cfg = served(cfg)
	rctx, cancel := context.WithCancel(ctx)
	s := &server{
		name:   cfg.Name,
		cmds:   make(chan any),
		done:   make(chan struct{}),
		cancel: cancel,
		run:    ctx.Done(),
		cfg:    cfg,
		status: StatusSleeping,
	}
	if cfg.Error != "" {
		s.status = StatusConfigError
	}
	sv.mu.Lock()
	sv.servers[cfg.Name] = s
	sv.mu.Unlock()
	a := newActor(sv, s)
	// Loaded before the actor runs, so that list_servers knows the tools
	// of sleeping servers right after start.
	a.loadSnapshot(rctx)
	// The actor ends when its runtime context is cancelled (removal or
	// supervisor shutdown); Run waits for it.
	wg.Go(func() { a.run(rctx) })
}

func (sv *Supervisor) lookup(name string) (*server, error) {
	sv.mu.RLock()
	defer sv.mu.RUnlock()
	s, ok := sv.servers[name]
	if !ok {
		return nil, ErrUnknownServer
	}
	return s, nil
}

// Locked reports whether tool of this server is locked: by the patterns of its
// unlock settings and, with lockUnlessReadOnly, by its annotations in the tool
// list. Fails closed: with the option on, a tool that is not in the list (the
// list is not known yet) counts as not read-only and is locked.
func (i Info) Locked(tool string) bool {
	if i.Config.Unlock == nil {
		return false
	}
	return i.Config.Locked(tool, i.Config.Unlock.LockUnlessReadOnly && toolhint.ReadOnlyTool(i.Tools, tool))
}

// Lockable reports whether a call of tool can be locked: Locked, or an unlock
// rule is about the tool (it locks the calls whose arguments match). Time
// windows and unlocks in advance are for such tools.
func (i Info) Lockable(tool string) bool {
	return i.Locked(tool) || i.Config.HasRules(tool)
}

// LockedFor reports whether a call of tool with args (the canonical arguments)
// is locked, and by which rule (its number, 1-based) if it is only an unlock
// rule that locks it: rule is 0 for a call that Locked locks.
func (i Info) LockedFor(tool string, args []byte) (locked bool, rule int) {
	if i.Locked(tool) {
		return true, 0
	}
	rule = i.Config.RuleLocks(tool, args)
	return rule != 0, rule
}

// Info describes a server.
type Info struct {
	Name   string
	Config *config.Server
	Status Status
	// Tools is the last known tool list (live or from the snapshot);
	// ToolsKnown is false if there is none yet.
	Tools      []*mcp.Tool
	ToolsKnown bool
	// MemoryBytes is the resident memory of a running stdio server's process
	// tree; nil when the server is not running, has no local process (HTTP,
	// docker) or the memory cannot be read.
	MemoryBytes *int64
	// CPUPercent is the CPU use of a running stdio server's process tree
	// since the previous status request, in percent of one core; nil when
	// there is no previous request to compare with (or as for MemoryBytes).
	CPUPercent *float64
	// Pins is set for a server with "pinTools": what pinning holds back.
	// Tools is then the list that is served, not the one the server sent.
	Pins *PinState
	// Since is when the current session came up; zero if none is up.
	Since time.Time
	// LastError is why the last start failed or the connection was lost;
	// empty after a successful start.
	LastError string
}

// Names returns the names of all servers, sorted. Like [Supervisor.Lookup]
// it is no status request: use it with Lookup to ask about the configuration
// of every server without a /proc scan or a CPU sample.
func (sv *Supervisor) Names() []string {
	sv.mu.RLock()
	defer sv.mu.RUnlock()
	return slices.Sorted(maps.Keys(sv.servers))
}

// List returns all servers sorted by name.
func (sv *Supervisor) List() []Info {
	sv.mu.RLock()
	servers := make([]*server, 0, len(sv.servers))
	for _, s := range sv.servers {
		servers = append(servers, s)
	}
	sv.mu.RUnlock()
	out := make([]Info, 0, len(servers))
	for _, s := range servers {
		out = append(out, sv.withPins(s.info()))
	}
	sv.addMemory(out)
	slices.SortFunc(out, func(a, b Info) int {
		switch {
		case a.Name < b.Name:
			return -1
		case a.Name > b.Name:
			return 1
		}
		return 0
	})
	return out
}

// ListFor is List as bot sees it: a server with bot variables has the state of
// the instance of the bot (sleeping while it has none).
func (sv *Supervisor) ListFor(bot string) []Info {
	out := sv.List()
	for i, info := range out {
		if sv.IsTemplate(info.Name) {
			if b, err := sv.infoFor(bot, info.Name); err == nil {
				out[i] = b
			}
		}
	}
	return out
}

// InfoFor is Info as bot sees it (see ListFor).
func (sv *Supervisor) InfoFor(bot, name string) (Info, error) {
	if !sv.IsTemplate(name) {
		return sv.Info(name)
	}
	return sv.infoFor(bot, name)
}

// LookupFor is Lookup as bot sees it (see ListFor).
func (sv *Supervisor) LookupFor(bot, name string) (Info, error) {
	if !sv.IsTemplate(name) {
		return sv.Lookup(name)
	}
	return sv.infoFor(bot, name)
}

// Info returns one server, with its memory and CPU use if it runs. It is a
// status request: it takes a CPU sample of every running server.
func (sv *Supervisor) Info(name string) (Info, error) {
	info, err := sv.Lookup(name)
	if err != nil {
		return info, err
	}
	one := []Info{info}
	sv.addMemory(one)
	return one[0], nil
}

// Lookup returns one server without its memory and CPU use. Unlike [Info] it
// is no status request and takes no CPU sample, so a check that only needs
// the configuration or the status does not shorten the interval of the next
// CPU measurement.
func (sv *Supervisor) Lookup(name string) (Info, error) {
	s, err := sv.lookup(name)
	if err != nil {
		return Info{}, err
	}
	return sv.withPins(s.info()), nil
}

// OwnConfig returns the configuration of a server as it was written: for a
// template the configuration that its shell stands for, without the error of
// the shell. It is no status request and reads no database, so it can be asked
// at every call. A real config error stays one.
func (sv *Supervisor) OwnConfig(name string) (*config.Server, error) {
	s, err := sv.lookup(name)
	if err != nil {
		return nil, err
	}
	cfg, _ := ownConfig(s.info().Config)
	return cfg, nil
}

// ownConfig undoes served: it reports whether cfg is the shell of a template
// and if so returns a copy without the error. The shell is recognized by
// itself, not by sv.tmpls, which a reload fills only later.
func ownConfig(cfg *config.Server) (*config.Server, bool) {
	if !cfg.PerBot || cfg.Error != errNeedsBot {
		return cfg, false
	}
	c := *cfg
	c.Error = ""
	return &c, true
}

// OwnInfo is Lookup for the questions about the configuration of a server: for
// a template it has the configuration of OwnConfig and the saved tool list.
func (sv *Supervisor) OwnInfo(name string) (Info, error) {
	s, err := sv.lookup(name)
	if err != nil {
		return Info{}, err
	}
	info := s.info()
	cfg, shell := ownConfig(info.Config)
	if !shell {
		return sv.withPins(info), nil
	}
	info = Info{Name: name, Config: cfg, Status: StatusSleeping}
	if tools, ok := sv.snapshotTools(name, cfg); ok {
		info.Tools, info.ToolsKnown = tools, true
	}
	return sv.withSnapshotPins(info), nil
}

// Tools returns the tool list of a server. Known lists (live or snapshot)
// are returned without waking; otherwise the server is woken and the call
// blocks until it is up.
func (sv *Supervisor) Tools(ctx context.Context, name string) ([]*mcp.Tool, error) {
	s, err := sv.pick(ctx, name, true)
	if err != nil {
		return nil, err
	}
	if info := sv.withPins(s.info()); info.ToolsKnown {
		if info.Pins != nil && info.Pins.Unreadable {
			return nil, ErrPinsUnreadable
		}
		return info.Tools, nil
	}
	r, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	s.release(r.lease, false)
	if cfg := s.info().Config; cfg.PinTools && cfg.Error == "" {
		tools, state := sv.pinView(cfg, r.tools, &sv.pinHashes)
		if state.Unreadable {
			return nil, ErrPinsUnreadable
		}
		return tools, nil
	}
	return r.tools, nil
}

// Prewarm starts a sleeping stdio server in the background without
// waiting. It is a no-op for running servers.
func (sv *Supervisor) Prewarm(ctx context.Context, name string) error {
	s, err := sv.pick(ctx, name, true)
	if err != nil {
		return err
	}
	return s.send(ctx, prewarmCmd{})
}

// Wake starts an on-demand server (stdio, or HTTP with "wake") and blocks
// until it is up. Always-connected HTTP servers return ErrAlwaysRunning.
func (sv *Supervisor) Wake(ctx context.Context, name string) error {
	s, err := sv.pick(ctx, name, true)
	if err != nil {
		return err
	}
	if alwaysConnected(s.info().Config, s.lazy) {
		return ErrAlwaysRunning
	}
	r, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	s.release(r.lease, false)
	return nil
}

// Sleep stops a server now. Running calls get DrainTimeout to finish. The
// next call starts (or reconnects) it again.
func (sv *Supervisor) Sleep(ctx context.Context, name string) error {
	s, err := sv.pick(ctx, name, false)
	if err != nil {
		return err
	}
	if s == nil {
		return nil // a template without an instance of the bot sleeps
	}
	return sleepServer(ctx, s)
}

// sleepServer tells the actor of s to sleep and waits until it does.
func sleepServer(ctx context.Context, s *server) error {
	reply := make(chan error, 1)
	if err := s.send(ctx, sleepCmd{reply: reply}); err != nil {
		return err
	}
	select {
	case err := <-reply:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-s.done:
		return s.stopped()
	}
}

// SleepAfterUnlock puts to sleep what nobody has a use for after grants of
// the server name ended: ended are the bots that lost one, holders those that
// hold one now. An on-demand server sleeps once there is no holder; a server
// that stays connected is left alone. Of a template only the instances of the
// ended bots sleep, each unless one of its bots is a holder. A server that is
// gone and a supervisor that has stopped are no error.
func (sv *Supervisor) SleepAfterUnlock(ctx context.Context, name string, ended, holders []string) error {
	idle, template := sv.idleInstances(name, ended, holders)
	if !template {
		if len(holders) > 0 {
			return nil
		}
		s, err := sv.lookup(name)
		if err == nil && !alwaysConnected(s.info().Config, s.lazy) {
			err = sv.Sleep(ctx, name)
		}
		return sleepFailure(err)
	}
	// Sleeping waits for running calls: without instMu, and all at once.
	errs := make([]error, len(idle))
	var wg sync.WaitGroup
	for i, s := range idle {
		wg.Go(func() { errs[i] = sleepFailure(sleepServer(ctx, s)) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// sleepFailure drops the errors that only say that there is nothing left to
// put to sleep.
func sleepFailure(err error) error {
	if errors.Is(err, ErrUnknownServer) || errors.Is(err, ErrStopped) || errors.Is(err, ErrServerRemoved) || errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// Call calls a tool, waking or reconnecting the server first. If the
// connection fails after the call was sent, the call is repeated once only
// for tools with readOnlyHint, unless the context says WithoutRetry or the
// server was put to sleep during the call, which must not start it again;
// otherwise ErrCallInterrupted is returned and the server reconnects in the
// background. A call whose answer was too large (upstream.ErrResultTooLarge)
// is never repeated: it would get the same answer. A function set with WithBeforeSend runs every time before the
// call is sent, once the server is ready.
func (sv *Supervisor) Call(ctx context.Context, name, tool string, args any) (*mcp.CallToolResult, error) {
	s, err := sv.pick(ctx, name, true)
	if err != nil {
		return nil, err
	}
	for attempt := 0; ; attempt++ {
		r, err := s.acquire(ctx)
		if err != nil {
			return nil, err
		}
		if cfg := s.info().Config; cfg.PinTools && cfg.Error == "" {
			// The caller decided on a list that may be older than this session
			// (the server was asleep, or reconnected): do not send the call to
			// a tool that is no longer served as it was decided on.
			if err := sv.checkServed(ctx, cfg, r.tools, tool); err != nil {
				s.release(r.lease, false)
				if attempt > 0 {
					// The first attempt was sent and failed: it may have run.
					return nil, fmt.Errorf("%w: %w", ErrCallInterrupted, err)
				}
				return nil, err
			}
		}
		if before := beforeSend(ctx); before != nil {
			if err := before(ctx); err != nil {
				s.release(r.lease, false)
				if attempt > 0 {
					// As above: the first attempt may have run.
					return nil, fmt.Errorf("%w: %w", ErrCallInterrupted, err)
				}
				return nil, err
			}
		}
		res, err := r.conn.Call(ctx, tool, args, sv.opts.CallTimeout)
		failed := errors.Is(err, upstream.ErrTransport)
		s.release(r.lease, failed)
		if !failed {
			return res, err
		}
		if attempt == 0 && !r.lease.asleep.Load() && !errors.Is(err, upstream.ErrResultTooLarge) && !NoRetry(ctx) && toolhint.ReadOnlyTool(sv.servedTools(s, r.tools), tool) {
			continue
		}
		return nil, fmt.Errorf("%w: %w", ErrCallInterrupted, err)
	}
}

type beforeSendKey struct{}

// WithBeforeSend makes Call run f after the server is ready and right before
// the call is sent, also before it is repeated. If f returns an error the call
// is not sent: Call returns that error unchanged if it was the first attempt,
// and ErrCallInterrupted wrapped around it if the call was sent before. It is
// the place to check that the call is still allowed and to use up a
// single-call approval: a call that fails before this point (the server does
// not start, the caller gives up) was never sent and costs no approval.
func WithBeforeSend(ctx context.Context, f func(context.Context) error) context.Context {
	return context.WithValue(ctx, beforeSendKey{}, f)
}

func beforeSend(ctx context.Context) func(context.Context) error {
	f, _ := ctx.Value(beforeSendKey{}).(func(context.Context) error)
	return f
}

type noRetryKey struct{}

// WithoutRetry marks the call of ctx as one that must never be sent twice,
// not even for a read-only tool: an operator approved exactly this call.
func WithoutRetry(ctx context.Context) context.Context {
	return context.WithValue(ctx, noRetryKey{}, true)
}

// NoRetry reports whether ctx was marked with WithoutRetry.
func NoRetry(ctx context.Context) bool {
	v, _ := ctx.Value(noRetryKey{}).(bool)
	return v
}

// servedTools is the tool list of a session as it is served: for a server with
// tool pinning only the approved definitions count, so that a server cannot make
// a tool retryable by changing its annotation.
func (sv *Supervisor) servedTools(s *server, tools []*mcp.Tool) []*mcp.Tool {
	if cfg := s.info().Config; cfg.PinTools && cfg.Error == "" {
		served, _ := sv.pinView(cfg, tools, &sv.pinHashes)
		return served
	}
	return tools
}

// addMemory fills MemoryBytes and CPUPercent of the running stdio servers
// from one read of /proc, and Since and LastError of every server.
func (sv *Supervisor) addMemory(infos []Info) {
	sv.mu.RLock()
	// The CPU meter compares with the previous sample of each server and
	// forgets servers that are not in a reading, so every reading covers all
	// running servers, even when only one is asked for.
	groups := make([]int, 0, len(sv.servers))
	pgids := make(map[string]int, len(infos))
	for _, s := range sv.servers {
		if pgid, _, _ := s.state(); pgid > 0 {
			groups = append(groups, pgid)
		}
	}
	for i, info := range infos {
		s, ok := sv.servers[info.Name]
		if !ok {
			continue
		}
		pgid, since, lastErr := s.state()
		infos[i].Since, infos[i].LastError = since, lastErr
		if pgid > 0 {
			pgids[info.Name] = pgid
		}
	}
	sv.mu.RUnlock()
	usages := procmem.Trees(groups)
	cpu := sv.cpu.Update(sv.opts.Clock.Now(), usages)
	for i := range infos {
		pgid, ok := pgids[infos[i].Name]
		if !ok {
			continue
		}
		if u, ok := usages[pgid]; ok {
			rss := u.RSS
			infos[i].MemoryBytes = &rss
		}
		if c, ok := cpu[pgid]; ok {
			infos[i].CPUPercent = &c
		}
	}
}
