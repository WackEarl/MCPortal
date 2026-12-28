package upstream

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/harden"
)

// noDump makes MCPortal non-dumpable before the first child exists, once.
var noDump = sync.OnceValue(harden.NoDump)

// childEnvVars are taken from MCPortal's environment. Everything else, in
// particular the secrets used for ${VAR} substitution, stays private.
var childEnvVars = []string{
	"PATH", "HOME", "LANG", "LC_ALL", "TZ", "TMPDIR",
	"XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME",
	"NPM_CONFIG_CACHE", "npm_config_cache",
	"UV_CACHE_DIR", "UV_PYTHON_INSTALL_DIR", "UV_PYTHON", "UV_TOOL_DIR",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS",
}

// ChildEnv builds the environment of a stdio child: the allowed variables of
// MCPortal's own environment plus the server's env (which wins).
func ChildEnv(lookup config.LookupFunc, serverEnv map[string]string) []string {
	env := map[string]string{}
	for _, k := range childEnvVars {
		if v, ok := lookup(k); ok {
			env[k] = v
		}
	}
	maps.Copy(env, serverEnv)
	out := make([]string, 0, len(env))
	for _, k := range slices.Sorted(maps.Keys(env)) {
		out = append(out, k+"="+env[k])
	}
	return out
}

// stderrLimit bounds the kept stderr of a child; stderrLineLimit the part of
// one line that is logged.
const (
	stderrLimit     = 16 << 10
	stderrLineLimit = 4 << 10
)

type process struct {
	cmd    *exec.Cmd
	grace  time.Duration
	exited chan struct{}
	// exitErr is how the child exited; valid once exited is closed.
	exitErr error
	// stderrDone is closed when the stderr reader has seen the end of the
	// pipe.
	stderrDone chan struct{}
	stderr     *ringBuffer
	kill       func(pid int, sig syscall.Signal) error // syscall.Kill; replaced in tests

	// mu guards pgid. It is held from before Start until pgid is set,
	// because exec runs the cancel hook concurrently with Start.
	mu   sync.Mutex
	pgid int // 0 until the child has started
}

func startProcess(ctx context.Context, srv *config.Server, opts Options) (*process, mcp.Transport, error) {
	lookup := opts.Lookup
	if lookup == nil {
		lookup = os.LookupEnv
	}
	// A child under MCPortal's own UID must not read /proc/<ppid>/environ,
	// where the secrets of ${VAR} substitution live. Refuse to start rather
	// than run a child that could.
	if err := noDump(); err != nil {
		return nil, nil, fmt.Errorf("harden process before starting %s: %w", srv.Name, err)
	}
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, nil, fmt.Errorf("pipe: %w", err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		closeAll(stdinR, stdinW)
		return nil, nil, fmt.Errorf("pipe: %w", err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		closeAll(stdinR, stdinW, stdoutR, stdoutW)
		return nil, nil, fmt.Errorf("pipe: %w", err)
	}
	// The command line comes from the operator's config. ctx is the
	// lifetime of the child: on cancellation the whole process group gets
	// SIGTERM, and SIGKILL after the grace period.
	cmd := exec.CommandContext(ctx, srv.Command, srv.Args...) //nolint:gosec // G204: command from the operator's config
	cmd.Env = ChildEnv(lookup, srv.Env)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdinR, stdoutW, stderrW
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if opts.ChildUID != nil && opts.ChildGID != nil {
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: *opts.ChildUID, Gid: *opts.ChildGID, Groups: []uint32{}}
	}
	p := &process{cmd: cmd, grace: opts.Grace, exited: make(chan struct{}), stderrDone: make(chan struct{}), stderr: newRingBuffer(stderrLimit), kill: syscall.Kill}
	cmd.Cancel = func() error { return p.signal(syscall.SIGTERM) }
	cmd.WaitDelay = opts.Grace
	p.mu.Lock()
	if err := cmd.Start(); err != nil {
		p.mu.Unlock()
		closeAll(stdinR, stdinW, stdoutR, stdoutW, stderrR, stderrW)
		return nil, nil, fmt.Errorf("start %s: %w", srv.Name, errors.Unwrap(err))
	}
	p.pgid = cmd.Process.Pid
	p.mu.Unlock()
	// The child holds its own copies now.
	closeAll(stdinR, stdoutW, stderrW)

	log := opts.Logger.With("server", srv.Name)
	// Reaper: ends when the child exits. Afterwards the rest of the process
	// group (grandchildren) is killed so that nothing is left behind.
	go func() {
		err := cmd.Wait()
		_ = p.signal(syscall.SIGKILL) // the group may already be gone
		if err != nil {
			log.Debug("child exited", "error", err.Error())
		}
		p.exitErr = err
		close(p.exited)
	}()
	// Stderr reader: ends at EOF, i.e. when the last process of the group
	// that holds the pipe has exited. It always drains the pipe: a child
	// blocks on a full pipe and dies on SIGPIPE when the read end closes.
	scrub := newScrubber(srv)
	go func() {
		defer close(p.stderrDone)
		defer stderrR.Close()
		lines := bufio.NewReaderSize(io.TeeReader(stderrR, p.stderr), stderrLineLimit)
		for {
			line, long, err := lines.ReadLine()
			if err != nil {
				return
			}
			log.Debug("child stderr", "line", scrub.text(string(line)), "truncated", long)
			for long && err == nil { // skip the rest of a long line
				_, long, err = lines.ReadLine()
			}
			if err != nil {
				return
			}
		}
	}()
	return p, childTransport(stdoutR, stdinW, opts.MaxResultBytes), nil
}

