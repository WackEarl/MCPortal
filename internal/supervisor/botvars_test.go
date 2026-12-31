package supervisor

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/config"
)

// varsEnv is a supervisor with servers with bot variables, a directory of
// secret files and a connector that records what it was asked to connect to.
type varsEnv struct {
	t    *testing.T
	dir  string
	sv   *Supervisor
	conn *fakeConnector
	clk  *clock.Fake
	logs *syncBuffer

	mu    sync.Mutex
	seen  []seenConn // by connection, in order
	stop  context.CancelFunc
	done  chan error
	once  sync.Once
	build func(js string) *config.Config
}

type seenConn struct {
	url     string
	headers map[string]string
	conn    *fakeConn
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (e *varsEnv) secret(name, content string) {
	e.t.Helper()
	if err := os.WriteFile(filepath.Join(e.dir, name), []byte(content), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

// newVarsEnv starts a supervisor with the config js, in which DIR stands for
// the secrets directory.
func newVarsEnv(t *testing.T, js string, mod ...func(*Options)) *varsEnv {
	t.Helper()
	e := &varsEnv{t: t, dir: t.TempDir(), conn: &fakeConnector{}, clk: clock.NewFake(time.Unix(1_700_000_000, 0)), logs: &syncBuffer{}, done: make(chan error, 1)}
	e.build = func(js string) *config.Config {
		t.Helper()
		cfg, err := config.Parse([]byte(strings.ReplaceAll(js, "DIR", e.dir)), func(string) (string, bool) { return "", false }, config.WithSecretsDir(e.dir))
		if err != nil {
			t.Fatalf("Parse() error = %v", err)
		}
		return cfg
	}
	e.conn.setConnect(func(_ context.Context, srv *config.Server) (*fakeConn, error) {
		c := newFakeConn()
		if srv.URL == "http://UP/plain" { // an ordinary server: no instance
			return c, nil
		}
		e.mu.Lock()
		e.seen = append(e.seen, seenConn{url: srv.URL, headers: srv.Headers, conn: c})
		e.mu.Unlock()
		return c, nil
	})
	opts := Options{
		Connector: e.conn, Clock: e.clk, Jitter: func(d time.Duration) time.Duration { return d },
		Logger: slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	for _, m := range mod {
		m(&opts)
	}
	e.sv = New(opts)
	ctx, cancel := context.WithCancel(t.Context())
	e.stop = cancel
	cfg := e.build(js)
	go func() { e.done <- e.sv.Run(ctx, cfg) }()
	if err := e.sv.WaitReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		e.once.Do(func() {
			e.stop()
			select {
			case <-e.done:
			case <-time.After(20 * time.Second):
				t.Error("Run did not return after cancel")
			}
		})
	})
	return e
}

func (e *varsEnv) connections() []seenConn {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]seenConn(nil), e.seen...)
}

func (e *varsEnv) reload(js string) {
	e.t.Helper()
	if _, err := e.sv.Reload(e.t.Context(), e.build(js)); err != nil {
		e.t.Fatal(err)
	}
}

func asBot(bot string) context.Context { return auth.WithBot(context.Background(), bot) }

func (e *varsEnv) call(bot, server string) error {
	_, err := e.sv.Call(asBot(bot), server, "echo", nil)
	return err
}

// the example of the ticket, with the roles and labels of the three bots
const varsCfg = `{"mcpServers": {
	"vikunja": {"url": "http://UP/mcp?user=${bot.name}&team=${bot.label.team}&role=${bot.role}",
		"headers": {"Authorization": "Bearer ${file:DIR/svc-${bot.name}.token}", "X-Tier": "${bot.label.tier:-none}"},
		"idleMinutes": 5},
	"shared": {"url": "http://UP/mcp?team=${bot.label.team}", "headers": {"Authorization": "Bearer ${file:DIR/shared.token}"}, "idleMinutes": 5},
	"plain": {"url": "http://UP/plain"}},
	"roles": {"dev": {"servers": {"allow": ["*"]}, "labels": {"team": "dev"}},
		"helper": {"servers": {"allow": ["*"]}, "labels": {"team": "helfer"}}},
	"bots": {"gary": {"role": "dev"}, "cody": {"role": "dev"}, "hiwy": {"role": "helper"}}}`

