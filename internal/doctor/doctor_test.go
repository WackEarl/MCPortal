package doctor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/config"
)

// fakeProc writes a /proc/self/status with the given capability mask.
func fakeProc(t *testing.T, capEff string, nnp, seccomp string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "self", "attr"), 0o700); err != nil {
		t.Fatal(err)
	}
	status := "Name:\tmcportal\nCapEff:\t" + capEff + "\nNoNewPrivs:\t" + nnp + "\nSeccomp:\t" + seccomp + "\n"
	if err := os.WriteFile(filepath.Join(root, "self", "status"), []byte(status), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "self", "attr", "current"), []byte("docker-default (enforce)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func fakeSys(t *testing.T, lsm string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "kernel", "security"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "kernel", "security", "lsm"), []byte(lsm), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

// baseEnv is a healthy installation: root with SETUID, SETGID and KILL,
// children as another UID, a private data directory, all runtimes.
func baseEnv(t *testing.T) Env {
	t.Helper()
	data := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	return Env{
		Settings:     &config.Settings{DataDir: data, ChildUID: new(uint32(10001)), ChildGID: new(uint32(10001))},
		Getenv:       func(string) string { return "" },
		Euid:         os.Geteuid(),
		ProcRoot:     fakeProc(t, "00000000000000e0", "1", "2"), // KILL, SETGID, SETUID
		SysRoot:      fakeSys(t, "lockdown,capability,landlock,yama,apparmor\n"),
		DockerSocket: filepath.Join(t.TempDir(), "docker.sock"),
		LookPath:     func(name string) (string, error) { return "/usr/bin/" + name, nil },
		FindPython: func(_ context.Context, version string) (string, error) {
			return "/opt/uv-python/cpython-" + version + "/bin/python3", nil
		},
	}
}

// find returns the results of one check.
func find(rs []Result, check string) []Result {
	var out []Result
	for _, r := range rs {
		if r.Check == check {
			out = append(out, r)
		}
	}
	return out
}

func wantLevel(t *testing.T, rs []Result, check string, want Level, detail string) {
	t.Helper()
	got := find(rs, check)
	for _, r := range got {
		if r.Level == want && strings.Contains(r.Detail, detail) {
			return
		}
	}
	t.Errorf("%s: got %+v, want %s containing %q", check, got, want, detail)
}

func TestPublicURL(t *testing.T) {
	var env Env
	got := publicURL(&env)
	if len(got) != 1 || got[0].Level != Warn || !strings.Contains(got[0].Detail, "MCPORTAL_PUBLIC_URL is not set") {
		t.Errorf("publicURL(unset) = %+v, want a warning", got)
	}
	for u, want := range map[string]Level{
		"http://192.0.2.10:8080":        Warn, // plain http on another machine
		"https://mcportal.example.com":  OK,
		"http://mcportal.example.com":   Warn,
		"http://localhost:8080":         Warn,
		"http://LocalHost.:8080":        Warn,
		"http://mcportal.localhost":     Warn,
		"http://127.0.0.1:8080":         Warn,
		"http://127.1.2.3":              Warn,
		"http://[::1]:8080":             Warn,
		"http://0.0.0.0:8080":           Warn,
		"http://localhost.example.com/": Warn,
	} {
		env.Settings = &config.Settings{PublicURL: u}
		if got := publicURL(&env); len(got) != 1 || got[0].Level != want {
			t.Errorf("publicURL(%s) = %+v, want level %v", u, got, want)
		}
	}
}

func TestRedactURL(t *testing.T) {
	for in, want := range map[string]string{
		"":                                    "",
		"https://mcportal.example.com":        "https://mcportal.example.com",
		"https://mcportal.example.com/base":   "https://mcportal.example.com/base",
		"http://a:b@host":                     "http://***@host",
		"http://a:b@host:8080/base?x=1#f":     "http://***@host:8080/base?x=1#f",
		"http://a@b@host/p":                   "http://***@host/p",
		"http://user:pa ss@host":              "http://***@host",
		"no scheme a:b@host":                  "no scheme a:b@host",
		"https://host/?token=abc":             "https://host/?token=abc",   // R2: only user info is redacted, on purpose
		"http://u:pa/ss@host":                 "http://***@host",           // / in the password: url.Parse fails
		"http://u:pa?ss@host":                 "http://***@host",           // ? in the password
		"http://u:pa#ss@host":                 "http://***@host",           // # in the password
		"http://u:1/ss@host:8080/base":        "http://***@host:8080/base", // url.Parse succeeds: user u, port 1, path /ss@host
		"http://u:p@ss/word@host":             "http://***@host",           // @ and / in the password
		"https://host/path/with@sign":         "https://***@sign",          // errs on the side of hiding
		"https://host/?next=http://u:p@other": "https://***@other",
	} {
		if got := RedactURL(in); got != want {
			t.Errorf("RedactURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStripUserInfo(t *testing.T) {
	for in, want := range map[string]string{
		"":                                "",
		"https://portal.example":          "https://portal.example",
		"https://u:p@portal.example/base": "https://portal.example/base",
		"http://u:pa/ss@host":             "http://host",
		"http://u:pa?ss@host":             "http://host",
		"http://u:pa#ss@host":             "http://host",
		"http://u:1/ss@host:8080":         "http://host:8080",
	} {
		if got := StripUserInfo(in); got != want {
			t.Errorf("StripUserInfo(%q) = %q, want %q", in, got, want)
		}
	}
}

// Whatever the level, the report does not print a password that is part of
// MCPORTAL_PUBLIC_URL.
func TestPublicURLDoesNotPrintTheUserInfo(t *testing.T) {
	for _, u := range []string{
		"https://svcacct:s3cret@mcportal.example.com",
		"http://svcacct:s3cret@mcportal.example.com",
		"http://svcacct:s3cret@localhost:8080",
		// A password with an unencoded / ? # or @: the authority then ends
		// before the @, url.Parse fails (or sees a port), and the report must
		// still not print the password or the user name.
		"http://svcacct:s3/cret@mcportal.example.com",
		"http://svcacct:s3?cret@mcportal.example.com",
		"http://svcacct:s3#cret@mcportal.example.com",
		"http://svcacct:1/s3cret@mcportal.example.com",
		"http://svcacct:p@ss/s3cret@mcportal.example.com",
		"https://svcacct:s3/cret@mcportal.example.com",
		"http://svcacct:s3/cret@localhost:8080",
	} {
		env := Env{Settings: &config.Settings{PublicURL: u}}
		got := publicURL(&env)
		if len(got) != 1 || strings.Contains(got[0].Detail, "cret") || strings.Contains(got[0].Detail, "svcacct") || !strings.Contains(got[0].Detail, "***@") {
			t.Errorf("publicURL(%s) = %+v, want the user info replaced by ***@", u, got)
		}
	}
}

func TestHealthyInstallation(t *testing.T) {
	env := baseEnv(t)
	if env.Euid == int(*env.Settings.ChildUID) {
		t.Skip("the test user has the child UID")
	}
	rs := Run(t.Context(), env)
	if Failed(rs) {
		t.Fatalf("Failed() = true: %+v", rs)
	}
	wantLevel(t, rs, "child separation", OK, "run as 10001:10001")
	wantLevel(t, rs, "data directory", OK, "private")
	wantLevel(t, rs, "runtimes", OK, "node, npm, npx, uv, uvx, git")
	wantLevel(t, rs, "python 3.13", OK, "cpython-3.13")
	wantLevel(t, rs, "docker", Info, "not set")
	wantLevel(t, rs, "seccomp", OK, "active")
	wantLevel(t, rs, "no_new_privs", OK, "set")
	wantLevel(t, rs, "capabilities", OK, "KILL, SETGID, SETUID")
	wantLevel(t, rs, "landlock", Info, "available")
	wantLevel(t, rs, "security profile", Info, "docker-default")
}

func TestSeparationProblems(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Env)
		level  Level
		detail string
	}{
		{"root without child UID", func(e *Env) { e.Settings.ChildUID, e.Settings.ChildGID = nil, nil; e.Euid = 0 }, Fail, "run as root"},
		{"user without child UID", func(e *Env) { e.Settings.ChildUID, e.Settings.ChildGID = nil, nil; e.Euid = 1000 }, Warn, "own UID 1000"},
		{"child UID 0", func(e *Env) { e.Settings.ChildUID = new(uint32(0)) }, Fail, "would run as root"},
		{"child UID is MCPortal's", func(e *Env) { e.Euid = 10001 }, Fail, "no separation"},
		{"cap_drop ALL", func(e *Env) { e.ProcRoot = fakeProc(t, "0000000000000000", "1", "2") }, Fail, "SETUID, SETGID, KILL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := baseEnv(t)
			tt.mutate(&env)
			rs := Run(t.Context(), env)
			wantLevel(t, rs, "child separation", tt.level, tt.detail)
			// Only this check: the other checks depend on the test user.
			if got := Failed(find(rs, "child separation")); got != (tt.level == Fail) {
				t.Errorf("Failed() = %v", got)
			}
		})
	}
}

func TestPackagesDirectory(t *testing.T) {
	t.Run("not used yet", func(t *testing.T) {
		env := baseEnv(t)
		env.Settings.PackagesDir = filepath.Join(t.TempDir(), "nope")
		wantLevel(t, Run(t.Context(), env), "packages directory", Info, "does not exist yet")
	})
	t.Run("without a child UID", func(t *testing.T) {
		env := baseEnv(t)
		env.Settings.PackagesDir = t.TempDir()
		env.Settings.ChildUID, env.Settings.ChildGID = nil, nil
		rs := Run(t.Context(), env)
		wantLevel(t, rs, "packages directory", OK, " is readable")
		if got := find(rs, "packages directory"); len(got) != 1 || strings.Contains(got[0].Detail, "write") {
			t.Errorf("results = %+v, want nothing about writing", got)
		}
	})
	t.Run("readable, top directories not writable for the servers", func(t *testing.T) {
		env := baseEnv(t)
		env.Settings.PackagesDir = t.TempDir()
		if err := os.Chmod(env.Settings.PackagesDir, 0o755); err != nil {
			t.Fatal(err)
		}
		wantLevel(t, Run(t.Context(), env), "packages directory", OK, "cannot write to it or its top directories, the files of installed packages belong to their UID")
	})
	t.Run("writable for everyone", func(t *testing.T) {
		env := baseEnv(t)
		env.Settings.PackagesDir = t.TempDir()
		if err := os.Chmod(env.Settings.PackagesDir, 0o777); err != nil {
			t.Fatal(err)
		}
		rs := Run(t.Context(), env)
		wantLevel(t, rs, "packages directory", Warn, "writable for the servers")
		wantLevel(t, rs, "packages directory", Warn, "chmod 0755")
		wantLevel(t, rs, "packages directory", Warn, "nothing is installed or pruned, installed packages still start")
	})
	t.Run("owned by the servers", func(t *testing.T) {
		env := baseEnv(t)
		env.Settings.PackagesDir = t.TempDir()
		env.Settings.ChildUID = new(uint32(os.Geteuid())) // the test's own files belong to this UID
		wantLevel(t, Run(t.Context(), env), "packages directory", Warn, "writable for the servers")
	})
	t.Run("not readable for the servers", func(t *testing.T) {
		env := baseEnv(t)
		env.Settings.PackagesDir = t.TempDir()
		if err := os.Chmod(env.Settings.PackagesDir, 0o700); err != nil {
			t.Fatal(err)
		}
		wantLevel(t, Run(t.Context(), env), "packages directory", Warn, "not readable")
	})
	t.Run("a file", func(t *testing.T) {
		env := baseEnv(t)
		env.Settings.PackagesDir = filepath.Join(t.TempDir(), "f")
		if err := os.WriteFile(env.Settings.PackagesDir, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		wantLevel(t, Run(t.Context(), env), "packages directory", Fail, "not a directory")
	})
}

func TestDataDirectory(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		env := baseEnv(t)
		env.Settings.DataDir = filepath.Join(t.TempDir(), "nope")
		wantLevel(t, Run(t.Context(), env), "data directory", Warn, "does not exist yet")
	})
	t.Run("readable by others", func(t *testing.T) {
		env := baseEnv(t)
		if err := os.Chmod(env.Settings.DataDir, 0o755); err != nil {
			t.Fatal(err)
		}
		rs := Run(t.Context(), env)
		wantLevel(t, rs, "data directory", Fail, "mode 0755")
		if !Failed(rs) {
			t.Error("Failed() = false")
		}
	})
	t.Run("database readable by others", func(t *testing.T) {
		env := baseEnv(t)
		if err := os.WriteFile(filepath.Join(env.Settings.DataDir, "mcportal.db"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		wantLevel(t, Run(t.Context(), env), "data directory", Fail, "chmod 600")
	})
	t.Run("someone else's", func(t *testing.T) {
		env := baseEnv(t)
		env.Euid = os.Geteuid() + 1
		wantLevel(t, Run(t.Context(), env), "data directory", Fail, "not to MCPortal")
	})
}

func TestChildDirectories(t *testing.T) {
	env := baseEnv(t)
	mine := t.TempDir()
	shared := t.TempDir()
	if err := os.Chmod(shared, 0o1777); err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{"HOME": mine, "TMPDIR": shared, "UV_CACHE_DIR": filepath.Join(mine, "missing")}
	env.Getenv = func(k string) string { return vars[k] }
	rs := Run(t.Context(), env)
	wantLevel(t, rs, "child directories", Warn, "HOME="+mine+" is not writable for UID 10001")
	wantLevel(t, rs, "child directories", Warn, "UV_CACHE_DIR=")
	wantLevel(t, rs, "child directories", OK, "TMPDIR="+shared)

	// Owned by the child UID: writable.
	env.Settings.ChildUID = new(uint32(os.Geteuid()))
	env.Euid = 0
	wantLevel(t, Run(t.Context(), env), "child directories", OK, "HOME="+mine)
}

func TestMissingRuntimes(t *testing.T) {
	env := baseEnv(t)
	env.LookPath = func(name string) (string, error) {
		if name == "node" || name == "git" {
			return "/usr/bin/" + name, nil
		}
		return "", errors.New("not found")
	}
	rs := Run(t.Context(), env)
	wantLevel(t, rs, "runtimes", Warn, "not found: npm, npx, uv, uvx")
	if len(find(rs, "python 3.12")) != 0 {
		t.Error("python checked without uv")
	}
}

func TestPythonVersions(t *testing.T) {
	exit := exec.CommandContext(t.Context(), "sh", "-c", "exit 2").Run()
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		err    error
		level  Level
		detail string
	}{
		{"found", t.Context(), nil, OK, "/opt/uv-python/cpython-3.13/bin/python3"},
		{"not found", t.Context(), fmt.Errorf("uv: %w", exit), Warn, "not installed for uv: servers with --python 3.13 download it or fail"},
		{"not started", t.Context(), errors.New("operation not permitted"), Warn, "could not be checked: operation not permitted"},
		{"ended", ended, fmt.Errorf("uv: %w", exit), Warn, "could not be checked: context canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := baseEnv(t)
			found := env.FindPython
			env.FindPython = func(ctx context.Context, version string) (string, error) {
				if tc.err != nil {
					return "", tc.err
				}
				return found(ctx, version)
			}
			wantLevel(t, Run(tc.ctx, env), "python 3.13", tc.level, tc.detail)
		})
	}
}

