// Package doctor checks a MCPortal installation: the separation of the
// stdio children from MCPortal's data, file permissions, the runtimes of the
// image, Docker access and the kernel hardening of the process.
package doctor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/dockerctl"
	"github.com/WackEarl/mcportal/internal/packages"
	"github.com/WackEarl/mcportal/internal/provision"
	"github.com/WackEarl/mcportal/internal/store"
)

// Level is the outcome of one check.
type Level int

// Levels, from good to bad. Only Fail makes "mcportal doctor" exit with 1.
const (
	OK Level = iota
	Info
	Warn
	Fail
)

func (l Level) String() string {
	switch l {
	case OK:
		return "ok"
	case Info:
		return "info"
	case Warn:
		return "warn"
	default:
		return "FAIL"
	}
}

// Result is one finding.
type Result struct {
	Level  Level
	Check  string
	Detail string
}

// Env is what the checks look at. Zero fields use the real system.
type Env struct {
	Settings *config.Settings
	// Provision is what MCPortal provisions at start (secret files); the
	// check is skipped when it is empty.
	Provision provision.Options
	// Getenv reads MCPortal's environment (the children's HOME and caches).
	Getenv func(string) string
	// Euid is MCPortal's effective user id.
	Euid int
	// ProcRoot and SysRoot are "/proc" and "/sys" unless a test replaces
	// them.
	ProcRoot, SysRoot string
	// DockerSocket is the path of a directly mounted Docker socket.
	DockerSocket string
	LookPath     func(string) (string, error)
	// FindPython returns the interpreter of a version that uv has installed.
	// Default: packages.Manager, with the ids of Settings.
	FindPython func(ctx context.Context, version string) (string, error)
	HTTP       *http.Client
}

// checkTimeout bounds every command and request of a check.
const checkTimeout = 10 * time.Second

func (e *Env) defaults() {
	if e.Getenv == nil {
		e.Getenv = os.Getenv
	}
	if e.ProcRoot == "" {
		e.ProcRoot = "/proc"
	}
	if e.SysRoot == "" {
		e.SysRoot = "/sys"
	}
	if e.DockerSocket == "" {
		e.DockerSocket = "/var/run/docker.sock"
	}
	if e.LookPath == nil {
		e.LookPath = exec.LookPath
	}
	if e.HTTP == nil {
		e.HTTP = &http.Client{Timeout: checkTimeout}
	}
}

// Run performs all checks in a fixed order.
func Run(ctx context.Context, env Env) []Result {
	env.defaults()
	proc := readProcStatus(filepath.Join(env.ProcRoot, "self", "status"))
	var out []Result
	out = append(out, separation(&env, proc)...)
	out = append(out, publicURL(&env)...)
	out = append(out, dataDir(&env)...)
	out = append(out, configFile(&env)...)
	out = append(out, provisioning(&env)...)
	out = append(out, childDirs(&env)...)
	out = append(out, packagesDir(&env)...)
	out = append(out, runtimes(ctx, &env)...)
	out = append(out, docker(ctx, &env)...)
	out = append(out, sandbox(ctx, &env)...)
	out = append(out, kernel(&env, proc)...)
	return out
}

// publicURL warns when MCPORTAL_PUBLIC_URL is not set: the session cookies
// are then Secure, so a sign-in over plain http:// gets no cookie back, and
// bots get no link to their unlock request. It also warns about an address
// that points at this machine and about a plain http:// address of another
// machine (clear text on the network).
func publicURL(env *Env) []Result {
	const check = "public URL"
	if env.Settings == nil || env.Settings.PublicURL == "" {
		return []Result{{Warn, check, "MCPORTAL_PUBLIC_URL is not set: the sign-in cookie is Secure, so signing in over plain http:// fails, and bots get no link to their unlock request; set it to the address the operator opens (an http:// address keeps the cookies usable without TLS)"}}
	}
	if u, err := url.Parse(env.Settings.PublicURL); err == nil && ThisMachine(u.Hostname()) {
		return []Result{{Warn, check, "MCPORTAL_PUBLIC_URL " + RedactURL(env.Settings.PublicURL) + " points at this machine, so the unlock links bots hand on (and the approval links in approk) only open on the MCPortal host; set it to the address the operator opens"}}
	}
	if u, err := url.Parse(env.Settings.PublicURL); err == nil && u.Scheme == "http" {
		return []Result{{Warn, check, "MCPORTAL_PUBLIC_URL " + RedactURL(env.Settings.PublicURL) + " is plain http:// on another machine: the operator cookie is not marked Secure, and the operator password, unlock links and bot tokens cross the network in clear text; put TLS in front of MCPortal and use its https:// address (docs/deployment.md)"}}
	}
	return []Result{{OK, check, RedactURL(env.Settings.PublicURL)}}
}

