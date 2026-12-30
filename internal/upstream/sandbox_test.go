package upstream

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/dockerctl"
	"github.com/WackEarl/mcportal/internal/testutil/fakedocker"
)

const sandboxImage = "example/server@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func sandboxServer() *config.Server {
	return &config.Server{
		Name: "box", Kind: config.KindDocker,
		Args: []string{"--stdio"}, Env: map[string]string{"TOKEN": "t-1"},
		Sandbox: &config.Sandbox{Image: sandboxImage, Network: "none", MemoryBytes: 256 << 20},
	}
}

func sandboxOpts(d *fakedocker.Server) Options {
	return Options{Sandbox: dockerctl.New(d.URL, nil)}
}

// waitFor polls cond for a few seconds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSandboxToolsCallAndClose(t *testing.T) {
	d := fakedocker.New(t)
	d.AddImage(sandboxImage)
	s := connect(t.Context(), t, sandboxServer(), sandboxOpts(d))

	tools, err := s.Tools(t.Context())
	if err != nil || len(tools) == 0 {
		t.Fatalf("Tools() = %d tools, %v", len(tools), err)
	}
	res, err := s.Call(t.Context(), "echo", map[string]any{"text": "hi"}, 5*time.Second)
	if err != nil || resultText(t, res) != "hi" {
		t.Fatalf("Call(echo) = %v, %v", res, err)
	}
	waitFor(t, "stderr", func() bool { return strings.Contains(s.kid.stderrText(), "fake sandbox starting") })

	// The container got exactly what the config says.
	c, ok := d.Container("mcportal-sandbox-box")
	if !ok || !c.Running {
		t.Fatalf("container = %+v, %v; want a running container", c, ok)
	}
	if diff := cmp.Diff([]any{"TOKEN=t-1"}, c.Body["Env"]); diff != "" {
		t.Errorf("Env (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]any{"--stdio"}, c.Body["Cmd"]); diff != "" {
		t.Errorf("Cmd (-want +got):\n%s", diff)
	}
	hc := c.Body["HostConfig"].(map[string]any)
	if hc["NetworkMode"] != "none" || hc["Memory"] != float64(256<<20) || hc["ReadonlyRootfs"] != true {
		t.Errorf("HostConfig = %v", hc)
	}

	closeCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := s.Close(closeCtx); err != nil {
		t.Errorf("Close() error = %v", err)
	}
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Error("the session did not end")
	}
	if names := d.Names(); len(names) != 0 {
		t.Errorf("containers after Close = %v, want none", names)
	}
	if removed := d.Removed(); len(removed) != 1 || removed[0].Name != "mcportal-sandbox-box" {
		t.Errorf("removed = %+v", removed)
	}
	// Idempotent.
	if err := s.Close(closeCtx); err != nil {
		t.Errorf("second Close() error = %v", err)
	}
}

func TestSandboxEndsWithItsContext(t *testing.T) {
	d := fakedocker.New(t)
	d.AddImage(sandboxImage)
	ctx, cancel := context.WithCancel(t.Context())
	s, err := NewConnector(sandboxOpts(d)).Connect(ctx, sandboxServer(), 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-s.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the session did not end with its context")
	}
	waitFor(t, "the container to be removed", func() bool { return len(d.Names()) == 0 })
}

func TestSandboxWithoutProxy(t *testing.T) {
	_, err := NewConnector(Options{}).Connect(t.Context(), sandboxServer(), 5*time.Second)
	if !errors.Is(err, ErrNoSandbox) {
		t.Errorf("Connect() error = %v, want ErrNoSandbox", err)
	}
}

func TestSandboxReplacesItsOwnLeftover(t *testing.T) {
	d := fakedocker.New(t)
	d.AddImage(sandboxImage)
	d.AddContainer("mcportal-sandbox-box", map[string]string{dockerctl.LabelSandbox: "box"})
	s := connect(t.Context(), t, sandboxServer(), sandboxOpts(d))
	if _, err := s.Tools(t.Context()); err != nil {
		t.Fatalf("Tools() error = %v", err)
	}
	if removed := d.Removed(); len(removed) != 1 {
		t.Errorf("removed = %+v, want the left-over container", removed)
	}
}