// Without FindPython the uv in PATH runs, with the ids of the settings.
func TestPythonDefault(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "uv"), []byte("#!/bin/sh\necho /opt/x/python3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	env := baseEnv(t)
	env.FindPython = nil
	env.Settings.ChildUID, env.Settings.ChildGID = nil, nil
	wantLevel(t, Run(t.Context(), env), "python 3.12", OK, "/opt/x/python3")

	if os.Geteuid() == 0 {
		return // root can switch to any user
	}
	env = baseEnv(t)
	env.FindPython = nil
	wantLevel(t, Run(t.Context(), env), "python 3.12", Warn, "could not be checked")
}

func TestDocker(t *testing.T) {
	ping := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_ping" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("Api-Version", "1.51")
		_, _ = w.Write([]byte("OK"))
	}))
	defer ping.Close()

	env := baseEnv(t)
	env.Settings.DockerURL = ping.URL
	wantLevel(t, Run(t.Context(), env), "docker", OK, "Docker API 1.51")

	env.Settings.DockerURL = ping.URL + "/nope"
	wantLevel(t, Run(t.Context(), env), "docker", Fail, "403")

	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	env.Settings.DockerURL = closed.URL
	wantLevel(t, Run(t.Context(), env), "docker", Fail, "does not answer")

	if err := os.WriteFile(env.DockerSocket, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	wantLevel(t, Run(t.Context(), env), "docker", Warn, "is mounted")
}

