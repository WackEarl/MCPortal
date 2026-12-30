package packages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Errors of the manager.
var (
	// ErrInstall: installing a package failed.
	ErrInstall = errors.New("installing the package failed")
	// ErrNoEntry: the installed package offers no usable executable, or
	// several without a choice.
	ErrNoEntry = errors.New("no executable to start")
)

// DefaultPython is the interpreter of PyPI packages without "python".
const DefaultPython = "3.12"

// DefaultTimeout bounds one install.
const DefaultTimeout = 10 * time.Minute

// markerName is written last into the metadata directory of a package; an
// install directory without it is an interrupted install and is removed and
// redone.
const markerName = "installed.json"

// oldMarkerName is the marker of MCPortal up to 1.2.0, in the install
// directory itself. It is only read.
const oldMarkerName = ".mcportal-installed"

// Options configure a Manager.
type Options struct {
	// Dir is the packages directory. It must be writable for MCPortal. When it
	// is writable for the children, nothing is installed.
	Dir string
	// LockPath is the lock file. Default: lock.json in Dir.
	LockPath string
	Logger   *slog.Logger
	// Lookup reads MCPortal's environment for the installers. Default
	// os.LookupEnv.
	Lookup func(string) (string, bool)
	// ChildUID and ChildGID: the installers run under these ids (both or
	// none), like the servers.
	ChildUID, ChildGID *uint32
	// Python is the interpreter for PyPI packages without "python".
	Python string
	// Runner runs npm and uv. Default: real processes.
	Runner Runner
	// Timeout bounds one install. Default DefaultTimeout.
	Timeout time.Duration
}

// Manager installs packages and finds their executables. It is safe for
// concurrent use; installs of one package are shared between callers.
type Manager struct {
	dir       string
	lockPath  string
	log       *slog.Logger
	lookup    func(string) (string, bool)
	uid, gid  *uint32
	defPython string
	run       Runner
	timeout   time.Duration
	maxLock   int // limit of the lock file in bytes

	base   context.Context // lifetime of all installs; ended by Close
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	flights map[string]*flight

	cacheMu    sync.Mutex
	cached     *lockFile
	cachedSize int64
	cachedMod  time.Time
}

type flight struct {
	done chan struct{}
	err  error
}

// New returns a Manager. Nothing is created until the first install. Running
// installs end when ctx ends or Close is called.
func New(ctx context.Context, opts Options) *Manager {
	m := &Manager{
		dir: opts.Dir, lockPath: opts.LockPath, log: opts.Logger, lookup: opts.Lookup,
		uid: opts.ChildUID, gid: opts.ChildGID, defPython: opts.Python, run: opts.Runner, timeout: opts.Timeout,
		flights: map[string]*flight{}, maxLock: maxLockFile,
	}
	if m.lockPath == "" {
		m.lockPath = filepath.Join(m.dir, "lock.json")
	}
	if m.log == nil {
		m.log = slog.New(slog.DiscardHandler)
	}
	if m.lookup == nil {
		m.lookup = os.LookupEnv
	}
	if m.defPython == "" {
		m.defPython = DefaultPython
	}
	if m.run == nil {
		m.run = execRunner{uid: m.uid, gid: m.gid}
	}
	if m.timeout <= 0 {
		m.timeout = DefaultTimeout
	}
	m.base, m.cancel = context.WithCancel(ctx)
	return m
}

// Close cancels running installs and waits for them.
func (m *Manager) Close() {
	m.cancel()
	m.wg.Wait()
}

func (m *Manager) pythonOf(ref Ref) string {
	if ref.Python != "" {
		return ref.Python
	}
	return m.defPython
}

// installDir is where a package lives. Every version has its own directory,
// so that going back to the previous version needs no download, and servers
// with the same package share one.
func (m *Manager) installDir(ref Ref) string {
	switch ref.Ecosystem {
	case PyPI:
		return filepath.Join(m.dir, "pypi", ref.Name+"=="+ref.Version+"-python"+m.pythonOf(ref))
	default:
		return filepath.Join(m.dir, "npm", strings.ReplaceAll(ref.Name, "/", "+")+"@"+ref.Version)
	}
}

// metaDir is where MCPortal keeps its own files of a package.
func (m *Manager) metaDir(ref Ref) string { return m.metaOf(m.installDir(ref)) }

// metaOf returns the metadata directory that belongs to an install directory.
func (m *Manager) metaOf(dir string) string {
	return filepath.Join(m.dir, metaName, filepath.Base(filepath.Dir(dir)), filepath.Base(dir))
}

// Dir returns the install directory of a package, installed or not.
func (m *Manager) Dir(ref Ref) string { return m.installDir(ref) }

// Entry says how to start a server from its package: the command and the
// arguments that come before the server's own args.
type Entry struct {
	Command string
	Args    []string
}

// Ensure installs the package if needed and returns how to start it. It
// waits for an install that is already running. The install itself belongs to
// the manager, not to ctx: when ctx ends the caller stops waiting, the
// install carries on and the next call finds it done.
func (m *Manager) Ensure(ctx context.Context, ref Ref) (Entry, error) {
	if err := m.install(ctx, ref); err != nil {
		return Entry{}, err
	}
	return m.entry(ref)
}

// Installed reports whether the package is installed and matches the lock.
func (m *Manager) Installed(ref Ref) bool {
	mark, _, err := m.readMarker(ref)
	if err != nil {
		return false
	}
	lf, err := m.readLock()
	if err != nil {
		return false
	}
	e, ok := lf.Packages[m.lockKey(ref)]
	return ok && e.SHA256 == mark.SHA256
}

func (m *Manager) install(ctx context.Context, ref Ref) error {
	if m.Installed(ref) {
		return nil
	}
	dir := m.installDir(ref)
	m.mu.Lock()
	f, ok := m.flights[dir]
	if !ok {
		f = &flight{done: make(chan struct{})}
		m.flights[dir] = f
		m.wg.Go(func() {
			f.err = m.runInstall(m.base, ref)
			m.mu.Lock()
			delete(m.flights, dir)
			m.mu.Unlock()
			close(f.done)
		})
	}
	m.mu.Unlock()
	select {
	case <-f.done:
		return f.err
	case <-ctx.Done():
		return fmt.Errorf("waiting for the install of %s: %w", ref.Spec, context.Cause(ctx))
	}
}

type marker struct {
	SHA256      string    `json:"sha256"`
	InstalledAt time.Time `json:"installedAt"`
}

// readMarker returns the marker of a finished install. It is an error when the
// install directory is missing or still open. old reports a marker of
// MCPortal up to 1.2.0.
func (m *Manager) readMarker(ref Ref) (mk marker, old bool, err error) {
	dir := m.installDir(ref)
	if !workDirClosed(dir) {
		return marker{}, false, fmt.Errorf("%s is not a finished install", dir)
	}
	b, err := readFile(m.metaDir(ref), markerName, self())
	if errors.Is(err, fs.ErrNotExist) {
		old = true
		b, err = readFile(dir, oldMarkerName, self())
	}
	if err != nil {
		return marker{}, old, err
	}
	if err := json.Unmarshal(b, &mk); err != nil {
		return marker{}, old, err
	}
	return mk, old, nil
}

