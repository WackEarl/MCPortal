package upstream

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/testutil/fakedocker"
)

// closeWithin closes s with a context of d and fails when Close does not come
// back soon after its end.
func closeWithin(t *testing.T, s *Session, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Close(ctx) // the test looks at what is left behind
	}()
	select {
	case <-done:
	case <-time.After(d + 5*time.Second):
		t.Fatalf("Close() with a context of %v has not returned", d)
	}
}

// closeEarly closes s with a context of 30 s and fails when Close uses up much
// of it, as it does when it waits for the running calls.
func closeEarly(t *testing.T, s *Session) {
	t.Helper()
	start := time.Now()
	closeWithin(t, s, 30*time.Second)
	if took := time.Since(start); took > 15*time.Second {
		t.Errorf("Close() took %v, want it to return long before its context ends", took)
	}
}

// wantClosed waits for the end of a call that Close ended.
func wantClosed(t *testing.T, errc <-chan error) {
	t.Helper()
	select {
	case err := <-errc:
		if !errors.Is(err, ErrTransport) || errors.Is(err, context.Canceled) || errors.Is(err, ErrCallTimeout) {
			t.Errorf("error of the running call = %v, want only ErrTransport", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the running call did not end")
	}
}

// startSlow starts a call that reports progress for a minute and waits for its
// first progress.
func startSlow(t *testing.T, s *Session) <-chan error {
	t.Helper()
	errc := make(chan error, 1)
	go func() {
		_, err := s.Call(t.Context(), "slow", map[string]any{"ms": 60000, "progress": true}, time.Minute)
		errc <- err
	}()
	waitFor(t, "the call to run", func() bool {
		s.progress.mu.Lock()
		defer s.progress.mu.Unlock()
		return len(s.progress.handlers) == 1
	})
	time.Sleep(100 * time.Millisecond) // a few progress messages
	return errc
}

func TestCloseEndsRunningCall(t *testing.T) {
	t.Run("process", func(t *testing.T) {
		s := connect(t.Context(), t, stdioServer(nil), Options{})
		pid := s.ProcessGroup()
		errc := startSlow(t, s)
		closeEarly(t, s)
		if alive(pid) {
			t.Error("the process runs after Close")
		}
		wantClosed(t, errc)
		if _, err := s.Call(t.Context(), "echo", map[string]any{"text": "x"}, time.Second); !errors.Is(err, ErrTransport) {
			t.Errorf("Call() after Close error = %v, want ErrTransport", err)
		}
		if err := s.Ping(t.Context()); !errors.Is(err, ErrTransport) {
			t.Errorf("Ping() after Close error = %v, want ErrTransport", err)
		}
		if _, err := s.Tools(t.Context()); !errors.Is(err, ErrTransport) {
			t.Errorf("Tools() after Close error = %v, want ErrTransport", err)
		}
	})
	t.Run("sandbox", func(t *testing.T) {
		d := fakedocker.New(t)
		d.AddImage(sandboxImage)
		s := connect(t.Context(), t, sandboxServer(), sandboxOpts(d))
		errc := startSlow(t, s)
		closeEarly(t, s)
		if names := d.Names(); len(names) != 0 {
			t.Errorf("containers after Close = %v, want none", names)
		}
		wantClosed(t, errc)
	})
}

// A server that does not read its input blocks the write of a call, which no
// context ends. The end of the close context still stops the server.
func TestCloseEndsRunningCallThatCannotBeSent(t *testing.T) {
	args := map[string]any{"text": strings.Repeat("x", 256<<10)} // more than a pipe holds
	call := func(t *testing.T, s *Session) <-chan error {
		t.Helper()
		errc := make(chan error, 1)
		go func() {
			_, err := s.Call(t.Context(), "echo", args, time.Minute)
			errc <- err
		}()
		time.Sleep(500 * time.Millisecond) // until the write blocks
		return errc
	}
	t.Run("process", func(t *testing.T) {
		s := connect(t.Context(), t, stdioServer(nil), Options{})
		pid := s.ProcessGroup()
		if err := syscall.Kill(-pid, syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		errc := call(t, s)
		closeWithin(t, s, 500*time.Millisecond)
		if alive(pid) {
			t.Error("the process runs after Close")
		}
		wantClosed(t, errc)
	})
	t.Run("sandbox", func(t *testing.T) {
		var stuck atomic.Bool
		d := fakedocker.New(t)
		d.AddImage(sandboxImage)
		d.Program = func(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) {
			fakedocker.MCPProgram(ctx, readerFunc(func(p []byte) (int, error) {
				if stuck.Load() {
					<-ctx.Done()
					return 0, ctx.Err()
				}
				return stdin.Read(p)
			}), stdout, stderr)
		}
		s := connect(t.Context(), t, sandboxServer(), sandboxOpts(d))
		stuck.Store(true)
		// Fill the buffers of the connection first; empty lines mean nothing.
		go func() { _, _ = s.kid.(*sandbox).stream.Write(bytes.Repeat([]byte("\n"), 32<<20)) }()
		errc := call(t, s)
		closeWithin(t, s, 500*time.Millisecond)
		if names := d.Names(); len(names) != 0 {
			t.Errorf("containers after Close = %v, want none", names)
		}
		wantClosed(t, errc)
	})
}

// A call whose caller gives up keeps the caller's error.
func TestCloseKeepsTheCallersError(t *testing.T) {
	s := connect(t.Context(), t, stdioServer(nil), Options{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	closeWithin(t, s, 3*time.Second)
	if err := s.classify(ctx, errors.New("x")); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }
