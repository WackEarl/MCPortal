package supervisor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/config"
)

// watch runs a real watcher on a config file with the content js that reloads
// the supervisor. The function it returns checks five times and wants that
// many reloads in total.
func (e *varsEnv) watch(js string) func(what string, want int) {
	e.t.Helper()
	path := filepath.Join(e.t.TempDir(), "mcp.json")
	if err := os.WriteFile(path, []byte(strings.ReplaceAll(js, "DIR", e.dir)), 0o600); err != nil {
		e.t.Fatal(err)
	}
	clk := clock.NewFake(time.Unix(0, 0)) // its own: e.clk has the timers of the servers
	w := config.NewWatcher(path, func(string) (string, bool) { return "", false }, clk, config.WithSecretsDir(e.dir))
	if _, err := w.Load(e.t.Context()); err != nil {
		e.t.Fatal(err)
	}
	w.SetExtraFiles(e.sv.InstanceFiles)
	var reloads atomic.Int32
	ctx, cancel := context.WithCancel(e.t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = w.Run(ctx, func(ctx context.Context, cfg *config.Config) {
			reloads.Add(1)
			if _, err := e.sv.Reload(ctx, cfg); err != nil {
				e.t.Errorf("Reload() = %v", err)
			}
		}, func(_ context.Context, err error) { e.t.Errorf("config error: %v", err) })
	}()
	e.t.Cleanup(func() { cancel(); <-done })
	return func(what string, want int) {
		e.t.Helper()
		armed := func() {
			if !clk.WaitForTimers(1, 10*time.Second) {
				e.t.Fatal("watcher timer not armed")
			}
		}
		for range 5 {
			armed()
			clk.Advance(config.PollInterval)
		}
		armed() // the last check is over
		if n := int(reloads.Swap(0)); n != want {
			e.t.Errorf("%s: %d reloads in 5 polls, want %d", what, n, want)
		}
	}
}

// A file that a bot without an instance was missing makes one reload when it
// appears, not one at every poll until the bot calls again.
func TestBotVarsMissingFileReloadsOnce(t *testing.T) {
	e := newVarsEnv(t, reloadCfg("helfer"))
	polls := e.watch(reloadCfg("helfer"))
	if err := e.call("hiwy", "vikunja"); !errors.Is(err, ErrConfig) {
		t.Fatalf("call without the file = %v, want ErrConfig", err)
	}
	polls("file still missing", 0)
	e.secret("svc-hiwy.token", "tok-hiwy")
	polls("file appeared", 1)
	if err := e.call("hiwy", "vikunja"); err != nil {
		t.Errorf("call after the file appeared = %v", err)
	}
	polls("after the call", 0)
}

// The same for a bot that had an instance: the file vanishes and comes back.
func TestBotVarsMissingFileReloadsOnceForABoundBot(t *testing.T) {
	e := newVarsEnv(t, reloadCfg("helfer"))
	e.withTokens()
	polls := e.watch(reloadCfg("helfer"))
	if err := e.call("hiwy", "vikunja"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(e.dir, "svc-hiwy.token")); err != nil {
		t.Fatal(err)
	}
	polls("file vanished", 1)
	e.secret("svc-hiwy.token", "tok-hiwy")
	polls("file came back", 1)
	if err := e.call("hiwy", "vikunja"); err != nil {
		t.Errorf("call after the file came back = %v", err)
	}
}

// InfoFor reads the config of a template that a reload replaces (run with
// -race).
func TestBotVarsInfoDuringReload(t *testing.T) {
	e := newVarsEnv(t, reloadCfg("helfer"))
	e.withTokens()
	if err := e.call("gary", "vikunja"); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for _, bot := range []string{"gary", "hiwy"} { // with and without an instance
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if info, err := e.sv.InfoFor(bot, "vikunja"); err != nil || info.Config == nil {
					t.Errorf("InfoFor(%s) = %+v, %v", bot, info, err)
					return
				}
			}
		})
	}
	for range 50 {
		e.reload(reloadCfg("helfer"))
	}
	close(stop)
	wg.Wait()
}

// deny is js with bot denied the server.
func deny(js, bot, server string) string {
	old := `"` + bot + `": {"role": "dev"`
	return strings.Replace(js, old, old+`, "servers": {"deny": ["`+server+`"]}`, 1)
}

