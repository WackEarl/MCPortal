package packages

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestReadFile(t *testing.T) {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "plain"), []byte("x"), 0o644))
	must(t, os.WriteFile(filepath.Join(dir, "full"), make([]byte, maxRead), 0o644))
	must(t, os.WriteFile(filepath.Join(dir, "over"), make([]byte, maxRead+1), 0o644))
	if b, err := readFile(dir, "plain", self()); err != nil || string(b) != "x" {
		t.Errorf("readFile(plain) = %q, %v", b, err)
	}
	if _, err := readFile(dir, "plain", self()+1); err == nil || !strings.Contains(err.Error(), "belongs to UID") {
		t.Errorf("readFile of another owner error = %v", err)
	}
	if b, err := readFile(dir, "full"); err != nil || len(b) != maxRead {
		t.Errorf("readFile at the limit = %d bytes, %v; want all of it", len(b), err)
	}
	if b, err := readFile(dir, "over"); !errors.Is(err, errTooLarge) || b != nil {
		t.Errorf("readFile over the limit = %d bytes, %v; want errTooLarge", len(b), err)
	}
	if _, err := readFile(dir, "missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("readFile(missing) error = %v, want ErrNotExist", err)
	}
	if _, err := readFile(dir, "."); !errors.Is(err, errNotRegular) {
		t.Errorf("readFile of a directory error = %v, want errNotRegular", err)
	}
}

// Directories on the way to the metadata can be anything as well.
func TestEntryWithNamedPipesInsteadOfDirectories(t *testing.T) {
	ref := pypiRef("tool", "1.0", "", "")
	for _, path := range []string{"venv/lib", "venv/lib/python3.12", "venv/lib/python3.12/site-packages"} {
		m := newTestManager(t, newFakeRunner(t))
		if _, err := ensure(t, m, ref); err != nil {
			t.Fatal(err)
		}
		place(t, fifo, filepath.Join(m.Dir(ref), filepath.FromSlash(path)), "")
		if _, err := ensure(t, m, ref); !errors.Is(err, ErrNoEntry) {
			t.Errorf("Ensure with a pipe at %s error = %v, want ErrNoEntry", path, err)
		}
	}
}

// "bin": "python" is the interpreter of the virtual environment, a link to the
// Python of the image.
func TestPyPIInterpreterAsBin(t *testing.T) {
	ref := pypiRef("tool", "1.0", "python", "")
	f := newFakeRunner(t)
	m := newTestManager(t, f)
	f.after = func(c Cmd) {
		if is(c, "uv venv") {
			must(t, os.Symlink("/opt/python/bin/python3.12", filepath.Join(m.Dir(ref), "venv", "bin", "python")))
		}
	}
	want := filepath.Join(m.Dir(ref), "venv", "bin", "python")
	if e, err := ensure(t, m, ref); err != nil || e.Command != want || len(e.Args) != 0 {
		t.Errorf("Ensure = %+v, %v; want %s", e, err, want)
	}
}

// With another user for the servers a helper creates the install directory
// with their group, and only files of that user count as the result.
func TestInstallDirBelongsToTheServersGroup(t *testing.T) {
	ref := npmRef("tool", "1.0.0", "")
	uid, gid := self()+1, uint32(os.Getegid())
	newManager := func(f *fakeRunner, gid uint32) *Manager {
		m := New(t.Context(), Options{Dir: filepath.Join(t.TempDir(), "packages"), Runner: f, ChildUID: &uid, ChildGID: &gid})
		t.Cleanup(m.Close)
		return m
	}

	f := newFakeRunner(t)
	m := newManager(f, gid)
	saw := false
	f.after = func(c Cmd) {
		if c.KeepUID != (c.Name == "mkdir") {
			t.Errorf("%s runs with KeepUID = %t", c.Name, c.KeepUID)
		}
		if c.Name != "npm" {
			return
		}
		saw = true
		if fi, err := os.Stat(m.Dir(ref)); err != nil || fi.Mode().Perm() != 0o775 {
			t.Errorf("install directory during the install = %v, %v; want 0775", fi.Mode(), err)
		}
	}
	// The fake runs as the test's user, not as uid.
	if _, err := ensure(t, m, ref); !errors.Is(err, ErrInstall) || !strings.Contains(err.Error(), "belongs to UID") {
		t.Errorf("Ensure error = %v, want the result refused because of its owner", err)
	}
	if !saw {
		t.Error("npm did not run")
	}

	f = newFakeRunner(t)
	m = newManager(f, gid+1)
	if _, err := ensure(t, m, ref); !errors.Is(err, ErrInstall) || !strings.Contains(err.Error(), "after its creation") {
		t.Errorf("Ensure with a directory of another group error = %v, want ErrInstall", err)
	}
	if n := f.count("npm"); n != 0 {
		t.Errorf("npm ran %d times, want 0", n)
	}
}

