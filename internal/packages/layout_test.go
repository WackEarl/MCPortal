package packages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The tests in this file use the Manager only through its API and look at the
// files on disk: which files MCPortal creates, and which ones it accepts.

// Kinds of files that are not a plain file of the install.
const (
	symlink  = "symbolic link"
	hardlink = "second name"
	fifo     = "named pipe"
)

// place puts a file of the given kind at path; links lead to target.
func place(t *testing.T, kind, path, target string) {
	t.Helper()
	must(t, os.RemoveAll(path))
	must(t, os.MkdirAll(filepath.Dir(path), 0o755))
	switch kind {
	case symlink:
		must(t, os.Symlink(target, path))
	case hardlink:
		must(t, os.Link(target, path))
	case fifo:
		must(t, syscall.Mkfifo(path, 0o666))
		t.Cleanup(func() { // lets go of a reader or writer that waits for it
			if f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0); err == nil {
				_ = f.Close()
			}
		})
	}
}

// outside returns a private file that is not part of any install, and a check
// that it did not change.
func outside(t *testing.T, content string) (path string, unchanged func()) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "outside")
	must(t, os.WriteFile(path, []byte(content), 0o600))
	return path, func() {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil || string(b) != content {
			t.Errorf("the file outside of the install changed: %q, %v", b, err)
		}
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("the mode of the file outside of the install changed: %v, %v", fi.Mode(), err)
		}
	}
}

// ensure calls Ensure and fails the test when it does not come back.
func ensure(t *testing.T, m *Manager, ref Ref) (Entry, error) {
	t.Helper()
	type result struct {
		entry Entry
		err   error
	}
	c := make(chan result, 1)
	go func() {
		e, err := m.Ensure(t.Context(), ref)
		c <- result{e, err}
	}()
	select {
	case r := <-c:
		return r.entry, r.err
	case <-time.After(5 * time.Second):
		t.Fatalf("Ensure(%s) does not come back", ref.Spec)
		return Entry{}, nil
	}
}

// is reports whether c is the command that starts with prefix.
func is(c Cmd, prefix string) bool {
	return strings.HasPrefix(c.Name+" "+strings.Join(c.Args, " "), prefix)
}

func writePadded(t *testing.T, path string) {
	t.Helper()
	b, err := os.ReadFile(path)
	must(t, err)
	b = append(b, strings.Repeat(" ", 16<<20)...)
	must(t, os.WriteFile(path, append(b, '\n'), 0o644))
}

func TestMCPortalCreatesNoFilesInTheInstallDir(t *testing.T) {
	for _, ref := range []Ref{npmRef("tool", "1.0.0", ""), pypiRef("tool", "1.0", "", "")} {
		t.Run(string(ref.Ecosystem), func(t *testing.T) {
			f := newFakeRunner(t)
			m := newTestManager(t, f)
			first := true
			f.before = func(Cmd) {
				if !first {
					return
				}
				first = false
				entries, err := os.ReadDir(m.Dir(ref))
				if err != nil || len(entries) != 0 {
					t.Errorf("before the first command the install directory has %v, %v; want it empty", entries, err)
				}
			}
			for range 2 { // without and with a lock entry
				if _, err := ensure(t, m, ref); err != nil {
					t.Fatalf("Ensure error = %v", err)
				}
				if _, err := os.Lstat(filepath.Join(m.Dir(ref), ".mcportal-installed")); !os.IsNotExist(err) {
					t.Errorf("the marker is in the install directory (%v)", err)
				}
				must(t, os.RemoveAll(m.Dir(ref)))
				first = true
			}
		})
	}
}

