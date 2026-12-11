package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

const readableConfigWarning = "readable by every user (mode 0444)"

// A config file that every user can read gives the stdio servers the secrets
// of all servers: serve warns at startup and still starts.
func TestServeWarnsAboutAReadableConfig(t *testing.T) {
	cfg := writeConfig(t, `{"mcpServers": {"a": {"command": "x"}}}`)
	if out := serveStderr(t, cfg); strings.Contains(out, "config file") {
		t.Errorf("serve warned about a 0600 config file:\n%s", out)
	}
	if err := os.Chmod(cfg, 0o444); err != nil {
		t.Fatal(err)
	}
	out := serveStderr(t, cfg)
	for _, want := range []string{readableConfigWarning, "chown root:root and chmod 600"} {
		if !strings.Contains(out, want) {
			t.Errorf("serve did not warn about the readable config (missing %q):\n%s", want, out)
		}
	}
}

// validate lists the same warning and counts it, but it is not an error.
func TestValidateWarnsAboutAReadableConfig(t *testing.T) {
	path := writeConfig(t, `{"mcpServers": {"a": {"command": "x"}}}`)
	var out, errOut bytes.Buffer
	if code := run(t.Context(), []string{"validate", "--config", path}, strings.NewReader(""), &out, &errOut, envOf(nil)); code != 0 || !strings.Contains(out.String(), "1 servers, 0 warnings") {
		t.Fatalf("validate(0600) = %d, want 0 and no warning:\n%s", code, out.String())
	}
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	code := run(t.Context(), []string{"validate", "--config", path}, strings.NewReader(""), &out, &errOut, envOf(nil))
	if code != 0 {
		t.Errorf("validate(0444) = %d, want 0: a readable file is a warning, not an error", code)
	}
	for _, want := range []string{"warning config file " + path, readableConfigWarning, "1 servers, 1 warnings"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("validate(0444) output does not contain %q:\n%s", want, out.String())
		}
	}
}
