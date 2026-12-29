package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStrictConfigValidate(t *testing.T) {
	for name, tc := range map[string]struct {
		config string
		code   int
		want   []string
	}{
		"unlock":     {`{"mcpServers": {"s": {"command": "x", "unlock": {"tools": ["*_delete"]}}}}`, 1, []string{`error   s: unlock: "tools" holds`}},
		"denyTools":  {`{"mcpServers": {"s": {"command": "x", "denyTools": ["*_delete"]}}}`, 1, []string{`error   s: field "denyTools" holds`}},
		"allowTools": {`{"mcpServers": {"s": {"command": "x", "allowTools": []}}}`, 1, []string{`error   s: field "allowTools" must not be empty`}},
		"servers.deny": {`{"mcpServers": {"smtp": {"command": "x"}}, "roles": {"r": {"servers": {"allow": ["smtp"], "deny": ["smpt"]}}},
			"bots": {"b": {"role": "r", "servers": {"deny": ["smpt"]}}}}`, 0, []string{
			`warning roles.r: "servers.deny": "smpt" matches no server`, `warning bots.b: "servers.deny": "smpt" matches no server`,
		}},
	} {
		code, out, errOut := runCLI(t, "validate", "--config", writeConfig(t, tc.config))
		if code != tc.code {
			t.Errorf("%s: validate = %d, want %d (%s)", name, code, tc.code, errOut)
		}
		for _, want := range tc.want {
			if !strings.Contains(out, want) {
				t.Errorf("%s: output does not contain %q:\n%s", name, want, out)
			}
		}
	}
}

func TestStrictConfigEmptyFile(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	getenv := func(k string) string {
		if k == "MCPORTAL_CHILD_UID_FILE" || k == "TOKEN_FILE" {
			return empty
		}
		return ""
	}
	var out, errOut bytes.Buffer
	code := run(t.Context(), []string{"validate", "--config", writeConfig(t, `{"mcpServers": {}}`)}, strings.NewReader(""), &out, &errOut, getenv)
	if code != 2 || errOut.String() != "settings: MCPORTAL_CHILD_UID_FILE: the file is empty\n" {
		t.Errorf("validate = %d, %q", code, errOut.String())
	}
	// The tokens of "mcportal parity" are read by a function of their own.
	if v, err := secretEnv(getenv, "TOKEN"); v != "" || err == nil || err.Error() != "TOKEN_FILE: the file is empty" {
		t.Errorf("secretEnv = %q, %v", v, err)
	}
}
