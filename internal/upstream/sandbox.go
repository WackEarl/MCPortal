package upstream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/dockerctl"
)

// SandboxPrefix starts the name of every sandbox container.
const SandboxPrefix = "mcportal-sandbox-"

// cleanupTimeout bounds stopping and removing a sandbox container once the
// caller's context is done: leaving the container behind is worse than a
// short wait.
const cleanupTimeout = 15 * time.Second

// pullTimeout bounds the pull of a sandbox image, which outlives the start
// that asked for it.
const pullTimeout = 30 * time.Minute

// sandbox is a stdio server in a locked-down container, reached over the
// attached standard streams of the container.
type sandbox struct {
	client *dockerctl.Client
	name   string // for the log only
	id     string // what every request uses: the name may belong to a later container
	stream *dockerctl.Stream
	grace  time.Duration
	stderr *ringBuffer
	log    *slog.Logger

	once    sync.Once
	stopped chan struct{} // closed when the container is gone
}

// SandboxName is the container name of a server's sandbox.
func SandboxName(server string) string { return SandboxPrefix + server }

// sandboxSpec builds the container description of srv. The environment of
// the container is the server's own env and nothing of MCPortal's.
func sandboxSpec(srv *config.Server) dockerctl.SandboxSpec {
	env := make([]string, 0, len(srv.Env))
	for _, k := range slices.Sorted(maps.Keys(srv.Env)) {
		env = append(env, k+"="+srv.Env[k])
	}
	return dockerctl.SandboxSpec{
		Name:        SandboxName(srv.Name),
		Server:      srv.Name,
		Image:       srv.Sandbox.Image,
		Args:        srv.Args,
		Env:         env,
		Network:     srv.Sandbox.Network,
		MemoryBytes: srv.Sandbox.MemoryBytes,
		User:        srv.Sandbox.User,
		NanoCPUs:    srv.Sandbox.NanoCPUs,
	}
}

// startSandbox creates and starts the container of srv and attaches to its
// standard streams. ctx is the lifetime of the container: when it is
// cancelled, the container is removed. start is ctx with the start budget and
// bounds only the requests that start it; when it ends them, the error is a
// context.DeadlineExceeded that names the step.
func (c *Connector) startSandbox(ctx, start context.Context, srv *config.Server) (*sandbox, mcp.Transport, error) {
	opts := c.opts
	if opts.Sandbox == nil {
		return nil, nil, ErrNoSandbox
	}
	if srv.Sandbox == nil {
		return nil, nil, fmt.Errorf("docker server %q has no sandbox settings", srv.Name)
	}
	client := opts.Sandbox
	spec := sandboxSpec(srv)
	log := opts.Logger.With("server", srv.Name)

	// failed is the error of a failed step. The budget closes the connection
	// of an attach, so the cause alone does not always say that it ran out.
	failed := func(step string, err error) error {
		if ctx.Err() == nil && errors.Is(start.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("start budget ran out while %s container %q: %w", step, spec.Name, context.DeadlineExceeded)
		}
		return err
	}

	// A container of an earlier run (crash, kill -9) is removed, but only a
	// container that MCPortal itself created for this server.
	leftover, labels, err := client.Labels(start, spec.Name)
	switch {
	case err == nil:
		if labels[dockerctl.LabelSandbox] != srv.Name {
			return nil, nil, fmt.Errorf("container %q exists and is not the sandbox of server %q; remove or rename it", spec.Name, srv.Name)
		}
		log.Warn("removing a sandbox container left over from an earlier run", "container", spec.Name)
		if err := client.Remove(start, leftover); err != nil {
			return nil, nil, failed("removing the left-over", err)
		}
	case !errors.Is(err, dockerctl.ErrNoSuchContainer):
		return nil, nil, failed("looking for a left-over", err)
	}

	id, err := client.CreateSandbox(start, spec)
	if errors.Is(err, dockerctl.ErrNoSuchImage) {
		if perr := c.pullImage(ctx, start, spec.Image, log); perr != nil {
			return nil, nil, perr
		}
		id, err = client.CreateSandbox(start, spec)
	}
	if err != nil {
		if start.Err() != nil {
			// Docker may have created it without us learning its ID.
			removeAbandoned(ctx, client, srv.Name, log)
		}
		return nil, nil, failed("creating", err)
	}

	sb := &sandbox{
		client: client, name: spec.Name, id: id, grace: opts.Grace, log: log,
		stderr: newRingBuffer(stderrLimit), stopped: make(chan struct{}),
	}
	// Attach before start, so that nothing the container writes is lost.
	sb.stream, err = client.Attach(start, id, &stderrLog{ring: sb.stderr, log: log, scrub: newScrubber(srv)})
	if err != nil {
		sb.removeNow(ctx)
		return nil, nil, failed("attaching to", fmt.Errorf("container %q: %w", spec.Name, err))
	}
	if _, err := client.Start(start, id); err != nil {
		_ = sb.stream.Close()
		sb.removeNow(ctx)
		return nil, nil, failed("starting", fmt.Errorf("container %q: %w", spec.Name, err))
	}
	// The container lives as long as ctx.
	go func() {
		select {
		case <-ctx.Done():
			sb.shutdown(ctx)
		case <-sb.stopped:
		}
	}()
	return sb, childTransport(sandboxReader{sb.stream}, sandboxWriter{sb.stream}, opts.MaxResultBytes), nil
}

