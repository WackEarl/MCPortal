package config

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The Docker Compose example of MCPortal and approk (examples/approk) is
// checked with the project's own loaders, so that a change of the
// configuration format or of the settings breaks the test instead of the
// example in silence. The compose file itself is YAML, which the standard
// library does not read; the few keys that matter are picked out by line.

const approkExampleDir = "../../examples/approk"

func readExample(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(approkExampleDir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// yamlBlock returns the lines of the block that starts at the line key
// (for example "  mcportal:") up to the next line at the same or a smaller
// indentation.
func yamlBlock(text, key string) []string {
	lines := strings.Split(text, "\n")
	indent := len(key) - len(strings.TrimLeft(key, " "))
	for i, l := range lines {
		if strings.TrimRight(l, " ") != key {
			continue
		}
		var out []string
		for _, m := range lines[i+1:] {
			if strings.TrimSpace(m) == "" {
				continue
			}
			if len(m)-len(strings.TrimLeft(m, " ")) <= indent {
				break
			}
			out = append(out, m)
		}
		return out
	}
	return nil
}

var envLine = regexp.MustCompile(`^\s+([A-Z][A-Z0-9_]*):\s*(.*?)\s*$`)

func envOf(lines []string) map[string]string {
	env := map[string]string{}
	for _, l := range lines {
		if m := envLine.FindStringSubmatch(l); m != nil {
			env[m[1]] = strings.Trim(m[2], `"'`)
		}
	}
	return env
}

func TestApprokExampleMCPConfigLoads(t *testing.T) {
	cfg, err := Parse([]byte(readExample(t, "mcp.json")), func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Warnings) != 0 {
		t.Errorf("warnings: %q", cfg.Warnings)
	}
	if !cfg.HasUnlock() {
		t.Error("the example has no locked server, so there is nothing to approve")
	}
	for name, s := range cfg.Servers {
		if s.Error != "" {
			t.Errorf("server %s: %s", name, s.Error)
		}
	}
}

func TestApprokExampleSettingsLoad(t *testing.T) {
	compose := readExample(t, "docker-compose.yml")
	service := yamlBlock(compose, "  mcportal:")
	if service == nil {
		t.Fatal("no mcportal service")
	}
	envLines := yamlBlock(strings.Join(service, "\n"), "    environment:")
	// The optional callback secret is commented out. Enabling it means
	// removing the comment marker.
	enabled := make([]string, len(envLines))
	commented := 0
	for i, l := range envLines {
		if strings.HasPrefix(strings.TrimSpace(l), "# MCPORTAL_") {
			commented++
			l = strings.Replace(l, "# ", "", 1)
		}
		enabled[i] = l
	}
	if commented != 1 {
		t.Fatalf("%d commented environment lines, want the optional callback secret", commented)
	}

	for _, tc := range []struct {
		name     string
		lines    []string
		callback bool
	}{
		{"polling", envLines, false},
		{"with callbacks", enabled, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := envOf(tc.lines)
			dir := t.TempDir()
			get := func(name string) string {
				v, ok := env[name]
				if !ok {
					return ""
				}
				if strings.HasSuffix(name, "_FILE") {
					if !strings.HasPrefix(v, "/run/secrets/") {
						t.Errorf("%s = %q, want a path under /run/secrets", name, v)
					}
					p := filepath.Join(dir, strings.TrimPrefix(v, "/run/secrets/"))
					if err := os.WriteFile(p, []byte("0123456789abcdef0123456789abcdef\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					return p
				}
				return v
			}
			s, err := LoadSettings(get)
			if err != nil {
				t.Fatal(err)
			}
			if s.ApprokURL != "http://approk:8080" {
				t.Errorf("ApprokURL = %q, want http://approk:8080 (the service name and port of approk)", s.ApprokURL)
			}
			if s.ApprokToken == "" {
				t.Error("the approk client token is not read from its file")
			}
			if s.ApprokAction != "mcportal-unlock" {
				t.Errorf("ApprokAction = %q", s.ApprokAction)
			}
			if got := s.ApprokCallbackSecret != ""; got != tc.callback {
				t.Errorf("callback secret set = %v, want %v", got, tc.callback)
			}
			if s.SecretKey == "" {
				t.Error("MCPORTAL_SECRET_KEY is not read from its file")
			}
			for name, want := range map[string]string{
				"MCPORTAL_SECRET_KEY_FILE":             "/run/secrets/mcportal_secret_key",
				"MCPORTAL_APPROK_TOKEN_FILE":           "/run/secrets/approk_client_token",
				"MCPORTAL_APPROK_CALLBACK_SECRET_FILE": "/run/secrets/approk_callback_secret",
			} {
				if got, ok := env[name]; ok && got != want {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
			}
		})
	}
}

func TestApprokExampleComposeWiring(t *testing.T) {
	compose := readExample(t, "docker-compose.yml")
	for _, want := range []string{
		"image: ghcr.io/wackearl/mcportal:${MCPORTAL_VERSION:?",
		"image: ghcr.io/wackearl/approk:${APPROK_VERSION:?",
		"APPROK_BOOTSTRAP_PASSWORD_FILE: /run/secrets/approk_bootstrap_password",
		"APPROK_SECRET_KEY_FILE: /run/secrets/approk_secret_key",
		"- ./approk.yaml:/config/config.yaml:ro",
		"- ./actions:/actions:ro",
		"- ./mcp.json:/config/mcp.json:ro",
	} {
		if !strings.Contains(compose, want) {
			t.Errorf("docker-compose.yml lacks %q", want)
		}
	}
	// The plain variable is gone from approk; only the file form may appear.
	if strings.Contains(strings.ReplaceAll(compose, "APPROK_BOOTSTRAP_PASSWORD_FILE", ""), "APPROK_BOOTSTRAP_PASSWORD") {
		t.Error("docker-compose.yml uses the removed APPROK_BOOTSTRAP_PASSWORD")
	}
	// Every secret a *_FILE variable names is mounted, and every mounted
	// secret has a source file.
	mounted := map[string]bool{}
	for _, l := range yamlBlock(compose, "secrets:") {
		mounted[strings.TrimSuffix(strings.TrimSpace(l), ":")] = true
	}
	for _, m := range regexp.MustCompile(`/run/secrets/([a-z_]+)`).FindAllStringSubmatch(compose, -1) {
		if !mounted[m[1]] && !strings.Contains(compose, "# - "+m[1]) {
			t.Errorf("secret %s is read but not listed under a service's secrets", m[1])
		}
		if !strings.Contains(compose, "file: ./secrets/"+m[1]) {
			t.Errorf("secret %s has no file: ./secrets/%s", m[1], m[1])
		}
	}
	for _, svc := range []string{"  mcportal:", "  approk:"} {
		if !strings.Contains(strings.Join(yamlBlock(compose, svc), "\n"), "networks: [backend]") {
			t.Errorf("service %s is not on the backend network", strings.TrimSpace(svc))
		}
	}

	approk := readExample(t, "approk.yaml")
	for _, want := range []string{`listen: ":8080"`, "actions: /actions", "base_url: \"http://mcportal:8080\"", "path: /livez", "read_only: true"} {
		if !strings.Contains(approk, want) {
			t.Errorf("approk.yaml lacks %q", want)
		}
	}
}

func TestApprokExampleActionMatchesDocs(t *testing.T) {
	doc, err := os.ReadFile("../../docs/approk.md")
	if err != nil {
		t.Fatal(err)
	}
	blocks := regexp.MustCompile("(?s)```yaml\n(.*?)```").FindAllStringSubmatch(string(doc), -1)
	if len(blocks) < 2 {
		t.Fatal("docs/approk.md has no yaml blocks")
	}
	if got := readExample(t, "actions/mcportal-unlock.yaml"); got != blocks[0][1] {
		t.Error("examples/approk/actions/mcportal-unlock.yaml differs from the action in docs/approk.md")
	}
	for _, link := range []string{"../examples/approk/docker-compose.yml", "../examples/approk/mcp.json", "../examples/approk/approk.yaml", "../examples/approk/actions/mcportal-unlock.yaml"} {
		if !strings.Contains(string(doc), "("+link+")") {
			t.Errorf("docs/approk.md does not link %s", link)
		}
		if _, err := os.Stat(filepath.Join("../../docs", link)); err != nil {
			t.Errorf("linked file missing: %v", err)
		}
	}
}
