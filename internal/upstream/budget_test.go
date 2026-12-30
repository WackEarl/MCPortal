package upstream

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/dockerctl"
	"github.com/WackEarl/mcportal/internal/testutil/fakedocker"
)

// connectWithin runs Connect and fails the test when it takes so long that the
// budget evidently did not end it.
func connectWithin(ctx context.Context, t *testing.T, c *Connector, srv *config.Server, budget time.Duration) (*Session, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	guard := time.AfterFunc(5*time.Second, cancel)
	start := time.Now()
	s, err := c.Connect(ctx, srv, budget)
	guard.Stop()
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("Connect() took %v, want it ended by the budget of %v", took, budget)
	}
	return s, err
}

func TestStartBudgetHungProxy(t *testing.T) {
	for op, step := range map[string]string{
		fakedocker.Inspect: "looking for a left-over",
		fakedocker.Create:  "creating",
		fakedocker.Attach:  "attaching to",
		fakedocker.Start:   "starting",
	} {
		t.Run(op, func(t *testing.T) {
			d := fakedocker.New(t)
			d.AddImage(sandboxImage)
			d.HangAt(op, nil)
			c := NewConnector(sandboxOpts(d))
			_, err := connectWithin(t.Context(), t, c, sandboxServer(), 200*time.Millisecond)
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), step) {
				t.Errorf("Connect() error = %v, want a deadline error naming %q", err, step)
			}
			if names := d.Names(); len(names) != 0 {
				t.Errorf("containers after the failed start = %v, want none", names)
			}
			d.HangAt("", nil)
			s, err := c.Connect(t.Context(), sandboxServer(), 10*time.Second)
			if err != nil {
				t.Fatalf("next Connect() error = %v", err)
			}
			_ = s.Close(t.Context())
		})
	}
}

// A create that is cancelled (sleep, reload, shutdown) may have happened too.
func TestStartBudgetCancelledCreate(t *testing.T) {
	d := fakedocker.New(t)
	d.AddImage(sandboxImage)
	d.HangAt(fakedocker.Create, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for len(d.Names()) == 0 && ctx.Err() == nil {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()
	_, err := NewConnector(sandboxOpts(d)).Connect(ctx, sandboxServer(), 30*time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Connect() error = %v, want context.Canceled", err)
	}
	if names := d.Names(); len(names) != 0 {
		t.Errorf("containers after the cancelled start = %v, want none", names)
	}
}

// The cleanup after an abandoned create removes only our own container.
func TestStartBudgetLeavesForeignContainer(t *testing.T) {
	for name, labels := range map[string]map[string]string{
		"no labels":    nil,
		"other server": {dockerctl.LabelSandbox: "someone-else"},
	} {
		t.Run(name, func(t *testing.T) {
			d := fakedocker.New(t)
			d.AddImage(sandboxImage)
			// The name is taken between the inspect and the create.
			d.HangAt(fakedocker.Create, func() { d.AddContainer(SandboxName("box"), labels) })
			_, err := connectWithin(t.Context(), t, NewConnector(sandboxOpts(d)), sandboxServer(), 200*time.Millisecond)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Connect() error = %v, want a deadline error", err)
			}
			if _, ok := d.Container(SandboxName("box")); !ok || len(d.Removed()) != 0 {
				t.Error("the foreign container was removed")
			}
		})
	}
}

func pulls(d *fakedocker.Server) int {
	n := 0
	for _, c := range d.Calls() {
		if c == "POST /images/create" {
			n++
		}
	}
	return n
}

func TestStartBudgetPullCarriesOn(t *testing.T) {
	d := fakedocker.New(t)
	release := d.GatePulls()
	var logs lockedBuffer
	opts := sandboxOpts(d)
	opts.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	c := NewConnector(opts)

	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			_, err := connectWithin(t.Context(), t, c, sandboxServer(), 200*time.Millisecond)
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "still being pulled") {
				t.Errorf("Connect() error = %v, want a deadline error saying the pull is still running", err)
			}
		})
	}
	wg.Wait()
	if n := pulls(d); n != 1 {
		t.Errorf("pulls = %d, want one for both starts", n)
	}
	release()
	waitFor(t, "the pull to finish", func() bool { return strings.Contains(logs.String(), "pulled the sandbox image") })
	s, err := c.Connect(t.Context(), sandboxServer(), 10*time.Second)
	if err != nil {
		t.Fatalf("Connect() after the pull error = %v", err)
	}
	_ = s.Close(t.Context())
	if n := pulls(d); n != 1 {
		t.Errorf("pulls = %d, want no further one", n)
	}
}

// A sleep or a reload ends the context of the session that asked for the pull,
// not the pull: Docker would throw away what it has loaded so far.
func TestPullSurvivesCancel(t *testing.T) {
	d := fakedocker.New(t)
	release := d.GatePulls()
	c := NewConnector(sandboxOpts(d))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	errc := make(chan error, 1)
	go func() {
		_, err := c.Connect(ctx, sandboxServer(), 30*time.Second)
		errc <- err
	}()
	waitFor(t, "the pull to start", func() bool { return pulls(d) == 1 })
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Connect() error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Connect() waits for the pull after its context was cancelled")
	}
	// Were the pull tied to ctx, its request would end now.
	time.Sleep(100 * time.Millisecond)
	release()
	waitFor(t, "the pull to finish", func() bool { return d.HasImage(sandboxImage) })
	if n := pulls(d); n != 1 {
		t.Errorf("pulls = %d, want 1", n)
	}
}

// A pull that fails after its caller gave up is still logged.
func TestStartBudgetLatePullFailureIsLogged(t *testing.T) {
	d := fakedocker.New(t)
	d.PullError = "manifest unknown"
	release := d.GatePulls()
	var logs lockedBuffer
	opts := sandboxOpts(d)
	opts.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	_, err := connectWithin(t.Context(), t, NewConnector(opts), sandboxServer(), 200*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Connect() error = %v, want a deadline error", err)
	}
	release()
	waitFor(t, "the warning", func() bool {
		out := logs.String()
		return strings.Contains(out, "level=WARN") && strings.Contains(out, "manifest unknown")
	})
}

// The start budget is never the lifetime of the session.
func TestStartBudgetIsNotTheSessionLifetime(t *testing.T) {
	d := fakedocker.New(t)
	d.AddImage(sandboxImage)
	for name, tc := range map[string]struct {
		srv  *config.Server
		opts Options
	}{
		"stdio":  {stdioServer(nil), Options{Lookup: testLookup}},
		"docker": {sandboxServer(), sandboxOpts(d)},
	} {
		t.Run(name, func(t *testing.T) {
			const budget = 3 * time.Second
			start := time.Now()
			s, err := NewConnector(tc.opts).Connect(t.Context(), tc.srv, budget)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close(t.Context()) }()
			time.Sleep(time.Until(start.Add(budget + 500*time.Millisecond)))
			res, err := s.Call(t.Context(), "echo", map[string]any{"text": "hi"}, 5*time.Second)
			if err != nil || resultText(t, res) != "hi" {
				t.Errorf("Call() after the start budget = %v, %v", res, err)
			}
		})
	}
}
