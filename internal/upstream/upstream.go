// Package upstream connects to MCP servers: stdio children (own process
// group, restricted environment, optional separate UID/GID), one of which is
// MCPortal's own download server, and Streamable HTTP servers with fixed
// headers.
package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sync/singleflight"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/dockerctl"
	"github.com/WackEarl/mcportal/internal/download"
	"github.com/WackEarl/mcportal/internal/packages"
)

// Errors returned by Session methods.
var (
	// ErrCallTimeout: no result and no progress within the idle timeout.
	ErrCallTimeout = errors.New("call timed out")
	// ErrTransport: the connection failed; the session is unusable.
	ErrTransport = errors.New("transport failure")
	// ErrNoSandbox: a docker server was started without a Docker socket
	// proxy for the sandbox (MCPORTAL_DOCKER_SANDBOX_URL).
	ErrNoSandbox = errors.New("the docker sandbox needs MCPORTAL_DOCKER_SANDBOX_URL")
	// ErrNoPackages: a server with "package" was started without a package
	// manager.
	ErrNoPackages = errors.New("packages are not available")
	// ErrProtocol: the upstream answered with a JSON-RPC error; the session
	// is still usable.
	ErrProtocol = errors.New("upstream protocol error")
	// ErrRequestTooLarge: an HTTP server refused a request with status 413; it
	// did not read it, and the session is still usable.
	ErrRequestTooLarge = errors.New("request too large for the server")

	// errSessionClosed is what a call gets that Close ended.
	errSessionClosed = fmt.Errorf("%w: the session was closed", ErrTransport)
)

// DefaultMaxResultBytes is the largest answer of a stdio or docker server when
// Options.MaxResultBytes is 0. It is the default of the SDK.
const DefaultMaxResultBytes int64 = mcp.DefaultMaxLineLength

// sdkLineSlack is what the SDK's own line limit lies above MaxResultBytes: it
// only catches what gets past our reader, an answer spread over several lines.
const sdkLineSlack = 1 << 20

// childTransport is the transport of a stdio or docker server.
func childTransport(r io.ReadCloser, w io.WriteCloser, limit int64) *mcp.IOTransport {
	return &mcp.IOTransport{Reader: &lineLimitReader{r: r, limit: limit}, Writer: w, MaxLineLength: int(limit) + sdkLineSlack}
}

// discoverProtocol is the first protocol version without ping, which
// "server/discover" replaces.
const discoverProtocol = "2026-07-28"

// JSON-RPC codes that say that the connection or the session is gone or that
// a request never reached the server, not that the server answered it.
const (
	// codeConnectionClosed: the connection or the session was lost.
	codeConnectionClosed = -32000
	// codeUnknown: the SDK's code for an error without a code of its own.
	codeUnknown = -32001
	// codeConnClosing: the connection is closing.
	codeConnClosing = -32004
	// codeRejectedByTransport: the transport could not deliver a request.
	codeRejectedByTransport = -32005
)

// PackageInstaller installs a package once and says how to start it.
// *packages.Manager implements it.
type PackageInstaller interface {
	Ensure(ctx context.Context, ref packages.Ref) (packages.Entry, error)
}

// Options configure connections.
type Options struct {
	Logger *slog.Logger
	Clock  clock.Clock
	// Version is announced as client version.
	Version string
	// ChildUID/ChildGID: run stdio children under these ids (both or none).
	ChildUID, ChildGID *uint32
	// Lookup reads MCPortal's own environment for the variables passed to
	// children (PATH, HOME, ...). Defaults to os.LookupEnv.
	Lookup config.LookupFunc
	// Sandbox talks to the Docker socket proxy of the docker sandbox. Nil
	// when MCPORTAL_DOCKER_SANDBOX_URL is not set: docker servers then fail
	// with ErrNoSandbox.
	Sandbox *dockerctl.Client
	// Packages installs the packages of servers with "package" and says how
	// to start them. Nil when there is none: such servers then fail with
	// ErrNoPackages.
	Packages PackageInstaller
	// Grace is how long a stdio child may take to exit after its stdin was
	// closed, and again after SIGTERM, before it is killed. Default 5 s.
	Grace time.Duration
	// MaxResultBytes is the largest answer (one line) that is read from a
	// stdio or docker server. Default DefaultMaxResultBytes.
	MaxResultBytes int64
}

func (o *Options) defaults() {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	if o.Grace <= 0 {
		o.Grace = 5 * time.Second
	}
	if o.MaxResultBytes <= 0 {
		o.MaxResultBytes = DefaultMaxResultBytes
	}
}

// child is what a stdio server runs in: a process or a sandbox container.
type child interface {
	// shutdown ends the child: its input is closed, then it is terminated
	// and finally killed, each step after the grace period. It returns
	// early when ctx is done, after killing the child.
	shutdown(ctx context.Context)
	// stderrText returns the last lines the child wrote to stderr.
	stderrText() string
	// drainStderr waits, for at most wait, until the child's stderr has
	// been read to its end (after shutdown), so that stderrText is
	// complete.
	drainStderr(wait time.Duration)
}

// exitReporter is implemented by a child that can say how it exited.
type exitReporter interface {
	// exitedWithin waits at most wait for the child to exit on its own and
	// describes how it did, or returns "" when it is still running.
	exitedWithin(wait time.Duration) string
}

// Session is an established connection to one upstream server. Its methods
// are safe for concurrent use.
type Session struct {
	cs        *mcp.ClientSession
	clock     clock.Clock
	progress  *progressRouter
	kid       child // nil for HTTP
	scrub     scrubber
	closeIdle func() // closes the idle connections of an HTTP session
	done      chan struct{}
	closing   sync.Once
	closeErr  error

	// calls ends when Close begins, and every running call with it.
	calls    context.Context
	endCalls context.CancelFunc
}

// Connector creates sessions.
type Connector struct {
	opts  Options
	pulls singleflight.Group // of sandbox images, by image
}

// NewConnector returns a Connector.
func NewConnector(opts Options) *Connector {
	opts.defaults()
	return &Connector{opts: opts}
}

// Connect starts or connects to srv and performs the MCP handshake. handshake
// is the budget of all of it together: installing the package, creating and
// starting the container and the handshake itself. For stdio and docker servers
// ctx is also the lifetime of the child, which the budget never is: when ctx is
// cancelled, the child's process group is terminated or its container removed.
func (c *Connector) Connect(ctx context.Context, srv *config.Server, handshake time.Duration) (*Session, error) {
	// start bounds the start only; what lives on after it gets ctx.
	start, cancel := context.WithTimeout(ctx, handshake)
	defer cancel()
	progress := &progressRouter{handlers: map[string]func(){}}
	client := mcp.NewClient(&mcp.Implementation{Name: "mcportal", Version: c.opts.Version}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			progress.touch(req.Params.ProgressToken)
		},
	})
	var (
		transport mcp.Transport
		kid       child
		closeIdle func()
		err       error
	)
	switch srv.Kind {
	case config.KindStdio, config.KindDownload:
		var proc *process
		run := srv
		switch {
		case srv.Kind == config.KindDownload:
			run, err = c.downloadServer(srv)
		case srv.Package != nil:
			run, err = c.fromPackage(ctx, start, srv)
		}
		if err != nil {
			return nil, err
		}
		proc, transport, err = startProcess(ctx, run, c.opts)
		if err != nil {
			return nil, err
		}
		kid = proc
	case config.KindDocker:
		var sb *sandbox
		sb, transport, err = c.startSandbox(ctx, start, srv)
		if err != nil {
			return nil, err
		}
		kid = sb
	case config.KindHTTP:
		transport, closeIdle = httpTransport(srv)
	default:
		return nil, fmt.Errorf("unsupported server kind %q", srv.Kind)
	}
	scrub := newScrubber(srv)
	cs, err := client.Connect(start, transport, nil)
	if err != nil {
		// A child that is gone by itself did not fail because we stopped it.
		var exit string
		if er, ok := kid.(exitReporter); ok && ctx.Err() == nil && start.Err() == nil {
			exit = er.exitedWithin(exitWait)
		}
		if kid != nil {
			// The child never became a session: the whole cleanup gets one
			// grace period instead of one per stop step, so that a hung
			// child cannot block the caller for long. A cancelled ctx (shutdown)
			// still kills the process group at once.
			stopCtx, cancelStop := context.WithTimeout(ctx, c.opts.Grace)
			kid.shutdown(stopCtx)
			cancelStop()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		c.logChildStderr(srv.Name, kid, scrub)
		if start.Err() != nil {
			return nil, fmt.Errorf("handshake: %w", context.DeadlineExceeded)
		}
		// The cause (wrong token, TLS, DNS, a crashed child) is for the
		// operator: it ends up in the log and on the status page, scrubbed
		// of the server's secrets. It is not wrapped, so the error classes
		// that callers test for stay as they are, and the supervisor never
		// hands the text to a bot.
		return nil, fmt.Errorf("%w: handshake failed: %s", ErrTransport, failureCause(scrub, err, exit))
	}
	s := &Session{cs: cs, clock: c.opts.Clock, progress: progress, kid: kid, closeIdle: closeIdle, scrub: scrub, done: make(chan struct{})}
	s.calls, s.endCalls = context.WithCancel(context.WithoutCancel(ctx)) // ended by Close only
	// Ends when the session ends: on Close, on a broken connection or when
	// the child exits.
	go func() {
		_ = cs.Wait() // the reason is irrelevant; Done reports the end
		close(s.done)
	}()
	return s, nil
}