func TestRunnerCredential(t *testing.T) {
	uid, gid := uint32(10001), uint32(10002)
	if c := (execRunner{}).credential(Cmd{}); c != nil {
		t.Errorf("credential without a child user = %+v, want nil", c)
	}
	r := execRunner{uid: &uid, gid: &gid}
	if c := r.credential(Cmd{}); c.Uid != uid || c.Gid != gid || c.NoSetGroups {
		t.Errorf("credential = %+v, want %d:%d without other groups", c, uid, gid)
	}
	if c := r.credential(Cmd{KeepUID: true}); c.Uid != self() || c.Gid != gid || c.NoSetGroups {
		t.Errorf("credential with KeepUID = %+v, want %d:%d without other groups", c, self(), gid)
	}
}

func TestCheckDirs(t *testing.T) {
	me, group := self(), uint32(os.Getegid())
	const other = 54321
	tests := []struct {
		name                     string
		level                    string
		mode                     os.FileMode
		euid, childUID, childGID uint32
		want                     string // "": fine
	}{
		{name: "closed", mode: 0o755, euid: me, childUID: other, childGID: other},
		{name: "writable for everyone", mode: 0o757, euid: me, childUID: other, childGID: other, want: "writable for the servers"},
		{name: "writable for the servers' group", mode: 0o775, euid: me, childUID: other, childGID: group, want: "writable for the servers"},
		{name: "writable for another group", mode: 0o775, euid: me, childUID: other, childGID: other},
		{name: "owned by the servers", mode: 0o755, euid: other, childUID: me, childGID: other, want: "writable for the servers"},
		{name: "owned by someone else", mode: 0o755, euid: other, childUID: other + 1, childGID: other, want: "does not belong to MCPortal"},
		{name: "metadata", level: ".mcportal", mode: 0o777, euid: me, childUID: other, childGID: other, want: ".mcportal is writable"},
		{name: "metadata of an ecosystem", level: ".mcportal/pypi", mode: 0o777, euid: me, childUID: other, childGID: other, want: "pypi is writable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			must(t, os.Chmod(dir, 0o755))
			path := filepath.Join(dir, tt.level)
			must(t, os.MkdirAll(path, 0o755))
			must(t, os.Chmod(path, tt.mode))
			err := CheckDirs(dir, tt.euid, tt.childUID, tt.childGID)
			if tt.want == "" {
				if err != nil {
					t.Errorf("CheckDirs error = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), "chmod 0755 '"+path+"'") {
				t.Errorf("CheckDirs error = %v, want %q and the command for %s", err, tt.want, path)
			}
		})
	}
	if err := CheckDirs(filepath.Join(t.TempDir(), "missing"), me, other, other); err != nil {
		t.Errorf("CheckDirs of a missing directory error = %v", err)
	}
	dir := t.TempDir()
	must(t, os.Symlink(t.TempDir(), filepath.Join(dir, "npm")))
	if err := CheckDirs(dir, me, other, other); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Errorf("CheckDirs with a link as a level error = %v", err)
	}
}

// undeletable creates an install directory with a part that MCPortal cannot
// delete, like a directory of another user.
func undeletable(t *testing.T) (dir, locked string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root can delete everything")
	}
	dir = filepath.Join(t.TempDir(), "pkg")
	locked = filepath.Join(dir, "sub")
	must(t, os.MkdirAll(locked, 0o755))
	must(t, os.WriteFile(filepath.Join(locked, "f"), nil, 0o644))
	must(t, os.Chmod(locked, 0o555))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	return dir, locked
}

