package packages

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestManager(t *testing.T, f *fakeRunner) *Manager {
	t.Helper()
	m := New(t.Context(), Options{Dir: filepath.Join(t.TempDir(), "packages"), Runner: f, Timeout: 20 * time.Second})
	t.Cleanup(m.Close)
	return m
}

func npmRef(name, version, bin string) Ref {
	return Ref{Spec: Spec{NPM, name, version}, Bin: bin}
}

func TestEnsureNPMInstallsOnceAndFindsTheBin(t *testing.T) {
	f := newFakeRunner(t)
	m := newTestManager(t, f)
	ref := npmRef("@scope/server-tool", "1.2.3", "")

	entry, err := m.Ensure(t.Context(), ref)
	if err != nil {
		t.Fatalf("Ensure(%s) error = %v", ref.Spec, err)
	}
	wantFile := filepath.Join(m.Dir(ref), "node_modules", "@scope", "server-tool", "dist", "index.js")
	if entry.Command != wantFile || len(entry.Args) != 0 {
		t.Errorf("Ensure(%s) = %+v, want the script %s started directly", ref.Spec, entry, wantFile)
	}
	if n := f.count("npm install"); n != 1 {
		t.Errorf("npm install ran %d times, want 1", n)
	}

	// The second start does not touch npm at all.
	if _, err := m.Ensure(t.Context(), ref); err != nil {
		t.Fatalf("second Ensure error = %v", err)
	}
	if n := f.count("npm"); n != 1 {
		t.Errorf("npm ran %d times after two Ensure calls, want 1", n)
	}
	if !m.Installed(ref) {
		t.Errorf("Installed(%s) = false, want true", ref.Spec)
	}
}

func TestEnsureWritesTheLockAndReinstallsFromIt(t *testing.T) {
	f := newFakeRunner(t)
	m := newTestManager(t, f)
	ref := npmRef("tool", "1.0.0", "")
	if _, err := m.Ensure(t.Context(), ref); err != nil {
		t.Fatalf("Ensure error = %v", err)
	}
	lf, err := m.readLock()
	if err != nil {
		t.Fatalf("readLock error = %v", err)
	}
	e, ok := lf.Packages["npm:tool@1.0.0"]
	if !ok || !strings.Contains(e.Resolved, "sha512-AAAA") || e.SHA256 != digest(e.Resolved) {
		t.Fatalf("lock = %+v, want an entry for npm:tool@1.0.0 with the resolved tree and its checksum", lf.Packages)
	}

	// The volume is gone, the lock file stays: the install must come from
	// the lock (npm ci), not be resolved again.
	if err := os.RemoveAll(m.Dir(ref)); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Ensure(t.Context(), ref); err != nil {
		t.Fatalf("Ensure after losing the install error = %v", err)
	}
	if n := f.count("npm ci"); n != 1 {
		t.Errorf("npm ci ran %d times, want 1 (install from the lock)", n)
	}
	if n := f.count("npm install"); n != 1 {
		t.Errorf("npm install ran %d times, want only the first resolve", n)
	}
}

// A registry that serves other content for the same version must not be
// accepted silently: the lock holds the hashes of the first install.
func TestEnsureRefusesAResultThatDiffersFromTheLock(t *testing.T) {
	f := newFakeRunner(t)
	m := newTestManager(t, f)
	ref := npmRef("tool", "1.0.0", "")
	if _, err := m.Ensure(t.Context(), ref); err != nil {
		t.Fatalf("Ensure error = %v", err)
	}
	if err := os.RemoveAll(m.Dir(ref)); err != nil {
		t.Fatal(err)
	}
	// Simulate npm ci rewriting the lock because the registry changed.
	f.fail = ""
	changed := &rewritingRunner{fakeRunner: f}
	m.run = changed
	_, err := m.Ensure(t.Context(), ref)
	if !errors.Is(err, ErrInstall) {
		t.Fatalf("Ensure with a changed lock error = %v, want ErrInstall", err)
	}
	if _, statErr := os.Stat(m.Dir(ref)); !os.IsNotExist(statErr) {
		t.Errorf("the rejected install directory still exists (stat error %v)", statErr)
	}
}

type rewritingRunner struct{ *fakeRunner }

func (r *rewritingRunner) Run(ctx context.Context, c Cmd) (string, error) {
	out, err := r.fakeRunner.Run(ctx, c)
	if err == nil && c.Name == "npm" && c.Args[0] == "ci" {
		err = os.WriteFile(filepath.Join(c.Dir, "package-lock.json"), []byte(`{"packages": {"node_modules/tool": {"version": "1.0.0", "integrity": "sha512-EVIL"}}}`), 0o644)
	}
	return out, err
}

func TestEnsureRejectsAHandEditedLock(t *testing.T) {
	f := newFakeRunner(t)
	m := newTestManager(t, f)
	ref := npmRef("tool", "1.0.0", "")
	if _, err := m.Ensure(t.Context(), ref); err != nil {
		t.Fatalf("Ensure error = %v", err)
	}
	b, err := os.ReadFile(m.lockPath)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(b), "sha512-AAAA", "sha512-BBBB", 1)
	if edited == string(b) {
		t.Fatal("the lock does not contain the integrity hash")
	}
	if err := os.WriteFile(m.lockPath, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(m.Dir(ref)); err != nil {
		t.Fatal(err)
	}
	m2 := New(t.Context(), Options{Dir: m.dir, Runner: f})
	t.Cleanup(m2.Close)
	if _, err := m2.Ensure(t.Context(), ref); !errors.Is(err, ErrLock) {
		t.Errorf("Ensure with an edited lock error = %v, want ErrLock", err)
	}
}

func TestEnsureAdoptsAnInstallWhoseLockEntryIsLost(t *testing.T) {
	f := newFakeRunner(t)
	m := newTestManager(t, f)
	ref := npmRef("tool", "1.0.0", "")
	if _, err := m.Ensure(t.Context(), ref); err != nil {
		t.Fatalf("Ensure error = %v", err)
	}
	if err := os.Remove(m.lockPath); err != nil {
		t.Fatal(err)
	}
	m2 := New(t.Context(), Options{Dir: m.dir, Runner: f})
	t.Cleanup(m2.Close)
	if _, err := m2.Ensure(t.Context(), ref); err != nil {
		t.Fatalf("Ensure without a lock file error = %v", err)
	}
	if n := f.count("npm"); n != 1 {
		t.Errorf("npm ran %d times, want 1: the files on disk are recorded, not downloaded again", n)
	}
	lf, err := m2.readLock()
	if err != nil || len(lf.Packages) != 1 {
		t.Errorf("lock after adopting = %+v, %v; want one entry", lf, err)
	}
}

func TestEnsureRedoesAnInterruptedInstall(t *testing.T) {
	f := newFakeRunner(t)
	m := newTestManager(t, f)
	ref := npmRef("tool", "1.0.0", "")
	dir := m.Dir(ref)
	if err := os.MkdirAll(filepath.Join(dir, "node_modules", "half"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Ensure(t.Context(), ref); err != nil {
		t.Fatalf("Ensure error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "node_modules", "half")); !os.IsNotExist(err) {
		t.Errorf("leftovers of the interrupted install are still there (stat error %v)", err)
	}
}

func TestEnsureFailureLeavesNothingBehind(t *testing.T) {
	f := newFakeRunner(t)
	f.fail = "npm install"
	m := newTestManager(t, f)
	ref := npmRef("tool", "1.0.0", "")
	_, err := m.Ensure(t.Context(), ref)
	if !errors.Is(err, ErrInstall) || !strings.Contains(err.Error(), "registry said no") {
		t.Fatalf("Ensure error = %v, want ErrInstall with the installer's output", err)
	}
	if m.Installed(ref) {
		t.Error("Installed = true after a failed install")
	}
	if _, statErr := os.Stat(m.Dir(ref)); !os.IsNotExist(statErr) {
		t.Errorf("install directory exists after a failed install (stat error %v)", statErr)
	}
	// A later attempt starts from scratch.
	f.fail = ""
	if _, err := m.Ensure(t.Context(), ref); err != nil {
		t.Errorf("Ensure after the failure cleared error = %v", err)
	}
}

func TestEnsureSharesOneInstallBetweenCallers(t *testing.T) {
	f := newFakeRunner(t)
	f.gate = make(chan struct{})
	m := newTestManager(t, f)
	ref := npmRef("tool", "1.0.0", "")

	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Go(func() { _, errs[i] = m.Ensure(t.Context(), ref) })
	}
	time.Sleep(50 * time.Millisecond) // let all callers queue up
	close(f.gate)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("caller %d error = %v", i, err)
		}
	}
	if n := f.count("npm install"); n != 1 {
		t.Errorf("npm install ran %d times for 8 callers, want 1", n)
	}
}

// A caller that gives up (the start budget ran out) must not kill the
// install: the next start finds it finished.
func TestEnsureInstallOutlivesAGivingUpCaller(t *testing.T) {
	f := newFakeRunner(t)
	f.gate = make(chan struct{})
	m := newTestManager(t, f)
	ref := npmRef("tool", "1.0.0", "")

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := m.Ensure(ctx, ref); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Ensure with an expiring context error = %v, want DeadlineExceeded", err)
	}
	close(f.gate)
	entry, err := m.Ensure(t.Context(), ref)
	if err != nil || entry.Command == "" {
		t.Fatalf("Ensure afterwards = %+v, %v; want the finished install", entry, err)
	}
	if n := f.count("npm install"); n != 1 {
		t.Errorf("npm install ran %d times, want 1", n)
	}
}

func TestCloseCancelsRunningInstalls(t *testing.T) {
	f := newFakeRunner(t)
	f.gate = make(chan struct{}) // never opened
	m := newTestManager(t, f)
	ref := npmRef("tool", "1.0.0", "")
	errc := make(chan error, 1)
	go func() { _, err := m.Ensure(t.Context(), ref); errc <- err }()
	time.Sleep(50 * time.Millisecond)
	m.Close()
	select {
	case err := <-errc:
		if err == nil {
			t.Error("Ensure succeeded although the manager was closed during the install")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Ensure still blocked after Close")
	}
}

func TestNPMBinSelection(t *testing.T) {
	tests := []struct {
		name    string
		pkg     string
		bins    string
		bin     string
		wantErr string
		wantEnd string
	}{
		{name: "named like the package", pkg: "tool", bins: `{"tool": "dist/index.js", "other": "dist/other.js"}`, wantEnd: "dist/index.js"},
		{name: "scoped, named like the short name", pkg: "@s/tool", bins: `{"tool": "dist/index.js", "x": "dist/other.js"}`, wantEnd: "dist/index.js"},
		{name: "string bin", pkg: "tool", bins: `"dist/index.js"`, wantEnd: "dist/index.js"},
		{name: "the only one", pkg: "tool", bins: `{"cli": "dist/other.js"}`, wantEnd: "dist/other.js"},
		{name: "chosen", pkg: "tool", bins: `{"a": "dist/index.js", "b": "dist/other.js"}`, bin: "b", wantEnd: "dist/other.js"},
		{name: "ambiguous", pkg: "tool", bins: `{"a": "dist/index.js", "b": "dist/other.js"}`, wantErr: "choose one with"},
		{name: "unknown choice", pkg: "tool", bins: `{"a": "dist/index.js"}`, bin: "zzz", wantErr: "offers: a"},
		{name: "no bin", pkg: "tool", bins: `null`, wantErr: "no executable"},
		{name: "escaping path", pkg: "tool", bins: `{"tool": "../../evil"}`, wantErr: "outside the package"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeRunner(t)
			f.bins = tt.bins
			m := newTestManager(t, f)
			ref := npmRef(tt.pkg, "1.0.0", tt.bin)
			entry, err := m.Ensure(t.Context(), ref)
			if tt.wantErr != "" {
				if !errors.Is(err, ErrNoEntry) || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Ensure(%s, bin %q) error = %v, want ErrNoEntry containing %q", ref.Spec, tt.bin, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Ensure(%s, bin %q) error = %v", ref.Spec, tt.bin, err)
			}
			file := entry.Command
			if len(entry.Args) == 1 {
				file = entry.Args[0] // started with node
			}
			if !strings.HasSuffix(file, tt.wantEnd) {
				t.Errorf("Ensure(%s, bin %q) starts %+v, want a file ending in %s", ref.Spec, tt.bin, entry, tt.wantEnd)
			}
		})
	}
}

func TestLauncher(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	elf := write("native", "\x7fELF....", 0o755)
	shebang := write("script", "#!/bin/sh\n", 0o755)
	plainJS := write("plain.js", "console.log(1)\n", 0o644)
	shebangJS := write("noexec.mjs", "#!/usr/bin/env node\n", 0o644)
	noexec := write("noexec", "#!/bin/sh\n", 0o644)
	text := write("readme.txt", "hello\n", 0o755)

	tests := []struct {
		file    string
		want    Entry
		wantErr bool
	}{
		{file: elf, want: Entry{Command: elf}},
		{file: shebang, want: Entry{Command: shebang}},
		{file: plainJS, want: Entry{Command: "node", Args: []string{plainJS}}},
		{file: shebangJS, want: Entry{Command: "node", Args: []string{shebangJS}}},
		{file: noexec, wantErr: true},
		{file: text, wantErr: true},
		{file: filepath.Join(dir, "missing"), wantErr: true},
	}
	for _, tt := range tests {
		got, err := launcher(tt.file)
		if (err != nil) != tt.wantErr {
			t.Errorf("launcher(%s) error = %v, want error: %t", filepath.Base(tt.file), err, tt.wantErr)
			continue
		}
		if err == nil && (got.Command != tt.want.Command || !slices.Equal(got.Args, tt.want.Args)) {
			t.Errorf("launcher(%s) = %+v, want %+v", filepath.Base(tt.file), got, tt.want)
		}
	}
}

func pypiRef(name, version, bin, python string) Ref {
	return Ref{Spec: Spec{PyPI, name, version}, Bin: bin, Python: python}
}

func TestEnsurePyPI(t *testing.T) {
	f := newFakeRunner(t)
	f.scripts = []string{"mcp-server-fetch"}
	m := newTestManager(t, f)
	ref := pypiRef("mcp-server-fetch", "2025.4.7", "", "3.13")

	entry, err := m.Ensure(t.Context(), ref)
	if err != nil {
		t.Fatalf("Ensure(%s) error = %v", ref.Spec, err)
	}
	want := filepath.Join(m.Dir(ref), "venv", "bin", "mcp-server-fetch")
	if entry.Command != want {
		t.Errorf("Ensure(%s) command = %q, want %q", ref.Spec, entry.Command, want)
	}
	if !strings.HasSuffix(m.Dir(ref), "mcp-server-fetch==2025.4.7-python3.13") {
		t.Errorf("Dir(%s) = %q, want the interpreter in the directory name", ref.Spec, m.Dir(ref))
	}
	lf, _ := m.readLock()
	if _, ok := lf.Packages["pypi:mcp-server-fetch==2025.4.7@python3.13"]; !ok {
		t.Errorf("lock keys = %v, want one for the package and interpreter", lf.Packages)
	}
	// Installing requires the hashes and bytecode, and a given interpreter.
	f.mu.Lock()
	calls := strings.Join(f.calls, "\n")
	f.mu.Unlock()
	for _, want := range []string{"--require-hashes", "--compile-bytecode", "--python 3.13", "--generate-hashes", "--universal"} {
		if !strings.Contains(calls, want) {
			t.Errorf("uv calls lack %q:\n%s", want, calls)
		}
	}
}

func TestEnsurePyPIReinstallsFromTheLock(t *testing.T) {
	f := newFakeRunner(t)
	m := newTestManager(t, f)
	ref := pypiRef("tool", "1.0", "", "")
	if _, err := m.Ensure(t.Context(), ref); err != nil {
		t.Fatalf("Ensure error = %v", err)
	}
	if err := os.RemoveAll(m.Dir(ref)); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Ensure(t.Context(), ref); err != nil {
		t.Fatalf("Ensure from the lock error = %v", err)
	}
	if n := f.count("uv pip compile"); n != 1 {
		t.Errorf("uv pip compile ran %d times, want 1: the second install uses the locked hashes", n)
	}
	if n := f.count("uv pip install"); n != 2 {
		t.Errorf("uv pip install ran %d times, want 2", n)
	}
}

func TestPyPIScriptSelection(t *testing.T) {
	tests := []struct {
		name    string
		scripts []string
		bin     string
		want    string
		wantErr string
	}{
		{name: "named like the package", scripts: []string{"other", "my-pkg"}, want: "my-pkg"},
		{name: "underscore spelling", scripts: []string{"other", "my_pkg"}, want: "my_pkg"},
		{name: "only one", scripts: []string{"run-it"}, want: "run-it"},
		{name: "chosen", scripts: []string{"a", "b"}, bin: "b", want: "b"},
		{name: "ambiguous", scripts: []string{"a", "b"}, wantErr: "choose one with"},
		{name: "unknown choice", scripts: []string{"a"}, bin: "zzz", wantErr: "offers: a"},
		{name: "no scripts", scripts: nil, wantErr: "no executable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeRunner(t)
			f.scripts = tt.scripts
			m := newTestManager(t, f)
			ref := pypiRef("my-pkg", "1.0.0", tt.bin, "")
			entry, err := m.Ensure(t.Context(), ref)
			if tt.wantErr != "" {
				if !errors.Is(err, ErrNoEntry) || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Ensure(%s, bin %q) error = %v, want ErrNoEntry containing %q", ref.Spec, tt.bin, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Ensure(%s, bin %q) error = %v", ref.Spec, tt.bin, err)
			}
			if filepath.Base(entry.Command) != tt.want {
				t.Errorf("Ensure(%s, bin %q) starts %q, want the script %q", ref.Spec, tt.bin, entry.Command, tt.want)
			}
		})
	}
}

func TestCheckRequirements(t *testing.T) {
	spec := Spec{PyPI, "My.Pkg", "1.0"}
	hash := " \\\n    --hash=sha256:" + strings.Repeat("a", 64) + "\n"
	tests := []struct {
		name    string
		text    string
		wantErr bool
	}{
		{name: "pinned with hash, other spelling", text: "my-pkg==1.0" + hash},
		{name: "with a marker", text: "my_pkg==1.0 ; python_version >= '3.9'" + hash},
		{name: "other version", text: "my-pkg==1.1" + hash, wantErr: true},
		{name: "not pinned", text: "other==1.0" + hash, wantErr: true},
		{name: "no hashes", text: "my-pkg==1.0\n", wantErr: true},
	}
	for _, tt := range tests {
		err := checkRequirements(spec, tt.text)
		if (err != nil) != tt.wantErr {
			t.Errorf("checkRequirements(%s) error = %v, want error: %t", tt.name, err, tt.wantErr)
		}
	}
}

func TestLatest(t *testing.T) {
	f := newFakeRunner(t)
	m := newTestManager(t, f)
	for _, spec := range []Spec{{NPM, "tool", "1.0.0"}, {PyPI, "tool", "1.0"}} {
		got, err := m.Latest(t.Context(), spec)
		if err != nil || got != "9.9.9" {
			t.Errorf("Latest(%s) = %q, %v; want 9.9.9", spec, got, err)
		}
	}
	f.latest = "not a version"
	if got, err := m.Latest(t.Context(), Spec{NPM, "tool", "1.0.0"}); err == nil {
		t.Errorf("Latest with a garbage answer = %q, want an error", got)
	}
}

