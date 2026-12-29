package config

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
)

// downloadServer parses a valid download server with the fields of change; a nil
// value takes a field away.
func downloadServer(t *testing.T, change map[string]any, opts ...Option) *Server {
	t.Helper()
	fields := map[string]any{"type": "download", "hosts": []string{"downloads.example.com"}, "directories": []string{"/downloads"}}
	maps.Copy(fields, change)
	maps.DeleteFunc(fields, func(_ string, v any) bool { return v == nil })
	data, err := json.Marshal(map[string]any{"mcpServers": map[string]any{"dl": fields}})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Parse(data, env(nil), opts...)
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Servers["dl"]
}

func TestDownloadDefaults(t *testing.T) {
	s := downloadServer(t, nil)
	want := Download{Hosts: []string{"downloads.example.com"}, Directories: []string{"/downloads"}, MaxMB: 100, TimeoutMinutes: 15}
	if s.Error != "" || s.Kind != KindDownload || !downloadEqual(s.Download, &want) {
		t.Errorf("server = %q %q %+v", s.Error, s.Kind, s.Download)
	}
	s = downloadServer(t, map[string]any{
		"directories": []string{"/downloads/", "/srv//files"}, "maxMB": 4096, "timeoutMinutes": 120,
		"unlock": true, "rateLimit": map[string]any{"download_file": map[string]int{"calls": 1, "perMinutes": 1}}, "description": "x", "idleMinutes": 5,
		"allowTools": []string{"*"}, "denyTools": []string{"x"}, "pinTools": true, "secretScan": true,
		"redactResults": []any{map[string]any{"tools": []string{"*"}, "fields": []string{"sha256"}}},
	})
	if s.Error != "" || s.Download.MaxMB != 4096 || s.Download.TimeoutMinutes != 120 || !slices.Equal(s.Download.Directories, []string{"/downloads", "/srv/files"}) {
		t.Errorf("server = %q %+v", s.Error, s.Download)
	}
}

func TestDownloadHosts(t *testing.T) {
	label := strings.Repeat("a", 63)
	for _, h := range []string{
		"example.com", "downloads.example.com", "cdn*.example.net", "*.example.com", "a*b-*.x1.example.com", "xn--bcher-kva.example",
		"1.example.com", "1.2.3.example", label + ".example.com",
	} {
		if s := downloadServer(t, map[string]any{"hosts": []string{h}}); s.Error != "" {
			t.Errorf("%q is refused: %s", h, s.Error)
		}
	}
	for _, h := range []string{
		"", "localhost", "*", "*.com", "x.*.com", "example.*", "ex*.com", "Example.com", "example.com.", ".example.com", "a..example.com",
		"example.com:443", "example.com/x", "https://example.com", "user@example.com", "-a.example.com", "a-.example.com", "a_b.example.com",
		"b\u00fccher.example", "example.com\n", " example.com", "127.0.0.1", "127.1", "0x7f.0x1", "10.0.0.0x1", "[::1]", "::1", "${HOST}.example.com", "${bot.name}.example.com",
		label + "a.example.com", strings.Repeat("a.", 124) + "example",
	} {
		if s := downloadServer(t, map[string]any{"hosts": []string{"ok.example.com", h}}); s.Error == "" {
			t.Errorf("%q is accepted", h)
		}
	}
}