// Bounds of what a failed start tells the operator.
const (
	// exitWait is how long a failed handshake waits for a child whose pipes
	// are gone to be reaped, to report its exit status.
	exitWait = 200 * time.Millisecond
	// stderrDrainWait is how long it waits for the rest of a dead child's
	// stderr.
	stderrDrainWait = 500 * time.Millisecond
	// causeLimit cuts the cause in the error, tailLines and tailLineLimit
	// the stderr in the log.
	causeLimit    = 500
	tailLines     = 10
	tailLineLimit = 300
)

// failureCause is the operator's text for a failed handshake: the error of
// the SDK and, for a child that exited by itself, how it exited. It is
// scrubbed, on one line and short.
func failureCause(scrub scrubber, err error, exit string) string {
	cause := scrub.text(err.Error())
	if exit != "" {
		cause += " (" + exit + ")"
	}
	return clip(oneLine(cause), causeLimit)
}

// logChildStderr writes the last lines a child wrote to stderr before its
// start failed to the log at warn level: without them the operator cannot
// tell a missing package from a wrong password. The lines come from third-
// party code, so they are scrubbed of the server's configured values, cut and
// limited in number.
func (c *Connector) logChildStderr(server string, kid child, scrub scrubber) {
	if kid == nil {
		return
	}
	kid.drainStderr(stderrDrainWait)
	lines := strings.Split(scrub.text(kid.stderrText()), "\n")
	lines = slices.DeleteFunc(lines, func(l string) bool { return strings.TrimSpace(l) == "" })
	lines = lines[max(0, len(lines)-tailLines):]
	log := c.opts.Logger.With("server", server)
	for _, l := range lines {
		log.Warn("child stderr before the failed start", "line", clip(strings.TrimRight(l, "\r"), tailLineLimit))
	}
}

// oneLine joins the lines of s with single spaces.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// clip cuts s to at most limit bytes (on a character boundary) and marks the cut.
func clip(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return strings.ToValidUTF8(s[:limit], "") + "…"
}