// Whatever is at a name in the install directory that MCPortal used to write,
// it does not write there.
func TestInstallWritesOnlyMCPortalsOwnFiles(t *testing.T) {
	tests := []struct {
		ref    Ref
		after  string // the command after which the file appears
		name   string
		locked bool
	}{
		{npmRef("tool", "1.0.0", ""), "npm install", ".mcportal-installed", false},
		{npmRef("tool", "1.0.0", ""), "npm install", "installed.json", false},
		{npmRef("tool", "1.0.0", ""), "npm install", "package.json", false},
		{npmRef("tool", "1.0.0", ""), "npm ci", ".mcportal-installed", true},
		{pypiRef("tool", "1.0", "", ""), "uv venv", "requirements.in", false},
		{pypiRef("tool", "1.0", "", ""), "uv venv", "requirements.txt", true},
		{pypiRef("tool", "1.0", "", ""), "uv pip install", ".mcportal-installed", false},
	}
	for _, tt := range tests {
		for _, kind := range []string{symlink, hardlink, fifo} {
			name := string(tt.ref.Ecosystem) + " " + tt.name + " " + kind
			if tt.locked {
				name += " from the lock"
			}
			t.Run(name, func(t *testing.T) {
				f := newFakeRunner(t)
				m := newTestManager(t, f)
				if tt.locked {
					if _, err := ensure(t, m, tt.ref); err != nil {
						t.Fatal(err)
					}
					must(t, os.RemoveAll(m.Dir(tt.ref)))
				}
				target, unchanged := outside(t, "keep\n")
				f.after = func(c Cmd) {
					if is(c, tt.after) {
						place(t, kind, filepath.Join(m.Dir(tt.ref), tt.name), target)
					}
				}
				if _, err := ensure(t, m, tt.ref); err != nil {
					t.Errorf("Ensure error = %v", err)
				}
				unchanged()
			})
		}
	}
}

// The result of the installer counts only as a plain file of limited size.
func TestInstallerResultMustBeAPlainFile(t *testing.T) {
	tests := []struct {
		ref         Ref
		after, name string
	}{
		{npmRef("tool", "1.0.0", ""), "npm install", "package-lock.json"},
		{pypiRef("tool", "1.0", "", ""), "uv pip compile", "requirements.txt"},
	}
	for _, tt := range tests {
		for _, kind := range []string{symlink, hardlink, fifo, "too large"} {
			t.Run(tt.name+" "+kind, func(t *testing.T) {
				f := newFakeRunner(t)
				m := newTestManager(t, f)
				f.after = func(c Cmd) {
					if !is(c, tt.after) {
						return
					}
					path := filepath.Join(m.Dir(tt.ref), tt.name)
					if kind == "too large" {
						writePadded(t, path)
						return
					}
					b, err := os.ReadFile(path)
					must(t, err)
					target, _ := outside(t, string(b)) // the same content elsewhere
					place(t, kind, path, target)
				}
				_, err := ensure(t, m, tt.ref)
				if !errors.Is(err, ErrInstall) {
					t.Fatalf("Ensure error = %v, want ErrInstall", err)
				}
				if kind == "too large" && !strings.Contains(err.Error(), "larger than 16 MiB") {
					t.Errorf("Ensure error = %v, want the limit in it", err)
				}
				if lf, err := m.readLock(); err != nil || len(lf.Packages) != 0 {
					t.Errorf("lock = %+v, %v; want nothing recorded", lf, err)
				}
				if _, err := os.Lstat(m.Dir(tt.ref)); !os.IsNotExist(err) {
					t.Errorf("the install directory is still there (%v)", err)
				}
			})
		}
	}
}

