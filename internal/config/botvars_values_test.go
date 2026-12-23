package config

import (
	"strings"
	"testing"
)

// valuesNotAllowed are values that no bot name, role or label value may have,
// in any position: each would leave the place it stands in (a path segment, a
// query value, a header, a file name) or make a second variable.
var valuesNotAllowed = []string{
	"a/b", "a.b", "a%2fb", "a&b=c", "a b", "A", "a\r\nb", strings.Repeat("a", 65), "",
	"a$b", "a{b", "a}", "a${HOME}", "a:b", "a?b", "a#b", "a\\b", "a%", "a\x00",
}

// The check of ForBot itself, with a URL reference (not only with a file
// reference, which the path check catches anyway): a name, a role and a label
// value are refused whatever the config check did.
func TestBotVarsValuesInAURL(t *testing.T) {
	s := parseServerJSON(t, t.TempDir(), `"url": "http://UP/mcp/${bot.name}?u=${bot.name}&r=${bot.role}&l=${bot.label.k}"`, nil)
	for _, v := range valuesNotAllowed {
		for what, bv := range map[string]BotVars{
			"name":  {Name: v, Role: "r", Labels: map[string]string{"k": "v"}},
			"role":  {Name: "a", Role: v, Labels: map[string]string{"k": "v"}},
			"label": {Name: "a", Role: "r", Labels: map[string]string{"k": v}},
		} {
			if v == "" && what == "role" {
				continue // an empty role is no role
			}
			if got, _, err := s.ForBot(bv); err == nil {
				t.Errorf("%s %q resolved to %q", what, v, got.URL)
			}
		}
	}
	got, _, err := s.ForBot(BotVars{Name: "a_b-1", Role: "r", Labels: map[string]string{"k": "v"}})
	if err != nil || got.URL != "http://UP/mcp/a_b-1?u=a_b-1&r=r&l=v" {
		t.Errorf("the plain case: %v, %v", got, err)
	}
}

// The default of a label reference is a label value: the same pattern.
func TestBotVarsDefaultPattern(t *testing.T) {
	for _, v := range valuesNotAllowed {
		if strings.ContainsAny(v, "}") {
			continue // the reference would end at the "}"; the rest is a syntax error elsewhere
		}
		fields := `"url": ` + jsonString("http://UP/${bot.label.k:-"+v+"}")
		cfg, err := Parse([]byte(`{"mcpServers": {"s": {`+fields+`}}}`), envFn(nil), WithSecretsDir(t.TempDir()))
		if err != nil {
			t.Errorf("default %q: Parse() error = %v", v, err)
			continue
		}
		if s := cfg.Servers["s"]; s.Error == "" || s.PerBot {
			t.Errorf("default %q accepted (error %q, PerBot %v)", v, s.Error, s.PerBot)
		}
	}
}
