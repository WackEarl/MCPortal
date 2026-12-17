package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
	"github.com/WackEarl/mcportal/internal/upstream"
)

// A server that dies at start: the operator log says why (the cause and the
// child's last stderr lines, scrubbed of the configured secret), while the
// caller, which is what a bot gets to see, only learns that the server is down.
func TestFailedStartIsExplainedInTheLogOnly(t *testing.T) {
	const secret = "hunter2-secret-value"
	cmd, args := fakemcp.StdioCommand()
	env := fakemcp.StdioEnv()
	env["FAKE_FAIL_START"], env["FAKE_FAIL_STDERR"], env["API_TOKEN"] = "1", "1", secret
	js, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"local": map[string]any{"command": cmd, "args": args, "env": env},
	}})
	cfg, err := config.Parse(js, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	var logs lockedBuffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	sv := New(Options{Logger: log, Connector: Upstream(upstream.NewConnector(upstream.Options{Logger: log, Grace: time.Second}))})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- sv.Run(ctx, cfg) }()
	t.Cleanup(func() { cancel(); <-done })
	if err := sv.WaitReady(t.Context()); err != nil {
		t.Fatal(err)
	}

	_, err = sv.Call(t.Context(), "local", "echo", map[string]any{"text": "x"})
	if !errors.Is(err, ErrServerDown) {
		t.Fatalf("Call() error = %v, want ErrServerDown", err)
	}
	for _, leak := range []string{"exit status", "EOF", "cannot start", "auth failed", secret, "handshake"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("the caller's error %q contains %q", err, leak)
		}
	}
	out := logs.String()
	for _, want := range []string{"connect failed", "exit status 7", "fatal: cannot start", "auth failed for token [redacted]"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, secret) {
		t.Errorf("log shows the secret:\n%s", out)
	}
	if info, err := sv.Info("local"); err != nil || strings.Contains(info.LastError, secret) {
		t.Errorf("LastError = %q (%v), want no secret", info.LastError, err)
	}
}