// RedactURL returns raw without the user info (user:password@) of its
// authority, which is replaced by ***@. An address that somebody typed with a
// password in it must not be written to the log or to the terminal. It works
// on the text, not on a parsed URL, and it errs on the side of hiding: a
// password may hold a / ? # or @ that was not percent-encoded, which ends the
// authority for a parser (and makes url.Parse fail, or leaves a harmless-
// looking host:port), so everything between "://" and the last @ of the
// value counts as user info. A value that does not parse is redacted as
// well. The price is a base address with a @ in its path or query: it is
// shortened to what follows the last @, which a public address does not have.
//
// Not redacted on purpose: a secret in the path, the query or the fragment
// (https://host/?token=...). MCPORTAL_PUBLIC_URL is the address the operator
// opens, a base address with nothing secret in it; user info is the only
// part of it that somebody could mistake for a place for a password.
func RedactURL(raw string) string {
	head, tail, ok := cutUserInfo(raw)
	if !ok {
		return raw
	}
	return head + "***@" + tail
}

// StripUserInfo returns raw without the user info, cut like RedactURL does
// it, and without the ***@ that RedactURL leaves in its place. The links that
// bots get are made from it: they must not carry the password of the address.
func StripUserInfo(raw string) string {
	head, tail, ok := cutUserInfo(raw)
	if !ok {
		return raw
	}
	return head + tail
}

// cutUserInfo splits raw into what stands up to and including "://" and what
// follows the last @ after it; ok is false when raw has no scheme or no @.
func cutUserInfo(raw string) (head, tail string, ok bool) {
	i := strings.Index(raw, "://")
	if i < 0 {
		return "", "", false
	}
	_, tail, found := strings.CutLast(raw[i+3:], "@")
	if !found {
		return "", "", false
	}
	return raw[:i+3], tail, true
}

// ThisMachine reports whether host names the local machine: localhost, a
// name under .localhost, a loopback or an unspecified address. A trailing dot
// (localhost.) and the case do not matter. The start of the server and
// "mcportal doctor" both use it for MCPORTAL_PUBLIC_URL.
func ThisMachine(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && (ip.IsLoopback() || ip.IsUnspecified())
}

// Failed reports whether any result is a failure.
func Failed(rs []Result) bool {
	for _, r := range rs {
		if r.Level == Fail {
			return true
		}
	}
	return false
}

// Capability numbers from linux/capability.h that matter here.
const (
	capKill     = 5
	capSetGID   = 6
	capSetUID   = 7
	capSysAdmin = 21
)

var capNames = []string{
	"CHOWN", "DAC_OVERRIDE", "DAC_READ_SEARCH", "FOWNER", "FSETID", "KILL", "SETGID", "SETUID",
	"SETPCAP", "LINUX_IMMUTABLE", "NET_BIND_SERVICE", "NET_BROADCAST", "NET_ADMIN", "NET_RAW",
	"IPC_LOCK", "IPC_OWNER", "SYS_MODULE", "SYS_RAWIO", "SYS_CHROOT", "SYS_PTRACE", "SYS_PACCT",
	"SYS_ADMIN", "SYS_BOOT", "SYS_NICE", "SYS_RESOURCE", "SYS_TIME", "SYS_TTY_CONFIG", "MKNOD",
	"LEASE", "AUDIT_WRITE", "AUDIT_CONTROL", "SETFCAP", "MAC_OVERRIDE", "MAC_ADMIN", "SYSLOG",
	"WAKE_ALARM", "BLOCK_SUSPEND", "AUDIT_READ", "PERFMON", "BPF", "CHECKPOINT_RESTORE",
}