func (e *varsEnv) withTokens() {
	e.secret("svc-gary.token", "tok-gary\n")
	e.secret("svc-cody.token", "tok-cody\n")
	e.secret("svc-hiwy.token", "tok-hiwy\n")
	e.secret("shared.token", "tok-shared")
}

func TestBotVarsInstancePerBot(t *testing.T) {
	e := newVarsEnv(t, varsCfg)
	e.withTokens()
	// Lazy: no connection until a call, and every bot sees sleeping.
	for _, bot := range []string{"gary", "hiwy"} {
		if info, err := e.sv.InfoFor(bot, "vikunja"); err != nil || info.Status != StatusSleeping || info.Config.Error != "" || !info.Config.PerBot {
			t.Errorf("InfoFor(%s) = %v, %v; want sleeping, a template without error", bot, info.Status, err)
		}
	}
	if n := len(e.connections()); n != 0 {
		t.Fatalf("%d connections before the first call", n)
	}
	if err := e.call("hiwy", "vikunja"); err != nil {
		t.Fatal(err)
	}
	got := e.connections()
	if len(got) != 1 {
		t.Fatalf("%d connections after one call", len(got))
	}
	if want := "http://UP/mcp?user=hiwy&team=helfer&role=helper"; got[0].url != want {
		t.Errorf("URL = %q, want %q", got[0].url, want)
	}
	if got[0].headers["Authorization"] != "Bearer tok-hiwy" || got[0].headers["X-Tier"] != "none" {
		t.Errorf("headers = %v", got[0].headers)
	}
	// The others have no instance yet: still sleeping for them, up for hiwy.
	if info, _ := e.sv.InfoFor("hiwy", "vikunja"); info.Status != StatusUp {
		t.Errorf("status for hiwy = %q, want up", info.Status)
	}
	if info, _ := e.sv.InfoFor("gary", "vikunja"); info.Status != StatusSleeping {
		t.Errorf("status for gary = %q, want sleeping", info.Status)
	}
	// Gary sees his own values.
	if err := e.call("gary", "vikunja"); err != nil {
		t.Fatal(err)
	}
	got = e.connections()
	if len(got) != 2 || got[1].url != "http://UP/mcp?user=gary&team=dev&role=dev" || got[1].headers["Authorization"] != "Bearer tok-gary" {
		t.Errorf("gary: %+v", got)
	}
	// The plain server is untouched and shared.
	if err := e.call("gary", "plain"); err != nil {
		t.Fatal(err)
	}
	if info, _ := e.sv.InfoFor("hiwy", "plain"); info.Status != StatusUp {
		t.Errorf("plain for hiwy = %q, want up", info.Status)
	}
}