// fromPackage returns a copy of srv that runs the executable of its installed
// package. Installing is bounded by start, the start budget; an install that
// takes longer carries on in the background, so that the next start finds it
// done.
func (c *Connector) fromPackage(ctx, start context.Context, srv *config.Server) (*config.Server, error) {
	if c.opts.Packages == nil {
		return nil, fmt.Errorf("start %s: %w", srv.Name, ErrNoPackages)
	}
	entry, err := c.opts.Packages.Ensure(start, *srv.Package)
	if err != nil {
		if start.Err() != nil && ctx.Err() == nil {
			return nil, fmt.Errorf("start %s: package %s is still being installed, try again in a moment: %w", srv.Name, srv.Package.Spec, context.DeadlineExceeded)
		}
		return nil, fmt.Errorf("start %s: %w", srv.Name, err)
	}
	run := *srv
	run.Command = entry.Command
	run.Args = append(slices.Clone(entry.Args), srv.Args...)
	return &run, nil
}

// downloadServer returns a copy of srv that runs MCPortal's own program as the
// download server. It is a child like any other, under the UID of the children:
// it can write only where they can, and it cannot read MCPortal's data.
func (c *Connector) downloadServer(srv *config.Server) (*config.Server, error) {
	if srv.Download == nil {
		return nil, fmt.Errorf("download server %q has no settings", srv.Name)
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", srv.Name, err)
	}
	opts, err := json.Marshal(download.Options{
		Hosts: srv.Download.Hosts, Directories: srv.Download.Directories,
		MaxBytes: int64(srv.Download.MaxMB) << 20, Timeout: time.Duration(srv.Download.TimeoutMinutes) * time.Minute,
	})
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", srv.Name, err)
	}
	run := *srv
	run.Command, run.Args = exe, []string{download.Command}
	run.Env = map[string]string{download.EnvOptions: string(opts)}
	return &run, nil
}

// Done is closed when the session has ended (closed, connection lost or
// child exited).
func (s *Session) Done() <-chan struct{} { return s.done }