func TestKernelHardening(t *testing.T) {
	env := baseEnv(t)
	env.ProcRoot = fakeProc(t, "000001ffffffffff", "0", "0")
	env.SysRoot = fakeSys(t, "capability,yama\n")
	rs := Run(t.Context(), env)
	wantLevel(t, rs, "seccomp", Warn, "no seccomp")
	wantLevel(t, rs, "no_new_privs", Warn, "no-new-privileges")
	wantLevel(t, rs, "capabilities", Warn, "privileged")
	wantLevel(t, rs, "landlock", Info, "not available")

	env.ProcRoot = t.TempDir()
	env.SysRoot = t.TempDir()
	rs = Run(t.Context(), env)
	wantLevel(t, rs, "kernel hardening", Warn, "cannot read")
	wantLevel(t, rs, "landlock", Info, "unknown")
	// Without /proc the capabilities are unknown; the separation check
	// does not fail on that.
	wantLevel(t, rs, "child separation", OK, "10001")
}

func TestDockerSandbox(t *testing.T) {
	env := baseEnv(t)
	wantLevel(t, Run(t.Context(), env), "docker sandbox", Info, "not set")

	ping := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_ping" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("Api-Version", "1.51")
		_, _ = w.Write([]byte("OK"))
	}))
	defer ping.Close()

	// Over the network it works, but the stdio servers can reach it too.
	env.Settings.DockerSandboxURL = ping.URL
	rs := Run(t.Context(), env)
	wantLevel(t, rs, "docker sandbox", OK, "Docker API 1.51")
	wantLevel(t, rs, "docker sandbox", Warn, "stdio servers share MCPortal's network")

	env.Settings.DockerSandboxURL = ping.URL + "/nope"
	wantLevel(t, Run(t.Context(), env), "docker sandbox", Fail, "403")

	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	env.Settings.DockerSandboxURL = closed.URL
	wantLevel(t, Run(t.Context(), env), "docker sandbox", Fail, "does not work")
}

