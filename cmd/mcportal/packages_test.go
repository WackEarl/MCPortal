package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

// fakeNPM is a shell script that does what the tests need of npm: "install"
// and "ci" create the package of package.json (its executable is a copy of
// the fake MCP server, so that the started package really is a server) and a
// lock file, "view" prints the newest version. Every call is logged.
const fakeNPM = `#!/bin/sh
set -eu
here=$(dirname "$0")
echo "$*" >> "$here/calls.log"
case "$1" in
view) echo "2.0.0" ;;
install|ci)
  deps=$(sed -n 's/.*"dependencies":{\([^}]*\)}.*/\1/p' package.json)
  name=$(echo "$deps" | sed 's/^"\([^"]*\)":.*/\1/')
  ver=$(echo "$deps" | sed 's/^"[^"]*":"\([^"]*\)".*/\1/')
  case "$name" in *broken*) echo "registry said no" >&2; exit 1 ;; esac
  mkdir -p "node_modules/$name"
  printf '{"name":"%s","version":"%s","bin":{"server":"server"}}' "$name" "$ver" > "node_modules/$name/package.json"
  cp "$(cat "$here/server.path")" "node_modules/$name/server"
  chmod 755 "node_modules/$name/server"
  if [ "$1" = install ]; then
    printf '{"lockfileVersion":3,"packages":{"node_modules/%s":{"version":"%s","integrity":"sha512-TESTONLY"}}}' "$name" "$ver" > package-lock.json
  fi
  ;;
*) echo "unexpected: $*" >&2; exit 1 ;;
esac
`

type npmEnv struct {
	env      []string
	packages string
	log      string
}

// useFakeNPM puts the fake npm first on the PATH of the test process and of
// the binaries it starts.
func useFakeNPM(t *testing.T) npmEnv {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "npm"), []byte(fakeNPM), 0o755); err != nil {
		t.Fatal(err)
	}
	// npm gets a restricted environment, so the script finds its files next
	// to itself.
	if err := os.WriteFile(filepath.Join(dir, "server.path"), []byte(os.Args[0]), 0o644); err != nil {
		t.Fatal(err)
	}
	e := npmEnv{packages: filepath.Join(t.TempDir(), "packages"), log: filepath.Join(dir, "calls.log")}
	e.env = []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"), "MCPORTAL_PACKAGES=" + e.packages}
	for _, kv := range e.env {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	return e
}

func (e npmEnv) npmCalls(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(e.log)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func packageConfig(t *testing.T, version string) string {
	t.Helper()
	cfg, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"pkg":   map[string]any{"package": "npm:@scope/tool@" + version, "env": fakemcp.StdioEnv()},
		"other": map[string]any{"package": "npm:@scope/tool@" + version, "bin": "server", "env": fakemcp.StdioEnv()},
	}})
	return writeConfig(t, string(cfg))
}

// A server with "package" starts from the installed files: the first call
// works, and the package was installed once for both servers.
func TestServeStartsAPackageServer(t *testing.T) {
	e := useFakeNPM(t)
	_, base, _ := startServe(t, packageConfig(t, "1.0.0"))
	cs := connectHub(t, base)
	for _, server := range []string{"pkg", "other"} {
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "call_tool", Arguments: map[string]any{"server": server, "tool": "echo", "arguments": map[string]any{"text": "up"}}})
		if err != nil || res.IsError {
			t.Fatalf("call_tool(%s, echo) = %v, %v", server, res, err)
		}
	}
	if calls := e.npmCalls(t); len(calls) != 1 || !strings.HasPrefix(calls[0], "install") {
		t.Errorf("npm calls = %q, want exactly one install for the shared package", calls)
	}
	lock, err := os.ReadFile(filepath.Join(e.packages, "lock.json"))
	if err != nil || !strings.Contains(string(lock), "npm:@scope/tool@1.0.0") {
		t.Errorf("lock file = %q, %v; want an entry for the package", lock, err)
	}
}