// procStatus holds the fields of /proc/self/status that the checks use.
type procStatus struct {
	ok         bool
	capEff     uint64
	noNewPrivs string
	seccomp    string
}

func readProcStatus(path string) procStatus {
	b, err := os.ReadFile(path)
	if err != nil {
		return procStatus{}
	}
	ps := procStatus{ok: true}
	for line := range strings.SplitSeq(string(b), "\n") {
		k, v, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		v = strings.TrimSpace(v)
		switch k {
		case "CapEff":
			n, err := strconv.ParseUint(v, 16, 64)
			if err != nil {
				return procStatus{}
			}
			ps.capEff = n
		case "NoNewPrivs":
			ps.noNewPrivs = v
		case "Seccomp":
			ps.seccomp = v
		}
	}
	return ps
}

func (p procStatus) has(c int) bool { return p.capEff&(1<<c) != 0 }

func capList(mask uint64) string {
	var names []string
	for i := range 64 {
		if mask&(1<<i) == 0 {
			continue
		}
		if i < len(capNames) {
			names = append(names, capNames[i])
		} else {
			names = append(names, strconv.Itoa(i))
		}
	}
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

func separation(env *Env, proc procStatus) []Result {
	const check = "child separation"
	s := env.Settings
	if s.ChildUID == nil {
		if env.Euid == 0 {
			return []Result{{Fail, check, "MCPORTAL_CHILD_UID/GID are not set: stdio servers run as root and can read and change MCPortal's data and grants"}}
		}
		return []Result{{Warn, check, fmt.Sprintf("MCPORTAL_CHILD_UID/GID are not set: stdio servers run as MCPortal's own UID %d and can read and change its data and grants", env.Euid)}}
	}
	uid, gid := *s.ChildUID, *s.ChildGID
	switch {
	case uid == 0:
		return []Result{{Fail, check, "MCPORTAL_CHILD_UID is 0: stdio servers would run as root"}}
	case int64(uid) == int64(env.Euid):
		return []Result{{Fail, check, fmt.Sprintf("MCPORTAL_CHILD_UID %d is MCPortal's own UID: no separation", uid)}}
	}
	if proc.ok {
		var missing []string
		for _, c := range []int{capSetUID, capSetGID, capKill} {
			if !proc.has(c) {
				missing = append(missing, capNames[c])
			}
		}
		if len(missing) > 0 {
			return []Result{{Fail, check, fmt.Sprintf("MCPortal lacks the capabilities %s: it cannot start stdio servers as %d:%d or stop them", strings.Join(missing, ", "), uid, gid)}}
		}
	}
	return []Result{{OK, check, fmt.Sprintf("stdio servers run as %d:%d, MCPortal as UID %d", uid, gid, env.Euid)}}
}

func owner(fi fs.FileInfo) (int64, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int64(st.Uid), true
}

func dataDir(env *Env) []Result {
	const check = "data directory"
	dir := env.Settings.DataDir
	fi, err := os.Stat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return []Result{{Warn, check, dir + " does not exist yet; serve creates it with mode 0700"}}
	case err != nil:
		return []Result{{Fail, check, err.Error()}}
	case !fi.IsDir():
		return []Result{{Fail, check, dir + " is not a directory"}}
	}
	var out []Result
	if uid, ok := owner(fi); ok && uid != int64(env.Euid) {
		out = append(out, Result{Fail, check, fmt.Sprintf("%s belongs to UID %d, not to MCPortal (UID %d)", dir, uid, env.Euid)})
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		out = append(out, Result{Fail, check, fmt.Sprintf("%s has mode %04o: other users can reach MCPortal's data; chmod 700", dir, perm)})
	}
	db := filepath.Join(dir, store.FileName)
	if fi, err := os.Stat(db); err == nil && fi.Mode().Perm()&0o077 != 0 {
		out = append(out, Result{Fail, check, fmt.Sprintf("%s has mode %04o; chmod 600", db, fi.Mode().Perm())})
	}
	if len(out) == 0 {
		out = append(out, Result{OK, check, dir + " is private to MCPortal (0700)"})
	}
	return out
}

// configFile checks who can read and change mcp.json. Nothing is reported
// when the file does not exist (the setup is not finished yet).
func configFile(env *Env) []Result {
	const check = "config file"
	path := env.Settings.ConfigPath
	if path == "" {
		return nil
	}
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	if w := config.FilePermissionWarning(path, env.Settings.ChildUID, env.Settings.ChildGID); w != "" {
		return []Result{{Warn, check, w}}
	}
	return []Result{{OK, check, path + " cannot be read or changed by the servers"}}
}

// provisioning reads the secret files of the startup provisioning and
// reports what is wrong with them. A missing or unusable file stops
// "mcportal serve", so it is a failure; a file other users can read is a
// warning. The content is never part of a result.
func provisioning(env *Env) []Result {
	const check = "provisioning"
	opts := env.Provision
	if opts.Empty() {
		return nil
	}
	warnings, problems := provision.Check(opts)
	var out []Result
	for _, err := range problems {
		out = append(out, Result{Fail, check, err.Error()})
	}
	for _, w := range warnings {
		out = append(out, Result{Warn, check, w})
	}
	if len(out) == 0 {
		out = append(out, Result{OK, check, fmt.Sprintf("%d secret files can be read and are private", countFiles(opts))})
	}
	return out
}

func countFiles(opts provision.Options) int {
	n := len(opts.Bots)
	if opts.OperatorFile != "" {
		n++
	}
	return n
}

// childDirVars are the directories the stdio children write to.
var childDirVars = []string{"HOME", "NPM_CONFIG_CACHE", "UV_CACHE_DIR", "XDG_CACHE_HOME", "TMPDIR"}

func childDirs(env *Env) []Result {
	const check = "child directories"
	if env.Settings.ChildUID == nil {
		return nil
	}
	uid := int64(*env.Settings.ChildUID)
	var out []Result
	var good []string
	for _, v := range childDirVars {
		dir := env.Getenv(v)
		if dir == "" {
			continue
		}
		fi, err := os.Stat(dir)
		if err != nil {
			out = append(out, Result{Warn, check, fmt.Sprintf("%s=%s: %v", v, dir, err)})
			continue
		}
		o, _ := owner(fi)
		if !fi.IsDir() || (o != uid && fi.Mode().Perm()&0o002 == 0) {
			out = append(out, Result{Warn, check, fmt.Sprintf("%s=%s is not writable for UID %d: servers that cache or install packages fail", v, dir, uid)})
			continue
		}
		good = append(good, v+"="+dir)
	}
	if len(good) > 0 {
		out = append(out, Result{OK, check, "writable for the children: " + strings.Join(good, ", ")})
	}
	return out
}

// packagesDir checks the directory of the installed packages: MCPortal must
// be able to write it, the servers must be able to read it and must not be
// able to write it, or MCPortal neither installs nor prunes there.
func packagesDir(env *Env) []Result {
	const check = "packages directory"
	dir := env.Settings.PackagesDir
	if dir == "" {
		return nil
	}
	fi, err := os.Stat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return []Result{{Info, check, dir + " does not exist yet; it is created at the first install of a server with \"package\""}}
	case err != nil:
		return []Result{{Warn, check, err.Error()}}
	case !fi.IsDir():
		return []Result{{Fail, check, dir + " is not a directory"}}
	}
	var out []Result
	perm := fi.Mode().Perm()
	own, _ := owner(fi)
	uid, gid := env.Settings.ChildUID, env.Settings.ChildGID
	switch {
	case uid != nil && gid != nil:
		// The check that an install makes as well.
		if err := packages.CheckDirs(dir, uint32(env.Euid), *uid, *gid); err != nil { //nolint:gosec // G115: a UID fits
			out = append(out, Result{Warn, check, err.Error() + "; until then nothing is installed or pruned, installed packages still start"})
		}
	case env.Euid != 0 && own != int64(env.Euid):
		out = append(out, Result{Warn, check, fmt.Sprintf("%s belongs to UID %d, MCPortal runs as UID %d and cannot install packages into it", dir, own, env.Euid)})
	}
	if uid != nil && own != int64(*uid) && perm&0o005 == 0 {
		out = append(out, Result{Warn, check, fmt.Sprintf("%s (mode %04o) is not readable for the servers (UID %d): packages cannot start; use mode 0755", dir, perm, *uid)})
	}
	if len(out) == 0 {
		detail := dir + " is readable"
		if uid != nil && gid != nil { // otherwise nothing checked who can write
			detail += fmt.Sprintf("; the servers cannot write to it or its top directories, the files of installed packages belong to their UID (%d)", *uid)
		}
		out = append(out, Result{OK, check, detail})
	}
	return out
}

