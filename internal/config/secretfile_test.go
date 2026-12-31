package config

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// leakValue is the content of the secret files of the tests that look for a
// leak. It must not appear in any error, warning, state or log text.
const leakValue = "VALUE-9f2c1d7e-must-never-leak"

// secretTestDirs makes <root>/secrets (the secrets directory), a sibling
// <root>/secrets-evil (shares the prefix) and <root>/outside.
func secretTestDirs(t *testing.T) (dir, evil, outside string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir, evil, outside = filepath.Join(root, "secrets"), filepath.Join(root, "secrets-evil"), filepath.Join(root, "outside")
	for _, d := range []string{dir, evil, outside} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return dir, evil, outside
}

func putSecret(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func parseSecrets(t *testing.T, dir, js string, vars map[string]string) *Config {
	t.Helper()
	cfg, err := Parse([]byte(js), env(vars), WithSecretsDir(dir))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	return cfg
}

func jsonStr(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// envJSON is a config with one stdio server s whose env K is the reference.
func envJSON(ref string) string {
	return `{"mcpServers": {"s": {"command": "x", "env": {"K": ` + jsonStr(ref) + `}}}}`
}

// refError parses a config whose server s has env K = ${file:path} and
// returns the error of that server.
func refError(t *testing.T, dir, path string) string {
	t.Helper()
	cfg := parseSecrets(t, dir, envJSON("${file:"+path+"}"), nil)
	return cfg.Servers["s"].Error
}

func TestFileRefValues(t *testing.T) {
	dir, _, _ := secretTestDirs(t)
	tok := putSecret(t, dir, "token", "tok-123\n")
	crlf := putSecret(t, dir, "crlf", "crlf-value\r\n\r\n")
	multi := putSecret(t, dir, "multi", "line1\nline2\n")
	spaced := putSecret(t, dir, "spaced", " keep spaces \n")
	nested := putSecret(t, dir, "nested", "${TOKEN} and ${file:"+tok+"}\n")
	js := fmt.Sprintf(`{"mcpServers": {
		"s": {"command": "x", "env": {"A": "${file:%[1]s}", "B": "${file:%[2]s}", "C": "${file:%[3]s}", "D": "${file:%[4]s}",
			"E": "pre-${file:%[1]s}-post", "F": "${file:%[5]s}", "G": "$${file:%[1]s}"}},
		"h": {"url": "https://h.example/mcp", "headers": {"Authorization": "Bearer ${file:%[1]s}"}}}}`, tok, crlf, multi, spaced, nested)
	cfg := parseSecrets(t, dir, js, nil)
	for name, s := range cfg.Servers {
		if s.Error != "" {
			t.Fatalf("server %s: %s", name, s.Error)
		}
	}
	want := map[string]string{
		"A": "tok-123",
		"B": "crlf-value",
		"C": "line1\nline2",
		"D": " keep spaces ",
		"E": "pre-tok-123-post",
		// The value is inserted once, nothing in it is expanded again.
		"F": "${TOKEN} and ${file:" + tok + "}",
		// The escape stays an escape.
		"G": "${file:" + tok + "}",
	}
	for k, w := range want {
		if got := cfg.Servers["s"].Env[k]; got != w {
			t.Errorf("env %s = %q, want %q", k, got, w)
		}
	}
	if got := cfg.Servers["h"].Headers["Authorization"]; got != "Bearer tok-123" {
		t.Errorf("header = %q, want %q", got, "Bearer tok-123")
	}
}

func TestFileRefInEventReceivers(t *testing.T) {
	dir, _, _ := secretTestDirs(t)
	sig := putSecret(t, dir, "events_secret", "0123456789abcdef-signing\n")
	key := putSecret(t, dir, "hook_key", "hook-key-value\r\n")
	js := fmt.Sprintf(`{"mcpServers": {"a": {"command": "x"}}, "events": {"ops": {"url": "https://hooks.example/x",
		"secret": "${file:%s}", "headers": {"Authorization": "Bearer ${file:%s}"}}}}`, sig, key)
	cfg := parseSecrets(t, dir, js, nil)
	if len(cfg.Events) != 1 {
		t.Fatalf("receivers = %d (warnings %v), want 1", len(cfg.Events), cfg.Warnings)
	}
	if r := cfg.Events[0]; r.Secret != "0123456789abcdef-signing" || r.Headers["Authorization"] != "Bearer hook-key-value" {
		t.Errorf("receiver = secret %q, headers %v", r.Secret, r.Headers)
	}

	// The url is not a place for a file.
	js = fmt.Sprintf(`{"mcpServers": {"a": {"command": "x"}}, "events": {"ops": {"url": "https://hooks.example/${file:%s}", "secret": "0123456789abcdef-signing"}}}`, key)
	cfg = parseSecrets(t, dir, js, nil)
	if len(cfg.Events) != 0 || !slices.ContainsFunc(cfg.Warnings, func(w string) bool {
		return strings.Contains(w, "events.ops") && strings.Contains(w, `"url"`) && strings.Contains(w, "not allowed") && strings.Contains(w, "it is off")
	}) {
		t.Errorf("url with a file reference: receivers %d, warnings %v; want the receiver off and a warning", len(cfg.Events), cfg.Warnings)
	}
	if len(cfg.SecretFiles) != 0 {
		t.Errorf("the file of a url was read: %v", cfg.SecretFiles)
	}
}

// A file never reaches the command line: command, args and url show in the
// process list and in logs.
func TestFileRefNotAllowedInCommandArgsURL(t *testing.T) {
	dir, _, _ := secretTestDirs(t)
	tok := putSecret(t, dir, "token", leakValue+"\n")
	for _, tc := range []struct{ field, server string }{
		{"command", `{"command": "${file:P}"}`},
		{"args", `{"command": "x", "args": ["--token=${file:P}"]}`},
		{"url", `{"url": "https://h.example/${file:P}"}`},
	} {
		t.Run(tc.field, func(t *testing.T) {
			cfg := parseSecrets(t, dir, `{"mcpServers": {"s": `+strings.ReplaceAll(tc.server, "P", tok)+`}}`, nil)
			msg := cfg.Servers["s"].Error
			if !strings.HasPrefix(msg, tc.field+": ") || !strings.Contains(msg, "not allowed") {
				t.Errorf("Error = %q, want %q: ... not allowed", msg, tc.field)
			}
			if strings.Contains(msg, leakValue) {
				t.Errorf("Error contains the value: %q", msg)
			}
			if len(cfg.SecretFiles) != 0 {
				t.Errorf("the file was read: %v", cfg.SecretFiles)
			}
		})
	}
	// expand itself does not read files either.
	if _, err := expand("${file:"+tok+"}", env(nil), nil); err == nil || strings.Contains(err.Error(), leakValue) {
		t.Errorf("expand(file reference) error = %v, want an error", err)
	}
}

func TestFileRefTakesNoDefault(t *testing.T) {
	dir, _, _ := secretTestDirs(t)
	tok := putSecret(t, dir, "token", "v\n")
	msg := refError(t, dir, tok+":-fallback")
	if !strings.Contains(msg, "no default") {
		t.Errorf("Error = %q, want a refusal of the default", msg)
	}
	// A missing file with a default is an error as well, not the default.
	if msg := refError(t, dir, filepath.Join(dir, "missing")+":-fallback"); !strings.Contains(msg, "no default") {
		t.Errorf("Error = %q, want a refusal of the default", msg)
	}
}

func TestFileRefPathRules(t *testing.T) {
	dir, evil, outside := secretTestDirs(t)
	putSecret(t, dir, "token", "ok\n")
	putSecret(t, evil, "token", leakValue)
	putSecret(t, outside, "token", leakValue)
	typedSecret := "sk-live-" + leakValue
	for _, tc := range []struct {
		name, path, want string
		echo             bool // the path is named in the error
	}{
		{"relative", "secrets/token", "absolute", false},
		{"empty", "", "absolute", false},
		{"dot dot", dir + "/../outside/token", "clean", false},
		{"dot dot inside", dir + "/x/../token", "clean", false},
		{"double slash", dir + "//token", "clean", false},
		{"dot", dir + "/./token", "clean", false},
		{"trailing slash", dir + "/token/", "clean", false},
		{"sibling with the same prefix", evil + "/token", "below the secrets directory", true},
		{"the directory itself", dir, "below the secrets directory", true},
		{"outside", outside + "/token", "below the secrets directory", true},
		{"system file", "/etc/passwd", "below the secrets directory", true},
		{"space", dir + "/to ken", "letters, digits", false},
		{"NUL", dir + "/to\x00ken", "letters, digits", false},
		{"line break", dir + "/to\nken", "letters, digits", false},
		{"non-ASCII", dir + "/töken", "letters, digits", false},
		{"too long", dir + "/" + strings.Repeat("a", 1100), "letters, digits", false},
		{"a secret typed instead of a path", typedSecret, "absolute", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := refError(t, dir, tc.path)
			if !strings.Contains(msg, tc.want) {
				t.Fatalf("Error = %q, want it to contain %q", msg, tc.want)
			}
			if strings.Contains(msg, leakValue) {
				t.Errorf("Error contains a value: %q", msg)
			}
			if got := tc.path != "" && strings.Contains(msg, tc.path); got != tc.echo {
				t.Errorf("Error = %q: path echoed = %v, want %v", msg, got, tc.echo)
			}
		})
	}
	// Without the setting the directory is /secrets.
	cfg, err := Parse([]byte(envJSON("${file:"+dir+"/token}")), env(nil))
	if err != nil || !strings.Contains(cfg.Servers["s"].Error, "below the secrets directory /secrets") {
		t.Errorf("default directory: %v, %v", cfg.Servers["s"].Error, err)
	}
}

func TestFileRefSymlinks(t *testing.T) {
	dir, _, outside := secretTestDirs(t)
	outFile := putSecret(t, outside, "token", leakValue+"\n")
	putSecret(t, dir, "real", "inside\n")
	putSecret(t, dir, "..2026_12_16/token", "k8s-style\n")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Symlink(outFile, filepath.Join(dir, "abs-out")))
	must(os.Symlink("../outside/token", filepath.Join(dir, "rel-out")))
	must(os.Symlink(outside, filepath.Join(dir, "dir-out")))
	must(os.Symlink("abs-out", filepath.Join(dir, "chain-out")))
	must(os.Symlink("real", filepath.Join(dir, "link-in")))
	must(os.Symlink(filepath.Join(dir, "real"), filepath.Join(dir, "abs-in")))
	must(os.Symlink("..2026_12_16", filepath.Join(dir, "..data")))
	must(os.Symlink("..data/token", filepath.Join(dir, "api-token")))
	must(os.Symlink("nowhere", filepath.Join(dir, "dangling")))

	const leaves = "outside the secrets directory (a symbolic link leaves it)"
	for _, tc := range []struct{ name, path, want string }{
		{"absolute link out", "abs-out", leaves},
		{"relative link out", "rel-out", leaves},
		{"directory link out", "dir-out/token", leaves},
		{"chain out", "chain-out", leaves},
		{"dangling", "dangling", "does not exist"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := refError(t, dir, filepath.Join(dir, tc.path))
			if !strings.Contains(msg, tc.want) {
				t.Errorf("Error = %q, want it to contain %q", msg, tc.want)
			}
			if strings.Contains(msg, leakValue) || strings.Contains(msg, outside) {
				t.Errorf("Error names the content or the target: %q", msg)
			}
		})
	}
	// Links that stay inside, as a mounted secret volume has them.
	for path, want := range map[string]string{"link-in": "inside", "abs-in": "inside", "api-token": "k8s-style"} {
		cfg := parseSecrets(t, dir, envJSON("${file:"+filepath.Join(dir, path)+"}"), nil)
		if s := cfg.Servers["s"]; s.Error != "" || s.Env["K"] != want {
			t.Errorf("%s: Error = %q, value = %q, want %q", path, s.Error, s.Env["K"], want)
		}
	}
	// The secrets directory may itself be a link (a mount point).
	link := filepath.Join(filepath.Dir(dir), "secrets-link")
	must(os.Symlink(dir, link))
	cfg, err := Parse([]byte(envJSON("${file:"+link+"/real}")), env(nil), WithSecretsDir(link))
	if err != nil || cfg.Servers["s"].Error != "" || cfg.Servers["s"].Env["K"] != "inside" {
		t.Errorf("linked directory: %v, %q, %v", cfg.Servers["s"].Error, cfg.Servers["s"].Env["K"], err)
	}
}