// ProcessGroup returns the process group of a stdio server's child, which is
// the PID of the child itself; 0 for HTTP and docker servers, which have no
// local process tree.
func (s *Session) ProcessGroup() int {
	p, ok := s.kid.(*process)
	if !ok {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pgid
}

// Stderr returns the last lines the child wrote to stderr (stdio and docker).
func (s *Session) Stderr() string {
	if s.kid == nil {
		return ""
	}
	return s.kid.stderrText()
}

// untilClosed returns a context for one call: it ends with ctx, with cancel, or
// with errSessionClosed as its cause when the session is closed.
func (s *Session) untilClosed(ctx context.Context) (context.Context, context.CancelCauseFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(s.calls, func() { cancel(errSessionClosed) })
	return ctx, func(cause error) {
		stop()
		cancel(cause)
	}
}

// Tools lists all tools, following pagination.
func (s *Session) Tools(ctx context.Context) ([]*mcp.Tool, error) {
	ctx, cancel := s.untilClosed(ctx)
	defer cancel(nil)
	var out []*mcp.Tool
	for t, err := range s.cs.Tools(ctx, nil) {
		if err != nil {
			return nil, s.classify(ctx, err)
		}
		out = append(out, t)
	}
	return out, nil
}

// Ping checks the connection with a round trip: "ping" on protocol versions
// before 2026-07-28, "server/discover" from then on (which removed ping).
//
// Any JSON-RPC error answer proves that the server is alive, because servers
// need not implement ping and answer -32601 when they do not. Only an error
// that says that the connection or the session is gone, a timeout or a
// transport failure make Ping fail.
func (s *Session) Ping(ctx context.Context) error {
	ctx, cancel := s.untilClosed(ctx)
	defer cancel(nil)
	var err error
	if s.usesDiscover() {
		_, err = s.cs.Discover(ctx, nil)
	} else {
		err = s.cs.Ping(ctx, nil)
	}
	if err == nil {
		return nil
	}
	if ctx.Err() == nil && answered(err) {
		return nil
	}
	return s.classify(ctx, err)
}

// usesDiscover reports whether the negotiated protocol version has no ping.
func (s *Session) usesDiscover() bool {
	res := s.cs.InitializeResult()
	return res != nil && res.ProtocolVersion >= discoverProtocol
}

// answered reports whether err is a JSON-RPC error that the server sent as
// the answer to a request, in contrast to the codes that say that the
// connection or the session is gone.
func answered(err error) bool {
	je, ok := errors.AsType[*jsonrpc.Error](err)
	if !ok {
		return false
	}
	switch je.Code {
	case codeConnectionClosed, codeUnknown, codeConnClosing, codeRejectedByTransport:
		return false
	}
	return true
}

// Call calls a tool. The call is aborted with ErrCallTimeout when neither a
// result nor a progress notification arrives within idle, and with ErrTransport
// when the session is closed.
func (s *Session) Call(ctx context.Context, name string, args any, idle time.Duration) (*mcp.CallToolResult, error) {
	token := s.progress.newToken()
	ctx, cancel := s.untilClosed(ctx)
	defer cancel(nil)
	timer := s.clock.AfterFunc(idle, func() { cancel(ErrCallTimeout) })
	defer timer.Stop()
	s.progress.register(token, func() { timer.Reset(idle) })
	defer s.progress.unregister(token)

	params := &mcp.CallToolParams{Name: name, Arguments: args}
	params.SetProgressToken(token)
	res, err := s.cs.CallTool(ctx, params)
	if err != nil {
		if errors.Is(context.Cause(ctx), ErrCallTimeout) {
			return nil, ErrCallTimeout
		}
		return nil, s.classify(ctx, err)
	}
	return res, nil
}

// Close ends the session and first the calls that still run on it, with
// ErrTransport. A stdio child gets its stdin closed, then SIGTERM to its
// process group, then SIGKILL, each after the grace period. Close returns early
// when ctx is done, after killing the process group.
func (s *Session) Close(ctx context.Context) error {
	s.closing.Do(func() {
		// The SDK waits for the running calls, however long they take.
		s.endCalls()
		closed := make(chan error, 1)
		go func() { closed <- s.cs.Close() }()
		select {
		case err := <-closed:
			if err != nil {
				s.closeErr = errors.New(s.scrub.text(err.Error()))
			}
		case <-ctx.Done():
			// Something still holds the connection, for example a child that
			// does not read its input. The shutdown below kills the child, which
			// breaks the connection and ends the goroutine.
			s.closeErr = fmt.Errorf("close the session: %w", ctx.Err())
		}
		if s.kid != nil {
			s.kid.shutdown(ctx)
		}
		if s.closeIdle != nil {
			s.closeIdle()
		}
	})
	return s.closeErr
}

// classify maps SDK errors to ErrProtocol, ErrRequestTooLarge or ErrTransport. Context errors of
// the caller are returned unchanged; the end of the session is an ErrTransport. The result is built from parts without
// the configured values (see scrubber).
func (s *Session) classify(ctx context.Context, err error) error {
	if errors.Is(context.Cause(ctx), errSessionClosed) {
		return errSessionClosed
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, ErrRequestTooLarge) {
		return ErrRequestTooLarge
	}
	// -32005 is the SDK's "rejected by transport": the request never
	// reached the server.
	if je, ok := errors.AsType[*jsonrpc.Error](err); ok && je.Code != codeRejectedByTransport {
		return s.scrub.classified(ErrProtocol, err)
	}
	return s.scrub.classified(ErrTransport, err)
}

// progressRouter maps progress tokens of running calls to their timeout
// reset functions.
type progressRouter struct {
	mu       sync.Mutex
	handlers map[string]func()
	next     atomic.Uint64
}

func (p *progressRouter) newToken() string {
	return "mcportal-" + strconv.FormatUint(p.next.Add(1), 10)
}

func (p *progressRouter) register(token string, f func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.handlers[token] = f
}

func (p *progressRouter) unregister(token string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.handlers, token)
}

func (p *progressRouter) touch(token any) {
	key, ok := token.(string)
	if !ok {
		return
	}
	p.mu.Lock()
	f := p.handlers[key]
	p.mu.Unlock()
	if f != nil {
		f()
	}
}
