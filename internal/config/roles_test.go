package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// parseRolesConfig parses a config with the servers a, b, c, botshare and
// smtp-x and the given top-level fields ("roles", "defaultRole", "bots").
func parseRolesConfig(t *testing.T, fields string) (*Config, error) {
	t.Helper()
	js := `{"mcpServers": {"a": {"command": "x"}, "b": {"command": "x"}, "c": {"url": "http://localhost/mcp"},
		"botshare": {"command": "x"}, "smtp-x": {"command": "x"}}`
	if fields != "" {
		js += ", " + fields
	}
	return Parse([]byte(js+"}"), env(nil))
}

func mustParseRoles(t *testing.T, fields string) *Config {
	t.Helper()
	cfg, err := parseRolesConfig(t, fields)
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	return cfg
}

func hasWarning(cfg *Config, prefix, contains string) bool {
	return slices.ContainsFunc(cfg.Warnings, func(w string) bool {
		return strings.HasPrefix(w, prefix) && strings.Contains(w, contains)
	})
}

func TestRolesParseExample(t *testing.T) {
	cfg := mustParseRoles(t, `"defaultRole": "default",
		"roles": {
			"default": {"description": "base", "servers": {"allow": ["botshare", "a-${bot.name}"], "deny": ["smtp-*"]},
				"tools": {"botshare": {"denyTools": ["delete_*"]}}},
			"dev": {"extends": "default", "servers": {"allow": ["a", "b"]}}
		},
		"bots": {
			"gary": {"role": "dev"},
			"cody": {"role": "dev", "servers": {"deny": ["b"]}, "tools": {"a": {"denyTools": ["x"]}}},
			"plain": {},
			"old": {"servers": ["a", "b"]}
		}`)
	for _, w := range cfg.Warnings {
		t.Errorf("warning %q", w)
	}
	if got := cfg.Access.roles["dev"]; !got.usable() || len(got.chain) != 2 || got.chain[0].name != "default" {
		t.Errorf("role dev = %+v, want a usable chain default -> dev", got)
	}
	for bot, want := range map[string]string{"gary": "dev", "cody": "dev", "plain": "default", "old": ""} {
		e, ok := cfg.Access.Entry(bot)
		if !ok || e.Error != "" || e.Role != want {
			t.Errorf("Entry(%s) = %+v, %v; want role %q without error", bot, e, ok, want)
		}
	}
}

// The whole file is refused (a reload keeps the old config) when the structure
// that says who may do what cannot be trusted.
func TestRolesInvalidConfig(t *testing.T) {
	for name, fields := range map[string]string{
		"roles a list":               `"roles": []`,
		"roles a string":             `"roles": "dev"`,
		"roles null":                 `"roles": null`,
		"role name uppercase":        `"roles": {"Dev": {}}`,
		"role name with a star":      `"roles": {"de*": {}}`,
		"role name empty":            `"roles": {"": {}}`,
		"role name too long":         `"roles": {"` + strings.Repeat("a", 65) + `": {}}`,
		"role listed twice":          `"roles": {"dev": {}, "dev": {}}`,
		"roles listed twice":         `"roles": {}, "roles": {}`,
		"defaultRole listed twice":   `"defaultRole": "dev", "defaultRole": "dev"`,
		"defaultRole a number":       `"defaultRole": 1, "roles": {"dev": {}}`,
		"defaultRole null":           `"defaultRole": null`,
		"defaultRole a list":         `"defaultRole": ["dev"]`,
		"defaultRole not a name":     `"defaultRole": "Dev*"`,
		"defaultRole empty":          `"defaultRole": ""`,
		"bots a list":                `"roles": {}, "bots": []`,
		"typo role":                  `"role": {"dev": {}}`,
		"typo Roles":                 `"Roles": {"dev": {}}`,
		"typo rolle":                 `"rolle": {"dev": {}}`,
		"typo defaultrole":           `"defaultrole": "dev"`,
		"typo default_role":          `"default_role": "dev"`,
		"typo defaultRolle":          `"defaultRolle": "dev"`,
		"typo rolesDefault":          `"rolesDefault": "dev"`,
		"typo roles with zero-width": "\"ro\u200bles \": {}",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseRolesConfig(t, fields); !errors.Is(err, ErrInvalidConfig) {
				t.Errorf("Parse() error = %v, want ErrInvalidConfig", err)
			}
		})
	}
}

