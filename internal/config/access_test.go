package config

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func parseBots(t *testing.T, bots string) (*Config, error) {
	t.Helper()
	js := `{"mcpServers": {"a": {"command": "x"}, "b": {"command": "x"}, "c": {"url": "http://localhost/mcp"}}`
	if bots != "" {
		js += `, "bots": ` + bots
	}
	return Parse([]byte(js+`}`), env(nil))
}

func TestAccessWithoutBots(t *testing.T) {
	for _, bots := range []string{"", "null", "{}"} {
		cfg, err := parseBots(t, bots)
		if err != nil {
			t.Fatalf("bots %q: %v", bots, err)
		}
		if !cfg.Access.Allows("anyone", "a") || cfg.Access.Restricted("anyone") {
			t.Errorf("bots %q: a bot without an entry must reach every server", bots)
		}
		for _, w := range cfg.Warnings {
			t.Errorf("bots %q: warning %q", bots, w)
		}
	}
	var nilAccess *Access
	if !nilAccess.Allows("x", "y") || nilAccess.Restricted("x") || nilAccess.Bots() != nil {
		t.Error("a nil Access must allow everything")
	}
}

func TestAccessLists(t *testing.T) {
	cfg, err := parseBots(t, `{"alpha": {"servers": ["c", "a", "a"]}, "beta": {"servers": []}}`)
	if err != nil {
		t.Fatal(err)
	}
	acc := cfg.Access
	tests := []struct {
		bot, server string
		want        bool
	}{
		{"alpha", "a", true},
		{"alpha", "c", true},
		{"alpha", "b", false},
		{"alpha", "later-added", false}, // deny by default once a list is set
		{"alpha", "", false},
		{"beta", "a", false}, // an empty list allows nothing
		{"gamma", "a", true}, // no entry: no restriction
		{"gamma", "anything", true},
	}
	for _, tt := range tests {
		if got := acc.Allows(tt.bot, tt.server); got != tt.want {
			t.Errorf("Allows(%q, %q) = %v, want %v", tt.bot, tt.server, got, tt.want)
		}
	}
	if got := acc.Bots(); !slices.Equal(got, []string{"alpha", "beta"}) {
		t.Errorf("Bots() = %v", got)
	}
	e, ok := acc.Entry("alpha")
	if !ok || cmp.Diff([]string{"a", "c"}, e.Servers) != "" {
		t.Errorf("Entry(alpha) = %+v, %v; want sorted, unique servers", e, ok)
	}
	if len(cfg.Warnings) != 0 {
		t.Errorf("warnings = %v", cfg.Warnings)
	}
}

// A mistake inside an entry must never widen access: that bot gets nothing.
func TestAccessBrokenEntriesFailClosed(t *testing.T) {
	tests := map[string]struct{ entry, want string }{
		"typo in the field":  {`{"server": ["a"]}`, `unknown field "server"`},
		"missing servers":    {`{}`, `missing "servers"`},
		"servers not a list": {`{"servers": "a"}`, `"servers" must be a list`},
		"servers null":       {`{"servers": null}`, `"servers" must be a list`},
		"servers not names":  {`{"servers": [1]}`, `"servers" must be a list`},
		"empty name":         {`{"servers": [""]}`, `empty name`},
		"entry not object":   {`["a"]`, `must be an object`},
		"entry null":         {`null`, `must be an object`},
		"extra field":        {`{"servers": ["a"], "tools": ["x"]}`, `unknown field "tools"`},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cfg, err := parseBots(t, `{"alpha": `+tt.entry+`}`)
			if err != nil {
				t.Fatalf("Parse() error = %v; a broken entry must not fail the whole config", err)
			}
			for _, server := range []string{"a", "b", "c", "other"} {
				if cfg.Access.Allows("alpha", server) {
					t.Errorf("Allows(alpha, %q) = true for a broken entry", server)
				}
			}
			e, _ := cfg.Access.Entry("alpha")
			if !strings.Contains(e.Error, tt.want) {
				t.Errorf("Error = %q, want it to contain %q", e.Error, tt.want)
			}
			if !slices.ContainsFunc(cfg.Warnings, func(w string) bool { return strings.HasPrefix(w, "bots.alpha: ") && strings.Contains(w, "no servers") }) {
				t.Errorf("warnings = %v, want one for bots.alpha", cfg.Warnings)
			}
			// Other bots are not affected.
			if !cfg.Access.Allows("beta", "a") {
				t.Error("a broken entry of alpha restricted beta")
			}
		})
	}
}

func TestAccessInvalidTop(t *testing.T) {
	for name, bots := range map[string]string{
		"not an object":   `["alpha"]`,
		"a string":        `"alpha"`,
		"uppercase name":  `{"Alpha": {"servers": ["a"]}}`,
		"name with space": `{"al pha": {"servers": ["a"]}}`,
		"empty name":      `{"": {"servers": ["a"]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseBots(t, bots); !errors.Is(err, ErrInvalidConfig) {
				t.Errorf("Parse() error = %v, want ErrInvalidConfig (a reload keeps the old config)", err)
			}
		})
	}
}

func TestAccessWarnsAboutUnknownServers(t *testing.T) {
	cfg, err := parseBots(t, `{"alpha": {"servers": ["a", "typo"]}}`)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`bots.alpha: server "typo" does not exist`}
	if diff := cmp.Diff(want, cfg.Warnings); diff != "" {
		t.Errorf("Warnings (-want +got):\n%s", diff)
	}
	if !cfg.Access.Allows("alpha", "typo") {
		// The name is on the list; it just matches no server (yet).
		t.Error("a listed name must stay on the list")
	}
}

// A server that is not served (config error) is still a known name.
func TestAccessDoesNotNeedServedServers(t *testing.T) {
	cfg, err := Parse([]byte(`{"mcpServers": {"a": {"command": "x", "unlock": {"typo": 1}}}, "bots": {"alpha": {"servers": ["a"]}}}`), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(cfg.Warnings, func(w string) bool { return strings.HasPrefix(w, "bots.") }) {
		t.Errorf("warnings = %v", cfg.Warnings)
	}
}