// The check of the links and the opening are two steps. A link that is put in
// between must not take the file out of the directory: the opening refuses it.
func TestFileOpenCannotBeRedirected(t *testing.T) {
	dir, _, outside := secretTestDirs(t)
	outFile := putSecret(t, outside, "token", leakValue)
	p := putSecret(t, dir, "swap", "safe")
	o := &secretOptions{dir: dir}
	swapped := 0
	o.afterResolve = func() {
		swapped++
		if err := os.Remove(p); err != nil {
			t.Error(err)
		}
		if err := os.Symlink(outFile, p); err != nil {
			t.Error(err)
		}
	}
	res := readSecret(o, p)
	if swapped != 1 {
		t.Fatalf("hook ran %d times, want 1", swapped)
	}
	if res.err == nil || res.err.kind != failOutside || !strings.Contains(res.err.Error(), "was changed while the file was opened") {
		t.Fatalf("readSecret() = value %q, error %v; want a refusal because of the changed link", res.value, res.err)
	}
	if res.value != "" || strings.Contains(res.err.Error(), leakValue) {
		t.Errorf("the content of the file outside came back: %q, %v", res.value, res.err)
	}
}

func TestFileKinds(t *testing.T) {
	dir, _, _ := secretTestDirs(t)
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, path string }{{"directory", filepath.Join(dir, "sub")}, {"fifo", fifo}} {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan *FileSecretError, 1)
			go func() { done <- readSecret(&secretOptions{dir: dir}, tc.path).err }()
			select {
			case err := <-done:
				if err == nil || err.kind != failNotRegular || !strings.Contains(err.Error(), "not a regular file") {
					t.Errorf("readSecret() error = %v, want not a regular file", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("reading a FIFO blocks")
			}
		})
	}
}