// The files that decide how a server starts are read from the install only.
func TestEntryFilesMustBeInTheInstall(t *testing.T) {
	npm, pypi := npmRef("tool", "1.0.0", ""), pypiRef("tool", "1.0", "", "")
	data := pypiRef("tool", "1.0", "data-script", "")
	tests := []struct {
		ref  Ref
		path string
	}{
		{npm, "node_modules/tool/package.json"},
		{npm, "node_modules/tool/dist/index.js"},
		{pypi, "venv/lib/python3.12/site-packages/tool-1.0.dist-info/entry_points.txt"},
		{pypi, "venv/bin/tool"},
		{data, "venv/bin/data-script"},
	}
	for _, tt := range tests {
		for _, kind := range []string{symlink, fifo, "link inside"} {
			t.Run(tt.path+" "+kind, func(t *testing.T) {
				f := newFakeRunner(t)
				m := newTestManager(t, f)
				f.after = func(c Cmd) {
					if is(c, "uv pip install") {
						must(t, os.WriteFile(filepath.Join(m.Dir(tt.ref), "venv", "bin", "data-script"), []byte("#!/bin/sh\n"), 0o755))
					}
				}
				if _, err := ensure(t, m, tt.ref); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(m.Dir(tt.ref), filepath.FromSlash(tt.path))
				if kind == "link inside" {
					must(t, os.Rename(path, path+".real"))
					must(t, os.Symlink(filepath.Base(path)+".real", path))
					if _, err := ensure(t, m, tt.ref); err != nil {
						t.Errorf("Ensure with a link inside of the install error = %v", err)
					}
					return
				}
				target := filepath.Join(t.TempDir(), "copy")
				b, err := os.ReadFile(path)
				must(t, err)
				must(t, os.WriteFile(target, b, 0o755))
				place(t, kind, path, target)
				if e, err := ensure(t, m, tt.ref); !errors.Is(err, ErrNoEntry) {
					t.Errorf("Ensure = %+v, %v; want ErrNoEntry", e, err)
				}
			})
		}
	}
}

func TestEntryFilesHaveALimit(t *testing.T) {
	tests := []struct {
		ref  Ref
		path string
	}{
		{npmRef("tool", "1.0.0", ""), "node_modules/tool/package.json"},
		{pypiRef("tool", "1.0", "", ""), "venv/lib/python3.12/site-packages/tool-1.0.dist-info/entry_points.txt"},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			m := newTestManager(t, newFakeRunner(t))
			if _, err := ensure(t, m, tt.ref); err != nil {
				t.Fatal(err)
			}
			writePadded(t, filepath.Join(m.Dir(tt.ref), filepath.FromSlash(tt.path)))
			if _, err := ensure(t, m, tt.ref); !errors.Is(err, ErrNoEntry) || !strings.Contains(err.Error(), "larger than 16 MiB") {
				t.Errorf("Ensure error = %v, want ErrNoEntry with the limit", err)
			}
		})
	}
}

// asOldInstall turns an install into one of MCPortal 1.2.0: the marker and the
// resolved tree are in the install directory, there is no metadata directory.
func asOldInstall(t *testing.T, m *Manager, ref Ref) (marker string) {
	t.Helper()
	lf, err := m.readLock()
	must(t, err)
	e, ok := lf.Packages[m.lockKey(ref)]
	if !ok {
		t.Fatalf("no lock entry for %s", ref.Spec)
	}
	must(t, os.RemoveAll(filepath.Join(m.dir, ".mcportal")))
	name := "package-lock.json"
	if ref.Ecosystem == PyPI {
		name = "requirements.txt"
	}
	must(t, os.WriteFile(filepath.Join(m.Dir(ref), name), []byte(e.Resolved), 0o666))
	b, err := json.Marshal(map[string]string{"sha256": e.SHA256, "installedAt": "2026-12-01T00:00:00Z"})
	must(t, err)
	marker = filepath.Join(m.Dir(ref), ".mcportal-installed")
	must(t, os.WriteFile(marker, b, 0o644))
	return marker
}

func TestInstallsOf120StayValid(t *testing.T) {
	for _, ref := range []Ref{npmRef("tool", "1.0.0", ""), pypiRef("tool", "1.0", "", "")} {
		for _, lostLock := range []bool{false, true} {
			name := string(ref.Ecosystem)
			if lostLock {
				name += " without the lock"
			}
			t.Run(name, func(t *testing.T) {
				f := newFakeRunner(t)
				m := newTestManager(t, f)
				if _, err := ensure(t, m, ref); err != nil {
					t.Fatal(err)
				}
				asOldInstall(t, m, ref)
				if lostLock {
					must(t, os.Remove(m.lockPath))
				}
				before := f.count("")
				if _, err := ensure(t, m, ref); err != nil {
					t.Fatalf("Ensure error = %v", err)
				}
				if n := f.count("") - before; n != 0 {
					t.Errorf("%d installer commands ran, want none", n)
				}
				if !m.Installed(ref) {
					t.Error("Installed = false")
				}
			})
		}
	}
}