// A container of the same name that MCPortal did not create is never
// touched.
func TestSandboxRefusesForeignContainer(t *testing.T) {
	for name, labels := range map[string]map[string]string{
		"no labels":    nil,
		"other label":  {"app": "x"},
		"other server": {dockerctl.LabelSandbox: "someone-else"},
	} {
		t.Run(name, func(t *testing.T) {
			d := fakedocker.New(t)
			d.AddImage(sandboxImage)
			d.AddContainer("mcportal-sandbox-box", labels)
			_, err := NewConnector(sandboxOpts(d)).Connect(t.Context(), sandboxServer(), 5*time.Second)
			if err == nil || !strings.Contains(err.Error(), "not the sandbox of server") {
				t.Errorf("Connect() error = %v, want a refusal", err)
			}
			if _, ok := d.Container("mcportal-sandbox-box"); !ok || len(d.Removed()) != 0 {
				t.Error("the foreign container was removed")
			}
		})
	}
}

// A session only ever touches the container it created: ending it leaves a
// newer container of the same name alone, however it ends.
func TestSandboxOwnership(t *testing.T) {
	for name, end := range map[string]func(t *testing.T, s *Session, cancel context.CancelFunc){
		"close": func(t *testing.T, s *Session, _ context.CancelFunc) {
			t.Helper()
			if err := s.Close(t.Context()); err != nil {
				t.Errorf("Close() error = %v", err)
			}
		},
		"context": func(t *testing.T, s *Session, cancel context.CancelFunc) {
			t.Helper()
			cancel()
			s.kid.shutdown(t.Context()) // waits for the shutdown the context started
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := fakedocker.New(t)
			d.AddImage(sandboxImage)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			oldS := connect(ctx, t, sandboxServer(), sandboxOpts(d))
			// The upstream package does not coordinate sessions (the supervisor
			// does): the second one takes the first for a left-over.
			newS := connect(t.Context(), t, sandboxServer(), sandboxOpts(d))
			cur, ok := d.Container(SandboxName("box"))
			if !ok {
				t.Fatal("no container")
			}
			end(t, oldS, cancel)
			if got, ok := d.Container(SandboxName("box")); !ok || got.ID != cur.ID || !got.Running {
				t.Fatalf("container after the old session ended = %+v, %v; want %s running", got, ok, cur.ID)
			}
			res, err := newS.Call(t.Context(), "echo", map[string]any{"text": "hi"}, 5*time.Second)
			if err != nil || resultText(t, res) != "hi" {
				t.Errorf("Call() on the new session = %v, %v", res, err)
			}
		})
	}
}

