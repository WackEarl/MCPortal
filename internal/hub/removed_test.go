package hub

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/supervisor"
)

// A call that waits for a server while a reload removes that server is told
// about the server; only the end of MCPortal is called a shutdown.
func TestRemovedServerMessage(t *testing.T) {
	parse := func(js string) *config.Config {
		t.Helper()
		cfg, err := config.Parse([]byte(js), os.LookupEnv)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	for _, tc := range []struct {
		name   string
		end    func(t *testing.T, sv *supervisor.Supervisor, stop func())
		want   string
		unwant string
	}{
		{"removed", func(t *testing.T, sv *supervisor.Supervisor, _ func()) {
			t.Helper()
			if _, err := sv.Reload(t.Context(), parse(`{"mcpServers": {"other": {"command": "x"}}}`)); err != nil {
				t.Fatal(err)
			}
		}, `server "gone" was stopped by a change of the configuration`, "shutting down"},
		{"shutdown", func(_ *testing.T, _ *supervisor.Supervisor, stop func()) { stop() }, "MCPortal is shutting down", "configuration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan struct{})
			sv := supervisor.New(supervisor.Options{Connector: supervisor.ConnectFunc(func(ctx context.Context, _ *config.Server, _ time.Duration) (supervisor.Conn, error) {
				close(started)
				<-ctx.Done()
				return nil, ctx.Err()
			})})
			ctx, stop := context.WithCancel(t.Context())
			ended := make(chan error, 1)
			go func() {
				ended <- sv.Run(ctx, parse(`{"mcpServers": {"gone": {"command": "x"}, "other": {"command": "x"}}}`))
			}()
			t.Cleanup(func() { stop(); <-ended })
			if err := sv.WaitReady(t.Context()); err != nil {
				t.Fatal(err)
			}
			call := make(chan error, 1)
			go func() {
				_, err := sv.Call(t.Context(), "gone", "echo", nil)
				call <- err
			}()
			<-started
			tc.end(t, sv, stop)
			got := mapError(t.Context(), "gone", <-call)
			if got.code != CodeServerDown || !strings.Contains(got.msg, tc.want) || strings.Contains(got.msg, tc.unwant) {
				t.Errorf("answer = %v, want %s with %q", got, CodeServerDown, tc.want)
			}
		})
	}
}