func TestDockerSandboxUnixSocket(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sandbox.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Skipf("no unix sockets here: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Api-Version", "1.51")
		_, _ = w.Write([]byte("OK"))
	}), ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	env := baseEnv(t)
	env.Settings.DockerSandboxURL = "unix://" + path
	for mode, want := range map[os.FileMode]struct {
		level  Level
		detail string
	}{
		0o600: {OK, "cannot open it"},
		0o660: {Warn, "mode 0660"},
		0o666: {Warn, "mode 0666"},
	} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		rs := Run(t.Context(), env)
		wantLevel(t, rs, "docker sandbox", OK, "Docker API 1.51")
		wantLevel(t, rs, "docker sandbox", want.level, want.detail)
		for _, r := range find(rs, "docker sandbox") {
			if strings.Contains(r.Detail, "share MCPortal's network") {
				t.Errorf("mode %04o: warning about the network for a unix socket: %+v", mode, r)
			}
		}
	}
}

func TestConfigFileCheck(t *testing.T) {
	env := baseEnv(t)
	if rs := Run(t.Context(), env); len(find(rs, "config file")) != 0 {
		t.Errorf("a missing config path was reported: %+v", find(rs, "config file"))
	}
	path := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	env.Settings.ConfigPath = path
	if rs := Run(t.Context(), env); Failed(rs) {
		t.Fatalf("Failed() = true: %+v", rs)
	} else {
		wantLevel(t, rs, "config file", OK, "cannot be read or changed by the servers")
	}
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	rs := Run(t.Context(), env)
	wantLevel(t, rs, "config file", Warn, "readable by every user (mode 0444)")
	wantLevel(t, rs, "config file", Warn, "chown root:root and chmod 600")
	if Failed(rs) {
		t.Errorf("a readable config file must be a warning, not a failure: %+v", rs)
	}
}