func TestOldMarkerMustBeAPlainFile(t *testing.T) {
	ref := npmRef("tool", "1.0.0", "")
	for _, kind := range []string{symlink, hardlink, fifo} {
		t.Run(kind, func(t *testing.T) {
			f := newFakeRunner(t)
			m := newTestManager(t, f)
			if _, err := ensure(t, m, ref); err != nil {
				t.Fatal(err)
			}
			marker := asOldInstall(t, m, ref)
			b, err := os.ReadFile(marker)
			must(t, err)
			target, unchanged := outside(t, string(b))
			place(t, kind, marker, target)
			if _, err := ensure(t, m, ref); err != nil {
				t.Fatalf("Ensure error = %v", err)
			}
			if n := f.count("npm ci"); n != 1 {
				t.Errorf("npm ci ran %d times, want 1: installed again from the lock", n)
			}
			unchanged()
		})
	}
}

// Without a lock entry the resolved tree of an old install is taken over only
// from a plain file.
func TestOldResolvedTreeMustBeAPlainFile(t *testing.T) {
	ref := npmRef("tool", "1.0.0", "")
	for _, kind := range []string{symlink, hardlink, fifo} {
		t.Run(kind, func(t *testing.T) {
			f := newFakeRunner(t)
			m := newTestManager(t, f)
			if _, err := ensure(t, m, ref); err != nil {
				t.Fatal(err)
			}
			asOldInstall(t, m, ref)
			path := filepath.Join(m.Dir(ref), "package-lock.json")
			b, err := os.ReadFile(path)
			must(t, err)
			target, unchanged := outside(t, string(b))
			place(t, kind, path, target)
			must(t, os.Remove(m.lockPath))
			if _, err := ensure(t, m, ref); err != nil {
				t.Fatalf("Ensure error = %v", err)
			}
			if n := f.count("npm install"); n != 2 {
				t.Errorf("npm install ran %d times, want 2: resolved again", n)
			}
			unchanged()
		})
	}
}

// The marker alone does not make an install: the install directory must be
// there, be a directory and be closed.
func TestInstalledNeedsAClosedInstallDir(t *testing.T) {
	ref := npmRef("tool", "1.0.0", "")
	tests := map[string]func(t *testing.T, dir string){
		"missing":        func(t *testing.T, dir string) { t.Helper(); must(t, os.RemoveAll(dir)) },
		"group writable": func(t *testing.T, dir string) { t.Helper(); must(t, os.Chmod(dir, 0o775)) },
		"open":           func(t *testing.T, dir string) { t.Helper(); must(t, os.Chmod(dir, 0o757)) },
		"a link": func(t *testing.T, dir string) {
			t.Helper()
			other := filepath.Join(t.TempDir(), "other")
			must(t, os.Rename(dir, other))
			must(t, os.Symlink(other, dir))
		},
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			f := newFakeRunner(t)
			m := newTestManager(t, f)
			if _, err := ensure(t, m, ref); err != nil {
				t.Fatal(err)
			}
			change(t, m.Dir(ref))
			if m.Installed(ref) {
				t.Error("Installed = true")
			}
			if _, err := ensure(t, m, ref); err != nil {
				t.Fatalf("Ensure error = %v", err)
			}
			if n := f.count("npm ci"); n != 1 || !m.Installed(ref) {
				t.Errorf("npm ci ran %d times, Installed = %t; want one new install from the lock", n, m.Installed(ref))
			}
		})
	}
}