func runtimes(ctx context.Context, env *Env) []Result {
	const check = "runtimes"
	var found, missing []string
	for _, name := range []string{"node", "npm", "npx", "uv", "uvx", "git"} {
		if _, err := env.LookPath(name); err != nil {
			missing = append(missing, name)
		} else {
			found = append(found, name)
		}
	}
	var out []Result
	if len(found) > 0 {
		out = append(out, Result{OK, check, "found: " + strings.Join(found, ", ")})
	}
	if len(missing) > 0 {
		out = append(out, Result{Warn, check, "not found: " + strings.Join(missing, ", ") + "; servers that need them cannot start"})
	}
	if _, err := env.LookPath("uv"); err != nil {
		return out
	}
	return append(out, pythons(ctx, env)...)
}

// pythons reports the interpreters that uv finds for the servers.
func pythons(ctx context.Context, env *Env) []Result {
	find := env.FindPython
	if find == nil {
		opts := packages.Options{}
		if s := env.Settings; s != nil {
			opts.ChildUID, opts.ChildGID = s.ChildUID, s.ChildGID
		}
		m := packages.New(ctx, opts)
		defer m.Close()
		find = m.FindPython
	}
	var out []Result
	for _, v := range []string{"3.12", "3.13"} {
		cctx, cancel := context.WithTimeout(ctx, checkTimeout)
		path, err := find(cctx, v)
		// A uv that is killed at the deadline also ends with an ExitError.
		ctxErr := cctx.Err()
		cancel()
		var exit *exec.ExitError
		switch {
		case err == nil:
			out = append(out, Result{OK, "python " + v, path})
		case ctxErr == nil && errors.As(err, &exit):
			out = append(out, Result{Warn, "python " + v, "not installed for uv: servers with --python " + v + " download it or fail"})
		default:
			if ctxErr != nil {
				err = ctxErr
			}
			out = append(out, Result{Warn, "python " + v, "could not be checked: " + err.Error()})
		}
	}
	return out
}

func docker(ctx context.Context, env *Env) []Result {
	const check = "docker"
	var out []Result
	if _, err := os.Stat(env.DockerSocket); err == nil {
		out = append(out, Result{Warn, check, env.DockerSocket + " is mounted: MCPortal only needs the socket proxy (MCPORTAL_DOCKER_URL), and the socket gives control over the host"})
	}
	u := env.Settings.DockerURL
	if u == "" {
		return append(out, Result{Info, check, "MCPORTAL_DOCKER_URL is not set: container wake is off"})
	}
	cctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, u+"/_ping", nil)
	if err != nil {
		return append(out, Result{Fail, check, "MCPORTAL_DOCKER_URL: " + err.Error()})
	}
	resp, err := env.HTTP.Do(req)
	if err != nil {
		return append(out, Result{Fail, check, "the socket proxy does not answer: " + err.Error()})
	}
	_ = resp.Body.Close() // only the status matters
	if resp.StatusCode != http.StatusOK {
		return append(out, Result{Fail, check, "the socket proxy answers /_ping with " + resp.Status})
	}
	detail := "the socket proxy answers"
	if v := resp.Header.Get("Api-Version"); v != "" {
		detail += " (Docker API " + v + ")"
	}
	return append(out, Result{OK, check, detail})
}