// runInstall installs one package under the install lock and records it.
func (m *Manager) runInstall(base context.Context, ref Ref) error {
	ctx, cancel := context.WithTimeout(base, m.timeout)
	defer cancel()
	if err := os.MkdirAll(m.dir, 0o755); err != nil { //nolint:gosec // G301: the children must be able to read the packages
		return fmt.Errorf("%w: %w", ErrInstall, err)
	}
	if err := m.checkDirs(); err != nil {
		return fmt.Errorf("%w: nothing is installed into this directory: %w", ErrInstall, err)
	}
	unlock, err := flock(ctx, filepath.Join(m.dir, ".install.lock"))
	if err != nil {
		return fmt.Errorf("%w: waiting for the install lock: %w", ErrInstall, err)
	}
	defer unlock()

	key := m.lockKey(ref)
	dir := m.installDir(ref)
	lf, err := m.readLock()
	if err != nil {
		return err
	}
	locked, hasLock := lf.Packages[key]
	if mk, old, err := m.readMarker(ref); err == nil {
		// Another process finished it while we waited, or the lock entry
		// was lost: take over what is on disk.
		switch {
		case hasLock && mk.SHA256 == locked.SHA256:
			return nil
		case !hasLock:
			if resolved, err := m.readResolved(ref, old); err == nil && digest(resolved) == mk.SHA256 {
				m.log.Info("package was installed without a lock entry; recording it", "package", ref.String())
				return m.putLock(key, lockEntry{Resolved: resolved, SHA256: mk.SHA256})
			}
		}
	}

	start := time.Now()
	m.log.Info("installing package", "package", ref.String(), "from_lock", hasLock)
	if err := m.remove(ctx, dir); err != nil {
		return fmt.Errorf("%w: %w", ErrInstall, err)
	}
	if err := m.installInto(ctx, ref, key, dir, locked, hasLock); err != nil {
		_ = m.remove(ctx, dir) // an interrupted install must not look like an install
		if !errors.Is(err, ErrInstall) && !errors.Is(err, ErrLock) {
			err = fmt.Errorf("%w: %w", ErrInstall, err)
		}
		return err
	}
	m.log.Info("package installed", "package", ref.String(), "seconds", int(time.Since(start).Seconds()))
	return nil
}

// installInto creates the directories of a package, runs the installer and
// records the result; the marker comes last.
func (m *Manager) installInto(ctx context.Context, ref Ref, key, dir string, locked lockEntry, hasLock bool) error {
	meta := m.metaDir(ref)
	for _, d := range []string{filepath.Dir(dir), filepath.Dir(filepath.Dir(meta)), filepath.Dir(meta), meta} {
		if err := ensureDir(d); err != nil {
			return err
		}
	}
	if err := m.makeWorkDir(ctx, dir); err != nil {
		return err
	}
	install := m.installNPM
	if ref.Ecosystem == PyPI {
		install = m.installPyPI
	}
	resolved, err := install(ctx, ref, dir, meta, locked.Resolved, hasLock)
	if err != nil {
		return err
	}
	sum := digest(resolved)
	if hasLock && sum != locked.SHA256 {
		return fmt.Errorf("%w: %s resolved differently from its lock entry", ErrInstall, ref.Spec)
	}
	if err := closeWorkDir(dir); err != nil {
		return err
	}
	if !hasLock {
		if err := m.putLock(key, lockEntry{Resolved: resolved, SHA256: sum}); err != nil {
			return err
		}
	}
	mk, err := json.Marshal(marker{SHA256: sum, InstalledAt: time.Now().UTC()})
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(meta, markerName), mk, 0o644)
}

// resolvedName is the file with the resolved tree of a package.
func resolvedName(ref Ref) string {
	if ref.Ecosystem == PyPI {
		return "requirements.txt"
	}
	return "package-lock.json"
}

// readResolved reads back the lock text of a finished install: MCPortal's own
// copy, or for an install of MCPortal up to 1.2.0 the file in the install
// directory. The caller compares it with the marker.
func (m *Manager) readResolved(ref Ref, old bool) (string, error) {
	dir, owners := m.metaDir(ref), []uint32{self()}
	if old {
		dir = m.installDir(ref)
		if m.uid != nil {
			owners = append(owners, *m.uid)
		}
	}
	b, err := readFile(dir, resolvedName(ref), owners...)
	return string(b), err
}

