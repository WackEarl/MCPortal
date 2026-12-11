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

// markerName is written last into an install directory; a directory without
// it is an interrupted install and is removed and redone.
const markerName = ".mcportal-installed"

// Options configure a Manager.
type Options struct {
	// Dir is the packages directory. It must be writable for MCPortal; it
	// should not be writable for the children.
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
		flights: map[string]*flight{},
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
	mark, err := readMarker(m.installDir(ref))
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

func readMarker(dir string) (marker, error) {
	var mk marker
	b, err := os.ReadFile(filepath.Join(dir, markerName))
	if err != nil {
		return mk, err
	}
	if err := json.Unmarshal(b, &mk); err != nil {
		return marker{}, err
	}
	return mk, nil
}

// runInstall installs one package under the install lock and records it.
func (m *Manager) runInstall(base context.Context, ref Ref) error {
	ctx, cancel := context.WithTimeout(base, m.timeout)
	defer cancel()
	if err := os.MkdirAll(m.dir, 0o755); err != nil { //nolint:gosec // G301: the children must be able to read the packages
		return fmt.Errorf("%w: %w", ErrInstall, err)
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
	if mk, err := readMarker(dir); err == nil {
		// Another process finished it while we waited, or the lock entry
		// was lost: take over what is on disk.
		switch {
		case hasLock && mk.SHA256 == locked.SHA256:
			return nil
		case !hasLock:
			if resolved, err := m.readResolved(ref, dir); err == nil && digest(resolved) == mk.SHA256 {
				m.log.Info("package was installed without a lock entry; recording it", "package", ref.String())
				return m.putLock(key, lockEntry{Resolved: resolved, SHA256: mk.SHA256})
			}
		}
	}

	start := time.Now()
	m.log.Info("installing package", "package", ref.String(), "from_lock", hasLock)
	if err := m.removeTree(ctx, dir); err != nil {
		return fmt.Errorf("%w: %w", ErrInstall, err)
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil { //nolint:gosec // G301: readable for the children
		return fmt.Errorf("%w: %w", ErrInstall, err)
	}
	if err := os.Mkdir(dir, 0o755); err != nil { //nolint:gosec // G301: readable for the children
		return fmt.Errorf("%w: %w", ErrInstall, err)
	}
	if err := openForInstall(dir); err != nil {
		return fmt.Errorf("%w: %w", ErrInstall, err)
	}
	var resolved string
	switch ref.Ecosystem {
	case PyPI:
		resolved, err = m.installPyPI(ctx, ref, dir, locked.Resolved, hasLock)
	default:
		resolved, err = m.installNPM(ctx, ref, dir, locked.Resolved, hasLock)
	}
	if err != nil {
		_ = m.removeTree(ctx, dir) // an interrupted install must not look like an install
		return err
	}
	sum := digest(resolved)
	if hasLock && sum != locked.SHA256 {
		_ = m.removeTree(ctx, dir)
		return fmt.Errorf("%w: %s resolved differently from its lock entry", ErrInstall, ref.Spec)
	}
	if !hasLock {
		if err := m.putLock(key, lockEntry{Resolved: resolved, SHA256: sum}); err != nil {
			_ = m.removeTree(ctx, dir)
			return err
		}
	}
	mk, err := json.Marshal(marker{SHA256: sum, InstalledAt: time.Now().UTC()})
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInstall, err)
	}
	if err := os.WriteFile(filepath.Join(dir, markerName), mk, 0o644); err != nil { //nolint:gosec // G306: readable for the children
		_ = m.removeTree(ctx, dir)
		return fmt.Errorf("%w: %w", ErrInstall, err)
	}
	if err := closeInstall(dir); err != nil {
		return fmt.Errorf("%w: %w", ErrInstall, err)
	}
	m.log.Info("package installed", "package", ref.String(), "seconds", int(time.Since(start).Seconds()))
	return nil
}

// readResolved reads back the lock text an install left in dir.
func (m *Manager) readResolved(ref Ref, dir string) (string, error) {
	name := "package-lock.json"
	if ref.Ecosystem == PyPI {
		name = "requirements.txt"
	}
	b, err := os.ReadFile(filepath.Join(dir, name))
	return string(b), err
}

// installerEnv is the environment of npm and uv: what the servers get, plus
// the proxy and registry settings that downloads need.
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
	// Fixed: no interpreter downloads (they would end up in a directory that
	// is not persistent and make a start depend on the network), no prompts
	// and no update checks.
	return append(env,
		"UV_PYTHON_DOWNLOADS=never", "UV_NO_PROGRESS=1", "UV_LINK_MODE=copy", "UV_NO_CONFIG=1",
		"NPM_CONFIG_UPDATE_NOTIFIER=false", "NPM_CONFIG_FUND=false", "NPM_CONFIG_AUDIT=false",
	)
}

// Prune removes install directories that no ref uses and returns them. With
// dryRun it only lists them. Lock entries stay, so that a removed version can
// be installed again from the same hashes.
func (m *Manager) Prune(ctx context.Context, keep []Ref, dryRun bool) ([]string, error) {
	keepDirs := map[string]bool{}
	for _, r := range keep {
		keepDirs[m.installDir(r)] = true
	}
	var removed []string
	for _, eco := range []string{"npm", "pypi"} {
		entries, err := os.ReadDir(filepath.Join(m.dir, eco))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return removed, err
		}
		for _, e := range entries {
			path := filepath.Join(m.dir, eco, e.Name())
			if keepDirs[path] {
				continue
			}
			removed = append(removed, path)
			if dryRun {
				continue
			}
			if err := m.removeTree(ctx, path); err != nil {
				return removed, err
			}
		}
	}
	slices.Sort(removed)
	return removed, nil
}