func TestDownloadFieldErrors(t *testing.T) {
	many := func(n int, format string) (out []string) {
		for i := range n {
			out = append(out, fmt.Sprintf(format, i))
		}
		return out
	}
	for _, ok := range []map[string]any{
		{"hosts": many(64, "h%d.example.com")}, {"directories": many(16, "/d%d")}, {"maxMB": 1}, {"timeoutMinutes": 1},
	} {
		if s := downloadServer(t, ok); s.Error != "" {
			t.Errorf("%v is refused: %s", ok, s.Error)
		}
	}
	for _, bad := range []map[string]any{
		{"hosts": nil}, {"hosts": []string{}}, {"hosts": "example.com"}, {"hosts": []any{1}}, {"hosts": many(65, "h%d.example.com")},
		{"directories": nil}, {"directories": []string{}}, {"directories": "/downloads"}, {"directories": many(17, "/d%d")},
		{"maxMB": 0}, {"maxMB": 4097}, {"maxMB": -1}, {"maxMB": 1.5}, {"maxMB": "100"}, {"maxMB": json.RawMessage("null")},
		{"timeoutMinutes": 0}, {"timeoutMinutes": 121}, {"timeoutMinutes": "15"},
		// What belongs to another type.
		{"command": "x"}, {"command": ""}, {"args": []string{"x"}}, {"args": []string{}}, {"env": map[string]string{"A": "b"}}, {"url": "https://example.com"},
		{"headers": map[string]string{"A": "b"}}, {"headers": map[string]string{"A": "${bot.name}"}}, {"wake": map[string]any{"containers": []string{"x"}}},
		{"package": "npm:x@1.0.0"}, {"bin": "x"}, {"python": "3.12"},
		{"image": "x"}, {"network": "none"}, {"memory": "16m"}, {"user": "1:1"}, {"cpus": 1},
		// Slips.
		{"maxMb": 5}, {"max_mb": 5}, {"timeout": 5}, {"timeoutMinute": 5}, {"host": "example.com"}, {"dirs": []string{"/x"}}, {"colour": "red"}, {"type": "Download"},
	} {
		if s := downloadServer(t, bad); s.Error == "" {
			t.Errorf("%v is accepted", bad)
		}
	}
}

// The fields of a download server put any other server out of service.
func TestDownloadFieldsNeedTheType(t *testing.T) {
	for field, v := range map[string]string{"hosts": `["example.com"]`, "directories": `["/downloads"]`, "maxMB": "1", "timeoutMinutes": "1"} {
		for _, base := range []string{`"command": "x"`, `"url": "https://example.com/mcp"`, `"type": "docker", "image": "example.com/x@sha256:` + strings.Repeat("0", 64) + `"`} {
			cfg, err := Parse([]byte(`{"mcpServers": {"s": {`+base+`, "`+field+`": `+v+`}}}`), env(nil))
			if err != nil {
				t.Fatal(err)
			}
			if got, want := cfg.Servers["s"].Error, `field "`+field+`" needs type "download"`; got != want {
				t.Errorf("%s with %s: error %q, want %q", base, field, got, want)
			}
		}
	}
}

func TestDownloadDirectories(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"portal/data", "files", "database"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"to-data": "portal/data", "to-portal": "portal", "to-files": "files", "data-link": "portal/data", "to-proc": "/proc"} {
		if !filepath.IsAbs(target) {
			target = filepath.Join(root, target)
		}
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	parse := func(dir string, protected ...string) string {
		t.Helper()
		return downloadServer(t, map[string]any{"directories": []string{dir}}, WithProtectedDirs(protected...)).Error
	}
	data := filepath.Join(root, "portal/data")
	for _, d := range []string{"files", "files/new/sub", "to-files", "portal/other", "portal/data2", "database"} {
		if msg := parse(filepath.Join(root, d), data); msg != "" {
			t.Errorf("%s is refused: %s", d, msg)
		}
	}
	for _, d := range []string{"portal/data", "portal/data/sub", "portal", "", "to-data", "to-data/new", "to-portal", "to-portal/data/x", "to-proc", "to-proc/new"} {
		if msg := parse(filepath.Join(root, d), data); !strings.Contains(msg, "overlaps with") {
			t.Errorf("%q: error %q, want an overlap", d, msg)
		}
	}
	// The protected path itself is a link.
	if msg := parse(data, filepath.Join(root, "data-link")); !strings.Contains(msg, "overlaps with") {
		t.Errorf("target of a protected link: error %q", msg)
	}
	t.Chdir(root)
	if msg := parse(data, "portal"); !strings.Contains(msg, "overlaps with") {
		t.Errorf("relative protected path: error %q", msg)
	}
	for _, d := range []string{"/", "//", "/.", "/proc", "/proc/self", "/sys", "/dev", "/dev/shm", "downloads", "./x", "", "/downloads/../data", "/downloads/..", "/a\\b", "/a%2fb", "/a\nb", "/${DIR}", "/x/${bot.name}"} {
		if msg := parse(d); msg == "" {
			t.Errorf("%q is accepted", d)
		}
	}
}

