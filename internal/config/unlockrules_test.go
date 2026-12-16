package config

import (
	"strings"
	"testing"
)

const pathRule = `{"tools": ["write_file"], "when": [{"arg": "/path", "notUnder": "/files"}]}`

func TestUnlockRulesParse(t *testing.T) {
	// Rules alone: nothing is locked for every call.
	s := parseUnlockServer(t, `{"rules": [`+pathRule+`]}`)
	if s.Error != "" {
		t.Fatalf("Error = %q", s.Error)
	}
	if len(s.Unlock.Tools) != 0 || s.Unlock.LockUnlessReadOnly || len(s.Unlock.Rules) != 1 || s.Unlock.MaxMinutes != 240 {
		t.Errorf("unlock = %+v, want only the rule", s.Unlock)
	}
	if s.Locked("write_file", false) {
		t.Error("Locked(write_file) is true for a tool that a rule locks only for some arguments")
	}
	if !s.HasRules("write_file") || s.HasRules("read_file") {
		t.Error("HasRules")
	}
	if s.RuleLocks("write_file", []byte(`{"path":"/files/x"}`)) != 0 || s.RuleLocks("write_file", []byte(`{"path":"/etc/x"}`)) != 1 {
		t.Error("RuleLocks")
	}
	if s.RuleLocks("read_file", []byte(`{"path":"/etc/x"}`)) != 0 {
		t.Error("RuleLocks for a tool without a rule")
	}
	// With the other settings: the rules add to them.
	s = parseUnlockServer(t, `{"tools": ["delete_*"], "lockUnlessReadOnly": true, "maxMinutes": 30, "rules": [`+pathRule+`]}`)
	if s.Error != "" || !s.Locked("delete_x", true) || !s.Locked("write_file", false) || s.Locked("write_file", true) {
		t.Errorf("combined settings: error %q, unlock %+v", s.Error, s.Unlock)
	}
	if !s.HasRules("write_file") || s.Unlock.MaxMinutes != 30 {
		t.Errorf("unlock = %+v", s.Unlock)
	}
	// null is no rules: the default (everything) stays.
	if s = parseUnlockServer(t, `{"rules": null}`); s.Error != "" || len(s.Unlock.Tools) != 1 || s.Unlock.Tools[0] != "*" || len(s.Unlock.Rules) != 0 {
		t.Errorf("rules null: error %q, unlock %+v", s.Error, s.Unlock)
	}
}

// A mistake puts the server out of service (fail closed), and the error
// names the problem, not the values.
func TestUnlockRulesErrors(t *testing.T) {
	for _, unlock := range []string{
		`{"rules": []}`,
		`{"rules": {}}`,
		`{"rules": "all"}`,
		`{"rules": [{"tools": ["w"], "when": []}]}`,
		`{"rules": [{"tools": ["w"]}]}`,
		`{"rules": [{"tools": ["w"], "when": [{"arg": "/s3cr3t", "equals": "s3cr3t"}]}]}`,
		`{"rule": [` + pathRule + `]}`,
		`{"Rules": [{"tools": ["w"], "when": [{"arg": "p", "in": "s3cr3t"}]}]}`,
		`{"tools": [], "rules": [` + pathRule + `]}`,
	} {
		s := parseUnlockServer(t, unlock)
		if s.Error == "" || !strings.HasPrefix(s.Error, "unlock: ") || strings.Contains(s.Error, "s3cr3t") {
			t.Errorf("unlock %s: Error = %q, want an unlock error without a value", unlock, s.Error)
		}
	}
}

func TestUnlockRuleWithoutEffectWarns(t *testing.T) {
	for unlock, want := range map[string]bool{
		`{"tools": ["write_*"], "rules": [` + pathRule + `]}`:    true,
		`{"tools": ["*"], "rules": [` + pathRule + `]}`:          true,
		`{"tools": ["write_file"], "rules": [` + pathRule + `]}`: true,
		`{"tools": ["read_*"], "rules": [` + pathRule + `]}`:     false,
		`{"tools": ["write_f"], "rules": [` + pathRule + `]}`:    false,
		`{"rules": [` + pathRule + `]}`:                          false,
	} {
		cfg, err := Parse([]byte(`{"mcpServers": {"s": {"command": "x", "unlock": `+unlock+`}}}`), env(nil))
		if err != nil {
			t.Fatal(err)
		}
		got := false
		for _, w := range cfg.Warnings {
			if strings.Contains(w, "unlock rule 1 has no effect") {
				got = true
			}
		}
		if got != want {
			t.Errorf("unlock %s: no-effect warning = %v, want %v (warnings %q)", unlock, got, want, cfg.Warnings)
		}
	}
}

func TestUnlockRulesAreAReloadChange(t *testing.T) {
	parse := func(unlock string) *Config {
		cfg, err := Parse([]byte(`{"mcpServers": {"s": {"command": "x", "unlock": `+unlock+`}}}`), env(nil))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	a := parse(`{"rules": [` + pathRule + `]}`)
	same := parse(`{"rules": [` + pathRule + `]}`)
	if ch := Diff(a, same); len(ch) != 0 {
		t.Errorf("the same rules are a change: %+v", ch)
	}
	other := parse(`{"rules": [{"tools": ["write_file"], "when": [{"arg": "/path", "notUnder": "/data"}]}]}`)
	ch := Diff(a, other)
	if len(ch) != 1 || ch[0].Kind != Update || len(ch[0].Fields) != 1 || ch[0].Fields[0] != "unlock" {
		t.Errorf("changed rules: %+v, want an update of unlock", ch)
	}
}