func TestInstallDirIsClosedAfterTheInstall(t *testing.T) {
	ref := npmRef("tool", "1.0.0", "")
	f := newFakeRunner(t)
	m := newTestManager(t, f)
	f.after = func(c Cmd) {
		if is(c, "npm install") {
			must(t, os.Chmod(m.Dir(ref), 0o777))
		}
	}
	if _, err := ensure(t, m, ref); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(m.Dir(ref))
	if err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("mode of the install directory = %v, %v; want 0755", fi.Mode(), err)
	}
}

func TestNothingIsInstalledIntoAWritablePackagesDir(t *testing.T) {
	installed, next := npmRef("tool", "1.0.0", ""), npmRef("tool", "2.0.0", "")
	uid, gid := uint32(10001), uint32(10001)
	for _, level := range []string{"", "npm"} {
		t.Run("level "+level, func(t *testing.T) {
			f := newFakeRunner(t)
			m := newTestManager(t, f)
			if _, err := ensure(t, m, installed); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(m.dir, level)
			must(t, os.Chmod(dir, 0o777))
			m2 := New(t.Context(), Options{Dir: m.dir, Runner: f, ChildUID: &uid, ChildGID: &gid})
			t.Cleanup(m2.Close)

			before := f.count("")
			_, err := ensure(t, m2, next)
			if !errors.Is(err, ErrInstall) {
				t.Fatalf("Ensure error = %v, want ErrInstall", err)
			}
			for _, want := range []string{dir + " is writable for the servers (UID 10001)", "mode 0777", "chmod 0755 '" + dir + "'"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Ensure error = %v, want %q in it", err, want)
				}
			}
			if n := f.count("") - before; n != 0 {
				t.Errorf("%d installer commands ran, want none", n)
			}
			if e, err := ensure(t, m2, installed); err != nil || e.Command == "" {
				t.Errorf("Ensure of the installed package = %+v, %v; want it to start", e, err)
			}
		})
	}
}