// pullImage pulls image, once for all starts that need it at the same time,
// and waits for it until start ends. The pull belongs to MCPortal, not to the
// caller: Docker aborts a pull whose request is closed, so a large image would
// never arrive if it ended with the start budget, a sleep or a reload.
func (c *Connector) pullImage(ctx, start context.Context, image string, log *slog.Logger) error {
	done := c.pulls.DoChan(image, func() (any, error) {
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pullTimeout)
		defer cancel()
		log.Info("pulling the sandbox image", "image", image)
		err := c.opts.Sandbox.PullImage(pctx, image)
		if err != nil {
			log.Warn("pulling the sandbox image failed", "image", image, "error", err.Error())
		} else {
			log.Info("pulled the sandbox image", "image", image)
		}
		return nil, err
	})
	select {
	case r := <-done:
		if r.Err != nil {
			return fmt.Errorf("image %s is not on the Docker host and pulling it failed (pull it by hand or let the sandbox proxy allow IMAGES and POST): %w", image, r.Err)
		}
		return nil
	case <-start.Done():
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("image %s is still being pulled, try again in a moment: %w", image, start.Err())
	}
}

// sandboxReader and sandboxWriter close only their own direction: closing
// the writer is the end of the container's stdin (like a closed pipe), the
// container itself is stopped by shutdown.
type sandboxReader struct{ s *dockerctl.Stream }

func (r sandboxReader) Read(p []byte) (int, error) { return r.s.Read(p) }
func (r sandboxReader) Close() error               { return r.s.CloseRead() }

type sandboxWriter struct{ s *dockerctl.Stream }

func (w sandboxWriter) Write(p []byte) (int, error) { return w.s.Write(p) }
func (w sandboxWriter) Close() error                { return w.s.CloseWrite() }

// removeAbandoned removes the sandbox of server after a create that was given
// up, if it exists and is ours. It returns before the start does, so that no
// later start of the server can be in the way. A container that appears only
// afterwards is removed by the next start, as a left-over.
func removeAbandoned(ctx context.Context, client *dockerctl.Client, server string, log *slog.Logger) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	name := SandboxName(server)
	id, labels, err := client.Labels(cctx, name)
	switch {
	case errors.Is(err, dockerctl.ErrNoSuchContainer):
		return
	case err == nil && labels[dockerctl.LabelSandbox] != server:
		return
	case err == nil:
		err = client.Remove(cctx, id)
	}
	if err != nil {
		log.Warn("removing the sandbox container failed", "container", name, "error", err.Error())
	}
}

// removeNow removes the container after a failed start.
func (s *sandbox) removeNow(ctx context.Context) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if err := s.client.Remove(cctx, s.id); err != nil {
		s.log.Warn("removing the sandbox container failed", "container", s.name, "error", err.Error())
	}
}

// shutdown implements child: stdin is closed so that a well-behaved server
// exits, then Docker stops the container (SIGTERM, SIGKILL after the grace
// period), and finally it is removed. With ctx done, the container is
// removed (killed) at once. It is safe to call more than once.
func (s *sandbox) shutdown(ctx context.Context) {
	s.once.Do(func() {
		defer close(s.stopped)
		grace := s.grace
		if deadline, ok := ctx.Deadline(); ok {
			grace = min(grace, time.Until(deadline)/3)
		}
		_ = s.stream.CloseWrite() // the server sees EOF on stdin
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if ctx.Err() == nil {
			t := time.NewTimer(max(grace, 0))
			select {
			case <-s.stream.Done():
			case <-ctx.Done():
			case <-t.C:
			}
			t.Stop()
		}
		if ctx.Err() == nil {
			select {
			case <-s.stream.Done():
			default:
				if err := s.client.Stop(cctx, s.id, max(grace, time.Second)); err != nil {
					s.log.Warn("stopping the sandbox container failed", "container", s.name, "error", err.Error())
				}
			}
		}
		_ = s.stream.Close()
		if err := s.client.Remove(cctx, s.id); err != nil {
			s.log.Warn("removing the sandbox container failed", "container", s.name, "error", err.Error())
		}
	})
	<-s.stopped
}

func (s *sandbox) stderrText() string { return s.stderr.String() }

// drainStderr implements child: the stream is done when the demultiplexer
// has passed on everything the container wrote.
func (s *sandbox) drainStderr(wait time.Duration) {
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-s.stream.Done():
	case <-t.C:
	}
}

// stderrLog keeps the container's standard error in the ring buffer and logs
// it line by line at debug level, like the stderr of a child process.
type stderrLog struct {
	ring     *ringBuffer
	log      *slog.Logger
	scrub    scrubber
	buf      []byte
	skipping bool // the rest of a line that was too long
}

func (w *stderrLog) Write(p []byte) (int, error) {
	_, _ = w.ring.Write(p) // cannot fail
	for _, b := range p {
		switch {
		case b == '\n':
			if !w.skipping {
				w.emit(false)
			}
			w.skipping = false
		case w.skipping:
		default:
			w.buf = append(w.buf, b)
			if len(w.buf) >= stderrLineLimit {
				w.emit(true)
				w.skipping = true
			}
		}
	}
	return len(p), nil
}

func (w *stderrLog) emit(truncated bool) {
	line := bytes.ToValidUTF8(w.buf, nil)
	w.log.Debug("child stderr", "line", w.scrub.text(string(line)), "truncated", truncated)
	w.buf = w.buf[:0]
}

var _ io.Writer = (*stderrLog)(nil)
