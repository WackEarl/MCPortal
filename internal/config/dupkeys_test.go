package config

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestFindDuplicateKeys(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		outside  string
		inServer map[string]string
		inBot    map[string]string
		inRecv   map[string]string
	}{
		{name: "none", in: `{"a": {"x": 1}, "b": {"x": 2}, "c": [{"x": 1}, {"x": 2}]}`},
		{name: "top level", in: `{"a": 1, "a": 2}`, outside: `key "a" is listed twice at the top level`},
		{name: "bots twice", in: `{"bots": {"alpha": {}}, "bots": {}}`, outside: `key "bots" is listed twice at the top level`},
		{name: "escaped", in: `{"bots": 1, "b\u006fts": 2}`, outside: `key "bots" is listed twice at the top level`},
		{name: "first one only", in: `{"a": 1, "a": 2, "b": 1, "b": 2}`, outside: `key "a" is listed twice at the top level`},
		{name: "server twice", in: `{"mcpServers": {"s": {}, "s": {}}}`, outside: `key "s" is listed twice in "mcpServers"`},
		{name: "bot twice", in: `{"bots": {"alpha": {}, "alpha": {}}}`, outside: `key "alpha" is listed twice in "bots"`},
		{name: "receiver twice", in: `{"events": {"r": {}, "r": {}}}`, outside: `key "r" is listed twice in "events"`},
		{name: "inside provision", in: `{"provision": {"bots": {"a": {"x": 1, "x": 2}}}}`, outside: `key "x" is listed twice in "provision.bots.a"`},
		{
			name: "field of a server", in: `{"mcpServers": {"s": {"denyTools": ["rm"], "denyTools": []}, "t": {}}}`,
			inServer: map[string]string{"s": `field "denyTools" is listed twice`},
		},
		{
			name: "inside unlock", in: `{"mcpServers": {"s": {"unlock": {"tools": ["a"], "tools": []}}}}`,
			inServer: map[string]string{"s": `key "tools" is listed twice in "unlock"`},
		},
		{
			name: "inside a rule", in: `{"mcpServers": {"s": {"unlock": {"rules": [{}, {"tools": ["t"], "tools": []}]}}}}`,
			inServer: map[string]string{"s": `key "tools" is listed twice in "unlock.rules[1]"`},
		},
		{
			name: "first of a server only", in: `{"mcpServers": {"s": {"b": 1, "b": 2, "a": 1, "a": 2}}}`,
			inServer: map[string]string{"s": `field "b" is listed twice`},
		},
		{
			name: "inside a bot", in: `{"bots": {"alpha": {"servers": ["a"], "servers": []}}}`,
			inBot: map[string]string{"alpha": `field "servers" is listed twice`},
		},
		{
			name: "inside a receiver", in: `{"events": {"r": {"url": "a", "headers": {"X": "1", "X": "2"}}}}`,
			inRecv: map[string]string{"r": `key "X" is listed twice in "headers"`},
		},
		// What is not read does not matter: a field that is ignored, and the
		// inside of a server field that is ignored.
		{name: "ignored top-level field", in: `{"hub": {"x": 1, "x": 2}}`},
		{name: "ignored server field", in: `{"mcpServers": {"s": {"oauth": {"x": 1, "x": 2}}}}`},
		{name: "not valid", in: `{"a": 1, "a"`, outside: `key "a" is listed twice at the top level`},
		{name: "not json", in: `[1, {`},
		{name: "empty", in: ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := findDuplicateKeys([]byte(tc.in))
			if got.outside != tc.outside {
				t.Errorf("outside = %q, want %q", got.outside, tc.outside)
			}
			for what, pair := range map[string][2]map[string]string{"server": {got.inServer, tc.inServer}, "bot": {got.inBot, tc.inBot}, "receiver": {got.inReceiver, tc.inRecv}} {
				if !maps.Equal(pair[0], pair[1]) && (len(pair[0]) != 0 || len(pair[1]) != 0) {
					t.Errorf("%s: %v, want %v", what, pair[0], pair[1])
				}
			}
		})
	}
}

// Deep nesting is walked without a stack of calls and without copying the path
// at every level.
func TestFindDuplicateKeysDeepNesting(t *testing.T) {
	deep := strings.Repeat(`{"a": `, 5000) + `1` + strings.Repeat(`}`, 5000)
	if got := findDuplicateKeys([]byte(`{"hub": ` + deep + `}`)); got.outside != "" {
		t.Errorf("outside = %q", got.outside)
	}
	if got := findDuplicateKeys([]byte(`{"mcpServers": {"s": {"unlock": ` + strings.Repeat(`[`, 5000) + strings.Repeat(`]`, 5000) + `}}}`)); len(got.inServer) != 0 {
		t.Errorf("inServer = %v", got.inServer)
	}
}

// A key that is listed twice must not be able to take a restriction away: the
// last one would win without a word.
func TestDuplicateKeysRefuseTheConfig(t *testing.T) {
	for name, in := range map[string]string{
		"bots emptied":     `{"mcpServers": {"a": {"command": "x"}}, "bots": {"alpha": {"servers": ["a"]}}, "bots": {}}`,
		"mcpServers twice": `{"mcpServers": {"a": {"command": "x"}}, "mcpServers": {}}`,
		"server twice":     `{"mcpServers": {"a": {"command": "x", "unlock": true}, "a": {"command": "x"}}}`,
		"bot twice":        `{"mcpServers": {"a": {"command": "x"}}, "bots": {"alpha": {"servers": []}, "alpha": {"servers": ["a"]}}}`,
		"inside provision": `{"mcpServers": {"a": {"command": "x"}}, "provision": {"bots": {"a": {"x": 1, "x": 2}}}}`,
	} {
		_, err := Parse([]byte(in), env(nil))
		if !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "listed twice") {
			t.Errorf("%s: err = %v, want ErrInvalidConfig that says a key is listed twice", name, err)
		}
	}
}

// Inside a server a duplicate puts that server out of service and no other.
func TestDuplicateKeyInAServerPutsOnlyThatServerOutOfService(t *testing.T) {
	for name, tc := range map[string]struct{ server, want string }{
		"denyTools emptied": {`{"command": "x", "denyTools": ["rm"], "denyTools": []}`, `field "denyTools" is listed twice`},
		"unlock twice":      {`{"command": "x", "unlock": true, "unlock": false}`, `field "unlock" is listed twice`},
		"inside unlock":     {`{"command": "x", "unlock": {"tools": ["rm"], "tools": ["mv"]}}`, `key "tools" is listed twice in "unlock"`},
		"env":               {`{"command": "x", "env": {"A": "1", "A": "2"}}`, `key "A" is listed twice in "env"`},
		"command":           {`{"command": "x", "command": "y"}`, `field "command" is listed twice`},
	} {
		cfg, err := Parse([]byte(`{"mcpServers": {"s": `+tc.server+`, "ok": {"command": "x"}}}`), env(nil))
		if err != nil {
			t.Fatalf("%s: Parse() error = %v; the other server must run", name, err)
		}
		if got := cfg.Servers["s"].Error; got != tc.want {
			t.Errorf("%s: error %q, want %q", name, got, tc.want)
		}
		if got := cfg.Servers["ok"].Error; got != "" {
			t.Errorf("%s: the other server: %q", name, got)
		}
	}
}

// The same for a bot entry and an event receiver: that one is out, the file and
// the others are not.
func TestDuplicateKeyInABotOrReceiverPutsOnlyThatOneOutOfService(t *testing.T) {
	cfg, err := Parse([]byte(`{"mcpServers": {"a": {"command": "x"}},
        "bots": {"alpha": {"servers": ["a"], "servers": ["a", "b"]}, "beta": {"servers": ["a"]}},
        "events": {"r": {"url": "https://example.com/a", "secret": "0123456789abcdef", "url": "https://example.com/b"}, "q": {"url": "https://example.com/q", "secret": "0123456789abcdef"}}}`), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Access.Allows("alpha", "a") {
		t.Error("alpha may use a server although its entry lists \"servers\" twice")
	}
	if !cfg.Access.Allows("beta", "a") {
		t.Error("beta lost its server")
	}
	if len(cfg.Events) != 1 || cfg.Events[0].Name != "q" {
		t.Errorf("receivers = %+v, want only q", cfg.Events)
	}
	for _, want := range []string{`bots.alpha: field "servers" is listed twice; the bot gets no servers`, `events.r: field "url" is listed twice; it is off`} {
		if !slices.Contains(cfg.Warnings, want) {
			t.Errorf("warnings = %q, want %q among them", cfg.Warnings, want)
		}
	}
}