// Every request about a container carries its ID; the name is only used to
// create it and to look for a left-over.
func TestSandboxOwnershipRequestsUseTheID(t *testing.T) {
	for name, tc := range map[string]struct {
		setup   func(*fakedocker.Server)
		wantErr bool
		want    []string // the requests about the created container
	}{
		"stubborn server": {
			setup: func(d *fakedocker.Server) {
				d.Program = func(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) {
					fakedocker.MCPProgram(ctx, stdin, stdout, stderr)
					<-ctx.Done() // ignores the end of stdin
				}
			},
			want: []string{"POST attach", "GET json", "POST start", "POST stop", "DELETE"},
		},
		"failed attach": {
			setup:   func(d *fakedocker.Server) { d.AttachStatus = 500 },
			wantErr: true,
			want:    []string{"POST attach", "DELETE"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := fakedocker.New(t)
			d.AddImage(sandboxImage)
			d.AddContainer(SandboxName("box"), map[string]string{dockerctl.LabelSandbox: "box"})
			leftover, _ := d.Container(SandboxName("box"))
			tc.setup(d)
			opts := sandboxOpts(d)
			opts.Grace = 50 * time.Millisecond
			s, err := NewConnector(opts).Connect(t.Context(), sandboxServer(), 5*time.Second)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Connect() error = %v", err)
			}
			if s != nil {
				_ = s.Close(t.Context()) // the server had to be stopped; only the requests matter
			}
			removed := d.Removed()
			if len(removed) != 2 || removed[0].ID != leftover.ID {
				t.Fatalf("removed = %+v, want the left-over and the container", removed)
			}
			var got []string
			for _, c := range d.Calls() {
				if method, op, ok := strings.Cut(c, " /containers/"+removed[1].ID); ok {
					got = append(got, method+strings.Replace(op, "/", " ", 1))
				} else if strings.Contains(c, SandboxName("box")) && c != "GET /containers/"+SandboxName("box")+"/json" {
					t.Errorf("request by name: %s", c)
				}
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("requests with the ID (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSandboxPullsAMissingImage(t *testing.T) {
	d := fakedocker.New(t)
	s := connect(t.Context(), t, sandboxServer(), sandboxOpts(d))
	if _, err := s.Tools(t.Context()); err != nil {
		t.Fatalf("Tools() error = %v", err)
	}
	if calls := strings.Join(d.Calls(), "\n"); !strings.Contains(calls, "POST /images/create") {
		t.Errorf("calls = %q, want a pull", calls)
	}
}

func TestSandboxPullFailures(t *testing.T) {
	tests := map[string]func(*fakedocker.Server){
		"proxy denies pulls": func(d *fakedocker.Server) { d.DenyPull = true },
		"registry error":     func(d *fakedocker.Server) { d.PullError = "manifest unknown" },
	}
	for name, setup := range tests {
		t.Run(name, func(t *testing.T) {
			d := fakedocker.New(t)
			setup(d)
			_, err := NewConnector(sandboxOpts(d)).Connect(t.Context(), sandboxServer(), 5*time.Second)
			if err == nil || !strings.Contains(err.Error(), "pull it by hand") {
				t.Errorf("Connect() error = %v, want a hint to pull by hand", err)
			}
			if names := d.Names(); len(names) != 0 {
				t.Errorf("containers = %v, want none", names)
			}
		})
	}
}

// A server that dies before the handshake leaves no container behind.
func TestSandboxHandshakeFailureRemovesTheContainer(t *testing.T) {
	d := fakedocker.New(t)
	d.AddImage(sandboxImage)
	d.Program = func(_ context.Context, _ io.Reader, _, stderr io.Writer) {
		_, _ = io.WriteString(stderr, "boom\n")
	}
	_, err := NewConnector(sandboxOpts(d)).Connect(t.Context(), sandboxServer(), 5*time.Second)
	if err == nil {
		t.Fatal("Connect() to a dead container succeeded")
	}
	waitFor(t, "the container to be removed", func() bool { return len(d.Names()) == 0 })
}

// An attach or start that fails removes the container that was just
// created, so that failed starts do not pile up containers on the host.
func TestSandboxFailedAttachOrStartRemovesTheContainer(t *testing.T) {
	tests := map[string]func(*fakedocker.Server){
		"attach": func(d *fakedocker.Server) { d.AttachStatus = 500 },
		"start":  func(d *fakedocker.Server) { d.StartStatus = 500 },
	}
	for name, fail := range tests {
		t.Run(name, func(t *testing.T) {
			d := fakedocker.New(t)
			d.AddImage(sandboxImage)
			fail(d)
			_, err := NewConnector(sandboxOpts(d)).Connect(t.Context(), sandboxServer(), 5*time.Second)
			if err == nil {
				t.Fatalf("Connect() with a failing %s succeeded", name)
			}
			if names := d.Names(); len(names) != 0 {
				t.Errorf("containers after the failed %s = %v, want none", name, names)
			}
			if got := d.Removed(); len(got) != 1 || got[0].Name != SandboxName("box") {
				t.Errorf("removed containers = %+v, want exactly the sandbox of box", got)
			}
		})
	}
}

// When even the removal fails, the caller still gets the original error, the
// problem is logged without a panic, and nothing hangs.
func TestSandboxFailedRemoveIsLoggedNotFatal(t *testing.T) {
	d := fakedocker.New(t)
	d.AddImage(sandboxImage)
	d.AttachStatus, d.RemoveStatus = 500, 500
	var logs lockedBuffer
	opts := sandboxOpts(d)
	opts.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	_, err := NewConnector(opts).Connect(t.Context(), sandboxServer(), 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "attach failed on purpose") {
		t.Fatalf("Connect() error = %v, want the attach error", err)
	}
	out := logs.String()
	if !strings.Contains(out, "removing the sandbox container failed") || !strings.Contains(out, SandboxName("box")) {
		t.Errorf("log = %q, want a warning that removing the container failed", out)
	}
	if names := d.Names(); len(names) != 1 {
		t.Errorf("containers = %v, want the one that could not be removed", names)
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// MCPortal's own environment must not leak into the container:
// only the server's own env goes in.
func TestSandboxSpecTakesNothingFromMCPortal(t *testing.T) {
	t.Setenv("MCPORTAL_SECRET_TOKEN", "must-not-leak")
	spec := sandboxSpec(sandboxServer())
	if diff := cmp.Diff([]string{"TOKEN=t-1"}, spec.Env); diff != "" {
		t.Errorf("Env (-want +got):\n%s", diff)
	}
	if spec.Name != "mcportal-sandbox-box" || spec.Server != "box" || spec.Network != "none" || spec.MemoryBytes != 256<<20 || spec.Image != sandboxImage {
		t.Errorf("spec = %+v", spec)
	}
}

func TestStderrLog(t *testing.T) {
	var buf bytes.Buffer
	ring := newRingBuffer(stderrLimit)
	w := &stderrLog{ring: ring, log: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	var mu sync.Mutex
	write := func(s string) {
		mu.Lock()
		defer mu.Unlock()
		if n, err := io.WriteString(w, s); err != nil || n != len(s) {
			t.Fatalf("Write() = %d, %v", n, err)
		}
	}
	write("one\ntw")
	write("o\n")
	write(strings.Repeat("x", stderrLineLimit+100) + "\nafter\n")
	if got := ring.String(); !strings.HasPrefix(got, "one\ntwo\n") {
		t.Errorf("ring = %q", got[:min(len(got), 20)])
	}
	logs := buf.String()
	for _, want := range []string{`line=one`, `line=two`, `line=after`, `truncated=true`} {
		if !strings.Contains(logs, want) {
			t.Errorf("log lacks %q:\n%s", want, logs)
		}
	}
	if strings.Count(logs, "child stderr") != 4 {
		t.Errorf("log has %d lines, want 4 (one, two, the truncated one, after):\n%s", strings.Count(logs, "child stderr"), logs)
	}
}

// The configured user and CPU limit reach Docker; a server without them
// runs as nobody with one CPU, never as the image's own (often root) user.
func TestSandboxContainerUserAndCPUs(t *testing.T) {
	for name, tc := range map[string]struct {
		sb       *config.Sandbox
		wantUser string
		wantCPUs float64
	}{
		"configured": {&config.Sandbox{Image: sandboxImage, Network: "none", MemoryBytes: 256 << 20, User: "1000:2000", NanoCPUs: 5e8}, "1000:2000", 0.5},
		"defaults":   {&config.Sandbox{Image: sandboxImage, Network: "none", MemoryBytes: 256 << 20}, "65534:65534", 1},
	} {
		t.Run(name, func(t *testing.T) {
			d := fakedocker.New(t)
			d.AddImage(sandboxImage)
			srv := sandboxServer()
			srv.Sandbox = tc.sb
			s := connect(t.Context(), t, srv, sandboxOpts(d))
			if _, err := s.Tools(t.Context()); err != nil {
				t.Fatal(err)
			}
			c, ok := d.Container("mcportal-sandbox-box")
			if !ok {
				t.Fatal("no container")
			}
			if got := c.Body["User"]; got != tc.wantUser {
				t.Errorf("User = %v, want %s", got, tc.wantUser)
			}
			hc, _ := c.Body["HostConfig"].(map[string]any)
			if got, _ := hc["NanoCpus"].(float64); got != tc.wantCPUs*1e9 {
				t.Errorf("NanoCpus = %v, want %v", hc["NanoCpus"], tc.wantCPUs*1e9)
			}
		})
	}
}