// Every directory of the settings is protected, and the one of the config file
// that is really loaded.
func TestDownloadProtectsTheSettings(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := func(name string) string { return filepath.Join(root, name) }
	for _, d := range []string{"config", "real"} {
		if err := os.Mkdir(dir(d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	vars := map[string]string{"MCPORTAL_DATA": dir("data"), "MCPORTAL_PACKAGES": dir("packages"), "MCPORTAL_SECRETS_DIR": dir("secrets"), "MCPORTAL_CONFIG": dir("unused/mcp.json")}
	settings, err := LoadSettings(func(k string) string { return vars[k] })
	if err != nil {
		t.Fatal(err)
	}
	// The config file is a link into another directory: both are protected.
	path := dir("config/mcp.json")
	if err := os.Symlink(dir("real/mcp.json"), path); err != nil {
		t.Fatal(err)
	}
	for d, refused := range map[string]bool{"data": true, "packages": true, "secrets": true, "config": true, "real": true, "files": false} {
		body := fmt.Sprintf(`{"mcpServers": {"dl": {"type": "download", "hosts": ["example.com"], "directories": [%q]}}}`, dir(d))
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		loaded, err := Load(t.Context(), path, env(nil), settings.ParseOptions()...)
		if err != nil {
			t.Fatal(err)
		}
		watched, err := NewWatcher(path, env(nil), clock.Real(), settings.ParseOptions()...).Load(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for how, cfg := range map[string]*Config{"Load": loaded, "Watcher": watched} {
			if got := cfg.Servers["dl"].Error; (got != "") != refused {
				t.Errorf("%s, %s: error %q, want refused %v", how, d, got, refused)
			}
		}
	}
}

// The watcher checks a changed config against the protected directories too.
func TestDownloadWatcherReloadProtects(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.json")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"mcpServers": {}}`)
	w := NewWatcher(path, env(nil), clock.NewFake(time.Unix(0, 0)))
	if _, err := w.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	write(fmt.Sprintf(`{"mcpServers": {"dl": {"type": "download", "hosts": ["example.com"], "directories": [%q]}}}`, dir))
	cfg, changed, err := w.check(t.Context())
	if err != nil || !changed {
		t.Fatalf("check: changed %v, %v", changed, err)
	}
	if cfg.Servers["dl"].Error == "" {
		t.Error("the directory of the config file is accepted")
	}
}

func TestDownloadDiffAndHash(t *testing.T) {
	old := downloadServer(t, nil)
	for field, v := range map[string]any{"hosts": []string{"other.example.com"}, "directories": []string{"/other"}, "maxMB": 5, "timeoutMinutes": 5} {
		changed := downloadServer(t, map[string]any{field: v})
		if changed.Error != "" || changed.StartHash() == old.StartHash() {
			t.Errorf("%s: error %q, or the start hash did not change", field, changed.Error)
		}
		other := &Server{Name: "other", Kind: KindStdio, Command: "x"}
		ch := Diff(&Config{Servers: map[string]*Server{"dl": old, "other": other}}, &Config{Servers: map[string]*Server{"dl": changed, "other": other}})
		if len(ch) != 1 || ch[0].Name != "dl" || ch[0].Kind != Restart || !slices.Equal(ch[0].Fields, []string{"download"}) {
			t.Errorf("%s: changes %+v, want a restart of dl only", field, ch)
		}
	}
	if ch, changed := diffServer(old, downloadServer(t, map[string]any{"description": "x"})); !changed || ch.Kind != Update {
		t.Errorf("description: %+v, want an update without a restart", ch)
	}
}

// The start hashes of the servers that were there before the type "download":
// another hash would restart them and drop their saved tool lists.
func TestDownloadKeepsTheOtherStartHashes(t *testing.T) {
	cfg, err := Parse([]byte(`{"mcpServers": {
		"local": {"command": "npx", "args": ["-y", "pkg@1.2.3"], "env": {"A": "b"}},
		"web": {"url": "https://mcp.example.com/mcp", "headers": {"X-Key": "v"}},
		"box": {"type": "docker", "image": "example.com/x@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
	}}`), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"local": "53b47189a86e67b79a144856a9bbb467a317ff5a6ccda35376ef217fbe086d8c",
		"web":   "d9db5452fd91ce8631877897c0191301397149affc360beaac8cae75ab30eff2",
		"box":   "c8d324aff205b6a5cbdf2f1a20f73b325cc0b5bb7db18dd95ee41418e6ef3dcb",
	} {
		if got := cfg.Servers[name].StartHash(); got != want {
			t.Errorf("%s: start hash %s, want %s", name, got, want)
		}
	}
}
