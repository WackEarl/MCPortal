package upstream

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/testutil/fakedocker"
)

const failSecret = "hunter2-secret-value"

// failingServer is a stdio server that prints a message, echoes its secret
// like careless programs do, and exits before the handshake.
func failingServer() *config.Server {
	return stdioServer(map[string]string{"FAKE_FAIL_START": "1", "FAKE_FAIL_STDERR": "1", "API_TOKEN": failSecret})
}

func logTo(buf *lockedBuffer, level slog.Level) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: level}))
}

// A child that dies before the handshake: the operator sees why, in the
// error (log and status page) and in the last lines of the child's stderr,
// and neither shows the child's configured secrets.
func TestFailedStartTellsTheOperatorWhy(t *testing.T) {
	var logs lockedBuffer
	_, err := NewConnector(Options{Lookup: testLookup, Logger: logTo(&logs, slog.LevelInfo)}).Connect(t.Context(), failingServer(), 10*time.Second)
	if !errors.Is(err, ErrTransport) {
		t.Fatalf("Connect() error = %v, want ErrTransport", err)
	}
	if got := err.Error(); !strings.Contains(got, "exit status 7") || !strings.Contains(got, "EOF") {
		t.Errorf("error = %q, want the cause and how the child exited", got)
	}
	out := logs.String()
	for _, want := range []string{"level=WARN", "child stderr before the failed start", "server=fake", "fatal: cannot start", "auth failed for token [redacted]"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
	for what, text := range map[string]string{"error": err.Error(), "log": out} {
		if strings.Contains(text, failSecret) {
			t.Errorf("the %s shows the secret:\n%s", what, text)
		}
	}
}

// The live stderr lines at debug level are scrubbed as well.
func TestChildStderrAtDebugIsScrubbed(t *testing.T) {
	var logs lockedBuffer
	_, _ = NewConnector(Options{Lookup: testLookup, Logger: logTo(&logs, slog.LevelDebug)}).Connect(t.Context(), failingServer(), 10*time.Second)
	out := logs.String()
	if !strings.Contains(out, "auth failed for token [redacted]") {
		t.Errorf("debug log lacks the scrubbed line:\n%s", out)
	}
	if strings.Contains(out, failSecret) {
		t.Errorf("debug log shows the secret:\n%s", out)
	}
}

// Only the last lines are logged, so that a chatty child cannot flood the log.
func TestFailedStartLogsOnlyTheLastLines(t *testing.T) {
	script := `i=0; while [ $i -lt 50 ]; do echo "noise $i" >&2; i=$((i+1)); done; exit 3`
	srv := &config.Server{Name: "noisy", Kind: config.KindStdio, Command: "sh", Args: []string{"-c", script}}
	var logs lockedBuffer
	_, err := NewConnector(Options{Lookup: testLookup, Logger: logTo(&logs, slog.LevelInfo)}).Connect(t.Context(), srv, 10*time.Second)
	if err == nil {
		t.Fatal("Connect() succeeded")
	}
	out := logs.String()
	if n := strings.Count(out, "child stderr before the failed start"); n != tailLines {
		t.Errorf("%d stderr lines logged, want %d:\n%s", n, tailLines, out)
	}
	if !strings.Contains(out, "noise 49") || strings.Contains(out, "noise 39 ") || strings.Contains(out, `noise 39"`) {
		t.Errorf("log does not hold exactly the last lines:\n%s", out)
	}
}

// A child that hangs before the handshake still has said something: the
// error stays a timeout, and the log has the child's last words.
func TestHandshakeTimeoutLogsChildStderr(t *testing.T) {
	srv := &config.Server{Name: "slow", Kind: config.KindStdio, Command: "sh", Args: []string{"-c", `echo "waiting for the database" >&2; sleep 30`}}
	var logs lockedBuffer
	_, err := NewConnector(Options{Lookup: testLookup, Grace: 200 * time.Millisecond, Logger: logTo(&logs, slog.LevelInfo)}).Connect(t.Context(), srv, 500*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Connect() error = %v, want DeadlineExceeded", err)
	}
	if out := logs.String(); !strings.Contains(out, "waiting for the database") {
		t.Errorf("log lacks the child's stderr:\n%s", out)
	}
}

// A cancelled start (shutdown, reload) is not a failure to explain.
func TestCancelledStartLogsNothing(t *testing.T) {
	srv := &config.Server{Name: "slow", Kind: config.KindStdio, Command: "sh", Args: []string{"-c", `echo "hello" >&2; sleep 30`}}
	var logs lockedBuffer
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(300*time.Millisecond, cancel)
	_, err := NewConnector(Options{Lookup: testLookup, Grace: 200 * time.Millisecond, Logger: logTo(&logs, slog.LevelInfo)}).Connect(ctx, srv, time.Minute)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Connect() error = %v, want Canceled", err)
	}
	if out := logs.String(); strings.Contains(out, "hello") {
		t.Errorf("log of a cancelled start has the child's stderr:\n%s", out)
	}
}

