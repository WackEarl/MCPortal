package packages

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
)

// maxRead bounds every file that MCPortal reads from an install directory. A
// larger file is an error, it is never cut off.
const maxRead = 16 << 20

// metaName is the directory in the packages directory that holds MCPortal's
// own files of each package: the marker, the inputs of the installers and the
// resolved tree. Only MCPortal writes there.
const metaName = ".mcportal"

var (
	errNotRegular = errors.New("not a regular file")
	errTooLarge   = errors.New("too large")
)

// ids returns the owner and group of a file.
func ids(fi fs.FileInfo) (uid, gid uint32, ok bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return st.Uid, st.Gid, true
}

func self() uint32 { return uint32(os.Geteuid()) } //nolint:gosec // G115: a UID fits

// readFile reads a file directly in dir, which is a directory of MCPortal in
// which others may have written. Only a regular file with a single name counts,
// and, with owners given, only one of theirs. It never waits for the file.
func readFile(dir, name string, owners ...uint32) ([]byte, error) {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.Mode().IsRegular() || st.Nlink != 1 {
		return nil, fmt.Errorf("%s: %w with a single name", name, errNotRegular)
	}
	if len(owners) > 0 && !slices.Contains(owners, st.Uid) {
		return nil, fmt.Errorf("%s belongs to UID %d, want %v", name, st.Uid, owners)
	}
	return readLimited(f, name, maxRead)
}

func readLimited(r io.Reader, name string, limit int) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(b) > limit {
		return nil, fmt.Errorf("%s is %w: larger than %d MiB", name, errTooLarge, limit>>20)
	}
	return b, nil
}

// openIn opens a regular file below an install directory. Links are followed
// as long as they stay inside of it.
func openIn(root *os.Root, rel string) (*os.File, fs.FileInfo, error) {
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = fmt.Errorf("%s: %w", rel, errNotRegular)
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, fi, nil
}

func readIn(root *os.Root, rel string) ([]byte, error) {
	f, _, err := openIn(root, rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readLimited(f, rel, maxRead)
}

// listIn returns the names in a directory below an install directory.
func listIn(root *os.Root, rel string) ([]string, error) {
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	names, err := f.Readdirnames(-1)
	slices.Sort(names)
	return names, err
}

// ensureDir creates a directory that only MCPortal writes to and that the
// servers can read. An existing one is left alone.
func ensureDir(dir string) error {
	if err := os.Mkdir(dir, 0o755); err != nil { //nolint:gosec // G301: readable for the servers
		if errors.Is(err, fs.ErrExist) {
			return nil
		}
		return err
	}
	return os.Chmod(dir, 0o755) //nolint:gosec // G302: just created; the umask must not narrow it
}

// makeWorkDir creates the install directory. The installer runs as another
// user, and MCPortal has no CAP_CHOWN in the image: a helper with MCPortal's
// UID and the servers' GID creates the directory, so that it belongs to
// MCPortal and is writable for that group until closeWorkDir.
func (m *Manager) makeWorkDir(ctx context.Context, dir string) error {
	if m.uid == nil || m.gid == nil {
		return ensureDir(dir)
	}
	out, err := m.run.Run(ctx, Cmd{
		Dir: filepath.Dir(dir), Name: "mkdir", Args: []string{"-m", "0775", "--", dir},
		Env: m.installerEnv(), KeepUID: true,
	})
	if err != nil {
		return installError("creating "+dir, out, err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	uid, gid, ok := ids(fi)
	if !ok || !fi.IsDir() || uid != self() || gid != *m.gid {
		return fmt.Errorf("%s is %s of %d:%d after its creation, want a directory of %d:%d", dir, fi.Mode(), uid, gid, self(), *m.gid)
	}
	return nil
}

// closeWorkDir takes the write bits of group and others from the install
// directory itself. What is in it is not touched.
func closeWorkDir(dir string) error {
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Chmod(0o755)
}

// workDirClosed reports whether dir is a finished install directory: a real
// directory of MCPortal that nobody else can write to.
func workDirClosed(dir string) bool {
	fi, err := os.Lstat(dir)
	if err != nil || !fi.IsDir() || fi.Mode().Perm()&0o022 != 0 {
		return false
	}
	uid, _, ok := ids(fi)
	return ok && uid == self()
}

// CheckDirs reports the first directory of the packages directory (itself and
// the levels in which MCPortal creates something) that does not belong to euid
// or that the servers can write to. Missing ones are fine. The error names what
// corrects it.
func CheckDirs(dir string, euid, childUID, childGID uint32) error {
	if childUID == 0 {
		return errors.New("the servers run as root (UID 0) and can write everywhere: set MCPORTAL_CHILD_UID to a non-root user")
	}
	levels := []string{"", "npm", "pypi", metaName, filepath.Join(metaName, "npm"), filepath.Join(metaName, "pypi")}
	for _, l := range levels {
		path := filepath.Join(dir, l)
		stat := os.Lstat
		if l == "" {
			stat = os.Stat // the operator may use a link for the directory itself
		}
		fi, err := stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return fmt.Errorf("%s is not a directory", path)
		}
		uid, gid, _ := ids(fi)
		perm := fi.Mode().Perm()
		var problem string
		switch {
		case uid == childUID, perm&0o002 != 0, gid == childGID && perm&0o020 != 0:
			problem = fmt.Sprintf("is writable for the servers (UID %d)", childUID)
		case uid != euid:
			problem = fmt.Sprintf("does not belong to MCPortal (UID %d)", euid)
		default:
			continue
		}
		return fmt.Errorf("%s %s: owner %d:%d, mode %04o; correct it with: chown %d:%d '%s' && chmod 0755 '%s'",
			path, problem, uid, gid, perm, euid, euid, path, path)
	}
	return nil
}