// The packages are installed at start, before the first call.
func TestServePreinstallsPackages(t *testing.T) {
	e := useFakeNPM(t)
	startServe(t, packageConfig(t, "1.0.0"))
	marker := filepath.Join(e.packages, ".mcportal", "npm", "@scope+tool@1.0.0", "installed.json")
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("package not installed within 20 s without a call; npm calls: %q", e.npmCalls(t))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestPackagesCommands(t *testing.T) {
	e := useFakeNPM(t)
	cfg := packageConfig(t, "1.0.0")
	runPkg := func(args ...string) (int, string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		code := run(t.Context(), args, strings.NewReader(""), &out, &errOut, os.Getenv)
		return code, out.String(), errOut.String()
	}

	if code, out, _ := runPkg("packages", "list", "--config", cfg); code != 0 || strings.Count(out, "not installed") != 2 {
		t.Errorf("packages list before install = %d, %q; want both servers not installed", code, out)
	}
	code, out, errOut := runPkg("packages", "install", "--config", cfg)
	if code != 0 || strings.Count(out, "installed  npm:@scope/tool@1.0.0 (other)") != 1 || strings.Count(out, "installed  npm:@scope/tool@1.0.0 (pkg)") != 1 || len(e.npmCalls(t)) != 1 {
		t.Errorf("packages install = %d, %q, %q; want one install and a line per bin", code, out, errOut)
	}
	if code, out, _ := runPkg("packages", "list", "--config", cfg); code != 0 || strings.Count(out, "installed") != 2 || strings.Contains(out, "not installed") {
		t.Errorf("packages list after install = %d, %q; want both installed", code, out)
	}

	// update: reports the newer version, installs it next to the old one
	// with --install and never changes the config.
	before, _ := os.ReadFile(cfg)
	code, out, _ = runPkg("update", "--config", cfg)
	if code != 0 || !strings.Contains(out, "update   npm:@scope/tool@1.0.0 -> 2.0.0 (other, pkg)") || !strings.Contains(out, `"package": "npm:@scope/tool@2.0.0"`) {
		t.Errorf("update = %d, %q; want the new version and the line to change", code, out)
	}
	if _, err := os.Stat(filepath.Join(e.packages, "npm", "@scope+tool@2.0.0")); err == nil {
		t.Error("update without --install installed something")
	}
	code, out, _ = runPkg("update", "--install", "--config", cfg)
	if code != 0 || !strings.Contains(out, "installed next to 1.0.0") {
		t.Errorf("update --install = %d, %q; want the new version installed next to the old", code, out)
	}
	for _, v := range []string{"1.0.0", "2.0.0"} {
		if _, err := os.Stat(filepath.Join(e.packages, ".mcportal", "npm", "@scope+tool@"+v, "installed.json")); err != nil {
			t.Errorf("version %s is not installed after update --install: %v", v, err)
		}
	}
	if after, _ := os.ReadFile(cfg); !bytes.Equal(before, after) {
		t.Error("update changed the config file")
	}

	// prune: the config uses 1.0.0, so 2.0.0 goes; going back needs no
	// config change here, and the lock keeps the entry.
	if code, out, _ := runPkg("packages", "prune", "--dry-run", "--config", cfg); code != 0 || !strings.Contains(out, "would remove") || !strings.Contains(out, "2.0.0") {
		t.Errorf("packages prune --dry-run = %d, %q; want 2.0.0 listed", code, out)
	}
	if _, err := os.Stat(filepath.Join(e.packages, "npm", "@scope+tool@2.0.0")); err != nil {
		t.Errorf("--dry-run removed the directory: %v", err)
	}
	if code, out, _ := runPkg("packages", "prune", "--config", cfg); code != 0 || !strings.Contains(out, "removed") {
		t.Errorf("packages prune = %d, %q", code, out)
	}
	if _, err := os.Stat(filepath.Join(e.packages, "npm", "@scope+tool@2.0.0")); err == nil {
		t.Error("prune left the unused version")
	}
	if _, err := os.Stat(filepath.Join(e.packages, "npm", "@scope+tool@1.0.0")); err != nil {
		t.Errorf("prune removed the version in use: %v", err)
	}
}

func TestPackagesCommandErrors(t *testing.T) {
	useFakeNPM(t)
	cfg := writeConfig(t, `{"mcpServers": {"cmd": {"command": "x"}, "bad": {"package": "npm:tool"}}}`)
	for _, args := range [][]string{
		{"packages"},
		{"packages", "bogus"},
		{"packages", "install", "--config", cfg, "nope"},
		{"packages", "install", "--config", cfg, "cmd"},
		{"packages", "install", "--config", cfg, "bad"},
		{"packages", "prune", "--config", cfg, "cmd"},
		{"update", "--config", cfg, "cmd"},
	} {
		var out, errOut bytes.Buffer
		if code := run(t.Context(), args, strings.NewReader(""), &out, &errOut, os.Getenv); code != 2 {
			t.Errorf("mcportal %v = %d (stdout %q, stderr %q), want 2", args, code, out.String(), errOut.String())
		}
	}
	var out bytes.Buffer
	if code := run(t.Context(), []string{"packages", "install", "--config", cfg}, strings.NewReader(""), &out, &bytes.Buffer{}, os.Getenv); code != 0 || !strings.Contains(out.String(), "no server is started from a package") {
		t.Errorf("packages install without usable package servers = %d, %q; want 0 and a note", code, out.String())
	}
}
