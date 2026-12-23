package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
)

// A file that only an instance of a template reads is not in the config, so
// the supervisor reports it (SetExtraFiles): a change of it makes the watcher
// parse again.
func TestWatcherFollowsTheFilesOfInstances(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.json")
	if err := os.WriteFile(path, []byte(`{"mcpServers": {"a": {"command": "x"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	tok := filepath.Join(dir, "svc-hiwy.token")
	if err := os.WriteFile(tok, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := NewWatcher(path, env(nil), clock.NewFake(time.Unix(0, 0)), WithSecretsDir(dir))
	if _, err := w.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	// What the instance was made with.
	known := []SecretFile{readSecret(&secretOptions{dir: dir}, tok).file}
	w.SetExtraFiles(func() []SecretFile { return known })
	if _, changed, err := w.check(t.Context()); err != nil || changed {
		t.Fatalf("check without a change = %v, %v, want no change", changed, err)
	}
	if err := os.WriteFile(tok, []byte("new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, changed, err := w.check(t.Context()); err != nil || !changed {
		t.Fatalf("check after the file changed = %v, %v, want a reload", changed, err)
	}
}