// sandbox checks the Docker socket proxy of the docker sandbox. That proxy
// may create containers, which makes it root on the host for whoever can
// talk to it; the stdio servers must not be able to.
func sandbox(ctx context.Context, env *Env) []Result {
	const check = "docker sandbox"
	u := env.Settings.DockerSandboxURL
	if u == "" {
		return []Result{{Info, check, "MCPORTAL_DOCKER_SANDBOX_URL is not set: servers of type docker are off"}}
	}
	var out []Result
	cctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	version, err := dockerctl.New(u, env.HTTP).Ping(cctx)
	switch {
	case err != nil:
		out = append(out, Result{Fail, check, "the sandbox proxy does not work: " + err.Error()})
	case version != "":
		out = append(out, Result{OK, check, "the sandbox proxy answers (Docker API " + version + ")"})
	default:
		out = append(out, Result{OK, check, "the sandbox proxy answers"})
	}
	if path, ok := strings.CutPrefix(u, "unix://"); ok {
		return append(out, socketAccess(env, check, path))
	}
	return append(out, Result{Warn, check, "the sandbox proxy is reached over the network, and the stdio servers share MCPortal's network: a server could ask it for a privileged container. Use a unix socket (unix:///path) that only root can open, or run no stdio servers next to docker servers"})
}

// socketAccess says who can open the socket of the sandbox proxy.
func socketAccess(env *Env, check, path string) Result {
	fi, err := os.Stat(path)
	if err != nil {
		return Result{Warn, check, "cannot look at the socket: " + err.Error()}
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return Result{Warn, check, fmt.Sprintf("the socket has mode %04o: the stdio servers (another UID) may be able to open it; use 0600 owned by root", fi.Mode().Perm())}
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && env.Settings.ChildUID != nil && st.Uid == *env.Settings.ChildUID {
		return Result{Warn, check, "the socket is owned by the stdio servers' UID"}
	}
	return Result{OK, check, fmt.Sprintf("the socket has mode %04o: the stdio servers cannot open it", fi.Mode().Perm())}
}

func kernel(env *Env, proc procStatus) []Result {
	var out []Result
	if !proc.ok {
		out = append(out, Result{Warn, "kernel hardening", "cannot read /proc/self/status"})
	} else {
		if proc.seccomp == "2" {
			out = append(out, Result{OK, "seccomp", "a seccomp filter is active"})
		} else {
			out = append(out, Result{Warn, "seccomp", "no seccomp filter (the container runtime's default profile is off)"})
		}
		if proc.noNewPrivs == "1" {
			out = append(out, Result{OK, "no_new_privs", "set: setuid binaries cannot raise privileges"})
		} else {
			out = append(out, Result{Warn, "no_new_privs", "not set; run the container with security_opt no-new-privileges:true"})
		}
		caps := Result{OK, "capabilities", capList(proc.capEff)}
		if proc.has(capSysAdmin) {
			caps.Level = Warn
			caps.Detail += "; SYS_ADMIN looks like a privileged container: MCPortal needs only SETUID, SETGID and KILL"
		}
		out = append(out, caps)
	}
	lsm := Result{Info, "landlock", "unknown (no securityfs); MCPortal does not use Landlock in v1"}
	if b, err := os.ReadFile(filepath.Join(env.SysRoot, "kernel", "security", "lsm")); err == nil {
		list := strings.TrimSpace(string(b))
		state := "not available"
		if strings.Contains(","+list+",", ",landlock,") {
			state = "available"
		}
		lsm.Detail = fmt.Sprintf("%s (LSMs: %s); MCPortal does not use Landlock in v1", state, list)
	}
	out = append(out, lsm)
	if b, err := os.ReadFile(filepath.Join(env.ProcRoot, "self", "attr", "current")); err == nil {
		if label := strings.TrimRight(string(b), "\x00\n"); label != "" {
			out = append(out, Result{Info, "security profile", label})
		}
	}
	return out
}
