package config

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestRedactResultsParses(t *testing.T) {
	s := rateServer(t, `, "redactResults": [{"tools": ["get_config", "read_*"], "fields": ["key", "pass word"]}, {"tools": ["get_*"], "fields": ["token"]}]`)
	if s.Error != "" {
		t.Fatal(s.Error)
	}
	for tool, want := range map[string][]string{
		"get_config": {"key", "pass word", "token"},
		"read_x":     {"key", "pass word"},
		"get_other":  {"token"},
		"config":     nil,
	} {
		if got := s.RedactFields(tool); !slices.Equal(got, want) {
			t.Errorf("fields of %s = %q, want %q", tool, got, want)
		}
	}
	for _, off := range []string{``, `, "redactResults": null`} {
		if s := rateServer(t, off); s.Error != "" || s.RedactResults != nil || s.RedactFields("get_config") != nil {
			t.Errorf("%q: error %q, rules %v, want none", off, s.Error, s.RedactResults)
		}
	}
	if (*Server)(nil).RedactFields("x") != nil {
		t.Error("a missing server has fields")
	}
}

// numbered is a JSON list of n items made from format.
func numbered(n int, format string) string {
	var items []string
	for i := range n {
		items = append(items, fmt.Sprintf(format, i))
	}
	return "[" + strings.Join(items, ",") + "]"
}

func TestRedactResultsLimits(t *testing.T) {
	rule := `{"tools": ["t%d"], "fields": ["key"]}`
	for name, tc := range map[string]struct {
		value string
		ok    bool
	}{
		"32 rules":  {numbered(32, rule), true},
		"33 rules":  {numbered(33, rule), false},
		"64 fields": {`[{"tools": ["*"], "fields": ` + numbered(64, `"f%d"`) + `}]`, true},
		"65 fields": {`[{"tools": ["*"], "fields": ` + numbered(65, `"f%d"`) + `}]`, false},
	} {
		if s := rateServer(t, `, "redactResults": `+tc.value); (s.Error == "") != tc.ok {
			t.Errorf("%s: error %q, want ok: %v", name, s.Error, tc.ok)
		}
	}
}

// A mistake puts the server out of service, and the message holds no value.
func TestRedactResultsErrorsFailClosed(t *testing.T) {
	const good = `[{"tools": ["zzvalue"], "fields": ["zzvalue"]}]`
	for name, field := range map[string]string{
		"true":              `"redactResults": true`,
		"false":             `"redactResults": false`,
		"string":            `"redactResults": "zzvalue"`,
		"number":            `"redactResults": 1`,
		"object":            `"redactResults": {"tools": ["zzvalue"], "fields": ["zzvalue"]}`,
		"empty list":        `"redactResults": []`,
		"rule null":         `"redactResults": [null]`,
		"rule string":       `"redactResults": ["zzvalue"]`,
		"rule empty":        `"redactResults": [{}]`,
		"no tools":          `"redactResults": [{"fields": ["zzvalue"]}]`,
		"no fields":         `"redactResults": [{"tools": ["zzvalue"]}]`,
		"tools empty":       `"redactResults": [{"tools": [], "fields": ["zzvalue"]}]`,
		"fields empty":      `"redactResults": [{"tools": ["zzvalue"], "fields": []}]`,
		"tools null":        `"redactResults": [{"tools": null, "fields": ["zzvalue"]}]`,
		"fields null":       `"redactResults": [{"tools": ["zzvalue"], "fields": null}]`,
		"tools string":      `"redactResults": [{"tools": "zzvalue", "fields": ["zzvalue"]}]`,
		"fields string":     `"redactResults": [{"tools": ["zzvalue"], "fields": "zzvalue"}]`,
		"field number":      `"redactResults": [{"tools": ["zzvalue"], "fields": [1]}]`,
		"field null":        `"redactResults": [{"tools": ["zzvalue"], "fields": [null]}]`,
		"field empty":       `"redactResults": [{"tools": ["zzvalue"], "fields": [""]}]`,
		"field spaces":      `"redactResults": [{"tools": ["zzvalue"], "fields": [" zzvalue"]}]`,
		"tool empty":        `"redactResults": [{"tools": [""], "fields": ["zzvalue"]}]`,
		"tool spaces":       `"redactResults": [{"tools": ["zzvalue "], "fields": ["zzvalue"]}]`,
		"star in between":   `"redactResults": [{"tools": ["zz*value"], "fields": ["zzvalue"]}]`,
		"unknown field":     `"redactResults": [{"tools": ["zzvalue"], "fields": ["zzvalue"], "zzvalue": 1}]`,
		"field upper case":  `"redactResults": [{"Tools": ["zzvalue"], "fields": ["zzvalue"]}]`,
		"field twice":       `"redactResults": [{"tools": ["zzvalue"], "fields": ["a"], "fields": ["zzvalue"]}]`,
		"second rule wrong": `"redactResults": [{"tools": ["a"], "fields": ["b"]}, {"tools": ["zzvalue"]}]`,
		"listed twice":      `"redactResults": ` + good + `, "redactResults": null`,
		"typo result":       `"redactResult": ` + good,
		"typo snake":        `"redact_results": ` + good,
		"typo short":        `"redact": ` + good,
		"typo fields":       `"redactFields": ` + good,
		"typo slip":         `"redcatResults": ` + good,
	} {
		s := rateServer(t, ", "+field)
		if s.Error == "" {
			t.Errorf("%s: server is served, want config_error", name)
		}
		if strings.Contains(s.Error, "zzvalue") {
			t.Errorf("%s: error %q repeats a value", name, s.Error)
		}
	}
}

func TestRedactResultsChangeIsAnUpdate(t *testing.T) {
	parse := func(f string) *Config {
		cfg, err := Parse([]byte(`{"mcpServers": {"s": {"command": "x"`+f+`}}}`), env(nil))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	rule := func(tool, field string) string {
		return fmt.Sprintf(`, "redactResults": [{"tools": [%q], "fields": [%q]}]`, tool, field)
	}
	off, on := parse(``), parse(rule("a", "b"))
	for name, pair := range map[string][2]*Config{
		"on": {off, on}, "off": {on, off}, "tool": {on, parse(rule("c", "b"))}, "field": {on, parse(rule("a", "c"))},
	} {
		ch := Diff(pair[0], pair[1])
		if len(ch) != 1 || ch[0].Kind != Update || strings.Join(ch[0].Fields, ",") != "redactResults" {
			t.Errorf("%s: changes %+v, want one update of redactResults", name, ch)
		}
	}
	if off.Servers["s"].StartHash() != on.Servers["s"].StartHash() {
		t.Error("the start hash changed: the server would restart")
	}
	if ch := Diff(on, parse(rule("a", "b"))); len(ch) != 0 {
		t.Errorf("same rules: changes %v", ch)
	}
}

// The instance that a bot gets of a server with bot variables has the rules.
func TestRedactResultsOfAServerWithBotVariables(t *testing.T) {
	cfg, err := Parse([]byte(`{"mcpServers": {"s": {"type": "http", "url": "http://h.example/${bot.name}", "redactResults": [{"tools": ["a"], "fields": ["b"]}]}}}`), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	s, _, err := cfg.Servers["s"].ForBot(BotVars{Name: "alpha"})
	if err != nil || !slices.Equal(s.RedactFields("a"), []string{"b"}) {
		t.Errorf("instance = %+v, %v", s, err)
	}
}
