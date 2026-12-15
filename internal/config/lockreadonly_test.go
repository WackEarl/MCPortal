package config

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func parseUnlockServer(t *testing.T, unlock string) *Server {
	t.Helper()
	cfg, err := Parse([]byte(`{"mcpServers": {"s": {"command": "x", "unlock": `+unlock+`}}}`), env(nil))
	if err != nil {
		t.Fatalf("Parse(%s) error = %v", unlock, err)
	}
	return cfg.Servers["s"]
}

func TestLockUnlessReadOnlyParse(t *testing.T) {
	tests := []struct {
		unlock string
		want   *Unlock
	}{
		// Off by default: the settings of an existing installation do not change.
		{`true`, &Unlock{Tools: []string{"*"}, MaxMinutes: 240}},
		{`{}`, &Unlock{Tools: []string{"*"}, MaxMinutes: 240}},
		{`{"tools": ["send_*"]}`, &Unlock{Tools: []string{"send_*"}, MaxMinutes: 240}},
		{`{"lockUnlessReadOnly": false}`, &Unlock{Tools: []string{"*"}, MaxMinutes: 240}},
		{`{"lockUnlessReadOnly": null}`, &Unlock{Tools: []string{"*"}, MaxMinutes: 240}},
		{`{"lockUnlessReadOnly": false, "tools": ["a"]}`, &Unlock{Tools: []string{"a"}, MaxMinutes: 240}},
		// On without "tools": the option is the whole rule.
		{`{"lockUnlessReadOnly": true}`, &Unlock{LockUnlessReadOnly: true, MaxMinutes: 240}},
		{`{"lockUnlessReadOnly": true, "maxMinutes": 30}`, &Unlock{LockUnlessReadOnly: true, MaxMinutes: 30}},
		// On with "tools": both apply.
		{`{"lockUnlessReadOnly": true, "tools": ["delete_*"]}`, &Unlock{LockUnlessReadOnly: true, Tools: []string{"delete_*"}, MaxMinutes: 240}},
	}
	for _, tc := range tests {
		s := parseUnlockServer(t, tc.unlock)
		if s.Error != "" {
			t.Errorf("unlock %s: Error = %q, want none", tc.unlock, s.Error)
			continue
		}
		if diff := cmp.Diff(tc.want, s.Unlock); diff != "" {
			t.Errorf("unlock %s mismatch (-want +got):\n%s", tc.unlock, diff)
		}
	}
}

// A mistake in the option puts the server out of service (fail closed): it
// never leaves the server with fewer locks than the operator meant.
func TestLockUnlessReadOnlyParseErrors(t *testing.T) {
	for _, unlock := range []string{
		`{"lockUnlessReadOnly": "yes"}`,
		`{"lockUnlessReadOnly": 1}`,
		`{"lockUnlessReadOnly": []}`,
		`{"lockUnlessReadOnly": true, "tools": []}`,
		`{"lockUnlessRead": true}`,
		`{"lockUnlessReadOnly": true, "tool": ["*"]}`,
	} {
		s := parseUnlockServer(t, unlock)
		if !strings.Contains(s.Error, "unlock") || s.Unlock != nil {
			t.Errorf("unlock %s: Error = %q, Unlock = %+v, want a config error that names unlock", unlock, s.Error, s.Unlock)
		}
	}
}

func TestLockedWithReadOnlyHint(t *testing.T) {
	tests := []struct {
		name   string
		unlock string
		tool   string
		hint   bool
		want   bool
	}{
		{"no unlock settings", ``, "write", false, false},
		{"option off: tools decide, a hint changes nothing", `{"tools": ["send_*"]}`, "list", false, false},
		{"option off: a pattern locks", `{"tools": ["send_*"]}`, "send_mail", false, true},
		{"option off: a hint never opens a pattern", `{"tools": ["send_*"]}`, "send_mail", true, true},
		{"option on: no hint is locked", `{"lockUnlessReadOnly": true}`, "write", false, true},
		{"option on: read-only is open", `{"lockUnlessReadOnly": true}`, "read", true, false},
		{"option on: a hint never opens a pattern", `{"lockUnlessReadOnly": true, "tools": ["delete_*"]}`, "delete_all", true, true},
		{"option on: read-only outside the patterns is open", `{"lockUnlessReadOnly": true, "tools": ["delete_*"]}`, "list", true, false},
		{"option on: not read-only outside the patterns is locked", `{"lockUnlessReadOnly": true, "tools": ["delete_*"]}`, "update", false, true},
		{"option on and everything locked", `{"lockUnlessReadOnly": true, "tools": ["*"]}`, "read", true, true},
	}
	for _, tc := range tests {
		js := `{"command": "x"}`
		if tc.unlock != "" {
			js = `{"command": "x", "unlock": ` + tc.unlock + `}`
		}
		cfg, err := Parse([]byte(`{"mcpServers": {"s": `+js+`}}`), env(nil))
		if err != nil || cfg.Servers["s"].Error != "" {
			t.Fatalf("%s: config = %v / %q", tc.name, err, cfg.Servers["s"].Error)
		}
		if got := cfg.Servers["s"].Locked(tc.tool, tc.hint); got != tc.want {
			t.Errorf("%s: Locked(%q, %v) = %v, want %v", tc.name, tc.tool, tc.hint, got, tc.want)
		}
	}
}

func TestLockUnlessReadOnlyDiff(t *testing.T) {
	parse := func(unlock string) *Config {
		t.Helper()
		cfg, err := Parse([]byte(`{"mcpServers": {"s": {"command": "x", "unlock": `+unlock+`}}}`), env(nil))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	// Switching the option must be seen as a change, or a reload would keep
	// the old locks.
	want := []Change{{Name: "s", Kind: Update, Fields: []string{"unlock"}}}
	if diff := cmp.Diff(want, Diff(parse(`{"tools": ["*"]}`), parse(`{"tools": ["*"], "lockUnlessReadOnly": true}`))); diff != "" {
		t.Errorf("Diff() mismatch (-want +got):\n%s", diff)
	}
	if got := Diff(parse(`{"lockUnlessReadOnly": true}`), parse(`{"lockUnlessReadOnly": true}`)); len(got) != 0 {
		t.Errorf("Diff() of equal configs = %v, want none", got)
	}
}
