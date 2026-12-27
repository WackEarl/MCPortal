package packages

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// lockVersion is the format version of the lock file.
const lockVersion = 1

// ErrLock is returned when the lock file cannot be used: unreadable, of an
// unknown version, or an entry does not match its checksum.
var ErrLock = errors.New("package lock")

// lockEntry is the resolved dependency tree of one package. For npm it is the
// package-lock.json (every dependency with its integrity hash), for PyPI the
// requirements with all file hashes (resolved for every platform, so the
// same entry serves amd64 and arm64). SHA256 is the hash of Resolved and
// detects an entry that was changed by hand or damaged.
type lockEntry struct {
	Resolved string `json:"resolved"`
	SHA256   string `json:"sha256"`
}

type lockFile struct {
	Version  int                  `json:"version"`
	Packages map[string]lockEntry `json:"packages"`
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// lockKey identifies a lock entry. The interpreter is part of the key of a
// PyPI package because the resolution depends on it.
func (m *Manager) lockKey(ref Ref) string {
	if ref.Ecosystem == PyPI {
		return ref.String() + "@python" + m.pythonOf(ref)
	}
	return ref.String()
}

// readLock reads the lock file; a missing file is an empty lock. The parsed
// file is cached until its size or modification time changes.
func (m *Manager) readLock() (*lockFile, error) {
	fi, err := os.Stat(m.lockPath)
	if errors.Is(err, fs.ErrNotExist) {
		return &lockFile{Version: lockVersion, Packages: map[string]lockEntry{}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrLock, err)
	}
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	if m.cached != nil && m.cachedSize == fi.Size() && m.cachedMod.Equal(fi.ModTime()) {
		return m.cached, nil
	}
	b, err := os.ReadFile(m.lockPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrLock, err)
	}
	var lf lockFile
	if err := json.Unmarshal(b, &lf); err != nil {
		return nil, fmt.Errorf("%w: %s is not valid JSON", ErrLock, m.lockPath)
	}
	if lf.Version != lockVersion {
		return nil, fmt.Errorf("%w: %s has version %d, this MCPortal reads version %d", ErrLock, m.lockPath, lf.Version, lockVersion)
	}
	if lf.Packages == nil {
		lf.Packages = map[string]lockEntry{}
	}
	for k, e := range lf.Packages {
		if digest(e.Resolved) != e.SHA256 {
			return nil, fmt.Errorf("%w: the entry for %s does not match its checksum; restore the file or delete the entry to resolve it again", ErrLock, k)
		}
	}
	m.cached, m.cachedSize, m.cachedMod = &lf, fi.Size(), fi.ModTime()
	return &lf, nil
}

// putLock adds an entry. The caller holds the install lock, so no other
// process writes at the same time; the file is replaced atomically.
func (m *Manager) putLock(key string, e lockEntry) error {
	lf, err := m.readLock()
	if err != nil {
		return err
	}
	next := &lockFile{Version: lockVersion, Packages: map[string]lockEntry{key: e}}
	for k, v := range lf.Packages {
		if k != key {
			next.Packages[k] = v
		}
	}
	b, err := json.MarshalIndent(next, "", "  ") // map keys are sorted: stable diffs
	if err != nil {
		return fmt.Errorf("%w: %w", ErrLock, err)
	}
	if err := writeFileAtomic(m.lockPath, append(b, '\n'), 0o644); err != nil {
		return fmt.Errorf("%w: %w", ErrLock, err)
	}
	return nil
}

func writeFileAtomic(path string, data []byte, perm fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // gone after a successful rename; nothing to do otherwise
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// flock takes an exclusive lock on path until the returned function is
// called, polling so that ctx can end the wait. It serialises installs
// between the server and the command line.
func flock(ctx context.Context, path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil // closing releases the lock
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}
