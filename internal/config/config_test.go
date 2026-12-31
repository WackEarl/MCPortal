package config

import (
	"errors"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

func env(m map[string]string) LookupFunc {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestExpand(t *testing.T) {
	lookup := env(map[string]string{"TOKEN": "s3cr3t", "EMPTY": "", "NESTED": "${TOKEN}"})
	tests := []struct {
		in, want string
		wantErr  bool
	}{
		{in: "plain", want: "plain"},
		{in: "Bearer ${TOKEN}", want: "Bearer s3cr3t"},
		{in: "${MISSING:-fallback}", want: "fallback"},
		{in: "${EMPTY:-fallback}", want: "fallback"},
		{in: "${EMPTY}", want: ""},
		{in: "$${TOKEN}", want: "${TOKEN}"},
		{in: "a$${b}c${TOKEN}", want: "a${b}cs3cr3t"},
		{in: "${NESTED}", want: "${TOKEN}"}, // no recursion
		{in: "$TOKEN", want: "$TOKEN"},
		{in: "${MISSING}", wantErr: true},
		{in: "${UNTERMINATED", wantErr: true},
		{in: "${1BAD}", wantErr: true},
	}
	for _, tt := range tests {
		got, err := expand(tt.in, lookup, nil)
		if (err != nil) != tt.wantErr {
			t.Errorf("expand(%q) error = %v, want error %v", tt.in, err, tt.wantErr)
			continue
		}
		if got != tt.want {
			t.Errorf("expand(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestExpandMissingVarNamesVariable(t *testing.T) {
	_, err := expand("x ${API_KEY}", env(nil), nil)
	var mv *MissingVarError
	if !errors.As(err, &mv) || mv.Name != "API_KEY" {
		t.Fatalf("expand() error = %v, want *MissingVarError for API_KEY", err)
	}
}

const fixture = `{
  "mcpServers": {
    "files": {"command": "npx", "args": ["-y", "@scope/server-files@1.2.3", "${HOME_DIR:-/srv}"], "env": {"TOKEN": "${FILES_TOKEN}"}, "description": "File access", "idleMinutes": 5},
    "remote": {"type": "http", "url": "https://${REMOTE_HOST}/mcp", "headers": {"Authorization": "Bearer ${REMOTE_TOKEN}"}, "allowTools": ["get_*"], "denyTools": ["get_secret"]},
    "implicit-http": {"url": "http://127.0.0.1:9000/mcp"},
    "shell": {"command": "uvx", "args": ["shell-server"], "unlock": true},
    "mail": {"command": "mail-server", "unlock": {"tools": ["send_*"], "maxMinutes": 30}},
    "typo": {"command": "x", "unlock": {"tool": ["*"]}},
    "range": {"command": "x", "unlock": {"maxMinutes": 241}},
    "sse": {"type": "sse", "url": "http://x/sse"},
    "oauth": {"url": "http://x/mcp", "oauth": {}},
    "missing": {"command": "x", "env": {"K": "${NOT_SET}"}},
    "extra": {"command": "x", "keepAlive": true},
    "later": {"command": "x", "image": "example/image@sha256:0"},
    "woken": {"url": "http://browser:8931/mcp", "wake": {"containers": ["browser"], "idleMinutes": 15}}
  },
  "hub": {"port": 1}
}`

func parseFixture(t *testing.T) *Config {
	t.Helper()
	cfg, err := Parse([]byte(fixture), env(map[string]string{
		"FILES_TOKEN": "tok-files", "REMOTE_HOST": "example.test", "REMOTE_TOKEN": "tok-remote",
	}))
	if err != nil {
		t.Fatalf("Parse(fixture) error = %v", err)
	}
	return cfg
}

func TestParseFixture(t *testing.T) {
	cfg := parseFixture(t)
	files := cfg.Servers["files"]
	if files.Kind != KindStdio || files.Error != "" {
		t.Fatalf("files = kind %q error %q, want stdio without error", files.Kind, files.Error)
	}
	if diff := cmp.Diff([]string{"-y", "@scope/server-files@1.2.3", "/srv"}, files.Args); diff != "" {
		t.Errorf("files.Args mismatch (-want +got):\n%s", diff)
	}
	if got := files.Env["TOKEN"]; got != "tok-files" {
		t.Errorf("files.Env[TOKEN] = %q, want %q", got, "tok-files")
	}
	if files.IdleMinutes != 5 || files.Description != "File access" {
		t.Errorf("files idle/description = %d/%q, want 5/%q", files.IdleMinutes, files.Description, "File access")
	}
	remote := cfg.Servers["remote"]
	if remote.Kind != KindHTTP || remote.URL != "https://example.test/mcp" || remote.Headers["Authorization"] != "Bearer tok-remote" {
		t.Errorf("remote = %+v, want resolved http server", remote)
	}
	if f := remote.Filter(); !f.Allowed("get_item") || f.Allowed("get_secret") || f.Allowed("put_item") {
		t.Error("remote filter does not follow allowTools/denyTools")
	}
	if got := cfg.Servers["implicit-http"].Kind; got != KindHTTP {
		t.Errorf("implicit-http kind = %q, want http", got)
	}
	if diff := cmp.Diff(&Unlock{Tools: []string{"*"}, MaxMinutes: 240}, cfg.Servers["shell"].Unlock); diff != "" {
		t.Errorf("shell unlock mismatch (-want +got):\n%s", diff)
	}
	mail := cfg.Servers["mail"]
	if diff := cmp.Diff(&Unlock{Tools: []string{"send_*"}, MaxMinutes: 30}, mail.Unlock); diff != "" {
		t.Errorf("mail unlock mismatch (-want +got):\n%s", diff)
	}
	if !mail.Locked("send_mail", false) || mail.Locked("list_mail", false) {
		t.Error("mail.Locked does not follow unlock.tools")
	}
	if !cfg.HasUnlock() {
		t.Error("HasUnlock() = false, want true")
	}
	for name, wantErr := range map[string]string{
		"typo":    "unlock",
		"range":   "maxMinutes",
		"sse":     "not supported",
		"oauth":   "OAuth",
		"missing": "NOT_SET",
		"later":   "needs type",
	} {
		if got := cfg.Servers[name].Error; !strings.Contains(got, wantErr) {
			t.Errorf("server %q error = %q, want it to contain %q", name, got, wantErr)
		}
	}
	woken := cfg.Servers["woken"]
	if diff := cmp.Diff(&Wake{Containers: []string{"browser"}, ReadyTimeout: 120 * time.Second, IdleMinutes: 15}, woken.Wake); diff != "" || woken.Error != "" {
		t.Errorf("woken wake mismatch (-want +got):\n%s (error %q)", diff, woken.Error)
	}
	if got := cfg.Servers["extra"].Error; got != "" {
		t.Errorf("server extra error = %q, want none (unknown field is a warning)", got)
	}
	wantWarnings := []string{
		`server "extra": field "keepAlive" is not supported and ignored`,
		`server "shell": package is not pinned to a version`,
		`top-level field "hub" is ignored`,
	}
	if diff := cmp.Diff(wantWarnings, cfg.Warnings); diff != "" {
		t.Errorf("Warnings mismatch (-want +got):\n%s", diff)
	}
}

func TestParseNeverLeaksResolvedValues(t *testing.T) {
	cfg := parseFixture(t)
	for _, s := range cfg.Servers {
		for _, secret := range []string{"tok-files", "tok-remote"} {
			if strings.Contains(s.Error, secret) {
				t.Errorf("server %q error contains a resolved value", s.Name)
			}
		}
	}
	for _, w := range cfg.Warnings {
		if strings.Contains(w, "tok-") {
			t.Errorf("warning %q contains a resolved value", w)
		}
	}
}

func TestParseTopLevelErrors(t *testing.T) {
	for _, in := range []string{`{`, `[]`, `{"servers": {}}`, `{"mcpServers": []}`, `{"mcpServers": {"a": 1}}`} {
		if _, err := Parse([]byte(in), env(nil)); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("Parse(%q) error = %v, want ErrInvalidConfig", in, err)
		}
	}
}

func TestParseServerFieldErrors(t *testing.T) {
	tests := map[string]string{
		`{"command": 1}`:                     "command",
		`{"command": "x", "args": "a"}`:      "args",
		`{"command": "x", "idleMinutes": 0}`: "idleMinutes",
		// Larger values would overflow time.Duration.
		`{"command": "x", "idleMinutes": 9223372036854775807}`: "idleMinutes",
		`{"command": "x", "idleMinutes": 10081}`:               "idleMinutes",
		`{"type": "http"}`:                                     "without url",
		`{"url": "ftp://x"}`:                                   "http://",
		`{"command": "x", "url": "http://x"}`:                  "both",
		`{}`:                                                   "neither",
		`{"type": "docker"}`:                                   "docker",
		`{"type": "weird", "command": "x"}`:                    "not supported",
		`{"command": "x", "unlock": {"tools": []}}`:            "tools",
		`{"command": "x", "unlock": "yes"}`:                    "unlock",
	}
	for in, want := range tests {
		cfg, err := Parse([]byte(`{"mcpServers": {"s": `+in+`}}`), env(nil))
		if err != nil {
			t.Fatalf("Parse(%s) error = %v", in, err)
		}
		if got := cfg.Servers["s"].Error; !strings.Contains(got, want) {
			t.Errorf("Parse(%s) server error = %q, want it to contain %q", in, got, want)
		}
	}
	cfg, _ := Parse([]byte(`{"mcpServers": {"bad name!": {"command": "x"}}}`), env(nil))
	if cfg.Servers["bad name!"].Error == "" {
		t.Error("invalid server name accepted")
	}
}

func TestParseWake(t *testing.T) {
	errs := map[string]string{
		`{"command": "x", "wake": {"containers": ["c"]}}`:                                                            "only supported for http",
		`{"url": "http://x", "wake": true}`:                                                                          "must be an object",
		`{"url": "http://x", "wake": {"container": ["c"]}}`:                                                          "must be an object",
		`{"url": "http://x", "wake": {}}`:                                                                            "1 to 8",
		`{"url": "http://x", "wake": {"containers": []}}`:                                                            "1 to 8",
		`{"url": "http://x", "wake": {"containers": ["a","b","c","d","e","f","g","h","i"]}}`:                         "1 to 8",
		`{"url": "http://x", "wake": {"containers": ["-bad"]}}`:                                                      "invalid container name",
		`{"url": "http://x", "wake": {"containers": ["a/b"]}}`:                                                       "invalid container name",
		`{"url": "http://x", "wake": {"containers": ["a", "a"]}}`:                                                    "twice",
		`{"url": "http://x", "wake": {"containers": ["a"], "conflictsWith": []}}`:                                    "1 to 8",
		`{"url": "http://x", "wake": {"containers": ["a"], "conflictsWith": null}}`:                                  "1 to 8",
		`{"url": "http://x", "wake": {"containers": ["a"], "conflictsWith": "b"}}`:                                   "1 to 8",
		`{"url": "http://x", "wake": {"containers": ["z"], "conflictsWith": ["a","b","c","d","e","f","g","h","i"]}}`: "1 to 8",
		`{"url": "http://x", "wake": {"containers": ["a"], "conflictsWith": ["-bad"]}}`:                              "invalid container name",
		`{"url": "http://x", "wake": {"containers": ["a"], "conflictsWith": ["b","b"]}}`:                             "twice",
		`{"url": "http://x", "wake": {"containers": ["a"], "conflictsWith": ["a"]}}`:                                 "both",
		`{"url": "http://x", "wake": {"containers": ["a"], "readyTimeoutSeconds": 0}}`:                               "readyTimeoutSeconds",
		`{"url": "http://x", "wake": {"containers": ["a"], "readyTimeoutSeconds": 601}}`:                             "readyTimeoutSeconds",
		`{"url": "http://x", "wake": {"containers": ["a"], "idleMinutes": 0}}`:                                       "idleMinutes",
		`{"url": "http://x", "wake": {"containers": ["a"], "idleMinutes": 10081}}`:                                   "idleMinutes",
	}
	for in, want := range errs {
		cfg, err := Parse([]byte(`{"mcpServers": {"s": `+in+`}}`), env(nil))
		if err != nil {
			t.Fatalf("Parse(%s) error = %v", in, err)
		}
		if got := cfg.Servers["s"].Error; !strings.Contains(got, want) {
			t.Errorf("Parse(%s) server error = %q, want it to contain %q", in, got, want)
		}
	}
	cfg, err := Parse([]byte(`{"mcpServers": {"s": {"type": "http", "url": "http://x", "wake": {"containers": ["db", "app_1.x"], "readyTimeoutSeconds": 30}}}}`), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	want := &Wake{Containers: []string{"db", "app_1.x"}, ReadyTimeout: 30 * time.Second}
	if diff := cmp.Diff(want, cfg.Servers["s"].Wake); diff != "" {
		t.Errorf("Wake mismatch (-want +got):\n%s", diff)
	}
}

// A container shared by two servers would be stopped under the second one
// when the first goes idle.
func TestWakeContainerBelongsToOneServer(t *testing.T) {
	cfg, err := Parse([]byte(`{"mcpServers": {
		"a": {"url": "http://x", "wake": {"containers": ["db", "browser"]}},
		"b": {"url": "http://y", "wake": {"containers": ["cache", "browser"]}},
		"c": {"url": "http://z", "wake": {"containers": ["cache"]}}
	}}`), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Servers["a"].Error; got != "" {
		t.Errorf("server a error = %q, want none", got)
	}
	if got := cfg.Servers["b"].Error; !strings.Contains(got, `"browser" is already used by server "a"`) {
		t.Errorf("server b error = %q, want a shared container error", got)
	}
	// b is out, so its other container is free for c.
	if got := cfg.Servers["c"].Error; got != "" {
		t.Errorf("server c error = %q, want none", got)
	}
}

func TestDiffWake(t *testing.T) {
	parse := func(js string) *Config {
		t.Helper()
		cfg, err := Parse([]byte(js), env(nil))
		if err != nil {
			t.Fatalf("Parse() error = %v", err)
		}
		return cfg
	}
	oldCfg := parse(`{"mcpServers": {
		"plain": {"url": "http://x"},
		"order": {"url": "http://x", "wake": {"containers": ["a", "b"]}},
		"idle": {"url": "http://x", "wake": {"containers": ["c"]}},
		"dropped": {"url": "http://x", "wake": {"containers": ["d"]}}
	}}`)
	newCfg := parse(`{"mcpServers": {
		"plain": {"url": "http://x", "wake": {"containers": ["e"]}},
		"order": {"url": "http://x", "wake": {"containers": ["b", "a"]}},
		"idle": {"url": "http://x", "wake": {"containers": ["c"], "idleMinutes": 5, "readyTimeoutSeconds": 10}},
		"dropped": {"url": "http://x"}
	}}`)
	want := []Change{
		{Name: "dropped", Kind: Restart, Fields: []string{"wake.containers"}},
		{Name: "idle", Kind: Update, Fields: []string{"wake"}},
		{Name: "order", Kind: Restart, Fields: []string{"wake.containers"}},
		{Name: "plain", Kind: Restart, Fields: []string{"wake.containers"}},
	}
	if diff := cmp.Diff(want, Diff(oldCfg, newCfg)); diff != "" {
		t.Errorf("Diff() mismatch (-want +got):\n%s", diff)
	}
	if oldCfg.Servers["order"].StartHash() == newCfg.Servers["order"].StartHash() {
		t.Error("StartHash() did not change with the container order")
	}
	// Servers without wake keep the hash they had before wake existed, so
	// stored tool snapshots stay valid after an upgrade.
	const before = "0777e627fda9e4facb781abd140a150784c886ebe6ad08e7df1056211f460dbb"
	if got := oldCfg.Servers["plain"].StartHash(); got != before {
		t.Errorf("StartHash() of a server without wake = %s, want %s", got, before)
	}
}

func TestUnlockFalseMeansUnlocked(t *testing.T) {
	cfg, _ := Parse([]byte(`{"mcpServers": {"s": {"command": "x", "unlock": false}}}`), env(nil))
	if s := cfg.Servers["s"]; s.Unlock != nil || s.Error != "" {
		t.Errorf("unlock:false = %+v, want no unlock and no error", s)
	}
}

func TestUnpinnedWarnings(t *testing.T) {
	tests := []struct {
		cmd  string
		args []string
		want bool
	}{
		{"npx", []string{"-y", "pkg"}, true},
		{"npx", []string{"-y", "pkg@latest"}, true},
		{"npx", []string{"-y", "@scope/pkg"}, true},
		{"npx", []string{"-y", "@scope/pkg@2.0.0"}, false},
		{"/usr/bin/npx", []string{"pkg@1"}, false},
		{"npx", []string{"-p", "pkg@1", "bin"}, false},
		{"uvx", []string{"--python", "3.13", "srv"}, true},
		{"uvx", []string{"--python", "3.13", "srv==1.0"}, false},
		{"uvx", []string{"--from", "git+https://example.test/x", "srv"}, false},
		{"uvx", []string{"srv@1.2"}, false},
		{"node", []string{"server.js"}, false},
	}
	for _, tt := range tests {
		got := len(unpinnedWarnings("s", tt.cmd, tt.args)) > 0
		if got != tt.want {
			t.Errorf("unpinnedWarnings(%q, %q) warned = %v, want %v", tt.cmd, tt.args, got, tt.want)
		}
	}
}

func TestDiff(t *testing.T) {
	parse := func(js string) *Config {
		t.Helper()
		cfg, err := Parse([]byte(js), env(map[string]string{"V": "1"}))
		if err != nil {
			t.Fatalf("Parse() error = %v", err)
		}
		return cfg
	}
	oldCfg := parse(`{"mcpServers": {
		"same": {"command": "a"},
		"args": {"command": "a", "args": ["1"]},
		"filter": {"command": "a"},
		"lock": {"command": "a"},
		"gone": {"command": "a"},
		"hdr": {"url": "http://x", "headers": {"A": "${V}"}}
	}}`)
	newCfg := parse(`{"mcpServers": {
		"same": {"command": "a"},
		"args": {"command": "a", "args": ["2"]},
		"filter": {"command": "a", "denyTools": ["x"], "description": "d"},
		"lock": {"command": "a", "unlock": true},
		"new": {"command": "a"},
		"hdr": {"url": "http://x", "headers": {"A": "2"}}
	}}`)
	want := []Change{
		{Name: "args", Kind: Restart, Fields: []string{"args"}},
		{Name: "filter", Kind: Update, Fields: []string{"denyTools", "description"}},
		{Name: "gone", Kind: Removed},
		{Name: "hdr", Kind: Restart, Fields: []string{"headers"}},
		{Name: "lock", Kind: Update, Fields: []string{"unlock"}},
		{Name: "new", Kind: Added},
	}
	if diff := cmp.Diff(want, Diff(oldCfg, newCfg)); diff != "" {
		t.Errorf("Diff() mismatch (-want +got):\n%s", diff)
	}
	if oldCfg.Servers["args"].StartHash() == newCfg.Servers["args"].StartHash() {
		t.Error("StartHash() did not change with args")
	}
	if oldCfg.Servers["filter"].StartHash() != newCfg.Servers["filter"].StartHash() {
		t.Error("StartHash() changed without a start parameter change")
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte(fixture))
	f.Add([]byte(`{"mcpServers": {"s": {"command": "${A:-b}", "unlock": {"tools": ["*"]}}}}`))
	f.Add([]byte(`{"mcpServers": {"s": {"command": "x"}, "t": {"url": "http://x/mcp"}}, "bots": {"b": {"servers": ["s"]}, "c": {"servers": []}}}`))
	f.Add([]byte(`{"mcpServers": {"s": {"command": "x"}}, "events": {"ops": {"url": "https://h.example/${A}", "secret": "${S}", "events": ["server_down"], "timeoutSeconds": 5, "retries": 2}}}`))
	f.Add([]byte(`{"mcpServers": {"s": {"command": "x"}}, "events": {"a": {"url": "http://127.0.0.1:9/x", "secret": "0123456789abcdef"}, "B": {"url": "http://h/x", "secret": "short"}, "c": 1}}`))
	f.Add([]byte(`{"mcpServers": {"s": {"type": "docker", "image": "a@` + testDigest + `", "user": "1000:2000", "cpus": 0.5, "memory": "1g", "network": "bridge"}}}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		cfg, err := Parse(data, env(map[string]string{"A": "secret-value", "S": "0123456789abcdef-secret-value"}))
		if err != nil {
			return
		}
		for _, s := range cfg.Servers {
			if s.Error == "" && s.Kind == "" {
				t.Errorf("server %q has no kind and no error", s.Name)
			}
			if strings.Contains(s.Error, "secret-value") {
				t.Errorf("server %q error leaks a resolved value", s.Name)
			}
		}
		for _, w := range cfg.Warnings {
			if strings.Contains(w, "secret-value") {
				t.Errorf("warning leaks a resolved value: %q", w)
			}
		}
		if cfg.Access == nil {
			t.Error("Access is nil")
		}
		// Every receiver that survived is safe to send to.
		seen := map[string]bool{}
		for _, r := range cfg.Events {
			if seen[r.Name] {
				t.Errorf("receiver %q twice", r.Name)
			}
			seen[r.Name] = true
			u, err := url.Parse(r.URL)
			if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
				t.Errorf("receiver %q has the unusable URL %q", r.Name, r.URL)
			} else if u.Scheme != "https" && (u.Scheme != "http" || !loopbackHost(u.Hostname())) {
				t.Errorf("receiver %q accepted the URL scheme %q for host %q", r.Name, u.Scheme, u.Hostname())
			}
			if len(r.Secret) < MinEventSecret {
				t.Errorf("receiver %q has a secret of %d characters", r.Name, len(r.Secret))
			}
			if r.Timeout <= 0 || r.Timeout > MaxEventTimeoutSeconds*time.Second || r.Retries < 0 || r.Retries > MaxEventRetries {
				t.Errorf("receiver %q has timeout %v and %d retries", r.Name, r.Timeout, r.Retries)
			}
			if !eventNamePattern.MatchString(r.Name) {
				t.Errorf("receiver name %q is not valid", r.Name)
			}
		}
	})
}

const testDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestParseSandbox(t *testing.T) {
	ok := map[string]Sandbox{
		`{"type": "docker", "image": "example/server@` + testDigest + `"}`:                           {Image: "example/server@" + testDigest, Network: "none", MemoryBytes: 512 << 20, User: "65534:65534", NanoCPUs: 1e9},
		`{"type": "docker", "image": "ghcr.io/org/app@` + testDigest + `", "network": "bridge"}`:     {Image: "ghcr.io/org/app@" + testDigest, Network: "bridge", MemoryBytes: 512 << 20, User: "65534:65534", NanoCPUs: 1e9},
		`{"type": "docker", "image": "localhost:5000/a/b@` + testDigest + `", "memory": "256m"}`:     {Image: "localhost:5000/a/b@" + testDigest, Network: "none", MemoryBytes: 256 << 20, User: "65534:65534", NanoCPUs: 1e9},
		`{"type": "docker", "image": "a@` + testDigest + `", "memory": "2G", "network": "none"}`:     {Image: "a@" + testDigest, Network: "none", MemoryBytes: 2 << 30, User: "65534:65534", NanoCPUs: 1e9},
		`{"type": "docker", "image": "a@` + testDigest + `", "args": ["--flag"], "env": {"K": "v"}}`: {Image: "a@" + testDigest, Network: "none", MemoryBytes: 512 << 20, User: "65534:65534", NanoCPUs: 1e9},
		`{"type": "docker", "image": "a@` + testDigest + `", "user": "1000"}`:                        {Image: "a@" + testDigest, Network: "none", MemoryBytes: 512 << 20, User: "1000", NanoCPUs: 1e9},
		`{"type": "docker", "image": "a@` + testDigest + `", "user": "1000:2000", "cpus": 0.5}`:      {Image: "a@" + testDigest, Network: "none", MemoryBytes: 512 << 20, User: "1000:2000", NanoCPUs: 5e8},
		`{"type": "docker", "image": "a@` + testDigest + `", "cpus": 4}`:                             {Image: "a@" + testDigest, Network: "none", MemoryBytes: 512 << 20, User: "65534:65534", NanoCPUs: 4e9},
	}
	for in, want := range ok {
		cfg, err := Parse([]byte(`{"mcpServers": {"s": `+in+`}}`), env(nil))
		if err != nil {
			t.Fatalf("Parse(%s) error = %v", in, err)
		}
		s := cfg.Servers["s"]
		if s.Error != "" || s.Kind != KindDocker || s.Sandbox == nil {
			t.Errorf("Parse(%s): kind %q, error %q, sandbox %v", in, s.Kind, s.Error, s.Sandbox)
			continue
		}
		if diff := cmp.Diff(want, *s.Sandbox); diff != "" {
			t.Errorf("Parse(%s) sandbox mismatch (-want +got):\n%s", in, diff)
		}
	}

	bad := map[string]string{
		`{"type": "docker", "image": "a@` + testDigest + `", "user": "0"}`:           "root",
		`{"type": "docker", "image": "a@` + testDigest + `", "user": "0:0"}`:         "root",
		`{"type": "docker", "image": "a@` + testDigest + `", "user": "1000:0"}`:      "root",
		`{"type": "docker", "image": "a@` + testDigest + `", "user": "root"}`:        "numeric",
		`{"type": "docker", "image": "a@` + testDigest + `", "user": ""}`:            "numeric",
		`{"type": "docker", "image": "a@` + testDigest + `", "user": "1000:"}`:       "numeric",
		`{"type": "docker", "image": "a@` + testDigest + `", "user": "99999999999"}`: "numeric",
		`{"type": "docker", "image": "a@` + testDigest + `", "user": "4294967296"}`:  "valid id",
		`{"type": "docker", "image": "a@` + testDigest + `", "cpus": 0}`:             "cpus",
		`{"type": "docker", "image": "a@` + testDigest + `", "cpus": -1}`:            "cpus",
		`{"type": "docker", "image": "a@` + testDigest + `", "cpus": 1000}`:          "cpus",
		`{"type": "docker", "image": "a@` + testDigest + `", "cpus": "1"}`:           "cpus",
		`{"type": "docker", "image": "a@` + testDigest + `", "cpus": null}`:          "cpus",
		`{"type": "docker"}`:                                                                "needs \"image\"",
		`{"type": "docker", "image": ""}`:                                                   "needs \"image\"",
		`{"type": "docker", "image": "example/server:latest"}`:                              "digest",
		`{"type": "docker", "image": "example/server"}`:                                     "digest",
		`{"type": "docker", "image": "example/server:1.2@` + testDigest + `"}`:              "digest",
		`{"type": "docker", "image": "Example/Server@` + testDigest + `"}`:                  "digest",
		`{"type": "docker", "image": "a@sha256:abc"}`:                                       "digest",
		`{"type": "docker", "image": "a@` + testDigest + `x"}`:                              "digest",
		`{"type": "docker", "image": "-x --privileged@` + testDigest + `"}`:                 "digest",
		`{"type": "docker", "image": "a@` + testDigest + `", "network": "host"}`:            "network",
		`{"type": "docker", "image": "a@` + testDigest + `", "network": "container:x"}`:     "network",
		`{"type": "docker", "image": "a@` + testDigest + `", "memory": "0m"}`:               "memory",
		`{"type": "docker", "image": "a@` + testDigest + `", "memory": "8m"}`:               "memory",
		`{"type": "docker", "image": "a@` + testDigest + `", "memory": "17g"}`:              "memory",
		`{"type": "docker", "image": "a@` + testDigest + `", "memory": "1.5g"}`:             "memory",
		`{"type": "docker", "image": "a@` + testDigest + `", "memory": "-1m"}`:              "memory",
		`{"type": "docker", "image": "a@` + testDigest + `", "memory": 512}`:                "memory",
		`{"type": "docker", "image": "a@` + testDigest + `", "command": "sh"}`:              "command",
		`{"type": "docker", "image": "a@` + testDigest + `", "url": "http://x"}`:            "url",
		`{"type": "docker", "image": "a@` + testDigest + `", "wake": {"containers":["c"]}}`: "wake",
		// The sandbox fields on other servers: fail closed.
		`{"command": "x", "image": "a@` + testDigest + `"}`: "needs type",
		`{"command": "x", "network": "none"}`:               "needs type",
		`{"url": "http://x", "memory": "256m"}`:             "needs type",
	}
	for in, want := range bad {
		cfg, err := Parse([]byte(`{"mcpServers": {"s": `+in+`}}`), env(nil))
		if err != nil {
			t.Fatalf("Parse(%s) error = %v", in, err)
		}
		if got := cfg.Servers["s"].Error; !strings.Contains(got, want) {
			t.Errorf("Parse(%s) server error = %q, want it to contain %q", in, got, want)
		}
	}
}

func TestSandboxChangesRestart(t *testing.T) {
	parse := func(extra string) *Config {
		cfg, err := Parse([]byte(`{"mcpServers": {"s": {"type": "docker", "image": "a@`+testDigest+`"`+extra+`}}}`), env(nil))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	base := parse("")
	if base.Servers["s"].StartHash() == "" {
		t.Fatal("no start hash")
	}
	for _, extra := range []string{`, "network": "bridge"`, `, "memory": "1g"`, `, "args": ["x"]`, `, "env": {"A": "b"}`} {
		changed := parse(extra)
		if base.Servers["s"].StartHash() == changed.Servers["s"].StartHash() {
			t.Errorf("start hash does not change for %s", extra)
		}
		got := Diff(base, changed)
		if len(got) != 1 || got[0].Kind != Restart {
			t.Errorf("Diff for %s = %+v, want one restart", extra, got)
		}
	}
	if got := Diff(base, parse("")); len(got) != 0 {
		t.Errorf("Diff of equal configs = %+v", got)
	}
}

func TestConflictsWithAppliesInPlace(t *testing.T) {
	parse := func(wake string) *Config {
		t.Helper()
		cfg, err := Parse([]byte(`{"mcpServers": {"s": {"url": "http://x", "wake": `+wake+`}}}`), env(nil))
		if err != nil {
			t.Fatalf("Parse() error = %v", err)
		}
		return cfg
	}
	oldCfg := parse(`{"containers": ["a"]}`)
	newCfg := parse(`{"containers": ["a"], "conflictsWith": ["b"]}`)
	if got := newCfg.Servers["s"].Wake.ConflictsWith; !slices.Equal(got, []string{"b"}) {
		t.Errorf("ConflictsWith = %q, want [b]", got)
	}
	want := []Change{{Name: "s", Kind: Update, Fields: []string{"wake"}}}
	if diff := cmp.Diff(want, Diff(oldCfg, newCfg)); diff != "" {
		t.Errorf("Diff() mismatch (-want +got):\n%s", diff)
	}
	if oldCfg.Servers["s"].StartHash() != newCfg.Servers["s"].StartHash() {
		t.Error("StartHash() changed with conflictsWith")
	}
}