func TestFileContentRules(t *testing.T) {
	dir, _, _ := secretTestDirs(t)
	for _, tc := range []struct {
		name, content, want string // want: "" for a usable file, else a part of the error
		value               string
	}{
		{"exactly the limit", strings.Repeat("a", MaxSecretFileBytes), "", strings.Repeat("a", MaxSecretFileBytes)},
		{"one byte over", strings.Repeat("a", MaxSecretFileBytes+1), "larger than 64 KiB", ""},
		{"limit plus the line break", strings.Repeat("a", MaxSecretFileBytes) + "\n", "larger than 64 KiB", ""},
		{"far over", strings.Repeat("a", 1<<20), "larger than 64 KiB", ""},
		{"empty", "", "is empty", ""},
		{"only a line break", "\n", "is empty", ""},
		{"only CR LF", "\r\n\r\n", "is empty", ""},
		{"NUL", "ab\x00cd\n", "NUL byte", ""},
		{"NUL at the end", "abcd\x00", "NUL byte", ""},
		{"only trailing line breaks are cut", "\n\nab \t\r\n\n", "", "\n\nab \t"},
		{"a lone CR at the end", "ab\r", "", "ab"},
		{"a CR inside", "a\rb\n", "", "a\rb"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := putSecret(t, dir, "f", tc.content)
			res := readSecret(&secretOptions{dir: dir}, p)
			if tc.want == "" {
				if res.err != nil || res.value != tc.value {
					t.Fatalf("readSecret() = %d bytes, error %v; want %d bytes", len(res.value), res.err, len(tc.value))
				}
				return
			}
			if res.err == nil || !strings.Contains(res.err.Error(), tc.want) || res.value != "" {
				t.Fatalf("readSecret() = %d bytes, error %v; want an error with %q", len(res.value), res.err, tc.want)
			}
		})
	}
}

func TestFileMissingAndDenied(t *testing.T) {
	dir, _, _ := secretTestDirs(t)
	if msg := refError(t, dir, filepath.Join(dir, "missing")); !strings.Contains(msg, "does not exist") || !strings.Contains(msg, filepath.Join(dir, "missing")) {
		t.Errorf("missing file: Error = %q", msg)
	}
	if msg := refError(t, dir, filepath.Join(dir, "missing-dir", "x")); !strings.Contains(msg, "does not exist") {
		t.Errorf("missing directory: Error = %q", msg)
	}
	gone := filepath.Join(filepath.Dir(dir), "gone")
	cfg, err := Parse([]byte(envJSON("${file:"+gone+"/x}")), env(nil), WithSecretsDir(gone))
	if err != nil || !strings.Contains(cfg.Servers["s"].Error, "secrets directory "+gone+" cannot be read") {
		t.Errorf("missing secrets directory: %v, %v", cfg.Servers["s"].Error, err)
	}
	if os.Geteuid() == 0 {
		t.Log("running as root: the permission check of the file is not tried")
		return
	}
	p := putSecret(t, dir, "locked", leakValue)
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	if msg := refError(t, dir, p); !strings.Contains(msg, "may not read") || strings.Contains(msg, leakValue) {
		t.Errorf("unreadable file: Error = %q", msg)
	}
}

// One file that cannot be used puts one server out of service (or switches
// one receiver off), nothing else.
func TestFileFailureIsLocal(t *testing.T) {
	dir, _, _ := secretTestDirs(t)
	good := putSecret(t, dir, "good", "good-value-0123456789\n")
	bad := filepath.Join(dir, "missing")
	js := fmt.Sprintf(`{"mcpServers": {
		"a": {"command": "x", "env": {"K": "${file:%[2]s}"}},
		"b": {"command": "x", "env": {"K": "${file:%[1]s}"}},
		"c": {"url": "https://c.example/mcp", "headers": {"Authorization": "${file:%[2]s}"}}},
		"events": {"r1": {"url": "https://h.example/1", "secret": "${file:%[2]s}"},
		"r2": {"url": "https://h.example/2", "secret": "${file:%[1]s}"},
		"r3": {"url": "https://h.example/3", "secret": "0123456789abcdef-x", "headers": {"Authorization": "${file:%[2]s}"}}}}`, good, bad)
	cfg := parseSecrets(t, dir, js, nil)
	for name, wantErr := range map[string]bool{"a": true, "b": false, "c": true} {
		if got := cfg.Servers[name].Error != ""; got != wantErr {
			t.Errorf("server %s: Error = %q, want an error: %v", name, cfg.Servers[name].Error, wantErr)
		}
	}
	var names []string
	for _, r := range cfg.Events {
		names = append(names, r.Name)
	}
	if !slices.Equal(names, []string{"r2"}) {
		t.Errorf("receivers = %v, want only r2", names)
	}
	for _, name := range []string{"events.r1", "events.r3"} {
		if !slices.ContainsFunc(cfg.Warnings, func(w string) bool {
			return strings.HasPrefix(w, name+": ") && strings.Contains(w, "does not exist") && strings.HasSuffix(w, "it is off")
		}) {
			t.Errorf("no warning for %s in %v", name, cfg.Warnings)
		}
	}
	// The files that failed are tracked too: one that shows up later is noticed.
	if got := filesOf(cfg); !slices.Equal(got, []string{bad + ":missing", good + ":ok"}) && !slices.Equal(got, []string{good + ":ok", bad + ":missing"}) {
		t.Errorf("SecretFiles = %v", got)
	}
}

// filesOf is "path:state" per tracked file, sorted by path.
func filesOf(cfg *Config) []string {
	var out []string
	for _, f := range cfg.SecretFiles {
		state := "ok"
		if f.Failure == failNotFound {
			state = "missing"
		} else if f.Failure != "" {
			state = f.Failure
		}
		out = append(out, f.Path+":"+state)
	}
	slices.Sort(out)
	return out
}

func TestSecretFilesRecord(t *testing.T) {
	dir, _, _ := secretTestDirs(t)
	a := putSecret(t, dir, "a", leakValue+"\r\n")
	b := putSecret(t, dir, "b", "other")
	js := fmt.Sprintf(`{"mcpServers": {"s": {"command": "x", "env": {"B": "${file:%[2]s}", "A1": "${file:%[1]s}", "A2": "${file:%[1]s}"}}}}`, a, b)
	cfg := parseSecrets(t, dir, js, nil)
	if len(cfg.SecretFiles) != 2 || cfg.SecretFiles[0].Path != a || cfg.SecretFiles[1].Path != b {
		t.Fatalf("SecretFiles = %+v, want a and b once, sorted", cfg.SecretFiles)
	}
	// The hash is that of the value (without the line break), and the state
	// holds nothing else of the content.
	if want := sha256.Sum256([]byte(leakValue)); cfg.SecretFiles[0].Sum != want || cfg.SecretFiles[0].Failure != "" {
		t.Errorf("SecretFiles[0] = %+v, want the hash of the value", cfg.SecretFiles[0])
	}
	if s := fmt.Sprintf("%v %+v %#v", cfg.SecretFiles, cfg.SecretFiles, cfg.SecretFiles); strings.Contains(s, leakValue) {
		t.Errorf("the state shows the value: %s", s)
	}
	// A path that is no path below the directory is not tracked: only a
	// change of the config can fix it.
	cfg = parseSecrets(t, dir, envJSON("${file:/not/below}"), nil)
	if len(cfg.SecretFiles) != 0 {
		t.Errorf("SecretFiles = %+v, want none", cfg.SecretFiles)
	}
}

// Two references to one file in one parse see one read, so one value.
func TestFileIsReadOncePerParse(t *testing.T) {
	dir, _, _ := secretTestDirs(t)
	p := putSecret(t, dir, "token", "first")
	reads := 0
	o := &secretOptions{dir: dir, afterResolve: func() {
		reads++
		putSecret(t, dir, "token", fmt.Sprintf("changed-%d", reads))
	}}
	rs := &resolver{lookup: env(nil), files: newSecretReader(o)}
	got, err := rs.expand("${file:"+p+"}-${file:"+p+"}", true)
	if err != nil || got != "changed-1-changed-1" || reads != 1 {
		// The hook rewrites the file before the first read, and a second read
		// would see changed-2.
		t.Errorf("expand = %q, %v after %d reads; want changed-1-changed-1 after 1 read", got, err, reads)
	}
}

func TestFilePermissionWarnings(t *testing.T) {
	child := func(id uint32) *uint32 { return &id }
	for _, tc := range []struct {
		name         string
		mode         os.FileMode
		owner, group uint32
		uid, gid     *uint32
		want         string // part of the warning, "" for none
	}{
		{name: "root 0600", mode: 0o600, uid: child(10001), gid: child(10001)},
		{name: "root 0400", mode: 0o400, uid: child(10001), gid: child(10001)},
		{name: "root 0600 without child ids", mode: 0o600},
		{name: "another group", mode: 0o640, group: 20, uid: child(10001), gid: child(10001)},
		{name: "world readable", mode: 0o644, uid: child(10001), gid: child(10001), want: "readable by every user (mode 0644)"},
		{name: "container secret 0444", mode: 0o444, want: "readable by every user (mode 0444)"},
		{name: "world writable", mode: 0o666, want: "writable by every user"},
		{name: "owned by the servers' UID", mode: 0o600, owner: 10001, uid: child(10001), gid: child(10001), want: "servers' UID 10001 and is writable"},
		{name: "read-only for the servers' UID", mode: 0o400, owner: 10001, uid: child(10001), gid: child(10001), want: "belongs to the servers' UID 10001 (mode 0400)"},
		{name: "readable by the servers' GID", mode: 0o640, group: 10001, uid: child(10001), gid: child(10001), want: "readable by the servers' GID 10001"},
		{name: "writable by the servers' GID", mode: 0o660, group: 10001, uid: child(10001), gid: child(10001), want: "writable by the servers' GID 10001"},
		{name: "same group but no child ids", mode: 0o640, group: 10001},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := secretPermissionWarning("/secrets/token", tc.mode, tc.owner, tc.group, tc.uid, tc.gid)
			if tc.want == "" {
				if got != "" {
					t.Errorf("warning = %q, want none", got)
				}
				return
			}
			if !strings.Contains(got, tc.want) || !strings.HasPrefix(got, "secret file /secrets/token ") || !strings.Contains(got, "chown root:root and chmod 600") {
				t.Errorf("warning = %q, want it to contain %q, the path and the fix", got, tc.want)
			}
		})
	}

	// On a real file, through Parse: the warning is in cfg.Warnings once per
	// file, however often it is used, and never has content.
	dir, _, _ := secretTestDirs(t)
	p := putSecret(t, dir, "open", leakValue)
	private := putSecret(t, dir, "private", leakValue)
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	js := fmt.Sprintf(`{"mcpServers": {"s": {"command": "x", "env": {"A": "${file:%[1]s}", "B": "${file:%[1]s}", "C": "${file:%[2]s}"}}}}`, p, private)
	cfg := parseSecrets(t, dir, js, nil)
	var got []string
	for _, w := range cfg.Warnings {
		if strings.HasPrefix(w, "secret file ") {
			got = append(got, w)
		}
	}
	if len(got) != 1 || !strings.Contains(got[0], p) || !strings.Contains(got[0], "mode 0644") || strings.Contains(got[0], leakValue) {
		t.Errorf("warnings = %q, want one for %s", got, p)
	}
	if cfg.Servers["s"].Error != "" {
		t.Errorf("a permission warning must not stop the server: %s", cfg.Servers["s"].Error)
	}
}

// A header with a line break cannot be sent; it is a config error, which
// names the header and not the value.
func TestServerHeaderWithControlCharacter(t *testing.T) {
	dir, _, _ := secretTestDirs(t)
	p := putSecret(t, dir, "two-lines", "first\n"+leakValue+"\n")
	js := fmt.Sprintf(`{"mcpServers": {"h": {"url": "https://h.example/mcp", "headers": {"X-Key": "${file:%s}", "X-Ok": "fine"}}}}`, p)
	cfg := parseSecrets(t, dir, js, nil)
	msg := cfg.Servers["h"].Error
	if !strings.HasPrefix(msg, "headers.X-Key: ") || !strings.Contains(msg, "control character") || strings.Contains(msg, leakValue) {
		t.Errorf("Error = %q", msg)
	}
	// The same for a variable.
	cfg = parseSecrets(t, dir, `{"mcpServers": {"h": {"url": "https://h.example/mcp", "headers": {"X-Key": "${KEY}"}}}}`, map[string]string{"KEY": "a\r\nX-Evil: " + leakValue})
	if msg := cfg.Servers["h"].Error; !strings.HasPrefix(msg, "headers.X-Key: ") || strings.Contains(msg, leakValue) {
		t.Errorf("Error = %q", msg)
	}
	// DEL is a control character as well, from a variable, a literal and a file.
	del := putSecret(t, dir, "del", "a\x7fb")
	for name, js := range map[string]string{
		"variable": `{"mcpServers": {"h": {"url": "https://h.example/mcp", "headers": {"X-Key": "${KEY}"}}}}`,
		"literal":  `{"mcpServers": {"h": {"url": "https://h.example/mcp", "headers": {"X-Key": "a\u007fb"}}}}`,
		"file":     fmt.Sprintf(`{"mcpServers": {"h": {"url": "https://h.example/mcp", "headers": {"X-Key": "${file:%s}"}}}}`, del),
	} {
		cfg = parseSecrets(t, dir, js, map[string]string{"KEY": "a\x7fb"})
		if msg := cfg.Servers["h"].Error; !strings.HasPrefix(msg, "headers.X-Key: ") || strings.Contains(msg, "a\x7fb") {
			t.Errorf("DEL from a %s: Error = %q, want a refusal that names the header", name, msg)
		}
	}
	// A tab is a legal character of a header value.
	cfg = parseSecrets(t, dir, `{"mcpServers": {"h": {"url": "https://h.example/mcp", "headers": {"X-Key": "a\tb"}}}}`, nil)
	if cfg.Servers["h"].Error != "" {
		t.Errorf("Error = %q for a tab", cfg.Servers["h"].Error)
	}
}

// A secret file saved by an editor can start with a byte order mark or have
// spaces at its edges. The header would be sent and refused by the server
// with a 401 and no hint, so the config says so, as it does for the headers of
// an event receiver, and never with the value in the text. A header that is
// written out in mcp.json keeps working with spaces at its edges.
func TestServerHeaderFromFileWithBOMOrEdgeSpace(t *testing.T) {
	dir, _, _ := secretTestDirs(t)
	header := func(tmpl string) string {
		return fmt.Sprintf(`{"mcpServers": {"h": {"url": "https://h.example/mcp", "headers": {"Authorization": %q}}}}`, tmpl)
	}
	for name, content := range map[string]string{
		"bom":            "\ufeff" + leakValue,
		"leading space":  " " + leakValue,
		"trailing tab":   leakValue + "\t",
		"trailing space": leakValue + " \n",
	} {
		p := putSecret(t, dir, strings.ReplaceAll(name, " ", "-"), content)
		for _, tmpl := range []string{"${file:" + p + "}", "Bearer ${file:" + p + "}"} {
			msg := parseSecrets(t, dir, header(tmpl), nil).Servers["h"].Error
			// "Bearer " + a value with a space at its start has a space inside,
			// not at the edge: only the byte order mark counts there.
			inside := strings.HasPrefix(tmpl, "Bearer") && name != "bom" && name != "trailing tab" && name != "trailing space"
			if inside {
				continue
			}
			if !strings.HasPrefix(msg, "headers.Authorization: ") || strings.Contains(msg, leakValue) {
				t.Errorf("%s in %q: Error = %q, want a refusal that names the header and not the value", name, tmpl, msg)
			}
		}
	}
	// A clean value, with or without a prefix, and a literal with edge spaces.
	good := putSecret(t, dir, "good-header", leakValue+"\n")
	for _, tmpl := range []string{"${file:" + good + "}", "Bearer ${file:" + good + "}", " padded literal "} {
		if msg := parseSecrets(t, dir, header(tmpl), nil).Servers["h"].Error; msg != "" {
			t.Errorf("%q: Error = %q, want it accepted", tmpl, msg)
		}
	}
}

