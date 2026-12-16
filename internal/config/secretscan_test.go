package config

import (
	"strings"
	"testing"
)

func TestSecretScanParses(t *testing.T) {
	for name, tc := range map[string]struct {
		fields        string
		args, results ScanMode
		off           bool // the server holds no SecretScan at all
	}{
		"absent":         {``, ScanOff, ScanOff, true},
		"true":           {`, "secretScan": true`, ScanWarn, ScanWarn, false},
		"false":          {`, "secretScan": false`, ScanOff, ScanOff, true},
		"null":           {`, "secretScan": null`, ScanOff, ScanOff, true},
		"warn":           {`, "secretScan": "warn"`, ScanWarn, ScanWarn, false},
		"block":          {`, "secretScan": "block"`, ScanBlock, ScanBlock, false},
		"both":           {`, "secretScan": {"arguments": "block", "results": "warn"}`, ScanBlock, ScanWarn, false},
		"arguments only": {`, "secretScan": {"arguments": "block"}`, ScanBlock, ScanOff, false},
		"results only":   {`, "secretScan": {"results": "warn"}`, ScanOff, ScanWarn, false},
		"one off":        {`, "secretScan": {"arguments": "off", "results": "block"}`, ScanOff, ScanBlock, false},
		"all off":        {`, "secretScan": {"arguments": "off", "results": "off"}`, ScanOff, ScanOff, true},
	} {
		s := rateServer(t, tc.fields)
		if s.Error != "" {
			t.Errorf("%s: error %q", name, s.Error)
			continue
		}
		if a, r := s.ScanModes(); a != tc.args || r != tc.results {
			t.Errorf("%s: modes %v/%v, want %v/%v", name, a, r, tc.args, tc.results)
		}
		if tc.off != (s.SecretScan == nil) {
			t.Errorf("%s: SecretScan = %+v, want nil: %v", name, s.SecretScan, tc.off)
		}
	}
}

// Anything that is not a clear setting puts the server out of service: a typo
// must not leave a server unscanned or scanned in another mode than asked for.
func TestSecretScanErrorsFailClosed(t *testing.T) {
	for name, field := range map[string]string{
		"word":            `"secretScan": "yes"`,
		"upper case":      `"secretScan": "Block"`,
		"off as a word":   `"secretScan": "off"`,
		"string true":     `"secretScan": "true"`,
		"number":          `"secretScan": 1`,
		"array":           `"secretScan": ["warn"]`,
		"empty object":    `"secretScan": {}`,
		"unknown field":   `"secretScan": {"arguments": "warn", "result": "warn"}`,
		"unknown mode":    `"secretScan": {"arguments": "redact"}`,
		"mode not string": `"secretScan": {"arguments": true}`,
		"mode null":       `"secretScan": {"arguments": null}`,
		"twice":           `"secretScan": {"arguments": "warn", "arguments": "block"}`,
		"typo lower":      `"secretscan": true`,
		"typo snake":      `"secret_scan": true`,
		"typo kebab":      `"Secret-Scan": true`,
		"typo scanning":   `"secretScanning": true`,
		"typo detection":  `"secretDetection": "block"`,
		"typo scan":       `"scanSecrets": true`,
	} {
		s := rateServer(t, ", "+field)
		if s.Error == "" {
			t.Errorf("%s: server is served, want config_error", name)
			continue
		}
		if a, r := s.ScanModes(); a != ScanOff || r != ScanOff {
			t.Errorf("%s: a server with an error holds modes %v/%v", name, a, r)
		}
		for _, leak := range []string{`"yes"`, `"Block"`, `"redact"`, `"true"`} {
			if strings.Contains(s.Error, leak) {
				t.Errorf("%s: error %q repeats the value", name, s.Error)
			}
		}
	}
}

func TestSecretScanChangeIsAnUpdate(t *testing.T) {
	parse := func(f string) *Config {
		cfg, err := Parse([]byte(`{"mcpServers": {"s": {"command": "x"`+f+`}}}`), env(nil))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	off, warn, block := parse(``), parse(`, "secretScan": true`), parse(`, "secretScan": "block"`)
	for name, pair := range map[string][2]*Config{"on": {off, warn}, "off": {warn, off}, "mode": {warn, block}} {
		ch := Diff(pair[0], pair[1])
		if len(ch) != 1 || ch[0].Kind != Update || strings.Join(ch[0].Fields, ",") != "secretScan" {
			t.Errorf("%s: changes %+v, want one update of secretScan", name, ch)
		}
	}
	if off.Servers["s"].StartHash() != block.Servers["s"].StartHash() {
		t.Error("the start hash changed: the server would restart")
	}
	// "true" and the long form say the same.
	if ch := Diff(warn, parse(`, "secretScan": {"arguments": "warn", "results": "warn"}`)); len(ch) != 0 {
		t.Errorf("same setting in another form: changes %v", ch)
	}
	// A server that has all directions off is the same as one without the field.
	if ch := Diff(off, parse(`, "secretScan": {"arguments": "off"}`)); len(ch) != 0 {
		t.Errorf("all off: changes %v", ch)
	}
}

// secret_detected is an event type like the others; it names a bot, so a
// receiver may filter on bots.
func TestSecretDetectedIsAnEventType(t *testing.T) {
	cfg, err := parseEventsCfg(t, `{"ops": {"url": "https://hooks.example.com/x", "secret": "`+eventSecret+`", "events": ["secret_detected"], "bots": ["alpha"], "servers": ["s"]}}`, nil)
	if err != nil || len(cfg.Events) != 1 || len(cfg.Events[0].Types) != 1 || cfg.Events[0].Types[0] != "secret_detected" {
		t.Fatalf("events = %+v, %v, want one receiver for secret_detected", cfg.Events, err)
	}
}