// installerEnv is the environment of npm and uv: what the servers get, plus
// the proxy and registry settings that downloads need. npm reads only the user
// configuration that the operator names, never the one in HOME.
func (m *Manager) installerEnv() []string {
	names := []string{
		"PATH", "HOME", "LANG", "LC_ALL", "TZ", "TMPDIR",
		"XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME",
		"NPM_CONFIG_CACHE", "npm_config_cache", "NPM_CONFIG_REGISTRY", "npm_config_registry",
		"UV_CACHE_DIR", "UV_PYTHON_INSTALL_DIR", "UV_INDEX_URL", "UV_DEFAULT_INDEX", "UV_EXTRA_INDEX_URL",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
	}
	var env []string
	for _, k := range names {
		if v, ok := m.lookup(k); ok {
			env = append(env, k+"="+v)
		}
	}
	userConfig := false
	for _, k := range []string{"NPM_CONFIG_USERCONFIG", "npm_config_userconfig"} {
		// npm ignores an empty value and would read the file in HOME.
		if v, ok := m.lookup(k); ok && v != "" {
			env, userConfig = append(env, k+"="+v), true
		}
	}
	if !userConfig {
		env = append(env, "NPM_CONFIG_USERCONFIG="+os.DevNull)
	}
	// Fixed: no interpreter downloads (they would end up in a directory that
	// is not persistent and make a start depend on the network), no prompts
	// and no update checks.
	return append(env,
		"UV_PYTHON_DOWNLOADS=never", "UV_NO_PROGRESS=1", "UV_LINK_MODE=copy", "UV_NO_CONFIG=1",
		"NPM_CONFIG_UPDATE_NOTIFIER=false", "NPM_CONFIG_FUND=false", "NPM_CONFIG_AUDIT=false",
	)
}

// checkDirs is CheckDirs for this manager. Without a user of their own for the
// servers there is nothing to check.
func (m *Manager) checkDirs() error {
	if m.uid == nil || m.gid == nil {
		return nil
	}
	return CheckDirs(m.dir, self(), *m.uid, *m.gid)
}

// Prune removes install directories that no ref uses, with MCPortal's own
// files of these packages, and such files that have no install directory, and
// returns the paths that are gone. A path that cannot be removed does not stop
// the others; the error names each of them. With dryRun it only lists them.
// Lock entries stay, so that a removed version can be installed again from the
// same hashes. Before it removes anything it makes the same check of the
// packages directory as an install and takes the install lock, so that no
// install is running while it lists and removes.
func (m *Manager) Prune(ctx context.Context, keep []Ref, dryRun bool) ([]string, error) {
	if _, err := os.Stat(m.dir); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if !dryRun {
		if err := m.checkDirs(); err != nil {
			return nil, fmt.Errorf("nothing is removed from this directory: %w", err)
		}
		unlock, err := m.lockForPrune(ctx)
		if err != nil {
			return nil, fmt.Errorf("nothing is removed, waiting for the install lock: %w", err)
		}
		defer unlock()
	}
	keepDirs := map[string]bool{}
	for _, r := range keep {
		keepDirs[m.installDir(r)] = true
	}
	var removed []string
	var errs []error
	// drop removes one path and lists it when it is gone.
	drop := func(path string, remove func() error) {
		if !dryRun {
			if err := remove(); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", path, err))
				return
			}
		}
		removed = append(removed, path)
	}
	// Installs first, then the files that are left without one.
	for _, root := range []string{m.dir, filepath.Join(m.dir, metaName)} {
		for _, eco := range []string{"npm", "pypi"} {
			entries, err := os.ReadDir(filepath.Join(root, eco))
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
			for _, e := range entries {
				if ctx.Err() != nil {
					slices.Sort(removed)
					return removed, errors.Join(append(errs, context.Cause(ctx))...)
				}
				dir := filepath.Join(m.dir, eco, e.Name())
				if keepDirs[dir] {
					continue
				}
				if root == m.dir {
					drop(dir, func() error { return m.remove(ctx, dir) })
					continue
				}
				if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
					meta := m.metaOf(dir)
					drop(meta, func() error { return os.RemoveAll(meta) })
				} else if err != nil {
					errs = append(errs, err)
				}
			}
		}
	}
	slices.Sort(removed)
	return removed, errors.Join(errs...)
}

// lockForPrune takes the install lock and waits for it at most as long as an
// install may take.
func (m *Manager) lockForPrune(ctx context.Context) (func(), error) {
	path := filepath.Join(m.dir, ".install.lock")
	// With an ended context flock tries once and does not wait.
	once, cancel := context.WithCancel(ctx)
	cancel()
	unlock, err := flock(once, path)
	if !errors.Is(err, context.Canceled) {
		return unlock, err
	}
	m.log.Info("waiting for a running install to finish before removing packages")
	ctx, cancel = context.WithTimeout(ctx, m.timeout)
	defer cancel()
	return flock(ctx, path)
}