// The content of a secret file is in no error, warning, state or diff, however
// the file is wrong.
func TestFileValuesNeverLeak(t *testing.T) {
	dir, _, outside := secretTestDirs(t)
	file := func(name, content string) string { return putSecret(t, dir, name, content) }
	good := file("good", leakValue+"\n")
	open644 := file("open", leakValue)
	if err := os.Chmod(open644, 0o644); err != nil {
		t.Fatal(err)
	}
	twoLines := file("two-lines", "a\n"+leakValue)
	withNUL := file("nul", leakValue+"\x00")
	big := file("big", leakValue+strings.Repeat("x", MaxSecretFileBytes))
	short := file("short", "SHRT-9f2c")
	ctl := file("ctl", leakValue+"\x01")
	long := file("long", strings.Repeat(leakValue, 200))
	padded := file("padded", " "+leakValue)
	out := putSecret(t, outside, "token", leakValue)
	if err := os.Symlink(out, filepath.Join(dir, "link-out")); err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"good":            envJSON("${file:" + good + "}"),
		"world readable":  envJSON("${file:" + open644 + "}"),
		"NUL":             envJSON("${file:" + withNUL + "}"),
		"too large":       envJSON("${file:" + big + "}"),
		"link out":        envJSON("${file:" + filepath.Join(dir, "link-out") + "}"),
		"not allowed":     `{"mcpServers": {"s": {"command": "x", "args": ["${file:` + good + `}"]}}}`,
		"default":         envJSON("${file:" + good + ":-d}"),
		"typed as a path": envJSON("${file:" + leakValue + "}"),
		"header lines":    `{"mcpServers": {"h": {"url": "https://h.example/m", "headers": {"K": "${file:` + twoLines + `}"}}}}`,
		"receiver short":  `{"mcpServers": {"a": {"command": "x"}}, "events": {"r": {"url": "https://h.example/1", "secret": "${file:` + short + `}"}}}`,
		"receiver ctl":    `{"mcpServers": {"a": {"command": "x"}}, "events": {"r": {"url": "https://h.example/1", "secret": "0123456789abcdef-x", "headers": {"K": "${file:` + ctl + `}"}}}}`,
		"receiver long":   `{"mcpServers": {"a": {"command": "x"}}, "events": {"r": {"url": "https://h.example/1", "secret": "0123456789abcdef-x", "headers": {"K": "${file:` + long + `}"}}}}`,
		"receiver pad":    `{"mcpServers": {"a": {"command": "x"}}, "events": {"r": {"url": "https://h.example/1", "secret": "0123456789abcdef-x", "headers": {"K": "${file:` + padded + `}"}}}}`,
		"receiver url":    `{"mcpServers": {"a": {"command": "x"}}, "events": {"r": {"url": "https://h.example/${file:` + good + `}", "secret": "0123456789abcdef-x"}}}`,
	}
	for name, js := range cases {
		cfg, err := Parse([]byte(js), env(nil), WithSecretsDir(dir), WithChildIDs(new(uint32), new(uint32)))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		surfaces := slices.Clone(cfg.Warnings)
		surfaces = append(surfaces, fmt.Sprintf("%v %+v", cfg.SecretFiles, cfg.SecretFiles))
		for _, s := range cfg.Servers {
			surfaces = append(surfaces, s.Error)
		}
		other, err := Parse([]byte(`{"mcpServers": {"s": {"command": "x"}, "h": {"command": "y"}}}`), env(nil))
		if err != nil {
			t.Fatal(err)
		}
		for _, ch := range Diff(other, cfg) {
			surfaces = append(surfaces, fmt.Sprintf("%+v", ch))
		}
		for _, s := range surfaces {
			if strings.Contains(s, leakValue) || strings.Contains(s, "SHRT-9f2c") {
				t.Errorf("%s: the value is in %q", name, s)
			}
		}
	}
}

// Parse is called from the watcher and from the commands at the same time
// as the files are replaced: the values it sees are whole ones.
func TestParseWhileTheFilesAreReplaced(t *testing.T) {
	dir, _, _ := secretTestDirs(t)
	p := filepath.Join(dir, "token")
	values := []string{"alpha-0123456789", "bravo-0123456789", "charlie-0123456789", "delta-0123456789"}
	putSecret(t, dir, "token", values[0]+"\n")
	stop := make(chan struct{})
	var writer sync.WaitGroup
	writer.Go(func() {
		tmp := filepath.Join(dir, "token.tmp")
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			// How a secret is replaced: written beside, renamed over.
			if err := os.WriteFile(tmp, []byte(values[i%len(values)]+"\n"), 0o600); err != nil {
				t.Error(err)
				return
			}
			if err := os.Rename(tmp, p); err != nil {
				t.Error(err)
				return
			}
		}
	})
	js := `{"mcpServers": {"s": {"command": "x", "env": {"K": "${file:` + p + `}"}}}}`
	var readers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			for range 300 {
				cfg, err := Parse([]byte(js), env(nil), WithSecretsDir(dir))
				if err != nil {
					t.Errorf("Parse() error = %v", err)
					return
				}
				s := cfg.Servers["s"]
				if s.Error != "" || !slices.Contains(values, s.Env["K"]) {
					t.Errorf("server: Error = %q, value = %q; want one of the written values", s.Error, s.Env["K"])
					return
				}
			}
		})
	}
	readers.Wait()
	close(stop)
	writer.Wait()
}

func TestLoadSettingsSecretsDir(t *testing.T) {
	get := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	s, err := LoadSettings(get(nil))
	if err != nil || s.SecretsDir != "/secrets" {
		t.Fatalf("default: %v, %v", s, err)
	}
	s, err = LoadSettings(get(map[string]string{"MCPORTAL_SECRETS_DIR": "/run/secrets/"}))
	if err != nil || s.SecretsDir != "/run/secrets" {
		t.Errorf("set: %q, %v", s.SecretsDir, err)
	}
	for _, bad := range []string{"secrets", "./secrets", "/", "//", "/a/.."} {
		if _, err := LoadSettings(get(map[string]string{"MCPORTAL_SECRETS_DIR": bad})); err == nil || !strings.Contains(err.Error(), "MCPORTAL_SECRETS_DIR") {
			t.Errorf("%q: error = %v, want a refusal", bad, err)
		}
	}
	// The options carry the directory and the IDs to Parse.
	uid := uint32(7)
	s = &Settings{SecretsDir: "/x", ChildUID: &uid, ChildGID: &uid}
	o := newSecretOptions(s.ParseOptions())
	if o.dir != "/x" || o.childUID == nil || *o.childUID != 7 || o.childGID == nil {
		t.Errorf("options = %+v", o)
	}
}

