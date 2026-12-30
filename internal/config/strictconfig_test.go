package config

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The lists of tool patterns of a server share one check.
func TestStrictConfigToolPatterns(t *testing.T) {
	fields := map[string]struct {
		format string // LIST stands for the list
		want   string // the start of the message for an invalid pattern
	}{
		"allowTools":    {`, "allowTools": LIST`, `field "allowTools" holds an invalid tool name`},
		"denyTools":     {`, "denyTools": LIST`, `field "denyTools" holds an invalid tool name`},
		"unlock":        {`, "unlock": {"tools": LIST}`, `unlock: "tools" holds an invalid tool name`},
		"unlock.rules":  {`, "unlock": {"rules": [{"tools": LIST, "when": [{"arg": "/p", "in": "x"}]}]}`, `unlock: rule 1: "tools" holds an invalid tool name`},
		"redactResults": {`, "redactResults": [{"tools": LIST, "fields": ["key"]}]`, `redactResults: "tools" of a rule `},
	}
	for field, f := range fields {
		for _, list := range []string{`["a/b"]`, `["prefix*"]`, `["*"]`, `["one", "two_*"]`} {
			if s := rateServer(t, strings.ReplaceAll(f.format, "LIST", list)); s.Error != "" {
				t.Errorf("%s %s: error %q, want none", field, list, s.Error)
			}
		}
		for _, list := range []string{
			`["*_delete"]`, `["a*b"]`, `["a**"]`, `[""]`, `["ok", " x"]`, `["x "]`, `["x y"]`, `["x\t"]`,
			`["x\u00a0y"]`, `["x\u200b"]`, `["\ufeffx"]`, `["` + strings.Repeat("x", 257) + `"]`, `[null]`, `["ok", null]`,
		} {
			if s := rateServer(t, strings.ReplaceAll(f.format, "LIST", list)); !strings.HasPrefix(s.Error, f.want) {
				t.Errorf("%s %s: error %q, want %q", field, list, s.Error, f.want)
			}
		}
		s := rateServer(t, strings.ReplaceAll(f.format, "LIST", `["${bot.name}"]`))
		if !strings.Contains(s.Error, "a ${bot.…} reference is not allowed in this field") {
			t.Errorf("%s with a bot variable: error %q", field, s.Error)
		}
	}
	// A reference that is no pattern either (a space, a "*" after it) has the
	// message of the reference.
	for _, list := range []string{`["${bot.label.x:-a b}"]`, `["${bot.name}*x"]`} {
		if s := rateServer(t, `, "denyTools": `+list); !strings.Contains(s.Error, "a ${bot.…} reference is not allowed") {
			t.Errorf("denyTools %s: error %q", list, s.Error)
		}
	}
}

func TestStrictConfigEmptyToolLists(t *testing.T) {
	for _, list := range []string{`[]`, `null`} {
		if s := rateServer(t, `, "allowTools": `+list); !strings.Contains(s.Error, `"allowTools" must not be empty`) {
			t.Errorf("allowTools %s: error %q", list, s.Error)
		}
		if s := rateServer(t, `, "denyTools": `+list); s.Error != "" || !s.Filter().Allowed("any") {
			t.Errorf("denyTools %s: error %q, want none and every tool", list, s.Error)
		}
	}
	if s := rateServer(t, ``); s.Error != "" || !s.Filter().Allowed("any") {
		t.Errorf("no lists: error %q, want none and every tool", s.Error)
	}
}

func TestStrictConfigBots(t *testing.T) {
	for _, bots := range []string{`null`, `[]`, `"x"`} {
		_, err := parseBots(t, bots)
		if !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "bots: must be an object of bot names") {
			t.Errorf("bots %s: error %v", bots, err)
		}
	}
	for _, bots := range []string{``, `{}`} {
		if cfg, err := parseBots(t, bots); err != nil || !cfg.Access.Allows("anyone", "a") {
			t.Errorf("bots %q: error %v, want none and no restriction", bots, err)
		}
	}
}

