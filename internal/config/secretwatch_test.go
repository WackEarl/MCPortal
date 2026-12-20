package config

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
)

// newSecretWatcher writes the config, makes the watcher and loads it.
func newSecretWatcher(t *testing.T, dir, js string) (*Watcher, string, *Config) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mcp.json")
	writeConfig(t, path, js, time.Now().Add(-time.Hour))
	w := NewWatcher(path, env(nil), clock.NewFake(time.Unix(0, 0)), WithSecretsDir(dir))
	cfg, err := w.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return w, path, cfg
}

func writeConfig(t *testing.T, path, content string, mtime time.Time) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func chtimes(t *testing.T, path string, mtime time.Time) {
	t.Helper()
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

// poll is one check of the watcher.
func poll(t *testing.T, w *Watcher) (*Config, bool, error) {
	t.Helper()
	return w.check(t.Context())
}

func wantQuiet(t *testing.T, w *Watcher, why string) {
	t.Helper()
	if cfg, changed, err := poll(t, w); changed || err != nil {
		t.Fatalf("%s: check() = changed %v (%v), error %v; want nothing", why, changed, cfg != nil, err)
	}
}

func wantChange(t *testing.T, w *Watcher, why string) *Config {
	t.Helper()
	cfg, changed, err := poll(t, w)
	if err != nil || !changed {
		t.Fatalf("%s: check() = changed %v, error %v; want a change", why, changed, err)
	}
	return cfg
}

// A token is rotated with a file of the same length, and a copy that keeps
// the time (cp -p, rsync -t) changes neither size nor mtime. The change is
// found all the same.
func TestWatcherSeesASecretRotatedWithTheSameSizeAndTime(t *testing.T) {
	dir, _, _ := secretTestDirs(t)
	p := putSecret(t, dir, "token", "aaaa-token\n")
	past := time.Now().Add(-time.Hour)
	chtimes(t, p, past)
	w, _, first := newSecretWatcher(t, dir, envJSON("${file:"+p+"}"))
	if got := first.Servers["s"].Env["K"]; got != "aaaa-token" {
		t.Fatalf("first value = %q", got)
	}
	wantQuiet(t, w, "nothing happened")
	if err := os.WriteFile(p, []byte("bbbb-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	chtimes(t, p, past)
	cfg := wantChange(t, w, "same size, same time")
	if got := cfg.Servers["s"].Env["K"]; got != "bbbb-token" {
		t.Errorf("new value = %q, want bbbb-token", got)
	}
	wantQuiet(t, w, "after the change")
}

// A file that is touched or gets another line break has the same value: no
// reload (a reload restarts the servers that use it).
func TestWatcherIgnoresAFileWithTheSameValue(t *testing.T) {
	dir, _, _ := secretTestDirs(t)
	p := putSecret(t, dir, "token", "the-token\n")
	w, _, _ := newSecretWatcher(t, dir, envJSON("${file:"+p+"}"))
	chtimes(t, p, time.Now().Add(time.Minute))
	wantQuiet(t, w, "touched")
	if err := os.WriteFile(p, []byte("the-token\r\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantQuiet(t, w, "another line break")
	if err := os.WriteFile(p, []byte("the-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantQuiet(t, w, "no line break")
	if err := os.WriteFile(p, []byte("the-token \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantChange(t, w, "a trailing space is part of the value")
}

func TestWatcherSeesAFileAppearAndGo(t *testing.T) {
	dir, _, _ := secretTestDirs(t)
	p := filepath.Join(dir, "later")
	w, _, first := newSecretWatcher(t, dir, envJSON("${file:"+p+"}"))
	if !strings.Contains(first.Servers["s"].Error, "does not exist") {
		t.Fatalf("first Error = %q", first.Servers["s"].Error)
	}
	wantQuiet(t, w, "still missing")

	putSecret(t, dir, "later", "now-there\n")
	cfg := wantChange(t, w, "the file appears")
	if s := cfg.Servers["s"]; s.Error != "" || s.Env["K"] != "now-there" {
		t.Errorf("server after the file appeared: Error = %q, value = %q", s.Error, s.Env["K"])
	}
	wantQuiet(t, w, "after it appeared")

	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	cfg = wantChange(t, w, "the file goes")
	if !strings.Contains(cfg.Servers["s"].Error, "does not exist") {
		t.Errorf("Error after the file went = %q", cfg.Servers["s"].Error)
	}
	wantQuiet(t, w, "after it went")

	// From one kind of failure to another is a change too.
	putSecret(t, dir, "later", strings.Repeat("x", MaxSecretFileBytes+1))
	if cfg = wantChange(t, w, "too large"); !strings.Contains(cfg.Servers["s"].Error, "larger than 64 KiB") {
		t.Errorf("Error = %q", cfg.Servers["s"].Error)
	}
}

// A link that is turned to another file with the same content and time is a
// change, because the file it names is no longer allowed.
func TestWatcherSeesALinkTurnedOutOfTheDirectory(t *testing.T) {
	dir, _, outside := secretTestDirs(t)
	putSecret(t, dir, "a", "same-content\n")
	putSecret(t, outside, "b", "same-content\n")
	link := filepath.Join(dir, "current")
	if err := os.Symlink("a", link); err != nil {
		t.Fatal(err)
	}
	w, _, first := newSecretWatcher(t, dir, envJSON("${file:"+link+"}"))
	if first.Servers["s"].Error != "" {
		t.Fatalf("first Error = %q", first.Servers["s"].Error)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "b"), link); err != nil {
		t.Fatal(err)
	}
	cfg := wantChange(t, w, "the link leaves the directory")
	if !strings.Contains(cfg.Servers["s"].Error, "outside the secrets directory") {
		t.Errorf("Error = %q", cfg.Servers["s"].Error)
	}
}

// Only what uses the file is rebuilt: the server and the receiver that name
// it. The others are equal after the reload, so the supervisor and the
// dispatcher leave them alone.
func TestWatcherReloadTouchesOnlyWhatUsesTheFile(t *testing.T) {
	dir, _, _ := secretTestDirs(t)
	a := putSecret(t, dir, "a", "token-a-0123456789\n")
	b := putSecret(t, dir, "b", "token-b-0123456789\n")
	js := fmt.Sprintf(`{"mcpServers": {
		"s1": {"command": "x", "env": {"T": "${file:%[1]s}"}},
		"s2": {"command": "x", "env": {"T": "${file:%[2]s}"}},
		"s3": {"url": "https://s3.example/mcp", "headers": {"Authorization": "Bearer ${file:%[1]s}"}},
		"s4": {"command": "x"}},
		"events": {"r1": {"url": "https://h.example/1", "secret": "${file:%[1]s}"},
		"r2": {"url": "https://h.example/2", "secret": "${file:%[2]s}"},
		"r3": {"url": "https://h.example/3", "secret": "0123456789abcdef-x", "headers": {"Authorization": "Bearer ${file:%[1]s}"}}}}`, a, b)
	w, _, old := newSecretWatcher(t, dir, js)
	if err := os.WriteFile(a, []byte("token-A-0123456789\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	newCfg := wantChange(t, w, "file a")

	var got []string
	for _, ch := range Diff(old, newCfg) {
		got = append(got, fmt.Sprintf("%s:%s:%v", ch.Name, ch.Kind, ch.Fields))
	}
	if want := []string{"s1:restart:[env]", "s3:restart:[headers]"}; !slices.Equal(got, want) {
		t.Errorf("Diff = %v, want %v", got, want)
	}
	byName := func(c *Config, name string) any {
		for _, r := range c.Events {
			if r.Name == name {
				return r
			}
		}
		t.Fatalf("receiver %s missing", name)
		return nil
	}
	for name, wantEqual := range map[string]bool{"r1": false, "r2": true, "r3": false} {
		if got := reflect.DeepEqual(byName(old, name), byName(newCfg, name)); got != wantEqual {
			t.Errorf("receiver %s unchanged = %v, want %v", name, got, wantEqual)
		}
	}
}

// The files that a config names are the files that count: when the config
// stops naming one, its changes are no news, and a new name is watched.
func TestWatcherFollowsTheFilesOfTheConfig(t *testing.T) {
	dir, _, _ := secretTestDirs(t)
	a := putSecret(t, dir, "a", "aaaa\n")
	b := putSecret(t, dir, "b", "bbbb\n")
	w, path, _ := newSecretWatcher(t, dir, envJSON("${file:"+a+"}"))
	writeConfig(t, path, envJSON("${file:"+b+"}"), time.Now().Add(-30*time.Minute))
	if cfg := wantChange(t, w, "the config names b"); cfg.Servers["s"].Env["K"] != "bbbb" {
		t.Fatalf("value = %q", cfg.Servers["s"].Env["K"])
	}
	if err := os.WriteFile(a, []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantQuiet(t, w, "a is no longer named")
	if err := os.WriteFile(b, []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg := wantChange(t, w, "b is named"); cfg.Servers["s"].Env["K"] != "changed" {
		t.Errorf("value = %q", cfg.Servers["s"].Env["K"])
	}
	// A config without a reference watches nothing.
	writeConfig(t, path, `{"mcpServers": {"s": {"command": "x"}}}`, time.Now().Add(-20*time.Minute))
	wantChange(t, w, "no reference")
	if err := os.WriteFile(b, []byte("again\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantQuiet(t, w, "nothing is named")
}

// A config that cannot be read and a secret that changes at the same time:
// one error, then quiet, not one error per poll.
func TestWatcherReportsABrokenConfigOnce(t *testing.T) {
	dir, _, _ := secretTestDirs(t)
	p := putSecret(t, dir, "token", "first\n")
	w, path, _ := newSecretWatcher(t, dir, envJSON("${file:"+p+"}"))
	writeConfig(t, path, `{`, time.Now().Add(-30*time.Minute))
	if err := os.WriteFile(p, []byte("second\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, changed, err := poll(t, w); changed || err == nil {
		t.Fatalf("check() = changed %v, error %v; want the error of the config", changed, err)
	}
	wantQuiet(t, w, "the same state, second poll")
	wantQuiet(t, w, "the same state, third poll")
	// A valid config is taken, with the value of now.
	writeConfig(t, path, envJSON("${file:"+p+"}"), time.Now().Add(-10*time.Minute))
	if cfg := wantChange(t, w, "the config is fixed"); cfg.Servers["s"].Env["K"] != "second" {
		t.Errorf("value = %q, want second", cfg.Servers["s"].Env["K"])
	}
}

// The poll loop itself, with the fake clock: a secret that is replaced shows
// up as a config with the new value.
func TestWatcherRunReloadsOnASecretChange(t *testing.T) {
	dir, _, _ := secretTestDirs(t)
	p := putSecret(t, dir, "token", "old-value\n")
	path := filepath.Join(t.TempDir(), "mcp.json")
	writeConfig(t, path, envJSON("${file:"+p+"}"), time.Now().Add(-time.Hour))
	clk := clock.NewFake(time.Unix(0, 0))
	w := NewWatcher(path, env(nil), clk, WithSecretsDir(dir))
	if _, err := w.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	changes := make(chan *Config, 4)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		_ = w.Run(ctx, func(_ context.Context, c *Config) { changes <- c }, func(context.Context, error) {})
	}()
	tick := func() {
		t.Helper()
		if !clk.WaitForTimers(1, 5*time.Second) {
			t.Fatal("watcher timer not armed")
		}
		clk.Advance(PollInterval)
	}
	tick()
	select {
	case c := <-changes:
		t.Fatalf("change without a change: %v", c.Servers["s"].Env)
	case <-time.After(100 * time.Millisecond):
	}
	if err := os.WriteFile(p, []byte("new-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tick()
	select {
	case c := <-changes:
		if got := c.Servers["s"].Env["K"]; got != "new-value" {
			t.Errorf("value = %q, want new-value", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the new secret was not reported")
	}
}

// The files are replaced all the time while the watcher polls and Parse runs
// elsewhere: no half value, no error, and the last value is found.
// Run with -race.
func TestWatcherWhileTheSecretIsReplaced(t *testing.T) {
	dir, _, _ := secretTestDirs(t)
	p := putSecret(t, dir, "token", "v-0000\n")
	w, _, _ := newSecretWatcher(t, dir, envJSON("${file:"+p+"}"))
	var wg sync.WaitGroup
	stop := make(chan struct{})
	var rotations int
	wg.Go(func() {
		tmp := filepath.Join(dir, "token.tmp")
		for i := 1; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if err := os.WriteFile(tmp, fmt.Appendf(nil, "v-%04d\n", i), 0o600); err != nil {
				t.Error(err)
				return
			}
			if err := os.Rename(tmp, p); err != nil {
				t.Error(err)
				return
			}
			rotations = i
		}
	})
	last := "v-0000"
	for range 200 {
		cfg, changed, err := poll(t, w)
		if err != nil {
			t.Fatalf("check() error = %v", err)
		}
		if !changed {
			continue
		}
		s := cfg.Servers["s"]
		if s.Error != "" || len(s.Env["K"]) != len("v-0000") || !strings.HasPrefix(s.Env["K"], "v-") {
			t.Fatalf("reloaded server: Error = %q, value = %q; want a whole value", s.Error, s.Env["K"])
		}
		last = s.Env["K"]
	}
	close(stop)
	wg.Wait()
	// Everything is written: the next poll ends on the last value.
	w2 := rotations
	final := fmt.Sprintf("v-%04d", w2)
	if last != final {
		cfg, changed, err := poll(t, w)
		if err != nil || (!changed && last != final) {
			t.Fatalf("after the last write: changed %v, error %v, last value %q, want %q", changed, err, last, final)
		}
		if changed {
			last = cfg.Servers["s"].Env["K"]
		}
	}
	if last != final {
		t.Errorf("the watcher ended on %q, want the last written value %q", last, final)
	}
}
