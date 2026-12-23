package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var hiwyVars = BotVars{Name: "hiwy", Role: "helper", Labels: map[string]string{"team": "helfer"}}

// parseServerJSON parses one server (given as its JSON fields) with the files
// below dir as secrets.
func parseServerJSON(t *testing.T, dir, fields string, env map[string]string) *Server {
	t.Helper()
	cfg, err := Parse([]byte(`{"mcpServers": {"s": {`+fields+`}}}`), envFn(env), WithSecretsDir(dir))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	return cfg.Servers["s"]
}

func envFn(m map[string]string) LookupFunc {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

const specServer = `"url": "http://UP/mcp?user=${bot.name}&team=${bot.label.team}&role=${bot.role}",
	"headers": {"Authorization": "Bearer ${file:DIR/svc-${bot.name}.token}", "X-Tier": "${bot.label.tier:-none}"}`

func writeSecret(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The example of the ticket: the server is a template, and for a bot it is
// resolved from the token and the config only.
func TestBotVarsResolve(t *testing.T) {
	dir := t.TempDir()
	writeSecret(t, dir, "svc-hiwy.token", "tok-hiwy\n")
	writeSecret(t, dir, "svc-gary.token", "tok-gary\n")
	s := parseServerJSON(t, dir, strings.ReplaceAll(specServer, "DIR", dir), nil)
	if s.Error != "" {
		t.Fatalf("template has an error: %s", s.Error)
	}
	if !s.PerBot {
		t.Fatal("server with ${bot.} references is not a template")
	}
	got, files, err := s.ForBot(hiwyVars)
	if err != nil {
		t.Fatalf("ForBot() error = %v", err)
	}
	if want := "http://UP/mcp?user=hiwy&team=helfer&role=helper"; got.URL != want {
		t.Errorf("URL = %q, want %q", got.URL, want)
	}
	if got.Headers["Authorization"] != "Bearer tok-hiwy" || got.Headers["X-Tier"] != "none" {
		t.Errorf("headers = %v", got.Headers)
	}
	if len(files) != 1 || files[0].Path != filepath.Join(dir, "svc-hiwy.token") {
		t.Errorf("files = %+v, want the one file of hiwy", files)
	}
	if got.PerBot || got.StartHash() == "" || got.StartHash() == s.StartHash() {
		t.Errorf("instance: PerBot=%v hash=%q template hash=%q", got.PerBot, got.StartHash(), s.StartHash())
	}
	// The template itself is not touched.
	if !strings.Contains(s.URL, "${bot.name}") {
		t.Errorf("template URL changed: %q", s.URL)
	}
	gary := BotVars{Name: "gary", Role: "dev", Labels: map[string]string{"team": "dev", "tier": "gold"}}
	g, _, err := s.ForBot(gary)
	if err != nil || g.URL != "http://UP/mcp?user=gary&team=dev&role=dev" || g.Headers["Authorization"] != "Bearer tok-gary" || g.Headers["X-Tier"] != "gold" {
		t.Errorf("gary: %+v, %v", g, err)
	}
}

// Bots with the same resolved parameters have the same hash (one session), a
// bot with other values has its own.
func TestBotVarsSameHash(t *testing.T) {
	dir := t.TempDir()
	writeSecret(t, dir, "shared.token", "tok")
	s := parseServerJSON(t, dir, `"url": "http://UP/mcp?team=${bot.label.team}", "headers": {"Authorization": "Bearer ${file:`+dir+`/shared.token}"}`, nil)
	a, _, errA := s.ForBot(BotVars{Name: "gary", Labels: map[string]string{"team": "x"}})
	b, _, errB := s.ForBot(BotVars{Name: "cody", Labels: map[string]string{"team": "x"}})
	c, _, errC := s.ForBot(BotVars{Name: "hiwy", Labels: map[string]string{"team": "y"}})
	if errA != nil || errB != nil || errC != nil {
		t.Fatal(errA, errB, errC)
	}
	if a.StartHash() != b.StartHash() || a.StartHash() == c.StartHash() {
		t.Errorf("hashes: gary %s cody %s hiwy %s", a.StartHash(), b.StartHash(), c.StartHash())
	}
}

func TestBotVarsNotATemplate(t *testing.T) {
	s := parseServerJSON(t, t.TempDir(), `"url": "http://UP/mcp", "headers": {"X": "$${bot.name}"}`, nil)
	if s.Error != "" || s.PerBot {
		t.Fatalf("error %q, PerBot %v", s.Error, s.PerBot)
	}
	if s.Headers["X"] != "${bot.name}" {
		t.Errorf("escape: %q", s.Headers["X"])
	}
	if _, _, err := s.ForBot(hiwyVars); err == nil {
		t.Error("ForBot of a server that is no template has no error")
	}
}

// The syntax: what is one reference and what is an error of the server.
func TestBotVarsCannotSyntax(t *testing.T) {
	for name, url := range map[string]string{
		"unknown namespace":   "http://UP/${bot.xyz}",
		"secret":              "http://UP/${bot.secret}",
		"unterminated":        "http://UP/${bot.name",
		"empty label":         "http://UP/${bot.label.}",
		"label key uppercase": "http://UP/${bot.label.Team}",
		"label key name":      "http://UP/${bot.label.name:-x}",
		"default bad":         "http://UP/${bot.label.team:-A.B}",
		"default empty":       "http://UP/${bot.label.team:-}",
		"nested":              "http://UP/${bot.label.team:-${bot.name}}",
		"name with default":   "http://UP/${bot.name:-x}",
		"bot alone":           "http://UP/${bot.}",
	} {
		s := parseServerJSON(t, t.TempDir(), `"url": "`+url+`"`, nil)
		if s.Error == "" {
			t.Errorf("%s: no error", name)
		}
		if strings.Contains(s.Error, "xyz") {
			t.Errorf("%s: error names what was typed: %q", name, s.Error)
		}
	}
}

// A reference to a label that the bot lacks is an error of that instance, and
// the message names the label's key and no value.
func TestBotVarsMissingLabel(t *testing.T) {
	s := parseServerJSON(t, t.TempDir(), `"url": "http://UP/${bot.label.fehlt}"`, nil)
	if s.Error != "" {
		t.Fatalf("template: %s", s.Error)
	}
	_, _, err := s.ForBot(hiwyVars)
	if err == nil || !strings.Contains(err.Error(), "fehlt") || strings.Contains(err.Error(), "hiwy") || strings.Contains(err.Error(), "helfer") {
		t.Errorf("error = %v", err)
	}
}

// The target of the connection is fixed: no reference in the scheme, host, port
// or user information.
func TestBotVarsCannotReachTheHost(t *testing.T) {
	for name, url := range map[string]string{
		"host":      "http://${bot.name}.example/mcp",
		"host part": "http://srv-${bot.label.team}:8080/mcp",
		"port":      "http://UP:${bot.label.team}/mcp",
		"userinfo":  "http://${bot.name}:pw@UP/mcp",
		"scheme":    "${bot.name}://UP/mcp",
		"all":       "${bot.name}",
		"no path":   "http://UP${bot.name}",
		"no slash":  "http://UP:80${bot.name}",
		// A default that holds a delimiter must not end the authority early
		// (the environment variable can supply it).
		"default slash":    "http://h${V:-/}${bot.name}",
		"default query":    "http://h${V:-?}${bot.name}",
		"default fragment": "http://h${V:-#}${bot.name}",
		"file block":       "http://h${file:/a/b}${bot.name}",
	} {
		if s := parseServerJSON(t, t.TempDir(), `"url": "`+url+`"`, nil); s.Error == "" || s.PerBot {
			t.Errorf("%s: error %q, PerBot %v", name, s.Error, s.PerBot)
		}
	}
	// Path, query and fragment are fine.
	for name, url := range map[string]string{
		"path":                  "http://UP/${bot.name}/mcp",
		"query":                 "http://UP?u=${bot.name}",
		"fragment":              "http://UP#${bot.name}",
		"escaped":               "http://UP$${bot.name}/mcp",
		"block before the path": "http://UP/${V:-x}/${bot.name}",
	} {
		if s := parseServerJSON(t, t.TempDir(), `"url": "`+url+`"`, nil); s.Error != "" {
			t.Errorf("%s: error %q", name, s.Error)
		}
	}
}

// Fields that take no bot variable put the server out of service; the others
// still run.
func TestBotVarsCannotInOtherFields(t *testing.T) {
	ref := "${bot.name}"
	digest := "@sha256:" + strings.Repeat("a", 64)
	for name, fields := range map[string]string{
		"command":       `"command": "x-` + ref + `"`,
		"args":          `"command": "x", "args": ["` + ref + `"]`,
		"env":           `"command": "x", "env": {"A": "` + ref + `"}`,
		"env name":      `"command": "x", "env": {"` + ref + `": "v"}`,
		"header name":   `"url": "http://UP/mcp", "headers": {"X-` + ref + `": "v"}`,
		"image":         `"type": "docker", "image": "img` + ref + digest + `"`,
		"package":       `"package": "pkg-` + ref + `"`,
		"bin":           `"package": "pkg@1.0.0", "bin": "` + ref + `"`,
		"description":   `"command": "x", "description": "` + ref + `"`,
		"wake":          `"url": "http://UP/${bot.name}", "wake": {"containers": ["c1"]}`,
		"wake names":    `"url": "http://UP/mcp", "wake": {"containers": ["` + ref + `"]}`,
		"stdio headers": `"command": "x", "headers": {"X": "` + ref + `"}`,
		"allowTools":    `"url": "http://UP/mcp", "allowTools": ["x-` + ref + `"]`,
		"denyTools":     `"url": "http://UP/mcp", "denyTools": ["` + ref + `"]`,
		"unlock tools":  `"url": "http://UP/mcp", "unlock": {"tools": ["` + ref + `"]}`,
		"unlock rules":  `"url": "http://UP/mcp", "unlock": {"rules": [{"tools": ["` + ref + `"], "when": [{"arg": "/p", "exists": true}]}]}`,
		"rateLimit":     `"url": "http://UP/mcp", "rateLimit": {"x-` + ref + `": {"calls": 1, "perMinutes": 1}}`,
	} {
		cfg, err := Parse([]byte(`{"mcpServers": {"s": {`+fields+`}, "ok": {"command": "y"}}}`), envFn(nil), WithSecretsDir(t.TempDir()))
		if err != nil {
			t.Errorf("%s: Parse() error = %v", name, err)
			continue
		}
		if cfg.Servers["s"].Error == "" || cfg.Servers["s"].PerBot {
			t.Errorf("%s: error %q, PerBot %v", name, cfg.Servers["s"].Error, cfg.Servers["s"].PerBot)
		}
		if cfg.Servers["ok"].Error != "" {
			t.Errorf("%s: another server is in error", name)
		}
	}
}

// "$${bot.name}" stays literal, a value is not expanded again, and an
// environment variable cannot shadow a bot variable.
func TestBotVarsCannotEscapeOrShadow(t *testing.T) {
	dir := t.TempDir()
	s := parseServerJSON(t, dir, `"url": "http://UP/${bot.name}/$${bot.name}/$$${bot.name}", "headers": {"X": "${bot.label.team}:$${bot.label.team}"}`,
		map[string]string{"bot.name": "evil", "name": "evil"})
	if s.Error != "" {
		t.Fatal(s.Error)
	}
	got, _, err := s.ForBot(hiwyVars)
	if err != nil {
		t.Fatal(err)
	}
	// "$$${bot.name}" is "$" followed by the literal "${", as before.
	if want := "http://UP/hiwy/${bot.name}/$${bot.name}"; got.URL != want {
		t.Errorf("URL = %q, want %q", got.URL, want)
	}
	if got.Headers["X"] != "helfer:${bot.label.team}" {
		t.Errorf("header = %q", got.Headers["X"])
	}
	// A value that looks like a reference is not expanded.
	bad := BotVars{Name: "hiwy", Labels: map[string]string{"team": "${HOME}"}}
	if _, _, err := s.ForBot(bad); err == nil {
		t.Error("a label value with ${ is accepted")
	}
}

// The values are checked again when the template is resolved, so a value that
// came past the config check (a bug) cannot leave the secrets directory.
func TestBotVarsCannotLeaveTheSecretsDir(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	writeSecret(t, dir, "outside.token", "outside")
	writeSecret(t, sub, "x.token", "inside")
	s := parseServerJSON(t, sub, `"url": "http://UP/mcp", "headers": {"Authorization": "${file:`+sub+`/${bot.name}.token}"}`, nil)
	if s.Error != "" {
		t.Fatal(s.Error)
	}
	for _, name := range []string{"../outside", "x/../x", "..", ".", "a/b", "x.", "X", "", "a b", "a\r\nb", "${HOME}", strings.Repeat("a", 65), "a%2e", "a*"} {
		if got, _, err := s.ForBot(BotVars{Name: name}); err == nil {
			t.Errorf("name %q resolved to %v", name, got.Headers)
		}
	}
	for _, v := range []string{"../x", "a.b", "a/b", "", "A", "$", "{"} {
		if _, _, err := s.ForBot(BotVars{Name: "x", Labels: map[string]string{"k": v}}); err == nil || !strings.Contains(err.Error(), "label") {
			t.Errorf("label %q: error = %v", v, err)
		}
	}
	if got, _, err := s.ForBot(BotVars{Name: "x"}); err != nil || got.Headers["Authorization"] != "inside" {
		t.Errorf("the plain case: %v, %v", got, err)
	}
	// A role with a bad value is refused as well.
	if _, _, err := s.ForBot(BotVars{Name: "x", Role: "../y"}); err == nil {
		t.Error("a role with .. is accepted")
	}
}

// Errors and the template carry no value of a file, an environment variable or
// a label.
func TestBotVarsCannotLeakValues(t *testing.T) {
	dir := t.TempDir()
	writeSecret(t, dir, "svc-hiwy.token", "tok-SECRET")
	s := parseServerJSON(t, dir, `"url": "http://UP/${bot.label.team}/${NOPE}", "headers": {"A": "${file:`+dir+`/svc-${bot.name}.token} "}`, map[string]string{})
	if s.Error == "" || strings.Contains(s.Error, "SECRET") {
		t.Fatalf("a missing environment variable is an error at load: %q", s.Error)
	}
	t.Logf("error: %s", s.Error)
	s = parseServerJSON(t, dir, `"url": "http://UP/${bot.label.team}", "headers": {"A": "${file:`+dir+`/svc-${bot.name}.token} "}`, nil)
	_, _, err := s.ForBot(hiwyVars)
	if err == nil {
		t.Fatal("a header with a trailing space from a secret file is accepted")
	}
	for _, secret := range []string{"SECRET", "helfer", "hiwy"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error %q has %q", err, secret)
		}
	}
}

// A missing file of one bot is an error of that bot's instance only.
func TestBotVarsMissingFile(t *testing.T) {
	dir := t.TempDir()
	writeSecret(t, dir, "svc-gary.token", "tok")
	s := parseServerJSON(t, dir, `"url": "http://UP/mcp", "headers": {"A": "${file:`+dir+`/svc-${bot.name}.token}"}`, nil)
	if s.Error != "" {
		t.Fatalf("a missing file of some bot is no error of the server: %s", s.Error)
	}
	if _, _, err := s.ForBot(BotVars{Name: "gary"}); err != nil {
		t.Errorf("gary: %v", err)
	}
	_, files, err := s.ForBot(BotVars{Name: "hiwy"})
	if err == nil || !strings.Contains(err.Error(), "svc-hiwy.token") {
		t.Errorf("hiwy: error = %v", err)
	}
	// The failed file is still named, so that a file that appears later is noticed.
	if len(files) != 1 || files[0].Failure != failNotFound {
		t.Errorf("files = %+v", files)
	}
	// A path outside the secrets directory cannot be reached with any value.
	out := parseServerJSON(t, dir, `"url": "http://UP/mcp", "headers": {"A": "${file:/etc/${bot.name}}"}`, nil)
	if _, _, err := out.ForBot(BotVars{Name: "passwd"}); err == nil {
		t.Error("a file outside the secrets directory is read")
	}
}