// Wrong token and refused connection of an HTTP server say so, without the
// token, the key in the URL or the header values.
func TestFailedHTTPHandshakeNamesTheCauseWithoutSecrets(t *testing.T) {
	denied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no", http.StatusUnauthorized)
	}))
	t.Cleanup(denied.Close)
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()
	tests := []struct{ name, url, want string }{
		{"wrong token", denied.URL, "Unauthorized"},
		{"connection refused", closedURL, "connection refused"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := &config.Server{
				Name: "remote", Kind: config.KindHTTP, URL: tt.url + "/mcp?key=query-secret-1",
				Headers: map[string]string{"Authorization": "Bearer header-secret-2"},
			}
			_, err := NewConnector(Options{Lookup: testLookup}).Connect(t.Context(), srv, 10*time.Second)
			if !errors.Is(err, ErrTransport) {
				t.Fatalf("Connect() error = %v, want ErrTransport", err)
			}
			if got := err.Error(); !strings.Contains(got, tt.want) {
				t.Errorf("error = %q, want it to contain %q", got, tt.want)
			}
			for _, secret := range []string{"query-secret-1", "header-secret-2"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error shows %q: %v", secret, err)
				}
			}
		})
	}
}

// A sandbox container that dies before the handshake is explained the same way.
func TestFailedSandboxStartLogsStderr(t *testing.T) {
	d := fakedocker.New(t)
	d.AddImage(sandboxImage)
	d.Program = func(_ context.Context, _ io.Reader, _, stderr io.Writer) {
		_, _ = io.WriteString(stderr, "cannot reach the database with sandbox-secret-9\n")
	}
	var logs lockedBuffer
	opts := sandboxOpts(d)
	opts.Logger = logTo(&logs, slog.LevelInfo)
	srv := sandboxServer()
	srv.Env["TOKEN"] = "sandbox-secret-9"
	_, err := NewConnector(opts).Connect(t.Context(), srv, 5*time.Second)
	if !errors.Is(err, ErrTransport) {
		t.Fatalf("Connect() error = %v, want ErrTransport", err)
	}
	out := logs.String()
	if !strings.Contains(out, "cannot reach the database with [redacted]") {
		t.Errorf("log lacks the container's scrubbed stderr:\n%s", out)
	}
	if strings.Contains(out, "sandbox-secret-9") {
		t.Errorf("log shows the secret:\n%s", out)
	}
}

func TestScrubberOfLocalServers(t *testing.T) {
	srv := &config.Server{
		Kind: config.KindStdio, Command: "tool",
		Args: []string{"-y", "@scope/package", "--token=arg-secret-1", "/data/dir"},
		Env:  map[string]string{"API_KEY": "env-secret-2", "SHORT": "ab", "KEY": "-----BEGIN-----\nline-two-3\n-----END-----"},
	}
	s := newScrubber(srv)
	tests := map[string]string{
		"failed: env-secret-2":                         "failed: [redacted]",
		"--token arg-secret-1 given":                   "--token [redacted] given",
		"in line-two-3 only":                           "in [redacted] only",
		"all: -----BEGIN-----\nline-two-3\n":           "all: [redacted]\n[redacted]\n",
		"opening /data/dir for @scope/package with ab": "opening /data/dir for @scope/package with ab",
	}
	for in, want := range tests {
		if got := s.text(in); got != want {
			t.Errorf("text(%q) = %q, want %q", in, got, want)
		}
	}
	docker := &config.Server{Kind: config.KindDocker, Env: map[string]string{"TOKEN": "docker-secret-4"}}
	if got := newScrubber(docker).text("x docker-secret-4"); got != "x [redacted]" {
		t.Errorf("docker server: text = %q", got)
	}
	if got := newScrubber(&config.Server{Kind: config.KindStdio}).text("plain"); got != "plain" {
		t.Errorf("server without values: text = %q", got)
	}
}

func TestFailureCauseIsShortAndOneLine(t *testing.T) {
	long := errors.New("first line\n" + strings.Repeat("x", 2*causeLimit))
	got := failureCause(scrubber{}, long, "the child exited: exit status 1")
	if strings.Contains(got, "\n") || len(got) > causeLimit+len("…") {
		t.Errorf("failureCause() = %d bytes %q, want one short line", len(got), got[:40])
	}
	if got := failureCause(scrubber{}, errors.New("EOF"), "the child exited: exit status 1"); got != "EOF (the child exited: exit status 1)" {
		t.Errorf("failureCause() = %q", got)
	}
}
