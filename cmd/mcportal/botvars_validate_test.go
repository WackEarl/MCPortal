package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func validateVars(t *testing.T, cfg string, files map[string]string) (int, string) {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	path := writeConfig(t, strings.ReplaceAll(cfg, "DIR", dir))
	var out, errOut bytes.Buffer
	code := run(t.Context(), []string{"validate", "--config", path}, strings.NewReader(""), &out, &errOut, envOf(map[string]string{"MCPORTAL_SECRETS_DIR": dir}))
	return code, out.String()
}

const varsConfig = `{"mcpServers": {"vikunja": {"url": "http://UP/mcp?user=${bot.name}&team=${bot.label.team}",
	"headers": {"Authorization": "Bearer ${file:DIR/svc-${bot.name}.token}"}}},
	"roles": {"dev": {"servers": {"allow": ["vikunja"]}, "labels": {"team": "dev"}}},
	"bots": {"gary": {"role": "dev"}, "cody": {"role": "dev"}, "hiwy": {"role": "dev", "labels": {"team": "helfer"}}}}`

// A template is ok, with a note, and says how many bots of the config resolve
// to how many instances.
func TestBotVarsValidateTemplate(t *testing.T) {
	code, out := validateVars(t, varsConfig, map[string]string{"svc-gary.token": "a", "svc-cody.token": "b", "svc-hiwy.token": "c"})
	if code != 0 {
		t.Fatalf("validate = %d:\n%s", code, out)
	}
	for _, want := range []string{"ok      vikunja (http, template)", `warning server "vikunja" is a template: 3 bots resolve to 3 instances`} {
		if !strings.Contains(out, want) {
			t.Errorf("output has no %q:\n%s", want, out)
		}
	}
}

// A file that is missing for one bot is named (never a value) and is no error
// of the config: the bot's instance fails when it is called.
func TestBotVarsValidateMissingFile(t *testing.T) {
	code, out := validateVars(t, varsConfig, map[string]string{"svc-gary.token": "SECRET-a", "svc-cody.token": "SECRET-b"})
	if code != 0 {
		t.Fatalf("validate = %d:\n%s", code, out)
	}
	if !strings.Contains(out, "bot hiwy") || !strings.Contains(out, "svc-hiwy.token") || strings.Contains(out, "SECRET") {
		t.Errorf("output:\n%s", out)
	}
}

func TestBotVarsValidateHostError(t *testing.T) {
	code, out := validateVars(t, `{"mcpServers": {"s": {"url": "http://${bot.name}.example/mcp"}}}`, nil)
	if code != 1 || !strings.Contains(out, "error   s: ") {
		t.Errorf("validate = %d:\n%s", code, out)
	}
}
