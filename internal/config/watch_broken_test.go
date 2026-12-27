package config

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
)

// extraWatch is a running Watcher with files of instances; the counters are
// what it reported since the last call of polls.
type extraWatch struct {
	t     *testing.T
	dir   string
	clk   *clock.Fake
	mtime time.Time

	mu               sync.Mutex
	known            []SecretFile // what the instances were made with
	reloads, reports int
}

const goodConfig = `{"mcpServers": {"a": {"command": "x"}}}`

func newExtraWatch(t *testing.T, files ...string) *extraWatch {
	t.Helper()
	e := &extraWatch{t: t, dir: t.TempDir(), clk: clock.NewFake(time.Unix(0, 0)), mtime: time.Now().Add(-time.Hour)}
	e.config(goodConfig)
	for _, f := range files {
		e.write(f, "old")
		e.use(f)
	}
	w := NewWatcher(filepath.Join(e.dir, "mcp.json"), env(nil), e.clk, WithSecretsDir(e.dir))
	if _, err := w.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	w.SetExtraFiles(func() []SecretFile {
		e.mu.Lock()
		defer e.mu.Unlock()
		return slices.Clone(e.known)
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = w.Run(ctx, func(context.Context, *Config) {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.reloads++
			for i, f := range e.known { // the reload resolves the instances again
				e.known[i] = e.read(f.Path)
			}
		}, func(context.Context, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.reports++
		})
	}()
	t.Cleanup(func() { cancel(); <-done })
	return e
}

func (e *extraWatch) read(path string) SecretFile {
	return readSecret(&secretOptions{dir: e.dir}, path).file
}

// use makes an instance use the file in its present state.
func (e *extraWatch) use(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.known = append(e.known, e.read(filepath.Join(e.dir, name)))
}

func (e *extraWatch) write(name, content string) {
	e.t.Helper()
	if err := os.WriteFile(filepath.Join(e.dir, name), []byte(content), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

// config writes mcp.json with a time that it did not have before.
func (e *extraWatch) config(content string) {
	e.t.Helper()
	e.write("mcp.json", content)
	e.mtime = e.mtime.Add(time.Second)
	if err := os.Chtimes(filepath.Join(e.dir, "mcp.json"), e.mtime, e.mtime); err != nil {
		e.t.Fatal(err)
	}
}

// polls lets the watcher check five times and wants that many reloads and
// reported errors in total.
func (e *extraWatch) polls(what string, reloads, reports int) {
	e.t.Helper()
	armed := func() {
		if !e.clk.WaitForTimers(1, 10*time.Second) {
			e.t.Fatal("watcher timer not armed")
		}
	}
	for range 5 {
		armed()
		e.clk.Advance(PollInterval)
	}
	armed() // the last check is over
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.reloads != reloads || e.reports != reports {
		e.t.Errorf("%s: %d reloads and %d errors in 5 polls, want %d and %d", what, e.reloads, e.reports, reloads, reports)
	}
	e.reloads, e.reports = 0, 0
}

// While mcp.json is broken, a changed file of an instance is reported once per
// state, and its change is not lost.
func TestWatcherBrokenConfigInstanceFileOnce(t *testing.T) {
	e := newExtraWatch(t, "svc-hiwy.token")
	e.write("svc-gary.token", "old")
	e.polls("no change", 0, 0)
	e.config(`{`)
	e.polls("broken config", 0, 1)
	e.write("svc-hiwy.token", "new")
	e.polls("changed file", 0, 1)
	e.write("svc-hiwy.token", "newer")
	e.polls("file changed again", 0, 1)
	e.use("svc-gary.token")
	e.polls("another unchanged file", 0, 0)
	e.config(goodConfig)
	e.polls("config as before", 1, 0)
}

// A state that failed only because of mcp.json is tried again once the config
// is good.
func TestWatcherBrokenConfigInstanceFileOnceThenGood(t *testing.T) {
	e := newExtraWatch(t, "svc-hiwy.token")
	e.config(`{`)
	e.write("svc-hiwy.token", "new")
	e.polls("broken config", 0, 1)
	e.write("svc-hiwy.token", "old")
	e.config(`{"mcpServers": {"b": {"command": "x"}}}`)
	e.polls("another good config", 1, 0)
	e.write("svc-hiwy.token", "new")
	e.polls("the state that failed before", 1, 0)
}
