package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/supervisor"
)

// A rotated token of an instance of a server with bot variables reloads the
// config only if runServer lets the watcher ask the supervisor for the files of
// the instances (followInstanceFiles). A test of the whole start needs a
// database, a listener and a bot token, so this one guards the call itself and
// the next one what it does; the watcher (config) and the files of the
// instances (supervisor) have their own tests.
func TestBotVarsServeFollowsTheInstanceFiles(t *testing.T) {
	src, err := os.ReadFile("serve.go")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for line := range strings.SplitSeq(string(src), "\n") {
		if strings.TrimSpace(line) == "followInstanceFiles(watcher, sv)" {
			found = true
		}
	}
	if !found {
		t.Error("runServer does not call followInstanceFiles(watcher, sv): a rotated token of an instance would not reload the config")
	}
}

// With followInstanceFiles the watcher reloads when a file of an instance
// changed, without it the change goes unnoticed.
func TestBotVarsFollowInstanceFilesReloads(t *testing.T) {
	for _, tc := range []struct {
		name   string
		follow bool
		want   int
	}{{"followed", true, 1}, {"not followed", false, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			token := filepath.Join(dir, "svc-test-bot.token")
			if err := os.WriteFile(token, []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			path := writeConfig(t, `{"mcpServers": {"s": {"url": "http://127.0.0.1:1/mcp",
				"headers": {"Authorization": "Bearer ${file:`+dir+`/svc-${bot.name}.token}"}}},
				"bots": {"test-bot": {"servers": ["s"]}}}`)
			clk := clock.NewFake(time.Unix(0, 0))
			w := config.NewWatcher(path, func(string) (string, bool) { return "", false }, clk, config.WithSecretsDir(dir))
			cfg, err := w.Load(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			// The instance keeps its file also when it cannot connect. The
			// clock of the supervisor is its own: clk has only the timer of
			// the watcher.
			sv := supervisor.New(supervisor.Options{
				Clock: clock.NewFake(time.Unix(0, 0)),
				Connector: supervisor.ConnectFunc(func(context.Context, *config.Server, time.Duration) (supervisor.Conn, error) {
					return nil, errors.New("test: no server")
				}),
			})
			if tc.follow {
				followInstanceFiles(w, sv)
			}
			ctx, cancel := context.WithCancel(t.Context())
			svDone, wDone := make(chan struct{}), make(chan struct{})
			go func() { defer close(svDone); _ = sv.Run(ctx, cfg) }()
			t.Cleanup(func() { cancel(); <-svDone })
			if err := sv.WaitReady(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, err := sv.Call(auth.WithBot(t.Context(), "test-bot"), "s", "echo", nil); !errors.Is(err, supervisor.ErrServerDown) {
				t.Fatalf("Call() = %v, want ErrServerDown", err)
			}
			if files := sv.InstanceFiles(); len(files) != 1 || files[0].Path != token {
				t.Fatalf("InstanceFiles() = %+v, want %s", files, token)
			}

			reloads := make(chan struct{}, 10)
			go func() {
				defer close(wDone)
				_ = w.Run(ctx, func(ctx context.Context, cfg *config.Config) {
					reloads <- struct{}{}
					if _, err := sv.Reload(ctx, cfg); err != nil {
						t.Errorf("Reload() = %v", err)
					}
				}, func(_ context.Context, err error) { t.Errorf("config error: %v", err) })
			}()
			t.Cleanup(func() { cancel(); <-wDone })
			polls := func(what string, want int) {
				t.Helper()
				for range 3 {
					if !clk.WaitForTimers(1, 10*time.Second) {
						t.Fatal("watcher timer not armed")
					}
					clk.Advance(config.PollInterval)
				}
				if !clk.WaitForTimers(1, 10*time.Second) { // the last check is over
					t.Fatal("watcher timer not armed")
				}
				n := 0
				for len(reloads) > 0 {
					<-reloads
					n++
				}
				if n != want {
					t.Errorf("%s: %d reloads in 3 polls, want %d", what, n, want)
				}
			}
			polls("no change", 0)
			if err := os.WriteFile(token, []byte("new"), 0o600); err != nil {
				t.Fatal(err)
			}
			polls("changed file", tc.want)
		})
	}
}
