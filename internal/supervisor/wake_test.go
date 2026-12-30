package supervisor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/dockerctl"
)

// fakeContainers records container operations.
type fakeContainers struct {
	mu       sync.Mutex
	running  map[string]bool
	ops      []string
	startErr map[string]error
	// startLost lists containers whose start is carried out but whose
	// answer is lost: Start reports started together with the error.
	startLost map[string]bool
	// stopGate, when set, blocks every stop until it is closed.
	stopGate chan struct{}
	// runningErr makes Running fail for a container.
	runningErr map[string]error
}

func (f *fakeContainers) Running(_ context.Context, name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running[name], f.runningErr[name]
}

func (f *fakeContainers) set(name string, running bool, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running[name] = running
	f.runningErr = map[string]error{name: err}
}

func newFakeContainers(running ...string) *fakeContainers {
	f := &fakeContainers{running: map[string]bool{}, startErr: map[string]error{}}
	for _, n := range running {
		f.running[n] = true
	}
	return f
}

func (f *fakeContainers) Start(_ context.Context, name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.startLost[name] {
		f.running[name] = true
		f.ops = append(f.ops, "start-lost "+name)
		return true, errBoom
	}
	if err := f.startErr[name]; err != nil {
		f.ops = append(f.ops, "start-failed "+name)
		return false, err
	}
	if f.running[name] {
		f.ops = append(f.ops, "adopt "+name)
		return false, nil
	}
	f.running[name] = true
	f.ops = append(f.ops, "start "+name)
	return true, nil
}

func (f *fakeContainers) Stop(ctx context.Context, name string, _ time.Duration) error {
	f.mu.Lock()
	gate := f.stopGate
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running[name] = false
	f.ops = append(f.ops, "stop "+name)
	return nil
}

func (f *fakeContainers) log() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.ops, ", ")
}