// An installer that hangs ends at the timeout, with nothing left.
func TestHangingInstallerEndsAtTheTimeout(t *testing.T) {
	bin := t.TempDir()
	must(t, os.WriteFile(filepath.Join(bin, "npm"), []byte("#!/bin/sh\nmkfifo p\ncat p\n"), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	m := New(t.Context(), Options{Dir: filepath.Join(t.TempDir(), "packages"), Timeout: 500 * time.Millisecond})
	t.Cleanup(m.Close)
	ref := npmRef("tool", "1.0.0", "")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	_, err := m.Ensure(ctx, ref)
	if !errors.Is(err, ErrInstall) || ctx.Err() != nil {
		t.Fatalf("Ensure error = %v, want ErrInstall at the timeout", err)
	}
	if _, err := os.Lstat(m.Dir(ref)); !os.IsNotExist(err) {
		t.Errorf("the install directory is still there (%v)", err)
	}
}

func TestPruneRemovesMCPortalsOwnFilesToo(t *testing.T) {
	f := newFakeRunner(t)
	m := newTestManager(t, f)
	keep := npmRef("tool", "2.0.0", "")
	gone := []Ref{npmRef("@scope/tool", "1.0.0", ""), pypiRef("tool", "1.0", "", "")}
	for _, r := range append(slices.Clone(gone), keep) {
		if _, err := ensure(t, m, r); err != nil {
			t.Fatal(err)
		}
	}
	if removed, err := m.Prune(t.Context(), []Ref{keep}, false); err != nil || len(removed) != 2 {
		t.Fatalf("Prune = %v, %v; want 2 installs removed", removed, err)
	}
	meta := func(r Ref) string {
		return filepath.Join(m.dir, ".mcportal", string(r.Ecosystem), filepath.Base(m.Dir(r)))
	}
	for _, r := range gone {
		for _, dir := range []string{m.Dir(r), meta(r)} {
			if _, err := os.Lstat(dir); !os.IsNotExist(err) {
				t.Errorf("%s is still there (%v)", dir, err)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(meta(keep), "installed.json")); err != nil || !m.Installed(keep) {
		t.Errorf("the package in use lost its files: %v", err)
	}
}

// Prune makes the same check as an install: it deletes nothing when the servers
// can write to the packages directory, or when a level of it is not a directory.
func TestPruneNeedsAClosedPackagesDir(t *testing.T) {
	uid, gid := uint32(10001), uint32(10001)
	ref := npmRef("tool", "1.0.0", "")
	for _, level := range []string{"", "npm", ".mcportal", ".mcportal/npm"} {
		t.Run("level "+level, func(t *testing.T) {
			f := newFakeRunner(t)
			m := newTestManager(t, f)
			if _, err := ensure(t, m, ref); err != nil {
				t.Fatal(err)
			}
			// Something else, with the names that a prune deletes.
			other := t.TempDir()
			name := filepath.Base(m.Dir(ref))
			for _, dir := range []string{name, filepath.Join("npm", name)} {
				must(t, os.MkdirAll(filepath.Join(other, dir), 0o750))
				must(t, os.WriteFile(filepath.Join(other, dir, "file"), []byte("keep"), 0o600))
			}
			if level == "" {
				must(t, os.Chmod(m.dir, 0o777))
			} else {
				place(t, symlink, filepath.Join(m.dir, level), other)
			}
			before := snapshot(t, m.dir) + snapshot(t, other)
			m2 := New(t.Context(), Options{Dir: m.dir, Runner: f, ChildUID: &uid, ChildGID: &gid})
			t.Cleanup(m2.Close)

			if _, err := m2.Prune(t.Context(), nil, true); err != nil {
				t.Errorf("Prune dry run error = %v, want the list", err)
			}
			removed, err := m2.Prune(t.Context(), nil, false)
			if err == nil || !strings.Contains(err.Error(), "nothing is removed") || len(removed) != 0 {
				t.Errorf("Prune = %v, %v; want it refused", removed, err)
			}
			if level == "" {
				if err == nil || !strings.Contains(err.Error(), "chmod 0755 '"+m.dir+"'") {
					t.Errorf("Prune error = %v, want the command that corrects it", err)
				}
				if !m2.Installed(ref) {
					t.Error("the package is not installed any more")
				}
			}
			if after := snapshot(t, m.dir) + snapshot(t, other); after != before {
				t.Errorf("Prune changed files:\n%s\nwant\n%s", after, before)
			}
		})
	}
}

// snapshot lists everything below dir with its mode, and the content of files.
func snapshot(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	must(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		var content []byte
		if fi.Mode().IsRegular() {
			if content, err = os.ReadFile(path); err != nil {
				return err
			}
		}
		fmt.Fprintf(&b, "%s %s %q\n", fi.Mode(), path, content)
		return nil
	}))
	return b.String()
}

// Every start of a package reads the lock, so it must never wait for it.
func TestLockFileMustBeARegularFile(t *testing.T) {
	ref := npmRef("tool", "1.0.0", "")
	m := newTestManager(t, newFakeRunner(t))
	if _, err := ensure(t, m, ref); err != nil {
		t.Fatal(err)
	}
	// A link of the operator is fine.
	target := filepath.Join(t.TempDir(), "packages.lock.json")
	b, err := os.ReadFile(m.lockPath)
	must(t, err)
	must(t, os.WriteFile(target, b, 0o644))
	place(t, symlink, m.lockPath, target)
	if _, err := ensure(t, m, ref); err != nil || !m.Installed(ref) {
		t.Errorf("Ensure with a link to the lock file error = %v", err)
	}
	place(t, fifo, m.lockPath, "")
	for range 2 { // the first call must not block the next one
		if _, err := ensure(t, m, ref); !errors.Is(err, ErrLock) || !strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("Ensure with a named pipe as the lock file error = %v, want ErrLock", err)
		}
	}
}