func (e *varsEnv) instances() int {
	e.sv.instMu.Lock()
	defer e.sv.instMu.Unlock()
	return len(e.sv.insts)
}

// A bot that may no longer use the server gives its instance and the place in
// the limit back at the reload.
func TestBotVarsAccessLostReleasesInstance(t *testing.T) {
	e := newVarsEnv(t, varsCfg, func(o *Options) { o.MaxBotInstances = 1 })
	e.withTokens()
	if err := e.call("gary", "vikunja"); err != nil {
		t.Fatal(err)
	}
	if err := e.call("cody", "vikunja"); !errors.Is(err, ErrTooManyInstances) {
		t.Fatalf("second instance = %v, want ErrTooManyInstances", err)
	}
	e.reload(deny(varsCfg, "gary", "vikunja"))
	if n := e.instances(); n != 0 {
		t.Errorf("%d instances after the bot lost the server, want 0", n)
	}
	if files := e.sv.InstanceFiles(); len(files) != 0 {
		t.Errorf("InstanceFiles() = %+v, want none", files)
	}
	if err := e.call("cody", "vikunja"); err != nil {
		t.Errorf("another bot does not get the place: %v", err)
	}
	eventually(t, "the session of the bot to close", e.connections()[0].conn.closed.Load)
	if !strings.Contains(e.logs.String(), `level=INFO msg="bot instance released`) {
		t.Error("the release is not logged")
	}
}

// An instance that two bots share stays for the one that keeps the server.
func TestBotVarsAccessLostReleasesInstanceUnlessShared(t *testing.T) {
	e := newVarsEnv(t, varsCfg)
	e.withTokens()
	for _, bot := range []string{"gary", "cody"} {
		if err := e.call(bot, "shared"); err != nil {
			t.Fatal(err)
		}
	}
	if n := e.instances(); n != 1 {
		t.Fatalf("%d instances, want a shared one", n)
	}
	e.reload(deny(varsCfg, "gary", "shared"))
	e.settled("cody", "shared")
	if err := e.call("cody", "shared"); err != nil {
		t.Fatal(err)
	}
	if c := e.connections(); len(c) != 1 || c[0].conn.closing.Load() {
		t.Errorf("%d connections, the first one closing: %v; want the shared session to stay", len(c), c[0].conn.closing.Load())
	}
	// The bot is no longer tied to it: without the other one it ends.
	e.reload(deny(deny(varsCfg, "gary", "shared"), "cody", "shared"))
	if n := e.instances(); n != 0 {
		t.Errorf("%d instances without a bot, want 0", n)
	}
}

// The place is free before the other bots are resolved again, also those of
// another server: here one of two bots that share an instance needs its own.
func TestBotVarsAccessLostReleasesInstanceBeforeOthersResolve(t *testing.T) {
	for _, lost := range []string{"shared", "vikunja"} { // server of the bot that loses it
		for range 8 { // the order of the servers is random
			e := newVarsEnv(t, accessCfg, func(o *Options) { o.MaxBotInstances = 2 })
			for bot, server := range map[string]string{"a": "shared", "b": "shared", "z": lost} {
				if err := e.call(bot, server); err != nil {
					t.Fatal(err)
				}
			}
			next := strings.Replace(accessCfg, `"a": {"role": "dev"`, `"a": {"role": "dev", "labels": {"team": "own"}`, 1)
			e.reload(deny(next, "z", lost))
			if strings.Contains(e.logs.String(), "bot instance not kept") {
				t.Fatalf("z lost %q: a bot lost its instance although a place became free:\n%s", lost, e.logs.String())
			}
			if n := e.instances(); n != 2 {
				t.Fatalf("z lost %q: %d instances, want 2", lost, n)
			}
		}
	}
}

// a and b share an instance of "shared", z has its own label.
const accessCfg = `{"mcpServers": {
	"shared": {"url": "http://UP/mcp?team=${bot.label.team}"},
	"vikunja": {"url": "http://UP/mcp?user=${bot.name}"}},
	"roles": {"dev": {"servers": {"allow": ["*"]}, "labels": {"team": "dev"}}},
	"bots": {"a": {"role": "dev"}, "b": {"role": "dev"}, "z": {"role": "dev", "labels": {"team": "z"}}}}`
