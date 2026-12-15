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
		"extra field":        {`{"servers": ["a"], "toolz": ["x"]}`, `unknown field "toolz"`},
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

func TestAccessToolFilters(t *testing.T) {
	cfg, err := parseBots(t, `{"alpha": {"servers": ["a", "b"], "tools": {
		"a": {"allowTools": ["read_*", "echo"], "denyTools": ["read_secret"]},
		"b": {"denyTools": ["*"]}}}, "beta": {"servers": ["a"]}}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range cfg.Warnings {
		t.Errorf("warning %q", w)
	}
	acc := cfg.Access
	for _, tt := range []struct {
		bot, server, tool string
		want              bool
	}{
		{"alpha", "a", "read_x", true},
		{"alpha", "a", "echo", true},
		{"alpha", "a", "read_secret", false}, // deny wins
		{"alpha", "a", "write", false},
		{"alpha", "b", "anything", false},
		{"beta", "a", "write", true},     // an entry without tools filters nothing
		{"gamma", "a", "write", true},    // no entry at all
		{"alpha", "c", "anything", true}, // no filter for c (the server is not on alpha's list anyway)
	} {
		if got := acc.Tools(tt.bot, tt.server).Allowed(tt.tool); got != tt.want {
			t.Errorf("Tools(%s, %s).Allowed(%q) = %v, want %v", tt.bot, tt.server, tt.tool, got, tt.want)
		}
	}
	var nilAccess *Access
	if !nilAccess.Tools("alpha", "a").Allowed("x") {
		t.Error("a nil Access must not filter")
	}
}

// A mistake in "tools" puts the bot out of service (no servers), never widens
// what it sees; the warning names the problem, not a value.
func TestAccessToolFiltersFailClosed(t *testing.T) {
	for name, tc := range map[string]struct{ tools, want string }{
		"not an object":          {`["a"]`, `"tools" must be an object of server names`},
		"null":                   {`null`, `"tools" must be an object of server names`},
		"entry is a list":        {`{"a": ["x"]}`, `each entry of "tools" must be an object`},
		"entry is null":          {`{"a": null}`, `each entry of "tools" must be an object`},
		"empty entry":            {`{"a": {}}`, `has no rule`},
		"unknown field":          {`{"a": {"allowtools": ["x"]}}`, `unknown field`},
		"allow not a list":       {`{"a": {"allowTools": "x"}}`, `"allowTools" in "tools" must be a non-empty list`},
		"allow empty list":       {`{"a": {"allowTools": []}}`, `"allowTools" in "tools" must be a non-empty list`},
		"deny empty list":        {`{"a": {"denyTools": []}}`, `"denyTools" in "tools" must be a non-empty list`},
		"allow null":             {`{"a": {"allowTools": null}}`, `"allowTools" in "tools" must be a non-empty list`},
		"pattern with star mid":  {`{"a": {"allowTools": ["a*b"]}}`, `neither a tool name nor`},
		"pattern with star lead": {`{"a": {"allowTools": ["*read"]}}`, `neither a tool name nor`},
		"pattern with two stars": {`{"a": {"denyTools": ["a**"]}}`, `neither a tool name nor`},
		"empty pattern":          {`{"a": {"allowTools": [""]}}`, `neither a tool name nor`},
		"pattern with space":     {`{"a": {"allowTools": ["read x"]}}`, `neither a tool name nor`},
		"pattern with newline":   {`{"a": {"allowTools": ["read\nx"]}}`, `neither a tool name nor`},
		"pattern not a string":   {`{"a": {"allowTools": [5]}}`, `"allowTools" in "tools" must be a non-empty list`},
		"too long pattern":       {`{"a": {"allowTools": ["` + strings.Repeat("a", 129) + `"]}}`, `neither a tool name nor`},
		"empty server name":      {`{"": {"allowTools": ["x"]}}`, `empty server name`},
		"one good one bad":       {`{"a": {"allowTools": ["x"]}, "b": {"allowTools": []}}`, `must be a non-empty list`},
		"typo in the server":     {`{"mial": {"allowTools": ["x"]}}`, `not in "servers"`},
		"server twice":           {`{"a": {"allowTools": ["x"]}, "a": {"denyTools": ["y"]}}`, `lists a server twice`},
		"field twice":            {`{"a": {"allowTools": ["x"], "allowTools": ["y"]}}`, `lists a field twice`},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := parseBots(t, `{"alpha": {"servers": ["a", "b"], "tools": `+tc.tools+`}}`)
			if err != nil {
				t.Fatalf("Parse() error = %v; a broken entry must not break the file", err)
			}
			for _, server := range []string{"a", "b", "c", "other"} {
				if cfg.Access.Allows("alpha", server) {
					t.Errorf("Allows(alpha, %q) = true for a broken entry", server)
				}
			}
			e, _ := cfg.Access.Entry("alpha")
			if !strings.Contains(e.Error, tc.want) {
				t.Errorf("Error = %q, want it to contain %q", e.Error, tc.want)
			}
			if !slices.ContainsFunc(cfg.Warnings, func(w string) bool { return strings.HasPrefix(w, "bots.alpha: ") && strings.Contains(w, "no servers") }) {
				t.Errorf("warnings = %v, want one for bots.alpha", cfg.Warnings)
			}
			for _, w := range cfg.Warnings {
				if strings.Contains(w, "read x") || strings.Contains(w, "read_secret") {
					t.Errorf("warning %q repeats a value", w)
				}
			}
		})
	}
}

// A filter for a server that is not in the bot's "servers" can never take
// effect and is nearly always a typo (mial for mail), which would leave the
// bot every tool of the server it meant: the whole entry is unusable. A listed
// server that does not exist only warns, once, at "servers".
func TestAccessToolFilterForAnUnlistedServerFailsClosed(t *testing.T) {
	cfg, err := parseBots(t, `{"alpha": {"servers": ["a"], "tools": {"b": {"allowTools": ["x"]}}}, "beta": {"servers": ["a", "gone"], "tools": {"gone": {"allowTools": ["x"]}}}}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, server := range []string{"a", "b"} {
		if cfg.Access.Allows("alpha", server) {
			t.Errorf("Allows(alpha, %q) = true although tools names a server that is not listed", server)
		}
	}
	e, _ := cfg.Access.Entry("alpha")
	if !strings.Contains(e.Error, `not in "servers"`) || strings.Contains(e.Error, `"b"`) {
		t.Errorf("Error = %q, want the problem without the server name", e.Error)
	}
	if !cfg.Access.Allows("beta", "a") || cfg.Access.Tools("beta", "gone") == nil {
		t.Error("a listed server that does not exist (yet) must keep its entry")
	}
	want := []string{
		`bots.alpha: "tools" names a server that is not in "servers"; the bot gets no servers`,
		`bots.beta: server "gone" does not exist`,
	}
	if diff := cmp.Diff(want, cfg.Warnings); diff != "" {
		t.Errorf("warnings (-want +got):\n%s", diff)
	}
}

// "tools" without a server is allowed and filters nothing.
func TestAccessEmptyToolsFilterNothing(t *testing.T) {
	cfg, err := parseBots(t, `{"alpha": {"servers": ["a"], "tools": {}}}`)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Access.Allows("alpha", "a") || !cfg.Access.Tools("alpha", "a").Allowed("anything") {
		t.Error("an empty tools object must filter nothing")
	}
}