// Bots whose resolved parameters are equal share one connection; a bot with
// other values has its own.
func TestBotVarsSharedSession(t *testing.T) {
	e := newVarsEnv(t, varsCfg)
	e.withTokens()
	for _, bot := range []string{"gary", "cody", "gary", "cody"} {
		if err := e.call(bot, "shared"); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(e.connections()); n != 1 {
		t.Fatalf("gary and cody opened %d connections, want 1", n)
	}
	if err := e.call("hiwy", "shared"); err != nil {
		t.Fatal(err)
	}
	if n := len(e.connections()); n != 2 {
		t.Fatalf("hiwy: %d connections, want 2", n)
	}
	// Per bot the instance is the one of its values.
	got := e.connections()
	if got[0].url != "http://UP/mcp?team=dev" || got[1].url != "http://UP/mcp?team=helfer" {
		t.Errorf("urls: %q, %q", got[0].url, got[1].url)
	}
}

// The instances sleep on their own: only the unused one.
func TestBotVarsIdlePerInstance(t *testing.T) {
	e := newVarsEnv(t, varsCfg)
	e.withTokens()
	if err := e.call("gary", "vikunja"); err != nil {
		t.Fatal(err)
	}
	if err := e.call("hiwy", "vikunja"); err != nil {
		t.Fatal(err)
	}
	// The actor handles the release of a call after Call returned: a round trip
	// makes sure it re-armed the idle timers before the clock moves on.
	for _, bot := range []string{"gary", "hiwy"} {
		if err := e.sv.Prewarm(asBot(bot), "vikunja"); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(20 * time.Millisecond)
	e.clk.Advance(4 * time.Minute)
	if err := e.call("gary", "vikunja"); err != nil {
		t.Fatal(err)
	}
	// Let the actor take the release of the call before the clock moves on.
	if err := e.sv.Prewarm(asBot("gary"), "vikunja"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	e.clk.Advance(2 * time.Minute) // hiwy: 6 min idle, gary: 2
	eventually(t, "hiwy to sleep", func() bool {
		info, _ := e.sv.InfoFor("hiwy", "vikunja")
		return info.Status == StatusSleeping
	})
	if info, _ := e.sv.InfoFor("gary", "vikunja"); info.Status != StatusUp {
		t.Errorf("status for gary = %q, want up", info.Status)
	}
	// hiwy's next call connects again; gary's connection stays.
	before := len(e.connections())
	if err := e.call("hiwy", "vikunja"); err != nil {
		t.Fatal(err)
	}
	if n := len(e.connections()); n != before+1 {
		t.Errorf("connections %d -> %d, want one more", before, n)
	}
}

// wake_server and sleep_server act on the instance of the bot.
func TestBotVarsWakeAndSleepAreOwn(t *testing.T) {
	e := newVarsEnv(t, varsCfg)
	e.withTokens()
	if err := e.call("gary", "vikunja"); err != nil {
		t.Fatal(err)
	}
	if err := e.sv.Wake(asBot("hiwy"), "vikunja"); err != nil {
		t.Fatalf("Wake(template) = %v, want no ErrAlwaysRunning", err)
	}
	if n := len(e.connections()); n != 2 {
		t.Fatalf("%d connections, want 2", n)
	}
	if err := e.sv.Sleep(asBot("hiwy"), "vikunja"); err != nil {
		t.Fatal(err)
	}
	if info, _ := e.sv.InfoFor("hiwy", "vikunja"); info.Status != StatusSleeping {
		t.Errorf("hiwy after sleep = %q", info.Status)
	}
	if info, _ := e.sv.InfoFor("gary", "vikunja"); info.Status != StatusUp {
		t.Errorf("gary after hiwy's sleep = %q, want up", info.Status)
	}
	// A bot that never called sleeps already.
	if err := e.sv.Sleep(asBot("cody"), "vikunja"); err != nil {
		t.Errorf("Sleep without an instance = %v", err)
	}
}

const reloadCfgTpl = `{"mcpServers": {
	"vikunja": {"url": "http://UP/mcp?user=${bot.name}&team=${bot.label.team}", "headers": {"Authorization": "Bearer ${file:DIR/svc-${bot.name}.token}"}},
	"other": {"command": "x"}},
	"roles": {"dev": {"servers": {"allow": ["*"]}, "labels": {"team": "dev"}}},
	"bots": {"gary": {"role": "dev"}, "hiwy": {"role": "dev", "labels": {"team": "LABEL"}}}}`

func reloadCfg(label string) string { return strings.ReplaceAll(reloadCfgTpl, "LABEL", label) }

// A changed token file replaces only the instance of that bot.
func TestBotVarsReload(t *testing.T) {
	e := newVarsEnv(t, reloadCfg("helfer"))
	e.withTokens()
	for _, bot := range []string{"gary", "hiwy"} {
		if err := e.call(bot, "vikunja"); err != nil {
			t.Fatal(err)
		}
	}
	first := e.connections()
	if files := e.sv.InstanceFiles(); len(files) != 2 {
		t.Fatalf("InstanceFiles() = %+v, want the two files", files)
	}

	e.secret("svc-hiwy.token", "tok-hiwy-2")
	e.reload(reloadCfg("helfer"))
	// The connection of gary stays, hiwy's old one is closed, a new one has the new header.
	eventually(t, "the old instance of hiwy to close", first[1].conn.closed.Load)
	if first[0].conn.closed.Load() {
		t.Error("the instance of gary was closed by a change of hiwy's file")
	}
	if err := e.call("gary", "vikunja"); err != nil {
		t.Fatal(err)
	}
	if err := e.call("hiwy", "vikunja"); err != nil {
		t.Fatal(err)
	}
	after := e.connections()
	if len(after) != 3 {
		t.Fatalf("%d connections, want 3 (gary 1, hiwy 2)", len(after))
	}
	if after[2].headers["Authorization"] != "Bearer tok-hiwy-2" || !strings.Contains(after[2].url, "user=hiwy") {
		t.Errorf("new instance: %q %v", after[2].url, after[2].headers)
	}

	// The files are watched in their new state.
	for _, f := range e.sv.InstanceFiles() {
		if f.Failure != "" {
			t.Errorf("file %s: %s", f.Path, f.Failure)
		}
	}

	// A label of a bot changes its instance at the reload, the other stays.
	e.reload(reloadCfg("neu"))
	eventually(t, "the second instance of hiwy to close", after[2].conn.closed.Load)
	if err := e.call("hiwy", "vikunja"); err != nil {
		t.Fatal(err)
	}
	after = e.connections()
	if len(after) != 4 || !strings.Contains(after[3].url, "team=neu") {
		t.Fatalf("after the label change: %d connections, last %q", len(after), after[len(after)-1].url)
	}
	if first[0].conn.closed.Load() {
		t.Error("the instance of gary was closed by a label change of hiwy")
	}

	// Removing the server ends all its instances.
	e.reload(`{"mcpServers": {"other": {"command": "x"}}}`)
	eventually(t, "the instance of gary to close", first[0].conn.closed.Load)
	eventually(t, "the last instance of hiwy to close", after[3].conn.closed.Load)
	if _, err := e.sv.InfoFor("gary", "vikunja"); !errors.Is(err, ErrUnknownServer) {
		t.Errorf("InfoFor(removed) = %v, want ErrUnknownServer", err)
	}
	if n := len(e.sv.InstanceFiles()); n != 0 {
		t.Errorf("%d instance files after removing the server", n)
	}
}

// A file that is missing for one bot is an error of that bot's instance, and
// the file is watched, so that it recovers when it appears.
func TestBotVarsMissingFileOfOneBot(t *testing.T) {
	e := newVarsEnv(t, reloadCfg("helfer"))
	e.secret("svc-gary.token", "tok-gary")
	if err := e.call("gary", "vikunja"); err != nil {
		t.Fatal(err)
	}
	err := e.call("hiwy", "vikunja")
	if !errors.Is(err, ErrConfig) || !strings.Contains(err.Error(), "svc-hiwy.token") {
		t.Fatalf("call without the file = %v, want ErrConfig naming the file", err)
	}
	if n := len(e.connections()); n != 1 {
		t.Errorf("%d connections, want 1 (gary's)", n)
	}
	watched := false
	for _, f := range e.sv.InstanceFiles() {
		if strings.HasSuffix(f.Path, "svc-hiwy.token") && f.Failure != "" {
			watched = true
		}
	}
	if !watched {
		t.Errorf("the missing file is not watched: %+v", e.sv.InstanceFiles())
	}
	e.secret("svc-hiwy.token", "tok-hiwy")
	if err := e.call("hiwy", "vikunja"); err != nil {
		t.Errorf("call after the file appeared = %v", err)
	}
}

// At most MaxBotInstances instances: the next bot with other values gets an
// error, a bot with the values of an existing instance does not.
func TestBotVarsLimit(t *testing.T) {
	e := newVarsEnv(t, varsCfg, func(o *Options) { o.MaxBotInstances = 2 })
	e.withTokens()
	if err := e.call("gary", "vikunja"); err != nil {
		t.Fatal(err)
	}
	if err := e.call("cody", "vikunja"); err != nil {
		t.Fatal(err)
	}
	err := e.call("hiwy", "vikunja")
	if !errors.Is(err, ErrTooManyInstances) {
		t.Fatalf("third instance: error = %v, want ErrTooManyInstances", err)
	}
	if n := len(e.connections()); n != 2 {
		t.Errorf("%d connections, want 2: no growth", n)
	}
	// Existing instances keep working, and the error repeats.
	if err := e.call("gary", "vikunja"); err != nil {
		t.Errorf("gary after the limit: %v", err)
	}
	if err := e.call("hiwy", "vikunja"); !errors.Is(err, ErrTooManyInstances) {
		t.Errorf("repeated: %v", err)
	}
}

// What cannot be resolved makes no instance and no connection.
func TestBotVarsCannotWithoutABot(t *testing.T) {
	e := newVarsEnv(t, varsCfg)
	e.withTokens()
	for name, ctx := range map[string]context.Context{
		"no bot":     context.Background(),
		"empty name": auth.WithBot(context.Background(), ""),
	} {
		if _, err := e.sv.Call(ctx, "vikunja", "echo", nil); !errors.Is(err, ErrConfig) {
			t.Errorf("%s: Call = %v, want ErrConfig", name, err)
		}
		if _, err := e.sv.Tools(ctx, "vikunja"); !errors.Is(err, ErrConfig) {
			t.Errorf("%s: Tools = %v, want ErrConfig", name, err)
		}
		if err := e.sv.Wake(ctx, "vikunja"); !errors.Is(err, ErrConfig) {
			t.Errorf("%s: Wake = %v, want ErrConfig", name, err)
		}
	}
	// The shell is a server with a config error for callers without a bot.
	if info, _ := e.sv.Info("vikunja"); info.Status != StatusConfigError {
		t.Errorf("Info(no bot) = %q, want config_error", info.Status)
	}
	if n := len(e.connections()); n != 0 {
		t.Errorf("%d connections", n)
	}
}

// A bot whose name or access does not allow a resolution gets nothing: a name
// that is no bot name, a bot whose entry has a mistake.
func TestBotVarsCannotForABotWithoutAccess(t *testing.T) {
	js := `{"mcpServers": {"vikunja": {"url": "http://UP/${bot.name}"}},
		"roles": {"dev": {"servers": {"allow": ["*"]}}},
		"bots": {"broken": {"role": "dev", "labels": {"team": "A.B"}}, "fine": {"role": "dev"}}}`
	e := newVarsEnv(t, js)
	for _, bot := range []string{"broken", "../x", "A", "a b", "a\r\nb", strings.Repeat("a", 65)} {
		if err := e.call(bot, "vikunja"); !errors.Is(err, ErrConfig) {
			t.Errorf("bot %q: Call = %v, want ErrConfig", bot, err)
		}
	}
	if n := len(e.connections()); n != 0 {
		t.Errorf("%d connections", n)
	}
	if err := e.call("fine", "vikunja"); err != nil {
		t.Errorf("fine: %v", err)
	}
}

// Neither a message nor a log line has a resolved URL or header, a token or a
// label value.
func TestBotVarsCannotLeakValues(t *testing.T) {
	e := newVarsEnv(t, varsCfg)
	e.withTokens()
	var all strings.Builder
	for _, bot := range []string{"gary", "hiwy"} {
		if err := e.call(bot, "vikunja"); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.call("cody", "vikunja"); err != nil {
		all.WriteString(err.Error())
	}
	for _, bot := range []string{"gary", "hiwy", "cody"} {
		info, _ := e.sv.InfoFor(bot, "vikunja")
		all.WriteString(info.LastError)
		all.WriteString(info.Config.URL)
		for _, v := range info.Config.Headers {
			all.WriteString(v)
		}
	}
	all.WriteString(e.logs.String())
	for _, secret := range []string{"tok-gary", "tok-hiwy", "tok-cody", "user=hiwy", "team=helfer", "team=dev"} {
		if strings.Contains(all.String(), secret) {
			t.Errorf("the output has %q", secret)
		}
	}
	if !strings.Contains(e.logs.String(), "instance=") {
		t.Errorf("the log does not name the instance:\n%s", e.logs.String())
	}
}

// A server that stops being a template loses its instances and is served as before.
func TestBotVarsStopsBeingATemplate(t *testing.T) {
	e := newVarsEnv(t, reloadCfg("helfer"))
	e.withTokens()
	if err := e.call("gary", "vikunja"); err != nil {
		t.Fatal(err)
	}
	first := e.connections()
	e.reload(`{"mcpServers": {"vikunja": {"url": "http://UP/fixed"}}}`)
	eventually(t, "the instance to close", first[0].conn.closed.Load)
	if e.sv.IsTemplate("vikunja") {
		t.Error("still a template")
	}
	if err := e.call("gary", "vikunja"); err != nil {
		t.Fatal(err)
	}
}

// After the end of the supervisor the first call of a bot makes no instance:
// nothing would stop it any more.
func TestBotVarsNoInstanceAfterTheEnd(t *testing.T) {
	e := newVarsEnv(t, varsCfg)
	e.withTokens()
	e.once.Do(func() {
		e.stop()
		select {
		case <-e.done:
		case <-time.After(20 * time.Second):
			t.Fatal("Run did not return after cancel")
		}
	})
	if err := e.call("hiwy", "vikunja"); !errors.Is(err, ErrStopped) {
		t.Errorf("first call after the end = %v, want ErrStopped", err)
	}
	e.sv.instMu.Lock()
	n := len(e.sv.insts)
	e.sv.instMu.Unlock()
	if n != 0 {
		t.Errorf("%d instances after the end, want none", n)
	}
	if c := e.connections(); len(c) != 0 {
		t.Errorf("%d connections after the end, want none", len(c))
	}
}