func TestStrictConfigDenyWithoutAMatch(t *testing.T) {
	access := func(deny string) string {
		return `"roles": {"r": {"servers": {"allow": ["a", "nowhere"], "deny": ` + deny + `}}}, "bots": {"b": {"role": "r", "servers": {"deny": ` + deny + `}}}`
	}
	for _, tc := range []struct {
		deny string
		want []string // the patterns that are warned about
	}{
		{`["smpt"]`, []string{"smpt"}},
		{`["smpt*", "botshare"]`, []string{"smpt*"}},
		{`["A"]`, []string{"A"}},
		{`["a", "smtp-*", "*"]`, nil},
		{`["${bot.name}", "x-${bot.role}*"]`, nil},
	} {
		cfg := mustParseRoles(t, access(tc.deny))
		var want []string
		for _, p := range tc.want {
			want = append(want, `bots.b: "servers.deny": "`+p+`" matches no server`, `roles.r: "servers.deny": "`+p+`" matches no server`)
		}
		slices.Sort(want)
		if !slices.Equal(cfg.Warnings, want) {
			t.Errorf("deny %s: warnings %q, want %q", tc.deny, cfg.Warnings, want)
		}
		if e, _ := cfg.Access.Entry("b"); e.Error != "" {
			t.Errorf("deny %s: the entry has the error %q", tc.deny, e.Error)
		}
	}
	// A server with a config_error is there.
	cfg, err := Parse([]byte(`{"mcpServers": {"broken": {"command": "x", "denyTools": [""]}}, "defaultRole": "r", "roles": {"r": {"servers": {"deny": ["broken"]}}}}`), env(nil))
	if err != nil || cfg.Servers["broken"].Error == "" || len(cfg.Warnings) != 0 {
		t.Errorf("a server with an error: %v, warnings %q, want none", err, cfg.Warnings)
	}
}

func TestStrictConfigEmptySettingFile(t *testing.T) {
	file := func(content string) string {
		p := filepath.Join(t.TempDir(), "value")
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	load := func(env map[string]string) (*Settings, error) {
		return LoadSettings(func(k string) string { return env[k] })
	}
	for _, name := range []string{"MCPORTAL_CHILD_UID", "MCPORTAL_BOT_RATE", "MCPORTAL_METRICS_TOKEN", "MCPORTAL_APPROK_CALLBACK_SECRET"} {
		for _, content := range []string{"", "\n", " \t\r\n"} {
			// The variable itself does not stand in for the empty file.
			_, err := load(map[string]string{name + "_FILE": file(content), name: "1"})
			if err == nil || err.Error() != name+"_FILE: the file is empty" {
				t.Errorf("%s_FILE with %q: error %v", name, content, err)
			}
		}
	}
	s, err := load(map[string]string{"MCPORTAL_METRICS_TOKEN_FILE": file("0123456789abcdef\n"), "MCPORTAL_BOT_RATE": "", "MCPORTAL_BOT_RATE_FILE": ""})
	if err != nil || s.MetricsToken != "0123456789abcdef" || s.BotRate != 50 {
		t.Errorf("a file with a value and empty variables: %+v, %v", s, err)
	}
}

func TestStrictConfigHeaders(t *testing.T) {
	server := func(headers string) *Server {
		cfg, err := Parse([]byte(`{"mcpServers": {"s": {"url": "https://example.com/mcp", "headers": `+headers+`}}}`), env(nil))
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Servers["s"]
	}
	for _, h := range []string{
		`{}`, `{"Authorization": "Bearer x", "X-Tier": ""}`, `{"Authorization": "Bearer x-${bot.name}"}`, `{"Mcp-Session-Id": "x"}`,
	} {
		if s := server(h); s.Error != "" {
			t.Errorf("headers %s: error %q, want none", h, s.Error)
		}
	}
	const invalid = "headers: a name is not a valid HTTP header name"
	for h, want := range map[string]string{
		`{"Authorization": "sec-ret", "authorization": "sec-ret2"}`:             `headers: "authorization" is listed twice`,
		`{"Authorization": "sec-ret ${bot.name}", "AUTHORIZATION": "sec-ret2"}`: `headers: "Authorization" is listed twice`,
		`{"sec-ret name": "x"}`:             invalid,
		`{"sec-ret:": "x ${bot.name}"}`:     invalid,
		`{"": "sec-ret"}`:                   invalid,
		`{"sec-ret\u200b": "sec-ret"}`:      invalid,
		`{"sec-ret name": "${MISSING}"}`:    invalid, // before the values are looked at
		`{"sec-ret name": "sec-ret\u0001"}`: invalid,
	} {
		s := server(h)
		if !strings.HasPrefix(s.Error, want) {
			t.Errorf("headers %s: error %q, want %q", h, s.Error, want)
		}
		if strings.Contains(s.Error, "sec-ret") {
			t.Errorf("headers %s: the error %q holds a value or an invalid name", h, s.Error)
		}
	}
}

func TestStrictConfigExistsNull(t *testing.T) {
	s := rateServer(t, `, "unlock": {"rules": [{"tools": ["t"], "when": [{"arg": "/p", "exists": null}]}]}`)
	if want := `unlock: rule 1: condition 1: "exists" must be true or false`; s.Error != want {
		t.Errorf("error %q, want %q", s.Error, want)
	}
}
