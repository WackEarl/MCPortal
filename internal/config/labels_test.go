package config

import (
	"maps"
	"strings"
	"testing"
)

func TestLabelsVars(t *testing.T) {
	cfg := mustParseRoles(t, `"defaultRole": "base",
		"roles": {
			"base": {"servers": {"allow": ["a"]}, "labels": {"team": "all", "tier": "free"}},
			"dev": {"extends": "base", "servers": {"allow": ["b"]}, "labels": {"team": "dev", "zone": "x1"}}
		},
		"bots": {
			"gary": {"role": "dev"},
			"cody": {"role": "dev", "labels": {"zone": "y2"}},
			"plain": {},
			"old": {"servers": ["a"]}
		}`)
	for _, w := range cfg.Warnings {
		t.Errorf("warning %q", w)
	}
	tests := map[string]struct {
		role   string
		labels map[string]string
	}{
		"gary":   {"dev", map[string]string{"team": "dev", "tier": "free", "zone": "x1"}},
		"cody":   {"dev", map[string]string{"team": "dev", "tier": "free", "zone": "y2"}},
		"plain":  {"base", map[string]string{"team": "all", "tier": "free"}},
		"nobody": {"base", map[string]string{"team": "all", "tier": "free"}},
		"old":    {"", nil},
	}
	for bot, want := range tests {
		role, labels, err := cfg.Access.Vars(bot)
		if err != nil || role != want.role || !maps.Equal(labels, want.labels) {
			t.Errorf("Vars(%s) = %q, %v, %v; want %q, %v", bot, role, labels, err, want.role, want.labels)
		}
	}
	// The result is a copy: changing it does not change what the next call sees.
	_, labels, _ := cfg.Access.Vars("gary")
	labels["team"] = "x"
	if _, again, _ := cfg.Access.Vars("gary"); again["team"] != "dev" {
		t.Error("Vars hands out its own map")
	}
}

func TestLabelsVarsWithoutAccess(t *testing.T) {
	var nilAccess *Access
	if role, labels, err := nilAccess.Vars("gary"); role != "" || labels != nil || err != nil {
		t.Errorf("nil Access: %q %v %v", role, labels, err)
	}
	cfg := mustParseRoles(t, `"roles": {"dev": {"labels": {"team": "x"}}}`)
	// No entry and no defaultRole: no role, no labels.
	if role, labels, err := cfg.Access.Vars("gary"); role != "" || len(labels) != 0 || err != nil {
		t.Errorf("unrestricted bot: %q %v %v", role, labels, err)
	}
}

func jsonString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < ' ':
			b.WriteString(`\u00`)
			b.WriteByte("0123456789abcdef"[r>>4])
			b.WriteByte("0123456789abcdef"[r&15])
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// A value outside the pattern puts the role or the bot entry out of service
// (the bot gets no server), says so in a warning without the value, and never
// the whole config.
func TestLabelsInvalidValues(t *testing.T) {
	bad := []string{
		"", "a.b", "a/b", "..", "%41", "a&b", "a=b", "a b", "a\r\nb", "A", "*", "$x", "{x}", "-a", "_a", "a\x00",
		strings.Repeat("a", 65), "äää",
		// Not only in the first position: every position is checked.
		"a$b", "a{b", "a}", "a${HOME}", "a:b", "a?b", "a#b", "a\\b", "a'b", "a;b", "a,b", "a+b",
	}
	for _, v := range bad {
		for where, fields := range map[string]string{
			"role":  `"roles": {"dev": {"servers": {"allow": ["a"]}, "labels": {"team": ` + jsonString(v) + `}}}, "bots": {"gary": {"role": "dev"}, "fine": {"servers": ["a"]}}`,
			"entry": `"roles": {"dev": {"servers": {"allow": ["a"]}}}, "bots": {"gary": {"role": "dev", "labels": {"team": ` + jsonString(v) + `}}, "fine": {"servers": ["a"]}}`,
		} {
			cfg := mustParseRoles(t, fields)
			if cfg.Access.View("gary").Error == "" || cfg.Access.Allows("gary", "a") {
				t.Errorf("%s value %q accepted", where, v)
			}
			if _, _, err := cfg.Access.Vars("gary"); err == nil {
				t.Errorf("%s value %q: Vars has no error", where, v)
			}
			if !cfg.Access.Allows("fine", "a") {
				t.Errorf("%s value %q: an unrelated entry lost its servers", where, v)
			}
			for _, w := range cfg.Warnings {
				if len(v) > 2 && strings.Contains(w, v) {
					t.Errorf("warning %q names the value", w)
				}
			}
		}
	}
}