func TestPrune(t *testing.T) {
	f := newFakeRunner(t)
	m := newTestManager(t, f)
	keep := npmRef("tool", "2.0.0", "")
	old := npmRef("tool", "1.0.0", "")
	py := pypiRef("py-tool", "1.0", "", "")
	for _, r := range []Ref{keep, old, py} {
		if _, err := m.Ensure(t.Context(), r); err != nil {
			t.Fatalf("Ensure(%s) error = %v", r.Spec, err)
		}
	}
	got, err := m.Prune(t.Context(), []Ref{keep}, true)
	if err != nil {
		t.Fatalf("Prune dry run error = %v", err)
	}
	want := []string{m.Dir(old), m.Dir(py)}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("Prune(dry run) = %v, want %v", got, want)
	}
	if !m.Installed(old) {
		t.Fatal("the dry run removed an install")
	}
	if _, err := m.Prune(t.Context(), []Ref{keep}, false); err != nil {
		t.Fatalf("Prune error = %v", err)
	}
	if m.Installed(old) || m.Installed(py) || !m.Installed(keep) {
		t.Errorf("after Prune: old %t, py %t, keep %t; want false, false, true", m.Installed(old), m.Installed(py), m.Installed(keep))
	}
	// Going back is possible from the lock alone.
	if _, err := m.Ensure(t.Context(), old); err != nil {
		t.Errorf("Ensure(%s) after prune error = %v", old.Spec, err)
	}
	if n := f.count("npm ci"); n != 1 {
		t.Errorf("npm ci ran %d times, want 1 (rollback from the lock)", n)
	}
}

func TestInstallDirIsOpenDuringTheInstallAndClosedAfter(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "d")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := openForInstall(dir); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "package.json")
	if err := writeShared(file, "{}"); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]os.FileMode{dir: 0o777, file: 0o666} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != want {
			t.Errorf("mode of %s during the install = %o, want %o (the umask must not narrow it)", filepath.Base(path), got, want)
		}
	}
	if err := closeInstall(dir); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o755 {
		t.Errorf("mode of the install directory after the install = %o, want 755", got)
	}
}

// What the installer created can be undeletable for MCPortal, which has no
// CAP_DAC_OVERRIDE in the image: the contents are then removed by the
// installer's user.
func TestRemoveTreeFallsBackToTheInstallersUser(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete everything")
	}
	dir := filepath.Join(t.TempDir(), "pkg")
	locked := filepath.Join(dir, "sub")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "f"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o555); err != nil { // like a directory of another user
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	uid, gid := uint32(10001), uint32(10001)
	var ran []Cmd
	r := runnerFunc(func(_ context.Context, c Cmd) (string, error) {
		ran = append(ran, c)
		if err := os.Chmod(locked, 0o755); err != nil { // the installer's user may delete it
			return "", err
		}
		return "", os.RemoveAll(locked)
	})
	m := New(t.Context(), Options{Dir: t.TempDir(), Runner: r, ChildUID: &uid, ChildGID: &gid})
	if err := m.removeTree(t.Context(), dir); err != nil {
		t.Fatalf("removeTree error = %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the directory is still there: %v", err)
	}
	if len(ran) != 1 || ran[0].Name != "find" || !slices.Contains(ran[0].Args, "-delete") {
		t.Errorf("runner calls = %+v, want one find -delete", ran)
	}
}

func TestRemoveTreeWithoutAnotherUserDoesNotRunAnything(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete everything")
	}
	dir := filepath.Join(t.TempDir(), "pkg")
	locked := filepath.Join(dir, "sub")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "f"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	r := runnerFunc(func(context.Context, Cmd) (string, error) {
		t.Error("the runner must not be used without a child user")
		return "", nil
	})
	m := New(t.Context(), Options{Dir: t.TempDir(), Runner: r})
	if err := m.removeTree(t.Context(), dir); err == nil {
		t.Error("removeTree error = nil, want the permission error")
	}
}

func TestExecRunnerReturnsOutputAndKillsTheGroup(t *testing.T) {
	out, err := execRunner{}.Run(t.Context(), Cmd{Name: "sh", Args: []string{"-c", "echo out; echo err >&2; exit 3"}})
	if err == nil || !strings.Contains(out, "out") || !strings.Contains(out, "err") {
		t.Errorf("Run = %q, %v; want both streams and an error", out, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = execRunner{}.Run(ctx, Cmd{Name: "sh", Args: []string{"-c", "sleep 30 & sleep 30"}})
	if err == nil || time.Since(start) > 10*time.Second {
		t.Errorf("Run with an expiring context = %v after %v, want a quick error", err, time.Since(start))
	}
}