// A mistake inside one role puts that role out of service, with a warning that
// names the role and the field and no value.
func TestRolesBrokenRole(t *testing.T) {
	for name, tc := range map[string]struct{ role, want string }{
		"not an object":            {`["a"]`, `must be an object`},
		"null":                     {`null`, `must be an object`},
		"unknown field":            {`{"servers": {"allow": ["a"]}, "labels": {"team": "x"}}`, `unknown field "labels"`},
		"unlock":                   {`{"unlock": {}}`, `unknown field "unlock"`},
		"allow outside servers":    {`{"allow": ["a"]}`, `unknown field "allow"`},
		"description a number":     {`{"description": 1}`, `"description" must be a string`},
		"description null":         {`{"description": null}`, `"description" must be a string`},
		"extends a list":           {`{"extends": ["x"]}`, `"extends" must be the name of one role`},
		"extends null":             {`{"extends": null}`, `"extends" must be the name of one role`},
		"extends not a name":       {`{"extends": "Up*"}`, `"extends" must be the name of one role`},
		"servers a list":           {`{"servers": ["a"]}`, `"servers" must be an object`},
		"servers null":             {`{"servers": null}`, `"servers" must be an object`},
		"servers unknown field":    {`{"servers": {"permit": ["a"]}}`, `"servers" has an unknown field`},
		"servers field twice":      {`{"servers": {"allow": ["a"], "allow": ["b"]}}`, `lists a field twice`},
		"allow empty list":         {`{"servers": {"allow": []}}`, `"servers.allow" must be a non-empty list`},
		"deny empty list":          {`{"servers": {"deny": []}}`, `"servers.deny" must be a non-empty list`},
		"allow null":               {`{"servers": {"allow": null}}`, `"servers.allow" must be a non-empty list`},
		"allow a string":           {`{"servers": {"allow": "a"}}`, `"servers.allow" must be a non-empty list`},
		"allow numbers":            {`{"servers": {"allow": [1]}}`, `"servers.allow" must be a non-empty list`},
		"star in the middle":       {`{"servers": {"allow": ["a*b"]}}`, `has a pattern`},
		"star first":               {`{"servers": {"allow": ["*a"]}}`, `has a pattern`},
		"two stars":                {`{"servers": {"deny": ["a**"]}}`, `has a pattern`},
		"empty pattern":            {`{"servers": {"allow": [""]}}`, `has a pattern`},
		"pattern with space":       {`{"servers": {"allow": ["a b"]}}`, `has a pattern`},
		"pattern too long":         {`{"servers": {"allow": ["` + strings.Repeat("a", 66) + `"]}}`, `has a pattern`},
		"label placeholder":        {`{"servers": {"allow": ["x-${bot.label.team}"]}}`, `has a pattern`},
		"unknown placeholder":      {`{"servers": {"allow": ["x-${bot.xyz}"]}}`, `has a pattern`},
		"environment placeholder":  {`{"servers": {"deny": ["${HOME}"]}}`, `has a pattern`},
		"escaped placeholder":      {`{"servers": {"allow": ["$${bot.name}"]}}`, `has a pattern`},
		"nested placeholder":       {`{"servers": {"allow": ["${bot.${bot.name}}"]}}`, `has a pattern`},
		"lone dollar":              {`{"servers": {"allow": ["a$"]}}`, `has a pattern`},
		"placeholder case":         {`{"servers": {"allow": ["x-${BOT.NAME}"]}}`, `has a pattern`},
		"tools a list":             {`{"tools": ["a"]}`, `"tools" must be an object`},
		"tools typo in the server": {`{"tools": {"mial": {"denyTools": ["x"]}}}`, `"tools" names a server that does not exist`},
		"tools pattern in the key": {`{"tools": {"a*": {"denyTools": ["x"]}}}`, `"tools" names a server that does not exist`},
		"tools empty entry":        {`{"tools": {"a": {}}}`, `has no rule`},
		"tools bad pattern":        {`{"tools": {"a": {"denyTools": ["a*b"]}}}`, `neither a tool name nor`},
		"tools server twice":       {`{"tools": {"a": {"denyTools": ["x"]}, "a": {"denyTools": ["y"]}}}`, `lists a server twice`},
		"field twice":              {`{"servers": {"allow": ["a"]}, "servers": {"allow": ["b"]}}`, `listed twice`},
		"description twice":        {`{"description": "x", "description": "y"}`, `listed twice`},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := parseRolesConfig(t, `"roles": {"r": `+tc.role+`, "good": {"servers": {"allow": ["a"]}}}`)
			if err != nil {
				t.Fatalf("Parse() error = %v; a broken role must not break the file", err)
			}
			r := cfg.Access.roles["r"]
			if r.usable() || !strings.Contains(r.problem(), tc.want) {
				t.Errorf("role r: usable = %v, problem = %q, want it unusable with %q", r.usable(), r.problem(), tc.want)
			}
			if !hasWarning(cfg, "roles.r: ", "bots with this role get no servers") {
				t.Errorf("warnings = %v, want one for roles.r", cfg.Warnings)
			}
			if !cfg.Access.roles["good"].usable() {
				t.Error("a broken role made another role unusable")
			}
			for _, w := range cfg.Warnings {
				if strings.Contains(w, "HOME") || strings.Contains(w, "xyz") || strings.Contains(w, "team") || strings.Contains(w, "mial") {
					t.Errorf("warning %q repeats a value", w)
				}
			}
		})
	}
}

