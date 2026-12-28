package packages

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func installed(t *testing.T, m *Manager, refs ...Ref) {
	t.Helper()
	for _, r := range refs {
		if _, err := ensure(t, m, r); err != nil {
			t.Fatal(err)
		}
	}
}

func gone(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err != nil
}

func holdLock(t *testing.T, m *Manager) func() {
	t.Helper()
	unlock, err := flock(t.Context(), filepath.Join(m.dir, ".install.lock"))
	must(t, err)
	t.Cleanup(unlock)
	return unlock
}

func TestPruneGoesOnAfterAFailure(t *testing.T) {
	m := newTestManager(t, newFakeRunner(t))
	bad, one, two := npmRef("a-bad", "1.0.0", ""), npmRef("b-tool", "1.0.0", ""), pypiRef("tool", "1.0", "", "")
	installed(t, m, bad, one, two)
	// A marker that cannot be removed, also not by root.
	marker := filepath.Join(m.metaDir(bad), markerName)
	must(t, os.Remove(marker))
	must(t, os.MkdirAll(filepath.Join(marker, "x"), 0o755))

	removed, err := m.Prune(t.Context(), nil, false)
	if err == nil || !strings.Contains(err.Error(), m.Dir(bad)) {
		t.Errorf("Prune error = %v, want one that names %s", err, m.Dir(bad))
	}
	want := []string{m.Dir(one), m.Dir(two)}
	if !slices.Equal(removed, want) {
		t.Errorf("Prune = %v, want %v", removed, want)
	}
	if !gone(t, m.Dir(one)) || !gone(t, m.Dir(two)) || gone(t, m.Dir(bad)) {
		t.Error("want only the package that cannot be removed to be left")
	}
}

func TestPruneStopsWhenTheContextEnds(t *testing.T) {
	m := newTestManager(t, newFakeRunner(t))
	ref := npmRef("tool", "1.0.0", "")
	installed(t, m, ref)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	removed, err := m.Prune(ctx, nil, false)
	if !errors.Is(err, context.Canceled) || len(removed) != 0 || gone(t, m.Dir(ref)) {
		t.Errorf("Prune = %v, %v; want nothing removed and the context's error", removed, err)
	}
}

// Prune waits for a running install and lists only afterwards.
func TestPruneWaitsForTheInstallLock(t *testing.T) {
	m := newTestManager(t, newFakeRunner(t))
	var log bytes.Buffer
	m.log = slog.New(slog.NewTextHandler(&log, nil))
	ref := npmRef("tool", "1.0.0", "")
	installed(t, m, ref)
	log.Reset()
	unlock := holdLock(t, m)
	type result struct {
		removed []string
		err     error
	}
	done := make(chan result, 1)
	go func() {
		removed, err := m.Prune(t.Context(), nil, false)
		done <- result{removed, err}
	}()
	select {
	case r := <-done:
		t.Fatalf("Prune = %v, %v while the lock was held, want it to wait", r.removed, r.err)
	case <-time.After(500 * time.Millisecond):
	}
	if gone(t, m.Dir(ref)) {
		t.Fatal("Prune removed a package while the lock was held")
	}
	// What the running install creates is there when Prune lists.
	late := filepath.Join(m.dir, "npm", "late@1.0.0")
	must(t, os.Mkdir(late, 0o755))
	unlock()
	r := <-done
	if want := []string{late, m.Dir(ref)}; r.err != nil || !slices.Equal(r.removed, want) {
		t.Errorf("Prune = %v, %v; want %v", r.removed, r.err, want)
	}
	if !strings.Contains(log.String(), "waiting for a running install") {
		t.Errorf("log = %q, want a line about the wait", log.String())
	}
}

func TestPruneRemovesNothingWhenTheLockStaysTaken(t *testing.T) {
	m := newTestManager(t, newFakeRunner(t))
	ref := npmRef("tool", "1.0.0", "")
	installed(t, m, ref)
	holdLock(t, m)
	m.timeout = 300 * time.Millisecond
	removed, err := m.Prune(t.Context(), nil, false)
	if !errors.Is(err, context.DeadlineExceeded) || len(removed) != 0 || gone(t, m.Dir(ref)) {
		t.Errorf("Prune = %v, %v; want an error and nothing removed", removed, err)
	}
}

func TestPruneDryRunTakesNoLock(t *testing.T) {
	m := newTestManager(t, newFakeRunner(t))
	ref := npmRef("tool", "1.0.0", "")
	installed(t, m, ref)
	unlock := holdLock(t, m)
	start := time.Now()
	removed, err := m.Prune(t.Context(), nil, true)
	if err != nil || !slices.Equal(removed, []string{m.Dir(ref)}) || time.Since(start) > 5*time.Second {
		t.Errorf("Prune(dry run) = %v, %v after %v; want the list at once", removed, err, time.Since(start))
	}
	unlock()
	lock := filepath.Join(m.dir, ".install.lock")
	must(t, os.Remove(lock))
	if _, err := m.Prune(t.Context(), nil, true); err != nil || !gone(t, lock) {
		t.Errorf("Prune(dry run) error = %v, lock file gone %t; want nothing created", err, gone(t, lock))
	}
}

func TestPruneRemovesFilesWithoutAnInstall(t *testing.T) {
	m := newTestManager(t, newFakeRunner(t))
	keep, old := npmRef("tool", "2.0.0", ""), pypiRef("tool", "1.0", "", "")
	installed(t, m, keep, old)
	must(t, os.RemoveAll(m.Dir(keep)))
	must(t, os.RemoveAll(m.Dir(old)))
	want := []string{m.metaDir(old)}
	for _, dryRun := range []bool{true, false} {
		removed, err := m.Prune(t.Context(), []Ref{keep}, dryRun)
		if err != nil || !slices.Equal(removed, want) {
			t.Errorf("Prune(dry run %t) = %v, %v; want %v", dryRun, removed, err, want)
		}
		if gone(t, m.metaDir(old)) == dryRun || gone(t, m.metaDir(keep)) {
			t.Errorf("Prune(dry run %t): wrong files removed", dryRun)
		}
	}
}

func TestPruneWithoutAPackagesDir(t *testing.T) {
	m := newTestManager(t, newFakeRunner(t))
	for _, dryRun := range []bool{true, false} {
		removed, err := m.Prune(t.Context(), nil, dryRun)
		if err != nil || len(removed) != 0 || !gone(t, m.dir) {
			t.Errorf("Prune(dry run %t) = %v, %v; want nothing, and nothing created", dryRun, removed, err)
		}
	}
}