func closeAll(files ...*os.File) {
	for _, f := range files {
		_ = f.Close() // cleanup after a failed start
	}
}

func (p *process) signal(sig syscall.Signal) error {
	p.mu.Lock()
	pgid := p.pgid
	p.mu.Unlock()
	if pgid <= 0 {
		// Not started (yet): kill(0, sig) would signal our own process group.
		return nil
	}
	err := p.kill(-pgid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

// stop waits for the child to exit after its stdin was closed, then sends
// SIGTERM and finally SIGKILL to the process group. With a deadline on ctx
// the steps are shortened so that all of them fit; when ctx is done the
// group is killed immediately.
func (p *process) stop(ctx context.Context, grace time.Duration) {
	if deadline, ok := ctx.Deadline(); ok {
		grace = min(grace, time.Until(deadline)/3)
	}
	steps := []syscall.Signal{0, syscall.SIGTERM, syscall.SIGKILL}
	for _, sig := range steps {
		if sig != 0 {
			_ = p.signal(sig) // ESRCH is handled; nothing else is actionable
		}
		t := time.NewTimer(grace)
		select {
		case <-p.exited:
			t.Stop()
			return
		case <-ctx.Done():
			t.Stop()
			_ = p.signal(syscall.SIGKILL)
			<-p.exited
			return
		case <-t.C:
		}
	}
	<-p.exited
}

// shutdown implements child.
func (p *process) shutdown(ctx context.Context) { p.stop(ctx, p.grace) }

func (p *process) stderrText() string { return p.stderr.String() }

// drainStderr implements child.
func (p *process) drainStderr(wait time.Duration) {
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-p.stderrDone:
	case <-t.C:
	}
}

// exitedWithin implements exitReporter.
func (p *process) exitedWithin(wait time.Duration) string {
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-p.exited:
	case <-t.C:
		return ""
	}
	if p.exitErr == nil {
		return "the child exited with status 0"
	}
	return "the child exited: " + p.exitErr.Error()
}

// ringBuffer keeps the last limit bytes written to it.
type ringBuffer struct {
	mu    sync.Mutex
	limit int
	buf   []byte
}

func newRingBuffer(limit int) *ringBuffer { return &ringBuffer{limit: limit} }

func (r *ringBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, p...)
	if over := len(r.buf) - r.limit; over > 0 {
		r.buf = slices.Clone(r.buf[over:])
	}
	return len(p), nil
}

func (r *ringBuffer) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.ToValidUTF8(string(r.buf), "")
}