// A chain of up to five roles is fine; a longer one, a cycle, an unknown parent
// and a parent with a mistake make the role (and every role below it) unusable.
func TestRolesChainErrors(t *testing.T) {
	chain := func(n int) string {
		parts := []string{`"r1": {"servers": {"allow": ["a"]}}`}
		for i := 2; i <= n; i++ {
			parts = append(parts, fmt.Sprintf(`"r%d": {"extends": "r%d"}`, i, i-1))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	for name, tc := range map[string]struct {
		roles string
		bad   []string // the roles that must be unusable
		want  string
	}{
		"depth 5":        {chain(5), nil, ""},
		"depth 6":        {chain(6), []string{"r6"}, "more than 5 roles deep"},
		"depth 7":        {chain(7), []string{"r6", "r7"}, "more than 5 roles deep"},
		"cycle":          {`{"a": {"extends": "b"}, "b": {"extends": "a"}, "ok": {}}`, []string{"a", "b"}, "cycle"},
		"self":           {`{"a": {"extends": "a"}}`, []string{"a"}, "cycle"},
		"unknown parent": {`{"a": {"extends": "nope"}, "b": {"extends": "a"}}`, []string{"a", "b"}, "does not exist"},
		"broken parent":  {`{"a": {"labels": {}}, "b": {"extends": "a", "servers": {"allow": ["a"]}}, "c": {"extends": "b"}}`, []string{"a", "b", "c"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := mustParseRoles(t, `"roles": `+tc.roles)
			for name, r := range cfg.Access.roles {
				if want := slices.Contains(tc.bad, name); r.usable() == want {
					t.Errorf("role %s: usable = %v, want %v (problem %q)", name, r.usable(), !want, r.problem())
				}
				if slices.Contains(tc.bad, name) && !hasWarning(cfg, "roles."+name+": ", tc.want) {
					t.Errorf("warnings = %v, want one for roles.%s with %q", cfg.Warnings, name, tc.want)
				}
			}
			if len(tc.bad) == 0 && len(cfg.Warnings) != 0 {
				t.Errorf("warnings = %v", cfg.Warnings)
			}
		})
	}
}

// A mistake in a bot entry of the role format puts that bot out of service,
// and no other.
func TestRolesBrokenBotEntry(t *testing.T) {
	roles := `"roles": {"dev": {"servers": {"allow": ["a", "b"]}}, "bad": {"labels": 1}}`
	for name, tc := range map[string]struct{ entry, want string }{
		"unknown field":          {`{"role": "dev", "labels": {}}`, `unknown field "labels"`},
		"servers allow":          {`{"role": "dev", "servers": {"allow": ["c"]}}`, `"servers.allow" is not allowed in a bot entry`},
		"servers allow and deny": {`{"role": "dev", "servers": {"allow": ["c"], "deny": ["a"]}}`, `"servers.allow" is not allowed in a bot entry`},
		"servers deny empty":     {`{"role": "dev", "servers": {"deny": []}}`, `"servers.deny" must be a non-empty list`},
		"servers deny pattern":   {`{"role": "dev", "servers": {"deny": ["${bot.label.x}"]}}`, `has a pattern`},
		"legacy with role":       {`{"role": "dev", "servers": ["a"]}`, `cannot be combined`},
		"role a number":          {`{"role": 1}`, `"role" must be the name of a role`},
		"role null":              {`{"role": null}`, `"role" must be the name of a role`},
		"role not a name":        {`{"role": "Dev"}`, `"role" must be the name of a role`},
		"unknown role":           {`{"role": "nope"}`, `does not exist`},
		"broken role":            {`{"role": "bad"}`, `is not usable`},
		"no role, no default":    {`{}`, `missing "servers"`},
		"tools typo":             {`{"role": "dev", "tools": {"mial": {"denyTools": ["x"]}}}`, `"tools" names a server that does not exist`},
		"tools bad filter":       {`{"role": "dev", "tools": {"a": {"denyTools": []}}}`, `must be a non-empty list`},
		"field twice":            {`{"role": "dev", "role": "dev"}`, `listed twice`},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := mustParseRoles(t, roles+`, "bots": {"alpha": `+tc.entry+`, "beta": {"role": "dev"}}`)
			e, _ := cfg.Access.Entry("alpha")
			if !strings.Contains(e.Error, tc.want) {
				t.Errorf("Error = %q, want it to contain %q", e.Error, tc.want)
			}
			if !hasWarning(cfg, "bots.alpha: ", "the bot gets no servers") {
				t.Errorf("warnings = %v, want one for bots.alpha", cfg.Warnings)
			}
			if e, _ := cfg.Access.Entry("beta"); e.Error != "" {
				t.Errorf("beta: %q; a broken entry of alpha broke another", e.Error)
			}
		})
	}
}