func (f *fakeContainers) waitLog(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for f.log() != want {
		if time.Now().After(deadline) {
			t.Fatalf("container operations = %q, want %q", f.log(), want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

const wakeCfg = `{"mcpServers": {"w": {"url": "http://browser.test/mcp", "idleMinutes": 60,
	"wake": {"containers": ["db", "app"], "readyTimeoutSeconds": 5, "idleMinutes": 5}}}}`

func newWakeHarness(t *testing.T, fc *fakeContainers, js string) *harness {
	t.Helper()
	return newHarness(t, js, func(o *Options) {
		if fc != nil {
			o.Containers = fc
		}
	})
}

func TestWakeStartsInOrderAndStopsInReverseAfterIdle(t *testing.T) {
	fc := newFakeContainers()
	h := newWakeHarness(t, fc, wakeCfg)
	if got := h.status("w"); got != StatusSleeping {
		t.Errorf("status before the first call = %q, want sleeping", got)
	}
	if n := h.conn.count.Load(); n != 0 {
		t.Errorf("connects before the first call = %d, want 0", n)
	}
	if _, err := h.sv.Call(t.Context(), "w", "echo", nil); err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	if got := fc.log(); got != "start db, start app" {
		t.Errorf("container operations = %q, want start db, start app", got)
	}
	// Make sure the actor handled the release before the clock moves.
	if err := h.sv.Prewarm(t.Context(), "w"); err != nil {
		t.Fatal(err)
	}
	// wake.idleMinutes (5) wins over the server's idleMinutes (60).
	h.clock.Advance(5 * time.Minute)
	h.waitStatus("w", StatusSleeping)
	fc.waitLog(t, "start db, start app, stop app, stop db")
	if !h.conn.last(t).closed.Load() {
		t.Error("connection not closed after idle")
	}
}

func TestWakeAdoptsRunningContainers(t *testing.T) {
	fc := newFakeContainers("db")
	h := newWakeHarness(t, fc, wakeCfg)
	if err := h.sv.Wake(t.Context(), "w"); err != nil {
		t.Fatalf("Wake() error = %v", err)
	}
	if err := h.sv.Sleep(t.Context(), "w"); err != nil {
		t.Fatal(err)
	}
	// db was running before: adopted, never stopped.
	fc.waitLog(t, "adopt db, start app, stop app")
}

func TestWakeRetriesConnectUntilReady(t *testing.T) {
	fc := newFakeContainers()
	h := newWakeHarness(t, fc, wakeCfg)
	h.conn.setConnect(func(context.Context, *config.Server) (*fakeConn, error) {
		if h.conn.count.Load() < 3 {
			return nil, transportErr()
		}
		return newFakeConn(), nil
	})
	errc := make(chan error, 1)
	go func() { errc <- h.sv.Wake(t.Context(), "w") }()
	for want := int32(1); want < 3; want++ {
		eventually(t, "connect attempt", func() bool { return h.conn.count.Load() == want })
		// The ready deadline and the retry timer.
		if !h.clock.WaitForTimers(2, 5*time.Second) {
			t.Fatal("retry timer not armed")
		}
		h.clock.Advance(time.Second)
	}
	if err := <-errc; err != nil {
		t.Fatalf("Wake() error = %v", err)
	}
	if got := fc.log(); got != "start db, start app" {
		t.Errorf("container operations = %q, want one start each", got)
	}
}

func TestWakeTimeoutStopsStartedContainers(t *testing.T) {
	fc := newFakeContainers()
	h := newWakeHarness(t, fc, wakeCfg)
	h.conn.setConnect(func(context.Context, *config.Server) (*fakeConn, error) {
		return nil, transportErr()
	})
	errc := make(chan error, 1)
	go func() { errc <- h.sv.Wake(t.Context(), "w") }()
	for range 5 {
		if !h.clock.WaitForTimers(2, 5*time.Second) {
			t.Fatal("retry timer not armed")
		}
		h.clock.Advance(time.Second)
	}
	if err := <-errc; !errors.Is(err, ErrWakeTimeout) {
		t.Fatalf("Wake() error = %v, want ErrWakeTimeout", err)
	}
	fc.waitLog(t, "start db, start app, stop app, stop db")
	// The log shows the stop before the actor has set the state: wait for it.
	h.waitStatus("w", StatusDown)
	// No background reconnect for woken servers.
	n := h.conn.count.Load()
	h.clock.Advance(time.Minute)
	time.Sleep(20 * time.Millisecond)
	if got := h.conn.count.Load(); got != n {
		t.Errorf("connects after a failed wake = %d, want %d (no backoff)", got, n)
	}
}

func TestWakeStartFailureStopsEarlierContainers(t *testing.T) {
	fc := newFakeContainers()
	fc.startErr["app"] = errBoom
	h := newWakeHarness(t, fc, wakeCfg)
	if err := h.sv.Wake(t.Context(), "w"); !errors.Is(err, ErrServerDown) {
		t.Fatalf("Wake() error = %v, want ErrServerDown", err)
	}
	fc.waitLog(t, "start db, start-failed app, stop db")
	if n := h.conn.count.Load(); n != 0 {
		t.Errorf("connects = %d, want 0", n)
	}
}

func TestWakeStopsContainerWhoseStartAnswerWasLost(t *testing.T) {
	fc := newFakeContainers()
	fc.startLost = map[string]bool{"app": true}
	h := newWakeHarness(t, fc, wakeCfg)
	if err := h.sv.Wake(t.Context(), "w"); !errors.Is(err, ErrServerDown) {
		t.Fatalf("Wake() error = %v, want ErrServerDown", err)
	}
	fc.waitLog(t, "start db, start-lost app, stop app, stop db")
}

func TestWakeWithoutDockerIsAConfigError(t *testing.T) {
	h := newWakeHarness(t, nil, wakeCfg)
	_, err := h.sv.Call(t.Context(), "w", "echo", nil)
	if !errors.Is(err, ErrNoDocker) || !errors.Is(err, ErrConfig) {
		t.Fatalf("Call() error = %v, want ErrNoDocker wrapping ErrConfig", err)
	}
}

func TestWakeLostConnectionStopsContainers(t *testing.T) {
	fc := newFakeContainers()
	h := newWakeHarness(t, fc, wakeCfg)
	if err := h.sv.Wake(t.Context(), "w"); err != nil {
		t.Fatal(err)
	}
	h.conn.last(t).crash()
	h.waitStatus("w", StatusDown)
	fc.waitLog(t, "start db, start app, stop app, stop db")
	h.clock.Advance(time.Minute)
	time.Sleep(20 * time.Millisecond)
	if n := h.conn.count.Load(); n != 1 {
		t.Errorf("connects after the loss = %d, want 1 (no background reconnect)", n)
	}
	// The next call wakes it again.
	if _, err := h.sv.Call(t.Context(), "w", "echo", nil); err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	fc.waitLog(t, "start db, start app, stop app, stop db, start db, start app")
}

func TestWakeWaitsForPreviousStop(t *testing.T) {
	fc := newFakeContainers()
	h := newWakeHarness(t, fc, wakeCfg)
	if err := h.sv.Wake(t.Context(), "w"); err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	fc.mu.Lock()
	fc.stopGate = gate
	fc.mu.Unlock()
	if err := h.sv.Sleep(t.Context(), "w"); err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() { errc <- h.sv.Wake(t.Context(), "w") }()
	h.waitStatus("w", StatusStarting)
	time.Sleep(20 * time.Millisecond)
	if got := fc.log(); got != "start db, start app" {
		t.Fatalf("operations while the stop runs = %q, want no new start", got)
	}
	fc.mu.Lock()
	fc.stopGate = nil
	fc.mu.Unlock()
	close(gate)
	if err := <-errc; err != nil {
		t.Fatalf("Wake() error = %v", err)
	}
	fc.waitLog(t, "start db, start app, stop app, stop db, start db, start app")
}

func TestWakeReloadRestartStopsAndWaitsForCall(t *testing.T) {
	fc := newFakeContainers()
	h := newWakeHarness(t, fc, wakeCfg)
	if err := h.sv.Wake(t.Context(), "w"); err != nil {
		t.Fatal(err)
	}
	next := strings.Replace(wakeCfg, `["db", "app"]`, `["app"]`, 1)
	changes, err := h.sv.Reload(t.Context(), parseConfig(t, next))
	if err != nil || len(changes) != 1 || changes[0].Kind != config.Restart {
		t.Fatalf("Reload() = %v, %v; want one restart", changes, err)
	}
	h.waitStatus("w", StatusSleeping)
	fc.waitLog(t, "start db, start app, stop app, stop db")
	if n := h.conn.count.Load(); n != 1 {
		t.Errorf("connects after the reload = %d, want 1 (woken servers wait for a call)", n)
	}
}

func TestWakeShutdownStopsContainers(t *testing.T) {
	fc := newFakeContainers()
	h := newWakeHarness(t, fc, wakeCfg)
	if err := h.sv.Wake(t.Context(), "w"); err != nil {
		t.Fatal(err)
	}
	h.shutdown()
	if got := fc.log(); got != "start db, start app, stop app, stop db" {
		t.Errorf("container operations after shutdown = %q", got)
	}
}

func TestPlainHTTPStaysAlwaysRunning(t *testing.T) {
	fc := newFakeContainers()
	h := newWakeHarness(t, fc, `{"mcpServers": {"h": {"url": "http://u.test"}}}`)
	h.waitStatus("h", StatusUp)
	if err := h.sv.Wake(t.Context(), "h"); !errors.Is(err, ErrAlwaysRunning) {
		t.Errorf("Wake() error = %v, want ErrAlwaysRunning", err)
	}
	if got := fc.log(); got != "" {
		t.Errorf("container operations = %q, want none", got)
	}
}

const conflictCfg = `{"mcpServers": {"w": {"url": "http://browser.test/mcp",
	"wake": {"containers": ["db", "app"], "conflictsWith": ["emu"]}}}}`

func TestWakeConflict(t *testing.T) {
	tests := map[string]struct {
		running []string
		err     error
		want    error
		log     string
	}{
		"conflict runs":          {running: []string{"emu"}, want: ErrWakeConflict},
		"own container runs too": {running: []string{"emu", "db", "app"}, want: ErrWakeConflict},
		"conflict stopped":       {log: "start db, start app"},
		"conflict unknown":       {err: fmt.Errorf("inspect: %w", dockerctl.ErrNoSuchContainer), log: "start db, start app"},
		"query fails":            {err: errBoom, want: ErrServerDown},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			fc := newFakeContainers(tt.running...)
			if tt.err != nil {
				fc.set("emu", false, tt.err)
			}
			h := newWakeHarness(t, fc, conflictCfg)
			if err := h.sv.Wake(t.Context(), "w"); !errors.Is(err, tt.want) {
				t.Fatalf("Wake() error = %v, want %v", err, tt.want)
			}
			if got := fc.log(); got != tt.log {
				t.Errorf("container operations = %q, want %q", got, tt.log)
			}
		})
	}
}

func TestWakeWorksAfterConflictEnded(t *testing.T) {
	fc := newFakeContainers("emu")
	h := newWakeHarness(t, fc, conflictCfg)
	if _, err := h.sv.Call(t.Context(), "w", "echo", nil); !errors.Is(err, ErrWakeConflict) {
		t.Fatalf("Call() error = %v, want ErrWakeConflict", err)
	}
	fc.set("emu", false, nil)
	if _, err := h.sv.Call(t.Context(), "w", "echo", nil); err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	if got := fc.log(); got != "start db, start app" {
		t.Errorf("container operations = %q, want start db, start app", got)
	}
}