func FuzzSecretPath(f *testing.F) {
	base := f.TempDir()
	root, err := filepath.EvalSymlinks(base)
	if err != nil {
		f.Fatal(err)
	}
	dir := filepath.Join(root, "secrets")
	outside := filepath.Join(root, "outside")
	for _, d := range []string{dir, outside, filepath.Join(dir, "sub")} {
		if err := os.Mkdir(d, 0o700); err != nil {
			f.Fatal(err)
		}
	}
	for path, content := range map[string]string{filepath.Join(dir, "in"): "INSIDE\n", filepath.Join(dir, "sub", "in"): "INSIDE\n", filepath.Join(outside, "out"): leakValue} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			f.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(outside, "out"), filepath.Join(dir, "link")); err != nil {
		f.Fatal(err)
	}
	for _, seed := range []string{
		dir + "/in", dir + "/sub/in", dir + "/link", dir + "/../outside/out", dir + "/sub/../../outside/out",
		outside + "/out", dir + "//in", dir + "/./in", dir, dir + "/", "/", "", "in", "../outside/out",
		dir + "/in\x00", dir + "/in/", dir + "/in/..", dir + "-evil/in", leakValue,
	} {
		f.Add(seed)
	}
	o := &secretOptions{dir: dir}
	f.Fuzz(func(t *testing.T, path string) {
		res := readSecret(o, path)
		if res.err == nil && res.value != "INSIDE" {
			t.Fatalf("readSecret(%q) = %q, want an error or INSIDE", path, res.value)
		}
		if res.err != nil {
			msg := res.err.Error()
			if strings.Contains(msg, leakValue) || strings.Contains(msg, "INSIDE") {
				t.Fatalf("readSecret(%q): the error has content: %q", path, msg)
			}
			if res.err.Path != "" && (res.err.Path != path || !plainPath(path) || len(path) > maxSecretPath) {
				t.Fatalf("readSecret(%q): the error names a path that is not a plain path: %q", path, msg)
			}
		}
		// Whatever the path: the reference does not read more.
		if v, err := expand("${file:"+path+"}", env(nil), newSecretReader(o).value); err == nil && v != "INSIDE" && !strings.Contains(path, "}") {
			t.Fatalf("expand(%q) = %q, want an error or INSIDE", path, v)
		}
	})
}

// The edge rule for server headers is the receiver's (a space or a tab,
// tested with Trim and not TrimSpace) plus the byte order mark, and it
// applies only to a header whose text holds "${file:", searched as written.
func TestServerHeaderEdgeRuleScope(t *testing.T) {
	dir, _, _ := secretTestDirs(t)
	header := func(tmpl string) string {
		return fmt.Sprintf(`{"mcpServers": {"h": {"url": "https://h.example/mcp", "headers": {"Authorization": %q}}}}`, tmpl)
	}
	good := putSecret(t, dir, "scope-good", leakValue+"\n")
	nbsp := putSecret(t, dir, "scope-nbsp", "\u00a0"+leakValue+"\u00a0")
	bom := putSecret(t, dir, "scope-bom", "\ufeff"+leakValue)

	// A variable keeps working with a space and a tab at its edges, like a
	// literal.
	cfg := parseSecrets(t, dir, header("${KEY}"), map[string]string{"KEY": " " + leakValue + "\t"})
	if msg := cfg.Servers["h"].Error; msg != "" {
		t.Errorf("edge space from ${VAR}: Error = %q, want it accepted", msg)
	}
	// A no-break space is neither a space nor a tab: TrimSpace would refuse
	// it, the receiver rule does not.
	if msg := parseSecrets(t, dir, header("${file:"+nbsp+"}"), nil).Servers["h"].Error; msg != "" {
		t.Errorf("no-break space at the edge: Error = %q, want it accepted", msg)
	}
	// The template is searched as written: a space in it that ends up at the
	// edge of the value is refused, and so is the escape that leaves a
	// literal "${file:" and a space behind.
	// The text of the refusal is fixed: no value, and no length of it either.
	const want = "headers.Authorization: the value starts or ends with a space or contains a byte order mark (a secret file saved by an editor, for example)"
	for name, tmpl := range map[string]string{
		"space after the reference":  "${file:" + good + "} ",
		"space before the reference": " ${file:" + good + "}",
		"escaped reference":          "$${file:x} ",
		"bom":                        "${file:" + bom + "}",
		"bom in the middle":          "a${file:" + bom + "}",
	} {
		if msg := parseSecrets(t, dir, header(tmpl), nil).Servers["h"].Error; msg != want {
			t.Errorf("%s (%q): Error = %q, want %q", name, tmpl, msg, want)
		}
	}
	// The escape without a space at the edge is just a literal text.
	if msg := parseSecrets(t, dir, header("$${file:x}"), nil).Servers["h"].Error; msg != "" {
		t.Errorf("escaped reference without a space: Error = %q, want it accepted", msg)
	}
}