// Without "role" an entry takes the defaultRole; an entry with only "tools" is
// the role format then.
func TestRolesBotEntryTakesTheDefaultRole(t *testing.T) {
	cfg := mustParseRoles(t, `"defaultRole": "dev", "roles": {"dev": {"servers": {"allow": ["a"]}}},
		"bots": {"x": {}, "y": {"tools": {"a": {"denyTools": ["z"]}}}, "z": {"servers": {"deny": ["a"]}}}`)
	for _, bot := range []string{"x", "y", "z"} {
		if e, _ := cfg.Access.Entry(bot); e.Error != "" || e.Role != "dev" {
			t.Errorf("Entry(%s) = %+v, want role dev without error", bot, e)
		}
	}
}

// defaultRole names a role that is missing or broken: warn, and keep it set (the
// bots without an entry then get nothing; the next commit tests that).
func TestRolesDefaultRoleWithoutUsableRole(t *testing.T) {
	for name, fields := range map[string]string{
		"no roles":     `"defaultRole": "default"`,
		"missing role": `"defaultRole": "default", "roles": {"other": {}}`,
		"broken role":  `"defaultRole": "default", "roles": {"default": {"labels": 1}}`,
	} {
		t.Run(name, func(t *testing.T) {
			cfg := mustParseRoles(t, fields)
			if !hasWarning(cfg, "defaultRole: ", "bots without an entry get no servers") {
				t.Errorf("warnings = %v, want one for defaultRole", cfg.Warnings)
			}
			if !cfg.Access.hasDefault {
				t.Error("defaultRole must stay set so that the bots without an entry are restricted")
			}
		})
	}
}

// The legacy format of "bots" does not change with roles around.
func TestRolesLegacyEntryUnchanged(t *testing.T) {
	cfg := mustParseRoles(t, `"roles": {"dev": {}}, "bots": {"old": {"servers": ["b", "a"], "tools": {"a": {"denyTools": ["x"]}}}}`)
	e, _ := cfg.Access.Entry("old")
	if e.Error != "" || e.Role != "" || !slices.Equal(e.Servers, []string{"a", "b"}) {
		t.Errorf("Entry(old) = %+v", e)
	}
}
