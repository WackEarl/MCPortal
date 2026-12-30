package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/store"
)

// extraCLI runs commands on a usable config and database, so that an argument
// that is ignored shows as exit code 0.
func extraCLI(t *testing.T) (db func() *store.Store, cli func(args ...string) (int, string, string)) {
	t.Helper()
	cfg := writeConfig(t, `{"mcpServers": {"mail": {"command": "x", "unlock": {"maxMinutes": 30}}}}`)
	data := filepath.Join(t.TempDir(), "data")
	getenv := func(k string) string {
		return map[string]string{"MCPORTAL_CONFIG": cfg, "MCPORTAL_DATA": data, "MCPORTAL_PACKAGES": filepath.Join(data, "packages")}[k]
	}
	db = func() *store.Store {
		t.Helper()
		s, err := store.Open(t.Context(), data, nil)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	cli = func(args ...string) (int, string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		code := run(t.Context(), args, strings.NewReader(""), &out, &errOut, getenv)
		return code, out.String(), errOut.String()
	}
	return db, cli
}

// Arguments that a command does not take are refused with a message, never
// ignored: "validate new.json" must not report the default config as fine.
func TestExtraArguments(t *testing.T) {
	_, cli := extraCLI(t)
	for _, args := range [][]string{{"validate"}, {"audit"}, {"packages", "list"}, {"version"}, {"--version"}, {"unlock", "list"}, {"pin", "list"}, {"access", "--bot", "alpha"}} {
		if code, _, errOut := cli(args...); code != 0 {
			t.Fatalf("mcportal %v = %d (%s), want 0", args, code, errOut)
		}
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"validate", "new.json"}, "--config FILE"},
		{[]string{"validate", "new.json", "--config", "x"}, "--config FILE"},
		{[]string{"audit", "new.json"}, "mcportal audit"},
		{[]string{"access", "--bot", "alpha", "new.json"}, accessUsage},
		{[]string{"packages", "list", "new.json"}, "mcportal packages list"},
		{[]string{"packages", "prune", "new.json"}, "mcportal packages prune"},
		{[]string{"parity", "--previous", "http://127.0.0.1:1", "--next", "http://127.0.0.1:1", "new.json"}, "mcportal parity"},
		{[]string{"pin", "list", "new.json"}, "mcportal pin list"},
		{[]string{"unlock", "list", "new.json"}, "mcportal unlock list"},
		{[]string{"unlock", "show", "id", "new.json"}, "mcportal unlock show"},
		{[]string{"unlock", "revoke", "new.json", "--server", "mail"}, "mcportal unlock revoke"},
		{[]string{"version", "new.json"}, "mcportal version"},
		{[]string{"--version", "new.json"}, "mcportal version"},
	} {
		code, out, errOut := cli(tc.args...)
		if code != 2 || out != "" || !strings.Contains(errOut, `unexpected argument "new.json"`) || !strings.Contains(errOut, tc.want) {
			t.Errorf("mcportal %v = %d, stdout %q, stderr %q; want 2, the argument and %q", tc.args, code, out, errOut, tc.want)
		}
	}
}

// An option that a subcommand of "unlock" does not use is refused: "revoke
// --tool X" ended the grants of every tool.
func TestExtraArgumentsUnlockOptions(t *testing.T) {
	open, cli := extraCLI(t)
	db := open()
	for _, tool := range []string{"send_mail", "read_mail"} {
		if _, err := db.GrantWindow(t.Context(), tool, "alpha", "mail", tool, time.Hour, "cli", "cli"); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	grants := func() int {
		t.Helper()
		db := open()
		defer db.Close()
		g, err := db.ListGrants(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return len(g)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"revoke", "--server", "mail", "--tool", "send_mail"}, "--tool"},
		{[]string{"revoke", "--server", "mail", "--tool", ""}, "--tool"},
		{[]string{"revoke", "--server", "mail", "--minutes", "5"}, "--minutes"},
		{[]string{"list", "--bot", "alpha"}, "--bot"},
		{[]string{"show", "id", "--server", "mail"}, "--server"},
		{[]string{"deny", "id", "--yes"}, "--yes"},
		{[]string{"grant", "id", "--tool", "send_mail", "--minutes", "5"}, "--tool"},
		{[]string{"grant", "--bot", "alpha", "--server", "mail", "--tool", "x", "--minutes", "5", "--yes"}, "--yes"},
	} {
		code, out, errOut := cli(append([]string{"unlock"}, tc.args...)...)
		if code != 2 || out != "" || !strings.Contains(errOut, "does not take "+tc.want+"\n") {
			t.Errorf("mcportal unlock %v = %d, stdout %q, stderr %q; want 2 and %s named", tc.args, code, out, errOut, tc.want)
		}
	}
	if n := grants(); n != 2 {
		t.Errorf("%d grants after the refused commands, want both", n)
	}
	if code, out, errOut := cli("unlock", "revoke", "--server", "mail", "--bot", "alpha"); code != 0 || grants() != 0 {
		t.Errorf("unlock revoke = %d, %q, %q, want both grants ended", code, out, errOut)
	}
}

func TestExtraArgumentsAuditLimit(t *testing.T) {
	_, cli := extraCLI(t)
	for _, n := range []string{"0", "-1"} {
		if code, out, errOut := cli("audit", "--limit", n); code != 2 || out != "" || !strings.Contains(errOut, "--limit must be at least 1") {
			t.Errorf("audit --limit %s = %d, %q, %q; want 2 and the reason", n, code, out, errOut)
		}
	}
	if code, _, errOut := cli("audit", "--limit", "1"); code != 0 {
		t.Errorf("audit --limit 1 = %d, %q, want 0", code, errOut)
	}
}

// The flag text says what --hash takes: the whole hash.
func TestExtraArgumentsHashHelp(t *testing.T) {
	_, cli := extraCLI(t)
	if _, _, errOut := cli("pin", "list", "--no-such-flag"); !strings.Contains(errOut, "all 64 digits") || strings.Contains(errOut, "at least 8") {
		t.Errorf("flag help of pin = %q, want the whole hash asked for", errOut)
	}
}
