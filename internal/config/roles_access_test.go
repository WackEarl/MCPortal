package config

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

var roleTestServers = []string{"a", "b", "c", "botshare", "smtp-x", "smtp-y", "vikunja-gary", "vikunja-cody", "vikunja-gary2", "srv-dev", "srv-dev2"}

// parseRoleAccess parses a config with roleTestServers and the given top-level
// fields.
func parseRoleAccess(t *testing.T, fields string) *Config {
	t.Helper()
	var servers []string
	for _, s := range roleTestServers {
		servers = append(servers, fmt.Sprintf(`%q: {"command": "x"}`, s))
	}
	js := `{"mcpServers": {` + strings.Join(servers, ", ") + `}, ` + fields + `}`
	cfg, err := Parse([]byte(js), env(nil))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	return cfg
}

// visible lists the servers of roleTestServers that bot may use, sorted.
func visible(a *Access, bot string) []string {
	var out []string
	for _, s := range roleTestServers {
		if a.Allows(bot, s) {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out
}

func chainRoles(n int) string {
	parts := []string{`"r1": {"servers": {"allow": ["a"]}}`}
	for i := 2; i <= n; i++ {
		parts = append(parts, fmt.Sprintf(`"r%d": {"extends": "r%d", "servers": {"allow": ["%s"]}}`, i, i-1, roleTestServers[i-1]))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

func TestRolesMerge(t *testing.T) {
	tests := map[string]struct {
		fields string
		want   map[string][]string // bot -> visible servers
	}{
		"parent, child and bot": {
			`"roles": {"base": {"servers": {"allow": ["a", "botshare"]}}, "dev": {"extends": "base", "servers": {"allow": ["b"]}}},
			"bots": {"gary": {"role": "dev"}, "cody": {"role": "dev", "servers": {"deny": ["b"]}}, "base": {"role": "base"}}`,
			map[string][]string{"gary": {"a", "b", "botshare"}, "cody": {"a", "botshare"}, "base": {"a", "botshare"}},
		},
		"deny in the parent wins against allow in the child": {
			`"roles": {"base": {"servers": {"allow": ["a"], "deny": ["smtp-*"]}}, "dev": {"extends": "base", "servers": {"allow": ["smtp-x", "b"]}}},
			"bots": {"gary": {"role": "dev"}}`,
			map[string][]string{"gary": {"a", "b"}},
		},
		"deny of the bot wins against allow of the role": {
			`"roles": {"dev": {"servers": {"allow": ["a", "b", "c"]}}}, "bots": {"gary": {"role": "dev", "servers": {"deny": ["a", "c"]}}}`,
			map[string][]string{"gary": {"b"}},
		},
		"star and prefix match only existing servers": {
			`"roles": {"all": {"servers": {"allow": ["*"], "deny": ["smtp-*", "vikunja-*", "srv-*"]}}, "v": {"servers": {"allow": ["vikunja-*"]}}},
			"bots": {"x": {"role": "all"}, "y": {"role": "v"}}`,
			map[string][]string{"x": {"a", "b", "botshare", "c"}, "y": {"vikunja-cody", "vikunja-gary", "vikunja-gary2"}},
		},
		"bot.name is exactly the bot": {
			`"roles": {"r": {"servers": {"allow": ["vikunja-${bot.name}", "a"]}}}, "bots": {"gary": {"role": "r"}, "cody": {"role": "r"}, "gary2": {"role": "r"}}`,
			map[string][]string{"gary": {"a", "vikunja-gary"}, "cody": {"a", "vikunja-cody"}, "gary2": {"a", "vikunja-gary2"}},
		},
		"bot.name in deny": {
			`"roles": {"r": {"servers": {"allow": ["vikunja-*"], "deny": ["vikunja-${bot.name}"]}}}, "bots": {"gary": {"role": "r"}}`,
			map[string][]string{"gary": {"vikunja-cody", "vikunja-gary2"}},
		},
		"bot.role is the role of the bot, not of the pattern": {
			`"roles": {"dev": {"servers": {"allow": ["srv-${bot.role}"]}}, "dev2": {"extends": "dev"}}, "bots": {"x": {"role": "dev"}, "y": {"role": "dev2"}}`,
			map[string][]string{"x": {"srv-dev"}, "y": {"srv-dev2"}},
		},
		"placeholder in a prefix": {
			`"roles": {"r": {"servers": {"allow": ["vikunja-${bot.name}*"]}}}, "bots": {"gary": {"role": "r"}}`,
			map[string][]string{"gary": {"vikunja-gary", "vikunja-gary2"}},
		},
		"depth 5": {
			`"roles": ` + chainRoles(5) + `, "bots": {"x": {"role": "r5"}}`,
			map[string][]string{"x": {"a", "b", "botshare", "c", "smtp-x"}},
		},
		"depth 6": {
			`"roles": ` + chainRoles(6) + `, "bots": {"x": {"role": "r6"}, "y": {"role": "r5"}}`,
			map[string][]string{"x": nil, "y": {"a", "b", "botshare", "c", "smtp-x"}},
		},
		"cycle": {
			`"roles": {"a": {"extends": "b", "servers": {"allow": ["a"]}}, "b": {"extends": "a", "servers": {"allow": ["b"]}}}, "bots": {"x": {"role": "a"}}`,
			map[string][]string{"x": nil},
		},
		"unknown parent": {
			`"roles": {"a": {"extends": "nope", "servers": {"allow": ["a"]}}}, "bots": {"x": {"role": "a"}}`,
			map[string][]string{"x": nil},
		},
		"nothing allowed anywhere": {
			`"roles": {"r": {"servers": {"deny": ["a"]}}}, "bots": {"x": {"role": "r"}}`,
			map[string][]string{"x": nil},
		},
		"the legacy list next to roles": {
			`"roles": {"r": {"servers": {"allow": ["*"]}}}, "bots": {"old": {"servers": ["c", "a"]}}`,
			map[string][]string{"old": {"a", "c"}},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := parseRoleAccess(t, tc.fields)
			for bot, want := range tc.want {
				want = slices.Sorted(slices.Values(want))
				if got := visible(cfg.Access, bot); !slices.Equal(got, want) {
					t.Errorf("servers of %s = %v, want %v", bot, got, want)
				}
			}
		})
	}
}

// A name that is not in mcpServers is no server for a role, whatever it
// matches (an exact name only counts for the legacy list, as before).
func TestRolesMatchOnlyExistingServers(t *testing.T) {
	cfg := parseRoleAccess(t, `"roles": {"r": {"servers": {"allow": ["*", "later"]}}}, "bots": {"x": {"role": "r"}}`)
	if !cfg.Access.Allows("x", "a") || cfg.Access.Allows("x", "later") || cfg.Access.Allows("x", "nope") {
		t.Error("a role must match the servers that exist, not names")
	}
}

func TestRolesToolFilterChain(t *testing.T) {
	cfg := parseRoleAccess(t, `"roles": {
		"base": {"servers": {"allow": ["a", "b"]}, "tools": {"a": {"allowTools": ["read_*", "echo"], "denyTools": ["read_secret"]}}},
		"dev": {"extends": "base", "tools": {"a": {"allowTools": ["*"]}, "b": {"denyTools": ["drop_*"]}}}
	},
	"bots": {"gary": {"role": "dev", "tools": {"a": {"denyTools": ["read_x"]}}}, "plain": {"role": "base"}}`)
	for _, tt := range []struct {
		bot, server, tool string
		want              bool
	}{
		{"plain", "a", "read_x", true},
		{"plain", "a", "echo", true},
		{"plain", "a", "write", false},
		{"plain", "a", "read_secret", false},
		{"plain", "b", "anything", true},
		// The child allows everything, but cannot widen what the parent narrows.
		{"gary", "a", "write", false},
		{"gary", "a", "read_secret", false},
		{"gary", "a", "echo", true},
		{"gary", "a", "read_x", false}, // the bot's own filter narrows it more
		{"gary", "a", "read_y", true},
		{"gary", "b", "drop_all", false},
		{"gary", "b", "list", true},
	} {
		if got := cfg.Access.Tools(tt.bot, tt.server).Allowed(tt.tool); got != tt.want {
			t.Errorf("Tools(%s, %s).Allowed(%q) = %v, want %v", tt.bot, tt.server, tt.tool, got, tt.want)
		}
	}
	if cfg.Access.Tools("plain", "c") != nil {
		t.Error("a server without a filter must have none")
	}
}

func TestRolesDefaultRole(t *testing.T) {
	roles := `"roles": {"default": {"servers": {"allow": ["a", "vikunja-${bot.name}"]}, "tools": {"a": {"denyTools": ["x"]}}}, "dev": {"servers": {"allow": ["b"]}}}`
	cfg := parseRoleAccess(t, `"defaultRole": "default", `+roles+`, "bots": {"gary": {"role": "dev"}}`)
	for bot, want := range map[string][]string{"gary": {"b"}, "cody": {"a", "vikunja-cody"}, "never-seen": {"a"}} {
		if got := visible(cfg.Access, bot); !slices.Equal(got, want) {
			t.Errorf("servers of %s = %v, want %v", bot, got, want)
		}
	}
	if !cfg.Access.Restricted("cody") || !cfg.Access.Restricted("gary") {
		t.Error("with a defaultRole every bot is restricted")
	}
	if cfg.Access.Tools("cody", "a").Allowed("x") || !cfg.Access.Tools("cody", "a").Allowed("y") {
		t.Error("a bot without an entry must get the tool filters of the defaultRole")
	}
	if got := cfg.Access.Bots(); !slices.Equal(got, []string{"gary"}) {
		t.Errorf("Bots() = %v, want only the bots with an entry", got)
	}
	// Without a defaultRole: unrestricted, as before.
	cfg = parseRoleAccess(t, roles+`, "bots": {"gary": {"role": "dev"}}`)
	if got := visible(cfg.Access, "cody"); len(got) != len(roleTestServers) || cfg.Access.Restricted("cody") {
		t.Errorf("without a defaultRole a bot without an entry must reach every server, got %v", got)
	}
}

// A bot must never get more than the structure says, whatever goes wrong.
func TestRolesCannotWidenWithBotAllow(t *testing.T) {
	cfg := parseRoleAccess(t, `"roles": {"dev": {"servers": {"allow": ["a"]}}}, "bots": {"gary": {"role": "dev", "servers": {"allow": ["b", "c"]}}, "cody": {"role": "dev"}}`)
	if got := visible(cfg.Access, "gary"); len(got) != 0 {
		t.Errorf("servers of gary = %v; an entry with servers.allow must get none, not even those of the role", got)
	}
	if !hasWarning(cfg, "bots.gary: ", "the bot gets no servers") {
		t.Errorf("warnings = %v, want one for bots.gary", cfg.Warnings)
	}
	if got := visible(cfg.Access, "cody"); !slices.Equal(got, []string{"a"}) {
		t.Errorf("servers of cody = %v", got)
	}
}

func TestRolesCannotUseForeignPlaceholders(t *testing.T) {
	for _, p := range []string{"${bot.label.team}", "${bot.xyz}", "${HOME}", "$${bot.name}", "a-${bot.name", "${bot.name}$", "${}"} {
		t.Run(p, func(t *testing.T) {
			for _, list := range []string{"allow", "deny"} {
				cfg := parseRoleAccess(t, fmt.Sprintf(`"roles": {"bad": {"servers": {"allow": ["a"], %q: [%q]}}, "child": {"extends": "bad"}, "good": {"servers": {"allow": ["a"]}}},
					"bots": {"x": {"role": "bad"}, "y": {"role": "child"}, "z": {"role": "good"}}`, list, p))
				for _, bot := range []string{"x", "y"} {
					if got := visible(cfg.Access, bot); len(got) != 0 {
						t.Errorf("%s pattern %q: servers of %s = %v, want none", list, p, bot, got)
					}
				}
				if got := visible(cfg.Access, "z"); !slices.Equal(got, []string{"a"}) {
					t.Errorf("a broken role changed another role: %v", got)
				}
				if !hasWarning(cfg, "roles.bad: ", "bots with this role get no servers") || !hasWarning(cfg, "roles.child: ", "bots with this role get no servers") {
					t.Errorf("warnings = %v", cfg.Warnings)
				}
			}
		})
	}
}

func TestRolesCannotFallBackToEverything(t *testing.T) {
	for name, fields := range map[string]string{
		"no roles at all":   `"defaultRole": "default"`,
		"role missing":      `"defaultRole": "default", "roles": {"other": {"servers": {"allow": ["*"]}}}`,
		"role broken":       `"defaultRole": "default", "roles": {"default": {"servers": {"allow": ["*"]}, "labels": 1}}`,
		"parent broken":     `"defaultRole": "default", "roles": {"default": {"extends": "p", "servers": {"allow": ["*"]}}, "p": {"unlock": 1}}`,
		"role has a cycle":  `"defaultRole": "default", "roles": {"default": {"extends": "default", "servers": {"allow": ["*"]}}}`,
		"entry of a broken": `"defaultRole": "default", "roles": {"default": {"servers": {"allow": ["*"]}, "labels": 1}}, "bots": {"x": {}}`,
	} {
		t.Run(name, func(t *testing.T) {
			cfg := parseRoleAccess(t, fields)
			for _, bot := range []string{"x", "never-seen"} {
				if got := visible(cfg.Access, bot); len(got) != 0 {
					t.Errorf("servers of %s = %v, want none", bot, got)
				}
			}
			if !hasWarning(cfg, "", "") {
				t.Error("want a warning")
			}
		})
	}
	// Without defaultRole nothing changes: no entry, no restriction.
	cfg := parseRoleAccess(t, `"roles": {"r": {}}`)
	if got := visible(cfg.Access, "x"); len(got) != len(roleTestServers) {
		t.Errorf("servers of x = %v, want all", got)
	}
}

// A tool filter for a server that does not exist (mial for mail) must not
// leave all tools of the server that was meant.
func TestRolesCannotLeaveToolsOpenByTypo(t *testing.T) {
	cfg := parseRoleAccess(t, `"roles": {"r": {"servers": {"allow": ["a"]}}, "typo": {"servers": {"allow": ["a"]}, "tools": {"aa": {"denyTools": ["x"]}}}},
		"bots": {"x": {"role": "r", "tools": {"aa": {"denyTools": ["x"]}}}, "y": {"role": "typo"}}`)
	for _, bot := range []string{"x", "y"} {
		if got := visible(cfg.Access, bot); len(got) != 0 {
			t.Errorf("servers of %s = %v, want none", bot, got)
		}
	}
}

// The bot name goes into patterns, so a name that is not a valid bot name
// gets nothing, whatever it would match once expanded.
func TestRolesCannotInjectThroughTheBotName(t *testing.T) {
	cfg := parseRoleAccess(t, `"defaultRole": "r", "roles": {"r": {"servers": {"allow": ["vikunja-${bot.name}", "${bot.name}"]}}}`)
	for _, bot := range []string{"*", "gary*", "vikunja-*", "", "a b", "Gary", "${bot.name}", "x\x00", strings.Repeat("a", 65)} {
		for _, server := range roleTestServers {
			if cfg.Access.Allows(bot, server) {
				t.Errorf("Allows(%q, %q) = true", bot, server)
			}
		}
	}
	if !cfg.Access.Allows("gary", "vikunja-gary") || cfg.Access.Allows("gary", "vikunja-cody") {
		t.Error("a valid bot must get exactly its server")
	}
}

func TestRolesExplain(t *testing.T) {
	cfg := parseRoleAccess(t, `"defaultRole": "base", "roles": {
		"base": {"servers": {"allow": ["a", "b", "smtp-x"], "deny": ["smtp-*"]}},
		"dev": {"extends": "base", "servers": {"allow": ["c"]}, "tools": {"a": {"denyTools": ["x*"]}}}},
		"bots": {"gary": {"role": "dev", "servers": {"deny": ["b"]}, "tools": {"a": {"allowTools": ["y"]}}}}`)
	for _, tt := range []struct {
		bot, server, reason string
		allowed             bool
	}{
		{"gary", "a", "", true},
		{"gary", "c", "", true},
		{"gary", "b", "deny b (bot entry)", false},
		{"gary", "smtp-x", "deny smtp-* (role base)", false},
		{"gary", "botshare", "not in allow (role dev)", false},
		{"gary", "nope", "no such server", false},
		{"cody", "c", "not in allow (role base)", false},
	} {
		if d := cfg.Access.Decide(tt.bot, tt.server); d.Allowed != tt.allowed || d.Reason != tt.reason {
			t.Errorf("Decide(%s, %s) = %+v, want allowed %v, reason %q", tt.bot, tt.server, d, tt.allowed, tt.reason)
		}
	}
	src := cfg.Access.ToolSources("gary", "a")
	if len(src) != 2 || src[0].Origin != "role dev" || !slices.Equal(src[0].Deny, []string{"x*"}) || src[1].Origin != "bot entry" || !slices.Equal(src[1].Allow, []string{"y"}) {
		t.Errorf("ToolSources = %+v", src)
	}
	if v := cfg.Access.View("cody"); v.Role != "base" || v.Error != "" {
		t.Errorf("View(cody) = %+v", v)
	}
}
