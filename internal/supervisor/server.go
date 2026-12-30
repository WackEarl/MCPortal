package supervisor

import (
	"sync"
	"time"

	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
)

// server is the shared handle of one actor. The fields under mu are a view
// for readers; only the actor writes them, except cfg (see setConfig).
type server struct {
	name string
	// key and lazy are set for an instance of a template: key is its place
	// in Supervisor.insts, lazy says that it connects only on a call and
	// sleeps when idle, like an on-demand server.
	key    string
	lazy   bool
	cmds   chan any      // commands to the actor (unbuffered)
	done   chan struct{} // closed when the actor has ended
	cancel context.CancelFunc
	run    <-chan struct{} // closed when the supervisor stops, see stopped

	mu         sync.Mutex
	cfg        *config.Server
	status     Status
	tools      []*mcp.Tool
	toolsKnown bool
	pgid       int       // process group of the running stdio child, 0 if none
	since      time.Time // when the current session came up
	lastError  string    // why the last start failed or the connection was lost
}

func (s *server) info() Info {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Info{Name: s.name, Config: s.cfg, Status: s.status, Tools: s.tools, ToolsKnown: s.toolsKnown}
}

// setSince records when the current session came up (zero: none).
func (s *server) setSince(t time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.since = t
}

// setLastError records why the last start failed or the connection was lost.
func (s *server) setLastError(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastError = msg
}

// state returns the process group, the time the session came up and the last
// error.
func (s *server) state() (int, time.Time, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pgid, s.since, s.lastError
}

// setProcessGroup records the process group of the running child (0: none).
func (s *server) setProcessGroup(pgid int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pgid = pgid
}

func (s *server) setStatus(st Status) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = st
}

func (s *server) setTools(tools []*mcp.Tool, known bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tools, s.toolsKnown = tools, known
}

// setConfig publishes the config that Info returns. For a change without a
// restart Supervisor.apply (for an instance: Supervisor.update) calls it before
// it sends the reloadCmd, so that it does not wait for a busy actor. For a
// restart the actor calls it when it takes the reloadCmd: the config and the
// session change together (see apply).
func (s *server) setConfig(cfg *config.Server) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = cfg
}

// send delivers a command unless ctx is done or the actor has ended.
func (s *server) send(ctx context.Context, cmd any) error {
	select {
	case s.cmds <- cmd:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-s.done:
		return s.stopped()
	}
}

// stopped says why the actor ended or is ending: with the supervisor, or alone
// because a reload took the server away.
func (s *server) stopped() error {
	select {
	case <-s.run:
		return ErrStopped
	default:
		return ErrServerRemoved
	}
}

type acquireResult struct {
	lease *lease
	conn  Conn
	tools []*mcp.Tool
	err   error
}

type (
	acquireCmd struct{ reply chan acquireResult } // reply has capacity 1
	releaseCmd struct {
		lease  *lease
		failed bool
	}
	sleepCmd   struct{ reply chan error }
	prewarmCmd struct{}
	reloadCmd  struct {
		cfg     *config.Server
		restart bool
		// done is set for a restart: the actor publishes cfg and closes done
		// once the old session is out of service (it may still be ending).
		done chan struct{}
	}
)

// acquire returns a usable session, starting the server if needed. The
// caller must release the lease. If ctx ends first, a lease handed out
// later is released in the background.
func (s *server) acquire(ctx context.Context) (acquireResult, error) {
	reply := make(chan acquireResult, 1)
	if err := s.send(ctx, acquireCmd{reply: reply}); err != nil {
		return acquireResult{}, err
	}
	select {
	case r := <-reply:
		return r, r.err
	case <-ctx.Done():
		// Ends when the actor answers, which it does for every waiter,
		// at the latest on shutdown.
		go s.abandon(reply)
		return acquireResult{}, ctx.Err()
	}
}

func (s *server) abandon(reply <-chan acquireResult) {
	select {
	case r := <-reply:
		if r.lease != nil {
			s.release(r.lease, false)
		}
	case <-s.done:
	}
}

// release returns a lease. It does not take a context: it is cleanup and
// ends at the latest when the actor ends.
func (s *server) release(l *lease, failed bool) {
	select {
	case s.cmds <- releaseCmd{lease: l, failed: failed}:
	case <-s.done:
	}
}
