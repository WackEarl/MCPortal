package config

import (
	"strings"
	"testing"
)

func TestPinToolsParses(t *testing.T) {
	for name, tc := range map[string]struct {
		fields string
		want   bool
	}{
		"absent": {``, false},
		"true":   {`, "pinTools": true`, true},
		"false":  {`, "pinTools": false`, false},
		"null":   {`, "pinTools": null`, false},
	} {
		s := rateServer(t, tc.fields)
		if s.Error != "" || s.PinTools != tc.want {
			t.Errorf("%s: error %q, PinTools %v, want %v", name, s.Error, s.PinTools, tc.want)
		}
	}
}

// Anything but true or false puts the server out of service: "true" or 1 must
// not be read as off, and a misspelt field must not leave the tools unpinned.
func TestPinToolsErrorsFailClosed(t *testing.T) {
	for name, field := range map[string]string{
		"string":           `"pinTools": "true"`,
		"number":           `"pinTools": 1`,
		"object":           `"pinTools": {}`,
		"array":            `"pinTools": [true]`,
		"typo pintools":    `"pintools": true`,
		"typo pinTool":     `"pinTool": true`,
		"typo pin_tools":   `"pin_tools": true`,
		"typo pin-tools":   `"Pin-Tools": true`,
		"typo toolPinning": `"toolPinning": true`,
		"typo pin":         `"pin": true`,
	} {
		s := rateServer(t, ", "+field)
		if s.Error == "" {
			t.Errorf("%s: server is served, want config_error", name)
			continue
		}
		if s.PinTools {
			t.Errorf("%s: PinTools is set on a server with an error", name)
		}
		if strings.Contains(s.Error, `"true"`) {
			t.Errorf("%s: error %q repeats the value", name, s.Error)
		}
	}
}

// Turning pinning on or off is applied without a restart.
func TestPinToolsChangeIsAnUpdate(t *testing.T) {
	parse := func(f string) *Config {
		cfg, err := Parse([]byte(`{"mcpServers": {"s": {"command": "x"`+f+`}}}`), env(nil))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	off, on := parse(``), parse(`, "pinTools": true`)
	for name, pair := range map[string][2]*Config{"on": {off, on}, "off": {on, off}} {
		ch := Diff(pair[0], pair[1])
		if len(ch) != 1 || ch[0].Kind != Update || strings.Join(ch[0].Fields, ",") != "pinTools" {
			t.Errorf("%s: changes %+v, want one update of pinTools", name, ch)
		}
	}
	if off.Servers["s"].StartHash() != on.Servers["s"].StartHash() {
		t.Error("the start hash changed: the server would restart")
	}
	if ch := Diff(on, parse(`, "pinTools": true`)); len(ch) != 0 {
		t.Errorf("same setting: changes %v", ch)
	}
}

// tool_changed is an event type like the others; it names a server and no bot.
func TestToolChangedIsAnEventType(t *testing.T) {
	cfg, err := parseEventsCfg(t, `{"ops": {"url": "https://hooks.example.com/x", "secret": "`+eventSecret+`", "events": ["tool_changed"], "servers": ["s"]}}`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Events) != 1 || len(cfg.Events[0].Types) != 1 || cfg.Events[0].Types[0] != "tool_changed" {
		t.Errorf("Events = %+v, want one receiver for tool_changed", cfg.Events)
	}
	cfg, err = parseEventsCfg(t, `{"ops": {"url": "https://hooks.example.com/x", "secret": "`+eventSecret+`", "events": ["tool_changed"], "bots": ["alpha"]}}`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Events) != 0 || !strings.Contains(strings.Join(cfg.Warnings, "\n"), "can never match") {
		t.Errorf("a bots filter on tool_changed: receivers %+v, warnings %q, want it switched off", cfg.Events, cfg.Warnings)
	}
}
