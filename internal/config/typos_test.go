package config

import (
	"errors"
	"maps"
	"slices"
	"testing"
)

// promisedTypos are the misspellings that SPEC 3.1, 12.9, 12.10, 12.11 and the
// CHANGELOG name. The list is written out here and is not taken from
// serverFields: dropping a spelling from the table must fail this test.
var promisedTypos = map[string][]string{
	"rateLimit":  {"ratelimit", "rateLimits", "rate_limit", "rate-limit", "RateLimit"},
	"pinTools":   {"pintools", "pin_tools", "toolPinning", "pinnedtools", "pinTool"},
	"secretScan": {"secretscan", "secret_scan", "secretScanning", "secretDetection", "scanSecrets", "secretfilter"},
	"unlock":     {"unlocks", "Unlock", "unlock_tools", "lockedTools", "approvals"},
	"allowTools": {"allowtools", "allow_tools", "AllowTools", "allowTool", "allowlist"},
	"denyTools":  {"denytools", "deny_tools", "DenyTools", "denyTool", "blocklist", "blockedTools"},
}

func TestPromisedMisspellingsAreRefused(t *testing.T) {
	for key, typos := range promisedTypos {
		value := serverFieldCases[key]
		for _, typo := range typos {
			s := parseWithField(t, typo, value)
			if s.Error == "" {
				t.Errorf("%q (a misspelling of %q) is accepted, the server would run without it", typo, key)
			}
		}
	}
}

// Every field of a server is one of these. A field that is added or dropped
// changes what a config may say and what a typo is compared with: decide it
// here.
func TestKnownFieldsAreTheDocumentedOnes(t *testing.T) {
	want := []string{
		"allowTools", "args", "bin", "command", "cpus", "denyTools", "description", "env", "headers", "idleMinutes",
		"image", "memory", "network", "package", "pinTools", "python", "rateLimit", "secretScan", "type", "unlock",
		"url", "user", "wake",
	}
	slices.Sort(want)
	want = slices.Compact(want)
	if got := slices.Sorted(maps.Keys(knownFields)); !slices.Equal(got, want) {
		t.Errorf("knownFields = %v, want %v", got, want)
	}
}

// A field that is a typo of a protecting field never runs the server without
// the protection, and a field that only looks like one is still only a warning
// (the list of misspellings is fixed, not a guess).
func TestTypoOfTheToolFilterIsNotAWarningOnly(t *testing.T) {
	cfg, err := Parse([]byte(`{"mcpServers": {"s": {"command": "x", "deny_tools": ["delete_all"]}, "t": {"command": "x", "denyTools": ["delete_all"]}}}`), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Servers["s"].Error == "" {
		t.Error("deny_tools: the server runs with every tool visible")
	}
	if cfg.Servers["t"].Error != "" || len(cfg.Servers["t"].DenyTools) != 1 {
		t.Errorf("denyTools: error %q, deny %v", cfg.Servers["t"].Error, cfg.Servers["t"].DenyTools)
	}
}

// Without "bots" every bot may use every server, so a misspelt "bots" must not
// be ignored: the whole config is refused (at start MCPortal does not run, on
// reload the old config stays).
func TestMisspeltBotsRefusesTheConfig(t *testing.T) {
	for _, key := range []string{"bot", "Bots", "BOTS", "bots_", "bot_access", "botAccess", "access", "perBot", "accessLists"} {
		_, err := Parse([]byte(`{"mcpServers": {"a": {"command": "x"}}, "`+key+`": {"alpha": {"servers": ["a"]}}}`), env(nil))
		if !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("top-level %q: err = %v, want ErrInvalidConfig", key, err)
		}
	}
	// "bots" itself and other unknown top-level fields are as before.
	cfg, err := Parse([]byte(`{"mcpServers": {"a": {"command": "x"}}, "bots": {"alpha": {"servers": ["a"]}}, "hub": {}}`), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Access.Restricted("alpha") {
		t.Error("bots: alpha is not restricted")
	}
	if !slices.Contains(cfg.Warnings, `top-level field "hub" is ignored`) {
		t.Errorf("warnings = %v", cfg.Warnings)
	}
}

// The fields inside "unlock" (and its rules) are already read strictly: a typo
// there is an error of the server, never a rule that is dropped. This pins it.
func TestMisspeltFieldsInsideUnlockPutTheServerOutOfService(t *testing.T) {
	for name, value := range map[string]string{
		"tool":              `{"tool": ["send_*"]}`,
		"maxMinute":         `{"maxMinute": 5}`,
		"lockUnlessRead":    `{"lockUnlessRead": true}`,
		"rule":              `{"rule": [{"tools": ["t"], "when": [{"arg": "/p", "in": ["x"]}]}]}`,
		"rule field tool":   `{"rules": [{"tool": ["t"], "when": [{"arg": "/p", "in": ["x"]}]}]}`,
		"rule field where":  `{"rules": [{"tools": ["t"], "where": [{"arg": "/p", "in": ["x"]}]}]}`,
		"condition arg":     `{"rules": [{"tools": ["t"], "when": [{"args": "/p", "in": ["x"]}]}]}`,
		"condition op":      `{"rules": [{"tools": ["t"], "when": [{"arg": "/p", "inn": ["x"]}]}]}`,
		"condition ifMissg": `{"rules": [{"tools": ["t"], "when": [{"arg": "/p", "in": ["x"], "ifMising": "pass"}]}]}`,
	} {
		if s := parseWithField(t, "unlock", value); s.Error == "" {
			t.Errorf("%s: %s is accepted", name, value)
		}
	}
}