// What the installer created can be undeletable for MCPortal, which has no
// CAP_DAC_OVERRIDE in the image: the contents are then removed by the
// installer's user. That user cannot delete the entries of the directory
// itself, so its command fails; MCPortal does the rest.
func TestRemoveTreeFinishesWhatTheInstallersUserCannot(t *testing.T) {
	dir, locked := undeletable(t)
	must(t, os.Chmod(dir, 0o775))
	uid, gid := uint32(10001), uint32(10001)
	var ran []Cmd
	r := runnerFunc(func(_ context.Context, c Cmd) (string, error) {
		ran = append(ran, c)
		if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o755 {
			t.Errorf("install directory while it is deleted = %v, %v; want it closed", fi.Mode(), err)
		}
		must(t, os.Chmod(locked, 0o755))
		must(t, os.Remove(filepath.Join(locked, "f")))
		return "find: cannot delete", errors.New("exit status 1")
	})
	m := New(t.Context(), Options{Dir: t.TempDir(), Runner: r, ChildUID: &uid, ChildGID: &gid})
	if err := m.removeTree(t.Context(), dir); err != nil {
		t.Fatalf("removeTree error = %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the directory is still there: %v", err)
	}
	if len(ran) != 1 || ran[0].Name != "find" || ran[0].KeepUID || !slices.Contains(ran[0].Args, "-delete") {
		t.Errorf("runner calls = %+v, want one find -delete", ran)
	}
}

func TestRemoveTreeReportsWhatIsLeft(t *testing.T) {
	dir, _ := undeletable(t)
	uid, gid := uint32(10001), uint32(10001)
	r := runnerFunc(func(context.Context, Cmd) (string, error) { return "", nil })
	m := New(t.Context(), Options{Dir: t.TempDir(), Runner: r, ChildUID: &uid, ChildGID: &gid})
	if err := m.removeTree(t.Context(), dir); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("removeTree error = %v, want the permission error", err)
	}
}

func TestRemoveTreeWithoutAnotherUserDoesNotRunAnything(t *testing.T) {
	dir, _ := undeletable(t)
	r := runnerFunc(func(context.Context, Cmd) (string, error) {
		t.Error("the runner must not be used without a child user")
		return "", nil
	})
	m := New(t.Context(), Options{Dir: t.TempDir(), Runner: r})
	if err := m.removeTree(t.Context(), dir); err == nil {
		t.Error("removeTree error = nil, want the permission error")
	}
}

// The marker goes first: an install that cannot be deleted completely does not
// count as installed any more.
func TestRemoveTakesTheMarkerFirst(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete everything")
	}
	ref := npmRef("tool", "1.0.0", "")
	m := newTestManager(t, newFakeRunner(t))
	if _, err := ensure(t, m, ref); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(m.Dir(ref), "node_modules", "tool", "dist")
	must(t, os.Chmod(locked, 0o555))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	if _, err := m.Prune(t.Context(), nil, false); err == nil {
		t.Fatal("Prune error = nil, want the permission error")
	}
	if m.Installed(ref) {
		t.Error("Installed = true for a half deleted install")
	}
}

func TestLockFileHasALimit(t *testing.T) {
	m := newTestManager(t, newFakeRunner(t))
	if _, err := ensure(t, m, npmRef("tool", "1.0.0", "")); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(m.lockPath)
	must(t, err)
	size := int(fi.Size())

	read := func(limit int) error {
		m.cached, m.maxLock = nil, limit
		_, err := m.readLock()
		return err
	}
	if err := read(size); err != nil {
		t.Errorf("readLock at the limit error = %v", err)
	}
	if err := read(size - 1); !errors.Is(err, ErrLock) || !errors.Is(err, errTooLarge) {
		t.Errorf("readLock over the limit error = %v, want ErrLock and errTooLarge", err)
	}

	// A lock that could not be read again is not written.
	m.maxLock = size + 10
	if _, err := ensure(t, m, npmRef("tool", "2.0.0", "")); !errors.Is(err, errTooLarge) {
		t.Errorf("Ensure with a full lock error = %v, want errTooLarge", err)
	}
	if err := read(size); err != nil || !m.Installed(npmRef("tool", "1.0.0", "")) {
		t.Errorf("the lock changed: %v", err)
	}
}

func TestCheckDirsWithRootAsTheServersUser(t *testing.T) {
	err := CheckDirs(t.TempDir(), 0, 0, 0)
	if err == nil || !strings.Contains(err.Error(), "set MCPORTAL_CHILD_UID to a non-root user") || strings.Contains(err.Error(), "chown") {
		t.Errorf("CheckDirs error = %v, want the setting to change", err)
	}
}