func TestLabelsInvalidShape(t *testing.T) {
	many := func(n int) string {
		var parts []string
		for i := range n {
			parts = append(parts, `"k`+string(rune('a'+i))+`": "v"`)
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	tests := map[string]string{
		"key name":         `{"name": "x"}`,
		"key role":         `{"role": "x"}`,
		"key uppercase":    `{"Team": "x"}`,
		"key with dash":    `{"te-am": "x"}`,
		"key with dot":     `{"te.am": "x"}`,
		"key digit first":  `{"1a": "x"}`,
		"key empty":        `{"": "x"}`,
		"key too long":     `{"` + strings.Repeat("k", 33) + `": "x"}`,
		"key twice":        `{"team": "x", "team": "y"}`,
		"value a number":   `{"team": 1}`,
		"value null":       `{"team": null}`,
		"value a list":     `{"team": ["x"]}`,
		"labels a list":    `["x"]`,
		"labels a string":  `"x"`,
		"labels null":      `null`,
		"seventeen labels": many(17),
	}
	for name, labels := range tests {
		for where, fields := range map[string]string{
			"role":  `"roles": {"dev": {"servers": {"allow": ["a"]}, "labels": ` + labels + `}}, "bots": {"gary": {"role": "dev"}}`,
			"entry": `"roles": {"dev": {"servers": {"allow": ["a"]}}}, "bots": {"gary": {"role": "dev", "labels": ` + labels + `}}`,
		} {
			cfg := mustParseRoles(t, fields)
			if cfg.Access.View("gary").Error == "" || cfg.Access.Allows("gary", "a") {
				t.Errorf("%s in %s: accepted", name, where)
			}
		}
	}
	// Sixteen are fine.
	cfg := mustParseRoles(t, `"roles": {"dev": {"servers": {"allow": ["a"]}, "labels": `+many(16)+`}}, "bots": {"gary": {"role": "dev"}}`)
	if _, labels, err := cfg.Access.Vars("gary"); err != nil || len(labels) != 16 {
		t.Errorf("16 labels: %d, %v", len(labels), err)
	}
}

// More than sixteen after the merge puts the role (and what extends it) or the
// entry out of service, never the whole config.
func TestLabelsLimitAfterMerge(t *testing.T) {
	keys := func(prefix string, n int) string {
		var parts []string
		for i := range n {
			parts = append(parts, `"`+prefix+string(rune('a'+i))+`": "v"`)
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	cfg := mustParseRoles(t, `"roles": {
			"base": {"servers": {"allow": ["a"]}, "labels": `+keys("p", 10)+`},
			"dev": {"extends": "base", "labels": `+keys("q", 7)+`},
			"ok": {"extends": "base", "labels": `+keys("p", 10)+`}
		}, "bots": {"gary": {"role": "dev"}, "cody": {"role": "ok", "labels": `+keys("z", 7)+`}, "fine": {"role": "ok", "labels": {"extra": "v"}}}`)
	if !hasWarning(cfg, "roles.dev:", "bots with this role get no servers") {
		t.Errorf("role dev not refused: %v", cfg.Warnings)
	}
	if cfg.Access.Allows("gary", "a") {
		t.Error("gary: role over the limit still gives servers")
	}
	if cfg.Access.Allows("cody", "a") || cfg.Access.View("cody").Error == "" {
		t.Error("cody: entry over the limit after the merge still gives servers")
	}
	if !cfg.Access.Allows("fine", "a") {
		t.Error("an unrelated entry lost its servers")
	}
}

func TestLabelsNotInLegacyEntry(t *testing.T) {
	cfg := mustParseRoles(t, `"bots": {"old": {"servers": ["a"], "labels": {"team": "x"}}, "ok": {"servers": ["a"]}}`)
	if cfg.Access.Allows("old", "a") || cfg.Access.View("old").Error == "" {
		t.Error("a legacy entry with labels is not refused")
	}
	if !cfg.Access.Allows("ok", "a") {
		t.Error("legacy entry broke")
	}
}

// A label never becomes a right: it is no part of a server pattern or of the
// tool filters (the #514 rule stays).
func TestLabelsNeverRights(t *testing.T) {
	for name, fields := range map[string]string{
		"allow":     `"roles": {"dev": {"servers": {"allow": ["x-${bot.label.team}"]}}}`,
		"deny":      `"roles": {"dev": {"servers": {"deny": ["${bot.label.team}"], "allow": ["a"]}}}`,
		"bot deny":  `"roles": {"dev": {"servers": {"allow": ["a"]}}}, "bots": {"gary": {"role": "dev", "servers": {"deny": ["${bot.label.team}"]}}}`,
		"tools":     `"roles": {"dev": {"servers": {"allow": ["a"]}, "tools": {"a": {"denyTools": ["${bot.label.team}"]}}}}`,
		"tools bot": `"roles": {"dev": {"servers": {"allow": ["a"]}}}, "bots": {"gary": {"role": "dev", "tools": {"a": {"denyTools": ["${bot.label.team}"]}}}}`,
	} {
		cfg := mustParseRoles(t, fields+`, "defaultRole": "dev"`)
		if cfg.Access.View("gary").Error == "" || cfg.Access.Allows("gary", "a") || cfg.Access.Allows("gary", "x-dev") {
			t.Errorf("%s: the label pattern is accepted", name)
		}
	}
}
